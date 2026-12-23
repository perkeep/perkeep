/*
Copyright 2012 The Perkeep Authors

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
	"testing"
	"time"

	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/blobserver"
	"perkeep.org/pkg/test"
	"perkeep.org/pkg/types/camtypes"
	"tailscale.com/util/set"
)

func ExpReverseTimeString(s string) string {
	return reverseTimeString(s)
}

func ExpUnreverseTimeString(s string) string {
	return unreverseTimeString(s)
}

func ExpNewCorpus() *Corpus {
	return newCorpus()
}

// newLoggingIndex returns an otherwise empty Index that logs to t.
func newLoggingIndex(t testing.TB) *Index {
	return &Index{Logger: test.NewLogger(t, "")}
}

// newLoggingCorpus returns a new Corpus that logs to t.
func newLoggingCorpus(t testing.TB) *Corpus {
	c := newCorpus()
	c.logger = test.NewLogger(t, "")
	return c
}

func (c *Corpus) Exp_mergeFileInfoRow(k, v string) error {
	return c.mergeFileInfoRow([]byte(k), []byte(v))
}

func (c *Corpus) Exp_files(br blob.Ref) camtypes.FileInfo {
	return c.files[br]
}

func ExpKvClaim(k, v string, blobParse func(string) (blob.Ref, bool)) (c camtypes.Claim, ok bool) {
	return kvClaim(k, v, blobParse)
}

func (c *Corpus) SetClaims(pn blob.Ref, claims []*camtypes.Claim) {
	pm := new(PermanodeMeta)
	for _, cl := range claims {
		cc, target := c.convertPublicClaim(cl)
		pcl := c.allocClaim(cc)
		if target != nil {
			if c.claimTargets == nil {
				c.claimTargets = make(map[*corpusClaim]*corpusBlobMeta)
			}
			c.claimTargets[pcl] = target
		}
		pm.Claims = append(pm.Claims, pcl)
	}
	pm.restoreInvariants(c.keyId, &c.claimAttrs)
	c.permanodes[pn] = pm
}

func (c *Corpus) Exp_AddKeyID(signerRef blob.Ref, signerID string) error {
	return c.addKeyID(&mutationMap{
		signerID:      signerID,
		signerBlobRef: signerRef,
	})
}

func (x *Index) WithNeededMapsForTest(f func(needs, neededBy map[blob.Ref][]blob.Ref, ready set.Set[blob.Ref])) {
	unlock := x.RLock()
	f(x.needs, x.neededBy, x.readyReindex.members)
	unlock()
}

func Exp_missingKey(have, missing blob.Ref) string {
	return keyMissing.Key(have, missing)
}

func Exp_schemaVersion() int { return requiredSchemaVersion }

func (x *Index) Exp_noteBlobIndexed(br blob.Ref) {
	x.Lock()
	defer x.Unlock()
	x.noteBlobIndexedLocked(br)
}

func (x *Index) Exp_AwaitAsyncIndexing(t *testing.T) {
	x.awaitReadyIdle()
}

type ExpPnAndTime pnAndTime

// Exp_LSPByTime returns the sorted cache lazySortedPermanodes for
// permanodesByTime (or the reverse sorted one).
func (c *Corpus) Exp_LSPByTime(reverse bool) []ExpPnAndTime {
	if c.permanodesByTime == nil {
		return nil
	}
	var pn []ExpPnAndTime
	if reverse {
		if c.permanodesByTime.sortedCacheReversed != nil {
			for _, v := range c.permanodesByTime.sortedCacheReversed {
				pn = append(pn, ExpPnAndTime(v))
			}
			return pn
		}
	} else {
		if c.permanodesByTime.sortedCache != nil {
			for _, v := range c.permanodesByTime.sortedCache {
				pn = append(pn, ExpPnAndTime(v))
			}
			return pn
		}
	}
	return nil
}

func (x *Index) Exp_BlobSource() blobserver.FetcherEnumerator {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.blobSource
}

var Exp_KeyRecentPermanode = keyRecentPermanode

func Exp_TypeOfKey(key string) string {
	return typeOfKey(key)
}

func Exp_ClaimsAttrValue(claims []camtypes.Claim, attr string, at time.Time) string {
	return claimsIntfAttrValue(claimSlice(claims), attr, at, nil)
}
