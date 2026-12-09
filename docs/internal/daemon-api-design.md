# Daemon and API design

The daemon owns a standalone vault. Every CLI data command and standalone
agent integration uses its HTTP API. Go applications can instead own a
separately rooted [embedded vault](../embedding.md).

This page owns contributor guidance for daemon and API changes. The public
[daemon guide](../architecture/daemon.md) owns lifecycle and discovery behavior;
the [HTTP API reference](../architecture/http-api.md) owns routes, wire fields,
preconditions, and errors.

## Sole vault ownership

`docbank daemon run` takes the portable vault lock exclusively and without
waiting for another owner. It holds that lock while opening SQLite and the Kit
blob store, cleaning staging files, and serving requests. Follow the exact
[startup and shutdown order](../architecture/daemon.md#lifecycle) when changing
this path.

The lifetime lock proves startup cleanup cannot race another writer. A second
daemon fails immediately because waiting on a lock held for another daemon's
entire lifetime would only hang.

Data commands call `daemonconn.Ensure` and never import store-opening code. Status
and stop are discovery-only so they can find an incompatible daemon without
starting a replacement. Start, restart, and auto-start share one convergence
path under an external per-user launch lock; they replace a daemon whose
version or protocol revision is incompatible with the invoking CLI. The
launcher must not initialize the vault or open vault-local logs before the
child daemon acquires the target-tree lock.

When a change makes old clients unsafe against a new daemon, or vice versa,
bump the daemon protocol revision even when both development binaries still
report the same version string.

## Startup and shutdown structure

The daemon is an [fx](https://uber-go.github.io/fx/) application run by
`go.kenn.io/kit/lifecycle`. fx builds the dependency graph. The lifecycle
package runs the hooks, so the daemon never calls fx's own `Start`, `Stop`, or
`Run`. `cmd/docbank/daemon_app.go` holds the graph and states the order.

Follow these rules when you add or change a component:

- **A constructor acquires and never starts.** It takes the lock, binds the
  listener, or opens the store, and registers the release next to the
  acquisition. It starts no goroutine that uses what it built. The components
  then stop in reverse dependency order without a hand-written list.
- **Readiness is the first start hook.** It writes the runtime record and
  serves. Keep work out of constructors unless a request could observe its
  absence: recovery that deletes what it finds, validation that must fail the
  start, and state that live queries read. Everything else is a background job.
- **A background job is a declaration.** A constructor returns a `jobs.Job`,
  registered with `components.Job` or `components.JobList`. A job that runs
  only under a condition returns an empty list without it. One start hook after
  readiness resumes the vault's durable work and then hands every declaration
  to the supervisor, in name order. Resuming writes to the catalog, so it
  finishes before store maintenance, a declared job, can hold the SQLite
  writer. Start a job by a call only when a request or another job creates it
  while the daemon runs.
- **One lifetime value owns the root context.** `components.Lifetime` carries
  the context constructors do I/O under and the context background work runs
  under. Do not create another root context for daemon work. Two contexts are
  roots on purpose, because what runs under them outlives the signal that
  begins shutdown: the one request handlers run under, which the HTTP drain
  cancels after the grace period, and the one open-ended response streams run
  under, which the daemon cancels as its first shutdown step.
- **Shutdown has one deadline**, `daemonconn.ShutdownTimeout`. Steps that need
  a limit of their own take a share of it with `context.WithTimeout` on the
  hook's context: the HTTP grace period and ending hosted vault opens. Do not
  add a second deadline that starts when an earlier step ends.
- **Nothing is released under running work.** When the deadline passes, the
  hook that is still running is waited for and no later hook runs. The error
  names the request handlers or jobs that did not return.

The daemon has two graphs. The outer graph owns the process: the vault lock,
config, logging, listeners, the HTTP servers, and the supervisor. The inner
vault graph owns the store and everything opened over it. The split exists
because a store written by an older release must be upgraded before it can be
opened, and the daemon answers status requests while the upgrade runs. The
upgrade is a background job that builds the vault graph when it finishes.

`internal/components` holds the constructors the daemon shares with the
[embedded vault](../embedding.md): the vault root, the catalog, blob storage,
the processing upload directory, and the processing jobs. Add a part there
when both hosts run it, and give `components.Host` a field for what differs
between them.

The job supervisor runs its jobs in a `lifecycle.Workers` group, which starts
them, recovers and logs a panic or a failure, and joins them. The supervisor
adds unique names, the status that `GET /api/v1/jobs` returns, the busy flag
and error a running job reports, and the parking that lets `Settle` drive
polling workers in tests. The supervisor records a job's final status in the
same step that releases `Settle`, so a caller that settled reads it. A transient
job runs in the group under its kind and a number, because the group keeps a
record for every name it has run and a transient job's own name is unique to
one request. A shutdown that runs out of time names the job that way, and the
log line of a failed transient job carries the job's own name in its error.

Each graph has a test that validates it without running a constructor
(`fx.ValidateApp`), so a missing provider fails in a unit test. Tests of
shutdown order run the real hooks against synthetic jobs on fake time.

## Runtime record and trust boundary

Docbank is a single-user local service. `$DOCBANK_HOME` is private to the
current user (0700 on Unix, a restricted DACL on Windows), and every process
runs with that user's privileges. The real integrity threats
are crashes, stale process state, PID reuse, accidental damage, and serving an
object whose identity is false—not an adversary already able to rewrite the
user's vault.

The runtime record contains PID, Kit process identity, endpoint, build version,
protocol revision, shutdown token, and effective API key. Process identity prevents
a stale record from targeting a reused PID. The record is runtime state, not
archive state.

The daemon always has an API key. An empty configured key means generate a new
per-run key and publish it in the same-user runtime record; it never means
unauthenticated. Binds default to loopback. An explicit non-loopback IP
requires a configured key and opts into trusting the selected network with plaintext credentials and
content. Host validation accepts explicit authorities without treating a
wildcard
bind as a wildcard Host. Server-path ingest remains loopback-peer only.

Auth-exempt health, ping, docs, and OpenAPI routes establish discovery and
contract access only. Every data route and the hidden shutdown route requires
the effective key; shutdown additionally requires its token.

### Browser key login

A configured `server.api_key` enables key login. The server exchanges it for
existing scoped web-session and upload-proof credentials and a shared HttpOnly
instance cookie. The key is never echoed, persisted
in the browser or used for subsequent vault requests. Tab credentials stay in
page memory. Login and logout leave other tabs and the shared cookie intact.
Sessions expire after an absolute configured lifetime or daemon shutdown.

`public_origin` owns browser authority. HTTPS is required remotely unless the
operator explicitly trusts a private network; loopback HTTP remains available.
Canonical origins normalize hostname case, IP literal spelling (including the
browser's hexadecimal spelling for IPv4-mapped IPv6 literals), and numeric
ports before removing the scheme's default port. Configuration rejects hosts
that browsers would rewrite or refuse: a host whose last label is a number must
be a dotted-decimal IPv4 address, so `127.1`, `2130706433`, `0x7f.0.0.1` and
`archive.example.123` fail at startup. It also rejects authorities the server
Host allowlist cannot match, such as a trailing dot. With `public_origin` set,
every shared-listener request passes an exact Host allowlist before API-key
authentication, including health and static routes. The allowlist contains the
public and concrete loopback backend authorities plus `allowed_hosts`; proxy
headers never select authority. The public authorities are also added to the
server Host allowlist, which applies with or without `public_origin`. Without
`public_origin`, key login adds no Host restriction, and key-login tabs are
still bound to the loopback web origin.
Browser mutations require the exact public Origin. The tab token travels in a
custom header that cross-site pages cannot send without CORS, which Docbank
never grants, so a separate CSRF token would add no authority check. Reads
reject a supplied foreign Origin. Protected responses use
`Cache-Control: private, no-store` and vary on `Cookie` and
`X-Docbank-Web-Session`.

Login has no failed-attempt lockout. The master key is accepted on every API
route, so a login-only limit would not slow guessing, and a shared counter
would let any unauthenticated client lock the operator out. Instead,
`public_origin` requires a `server.api_key` of at least 32 characters.

The web UI uses `crypto.getRandomValues` for UUIDs in explicitly trusted
private-network HTTP contexts, where `crypto.randomUUID` is unavailable. It
prefers SubtleCrypto for SHA-256 and uses the bundled Noble implementation as
the fallback.

The shared cookie is host-only and `HttpOnly`; its name is derived from the
canonical origin because browsers do not scope cookies by port. Tabs at one
origin share it, while daemons on the same host at different ports keep
independent cookies.
The cookie alone has no authority. Each authenticated request also needs its
scoped tab token and unexpired tab state. Upload WebSockets check the tab
authority and exact origin as well as the existing independent upload proof.
Upload authentication messages are limited to 4096 bytes. Oversized messages
complete a WebSocket close handshake with status 1009 before socket cleanup.
Existing `docbank web` fragment sessions retain their random per-daemon origin
and daemon-lifetime authority.

Raw login and session-management routes are described in OpenAPI. Login reveals
no vault data before authentication. Management lists only IDs and dates and
requires master authority. Expiry and revocation use the registry's cancellation
and owner callbacks to end uploads, exports, package imports and prepared reads.
Shutdown drains callbacks that already started before the server returns, so
the daemon keeps storage open until owner cleanup finishes. The browser ties API
errors to the tab session that issued each request and ignores a delayed 401
from an earlier sign-in; destroyed dialogs ignore their pending responses.
There is no authentication state file or storage-schema change.

## Node identity, paths, and revisions

Node IDs are stable. Paths are mutable names that can be reused. Single-node
responses expose paths for display, but a trash response intentionally carries
the pre-trash location as recovery context; it is no longer an address for the
trashed node.

ID-addressed move, trash, and restore require `If-Match` with the revision the
client evaluated. The precondition is checked inside the store transaction.
Stale state returns 412, missing preconditions return 428, and malformed or
negative values return a validation error. Revisions are per node rather than
global so unrelated tree changes do not invalidate an agent's work.

Path move and trash are a different contract. They resolve the source and
mutate within one transaction, eliminating a resolve-then-act race. They mean
“operate on whatever this path names when the transaction begins” and therefore
do not accept a client revision.

Do not add a path mutation that resolves through a separate preflight query.
Use an ID plus revision for read-modify-write or add a transactional store
operation for one-shot path intent.

`POST /api/v1/nodes/{id}/provenance` is an ID-addressed metadata mutation. It
requires the node revision in `If-Match`, runs on the fast HTTP mutation side of
the operation gate, and appends an immutable fact plus a generic ingest in one
store transaction. `original_path` is opaque evidence, so the daemon never
opens it or treats it as retained content. An optional `supersedes` value must
identify an active caller-supplied fact on the same node; the earlier fact
remains immutable. Operational ingest facts cannot be superseded because
re-ingest uses them for idempotency. Store writes and audit replay enforce
the same restriction.

File-node wire representations expose the catalog's lowercase SHA-256
`blob_hash`; stable node identity and immutable content identity are separate
on purpose. A content response sends that expected identity before the body
and computes an RFC 9530 `Content-Digest` trailer while streaming actual bytes.
Do not substitute the catalog value directly into `Content-Digest`: corruption
would turn an integrity field into a false assertion.

The body is read through Kit's verified-on-EOF stream. Only a successful
terminal read earns the digest trailer; cancellation, corruption, or an early
consumer close releases the stream without implicitly draining it. Code that
publishes or archives these bytes must not treat a successfully opened stream
or a readable prefix as evidence of content identity.

Single-node verification requires `If-Match`, reads through the mixed store,
and checks the node revision again afterward. The second check is essential:
ordinary mutations may run concurrently, and evidence must never silently
change meaning if the node is renamed, trashed, or eventually pointed at a new
content version during a long read. Physical pack maintenance remains safe
through Kit's reader lifecycle and does not change blob identity.
Because one blob may still be very large, this route is timeout-exempt like the
vault-wide verifier; cancellation still propagates from the client connection.

## Request concurrency and maintenance

SQLite serializes metadata writes and schema/store invariants choose the winner
of name or cycle races. Ordinary mutations may run concurrently.

Maintenance needs a stronger boundary because GC and verify span database and
filesystem observations. The in-process gate has shared mutation and exclusive
maintenance sides:

- create, ingest, move, trash, and restore take the shared side;
- trash empty, GC, and verify take the exclusive side.

Once maintenance is running or waiting for in-flight mutations, a new HTTP mutation returns
`503 maintenance_busy` instead of waiting indefinitely. Daemon-owned
background jobs keep the blocking shared-side behavior so a transient
maintenance pass does not permanently fail durable work. Maintenance is exempt
from the ordinary request timeout because a personal archive scan may
legitimately be long. The gate is not the vault lock; the daemon already owns
that lock for its lifetime.

Any new endpoint that changes reachability or physical content must be placed
on the correct side of the gate. Read-only metadata and content streams do not
need it unless their contract requires a globally quiescent snapshot.

### Export release and downloads

The export worker coordinates archive deletion with download leases. A lease
keeps an archive available for an outstanding ticket or active download.
`Worker.Release` and `Worker.Cleanup` take the worker mutex before the mutation
gate; lease acquisition and release use that same mutex. This ordering prevents
a new download from acquiring an archive while release removes it. The worker
owns the gate acquisition, so the release route must not acquire it again.

Explicit release authorizes a terminal job inside the store transaction before
removing its archive. It then deletes the job row and recomputes source and plan
retention from their admission deadlines and other jobs. Filesystem deletion
and database commit are not atomic: a rollback can leave a retained job whose
archive is already gone. Retrying release therefore tolerates a missing file.
Release stays explicit so callers can download again or recover after a local
save error. See the [export guide](../usage/export-bundles.md#free-a-finished-job-slot)
for caller-visible errors and recovery.

### Frozen report capture

`Store.MaterializeTermReportFrame` checks the complete selected identity set
and captures search matches in one SQLite snapshot and lexical generation.
A separate preflight read would allow document replacement between validation
and capture. The report service holds `OperationGate.CaptureContext` while
capturing metadata and reading the exact retained text it names. This protects
the content from maintenance without blocking ordinary mutations.

After preparation, counts and date revisions use the captured frame. They do
not consult current documents or hold source content against deletion. This
keeps a report stable without retaining the original files for its lifetime.
The [report guide](../usage/search-exports.md#evidence-and-retention-limits)
owns the separate lifetimes of live handles, saved history, and evidence ZIPs.

## API shape and errors

### Document catalog pages

Document listing normally reads the selected live subtree once per page. Page
selection, previous/next availability, and traversal bounds share the request's
read snapshot. For the first page of an unfiltered path-ascending listing at
`/`, one indexed query reads the root and up to five child folders while checking
for oversized root file names. With at most four live folders, a bounded walk
checks their name and path bounds, then reads file batches until the page is
full. The extra file sets the next-page flag. Larger trees, an overlong file
name, or a child without a current version use the subtree query, which keeps
its bounds error. Processing state and active rendition identities are
loaded for the returned documents. Continuation flags compare against those
documents' first and last sort keys, so deleting or moving a cursor's original
row does not restart traversal. Subsequent requests read current state rather
than retaining the earlier snapshot.

Resolving selected summaries follows only the requested nodes and their
ancestors to the vault root, sharing one path lookup per parent directory.
Every node, current content version, and path must
still match, and every ancestor must be live. The bounded batch resolves in one
read snapshot and preserves request order; any stale identity rejects the whole
batch. The same file-name, path-byte, and depth limits apply without traversing
unrelated subtrees.

Processing-state lookups use the content-version index on rendition job
waiters. They consider only waiters for the selected version, then choose the
job with the latest update time, breaking ties by job ID. Store bootstrap adds
the index to existing vaults on open; query results and job history are unchanged.

### Content-hash references

`GET /api/v1/content-references` and `docbank document refs` return retained logical
versions of the selected content, including history and trash. The lookup
counts and orders matching version identities before loading full metadata,
checksums, and live paths for the selected page. Both the total and page come
from one SQL statement, so a concurrent content replacement or trash operation
cannot split their view of the vault. Counting and ordering still depend on the
number of matching versions; metadata and path projection are limited to the page.

### Duplicate-content pages

`GET /api/v1/duplicates` groups live current documents once per page request.
The exact group and reference totals and the selected page share that grouped
relation. Each live current file contributes at most one row because the current
version and blob joins use unique keys. Counts use that guarantee directly
instead of deduplicating node IDs. An empty or exhausted page still returns
the population totals.
Reference paths and collection previews use the same read transaction as group
selection, so concurrent replacements or trash operations cannot split the
response across snapshots. One metadata query selects at most sixteen references
per group through bounded content lookups, then loads their node and
current-version metadata together. It does not rank every member of a large
group to build the preview. The page resolves all selected paths in one query
and all collection previews in another, preserving per-node ranks and exact
totals. Collection membership is restricted to those references before ranking;
unrelated imports do not enter that work. Grouping cost still grows with the live population.
The [search guide](../usage/searching.md#find-documents-with-identical-content)
owns eligibility, ordering, and preview limits.

### MCP response budgets

MCP success results carry the payload as both JSON text and structured content.
`boundedToolSuccess` checks the encoded result against the 1 MiB response limit;
checking the payload alone would miss the second copy and JSON escaping.
Report date reads request 256 KiB pages to leave room for both forms and
protocol metadata. The report pager returns whole evidence items and a cursor
to the first item that did not fit. It does not shorten quotes to fit a page.
See the [MCP report guide](../usage/mcp.md#frozen-search-reports) for continuation
and client limits.

### Photo browsing and preview reads

`POST /api/v1/photos/assets/query` accepts a strict QueryV1 `query`, coverage selection, a page size, optional `cursor`, `snapshot_id`, `stacks`, `projection`, and `hidden` flag. Ordinary pages allow up to 250 rows. `projection: "map"` allows up to 1,000 rows per page. Hidden queries require a current unlock and bind that visibility in the cursor. The shared query resolver and compiler evaluate ordinary predicates against each current live member and photo metadata predicates against the selected display file. Store projects those matches to included assets with a live display member. The first live page counts the entire population in the same lexical-generation read snapshot; signed cursors retain that total for later live pages. Sorting starts from indexed capture, import, name, modification, size or media-type keys, then checks only each candidate asset's members. Capture sort keys and local capture dates are projected once from validated source metadata. Optional content duplicate collapse runs after photo scoping and before asset projection.

`POST /api/v1/photos/assets/flags` accepts up to 20,000 asset IDs and returns one flag row per live, visible, included asset. A missing ID means the asset is unavailable.

Display facts come from the persisted display file. Capture keys call `document.EventAxisKey` through the shared query adapter registered in both SQLite drivers. Capture evidence retains its precision and explicit or omitted timezone. Missing, unreadable or out-of-domain capture keys sort last. Asset UUID breaks equal keys in ascending order. Keyset cursors bind canonical intent, dependency revisions, coverage and page size through the existing document cursor signing service.

Lexical relevance returns one bounded page without a continuation cursor. Semantic and hybrid retrieval freeze ranked membership through `QuerySnapshotService`, with shared admission limits, a thirty-second build deadline, and session ownership. These searches use relevance descending. Responses carry `snapshot_id`, `member_hash`, and an optional offset cursor. Continuation sends both `snapshot_id` and `cursor`; the service checks the query fingerprint, coverage, page size, and projection, then hydrates current display facts in frozen asset order. An empty cursor with a snapshot ID reopens its first page. Missing, expired, or revoked snapshots return `snapshot_gone`. Responses report `requested_mode`, `actual_mode`, `fallback_reason`, `truncated`, and `coverage_incomplete`. Visible metadata fallback also freezes matching membership in a snapshot under the shared admission limits, with up to 250 ranked matches per page before whole-stack expansion. Selection, export, albums, and Cull use the captured asset IDs whenever the view holds a snapshot. Hidden always uses live lexical fallback with `hidden_photos`. Other live sorts keep signed keyset paging.

With `stacks: true`, capture-time pages include whole bursts and may exceed the page size by 499 frames. Relevance groups returned matches at each burst's best-ranked member. Ranked snapshot pages hydrate every live display row of each intersecting captured stack, with its chosen representative first at that position. Continuations can repeat member IDs; the browser deduplicates them. Map ignores stacks.

`GET /api/v1/photos/assets/{asset_id}/previews/{generation_id}` checks included live display membership and the exact retained generation in one read transaction, then either returns `304` for a matching generation validator or reads and verifies the complete bounded JPEG bytes. Both success responses use the generation ETag. Visible previews use `private, no-cache`; hidden previews require a current unlock before ETag handling and use `no-store`. Responses vary by Cookie and credential headers. A byte response also includes Content-Digest, exact length and `nosniff`. Recipe discovery reads recorded outcomes without generating derivatives. Missing is absence; ready, unsupported and failed remain separate states.

Browser sessions additionally allow hidden-state GET, setup/change/disable/unlock/lock POSTs and asset hide/unhide POSTs, with empty query strings. Reset requires the API key.

Hidden state uses the vault-wide passcode and an HttpOnly, SameSite=Strict loopback cookie that lasts the configured unlock lifetime, five minutes by default. Unlock records passcode failures in a storage transaction so directory audit preserves read access. Store keeps session digests and expiry times in memory; lock and browser-session revocation clear them. State reports server-relative seconds beside each deadline. Authentication changes serialize session creation and revocation. Five failures within sixty seconds persist a five-minute lockout; sessions clear at restart and stay outside backups. Hide/unhide use asset revisions and receipts. Disable atomically unhides assets; reset retains flags. Locked Photos readers and mutation responses conceal hidden graphs. Album summaries retain hidden membership in `member_count`, count only visible members in `included_count`, and omit hidden explicit covers while locked. Cover selection requires the same authorization. Documents remain accessible and their snapshots stay valid.

A browser window that has opened Photos queues a keepalive lock on tab hide after pending Hidden writes, including an in-flight unlock, and reports failures with Retry lock in any workspace. Hidden stays concealed until a lock succeeds. Page close sends an immediate keepalive lock and, when Hidden writes are pending, queues another after them; closing during an unlock remains best effort. The active Library or Hidden view polls hidden state. A failed state read conceals that view and disposes its preview cache while retaining its photo model. Successful status validation refreshes concealed photos before redisplay; unchanged successful state clears only the read error. On return, Library and the open album's photo list reload. The Albums index keeps its album list. HTTP 401 follows the shared browser session-expired path.

`POST /api/v1/photos/assets/{asset_id}/preview` uses the global mutation gate with a 30-second request timeout. Stale display admission returns `409`; a display change during production returns `404`. Timeout or cancellation returns `503 photo_preview_unavailable` with the corresponding interruption message.


### Photo graph routes

Photo endpoints are daemon-only typed routes over the store's graph authority.
Browser sessions expose hide/unhide; the graph decisions below require the daemon API key. Asset reads
accept an asset UUID or a member node ID and return the resolved display
pointer, source, revision, ETag, and at most 256 members. Create and promote
accept live file nodes; attach, detach, exclude, display, and settings use
`If-Match` and `g.mutate` so the revision check and response are one mutation
boundary.

The route layer carries node IDs, UUIDs, roles, and ETags. It does not classify
media, choose displays, validate sidecar locality, or repair purge state.
Those decisions belong to the store policy. Generated clients validate
identity, ETags, and response bounds without reproducing the policy.

MCP always exposes photo inspection. Photo mutations are construction-time
opt-in through `docbank mcp --allow-photo-edits`; each write makes one daemon
request and treats ambiguous transport failure as an unknown outcome. Display
and settings writes remain HTTP and CLI operations.

Grouped camera imports run as `storage_operations` rows of kind
`photo_import`. `POST /api/v1/photos/imports` requires a configured background
supervisor and rejects its absence before recording work. It records the source
root and virtual destination as the request. The route returns its accepted
operation id even if the configured supervisor cannot start the worker
immediately. The worker hashes every
discovered file before one settle wait outside the mutation gate. Preparation
polls operator cancellation on a 100 ms cadence, with an immediate check
before destination mutation. It completes the group already in progress before
it stops.
Each group holds the gate while it copies bytes, compares the copied hashes,
and rechecks every source before committing its transaction. Matching uses
scanned members and their current duplicate owners. Progress contains counts;
the final receipt includes every scanned ambiguity. Added, skipped, changed,
failed, and ambiguous counts, cancel, retention,
and restart resume all come from the storage operation lifecycle. Status and
cancellation use the shared `/api/v1/jobs/{operation_id}` routes; there is no
photo-specific read or cancel route.

`GET /api/v1/jobs` reports `status` for the worker's lifecycle and `busy` for
task activity. A running worker can be waiting for work. Workers report activity
at task boundaries; durable storage operations are busy only while running.

Lane controls persist in `lane-controls.json` beside `docbank.db`, outside the
SQLite schema and metadata JSONL. A missing file or lane means unpaused with
concurrency 1 and revision 1. A malformed file fails control reads and writes;
unknown fields are ignored so a file from a newer release still reads.
Restore keeps controls until database publication. Completion and startup
recovery reset and sync them before clearing the recovery marker when the
replacement database is visible. A rollback preserves the original controls.
`GET /api/v1/jobs/lanes/{lane}`
reads settings; `PUT` requires `If-Match` and the complete `paused` and
`concurrency` settings. Only `derive:visual-previews` accepts concurrency changes,
bounded to 1 through 4. Storage-operation kinds accept pause and resume with
concurrency 1, preserving each existing queue's concurrency.

Preview admission runs before each target in the existing backfill page. Its
owning loop collects results and maintains retries and its cursor. A failed
control read keeps the cursor, so the page is listed again. Lowering the limit
finishes active targets before admitting work under the new limit.
Placement checks before claiming and between objects; imports check during
preparation and between groups, outside mutation gates. Pausing a running
operation defers it cleanly, preserves progress, and waits in the same supervised
run. Resume reclaims the operation and continues that pass. Admission checks
cancellation before reading lane controls, so cancellation works even when
`lane-controls.json` is unreadable. A failed control read holds the lane
paused: it defers the operation, preserves progress, and records the reason as
the queued operation's error. The same run clears it and resumes when controls
become readable. Shutdown leaves the operation queued for restart
resume. A waiting photo import releases idle-shutdown activity.
Recovery admission precedes publication, whose existing cancellation fence stays
authoritative.

Job listing includes control capability, paused flag, and applicable concurrency
and control revision. An unreadable control file leaves the listing available,
without control fields, and sets `lane_controls_error` so operations stay
discoverable and cancellable. Kind or supervisor name identifies the lane.
Rendition, embedding, export, and maintenance jobs remain read-only. Lane-control
reads require the daemon API key. Browser sessions read settings through
`GET /api/v1/jobs` and may `PUT` supported lanes without query parameters.
Existing operation routes own cancellation and receipts.

Similar-document reads use the processing service and store authority through
`POST /api/v1/search/similar`. Keep query encoding and provider authorization
outside that call path. The store owns source validation, fenced membership,
content grouping, and the final manifest check. Daemon and browser clients
validate the receipt before rendering it. See the
[wire contract](../architecture/http-api.md#similar-documents).

Huma route definitions generate the OpenAPI contract used by agents and client
generation. Request/response wire types live in `internal/api`; the internal
CLI client shares them so contract drift fails at compile or test time.

Store sentinel errors map to RFC 7807 responses with a stable `code`. Clients
branch on the code, not human detail. Adding a store error normally requires:

1. defining or preserving a typed sentinel;
2. mapping it in `internal/api/errors.go`;
3. mapping it in `internal/daemonconn` when the CLI needs typed behavior;
4. documenting the public code; and
5. testing the non-2xx response envelope.

Huma's own request errors, such as validation and parsing failures, use the
same envelope. A transformer on Docbank's Huma APIs rewrites them, and the
per-API schema registry maps `huma.ErrorModel` to `Error` and builds array
schemas as non-nullable to match JSON v2. Neither touches Huma's process-wide
`huma.NewError` or `huma.DefaultArrayNullable` globals, so a Go program that
embeds Docbank and serves `Vault.NewHTTPService` alongside its own Huma API
keeps Huma's defaults for its own routes.

Document search forwards `content_first` through `retrieval.Query` to the store's
lexical search, following the [HTTP search ordering contract](../architecture/http-api.md#coverage-and-source-fenced-search).

Document search accepts `rerank: true` as an explicit opt-in. The daemon checks
the separate provider grant for `query_text_and_excerpt` before it sends the
query and bounded excerpts to ZeroEntropy or Cohere. The searcher revalidates
the source-fenced candidates first. Semantic and hybrid search keep their
query egress fence while checking the reranking grant, so the check never
reenters the same revocation lock.

The response may include one `reranking` receipt. Its outcome is `applied`,
`degraded`, or `skipped`; degraded receipts carry a bounded cause and every
receipt carries the candidate count. The receipt is returned independently of
the optional retrieval trace. The client rejects a receipt when the request
did not opt in, and it rejects a missing or malformed receipt for an opted-in
request. Errors use stable `reranking_unavailable` and `reranking_failed`
codes and never include provider bodies, credentials, query text, or excerpts.

The browser offers Plain words and Query syntax. The TUI exposes Names and
text, Auto, Lexical, Semantic, and Hybrid as processing choices. TUI Auto maps
to Hybrid only when an embedding binding is present; API Auto remains lexical.
Semantic and Hybrid requests require a binding. TUI and web natural searches
send `scope: {"kind":"all_live"}` to select live files on the server using
optional metadata filters. Explicit fenced searches keep their live source
fence with sorted UUIDv4 IDs, an observed count, and a vault-bound fingerprint.
Both paths hydrate only live nodes whose current content version matches the
result.
Clients may send `rerank: true` after base results are available; the daemon
returns a bounded reranking receipt for that opt-in request.

Unmapped internal failures may expose useful detail because this is a local
single-user tool, but secrets, API keys, shutdown tokens, and document content
must never enter logs or error strings.

### Person routes

The daemon exposes the person store through `/api/v1/people`. The existing
list route searches active names by folded prefix. Single-person routes live
under `/by-id/` so they do not overlap the document-people rebuild routes.
Reads return one person snapshot with identities and external UIDs.

Browser sessions can search people, read and create boxed photo faces,
and name, clear, or dismiss a face with its current revision. They can also
clear a whole-photo mark by assertion ID and revision. Naming can create the
person atomically. Face pages carry canonical names and person states from
the same snapshot. Browser search omits people whose only evidence is locked
Hidden photos until unlock; CLI search stays global. Other person management
and face decisions remain daemon-only. Rename, retire,
merge, and split require `If-Match`. Merge also carries the absorbed
revision in the body. Merge and split operation UUIDs replay their stored
receipts. Reads follow a merged person's ID to the survivor. Edits require the
current person ID and return 404 for a merged ID. The store owns membership
validation, revision fences, and binding-epoch changes. MCP exposes person
reads and paged photo-face reads. Edits stay on HTTP and the CLI.

## Ingest boundary

`POST /ingest` names absolute paths on the daemon host. Relative paths are
meaningless to a long-lived process, and non-loopback callers are rejected even
with a valid key because the capability reads daemon-host files. This is not a
remote upload endpoint. Its optional `include` and `exclude` arrays select
source files with one compiled `path.Match`-based policy; exclusion wins and
include rules never prune directories. The streamed and preflight routes carry
the same fields and policy.

The CLI resolves user arguments to absolute paths before sending the request,
preserving shell-relative ergonomics. Partial source failures are returned in
the report while other sources continue.

The ingest request may carry `replace: true` for an opt-in exact destination
policy. The daemon records the destination node revision before reading the
source. Changed bytes create a content version on the same node, equal hash
and size skip without changing stored MIME or history, a live directory fails
before source I/O, and stale or exact-name create races fail the file without
suffixing. The omitted and false values retain ordinary suffixing.

`POST /uploads` is the remote counterpart, but it is deliberately one file per
request. `parent_id` and normalized `name` identify the destination; required
hash/size headers describe the sole multipart `file` part. File granularity
makes success, failure, and retry atomic rather than embedding partially
successful application work inside one transport result.

The raw handler streams directly from `multipart.Reader` instead of using
Huma's decoded multipart input, which pre-parses the complete request into
memory or temporary files before invoking application code. Its OpenAPI
operation is registered manually against the same Huma document. Keep the raw
handler and schema synchronized in one registration function.

The upload handler follows this order:

1. Hold the application mutation gate, then Kit's mutation lease.
2. Ask Kit to durably publish and hash the bytes. This prepared upload grants
   no application authority.
3. Validate the multipart closing boundary and reject extra parts.
4. Insert the blob and node in one metadata transaction.

A digest or size mismatch, or malformed trailing multipart data, can leave an
untracked physical object. It cannot leave a readable blob row. GC reclaims
that residue. A successful retry returns the existing node, so the receipt
continues to identify the same document.

## Manual remote recording publication

`POST /api/v1/media/sources` accepts a JSON reference before any recording
bytes exist. `canonical_url` is the sanitized identity URL. It accepts only an
absolute HTTP(S) URL, stores its normalized identity as bounded digests, and
is write-only. `reference_url` remains the required protected input. Its raw
value and any credential binding stay out of receipts, logs, errors, and
portable metadata.

The service recognizes Cap Cloud locally from the canonical URL. An `https`
URL on `cap.so` or `www.cap.so`, with the default port and an unescaped
`/s/<id>`, `/embed/<id>`, or documented SDK `/dev/<id>` path, uses provider
`cap`. Its origin scope is the
digest of the fixed `https://cap.so` scope, and its source key is the digest of
the video ID, so both hosts, both routes, and every query select one source.
Cap's sharing documentation establishes that share and embed URLs name the
same video. Treating `www.cap.so` as the same service follows the #240 design;
no Cap document states it.
Recognition performs no DNS lookup, HTTP request, or credential resolution.

The service recognizes Loom locally from canonical `https://loom.com` and
`https://www.loom.com` URLs with an exact `/share/<id>` or `/embed/<id>` path.
It keys each route separately because Loom does not document that share and
embed IDs are interchangeable. Loom references use provider `loom`; an
`acquire: true` request is retained as `unsupported` and uses no network
access.

For a recognized Cap URL, `acquire: true` is admitted and retained as an
`unsupported` outcome. Docbank has no acquisition queue, so the caller
continues through the manual artifact path below. Cap's documented Developer
API lists videos, status, deletion, and usage, but has no download or caption
route, and it covers only videos created through the calling developer app. A
received share link therefore has no supported acquisition owner. Every other
canonical URL keeps the generic `url` identity, and `acquire: true` still
returns `503 capability_unavailable`. Recognition makes no claim about a
video's visibility or password state.

Daemon configuration can register a self-hosted Cap origin with
`[media_origins.<name>]`. The processing service canonicalizes the exact root
origin, accepts Cap's `/s/<id>`, `/embed/<id>`, and SDK `/dev/<id>` paths there,
and binds one named credential to that origin. The daemon starts one
`probe:media-origins` job for the documented usage endpoint. `providerhttp` enforces the configured
scheme, host, port, DNS allowlist, SPKI pins, and redirect refusal. Probe
evidence is exposed through the existing media-origins listing. Cap references
remain `access_required` because this slice has no acquisition worker.

The manual path publishes an original through the existing artifact route.
The caller sends one complete multipart request to
`POST /api/v1/media/sources/{source_id}/artifacts` with `kind: "media"` and
the exact original bytes. WAV and MP3 keep their existing rules. A remote
recording may also use an MP4 named `.mp4` with `video/mp4`. MP4 admission is
limited to 20 MiB, 2,088,960 coded pixels, 300,000 milliseconds, and 18,000
frames. The inspector's MP4 byte ceiling, a 1080p-class coded frame, five
minutes, and five minutes at 60 frames per second set these limits. The
handler checks the envelope, declared size, and digest. The processing service
checks the filename, MIME type, and declared size before staging the file. It
then inspects the staged bytes for the container, sample authority, and media
bounds.

The service holds the application mutation gate before the Kit mutation lease.
The store transaction then checks the caller, visible occurrence, remote
source kind, and observed source version again. It seals the core content,
appends or reuses the exact source version, binds only the selected occurrence,
records the `media` input, and writes the operation receipt. A rejected
transaction can leave physical bytes for GC, but it cannot leave catalog
authority.

The original must exist before a caption or transcript artifact can be
retained. A caption uses `application/x-subrip` and the built-in
`supplied-captions` profile. The local `document/mediatranscript` parser keeps
cue timing and styling tags, checks every cue against the measured recording
duration, and records supplied provenance. The existing
`supplied-transcript` profile remains unchanged. Captions retained before this
profile exists need an explicit retry. A transcript reaches a rendition only
after the caller reviews a processing plan, grants consent, and requests an
explicit retry. Status and list reads use the source version bound to the
selected visible occurrence. They filter processing receipts to that same
immutable version, so a transcript for an older recording revision cannot
cover newer bytes. Status and replay derive processing state from the bound
job. The `media-continuations` backfill finishes admission interrupted before a
job was bound and enqueues embedding jobs once a media rendition is published.

Media operation history is indexed by caller, source, and admission time.
Receipt reads start from the requested source revisions, keeping unrelated
source histories out of those lookups. New operations use the same index to
find the latest admission time without scanning the history. Reopening a
current-schema vault creates the index if it is missing.

### Exact media transcript reads

`GET /api/v1/media/sources/{source_id}/versions/{source_version_id}/transcript`
requires `content_version_id` as a query parameter. The handler resolves the
caller-visible source version to its content version and processing profile,
compares them with the request, and reads the active rendition through
`ActiveRendition`, the lookup behind rendition selection. It returns that
build's normalized evidence units after checking them against the build's
evidence checksum. When the build came from a supplied input, that input must
be visible to the requested source version; otherwise the result is
`evidence_state: "stale"` without transcript text.

`evidence_state` is independent of `coverage_state` and `operation_state`.
`ready` is the only state that carries a transcript; `pending` means admitted
work is still running, `unavailable` means no readable retained artifact is
available, and `stale` means the requested tuple or selected authority changed.
The embedded API, daemon connection, generated clients, and
`docbank media transcript SOURCE_ID --source-version-id ID
--content-version-id ID` use this same read owner. The response contains
origin, completeness, omission and truncation flags, and per-unit optional
`time_span` and `speaker` facts.

The additive `media-transcript-read/v1` envelope also identifies `node_id` and
`source_sha256` for the exact current content version after validating the source
binding. A content mismatch or stale coverage returns before that validation,
so these optional identity fields are absent; the contract and requested tuple
remain present. Consumers must invalidate stale text regardless of whether
these identity fields are available. Ready transcripts carry
`build_id`, `profile_fingerprint`, `evidence_checksum`, and, when retained,
`artifact_sha256`. The evidence checksum hashes canonical normalized evidence;
the artifact hash identifies the exact verified retained transcript bytes.
Providers may transform returned text while retaining the original artifact.
Generated speech and timed captions use `media-transcript/v1`; untimed supplied
text uses `supplied-transcript/v1` and also has an artifact hash when retained.
Optional language comes only from a canonical `media-transcript/v1` artifact.
Unknown saved transcript contracts return unavailable evidence without text;
readers reject unsupported response versions.
Neither field is inferred from the sender or the filename.

`speech_state: "complete"` means generated, nonempty, untruncated segment evidence with
no omissions except the field `non_speech_content`. A transcript does not
describe sound effects, so the ordinary `completeness: "partial"` and
`has_omissions: true` remain accurate. Other omissions yield
`speech_state: "partial"`. A bound supplied input or a supplied transcript
artifact yields partial speech provenance, including when no input is bound.
This rule does not assert that speech is missing. A build whose provider reported partial success also yields
`speech_state: "partial"`, even if its retained segments otherwise look complete.
Evidence without a retained transcript artifact also yields partial speech.
Speech readiness does not assert verbatim accuracy,
identify people, or prove silence; empty ASR output fails.

Consumers bind the exact vault/source/source-version/content-version and
original digest to their attachment. They replace cached text when build or
hash identity changes and invalidate derived search/embeddings on replacement,
trash, source revocation, or an unreadable tuple. Re-read current authority
before publishing cached evidence. An old valid build can remain ready while
a new attempt is pending or failed; operation state and evidence readiness
are separate facts. Consumers may deliberately require a succeeded latest
operation before publishing the text. Repeated reads do not create new builds.

Audio jobs use the existing queue capacity and durable admission receipts.
Inspection bounds bytes, M4A metadata, sample ranges, and duration before
upload. The provider binds source digest and capability identity, caps upload
and response bytes, and uses finite request/total timeouts and poll counts.
Cancellation terminates local requests; a submitted provider job may continue
on its service. Restart resumes durable work only under its original matching
authority. Decoder or provider failures never publish an empty transcript.

## Change constraints

- New data commands must be HTTP clients, never direct store callers.
- New mutating routes must choose ID/revision or transactional path semantics
  explicitly.
- New destructive operations need dry-run intent where preview is meaningful.
- New maintenance must be classified against the gate and cancellation model.
- Compatibility changes require a protocol revision bump and old-runtime tests.
- Non-loopback service, multi-user auth, or app-owned TLS would be a product
  boundary change, not a local middleware tweak.

## Backup coverage and cleanup

Snapshot summaries expose optional versioned `coverage` from manifest stats. Historical manifests omit it. Restore proves recorded coverage before publication and restores photo checkouts unbound.

`POST /api/v1/backup/init` returns `{id, path}`. `POST /api/v1/backup/claim` accepts optional `repo` and `fingerprint`. It returns `id`, `path`, `snapshot_count`, optional `newest_at`, `owned`, optional `takeover`, and `fingerprint`. Confirmation sends the preview's `fingerprint`, which binds the claim to the reviewed owner marker and snapshot IDs. Both routes require the master API credential; explicit repository paths remain loopback-only. A claim cannot take another vault's repository.

Ownership and claim failures return HTTP 409 with distinct problem codes:

| Code | Meaning |
| --- | --- |
| `backup_repository_owner_conflict` | The owner marker names another vault. |
| `backup_repository_claim_required` | Unmarked history, or another installation of this vault, requires an explicit claim before capture. |
| `backup_claim_changed` | The repository changed after the claim preview. |

`POST /api/v1/backup/forget` accepts exact `snapshot_ids`, `dry_run`, `allow_empty`, and `force_unlock`. Empty selections return 422; last-snapshot and retained-parent conflicts return 409. Unknown selected snapshot IDs return 404; filesystem I/O failures remain server errors. `POST /api/v1/backup/prune` accepts `dry_run` and `force_unlock`. Both accept the existing repository selection, require the master API credential, and reject browser mutations. Explicit repository paths remain loopback-only. Both routes exempt maintenance from the ordinary request timeout and retain caller cancellation.

Cleanup responses report planned and completed work. Error envelopes retain `backup_forget` or `backup_prune` reports, including partial progress. The daemon client preserves these reports for text and JSON CLI output before returning the original error. Protocol 87 carries these summaries and operations. Protocol 97 carries installation-bound ownership checks and fingerprinted claim operations. Protocol 98 carries runtime backup schedule and Hidden unlock lifetime settings. Fresh-home recovery uses a temporary daemon home and restores into a separate target, then starts the restored vault as described in the [backup guide](../usage/backup.md#recover-on-a-fresh-installation).
