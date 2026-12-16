package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ============================================================================
// 1. NotifyPersistedCommit & PersistCommit pin Table safely
// ============================================================================

func TestNotifyAndPersistCommitPinTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9101)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	cold, err := coldqueue.Open(coldqueue.Options{FS: sim.NewSimFS(sim.NewRand(9102)), Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     11,
		VShard:      11,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		RecordType:  DefaultQueueRecordType,
		Term:        1,
		DeferApply:  true,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := makePtr(1, 1, 101)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if err := sh.WithTable(func(tbl *Table) error {
		_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("pin-item-1"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		})
		return enqErr
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := sh.PersistCommit(1); err != nil {
		t.Fatalf("PersistCommit(1): %v", err)
	}

	// Hammer NotifyPersistedCommit concurrently with WipeForInstall + Close:
	// must never race on closed Table or deadlock with pauseAndDrainOps.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					sh.NotifyPersistedCommit()
				}
			}
		}()
	}

	if _, _, _, err := sh.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if err := sh.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	if err := sh.PersistCommit(1); !errors.Is(err, coldqueue.ErrNeedsCatchup) {
		t.Fatalf("PersistCommit during install = %v, want ErrNeedsCatchup", err)
	}

	close(stop)
	wg.Wait()
}

// ============================================================================
// 2. PopFIFO & AdvanceWheel* latch Table.LastColdError & Shard.UnhealthyError
// ============================================================================

type failingColdStore struct {
	coldqueue.ColdQueueStore
	popErr     error
	advanceErr error
}

func (f *failingColdStore) PopFIFO(
	ctx context.Context,
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	maxItems int,
	maxBytes int64,
	isDead coldqueue.ItemTombstoneCheck,
	dst *[]coldqueue.ColdItem,
) (coldqueue.PopStats, error) {
	if f.popErr != nil {
		return coldqueue.PopStats{}, f.popErr
	}
	return f.ColdQueueStore.PopFIFO(ctx, vshard, ptr, lane, maxItems, maxBytes, isDead, dst)
}

func (f *failingColdStore) AdvanceWheel(
	ctx context.Context,
	vshard coldqueue.VShardID,
	nowMS int64,
	budget coldqueue.CascadeBudget,
	isDead coldqueue.ItemTombstoneCheck,
	onDue func(batch []coldqueue.ColdItem, stormMode bool) error,
) (int, int, error) {
	if f.advanceErr != nil {
		return 0, 0, f.advanceErr
	}
	return f.ColdQueueStore.AdvanceWheel(ctx, vshard, nowMS, budget, isDead, onDue)
}

func TestColdPopAndAdvanceWheelLatchErrors(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))

	t.Run("PopFIFO_EIO_latches_LastColdError_and_UnhealthyError", func(t *testing.T) {
		baseCold := newFakeColdQueueStore()
		fc := &failingColdStore{ColdQueueStore: baseCold}
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(9201)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     12,
			VShard:      12,
			WAL:         w,
			Cold:        fc,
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

		ptr := makePtr(1, 1, 202)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		for i := range 3 {
			if err := sh.WithTable(func(tbl *Table) error {
				_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte{byte('a' + i)},
					GroupID: gid,
					AtMS:    clk.NowMS() + int64(i),
				})
				return enqErr
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if err := sh.WithTable(func(tbl *Table) error {
			return tbl.spillPointerUpTo(ptr, 1, tbl.AppliedLSN())
		}); err != nil {
			t.Fatalf("spillPointerUpTo: %v", err)
		}

		// Inject EIO on PopFIFO and trigger refill.
		fc.popErr = syscall.EIO
		err = sh.WithTable(func(tbl *Table) error {
			return tbl.refillPointerFromCold(ctx, ptr, 4, 2)
		})
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("refillPointer err = %v, want EIO", err)
		}
		if got := sh.Table().LastColdError(); !errors.Is(got, syscall.EIO) {
			t.Fatalf("Table.LastColdError() = %v, want EIO", got)
		}
		if got := sh.UnhealthyError(); !errors.Is(got, syscall.EIO) {
			t.Fatalf("Shard.UnhealthyError() = %v, want EIO", got)
		}
	})

	t.Run("AdvanceWheel_EIO_latches_and_ErrArenaFull_does_not", func(t *testing.T) {
		baseCold := newFakeColdQueueStore()
		fc := &failingColdStore{ColdQueueStore: baseCold}
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard: 13,
			Log:    log,
			Cold:   fc,
			Clock:  clk,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		// Transient ErrArenaFull must NOT latch LastColdError.
		fc.advanceErr = queue.ErrArenaFull
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("PromoteDue(ErrArenaFull) = %v, want ErrArenaFull", err)
		}
		if got := tbl.LastColdError(); got != nil {
			t.Fatalf("transient ErrArenaFull latched LastColdError = %v", got)
		}

		// Fatal EIO MUST latch LastColdError.
		fc.advanceErr = syscall.EIO
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); !errors.Is(err, syscall.EIO) {
			t.Fatalf("PromoteDue(EIO) = %v, want EIO", err)
		}
		if got := tbl.LastColdError(); !errors.Is(got, syscall.EIO) {
			t.Fatalf("Table.LastColdError() = %v, want EIO", got)
		}
	})
}

// ============================================================================
// 4. drainCommittedLocked never skips undecodable replicated records
// ============================================================================

func TestDrainCommittedUndecodableRecordDoesNotSkip(t *testing.T) {
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	tbl, err := NewTable(TableOptions{
		VShard: 14,
		Log:    NewLocalLog(),
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()

	// Enqueue two replicated records and corrupt record 1's payload in the
	// overlay to simulate a malformed/corrupt payload reaching drainCommittedLocked.
	validPayload1 := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    makePtr(1, 1, 1),
		GroupID:    makeGroupIDWithTS(clk.NowMS(), 1),
		ItemIDHash: queue.HashItemID([]byte("will-corrupt")),
		ItemID:     []byte("will-corrupt"),
		AtMS:       clk.NowMS(),
		NowMS:      clk.NowMS(),
	}})
	if err := tbl.AddReplicated(1, validPayload1); err != nil {
		t.Fatalf("AddReplicated(1): %v", err)
	}
	validPayload2 := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    makePtr(1, 1, 1),
		GroupID:    makeGroupIDWithTS(clk.NowMS(), 1),
		ItemIDHash: queue.HashItemID([]byte("after-corrupt")),
		ItemID:     []byte("after-corrupt"),
		AtMS:       clk.NowMS(),
		NowMS:      clk.NowMS(),
	}})
	if err := tbl.AddReplicated(2, validPayload2); err != nil {
		t.Fatalf("AddReplicated(2): %v", err)
	}
	tbl.qmu.Lock()
	tbl.overlayHead.payload = []byte{0xff, 0xde, 0xad, 0xbe, 0xef}
	tbl.qmu.Unlock()

	tbl.AdvanceCommit(2)
	applyErr := tbl.Apply(2)
	if applyErr == nil {
		t.Fatalf("Apply(2) with corrupt LSN 1 succeeded, want decode error")
	}
	if tbl.AppliedLSN() != 0 {
		t.Fatalf("AppliedLSN() = %d, want 0 (must not skip corrupt record)", tbl.AppliedLSN())
	}
	if tbl.LastApplyError() == nil {
		t.Fatalf("LastApplyError() = nil, want latched decode error")
	}
	// A subsequent Apply retry MUST still fail on LSN 1 (record remained re-attached at overlayHead).
	if retryErr := tbl.Apply(2); retryErr == nil {
		t.Fatalf("retry Apply(2) skipped corrupt LSN 1!")
	}
	if tbl.AppliedLSN() != 0 {
		t.Fatalf("AppliedLSN() after retry = %d, want 0", tbl.AppliedLSN())
	}
}

// ============================================================================
// 5. Checkpoint fails on arena read error & restores sentinels
// ============================================================================

func TestCheckpointFailsOnArenaReadErrorAndRestoresSentinels(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))

	t.Run("HeadWindow_arena_read_error_fails_checkpoint", func(t *testing.T) {
		tbl, log, _, _, _ := newTestTable(t)
		defer func() { _ = tbl.Close() }()

		ptr := makePtr(1, 1, 501)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("corrupt-head"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		// Corrupt the HeadWindow entry's arena handle.
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps.hw.root != nil {
			ps.hw.root.items[0].ArenaHandle = InvalidArenaHandle
		} else {
			ps.hw.inline[0].ArenaHandle = InvalidArenaHandle
		}
		st.mu.Unlock()

		tbl.SetPersistedCommitLSN(log.LastLSN())
		_, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
		if err == nil || wrote {
			t.Fatalf("SpillAndCheckpoint with corrupt HeadWindow handle: wrote=%v err=%v, want error", wrote, err)
		}
	})

	t.Run("InProg_arena_read_error_fails_checkpoint", func(t *testing.T) {
		tbl, log, _, _, _ := newTestTable(t)
		defer func() { _ = tbl.Close() }()

		ptr := makePtr(1, 1, 502)
		gid := makeGroupIDWithTS(clk.NowMS(), 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("corrupt-inprog"),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			OwnerID:    [16]byte{1},
		}); err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}

		// Corrupt the live InProg entry's arena handle.
		itemHash := queue.HashItemID([]byte("corrupt-inprog"))
		tbl.inProg.mu.Lock()
		ip, ok := tbl.inProg.byID[itemHash]
		if !ok {
			tbl.inProg.mu.Unlock()
			t.Fatalf("expected InProg entry")
		}
		ip.ArenaHandle = InvalidArenaHandle
		tbl.inProg.mu.Unlock()

		tbl.SetPersistedCommitLSN(log.LastLSN())
		_, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
		if err == nil || wrote {
			t.Fatalf("SpillAndCheckpoint with corrupt InProg handle: wrote=%v err=%v, want error", wrote, err)
		}
	})

	t.Run("Restore_resets_scavengeDropped_and_preserves_zero_timestamps", func(t *testing.T) {
		baseCold := newFakeColdQueueStore()
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard: 15,
			Log:    log,
			Cold:   baseCold,
			Clock:  clk,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := makePtr(1, 1, 503)
		// Seed a cold item at AtMS == 0 in LaneNormal so FIFOPointerSummaries
		// reports LaneNormalMaxAtMS == 0 (NOT math.MinInt64).
		if _, err := baseCold.AppendFIFO(15, ptr.PointerHash(), coldqueue.LaneNormal, false, []coldqueue.ColdItem{{
			AtMS:       0,
			ItemIDHash: queue.HashItemID([]byte("epoch-zero-cold")),
			GroupID:    [16]byte{1},
			EnqueueLSN: 1,
			LastMutLSN: 1,
			ItemID:     []byte("epoch-zero-cold"),
		}}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}

		tbl.scavengeDropped.Store(42)
		payload := encodeCheckpointPayload(&ckptSnapshot{
			Pointers: []ckptPointerMeta{{
				Pointer:          ptr,
				ColdCount:        2,
				ColdFloorMS:      0,
				ColdTailMaxAtMS:  12345,
				ColdWheelCount:   1,
				ColdWheelMinAtMS: 0, // valid timestamp 0ms, NOT EmptyWatermarkMS!
			}},
		})
		if err := tbl.RestoreFromCheckpoint(coldqueue.CheckpointData{
			CheckpointLSN:      1,
			PersistedCommitLSN: 1,
			Payload:            payload,
		}); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}

		if got := tbl.Stats().ScavengeDropped; got != 0 {
			t.Fatalf("ScavengeDropped after restore = %d, want 0", got)
		}
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		gotWheelMin := ps.coldWheelMinAtMS
		gotTailMax := ps.hw.coldTailMaxAtMS
		st.mu.Unlock()
		if gotWheelMin != 0 {
			t.Fatalf("coldWheelMinAtMS = %d, want 0 (must not treat 0 as EmptyWatermarkMS)", gotWheelMin)
		}
		if gotTailMax != 0 {
			t.Fatalf("coldTailMaxAtMS = %d, want 0 from LaneNormalMaxAtMS (not fallback 12345)", gotTailMax)
		}
	})
}

// ============================================================================
// 6. [Minor] ReadyHub lost-wake baton pass (200 iterations) + ClaimWork singleflight
// ============================================================================

func TestReadyHubLostWakeBatonPass200Iters(t *testing.T) {
	clk := sys.NewRealClock()
	hub := NewReadyHub(clk, 8, 4)
	defer hub.Close()

	for iter := range 200 {
		ctx1, cancel1 := context.WithCancel(context.Background())
		ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)

		w1Done := make(chan error, 1)
		w2Done := make(chan error, 1)

		go func() {
			w1Done <- hub.WaitForReadyWithAbort(ctx1, nil, 0, 0, 2*time.Second)
		}()
		// Wait deterministically until w1 is parked first (FIFO head).
		deadline := time.Now().Add(time.Second)
		for hub.WaiterCount() < 1 {
			if time.Now().After(deadline) {
				t.Fatalf("iter %d: w1 did not park", iter)
			}
			time.Sleep(50 * time.Microsecond)
		}
		go func() {
			w2Done <- hub.WaitForReadyWithAbort(ctx2, nil, 0, 0, 2*time.Second)
		}()
		for hub.WaiterCount() < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("iter %d: w2 did not park", iter)
			}
			time.Sleep(50 * time.Microsecond)
		}

		// Race cancel1() with WakeOne()! Either w1 gets woken (err == nil) or
		// w1 exits with context.Canceled and MUST pass the baton to w2 (err == nil).
		var start sync.WaitGroup
		start.Add(2)
		go func() {
			start.Done()
			start.Wait()
			cancel1()
		}()
		go func() {
			start.Done()
			start.Wait()
			hub.WakeOne()
		}()

		err1 := <-w1Done
		if err1 == nil {
			// w1 consumed the wake; clean up w2.
			cancel2()
			<-w2Done
		} else {
			// w1 was canceled; w2 MUST receive the passed-baton wake immediately!
			select {
			case err2 := <-w2Done:
				if err2 != nil {
					t.Fatalf("iter %d: w1 returned %v and w2 returned %v (lost wake!)", iter, err1, err2)
				}
			case <-time.After(500 * time.Millisecond):
				cancel2()
				<-w2Done
				t.Fatalf("iter %d: w1 returned %v and w2 timed out (lost wake!)", iter, err1)
			}
			cancel2()
		}
		cancel1()
	}
}

func TestClaimWorkReplaySingleflightAnd32KCap(t *testing.T) {
	if queue.DefaultClaimWorkReplayMaxEntries != 32768 {
		t.Fatalf("DefaultClaimWorkReplayMaxEntries = %d, want 32768", queue.DefaultClaimWorkReplayMaxEntries)
	}

	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	hub := NewReadyHub(clk, 8, 4)
	defer hub.Close()
	tbl, err := NewTable(TableOptions{
		VShard:   16,
		Log:      log,
		Clock:    clk,
		Observer: hub,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)
	hub.SetPriorityResolver(tbl.ResolvePriority)

	ptr := makePtr(1, 1, 601)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := range 2 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte{byte('x' + i)},
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	replay := NewClaimWorkReplayCache(0)
	var withTableCalls atomic.Int32
	enteredClaim := make(chan struct{})
	releaseClaim := make(chan struct{})

	deps := ClaimWorkDeps{
		Clock:  clk,
		Hub:    hub,
		Replay: replay,
		WithTable: func(fn func(*Table) error) error {
			if withTableCalls.Add(1) == 1 {
				close(enteredClaim)
				<-releaseClaim
			}
			return fn(tbl)
		},
	}

	req := queue.ClaimWorkReq{
		OwnerID:     [16]byte{7, 7},
		Seq:         42,
		MaxItems:    1,
		LeaseTTLMS:  5000,
		Provisional: true,
		MaxWait:     time.Second,
	}

	var resp1, resp2 queue.ClaimWorkResp
	var err1, err2 error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp1, err1 = RunClaimWork(ctx, deps, req)
	}()

	// wait until call 1 owns the request and is inside ClaimBatch.
	<-enteredClaim

	// Fire concurrent call 2 with the exact same (OwnerID, Seq) nonce!
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp2, err2 = RunClaimWork(ctx, deps, req)
	}()

	// Give call 2 a moment to park on the singleflight channel, then release call 1.
	time.Sleep(15 * time.Millisecond)
	close(releaseClaim)
	wg.Wait()

	if err1 != nil || err2 != nil {
		t.Fatalf("concurrent ClaimWork errors: err1=%v err2=%v", err1, err2)
	}
	if len(resp1.Items) != 1 || len(resp2.Items) != 1 {
		t.Fatalf("expected 1 claimed item each, got %d and %d", len(resp1.Items), len(resp2.Items))
	}
	if resp1.Items[0].LeaseToken != resp2.Items[0].LeaseToken || resp1.Items[0].ItemIDHash != resp2.Items[0].ItemIDHash {
		t.Fatalf("singleflight double-claimed! resp1=%+v resp2=%+v", resp1.Items[0], resp2.Items[0])
	}
	if got := withTableCalls.Load(); got != 1 {
		t.Fatalf("WithTable called %d times, want 1 (singleflight deduped call 2)", got)
	}
	// Verify second item was NOT orphaned as InProg.
	if st := tbl.Stats(); st.InProgCount != 1 {
		t.Fatalf("InProgCount = %d, want 1 (no orphaned lease)", st.InProgCount)
	}

	// Verify defer Finish(key) cleans up even on panic so waiters never hang.
	panicKey := ClaimWorkNonceKey{OwnerID: [16]byte{9}, Seq: 99}
	func() {
		defer func() { _ = recover() }()
		_, hit, _, owned := replay.BeginOrLookup(panicKey, clk.NowMS())
		if hit || !owned {
			t.Fatalf("expected owned=true for panicKey")
		}
		defer replay.Finish(panicKey)
		panic("simulated panic")
	}()
	_, hit, waitCh, owned := replay.BeginOrLookup(panicKey, clk.NowMS())
	if hit || waitCh != nil || !owned {
		t.Fatalf("after panic cleanup: hit=%v waitCh=%v owned=%v, want owned=true", hit, waitCh, owned)
	}
	replay.Finish(panicKey)
}

// ============================================================================
// 7. [Minor] 44-bit nextLeaseToken sequence overflow wraparound guard
// ============================================================================

func TestLeaseToken44BitWraparoundGuard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	const shardID uint32 = 42
	prefix := queue.LeaseTokenPrefixForShard(shardID)

	tbl, err := NewTable(TableOptions{
		VShard:           coldqueue.VShardID(shardID),
		Log:              log,
		Clock:            clk,
		LeaseTokenPrefix: prefix,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Position counter at maximum 44-bit value: prefix | ((1<<44) - 1).
	tbl.nextLeaseToken.Store(prefix | queue.LeaseTokenSeqMask)

	ptr := makePtr(1, 1, 701)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := range 2 {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte{byte('m' + i)},
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   2,
		LeaseTTLMS: 5000,
		OwnerID:    [16]byte{1},
	})
	if err != nil || len(resp.Items) != 2 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(resp.Items), err)
	}
	if resp.Items[0].LeaseToken != (prefix | 1) {
		t.Fatalf("wrapped token 0 = %#x, want %#x (shard %d)", resp.Items[0].LeaseToken, prefix|1, shardID)
	}
	if resp.Items[1].LeaseToken != (prefix | 2) {
		t.Fatalf("wrapped token 1 = %#x, want %#x (shard %d)", resp.Items[1].LeaseToken, prefix|2, shardID)
	}
	for i, it := range resp.Items {
		if gotShard := queue.ShardIDFromLeaseToken(it.LeaseToken); gotShard != shardID {
			t.Fatalf("item %d ShardIDFromLeaseToken = %d, want %d (overflowed shard prefix!)", i, gotShard, shardID)
		}
	}
}

// ============================================================================
// 8. Server-side NowMS clamping across reads, maint, and RunClaimWork
// ============================================================================

func TestServerNowMSClampingAcrossReadsMaintAndClaimWork(t *testing.T) {
	ctx := context.Background()
	baseTime := time.UnixMilli(1_700_000_000_000)
	baseMS := baseTime.UnixMilli()
	clk := sim.NewSimClock(baseTime)
	log := NewLocalLog()
	hub := NewReadyHub(clk, 8, 4)
	defer hub.Close()
	tbl, err := NewTable(TableOptions{
		VShard:   18,
		Log:      log,
		Clock:    clk,
		Observer: hub,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)
	hub.SetPriorityResolver(tbl.ResolvePriority)

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 801)
	gid := makeGroupIDWithTS(baseMS, 1)

	// Enqueue an item due at baseMS + 5_000 while local clock is at baseMS, and
	// simulate failover from a primary whose applied WAL carried lastAppliedNowMS = baseMS + 10_000.
	itemID := []byte("lagging-primary-item")
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: gid,
		AtMS:    baseMS + 5_000,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	tbl.advanceLastAppliedNowMS(baseMS + 10_000)
	if got := tbl.LastAppliedNowMS(); got != baseMS+10_000 {
		t.Fatalf("LastAppliedNowMS = %d, want %d", got, baseMS+10_000)
	}
	if got := tbl.EffectiveNowMS(clk.NowMS()); got != baseMS+10_000 {
		t.Fatalf("EffectiveNowMS(lagging) = %d, want %d", got, baseMS+10_000)
	}

	// ScopeStats MUST see the item as ready (AtMS baseMS+5000 <= EffectiveNowMS baseMS+10000).
	ss := tbl.ScopeStats(ptr.Scope, queue.ScopeLevelL4)
	if ss.ReadyCount != 1 || ss.FutureCount != 0 {
		t.Fatalf("ScopeStats with lagging clock = %+v, want ReadyCount=1 FutureCount=0", ss)
	}

	// InspectItemByReq MUST report ScheduledWaitMS == 0 (clamped nowMS >= AtMS).
	ii, err := tbl.InspectItemByReq(ctx, queue.InspectItemReq{ItemIDHash: queue.HashItemID(itemID)})
	if err != nil {
		t.Fatalf("InspectItemByReq: %v", err)
	}
	if ii.ScheduledWaitMS != 0 {
		t.Fatalf("InspectItemByReq.ScheduledWaitMS = %d, want 0", ii.ScheduledWaitMS)
	}

	// InspectBucket MUST succeed cleanly with clamped nowMS.
	bi, ok := tbl.InspectBucket(ptr)
	if !ok || bi.HotCount != 1 {
		t.Fatalf("InspectBucket ok=%v HotCount=%d, want ok=true HotCount=1", ok, bi.HotCount)
	}

	// RunClaimWork with clamped NowMS MUST immediately claim the item without parking!
	claimResp, err := RunClaimWork(ctx, ClaimWorkDeps{
		Clock:     clk,
		NowMS:     func() int64 { return tbl.EffectiveNowMS(clk.NowMS()) },
		Hub:       hub,
		WithTable: func(fn func(*Table) error) error { return fn(tbl) },
	}, queue.ClaimWorkReq{
		OwnerID:     [16]byte{8},
		Seq:         1,
		MaxItems:    1,
		LeaseTTLMS:  5000,
		Provisional: true,
		MaxWait:     0,
	})
	if err != nil {
		t.Fatalf("RunClaimWork with lagging clock: %v", err)
	}
	if len(claimResp.Items) != 1 || string(claimResp.Items[0].ItemID) != string(itemID) {
		t.Fatalf("RunClaimWork claimed %+v, want %q", claimResp.Items, itemID)
	}
}

// ============================================================================
// 9. [Minor] PebbleColdIndex Quarantine EACCES Stat / RemoveAll termination
// ============================================================================

type errInjectVFS struct {
	vfs.FS
	statErrPrefix  string
	statErr        error
	statCalls      atomic.Int32
	removeAllMatch string
	removeAllErr   error
	removeAllCalls atomic.Int32
	fakeFileSize   int64
}

type fakeSizeFileInfo struct {
	vfs.FileInfo
	size int64
}

func (f fakeSizeFileInfo) Size() int64 { return f.size }

func (e *errInjectVFS) Stat(name string) (vfs.FileInfo, error) {
	if e.statErrPrefix != "" && strings.HasPrefix(name, e.statErrPrefix) {
		e.statCalls.Add(1)
		return nil, e.statErr
	}
	fi, err := e.FS.Stat(name)
	if err != nil {
		return nil, err
	}
	if e.fakeFileSize > 0 && !fi.IsDir() {
		return fakeSizeFileInfo{FileInfo: fi, size: e.fakeFileSize}, nil
	}
	return fi, nil
}

func (e *errInjectVFS) RemoveAll(name string) error {
	if e.removeAllMatch != "" && strings.Contains(name, e.removeAllMatch) {
		e.removeAllCalls.Add(1)
		return e.removeAllErr
	}
	return e.FS.RemoveAll(name)
}

func TestPebbleColdIndexQuarantineEACCESBoundedTermination(t *testing.T) {
	t.Run("Stat_EACCES_returns_instead_of_infinite_loop", func(t *testing.T) {
		baseFS := vfs.NewMem()
		inj := &errInjectVFS{
			FS:            baseFS,
			statErrPrefix: "/idx.quarantine/idx-",
			statErr:       os.ErrPermission,
		}
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/idx",
			FS:            inj,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		defer func() { _ = idx.Close() }()

		err = idx.Quarantine(10, time.Unix(1_700_000_000, 0), slog.LevelWarn)
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Quarantine with Stat EACCES = %v, want os.ErrPermission", err)
		}
		if calls := inj.statCalls.Load(); calls != 1 {
			t.Fatalf("Stat called %d times, want 1 (must not spin)", calls)
		}
	})

	t.Run("RemoveAll_EACCES_skips_entry_and_prunes_older_entries", func(t *testing.T) {
		baseFS := vfs.NewMem()
		// Create two old quarantine entries exceeding QuarantineMaxBytes once fakeFileSize is applied.
		if err := baseFS.MkdirAll("/idx2.quarantine/idx2-1-100", 0o755); err != nil {
			t.Fatalf("mkdir old1: %v", err)
		}
		f1, err := baseFS.Create("/idx2.quarantine/idx2-1-100/f1", vfs.WriteCategoryUnspecified)
		if err != nil {
			t.Fatalf("create f1: %v", err)
		}
		_, _ = f1.Write([]byte("1"))
		_ = f1.Close()

		if err := baseFS.MkdirAll("/idx2.quarantine/idx2-2-200", 0o755); err != nil {
			t.Fatalf("mkdir old2: %v", err)
		}
		f2, err := baseFS.Create("/idx2.quarantine/idx2-2-200/f2", vfs.WriteCategoryUnspecified)
		if err != nil {
			t.Fatalf("create f2: %v", err)
		}
		_, _ = f2.Write([]byte("2"))
		_ = f2.Close()

		// Pass the fault-injecting VFS directly into OpenPebbleColdIndex so
		// pebblesnap.Manager.Quarantine executes against it (matching only
		// /idx2.quarantine/... leaves OpenPebbleColdIndex on /idx2 unaffected).
		inj := &errInjectVFS{
			FS:             baseFS,
			removeAllMatch: "idx2-2-200",
			removeAllErr:   os.ErrPermission,
			fakeFileSize:   sys.QuarantineMaxBytes,
		}
		selFS := &selectiveQuarSizeVFS{
			errInjectVFS: inj,
			quarPrefix:   "/idx2.quarantine/idx2-1-100/",
			quarPrefix2:  "/idx2.quarantine/idx2-2-200/",
		}

		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/idx2",
			FS:            selFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		defer func() { _ = idx.Close() }()

		if err := idx.Quarantine(3, time.Unix(1_700_000_300, 0), slog.LevelInfo); err != nil {
			t.Fatalf("Quarantine with RemoveAll EACCES: %v", err)
		}
		if calls := inj.removeAllCalls.Load(); calls != 1 {
			t.Fatalf("RemoveAll on idx2-2-200 called %d times, want 1", calls)
		}
		// idx2-1-100 MUST still have been pruned even though idx2-2-200 failed with EACCES!
		if _, err := baseFS.Stat("/idx2.quarantine/idx2-1-100"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected idx2-1-100 to be pruned after skipping EACCES on idx2-2-200, stat err=%v", err)
		}
	})
}

type selectiveQuarSizeVFS struct {
	*errInjectVFS
	quarPrefix  string
	quarPrefix2 string
}

func (s *selectiveQuarSizeVFS) Stat(name string) (vfs.FileInfo, error) {
	fi, err := s.FS.Stat(name)
	if err != nil {
		return nil, err
	}
	if (strings.HasPrefix(name, s.quarPrefix) || strings.HasPrefix(name, s.quarPrefix2)) && !fi.IsDir() {
		return fakeSizeFileInfo{FileInfo: fi, size: s.fakeFileSize}, nil
	}
	return fi, nil
}

// ============================================================================
// 10. a transient ColdIndex GetItem error inside Apply is retried.  it does
//     not fence the shard or set UnhealthyError, also after many failures.
// ============================================================================

type transientGetItemColdIndex struct {
	ColdIndex
	failRemaining atomic.Int32
	err           error
}

func (c *transientGetItemColdIndex) GetItem(itemHash queue.ItemKey, maxValidEpoch uint64, abortedEpochs []EpochRange) (ColdIndexEntry, bool, error) {
	if c.failRemaining.Add(-1) >= 0 {
		return ColdIndexEntry{}, false, c.err
	}
	return c.ColdIndex.GetItem(itemHash, maxValidEpoch, abortedEpochs)
}

func (c *transientGetItemColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, abortedEpochs []EpochRange) ([]ColdItemLookupResult, error) {
	if len(itemKeys) > 0 && c.failRemaining.Add(-1) >= 0 {
		return nil, c.err
	}
	return c.ColdIndex.GetItemsBatch(itemKeys, maxValidEpoch, abortedEpochs)
}

func TestTransientColdIdxReadInApplyRetriesWithoutFatalFence(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9191)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:     sim.NewSimFS(sim.NewRand(9192)),
		Clock:  clk,
		SyncIO: false,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = coldStore.Close() }()

	idx := &transientGetItemColdIndex{
		ColdIndex: NewMemColdIndex(),
		err:       ErrColdIndexDraining,
	}

	sh, err := OpenShard(ctx, ShardOptions{
		WAL:            w,
		ShardID:        91,
		VShard:         91,
		Clock:          clk,
		Cold:           coldStore,
		ColdIndex:      idx,
		RecordType:     DefaultQueueRecordType,
		Term:           1,
		DeferApply:     true,
		CommitTracking: true,
		ArenaMaxBytes:  64 << 10,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	// Seed a far-future item (beyond L0 horizon) so spill moves it into cold
	// storage (coldItemCount > 0) and applyMutateItemByIDLocked exercises
	// lookupLiveColdItemErr -> coldIdx.GetItem.
	ptr := makePtr(1, 1, 9101)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	payload := bytes.Repeat([]byte("c"), 1024)
	enqMuts := []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		ItemID:     []byte("cold-seed"),
		ItemIDHash: queue.HashItemID([]byte("cold-seed")),
		GroupID:    gid,
		AtMS:       clk.NowMS() + 10*60*1000,
		NowMS:      clk.NowMS(),
		Payload:    payload,
	}}
	seedBytes := AppendMutations(nil, enqMuts)
	h1 := wal.NextPrefixHash(0, 1, 1, DefaultQueueRecordType, seedBytes)
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{{
		ShardID: 91, LSN: 1, Term: 1, Type: DefaultQueueRecordType, Payload: seedBytes, PrefixHash: h1,
	}}, 1); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit seed: %v", err)
	}
	if err := sh.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext seed: %v", err)
	}
	if err := sh.PersistCommit(1); err != nil {
		t.Fatalf("PersistCommit: %v", err)
	}
	if err := sh.Table().spillForArenaHeadroom(); err != nil {
		t.Fatalf("spillForArenaHeadroom: %v", err)
	}
	if sh.Table().coldItemCount.Load() == 0 {
		// Force cold spill directly if headroom wasn't tight enough.
		if _, _, err := sh.Table().SpillAndCheckpoint(ctx, 1); err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
	}
	if sh.Table().coldItemCount.Load() == 0 {
		t.Fatalf("expected cold item after spill")
	}

	// Inject 2 transient coldIdx.GetItem errors on the next MutateItemByID delete apply!
	idx.failRemaining.Store(2)
	delBytes := AppendMutations(nil, []Mutation{{
		Op:           OpMutateItemByID,
		ItemIDHash:   queue.HashItemID([]byte("cold-seed")),
		MutateDelete: true,
		NowMS:        clk.NowMS(),
	}})
	h2 := wal.NextPrefixHash(h1, 1, 2, DefaultQueueRecordType, delBytes)
	if err := sh.ApplyReplicatedWithCommit([]wal.Record{{
		ShardID: 91, LSN: 2, Term: 1, Type: DefaultQueueRecordType, Payload: delBytes, PrefixHash: h2,
	}}, 2); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit del: %v", err)
	}

	// Shard must NOT latch UnhealthyError on transient coldIdx read errors,
	// and the background applier must retry and converge to AppliedLSN == 2.
	deadline := time.Now().Add(3 * time.Second)
	for sh.AppliedLSN() < 2 && time.Now().Before(deadline) {
		if uerr := sh.UnhealthyError(); uerr != nil {
			t.Fatalf("transient coldIdx GetItem error poisoned UnhealthyError: %v", uerr)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if remaining := idx.failRemaining.Load(); remaining >= 0 {
		t.Fatalf("expected both cold reads to fail and a retry to succeed, remaining %d", remaining)
	}
	if sh.AppliedLSN() != 2 {
		t.Fatalf("AppliedLSN = %d, want 2 (applier did not recover from transient coldIdx read error)", sh.AppliedLSN())
	}
	if uerr := sh.UnhealthyError(); uerr != nil {
		t.Fatalf("UnhealthyError after recovery = %v, want nil", uerr)
	}
	if sh.Table().LastApplyError() != nil {
		t.Fatalf("LastApplyError after recovery = %v, want nil", sh.Table().LastApplyError())
	}
}
