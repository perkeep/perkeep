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
	"strings"
	"sync"
	"time"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/schema"
	"perkeep.org/pkg/types/camtypes"
)

// claimTypeID is a compact interned identifier for a schema.ClaimType.
// Zero means an empty claim type.
type claimTypeID uint16

const extraMetaIDFlag = uint32(1) << 31

// extraMetaTable interns metadata records for blob references that have no
// meta row, such as references created from public claims. It is shared by
// scan workers and the parent corpus so IDs stay valid across merges.
type extraMetaTable struct {
	mu    sync.RWMutex
	byRef map[blob.Ref]extraMetaEntry
	list  []*corpusBlobMeta
}

type extraMetaEntry struct {
	bm *corpusBlobMeta
	id uint32
}

func newExtraMetaTable() *extraMetaTable {
	return &extraMetaTable{}
}

func (t *extraMetaTable) intern(br blob.Ref) (*corpusBlobMeta, uint32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.byRef[br]; ok {
		return e.bm, e.id
	}
	bm := &corpusBlobMeta{Ref: br}
	t.list = append(t.list, bm)
	id := extraMetaIDFlag | uint32(len(t.list))
	if t.byRef == nil {
		t.byRef = make(map[blob.Ref]extraMetaEntry)
	}
	t.byRef[br] = extraMetaEntry{bm: bm, id: id}
	return bm, id
}

func (t *extraMetaTable) meta(id uint32) *corpusBlobMeta {
	t.mu.RLock()
	defer t.mu.RUnlock()
	idx := (id &^ extraMetaIDFlag) - 1
	if idx >= uint32(len(t.list)) {
		return nil
	}
	return t.list[idx]
}

func (c *Corpus) metaForRef(br blob.Ref) (*corpusBlobMeta, uint32) {
	if !br.Valid() {
		return nil, 0
	}
	if bm, id := c.blobs.getID(br); bm != nil {
		return bm, id
	}
	if c.extraMetas == nil {
		c.extraMetas = newExtraMetaTable()
	}
	return c.extraMetas.intern(br)
}

func (c *Corpus) metaByID(id uint32) *corpusBlobMeta {
	if id == 0 {
		return nil
	}
	if id&extraMetaIDFlag != 0 {
		if c.extraMetas == nil {
			return nil
		}
		return c.extraMetas.meta(id)
	}
	return c.blobs.meta(id)
}

const (
	claimTypeSetAttribute claimTypeID = iota + 1
	claimTypeAddAttribute
	claimTypeDelAttribute
	claimTypeShare
	claimTypeDelete
	claimTypeMulti
)

var knownClaimTypes = [...]schema.ClaimType{
	schema.SetAttributeClaim,
	schema.AddAttributeClaim,
	schema.DelAttributeClaim,
	schema.ShareClaim,
	schema.DeleteClaim,
	schema.MultiClaim,
}

var knownClaimTypeIDs = func() map[schema.ClaimType]claimTypeID {
	m := make(map[schema.ClaimType]claimTypeID, len(knownClaimTypes))
	for i, typ := range knownClaimTypes {
		m[typ] = claimTypeID(i + 1)
	}
	return m
}()

// claimAttrTable interns claim attribute names for one corpus. Zero is the
// empty attribute name.
type claimAttrTable struct {
	names []string
	ids   map[string]uint32
}

func (t *claimAttrTable) id(s string) uint32 {
	if s == "" {
		return 0
	}
	if id, ok := t.ids[s]; ok {
		return id
	}
	if len(t.names) == 0 {
		t.names = []string{""}
	}
	id := uint32(len(t.names))
	if t.ids == nil {
		t.ids = make(map[string]uint32)
	}
	t.ids[s] = id
	t.names = append(t.names, s)
	return id
}

func (t *claimAttrTable) idBytes(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	if id, ok := t.ids[string(b)]; ok {
		return id
	}
	return t.id(string(b))
}

func (t *claimAttrTable) lookup(s string) (uint32, bool) {
	if s == "" {
		return 0, true
	}
	id, ok := t.ids[s]
	return id, ok
}

func (t *claimAttrTable) name(id uint32) string {
	if int(id) >= len(t.names) {
		return ""
	}
	return t.names[id]
}

var otherClaimTypes = struct {
	sync.RWMutex
	byName map[schema.ClaimType]claimTypeID
	names  []schema.ClaimType
}{
	byName: make(map[schema.ClaimType]claimTypeID),
}

func claimTypeIDOf(typ string) claimTypeID {
	if typ == "" {
		return 0
	}
	if id, ok := knownClaimTypeIDs[schema.ClaimType(typ)]; ok {
		return id
	}
	otherClaimTypes.RLock()
	id, ok := otherClaimTypes.byName[schema.ClaimType(typ)]
	otherClaimTypes.RUnlock()
	if ok {
		return id
	}
	otherClaimTypes.Lock()
	defer otherClaimTypes.Unlock()
	if id, ok := otherClaimTypes.byName[schema.ClaimType(typ)]; ok {
		return id
	}
	name := schema.ClaimType(strings.Clone(typ))
	id = claimTypeID(len(knownClaimTypes) + 1 + len(otherClaimTypes.names))
	otherClaimTypes.byName[name] = id
	otherClaimTypes.names = append(otherClaimTypes.names, name)
	return id
}

func (id claimTypeID) value() string {
	if id == 0 {
		return ""
	}
	n := claimTypeID(len(knownClaimTypes))
	if id <= n {
		return string(knownClaimTypes[id-1])
	}
	otherClaimTypes.RLock()
	defer otherClaimTypes.RUnlock()
	i := id - n - 1
	if i >= claimTypeID(len(otherClaimTypes.names)) {
		return ""
	}
	return string(otherClaimTypes.names[i])
}

// compactTime stores a claim date in 16 bytes instead of time.Time's 24.
// The offset is preserved so schema.RFC3339FromTime keeps the unknown-zone
// behavior for claims with a -00:01 offset.
type compactTime struct {
	sec    int64
	nsec   int32
	offset int32
}

func compactTimeFromTime(t time.Time) compactTime {
	if t.IsZero() {
		return compactTime{sec: t.Unix(), nsec: -1}
	}
	_, offset := t.Zone()
	return compactTime{
		sec:    t.Unix(),
		nsec:   int32(t.Nanosecond()),
		offset: int32(offset),
	}
}

func (t compactTime) time() time.Time {
	if t.nsec < 0 {
		return time.Time{}
	}
	if t.offset == 0 {
		return time.Unix(t.sec, int64(t.nsec)).UTC()
	}
	return time.Unix(t.sec, int64(t.nsec)).In(time.FixedZone("", int(t.offset)))
}

func (t compactTime) after(at time.Time) bool {
	sec, nsec := at.Unix(), int32(at.Nanosecond())
	return t.sec > sec || t.sec == sec && t.nsec > nsec
}

// corpusClaim is the compact, long-lived representation of a camtypes.Claim.
// On 64-bit platforms it is 56 bytes, down from 144 bytes for camtypes.Claim.
// Records are allocated by Corpus.allocClaim from claimArena slabs, so pointers
// to them are stable and can be shared by PermanodeMeta.Claims and claimBack
// without one heap object per claim.
//
// Fields and ownership:
//   - value is the claim value string; attr is an ID into Corpus.claimAttrs
//     (zero is the empty attribute); typ is a claimTypeID; date is a compactTime.
//   - blobRef points at a shared corpusBlobMeta record and may be nil for an
//     invalid or zero ref. signerID and permanodeID are metadata IDs resolved
//     through Corpus.metaByID: zero means nil, an unmarked ID indexes
//     Corpus.blobs, and an extraMetaIDFlag ID indexes Corpus.extraMetas.
//   - multiIndex is the child ordinal within a multi-claim envelope. It is stored
//     in uint16; claim rows with larger ordinals are rejected by the parser.
//   - Target is not stored here because indexed claim rows do not encode it.
//     Corpus.claimTargets holds targets for public-origin claims keyed by the
//     allocated claim pointer.
//
// Invariants:
//   - attr IDs belong to the Corpus.claimAttrs table that owns this claim. Scan
//     workers intern into their own table and mergeScanWorkers remaps every
//     claim's attr ID to the parent table before the worker is discarded.
//   - Ref ordering and equality use the referenced blob.Ref values, never the
//     pointer identities; separate workers may allocate equal Ref records.
//   - Metadata IDs must resolve through the same Corpus meta tables that
//     created the claim. Scan workers share the parent's blobs arena and
//     extraMetas table, so IDs remain valid after merging workers.
//   - Claims are immutable after publication, except for that one-time attr ID
//     remap in mergeScanWorkers. Sorting reorders []*corpusClaim, not records.
//   - The date's sec/nsec identify the instant for comparison and replay; offset
//     is retained only to reproduce time.Location behavior and RFC3339 spelling
//     for unknown-zone claims.
//   - The strings held by a claim must outlive it and must not be substrings of a
//     row buffer. Parser strings are interned or arena-owned by claimAttrs.
//
// Assumptions:
//   - Corpus is single-writer under the index lock. Reads may run concurrently,
//     so published records are never mutated.
//   - claimArena chunks have fixed capacity and never move, so pointers into them
//     remain valid for the life of the Corpus.
//   - materialization through Corpus.materializeClaim is required to resolve
//     attr names, unknown claim types, metadata IDs, and targets.
type corpusClaim struct {
	value       string
	date        compactTime
	blobRef     *corpusBlobMeta
	signerID    uint32
	permanodeID uint32
	attr        uint32
	multiIndex  uint16
	typ         claimTypeID
}

func (bm *corpusBlobMeta) ref() blob.Ref {
	if bm == nil {
		return blob.Ref{}
	}
	return bm.Ref
}

func (c *Corpus) materializeClaim(cl *corpusClaim) camtypes.Claim {
	out := camtypes.Claim{
		BlobRef:    cl.blobRef.ref(),
		MultiIndex: int(cl.multiIndex),
		Signer:     c.metaByID(cl.signerID).ref(),
		Permanode:  c.metaByID(cl.permanodeID).ref(),
		Date:       cl.date.time(),
		Type:       cl.typ.value(),
		Attr:       c.claimAttrs.name(cl.attr),
		Value:      cl.value,
	}
	if c.claimTargets != nil {
		if target, ok := c.claimTargets[cl]; ok {
			out.Target = target.ref()
		}
	}
	return out
}

func (c *Corpus) convertPublicClaim(cl *camtypes.Claim) (corpusClaim, *corpusBlobMeta) {
	blobRef, _ := c.metaForRef(cl.BlobRef)
	_, signerID := c.metaForRef(cl.Signer)
	_, permanodeID := c.metaForRef(cl.Permanode)
	cc := corpusClaim{
		value:       cl.Value,
		date:        compactTimeFromTime(cl.Date),
		blobRef:     blobRef,
		signerID:    signerID,
		permanodeID: permanodeID,
		attr:        c.claimAttrs.id(cl.Attr),
		multiIndex:  uint16(cl.MultiIndex),
		typ:         claimTypeIDOf(cl.Type),
	}
	var target *corpusBlobMeta
	if cl.Target.Valid() {
		target, _ = c.metaForRef(cl.Target)
	}
	return cc, target
}

// claimArena allocates corpusClaim records in slabs so that individual claims
// do not each become a heap object, while pointers to claims stay stable.
type claimArena struct {
	cur  []corpusClaim
	next int
}

func (a *claimArena) alloc() *corpusClaim {
	if len(a.cur) == cap(a.cur) {
		n := a.next
		if n == 0 {
			n = 64
		} else if n *= 2; n > 4096 {
			n = 4096
		}
		a.next = n
		a.cur = make([]corpusClaim, 0, n)
	}
	a.cur = append(a.cur, corpusClaim{})
	return &a.cur[len(a.cur)-1]
}

func (c *Corpus) allocClaim(cl corpusClaim) *corpusClaim {
	p := c.claimArena.alloc()
	*p = cl
	return p
}

// corpusClaimPtrsByDate sorts claims in replay order: date, enclosing blob
// reference, then child position.
type corpusClaimPtrsByDate []*corpusClaim

func (cl corpusClaimPtrsByDate) Len() int { return len(cl) }
func (cl corpusClaimPtrsByDate) Less(i, j int) bool {
	a, b := cl[i], cl[j]
	if a.date.sec != b.date.sec {
		return a.date.sec < b.date.sec
	}
	if a.date.nsec != b.date.nsec {
		return a.date.nsec < b.date.nsec
	}
	ar, br := a.blobRef.ref(), b.blobRef.ref()
	if ar != br {
		return ar.Less(br)
	}
	return a.multiIndex < b.multiIndex
}
func (cl corpusClaimPtrsByDate) Swap(i, j int) { cl[i], cl[j] = cl[j], cl[i] }

// corpusClaimsAttrValue is claimsIntfAttrValue for compact corpus claims.
func corpusClaimsAttrValue(c *Corpus, attrs *claimAttrTable, claims []*corpusClaim, attr string, at time.Time, signerFilter SignerRefSet) string {
	if claims == nil {
		panic("nil claims argument in corpusClaimsAttrValue")
	}
	attrID, ok := attrs.lookup(attr)
	if !ok {
		return ""
	}
	if at.IsZero() {
		at = time.Now()
	}
	var buf [8]string
	v := buf[:][:0]
	for _, cl := range claims {
		if cl.attr != attrID || cl.date.after(at) {
			continue
		}
		if len(signerFilter) > 0 && !signerFilter.blobMatches(c.metaByID(cl.signerID).ref()) {
			continue
		}
		switch cl.typ {
		case claimTypeDelAttribute:
			if cl.value == "" {
				v = v[:0]
			} else {
				i := 0
				for _, w := range v {
					if w != cl.value {
						v[i] = w
						i++
					}
				}
				v = v[:i]
			}
		case claimTypeSetAttribute:
			v = append(v[:0], cl.value)
		case claimTypeAddAttribute:
			v = append(v, cl.value)
		}
	}
	if len(v) != 0 {
		return v[0]
	}
	return ""
}
