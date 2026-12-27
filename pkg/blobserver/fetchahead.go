/*
Copyright 2026 The Perkeep Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License. You may obtain
a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package blobserver

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"sync"

	"perkeep.org/pkg/blob"
)

// FetchAheadEnv is the environment variable that sets how many blobs a full
// walk fetches ahead of its consumer. See FetchAhead.
const FetchAheadEnv = "PERKEEP_FETCH_AHEAD"

// maxFetchAheadDepth caps FetchAheadDepth.
const maxFetchAheadDepth = 256

// FetchAheadDepth returns the read-ahead depth from FetchAheadEnv, or 0 when
// it is unset or invalid, meaning no read-ahead. It is capped to keep a
// mistyped value from allocating huge buffers.
//
// The cap, and the depth itself, count blobs, not bytes. The memory held by
// read-ahead is therefore bounded by ahead times the sizes of the blobs in
// flight, which Fetch does not know in advance: ahead large blobs can hold
// arbitrarily much RAM, especially through a caching storage whose Fetch
// buffers each blob whole (see storage cacheSize). Size the depth for the
// blobs being walked, and set cacheSize to 0 on the storage for a full walk.
func FetchAheadDepth() int {
	n, err := strconv.Atoi(os.Getenv(FetchAheadEnv))
	if err != nil || n < 0 {
		return 0
	}
	return min(n, maxFetchAheadDepth)
}

// FetchedBlob is one of the blobs fetched ahead of its consumer by FetchAhead.
type FetchedBlob struct {
	SizedRef blob.SizedRef // as reported by the enumerator
	Size     uint32        // as reported by Fetch
	Body     io.ReadCloser // non-nil only when Err is nil
	Err      error
}

// FetchAhead fetches the blobs named by refs from f with at most ahead
// fetches in flight at once, and delivers their results as the fetches
// complete, in no particular order. It keeps fetching while the consumer is
// indexing the previous results, which hides the latency of network storage
// on a full walk. Callers that need order must restore it themselves.
//
// At most ahead bodies are alive at once: one per worker, held while its
// result waits to be delivered. The bound counts blobs, not bytes, so the
// memory held is ahead times the sizes of the blobs in flight; see
// FetchAheadDepth.
//
// The receiver must close Body of every result it takes, and cancel ctx if
// it stops before the returned channel is closed: cancelling stops the
// fetches (that honor ctx) and closes the bodies of results nobody consumed.
// A nonpositive ahead means 1.
func FetchAhead(ctx context.Context, f blob.Fetcher, refs <-chan blob.SizedRef, ahead int) <-chan FetchedBlob {
	if ahead < 1 {
		ahead = 1
	}
	out := make(chan FetchedBlob)
	var wg sync.WaitGroup
	for range ahead {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case sb, ok := <-refs:
					if !ok {
						return
					}
					fb := fetchOne(ctx, f, sb)
					select {
					case out <- fb:
					case <-ctx.Done():
						closeBody(fb)
						return
					}
				}
			}
		})
	}
	go func() {
		wg.Wait()
		close(out)
	}()
	return out
}

// fetchOne fetches sb and normalizes the result so Body is non-nil exactly
// when Err is nil: a body returned alongside an error is closed and dropped,
// and a nil body with a nil error becomes an error.
func fetchOne(ctx context.Context, f blob.Fetcher, sb blob.SizedRef) FetchedBlob {
	body, size, err := f.Fetch(ctx, sb.Ref)
	switch {
	case err != nil:
		if body != nil {
			body.Close()
		}
		return FetchedBlob{SizedRef: sb, Err: err}
	case body == nil:
		return FetchedBlob{SizedRef: sb, Err: errors.New("blobserver: Fetch returned a nil body and no error")}
	default:
		return FetchedBlob{SizedRef: sb, Size: size, Body: body}
	}
}

func closeBody(fb FetchedBlob) {
	if fb.Body != nil {
		fb.Body.Close()
	}
}
