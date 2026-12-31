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

// Package firestore provides an implementation of sorted.KeyValue on top
// of Google Cloud Firestore (in native mode).
//
// Each key/value pair is one document in a single collection: the key is
// the document ID and the value is the document's "Value" string field.
// Keys enumerate in Firestore's document ID order, which is the byte order
// of the IDs, so Find behaves like the file based implementations.
//
// The JSON config is:
//
//	{
//	    "type": "firestore",
//	    "project": "my-gcp-project",   // optional; see below
//	    "database": "(default)",       // optional; the Firestore database ID
//	    "collection": "pk_index"       // required; must not be shared
//	}
//
// If project is empty, the GOOGLE_CLOUD_PROJECT environment variable is
// used, and failing that the project of the Application Default
// Credentials. Credentials always come from the Application Default
// Credentials (GOOGLE_APPLICATION_CREDENTIALS, the metadata server, etc).
// Setting FIRESTORE_EMULATOR_HOST makes the client talk to the emulator.
//
// Each store needs its own collection: Wipe deletes every document in the
// collection, so two stores sharing one would wipe each other.
//
// Firestore document IDs cannot be empty, cannot contain a slash, cannot
// be "." or "..", cannot be of the form "__name__", and must be valid
// UTF-8, as must string fields. Keys that would be invalid IDs are
// rejected by Set and are never found by Get, and values that aren't
// valid UTF-8 are rejected.
package firestore // import "perkeep.org/pkg/sorted/firestore"

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	"go4.org/jsonconfig"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"perkeep.org/pkg/sorted"
)

func init() {
	sorted.RegisterKeyValue("firestore", newKeyValueFromJSONConfig)
}

// document is the shape of every document in the collection. Its field
// name is part of the stored format: changing it would make existing
// collections unreadable.
type document struct {
	Value string `firestore:"Value"`
}

var (
	_ sorted.Wiper = (*keyValue)(nil)

	errInvalidKey   = errors.New("firestore: key is not a valid document ID")
	errInvalidValue = errors.New("firestore: value is not valid UTF-8")
)

// Tests may change these.
var (
	// maxCommitBytes bounds the estimated size of the writes that
	// CommitBatch sends in one transaction, under Firestore's 10 MiB
	// limit on a request.
	maxCommitBytes = 8 << 20

	// wipePageSize is how many documents Wipe lists and deletes at a
	// time.
	wipePageSize = 2000
)

// maxIteratorResumes bounds how many times in a row an iterator reopens
// its query stream after a transient error, before giving up.
const maxIteratorResumes = 5

// newKeyValueFromJSONConfig returns a sorted.KeyValue on top of the
// Firestore collection described by cfg.
func newKeyValueFromJSONConfig(cfg jsonconfig.Obj) (sorted.KeyValue, error) {
	var (
		project    = cfg.OptionalString("project", "")
		database   = cfg.OptionalString("database", firestore.DefaultDatabaseID)
		collection = cfg.RequiredString("collection")
	)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if strings.Contains(collection, "/") {
		return nil, fmt.Errorf("firestore: collection %q must be a top-level collection ID, not a path", collection)
	}
	if project == "" {
		project = os.Getenv("GOOGLE_CLOUD_PROJECT")
	}
	if project == "" {
		project = firestore.DetectProjectID
	}
	ctx := context.Background()
	client, err := firestore.NewClientWithDatabase(ctx, project, database)
	if err != nil {
		return nil, fmt.Errorf("firestore: creating client: %w", err)
	}
	return &keyValue{
		client: client,
		coll:   client.Collection(collection),
	}, nil
}

type keyValue struct {
	client *firestore.Client
	coll   *firestore.CollectionRef
}

// validKey reports whether key can be a Firestore document ID.
func validKey(key string) bool {
	switch {
	case key == "", key == ".", key == "..":
		return false
	case strings.Contains(key, "/"):
		return false
	case len(key) >= 4 && strings.HasPrefix(key, "__") && strings.HasSuffix(key, "__"):
		return false
	case !utf8.ValidString(key):
		return false
	}
	return true
}

func (kv *keyValue) Get(key string) (string, error) {
	if !validKey(key) {
		return "", sorted.ErrNotFound
	}
	snap, err := kv.coll.Doc(key).Get(context.Background())
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return "", sorted.ErrNotFound
		}
		return "", fmt.Errorf("firestore: get %q: %w", key, err)
	}
	var doc document
	if err := snap.DataTo(&doc); err != nil {
		return "", fmt.Errorf("firestore: decoding %q: %w", key, err)
	}
	return doc.Value, nil
}

func (kv *keyValue) Set(key, value string) error {
	if err := sorted.CheckSizes(key, value); err != nil {
		// Like the other implementations, skip oversized pairs
		// (CheckSizes logged them) instead of failing.
		return nil
	}
	if !validKey(key) {
		return fmt.Errorf("%w: %q", errInvalidKey, key)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: of %q", errInvalidValue, key)
	}
	if _, err := kv.coll.Doc(key).Set(context.Background(), document{Value: value}); err != nil {
		return fmt.Errorf("firestore: set %q: %w", key, err)
	}
	return nil
}

func (kv *keyValue) Delete(key string) error {
	if !validKey(key) {
		// Such a key can't exist, and deleting a missing key is not an error.
		return nil
	}
	if _, err := kv.coll.Doc(key).Delete(context.Background()); err != nil {
		return fmt.Errorf("firestore: delete %q: %w", key, err)
	}
	return nil
}

func (kv *keyValue) BeginBatch() sorted.BatchMutation {
	return sorted.NewBatchMutation()
}

// CommitBatch applies the batch in a transaction, so that all of it is
// written or none of it is, as with the other implementations. The
// index depends on that: it writes the row saying that a blob is
// indexed in the same batch as the blob's other rows, and doesn't index
// a blob with that row again. A batch larger than maxCommitBytes, as
// from receiving many blobs together, is split into transactions that
// are committed in turn; if one fails, the ones before it stay written.
func (kv *keyValue) CommitBatch(bm sorted.BatchMutation) error {
	b, ok := bm.(interface{ Mutations() []sorted.Mutation })
	if !ok {
		return errors.New("firestore: invalid batch type")
	}
	// Only keep the last mutation of each key, writing each document
	// once. The batch's final state is the same.
	var (
		order []string
		last  = map[string]sorted.Mutation{}
	)
	for _, m := range b.Mutations() {
		key := m.Key()
		if !m.IsDelete() {
			if err := sorted.CheckSizes(key, m.Value()); err != nil {
				continue
			}
		}
		if !validKey(key) {
			if m.IsDelete() {
				continue
			}
			return fmt.Errorf("%w: %q", errInvalidKey, key)
		}
		if !m.IsDelete() && !utf8.ValidString(m.Value()) {
			return fmt.Errorf("%w: of %q", errInvalidValue, key)
		}
		if _, dup := last[key]; !dup {
			order = append(order, key)
		}
		last[key] = m
	}

	ctx := context.Background()
	// The size of a document's name in a request, less its ID.
	nameSize := len(kv.coll.Path) + 1
	for len(order) > 0 {
		n, size := 0, 0
		for ; n < len(order); n++ {
			key := order[n]
			// Count the document's name, its value, and some for the
			// write's encoding.
			s := nameSize + len(key) + len(last[key].Value()) + 64
			if n > 0 && size+s > maxCommitBytes {
				break
			}
			size += s
		}
		keys := order[:n]
		order = order[n:]
		err := kv.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
			for _, key := range keys {
				doc := kv.coll.Doc(key)
				if m := last[key]; m.IsDelete() {
					if err := tx.Delete(doc); err != nil {
						return err
					}
				} else if err := tx.Set(doc, document{Value: m.Value()}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("firestore: committing %d writes: %w", len(keys), err)
		}
	}
	return nil
}

func (kv *keyValue) Find(start, end string) sorted.Iterator {
	q := kv.coll.OrderBy(firestore.DocumentID, firestore.Asc)
	if start != "" {
		q = q.Where(firestore.DocumentID, ">=", kv.coll.Doc(start))
	}
	if end != "" {
		q = q.Where(firestore.DocumentID, "<", kv.coll.Doc(end))
	}
	it := &iter{coll: kv.coll, q: q}
	it.docs = q.Documents(context.Background())
	return it
}

func (kv *keyValue) Close() error {
	return kv.client.Close()
}

// Wipe deletes every document of the collection.
func (kv *keyValue) Wipe() error {
	ctx := context.Background()
	var after *firestore.DocumentSnapshot // the last document deleted
	for {
		// Fetch only the IDs, in pages, and delete each page in bulk.
		// Select with no field returns documents without any data. Each
		// page starts after the last one, rather than at the start of
		// the collection again, where a query would have to skip the
		// pages already deleted.
		q := kv.coll.OrderBy(firestore.DocumentID, firestore.Asc).Select().Limit(wipePageSize)
		if after != nil {
			q = q.StartAfter(after)
		}
		snaps, err := q.Documents(ctx).GetAll()
		if err != nil {
			return fmt.Errorf("firestore: listing documents to wipe: %w", err)
		}
		if len(snaps) == 0 {
			return nil
		}
		bw := kv.client.BulkWriter(ctx)
		jobs := make([]*firestore.BulkWriterJob, 0, len(snaps))
		for _, snap := range snaps {
			job, err := bw.Delete(snap.Ref)
			if err != nil {
				bw.End()
				return fmt.Errorf("firestore: queuing delete of %q: %w", snap.Ref.ID, err)
			}
			jobs = append(jobs, job)
		}
		bw.End()
		for i, job := range jobs {
			if _, err := job.Results(); err != nil {
				return fmt.Errorf("firestore: deleting %q: %w", snaps[i].Ref.ID, err)
			}
		}
		after = snaps[len(snaps)-1]
	}
}

// iter streams the documents of a query. A query stream can be cut by a
// transient error, so iter reopens the query after the last key it
// returned, a bounded number of times in a row.
type iter struct {
	coll *firestore.CollectionRef
	q    firestore.Query
	docs *firestore.DocumentIterator

	key, value string
	started    bool // whether a key was returned, so key can be a cursor
	resumes    int
	err        error
	closed     bool
}

func (it *iter) Next() bool {
	if it.closed || it.err != nil {
		return false
	}
	for {
		snap, err := it.docs.Next()
		if err == nil {
			var doc document
			if err := snap.DataTo(&doc); err != nil {
				it.err = fmt.Errorf("firestore: decoding %q: %w", snap.Ref.ID, err)
				return false
			}
			it.key, it.value = snap.Ref.ID, doc.Value
			it.started = true
			it.resumes = 0
			return true
		}
		if errors.Is(err, iterator.Done) {
			return false
		}
		if !it.started || it.resumes >= maxIteratorResumes || !retryable(err) {
			it.err = fmt.Errorf("firestore: iterating: %w", err)
			return false
		}
		it.resumes++
		log.Printf("firestore: query stream failed after %q (resume %d/%d): %v", it.key, it.resumes, maxIteratorResumes, err)
		time.Sleep(time.Duration(it.resumes) * 500 * time.Millisecond)
		it.docs.Stop()
		it.docs = it.q.StartAfter(it.coll.Doc(it.key)).Documents(context.Background())
	}
}

// retryable reports whether err is a transient gRPC failure after which
// a query stream is worth reopening.
func retryable(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Internal, codes.ResourceExhausted, codes.Aborted:
		return true
	}
	return false
}

func (it *iter) Key() string        { return it.key }
func (it *iter) KeyBytes() []byte   { return []byte(it.key) }
func (it *iter) Value() string      { return it.value }
func (it *iter) ValueBytes() []byte { return []byte(it.value) }

func (it *iter) Close() error {
	if !it.closed {
		it.closed = true
		it.docs.Stop()
	}
	return it.err
}
