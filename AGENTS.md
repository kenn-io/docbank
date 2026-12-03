# AGENTS.md

Instructions for autonomous coding agents working in this repository.

## Build and Test

- Use GitHub-hosted runners for repository workflows. See the
  [development guide](docs/internal/development.md#verification-contract)
  for CI routing. The `CI gate` job runs on a Namespace profile that uses
  Namespace's
  [Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels),
  which disables workload access to Namespace features and APIs. GitHub fork
  approvals, token permissions, and secrets are separate controls.
- PostgreSQL checks use `DOCBANK_TEST_POSTGRES_DSN` and `make test-pg` against
  a disposable server. CI owns its service container; each test owns and drops
  its database. An explicitly configured but unavailable server fails the test.
  Store query tests use `pgschema.Setup` and a separate runtime role; do not
  maintain a second copy of the catalog DDL in fixtures.
  Share runtime grants through `internal/pgstoretest`; Store, backup and
  processing tests open the same validation-only runtime path.
  Do not start a container per test or repeat unrelated SQLite suites in the
  PostgreSQL lane. Follow the existing main-pinned PR dispatcher and cache
  ownership; branch changes to `ci.yml` only take effect for PRs after merge.
- Preserve accepted UTF-8 strings, including NUL, across backends. PostgreSQL
  `TEXT` cannot hold NUL: use `BYTEA` for unrestricted names and evidence,
  `db:"column,bytes"` in the metadata codec, and explicit native bind conversion.
  Keep SQLite acceptance and canonical metadata bytes unchanged; qualify native
  reads, comparisons and writes along with restore. Use boolean presence flags
  for optional byte filters, and bind each byte-valued cursor component explicitly.
- Keep opaque JSON evidence unchanged. PostgreSQL JSONB operators can reject a
  record because an unrelated string contains NUL. Derive the fields SQL needs
  in Go in the native write transaction, and rebuild them through import and
  fixture copying. Keep their indexes and query predicates aligned.
- Metadata-transfer tests populate every custom import hook with native records.
  Assert expected derived rows exist before comparing backend projections;
  equality between empty lists does not qualify their recovery.
- Go 1.27+ (go.mod is authoritative). Go 1.26 value-form `new(v)` and Go
  1.27 generic methods, promoted struct-literal fields, and assignment-context
  inference are in use; verify against the toolchain before treating unfamiliar
  syntax as an error.
- Every build and test needs the fts5 tag. Run the tests covering your change:
  `go test -tags fts5 ./internal/<pkg>/ -run <Name>`. CGO builds use mattn
  SQLite; the supported pure-Go path uses `CGO_ENABLED=0` and modernc SQLite.
  `make test` runs the complete suite; CI runs it in both modes.
- Never locate files from a path returned by `runtime.Caller` or a stack
  trace; builds use `-trimpath`, so those paths are module-relative. Tests run
  from their package directory, so use paths relative to it.
- A test package that loads a named time zone must import `time/tzdata` in a
  `_test.go` file. Trimmed builds cannot fall back to GOROOT's zone database,
  and Windows has no system database.
- Lint with `make lint` (golangci-lint, fts5 tag). Docs build strict with
  `make docs-build`; fix every warning.
- Linux, macOS, and Windows are supported. Windows CI runs the complete CLI,
  daemon, lock, backup, and restore suite on amd64 and arm64; do not replace
  real platform behavior with compile-only stubs.
- The embedded web application uses Node 24+ and its dependencies are locked in
  `frontend/package-lock.json`. Run the tests covering your change:
  `npm --prefix frontend test -- <files>`. CI runs `make frontend-test` for
  format, lint, type, kit-ui, unit, and production-build checks. Fix formatting
  with `npm --prefix frontend run fmt`. Release CI builds the frontend once and embeds
  those exact assets in all six platform archives.
- Real documentation screenshots use the repository-owned Playwright harness in
  `frontend/screenshots/`. Run `make docs-screenshots`; captures must use
  its temporary synthetic vault and real daemon, never a developer vault or
  mocked API data. Never generate a screenshot that no page embeds, and add a
  published image only when it meets the screenshot guidance in
  [docs/README.md](docs/README.md#does-this-page-need-a-screenshot).
  Generated images stay under `.superpowers/screenshots/`
  until they are visually inspected and published as a complete reviewed set.
  Publish the complete set as one orphan `docs-assets` commit, then pin that
  exact commit in `scripts/docs-assets.ref`. Documentation builds consume the
  pin and never generate screenshots or follow a mutable branch head.
- Run `make docs-serve` from the repository root to build, watch, and preview
  the product page, authority guide, and operating documentation on one origin.
  Run `make docs-build` after the final source or asset-pin edit. The strict
  build stages only the explicit public allowlist into `site/`; internal plans,
  scripts, and agent instructions must not enter the output.
- From the repository root, `make docs-deploy` deploys the current working
  directory, including uncommitted documentation edits. Do not add release-tag,
  commit-SHA, ancestry, clean-worktree, or changed-path requirements to docs
  deployment. Deployment requires maintainer authorization. After checking the
  upload inputs, the command uses `vercel deploy --prod` to build and publish.
  Keep domain redirects in Vercel's project settings.
  The deploy path does not generate screenshots, build the
  product, run Docker, or install frontend dependencies. Pull-request jobs
  never receive Vercel credentials; CI checks local upload inputs against
  `.vercelignore`, the allowlist, and the size limit without calling Vercel.
  The manual production workflow deploys its selected branch or tag through
  the protected production environment.

## Contexts

- A function that does I/O, queries a database, calls a provider or
  subprocess, or waits on a gate, lock, timer or channel takes
  `ctx context.Context` first and passes it on. Do not add new context-free
  wrappers around context-aware functions.
- Create a root context only where no caller context exists: `main`, signal
  handling, `TestMain`, a callback whose interface has no context, and owner
  lifetimes that outlive a request (the job supervisor, server and session
  lifetimes, vault workers). Say why in a short comment.
- Cleanup that must finish after cancellation derives from
  `context.WithoutCancel(ctx)`, usually with its own timeout: loose-blob
  cleanup, systemd unit stop, connection rollback, and drains after shutdown.
- Tests use `t.Context()` or `b.Context()`. A `t.Cleanup` function uses
  `context.WithoutCancel(t.Context())` because the test context is already
  canceled. Inside `synctest.Test`, use the bubble's `t`.
- Tests never wait on the real clock. Run waits inside `testing/synctest` or
  drive the event directly, and never suppress `sleeptest` or `deadlinetest`.
  See [Timing checks](docs/internal/development.md#timing-checks).
- `make lint` enforces the mechanical rules with `noctx`, `fatcontext`,
  `usetesting` and `govet`; `.golangci.yml` records why `containedctx` and
  `contextcheck` stay off.

## Documentation

- Use Superpowers specs and plans while designing and implementing work. Keep
  these working documents in ignored `.superpowers/specs/` and
  `.superpowers/plans/`, not in tracked documentation.
- Before opening or updating a pull request, distill its specs, plans, and
  review notes into the owning living architecture or user-facing guide.
  Preserve the resulting behavior, contracts, rationale, and active exceptions;
  verify them against the implementation. Remove working documents from the
  proposed changes. Keep unfinished work in kata, not in published task lists.
- Write for the person trying to use or maintain Docbank. Lead with the
  outcome, name who does what, use short sentences, and explain unfamiliar terms.
- Organize around reader questions. Put purpose and current capabilities first;
  separate limitations and future work. Use only the sections the topic needs.
- Give each bullet one main idea. Use numbered steps for sequences, paragraphs
  for rationale, and tables or diagrams when they clarify a comparison or flow.
- State rules directly. Preserve exact commands, field names, authorization
  checks, limits, and failure behavior when simplifying the wording.
- Give each fact an owning guide or reference and link to it elsewhere. Update
  that section instead of appending a narrative of the latest change. Indexes
  should route readers, not repeat implementation status.
- Describe current architecture separately from approved but unbuilt work,
  proposals, and historical decisions. Preserve rationale, approvals, and active
  exceptions with their removal conditions. Label superseded designs and keep
  them outside normal navigation.
- Keep the website, its Markdown companions, README, and documentation on
  message. Published documentation describes its selected release; sources on
  `main` describe the candidate release in present tense. Follow
  [docs/README.md](docs/README.md) for the publishing layout and checks.
- Keep the [review-to-delivery roadmap (#719)](https://github.com/kenn-io/docbank/issues/719)
  current when its scope changes, at implementation PR handoff, and when a later
  session confirms a merge. Check GitHub's actual PR state. Update the existing
  outcome, next step, date, and original-proposal-to-delivery mapping; distinguish
  merged, under review, proposed, and deferred work. Say when a proposal was only
  partly delivered. Lead with outcomes and intent, link evidence, and replace
  stale text instead of appending progress narratives. Keep execution detail in
  Kata and commands in their owning guides. This does not authorize merging or
  CI polling. If the issue cannot be updated, report the pending update in the
  handoff.

## Repository layout

- Keep the root for project entry points, legal files, module metadata, and
  configuration that tools discover there. Put Go code in package directories,
  never at the root; the public embedded API is `go.kenn.io/docbank/docbank`.
- Put contributor guidance in `docs/internal/`, public guides in `docs/`,
  development tooling in `scripts/`, and service deployments in `deploy/`.
  Keep component-specific inputs beside their owner: the daemon API schema
  belongs in `internal/api/`, and Go client templates in `scripts/oapi-codegen/`.
- Write local binaries to ignored `bin/` and temporary work to ignored
  `.superpowers/`. Do not leave reports, captures, or scratch files at the root.
- Keep the Go package tree flat. Add new code to an existing owning package by
  default; packages with many files are normal and preferred. Never create a new
  package for a single feature, wire contract, test helper, or small utility.
  Create a new package only when an import cycle, binary/visibility boundary,
  heavy dependency boundary, or explicit public API requires one.
- Follow the [development guide](docs/internal/development.md) for the layout
  and generated-file workflow.

## Private Data Boundary

- Never put private developer information in tracked files. Tests, fixtures,
  golden files, examples, and documentation must use synthetic data—not files,
  filenames, directory structure, document contents, credentials, session
  transcripts, hashes, or metadata copied from a developer's home directory or
  personal corpus.
- Access a real personal corpus only with explicit authorization for that
  validation. Keep the source read-only, work in an owner-private isolated
  directory outside the repository, and emit only aggregate evidence unless
  the user explicitly requests otherwise.
- Before handing off a real-corpus validation, stop its processes and remove
  every temporary vault, backup, restore, binary, report, mismatch list, log,
  and cache created for the run—even when the validation fails. Confirm the
  cleanup rather than assuming a deferred cleanup ran.

## Git Rules

1. Commit every turn that changes tracked files; never amend.
2. Never push to or commit on main — feature branches and PRs only.
3. Do not merge pull requests; opening and reporting them is the agent's
   job, merging is the user's.
4. Run `prek run` before committing and `prek run --stage pre-push` before
   pushing; lint and the Huma check run only at push.
5. Write pull request descriptions for humans. Lead with the user-visible
   outcome in plain language and, when useful, one concrete example. Explain
   the important safety boundary or tradeoff without making the reader decode
   internal types, record names, endpoints, or implementation chronology.
   Keep the rationale, but avoid robotic implementation inventories.
6. Do not add routine `Validation`, `Testing`, or checklist sections for
   `make test`, lint, docs, vet, `prek`, CI, or ordinary conformance suites;
   report those results in the handoff instead. Include validation in the PR
   body only when it is novel evidence that materially informs review, such as
   a migration rehearsal, benchmark, real-vault hardening run, or compatibility
   experiment.
7. Every pull request that changes the web app or TUI must include a screenshot
   of the actual rendered interface in the PR description. Use only synthetic
   data, visually inspect the image before publishing it, and never substitute a
   mockup for the implemented UI.
8. Do not watch, poll, or wait for GitHub Actions or pull request checks unless
   the user explicitly asks you to monitor them. A request to open, update, or
   make a pull request merge-ready does not authorize ongoing CI monitoring.
9. Pull requests must have a user-facing benefit or improve the developer
   experience, and the body must say which one.
10. Write issues and pull requests in English.
11. End every commit message with a `Co-authored-by:` trailer naming the agent
    that wrote the change.
12. End the pull request description with a `Model used:` line naming the model,
    such as `Model used: Opus 5.5` or `Model used: GPT-6.1 Sol`. Squash-merge
    keeps only the description, so put the `Co-authored-by:` trailer there too.

## Before opening a pull request

- Build for a use you have. Run the change on your own real data, such as an
  export, archive, or photo library, and say in the body what it did there. If
  nothing you use needs it yet, don't open it.
- Make it useful if nothing after it merges. Don't add code that works only
  once a later PR lands, or a guard for something `main` can't do yet.
- Start from what the repo already does. Find the closest command, importer,
  query, or library it already uses, extend it, and name it in the body. If it
  can't be extended, say why.
- Add only what the change uses now. Leave out options, states, paging, flags,
  and API surface until something calls them.
- Review your diff as a maintainer would: cut what `main` already does and
  anything without a caller.
- When review findings keep landing in the same code, rethink the design there
  instead of patching each one.
- Before each push, check that your schema, API, and protocol version numbers
  are still the next ones free on `main`.

## Pull requests from a fork

This section applies only to PRs opened from a fork. PRs from branches in this
repository are not limited by it.

- Keep one unreviewed PR per stack. Open the next only after a maintainer has
  reviewed the one below, even if you were asked to open the whole plan.
  Review usually reshapes a PR, and everything built on it then has to be
  rebuilt.
- Keep at most 10 PRs open. Each one waits for a maintainer, and the ones
  nobody gets to go stale. At 10, hold the next PR and tell the user. Leave
  open PRs as they are.

## Commit Messages

Commit subjects must use the Conventional Commits format. Pull requests are
squash-merged: the PR title becomes the commit subject and the PR description
becomes the commit body, so PR titles use the same format.

```text
type(scope): summary
```

The scope is optional and names the part of the project the change touches.
Use one of these types:

- `feat`: a new capability users can see or use.
- `fix`: a bug fix users can notice.
- `perf`: faster or lighter behavior users can notice.
- `refactor`, `test`, `docs`, `build`, `ci`, or `chore`: a change that leaves
  product behavior as it was.

Mark a breaking change with `!` before the colon, as in
`feat(api)!: remove the v1 endpoints`, and describe the break in a
`BREAKING CHANGE:` footer at the end of the commit body or PR description.

This format is required. Releases and release notes are generated from these
messages: the type decides whether a change appears in the notes and under
which heading, and the version bump follows the largest change since the last
release, from a breaking change to `feat` to `fix`.

## Releases

- Release creation and publication belong to the central distribution pipeline.
  Follow its operator instructions and review the release notes before
  approving publication.
- Before the first release through that pipeline, complete a private rehearsal
  of the exact source pin. Verify all six native archives, the embedded web app,
  `LICENSE` and `NOTICE`, version metadata, and installer compatibility. Merge
  removal of the old publisher before creating a release tag.
- Keep ordinary CI, local builds, installers, and documentation deployment in
  this repository. The changelog and documentation follow-up remains post-tag.

## Design Invariants

- Standalone CLI operation is daemon-first: CLI commands are HTTP clients
  (`daemonconn.Ensure`) and never open a vault directly. Go applications may use
  the public embedded API to own separately rooted vaults in-process. Embedded
  and daemon ownership share the same exclusive hierarchy lock; never create a
  privileged path into a daemon-owned vault.
- The daemon always enforces an API key (ephemeral per-run when none is
  configured, published via the runtime record). Binds default to loopback;
  explicit non-loopback IPs require a configured key
  and an operator-controlled trusted network or encrypted transport. Host
  validation never treats a wildcard bind as an arbitrary-Host allowance.
- Packed storage is managed, not a user-selected format. The ordinary operator
  surface is status, pack, and repack. Do not expose Kit's unpack primitive as
  a general API or CLI command; reserve it for tests, migrations, or a
  purpose-built emergency recovery workflow with a demonstrated need.
- Keep application rules in Go. Use database grants to bound credential access.
  Use keys, foreign keys, uniqueness, and nullability for structural integrity.
  Keep user authorization, business rules, lifecycle decisions, enums, and other
  closed value lists out of grants, `CHECK` constraints, triggers, and row-level
  policies in either SQL schema. Share Go value validation across writes,
  imports, restores, and audits. Existing released SQLite `CHECK` constraints
  stay until a forward schema change removes them. The existing
  genesis-uniqueness index is a narrow
  [structural exception](docs/internal/development.md#postgresql-schema-lifecycle).
  Apply JSON and text size limits at input boundaries in Go before parsing or
  allocation; do not bake evolving contract limits into SQLite.
- Author forward database migrations directly in a pull request; review and CI
  gate the change. Treat migrations on `origin/main`, a tag, a release branch,
  or any retained database as immutable. Never edit, rename, renumber, squash,
  or delete a shipped migration. Add at most one new migration per database per
  pull request, amended in place until merge, with no compatibility shims for
  unshipped schema. Never run branch builds or migrations against live or
  production databases; test upgrades on isolated scratch copies or backups.
- Before extending PostgreSQL support, review AgentsView's shared query and
  backend-parity patterns, then msgvault and Kata. The development guide's
  [reference implementations](docs/internal/development.md#postgresql-reference-implementations)
  identify the reusable contracts and intentional differences. Preserve one
  implementation of Docbank's operation semantics; isolate concrete SQL and
  driver differences rather than copying an entire backend.
- Preserve audit allocation semantics across backends: committed node IDs are
  consecutive, failed transactions consume none, and deletion never permits
  reuse. PostgreSQL uses a transactional counter, not a native sequence. Keep
  text sorting in SQLite byte order; the development guide owns the details.
- Keep PostgreSQL development consistent with msgvault and Kata: use pgx through
  the existing `database/sql` store boundary, explicit schema and schema-owner
  settings, setup-only DDL and validation-only runtime opening. Reuse existing
  query, search and fixture facilities before adding another abstraction.
  Long-lived tree readers own their connection-local temporary tables;
  permanent DDL stays setup-only. Keep their connections separate from the
  Store pool so paging does not block mutations or return temporary state to it.
  Logical PostgreSQL import uses the schema owner and a pristine target. Never
  grant runtime credentials identity writes for restore; verify physical bytes
  before publishing a restored vault.
  PostgreSQL retained history starts at numbered migration 1. Update the
  canonical DDL and add one forward migration for each schema change, including
  indexes and defaults. A port that changes only Go or queries needs none. CI
  compares catalogs installed from canonical DDL and from the entire forward
  chain. Setup applies pending migrations as the owner. Runtime requires the
  current version and matching migration history. Recreate only disposable
  schemas left by pre-baseline builds. This does not change SQLite's migration
  policy. The [PostgreSQL guide](docs/internal/development.md#postgresql-schema-lifecycle)
  owns the concrete contracts and intentional differences.
- Register PostgreSQL operation tests in `internal/store/backend_contract_test.go`;
  `make backend-coverage` reports that executable inventory. Keep schema
  differences explicit in the parity tests and effect ownership in the coverage
  report. Verify catalog effects through operation tests.
  Remove resolved exceptions when porting an operation. A copied retained catalog
  qualifies validation, not its producer. The development guide's
  [backend checks](docs/internal/development.md#backend-support-and-drift-checks)
  own the commands and limits. Keep this machinery out of runtime query paths.
- Changes to catalogs read by shared metadata validation must update both
  canonical schemas in the same change, even when the feature's PostgreSQL
  writes are not ported yet. Keep SQL added to qualified operations portable,
  and run the PostgreSQL lane with the new retained state populated.
- Group PostgreSQL work into complete native operations. Keep the catalogs,
  queries, validation, side effects and tests needed for an operation in one
  pull request, rather than splitting them into prerequisite-only changes.
  State the resulting capability and the remaining public API boundary.
- Documentation is not the implementation tracker. User- and agent-facing
  pages describe the behavior included in their target release snapshot and
  its current limitations. Architecture and internal pages may preserve
  durable future design under explicit `!!! info "Planned"` admonitions, but
  must not carry task breakdowns, sequencing, ownership, or completion
  criteria. `docs/roadmap.md` is the one high-level public product-status view;
  kata is the sole source of truth for actionable work and its status.
- Documentation can be patched and deployed independently of software
  releases. Keep published claims accurate for the version they describe.
- The release's own changelog entry is intentionally added after the tag and
  GitHub release exist, in a documentation-only follow-up PR using the final
  published notes and date. Wording-only corrections found during that pass may
  ship with it. The website is then deployed from the resulting `main` commit.
  That post-tag documentation commit is not expected to be contained in the
  software tag and does not require a second patch release, provided it does
  not advertise product behavior absent from the released binary.
- v0.9.0 is the first released storage compatibility boundary. Preserve vaults
  created by every supported public release across upgrades. When a released
  SQLite layout is incompatible with the current schema, export its logical
  authority through deterministic JSONL, build and validate a fresh
  current-schema database, restore physical pack authority separately, then
  atomically install it while retaining a recoverable source database. Do not
  accumulate in-place `ALTER TABLE` migration ladders or compatibility logic
  for layouts that never shipped. Every released-format cutover needs an exact
  released-schema fixture and direct oldest-supported-to-current coverage in
  both SQLite modes. Register each release's schema version and fixture as
  described in the development guide's "Change schema" section; CI fails
  otherwise.
  Keep released schema-contract records; released fixtures check compatibility.
  Every post-v0.9 layout records an explicit monotonically
  increasing storage schema version; v0.9 is the only layout recognized by an
  inferred structural fingerprint. Keep source-version readers available for
  every supported release, and keep metadata JSONL at format v1 until a
  released logical-format change actually requires a new version and a
  deterministic import normalizer.

<!-- BEGIN KATA (managed by `kata init --with-agents`) -->
## kata issue tracker

This project uses [kata](https://github.com/kenn-io/kata) as its shared issue
ledger. Run `kata quickstart` at the start of each session for the full agent
contract. The short version:

- Search before creating: `kata search "<keywords>" --agent`.
- Prefer updating existing issues over duplicates (`kata comment`, `kata label add`, `kata edit`).
- Default to `--agent` for ordinary reads and mutations; use `--json` only when a script needs structured data.
- Close only verified work: `kata close <ref> --done --message "<scope + verification>" --commit <sha>`.
- If work is incomplete, label `needs-review` and comment what remains rather than closing.
- Never `kata delete` or `kata purge` without explicit user authorization.
<!-- END KATA -->
