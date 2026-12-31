/*
Copyright 2013 The Perkeep Authors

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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"perkeep.org/internal/osutil"
	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/schema"
	"perkeep.org/pkg/schema/nodeattr"
	"perkeep.org/pkg/sorted"
	"perkeep.org/pkg/types/camtypes"

	"go4.org/strutil"
	"tailscale.com/util/set"
)

// Corpus is an in-memory summary of all of a user's blobs' metadata.
//
// A Corpus is not safe for concurrent use. Callers should use Lock or RLock
// on the parent index instead.
type Corpus struct {
	logger *log.Logger // or nil for the log package's standard logger

	// building is true at start while scanning all rows in the
	// index.  While building, certain invariants (like things
	// being sorted) can be temporarily violated and fixed at the
	// end of scan.
	building bool

	// hasLegacySHA1 reports whether some SHA-1 blobs are indexed. It is set while
	//building the corpus from the initial index scan.
	hasLegacySHA1 bool

	// gen is incremented on every blob received.
	// It's used as a query cache invalidator.
	gen int64

	strs      map[string]string // interned strings
	brOfStr   map[string]uint32 // blob text -> metadata ID fast path
	brInterns int64             // blob.Ref -> blob.Ref, via br method

	claimArena   claimArena
	claimAttrs   claimAttrTable
	claimTargets map[*corpusClaim]*corpusBlobMeta

	// extraMetas holds metadata for refs without a meta row, such as refs in
	// public claims. Scan workers share this table with the parent.
	extraMetas *extraMetaTable

	blobs        corpusBlobMap
	sumBlobBytes int64

	// camBlobs maps from camliType ("file") to blob metadata IDs in blobs.
	camBlobs map[schema.CamliType][]uint32

	// TODO: add GoLLRB to vendor; keep sorted BlobMeta
	keyId signerFromBlobrefMap

	// signerRefs maps a signer GPG ID to all its signer blobs (because different hashes).
	signerRefs   map[string]SignerRefSet
	files        map[blob.Ref]camtypes.FileInfo // keyed by file or directory schema blob
	permanodes   map[blob.Ref]*PermanodeMeta
	imageInfo    map[blob.Ref]camtypes.ImageInfo // keyed by fileref (not wholeref)
	fileWholeRef map[blob.Ref]blob.Ref           // fileref -> its wholeref (TODO: multi-valued?)
	gps          map[blob.Ref]latLong            // wholeRef -> GPS coordinates
	camera       map[blob.Ref]cameraInfo         // wholeRef -> EXIF camera make and model
	crc32s       map[blob.Ref]uint32             // wholeRef -> CRC-32 of its contents
	// fileOfWholeRef and moreFilesOfWholeRef are the inverse of the
	// wholetofile rows: fileOfWholeRef maps a wholeRef to a file schema
	// with those contents, and moreFilesOfWholeRef to any others, which
	// are rare enough that most wholeRefs needn't pay for a slice.
	fileOfWholeRef      map[blob.Ref]blob.Ref
	moreFilesOfWholeRef map[blob.Ref][]blob.Ref
	// fileOfSize and moreFilesOfSize similarly map a size to the
	// files and directories indexed with that size. A directory's
	// size is its number of entries.
	fileOfSize      map[int64]blob.Ref
	moreFilesOfSize map[int64][]blob.Ref
	// dirChildren maps a directory to its (direct) children (static-set entries).
	dirChildren map[blob.Ref]map[blob.Ref]struct{}
	// fileParents maps a file or directory to its (direct) parents.
	fileParents map[blob.Ref]map[blob.Ref]struct{}

	// Lack of edge tracking implementation is issue #707
	// (https://github.com/perkeep/perkeep/issues/707)

	// claimBack allows hopping backwards from a Claim's Value
	// when the Value is a blobref.  It allows, for example,
	// finding the parents of camliMember claims.  If a permanode
	// parent set A has a camliMembers B and C, it allows finding
	// A from either B and C.
	// The slice is not sorted.
	claimBack map[blob.Ref][]*corpusClaim

	// TODO: use deletedCache instead?
	deletedBy map[blob.Ref]blob.Ref // key is deleted by value
	// deletes tracks deletions of claims and permanodes. The key is
	// the blobref of a claim or permanode. The values, sorted newest first,
	// contain the blobref of the claim responsible for the deletion, as well
	// as the date when that deletion happened.
	deletes map[blob.Ref][]deletion

	mediaTags map[blob.Ref]map[string]string // wholeref -> "album" -> "foo"

	// livePhotos maps an Apple content identifier media tag to the
	// wholeRefs having it: a Live Photo's still image and video.
	livePhotos map[string][]blob.Ref

	permanodesByTime    *lazySortedPermanodes // cache of permanodes sorted by creation time.
	permanodesByModtime *lazySortedPermanodes // cache of permanodes sorted by modtime.

	// permanodesSetByNodeType maps from a camliNodeType attribute
	// value to the set of permanodes that ever had that
	// value.
	permanodesSetByNodeType map[string]set.Set[blob.Ref]

	// scratch string slice
	ss []string
}

// printf logs to c's logger without a prefix.
func (c *Corpus) printf(format string, args ...any) {
	l := c.logger
	if l == nil {
		l = log.Default()
	}
	l.Printf(format, args...)
}

func (c *Corpus) logf(format string, args ...any) {
	c.printf("index/corpus: "+format, args...)
}

// blobMatches reports whether br is in the set.
func (srs SignerRefSet) blobMatches(br blob.Ref) bool {
	return slices.ContainsFunc(srs, br.EqualString)
}

// signerFromBlobrefMap maps a signer blobRef to the signer's GPG ID (e.g.
// 2931A67C26F5ABDA). It is needed because the signer on a claim is represented by
// its blobRef, but the same signer could have created claims with different hashes
// (e.g. with sha1 and with sha224), so these claims would look as if created by
// different signers (because different blobRefs). signerID thus allows the
// algorithms to rely on the unique GPG ID of a signer instead of the different
// blobRef representations of it. Its value is usually the corpus keyId.
type signerFromBlobrefMap map[blob.Ref]string

type latLong struct {
	lat, long float64
}

type cameraInfo struct {
	make, model string
}

// IsDeleted reports whether the provided blobref (of a permanode or claim) should be considered deleted.
func (c *Corpus) IsDeleted(br blob.Ref) bool {
	for _, v := range c.deletes[br] {
		if !c.IsDeleted(v.deleter) {
			return true
		}
	}
	return false
}

type PermanodeMeta struct {
	Claims []*corpusClaim // sorted by corpusClaimPtrsByDate

	attr attrValues // attributes from all signers

	// signerID is the only signer's GPG ID when all claims have one signer.
	// Its attributes are the same as attr. signers is populated only once a
	// second signer appears, mapping GPG IDs to per-signer attributes.
	signerID string
	signers  map[string]attrValues
}

// attrValues is the compact attribute cache for a permanode or one signer.
// A set-attribute usually leaves an attribute with one value, so single-valued
// attributes live in single as plain strings and multi holds only attributes
// with at least two values. This avoids allocating a one-element []string per
// set-attribute and keeps the common map value small.
//
// Invariants:
//   - Values built by newAttrValues or clone have both maps non-nil. The zero
//     value is a read-only empty cache; mutators must not be called on it.
//   - An attribute name appears in at most one of single and multi. set-attribute
//     deletes any multi entry, add-attribute promotes a single value into multi
//     with two ordered values, and del-attribute demotes a one-value multi entry
//     back into single.
//   - multi slices preserve claim replay order. Repeated add-attribute values are
//     kept; del-attribute removes all occurrences of the named value.
//   - clone must duplicate both maps and every multi slice so per-signer caches
//     can diverge. Value receivers work because the maps are initialized before
//     use and map assignments mutate the shared map header; methods must never
//     assign a new map to a field.
//
// Assumptions:
//   - cacheAttrClaim is called with claims in replay order and only changes the
//     cache for set-attribute, add-attribute, and del-attribute claims.
//   - A PermanodeMeta with one signer shares its attr maps with that signer; a
//     clone is made before the second signer starts diverging.
type attrValues struct {
	single map[string]string
	multi  map[string][]string
}

func newAttrValues() attrValues {
	return attrValues{
		single: make(map[string]string),
		multi:  make(map[string][]string),
	}
}

func (m attrValues) clone() attrValues {
	out := attrValues{
		single: make(map[string]string, len(m.single)),
		multi:  make(map[string][]string, len(m.multi)),
	}
	for a, v := range m.single {
		out.single[a] = v
	}
	for a, vals := range m.multi {
		cp := make([]string, len(vals))
		copy(cp, vals)
		out.multi[a] = cp
	}
	return out
}

func (m attrValues) first(attr string) string {
	if v, ok := m.single[attr]; ok {
		return v
	}
	if vals := m.multi[attr]; len(vals) != 0 {
		return vals[0]
	}
	return ""
}

func (m attrValues) appendValues(dst []string, attr string) []string {
	if v, ok := m.single[attr]; ok {
		return append(dst, v)
	}
	return append(dst, m.multi[attr]...)
}

func (m attrValues) has(attr, val string) bool {
	if v, ok := m.single[attr]; ok {
		return v == val
	}
	return slices.Contains(m.multi[attr], val)
}

// cacheAttrClaim applies attribute changes from cl.
func (m attrValues) cacheAttrClaim(typ claimTypeID, attr, value string) {
	switch typ {
	case claimTypeSetAttribute:
		m.single[attr] = value
		if m.multi != nil {
			delete(m.multi, attr)
		}
	case claimTypeAddAttribute:
		if vals, ok := m.multi[attr]; ok {
			m.multi[attr] = append(vals, value)
			return
		}
		if old, ok := m.single[attr]; ok {
			m.multi[attr] = []string{old, value}
			delete(m.single, attr)
			return
		}
		m.single[attr] = value
	case claimTypeDelAttribute:
		if value == "" {
			delete(m.single, attr)
			if m.multi != nil {
				delete(m.multi, attr)
			}
			return
		}
		if vals, ok := m.multi[attr]; ok {
			i := 0
			for _, v := range vals {
				if v != value {
					vals[i] = v
					i++
				}
			}
			vals = vals[:i]
			switch len(vals) {
			case 0:
				delete(m.multi, attr)
			case 1:
				delete(m.multi, attr)
				m.single[attr] = vals[0]
			default:
				m.multi[attr] = vals
			}
			return
		}
		if old, ok := m.single[attr]; ok && old == value {
			delete(m.single, attr)
		}
	}
}

// restoreInvariants sorts claims by date and
// recalculates latest attributes.
func (pm *PermanodeMeta) restoreInvariants(c *Corpus, attrs *claimAttrTable, deleted ...func(blob.Ref) bool) error {
	sort.Sort(corpusClaimPtrsByDate(pm.Claims))
	return pm.replayAttrs(c, attrs, deleted...)
}

// replayAttrs rebuilds attribute caches from an already sorted history.
func (pm *PermanodeMeta) replayAttrs(c *Corpus, attrs *claimAttrTable, deleted ...func(blob.Ref) bool) error {
	pm.attr = newAttrValues()
	pm.signerID = ""
	pm.signers = nil
	for _, cl := range pm.Claims {
		if len(deleted) != 0 && deleted[0](cl.blobRef.ref()) {
			continue
		}
		if err := pm.appendAttrClaim(c, cl, attrs); err != nil {
			return err
		}
	}
	return nil
}

// fixupLastClaim fixes invariants on the assumption
// that the all but the last element in Claims are sorted by date
// and the last element is the only one not yet included in Attrs.
func (pm *PermanodeMeta) fixupLastClaim(c *Corpus, attrs *claimAttrTable, deleted ...func(blob.Ref) bool) error {
	if pm.attr.single != nil {
		n := len(pm.Claims)
		if n < 2 || corpusClaimPtrsByDate(pm.Claims).Less(n-2, n-1) {
			// already sorted, update Attrs from new Claim
			if len(deleted) != 0 && deleted[0](pm.Claims[n-1].blobRef.ref()) {
				return nil
			}
			return pm.appendAttrClaim(c, pm.Claims[n-1], attrs)
		}
	}
	return pm.restoreInvariants(c, attrs, deleted...)
}

// appendAttrClaim stores permanode attributes
// from cl in pm.attr and pm.signer[signerID[cl.Signer]].
// The caller of appendAttrClaim is responsible for calling
// it with claims sorted in camtypes.ClaimPtrsByDate order.
func (pm *PermanodeMeta) appendAttrClaim(c *Corpus, cl *corpusClaim, attrs *claimAttrTable) error {
	signerRef := c.metaByID(cl.signerID).ref()
	signer, ok := c.keyId[signerRef]
	if !ok {
		return fmt.Errorf("claim %v has unknown signer %q", cl.blobRef.ref(), signerRef)
	}
	attr := attrs.name(cl.attr)
	if pm.signers == nil {
		if pm.signerID == "" {
			pm.signerID = signer
			pm.attr.cacheAttrClaim(cl.typ, attr, cl.value)
			return nil
		}
		if pm.signerID == signer {
			// The single signer shares pm.attr.
			pm.attr.cacheAttrClaim(cl.typ, attr, cl.value)
			return nil
		}
		// A second signer appeared. Split the previous signer's copy off
		// before applying this claim to pm.attr.
		prev := pm.attr.clone()
		pm.signers = map[string]attrValues{
			pm.signerID: prev,
			signer:      newAttrValues(),
		}
		pm.signerID = ""
		pm.attr.cacheAttrClaim(cl.typ, attr, cl.value)
		pm.signers[signer].cacheAttrClaim(cl.typ, attr, cl.value)
		return nil
	}
	sc, ok := pm.signers[signer]
	if !ok {
		sc = newAttrValues()
		pm.signers[signer] = sc
	}
	pm.attr.cacheAttrClaim(cl.typ, attr, cl.value)
	sc.cacheAttrClaim(cl.typ, attr, cl.value)
	return nil
}

// valuesAtSigner returns an attrValues to query permanode attr values at the
// given time for the signerFilter, which is the GPG ID of a signer (e.g. 2931A67C26F5ABDA).
// It returns (nil, true) if signerFilter is not empty but pm has no
// attributes for it (including if signerFilter is unknown).
// It returns ok == true if v represents attrValues valid for the specified
// parameters.
// It returns (nil, false) if neither pm.attr nor pm.signer should be used for
// the given time, because e.g. some claims are more recent than this time. In
// which case, the caller should resort to querying another source, such as pm.Claims.
// The returned map must not be changed by the caller.
func (pm *PermanodeMeta) valuesAtSigner(at time.Time,
	signerFilter string) (v attrValues, ok bool) {

	if pm.attr.single == nil {
		return attrValues{}, false
	}

	var m attrValues
	if signerFilter != "" {
		if pm.signers == nil {
			if pm.signerID != signerFilter {
				return attrValues{}, true
			}
			m = pm.attr
		} else {
			m = pm.signers[signerFilter]
			if m.single == nil {
				return attrValues{}, true
			}
		}
	} else {
		m = pm.attr
	}
	if at.IsZero() {
		return m, true
	}
	if n := len(pm.Claims); n == 0 || !pm.Claims[n-1].date.after(at) {
		return m, true
	}
	return attrValues{}, false
}

func newCorpus() *Corpus {
	c := &Corpus{
		camBlobs:                make(map[schema.CamliType][]uint32),
		files:                   make(map[blob.Ref]camtypes.FileInfo),
		permanodes:              make(map[blob.Ref]*PermanodeMeta),
		imageInfo:               make(map[blob.Ref]camtypes.ImageInfo),
		deletedBy:               make(map[blob.Ref]blob.Ref),
		keyId:                   make(map[blob.Ref]string),
		signerRefs:              make(map[string]SignerRefSet),
		brOfStr:                 make(map[string]uint32),
		fileWholeRef:            make(map[blob.Ref]blob.Ref),
		fileOfWholeRef:          make(map[blob.Ref]blob.Ref),
		moreFilesOfWholeRef:     make(map[blob.Ref][]blob.Ref),
		fileOfSize:              make(map[int64]blob.Ref),
		moreFilesOfSize:         make(map[int64][]blob.Ref),
		gps:                     make(map[blob.Ref]latLong),
		camera:                  make(map[blob.Ref]cameraInfo),
		crc32s:                  make(map[blob.Ref]uint32),
		mediaTags:               make(map[blob.Ref]map[string]string),
		livePhotos:              make(map[string][]blob.Ref),
		deletes:                 make(map[blob.Ref][]deletion),
		claimBack:               make(map[blob.Ref][]*corpusClaim),
		permanodesSetByNodeType: make(map[string]set.Set[blob.Ref]),
		dirChildren:             make(map[blob.Ref]map[blob.Ref]struct{}),
		fileParents:             make(map[blob.Ref]map[blob.Ref]struct{}),
		extraMetas:              newExtraMetaTable(),
	}
	c.permanodesByModtime = &lazySortedPermanodes{
		c:      c,
		pnTime: c.PermanodeModtime,
	}
	c.permanodesByTime = &lazySortedPermanodes{
		c:      c,
		pnTime: c.PermanodeAnyTime,
	}
	return c
}

func NewCorpusFromStorage(s sorted.KeyValue) (*Corpus, error) {
	return newCorpusFromStorage(s, nil)
}

func newCorpusFromStorage(s sorted.KeyValue, logger *log.Logger) (*Corpus, error) {
	if s == nil {
		return nil, errors.New("storage is nil")
	}
	c := newCorpus()
	c.logger = logger
	return c, c.scanFromStorage(s)
}

func (x *Index) KeepInMemory() (*Corpus, error) {
	var err error
	x.corpus, err = newCorpusFromStorage(x.s, x.Logger)
	return x.corpus, err
}

// PreventStorageAccessForTesting causes any access to the index's underlying
// Storage interface to panic.
func (x *Index) PreventStorageAccessForTesting() {
	x.s = crashStorage{}
}

type crashStorage struct {
	sorted.KeyValue
}

func (crashStorage) Get(key string) (string, error) {
	panic(fmt.Sprintf("unexpected KeyValue.Get(%q) called", key))
}

func (crashStorage) Find(start, end string) sorted.Iterator {
	panic(fmt.Sprintf("unexpected KeyValue.Find(%q, %q) called", start, end))
}

// *********** Updating the corpus

var corpusMergeFunc = map[string]func(c *Corpus, k, v []byte) error{
	"have":                 nil, // redundant with "meta"
	"recpn":                nil, // unneeded.
	"meta":                 (*Corpus).mergeMetaRow,
	keySignerKeyID.name:    (*Corpus).mergeSignerKeyIdRow,
	"claim":                (*Corpus).mergeClaimRow,
	"fileinfo":             (*Corpus).mergeFileInfoRow,
	keyFileTimes.name:      (*Corpus).mergeFileTimesRow,
	"imagesize":            (*Corpus).mergeImageSizeRow,
	"wholetofile":          (*Corpus).mergeWholeToFileRow,
	"exifgps":              (*Corpus).mergeEXIFGPSRow,
	"exiftag":              (*Corpus).mergeEXIFTagRow,
	"signerattrvalue":      nil, // ignoring for now
	"mediatag":             (*Corpus).mergeMediaTag,
	keyStaticDirChild.name: (*Corpus).mergeStaticDirChildRow,
	keyFileDigests.name:    (*Corpus).mergeFileDigestsRow,
}

func memstats() *runtime.MemStats {
	ms := new(runtime.MemStats)
	runtime.GC()
	runtime.ReadMemStats(ms)
	return ms
}

var logCorpusStats = true // set to false in tests

var slurpPrefixes = []string{
	"meta:", // must be first
	keySignerKeyID.name + ":",

	// the first two above are loaded serially first for dependency reasons, whereas
	// the others below are loaded concurrently afterwards.
	"claim|",
	"fileinfo|",
	keyFileTimes.name + "|",
	"imagesize|",
	"wholetofile|",
	"exifgps|",
	"exiftag|",
	"mediatag|",
	keyStaticDirChild.name + "|",
	keyFileDigests.name + "|",
}

// Key types (without trailing punctuation) that we slurp to memory at start.
var slurpedKeyType = make(set.Set[string])

func init() {
	for _, prefix := range slurpPrefixes {
		slurpedKeyType.Add(typeOfKey(prefix))
	}
}

func (c *Corpus) scanFromStorage(s sorted.KeyValue) error {
	c.building = true

	var ms0 *runtime.MemStats
	if logCorpusStats {
		ms0 = memstats()
		c.logf("loading into memory...")
		c.logf("loading into memory... (1/%d: meta rows)", len(slurpPrefixes))
	}

	scanmu := new(sync.Mutex)

	// We do the "meta" rows first, before the prefixes below, because it
	// populates the blobs map (used for blobref interning) and the camBlobs
	// map (used for hinting the size of other maps)
	if err := c.scanMeta(s); err != nil {
		return err
	}

	// we do the keyIDs first, because they're necessary to properly merge claims
	if err := c.scanPrefix(scanmu, s, keySignerKeyID.name+":"); err != nil {
		return err
	}

	// Claim-scan workers reconstruct attribute caches in parallel. Load
	// deletions first so their replay predicates only read a complete map.
	if err := c.initDeletes(s); err != nil {
		return fmt.Errorf("Could not populate the corpus deletes: %w", err)
	}

	cpu0 := osutil.CPUUsage()
	if logCorpusStats {
		c.logf("loading into memory... (3-%d/%d: other prefixes)", len(slurpPrefixes), len(slurpPrefixes))
	}
	if err := c.scanRest(s); err != nil {
		return err
	}
	c.brOfStr = nil // drop this now.
	c.building = false
	// log.V(1).Printf("interned blob.Ref = %d", c.brInterns)

	if logCorpusStats {
		cpu := osutil.CPUUsage() - cpu0
		ms1 := memstats()
		memUsed := ms1.Alloc - ms0.Alloc
		if ms1.Alloc < ms0.Alloc {
			memUsed = 0
		}
		c.logf("stats: %.3f MiB mem: %d blobs (%.3f GiB) (%d schema (%d permanode, %d file (%d image), ...)",
			float64(memUsed)/(1<<20),
			c.blobs.len(),
			float64(c.sumBlobBytes)/(1<<30),
			c.numSchemaBlobs(),
			len(c.permanodes),
			len(c.files),
			len(c.imageInfo))
		c.logf("scanning CPU usage: %v", cpu)
	}

	return nil
}

// initDeletes populates the corpus deletes from the delete entries in s.
func (c *Corpus) initDeletes(s sorted.KeyValue) (err error) {
	it := queryPrefix(s, keyDeleted)
	defer closeIterator(it, &err)
	for it.Next() {
		cl, ok := kvDeleted(it.Key())
		if !ok {
			return fmt.Errorf("Bogus keyDeleted entry key: want |\"deleted\"|<deleted blobref>|<reverse claimdate>|<deleter claim>|, got %q", it.Key())
		}
		targetDeletions := append(c.deletes[cl.Target],
			deletion{
				deleter: cl.BlobRef,
				when:    cl.Date,
			})
		sort.Sort(sort.Reverse(byDeletionDate(targetDeletions)))
		c.deletes[cl.Target] = targetDeletions
	}
	return err
}

func (c *Corpus) numSchemaBlobs() (n int64) {
	for _, m := range c.camBlobs {
		n += int64(len(m))
	}
	return
}

func (c *Corpus) scanPrefix(mu *sync.Mutex, s sorted.KeyValue, prefix string) (err error) {
	typeKey := typeOfKey(prefix)
	fn, ok := corpusMergeFunc[typeKey]
	if !ok {
		panic("No registered merge func for prefix " + prefix)
	}

	n, t0 := 0, time.Now()
	it := queryPrefixString(s, prefix)
	defer closeIterator(it, &err)
	for it.Next() {
		n++
		if n == 1 {
			mu.Lock()
			defer mu.Unlock()
		}
		if typeKey == keySignerKeyID.name {
			signerBlobRef, ok := c.blobParse(it.KeyBytes()[len(prefix):])
			if !ok {
				c.logf("WARNING: bogus signer blob in %v row: %q", keySignerKeyID.name, it.Key())
				continue
			}
			if err := c.addKeyID(&mutationMap{
				signerBlobRef: signerBlobRef,
				signerID:      it.Value(),
			}); err != nil {
				return err
			}
		} else {
			if err := fn(c, it.KeyBytes(), it.ValueBytes()); err != nil {
				return err
			}
		}
	}
	if logCorpusStats {
		d := time.Since(t0)
		c.logf("loaded prefix %q: %d rows, %v", prefix[:len(prefix)-1], n, d)
	}
	return nil
}

func (c *Corpus) addKeyID(mm *mutationMap) error {
	if mm.signerID == "" || !mm.signerBlobRef.Valid() {
		return nil
	}
	id, ok := c.keyId[mm.signerBlobRef]
	// only add it if we don't already have it, to save on allocs.
	if ok {
		if id != mm.signerID {
			return fmt.Errorf("GPG ID mismatch for signer %q: refusing to overwrite %v with %v", mm.signerBlobRef, id, mm.signerID)
		}
		return nil
	}
	c.signerRefs[mm.signerID] = append(c.signerRefs[mm.signerID], mm.signerBlobRef.String())
	return c.mergeSignerKeyIdRow([]byte("signerkeyid:"+mm.signerBlobRef.String()), []byte(mm.signerID))
}

func (c *Corpus) addBlob(ctx context.Context, br blob.Ref, mm *mutationMap) error {
	_, dup := c.blobs.lookup(br)
	if dup {
		// A delete waiting for its target has already contributed metadata,
		// but no deletion. Its dependency retry must still apply that deletion.
		// The immutable deleter reference uniquely identifies the date as well.
		unappliedDelete := false
		for _, cl := range mm.deletes {
			if !slices.ContainsFunc(c.deletes[cl.Target()], func(d deletion) bool { return d.deleter == br }) {
				unappliedDelete = true
				break
			}
		}
		if !unappliedDelete {
			return nil
		}
	}
	c.gen++
	// make sure keySignerKeyID is done first before the actual mutations, even
	// though it's also going to be done in the loop below.
	if err := c.addKeyID(mm); err != nil {
		return err
	}
	var replay map[blob.Ref]bool
	for k, v := range mm.kv {
		kt := typeOfKey(k)
		if dup && kt == "meta" {
			// The partial receive already merged this row.
			continue
		}
		if kt == keySignerKeyID.name {
			// because we already took care of it in addKeyID
			continue
		}
		if !slurpedKeyType.Contains(kt) {
			continue
		}
		if kt == keyPermanodeClaim.name && strings.Count(k, "|") == 5 {
			pn, err := c.mergeClaimRowWithFixup([]byte(k), []byte(v), false)
			if err != nil {
				return err
			}
			if replay == nil {
				replay = make(map[blob.Ref]bool)
			}
			replay[pn] = true
			continue
		}
		if err := corpusMergeFunc[kt](c, []byte(k), []byte(v)); err != nil {
			return err
		}
	}
	for pn := range replay {
		if err := c.permanodes[pn].restoreInvariants(c, &c.claimAttrs, c.IsDeleted); err != nil {
			return err
		}
	}
	for _, cl := range mm.deletes {
		if err := c.updateDeletes(cl); err != nil {
			return fmt.Errorf("Could not update the deletes cache after deletion from %v: %w", cl, err)
		}
	}
	if len(mm.deletes) != 0 {
		if err := c.replayDeletedClaims(mm.deletes); err != nil {
			return err
		}
	}
	return nil
}

// replayDeletedClaims invalidates only attribute caches whose claims may have
// changed eligibility. A delete of a delete follows the deletion chain to the
// original envelope. Scanning histories avoids a persistent claimref-to-PN map;
// only affected histories are replayed, and none need sorting again.
func (c *Corpus) replayDeletedClaims(deletes []schema.Claim) error {
	targetOf := make(map[blob.Ref]blob.Ref)
	for target, deletions := range c.deletes {
		for _, d := range deletions {
			targetOf[d.deleter] = target
		}
	}
	affected := make(map[blob.Ref]bool)
	for _, cl := range deletes {
		for target := cl.Target(); target.Valid() && !affected[target]; target = targetOf[target] {
			affected[target] = true
		}
	}
	for _, pm := range c.permanodes {
		for _, cl := range pm.Claims {
			if affected[cl.blobRef.ref()] {
				if err := pm.replayAttrs(c, &c.claimAttrs, c.IsDeleted); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

// updateDeletes updates the corpus deletes with the delete claim deleteClaim.
// deleteClaim is trusted to be a valid delete Claim.
func (c *Corpus) updateDeletes(deleteClaim schema.Claim) error {
	target := c.br(deleteClaim.Target())
	deleter := deleteClaim.Blob()
	when, err := deleter.ClaimDate()
	if err != nil {
		return fmt.Errorf("Could not get date of delete claim %v: %w", deleteClaim, err)
	}
	del := deletion{
		deleter: c.br(deleter.BlobRef()),
		when:    when,
	}
	if slices.Contains(c.deletes[target], del) {
		return nil
	}
	targetDeletions := append(c.deletes[target], del)
	sort.Sort(sort.Reverse(byDeletionDate(targetDeletions)))
	c.deletes[target] = targetDeletions
	return nil
}

func (c *Corpus) mergeMetaRow(k, v []byte) error {
	bm, ok := kvBlobMeta_bytes(k, v)
	if !ok {
		return fmt.Errorf("bogus meta row: %q -> %q", k, v)
	}
	return c.mergeBlobMeta(bm)
}

func (c *Corpus) mergeBlobMeta(bm camtypes.BlobMeta) error {
	meta := corpusBlobMetaFrom(bm)
	id, dup := c.blobs.add(meta)
	if dup {
		panic("dup blob seen")
	}
	if !c.building {
		// Live mutations may introduce metadata after a reference was cached.
		// Discard the decoding cache so future parses use the metadata's Ref.
		// Startup scans load all metadata first, so their cache stays valid.
		c.brOfStr = nil
	}
	c.sumBlobBytes += int64(bm.Size)
	if camliType := meta.camliType.value(); camliType != "" {
		c.camBlobs[camliType] = append(c.camBlobs[camliType], id)
	}
	return nil
}

func (c *Corpus) mergeSignerKeyIdRow(k, v []byte) error {
	br, ok := c.blobParse(k[len("signerkeyid:"):])
	if !ok {
		return fmt.Errorf("bogus signerid row: %q -> %q", k, v)
	}
	c.keyId[br] = string(v)
	return nil
}

func (c *Corpus) mergeClaimRow(k, v []byte) error {
	_, err := c.mergeClaimRowWithFixup(k, v, true)
	return err
}

// mergeClaimRowWithFixup can defer replay until all children in an envelope
// have been merged, avoiding quadratic work for out-of-order child rows.
func (c *Corpus) mergeClaimRowWithFixup(k, v []byte, fixup bool) (blob.Ref, error) {
	cl, ok := c.kvClaimCompact(k, v)
	if !ok {
		return blob.Ref{}, fmt.Errorf("bogus claim row: %q -> %q", k, v)
	}
	pnMeta := c.metaByID(cl.permanodeID)
	if pnMeta == nil || !pnMeta.Ref.Valid() {
		return blob.Ref{}, fmt.Errorf("bogus claim row: %q -> %q", k, v)
	}

	pn := pnMeta.Ref
	pm, ok := c.permanodes[pn]
	if !ok {
		pm = new(PermanodeMeta)
		c.permanodes[pn] = pm
	}
	pcl := c.allocClaim(cl)
	pm.Claims = append(pm.Claims, pcl)
	if !c.building && fixup {
		// Unless we're still starting up (at which we sort at
		// the end instead), keep claims sorted and attrs in sync.
		if err := pm.fixupLastClaim(c, &c.claimAttrs, c.IsDeleted); err != nil {
			return blob.Ref{}, err
		}
	}

	if vbr, ok := c.blobParseOwnedString(cl.value); ok {
		c.claimBack[vbr] = append(c.claimBack[vbr], pcl)
	}
	if nodeTypeID, ok := c.claimAttrs.lookup("camliNodeType"); ok && cl.attr == nodeTypeID {
		nodes := c.permanodesSetByNodeType[cl.value]
		if nodes == nil {
			nodes = make(set.Set[blob.Ref])
			c.permanodesSetByNodeType[cl.value] = nodes
		}
		nodes.Add(pn)
	}
	return pn, nil
}

func (c *Corpus) mergeFileInfoRow(k, v []byte) error {
	// fileinfo|sha1-579f7f246bd420d486ddeb0dadbb256cfaf8bf6b" "5|some-stuff.txt|"
	pipe := bytes.IndexByte(k, '|')
	if pipe < 0 {
		return fmt.Errorf("unexpected fileinfo key %q", k)
	}
	br, ok := c.blobParse(k[pipe+1:])
	if !ok {
		return fmt.Errorf("unexpected fileinfo blobref in key %q", k)
	}

	// TODO: could at least use strutil.ParseUintBytes to not stringify and retain
	// the length bytes of v.
	c.ss = strutil.AppendSplitN(c.ss[:0], string(v), "|", 4)
	if len(c.ss) != 3 && len(c.ss) != 4 {
		return fmt.Errorf("unexpected fileinfo value %q", v)
	}
	size, err := strconv.ParseInt(c.ss[0], 10, 64)
	if err != nil {
		return fmt.Errorf("unexpected fileinfo value %q", v)
	}
	var wholeRef blob.Ref
	if len(c.ss) == 4 && c.ss[3] != "" { // checking for "" because of special files such as symlinks.
		var ok bool
		wholeRef, ok = c.blobParseString(urld(c.ss[3]))
		if !ok {
			return fmt.Errorf("invalid wholeRef blobref in value %q for fileinfo key %q", v, k)
		}
	}
	c.mutateFileInfo(br, func(fi *camtypes.FileInfo) {
		fi.Size = size
		fi.FileName = c.str(urld(c.ss[1]))
		fi.MIMEType = c.str(urld(c.ss[2]))
		fi.WholeRef = wholeRef
	})
	if first, ok := c.fileOfSize[size]; !ok {
		c.fileOfSize[size] = br
	} else if first != br && (c.building || !slices.Contains(c.moreFilesOfSize[size], br)) {
		// While building, each fileinfo row is merged once, so
		// skip the search, which is slow for common sizes.
		c.moreFilesOfSize[size] = append(c.moreFilesOfSize[size], br)
	}
	return nil
}

func (c *Corpus) mergeStaticDirChildRow(k, v []byte) error {
	// dirchild|sha1-dir|sha1-child" "1"
	// strip the key name
	sk := k[len(keyStaticDirChild.name)+1:]
	pipe := bytes.IndexByte(sk, '|')
	if pipe < 0 {
		return fmt.Errorf("invalid dirchild key %q, missing second pipe", k)
	}
	parent, ok := c.blobParse(sk[:pipe])
	if !ok {
		return fmt.Errorf("invalid dirchild parent blobref in key %q", k)
	}
	child, ok := c.blobParse(sk[pipe+1:])
	if !ok {
		return fmt.Errorf("invalid dirchild child blobref in key %q", k)
	}
	children, ok := c.dirChildren[parent]
	if !ok {
		children = make(map[blob.Ref]struct{})
	}
	children[child] = struct{}{}
	c.dirChildren[parent] = children
	parents, ok := c.fileParents[child]
	if !ok {
		parents = make(map[blob.Ref]struct{})
	}
	parents[parent] = struct{}{}
	c.fileParents[child] = parents
	return nil
}

func (c *Corpus) mergeFileTimesRow(k, v []byte) error {
	if len(v) == 0 {
		return nil
	}
	// "filetimes|sha1-579f7f246bd420d486ddeb0dadbb256cfaf8bf6b" "1970-01-01T00%3A02%3A03Z"
	pipe := bytes.IndexByte(k, '|')
	if pipe < 0 {
		return fmt.Errorf("unexpected fileinfo key %q", k)
	}
	br, ok := c.blobParse(k[pipe+1:])
	if !ok {
		return fmt.Errorf("unexpected filetimes blobref in key %q", k)
	}
	c.ss = strutil.AppendSplitN(c.ss[:0], urld(string(v)), ",", -1)
	times := c.ss
	c.mutateFileInfo(br, func(fi *camtypes.FileInfo) {
		updateFileInfoTimes(fi, times)
	})
	return nil
}

func (c *Corpus) mutateFileInfo(br blob.Ref, fn func(*camtypes.FileInfo)) {
	fi := c.files[br] // use zero value if not present
	fn(&fi)
	c.files[br] = fi
}

func (c *Corpus) mergeImageSizeRow(k, v []byte) error {
	br, okk := c.blobParse(k[len("imagesize|"):])
	ii, okv := kvImageInfo(v)
	if !okk || !okv {
		return fmt.Errorf("bogus row %q = %q", k, v)
	}
	c.imageInfo[br] = ii
	return nil
}

var sha1Prefix = []byte("sha1-")

// "wholetofile|sha1-17b53c7c3e664d3613dfdce50ef1f2a09e8f04b5|sha1-fb88f3eab3acfcf3cfc8cd77ae4366f6f975d227" -> "1"
func (c *Corpus) mergeWholeToFileRow(k, v []byte) error {
	pair := k[len("wholetofile|"):]
	pipe := bytes.IndexByte(pair, '|')
	if pipe < 0 {
		return fmt.Errorf("bogus row %q = %q", k, v)
	}
	wholeRef, ok1 := c.blobParse(pair[:pipe])
	fileRef, ok2 := c.blobParse(pair[pipe+1:])
	if !ok1 || !ok2 {
		return fmt.Errorf("bogus row %q = %q", k, v)
	}
	c.fileWholeRef[fileRef] = wholeRef
	if first, ok := c.fileOfWholeRef[wholeRef]; !ok {
		c.fileOfWholeRef[wholeRef] = fileRef
	} else if first != fileRef && !slices.Contains(c.moreFilesOfWholeRef[wholeRef], fileRef) {
		c.moreFilesOfWholeRef[wholeRef] = append(c.moreFilesOfWholeRef[wholeRef], fileRef)
	}
	if c.building && !c.hasLegacySHA1 {
		if bytes.HasPrefix(pair, sha1Prefix) {
			c.hasLegacySHA1 = true
		}
	}
	return nil
}

// "filedigests|sha224-…" = "crc32-cbf43926|md5-…|sha1-…|sha224-…|sha256-…"
func (c *Corpus) mergeFileDigestsRow(k, v []byte) error {
	wholeRef, ok := c.blobParse(k[len(keyFileDigests.name)+1:])
	if !ok {
		return fmt.Errorf("bogus row %q = %q", k, v)
	}
	// Only the CRC-32, which is small, is kept in memory.
	if sum, ok := crc32OfDigests(parseDigestsValue(string(v))); ok {
		c.crc32s[wholeRef] = sum
	}
	return nil
}

// "mediatag|sha1-2b219be9d9691b4f8090e7ee2690098097f59566|album" = "Some+Album+Name"
func (c *Corpus) mergeMediaTag(k, v []byte) error {
	f := strings.Split(string(k), "|")
	if len(f) != 3 {
		return fmt.Errorf("unexpected key %q", k)
	}
	wholeRef, ok := c.blobParseString(f[1])
	if !ok {
		return fmt.Errorf("failed to parse wholeref from key %q", k)
	}
	tm, ok := c.mediaTags[wholeRef]
	if !ok {
		tm = make(map[string]string)
		c.mediaTags[wholeRef] = tm
	}
	tag, val := c.str(f[2]), c.str(urld(string(v)))
	tm[tag] = val
	if tag == MediaTagContentIdentifier && !slices.Contains(c.livePhotos[val], wholeRef) {
		c.livePhotos[val] = append(c.livePhotos[val], wholeRef)
	}
	return nil
}

// "exifgps|sha1-17b53c7c3e664d3613dfdce50ef1f2a09e8f04b5" -> "-122.39897155555556|37.61952208333334"
func (c *Corpus) mergeEXIFGPSRow(k, v []byte) error {
	wholeRef, ok := c.blobParse(k[len("exifgps|"):])
	pipe := bytes.IndexByte(v, '|')
	if pipe < 0 || !ok {
		return fmt.Errorf("bogus row %q = %q", k, v)
	}
	lat, err := strconv.ParseFloat(string(v[:pipe]), 64)
	long, err1 := strconv.ParseFloat(string(v[pipe+1:]), 64)
	if err != nil || err1 != nil {
		if err != nil {
			c.printf("index: bogus latitude in value of row %q = %q", k, v)
		} else {
			c.printf("index: bogus longitude in value of row %q = %q", k, v)
		}
		return nil
	}
	c.gps[wholeRef] = latLong{lat, long}
	return nil
}

// Only IFD0's Make and Model describe the main image's camera. In particular,
// don't confuse thumbnail tags or legacy directory byte offsets with IFD0.
func (c *Corpus) mergeEXIFTagRow(k, v []byte) error {
	f := strings.Split(string(k), "|")
	if len(f) != 4 {
		return fmt.Errorf("unexpected exiftag key %q", k)
	}
	if f[2] != strconv.Itoa(exifIFD0) || (f[3] != "010f" && f[3] != "0110") {
		return nil
	}
	const prefix = "string|1|"
	if !bytes.HasPrefix(v, []byte(prefix)) {
		return nil
	}
	wholeRef, ok := c.blobParseString(f[1])
	if !ok {
		return fmt.Errorf("failed to parse wholeref from exiftag key %q", k)
	}
	value, err := url.QueryUnescape(string(v[len(prefix):]))
	if err != nil {
		c.printf("index: bogus EXIF string in value of row %q = %q", k, v)
		return nil
	}
	// Cameras commonly pad ASCII strings with spaces and/or NUL bytes.
	value = c.str(strings.TrimFunc(value, func(r rune) bool {
		return r == 0 || unicode.IsSpace(r)
	}))
	info := c.camera[wholeRef]
	if f[3] == "010f" {
		info.make = value
	} else {
		info.model = value
	}
	if info.make == "" && info.model == "" {
		delete(c.camera, wholeRef)
	} else {
		c.camera[wholeRef] = info
	}
	return nil
}

// blobParse parses a row reference, reusing its cached text and the canonical
// metadata Ref when present. It mutates the corpus and requires exclusive
// access; holding only the parent index's RLock is not sufficient.
// Metadata row keys bypass this cache because they are normally parsed once.
func (c *Corpus) blobParse(v []byte) (br blob.Ref, ok bool) {
	bm, ok := c.blobMetaParse(v)
	if !ok {
		return blob.Ref{}, false
	}
	return bm.Ref, true
}

func (c *Corpus) blobMetaParse(v []byte) (bm *corpusBlobMeta, ok bool) {
	bm, _, ok = c.blobMetaParseID(v)
	return bm, ok
}

func (c *Corpus) blobMetaParseID(v []byte) (bm *corpusBlobMeta, id uint32, ok bool) {
	if id, ok := c.brOfStr[string(v)]; ok {
		return c.metaByID(id), id, true
	}
	br, ok := blob.ParseBytes(v)
	if !ok {
		return nil, 0, false
	}
	bm, id = c.metaForRef(br)
	if id&extraMetaIDFlag == 0 {
		c.brInterns++
	}
	if c.brOfStr == nil {
		c.brOfStr = make(map[string]uint32)
	}
	c.brOfStr[string(v)] = id
	return bm, id, true
}

// blobMetaParseUncached is like blobMetaParse without adding the text to the
// string cache. Use it for references that are normally unique, such as each
// claim's own blob reference, so the temporary cache does not retain every
// scanned row's text.
func (c *Corpus) blobMetaParseUncached(v []byte) (bm *corpusBlobMeta, ok bool) {
	br, ok := blob.ParseBytes(v)
	if !ok {
		return nil, false
	}
	if bm = c.blobs.get(br); bm != nil {
		c.brInterns++
		return bm, true
	}
	return &corpusBlobMeta{Ref: br}, true
}

// blobParseString shares blobParse's cache without copying strings on hits.
// Like blobParse, it mutates the corpus and requires exclusive access.
// Clone only successful misses: s may be a substring of a much larger row.
func (c *Corpus) blobParseString(s string) (br blob.Ref, ok bool) {
	bm, ok := c.blobMetaParseString(s)
	if !ok {
		return blob.Ref{}, false
	}
	return bm.Ref, true
}

func (c *Corpus) blobMetaParseString(s string) (bm *corpusBlobMeta, ok bool) {
	if id, ok := c.brOfStr[s]; ok {
		return c.metaByID(id), true
	}
	br, ok := blob.Parse(s)
	if !ok {
		return nil, false
	}
	bm, id := c.metaForRef(br)
	if id&extraMetaIDFlag == 0 {
		c.brInterns++
	}
	if c.brOfStr == nil {
		c.brOfStr = make(map[string]uint32)
	}
	c.brOfStr[strings.Clone(s)] = id
	return bm, true
}

// blobParseOwnedString is like blobParseString for a string whose backing
// storage is already owned by the corpus and may be cached without cloning.
func (c *Corpus) blobParseOwnedString(s string) (br blob.Ref, ok bool) {
	bm, ok := c.blobMetaParseOwnedString(s)
	if !ok {
		return blob.Ref{}, false
	}
	return bm.Ref, true
}

func (c *Corpus) blobMetaParseOwnedString(s string) (bm *corpusBlobMeta, ok bool) {
	if id, ok := c.brOfStr[s]; ok {
		return c.metaByID(id), true
	}
	br, ok := blob.Parse(s)
	if !ok {
		return nil, false
	}
	bm, id := c.metaForRef(br)
	if id&extraMetaIDFlag == 0 {
		c.brInterns++
	}
	if c.brOfStr == nil {
		c.brOfStr = make(map[string]uint32)
	}
	c.brOfStr[s] = id
	return bm, true
}

// str returns s, interned.
func (c *Corpus) str(s string) string {
	if s == "" {
		return ""
	}
	if s, ok := c.strs[s]; ok {
		return s
	}
	if c.strs == nil {
		c.strs = make(map[string]string)
	}
	c.strs[s] = s
	return s
}

// strB returns string(b), interned.
func (c *Corpus) strB(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if s, ok := c.strs[string(b)]; ok {
		return s
	}
	if c.strs == nil {
		c.strs = make(map[string]string)
	}
	s := string(b)
	c.strs[s] = s
	return s
}

// br returns br, interned.
func (c *Corpus) br(br blob.Ref) blob.Ref {
	if bm := c.blobs.get(br); bm != nil {
		c.brInterns++
		return bm.Ref
	}
	return br
}

// *********** Reading from the corpus

// EnumerateCamliBlobs calls fn for all known meta blobs.
//
// If camType is not empty, it specifies a filter for which meta blob
// types to call fn for. If empty, all are emitted.
//
// If fn returns false, iteration ends.
func (c *Corpus) EnumerateCamliBlobs(camType schema.CamliType, fn func(camtypes.BlobMeta) bool) {
	if camType != "" {
		for _, id := range c.camBlobs[camType] {
			if !fn(c.blobs.meta(id).blobMeta()) {
				return
			}
		}
		return
	}
	for _, ids := range c.camBlobs {
		for _, id := range ids {
			if !fn(c.blobs.meta(id).blobMeta()) {
				return
			}
		}
	}
}

// EnumerateBlobMeta calls fn for all known meta blobs in an undefined
// order.
// If fn returns false, iteration ends.
func (c *Corpus) EnumerateBlobMeta(fn func(camtypes.BlobMeta) bool) {
	c.blobs.forEach(func(bm *corpusBlobMeta) bool {
		return fn(bm.blobMeta())
	})
}

// pnAndTime is a value type wrapping a permanode blobref and its modtime.
// It's used by EnumeratePermanodesLastModified and EnumeratePermanodesCreated.
type pnAndTime struct {
	pn blob.Ref
	t  time.Time
}

type byPermanodeTime []pnAndTime

func (s byPermanodeTime) Len() int      { return len(s) }
func (s byPermanodeTime) Swap(i, j int) { s[i], s[j] = s[j], s[i] }
func (s byPermanodeTime) Less(i, j int) bool {
	if s[i].t.Equal(s[j].t) {
		return s[i].pn.Less(s[j].pn)
	}
	return s[i].t.Before(s[j].t)
}

type lazySortedPermanodes struct {
	c      *Corpus
	pnTime func(blob.Ref) (time.Time, bool) // returns permanode's time (if any) to sort on

	mu                  sync.Mutex  // guards sortedCache and ofGen
	sortedCache         []pnAndTime // nil if invalidated
	sortedCacheReversed []pnAndTime // nil if invalidated
	ofGen               int64       // the Corpus.gen from which sortedCache was built
}

func reversedCopy(original []pnAndTime) []pnAndTime {
	l := len(original)
	reversed := make([]pnAndTime, l)
	for k, v := range original {
		reversed[l-1-k] = v
	}
	return reversed
}

func (lsp *lazySortedPermanodes) sorted(reverse bool) []pnAndTime {
	lsp.mu.Lock()
	defer lsp.mu.Unlock()
	if lsp.ofGen == lsp.c.gen {
		// corpus hasn't changed -> caches are still valid, if they exist.
		if reverse {
			if lsp.sortedCacheReversed != nil {
				return lsp.sortedCacheReversed
			}
			if lsp.sortedCache != nil {
				// using sortedCache to quickly build sortedCacheReversed
				lsp.sortedCacheReversed = reversedCopy(lsp.sortedCache)
				return lsp.sortedCacheReversed
			}
		}
		if !reverse {
			if lsp.sortedCache != nil {
				return lsp.sortedCache
			}
			if lsp.sortedCacheReversed != nil {
				// using sortedCacheReversed to quickly build sortedCache
				lsp.sortedCache = reversedCopy(lsp.sortedCacheReversed)
				return lsp.sortedCache
			}
		}
	}
	// invalidate the caches
	lsp.sortedCache = nil
	lsp.sortedCacheReversed = nil
	pns := make([]pnAndTime, 0, len(lsp.c.permanodes))
	for pn := range lsp.c.permanodes {
		if lsp.c.IsDeleted(pn) {
			continue
		}
		if pt, ok := lsp.pnTime(pn); ok {
			pns = append(pns, pnAndTime{pn, pt})
		}
	}
	// and rebuild one of them
	if reverse {
		sort.Sort(sort.Reverse(byPermanodeTime(pns)))
		lsp.sortedCacheReversed = pns
	} else {
		sort.Sort(byPermanodeTime(pns))
		lsp.sortedCache = pns
	}
	lsp.ofGen = lsp.c.gen
	return pns
}

func (c *Corpus) enumeratePermanodes(fn func(camtypes.BlobMeta) bool, pns []pnAndTime) {
	for _, cand := range pns {
		bm := c.blobs.get(cand.pn)
		if bm == nil {
			continue
		}
		if !fn(bm.blobMeta()) {
			return
		}
	}
}

// EnumeratePermanodesLastModified calls fn for all permanodes, sorted by most recently modified first.
// Iteration ends prematurely if fn returns false.
func (c *Corpus) EnumeratePermanodesLastModified(fn func(camtypes.BlobMeta) bool) {
	c.enumeratePermanodes(fn, c.permanodesByModtime.sorted(true))
}

// EnumeratePermanodesCreated calls fn for all permanodes.
// They are sorted using the contents creation date if any, the permanode modtime
// otherwise, and in the order specified by newestFirst.
// Iteration ends prematurely if fn returns false.
func (c *Corpus) EnumeratePermanodesCreated(fn func(camtypes.BlobMeta) bool, newestFirst bool) {
	c.enumeratePermanodes(fn, c.permanodesByTime.sorted(newestFirst))
}

// EnumeratePermanodesLastModifiedIn is like EnumeratePermanodesLastModified,
// but only for the permanodes among pns, which must not contain duplicates.
// Its cost depends on len(pns), not on the number of permanodes.
func (c *Corpus) EnumeratePermanodesLastModifiedIn(fn func(camtypes.BlobMeta) bool, pns []blob.Ref) {
	c.enumeratePermanodesIn(fn, pns, c.permanodesByModtime, true)
}

// EnumeratePermanodesCreatedIn is like EnumeratePermanodesCreated, but
// only for the permanodes among pns, which must not contain duplicates.
// Its cost depends on len(pns), not on the number of permanodes.
func (c *Corpus) EnumeratePermanodesCreatedIn(fn func(camtypes.BlobMeta) bool, pns []blob.Ref, newestFirst bool) {
	c.enumeratePermanodesIn(fn, pns, c.permanodesByTime, newestFirst)
}

// enumeratePermanodesIn calls fn for the permanodes among pns that
// lsp.sorted(reverse) would include, in the same order.
func (c *Corpus) enumeratePermanodesIn(fn func(camtypes.BlobMeta) bool, pns []blob.Ref, lsp *lazySortedPermanodes, reverse bool) {
	sorted := make([]pnAndTime, 0, len(pns))
	for _, pn := range pns {
		if _, ok := c.permanodes[pn]; !ok || c.IsDeleted(pn) {
			continue
		}
		if pt, ok := lsp.pnTime(pn); ok {
			sorted = append(sorted, pnAndTime{pn, pt})
		}
	}
	if reverse {
		sort.Sort(sort.Reverse(byPermanodeTime(sorted)))
	} else {
		sort.Sort(byPermanodeTime(sorted))
	}
	c.enumeratePermanodes(fn, sorted)
}

// EnumerateSingleBlob calls fn with br's BlobMeta if br exists in the corpus.
func (c *Corpus) EnumerateSingleBlob(fn func(camtypes.BlobMeta) bool, br blob.Ref) {
	if bm := c.blobs.get(br); bm != nil {
		fn(bm.blobMeta())
	}
}

// EnumeratePermanodesByNodeTypes enumerates over all permanodes that might
// have one of the provided camliNodeType values, calling fn for each. If fn returns false,
// enumeration ends.
func (c *Corpus) EnumeratePermanodesByNodeTypes(fn func(camtypes.BlobMeta) bool, camliNodeTypes []string) {
	for _, t := range camliNodeTypes {
		set := c.permanodesSetByNodeType[t]
		for br := range set {
			if bm := c.blobs.get(br); bm != nil {
				if !fn(bm.blobMeta()) {
					return
				}
			}
		}
	}
}

func (c *Corpus) GetBlobMeta(ctx context.Context, br blob.Ref) (camtypes.BlobMeta, error) {
	bm := c.blobs.get(br)
	if bm == nil {
		return camtypes.BlobMeta{}, os.ErrNotExist
	}
	return bm.blobMeta(), nil
}

func (c *Corpus) KeyId(ctx context.Context, signer blob.Ref) (string, error) {
	if v, ok := c.keyId[signer]; ok {
		return v, nil
	}
	return "", sorted.ErrNotFound
}

func (c *Corpus) pnTimeAttr(pn blob.Ref, attr string) (t time.Time, ok bool) {
	if v := c.PermanodeAttrValue(pn, attr, time.Time{}, ""); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t, true
		}
	}
	return
}

// PermanodeTime returns the time of the content in permanode.
func (c *Corpus) PermanodeTime(pn blob.Ref) (t time.Time, ok bool) {
	// TODO(bradfitz): keep this time property cached on the permanode / files
	// TODO(bradfitz): finish implementing all these

	// Priorities:
	// -- Permanode explicit "camliTime" property
	// -- EXIF GPS time
	// -- Exif camera time - this one is actually already in the FileInfo,
	// because we use schema.FileTime (which returns the EXIF time, if available)
	// to index the time when receiving a file.
	// -- File time
	// -- File modtime
	// -- camliContent claim set time

	if t, ok = c.pnTimeAttr(pn, nodeattr.PaymentDueDate); ok {
		return
	}
	if t, ok = c.pnTimeAttr(pn, nodeattr.StartDate); ok {
		return
	}
	if t, ok = c.pnTimeAttr(pn, nodeattr.DateCreated); ok {
		return
	}
	var fi camtypes.FileInfo
	ccRef, ccTime, ok := c.pnCamliContent(pn)
	if ok {
		fi = c.files[ccRef]
	}
	if fi.Time != nil {
		return time.Time(*fi.Time), true
	}

	if t, ok = c.pnTimeAttr(pn, nodeattr.DatePublished); ok {
		return
	}
	if t, ok = c.pnTimeAttr(pn, nodeattr.DateModified); ok {
		return
	}
	if fi.ModTime != nil {
		return time.Time(*fi.ModTime), true
	}
	if ok {
		return ccTime, true
	}
	return time.Time{}, false
}

// PermanodeAnyTime returns the time that best qualifies the permanode.
// It tries content-specific times first, the permanode modtime otherwise.
func (c *Corpus) PermanodeAnyTime(pn blob.Ref) (t time.Time, ok bool) {
	if t, ok := c.PermanodeTime(pn); ok {
		return t, ok
	}
	return c.PermanodeModtime(pn)
}

func (c *Corpus) pnCamliContent(pn blob.Ref) (cc blob.Ref, t time.Time, ok bool) {
	// TODO(bradfitz): keep this property cached
	pm, ok := c.permanodes[pn]
	if !ok {
		return
	}
	camliContentID, hasCamliContent := c.claimAttrs.lookup("camliContent")
	if !hasCamliContent {
		return
	}
	for _, cl := range pm.Claims {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}
		if cl.attr != camliContentID {
			continue
		}
		// TODO: pass down the 'PermanodeConstraint.At' parameter, and then do: if cl.date.after(at) { continue }
		switch cl.typ {
		case claimTypeDelAttribute:
			cc = blob.Ref{}
			t = time.Time{}
		case claimTypeSetAttribute:
			cc = blob.ParseOrZero(cl.value)
			t = cl.date.time()
		}
	}
	return cc, t, cc.Valid()

}

// PermanodeModtime returns the latest modification time of the given
// permanode.
//
// The ok value is true only if the permanode is known and has any
// non-deleted claims. A deleted claim is ignored and neither its
// claim date nor the date of the delete claim affect the modtime of
// the permanode.
func (c *Corpus) PermanodeModtime(pn blob.Ref) (t time.Time, ok bool) {
	pm, ok := c.permanodes[pn]
	if !ok {
		return
	}

	// Note: We intentionally don't try to derive any information
	// (except the owner, elsewhere) from the permanode blob
	// itself. Even though the permanode blob sometimes has the
	// GPG signature time, we intentionally ignore it.
	for _, cl := range pm.Claims {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}
		if cl.date.after(t) {
			t = cl.date.time()
		}
	}
	return t, !t.IsZero()
}

// PermanodeAttrValue returns a single-valued attribute or "".
// signerFilter, if set, should be the GPG ID of a signer
// (e.g. 2931A67C26F5ABDA).
func (c *Corpus) PermanodeAttrValue(permaNode blob.Ref,
	attr string,
	at time.Time,
	signerFilter string) string {
	pm, ok := c.permanodes[permaNode]
	if !ok {
		return ""
	}
	var signerRefs SignerRefSet
	if signerFilter != "" {
		signerRefs, ok = c.signerRefs[signerFilter]
		if !ok {
			return ""
		}
	}

	if values, ok := pm.valuesAtSigner(at, signerFilter); ok {
		return values.first(attr)
	}

	return corpusClaimsAttrValue(c, &c.claimAttrs, c.liveClaims(pm.Claims), attr, at, signerRefs)
}

// permanodeAttrsOrClaims returns the best available source
// to query attr values of permaNode at the given time
// for the signerID, which is either:
// a. m that represents attr values for the parameters, or
// b. all claims of the permanode.
// Only one of m or claims will be non-nil.
//
// (m, nil) is returned if m represents attrValues
// valid for the specified parameters.
//
// (nil, claims) is returned if
// no cached attribute map is valid for the given time,
// because e.g. some claims are more recent than this time. In which
// case the caller should resort to query claims directly.
//
// (nil, nil) is returned if the permaNode does not exist,
// or permaNode exists and signerID is valid,
// but permaNode has no attributes for it.
//
// The returned values must not be changed by the caller.
func (c *Corpus) permanodeAttrsOrClaims(permaNode blob.Ref,
	at time.Time, signerID string) (m attrValues, attrsOK bool, claims []*corpusClaim) {

	pm, ok := c.permanodes[permaNode]
	if !ok {
		return attrValues{}, false, nil
	}

	m, attrsOK = pm.valuesAtSigner(at, signerID)
	if attrsOK {
		return m, true, nil
	}
	return attrValues{}, false, c.liveClaims(pm.Claims)
}

// AppendPermanodeAttrValues appends to dst all the values for the attribute
// attr set on permaNode.
// signerFilter, if set, should be the GPG ID of a signer (e.g. 2931A67C26F5ABDA).
// dst must start with length 0 (laziness, mostly)
func (c *Corpus) AppendPermanodeAttrValues(dst []string,
	permaNode blob.Ref,
	attr string,
	at time.Time,
	signerFilter string) []string {
	if len(dst) > 0 {
		panic("len(dst) must be 0")
	}
	pm, ok := c.permanodes[permaNode]
	if !ok {
		return dst
	}
	var signerRefs SignerRefSet
	if signerFilter != "" {
		signerRefs, ok = c.signerRefs[signerFilter]
		if !ok {
			return dst
		}
	}
	if values, ok := pm.valuesAtSigner(at, signerFilter); ok {
		return values.appendValues(dst, attr)
	}
	attrID, hasAttr := c.claimAttrs.lookup(attr)
	if !hasAttr {
		return dst
	}
	if at.IsZero() {
		at = time.Now()
	}
	for _, cl := range pm.Claims {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}
		if cl.attr != attrID || cl.date.after(at) {
			continue
		}
		if len(signerRefs) > 0 && !signerRefs.blobMatches(c.metaByID(cl.signerID).ref()) {
			continue
		}
		switch cl.typ {
		case claimTypeDelAttribute:
			if cl.value == "" {
				dst = dst[:0] // delete all
			} else {
				for i := 0; i < len(dst); i++ {
					v := dst[i]
					if v == cl.value {
						copy(dst[i:], dst[i+1:])
						dst = dst[:len(dst)-1]
						i--
					}
				}
			}
		case claimTypeSetAttribute:
			dst = append(dst[:0], cl.value)
		case claimTypeAddAttribute:
			dst = append(dst, cl.value)
		}
	}
	return dst
}

func (c *Corpus) AppendClaims(ctx context.Context, dst []camtypes.Claim, permaNode blob.Ref,
	signerFilter string,
	attrFilter string) ([]camtypes.Claim, error) {
	pm, ok := c.permanodes[permaNode]
	if !ok {
		return nil, nil
	}

	var signerRefs SignerRefSet
	if signerFilter != "" {
		signerRefs, ok = c.signerRefs[signerFilter]
		if !ok {
			return dst, nil
		}
	}

	var attrID uint32
	if attrFilter != "" {
		var hasAttr bool
		if attrID, hasAttr = c.claimAttrs.lookup(attrFilter); !hasAttr {
			return dst, nil
		}
	}
	for _, cl := range pm.Claims {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}

		if len(signerRefs) > 0 && !signerRefs.blobMatches(c.metaByID(cl.signerID).ref()) {
			continue
		}

		if attrFilter != "" && cl.attr != attrID {
			continue
		}
		dst = append(dst, c.materializeClaim(cl))
	}
	return dst, nil
}

func (c *Corpus) GetFileInfo(ctx context.Context, fileRef blob.Ref) (fi camtypes.FileInfo, err error) {
	fi, ok := c.files[fileRef]
	if !ok {
		err = os.ErrNotExist
	}
	return
}

// GetDirChildren returns the direct children (static-set entries) of the directory dirRef.
// It only returns an error if dirRef does not exist.
func (c *Corpus) GetDirChildren(ctx context.Context, dirRef blob.Ref) (map[blob.Ref]struct{}, error) {
	children, ok := c.dirChildren[dirRef]
	if !ok {
		if _, ok := c.files[dirRef]; !ok {
			return nil, os.ErrNotExist
		}
		return nil, nil
	}
	return children, nil
}

// GetParentDirs returns the direct parents (directories) of the file or directory childRef.
// It only returns an error if childRef does not exist.
func (c *Corpus) GetParentDirs(ctx context.Context, childRef blob.Ref) (map[blob.Ref]struct{}, error) {
	parents, ok := c.fileParents[childRef]
	if !ok {
		if _, ok := c.files[childRef]; !ok {
			return nil, os.ErrNotExist
		}
		return nil, nil
	}
	return parents, nil
}

func (c *Corpus) GetImageInfo(ctx context.Context, fileRef blob.Ref) (ii camtypes.ImageInfo, err error) {
	ii, ok := c.imageInfo[fileRef]
	if !ok {
		err = os.ErrNotExist
	}
	return
}

func (c *Corpus) GetMediaTags(ctx context.Context, fileRef blob.Ref) (map[string]string, error) {
	wholeRef, ok := c.fileWholeRef[fileRef]
	if !ok {
		return nil, os.ErrNotExist
	}
	tags, ok := c.mediaTags[wholeRef]
	if !ok {
		return nil, os.ErrNotExist
	}
	return tags, nil
}

func (c *Corpus) GetWholeRef(ctx context.Context, fileRef blob.Ref) (wholeRef blob.Ref, ok bool) {
	wholeRef, ok = c.fileWholeRef[fileRef]
	return
}

// AppendFilesOfWholeRef appends to dst the file schemas indexed as having
// the contents wholeRef, in an undefined order. Since a file schema can
// be indexed under more than one wholeRef (such as both a legacy SHA-1
// and a SHA-224 digest), GetWholeRef might not return wholeRef for all
// of them.
func (c *Corpus) AppendFilesOfWholeRef(dst []blob.Ref, wholeRef blob.Ref) []blob.Ref {
	first, ok := c.fileOfWholeRef[wholeRef]
	if !ok {
		return dst
	}
	dst = append(dst, first)
	return append(dst, c.moreFilesOfWholeRef[wholeRef]...)
}

// AppendFilesOfSize appends to dst the file and directory schemas
// indexed with the given size, in an undefined order. A directory's
// size is its number of entries.
func (c *Corpus) AppendFilesOfSize(dst []blob.Ref, size int64) []blob.Ref {
	first, ok := c.fileOfSize[size]
	if !ok {
		return dst
	}
	dst = append(dst, first)
	return append(dst, c.moreFilesOfSize[size]...)
}

// FileCRC32 returns the CRC-32 of the contents of the file fileRef, if
// it's indexed.
func (c *Corpus) FileCRC32(fileRef blob.Ref) (sum uint32, ok bool) {
	wholeRef, ok := c.fileWholeRef[fileRef]
	if !ok {
		return 0, false
	}
	sum, ok = c.crc32s[wholeRef]
	return sum, ok
}

func (c *Corpus) FileLatLong(fileRef blob.Ref) (lat, long float64, ok bool) {
	wholeRef, ok := c.fileWholeRef[fileRef]
	if !ok {
		return
	}
	ll, ok := c.gps[wholeRef]
	if !ok {
		return
	}
	return ll.lat, ll.long, true
}

// FileCamera returns the camera make and model of fileRef, from its
// EXIF data or, for videos, its QuickTime metadata.
// It reports ok if at least one of make or model is nonempty.
func (c *Corpus) FileCamera(fileRef blob.Ref) (make, model string, ok bool) {
	wholeRef, ok := c.fileWholeRef[fileRef]
	if !ok {
		return "", "", false
	}
	if info, ok := c.camera[wholeRef]; ok {
		return info.make, info.model, true
	}
	tags := c.mediaTags[wholeRef]
	make, model = tags[MediaTagMake], tags[MediaTagModel]
	return make, model, make != "" || model != ""
}

// LivePhotoPartners returns the Apple content identifier of fileRef, if
// any, and the other files with that identifier, sorted, by kind: for
// the still image of a Live Photo, its video, and vice versa. Files
// with the same contents as fileRef are not included.
func (c *Corpus) LivePhotoPartners(fileRef blob.Ref) (contentID string, stills, videos []blob.Ref) {
	wholeRef, ok := c.fileWholeRef[fileRef]
	if !ok {
		return "", nil, nil
	}
	contentID = c.mediaTags[wholeRef][MediaTagContentIdentifier]
	if contentID == "" {
		return "", nil, nil
	}
	var files []blob.Ref
	for _, wr := range c.livePhotos[contentID] {
		if wr != wholeRef {
			files = c.AppendFilesOfWholeRef(files, wr)
		}
	}
	for _, f := range files {
		switch mime := c.files[f].MIMEType; {
		case strings.HasPrefix(mime, "image/"):
			stills = append(stills, f)
		case strings.HasPrefix(mime, "video/"):
			videos = append(videos, f)
		}
	}
	sort.Sort(blob.ByRef(stills))
	sort.Sort(blob.ByRef(videos))
	return contentID, stills, videos
}

// ForeachClaim calls fn for each claim of permaNode.
// If at is zero, all claims are yielded.
// If at is non-zero, claims after that point are skipped.
// If fn returns false, iteration ends.
// Iteration is in an undefined order.
func (c *Corpus) ForeachClaim(permaNode blob.Ref, at time.Time, fn func(*camtypes.Claim) bool) {
	pm, ok := c.permanodes[permaNode]
	if !ok {
		return
	}
	for _, cl := range pm.Claims {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}
		if !at.IsZero() && cl.date.after(at) {
			continue
		}
		out := c.materializeClaim(cl)
		if !fn(&out) {
			return
		}
	}
}

// ForeachClaimBack calls fn for each claim with a value referencing br.
// If at is zero, all claims are yielded.
// If at is non-zero, claims after that point are skipped.
// If fn returns false, iteration ends.
// Iteration is in an undefined order.
func (c *Corpus) ForeachClaimBack(value blob.Ref, at time.Time, fn func(*camtypes.Claim) bool) {
	for _, cl := range c.claimBack[value] {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}
		if !at.IsZero() && cl.date.after(at) {
			continue
		}
		out := c.materializeClaim(cl)
		if !fn(&out) {
			return
		}
	}
}

// PermanodeHasAttrValue reports whether the permanode pn at
// time at (zero means now) has the given attribute with the given
// value. If the attribute is multi-valued, any may match.
func (c *Corpus) PermanodeHasAttrValue(pn blob.Ref, at time.Time, attr, val string) bool {
	pm, ok := c.permanodes[pn]
	if !ok {
		return false
	}
	if values, ok := pm.valuesAtSigner(at, ""); ok {
		return values.has(attr, val)
	}
	attrID, hasAttr := c.claimAttrs.lookup(attr)
	if !hasAttr {
		return false
	}
	if at.IsZero() {
		at = time.Now()
	}
	ret := false
	for _, cl := range pm.Claims {
		if c.IsDeleted(cl.blobRef.ref()) {
			continue
		}
		if cl.attr != attrID {
			continue
		}
		if cl.date.after(at) {
			break
		}
		switch cl.typ {
		case claimTypeDelAttribute:
			if cl.value == "" || cl.value == val {
				ret = false
			}
		case claimTypeSetAttribute:
			ret = cl.value == val
		case claimTypeAddAttribute:
			if cl.value == val {
				ret = true
			}
		}
	}
	return ret
}

// SetVerboseCorpusLogging controls corpus setup verbosity. It's on by default
// but used to disable verbose logging in tests.
func SetVerboseCorpusLogging(v bool) {
	logCorpusStats = v
}

// liveClaims filters deleted envelopes when a historical query cannot use the
// current attribute cache. Most indexes have no deletions and need no copy.
func (c *Corpus) liveClaims(claims []*corpusClaim) []*corpusClaim {
	if len(c.deletes) == 0 {
		return claims
	}
	var live []*corpusClaim
	for _, cl := range claims {
		if !c.IsDeleted(cl.blobRef.ref()) {
			live = append(live, cl)
		}
	}
	return live
}
