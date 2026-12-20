package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func totalResidentPointers(t *Table) int {
	total := 0
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		total += len(st.ptrs)
		st.mu.Unlock()
	}
	return total
}

func ptrRegLen(t *Table) int {
	t.ptrReg.mu.RLock()
	n := t.ptrReg.ptrByHash.count
	t.ptrReg.mu.RUnlock()
	return n
}

func applyDirectMuts(t *testing.T, tbl *Table, lsn uint64, muts []Mutation, persist bool) {
	t.Helper()
	payload := AppendMutations(nil, muts)
	require.NoError(t, tbl.AddReplicated(lsn, payload))
	tbl.AdvanceCommit(lsn)
	require.NoError(t, tbl.Apply(lsn))
	require.Equal(t, lsn, tbl.AppliedLSN())
	if persist {
		tbl.SetPersistedCommitLSN(lsn)
	}
}

// spillPointerForEvictTest spills all hot items of ptr to cold storage and
// ensures ptr is evicted from DRAM into Pebble 'p'.
func (t *Table) spillPointerForEvictTest(ptr queue.PointerKey) (bool, error) {
	persisted := t.Stats().PersistedCommitLSN
	if persisted == 0 {
		persisted = t.AppliedLSN()
		t.SetPersistedCommitLSN(persisted)
	}
	if err := t.spillPointerUpTo(ptr, 0, persisted); err != nil {
		return false, err
	}
	st := t.stripeOf(ptr)
	st.mu.Lock()
	resident := st.ptrs[ptr] != nil
	st.mu.Unlock()
	if resident {
		t.coldGateMu.Lock()
		_, err := t.tryEvictPointerUnderColdGateLocked(ptr)
		t.coldGateMu.Unlock()
		if err != nil {
			return false, err
		}
	}
	st.mu.Lock()
	stillResident := st.ptrs[ptr] != nil
	st.mu.Unlock()
	if stillResident {
		return false, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	_, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptr.PointerHash(), maxValid, aborted)
	return found, err
}

func (t *Table) hydratePointerForTest(ptr queue.PointerKey) (bool, error) {
	t.coldGateMu.Lock()
	hydrated, err := t.hydratePointerUnderColdGateLocked(ptr)
	t.coldGateMu.Unlock()
	return hydrated, err
}

func maintainColdOnce(t *testing.T, tbl *Table, nowMS int64) {
	t.Helper()
	_, err := tbl.MaintainCold(context.Background(), nowMS, 0, 0)
	require.NoError(t, err)
}

// ============================================================================
// 1. Deterministic sequential pointer pruning at scale (20,000 lifetime ptrs)
// ============================================================================

func TestHotLifecycle_SequentialDrainPrunesAllEntries(t *testing.T) {
	ctx := context.Background()
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 1001, true, nil)
	lockIdx.armed.Store(true)

	const numPtrs = 20_000
	nowMS := clk.NowMS()
	owner := [16]byte{1, 2, 3, 4}

	var lsn uint64
	const batchSize = 500
	for base := 0; base < numPtrs; base += batchSize {
		enqMuts := make([]Mutation, 0, batchSize)
		claimMuts := make([]Mutation, 0, batchSize)
		ackMuts := make([]Mutation, 0, batchSize)
		for i := base; i < base+batchSize; i++ {
			ptr := makeScopedPtr(1, 1, 1, 1, 1, uint64(i+1))
			itemID := []byte(fmt.Sprintf("seq-item-%d", i))
			itemHash := queue.HashItemID(itemID)
			gid := makeGroupIDWithTS(nowMS, uint64(i+1))
			leaseTok := uint64(i + 1)
			enqMuts = append(enqMuts, Mutation{
				Op:         OpEnqueue,
				Pointer:    ptr,
				ItemIDHash: itemHash,
				ItemID:     itemID,
				GroupID:    gid,
				AtMS:       nowMS,
				NowMS:      nowMS,
				Sequential: true,
			})
			claimMuts = append(claimMuts, Mutation{
				Op:             OpClaim,
				Pointer:        ptr,
				ItemIDHash:     itemHash,
				ItemID:         itemID,
				GroupID:        gid,
				AtMS:           nowMS,
				NowMS:          nowMS,
				LeaseToken:     leaseTok,
				LeaseExpiresAt: nowMS + 30_000,
				OwnerID:        owner,
				Sequential:     true,
			})
			ackMuts = append(ackMuts, Mutation{
				Op:         OpAckLease,
				ItemIDHash: itemHash,
				LeaseToken: leaseTok,
			})
		}

		lsn++
		applyDirectMuts(t, tbl, lsn, enqMuts, false)
		if base == 0 {
			require.Equal(t, int64(batchSize), tbl.Stats().BacklogSize)
		}
		lsn++
		applyDirectMuts(t, tbl, lsn, claimMuts, false)
		if base == 0 {
			require.Equal(t, int64(batchSize), tbl.Stats().InProgCount)
		}
		lsn++
		applyDirectMuts(t, tbl, lsn, ackMuts, true)
	}

	require.Equal(t, 0, totalResidentPointers(tbl), "all drained sequential pointers must be pruned from stripes")
	require.Equal(t, 0, ptrRegLen(tbl), "ptrReg must have 0 residual sequential pointers")
	require.Equal(t, int64(0), tbl.coldEvictedPtrCount.Load(), "coldEvictedPtrCount must be 0")
	require.NoError(t, tbl.VerifyStripeLRUInvariants())

	// Checkpoint 0x13 must serialize 0 pointer metadata entries.
	ckpt, written, err := tbl.SpillAndCheckpoint(ctx, lsn)
	require.NoError(t, err)
	require.True(t, written)
	snap, err := decodeCheckpointPayload(ckpt.Payload)
	require.NoError(t, err)
	require.Empty(t, snap.Pointers, "0x13 checkpoint must contain 0 drained sequential pointers")
	require.Empty(t, lockIdx.errs)
}

// ============================================================================
// 2. Asymmetric 2-replica WAL replay for sequential eviction & cross-tier cancels
// ============================================================================

func TestHotLifecycle_SequentialEvictionAndAsymmetricReplicaReplay(t *testing.T) {
	runDirectional := func(t *testing.T, leaderColdEvict bool) {
		t.Helper()
		ctx := context.Background()

		leader, clk, _, _, lLock, lLog := openEvictableReadyStack(t, 2001, true, func(o *TableOptions) {
			if !leaderColdEvict {
				o.DisableColdPointerEviction = true
			}
		})
		follower, _, _, _, fLock, _ := openEvictableReadyStack(t, 2101, true, func(o *TableOptions) {
			if leaderColdEvict {
				o.DisableColdPointerEviction = true
			}
		})
		lLock.armed.Store(true)
		fLock.armed.Store(true)

		coldSide := follower
		if leaderColdEvict {
			coldSide = leader
		}
		var syncedLSN uint64
		syncFollower := func(tb *testing.T) {
			tb.Helper()
			recs := lLog.RecordsAfter(syncedLSN)
			for _, rec := range recs {
				require.NoError(tb, follower.AddReplicated(rec.LSN, rec.Payload))
				syncedLSN = rec.LSN
			}
			if syncedLSN > 0 {
				leader.SetPersistedCommitLSN(syncedLSN)
				follower.AdvanceCommit(syncedLSN)
				follower.SetPersistedCommitLSN(syncedLSN)
			}
		}
		spillAndEvictColdSide := func(tb *testing.T, ptr queue.PointerKey) {
			tb.Helper()
			evicted, err := coldSide.spillPointerForEvictTest(ptr)
			require.NoError(tb, err)
			require.True(tb, evicted, "idle sequential pointer must evict to cold index")
		}

		nowMS := clk.NowMS()
		owner := [16]byte{9, 8, 7, 6}

		// --- Scenario A: Idle sequential eviction -> Checkpoint/Restore -> ClaimBatch -> Ack prune ---
		t.Run("IdleEvictCheckpointRestoreAndDrain", func(t *testing.T) {
			ptrA := makeScopedPtr(1, 2, 3, 10, 1, 101)
			gidA := makeGroupIDWithTS(nowMS, 101)
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrA,
				ItemID:     []byte("a-1"),
				GroupID:    gidA,
				AtMS:       nowMS - 10,
				Sequential: true,
			})
			require.NoError(t, err)
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrA,
				ItemID:     []byte("a-2"),
				GroupID:    gidA,
				AtMS:       nowMS - 5,
				Sequential: true,
			})
			require.NoError(t, err)
			syncFollower(t)

			spillAndEvictColdSide(t, ptrA)
			require.Greater(t, coldSide.coldEvictedPtrCount.Load(), int64(0), "sequential pointer must be counted as evicted")

			// Verify ListPointers reports Sequential=true while evicted.
			listed, err := coldSide.ListPointersErr(ptrA.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.True(t, listed[0].Sequential)

			// Checkpoint + Restore on BOTH replicas.
			lCkpt, lWrote, err := leader.SpillAndCheckpoint(ctx, leader.AppliedLSN())
			require.NoError(t, err)
			require.True(t, lWrote)
			require.NoError(t, leader.RestoreFromCheckpoint(lCkpt))

			fCkpt, fWrote, err := follower.SpillAndCheckpoint(ctx, follower.AppliedLSN())
			require.NoError(t, err)
			require.True(t, fWrote)
			require.NoError(t, follower.RestoreFromCheckpoint(fCkpt))

			require.Greater(t, coldSide.coldEvictedPtrCount.Load(), int64(0), "evicted sequential pointer must survive checkpoint restore")

			// ClaimBatch(MaxItems: 4, Sequential: false) MUST honor persisted Sequential=true
			// and lease ONLY 1 item on BOTH replicas.
			claim1, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrA,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
				Sequential: false,
			})
			require.NoError(t, err)
			require.Len(t, claim1.Items, 1, "leader must enforce sequential exclusivity after eviction+restore")
			require.Equal(t, []byte("a-1"), claim1.Items[0].ItemID)
			syncFollower(t)
			require.Equal(t, int64(1), follower.Stats().InProgCount, "follower must match leader in-progress count")

			// Ack item 1, claim item 2, ack item 2 -> both replicas prune completely.
			require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: claim1.Items[0].ItemIDHash,
				LeaseToken: claim1.Items[0].LeaseToken,
			}))
			claim2, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrA,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
				Sequential: false,
			})
			require.NoError(t, err)
			require.Len(t, claim2.Items, 1)
			require.Equal(t, []byte("a-2"), claim2.Items[0].ItemID)
			require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: claim2.Items[0].ItemIDHash,
				LeaseToken: claim2.Items[0].LeaseToken,
			}))
			syncFollower(t)

			// Drain cold tombstones on coldSide so dead physical cold copies retire.
			maintainColdOnce(t, coldSide, clk.NowMS())

			require.Equal(t, 0, totalResidentPointers(leader))
			require.Equal(t, 0, ptrRegLen(leader))
			require.Equal(t, int64(0), leader.coldEvictedPtrCount.Load())
			require.Equal(t, 0, totalResidentPointers(follower))
			require.Equal(t, 0, ptrRegLen(follower))
			require.Equal(t, int64(0), follower.coldEvictedPtrCount.Load())
			require.NoError(t, leader.VerifyStripeLRUInvariants())
			require.NoError(t, follower.VerifyStripeLRUInvariants())
		})

		// --- Scenario B1: Evicted sequential ptr -> CancelPointer / CancelGroup -> 2 non-seq enqueues before cold drain ---
		t.Run("EvictedCancelPointerAndCancelGroupThenNonSeqEnqueues", func(t *testing.T) {
			ptrB := makeScopedPtr(1, 2, 3, 11, 1, 102)
			gidBOld := makeGroupIDWithTS(nowMS-5_000, 102)
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrB,
				ItemID:     []byte("b-old-1"),
				GroupID:    gidBOld,
				AtMS:       nowMS - 10,
				Sequential: true,
			})
			require.NoError(t, err)
			syncFollower(t)
			spillAndEvictColdSide(t, ptrB)

			// CancelGroup wipes the old sequential item while coldSide still has evicted 'p' on disk.
			require.NoError(t, leader.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidBOld}))
			gidBNew := makeGroupIDWithTS(nowMS, 1020)
			for k := 1; k <= 2; k++ {
				_, err = leader.Enqueue(ctx, queue.EnqueueReq{
					Pointer:    ptrB,
					ItemID:     []byte(fmt.Sprintf("b-new-%d", k)),
					GroupID:    gidBNew,
					AtMS:       nowMS - 10 + int64(k),
					Sequential: false,
				})
				require.NoError(t, err)
			}
			syncFollower(t)

			// ClaimBatch(MaxItems: 2) MUST lease 2 items on BOTH replicas.
			claimed, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrB,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
				Sequential: false,
			})
			require.NoError(t, err)
			require.Len(t, claimed.Items, 2, "post-CancelGroup non-sequential enqueues must lease 2 items")
			syncFollower(t)
			require.Equal(t, int64(2), leader.Stats().InProgCount)
			require.Equal(t, int64(2), follower.Stats().InProgCount)

			maintainColdOnce(t, coldSide, clk.NowMS())
			lList, err := leader.ListPointersErr(ptrB.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			fList, err := follower.ListPointersErr(ptrB.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Len(t, lList, 1)
			require.Len(t, fList, 1)
			require.False(t, lList[0].Sequential)
			require.False(t, fList[0].Sequential)

			for _, it := range claimed.Items {
				require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}))
			}
			syncFollower(t)
			maintainColdOnce(t, coldSide, clk.NowMS())

			// Also test CancelPointer directly on an evicted sequential pointer ->
			// verify immediate sequential reset & clean retirement on both replicas.
			ptrB2 := makeScopedPtr(1, 2, 3, 11, 1, 1029)
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrB2,
				ItemID:     []byte("b2-old-1"),
				GroupID:    gidBNew,
				AtMS:       nowMS - 10,
				Sequential: true,
			})
			require.NoError(t, err)
			syncFollower(t)
			spillAndEvictColdSide(t, ptrB2)

			require.NoError(t, leader.CancelPointer(ctx, ptrB2))
			syncFollower(t)
			// Hydrate coldSide after CancelPointer -> must NOT resurrect Sequential=true and must prune!
			_, err = coldSide.hydratePointerForTest(ptrB2)
			require.NoError(t, err)
			maintainColdOnce(t, coldSide, clk.NowMS())

			lList2, err := leader.ListPointersErr(ptrB2.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			fList2, err := follower.ListPointersErr(ptrB2.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Empty(t, lList2)
			require.Empty(t, fList2)
		})

		// --- Scenario B2: Evicted sequential ptr -> BulkCancel wipes all cold -> 2 non-seq enqueues before cold drain ---
		t.Run("EvictedBulkCancelThenNonSeqEnqueues", func(t *testing.T) {
			ptrC := makeScopedPtr(1, 2, 3, 12, 1, 103)
			oldTS := nowMS - 10_000
			gidOld := makeGroupIDWithTS(oldTS, 103)
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrC,
				ItemID:     []byte("c-old-1"),
				GroupID:    gidOld,
				AtMS:       nowMS,
				Sequential: true,
			})
			require.NoError(t, err)
			syncFollower(t)
			spillAndEvictColdSide(t, ptrC)

			// BulkCancel wipes all groups up to oldTS + 1000 (logically emptying ptrC).
			require.NoError(t, leader.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptrC.Scope.L4,
				StartMS:    0,
				EndMS:      oldTS + 1000,
			}))

			// Enqueue 2 non-sequential items with newer GroupTS BEFORE async cold drain.
			gidNew := makeGroupIDWithTS(nowMS+5_000, 104)
			for k := 1; k <= 2; k++ {
				_, err = leader.Enqueue(ctx, queue.EnqueueReq{
					Pointer:    ptrC,
					ItemID:     []byte(fmt.Sprintf("c-new-%d", k)),
					GroupID:    gidNew,
					AtMS:       nowMS - 10 + int64(k),
					Sequential: false,
				})
				require.NoError(t, err)
			}
			syncFollower(t)

			// Force hydration on coldSide BEFORE ClaimBatch to exercise surviving-cold check.
			_, err = coldSide.hydratePointerForTest(ptrC)
			require.NoError(t, err)

			claimed, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrC,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
				Sequential: false,
			})
			require.NoError(t, err)
			require.Len(t, claimed.Items, 2, "post-BulkCancel non-sequential enqueues must lease 2 items on both replicas")
			syncFollower(t)
			require.Equal(t, int64(2), leader.Stats().InProgCount)
			require.Equal(t, int64(2), follower.Stats().InProgCount)

			for _, it := range claimed.Items {
				require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}))
			}
			syncFollower(t)
			maintainColdOnce(t, coldSide, clk.NowMS())
		})

		// --- Scenario B3: Evicted seq ptr -> Claim+Ack creates empty delta -> 2 non-seq enqueues before hydrate ---
		t.Run("EvictedClaimAckEmptyDeltaThenNonSeqEnqueues", func(t *testing.T) {
			ptrD := makeScopedPtr(1, 2, 3, 13, 1, 104)
			gidD := makeGroupIDWithTS(nowMS, 105)
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrD,
				ItemID:     []byte("d-old-1"),
				GroupID:    gidD,
				AtMS:       nowMS,
				Sequential: true,
			})
			require.NoError(t, err)
			syncFollower(t)
			spillAndEvictColdSide(t, ptrD)

			c1, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrD,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
			})
			require.NoError(t, err)
			require.Len(t, c1.Items, 1)
			require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: c1.Items[0].ItemIDHash,
				LeaseToken: c1.Items[0].LeaseToken,
			}))
			syncFollower(t)

			// Enqueue 2 non-sequential items BEFORE hydrating or trimming coldSide.
			for k := 1; k <= 2; k++ {
				_, err = leader.Enqueue(ctx, queue.EnqueueReq{
					Pointer:    ptrD,
					ItemID:     []byte(fmt.Sprintf("d-new-%d", k)),
					GroupID:    gidD,
					AtMS:       nowMS - 10 + int64(k),
					Sequential: false,
				})
				require.NoError(t, err)
			}
			syncFollower(t)

			c2, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrD,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
			})
			require.NoError(t, err)
			require.Len(t, c2.Items, 2)
			syncFollower(t)
			require.Equal(t, int64(2), leader.Stats().InProgCount)
			require.Equal(t, int64(2), follower.Stats().InProgCount)

			for _, it := range c2.Items {
				require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}))
			}
			syncFollower(t)
			maintainColdOnce(t, coldSide, clk.NowMS())
		})

		// --- Scenario B4: Evicted non-seq item2 -> seq upgrade item1 -> BulkCancel(item1) -> item2 keeps seq=true ---
		t.Run("EvictedNonSeqUpgradedThenDeltaCanceledPreservesSeq", func(t *testing.T) {
			ptrE := makeScopedPtr(1, 2, 3, 14, 1, 105)
			tsKeep := nowMS + 5_000
			tsCancel := nowMS - 5_000
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrE,
				ItemID:     []byte("e-keep"),
				GroupID:    makeGroupIDWithTS(tsKeep, 201),
				AtMS:       nowMS - 10,
				Sequential: false,
			})
			require.NoError(t, err)
			syncFollower(t)
			spillAndEvictColdSide(t, ptrE)

			// Upgrade pointer to sequential via a delta enqueue, then BulkCancel ONLY the delta item.
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrE,
				ItemID:     []byte("e-seq-upgrade"),
				GroupID:    makeGroupIDWithTS(tsCancel, 202),
				AtMS:       nowMS - 20,
				Sequential: true,
			})
			require.NoError(t, err)
			require.NoError(t, leader.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptrE.Scope.L4,
				StartMS:    0,
				EndMS:      tsCancel + 1000,
			}))
			// Enqueue another non-sequential item; e-keep survived so pointer MUST remain sequential=true.
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrE,
				ItemID:     []byte("e-second"),
				GroupID:    makeGroupIDWithTS(tsKeep, 203),
				AtMS:       nowMS - 5,
				Sequential: false,
			})
			require.NoError(t, err)
			syncFollower(t)

			c, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrE,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
			})
			require.NoError(t, err)
			require.Len(t, c.Items, 1, "surviving item after delta sequential upgrade must preserve Sequential=true")
			syncFollower(t)
			require.Equal(t, int64(1), follower.Stats().InProgCount)

			require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken}))
			c2, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrE,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
			})
			require.NoError(t, err)
			require.Len(t, c2.Items, 1)
			require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c2.Items[0].ItemIDHash, LeaseToken: c2.Items[0].LeaseToken}))
			syncFollower(t)
			maintainColdOnce(t, coldSide, clk.NowMS())
		})

		// --- Scenario C: Active sequential pointer (inProgCount == 1) retains seq until Ack, then prunes ---
		t.Run("ActiveInProgRetainsSequentialUntilAckThenPrunes", func(t *testing.T) {
			ptrF := makeScopedPtr(1, 2, 3, 15, 1, 106)
			gidKeep := makeGroupIDWithTS(nowMS+5_000, 301)
			gidDrop := makeGroupIDWithTS(nowMS-5_000, 302)
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrF,
				ItemID:     []byte("f-1"),
				GroupID:    gidKeep,
				AtMS:       nowMS,
				Sequential: true,
			})
			require.NoError(t, err)
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrF,
				ItemID:     []byte("f-2"),
				GroupID:    gidDrop,
				AtMS:       nowMS + 1,
				Sequential: true,
			})
			require.NoError(t, err)
			c1, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrF,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
			})
			require.NoError(t, err)
			require.Len(t, c1.Items, 1)
			syncFollower(t)

			// BulkCancel removes backlog item f-2 while f-1 remains leased (inProgCount == 1).
			require.NoError(t, leader.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptrF.Scope.L4,
				StartMS:    0,
				EndMS:      nowMS,
			}))
			syncFollower(t)

			lList, err := leader.ListPointersErr(ptrF.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			fList, err := follower.ListPointersErr(ptrF.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Len(t, lList, 1)
			require.Len(t, fList, 1)
			require.True(t, lList[0].Sequential)
			require.True(t, fList[0].Sequential)

			require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: c1.Items[0].ItemIDHash,
				LeaseToken: c1.Items[0].LeaseToken,
			}))
			syncFollower(t)
			maintainColdOnce(t, coldSide, clk.NowMS())

			lListAfter, err := leader.ListPointersErr(ptrF.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			fListAfter, err := follower.ListPointersErr(ptrF.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Empty(t, lListAfter)
			require.Empty(t, fListAfter)

			// Also verify CancelPointer while inProgCount == 1 drains & prunes identically.
			ptrG := makeScopedPtr(1, 2, 3, 16, 1, 107)
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptrG,
				ItemID:     []byte("g-1"),
				GroupID:    gidKeep,
				AtMS:       nowMS,
				Sequential: true,
			})
			require.NoError(t, err)
			cg, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrG,
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
			})
			require.NoError(t, err)
			require.Len(t, cg.Items, 1)
			syncFollower(t)

			require.NoError(t, leader.CancelPointer(ctx, ptrG))
			syncFollower(t)
			require.Equal(t, int64(0), leader.Stats().InProgCount)
			require.Equal(t, int64(0), follower.Stats().InProgCount)
			lG, err := leader.ListPointersErr(ptrG.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			fG, err := follower.ListPointersErr(ptrG.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Empty(t, lG)
			require.Empty(t, fG)
		})

		require.Empty(t, lLock.errs)
		require.Empty(t, fLock.errs)
	}

	t.Run("LeaderHot_FollowerEvicted", func(t *testing.T) {
		runDirectional(t, false)
	})
	t.Run("LeaderEvicted_FollowerHot", func(t *testing.T) {
		runDirectional(t, true)
	})
}

// ============================================================================
// 3. Strict O(1) PauseScope / UnpauseScope, Bounded ReadyHub Eviction & Wakeup
// ============================================================================

func TestHotLifecycle_ConstantTimeScopePauseAndUnpause(t *testing.T) {
	t.Run("Scale50kResidentReadyPointers", func(t *testing.T) {
		tbl, _, clk, _, obs := newTestTable(t)
		defer func() { _ = tbl.Close() }()

		const perScope = 25_000
		scopeA := makeScopeID(41)
		nowMS := clk.NowMS()
		var lsn uint64
		const batchSize = 1000
		for base := 0; base < perScope; base += batchSize {
			muts := make([]Mutation, 0, batchSize*2)
			for i := base; i < base+batchSize; i++ {
				ptrA := makeScopedPtr(1, 1, 1, 41, 1, uint64(i+1))
				ptrB := makeScopedPtr(1, 1, 1, 42, 1, uint64(i+1))
				idA := []byte(fmt.Sprintf("p50k-a-%d", i))
				idB := []byte(fmt.Sprintf("p50k-b-%d", i))
				muts = append(muts,
					Mutation{
						Op:         OpEnqueue,
						Pointer:    ptrA,
						ItemIDHash: queue.HashItemID(idA),
						ItemID:     idA,
						GroupID:    makeGroupIDWithTS(nowMS, uint64(i+1)),
						AtMS:       nowMS,
						NowMS:      nowMS,
					},
					Mutation{
						Op:         OpEnqueue,
						Pointer:    ptrB,
						ItemIDHash: queue.HashItemID(idB),
						ItemID:     idB,
						GroupID:    makeGroupIDWithTS(nowMS, uint64(perScope+i+1)),
						AtMS:       nowMS,
						NowMS:      nowMS,
					},
				)
			}
			lsn++
			applyDirectMuts(t, tbl, lsn, muts, true)
		}
		require.Equal(t, int64(perScope*2), tbl.Stats().ReadyPointerCount)

		// Clear observer and measure single O(1) PauseScope(L4_A) apply.
		_ = obs.Drain()
		lsn++
		pausePayload := AppendMutations(nil, []Mutation{{
			Op:           OpPauseScope,
			ScopeLevel:   uint8(queue.ScopeLevelL4),
			ScopeID:      scopeA,
			PauseVersion: 1,
		}})
		require.NoError(t, tbl.AddReplicated(lsn, pausePayload))
		tbl.AdvanceCommit(lsn)
		t0 := time.Now()
		require.NoError(t, tbl.Apply(lsn))
		pauseElapsed := time.Since(t0)

		pauseEvents := obs.Drain()
		require.Len(t, pauseEvents, 1, "O(1) PauseScope must emit exactly 1 scope event, not per-pointer events")
		require.Equal(t, queue.ReadyEventScopePaused, pauseEvents[0].Kind)
		require.Equal(t, scopeA, pauseEvents[0].ScopeID)
		require.Less(t, pauseElapsed, 50*time.Millisecond, "O(1) PauseScope across 50k pointers must not walk stripes")
		require.Equal(t, int64(perScope), tbl.Stats().ReadyPointerCount, "Stats must exclude paused scope")

		// Measure single O(1) UnpauseScope(L4_A) apply.
		lsn++
		unpausePayload := AppendMutations(nil, []Mutation{{
			Op:           OpUnpauseScope,
			ScopeLevel:   uint8(queue.ScopeLevelL4),
			ScopeID:      scopeA,
			PauseVersion: 2,
		}})
		require.NoError(t, tbl.AddReplicated(lsn, unpausePayload))
		tbl.AdvanceCommit(lsn)
		t1 := time.Now()
		require.NoError(t, tbl.Apply(lsn))
		unpauseElapsed := time.Since(t1)

		unpauseEvents := obs.Drain()
		require.Len(t, unpauseEvents, 1, "O(1) UnpauseScope must emit exactly 1 scope event")
		require.Equal(t, queue.ReadyEventScopeUnpaused, unpauseEvents[0].Kind)
		require.Equal(t, scopeA, unpauseEvents[0].ScopeID)
		require.Less(t, unpauseElapsed, 50*time.Millisecond, "O(1) UnpauseScope across 50k pointers must not walk stripes")
		require.Equal(t, int64(perScope*2), tbl.Stats().ReadyPointerCount)
	})

	t.Run("BoundedReadyHubEvictsPausedScopeAndDiscoversUnpaused", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         1,
			MaxEntriesPerScope: 1,
		})
		defer hub.Close()

		tbl, _, _, _, _, _ := openEvictableReadyStack(t, 3001, true, func(o *TableOptions) {
			o.Clock = clk
			o.Observer = hub
		})

		nowMS := clk.NowMS()
		ptrA := makeScopedPtr(1, 1, 1, 51, 1, 1)
		ptrB := makeScopedPtr(1, 1, 1, 52, 1, 2)

		// Enqueue L4_A first to occupy the sole ReadyHub slot (MaxEntries=1),
		// then L4_B which overflows to DRAM.
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("hub-a-1"),
			GroupID: makeGroupIDWithTS(nowMS, 1),
			AtMS:    nowMS,
		})
		require.NoError(t, err)
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrB,
			ItemID:  []byte("hub-b-1"),
			GroupID: makeGroupIDWithTS(nowMS, 2),
			AtMS:    nowMS,
		})
		require.NoError(t, err)
		require.Equal(t, 1, hub.Len())
		require.True(t, hub.IsOverflowed())

		// Pausing L4_A MUST evict L4_A from ReadyHub so it cannot pin the slot.
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   uint8(queue.ScopeLevelL4),
			ScopeID: ptrA.Scope.L4,
			Version: 1,
		}))
		require.Equal(t, 0, hub.Len(), "paused scope must be evicted from ReadyHub immediately")
		require.NoError(t, hub.VerifyInvariants())

		// ClaimWork MUST immediately discover and claim overflowed L4_B.
		wallAbort := make(chan struct{})
		abortTimer := time.AfterFunc(3*time.Second, func() { close(wallAbort) })
		defer abortTimer.Stop()
		resp, err := RunClaimWork(ctx, ClaimWorkDeps{
			Clock:       clk,
			Hub:         hub,
			WallAbortCh: wallAbort,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			OwnerID:    [16]byte{5},
			MaxWait:    2 * time.Second,
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, ptrB, resp.Pointer)
		require.Equal(t, []byte("hub-b-1"), resp.Items[0].ItemID)
	})

	runParkedWaiterWakeup := func(t *testing.T, coldEvicted bool) {
		t.Helper()
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         16,
			MaxEntriesPerScope: 16,
		})
		defer hub.Close()

		tbl, _, _, _, _, _ := openEvictableReadyStack(t, 3101, true, func(o *TableOptions) {
			o.Clock = clk
			o.Observer = hub
		})

		nowMS := clk.NowMS()
		ptrA := makeScopedPtr(1, 1, 1, 61, 1, 1)
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("wake-a-1"),
			GroupID: makeGroupIDWithTS(nowMS, 1),
			AtMS:    nowMS,
		})
		require.NoError(t, err)
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())

		if coldEvicted {
			evicted, err := tbl.spillPointerForEvictTest(ptrA)
			require.NoError(t, err)
			require.True(t, evicted)
			require.Equal(t, 0, totalResidentPointers(tbl))
			require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load())
		}

		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   uint8(queue.ScopeLevelL4),
			ScopeID: ptrA.Scope.L4,
			Version: 1,
		}))

		type claimResult struct {
			resp queue.ClaimWorkResp
			err  error
		}
		wallAbort := make(chan struct{})
		abortTimer := time.AfterFunc(5*time.Second, func() { close(wallAbort) })
		defer abortTimer.Stop()
		resCh := make(chan claimResult, 1)
		go func() {
			r, err := RunClaimWork(ctx, ClaimWorkDeps{
				Clock:       clk,
				Hub:         hub,
				WallAbortCh: wallAbort,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
			}, queue.ClaimWorkReq{
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				OwnerID:    [16]byte{6},
				MaxWait:    10 * time.Second,
			})
			resCh <- claimResult{resp: r, err: err}
		}()

		// Wait until the ClaimWork goroutine is parked on ReadyHub.
		deadline := time.Now().Add(3 * time.Second)
		for hub.WaiterCount() == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("ClaimWork waiter failed to park on paused scope")
			}
			time.Sleep(2 * time.Millisecond)
		}

		// UnpauseScope MUST wake the parked waiter immediately and allow it to
		// discover and claim the work (resident or cold-evicted).
		require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
			Level:   uint8(queue.ScopeLevelL4),
			ScopeID: ptrA.Scope.L4,
			Version: 2,
		}))

		select {
		case res := <-resCh:
			require.NoError(t, res.err)
			require.Len(t, res.resp.Items, 1)
			require.Equal(t, ptrA, res.resp.Pointer)
			require.Equal(t, []byte("wake-a-1"), res.resp.Items[0].ItemID)
		case <-time.After(3 * time.Second):
			t.Fatalf("ClaimWork waiter did not wake after UnpauseScope (coldEvicted=%v)", coldEvicted)
		}
	}

	t.Run("ParkedClaimWorkWakesOnUnpause_ResidentOnly", func(t *testing.T) {
		runParkedWaiterWakeup(t, false)
	})
	t.Run("ParkedClaimWorkWakesOnUnpause_ColdEvictedDiskOnly", func(t *testing.T) {
		runParkedWaiterWakeup(t, true)
	})
}

// ============================================================================
// 4. Bounded Per-Stripe Intrusive LRU Spill & Work-Conservation Fallback
// ============================================================================

func TestHotLifecycle_LRUSpillPreservesWorkingSetAndWorkConservation(t *testing.T) {
	t.Run("PreservesHotWorkingSetAndSpillsColdTail", func(t *testing.T) {
		ctx := context.Background()
		tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 4001, true, func(o *TableOptions) {
			o.ArenaMaxBytes = 2 << 20
			o.MaxKHot = 4
			o.MinKHot = 0
			o.AllowZeroMinKHot = true
		})
		lockIdx.armed.Store(true)

		const totalBuckets = 100
		const hotCount = 10
		nowMS := clk.NowMS()
		payload := make([]byte, 2048)
		ptrs := make([]queue.PointerKey, totalBuckets)

		for i := 0; i < totalBuckets; i++ {
			ptrs[i] = makeScopedPtr(1, 1, 1, 70, 1, uint64(i+1))
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[i],
				ItemID:  []byte(fmt.Sprintf("lru-init-%d", i)),
				GroupID: makeGroupIDWithTS(nowMS, uint64(i+1)),
				AtMS:    nowMS + int64(i),
				Payload: payload,
			})
			require.NoError(t, err)
		}
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())

		// Repeatedly touch the 10 hot working-set buckets (0..9) via MutateItemByID
		// so they move to LRU head with strictly newer lastAccessSeq than buckets 10..99.
		for round := 0; round < 3; round++ {
			for i := 0; i < hotCount; i++ {
				err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: queue.HashItemID([]byte(fmt.Sprintf("lru-init-%d", i))),
					HasAtMS:    true,
					NewAtMS:    nowMS + int64(i) + int64(round+1),
				})
				require.NoError(t, err)
			}
		}
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
		require.NoError(t, tbl.VerifyStripeLRUInvariants())

		// Compute target free bytes to spill ~50 buckets (~50 * chunkSize).
		availBefore := tbl.arena.AvailableBytes()
		usedBefore := tbl.arena.AllocatedBytes()
		wantAvail := availBefore + usedBefore/2
		tbl.spillForArenaHeadroomAtKHotForBytes(0, queue.PointerKey{}, false, wantAvail)

		spilledHot := 0
		spilledCold := 0
		for i := 0; i < totalBuckets; i++ {
			st := tbl.stripeOf(ptrs[i])
			st.mu.Lock()
			ps := st.ptrs[ptrs[i]]
			wasSpilled := ps == nil || ps.coldCount > 0
			st.mu.Unlock()
			if i < hotCount {
				if wasSpilled {
					spilledHot++
				}
			} else if wasSpilled {
				spilledCold++
			}
		}

		require.Equal(t, 0, spilledHot, "all 10 hot working-set buckets must remain resident in DRAM")
		require.GreaterOrEqual(t, spilledCold, 40, "at least 40 untouched LRU-tail cold buckets must spill")
		require.NoError(t, tbl.VerifyStripeLRUInvariants())
		require.Empty(t, lockIdx.errs)
	})

	t.Run("WorkConservationFallbackWhenLRUTailUnpersisted", func(t *testing.T) {
		tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 4101, true, func(o *TableOptions) {
			o.ArenaMaxBytes = 2 << 20
			o.MaxKHot = 4
			o.MinKHot = 0
			o.AllowZeroMinKHot = true
		})
		lockIdx.armed.Store(true)

		nowMS := clk.NowMS()
		payload := make([]byte, 2048)
		const persistedCount = 32
		const unpersistedCount = 80
		persistedPtrs := make([]queue.PointerKey, persistedCount)
		unpersistedPtrs := make([]queue.PointerKey, unpersistedCount)

		// Step 1: Enqueue 2 items into each of 32 buckets and mark them persisted.
		var lsn uint64
		for i := 0; i < persistedCount; i++ {
			persistedPtrs[i] = makeScopedPtr(1, 1, 1, 71, 1, uint64(i+1))
			for j := 0; j < 2; j++ {
				id := []byte(fmt.Sprintf("wc-pers-%d-%d", i, j))
				lsn++
				applyDirectMuts(t, tbl, lsn, []Mutation{{
					Op:         OpEnqueue,
					Pointer:    persistedPtrs[i],
					ItemIDHash: queue.HashItemID(id),
					ItemID:     id,
					GroupID:    makeGroupIDWithTS(nowMS, uint64(i+1)),
					AtMS:       nowMS + int64(j),
					Payload:    payload,
				}}, false)
			}
		}
		persistedLSN := lsn
		tbl.SetPersistedCommitLSN(persistedLSN)

		// Step 2: Enqueue 80 new buckets WITHOUT advancing persistedCommitLSN.
		for i := 0; i < unpersistedCount; i++ {
			unpersistedPtrs[i] = makeScopedPtr(1, 1, 1, 72, 1, uint64(i+1))
			id := []byte(fmt.Sprintf("wc-unpers-%d", i))
			lsn++
			applyDirectMuts(t, tbl, lsn, []Mutation{{
				Op:         OpEnqueue,
				Pointer:    unpersistedPtrs[i],
				ItemIDHash: queue.HashItemID(id),
				ItemID:     id,
				GroupID:    makeGroupIDWithTS(nowMS, uint64(1000+i)),
				AtMS:       nowMS,
				Payload:    payload,
			}}, false)
		}

		// Step 3: Claim the first item on each of the 32 persisted buckets.
		// This moves all 32 persisted buckets to LRU head (lastAccessSeq > all 80
		// unpersisted buckets) while leaving their 2nd item persisted at
		// mutLSN <= persistedLSN.
		owner := [16]byte{7}
		for i := 0; i < persistedCount; i++ {
			id0 := []byte(fmt.Sprintf("wc-pers-%d-0", i))
			lsn++
			applyDirectMuts(t, tbl, lsn, []Mutation{{
				Op:             OpClaim,
				Pointer:        persistedPtrs[i],
				ItemIDHash:     queue.HashItemID(id0),
				ItemID:         id0,
				GroupID:        makeGroupIDWithTS(nowMS, uint64(i+1)),
				AtMS:           nowMS,
				NowMS:          nowMS,
				LeaseToken:     uint64(i + 1),
				LeaseExpiresAt: nowMS + 30_000,
				OwnerID:        owner,
			}}, false)
		}
		require.Equal(t, persistedLSN, tbl.Stats().PersistedCommitLSN)

		// Trigger bounded headroom spill requiring >= 1 chunk freed.
		// The first 64 LRU-tail candidates are all unpersisted (0 bytes freed),
		// so the work-conservation fallback MUST scan across stripes and spill
		// the persisted LRU-head items.
		availBefore := tbl.arena.AvailableBytes()
		tbl.spillForArenaHeadroomAtKHotForBytes(0, queue.PointerKey{}, false, availBefore+4096)
		availAfter := tbl.arena.AvailableBytes()

		require.Greater(t, availAfter, availBefore, "work-conservation fallback must spill persisted head items and free Arena bytes")

		spilledPersisted := 0
		for _, ptr := range persistedPtrs {
			st := tbl.stripeOf(ptr)
			st.mu.Lock()
			if ps := st.ptrs[ptr]; ps != nil && ps.coldCount > 0 {
				spilledPersisted++
			}
			st.mu.Unlock()
		}
		require.Greater(t, spilledPersisted, 0, "persisted LRU-head buckets must spill via work-conservation fallback")

		for _, ptr := range unpersistedPtrs {
			st := tbl.stripeOf(ptr)
			st.mu.Lock()
			ps := st.ptrs[ptr]
			require.NotNil(t, ps)
			require.Equal(t, int64(0), ps.coldCount, "unpersisted tail buckets must never spill above persistedCommitLSN")
			st.mu.Unlock()
		}
		require.NoError(t, tbl.VerifyStripeLRUInvariants())
		require.Empty(t, lockIdx.errs)
	})

	t.Run("LRUInvariantsAcrossFullLifecycle", func(t *testing.T) {
		ctx := context.Background()
		tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 4201, true, nil)
		lockIdx.armed.Store(true)

		nowMS := clk.NowMS()
		owner := [16]byte{8}
		ptr1 := makeScopedPtr(1, 1, 1, 80, 1, 1)
		ptr2 := makeScopedPtr(1, 1, 1, 80, 1, 2)

		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte("inv-1"), GroupID: makeGroupIDWithTS(nowMS, 1), AtMS: nowMS, Sequential: true})
		require.NoError(t, err)
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("inv-2"), GroupID: makeGroupIDWithTS(nowMS, 2), AtMS: nowMS})
		require.NoError(t, err)
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
		require.NoError(t, tbl.VerifyStripeLRUInvariants())

		// Evict ptr1, hydrate ptr1
		evicted, err := tbl.spillPointerForEvictTest(ptr1)
		require.NoError(t, err)
		require.True(t, evicted)
		require.NoError(t, tbl.VerifyStripeLRUInvariants())

		hydrated, err := tbl.hydratePointerForTest(ptr1)
		require.NoError(t, err)
		require.True(t, hydrated)
		require.NoError(t, tbl.VerifyStripeLRUInvariants())

		// Checkpoint + Restore
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
		require.NoError(t, err)
		require.True(t, wrote)
		require.NoError(t, tbl.RestoreFromCheckpoint(ckpt))
		require.NoError(t, tbl.VerifyStripeLRUInvariants())

		// Claim + Ack/Prune both pointers
		for _, ptr := range []queue.PointerKey{ptr1, ptr2} {
			c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 30_000, OwnerID: owner})
			require.NoError(t, err)
			require.Len(t, c.Items, 1)
			require.NoError(t, tbl.VerifyStripeLRUInvariants())
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken}))
			require.NoError(t, tbl.VerifyStripeLRUInvariants())
		}
		maintainColdOnce(t, tbl, clk.NowMS())
		require.Equal(t, 0, totalResidentPointers(tbl))
		require.NoError(t, tbl.VerifyStripeLRUInvariants())
		require.Empty(t, lockIdx.errs)
		require.NoError(t, tbl.Close())
		require.NoError(t, tbl.VerifyStripeLRUInvariants())
	})
}

func TestHotLifecycle_RestoreEvictedSequentialCounterNoUnderflowAndParity(t *testing.T) {
	ctx := context.Background()
	owner := [16]byte{11, 12, 13, 14}

	leader, clk, _, _, lLock, lLog := openEvictableReadyStack(t, 4301, true, nil)
	follower, _, _, _, fLock, _ := openEvictableReadyStack(t, 4302, true, func(o *TableOptions) {
		o.DisableColdPointerEviction = true
	})
	lLock.armed.Store(true)
	fLock.armed.Store(true)

	var syncedLSN uint64
	syncPair := func() {
		t.Helper()
		for _, rec := range lLog.RecordsAfter(syncedLSN) {
			require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
			syncedLSN = rec.LSN
		}
		if syncedLSN > 0 {
			leader.SetPersistedCommitLSN(syncedLSN)
			follower.AdvanceCommit(syncedLSN)
			follower.SetPersistedCommitLSN(syncedLSN)
		}
	}

	nowMS := clk.NowMS()
	ptrA := makeScopedPtr(1, 2, 3, 90, 1, 1)
	ptrB := makeScopedPtr(1, 2, 3, 90, 1, 2)
	ptrC := makeScopedPtr(1, 2, 3, 90, 1, 3)
	gid := makeGroupIDWithTS(nowMS, 1)

	// Evict sequential ptrA on cold leader, checkpoint, and restore.
	_, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrA,
		ItemID:     []byte("pre-restore-a"),
		GroupID:    gid,
		AtMS:       nowMS - 10,
		Sequential: true,
	})
	require.NoError(t, err)
	syncPair()

	evicted, err := leader.spillPointerForEvictTest(ptrA)
	require.NoError(t, err)
	require.True(t, evicted)
	require.Equal(t, int64(1), leader.evictedSeqPtrCount.Load())

	ckpt, written, err := leader.SpillAndCheckpoint(ctx, leader.AppliedLSN())
	require.NoError(t, err)
	require.True(t, written)
	require.NoError(t, leader.RestoreFromCheckpoint(ckpt))
	require.Equal(t, int64(0), leader.evictedSeqPtrCount.Load())
	require.True(t, leader.evictedSeqMayExist.Load())

	// Evict a new sequential ptrC BEFORE hydrating pre-restore ptrA, then drain ptrA:
	// evictedSeqPtrCount must clamp at 0 and evictedSeqMayExist must stay true while ptrC is evicted.
	_, err = leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrC,
		ItemID:     []byte("interleaved-c"),
		GroupID:    gid,
		AtMS:       nowMS - 10,
		Sequential: true,
	})
	require.NoError(t, err)
	syncPair()
	evicted, err = leader.spillPointerForEvictTest(ptrC)
	require.NoError(t, err)
	require.True(t, evicted)
	require.Equal(t, int64(2), leader.coldEvictedPtrCount.Load())
	require.Equal(t, int64(1), leader.evictedSeqPtrCount.Load())

	clA, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrA,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		OwnerID:    owner,
	})
	require.NoError(t, err)
	require.Len(t, clA.Items, 1)
	require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clA.Items[0].ItemIDHash,
		LeaseToken: clA.Items[0].LeaseToken,
	}))
	syncPair()
	require.Equal(t, int64(1), leader.coldEvictedPtrCount.Load())
	require.Equal(t, int64(0), leader.evictedSeqPtrCount.Load())
	require.True(t, leader.evictedSeqMayExist.Load())
	require.True(t, leader.hasPossibleEvictedSequential(), "evicted ptrC must still report possible evicted sequential")

	// Hydrate and drain ptrC so coldEvictedPtrCount reaches 0 without underflowing.
	clC, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptrC,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		OwnerID:    owner,
	})
	require.NoError(t, err)
	require.Len(t, clC.Items, 1)
	require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clC.Items[0].ItemIDHash,
		LeaseToken: clC.Items[0].LeaseToken,
	}))
	syncPair()
	require.Equal(t, int64(0), leader.coldEvictedPtrCount.Load())
	require.Equal(t, int64(0), leader.evictedSeqPtrCount.Load())
	require.False(t, leader.evictedSeqMayExist.Load())

	// Evict a fresh sequential ptrB and verify exact 2-replica WAL claim parity.
	_, err = leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrB,
		ItemID:     []byte("fresh-b-seq"),
		GroupID:    gid,
		AtMS:       nowMS - 10,
		Sequential: true,
	})
	require.NoError(t, err)
	syncPair()
	evicted, err = leader.spillPointerForEvictTest(ptrB)
	require.NoError(t, err)
	require.True(t, evicted)
	require.Equal(t, int64(1), leader.evictedSeqPtrCount.Load())
	require.True(t, leader.hasPossibleEvictedSequential())

	id1 := []byte("fresh-b-nonseq-1")
	id2 := []byte("fresh-b-nonseq-2")
	_, err = leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrB,
		ItemID:     id1,
		GroupID:    gid,
		AtMS:       nowMS - 20,
		Sequential: false,
	})
	require.NoError(t, err)
	_, err = leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrB,
		ItemID:     id2,
		GroupID:    gid,
		AtMS:       nowMS - 19,
		Sequential: false,
	})
	require.NoError(t, err)
	syncPair()

	claimLSN := leader.AppliedLSN() + 1
	claimPayload := AppendMutations(nil, []Mutation{
		{
			Op:             OpClaim,
			Pointer:        ptrB,
			ItemIDHash:     queue.HashItemID(id1),
			ItemID:         id1,
			GroupID:        gid,
			AtMS:           nowMS - 20,
			NowMS:          nowMS,
			LeaseToken:     501,
			LeaseExpiresAt: nowMS + 30_000,
			OwnerID:        owner,
		},
		{
			Op:             OpClaim,
			Pointer:        ptrB,
			ItemIDHash:     queue.HashItemID(id2),
			ItemID:         id2,
			GroupID:        gid,
			AtMS:           nowMS - 19,
			NowMS:          nowMS,
			LeaseToken:     502,
			LeaseExpiresAt: nowMS + 30_000,
			OwnerID:        owner,
		},
	})
	require.NoError(t, leader.AddReplicated(claimLSN, claimPayload))
	leader.AdvanceCommit(claimLSN)
	require.NoError(t, leader.Apply(claimLSN))

	require.NoError(t, follower.AddReplicated(claimLSN, claimPayload))
	follower.AdvanceCommit(claimLSN)
	require.NoError(t, follower.Apply(claimLSN))

	require.Equal(t, int64(1), leader.Stats().InProgCount)
	require.Equal(t, int64(1), follower.Stats().InProgCount)
	require.Empty(t, lLock.errs)
	require.Empty(t, fLock.errs)
	require.NoError(t, leader.VerifyStripeLRUInvariants())
	require.NoError(t, follower.VerifyStripeLRUInvariants())
}

func TestHotLifecycle_MutateColdEvictedSequentialParity(t *testing.T) {
	ctx := context.Background()
	owner := [16]byte{15, 16, 17, 18}

	for _, withPtrHint := range []bool{true, false} {
		t.Run(fmt.Sprintf("withPtrHint=%v", withPtrHint), func(t *testing.T) {
			leader, clk, _, _, lLock, lLog := openEvictableReadyStack(t, 4401, true, func(o *TableOptions) {
				o.DisableColdPointerEviction = true
			})
			follower, _, _, _, fLock, _ := openEvictableReadyStack(t, 4402, true, nil)
			lLock.armed.Store(true)
			fLock.armed.Store(true)

			var syncedLSN uint64
			syncPair := func() {
				t.Helper()
				for _, rec := range lLog.RecordsAfter(syncedLSN) {
					require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
					syncedLSN = rec.LSN
				}
				if syncedLSN > 0 {
					leader.SetPersistedCommitLSN(syncedLSN)
					follower.AdvanceCommit(syncedLSN)
					follower.SetPersistedCommitLSN(syncedLSN)
				}
			}

			nowMS := clk.NowMS()
			ptr := makeScopedPtr(1, 2, 3, 91, 1, 1)
			gid := makeGroupIDWithTS(nowMS, 1)

			item1 := []byte("cold-seq-mutate-1")
			item1Hash := queue.HashItemID(item1)
			_, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     item1,
				GroupID:    gid,
				AtMS:       nowMS - 10,
				Sequential: true,
			})
			require.NoError(t, err)
			syncPair()

			evicted, err := follower.spillPointerForEvictTest(ptr)
			require.NoError(t, err)
			require.True(t, evicted)

			mutReq := queue.MutateItemByIDReq{
				ItemIDHash: item1Hash,
				GroupScope: ptr.Scope.L4,
				HasAtMS:    true,
				NewAtMS:    nowMS - 5,
			}
			if withPtrHint {
				mutReq.Pointer = &ptr
			}
			require.NoError(t, leader.MutateItemByID(ctx, mutReq))
			syncPair()

			// Enqueue a non-sequential item after the cold mutation.
			_, err = leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     []byte("cold-seq-mutate-2"),
				GroupID:    gid,
				AtMS:       nowMS - 4,
				Sequential: false,
			})
			require.NoError(t, err)
			syncPair()

			lsL, err := leader.ListPointersErr(ptr.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			lsF, err := follower.ListPointersErr(ptr.Scope, uint8(queue.ScopeLevelL4))
			require.NoError(t, err)
			require.Len(t, lsL, 1)
			require.Len(t, lsF, 1)
			require.True(t, lsL[0].Sequential)
			require.True(t, lsF[0].Sequential)

			clF, err := follower.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				OwnerID:    owner,
				Sequential: false,
			})
			require.NoError(t, err)
			require.Len(t, clF.Items, 1)
			require.Empty(t, lLock.errs)
			require.Empty(t, fLock.errs)
			require.NoError(t, leader.VerifyStripeLRUInvariants())
			require.NoError(t, follower.VerifyStripeLRUInvariants())
		})
	}
}

func TestHotLifecycle_SeedOverflowReadyRacingPauseScope(t *testing.T) {
	ctx := context.Background()
	owner := [16]byte{19, 20, 21, 22}

	var hub *ReadyHub
	tbl, clk, _, _, _, _ := openEvictableReadyStack(t, 4501, true, func(o *TableOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:              o.Clock,
			MaxEntries:         1,
			MaxEntriesPerScope: 1,
		})
		o.Observer = hub
	})
	defer hub.Close()

	nowMS := clk.NowMS()
	ptrA := makeScopedPtr(1, 2, 3, 92, 1, 1)
	ptrB := makeScopedPtr(9, 8, 7, 94, 1, 2)

	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA, ItemID: []byte("race-a1"), GroupID: makeGroupIDWithTS(nowMS, 1), AtMS: nowMS - 100,
	})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB, ItemID: []byte("race-b1"), GroupID: makeGroupIDWithTS(nowMS, 2), AtMS: nowMS - 10,
	})
	require.NoError(t, err)

	stA := tbl.stripeOf(ptrA)
	stA.mu.Lock()
	staleSeq := stA.ptrs[ptrA].readyEventSeq
	stA.mu.Unlock()

	require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
		Level: queue.ScopeLevelL4, ScopeID: ptrA.Scope.L4, Version: 1,
	}))
	require.Equal(t, 0, hub.Len())

	seeded := hub.SeedOverflowReady([]queue.ReadyEvent{{
		Kind:     queue.ReadyEventReady,
		Pointer:  ptrA,
		MinAtMS:  nowMS - 100,
		Count:    1,
		Priority: queue.DefaultScopePriority,
		EventSeq: staleSeq,
	}}, false, nowMS)
	require.Equal(t, 0, seeded)
	require.Equal(t, 0, hub.Len())

	cwResp, err := RunClaimWork(ctx, ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}, queue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		OwnerID:    owner,
		MaxWait:    0,
	})
	require.NoError(t, err)
	require.Len(t, cwResp.Items, 1)
	require.Equal(t, ptrB, cwResp.Pointer)

	// Deferred stale candidate when PauseScope evicts zero entries from ReadyHub.
	ptrA2 := makeScopedPtr(1, 2, 3, 93, 1, 1)
	ptrC := makeScopedPtr(9, 8, 7, 95, 1, 2)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA2, ItemID: []byte("race-a2-1"), GroupID: makeGroupIDWithTS(nowMS, 3), AtMS: nowMS - 100,
	})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA2, ItemID: []byte("race-a2-2"), GroupID: makeGroupIDWithTS(nowMS, 3), AtMS: nowMS - 90,
	})
	require.NoError(t, err)
	_, err = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptrA2, MaxItems: 1, LeaseTTLMS: 60_000, OwnerID: owner, Provisional: true,
	})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrC, ItemID: []byte("race-c1"), GroupID: makeGroupIDWithTS(nowMS, 4), AtMS: nowMS - 10,
	})
	require.NoError(t, err)
	_, err = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptrC, MaxItems: 1, LeaseTTLMS: 30_000, OwnerID: owner,
	})
	require.NoError(t, err)
	require.Equal(t, 0, hub.Len())

	_, _, startEvictGen := hub.TakeProbeCursors()
	require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
		Level: queue.ScopeLevelL4, ScopeID: ptrA2.Scope.L4, Version: 1,
	}))
	hub.seedOverflowReady([]queue.ReadyEvent{{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 ptrA2,
		MinAtMS:                 nowMS - 90,
		Count:                   1,
		Priority:                queue.DefaultScopePriority,
		ProvisionalCount:        1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 60_000,
	}}, false, nowMS, 0, true, startEvictGen)
	require.Equal(t, 0, hub.Len())
	require.NoError(t, hub.VerifyInvariants())
}
