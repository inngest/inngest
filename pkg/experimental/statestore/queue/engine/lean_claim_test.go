package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestLeanClaim_WireSizeAndLargeBatchSingleRecord verifies that ClaimBatch of
// 32 × 32 KiB items encodes into a single tiny WAL record (~6.5 KiB instead of
// >1 MiB) while returning every item's full ItemID, ConstraintKeys, and Payload.
func TestLeanClaim_WireSizeAndLargeBatchSingleRecord(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 6, 0, 0, 0, time.UTC))

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:        1,
		Log:           log,
		Clock:         clk,
		MaxKHot:       64,
		MinKHot:       32,
		ArenaMaxBytes: 16 << 20,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	ptr := makeTestPointerKey(1, 2, 3, 401, 1, 1, 1)
	now := clk.NowMS()
	const batchN = 32
	const payloadSize = 32 << 10

	expectedPayload := make(map[queue.ItemKey][]byte, batchN)
	expectedCK := make(map[queue.ItemKey][]byte, batchN)
	expectedID := make(map[queue.ItemKey][]byte, batchN)
	for i := range batchN {
		id := []byte(fmt.Sprintf("lean-32k-item-%02d", i))
		ck := []byte(fmt.Sprintf("ck-tenant-%02d-scope-%02d", i, i*7))
		pl := bytes.Repeat([]byte{byte('A' + (i % 26))}, payloadSize)
		pl[0] = byte(i)
		pl[len(pl)-1] = byte(255 - i)
		resp, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:        ptr,
			GroupID:        makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:         id,
			AtMS:           now - int64(batchN-i),
			ConstraintKeys: ck,
			Payload:        pl,
		})
		require.NoError(t, enqErr)
		expectedPayload[resp.ItemIDHash] = pl
		expectedCK[resp.ItemIDHash] = ck
		expectedID[resp.ItemIDHash] = id
	}

	log.mu.Lock()
	recsBefore := len(log.records)
	log.mu.Unlock()

	claimResp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: batchN,
		OwnerID:  [16]byte{0x42},
		ClientID: "worker-1",
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, batchN)

	// Verify ClaimBatch emitted exactly 1 WAL record and it is ~6.5 KiB (NOT >1 MiB!).
	log.mu.Lock()
	require.Equal(t, recsBefore+1, len(log.records), "32 lean claims must fit in 1 WAL record")
	claimRec := append([]byte(nil), log.records[recsBefore].Payload...)
	log.mu.Unlock()

	require.Less(t, len(claimRec), 8<<10, "32 × 32 KiB ClaimBatch WAL record should be <8 KiB, got %d bytes", len(claimRec))

	muts, decErr := DecodeMutations(nil, claimRec)
	require.NoError(t, decErr)
	require.Len(t, muts, batchN)
	for i := range muts {
		require.Equal(t, OpClaim, muts[i].Op)
		require.Nil(t, muts[i].ItemID)
		require.Nil(t, muts[i].ConstraintKeys)
		require.Nil(t, muts[i].Payload)
		require.Less(t, mutationWireLen(&muts[i]), 220)
	}

	// Verify every ClaimedItem returned to the caller has its exact 32 KiB payload.
	for _, it := range claimResp.Items {
		require.Equal(t, expectedID[it.ItemIDHash], it.ItemID)
		require.Equal(t, expectedCK[it.ItemIDHash], it.ConstraintKeys)
		require.Equal(t, expectedPayload[it.ItemIDHash], it.Payload)
	}
}

// TestLeanClaim_AllFiveApplyTiersAndFollowerParity verifies lean OpClaim
// replay across all 5 apply tiers on a follower:
//  1. Hot (ps.hw)
//  2. L0 (t.l0)
//  3. Pending Finalize (pendingFinalizes)
//  4. In-Transit Cold (t.inTransitCold, asserting 0 cold disk reads!)
//  5. Cold (both ODirect + evicted pointer st.ptrs[ptr] == nil AND shallow 'q')
//
// Asserts exact recovered InProgEntry payloads and RunTrackerDigest parity.
func TestLeanClaim_AllFiveApplyTiersAndFollowerParity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC))

	openReplica := func(seed uint64, finPoolBytes int64) (*Table, *coldqueue.ODirectFIFOWheelStore, *PebbleColdIndex, *LocalLog) {
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		cIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           filepath.Join(t.TempDir(), fmt.Sprintf("five-tiers-%d", seed)),
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:               1,
			Log:                  log,
			Clock:                clk,
			Cold:                 cq,
			ColdIndex:            cIdx,
			MaxKHot:              4,
			MinKHot:              1,
			FinalizePoolMaxBytes: finPoolBytes,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		t.Cleanup(func() {
			_ = tbl.Close()
			_ = cIdx.Close()
			_ = cq.Close()
		})
		return tbl, cq, cIdx, log
	}

	leader, _, _, leaderLog := openReplica(10101, 0)
	// Cap follower finalize pool at 1 × 64-byte slot so the 2nd finalize lands
	// in follower.pendingFinalizes while staying hot on leader.
	follower, followerCold, _, _ := openReplica(10102, 64)

	var replLSN uint64
	replicateToFollower := func() {
		leaderLog.mu.Lock()
		var recs []LocalWALRecord
		for _, rec := range leaderLog.records {
			if rec.LSN > replLSN {
				recs = append(recs, LocalWALRecord{LSN: rec.LSN, Payload: append([]byte(nil), rec.Payload...)})
			}
		}
		leaderLog.mu.Unlock()
		for _, rec := range recs {
			require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
			follower.AdvanceCommit(rec.LSN)
			follower.SetPersistedCommitLSN(rec.LSN)
			replLSN = rec.LSN
		}
	}

	assertInProgPayload := func(tbl *Table, key queue.ItemKey, tok uint64, wantID, wantCK, wantPL []byte) {
		t.Helper()
		ip, ok := tbl.inProg.Validate(key, tok)
		require.True(t, ok, "item %x must be leased with matching token", key)
		gotID, gotCK, gotPL, err := tbl.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		require.NoError(t, err)
		require.Equal(t, wantID, gotID)
		require.Equal(t, wantCK, gotCK)
		require.Equal(t, wantPL, gotPL)
	}

	now := clk.NowMS()

	// --- Tier 1: Hot (ps.hw) ---
	ptrHot := makeTestPointerKey(1, 2, 3, 501, 1, 1, 1)
	hotID, hotCK, hotPL := []byte("tier1-hot"), []byte("ck-hot"), []byte("payload-tier1-hot")
	rHot, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrHot, GroupID: makeGroupIDWithTS(now, 1), ItemID: hotID, AtMS: now,
		ConstraintKeys: hotCK, Payload: hotPL,
	})
	require.NoError(t, err)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	cHot, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrHot, MaxItems: 1, OwnerID: [16]byte{1}})
	require.NoError(t, err)
	require.Len(t, cHot.Items, 1)
	replicateToFollower()
	assertInProgPayload(follower, rHot.ItemIDHash, cHot.Items[0].LeaseToken, hotID, hotCK, hotPL)
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "tier 1 digest parity")

	// --- Tier 2: L0 (future item promoted on leader, still in L0 on follower) ---
	ptrL0 := makeTestPointerKey(1, 2, 3, 502, 1, 1, 2)
	l0ID, l0CK, l0PL := []byte("tier2-l0"), []byte("ck-l0"), []byte("payload-tier2-l0")
	l0Due := now + 10_000
	rL0, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrL0, GroupID: makeGroupIDWithTS(now, 2), ItemID: l0ID, AtMS: l0Due,
		ConstraintKeys: l0CK, Payload: l0PL,
	})
	require.NoError(t, err)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()
	require.True(t, follower.l0.Has(rL0.ItemIDHash), "follower must hold item in L0")

	clk.Advance(11 * time.Second)
	_, err = leader.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	cL0, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrL0, MaxItems: 1, OwnerID: [16]byte{2}})
	require.NoError(t, err)
	require.Len(t, cL0.Items, 1)
	replicateToFollower()
	assertInProgPayload(follower, rL0.ItemIDHash, cL0.Items[0].LeaseToken, l0ID, l0CK, l0PL)
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "tier 2 digest parity")

	// --- Tier 3: Pending Finalize (materialized on leader, pending on follower) ---
	ptrFinSrc := makeTestPointerKey(1, 2, 3, 503, 1, 1, 3)
	// First emit a filler finalize that occupies follower's 1-slot finalize pool.
	fillGID := makeGroupIDWithTS(clk.NowMS(), 30)
	rFill, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFinSrc, GroupID: fillGID, ItemID: []byte("tier3-fin-fill"), AtMS: clk.NowMS(),
		Flags: queue.ItemFlagFinalizeOnEmpty, Payload: []byte("fill"),
	})
	require.NoError(t, err)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()
	cFill, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFinSrc, MaxItems: 1, OwnerID: [16]byte{3}})
	require.NoError(t, err)
	require.Len(t, cFill.Items, 1)
	require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: rFill.ItemIDHash, LeaseToken: cFill.Items[0].LeaseToken}))
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	// Now emit the target finalize; follower's 1-slot pool is full so it stages in pendingFinalizes!
	finGID := makeGroupIDWithTS(clk.NowMS(), 31)
	rFinSrc, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFinSrc, GroupID: finGID, ItemID: []byte("tier3-fin-start"), AtMS: clk.NowMS(),
		Flags: queue.ItemFlagFinalizeOnEmpty, Payload: []byte("start"),
	})
	require.NoError(t, err)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()
	cFinSrc, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrFinSrc, MaxItems: 1, OwnerID: [16]byte{3}})
	require.NoError(t, err)
	require.Len(t, cFinSrc.Items, 1)
	require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: rFinSrc.ItemIDHash, LeaseToken: cFinSrc.Items[0].LeaseToken}))
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	// Target finGID is hot on leader and staged in follower.pendingFinalizes.
	_, hasPend := follower.pendingFinalizes.PeekByGroupID(finGID)
	require.True(t, hasPend, "follower must have F in pendingFinalizes")
	fPtr := queue.FinalizePointer(ptrFinSrc.Scope)
	cFin, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: fPtr, MaxItems: 2, OwnerID: [16]byte{3}})
	require.NoError(t, err)
	require.Len(t, cFin.Items, 2)
	replicateToFollower()
	for _, ci := range cFin.Items {
		wantFinID := queue.FinalizeItemID(ci.GroupID)
		assertInProgPayload(follower, queue.FinalizeItemKey(ci.GroupID), ci.LeaseToken, wantFinID, nil, nil)
	}
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "tier 3 digest parity")

	// --- Tier 4: In-Transit Cold (0 disk reads on follower!) ---
	ptrIT := makeTestPointerKey(1, 2, 3, 504, 1, 1, 4)
	itID, itCK, itPL := []byte("tier4-intransit"), []byte("ck-intransit"), []byte("payload-tier4-intransit")
	rIT, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrIT, GroupID: makeGroupIDWithTS(clk.NowMS(), 4), ItemID: itID, AtMS: clk.NowMS(),
		ConstraintKeys: itCK, Payload: itPL,
	})
	require.NoError(t, err)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	// Move rIT on follower from HeadWindow -> inTransitCold (simulating mid-refill RAM transit).
	stIT := follower.stripeOf(ptrIT)
	stIT.mu.Lock()
	psIT := stIT.ptrs[ptrIT]
	itHot, ok := psIT.hw.DeleteByID(rIT.ItemIDHash)
	require.True(t, ok)
	_ = follower.arena.Free(itHot.ArenaHandle)
	follower.hotItemCount.Add(-1)
	follower.trackerMu.Lock()
	follower.tracker.RemoveItem(rIT.ItemIDHash)
	follower.putInTransitColdLocked(rIT.ItemIDHash, inTransitColdItem{
		Pointer: ptrIT,
		Item: coldqueue.ColdItem{
			ItemIDHash:     rIT.ItemIDHash,
			GroupID:        itHot.GroupID,
			PointerHash:    ptrIT.PointerHash(),
			AtMS:           itHot.AtMS,
			EnqueueLSN:     itHot.EnqueueLSN,
			LastMutLSN:     itHot.mutLSN(),
			Flags:          itHot.Flags,
			ItemID:         itID,
			ConstraintKeys: itCK,
			Payload:        itPL,
		},
	})
	follower.trackerMu.Unlock()
	psIT.inTransitCount++
	follower.inTransitCount.Add(1)
	stIT.mu.Unlock()

	cIT, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrIT, MaxItems: 1, OwnerID: [16]byte{4}})
	require.NoError(t, err)
	require.Len(t, cIT.Items, 1)
	bytesBeforeIT := followerCold.Stats().BytesRead
	replicateToFollower()
	require.Equal(t, bytesBeforeIT, followerCold.Stats().BytesRead, "inTransitCold hydration must do 0 cold disk reads")
	assertInProgPayload(follower, rIT.ItemIDHash, cIT.Items[0].LeaseToken, itID, itCK, itPL)
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "tier 4 digest parity")

	// --- Tier 5a: Cold Wheel + Evicted Pointer (st.ptrs[ptr] == nil on follower) ---
	ptrEvict := makeTestPointerKey(1, 2, 3, 505, 1, 1, 5)
	evID, evCK, evPL := []byte("tier5a-evicted-wheel"), []byte("ck-evicted-wheel"), bytes.Repeat([]byte("W"), 4096)
	evDue := clk.NowMS() + 30*time.Minute.Milliseconds()
	rEv, err := leader.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrEvict, GroupID: makeGroupIDWithTS(clk.NowMS(), 5), ItemID: evID, AtMS: evDue,
		ConstraintKeys: evCK, Payload: evPL,
	})
	require.NoError(t, err)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	_, _, err = leader.SpillAndCheckpoint(ctx, leader.Stats().CommittedLSN)
	require.NoError(t, err)
	_, _, err = follower.SpillAndCheckpoint(ctx, follower.Stats().CommittedLSN)
	require.NoError(t, err)
	require.Equal(t, int64(1), follower.coldEvictedPtrCount.Load())

	stEv := follower.stripeOf(ptrEvict)
	stEv.mu.Lock()
	require.Nil(t, stEv.ptrs[ptrEvict], "follower pointer must be evicted (st.ptrs[ptr] == nil)")
	stEv.mu.Unlock()

	clk.Advance(31 * time.Minute)
	nProm, err := leader.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 1, nProm)
	cEv, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrEvict, MaxItems: 1, OwnerID: [16]byte{5}})
	require.NoError(t, err)
	require.Len(t, cEv.Items, 1)
	replicateToFollower()
	assertInProgPayload(follower, rEv.ItemIDHash, cEv.Items[0].LeaseToken, evID, evCK, evPL)
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "tier 5a evicted cold digest parity")

	// --- Tier 5b: Cold Shallow FIFO ('q' in ColdIndex) on follower ---
	ptrSh := makeTestPointerKey(1, 2, 3, 506, 1, 1, 6)
	shNow := clk.NowMS()
	var shResps [3]queue.EnqueueResp
	var shIDs, shCKs, shPLs [3][]byte
	for i := range 3 {
		shIDs[i] = []byte(fmt.Sprintf("tier5b-shallow-%d", i))
		shCKs[i] = []byte(fmt.Sprintf("ck-shallow-%d", i))
		shPLs[i] = []byte(fmt.Sprintf("payload-tier5b-shallow-%d", i))
		r, enqErr := leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrSh, GroupID: makeGroupIDWithTS(shNow, uint64(60+i)), ItemID: shIDs[i], AtMS: shNow + int64(i),
			ConstraintKeys: shCKs[i], Payload: shPLs[i],
		})
		require.NoError(t, enqErr)
		shResps[i] = r
	}
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	// Spill items 1 and 2 on follower into shallow ColdIndex 'q' while leader stays hot!
	require.NoError(t, follower.spillPointerUpTo(ptrSh, 1, follower.Stats().AppliedLSN))
	clk.Advance(time.Second)
	cSh, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrSh, MaxItems: 3, OwnerID: [16]byte{6}})
	require.NoError(t, err)
	require.Len(t, cSh.Items, 3)
	replicateToFollower()
	for i := range 3 {
		assertInProgPayload(follower, shResps[i].ItemIDHash, cSh.Items[i].LeaseToken, shIDs[i], shCKs[i], shPLs[i])
	}
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "tier 5b shallow cold digest parity")
}

// flakeyFirstBatchReadColdStore wraps ODirectFIFOWheelStore to return Found:false
// on the first ReadItemsBatch call (simulating a concurrent refill advancing
// ColdQueueStore's read cursor right before updating inTransitCold/coldSpillSeq),
// verifying that lean OpClaim's !hasPayload guard triggers errApplyColdCacheStale
// and retries cleanly under coldGateMu.
type flakeyFirstBatchReadColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	missOnce   atomic.Bool
	batchCalls atomic.Int32
}

func (f *flakeyFirstBatchReadColdStore) ReadItemsBatch(ctx context.Context, vshard coldqueue.VShardID, reqs []coldqueue.ReadItemReq) ([]coldqueue.ReadItemResult, error) {
	f.batchCalls.Add(1)
	if f.missOnce.CompareAndSwap(false, true) {
		return make([]coldqueue.ReadItemResult, len(reqs)), nil
	}
	return f.ODirectFIFOWheelStore.ReadItemsBatch(ctx, vshard, reqs)
}

// TestLeanClaim_ConcurrentRefillAndSpillRaceRetriesUnderColdGate verifies:
//   - A concurrent refill miss during optimistic resolveApplyColdOffLock
//     (!cv.hasPayload && !underColdGate) returns errApplyColdCacheStale,
//     retries under coldGateMu, and leases all items with exact payloads.
//   - Missing payload under coldGateMu (e.g. t.cold == nil for non-shallow
//     ColdIndex item) fails explicitly with errColdClaimPayloadMissing and
//     never allocates an empty payload or advances appliedLSN.
func TestLeanClaim_ConcurrentRefillAndSpillRaceRetriesUnderColdGate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC))

	t.Run("optimistic_missing_payload_retries_under_coldGateMu", func(t *testing.T) {
		coldFS := sim.NewSimFS(sim.NewRand(10201))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		baseCold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = baseCold.Close() }()

		wrappedCold := &flakeyFirstBatchReadColdStore{ODirectFIFOWheelStore: baseCold}
		idx := NewMemColdIndex()
		defer func() { _ = idx.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   wrappedCold,
			ColdIndex:              idx,
			MaxKHot:                4,
			MinKHot:                1,
			DisableShallowColdFIFO: true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		defer func() { _ = tbl.Close() }()

		ptr := makeTestPointerKey(1, 2, 3, 601, 1, 1, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 601)
		wantID := []byte("race-refill-item-1")
		wantCK := []byte("ck-race-refill")
		wantPL := []byte("payload-race-refill-must-survive")

		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte("race-refill-item-0"), AtMS: now, Payload: []byte("p0"),
		})
		require.NoError(t, err)
		r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: wantID, AtMS: now + 1, ConstraintKeys: wantCK, Payload: wantPL,
		})
		require.NoError(t, err)

		// Spill item 1 to ODirect cold storage.
		require.NoError(t, tbl.spillPointerUpTo(ptr, 1, tbl.Stats().AppliedLSN))
		require.Equal(t, int64(1), tbl.Stats().ColdItemCount)

		// Replicate a lean OpClaim for cold item 1.
		claimLSN := tbl.Stats().AppliedLSN + 1
		claimPayload := AppendMutations(nil, []Mutation{{
			Op:             OpClaim,
			Pointer:        ptr,
			ItemIDHash:     r1.ItemIDHash,
			GroupID:        gid,
			AtMS:           now + 1,
			EnqueueLSN:     r1.LSN,
			ExpectedMutLSN: r1.LSN,
			NowMS:          now + 100,
			LeaseToken:     tbl.leaseTokenPrefix | 77,
			LeaseExpiresAt: now + 30_000,
			OwnerID:        [16]byte{8},
		}})
		require.NoError(t, tbl.AddReplicated(claimLSN, claimPayload))
		tbl.committed.Store(claimLSN)
		tbl.SetPersistedCommitLSN(claimLSN)
		require.NoError(t, tbl.Apply(claimLSN))

		require.GreaterOrEqual(t, wrappedCold.batchCalls.Load(), int32(2), "must retry ReadItemsBatch after optimistic miss")
		ip, ok := tbl.inProg.Validate(r1.ItemIDHash, tbl.leaseTokenPrefix|77)
		require.True(t, ok)
		gotID, gotCK, gotPL, err := tbl.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		require.NoError(t, err)
		require.Equal(t, wantID, gotID)
		require.Equal(t, wantCK, gotCK)
		require.Equal(t, wantPL, gotPL)
	})

	t.Run("missing_cold_store_under_coldGateMu_returns_explicit_error", func(t *testing.T) {
		idx := NewMemColdIndex()
		defer func() { _ = idx.Close() }()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       log,
			Clock:     clk,
			Cold:      nil, // no ColdQueueStore attached
			ColdIndex: idx,
			MaxKHot:   4,
			MinKHot:   1,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		defer func() { _ = tbl.Close() }()

		ptr := makeTestPointerKey(1, 2, 3, 602, 1, 1, 2)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 602)
		key := queue.HashItemID([]byte("missing-cold-payload"))

		// Register pointer in ptrReg and insert a non-shallow ColdIndex entry without a ColdQueueStore.
		tbl.ptrReg.Register(ptr)
		require.NoError(t, idx.PutBatch(tbl.currentSpillEpoch.Load(), []ColdIndexEntry{{
			ItemIDHash:  key,
			GroupID:     gid,
			PointerHash: ptr.PointerHash(),
			AtMS:        now,
			EnqueueLSN:  1,
			MutLSN:      1,
			ItemID:      []byte("missing-cold-payload"),
		}}))
		tbl.coldItemBloom.Add(key)
		tbl.coldItemCount.Add(1)

		claimLSN := tbl.Stats().AppliedLSN + 1
		claimPayload := AppendMutations(nil, []Mutation{{
			Op:             OpClaim,
			Pointer:        ptr,
			ItemIDHash:     key,
			GroupID:        gid,
			AtMS:           now,
			EnqueueLSN:     1,
			ExpectedMutLSN: 1,
			NowMS:          now + 100,
			LeaseToken:     tbl.leaseTokenPrefix | 88,
			LeaseExpiresAt: now + 30_000,
			OwnerID:        [16]byte{9},
		}})
		require.NoError(t, tbl.AddReplicated(claimLSN, claimPayload))
		tbl.committed.Store(claimLSN)
		err = tbl.Apply(claimLSN)
		require.ErrorIs(t, err, errColdClaimPayloadMissing)
		require.Equal(t, claimLSN-1, tbl.Stats().AppliedLSN, "appliedLSN must not advance on missing cold payload")
		require.Equal(t, int64(0), tbl.Stats().InProgCount, "must never silently allocate empty payload")
	})
}

// TestLeanClaim_CheckpointWithSpilledColdAndWALReplay verifies that taking a
// checkpoint with spilled cold items, claiming them via lean OpClaim WAL
// records, crashing, restoring the checkpoint, and replaying the lean OpClaim
// WAL records recovers identical InProgEntry payloads and RunTrackerDigest.
func TestLeanClaim_CheckpointWithSpilledColdAndWALReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(10301))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	idxDir := filepath.Join(t.TempDir(), "ckpt-replay-idx")
	cIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		MemTableBytes: 1 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = cIdx.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:                 1,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cq,
		ColdIndex:              cIdx,
		MaxKHot:                4,
		MinKHot:                1,
		DisableShallowColdFIFO: true,
	})
	require.NoError(t, err)
	log.BindTable(tbl)

	ptr := makeTestPointerKey(1, 2, 3, 701, 1, 1, 1)
	now := clk.NowMS()
	const totalItems = 8

	type itemExpect struct {
		key queue.ItemKey
		id  []byte
		ck  []byte
		pl  []byte
	}
	var expected [totalItems]itemExpect
	for i := range totalItems {
		id := []byte(fmt.Sprintf("ckpt-cold-item-%02d", i))
		ck := []byte(fmt.Sprintf("ck-%02d", i))
		pl := bytes.Repeat([]byte{byte('a' + i)}, 2048)
		r, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:        ptr,
			GroupID:        makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:         id,
			AtMS:           now + int64(i),
			ConstraintKeys: ck,
			Payload:        pl,
		})
		require.NoError(t, enqErr)
		expected[i] = itemExpect{key: r.ItemIDHash, id: id, ck: ck, pl: pl}
	}
	tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

	// Spill tail to cold and capture checkpoint BEFORE claiming!
	ckpt, okCkpt, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, okCkpt)
	require.Greater(t, tbl.Stats().ColdItemCount, int64(0), "checkpoint must contain spilled cold items")
	ckptLSN := ckpt.CheckpointLSN

	// Now claim ALL items (ClaimBatch refills cold tail as hot drains, producing
	// lean OpClaim WAL records after ckptLSN).
	clk.Advance(time.Second)
	var allClaimed []queue.ClaimedItem
	for len(allClaimed) < totalItems {
		cr, claimErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: totalItems,
			OwnerID:  [16]byte{0x77},
			ClientID: "replay-worker",
		})
		require.NoError(t, claimErr)
		require.NotEmpty(t, cr.Items, "ClaimBatch must drain remaining hot+cold items")
		allClaimed = append(allClaimed, cr.Items...)
	}
	require.Len(t, allClaimed, totalItems)
	wantDigest := tbl.RunTrackerDigest()

	// Collect post-checkpoint WAL records (all lean OpClaims!).
	log.mu.Lock()
	var tailRecs []LocalWALRecord
	for _, rec := range log.records {
		if rec.LSN > ckptLSN {
			tailRecs = append(tailRecs, LocalWALRecord{LSN: rec.LSN, Payload: append([]byte(nil), rec.Payload...)})
		}
	}
	log.mu.Unlock()
	require.NotEmpty(t, tailRecs)

	// Simulate abrupt crash, re-open ColdQueueStore from the same SimFS, and
	// recover so pop offsets match the durable checkpoint.
	require.NoError(t, tbl.Close())
	coldFS.Crash(sim.PowerLossDropAll)
	cq2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq2.Close() }()
	require.NoError(t, cq2.Recover(ctx))

	ckpt2, hasCkpt2 := cq2.LatestCheckpoint(1)
	require.True(t, hasCkpt2)
	require.Equal(t, ckptLSN, ckpt2.CheckpointLSN)

	log2 := NewLocalLog()
	recovered, err := NewTable(TableOptions{
		VShard:                 1,
		Log:                    log2,
		Clock:                  clk,
		Cold:                   cq2,
		ColdIndex:              cIdx,
		MaxKHot:                4,
		MinKHot:                1,
		DisableShallowColdFIFO: true,
	})
	require.NoError(t, err)
	log2.BindTable(recovered)
	defer func() { _ = recovered.Close() }()

	require.NoError(t, recovered.RestoreFromCheckpoint(ckpt2))
	for _, rec := range tailRecs {
		require.NoError(t, recovered.AddReplicated(rec.LSN, rec.Payload))
		recovered.AdvanceCommit(rec.LSN)
		recovered.SetPersistedCommitLSN(rec.LSN)
	}

	require.Equal(t, int64(totalItems), recovered.Stats().InProgCount)
	require.Equal(t, wantDigest, recovered.RunTrackerDigest(), "replayed RunTrackerDigest must match pre-crash leader")

	byKey := make(map[queue.ItemKey]itemExpect, totalItems)
	for _, e := range expected {
		byKey[e.key] = e
	}
	for _, ci := range allClaimed {
		ip, ok := recovered.inProg.Validate(ci.ItemIDHash, ci.LeaseToken)
		require.True(t, ok, "recovered lease token mismatch for %x", ci.ItemIDHash)
		gotID, gotCK, gotPL, readErr := recovered.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		require.NoError(t, readErr)
		exp := byKey[ci.ItemIDHash]
		require.Equal(t, exp.id, gotID)
		require.Equal(t, exp.ck, gotCK)
		require.Equal(t, exp.pl, gotPL)
	}
}

// TestLeanClaim_ColdBatchReadCoalescing verifies that replicating a 32-item
// lean ClaimBatch to a follower whose items are spilled on disk in ColdQueueStore
// coalesces the cold payload hydration into 1 O_DIRECT read instead of 32.
func TestLeanClaim_ColdBatchReadCoalescing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC))

	openReplica := func(seed uint64, maxKHot int) (*Table, *coldqueue.ODirectFIFOWheelStore, *LocalLog) {
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 16 << 10, // promote 32 × 2 KiB (~64 KiB) to dedicated 0x10 block
		})
		require.NoError(t, err)
		cIdx := NewMemColdIndex()
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   cq,
			ColdIndex:              cIdx,
			MaxKHot:                maxKHot,
			MinKHot:                1,
			AllowZeroMinKHot:       true,
			DisableShallowColdFIFO: true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		t.Cleanup(func() {
			_ = tbl.Close()
			_ = cIdx.Close()
			_ = cq.Close()
		})
		return tbl, cq, log
	}

	leader, _, leaderLog := openReplica(10401, 64)
	follower, followerCold, _ := openReplica(10402, 4)

	var replLSN uint64
	replicateToFollower := func() {
		leaderLog.mu.Lock()
		var recs []LocalWALRecord
		for _, rec := range leaderLog.records {
			if rec.LSN > replLSN {
				recs = append(recs, LocalWALRecord{LSN: rec.LSN, Payload: append([]byte(nil), rec.Payload...)})
			}
		}
		leaderLog.mu.Unlock()
		for _, rec := range recs {
			require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
			follower.AdvanceCommit(rec.LSN)
			follower.SetPersistedCommitLSN(rec.LSN)
			replLSN = rec.LSN
		}
	}

	ptr := makeTestPointerKey(1, 2, 3, 801, 1, 1, 1)
	now := clk.NowMS()
	const batchN = 32

	wantPayloads := make(map[queue.ItemKey][]byte, batchN)
	for i := range batchN {
		pl := bytes.Repeat([]byte{byte('0' + (i % 10))}, 2048)
		pl[0] = byte(i)
		r, err := leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer:        ptr,
			GroupID:        makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:         []byte(fmt.Sprintf("coalesce-item-%02d", i)),
			AtMS:           now + int64(i),
			ConstraintKeys: []byte(fmt.Sprintf("ck-%02d", i)),
			Payload:        pl,
		})
		require.NoError(t, err)
		wantPayloads[r.ItemIDHash] = pl
	}
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	// Spill all 32 items on follower to disk in ODirectFIFOWheelStore (0 hot, 32 cold).
	require.NoError(t, follower.spillPointerUpTo(ptr, 0, follower.Stats().AppliedLSN))
	require.NoError(t, followerCold.FlushUpTo(ctx, 1, follower.Stats().AppliedLSN))
	require.Equal(t, int64(0), follower.Stats().HotItemCount)
	require.Equal(t, int64(batchN), follower.Stats().ColdItemCount)

	// Leader claims all 32 items in ONE lean ClaimBatch.
	clk.Advance(time.Second)
	claimResp, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: batchN,
		OwnerID:  [16]byte{0x99},
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, batchN)

	// Replicate that single lean ClaimBatch WAL record to follower and measure cold disk reads!
	bytesBefore := followerCold.Stats().BytesRead
	replicateToFollower()
	bytesRead := followerCold.Stats().BytesRead - bytesBefore

	require.Equal(t, int64(batchN), follower.Stats().InProgCount)
	for _, ci := range claimResp.Items {
		ip, ok := follower.inProg.Validate(ci.ItemIDHash, ci.LeaseToken)
		require.True(t, ok)
		_, _, gotPL, readErr := follower.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		require.NoError(t, readErr)
		require.Equal(t, wantPayloads[ci.ItemIDHash], gotPL)
	}

	// 32 × 2 KiB items fit in one 256 KiB O_DIRECT chunk (64 pages). Without
	// coalescing, 32 separate ReadItemAt calls would read > 2 MiB; with
	// coalescing it reads at most 1 chunk (<= 256 KiB)!
	const maxCoalescedBytes = 64 * coldqueue.PageSize
	require.Greater(t, bytesRead, int64(0), "expected on-disk cold read for flushed cold items")
	require.LessOrEqual(t, bytesRead, int64(maxCoalescedBytes),
		"32 cold items in 1 ClaimBatch should coalesce into 1 read (<= %d B), read %d B", maxCoalescedBytes, bytesRead)
}

// TestLeanClaim_NonClaimOpsDoZeroColdPayloadReads verifies that OpEnqueue
// dedup and OpMutateItemByID against a cold item do NOT trigger cold payload
// reads during resolveApplyColdOffLock.
func TestLeanClaim_NonClaimOpsDoZeroColdPayloadReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(10501))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	idx := NewMemColdIndex()
	defer func() { _ = idx.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:                 1,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cq,
		ColdIndex:              idx,
		MaxKHot:                4,
		MinKHot:                1,
		AllowZeroMinKHot:       true,
		DisableShallowColdFIFO: true,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	ptr := makeTestPointerKey(1, 2, 3, 901, 1, 1, 1)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 901)
	id := []byte("non-claim-cold-item")
	r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, GroupID: gid, ItemID: id, AtMS: now, Payload: bytes.Repeat([]byte("Z"), 2048),
	})
	require.NoError(t, err)
	tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
	require.NoError(t, tbl.spillPointerUpTo(ptr, 0, tbl.Stats().AppliedLSN))
	require.NoError(t, cq.FlushUpTo(ctx, 1, tbl.Stats().AppliedLSN))

	// 1. Duplicate OpEnqueue against cold item -> ErrDuplicateItem with 0 cold disk reads!
	bytesBefore := cq.Stats().BytesRead
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, GroupID: makeGroupIDWithTS(now, 902), ItemID: id, AtMS: now + 10, Payload: []byte("dup"),
	})
	require.True(t, errors.Is(err, queue.ErrDuplicateItem))
	require.Equal(t, bytesBefore, cq.Stats().BytesRead, "OpEnqueue dedup must do 0 cold payload reads")

	// 2. OpMutateItemByID (delete) against cold item -> 0 cold disk reads!
	delLSN := tbl.Stats().AppliedLSN + 1
	delPayload := AppendMutations(nil, []Mutation{{
		Op:           OpMutateItemByID,
		ItemIDHash:   r.ItemIDHash,
		MutateDelete: true,
		NowMS:        now + 20,
	}})
	require.NoError(t, tbl.AddReplicated(delLSN, delPayload))
	tbl.committed.Store(delLSN)
	require.NoError(t, tbl.Apply(delLSN))
	require.Equal(t, bytesBefore, cq.Stats().BytesRead, "OpMutateItemByID(delete) must do 0 cold payload reads")
}
