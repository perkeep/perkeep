# pkg/index

`pkg/index` is Perkeep's secondary index. It implements the `blobserver.Storage`
receive path and the `index.Interface` query API on top of a sorted
`KeyValue` store (`pkg/sorted`). It records metadata about blobs and indexes
schema claims, permanode attributes, paths, file information, media tags,
EXIF, and file digests as key/value rows. It can also load a `Corpus` of the
metadata it needs for search into memory.

## Building and configuring an index

The package is built with the rest of the module. Its tests run with:

```sh
go test ./pkg/index/...
go test ./pkg/sorted/...
```

At runtime an index is a `blobserver.Storage` registered as `"index"` in
`init`. Its low-level configuration has:

- `blobSource`: the storage used to fetch referenced blobs while indexing
  (for example a file's chunks) and as the source for `Reindex`.
- `storage`: the `sorted.KeyValue` configuration. The default is SQLite;
  the registered backends are `sqlite`, `leveldb`, `kv` (deprecated),
  `mysql`, `postgres`, `memory`, and `jsonfile`.
- `reindex` and `keepGoing`: whether to rebuild the index at startup and
  whether individual blob failures may be skipped.

`New(sorted.KeyValue)`, `NewMemoryIndex()`, and `NewCorpusFromStorage` provide
direct construction for tests and tools. `Index.InitBlobSource` attaches the
blob source and `hookBlobSource` adds the blob source's receive hook.

SQLite stores all rows in a single `rows(k, v)` table created `WITHOUT ROWID`
in WAL mode. Reads use separate `query_only` connections, and prepared
statements are reused. An index is versioned by `requiredSchemaVersion` in
`keys.go`; newer versions are upgraded in place when possible (missing
wholeRef, media tags, digests, video times, JPEG EXIF). An incompatible
index must be rebuilt with `perkeepd --reindex` (or `perkeepd admin dbinit`
and a sync). A batched reindex uses `sorted.Reindexer` where the backend
supports it, commits many rows per transaction, and leaves a marker in the
store so an interrupted rebuild is detected and requested again.

## How rows are built

Indexing happens in three ways:

1. `ReceiveBlob` and `ReceiveBlobs` receive blobs from the blob server. A
   blob is sniffed and a `mutationMap` of rows is prepared:
   - every blob gets a `meta:` row and a `have:` row;
   - schema blobs are verified (permanodes and claims through the signing
     key), and then contribute their type-specific rows;
   - a file schema fetches its parts, sniffs its MIME type, records its size,
     filename, file times, image dimensions, EXIF/GPS and media metadata,
     hashes its contents and records content digests;
   - a directory schema records its static-set children;
   - a claim records permanode attributes, recent-permanode entries, paths,
     edges, indexed signer/attribute/value relations, and deletions;
   - a missing referenced blob creates a `missing|...` row and leaves the
     blob's `have:` row without `|indexed`; the blob is retried when the
     dependency arrives.
   Rows are committed in one batch per `ReceiveBlob` or for all blobs in a
   `ReceiveBlobs` call. If a corpus is attached, the same mutations are
   applied to it after the commit.
2. The blob source receive hook (`indexReceived`) indexes likely schema
   blobs as they are uploaded, before the receive returns. Other blobs are
   indexed by a sync to the index.
3. `Reindex` enumerates every blob from `blobSource`, fetches and indexes
   them with worker goroutines, and commits through a `ReindexSession` when
   the backend supports batching. The worker count defaults to the number of
   CPUs (`PERKEEP_REINDEX_MAX_PROCS` overrides it), and
   `PERKEEP_FETCH_AHEAD` enables a read-ahead stage (`blobserver.FetchAhead`)
   that keeps that many blob GETs in flight, delivering results in completion
   order, to hide storage latency. The depth counts blobs, not bytes (capped
   at 256), so it bounds in-flight GETs rather than memory: through a caching
   storage the in-flight blobs are held whole in RAM, so a full walk should
   set the storage's `cacheSize` to 0. Storage scrubs use the same read-ahead
   via `blobserver.FetchAhead`.

A blob received again while already indexed is skipped unless
`CAMLI_REDO_INDEX_ON_RECEIVE` is set. Deleting a claim or permanode adds
`deleted` rows and updates the in-memory deletion cache.

## Stored rows

Key fields separated by `|` are URL-escaped where noted. Reverse-time fields
replace every digit `d` with `9-d` and prefix `rt`, so ordinary key order is
newest-first for times. Multi-claim children have a 20-digit ordinal suffix
(`|00000000000000000012`) on their derived keys. The row types are:

| Key | Value |
| --- | --- |
| `schemaversion` | index schema version number |
| `missing` \| `have` \| `needed` | `1` (a pending dependency) |
| `meta:<blobRef>` | `<size>` \| `<mimeType>` |
| `have:<blobRef>` | `<size>` while dependencies are missing, or `<size>` \| `indexed` |
| `signerkeyid:<signerBlobRef>` | GPG key ID (for example `2931A67C26F5ABDA`) |
| `claim` \| `pnRef` \| `keyId` \| `date` \| `claimRef` [\| `ordinal`] | `claimType` \| `attr` \| `value` \| `signerRef` |
| `recpn` \| `ownerKeyId` \| `reverseDate` \| `claimRef` [\| `ordinal`] | permanode ref |
| `signertargetpath` \| `keyId` \| `targetRef` \| `claimRef` [\| `ordinal`] | `date` \| `baseRef` \| `Y` or `N` \| `suffix` |
| `path` \| `keyId` \| `baseRef` \| `suffix` \| `reverseDate` \| `claimRef` [\| `ordinal`] | `active` \| `targetRef` |
| `wholetofile` \| `wholeRef` \| `fileSchemaRef` | `1` |
| `fileinfo` \| `fileSchemaRef` | `size` \| `filename` \| `mimeType` \| `wholeRef` |
| `filetimes` \| `fileSchemaRef` | URL-escaped comma-separated file times (oldest, newest) |
| `imagesize` \| `fileRef` | `width` \| `height` |
| `filedigests` \| `wholeRef` | `crc32-...` \| `md5-...` \| `sha1-...` \| `sha224-...` \| `sha256-...` |
| `digesttowhole` \| `digest` \| `wholeRef` | `1` |
| `mediatag` \| `wholeRef` \| `tag` | URL-escaped value |
| `exifgps` \| `wholeRef` | `latitude` \| `longitude` |
| `exiftag` \| `wholeRef` \| `dir` \| `tag` | `type` \| `n` \| `value...` |
| `dirchild` \| `dirRef` \| `childRef` | `1` |
| `signerattrvalue` \| `keyId` \| `attr` \| `value` \| `reverseDate` \| `claimRef` [\| `ordinal`] | permanode ref |
| `deleted` \| `deletedRef` \| `reverseDate` \| `deleterClaimRef` | empty |
| `edgeback` \| `childRef` \| `parentRef` \| `blobRef` [\| `ordinal`] | `parentType` \| `name` |

Notes on values:

- `meta:` values encode schema type in the MIME type, for example
  `application/json; camliType=file`.
- `fileinfo` filename and MIME type are URL-escaped. Directories use their
  entry count as size; their `wholeRef` is empty.
- `filetimes` holds RFC 3339 times with commas separating the oldest and
  newest seen times, URL-escaped.
- `exiftag` directory numbers are 0 for IFD0, 1 for IFD1, 2 for Exif, and 3
  for GPS. `tag` is four lowercase hex digits. `n` is the number of
  components; string values are URL-escaped when needed.
- `mediatag` includes audio, video, and Apple MakerNote/QuickTime tags.
- `signerkeyid` uses a colon after the name; `meta` and `have` also use
  colons. The other row types use `|`.

## Reading and querying

Queries use `sorted.KeyValue.Get` for exact keys and `Find(start, end)` for
prefix/range scans (`queryPrefix` and `prefixRange` in `index.go` and
`corpus_meta.go`). Without a corpus, the `Index` methods read the stored rows
directly:

- Blob and file metadata: `GetBlobMeta`, `GetFileInfo`, `GetImageInfo`,
  `GetMediaTags`, `GetFileLocation`, `GetEXIF`, `GetFileDigests`.
- Permanode and claim lookups: `AppendClaims`, `PermanodeOfSignerAttrValue`,
  `SearchPermanodesWithAttr`, `GetRecentPermanodes`, `HasClaim`, `KeyId`.
- Path and edge lookups: `PathsOfSignerTarget`, `PathsLookup`, `PathLookup`,
  `EdgesTo`.
- File content and directory lookups: `ExistingFileSchemas`,
  `AppendWholeRefsOfDigest`, `GetDirMembers`, `GetWholeRef`, `FileCRC32`,
  `FileCamera`, `LivePhotoPartners`.
- Deletion and enumeration: `IsDeleted`, `EnumerateBlobMeta`,
  `EnumerateBlobs`, `StatBlobs`.

These cover the index's searches: exact/prefix lookups by blob reference,
signer, attribute and value, reverse-time ordered recent/modified lists,
path resolution, static directory children, file metadata and EXIF/media
tags, content digests, and deletion status. `SearchPermanodesWithAttr`
supports exact indexed attributes; generic fuzzy/full-text matching is not
implemented by this index. `pkg/search` evaluates the richer query language
(combinations of `attr:`, `tag:`, `filename:`, `format:`, `camera:`, date,
location, size and relation constraints) using these index/corpus APIs.

### Corpus

`KeepInMemory` / `NewCorpusFromStorage` loads the metadata prefixes listed in
`slurpPrefixes` (`meta`, `signerkeyid`, `claim`, `fileinfo`, `filetimes`,
`imagesize`, `wholetofile`, `exifgps`, `exiftag`, `mediatag`, `dirchild`,
`filedigests`) into the in-memory `Corpus`, scanning ranges in parallel and
interning blob refs, strings, and compact blob metadata. Deletes are loaded
separately. The corpus indexes claims by permanode, attributes by signer,
path/edge data, files, image sizes, media tags, dimensions, GPS, camera
metadata, and content hashes, and maintains lazy sorted permanode lists. It is
updated incrementally as blobs are indexed. Full EXIF tags and full digest
rows are read from storage on demand rather than retained in the corpus.

### Locking

`Index` implements `sync.Locker` plus `RLock`, which returns the function
that must be called exactly once to unlock. A goroutine must not take the
read lock again while holding it. Write operations hold `Lock`; corpus and
index reads rely on the caller's lock (some methods document that the caller
must hold it, for example `GetEXIF` and `HasClaim`). Read-lock holders are
recorded so a writer waiting on `Lock` can log their stacks after
`lockWaitReport`. Startup runs an integrity check against the blob source in
the background.

## Related documentation

- [Server configuration](../../doc/server-config.md)
- [Schema](../../doc/schema/README.md)
- [Search UI operators](../../doc/search-ui.md)
- [Files and permanodes](../../doc/files-and-permanodes.md)
