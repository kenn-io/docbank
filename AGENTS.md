# AGENTS.md

Docbank is an open-source, local-first document vault and system of record for people, applications, and agents. It imports files, email, photos, and recordings, indexes their text and meaning for search, retains immutable content versions, and exports verified bundles or reviewed, numbered PDFs.

## Architecture at a Glance

Docbank separates where a document appears from where its bytes live:

- **Metadata store** (SQLite for standalone vaults; PostgreSQL supported through the shared `internal/store` boundary) owns the virtual directory tree, stable numeric node IDs, immutable content version UUIDs, tags, provenance, trash, audited history, and search indexes.
- **Content store** (Kit physical storage) holds immutable bytes addressed by SHA-256 digest as loose blobs or managed sealed packs. The catalog—never a stray path on disk—authorizes reads.
- **Single-owner runtime**: Standalone use is daemon-first (`cmd/docbank`): one local authenticated daemon exclusively locks and serves the vault, and the CLI, embedded Svelte web app (`frontend/`), TUI, HTTP API (`internal/api`), and `docbank mcp` are all clients of it. Go applications can instead embed a separately rooted vault in-process via `go.kenn.io/docbank/docbank` under the same exclusive lock.

Rely on linters and hooks (`prek`, `make lint`, `make docs-build`) for mechanical enforcement, and read the owning guide below before editing a specialized area.

Follow [Kit's OKF profile](https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md) for repository documentation. Advance `generated.at` for substantive edits; the check only warns when it is old. Stage new files, then run `make docs-frontmatter` to check changes against HEAD. Set `DOCS_BASE` to the PR base commit to check the whole branch.

## Where to Read Next

| When touching... | Read first |
| --- | --- |
| Package ownership, repo layout, OpenAPI/client generation (`make generate-api`), CLI help, CI/verification, releases | [Development guide](docs/internal/development.md) |
| SQLite schema changes, v0.9.0+ compatibility & fixtures | [Change schema](docs/internal/development.md#change-schema), [Storage design](docs/internal/storage-design.md) |
| PostgreSQL support, migrations, UTF-8/NUL `BYTEA`, opaque JSON projections, backend parity | [Backend checks](docs/internal/development.md#backend-support-and-drift-checks), [PostgreSQL lifecycle](docs/internal/development.md#postgresql-schema-lifecycle) |
| Daemon ownership, HTTP API, auth, protocol revisions | [Daemon and API design](docs/internal/daemon-api-design.md) |
| Public/internal docs, writing rules, screenshots, docs deploys, post-tag changelogs | [docs/README.md](docs/README.md), [docs/internal/README.md](docs/internal/README.md) |
| Timing rules (`testing/synctest`) | [Timing checks](docs/internal/development.md#timing-checks) |

## Build and Test

- **Toolchain**: Go 1.27+ (`go.mod` is authoritative; Go 1.26 `new(v)` and Go 1.27 generic methods, promoted struct-literal fields, and assignment-context inference are in use — verify against the toolchain before treating unfamiliar syntax as an error).
- **Go builds & tests**: Always pass `-tags fts5` (e.g., `go test -tags fts5 ./internal/<pkg>/ -run <Name>`). Both CGO (`mattn`) and `CGO_ENABLED=0` (`modernc`) SQLite builds are supported; `make test` runs the full suite.
- **Trimmed builds & cross-platform**: Linux, macOS, and Windows (amd64/arm64) are supported; do not replace platform behavior with compile-only stubs. Because builds use `-trimpath`, never locate files via `runtime.Caller` or stack traces (use package-relative paths), and import `time/tzdata` in `_test.go` whenever a test loads a named time zone.
- **PostgreSQL**: `DOCBANK_TEST_POSTGRES_DSN=<dsn> make test-pg` against a disposable server (`make backend-coverage` prints the contract inventory).
- **Frontend** (Node 24+, locked in `frontend/package-lock.json`): `npm --prefix frontend test -- <files>`, `npm --prefix frontend run fmt`, and `make frontend-test`.
- **Tool lookup**: Run checks and retries with the inherited `PATH`. If a tool is missing, tell the user which command needs it. Do not locate another executable or change `PATH` to run the check.
- **Lint & docs**: `make lint`, `make docs-build` (strict; fix every warning), and `make docs-serve`.

## Code Conventions

- **Go packages by domain**: Put new code in the package that owns its area. Give an area its own package when it can be built and tested without the rest of the package it is in; an edit then rebuilds and retests only that area. Lint reports a package above 100,000 lines, tests included. Packages above that have a ceiling in `.golangci.yml`: lower it when the package shrinks, and never raise it. Keep the tree flat, with packages directly under `internal/`, and keep shared test fixtures in a `<package>test` package. Keep Go code out of the repo root (`docbank/` is the public embedded API), binaries in `bin/`, and local specs/plans/captures in `.superpowers/`.
- **Contexts**: Any function performing I/O, DB queries, provider/subprocess calls, or waits takes `ctx context.Context` first and forwards it; do not add context-free wrappers. Create a root context only where no caller context exists (`main`, signals, `TestMain`, contextless interface callbacks, request-outliving owner lifetimes) and comment why. Use `context.WithoutCancel(ctx)` (typically with a timeout) for post-cancel cleanup and `t.Cleanup`. Inside `synctest.Test`, use the bubble's `t`; tests never wait on the real clock.

## Core Invariants

- **Daemon-first CLI & exclusive ownership**: Standalone CLI commands are HTTP clients (`daemonconn.Ensure`) and never open a vault directly. Embedded apps (`docbank/`) share the same exclusive hierarchy lock; never create a bypass into a daemon-owned vault.
- **Always-on daemon auth**: The daemon always enforces an API key (ephemeral per-run if unconfigured). Binds default to loopback; explicit non-loopback binds require a configured key plus a trusted network or encrypted transport, and wildcard binds never allow arbitrary `Host` headers.
- **Managed packed storage**: Operator surface is status, pack, and repack; never expose Kit's `Unpack` primitive as a general API or CLI command.
- **Database rules**. Use grants to bound credential access and keys, uniqueness, and nullability for structural integrity. Keep authorization, business rules, lifecycle decisions, enums, and other closed value lists in Go, outside SQL schemas and grants. Share Go value validation across writes, imports, restores, and audits. Enforce JSON and text size limits in Go before parsing or allocation. Never add SQL `CHECK` constraints. Keep released SQLite `CHECK` constraints until a forward schema change removes them. The genesis-uniqueness index is a [structural exception](docs/internal/development.md#postgresql-schema-lifecycle) to the closed-list rule.
- **Forward migrations**. Author forward database migrations in a pull request and gate them on review and CI. Never edit, rename, renumber, squash, or delete migrations on `origin/main`, on a tag or release branch, or applied to a retained database. Add at most one migration per database per pull request and edit it in place while it remains unshipped. Skip compatibility shims for unshipped schemas. Never run branch builds or migrations against live or production databases. Test upgrades on isolated scratch databases or backup copies.
- **Released storage compatibility (v0.9.0+)**: Preserve vaults created by every supported public release via deterministic JSONL cutover rather than in-place `ALTER TABLE` ladders for incompatible changes; register released versions and fixtures per [Change schema](docs/internal/development.md#change-schema).
- **Private data boundary**: Tracked files (tests, fixtures, goldens, examples, docs) must use synthetic data only—never files, paths, contents, credentials, transcripts, hashes, or metadata from a personal corpus or home directory. Accessing a real corpus requires explicit authorization, a read-only source, an owner-private temp directory outside the repo, aggregate-only reporting, and confirmed cleanup of all processes and temporary artifacts before handoff (even on failure).

## Documentation

- Keep working specs and plans in ignored `.superpowers/` and distill lasting contracts, rationale, and active exceptions into the owning living guide before opening or updating a PR. Track actionable/unfinished work in `kata`, not in docs. Follow [docs/README.md](docs/README.md) for writing style, screenshots, and deployment.
- Keep the [review-to-delivery roadmap (#719)](https://github.com/kenn-io/docbank/issues/719) current on scope changes, PR handoffs, or confirmed merges: verify actual GitHub PR state, update in place (distinguishing merged, under review, proposed, and deferred work), and never merge or poll CI; report any pending update in handoff if the issue is unreachable.

## Git Rules

1. Commit every turn that changes tracked files; never amend.
2. Never commit or push to `main`—feature branches and PRs only; never merge PRs.
3. Run `prek run` before committing and `prek run --stage pre-push` before pushing.
4. Use Conventional Commits (`type(scope): summary`, `!` + `BREAKING CHANGE:` footer for breaking changes) for commits and PR titles (PRs squash-merge).
5. End every commit with a `Co-authored-by:` trailer naming the agent; end every PR description with `Model used: <model>` and `Co-authored-by:`.
6. Write issues and PRs in English for humans: state whether the benefit is user-facing or developer experience, lead with the concrete outcome, and explain key safety boundaries or tradeoffs without robotic implementation inventories.
7. Do not add routine test/lint/CI checklists to PR descriptions (report those in handoff); include validation in the PR body only for novel evidence (e.g., migration rehearsal, benchmark, real-vault run).
8. Every PR changing the web app or TUI must include a visually inspected, synthetic-data screenshot of the actual rendered UI (never a mockup).
9. Do not watch, poll, or wait for GitHub Actions or PR checks unless explicitly asked.
10. **Before opening a PR**: build for a real use and run it on real data where applicable (and note what it did); make the PR useful on its own; extend existing commands/queries/libraries (or explain why not); omit unused flags, options, or API surface; cut dead code and rethink designs when review findings cluster in one area; verify schema, API, and protocol version numbers against `main` before pushing.
11. **Fork PRs only**: keep at most one unreviewed PR per stack and 10 open PRs total; hold further PRs and tell the user.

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
