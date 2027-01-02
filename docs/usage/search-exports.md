---
last_edited: 2026-12-15
title: Search exports
description: Export search counts for a date range as CSV, review date evidence, and verify the frozen evidence ZIP.
---

# Search exports

You can export search counts for a date range across all live documents,
selected import collections, or specific document versions you pick in the
workspace. Every export freezes the current document versions, search matches,
family relationships, date evidence, and any processing profile you name at the
time you run it, and later changes to your vault do not affect it.

The CSV gives you the counts, while the evidence ZIP holds the calculation
inputs and date evidence you need to check those counts offline. To export
original files or complete retained text instead, use
[document export bundles](export-bundles.md).

## Create an export in the browser

1. Open **Searches → Run report**. To report on specific files instead, select
   them on the displayed workspace or query-result page and choose
   **Report selected documents**.
2. Under **Options**, choose **All documents** or **Selected imports**. If you
   choose **Selected imports**, the report leaves out attachments that Docbank
   saved from imported email. For example, a word that appears only in an
   attached PDF gets no hits. Choose **All documents** to count attachments
   too. It also counts every other import. If you started from a workspace
   selection, the drawer opens with a fixed **Selected documents (N)** scope
   that covers only those displayed versions, without pulling in other query
   matches or attachments. Leave
   **Processing profile** blank to search all searchable text, or enter a
   profile name to use only that profile's text. Exporting reads existing text
   and does not start document processing.
3. Add your search expressions with an inclusive start and end date for each
   row, and choose **Simple** or **Advanced** [query syntax](searching.md).
4. If needed, adjust the report timezone and coverage under **Options**, then
   select **Create report**. If some documents lack searchable text, **Create
   report** explains how to open **Options** and choose **Count available text**
   (or, for a revised report, names the earlier report to reuse as a draft).
5. If any dates need review, select **Review dates**, inspect the evidence, and
   enter a reason for each choice. When you interpret a date, provide both a
   date and a source timezone. When you finish, select
   **Create report with these date choices**.
6. Once counts are ready, download `search-export.csv` or `search-export.zip`.

If you close an unfinished report form before running it, reopening it from the
same search restores the terms, processing profile, and timezones you typed with
fresh dates. The draft clears once the report runs or you choose **Discard**.
Closing the drawer while you are entering reasons in **Review dates** asks first,
because those choices are not kept.

The vault automatically keeps the latest 100 requests and their compact
outcomes (including each report's date range) under **Recent reports**. You can
select **Use as draft** to copy an earlier request without its previous date
choices. Drafts for selected
documents keep their exact version identities even if the workspace refreshes,
and a rename or move alone does not invalidate that content identity.

When you rerun a selected-document draft, Docbank checks those versions again.
If any have changed or disappeared, select **Refresh selection** in the drawer,
review the updated versions, and pick which current versions to include.
Missing and trashed documents are excluded. Select **Use this selection**, then
create the report again. **Recent reports** has no naming or deletion controls,
and if you want to manage named search definitions, use
[Saved queries and highlights](web.md#saved-queries-and-highlights).

![Search-count request scoped to selected document versions](https://docbank.ai/assets/generated/selected-report-draft.png)

![Recent report requests available to reopen as drafts](https://docbank.ai/assets/generated/web-recent-exports.png)

## Create an export from the CLI

Save this version 1 request as `request.json`:

```json
{
  "version": 1,
  "all_documents": true,
  "timezone": "UTC",
  "coverage_mode": "strict",
  "terms": [
    {
      "number": 1,
      "expression": "agreement",
      "syntax": "simple",
      "dates": {"start": "2024-01-01", "end": "2026-12-31"}
    }
  ]
}
```

Then create, verify, and extract counts from the export:

```bash
docbank report create --input request.json --output search-export.zip
docbank report verify search-export.zip
docbank report csv search-export.zip --output search-export.csv
```

The `create` command talks to the daemon and prints coverage. If any dates need
review, it prints an export ID and review instructions instead of writing the
ZIP. You can inspect the frozen evidence and submit a JSON array of choices:

```bash
docbank report dates <export-id> --limit 50
docbank report revise <export-id> --choices choices.json --output reviewed.zip
```

To read more dates, pass the returned `next_cursor` value with `--cursor`. The
`create`, `revise`, `download`, and `csv` commands refuse to overwrite an
existing file unless you pass `--overwrite`. Both `verify` and `csv` work
offline without a vault, and each checks the packet before accepting its counts.

## Inspect or recover an existing export

If you have a report ID, you can read its live summary or save its verified
evidence ZIP:

```bash
docbank report show <report-id>
docbank report show <report-id> --json
docbank report download <report-id> --output recovered.zip
docbank report csv recovered.zip --output recovered.csv
```

`show` returns counts, coverage, and expiry. If a report is still waiting for
date review, it has no counts or download yet, and you can resolve its evidence
with `dates` and `revise`. The `download` command saves the existing ZIP
without creating a new report, taking another slot, or extending the expiry. It
accepts relative paths and refuses to replace an existing file unless you pass
`--overwrite`. It does not download CSV directly; extract the CSV offline from
the saved ZIP.

To list recorded runs along with their original requests, check the report
history:

```bash
docbank report history --offset 0 --limit 20
docbank report history --offset 0 --limit 20 --json
```

History covers the whole vault, including reports created in the browser. A
recorded entry does not guarantee that the report is still live or belongs to
the CLI. Both `show` and `download` require a live handle owned by the CLI's
API key, which CLI and MCP share, and neither command recreates an expired or
unavailable report from history.

History stores the latest 100 receipts. Offsets range from 0 to 100, and limits
range from 1 to 50 with a default of 20. In JSON output, you get the stored
`{items, total}` page, including full request selections. A page can return
fewer items than you asked for to stay within its byte limit. Advance your
offset by the number of returned items rather than by your requested limit.
Human-readable output prints the next offset whenever more receipts remain.

Once `create` or `revise` receives a valid summary, any later error keeps the
new report ID, and a revision error names the child report. While the handle is
still live, use `show` to inspect the result and `download` to retry delivery.
If the handle expires or disappears after a restart, retrying it cannot recover
the report, and you need to create a new one.

If delivery does not finish cleanly, check the destination path first.
Docbank may have already published the verified file before hitting a sync or
staging-cleanup error. Verify any existing ZIP before you decide to retry or
overwrite it. If printing the final status fails after a successful save, the
error tells you the file was saved.

Recovery depends on having a known ID. If a `create` or `revise` reply is lost
before the CLI receives a valid summary, the CLI cannot reliably identify the
result. History can help you investigate, though it cannot prove which call
created a given receipt, and repeating `create` or `revise` can consume another
slot.

## Release a report after review

When you no longer need a live report, free its slot:

```bash
docbank report release <report-id>
docbank report release <report-id> --json
```

Releasing a report discards that handle's packet and date-review evidence, even
if the report is still awaiting review, and history cannot reconstruct that
evidence. Your saved files, source documents, history receipts, and any already
published child reports stay intact, and each child keeps its original expiry.
Shared evidence remains in memory while another report or in-flight operation
uses it, so freeing a slot does not guarantee that all global build or memory
capacity becomes available.

If a download is still active, release returns `409 report_retained`. Wait for
the download to close and retry manually, as the command does not retry on its
own. Even running `download && release` can need a retry because the server
closes its reader after sending the final bytes.

If you get an uncertain reply, run `docbank report show <report-id>` to check
the state:

- A successful read means the handle is still live.
- `410 report_unavailable` means you no longer have a live handle for that ID,
  though it does not tell you which call removed it.
- `503 report_unavailable` means reporting itself is unavailable and says nothing
  about whether the release succeeded.

Calling release again on an absent handle returns `410`, not success. If
printing the result fails after a successful release, the error tells you the
report was released.

In JSON mode, a successful release returns
`{"report_id":"<report-id>","released":true}`. Invalid IDs or wrong argument
counts exit with code 2, and release errors exit with code 1. If you run a
development build against an older daemon that lacks this endpoint, restart the
daemon explicitly.

## Request and reviewed-date format

Export history and evidence packets store requests in version 1 format. Here
are the required fields and optional controls:

| Field | Meaning |
| --- | --- |
| `version` | Must be `1`. |
| `all_documents`, `collection_ids`, `selected_documents` | Choose exactly one scope: `all_documents: true`, a nonempty collection ID list, or the selected-document object below. Use `all_documents: false` for either list scope. |
| `profile` | Optional processing profile name. Omit it to search all searchable text, however many profiles are configured. Enter a configured name to use only that profile's text. A document can have several stored versions of its text, such as built-in extraction and OCR; the report [reads dates from one of them](#read-the-counts-and-coverage). A `text_coverage:` term measures one profile: with `profile` omitted, it uses the only configured profile, not counting photo or scanned PDF readers. If there is none, or more than one, the report returns `422 invalid_profile` until you name one. So if a photo reader and its scanned PDF reader are all you have, every export with a `text_coverage:` term must name a profile, including scripted runs and history reruns. The search list's **Text coverage** filter still picks the photo reader for you. |
| `timezone` | Required IANA timezone, such as `UTC` or `America/New_York`. `Local` is rejected. Cutoffs are literal calendar dates in this zone. Advanced [document date terms](searching.md#find-documents-by-their-own-date) use this zone unless a saved scope pinned its own, and skip sensitive dates. A date term needs `UTC` or a zone name containing `/`; `EST` returns `400 invalid_timezone`, while other terms still accept it. |
| `source_timezone` | Optional source timezone for timestamps that omit one. |
| `numeric_date_order` | Optional `MDY` or `DMY` interpretation of ambiguous numeric dates. Omit to leave ambiguity unresolved. |
| `coverage_mode` | `strict` (default) rejects incomplete search or family coverage in the date ranges. `available_only` retains the gaps in coverage totals. |
| `terms` | 1–128 rows. Each has a unique positive `number`, nonempty `expression` of at most 8,192 Unicode characters, `syntax` (`simple` or `advanced`), and `dates.start` / `dates.end` in `YYYY-MM-DD` form. |
| `date_choices` | Optional evidence-bound choices for captured documents. A reused history request omits these. |

When a source timezone repeats a wall-clock time, Docbank uses its first
occurrence; when a source timezone skips a time, Docbank uses the first real
instant after the gap. For example, `2026-09-06T00:30` in `America/Santiago`
resolves to 01:00 on September 6, not the previous evening. Date-only values
keep their written date, and a timestamp without a usable source timezone stays
unresolved unless a request or reviewed choice supplies one.

Reports group exact timestamps by calendar-day intervals. Even if the clock
rolls back across midnight after a new day starts, a timestamp in the repeated
stretch of the previous evening still belongs to the new reporting day.

To target specific documents, copy each current file's node ID, version ID, and
content hash from the workspace or API, and replace the example request's
all-document scope with a selection like this synthetic one:

```json
{
  "all_documents": false,
  "selected_documents": {
    "documents": [{
      "node_id": 42,
      "version_id": "20000000-0000-4000-8000-000000000002",
      "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    }]
  }
}
```

A selection needs from 1 to 50,000 distinct positive node IDs, canonical
lowercase UUIDv4 version IDs, and 64-character lowercase hexadecimal hashes,
and the entire request must fit within 8 MiB. Historical versions and selected
pages are not supported. Omitting `selected_documents` or setting it to `null`
means no selected scope, while an object with a missing, `null`, or empty
`documents` list is invalid.

Wrong JSON types or missing required fields return the API's ordinary schema
errors. The application errors below apply after HTTP schema validation:

- Malformed or mixed scopes, duplicate nodes, invalid identity values, or a
  mismatched hash for a current version return `422 invalid_report_request`.
- Missing, trashed, or replaced versions return `409 report_selection_changed`
  without listing the conflicting members. Even a new version with identical
  bytes counts as a conflict.
- Selecting more than 50,000 identities returns `413 report_limit`, while
  exceeding the 50,000-collection limit returns `422`.

Each date choice references the `document` fields `node_id`, `version_id`, and
`sha256`, along with the `candidate_id` and `evidence_sha256` from the date
page. Copy `document` from the chosen candidate. It can refer to a different
file in the same record than the one shown on the review row. Include a nonempty `reason` of at most 4,096 bytes and choose one
action:

| Action | Additional fields |
| --- | --- |
| `select` | Select the source date as given. Omit all `reviewed_*` fields. |
| `interpret` | Supply `reviewed_date` and `reviewed_timezone`. Only ambiguous numeric dates and timestamps without a timezone can be interpreted. The date must agree with the source tokens. An unclassified candidate also needs `reviewed_role`. |
| `reclassify` | Supply `reviewed_role` without replacing the date or timezone. |

Allowed values for `reviewed_role` are `document_date`, `created`, `authored`,
`sent`, `captured`, `signed`, `effective`, and `expiry`. Each revision gets a
new export ID while keeping the original observation, expiry, and its parent's
reviewed choices. You only need to submit the documents whose choices you want
to add or replace.

## Read the counts and coverage

CSV rows stay in the same order as your request, and every count measures
distinct current document identities rather than individual text matches. The
first three columns are **Term #**, **Terms**, and **Date Range**, and the
remaining columns report:

| Column | Meaning |
| --- | --- |
| Hits | Documents that match this term and fall within its date range. |
| Hits Plus Family | Date-eligible documents in a family with a hit for this term. |
| Unique Hits | Hits for this term that are not hits for another row. |
| Unique Families | Date-eligible documents in matching families with no competing row hits among those eligible members. The web app labels this count **Documents in unique families**. The CSV keeps the heading **Unique Families**. |
| Unique Hits Plus Family | Date-eligible documents in a family containing a unique hit for this term. |

For a completed production import, each load file record counts once. A match
in the native file, supplied text, or a page image counts for that record.
Docbank evaluates the whole expression against each file. For example,
`alpha NOT beta` matches if one file contains alpha without beta, even if
another contains beta. Without a named profile, a file's own texts count
together, such as a PDF's typed text and its OCR text. The sender's supplied
text is tested on its own: `alpha AND beta` doesn't match when alpha is only in
the file's own text and beta only in the supplied text. File names, tags, and
other file details count with both. Advanced search combines all of a file's
texts, so it can list different files. A file edited after import counts
separately.
With **Selected documents**, each file you pick counts separately.
Each import counts separately: if you import the same production twice, each of
its records counts twice.

Email attachments form families, as do selected files from the same record. In
an imported production, a `PARENT` or `PARENTID` column links a record to its
parent. Family ID and attachment ID columns are ignored unless a mapping file
passed to [`docbank package preflight --map`](../cli-reference.md#docbank-package)
names them. The web app's **Import load files** takes no mapping file.

A mapping file replaces the recognized column names, so list every column you
need. This one links records that share a `FAMILYID` and reads `DATESENT`:

```json
{"contract": "loadfile-mapping/v1", "columns": [
  {"source": "DOCID", "canonical": "loadfile.document.id"},
  {"source": "NATIVE", "canonical": "loadfile.file.native"},
  {"source": "FAMILYID", "canonical": "loadfile.family.id"},
  {"source": "DATESENT", "canonical": "loadfile.date.sent"}
]}
```

Family expansion stays within your selected source scope and each row's date
range. If all files of a record are trashed or replaced, the other records in
its family stay together with incomplete coverage.

The ZIP includes every relationship group connected to your selected documents.
When needed to preserve grouping, it also includes connected documents outside
the selected scope. For example, an unselected attachment can link two selected
parents; it appears in the ZIP as a relationship reference, without member
rows, text bindings, or date evidence. Unrelated relationship groups and their
warnings are left out, and documents outside the selected scope never
contribute to counts.

In `families.jsonl`, `"shared_family": true` means the two documents are in one
family and neither is the other's parent, despite the `parent` and `child` field
names. Docbank versions without this field reject a ZIP that contains it.

A trashed attachment cannot connect a family in a fresh report, and its
published parent has incomplete family coverage. If both the parent and
attachment versions are still current, restoring the attachment from trash
restores that link for future reports. Backup and restore preserve published
relationships and trash state, while an already captured report keeps its
original family evidence.

Without a named profile, a term can match any stored version of a document's
text, but Docbank reads text dates from only one: the plain text if the document
has it, otherwise the largest version within 16 MiB. A date that appears only in
another version is not considered. If no version fits, terms still match the
document, but the report lists its text as missing and dates it from other
evidence. With a named profile, such a document stops the report.

Docbank uses an email's sent date or a photo's capture date first. For imported
records, it then tries the load file's document, sent, received, and created
dates, in that order. It reads these only from columns a mapping file
names, such as `loadfile.date.sent`, so web imports have no load file dates.
Docbank ignores sensitive columns and separate time columns.
If a load file date includes a time but no zone and you haven’t set a source
timezone, Docbank skips it and uses the next usable date. It does the same
without warning for an unrecognized zone such as `America/New_Yrok` or
the machine-dependent zone `Local`. Load file dates
take priority over file creation dates, dates in the text,
and import or vault dates. Conflicting dates of equal priority in one file
require review. If equally ranked dates differ across files in one record,
Docbank uses the representative file’s date without review. It prefers a
native file, then the main file, then the first captured file. Docbank keeps signed, effective, and expiry dates for review
instead of automatically treating them as creation dates, and it never silently turns coarse
or unusable dates into precise ones.
Date review lists each record once, with the dates from all its files. Selected
documents are reviewed file by file.

A calendar file is dated by the start of one event: the first one with a known
time zone, or else the first with a date and no time. A time without a zone
needs the report's source timezone. The other events stay available in date
review.

In document text, Docbank reads dates such as `2024-03-03`, `March 3, 2024`,
`3 March 2024`, and `3rd Mar. 2024`. A numeric date such as `3/4/2024` needs
review unless you set `numeric_date_order`.

Docbank keeps up to 256 dates per file. It keeps metadata and labeled dates
first, even if a line like `Document dated 2024-03-03` comes at the end of a
long bank statement. Docbank leaves out excess unlabeled dates. It can omit
all unlabeled dates written like `3 March 2024`, `March 3rd, 2024`, or
`Mar. 3, 2024` even when some would fit. You can't select omitted dates in
date review. If metadata and labeled dates alone exceed
256, the [search report](https://github.com/kenn-io/docbank/pull/399) stops
and identifies the file.

Reports ignore file modification dates. When an import or recorded date puts
matching documents outside a term's date range, the CLI and web app show a
warning with how many weren't counted. Each document counts once, even if it
missed several ranges or was counted for another term. The ZIP's manifest
includes this warning.

The coverage summary reports scoped documents, searchable documents, missing
text, incomplete families, and fallback dates for each row as well as across
the union of all date ranges. Incomplete-family coverage counts selected,
date-eligible documents rather than distinct family groups. In `available_only`
mode, documents without a usable selected date can be omitted from coverage
while staying in the packet as members. **Selected documents (N)** shows your
input population, while `scoped` counts only documents that have a usable date
inside at least one term's date range. Missing evidence does not prove that a
document lacks relevant content. Keep the coverage receipt alongside the CSV
when you share counts.

## Evidence and retention limits

Each ZIP uses the format marker `search-export-v1` and contains five fixed
entries: `hits.csv`, `manifest.json`, `members.jsonl`, `families.jsonl`, and
`dates.jsonl`. The manifest records file sizes and SHA-256 digests, and
verification also checks date selections, hit bits, counts, and coverage against the
packet's evidence. For a selected-document scope, the packet members must match
your requested identities exactly; any omitted, extra, duplicate, or
substituted member fails verification. Because the packet includes document
identities and date quotes, review it before sharing it.

Passing offline verification means the packet is **internally consistent**, not
**source verified**. A packet cannot prove that its source vault or original
documents were authentic, and it neither includes complete source text nor
reruns searches against the originals.

Live export handles and date pages expire 30 minutes after observation and are
lost if the daemon restarts. Handles are tied to the API or browser session
that created them, and ending a browser session invalidates its handles.
Download the ZIP before it expires. CLI and MCP share eight live report slots,
and each revision uses another slot. Every descendant expires 30 minutes after
the original observation. Downloading a ZIP does not free its slot. CLI and MCP
clients can release handles they no longer need, while browser sessions cannot.

History receipts survive backup and restore, though neither history nor a
backup of history restores live artifacts or date-review pages. Replacing,
trashing, or pruning source documents does not invalidate an already captured
report or extend its lifetime, and history stays readable after source deletion
and restore. To rerun a saved selection, its versions must be live and current
again.

After restoring a vault, configure the same portable processing profile before
you rerun saved requests that name one. The
[backup](backup.md#where-does-restored-content-go) excludes `config.toml`, and
you should preserve the restored target's storage settings when adding the
profile. History does not keep date choices, so a fresh report can require date
review again.

Large selections add up in stored history: 100 requests near the 8 MiB ceiling
can reach almost 800 MiB of request JSON, which metadata export also carries.
History pages stop at 16 MiB, and automated callers must advance their offset
by the number of returned items, which can be smaller than the requested limit.

Each export build has a 60-second deadline and shares a 1 GiB accounted memory
budget with other cached exports. At most two builds run at once, with up to 64
cached or pending exports globally and eight per owner. Individual builds are
bounded to:

- 50,000 documents
- 100,000 family relations
- 256 date candidates per file
- 16 MiB of inspected text per document and 512 MiB of inspected text overall
- 512 MiB for the final ZIP

If a file's metadata and labeled dates alone exceed 256, Docbank returns a
resource-limit error naming the file. Excess unlabeled dates are left out
of date review. If your vault exceeds a build limit, narrow the source scope.

Downloads of completed CSV and ZIP files are exempt from the server's 60-second
request timeout, though canceling from the client still stops the transfer.

Local MCP clients can select current documents, review frozen dates, and save
the same verified ZIP with `docbank mcp --allow-report-writes`. See the
[MCP report workflow](mcp.md#frozen-search-reports) for discovery, message
limits, and shared handle capacity. Date pages return a continuation cursor
whenever the next complete evidence item cannot fit, and quotes are never
truncated. HTTP clients can request smaller pages with `max_bytes`.

For endpoints, authentication, paging, and error details, see the
[HTTP contract](../architecture/http-api.md#search-exports).
