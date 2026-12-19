---
type: Explanation
title: Audited history
description: The permanent, tamper-evident history model for protected directory scopes, content versions, backup, agents, and future interactive clients.
generated: { by: github-copilot/gemini-4-neon, at: "2026-11-23T18:45:04Z" }
---

# Audited history

Audited history permanently retains a selected directory's document history.
When you enroll a directory, Docbank captures the records it still holds and
protects subsequent changes. It cannot recover records deleted before
enrollment.

This page defines the audit design and its normative record contracts. If you
want to preview and enable protection, start with
[Permanent audited history](../usage/audited-history.md). The implementation
boundary below separates current behavior from the wider design described on
this page.

| Reader question | Read |
| --- | --- |
| What is protected, including moved files and trash? | [Scope identity and membership](#scope-identity-and-sticky-membership) |
| Which changes become evidence? | [What becomes history](#what-becomes-history) |
| What does verification prove? | [Tamper evidence and its limits](#tamper-evidence-and-the-guarantee-boundary) |
| Which deletion and maintenance operations remain possible? | [Deletion and maintenance](#deletion-and-storage-maintenance) |
| What must a backup or restore preserve? | [JSONL, backup, and restore](#jsonl-backup-and-restore) |

!!! info "Current implementation boundary"
    Docbank currently provides:

    - Permanent enrollment of disjoint scopes and sticky membership.
    - Mutation and allocation chains for the supported changes described below.
    - JSONL backup and restore of audit authority.
    - Status inspection, bounded per-node history, and scope-wide browsing.
    - Independent verification of audit history and every protected blob.
      Verification returns stable terminal evidence and can prove that supplied
      external evidence is an exact prefix of current allocation and scope chains.
    - Atomic updates to every affected disjoint scope when a shared tag
      definition is renamed or deleted.
    - Read-only protection status, node history, and independent verification
      evidence in the web application, and node history in the TUI.

    XMP sync can write a new version of an existing sidecar when both the photo
    and sidecar belong to the active audit scope, while audit authority blocks
    creating a new sidecar attachment.

    Overlapping scopes and cross-scope topology changes remain planned. Use
    [Permanent audited history](../usage/audited-history.md) for the current
    operator workflow.

Full audit is an opt-in promise for records whose history matters more than easy
reclamation, such as tax documents, contracts, regulated work, or an external
application's archival collection. The enrollment baseline adopts
every current node and every content version Docbank still retains. From that
point on, Docbank records every authoritative change and content version. A
change is authoritative when it alters the vault's own records (nodes, content
versions, tags, and provenance) rather than derived data such as a search
index. Ordinary commands cannot prune, empty, garbage-collect, or erase that
protected history. Enrollment also cannot reconstruct changes or versions that
were already discarded before the baseline.

Enrollment is **permanent in v1**. Membership is additive-only, there is no
`audit disable`, and no ordinary command destroys audited history. Enabling a
scope is irreversible, which means every protected version's bytes remain
reachable forever. Because enabling a scope cannot be reversed, every enablement
flow requires two separate steps and never enables a scope as a side effect.

This guarantee is stronger than an ordinary version-retention policy. Ordinary
policy may eventually keep the newest *N* versions or discard old ones after a
chosen age, whereas full audit never applies those limits.

## Scope identity and sticky membership

An **audit scope** is the permanent protection attached to one directory's
stable node ID. If you rename or move that directory, the scope moves with it.
**Sticky membership** means a node stays protected after it joins a scope, even
if its path changes later.

A **baseline** is the immutable snapshot captured when nodes join a scope. A
**scope chain** is the ordered, hash-linked record of later changes. The
**allocation lineage** is a second, vault-wide chain: once the first scope
exists, every authoritative operation appends one entry to it, audited or not.
Enabling a scope runs as a daemon job behind the single-writer mutation gate
and records all of the following atomically:

- The scope and its initial chain state.
- One shared baseline batch containing the directory, every live descendant,
  every discoverable pre-enrollment trash root whose recorded origin ancestry
  reaches that directory, and all descendants of those trash roots.
- Every content version Docbank still retains for those nodes.
- Every authoritative attachment for those nodes: tag assignments with their
  stable tag definitions, plus provenance records with their referenced ingest
  records.
- Explicit membership for every node in that batch.

V1 scopes have no separate mutable display name. Their user-visible identity is
the target directory's current path, together with the stable scope UUID and
target node ID. A moved or renamed target therefore has no second label to
reconcile. CLI, agent, TUI, web, JSONL, pending recovery, and
backup interfaces all use that same identity. Adding aliases later would require
a portable schema and an audited transition rather than an unbound UI field.

The baseline batch is an immutable canonical snapshot, not an implementation
scan. Its digest covers the scope and target IDs, every adopted node and
membership, their enrollment-time state and immutable trash-origin state, and
every complete content-version record and authoritative attachment retained at
enrollment. Attached records use canonical stable-ID and field ordering, so tag
definitions, assignments, provenance, and referenced ingest facts produce the
same digest on every platform. The first scope-chain entry commits that digest.
Later mutations append events and never rewrite the frozen batch records.

For every adopted node, the batch's `member_state` records the post-operation
node revision and current content-version ID. Directories use an absent version.
A file's current ID must resolve to exactly one version in that same batch,
while every other retained version is historical. Replay re-derives state by
applying the recorded history in order. It initializes the scope's
member-authority projection from these records rather than guessing the head
from version timestamps or introducing revisions.

The batch also captures the minimal **path-topology projection** needed to
derive every adopted member's canonical path at that boundary. It holds a
deduplicated, canonically ordered topology record for each member and every
ancestor on its live or immutable trash-origin spine: stable node ID, parent ID,
name, immutable file/directory kind, canonical creation/modification/trash
timestamps, and live, trash, or tombstone state. A tombstone is the record left
for a permanently deleted node. A fully known spine ends at the vault root. A
mixed spine follows every known edge until the unknown-origin anchor defined
below and ends at that domain-separated sentinel. These witness records
participate in the batch digest. Witnessing an unaudited ancestor does not
enroll it, protect its content, or give it history of its own. It preserves only
the historical topology on which an audited member's path depends.

Baseline cardinality is **one shared baseline batch per
`(scope_id, enrollment_target_node_id, operation_id)`**, not one baseline per
member. Initial scope enablement creates exactly one batch whose target is the
scope directory. A later operation creates one batch for each scope and
top-level subtree target that gains members. Because of this, overlapping scopes
get separate batches even for the same target. If one operation names
overlapping targets within a scope, it first normalizes them to minimal
non-overlapping roots, folding any redundant descendant target into its nearest
selected ancestor.

Each batch contains the canonically sorted set of nodes newly acquiring that
scope, along with the complete post-operation version, trash-origin, and
authoritative attachment closure adopted for those nodes. Every new membership
stores one immutable reference to that shared batch. A node already in the scope
is not included or re-baselined; it receives the ordinary transition event
instead. No membership can appear in two batches for the same scope and
operation.

Every baseline binding produces exactly one enrollment event, never one event
per adopted member. Its `node_id` and `target_node_id` both equal the batch's
enrollment target, and its `baseline_digest` equals that binding's digest. The
kind is `audit_enroll` when the operation creates the scope and `audit_inherit`
when it adds a batch to an existing scope. A newly created target therefore gets
one `audit_inherit` event per inherited-scope batch in addition to its
baseline-bound `node_create` and optional `content_create` events. Its other
adopted members get no separate inheritance events. Before assigning event
ordinals, import derives this one-to-one event set from the sorted bindings and
pre-operation scope set, and rejects any missing, extra, or mismatched event.

Attachment values and references always come from the complete
**post-operation** projection. The pre-operation membership projection decides
only whether a node was already protected and how newly acquired memberships
are partitioned into batches. Batches already assembled in the same operation
never influence either decision. Each batch independently includes the complete
post-operation tag definition and ingest/provenance record snapshot referenced
by its newly adopted members, even when another batch in that operation includes
the same stable record. Replay deduplicates identical stable identities and
rejects differing copies. Because each batch is self-contained, batch
construction order cannot change a digest or decide which batch owns shared
metadata.

Every vault, content version, tag, and ingest receives its stable identity when
created under the metadata-v1 model described in
[Editing and versions](editing-and-versions.md). Baseline and mutation hashes
include the vault ID for domain separation, and deterministic JSONL and backup
manifests preserve it. A restored copy remains recognizably the same logical
vault even when published at another filesystem location.

Because trash is detached from the live tree, current parentage alone is not
enough. The first audit genesis and each later trash transition may seed an
origin edge from the then-available `trash_parent`, but the replayed vault-wide
last-known origin graph is authoritative for every post-activation enrollment.
Closure follows that graph, including through another trash root adopted by the
same baseline batch. If a known chain reaches an unknown-origin trash root, it
joins that root's unresolved component rather than being discarded or guessed.
Root enrollment adopts the component as one complete closure. A later locator
clear cannot remove an edge, and adoption freezes the applicable coordinates as
immutable audit origin records. This closes the escape where a file is trashed
right before its directory is enrolled and then emptied. If earlier permanent
deletion already erased the origin ancestry, Docbank cannot infer that the
remaining trash once belonged to the scope. In that case, the preview reports
the unresolved trash root without claiming it as a member.

The vault root is the exception because every node in the vault necessarily
originated beneath it. Enrolling the root adopts every detached trash root,
descendant, and retained version even when its recorded origin ancestry is
missing. As a result, root enrollment leaves no unresolved trash eligible for
later emptying.

An adopted legacy trash root with lost ancestry receives one canonical
**unknown-origin** record. Its nested audit record has kind `unknown_origin`,
the trash root's stable node ID, an absent parent, and an optional retained
origin-name byte string. Docbank never replaces it with a guessed parent. Replay
gives it the non-resolving canonical history path `@trash/unknown/<node-id>` and
appends descendant names beneath that path. A known-origin trash root whose
last-known ancestry ends at this unknown root appends each intervening immutable
known-origin name beneath the same anchor before its own descendants. User
interfaces may show the retained origin name as a label, but must not present it
as a recovered location. Restore places it at `/` using the retained name, or
deterministic `restored-<node-id>` when no name survived, subject to the
ordinary sibling-collision rules. JSONL preserves this record verbatim. Because
non-root enrollment cannot infer membership from an unknown origin, the unknown
root and every known-origin root whose ancestry ends there remain unresolved in
its preview unless the known prefix reaches the selected subtree before that
sentinel. Root enrollment adopts the complete mixed closure under this
representation.

Once a node is audited, its trash event also persists immutable audit origin
metadata independent of the operational `trash_parent` foreign key: normally a
known parent ID and name, or the unknown-origin record for adopted legacy trash.
Node IDs are never reused. `trash_parent` is a non-authoritative, repairable
locator, excluded from canonical event/baseline hashes, final state
reconciliation, and audit mutation validation. For a known origin, a non-null
locator must resolve to the immutable origin ID, and null is valid after that
parent disappears. Deleting an unaudited origin directory may therefore clear
the locator without rewriting the protected origin coordinates, baseline digest,
or chain. Restore tries a known immutable parent ID and falls back to `/` when
that node does not resolve to a live directory, including when it is missing,
trashed, or no longer a directory. History still shows the original intended
location. Unknown origins follow the behavior described above.

Audit policy is vault metadata, not `config.toml`. Because it lives in the
vault, it participates in the same transactional authority, JSONL export,
backup, and restore as the documents it protects.

Because enrollment is irreversible, every enablement interface (CLI, API clients
and agents, TUI, and web) requires two steps:

1. **Preview.** The daemon returns the baseline inventory, storage impact,
   unresolved trash origins, and the **vault-wide metadata-retention
   disclosure** described below. It also issues a short-lived token bound to
   the scope ID, baseline digest, and vault identity. On first activation, the
   token also binds the topology- and attached-metadata-genesis digests
   behind the disclosure.
2. **Enable.** You supply that token and explicitly acknowledge both the scope
   promise and the vault-wide disclosure. The daemon rejects an expired token,
   a token for another scope, or a changed baseline or genesis projection.

Calling execution directly cannot bypass review. Client availability remains
subject to the implementation boundary at the top of this page.

Preview tokens are one-use and held by the issuing daemon. Execution recomputes
the complete baseline and allocation-genesis digests. Any intervening
authoritative mutation, successful enablement, or pre-activation change to a
genesis input therefore makes the reviewed plan stale. Genesis inputs include
repairable trash locators: although a later locator clear is non-authoritative,
before genesis it can change the origin edge or unknown-origin record retained
permanently. This design favors a simple, exact review boundary over concurrent
enablement. If concurrent executions arrive, only the first matching token can
commit. Expiration or daemon restart discards tokens without changing the vault,
and the client must preview again after `audit_preview_stale`.

The wire token is the unpadded base64url encoding of a cryptographically random
32-byte secret. The daemon retains only its SHA-256 digest, mapped to the
opaque enrollment plan and expiration. Token validation decodes and hashes the
secret, then atomically removes the matching plan before execution. Neither the
raw secret nor its daemon-local plan enters JSONL or a backup.

For first activation, preview preallocates the random operation and lineage IDs,
operation sequence, event timestamp, and other non-derivable inputs used by its
baseline digest. It constructs the complete genesis projections, computes their
registered digests, and keeps those inputs in the server-side token state.
Docbank derives the displayed retention counts and exact projected JSONL audit
growth deterministically from those projections. Execution recomputes the
baseline, genesis digests, and disclosure under the mutation gate before
accepting the token. If the token expires before execution, Docbank discards
the unused identities. Accepted execution uses those values in the single
SQLite enrollment transaction and discards ephemeral token state only after
commit or rollback.

Membership is **sticky**. If you move a member outside the directory, it stays
audited. Otherwise, moving a file out, deleting it, and moving it back would
create a purge escape. Moving or restoring a file or subtree into an audited
directory enrolls it with one shared baseline batch per newly acquired scope in
the same transaction as that move or restore. Each batch applies the same
origin-ancestry closure as initial enrollment: it adopts the live subtree, all
still-retained versions, and every detached trash root whose recorded origin
ancestry reaches the newly enrolled subtree, along with those roots'
descendants, versions, and authoritative attachments not already protected in
that scope's pre-operation state. Each batch's enrollment binding commits its
canonical digest. New children inherit every audit scope that protects their
parent, including children created beneath a sticky member directory after it
has moved outside the scope's current path. The protected directory keeps
carrying the promise. Nested and overlapping scopes are
allowed, and membership is additive rather than replacing an earlier promise.

An inherited baseline batch is the canonical **post-operation** snapshot. For a
scope that already protected a node before the operation, replay applies the
normal pre-state-to-post-state mutation event. For a scope an existing node
joins because of that same move or restore, replay installs the post-operation
batch without also applying the triggering transition. The enrollment record
retains the operation identity and cause, while protection begins at that
post-state boundary. If a node was already in one scope and joins another, the
first scope receives the transition while the new scope receives only its shared
batch.

Creation is the exception because the creation itself is part of the promised
history. A node created beneath an audited parent emits `node_create` for every
inherited scope, and a file also emits `content_create`. Docbank commits those
**baseline-bound creation events** alongside the shared post-operation batch.
Replay validates their absent pre-state, exact post-state, topology delta, new
content version, and inherited scope against that batch, without applying them
a second time to the member projection. A moved or restored pre-existing node
never fabricates creation events. Replay installs every membership and adopted
record in a batch atomically from its one binding, and does not synthesize
per-member baselines. One scope-chain entry may commit both transition and
batch categories in canonical order without omitting or double-applying the
mutation.

Path history follows a **path-affecting closure**, not only directly mutated
members. Renaming, moving, trashing, or restoring any directory finds every
audited descendant whose derived path changes, even when the directory itself
is unaudited. The same metadata transaction emits one scoped **net path event**
for each affected `(scope_id, member_node_id)`, containing the old path, new
path, old and new live-or-trash state, and the operation-level topology-delta
digest. Its event kind is always `node_path`, whether the atomic delta combined
rename, move, trash, restore, or several nested causes. Clients derive human
labels such as "restored" from the committed pre/post state, and no action-kind
precedence affects hashing. A member affected by several causes therefore
receives one net event instead of colliding per-cause events.

Every transaction represents all of its topology changes as one canonical
operation-level delta. The delta contains the complete pre/post record for each
directly changed node, sorted by stable node ID and canonical field bytes.
Docbank rejects duplicate changes to one node and any cyclic or otherwise
invalid final graph. Sorting defines encoding, not execution order:
`POST /batch/move` and other multi-change operations evaluate from one
pre-state to one final post-state, and replay installs the delta atomically.
Nested moves are therefore unambiguous and independent of request, map, or
traversal order.

The path-topology projection evolves with that delta. Moving a protected
subtree beneath a previously unwitnessed unaudited ancestry first records the
new ancestor-spine records needed by replay. The canonical net path-effect list
contains `(scope_id, member_node_id, old_path, new_path, old_state, new_state)`,
sorted by those fields' canonical byte encodings in that order. The state
tokens are `live` and `trash`. The mutation commits the topology delta and the
effect list's count and digest, and each net event must carry exactly the same
six values plus that delta digest.

Canonical history paths are opaque byte strings derived from the replayed
topology, never host paths produced by `filepath`, Unicode normalization, or
display escaping. A node-name component must be nonempty, must not equal `.` or
`..`, and must contain neither NUL (`0x00`) nor slash (`0x2f`). Slash is the
only separator, separators are never doubled, and a trailing slash is invalid
except that the live vault root is exactly the single byte `/`. Every other
live path is `/` followed by its root-to-node components joined with `/`.

A trash path uses a separate domain. A fully known origin spine uses
`@trash/known/` followed by the root-to-origin-parent components, the detached
root's immutable origin name, and any ordinary descendant components, all
joined with single `/` bytes. The vault root contributes no empty component. An
unknown-origin anchor uses `@trash/unknown/` followed by that current or
tombstoned anchor's stable node ID in shortest unsigned base-10 ASCII, with no
sign or leading zero. The anchor's optional retained origin name is
display-only and never enters the path bytes.

When a known-origin trash root's last-known parent chain ends at that unknown
anchor, the same unknown prefix is followed by the immutable known-origin names
from the anchor's nearest known child through the detached root, and then by
the affected node's ordinary descendant components. The ID is therefore always
the terminal unknown anchor's ID, never an intermediate trash root or the
affected descendant ID. A `path_state` with state `live` accepts only the `/`
form, and state `trash` accepts only an `@trash/known/` or `@trash/unknown/`
form. A known chain must terminate at either the vault root or exactly one
unknown-origin anchor, and no known edge may continue past that sentinel.
Baseline construction, event creation, replay, and import each derive these
exact bytes independently and reject any supplied path that differs.

Historical witness generations and deltas are immutable, while the **active
witness projection** is derived. A witness generation is keyed by node ID and
the operation that introduced it, and it stays active only while at least one
audited member's current path traverses that generation. A delta that removes
the last such dependency retires the active pointer without deleting history.
If any hashed `topology_node` field changes while the dependency remains,
including a `modified_at` touch that does not change a path, the same operation
retires the old generation and creates a replacement from the post-delta state.
A single operation may therefore contain a retire/create pair for one node.
Every scope with a member still depending on that witness commits the canonical
mutation even when the net path-effect list is empty.

Later changes to a retired node still appear as topology deltas in allocation
lineage, without requiring a scoped path event. If an audited path depends on
that node again, the guarded operation records a new witness generation for its
current state before publication. Replay deterministically derives retire-only,
create-only, rotation, or no-change from the pre/post dependency and node-state
projections. Final-state reconciliation compares current nodes only with active
generations, checking historical generations at their original replay boundary
rather than treating them as stale current state.

Witness generations introduced inside an enrollment baseline are bound by that
batch's digest and canonical baseline binding. They do not also appear in a
witness-change list. Import installs them only after recomputing and accepting
the batch. This exemption is per witness creation, not per operation: when one
transaction contains both baseline enrollment and ordinary transitions, every
creation or retirement not contained in a baseline remains in the operation's
canonical witness-change list, sorted by
`(node_id, witness_generation_operation_id, action_code)`. Creation records
also commit the canonical witnessed-state digest. Both the canonical mutation
and the allocation-lineage entry commit the list's count and digest, and import
derives the expected changes from the topology delta before accepting either
binding. Metadata format version 1 freezes the action codes as the lowercase
ASCII tokens `create` and `retire`, and rejects unknown codes. Because both
chains commit this list, a later witness generation cannot be altered or
inserted after the fact without changing both chains.

For a rotation, `retire` names the old generation's introducing operation and
has no state digest, while `create` names the current operation as the new
generation and hashes the replay-derived post-delta `topology_node`. The two
records have distinct canonical sort keys. Omitting either half, retaining two
active generations for the same node, or rotating when the post-state is
byte-identical is invalid.

Burst representatives and burst settings use the global allocation chain,
including photos outside enrolled scopes. Representative records identify an
asset and its chosen rank, and the settings record identifies the vault
singleton and records its gap and representative sequence. Enrollment includes
non-default state. Absent records mean no representative, gap 2, and sequence
0, preserving earlier audit histories. Choosing a representative advances the
sequence once and assigns that rank to one asset; Undo restores its earlier
rank while retaining the sequence. Gap-only updates preserve the sequence.
These changes add attached-metadata deltas without file events or scope fanout.
Replay checks identities, exact prior state, counts, and transitions, and
verification compares the replay with current metadata. Settings requests that
also change the display preference remain unsupported under audit.

Authoritative attached metadata has the same replay boundary. Enabling the
first scope records a vault-wide, canonically sorted genesis projection of every
tag definition and assignment plus every ingest and provenance record.
Allocation-lineage genesis commits the attached-metadata genesis projection's
record count and digest. Every later
transaction that changes that authority records one canonical
**attached-metadata delta** containing the complete pre/post record for each
changed entity, sorted by `(record_kind_code, audit_bytes(stable_identity))`. A
missing side uses the format's absent-record sentinel, so tag deletion includes
definition and assignment tombstones while rename, assignment, provenance
addition, and supersession have unambiguous transitions. Metadata format
version 1 freezes the record-kind codes as `derivative_purge_suppression`,
`ingest`, `photo_authored`, `photo_burst_settings`, `photo_representative`,
`provenance`, `provenance_version_binding`, `tag_assignment`, and
`tag_definition`. A tag assignment's stable identity is `(tag_id, node_id)`.

This is one simultaneous pre-state-to-post-state delta, not a lossy summary of
an imperative edit sequence. A transaction may touch each attached-metadata
identity at most once. Batch normalization rejects duplicate touches before
writing, and database guards roll back any helper or direct statement sequence
that touches the same identity again. Rename-away/rename-back and
unassign/reassign in one transaction are therefore invalid rather than encoded
as an unchanged record. An equal pre/post record is omitted and cannot claim an
event.

The allocation-lineage entry always commits the attached-metadata delta's count
and digest, or an explicit no-attached-metadata-change marker. When the
operation has audited effects, its canonical mutation commits the identical
count and digest. Import replays the delta from the genesis projection, derives
the memberships and scopes affected by each transition, and requires the
resulting fan-out events and audited/no-audited mutation marker. As a result,
an unaudited tag change still advances independently verifiable authority,
while an omitted unassign/reassign or rename-away/rename-back cannot hide
behind an unchanged final projection.

Shared tag-definition changes use one canonical mutation even when assignments
span several disjoint scopes. The writer derives the complete affected member
and scope set from current assignments, emits deterministic events for each
protected member, and advances every affected scope chain and the allocation
lineage in the same transaction. Import derives that fan-out independently from
the replayed assignments, and omitting a member, scope event, or scope-chain
entry invalidates the metadata stream.

Fan-out is derived mechanically from that simultaneous transition:

- A tag definition's absent-to-present, changed-name, and present-to-absent
  transitions produce `tag_define`, `tag_rename`, and `tag_delete`. Their
  candidate nodes are the union of assignments to that tag in the pre- and
  post-operation projections.
- An assignment's absent-to-present or present-to-absent transition produces
  `tag_assign` or `tag_unassign` for its node.
- Deleting a tag therefore records the definition tombstone and every cascading
  assignment tombstone, producing both `tag_delete` and `tag_unassign` for each
  pre-assigned audited member. Creating and assigning a tag in one transaction
  similarly produces both `tag_define` and `tag_assign`.
- A new provenance fact produces `provenance_add`, or `provenance_supersede`
  when it carries a supersession edge, for its attached node. When an
  operational import observes bytes that already belong to an existing node,
  its new provenance fact produces `ingest_observe` instead, without creating a
  content version. An ingest-record insertion alone has no scoped event; it
  becomes part of an enrollment baseline or the referenced input to a
  provenance transition.

For every candidate node, events fan out to each scope that protected it in the
pre-operation membership projection. A scope acquired by an existing node in
the same operation receives only its canonical post-operation baseline, never
duplicate transition events. A node created in the operation receives the
baseline-bound `node_create` and, for a file, `content_create` events defined
above in every inherited scope. The complete event sort key keeps definition
and assignment events distinct. These rules also govern combined
rename/assignment operations, so neither SQL cascade order nor request order
changes the audited effects.

### Guarded mutation closure

Once audit is enabled, inserting or deleting a node, or changing any node's
parent, name, live/trash state, `created_at`, `modified_at`, or `trashed_at`,
requires a guarded audit transaction even when the directly changed node is not
yet a member. Under the single-writer mutation gate, the transaction reads the
relevant pre-state and builds an expected-effect set before changing
authoritative node state:

- Every node in an inserted or reparented subtree must retain its existing
  sticky memberships and, evaluated top-down, acquire the union of scopes
  carried by its post-operation parent.
- Newly acquired memberships must be partitioned into exactly one shared
  post-operation baseline batch per normalized `(scope, target)` pair, and every
  new membership must reference exactly one such batch.
- From the frozen pre-state and final post-state, each batch must derive the
  complete detached-trash closure whose available origin ancestry reaches its
  newly adopted targets, recursively through other detached roots. The expected
  candidate set is the live subtree plus that closure and every descendant.
  After subtracting nodes that already carry the scope, the expected batch is
  exactly the remaining newly adopted nodes, every still-retained version, and
  every authoritative attachment for those nodes.
- Every audited descendant whose derived path changes through an ancestor must
  have exactly one old-path/new-path event for each scope that protected it in
  the pre-operation state. A scope inherited by an existing node in this
  operation receives only its post-operation baseline binding. A newly created
  node also requires the baseline-bound creation events described above.
- The canonical operation-level topology delta, any newly required
  ancestor-spine witness creations, retirements, or state rotations, and the
  sorted net path-effect count and digest must describe exactly that same
  descendant-event set and active witness projection.
- The canonical mutation, allocation-lineage entry, affected scope entries, and
  resulting count/heads must cover exactly those expected effects.

Tag, assignment, ingest, and provenance statements use the same guarded audit
context after activation. Before commit, Docbank compares their canonical
attached-metadata delta with the rows changed by the transaction. The replayed
pre-state must match, immutable-record rules must hold, and the derived
affected audited members must match the emitted fan-out events and mutation
marker. A helper cannot omit an audited tag event merely because a later change
restores the same tag projection.

The shared Go mutation boundary rejects a topology change unless its transaction
constructs the corresponding audit operation. Before commit, that path compares
the expected effects with the memberships, baselines, events, lineage, and
scope heads actually written. It also compares each baseline's members,
versions, and attachments with the derived trash-origin closure, rolling back
the whole transaction if a detached root is missing or an extra record was
adopted. That derivation follows nested known-origin edges to the vault root or
their terminal unknown-origin anchor and applies the unresolved and
root-enrollment rules above to the resulting mixed component, never truncating
the closure at the first detached root. An unsupported store mutation, a helper
that forgets inherited
membership, and an unaudited-ancestor rename that omits descendant events all
fail rather than creating a purge or history escape.

The same mutation boundary covers direct and cascading node deletion.
Hard-deleting an unaudited trash root after audit activation is allowed only
when the protected closure is empty and the transaction records every deleted
subtree node as a tombstone in its atomic topology delta and allocation-lineage
entry. The tombstone preserves the node's creation time, last
parent/name/origin, and prior trash time while setting `modified_at` to the
deletion operation's canonical timestamp. An audited member or missing tombstone
aborts the whole deletion, and `trash empty` cannot use an unguarded legacy
`DELETE` path for otherwise eligible trash.

Verification and JSONL import enforce the same closure independently. Every
live parent/child edge must give the child at least the parent's memberships.
Import starts from the independently hash-bound vault-wide topology genesis and
replays every allocation-lineage topology delta to the enrollment boundary.
That projection contains every live and detached node plus each available or
unknown trash origin, not only roots selected by the baseline writer. Import
derives the expected origin closure from that complete pre/post projection and
requires exact equality with the batch's members, versions, and authoritative
attachments. An omitted detached root therefore cannot disappear through a
later `trash empty` and still leave an internally valid stream.

For a topology mutation, the verifier derives the affected memberships and
their old and new paths from the **previous** replayed path-topology projection
and the canonical operation-level delta before trusting any claimed descendant
event. The derived canonical net list, count, and digest must exactly match
both the path-effect commitment and the scoped events. Only then does replay
install the whole delta atomically. A missing event therefore remains
detectable even when another change in the same batch or a later mutation
restores or masks the same final path.

Every node insertion or deletion and every parent, name, or trash-state
mutation after audit activation has a topology-delta record in its
allocation-lineage entry, even when the derived membership and net path-effect
sets are empty. Import replays that delta against the vault-wide topology and
active witness projections before accepting either a canonical mutation hash or
the no-audited-mutation marker. A lineage entry may claim no audited mutation
only when replay derives no membership, baseline, attachment, witness, or
scoped-event effect. Omitting both a topology delta and its required audit
effects is therefore never a valid encoding of an ancestor change.

This replay authority has an intentional privacy and storage consequence that
reaches beyond the enrolled scope. First activation snapshots the complete
vault topology and authoritative attached metadata. From then on, lineage
retains names, parentage, trash origins, deletion tombstones, tag definitions
and assignments, and ingest/provenance values for every authoritative vault
mutation, including unaudited nodes. Ordinary deletion does not remove those
historical metadata values from JSONL exports or backups. Full audit does
**not** retain an unaudited file's content bytes or versions solely for this
reason, but its vault-wide metadata trail persists with the audit authority.

Every enablement preview states this distinction in plain language. On first
activation, it reports topology and attached-metadata counts along with the
exact projected JSONL growth of the authority, scope, memberships, and
canonical record envelopes. Confirmation explicitly accepts permanent metadata
retention outside the selected scope. CLI and agent JSON output exposes the
same structured counts and acknowledgment requirement, and TUI and web clients
may not hide it behind a generic confirmation dialog.

An external application or pseudo-folder uses the same model: an integration
projects its collection onto a stable Docbank directory/scope reference. The
core schema stays application-neutral and never contains product-specific
tables or path-name matching rules.

## What becomes history

The audit stream records successful authoritative mutations:

- Initial creation or ingest.
- Content replacement and reversion.
- Rename and move, including old and new parent and name coordinates.
- Tag-definition and assignment changes, plus provenance additions and
  supersessions.
- Trash and restore.
- Audit enrollment and later inherited membership.

Each mutation carries an immutable event identity, time, stable node ID,
resulting node revision, operation, canonical post-change node state including
its authoritative timestamps, attached-metadata state, and the relevant prior
state. Changing a shared tag definition emits an event for every audited member
carrying that tag, across all affected scopes. The origin distinguishes import,
API/CLI mutation, or daemon job. A caller-supplied agent label can be useful
provenance, but Docbank does not present it as a verified human identity while
Docbank remains a single-user system.

Chain order is authoritative; wall-clock time is not. Event times are canonical
UTC values reported by the daemon's local clock, not trusted or externally
attested timestamps. Verification proves their recorded order and integrity,
not that the host clock was accurate.

Reads, searches, verification runs, extraction-cache refreshes, and physical
loose or pack movement are not document changes. They may produce operational
logs, without creating document-history events. FTS rows, extracted-text cache
rows, and background-job state are derived or operational data, not
authoritative attachments, and they do not enter baseline or mutation hashes.

### Attached metadata lifecycle

Authored photo decisions use the stable photo-file UUID as their attachment
identity. Asset membership stays outside this attachment, and detached files
keep their decisions in the ordinary node projection. Edits advance the file
and node revisions and record complete before and after values in the same
transaction. Schema-28 imports may omit this attachment only while the file
remains at revision 1 with default decisions.

Tag definitions and assignments are mutable authority. Creating, renaming,
assigning, unassigning, or deleting them emits the canonical fan-out events
described above whenever an audited member is affected.

A tag's stable identity is an opaque UUIDv4 generated from the operating
system's cryptographic random source, stored canonically under a unique
constraint, and never selected by a caller or reused. The tag name is mutable
and is not the tag's identity. Deleting a tag removes its live definition and
assignments without erasing its UUID from audit baselines or events, and
recreating the same name always receives a new UUID. JSONL preserves tag UUIDs
verbatim, so a stale tag reference becomes not-found instead of silently naming
a later tag. Import rejects non-canonical or duplicate tag UUIDs.

Ingest and provenance records work differently because their fields are
immutable after insertion. Every ingest record has an opaque UUIDv4 stable
identity generated from the operating system's cryptographic random source,
stored canonically under a unique constraint, never accepted from a caller, and
never reused after deletion.

One rule covers every filesystem-derived value represented as canonical `bytes`:
node names, known and unknown trash-origin names, provenance `original_path`,
and ingest `source_desc`. They are opaque bytes rather than UTF-8 text because
POSIX filesystems can contain arbitrary non-NUL path bytes. Human clients
display valid UTF-8 and escape other bytes, while hashes and JSONL preserve the
exact byte sequence. JSONL encodes those bytes as canonical unpadded base64url,
so arbitrary valid filesystem names round-trip without Unicode coercion.
Docbank rejects malformed JSON strings, duplicate or case-aliased object
fields, invalid base64url, and `null` in a required field transactionally.

Each provenance fact has a stable identity derived from its canonical immutable
fields, including that ingest UUID, and may carry an immutable `supersedes`
identity. A correction appends a new fact that supersedes an active
caller-supplied fact for the same node, backed by a new ingest record, and
never updates or erases the old row. Operational CLI and watched-folder ingest
facts cannot be superseded because they keep re-ingest idempotent; both store
writes and replay enforce this restriction. The superseded fact stays visible
in history, while the current provenance projection selects the unsuperseded
leaves. Constraints require the target to exist on the same node, permit at
most one direct successor, and reject cycles. Replay applies the supersession
edge, and baseline hashing and import preserve and validate the full graph and
its active projection.

Re-adding a byte-for-byte identical canonical provenance fact is an idempotent
no-op, not a duplicate row or event. Adding or superseding a fact on an audited
member emits an event in the insertion transaction. Database constraints and
the Go mutation boundary reject updating or deleting provenance attached to an
audited member, and reject deleting any ingest record it references. Those
records are permanent metadata retention roots, like the member's
versions. Ordinary policy may delete facts belonging only to unaudited nodes,
and later enrollment adopts only facts still retained in its baseline batch. A
deletion set must be referentially closed: every fact whose `supersedes` points
at a deleted fact is deleted in the same transaction, and deleting an ingest
requires deleting every fact that references it. Every member of that closure
must remain wholly unprotected, and the post-state may contain no dangling edge.

### Content versions

A document node keeps its stable identity as its content pointer changes. Every
head has a stable content-version identity recording the blob hash, size, media
type, time, and node revision that introduced it. Initial ingest creates the
first version and points the node to it as the current version. Replacement and
reversion each create a new version and atomically advance that pointer, while
the previous head stays an immutable version. A reversion also names the
selected historical version UUID. That source must already belong to the same
node, and its blob hash, size, and media type must exactly match the new head,
while the new version still receives its own UUID, timestamp, and introducing
revision. Enrollment adopts all existing version identities rather than
assigning new ones. Reverting may reference the same bytes as another version,
but its source identity makes your selection unambiguous, and reverting never
removes the intervening history.

A content-version ID is an opaque UUIDv4 generated from the operating system's
cryptographic random source and stored in canonical lowercase form under a
unique constraint. On a collision, Docbank retries with a new UUID. The ID is
never derived from a node ID, blob hash, timestamp, or sequential allocator,
and a deleted unaudited version ID remains globally non-reusable by contract.
Writers neither accept caller-selected version IDs nor intentionally issue a
prior value; the UUID's random namespace makes accidental reuse negligible.
JSONL preserves the UUID verbatim and import validates its canonical form and
uniqueness. A stale reference to a pruned version therefore becomes not-found
and cannot silently retarget a later version after export and import.

A metadata transaction may create at most one content version for a given node.
Every content version records that transaction's immutable operation ID, and
the `(node_id, introduced_operation_id)` pair is unconditionally unique. For a
node protected in the pre- or post-operation scope projection, that version has
exactly one canonical content transition whose event fans out identically under
the membership rules above: pre-protected scopes receive it, and scopes
inherited in the same operation receive it only for creation. Every copy has the
same event kind, pre/post version IDs, and optional source version. Creation
uses `content_create`, an existing-node update without a selected source uses
`content_replace`, and `content_revert` is valid only when the caller selected
the verified non-current source version. A second content touch, a second
content version for the node and operation, mixed replace/revert kinds across
scopes, or a new audited head without its complete fan-out aborts the
transaction.

The immutable content version itself stores that transition kind and optional
source-version ID, so intent remains authoritative even when the node is wholly
unaudited and emits no scoped event. `content_create` and `content_replace`
require the source absent, while `content_revert` requires it present and
resolving to the verified non-current version described above. Version-level
import requires that source to be a different retained version of the same node
with matching blob hash, size, and media type and a smaller revision than the
revert; cycles are invalid. Audited replay also proves the source existed in
the operation's pre-state. A retained revert version keeps its source version
as a metadata and blob-reachability dependency. Unaudited pruning must
therefore remove the complete dependent closure or leave the source intact, and
audited retention permits neither removal.

A wholly unaudited node still records the introducing operation ID on its
content version without emitting a scoped event. This preserves the boundary
that allocation lineage does not retain unaudited content. Later enrollment
adopts that complete version record in its baseline.

Blob deduplication still works as usual. Two versions or nodes may reference
the same SHA-256 object while remaining distinct historical facts.
Re-submitting bytes that leave all authoritative state unchanged is a no-op,
not a fabricated version.

## Tamper evidence and the guarantee boundary

Each audited authoritative operation has exactly one canonical mutation record.
Its hash includes the stable vault ID, operation sequence, random operation ID,
canonical operation timestamp, origin, optional agent label, ordered node
events, every sorted enrollment-baseline binding, and any canonical
operation-level topology delta, net path-effect count and digest, witness-change
count and digest, and attached-metadata-delta count and digest. Each affected
audit scope appends a chain entry containing that mutation hash and its
previous chain head, and the scope authority records the expected entry count
and current head. Verification and import use this chain to detect changed,
reordered, duplicated, or truncated history without duplicating the canonical
mutation payload for overlapping scopes.

Attribution is operation-level authority, not an incidental event field. Every
canonical mutation carries exactly one `recorded_at`, `origin`, and optional
`agent_label` tuple even when its event list is empty, as for a witness-only
rotation. The mutation-level `origin` is restricted to the exact ASCII tokens
`api`, `cli`, `import`, or `job` regardless of whether events exist. Every event
in the mutation must repeat that exact tuple. A content version introduced by
the operation uses the same `recorded_at`, and every direct post-state node
timestamp required to equal the operation time uses that value. An unknown
mutation origin, conflicting event attribution, or a missing eventless
attribution tuple is invalid before hashing.

Enrollment is a canonical mutation whose hash includes every sorted baseline
batch binding. Verification, JSONL import, and restore recompute each batch
digest from its immutable snapshot and member records before accepting the
scope-chain entry. After that, they verify or replay subsequent mutations in
canonical order and reconcile the resulting final state with current node,
membership, version, tag-assignment, tag-definition, provenance, and
referenced-ingest metadata for every audited member. Current mutable state is
never substituted for enrollment-time inputs. Baseline membership, version, or
authoritative attachment metadata therefore cannot change independently of the
recorded scope head, while valid later changes do not invalidate it.

The authoritative mutation and its audit effects run in one SQLite transaction.
Node state, content-version records, authoritative attachment changes, history
events, membership changes, every affected scope-chain entry, and each scope's
expected count and head either all commit or all roll back. Durable blob
publication may precede that transaction. A rollback can leave only an
unreferenced blob eligible for later GC, never a new document head without
matching history.

An authoritative operation is exactly one committed SQLite metadata
transaction. It receives one monotonically increasing vault-wide
operation-sequence number and one cryptographically random operation ID, and
neither identity is shared with another transaction. Before hashing, Docbank
sorts its events by the complete tuple
`(node_id, event_kind_code, scope_id, target_node_id,
attachment_kind_code, attachment_identity)`. IDs use their canonical byte
encoding, and an absent field uses a fixed empty sentinel that sorts before a
present value. Attachment identities compare by the complete canonical bytes
of the registered typed identity record, with no ad hoc tuple concatenation.
Emitting two events with the same complete key is an invariant violation rather
than an invitation to preserve discovery order.

### Canonical audit encoding

Every metadata-v1 audit digest uses SHA-256 over the typed binary encoding
below. This internal **canonical audit encoding** turns one typed record into
exactly one byte sequence before hashing. It is encoding version 1, is not a
user-facing file format, and is separate from the metadata-v1 JSONL transport.
JSONL whitespace, object key order, escaping choices, and decimal rendering
therefore never enter a hash.

Let `F(b)` be an unsigned 64-bit big-endian byte length followed by `b`, and let
`U(n)` be an unsigned 64-bit big-endian integer. A record is exactly:

```text
F("docbank-audit") || U(1) || F(record_kind) || U(field_count) ||
    each F(field_name) || value, sorted by field_name ASCII bytes
```

`record_kind` and `field_name` are the lowercase ASCII tokens fixed by the v1
schema. Every declared field appears exactly once, and an optional field uses
the absent value rather than disappearing. Unknown, missing, or duplicate fields
are invalid. Values have one-byte type tags followed by:

| Tag | Value | Encoding |
| --- | --- | --- |
| `00` | absent | no payload |
| `01` / `02` | false / true | no payload |
| `03` | unsigned integer | `U(n)` |
| `04` | signed integer | eight-byte big-endian two's-complement |
| `05` | bytes | `F(raw_bytes)` |
| `06` | text | `F(exact_UTF-8_bytes)` |
| `07` | timestamp | `F(YYYY-MM-DDTHH:MM:SS.nnnnnnnnnZ)` |
| `08` | UUID | 16 canonical parsed bytes |
| `09` | SHA-256 digest | 32 raw bytes |
| `0a` | list | `U(count)` followed by each complete typed value |
| `0b` | nested record | `F(the complete canonical audit record)` |

In the schema registry below, `?T` is a field of type `T` whose absent form uses
tag `00`, and `[T]` is a list. Tokens, field names, and types are exact; changing
any of them requires a later metadata format. `state` is text restricted to
`live`, `trash`, or `tombstone`, and `action` is text restricted to the stable
codes already defined for that record.

Nested record schemas are:

| `record_kind` | Exact fields |
| --- | --- |
| `unknown_origin` | `node_id:u64`, `parent_id:?u64` (always absent), `name:?bytes` |
| `known_origin` | `node_id:u64`, `parent_id:u64`, `name:bytes` |
| `topology_node` | `node_id:u64`, `parent_id:?u64`, `name:bytes`, `node_kind:text`, `state:state`, `origin:?record`, `created_at:timestamp`, `modified_at:timestamp`, `trashed_at:?timestamp` |
| `content_version` | `version_id:uuid`, `node_id:u64`, `blob_hash:digest`, `size:u64`, `media_type:?text`, `recorded_at:timestamp`, `node_revision:u64`, `introduced_operation_id:uuid`, `transition_kind:text`, `source_version_id:?uuid` |
| `photo_authored` | `file_id:uuid`, `node_id:u64`, `revision:u64`, `rating:u64`, `flag:text`, `label:text`, `caption:text`, `creator:text`, `copyright:text`, `rotation:u64`, `confirmed_fields:u64`, `flag_owner:text` |
| `photo_authored_identity` | `file_id:uuid` |
| `tag_definition` | `tag_id:uuid`, `name:text` |
| `tag_assignment` | `tag_id:uuid`, `node_id:u64` |
| `ingest` | `ingest_id:uuid`, `started_at:timestamp`, `source_kind:text`, `source_desc:bytes` |
| `provenance_identity` | `node_id:u64`, `ingest_id:uuid`, `original_path:?bytes`, `original_mtime:?timestamp`, `supersedes:?digest` |
| `provenance` | `identity:digest`, `node_id:u64`, `ingest_id:uuid`, `original_path:?bytes`, `original_mtime:?timestamp`, `supersedes:?digest` |
| `tag_definition_identity` | `tag_id:uuid` |
| `tag_assignment_identity` | `tag_id:uuid`, `node_id:u64` |
| `ingest_identity` | `ingest_id:uuid` |
| `provenance_identity_ref` | `identity:digest` |
| `event_identity` | `operation_id:uuid`, `event_ordinal:u64` |
| `member_state` | `node_id:u64`, `node_revision:u64`, `current_version_id:?uuid` |
| `member_state_change` | `node_id:u64`, `prior_revision:u64`, `resulting_revision:u64`, `prior_current_version_id:?uuid`, `resulting_current_version_id:?uuid` |
| `witnessed_state` | `node:topology_node` |
| `witness` | `node_id:u64`, `generation_operation_id:uuid`, `state_digest:digest` |
| `baseline_binding` | `scope_id:uuid`, `target_node_id:u64`, `baseline_digest:digest` |
| `topology_change` | `node_id:u64`, `pre:?topology_node`, `post:?topology_node` |
| `path_state` | `path:bytes`, `state:state` |
| `path_effect` | `scope_id:uuid`, `member_node_id:u64`, `old:path_state`, `new:path_state` |
| `witness_change` | `node_id:u64`, `generation_operation_id:uuid`, `action:action`, `state_digest:?digest` |
| `attached_metadata_change` | `record_kind:text`, `stable_identity:record`, `pre:?record`, `post:?record` |
| `audit_event` | `event_id:digest`, `operation_id:uuid`, `node_id:u64`, `event_kind:text`, `scope_id:uuid`, `target_node_id:?u64`, `attachment_kind:?text`, `attachment_identity:?record`, `source_version_id:?uuid`, `event_ordinal:u64`, `recorded_at:timestamp`, `prior_node_revision:u64`, `resulting_node_revision:u64`, `prior_current_version_id:?uuid`, `resulting_current_version_id:?uuid`, `origin:text`, `agent_label:?text`, `pre:?record`, `post:?record`, `topology_delta:?digest`, `baseline_digest:?digest` |
| `photo_representative` | `asset_id:uuid`, `rank:u64` |
| `photo_representative_identity` | `asset_id:uuid` |
| `photo_burst_settings` | `singleton:u64`, `gap:u64`, `sequence:u64` |
| `photo_burst_settings_identity` | `singleton:u64` |
| `derivative_purge_suppression` | `source_sha256:digest`, `profile_fingerprint:digest`, `build_id:digest`, `purged_at:timestamp`, `active:bool`, `superseded_at:?timestamp`, `superseding_build_id:?digest` |
| `derivative_purge_suppression_identity` | `source_sha256:digest`, `profile_fingerprint:digest`, `build_id:digest` |
| `provenance_version_binding` | `provenance_identity:digest`, `content_version_id:uuid`, `observed_at:timestamp`, `basis_ref:text` (only `ingest:exact-version`) |
| `provenance_version_binding_identity` | `provenance_identity:digest`, `content_version_id:uuid` |

`photo_authored.flag_owner` is always present as text: `"return"` when Return
owns the flag, or an empty string otherwise. Audit validation includes this
ownership in the current-state projection.

`photo_authored.confirmed_fields` supports masks from 0 through 127. See
[photo decisions](../usage/photos.md#ratings-and-other-decisions) for the field
bits.

In that table, `record` means one complete nested canonical record of the
applicable registered kind. An attached-metadata change permits only
`tag_definition`, `tag_assignment`, `ingest`, `provenance`, `photo_authored`,
`photo_representative`, `photo_burst_settings`, `derivative_purge_suppression`,
or `provenance_version_binding`. An event's pre/post kinds are fixed by
`event_kind` (`path_state` for `node_path`, `content_version` for content
events, and the matching attached record for tag, provenance, or photo events).
A `topology_node.origin` permits only `known_origin` or `unknown_origin`. An
attached-metadata identity uses the matching `*_identity` record
(`tag_definition_identity`, `tag_assignment_identity`, `ingest_identity`,
`provenance_identity_ref`, `photo_authored_identity`,
`photo_representative_identity`, `photo_burst_settings_identity`,
`derivative_purge_suppression_identity`, or
`provenance_version_binding_identity`) as selected by `record_kind`. An event
attachment identity is still limited to `provenance_identity_ref`,
`tag_assignment_identity`, `photo_authored_identity`, or
`tag_definition_identity`. No other identity record is valid.

Origin presence and identity follow these rules:

- The unique vault root is a live directory with absent `parent_id`, empty
  `name`, and absent `origin`.
- Every other live node has a present live-directory parent, a valid non-root
  name, and absent `origin`.
- A current trash root has state `trash`, operational `parent_id` equal to the
  vault root, a valid non-root name, and exactly one origin record. That record's
  `node_id` equals the enclosing `topology_node.node_id`.
- A `known_origin` has a different positive `parent_id` and a valid non-root
  `name`. In replayed last-known topology, its parent ID resolves to immutable
  `node_kind: dir`, whether that parent is live, trashed, or tombstoned.
- An `unknown_origin` has the registered absent parent and an absent or valid
  non-root retained name.

The parent graph must be acyclic. It ends at the vault root, a current trash
root carrying `unknown_origin`, or a tombstoned former trash root that retained
that unknown origin verbatim. The current or historical unknown-origin record
is the terminal sentinel, and traversal never follows its operational parent.

The known name and any present unknown retained name must equal the enclosing
trash root's topology name byte-for-byte. Neither origin form may appear on the
vault root, a live node, or a trash descendant.

Every trash descendant has absent `origin`, a parent in the same detached trash
subtree, and the same non-null `trashed_at` as its unique trash root. No live
node may descend from a trash node. A tombstone is valid only as the post-side
of a deletion delta with a live or trash pre-side for the same node. It copies
that pre-side's parent, name, kind, creation time, trash time, and origin
verbatim, while its modification time is the deletion time. As a result, only
a tombstoned former trash root may retain an origin, and it retains the matching
node ID and known or unknown presence exactly. Tombstoning cannot add, remove,
or rewrite origin authority. Baseline, genesis, delta, replay, JSONL import,
and restore validation reject any record that violates these relationships
before using it for trash closure or hashing.

Every content version requires a positive `node_revision`, canonical
`introduced_operation_id`, and a `transition_kind` of `content_create`,
`content_replace`, or `content_revert`. Revert requires `source_version_id`,
while the other two kinds require it absent. Import rejects invalid presence
and duplicate `(node_id, node_revision)` or `(node_id,
introduced_operation_id)` pairs before hashing or installing authority.

Version revision chronology is portable authority. For each file node, every
retained `node_revision` is positive and unique, never exceeds the node's
current revision, and sorts retained heads in their original order. A retained
`content_create` is unique for its node, has revision one, and has
`recorded_at` equal to the node's creation time. `content_replace` and
`content_revert` require revisions greater than one. Gaps are valid because
non-content mutations advance the node revision and unaudited retention policy
may prune intermediate versions, so a replace or revert does not need to retain
its immediate predecessor. Revert still obeys the source-version identity and
ordering rules above.

The node's `current_version_id` resolves to the version with the greatest
retained revision for the node. That retained revision may be lower than the
node's current revision after later metadata-only mutations. No retained content
version may
sort after the current head. JSONL metadata v1 import, enrollment-baseline
construction, replay, and final-state reconciliation all enforce these rules.
Audited content events also require the post version's revision to equal their
resulting node revision. Duplicate revisions, a create at any revision other
than one, or a current pointer that does not name the greatest retained
revision makes the stream invalid.

Every `topology_node` carries `node_kind` as one of the exact ASCII tokens
`file` or `dir`, along with canonical UTC `created_at` and `modified_at`. Kind
and creation time are immutable after insertion, and creation sets both
timestamps to the operation timestamp. A direct authoritative node mutation
sets post-state `modified_at` to that operation's timestamp, while derived
descendant path effects do not alter the descendant timestamp. Live state
requires `trashed_at` absent, trash state requires it present and equal to the
trash operation's timestamp, and restore returns it to absent. A tombstone
preserves the pre-state kind, creation time, and `trashed_at` value (present or
absent) and uses the deletion operation's timestamp as `modified_at`. Import
rejects any other presence pattern or any delta that changes kind or
`created_at`. Because these fields live inside `topology_node`, baseline,
genesis, witness, node-create, and topology-delta hashes all bind them.

Event payload presence is exact:

| Event codes | `pre` / `post` | Other required optional fields |
| --- | --- | --- |
| `audit_enroll`, `audit_inherit` | both absent | `target_node_id` and `baseline_digest` present |
| `content_create` | absent / `content_version` | `source_version_id` and all topology/baseline fields absent |
| `content_replace` | `content_version` / `content_version` | `source_version_id` and all topology/baseline fields absent |
| `content_revert` | `content_version` / `content_version` | `source_version_id` present; all topology/baseline fields absent |
| `node_create` | absent / `topology_node` | `topology_delta` present |
| `node_path` | `path_state` / `path_state` | `topology_delta` present |
| `tag_define`, `tag_assign` | absent / matching tag record | attachment kind/identity present |
| `tag_rename` | `tag_definition` / `tag_definition` | attachment kind/identity present |
| `tag_delete`, `tag_unassign` | matching tag record / absent | attachment kind/identity present |
| `photo_authored` | `photo_authored` / `photo_authored` | attachment kind/identity present |
| `provenance_add` | absent / `provenance` | attachment kind/identity present |
| `ingest_observe` | absent / `provenance` | attachment kind/identity present |
| `provenance_supersede` | `provenance` / `provenance` | attachment kind/identity present |

Fields not required by the selected row are absent, except that `agent_label`
and both current-version fields follow the node rules below for every event.
`event_id`, `operation_id`, `scope_id`, `node_id`, `event_kind`,
`event_ordinal`, `recorded_at`, `prior_node_revision`,
`resulting_node_revision`, and `origin` are always present. For each pre/post
side where the node is a file, its corresponding current-version field is
present and names that side's head; for a directory or a side where the node
does not yet exist, it is absent. Node creation uses prior revision zero and an
absent prior version. Enrollment events still describe the vault-wide
operation's actual pre/post node state even though a newly acquired scope
installs only the post-operation baseline. `origin` is one of the exact ASCII
tokens `api`, `cli`, `import`, or `job`, and `agent_label` is unverified caller
text. The tag "matching record" is `tag_definition` for define, rename, and
delete, and `tag_assignment` for assign and unassign. Import rejects any other
presence pattern before hashing.

Every event's `recorded_at`, `origin`, and `agent_label` must equal the
enclosing `canonical_mutation` fields byte-for-byte. For the optional label,
equality distinguishes absent from present-but-empty. Scope fan-out repeats the
tuple unchanged, and no scope, event kind, importer, or user interface may
rewrite it. The content version introduced by a content event has the same
`recorded_at`, and node timestamps governed by the operation-time rules above
use it too. Import verifies these bindings before event sorting or hashing.

For `content_revert`, `source_version_id` must resolve in the pre-operation
version projection to a retained, non-current version belonging to `node_id`.
Its blob hash, size, and media type must equal the post version's corresponding
fields, while the post version has a distinct newly allocated ID and the
operation's resulting revision. Replay and import verify that relationship
before event sorting or hashing. Every other event kind requires
`source_version_id` absent.

For each `(operation_id, node_id)`, content events must have exactly one of the
three content kinds. Every scoped copy must carry the same kind, pre/post
version records, source-version ID, node revisions and current heads, recorded
time, origin, and agent label; only `scope_id`, `event_id`, and the canonically
derived `event_ordinal` vary. The post record's `introduced_operation_id` must
equal the event operation ID, and the post record must be the single new
content version and the node's resulting current head. Import derives the
required scope fan-out from pre/post membership and rejects any missing, extra,
or mixed-kind event. The event kind and `source_version_id` must also equal the
post version's immutable `transition_kind` and `source_version_id` fields.

An attachment identity must equal the identity derived from its event payload.
Define, assign, and add events use the post record; delete and unassign events
use the pre record; tag rename requires the same tag ID in pre and post and
uses that ID. A `provenance_supersede` event uses the **post/new** fact's
`provenance_identity_ref`; pre and post must name the same node,
`post.supersedes` must equal `pre.identity`, and the reference must equal
`post.identity`. A `provenance_add` reference also equals `post.identity`.
Import verifies these relationships before event sorting or hashing.

`member_state_changes` is one operation-level simultaneous list against a
single vault-wide audited-member projection, not one entry per event or scope.
Replay freezes the pre-operation projection and scope set, requires every
`prior_*` value for an already audited node to match, and validates all events
for the operation against the same pre/post change before applying each such
node's state change once. Every event for that node in a pre-existing scope
carries those same prior and resulting values. A direct node-row mutation
advances the revision by exactly one, while a derived descendant-path event or
shared tag-definition fan-out leaves it unchanged. Current-version identity
changes only for content create, replace, or revert, and must resolve to the
corresponding post content-version record. If revision and current version are
unchanged, Docbank emits no state-change entry and the event carries equal
prior and resulting values.

Only after those changes validate does replay install each newly acquired
scope's post-operation baseline. A node already audited in one scope therefore
advances once in the vault projection before another scope adopts the resulting
state, and the new scope gets no transition event. A newly created node's
baseline-bound creation events are verified as the historical cause of that
post-state, without producing a `member_state_change` or being applied after
installation. A node first audited by several baselines in the same operation
is installed once from their required-identical post member state. At the end,
replay and import require the projected revision and current-version ID of
every audited member to equal the current node table.

Hashed top-level record schemas are:

| `record_kind` | Exact fields |
| --- | --- |
| `enrollment_baseline` | `vault_id:uuid`, `scope_id:uuid`, `target_node_id:u64`, `operation_id:uuid`, `cause:text`, `members:[u64]`, `member_states:[member_state]`, `nodes:[topology_node]`, `versions:[content_version]`, `attachments:[record]`, `witnesses:[witness]` |
| `topology_genesis` | `vault_id:uuid`, `lineage_id:uuid`, `nodes:[topology_node]` |
| `attached_metadata_genesis` | `vault_id:uuid`, `lineage_id:uuid`, `records:[record]` |
| `topology_delta` | `operation_id:uuid`, `changes:[topology_change]` |
| `path_effect_list` | `operation_id:uuid`, `topology_delta:digest`, `effects:[path_effect]` |
| `witness_change_list` | `operation_id:uuid`, `changes:[witness_change]` |
| `attached_metadata_delta` | `operation_id:uuid`, `changes:[attached_metadata_change]` |
| `event` | `event:audit_event` |
| `canonical_mutation` | `vault_id:uuid`, `operation_sequence:u64`, `operation_id:uuid`, `grouping_id:?uuid`, `recorded_at:timestamp`, `origin:text`, `agent_label:?text`, `events:[audit_event]`, `member_state_changes:[member_state_change]`, `baselines:[baseline_binding]`, `topology_delta:?digest`, `path_effect_count:u64`, `path_effect_digest:?digest`, `witness_change_count:u64`, `witness_change_digest:?digest`, `attached_metadata_change_count:u64`, `attached_metadata_change_digest:?digest` |
| `scope_chain_entry` | `vault_id:uuid`, `scope_id:uuid`, `entry_count:u64`, `previous_head:?digest`, `mutation_hash:digest` |
| `allocation_genesis` | `vault_id:uuid`, `lineage_id:uuid`, `previous_head:?digest`, `node_id_high_water:u64`, `operation_sequence_high_water:u64`, `topology_count:u64`, `topology_digest:digest`, `attached_metadata_count:u64`, `attached_metadata_digest:digest` |
| `allocation_entry` | `vault_id:uuid`, `lineage_id:uuid`, `previous_head:digest`, `operation_sequence:u64`, `operation_id:uuid`, `allocated_node_ids:[u64]`, `node_id_high_water:u64`, `operation_sequence_high_water:u64`, `has_audited_mutation:bool`, `mutation_hash:?digest`, `has_topology_change:bool`, `topology_delta:?digest`, `has_witness_change:bool`, `witness_change_count:u64`, `witness_change_digest:?digest`, `has_attached_metadata_change:bool`, `attached_metadata_change_count:u64`, `attached_metadata_change_digest:?digest` |

The four `has_*` booleans are the normative allocation-entry no-change markers.
`false` requires the paired digest absent and count zero where a count exists;
`true` requires a present digest and a positive count, except that a topology
delta has no separate count. In `canonical_mutation`, each count/digest pair
uses zero and absent as its empty marker, and positive and present otherwise.
Contradictory combinations are invalid.

List order is also part of the registry: member IDs use unsigned numeric order;
allocated-node IDs preserve intrinsic allocation order; topology nodes and
changes use `node_id`; versions use `(node_id, version_id)`; member states and
state changes use `node_id`; attachments and attached-metadata changes use
`(record_kind, audit_bytes(stable_identity))`; witnesses use
`(node_id, generation_operation_id)` and witness changes add `action`; path
effects use `(scope_id, member_node_id, old.path, new.path, old.state,
new.state)`; events use the complete event tuple defined below; and baseline
bindings use `(scope_id, target_node_id, baseline_digest)`. Genesis records use
the corresponding attachment or topology order. Duplicate set keys are invalid.

Text must be valid UTF-8 with **no Unicode normalization**. The exact stored
byte sequence is authoritative. A field that can hold opaque filesystem bytes
uses the bytes type instead. Empty text or bytes and absent remain distinct.
Timestamps are UTC with exactly nine fractional digits. Lists
representing sets are sorted by the tuple named for that record before
encoding, while intrinsically ordered lists keep their specified order. Maps
and floating-point values are forbidden.

In metadata JSONL v1, a canonical-encoding field of type `bytes` is an unpadded
base64url JSON string, and its registered field type distinguishes it from
text. The empty string encodes empty bytes, and JSON `null` encodes an absent
optional bytes value. Export always emits this canonical spelling, and import
rejects padding, non-url alphabet characters, non-zero trailing bits, or any
decoded value whose re-encoding differs. This rule applies equally to node
names, filesystem paths, trash-origin names, and ingest source descriptions.

The digest of a provenance identity is
`SHA-256(audit_bytes("provenance_identity", fields))`. Because `supersedes`
participates, an otherwise identical correction that points to a prior fact
gets a distinct identity. The stored `provenance.identity` must equal that
recomputed digest. Similarly, `event_id` is the SHA-256 digest of the
registered canonical `event_identity` record containing `operation_id` and
`event_ordinal`, and import recomputes it.

A witness `state_digest` is the SHA-256 digest of the registered
`witnessed_state` record containing the exact corresponding `topology_node`.
A baseline witness must match the unique topology node in that same baseline,
and a later `create` witness change must match the node's replay-derived
post-delta topology state. `retire` requires an absent `state_digest` and an
existing active generation. When that node remains a dependency and its state
changes, the same list requires the matching retire/create rotation described
above. Import recomputes these relationships before accepting the witness list
or either chain binding.

The digest of a baseline, event, topology delta, net path-effect list,
witness-change list, attached-metadata delta, canonical mutation, scope-chain
entry, allocation genesis or entry, topology genesis, attached-metadata
genesis, or preview-token record is `SHA-256(audit_bytes(record_kind, fields))`
using its distinct lowercase kind token. A scope-chain entry includes the
stable vault and scope IDs, entry count, optional previous head, and mutation
digest. An allocation entry includes every field and explicit no-change marker
specified below. Allocation genesis encodes its registered `previous_head`
field as absent, never as an all-zero digest, and its digest is the required
`previous_head` of the first allocation entry. Composite records embed child
digests with the digest type; no implementation hashes unframed concatenated
values. Format-v1 golden vectors cover every record kind, absent versus empty
values, Unicode byte distinctions, integer limits, and timestamp encoding, and
export, import, verification, and restore must all reproduce them byte-for-byte.

Kind codes are stable lowercase ASCII tokens registered for the metadata format
version. New registrations preserve existing canonical encodings and update the
registry, kind tests, golden vectors, and this contract together. Metadata
format version 1 event codes are `audit_enroll`, `audit_inherit`,
`content_create`, `content_replace`, `content_revert`, `ingest_observe`,
`node_create`, `node_path`, `photo_authored`, `provenance_add`,
`provenance_supersede`, `tag_assign`, `tag_define`, `tag_delete`, `tag_rename`,
and `tag_unassign`. Attachment codes are `photo_authored`, `provenance`,
`tag_assignment`, and `tag_definition`. Canonical bytewise token order
determines sorting. No registration remaps an existing token, and import
rejects any unknown or non-canonical code for the declared format version.

The zero-based position after that sort becomes `event_ordinal`. The canonical
total order is therefore `(operation_sequence, event_ordinal)`, independent of
filesystem walk, map iteration, or SQL query order. Each affected scope appends
one chain entry that commits the operation's ordered event hashes.
Enrollment-baseline bindings are encoded as
`(scope_id, target_node_id, baseline_digest)` and sorted by canonical scope ID,
target node ID, then digest bytes before the canonical mutation hashes them.
Overlapping scopes can therefore enroll the same subtree without query or map
order affecting the result.

Canonical topology-delta records are sorted separately by changed node ID and
their complete pre/post field bytes, then hashed as one atomic delta. Net path
events are unique by `(scope_id, member_node_id)` within the operation and carry
that delta digest, so multiple or nested batch-move causes cannot collide under
the event key or acquire an incidental replay order.

A higher-level command or job that spans transactions, such as recursive
ingest, may assign one UUIDv4 grouping ID to all of its operations. That
grouping ID is created once for the command or job, and Docbank records and
hashes it with each audited canonical mutation. It never substitutes for the
per-transaction operation ID, acts as the allocation-lineage identity, or
changes canonical ordering. Clients may collapse related operations visually
while verification continues to check each transaction independently.

Enabling the first scope also creates a vault-wide allocation-lineage genesis
that commits a cryptographically random 128-bit lineage ID and the existing
node-ID and operation-sequence allocator high-water marks immediately before
enrollment.

The genesis also commits separate counts and digests for two snapshots. The
first is a complete, canonically sorted topology snapshot containing every
extant node's stable ID, parent, name, file/directory kind, live/trash state,
canonical node timestamps, and available or unknown trash-origin record. The
second is the complete attached-metadata projection defined above. JSONL
carries every genesis record, and import recomputes both digests before
deriving the first enrollment. This vault-wide authority, not a batch's claimed
member or attachment list, establishes which detached roots and authoritative
metadata existed when audit was activated.

For every detached root, genesis freezes its available origin edge as
last-known topology. A later operational `trash_parent` locator clear stays
non-authoritative: it creates no delta and does not alter the replay
projection. The frozen edge therefore survives for closure derivation, so a
still-retained root can be associated with a scope enrolled later. An origin
already absent at genesis uses the unknown-origin representation. A later trash
transition may establish a new last-known origin as part of its authoritative
trash-state delta, independently of the repairable locator.

That same transaction then appends the enrollment as the first ordinary lineage
entry. Copies that enable audit independently therefore start different
lineages even when they inherited the same vault ID and allocator state.

Every authoritative operation from that enrollment onward, audited or not,
appends one allocation-lineage entry in its transaction. An entry commits:

- Its previous lineage head.
- The operation sequence.
- A cryptographically random 128-bit operation ID.
- The ordered node IDs allocated by the operation.
- Both resulting allocator high-water marks.
- Either that operation's canonical mutation hash or an explicit
  no-audited-mutation marker.
- Either its topology-delta digest or an explicit no-topology-mutation marker.
- Either its witness-change count/digest or an explicit no-witness-change
  marker.
- Either its attached-metadata-delta count/digest or an explicit
  no-attached-metadata-change marker.

Every JSONL topology delta resolves to exactly one lineage entry with the same
operation ID and digest, and an entry for a topology-changing transaction cannot
carry the no-topology marker. Every witness-change list also resolves to its
lineage entry and, when an audited mutation exists, to the identical count and
digest in that mutation hash.

Docbank generates the random operation ID once for that transaction and hashes
that same value into the canonical mutation. Independently mutated copies
therefore diverge even when they consume the same numeric IDs in the same
sequence position. The lineage records allocation identity, ancestry,
replayable topology facts, and authoritative attached-metadata transitions
needed for audit verification, not an unaudited operation's file content.

Docbank enforces retention in its application and makes changes to recorded
history detectable. This boundary covers ordinary commands, API clients,
maintenance, software mistakes, and incomplete metadata restores.

An operating-system account that can rewrite SQLite, packs, the executable, and
every backup can still destroy or replace that evidence. Backup manifests and
externally recorded evidence give you an independent comparison. The recorded
bundle contains the stable vault ID, every scope count and head, and the
allocation-lineage count and head.

### Metadata protection boundary

The store enforces the protection boundary independently of API routing. Every
supported logical mutation enters a Go transaction boundary that either records
the complete audited transition or rejects the operation. SQL enforces
relational constraints, while independent Go replay reconciles current state,
memberships, versions, chain heads, and protected blob reachability. Direct
database modification falls outside the supported writer and the stated threat
model. Subsequent verification or metadata export fails on divergence rather
than accepting a false history. The non-authoritative `trash_parent` locator is
the narrow exception: foreign-key cleanup may clear it because immutable audit
origin metadata, not that locator, is the protected fact.

The same protection covers indirect topology effects. Node insertion, direct or
cascading deletion, and parent, name, state, or authoritative timestamp updates
require the guarded operation context whenever any scope exists. That includes
a parent revision or `modified_at` touch caused by child creation or move, and
a content replacement's node `modified_at` change, each appearing in the same
canonical node-state delta even when no path changes. Commit-time validation
proves the complete inherited membership and path-affecting descendant closure,
and matches every deleted node to its topology tombstone. A row does not need
to be audited already for its write to be guarded.

Once any audit scope exists, database guards also cover every insert, update,
direct delete, and cascading delete of tag definitions, tag assignments, ingest
records, and provenance records, whether or not the affected node is audited.
Each changed identity must match exactly one record in the registered
attached-metadata delta. A second touch, an unregistered change, or a cascade
missing one of its assignment tombstones aborts the transaction. Commit-time
validation replays the complete simultaneous delta, enforces immutable ingest
and provenance rules, derives its audited fan-out, and compares the lineage,
canonical mutation, events, and scope heads actually written. There is no
unguarded SQL path for unaudited metadata after activation.

## Deletion and storage maintenance

`docbank document remove` remains a reversible trash operation for audited
nodes. Restore works normally, and both transitions appear in history.

Once audit authority exists, `trash empty --run` and `versions prune --run`
are refused with `audit_mutation_unsupported` (HTTP 409) for every node in the
vault. Their dry runs still work for inspecting impact.

Every current and historical content hash protected by audit stays a blob
reachability root, so GC cannot revoke its catalog authority or unlink its
loose bytes. Repack is allowed because physical pack identity is not part of
the audit promise, and repack must copy and verify every protected live blob
before publishing replacement mappings or retiring sparse source packs.

V1 has **no audit-destruction command**. If a real need justifies one later, it
must be a separate daemon-exclusive recovery workflow rather than a flag on
`rm`, `trash empty`, `gc`, version pruning, the TUI, or the normal web portal.
It must identify one scope by stable ID, produce a dry-run impact inventory,
require a deliberately difficult interactive confirmation, and stay out of
ordinary agent guidance.

## JSONL, backup, and restore

Deterministic JSONL is the portable metadata authority. Current exports use
`docbank-metadata` format version 2 and backup manifest identifier
`docbank-metadata-jsonl-v2`, and restore also accepts version 1. A **zero-scope
v1** stream is valid: it preserves the stable vault ID, content versions and
current-version references, and stable tag, ingest, and provenance identities,
without any audit genesis, allocation lineage, scope, membership, baseline,
mutation, or chain record. Once the first audit scope is enabled, the same
format also requires the complete audit authority below. Every version 1 stream
includes:

- The stable vault ID used to domain-separate audit hashes.
- The node-ID allocator high-water mark.
- Every stable content-version record and node current-version reference.
- Authoritative tag definitions and assignments, every retained ingest record,
  and every provenance record.

When at least one audit scope exists, version 1 also includes:

- Audit scopes and their expected chain count and head.
- The operation-sequence allocator high-water mark.
- The vault-wide allocation-lineage genesis, complete topology-genesis and
  attached-metadata-genesis snapshots with their digests, entries, count, and
  head.
- Sticky node memberships, shared enrollment-baseline batches, and each
  membership's immutable batch reference.
- Baseline ancestor-spine witness generations, later witness-change lists,
  atomic topology deltas, attached-metadata deltas, and their canonical net
  path-effect lists, counts, and digests.
- Immutable audited trash-origin parent IDs and names, including canonical
  unknown-origin records.
- Canonical mutation records and per-scope chain entries.
- Every audit-protected historical blob reference.

Import accepts the zero-scope form only when every audit-specific record is
absent. It validates the vault and stable record identities, node
current-version references, the complete retained ingest set, and every
provenance-to-ingest reference without inventing an audit lineage. An
unreferenced ingest record is still portable authority and cannot be dropped
only because an ingest run created no provenance facts. The first later
`audit enable` creates genesis from that imported current projection.
Conversely, any scope or other audit record requires exactly one valid genesis
and the full cross-bound authority; a partial audit form is rejected.

Export orders records deterministically from one pinned metadata snapshot.
Import validates them in one transaction against a fresh current-schema store,
checking IDs, membership topology, event order, chain hashes and heads, node
revisions, every protected blob reference, and the complete set of referenced
authoritative attachments.

For each enrollment baseline batch, import:

1. Reconstructs the batch and verifies its digest and member set.
2. Replays attached-metadata changes and compares the resulting tag and
   provenance projection with the imported current state.
3. Recomputes complete event sort keys and sorted baseline-binding lists.
4. Rejects a non-canonical event ordinal, duplicate key, kind code, or digest
   order before accepting the chain.

Every membership must resolve to exactly one batch created by the same scope
and operation. Initial memberships resolve to the scope's sole enablement batch.
Imported batches must use normalized, non-overlapping targets and contain
exactly their declared newly adopted members. Two batches for the same scope
and operation cannot assign the same member.

Because ingest and provenance records are immutable, import always rejects
updates. A deletion requires replaying the pre-operation projection to prove
all of these conditions:

- The record belongs solely to unaudited nodes.
- No baseline or historical protected reference retains it.
- For an ingest, no provenance reference remains.
- For a provenance fact, no retained incoming `supersedes` edge remains. Every
  dependent fact participates in the same protected-closure check and deletion
  delta.
- The canonical attached-metadata delta contains every tombstone.

These rules also apply when the transaction has an unrelated audited effect.
The deletion emits no scoped event, while the canonical mutation still binds
the complete delta. Import rejects failed pre/post referential checks, missing
tombstones, and current provenance facts with an absent ingest or supersession
target.

Import builds the vault-wide topology projection from its digested genesis
snapshot and the complete attached-metadata projection from its independently
digested genesis snapshot, then derives active path witnesses from baseline
records. Before applying each later atomic topology delta, it derives the
complete affected member set, old and new paths, and witness changes from the
prior projections, verifies the claimed canonical lists, counts, digests, and
scoped events, and only then installs the post-state. It rejects missing
dependency witnesses, impossible pre-states, duplicate changed-node records,
extra or omitted members, and final replayed topology or active witnesses that
differ from current node authority, including parent, name, live/trash state,
`created_at`, `modified_at`, `trashed_at`, file/directory kind, and immutable
trash-origin state.

At each operation, import also applies the canonical attached-metadata delta to
the prior replayed projection. It rejects an impossible pre-state, missing or
extra changed record, mutable provenance or ingest record, non-canonical
tombstone, or final tag, assignment, provenance, or ingest projection that
differs from current authority. From that verified transition and the replayed
memberships, it derives the scoped fan-out events and whether a canonical
audited mutation is required.

Unknown audit records, internally missing or reordered events, altered baseline
state, dangling versions or attachments, or inconsistent heads fail the import
and never produce a current-tree-only restore.

Import verifies the allocation lineage from its vault-specific genesis through
its declared count and head. Each entry's operation sequence must advance from
the previous tail, its node-ID high-water mark may only stay equal or increase,
and every allocated node ID must agree with that node-allocator transition. The
verified tail (genesis when it has no later entry) must agree with both exported
high-water marks. The operation-sequence high-water mark may exceed the greatest
audit event sequence because unaudited operations still append lineage entries.
Import restores both allocators and their lineage in the same transaction as
metadata authority. The next operation advances from that tail rather than
reusing a gap.

Import also cross-checks the authorities one-to-one:

- Every canonical mutation must have exactly one allocation-lineage entry with
  the same operation sequence, operation ID, and mutation hash. A lineage entry
  marked as unaudited must have no canonical mutation.
- Independently, every topology delta must have exactly one lineage entry with
  the same operation ID and delta digest, and the no-topology marker is valid
  only when no topology delta exists for that operation.
- Every witness-change list must match the allocation entry's count and digest
  and, when a canonical mutation exists, the identical mutation-hash input. The
  no-witness marker is valid only for an empty derived list. Replay must agree
  with the entry's audited/no-audited marker.
- Every attached-metadata delta must match the lineage entry's count and digest
  and, for an audited operation, the identical canonical-mutation input. The
  no-change marker is valid only when no authoritative attached-metadata record
  changed.
- Every affected scope-chain entry must commit that same mutation hash.

Mixing a valid scope history from one branch with a valid allocation lineage
from another therefore fails before publication.

A fresh import with no trusted reference cannot tell a coherently rewritten and
re-chained stream apart from an original one. Downgrade or rollback is
detectable only when you supply a trusted evidence bundle from a prior snapshot
manifest or external record: the stable vault ID, every expected scope count
and head, and the allocation-lineage count and head. Restore and verification
check the complete bundle rather than only audit heads. Independent evidence
remains necessary against an attacker who can replace the repository, manifest,
and history together.

Portable backup capture includes every blob reachable from a current audited
head or historical version. Incremental snapshots may reuse existing backup
packs, while each snapshot's logical metadata describes the complete audit
authority at that point. Every snapshot manifest records the complete evidence
bundle, including allocation-lineage count and head even when the latest
operations were unaudited. Verify and restore must reproduce identical scope
IDs, memberships, event counts and heads, allocation lineage, content hashes,
and deletion protections across loose and packed source vaults. That comparison
also covers the complete authoritative attachment projection for every audited
member and the replayed path-topology projection with every path-effect
commitment.

Normal overwrite restore is forward-only for an existing audited target. While
holding the target hierarchy lock and before cleanup, restore reads the target's
vault ID, verified scope heads, and verified allocation-lineage count and head.
The selected snapshot must carry the same vault ID and, for every existing
scope, prove that the chain at the existing entry count has exactly the existing
head (its final count may be equal or greater). It must make the same prefix
proof for the target's allocation lineage. The snapshot's final allocator
high-water marks must equal its verified lineage tail and cannot be lower than
the target's. A missing scope, shorter chain, divergent audit or
allocation-lineage prefix, pre-audit snapshot, or different vault ID is rejected
before publication.

High-water comparison alone is not enough. Copies restored from one snapshot
share a vault ID and may independently consume the same numeric node IDs and
operation sequences, but their random operation IDs produce different lineage
heads at the first mutation. Neither copy can then overwrite the other through
the normal restore command, even if every scope head still matches. One branch
may overwrite another only when the target's complete allocation lineage is an
exact prefix of the snapshot's lineage, proving that every target allocation
has the same ancestry and meaning in the incoming store.

You can still inspect an older, unrelated, or divergent snapshot or restore it
to a fresh directory, because doing so does not erase an existing promise.
Replacing an audited target with anything that does not preserve or extend all
of its audit and allocation lineages belongs only to the exceptional recovery
workflow, and the ordinary overwrite form of `docbank backup restore` rejects
it.

## One history model, several clients

The daemon API owns the current audit status, bounded node-history, and
independent verification representations. CLI, agents, TUI, and web clients all
consume those models, and none opens SQLite or the blob store directly. Status
and terminal verification proofs expose the stable vault ID, every scope count
and head, and allocation-lineage count and head as one evidence bundle that you
can record externally and use for later expected-state checks.

Event order is canonical and total. The model supports three projections, with
current client availability described below:

- **Scope timeline.** Aggregates changes to every sticky member.
- **Node timeline.** Follows one stable document or directory across paths.
- **Version history.** Filters to content heads and reversions.

Interactive node-history clients show newest first by default, while cursors
preserve stable forward and backward traversal and chain verification reads
canonical order. Events committed in one metadata transaction share an
operation identity, whereas a multi-transaction command such as recursive
ingest shares only its grouping ID. Clients may visually group either level
without collapsing individual node events or presenting the group as one atomic
mutation.

!!! info "Planned"
    Version comparison is planned to use the same canonical event model.
    Comparison is planned to be type-aware without inventing semantic
    equivalence: plain text and canonical metadata may render inline or side by
    side, while images, PDFs, Office documents, and unknown binary formats begin
    with identity and metadata changes plus verified download and open actions.

### CLI and agents

By default, `audit enable` previews its baseline inventory along with
structured vault-wide metadata-retention counts and returns a server-issued
preview token. Because enrollment is permanent, a separate execution supplies
that token and the explicit disclosure acknowledgment. `audit status` reports
the vault authority and can inspect one node's sticky membership. Machine
output uses stable scope, node, operation, lineage, and baseline identities
instead of asking agents to parse prose.

`audit history` exposes a bounded, newest-first node timeline by live path or
stable node ID, and `audit history --scope <scope-id>` returns a bounded,
newest-first timeline across one audit scope. The node timeline's opaque
continuation cursor is bound to the node and to the last canonical
`(operation_sequence, event_ordinal, event_id)` position, so later appends do
not shift older pages. An enrolled baseline member with no later node event
returns an empty timeline. Status membership, rather than event count,
determines whether a node is protected. The projection preserves the canonical
live/trash path-state distinction and turns tag and provenance identity and
pre/post records into a typed attachment change, rather than exposing the
internal canonical encoding or dropping the metadata that explains the event.

`audit verify` pins one metadata snapshot and exports it through the
deterministic metadata-v1 validation boundary, independently replaying every
canonical operation before reporting evidence. While the daemon maintenance gate
keeps that snapshot and its physical reads coherent, verification derives the
distinct blob set from sticky memberships and retained versions and re-hashes
each object through catalog authority. The returned evidence contains stable
identities and terminal counts and heads, not mutable paths.

When a client supplies a previously successful report, verification uses the
same pinned snapshot to prove exact ancestry. Vault and allocation-lineage IDs
must match, the allocation record at the expected count must have the expected
head, and the scope record at each expected count must have that scope's
expected head. Current chains may be equal or longer, and future additional
scopes do not invalidate older evidence. A missing, shorter, or divergent
prefix is reported as a structured verification problem rather than metadata
corruption, so the report still includes current terminal evidence and
protected-byte results.

!!! info "Planned"
    Refused protected destruction will identify every blocking scope in
    structured output.

### TUI

The TUI opens a bounded, newest-first history screen for the selected node.
Each row summarizes the recorded event, and event inspection exposes complete
stable event, operation, scope, node, revision, path-state, version, tag, and
provenance authority without truncating identities. Cursor pagination loads
older pages while keeping the underlying document selection. Nodes outside the
permanent audit boundary are labeled plainly instead of shown with an invented
empty history.

!!! info "Planned"
    Scope-wide timelines, comparison actions, audited-scope badges in the tree,
    independent verification, and permanent enrollment remain outside the TUI.
    Future terminal comparison should keep rich PDF, Office, image, and binary
    rendering in an external viewer rather than overloading the TUI.

### Web portal and kit-ui

The web portal shows the selected node's permanent-protection status and opens
its bounded, newest-first event timeline without losing your current directory,
search result, or selection. Event detail exposes complete canonical
identities, revision and path transitions, content versions, and typed tag or
provenance changes. A separate read-only evidence drawer independently replays
the current history and hashes protected content before reporting allocation
and scope-chain heads. It does not accept earlier evidence, enroll a scope, or
mutate policy.

!!! info "Planned"
    Filterable scope timelines, side-by-side version and metadata comparison,
    scope/member dashboards, backup-evidence correlation, and permanent audit
    enrollment remain outside the web application. Reusable timeline, diff,
    and evidence components belong in kit-ui only when they are sufficiently
    application-neutral.

Neither UI presents exceptional audit destruction as an ordinary action.
