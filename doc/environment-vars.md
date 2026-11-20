# Environment Variables

The standard library's [strconv.ParseBool][] is used to parse boolean environment
variables.  It accepts 1, t, T, TRUE, true, True, 0, f, F, FALSE, false,
False. Any other value is an implicit false.

For integer values, [strconv.Atoi][] is used which means only base 10 numbers are
valid.

[strconv.ParseBool]: https://golang.org/pkg/strconv/#ParseBool
[strconv.Atoi]: https://golang.org/pkg/strconv/#Atoi

## General

`AWS_ACCESS_KEY_ID` (string)
and
`AWS_ACCESS_KEY_SECRET` (string)
: See http://docs.aws.amazon.com/fws/1.1/GettingStartedGuide/index.html?AWSCredentials.html.
  Used in s3 tests.  If not set some tests are skip.  If set, queries will be
  sent to Amazon's S3 service.

`CAMLI_APP_BINDIR` (string)
: Path to the directory where Perkeep first looks for the server applications
  executables, when starting them. It looks in PATH otherwise.

`CAMLI_AUTH` (string)
: See [server-config](server-config.md).
  Used as a fallback in pkg/client.Client (except on android) when
  configuration files lack and 'auth' entry.  If a client is using the -server
  commandline to specify the Perkeep instance to talk to, this env var
  takes precedence over that specified in the configuration files.

`CAMLI_BASEURL` (string)
: URL set in devcam to act as a baseURL in the devcam launched perkeepd.

`PERKEEP_CACHE_DIR` (string)
or
`CAMLI_CACHE_DIR` (string)
: Path used by [pkg/osutil](/pkg/osutil) to override operating system specific
  cache directory.

`CAMLI_CONFIG_DIR` (string)
: Path used by pkg/osutil to override operating system specific configuration
  directory.

`CAMLI_DBNAME` (string)
: Backend specific data source name (DSN).
  Set in devcam to pass database configuration for the indexer to the devcam
  launched perkeepd.

`CAMLI_DEFAULT_SERVER` (string)
: The server alias to use by default. The string is the server's alias key
  in the client-config.json "servers" object. If set, the `CAMLI_DEFAULT_SERVER`
  takes precedence over the "default" bool in client-config.json.

`CAMLI_DEV_CAMLI_ROOT` (string)
: If set, the base directory of Perkeep when in dev mode.
  Used by [pkg/server](/pkg/server) for finding static assests (js, css, html).
  Used as a signal by [pkg/index/\*](/pkg/index) and [pkg/server](/pkg/server)
  to output more helpful error message when run under devcam.

`CAMLI_DEV_CLOSURE_DIR` (string)
: Path override for [pkg/server](/pkg/server). If specified, this path will be
  used to serve the closure handler.

`CAMLI_DISABLE_IMPORTERS` (bool)
: If true, importers are disabled (at least automatic background
  importing, e.g. at start-up). Mostly for debugging.

`PERKEEP_UNSAFE_NO_FSYNC` (bool)
: If true, storage doesn't sync what it writes to disk: blobs' files (of
  `localdisk` and `diskpacked`), their directories, and the index's SQLite
  or LevelDB database. That's much faster where syncs are slow, as on
  network storage, but a crash or power loss can lose, or corrupt, what was
  written before it. For development servers only; perkeepd logs a warning
  when it's set.

`PERKEEP_STRAVA_MAX_ACTIVITIES` (positive integer)
: Limit each Strava importer run to the most recent N activity summaries,
  including activities already imported. Reaching the cap counts as a
  successful run. Unset or empty means no cap; other nonpositive or invalid
  values fail before API requests. Set this in the server's environment,
  for example `PERKEEP_STRAVA_MAX_ACTIVITIES=10` for testing.

`PERKEEP_FITNESS_TILE_URL` (string)
: Raster basemap provider for viewed fitness thumbnails. Unset or empty
  defaults to `https://tile.openstreetmap.org/{z}/{x}/{y}.png`, without an
  API key. Set to `off` to disable external tiles and show route-only previews.
  A custom URL template must contain `{z}`, `{x}`, and `{y}`.
  No map prefetching occurs during imports or indexing.

`PERKEEP_FITNESS_TILE_CACHE_DIR` (string)
: Private directory for HTTP-aware tile and derived PNG caches, not archived
  blobs or claims. Defaults to `perkeep/fitness-tiles` under the operating
  system's user cache directory. The administrator manages disk usage.
  On Windows, protect a custom cache directory with a private Windows ACL;
  Unix permission bits do not control Windows access.

`PERKEEP_FITNESS_TILE_USER_AGENT` (string)
: Stable application identification sent to the configured tile provider.
  Defaults to `Perkeep/<version> (+https://perkeep.org/)`, with a signer-derived
  `operator-id` for OpenStreetMap only; see [fitness previews](schema/fitness.md#web-ui-rendering).
  An explicit value replaces the whole header, including the operator ID.
  Do not use anonymous library defaults or impersonate another application.

`PERKEEP_FITNESS_TILE_ATTRIBUTION` (string)
and
`PERKEEP_FITNESS_TILE_ATTRIBUTION_URL` (string)
: Visible map credit and its licence link. Defaults are
  `© OpenStreetMap contributors` and `https://www.openstreetmap.org/copyright`.
  Custom providers must be credited according to their terms.

`CAMLI_FORCE_OSARCH` (bool)
  Used by make.go to force building an unrecommended OS/ARCH pair.

`CAMLI_HELLO_ENABLED` (bool)
: Whether to start the hello world app as well. Variable used only by devcam server.

`CAMLI_IGNORED_FILES` (string)
: Override client configuration option 'ignoredFiles'.  Comma-seperated list of
files to be ignored by [pkg/client](/pkg/client) when uploading.

`CAMLI_INCLUDE_PATH` (string)
: Path to search for files.
  Referenced in [pkg/osutil](/pkg/osutil) and used indirectly by
  [go4.org/jsonconfig.ConfigParser](http://go4.org/jsonconfig#ConfigParser) to search for
  files mentioned in configurations.  This is used as a last resort after first
  checking the current directory and the Perkeep config directory. It should
  be in the OS path form, i.e. unix-like systems would be
  /path/1:/path/two:/some/other/path, and Windows would be C:\path\one;D:\path\2

`CAMLI_KEYID` (string)
: Optional GPG identity to use, taking precedence over config files.
  Used by devcam commands, in config/dev-server-config.json, and
  config/dev-client-dir/client-config.json as the public ID of the GPG
  key to use for signing.

`CAMLI_KV_VERIFY` (bool)
: Enable all the VerifyDb\* options in modernc.org/kv, to e.g. track down
  corruptions. Deprecated along with the "kv" index type; see
  https://github.com/perkeep/perkeep/issues/1850.

`CAMLI_LEVELDB_ENABLED` (bool)
: Use syndtr/goleveldb as the indexer. Variable used only by devcam server.

`CAMLI_MEMINDEX_ENABLED` (bool)
: Use a memory-only indexer. Supported only by devcam server.

`CAMLI_NO_FILE_DUP_SEARCH` (bool)
: This will cause the search-for-exists-before-upload step to be skipped when
  pk put is uploading files.

`CAMLI_PPROF_START` (string)
: Filename base to write a "<base>.cpu" and "<base>.mem" profile out
  to during server start-up.  Used to profile index corpus scanning,
  mostly.

`CAMLI_PUBLISH_ENABLED` (bool)
: Whether to start the publisher app as well. Variable used only by devcam server.

`CAMLI_SCANCAB_ENABLED` (bool)
: Whether to start the scanning cabinet app as well. Variable used only by devcam server.

`CAMLI_SECRET_RING` (string)
: Path to the GPG secret keyring, which is otherwise set by identitySecretRing
  in the server config, and secretRing in the client config.

`CAMLI_DISABLE_CLIENT_CONFIG_FILE` (bool)
: If set, the [pkg/client](/pkg/client) code will never use the on-disk config
  file.

`CAMLI_TRACK_FS_STATS` (bool)
: Enable operation counts for fuse filesystem.

`CAMLI_TRUSTED_CERT` (string)
: Override client configuration option 'trustedCerts'.
  Comma-seperated list of paths to trusted certificate fingerprints.

`CAMPUT_ANDROID_OUTPUT` (bool)
: Enable pkg/client status messages to print to stdout. Used in android client.

`PK_DISABLE_THUMB_CACHE` (bool)
: If true, no thumbnail caching is done, and URLs even have cache
  buster components, to force browsers to reload a lot.

`CAMLI_REDO_INDEX_ON_RECEIVE` (bool)
: If true, the indexer will always index any blob it receives, regardless of
  whether it thinks it's done it in the past. This is generally only useful when
  working on the indexing code and retroactively indexing a subset of content
  without forcing a global reindexing.

`CAMLI_REINDEX_START` (string)
: Blobref to start a full reindex at; blobs sorting before it are skipped.
  Because a rebuild starts from an empty index, the skipped blobs end up
  unindexed, so this is only for shortening a profiling run, not resuming an
  interrupted rebuild.

`PERKEEP_FETCH_AHEAD` (int)
: Number of blobs to fetch ahead of the consumer during an index rebuild or a
  storage scrub, keeping that many fetches in flight to hide network latency;
  results are delivered as fetches complete, in no particular order. Unset,
  0, or invalid disables read-ahead; values above 256 are capped at 256.
  The depth counts blobs, not bytes: the memory held is the depth times the
  sizes of the blobs in flight, so a depth of large blobs can hold arbitrarily
  much RAM. Scrub runs 4 shards at once, so its in-flight fetches are
  multiplied by 4. For a full walk over S3 or another cloud storage, set
  `cacheSize` to 0 on the storage: its default cache buffers each fetched blob
  whole in memory, so read-ahead would hold that many blobs in RAM.

`PERKEEP_REINDEX_MAX_PROCS` (int)
: Number of concurrent goroutines used by `perkeepd --reindex` to index blobs.
  Defaults to the number of CPUs. See also `PERKEEP_FETCH_AHEAD`.

`CAMLI_VAR_DIR` (string)
: Path used by [pkg/osutil](/pkg/osutil) to override operating system specific
  application storage directory. Generally unused.

`CAMLI_S3_FAIL_PERCENT` (int)
: Number from 0-100 of what percentage of the time to fail receiving blobs
  for the S3 handler.

## Development

`CAMLI_DEBUG` (bool)
: Used by perkeepd and pk put to enable additional commandline options.
  Used in pkg/schema to enable additional logging.

`CAMLI_HTTP_DEBUG` (bool)
: Enable per-request logging in [pkg/webserver](/pkg/webserver).

`CAMLI_DEBUG_CONFIG` (bool)
: Causes pkg/serverconfig to dump low-level configuration derived from
  high-level configuration on load.

`CAMLI_DEBUG_X` (string)
: String containing magic substring(s) to enable debugging in code.

`CAMLI_DEBUG_UPLOADS` (bool)
: Used by [pkg/client](/pkg/client) to enable additional logging.

`CAMLI_DEBUG_IMAGES` (bool)
: Enable extra debugging in [pkg/images](/pkg/images) when decoding images.
  Used by indexers.

`CAMLI_SHA1_ENABLED` (bool)
: Whether to enable the use of legacy sha1 blobs. Only used for development, for
  creating new blobs with the legacy SHA-1 hash, instead of with the current one.
  It does not affect the ability of Perkeep to read SHA-1 blobs.

`CAMLI_FAST_DEV` (bool)
: Used by dev/demo.sh for giving presentations with devcam server/put/etc
  for faster pre-built builds, without calling make.go.

`DEV_THROTTLE_KBPS` (integer) and `DEV_THROTTLE_LATENCY_MS` (integer)
: Rate limit and/or inject latency in pkg/webserver responses. A value of 0
  disables traffic-shaping.

`RUN_BROKEN_TESTS` (bool)
: Run known-broken tests.

`PERKEEPD_ADMIN_TEST_MAIN` (string)
: Internal subprocess-test switch. When set to `1`, the perkeepd test binary
  runs the normal CLI entry point instead of the Go test runner. Set only by
  the admin command tests; it has no effect on the production perkeepd binary.

`PERKEEP_TEST_BIN_DIR` (string)
: Directory of prebuilt perkeepd, pk, pk-get, pk-put, pk-import-runkeeper,
  pk-mount, and webdav binaries
  for tests that start a test World (pkg/test) to use, instead of building
  their own. `devcam test` sets it, building the binaries once for all test
  packages, when testing the whole tree.

`PERKEEP_RUNKEEPER_TEST_ARCHIVE` (string)
: Path to a private Runkeeper export ZIP used by the opt-in importer and
  standalone CLI integration tests. If unset, those tests are skipped.
  The tests import into isolated temporary storage; do not add personal
  archives to the repository.

`PERKEEP_TEST_FIRESTORE_PROJECT` (string)
: Google Cloud project ID of a Firestore database (native mode) for the
  Firestore sorted.KeyValue tests to use, through the Application Default
  Credentials. The tests write to, and then delete, a collection of their
  own with a random name. If not set, the tests are skipped. With
  `FIRESTORE_EMULATOR_HOST` also set, they run against the emulator
  instead, and the project ID can be any string.

`PERKEEP_TEST_MYSQL_HOST` (string)
: host[:port] of a MySQL server for the MySQL tests to use (user "root",
  password "root"). Each test creates and then drops its own database. If
  not set, the tests are skipped; if set and the server is unreachable, they
  fail. To run one locally:
  `docker run -d --rm -p 127.0.0.1:3306:3306 -e MYSQL_ROOT_PASSWORD=root mysql:8`
  and set `PERKEEP_TEST_MYSQL_HOST=127.0.0.1`.

`PERKEEP_TEST_POSTGRES_HOST` (string)
: Host of a PostgreSQL server (on the default port) for the PostgreSQL tests
  to use (user "postgres", password "postgres"). Each test creates and then
  drops its own database. If not set, the tests are skipped; if set and the
  server is unreachable, they fail. To run one locally:
  `docker run -d --rm -p 127.0.0.1:5432:5432 -e POSTGRES_PASSWORD=postgres postgres:18`
  and set `PERKEEP_TEST_POSTGRES_HOST=127.0.0.1`.

## Undocumented

These variables are yet to be documented:

`CAMLI_API_HOST` (todo)

`CAMLI_APP_LISTEN` (todo)

`CAMLI_DEBUG_QUERY_SPEED` (todo)

`CAMLI_DEV_MAP_CLUSTERING` (todo)

`CAMLI_FAKE_STATUS_ERROR` (todo)

`CAMLI_MORE_FLAGS` (todo)

`CAMLI_MORE_FLAGS` (todo)

`CAMLI_QUIET` (todo)

`CAMLI_SERVER` (todo)

`CAMLI_SYNC_VALIDATE` (todo)

`CAMLI_TWITTER_FULL_IMPORT` (todo)

`CAMLI_TWITTER_SKIP_API_IMPORT` (todo)

`DEV_THROTTLE_KBPS` (todo)

`DEV_THROTTLE_LATENCY_MS` (todo)

`PERKEEP_MASTODON_FULL_IMPORT` (todo)
