package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func coldPtrTestCache(t *testing.T, size int64) *pebble.Cache {
	cache := pebble.NewCache(size)
	t.Cleanup(cache.Unref)
	return cache
}

// lockAssertingColdIndex wraps a ColdIndex and verifies on every call (when
// armed) that Table.cmu and the target stripe lock are NOT held by the caller.
type lockAssertingColdIndex struct {
	ColdIndex
	tbl   *Table
	armed atomic.Bool
	calls atomic.Int64
	mu    sync.Mutex
	errs  []string
}

var _ ColdIndex = (*lockAssertingColdIndex)(nil)

func tryLockOffCaller(tryLock func() bool, unlock func()) bool {
	if tryLock() {
		unlock()
		return true
	}
	// Another goroutine (e.g., foreground Enqueue applying under cmu/st.mu
	// while asyncSpillWorker executes ColdIndex I/O concurrently) may briefly
	// hold the mutex. A real violation where the calling goroutine itself owns
	// the mutex can never acquire it on retry.
	deadline := time.Now().Add(50 * time.Millisecond)
	for time.Now().Before(deadline) {
		runtime.Gosched()
		if tryLock() {
			unlock()
			return true
		}
		time.Sleep(50 * time.Microsecond)
	}
	return false
}

func (l *lockAssertingColdIndex) checkLocks(op string) {
	if !l.armed.Load() || l.tbl == nil {
		return
	}
	l.calls.Add(1)
	if !tryLockOffCaller(l.tbl.cmu.TryLock, l.tbl.cmu.Unlock) {
		l.mu.Lock()
		l.errs = append(l.errs, fmt.Sprintf("%s called while Table.cmu is locked", op))
		l.mu.Unlock()
	}
	for i := range l.tbl.stripes {
		st := &l.tbl.stripes[i]
		if !tryLockOffCaller(st.mu.TryLock, st.mu.Unlock) {
			l.mu.Lock()
			l.errs = append(l.errs, fmt.Sprintf("%s called while stripe[%d].mu is locked", op, i))
			l.mu.Unlock()
			break
		}
	}
}

func (l *lockAssertingColdIndex) GetItem(k queue.ItemKey, maxValid uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	l.checkLocks("GetItem")
	return l.ColdIndex.GetItem(k, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetItemsBatch(keys []queue.ItemKey, maxValid uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	l.checkLocks("GetItemsBatch")
	return l.ColdIndex.GetItemsBatch(keys, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ItemsByGroup(gid [16]byte, maxValid uint64, aborted []EpochRange) ([]ColdIndexEntry, error) {
	l.checkLocks("ItemsByGroup")
	return l.ColdIndex.ItemsByGroup(gid, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetPointerKey(ph coldqueue.PointerHash, maxValid uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	l.checkLocks("GetPointerKey")
	return l.ColdIndex.GetPointerKey(ph, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetPointerMeta(l4 [16]byte, ph coldqueue.PointerHash, maxValid uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	l.checkLocks("GetPointerMeta")
	return l.ColdIndex.GetPointerMeta(l4, ph, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListPointerMetaByScope(opts ColdPointerListOptions, maxValid uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	l.checkLocks("ListPointerMetaByScope")
	return l.ColdIndex.ListPointerMetaByScope(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListPointerMetaAll(opts ColdPointerListAllOptions, maxValid uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	l.checkLocks("ListPointerMetaAll")
	return l.ColdIndex.ListPointerMetaAll(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) PutPointerMeta(ep uint64, metas []ColdPointerMeta) error {
	l.checkLocks("PutPointerMeta")
	return l.ColdIndex.PutPointerMeta(ep, metas)
}

func (l *lockAssertingColdIndex) MarkPointerMetaDeleted(ep uint64, refs []ColdPointerKeyRef, includeHash bool) error {
	l.checkLocks("MarkPointerMetaDeleted")
	return l.ColdIndex.MarkPointerMetaDeleted(ep, refs, includeHash)
}

func (l *lockAssertingColdIndex) RecordCheckpointCut(b ColdCheckpointCutBinding) error {
	l.checkLocks("RecordCheckpointCut")
	return l.ColdIndex.RecordCheckpointCut(b)
}

func (l *lockAssertingColdIndex) GetCheckpointCut(cutEpoch uint64) (ColdCheckpointCutBinding, bool, error) {
	l.checkLocks("GetCheckpointCut")
	return l.ColdIndex.GetCheckpointCut(cutEpoch)
}

func (l *lockAssertingColdIndex) WriteSpillBatch(ep uint64, batch ColdSpillBatch) error {
	l.checkLocks("WriteSpillBatch")
	return l.ColdIndex.WriteSpillBatch(ep, batch)
}

func (l *lockAssertingColdIndex) DeleteReadyKeys(maxEpoch uint64, ptrKeys []ColdReadyPtrKey, scopeKeys []ColdReadyScopeKey) error {
	l.checkLocks("DeleteReadyKeys")
	return l.ColdIndex.DeleteReadyKeys(maxEpoch, ptrKeys, scopeKeys)
}

func (l *lockAssertingColdIndex) ScanReadyPointersByScope(opts ColdReadyPtrListOptions, maxValid uint64, aborted []EpochRange) (ColdReadyPtrListResult, error) {
	l.checkLocks("ScanReadyPointersByScope")
	return l.ColdIndex.ScanReadyPointersByScope(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValid uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	l.checkLocks("ScanReadyCandidates")
	return l.ColdIndex.ScanReadyCandidates(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	l.checkLocks("DeleteRunKeys")
	return l.ColdIndex.DeleteRunKeys(maxSpillEpoch, keys)
}

func (l *lockAssertingColdIndex) GetColdRun(groupID [16]byte, maxValid uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	l.checkLocks("GetColdRun")
	return l.ColdIndex.GetColdRun(groupID, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValid uint64, aborted []EpochRange) ([16]byte, bool, error) {
	l.checkLocks("GetColdSingletonLock")
	return l.ColdIndex.GetColdSingletonLock(scopeL4, keyHash, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetColdRunByItem(itemIDHash queue.ItemKey, maxValid uint64, aborted []EpochRange) ([16]byte, bool, error) {
	l.checkLocks("GetColdRunByItem")
	return l.ColdIndex.GetColdRunByItem(itemIDHash, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetColdPendingFinalize(enqueueLSN uint64, groupID [16]byte, maxValid uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	l.checkLocks("GetColdPendingFinalize")
	return l.ColdIndex.GetColdPendingFinalize(enqueueLSN, groupID, maxValid, aborted)
}

func (l *lockAssertingColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValid uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	l.checkLocks("GetColdPendingFinalizeByItemKey")
	return l.ColdIndex.GetColdPendingFinalizeByItemKey(itemKey, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListColdRunsByPointer(opts ColdRunByPointerListOptions, maxValid uint64, aborted []EpochRange) (ColdRunByPointerListResult, error) {
	l.checkLocks("ListColdRunsByPointer")
	return l.ColdIndex.ListColdRunsByPointer(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, maxValid uint64, aborted []EpochRange) (ColdRunByScopeTSListResult, error) {
	l.checkLocks("ListColdRunsByScopeTS")
	return l.ColdIndex.ListColdRunsByScopeTS(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListColdRunsAll(opts ColdRunListAllOptions, maxValid uint64, aborted []EpochRange) (ColdRunListAllResult, error) {
	l.checkLocks("ListColdRunsAll")
	return l.ColdIndex.ListColdRunsAll(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValid uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	l.checkLocks("ListColdPendingFinalizes")
	return l.ColdIndex.ListColdPendingFinalizes(opts, maxValid, aborted)
}

func (l *lockAssertingColdIndex) ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValid uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	l.checkLocks("ListColdPendingFinalizesByScope")
	return l.ColdIndex.ListColdPendingFinalizesByScope(opts, maxValid, aborted)
}

func openColdPtrEvictTestStack(
	t *testing.T,
	seed uint64,
	usePebble bool,
	mutOpts func(*TableOptions),
) (*Table, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore, ColdIndex, *wal.WAL, *sim.SimFS, *sim.SimFS) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	cq, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	require.NoError(t, err)

	var coldIdx ColdIndex
	if usePebble {
		pebIdx, pErr := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           filepath.Join(t.TempDir(), "coldidx"),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, pErr)
		coldIdx = pebIdx
	} else {
		coldIdx = NewMemColdIndex()
	}

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cq,
		ColdIndex:   coldIdx,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     4,
		MinKHot:     2,
	})
	require.NoError(t, err)
	tbl := sh.Table()
	if mutOpts != nil {
		// Allow tests to toggle table flags post-open if needed.
		var o TableOptions
		mutOpts(&o)
		if o.DisableColdPointerEviction {
			tbl.coldPtrEvictionEnabled = false
		}
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = coldIdx.Close()
		_ = cq.Close()
		_ = w.Close()
	})
	return tbl, clk, cq, coldIdx, w, walFS, coldFS
}

func enqueueFutureJob(t *testing.T, tbl *Table, ptr queue.PointerKey, id string, groupNum uint64, atMS int64) queue.EnqueueResp {
	t.Helper()
	resp, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(id),
		GroupID: makeGroupIDWithTS(atMS, groupNum),
		AtMS:    atMS,
		Payload: []byte("payload-" + id),
	})
	require.NoError(t, err)
	return resp
}

// Verifies that a delta pointerState created between off-lock checkpoint
// preparation and cmu capture (both SpillAndCheckpoint and snapshot-pin
// checkpointCutUnderColdGateLocked) is hydrated before 0x13 capture and
// restores exact counts.
func TestColdPtrEvict_DeltaCreatedBetweenCheckpointPrepAndCapture(t *testing.T) {
	ctx := context.Background()
	tbl, clk, cq, coldIdx, _, _, _ := openColdPtrEvictTestStack(t, 9101, true, nil)

	p1 := makeTestPointerKey(1, 2, 3, 100, 1, 1, 1)
	p2 := makeTestPointerKey(1, 2, 3, 100, 1, 1, 2)
	farAt := clk.NowMS() + 2*time.Hour.Milliseconds()

	enqueueFutureJob(t, tbl, p1, "p1-wheel-1", 1, farAt)
	enqueueFutureJob(t, tbl, p2, "p2-wheel-1", 2, farAt+1000)

	// Spill L0 -> Cold Wheel and checkpoint: both p1 and p2 must be evicted!
	ckpt1, written, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, written)
	require.Equal(t, int64(2), tbl.coldEvictedPtrCount.Load())
	require.Equal(t, int64(2), tbl.evictedColdItemCount.Load())
	require.Equal(t, int64(2), tbl.evictedColdWheelCount.Load())
	require.Equal(t, int64(0), tbl.unhydratedDeltaCount.Load())

	// Verify slim v2 0x13 payload omits evicted pointers and encodes v2 totals.
	snap1, err := decodeCheckpointPayload(ckpt1.Payload)
	require.NoError(t, err)
	require.Empty(t, snap1.Pointers, "slim v2 checkpoint must omit evicted Cold-Wheel-only pointers")
	require.Equal(t, int64(2), snap1.EvictedColdPtrCount)
	require.Equal(t, int64(2), snap1.EvictedColdItemCount)
	require.Equal(t, int64(2), snap1.EvictedColdWheelCount)

	// Verify restore rejects slim v2 checkpoint without compatible Aux index.
	{
		noIdxLog := NewLocalLog()
		tblNoIdx, err := NewTable(TableOptions{Log: noIdxLog, Clock: clk})
		require.NoError(t, err)
		noIdxLog.BindTable(tblNoIdx)
		defer func() { _ = tblNoIdx.Close() }()
		require.ErrorIs(t, tblNoIdx.RestoreFromCheckpoint(ckpt1), errBadCheckpoint)

		staleIdx := NewMemColdIndex()
		defer func() { _ = staleIdx.Close() }()
		staleLog := NewLocalLog()
		tblStale, err := NewTable(TableOptions{Log: staleLog, Clock: clk, ColdIndex: staleIdx})
		require.NoError(t, err)
		staleLog.BindTable(tblStale)
		defer func() { _ = tblStale.Close() }()
		require.ErrorIs(t, tblStale.RestoreFromCheckpoint(ckpt1), errBadCheckpoint)
	}

	// Now create a hot delta on evicted p1 (unhydratedDeltaCount becomes 1) and
	// simultaneously exercise BOTH checkpoint paths under concurrent foreground
	// enqueues that create deltas and cancels while prep is running!
	enqueueFutureJob(t, tbl, p1, "p1-hot-delta", 1, clk.NowMS()+100)
	require.Equal(t, int64(1), tbl.unhydratedDeltaCount.Load())

	// Verify snapshot-pin cut (checkpointCutUnderColdGateLocked) hydrates the
	// delta off cmu and verifies unhydratedDeltaCount == 0 under cmu!
	tbl.reclaimMu.Lock()
	tbl.coldGateMu.Lock()
	ckpt2, written2, err := tbl.checkpointCutUnderColdGateLocked(ctx, nil)
	tbl.coldGateMu.Unlock()
	tbl.reclaimMu.Unlock()
	require.NoError(t, err)
	require.True(t, written2)
	require.Equal(t, int64(0), tbl.unhydratedDeltaCount.Load())
	require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load(), "p1 hydrated (has hot item), p2 stays evicted")

	snap2, err := decodeCheckpointPayload(ckpt2.Payload)
	require.NoError(t, err)
	require.Len(t, snap2.Pointers, 1)
	require.Equal(t, p1, snap2.Pointers[0].Pointer)
	require.Equal(t, int64(1), snap2.Pointers[0].ColdCount)
	require.Equal(t, int64(1), snap2.EvictedColdPtrCount)
	require.Equal(t, int64(1), snap2.EvictedColdItemCount)

	// Concurrently hammer foreground Enqueue (creating deltas on evicted pointers)
	// while cutting ordinary checkpoints: every checkpoint must capture zero
	// unhydrated deltas and keep total backlog exact.
	extraPtrs := make([]queue.PointerKey, 16)
	for i := range extraPtrs {
		extraPtrs[i] = makeTestPointerKey(1, 2, 3, 200, 1, 1, uint64(i+1))
		enqueueFutureJob(t, tbl, extraPtrs[i], fmt.Sprintf("ev-%d", i), uint64(10+i), farAt+int64(i*100))
	}
	_, _, err = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.Equal(t, int64(17), tbl.coldEvictedPtrCount.Load()) // p2 + 16 extraPtrs

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range extraPtrs {
			enqueueFutureJob(t, tbl, extraPtrs[i], fmt.Sprintf("delta-%d", i), uint64(10+i), clk.NowMS()+50)
		}
	}()
	for range 4 {
		_, _, cpErr := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, cpErr)
	}
	wg.Wait()

	ckptFinal, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.Equal(t, int64(0), tbl.unhydratedDeltaCount.Load())
	// 2 (p1) + 1 (p2) + 32 (16 wheel + 16 hot on extraPtrs) = 35 total items!
	require.Equal(t, int64(35), tbl.Stats().BacklogSize)
	require.Equal(t, int64(18), tbl.Stats().ColdItemCount)

	// Restore into a fresh Table sharing the flushed ColdQueueStore + ColdIndex
	// and confirm exact counts and zero unhydrated deltas!
	freshLog := NewLocalLog()
	freshTbl, err := NewTable(TableOptions{
		VShard:           1,
		LeaseTokenPrefix: tbl.leaseTokenPrefix,
		Log:              freshLog,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        coldIdx,
	})
	require.NoError(t, err)
	freshLog.BindTable(freshTbl)
	defer func() { _ = freshTbl.Close() }()
	require.NoError(t, freshTbl.RestoreFromCheckpoint(ckptFinal))
	require.Equal(t, int64(35), freshTbl.Stats().BacklogSize)
	require.Equal(t, int64(18), freshTbl.Stats().ColdItemCount)
	require.Equal(t, int64(1), freshTbl.coldEvictedPtrCount.Load())
	require.Equal(t, int64(0), freshTbl.unhydratedDeltaCount.Load())
}

// Verifies that when a leader promotes an evicted Cold-Wheel item and claims
// it while a follower still has only Pebble 'p'+'h' and the Cold Wheel record
// (st.ptrs[ptr] == nil), replicated OpClaim succeeds on the follower and stays
// in exact parity through Ack and subsequent PromoteDue/MaintainCold.
func TestColdPtrEvict_LeaderClaimOnFollowerEvictedWheel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))

	openReplica := func(seed uint64) (*Table, *coldqueue.ODirectFIFOWheelStore, *PebbleColdIndex, *LocalLog) {
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		cIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           filepath.Join(t.TempDir(), fmt.Sprintf("idx-%d", seed)),
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       log,
			Clock:     clk,
			Cold:      cq,
			ColdIndex: cIdx,
			MaxKHot:   4,
			MinKHot:   2,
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

	leader, _, _, leaderLog := openReplica(9201)
	follower, _, _, _ := openReplica(9210)

	// Helper to replicate all committed WAL records from leader -> follower.
	var replLSN uint64
	replicateToFollower := func() {
		leaderLog.mu.Lock()
		recs := make([]LocalWALRecord, 0)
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

	ptr := makeTestPointerKey(1, 2, 3, 300, 1, 1, 42)
	dueAt := clk.NowMS() + 30*time.Minute.Milliseconds()

	enqResp := enqueueFutureJob(t, leader, ptr, "wheel-job-1", 7, dueAt)
	leader.SetPersistedCommitLSN(leader.Stats().CommittedLSN)
	replicateToFollower()

	// Both replicas spill L0 -> Cold Wheel and evict ptr completely from DRAM!
	_, _, err := leader.SpillAndCheckpoint(ctx, leader.Stats().CommittedLSN)
	require.NoError(t, err)
	_, _, err = follower.SpillAndCheckpoint(ctx, follower.Stats().CommittedLSN)
	require.NoError(t, err)

	require.Equal(t, int64(1), leader.coldEvictedPtrCount.Load())
	require.Equal(t, int64(1), follower.coldEvictedPtrCount.Load())
	_, followerInReg := follower.ptrReg.Lookup(ptr.PointerHash())
	require.False(t, followerInReg, "follower must have evicted ptr from ptrReg")

	// Advance clock past dueAt. ONLY leader runs PromoteDue and ClaimBatch!
	clk.Advance(31 * time.Minute)
	nProm, err := leader.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 1, nProm)

	clResp, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
		OwnerID:  [16]byte{9},
	})
	require.NoError(t, err)
	require.Len(t, clResp.Items, 1)
	require.Equal(t, enqResp.ItemIDHash, clResp.Items[0].ItemIDHash)

	// Replicate OpClaim to follower while follower's ptr is STILL evicted (st.ptrs[ptr] == nil)!
	replicateToFollower()
	require.Equal(t, int64(1), follower.Stats().InProgCount, "follower must claim item directly from evicted cold wheel")
	_, ok := follower.inProg.Validate(enqResp.ItemIDHash, clResp.Items[0].LeaseToken)
	require.True(t, ok, "follower lease token must match leader")

	// Leader acks lease; replicate Ack to follower.
	require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: enqResp.ItemIDHash,
		LeaseToken: clResp.Items[0].LeaseToken,
	}))
	replicateToFollower()
	require.Equal(t, int64(0), follower.Stats().InProgCount)

	// Follower now runs PromoteDue + MaintainCold: superseded cold wheel copy
	// must be skipped (never resurrected!) and coldItemCount must drop to 0!
	nFollProm, err := follower.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 0, nFollProm, "acked wheel copy must not resurrect on follower PromoteDue")
	_, err = follower.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	require.Equal(t, int64(0), follower.Stats().ColdItemCount)
	require.Equal(t, int64(0), follower.Stats().BacklogSize)
	require.Equal(t, int64(0), follower.coldEvictedPtrCount.Load())
}

// Verifies CancelPointer racing hydration and a post-cancel Enqueue across both
// orderings (drain-first vs hydrate-first) and both crash cuts (crash before
// 0x13 + WAL replay vs crash after 0x13 + restart), plus BulkCancel covering
// evicted pointers.
func TestColdPtrEvict_CancelRacingHydrationAndPostCancelEnqueueAcrossCrashCuts(t *testing.T) {
	ctx := context.Background()

	for _, hydrateFirst := range []bool{false, true} {
		name := "DrainFirst"
		if hydrateFirst {
			name = "HydrateFirst"
		}
		t.Run(name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
			walFS := sim.NewSimFS(sim.NewRand(9301))
			coldFS := sim.NewSimFS(sim.NewRand(9302))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			pebDir := filepath.Join(t.TempDir(), "coldidx")
			cIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: pebDir, MemTableBytes: 2 << 20})
			require.NoError(t, err)

			sh, err := OpenShard(ctx, ShardOptions{
				ShardID:     1,
				VShard:      1,
				WAL:         w,
				Cold:        cq,
				ColdIndex:   cIdx,
				Clock:       clk,
				AutoPersist: true,
				MaxKHot:     4,
				MinKHot:     2,
			})
			require.NoError(t, err)
			tbl := sh.Table()

			ptr := makeTestPointerKey(1, 2, 3, 400, 1, 1, 1)
			ptrBulk := makeTestPointerKey(1, 2, 3, 401, 1, 1, 2)
			farAt := clk.NowMS() + time.Hour.Milliseconds()

			for i := range 3 {
				enqueueFutureJob(t, tbl, ptr, fmt.Sprintf("pre-%d", i), 1, farAt+int64(i*1000))
			}
			enqueueFutureJob(t, tbl, ptrBulk, "bulk-wheel-1", 2, farAt)

			// Checkpoint 1: both ptr (3 items) and ptrBulk (1 item) are evicted!
			_, err = sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, int64(2), tbl.coldEvictedPtrCount.Load())
			require.Equal(t, int64(4), tbl.Stats().ColdItemCount)

			// lock coldGateMu on a separate goroutine while applying CancelPointer(ptr)
			// + BulkCancel(ptrBulk) + immediate post-BulkCancel Enqueue on evicted
			// ptrBulk (creating a delta on ptrBulk!) so tryDrainPendingColdOps does
			// NOT drain automatically yet (and without violating lockrank RuntimeApply
			// < QueueColdGate on the writer goroutine).
			gateHeld := make(chan struct{})
			releaseGate := make(chan struct{})
			gateDone := make(chan struct{})
			go func() {
				tbl.coldGateMu.Lock()
				close(gateHeld)
				<-releaseGate
				tbl.coldGateMu.Unlock()
				close(gateDone)
			}()
			<-gateHeld
			require.NoError(t, tbl.CancelPointer(ctx, ptr))
			require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptrBulk.Scope.L4,
				StartMS:    farAt - 10_000,
				EndMS:      farAt + 10_000,
			}))
			// Post-cancel enqueue on evicted ptrBulk (different GroupID outside canceled
			// window or after CancelLSN) creates a delta while ptrBulk is evicted!
			postResp := enqueueFutureJob(t, tbl, ptrBulk, "post-cancel-alive", 3, farAt+5000)
			require.Equal(t, int64(1), tbl.unhydratedDeltaCount.Load())
			close(releaseGate)
			<-gateDone

			tbl.coldGateMu.Lock()

			if hydrateFirst {
				// Force hydration BEFORE coldOpDropPtr / coldOpDropScopeGroupTS runs!
				_, hErr := tbl.hydratePointerUnderColdGateLocked(ptr)
				require.NoError(t, hErr)
				_, hErr = tbl.hydratePointerUnderColdGateLocked(ptrBulk)
				require.NoError(t, hErr)
				tbl.drainPendingColdOpsUnderGateLocked()
			} else {
				// Force coldOpDropPtr / coldOpDropScopeGroupTS BEFORE hydration!
				tbl.drainPendingColdOpsUnderGateLocked()
				_, hErr := tbl.hydratePointerUnderColdGateLocked(ptr)
				require.NoError(t, hErr)
				_, hErr = tbl.hydratePointerUnderColdGateLocked(ptrBulk)
				require.NoError(t, hErr)
			}
			tbl.coldGateMu.Unlock()

			// Pre-cancel 3 items on ptr must have been subtracted ONCE; remaining:
			// ptrBulk's 1 pre-cancel wheel item (subtracted on wheel trim/skip) +
			// 1 live post-cancel L0 item = 2 total items!
			require.Equal(t, int64(2), tbl.Stats().BacklogSize)
			require.Equal(t, int64(1), tbl.Stats().ColdItemCount)
			require.Equal(t, int64(0), tbl.coldEvictedPtrCount.Load())

			// Crash Cut A: BEFORE next 0x13 checkpoint! Simulate power-loss reopen
			// from Checkpoint 1 + WAL replay of CancelPointer, post-cancel Enqueue,
			// and BulkCancel.
			require.NoError(t, sh.Close())
			require.NoError(t, cIdx.Close())
			require.NoError(t, cq.Close())
			require.NoError(t, w.Close())

			w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			cq2, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			cIdx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: pebDir, MemTableBytes: 2 << 20})
			require.NoError(t, err)
			sh2, err := OpenShard(ctx, ShardOptions{
				ShardID:     1,
				VShard:      1,
				WAL:         w2,
				Cold:        cq2,
				ColdIndex:   cIdx2,
				Clock:       clk,
				AutoPersist: true,
				MaxKHot:     4,
				MinKHot:     2,
			})
			require.NoError(t, err)

			// Checkpoint 2 (now post-cancel item spills to Cold Wheel and evicts
			// cleanly — proving post-cancel evicted 'p' is NOT killed by earlier
			// PointerTombstone!).
			_, err = sh2.FlushAndCheckpoint(ctx)
			require.NoError(t, err)

			// Crash Cut B: AFTER Checkpoint 2! Reopen and promote everything!
			require.NoError(t, sh2.Close())
			require.NoError(t, cIdx2.Close())
			require.NoError(t, cq2.Close())
			require.NoError(t, w2.Close())

			w3, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer func() { _ = w3.Close() }()
			cq3, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = cq3.Close() }()
			cIdx3, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: pebDir, MemTableBytes: 2 << 20})
			require.NoError(t, err)
			defer func() { _ = cIdx3.Close() }()
			sh3, err := OpenShard(ctx, ShardOptions{
				ShardID:     1,
				VShard:      1,
				WAL:         w3,
				Cold:        cq3,
				ColdIndex:   cIdx3,
				Clock:       clk,
				AutoPersist: true,
				MaxKHot:     4,
				MinKHot:     2,
			})
			require.NoError(t, err)
			defer func() { _ = sh3.Close() }()
			tbl3 := sh3.Table()

			// Advance past all wheel timestamps, promote, claim, and maintain!
			clk.Advance(2 * time.Hour)
			nProm, err := tbl3.PromoteDue(ctx, clk.NowMS())
			require.NoError(t, err)
			require.Equal(t, 1, nProm, "ONLY post-cancel-alive should promote; all 3 pre-cancel + bulk item must skip")

			cl, err := tbl3.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrBulk, MaxItems: 5, OwnerID: [16]byte{1}})
			require.NoError(t, err)
			require.Len(t, cl.Items, 1)
			require.Equal(t, postResp.ItemIDHash, cl.Items[0].ItemIDHash)
			require.NoError(t, tbl3.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: cl.Items[0].ItemIDHash,
				LeaseToken: cl.Items[0].LeaseToken,
			}))
			_, err = sh3.MaintainCold(ctx, clk.NowMS(), 0)
			require.NoError(t, err)
			require.Equal(t, int64(0), tbl3.Stats().ColdItemCount)
			require.Equal(t, int64(0), tbl3.Stats().BacklogSize)
		})
	}
}

// verifies a scrub pass started at E1 while pointer pointer 1 is DRAM-owned, paused
// mid-pass while checkpoint E2 evicts pointer 1 to Pebble (removing pointer 1 from
// t.ckptLiveColdPtrs@E2 while 'p'@E1 also lacks pointer 1), then resumed to completion
// on both PebbleColdIndex and MemColdIndex (zero MemColdIndex deadlock, zero
// false deletion of pointer 1's live 'i'/'g' keys, and canScrubPtrVersions trigger).
func TestColdPtrEvict_ScrubResumedAcrossCheckpointMovingOwnership(t *testing.T) {
	ctx := context.Background()

	for _, usePebble := range []bool{false, true} {
		name := "MemColdIndex"
		if usePebble {
			name = "PebbleColdIndex"
		}
		t.Run(name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
			walFS := sim.NewSimFS(sim.NewRand(9401))
			coldFS := sim.NewSimFS(sim.NewRand(9402))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer func() { _ = w.Close() }()
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = cq.Close() }()

			var baseIdx ColdIndex
			if usePebble {
				peb, pErr := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/scrub-ownership-move",
					FS:            vfs.NewMem(),
					Cache:         coldPtrTestCache(t, 8<<20),
					MemTableBytes: 1 << 20,
				})
				require.NoError(t, pErr)
				defer func() { _ = peb.Close() }()
				baseIdx = peb
			} else {
				mem := NewMemColdIndex()
				defer func() { _ = mem.Close() }()
				baseIdx = mem
			}
			// Cap each scrub step to 2 keys so the pass pauses mid-flight!
			cappedIdx := &cappedScrubColdIndex{ColdIndex: baseIdx, maxKeys: 2}

			sh, err := OpenShard(ctx, ShardOptions{
				ShardID:     1,
				VShard:      1,
				WAL:         w,
				Cold:        cq,
				ColdIndex:   cappedIdx,
				Clock:       clk,
				AutoPersist: true,
				MaxKHot:     2,
				MinKHot:     2,
			})
			require.NoError(t, err)
			defer func() { _ = sh.Close() }()
			tbl := sh.Table()

			pMove := makeTestPointerKey(1, 2, 3, 500, 1, 1, 1)
			pDrop := makeTestPointerKey(1, 2, 3, 501, 1, 1, 2)
			farAt := clk.NowMS() + time.Hour.Milliseconds()

			// keep pMove in DRAM during E1 by keeping eviction disabled temporarily,
			// while spilling both pMove and pDrop to Cold Wheel, then canceling pDrop
			// so MaintainCold has unscrubbedDropLSN > 0 to start a scrub pass at E1!
			tbl.coldPtrEvictionEnabled = false
			moveResp := enqueueFutureJob(t, tbl, pMove, "move-wheel-1", 1, farAt)
			dropResp := enqueueFutureJob(t, tbl, pDrop, "drop-wheel-1", 2, farAt)
			for i := range 4 {
				enqueueFutureJob(t, tbl, pDrop, fmt.Sprintf("drop-extra-%d", i), 2, farAt+int64(i+1))
			}
			_, err = sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)
			require.NoError(t, tbl.CancelPointer(ctx, pDrop))
			_, err = sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)

			// At E1: pMove is DRAM-owned (in t.ckptLiveColdPtrs@E1, NOT in Pebble 'p'@E1).
			require.Equal(t, int64(0), tbl.coldEvictedPtrCount.Load())

			// Start scrub pass at E1 (budget=2 keys -> pauses mid-pass!).
			_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
			require.NoError(t, err)
			tbl.coldGateMu.Lock()
			require.True(t, tbl.coldScrubActive.Load(), "scrub pass must be active and paused mid-flight")
			e1Epoch := tbl.coldScrubMaxEpoch
			tbl.coldGateMu.Unlock()

			// Now enable eviction and cut Checkpoint E2: moves pMove DRAM -> Pebble 'p'@E2,
			// removing pMove from t.ckptLiveColdPtrs@E2!
			tbl.coldPtrEvictionEnabled = true
			_, err = sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load(), "pMove must be evicted at E2")
			require.Greater(t, tbl.committedSpillEpoch.Load(), e1Epoch)

			// Resume MaintainCold until the E1 scrub pass completes!
			// On MemColdIndex this also proves zero deadlock inside ScrubStepWithPtrMeta.
			completed := false
			for range 64 {
				st, mErr := sh.MaintainCold(ctx, clk.NowMS(), 0)
				require.NoError(t, mErr)
				if st.ColdIdxScrubPasses > 0 {
					completed = true
					break
				}
			}
			require.True(t, completed, "resumed scrub pass must complete cleanly")

			// pMove's live ColdIndex record MUST still be intact!
			ent, ptrGot, ok, err := tbl.lookupLiveColdItemErr(moveResp.ItemIDHash)
			require.NoError(t, err)
			require.True(t, ok, "pMove's live ColdIndex record must NOT be deleted when ownership moved DRAM->Pebble mid-scrub")
			require.Equal(t, pMove, ptrGot)
			require.Equal(t, moveResp.ItemIDHash, ent.ItemIDHash)

			// pDrop's dead ColdIndex record must be reclaimed!
			maxV, ab := tbl.coldIdxReadState()
			_, foundDrop, err := baseIdx.GetItem(dropResp.ItemIDHash, maxV, ab)
			require.NoError(t, err)
			require.False(t, foundDrop, "pDrop's canceled key should be physically scrubbed")

			// Verify canScrubPtrVersions triggers a scrub pass even with zero drops/aborts,
			// and version writes arriving during a pass stay eligible for the next pass!
			tbl.coldGateMu.Lock()
			tbl.unscrubbedDropLSN.Store(0)
			tbl.setColdIdxAborted(nil)
			tbl.coldPtrVersionWriteSeq.Store(tbl.coldPtrVersionScrubbedSeq.Load() + coldPtrVersionScrubThreshold)
			tbl.coldGateMu.Unlock()

			// Step 1 starts the pass (capturing startSeq), then bump writeSeq mid-pass!
			_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
			require.NoError(t, err)
			tbl.coldGateMu.Lock()
			require.True(t, tbl.coldScrubActive.Load(), "canScrubPtrVersions must start a scrub pass")
			tbl.coldPtrVersionWriteSeq.Add(coldPtrVersionScrubThreshold)
			tbl.coldGateMu.Unlock()

			pass2Done := false
			for range 64 {
				st, mErr := sh.MaintainCold(ctx, clk.NowMS(), 0)
				require.NoError(t, mErr)
				if st.ColdIdxScrubPasses > 0 {
					pass2Done = true
					break
				}
			}
			require.True(t, pass2Done)
			// Because +threshold arrived during pass2, the NEXT MaintainCold tick
			// must still be eligible to start another scrub pass!
			_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
			require.NoError(t, err)
			tbl.coldGateMu.Lock()
			stillEligible := tbl.coldScrubActive.Load()
			tbl.coldGateMu.Unlock()
			require.True(t, stillEligible, "pointer version writes arriving mid-pass must remain eligible for next pass")
		})
	}
}

// Points 1, 3, 6: Lock-aware ColdIndex I/O verification (zero cmu/st.mu held
// during ColdIndex calls on Apply/Enqueue/Claim/Mutate/CommitLease/Checkpoint),
// staged eviction revalidation + LastUnparkedAtMS preservation, and merged
// delta+cold-base reads (InspectBucket, EstimatePosition, ListPointers L1..L4 &
// level==0, ScopeStats L1..L4, ListPointerMetaAll).
func TestColdPtrEvict_LockAwareColdIndexIOAndMergedReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(9501))
	coldFS := sim.NewSimFS(sim.NewRand(9502))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/lock-aware-io",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 8<<20),
		MemTableBytes: 1 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()

	lockIdx := &lockAssertingColdIndex{ColdIndex: peb}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cq,
		ColdIndex:   lockIdx,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     4,
		MinKHot:     2,
	})
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()
	tbl := sh.Table()
	lockIdx.tbl = tbl
	lockIdx.armed.Store(true)

	// Create pointers across 3 different L4 scopes sharing L1=1 / L2=2.
	p1 := makeTestPointerKey(1, 2, 10, 1001, 1, 1, 1)
	p2 := makeTestPointerKey(1, 2, 10, 1002, 1, 1, 2)
	p3 := makeTestPointerKey(1, 2, 20, 1003, 1, 1, 3)
	farAt := clk.NowMS() + time.Hour.Milliseconds()

	r1 := enqueueFutureJob(t, tbl, p1, "p1-cold", 1, farAt)
	enqueueFutureJob(t, tbl, p2, "p2-cold", 2, farAt+1000)
	enqueueFutureJob(t, tbl, p3, "p3-cold", 3, farAt+2000)

	// Spill & evict all 3 pointers.
	_, err = sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(3), tbl.coldEvictedPtrCount.Load())

	// Create an unhydrated delta on evicted p1 (1 hot item + 1 cold wheel item).
	hotAt := clk.NowMS() + 50
	rHot := enqueueFutureJob(t, tbl, p1, "p1-hot", 1, hotAt)
	require.Equal(t, int64(1), tbl.unhydratedDeltaCount.Load())

	// Exercise MutateItemByID on cold evicted item + duplicate Enqueue against
	// evicted item + ClaimBatch + CommitLease while lockIdx is armed!
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p2,
		ItemID:  []byte("p2-cold"),
		GroupID: makeGroupIDWithTS(farAt+1000, 2),
		AtMS:    farAt + 1000,
		Payload: []byte("dup"),
	})
	require.ErrorIs(t, err, queue.ErrDuplicateItem)

	// PeekPointer and InspectBucket on delta p1 must combine BOTH hot item and evicted cold wheel item!
	listP1, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: p1, MaxItems: 10})
	require.NoError(t, err)
	require.Len(t, listP1, 2, "PeekPointer on delta must return both hot item and cold wheel base item")

	inspP1, okP1 := tbl.InspectBucket(p1)
	require.True(t, okP1)
	require.Equal(t, int64(1), inspP1.ColdCount)
	require.Equal(t, int64(2), inspP1.Depth, "InspectBucket on delta must merge hot + evicted cold depth")

	// PeekPointer and InspectBucket on purely evicted p2 must return its cold wheel item!
	listP2, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: p2, MaxItems: 10})
	require.NoError(t, err)
	require.Len(t, listP2, 1)

	inspP2, okP2 := tbl.InspectBucket(p2)
	require.True(t, okP2)
	require.Equal(t, int64(1), inspP2.ColdCount)
	require.Equal(t, int64(1), inspP2.Depth)

	// InspectItem on evicted p1's cold item must see combined hot + cold count!
	pos, err := tbl.InspectItem(ctx, r1.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, queue.ItemLocCold, pos.Item.Location)
	require.Equal(t, int64(2), pos.Bucket.Depth)
	require.GreaterOrEqual(t, pos.Position, int64(1))

	// ListPointers & ScopeStats across L1, L3, L4, and level==0 must combine
	// delta p1 + evicted p2 & p3 and count p1 ONCE!
	allPtrs := tbl.ListPointers(queue.ScopePath{}, 0)
	require.Len(t, allPtrs, 3, "shard-wide ListPointers must return p1 (merged once), p2, p3")
	var p1Sum queue.PointerSummary
	for _, s := range allPtrs {
		if s.Pointer == p1 {
			p1Sum = s
		}
	}
	require.Equal(t, int64(1), p1Sum.HotCount)
	require.Equal(t, int64(1), p1Sum.ColdCount)
	require.Equal(t, int64(1), p1Sum.ColdWheelCount)
	require.Equal(t, hotAt, p1Sum.MinAtMS)

	l3Ptrs := tbl.ListPointers(queue.ScopePath{L1: p1.Scope.L1, L2: p1.Scope.L2, L3: p1.Scope.L3}, queue.ScopeLevelL3)
	require.Len(t, l3Ptrs, 2, "L3 ListPointers must return p1 and p2 across L4=1001,1002")

	l1Stats := tbl.ScopeStats(queue.ScopePath{L1: p1.Scope.L1}, queue.ScopeLevelL1)
	require.Equal(t, int64(3), l1Stats.PointerCount, "p1 delta+base must be counted once")
	require.Equal(t, int64(3), l1Stats.ColdCount)
	require.Equal(t, int64(1), l1Stats.ReadyCount+l1Stats.FutureCount)

	l4Stats := tbl.ScopeStats(queue.ScopePath{L1: p1.Scope.L1, L2: p1.Scope.L2, L3: p1.Scope.L3, L4: p1.Scope.L4}, queue.ScopeLevelL4)
	require.Equal(t, int64(1), l4Stats.PointerCount)
	require.Equal(t, int64(1), l4Stats.ColdCount)

	// Hydration must preserve newer DRAM LastUnparkedAtMS!
	st1 := tbl.stripeOf(p1)
	st1.mu.Lock()
	newerUnpark := clk.NowMS() + 99_999
	st1.ptrs[p1].lastUnparkedAtMS = newerUnpark
	st1.mu.Unlock()

	tbl.coldGateMu.Lock()
	hydrated, err := tbl.hydratePointerUnderColdGateLocked(p1)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.True(t, hydrated)
	st1.mu.Lock()
	require.Equal(t, newerUnpark, st1.ptrs[p1].lastUnparkedAtMS, "hydration must preserve newer DRAM LastUnparkedAtMS")
	st1.mu.Unlock()

	// Claim & CommitLease hot item on p1 while lockIdx is armed.
	clk.Advance(100 * time.Millisecond)
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: p1, MaxItems: 1, OwnerID: [16]byte{5}})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, rHot.ItemIDHash, cl.Items[0].ItemIDHash)
	_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		},
		Next: []queue.EnqueueReq{{
			Pointer: p1,
			ItemID:  []byte("p1-succ"),
			GroupID: makeGroupIDWithTS(clk.NowMS(), 1),
			AtMS:    clk.NowMS(),
			Payload: []byte("succ"),
		}},
	})
	require.NoError(t, err)

	// Mutate evicted cold item on p3 while lockIdx is armed.
	require.NoError(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   queue.HashItemID([]byte("p3-cold")),
		ResetAttempt: true,
		UnleasedOnly: true,
	}))

	// Snapshot-pin cut while lockIdx is armed.
	tbl.reclaimMu.Lock()
	tbl.coldGateMu.Lock()
	_, _, err = tbl.checkpointCutUnderColdGateLocked(ctx, nil)
	tbl.coldGateMu.Unlock()
	tbl.reclaimMu.Unlock()
	require.NoError(t, err)

	lockIdx.armed.Store(false)
	require.Greater(t, lockIdx.calls.Load(), int64(0), "lockAssertingColdIndex must have observed ColdIndex calls")
	lockIdx.mu.Lock()
	require.Empty(t, lockIdx.errs, "ZERO ColdIndex calls may execute with Table.cmu locked or stripe.mu")
	lockIdx.mu.Unlock()
}

type hookPutPtrMetaColdIndex struct {
	ColdIndex
	onPutPtrMeta func(epoch uint64, metas []ColdPointerMeta)
}

func (h *hookPutPtrMetaColdIndex) PutPointerMeta(epoch uint64, metas []ColdPointerMeta) error {
	err := h.ColdIndex.PutPointerMeta(epoch, metas)
	if err == nil && h.onPutPtrMeta != nil {
		h.onPutPtrMeta(epoch, metas)
	}
	return err
}

func (h *hookPutPtrMetaColdIndex) WriteSpillBatch(epoch uint64, batch ColdSpillBatch) error {
	err := h.ColdIndex.WriteSpillBatch(epoch, batch)
	if err == nil && h.onPutPtrMeta != nil && len(batch.PtrMetas) > 0 {
		h.onPutPtrMeta(epoch, batch.PtrMetas)
	}
	return err
}

// TestColdPtrEvict_StagedEvictionRevalidationAbort verifies that if foreground
// apply mutates a pointer (bumping stateRev) after PutPointerMeta has staged
// 'p' at an unpublished epoch, tryEvictPointerUnderColdGateLocked aborts the
// staged epoch, keeps DRAM ownership, and leaves the staged 'p' record
// permanently invisible to readers even after later epochs are published.
func TestColdPtrEvict_StagedEvictionRevalidationAbort(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9450))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/staged-evict-abort",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = rawIdx.Close() }()

	hookIdx := &hookPutPtrMetaColdIndex{ColdIndex: rawIdx}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: hookIdx,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 777)
	farAt := clk.NowMS() + time.Hour.Milliseconds()
	enqueueFutureJob(t, tbl, p, "wheel-1", 1, farAt)

	// Spill into Cold Wheel without evicting yet so p is an evictable DRAM pointer.
	tbl.coldPtrEvictionEnabled = false
	_, _, err = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	tbl.coldPtrEvictionEnabled = true

	// Arm hook: right after PutPointerMeta stages 'p' at an unpublished epoch,
	// simulate a foreground stateRev mutation (e.g. Unpark updating LastUnparkedAtMS).
	var stagedEp uint64
	newerUnpark := clk.NowMS() + 12345
	hookIdx.onPutPtrMeta = func(ep uint64, metas []ColdPointerMeta) {
		if len(metas) == 1 && metas[0].Pointer == p && stagedEp == 0 {
			stagedEp = ep
			st := tbl.stripeOf(p)
			st.mu.Lock()
			if ps := st.ptrs[p]; ps != nil {
				ps.lastUnparkedAtMS = newerUnpark
				ps.stateRev++
			}
			st.mu.Unlock()
		}
	}

	tbl.coldGateMu.Lock()
	evicted, err := tbl.tryEvictPointerUnderColdGateLocked(p)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.False(t, evicted, "eviction must abort when stateRev changes mid-staging")
	require.NotZero(t, stagedEp)

	// Pointer must still be DRAM-owned with the newer LastUnparkedAtMS.
	st := tbl.stripeOf(p)
	st.mu.Lock()
	ps := st.ptrs[p]
	require.NotNil(t, ps)
	require.Equal(t, newerUnpark, ps.lastUnparkedAtMS)
	st.mu.Unlock()
	require.Equal(t, int64(0), tbl.coldEvictedPtrCount.Load())

	// Even after publishing a higher epoch, the aborted staged 'p' record must
	// remain invisible at the published read view!
	tbl.coldGateMu.Lock()
	laterEp := tbl.allocStagedEpochLocked()
	tbl.publishStagedEpochLocked(laterEp)
	tbl.coldGateMu.Unlock()

	maxValid, aborted := tbl.coldIdxReadState()
	require.Greater(t, maxValid, stagedEp)
	_, found, err := rawIdx.GetPointerMeta(p.Scope.L4, p.PointerHash(), maxValid, aborted)
	require.NoError(t, err)
	require.False(t, found, "aborted staged 'p' record must stay invisible after later epoch publication")
}

// TestColdPtrEvict_MaintainColdDropClearanceSafety verifies:
//  1. When cold was non-empty at the latest committed 0x13 checkpoint
//     (ckptColdItemCount > 0), draining cold to 0 before the next checkpoint
//     must not trigger MaintainCold's O(1) abort of 1..currentSpillEpoch
//     (which would let scrub delete live items still referenced by the durable 0x13 cut).
//  2. When cold is empty at the committed 0x13 cut and a failed staged eviction
//     aborted epoch > currentSpillEpoch, MaintainCold aborts through
//     max(currentSpillEpoch, maxStagedEpoch) so the aborted ghost 'p' stays invisible.
func TestColdPtrEvict_MaintainColdDropClearanceSafety(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 5, 18, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9480))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/maint-drop-safety",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = rawIdx.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: rawIdx,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 888)
	farAt := clk.NowMS() + 2*time.Minute.Milliseconds()
	resp := enqueueFutureJob(t, tbl, p, "keep-across-ckpt", 1, farAt)

	_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(1), tbl.ckptColdItemCount)

	// Mark an unscrubbed drop <= checkpointLSN, then promote the only cold item
	// to Hot so coldItemCount == 0 while ckptColdItemCount == 1!
	tbl.raiseUnscrubbedDropLSN(tbl.checkpointLSN.Load())
	clk.Advance(3 * time.Minute)
	_, err = tbl.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, int64(0), tbl.Stats().ColdItemCount)

	// MaintainCold MUST NOT abort committed epochs while ckptColdItemCount > 0.
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	committedEp := tbl.committedSpillEpoch.Load()
	_, foundAtCkpt, err := rawIdx.GetItem(resp.ItemIDHash, committedEp, nil)
	require.NoError(t, err)
	require.True(t, foundAtCkpt, "committed 0x13 cold item must NOT be scrubbed while ckptColdItemCount > 0")

	// Now commit a checkpoint with 0 cold items, stage+abort a ghost 'p' at
	// stageEp > currentSpillEpoch, and trigger MaintainCold step 4.
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: p, MaxItems: 1, OwnerID: [16]byte{1}})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}))
	_, wrote, err = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(0), tbl.ckptColdItemCount)

	tbl.coldGateMu.Lock()
	ghostEp := tbl.allocStagedEpochLocked()
	require.NoError(t, rawIdx.PutPointerMeta(ghostEp, []ColdPointerMeta{{
		Pointer:        p,
		PointerHash:    p.PointerHash(),
		ColdCount:      1,
		ColdWheelCount: 1,
	}}))
	tbl.abortStagedEpochLocked(ghostEp)
	tbl.coldGateMu.Unlock()

	tbl.raiseUnscrubbedDropLSN(tbl.checkpointLSN.Load())
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)

	maxValid, aborted := tbl.coldIdxReadState()
	_, ghostVisible, err := rawIdx.GetPointerMeta(p.Scope.L4, p.PointerHash(), maxValid, aborted)
	require.NoError(t, err)
	require.False(t, ghostVisible, "aborted staged epoch > currentSpillEpoch must stay invisible after MaintainCold step 4")
}

// injectableColdIndex allows deterministic per-method fault injection in cold eviction tests.
type injectableColdIndex struct {
	ColdIndex
	mu              sync.Mutex
	failGetPtrMeta  int
	failGetPtrMetaE error
	failMarkPtrDel  int
	failMarkPtrDelE error
	failListPtr     int
	failListPtrE    error
	alwaysFailListE error
}

func (f *injectableColdIndex) GetPointerMeta(l4 [16]byte, ph coldqueue.PointerHash, maxValid uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	f.mu.Lock()
	if f.failGetPtrMeta > 0 {
		f.failGetPtrMeta--
		err := f.failGetPtrMetaE
		f.mu.Unlock()
		return ColdPointerMeta{}, false, err
	}
	f.mu.Unlock()
	return f.ColdIndex.GetPointerMeta(l4, ph, maxValid, aborted)
}

func (f *injectableColdIndex) MarkPointerMetaDeleted(ep uint64, refs []ColdPointerKeyRef, includeHash bool) error {
	f.mu.Lock()
	if f.failMarkPtrDel > 0 {
		f.failMarkPtrDel--
		err := f.failMarkPtrDelE
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()
	return f.ColdIndex.MarkPointerMetaDeleted(ep, refs, includeHash)
}

func (f *injectableColdIndex) ListPointerMetaByScope(opts ColdPointerListOptions, maxValid uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	f.mu.Lock()
	if f.alwaysFailListE != nil {
		err := f.alwaysFailListE
		f.mu.Unlock()
		return nil, false, err
	}
	if f.failListPtr > 0 {
		f.failListPtr--
		err := f.failListPtrE
		f.mu.Unlock()
		return nil, false, err
	}
	f.mu.Unlock()
	return f.ColdIndex.ListPointerMetaByScope(opts, maxValid, aborted)
}

func (f *injectableColdIndex) ListPointerMetaAll(opts ColdPointerListAllOptions, maxValid uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	f.mu.Lock()
	if f.alwaysFailListE != nil {
		err := f.alwaysFailListE
		f.mu.Unlock()
		return nil, false, err
	}
	if f.failListPtr > 0 {
		f.failListPtr--
		err := f.failListPtrE
		f.mu.Unlock()
		return nil, false, err
	}
	f.mu.Unlock()
	return f.ColdIndex.ListPointerMetaAll(opts, maxValid, aborted)
}

// Verifies that in a multi-claim replicated record, if an item moves from Hot
// HeadWindow to ColdIndex after an earlier OpClaim in the same record has
// already executed, apply resumes cleanly at the first unapplied OpClaim
// (leasing all 4 items without skipping or re-applying).
func TestColdPtrEvict_MultiClaimReplayResumesAfterConcurrentSpill(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9601))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/multi-claim-resume",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: peb,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 901)
	now := clk.NowMS()
	var resps [4]queue.EnqueueResp
	for i := range 4 {
		resps[i] = enqueueFutureJob(t, tbl, p, fmt.Sprintf("mc-%d", i), uint64(i+1), now+int64(i))
	}
	tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

	// Build a single 4-claim WAL record targeting c0..c3 (as replicated from a leader).
	muts := make([]Mutation, 4)
	for i := range 4 {
		muts[i] = Mutation{
			Op:             OpClaim,
			Pointer:        p,
			ItemIDHash:     resps[i].ItemIDHash,
			GroupID:        makeGroupIDWithTS(now+int64(i), uint64(i+1)),
			AtMS:           now + int64(i),
			EnqueueLSN:     resps[i].LSN,
			ExpectedMutLSN: resps[i].LSN,
			ItemID:         []byte(fmt.Sprintf("mc-%d", i)),
			Payload:        []byte("payload"),
			LeaseToken:     uint64(100 + i),
			LeaseExpiresAt: now + 30_000,
			NowMS:          now + 100,
			OwnerID:        [16]byte{7},
		}
	}

	// Simulate: preflight ran when all 4 were hot (empty coldCache with initial
	// spillSeq), OpClaim(0) runs, then an off-cmu spill moves c3 to ColdIndex
	// (bumping coldSpillSeq), then OpClaim(1..3) run!
	tbl.cmu.Lock()
	spillBefore := tbl.coldSpillSeq.Load()
	ownerBefore := tbl.ptrOwnerSeq.Load()
	emptyCache := applyColdCache{spillSeq: spillBefore, ownerSeq: ownerBefore}
	out, nextIdx, err := tbl.applyRecordLockedFrom(tbl.AppliedLSN()+1, muts[:1], 0, nil, true, nil, &emptyCache)
	require.NoError(t, err)
	require.Equal(t, 1, nextIdx)
	require.Len(t, out.claimed, 1)
	tbl.cmu.Unlock()

	// Spill c3 (the tail item) out of HeadWindow into ColdFIFO + ColdIndex!
	tbl.coldGateMu.Lock()
	st := tbl.stripeOf(p)
	st.mu.Lock()
	ps := st.ptrs[p]
	c3Hot, ok := ps.hw.DeleteByID(resps[3].ItemIDHash)
	require.True(t, ok)
	idB, ckB, plB, err := tbl.arena.ReadPackedItemCopy(c3Hot.ArenaHandle, c3Hot.EncodedLen)
	require.NoError(t, err)
	_ = tbl.arena.Free(c3Hot.ArenaHandle)
	tbl.hotItemCount.Add(-1)
	tbl.coldItemCount.Add(1)
	ps.coldCount++
	tbl.trackerMu.Lock()
	tbl.tracker.RemoveItem(resps[3].ItemIDHash)
	tbl.trackerMu.Unlock()
	st.mu.Unlock()

	ci3 := coldqueue.ColdItem{
		ItemIDHash:     resps[3].ItemIDHash,
		PointerHash:    p.PointerHash(),
		GroupID:        c3Hot.GroupID,
		AtMS:           c3Hot.AtMS,
		EnqueueLSN:     c3Hot.EnqueueLSN,
		LastMutLSN:     c3Hot.mutLSN(),
		ItemID:         idB,
		ConstraintKeys: ckB,
		Payload:        plB,
	}
	hints, err := cq.AppendFIFO(tbl.vshard, p.PointerHash(), coldqueue.LaneNormal, false, []coldqueue.ColdItem{ci3})
	require.NoError(t, err)
	require.NoError(t, peb.PutBatch(tbl.currentSpillEpoch.Load(), []ColdIndexEntry{{
		ItemIDHash:  ci3.ItemIDHash,
		GroupID:     ci3.GroupID,
		PointerHash: ci3.PointerHash,
		AtMS:        ci3.AtMS,
		EnqueueLSN:  ci3.EnqueueLSN,
		MutLSN:      ci3.LastMutLSN,
		ColdLoc:     hints[0],
		IsWheel:     false,
		ItemID:      ci3.ItemID,
	}}))
	tbl.coldItemBloom.Add(ci3.ItemIDHash)
	tbl.coldSpillSeq.Add(1)
	tbl.coldGateMu.Unlock()

	// Now continue applying muts[1:] using the stale pre-spill emptyCache:
	// preClaimHandles detects c3 was spilled before mutating c1..c2 and returns
	// (out, 1, errApplyColdCacheStale).
	claimLSN := tbl.AppliedLSN() + 1
	tbl.cmu.Lock()
	out, resumeIdx, err := tbl.applyRecordLockedFrom(claimLSN, muts, 1, out, true, nil, &emptyCache)
	tbl.cmu.Unlock()
	require.ErrorIs(t, err, errApplyColdCacheStale)
	require.Equal(t, 1, resumeIdx, "preClaimHandles must stop cleanly at startIdx=1 before mutating c1..c2")
	require.Len(t, out.claimed, 1, "claim 0 must be preserved without re-apply")

	// Also verify mid-loop applyClaimLocked at i==3 returns errApplyColdCacheStale
	// (not nil!) when c3 is already spilled after c1..c2 succeed in the same record:
	tbl.cmu.Lock()
	// Apply c1 and c2 cleanly (both still hot), then hit c3 directly with stale emptyCache.
	out, midIdx, err := tbl.applyRecordLockedFrom(claimLSN, muts[:3], 1, out, true, nil, &emptyCache)
	require.NoError(t, err)
	require.Equal(t, 3, midIdx)
	require.Len(t, out.claimed, 3)
	// Direct call to applyClaimLocked for muts[3] with stale emptyCache MUST
	// return errApplyColdCacheStale (previously i > 0 returned nil and skipped c3!).
	c3Err := tbl.applyClaimLocked(claimLSN, &muts[3], out, len(muts), 3, InvalidArenaHandle, 0, &emptyCache)
	tbl.cmu.Unlock()
	require.ErrorIs(t, c3Err, errApplyColdCacheStale, "unapplied claim #3 must return errApplyColdCacheStale, never silently skip")

	// Now resolve muts[3:] via coldGateMu + resolveApplyColdOffLock and finish at resumeIdx=3.
	tbl.cmu.Lock()
	needItems, needPayloads, needPtrs := tbl.collectApplyColdNeedsLocked(muts[3:])
	tbl.cmu.Unlock()
	require.Contains(t, needItems, resps[3].ItemIDHash)
	require.Contains(t, needPayloads, resps[3].ItemIDHash)

	resolved, err := tbl.resolveApplyColdOffLock(needItems, needPayloads, needPtrs)
	require.NoError(t, err)
	tbl.cmu.Lock()
	out, finalIdx, err := tbl.applyRecordLockedFrom(claimLSN, muts, 3, out, true, nil, &resolved)
	tbl.cmu.Unlock()
	require.NoError(t, err)
	require.Equal(t, 4, finalIdx)
	require.Len(t, out.claimed, 4)
	require.Equal(t, int64(4), tbl.Stats().InProgCount)
	for i := range 4 {
		_, leased := tbl.inProg.Get(resps[i].ItemIDHash)
		require.True(t, leased, "item %d must be leased", i)
	}
}

// Verifies that when Pebble fails to update/retire pointer metadata after
// ColdQueueStore already consumed skipped/trimmed wheel records (PromoteDue or
// MaintainCold), Table retains the removal delta, blocks checkpoint capture
// until drained, and applies it exactly once on retry.
func TestColdPtrEvict_WheelRemovalAccountingRetriedExactlyOnceOnPebbleFailure(t *testing.T) {
	for _, path := range []string{"PromoteDue", "MaintainCold"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 9, 7, 1, 0, 0, 0, time.UTC))

			coldFS := sim.NewSimFS(sim.NewRand(9610))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = cq.Close() }()

			peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/wheel-retry-" + path,
				FS:            vfs.NewMem(),
				Cache:         coldPtrTestCache(t, 4<<20),
				MemTableBytes: 2 << 20,
			})
			require.NoError(t, err)
			defer func() { _ = peb.Close() }()

			inj := &injectableColdIndex{ColdIndex: peb}
			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:    1,
				Log:       log,
				Clock:     clk,
				Cold:      cq,
				ColdIndex: inj,
				MaxKHot:   4,
				MinKHot:   2,
			})
			require.NoError(t, err)
			log.BindTable(tbl)
			defer func() { _ = tbl.Close() }()

			p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 910)
			dueAt := clk.NowMS() + 2*time.Minute.Milliseconds()
			enqueueFutureJob(t, tbl, p, "w-drop", 1, dueAt)

			_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
			require.NoError(t, err)
			require.True(t, wrote)
			require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load())
			require.Equal(t, int64(1), tbl.Stats().ColdItemCount)

			// BulkCancel masks the evicted wheel item without dropping wheel records yet.
			require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: p.Scope.L4,
				StartMS:    dueAt - 10_000,
				EndMS:      dueAt + 10_000,
			}))
			clk.Advance(3 * time.Minute)

			// Inject persistent MarkPointerMetaDeleted failure while wheel consumes the item!
			inj.mu.Lock()
			inj.failMarkPtrDel = 2 // fail both the initial removal and the subsequent checkpoint attempt
			inj.failMarkPtrDelE = ErrColdIndexDraining
			inj.mu.Unlock()

			if path == "PromoteDue" {
				_, err = tbl.PromoteDue(ctx, clk.NowMS())
				require.NoError(t, err) // wheel itself succeeded; delta is retained for retry
			} else {
				_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
				require.ErrorIs(t, err, ErrColdIndexDraining)
			}
			require.Equal(t, int64(1), tbl.pendingWheelDecCount.Load(), "failed wheel removal delta must be retained")
			require.Equal(t, int64(1), tbl.Stats().ColdItemCount)

			// Checkpoint MUST refuse to commit while pending wheel removal delta cannot drain.
			_, wrote, cpErr := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
			require.ErrorIs(t, cpErr, ErrColdIndexDraining)
			require.False(t, wrote)

			// Once Pebble recovers, retry drains the delta exactly once and checkpoint succeeds cleanly!
			_, wrote, cpErr = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
			require.NoError(t, cpErr)
			require.True(t, wrote)
			require.Equal(t, int64(0), tbl.pendingWheelDecCount.Load())
			require.Equal(t, int64(0), tbl.Stats().ColdItemCount)
			require.Equal(t, int64(0), tbl.Stats().BacklogSize)
			require.Equal(t, int64(0), tbl.coldEvictedPtrCount.Load())
		})
	}
}

// Verifies that restoring a slim v2 0x13 checkpoint with evicted pointers
// rejects an empty or mismatched Aux ColdIndex even if stamped with the same
// CommittedEpoch, and accepts only a matching durable Aux cut with live 'p' records.
func TestColdPtrEvict_SlimCheckpointRestoreRejectsEmptyOrMismatchedAuxIndex(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 7, 2, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9620))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	goodIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/good-aux",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = goodIdx.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: goodIdx,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 920)
	dueAt := clk.NowMS() + 2*time.Minute.Milliseconds()
	enqueueFutureJob(t, tbl, p, "aux-bound-item", 1, dueAt)

	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load())
	cutEpoch := tbl.committedSpillEpoch.Load()

	tryRestoreWith := func(idx ColdIndex) (*Table, error) {
		l := NewLocalLog()
		ft, nErr := NewTable(TableOptions{
			VShard:           1,
			LeaseTokenPrefix: tbl.leaseTokenPrefix,
			Log:              l,
			Clock:            clk,
			Cold:             cq,
			ColdIndex:        idx,
		})
		require.NoError(t, nErr)
		l.BindTable(ft)
		return ft, ft.RestoreFromCheckpoint(ckpt)
	}

	// (a) Empty Aux index stamped with the same CommittedEpoch (no cut binding).
	emptyStamped, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/empty-stamped",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = emptyStamped.Close() }()
	require.NoError(t, emptyStamped.RecordCommittedEpoch(cutEpoch))
	require.NoError(t, emptyStamped.Flush(ctx))
	ftA, err := tryRestoreWith(emptyStamped)
	_ = ftA.Close()
	require.ErrorIs(t, err, errBadCheckpoint, "empty Aux index with only CommittedEpoch must be rejected")

	// (b) Empty Aux index with forged matching binding but ZERO live 'p' records.
	emptyBound, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/empty-bound",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = emptyBound.Close() }()
	require.NoError(t, emptyBound.RecordCheckpointCut(ColdCheckpointCutBinding{
		CutEpoch:          cutEpoch,
		CheckpointLSN:     ckpt.CheckpointLSN,
		EvictedPtrCount:   1,
		EvictedItemCount:  1,
		EvictedWheelCount: 1,
	}))
	require.NoError(t, emptyBound.Flush(ctx))
	ftB, err := tryRestoreWith(emptyBound)
	_ = ftB.Close()
	require.ErrorIs(t, err, errBadCheckpoint, "empty Aux index with zero live 'p' records must be rejected")

	// (c) Aux index with mismatched CheckpointLSN binding.
	mismatchBound := NewMemColdIndex()
	defer func() { _ = mismatchBound.Close() }()
	require.NoError(t, mismatchBound.RecordCheckpointCut(ColdCheckpointCutBinding{
		CutEpoch:          cutEpoch,
		CheckpointLSN:     ckpt.CheckpointLSN + 99,
		EvictedPtrCount:   1,
		EvictedItemCount:  1,
		EvictedWheelCount: 1,
	}))
	ftC, err := tryRestoreWith(mismatchBound)
	_ = ftC.Close()
	require.ErrorIs(t, err, errBadCheckpoint, "mismatched cut binding LSN must be rejected")

	// (d) Real matching Aux index succeeds and promotes the live wheel item cleanly!
	ftGood, err := tryRestoreWith(goodIdx)
	require.NoError(t, err)
	defer func() { _ = ftGood.Close() }()
	clk.Advance(3 * time.Minute)
	promoted, err := ftGood.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 1, promoted)
	require.Equal(t, int64(1), ftGood.Stats().HotItemCount)
}

// Verifies that ListPointersErr / ScopeStatsErr surface ErrColdIndexDraining
// instead of silently returning empty/partial results, retry transient drains
// cleanly, and route transient PromoteDue pointer lookup errors through
// LastColdIdxError without latching LastColdFatalError.
func TestColdPtrEvict_PointerReadsAndTransientLookupErrorRouting(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9630))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/reads-and-fatal",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()

	inj := &injectableColdIndex{ColdIndex: peb}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: inj,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	p := makeTestPointerKey(1, 2, 3, 4, 1, 1, 930)
	dueAt := clk.NowMS() + 2*time.Minute.Milliseconds()
	enqueueFutureJob(t, tbl, p, "drain-item", 1, dueAt)

	_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load())

	// Persistent ErrColdIndexDraining MUST be surfaced by ListPointersErr & ScopeStatsErr.
	inj.mu.Lock()
	inj.alwaysFailListE = ErrColdIndexDraining
	inj.mu.Unlock()

	_, err = tbl.ListPointersErr(p.Scope, queue.ScopeLevelL4)
	require.ErrorIs(t, err, ErrColdIndexDraining)
	_, err = tbl.ListPointersErr(queue.ScopePath{}, 0)
	require.ErrorIs(t, err, ErrColdIndexDraining)
	_, err = tbl.ScopeStatsErr(p.Scope, queue.ScopeLevelL4)
	require.ErrorIs(t, err, ErrColdIndexDraining)
	_, err = tbl.ScopeStatsErr(queue.ScopePath{L1: p.Scope.L1}, queue.ScopeLevelL1)
	require.ErrorIs(t, err, ErrColdIndexDraining)

	// Transient drain (2 failures then recovery) retries automatically and returns complete results.
	inj.mu.Lock()
	inj.alwaysFailListE = nil
	inj.failListPtr = 2
	inj.failListPtrE = ErrColdIndexDraining
	inj.mu.Unlock()

	ptrs, err := tbl.ListPointersErr(p.Scope, queue.ScopeLevelL4)
	require.NoError(t, err)
	require.Len(t, ptrs, 1)
	require.Equal(t, p, ptrs[0].Pointer)

	inj.mu.Lock()
	inj.failListPtr = 2
	inj.failListPtrE = ErrColdIndexDraining
	inj.mu.Unlock()

	ss, err := tbl.ScopeStatsErr(p.Scope, queue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(1), ss.PointerCount)
	require.Equal(t, int64(1), ss.ColdCount)

	// Transient ErrColdIndexDraining during PromoteDue hydration MUST NOT latch LastColdFatalError!
	clk.Advance(3 * time.Minute)
	inj.mu.Lock()
	inj.failGetPtrMeta = 1
	inj.failGetPtrMetaE = ErrColdIndexDraining
	inj.mu.Unlock()

	_, err = tbl.PromoteDue(ctx, clk.NowMS())
	require.ErrorIs(t, err, ErrColdIndexDraining)
	require.NoError(t, tbl.LastColdFatalError(), "transient ColdIndex lookup error must NOT latch LastColdFatalError")
	require.NoError(t, tbl.LastColdIdxFatalError(), "transient ColdIndex lookup error must NOT latch LastColdIdxFatalError")
	require.ErrorIs(t, tbl.LastColdIdxError(), ErrColdIndexDraining)

	// Retry PromoteDue succeeds cleanly and LastColdFatalError remains nil!
	promoted, err := tbl.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 1, promoted)
	require.NoError(t, tbl.LastColdFatalError())
	require.Equal(t, int64(1), tbl.Stats().HotItemCount)
}

// ListPointerMetaAll differential pagination + scope-filter test across Pebble & Mem.
func TestColdPtrEvict_ListPointerMetaAll_Differential(t *testing.T) {
	sharedCache := pebble.NewCache(8 << 20)
	defer sharedCache.Unref()

	for _, b := range coldIndexBackends(sharedCache) {
		t.Run(b.name, func(t *testing.T) {
			idx := b.open(t)
			// 6 pointers across 3 different L4s and 2 L3s (1 deleted, 1 at future epoch).
			p1 := makeTestPointerKey(1, 1, 10, 100, 1, 1, 1)
			p2 := makeTestPointerKey(1, 1, 10, 100, 1, 1, 2)
			p3 := makeTestPointerKey(1, 1, 10, 200, 1, 1, 3)
			p4 := makeTestPointerKey(1, 1, 20, 300, 1, 1, 4)
			pDel := makeTestPointerKey(1, 1, 10, 200, 1, 1, 5)
			pFut := makeTestPointerKey(1, 1, 10, 300, 1, 1, 6)

			require.NoError(t, idx.PutPointerMeta(1, []ColdPointerMeta{
				{Pointer: p1, ColdCount: 1, ColdWheelCount: 1},
				{Pointer: p2, ColdCount: 2, ColdWheelCount: 2},
				{Pointer: p3, ColdCount: 3, ColdWheelCount: 3},
				{Pointer: p4, ColdCount: 4, ColdWheelCount: 4},
				{Pointer: pDel, ColdCount: 5, ColdWheelCount: 5},
			}))
			require.NoError(t, idx.MarkPointerMetaDeleted(2, []ColdPointerKeyRef{ColdPointerKeyRefOf(pDel)}, false))
			require.NoError(t, idx.PutPointerMeta(5, []ColdPointerMeta{{Pointer: pFut, ColdCount: 6, ColdWheelCount: 6}}))

			// Paginate all live pointers at maxValid=2 with Limit=2.
			var got []ColdPointerMeta
			var curL4 [16]byte
			var curH coldqueue.PointerHash
			hasCur := false
			for {
				page, hasMore, err := idx.ListPointerMetaAll(ColdPointerListAllOptions{
					HasCursor:              hasCur,
					CursorAfterScopeL4:     curL4,
					CursorAfterPointerHash: curH,
					Limit:                  2,
				}, 2, nil)
				require.NoError(t, err)
				got = append(got, page...)
				if !hasMore {
					break
				}
				last := page[len(page)-1]
				curL4 = last.Pointer.Scope.L4
				curH = last.PointerHash
				hasCur = true
			}
			require.Len(t, got, 4)
			gotSet := map[queue.PointerKey]int64{}
			for _, m := range got {
				gotSet[m.Pointer] = m.ColdCount
			}
			require.Equal(t, map[queue.PointerKey]int64{p1: 1, p2: 2, p3: 3, p4: 4}, gotSet)

			// L3 filter (L3=10) returns exactly p1, p2, p3 (omitting p4, pDel, pFut).
			gotL3, moreL3, err := idx.ListPointerMetaAll(ColdPointerListAllOptions{
				Limit:       10,
				ScopeFilter: queue.ScopePath{L1: p1.Scope.L1, L2: p1.Scope.L2, L3: p1.Scope.L3},
				ScopeLevel:  queue.ScopeLevelL3,
			}, 2, nil)
			require.NoError(t, err)
			require.False(t, moreL3)
			require.Len(t, gotL3, 3)

			// Invalid args rejected.
			_, _, err = idx.ListPointerMetaAll(ColdPointerListAllOptions{Limit: 0}, 2, nil)
			require.ErrorIs(t, err, ErrColdIndexInvalidArg)
		})
	}
}

// BenchmarkColdPtrEvict_ColdWheelPartitions compares DRAM pointer count and
// 0x13 checkpoint payload size for 8,192 Cold-Wheel-only partitions with
// cold pointer eviction disabled vs enabled.
func BenchmarkColdPtrEvict_ColdWheelPartitions(b *testing.B) {
	ctx := context.Background()
	const numPtrs = 8192

	for _, evictOn := range []bool{false, true} {
		name := "Before_EvictionOFF"
		if evictOn {
			name = "After_EvictionON"
		}
		b.Run(name, func(b *testing.B) {
			var totalCkptBytes int64
			var totalDRAMPtrs int64
			for iter := 0; iter < b.N; iter++ {
				b.StopTimer()
				clk := sim.NewSimClock(time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC))
				walFS := sim.NewSimFS(sim.NewRand(uint64(9600 + iter)))
				coldFS := sim.NewSimFS(sim.NewRand(uint64(9700 + iter)))
				coldFS.SetRequireAlignedIO(coldqueue.PageSize)
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				if err != nil {
					b.Fatalf("wal.Open: %v", err)
				}
				cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
				if err != nil {
					b.Fatalf("coldqueue.Open: %v", err)
				}
				cIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/bench-evict",
					FS:            vfs.NewMem(),
					Cache:         pebble.NewCache(16 << 20),
					MemTableBytes: 4 << 20,
				})
				if err != nil {
					b.Fatalf("OpenPebbleColdIndex: %v", err)
				}
				sh, err := OpenShard(ctx, ShardOptions{
					ShardID:     1,
					VShard:      1,
					WAL:         w,
					Cold:        cq,
					ColdIndex:   cIdx,
					Clock:       clk,
					AutoPersist: true,
					MaxKHot:     4,
					MinKHot:     2,
				})
				if err != nil {
					b.Fatalf("OpenShard: %v", err)
				}
				tbl := sh.Table()
				tbl.coldPtrEvictionEnabled = evictOn

				farAt := clk.NowMS() + time.Hour.Milliseconds()
				for i := range numPtrs {
					p := makeTestPointerKey(1, 2, 3, uint64(i/16+1), 1, 1, uint64(i+1))
					if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: p,
						ItemID:  []byte(fmt.Sprintf("bw-%d", i)),
						GroupID: makeGroupIDWithTS(farAt, uint64(i+1)),
						AtMS:    farAt,
						Payload: []byte("payload"),
					}); err != nil {
						b.Fatalf("Enqueue: %v", err)
					}
				}

				b.StartTimer()
				ckpt, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
				if err != nil {
					b.Fatalf("SpillAndCheckpoint: %v", err)
				}
				b.StopTimer()

				totalCkptBytes += int64(len(ckpt.Payload))
				var dramPtrs int64
				for i := range tbl.stripes {
					tbl.stripes[i].mu.Lock()
					dramPtrs += int64(len(tbl.stripes[i].ptrs))
					tbl.stripes[i].mu.Unlock()
				}
				totalDRAMPtrs += dramPtrs

				_ = sh.Close()
				_ = cIdx.Close()
				_ = cq.Close()
				_ = w.Close()
			}
			if b.N > 0 {
				b.ReportMetric(float64(totalCkptBytes)/float64(b.N), "ckpt-B")
				b.ReportMetric(float64(totalDRAMPtrs)/float64(b.N), "dram-ptrs")
			}
		})
	}
}
