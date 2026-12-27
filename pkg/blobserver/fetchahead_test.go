/*
Copyright 2026 The Perkeep Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package blobserver_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/blobserver"
)

var errAheadFetch = errors.New("fetch failed")

// aheadFetcher sleeps before returning a blob, so tests in a synctest bubble
// can observe how many fetches FetchAhead overlaps.
type aheadFetcher struct {
	delay  time.Duration
	errRef blob.Ref

	mu          sync.Mutex
	inFlight    int
	maxInFlight int
	fetched     int
	closed      int
}

func (f *aheadFetcher) Fetch(ctx context.Context, br blob.Ref) (io.ReadCloser, uint32, error) {
	f.mu.Lock()
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	if br == f.errRef {
		return nil, 0, errAheadFetch
	}
	f.mu.Lock()
	f.fetched++
	f.mu.Unlock()
	return &aheadBody{
		Reader: strings.NewReader(br.String()),
		onClose: func() {
			f.mu.Lock()
			f.closed++
			f.mu.Unlock()
		},
	}, 7, nil
}

type aheadBody struct {
	*strings.Reader
	onClose func()
}

func (b *aheadBody) Close() error {
	b.onClose()
	return nil
}

func aheadRefs(n int) <-chan blob.SizedRef {
	refs := make(chan blob.SizedRef, n)
	for i := range n {
		refs <- blob.SizedRef{Ref: blob.RefFromString(fmt.Sprint(i)), Size: 1}
	}
	close(refs)
	return refs
}

func TestFetchAheadDepth(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int
	}{
		{"", 0},
		{"0", 0},
		{"-1", 0},
		{"bogus", 0},
		{"8", 8},
		{"10000", 256},
	} {
		t.Setenv(blobserver.FetchAheadEnv, tc.env)
		if got := blobserver.FetchAheadDepth(); got != tc.want {
			t.Errorf("FetchAheadDepth() with %q = %d; want %d", tc.env, got, tc.want)
		}
	}
}

func TestFetchAheadLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &aheadFetcher{delay: time.Second}
		const n, ahead = 10, 3
		want := make(map[blob.Ref]bool)
		refs := make(chan blob.SizedRef, n)
		for i := range n {
			sb := blob.SizedRef{Ref: blob.RefFromString(fmt.Sprint(i)), Size: 1}
			want[sb.Ref] = true
			refs <- sb
		}
		close(refs)

		// Results arrive in completion order, which FetchAhead does not
		// guarantee; only the set is checked.
		for fb := range blobserver.FetchAhead(t.Context(), f, refs, ahead) {
			if fb.Err != nil {
				t.Fatalf("fetch error: %v", fb.Err)
			}
			if fb.Size != 7 || fb.SizedRef.Size != 1 {
				t.Errorf("sizes = %d, %d; want 7, 1", fb.Size, fb.SizedRef.Size)
			}
			if !want[fb.SizedRef.Ref] {
				t.Errorf("unexpected result %v", fb.SizedRef.Ref)
			}
			delete(want, fb.SizedRef.Ref)
			fb.Body.Close()
		}
		if len(want) != 0 {
			t.Errorf("%d results missing", len(want))
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.maxInFlight > ahead {
			t.Errorf("%d fetches in flight; want at most %d", f.maxInFlight, ahead)
		}
		if f.maxInFlight < 2 {
			t.Errorf("%d fetches in flight; want overlapping fetches", f.maxInFlight)
		}
		if f.closed != f.fetched {
			t.Errorf("closed %d of %d fetched bodies", f.closed, f.fetched)
		}
	})
}

func TestFetchAheadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bad := blob.RefFromString("3")
		f := &aheadFetcher{delay: time.Second, errRef: bad}
		n := 0
		for fb := range blobserver.FetchAhead(t.Context(), f, aheadRefs(6), 2) {
			if fb.SizedRef.Ref == bad {
				if !errors.Is(fb.Err, errAheadFetch) || fb.Body != nil {
					t.Errorf("bad blob result = %+v; want the fetch error and no body", fb)
				}
			} else if fb.Err != nil || fb.Body == nil {
				t.Errorf("result for %v = %+v; want a body and no error", fb.SizedRef.Ref, fb)
			}
			if fb.Body != nil {
				fb.Body.Close()
			}
			n++
		}
		if n != 6 {
			t.Errorf("got %d results; want 6", n)
		}
	})
}

// slowFirstFetcher delays one ref much longer than the rest, so a
// completion-ordered FetchAhead delivers the fast refs before it while an
// order-preserving one would stall on it.
type slowFirstFetcher struct {
	*aheadFetcher
	slow blob.Ref
}

func (f *slowFirstFetcher) Fetch(ctx context.Context, br blob.Ref) (io.ReadCloser, uint32, error) {
	delay := f.delay
	if br == f.slow {
		delay = 10 * time.Second
	}
	return (&aheadFetcher{delay: delay}).Fetch(ctx, br)
}

func TestFetchAheadNoHeadOfLineBlocking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := blob.RefFromString("0")
		f := &slowFirstFetcher{aheadFetcher: &aheadFetcher{delay: time.Second}, slow: slow}
		out := blobserver.FetchAhead(t.Context(), f, aheadRefs(5), 3)
		start := time.Now()
		fb := <-out
		elapsed := time.Since(start)
		defer func() {
			for fb := range out {
				if fb.Body != nil {
					fb.Body.Close()
				}
			}
			if fb.Body != nil {
				fb.Body.Close()
			}
		}()
		if fb.SizedRef.Ref == slow {
			t.Errorf("first result was the slow blob; want a fast one delivered first")
		}
		if elapsed > 5*time.Second {
			t.Errorf("first result after %v; want delivery without waiting for the slow blob", elapsed)
		}
	})
}

// sloppyFetcher violates Fetch's contract in ways FetchAhead must absorb:
// a body returned with an error, and a nil body with a nil error.
type sloppyFetcher struct{ closed *bool }

func (f *sloppyFetcher) Fetch(_ context.Context, br blob.Ref) (io.ReadCloser, uint32, error) {
	switch br {
	case blob.RefFromString("0"):
		return &aheadBody{Reader: strings.NewReader("x"), onClose: func() { *f.closed = true }}, 1, errAheadFetch
	case blob.RefFromString("1"):
		return nil, 0, nil
	default:
		return &aheadBody{Reader: strings.NewReader("x"), onClose: func() {}}, 1, nil
	}
}

func TestFetchAheadSloppyFetcher(t *testing.T) {
	closed := false
	f := &sloppyFetcher{closed: &closed}
	seen := make(map[string]bool)
	for fb := range blobserver.FetchAhead(context.Background(), f, aheadRefs(3), 2) {
		seen[fb.SizedRef.Ref.String()] = true
		if fb.Err == nil && fb.Body == nil {
			t.Errorf("result for %v has neither body nor error", fb.SizedRef.Ref)
		}
		if fb.Err != nil && fb.Body != nil {
			t.Errorf("result for %v has both body and error", fb.SizedRef.Ref)
		}
		if fb.Body != nil {
			fb.Body.Close()
		}
	}
	if len(seen) != 3 {
		t.Fatalf("got %d results; want 3", len(seen))
	}
	if !closed {
		t.Error("body returned with an error was not closed")
	}
}

func TestFetchAheadCancelClosesBodies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &aheadFetcher{delay: time.Second}
		out := blobserver.FetchAhead(ctx, f, aheadRefs(20), 4)
		fb := <-out
		if fb.Err != nil {
			t.Fatalf("fetch error: %v", fb.Err)
		}
		_ = fb.Body.Close()
		cancel()
		for fb := range out {
			if fb.Body != nil {
				fb.Body.Close()
			}
		}
		// synctest.Test also waits for every goroutine of the bubble.
		synctest.Wait()
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fetched == 0 {
			t.Fatal("no fetches ran")
		}
		if f.closed != f.fetched {
			t.Errorf("closed %d of %d fetched bodies", f.closed, f.fetched)
		}
	})
}
