---
type: Explanation
title: Backup and recovery
description: How Docbank snapshots and restores a vault using JSONL metadata and a Kit repository.
generated: { by: antigravity/gemini-4-neon-high, at: "2026-12-10T01:06:22Z" }
---

# Backup and recovery

A Docbank snapshot captures the logical vault along with a verified copy of
every retained content blob. Restore rebuilds the metadata in a fresh database
and publishes the vault only after its checks pass, without requiring the
source vault's physical storage layout.

This page covers the snapshot and restore architecture. For CLI commands, see
the [Backup user guide](../usage/backup.md). For Go integration, see the
[embedded backup guide](../embedding.md#back-up-and-restore-an-embedded-vault).

## Which entry point owns the operation?

Standalone `docbank backup init`, `backup claim`, `backup create`,
`backup list`, `backup verify`, `backup restore`, `backup forget`, and
`backup prune` use the authenticated daemon API; see the
[Backup user guide](../usage/backup.md). Applications that own an embedded
vault call `BackupRepository`, `Vault.CreateBackup`, and `Vault.RestoreBackup`
directly; see
[Embed in Go](../embedding.md#back-up-and-restore-an-embedded-vault).
`BackupRepository.Restore` works without a source vault and uses the build's
default SQLite driver, while `Vault.RestoreBackup` supplies its configured
driver and adds the source vault root to the protected set. Repository callers
must declare any offline storage that restore must preserve.

Both methods share the same restore path, which excludes the repository and
protected roots, locks the target hierarchy, restores host files, and verifies
the result before publication.

You can still take a coherent filesystem copy of local state by stopping the
daemon and copying the vault. That copy is not a topology-independent backup
because it depends on where the vault stores each blob; see
[Vault lifecycle](../usage/lifecycle.md#take-a-coherent-backup).

The database and built-in `blobs/` directory form a complete manual archive
only while every retained blob has primary authority, since a vault may keep
the sole verified copy of a blob in a secondary store. The built-in snapshot
workflow is therefore the topology-independent recovery authority. It reads one
verified candidate for every logical blob or fails without publishing a partial
snapshot. Keep the configuration if you customized it. Logs, locks, and runtime
records are not archive state, and a restored copy is not trusted until
`docbank vault verify` succeeds.

## How does capture keep one consistent view?

**Kit** is the shared library that manages the snapshot repository and physical
content transfer, while Docbank supplies the logical records and decides which
bytes the snapshot must retain.

The internal `backupapp` adapter provides three things to Kit: the complete set
of blobs authorized for backup, statistics for checking the restored logical
state, and readers for loose or packed content.

Capture establishes one consistent view in three steps:

1. The vault owner briefly blocks mutations and pins a deferred SQLite read
   transaction.
2. The owner releases that block, and writers resume into SQLite's write-ahead
   log (WAL).
3. Capture reads metadata, content membership, and statistics through the
   pinned transaction so all three continue to describe the same point in time.

That same pinned transaction emits a separate deterministic
`docbank-placement-v1` artifact naming source store UUIDs, display names,
backend kinds, roles, per-hash store UUIDs, and aggregate counts and bytes. It
excludes deployment bindings, paths, endpoints, bucket coordinates,
credentials, ownership epochs, encodings, and pack coordinates. Placement
authority changes take the preservation side exclusively for their short
catalog commit, so the logical membership and placement artifact cannot
describe different authority handoffs.

## Who schedules captures and retention?

The shared capture path checks the repository's `docbank-owner` marker, a JSON
object naming the owning vault ID and the processing incarnation of the
installation that owns it. Each new store and each restore starts a new
incarnation, while in-place upgrades keep it, so a restored copy shares the
vault ID but not the installation. Initialization marks daemon repositories,
and the first capture binds an empty unmarked repository. Unmarked history, or
a marker naming another installation of the same vault, requires an explicit
claim. A marker naming another vault cannot be claimed.

A claim preview returns a fingerprint of the repository ID, the marker, and
every snapshot ID. Confirmation recomputes that fingerprint under Kit's
exclusive repository lock and refuses a mismatch, so you assign only the exact
history you reviewed. Binding publishes the marker without replacing an
existing file. A confirmed claim from another installation of the vault
replaces it atomically, moving capture access and fencing the previous
installation. Each capture checks ownership again when Kit starts its metadata
freeze. Because Kit holds the exclusive repository lock by then, a claim cannot
slip between that check and publication. Scheduled retention checks ownership
in Kit's forget precondition under the same exclusive lock before removing any
point, so an installation that lost the repository cannot apply its retention
policy to the claimed history. The marker changes no Kit format, so Docbank
releases without ownership still open owned repositories and can add unmanaged
snapshots to them.

The supervisor owns one serial `backup:scheduled` job and keeps the background
daemon alive while scheduling is enabled, reusing the HTTP capture helper and
operation gate. Each cycle checks ownership before reading history, so only
claimed history drives due and stale checks. Waits poll wall time once a minute
and retain a monotonic bound, and a failed due capture stays due across
retries. Retention uses Kit's forget, preserves the new point, and leaves
manual history untouched. It prunes on a daemon run's first capture and after a
forget rather than after every capture. Errors appear in Jobs and logs, and
identical failures are logged once until recovery. See the
[backup guide](../usage/backup.md#schedule-backups) for configuration and
timing.

## What metadata does a snapshot retain?

Docbank exports logical metadata as deterministic JSONL: one JSON record per
line, with stable record and field ordering. Snapshot manifests identify this
artifact as `docbank-metadata-jsonl-v2`, and restore also accepts released v1
snapshots. Format 2 includes XMP sync receipts. The stream holds the complete
virtual directory tree and file records, including stable IDs, content hashes,
timestamps, trash coordinates, prior versions, ingest provenance,
watched-source cursors, tags, and extracted text. Photo suggestion records keep
dismissals and per-field resolution without suggestion text, and restore
regenerates unresolved fields under fresh consent. Builds without photo
description support reject the `photo_suggestion` record. Photo files retain
`flag_owner`, which holds `return` when a Return decision owns the flag and is
empty otherwise, so explicit flag choices and Undo keep their meaning after
restore. Snapshots also preserve people, their identifiers and merge/split
history, custodian assignments, document assertions, and match candidates.
Restore rebuilds document-person links from those records after rebuilding
document events. In audited vaults, this rebuild does not create people or
candidates. Actors without a retained match remain unresolved.

Private [search miss records](../configuration.md#private-search-miss-log) live
as files in `miss-log/` and stay out of backups. An overwrite restore leaves the
target's own miss records in place. Filesystem snapshots and copies of the vault
directory can retain them.

The stream omits rebuildable full-text and vector indexes,
`photo_quality_signals`, `photo_timeline`, `photo_technical_metadata`, pending
photo suggestion text and rotation angles, and physical pack mappings. Photo
suggestion records retain decisions and an `awaiting` marker for unconfirmed
rotation work. Restore regenerates that angle under fresh consent, preserving
caption and tag decisions, including dismissal, while confirmed rotations stay
settled. Restore rebuilds full-text search and vector indexes from retained
records. When a vector source cannot be rebuilt locally, restore records that
missing coverage instead of calling an external provider. Restore grants
physical authority only after content has been verified and published.

Import targets must be fresh current-schema databases. A malformed or
referentially incomplete stream leaves the target unchanged.

Capture makes two deterministic passes over the same pinned transaction: the
first establishes the artifact size, and the second streams the bytes into Kit
without materializing a second database or a JSONL temporary file.

The header also preserves the node-ID allocation high-water mark, including IDs
whose rows were later deleted, so restore never reuses a value that an external
reference may remember.

## How does coverage survive restore?

Manifest `Stats.coverage` records a versioned, bounded inventory of photo
assets and files, distinct verified logical bytes, albums and members, hidden
and trash decisions, checkout definitions and entries, and retained receipts.
The trash count includes an asset when any managed file is trashed. Its
exclusions name sessions, storage-operation records, checkout bindings, and
rebuildable projections, including `photo_technical_metadata`. Total verified
bytes remain in top-level `Stats.blob_bytes`. Capture computes coverage in the
same frozen transaction as metadata and blob membership. Because it reads
retained photo and checkout records and sums catalog sizes, its cost grows with
catalog and history rows without reading photo payload bytes.

Restore resolves one exact manifest before starting. Kit's existing stats proof
recomputes coverage from the staged database and compares it before
publication, preserving the manifest's recorded exclusions when recounting so
later exclusion-list changes preserve version-1 restore compatibility. Coverage
version 1 is supported; restore rejects other recorded versions with upgrade
guidance before creating the target database. Quick and full verification check
manifest consistency and report unsupported coverage versions, and full
verification also checks physical content. Verification does not recount photo
coverage. For unsupported coverage versions, snapshot listing preserves base
statistics and IDs, omits the uninterpreted payload, and adds a per-snapshot
warning. Historical manifests without coverage retain their original stats
representation. Metadata import validates photo relationships and receipts,
while checkout import restores definitions and entries with inactive, unbound
defaults. Hidden passcode and lockout records survive, while process-memory
unlock sessions clear.

Forget and prune reuse Kit's exclusive repository lock without opening the
source vault. Operator routes and CLI output retain partial reports on error,
including exact selected, planned, and completed item identities. Unknown
selected snapshot IDs return 404, and filesystem I/O failures remain server
errors. The [user guide](../usage/backup.md#recover-on-a-fresh-installation)
describes recovery with a fresh daemon home and a disjoint target.

Explicit forget and prune address the operator-selected repository
independently of its source owner, while ownership gates captures and automatic
retention.

## When does copied content become trusted?

Capture reads raw loose, zstd loose, and packed blobs through Kit's
bounded-memory stream without copying the physical source encoding into backup
metadata. Kit decodes and verifies the logical bytes before repository
publication. The archive may grant authority to copied bytes only after
terminal EOF verifies their stored framing, decoded length, and SHA-256
identity. Opening a stream or closing it early is not a successful copy.

## How does restore publish a complete vault?

Restore runs these steps in Kit's private staging area:

1. Build a fresh current-schema database from verified JSONL.
2. Checkpoint the database.
3. Publish verified content.
4. Grant fresh catalog authority to the chosen loose or packed representation.
5. Check that the restored logical state matches the recorded statistics.
6. Publish the staged vault.

Source pack rows never enter the JSONL artifact. Docbank's restore wrapper owns
both the metadata restorer and packed target, keeping their policies together.
Integration tests cover logical JSONL equality, loose and packed source
capture, packed publication, and large loose-object fallback, and they read
every restored blob through the same mixed store used by a live vault.

### How are multiple stores restored?

Default restore treats the placement artifact as informational and places all
content in a fresh fixed primary. Explicit store mapping first restores and
proves a complete local copy, then claims fresh target store identities,
publishes or adopts immutable destination objects, reads every object back, and
records mapped authority while target-tree coordination remains held. A
remote-only database is published without primary catalog authority, but
restore leaves the now-untracked primary files intact until publication
succeeds, after which ordinary garbage collection may reclaim them. A failed
restore therefore cannot remove bytes still owned by the database it was meant
to replace. Audit-protected bytes retain primary authority unless the mapping
includes the explicit remote-only acknowledgement.

### What happens if publication stops midway?

The restored database and its built-in primary marker change ownership as one
recoverable publication. Before replacing the database, Docbank durably records
the prior database fingerprint and both marker identities, installs and reads
back the restored marker, and rolls it back if publication fails. If the
process stops between those steps, the next restore compares the visible
database with that fingerprint without opening unknown files for mutation, and
a normal vault open reconciles its validated catalog identity. Storage access
begins only after the marker agrees with the database that actually became
visible. Before clearing the recovery marker, Docbank resets and syncs lane
controls when the replacement database is visible, while a rollback preserves
the original pauses and concurrency limits.

!!! info "Historical snapshot format"
    Earlier development snapshots used Kit's SQLite page-map metadata. The
    restore wrapper still reads them. Every new capture uses JSONL, and callers
    cannot select the historical format for a new snapshot.

## Which operations may run during capture?

The daemon's create handler uses two sides of the operation gate. Kit's freeze
coordinator briefly takes the mutation-exclusive side while Docbank pins the
deferred JSONL transaction, then releases it so writers can resume before
metadata and blob streaming finishes. A separate shared preservation side stays
held for the complete capture. Maintenance takes that side exclusively, so GC,
trash empty, verification, pack, and repack cannot remove or replace content
authority still named by the pinned snapshot. The repository's exclusive lock
independently prevents concurrent writers to the same snapshot repository.

Embedded owners may run one host preparation callback inside the same short
mutation freeze and declare immutable host files for Kit to capture as extras.
This lets one manifest bind an application's catalog snapshot to Docbank's
logical snapshot without extending the freeze across repository preparation or
content streaming.

Credential-bearing extras retain Kit's sensitivity marker. The current
plaintext repository refuses them unless the embedding application explicitly
permits plaintext secret capture for that backup.

## How do clients know capture or verification succeeded?

Kit's structured progress events stay structured across the daemon boundary.
The streaming create endpoint emits NDJSON stage updates followed by one
terminal result or error, and the typed client validates that sequence before
reporting success. If a progress callback cancels the caller context, the typed
client stops delivering events and returns the context error even when a result
is already buffered. Cancellation does not undo work the daemon already
completed. The human CLI renders those events as terminal bars or plain log
lines, while machine-readable CLI output uses the non-streaming endpoint so
stdout stays one JSON document.

Standalone repository verification goes through the daemon, while embedded
owners call `BackupRepository.Verify` directly. Quick mode proves structure and
references without reading document content. Full mode reads and hash-verifies
referenced content, deduplicates shared objects across selected snapshots, and
returns every finding rather than stopping at the first damaged object. Kit's
shared repository lock permits concurrent verifies and restores while excluding
repository writers. The daemon's authenticated JSON endpoint returns one
complete typed report, and its NDJSON endpoint carries progress followed by
exactly one terminal report or error.

## How does restore protect other directories?

The daemon handles standalone restore, while embedded callers can restore
through an open vault without changing that running store.

Before cleanup or publication, Docbank and Kit run these checks:

1. Docbank canonicalizes the target's existing path prefix and rejects parents,
   descendants, and symlink aliases that overlap the live vault, repository, or
   additional roots protected by the embedding application. Filesystem identity
   checks also detect case- or normalization-equivalent aliases.
2. Kit opens the target without following a final symlink and passes that held
   `os.Root` to Docbank's coordinator.
3. The coordinator repeats identity, overlap, and empty-target checks against
   the held directory and locks the directory's entire ancestor hierarchy.
4. Kit performs writes relative to that held directory. Replacing the pathname
   cannot redirect those writes.

The locks exclude overlapping restores and daemon roots. The local lock file
remains after success or failure so contenders lock the same inode, and it does
not count as payload when restore checks whether the target is empty.

Restore verifies and publishes compatible packs before one staged catalog
replacement, falling back to verified loose content for incompatible
selections. The database remains private until content verification, SQLite
integrity, and manifest-stat proofs all pass.

The streaming API reports these stages and a terminal typed proof, reporting
the SQLite scan separately from the manifest-stat comparison. The non-streaming
endpoint returns one JSON document for agents.

## Which retained records must round-trip?

Backup captures every blob still referenced by a retained content version,
rendition build or job, rendition artifact, visual preview, or stored embedding
input or vector set. Temporary holds used only to delay garbage collection do
not make staged bytes part of a backup.

The current JSONL authority round-trips the node allocator high-water mark,
blobs, tree and trash state, content versions and current pointers, ingests,
provenance, tags, saved queries and highlight sets, and extraction records. It
also retains auxiliary MD5 fingerprints, source-metadata generations and heads,
rendition evidence and artifacts, lexical generations, processing profiles and
consent, visual-preview generations and heads, and durable embedding results.
Restore needs no provider call to recover those stored results. Rebuildable
vector indexes, their build jobs, and reader leases are excluded.

Manifest statistics distinguish retained derivative artifacts from rebuildable
lexical projections, and capture and restore use the store's shared
artifact-role registry to order those statistics consistently.

Relational validation runs before a restored database is published. Backup and
restore preserve every disjoint permanent audit scope, its membership, and its
independent chain. [Audited history](audited-history.md) describes the complete
audited-history backup and restore contract.

## Who can remove snapshots and reclaim repository space?

Embedded applications remove selected recovery points with
`BackupRepository.Forget` and reclaim unused repository space with
`BackupRepository.Prune`. Forget supplies exact snapshot IDs to Kit and
preserves its last-recovery-point and incremental-parent errors.
`BackupRepository.Prune` supplies Docbank's existing `backupapp` adapter so Kit
traces the same metadata, content, auxiliary artifacts, and host-file
references used by verification and restore. Docbank never enumerates or
deletes Kit repository files itself. Both methods work without a source vault
and return partial reports with errors.

Kit serializes cleanup with its exclusive repository lock. Pruning publishes
replacement packs and a live index before retiring old indexes and then old
packs. If pruning is interrupted, a retry recomputes live references and
cleanup candidates. Only wholly dead packs and packs below half-live encoded
payload are reclaimed or rewritten, leaving mostly-live packs partly unused.
Removing snapshot records alone does not reclaim their stored bytes, and
neither operation promises secure erasure. Scheduling and recovery-point
selection belong to the caller. The authenticated daemon exposes operator-only
forget and prune routes, and the CLI calls them through `backup forget` and
`backup prune`.

Backup and live packed storage share Kit's physical formats and verification
routines, but Docbank remains responsible for which catalog rows belong in a
snapshot. Kit does not infer application liveness or reach into Docbank SQL.

## Restoring into PostgreSQL

A PostgreSQL restore takes a pristine target schema and a new vault directory.
The [embedding API](../embedding.md#use-a-postgresql-vault) uses the schema
owner for import and a separate runtime login for validation and rebuilding,
and both connections must name the same vault. The existing backup reader first
verifies the snapshot, its metadata, and the packed and loose files in a
private directory. The target catalog must have unbound primary storage, even
if it contains no document metadata. The staged SQLite catalog supplies the
verified physical records, while the native import reads the original portable
metadata stream.

The owner imports the logical records and the verified primary storage catalog
in one PostgreSQL transaction under writer admission. Before committing, the
restore assigns a fresh ownership epoch to the primary store and writes that
epoch, the vault ID, and the primary store ID into the directory's ownership
marker. It installs the directory without replacing an existing path, and the
PostgreSQL commit makes that attempt's marker match the catalog. The backup
repository and source vault stay recoverable throughout.

An interruption before directory installation leaves the schema pristine and
the target path available for retry. If a directory was installed and the
commit outcome is uncertain, keep the directory and compare its full ownership
marker with the committed schema; a match identifies the committed attempt. If
the schema is still pristine, retry with a fresh directory. Every retry gets a
new epoch, so files left by an aborted attempt remain fenced even after a retry
commits from the same snapshot. The restore removes only its private scratch
space.

The restore holds the exclusive vault lock across directory installation,
catalog commit, and projection rebuilding. After commit, the runtime role opens
the restored catalog against the matching blob marker and rebuilds document
events, person attribution, lexical search, and vector indexes from retained
evidence. If a rebuild fails, the report includes the committed restore
location. `RebuildPostgresRestore` takes exclusive ownership of that root and
retries from local evidence without provider credentials.
