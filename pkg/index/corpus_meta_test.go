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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/schema"
	"perkeep.org/pkg/sorted"
	"perkeep.org/pkg/types/camtypes"
)

func TestMetaScanRanges(t *testing.T) {
	ranges := scanRanges("meta:")
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b keyRange) int {
		if a.start < b.start {
			return -1
		}
		if a.start > b.start {
			return 1
		}
		return 0
	})
	// Sorted by start, the ranges must tile [meta:, meta;) exactly.
	if got := sorted[0].start; got != "meta:" {
		t.Errorf("first range starts at %q; want meta:", got)
	}
	if got := sorted[len(sorted)-1].end; got != "meta;" {
		t.Errorf("last range ends at %q; want meta;", got)
	}
	for i, r := range sorted {
		if r.start >= r.end {
			t.Errorf("empty or inverted range %q", r)
		}
		if i > 0 && sorted[i-1].end != r.start {
			t.Errorf("range %q doesn't start where %q ends", r, sorted[i-1])
		}
	}
	// The first ones cycle through the hash types.
	hashes := blob.HashFuncs()
	slices.Sort(hashes)
	for i, h := range hashes {
		if want := fmt.Sprintf("meta:%s-00", h); ranges[i].start != want {
			t.Errorf("range %d starts at %q; want %q", i, ranges[i].start, want)
		}
	}
}

// TestScanMeta checks that scanMeta loads the same blobs as merging
// each meta row in turn.
func TestScanMeta(t *testing.T) {
	kv := sorted.NewMemoryKeyValue()
	types := []schema.CamliType{"", "", "", schema.TypePermanode, schema.TypeFile, schema.TypeClaim}
	for i := range 3000 {
		var br blob.Ref
		switch i % 3 {
		case 0:
			br = blob.RefFromString(fmt.Sprint(i)) // the default hash
		case 1:
			br = blob.MustParse(fmt.Sprintf("sha1-%040x", i*7919))
		case 2:
			br = blob.MustParse(fmt.Sprintf("sha256-%064x", i*104729))
		}
		mime := "application/octet-stream"
		if typ := types[i%len(types)]; typ != "" {
			mime = "application/json; camliType=" + string(typ)
		}
		if err := kv.Set("meta:"+br.String(), fmt.Sprintf("%d|%s", i+1, mime)); err != nil {
			t.Fatal(err)
		}
	}

	want := newLoggingCorpus(t)
	it := kv.Find("meta:", "meta;")
	for it.Next() {
		if err := want.mergeMetaRow(it.KeyBytes(), it.ValueBytes()); err != nil {
			t.Fatal(err)
		}
	}
	if err := it.Close(); err != nil {
		t.Fatal(err)
	}

	got := newLoggingCorpus(t)
	got.building = true
	if err := got.scanMeta(kv); err != nil {
		t.Fatal(err)
	}

	if got.blobs.len() != 3000 {
		t.Errorf("loaded %d blobs; want 3000", got.blobs.len())
	}
	if !sameBlobMaps(&got.blobs, &want.blobs) {
		t.Error("blobs differ from merging each row")
	}
	if got.sumBlobBytes != want.sumBlobBytes {
		t.Errorf("sumBlobBytes = %d; want %d", got.sumBlobBytes, want.sumBlobBytes)
	}
	if len(got.camBlobs) != len(want.camBlobs) {
		t.Errorf("camBlobs has %d types; want %d", len(got.camBlobs), len(want.camBlobs))
	}
	for typ, wm := range want.camBlobs {
		if !sameCamBlobMetas(got, got.camBlobs[typ], want, wm) {
			t.Errorf("camBlobs[%q] differs from merging each row", typ)
		}
	}
}

func sameBlobMaps(a, b *corpusBlobMap) bool {
	if a.len() != b.len() {
		return false
	}
	ok := true
	a.forEach(func(am *corpusBlobMeta) bool {
		bm := b.get(am.Ref)
		if bm == nil || *am != *bm {
			ok = false
			return false
		}
		return true
	})
	return ok
}

func sameCamBlobMetas(ca *Corpus, a []uint32, cb *Corpus, b []uint32) bool {
	if len(a) != len(b) {
		return false
	}
	byRef := make(map[blob.Ref]corpusBlobMeta, len(a))
	for _, id := range a {
		m := ca.blobs.meta(id)
		byRef[m.Ref] = *m
	}
	for _, id := range b {
		m := cb.blobs.meta(id)
		got, ok := byRef[m.Ref]
		if !ok || got != *m {
			return false
		}
	}
	return true
}

// loadCorpusSerially loads the corpus from s the way scanFromStorage did
// before it was parallel: every row of every prefix in turn, merged into
// one corpus.
func loadCorpusSerially(t *testing.T, s sorted.KeyValue) *Corpus {
	t.Helper()
	c := newLoggingCorpus(t)
	c.building = true
	for _, prefix := range slurpPrefixes {
		r := prefixRange(prefix)
		it := s.Find(r.start, r.end)
		for it.Next() {
			var err error
			if typ := typeOfKey(prefix); typ == keySignerKeyID.name {
				signer, ok := c.blobParse(it.KeyBytes()[len(prefix):])
				if !ok {
					t.Fatalf("bad signer row %q", it.Key())
				}
				err = c.addKeyID(&mutationMap{signerBlobRef: signer, signerID: it.Value()})
			} else {
				err = corpusMergeFunc[typ](c, it.KeyBytes(), it.ValueBytes())
			}
			if err != nil {
				t.Fatalf("merging %q: %v", it.Key(), err)
			}
		}
		if err := it.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.initDeletes(s); err != nil {
		t.Fatal(err)
	}
	for _, pm := range c.permanodes {
		if err := pm.restoreInvariants(c.keyId, &c.claimAttrs, c.IsDeleted); err != nil {
			t.Fatal(err)
		}
	}
	c.building = false
	return c
}

func samePermanodeMetas(a, b map[blob.Ref]*PermanodeMeta, ca, cb *Corpus) bool {
	if len(a) != len(b) {
		return false
	}
	for pn, am := range a {
		bm, ok := b[pn]
		if !ok || !reflect.DeepEqual(am.attr, bm.attr) || am.signerID != bm.signerID ||
			!reflect.DeepEqual(am.signers, bm.signers) || len(am.Claims) != len(bm.Claims) {
			return false
		}
		for i := range am.Claims {
			if !reflect.DeepEqual(ca.materializeClaim(am.Claims[i]), cb.materializeClaim(bm.Claims[i])) {
				return false
			}
		}
	}
	return true
}

func materializedClaims(c *Corpus, claims []*corpusClaim) []camtypes.Claim {
	out := make([]camtypes.Claim, len(claims))
	for i, cl := range claims {
		out[i] = c.materializeClaim(cl)
	}
	slices.SortFunc(out, func(a, b camtypes.Claim) int {
		if cmp := strings.Compare(a.BlobRef.String(), b.BlobRef.String()); cmp != 0 {
			return cmp
		}
		if a.MultiIndex != b.MultiIndex {
			return a.MultiIndex - b.MultiIndex
		}
		if a.Date.Before(b.Date) {
			return -1
		}
		if a.Date.After(b.Date) {
			return 1
		}
		return strings.Compare(a.Attr, b.Attr)
	})
	return out
}

func sameClaimBack(a, b *Corpus) bool {
	if len(a.claimBack) != len(b.claimBack) {
		return false
	}
	for ref, ac := range a.claimBack {
		bc, ok := b.claimBack[ref]
		if !ok {
			return false
		}
		if !reflect.DeepEqual(materializedClaims(a, ac), materializedClaims(b, bc)) {
			return false
		}
	}
	return true
}

// TestScanFromStorageParallel checks that loading the corpus in parallel
// builds the same corpus as merging each row in turn.
func TestScanFromStorageParallel(t *testing.T) {
	kv := sorted.NewMemoryKeyValue()
	set := func(k, v string) {
		t.Helper()
		if err := kv.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	// ref returns a blobref of a hash type chosen by i, so rows are
	// spread across the scan ranges of every hash type.
	ref := func(kind string, i int) blob.Ref {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s %d", kind, i))
		switch i % 3 {
		case 0:
			return blob.MustParse("sha1-" + hex.EncodeToString(sum[:20]))
		case 1:
			return blob.MustParse("sha224-" + hex.EncodeToString(sum[:28]))
		}
		return blob.MustParse("sha256-" + hex.EncodeToString(sum[:]))
	}
	meta := func(br blob.Ref, size int, camliType schema.CamliType) {
		mime := "application/octet-stream"
		if camliType != "" {
			mime = "application/json; camliType=" + string(camliType)
		}
		set("meta:"+br.String(), fmt.Sprintf("%d|%s", size, mime))
	}

	signer := ref("signer", 0)
	const keyID = "2931A67C26F5ABDA"
	meta(signer, 100, "")
	set("signerkeyid:"+signer.String(), keyID)

	const numPermanodes = 600
	pns := make([]blob.Ref, numPermanodes)
	for i := range pns {
		pns[i] = ref("permanode", i)
		meta(pns[i], 200, schema.TypePermanode)
	}
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, pn := range pns {
		for j := range 1 + i%5 {
			cl := ref(fmt.Sprintf("claim %d", i), j)
			if i%7 != 0 { // some claims have no meta row
				meta(cl, 300, schema.TypeClaim)
			}
			attr, value := "title", fmt.Sprintf("title %d.%d", i, j)
			switch j {
			case 1:
				// Points at another permanode, for claimBack.
				attr, value = "camliMember", pns[(i*31+7)%numPermanodes].String()
			case 2:
				attr, value = "camliNodeType", fmt.Sprintf("type%d", i%3)
			}
			date := t0.Add(time.Duration(i*10+(5-j)) * time.Minute) // not in key order within a permanode
			set(fmt.Sprintf("claim|%s|%s|%s|%s", pn, keyID, date.Format(time.RFC3339), cl),
				fmt.Sprintf("set-attribute|%s|%s|%s", urle(attr), urle(value), signer))
		}
	}

	for i := range 400 {
		file, whole := ref("file", i), ref("whole", i)
		meta(file, 400, schema.TypeFile)
		set("fileinfo|"+file.String(), fmt.Sprintf("%d|%s|%s|%s", 1000+i, urle(fmt.Sprintf("file %d.jpg", i)), urle("image/jpeg"), whole))
		if i%2 == 0 {
			set("filetimes|"+file.String(), urle("2001-02-03T04:05:06Z,2002-03-04T05:06:07Z"))
		}
		if i%3 == 0 {
			set("imagesize|"+file.String(), fmt.Sprintf("%d|%d", 640+i, 480+i))
			set("exifgps|"+whole.String(), fmt.Sprintf("%v|%v", 37.5+float64(i)/1000, -122.25))
			set(keyEXIFTag.Key(whole, exifIFD0, "010f"), "string|1|Camera+Maker")
			set(keyEXIFTag.Key(whole, exifIFD0, "0110"), fmt.Sprintf("string|1|Model+%d", i%7))
		}
		set(fmt.Sprintf("wholetofile|%s|%s", whole, file), "1")
		if i%50 == 0 {
			set(fmt.Sprintf("mediatag|%s|album", whole), urle(fmt.Sprintf("album %d", i)))
		}
		if i%40 == 0 { // pairs of files with the same Live Photo content identifier
			set(fmt.Sprintf("mediatag|%s|contentidentifier", whole), urle(fmt.Sprintf("id-%d", i/80)))
		}
		dir := ref("dir", i/10)
		set(fmt.Sprintf("dirchild|%s|%s", dir, file), "1")
	}

	want := loadCorpusSerially(t, kv)
	got := newLoggingCorpus(t)
	if err := got.scanFromStorage(kv); err != nil {
		t.Fatal(err)
	}

	check := func(name string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s differs from loading serially", name)
		}
	}
	if !samePermanodeMetas(got.permanodes, want.permanodes, got, want) {
		t.Error("permanodes differs from loading serially")
	}
	check("files", got.files, want.files)
	check("imageInfo", got.imageInfo, want.imageInfo)
	check("fileWholeRef", got.fileWholeRef, want.fileWholeRef)
	check("gps", got.gps, want.gps)
	check("camera", got.camera, want.camera)
	check("mediaTags", got.mediaTags, want.mediaTags)
	check("livePhotos", got.livePhotos, want.livePhotos)
	check("dirChildren", got.dirChildren, want.dirChildren)
	check("fileParents", got.fileParents, want.fileParents)
	check("permanodesSetByNodeType", got.permanodesSetByNodeType, want.permanodesSetByNodeType)
	check("hasLegacySHA1", got.hasLegacySHA1, want.hasLegacySHA1)
	if !sameClaimBack(got, want) {
		t.Error("claimBack differs from loading serially")
	}
	if len(got.permanodes) != numPermanodes || len(got.claimBack) == 0 || len(got.files) != 400 {
		t.Errorf("loaded %d permanodes, %d claimBack entries, %d files; test data didn't load as intended",
			len(got.permanodes), len(got.claimBack), len(got.files))
	}
}

func TestScanFromStorageParallelMultiClaimDeletes(t *testing.T) {
	for _, undeleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("undeleted=%v", undeleted), func(t *testing.T) {
			kv := sorted.NewMemoryKeyValue()
			t.Cleanup(func() { kv.Close() })
			set := func(k, v string) {
				t.Helper()
				if err := kv.Set(k, v); err != nil {
					t.Fatal(err)
				}
			}
			meta := func(br blob.Ref, typ schema.CamliType) {
				set("meta:"+br.String(), "100|application/json; camliType="+string(typ))
			}
			// Put the permanodes in distant ranges of different hash types,
			// so their histories are independent units of parallel work.
			pns := []blob.Ref{
				blob.MustParse("sha1-" + strings.Repeat("0", 40)),
				blob.MustParse("sha224-" + strings.Repeat("f", 56)),
			}
			signer := blob.RefFromString("parallel multi signer")
			const keyID = "2931A67C26F5ABDA"
			set("meta:"+signer.String(), "100|application/octet-stream")
			set("signerkeyid:"+signer.String(), keyID)
			date := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			envelope := blob.RefFromString("parallel multi envelope")
			meta(envelope, schema.TypeClaim)
			for i, pn := range pns {
				meta(pn, schema.TypePermanode)
				before := blob.RefFromString(fmt.Sprint("parallel original claim ", i))
				meta(before, schema.TypeClaim)
				set(keyPermanodeClaim.Key(pn, keyID, date.Format(time.RFC3339), before),
					keyPermanodeClaim.Val("set-attribute", "title", "before", signer))
				for j, value := range []string{"first", "last"} {
					key := keyPermanodeClaim.Key(pn, keyID, date.Add(time.Second).Format(time.RFC3339), envelope)
					set(fmt.Sprintf("%s|%020d", key, 2*j+i),
						keyPermanodeClaim.Val("set-attribute", "title", fmt.Sprint(value, i), signer))
				}
			}
			deleter := blob.RefFromString("parallel envelope delete")
			meta(deleter, schema.TypeClaim)
			set(keyDeleted.Key(envelope, date.Add(2*time.Second).Format(time.RFC3339), deleter), "")
			if undeleted {
				reviver := blob.RefFromString("parallel envelope undelete")
				meta(reviver, schema.TypeClaim)
				set(keyDeleted.Key(deleter, date.Add(3*time.Second).Format(time.RFC3339), reviver), "")
			}
			want := loadCorpusSerially(t, kv)
			got := newLoggingCorpus(t)
			if err := got.scanFromStorage(kv); err != nil {
				t.Fatal(err)
			}
			if !samePermanodeMetas(got.permanodes, want.permanodes, got, want) {
				t.Error("parallel multi-claim replay differs from serial replay")
			}
			if got.IsDeleted(envelope) == undeleted {
				t.Errorf("envelope deleted = %v; want %v", got.IsDeleted(envelope), !undeleted)
			}
			for i, pn := range pns {
				title := "before"
				if undeleted {
					title = fmt.Sprint("last", i)
				}
				// Check the eagerly reconstructed caches themselves, not a
				// historical fallback that could hide incorrect worker replay.
				attrs := got.permanodes[pn].attr
				if values := attrs.multi["title"]; len(values) != 0 || attrs.single["title"] != title {
					t.Errorf("cached title for %v = %q/%v; want %q", pn, attrs.single["title"], values, title)
				}
			}
		})
	}
}
