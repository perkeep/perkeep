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
// On 64-bit platforms it is 24 bytes rather than 40, reducing each separately
// allocated record from the 48-byte size class to the 24-byte size class.
// A zero camliType represents a non-schema blob.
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
