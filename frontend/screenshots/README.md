---
last_edited: 2026-12-09
---

# Documentation screenshots

This Playwright harness captures the actual daemon-served Docbank interface
against temporary synthetic vaults. The documentation images use real daemon
responses. Configured embedding providers are loopback test services; they
show the interface, not the quality of a particular model's results.

Install the locked frontend dependencies and matching Chromium once:

```sh
cd frontend
npm ci
node node_modules/@playwright/test/cli.js install chromium
```

Linux hosts also need Chromium's system dependencies. Terminal captures require
`tmux`. Install `qpdf` for reproducible Bates exports. Run the complete generation
from the repository root:

```sh
make docs-screenshots
```

The command builds the frontend and Docbank binary in `bin/`, seeds owner-private
synthetic vaults, captures the real interfaces, stops its daemons, and removes
the vaults.
The runner builds with the `screenshots` tag and seeds synthetic identifiers,
catalog dates, and the import progress checkpoint. The browser and daemon
share a clock that advances from the same start, including across restarts.
Run one capture at a time. The runner refuses to reuse an occupied temporary
directory so it cannot overwrite a retained preview.
Do not run another build while a capture is using the binary or embedded assets.

With `DOCS_SCREENSHOTS_OUTPUT` set, `make docs-screenshots` runs the same
capture inside `frontend/screenshots/Dockerfile` and copies the published set to
`$DOCS_SCREENSHOTS_OUTPUT/assets`. The host needs only Bash and Docker.

Before adding a published image, check it against
[Does this page need a screenshot?](../../docs/README.md#does-this-page-need-a-screenshot)
and the requirements that follow it.

## Review and publish the complete set

The public set is listed in `scripts/docs-assets.txt`. It covers the sidebar
and mobile navigation, selection and keyboard shortcuts, tags, saved and frozen
queries, collection quality, processing and retained text, semantic search and
similar documents, email and attachments, reports, ZIP and Bates exports,
load-file imports, photo-import jobs, storage, recovery, and the TUI.

The runner gathers screenshots and proof receipts in
`.superpowers/.screenshots.capture/`. After every case succeeds, it copies only
the image manifest to a staging directory and validates that complete set
before replacing `.superpowers/screenshots/`. Missing captures leave the prior
set intact. Extra proof receipts, downloaded bundles, and viewport variants
never enter the published set.

Publish through Kennel's managed captures, as described in
[Publish a new set](../../docs/README.md#publish-a-new-set):

1. Queue the capture, then inspect **every** image at its original resolution,
   including its filename and embedded metadata.
2. Accept the reviewed attempt. Kennel publishes exactly that set as one orphan
   `docs-assets` commit whose tree contains the PNG files in the manifest.
3. [Deploy the documentation](../../docs/README.md#how-do-i-deploy-documentation).
   Builds read the current `docs-assets` tip.

Generated images do not belong on a source branch. Documentation builds never
generate screenshots.

## Work on one capture

Use a separate ignored output directory. The root Make target rejects partial
sets. For example:

```sh
mkdir -p .superpowers/collection-screenshots
DOCBANK_SCREENSHOT_DIR="$PWD/.superpowers/collection-screenshots" \
  node frontend/node_modules/@playwright/test/cli.js test \
  collections.screenshot.ts \
  --config frontend/screenshots/playwright.config.ts --project chromium
```

The query, report, Bates, export, semantic-search, similar-document, and snapshot
specs accept dedicated `DOCBANK_*_SCREENSHOT_DIR` variables. The complete runner
sets them all to its capture directory. Focused runs must set the variable used
by that spec.

Separate opt-in proofs cover Linux page rendering, retained email PDFs from a
real synthetic Linux backup, and attachment navigation through Go-owned daemon
fixtures. Their setup is defined in the corresponding spec or Go test. They are
not substitutes for the complete public image set.

The 10,000-photo grid proof uses `DOCBANK_PHOTOS_SCREENSHOT_DIR`. It creates a synthetic vault and checks paging, selection, retained previews, recovery, and bounded image URLs. It runs separately from ordinary screenshot publication.

The album proof uses `DOCBANK_ALBUMS_SCREENSHOT_DIR` to check adding photos by action, B, and drag, album navigation, and retained selection and scroll position.

`photo-search.screenshot.ts` uses the same output variable and synthetic fixture
to check ranked search, whole-library counts, continuation and rows before counts.
Run either photo spec with the Playwright command above and its filename.

`photo-tabs.screenshot.ts` opens two photo tabs on one daemon, edits a caption in one, and checks that the other updates through a single shared event stream. Run it with `make photo-tabs-browser-test`.

| Variable                        | Photo proof behavior                                                              |
| ------------------------------- | --------------------------------------------------------------------------------- |
| `DOCBANK_SCREENSHOT_BINARY`     | Absolute branch binary; defaults to the built binary in `bin/`.                   |
| `DOCBANK_PHOTO_PROOF_WORKSPACE` | Reuse an existing synthetic workspace; omit to seed one.                          |
| `DOCBANK_KEEP_PHOTO_PREVIEW`    | Retain the daemon and vault, and write its preview URL receipt beside the images. |
| `DOCBANK_SCREENSHOT_SCALE`      | Search proof device scale factor; defaults to 1.                                  |

Preview receipts contain synthetic session credentials. Keep them local. Stop
retained daemons before removing their workspaces.

`DOCBANK_PHOTO_EXPORT_SCREENSHOT_DIR` enables `photo-export.screenshot.ts`, which exports selected JPEGs and a complete-scope PNG archive through real verified downloads. Set `DOCBANK_SCREENSHOT_SCALE` to the host display scale; `DOCBANK_KEEP_PHOTO_EXPORT_PREVIEW=1` retains its synthetic server and writes the preview URL beside the captures.

## Report and original-export qualification

Run the combined browser workflow from the repository root:

```sh
make report-export-browser-test
```

It builds the frontend once, builds separate CGO and pure-Go Docbank binaries
with `fts5`, and executes one Chromium case per binary. It requires the usual
Go and Node build tools, a C compiler for CGO, Python 3, and the pinned Chromium
installation described above. A skipped case fails the command.

The case selects three synthetic documents and leaves a matching fourth file
out. It checks strict missing-text refusal, reviews an ambiguous date, compares
report counts and coverage with literal expectations, and independently checks
the report packet, CSV, and original ZIP. Replacement preserves the old packet
but prevents an unchanged selected request from running again.

`DOCBANK_SCREENSHOT_BINARY` must name an absolute branch binary when
`DOCBANK_REPORT_EXPORT_SCREENSHOT_DIR` enables this case. The runner sets both;
it never uses an installed binary. Each mode owns a temporary vault. After
shutdown, it verifies the saved files offline and checks that no rendition or
embedding jobs were created. Scratch data is removed; failed shutdown retains
the vault and reports its path and process.

Review captures remain under `.superpowers/report-export-browser/cgo/` and
`purego/`. They are separate from the published documentation image set. The
command prints the source commit, tree state, and executed-case result for each
mode. These results qualify Linux Chromium, not native macOS or Windows browsers.
The dedicated CI job takes effect after merge because PRs use `ci.yml` on main;
local runs provide the evidence for the PR introducing that job.

## Numbered PDF browser recovery

```sh
make bates-recovery-browser-test
```

This Linux amd64 qualification also needs Poppler (`pdftoppm`) and `prlimit`.
`DOCBANK_TEST_PDFTOPPM` can name a private Poppler executable. The runner builds
the branch's CLI and page inspector in both SQLite modes and requires one
passing, unskipped Chromium case per mode.

The case renders one synthetic two-page numbered PDF through the CLI, stops
the daemon, removes the external review files and page-runtime configuration,
and opens a fresh browser session. It finds the second page's number in
Productions and compares the browser download with the original delivered PDF.
It also checks that this delivery alone makes Productions visible.

The runner sets `DOCBANK_SCREENSHOT_BINARY`, `DOCBANK_BATES_RECOVERY_INSPECTOR`,
and `DOCBANK_BATES_RECOVERY_SCREENSHOT_DIR`; the case requires explicit binary
paths. Each mode clears its capture folder before running. Captures remain in
`.superpowers/bates-recovery-browser/{cgo,purego}/` for visual review, separate
from the documentation image set. Tracing is disabled. Successful runs remove
their synthetic vaults; failures stop the daemons and retain scratch for diagnosis.
The runner also attempts shutdown if Playwright times out.

The Numbered PDF browser recovery job in `render-pdf.yml` runs through
`render-pdf-pr.yml` on pull requests, so its evidence is available before merge.
