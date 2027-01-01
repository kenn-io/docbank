---
last_edited: 2026-12-28
title: CLI reference
description: Every docbank command, with its flags, output formats, and error behavior.
---

# CLI reference

Use this page to look up command syntax, flags, output, and failure behavior.
If you are importing files for the first time, follow [Quickstart](quickstart.md).

Run `docbank --help` to see commands grouped by outcome, a numbered agent workflow,
selectors, output modes, environment settings, and exit codes. Then run `docbank <command> --help`
for a command's workflow and flags. Runnable commands include examples, and prerequisite
examples show where version, job, and snapshot IDs come from.

## Find a command by task

```text
docbank cli search "import a folder of PDFs"
docbank cli search pack loose blobs --json --limit 3
```

Describe a task to get up to five matching commands, then run the suggested
`--help` command for flags and examples. Quoting the task is optional. You can
set `--limit` from 1 to 20, and the default is 5. Discovery reads the current
command tree without loading configuration, opening a vault, contacting the
network, or starting a daemon.

Text output prints one command and summary per line, followed by a help hint.
With `--json`, the command prints one object containing `query` and `results`,
where each result has `command`, `summary`, and `usage`. If nothing matches, it
outputs `"results": []` and exits 0. Blank queries and invalid limits fail with
exit 2. Errors go to stderr, using the existing JSON error envelope when
`--json` has been parsed.

Results omit hidden and deprecated commands, help-only groups, completion,
discovery itself, `tui`, the `web` launcher, the `mcp` server, and
`daemon run`. Finite children such as `web sessions revoke` and `mcp config`
stay searchable. Results describe available commands; check their help for
prerequisites before you run them. To search stored documents, use
`docbank search <query>`.

## Command groups and older spellings

Use `document --help` for files, directories, and content history, `vault --help`
for vault identity and maintenance, and `email --help` for mailbox and email
operations. Search queries remain `docbank search <query>`; `report` manages
saved search-count evidence. Other domain groups keep their existing names.

| Older spelling | Canonical command |
| --- | --- |
| `add`, `cat`, `edit`, `get`, `mkdir`, `provenance`, `put`, `refs` | `document <same action>` |
| `restore`, `revert`, `stat`, `tree`, `versions` | `document <same action>` |
| `ls` | `document list` |
| `mv` (including `mv batch`) | `document move` (including `document move batch`) |
| `rm` | `document remove` |
| `info`, `gc`, `verify` | `vault <same action>` |
| `email-documents` | `email documents` |
| `email-pdf` | `email pdf` |
| `mailbox` | `email mailbox` |
| `search-export` | `report` |

Older spellings remain callable for at least one release, though they are hidden
from root help and completion suggestions. When you run an older spelling,
Docbank prints a deprecation notice on stderr. Flags, arguments, successful
stdout, exit codes, HTTP routes, MCP tools, and daemon launch commands keep
their contracts. Nested actions keep their flags and arguments too: for example,
`versions list` becomes `document versions list`. To pick up the new command
tree in your shell, regenerate installed completion scripts with
`docbank completion bash|zsh|fish|powershell`.

## Vault selection and execution

Vault commands use `~/.docbank` unless `DOCBANK_HOME` selects another location.
See [Configuration](configuration.md). `document list`, `document tree`,
`document stat`, `document cat`, `document get`, and `search` can also read a
hosted vault with `--provider` and `--vault`; see
[Read a hosted vault from the command line](usage/providers.md#read-a-hosted-vault-from-the-command-line).
Virtual paths are absolute, separated by
`/`, and case-sensitive. Errors go to stderr and return a nonzero exit code.
Parsing errors, such as unknown commands or flags, wrong argument counts, or
missing required flags, include usage or a help command. An unknown child of a
command group fails with exit `2`, while the bare
`docbank tag` still shows help and succeeds. Errors include a next-step hint,
or a command suggestion when Cobra can identify a likely typo. Hints name
canonical CLI commands and flags, even when you invoke an older spelling, and
they stay on stderr.

Within `document`, `rename` aliases `move`, `delete` aliases `remove`, and
`show` aliases `cat`. These aliases produce the same output and behavior:
`document show` prints original file bytes, and `document delete` moves a node
to trash.

Data commands send HTTP requests to the daemon and start it in the background
when needed, and they never open the vault directly. `docbank push` selects an
explicit keyed daemon with `--to` and does not start a local daemon.
`docbank daemon status` and `docbank daemon stop` also never start a daemon.
See [Daemon](architecture/daemon.md) and
[Ownership and concurrency](architecture/locking.md).

## docbank changes

```text
docbank changes [--after CURSOR] [--follow] [--json]
```

Read committed vault changes in cursor order. By default, each line has four
tab-separated columns: cursor, kind, node ID, and revision. With `--json`, the
command prints one JSON event per line. Pass `--after` to resume after a saved
cursor, or omit it to start at the oldest retained event. Pass `--follow` to
wait for new events after draining the backlog, and press Ctrl-C to stop
following cleanly. A successful finite drain prints `cursor: CURSOR` on stderr,
even when there are no events.

An expired cursor exits nonzero and tells you to rescan and resume with
`--after CURSOR`, including when expiry happens during streaming. An
interrupted drain or a later read failure also exits nonzero. The command
prints only change events, keeping HTTP completion and error records out of
stdout. Save the supplied cursor before rescanning. See
[React to vault changes](agents/integration.md#react-to-vault-changes) for
event kinds and retention.

## docbank kata

```text
docbank kata cite <path-or-id> --start N --end N [--quote TEXT] --title TITLE --idempotency-key KEY [--brief TEXT] [--json]
docbank kata cite <path-or-id> --start N --end N --issue PROJECT#REF [--json]
docbank kata cite <path-or-id> --citation citation.json --title TITLE --idempotency-key KEY [--json]
docbank kata context <issue> [--offset N] [--json]
```

Create or append a verified passage and read its current source state. This
command requires an enabled Kata connection. See
[Cite documents in Kata](usage/kata-evidence.md) for configuration, Unicode
ranges, retry behavior, and evidence compatibility.

## docbank email mailbox

```text
docbank email mailbox import <mbox-or-zip> [--dest /] [--dialect mboxrd|mboxo] [--id ID] [--job-id ID] [--preview] [--label-tag LABEL=TAG-ID]
docbank email mailbox status|watch|cancel|resume|continue <job-id>
docbank email mailbox receipts <job-id> [--after ORDINAL] [--limit 100]
docbank email mailbox register <archive-id> <description>
docbank email mailbox transfer <message.eml> --archive ID --reference REF [--dest /] [--settings ID] [--if-rev REV]
```

Imports stream caller-selected files to the daemon, and their upload progress
goes to stderr. Output is JSON. `watch` prints newline-delimited job snapshots
until the job reaches a terminal state. Canceling `watch` closes the observer
without stopping the job; to stop the import itself, run `cancel`. `import`
and `transfer` create missing `--dest` folders. Pass `--preview` to retain a
verified source without creating folders or importing messages. Receipt pages contain at most 100 occurrences, and you can pass the final
ordinal as `--after` to read the next page.

`--id` identifies the source upload and, by default, the import job. Repeat the
same ID to retry without resending verified chunks. To import the same sealed
source with different settings or a different destination, pass a distinct
`--job-id`.

Not in the latest release yet

```text
docbank email mailbox receipts <job-id> [--after ORDINAL] [--limit 100] [--outcome imported|rejected|pending|canceled]
```

Pass `--outcome rejected` to list only rejected messages with their subject,
sender, date, and reason.

Not in the latest release yet

```text
docbank email mailbox discard <upload-id>
```

`discard` deletes an unfinished upload, including its progress, and prints
nothing. The upload ID is the `--id` you passed, or the `Mailbox source` ID that
`import` printed to stderr. Once an upload is complete and sealed, `discard`
refuses it.

See [Mailbox archives](usage/importing.md#mailbox-archives) for retention,
limits, explicit continuation, and the EML transfer retry contract.

## docbank package

```text
docbank package preflight <local-dir> --profile dat-concordance-v1|csv-rfc4180-v1 --encoding ENCODING [--page-map-profile ID] [--map mapping.json] [--json]
docbank package import <preflight-id> --name NAME [--into /] [--party LABEL] [--operation-id UUID] [--accept-partial] [--index-supplied-text] [--json]
docbank package import status <operation-id> [--json]
docbank package import cancel <operation-id> [--json]
docbank package export <snapshot-id> <local-file> --profile PROFILE [--source-package UUID] [--bates-allocation UUID] [--overwrite]
docbank package list [--direction received|produced] [--after PACKAGE-ID] [--limit 100] [--json]
docbank package show <package-id> [--json]
docbank package members <package-id> [--after-ordinal N] [--limit 100] [--json]
docbank package record <package-id> <row-id> [--json]
```

You cannot permanently delete an imported package's documents. `document remove`
moves them to the trash, and
[`trash empty` keeps them there](usage/trash-and-gc.md#what-emptying-trash-keeps).

Import a review production as one auditable package. `preflight` validates a
directory holding the DAT or CSV load file, an optional OPT or LFP page map,
and the referenced original documents, images, and supplied text. It reports
diagnostics and keeps a short-lived preflight ID. Resolve any blocking
diagnostics before starting an import.

Warnings don't block an import. Read them, because `preflight` warns when:

- Files in the package belong to no record, so the import leaves them out. The
  warning gives their count and the first ten paths. The load files and hidden
  system files such as `.DS_Store` and `Thumbs.db` don't count.
- A document has a different number of image pages than the OPT page map
  declares. All pages of a multi-page TIFF count.
- A TIFF has more pages than the page map lists. Docbank keeps the file, but
  only listed pages get page numbers and count in exports.
- A row has no file, such as a withheld document. The import keeps the row's
  metadata as a package record without making a document for it, and finishes
  as `partial`. `status` names the row and its record ID for
  `docbank package record`. Exports leave the row out, and its Bates number
  can't be looked up. A package with no files at all is blocked.
- Rows share a first Bates number. The import keeps them all.

A name in the page map can be a document ID or a first Bates number, from the
mapped column or from `BEGBATES`. `preflight` blocks the package when a name
matches two rows.

Use `--encoding` to specify the encoding of the DAT or CSV load file: `utf-8`,
`utf-8-bom`, `utf-16le`, `utf-16be`, `windows-1252`, or `iso-8859-1`. `utf-8`
accepts a file with or without a byte order mark, while `utf-8-bom` requires
one.

The page map and each supplied text file can use a different encoding from the
load file. If one of these files has a byte order mark, that mark decides its
encoding. Without a byte order mark, Docbank uses the first encoding that reads
the whole file, trying the `--encoding` value, then UTF-8, then Windows-1252.
If `--encoding` is a UTF-16 value and a file starts without NUL bytes, Docbank
tries UTF-8 first. If `--encoding` is `windows-1252`, Docbank reads a UTF-8
file without a byte order mark as Windows-1252.

Paths in the load files can start with `.\` or `./`, or with a single `\` or `/`
before the volume's name. Docbank refuses other absolute paths, drive
letters, `..`, and other dot segments.

In a `--map` file, a date column's `date_format` can be `DD/MM/YYYY`,
`MM/DD/YYYY`, `YYYY-MM-DD`, or `YYYYMMDD`. Days and months in slash dates can
have one or two digits, and times can use the 24-hour clock or AM and PM.
Without `date_format`, Docbank refuses a slash date that could be read in
either day and month order, such as `3/4/2024`.

`import` starts a durable job from that preflight. While the job runs, keep the
source unchanged. The daemon verifies files against their preflight SHA-256
hashes and records a receipt for each committed record, and `status` reports
committed, gap, and total counts.

Without `--accept-partial`, the worker verifies every declared file before
creating document entries, and rejects the job if a file is missing, the source
inventory changes, or content does not match. With `--accept-partial`, the job
retains supported records, reports files that become unavailable as gaps, and
finishes as `partial` when it commits at least one record and reports gaps. Pass
`--index-supplied-text` to index the sender's text files for search. A text
file that is empty, unreadable, or larger than 4 MiB is kept but not indexed,
and so is the text of an original file that is empty. The import then finishes
as `partial`, even without `--accept-partial`, and `status` names the file and
reason as a gap.

An original PDF that needs a password to open doesn't block an import. If its
file name ends in `.pdf`, `preflight` warns with the name. The import keeps the
file as sent, finishes as `partial`, even without `--accept-partial`, and
`status` lists a gap such as `VOL001/NATIVES/A.pdf: PDF is password-locked`.
Under any other file name, the PDF is imported without a warning or gap.
`export-dat-pdf-v1` needs a page count for every PDF, so it refuses a document
whose only PDF is locked with `package_incomplete` and names the document. Bates
numbering a package that includes such a document fails with
`bates_page_count_mismatch`, which doesn't name the document. To extract the
PDF's text after the import, see
[Password-protected PDFs](usage/document-processing.md#password-protected-pdfs).

`cancel` stops a queued or running job. It keeps records already committed with
receipts and removes staged document entries that have no receipt, while shared
file bytes remain subject to ordinary garbage collection.

If you reuse the same preflight and import options with `--operation-id`, a
retry returns the original job. Use `list`, `show`, `members`, and `record` to
browse retained packages and their immutable rows, with page limits of 50, 100,
or 250. A blank `list --direction` is refused. Leave it out to list both
directions.

`export` builds a ZIP from a sealed package snapshot. Choose its layout with
`--profile`:

| Profile | Load files | Required for each document |
| --- | --- | --- |
| `export-dat-pdf-v1` | DAT and OPT | Produced PDF, or stamped PDF with Bates |
| `export-dat-opt-images-v1` | DAT and OPT | Page images |
| `export-csv-natives-v1` | CSV | Native file |
| `export-dat-lfp-images-v1` | DAT and LFP | Page images |

A page image, PDF, or supplied text never stands in for a native file. When an
imported record has none, `export-csv-natives-v1` fails with
`package_incomplete` and names the record, so choose a profile it can meet. The
other profiles leave `NATIVE` empty.

```text
docbank package receipts <package-id> [--after-row-id ID] [--limit 50|100|250] [--json]
```

Use `receipts` to list committed rows in row ID order, including rows retained
after a failed or cancelled import. Each line shows the source row number, row
ID, retained content version ID, and quoted load file name. Pages default to
100 rows; to fetch the next page, pass `next_after_row_id` to `--after-row-id`
(a malformed cursor returns 422). Wait until the import stops before paging,
because rows committed during the import can sort before your cursor. Unlike
`receipts`, `members` lists only the sealed snapshot and is empty without one.

In the web application, you can import a ZIP of the same layout through
**Import load files**. See the
[web application guide](usage/web.md#import-load-files).

## docbank labels

```text
docbank labels lookup <label> [--package UUID] [--label-set SET] [--provenance received|assigned] [--cursor CURSOR] [--limit 100] [--json]
```

Find every scoped occurrence or page that carries one exact Bates label. A
label is only unique inside its package and label set, so scope the lookup
with `--package` when senders reuse numbering. Received labels come from the
sender's load file, while assigned labels come from Docbank's own productions.

A blank `--package`, `--label-set`, or `--provenance` is refused. Leave the
option out to search every value.

For numbers Docbank stamped, the label set is the namespace ID shown by
`docbank bates namespaces`. Numbers reserved with `docbank redaction reserve`
belong to no package, so `--package` leaves them out.

In text output, an assigned match with a known page ends with `page N`, its page
in the document, and the document's version ID. Save that version with
`docbank document versions cat <version-uuid> > <local-file>`.

## docbank email pdf

```text
docbank email pdf <version-uuid> <local-file> [--paper A4|Letter] [--overwrite]
```

Request a retained PDF for one EML version through the daemon, wait for its
processing job, verify the bytes independently, and publish the local file
atomically. New requests require a configured local renderer. See
[Email PDFs](usage/email-pdf.md) for retained browser downloads and setup.

## docbank vault info

```
docbank vault info [--json]
```

Show which vault `DOCBANK_HOME` selects and confirm that its daemon is
reachable. Human output includes:

- The canonical local vault path and stable vault ID.
- Live file and directory counts, excluding the virtual root.
- Trash size.
- Retained version count and logical bytes.
- Tracked content blobs.
- Physical storage used by loose files and packs.

`--json` exposes the same values as stable fields. For automation, record
`vault_id` as the vault's identity and use `vault_path` only to confirm local
placement, because restoring or moving a vault changes its path without
changing its ID. Tracked blob totals can include content awaiting garbage
collection, and `storage` reports the files and packs currently occupying
physical storage.

## docbank formats

```
docbank formats [--family <family>] [--format <id> | --extension <extension>] [--json]
```

Report what the running Docbank binary can do for each classified format.
The human table prints `FORMAT`, `CAPABILITY`, `STATE`, and `REASON`, with one
row for each of the seven capability keys. Use `--family` to limit returned
format rows (an unknown family is refused with the valid names), or use
`--format` or `--extension` to attach an exact lookup and return only the
matching classified row. You cannot combine `--format` and
`--extension`. A blank `--family`, `--format`, or `--extension` is refused.

`--json` emits the flat `format-coverage/v1` response with `contract_version`,
`formats`, `pending`, `generated_by`, and an optional `lookup`. Both a
recognized pending extension and an unknown extension succeed, with lookup
matches of `pending` and `unknown_format` respectively. See
[Format coverage](architecture/format-coverage.md) for the capability and
state definitions.

## Node selectors

Commands that inspect or modify an existing node accept either its absolute
virtual path or a stable selector such as `id:42`. Paths are convenient live
coordinates, while `id:42` continues to name the same document after a move or
rename. Human listings print this copyable `id:<positive-decimal>` form, and
machine-readable JSON continues to expose node IDs as numbers.

The destination of `mv` remains an absolute path because it describes where
the node belongs. For compatibility, `restore` also accepts its older bare
numeric form, though new scripts should use the unambiguous `id:42` form.
Commands that require a live tree entry reject trashed selectors. Read-only
`stat`, `cat`, `versions list`, `photos assets inspect`, audit status, and
audit history can still inspect a trashed node by stable ID, and `restore` is
the mutation that returns it to the live tree.

## docbank photos

```text
docbank photos assets create <path-or-id> [--kind photo|video] [--role ROLE]
docbank photos assets inspect <asset-id|path-or-id>
docbank photos assets trash <asset-id> [--revision REV]
docbank photos assets attach <asset-id> <path-or-id> [--revision REV] [--role ROLE] [--sidecar-of-file-id ID]
docbank photos assets detach <asset-id> <file-id> [--revision REV]
docbank photos assets exclude <asset-id> [--revision REV] [--excluded=true]
docbank photos assets promote <path-or-id> [--revision REV] [--kind KIND] [--role ROLE]
docbank photos assets display <asset-id> [file-id] [--revision REV]
docbank photos faces list <content-version-id>
docbank photos faces create <content-version-id> [--box X,Y,WIDTH,HEIGHT] [--person ID] [--face-id UUID]
docbank photos faces name|reject <content-version-id> --face ID --person ID --revision REV
docbank photos faces retract|dismiss <content-version-id> --face ID --revision REV
docbank photos faces key <content-version-id> [--face ID] --person ID --revision REV --person-revision REV
docbank photos faces withdraw-rejection <content-version-id> --face ID --person ID --revision REV
docbank photos faces undo <receipt-id>
docbank photos settings show
docbank photos settings set [raw|image] [--burst-gap-seconds SECONDS] [--revision REV]
docbank photos settings set <key> <value> [--revision REV]
docbank photos settings reset [key] [--revision REV]
docbank photos hidden setup|change|disable|lock|state|reset
docbank photos assets hide <asset-id> [--revision REV]
docbank photos assets unhide <asset-id|node-selector> [--revision REV]
docbank photos import <source-root> [destination] [--json]
docbank photos timeline [--query QUERY_JSON] [--coverage configured|unconfigured] [--profile-fingerprint FP]
docbank photos checkout estimate [--asset ID] [--album ID] [--years YYYY:YYYY] [--all]
docbank photos checkout create <destination> [--asset ID] [--album ID] [--years YYYY:YYYY] [--all] [--byte-limit N]
docbank photos checkout list
docbank photos checkout status <checkout-id> [--after <file-id>] [--limit 100]
docbank photos checkout scan <checkout-id>
docbank photos checkout commit <checkout-id>
docbank photos checkout rebind <checkout-id> <destination>
docbank photos checkout retire <checkout-id>
```

Photo commands emit JSON through the daemon. Docbank enrolls image and concrete
video files when they are created, while generic RAW files require explicit
promotion. When you modify an existing asset or setting, the CLI reads the
current revision and retries once if another write changes it first. To fail
with exit code 4 instead of retrying, pass `--revision`. `inspect` also accepts
an `id:N` or path selector for a member file, and `id:N` also finds a trashed
member. Sidecars must point at a same-asset RAW or image member and never
become the display member. `timeline` counts the photos a QueryV1 scope selects
by recorded capture day; see
[Count photos by capture day](usage/photos.md#count-photos-by-capture-day).

To change how long future Hidden unlocks last, run
`photos settings set hidden_unlock_lifetime <duration>` using Go duration
syntax such as `15m`. To restore five minutes, run
`photos settings reset hidden_unlock_lifetime`. Backup schedule overrides use
[`backup schedule`](#docbank-backup). Browser sessions cannot write either
setting.

JSONL backup and restore include photo assets, albums, memberships, settings,
receipts, and checkout definitions. Sidecars require a selected eligible
original, and name errors skip the whole affected photo. The estimate and the
checkout in create, status, and list JSON report up to 20 `skipped_photos`
details and the total `skipped_photo_count`, and status and list also print a
short skip summary to stderr. A selection with no remaining files fails. Failed
and cancelled checkouts release unpublished source holds and destination
reservations, while published or uncertain copies keep their bases until
`photos checkout retire <checkout-id>` releases all holds. Retirement preserves
copies and history. Queued or running work keeps retirement pending until it
finishes or is cancelled; if the lane is paused, resume or cancel the job
through Jobs first.

Restored checkouts stay unbound until `rebind` verifies their daemon-host
folder. `rebind` hashes and classifies present tracked paths, records absent
paths as missing, and requires at least one tracked regular file. It marks
present files published and re-holds their surviving bases, preserves held
bases whose working files are missing, and leaves pruned bases unheld. Commit
holds each advanced base, and edits based on pruned unpublished references
report conflicts. Creation and commit share the `photo_checkout` pause lane.
Watches and storage bindings require released folders, including retired ones,
to be empty or missing.

`scan` previews working-file states and untracked paths, while `commit` saves
stable edits as new versions and leaves conflicting or changing files in the
folder. Both report state counts and bounded path details. `status` pages
entries by file ID, returning 100 entries by default with `--limit` from 1
through 250; pass `next_after` as `--after` to continue. See
[Create writable copies](usage/photos.md#create-writable-copies) for selection,
destination, capacity, settlement, and retention rules.

### Photo albums

```text
docbank photos albums create <name>
docbank photos albums list
docbank photos albums show <album-id>
docbank photos albums add <album-id> [asset-id ...] [--query QUERY_JSON]
docbank photos albums remove <album-id> [asset-id ...] [--query QUERY_JSON]
docbank photos albums members <album-id> [--sort added_time|import_time|capture_time] [--direction asc|desc] [--page-size N] [--cursor CURSOR]
docbank photos albums rename <album-id> <name>
docbank photos albums star <album-id> [--starred=false]
docbank photos albums cover <album-id> [asset-id]
docbank photos albums duplicate <album-id> <name>
docbank photos albums delete <album-id>
```

For `add` and `remove`, supply either up to 1,000 asset IDs or `--query` with
strict QueryV1 JSON. A query selects its complete current photo result in one
atomic write, and coverage-dependent queries also accept `--coverage` and
`--profile-fingerprint`. Existing-album writes accept `--revision` with the
same automatic read and retry behavior as asset writes.

`members` defaults to `added_time` descending and 50 photos per page, with page
sizes from 1 to 250. To clear the chosen cover, omit the asset ID from `cover`.
Removing a photo from an album or deleting the album keeps every file. See
[Albums](usage/photos.md#albums) for visibility, cover selection, and `set:`
filters.

### Hidden photos

Hidden passcodes use protected terminal input or one line from stdin. Terminal
setup and change ask for the new passcode twice, and change reads the current
and new passcode on separate lines. Commands that read or edit a hidden asset
prompt for the passcode and unlock only for that invocation. Disabling returns
all hidden photos to Library, while resetting preserves hidden flags while
removing credentials. Passcode and hidden-flag changes require a writable
vault. For hidden photo details, use passcode-authorized CLI inspection; MCP photo
tools stay locked. Documents and MCP document tools still expose their ordinary
file nodes.

### Photo imports

`photos import` queues a background import of a folder on the daemon host and
prints the operation ID. It creates one photo per same-folder, same-name group
discovered in the scan, or one per date when the group's Google Takeout dates
differ. Run `docbank jobs show <operation-id> --json` to read
its progress and receipt, including every group the run left unpaired and the
number of unsupported files it skipped, or run
`docbank jobs cancel <operation-id>` to stop it. Current duplicate owners
preserve existing pairings. Burst grouping and stack decisions are available in
the web app, and the CLI sets the gap with
`photos settings set --burst-gap-seconds N`. See
[Photos](usage/photos.md#import-a-camera-folder).

## docbank people

```text
docbank people list [query] [--limit N] [--cursor C]
docbank people show <person-id> [--assertion-cursor UUID] [--assertion-limit N]
docbank people create <display-name>
docbank people rename <person-id> <display-name> --revision REV
docbank people retire <person-id> --revision REV
docbank people merge <survivor-id> <absorbed-id> --revision REV --absorbed-revision REV [--operation-id UUID]
docbank people split <person-id> --revision REV --display-name NAME [--identity ID] [--assertion ID] [--assignment ID] [--external JSON] [--operation-id UUID]
```

Person commands use the daemon API and emit the same JSON records as the HTTP
client. `list` matches the start of any word in the folded display name, and
`show` includes identity, external UID, assertion selectors, key face, and
revision data. Package custodian assignment IDs come from package reads: get
them from `GET /api/v1/packages/by-id/{package_id}/custodians` or MCP
`list_package_custodians`. See [People](usage/people.md#create-and-inspect) for
the full split rules. Mutations use the revision you supply. The merge and
split operation IDs make retries replayable; if you omit one, the CLI generates
it and prints it to stderr before sending the request. A split needs at least
one identity, assertion, assignment, or external UID.

## docbank document dates and people

```sh
docbank document dates <path-or-id> [--json] [--full]
docbank document people <path-or-id> [--json] [--full]
```

Read current date claims or people; dates also show diagnostics.
Use `--full` to include sensitive claims and `--json` for structured output.
A locked Hidden photo returns HTTP 404; these commands do not unlock Hidden.

## docbank cards check

```text
docbank cards check [--root /answer-cards] [--deep] [--run] [--json]
```

Check answer cards in the selected folder and its descendants. Docbank reports
files with other media types or without the card marker as `not_a_card`, and
malformed cards as `invalid`. An approved card whose content has changed is
reported as `draft`, and a card whose source is no longer current is reported
as `stale`.

Pass `--deep` to also resolve each quotation and report citation issues
separately from the card state, including for drafts and latched stale cards.
Discovery is limited to 2,000 files and 32 MiB of downloaded card candidates,
and oversized text candidates are reported as `invalid` without reading their
marker. Read or transport failures stop the report.

Only `--run` writes to cards. With `--run`, Docbank records newly observed
stale states in the card, guarded by the revision read. Already stale cards are
not rewritten. When a card can't be rewritten, Docbank skips it, leaves it
unchanged, and reports why:

- `stale_revision`: the card was edited concurrently.
- `rewrite_unsupported`: the card uses YAML aliases or merges and cannot be
  rewritten safely.
- `rewrite_too_large`: recording staleness would push the card past 64 KiB.

A card is a UTF-8 Markdown or plain-text file of at most 64 KiB, with YAML
frontmatter and an answer body. Set `docbank_answer_card: 1`, `question`, an
optional `alternates` list, and a `citations` list. Each citation contains all
fields of a [saved text citation](usage/mcp.md#saved-text-citations), plus
`quote` containing the exact resolved text. Questions and alternates are 1–300
characters and must contain at least one searchable, non-stopword word; a card
can have up to 20 alternates, 1–16 citations, and an answer of 1–4,000
characters. Citations must belong to the current vault. The state may be
`draft`, `approved`, or `stale`; omitted state means draft. Stale reasons are
limited to 300 characters; an overlong reason makes the card invalid.

For an approved card, `state` is `approved` and `approved_hash` is the lowercase
hex SHA-256 of the UTF-8 RFC 8785 canonical JSON encoding of an object with
`question`, `alternates`, `answer`, and `citations`. Use the parsed question and
citations unchanged and preserve citation order. Omitted alternates become `[]`;
otherwise remove duplicates using NFKC normalization, Unicode case folding,
replacing non-letters and non-digits with spaces, and collapsing whitespace,
keeping the first original spelling and excluding matches to the question.
The answer uses LF in place of CRLF and has trailing Unicode whitespace removed.
All citation fields, including `quote`, are included. Lifecycle fields such as
`state`, `approved_hash`, `approved_at`, and `stale` are excluded.
[Approving a card](#docbank-cards-approve) writes these fields.

For example, this synthetic card has the digest shown in `approved_hash`:

```yaml
---
docbank_answer_card: 1
question: When is renewal?
citations:
  - version: 1
    vault_uid: 00000000-0000-4000-8000-000000000001
    node_id: 42
    content_version_id: 00000000-0000-4000-8000-000000000002
    content_sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    rendition_attachment_id: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    build_id: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    rendition_sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
    start: 0
    end: 4
    quote: test
state: approved
approved_hash: dcf778b275b6d0c709404658c5df8b39be5acee2c4254c5f3706cd48d3aa368c
---
Test answer.
```

The exact bytes hashed for this example are the following JSON, with no trailing
newline:

```json
{"alternates":[],"answer":"Test answer.","citations":[{"build_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","content_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","content_version_id":"00000000-0000-4000-8000-000000000002","end":4,"node_id":42,"quote":"test","rendition_attachment_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","rendition_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","start":0,"vault_uid":"00000000-0000-4000-8000-000000000001","version":1}],"question":"When is renewal?"}
```

Approval fields are a writer-trust convention, meaning anyone who can edit a
card can forge them. A check report reads source state as it runs rather than
taking an atomic snapshot, and a source can change after the final read.
Docbank indexes card text like ordinary documents, and a card is not
independent evidence for its own answer.

## docbank cards approve

```text
docbank cards approve <path-or-id> [--root /answer-cards] [--rebind] [--yes]
```

Checks that each source is current and each quotation matches, then shows the
question, answer, alternate phrasings, quotations, and source paths for approval.
An empty `quote` is filled from the retained source text and shown before
confirmation. The filled quote is saved with the approval; a nonempty quote
that differs from the source is refused. Use `--yes` for scripted approval.
The command checks the sources again after confirmation and writes the approval
only if the card revision still matches.
Source checks are not an atomic snapshot. A stale card stays stale until it is
approved again after its citations are updated.

Use `--rebind` after a source update or revert to find each saved `quote` in
the source's active renditions. The command tries them in ascending order by
profile fingerprint, attachment ID, and build ID. It tries the next rendition
only if the quote is missing from the current one. It scans the
complete rendition in windows of up to 16,000 Unicode code points and requires
exactly one occurrence, including overlapping occurrences and window boundaries.
Each rendition scan is limited to 1,048,576 code points and 4 MiB of UTF-8 text.
The rendition identity and full checksum must remain consistent throughout the
scan. An empty or ambiguous quote, a quote missing from all renditions, an unavailable rendition, or a scan
over the limit requires manual citation editing. Rebound citations and quotations
are shown for approval and saved together only after the ordinary source and
card revision checks pass. A refusal leaves the card unchanged.

## docbank cards match

```text
docbank cards match <question...> [--root /answer-cards] [--limit 3] [--json]
```

Find approved answer cards whose question or alternate phrasing matches your
query. You can return between 1 and 10 matches with `--limit`.

Docbank scores each phrasing separately using Unicode-normalized token overlap,
a fixed stopword list, and a minimum Dice score of 0.75. Empty searchable token
sets never match. A query and a phrasing also don't match in these cases:

- Numeric expressions disagree, including decimal and date order.
- Only one side has a negation, such as "not" or "can't". Negations are
  recognized in English only.
- A name in one side is missing from the other. A name is any capitalized word
  after the first, except that common small words such as "Is", "Your", or
  "The" don't count as names unless they are written in all capitals, such as
  "US" or "IT".

A card takes the highest score among its phrasings. Ties break first by the
number of phrasings above the 0.75 threshold, then by card path.

Before returning a match, Docbank checks each candidate's current sources,
resolves its exact quotations, and rechecks the card's current version and
location. Changed, trashed, moved, or edited cards cannot supply an answer.
Reads happen sequentially, and a change after the final read remains possible.
Matching never writes lifecycle fields.

Discovery scans at most 2,000 files and 32 MiB of text candidates. Exceeding
either limit fails with `card_limit` and returns no partial answers. Operational
errors also fail the command.

With `--json`, the output includes `status` (`matched` or `no_match`),
`matches`, `excluded` counts for stale, draft, invalid, and non-card files, and
up to ten matching `stale_cards` with reasons. Each entry in `matches` includes
its card identity, question, matched phrasing, score, answer, and citations with
quotes; matching candidates that disappear, move, become trashed, or change
version during the final card check are omitted.

## docbank document stat

```
docbank document stat <path-or-id> [--json]
```

Not in the latest release yet

```
docbank document stat <path-or-id> --provider <name> [--vault <name-or-id>] [--json]
```

Inspect one document or directory. Human output shows its stable `id:N`
selector, live or trashed state, quoted live path and name, kind, revision, and
timestamps. For files, it also shows the current immutable version ID, SHA-256
content identity, raw size, and recorded MIME type.

A path resolves only a live node, while a stable ID can inspect the same node
after it is moved, renamed, or trashed. Trashed output has no `path` because
the node has no live coordinate. `--json` returns the complete node object used
by the HTTP API.

## Process exit codes

CLI process codes are stable so shell scripts can branch without parsing
stderr, while human error text stays explanatory and may change. Both
invocation and request-validation errors exit `2`, and operational or internal
failures exit `1`. Missing backup repository configuration also exits `2` and
explains `--repo` and `backup init`, while repository I/O failures still exit
`1`.

Human errors print `error: MESSAGE` followed by `hint: NEXT STEP`. Search with
`--agent` uses `Hint:` for its recovery line and keeps its existing format for
successful hit rows. Other commands support `--json` only where their help
lists it. If a command has already parsed `--json` as true, its final error
record on stderr is compact JSON with a trailing newline:

```json
{"error":{"message":"...","code":"not_found","exit":3,"hint":"list paths with \"docbank document tree\" or find by name with \"docbank search <name>\""}}
```

The CLI `error.code` values are `error`, `usage`, `not_found`, `stale`, `busy`,
`integrity`, and `claim_required`, corresponding to exits `1` through `7`.
When a command suggestion already provides recovery, `error.hint` is omitted.
These are process categories; HTTP problem codes keep their richer meanings.

Previews and progress can appear on stderr before this final record. For
example, `backup claim --json` prints its repository preview before asking for
confirmation. Parse the final record separately from those diagnostics.
`--json=false` keeps human errors, and flag-parsing failures that happen before
`--json` is read also stay human. A malformed repeated output flag keeps the
last successfully parsed value. When search parses both `--agent` and `--json`
as true, their mutual-exclusion error uses JSON.

Success output stays on stdout. Commands may write a report or partial bytes
before failing; always check the exit code. Recovery hints recommend
inspecting state before retrying a write whose outcome is uncertain.

| Code | Meaning | Typical action |
|------|---------|----------------|
| `0` | Success, including an empty result or a dry run that found nothing | Continue |
| `1` | General operational failure, such as local I/O, transport, daemon, or an otherwise unclassified conflict | Report or inspect stderr |
| `2` | Invalid command usage, arguments, flag combinations, values, request validation, or a backup repository that belongs to another vault | Correct the invocation or select this vault's repository |
| `3` | The daemon returned `not_found` for the requested vault object | Refresh names or identities |
| `4` | Stale optimistic state: a revision, audit enrollment preview, or backup claim preview no longer matches | Re-read, reconsider, and retry deliberately |
| `5` | Vault maintenance is active, or a vault, backup repository, or physical pack resource is busy or locked | Wait and retry, or release the known owner; do not blindly force-unlock |
| `6` | A completed verification reported integrity findings, or a content stream failed terminal size/hash/digest proof | Do not trust or publish the affected bytes |
| `7` | The backup repository has history this vault installation has not claimed, as after upgrading or restoring | Review it with `docbank backup claim`, then confirm |

Integrity commands may write their complete human or JSON report before
exiting `6`. Treat that report as evidence, not as a success indicator.
Failures that prevent verification from completing, such as an unreachable
daemon, exit `1`. HTTP clients should continue to branch on the API's problem
`code` rather than translating process exits back into HTTP status.

## docbank document add

```
docbank document add <path>... [--dest <virtual-dir>] [--include <pattern>]... [--exclude <pattern>]... [--replace] [--progress auto|bar|plain] [--json]
docbank document add <path>... --preflight [--include <pattern>]... [--exclude <pattern>]... [--json]
docbank document add <https-url> [--dest <virtual-dir>] [--allow-http] [--max-bytes <bytes>] [--progress auto|bar|plain] [--json]
```

Import files or directory trees into the vault. Docbank copies sources and
never modifies or deletes them.

Commands that need the local vault, including `docbank web`, `docbank document list`, `docbank document add`, and `docbank search`, wait for an upgrade to finish. Run `docbank jobs` to check progress.

| Flag | Default | Meaning |
|------|---------|---------|
| `--dest` | `/inbox` | Virtual destination directory; created (with parents) if missing |
| `--include` | none | Select files matching a basename or source-relative `path.Match` pattern; repeatable |
| `--exclude` | none | Exclude files or prune directories matching a basename or source-relative `path.Match` pattern; repeatable |
| `--replace` | false | Replace the live file at each destination path, or skip it when its bytes are unchanged |
| `--preflight` | false | Inventory source metadata without opening file content or changing the vault |
| `--json` | false | Emit only the terminal preflight or ingest report as JSON; suppress progress |
| `--progress` | `auto` | Human ingest progress: `auto`, `bar`, or durable `plain` lines |
| `--allow-http` | false | Permit HTTP for a URL download and its redirects |
| `--max-bytes` | `100000000` | Byte cap for both the URL download, as sent, and the saved file; positive and at most the ingest limit |

URL imports accept one HTTP(S) URL and require HTTPS unless you pass
`--allow-http`. The same rule applies to every redirect, up to a ten-redirect
ceiling. Downloads have no total timeout and honor cancellation, and responses
must return HTTP 200 and fit within the cap before import. Docbank decompresses
gzip responses, but saves files named `.gz`, `.gzip`, `.tgz`, `.taz`, `.svgz`,
`.emz`, `.wmz`, or `.vgz` as sent. It accepts a `Content-Encoding` of `br` only
for `.br` files and `zstd` only for `.zst` files, also saved as sent, and
rejects any other encoding. Filters, `--preflight`, and `--replace` apply only
to local imports. See
[URL imports](usage/importing.md#import-from-a-url) for compressed responses,
naming, skips, and fetch provenance.

- A directory argument imports recursively: its basename becomes a directory
  under `--dest` and its relative structure is preserved.
- An explicitly named directory symlink is followed as the import root, and
  Docbank keeps the supplied basename and source-path spelling.
- Selected symlinks within the tree, file symlinks, and other non-regular files
  are skipped and reported as failures without aborting the run.
- Entries removed by include filters are excluded without failure.
- Include and exclude patterns use `/` separators on every platform, and a
  backslash in a pattern is rejected.
- Name collisions with different content add an automatic suffix:
  `report.pdf` becomes `report (2).pdf`.
- `--replace` records the destination node revision before reading the source,
  then replaces that exact live file when the bytes differ.
- `--replace` skips unchanged bytes without changing the stored MIME type or
  creating a content version.
- With `--replace`, a live directory fails the file, and a destination created
  after the initial read fails with an exact-name conflict instead of adding a
  suffix. Without `--replace`, ordinary suffixing still applies.
- Without `--replace`, a rerun skips content that already exists under a
  candidate name in the destination. You can rerun an interrupted bulk import.
  See [Importing documents](usage/importing.md).

### Preview an import

Run `--preflight` before a large import; you cannot combine it with `--replace`. The report counts files, directories, and logical bytes, and
separates pack-eligible files, larger loose-only files, files above the ingest
limit, exclusions, non-regular entries, and filesystem errors. It also
summarizes the largest extension groups.

On macOS, preflight counts cloud placeholders whose bytes are not local;
importing those files downloads them through the provider. Preflight itself
reads only filesystem metadata and does not open placeholders, create the
destination, record an ingest, or write blobs. With `--json`, it includes a
bounded set of detailed findings and file-type groups.

### Select files with patterns

Preflight and import share these selection rules:

- A pattern without `/`, such as `*.pdf`, matches a basename at any depth.
- A pattern with `/`, such as `project/*.pdf`, matches a source-relative path.
- `*` and `?` do not cross `/`, and `**` is not a recursive globstar.
- Include rules filter regular files without pruning directories.
- Exclusions win, and excluding a directory prunes its subtree.
- Absolute patterns and `..` escapes are rejected.
- Commas are ordinary characters; repeat the flag for multiple patterns.
- Patterns are case-sensitive on every platform, including Windows.

Watch configuration uses these glob rules in `exclude_patterns`, while
`exclude` keeps literal name-or-relative-path matching.

### Read progress and failures

An ordinary import first scans source metadata for file and byte totals, then
shows ingest progress on stderr. `auto` uses a redrawable bar on a terminal and
durable periodic lines when redirected, while `--progress plain` forces durable
lines. The scan is advisory because sources may change before they are opened.
The command ends with a one-line stdout summary plus one stderr line per failed
file:

```
added: 12  skipped: 3  excluded: 2  failed: 1
failed: /src/broken.pdf: opening /src/broken.pdf: permission denied
```

The exit code is nonzero if any file failed. A missing or unreadable top-level
source is reported as a failure while the command continues with remaining
source arguments, as it does for failures inside a directory tree. `--json`
suppresses progress and returns the same terminal report shape as the HTTP JSON
endpoint, keeping stdout safe for automation.

## docbank push

```text
docbank push <local-dir> --to <daemon-url> --name <push-name> --dest <virtual-dir> [--api-key-file FILE] [--watch] [--exclude VALUE]... [--settle-time 30s] [--minimum-age 0s] [--scan-interval 5s]
```

Archive a local folder through the selected daemon. `push` reads the API key
from `DOCBANK_API_KEY`, or from `--api-key-file` when supplied, and prints
acknowledged outcomes, each file the daemon rejected, and a final count.
Rejected files do not stop the run, though they make the exit code nonzero.
Pressing Ctrl-C stops the run and still prints the count; stopping `--watch`
this way is not an error. Repeat the command to resume from the daemon's
accepted hashes.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--to` | required | HTTP or HTTPS daemon origin; redirects are refused |
| `--name` | required | Stable source name: 1–64 lowercase letters, digits, `-`, `_`, or `.` |
| `--dest` | required | Absolute virtual directory for new source identities |
| `--api-key-file` | none | Read the key from this [secret file](configuration.md#secret-files) instead of the environment |
| `--watch` | false | Keep scanning until interrupted |
| `--exclude` | none | Literal basename or source-relative path; repeatable |
| `--settle-time` | `30s` | Unchanged window before uploading in watch mode |
| `--minimum-age` | `0s` | Minimum time since the file's modification |
| `--scan-interval` | `5s` | Watch polling interval |

See [Push a folder to another daemon](usage/pushing.md) for connection setup,
source identity, version retention, import collections, traversal limits, and
switching from a daemon-owned watch without re-uploading unchanged files.

## docbank document validity

```text
docbank document supersede <path-or-id> --replaces <path-or-id> [--note <text>] [--remove]
docbank document effective <path-or-id> [--from YYYY-MM-DD] [--to YYYY-MM-DD] [--clear]
docbank document validity <path-or-id> [--as-of YYYY-MM-DD] [--json]
```

Declare or remove a document replacement, set or clear an inclusive effective
window, and inspect a document's standing on a given date. Select nodes by
absolute virtual path or `id:<positive-decimal>`. The CLI resolves paths to
stable node IDs before sending an edit; to remove a link or clear a window on a
trashed file, use its node ID.

`supersede` requires both files to be live when you declare a link. It checks
the predecessor's revision and names the predecessor in its receipt. To keep an
existing note, omit `--note`; to clear it, pass `--note ""`. You cannot combine
`--remove` with `--note`.

`effective` requires at least one date flag (`--from`, `--to`, or both) or
`--clear`. You cannot combine `--clear` with either date flag. When you set a
window, the CLI keeps the current value of any omitted end. To reopen one end,
clear the window with `--clear` and then set the date for the other end.

`validity` defaults to today when you omit `--as-of`, and refuses a blank
`--as-of`. Plain output prints each link's nonempty note after its node ID,
while `--json` prints the full validity response. See
[Document validity](usage/organizing.md#document-validity).

## docbank document provenance

```
docbank document provenance <path-or-id> [--limit <n>] [--offset <n>] [--json]
```

Show the immutable origin facts retained for one file, newest ingest first.
Each result includes its SHA-256 identity, whether it is the active fact, the
ingest UUID and time, source kind and description, original source path and
modification time, and the identity it supersedes when applicable. A page
holds 1 to 1,000 facts, and human output prints a continuation hint when more
remain.

Paths resolve live files, while a stable `id:<node-id>` can also inspect a
trashed file. For a trashed file, the response has no live virtual path and
human output labels it as trashed. `--json` returns the complete node, path,
page authority, and fact objects. The command is read-only and never accesses
or alters the original source.

## docbank document mkdir

```
docbank document mkdir <absolute-virtual-path> [--json]
```

Create one directory at the given virtual path and print its stable `id:N`
selector and quoted canonical path. The parent directory must already exist;
`mkdir` does not create missing parents. Existing names, `/`, relative
paths, files used as parents, and `.` or `..` path segments are rejected
without creating anything.

The daemon resolves the parent and creates the directory in one transaction,
so a concurrent ancestor move cannot redirect a path-based request. `--json`
returns the complete directory node.

## docbank document list

```
docbank document list [path-or-id] [--json]
```

Not in the latest release yet

```
docbank document list [path-or-id] --provider <name> [--vault <name-or-id>] [--json]
```

List a virtual directory, defaulting to `/`. Columns are `SELECTOR`, `KIND`
for `dir` or `file`, `SIZE` in bytes with 0 for directories, `MODIFIED` in UTC
RFC 3339 at second precision, and `NAME`. The command fails with
`not a directory` if the path names a file.

`--json` returns the resolved directory under `directory` and its complete,
ordered child list under `items`. Empty directories produce `"items": []`, and
JSON preserves full-precision timestamps.

## docbank document tree

```
docbank document tree [path-or-id] [-L <depth>] [--max-entries <count>] [--all] [--json]
```

Not in the latest release yet

```
docbank document tree [path-or-id] --provider <name> [--vault <name-or-id>] [-L <depth>] [--max-entries <count>] [--all] [--json]
```

Print the subtree rooted at the path or stable node selector, defaulting to `/`,
indented by two spaces with each entry suffixed with its `id:N` selector in
brackets. Output is bounded by default to four levels and 1,000 nodes, so an
exploratory command cannot flood a terminal or an agent's context. Use
`-L`/`--depth` and `--max-entries` to set narrower or wider bounds, or `--all`
for an unlimited traversal; you cannot combine `--all` with either bound. The
command fails without output if `path` names a file.

When a bound hides entries, human output names every truncation boundary and
the number of direct children omitted there. Narrow the root path or raise a
bound before using `--all` on an unfamiliar archive.

`--json` returns the resolved root and a deterministic, pre-order `items`
array. Each item contains the node, its absolute virtual `path`, and its
`depth` beneath the root, where direct children have depth 1. Always inspect
`truncated`. When it is true, `omissions` contains the affected path, the
`depth_limit` or `entry_limit` reason, and the number of direct children not
returned at that boundary.

## docbank document cat

```
docbank document cat <path-or-id>
```

Not in the latest release yet

```
docbank document cat <path-or-id> --provider <name> [--vault <name-or-id>]
```

Stream the file's stored bytes to stdout. If the target is a directory, the
command fails with `not a file`.

## docbank document get

```text
docbank document get <path-or-id> <local-file> [--overwrite] [--progress auto|bar|plain] [--json]
```

Not in the latest release yet

```
docbank document get <path-or-id> <local-file> --provider <name> [--vault <name-or-id>] [--overwrite] [--progress auto|bar|plain] [--json]
```

Download one current document version to a local file. Docbank writes into an
owner-private staging directory beside the destination, verifies the complete
size, SHA-256 identity, and terminal HTTP digest, syncs and closes the file,
then publishes it atomically. An interrupted or corrupt transfer never leaves a
partial file at the destination.

Existing files stay untouched unless you pass `--overwrite`. Even with
`--overwrite`, Docbank verifies the replacement before atomically swapping it
into place, replaces an existing symlink rather than following it, and rejects
destinations ending in a path separator, `.`, or `..` (pass a filename instead).
`--json` suppresses progress and returns the node ID, immutable version ID,
hash, size, and absolute local output path. You can still retrieve a trashed
file by its stable `id:N` selector while its content version is retained.

## docbank document put

```text
docbank document put <local-file> <path-or-id> [--mime-type <type>] [--progress auto|bar|plain] [--json]
```

Replace one existing file's current content while keeping every prior immutable
version. The source must be a regular file; Docbank opens it without following
a final symlink and never modifies it.

`put` reads the source twice: first to compute the SHA-256 and exact size for
the daemon to verify independently, then to upload the bytes. Human mode shows
separate `hash` and `upload` progress, where `auto` uses a terminal bar or
durable redirected lines and `plain` always emits durable lines. `--json`
suppresses progress and returns the new node, immutable version, and
server-computed hash and size. Pass `--mime-type` to override extension and
content detection.

The command hashes locally before starting or contacting the daemon, then
resolves the target's node ID and revision immediately before upload. Slow
hashing therefore does not consume the daemon's idle timeout.

The raw `PUT` sends the inspected revision as `If-Match`. If someone moves,
trashes, or replaces the node before the write, Docbank returns
`stale_revision`.

On success, Docbank advances the node revision and creates a `content_replace`
version, while older bytes stay available through
`docbank document versions cat <id>`. Even identical replacement bytes record a
versioned operation while sharing the existing blob.

## docbank document edit

```text
docbank document edit <path-or-id> [--editor <command>] [--mime-type <type>] [--progress auto|bar|plain] [--recover-to <local-file>]
```

Download the current immutable version into a private temporary directory,
verify its version ID, size, SHA-256, and terminal digest, and open the staged
file in a blocking editor. `--editor` takes precedence over `VISUAL`, then
`EDITOR`, with a fallback to `vi` on Unix or Notepad on Windows. Editor
commands use shell-style quoting on Unix and native Windows command-line
parsing on Windows, and run directly without a shell. Configure GUI editors to
wait, such as `VISUAL='code --wait'`.

Use `--recover-to <local-file>` to save changed edits privately if a revision
conflict occurs. The destination must not exist, and its parent must be writable.
The command never overwrites the destination and still exits 4. If saving fails,
the error identifies the staged draft; remove it after copying it. Without
`--recover-to`, a revision conflict with changed edits states that local edits
were discarded. Other failures do not recover the draft.

After the editor exits cleanly, Docbank hashes the staged file. If its bytes
and media type did not change, Docbank reports the existing version without
writing. Otherwise it keeps the current media type or applies `--mime-type`,
and uploads a verified `content_replace` using the revision inspected before
the editor opened. A concurrent change fails with `stale_revision` instead of
silently reopening or overwriting the newer state. Because editing can exceed
the idle timeout, Docbank reacquires the daemon after hashing. Human progress
covers `download`, `hash`, and `upload`. This interactive command has no JSON
mode.

Docbank removes the private staging directory except when recovery fails. If
cleanup fails after an update has already committed, the command still
succeeds, prints the new version, and emits a warning rather than encouraging a
duplicate retry.

## docbank document versions

```text
docbank document versions <command>
```

Group the `list`, `show`, `cat`, and `prune` operations for immutable document
content versions.

### docbank document versions list

```text
docbank document versions list <path-or-id> [--limit <n>] [--offset <n>] [--json]
```

List the file's immutable content versions newest first. The default limit is
100; `--limit` accepts 1 to 1000 and `--offset` continues through older
records. Human output marks the node's current version, and `--json` emits
`{"items": [...], "total", "limit", "offset"}` so callers can tell a complete
page from a prefix.

Every newly imported file starts with one revision-one `content_create`
version. Each successful `put` adds a `content_replace` row, and each `revert`
adds a `content_revert` row naming its immutable source.

### docbank document versions show

```text
docbank document versions show <version-uuid> [--json]
```

Inspect one immutable version by stable UUID, independent of the file's current
path. Human output prints the node and node-revision identity, recording time,
transition kind, blob hash, size, media type, and any reversion source, while
`--json` emits the typed record.

### docbank document versions cat

```text
docbank document versions cat <version-uuid>
```

Write a version's bytes to stdout. The command exits successfully only after
the response version ID, byte count, SHA-256 identity, and terminal
`Content-Digest` all agree. Because bytes may already have reached stdout when
verification fails, scripts publishing a file should write privately and rename
the file only after a successful exit.

### docbank document versions prune

```text
docbank document versions prune <path-or-id> --version <version-uuid> [--version <version-uuid>...] [--run] [--json]
docbank document versions prune <path-or-id> --keep-newest <n> [--run] [--json]
docbank document versions prune <path-or-id> --older-than <age> [--run] [--json]
docbank document versions prune <path-or-id> --all-prior [--run] [--json]
```

Select prior versions to remove from one file. The command previews by default;
pass `--run` to apply removal. Choose exactly one selector:

| Selector | Selection |
|----------|-----------|
| `--version` | Exact version ID; repeat for multiple IDs |
| `--keep-newest` | Keep at least this many newest versions, including the current one |
| `--older-than` | Versions older than a Go duration or whole-day age such as `90d` |
| `--all-prior` | All prior version history |

Docbank always keeps the current content, and ordinary selectors cannot select
the current row. If a selection includes a source still required by a retained
reversion, the report identifies and keeps that source. With `--all-prior`,
Docbank can replace a current reversion with a same-byte source-free checkpoint
so the complete previous graph, including that superseded revert row, can be
released safely. Execution uses the node ID and revision inspected immediately
beforehand, and a concurrent change fails with `stale_revision`.

Age previews report their evaluated cutoff. Because wall-clock aging does not
advance a node revision, a later `--older-than ... --run` can also select
versions that crossed the same age boundary after the preview. To execute the
exact previewed set, pass its candidate IDs back through repeated `--version`
flags. The text preview lists the first 100 candidate IDs; `--json` lists all of
them. Explicit-ID requests accept at most 1,000 IDs; when applying a larger
exact set, re-read the node revision between batches.

Pruning removes version records without reclaiming disk space. Human and JSON
reports distinguish these storage effects:

- Shared blobs remain reachable through other retained references.
- Unreferenced loose blobs wait for `docbank vault gc --run`.
- Dead packed content waits for GC, then `docbank storage repack`.

A blob can have loose and packed locations in different stores. The report
identifies that overlap without counting the blob twice as releasable, and
physical byte totals cover every affected authorized location.

Deleted version IDs stop resolving. Later backups preserve the pruned state,
while earlier snapshots still contain their original history.

## docbank email documents

```text
docbank email documents show <operation-id>
docbank email documents relations --parent-version <version-uuid> [--limit <n>]
docbank email documents relations --child-version <version-uuid> [--limit <n>]
docbank email documents release <operation-id> --request-digest <digest>
```

Inspect or release email attachment receipts through the authenticated daemon.
`show` returns the receipt as JSON, and `relations` returns one JSON page for
exactly one parent or child version. The default limit is 100 and the maximum is 250;
to continue, pass
`--after-operation <next_operation_id> --after-order <next_order>` from the
previous page.

`release` requires the `request_digest` from the inspected receipt. It removes
the receipt and its relationships, keeps child documents, and gives up the
original operation's retry guarantee. See
[release email attachment references](usage/trash-and-gc.md#release-email-attachment-references)
when a receipt blocks trash empty or version pruning.

## docbank document refs

```text
docbank document refs <sha256> [--limit <n>] [--offset <n>] [--json]
```

Find every immutable content version that retains the canonical lowercase
SHA-256 identity. Live current references sort first, followed by live prior
versions and trashed references. Each result carries the stable version and
node IDs, node revision, current or history state, size, recording time, and
the node's current path when it is live. Human output renders the node as a
copyable `id:N` selector, while JSON keeps its numeric ID. Trashed nodes have
no resolvable path.

The default limit is 100; `--limit` accepts 1 to 1000 and `--offset` continues
a bounded result. `--json` emits the page envelope with `items`, `total`,
`limit`, and `offset`. A cataloged physical blob with no retained content
version is not a match, and the command reports
`no document versions found for this content hash on this page`.

## docbank document revert

```text
docbank document revert <path-or-id> <version-uuid> [--json]
```

Make a prior version current by creating a new immutable `content_revert`
history row. `revert` never deletes or rewinds the current or intervening
versions, and it does not read or copy the source blob. The selected source
must belong to the target file and must not already be its current version.

The command inspects the target's stable node ID and revision, then sends both
with the source version ID. A concurrent move, trash, replacement, or reversion
fails with `stale_revision`. Human output identifies the source, new version,
resulting revision, size, and hash, while `--json` returns the node, new
version, and complete source-version receipt. Repeating the same historical
choice later is valid and records another operation.

## docbank tag

```text
docbank tag create <name> [--json]
docbank tag list [--limit <n>] [--offset <n>] [--json]
docbank tag show <name-or-id> [--json]
docbank tag rename <name-or-id> <new-name> [--json]
docbank tag delete <name-or-id> [--json]
docbank tag assign <name-or-id> <path-or-id> [--json]
docbank tag unassign <name-or-id> <path-or-id> [--json]
docbank tag nodes <name-or-id> [--limit <n>] [--offset <n>] [--json]
```

Define stable tags and assign them to live nodes independently of virtual
paths. Every subcommand accepts the exact current tag name, and commands that
operate on an existing tag also accept its UUID. Tag names are Unicode
NFC-normalized, case-sensitive, and mutable, and they cannot contain control
characters. New tag names lose surrounding spaces and cannot be blank.
Photo sidecar sync ignores blank keywords and leaves existing blank tags in place.
Renaming a tag never changes its ID. Deleting a tag removes all
assignments without deleting nodes or content, and recreating the same name
allocates a different ID.

A canonical UUID-shaped selector is always treated as a stable ID, even after
that ID is deleted. If a tag's display name itself looks like a UUID, address
that tag through the different UUID returned when you created it. This keeps a
mutable or reused display name from taking over a durable identifier.

`tag list` and `tag show` expose each tag's revision. Rename and delete first
resolve the selector, then condition the change on that inspected revision. A
concurrent rename or assignment change returns `stale_revision` instead of
overwriting or deleting the newer state.

Assignment by path resolves that live coordinate and updates its tag inside
one daemon and store transaction, so moving an ancestor cannot redirect the
operation between separate requests. An `id:N` selector targets the stable node
identity under its inspected revision. Repeated assignment and unassignment are
idempotent and report `changed: false` without bumping a revision, while a real
assignment change advances both the node and tag revisions. `tag nodes`
includes live and trashed nodes, omitting a path for trashed nodes because they
have no resolvable live coordinate. List commands return at most 1000 results
per page, and JSON output includes `total`, `limit`, and `offset`.

## docbank audit

```text
docbank audit enable <path-or-id> [--agent-label <label>] [--json]
docbank audit enable --node-id <id> [--agent-label <label>] [--json]
docbank audit enable --run --token <preview-token> --acknowledge-permanent-retention [--json]
docbank audit status [path-or-id] [--json]
docbank audit status --node-id <id> [--json]
docbank audit history <path-or-id> [--limit <n>] [--cursor <cursor>] [--json]
docbank audit history --node-id <id> [--limit <n>] [--cursor <cursor>] [--json]
docbank audit history --scope <scope-id> [--limit <n>] [--cursor <cursor>] [--json]
docbank audit verify [--expected <prior-json-report>] [--json]
```

`audit enable` permanently protects a directory scope and all retained content
versions beneath it. You cannot disable enrollment.

1. Run the default command to preview the protected set, storage impact,
   baseline digest, and vault-wide permanent metadata, and keep its one-use
   token.
2. Review the retention effect. The first scope preserves enrollment-time
   names, tree structure, tags, assignments, ingests, and provenance across
   the whole vault, including outside the scope, while unrelated content does
   not become a scope member.
3. Run the command with the token and `--acknowledge-permanent-retention`.
   This execution command accepts no target selector.

The token expires after ten minutes, is consumed by one execution attempt, and
does not survive a daemon restart. The daemon recomputes the reviewed authority
inside the mutation boundary; if metadata or allocator state changed, it
returns `audit_preview_stale` without enabling the scope, and you need to run a
new preview.

Without a selector, `audit status` reports vault and scope evidence. With a
path or stable node ID, it also reports whether that node has sticky audit
membership.

`audit history` reads canonical events for one protected node, newest first.
Path events expose old and new coordinates with their live or trash state,
content events expose prior and resulting immutable version IDs, and tag and
provenance events expose their stable identity and typed before and after
state. Photo edits and undo show authored values and confirmed field names
before and after, including confirmation of an empty caption. The default page
size is 50 and the maximum is 500. Use `next_cursor` in JSON, or the `next
cursor` line in human output, to continue through older events without shifting
when a newer operation is appended. A cursor is opaque and bound to its stable
node. For a moved or trashed node, use `--node-id`. A protected
enrollment-baseline member can have no node-specific events until its first
later change. Use `audit status` to check membership.

`audit history --scope <scope-id>` reads the same canonical events across all
members of one permanent scope. Human output names each event's copyable node
selector, and JSON includes the complete scope status alongside the page. Its
cursor is bound to the stable scope rather than one node.

`audit verify` independently replays canonical history against current
metadata, then re-hashes every unique blob retained by protected versions. Its
terminal evidence contains the stable vault and allocation-lineage identities,
allocation count and head, operation high-water mark, and every scope count and
head. Human output reports the same evidence and protected-byte totals, while
JSON is suited for external recording. Missing, corrupt, unreadable, or
inconsistent authority exits nonzero. When your decision requires verifying
every blob in the vault rather than only permanent audit content, use the
top-level `docbank vault verify`.

Save a successful active JSON report outside the vault, then pass it back with
`--expected`. Verification proves that its allocation head and every recorded
scope head remain exact prefixes of current authority. Equal or validly
extended chains pass, while a different vault or lineage, missing scope,
shorter chain, or divergent head reports a stable problem code and exits
nonzero.

The first scope creates the vault-wide genesis. Later `audit enable` commands
can add disjoint directory scopes without duplicating that genesis, and
overlapping or nested scopes are rejected. See
[Permanent audited history](usage/audited-history.md) for enrollment,
supported mutations, and maintenance behavior.

## docbank document move

```
docbank document move <source-path-or-id> <dest-path> [--json]
```

Move or rename a node. This changes metadata only and moves no bytes. The
destination behaves like POSIX `mv`:

- If `dest-path` names an existing directory, the source moves **into** it and
  keeps its name.
- Otherwise `dest-path`'s parent must exist, and its basename becomes the new
  name for a rename or a move-and-rename.
- If `dest-path` names an existing **file**, the move fails with
  `name already exists`. Docbank never overwrites.

Directory moves carry the whole subtree, and any move that would place a
directory under its own descendant fails with `move would create a cycle`. On
success, human output prints `moved [id:<id>] <new-path>`, and `--json` returns
the complete resulting node, including its stable ID, revision, and new path.

### docbank document move batch

```
docbank document move batch <plan.json|-> [--json]
```

Apply up to 1,000 moves as one all-or-nothing metadata transaction. Pass `-` to
read the plan from standard input. Each plan item specifies a `source` as an
absolute virtual path or `id:<number>` and an absolute `destination`:

```json
{"moves":[
  {"source":"/inbox/a.pdf","destination":"/filed/b.pdf"},
  {"source":"id:42","destination":"/inbox/a.pdf"}
]}
```

Sources are resolved against the transaction's initial tree. A batch
destination is always the exact final coordinate, and its parent is resolved
in the planned final tree. Unlike ordinary `mv`, an existing directory does
not mean "move into this directory." To move into a directory, include the
basename in the destination. Docbank validates the complete final tree before
moving anything, which supports file and directory swaps and nested
reorganizations without temporary user-visible names. Any missing source or
parent, stale ID revision, collision, or cycle rejects the entire plan. Human
output reports the stable ID and quoted old and new paths in request order,
and `--json` returns the same bounded receipt set as structured data.

## docbank document remove

```
docbank document remove <path-or-id> [--json]
```

Soft-delete a node by moving it, and for a directory its entire subtree, to
the trash. Nothing is permanently removed, no bytes are reclaimed, and the
freed name is immediately reusable. Human output prints:

```
trashed [id:15] /taxes/2024/return.pdf (restore with: docbank document restore id:15)
```

`--json` returns the trashed node receipt. Its `path` shows the pre-trash path
for recovery context, though it no longer resolves to that node. Keep the
stable `id` and `revision` to identify the node.

There is no hard-delete flag. GC cannot collect a trashed document because the
trash entry remains a restorable reference. Permanent metadata deletion,
unreachable-content collection, and packed-space reclamation are handled by
the separate `trash empty --run`, `gc --run`, and `storage repack` operations.

## docbank document restore

```
docbank document restore <id:N> [--json]
```

Return a trashed node by its `id:N` selector, which you can find with
`docbank trash list`, to its original location. If a live node now occupies
that name, Docbank re-suffixes the restored name, and if the original parent
directory was permanently deleted, Docbank restores the node under `/`. Human
output prints `restored [id:<id>] <path>`, and `--json` returns the complete
restored node with its resulting path and revision.

Selecting a photo member restores its whole group. Companions inside trashed
folders also recover those folders and their other contents, including other
photos, while output reports the selected node's path.

## docbank search

```
docbank search [<query>...] [--tag <name-or-id>] [--mime-type <type/subtype>] [--under <path-or-id>] [--modified-since <timestamp>] [--modified-before <timestamp>] [--source-present] [--pdf-filter <expression>] [--fuzzy] [--limit <n>] [--agent | --json]
```

Not in the latest release yet

```
docbank search [<query>...] --provider <name> [--vault <name-or-id>] [--mime-type <type/subtype>] [--under <path-or-id>] [--modified-since <timestamp>] [--modified-before <timestamp>] [--source-present] [--pdf-filter <expression>] [--fuzzy] [--limit <n>] [--agent | --json]
```

A filter given a blank value, such as `--tag ""`, is refused. This also applies
to `--as-of` and `--version`. Leave the option out to search without it.

Query words are joined into one search. When a processing profile has a query
embedding binding, plain text search tries hybrid retrieval over the current
versions of all live files, then appends folder name matches from ordinary
search within the same `--limit`. Filters, `--fuzzy`, limits above 100,
queries longer than 8,192 Unicode characters, and `--mode lexical` run
ordinary lexical search without trying hybrid. If a hybrid attempt fails, the
CLI writes `degraded: REASON` to stderr and prints ordinary lexical results.
See [Automatic and processing search](usage/search.md).

Ordinary lexical search uses SQLite FTS5, its full-text search engine, over
live node names and verified extracted text. Prepared words match as prefixes,
including regular forms, and quoted phrases match adjacent words. Docbank
escapes FTS operator syntax instead of interpreting it. Name matches use BM25
relevance ranking and appear before separately ranked content-only matches.
The default limit is 50 and `--limit` accepts 1 to 1000; when more matches
exist, the command tells you that the result is truncated. Output columns are
`SELECTOR`, `MATCH`, and `PATH`, and with no matches it prints `no matches`.

`--tag` requires one current tag assignment and accepts a tag's exact name or
stable UUID using the same selector rules as `docbank tag show`. The CLI
resolves names before searching, so the request is bound to stable identity.

`--mime-type` accepts one parameter-free `type/subtype` media type, such as
`application/pdf`, and matches the current version's base type
case-insensitively. Stored parameters do not affect
the match, so `text/plain` includes `text/plain; charset=utf-8`. MIME filtering
excludes directories and retained non-current versions.

`--under` accepts an absolute virtual path or stable `id:N` selector for one
live directory and searches its descendants, excluding the directory itself.
The CLI sends paths as `under_path`, and the daemon resolves the path and pins
its stable directory ID for the request. JSON echoes both the authored path and
`under_node_id`. A file, missing node, or trashed directory is rejected.

`--modified-since` and `--modified-before` accept absolute RFC3339 timestamps
and filter the live node's current modification time. The lower bound is
inclusive and the upper bound is exclusive. You can use either flag alone;
when both are present, the lower bound must be earlier. Inputs are normalized
to canonical UTC before the request.

Use `--pdf-filter` for a Boolean expression over recorded PDF facts, such as
`pdf_embedded_file_count_min:1 OR pdf_has_javascript:true`. See
[PDF evidence filters](usage/searching.md#find-pdfs-by-recorded-evidence) for
fields, permission labels, and unknown observations. MIME filters narrow the
result type; to select only files labeled as PDFs, add
`--mime-type application/pdf`. Background extraction may still be recording
facts after an import or upgrade.

You can omit the query for a bounded filter page when you supply `--tag`,
`--modified-since`, `--modified-before`, or `--pdf-filter`. These results sort
newest first by current modification time and show `filter` in the `MATCH`
column. `--mime-type` and `--under` narrow a query or an anchored filter page,
though neither is an anchor by itself, so a blank search with only one of those
options is rejected. Blank includes whitespace-only queries. Results include
live files and directories, excluding the vault root. The limit bounds response
size rather than database work. Search has no continuation cursor: when
`truncated` is true, narrowing time bounds cannot recover omitted nodes that
share a timestamp with returned nodes, such as a restored subtree.

`--json` emits the existing typed report for the selected path: ordinary
lexical search uses `hits`, while hybrid and explicit processing search use
`results`. A lexical fallback writes its degradation reason to stderr, keeping
stdout JSON unchanged.

For ordinary lexical search, the typed report contains `hits`, the applied
`limit`, and a `truncated` boolean. A filtered report also echoes the stable
`tag_id`, normalized `mime_type`, stable `under_node_id`, authored `under_path`
when selected by path, and canonical `modified_since` and `modified_before`
bounds when supplied. An empty result uses `"hits": []`.

The daemon indexes current `text/*`, JSON, JSONL, Ruby, shell script, and
SubRip subtitle blobs up to 16 MiB in
[UTF-8, marked UTF-16, or Windows-1252](usage/searching.md#text-extraction)
after a complete verified read, and also indexes PDFs and saved web pages locally in the
background. Office extraction and OCR require configured profiles. Ordinary
search uses words in names and indexed text, while explicit processing search
uses the form below. Saved queries and highlight sets use a separate
[HTTP API](usage/searching.md#save-complete-query-intent-over-http) with no CLI
management command. See [Searching](usage/searching.md).

`--fuzzy` appends bounded ASCII filename and path discovery after ordinary
hits. For example, `docbank search invocie --fuzzy --under /cases/acme` can
find `invoice.pdf`. Only one edit is allowed across the whole query, on a word
of at least five characters, with the first character unchanged and no digit
edits. Slash queries match a path suffix, and a leading slash anchors the match
at the root. Supplemental sources are `fuzzy_name` and `fuzzy_path`, including
exact path matches. Unicode typo matching is unsupported. Query text outside
the supplemental syntax still returns ordinary hits and reports `not_run`.

Fuzzy search requires query text and rejects `--mode`, `--profile`,
`--binding`, `--source-version`, `--explain`, `--rerank`, and `--similar-to`.
Only opted-in JSON includes a `fuzzy` receipt with `status` and an always-array
`reasons`. Human output reports incomplete coverage even when there are no
hits. Candidate, name, path, and time bounds can miss matches; narrow the query
or `--under`. See
[fuzzy discovery rules and limits](usage/searching.md#what-if-i-remember-a-misspelled-filename-or-path)
for the full contract and receipt meanings.

### Agent output

`--agent` changes only the output format and is mutually exclusive with
`--json`. The header contains `OK search`, count, query, actual mode,
degradation reason or `false`, and truncation. A hybrid failure without a
daemon problem code also adds `degraded_error`, and fuzzy lexical search adds
`fuzzy` status and `fuzzy_reasons`. Processing headers include coverage and
complete or scoped document counts. With `--explain`, the header adds trace
stage and count pairs; with `--rerank`, it adds outcome, candidate count, and
any failure cause. When similar search lacks a source embedding, the header
adds `next=` with the planning command.

Each hit is one line with selector, match, and path. Processing hits add the
daemon score, a lexical, semantic, or hybrid match kind, and a short excerpt.
Ordinary lexical hits omit score and excerpt because that API exposes neither.
Hybrid output lists folder name matches as `match=name` lines after the
processing hits. Values with spaces, quotes, or backslashes use Go string
quoting, and terminal escapes and controls are removed. Excerpts collapse
whitespace and are bounded to 160 Unicode characters.

```text
OK search count=1 query="renewal terms" mode=lexical degraded=false truncated=false
- selector=id:42 match=name path=/renewal-terms.txt
```

### Processing search

```
docbank search <query> --mode <lexical|semantic|hybrid|auto> --profile <name> --source-version <uuid> [--source-version <uuid>...] [--binding <name>] [--limit <n>] [--rerank] [--as-of YYYY-MM-DD] [--explain] [--agent | --json]
```

`--as-of YYYY-MM-DD` evaluates document validity on that date; omission uses today. Processing search ranks documents in force first before applying the result limit and shows reasons in the PATH column. Only live replacements within the search scope count. Automatic hybrid search accepts the same flag and returns an error if it cannot honor it. See [Search by effective date](usage/search.md#search-by-effective-date) for candidate bounds and ordinary lexical behavior.

Search retained processing results for the source versions you list. That set
is the source fence: results come only from those versions. You must pass
`--mode`, an executable `--profile`, at least one `--source-version`, and
non-blank query text. You can supply up to 4,096 distinct canonical UUIDv4
version IDs, and the CLI adds the selected daemon's vault UUID.

| Flag or mode | Contract |
|--------------|----------|
| `lexical` | Search retained rendition text locally |
| `semantic` | Search the selected embedding binding |
| `hybrid` | Combine lexical and semantic results |
| `auto` | Use lexical retrieval and report the actual mode |
| `--binding` | Select the semantic/hybrid embedding binding; required when the profile has several, inferred when it has one; rejected for lexical/auto |
| `--limit` | 1–100 results; default 50 |
| `--rerank` | Opt into configured provider reranking for the source-fenced results |
| `--explain` | Include bounded retrieval-stage codes and counts |
| `--json` | Emit the processing search report, including modes, coverage, degradation, results, truncation, and trace |

You cannot combine processing search with `--tag`, `--mime-type`, `--under`,
`--modified-since`, or `--modified-before`. Human output reports the mode,
coverage, degradation, and ranked results inside the source fence.

Semantic and hybrid search require active query-text consent, while lexical and
auto do not. `--rerank` requires an active query-and-excerpt consent grant for
all modes; approving the profile's plan grants it together with the other
configured operations. Human output prints the reranking outcome and bounded
candidate count. Follow
[Consent before semantic or hybrid search](usage/search.md#consent-before-semantic-or-hybrid-search)
to grant consent through a reviewed processing build or the HTTP consent API.

### Find similar files

To find files similar to one selected current version, run
`docbank search --similar-to id:42 --profile private_text` with repeated
`--source-version <uuid>` values, including that version in the source fence.
Pass `--version <uuid>` to pin the selection, or omit it to use the node's
current version. The fence accepts 1 to 4,096 versions, and you can also pass
`--binding`, `--limit` from 1 to 100, and `--agent` or `--json`. The default
limit is 20 content groups.

Similarity uses stored embeddings locally. It excludes the source node, groups
identical content, and reports how many other eligible copies each group has.
When the source embedding is missing, human and agent output show a
`docbank processing plan` command, and JSON reports `state: unavailable` along
with the missing coverage. You cannot combine query text, `--mode`,
`--explain`, `--rerank`, or lexical filters with `--similar-to`.

## docbank export

Export original document versions or rendered photos as verified ZIP bundles
through the daemon.

| Command | Purpose |
| --- | --- |
| `preview --request selection.json` | Freeze and review up to 1,000 original document versions or 16 rendered photos. |
| `start <plan-id> --fingerprint <sha256> --operation-id <job-id>` | Admit a job without waiting for completion. |
| `show-plan <plan-id>` | Read the retained header, fingerprint, role policies, and admission deadline. |
| `problems <plan-id> [--after N]` | Read one page of up to 50 frozen unavailable outputs. |
| `list` | List your retained jobs with their state and expiry. API-key clients share one list. |
| `status <job-id>` | Read the current job state once. |
| `cancel <job-id>` | Request cancellation of active work. |
| `download <job-id> <local-file> [--overwrite]` | Verify a completed ZIP before saving it locally; `<local-file>` must include a filename (paths ending in a separator, `.`, or `..` are rejected even with `--overwrite`). |
| `release <job-id>` | Remove a finished job and its retained archive to free a slot. |

Every command accepts `--json`, and downloading a bundle never releases it
automatically. See [Verified export bundles](usage/export-bundles.md) for the
request format, retry rules, publication behavior, and shared capacity limits.

## docbank report

Export dated search counts and retain the evidence needed to check them.

| Command | Purpose and options |
| --- | --- |
| `create --input request.json --output search-export.zip` | Create an export through the daemon. Print the export ID if dates need review. |
| `dates <export-id> [--cursor CURSOR] [--limit 50]` | Read frozen date candidates, up to 100 members per page. |
| `revise <export-id> --choices choices.json --output reviewed.zip` | Apply a JSON array of reviewed date choices to the frozen observation. |
| `verify <report.zip>` | Verify internal packet consistency offline. |
| `csv <report.zip> --output search-export.csv` | Verify the packet and extract its CSV offline. |
| `release <report-id> [--json]` | Free a live report slot and discard its retained evidence. Keep history, saved packets and child reports. |
| `show <report-id> [--json]` | Inspect a live report summary, counts, coverage, and expiry. |
| `history [--offset N] [--limit N] [--json]` | List recorded requests and outcomes; history does not guarantee live availability. |
| `download <report-id> --output report.zip` | Save the existing verified ZIP without creating another report. |

Commands with `--output` also accept `--overwrite`; without it, existing
destinations stay untouched. See [Search exports](usage/search-exports.md) for
the version 1 request format, date choices, counts, and retention limits.

## docbank processing

```
docbank processing vision-fingerprints [--task <descriptor-id>] --model <model> --trust-boundary <boundary> --endpoint <origin> --deployment-fingerprint <sha256>
docbank processing local [--server auto|local] [--dry-run --json]
docbank processing local --embedding-server <url> --embedding-model <model> --embedding-dimensions <width> [--embedding-api-key-file <file>] [--dry-run --json]
docbank processing faces
docbank processing profiles [--json]
docbank processing probe --profile <name> --seeds <dir> [--overwrite]
docbank processing coverage <version-uuid> --profile <name> [--json]
docbank processing plan <path-or-id> --profile <name> [--json]
docbank processing build <path-or-id> --profile <name> --plan-fingerprint <sha256> --consent [--json | --ndjson]
docbank processing consent-watch-embeddings <path-or-id> --profile <name> --plan-fingerprint <watch-sha256> --consent
docbank processing status <job-id> [--json]
```

`vision-fingerprints` prints the descriptor and disclosure fingerprints for a
vision profile. It runs locally without a daemon or provider credential.
`--task` defaults to `compatible-vision.describe-v1`; use
`compatible-vision.pdf-pages-v1` for [scanned PDFs](configuration.md#read-scanned-pdfs-with-glm-ocr),
`compatible-vision.detect-faces-v1` for automatic face detection, or
`compatible-vision.understand-v1` for searchable image interpretations. See
[Photo descriptions](configuration.md#photo-descriptions) and
[Automatic face detection](configuration.md#automatic-face-detection).

`probe` runs Mistral capability checks locally with the processing profile's
policy, credential, and egress settings, and writes the manifest to the
rendition runtime's configured `capability_manifest` path. Supply five
synthetic native seeds, and pass `--overwrite` to replace an existing manifest.
After saving, `probe` prints the profile's `descriptor_fingerprint` and
`disclosure_fingerprint`. See
[Mistral OCR configuration](configuration.md#document-ocr-with-mistral).

`local` previews text indexing for this vault and future imports, including
provider disclosures, then enables it without a prompt and downloads any
missing server and model files. An indexed compatible Nomic profile keeps its
extractor, chunks, and vectors when it moves to the shared server, while setup
previews a rebuild with Granite 30M when a new built-in index is needed. Names
and text remain searchable while that index builds. It saves
the selected profile and server outside `config.toml`, then restarts and
reconnects the daemon. Both `auto` and `local` select Kit's shared per-user
server. See [Local text search](usage/document-processing.md#set-up-local-text-search).

To preview setup without running it, pass `--dry-run --json` together. The
report leaves your saved processing choice unchanged and never starts a daemon.

The output is `{"available":true,"lanes":[...]}`, with one entry per current or
newly selected lane containing `profile`, `binding`, `input_kind`, `provider`,
`model`, `endpoint` (without credentials), `dimensions`, `existing`, `moves`,
and `reason`:

- A managed local lane sets `endpoint` to the running server address, or to
  `managed://kit-embed/<mode>` when no server can be discovered.
- `existing` is `true` for a saved binding and `false` for a proposed binding.
- `moves` is `true` when setup changes a binding or moves part of its content
  to a new binding. A partly moving lane has `moves: true` and names what its
  provider keeps, such as the GIFs Voyage keeps, and the report also lists the
  new binding.
- An unchanged binding has `moves: false` and a `reason`, though setup may
  still rebuild its vectors.

When setup would refuse, the report includes a top-level `reason`. Without a
running daemon this CLI can use, the output is
`{"available":false,"reason":"daemon_unavailable"}`. Start or restart the
daemon to use the current CLI.

To switch consented processing profiles to an embedding server instead, pass
its URL, model, and vector width without `--server`:

```text
docbank processing local --embedding-server <url> --embedding-model <model> --embedding-dimensions <width>
```

If the server requires an API key, add `--embedding-api-key-file <file>` with the
path, absolute or starting with `~/`, of a
[secret file](configuration.md#secret-files) that holds it.

`faces` previews local face suggestions, downloads any missing runtime and
model assets, and enables suggestions without a prompt, including faces in
Hidden photos. If an older text embeddings server needs a restart, stop the
reported server and rerun the command. See [People](usage/people.md).

`profiles` lists the profile names the daemon can execute, along with their
rendition and embedding bindings and profile fingerprints. The default
configuration lists none.

`coverage` inspects one UUIDv4 version under an executable profile and prints
rendition and embedding counters without starting processing. Stale or
unavailable evidence appears as diagnostic output, and the command still
succeeds. JSON output contains `content_version_id` and `coverage`. See
[Inspect evidence before reporting](usage/document-processing.md#inspect-evidence-before-reporting)
for profile restrictions and the distinction from report coverage.

`plan` resolves a live file's current version and reports its provider flows,
disclosed and retained classes, estimates, consent state, and backup effect.
Review the complete plan before running `build`. If the source or profile
changes, run a new preview and use its lowercase SHA-256 `--plan-fingerprint`.

`build` requires `--consent`, even when consent is already active. It grants
ongoing permission with no expiry for this profile's document and query
operations to the daemon operator across documents and searches, then runs the
reviewed work and prints the durable job ID and aggregate status. `--json`
emits the job record, and `--ndjson` emits a job event followed by a terminal
status event; these two output flags are mutually exclusive. A failed required
operation exits nonzero and includes an accepted job ID when available, which
you should keep after an interrupted response.

Not in the latest release yet

When the plan reports `office_external_reference`, add
`--allow-office-external-references` to `build` to approve linked resources
for this run only. The converter may contact external sites or read linked
files. You still need `--consent`.

`consent-watch-embeddings` grants permission to embed text chunks from
published renditions of files routed to the profile by a watch. Use the watch
embedding fingerprint from `processing plan`. See
[Watched inboxes](configuration.md#watched-inboxes) for the backfill scope.

`status` accepts a lowercase SHA-256 job ID and reports aggregate state, phase,
completed embedding bindings, reused embedding inputs (`reused_rows`),
embedding provider invocations (`provider_calls`), and any failure code without
starting new work. See [Document processing](usage/document-processing.md) for
the full workflow and [HTTP consent](architecture/http-api.md#processing-consent)
for grants with expiry or revocation.

## docbank redaction

```
docbank redaction prepare <path-or-id> [--version <version-uuid>] [--json]
docbank redaction resolve <preparation.json> <masks.json> [--json]
docbank redaction reserve <preparation.json> <masks.json> <review.json>
  --namespace <uuid> --start <n> --retain-original [--json]
docbank redaction render <preparation.json> <masks.json> <review.json> <output.zip>
  [--allocation <uuid>] [--overwrite] [--json]
docbank redaction verify <preparation.json> <masks.json> <review.json> <archive.zip> [--json]
docbank redaction package <selection.json> <recipient.zip> [--cover-sheet <path>] [--json]
docbank redaction package verify <recipient.zip> [--selection <selection.json>] [--json]
```

`prepare`, `resolve`, and `render` use the daemon to inspect and redact a
retained native PDF. `render` saves one ZIP containing the fresh PDF,
sanitized text, and receipt. See
[Review and render a native PDF](usage/document-processing.md#review-and-render-a-native-pdf)
for masks, review files, runtime requirements, and refusal handling.

`reserve` retains the unredacted original indefinitely and reserves one number
per page, with no release path. Running `render` with `--allocation` adds the
reserved footer labels, retains the verified PDF, and saves the three-entry
ZIP, while exact retries reuse the allocation and first published PDF. See
[Numbered delivery](usage/document-processing.md#deliver-one-reviewed-pdf-with-bates-numbers)
for retention consent and recovery by number.

```
docbank bates export download <allocation-id> <local-file> [--overwrite] [--json]
  [--preparation <file> --masks <file> --review <file>]
```

Downloading without review inputs checks recorded bytes and numbering metadata
for numbered output, while supplying all three inputs runs full mask, text, and
number verification. JSON output includes `verification`, size, SHA-256, page
count, destination, and state. Ordinary stamped PDFs keep their existing stamp
verification.

`verify` checks a saved ZIP offline without the source, a daemon, or a
configured page runtime. Embedded PDFium checks the PDF's masks, text, and
structure against the review. The command uses one private temporary archive
snapshot and prints the checked receipt along with the complete archive's size
and SHA-256.
With `--json`, it returns `{ "receipt": ..., "size": ..., "sha256": ... }`.
`verify` cannot compare unmasked image content with the source or authenticate
the producer; compare the archive digest with the render-time value. See
[Check and retain a saved archive](usage/document-processing.md#check-and-retain-a-saved-archive)
for limits, exit codes, and recovery.

`package` checks every selected review before downloading completed numbered
PDFs, then saves their unchanged bytes, sanitized text, DAT, OPT, mapping, and
receipt in one recipient ZIP. It never overwrites the destination. `--cover-sheet`
writes a deterministic, recipient-safe Markdown delivery cover sheet beside the
ZIP without overwriting an existing file. See
[Package completed numbered PDFs](usage/document-processing.md#package-completed-numbered-pdfs-for-a-recipient)
for the selection format, limits, and recipient import commands.

## docbank rendition

```
docbank rendition get <attachment-sha256> [--max-bytes <n>]
docbank rendition window <path-or-id> [--version <version-uuid>] [--profile <name>]
  [--attachment <attachment-id>] [--offset <n>] [--max-chars <n>] [--json]
```

`get` writes an active retained sanitized-Markdown attachment to stdout only
after verifying the complete stream. The attachment ID must be lowercase
SHA-256, and `--max-bytes` accepts 1 to 67,108,864 with a default of
67,108,864, or 64 MiB. Missing, oversized, incomplete, or invalid renditions
exit nonzero. The output includes the
[Markdown envelope and body-relative navigation](architecture/document-derivatives.md#sanitized-markdown-contract).

`window` reads bounded Markdown from the current version. It prefers supplied scan or photo text.
It uses built-in saved page text only when no other rendition has text.
Otherwise, it asks you to choose between multiple remaining readings.
You can pin the selection with `--version`, `--profile`, and
`--attachment`. A rendition whose profile is no longer configured is identified
by fingerprint. `window` prints a pinned continuation command and does not
verify the complete artifact. See
[Read and continue a text window](usage/document-processing.md#read-and-continue-a-text-window)
for offsets, limits, JSON fields, and discovery costs.

## docbank tui

```
docbank tui
```

Open an interactive terminal browser over the authenticated daemon API. You can
navigate the live virtual tree, search names and extracted text, inspect a
selected node's stable authority, move one inspected revision to recoverable
trash, or restore one inspected trash root. The TUI loads at most 1,000
directory entries, search results, or trash roots and reports truncation.
Press <kbd>K</kbd> to open the load-file package browser, which lists at most
250 packages or members and looks up exact Bates labels inside the selected
package.

Trash and restore require explicit revision-bound confirmation. The TUI does
not expose permanent deletion, enroll permanent audit scopes, or run backup and
storage maintenance. See the
[interactive terminal browser](usage/tui.md) for navigation keys and the
capability boundary.

## docbank web

```
docbank web [--no-browser] [--provider <name> [--vault <id-or-name>]]
```

Open the embedded web application, starting or reconnecting to a compatible
daemon for the selected vault. Use the application to browse, search, inspect,
download verified documents, and upload files into the current folder. See the
[web application guide](usage/web.md) for all available workflows.

Pass `--provider <name>` to open a configured hosting provider directly, and
optionally `--vault <id-or-name>` (a canonical vault UUID or exact display
name) to open that hosted vault directly. Passing `--vault` requires
`--provider`. When only `--provider` is passed, Docbank opens the vault
directly if that provider has one vault, or opens the sidebar vault switcher on
that provider when multiple vaults or sign-in are pending. See
[Hosted vault providers](usage/providers.md#open-a-hosted-vault-in-the-web-application).

The CLI passes a daemon-issued browser session through an owner-private launch
file rather than a child-process argument. The master API key stays on the
CLI's connection to the verified daemon and never enters the browser. Each
daemon uses its own temporary loopback origin, even when the API port is fixed,
and the application removes its scoped session token from the address bar
before making requests and keeps it only in page memory.

Pass `--no-browser` to print that authenticated URL instead of opening it.
The printed URL contains a live scoped browser session; handle it as a secret.
See the [web application guide](usage/web.md) for its capabilities and trust
boundary.

## docbank mcp

```text
docbank mcp [--transport stdio|http] [--listen <ip:port>] [--allowed-host <host[:port]>]
            [--allow-processing] [--allow-package-writes] [--allow-export-writes]
            [--allow-photo-edits] [--allow-report-writes] [--allow-kata-writes]
```

Run the selected vault's MCP server as another client of the local daemon. It
supports MCP `2026-07-28` (`server/discover`) and the `initialize` handshake
for `2025-11-25`, `2025-06-18`, `2025-03-26`, and `2024-11-05`. `--transport`
defaults to `stdio`, which accepts one JSON-RPC message per line, reserves
stdout for protocol frames, and writes only redacted diagnostics to stderr.
`--listen` is invalid for stdio.

HTTP mode requires `--transport http`, an explicit IPv4 or IPv6 `--listen`
address, and a separate named credential binding from TOML or
`DOCBANK_MCP_HTTP_TOKEN`/`DOCBANK_MCP_HTTP_TOKEN_FILE`. Network addresses opt
into plain HTTP and require a trusted network or encrypted transport. You can
repeat `--allowed-host` to add accepted client authorities; it is invalid for
stdio. Docbank resolves the bearer once at startup, and it must differ from the
daemon's effective API key. There is no token flag or remote-daemon option. See
[MCP network access](usage/mcp.md#connect-over-a-trusted-network).

The default catalog contains read-only tools, including `get_photo_asset`.
`--allow-processing` adds only the guarded `start_processing` tool. The agent
must first retrieve the plan from the same process, and the operator must
already have consented to that unchanged disclosure; the flag does not let MCP
grant consent. The supported CLI consent path is `docbank processing plan`,
followed by
`docbank processing build --plan-fingerprint <fingerprint> --consent`, which
also starts the reviewed work. See
[Document processing](usage/document-processing.md) for the full flow.

`--allow-package-writes` separately adds load-file preflight, package import,
package custodian assignment and resolution, Bates exports, recipient ZIP
delivery, and reviewed PDF publication with `publish_numbered_pdf`. It also
adds `export_load_file_package`, which writes a load-file package to a local
path and can replace an existing file when the call sets `overwrite`. These
tools can read local sources, write local files, and change the vault without
using the processing consent flow. Publication needs a range an operator
already reserved; MCP cannot grant original-retention consent.

`--allow-export-writes` separately adds native export previews, start,
cancellation, local download, and release, while status stays available without
write flags. See the [MCP export workflow](usage/mcp.md#native-export-jobs) for
selection and recovery.

`--allow-photo-edits` separately adds guarded photo asset mutations, where each
write uses an asset revision and one daemon request. Display and settings
writes stay in the HTTP API and CLI.

No flag enables another flag's tools; combine flags when you want to allow more
than one kind of work.

See [Model Context Protocol](usage/mcp.md) for client setup, tool and resource
catalogs, transport limits, caching, and unsupported capabilities. For
read-only HTTP hosting in the daemon process, see
[docbank daemon](#docbank-daemon).

### docbank agent setup

```text
docbank agent setup [--agent claude|codex] [--check] [--json] [--print] [--replace]
```

Register the selected vault with installed Claude Code and Codex clients. Pass
`--check` to report readiness without installing, or `--print` to print manual
commands. Setup enables Codex's MCP feature, which causes an under-development
feature notice each session. `--agent` also accepts `claude-code` for `claude`,
and refuses an unknown name with the list of valid ones.

Setup leaves an existing `docbank` MCP entry it identifies as foreign unchanged.
The report, including with `--check`, shows `foreign` and names the manager if
the entry declares one. `--replace` takes over every foreign `docbank` entry in
the run. To limit the change to one client, use `--agent claude` or
`--agent codex` with `--replace`.

Setup registers the read-only server. To configure write tools, use
`docbank mcp config`.

### docbank mcp config

```text
docbank mcp config --client claude-code|codex [--transport stdio|http] [--listen <ip:port>] [--allow-processing] [--allow-package-writes] [--allow-photo-edits] [--allow-export-writes] [--allow-report-writes] [--allow-kata-writes]
```

Print Claude Code JSON for `.mcp.json` or Codex TOML for
`~/.codex/config.toml` without modifying client files. Stdio uses Docbank's
absolute launch path, preserves symlinks, selects the vault through
`DOCBANK_HOME`, and carries enabled write flags into the server's arguments.
Keep the project's `.mcp.json` out of version control because it contains
machine-specific paths.

HTTP requires a nonzero `--listen` address for an existing daemon or standalone
listener, and wildcard addresses become loopback URLs ending in `/mcp`. The
selected bearer binding appears as an environment-variable reference with its
secret unresolved; with no selected binding, printing uses the listener's
conventional `DOCBANK_MCP_HTTP_TOKEN` variable. HTTP write flags belong on a
standalone listener's startup command.

Docbank supports MCP `2026-07-28` and legacy `initialize` clients (`2025-11-25`
through `2024-11-05`). The Codex snippet reminds you to run
`codex features enable mcp_2026_07_28` once to opt Codex into MCP `2026-07-28`
in `config.toml` for either transport, then launch with plain `codex`. Generated
Codex stdio configuration also sets `CODEX_MCP_PROTOCOL_VERSION=2026-07-28` for
Codex, which reads it to pick the protocol version and does not pass it to the
server. After upgrading Docbank, rerun `docbank mcp config` and replace the
saved configuration so its protocol selection matches the installed server. See
the [MCP setup guide](usage/mcp.md#start-the-server).

## docbank provider

```
docbank provider configure [--json]
docbank provider list [--json]
docbank provider vaults <name> [--json]
docbank provider access <name> <vault> [--actions read|upload|read,upload] [--wait <duration>] [--json]
```

Not in the latest release yet

```
docbank provider remove <name>
```

Connect Docbank to a service that hosts vaults for you and check which vaults
this computer can open. Connections are saved in `providers.toml` inside your
user configuration directory, or in `$DOCBANK_CONFIG_HOME` when set.

`configure` reads one JSON connection document from stdin, checks that the
helper answers for the connection, and saves it without disturbing other
providers or this installation's ID. The document's optional `certificate`
holds the PEM certificates Docbank accepts from `origin` in place of the ones
the operating system trusts. `list` shows saved connections, and `vaults` asks
the named provider's helper which vaults you can open. `remove` deletes one
saved connection and leaves the service's vaults and approval as they are.

`access` asks the provider's helper to open one vault by ID or exact name,
renews the credential once, and ends the open without printing the credential.
`--actions` defaults to `read`. When approval is needed, `--wait` waits up to
5 minutes by default, or pass `--wait 0` to exit immediately. See
[Hosted vault providers](usage/providers.md).

## docbank trash

```
docbank trash list [--json]
docbank trash empty [--older-than <age>] [--run] [--json]
```

`list` shows restorable trashed nodes with columns `SELECTOR`, `TRASHED AT`,
and `NAME`. Only trash roots appear: trashing a directory produces one entry,
and restoring it brings the whole subtree back. Human output renders UTC
seconds, while `--json` preserves full-precision timestamps.

`empty` reports how many trash roots are eligible without deleting anything by
default. Pass `--run` to permanently delete them, making their blobs `gc`
candidates unless referenced elsewhere. `--older-than` accepts Go durations
such as `12h` or `30m` plus a day suffix such as `30d`, and rejects negative
and empty ages. Without `--older-than`, every trash root is eligible.

`list --json` emits `{"items": [...]}`. `empty --json` emits the same typed
dry-run or execution report as the HTTP API: `candidate_roots`,
`retained_roots`, `held_roots`, `deleted`, and `run`. Human status lines are
suppressed so stdout contains one JSON document.

## docbank vault gc

```
docbank vault gc [--run]
```

Garbage-collect unreachable blobs: content referenced by no live node, no
trashed node, and no recorded prior version. The command runs as a dry run by
default:

```
3 candidate blob(s), 0 untracked file(s), 1204882 loose byte(s) reclaimable
dry run — pass --run to delete
```

Packed candidates appear separately as stored bytes pending repack, and
removing their catalog authority does not reclaim the space inside an immutable
pack. With `--run`, Docbank deletes loose blob files first and then their
metadata rows, and reports removed blob records, reclaimed loose files, and
reclaimed bytes separately. A crash mid-GC leaves rows without files, which the
next `gc --run` reconciles and `verify` reports in the meantime. While
`gc --run` runs, the daemon's maintenance gate rejects new mutations with the
retryable busy exit code `5`, so it never races a concurrent import; see
[Ownership and concurrency](architecture/locking.md). GC does not invoke
repack, and no automatic GC or repack scheduler exists today.

## docbank storage

```text
docbank storage list [--refresh] [--json]
docbank storage status [store] [--refresh] [--json]
docbank storage add <name> --binding <profile> [--takeover]
docbank storage add --run --token <preview-token>
docbank storage place <path-or-id> --to <store> [--from <store>] [--move]
docbank storage place --run --token <preview-token>
docbank storage evacuate <store>
docbank storage evacuate --run --token <preview-token>
docbank storage repair <sha256> --store <store>
docbank storage repair --run --token <preview-token>
docbank storage salvage <sha256> --store <store>
docbank storage salvage --run --token <preview-token>
docbank storage detach <store>
docbank storage unregister <store>
```

Secondary-store registration, placement, evacuation, repair, and salvage use
preview tokens before starting durable jobs. Canonical UUID selectors are
identity-exclusive. Bindings come from daemon-startup configuration and never
expose paths, endpoints, credentials, or ownership epochs to browser sessions.
See [Multi-store storage](usage/storage.md) for lifecycle, fencing, audit
pinning, remote-only acknowledgement, and recovery behavior.

## docbank storage status

```
docbank storage status [store] [--refresh] [--json]
```

Report the daemon's physical storage inventory: logical loose blob count and
physical loose bytes for raw and zstd files, live packed blobs and their stored
and raw bytes, pack count, and immutable packed bytes pending repack. The
command also reports each store's role, kind, observed state, catalog-authorized
objects, sole copies, affected live documents, and objects whose every
authorized location is currently offline. `storage status` is read-only, and
`--json` emits the same fields as the authenticated `GET /api/v1/storage`
endpoint.

## docbank storage pack

```
docbank storage pack [--max-bytes <bytes>] [--json]
```

Convert authorized loose blobs into immutable Kit pack files. The operation
runs through the authenticated daemon and holds the vault maintenance gate:
reads stay available, while imports and other mutations receive the retryable
busy exit code `5`. Packing does not change document identity or blob read
authority, and mixed loose and packed storage remains valid after an
interruption.

`--max-bytes` sets a soft raw-byte work budget, where 0 is the unlimited
default. Docbank commits the blob that crosses the budget before stopping and
reports that the budget was exhausted. Check `storage status` and rerun if loose blobs remain; crossing the budget
does not by itself prove that more eligible work exists. `--json` includes
packing, repair, deferral, and reconciliation counters from the shared Kit
lifecycle engine.

## docbank storage repack

```
docbank storage repack [--min-age <duration>] [--min-dead-bytes <bytes>]
                       [--max-bytes <bytes>] [--json]
```

Rewrite eligible sparse packs with only their live blobs, atomically switch
catalog authority, and retire the old immutable pack files after active readers
release them. Packs with no live mappings are retired regardless of age. A
partially live pack is eligible when at most half its entries remain and it
meets both selection thresholds. Defaults are `--min-age 24h` and
`--min-dead-bytes 8388608`; pass smaller positive values for immediate manual
compaction.

`--max-bytes` sets a soft live raw-byte budget. Zero is unlimited and causes a
source-content error to fail the operation immediately, while a positive budget
lets Kit continue with independent eligible source packs and return their
combined errors after committed work. The report's `bytes_repacked` measures live raw content rewritten rather than
filesystem bytes reclaimed. Compare `storage status` before and after when
exact inventory change matters.

Pack retirement can be deferred when another process holds a source pack open,
most commonly through a Windows handle that does not permit deletion. When that
happens, the repack response uses `pack_retirement_deferred`: replacement
catalog authority has already committed, so do not restore the old mapping or
assume the rewrite rolled back. Release the external file lock and run
`docbank storage pack`; its reconciliation pass removes the orphaned source
pack.

## docbank transfer

### docbank transfer verify

```text
docbank transfer verify <package> [--archive-id <archive-id>] [--json]
```

Verify a transfer package from a local directory, ZIP file, or legacy Msgvault
JSONL file without opening a vault or starting the daemon. The command reads
only the named path. See [Verify transfer packages](usage/transfers.md) for
the integrity checks and legacy compatibility limits.

| Flag | Default | Meaning |
|------|---------|---------|
| `--archive-id <archive-id>` | none | Bind a legacy `msgvault-message-export/1` JSONL file to the registered archive ID that will own it. The flag is required for legacy JSONL and ignored for directory and ZIP packages. Verification checks the ID's syntax but cannot confirm vault registration. |
| `--json` | `false` | Write the complete machine-readable verification report to stdout. |

For a complete valid package, human output prints one line:
`valid <format> package <package-id> for archive <archive-id> (<package-authority> authority)`.
A valid partial package starts with `valid partial` and adds a second line,
`next_cursor: "<continuation>"`. An invalid package starts with
`invalid <format> package: <n> finding(s)`, followed by each retained finding as
`<path>: <detail> (<code>)`.

The JSON report contains `format`, `package_id`, `archive_id`, `next_cursor`,
`valid`, `partial`, `findings_truncated`, `findings`, `findings_total`, `counts`,
`bounds`, `integrity_authority`, and `package_authority`. A legacy report also
includes `legacy_evidence` with `format`, `sha256`, and `bytes`, along with
`format_limitations`, where each limitation has `capability`, `state`, and
`reason`.

Exit `0` means validation succeeded and the reader closed cleanly. A bad
invocation, including a missing or malformed `--archive-id` for legacy JSONL,
exits `2`, and invalid-package findings print a report and exit `6`.
Operational failures, including cancellation, spool failures, and cleanup
failures, report their cause and exit `1` without a validation report.
Input-opening, legacy-normalization, and report-output errors also exit `1`.

## docbank vault verify

```
docbank vault verify
```

Validate logical metadata, including independent replay of any audit history,
then re-hash every stored blob against its recorded SHA-256. Metadata failures
appear as `metadata: <detail>`, and blob failures appear as `missing: <hash>`
for a row without a file, `corrupt: <hash>` for a hash mismatch, or
`unreadable: <hash>` for an I/O error, followed by
`<n> blob(s) ok, <n> problem(s)`. The command exits nonzero if it finds any
problem.

## docbank backup

```text
docbank backup init [--repo <dir>] [--json]
docbank backup claim [--repo <dir>] [--yes] [--json]
docbank backup create [--repo <dir>] [--tag <label>] [--jobs <n>]
                      [--force-unlock] [--progress auto|bar|plain] [--json]
docbank backup list [--repo <dir>] [--json]
docbank backup verify [<snapshot>] [--repo <dir>] [--all] [--quick] [--jobs <n>]
                      [--force-unlock] [--progress auto|bar|plain] [--json]
docbank backup restore [<snapshot>] --target <dir> [--repo <dir>] [--overwrite]
                       [--store-map <owner-private-file>]
                       [--jobs <n>] [--force-unlock]
                       [--progress auto|bar|plain] [--json]
docbank backup forget <snapshot> [<snapshot>...] [--repo <dir>] [--dry-run]
                      [--allow-empty] [--force-unlock] [--json]
docbank backup prune [--repo <dir>] [--dry-run] [--force-unlock] [--json]
docbank backup schedule show
docbank backup schedule set <interval|keep_last> <value> [--revision REV]
docbank backup schedule reset <interval|keep_last> [--revision REV]
```

Create, list, verify, restore, and remove recovery points in a Kit backup
repository, and reclaim unused backup storage. Supply `--repo` or configure
`[backup] repo`; the flag takes precedence.

| Command | Behavior |
|---------|----------|
| `init` | Initialize a repository |
| `claim` | Preview and confirm adoption of existing repository history; `--yes` confirms without a prompt |
| `create` | Capture a verified snapshot using logical JSONL metadata |
| `list` | List snapshot history |
| `verify` | Check the latest snapshot, a named snapshot, or every snapshot with `--all`; `--quick` skips content reads |
| `restore` | Restore the latest or a named snapshot to a separate `--target` |
| `forget` | Remove exact snapshot IDs; `--allow-empty` permits removing the last recovery point |
| `prune` | Remove unused packs and rewrite eligible partly live packs; `--dry-run` reports the plan |
| `schedule` | Show, override, or reset the scheduled interval and `keep_last` without a restart; output is JSON |

`schedule set interval` takes a Go duration such as `24h`, where `0` disables
scheduling, and `schedule reset` returns a key to `config.toml`. Writes read
the current settings revision and retry once if another write changes it first;
pass `--revision` to fail with exit code 4 instead.

`claim --json` writes the final claim object with `owned` true or false to
stdout, while previews and prompts go to stderr. Confirmation applies only to
the previewed history; if the repository changed after the preview, the command
exits `4`.

`create` briefly pauses mutations to fix the metadata view for the snapshot,
then streams loose or packed content while normal daemon work resumes.

Restoring into a nonempty target requires `--overwrite`, and restore merges
into it without clearing unrelated files. Compatible content is restored
packed, and the report identifies any verified loose fallback.

Pass `--jobs 1` to serialize repository readers. Use `--force-unlock` only when
you know the repository lock's owner is gone.

`create` and `verify` show per-stage progress bars on a terminal and persistent
lines when redirected, and `--progress` chooses the format. Every subcommand
supports `--json`, with long-running commands suppressing progress in that
mode. See [Backup and restore](usage/backup.md) for the procedure.

## docbank daemon

```
docbank daemon run
docbank daemon start
docbank daemon status [--json]
docbank daemon status --ready
docbank daemon restart
docbank daemon stop
```

| Command | Behavior |
|---------|----------|
| `daemon run` | Run in the foreground until signaled or stopped; log to stderr |
| `daemon start` | Reuse a compatible daemon unchanged, or start detached until stopped; write JSON logs to `$DOCBANK_HOME/logs/` |
| `daemon status` | Report pid, address, version, and uptime without starting a daemon; `--ready` checks whether the vault is serving |
| `daemon restart` | Stop a running daemon, then start it; also works when none is running. In a [container](usage/containers.md#restart-docbank), restart the daemon without stopping the container |
| `daemon stop` | Stop gracefully, or print `no daemon running`; never start a daemon |

`status --ready` prints `ready` and exits 0 when the full vault handler serves requests. It prints `vault upgrading` and exits 5 during an upgrade, or `daemon not running` or `not ready` and exits 1 otherwise. It doesn't start a daemon or check database health.

`daemon status` and `daemon start` on an existing automatic daemon print
`Exits after 30m idle` or list what keeps it running, such as
`Stays running for scheduled packing, scheduled backups`. If the backup
schedule can't be read and no other reason is known, they print
`Idle exit unknown`.

When no daemon is running, `daemon status` prints `daemon not running`. If a
service log exists, it also prints `log: <path>` with the newest one, and
`status --json` reports that path as `log`.

`status --json` emits `{"running": bool, "pid", "address", "version",
"started_at"}`. Running daemons also report `explicit_start` as a boolean when
launch intent is recorded, and `idle_timeout` as the effective duration string
when recorded, while older records omit unavailable fields. An active backup
schedule also sets `idle_timeout` to `"0s"`. If the CLI can’t determine idle exit
because the backup schedule is unavailable, it omits `idle_timeout`. Foreground daemons
report `explicit_start: false` without `idle_timeout`. Depending on the prior
state, `restart` prints `restarted: ...` or `started (was not running): ...`.
For a running daemon, `search_by_meaning` reports `state` as `on`, `off`, `awaiting_restart`, `starting`, `failed`, or `unreadable`; an `on` state includes its provider, an `off` state may include `reason: "consent_withdrawn"` or `reason: "turned_off"`, `restart_required` is included when a restart is needed, and `photo_setup` reports `models_starting`, `models_downloading`, or `provider_unavailable` while local photo search is setting up (human-readable `daemon status` prints a matching status line). If a damaged runtime record leaves daemon ownership uncertain, the command returns an error rather than reporting that the daemon is stopped.

Data commands start a daemon automatically when needed. Use `daemon start` for
explicit control, such as inspecting logs before sending data commands. It
normally runs `daemon run` in the background, while foreground mode is useful
for debugging.

The daemon hosts read-only MCP HTTP tools at `/mcp` on its API port when
`[mcp.http] enabled` is true, or by default for a loopback API once its MCP
bearer resolves. `[mcp.http] port` moves MCP to a separate loopback port. See
the [configuration reference](configuration.md#mcp-http-credential) for
credential settings and the
[MCP guide](usage/mcp.md#connect-over-a-trusted-network) for Host settings and
client access.

Start, restart, and automatic startup also replace an incompatible daemon. If
its version or API protocol differs from the invoking binary, the CLI stops it,
starts the matching one, and prints
`replaced daemon <old> (pid N) with <new>: ...`. If both are releases and the
running daemon is newer, start and automatic startup leave it running and exit
with an error naming both versions; update the binary. See
[Daemon](architecture/daemon.md).

## docbank jobs

```
docbank jobs [--json]
docbank jobs show <operation-id> [--json]
docbank jobs cancel <operation-id>
docbank jobs pause <lane>
docbank jobs resume <lane>
docbank jobs concurrency derive:visual-previews <1-4>
```

Show daemon-owned background tasks in stable name order, including status,
start and finish timestamps, and the bounded error recorded for a failed task.
Running tasks have no finish timestamp, and a worker waiting for work shows as
`idle` instead of `running`. Terminal worker records stay visible until the
daemon restarts, while storage records follow their retention and preserve
pending cleanup. `--json` emits `{"items": [...]}` plus optional `lanes` for
automation.

The CONTROL column shows `read-only`, `active`, or `paused`. Previews add
`limit=N`, and controllable storage jobs add `lane=NAME` for pause and resume.
Controllable lanes are `derive:visual-previews`, `photo_import`,
`photo_checkout`, `place`, `evacuate`, `repair`, and `salvage`. Pausing
finishes the current item or import group before waiting. Pause state and
preview concurrency survive a restart, while restored backups start unpaused
with concurrency 1; storage lanes keep their existing concurrency. Cancellation
uses an operation ID. When lane controls cannot be read, `jobs` still lists
every task and prints a warning to stderr, and `--json` includes
`lane_controls_error`. To recover malformed settings, repair or remove
`lane-controls.json` in the vault directory; removing it restores unpaused
lanes with concurrency 1. Cancellation stays available while settings are
unreadable.

Every daemon registers `text:pdf` for automatic local PDF text,
`text:web-page` for saved web pages and Confluence Word exports,
`extract:plain-text`, `extract:source-metadata`, `extract:photo-sidecars`,
`derive:photo-quality`, and `maintenance:auxiliary-checksums`.
`process:renditions` appears only when a rendition provider is bound, and
configured watched inboxes add `watch:<name>` tasks. See
[Daemon](architecture/daemon.md) for what each job does.

## docbank media

Supply searchable text for the current version of a PDF or image:

Not in the latest release yet

```sh
docbank media import-text /Leases/scan.pdf --file lease.txt --provider claude
```

Identify the file with a vault path or `id:N`, and pass both required flags
(`--file` and `--provider`). `media import-text` prints `version_id` and
`attachment_id`. For file limits and replacement behavior, see
[Supply text for a scan or photo](usage/document-processing.md#supply-text-for-a-scan-or-photo).

```
docbank media submit --file CALL.wav --operation-id UUID \
  --occurrence-ref REF --revision REV
docbank media list
docbank media status SOURCE_ID
docbank media operation OPERATION_ID
docbank media transcript SOURCE_ID --source-version-id SOURCE_VERSION_ID \
  --content-version-id CONTENT_VERSION_ID
docbank media import-artifact SOURCE_ID --kind media --file CALL.wav \
  --occurrence-id OCCURRENCE_ID --operation-id UUID
docbank media import-artifact SOURCE_ID --kind transcript \
  --file TRANSCRIPT.txt \
  --occurrence-id OCCURRENCE_ID --operation-id UUID
docbank media import-artifact SOURCE_ID --kind caption --file CAPTIONS.srt \
  --provider loom --occurrence-id OCCURRENCE_ID --operation-id UUID
docbank media retry SOURCE_ID --processing-profile supplied-transcript \
  --operation-id UUID
docbank media retry SOURCE_ID --processing-profile supplied-captions \
  --operation-id UUID
docbank media occurrences list [--source-id SOURCE_ID]
docbank media occurrences declare SOURCE_ID --operation-id UUID \
  --occurrence-ref REF --revision REV
docbank media occurrences revoke OCCURRENCE_ID --operation-id UUID --revision REV
docbank media origins
```

`media origins` prints each registered origin's ID, provider,
`acquisition_available` value, adapter contract, operator-declared deployment
revision, and startup probe result, using the fields `adapter_contract`,
`deployment_revision`, `probe_state`, and `probed_at`. See the
[origin listing contract](architecture/http-api.md#remote-recording-references).
Self-hosted Cap registrations report `acquisition_available: false` until a
later acquisition owner exists.

`media operation` prints the saved receipt of a `media submit --reference-file`
call by its operation ID, which helps recover after a lost reply.

You cannot permanently delete a retained recording. `document remove` moves it to
the trash, and [`trash empty` keeps it there](usage/trash-and-gc.md#what-emptying-trash-keeps).
Its imported transcripts and captions
[go to the trash with it](usage/trash-and-gc.md#stage-1-trash-document-remove-document-restore-trash-list).

`media submit` accepts bounded WAV, MP3, and M4A files. It verifies the
declared size and SHA-256 computed by the CLI, retains the original bytes, and
records the caller occurrence separately. Submitting the same bytes again
reuses one source version while keeping each occurrence independently
revocable. If that recording is in the trash, `media submit` refuses and names
the `document restore` command; it does not restore the recording itself. A
damaged or unsupported file is refused with the reason. An empty processing
profile means retention only.

M4A uses `.m4a` and `audio/mp4`; the HTTP and embedded APIs also accept
`audio/x-m4a` and store the canonical `audio/mp4` type. The MP4 container must
have only sound tracks with AAC or ALAC audio. Docbank verifies local sample
references and takes the longest of the movie, track, media, and sample-table
durations and the length the stored frames decode to, so understated headers
cannot pass the duration limit. It streams sample bytes without decoding them.
Fragmented files, unknown timelines, external references, encrypted entries,
and video tracks are rejected. Movie metadata over 16 MiB, or over a smaller
caller entry bound, reports `entry_bytes_exceeded`, and more than 1,048,576
sample chunks reports `entry_count_exceeded`. The existing 24-hour media
duration limit applies.

M4A shares the streaming audio source ceiling with WAV and MP3: 4 GiB by
default, which you can lower with
[`[media].max_source_bytes`](configuration.md#supplied-audio-transcription).

Use `media import-artifact --kind media` to bind a supplied WAV, MP3, M4A, or
remote MP4 to the exact visible occurrence of a remote source registered
through the HTTP or embedded API. MP4 uses the `.mp4` extension and
`video/mp4`, with limits of 20 MiB, 2,088,960 coded pixels, 300,000
milliseconds, and 18,000 frames. You must retain the original before importing
a caption or transcript. Pass
`--kind caption --file CAPTIONS.srt --provider loom` for SubRip input, or
`--kind transcript --file TRANSCRIPT.txt` for supplied transcript text. The
fixed upload table maps `.mp4` to `video/mp4` and `.srt` to
`application/x-subrip`. The receipt returns the input ID; when more than one
transcript exists for the recording, pass that value with
`media retry --supplied-input-id INPUT_ID`. The import refuses a SubRip file
that is not UTF-8 or has a broken caption, and names the problem and the
caption's position in the file. The selected input stays fixed for
the job, and importing another transcript does not change work already queued.
Artifact imports retain inputs only; run `media retry` after importing to
request processing. Retry selects the caller's newest visible occurrence for
the source and cannot target an older occurrence; when you need an older
recording, use ordinary document processing with its node and current content
version.

Processing is explicit. The built-in `supplied-transcript` profile turns the
selected retained transcript into the ordinary sanitized Markdown rendition
used by search and export, while `supplied-captions` retains timed
`media-transcript/v1` evidence and supports lexical and auto search. Semantic
and hybrid search are not configured for supplied captions. `media retry`
queues work only when the exact processing consent is still valid, then returns
without waiting for the provider, and the daemon resumes queued work after a
restart. To grant that consent, get the recording's node ID with
`docbank document versions show <content-version-id>`, using the
`content_version_id` from `media status`. Run
`docbank processing plan id:<node-id> --profile <profile>`, then
`docbank processing build` with its `--plan-fingerprint` and `--consent`, and
last `media retry` with a new `--operation-id`. The retry uses the finished
build; without it, `media status` keeps saying `unprocessed`. A build always
takes the newest transcript or caption file. To process an older one with
`--supplied-input-id`, grant the plan's fingerprint through
[`POST /api/v1/processing/consent/grants`](architecture/http-api.md#processing-consent)
instead of building, and then run `media retry` with that ID. In
`media status`, `operation_id`, `operation_state`, `job_id`, and
`supplied_input_id` describe the newest processing attempt. Its
`operation_state` is `queued` while the recording waits to be sent to the
provider, `running` from when Docbank starts sending it, and then `succeeded`
or `failed`. A job that Docbank has given up on reads `failed`. When the result
has a `job_id`, `docbank processing status JOB_ID` shows what that job
recorded, which may not explain the failure. To wait for a retry, match its
operation ID and wait until its operation state becomes `succeeded` or
`failed`. The separate `coverage_state` keeps the last successful transcript's
coverage while a retry is pending or fails, and revoking that transcript's
occurrence makes its coverage `stale`. Before any successful processing,
coverage describes the current attempt. Media processing requires a profile
with a rendition provider; profiles that only produce embeddings are rejected.

`media transcript` reads one retained transcript through the daemon. You must
pass both `--source-version-id` and `--content-version-id` so Docbank cannot
accept a newer recording by accident.

The `media-transcript-read/v1` JSON envelope binds `node_id` and the original
`source_sha256`, and keeps `evidence_state`, `coverage_state`, and
`operation_state` separate. Only a `ready` evidence state includes transcript
units, each with an optional `time_span` and speaker, and the origin
distinguishes supplied from generated evidence. Ready transcripts also include
`build_id`, `profile_fingerprint`, `evidence_checksum`, and a retained
`artifact_sha256` when available. Supplied transcripts include
`supplied_input_id` as well.

`speech_state` follows these rules:

- Generated timed speech can report `speech_state: "complete"` while overall
  evidence is partial, because timed speech omits non-speech sounds.
- Supplied transcripts, including timed captions, always report
  `speech_state: "partial"` as provenance, which does not assert missing speech.
- A provider-reported partial-success build also reports partial speech.

Empty or failed speech recognition is never reported as empty success. See
[how to verify search attribution](agents/integration.md#read-an-exact-media-transcript).

The CLI reads remote references from `--reference-file PATH`, or from stdin
with `--reference-file -`, and never accepts them as a command-line URL. CLI
reference submission uses the configured-origin policy, performs no network
access by itself, and rejects processing requests. The CLI has no canonical URL option; submit a canonical URL for the generic
manual path through the HTTP or embedded API, then use the CLI for
`--kind media`,
transcript import, and retry. Acquisition planning, grant, and revoke commands
live under `media acquisition-plan` and `media consent`. A daemon without a
registered acquisition policy reports the capability as unavailable.

## docbank watch

```
docbank watch list [--json]
```

List the daemon's effective watched-inbox configuration in stable name order:
the machine-local source, virtual-tree destination, complete settle window,
minimum source age with `0s` when disabled, scan interval, exclusion count, and
current runner state. `TAGS` shows quoted tag names and any unavailable-tag
error, and the final `PROCESSING` column shows the profile and any consent wait
or status error, or `-` without a profile. Mapped watches show comma-separated
`family=profile` entries with a separate consent note for each route. A waiting
watcher shows `idle`, and it shows `running` while ingesting a file. Human
output quotes source and destination paths so terminal control characters
cannot disguise them. `--json` includes the complete exclusion rules, the
corresponding job record, and optional `processing` status for agents and
automation. See the [watch API](architecture/http-api.md#background-job-status)
for its fields.

This command is inspection only. To change a watch, edit `config.toml` and
restart the daemon.

## docbank update

```
docbank update [--check] [--yes] [--force]
```

Check GitHub for a newer release and install it unless `--check` is set. During
installation, `update` stops a running daemon and runs the new binary with
`--help` to confirm that it starts on this computer. It then replaces the
installed binary and restarts the daemon from the new one. If the new binary
does not run, `update` reports the reason and keeps the installed version. If
installation fails for any reason, `update` tries to restart the daemon it
stopped.

- `--check` prints the current and latest versions without installing.
- `--yes` skips confirmation and is required for noninteractive installation.
  If input ends without an answer, `update` fails and installs nothing.
- `--force` fetches release metadata again and allows replacing an unversioned
  development build, without reinstalling an already-current release.

The command refuses a release that has no published SHA256 checksum.

A binary built for a package manager such as Homebrew never replaces itself.
Instead, `update` refuses to install and names the package manager's upgrade
command, such as `brew upgrade docbank`. `--check` still reports the latest
release with the same guidance.

If you installed from PyPI, run `uv tool upgrade docbank` or
`pip install --upgrade docbank` instead of `update`.

## docbank openapi

```
docbank openapi
```

Print the HTTP API's OpenAPI document as YAML. This command needs no running
daemon and no vault; it registers routes against an offline server instance
without invoking them. Use it for agents and API client generation. See
[HTTP API](architecture/http-api.md).

## docbank version

```
docbank version
```

Print the build version and commit. Untagged local builds show `dev (unknown)`,
and release builds inject both with `-ldflags`.

## Environment variables

`DOCBANK_HOME` selects the vault; see [Configuration](configuration.md).
`DOCBANK_CONFIG_HOME` sets an absolute folder for `providers.toml`, the saved
[hosted vault provider](usage/providers.md) connections.
`DOCBANK_LOG_LEVEL` sets the daemon or MCP process log level to `debug`,
`info`, `warn`, or `error`, defaulting to `info`, for `docbank daemon run`,
background-spawned daemons, and `docbank mcp` diagnostics.

## Private search misses

Enable recording with `[miss_log] enabled = true` in `config.toml` and run
`docbank daemon restart`. Submitted empty searches from the CLI, web app, TUI,
and daemon-backed MCP are stored as private receipts under `miss-log/`.

```sh
docbank miss-log list --limit 20
docbank miss-log label <record-id> --verdict missing --expected 42
docbank miss-log label <record-id> --verdict none_in_vault
docbank miss-log export ./reviewed-misses.jsonl
docbank miss-log delete <record-id>
docbank miss-log purge
```

`list` prints JSON and accepts `--before <cursor>` to page older records.
`label` marks a receipt as `missing` (requiring `--expected <node-id>`, whose
current content version the daemon pins) or `none_in_vault`. `export` writes
labeled receipts to a new owner-only JSONL file and prints only counts.
Management uses the master daemon credential and works even when recording is
off. See [Configuration](configuration.md#private-search-miss-log).
