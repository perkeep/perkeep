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

package index

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/schema"
	"perkeep.org/pkg/types/camtypes"
)

func TestCorpusClaimSize(t *testing.T) {
	if got := unsafe.Sizeof(corpusClaim{}); got != 64 {
		t.Errorf("unsafe.Sizeof(corpusClaim{}) = %d; want 64", got)
	}
}

func TestCompactTimeRoundTrip(t *testing.T) {
	for _, s := range []string{
		"2011-11-28T01:32:37.000123456Z",
		"2026-01-02T03:04:05Z",
		"2026-01-02T03:04:05+01:00",
		"2026-01-02T03:04:05-00:01",
		"2026-01-02T03:04:05+14:00",
	} {
		want, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		got := compactTimeFromTime(want).time()
		if !got.Equal(want) {
			t.Errorf("%q: got %v; want %v", s, got, want)
		}
		if gotRFC, wantRFC := schema.RFC3339FromTime(got), schema.RFC3339FromTime(want); gotRFC != wantRFC {
			t.Errorf("%q: RFC3339 = %q; want %q", s, gotRFC, wantRFC)
		}
	}
}

func TestCorpusClaimTargetAndOrder(t *testing.T) {
	c := newLoggingCorpus(t)
	pn := blob.RefFromString("permanode")
	signer := blob.RefFromString("signer")
	c.keyId[signer] = "KEY"
	target := blob.RefFromString("target")
	date := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	c.SetClaims(pn, []*camtypes.Claim{
		{
			BlobRef:   blob.RefFromString("share"),
			Signer:    signer,
			Permanode: pn,
			Date:      date,
			Type:      string(schema.ShareClaim),
			Target:    target,
		},
		{
			BlobRef:   blob.RefFromString("deleted"),
			Signer:    signer,
			Permanode: pn,
			Date:      date,
			Type:      string(schema.DeleteClaim),
			Target:    blob.RefFromString("other"),
		},
	})

	got, err := c.AppendClaims(context.Background(), nil, pn, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("AppendClaims returned %d claims; want 2", len(got))
	}
	for _, cl := range got {
		switch cl.Type {
		case string(schema.ShareClaim):
			if cl.Target != target {
				t.Errorf("share target = %v; want %v", cl.Target, target)
			}
		case string(schema.DeleteClaim):
			if want := blob.RefFromString("other"); cl.Target != want {
				t.Errorf("delete target = %v; want %v", cl.Target, want)
			}
		default:
			t.Errorf("unexpected claim type %q", cl.Type)
		}
	}
	var seen int
	c.ForeachClaim(pn, time.Time{}, func(cl *camtypes.Claim) bool {
		seen++
		if cl == nil || !cl.Date.Equal(date) {
			t.Errorf("ForeachClaim got %+v", cl)
		}
		return true
	})
	if seen != 2 {
		t.Errorf("ForeachClaim yielded %d claims; want 2", seen)
	}
}
