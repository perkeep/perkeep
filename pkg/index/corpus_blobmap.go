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

import "perkeep.org/pkg/blob"

const (
	blobMetaChunkBits = 10
	blobMetaChunkSize = 1 << blobMetaChunkBits
	blobMetaChunkMask = blobMetaChunkSize - 1
)

// corpusBlobMap maps blob references to compact metadata records stored in an
// arena. Slots hold arena IDs rather than blob.Ref keys, keeping the hash table
// much smaller than a Go map while pointing to stable records.
type corpusBlobMap struct {
	slots []uint32 // zero is empty; IDs are 1-based arena positions
	count int
	arena blobMetaArena
}

type blobMetaChunk struct {
	data []corpusBlobMeta
}

type blobMetaArena struct {
	chunks []blobMetaChunk
}

func (a *blobMetaArena) add(bm corpusBlobMeta) (uint32, *corpusBlobMeta) {
	n := len(a.chunks)
	if n == 0 || len(a.chunks[n-1].data) == blobMetaChunkSize {
		a.chunks = append(a.chunks, blobMetaChunk{
			data: make([]corpusBlobMeta, 0, blobMetaChunkSize),
		})
		n++
	}
	c := &a.chunks[n-1]
	c.data = append(c.data, bm)
	id := uint32((n-1)<<blobMetaChunkBits) + uint32(len(c.data))
	return id, &c.data[len(c.data)-1]
}

func (a *blobMetaArena) get(id uint32) *corpusBlobMeta {
	idx := id - 1
	return &a.chunks[idx>>blobMetaChunkBits].data[idx&blobMetaChunkMask]
}

func (a *blobMetaArena) forEach(fn func(*corpusBlobMeta) bool) {
	for ci := range a.chunks {
		data := a.chunks[ci].data
		for i := range data {
			if !fn(&data[i]) {
				return
			}
		}
	}
}

func blobMetaHash(br blob.Ref) uint64 {
	return br.Hash64()
}

func (m *corpusBlobMap) len() int {
	return m.count
}

func (m *corpusBlobMap) init(entries int) {
	if entries < 1 {
		entries = 1
	}
	capacity := 16
	for capacity*7/10 < entries {
		capacity <<= 1
	}
	m.slots = make([]uint32, capacity)
	m.count = 0
	m.arena = blobMetaArena{}
}

func (m *corpusBlobMap) grow(minCount int) {
	capacity := 16
	if len(m.slots) > 0 {
		capacity = len(m.slots) << 1
	}
	for capacity*7/10 < minCount {
		capacity <<= 1
	}
	slots := make([]uint32, capacity)
	mask := uint64(capacity - 1)
	for _, id := range m.slots {
		if id == 0 {
			continue
		}
		h := blobMetaHash(m.arena.get(id).Ref)
		i := h & mask
		for slots[i] != 0 {
			i = (i + 1) & mask
		}
		slots[i] = id
	}
	m.slots = slots
}

// add inserts bm and returns its arena ID and pointer, or the existing ID and
// true if an equal reference is already present.
func (m *corpusBlobMap) add(bm corpusBlobMeta) (uint32, bool) {
	if m.slots == nil || (m.count+1)*10 > len(m.slots)*7 {
		m.grow(m.count + 1)
	}
	h := blobMetaHash(bm.Ref)
	mask := uint64(len(m.slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		id := m.slots[i]
		if id == 0 {
			id, _ = m.arena.add(bm)
			m.slots[i] = id
			m.count++
			return id, false
		}
		if m.arena.get(id).Ref == bm.Ref {
			return id, true
		}
	}
}

func (m *corpusBlobMap) lookup(br blob.Ref) (uint32, bool) {
	if m.count == 0 {
		return 0, false
	}
	h := blobMetaHash(br)
	mask := uint64(len(m.slots) - 1)
	for i := h & mask; ; i = (i + 1) & mask {
		id := m.slots[i]
		if id == 0 {
			return 0, false
		}
		if m.arena.get(id).Ref == br {
			return id, true
		}
	}
}

func (m *corpusBlobMap) get(br blob.Ref) *corpusBlobMeta {
	id, ok := m.lookup(br)
	if !ok {
		return nil
	}
	return m.arena.get(id)
}

func (m *corpusBlobMap) getID(br blob.Ref) (*corpusBlobMeta, uint32) {
	id, ok := m.lookup(br)
	if !ok {
		return nil, 0
	}
	return m.arena.get(id), id
}

func (m *corpusBlobMap) meta(id uint32) *corpusBlobMeta {
	return m.arena.get(id)
}

func (m *corpusBlobMap) forEach(fn func(*corpusBlobMeta) bool) {
	m.arena.forEach(fn)
}
