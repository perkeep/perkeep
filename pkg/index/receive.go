/*
Copyright 2011 The Perkeep Authors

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
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hjfreyer/taglib-go/taglib"
	"github.com/perkeep/goexif/exif"
	"github.com/perkeep/goexif/tiff"
	_ "go4.org/media/heif"
	"go4.org/readerutil"
	"go4.org/types"
	"perkeep.org/internal/blobsniffer"
	"perkeep.org/internal/images"
	"perkeep.org/internal/magic"
	"perkeep.org/internal/media"
	"perkeep.org/internal/media/quicktime"
	"perkeep.org/pkg/blob"
	"perkeep.org/pkg/blobserver"
	"perkeep.org/pkg/escape"
	"perkeep.org/pkg/jsonsign"
	"perkeep.org/pkg/schema"
	"perkeep.org/pkg/sorted"
	"tailscale.com/util/set"
)

func init() {
	t, err := time.Parse(time.RFC3339, msdosEpoch)
	if err != nil {
		panic(fmt.Sprintf("Cannot parse MSDOS epoch: %v", err))
	}
	msdosEpochTime = t
}

type mutationMap struct {
	// When the mutations are from a claim, signerBlobRef is the signer of the
	// claim, and signerID is its matching GPG key ID. They are copied out of kv because,
	// when adding the corresponding entries in the corpus, the signerBlobRef-signerID
	// relation needs to be known before the claim mutations themselves, so we need to
	// make sure the keySignerKeyID entry is always added first.
	signerBlobRef blob.Ref
	signerID      string
	kv            map[string]string // the keys and values we populate

	isSchema bool

	// We record if we get a delete claim, so we can update
	// the deletes cache right after committing the mutation.
	//
	// TODO(mpl): we only need to keep track of one claim so far,
	// but I chose a slice for when we need to do multi-claims?
	deletes []schema.Claim

	// deps are blobs that must be indexed before this blob can be
	// fully indexed, discovered from the index rather than from a
	// failed fetch (e.g. the target of a delete claim).
	deps []blob.Ref
}

func (mm *mutationMap) Set(k, v string) {
	if mm.kv == nil {
		mm.kv = make(map[string]string)
	}
	mm.kv[k] = v
}

func (mm *mutationMap) noteDelete(deleteClaim schema.Claim) {
	mm.deletes = append(mm.deletes, deleteClaim)
}

func blobsFilteringOut(v []blob.Ref, x blob.Ref) []blob.Ref {
	switch len(v) {
	case 0:
		return nil
	case 1:
		if v[0] == x {
			return nil
		}
		return v
	}
	nl := v[:0]
	for _, vb := range v {
		if vb != x {
			nl = append(nl, vb)
		}
	}
	return nl
}

func (ix *Index) indexBlob(ctx context.Context, br blob.Ref) error {
	rc, _, err := ix.blobSource.Fetch(ctx, br)
	if err != nil {
		return fmt.Errorf("index: failed to fetch %v for reindexing: %w", br, err)
	}
	return ix.indexFetched(ctx, blobserver.FetchedBlob{
		SizedRef: blob.SizedRef{Ref: br},
		Body:     rc,
	})
}

// indexFetched indexes a blob that blobserver.FetchAhead already fetched,
// closing its body even if indexing fails.
func (ix *Index) indexFetched(ctx context.Context, fb blobserver.FetchedBlob) error {
	if fb.Err != nil {
		return fmt.Errorf("index: failed to fetch %v for reindexing: %w", fb.SizedRef.Ref, fb.Err)
	}
	defer fb.Body.Close()
	if _, err := blobserver.Receive(ctx, ix, fb.SizedRef.Ref, fb.Body); err != nil {
		return err
	}
	return nil
}

// indexOp tracks dependency discovery during a ReceiveBlob call.
type indexOp struct {
	// indexed is the set of blobs that finished indexing while this
	// op was in progress. ix.mu must be held to access it.
	indexed set.Set[blob.Ref]
}

func (ix *Index) beginIndexOp() *indexOp {
	op := new(indexOp)
	ix.Lock()
	defer ix.Unlock()
	ix.inFlight.Make()
	ix.inFlight.Add(op)
	return op
}

func (ix *Index) endIndexOp(op *indexOp) {
	ix.Lock()
	defer ix.Unlock()
	ix.inFlight.Delete(op)
}

// enqueueReadyLocked queues br to be indexed again now that the blobs
// it depends on have been indexed, starting the worker that does so
// if it's not already running.
//
// ix.mu must be held.
func (ix *Index) enqueueReadyLocked(br blob.Ref) {
	ix.readyReindex.Add(br)
	if ix.readyWorkerDone == nil {
		done := make(chan struct{})
		ix.readyWorkerDone = done
		go ix.indexReadyBlobs(done)
	}
}

// indexReadyBlobs indexes the blobs in ix.readyReindex until it's empty,
// then closes done and returns.
func (ix *Index) indexReadyBlobs(done chan struct{}) {
	ctx := context.Background()
	for {
		ix.Lock()
		br, ok := ix.readyReindex.Pop()
		if !ok {
			ix.readyWorkerDone = nil
			close(done)
			ix.Unlock()
			return
		}
		// Pop removes membership before indexing so br can be queued for
		// another retry while it is being indexed.
		ix.Unlock()

		if verboseReindex {
			ix.printf("reindex: reindexing blob %v now that its dependencies are satisfied", br)
		}
		err := ix.indexBlob(ctx, br)
		if err != nil {
			ix.printf("out-of-order indexBlob(%v) = %v", br, err)
		}
		ix.Lock()
		if err != nil {
			ix.readyFailed.Make()
			ix.readyFailed.Add(br)
		} else {
			ix.readyFailed.Delete(br)
		}
		ix.Unlock()
	}
}

// awaitReadyIdle waits until there are no blobs waiting to be indexed
// by indexReadyBlobs.
func (ix *Index) awaitReadyIdle() {
	for {
		unlock := ix.RLock()
		done := ix.readyWorkerDone
		unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// noteBlobIndexedLocked records that br was just fully indexed, queueing
// the blobs that were only waiting for br to be indexed again.
//
// ix.mu must be held.
func (ix *Index) noteBlobIndexedLocked(br blob.Ref) {
	for op := range ix.inFlight {
		op.indexed.Make()
		op.indexed.Add(br)
	}
	for _, needer := range ix.neededBy[br] {
		newNeeds := blobsFilteringOut(ix.needs[needer], br)
		if len(newNeeds) == 0 {
			delete(ix.needs, needer)
			ix.enqueueReadyLocked(needer)
		} else {
			ix.needs[needer] = newNeeds
		}
	}
	delete(ix.neededBy, br)
}

// noteDepsLocked records that have, being indexed by op, can't be
// fully indexed until deps are. Deps that were indexed while op was in
// progress are skipped, as they were indexed too late for op to see
// them but too early to wake have up. If no deps remain, have is queued
// to be indexed again right away.
//
// ix.mu must be held.
func (ix *Index) noteDepsLocked(op *indexOp, have blob.Ref, deps []blob.Ref) error {
	for _, dep := range deps {
		if op.indexed.Contains(dep) {
			continue
		}
		if err := ix.noteNeededLocked(have, dep); err != nil {
			return err
		}
	}
	if len(ix.needs[have]) == 0 {
		ix.enqueueReadyLocked(have)
	}
	return nil
}

// removeAllMissingEdges cleans up persisted dependencies after br is indexed.
// ix.mu must be held, including while clearing hasMissing, so recording a new
// edge cannot race with cleanup.
func (ix *Index) removeAllMissingEdges(br blob.Ref) {
	if !ix.hasMissing.Contains(br) {
		return
	}
	var toDelete []string
	it := ix.queryPrefix(keyMissing, br)
	for it.Next() {
		toDelete = append(toDelete, it.Key())
	}
	if err := it.Close(); err != nil {
		ix.printf("Iterator close error: %v", err)
		return
	}
	if len(toDelete) > 0 {
		bm := ix.s.BeginBatch()
		for _, k := range toDelete {
			bm.Delete(k)
		}
		if err := ix.s.CommitBatch(bm); err != nil {
			ix.printf("Error deleting missing edges for %v: %v", br, err)
			return
		}
	}
	ix.hasMissing.Delete(br)
}

// A preparedBlob is a blob read and ready to commit to the index, or to
// record as waiting for missing dependencies.
type preparedBlob struct {
	sbr  blob.SizedRef
	skip bool // already indexed

	// Either mm holds the blob's rows to commit, or missingErr says
	// (errMissingDep) that missing, the blobs whose fetches failed, have
	// to be indexed first.
	mm         *mutationMap
	missing    []blob.Ref
	missingErr error
}

// prepareBlob reads blobRef's contents from source, and builds its rows,
// fetching the blobs that takes. It doesn't hold ix.mu (Issue 878).
func (ix *Index) prepareBlob(ctx context.Context, blobRef blob.Ref, source io.Reader) (preparedBlob, error) {
	sniffer := blobsniffer.Get(blobRef)
	// SchemaBlob parsing owns its decoded data and JSON. Nothing in the
	// mutation map or corpus retains this private sniffer's backing array.
	defer blobsniffer.Put(sniffer)
	written, err := copyWithBuffer(sniffer, source)
	if err != nil {
		return preparedBlob{}, err
	}
	p := preparedBlob{sbr: blob.SizedRef{Ref: blobRef, Size: uint32(written)}}

	// By default, return immediately if it looks like we already
	// have indexed this blob before.  But if the user has
	// CAMLI_REDO_INDEX_ON_RECEIVE set in their environment,
	// always index it. This is generally only useful when working
	// on the indexing code and retroactively indexing a subset of
	// content without forcing a global reindexing.
	//
	// A batched reindex skips the check: its session starts with no
	// rows and the reindex enumerates each blob once, so a blob is only
	// ever already indexed if a dependency retry gets to it twice, and
	// indexing it again is harmless. The lookup isn't free: it waits on
	// the session's lock, which is held while other workers commit.
	if _, ok := ix.s.(sorted.ReindexSession); ok {
		// Batched reindex; see above.
	} else if haveVal, haveErr := ix.s.Get("have:" + blobRef.String()); haveErr == nil {
		if strings.HasSuffix(haveVal, "|indexed") {
			if allowReindex, _ := strconv.ParseBool(os.Getenv("CAMLI_REDO_INDEX_ON_RECEIVE")); allowReindex {
				if debugEnv {
					ix.printf("index: reindexing %v", p.sbr)
				}
			} else {
				if debugEnv {
					ix.printf("index: ignoring upload of already-indexed %v", p.sbr)
				}
				p.skip = true
				return p, nil
			}
		}
	}

	sniffer.Parse()

	fetcher := &missTrackFetcher{
		fetcher: ix.blobSource,
	}

	// Read subsidiary blobs from source before acquiring ix.Lock (also issue 878).
	mm, err := ix.populateMutationMap(ctx, fetcher, blobRef, sniffer)
	if debugEnv {
		ix.printf("index of %v: mm=%v, err=%v", blobRef, mm, err)
	}
	if err != nil {
		if !errors.Is(err, errMissingDep) {
			return preparedBlob{}, err
		}
		fetcher.mu.Lock()
		defer fetcher.mu.Unlock()
		if len(fetcher.missing) == 0 {
			panic("errMissingDep happened, but no fetcher.missing recorded")
		}
		p.missing = slices.Clone(fetcher.missing)
		p.missingErr = err
		return p, nil
	}
	p.mm = mm
	return p, nil
}

// claimReceive waits until none of refs is being received by another
// ReceiveBlob or ReceiveBlobs call, and then claims them for the caller,
// until it calls release. A blob received twice at once is then indexed
// once, and its second receive skips it as already indexed (see
// prepareBlob). It returns ctx's error if ctx is done first.
//
// The caller mustn't claim more blobs, or wait for a call that might,
// before calling release.
func (ix *Index) claimReceive(ctx context.Context, refs []blob.Ref) (release func(), err error) {
	for {
		ix.receivingMu.Lock()
		var busy chan struct{}
		for _, br := range refs {
			if ch, ok := ix.receiving[br]; ok {
				busy = ch
				break
			}
		}
		if busy == nil {
			if ix.receiving == nil {
				ix.receiving = make(map[blob.Ref]chan struct{})
			}
			done := make(chan struct{})
			for _, br := range refs {
				ix.receiving[br] = done
			}
			ix.receivingMu.Unlock()
			return func() {
				ix.receivingMu.Lock()
				for _, br := range refs {
					delete(ix.receiving, br)
				}
				ix.receivingMu.Unlock()
				close(done)
			}, nil
		}
		ix.receivingMu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (ix *Index) ReceiveBlob(ctx context.Context, blobRef blob.Ref, source io.Reader) (blob.SizedRef, error) {
	release, err := ix.claimReceive(ctx, []blob.Ref{blobRef})
	if err != nil {
		return blob.SizedRef{}, err
	}
	defer release()

	// Remember completions during the source read too. A replica may index a
	// dependency before publishing its raw write; a later fetch can still miss it.
	op := ix.beginIndexOp()
	defer ix.endIndexOp(op)

	// Do not hold ix.mu while reading from source (Issue 878).
	p, err := ix.prepareBlob(ctx, blobRef, source)
	if err != nil {
		return blob.SizedRef{}, err
	}
	if p.skip {
		return p.sbr, nil
	}

	// In a batched reindex, commit before taking ix.mu, rather than with
	// it held: the reindex session serializes commits anyway, and
	// holding ix.mu while waiting for that would also hold up the other
	// workers' bookkeeping, which needs ix.mu. That's safe because a
	// batched reindex has no corpus to keep in step with the index's
	// rows, and because the commit still happens before the bookkeeping
	// below that wakes blobs waiting on this one, which may read its rows
	// (see populateDeleteClaim). A blob indexed between this one's reads
	// and its bookkeeping is caught by op.indexed, as before.
	committed := false
	if _, ok := ix.s.(sorted.ReindexSession); ok && p.mm != nil {
		if cerr := ix.commit(p.mm); cerr != nil {
			return blob.SizedRef{}, cerr
		}
		committed = true
	}

	ix.Lock()
	defer ix.Unlock()

	if p.missing != nil {
		if noteErr := ix.noteDepsLocked(op, blobRef, p.missing); noteErr != nil {
			return blob.SizedRef{}, fmt.Errorf("%w; and recording its missing dependencies failed: %w", p.missingErr, noteErr)
		}
		// Lie and say things are good. We've successfully
		// recorded that the blob isn't indexed, but we'll
		// reindex it later once the dependent blobs arrive.
		return p.sbr, nil
	}

	if !committed {
		if err := ix.commit(p.mm); err != nil {
			return blob.SizedRef{}, err
		}
	}
	if err := ix.finishLocked(ctx, op, blobRef, p.mm); err != nil {
		return blob.SizedRef{}, err
	}

	// TODO(bradfitz): log levels? These are generally noisy
	// (especially in tests, like search/handler_test), but I
	// could see it being useful in production. For now, disabled:
	//
	// mimeType := sniffer.MIMEType()
	// log.Printf("indexer: received %s; type=%v; truncated=%v", blobRef, mimeType, sniffer.IsTruncated())

	return p.sbr, nil
}

// finishLocked does the bookkeeping once br's rows, mm, are committed:
// signaling the SubscribeSchemaChanges channels if it's a schema blob,
// adding it to the corpus, and then either recording the blobs it still
// depends on, or recording that it's indexed, waking the blobs waiting
// for it.
//
// ix.mu must be held.
func (ix *Index) finishLocked(ctx context.Context, op *indexOp, br blob.Ref, mm *mutationMap) error {
	if mm.isSchema {
		// Signal first, because the steps below can fail, and the
		// blob's rows are already committed: search results may have
		// changed. A search that this starts needs ix.mu, which we
		// hold, so it won't run until the corpus has the blob too.
		for _, ch := range ix.schemaChangeSubs {
			select {
			case ch <- struct{}{}:
			default: // a signal is already pending
			}
		}
	}
	if c := ix.corpus; c != nil {
		if err := c.addBlob(ctx, br, mm); err != nil {
			return err
		}
	}
	if len(mm.deps) > 0 {
		// Partially indexed; mm says so in its "have:" row. As above,
		// we'll reindex it once its dependencies are indexed.
		return ix.noteDepsLocked(op, br, mm.deps)
	}
	ix.noteBlobIndexedLocked(br)
	ix.removeAllMissingEdges(br)
	return nil
}

// prepareConcurrency is how many blobs ReceiveBlobs prepares at once.
// Preparing a blob can mean reading others, such as a file schema blob's
// parts.
const prepareConcurrency = 8

// ReceiveBlobs implements blobserver.BlobsReceiver. It indexes each blob
// as ReceiveBlob does, but commits all their rows together, sharing one
// sync to disk.
//
// Blobs that depend on others in the same call can't see their rows
// when they're prepared, so they're recorded as waiting for them, and
// indexed again (by indexReadyBlobs) once the call has indexed those.
func (ix *Index) ReceiveBlobs(ctx context.Context, blobs []*blob.Blob) error {
	be := &blobserver.BlobsError{Op: "index"}
	if _, ok := ix.s.(sorted.ReindexSession); ok {
		// A batched reindex commits differently; see ReceiveBlob.
		for _, b := range blobs {
			r, err := b.ReadAll(ctx)
			if err == nil {
				_, err = ix.ReceiveBlob(ctx, b.Ref(), r)
			}
			be.Add(b.Ref(), err)
		}
		return be.OrNil()
	}

	refs := make([]blob.Ref, len(blobs))
	for i, b := range blobs {
		refs[i] = b.Ref()
	}
	release, err := ix.claimReceive(ctx, refs)
	if err != nil {
		return err
	}
	defer release()

	op := ix.beginIndexOp()
	defer ix.endIndexOp(op)

	preps := make([]preparedBlob, len(blobs))
	errs := make([]error, len(blobs))
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(len(blobs), prepareConcurrency) {
		wg.Go(func() {
			for i := range work {
				r, err := blobs[i].ReadAll(ctx)
				if err == nil {
					preps[i], err = ix.prepareBlob(ctx, blobs[i].Ref(), r)
				}
				errs[i] = err
			}
		})
	}
	for i := range blobs {
		work <- i
	}
	close(work)
	wg.Wait()

	var mms []*mutationMap
	for i, p := range preps {
		be.Add(blobs[i].Ref(), errs[i])
		if errs[i] == nil && !p.skip && p.mm != nil {
			mms = append(mms, p.mm)
		}
	}

	ix.Lock()
	defer ix.Unlock()
	if err := ix.commitAll(mms); err != nil {
		for i, p := range preps {
			if errs[i] == nil && !p.skip && p.mm != nil {
				be.Add(p.sbr.Ref, err)
			}
		}
	} else {
		// Finish the fully indexed blobs first, so that blobs in this
		// call depending on them, finished next, see them in op.indexed.
		for _, fully := range []bool{true, false} {
			for i, p := range preps {
				if errs[i] == nil && !p.skip && p.mm != nil && (len(p.mm.deps) == 0) == fully {
					be.Add(p.sbr.Ref, ix.finishLocked(ctx, op, p.sbr.Ref, p.mm))
				}
			}
		}
	}
	for i, p := range preps {
		if errs[i] == nil && p.missing != nil {
			if err := ix.noteDepsLocked(op, p.sbr.Ref, p.missing); err != nil {
				be.Add(p.sbr.Ref, fmt.Errorf("%w; and recording its missing dependencies failed: %w", p.missingErr, err))
			}
		}
	}
	return be.OrNil()
}

// hookBlobSource adds a receive hook to the blob hub of sto, the
// index's blob source, to index the blobs received into it; see
// indexReceived.
func (ix *Index) hookBlobSource(sto blobserver.Storage) {
	// Hubs are by storage, so it must be comparable, as a pointer is.
	if reflect.ValueOf(sto).Comparable() {
		blobserver.GetHub(sto).AddReceiveContentsHook(ix.indexReceived)
	}
}

// indexReceived is the index's receive hook on its blob source. It
// indexes the blobs received that are likely schema blobs before the
// receive returns, so that a search right after an upload finds what it
// uploaded. The others, like files' contents, are left to a sync to the
// index, which also catches up on blobs received while the server wasn't
// running this hook.
func (ix *Index) indexReceived(ctx context.Context, blobs []*blob.Blob) error {
	be := &blobserver.BlobsError{Op: "index"}
	var todo []*blob.Blob
	var refs []blob.Ref
	for _, b := range blobs {
		r, err := b.ReadAll(ctx)
		if err != nil {
			be.Add(b.Ref(), err)
			continue
		}
		// Check the first byte before copying the blob to check the
		// rest, as most blobs aren't JSON.
		if c, err := r.ReadByte(); err != nil || c != '{' {
			continue
		}
		r.Seek(0, io.SeekStart)
		contents, _ := io.ReadAll(r) // a bytes.Reader can't fail
		if schema.LikelySchemaBlob(contents) {
			todo = append(todo, b)
			refs = append(refs, b.Ref())
		}
	}
	if len(todo) > 0 {
		be.AddResult(refs, ix.ReceiveBlobs(ctx, todo))
	}
	return be.OrNil()
}

// commit writes the rows in mm to the index, and updates the deletes
// cache.
func (ix *Index) commit(mm *mutationMap) error {
	return ix.commitAll([]*mutationMap{mm})
}

// commitAll writes the rows in mms to the index in one batch, and then
// updates the deletes cache for them, in order.
func (ix *Index) commitAll(mms []*mutationMap) error {
	if len(mms) == 0 {
		return nil
	}
	// We want the update of the deletes cache to be atomic
	// with the transaction commit, so we lock here instead
	// of within updateDeletesCache.
	ix.deletes.Lock()
	defer ix.deletes.Unlock()
	bm := ix.s.BeginBatch()
	for _, mm := range mms {
		for k, v := range mm.kv {
			bm.Set(k, v)
		}
	}
	if err := ix.s.CommitBatch(bm); err != nil {
		return err
	}
	for _, mm := range mms {
		for _, cl := range mm.deletes {
			if err := ix.updateDeletesCache(cl); err != nil {
				return fmt.Errorf("Could not update the deletes cache after deletion from %v: %w", cl, err)
			}
		}
	}
	return nil
}

func (ix *Index) verifySignature(ctx context.Context, fetcher *missTrackFetcher, schemaBlob *schema.Blob) (*jsonsign.VerifyRequest, error) {
	tf := &trackErrorsFetcher{f: fetcher}
	vr := jsonsign.NewVerificationRequest(schemaBlob.JSON(), blob.NewSerialFetcher(ix.KeyFetcher, tf))
	_, err := vr.Verify(ctx)

	if err != nil {
		// TODO(bradfitz): ask if the vr.Err.(jsonsign.Error).IsPermanent() and retry
		// later if it's not permanent?
		if tf.allErrNotExist() {
			return nil, errMissingDep
		}
		return nil, err
	}

	return vr, nil
}

func (ix *Index) populateMutationMapForSchema(ctx context.Context, fetcher *missTrackFetcher, schemaBlob *schema.Blob, mm *mutationMap) error {
	switch schemaBlob.Type() {
	case schema.TypePermanode:
		_, err := ix.verifySignature(ctx, fetcher, schemaBlob)
		return err
	case schema.TypeClaim:
		vr, err := ix.verifySignature(ctx, fetcher, schemaBlob)
		if err != nil {
			return err
		}
		return ix.populateClaim(ctx, fetcher, schemaBlob, vr, mm)
	case schema.TypeFile:
		return ix.populateFile(ctx, fetcher, schemaBlob, mm)
	case schema.TypeDirectory:
		return ix.populateDir(ctx, fetcher, schemaBlob, mm)
	default:
		return nil
	}
}

// populateMutationMap populates keys & values that will be committed
// into the returned map.
//
// the blobref can be trusted at this point (it's been fully consumed
// and verified to match), and the sniffer has been populated.
func (ix *Index) populateMutationMap(ctx context.Context, fetcher *missTrackFetcher, br blob.Ref, sniffer *BlobSniffer) (*mutationMap, error) {
	mm := &mutationMap{
		kv: map[string]string{
			"meta:" + br.String(): fmt.Sprintf("%d|%s", sniffer.Size(), sniffer.MIMEType()),
		},
	}
	var err error
	if schemaBlob, ok := sniffer.SchemaBlob(); ok {
		mm.isSchema = true
		err = ix.populateMutationMapForSchema(ctx, fetcher, schemaBlob, mm)
	}

	if err != nil && err != errMissingDep {
		return nil, err
	}
	var haveVal string
	if errors.Is(err, errMissingDep) {
		haveVal = fmt.Sprintf("%d", sniffer.Size())
	} else {
		haveVal = fmt.Sprintf("%d|indexed", sniffer.Size())
	}
	mm.kv["have:"+br.String()] = haveVal

	fetcher.mu.Lock()
	defer fetcher.mu.Unlock()
	if len(fetcher.missing) == 0 {
		// If err == nil, we're good. Else (err == errMissingDep), we
		// know the error did not come from a fetching miss (because
		// len(fetcher.missing) == 0), but from an index miss, which
		// is in mm.deps for ReceiveBlob to note. So we can also
		// pretend everything's fine.
		return mm, nil
	}
	return mm, err
}

// keepFirstN keeps the first N bytes written to it in Bytes.
type keepFirstN struct {
	N     int
	Bytes []byte
}

func newKeepFirstN(n int, sizeHint int64) *keepFirstN {
	return &keepFirstN{
		N:     n,
		Bytes: make([]byte, 0, max(0, min(int64(n), sizeHint))),
	}
}

func (w *keepFirstN) Write(p []byte) (n int, err error) {
	if n := w.N - len(w.Bytes); n > 0 {
		if n > len(p) {
			n = len(p)
		}
		w.Bytes = append(w.Bytes, p[:n]...)
	}
	return len(p), nil
}

// jpegAPP1Finder watches the entire file, not just its retained image prefix.
// Without an APP1 segment with EXIF in the JPEG headers, exif.Decode searches
// raw bytes for FF E1, even past SOS or EOI. Only the absence of that pair
// proves there is no APP1 section for it to decode.
type jpegAPP1Finder struct {
	found  bool
	lastFF bool
}

func (w *jpegAPP1Finder) Write(p []byte) (int, error) {
	if !w.found && len(p) != 0 {
		w.found = (w.lastFF && p[0] == 0xe1) || bytes.Contains(p, []byte("\xff\xe1"))
		w.lastFF = p[len(p)-1] == 0xff
	}
	return len(p), nil
}

// missTrackFetcher is a blob.Fetcher that records which blob(s) it
// failed to load from src.
type missTrackFetcher struct {
	fetcher blob.Fetcher

	mu      sync.Mutex // guards missing
	missing []blob.Ref
}

func (f *missTrackFetcher) Fetch(ctx context.Context, br blob.Ref) (blob io.ReadCloser, size uint32, err error) {
	blob, size, err = f.fetcher.Fetch(ctx, br)
	if errors.Is(err, os.ErrNotExist) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if verboseReindex {
			log.Printf("index: missTrackFetcher: missing blob %v", br)
		}
		f.missing = append(f.missing, br)
	}
	return
}

// trackErrorsFetcher is a blob.Fetcher that records to errs all Fetch errors.
type trackErrorsFetcher struct {
	mu   sync.RWMutex
	errs []error

	f blob.Fetcher
}

func (tf *trackErrorsFetcher) Fetch(ctx context.Context, br blob.Ref) (blob io.ReadCloser, size uint32, err error) {
	blob, size, err = tf.f.Fetch(ctx, br)
	if err != nil {
		tf.mu.Lock()
		defer tf.mu.Unlock()
		tf.errs = append(tf.errs, err)
	}
	return
}

// allErrNotExist reports whether tf recorded any error and if all of them are
// os.ErrNotExist errors.
func (tf *trackErrorsFetcher) allErrNotExist() bool {
	tf.mu.RLock()
	defer tf.mu.RUnlock()
	if len(tf.errs) == 0 {
		return false
	}
	for _, v := range tf.errs {
		if v != os.ErrNotExist {
			return false
		}
	}
	return true
}

// filePrefixReader is both a *bytes.Reader and a *schema.FileReader for use in readPrefixOrFile
type filePrefixReader interface {
	io.Reader
	io.ReaderAt
}

// readPrefixOrFile executes a given func with a reader on the passed prefix and
// falls back to passing a reader on the whole file if the func returns an error.
func readPrefixOrFile(prefix []byte, fetcher blob.Fetcher, b *schema.Blob, fn func(filePrefixReader) error) (err error) {
	pr := bytes.NewReader(prefix)
	err = fn(pr)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		var fr *schema.FileReader
		fr, err = b.NewFileReader(fetcher)
		if err == nil {
			err = fn(fr)
			fr.Close()
		}
	}
	return err
}

// imagePrefixSize is how much of the start of an image file is retained
// while hashing it, for decoding its config and EXIF.
const imagePrefixSize = 512 << 10

// decodeImageConfig decodes the config of image file b from prefix, its
// first bytes, or else from the whole file.
func decodeImageConfig(prefix []byte, fetcher blob.Fetcher, b *schema.Blob) (conf images.Config, err error) {
	err = readPrefixOrFile(prefix, fetcher, b, func(r filePrefixReader) error {
		var err error
		conf, err = images.DecodeConfig(r)
		return err
	})
	return conf, err
}

// imageEXIFData returns the bytes of an image in which to look for EXIF:
// a HEIC image's EXIF item, per its config, or else prefix, the image
// file's first bytes, with which readPrefixOrFile can retry on the whole
// file.
func imageEXIFData(prefix []byte, conf images.Config) []byte {
	if conf.HEICEXIF != nil {
		return conf.HEICEXIF
	}
	return prefix
}

const msdosEpoch = "1980-01-01T00:00:00Z"

var (
	exifDebug, _   = strconv.ParseBool(os.Getenv("CAMLI_DEBUG_IMAGES"))
	debugEnv, _    = strconv.ParseBool(os.Getenv("CAMLI_DEBUG"))
	msdosEpochTime time.Time
)

// b: the parsed file schema blob
// mm: keys to populate
func (ix *Index) populateFile(ctx context.Context, fetcher blob.Fetcher, b *schema.Blob, mm *mutationMap) (err error) {
	var times []time.Time // all creation or mod times seen; may be zero
	times = append(times, b.ModTime())

	blobRef := b.BlobRef()
	tf := &trackErrorsFetcher{f: fetcher.(*missTrackFetcher)}
	fr, err := b.NewFileReader(tf)
	if err != nil {
		return err
	}
	defer fr.Close()
	mimeType, mr := magic.MIMETypeFromReader(fr)
	// Use the sniffed type, not the extension: a .jpg file could contain
	// raw EXIF or TIFF, which does not need a JPEG APP1 marker.
	isJPEG := mimeType == "image/jpeg"
	if mimeType == "" {
		mimeType = magic.MIMETypeByExtension(filepath.Ext(b.FileName()))
	}

	// A file with the same parts as one indexed already, such as a
	// copy of it under another name, has the same contents, whose rows
	// (by its wholeRef) are indexed, so it's not read whole again.
	knownWhole, known := ix.knownContents(ctx, fetcher.(*missTrackFetcher).fetcher, b)

	digester := newFileDigester()
	var copyDest io.Writer = digester
	var imageBuf *keepFirstN // or nil
	var app1 jpegAPP1Finder
	if strings.HasPrefix(mimeType, "image/") {
		imageBuf = newKeepFirstN(imagePrefixSize, fr.Size())
		if isJPEG {
			copyDest = io.MultiWriter(copyDest, imageBuf, &app1)
		} else {
			copyDest = io.MultiWriter(copyDest, imageBuf)
		}
	}
	// MIME sniffing returns a MultiReader. Hide its WriterTo, which allocates
	// fresh scratch even when io.CopyBuffer is given a reusable buffer.
	src := io.Reader(struct{ io.Reader }{mr})
	if known {
		// Just what the file's own rows need: its image prefix.
		copyDest, src = io.Discard, io.LimitReader(src, 0)
		if imageBuf != nil {
			copyDest, src = imageBuf, io.LimitReader(struct{ io.Reader }{mr}, imagePrefixSize)
		}
	}
	size, err := copyWithBuffer(copyDest, src)
	if err != nil {
		if tf.allErrNotExist() {
			return errMissingDep
		}
		return err
	}
	wholeRef := digester.wholeRef()
	if known {
		wholeRef, size = knownWhole, fr.Size()
	}
	// The whole file was read for its hash. A truncated prefix alone cannot
	// rule out EXIF. If the complete JPEG byte stream has no APP1 marker,
	// avoid the two redundant scans and the otherwise fruitless full-file retry.
	noEXIF := !known && isJPEG && size == fr.Size() && !app1.found

	if imageBuf != nil {
		conf, confErr := decodeImageConfig(imageBuf.Bytes, fetcher, b)
		if confErr == nil {
			mm.Set(keyImageSize.Key(blobRef), keyImageSize.Val(fmt.Sprint(conf.Width), fmt.Sprint(conf.Height)))
		} else if debugEnv {
			ix.printf("index: WARNING: image decodeConfig: %v", confErr)
		}

		if !noEXIF {
			exifData := imageEXIFData(imageBuf.Bytes, conf)
			var ft time.Time
			fileTime := func(r filePrefixReader) error {
				ft, err = schema.FileTime(r)
				return err
			}

			if err = readPrefixOrFile(exifData, fetcher, b, fileTime); err == nil {
				times = append(times, ft)
			} else if debugEnv {
				ix.printf("index: WARNING: image fileTime: %v", err)

			}
			if exifDebug {
				ix.printf("filename %q exif = %v, %v", b.FileName(), ft, err)
			}

			// TODO(mpl): find (generate?) more broken EXIF images to experiment with.
			indexEXIFData := func(r filePrefixReader) error {
				return ix.indexEXIF(wholeRef, r, mm)
			}
			// Known contents have their EXIF rows.
			if !known {
				if err = readPrefixOrFile(exifData, fetcher, b, indexEXIFData); err != nil && exifDebug {
					ix.printf("error parsing EXIF: %v", err)
				}
			}
		}
	}

	// A movie's recording time is its time, as an image's EXIF time is.
	// It's read even for known contents, as the file's times are its own.
	var movie *quicktime.Metadata // or nil, if it's not a movie it can read
	if isQuickTimeMIME(mimeType) {
		movie = ix.readQuickTime(fr, fr.Size())
		if movie != nil {
			times = append(times, movie.Created)
		}
	}

	time3339s := fileTimesValue(times)

	mm.Set(keyWholeToFileRef.Key(wholeRef, blobRef), "1")
	mm.Set(keyFileInfo.Key(blobRef), keyFileInfo.Val(size, b.FileName(), mimeType, wholeRef))
	mm.Set(keyFileTimes.Key(blobRef), keyFileTimes.Val(time3339s))
	if known {
		// The rows of the contents (digests, and media tags of audio
		// and video) are indexed.
		return nil
	}
	setDigestRows(mm, wholeRef, digester.digests())

	if strings.HasPrefix(mimeType, "audio/") {
		ix.indexMusic(io.NewSectionReader(fr, 0, fr.Size()), wholeRef, mm)
	}
	switch {
	case movie != nil:
		ix.indexQuickTime(movie, wholeRef, mm)
	case isAVIMIME(mimeType):
		ix.indexAVI(fr, fr.Size(), wholeRef, mm)
	}

	return nil
}

// knownContentsCandidates is how many indexed files of the same size
// knownContents compares a file's parts with, at most.
const knownContentsCandidates = 16

// fileTimesValue returns a file's keyFileTimes value, given its creation
// and modification times, some of which may be zero: its oldest and
// newest times, or its one time, or "" without any.
func fileTimesValue(times []time.Time) string {
	var sortTimes []time.Time
	for _, t := range times {
		if !t.IsZero() {
			sortTimes = append(sortTimes, t)
		}
	}
	sort.Sort(types.ByTime(sortTimes))
	switch {
	case len(sortTimes) == 1:
		return types.Time3339(sortTimes[0]).String()
	case len(sortTimes) >= 2:
		oldest, newest := sortTimes[0], sortTimes[len(sortTimes)-1]
		// Common enough exception: unset creation time from an MSDOS
		// system (which is the default in zip files). So if we have
		// another time to use, just ignore the MSDOS epoch one.
		if oldest.After(msdosEpochTime) {
			return types.Time3339(oldest).String() + "," + types.Time3339(newest).String()
		}
		return types.Time3339(newest).String()
	}
	return ""
}

// knownContents returns the wholeRef of the contents of b, a file schema
// blob, if a file indexed in the corpus has exactly b's parts, and so the
// same contents, read with fetcher. Files no bigger than their image
// prefix aren't worth the lookup; it's cheaper to read them.
func (ix *Index) knownContents(ctx context.Context, fetcher blob.Fetcher, b *schema.Blob) (wholeRef blob.Ref, ok bool) {
	size := b.PartsSize()
	if ix.corpus == nil || size <= imagePrefixSize {
		return blob.Ref{}, false
	}
	type cand struct{ file, whole blob.Ref }
	var cands []cand
	unlock := ix.RLock()
	for _, f := range ix.corpus.AppendFilesOfSize(nil, size) {
		if f == b.BlobRef() {
			continue
		}
		if wr, ok := ix.corpus.GetWholeRef(ctx, f); ok {
			cands = append(cands, cand{f, wr})
		}
		if len(cands) == knownContentsCandidates {
			break
		}
	}
	unlock()
	parts := b.ByteParts()
	for _, c := range cands {
		rc, _, err := fetcher.Fetch(ctx, c.file)
		if err != nil {
			continue
		}
		fb, err := schema.BlobFromReader(c.file, rc)
		rc.Close()
		if err == nil && fb.Type() == schema.TypeFile && slices.Equal(fb.ByteParts(), parts) {
			return c.whole, true
		}
	}
	return blob.Ref{}, false
}

func tagFormatString(tag *tiff.Tag) string {
	switch tag.Format() {
	case tiff.IntVal:
		return "int"
	case tiff.RatVal:
		return "rat"
	case tiff.FloatVal:
		return "float"
	case tiff.StringVal:
		return "string"
	}
	return ""
}

// These directory IDs are part of the index format, not EXIF-defined numbers.
const (
	exifIFD0   = 0
	exifIFD1   = 1
	exifIFD    = 2
	exifIFDGPS = 3
)

type exifIndexer struct {
	ix       *Index
	wholeRef blob.Ref
	mm       *mutationMap
	dirs     []*tiff.Dir // retained IFD0/IFD1 directories
	prefixes [4]string   // lazily formatted once per directory
}

func (x *exifIndexer) Walk(name exif.FieldName, tag *tiff.Tag) error {
	if name == exif.InteroperabilityIndex {
		return nil
	}
	for _, dir := range x.dirs {
		for _, indexed := range dir.Tags {
			if indexed == tag {
				return nil // already indexed under its actual directory
			}
		}
	}
	dirID := exifIFD
	if name != exif.GPSInfoIFDPointer && strings.HasPrefix(string(name), "GPS") {
		dirID = exifIFDGPS
	}
	x.indexTag(dirID, tag)
	return nil
}

var errEXIFPanic = errors.New("EXIF library panicked while walking fields")

func (ix *Index) indexEXIF(wholeRef blob.Ref, r io.Reader, mm *mutationMap) (err error) {
	var tiffErr error
	ex, err := exif.Decode(r)
	if err != nil {
		tiffErr = err
		if exif.IsCriticalError(err) {
			if exif.IsShortReadTagValueError(err) {
				return io.ErrUnexpectedEOF // trigger a retry with whole file
			}
			return
		}
		ix.printf("Non critical TIFF decoding error: %v", err)
	}
	defer func() {
		// The EXIF library panics if you access a field past
		// what the file contains.  Be paranoid and just
		// recover here, instead of crashing on an invalid
		// EXIF file.
		if e := recover(); e != nil {
			err = errEXIFPanic
		}
	}()

	// IFD0 and IFD1 are retained by the decoder. Walk them directly so
	// repeated fields (e.g. main-image and thumbnail orientation) survive
	// goexif's flattened field-name map.
	dirs := ex.Tiff.Dirs[:min(2, len(ex.Tiff.Dirs))]
	x := &exifIndexer{ix: ix, wholeRef: wholeRef, mm: mm, dirs: dirs}
	for dirID, dir := range dirs {
		for _, tag := range dir.Tags {
			x.indexTag(dirID, tag)
		}
	}

	// goexif discards its subdirectory objects but retains their supported
	// fields in ex.Walk. Reuse those decoded tags instead of decoding the
	// subdirectories again. The default parser gives GPS fields GPS-prefixed
	// names (except GPSInfoIFDPointer, which is a pointer, not a GPS field).
	// Remaining tags not owned by IFD0/IFD1 belong to the Exif subdirectory.
	err = ex.Walk(x)
	if err != nil {
		return err
	}
	ix.indexAppleMakerNote(wholeRef, ex, mm)

	if exif.IsGPSError(tiffErr) {
		ix.printf("Invalid EXIF GPS data: %v", tiffErr)
		return nil
	}
	if lat, long, err := ex.LatLong(); err == nil {
		if math.Abs(long) > 180.0 || math.Abs(lat) > 90.0 {
			ix.printf("Long, lat outside allowed range: %v, %v", long, lat)
			return nil
		}
		if math.IsNaN(long) || math.IsNaN(lat) {
			ix.printf("Latitude or Longitude is NaN")
			return nil
		}
		// index 7 places fixed precision (~10mm worst case at equator)
		// http://stackoverflow.com/a/1947615/114581
		mm.Set(keyEXIFGPS.Key(wholeRef), keyEXIFGPS.Val(fmt.Sprintf("%.7f", lat), fmt.Sprintf("%.7f", long)))
	} else if !exif.IsTagNotPresentError(err) {
		ix.printf("Invalid EXIF GPS data: %v", err)
	}
	return nil
}

func (x *exifIndexer) indexTag(dirID int, tag *tiff.Tag) {
	tagFmt := tagFormatString(tag)
	if tagFmt == "" {
		return
	}
	if x.prefixes[dirID] == "" {
		x.prefixes[dirID] = keyEXIFTag.Prefix(x.wholeRef, dirID)
	}
	// Numeric tag IDs need no escaping. Reusing the directory prefix avoids
	// formatting the whole-file reference and generic key parts per tag.
	key := x.prefixes[dirID] + fmt.Sprintf("%04x", tag.Id)
	numComp := int(tag.Count)
	if tag.Format() == tiff.StringVal {
		numComp = 1
	}
	var val bytes.Buffer
	val.WriteString(keyEXIFTag.Val(tagFmt, numComp, ""))
	if tag.Format() == tiff.StringVal {
		str, err := tag.StringVal()
		if err != nil {
			x.ix.printf("Invalid EXIF string data: %v", err)
			return
		}
		if containsUnsafeRawStrByte(str) {
			val.Write(escape.QueryEscapeAppend(val.AvailableBuffer(), str))
		} else {
			val.WriteString(str)
		}
	} else {
		for i := 0; i < int(tag.Count); i++ {
			if i > 0 {
				val.WriteByte('|')
			}
			switch tagFmt {
			case "int":
				v, err := tag.Int(i)
				if err != nil {
					x.ix.printf("Invalid EXIF int data: %v", err)
					return
				}
				fmt.Fprintf(&val, "%d", v)
			case "rat":
				n, d, err := tag.Rat2(i)
				if err != nil {
					x.ix.printf("Invalid EXIF rat data: %v", err)
					return
				}
				fmt.Fprintf(&val, "%d/%d", n, d)
			case "float":
				v, err := tag.Float(i)
				if err != nil {
					x.ix.printf("Invalid EXIF float data: %v", err)
					return
				}
				fmt.Fprintf(&val, "%v", v)
			default:
				panic("shouldn't get here")
			}
		}
	}
	valStr := val.String()
	x.mm.Set(key, valStr)
}

// indexMusic adds mutations to index the wholeRef by attached metadata and other properties.
func (ix *Index) indexMusic(r readerutil.SizeReaderAt, wholeRef blob.Ref, mm *mutationMap) {
	tag, err := taglib.Decode(r, r.Size())
	if err != nil {
		ix.printf("index: error parsing tag: %v", err)
		return
	}

	var footerLength int64 = 0
	if hasTag, err := media.HasID3v1Tag(r); err != nil {
		ix.printf("index: unable to check for ID3v1 tag: %v", err)
		return
	} else if hasTag {
		footerLength = media.ID3v1TagLength
	}

	// Generate a hash of the audio portion of the file (i.e. excluding ID3v1 and v2 tags).
	audioStart := int64(tag.TagSize())
	audioSize := r.Size() - audioStart - footerLength
	hash := blob.NewHash()
	if _, err := io.Copy(hash, io.NewSectionReader(r, audioStart, audioSize)); err != nil {
		ix.printf("index: error generating hash of audio data: %v", err)
		return
	}
	mediaRef := blob.RefFromHash(hash)

	duration, err := media.GetMPEGAudioDuration(io.NewSectionReader(r, audioStart, audioSize))
	if err != nil {
		ix.printf("index: unable to calculate audio duration: %v", err)
		duration = 0
	}

	var yearStr, trackStr, discStr, durationStr string
	if !tag.Year().IsZero() {
		const justYearLayout = "2006"
		yearStr = tag.Year().Format(justYearLayout)
	}
	if tag.Track() != 0 {
		trackStr = fmt.Sprintf("%d", tag.Track())
	}
	if tag.Disc() != 0 {
		discStr = fmt.Sprintf("%d", tag.Disc())
	}
	if duration != 0 {
		durationStr = fmt.Sprintf("%d", duration/time.Millisecond)
	}

	// Note: if you add to this map, please update
	// internal/searchtypes/query.go's MediaTagConstraint Tag docs.
	tags := map[string]string{
		"title":              tag.Title(),
		"artist":             tag.Artist(),
		"album":              tag.Album(),
		"genre":              tag.Genre(),
		"musicbrainzalbumid": tag.CustomFrames()["MusicBrainz Album Id"],
		"year":               yearStr,
		"track":              trackStr,
		"disc":               discStr,
		"mediaref":           mediaRef.String(),
		MediaTagDurationMS:   durationStr,
	}

	for tag, value := range tags {
		if value != "" {
			mm.Set(keyMediaTag.Key(wholeRef, tag), keyMediaTag.Val(value))
		}
	}
}

// b: the parsed file schema blob
// mm: keys to populate
func (ix *Index) populateDir(ctx context.Context, fetcher blob.Fetcher, b *schema.Blob, mm *mutationMap) error {
	blobRef := b.BlobRef()
	// TODO(bradfitz): move the NewDirReader and FileName method off *schema.Blob and onto
	// StaticFile/StaticDirectory or something.

	tf := &trackErrorsFetcher{f: fetcher.(*missTrackFetcher)}
	dr, err := b.NewDirReader(ctx, tf)
	if err != nil {
		// TODO(bradfitz): propagate up a transient failure
		// error type, so we can retry indexing files in the
		// future if blobs are only temporarily unavailable.
		ix.printf("index: error indexing directory, creating NewDirReader %s: %v", blobRef, err)
		return nil
	}
	sts, err := dr.StaticSet(ctx)
	if err != nil {
		if tf.allErrNotExist() {
			return errMissingDep
		}
		ix.printf("index: error indexing directory: can't get StaticSet: %v", err)
		return nil
	}

	mm.Set(keyFileInfo.Key(blobRef), keyFileInfo.Val(len(sts), b.FileName(), "", blob.Ref{}))
	for _, br := range sts {
		mm.Set(keyStaticDirChild.Key(blobRef, br.String()), "1")
	}
	return nil
}

var errMissingDep = errors.New("blob was not fully indexed because of a missing dependency")

// populateDeleteClaim adds to mm the entries resulting from the delete claim cl.
// It is assumed cl is a valid claim, and vr has already been verified.
func (ix *Index) populateDeleteClaim(ctx context.Context, cl schema.Claim, vr *jsonsign.VerifyRequest, mm *mutationMap) error {
	br := cl.Blob().BlobRef()
	target := cl.Target()
	if !target.Valid() {
		ix.printf("no valid target for delete claim %v", br)
		return nil
	}
	// Mutation-map population runs before the receive write lock. The ready
	// worker may concurrently add metadata to the corpus.
	unlock := ix.RLock()
	meta, err := ix.GetBlobMeta(ctx, target)
	unlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			mm.deps = append(mm.deps, target)
			return errMissingDep
		}
		ix.printf("Could not get mime type of target blob %v: %v", target, err)
		return nil
	}

	if meta.CamliType != schema.TypePermanode && meta.CamliType != schema.TypeClaim {
		ix.printf("delete claim target in %v is neither a permanode nor a claim: %v", br, meta.CamliType)
		return nil
	}
	mm.Set(keyDeleted.Key(target, cl.ClaimDateString(), br), "")
	if meta.CamliType == schema.TypeClaim {
		return nil
	}
	recentKey := keyRecentPermanode.Key(vr.SignerKeyId, cl.ClaimDateString(), br)
	mm.Set(recentKey, target.String())
	attr, value := cl.Attribute(), cl.Value()
	claimKey := keyPermanodeClaim.Key(target, vr.SignerKeyId, cl.ClaimDateString(), br)
	mm.Set(claimKey, keyPermanodeClaim.Val(cl.ClaimType(), attr, value, vr.CamliSigner))
	return nil
}

func (ix *Index) populateClaim(ctx context.Context, fetcher *missTrackFetcher, b *schema.Blob, vr *jsonsign.VerifyRequest, mm *mutationMap) error {
	br := b.BlobRef()

	claim, ok := b.AsClaim()
	if !ok {
		// Skip bogus claim with malformed permanode.
		return nil
	}

	verifiedKeyId := vr.SignerKeyId
	mm.signerID = verifiedKeyId
	mm.signerBlobRef = vr.CamliSigner
	mm.Set(keySignerKeyID.name+":"+vr.CamliSigner.String(), verifiedKeyId)

	if claim.ClaimType() == schema.MultiClaim {
		children, err := claim.AttributeClaims()
		if err != nil {
			// Validate the entire array before recording any child mutation.
			ix.printf("index: ignoring invalid multi claim %v: %v", br, err)
			return nil
		}
		for i, child := range children {
			ix.populateAttributeClaim(mm, vr, br, claim.ClaimDateString(), child.Type, child.Permanode, child.Attribute, child.Value, i)
		}
		return nil
	}

	if claim.ClaimType() == schema.DeleteClaim {
		if err := ix.populateDeleteClaim(ctx, claim, vr, mm); err != nil {
			return err
		}
		mm.noteDelete(claim)
		return nil
	}

	pnbr := claim.ModifiedPermanode()
	if !pnbr.Valid() {
		// A different type of claim; not modifying a permanode.
		return nil
	}

	ix.populateAttributeClaim(mm, vr, br, claim.ClaimDateString(), claim.ClaimType(), pnbr, claim.Attribute(), claim.Value(), -1)
	return nil
}

// populateAttributeClaim records one ordinary claim or one validated multi child.
// All children use one mutationMap and are committed under the existing index lock.
func (ix *Index) populateAttributeClaim(mm *mutationMap, vr *jsonsign.VerifyRequest, br blob.Ref, date string, claimType schema.ClaimType, pnbr blob.Ref, attr, value string, childIndex int) {
	verifiedKeyId := vr.SignerKeyId
	childKey := func(key string) string {
		if childIndex >= 0 {
			return fmt.Sprintf("%s|%020d", key, childIndex)
		}
		return key
	}
	recentKey := childKey(keyRecentPermanode.Key(verifiedKeyId, date, br))
	mm.Set(recentKey, pnbr.String())
	claimKey := childKey(keyPermanodeClaim.Key(pnbr, verifiedKeyId, date, br))
	mm.Set(claimKey, keyPermanodeClaim.Val(claimType, attr, value, vr.CamliSigner))

	if strings.HasPrefix(attr, "camliPath:") {
		targetRef, ok := blob.Parse(value)
		if ok {
			// TODO: deal with set-attribute vs. del-attribute
			// properly? I think we get it for free when
			// del-attribute has no Value, but we need to deal
			// with the case where they explicitly delete the
			// current value.
			suffix := attr[len("camliPath:"):]
			active := "Y"
			if claimType == "del-attribute" {
				active = "N"
			}
			baseRef := pnbr
			claimRef := br

			key := childKey(keyPathBackward.Key(verifiedKeyId, targetRef, claimRef))
			val := keyPathBackward.Val(date, baseRef, active, suffix)
			mm.Set(key, val)

			key = childKey(keyPathForward.Key(verifiedKeyId, baseRef, suffix, date, claimRef))
			val = keyPathForward.Val(active, targetRef)
			mm.Set(key, val)
		}
	}

	if claimType != schema.DelAttributeClaim && IsIndexedAttribute(attr) {
		key := childKey(keySignerAttrValue.Key(verifiedKeyId, attr, value, date, br))
		mm.Set(key, keySignerAttrValue.Val(pnbr))
	}

	if IsBlobReferenceAttribute(attr) {
		targetRef, ok := blob.Parse(value)
		if ok {
			key := childKey(keyEdgeBackward.Key(targetRef, pnbr, br))
			mm.Set(key, keyEdgeBackward.Val("permanode", ""))
		}
	}
}

// updateDeletesCache updates the index deletes cache with the cl delete claim.
// deleteClaim is trusted to be a valid delete Claim.
func (ix *Index) updateDeletesCache(deleteClaim schema.Claim) error {
	target := deleteClaim.Target()
	deleter := deleteClaim.Blob()
	when, err := deleter.ClaimDate()
	if err != nil {
		return fmt.Errorf("Could not get date of delete claim %v: %w", deleteClaim, err)
	}
	targetDeletions := append(ix.deletes.m[target],
		deletion{
			deleter: deleter.BlobRef(),
			when:    when,
		})
	sort.Sort(sort.Reverse(byDeletionDate(targetDeletions)))
	ix.deletes.m[target] = targetDeletions
	return nil
}
