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

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/schema"
	"perkeep.org/pkg/types/camtypes"
)

// camliTypeID is a compact interned identifier for a schema.CamliType.
// Zero means the blob has no camliType (a non-schema blob).
type camliTypeID uint32

// corpusBlobMeta is the compact, long-lived representation of a BlobMeta.
// On 64-bit platforms it is 24 bytes (Ref interface 16 bytes, Size 4 bytes,
// camliType 4 bytes) instead of 40 bytes. Records normally live in fixed-size
// chunks owned by corpusBlobMap's arena and are identified by 1-based uint32
// arena IDs. Claims and map lookups hold *corpusBlobMeta pointers, and camBlobs
// stores IDs. A zero camliType represents a non-schema blob.
//
// Invariants:
//   - A record published into corpusBlobMap is never copied or moved afterward:
//     its pointer is shared by claims, and its ID is shared by map slots and
//     camBlobs. The arena allocates fixed-capacity chunks so appending more
//     records never reallocates existing chunk backing arrays.
//   - Blob references are unique keys in corpusBlobMap. Duplicate metadata for a
//     Ref is rejected by the merge paths, and arena IDs are nonzero.
//   - Size is the blob size and camliType is zero for non-schema blobs or a
//     stable known-type ID (1..len(knownCamliTypes)) or an interned unknown-type
//     ID from otherCamliTypes.
//   - blobMeta() expands the record at the public API boundary without mutating
//     it.
//
// Assumptions:
//   - Records in the arena are immutable after insertion; len(c.blobs) and the
//     arena positions only grow except when sizeMetaMaps initializes the map
//     before any records are published during a startup scan.
//   - Out-of-band records in extraMetaTable (from blobMetaParse or public
//     claims) for refs without a meta row have zero Size and camliType and are
//     deliberately not inserted into corpusBlobMap or camBlobs.
type corpusBlobMeta struct {
	Ref       blob.Ref
	Size      uint32
	camliType camliTypeID
}

// knownCamliTypes are the schema types used by almost all blobs. They get
// stable IDs 1..len(knownCamliTypes), so they avoid the registry locks.
var knownCamliTypes = [...]schema.CamliType{
	schema.TypeBytes,
	schema.TypeClaim,
	schema.TypeDirectory,
	schema.TypeFIFO,
	schema.TypeFile,
	schema.TypeInode,
	schema.TypeKeep,
	schema.TypePermanode,
	schema.TypeShare,
	schema.TypeSocket,
	schema.TypeStaticSet,
	schema.TypeSymlink,
}

var commonCamliTypeIDs = func() map[schema.CamliType]camliTypeID {
	m := make(map[schema.CamliType]camliTypeID, len(knownCamliTypes))
	for i, typ := range knownCamliTypes {
		m[typ] = camliTypeID(i + 1)
	}
	return m
}()

// otherCamliTypes interns camliType names beyond knownCamliTypes. The index
// accepts arbitrary camliType names, not just the known types.
var otherCamliTypes = struct {
	sync.RWMutex
	byName map[schema.CamliType]camliTypeID
	names  []schema.CamliType
}{
	byName: make(map[schema.CamliType]camliTypeID),
}

func camliTypeIDOf(typ schema.CamliType) camliTypeID {
	if typ == "" {
		return 0
	}
	if id, ok := commonCamliTypeIDs[typ]; ok {
		return id
	}
	otherCamliTypes.RLock()
	id, ok := otherCamliTypes.byName[typ]
	otherCamliTypes.RUnlock()
	if ok {
		return id
	}
	otherCamliTypes.Lock()
	defer otherCamliTypes.Unlock()
	if id, ok := otherCamliTypes.byName[typ]; ok {
		return id
	}
	// Clone so an unusual type from a larger row buffer doesn't keep it alive.
	typ = schema.CamliType(strings.Clone(string(typ)))
	id = camliTypeID(len(knownCamliTypes) + 1 + len(otherCamliTypes.names))
	otherCamliTypes.byName[typ] = id
	otherCamliTypes.names = append(otherCamliTypes.names, typ)
	return id
}

func (id camliTypeID) value() schema.CamliType {
	if id == 0 {
		return ""
	}
	n := camliTypeID(len(knownCamliTypes))
	if id <= n {
		return knownCamliTypes[id-1]
	}
	otherCamliTypes.RLock()
	defer otherCamliTypes.RUnlock()
	i := id - n - 1
	if i >= camliTypeID(len(otherCamliTypes.names)) {
		return ""
	}
	return otherCamliTypes.names[i]
}

func corpusBlobMetaFrom(bm camtypes.BlobMeta) corpusBlobMeta {
	return corpusBlobMeta{
		Ref:       bm.Ref,
		Size:      bm.Size,
		camliType: camliTypeIDOf(bm.CamliType),
	}
}

func newCorpusBlobMeta(bm camtypes.BlobMeta) *corpusBlobMeta {
	meta := corpusBlobMetaFrom(bm)
	return &meta
}

// blobMeta expands the record at the corpus API boundary, preserving callers'
// string-based CamliType and the public BlobMeta's zero-value behavior.
func (bm *corpusBlobMeta) blobMeta() camtypes.BlobMeta {
	return camtypes.BlobMeta{Ref: bm.Ref, Size: bm.Size, CamliType: bm.camliTypeValue()}
}

// camliTypeValue returns bm's camliType, or "" for a non-schema blob.
func (bm *corpusBlobMeta) camliTypeValue() schema.CamliType {
	return bm.camliType.value()
}
