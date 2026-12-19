package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// 1. [N1 — Queue side] Follower full overlay advances commit & drains cleanly
// ============================================================================

func TestFollowerFullOverlayAdvancesCommitAndDrains(t *testing.T) {
	ctx := context.Background()

	makeRec := func(shardID uint32, term, lsn, prevHash uint64, ptr queue.PointerKey, gid [16]byte, nowMS int64, payloadBytes []byte) wal.Record {
		id := []byte(fmt.Sprintf("n1-item-%d", lsn))
		p := AppendMutations(nil, []Mutation{{
			Op:         OpEnqueue,
			Pointer:    ptr,
			GroupID:    gid,
			ItemIDHash: queue.HashItemID(id),
			ItemID:     id,
			AtMS:       nowMS + int64(lsn),
			NowMS:      nowMS,
			Payload:    payloadBytes,
		}})
		return wal.Record{
			Type:       DefaultQueueRecordType,
			ShardID:    shardID,
			Term:       term,
			LSN:        lsn,
			Payload:    p,
			PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, DefaultQueueRecordType, p),
		}
	}

	t.Run("overlay_full_uncommitted_learns_commit_and_drains", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(3101)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		var pressureCalls atomic.Int32
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:           31,
			VShard:            31,
			WAL:               w,
			Clock:             clk,
			RecordType:        DefaultQueueRecordType,
			Term:              1,
			DeferApply:        true,
			CommitTracking:    true,
			OverlayBytes:      4 << 10,
			OnOverlayPressure: func() { pressureCalls.Add(1) },
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		ptr := makePtr(31, 1, 1)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		body := make([]byte, 512)

		// Fill follower overlay to 100% with uncommitted records (leaderCommittedLSN = 0).
		var lastAdmitted uint64
		var prevHash uint64
		for lsn := uint64(1); lsn <= 64; lsn++ {
			rec := makeRec(31, 1, lsn, prevHash, ptr, gid, clk.NowMS(), body)
			err := sh.ApplyReplicatedWithCommit([]wal.Record{rec}, 0)
			if errors.Is(err, queue.ErrOverlayFull) {
				break
			}
			if err != nil {
				t.Fatalf("ApplyReplicatedWithCommit(%d, 0): %v", lsn, err)
			}
			lastAdmitted = lsn
			prevHash = rec.PrefixHash
		}
		if lastAdmitted == 0 {
			t.Fatal("expected at least 1 record admitted before overlay filled")
		}
		if sh.CommittedLSN() != 0 {
			t.Fatalf("CommittedLSN = %d, want 0 before commit advance", sh.CommittedLSN())
		}
		if sh.AppliedLSN() != 0 {
			t.Fatalf("AppliedLSN = %d, want 0 before commit advance", sh.AppliedLSN())
		}

		// Now send the next batch carrying leaderCommittedLSN = lastAdmitted.
		// Store MUST return ErrOverlayFull (NACKing the new batch pre-WAL)
		// WITHOUT advancing CommittedLSN (prefix verification belongs to Follower).
		nextLSN := lastAdmitted + 1
		nextRec := makeRec(31, 1, nextLSN, prevHash, ptr, gid, clk.NowMS(), body)
		err = sh.ApplyReplicatedWithCommit([]wal.Record{nextRec}, lastAdmitted)
		if !errors.Is(err, queue.ErrOverlayFull) {
			t.Fatalf("ApplyReplicatedWithCommit(%d, commit=%d) = %v, want ErrOverlayFull", nextLSN, lastAdmitted, err)
		}
		if got := sh.CommittedLSN(); got != 0 {
			t.Fatalf("CommittedLSN = %d, want 0 after pre-WAL ErrOverlayFull (store must not commit unverified prefix)", got)
		}
		if got := sh.DurableLSN(); got != lastAdmitted {
			t.Fatalf("DurableLSN = %d, want %d (rejected batch must not advance WAL)", got, lastAdmitted)
		}
		if pressureCalls.Load() == 0 {
			t.Fatal("expected OnOverlayPressure callback on ErrOverlayFull")
		}

		// Deliver the Follower-verified commit watermark via ApplyReplicatedWithCommit(nil, lastAdmitted).
		if err := sh.ApplyReplicatedWithCommit(nil, lastAdmitted); err != nil {
			t.Fatalf("ApplyReplicatedWithCommit(nil, %d): %v", lastAdmitted, err)
		}
		if got := sh.CommittedLSN(); got != lastAdmitted {
			t.Fatalf("CommittedLSN = %d, want %d after verified commit advance", got, lastAdmitted)
		}

		// Overlay must drain (either synchronously in best-effort Apply or via applier).
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if sh.AppliedLSN() == lastAdmitted && sh.Table().OverlayBytes() == 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if sh.AppliedLSN() != lastAdmitted || sh.Table().OverlayBytes() != 0 {
			t.Fatalf("overlay failed to drain: applied=%d overlayBytes=%d want applied=%d overlayBytes=0",
				sh.AppliedLSN(), sh.Table().OverlayBytes(), lastAdmitted)
		}

		// Retried batch MUST now be accepted cleanly!
		if err := sh.ApplyReplicatedWithCommit([]wal.Record{nextRec}, nextLSN); err != nil {
			t.Fatalf("retry ApplyReplicatedWithCommit(%d, commit=%d): %v", nextLSN, nextLSN, err)
		}
		if err := sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated: %v", err)
		}
		if sh.CommittedLSN() != nextLSN || sh.AppliedLSN() != nextLSN {
			t.Fatalf("after retry: committed=%d applied=%d, want %d", sh.CommittedLSN(), sh.AppliedLSN(), nextLSN)
		}
		if got := sh.Table().Stats().BacklogSize; got != int64(nextLSN) {
			t.Fatalf("BacklogSize = %d, want %d", got, nextLSN)
		}
	})

	t.Run("overlay_full_plus_arena_full_drains_via_applier", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(3102)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		cold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3103)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:        32,
			VShard:         32,
			WAL:            w,
			Cold:           cold,
			Clock:          clk,
			RecordType:     DefaultQueueRecordType,
			Term:           1,
			DeferApply:     true,
			CommitTracking: true,
			OverlayBytes:   6 << 10,
			ArenaMaxBytes:  8 << 10, // 2 x 4KiB chunks -> forces ErrArenaFull + applier spill
			MaxKHot:        1,
			MinKHot:        1,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		ptr := makePtr(32, 1, 1)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		// Each ~1.2 KiB payload so 5+ items exceed 8 KiB arena AND fill 6 KiB overlay.
		body := make([]byte, 1200)

		var lastAdmitted uint64
		var prevHash uint64
		for lsn := uint64(1); lsn <= 64; lsn++ {
			rec := makeRec(32, 1, lsn, prevHash, ptr, gid, clk.NowMS(), body)
			err := sh.ApplyReplicatedWithCommit([]wal.Record{rec}, 0)
			if errors.Is(err, queue.ErrOverlayFull) {
				break
			}
			if err != nil {
				t.Fatalf("ApplyReplicatedWithCommit(%d, 0): %v", lsn, err)
			}
			lastAdmitted = lsn
			prevHash = rec.PrefixHash
		}
		if lastAdmitted < 2 {
			t.Fatalf("expected >= 2 records admitted, got %d", lastAdmitted)
		}

		nextLSN := lastAdmitted + 1
		nextRec := makeRec(32, 1, nextLSN, prevHash, ptr, gid, clk.NowMS(), body)
		err = sh.ApplyReplicatedWithCommit([]wal.Record{nextRec}, lastAdmitted)
		if !errors.Is(err, queue.ErrOverlayFull) {
			t.Fatalf("ApplyReplicatedWithCommit(%d, commit=%d) = %v, want ErrOverlayFull", nextLSN, lastAdmitted, err)
		}
		if got := sh.CommittedLSN(); got != 0 {
			t.Fatalf("CommittedLSN = %d, want 0 after pre-WAL ErrOverlayFull", got)
		}
		if err := sh.ApplyReplicatedWithCommit(nil, lastAdmitted); err != nil {
			t.Fatalf("ApplyReplicatedWithCommit(nil, %d): %v", lastAdmitted, err)
		}
		if got := sh.CommittedLSN(); got != lastAdmitted {
			t.Fatalf("CommittedLSN = %d, want %d after verified commit advance", got, lastAdmitted)
		}

		// Background applier must persist commit, spill cold headroom, and drain overlay.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if sh.AppliedLSN() == lastAdmitted && sh.Table().OverlayBytes() == 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if sh.AppliedLSN() != lastAdmitted || sh.Table().OverlayBytes() != 0 {
			t.Fatalf("applier failed to drain under arena+overlay pressure: applied=%d overlayBytes=%d unhealthy=%v",
				sh.AppliedLSN(), sh.Table().OverlayBytes(), sh.UnhealthyError())
		}

		if err := sh.ApplyReplicatedWithCommit([]wal.Record{nextRec}, nextLSN); err != nil {
			t.Fatalf("retry ApplyReplicatedWithCommit(%d, commit=%d): %v", nextLSN, nextLSN, err)
		}
		if err := sh.FlushPendingReplicated(); err != nil {
			t.Fatalf("FlushPendingReplicated: %v", err)
		}
		if sh.AppliedLSN() != nextLSN {
			t.Fatalf("AppliedLSN = %d, want %d", sh.AppliedLSN(), nextLSN)
		}
	})
}

// ============================================================================
// 2. [N3(b)] Table.ItemsByGroup never under-counts during cold refill / inTransitCold
// ============================================================================

func TestItemsByGroupIncludesInTransitColdDuringRefill(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(3201)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	cold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3202)), Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     33,
		VShard:      33,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		RecordType:  DefaultQueueRecordType,
		Term:        1,
		AutoPersist: true,
		MaxKHot:     1,
		MinKHot:     1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	tbl := sh.Table()
	ptr := makePtr(33, 1, 1)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 42)
	const totalItems = 8

	// Enqueue 8 items in one group and spill 7 of them to cold (1 hot + 7 cold = 8).
	for i := 0; i < totalItems; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("n3b-item-%02d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte("payload"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if err := tbl.spillPointerUpTo(ptr, 1, tbl.AppliedLSN()); err != nil {
		t.Fatalf("spillPointerUpTo: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount < 7 || st.BacklogSize != totalItems {
		t.Fatalf("expected cold items before test, got %+v", st)
	}

	// keep items in inTransitCold mid-refill using the deterministic
	// queue.pop.after_detach hook and assert ItemsByGroup sees ALL 8 items!
	enteredYield := make(chan struct{})
	releaseYield := make(chan struct{})
	var hooked atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.pop.after_detach" && hooked.CompareAndSwap(false, true) {
			close(enteredYield)
			<-releaseYield
		}
	})
	defer sim.SetPointHook(nil)

	refillErrCh := make(chan error, 1)
	go func() {
		refillErrCh <- tbl.refillPointerFromCold(ctx, ptr, 8, 6)
	}()

	<-enteredYield
	// While 6 items sit in inTransitCold (already popped from cold & retired from
	// coldIdx, not yet inserted into HeadWindow), ItemsByGroup MUST still return all 8!
	tbl.trackerMu.Lock()
	inTransitLen := len(tbl.inTransitCold)
	tbl.trackerMu.Unlock()
	if inTransitLen == 0 {
		close(releaseYield)
		t.Fatal("expected non-empty inTransitCold at queue.pop.after_detach")
	}
	resp, err := tbl.ItemsByGroup(ctx, gid)
	if err != nil {
		close(releaseYield)
		t.Fatalf("ItemsByGroup mid-refill: %v", err)
	}
	if len(resp.Items) != totalItems {
		close(releaseYield)
		t.Fatalf("ItemsByGroup mid-refill returned %d items (inTransit=%d), want %d", len(resp.Items), inTransitLen, totalItems)
	}

	close(releaseYield)
	if err := <-refillErrCh; err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	sim.SetPointHook(nil)

	// high-concurrency spill <-> refill loop while 4 reader goroutines
	// hammer ItemsByGroup; NEVER allowed to observe fewer than 8 items!
	var underCount atomic.Int64
	var minObserved atomic.Int64
	minObserved.Store(totalItems)
	stop := make(chan struct{})
	var wg sync.WaitGroup

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					res, gErr := tbl.ItemsByGroup(ctx, gid)
					if gErr != nil {
						t.Errorf("ItemsByGroup: %v", gErr)
						return
					}
					n := int64(len(res.Items))
					if n < totalItems {
						underCount.Add(1)
						for {
							cur := minObserved.Load()
							if n >= cur || minObserved.CompareAndSwap(cur, n) {
								break
							}
						}
					}
				}
			}
		}()
	}

	for round := 0; round < 60; round++ {
		if err := tbl.spillPointerUpTo(ptr, 1, tbl.AppliedLSN()); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d spillPointerUpTo: %v", round, err)
		}
		if err := tbl.refillPointerFromCold(ctx, ptr, 8, 7); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("round %d refillPointerFromCold: %v", round, err)
		}
	}
	close(stop)
	wg.Wait()

	if uc := underCount.Load(); uc > 0 {
		t.Fatalf("ItemsByGroup under-counted %d times during concurrent refill/spill (minObserved=%d, want %d)",
			uc, minObserved.Load(), totalItems)
	}
}

// ============================================================================
// 3. [N4] Zero false ErrNotFound in GetItemByReq / InspectItemByReq under Requeue
// ============================================================================

func TestGetAndInspectItemZeroFalseNotFoundDuringRequeue(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptrA := makePtr(34, 1, 1)
	ptrB := makePtr(34, 1, 2)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	enq, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("n4-live-item"),
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("n4-payload"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	key := enq.ItemIDHash

	const targetReads = 50_000
	var totalReads atomic.Int64
	var falseNotFoundGet atomic.Int64
	var falseNotFoundInspect atomic.Int64
	var otherErrs atomic.Int64
	done := make(chan struct{})
	var writerWG sync.WaitGroup
	var readerWG sync.WaitGroup

	// Writer continuously runs ClaimBatch -> Requeue (alternating same pointer
	// and cross-pointer NewPointer moves so ptrReg prune + tracker update windows
	// are both hammered!).
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		curPtr := ptrA
		iter := 0
		for {
			select {
			case <-done:
				return
			default:
			}
			clm, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    curPtr,
				MaxItems:   1,
				ClientID:   "w-n4",
				LeaseTTLMS: 30_000,
			})
			if cErr != nil {
				otherErrs.Add(1)
				return
			}
			if len(clm.Items) == 0 {
				continue
			}
			it := clm.Items[0]
			req := queue.RequeueReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				NewAtMS:    now,
			}
			// Every 3rd requeue moves the item between ptrA and ptrB (pruning old ptr).
			if iter%3 == 2 {
				nextPtr := ptrB
				if curPtr == ptrB {
					nextPtr = ptrA
				}
				req.NewPointer = &nextPtr
				curPtr = nextPtr
			}
			if rErr := tbl.Requeue(ctx, req); rErr != nil {
				otherErrs.Add(1)
				return
			}
			iter++
		}
	}()

	// 4 readers hammer GetItemByReq + InspectItemByReq until 50K+ reads complete.
	for r := 0; r < 4; r++ {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			for {
				n := totalReads.Add(1)
				if n > targetReads {
					return
				}
				if _, gErr := tbl.GetItemByReq(ctx, queue.GetItemReq{ItemIDHash: key}); gErr != nil {
					if errors.Is(gErr, queue.ErrNotFound) {
						falseNotFoundGet.Add(1)
					} else {
						otherErrs.Add(1)
					}
				}
				if _, iErr := tbl.InspectItemByReq(ctx, queue.InspectItemReq{ItemIDHash: key}); iErr != nil {
					if errors.Is(iErr, queue.ErrNotFound) {
						falseNotFoundInspect.Add(1)
					} else {
						otherErrs.Add(1)
					}
				}
			}
		}(r)
	}

	readerWG.Wait()
	close(done)
	writerWG.Wait()

	if falseNotFoundGet.Load() > 0 || falseNotFoundInspect.Load() > 0 || otherErrs.Load() > 0 {
		t.Fatalf("concurrent Claim/Requeue read race: getNotFound=%d inspectNotFound=%d otherErrs=%d (reads=%d)",
			falseNotFoundGet.Load(), falseNotFoundInspect.Load(), otherErrs.Load(), totalReads.Load())
	}
}

// ============================================================================
// 4. [Major] Table.UnparkExpired chunking across multiple WAL records
// ============================================================================

func TestUnparkExpiredChunking(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	const totalParked = 5000
	now := clk.NowMS()
	wakeAt := now + 1000

	// Park 5,000 distinct pointers via ParkBucket.
	for i := 0; i < totalParked; i++ {
		ptr := makePtr(35, uint64(i/1000+1), uint64(i+1))
		if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: wakeAt,
		}); err != nil {
			t.Fatalf("ParkBucket %d: %v", i, err)
		}
	}
	if got := tbl.Stats().ParkedPointerCount; got != totalParked {
		t.Fatalf("ParkedPointerCount = %d, want %d", got, totalParked)
	}

	clk.Advance(2 * time.Second)
	lsnBefore := log.LastLSN()

	n, err := tbl.UnparkExpired(ctx, clk.NowMS())
	if err != nil {
		t.Fatalf("UnparkExpired: %v", err)
	}
	if n != totalParked {
		t.Fatalf("UnparkExpired count = %d, want %d", n, totalParked)
	}

	wantBatches := uint64((totalParked + maxUnparkExpiredBatch - 1) / maxUnparkExpiredBatch)
	gotBatches := log.LastLSN() - lsnBefore
	if gotBatches != wantBatches {
		t.Fatalf("UnparkExpired staged %d WAL records, want %d chunked records (maxBatch=%d)",
			gotBatches, wantBatches, maxUnparkExpiredBatch)
	}
	if got := tbl.Stats().ParkedPointerCount; got != 0 {
		t.Fatalf("ParkedPointerCount after UnparkExpired = %d, want 0", got)
	}
	if rem := tbl.CollectExpiredParks(clk.NowMS()); len(rem) != 0 {
		t.Fatalf("CollectExpiredParks after UnparkExpired = %d, want 0", len(rem))
	}
}

// ============================================================================
// 5. [Major] Separate fatal cold I/O errors from optional maintenance cold errors
// ============================================================================

type maintFaultColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	trimHeadErr  atomic.Pointer[error]
	trimWheelErr atomic.Pointer[error]
	defragErr    atomic.Pointer[error]
	popErr       atomic.Pointer[error]
}

func (m *maintFaultColdStore) TrimDeadHead(
	ctx context.Context,
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	maxItems int,
	isDead coldqueue.ItemTombstoneCheck,
) (coldqueue.TrimStats, error) {
	if p := m.trimHeadErr.Load(); p != nil && *p != nil {
		return coldqueue.TrimStats{}, *p
	}
	return m.ODirectFIFOWheelStore.TrimDeadHead(ctx, vshard, ptr, lane, maxItems, isDead)
}

func (m *maintFaultColdStore) TrimDeadWheel(
	ctx context.Context,
	vshard coldqueue.VShardID,
	nowSec int64,
	budget coldqueue.CascadeBudget,
	isDead coldqueue.ItemTombstoneCheck,
) (coldqueue.TrimWheelStats, error) {
	if p := m.trimWheelErr.Load(); p != nil && *p != nil {
		return coldqueue.TrimWheelStats{}, *p
	}
	return m.ODirectFIFOWheelStore.TrimDeadWheel(ctx, vshard, nowSec, budget, isDead)
}

func (m *maintFaultColdStore) DefragStepItems(
	ctx context.Context,
	opts coldqueue.DefragOptions,
	isDead coldqueue.ItemTombstoneCheck,
) (coldqueue.DefragStats, error) {
	if p := m.defragErr.Load(); p != nil && *p != nil {
		return coldqueue.DefragStats{}, *p
	}
	return m.ODirectFIFOWheelStore.DefragStepItems(ctx, opts, isDead)
}

func (m *maintFaultColdStore) PopFIFO(
	ctx context.Context,
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	maxItems int,
	maxBytes int64,
	isDead coldqueue.ItemTombstoneCheck,
	dst *[]coldqueue.ColdItem,
) (coldqueue.PopStats, error) {
	if p := m.popErr.Load(); p != nil && *p != nil {
		return coldqueue.PopStats{}, *p
	}
	return m.ODirectFIFOWheelStore.PopFIFO(ctx, vshard, ptr, lane, maxItems, maxBytes, isDead, dst)
}

func TestColdMaintErrorsSeparatedFromFatalUnhealthy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(3501)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	baseCold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3502)), Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	mc := &maintFaultColdStore{ODirectFIFOWheelStore: baseCold}

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     36,
		VShard:      36,
		WAL:         w,
		Cold:        mc,
		Clock:       clk,
		RecordType:  DefaultQueueRecordType,
		Term:        1,
		AutoPersist: true,
		MaxKHot:     1,
		MinKHot:     1,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	tbl := sh.Table()
	ptr := makePtr(36, 1, 1)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	var coldID queue.ItemKey
	for i := 0; i < 4; i++ {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("maint-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte("p"),
		})
		if err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		if i == 2 {
			coldID = resp.ItemIDHash
		}
	}
	if err := tbl.spillPointerUpTo(ptr, 1, tbl.AppliedLSN()); err != nil {
		t.Fatalf("spillPointerUpTo: %v", err)
	}
	// Cancel a cold item so ptr is marked dirty and TrimDeadHead executes.
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: coldID, GroupID: gid}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	// Inject optional maintenance cold errors on TrimDeadHead & DefragStepItems.
	eio := error(syscall.EIO)
	mc.trimHeadErr.Store(&eio)
	mc.defragErr.Store(&eio)

	if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); !errors.Is(err, syscall.EIO) {
		t.Fatalf("MaintainCold err = %v, want EIO", err)
	}
	// Maintenance errors MUST NOT poison Shard.UnhealthyError or LastColdFatalError!
	if err := sh.UnhealthyError(); err != nil {
		t.Fatalf("UnhealthyError() = %v, want nil on optional maintenance error", err)
	}
	if err := tbl.LastColdFatalError(); err != nil {
		t.Fatalf("LastColdFatalError() = %v, want nil on optional maintenance error", err)
	}
	if err := tbl.LastColdMaintError(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("LastColdMaintError() = %v, want EIO", err)
	}
	if err := sh.BackgroundError(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("BackgroundError() = %v, want EIO", err)
	}

	// Clear the maintenance fault and run a clean MaintainCold pass:
	// LastColdMaintError and BackgroundError MUST auto-clear!
	mc.trimHeadErr.Store(nil)
	mc.defragErr.Store(nil)
	if _, err := sh.MaintainCold(ctx, clk.NowMS(), 0); err != nil {
		t.Fatalf("clean MaintainCold: %v", err)
	}
	if err := tbl.LastColdMaintError(); err != nil {
		t.Fatalf("LastColdMaintError() after clean pass = %v, want nil", err)
	}
	if err := sh.BackgroundError(); err != nil {
		t.Fatalf("BackgroundError() after clean pass = %v, want nil", err)
	}
	if err := sh.UnhealthyError(); err != nil {
		t.Fatalf("UnhealthyError() after clean pass = %v, want nil", err)
	}

	// Contrast: a critical data-path PopFIFO error MUST latch LastColdFatalError
	// and Shard.UnhealthyError!
	mc.popErr.Store(&eio)
	if err := tbl.refillPointerFromCold(ctx, ptr, 4, 2); !errors.Is(err, syscall.EIO) {
		t.Fatalf("refillPointerFromCold = %v, want EIO", err)
	}
	if err := tbl.LastColdFatalError(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("LastColdFatalError() = %v, want EIO", err)
	}
	if err := sh.UnhealthyError(); !errors.Is(err, syscall.EIO) {
		t.Fatalf("UnhealthyError() = %v, want EIO", err)
	}
}

// ============================================================================
// 6. [Major] inTransitCold cleanup on cold I/O fault & panic
// ============================================================================

type panicFaultColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	panicAppend atomic.Bool
	failAppend  atomic.Pointer[error]
}

func (p *panicFaultColdStore) AppendFIFO(
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	parked bool,
	items []coldqueue.ColdItem,
) ([]coldqueue.ColdLocHint, error) {
	if p.panicAppend.Load() {
		panic("injected AppendFIFO panic")
	}
	if ep := p.failAppend.Load(); ep != nil && *ep != nil {
		return nil, *ep
	}
	return p.ODirectFIFOWheelStore.AppendFIFO(vshard, ptr, lane, parked, items)
}

func TestInTransitColdCleanupOnFaultAndPanic(t *testing.T) {
	ctx := context.Background()

	t.Run("spill_panic_cleans_inTransitCold_and_rolls_back", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		baseCold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3601)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = baseCold.Close() }()
		pc := &panicFaultColdStore{ODirectFIFOWheelStore: baseCold}

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:  37,
			Log:     log,
			Cold:    pc,
			Clock:   clk,
			MaxKHot: 10,
			MinKHot: 10,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := makePtr(37, 1, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 0; i < 5; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("sp-panic-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("body"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		tbl.SetPersistedCommitLSN(log.LastLSN())
		pc.panicAppend.Store(true)
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = tbl.spillPointerUpTo(ptr, 2, log.LastLSN())
		}()
		pc.panicAppend.Store(false)
		if recovered == nil {
			t.Fatal("expected panic from AppendFIFO")
		}

		// inTransitCold MUST be completely clean and all 5 items rolled back to Hot!
		tbl.trackerMu.Lock()
		inTransitLen := len(tbl.inTransitCold)
		tbl.trackerMu.Unlock()
		if inTransitLen != 0 {
			t.Fatalf("stranded inTransitCold entries after spill panic: %d", inTransitLen)
		}
		st := tbl.Stats()
		if st.HotItemCount != 5 || st.ColdItemCount != 0 || st.BacklogSize != 5 {
			t.Fatalf("unexpected stats after spill panic rollback: %+v", st)
		}
	})

	t.Run("refill_panic_cleans_inTransitCold_and_reconciles_counts", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		baseCold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3602)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = baseCold.Close() }()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:  38,
			Log:     log,
			Cold:    baseCold,
			Clock:   clk,
			MaxKHot: 1,
			MinKHot: 1,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := makePtr(38, 1, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 0; i < 4; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("rf-panic-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("body"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		tbl.SetPersistedCommitLSN(log.LastLSN())
		if err := tbl.spillPointerUpTo(ptr, 1, log.LastLSN()); err != nil {
			t.Fatalf("spillPointerUpTo: %v", err)
		}

		// Trigger panic right after PopFIFO registered items in inTransitCold.
		sim.SetPointHook(func(point string) {
			if point == "queue.pop.after_detach" {
				panic("injected refill after_detach panic")
			}
		})
		defer sim.SetPointHook(nil)

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = tbl.refillPointerFromCold(ctx, ptr, 4, 3)
		}()
		sim.SetPointHook(nil)
		if recovered == nil {
			t.Fatal("expected panic at queue.pop.after_detach")
		}

		tbl.trackerMu.Lock()
		inTransitLen := len(tbl.inTransitCold)
		tbl.trackerMu.Unlock()
		if inTransitLen != 0 {
			t.Fatalf("stranded inTransitCold entries after refill panic: %d", inTransitLen)
		}
		if got := tbl.inTransitCount.Load(); got != 0 {
			t.Fatalf("inTransitCount = %d after refill panic, want 0", got)
		}
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		var psInTransit int64
		if ps := st.ptrs[ptr]; ps != nil {
			psInTransit = ps.inTransitCount
		}
		st.mu.Unlock()
		if psInTransit != 0 {
			t.Fatalf("ps.inTransitCount = %d after refill panic, want 0", psInTransit)
		}
	})

	t.Run("refill_arena_full_reappend_error_surfaces_and_preserves_items", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		baseCold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3603)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = baseCold.Close() }()
		pc := &panicFaultColdStore{ODirectFIFOWheelStore: baseCold}

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:        39,
			Log:           log,
			Cold:          pc,
			Clock:         clk,
			MaxKHot:       1,
			MinKHot:       1,
			ArenaMaxBytes: 8 << 10, // 2 x 4KiB chunks
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := makePtr(39, 1, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		// Each ~1.5 KiB item so at most ~4 fit in 8 KiB arena.
		payload := make([]byte, 1500)
		for i := 0; i < 6; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("af-err-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			tbl.SetPersistedCommitLSN(log.LastLSN())
			if err := tbl.spillPointerUpTo(ptr, 1, log.LastLSN()); err != nil {
				t.Fatalf("spill %d: %v", i, err)
			}
		}

		// Fail AppendFIFO on arena-full re-append during a large refill request.
		eio := error(syscall.EIO)
		pc.failAppend.Store(&eio)
		err = tbl.refillPointerFromCold(ctx, ptr, 6, 5)
		pc.failAppend.Store(nil)
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("refillPointerFromCold on arena-full re-append EIO = %v, want EIO", err)
		}
		if !errors.Is(tbl.LastColdFatalError(), syscall.EIO) {
			t.Fatalf("LastColdFatalError = %v, want EIO", tbl.LastColdFatalError())
		}

		// Zero item loss: all 6 items must still be claimable & ackable once we drain!
		clk.Advance(time.Second)
		drained := 0
		for drained < 6 {
			clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(clm.Items) == 0 {
				t.Fatalf("lost items after arena-full re-append fault: drained %d/6", drained)
			}
			for _, it := range clm.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease: %v", err)
				}
				drained++
			}
		}
		tbl.trackerMu.Lock()
		remInTransit := len(tbl.inTransitCold)
		tbl.trackerMu.Unlock()
		if remInTransit != 0 || tbl.inTransitCount.Load() != 0 {
			t.Fatalf("expected 0 inTransitCold after drain, got map=%d count=%d", remInTransit, tbl.inTransitCount.Load())
		}
	})
}

// ============================================================================
// 7. [Minors] PeekPointer arena err, Shard.Finish known-outcome on fence,
//    PinSnapshotWithHandle gen check, applier non-fatal lifecycle errors
// ============================================================================

func TestQueueEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("PeekPointer_propagates_arena_read_error", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		defer func() { _ = tbl.Close() }()

		ptrHot := makePtr(40, 1, 1)
		ptrL0 := makePtr(40, 1, 2)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrHot,
			ItemID:  []byte("peek-corrupt-hot"),
			GroupID: gid,
			AtMS:    now,
		}); err != nil {
			t.Fatalf("Enqueue hot: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrL0,
			ItemID:  []byte("peek-corrupt-l0"),
			GroupID: gid,
			AtMS:    now + L0ImmediateHorizonMS + 5000,
		}); err != nil {
			t.Fatalf("Enqueue l0: %v", err)
		}

		// Corrupt HeadWindow handle -> PeekPointer MUST return error (not skip).
		stHot := tbl.stripeOf(ptrHot)
		stHot.mu.Lock()
		if hw := &stHot.ptrs[ptrHot].hw; hw.root != nil {
			hw.root.items[0].ArenaHandle = InvalidArenaHandle
		} else {
			hw.inline[0].ArenaHandle = InvalidArenaHandle
		}
		stHot.mu.Unlock()
		if items, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrHot, MaxItems: 10}); err == nil {
			t.Fatalf("PeekPointer with corrupt HeadWindow handle succeeded (%d items), want arena error", len(items))
		}

		// Corrupt L0 handle -> PeekPointer MUST return error (not skip).
		l0Hash := queue.HashItemID([]byte("peek-corrupt-l0"))
		tbl.l0.mu.Lock()
		nodeIdx, ok := tbl.l0.index[l0Hash]
		if !ok || nodeIdx == 0 || tbl.l0.nodes[nodeIdx-1].slot < 0 {
			tbl.l0.mu.Unlock()
			t.Fatalf("expected peek-corrupt-l0 in L0 slot, got ok=%v nodeIdx=%d", ok, nodeIdx)
		}
		tbl.l0.nodes[nodeIdx-1].entry.Entry.ArenaHandle = InvalidArenaHandle
		tbl.l0.mu.Unlock()
		if items, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptrL0, MaxItems: 10}); err == nil {
			t.Fatalf("PeekPointer with corrupt L0 handle succeeded (%d items), want arena error", len(items))
		}
	})

	t.Run("ShardFinish_preserves_known_outcome_on_concurrent_fence", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(3701)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:        41,
			VShard:         41,
			WAL:            w,
			Clock:          clk,
			RecordType:     DefaultQueueRecordType,
			Term:           1,
			CommitTracking: true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		// Install a ReplicationHook that commits + applies rec.LSN into Table
		// and THEN immediately fences the shard before returning!
		sh.SetReplicationHook(repHookFunc(func(_ context.Context, rec wal.Record) error {
			sh.AdvanceCommit(rec.LSN)
			if err := sh.FlushPendingReplicated(); err != nil {
				return err
			}
			_, _, _, _ = sh.Fence()
			return nil
		}))

		ptr := makePtr(41, 1, 1)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		resp, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("known-outcome-item"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
			Payload: []byte("ok"),
		})
		if err != nil {
			t.Fatalf("Enqueue after commit+apply+concurrent Fence returned %v, want nil (known outcome)", err)
		}
		if resp.LSN == 0 {
			t.Fatal("expected non-zero LSN in EnqueueResp")
		}
	})

	t.Run("PinSnapshotWithHandle_detects_resetGen_change_across_checkpoint_cut", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(3702)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		baseCold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(3703)), Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		hc := &pinGenHookColdStore{ODirectFIFOWheelStore: baseCold}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     42,
			VShard:      42,
			WAL:         w,
			Cold:        hc,
			Clock:       clk,
			RecordType:  DefaultQueueRecordType,
			Term:        1,
			AutoPersist: true,
			MaxKHot:     1,
			MinKHot:     1,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		tbl := sh.Table()
		ptr := makePtr(42, 1, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)
		for i := 0; i < 3; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("pin-gen-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		ckpt1, err := sh.FlushAndCheckpoint(ctx)
		if err != nil || ckpt1 == 0 {
			t.Fatalf("FlushAndCheckpoint: ckpt=%d err=%v", ckpt1, err)
		}

		// Create a new spill advancing cold.MaxPersistedLSN() past hotCkptLSN
		// so PinSnapshotWithHandle executes checkpointCutUnderColdGateLocked.
		for i := 3; i < 6; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("pin-gen-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if err := tbl.spillPointerUpTo(ptr, 1, tbl.AppliedLSN()); err != nil {
			t.Fatalf("spillPointerUpTo: %v", err)
		}
		if err := baseCold.FlushUpTo(ctx, 42, tbl.AppliedLSN()); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Trigger a concurrent TruncateWAL from another goroutine inside
		// WriteCheckpoint (which bumps shard.Runtime's resetGen on applyMu
		// during the checkpoint cut without re-entering under QueueColdGate).
		var bumped atomic.Bool
		hc.onWriteCheckpoint = func() {
			if bumped.CompareAndSwap(false, true) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _, _, _ = sh.Fence()
					_ = sh.TruncateWAL(tbl.AppliedLSN())
				}()
				<-done
			}
		}
		_, _, _, unpin, err := sh.PinSnapshotWithHandle(ckpt1)
		if unpin != nil {
			unpin()
		}
		if !bumped.Load() {
			t.Fatal("expected WriteCheckpoint hook to fire during PinSnapshotWithHandle checkpoint cut")
		}
		if !errors.Is(err, queue.ErrFenced) && !errors.Is(err, coldqueue.ErrNeedsCatchup) {
			t.Fatalf("PinSnapshotWithHandle after concurrent resetGen bump = %v, want ErrFenced or ErrNeedsCatchup", err)
		}
	})

	t.Run("StepApply_nonfatal_lifecycle_errors_do_not_latch_fatal", func(t *testing.T) {
		clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(3704)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:    43,
			VShard:     43,
			WAL:        w,
			Clock:      clk,
			RecordType: DefaultQueueRecordType,
			Term:       1,
			DeferApply: true,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		for _, nonFatal := range []error{queue.ErrFenced, queue.ErrClosed, coldqueue.ErrNeedsCatchup} {
			e := nonFatal
			sh.Table().lastApplyErr.Store(&e)
			_, needRetry, _ := sh.Runtime().StepApply(ctx)
			if needRetry {
				t.Fatalf("StepApply(%v) needRetry = true, want false", nonFatal)
			}
			if uErr := sh.UnhealthyError(); uErr != nil {
				t.Fatalf("UnhealthyError() after non-fatal %v = %v, want nil", nonFatal, uErr)
			}
		}
		sh.Table().lastApplyErr.Store(nil)
	})
}

type repHookFunc func(ctx context.Context, rec wal.Record) error

func (f repHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

type pinGenHookColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	onWriteCheckpoint func()
}

func (p *pinGenHookColdStore) CutCheckpoint(vshard coldqueue.VShardID, ckpt coldqueue.CheckpointData) (coldqueue.CheckpointWriter, error) {
	w, err := p.ODirectFIFOWheelStore.CutCheckpoint(vshard, ckpt)
	if err != nil {
		return nil, err
	}
	return ckptWriter{
		write: func(ctx context.Context) error {
			if err := w.Write(ctx); err != nil {
				return err
			}
			if p.onWriteCheckpoint != nil {
				p.onWriteCheckpoint()
			}
			return nil
		},
		commit:  w.Commit,
		recycle: w.Recycle,
	}, nil
}
