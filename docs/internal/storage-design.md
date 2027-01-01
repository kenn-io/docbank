# Storage design

Keep document policy in Docbank and physical storage mechanics in Kit.
SQLite records the virtual tree and which content the vault retains.
`go.kenn.io/kit/packstore` publishes, reads, packs, and retires physical objects.

This page owns contributor constraints and the recorded resource measurements.
[Storage](../architecture/storage.md) owns the current schema and upgrade
contract. [Audited History](../architecture/audited-history.md) owns the current
audit boundary and normative record definitions.

## Authority model

Four layers answer different questions:

1. A `nodes` row says a document or directory exists in the virtual tree; a
   file points at its current immutable version.
2. A `content_versions` row binds stable document identity and node revision to
   one blob hash, size, media type, and stable version UUID.
3. A `blobs` row says a content hash is an authorized member of the physical
   store and may be read through docbank.
4. Store-scoped location rows say which verified filesystem or S3-compatible
   stores may satisfy the blob, and whether each representation is loose or
   packed. Kit owns the physical mechanics; Docbank owns placement authority.

These layers must not be collapsed. Node reachability is product policy; blob
membership is docbank's physical authority boundary; offsets, reader caches,
and repacking are storage mechanics.

Persisted rendition-artifact roles are recognized by a store-owned Go registry,
which also supplies their stable order to backup derivative statistics. Retention
and provider-request authorization remain separate policy checks. The
`rendition_artifacts.role` column remains unconstrained text; unknown values
fail closed in Go.

Visual-preview generations use the canonical recipe fingerprint. The local
processor descriptor names byte-producing choices without treating the ambient
Go runtime version as identity; a descriptor revision is the deliberate
re-render signal.

The built-in visual-preview recipes are grid at 512 pixels, fit at 2560, and
large at 4096. Recipe fingerprints select immutable generations directly.
Grid and fit publication preserve the single legacy active head; new large
publication advances it. Cached ensure returns the exact generation without
publication. Receipt-backed publication populates a missing head without
replacing a different active generation.

The daemon uses `processing.Backfill` to produce missing grid generations for
included assets' selected display versions. The absence query is the queue.
Transient failures retry, and restart discovers unfinished work again. Ready,
unsupported, and failed generations all complete that version/recipe key.
Fit and large are produced on request. Every ready generation remains a blob
root and travels through the existing metadata backup and restore contract.

Stable node IDs are document identity. Paths are derived from parent/name rows
and can change or be reused. Blob hashes are content identity. Two nodes may
share a blob without sharing document identity.

## Multi-store physical authority

The built-in filesystem primary is fixed for the first multi-store release and
receives every ingest before any secondary policy applies. `blob_stores`
records stable store identity, kind, role, lifecycle, binding-profile name, and
ownership epoch. `blob_locations` grants per-hash authority under a store and
generation. Pack and pack-entry identity is `(store_id, pack_id)`, so one
logical hash may be loose in one store and packed in another.

Binding profiles remain machine-local `config.toml` data. Catalog rows never
contain filesystem paths, S3 endpoints, buckets, prefixes, or credentials.
Runtime health is also observation rather than authority: missing bindings,
offline endpoints, corruption, and ownership mismatch affect candidate
ordering and typed findings without silently rewriting catalog rows.

Every secondary namespace carries a Kit ownership marker with vault ID, store
ID, and epoch. A fresh marker check gates destructive work. Explicit takeover
writes a new epoch before catalog adoption, fencing a restored clone or former
owner. Filesystem path comparison is only a fast-fail convenience; the marker
is the authority boundary.

Placement copies and read-back verifies bytes outside SQLite, then performs a
short revalidating Go-owned catalog transaction. It never holds a database
transaction across network I/O. Backup holds a preservation lease for the
complete capture; placement, repair, salvage, and evacuation commits take its
exclusive side so logical JSONL membership and the deterministic placement
artifact share one authority boundary. SQL triggers remain limited to
mechanical pack aggregate projections, never placement policy.

## Immutable content and mutable organization

Canonical blobs are immutable SHA-256 objects. Rewriting bytes in place would
make the path lie about content identity, surprise every deduplicated reader,
and lose crash-safe history. All logical mutation therefore happens in SQLite:
moves, renames, trash, restore, and content-pointer replacement.

The schema enforces the invariants that every writer must obey:

- exactly one root through a partial unique index on a constant expression;
- live sibling names are unique while trashed names do not reserve a path;
- file nodes have a current content version belonging to that node and
  directories do not;
- foreign keys prevent deleting a blob row while any content version references
  it;
- version and introducing-operation UUIDs are random, non-allocator identities,
  with one version per node revision and node/operation pair; and
- node IDs use `AUTOINCREMENT` and are never recycled into a dangling external
  reference.

Store code adds validation that SQL cannot express economically: Unicode NFC
normalization, rejection of empty/dot/slash/NUL names, ancestry checks for
cycle prevention, revision preconditions, and size agreement.

New-file creation inserts the node before its initial content version in the
same transaction. SQLite checks pending foreign-key references when the version
is inserted. A partial index on `content_versions(source_version_id)` finds
referring reverts without scanning version history. It omits versions with no
revert source.
Indexes on `photo_assets.display_file_id` and `display_override_file_id` find pending references when a photo file is inserted.

Collection membership uses an index on provenance by import and node. Tag pages use an index by tag and node.
Live tag pages cache trash counts per tag using the tag revision, assignment count, and change feed epoch. The cached sequence records how far the count has been checked. A page reuses the count when the retained feed covers the interval through its snapshot and contains no `trashed` or `restored` events; a retention gap forces a recount. Removing an assigned node changes the tag revision and assignment count. A cache miss counts through the smaller of the tag assignments and trashed nodes. Bootstrap replaces the older tag-only index with the tag-and-node index.

Virtual-path lookup normalizes names in Go, walks the live sibling-name index
with one query, and loads metadata only for the final node. Nested paths use
a recursive query. Reads use the caller's transaction when supplied. A missing
ancestor takes precedence over an invalid name later in the path.

Trash restore first probes the original name and its first suffix. If both
are occupied, one recursive query probes exact live sibling names in suffix
order and stops at the first gap. This avoids a database call per occupied suffix while preserving the
smallest available name, case sensitivity, and extension placement.

Filename search results, collection member pages, and candidate revalidation
for expanded or reranked document searches resolve the selected nodes' paths
with one recursive query. Input positions preserve result order and repeated
node IDs. Collection paths use the same read transaction as the summary and
member page. Candidate revalidation refreshes only the surviving candidates'
paths in its revalidation transaction,
after checking current versions, scope, and evidence. A single survivor keeps
the single-node path lookup. Concurrent moves cannot mix those checks with
paths from a later snapshot. Explained content search also resolves its selected
paths in one batch, inside the same lexical-generation read that selects the
content and evidence. The batch preserves candidate order and does not change
ranking or truncation. One content candidate keeps the single-node lookup.

Folder-scoped search builds a recursive set of the selected directory and its
live descendant directories, then tests each matching result's immediate parent. Files stay
out of that set, and the selected directory is not its own descendant. The
query reads current topology, so moving a subdirectory into or out of the scope
changes which descendants match. Name and content queries start from index matches;
name queries select the page before loading full metadata. The directory walk
uses `nodes_live_children`, and published text finds attachments through the
`rendition_attachments_build` index. Few-hit searches avoid scanning every file
in the folder. Cost still grows with live directories and matching copies across
the vault, so heavily duplicated content can cost as much as unscoped search.

Collection list pages discover active membership once for both the exact total
and page selection. File counts and current byte totals are calculated only for
the selected collections. The single statement keeps membership, labels, totals,
and summaries in one snapshot. Empty or exhausted pages still return the exact
collection count.

Duplicate references preview up to 16 active operational collections. The query
reads one extra membership to detect truncation. When all memberships fit, the
preview supplies the exact count; larger sets use a separate count in the same
read snapshot. Empty membership returns an empty preview and a zero total.

## Durable write ordering

The ingest invariant is **bytes before reference**:

1. Open the source without following a final symlink and confirm the opened
   object is a regular file.
2. Stream and hash it into the Kit store.
3. Kit writes staging bytes, fsyncs, renames to the canonical loose path, and
   fsyncs the containing directory.
4. Only after durable publication may the SQLite transaction insert the blob,
   node, initial content version, ingest, and provenance rows.

A crash after step 3 but before step 4 leaves an untracked physical object. It
is harmless because no `blobs` row authorizes it; GC's physical scan can remove
it. Reversing the order could commit a node whose bytes vanish after power
loss, which is not recoverable through metadata.

Load-file imports save up to 32 files concurrently, then add each record's
documents in input order, just before its receipt. Retries reuse them.
Cancellation and failure remove documents without receipts, except those whose
content was replaced.

Local filesystem imports prepare up to 32 files concurrently through
the same durable writer. After all preparations finish, one transaction
saves metadata for the prepared files in input order. Successful preparations
share verified creation receipts for matching hashes, so an earlier duplicate
can restore missing catalog authority even when a later input published the
bytes first. Failed preparations cannot supply these receipts.
Directory creation and traversal errors finish
earlier pending files first, preserving name conflicts and report order.
Replacement imports observe each target before reading its source and keep that
revision as the commit precondition. Before observing a repeated normalized
destination name, they finish the pending group so the later input sees the
earlier input's committed version. Concurrent edits still fail the revision check;
targets observed as absent use exact creation without name suffixes. No sync or
SQLite commit policy changes for either path.

The overlap test uses `testing/synctest` to wait until all 32 writers block at directory sync before it checks metadata, so filesystem latency cannot trigger a barrier timeout.

The importer serializes progress callbacks and waits for every writer before
returning, including on cancellation. The caller's mutation lease covers this
whole interval. Loose-duplicate cleanup also waits for the group's preparations;
it cannot remove a packed duplicate while a sibling writer is verifying it.
Cancellation cleans prepared duplicates backed by packs and leaves unreferenced
loose content for exclusive GC, just as other failed writes do.

Local add, automatic `docbank document put`, and load-file package staging use the same
pinned byte detector after reading the source prefix and keep the `.eml` rule
first. A valid extension refines unknown bytes, including empty files, a
compatible hierarchy or alias, or one of the closed suffix cases. Explicit
`put --mime-type` remains caller-controlled. The selected MIME type is recorded
on each immutable content version. A changed source adds a version with its
new observation, while unchanged bytes keep the existing version and MIME
type.

The dedup fast path validates that an existing canonical object is structurally
eligible. It does not rehash same-sized bytes on every duplicate ingest because
that doubles common-path I/O without systematically protecting existing
references. Full content validation belongs to `verify`, which covers every
authorized blob.

Read-ahead buffers at most 64 KiB per blob writer. If the source ends before
that buffer fills, Docbank passes the complete bytes to Kit's in-memory writer.
Kit hashes those bytes before touching staging, so a duplicate avoids temporary
writes, compression, and cleanup. The compression minimum and savings policy
still govern new blobs, and the existing object's type, size, and durability
checks still apply. A 32-file local import batch can retain at most 2 MiB of
read-ahead buffers. Larger sources continue through the streaming writer. Once
it knows the hash, Kit checks for a durable existing object before syncing the
staging file. A duplicate discards that unsynced temporary copy. This check holds
the same per-hash lock as repair, so repair cannot change the object during verification. New content is
synced outside that lock and checked again under the lock before publication.

Content replacement uses the same ordering. A cheap node/revision check occurs
before reading a potentially large request, but it is only an optimization.
After durable publication, the metadata transaction repeats the target and
revision checks, authorizes the blob, inserts one `content_replace` version,
advances the current pointer, and bumps the node revision. A race or failed
precondition may leave an untracked physical object, never a half-installed
head.

## Ingest convergence

Bulk ingest is intentionally restartable. The ingester finds live files in the
destination whose current content has the incoming hash, then reads their active
provenance in the same query. An operational origin matches when its source kind
and normalized basename match the incoming file, even if the stored node was
renamed. Embedded references remain opaque. A file without active provenance
matches only within the incoming name's numeric suffix family. The first matching
node by ID is reused; identical bytes under distinct source names remain separate
documents.

Candidate IDs are selected through the blob index before joining provenance, so
the query avoids one database call per candidate and can stop reading origins
after a match. It still examines same-content candidates as their count grows.
When no origin matches, the next free name in the numeric suffix family receives
the new node; existing content is preserved.

If a file fails during the transaction, the importer rolls back the group and
retries each file separately. If the commit outcome is unknown, the importer
stops without retrying. Cancellation stops further writes, but a commit already
in progress can finish.
The importer collects source errors and continues, so rerunning after permissions or mount
problems converges without discarding prior progress. The destination directory
is ID-based once resolved so a concurrent move cannot cause later files to
recreate an old path.

Labeled imports defer missing directories until the label can be admitted
atomically. While files remain to be imported, each committed directory
resolution updates the pending plans. Finalization validates and commits the
remaining directories in one transaction, then returns the report and discards
the plans. It does not rebase plans after that final commit. An empty tree still
creates its directories but leaves no collection receipt or initial label.

Preflight and import share one request-scoped source-selection compiler and
explicit-root-symlink model. Include and exclude patterns use Go's
`path.Match` grammar over slash-normalized source-relative paths; a pattern
without `/` matches basenames at any depth, and exclusions win. Include rules
filter regular files only, so a directory remains traversable when a descendant
may match. Preflight stops at filesystem metadata: it never opens a regular
file, hydrates cloud content, creates a destination, records an ingest, or
writes a blob. Watched inboxes combine literal `exclude` entries with
`exclude_patterns` compiled and matched by the shared source-selection code. Watch
status reports the effective `exclude_patterns` list, including the default
patterns unless `default_excludes = false`. The
report therefore predicts selection and size-policy outcomes, not future
readability. Detailed findings and extension groups are bounded while their
aggregate counts remain complete, preventing an adversarial tree from creating
an unbounded API response.

## Trash, permanent deletion, and GC

Deletion is deliberately three-stage:

1. Trash stamps a subtree and records original parent/name recovery context.
2. Trash empty permanently removes eligible tree metadata.
3. GC removes unreachable blob authority and any loose physical content.

The third stage removes loose files immediately. For packed content it only
makes the immutable range logically dead; a separate repack maintenance pass
rewrites live ranges and retires sparse source packs. No removal command folds
that physical rewrite into logical deletion.

Trashed nodes retain their content versions. Permanent node deletion cascades
through those versions and may make a blob row a GC candidate, but it does not
itself claim disk space. GC treats every `content_versions` row—current or
historical—as a reachability root, and backup capture uses the same shared root
list for portable blob authority. GC-only holds stay outside portable backup
authority; new logical reference types must be added to reachability before
their schema is usable.
Every column that references `blobs(hash)` needs an index led by that column,
because deleting a blob row checks each reference.

GC and ingest cross SQLite/filesystem boundaries. The daemon maintenance gate
prevents a mutation from deduplicating against bytes between GC's reachability
decision and physical deletion.

Operator-requested maintenance keeps its existing operation lifetime. Scheduled
packing requests cancellation at its interval and releases the gate only after
the canceled operation returns. Kit owns safe physical cancellation, and each
retry re-derives indexed loose work. A filesystem call that ignores context can
delay the return.

Loose bytes can be removed immediately and reported as reclaimed. Removing a
packed mapping makes its immutable range logically dead; disk space is pending
repack and must be reported separately.

## Kit boundary

Kit owns:

- durable loose publication and canonical paths;
- mixed loose/packed reads;
- pack reader caching and reader-safe retirement;
- staging cleanup, orphan reconciliation, pack, unpack, and repack mechanics;
- physical deletion ordering, cancellation, and maintenance budgets.

Docbank owns:

- the SQLite schema and catalog adapter;
- the meaning of blob membership and liveness;
- transactional mapping changes and compare-and-swap policy;
- trash, version, provenance, and future external-reference semantics;
- daemon commands, scheduling, logging, and product output.

Sequential reads use Kit's verified stream rather than its buffered
read-seek compatibility API. Bytes from either a loose object or a pack are
provisional until the reader reaches terminal EOF or `Verify` succeeds. An
early `Close` deliberately reports incomplete verification and never drains
the remaining object in the background. HTTP delivery, single-node and
vault-wide verification, and backup capture must therefore consume through
that terminal boundary; existence probes retain the buffered open-and-close
path because they ask about catalog authority, not fresh byte evidence.

Docbank deliberately separates two policies. New local and remote writes may
admit one loose object through 64 TiB, matching the chunked-backup ceiling.
Kit's packed-read, maintenance, and packed-restore `BlobBytes` limit remains
64 MiB. Kit v0.8 keeps
catalog-authorized larger loose objects available through the same verified
`OpenStream`; they remain eligible for backup but not packing. Do not add a
second Docbank loose-stream adapter or mistake the packed limit for a
read-availability boundary. Raising either application policy needs downstream
measurements first: pack preparation can use about 2.004 times raw size in
scratch per concurrent object, and active stream leases can temporarily raise
open descriptors above the idle reader-cache bound.

Repack commits replacement mappings before retiring an old immutable pack. If
Kit returns `ErrPackRetirementDeferred`, the catalog change must not be rolled
back: the old pack is now an untrusted physical orphan, not authority. Docbank
reports the condition as retryable cleanup. After external readers or Windows
file locks release it, the operator runs `storage pack`; Kit's orphan
reconciliation verifies current authority and removes the redundant source.

## Current resource envelope

`internal/backupapp/resource_benchmark_test.go` is the reproducible downstream
gate for the real SQLite catalog and Docbank adapters:

```bash
go test -tags fts5 ./internal/backupapp -run '^$' \
  -bench '^BenchmarkDocbank' -benchtime=1x -benchmem -count=1
```

The peak-RSS figures use a prebuilt test binary so compilation is outside the
measurement. On macOS, reproduce the full and 1 GiB loose-only runs with:

```bash
go test -c -tags fts5 -o /tmp/docbank-resource.test ./internal/backupapp
/usr/bin/time -l /tmp/docbank-resource.test -test.run '^$' \
  -test.bench '^BenchmarkDocbank' -test.benchtime=1x -test.benchmem -test.count=1
/usr/bin/time -l /tmp/docbank-resource.test -test.run '^$' \
  -test.bench '^BenchmarkDocbankLoose' \
  -test.benchtime=1x -test.benchmem -test.count=1
```

Record `maximum resident set size`; other operating systems need their
equivalent external process measurement rather than Go's cumulative `B/op`.

The recorded darwin/arm64 baseline used an Apple M4 Max, Go 1.26.4, and Kit
v0.8.0. These are measurements of that toolchain and hardware, not a claim about
the current dependency versions:

| Workload | Throughput | Heap allocated per operation | Additional stream descriptors |
| --- | ---: | ---: | ---: |
| verified loose read, 64 MiB | 2,570 MB/s | 12,944 bytes | 1 |
| verified packed read, 64 MiB | 2,159 MB/s | 15,928 bytes | 1 |
| write + pack + sparse repack, 64 MiB total | 145 MB/s | 75,589,880 bytes cumulative | — |
| snapshot + verify + loose restore, 64 MiB, one job | 633 MB/s | 71,131,056 bytes cumulative | — |
| durable loose write, 1 GiB | 295 MB/s | 49,624 bytes | — |
| verified loose read, 1 GiB | 2,639 MB/s | 12,944 bytes | 1 |
| snapshot + verify + loose restore, 1 GiB, one job | 950 MB/s | 49,987,056 bytes cumulative | — |

A prebuilt benchmark binary running all seven workloads sequentially peaked at
109,953,024 bytes (104.9 MiB) resident. Running only the three 1 GiB loose
workloads peaked at 49,348,608 bytes (47.1 MiB) resident. The full
suite retains allocator and codec high-water state from prior maintenance, so
the larger number is the appropriate whole-process capacity baseline. `B/op`
for compound maintenance and backup rows is cumulative allocation across
several streaming stages, not peak live heap; the external RSS measurements
are the process envelopes.

Resource policy still needs capacity beyond RSS. Incompressible preparation at
the 64 MiB ceiling can require about 128.256 MiB of scratch for one object.
Docbank serializes maintenance, so pack/repack currently has one preparation in
flight; future backup concurrency must multiply scratch and codec windows by
its explicit job count. The mixed reader keeps at most 16 idle pack descriptors,
and each concurrent loose or packed stream can add one descriptor until EOF or
`Close`. Cancellation and early-close cleanup remain mandatory race-tested
gates, not benchmark outcomes.

The 1 GiB benchmarks exercise a representative large object through Docbank's
production admission path, Kit's durable loose writer, the mutation and SQLite
authority boundary, native
verified `OpenStream`, and the real backup adapters. They do not admit the
object to packing. They demonstrate bounded streaming above the 64 MiB packed
limit, not maximum-object-size performance. The 64 TiB admission bound comes
from the backup recipe representation, not a measurement at that size. A large object
still needs roughly its raw size for live storage, repository storage, and a
simultaneous restore target in the incompressible case.

Any proposal to change admission or maintenance limits, reader slots, or
backup concurrency must rerun this suite on representative target hardware and
revise this envelope.

## Logical metadata portability

### Photo asset authority

Photo tables index ordinary file nodes; they do not copy blob hashes, sizes,
MIME data, or content versions. `photo_assets` owns asset kind, exclusion,
revision, a nullable `representative_rank`, and selected or overridden display pointers.
The highest representative rank within a burst records its latest explicit choice;
every explicit choice, including rechoosing the displayed frame, gets a fresh rank.
A choice or its Undo advances the asset revision and leaves file flags unchanged.
Schema 41 adds the internal `representative_sequence` on `photo_library_settings`. It never rewinds
with Undo and leaves the public settings revision unchanged. JSONL v2 requires and preserves this sequence, including its empty NULL value. Imports of v1 backups default it to 0.
Representative receipts must reference existing photo assets. Each file's `flag_owner` stores `"return"` when Return owns its flag and an empty string otherwise. A Return replaces earlier Return flags for that set until an independent flag edit, including a same-value edit, clears ownership. Rating and caption edits preserve ownership. Keep all and Keep selected record a receipt when they make an unchanged Return pick explicit, advancing only files whose ownership changes. Undo and Undo of Undo restore the recorded values and ownership together. JSONL v2 preserves `flag_owner` in files and receipt snapshots; v1 backups have no stack-decision ownership. Every current authored record includes this text field. Canonical audit records retain it.
`photo_library_settings` owns the vault-wide display preference, `burst_gap_seconds`
(default 2, range 1–30), the nullable override columns `backup_interval_seconds`,
`backup_keep_last`, and `hidden_unlock_lifetime_seconds`, and their shared revision.
Metadata settings records preserve these overrides under the same field names.
Absent backup overrides inherit config.toml; an absent Hidden lifetime override uses five minutes.
One settings update can change these values; API callers use `reset_preference: true` to reset the
preference while changing the gap. Audited vaults support gap-only changes, representative choices, and representative Undo through the global attached-metadata allocation chain. The representative rank is keyed by asset ID; the gap and sequence share the vault singleton identity. Default records are omitted: no representative, gap 2, sequence 0. Choice advances the sequence once; Undo retains its high-water mark. These writes, their revisions, and receipts commit together. A settings request that also changes the display preference remains refused under audit. `photo_files` owns the
role, revision, authored decisions, and same-asset sidecar relationship for each
node. Its first operational `source_provenance_identity` preserves original checkout and sidecar filenames through replacement, pruning, and backup. Detached rows have NULL asset membership and no sidecar pointer; reattachment
reuses their stable identity and decisions. A sidecar never
becomes a display member, and its source must be a RAW or image member in the
same asset.

Image and concrete video files enroll at the end of each file creation owner.
Email children are excluded through `email_document_relations`, while
processing sources remain eligible. Automatic enrollment writes no human
receipt. Existing graphs survive ordinary trash and restore; permanent node
deletion removes memberships, repairs display pointers, advances each
affected asset once, and retains an empty asset row.
The unreleased authored receipt extension includes optional keyword deltas and node revision fences so fields and keywords undo together. Authored receipts share a 2 MiB JSON limit across edits, stack decisions, Undo, and restore. Metadata JSONL advances to v2; restore still accepts v1 streams, while older readers refuse these unknown receipt members.

Unaudited permanent deletion removes authored receipts that reference a deleted
target or sidecar and their dependent undo receipts in the same transaction.
Deleting one member removes its whole batch receipt even when other members survive.

Browser imports store a versioned revision header and compact checkpoint in one private JSONL file per browser profile. The checkpoint holds the source ID, revision, destination, picker kind, and digest of the file manifest. Manifest version 2 records every selected path, size, and modified time, with no content hashes. Resume recomputes the digest from the new selection and compares it before sending, without reading any file. The checkpoint stores the digest, not a copy of every file tuple. Replacing saved progress checks the observed source and revision, then atomically replaces the file; clearing removes it. Starting another selection asks before replacing unfinished recovery; cancel preserves its source identity. Unsupported checkpoint formats remain intact.

Browser photo groups use the server-controlled `CreateOnly` policy. Reusing a source path with changed bytes creates or resolves to a separate node and preserves the existing node's content, revision, and current version. Identical content still deduplicates. Existing pairing rules can attach the new node to the same asset or create a separate asset.

Filesystem photo imports find edited files through the provenance index on
`original_path`, so a new source path does not scan unrelated provenance.
Matching still requires a live file, a compatible photo role, and unsuperseded
provenance. Matching edited files become new content versions on their existing nodes. A node shared with another active source path keeps its content;
an edit from one path becomes a separate file.

While a live photo stream is open, the writer connection carries temp triggers
on every real table in the main schema except the ones `photoUnwatchedTables`
lists. A trigger only records that something changed, in a small temp table, and
a commit that left a row there signals every stream once. The same record drops
kept photo search matches, except for the tables `photoSearchUnreadTables` lists:
they refresh open views but cannot change which photos match. Photo imports pay for
the triggers, and so do writes that touch no photo. The last subscriber removes
them. Run `BenchmarkPhotoImportMetadata` (its `subscriber=true` cases) and
`BenchmarkNonPhotoIngest` with `-benchtime=3x`, with and without CGo, for current
figures.

The first write after a subscriber arrives also installs the triggers. The
benchmarks subscribe and run one empty write before the timer starts, so the
figures below are steady-state: they leave out the one-time install. With no
subscriber the first write drops the triggers and imports run at the unsubscribed
speed.

Steady-state figures at `-benchtime=3x` on an AMD EPYC 7763, in milliseconds per
file. An import batch is 32 files, and the existing count is the photos already in
the catalog.

| Case | CGo, no subscriber | CGo, one subscriber | Pure Go, no subscriber | Pure Go, one subscriber |
| --- | --- | --- | --- | --- |
| Import new photos, 100 existing | 1.31 | 1.47 | 7.13 | 8.18 |
| Import edited photos, 100 existing | 1.18 | 1.44 | 5.29 | 6.01 |
| Import new photos, 10,000 existing | 1.59 | 1.79 | 7.29 | 8.80 |
| Import edited photos, 10,000 existing | 1.31 | 1.43 | 5.07 | 6.30 |
| Ingest 1,000 documents | 0.48 | 0.53 | 3.50 | 4.14 |

Live refresh rereads the complete loaded prefix because a change can insert,
remove, or reorder photos anywhere in it. Library uses 250-photo pages, so a
loaded prefix of N photos takes at most max(1, ceil(N / 250)) list requests per
pass. Map uses 1,000-photo pages and caps its prefix at 20,000 photos. Each tab
runs one pass at a time; changes during a pass queue one further pass. The rest
after a successful pass starts at one second and doubles up to ten seconds while
changes keep coming. After ten seconds without a change, the doubling restarts
at one second for later rests; a rest already scheduled still runs to its end.
Every rest lasts at least twice the previous pass's duration.
Each pass and its required rest spend at most one third of their
combined time refreshing, including the other workspace reads in the pass.

Events carry no photo, so every pass rereads what the tab shows: loaded lists,
the open photo, Compare's destination, a completed Cull's regrouped stacks and
unflagged remainder, the keyword and saved-query definitions, and the metadata
editor's targets and stack. A pass waits while the tab has a write in flight.
The API transport counts requests other than GET and HEAD from the call until
the caller has the answer, which for JSON writes is after the body is read, and
skips POSTs that only read, such as the photo list query, so scrolling never
defers a pass. A deferred pass runs again after the
usual spacing.

Reproduce the browser measurement with
`DOCBANK_PHOTO_IMPORT_MEASURE=1 make photo-tabs-browser-test`; it writes
`bin/photo-tabs-proof/photo-import-refresh.json` unless the capture directory is
overridden. The probe imports 10,000 synthetic camera files beside 1,000 seeded
photos in one Chromium tab. The incoming files have 2020 modified times, before
the seeded photos' 2022 capture times, so the loaded prefix stays at 1,000 rows.
The probe measures the list request chain, excluding the pass's other workspace
reads and image decoding.

The scheduler bounds concurrent work and the rest between passes. Total
transfer still grows with the loaded prefix and the number of passes. Keep
full-prefix refresh: this append-only fixture doesn't establish a safe shortcut
for changes that reorder the prefix.

Triggers cover every real main-schema table except those that no Photos read
touches: job queues and attempt logs, leases, and `storage_operations*`. The rule
is what Photos reads, not who writes: a document build that moves search or
duplicate state still signals. A table nobody has listed signals too, so a missed
table costs one extra refresh instead of a stale view. `rendition_jobs` signals
on every write, including a claim heartbeat, because its update time ranks
coverage results. A test checks that every unwatched table exists in the schema.

The settings singleton represents an absent or NULL preference as the built-in
RAW order, with its own revision fence. Setting it recomputes every inherited
display in one transaction, including excluded and empty assets, while asset
overrides remain unchanged. Human graph, display, exclusion, and preference
changes append bounded immutable `photo_change_receipts` rows. XMP sync replaces
the current `xmp_sync` row for each original. No-op mutations keep their revision
and append no receipt.

Hidden photos store nullable `photo_assets.hidden_at`. Revisioned hide/unhide writes use the existing asset receipts. Disable reads only hidden asset graphs and atomically clears their flags and authentication state. Reset preserves flags. Public Photos asset and preview reads require an active unlock for hidden assets; ordinary Documents reads retain access.

Vault-wide hidden credentials use fixed Argon2id parameters. Failure timestamps and five-minute lockout persist through restart and restore. JSONL versions 1 and 2 back up hidden flags, credentials, failed attempts, lockout expiry and decision receipts. Sessions store SHA-256 token digests, default to five minutes, follow `hidden_unlock_lifetime_seconds` when set, clear on restart, and stay outside backup. Schema 49 uses the existing deterministic JSONL rebuild for supported released schemas, including schema 41 from v0.16.0 and schema 48 from v0.17.0, and retains the source database. Schemas 30 through 33, 35 through 40, and 42 through 47 remain unsupported, unreleased sources. Recreate development vaults from those schemas with this binary; opening them fails the schema check. Released JSONL v1 backups through v0.16.0 restore through the logical metadata contract. Copy media through the supported backup and restore flow.

The `confirmed_fields` bit mask records supplied rating (1), flag (2), label (4), caption (8), creator (16), copyright (32) and rotation (64), including empty clears. On a first encounter, XMP sync confirms only non-default sidecar values, apart from clearing copied values as described below. Once a retained packet exists, removing a previously present property imports a confirmed clear. Undo, audit and backup retain the mask. A revision-1 file has no decisions, so restore refuses one with authored values or confirmation bits. A RAW or image that joins a photo takes the shown file's decisions for its unconfirmed fields. The copy advances revisions and is audited, but has no authored receipt or Undo. The XMP sync receipt keeps the copied fields and the resulting file revision as `inherited`. While the file is still at that revision and no outside XMP source has been compared, a source replaces a copied value instead of raising a conflict, including with a default such as rating 0, except for an orientation without `ts:Rotation`. A receipt drops the copy once it can no longer apply or would not fit.

Schema version 42 exports assets, files, settings, albums, album members, saved-query runs, receipts, and faces in stable
JSONL order. Restore requires a pristine target and validates node ownership,
local pointers, sidecar targets, selected display state, enum-like text,
revisions, complete non-null authored receipt snapshots, and the graph before commit.
Released photo files retain their graph and gain revision 1 with empty authored decisions.

`photo_sets` owns album UUID, name, star, revision, optional member cover, and timestamps. `photo_set_members` owns each asset's added date. Membership survives exclusion, trash, detach, and purge. Empty assets retain album choices and added dates; counts, browsing, and effective covers skip them until a file is attached again. Only explicit album operations change album revisions and receipts. Deleting an album clears membership and cover but retains its identity and deletion timestamp for receipt references. Album decisions use the existing logical transaction and audit refusal. Query selection reuses the photo browse compiler, coverage binding, and complete matching population inside that transaction. All changed IDs are recorded in chunks of 256 in `photo_change_receipts` with optional `set_id`; every chunk shares one revision transition. Restore validates structural references, member covers, and deleted-album emptiness. Older album receipts can omit `set_id`.

Schema 38 adds `saved_query_runs.photos`, which distinguishes document-node runs from Library photo-asset runs. Predecessor comparisons stay within the same mode. Older JSONL run rows default to Documents; photo runs serialize `photos: true`.

XMP sync uses schema 42 and metadata JSONL format 2. Background sync imports linked-sidecar decisions and writes changed catalog decisions without a separate enable step. Each original has one current `xmp_sync` receipt with its status, typed conflicts, and last outside values and settled catalog comparisons. Changed outcomes replace that receipt transactionally; identical retries retain its identity and creation time. Conflicts and refusals retain those comparisons and the exact conflicting values. Import Undo stays in the authored-edit receipt. Sync receipts use a partial index on their stable original file ID. XMP sync and import receipts retain the 1-MiB bound; other authored receipts allow 2 MiB for stack decisions.

- Histories: `Outside` retains supported outside values, their digest, version, composition orientation, and the catalog decisions settled against each property. Unreadable properties keep their last known values; a first unreadable value remains unknown. The last Docbank-written version ID identifies managed packets without storing a second packet. The last published catalog values and confirmation bits detect edits to ignored XML. A separate removal snapshot retains decisions and keywords without replacing successful ancestry.
- Lineage: each sync compares every outside source's changed head, in observation order, with that source's `Outside` packet, then the current version, when Docbank wrote or committed it, with the settled packet. A source with no packet of its own is a first encounter, even over Docbank's sidecar. A head or the current version interprets rotation against its own ancestor's retained catalog values and source orientation. An omitted rotation property clears only when its ancestor contained that property. Each head advances its own `Outside` entry. A conflict records its source in the receipt, and a choice applies only to that source's version. An outside reversion counts as a change even when its bytes were accepted earlier.
- Merge: each scalar and the whole `dc:subject` keyword set compares incoming outside values and catalog decisions with its retained comparisons. Divergent keyword sets require one choice for the entire set. A conflict stays open until values agree or a person chooses. Convergence and explicit choices advance the catalog comparison; unrelated edits leave it alone. Rejecting outside rating 4 in favor of catalog 5 retains outside 4 and comparison 5. Any conflict holds the entire packet.
- Freshness: a flattenable SQL view owns eligibility, extraction readiness, token construction, and pending comparison. The derived `photo_xmp_unsettled` queue narrows candidates by asset and carries no sync authority. Workers, `xmp:pending`, and Inspector compare one live input token with the latest receipt. The token includes file, node, and asset revisions, paired sidecar versions and trash state, extraction readiness and source orientation, audit coverage, and sidecar-name occupancy. Publication rechecks it and the receipt UUID inside the transaction, then saves the final token. `xmp:conflict` includes retained choices during refusals. Hidden photos remain eligible for background work.
- Publication: imported fields and tags, provenance, sidecar content, undo, and the sync receipt commit together. A receipt overflow rolls the entire transaction back before recording a guarded Invalid outcome. Missing bytes retain Pending and use the backfill retry policy. Malformed, unmergeable, or oversized packets retain the last successful histories. XML character validation names the field and character that must change.
- Pairing: filename and extension claims must agree with the attached original. Ambiguous or conflicting claims refuse sync. A changed supported decision creates `<original-name>.xmp` when no sidecar exists. Trash and detach capture decisions and keywords in the removal transaction. Recreation stays suppressed while that snapshot matches, including after a rename. Decision or keyword changes, including clears, permit recreation. Restoring the sidecar resumes its successful ancestry.
- Rescans: accepted source copies preserve the current completed Docbank output and bind provenance to the version with those bytes. Pruning retains the newest bound version for each live outside source path on the sidecar, independently of an original’s sync receipt. New observations replace each path’s retained version; purging the sidecar releases it. Changed bytes replace a current outside version, including a reversion to previously accepted bytes.
- Restore and purge: format 2 exports and validates the current receipt, outside values, catalog comparisons, and authored Undo reference. Purging an original removes its sync receipt; purging only a sidecar retains the surviving original’s receipt and suppression baseline. The former initialization cache has no authority and is absent from the current schema and canonical table list. Source extraction retains its own generations and heads.

Schema 38 also adds `photo_authored_fts`, which indexes captions, creator, and copyright from `photo_files` in separate columns so phrases stay within a field. It is derived, rebuilt on restore, and excluded from metadata backup.

### Photo checkouts

`photo_checkouts` stores frozen selections, local destinations and operation state, and portable `retention_released` and `retired_at` decisions. It also stores the creation-time skipped-photo count and up to 20 details, which status, list, and metadata backup retain. Schema 39 adds checkout tables and source provenance identities. Schema 40 adds commit and retirement state, destination identity and reservation, and local file observations. `photo_checkout_entries` preserves historical version IDs, hashes, assets, paired originals, and filenames without version/blob foreign keys. Sidecars require a selected eligible original at selection and publication.

Queued, running, and completed checkouts hold their versions and destinations. Failure or cancellation releases destination reservations and unpublished holds; published and uncertain copies keep their base versions. Retirement releases all holds and the reservation while preserving history and local copies. JSONL preserves definitions, historical entries, retention release, and per-entry `base_held` markers. Restore clears local observations and destinations, retaining published or uncertain bases until retirement. Repeated backup and restore preserves those holds. Pruned unpublished bases remain valid history; live references are required only while held. Older records default `base_held` to false. Released JSONL photo records may omit source identity; restore and upgrade backfill it.

Publication locks the asset and guards against subtree trash, with filesystem work outside the writer transaction. The operation cursor records installation intent before rename. Recovery preserves intended copies, including edited ones. Installed copies advance progress even if directory sync fails. Filesystems that reject no-replace renames, such as NFS, publish through a hard link, which also refuses to replace. Names that the destination filesystem treats as identical fail at no-replace publication. Copies already published stay.

Watches check separation when they start; filesystem stores check at daemon start and at registration. Checks reject reserved destinations and released folders containing copies, including aliases. A missing folder or a regular-file replacement at the folder or an ancestor releases protection. An overlap or unreadable folder makes only the affected watch or startup store wait and log a warning. Startup gives each store five seconds; a check still blocked, such as on a hung network mount, leaves that store waiting instead of delaying startup. Startup stores remain unavailable in the registry until a background separation wait confirms separation and clears their startup hold. Ordinary refreshes check ownership without walking checkout folders. Registration rejects overlapping roots. Watch jobs expose the waiting reason in their existing error field and clear it when the wait ends. Alias checks use the caller's context outside the mutation gate; mutation rechecks root identities and reservations. Checkout creation checks vault ancestry without walking its object tree. Run reuses Prepare's separation check for a pinned destination.

Checkout observations persist file identity, digest, size, modification time, and settlement start locally. Commit hashes all tracked files once, then revisits only pending entries after one two-second settlement interval. Full hashes detect edits that preserve size and modification time. Still-changing paths remain pending and fail the job after stable independent edits commit. Each tracked-file boundary admits pause or cancellation before hashing; incomplete scans preserve visited observations and leave unseen entries unchanged.

Scan, rebind, and commit operations share the `photo_checkout` pause lane and persist file and hashing-byte progress in their receipts. Scan and rebind return queued operation IDs. Scan, rebind, and commit receipts retain counts, bytes, files, at most 100 non-clean `{path, state}` items, and at most 100 untracked paths. Counts include omitted paths. Detailed observations stay in checkout entry rows; status pages them by file ID with `after` and `limit`, default 100 and maximum 250, using the existing primary key. Restart rehashes current working bytes; cancellation can stop hashing before a file finishes.

Verified blob publication precedes one transaction that checks the current file binding and frozen base, replaces content, advances the checkout base, writes an immutable `checkout_commit` receipt, and advances job progress. Resumed work checks its receipt before publishing bytes and again in the version transaction. Later edits stay in the working copy for another commit and make the resumed job fail. Changed bases report conflicts while independent entries continue settling and committing. The operation then fails with the conflicting paths. Scans compare the full current photo binding and version to preserve conflicts. Missing, renamed, and untracked paths acquire no new byte authority. Existing version-keyed backfills derive metadata and previews for the new head.

Retirement records a pending request while an operation is queued, running, or paused and releases holds and reservation in that operation's terminal transaction. Paused work requires resume or cancellation to finish retirement. Backup keeps advanced bases and commit receipts while omitting observations, root identity, paths, destination reservations, retirement requests, and operations. Restored checkouts stay unbound; owners reissue pending retirement after restore without rebinding. Rebind verifies every tracked path and requires at least one tracked regular file. Rebind accepts idle bound checkouts after explicit root verification and marks present files published and re-holds their surviving base versions. Rebinding to a different folder requires the previous folder to be empty or missing; clear or release it first. Existing held bases remain held even when their working files are missing. Commit holds each advanced base atomically; pruned unpublished references remain unheld history. Rebind classifies an edited file with a pruned base as a conflict so independent files remain editable. Both reserve the folder independently of source retention.

Interrupted inspection retries transient filesystem errors while preserving source holds. Recovery cancellation can finish without filesystem access, retaining published and cursor-identified uncertain bases until retirement. Job receipts with uncertain holds remain until retirement permits expiry.

### Photo technical projection

`photo_technical_metadata` stores one derived row for each source metadata
generation that has at least one photo fact. The row keeps typed camera, lens,
exposure, dimension, capture, orientation, GPS, and coarse place fields.
Generations without those facts, such as PDFs and email, have no row. Its
foreign key cascades with the generation, so it never becomes a second blob or
version authority.

`photo_metadata_fts` identifies each metadata entry by `generation_id`. Delete triggers find it through the indexed generation key. User searches match only `text`. Reads follow active metadata heads. Projection refresh and restore rebuild the index. See the [source metadata guide](https://docbank.ai/docs/architecture/source-metadata/) for the full contract.

An exact content-version read first follows `content_versions.blob_hash` to
the selected `source_metadata_heads` generation, validates that generation's
canonical checksum, and then reads the matching projection. Two versions that
share bytes therefore share one projection while retaining their own version
IDs. A node move, replacement, revert, display choice, exclusion, or photo
membership change does not rewrite the row.

Source publication builds the projection before its existing generation and
head transaction commits. Projection rows and the recipe marker stay out of
metadata JSONL and backups because the source generations they derive from are
already there.

One refresh pass owns bulk projection. It deletes every row, projects every
generation from its retained canonical JSON, and records the
applied recipe in the one-row `photo_technical_metadata_state` table. Restore
always runs it, so a restored vault rebuilds every row from its source
generations. `Open` runs it only when the recorded recipe
differs, so an unchanged store pays one single-row read. A recipe change costs
one decode of every retained source generation and one gazetteer load when any
has GPS; it reads no original blobs. A valid GPS pair can have no label when
the embedded Natural Earth map has no matching country or simplified boundary.

### Photo timeline

Schema 37 adds `photo_timeline`, a derived row per non-sidecar photo file with a placement: the displayed version EXIF capture key and day, else the `photo_sidecar_dates` row for the displayed bytes (added in schema 55: the date from a Google Takeout `.json`, saved in the importing machine's time zone; keyed by bytes, so it follows them through replacement and revert, and later imports of the same bytes don't replace it), else the earliest observed unsuperseded modified time bound to any version with the same bytes. `modified_time` is set only when the mtime placed the photo. Browsing, facets, and date filters read this one indexed key.
Schema 41 also stores a nullable `folder_key` for burst grouping.
`docbank_photo_folder_v1(source_kind, source_desc, original_path)` derives a
SHA-256 folder key, normalizing Windows drive and UNC separators while
preserving POSIX path bytes. Push and watch sources include their kind and
description in the key. Missing source paths return SQL NULL. The timeline
prefixes the capture-time zone lane and leaves the key NULL when a precise
EXIF clock or an eligible active source folder is unavailable. When several active claims qualify, it uses the earliest observed binding, with provenance identity breaking ties. Later imports from another folder preserve that original grouping. SQL triggers keep it current as bindings, versions, and technical metadata change. It stays out of metadata JSONL and backups; restore refills it through those triggers. Schema 41 writes that fire `photo_timeline_refresh` require Docbank's [`sqlite/mattn`](../../sqlite/mattn/driver.go) or [`sqlite/modernc`](../../sqlite/modernc/driver.go) adapter. Both register `docbank_photo_folder_v1`; raw `sqlite3` reads work, but those writes fail without that function. Direct database modification is outside the supported writers.

Burst grouping partitions photos by the timeline `folder_key` and the displayed technical metadata's `camera_make_folded`, `camera_model_folded`, and exact `body_serial_number` before chaining capture times. Make and model require equal folded values; two missing values match, while a missing value and a known value stay separate. Serial matching is case-sensitive. Two missing serials match; a known serial stays separate from a missing or different serial. Interleaved camera streams keep separate chains. Stacked page cursors bind the gap and a fingerprint of relevant boundary membership, including the folded camera fields and exact body serial. A changed fingerprint requires a fresh page, so camera metadata changes at that boundary cannot silently omit frames.

### Photo quality signals

Schema 30 adds `photo_quality_signals`, a derived row per content version and evaluator fingerprint. It records focus, blur, brightness, color, framing, and aesthetics from the verified grid preview, or an unavailable result. It stays out of metadata JSONL and backups; the quality worker rebuilds it from ready previews.

Schema 43 adds `face_reports_json` for per-face report cards and `face_inputs` for the face-input signature that publication rechecks.

### Photo suggestions

Schema 43 adds `photo_suggestions`, one row per content version and producer fingerprint. A row holds the pending caption, tags, visible text, and nullable provider `rotation` (0/90/180/270 clockwise from the oriented preview), the dismissed flag, the accepted-caption flag and accepted tags, and an `awaiting` flag for a restored row that regenerates. Pending text lives only in the database. Metadata JSONL carries the `photo_suggestion` record with the decisions and `awaiting`, never generated text or rotation angles. An unconfirmed nonzero rotation sets `awaiting` on export; a dismissed caption can carry this marker while staying dismissed after regeneration. Confirmed rotations need no regeneration.

`photo_suggestion_fts` indexes pending text by the row's `id`, with tags joined by a private-use token so a phrase cannot span two tags. `tag_fts` indexes tag names by the tag's rowid, so a photo matches text search through any tag assigned to it. Triggers keep both current, including during restore, and both stay out of metadata backup.

`photo_description_explicit_waiters` marks the waiters an explicit start created. Admission reads it to let explicit work request a new producer fingerprint while automatic work leaves settled descriptions alone. Publication refreshes only rotation for settled rows and preserves text decisions. A rotation refresh keeps the text producer fingerprint, so repeated explicit requests under a different fingerprint can ask again. The waiter marker records in-flight intent only. Description jobs and waiters stay out of backups and rebuild after restore.

`visual_preview_generations_ready` is a partial index on ready previews by recipe and content version. Photo description backfill walks it in version order, so an idle pass over settled photos stays an index scan.

### Document validity declarations

Schema 49 adds `node_supersessions` and `node_effective_windows` for owner-declared replacements and inclusive effective dates. Metadata JSONL format 2 carries both tables. See [Declared document validity](../architecture/storage.md#declared-document-validity) for revision guards, graph limits, and [audit restrictions](../architecture/storage.md#audit-restrictions).

### Logical metadata boundary

SQLite is Docbank's runtime query and transaction engine, but its historical
page layout is not the intended long-lived backup contract. The logical
boundary is deterministic JSONL headed by `docbank-metadata` and an integer
format version. Records are emitted in dependency-stable order and deterministic
key order: blobs, nodes, ingests, node versions, provenance, watched-source
cursors, tags, node tags, extracted text, and any audit authority. Audit
projection rows precede their canonical records; import defers all foreign-key
enforcement transaction-wide and validates the complete graph before commit.
Nodes carry parent IDs, so
directory structure, trash
restore coordinates, and stable external node references survive a roundtrip.
The header carries SQLite's node `AUTOINCREMENT` high-water mark separately
from the live rows; import restores it only after proving it is at least the
maximum surviving node ID.

Stable content, vault, tag, ingest, and provenance identities are native
metadata-v1 fields. A zero-scope stream contains no audit rows. The codec also
persists and validates the closed first-enrollment record set: topology and
attached-metadata genesis, allocation genesis and first entry, one shared
baseline and its memberships, one enrollment event and canonical mutation, and
the first scope-chain entry. This is persistence infrastructure, not an
enablement surface; ordinary vaults still export the compact zero-scope form.
Once this authority exists, the Go store's logical-mutation boundary rejects
mutation classes that do not have an audit-recording implementation. SQL retains
only relational constraints; append-only semantics, canonical mutation
construction, chain advancement, and independent replay remain backend-neutral
Go logic. Implemented guarded transitions cover content replacement and revert,
inherited node creation, move, trash, restore, creation of an unassigned tag,
assignment or removal of an existing tag, and post-ingest provenance append.
Each append records its generic ingest and immutable provenance attachment in
one transaction. Physical pack maintenance and read-only backup/export remain
available.

The stream excludes `nodes_fts`, `blob_packs`, and `blob_pack_index`. FTS is a
derived index rebuilt by the node insert triggers. Pack tables describe one
physical representation and must never regain authority merely because an old
metadata snapshot mentioned offsets; Kit restore verifies and publishes the
chosen loose or packed representation before installing fresh catalog mappings.

Import runs only against a pristine current-schema database, in one transaction
with deferred foreign-key checks. Unknown format versions, unknown record types
or fields, uniqueness failures, orphaned extraction rows, and dangling
references abort the transaction. Timestamps must use Docbank's canonical UTC
representation because retention queries compare their fixed-width strings
lexicographically. The exception is provenance `original_mtime`: it records an
external filesystem value using canonical UTC `RFC3339Nano`, matching ordinary
ingestion, and is never used as a retention cutoff.

Every backup record except the media records is described once by its Go
struct: `json` tags give wire names and order, `db` tags give columns, and
pointer fields are nullable. The shared codec in
`internal/corestore/metadata_codec.go` builds each record's export query, INSERT
and field checks from those tags, and its registry also supplies the tables a
restore target must have empty. Records that need paging, joins, extra queries
or import side effects register their own export or insert.

Trash roots remain detached beneath the tree root in portable metadata. Their
saved `trash_parent` may be absent when the original directory was hard-deleted;
`trash_name` remains authoritative and restore then falls back to the tree root.
When a saved parent is present, import proves it is neither the trash root nor
one of its descendants, so restore cannot create a cycle from hostile or
corrupted coordinates. Every trashed node must belong to exactly one such root,
and every member of that subtree must be trashed under the root's exact
operation timestamp. This mirrors restore's timestamp-scoped update and rejects
both permanently hidden orphans and live nodes nested beneath trash.
Trash operations choose a timestamp later than every currently trashed node
inside the single-writer transaction, advancing by one nanosecond when the
clock repeats or moves backward. Recording restore compares these timestamps
to keep text the owner deleted earlier in the trash; automatic text deletion
uses the same ordering rule, including text imported after a recording was
trashed. Audited operations record that chosen timestamp in both the audit
history and the node rows.
Explicit node IDs advance SQLite's `AUTOINCREMENT` sequence, preserving the
invariant that a deleted historical ID is never silently reused.

The Kit v0.9.0 backup adapter now uses this boundary for every new snapshot:
export → verified metadata artifact → construct a fresh current-schema
database → import → checkpoint → publish verified content and fresh pack
authority → prove fidelity → atomic replacement. Restore rejects SQLite page-map
snapshots without logical metadata because copying the database would preserve
the old processing identity and grants.
Physical pack authority must always travel through Kit's separately verified
publication path.

Do not move docbank SQL or reachability policy into Kit. Do not reimplement Kit
reader or lifecycle mechanics in docbank. A physical-storage bug shared by
msgvault belongs in Kit; a decision about whether a docbank reference keeps a
blob alive belongs here.

Kit owning a mechanic does not imply that docbank exposes it. In particular,
`packstore.Maintainer.Unpack` remains available for conformance tests,
migrations, and a purpose-built emergency recovery path, but is not part of the
ordinary daemon API or CLI. A public unpack operation would reverse the
small-file benefit, require transient duplicate disk capacity, and leak
physical-format selection into the product. Do not add one without a concrete
recovery workflow that cannot be served by verified backup/restore.

### Person authority

The `persons` row owns a canonical display name, origin, lifecycle state, and
revision. `person_aliases` resolves merged IDs to the surviving row. Identity,
external UID, custodian assignment, document assertion, and match-candidate
records refer to that canonical ID and are exported as JSONL. The store checks
the expected revision inside each committing transaction.

An edit marks stale only the documents whose people it can change. Creating or
renaming a person marks none. A document assertion or photo mark marks its own
version. A face decision marks the photos it covers and any document that found
the review queue full. Identity, external UID, custodian, retirement,
merge, and split edits can reach any document, so they advance the
document-people binding epoch and the backfill visits the whole vault. So does
deleting a version that carries an assertion.

The person merge and split receipts bind their operation UUID and request
members. Replaying the same request returns the stored receipt. A different
request with the same operation UUID is a merge conflict. Retired people stay
in history but cannot receive new assignments or assertions. The derived
`document_people` generations, heads, and state tables stay out of JSONL and
rebuild after restore. An audited vault refuses ordinary person mutations
until audit-aware mutation records exist.

### People search

Person name search ignores case and accents. At read time, it applies `docbank_match_text_v1` to each display name, then `docbank_person_name_starts_with_word_v1` checks whether a word in the name starts with the typed text. Punctuation must match exactly. Text that starts with a Chinese, Japanese, or Korean letter matches anywhere in the name. It stores no derived search rows. Browser search conceals automatically provisioned exact-identifier people during pending or failed processing until visible assertions or non-sensitive published document links support them.

### Photo face authority

`photo_faces` stores a content-version ID, normalized box, revision, optional assertion ID, nullable detector measurements, and detector request fingerprint. Boxes are fractions of the EXIF-oriented preview before authored rotation; changing a photo's rotation leaves stored geometry unchanged. Naming writes the shared `person_document_assertions` row with role `depicted`; a whole-photo mark uses that row without inventing a face. Adding a face or whole-photo mark to an existing active assertion preserves its `recorded_at`. Multiple faces of one person on one version share that row. Face reads return asserted people and suppressed records referenced by faces in the same Hidden-gated transaction. A new version of a file starts with no marks. The same read lists people asserted on another version of any image or RAW file in that photo, including a paired file's current version, with no `depicted` row of any action on the requested version or a later version of the file that held the assertion. Removing a mark on one file of a RAW+JPEG pair does not suppress the other file's mark, so that person can be listed again once the version holding the removal is replaced. A superseded version lists nobody, since it cannot take a mark. They are offered, never copied, because the new bytes may show a different picture.

Each photo version is limited to 1,000 faces and 1,000 depicted assertions, including suppressed rows. A write past either limit fails with `ErrPhotoFaceLimit`. A mark, a face decision, or an undo marks only its own version's derived people stale.

Manual boxed creates use the caller's face UUID for replay. A replay with the same ID, version and box returns the saved face and, for a named face, its saved assertion, even after that person retires; a supplied person must be the saved person or a person merged into it. Replay follows `person_merges` receipts because retirement turns aliases into deletion tombstones. Existing-face edits use revision-fenced decisions. Face candidates carry `depicted` occurrences with `face` evidence; grouped candidates keep their original evidence and digest when superseded, with a separate normalized remainder.

A merge retargets faces from the absorbed person's duplicate assertions to the survivor's matching assertion before deleting the duplicates. Deleting a content version cascades its faces and assertions. Faces round-trip through JSONL; validation checks the face's version, its assertion's version and `depicted` role, and the 1,000-record bounds. The Loupe draws labeled boxes for manual and detected faces. Detection uses its own consented vision profile and the rendition queue, sending the stripped grid preview. Consented face embeddings produce reviewable person candidates.

Older development schema-43 layouts require recreation. Schema 43 adds nullable roll, facing, eyes-open, and smile measurements and detector provenance to faces. `photo_face_scans` records completed versions by detector request fingerprint, including empty scans; version deletion cascades its markers. Faces and measurements round-trip through JSONL, while markers stay out of backup. A restore permits another scan after fresh consent, with one provider call per photo. Audited vaults refuse detection before provider egress. Publication checks that authority again and classifies capacity and audit refusal as terminal job outcomes.

Older development layouts below schema 46 require recreation; schema 46 stores each event's operation sequence on its row for indexed history pages.

A changed detector reconciles by descending box intersection over union, with a 0.14 floor and stable tie-breaking. Matched untouched automatic faces keep their IDs and refresh measurements; unmatched untouched faces are removed. Manual faces, assignments, candidate references, key faces, and indexed decision history retain their saved rows and undo receipts.

Schema 36 adds the person's key-face reference and the derived `person_candidate_faces` membership index. Candidate insert/update triggers maintain membership and rebuild it during JSONL restore; membership stays out of exports. Key-face references round-trip in person records. Released readers retain their original person and assertion layouts. Import treats legacy asserted `depicted` assertions without `photo_mark` as whole-photo marks.

Face decisions store changed faces, assertions, candidates and key-face rows plus shared assertion dependencies in photo receipts. Receipts retain their photo asset as provenance. Automatic-withdrawal checks use a content-version receipt index and the typed receipt decoder, so regrouping photo files preserves undo. Undo compares each recorded after-state and advances restored revisions. Retracting the last face assignment preserves its assertion ID, note and history as `withdrawn`; explicit `suppress` remains an operator decision. Active person predicates ignore withdrawals. Merge advances affected face revisions, reviews assignment/rejection conflicts through Hidden authorization, and treats withdrawals as neutral. Split moves selected assertions with their faces; person detail pages eligible selectors, including retained photo versions.

The People view lists canonical people visible to the browser. Its photo summary counts distinct current, live Library assets and, while Hidden is unlocked, Hidden assets separately. It selects a readable key face across those scopes; otherwise it prefers assigned Library faces over Hidden faces, then a ready preview, then the largest face box. Browser rename and merge enforce that same person visibility inside their write transactions. With a source face vector, name pickers rank name groups by similarity to visible named faces. Otherwise they use the newest `recorded_at` among active, visible depicted assertions, then folded name and ID. Namesakes share their group's rank. Naming a person on a new photo records a new assertion and moves the group up. Merging preserves retained and moved assertion times.

## Released schema policy

Store startup runs the embedded idempotent schema in one immediate transaction
and ensures the root exists. This safely creates missing compatible tables and
indexes, but it is not a general migration system.

The embedded `schema.sql` is the authority for guarded current-layout columns.
Startup derives the guarded table layouts by applying it to an isolated
temporary database. Released layouts remain pinned by their versioned adapters.

Metadata-v1 identity changes are vertical changes to the live store, ingest,
reachability, and backup/restore paths. A parallel schema or codec that
production code does not consume has no authority; shared metadata helpers
belong here only when live paths use them.

v0.9.0 established the first storage compatibility boundary. An incompatible
released SQLite layout is never incrementally rewritten: Docbank reads its
deterministic metadata-v1 authority, imports and validates that authority in a
fresh current-schema database, restores the physical pack catalog separately,
checkpoints and syncs the replacement, then publishes it atomically. The
released source database remains as a recovery copy.

Package imports select the receipt by its unique package and record key.
Mailbox transfers select the receipt whose target content version has the
highest node revision.

Released schemas and schemas recorded on main from version 51 onward receive
readers and exact fixtures because nightly builds can write vaults with them.
Unmerged development layouts are disposable. There is no speculative
`ALTER TABLE` ledger or downgrade matrix.

## Extension constraints

- An external-reference schema must define its liveness policy: either pin blob
  authority or make dangling-reference detection the referrer's responsibility.
- Every version writer preserves the implemented bytes-before-reference
  ordering and adds reachability atomically with pointer replacement.
  Reversion is the metadata-only exception: it reuses already-authoritative
  source bytes and atomically adds a new reachability row and pointer.
- Standalone pack and repack commands remain daemon/API operations; no CLI path
  may open the physical store directly. An application that exclusively owns
  an embedded vault may enter the same coordinated pack maintenance through
  `docbank.Vault.Pack`.


## Historical audit design context

The following notes preserve the earlier audit design and its constraints.
Their pre-release timing and implementation-status statements are historical.
They do not override the current [Audited History](../architecture/audited-history.md)
contract, which distinguishes implemented behavior from planned extensions.
Keep durable rationale and constraints when revising these notes.

!!! info "Historical design — full-audit authority"
    Full-audit policy adds a fourth logical authority: sticky membership and
    append-only history decide which node/version facts can never be removed by
    ordinary maintenance. That policy remains Docbank metadata rather than a
    Kit storage concern. Its definitive contract is
    [Audited History](../architecture/audited-history.md). A logical mutation,
    its ordered history events, membership changes, and every affected scope
    chain/count/head update commit in one SQLite transaction. Canonical order
    comes from a vault-wide operation sequence plus deterministic per-operation
    event ordinals, never incidental traversal order. JSONL preserves the
    allocator high-water marks and a vault-wide allocation lineage that every
    authoritative operation appends with a random operation ID. Import verifies
    and restores that authority transactionally before any new operation can
    run; independently mutated copies therefore have distinguishable ancestry
    even when they consume the same numeric IDs. An audited operation's
    canonical mutation hash includes that operation ID, and its allocation entry
    and every affected scope chain commit the same mutation hash; import rejects
    any missing, duplicate, or mismatched cross-chain binding. Snapshot manifests
    and status/verification proofs expose scope and allocation-lineage
    count/heads together as one rollback-evidence bundle.
    Content-version IDs use random UUIDv4 values under a unique constraint,
    rather than another sequential allocator, so pruning and JSONL round trips
    cannot reuse or retarget an old agent-visible version reference.
    Vault, tag, and ingest UUIDs exist from creation in the pre-release
    metadata-v1 shape. Provenance identities are derived from their canonical
    fields, and identical facts are idempotent. Zero-scope v1 contains no audit
    genesis or lineage; enabling the first scope later adds those authorities
    directly to the current v1 projection in one guarded transaction. There is
    no legacy conversion or live-store feature fence before the first public
    release.
    Audit baselines and final-state reconciliation include authoritative tag
    assignments and their definitions plus provenance and its referenced ingest
    records. Import validates and replays that referential closure; derived FTS,
    extraction-cache, and job rows remain outside audit hashes. Ingest and
    provenance rows are immutable; audited references are database-guarded
    retention roots. Deletion is permitted only when replayed pre-state proves
    the record wholly unprotected and the attached-metadata delta contains its
    tombstone, including in a transaction with an unrelated audited effect.
    Corrections append an immutable superseding fact, replay retains the old fact
    and derives the active leaves, and inserting an identical canonical
    provenance fact is an idempotent no-op.
    Canonical mutation ordering uses the full node/kind/scope/target/attachment
    tuple with format-versioned stable string kind codes, assigns ordinals only
    after sorting, and separately sorts every `(scope, target, baseline digest)`
    binding before hashing. All audit digests use SHA-256 over the normative
    canonical typed, length-framed, domain-separated audit encoding; golden vectors bind
    every record kind and optional-value edge case. Net topology effects always
    use `node_path`, with labels derived from committed pre/post state rather
    than ambiguous action precedence.
    Tag identities are non-reusable UUIDv4 values independent of mutable names.
    Node insertion, deletion (including cascades), and topology changes require
    a transaction-scoped audit context even when the directly touched node is
    unaudited. The mutation path
    precomputes inherited memberships and path-affecting descendant events, then
    refuses commit unless the resulting baselines, events, lineage, and scope
    heads exactly match that closure; database guards reject writes without the
    context.
    Inherited memberships are partitioned into shared baseline batches keyed by
    scope, normalized top-level target, and operation—not one baseline per
    member. Each new membership references exactly one batch, whose sorted
    member state includes the enrollment revision and current-version ID and
    whose adopted-record set is replayed atomically. Later canonical mutations
    carry operation-level member-state changes so import can reconcile revisions
    and heads with current nodes. Each batch also
    preserves deduplicated ancestor-spine topology witnesses. A vault-wide,
    hash-bound topology genesis snapshot plus every later lineage delta lets
    commit and import independently derive the exact adopted trash closure and
    compare its members, versions, and attachments with the batch. Root-scope
    legacy trash with lost ancestry uses an explicit unknown-origin sentinel
    rather than a guessed parent. Later topology mutations commit one sorted
    atomic pre/post delta and a net path-effect set with count and digest.
    Verification derives that set
    from the previous replayed topology before applying the delta, so nested
    batch moves, a writer's claim, or matching final paths cannot conceal an
    omitted descendant event. Every post-audit topology delta is also bound into
    allocation lineage even when it has no scoped effect. Active witness
    generations retire when no audited path depends on them and are recreated
    from current state on later reuse; historical generations remain immutable.
    Every witness state digest is SHA-256 over the registered canonical witnessed
    topology record. Sorted witness-change counts/digests are committed into
    both canonical mutations and allocation lineage.
    Shared tag or ingest records are copied identically into every baseline batch
    that references them. Their values and references come from the complete
    post-operation projection; pre-operation memberships decide only which
    nodes were already protected and how new baseline batches are partitioned.
    Audited trash-origin coordinates are immutable metadata rather than a
    nullable live foreign-key relationship; an unaudited origin can disappear
    without mutating the audited node's chain state. The nullable `trash_parent`
    locator is explicitly non-authoritative and excluded from hashes,
    final-state reconciliation, and mutation validation; the immutable origin
    record is authoritative. Enabling the first scope revalidates the preview and commits
    the preallocated operation/lineage identities, genesis, enrollment, and
    chain authority in one SQLite transaction. A crash either commits that
    complete state or rolls it back. Later disjoint scopes reuse that genesis,
    add one enrollment operation to the shared allocation lineage, and begin
    independent scope chains without rewriting existing authority. The shared
    Go mutation boundary prevents
    supported store operations from bypassing audit recording; independent
    replay catches divergent state at verification and portability boundaries.
    The enable preview
    separately discloses that scope-specific content protection activates
    vault-wide retention of topology tombstones and authoritative tag,
    ingest, and provenance metadata for replay. The planned audited restore
    workflow inspects an existing
    target under its hierarchy lock and accepts overwrite only when the
    snapshot's stable vault ID, scope-chain prefixes, and allocation-lineage
    prefix preserve every promise and consumed identity. High-water comparison
    alone is not proof: divergent copies are rejected even when their counters
    happen to match.

!!! info "Historical design — full-audit maintenance"
    Full-audit membership is sticky and protected historical versions remain
    reachability roots. A trash root containing any audited member is excluded
    explicitly from trash-empty eligibility and reported separately, while
    eligible unrelated roots can still be removed. GC cannot revoke protected
    blob authority. Repack may replace physical mappings only through Kit's
    verified publication ordering; audit does not pin a particular loose file
    or pack container.

!!! info "Historical design — audited mutations"
    Public audit enablement, the remaining guarded mutation classes,
    maintenance protection, and verification/status APIs will extend this same
    metadata-v1 authority before the first public release. Earlier development
    shapes are disposable and receive no compatibility decoder.

## Client-owned folder push

Push source authority uses operational `push` ingest records, with the push
name in `source_desc`, the canonical relative path in provenance
`original_path`. The `push_sources` table stores the last accepted digest,
size, node, provenance identity, and observation time under the durable
`(push_name, source_ref)` key. It does not reference a blob or content version,
so pruning a version can release its bytes without losing the source cursor.
Each new push provenance fact is initially bound to the node version that was
current at acceptance; pruning may later remove that binding.

The cursor is included in metadata JSONL as a `push_source` record from
storage schema 35, the first layout with push. The client reads a push name's
cursors in pages keyed by the cursor's composite primary key.
When no push observation exists, the listing falls back to `watch_sources` for the
same name and relative path. Its last accepted hash and size become the starting
cursor, independently of the current node head. This supports a stopped watch
handing its identities to a push client with zero uploads for unchanged files.
The first changed push observation records an independent cursor and takes
precedence over the old watch cursor.

Each push source owns its node: `push_sources.node_id` is unique, and a new
source always creates a node even when another document has the same bytes.
Push does not add or rewrite `watch_sources` rows; a source taken over from a
watch keeps that watch's node. New push identities and subsequent observations
use operational push provenance.

The client names each scan with a UUIDv4 `run_id`, and every file one scan
accepts joins that operational ingest run, so a run is one import collection.
The run row is created with its first document and keeps that start time.

A source's observation time is its run's start time, and restore requires those
times to increase strictly per source. A scan observes each source at most
once. When the shared run does not start after the source's previous
observation, because the wall clock moved backward or a client reused a run ID,
acceptance gives that observation its own run starting one nanosecond after the
previous one. Restore validates that each cursor identifies the latest push
fact, agrees with its version binding when one remains, maps to the same node
for the source's lifetime, and shares that node with no other cursor. A node's
current head can differ from its cursor after an independent edit.

The source lookup and verified acceptance own their respective read and write
snapshots. Acceptance rechecks the cursor inside the write transaction, so
concurrent retries cannot create separate nodes. New nodes use exact-name ingest;
changed-source observations reuse the audited operational observation path.
Content replacement and its observation commit together.

The client-side scanner reuses watched-inbox confined traversal, filesystem
boundaries, literal and glob exclusions, and stability fingerprints. Its processor has
only an opened read-only source descriptor and an HTTP connection, not a vault.
One-shot push uses an eight-file processing window. Each worker owns its source
until verification and upload finish; cancellation joins all workers before the
scanner closes its pinned root. A window ends before a normalized path conflicts
with a pending file or one of its ancestor paths, preserving traversal order for
competing destinations. Cursor updates, scan identity, reports, and callbacks
are serialized; hashing and HTTP requests overlap. Uploads in the same client
sharing the first hash byte wait for one another's metadata receipts, so a
duplicate cannot race the upload that restores missing physical authority.
This uses at most 256 client-local slots. Watch scans run serially, but each
scan prepares settled files concurrently and records them in order.
The dedicated digest-checked push route shares ordinary upload envelope checking
and keeps server-side filesystem ingest out of this workflow.
