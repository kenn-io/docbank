# Development guide

Start with the component that owns the behavior, then update each client and
contract affected by the change. This page maps package responsibilities and
lists the checks contributors must preserve.

## Repository layout

| Location | Contents |
| --- | --- |
| `docbank/` | Public `go.kenn.io/docbank/docbank` embedded API and its tests |
| `cmd/docbank/` | Standalone command and daemon composition |
| `document/`, `report/`, `sqlite/` | Public processing, reporting, and SQLite packages |
| `internal/` | Vault implementation, HTTP API, generated Go client, and embedded web assets |
| `frontend/` | Web application, generated TypeScript client, and browser harnesses |
| `docs/` | Public guides and the private contributor guides in `internal/` |
| `website/` | Static product page, document guide, fonts, and site assets |
| `scripts/` | Build, test, generation, installation, and publishing tools |
| `deploy/` | Processing-service deployment and benchmark tooling |
| `.github/` | Hosted workflows and their configuration |
| `LICENSES/` | Third-party license texts |

The root also holds project entry points, legal notices, module metadata, and
configuration discovered there by development tools. Go code lives in
packages under directories, never at the root. Put new code in the package that
owns its area. Give an area its own package when it can be built and tested
without the rest of the package it is in: Go compiles, tests, and lints a
package as a whole, so an edit then repeats that work only for its own area.
Keep the tree flat, with packages directly under `internal/`. Keep tests beside
the package they exercise, and shared fixtures in a `<package>test` package.

Lint reports a package with more than 100,000 lines of Go, tests included.
Packages that were larger when the check arrived have a ceiling in
`.golangci.yml`. Lower the ceiling when the package shrinks, delete it below
100,000 lines, and never raise it.

`make build` writes the local executable to ignored `bin/` (`bin/docbank.exe`
on Windows). `make clean` removes those binaries and built frontend assets.
Documentation builds write to ignored `site/`; scratch documents and captures
belong in ignored `.superpowers/`.

### Tool versions

[mise](https://mise.jdx.dev/) installs the tools that `make lint`,
`make generate-api`, and the push checks need. `mise.toml` lists the tools for
each task and `mise.lock` holds their versions and checksums. After editing the
tools in `mise.toml`, run `mise lock` and commit both files.

### Generated API files

Run `make generate-api` from the repository root after changing HTTP contracts.
It regenerates `internal/api/openapi.yaml` from the routes, then generates both
`internal/apiclient/client.gen.go` and `frontend/src/generated/docbank.ts`.
Install the locked frontend dependencies with `npm ci --prefix frontend` first.
Review and commit the schema and clients together; do not edit generated files.

The Go generator config and templates live in `scripts/oapi-codegen/`; frontend
generation uses `frontend/orval.config.ts`. Paths in the Go generator config
are relative to the repository root. The overlay
`scripts/oapi-codegen/uuid.overlay.yaml` generates `format: uuid` values as the
standard library `uuid.UUID`. `make openapi` regenerates only the schema
and needs no running vault. The rendition and embedding bridge schemas remain
with their independent contracts in `document/bridge/` and
`document/embeddingbridge/`.

### PDF reader dependency corrections

`npm ci` runs `frontend/scripts/patch-embedpdf.mjs` against EmbedPDF 2.15.1.
It confines shortcuts to the viewer, destroys engines initialized after unmount,
and installs the readable page hooks in `embedpdf-page-hooks.mjs`. The hooks
expose actual image decoding and an inert overlay mount for shared PDF review.
They neither modify the PDF nor apply redactions. The Vite build checks that the
pinned bundle and exact payload are patched, including installs using
`--ignore-scripts`; run `npm --prefix frontend run postinstall` to apply them.

Remove each correction when upstream supplies its equivalent, and rerun the
combined reader/redaction browser qualification before changing the pin. Both
patch files and the bundled fallback font are included in the container's
frontend stage.

The PDF rendering CI lane runs `frontend/screenshots/redaction-review.run.mjs`
against both SQLite builds. It executes the document-reader and redaction-review
browser cases with synthetic vaults and the built application. Reader cases cover
activation, clipboard shortcuts, worker cleanup, Markdown form removal, link
isolation, failed module loading and delayed file details. Selecting PDFs in the
inspector must not prepare original-file downloads or start PDF workers.
Entering redaction during a smooth page turn preserves its destination rather
than an intermediate scroll offset. Returning to reading restores that page;
settled reading positions retain their exact scroll offsets.

## Share the Go build cache across worktrees

Make targets, CI, and the container image compile Go with `-trimpath`, so
binaries record module-relative source paths instead of absolute ones. Without
it, Go caches every package separately for each checkout directory, and each
git worktree grows the build cache by another full copy. With it,
identical source in any checkout reuses the same cache entries.

- Run `make <target> GOFLAGS=-trimpath=false` to opt out for one command.
- `make lint` and `make lint-ci` always run with `-trimpath=false`. cgo's
  generated code names absolute source paths, but trimmed cache entries leave
  out the directory, so a linter would read another worktree's files and fail
  once that worktree is deleted.
- Plain `go` commands outside Make do not add the flag. Run
  `go env -w GOFLAGS=-trimpath` to make it your default; Make keeps any value
  saved that way.

Debuggers need a source mapping for trimmed binaries:

- `dlv debug` and `dlv test` inherit `GOFLAGS` and cannot find source files.
  Pass `--build-flags=-trimpath=false`. Debug builds disable optimizations, so
  they never shared cache entries anyway.
- For `dlv exec` or `dlv attach` on a trimmed binary, start Delve from the
  repository root and run `config substitute-path -guess` (Delve 1.24 or
  later). It maps the module path to your checkout, the standard library to
  `GOROOT`, and dependencies to the module cache.

## Package ownership

The store packages are layers. `store.Store` embeds one type from each area, so
callers use one value, and an area embeds only the areas below it: core, audit,
processing, photos, query, people, productions, then `internal/store`. The areas
share one `corestore.Core`, so a transaction that one starts covers them all.
Code that an area needs from a higher one moves down, or the caller moves up.

Tests of an area live beside it in its external test package, such as
`photostore_test`, because only that package may open a whole `store.Store`.
Fixtures that several areas use are in `internal/storetest`. Put a fixture there
only when a second area needs it.

| Area | Owns | Must not own |
|------|------|--------------|
| `internal/store` | the composed vault store: schema, opening, metadata export and import, garbage collection, trash, physical storage, and upgrades | HTTP, CLI formatting, physical pack lifecycle |
| `internal/corestore` | database handles, transactions, the document tree, versions, tags, and provenance | catalog areas above it |
| `internal/auditstore` | writing permanent audit history as the catalog changes | replay, which `internal/audithistory` owns |
| `internal/processingstore` | processing profiles, consent, renditions, embeddings, vectors, and media | provider calls |
| `internal/photostore` | photo assets, edits, stacks, faces, checkouts, and file ingest | image decoding |
| `internal/querystore` | search, saved queries, collections, and query snapshots | query syntax, which `internal/query` owns |
| `internal/peoplestore` | people, document participants, events, and email metadata | mail parsing |
| `internal/productionstore` | exports, load file packages, Bates numbering, and mailbox jobs | archive and PDF writing |
| `internal/audithistory` | canonical audit records built from catalog rows, and the replay that checks permanent history against current state | writes, transactions |
| `internal/vaultrecord` | record types, name rules, and schema versions shared by the catalog and its audit history | queries |
| `internal/blob` | docbank adapter around Kit physical storage | virtual paths or node policy |
| `internal/backupapp` | frozen logical enumeration, fidelity stats, restore paths, mixed backup reads, packed restore policy | repository orchestration or CLI policy |
| `internal/ingest` | source traversal and bytes-before-reference pipeline | daemon discovery or UI behavior |
| `internal/api` | wire contract, auth, middleware, gate classification, error mapping | direct CLI output policy |
| `internal/daemonconn` | daemon convergence and receipt validation for the generated client | opening SQLite or blobs |
| `internal/home` | vault layout, privacy, and portable vault/tree locking | data operations |
| `internal/config` | strict config parsing and security validation | runtime discovery |
| `document/mistral` | Mistral OCR, capability evidence, unit limits, and the optional office render-to-PDF route | generic format detection, office conversion, or storage authority |
| `internal/modelruntime` | rendition, embedding, and reranking providers built from the vault configuration, with their credentials and egress rules | CLI output, consent, or publication state |
| `internal/localmodels` | setup of the text, photo, and face models on this machine, and the saved text model choice | provider construction |
| `internal/daemonserver` | the running daemon: vault startup, background jobs, HTTP and MCP listeners, idle shutdown | Cobra commands, wire contract |
| `cmd/docbank` | Cobra ergonomics and human output | store business logic |
| `docbank` | lifecycle and bounded public operations for one exclusively owned embedded vault | standalone CLI paths or a second storage implementation |

The Mistral text lane uses `UnitBoundProviderResponse`. The authenticated probe
records provider acceptance and page usage for each format; text results have
no `LocalUnits`. This method is part of the policy fingerprint and authorizes
response checks, not a pre-upload page bound. `UnitBoundLocalExact` remains the
PPTX contract and also identifies the configured office conversion route. For
the eight render profiles, `document/renderpdf` owns conversion and page
counting.
`document/mistral` owns PDF capability authority, generated byte and page
limits, retries, and the original/upload identity projection. See [Run Mistral
OCR safely](../document-understanding.md#run-mistral-ocr-safely) for the
supported formats, byte limits, response checks, render policy, and manifest
upgrade.

`document/internal/formatdetect` owns bounded EPUB package reads, ordered manifest
and spine records, XML-base interpretation, and archive paths. Media inspection
uses these records to inspect every rootfile and conflicting declaration.
OOXML and ODF inspection also use its bounded ZIP reader.

`document/epub` owns single-package admission, ordered XHTML spine extraction,
and virtual usage. It consumes the shared utility and the bounded
`document.RenditionMarkdownFromXHTML` entry point. The latter uses the existing
Markdown writer with explicit XML token handling. Existing Markdown input
keeps its own token semantics. Provider libraries own no vault, consent, or
publication state. See [local EPUB extraction][epub-local] for limits and the
embedded and daemon routes. `internal/modelruntime/rendition.go` selects the EPUB
provider using the existing generic profile limits and descriptor guard.
Keep virtual-unit counting in `document/epub`. Daemon coverage uses the public
planning, consent, retained-read, and lexical-search path with exact source
bytes and both filename-disclosure settings.

[epub-local]: ../document-understanding.md#extract-epub-locally

## Common change paths

### Change command help

Keep help in the owning Cobra command. Give every command with children a
workflow description, including parents whose handler only shows help. Give
runnable leaves and parents that perform work 1–4 synthetic example commands.
Add working parents to `workParents` in `cmd/docbank/help_lint_test.go`.
Prerequisite examples may invoke siblings; every line must parse and at least
one must invoke the owning command. The lint clones flag values and checks
syntax and arity without executing examples. Indented command lines in Long
text, root workflow steps, and quoted recovery commands are checked too.

Use a command group at the root, source each ID, and mark required flags.
Keep descriptions short: at most 12 Long lines for leaves and 20 for parents;
root help and the TUI key table have explicit exceptions. Root help is limited
to 6,500 bytes and leaves to 2,500, except the TUI. Only root help has a golden,
so command examples can improve without maintaining hundreds of snapshots.
After an intentional root change, review and regenerate it from the repository
root:

```sh
go test -tags fts5 ./cmd/docbank -run TestRootHelpGolden -update
```

Keep the CLI reference and guide examples in sync. Error next-step hints belong
at the CLI process boundary. Keep underlying error identity and daemon problem
text intact; strip only generated transport wrappers from CLI presentation.
Initialize Cobra's default help and completion commands before configuring
group argument checks. Diagnostic writers preserve terminal file descriptors
so automatic progress and action reporting still recognize stderr terminals.
Failed output-mode assignments preserve the last successfully parsed value.
Missing repository configuration gets a narrow internal typed cause when the
client decodes its exact problem code/detail pair. Do not classify every
`backup_repository` problem as invalid usage: that code also covers I/O failures.

The CLI property tests use Hegel alongside deterministic regressions. Keep its
Go module current with `go get hegel.dev/go/hegel@latest`. Hegel currently ships
engines for Linux and Windows amd64/arm64 and macOS arm64; the property file
excludes macOS amd64 until an engine is available. Deterministic CLI tests keep
running on every supported platform. Remove that exception when Hegel supports
the remaining architecture.

Register file/tree commands under `document`, vault identity and maintenance
under `vault`, and email operations under `email`. `report` owns search-count
evidence; leave `search` arguments available for arbitrary query words. Existing
domain groups keep their names. Use `registerGroupedCommand` after installing
the command's flags and children when moving another command. It retains a
hidden root definition for at least one release, with separate Cobra state and
shared handler flag values. Deprecation notices go to stderr at the process
boundary before argument parsing, including errors and help; Cobra's built-in
`Deprecated` field writes to stdout and breaks JSON and raw byte output.
Recovery hints use the canonical path from the compatibility annotation,
including argument and flag errors. Keep nested compatibility definitions
covered by `command_groups_test.go` and update the CLI reference mapping.
Report text chooses its next-step command from the invoked spelling so the
canonical path stays discoverable and legacy successful stdout stays compatible.

### Add a data operation

1. Add the transactional store operation and tests for its behavior.
2. Add the API route and wire types.
3. Choose the operation's side of the maintenance gate.
4. Add the internal client call, then the CLI command.
5. Generate and inspect OpenAPI.
6. Update the public reference and agent guidance.
7. Check that the CLI still reaches the vault only through HTTP.

### Change a wire contract

Update the API types, route tests, client decoding, OpenAPI assertions, public
HTTP documentation, and agent examples together.

Check whether an older running daemon could misinterpret the new request. If
it could, bump the daemon protocol revision. `Ensure` then replaces that daemon
before sending a data call.

Never rely on an optional JSON field to make a formerly destructive endpoint
safe against a daemon that ignores unknown fields. Use capability/protocol
separation or a new non-destructive route.

### Change storage or reachability

Read [Storage design](storage-design.md) first. Keep physical mechanics in Kit
and logical liveness in docbank. Exercise Kit catalog conformance plus a real
docbank lifecycle. Update GC reports so “reclaimed” means physical bytes
actually removed; packed logical death is pending repack.

### Change schema

Layouts that never reached a release or nightly build are disposable. v0.9.0 is the first released
compatibility boundary. Nightly schemas recorded on main from version 51 onward
also require upgrades. Incompatible SQLite changes use a tested deterministic
JSONL cutover from an exact schema fixture, not an in-place migration
ladder. Preserve the source database until the rebuilt current database has
imported and validated logical authority and restored its physical pack catalog.

For an additive SQLite version bump, set `inPlace` on the previous entry in
`releasedStorageSchemas`. Use an empty slice if `schema.sql` suffices. Otherwise,
list `ADD COLUMN` statements and drop changed triggers or indexes with
`IF EXISTS` so the schema can recreate them. Append embedding columns last:
the layout check compares their order.
A step may also rebuild a search index from text already in the database.
Create and fill the new table in the step itself so later changes to
`schema.sql` cannot change the layout the step writes to.

Keep entries in ascending version order. Docbank runs all applicable statements
on a copy before applying `schema.sql` once. Each statement must work on every
older layout taking that path. If a statement needs a table that an earlier
step only adds through `schema.sql`, reset that earlier entry to `nil`.
Leave `inPlace` nil for changes that convert or
remove source data. A nil entry forces a JSONL rebuild from that version and all
earlier versions.

Every `vaultrecord.CurrentStorageSchemaVersion` needs a record. Its layout hash
includes tables, views, triggers, and unique indexes. It excludes non-unique
indexes and ignores SQL whitespace and comments while preserving token
spellings. Run `go test -tags fts5 ./internal/store -run
TestStorageSchemaVersionContract` and add a file under
`internal/store/testdata/schema-contracts/`. Name the file
`NNNNNN-<layout-sha256>-<summary-slug>.schema`. The test prints the version
and layout hash. The summary slug has 1–48 characters: lowercase ASCII letters
or digits, with words separated by single hyphens. The test also prints sorted
`name digest` lines for non-unique indexes to put in the record. New indexes
need another record with their lines. If you change or remove an index in your
own unmerged record, remove the record, rerun the test, and add its replacement.
If `main` already records the index, preserve its record and bump
`vaultrecord.CurrentStorageSchemaVersion`.
If you change your own unmerged layout, replace its record with the newly named
file. If `main` already records that version, preserve its record, remove your
old record, bump `vaultrecord.CurrentStorageSchemaVersion`, rerun the test
against the combined layout, and add the new record.

Keep the record after release. Registering a version does not lift its freeze.
Before bumping past a version recorded on main from 51 onward, register it and
add its exact fixture and cutover adapter, as described below. Releases and
nightly builds follow the same rule.

A release needs no schema work, before or after its tag. The release tool tags
only a `main` commit whose merge queue checks passed, and those checks already
prove that its schema is safe to ship: the layout matches a record that later
changes cannot edit, and the next bump fails without a matching fixture and a
cutover adapter. Never make a check that runs on unrelated changes depend on
which releases exist. A new release would then fail pull requests that did not
cause the problem.

The change that bumps past a version saves its exact `schema.sql` from `main`
before the bump. If a release shipped the version, copy the file from the first
such tag to `internal/store/testdata/schema-<tag>.sql`. Otherwise name the copy
`schema-nightly-v<version>.sql`; do not name a tag that does not exist yet.
Register the version in `releasedStorageSchemaVersions` in
`internal/store/upgrade.go` and its fixture in `releasedSchemaFixtures`.
Versions 1 to 3 have dedicated fixtures and upgrade tests instead. These checks
enforce the rules:

- `TestStorageSchemaVersionContract` requires the current layout to match its
  record and requires every recorded version from 51 onward to be registered
  before a bump.
- `TestReleasedSchemaFixturesMatchContracts` requires each fixture's layout to
  match every record for its version, so a second record cannot approve a
  changed layout. After the bump, a `schema-nightly-v<version>.sql` file must
  also have exactly the non-unique indexes recorded for its version, so it
  cannot be a copy from before `main` added one. A file named for a release is
  exempt, because its tag can predate an index recorded later for that version.
- `bash scripts/check-released-schemas.sh` requires each fixture named for a
  release to match that tag's `schema.sql` byte for byte. It reads only the tags
  that fixtures name and needs them in the local clone.
- `TestReleasedSchemaFixturesMatchVersions` applies when the current version is
  registered early. It requires a bump when a table, trigger, view, or index in
  the fixture changes, or when a unique index is added.
  New non-unique indexes need no bump because startup creates them in place.
- `TestEveryReleasedSchemaFixtureUpgrades` opens each fixture with the current
  binary, so bumping the schema fails until the released version has a cutover
  adapter.

### Backend support and drift checks

`store.Store` is the database API boundary. Operations keep their validation,
transactions, result assembly and catalog maintenance together. Backend-specific
helpers handle concrete SQL and driver differences. The coverage machinery is
compiled only into tests: it adds no interface dispatch, capability lookup or
extra query to application requests.

From the repository root, inspect the current evidence without opening a database:

```sh
make backend-coverage
```

The report distinguishes native PostgreSQL operations, retained-data validation
and unqualified operations. A copied SQLite catalog can prove that PostgreSQL
reads and validates it; it cannot qualify the worker that would produce it.
Scenario counts describe the tests, not a completeness percentage or a
performance guarantee. Unlisted operations remain unqualified. The public vault
still opens SQLite.

These test files own the inventory:

- `backend_contract_test.go` in `internal/store` and in each area registers the executable scenarios
  and their scope. Existing cases run once per backend. Shared cases use the same
  assertions with each backend's fixture; PostgreSQL-specific cases cover its
  snapshots, locks and native mutations. SQLite also keeps its full existing suite.
- `internal/store/backend_schema_test.go` compares freshly installed canonical
  catalogs: tables, logical column types, nullability, primary-key order,
  foreign-key columns and actions, and index key columns, order, uniqueness and
  partial status. It also checks PostgreSQL's byte-order text collation.
  `backend_schema_exceptions_test.go` names each intentional or deferred
  difference. Unlisted differences fail; resolved or stale exceptions fail too.
- `internal/store/backend_maintenance_test.go` describes SQLite catalog effects
  and their PostgreSQL owners or unqualified operations for the report. Keep
  this inventory current when porting an effect. Operation tests establish
  behavioral equivalence by exercising the writes and checking their results.

The schema comparison deliberately normalizes integer widths, UUID/text storage
and SQLite's nullable primary-key metadata. It excludes FTS virtual/shadow
tables, engine allocation machinery and SQLite's released version field. It
does not compare defaults, views, trigger bodies, expression/predicate SQL or
foreign-key deferral timing. Those need operation tests. Matching index shapes
also do not prove matching query plans: keep expressions aligned with their
indexes and check plans on representative data when porting a query. Deferred
indexes remain a performance qualification gap, including on tables that native
operations already use.

Run the shared SQLite contracts in both supported builds:

```sh
go test -race -tags fts5 ./internal/... -run '^TestBackendContractsSQLite$'
CGO_ENABLED=0 go test -tags fts5 ./internal/... -run '^TestBackendContractsSQLite$'
```

With `DOCBANK_TEST_POSTGRES_DSN` set to a disposable PostgreSQL server, run
`make test-pg` for setup, permissions and the complete PostgreSQL contract suite.
CI runs that lane on PostgreSQL 16 and 18. To focus on one operation or the schema:

```sh
go test -tags fts5 ./internal/store -run '^TestBackendContractsPostgres/documents/'
go test -tags fts5 ./internal/store -run '^TestBackendContractsPostgres/schema/Schema$'
```

Add new PostgreSQL cases to the registry so the report and CI select the same
functions. Prefer one shared scenario where both backends have the same contract;
keep backend-specific failure and concurrency evidence where it adds coverage.
Do not repeat shared Go rejection cases on both databases merely to increase
counts. Group PostgreSQL work into complete native operations—keeping the
catalogs, access indexes, queries, validation, catalog effects, rollback
behavior, and tests in one pull request rather than prerequisite-only splits—then
remove resolved exceptions and state the resulting capability and remaining
public API boundary. Changes to catalogs read by shared metadata validation must
update both canonical schemas in the same change (even when PostgreSQL writes
are not ported yet), keep SQL in qualified operations portable, and run
`make test-pg` with the new retained state populated. Keep remaining
implementation work in Kata rather than adding task lists to this guide.

### PostgreSQL schema lifecycle

`internal/store/pgschema` owns canonical PostgreSQL catalog setup and validation.
Initial and additional audit enrollment work through the
native preview and commit methods, including complete retained-metadata
validation. Native directory/file creation, content confirmation, replacement,
revert, and rename/move also work, including audited mutations and the required
physical, extraction and photo catalog maintenance. Document imports, source
history, watch and push observations, and collection membership and labels also
work through the native Store methods. Recoverable deletion covers document and
folder trash, whole photo groups, trash browsing and restore, including audited
mutations and photo sidecar decisions. Permanent trash emptying and content-version
pruning preserve retention holds and related catalog state. Derivative cleanup
covers purge previews, rendition and embedding collection, extracted-text and
email cleanup, and explicit rebuild authorization. Primary blob packing,
repacking, bounded GC catalog selection and exact physical cleanup receipts
also work with PostgreSQL metadata. Tags, audited bulk tag edits, and saved query
definition management use the native Store operations on both databases.
Extracted source metadata, typed photo facts, and document-event evidence,
publication, terminal attempts and rebuild receipts also use shared operations.
Original-file rendition jobs include consent, resumable claims, artifact staging
and atomic head publication through the same Store. Document embedding jobs
include reconciliation, consent-bound claims, immutable vector staging, atomic
publication and coverage reads. Email MIME inventories, body renditions,
attachment child documents, and page-render job publication also use shared
Store operations. Supplied media, remote recording references,
original recordings and transcript/caption inputs retain their source, occurrence
and replay receipts through shared native operations. Visual previews, image
embedding inputs and retained email PDFs also use shared native publication
and read paths. Plain-text extraction covers queue discovery, retry scheduling,
terminal results and publication of retained text under rendition authority.
Grouped photo imports include pairing, source replay, browser folder
continuation and import progress.
Photo metadata edits and undo, XMP conflict settlement and sidecar publication
also use shared operations for explicit asset selections. Quality scores, hidden-photo
sessions and photo settings have native Store contracts as well.

The Go embedding API can [initialize, restore and open a PostgreSQL vault](../embedding.md#use-a-postgresql-vault).
The standalone daemon opens SQLite. Direct embedding-worker publication/recovery, photo
descriptions and face detection have qualification below. Foreground direct-file
and image embedding can publish a vector index before returning. Face embedding,
index-backed people ranking and suggestion rebuilding use shared worker and
Store operations. Remote recording references, manual file import, acquisition
consent, exact transcript reads and selected-recording search have shared
scenarios below. Structured photo browsing and selection also use the native
Store.
Native multi-store catalog operations are qualified below; deployment adapters
remain separate from public PostgreSQL vault opening. Paged tree walks, native
file and folder imports, and stored-original ZIP workers have the filesystem
contracts below.

The internal `store.OpenPostgres(ctx, connection, cfg)` opens an installed schema
with runtime credentials. It copies the pgx connection configuration, pins the
explicit schema in every connection's startup parameters, checks the effective
schema, and runs `pgschema.Validate` before loading vault roots. It creates no
schema and performs no repair. The returned Store owns its pool; `Close` releases
it. Setup and logical restore keep their separate owner credentials. The Store
contract suite and native backup tests use this opener through the same
`pgstoretest.RuntimeConfig` grant fixture. Embedded opening uses the same
runtime validation while holding the local root lock.

`Setup` takes a caller-owned `database/sql` pool authenticated as `SchemaOwner`
and uses the explicit `Schema` setting. The database must use `UTF8` encoding;
both setup and runtime validation check `server_encoding` and reject any other
value before accessing the vault schema. This keeps Unicode name matching
consistent with SQLite. A different client encoding does not satisfy this
requirement: provision a UTF-8 database before installing the schema.

Setup creates a dedicated schema, canonical
DDL, a UUIDv4 vault identity, a fresh processing-consent incarnation, the primary
blob-store identity and ownership epoch, initial people-state epochs, and the
root directory in one transaction, under a schema-specific PostgreSQL advisory
lock. Repeated setup preserves the identity,
root, primary blob-store identity and epoch, people-state epochs, and existing
data. Existing empty or unrelated schemas, malformed identities and wrong
owners are refused rather than repaired.

The catalogs keep vault references as native UUIDs and content-version and
operation IDs as text, numeric node IDs,
sizes and revisions as `BIGINT`, and timestamps as fixed-width UTC text. This
matches the shared store queries and their lexical timestamp ordering. Both
backends use `schemaformat.TimestampLayout`. PostgreSQL text columns use
`COLLATE "C"` to match SQLite's byte order, including name ordering in directory
pages and comparisons used by cursors. Keep that order on future text sort keys
unless the owning feature explicitly defines a different comparison.
Foreign keys retain node ownership of the current version, version provenance,
and blob references.

Node IDs use a transactional `node_allocation` counter. Setup creates its single
row with high-water mark 1 alongside root node 1. Ordinary inserts increment
that row and insert the node in the caller's storage transaction, under the
existing writer lock. A rollback restores both the node and the counter; deleting
a committed node never lowers the counter. The Store advances the counter
and inserts the node in the same transaction.

This deliberately differs from Kata's native identity sequences. Audit replay
requires each creation to use the previous high-water mark plus one, and its
final check compares that mark with current allocation authority. Native
[PostgreSQL sequences](https://www.postgresql.org/docs/16/functions-sequence.html)
advance across rollback and can skip values during crash recovery, so they cannot satisfy the existing audit format. Keep the format
unchanged. Future import must validate that the exported high-water mark covers
all retained IDs and restore that exact counter in the import transaction;
`MAX(nodes.id)` loses committed IDs deleted before export.

Value validation and immutable-record rules belong to the Go mutation paths;
these tables alone do not provide a complete writable store.

The vector index's Kit tables need pgvector 0.8.0 or later, so they are not in
the canonical DDL or the migration chain. After migrations, setup checks for an
installed `vector` extension (and, if absent, tries `CREATE EXTENSION IF NOT
EXISTS vector WITH SCHEMA public` inside a savepoint so it never installs into
`pg_catalog`). When pgvector 0.8.0+ is present, setup creates an owner-owned
companion vector-chunk schema (`<schema>_vectors`, or a deterministic 57-byte
hash-suffixed name when `<schema>` exceeds 55 bytes so all 63-byte v0.19.0+
schema names keep working) tagged with `COMMENT ON SCHEMA ... IS
'docbank:vector_chunks:<schema>'`, or adopts a pre-created empty schema owned by
`SchemaOwner`, and applies `pgschema/vector_store.sql` into the vault metadata
schema. If the owner lacks `CREATE ON DATABASE` and no empty companion schema
was pre-created, setup rolls back only the companion-schema savepoint and skips
the vector tables so existing vaults still upgrade cleanly. Reinstalling a fresh
metadata schema refuses a non-empty companion schema left behind by a previous
vault, so drop both schemas when resetting a disposable vault. A server without
pgvector 0.8.0+ (or a runtime role without `USAGE, CREATE` on the companion
schema) still sets up and opens; the Store then reports
`ErrVectorIndexBackendUnavailable`, and semantic search reports
`vector_backend_unavailable`. Kit's pgvector store creates each generation's
`vector_store_chunks_g<id>` table (fixed-length `halfvec` column and HNSW
index) inside the companion schema, and drops it on reclaim.
`GrantPostgresRuntime` grants the runtime role `USAGE` and `CREATE` only on a
companion schema explicitly bound to `<schema>` when `vector_store_generations`
is installed (plus `REFERENCES` on `<schema>.vector_index_sets`), while leaving
the metadata schema itself free of runtime `CREATE` privileges. Owner sessions
never place the companion schema on `search_path`. `vector_index_sets` is Kit's
documents table and is part of the canonical DDL, so catalog validation does not
depend on the extension. See
[Vector index](../architecture/document-processing.md#vector-index) for the
behavior.

`Validate` only reads. Its runtime role must be separate from the owner, unable
to assume the owner role, unable to create objects in the metadata schema, and
lack identity-table write privileges. Validation checks the current role and every role the session login
can assume, including indirect memberships. `NOINHERIT` alone does not prevent
`SET ROLE`; PostgreSQL's [role privilege checks](https://www.postgresql.org/docs/16/functions-info.html#FUNCTIONS-INFO-ACCESS-TABLE)
resolve those grants. The operator provisions both roles. `Setup` and
`Validate` leave role grants alone. `Validate` checks identity and role
separation; it does not
qualify the remaining store operations. Callers own connection lifetimes and
deadlines. Schema setup does not grant ownership of blob roots or permit
multiple vault writers.

The schema owner calls `docbank.GrantPostgresRuntime` for the embedded
application's runtime login after installation or upgrade. The call grants
schema usage, ordinary reads and writes on its tables, and access to its routines
in one transaction under the schema setup lock. It reserves schema changes and
writes to `vault_metadata` for the owner. The Store, backup, and processing
fixtures use the same grant step. Go owns workflow rules, including which
records each operation may change.

Checksum rows are inserted or compared with the existing value, never updated;
deleting the owning blob cascades to its checksum. Pin every runtime connection's
`search_path` to `documents,pg_catalog`, substituting the configured schema. The
pgx connection config uses `RuntimeParams["search_path"]` for this setting;
setting it on one borrowed connection does not configure the pool. Keep schema
ownership, `CREATE`, and identity-table writes with the setup role. These grants
qualify the current queries; they do not enable a public PostgreSQL vault or
replace validation of the complete runtime catalog contract.

Neither the session login nor the selected role may belong to the schema owner
role, directly or indirectly. This ownership check is separate from object
privileges: an owner can revoke its own write privileges and still retain the
authority to alter objects or grant those privileges again.

PostgreSQL retained history starts at version 1,
`internal/store/pgschema/migrations/000001_initial_schema.up.sql`.
Fresh setup installs `internal/store/pgschema/schema.sql` and records the
current version. Upgrade runs the contiguous `NNNNNN_description.up.sql`
chain under the schema-owner setup lock and commits the SQL and version
together. The fingerprint in `vault_metadata` identifies the names and exact
bytes of all applied migrations. Runtime opening requires the current version
and matching history. It performs validation only. Initialization and import
can install a missing catalog and require the current version on an existing
catalog. Run owner setup explicitly to upgrade.

For a schema change, update the canonical SQL and add the next forward
migration. Include changes to indexes, defaults, and incompatible seed
values. Migration SQL runs inside the setup transaction. `make test-pg`
compares a catalog installed by current setup with one upgraded from the
version 1 schema and seed rows. It checks the installed objects and required
rows. SQLite layout and portable metadata versions have their own history.

Back up and close the vault before running owner setup on a newer build.
Call `docbank.GrantPostgresRuntime` before reopening. Recover with a compatible
backup and binary. For fingerprint-only development builds, recreate
disposable catalogs. Preserve any data you need in a portable backup from the
matching build and restore it into a fresh numbered catalog.

Value validation in Go is shared by writes, imports, restores, and audits.
Existing released SQLite `CHECK` constraints are compatibility commitments and
stay in their immutable schemas until a forward schema change removes them.

The `audit_record_single_genesis` partial unique index is the intentional
exception to the closed-list rule: its three-kind predicate preserves one
record per genesis kind, matching SQLite; it does not reject other kinds.
Go still owns which record kinds are valid. Conditional unique indexes also
preserve alias, current external identity and active custodian relationships.
These predicates enforce uniqueness; they do not reject unknown kind or state
values. Go validators own those values. Multi-store operations have native
contracts below; their active-evacuation uniqueness rule is enforced by the shared Go admission
check under writer serialization, without a closed state list in PostgreSQL.

Secondary access indexes on the added read-only catalogs are intentionally
deferred. Port them with the operations that need them, including indexes on
foreign-key columns used by cascading deletes; PostgreSQL does not add those
automatically. Keep structural uniqueness in the canonical schema. Enrollment
qualification establishes correctness, not validation or cascade performance
on large vaults; those paths need representative query-plan and workload checks.

#### Sealed delivery catalogs

The native Store seals inline and streaming collection snapshots, records package
identity and volumes, retains preflight results, reserves Bates page numbers,
and publishes verified numbered PDF artifacts on both backends. These operations
start with explicit, already-selected versions. Received-package intake is
qualified below. Query-driven selection, filesystem delivery workers,
transfer/recovery and public PostgreSQL vault opening remain separate.

A sealed snapshot keeps its exact versions, source collections, page selections,
representations and canonical bytes. Replaying the same request returns the
original header; a different request cannot overwrite it. Streaming writes bounded
member batches and writes the immutable header last. SQLite uses its existing
foreign-key deferral pragma. PostgreSQL makes the member-to-header reference
`DEFERRABLE INITIALLY IMMEDIATE` and defers it for the streaming transaction.
Failure leaves neither a partial header nor member rows. The canonical JSON stays
byte storage so hashing and readback preserve the exact bytes; PostgreSQL decodes
UTF-8 only where a query reads frozen source-collection evidence.

Bates previews allocate nothing. Reservations serialize under the existing writer
lock, preserve namespace cursors and globally unique labels, and commit the sealed
snapshot and range together. Semantic replay can reuse the original reservation
after its live source changes. Publication commits the output blob, immutable
artifact and page receipts, and allocation transition together. The first verified
publisher wins an exact retry, including when a later render has different PDF
container bytes. Store methods preserve snapshot, namespace, label, artifact
and volume identities. They enforce cursor monotonicity and one-way allocation
publication under writer admission.

Package and artifact pages, member representations, publication plans and custodian
evidence use repeatable-read transactions. A concurrent custodian change affects
the next request, including its binding epoch. Custodian evidence follows the
snapshot's frozen source membership after the source leaves the live library.
Preflight reads enforce their deadline even before the expiry sweep removes rows.

The `sealed-delivery` contracts run existing snapshot, streaming, package and Bates
scenarios on both backends. PostgreSQL cases exercise late-write rollback during
reservation and publication, concurrent connections sharing one namespace, and
custodian changes committed between statements in a read. Access indexes cover
artifact history and labels, namespace ranges, package predecessors, preflight
expiry and retained representation versions.

#### Received-package intake

The native Store admits received packages and their source collections, stages
files under worker leases, publishes immutable source rows and scoped labels,
and completes or cancels imports on both backends. Filesystem parsing, import
workers, portable metadata recovery and public PostgreSQL opening
remain separate qualification boundaries.

Admission commits the source collection, package identity, volume mappings and
queued job together. An exact owner/operation retry returns the original job,
including when the caller allocated new internal IDs. A worker claim, renewal,
release or reclaim uses the existing writer transaction. Replacement advances
the epoch; an expired, cancelled or superseded worker cannot stage files,
publish receipts or finalize the package.

Record publication binds the retained version to that package's source collection.
The original row bytes, sensitivity flag, received labels and receipt commit
together. Exact replay preserves the original receipt; changed rows or received
labels conflict. Assigned labels have their own immutable identity and do not
alter received evidence. Label lookup preserves ambiguity across packages;
label, record and timeline pages retain their existing ordering and cursors.
Timeline pages and progress counts with their bounded gap list share one read
snapshot.

Completion seals the member stream and advances the package and job together.
Only members matching committed record receipts may enter the final snapshot.
Cancellation, terminal failure and owner revocation remove unreceipted staging,
while preserving primary versions, supplied representations retained by receipts,
and checkout-held versions. Cleanup updates tag counts, photo membership and
export work, version-dependent epochs and the vault change stream in the same
transaction. Released SQLite triggers keep their existing effects; PostgreSQL
uses the shared maintenance helpers.

The `received-packages` contracts exercise native intake, lease replacement,
record replay, gap reporting, completion, label browsing and cleanup on both
engines. PostgreSQL cases fail the final admission, receipt or job write to
verify rollback, and commit new receipts during reads to verify snapshot
isolation. Store methods preserve record, label and receipt identity and set
the package snapshot and completion values once under writer admission.
SQLite retains its released receipt trigger.

The received-package worker also runs against both backends. The worker reads
verified local files, resumes after a committed record or an interrupted staging
write, and records missing files when the import accepts gaps. Supplied text it
cannot index is kept and recorded as a gap even in a strict import, which still
refuses a missing file or a rejected record. Cancellation removes unreceipted
documents and supplied text while preserving committed representations and bytes
shared with other documents.

The load-file round trip exports a sealed selection, uploads its ZIP and
imports it into a separate vault. It verifies native bytes, family links,
assigned labels, supplied text generations and custodian labels.
`make test-pg` runs these scenarios as `TestPackageImportWorkerPostgres` with
the same runtime role as the other processing suites.

#### Document catalog pages and exact links

The internal Store lists current live files by path, name, modification time,
size, or media type on both databases. Each page resolves its folder and reads
its files in one snapshot. Forward and backward cursors use the sort value,
canonical path and node ID. A cursor still works when its boundary file has
moved or been trashed. Paths sort by bytes and the existing path, depth and
file-name limits apply. A page can also exclude documents whose watched
sources are recorded as missing.

Exact summary resolution takes up to 100 node, version and path identities and
returns them in request order. A moved, trashed, superseded or missing document
rejects the whole batch. The query walks only the requested files' ancestors.
Both operations read the latest original-file processing state and active
rendition identities. Preview-only uploads do not count as original processing.

The catalog contracts run with the canonical PostgreSQL schema and runtime role.
They cover both cursor directions, traversal bounds, a folder move between
queries, stale identities, source presence and rendition summaries. Catalog
pages enumerate the requested subtree to calculate both continuation flags,
except the first unfiltered path-ascending page of a root with at most four
live folders. That page checks folder bounds within a fixed query budget and
relies on the partial index `nodes_live_oversized_file_names`, added by
PostgreSQL migration 4, whose predicate must match the lookup's literal
255-character bound. These operations use the existing table grants.

#### Tree walking and filesystem workers

The internal PostgreSQL Store supports paged tree walking through `BeginWalk`.
Each walk owns a separate connection and one read-only repeatable-read
transaction. A rename or insertion committed between pages cannot change its
results. The connection keeps a temporary ordered frontier created before the
transaction; closing the walk rolls back the snapshot and closes the connection,
which also removes the temporary table. It does not close the Store's pool.

The runtime role needs `TEMPORARY` on the database in addition to the catalog
grants above. PostgreSQL databases grant this to `PUBLIC` by default. Where that
grant is revoked, grant `TEMPORARY` on the vault database to `docbank_runtime`.
This does not require `CREATE` on the vault schema. Paths use byte order on both
engines. SQLite keeps its forced sibling indexes; PostgreSQL uses its native
planner. Shared checks cover live and trashed duplicate paths, subtree boundaries,
bounded per-page work and rollback after cancellation between statements.
PostgreSQL checks also cover changes between pages, paths longer than 14 KiB,
byte ordering across directory boundaries, and indexed sibling continuation
queries without sorts. Its frontier indexes a 256-character path prefix, keeping
index keys below PostgreSQL's btree size limit even for four-byte UTF-8 characters.
It compares full paths to resolve prefix ties before loading the next node, so
paths retain their full 16 KiB allowance and exact byte order.

PostgreSQL walks send a server cancellation request when a page is cancelled
during SQL, drain the command, and roll back the page's frontier changes. The same
snapshot can then serve a retry. A five-second connection deadline bounds waiting
for an unresponsive server to drain; if the connection is lost, the walk returns
an error and cannot resume. This does not extend ordinary query deadlines or
restart a walk against newer data. The active-query test blocks SQL after the
page has changed its frontier, cancels it, and checks that retry keeps both the
original page and snapshot.

`internal/ingest` runs the same file and folder importer against both backends,
including trailing-slash behavior, reruns, replacement, naming collisions,
preflight exclusions, stale destination refusal and managed loose/packed
receipts. These scenarios write synthetic source files and retain real blob
bytes.

The grouped photo importer also runs on both backends through
`TestPhotoFilesystemImportPostgres`. The scenarios import real RAW, JPEG and
sidecar files, retain ambiguous groups as separate assets, and skip a group
whose source changed after discovery. They also cover audited-destination
refusal, cancellation after the last group, and resuming after a group commits
before its progress is saved. Resume preserves the committed version and
imports the remaining groups.

The internal PostgreSQL opener takes the local vault directory explicitly.
Worker lane settings live in that directory, so pausing a job in one vault
does not pause another vault in the same process. Watcher scheduling
remains separate from these importer contracts.

`internal/exporter` runs the stored-original ZIP worker with native PostgreSQL
metadata and real retained bytes. It claims and completes a job, verifies the
archive through the download lease, and releases the archive and catalog entry.
The release checks also cover concurrent downloads and filesystem removal errors.
The existing claim fencing and archive format are shared with SQLite. Rendering,
query-selected populations and public vault opening are outside these worker
contracts.

#### Batch moves and embedded vault lifecycle

Batch moves resolve sources against the starting tree and destinations against
the final tree. The two backends can swap occupied names, move into a directory
that is itself moving, and return receipts in request order. Node changes,
the change stream and audit records commit together. PostgreSQL refreshes XMP
export work from the final coordinates, including the original and new siblings
of a moved sidecar. SQLite keeps its existing triggers.

`make test-pg` runs `TestEmbeddedVaultLifecyclePostgres` through `SetupPostgres`,
`BackupRepository.RestorePostgres`, and `OpenPostgres`. The scenario restores a SQLite backup with
packed content into PostgreSQL, opens the owned blob root, checks exclusive
access, moves and creates audited files, walks the catalog, and verifies the
content bytes. It closes and reopens the vault, then takes another backup and
restores it into SQLite through the open vault.

`InitializePostgres` uses the owner connection to bind a private root to a
pristine catalog. The writer transaction records the committed binding in
`vault_metadata.primary_storage_bound` and rotates the primary ownership epoch.
Initialization and restore hold the local root lock across publication and
commit. The public runtime opener checks both the binding and the filesystem
marker. The binding is local deployment state and stays outside portable
metadata exports. Restore refuses any catalog with a committed binding.

#### Document export plans and jobs

The native Store supports explicit members, current node IDs, chunked uploads
and completed mailbox collections as export sources on both backends. It seals exact retained versions, plans
originals and available retained text, page images, email PDFs and attachment
outputs, and provides frozen previews and output-problem pages. Explicit photo
members can capture authored metadata and publish an already-prepared render.
Query-driven source discovery and rendering,
portable recovery and public PostgreSQL opening remain separate boundaries.

Source admission reserves the owner and operation before invoking a resolver.
A failed or cancelled resolution keeps that reservation, so retry cannot silently
select newer documents. Chunk retries must match the original bytes; sealing
requires every chunk and the promised member digest. Plans pin exact output
receipts, paths, optional-role failures, volume choices and retention roots.
A failed plan commits no quota reservation, document rows or roots.

Job claims and progress use the existing writer admission. Restart and cancellation
advance the claim epoch and clear its token; old attempts cannot publish. A
successful finish stores the terminal receipt and archive name together and
extends source and plan retention. Cancellation and failure reduce the extension.
Expired authority keeps its versions and blobs until cleanup removes its rows.
Archive release checks the owner and terminal state before calling the existing
removal callback; a callback failure keeps the job. Archive removal must tolerate
retries because SQL rollback cannot restore a removed file.

Plans, frozen previews, problem pages, photo inputs and live output/attachment
discovery use read snapshots where multiple rows must agree. Archive document
walks release each page before callbacks so blob reads and claim checks can
re-enter the Store. Cleanup during a read affects the next request. PostgreSQL decodes stored
JSON bytes only for concrete JSON predicates and uses `GREATEST` for scalar
retention comparisons; SQLite keeps its existing expressions. Both retain the
same canonical bytes and fingerprints.

The `exports` contracts cover native source sealing, chunk replay, pinned roles,
plan rollback, job completion and release, restart/revocation, cleanup and output
inspection. PostgreSQL-specific cases revoke a final write to verify rollback,
remove expired plans between read statements, and recheck explicit photo inputs
before publication. Store writers retain the members, chunks, planned documents
and roots selected by each plan and control source, plan and job transitions.

#### Logical metadata transfer and snapshots

The internal Store exports deterministic logical metadata on either backend
through `ExportMetadata`. `BeginMetadataSnapshot` pins the database view before
returning; its `Export`, `ExportBackup` and blob-authority queries keep that same
view while writers continue. PostgreSQL uses a read-only `REPEATABLE READ`
transaction from the runtime pool. Closing the snapshot releases its connection
and leaves the pool open. SQLite keeps its dedicated deferred connection so a
backup does not take its writer lock.

Both streams use the existing metadata JSONL format, validators and dependency
order. The header carries the vault UUID and transactional node allocation
high-water mark, including IDs whose nodes were deleted. `ExportBackup` includes
only the retained document and artifact blob closure; uncommitted provider
staging is excluded. Full export keeps the complete logical blob catalog.
Neither stream contains physical pack placements or rebuildable search indexes.
An export validates the retained metadata before writing its header. Treat a
destination error as a failed export and discard the partial output.

Logical metadata can move between PostgreSQL and SQLite without changing the
format. Use `ImportMetadata` for a pristine SQLite Store. For PostgreSQL, use
`store.ImportPostgresMetadata(ctx, ownerPool, cfg, reader)` with
`pgschema.Config{Schema: "documents", SchemaOwner: "docbank_owner"}` and a pool
connected as that schema owner. The internal import entry point installs a
missing catalog or checks that it is current. Import requires a pristine
target and uses the storage writer transaction.
It selects the schema through `SET LOCAL search_path`; the caller's pool stays
open with its original session settings. Runtime credentials cannot perform
setup or change the vault identity, and need no additional grants.

Import restores the source vault UUID, node/version identities, allocation
high-water mark, retained processing records and canonical audit history. It
keeps the fresh target's processing incarnation, so restored consent records
cannot authorize a provider call until the operator grants consent again.
`VerifyAudit` independently replays the restored history and can compare
previously recorded evidence on either backend.

#### Rendition, email-PDF and supplied-media workers

The processing worker uses the same native Store and blob reader on PostgreSQL
and SQLite. Shared worker scenarios cover normalized builds and late waiters,
ambiguous provider outcomes and durable resume handles, staged-build recovery,
and source/consent changes before provider execution. A staged build resumes
without sending the source to its provider again.

Email-PDF scenarios run the real queue, worker and receipt/export pipeline with
an injected renderer. They check retained PDF bytes, recipe binding and archive
output. A malformed renderer result leaves the selected email body unchanged
and creates no PDF receipt; that scenario checks that rendering actually ran.
Supplied-media scenarios exercise explicit service admission and continuation,
job-derived operation state, and revocation while backfilling retained inputs.
The original-file lifecycle scenarios use the existing runtime/provider fixture.
Email-PDF and supplied-media service scenarios use the production runtimes with
injected renderers/providers. All scenarios run the real worker, Store and
consent records against managed blob files.

`make test-pg` runs `TestProcessingWorkersPostgres` alongside the Store and
backup lanes on both PostgreSQL versions. The SQLite entry points call the same shared
scenarios and keep their existing parallelism. The named scenarios define the
qualified coverage; other database-backed scenarios and checks that validate
inputs without querying the database keep their existing SQLite/unit entry points.

#### Remote recordings and selected transcript search

`TestMediaWorkflowsPostgres` runs the processing service against the native
runtime-role Store and managed blob files. It exercises remote reference
retention and replay, manual recording import, exact source-version status,
and acquisition grant and revocation receipts. Replaying a grant after
revocation preserves the receipt and leaves consent revoked. The suite uses
synthetic origins and locally supplied recordings.

Transcript reads use the selected source version and its covering rendition.
Two source versions can reference the same file and still have different
supplied inputs. Reading a supplied transcript requires a visible input binding
for that source version. Search resolves the eligible version/build pairs before
applying the lexical candidate limit, then rechecks source authority before
returning matches. Shared scenarios cover generated and supplied transcripts, pending
retries, and changes to current files, rendition heads or occurrence visibility
during search. The search engines use their native scores.

These scenarios cover manual import and local acquisition authorization.
Provider downloads and selected image-interpretation search are outside this
qualification.

#### Embedding and photo workers

`TestEmbeddingPhotoWorkersPostgres` runs the native embedding worker against
canonical PostgreSQL schemas with the same runtime grants as the Store tests.
Shared scenarios cover original-file and rendition-chunk vector publication,
consent and source fencing, replaced renditions, cancellation, recoverable
catalog/blob failures, renewed provider authorization and reconciliation after
consent changes. Published vectors and heads are retained in the real Store
and managed blob files; the embedding provider stays injected.

The embedding scenarios in this group call `EmbeddingWorker` directly.
Foreground service completion and vector-index construction have their own
native scenarios below; worker coverage alone does not qualify those paths.

Photo service scenarios use a local synthetic vision endpoint and real preview
bytes. They cover description consent and admission, preview publication,
explicit/automatic coalescing, hidden-source refusal and retry, upload limits,
face detection, detector changes, and audit refusal before provider execution.
Publication failures leave the shared worker available for other jobs. Image
embedding runtime preparation also validates the selected preview. Face embedding
and matching have their own native scenarios below. Photo similarity search and
a live provider deployment remain outside this qualification.

The existing SQLite test entry points call the same scenarios and retain their
parallelism. Unit tests with fake catalogs remain independent of PostgreSQL.
The listed scenarios establish operation coverage, not exhaustive qualification
of every worker branch or producer.

#### Vector-index publication and recovery

The Store captures current original-file, rendition-chunk and image membership,
claims a build, stages immutable index bytes, and publishes the head under the
same writer admission on both backends. A changed source or superseded claim
cannot replace the prior head. A failed publication rolls back the head and
claim changes together. Reading an active generation keeps its head and bytes
in one repeatable-read snapshot, including when a concurrent publication and
cleanup delete the old generation.

`TestVectorIndexWorkersPostgres` exercises foreground direct-file and image
embedding through `Service.Start`: completion includes a published vector index.
The native index worker also retries a failed payload read, retires indexes for
trashed sources, and leaves maintenance admission free while reading payloads.
Index reconstruction reads retained original/chunk vectors without invoking the
provider. Missing payloads produce unavailable coverage and cannot publish an
index; restoring their bytes allows reconstruction to finish.

The PostgreSQL schema includes the disposable build, lease and unavailable
coverage catalogs. The Store publishes and removes generations and updates
heads and claims. Build owners retain accepted NUL and backslash characters
through byte bindings. These
catalogs remain outside portable metadata; index reconstruction uses retained
embedding authority and bytes.

Readers acquire and release the published generation on both backends. The
lease pins its immutable bytes against cleanup until release or expiry. A head
replaced between the read snapshot and lease insertion refuses acquisition;
callers that require current membership at use time still recheck it. Reader
owners retain accepted NUL and backslash characters. Lease bookkeeping does not
advance the Store write revision or wake embedding discovery.

The Store shares opened, validated generations between semantic and photo
readers. Concurrent first reads may each open the index; later reads reuse the
opened index while acquiring their own leases and checking current membership.
A committed publication or retirement releases the replaced cache entry, while
in-flight readers can finish with their existing reference. The Store retains
at most one opened index per accessed vector space until replacement, local
retirement, or shutdown.

The source checksum cache reads a per-space membership revision in the same
repeatable-read snapshot as its members. PostgreSQL advances affected revisions
in Go, in the transaction that changes an embedding or rendition head, a node's
current version or trash state, matching preview evidence, or a photo's display
and visibility. Deletion captures the affected spaces before removing their
last heads. Failed writes roll back the membership revisions too. Identical
publication, an unchanged photo display, and writes to another vector space
reuse the warm cache. A reader holding an older snapshot cannot replace a newer
cached checksum. Indexes that hold faces skip the cache, because a face edit
can change membership without advancing the revision. These revisions are local
derived state, outside portable metadata; a fresh Store starts with an empty cache.

SQLite keeps its released membership triggers and receives no additional
maintenance queries. The shared reader scenarios cover native original/chunk
and image membership changes, leases, cleanup, warm-cache reuse and snapshots.
Face members are covered by the processing suite through native face publication,
index reconstruction and ranked people selection.
Public PostgreSQL vault opening remains separate.

#### Face embeddings and matching

Native PostgreSQL face workers use the same preview preparation, provider
consent and source checks as SQLite. Face input generations keep exact face
boxes and preview evidence. Source exclusion, trashing or replacement before
preparation or during a provider call prevents stale publication. Missing
preview bytes leave healthy photos eligible, and unmatched inference rows do
not keep the job pending.

Face vector-index capture and people ranking use these published generations.
The index preserves ranking and continuation values; a newly named photo can
contribute through its retained vector payload before the next index rebuild.
People are ranked before paging, including namesakes. Hidden-photo scope
constrains ranking and suggested groups. Rejecting one person does not suppress
unrelated matches. An unavailable payload does not prevent healthy groups from
being published.

`TestFaceWorkersPostgres` shares the existing SQLite scenarios against the
canonical runtime-role fixture and synthetic local provider. It exercises
worker scans, index reconstruction, ranked reads and suggestion rebuilds,
including changes during a bounded grouping pass and concurrent imports.
Timed backfill scheduling and SQLite-file reopen checks remain in their
existing tests. Public PostgreSQL vault opening is separate.

#### Semantic results and similar documents

The internal PostgreSQL Store resolves neighbors from a published vector index
into current original-file, rendition-chunk and image documents. It uses the
same candidate reducer, score order, result bounds and duplicate rules as
SQLite. Ordinary semantic search keeps separate documents with identical
content, including documents sharing one chunk vector row. A result page can
resume inside that row while excluding documents already returned. Similar-document search excludes its source and groups eligible copies,
counting copies beyond the returned page.

Tag, base MIME type, directory, modification-time, exact-version and
source-presence filters apply before the candidate limit and vector scoring.
Coverage counts, membership checks, evidence and result paths share a
repeatable-read snapshot. The final evidence check rejects stale heads or
changed source manifests and refreshes paths without changing result order.
Original-file excerpts preserve SQLite's rune limit and NUL boundary. Chunk
results retain the exact evidence identity for the existing retrieval reader.

PostgreSQL uses native JSON array expansion and byte-valued input identities.
SQLite keeps its forced join order and indexed vector-set and blob lookups;
there is no SQL rewriting layer or additional source scan on its warm read path.
The shared scenarios cover filtered results, duplicate groups, coverage,
acquisition, bounded excerpts and final evidence checks. A PostgreSQL scenario
commits a trash operation between reads and verifies that the in-flight result
keeps its original snapshot while the next request rejects the stale index.

The processing lane exercises semantic search and similar-document search
through the real service, index worker and retrieval code. Retained chunk
vectors remain searchable after provider consent is revoked; moving the
provider endpoint does not re-embed documents. This qualifies document semantic
search with the listed filters. PDF fact filters and photo query compilation
remain separate; face-index capture and ranked people selection are covered by
the face scenarios above. No public PostgreSQL vault opener is exposed by this
internal qualification.

#### Document lexical and hybrid search

The internal PostgreSQL Store searches live filenames and current searchable
text. `SearchPageWithOptions` keeps filename matches ahead of content matches;
`SearchExplainedLexicalCandidates` also supports content-first retrieval. Both
use the existing candidate merger, scope predicates, path resolution and
retained-evidence checks. Hybrid retrieval combines these lexical candidates
with the published vector index through the existing processing and retrieval
services.

PostgreSQL uses Kit's `search/postgres.BuildLexical` with its native `simple`
text-search configuration. The shared analyzer retains stop-word decisions,
English word forms, phrases and typed prefixes. The schema's `lexical_text`
function prepares both indexed text and queries. It calls `match_text`, which
holds Kit's pasted `search/postgres.FoldBody` output, to remove case and accent
differences, then replaces punctuation with spaces.
Filenames such as `invoice.pdf` remain searchable by `invoice`. Native
tokenization and relevance scores differ from SQLite FTS5; ranks are not
portable between engines. Equal native scores use byte-ordered names and node
IDs.

GIN indexes cover names, extracted text and immutable rendition
segments. Generated `search_vector` columns cache the parsed tokens so reads
rank stored vectors rather than rebuilding them. Byte-stored text keeps every
original byte, including NUL. Native
writes and metadata imports also fill a derived `search_text` column, replacing
NUL with a space only there. They add no database round trip. Fixture copying
rebuilds that same projection; exports keep their existing bytes.

On SQLite, triggers fold text with `docbank_match_text_v1`, which calls `Fold`,
before indexing it. The query builders fold search terms the same way. Excerpts
come from the original text, so they keep its case and accents. PostgreSQL keeps
a preview that already marks a word as typed or folded, so a multi-word or phrase
query may preview a passage without the words that differ by accents.

Both databases store folded text in their indexes. If a dependency update
changes what `Fold` returns, `TestMatchRuleIsUnchangedSinceIndexesWereBuilt`
fails. Add a schema version for SQLite and a PostgreSQL migration that pastes
the new `FoldBody` output and rebuilds the indexes, then record the new hash in
the test.

PostgreSQL limits a token vector to 1 MiB. The schema's `lexical_vector` function
omits vectors that exceed the server's limit instead of aborting a text write,
publication or restore. Original text remains readable and exportable, and
filename matches still work. That text contributes no lexical content matches;
SQLite retains its existing behavior. This follows msgvault's separation of
stored evidence from a best-effort native search index. The exception-handling
generator runs only during writes; reads of the stored vectors remain eligible
for parallel query. PostgreSQL's [parallel-safety rules](https://www.postgresql.org/docs/16/parallel-safety.html)
require exception-handling functions to be parallel-unsafe.

Content reads pin a lexical generation inside a read-only `REPEATABLE READ`
transaction. Segment membership, current rendition heads, result evidence and
paths share that snapshot. PostgreSQL first ranks lightweight candidate rows.
The shared Go collector removes duplicate documents and applies the result
limit before a second query builds excerpts for the selected index row IDs.
That query uses the same snapshot, so a replacement cannot change the selected
text between ranking and excerpt reads. Filters apply before result bounds,
including exact version sets, directories, MIME types, tags and modification
times. Queryless filter pages and text-coverage counts also use the native
backend.

The `lexical-search` backend suite exercises these reads on both engines,
including concurrent publication, empty and replaced content, truncation and
text coverage. PostgreSQL plan checks use populated tables without disabling
sequential scans. The processing suite runs hybrid retrieval with a real
embedding publication and vector index. The remote recording suite above covers
selected transcript retrieval. The PDF fact contract below covers filter-only,
filename and document-body search. Photo retrieval and
selected image-interpretation search have separate qualification boundaries.
Public PostgreSQL vault opening remains separate.

#### Structured photo browsing and selection

The `photo-browse` suite exercises native photo pages on SQLite and PostgreSQL.
A page reads its count, matching live display files, facet groups, previews and
quality from one snapshot. Continuation cursors keep the first total and seek
within live order. PostgreSQL compares byte-stored camera, lens and location
values without decoding them as text. Media-type sort keys use the same
character limit and NUL boundary as SQLite.

Burst pages keep connected groups together and recheck the cursor's grouping
boundary. The same population selects album members, exact photo export
members and reject candidates. Moving rejects rechecks flags, member revisions
and XMP sidecar settlement under writer admission.

SQLite retains the indexed join order for browsing, burst probes and XMP
receipts. PostgreSQL uses its normal join planner. This suite covers structured
filters and orders, including media family for live asset members. Lexical and
semantic photo retrieval and PDF facts have separate qualification boundaries.
The structured photo workspace suite below covers frozen membership.

#### Frozen photo workspaces and saved runs

The `photo-snapshots` suite exercises structured photo workspaces on SQLite and
PostgreSQL. A snapshot freezes membership, order, version and display evidence.
Reading current display rows preserves that order and checks that each requested
member is still in the Library. Creating an album from the snapshot keeps the
frozen order.

A saved run rechecks the definition, its dependencies and every frozen photo
inside writer admission before it inserts a receipt. The receipt records the
previous committed run and the change in membership. Runtime access to receipts
is append-only. The calendar's capture-day facet uses the same photo membership
and excludes photos outside the Library. Ranked photo workspaces have a separate
qualification boundary.

#### Document query snapshots

The Store freezes document query results and their facets in one read snapshot
on SQLite and PostgreSQL. The rows include the exact versions, tags,
operational collections and processing coverage visible at that point. A facet
recomputes its population when its own root filter is selected. Nested saved
queries keep their filters. The duplicates facet counts matching documents with
peers anywhere in the current vault.

The `document-snapshots` contracts cover these rows, saved-run comparison
receipts, structured selection, filename and body terms, phrase and prefix
matching, and people-role filters and facets. Text search reads either indexed
extractions or the current rendition generation. People filters keep
incomplete attribution distinct from a known absence. NEAR uses SQLite.

Media-family filters use the current version's declared MIME type. A missing or
generic declaration falls back to the live filename. A malformed declaration
counts as unknown. PostgreSQL saves the shared Go classifier's MIME decision
with each version and uses the shared extension catalog for fallback. Renaming
a file updates fallback results immediately. Logical restore rebuilds the MIME
decision from the original bytes, and exports retain their existing format.

#### PDF fact filters

Document snapshots, saved runs and lexical search filter on recorded PDF facts
for the current original. Count bounds compare integers, permission names match
exactly, and a boolean comparison requires a recorded value. A missing fact
fails a positive comparison and can match its negation.

PostgreSQL derives the search fields when it publishes validated source evidence
and when it restores a catalog. Permissions use hex-encoded bytes for exact
matching, including zero bytes. The projection stays with its immutable source
generation. A query reads it through the active metadata head for the current
version. Retained source evidence, its checksum and the export format keep their
original bytes. SQLite continues to read the facts from validated source evidence.

#### Term reports

Both Store backends capture term matches, exact document versions and date
evidence in a single read snapshot. A report scoped to a collection records
its source evidence and excludes supplied evidence marked as embedded
regardless of prefix casing. Attachment families follow current parent and
child versions in both directions, including through a parent outside the
selection. The frozen report keeps its evidence when documents change.

The report worker can prepare reports from retained native text and selected
renditions. Selection refresh reads current identities and paths together.
The Store retains the latest 100 history receipts. Catalog export and
import preserve the reusable requests and receipts.

#### Backup capture and physical recovery

The internal backup pipeline captures PostgreSQL metadata and managed blob
bytes into the existing backup repository. It retains the existing repository ownership and caller-owned
mutation freeze and maintenance fence, with the same streaming content and
placement artifact as SQLite capture. The metadata snapshot stays on one repeatable-read transaction
while content capture reads loose or packed bytes through catalog authority.
Catalog-presence checks use PostgreSQL's catalog lookup; SQLite retains its
historical optional-table handling.

The existing restore pipeline recovers these snapshots into SQLite. It verifies
content before publishing the destination and reconstructs fresh primary pack
ownership. Vault, node, version and audit identities survive recovery; source
installation authority does not. Source PostgreSQL metadata and blob files are
not needed once capture finishes. Missing source content fails capture without
publishing a snapshot.

The internal PostgreSQL target accepts the same portable snapshots from either
backend. It installs verified packed and loose files in a fresh directory,
commits their physical authority with the imported metadata, and rebuilds
derived indexes through the runtime role. The
[backup architecture](../architecture/backup.md#restoring-into-postgresql)
describes the directory and schema publication boundary and retry rules.

`make test-pg` runs the backup application scenarios alongside the Store lane on
both PostgreSQL versions. The shared scenarios verify loose and packed byte readback,
photo state after source loss, and complete audited incremental history. The
PostgreSQL source-loss scenario removes both the schema and source files before
restoring. The ordinary SQLite suite runs the same recovery scenarios.

#### String storage across backends

Accepted strings keep every UTF-8 byte, including U+0000. PostgreSQL `TEXT`
cannot hold U+0000. Store unrestricted strings and their references as `BYTEA`
there, and keep SQLite's released `TEXT` columns. The metadata codec marks
these fields with `db:"column,bytes"`. Native statements bind bytes explicitly;
shared readers scan them back into Go strings. Wire values, provenance
identities, metadata exports, canonical receipts and audit bytes stay unchanged.

Choose storage from the owning validator, not a column's name. An `id` may be
an opaque caller value. These groups describe the boundary:

| Values | Storage rule and owner |
| --- | --- |
| UUIDs, digests, timestamps, closed vocabulary | Keep text when the owning format or vocabulary check excludes NUL. Empty optional values keep their existing nullability. |
| Node names, tags, saved-query names/descriptions, push references, authored photo text, photo suggestions | Keep text. Their name, control-character, path or XML validators already exclude NUL. |
| Provenance, media and mailbox identities, owners and source references | Use bytes. Bounded UTF-8 validation does not forbid NUL. Matching references and cursor parameters use the same bytes. |
| Person names, identity and attribution evidence IDs, retained labels, notes, extracted text and technical photo strings | Use bytes, including derived name folds and copied labels. Rebuilding a projection keeps the original evidence. |
| Snapshot occurrence/family keys, display names, representation roles and media types; package labels, volume names and declared roots | Use bytes. Snapshot and package validators enforce relationships and bounds without restricting these strings to ASCII. |
| Processing subjects/scopes, worker owners, trust boundaries, provider operation IDs, rendition artifact/unit/segment keys and retention-root names | Use bytes. Format-constrained build IDs and resume handles remain text. |
| Embedding descriptor labels and retained vector/input keys | Use bytes. Vector-space fingerprints and fixed metric/encoding names remain text. |
| Content MIME strings and preview failure details | Use bytes. MIME strings returned to callers and compared for exact identity retain their full value. SQL worker predicates keep SQLite's ASCII MIME matching, including its substring behavior around NUL. |
| Document-event source keys, raw date/zone text, evidence references, actor names/addresses and primary reasons | Use bytes for native event publication. Logical transfer omits these rebuildable event projections. |
| Local physical placement and transient execution state | Follow their owning storage or worker contract. Logical transfer does not copy physical placements or revive process authority. |

`backendByteStringColumns` records intentional type differences for the installed
schema check and fixture copier. It is test-only. Production uses the existing
Store, explicit query bindings and metadata codec; it does not inspect a column
registry or rewrite SQL at runtime.

Optional byte filters use a separate boolean presence parameter. Comparing a
parameter with `''` can make PostgreSQL infer text before a later byte
comparison. Bind every cursor component to its column's storage type, including
values inside tuple comparisons.

Source classification inspects the nine-byte `embedded:` prefix
case-insensitively. Indexed source lookups and cursors compare raw bytes.
Person-name ordering compares folded-name bytes. NUL-free names use the
PostgreSQL Unicode word-prefix regexp, with `match_text` applied to the name and
the prefix. A prefix that starts with a Chinese, Japanese, or Korean letter
matches anywhere in the name. NUL-bearing names or prefixes use exact
byte occurrences and the preceding Unicode rune, without filtering a bounded
page after reading it. SQLite also matches names holding NUL by their exact
letters. Recent-name exclusions use a native `bytea[]` parameter.

A `person:` filter looks for the exact case-folded name first. If nobody has it,
the filter compares whole names after `match_text` on PostgreSQL or
`docbank_match_text_v1` on SQLite. A name containing NUL matches only exactly.

#### Querying opaque JSON

When a lookup needs no indexed SQL fields, decode only its reference fields in
Go. Email-publication removal streams export attachment references this way and
stops at the first retaining export. Unrelated fields cannot prevent removal;
the original export bytes stay unchanged.

A valid JSON receipt can contain an escaped NUL in a field unrelated to a
lookup. PostgreSQL's JSONB operators decode strings throughout that receipt and
reject it. Keep the complete JSON evidence unchanged and derive only the fields
SQL needs in Go, within the same native write transaction. Import and fixture
copying rebuild those fields from the evidence:

| Evidence | PostgreSQL query fields |
| --- | --- |
| Photo receipts | `face_version_id` and `query_json` hold structural file/version/node references, representative ranks and XMP token/outside-source lookup data. The existing partial indexes use those fields. Readers decode the complete receipt in Go. |
| Mailbox jobs | `query_json` holds the start time, collection ID and referenced tag IDs used for paging, collection export and tag retention. |
| Processing profiles | `embedding_bindings_json` holds only binding names, input kinds and descriptor fingerprints used by embedding admission and processing target discovery. |
| Saved queries | `photo_scope` records whether the validated query explicitly selects only photos/videos. Listing reads it without parsing the full search text in SQL. |
| Snapshot members | `source_collection_ids_json` holds source-collection UUIDs for the Bates custodian lookup, independent of frozen names and fields. |
| Received-package receipts | `query_json` holds gap and retained-representation references used by progress and cleanup. Unrelated envelope fields do not affect those references. |
| Media operations and inputs | Existing receipt source-version/state columns and the quoted input identity support replay, reads and revocation. |

Unrestricted values inside a query projection use JSON's standard byte-slice
encoding; SQL decodes them to bytes for comparison or return. These projections
are excluded from logical exports and have no authority independent of the
original receipt. Native writes populate them in the existing insert/update;
they add no database round trip. SQLite keeps its receipt expressions and
indexes. Batched media-version requests hex-encode opaque keys only in the
PostgreSQL query parameter, and SQL compares decoded bytes against indexed
columns. No stored or exported identity acquires an escaping format.

#### Mailbox import and collection export

The internal mailbox service uses the same worker and archive parser with either
metadata backend. The PostgreSQL lane stores actual upload chunks, verifies them
before sealing, and imports MBOX and ZIP messages into the native Store. The
worker can continue from retained message and entry offsets. Identical messages
keep separate occurrence receipts, even when their bytes match.

Cancelling a pending occurrence clears its claim before publication. The shared
test resumes the job under a fresh claim before the old worker attempts to
publish. The old worker leaves the running job and its pending occurrence
intact, and the new worker publishes the occurrence once. The shared tests also
cover corrupt ZIP contents, a partial import after a malformed entry, and the
worker moving to the next job after recording a failure.

Completed mailbox collections feed the existing stored-original ZIP worker.
The shared lifecycle test creates the collection by uploading and importing a
real synthetic MBOX, then compares each downloaded original to its retained
receipt. SQLite continues to cover clock-driven watcher behavior and database
file contention in its existing tests.

PostgreSQL foreign keys that normally check immediately allow explicit deferral.
Logical import and collection snapshot sealing, including received packages,
defer those keys until validation or commit. Other writes retain their existing
check timing. The complete import stream is validated before commit, including
foreign keys and audit replay. Interrupted streams or failed SQL roll back the
logical rows, identity and node allocator.
A failed first import can leave the pristine schema created by `Setup`; retry
against that same target. Never overwrite or recreate a retained destination.

SQLite rebuilds its extracted-text FTS projection after all records are loaded.
PostgreSQL restores its retained lexical rows and rebuilds photo timelines, XMP
export work and candidate-to-face membership in the import transaction. Photo
rebuilding reads bounded pages. Hidden-photo failure records keep their IDs and
their next insertion position without relaxing the runtime identity column.

This is logical recovery. Before publishing a restored vault, restore and verify
all blob bytes and physical pack authority separately. A metadata stream alone
cannot recover those bytes. See the [physical restore contract](../architecture/backup.md#restoring-into-postgresql).

The `metadata-export` and `metadata-import` contracts cover pinned snapshots,
native audited transfer, retained-catalog round trips, backup blob selection,
failed streams and destinations, late database failures, runtime refusal and
fresh processing consent. Metadata-transfer tests populate every custom import
hook with native records and assert expected derived rows exist before comparing
backend projections; equality between empty lists does not qualify recovery.
PostgreSQL imports are read through the runtime role and exported back through
the existing SQLite importer. Retained fixtures qualify the transfer, not their
producers. Runtime SELECT grants cover export; import uses the separate
schema-owner credentials.

#### PostgreSQL reference implementations

Start with AgentsView's [backend parity rules][av-storage], shared
[`readbase.Catalog`][av-catalog], and [`QueryDialect`][av-dialect]. They show how
to share operation semantics while keeping SQL syntax and typed loaders with
the backend. Then compare msgvault's native archive and Kata's lifecycle code.
The references below identify concrete implementations to reuse as patterns;
their `internal` packages are not importable shared libraries.

| Reference | Shared contract | Deliberate difference |
| --- | --- | --- |
| AgentsView [catalog adapter][av-pg-catalog] and [query dialect][av-dialect] | Shared filtering, pagination and result assembly; explicit backend SQL and typed scanning | Docbank is an authoritative vault, not a disposable mirror. Keep its existing `Store` and mutation helpers; no replica registry or second implementation of audit and publication |
| AgentsView [pool opening][av-connect] and [hosted validation][av-hosted] | Configure every pooled connection, validate effective schema at opening, and account for connection reuse | Its tenant/RLS schema is a separate design, not Docbank's permission model. Do not copy its CHECK constraints, tenant tables or triggers |
| [msgvault embedded archive][mv-archive] | pgx through `database/sql`; separate setup and validation-only opening; `current_schema()` check | Docbank serializes setup itself and requires a dedicated schema; it does not copy ambient-schema defaults or msgvault's migration ledger |
| [Kata PostgreSQL operations][kata-operations] | `Schema`/`SchemaOwner` naming, owner/runtime role separation, transaction advisory lock | Embedded setup uses a caller-owned pool and migrates numbered schemas. Runtime opening uses a separate login and validates the installed migration history. |
| [Kata numbered migrations][kata-migrations] and [sequence export][kata-sequences] | Canonical fresh DDL, immutable forward SQL, atomic version stamps, and preservation of allocated IDs through transfer | Version history belongs to Docbank; its audit format requires a transactional node counter rather than a native identity sequence |
| AgentsView [behavior parity][av-parity] and [pool tests][av-pool-tests]; msgvault and Kata PostgreSQL lanes | Exercise real backends and their public operations, including errors, filtering and reused connections | Keep Docbank's canonical setup fixture, separate runtime role, PostgreSQL 16/18 lanes and both SQLite builds; no new fixture schema or per-test container |

Keep validation, result bounds, ordering and domain error meanings in the
existing operation owner. Use shared SQL where it already works. Add a narrow
backend-specific operation only for a demonstrated difference, such as a
sequence query or typed SQLSTATE classification; msgvault's
[`Dialect`][mv-dialect] separates these concerns. Do not rewrite SQL with a new
general-purpose placeholder parser or copy the entire dialect interface.

AgentsView's [curation retries][av-retries] and Kata's
[transaction helper][kata-transactions] retry complete SQL transactions whose
effects roll back together. This is not permission to retry Docbank mutation
callbacks: filesystem publication and external work do not roll back with SQL.
Keep the transaction and publication contract below. Multi-statement reads
that need one view of data require an explicit snapshot, not the server's
default isolation level.

Use the existing Kit `search/sqlquery`, `search/postgres`, `search/lexical`,
`search/hybrid` and `vector` packages before adding search machinery. Their
presence does not establish Docbank search parity: retained-version eligibility,
rendition selection, counts and cursors still belong to Docbank. Keep relevance
differences explicit; do not promise identical FTS5 and PostgreSQL scores.

[av-storage]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/docs/agents/storage.md#backend-parity
[av-catalog]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/readbase/catalog.go
[av-dialect]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/db/query_dialect.go
[av-pg-catalog]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/postgres/catalog.go
[av-connect]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/postgres/connect.go
[av-hosted]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/postgres/hosted_tenant.go
[av-parity]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/postgres/search_content_parity_pg_test.go
[av-pool-tests]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/postgres/hosted_tenant_pgtest_test.go
[av-retries]: https://github.com/kenn-io/agentsview/blob/666b82857ec5458590396cca83401ad96fdf063b/internal/postgres/curation_retry.go
[mv-archive]: https://github.com/kenn-io/msgvault/blob/0700dc36231fa7e02e56269141eaed0665e69742/pkg/archive/archive.go
[mv-dialect]: https://github.com/kenn-io/msgvault/blob/0700dc36231fa7e02e56269141eaed0665e69742/internal/store/dialect.go
[kata-operations]: https://github.com/kenn-io/kata/blob/0d49cbca0aaec5e09f5ff8edeac374966181f630/docs/operations/postgres.md
[kata-migrations]: https://github.com/kenn-io/kata/blob/0d49cbca0aaec5e09f5ff8edeac374966181f630/docs/development/postgres-migrations.md
[kata-sequences]: https://github.com/kenn-io/kata/blob/0d49cbca0aaec5e09f5ff8edeac374966181f630/internal/db/pgstore/export.go
[kata-transactions]: https://github.com/kenn-io/kata/blob/0d49cbca0aaec5e09f5ff8edeac374966181f630/internal/db/pgstore/transaction.go

#### Storage transactions and checksum recording

The internal PostgreSQL store serializes storage mutations with a
transaction-scoped advisory lock, following Kata's lock pattern. Its key is
derived from `docbank:storage:` and the configured schema; PostgreSQL keeps
these locks within one database. Different vault schemas can write independently.
The pool's pinned search path and the store's schema binding must agree.

`withStorageTx` explicitly uses `READ COMMITTED` on PostgreSQL and acquires the
writer lock before calling the mutation. Protected rows are read in later
statements, so a writer admitted after another commits sees that commit even
when the server defaults to repeatable read. SQLite keeps its immediate
transaction on the single-connection writer pool. This serializes metadata
changes; it does not replace the exclusive vault and blob-root ownership.

Cancellation reaches connection acquisition, `BEGIN`, and the PostgreSQL lock
wait. After the cancellation handoff from `BEGIN`, the store owns rollback and
its errors. If cancellation races a successful `BEGIN`, `database/sql` can
start its own rollback first. The store then receives `sql.ErrTxDone` without
that rollback's error. Closing the dedicated connection still waits for the
rollback to finish before the store returns cancellation. Callback and commit
failures propagate to the caller; the store never retries a mutation callback.

Subscriber notifications follow successful commit only. PostgreSQL
conservatively signals every storage commit; SQLite's temporary capture
triggers narrow that signal to changes in tables Photos reads. Unread signals
still coalesce.

`RecordVerifiedBlobChecksum` and `BlobChecksums` use shared SQL on both backends.
Recording requires an existing blob, accepts an identical checksum again, and
rejects a conflicting checksum without changing the retained value. The runtime
role needs only `SELECT` and `INSERT` on `blob_checksums`. SHA-256 remains the
blob identity; MD5 is auxiliary metadata. This qualifies checksum recording and
readback. Native document writes also record physical receipts as described
below. Checksum backfill remains unqualified.

!!! info "Planned"

    Photos checkout writes currently rely on SQLite's single-connection writer
    pool. Their PostgreSQL implementation must use `withStorageTx` for every
    metadata write. Publication intent must commit before the filesystem copy;
    recording its result or clearing an unused intent needs a separate
    transaction that survives request cancellation. A database transaction
    must not span the filesystem publication callback.

#### Catalog maintenance during writes

Shared Go operations own document mutations on both backends. PostgreSQL's
`document_maintenance.go` performs their related catalog changes inside the
same SQL transaction. Released SQLite triggers remain the only owner of those
effects on SQLite. Subscriber notifications occur only after commit.

For qualified document writes, insertion of a version clears rendition staging
and pending derivative collection for its blob. Photo enrollment and content
changes recompute source claims and the timeline immediately; merely leaving
rows in a pending queue would not match SQLite. Revision, name and parent
changes refresh photo export work, including both ends of an unowned sibling
sidecar move. Reintroducing a blob updates summaries of surviving pack mappings
and removes its old primary mapping when a new loose receipt replaces it.

Permanent version deletion advances people-binding and event-publication epochs
before their owning rows disappear through cascades. Pruning refreshes the
surviving photo's source claims, timeline and export work after deletion. Trash
emptying collects affected photo identities before removing memberships and
receipts, repairs the surviving assets, and refreshes paired sidecar work after
node deletion. These effects share the deletion transaction; a failure retains
the original versions, jobs, receipts, epochs and node revisions.

`make backend-coverage` reports the recorded SQLite catalog effects,
their PostgreSQL owners and their remaining boundaries. Audit enrollment already
queues affected photos through `queueAuditPhotosTx`. Logical import requires a
pristine target, so it never deletes retained authority or memberships. Candidate
insertion writes its face projection in the same transaction; import rebuilds
that projection after loading the evidence. No supported writer replaces
candidate evidence or source heads during recovery.
Search still has unported effects; retained tables do not establish search support.

For each remaining port, capture affected identities before cascades remove the
rows that identify them. Validate values and immutable-record rules in the Go
write path, including imports and restores, and verify commit and rollback
through the native operation. PostgreSQL does not use maintenance triggers.

Preserve released SQLite schemas and their triggers. Replace each trigger
through the supported SQLite layout cutover only when its Go owner is present.
Do not run both owners for an effect such as advancing a binding epoch.
Engine-specific index maintenance, such as SQLite FTS5, remains part of that
engine's search implementation.

#### Native document writes

Directory creation (including exact paths and recursive creation), file creation,
content confirmation, replacement, revert, and rename/move use the existing
Store operations on both engines. They preserve revisions, immutable version
history, exact physical receipts and audit records. PostgreSQL unique violations
map to the same domain errors as SQLite. A rejected creation rolls back the node
counter, blob publication and every related catalog change together.

Creating a supported text version records extraction eligibility and work without
bypassing derivative-purge suppression. This qualifies scheduling, not extraction
workers or PostgreSQL search. Creating a photo enrolls its singleton asset under
the existing policy; active audit authority still disables automatic enrollment.
Changing current bytes refreshes retained provenance and technical date
projections, while reverting selects the retained version's bytes only if the
physical catalog still authorizes them.

The operation tests use canonical setup and the runtime grants above. They
create and change ordinary and audited documents, reject conflicting writes,
and validate the complete resulting metadata and audit chain. Photo maintenance
is compared with the released SQLite triggers using retained provenance,
technical metadata and sidecar receipts. Physical cases cover compressed
receipts, missing authority and dead pack mappings surviving logical collection.
These are internal Store capabilities; they do not expose a public PostgreSQL
vault or qualify the remaining storage and recovery lifecycle.

#### Source metadata and document events

Publishing source metadata atomically records immutable evidence, its photo
technical projection, and the selected generation. Replaying an extractor's
identical evidence selects that recorded generation; conflicting bytes fail.
A changed head invalidates event and people projections for every retained
version of the source bytes. Republishing the unchanged head does not dirty
those versions again.

PostgreSQL refreshes the affected photo timelines and export queue in that same
transaction. It visits each photo and asset once even when retained versions
share the source bytes. Rebuilding technical projections from retained evidence
refreshes affected photos after the full replacement. SQLite retains its
existing triggers, including FTS maintenance; PostgreSQL search remains
unqualified.

Document-event publication captures source and provenance evidence, then checks
its digest, recipe, epoch and dirty revision under the writer lock. A stale
result cannot become a head or a terminal attempt. Generation bytes, events,
actors and primary selections are inserted and retained together. Head
selection and terminal-attempt recording share the same
transaction. Replaying the current publication preserves its epoch; failed
writes retain the previous evidence and progress.

Coverage, missing-work pages, metadata views and event evidence use repeatable-read
snapshots when several queries assemble one result. Coverage uses the indexed
event and primary-selection rows instead of expanding canonical JSON. Canonical
source payloads remain bytes on both engines, including when checking size and
corruption. Rebuild requests atomically advance the input epoch and record an
idempotent receipt; refresh counts only current terminal attempts, and completed
receipts remain immutable.

#### Rendition jobs and publication

Original-file rendition jobs run through the same Store operations on both
backends. Consent grants bind the exact profile, disclosure, input classes and
retained artifacts to the current processing incarnation. Revocations append a
new fence. A new grant cannot replace the authorization used by an earlier
provider call; publication rechecks that authorization inside its writer
transaction. The Store appends grants and revocations and preserves their
history. Logical import retains a fresh processing incarnation,
so restored grants remain historical.

Jobs share a build only when source bytes, execution identity and captured output
policy agree. Each version/profile waiter keeps its own consent. Claims,
renewals, scheduled retries and resumable provider handles keep the existing
lease and fencing rules. An expired provider call without a durable handle
requires operator resolution. Worker error classification recognizes PostgreSQL
serialization failures, deadlocks and lock unavailability. It also retries
pgx-confirmed safe connection failures before commit, so a disconnected claim
can resume on a fresh connection. A lost commit response remains fatal unless
PostgreSQL explicitly reports an aborted transaction. Reusing a staged
build or restoring a superseded head does not repeat provider work.

The Store preserves retained builds, artifacts, evidence units and text
segments. Cleanup removes expired evidence. Job staging creates retention roots in the same
transaction. Publication validates the source, retained policy, consent and
complete lexical manifest, then moves rendition and lexical heads together.
The final lexical generation is staged in that publication transaction, so a
concurrent text extraction or rendition cannot invalidate its manifest before
the head flip. Retained staged builds resume publication against current heads.
A failed replacement leaves the old heads and waiting job intact. Successful
replacement removes stale chunk-embedding heads and failures, and collects
superseded lexical generations only when no root or reader still needs them.
A completed job's record of the generation it published does not keep that
generation; collection clears the record. Each head flip collects at most 64
generations, so an existing backlog drains over later publications.

Lexical generations share an append-only stream of build membership. Each
generation names the ordinals up to its fixed cutoff. Collection trims only the
stream tail above every remaining generation's cutoff. The stored chain digest
is vault-local; metadata export computes portable digests from the generation's
members.

Rendition jobs, email bodies and package-supplied text all publish by
appending their build to the current head's stream inside the publication
transaction. A complete generation on a new stream is staged only when no head
exists or another generation already extends the head's stream. When the new
generation extends the head, publication validates only the builds after the
head's cutoff and rejects any current rendition head sitting past the new
cutoff on that stream; existing heads are already covered because every
publication, restore, and purge leaves each current head inside the active
generation. Any other generation is validated in full, which reads every
segment it serves.

Build reads, active rendition views and exact text resolution use repeatable-read
snapshots. A purge committed during a read affects the next request. PostgreSQL
stores the relational lexical projection and manifests; SQLite additionally
maintains FTS through its existing triggers. PostgreSQL ranked search is not
qualified by publication tests.

The `renditions` backend suite covers this native lifecycle, including provider
resume, revocation, lease theft, staged-build reuse, failed publication and
concurrent purge. It does not qualify photo-description or face-detection jobs,
media producers, extraction workers, or public PostgreSQL vault opening.
The email and page suites below qualify their own native producers.

#### Plain-text extraction and publication

The shared Store discovers selected text versions, deduplicates queued blobs,
returns bounded ready batches, and defers retryable work behind ready items.
Terminal failures retire their queue entry. Startup seeding queues missing or
older results and retries failures from the old UTF-8-only check. It skips
other terminal failures and purge-suppressed versions.

`RecordExtraction` keeps the extractor version, exact UTF-8 text, attempt count
and outcome together. It rejects version downgrades and same-version failures
that would overwrite a success. The existing `MigrateLegacyPlainText` operation
publishes retained plain-text results as immutable rendition builds and version
attachments, with a complete lexical generation in the same transaction. Once a
lexical head exists, `RecordExtraction` publishes only the affected blob's results
inside its writer transaction. The result cache and publication commit together;
a failure rolls both back and leaves the existing work queued for retry.
Identical results reuse existing immutable records. Changed same-version text
replaces the serving head and retires the queue entry. Processing changes identify
newly served live versions and changed results.

Purge suppression applies both to late worker results and subsequent startup
seeding. A shared blob can still serve an unsuppressed version. PostgreSQL uses
an identity column for the extraction cache's local row ID; it is not a document
or audit identity. Document IDs continue to use the transactional counter.

The `text-extraction` backend suite exercises these operations through native
writes, including terminal outcomes, scheduling, exact Unicode and empty text,
replay, same-version replacements, purge scopes and atomic rollback. PostgreSQL
indexes lexical generation membership by build ID for publication cleanup,
matching SQLite. SQLite alone
maintains its legacy FTS5 cache. PostgreSQL maintains a separate search-text
projection in those same writes. See [document lexical and hybrid search](#document-lexical-and-hybrid-search)
for its query and indexing contract. Public vault opening remains separate.

#### Document embedding jobs and publication

Original-file and rendition-chunk embeddings use the same Store operations on
both backends. Jobs retain their exact consent grant, processing incarnation and
revocation fence. Replacement consent creates a successor job; it cannot adopt
an earlier job or its provider calls. Claims exclude live leases, renew under
the same epoch, and preserve retry counts when another worker resumes them.
Reconciliation checks current source and rendition authority, purge suppression,
executable providers and current consent before scheduling retained inputs.

Image, face, and opted-in original-file MP4 discovery share a bounded
profile/version scan. Discovery uses a separate consent class
(`original_file_automatic`) scoped per binding and shares the same direct-file
generation ID as explicit builds. Automatic generations record
`automatic_watch` as their admission origin, while explicit builds record an
`embedding_explicit_requests` row so restore recovery skips automatic-only
generations until discovery is re-enabled. Admission and provider egress recheck
current visible, included display membership, and the direct-file worker
inspects and seals the MP4 bytes. Because automatic and explicit jobs share one
generation ID, publishing either job satisfies the other.

Vector spaces, input generations, vector sets and their ordered row manifests
are immutable. Vector values and rendered inputs stay in blob artifacts; the
database retains their checksums, references and bounded projections. The
Store reuses existing authority on exact replay and rejects a conflicting record.
Publication advances the serving head and completes the job in one writer
transaction. Failed staging retains no partial set, and failed completion
leaves the previous serving state and live claim unchanged. Purge and source
replacement fence older attempts, including failures arriving after publication.

Processing coverage uses one repeatable-read snapshot for source visibility,
rendition and embedding heads, and pending replacements. It shares current-head
eligibility with semantic retrieval. A replacement can be rebuilding while its
previous complete generation remains available. These metadata counts do not
establish that a vector search index is built or that its payloads are readable.

The `embeddings` backend suite covers native document jobs, artifact publication,
consent, leases, reconciliation, cleanup and coverage. The `visual-evidence`
suite also qualifies native image-input preparation and its publication chain.
Vector index construction, ranked retrieval and public PostgreSQL vault opening
remain unqualified.

#### Email and rendered-page publication

MIME inventory publication retains decoded artifacts, shares a generation across
identical source bytes, and selects an exact version's inventory in one writer
transaction. Body publication uses the ordinary rendition publisher: the selected
MIME body, rendition head and complete lexical generation become visible together.
A failed publication preserves staging and the prior serving state. Re-observing a
body build preserves its first completion time; purge suppression prevents a late
attempt from restoring deleted authority.

Attachment publication creates ordinary child documents and their exact parent
relations together. It preserves audit history, rejects stale destinations, and
replays an operation's original receipt. Retained publication receipts protect
versions from pruning and inventories from purging. Releasing a receipt checks
mailbox and export references before deleting it. Relation pages report processing
status for the retained child version, even after the current child changes.
They use the same rendition-coverage rules as collection queries.

Page jobs keep their operation identity, source revision and claim epoch through
queueing, restart, cancellation and completion. Frame, recipe and image records
are immutable. Publishing an image records its physical blob and job result in
the same transaction; failed result publication leaves neither behind. Completion
requires every requested page receipt. Canceling a job preserves already published
pages but fences further writes by its old claim.

Email metadata, target selection, relation pages, page inventories, image reads
and job views use repeatable-read snapshots. A publication or receipt release
committed during a read affects the next request. Email target selection retains
SQLite's exact MIME partial-index expression; PostgreSQL uses its equivalent
`strpos` predicate and index. No new per-row queries or runtime backend interface
are introduced.

The `email` and `pages` backend suites exercise these native operations, including
late-write rollback and concurrent publication. Plain-text extraction, email PDF
rendering, rendering subprocesses and metadata recovery remain outside these
suites. They do not enable a public PostgreSQL-backed vault or qualify ranked
search.

#### Visual previews and retained PDFs

Visual preview publication records an exact source version, immutable recipe
result and physical output together. Recording a new recipe can advance the
active head; replaying an older recipe cannot move that head backwards. A failed
head write leaves neither a partial generation nor its output blob. The Store
preserves generations until cleanup removes them.

Preview target discovery pages through live photo display versions. It skips
versions with any recorded result for the recipe, including failed or unsupported
results. Eligibility is rechecked before work begins. Batch recipe reads keep a
single query. Image reconciliation prepares each missing input once per page and
can resume pending work in a profile that mixes text and image bindings.

Exact-version preview reads and retained email-PDF receipt reads use one
repeatable-read snapshot. Concurrent pruning or purge affects the next request.
PDF discovery validates every retained attachment against the same source and
email inventory, even if its renderer is no longer installed. These PDFs do not
replace the email body's serving or search authority.

The daemon's preview backfill uses target discovery and the eligibility recheck.
HTTP routes use the PDF list and receipt reads to inspect and download retained
PDFs. These production callers currently open SQLite; PostgreSQL qualification
covers their Store operations, not a complete daemon workflow.

The `visual-evidence` backend suite covers these native operations, rollback,
and concurrent removal. Rendering executables, general photo/person workflows,
vector indexes and public PostgreSQL vault opening remain unqualified.

#### Media retention and input artifacts

Supplied-media retention, remote-reference retention, recording acquisition and
transcript/caption import use the same Store operations on both backends. Core
content, source revisions, occurrence bindings, input artifacts and the operation
receipt commit together. Replaying an operation returns its stored receipt;
changed request identities conflict. Equal remote bytes reuse an existing source
revision without merging separate source identities or caller occurrences.

Reads select only the caller's visible occurrences. Revocation hides that
occurrence and its inputs, removes its input-bound rendition heads and dependent
chunk-embedding heads and failures, and preserves other callers' occurrences.
The same transaction invalidates cached vector membership. Original-file
embeddings and retained rendition/vector evidence remain. Source pages, occurrence pages and exact-revision
views use one repeatable-read snapshot for their totals, selection and receipts.
A concurrent revocation or receipt update becomes visible on the next request.
SQLite retains its page-first join order; PostgreSQL uses ordinary joins. Both
schemas index occurrence visibility and principal/source operation history.

Media acquisition consent uses the existing consent grants and revocation
fences. Its operation receipt commits with the grant or revocation, so an exact
replay does not issue another grant or advance the fence again. Processing
receipts retain their exact source and consent selection while recording queued,
failed and completed outcomes. Continuation pages expose only the requesting
principal's queued operations. Revoking acquisition consent does not remove
already retained content.

Store methods retain media sources, source versions and input artifacts.
They update occurrences on first-version binding and revocation and update
operations when recording a receipt.
The `media` backend suite exercises native retention, immutable-identity
conflicts, replay, visibility, consent, continuations, late-write rollback and
concurrent reads. It does not qualify remote network acquisition, media provider
execution, metadata recovery or public PostgreSQL vault opening.

#### Grouped photo import

Native photo import groups RAW files, JPEGs and sidecars in one writer
transaction. Repeated imports preserve node and member identities; changed
source bytes create a new version unless create-only import was requested.
Separate source owners keep their own bytes. Ambiguous groups remain unpaired
and return the same explanation on both backends. Operator pairing, hidden and
excluded state survive later imports. Audited vaults continue to refuse grouped
import through the existing mutation boundary.

A retained XMP sync receipt lets import recognize accepted outside bytes without
replacing the newer published sidecar. SQLite keeps its indexed source-path
lookup and exact receipt-index expression. PostgreSQL uses its JSON expressions
and receipt indexes. Size matching keeps SQLite's released expression index;
PostgreSQL indexes the integer size directly. Browser folder continuation uses
current eligible members; hidden, excluded, trashed and sidecar files cannot
supply another folder's identity.

PostgreSQL refreshes source claims, timeline rows and export work when membership
changes, inside the same transaction. SQLite retains its released triggers. A
failed receipt write rolls back the documents, memberships, derived rows and node
allocation together. Photo import's progress, cancellation and finalization use
the shared operation records under writer admission. Expired receipts stay until
pending physical cleanup is gone. Multi-store operations have their own contracts
below.

The `photo-import` suite covers these native Store workflows. Retained XMP
receipts used by import are produced by SQLite's publisher. Native XMP publication
and authored editing are covered by `photo-edit`; `photo-review` and
`people-curation` cover their own operations below. Public PostgreSQL vault
opening remains unavailable.

#### Photo metadata edits and XMP synchronization

The internal PostgreSQL Store supports metadata preparation by explicit asset
IDs, batch edits, keyword changes and undo. Ratings, flags, labels, captions,
creator, copyright and rotation keep the same file and node revision fences as
SQLite. Audited edits append their history in the same writer transaction.
Preparation reads the assets, file values, keywords, XMP status and retained
suggestions from one repeatable-read snapshot.

XMP classification, incoming metadata and keyword imports, conflict settlement,
and sidecar creation or replacement use the shared Store operations. A plan must
still match both its input token and last receipt when it publishes. A settled
plan cannot be replayed by a second worker. Detaching a generated sidecar retains
its history; a later edit can reuse it. Source pairing excludes caller-supplied
embedded evidence case-insensitively on both backends.

PostgreSQL refreshes photo export work inside authored edits and XMP settlement.
Receipts, imported values, sidecar versions and queue changes commit together;
a failed receipt write leaves the prior state and queued retry intact. SQLite
retains its released triggers and receives no additional maintenance queries.
The existing receipt lookup expressions keep their engine-specific indexes.

The `photo-edit` contracts exercise native writes, stale plans, both conflict
choices, generated sidecars, undo, audit history, queue invalidation and rollback.
Face and description records also participate in metadata preparation; their
native processing lifecycle is covered by the `photo-analysis` suite below.
The `photo-browse` suite covers structured selection for albums, exports and
reject moves. This authored-edit contract covers explicit targets.
The processing worker's XML encoding and filesystem publication still run through
the SQLite vault; this qualification covers their Store calls.

#### Photo descriptions and face detection

Description and face-detection jobs use the shared rendition queue on both
backends. Discovery pages return ready grid previews in version order and keep
active work separate by task: describing a photo does not block face detection.
Consent, preview identity, claim expiry and the current display photo are checked
again before publication. An explicit request can replace a dismissed producer;
automatic work preserves the dismissal.

Publication commits suggestions or face observations, completion, waiter state
and change events together. A failed write leaves the claim available to retry
without partial results. Face reconciliation keeps matching IDs and preserves
manual faces, person assignments, candidates and references retained for undo.
Unknown roll or expression measurements remain distinct from observed zero or
false. A new detector with identical observations updates provenance without
announcing a content change.

Accepting caption, tag or rotation suggestions uses the existing authored-edit
transaction, including revisions, undo receipts and export work. Rejecting a
stale response or failing its final suggestion update leaves authored values and
pending suggestions unchanged. PostgreSQL keeps the relational suggestions;
SQLite still owns its released full-text triggers. PostgreSQL ranked search
remains separate.

The `photo-analysis` contracts run native description jobs, face reconciliation,
suggestion responses and target discovery. The SQLite plan check proves an
ordered index seek. The PostgreSQL check disables sequential scans to prove the
ready-preview index is usable; planner choice on a populated library remains
unverified. Retained SQLite fixtures cover
candidate/undo protection and regeneration after restore; they do not qualify
their producers or restore. Native people curation has its own contract below.
The two worker tables (explicit waiters
and completed scans) are disposable. Suggestion IDs use a PostgreSQL identity
sequence; a future metadata importer must advance it past imported IDs.
Description and detection worker execution is qualified above with a local
synthetic provider endpoint. Live-provider deployment and public PostgreSQL
vault opening remain separate. Quality scoring and hidden sessions use the
contracts below.

#### Photo quality and hidden sessions

The shared Store discovers photos with ready grid previews, records quality
scores or terminal unavailable results, and reads those results on both
backends. Publication rechecks the current display version, source bytes and
face inputs inside writer admission. A changed face box or observation queues
new work; a late result cannot overwrite the current face report. Readers keep
image scores while omitting stale face reports. Repeating the same input does
not overwrite a terminal result. Replacing an evaluator removes its old cache
in the same transaction as publication; failed publication preserves that cache.

Face lists and their input signature come from one read snapshot. The signature
uses each engine's JSON aggregation; it is an opaque, backend-local equality
key, not a portable digest. Quality caches are disposable and excluded from
metadata transfer. The face-to-candidate index supports dismissal checks without
scanning all candidates. Retained dismissal tests qualify reading existing
people decisions, not producing them on PostgreSQL.

Hidden-photo operations configure and change passcodes, unlock and lock local
sessions, record failed attempts and lockouts, and reset or disable the feature.
Tokens remain in the owning Store's memory and disappear on restart. Use one
process per PostgreSQL vault schema: passcode changes and locks revoke sessions
in that process only. Expiry,
explicit lock, passcode change and reset end access. A wrong passcode commits
its failure record even though the operation returns an error. Disable unhides
every asset, writes its receipt, refreshes XMP export work and removes the
credential atomically. A failed disable retains both the credential and the
live sessions. Hidden-state reads keep the visibility change ID, configuration
and lockout in one snapshot.

Visibility change IDs follow receipt insertion order, not timestamps or random
UUID order. SQLite keeps its existing `rowid` query and operation index.
PostgreSQL uses a private `receipt_order` identity column with a matching
operation/order index. This ordinal is not part of logical metadata. Failure
IDs also use a PostgreSQL identity column; a future importer of retained failure
rows must use `OVERRIDING SYSTEM VALUE` and advance its sequence after inserting
explicit IDs. Runtime roles need
no sequence grants for these identity inserts.

Photo settings, including hidden-session lifetime and inherited display
preference, share the existing revision checks and receipts. Preference changes
refresh affected displays and export work inside the write.

The `photo-quality-hidden` contracts cover native publication, terminal and stale
results, retained dismissal, lockout, expiry, revocation, settings, rollback and
read snapshots. General photo browsing and quality filters,
portable restore and public PostgreSQL vault opening remain separate
qualification boundaries. Explicit-selection review uses the contract below.

#### Photo review

The shared Store groups an explicit selection by capture time, folder and camera
identity, chooses keepers or representatives, accepts or dismisses best-shot
suggestions, and undoes those choices on both backends. The selection defines
membership; a new neighboring import is not added to an existing decision.
Decisions recheck source metadata, every original file and the current settings
inside writer admission. Independent companion-file flags stay intact.
Hidden groups and their undo require a live session in the owning Store.

Representative choices advance a transactional counter without changing file
flags. Undo restores the prior choice only at the receipt's asset revision and
never reuses an issued rank. Asset revisions refresh export work in the same
transaction. Failed receipt writes roll back flags, ranks, the counter, export
work and receipts, and send no change notification.

Grouping and best-shot reads keep one snapshot. SQLite retains its forced join
order; PostgreSQL uses ordinary joins. Review can read retained image index
generations and hydrate only the indexed, still-eligible inputs. Damaged
disposable index bytes fall back to capture-time grouping. The two index tables
have read-only runtime access; this does not qualify PostgreSQL index building,
publication, reader leases or collection.

The `photo-review` suite covers native explicit selections and retained-index
reads. Search-driven browsing and query/frozen-run selection,
portable restore and public PostgreSQL vault opening remain separate.

#### People and face curation

The shared Store supports person creation, revision-fenced edits and retirement,
contact identities, external UID aliases, custodians, candidate decisions, face
naming and rejection, key faces, merges, explicit splits, and face-decision undo
on both backends. Exact-person details, candidate pages and face previews use
these same operations. Browser writes retain the existing hidden-photo checks;
unlocking remains local to the owning Store.

All mutations use writer admission. Identity moves, aliases, face links,
candidate state, binding epochs and replay receipts commit together. PostgreSQL
writes candidate-to-face membership when it inserts a face candidate; SQLite
keeps its released trigger. Candidate evidence is immutable through these
operations. The Store appends merge and split receipts. Conflict handling does not
continue a PostgreSQL transaction after a uniqueness error.

Person details, candidate and custodian pages, external UID resolution and actor
keys use repeatable-read transactions. Counts, identities and the returned rows
therefore describe one snapshot. Queries close their result sets before issuing
related lookups. SQLite keeps its forced preview join order and exact receipt
index expressions; PostgreSQL uses ordinary joins and matching catalog indexes.
Queries do not rewrite placeholders or add another database facade.

The `people-curation` contracts reuse the existing lifecycle scenarios on both
engines. PostgreSQL-specific cases interrupt writes at the final receipt or
candidate projection, and commit edits between statements in a read. Package
custody writes run against a validated retained package fixture; this does not
qualify package creation or import.

People discovery is covered below. Query-selected photo browsing, portable
recovery and public PostgreSQL vault opening remain unqualified. Their retained
catalogs and the curation operations above do not establish support for those
producers or user entry points.

#### Document-person resolution

The shared Store prepares document-person inputs, publishes attribution, records
failures and tracks rebuilds on both backends. Exact email and international phone
identities can provision a person once; name-only claims remain review candidates.
Retired identities and explicit external-identity unlinking retain their existing
suppression rules. Inputs include current custodians and operator assertions.
Preparing inputs in an audited vault does not create unaudited person authority.

Preparation and publication use writer admission. Publication checks the person
binding epoch, event generation, node revision and the version's assertion
revisions before writing. A result that found the review queue full is read again
once the queue has room. Retained
generations are insert-only; edges, the current head, publication epoch and change
events commit together. An identical replay keeps the existing publication, and
input-only changes do not emit a processed event when the result is unchanged.
Provisioning an unbound identity does not invalidate unrelated attribution.

Version readback and coverage use repeatable-read transactions, so one response
cannot mix a retained head with later authority or counts. Stale attribution is
withheld until republished. Rebuild creation advances the binding epoch and
records its replay receipt atomically. Retryable failures keep a rebuild running;
terminal unavailable results let it finish with failed coverage. Progress is
recounted under writer admission before it commits.

The `document-people` contracts run the existing input, publication, freshness and
rebuild scenarios on both engines. PostgreSQL cases also commit changes between
read statements and interrupt provisioning, publication and rebuild creation
through the restricted runtime role. The Store port adds no schema or runtime SQL
translation. People discovery is covered below; query execution, recovery and
public PostgreSQL vault opening remain separate qualification boundaries.

#### People browsing

`PeopleByDisplayName` supports autocomplete, name-order and recent-first pages,
visible identity labels and photo cards on both backends. Namesakes share their
newest eligible evidence rank and remain adjacent across cursor pages. Retired,
sensitive, stale, excluded, trashed and locked Hidden evidence keeps its existing
visibility rules. Photo cards count distinct assets and choose a readable key
face or the existing fallback portrait; Hidden counts appear only while unlocked.

One repeatable-read transaction covers eligibility, the page, labels, counts and
portraits. SQLite keeps its forced join order, name-index hint and word-prefix
function. PostgreSQL uses ordinary joins, JSON array expansion and a literal
regular expression with the same Go Unicode letter, number and combining-mark
ranges. The ranges are rendered once; typed text is escaped and bound as data.
Neither backend filters a limited page after reading it or translates SQL at
runtime. PostgreSQL has the same folded-name/page-cursor index as SQLite;
the existing runtime grants suffice.

The `people-browsing` contracts share the existing browse and summary scenarios,
including one-item cursor pages, hidden-photo access and shared/paired photos.
Unicode cases cover literal punctuation, non-Latin names, combining marks and
numbers at word boundaries. A PostgreSQL scenario commits a retirement during
a page read and verifies that the next request alone sees the change.

#### Photo albums

The shared Store creates, renames, stars, duplicates and deletes albums, changes
membership by explicit asset IDs, and reads album summaries on both backends.
Mutations check the expected revision inside writer admission. Member changes,
cover changes, revision advances and receipt chunks commit together; a failed
receipt write leaves the prior album and membership intact. Repeated adds and
removes preserve member timestamps and produce no new receipt when nothing
changes. Duplication preserves member timestamps, star and cover choices.

Summary reads use one repeatable-read snapshot for properties, counts and cover
selection. They distinguish retained membership from currently visible photos.
A cover needs a live display version and a ready preview for the requested
recipe. A hidden, excluded or unavailable cover falls back to the newest visible
member with a matching preview. A locked hidden cover is omitted from responses,
including duplication, without erasing the stored choice. Explicit membership or
cover changes involving hidden photos require a live hidden session. Existing
audit restrictions on album mutations remain unchanged.

SQLite retains its ordered membership index and forced cover join order. The
query-plan check requires an indexed album seek without a temporary ordering
sort. PostgreSQL uses ordinary joins and the same membership access indexes.
The Store updates album properties and adds or removes memberships.

The `photo-browse` suite also covers album membership selected by structured
queries. The `photo-snapshots` suite covers albums created from a frozen
structured query. Lexical selection and `SkipUnavailable` have separate
qualification boundaries.

#### Photo checkouts

The shared Store can select and freeze checkout files, record their publication,
inspect working copies, commit edited content, rebind a destination and retire a
checkout on either backend. Selection supports photo IDs, existing albums, year
ranges and the whole library. It uses the existing display, visibility and
capture-date rules without executing a general search query. Combined selectors
deduplicate photos; hidden, excluded and trashed photos remain unavailable.

Every checkout write uses writer admission. Publication commits its recovery
intent before invoking the filesystem callback, then records completion in a
separate transaction. The callback runs once. Cancellation after publication
still permits completion recording. If recording fails, the committed intent
keeps the source version retained until recovery or retirement; no database
rollback can undo the external copy.

Commit-back rechecks the frozen version, file pairing, destination identity and
operation. Content, provenance, its replay receipt, the advanced checkout base
and progress counters commit together. Retrying a completed entry preserves
the same content and counters. Admission reads its receipt and authority from
one snapshot. Observation batches and destination binding also roll back as a
unit. On SQLite, observations drive the join from each bounded JSON batch and
seek entries by checkout and file ID; a query-plan test covers this without
statistics. Retiring a checkout releases its retained versions without deleting
copies.

The `photo-checkout` Store contracts exercise native operations, late publication
and commit failures, batched observation rollback, snapshots and retained-version
holds. The checkout service tests use real working files and run on both
backends. They cover a replaced destination, byte and file-identity changes,
sidecar commit-back, retry after an interrupted commit and retirement with
copies still on disk. A PostgreSQL scenario fails the database write after
the file is installed, then recovers its publication record without overwriting
an edit made to the working copy. `make test-pg` runs the checkout package
with the same runtime role as the Store contracts.

Physical backup and restore, general photo query selection and public PostgreSQL
vault opening remain outside this checkout coverage.

#### Recoverable deletion

Native document and folder trash, photo-group trash, trash browsing and restore
use the shared Store operations on both engines. Trashing records the original
parent and name, stamps the live subtree together and preserves bytes and content
history. Restore preserves node IDs, leaves independently trashed descendants
alone, and uses the existing parent fallback and smallest free name suffix.
Audited operations retain their scope restrictions and append the same canonical
history as other document mutations.

Photo recovery follows connected members across folders, restores original
parents before children, and keeps sidecar sync history and recorded decisions.
PostgreSQL refreshes export work inside the mutation transaction after node,
asset and XMP receipt changes. SQLite keeps its released triggers. A failed final
receipt write rolls back the nodes, audit advancement and export work together.
The Store writes photo receipts and removes superseded XMP sync receipts.

Trash pages count and select grouped photos and ordinary roots from one
repeatable-read snapshot. Photo reads also request that isolation when assembling
assets from multiple statements. Backend qualification compares populated photo
state, receipts and export inputs against SQLite and validates the resulting
ordinary and audited metadata.

Photo review, portable backup/restore and public PostgreSQL vault
opening remain unqualified.

#### Permanent cleanup

`TrashEmpty`, `TrashEmptyBounded` and `PruneContentVersions` use the same native
operation on both backends. A trash batch completes the last connected photo
group even when that exceeds its root limit. Live, too-new or retained peers
hold the group. Email publications, mailbox receipts, snapshots, packages,
media authority and active photo checkouts preserve their existing retention
rules; an unrelated trash root can still be deleted. A retained export refuses
an execution until its authority is released.

Version pruning preserves revert dependencies and photo sidecar history. The
all-prior selector can install a source-free checkpoint for a current revert.
A pruning operation that removes history advances the node revision once. Its inventory
separates shared bytes from loose and packed bytes eligible for later cleanup;
it does not report physical space reclaimed.

Before deleting a version, cleanup removes its serving attachments, embedding
sets and worker waiters. Shared rendition jobs retain or reselect remaining
consumers under current consent. In-flight calls keep their claim; staged work
can be requeued with a new fencing token. An orphaned ambiguous provider call
keeps its durable record so cleanup cannot silently authorize a repeat call.
Immutable derivative generations remain available for later collection.

Receipt lookups must match each backend's expression indexes exactly: retain
SQLite's text cast and PostgreSQL's JSON operator and `C` collation. Equivalent
JSON values alone do not preserve indexed lookup plans.

Both destructive operations retain the existing refusal while audit authority
is active. Dry runs can inspect candidates but do not authorize deletion.
Physical reclamation uses the separate catalog operations described below;
other processing producers remain unqualified.

#### Derivative cleanup

`PurgeDerivatives` removes selected derived data through one shared storage
transaction. Version, attachment and build selectors keep their existing scope;
`All` selects all derivative authority, while an empty request collects only
unrooted garbage. Original versions and their bytes remain intact. Unreachable
derivative blobs enter the pending collection catalog; this operation does not
delete physical bytes or claim reclaimed space.

Active worker and reader leases, durable roots and retained exports keep their
existing protection. A purge can revoke a serving head while a reader still
retains its immutable data. Shared extracted text and email generations survive
until no remaining version needs them. Email document publication receipts block
an exact purge and cause a bulk purge to skip the retained inventory.

Purge suppressions and their audit records commit with the removals. Explicit
rendition and embedding rebuild authorization supersedes only the requested
suppression. A failure rolls back the entire operation, including head changes,
replacement lexical generations, audit advancement and pending collection rows.

`DerivativePurgeFingerprint` reads its selected identities in one statement and
preserves the same compact identity bytes on both backends. `DerivativeGCPlan`
uses one repeatable-read snapshot for builds, generations and roots, so a lease
change between queries cannot produce a mixed plan. Execution checks current
retention again under the writer lock.

Lexical replacement preserves surviving build membership and text. Shared index
writes allocate their rebuildable row IDs under the store writer lock. SQLite
continues to maintain its FTS shadow tables through its released triggers;
Cleanup removes the retained lexical catalogs and their native search indexes
in the same transaction. The search and processing suites qualify their own entry points.

#### Physical packing and collection

The native `PackCatalog` supports Kit's primary-store pack and repack lifecycle
with PostgreSQL metadata. Kit still writes and verifies the physical files;
Docbank supplies logical membership, read locations, mappings and pack summaries.
Packing replaces loose authority with verified packed authority. Repacking
checks the complete live mapping set before publishing replacements. A failed
transaction retains the original authority and mappings.

PostgreSQL mutation helpers refresh affected pack summaries once per pack inside
the writer transaction. This includes adoption, replacement, index removal,
loose repair, placement retirement, storage repair, logical collection and
re-ingest. SQLite keeps its released
summary triggers. Counts, totals and maxima describe only live members; dead
mappings remain until physical retirement. A pack's scan key stays stable after
publication, even when its lowest member disappears. Bounded GC and repack scans
count examined rows, including ineligible entries, and retain byte-order cursors
and SQLite's existing index hints.

Logical blob deletion and exact cleanup receipts commit together. Receipts name
the store and loose encoding or immutable pack, survive a failed physical cleanup,
and can be retried. Before retiring a loose object, the caller checks its receipt
again: renewed location authority consumes stale work without authorizing byte
deletion. Completion removes only that exact receipt. Pack retirement removes
its pending receipt through the catalog's foreign key. The caller must still
hold exclusive vault/blob-root ownership across physical maintenance; the SQL
writer lock alone cannot serialize filesystem publication.

PostgreSQL tests run Kit's existing catalog contract against setup-owned DDL and
a separate runtime role. A real-file lifecycle packs documents, revokes collected
members, repacks the survivor and reads its original bytes. Additional cases
cover bounded scans, summary changes, rollback and cleanup replay after content
is reauthorized. This qualifies the primary catalog and cleanup protocol, not
public PostgreSQL vault opening, deployment workers or metadata recovery.

#### Secondary stores, placement and evacuation

The native Store registers secondary filesystem or S3 identities, reports their
inventory and availability impact, plans placements and evacuations, and commits
verified destination receipts on both backends. Store plans contain stable
identities and physical receipts; deployment paths and credentials stay with the
caller. Public PostgreSQL opening and deployment-specific workers are separate.

Placement previews and repair plans use one read snapshot. Previews account for retained
versions and all references, report shared or audit-pinned content,
and account for container reads, verification and scratch space. PostgreSQL uses
plain joins and scalar `GREATEST`; SQLite keeps its forced inventory join order.

The caller copies and verifies bytes before entering the short writer transaction.
Commit rechecks the destination receipt and reference closure, authorizes the
verified destination and retires only the exact reviewed source generation.
Reference drift, audit pins or changed source authority keep the source. Packed
source retirement and repair refresh pack summaries inside the same transaction.
Failed catalog publication leaves the prior authority, mappings and summaries.

Evacuation admits one active operation per source under writer serialization.
Active source or destination references prevent detachment and unregistering.
Finalization requires complete destination coverage, records exact physical
cleanup, and leaves the source draining until that cleanup finishes. Cancellation
cannot interrupt already-finalizing publication. Recovery records retain the
reviewed source candidates and prior destination generation; repair or salvage
cannot overwrite a destination changed after review.

Cleanup receipts survive process interruption and block expired-operation pruning.
Before removing an object, the caller rechecks the receipt: a reauthorized object
consumes its stale receipt without authorizing deletion. Successful physical
removal consumes only that exact receipt under writer admission. The SQL writer
lock does not replace exclusive ownership of physical storage during publication.

The `multi-store` contracts run the existing registry, placement, cleanup and
operation-lifecycle scenarios on both backends. PostgreSQL cases move real bytes
from a primary pack to a secondary and back, test late-write rollback during
placement and repair, and commit location changes between preview statements.
Store methods register and retire store identities, record operation-store
references, and maintain cleanup receipts.

#### Imports and source history

Native file imports publish their ingest run, provenance, exact-version binding,
physical receipt and optional collection label in one storage transaction.
Planned filesystem imports create their destination directories in that same
transaction. A rejected label or receipt leaves none of those changes behind.
Finalizing an empty labeled import creates its requested directories without
retaining an empty ingest run or label. Repeated observations preserve content
versions and record membership under the existing source and basename rules.

Watch cursors continue to follow moved nodes. Unchanged source bytes preserve
independent document edits; changed source bytes update the tracked node. Push
can adopt a watch cursor, records subsequent observations atomically, and pages
cursors in byte order. Complete watch inventories record and clear absence
observations; rebinding a source clears its mark, including on an exact retry.
Removing a watch clears its observations. These marks do not change archived
documents or their exported metadata.

Collection listing, member pages, label changes and provenance history use the
shared queries. Multi-statement collection, provenance and directory-plan reads
use repeatable-read snapshots. The `embedded:` source-kind prefix is
case-insensitive on both backends. Caller-supplied evidence stays out of
operational collections, collection labels and filesystem photo-source
selection; its stored spelling and provenance remain unchanged.

Store provenance corrections append facts and preserve ingest runs,
provenance and version bindings. Empty-import finalization can delete an
empty run. References from retained facts protect a document-bearing run.

On PostgreSQL, observation and correction operations refresh photo source
claims, dates and export work inside the writer transaction. Binding or
correcting evidence invalidates derived events and people, schedules event
recomputation, and advances the publication epochs for removed projections.
SQLite retains its released trigger ownership, including the event epoch's
per-head increment. Canonical event tables support this invalidation and its
cascades; [event publication](#source-metadata-and-document-events) uses the
shared Store, as does [document-person publication](#document-person-resolution).

Operation tests use canonical setup and the runtime role, validate complete
metadata and audit replay, and compare derived effects with real SQLite writes.
They force a late invalidation failure to verify rollback, and commit concurrent
writes during history reads to verify snapshot consistency. These capabilities
do not expose a public PostgreSQL vault or qualify portable metadata import,
collection snapshots, reporting,
backup or restore.

#### Tags and saved definitions

Tag creation, assignment, rename and deletion use the same Store methods on
both databases, including audited operations and path-based assignment. Tag
pages retain byte-order sorting, current assignment counts and trash filtering.
Definitions store exact assignment counts. Membership changes, purges, and
metadata restores update counts in the same transaction.
Bulk edits preserve revision fences, atomic changes and immutable replay
receipts, including replay after a tag is deleted. A bulk preview reads the tag
and selected nodes from one repeatable-read snapshot.

On PostgreSQL, tag writes refresh affected photo export work in their write
transaction. Bulk edits and definition changes collect affected assets as a set,
including sidecars belonging to those photos; SQLite retains its released
triggers. Tag deletion still refuses definitions referenced by queued or running
mailbox jobs.
The job-state index supports that check. The Store appends batch receipts.

Saved query and highlight definitions retain canonical payloads, optimistic
revisions, idempotent edits, filtered pages and photo-only selectors. These
mutations remain unavailable after audit enrollment, as on SQLite. Deleting a
definition cascades retained run receipts through the definition index; this
does not qualify saved-query execution or run publication on PostgreSQL.

The `organization` backend scenarios cover native mutations, bulk replay and
rollback, concurrent saved-definition edits, snapshot consistency and photo
export effects. Mailbox jobs and settled photo receipts are retained fixtures;
their producers remain outside this qualification.

#### Shared query qualification

Node allocation, direct lookups, single-node canonical paths and directory
pages use the same SQL on both engines. Numbered `$1` parameters,
`INSERT ... RETURNING id` and a recursive ancestry query work with both SQLite
drivers and pgx. Multi-segment path resolution and batched display paths also
share traversal and result assembly. Only JSON array expansion differs:
SQLite uses `json_each`; PostgreSQL uses `json_array_elements_text` with
ordinality. Both bind one JSON array, preserving exact integer IDs and input
positions without one parameter per item. Recursive path assembly avoids a
backend-specific ordered string aggregate.

Path lookup preserves name normalization, case-sensitive matching and live
ancestor traversal. An invalid segment reports an invalid name only after its
valid prefix resolves; a missing prefix still reports not found. Batched paths
retain input order and repeated IDs, include display paths for retained trashed
nodes, and fail if any requested ID is missing. Both operations use their
caller's transaction when supplied. Directory and file creation retain their
existing mutation transactions and error handling, as described under
[native document writes](#native-document-writes).

Node views and directory pages request read-only `REPEATABLE READ`
transactions. Their metadata, canonical path, child count and selected page
must come from one snapshot. PostgreSQL's default `READ COMMITTED` gives each
statement a new snapshot and can combine an old node name with a renamed path.
SQLite retains its existing transaction snapshot. This follows the explicit
snapshot pattern in msgvault and Kata; apply it to each multi-statement
snapshot read as that operation is ported.

The shared node-query tests exercise allocation, current-version projection,
live-child lookup, normalized path resolution, ordered batched paths,
directory paging, rollback and name reuse
after trashing. Concurrent-write cases commit a rename or new child between
reads and verify that a response stays on its original snapshot while a later
request sees the change. They use the real SQLite schema and PostgreSQL
catalogs installed by `pgschema.Setup`. PostgreSQL
queries run through a separate runtime login with the canonical catalog grants. Reuse this setup for new query tests instead of
copying DDL into fixtures. The separate native document-write tests qualify
complete mutations.

Retained content-version lookups and history pages also use shared SQL. They
preserve node ownership, revision ordering, source-version provenance and
auxiliary checksums, including retained history for trashed files. A node/version
view requests a read-only `REPEATABLE READ` transaction, following msgvault and
Kata, so a prune committed between its reads cannot remove a version from that
response. A later request sees the prune. History counts and pages remain one
statement. Shared queries introduce numbered parameters in ascending order:
SQLite assigns their bindings by first appearance, while PostgreSQL uses the
number itself. Exercise shared queries on both backends to catch binding and
result differences.

The content-history tests reuse the same setup and the real SQLite schema.
They cover version projection, ownership, pagination and a prune
committed between the view's reads. Native mutation tests separately qualify
content writes; a public PostgreSQL vault remains unavailable.

Node and scope audit history also use shared SQL and read-only `REPEATABLE READ`
transactions. Membership, node revision, path, scope head, event count and page
come from one snapshot, even when another operation commits between their
reads. SQL orders and pages events through the scope and node indexes; Go
projects the returned canonical events.

Audit-history qualification creates directories, enables audit and renames nodes
through normal SQLite operations, then validates that history before copying
its catalogs into a disposable PostgreSQL schema. Setup credentials load the
fixture; the separate runtime login reads it. The fixture preserves the vault
identity and node allocation high-water mark. It is limited to directory
history and is not a production import implementation. Tests cover node and
scope pagination and commit later canonical history between a reader's
statements: the current response retains its snapshot and the next request
sees the new events.

Audit status and optional node membership use shared queries and the same
read-only `REPEATABLE READ` boundary. Path resolution, allocation authority,
scope counts, heads and sticky membership describe one snapshot. An audited
node retains its membership after trashing; its live path is no longer reported.
The PostgreSQL tests read native SQLite-generated history, including a rename
committed between status reads, through the existing canonical fixture.

Audit mutation preparation also shares authority and scope loading. The store
owns node allocation queries: SQLite reads `sqlite_sequence`; PostgreSQL reads
`node_allocation` in the same transaction as the protected rows. Both retain
committed allocations after deletion and discard allocations on rollback.
The transaction tests cover callback failure, cancellation and commit-time
constraint failure. Audit qualification also replays native SQLite-generated
history against PostgreSQL's high-water mark after a failed insert. Complete
enrollment also runs the full metadata validator described below.
Native operation tests also replay history after creation, content changes,
imports, moves, trash and restore. Qualification remains limited to the native
operations described above; it does not enable every audited mutation or
portable metadata import.

The native canonical-record insertion helper also uses shared SQL. Its index
builder rejects zero node IDs, operation sequences and entry counts in Go
before insertion. The same validation is used by metadata import and record
loading. Indexed integers must fit the storage integer range; event ordinal zero
and zero-valued genesis counters remain valid. Registered nested record kinds
cannot be stored as top-level authority records.

Record-insertion qualification uses canonical records produced by normal audit
enrollment. Existing SQLite enrollment tests validate stored relational indexes;
the PostgreSQL insertion test checks the same projections. It uses a caller-owned
transaction and rolls it back: inserting records alone does not publish complete
authority or membership projections. Canonical records remain append-only:
PostgreSQL runtime has `SELECT` and `INSERT` on `audit_records`, with no `UPDATE`
or `DELETE` on that table. Event rows are inserted with their canonical mutation
and carry its operation sequence.

Existing audit authority and scope heads also advance through shared Go writers.
They reject nonpositive counters and require the allocation entry count to equal
the operation sequence before updating authority. Canonical records and their
head updates stay in the caller's storage transaction; a failed operation
publishes neither.

The PostgreSQL advancement test starts from validated SQLite history, applies a
native rename's resulting node projections and records, and compares committed
status and every canonical record with SQLite. It also verifies that discarding
the transaction preserves the earlier status and records.

Initial and additional enrollment use `PreviewInitialAudit` or
`PreviewInitialAuditPath`, followed by `EnableInitialAudit`. The existing writer
transaction protects the target, retained versions, trash origins and attached
metadata. Commit rebuilds the reviewed baseline and checks allocation authority;
a changed preview is rejected. Additional preview validates existing audit
history and rejects overlapping scopes.

Enrollment validates all retained metadata before committing, including catalogs
outside the selected scope. The same Go validators cover processing and consent,
embeddings, email and media, people, collections, packages, page numbering and
photo state on both backends. Shared SQL uses numbered parameters and explicit
boolean comparisons. JSON receipt queries share their validation logic and select
SQLite or PostgreSQL expressions at construction. Readers close result sets
before issuing another query on the same transaction.

SQLite inspects foreign keys with `PRAGMA foreign_key_check`. PostgreSQL checks
pending deferred references with `SET CONSTRAINTS ALL IMMEDIATE` after logical
validation and keeps them immediate through commit. Call the complete validator
after the final mutation, not before writes that rely on deferred references.
The PostgreSQL dialect flag
in the metadata source description selects SQL only; its logical record version
is not a PostgreSQL schema version or migration gate.

Records, authority, scopes, baselines, memberships and photo re-export queue
entries commit or roll back together. PostgreSQL initial enrollment queues every
eligible photo asset once after inserting memberships. Later membership inserts
queue eligible originals in the member's asset, including sidecar enrollment.
Released SQLite layouts retain their triggers as the sole queue owner; PostgreSQL
performs these writes in Go. Neither backend publishes files during enrollment.
The `photo_xmp_inputs` view preserves eligibility and exact change-detection
tokens, and target paging preserves filtering and cursor order.

Qualification uses populated catalogs created through SQLite operations, then
calls PostgreSQL's native preview and commit methods with a separate runtime
login. It compares status, canonical records, photo tokens, queues and pages.
Invalid metadata outside the scope and invalid photo receipt references reject
enrollment without leaving audit authority or queue changes. Changed previews
are rejected for both initial and additional enrollment. A fresh PostgreSQL
schema can enroll its root without a copied fixture.

Copying supporting catalogs qualifies their validation, not their producers.
The [operation inventory](#backend-support-and-drift-checks) identifies native
writes and their catalog-maintenance coverage. Logical metadata transfer
uses the internal import/export entry points described above.

For PostgreSQL tests, start a disposable server, never an operator database:

```sh
docker run --detach --rm --user postgres --name docbank-pg-test \
  --publish 127.0.0.1:15432:5432 \
  --tmpfs /pgdata --env PGDATA=/pgdata/data \
  --env POSTGRES_USER=docbank_test \
  --env POSTGRES_PASSWORD=docbank_test \
  --env POSTGRES_DB=docbank_test pgvector/pgvector:1.0.0-pg16
docker exec docbank-pg-test pg_isready -h 127.0.0.1 -U docbank_test -d docbank_test
```

Once `pg_isready` reports `accepting connections`, run from the repository root:

```sh
DOCBANK_TEST_POSTGRES_DSN='postgres://docbank_test:docbank_test@127.0.0.1:15432/docbank_test?sslmode=disable' make test-pg
docker rm --force docbank-pg-test
```

The temporary-memory data directory matches CI and avoids filesystem-sync
delays when tests repeatedly create and drop databases. Always remove the
disposable server after the run, including after a failure.
CI runs PostgreSQL 16 and 18 from the pgvector images pinned in
`.github/workflows/ci.yml` (which include the pgvector extension that the
vector index tests need). To match a CI job exactly, use that job's image in
the first command instead of `pgvector/pgvector:1.0.0-pg16`. The tests
create and drop a database per test and use separate real owner/runtime logins;
the test administrator needs database, role and event-trigger creation for the
rollback fixtures. These are test privileges, not runtime requirements.
`internal/pgtest` owns database creation and cleanup for both the schema and
node and content-history query tests. `make test-pg` requires the DSN, bypasses
cached test results, and runs these groups under the race detector. It runs up
to three packages at a time and limits parallel tests within each package to
leave room for reader, setup and cleanup connections on the default
100-connection server. The processing package runs on its own so that its
long face and media scenarios can use the runner and database without competing
with Store tests.

Store tests do not install the schema themselves. `internal/pgstoretest`
installs it once per package run in a template database, and each test gets a
file copy of that template. Shard processes of the same run find the template
by a name the first process passes them in the environment. At most two
schema installations run at once, in all test processes together: one holds
about 2,400 locks until it commits, and the default server lock table has room
for about 6,400. The template's runtime login uses one SCRAM iteration, because
the tests open thousands of connections and its password is a public constant.

A test's database is dropped after the test by a background goroutine.
PostgreSQL makes every `DROP DATABASE` wait for a checkpoint, so tests that
dropped their own databases waited for each other. Each package's `TestMain`
passes the exit code through `pgtest.Finish`, which waits for the drops and
fails the run if one fails. Packages that use the template call
`pgstoretest.Finish` instead, which also drops the template in the process
that named it. The Store suite has a ten-minute timeout; the schema lifecycle suite has
a separate three-minute limit.
Without that variable, ordinary `make test` skips PostgreSQL tests.
A supplied but invalid connection fails rather than skipping.

Name PostgreSQL tests in `internal/store` and its areas, `internal/ingest`,
`internal/exporter` and `internal/mailbox` with the `Postgres` suffix.
The target selects them with `-run 'Postgres$'`, so adding a test to
these packages needs no Makefile edit. It runs the entire
`internal/store/pgschema` package separately. Filesystem imports, stored ZIP
exports and mailbox workers use separate three-minute package limits.

CI starts the server in a Docker container, uses the
existing Linux cache group, and runs only the PostgreSQL tests in this lane.
Ordinary jobs still cover both SQLite builds. The main-pinned PR dispatcher
uses the workflow from `main` and the checked-out branch's `make test-pg`.
Changes to the target run in that PR; changes to the workflow take effect
after merge. Run both PostgreSQL versions locally and validate workflow edits
with `actionlint`. These checks qualify the schema foundation and shared node
queries, not complete PostgreSQL document-store support.

### Change daemon lifecycle

Exercise foreground, detached, auto-start, restart, mismatch replacement,
concurrent starters, PID reuse, graceful stop, idle timeout, and both Windows
architectures. Keep status/stop discovery permissive and all starter paths
convergent.

### Add a configured provider adapter

Keep portable profile identity and deployment-local runtime inputs separate.
Validate every runtime field in `internal/config`, construct the provider in
`cmd/docbank`, and register it by descriptor fingerprint with the existing
processing worker. Reuse one provider only when all effective endpoint,
transport, credential, and adapter inputs match. Add a typed plan disclosure,
an authenticated daemon test with synthetic provider responses, and focused
tests for missing credentials, consent, retries, and restored work.

The Docling document and ASR runtimes share transport construction, lazy
credential resolution, descriptor conflict checks, and the configured rendition
request guard. `document/docling.DocumentDescriptor` owns the fixed document
capabilities and policy identity; ASR keeps its separately qualified transcript
policy. Each adapter has its own endpoint/deployment disclosure fingerprint.
Both runtimes restrict `operator_network` allowlists to loopback, private, or
shared prefixes. Neither adapter owns vault state or grants consent.
See [Docling document configuration](../configuration.md#document-conversion-with-docling)
for the admission limits and provenance behavior.

### Add configured search reranking

Keep reranking deployment settings in the processing profile's `reranking`
section. Do not add them to `document.ProcessingProfileV1`, because provider
credentials, endpoints, deadlines, and excerpt limits are daemon policy rather
than derivative identity.

The config loader validates the complete section without reading a secret. The
daemon command constructs the existing ZeroEntropy or Cohere adapter, records
its policy fingerprint in the runtime disclosure, and passes the adapter to
`processing.Service`. The service adds a separate
`query_text_and_excerpt` consent request. Retrieval receives only the
source-fenced, revalidated candidate prefix and holds the provider egress lease
until the call returns.

The HTTP route and CLI carry the same opt-in bit. The route projects the
retrieval receipt without requiring `explain`; daemon clients reject an
unrequested, missing, or malformed receipt. Keep the base search path free of
provider construction and calls.

### Change the container image

`Dockerfile` is the only image recipe. `docker-bake.hcl` wraps it in the
`oci-amd64` and `oci-arm64` targets that the central release pipeline builds,
each on a native Linux runner. The pipeline sets `VERSION`, `OCI_VERSION`,
`COMMIT`, `REVISION`, `BUILD_DATE`, and `OCI_OUTPUT_DIR`, then expects
`<arch>.oci.tar` in that directory. Keep those target names, variables, and
file names stable, and keep the binary's version string the same as in the
native archives.

The final stage is distroless: it has no shell, so create files and directories
in the build stage and copy them in. The default target is the stock image. The
`compose` target adds the first `config.toml` for `deploy/compose`.

To export both archives locally, use a builder that can write OCI archives for
both architectures, such as a `docker-container` builder:

```bash
docker buildx bake oci
```

The archives go to ignored `dist/` unless `OCI_OUTPUT_DIR` names another
directory.

### Releases

Release creation and publication belong to the central distribution pipeline;
follow its operator instructions and review release notes before approving
publication. Production documentation deploys also run there. Ordinary CI,
local builds, installers, and the documentation build stay in this repository.
Post-tag changelog entries land in a documentation-only pull request as
described in
[How do I deploy documentation?](../README.md#how-do-i-deploy-documentation).

## Design and documentation updates

For every material design change:

1. Distill local Superpowers specs, plans, and reviews into the relevant
   internal living design page with current mechanics and rationale before
   opening or updating the pull request.
2. Update public architecture when the user-visible model or boundary changes.
3. Update CLI/API references and examples when a contract changes.
4. Keep planned public behavior inside explicit planned callouts.

Keep the working documents in ignored `.superpowers/`; they are not PR
deliverables. The [documentation workflow](../README.md#what-happens-to-specs-and-plans)
describes how to preserve useful decisions and retire the working material.

Do not add a historical decision ledger. Git records prior versions; the
working tree should let a new contributor understand the current system without
replaying them. Keep work, ordering, blockers, and acceptance state outside
the design documentation; these pages carry resulting capability and durable
rationale.

### Test run time

`make test` and `make test-pg` run `go test` through
`scripts/with-test-tmpdir.sh`. When `TMPDIR` is unset, on Linux it points it at a private
directory under the memory-backed `/dev/shm`, because tests sync many small
files and a disk makes each sync wait. The tests still make every sync. The
directory stays the same between runs, so `go test` can reuse cached results.
The wrapper also names a new directory in `DOCBANK_TEST_WASM_CACHE_DIR`. The
`TestMain` of each package whose tests render PDFs calls
`pdfproduction.ShareCompiledCodeFromEnv`: the first test process compiles PDFium there
under a file lock, and the other processes load the compiled code. Add the
call to a package whose tests start rendering PDFs. The CLI tests share one built
`docbank` binary the same way.

On macOS, that call also makes the test process run PDFium with wazero's
compiler, even when no directory is named. macOS releases use wazero's slower
interpreter, because the hardened runtime blocks compiled code. In
`internal/pdfproduction`, `TestPDFiumInterpreterModeRenderTextAndVerify` renders,
reads text and verifies a PDF with the interpreter on every platform, and
`TestWazeroRuntimeConfigForOS` checks that macOS selects it. CLI tests that run
the built `docbank` binary also use the interpreter on macOS.

To run selected tests, pass packages and a Go test name pattern, for example:
`make test TEST_PACKAGES=./internal/store TEST_RUN='^TestImportMetadata'`.
Use the same variables with `make test-v` for verbose output.

A package whose tests cannot call `t.Parallel`, because they change
environment variables, the working directory or other process-wide state,
calls `packagetest.RunShards` from `TestMain`. It runs the top-level tests
in several child processes of the test binary, one test at a time in each,
and relays each test's output whole. A `Split` lets the children share the
subtests of a test that dominates its package. Add a package to it when its
serial tests set the length of the suite. A `-run` pattern that selects
subtests, coverage, profiles and benchmarks run in one process.

### Timing checks

Tests never wait on the real clock. A wait on the wall clock passes on a quiet
machine and fails on a busy CI runner.

`make lint` runs kit's `sleeptest` and `deadlinetest` analyzers through the
`kennlint` plugin. Outside a synctest bubble, `sleeptest` reports every
`time.Sleep` and every testify `Eventually`, `EventuallyWithT`, or `Never`.
`deadlinetest` reports `context.WithTimeout`, `time.After`, and timers with a
budget below one second. Never suppress these findings. `make lint` and CI
reject a `//nolint:kennlint` directive that names either analyzer.

Run every wait inside `testing/synctest`, where time is fake and advances only
when the bubble is blocked. When the clock lives outside the bubble, drive the
event directly. Examples are a subprocess, a real socket, SQLite, and the
operating system. Stop the daemon instead of waiting for it to idle out. Cancel
the context instead of letting a deadline expire. Make a fake block until the
test releases it. To show that something does not happen, check the condition
that prevents it, or advance fake time past the deadline inside a bubble.

The analyzers see only Go calls. `scripts/check-real-sleeps.sh`, which `make lint`
also runs, rejects `pg_sleep` and shell `sleep` in Go tests and in test scripts.
In `frontend/`, the `docbank/no-real-waits` lint rule rejects `setTimeout` with a
delay, Playwright's `waitForTimeout`, and `networkidle`. Before checking that
something did not happen, call `settle` from `frontend/src/test-settle.ts`. Use
`fakeDelay` from the same file for a delay on a fake clock. In screenshot
scripts, wait for the state with `expect` or `expect.poll`.

The analyzers cannot read durations in configuration text, such as an
`idle_timeout` written to `config.toml` or PostgreSQL's `lock_timeout`. The same rule applies to them. A
budget of one second or more may bound a hung test, but the test must never
wait for it to expire.

`make lint` also runs kit's `benchtest` analyzer. In a `Test*` function it
reports loops of 1,000 or more iterations, SQL generators of 1,000 or more rows,
wall-clock timing assertions, and process memory probes. Measure speed and
allocations in a `Benchmark*` function instead.

To cover a limit with a small fixture, lower the limit for that test. Give the
code an unexported helper that takes the limit, or a field on `store.Store` or
the runner where zero means the production default. Add an exported
`Set*ForTest` method only when a test in another package needs the override.
Build large inputs with `slices.Repeat`, `bytes.Repeat`, `strings.Repeat`, or
`make`, which the analyzer does not treat as loops.

## Verification contract

Outside the merge queue, repository workflows use GitHub-hosted runners. The
main CI workflow uses Ubuntu 26.04 for Linux jobs and Windows Server 2025 for
Windows amd64. Windows arm64 uses `windows-11-vs2026-arm`. Each Windows architecture runs four package
shards. Linux, pure-Go and macOS tests run in three shards each:
`scripts/test-go-ci.sh` lists the slowest packages of each shard and deals out
the rest. Shard 1 also runs the one-off checks, the S3 test service, and the
daily cache save. Pull requests and merge groups call `ci.yml` from `main`, so changes to
that workflow take effect for pull requests and merge groups after merge.
Workflow validation runs against the proposed workflow changes.

`CI gate` in `ci-pr.yml` uses Namespace for every event. It checks the CI
run's result and preserves schema records from the pull request or merge-group
base. It runs on the Namespace profile `namespace-profile-linux-1cpu` so
it does not wait in the GitHub-hosted queue after CI finishes. That profile
uses Namespace's
[Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels),
which disables workload access to Namespace features and APIs; GitHub fork
approvals, token permissions, and secrets remain separate controls.

### Merge queue checks

Merge queue jobs run on Namespace, because one job that waits for a hosted
runner can hold the queue past its 60-minute limit. Give every job that runs on
`merge_group` the same `runs-on` expression as `docs` in `ci.yml`. Other events
stay on hosted runners to limit cost. Both Linux profiles are Ubuntu 24.04, not
26.04. Pull request checks do not exercise this path; test a change to it on a
temporary branch that replaces the event checks with constants, then start
`ci.yml` manually.

`test` and `lint` use `linux-8cpu`, which has 16 GB of memory like a hosted
runner, because they run out of memory on `linux-4cpu` (8 GB). `test` also keeps
Go to four packages at a time; the default of one per CPU runs out of memory on
`linux-8cpu` too. Low memory can also appear as `package source changed after
preflight` or `package_reference_unsafe` in package tests: Namespace's overlay
file system can renumber directories when the kernel reclaims memory, and
package imports treat a renumbered directory as replaced.

Every PR runs the full CI suite before it can join the merge queue, and every
push to `main` runs it again. A merge group therefore runs only the Linux checks
that catch integration breakage between separately green PRs:

- `test` (`Linux tests`): the full Linux CGO Go test suite, Huma API contract
  check, Unix installer syntax check, S3-compatible service tests,
  SQLite schema-contract (`TestStorageSchemaVersionContract`) and
  released-schema upgrade tests, the embedded PostgreSQL migration-chain check
  (`TestEmbeddedMigrationChainValid`), and the embedded `modernc` restore check
  without FTS5 build tags.
- `lint` (`golangci-lint`): timing-suppression check and `golangci-lint` for
  Linux, Windows, and macOS in one run. On Windows and macOS it lints the
  packages that differ there and type checks the rest.
- `frontend` (`Web application`): formatting, lint, type checks, kit-ui checks,
  screenshot checks, Vitest unit tests, and production build.
- `report-export-browser` (`Browser ...`, two parts): Chromium end-to-end checks
  against the built frontend and real daemon.
- `docs` (`Public documentation`): strict docs build, bridge contract tests,
  and docs-site browser checks.
- `released-schemas` (`Released storage schemas`): comparison of release-named
  schema fixtures with their tags.
- `CI gate` (in `ci-pr.yml`): verifies CI success and preserves base schema
  records from the pull-request or merge-group base.

Test jobs run `go vet`, and Windows also `go build`, only on pushes to `main`,
where they fill the Go caches for every job. On pull requests and in merge
groups, `lint` runs the same `govet` checks for Linux, Windows, and macOS, and
`go test` reports code that does not compile.

`release-commands` (`Released commands`) runs only on pull requests that change
the README, public docs, the website, an install script, or the CI workflow.
Changelog edits do not start it. It compares the docs with the latest release,
so a new release can change its result.

Merge groups skip `postgres` (PostgreSQL 16 and 18), `purego` (pure-Go SQLite
with `CGO_ENABLED=0`), `macos`, and `windows` (all eight amd64 and arm64
shards). Those jobs still run on every PR and on every push to `main`.

Two PRs that claim the same unreleased SQLite storage schema version or
PostgreSQL migration number can merge without a Git conflict. The merge queue
still catches both: `TestStorageSchemaVersionContract` and `Preserve base
schema records` reject conflicting or modified SQLite schema records, and
`TestEmbeddedMigrationChainValid` in `Linux tests` rejects duplicate or gapped
PostgreSQL migration numbers. Semantic PostgreSQL schema/migration equivalence
against `schema.sql`, pure-Go SQLite runtime differences, and platform-specific
runtime failures on macOS or Windows rely on PR CI and `main` CI; a break that
only a skipped suite catches surfaces in `main` CI after the merge.

When adding a CI job, decide whether it belongs in merge groups or only on PRs
and `main`. A job skips merge groups when its `if` includes
`github.event_name != 'merge_group'` (using `*go-changed-outside-queue` for
Go-only jobs). Branch protection requires `CI gate` and the separate
`Sibling pins on main` check, not individual jobs inside `ci.yml`, so these
changes need no ruleset update.

Go test jobs run `go test` through gotestsum, which the module pins as a Go
tool. A failed test fails the job without a retry, because a retry runs the test
alone and hides a failure that depends on test order. The untagged modernc
restore test is not shuffled and still retries up to two more times. Go jobs
upload the `gotestsum/*.json` reports on every run, and Linux, pure-Go, and macOS
jobs list the ten slowest tests per report in the job summary. Reports use the
`gotestsum-<suite>-attempt-<n>` artifact name and stay for 14 days.

These jobs and `make test-pg` run tests in random order. A failed package names
its seed as `(-test.shuffle <seed>)`, and the JSON report records every
package's seed. A job rerun gets a new seed, so a test that fails only in some
orders can pass then.

In CI, Vitest and Playwright also retry a failed test up to two more times and
write JSON reports under `frontend/test-results/`. Each test step uploads its
report as the `vitest-<suite>-attempt-<n>` or `playwright-<suite>-attempt-<n>`
artifact for 14 days, whatever the result. A test that passed only on a retry
has Vitest status `passed` with failure messages, or Playwright status `flaky`.
The report-export browser check still requires one unretried pass.

Go test workflows set `GOTRACEBACK=all` for crashes. When diagnosing a hang, call Kit's `stacktest.Dump(t)` before failing an expired wait to log every goroutine's stack.

CLI redaction verification tests run in separate test processes because the PDF worker's 1 GiB RSS ceiling counts all memory in its process. Each child keeps the real PDF checks and the qualified memory limit.

The native PDF engine reclaims retired runtime memory after each page while holding its exclusive backing lease. This keeps decoded module metadata from accumulating between pages under the same RSS ceiling.

Documentation browser checks use Microsoft's public Playwright image matching the installed `@playwright/test` version.
The LibreOffice PDF proof runs in a GHCR image built from `.github/docker/render-pdf/Dockerfile` and tagged by that file's hash.
The Render PDF image workflow (`render-pdf-image.yml`) publishes missing images on `main` pushes or a manual run from a trusted branch, then runs the proofs.
Only its publishing job requests `packages: write`. Update the Ubuntu digest to refresh the installed packages.
Pull requests call `render-pdf.yml` through `render-pdf-pr.yml` with `contents: read` and `cache-mode: read`.
Image lookup is anonymous. If a recipe's image is missing, publish it with the Render PDF image workflow from a trusted branch containing that Dockerfile, then rerun the proofs.
The browser proofs still install Poppler, util-linux, and Chromium on their runners.
The GHCR package must be public so fork pull requests can reuse the image.

Go jobs restore build and module caches through `.github/actions/go-cache-restore`
by group: Linux CGO, Linux pure-Go, Linux with the race detector (PostgreSQL jobs), macOS, lint (with the golangci-lint analysis
cache), and each Windows architecture. Only `main` pushes save, once per group
per day (the lint group: per hour), from one job per group; before it saves, a sharded job
compiles the other shards' tests. Pull requests restore
without saving so they cannot evict `main`'s caches from the repository quota.
Before each save, the owning job retains the build action records it used and
their referenced outputs, including executable directories. It does not trim the
golangci-lint cache: a run without changes reads only part of the results that the
next change needs, and golangci-lint deletes results unused for five days itself.
Trimming reads Go's v1 action records and rejects unknown record formats.
The job rebuilds the module cache from restored downloads through a local file
proxy, dropping stale versions while retaining the current `go.mod` graph,
modules and tools requested by the job, checksum-database records, and the configured proxy fallback.
An exact cache hit skips this preparation and trimming. Trimming first appears at the next new key.

Owner saves keep the `GOMODCACHE` archive path and remove expanded module
sources with `go clean -modcache`, preserving the `cache` subtree.
Every restore ends with `go mod download` to expand module sources before
the first build or test step. Existing archives keep restoring under the same
cache version. Older workflows reading new archives expand modules in their
first Go step.

Windows jobs put `GOCACHE` and `GOMODCACHE` under `D:\a\_temp`. If D: is
missing on ARM64, setup initializes only a raw `Microsoft NVMe Direct Disk v2`
disk and mounts it as D:. A setup failure logs a warning and keeps both Go cache
paths unchanged. Changing cache paths creates a new cache version, so the first
restore at the new location misses until a `main` push saves it.

Windows jobs also set `TEMP` and `TMP` to `D:\a\_temp\tmp`, so `t.TempDir`
and every test vault use the local disk. The default `TEMP` is on C:, the
runner's network-attached OS disk. While other test packages write, its flushes
average tens of milliseconds and sometimes stall for several seconds. Durable
vault writes flush on every upload and commit, so those stalls add up and fail
tests on timeouts. Setup grants that directory only the user, SYSTEM and
Administrators, as the default `TEMP` does, because private-file checks reject
files that inherit D:'s broader access. Without D:, the job logs a warning and
keeps the default.

Repository commands are defined in `AGENTS.md` and the Makefile. The important
design-specific checks are:

- every Go build, test, and lint uses the `fts5` tag; the complete suite must
  pass with both CGO SQLite and `CGO_ENABLED=0` pure-Go SQLite, as required by
  `AGENTS.md`;
- Linux, macOS, and Windows exercise the real daemon and vault lifecycle, with
  Windows CI covering amd64 and arm64;
- docs build strictly, publish Markdown counterparts, and exclude this internal
  directory;
- API examples are checked against generated OpenAPI when routes change;
- store tests cover transaction rollback and schema invariants, not only happy
  path handlers; and
- cross-filesystem storage behavior is exercised through Kit rather than
  mocked into a second docbank implementation.

## Review posture

Review against Docbank's [trust boundary](../architecture/integrity.md): local
operation, loopback by default with opt-in authenticated network listeners,
one user, one owner per vault, and personal
archive scale. Focus on authentication gaps, non-loopback exposure, data loss,
incompatible daemons, crash ordering, and incorrect authority decisions.
Multi-tenant controls require a separate product decision.
