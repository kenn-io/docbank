---
title: Permanent audited history
description: Keep every version and recorded change under a directory permanently, after reviewing what the scope covers.
---

# Permanent audited history

Enable permanent audit on a directory when you need to keep its versions and
recorded changes indefinitely. The selected directory and its protected members
form an *audit scope*. Enabling a scope is irreversible, and Docbank has no
`audit disable` command.

Once you enable a scope:

- Docbank protects every node and retained content version in the reviewed scope.
- New children inherit protection.
- Moving or trashing a protected node does not remove protection.
- Docbank appends supported content, tree, provenance, and tag changes to a
  history designed to expose tampering.
- Ordinary version pruning and permanent trash deletion cannot erase protected
  records or versions.

An unaudited file also keeps all versions by default, though you can release
old versions with `versions prune`. An audited version keeps its content
reachable permanently, so garbage collection cannot remove that content.

!!! warning "First enrollment retains metadata from the whole vault"
    The first scope also permanently retains a snapshot of vault-wide metadata:
    node names and folder structure, tags, assignments, ingests, provenance,
    photo decisions, captions, creators, and copyrights.
    This includes records outside the chosen directory. Those other documents
    do not become scope members and their content versions are not protected,
    but their enrollment-time metadata remains in the audit evidence.

!!! warning "The rest of the vault can no longer be changed"
    After you enable the first scope, documents outside an audited folder can't
    be added, changed, moved or removed, and this cannot be undone. Adding to a
    folder outside a scope fails, including the default `/inbox`, and so does
    creating a new top-level folder. To keep changing another existing folder,
    enable audit for it too, which protects it permanently.

!!! warning "Photos can no longer take new pictures"
    After you enable the first scope, Photos can't take new pictures anywhere in
    the vault, including inside audited folders, and this cannot be undone.
    `docbank photos import` and **Add photos** fail for every destination. You
    can still add a picture to an audited folder with `docbank document add`,
    but it never appears in Photos.

!!! warning "Other actions that stop working everywhere"
    After you enable the first scope, these actions fail anywhere in the vault,
    including inside audited folders, and this cannot be undone:

    - **Documents:** set replacement links or effective dates, empty trash with
      `trash empty --run`, or prune versions with `versions prune --run`.
    - **Bates numbering:** create a numbering namespace, reserve numbers and the
      collection snapshot they apply to, or produce numbered PDFs, including
      from a redaction review.
    - **Packages and collections:** import a package, assign or resolve a
      package's custodians, add a label during an import, or change a
      collection's label.
    - **Recordings and media:** add a recording with `docbank media submit`,
      retry its processing, import a transcript, caption, or media file for it,
      declare or revoke where it was used, or grant or revoke permission to
      download one.
    - **Albums:** create, rename, star, duplicate, or delete an album, choose
      its cover, or add and remove photos.
    - **Hidden photos:** hide or unhide a photo, or set, change, or remove the
      Hidden passcode. Photos that are already hidden stay hidden, and your
      current passcode still opens **Hidden**. If you forget the passcode, you
      can't reset it or open **Hidden** again.
    - **People:** create, rename, merge, split, or retire a person, draw, name,
      or remove a face, or mark a person in a photo. Automatic face detection and
      face suggestions also stop.
    - **Photo files:** add an existing file to Photos, exclude a photo or add an
      excluded one back, choose which of its files to show, change whether the
      vault shows RAW or image files first, attach or detach a file, or create
      writable copies.
    - **Saved searches:** save, change, or delete a search, including a Smart
      set, or freeze a Smart set's results. Existing ones still open in the web
      app, but API and agent requests to run or export them fail.

    You can still browse albums and people. Inside audited folders, you can
    still tag, rate, flag, label, caption, and rotate photos, pick frames from a
    burst, and move photos to trash. Finish any work listed above before you
    enable audit.

For the evidence format, see
[Audited history](../architecture/audited-history.md). For verification limits,
see [Integrity and trust](../architecture/integrity.md).

![The Docbank web application showing independently verified permanent audit evidence for a synthetic vault.](https://docbank.ai/assets/generated/web-audit-evidence.png)

## Review before enabling

Remove replacement links and clear effective windows before enabling audit.
Both operations accept trashed files by ID. See
[Document validity](organizing.md#document-validity).

Preview the scope first. This command does not change the vault:

```bash
docbank audit enable /taxes
```

The preview reports:

- the stable target node and proposed scope identities;
- directories, files, and existing versions that become protected;
- logical and unique blob bytes retained by those versions;
- unresolved retained trash origins, if any;
- the vault-wide topology and attached metadata, including records outside the
  selected scope, that are permanently retained as audit evidence;
- the baseline digest and exact projected JSONL audit growth; and
- a one-use token with a ten-minute expiration.

The vault-wide evidence counts matter even when `/taxes` is a small subtree.
The vault-wide allocation history records the surrounding folder structure and
metadata needed to check identities and detect a rollback. It does not enroll
unrelated documents, but its initial metadata snapshot is permanent.

Read the preview before you run the command it prints:

```bash
docbank audit enable \
  --run \
  --token <preview-token> \
  --acknowledge-permanent-retention
```

The daemon recomputes the complete enrollment while holding the mutation gate.
If any document, path, version, tag, provenance fact, or allocator state
changed after the preview, execution returns `audit_preview_stale` and changes
nothing. Run the preview again rather than retrying the old token. Each token
is consumed by one execution attempt and disappears when the daemon restarts.

For automation, add `--json`. You can also preview by stable directory selector
instead of path (the older `--node-id` form remains available):

```bash
docbank audit enable id:42 --json
```

## Inspect protection

Vault-wide status identifies the audit history, selected directories, and
protected member counts, along with each scope's baseline (the snapshot
recorded at enrollment) and chain head (the hash of its latest history entry):

```bash
docbank audit status
docbank audit status --json
```

To check whether a specific document is protected, supply its live path or
stable node ID:

```bash
docbank audit status /taxes/2026/return.pdf
docbank audit status id:57 --json
```

An empty timeline does not prove that a node is protected. Check `audit status`
and require `protected: true` along with its scope and baseline identities.

## Read a node's history

Read the recorded changes for a protected document or directory using its live
path:

```bash
docbank audit history /taxes/2026/return.pdf
docbank audit history /taxes/2026/return.pdf --json
```

If a document has moved or is in trash, use its stable node ID instead:

```bash
docbank audit history id:57
```

Events appear newest first. Each event records its event ID, operation ID,
scope, time, origin, and node revisions before and after the change. Other
fields depend on the event:

- Path events record old and new paths and their `live` or `trash` state.
- Trash paths use `@trash/known/...` or `@trash/unknown/...`, separate from
  live vault paths.
- Content events record prior and resulting version IDs.
- Tag and provenance events record the attached metadata's stable ID and
  complete before-and-after state.
- Photo edits and undo show authored values and confirmed field names before
  and after, including confirmation of an empty caption.

Human output summarizes these changes, while JSON returns all event fields with
their defined types.

The default page contains at most 50 events. To continue an older timeline, pass
the opaque cursor printed by human output or returned as `next_cursor` in JSON:

```bash
docbank audit history --node-id 57 --limit 50 --cursor <next-cursor> --json
```

The cursor is bound to the stable node and does not shift when newer events are
recorded. Do not parse or construct it. Passing a cursor from another node
returns `invalid_audit_cursor`, and querying a node outside every audit scope
returns `audit_not_enrolled`.

A protected node adopted during first enrollment may have no node-specific
events until its first later change. That empty timeline does not weaken its
baseline protection. Use `audit status` to check membership.

## Read a scope's history

To read recorded changes across all protected members of a scope, pass its
stable scope ID from `audit status`:

```bash
docbank audit history --scope <scope-id>
docbank audit history --scope <scope-id> --limit 100 --json
```

Scope history shows changes across all members without requiring a separate
request for each document. Each event includes its stable node ID, which human
output prints as a copyable `id:N` selector. The response also includes the
scope target, baseline, member count, entry count, and current chain head.
These identify the scope and history being read.

Pagination uses the same newest-first ordering as node history. A scope cursor
is opaque, bound to that scope ID, and stays stable when later events are
appended. Reusing it with another scope returns `invalid_audit_cursor`.

## Verify the permanent evidence

Run `audit verify` to check permanent history and protected content. Save its
JSON report outside the vault when you need a reference for later checks:

```bash
docbank audit verify
docbank audit verify --json
docbank audit verify --json > audit-evidence.json
docbank audit verify --expected audit-evidence.json
```

The verifier replays recorded history and compares the result with current
nodes, versions, memberships, folder structure, tags, and provenance. It then
reads each unique blob retained by protected history and recomputes its SHA-256
hash. If any protected content is missing, corrupt, or unreadable, the command
fails.

The successful JSON report includes an `evidence` object containing:

- Stable vault and allocation-lineage IDs, which identify this vault and its
  allocation history.
- The allocation entry count and latest entry hash.
- The operation high-water mark, which records how far operations have advanced.
- Each scope's entry count and latest entry hash.

When you pass this report with `--expected`, verification checks that the
recorded history remains intact within the current history. The vault and
allocation-lineage IDs must match, and each saved allocation or scope head must
still exist at its recorded entry count.

Unchanged chains and chains with valid later operations both pass. A missing,
shorter, or divergent chain fails with a structured evidence problem, while the
report still includes current metadata and protected-content results.

`--expected` reads a successful active `audit verify --json` report, not an
unverified hand-written head. Keep that report outside the vault and retain the
corresponding verified backups. The proof cannot detect an attacker who can
replace both the vault and your separately recorded evidence. Your external
copy is the trust anchor.

`docbank audit verify` hashes protected content only. `docbank vault verify` is
the broader whole-vault check. It runs the same metadata and audit replay, then
hashes every cataloged blob, including content outside audit membership.

## What remains usable

Protected documents remain working documents. Docbank records direct creation
and filesystem ingest, verified content replacement and reversion, in-scope
moves and renames, reversible trash and restore, and tag creation, assignment,
rename, and deletion. These operations commit their metadata and history
together, and a history failure rolls the visible change back.

`document remove` remains a soft delete. The protected node stays in
recoverable trash and can be restored. Physical pack and repack maintenance also
remains available because it changes representation without removing logical
authority, and GC can remove only blobs that no content version retains.

Docbank currently refuses `trash empty --run` and `versions prune --run` once
audit records exist, though their dry runs still work for inspecting impact.
There is no command for destroying audit records, even as an exception.

## Multiple protected directories

Run the same preview-first command for each unrelated directory whose history
must become permanent:

```bash
docbank audit enable /taxes
docbank audit enable --run --token <preview-token> --acknowledge-permanent-retention
docbank audit enable /contracts
docbank audit enable --run --token <preview-token> --acknowledge-permanent-retention
```

The first scope creates the vault-wide starting record, called the genesis, and
the allocation history. Later disjoint scopes reuse those records and start
their own history chains, adding only the selected directory and its live or
retained-trash descendants. The preview tells you that it is reusing the
genesis and reports the exact added JSONL size.

Scopes cannot overlap or nest. Docbank rejects a target when any node in its
live or retained-trash subtree is already permanently protected. It also
rejects moves between scopes and other operations that require one transaction
to rewrite multiple scope histories, except the shared tag changes described
below. A vault accepts at most 1,000 permanent scopes so one evidence report
can include every scope. Status, history, verification, JSONL export/import,
incremental backup, and restore preserve every scope.

A tag may be assigned to documents in several protected scopes. Renaming or
deleting that shared tag runs as one atomic audited operation. Every assigned
protected node receives the definition event, deletion also records each
assignment tombstone, and every affected scope chain advances. Either all of
those changes commit or none do. The usual tag revision checks still apply, so
a stale rename or deletion cannot overwrite a newer assignment set.

## Current limits

Scopes cannot overlap or nest, and there is no command to disable a scope or
erase its protected history. Documents outside every scope can't be added,
changed, moved or removed. Photos can't take new pictures anywhere in the
vault, and Bates numbering, package imports, recordings, albums, hidden photos,
people, saved searches, and the other actions listed near the top of this page
stop working, including inside a scope. The vault-wide execution restrictions on
`trash empty` and `versions prune` apply once audit records exist, including
outside a selected scope.
