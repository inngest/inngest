------------------------ MODULE QueueV2PipelineOrder ------------------------
(*
 * Queue V2 staging, pipeline ordering, split-lock transitions, batch rollback,
 * mid-apply error fencing, cross-pointer ItemKey uniqueness, truncation, and
 * Primary/Follower logical parity specification.
 *
 * Models WHAT WE EXPECT in Queue V2 (the required safety contract, not current
 * Go bugs):
 *   - 2 replicas (Primary, Follower) with independent hot/cold tiers and
 *     independent checkpoints/pruning, plus PromoteFollower failover.
 *   - 2 pointers and 2 ItemKeys, enforcing partition-wide ItemKey uniqueness
 *     across ALL pointers (A5: Primary prevalidates across pointers without
 *     follower cold reads).
 *   - Requeue never moves an item across pointers (Requeue.NewPointer removed).
 *   - Staged unapplied cancels carry their cancelSeq (A13): an unapplied cancel
 *     at cancelSeq blocks Claim/ConfirmLease for enqSeq <= cancelSeq
 *     (NoClaimAfterCancelInWAL) and NEVER hides a newer enqueue with
 *     enqSeq > cancelSeq (NewJobNotHiddenByEarlierCancel).
 *   - Split-lock transitions:
 *       * prov -> inProg: inProg.Put precedes prov.Delete under stripe lock so
 *         concurrent ClaimBatch never double-leases a cold item.
 *       * inProg -> cold delete (Ack): coldAckTombstone is recorded before
 *         releasing inProg so concurrent ClaimBatch never resurrects an acked
 *         cold item.
 *   - MutateItemByID pipeline recheck: waits for any unapplied op on the same
 *     ItemKey before staging (lastConflictLocked).
 *   - EnqueueBatch rollback bumps coldMutateGen (A12) so any concurrent
 *     off-commitMu ClaimBatch scan detects staleness and never leases a
 *     rolled-back batch item.
 *   - ErrApplyIncomplete mid-apply failure blocks Checkpoint, ExportSnapshot,
 *     and further primary staging.
 *   - TruncateUnapplied preserves unassigned staged pending entries (seq = 0).
 *   - No cold write above persistedCommit on either replica.
 *
 * Run model checks with everystate:
 *   everystate -workers 2 -deadlock -config QueueV2PipelineOrder.cfg QueueV2PipelineOrder.tla
 *   everystate -workers 2 -deadlock -config QueueV2PipelineOrder_Bug<Name>.cfg QueueV2PipelineOrder.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Items,
    Pointers,
    MaxSeq,
    MaxFailovers,
    MaxTruncates,
    \* Negative-control bug switches (all FALSE in clean/conformance configs)
    BugClaimSeesUnappliedCancel,
    BugCancelHidesNewerEnqueue,
    BugProvToInProgDoubleLease,
    BugCrossPointerDuplicateEnqueue,
    BugBatchRollbackSkipsColdGen,
    BugCheckpointAfterApplyIncomplete,
    BugTruncateClearsUnassignedStagedKey,
    BugAckDropsInProgBeforeTombstone

ASSUME Items # {}
ASSUME Pointers # {}
ASSUME MaxSeq >= 3
ASSUME MaxFailovers \in Nat
ASSUME MaxTruncates \in Nat

Replicas == {1, 2}
OptItem == {"none"} \cup Items
OptPtr == {"none"} \cup Pointers
Seqs == 0..MaxSeq
Symmetry == Permutations(Items) \cup Permutations(Pointers)

Max2(a, b) == IF a >= b THEN a ELSE b

EmptyPtrItem == [p \in Pointers |-> [k \in Items |-> 0]]
NoInProg == [active |-> FALSE, ptr |-> "none", enqSeq |-> 0, isCold |-> FALSE]
NoProv == [active |-> FALSE, ptr |-> "none", enqSeq |-> 0]
NoScan == [active |-> FALSE, ptr |-> "none", item |-> "none", enqSeq |-> 0,
           genBumped |-> FALSE]
NoSplit == [active |-> FALSE, ptr |-> "none", item |-> "none", enqSeq |-> 0]
NoStager == [active |-> FALSE, ptr |-> "none", item |-> "none", lost |-> FALSE]

InitReplica == [
    appliedSeq      |-> 0,
    ckptSeq         |-> 0,
    applyIncomplete |-> FALSE,
    hot             |-> EmptyPtrItem,
    cold            |-> EmptyPtrItem,
    inProg          |-> [k \in Items |-> NoInProg],
    itemCancel      |-> [k \in Items |-> 0],
    coldAckTomb     |-> [k \in Items |-> 0],
    mutated         |-> [k \in Items |-> FALSE],
    coldDelPending  |-> NoSplit
]

VARIABLES
    wal,
    totalStaged,
    primary,
    commitSeq,
    persistedCommit,
    failovers,
    truncs,
    unappliedCancels,
    prov,
    claimScan,
    unassignedStager,
    provToInProgSplit,
    batchRollbackPending,
    rolledBackItems,
    doubleLeaseBad,
    ackResurrectBad,
    claimedRolledBackBad,
    coldWriteBad,
    ckptOrSnapAfterIncompBad,
    rep

vars == <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
          unappliedCancels, prov, claimScan, unassignedStager,
          provToInProgSplit, batchRollbackPending, rolledBackItems,
          doubleLeaseBad, ackResurrectBad, claimedRolledBackBad, coldWriteBad,
          ckptOrSnapAfterIncompBad, rep>>

Follower == IF primary = 1 THEN 2 ELSE 1

-----------------------------------------------------------------------------
(* Helpers *)

\* Whether cold row (p, k) on replica r is logically queued (not leased in
\* inProg, not ack-tombstoned, not canceled).
IsColdQueued(r, p, k) ==
    LET e == rep[r].cold[p][k]
    IN /\ e > 0
       /\ ~(rep[r].inProg[k].active /\ rep[r].inProg[k].ptr = p)
       /\ rep[r].coldAckTomb[k] < e
       /\ rep[r].itemCancel[k] < e

\* Whether item k is live (queued hot, queued cold, or leased inProg) on ptr p.
ItemLiveAtPtr(r, p, k) ==
    \/ rep[r].hot[p][k] > 0
    \/ IsColdQueued(r, p, k)
    \/ (rep[r].inProg[k].active /\ rep[r].inProg[k].ptr = p)

\* Whether any physical cold row exists on pointer p on replica r (d.ColdCount() > 0).
AnyColdOnPtr(r, p) ==
    \E k \in Items : rep[r].cold[p][k] > 0

\* Active queued enqSeq of (p, k) on replica r (0 if not queued).
QueuedEnqSeq(r, p, k) ==
    IF rep[r].hot[p][k] > 0 THEN rep[r].hot[p][k]
    ELSE IF IsColdQueued(r, p, k) THEN rep[r].cold[p][k]
    ELSE 0

\* Whether an unapplied cancel entry c matches (k, enqSeq).
\* Clean (A13): only cancels jobs with enqSeq <= c.cancelSeq.
\* BugCancelHidesNewerEnqueue: ignores cancelSeq and matches any enqueue of k.
CancelEntryMatches(c, k, enqSeq) ==
    /\ c.item = k
    /\ (BugCancelHidesNewerEnqueue \/ enqSeq <= c.cancelSeq)

UnappliedCancelBlocks(k, enqSeq) ==
    \E c \in unappliedCancels : CancelEntryMatches(c, k, enqSeq)

\* Whether k has an unapplied staged Enqueue (not superseded by a later staged
\* CancelItem) in wal[(appliedSeq+1)..Len(wal)].
HasUnappliedEnqueue(k, checkAllPtrs, targetPtr) ==
    \E s \in (rep[primary].appliedSeq + 1)..Len(wal) :
        /\ wal[s].kind \in {"Enqueue", "EnqueueBatch"}
        /\ wal[s].item = k
        /\ (checkAllPtrs \/ wal[s].ptr = targetPtr)
        /\ ~\E c \in (s + 1)..Len(wal) :
               wal[c].kind = "CancelItem" /\ wal[c].item = k

\* Whether any unapplied staged op on primary touches item k (lastConflictLocked).
HasUnappliedOpForItem(k) ==
    \E s \in (rep[primary].appliedSeq + 1)..Len(wal) : wal[s].item = k

BumpPrimaryColdGen ==
    IF claimScan.active
    THEN claimScan' = [claimScan EXCEPT !.genBumped = TRUE]
    ELSE UNCHANGED claimScan

PruneUnappliedCancelsUpTo(s) ==
    {c \in unappliedCancels : c.cancelSeq > s}

-----------------------------------------------------------------------------
(* Initial State *)

Init ==
    /\ wal = <<>>
    /\ totalStaged = 0
    /\ primary = 1
    /\ commitSeq = 0
    /\ persistedCommit = 0
    /\ failovers = 0
    /\ truncs = 0
    /\ unappliedCancels = {}
    /\ prov = [k \in Items |-> NoProv]
    /\ claimScan = NoScan
    /\ unassignedStager = NoStager
    /\ provToInProgSplit = NoSplit
    /\ batchRollbackPending = NoSplit
    /\ rolledBackItems = {}
    /\ doubleLeaseBad = FALSE
    /\ ackResurrectBad = FALSE
    /\ claimedRolledBackBad = FALSE
    /\ coldWriteBad = FALSE
    /\ ckptOrSnapAfterIncompBad = FALSE
    /\ rep = [r \in Replicas |-> InitReplica]

-----------------------------------------------------------------------------
(* Pre-WAL Pending Registration & Staging Actions on Primary *)

PrimaryCanStage ==
    /\ ~rep[primary].applyIncomplete
    /\ ~rep[primary].coldDelPending.active
    /\ ~provToInProgSplit.active
    /\ ~batchRollbackPending.active
    /\ Len(wal) < MaxSeq
    /\ totalStaged < MaxSeq

\* Register an unassigned pending enqueue (seq = 0) before stageOrderMu.
RegisterUnassignedEnqueue(p, k) ==
    /\ PrimaryCanStage
    /\ truncs < MaxTruncates
    /\ ~unassignedStager.active
    /\ Len(wal) > commitSeq
    /\ ~\E p2 \in Pointers : ItemLiveAtPtr(primary, p2, k)
    /\ ~HasUnappliedEnqueue(k, TRUE, p)
    /\ unassignedStager' = [active |-> TRUE, ptr |-> p, item |-> k, lost |-> FALSE]
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

\* Assign WAL seq and stage the registered pending enqueue.
StageRegisteredEnqueue ==
    /\ PrimaryCanStage
    /\ unassignedStager.active
    /\ ~unassignedStager.lost
    /\ LET p == unassignedStager.ptr
           k == unassignedStager.item
       IN /\ ~\E p2 \in Pointers : ItemLiveAtPtr(primary, p2, k)
          /\ ~HasUnappliedEnqueue(k, TRUE, p)
          /\ wal' = Append(wal, [kind |-> "Enqueue", item |-> k, ptr |-> p,
                                 enqSeq |-> Len(wal) + 1])
          /\ totalStaged' = totalStaged + 1
          /\ unassignedStager' = NoStager
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

\* Direct Enqueue(p, k) prevalidation and staging.
\* Clean (A5): checks ALL pointers for live duplicates.
\* BugCrossPointerDuplicateEnqueue: checks only target pointer p.
StageEnqueue(p, k) ==
    /\ PrimaryCanStage
    /\ ~(unassignedStager.active /\ ~unassignedStager.lost /\ unassignedStager.item = k)
    /\ IF BugCrossPointerDuplicateEnqueue
       THEN /\ ~ItemLiveAtPtr(primary, p, k)
            /\ ~HasUnappliedEnqueue(k, FALSE, p)
       ELSE /\ ~\E p2 \in Pointers : ItemLiveAtPtr(primary, p2, k)
            /\ ~HasUnappliedEnqueue(k, TRUE, p)
    /\ wal' = Append(wal, [kind |-> "Enqueue", item |-> k, ptr |-> p,
                           enqSeq |-> Len(wal) + 1])
    /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Stage an EnqueueBatch whose child 0 is (p, k) (direct-cold candidate) and
\* whose child 1 may fail during apply, triggering rollback of child 0.
StageEnqueueBatch(p, k) ==
    /\ PrimaryCanStage
    /\ rolledBackItems = {}
    /\ AnyColdOnPtr(primary, p)
    /\ ~(unassignedStager.active /\ ~unassignedStager.lost /\ unassignedStager.item = k)
    /\ ~\E p2 \in Pointers : ItemLiveAtPtr(primary, p2, k)
    /\ ~HasUnappliedEnqueue(k, TRUE, p)
    /\ wal' = Append(wal, [kind |-> "EnqueueBatch", item |-> k, ptr |-> p,
                           enqSeq |-> Len(wal) + 1])
    /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Direct 1-step Claim for a hot item on Primary (checks unappliedCancels).
StageClaimHot(p, k) ==
    /\ PrimaryCanStage
    /\ ~prov[k].active
    /\ ~rep[primary].inProg[k].active
    /\ LET e == rep[primary].hot[p][k]
       IN /\ e > 0
          /\ rep[primary].itemCancel[k] < e
          /\ (BugClaimSeesUnappliedCancel \/ ~UnappliedCancelBlocks(k, e))
          /\ wal' = Append(wal, [kind |-> "Claim", item |-> k, ptr |-> p,
                                 enqSeq |-> e])
          /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Volatile ClaimBatch provisional reservation on Primary (runs off commitMu).
\* Can race with prov->inProg split (when buggy) or inProg->cold delete split.
ClaimBatchProvisional(p, k) ==
    /\ ~rep[primary].applyIncomplete
    /\ ~prov[k].active
    /\ ~rep[primary].inProg[k].active
    /\ LET hotE == rep[primary].hot[p][k]
           coldE == rep[primary].cold[p][k]
           e == IF hotE > 0 THEN hotE ELSE coldE
       IN /\ e > 0
          /\ rep[primary].itemCancel[k] < e
          /\ rep[primary].coldAckTomb[k] < e
          /\ prov' = [prov EXCEPT ![k] = [active |-> TRUE, ptr |-> p, enqSeq |-> e]]
          /\ doubleLeaseBad' = (doubleLeaseBad \/
                                (provToInProgSplit.active /\ provToInProgSplit.item = k))
          /\ ackResurrectBad' = (ackResurrectBad \/
                                 (rep[primary].coldDelPending.active /\
                                  rep[primary].coldDelPending.item = k /\
                                  rep[primary].coldDelPending.enqSeq = e))
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

\* Off-commitMu ClaimBatch cold scan on Primary: captures (p, k, enqSeq) and
\* snapshots coldMutateGen (genBumped = FALSE). May run concurrently with
\* batchRollbackPending, provToInProgSplit, or coldDelPending.
ClaimBatchColdScan(p, k) ==
    /\ ~rep[primary].applyIncomplete
    /\ ~claimScan.active
    /\ ~prov[k].active
    /\ ~rep[primary].inProg[k].active
    /\ LET e == rep[primary].cold[p][k]
       IN /\ e > 0
          /\ rep[primary].hot[p][k] = 0
          /\ rep[primary].itemCancel[k] < e
          /\ rep[primary].coldAckTomb[k] < e
          /\ claimScan' = [active |-> TRUE, ptr |-> p, item |-> k, enqSeq |-> e,
                           genBumped |-> FALSE]
          /\ doubleLeaseBad' = (doubleLeaseBad \/
                                (provToInProgSplit.active /\ provToInProgSplit.item = k))
          /\ ackResurrectBad' = (ackResurrectBad \/
                                 (rep[primary].coldDelPending.active /\
                                  rep[primary].coldDelPending.item = k /\
                                  rep[primary].coldDelPending.enqSeq = e))
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, unassignedStager, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Stage a Claim from an active cold ClaimBatchScan after dropStaleClaimsLocked.
StageClaimFromColdScan ==
    /\ PrimaryCanStage
    /\ claimScan.active
    /\ LET p == claimScan.ptr
           k == claimScan.item
           e == claimScan.enqSeq
           \* dropStaleClaimsLocked checks anyCold and coldAckTomb; it only
           \* re-reads the exact cold index when coldMutateGen changed (genBumped).
           coldOK == /\ AnyColdOnPtr(primary, p)
                     /\ rep[primary].coldAckTomb[k] < e
                     /\ (claimScan.genBumped => rep[primary].cold[p][k] = e)
           notInProgOrProv == ~rep[primary].inProg[k].active /\ ~prov[k].active
           notAppliedCancel == rep[primary].itemCancel[k] < e
           notStagedCancel == BugClaimSeesUnappliedCancel \/ ~UnappliedCancelBlocks(k, e)
           passes == coldOK /\ notInProgOrProv /\ notAppliedCancel /\ notStagedCancel
       IN IF passes
          THEN /\ wal' = Append(wal, [kind |-> "Claim", item |-> k, ptr |-> p,
                                      enqSeq |-> e])
               /\ totalStaged' = totalStaged + 1
               /\ claimScan' = NoScan
               /\ claimedRolledBackBad' =
                    (claimedRolledBackBad \/
                     ([item |-> k, enqSeq |-> e] \in rolledBackItems /\
                      QueuedEnqSeq(primary, p, k) # e))
          ELSE /\ claimScan' = NoScan
               /\ UNCHANGED <<wal, totalStaged, claimedRolledBackBad>>
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, unassignedStager, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Stage ConfirmLease for a provisional reservation on Primary.
StageConfirmLease(k) ==
    /\ PrimaryCanStage
    /\ prov[k].active
    /\ LET p == prov[k].ptr
           e == prov[k].enqSeq
       IN /\ ~rep[primary].inProg[k].active
          /\ rep[primary].itemCancel[k] < e
          /\ rep[primary].coldAckTomb[k] < e
          /\ (BugClaimSeesUnappliedCancel \/ ~UnappliedCancelBlocks(k, e))
          /\ QueuedEnqSeq(primary, p, k) = e
          /\ wal' = Append(wal, [kind |-> "ConfirmLease", item |-> k, ptr |-> p,
                                 enqSeq |-> e])
          /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Stage Requeue for an actively leased item (SAME pointer only; NewPointer removed).
StageRequeue(k) ==
    /\ PrimaryCanStage
    /\ rep[primary].inProg[k].active
    /\ LET ip == rep[primary].inProg[k]
       IN /\ wal' = Append(wal, [kind |-> "Requeue", item |-> k, ptr |-> ip.ptr,
                                 enqSeq |-> ip.enqSeq])
          /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Stage Ack for an actively leased item.
StageAck(k) ==
    /\ PrimaryCanStage
    /\ rep[primary].inProg[k].active
    /\ LET ip == rep[primary].inProg[k]
       IN /\ wal' = Append(wal, [kind |-> "Ack", item |-> k, ptr |-> ip.ptr,
                                 enqSeq |-> ip.enqSeq])
          /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

\* Stage CancelItem(k). Point-in-time: adds [item |-> k, cancelSeq |-> seq] to
\* unappliedCancels so subsequent claims of enqSeq <= seq are blocked immediately.
StageCancelItem(k) ==
    /\ PrimaryCanStage
    /\ ~\E c \in unappliedCancels : c.item = k
    /\ LET s == Len(wal) + 1
       IN /\ wal' = Append(wal, [kind |-> "CancelItem", item |-> k,
                                 ptr |-> "none", enqSeq |-> 0])
          /\ totalStaged' = totalStaged + 1
          /\ unappliedCancels' = unappliedCancels \cup
                                 {[item |-> k, cancelSeq |-> s]}
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs, prov,
                   claimScan, unassignedStager, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

\* Stage MutateItemByID(p, k): requires pipeline recheck (no unapplied op for k).
StageMutateItemByID(p, k) ==
    /\ PrimaryCanStage
    /\ ~HasUnappliedOpForItem(k)
    /\ ~rep[primary].inProg[k].active
    /\ ~prov[k].active
    /\ ~rep[primary].mutated[k]
    /\ LET e == QueuedEnqSeq(primary, p, k)
       IN /\ e > 0
          /\ wal' = Append(wal, [kind |-> "MutateItemByID", item |-> k,
                                 ptr |-> p, enqSeq |-> e])
          /\ totalStaged' = totalStaged + 1
    /\ UNCHANGED <<primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

-----------------------------------------------------------------------------
(* Commit, Persistence, Truncation *)

AdvanceCommit ==
    /\ commitSeq < Len(wal)
    /\ commitSeq' = commitSeq + 1
    /\ UNCHANGED <<wal, totalStaged, primary, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad, rep>>

AdvancePersistedCommit ==
    /\ persistedCommit < commitSeq
    /\ persistedCommit' = commitSeq
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, failovers, truncs, unappliedCancels,
                   prov, claimScan, unassignedStager, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

\* Truncate uncommitted WAL suffix above commitSeq.
\* Clean: preserves unassignedStager (seq = 0).
\* BugTruncateClearsUnassignedStagedKey: wipes unassignedStager too!
TruncateUnapplied ==
    /\ truncs < MaxTruncates
    /\ Len(wal) > commitSeq
    /\ ~provToInProgSplit.active
    /\ ~batchRollbackPending.active
    /\ wal' = SubSeq(wal, 1, commitSeq)
    /\ truncs' = truncs + 1
    /\ unappliedCancels' = {c \in unappliedCancels : c.cancelSeq <= commitSeq}
    /\ IF BugTruncateClearsUnassignedStagedKey /\ unassignedStager.active
       THEN unassignedStager' = [unassignedStager EXCEPT !.lost = TRUE]
       ELSE UNCHANGED unassignedStager
    /\ UNCHANGED <<totalStaged, primary, commitSeq, persistedCommit, failovers, prov,
                   claimScan, provToInProgSplit, batchRollbackPending,
                   rolledBackItems, doubleLeaseBad, ackResurrectBad,
                   claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

-----------------------------------------------------------------------------
(* Deterministic WAL Apply & Split-Lock Transitions (Primary and Follower) *)

ApplyEnqueueState(rs, p, k, s) ==
    IF \E p2 \in Pointers :
          (rs.hot[p2][k] > 0 \/
           (rs.cold[p2][k] > 0 /\ rs.coldAckTomb[k] < rs.cold[p2][k] /\ rs.itemCancel[k] < rs.cold[p2][k]) \/
           (rs.inProg[k].active /\ rs.inProg[k].ptr = p2))
       /\ ~BugCrossPointerDuplicateEnqueue
    THEN [rs EXCEPT !.appliedSeq = s]
    ELSE [rs EXCEPT !.hot[p][k] = s,
                    !.mutated[k] = FALSE,
                    !.appliedSeq = s]

ApplyNext(r) ==
    /\ ~rep[r].applyIncomplete
    /\ ~rep[r].coldDelPending.active
    /\ (r = primary => (~provToInProgSplit.active /\ ~batchRollbackPending.active))
    /\ rep[r].appliedSeq < commitSeq
    /\ LET s == rep[r].appliedSeq + 1
           rec == wal[s]
           rs == rep[r]
           k == rec.item
           p == rec.ptr
           e == rec.enqSeq
       IN
       CASE rec.kind \in {"Enqueue", "EnqueueBatch"} ->
              /\ rep' = [rep EXCEPT ![r] = ApplyEnqueueState(rs, p, k, s)]
              /\ UNCHANGED <<unappliedCancels, prov, claimScan, provToInProgSplit>>

         [] rec.kind \in {"Claim", "ConfirmLease"} ->
              LET isHot == rs.hot[p][k] = e
                  isCold == ~isHot /\ rs.cold[p][k] = e /\
                            rs.coldAckTomb[k] < e /\ rs.itemCancel[k] < e
                  canClaim == /\ ~rs.inProg[k].active
                              /\ rs.itemCancel[k] < e
                              /\ rs.coldAckTomb[k] < e
                              /\ (isHot \/ isCold)
              IN
              /\ ~(BugProvToInProgDoubleLease /\ r = primary /\
                   rec.kind = "ConfirmLease" /\ prov[k].active /\ isCold)
              /\ IF canClaim
                 THEN /\ rep' = [rep EXCEPT
                           ![r].hot[p][k] = IF isHot THEN 0 ELSE rs.hot[p][k],
                           ![r].inProg[k] = [active |-> TRUE, ptr |-> p,
                                             enqSeq |-> e, isCold |-> isCold],
                           ![r].appliedSeq = s]
                      /\ IF r = primary /\ prov[k].active
                         THEN prov' = [prov EXCEPT ![k] = NoProv]
                         ELSE UNCHANGED prov
                 ELSE /\ rep' = [rep EXCEPT ![r].appliedSeq = s]
                      /\ IF r = primary /\ rec.kind = "ConfirmLease" /\ prov[k].active
                         THEN prov' = [prov EXCEPT ![k] = NoProv]
                         ELSE UNCHANGED prov
              /\ UNCHANGED <<unappliedCancels, claimScan, provToInProgSplit>>

         [] rec.kind = "Requeue" ->
              LET ip == rs.inProg[k]
              IN
              IF ip.active /\ ip.enqSeq = e /\ ip.ptr = p
              THEN /\ rep' = [rep EXCEPT
                        ![r].inProg[k] = NoInProg,
                        ![r].hot[p][k] = IF ip.isCold THEN rs.hot[p][k] ELSE e,
                        ![r].appliedSeq = s]
                   /\ UNCHANGED <<unappliedCancels, prov, claimScan, provToInProgSplit>>
              ELSE /\ rep' = [rep EXCEPT ![r].appliedSeq = s]
                   /\ UNCHANGED <<unappliedCancels, prov, claimScan, provToInProgSplit>>

         [] rec.kind = "Ack" ->
              LET ip == rs.inProg[k]
              IN
              IF ip.active /\ ip.enqSeq = e /\ ip.ptr = p
              THEN IF ip.isCold
                   THEN \* Split-lock inProg -> cold delete transition!
                        /\ rep' = [rep EXCEPT
                             ![r].inProg[k] = NoInProg,
                             ![r].coldAckTomb[k] = IF BugAckDropsInProgBeforeTombstone
                                                   THEN rs.coldAckTomb[k]
                                                   ELSE Max2(rs.coldAckTomb[k], e),
                             ![r].coldDelPending = [active |-> TRUE, ptr |-> p,
                                                    item |-> k, enqSeq |-> e]]
                        /\ UNCHANGED <<unappliedCancels, prov, claimScan, provToInProgSplit>>
                   ELSE /\ rep' = [rep EXCEPT
                             ![r].inProg[k] = NoInProg,
                             ![r].appliedSeq = s]
                        /\ UNCHANGED <<unappliedCancels, prov, claimScan, provToInProgSplit>>
              ELSE /\ rep' = [rep EXCEPT ![r].appliedSeq = s]
                   /\ UNCHANGED <<unappliedCancels, prov, claimScan, provToInProgSplit>>

         [] rec.kind = "CancelItem" ->
              /\ rep' = [rep EXCEPT
                   ![r].hot = [p2 \in Pointers |-> [rs.hot[p2] EXCEPT
                                 ![k] = IF rs.hot[p2][k] <= s THEN 0 ELSE rs.hot[p2][k]]],
                   ![r].cold = [p2 \in Pointers |-> [rs.cold[p2] EXCEPT
                                 ![k] = IF rs.cold[p2][k] <= s THEN 0 ELSE rs.cold[p2][k]]],
                   ![r].inProg[k] = IF rs.inProg[k].active /\ rs.inProg[k].enqSeq <= s
                                    THEN NoInProg ELSE rs.inProg[k],
                   ![r].itemCancel[k] = Max2(rs.itemCancel[k], s),
                   ![r].appliedSeq = s]
              /\ IF r = primary
                 THEN /\ unappliedCancels' = PruneUnappliedCancelsUpTo(s)
                      /\ IF prov[k].active /\ prov[k].enqSeq <= s
                         THEN prov' = [prov EXCEPT ![k] = NoProv]
                         ELSE UNCHANGED prov
                      /\ BumpPrimaryColdGen
                 ELSE UNCHANGED <<unappliedCancels, prov, claimScan>>
              /\ UNCHANGED provToInProgSplit

         [] rec.kind = "MutateItemByID" ->
              LET liveHot == rs.hot[p][k] = e
                  liveCold == ~liveHot /\ IsColdQueued(r, p, k) /\ rs.cold[p][k] = e
              IN
              /\ rep' = [rep EXCEPT
                   ![r].mutated[k] = IF liveHot \/ liveCold THEN TRUE ELSE rs.mutated[k],
                   ![r].appliedSeq = s]
              /\ IF r = primary /\ liveCold
                 THEN BumpPrimaryColdGen
                 ELSE UNCHANGED claimScan
              /\ UNCHANGED <<unappliedCancels, prov, provToInProgSplit>>
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unassignedStager, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad>>

\* Finish split-lock inProg -> cold delete for Ack on replica r.
FinishColdDelete(r) ==
    /\ ~rep[r].applyIncomplete
    /\ rep[r].coldDelPending.active
    /\ LET cd == rep[r].coldDelPending
           s == rep[r].appliedSeq + 1
       IN /\ rep' = [rep EXCEPT
               ![r].cold[cd.ptr][cd.item] =
                  IF rep[r].cold[cd.ptr][cd.item] = cd.enqSeq THEN 0
                  ELSE rep[r].cold[cd.ptr][cd.item],
               ![r].coldAckTomb[cd.item] = Max2(rep[r].coldAckTomb[cd.item], cd.enqSeq),
               ![r].coldDelPending = NoSplit,
               ![r].appliedSeq = s]
          /\ IF r = primary THEN BumpPrimaryColdGen ELSE UNCHANGED claimScan
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, unassignedStager, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad>>

\* BugProvToInProgDoubleLease only: ConfirmLease deletes prov BEFORE putting inProg!
ApplyConfirmSplitStart ==
    /\ BugProvToInProgDoubleLease
    /\ ~rep[primary].applyIncomplete
    /\ ~rep[primary].coldDelPending.active
    /\ ~provToInProgSplit.active
    /\ ~batchRollbackPending.active
    /\ rep[primary].appliedSeq < commitSeq
    /\ LET s == rep[primary].appliedSeq + 1
           rec == wal[s]
           k == rec.item
           p == rec.ptr
           e == rec.enqSeq
       IN /\ rec.kind = "ConfirmLease"
          /\ prov[k].active
          /\ rep[primary].cold[p][k] = e
          /\ rep[primary].hot[p][k] = 0
          /\ ~rep[primary].inProg[k].active
          /\ rep[primary].itemCancel[k] < e
          /\ rep[primary].coldAckTomb[k] < e
          /\ prov' = [prov EXCEPT ![k] = NoProv]
          /\ provToInProgSplit' = [active |-> TRUE, ptr |-> p, item |-> k, enqSeq |-> e]
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, claimScan, unassignedStager,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

ApplyConfirmSplitFinish ==
    /\ provToInProgSplit.active
    /\ LET sp == provToInProgSplit
           s == rep[primary].appliedSeq + 1
       IN /\ rep' = [rep EXCEPT
               ![primary].inProg[sp.item] = [active |-> TRUE, ptr |-> sp.ptr,
                                             enqSeq |-> sp.enqSeq, isCold |-> TRUE],
               ![primary].appliedSeq = s]
          /\ provToInProgSplit' = NoSplit
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad>>

\* EnqueueBatch mid-batch direct-cold materialization followed by child 1 failure
\* and rollback on Primary (tests A12 coldMutateGen bump on rollback).
ApplyBatchStartRollback ==
    /\ ~rep[primary].applyIncomplete
    /\ ~rep[primary].coldDelPending.active
    /\ ~provToInProgSplit.active
    /\ ~batchRollbackPending.active
    /\ rep[primary].appliedSeq < commitSeq
    /\ LET s == rep[primary].appliedSeq + 1
           rec == wal[s]
       IN /\ rec.kind = "EnqueueBatch"
          /\ [item |-> rec.item, enqSeq |-> s] \notin rolledBackItems
          /\ s <= persistedCommit
          /\ rep[primary].cold[rec.ptr][rec.item] = 0
          /\ rep[primary].hot[rec.ptr][rec.item] = 0
          /\ rep' = [rep EXCEPT ![primary].cold[rec.ptr][rec.item] = s]
          /\ coldWriteBad' = (coldWriteBad \/ s > persistedCommit)
          /\ batchRollbackPending' = [active |-> TRUE, ptr |-> rec.ptr,
                                      item |-> rec.item, enqSeq |-> s]
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad,
                   ckptOrSnapAfterIncompBad>>

ApplyBatchFinishRollback ==
    /\ batchRollbackPending.active
    /\ LET br == batchRollbackPending
       IN /\ rep' = [rep EXCEPT ![primary].cold[br.ptr][br.item] = 0]
          /\ batchRollbackPending' = NoSplit
          /\ rolledBackItems' = rolledBackItems \cup
                                {[item |-> br.item, enqSeq |-> br.enqSeq]}
          /\ IF BugBatchRollbackSkipsColdGen
             THEN UNCHANGED claimScan
             ELSE BumpPrimaryColdGen
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, unassignedStager, provToInProgSplit,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad>>

\* Mid-apply storage error (ErrApplyIncomplete) on replica r (at most 1 failed replica).
ApplyMidFailure(r) ==
    /\ ~rep[1].applyIncomplete /\ ~rep[2].applyIncomplete
    /\ ~rep[r].coldDelPending.active
    /\ (r = primary => (~provToInProgSplit.active /\ ~batchRollbackPending.active))
    /\ rep[r].appliedSeq < commitSeq
    /\ rep' = [rep EXCEPT ![r].applyIncomplete = TRUE]
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, ckptOrSnapAfterIncompBad>>

-----------------------------------------------------------------------------
(* Independent Cold Spill, Checkpoint, Snapshot, & Failover *)

\* Independent hot -> cold spill on replica r (must respect persistedCommit).
SpillToCold(r, p, k) ==
    /\ ~rep[r].applyIncomplete
    /\ ~rep[r].coldDelPending.active
    /\ (r = primary => (~provToInProgSplit.active /\ ~batchRollbackPending.active))
    /\ LET e == rep[r].hot[p][k]
       IN /\ e > 0
          /\ e <= persistedCommit
          /\ rep[r].cold[p][k] = 0
          /\ rep' = [rep EXCEPT
               ![r].hot[p][k] = 0,
               ![r].cold[p][k] = e]
          /\ coldWriteBad' = (coldWriteBad \/ e > persistedCommit)
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   ckptOrSnapAfterIncompBad>>

\* Independent Checkpoint on replica r: prunes coldAckTomb and safe itemCancels,
\* bumps coldMutateGen on primary. Blocked by applyIncomplete unless
\* BugCheckpointAfterApplyIncomplete.
Checkpoint(r) ==
    /\ (~rep[r].applyIncomplete \/ BugCheckpointAfterApplyIncomplete)
    /\ ~rep[r].coldDelPending.active
    /\ (r = primary => (~provToInProgSplit.active /\ ~batchRollbackPending.active))
    /\ ((rep[r].ckptSeq = 0 /\ rep[r].appliedSeq > 0) \/ rep[r].applyIncomplete)
    /\ rep[r].appliedSeq <= persistedCommit
    /\ LET a == rep[r].appliedSeq
           noColdFor(k) == \A p \in Pointers : rep[r].cold[p][k] = 0
       IN rep' = [rep EXCEPT
            ![r].ckptSeq = a,
            ![r].coldAckTomb = [k \in Items |->
                IF rep[r].coldAckTomb[k] <= a THEN 0 ELSE rep[r].coldAckTomb[k]],
            ![r].itemCancel = [k \in Items |->
                IF rep[r].itemCancel[k] <= a /\ noColdFor(k)
                THEN 0 ELSE rep[r].itemCancel[k]]]
    /\ ckptOrSnapAfterIncompBad' = (ckptOrSnapAfterIncompBad \/ rep[r].applyIncomplete)
    /\ IF r = primary THEN BumpPrimaryColdGen ELSE UNCHANGED claimScan
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, unassignedStager, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad>>

\* ExportSnapshot on replica r: blocked when applyIncomplete = TRUE.
ExportSnapshot(r) ==
    /\ BugCheckpointAfterApplyIncomplete
    /\ rep[r].applyIncomplete
    /\ ~rep[r].coldDelPending.active
    /\ rep[r].ckptSeq > 0
    /\ ckptOrSnapAfterIncompBad' = TRUE
    /\ UNCHANGED <<wal, totalStaged, primary, commitSeq, persistedCommit, failovers, truncs,
                   unappliedCancels, prov, claimScan, unassignedStager,
                   provToInProgSplit, batchRollbackPending, rolledBackItems,
                   doubleLeaseBad, ackResurrectBad, claimedRolledBackBad,
                   coldWriteBad, rep>>

\* PromoteFollower: healthy follower caught up to commitSeq becomes new primary.
PromoteFollower ==
    /\ failovers < MaxFailovers
    /\ ~rep[Follower].applyIncomplete
    /\ ~rep[Follower].coldDelPending.active
    /\ rep[Follower].appliedSeq = commitSeq
    /\ ~provToInProgSplit.active
    /\ ~batchRollbackPending.active
    /\ commitSeq > 0
    /\ primary' = Follower
    /\ failovers' = failovers + 1
    /\ wal' = SubSeq(wal, 1, commitSeq)
    /\ unappliedCancels' = {}
    /\ prov' = [k \in Items |-> NoProv]
    /\ claimScan' = NoScan
    /\ unassignedStager' = NoStager
    /\ UNCHANGED <<totalStaged, commitSeq, persistedCommit, truncs, provToInProgSplit,
                   batchRollbackPending, rolledBackItems, doubleLeaseBad,
                   ackResurrectBad, claimedRolledBackBad, coldWriteBad,
                   ckptOrSnapAfterIncompBad, rep>>

-----------------------------------------------------------------------------
(* Next-State Relation *)

Next ==
    \/ \E p \in Pointers, k \in Items : RegisterUnassignedEnqueue(p, k)
    \/ StageRegisteredEnqueue
    \/ \E p \in Pointers, k \in Items : StageEnqueue(p, k)
    \/ \E p \in Pointers, k \in Items : StageEnqueueBatch(p, k)
    \/ \E p \in Pointers, k \in Items : StageClaimHot(p, k)
    \/ \E p \in Pointers, k \in Items : ClaimBatchProvisional(p, k)
    \/ \E p \in Pointers, k \in Items : ClaimBatchColdScan(p, k)
    \/ StageClaimFromColdScan
    \/ \E k \in Items : StageConfirmLease(k)
    \/ \E k \in Items : StageRequeue(k)
    \/ \E k \in Items : StageAck(k)
    \/ \E k \in Items : StageCancelItem(k)
    \/ \E p \in Pointers, k \in Items : StageMutateItemByID(p, k)
    \/ AdvanceCommit
    \/ AdvancePersistedCommit
    \/ TruncateUnapplied
    \/ \E r \in Replicas : ApplyNext(r)
    \/ \E r \in Replicas : FinishColdDelete(r)
    \/ ApplyConfirmSplitStart
    \/ ApplyConfirmSplitFinish
    \/ ApplyBatchStartRollback
    \/ ApplyBatchFinishRollback
    \/ \E r \in Replicas : ApplyMidFailure(r)
    \/ \E r \in Replicas, p \in Pointers, k \in Items : SpillToCold(r, p, k)
    \/ \E r \in Replicas : Checkpoint(r)
    \/ \E r \in Replicas : ExportSnapshot(r)
    \/ PromoteFollower

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants *)

TypeOK ==
    /\ primary \in Replicas
    /\ commitSeq \in 0..Len(wal)
    /\ persistedCommit \in 0..commitSeq
    /\ Len(wal) <= MaxSeq
    /\ failovers \in 0..MaxFailovers
    /\ truncs \in 0..MaxTruncates
    /\ doubleLeaseBad \in BOOLEAN
    /\ ackResurrectBad \in BOOLEAN
    /\ claimedRolledBackBad \in BOOLEAN
    /\ coldWriteBad \in BOOLEAN
    /\ ckptOrSnapAfterIncompBad \in BOOLEAN
    /\ \A r \in Replicas :
         /\ rep[r].appliedSeq \in 0..commitSeq
         /\ rep[r].ckptSeq \in 0..rep[r].appliedSeq
         /\ rep[r].applyIncomplete \in BOOLEAN

\* 1. No Claim or ConfirmLease is ever staged in the WAL for a job covered by
\* an earlier (even unapplied!) CancelItem (enqSeq <= cancelSeq).
NoClaimAfterCancelInWAL ==
    \A s2 \in 1..Len(wal) :
        wal[s2].kind \in {"Claim", "ConfirmLease"} =>
            ~\E s1 \in 1..(s2 - 1) :
                /\ wal[s1].kind = "CancelItem"
                /\ wal[s1].item = wal[s2].item
                /\ wal[s2].enqSeq <= s1

\* 2. A13: An unapplied cancel at cancelSeq does NOT block claiming a newer
\* enqueue with enqSeq > cancelSeq.
NewJobNotHiddenByEarlierCancel ==
    \A s \in 1..Len(wal) :
        wal[s].kind \in {"Enqueue", "EnqueueBatch"} =>
            \A c \in unappliedCancels :
                (c.item = wal[s].item /\ s > c.cancelSeq) =>
                    ~CancelEntryMatches(c, wal[s].item, s)

\* 3. Split-lock prov -> inProg transition never exposes a double-lease window.
NoDoubleLeaseAcrossProvToInProg ==
    ~doubleLeaseBad

\* 4. Split-lock inProg -> cold delete transition on Ack never resurrects an
\* acked cold item.
NoAckResurrectionAcrossColdDelete ==
    ~ackResurrectBad

\* 5. A5: Same ItemKey is NEVER simultaneously live on two pointers on any replica.
NoCrossPointerDuplicateLiveItem ==
    \A r \in Replicas :
        \A k \in Items :
            \A p1, p2 \in Pointers :
                (p1 # p2) => ~(ItemLiveAtPtr(r, p1, k) /\ ItemLiveAtPtr(r, p2, k))

\* 6. A12: Failed EnqueueBatch rollback bumps coldMutateGen so concurrent claim
\* scans never stage a Claim for a rolled-back batch item.
NoClaimOfRolledBackBatchItem ==
    ~claimedRolledBackBad

\* 7. Primary and Follower with asymmetric hot/cold tiers and independent
\* checkpoints agree on exact logical live/leased/mutated state once caught up
\* to the same appliedSeq.
ReplicaLogicalParity ==
    (/\ rep[1].appliedSeq = rep[2].appliedSeq
     /\ ~rep[1].applyIncomplete /\ ~rep[2].applyIncomplete
     /\ ~rep[1].coldDelPending.active /\ ~rep[2].coldDelPending.active
     /\ ~provToInProgSplit.active
     /\ ~batchRollbackPending.active) =>
        \A k \in Items :
            /\ \A p \in Pointers : QueuedEnqSeq(1, p, k) = QueuedEnqSeq(2, p, k)
            /\ rep[1].inProg[k].active = rep[2].inProg[k].active
            /\ (rep[1].inProg[k].active =>
                  /\ rep[1].inProg[k].ptr = rep[2].inProg[k].ptr
                  /\ rep[1].inProg[k].enqSeq = rep[2].inProg[k].enqSeq)
            /\ rep[1].mutated[k] = rep[2].mutated[k]

\* 8. TruncateUnapplied preserves unassigned staged pending entries (seq = 0).
TruncatePreservesUnassignedStagedKeys ==
    ~unassignedStager.lost

\* 9. Neither replica ever writes a cold record above persistedCommit.
NoColdWriteAbovePersistedCommit ==
    ~coldWriteBad

\* 10. Mid-apply ErrApplyIncomplete blocks Checkpoint and ExportSnapshot.
ApplyIncompleteBlocksCheckpointAndSnapshot ==
    ~ckptOrSnapAfterIncompBad

Safety ==
    /\ TypeOK
    /\ NoClaimAfterCancelInWAL
    /\ NewJobNotHiddenByEarlierCancel
    /\ NoDoubleLeaseAcrossProvToInProg
    /\ NoAckResurrectionAcrossColdDelete
    /\ NoCrossPointerDuplicateLiveItem
    /\ NoClaimOfRolledBackBatchItem
    /\ ReplicaLogicalParity
    /\ TruncatePreservesUnassignedStagedKeys
    /\ NoColdWriteAbovePersistedCommit
    /\ ApplyIncompleteBlocksCheckpointAndSnapshot

=============================================================================
