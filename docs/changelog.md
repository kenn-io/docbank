---
title: Changelog
description: Release history.
---

# Changelog

This page records user-visible changes in every tagged release. Docbank remains
pre-1.0, so public interfaces may still evolve, but vaults created by v0.9.0 and
later are within the
[storage compatibility boundary](architecture/storage.md#released-upgrades).

## Unreleased

### Upgrading

- Watches now skip Syncthing partial files, Syncthing conflict copies
  (`*.sync-conflict-*`), and incomplete Chrome downloads (`*.crdownload`).
  Conflict copies are finished files, so existing watches capture fewer files.
  Files already archived stay. Set `default_excludes = false` on a watch to keep
  archiving them. `docbank push --watch` does not apply these defaults.
- A daemon started with `docbank daemon start` now runs until
  `docbank daemon stop`. `[server] idle_timeout` applies only to daemons that
  other commands start automatically. Stop explicitly started daemons you no
  longer need.
- Lexical search matches more loosely. Regular word forms match, so `invoices`
  finds `invoice`, and common words such as `the` drop out when other words
  remain. Quote words to require them next to each other and in order, as in
  `"tax 2026"`. Recheck scripts that depend on exact result sets.
- After upgrading, the daemon reads the text layer of existing PDFs in the
  background so their words become searchable. New PDFs are indexed when added.
  Scanned pages still need an [OCR profile](usage/document-processing.md#ocr).
- A search-by-meaning choice recorded by another tool on this computer can turn
  on indexing at the next daemon start. Docbank then downloads any missing
  shared files and indexes locally. Vaults with a configured text embedding
  provider keep it.
- Building from source requires Go 1.27.4, which fixes the `net/http`
  vulnerability GO-2026-6859.
- Usage telemetry is off unless you have opted in or set `TELEMETRY_ENABLED=1`; `DOCBANK_TELEMETRY_ENABLED=0` or `DO_NOT_TRACK=1` turns it off.

### New features

- Search text-based PDFs as soon as they are added, without configuring a
  processing profile. The built-in profile reads PDFs up to 500 MiB and 5,000
  pages locally, and the Text tab shows its page text. Pages without a text
  layer are recorded instead of failing the PDF.
- Learn why a text search found nothing. The CLI prints hints on stderr, and
  `--json` adds a `hints` array. A `needs_ocr` hint reports PDFs whose pages lack
  a text layer, and `docbank processing coverage` lists those pages. See
  [Why did a text search find nothing?](usage/searching.md#why-did-a-text-search-find-nothing)
- Limit search to one folder with
  `docbank search invoice --under /taxes/2026`. MCP `search_documents`,
  `answer_question`, and `find_conflicts` accept the same scope as
  `under_path`.
- Search people by role with `from:`, `to:`, `author:`, `between:`, `mentions:`,
  and related terms, and filter results with the web app's People facet. See
  [Find documents by person and role](usage/searching.md#find-documents-by-person-and-role).
- Turn on local search by meaning with `docbank processing local`, or from
  **System → Search by meaning** in the web app. Setup reuses a compatible
  Ollama `nomic-embed-text` index and its vectors. See
  [Set up local text search](usage/document-processing.md#set-up-local-text-search).
- Send each kind of file in a watched folder to its own processing profile with
  `profiles = { document = "docling", image = "docling" }`. Each route still
  needs its profile's consent. See
  [Watched inboxes](configuration.md#watched-inboxes).
- Name a person once and confirm suggested matches on their other photos. Run
  `docbank processing faces` to turn on local suggestions; it shows the download
  size first.
  See [Face suggestions](usage/people.md#face-suggestions).
- Find images and memes by their visible words or meaning through an opt-in
  image-understanding profile. The saved text is labeled as a model
  interpretation and does not identify people. See
  [Image and meme understanding](configuration.md#image-and-meme-understanding).
- Run document conversion and WAV or MP3 transcription on a separate machine
  with `docbank-conversion-worker`. Accepted jobs survive dropped replies and
  restarts. See [Conversion worker](usage/conversion-worker.md).
- Connect Claude Code and Codex to Docbank's read-only MCP tools with
  `docbank agent setup`. `--check` reports what still needs attention.
- Find the right command by describing the task, as in
  `docbank cli search "import a folder of PDFs"`.
- Download complete originals through MCP with `get_original_download_url`. Each
  URL works once and expires after 120 seconds. Behind an HTTPS proxy, set
  `[mcp.http] public_origin`. See [Download originals](usage/mcp.md#download-originals).
- Ask MCP `find_conflicts` where sources state different money, percent, or
  duration figures. It reports the conflicting sentences and never picks a
  winner.
- Finish reviewed PDFs through MCP with `--allow-package-writes`.
  `export_bates_file` can check a numbered PDF against its saved review,
  `publish_numbered_pdf` publishes a range an operator already reserved, and
  `export_recipient_package` saves a recipient ZIP. Original-retention consent
  stays with the operator. See
  [Publish a reserved numbered PDF](usage/mcp.md#publish-a-reserved-numbered-pdf).
- Reserve Bates numbers for a reviewed PDF in the browser and keep the numbered
  PDF in Productions. Download a recipient ZIP from the completed review. You
  can edit masks and number the changed review while earlier deliveries stay
  downloadable.
- Mask a passage by selecting it in the PDF reader and choosing
  **Mask selected text**.
- Serve the web app under a path such as `/archive/` with `[web] base_path`. The
  reverse proxy must preserve the path. See
  [Serve Docbank under a path](usage/web.md#serve-docbank-under-a-path).
- Connect to Kata over plain HTTP on a trusted private network with
  `[integrations.kata] trust_private_network = true`. Public IP addresses still
  require HTTPS.
- Read verified originals from an existing vault in Go applications with
  `OpenContentReader`, without initializing, upgrading, or writing to it. See
  [Read an existing vault without owning it](embedding.md#read-an-existing-vault-without-owning-it).
- Serve Docbank's read and upload HTTP routes from an existing Go HTTP server
  with `Vault.NewHTTPService`, without starting a daemon or listener. See
  [Serve the HTTP API from your own server](embedding.md#serve-the-http-api-from-your-own-server).
- Search an embedded vault for the words in its plain-text files. A vault
  opened from the Go library now reads their text in the background, as the
  daemon does.
- Access hosted vaults through the running daemon, which serves them at
  `/hosted/<provider>/<vault ID>/api/v1` using the daemon API key. See
  [Use a hosted vault](usage/providers.md#use-a-hosted-vault).

### Improvements

- Run MCP `search_documents` without naming a profile. It picks one the same
  way as `answer_question` and names the profile it used.
- Read a document's current text with `docbank rendition window id:13` when
  only one rendition has text. Otherwise the command lists the choices.
- Index documents for local search by meaning on slow CPUs. The built-in server
  now receives smaller requests with a longer timeout.
- Continue browser uploads after the connection drops. The app reconnects and
  checks stored files before sending their bytes again.
- Check which documents received a tag after Docbank loses the result of a tag
  change, then retry only the ones that still need it.
- Recover from a reader that fails to load with **Reload Docbank**.
- Use `docbank kata cite` with any Kata API schema from 0.21.0 within major
  version 0, including Kata v0.22.0 and v0.23.0.

### Bug fixes

- Retry a stalled or interrupted cursor answer during `docbank push --watch`. A one-shot push now reports the interruption.

- Save Voyage embeddings when Voyage returns `"text": null` with a valid
  vector. Previously each retry paid for the same failed job.
- Keep running PDF jobs on macOS after one large job. Previously every later
  job was refused until the daemon restarted.
- Free unused memory before refusing or cancelling a PDF job instead of failing
  it because of earlier work.
- Stop writing PDF library settings into your config directory. A failed write
  could flag a valid PDF as `page_count_unavailable`.
- Keep page-level text for Docling PDFs that contain tables, pictures, or scans,
  so citations point to pages and scans keep their OCR text. Rebuild existing
  renditions to apply the fix.
- Stop flashing console windows on Windows when the daemon renders or stamps
  PDFs.
- Let `docbank daemon stop`, `daemon restart`, and upgrades finish in
  containers that run without an init process.
- Retry watched imports whose processing could not be queued. Their error shows
  in `docbank watch list` and the Jobs panel until processing is queued.

## [v0.17.0](https://github.com/kenn-io/docbank/releases/tag/v0.17.0) — 2026-11-05

### Upgrading

- Claim each existing backup repository with `docbank backup claim` after
  upgrading.
- Run `docbank processing probe` again for any capability manifest made for the
  retired `mistral-ocr-4-0` model, then review consent.
- Many commands moved under `document`, `vault`, `email`, and `report`, such as
  `docbank document add` for `docbank add`. The
  [older spellings](cli-reference.md#command-groups-and-older-spellings) still
  work for at least one release and print a warning, so update scripts now.

### New features

- Read PDFs and Markdown inside Docbank. The PDF reader includes search,
  selectable text, thumbnails, zoom, and printing.
- Review and redact a PDF in the browser using the reader's navigation and zoom.
  Draw masks, inspect verified pages and sanitized text, then confirm a ZIP
  download. The original stays unchanged.
- Produce reviewed redactions with Bates numbers and unique page identifiers,
  and recover retained PDFs by number through Productions. Number reservation
  requires keeping the unredacted original indefinitely.
- Verify saved redaction ZIPs offline against their review files, including
  masks and searchable text. Package completed numbered deliveries with
  recipient load files using `docbank redaction package`.
- Inspect PDF encryption, signature coverage, embedded files, JavaScript, and
  launch actions. Search these recorded facts with `--pdf-filter` or web Query
  syntax. Signature coverage checks byte ranges without validating certificates
  or cryptographic signatures.
- Add web documents with
  `docbank document add https://example.com/filing.pdf --dest /inbox`. Docbank
  records the requested and final URLs, fetch time, and supplied cache headers.
  Repeating the import skips unchanged bytes.
- Upload whole folders, including subfolders, from the browser.
- Search Photos by image content with Meaning or Hybrid. When image search is
  unavailable, Photos returns metadata matches and explains why.
- Review suggested photo captions, tags, visible text, and rotation corrections
  after configuring a vision provider and granting consent. Accept or dismiss
  suggestions, with Undo for your decisions.
- Find and name faces in photos. Draw faces manually or enable detection with
  consent, then browse, rename, and merge people on the People page.
- Review suggested keeper frames within burst stacks, groups of neighboring
  shots. Library and Cull, the photo review view, support accepting or
  dismissing proposals together and undoing the decision.
- Sync photo ratings, captions, rotation, keywords, and other decisions through
  XMP sidecars, metadata files kept beside originals in the vault. Separate
  edits merge, and conflicting values require your choice. Source folders
  remain untouched.
- Schedule automatic backups with retention for scheduled captures. Change the
  interval, retention count, and Hidden photo unlock lifetime without restarting
  the daemon.
- Configure watched inboxes to apply existing tags and queue profile processing,
  such as OCR. Missing tags hold new imports until the tags exist. Processing
  requires current consent and runs only for versions imported while consent is
  active.
- Capture watched saves promptly with `capture_on_change = true` or
  `docbank push --watch --capture-on-change`. Exclude temporary file families
  with glob-based `exclude_patterns`. Prompt capture is optional and best
  effort.
- Follow vault changes with `docbank changes --follow --json`, HTTP, or MCP
  `list_changes`. Saved cursors resume after disconnects. Clients with expired
  cursors must rescan the vault.
- Gather question evidence with MCP `answer_question`, including matched
  passages and reasons search coverage is incomplete. The tool returns evidence
  for the caller to assess.
- Check answer figures against saved citations with MCP `check_answer`. The
  check recognizes equivalent date and currency spellings, but a match
  establishes only that the figure appears in cited text.
- Request consented reranking through MCP `search_documents` and receive its
  status and relevance scores.
- Connect clients using configuration printed by
  `docbank mcp config --client claude-code` or `--client codex`. The daemon also
  supports optional read-only MCP HTTP hosting with a separate bearer
  credential.
- Expose vault summaries, document lists, and search from embedded Go
  applications through `Vault.CallReadTool`, without starting a daemon. Calls
  require whole-vault access.
- Quote verified document passages into Kata issues and check later whether the
  source is unchanged, changed, or gone. MCP writes require
  `--allow-kata-writes`.
- Run Mistral OCR profiles through the daemon and create capability manifests
  with `docbank processing probe`.
- Process password-protected PDFs through Docling and Mistral using
  `[media].pdf_passwords_file`. The archived original stays encrypted. Docling
  jobs also accept selected PDF page ranges.

### Improvements

- Navigate Documents and Photos through a shared layout with preview, details,
  history, and tags together. Searches, Productions, Imports, and Trash open as
  pages with browser history support.
- Open links to an exact document version after sign-in, including versions
  beyond the newest 1,000 listed in history.
- Search vaults with more than 4,096 live files by meaning through the CLI,
  terminal browser, web app, and MCP filter searches.
- Run semantic and similar-document searches with shorter preparation delays and
  less memory use in large vaults. Semantic and hybrid searches also stop
  blocking imports while loading their indexes.
- Read documents faster through MCP in large vaults. In a measured 100,001-file
  vault, reading a 4 MiB PDF drops from 205.8 seconds to 0.95 seconds.
- Add files and import photos faster into large folders. Synthetic SQLite
  measurements reduce per-file add cost in a 100,000-file folder from 60 ms to
  0.04 ms.
- Add text files without repeating whole-vault text work. Publishing a 2 KB text
  file takes about 1.5 ms with CGO SQLite at both 1,000 and 10,000 text
  documents.
- Browse large folders and photo libraries faster. Load time for each photo page
  no longer grows with every photo already loaded.
- Move documents, assign heavily used tags, page through audit history, and
  empty trash faster in large vaults. Background storage cleanup also holds up
  other writes for less time.
- Build embeddings with less slowdown as completed work accumulates. Idle vaults
  skip repeated embedding discovery, and unchanged vaults avoid blocking writes
  during text-extraction checks at restart.
- Keep open photo views current after changes from other tabs, imports, workers,
  or the CLI while preserving selection, scroll position, and metadata drafts.
- Jump to a year or month in Library and albums while keeping the current search
  and filters. Date navigation requires capture-date sorting.
- Find commands in grouped `document`, `vault`, `email`, and `report` help. Help
  and errors provide clearer recovery steps.
- Hide archived documents whose watched source is known to be gone with
  `--source-present`, without deleting them.
- Reuse matching saved vectors after supported endpoint, timeout, or
  batch-policy changes. Grant consent and explicitly select documents under the
  updated profile.

### Bug fixes

- Preserve a watched document's history across unambiguous renames observed
  while the daemon runs. Watched folders also detect timestamp-preserving edits
  on filesystems with independent change times.
- Keep `push --watch` from rereading unchanged file contents on every scan. On
  filesystems whose change time follows modification time, same-size edits that
  restore modification time can remain undetected.
- Import more Fast Web View PDFs and PDFs saved by Word or Excel without false
  cross-reference errors. Some Fast Web View PDFs with large first-page tables
  remain unsupported.
- Avoid memory refusals caused by accumulated retired runtimes during multi-page
  native PDF reviews and redactions.
- Give `docbank push` up to five minutes to receive each committed upload
  receipt, preventing premature failures on slow or busy storage.
- Keep live daemons discoverable in containers and report a busy vault before
  attempting to start a second daemon from a sandbox.
- Stop canceled vault opens, database operations, and queued mutation waits when
  the caller gives up.
- Start web and HTTP MCP launchers despite mistakes in unrelated configuration
  sections. Daemon configuration failures identify the section and reason.
- Open double-tapped photos fitted to the screen on touch devices.
- Retry email publication release after temporary database lock contention
  clears.
- Direct Homebrew installations to `brew upgrade docbank` so self-update does
  not overwrite the package-managed binary.
- Avoid excessive memory allocation when decoding crafted VP8L images.

### Contributors

Thank you to [Marius van Niekerk (@mariusvniekerk)](https://github.com/mariusvniekerk),
[Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.17.0.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.16.0...v0.17.0).

## [v0.16.0](https://github.com/kenn-io/docbank/releases/tag/v0.16.0) — 2026-10-23

Docbank 0.16.0 builds with Go 1.27.3, which stops trusting a small set of
intermediate certificates (CVE-2026-111943). Upgrade to get the fix; if you
build from source, use Go 1.27.3 or newer. Applications that embed Docbank must
change the import path from `go.kenn.io/docbank` to
`go.kenn.io/docbank/docbank`; the package name stays `docbank`.

### Upgrading

- The first open after upgrading from v0.15.1 or v0.15.2 rebuilds the vault
  database and keeps a `.schema-v29.bak` recovery copy beside it. Leave room for
  the extra copy.
- Backups made by 0.16.0 use metadata format v2 and cannot be restored by
  v0.15.x. Backups from earlier releases still restore on 0.16.0.
- After the upgrade, Docbank re-extracts source metadata, re-reads camera
  serials, and regenerates built-in photo previews once in the background. Burst
  stacks treat photos as having no camera serial until that finishes.
- If you run the optional Linux page runtime, rebuild `docbank-page-inspect` and
  update its `[page_runtime.inspector] sha256` pin for inspector protocol v2.
- If you run the GLM-OCR service, rebuild its image. Docbank 0.16.0 rejects the
  previous image's deployment fingerprint.
- Scripts that parse `hits` from `docbank search --json` should pass
  `--mode lexical`. With query-capable embeddings configured, plain search now
  returns the hybrid report.

### New features

- Add photos from the Photos view by picking a folder or files. The browser
  uploads them itself, so this works when signed in to a Docbank on another
  machine. RAW, JPEG, and XMP files that share a name in the same folder become
  one photo. To resume an interrupted import, choose Resume import in the same
  browser and pick the same files again.
- Open a photo in a viewer over the Library with Enter or a double-click. Step
  through results with the arrow keys or thumbnail rail, zoom in, read camera
  and exposure details, and view the verified original of JPEG, PNG, or WebP
  photos.
- Browse photos by year, month, or day in Timeline. `docbank photos timeline`
  prints per-day counts as JSON.
- Search photos by filename, camera, lens, location, caption, creator,
  copyright, rating, flag, and label. Filters show counts across every match,
  and RAW/JPEG pairs appear as one tile.
- Save a photo search as a smart set, then freeze its results into an album that
  keeps its photos when the search changes.
- Sort, rename, star, duplicate, and choose covers for albums in the web app.
  Add photos with the picker, by dragging onto an album, or with the `B` key,
  and remove them with Remove from album. Deleting an album keeps its photos in
  Library.
- Edit ratings, flags, color labels, captions, creator, copyright, rotation, and
  keywords for one photo or a selection, with undo. Each file in a RAW/JPEG pair
  keeps its own values, and unedited files take rating, flag, label, caption,
  creator, copyright, and rotation from imported XMP sidecars.
- Cull a Library or album full screen with P, X, and U for pick, reject, and
  unflagged. Progress survives a browser restart, and compare mode shows 2 to 8
  photos with linked zoom.
- Stack burst shots taken from the same import folder and camera within a 1 to
  30 second gap (default 2). In Cull, Keep current, Keep all, or Keep selected
  decides every frame in a stack at once, with one undo.
- Move rejected photos to trash after previewing them. Trash and restore keep
  RAW, JPEG, and sidecar files together, and trashed photos keep their album
  memberships.
- Hide photos behind a passcode. An unlock lasts five minutes, Hidden locks
  again when you switch tabs or close the page, and five wrong passcodes within
  a minute lock it for five minutes.
- Browse GPS-tagged photos on a map with numbered clusters, for the whole
  library or one album. Configure `[web.map_tiles]` to enable it; the daemon
  fetches tiles, so the provider's keyed URL never reaches the browser.
- Export the current view or a selection of up to 16 photos as JPEG or PNG in a
  verified ZIP. Choose quality, long edge, and whether to keep metadata; GPS
  removal is on by default.
- Copy photos into an empty folder on the daemon host for editing with
  `docbank photos checkout create`, by asset, album, year range, or `--all` with
  `--byte-limit`. `docbank photos checkout commit` saves edited copies as new
  versions, and `docbank photos checkout scan` previews the commit.
- Record face boxes, or mark a person as present in the whole photo. Faces link
  to the same people records documents use, and `person:` search finds matching
  photos and documents.
- Filter photos by measured quality with terms such as `brightness_min:0.4` and
  `color_blue_min:0.5`. Focus and blur scores measure only coarse contrast, and
  unscored photos match `unevaluated:true`.
- Archive a local folder into a Docbank vault on another machine with
  `docbank push`. Later runs upload only changed files as new versions, local
  deletions never delete archived copies, and `--watch` keeps pushing as files
  change.
- Sign in to the web app with the configured API key when Docbank runs behind an
  HTTPS proxy with `[web] public_origin` set. The key must be at least 32
  characters. Each browser tab gets its own session, which expires after 24
  hours by default (`[web] session_lifetime`), and `docbank web sessions` lists
  and revokes them.
- Run Docbank on a trusted container network with environment variables and
  mounted key files such as `DOCBANK_BIND_ADDR`, `DOCBANK_ALLOWED_HOSTS`, and
  `DOCBANK_API_KEY_FILE`. The MCP listener needs its own token from
  `DOCBANK_MCP_HTTP_TOKEN_FILE`, and Docbank still listens only on loopback by
  default.
- Redact native PDFs with `docbank redaction prepare`, `resolve`, and `render`,
  which writes a ZIP with `redacted.pdf`, `redacted.txt`, and `receipt.json`.
  Every page area Docbank cannot map to text must be masked. Redaction needs
  Linux amd64 with the page runtime configured and accepts PDFs up to 64 MiB and
  16 pages.
- Plain `docbank search` uses hybrid ranking automatically when query-capable
  embeddings are configured, and prints the reason if a hybrid attempt falls
  back to lexical search. `--agent` prints one line per hit, and `--fuzzy` adds
  filename and path matches with one typo.
- Convert PDFs, images, text files, and supported office documents through a
  configured Docling service with the existing plan, consent, and build
  commands.
- Index extracted document text, including Docling Markdown, with Voyage text
  embeddings for semantic and hybrid search.
- Import AAC and ALAC M4A recordings, with supplied transcripts and captions.
  WAV, MP3, and M4A uploads and supplied-transcript processing accept recordings
  up to 4 GiB; lower the limit with `[media].max_source_bytes`.
- Read a document's original bytes, up to 32 MiB, through MCP with
  `read_document_content`. Each read is tied to the version's size and SHA-256,
  so you can verify the assembled file.
- Reopen a saved quotation after the document changed with
  `resolve_text_citation`, and page through the surrounding Markdown with
  `get_text_outline` and `read_text_section`.
- Remove recovery points with `docbank backup forget` and reclaim storage with
  `backup prune`. `backup create` and `backup list` show what each snapshot
  contains, including photos, albums, and checkouts.
- Copy individual files out of a backup from embedded Go applications without
  restoring the vault, even after the original vault is gone.
- Free a live report slot with `docbank search-export release` or the MCP
  `release_report` tool, enabled with `docbank mcp --allow-report-writes`.
- Pause and resume photo imports, previews, and storage work from the Background
  jobs drawer or `docbank jobs`, and run 1 to 4 previews at once. Pauses persist
  across daemon restarts.
- Process an in-memory document through the `document/mistral` Go package with
  `PrepareMemory`, so decrypted PDFs never touch disk.

### Improvements

- Import locally, re-import with `--replace`, and run `docbank push` on up to 32
  files at a time; `--watch` still pushes one file at a time. In the project's
  Linux measurements, a new CLI import of 1,259 files went from about 31 seconds
  to about 6. Re-imports skip duplicates under 64 KiB (previously 4 KiB) without
  staging them.
- Restart the daemon faster: later restarts skip text that is already
  searchable. On vaults with older document versions or past extraction
  failures, restarts were about 4.7 times faster in the project's Linux
  measurement.
- Load duplicate pages, large-folder and content searches, document and
  collection lists, quality reports, tag lookups, trash, albums, and saved-query
  runs faster in large vaults.
- Place photos without a capture date in the grid, Timeline, and date filters at
  their file's earliest recorded modified time, labeled File modified.
- Hide groups with no values in the documents Refine sidebar.
- Find commands faster in `docbank --help`, which groups them by task, and in
  subcommand help, which now includes examples.
- See in the processing plan when Docbank will refuse to send a file to the
  provider. Starting that plan fails with a 422 error, and the web drawer
  disables consent.
- Turn off anonymous telemetry with `DO_NOT_TRACK=1`. CI runs and non-release
  builds send none, and usage reports count additions, searches, and explicit
  opens.
- Supplied-transcript and supplied-captions profiles accept 4 GiB recordings,
  which changes their profile identity. Earlier consent stops applying, queued
  work from before the upgrade fails, and earlier transcripts count as uncovered
  until reprocessed.
- Install Ubuntu's fixed CA package, pip 26.2.2, and certifi 2026.10.19 in the
  GLM-OCR image for the eMudhra fix.
- Print daemon error messages once in CLI output.

### Bug fixes

- Generate previews for photos with embedded color profiles, including
  Photoshop's Uncalibrated tag. Display P3 and Adobe RGB photos convert to sRGB.
- Preview JPEGs above 100 megapixels at one-eighth scale instead of failing, up
  to 1,000 megapixels for progressive and 200 for baseline JPEGs.
- Show PNG photos upright when they store rotation after the image data.
- Accept PDFs with harmless trailing data after `%%EOF`, and reject PDFs with a
  forged cross-reference pointer after a payload.
- Email, PDF export, and audit commands no longer fail intermittently when the
  daemon replies before the CLI finishes its ownership check.
- Windows commands no longer slow down as the lock registry grows.
- Clean up old search data after a backup restore or an upgrade from v0.15.0 or
  v0.15.1.
- Renewing consent within the same clock tick, or after the clock moves
  backward, starts a new job instead of reusing the old consent's job.
- Vault shutdown waits for canceled writes to roll back, so deleting a vault's
  files right after closing it no longer fails on Windows, and cached search
  results become unavailable before shutdown returns.
- Docling ASR applies the same network rule as Docling document conversion. With
  `trust_boundary = "operator_network"`, allowed networks must be loopback,
  private, or shared (including `100.64.0.0/10`); a config that allows a public
  network no longer starts and should switch to `hosted_provider` with HTTPS.

### Contributors

Thank you to [Marius van Niekerk (@mariusvniekerk)](https://github.com/mariusvniekerk),
[Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.16.0.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.15.2...v0.16.0).

## [v0.15.2](https://github.com/kenn-io/docbank/releases/tag/v0.15.2) — 2026-10-09

### New features

- Search transcripts for exact recordings through `/api/v1/search`. When
  recordings share the same audio, matches identify the selected recording so
  callers open the right message. Removed or changed recordings no longer crowd
  out valid results. See [exact-recording search](agents/integration.md#search-transcripts-for-exact-recordings).
- Anonymous usage reporting now includes active session duration in four
  buckets: under 1 minute, 1 to 5 minutes, 5 to 30 minutes, and over 30 minutes.
  Time spent in background browser tabs does not count.

### Improvements

- Resolve nested document paths faster in CLI and HTTP requests.
- Load collection member pages faster, with larger gains for documents stored
  at the root.
- Expanded and reranked document searches spend less time checking result paths.
- Import identical content under different filenames faster while keeping the
  documents distinct.
- Follow a new [configuration recipe for optional EmbeddingGemma 2 text retrieval](configuration.md#optional-embeddinggemma-2-text-recipe)
  with a separately provisioned model service. Actual model inference remains
  untested.

### Bug fixes

- Open document stores created with v0.15.0 again after the v0.15.1 upgrade
  error. The upgrade keeps a `.schema-v28.bak` recovery copy and preserves
  existing processing consent and pending work. Upgrades from v0.12.0 through
  v0.14.0 also retain pending storage moves and cleanup records. See
  [released upgrades](architecture/storage.md#released-upgrades).
- Backup and restore read existing packed content larger than 512 MiB on 64-bit
  systems without rewriting it.
- Format inventory keeps metadata extraction marked as qualified when Docbank
  is built with a newer Go toolchain. Tested parsers no longer lose that status
  solely because the Go version changes.

### Contributors

Thank you to [Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.15.2.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.15.1...v0.15.2).

## [v0.15.1](https://github.com/kenn-io/docbank/releases/tag/v0.15.1) — 2026-10-08

### New features

- Browse photos from the sidebar in a grid grouped by month or capture session.
  Select photos with clicks or touch checkboxes, adjust grid density, and keep
  your selection and scroll position when switching between Documents and Photos.
- Organize photos into albums through `docbank photos albums` and HTTP. Add
  selected photos or all photos matching a query, choose covers, star albums,
  and filter photos by album with `set:`. Removing photos from an album or
  deleting an album keeps the files.
- Match recording search results to the exact saved transcript after a
  replacement or retry. Transcript responses include optional IDs for the build
  and supplied input.

### Improvements

- Open collections and page through their files faster as your document store
  grows.
- Import new files faster with fewer disk waits.
- Re-import folders and repeat uploads faster for files smaller than 4 KiB under
  the default compression policy.
- Anonymous usage reporting counts each screen once per local document store
  per UTC day for each interface, including across restarts. The privacy dialog
  explains screen reporting in the browser and terminal UI.

### Bug fixes

- Restoring a backup keeps large originals compressed instead of leaving them
  uncompressed and inflating storage use. Existing backups need no conversion.
  Restore still requires temporary space for raw and compressed copies of each
  individual file.
- The public website loads its stylesheets and JavaScript without getting stuck
  in a redirect loop.

### Contributors

Thank you to [Rod Boev (@rodboev)](https://github.com/rodboev) and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.15.1.
See the [full contribution history](https://github.com/kenn-io/docbank/compare/v0.15.0...v0.15.1).

## [v0.15.0](https://github.com/kenn-io/docbank/releases/tag/v0.15.0) — 2026-10-05

### New features

- Process selected document versions from the web app, TUI, CLI, HTTP API, or
  embedded Go API. Review what providers receive before granting consent, follow
  job progress, and read verified renditions, the extracted Markdown DocBank
  retains. Restored vaults require fresh consent for network processing.
- Inspect processing coverage and retained text without starting work. Use
  `docbank processing coverage` for an exact version and
  `docbank rendition window` to read text in bounded sections.
- Resolve saved citations to the exact retained text through HTTP or embedded
  Go. Reads refuse unavailable or mismatched references instead of substituting
  newer text.
- Search by meaning from the web app and TUI with a configured embedding
  service. Optional ZeroEntropy or Cohere reranking reorders results using
  disclosed excerpts. Find similar documents using stored embeddings without a
  provider call.
- Save complete queries and reusable highlight sets, validate field and Boolean
  expressions, and browse frozen query results. Rows, counts, and facets stay
  fixed while documents change.
- Select document ranges, apply tags to a selection atomically, and export
  checked rows as CSV. Keyboard shortcuts support browsing, selection, and tag
  assignment.
- Preview and export exact document versions as verified ZIP bundles. The web
  app supports selections, pages, and frozen queries; CLI and MCP exports
  support up to 1,000 selected originals, including historical versions.
  Explicitly release completed jobs to free export slots.
- Recover saved export plans and inspect missing outputs through CLI and MCP.
  Existing plans remain available without creating another preview.
- Create dated search-count reports for all documents, import collections, or
  exact selected versions. Review ambiguous dates and download CSV results with
  a frozen evidence ZIP. CLI and MCP support report inspection, history, and
  download; live reports expire after 30 minutes.
- Preflight and import load-file packages, which pair document files with review
  metadata and page maps. Directory and ZIP imports preserve supplied text,
  labels, family relationships, and custodian claims.
- Export frozen document selections as DAT packages with PDFs or images, or CSV
  packages with native files. Selected-page exports retain their original
  source-page numbers.
- Publish selected pages as Bates-stamped PDFs with sequential page labels.
  Preview labels before reserving a range, and download output checked against
  the selected pages. Abandoned numbers remain unavailable for reuse.
- Import MBOX and Google Takeout ZIP archives as individual emails with
  attachments as child documents. Interrupted imports resume after the last
  saved message, and repeated messages remain separate occurrences.
- Read archived email in the web inspector with decoded or raw headers and HTML
  or plain-text bodies. Follow attachments and parent messages at their exact
  versions, including nested emails.
- Retain email PDFs with headers, full body text, inline images, and attachment
  inventories. Rendering requires opt-in Linux setup; retained PDFs remain
  downloadable after restore and on macOS or Windows. Batch exports include
  retained PDFs and attachment occurrences.
- Retain supplied WAV and MP3 recordings, import transcripts, or transcribe
  audio through configured Docling services. Read exact-version transcripts with
  speaker labels and timing, and receive matched recording intervals in search
  results.
- Associate manually imported recordings with remote references. DocBank
  recognizes Cap Cloud, registered self-hosted Cap, and Loom links; automatic
  acquisition remains unavailable. Loom imports accept exported MP4 and SRT
  files. Check a recording-link submission by operation ID without resending its
  private link.
- Group matching RAW, JPEG, and XMP files as one photo during import. Ambiguous
  groups remain available for manual pairing. Browse photos by camera, lens,
  ISO, capture date, GPS, kind, or asset ID, with RAW/JPEG pairs shown once.
- Read photo and video metadata from exact originals, including supported camera
  RAW formats and large JPEG, TIFF, and MP4 files. Photo place-name lookup runs
  offline. Embedded applications can request retained previews at 512px, 2560px,
  or 4096px for supported formats.
- Create, rename, retire, merge, and split people through CLI and API, and read
  person records through MCP. Backups preserve people, custodian information,
  and decisions; restore rebuilds document–person links.
- Create, verify, restore, and clean up backups from embedded Go applications
  without a daemon. Include application-owned recovery files in the same
  snapshot, restore after losing the original vault, and select the SQLite
  driver.
- Back up and restore objects larger than 4 GiB, including embedded recovery
  files. New large-object snapshots require reader version 5; recovery files
  over 64 MiB require reader version 6. Upgrade shared repository readers before
  creating those snapshots.
- Choose import files with include and exclude glob patterns. Use
  `docbank add --replace` to update an existing document's history. Existing `--exclude`
  values now use glob matching.
- Inspect locally extracted source metadata and available MD5 fingerprints
  through document details. HTTP and embedded Go callers can append or correct
  provenance after import. Embedded callers can also make content replacement
  conditional on the revision they read.
- Connect local agents with `docbank mcp` to browse, search, and read exact
  versions through the daemon. Processing, report, export, and package writes
  require their respective opt-in flags.
- Extract EPUB text locally in the daemon. Go integrations also gain local and
  hosted extraction providers and embedding adapters for OpenAI, Cohere, Gemini,
  ZeroEntropy, and operator-run compatible services. Availability depends on the
  interface and configured provider.
- Process additional formats through Mistral in Go applications, including PPTX,
  fourteen text formats, and Office files converted locally to PDF. Replace v3
  capability manifests with freshly probed v4 manifests before processing any
  format. Text uploads use byte limits without a pre-upload page or spending
  bound.
- Verify Msgvault transfer directories, ZIPs, and legacy JSONL exports locally
  with `docbank transfer verify`.

### Improvements

- Navigate the web app through a labeled sidebar, clickable folder breadcrumbs,
  and a slide-out menu on narrow screens. File icons and readable type names
  replace raw media types in the list.
- Find related tags under shared slash-separated prefixes. Tags keep consistent
  colors across the catalog, filters, and assignments, including after renaming.
- Import large directories and upload batches faster, without imports slowing
  progressively as sibling counts grow. CLI commands also start faster.
- Search large filename sets and return large result pages faster. HTTP and
  embedded Go callers can set `content_first` to place document and transcript
  matches ahead of filename-only matches.
- Browse large directories and heavily used tags faster. Document details,
  downloads, vault information, and storage reports also take less time.
- Inspect format capabilities with `docbank formats`, including distinctions
  between recognition, retention, extraction, and provider qualification. On
  macOS, import preflight counts cloud placeholders and failed downloads explain
  how to make files available locally.
- Open vaults when the account home is unwritable by setting `DOCBANK_LOCK_DIR`
  to a writable absolute directory. Processes accessing overlapping vaults must
  share that setting.
- Report anonymous daemon activity and web app opens by default. Events exclude
  document content, filenames, paths, tags, and searches. Set
  `DOCBANK_TELEMETRY_ENABLED=0` and restart the daemon to opt out.
- Refuse private-file writes on Unix locations where DocBank cannot verify
  private permissions, including NFS and FUSE mounts. This affects restored
  configuration and web launch files.

### Bug fixes

- Identify JPEGs from their contents even when a Windows registry change assigns
  the `.jpg` extension the wrong type. YAML and TeX files also count as
  searchable text. Already stored files retain their existing types.
- Keep exclusively held files pending in Windows watched folders until they
  become readable, then wait for a fresh settle window. Retry when a checked
  file changes into a directory before opening.
- Keep `docbank info` and `docbank storage status` readable when packing removes
  loose files during a status scan.

### Contributors

Thank you to [Joi Ito (@Joi)](https://github.com/Joi),
[Marius van Niekerk (@mariusvniekerk)](https://github.com/mariusvniekerk),
[Rod Boev (@rodboev)](https://github.com/rodboev),
[@salmonumbrella](https://github.com/salmonumbrella), and
[Wes McKinney (@wesm)](https://github.com/wesm) for their contributions to v0.15.0.

See the [full release contribution history](https://github.com/kenn-io/docbank/compare/v0.14.0...v0.15.0).

## [v0.14.0](https://github.com/kenn-io/docbank/releases/tag/v0.14.0) — 2026-08-23

### New features

- Add reusable embedding plans for Go applications.

### Improvements

- Adopt Go 1.27 and JSON v2, including the CI lint toolchain.
- Probe interleaved documents per format and mixed batches.
- Add media detection and fail-closed Voyage multimodal embedding contracts.
- Expose Mistral integration contracts.

## [v0.13.0](https://github.com/kenn-io/docbank/tree/v0.13.0) — 2026-08-18

### New features

- Add storage-neutral Go packages for deterministic document normalization,
  including normalized units, headings, spans, chunks, and checksums.
- Add bounded Mistral OCR processing with format detection, private staging,
  capability manifests, authenticated probes, retry handling, and fail-closed
  upload authorization.

### Breaking changes

- Move the public SQLite driver imports from `go.kenn.io/docbank/pkg/sqlite`
  to `go.kenn.io/docbank/sqlite`, including the `mattn` and `modernc`
  subpackages. Embedded applications must update these imports when upgrading;
  driver APIs and behavior are unchanged.

## [v0.12.0](https://github.com/kenn-io/docbank/tree/v0.12.0) — 2026-08-01

### New features

- Add verified multi-store storage with configurable local filesystem and
  S3-compatible blob placement.
- Upload new documents and download current or retained historical versions
  through the web application with integrity verification.
- Inspect document history, provenance, permanent audit records, background
  jobs, backups, and physical storage in the web application.
- Browse tags, assign them to documents, and manage tag definitions in the web
  application.
- Manage recoverable trash in the web application and TUI.
- Inspect tags, background jobs, backups, and physical storage in the TUI.

### Improvements

- Report packed storage left behind after a restore so operators can see what
  still awaits reclamation.

## [v0.11.0](https://github.com/kenn-io/docbank/tree/v0.11.0) — 2026-07-23

### New features

- Open and browse a vault in a local web application.
- Explore documents and audited history in a read-only analytical TUI.
- Schedule bounded automatic vault packing.
- Manage multiple permanent audit scopes.
- Inspect nodes, create virtual directories, and download documents from the
  CLI.
- View document provenance through the CLI and embedded Go API.
- Search by directory, tag, media type, and modification time.
- Access physical write receipts through the embedded Go API.

### Improvements

- Reset vaults fail closed when storage safety cannot be confirmed.
- Record shared tag changes across all applicable audit scopes.
- Report effective watched-inbox status.
- Delay watched-file ingestion until files are old enough to be stable.
- Publish verified downloads atomically without leaving partial files.
- Report maintenance lock contention immediately.
- Display concise human-readable timestamps.

## [v0.10.1](https://github.com/kenn-io/docbank/tree/v0.10.1) — 2026-07-22

### New features

- Browse permanent audit history across an entire scope.
- Reorganize multiple documents atomically, so every move succeeds or none do.
- View the currently selected vault with `docbank info`.

### Improvements

- Show physical byte totals in the loose-blob packing backlog.
- Preserve operator-approved Markdown in annotated release tags and make
  release creation an explicit, human-reviewed workflow.

## [v0.10.0](https://github.com/kenn-io/docbank/tree/v0.10.0) — 2026-07-21

### New features

- Add bounded embedded APIs for document ingestion, retrieval, traversal, and
  maintenance.
- Add immutable embedded content-addressed storage APIs.
- Accept stable node IDs as reusable CLI selectors across document operations.

### Improvements

- Compress worthwhile new loose blobs while preserving their logical SHA-256
  identities and verified-read contract.
- Bound `tree` output and report truncation so large vaults remain manageable
  for people and agents.

## [v0.9.0](https://github.com/kenn-io/docbank/tree/v0.9.0) — 2026-07-19

### New features

- Search inside verified UTF-8 plain text, Markdown, JSON, and JSONL content,
  not only document names and metadata.

### Project changes

- License Docbank under the Apache License 2.0.
- Establish v0.9.0 as the first released storage-compatibility boundary.

## [v0.8.1](https://github.com/kenn-io/docbank/tree/v0.8.1) — 2026-07-19

- Publish a patch-level conformance-bootstrap release from the same source as
  v0.8.0. This gave updater checks two releases that both implement
  `docbank version`, allowing the complete update path to be exercised.

## [v0.8.0](https://github.com/kenn-io/docbank/tree/v0.8.0) — 2026-07-19

- Make CLI and daemon version reporting explicit and consistent through
  `docbank version`, `docbank daemon version`, and compatible-daemon checks.

## [v0.7.0](https://github.com/kenn-io/docbank/tree/v0.7.0) — 2026-07-19

- Automatically ingest stable regular files from configured watched inboxes.
- Preserve source identity without modifying the watched files, and append
  later byte changes as immutable versions of the same document.
- Expose watcher lifecycle and failures through supervised daemon jobs.

## [v0.6.0](https://github.com/kenn-io/docbank/tree/v0.6.0) — 2026-07-19

### Permanent audited history

- Permanently enroll a directory tree in auditing with a preview-first,
  acknowledged workflow.
- Record and browse audited filesystem ingest, content replacement and revert,
  moves and renames, trash and restore, and tag creation, assignment, rename,
  and deletion.
- Independently replay protected authority with `docbank audit verify` and
  prove that current chains extend a separately recorded evidence report.
- Preserve and validate audited history through backup, JSONL export, and
  restore.

### Automation

- Return structured receipts for virtual-tree mutations and typed JSON from
  established read commands.
- Publish stable CLI exit codes for usage errors, missing objects, stale state,
  busy resources, and integrity findings.

## [v0.5.0](https://github.com/kenn-io/docbank/tree/v0.5.0) — 2026-07-17

- Expose the embedded Go API directly from the module root.
- Create audit authority through production enrollment.
- Record audited content replacements and inherited audited node creation.
- Classify unavailable embedded content separately during verification, and
  report missing or size-mismatched bytes as `ErrContentUnavailable`.

## [v0.4.0](https://github.com/kenn-io/docbank/tree/v0.4.0) — 2026-07-17

- Page immutable content history and open any historical version through the
  embedded API's verified-read contract.
- Persist the initial audit enrollment authority for durable integrity
  verification.
- Support portable JSON representations of audit authority.
- Stabilize provenance as audit authority with canonical record shapes and
  deterministic collection ordering.

## [v0.3.0](https://github.com/kenn-io/docbank/tree/v0.3.0) — 2026-07-16

### Document workflows

- Edit documents interactively with verified, versioned content replacement.
- List, replace, revert, and explicitly prune immutable content versions.
- Add, remove, list, and use stable user-facing tags.
- Find documents by authoritative content hash.
- Preflight large imports without opening content, stream ingest progress, and
  honor explicitly named cloud-storage roots.

### Embedded and daemon operation

- Embed independently rooted vaults in Go applications with selectable SQLite
  drivers, packing, and bounded child traversal.
- Preserve stable vault and document identities across ingest and metadata
  operations.
- Supervise daemon background jobs and expose their current state.

## [v0.2.1](https://github.com/kenn-io/docbank/tree/v0.2.1) — 2026-07-13

This recovery release carried the v0.2.0 capabilities through a validated
six-platform release build after v0.2.0's tag did not produce a published
GitHub release.

- Create, list, verify, and restore incremental backups with portable JSONL
  metadata.
- Inspect packed storage, pack loose objects, reclaim sparse packs, and recover
  safely from interrupted pack retirement.
- Upload remote content with digest checks and verify content identity over
  HTTP.
- Run the complete Docbank CLI and daemon lifecycle natively on Windows.
- Stream verified loose and packed content within separate resource limits.
- Install checksum-verified archives on Linux, macOS, and Windows, on both
  amd64 and arm64.
- Validate all release builders before tagging and allow a recovery release to
  span an intervening unpublished tag.

## [v0.2.0](https://github.com/kenn-io/docbank/tree/v0.2.0) — 2026-07-13

### Backup and packed storage

- Create daemon-owned incremental snapshots with authoritative JSONL metadata.
- Verify backup repositories and restore through a confined, exclusive
  recovery workflow.
- Inspect packed storage, pack loose objects, and reclaim sparse packs with
  explicit maintenance commands.
- Preserve recoverability when an obsolete pack cannot be retired immediately.

### Portable clients and releases

- Upload remote content with digest checking and retrieve content through
  verifiable, bounded streaming reads.
- Run the complete daemon, CLI, lock, backup, restore, and self-update lifecycle
  with native Windows behavior.
- Build precompiled archives and installers for Linux, macOS, and Windows on
  amd64 and arm64.

## [v0.1.0](https://github.com/kenn-io/docbank/tree/v0.1.0) — 2026-07-09

### Core vault

- Store documents in a virtual SQLite/FTS5 tree backed by a durable
  content-addressed blob store.
- Import directory trees idempotently, preserve provenance, and suffix genuine
  filename collisions without modifying source files.
- Browse, search, move, trash, restore, empty trash, garbage-collect, and
  verify documents from the CLI.
- Keep permanent deletion explicit: `trash empty` and `gc` preview unless the
  operator authorizes the mutation.

### Daemon-first operation

- Run every standalone CLI data command through an auto-started,
  authenticated, loopback-only daemon rather than opening the vault directly.
- Expose the versioned HTTP API for tree, content, search, ingest, mutation,
  reclamation, and verification workflows.
- Coordinate daemon discovery, idle shutdown, and exclusive vault ownership.
- Configure server and web behavior in `config.toml`, generate an offline
  OpenAPI document, and self-update from verified GitHub releases.
- Bound search with `--limit` and report when additional matches exist.
- Publish Linux amd64/arm64 and macOS arm64 archives with SHA-256 checksums.
