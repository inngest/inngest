-------------------------- MODULE QueueCutIdentity --------------------------
(*
 * Two-family (0x13 checkpoint + Aux ColdIndex) cut identity validation on
 * Table.RestoreFromCheckpoint in pkg/experimental/statestore/queue/engine/.
 *
 * Two independent shards/histories ("A" and "B") can cut valid durable
 * checkpoints with identical (cutEpoch, ckptLSN, evictedPtrCount,
 * evictedItemCount, evictedWheelCount, shallowPtrCount, shallowItemCount)
 * while their Aux ColdIndex stores disjoint live pointers ("ptrA" vs "ptrB").
 *
 * All three cold-indexed tiers (evicted pointers, shallow FIFO, and ODirect
 * cold items backed by ColdIndex) are modeled:
 *   - CutA: v4 0x13 + Aux with cutID = "cutA", livePtr = "ptrA"
 *   - CutB: v4 0x13 + Aux with cutID = "cutB", livePtr = "ptrB"
 *   - CutL: legacy v2/v3 0x13 + legacy Aux with cutID = "none", livePtr = "ptrL"
 *
 * RestoreFromCheckpoint pairs a 0x13 family (ckptSrc) with an Aux ColdIndex
 * family (auxSrc) for the same tier (evicted, shallow, or odirect) and identical
 * (cutEpoch, ckptLSN, counts). Without verifying the shared 128-bit cutID
 * persisted in both 0x13 (v4) and Aux ('b' cut binding), RestoreFromCheckpoint
 * can accept CutA's 0x13 paired with CutB's Aux (passing count and non-empty
 * record checks), silently losing "ptrA" and violating work conservation.
 *
 * Run model checks with everystate:
 *   everystate -workers auto -config QueueCutIdentity.cfg QueueCutIdentity.tla
 *   everystate -workers auto -deadlock -config QueueCutIdentity_BugRestoreIgnoresCutID.cfg QueueCutIdentity.tla
 *)
EXTENDS Naturals

CONSTANTS
  BugRestoreIgnoresCutID \* RestoreFromCheckpoint validates counts/non-empty Aux but skips cutID equality

VARIABLES
  tier,                \* "evicted" | "shallow" | "odirect"
  ckptSrc,             \* "none" | "A" | "B" | "L"
  auxSrc,              \* "none" | "A" | "B" | "L"
  restored,            \* TRUE iff RestoreFromCheckpoint accepted (ckptSrc, auxSrc)
  rejected,            \* TRUE iff RestoreFromCheckpoint rejected (ckptSrc, auxSrc)
  restoredExpectedPtr, \* live pointer expected by the restored 0x13 lineage
  restoredAuxPtr,      \* live pointer actually present in the installed Aux ColdIndex
  restoredCkptCutID,   \* cutID carried in the restored 0x13 payload
  restoredAuxCutID     \* cutID stored in the installed Aux 'b' binding

vars == <<tier, ckptSrc, auxSrc, restored, rejected, restoredExpectedPtr,
          restoredAuxPtr, restoredCkptCutID, restoredAuxCutID>>

Sources == {"A", "B", "L"}
Tiers == {"evicted", "shallow", "odirect"}

CutIDOf(src) ==
  CASE src = "A" -> "cutA"
    [] src = "B" -> "cutB"
    [] OTHER     -> "none"

LivePtrOf(src) ==
  CASE src = "A" -> "ptrA"
    [] src = "B" -> "ptrB"
    [] OTHER     -> "ptrL"

\* All three sources share identical (cutEpoch=1, ckptLSN=2, counts=1) for a
\* given tier, and every source has a non-empty live Aux record ('p'+'h' for
\* evicted, 'q' for shallow, 'i'+'g' for odirect).
MetadataCountsMatch(cSrc, aSrc) ==
  /\ cSrc \in Sources
  /\ aSrc \in Sources

Init ==
  /\ tier \in Tiers
  /\ ckptSrc = "none"
  /\ auxSrc = "none"
  /\ restored = FALSE
  /\ rejected = FALSE
  /\ restoredExpectedPtr = "none"
  /\ restoredAuxPtr = "none"
  /\ restoredCkptCutID = "none"
  /\ restoredAuxCutID = "none"

\* Pick any pairing of 0x13 checkpoint family (c) and Aux ColdIndex family (a)
\* and run RestoreFromCheckpoint validation.
AttemptRestore(c, a) ==
  /\ ckptSrc = "none"
  /\ c \in Sources
  /\ a \in Sources
  /\ ckptSrc' = c
  /\ auxSrc' = a
  /\ LET countsOK == MetadataCountsMatch(c, a)
         cutIDOK  == CutIDOf(c) = CutIDOf(a)
         accepted == countsOK /\ (cutIDOK \/ BugRestoreIgnoresCutID)
     IN
     /\ restored' = accepted
     /\ rejected' = ~accepted
     /\ restoredExpectedPtr' = IF accepted THEN LivePtrOf(c) ELSE "none"
     /\ restoredAuxPtr' = IF accepted THEN LivePtrOf(a) ELSE "none"
     /\ restoredCkptCutID' = IF accepted THEN CutIDOf(c) ELSE "none"
     /\ restoredAuxCutID' = IF accepted THEN CutIDOf(a) ELSE "none"
  /\ UNCHANGED tier

Done ==
  /\ ckptSrc # "none"
  /\ UNCHANGED vars

Next ==
  \/ (\E c \in Sources, a \in Sources : AttemptRestore(c, a))
  \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Invariants.

TypeOK ==
  /\ tier \in Tiers
  /\ ckptSrc \in (Sources \cup {"none"})
  /\ auxSrc \in (Sources \cup {"none"})
  /\ restored \in BOOLEAN
  /\ rejected \in BOOLEAN
  /\ restoredExpectedPtr \in {"none", "ptrA", "ptrB", "ptrL"}
  /\ restoredAuxPtr \in {"none", "ptrA", "ptrB", "ptrL"}
  /\ restoredCkptCutID \in {"none", "cutA", "cutB"}
  /\ restoredAuxCutID \in {"none", "cutA", "cutB"}

\* Work conservation across 2-family restore: whenever RestoreFromCheckpoint
\* succeeds, the installed Aux ColdIndex MUST contain the exact live pointer
\* set expected by the 0x13 checkpoint lineage (never silently accepting an
\* unrelated Aux index or pairing v4 0x13 with zero-cutID Aux or vice versa).
RestoredAuxContainsExpectedWork ==
  restored =>
    /\ restoredAuxPtr = restoredExpectedPtr
    /\ restoredCkptCutID = restoredAuxCutID
=============================================================================
