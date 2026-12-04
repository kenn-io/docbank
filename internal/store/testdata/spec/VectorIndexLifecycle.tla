------------------------ MODULE VectorIndexLifecycle ------------------------
(***************************************************************************)
(* Concurrency protocol for Docbank's vector index generations across      *)
(* competing builders, leased readers, and reclamation.                    *)
(*                                                                         *)
(* Models the SQL-backed state in vector_index_generations,                *)
(* vector_index_sets, vector_index_leases, and vector_index_builds:        *)
(*   - A build claim fences mutations via claimOwner.                      *)
(*   - In-place updates bump genRev[g] before modifying g's sets so active *)
(*     leased views report ErrVectorIndexSourceStale (including ABA        *)
(*     remove+restore back to the same manifest checksum).                 *)
(*   - Full rebuilds stage a new generation with generation-scoped sets    *)
(*     (PerGenSets) so removing a set never disturbs a leased generation.  *)
(*   - Reclamation marks unleased non-head generations reclaiming=TRUE     *)
(*     (ReclaimReserves) before dropping Kit data so no builder can resume *)
(*     or publish a generation being reclaimed.                            *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
    Gens,            \* generation IDs, e.g. {"g1", "g2"}
    Sets,            \* vector set IDs, e.g. {"s1", "s2"}
    Builders,        \* builder actors, e.g. {"b1", "b2"}
    MaxRev,          \* finite revision bound, e.g. 3
    PerGenSets,      \* TRUE: vector_index_sets scoped by generation_id
    RevisionFence,   \* TRUE: in-place updates bump revision & views check it
    ReclaimReserves  \* TRUE: reclaim sets reclaiming=1 before dropping Kit rows

None == "none"

VARIABLES
    head,           \* active published generation, or None
    headUpdating,   \* TRUE while vector_index_heads.source_manifest_checksum = ''
    genExists,      \* [Gens -> BOOLEAN]: metadata row exists
    kitData,        \* [Gens -> SUBSET Sets]: sets stored in Kit for g
    genRev,         \* [Gens -> 0..MaxRev]: revision counter
    reclaiming,     \* [Gens -> BOOLEAN]: reserved for reclamation
    claimOwner,     \* current build claim owner, or None
    builderGen,     \* [Builders -> Gens \cup {None}]: staged/updating gen
    leasedGen,      \* reader's leased generation, or None
    leasedRev,      \* revision captured when reader opened VectorIndexView
    leasedSnap,     \* kitData[leasedGen] at the moment the lease was taken
    readOutcome     \* "none", "ok", "stale", or "corrupt"

vars == <<head, headUpdating, genExists, kitData, genRev, reclaiming, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

TypeOK ==
    /\ head \in Gens \cup {None}
    /\ headUpdating \in BOOLEAN
    /\ genExists \in [Gens -> BOOLEAN]
    /\ kitData \in [Gens -> SUBSET Sets]
    /\ genRev \in [Gens -> 0..MaxRev]
    /\ reclaiming \in [Gens -> BOOLEAN]
    /\ claimOwner \in Builders \cup {None}
    /\ builderGen \in [Builders -> Gens \cup {None}]
    /\ leasedGen \in Gens \cup {None}
    /\ leasedRev \in 0..MaxRev
    /\ leasedSnap \in SUBSET Sets
    /\ readOutcome \in {"none", "ok", "stale", "corrupt"}

Init ==
    /\ head = "g1"
    /\ headUpdating = FALSE
    /\ genExists = [g \in Gens |-> g = "g1"]
    /\ kitData = [g \in Gens |-> IF g = "g1" THEN Sets ELSE {}]
    /\ genRev = [g \in Gens |-> IF g = "g1" THEN 1 ELSE 0]
    /\ reclaiming = [g \in Gens |-> FALSE]
    /\ claimOwner = None
    /\ builderGen = [b \in Builders |-> None]
    /\ leasedGen = None
    /\ leasedRev = 0
    /\ leasedSnap = {}
    /\ readOutcome = "none"

(* Build claims and preparation *)

Claim(b) ==
    /\ b \in Builders
    /\ claimOwner' = b
    /\ builderGen' = [builderGen EXCEPT ![b] = None]
    /\ UNCHANGED <<head, headUpdating, genExists, kitData, genRev, reclaiming, leasedGen, leasedRev, leasedSnap, readOutcome>>

PrepareInPlace(b) ==
    /\ b \in Builders
    /\ claimOwner = b
    /\ head /= None
    /\ genExists[head]
    /\ ~reclaiming[head]
    /\ genRev[head] < MaxRev
    /\ headUpdating' = TRUE
    /\ genRev' = IF RevisionFence
                 THEN [genRev EXCEPT ![head] = @ + 1]
                 ELSE genRev
    /\ builderGen' = [builderGen EXCEPT ![b] = head]
    /\ UNCHANGED <<head, genExists, kitData, reclaiming, claimOwner, leasedGen, leasedRev, leasedSnap, readOutcome>>

PrepareRebuild(b, g) ==
    /\ b \in Builders
    /\ g \in Gens
    /\ claimOwner = b
    /\ ~genExists[g]
    /\ genExists' = [genExists EXCEPT ![g] = TRUE]
    /\ kitData' = [kitData EXCEPT ![g] = {}]
    /\ genRev' = [genRev EXCEPT ![g] = 1]
    /\ reclaiming' = [reclaiming EXCEPT ![g] = FALSE]
    /\ builderGen' = [builderGen EXCEPT ![b] = g]
    /\ UNCHANGED <<head, headUpdating, claimOwner, leasedGen, leasedRev, leasedSnap, readOutcome>>

(* Fenced set mutations *)

RemoveSet(b, s) ==
    /\ b \in Builders
    /\ s \in Sets
    /\ claimOwner = b
    /\ LET g == builderGen[b] IN
       /\ g /= None
       /\ genExists[g]
       /\ ~reclaiming[g]
       /\ s \in kitData[g]
       /\ kitData' = IF PerGenSets
                     THEN [kitData EXCEPT ![g] = @ \ {s}]
                     ELSE [x \in Gens |-> kitData[x] \ {s}]
    /\ UNCHANGED <<head, headUpdating, genExists, genRev, reclaiming, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

SaveSet(b, s) ==
    /\ b \in Builders
    /\ s \in Sets
    /\ claimOwner = b
    /\ LET g == builderGen[b] IN
       /\ g /= None
       /\ genExists[g]
       /\ ~reclaiming[g]
       /\ s \notin kitData[g]
       /\ kitData' = [kitData EXCEPT ![g] = @ \cup {s}]
    /\ UNCHANGED <<head, headUpdating, genExists, genRev, reclaiming, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

Publish(b) ==
    /\ b \in Builders
    /\ claimOwner = b
    /\ LET g == builderGen[b] IN
       /\ g /= None
       /\ genExists[g]
       /\ (~ReclaimReserves \/ ~reclaiming[g])
       /\ head' = g
    /\ headUpdating' = FALSE
    /\ builderGen' = [builderGen EXCEPT ![b] = None]
    /\ UNCHANGED <<genExists, kitData, genRev, reclaiming, claimOwner, leasedGen, leasedRev, leasedSnap, readOutcome>>

(* Leased readers *)

AcquireLease ==
    /\ leasedGen = None
    /\ head /= None
    /\ ~headUpdating
    /\ genExists[head]
    /\ leasedGen' = head
    /\ leasedRev' = genRev[head]
    /\ leasedSnap' = kitData[head]
    /\ readOutcome' = "none"
    /\ UNCHANGED <<head, headUpdating, genExists, kitData, genRev, reclaiming, claimOwner, builderGen>>

ReadLeased ==
    /\ leasedGen /= None
    /\ readOutcome' =
         IF RevisionFence /\ genRev[leasedGen] /= leasedRev THEN "stale"
         ELSE IF ~genExists[leasedGen] \/ kitData[leasedGen] /= leasedSnap THEN "corrupt"
         ELSE "ok"
    /\ UNCHANGED <<head, headUpdating, genExists, kitData, genRev, reclaiming, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap>>

ReleaseLease ==
    /\ leasedGen /= None
    /\ leasedGen' = None
    /\ leasedRev' = 0
    /\ leasedSnap' = {}
    /\ readOutcome' = "none"
    /\ UNCHANGED <<head, headUpdating, genExists, kitData, genRev, reclaiming, claimOwner, builderGen>>

(* Reclamation: two-step (reserve -> drop Kit data -> delete metadata) *)

ReserveReclaim(g) ==
    /\ g \in Gens
    /\ genExists[g]
    /\ g /= head
    /\ g /= leasedGen
    /\ ~reclaiming[g]
    /\ reclaiming' = [reclaiming EXCEPT ![g] = TRUE]
    /\ UNCHANGED <<head, headUpdating, genExists, kitData, genRev, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

DropReclaimedKitData(g) ==
    /\ g \in Gens
    /\ genExists[g]
    /\ IF ReclaimReserves THEN reclaiming[g] ELSE (g /= head /\ g /= leasedGen)
    /\ kitData[g] /= {}
    /\ kitData' = [kitData EXCEPT ![g] = {}]
    /\ UNCHANGED <<head, headUpdating, genExists, genRev, reclaiming, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

DeleteReclaimedMeta(g) ==
    /\ g \in Gens
    /\ genExists[g]
    /\ IF ReclaimReserves THEN reclaiming[g] ELSE (g /= head /\ g /= leasedGen)
    /\ kitData[g] = {}
    /\ genExists' = [genExists EXCEPT ![g] = FALSE]
    /\ reclaiming' = [reclaiming EXCEPT ![g] = FALSE]
    /\ UNCHANGED <<head, headUpdating, kitData, genRev, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

(* Canonical orphan purge (collectOrphanEmbeddingArtifactsTx): in SQL,
   deleting embedding_vector_sets cascades to embedding_vector_rows while
   vector_index_sets and Kit chunks remain until index cleanup. This model
   abstracts that loss of resolvable rows as removing s from kitData[g],
   bumping genRev[g] on affected generations when RevisionFence is enabled, and
   clearing vector_index_heads.source_manifest_checksum (headUpdating = TRUE)
   so leased readers observe ErrVectorIndexSourceStale instead of missing rows. *)
PurgeCanonicalSet(s) ==
    /\ s \in Sets
    /\ \E g \in Gens : genExists[g] /\ s \in kitData[g]
    /\ \A g \in Gens : (genExists[g] /\ s \in kitData[g]) => genRev[g] < MaxRev
    /\ kitData' = [g \in Gens |-> IF genExists[g] THEN kitData[g] \ {s} ELSE kitData[g]]
    /\ genRev' = IF RevisionFence
                 THEN [g \in Gens |-> IF genExists[g] /\ s \in kitData[g] THEN genRev[g] + 1 ELSE genRev[g]]
                 ELSE genRev
    /\ headUpdating' = IF head /= None /\ s \in kitData[head] THEN TRUE ELSE headUpdating
    /\ UNCHANGED <<head, genExists, reclaiming, claimOwner, builderGen, leasedGen, leasedRev, leasedSnap, readOutcome>>

Next ==
    \/ \E b \in Builders : Claim(b) \/ PrepareInPlace(b) \/ Publish(b)
    \/ \E b \in Builders, g \in Gens : PrepareRebuild(b, g)
    \/ \E b \in Builders, s \in Sets : RemoveSet(b, s) \/ SaveSet(b, s)
    \/ \E s \in Sets : PurgeCanonicalSet(s)
    \/ AcquireLease \/ ReadLeased \/ ReleaseLease
    \/ \E g \in Gens : ReserveReclaim(g) \/ DropReclaimedKitData(g) \/ DeleteReclaimedMeta(g)

Spec == Init /\ [][Next]_vars

(* Safety invariants *)

\* A leased reader never silently reads mutated or dropped rows: either the
\* generation is untouched (e.g. during a full rebuild onto another generation)
\* or the revision check detects the in-place update as stale_index.
NoCorruptRead == readOutcome /= "corrupt"

\* The published head always has intact metadata and is never reserved for reclaim.
HeadIntact == head /= None => (genExists[head] /\ ~reclaiming[head])

\* A leased generation is never dropped or reserved for reclamation.
LeaseProtected == leasedGen /= None => (genExists[leasedGen] /\ ~reclaiming[leasedGen])
=============================================================================
