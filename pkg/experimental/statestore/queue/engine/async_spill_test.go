package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func openAsyncRealEnv(
	t *testing.T,
	seed uint64,
	mutCold func(*coldqueue.Options),
	mutShard func(*ShardOptions),
) *realEnv {
	t.Helper()
	env := openRealEnv(t, seed, mutCold, mutShard)
	tbl := env.sh.Table()
	if tbl.cold != nil && tbl.asyncSpill == nil {
		tbl.asyncSpill = newAsyncSpillWorker(tbl, defaultAsyncSpillQueueCap)
	}
	return env
}

func TestAsyncSpill_NonBlockingWhenColdGateHeld(t *testing.T) {
	ctx := context.Background()
	env := openAsyncRealEnv(t, 4101, nil, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(7, 0, 7101)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Hold coldGateMu to simulate an active checkpoint WriteCheckpoint fsync.
	tbl.coldGateMu.Lock()

	// Foreground Enqueue above K_hot=2 MUST NOT block on coldGateMu or cold I/O.
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 6; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("item-%02d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("payload"),
			}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	select {
	case err := <-done:
		if err != nil {
			tbl.coldGateMu.Unlock()
			t.Fatalf("Enqueue while coldGateMu held: %v", err)
		}
	case <-time.After(2 * time.Second):
		tbl.coldGateMu.Unlock()
		t.Fatal("foreground Enqueue blocked while coldGateMu was held")
	}

	// While coldGateMu is held, nothing has spilled yet (all 6 remain in hot HW).
	if got := tbl.Stats().ColdItemCount; got != 0 {
		tbl.coldGateMu.Unlock()
		t.Fatalf("expected ColdItemCount=0 while coldGateMu held, got %d", got)
	}

	// Release coldGateMu: background worker must immediately complete the spill
	// down to K_hot=2 without any additional foreground call.
	tbl.coldGateMu.Unlock()
	tbl.DrainAsyncSpills()

	st := tbl.Stats()
	if st.ColdItemCount != 4 || st.HotItemCount != 2 {
		t.Fatalf("expected 4 cold + 2 hot after async spill drain, got stats=%+v", st)
	}
}

func TestAsyncSpill_CommitLeaseNonBlockingWhenColdGateHeld(t *testing.T) {
	ctx := context.Background()
	env := openAsyncRealEnv(t, 4102, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	srcPtr := makePtr(7, 0, 7201)
	dstPtr := makePtr(7, 0, 7202)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 2)

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: srcPtr,
		ItemID:  []byte("seed"),
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("seed"),
	}); err != nil {
		t.Fatalf("Enqueue seed: %v", err)
	}
	claimed, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  srcPtr,
		MaxItems: 1,
	})
	if err != nil || len(claimed.Items) != 1 {
		t.Fatalf("ClaimBatch seed: items=%d err=%v", len(claimed.Items), err)
	}

	// Hold coldGateMu while CommitLease enqueues 4 next items to dstPtr (> K_hot=1).
	tbl.coldGateMu.Lock()
	done := make(chan error, 1)
	go func() {
		next := make([]queue.EnqueueReq, 4)
		for i := range next {
			next[i] = queue.EnqueueReq{
				Pointer: dstPtr,
				ItemID:  []byte(fmt.Sprintf("next-%02d", i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("next"),
			}
		}
		_, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: claimed.Items[0].ItemIDHash,
				LeaseToken: claimed.Items[0].LeaseToken,
			},
			Next: next,
		})
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			tbl.coldGateMu.Unlock()
			t.Fatalf("CommitLease while coldGateMu held: %v", err)
		}
	case <-time.After(2 * time.Second):
		tbl.coldGateMu.Unlock()
		t.Fatal("foreground CommitLease blocked while coldGateMu was held")
	}

	tbl.coldGateMu.Unlock()
	tbl.DrainAsyncSpills()

	st := tbl.Stats()
	if st.ColdItemCount != 3 || st.HotItemCount != 1 {
		t.Fatalf("expected 3 cold + 1 hot after CommitLease async spill drain, got stats=%+v", st)
	}
}

func TestAsyncSpill_DeduplicatesRapidEnqueues(t *testing.T) {
	ctx := context.Background()
	env := openAsyncRealEnv(t, 4103, nil, func(o *ShardOptions) {
		o.MaxKHot = 4
		o.MinKHot = 2
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(7, 0, 7301)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 3)

	// Hold coldGateMu so 200 rapid enqueues to the same pointer above K_hot
	// must coalesce into at most 2 ring insertions (1 popped & waiting on
	// coldGateMu + 1 deduplicated in queued).
	tbl.coldGateMu.Lock()
	const totalItems = 200
	for i := 0; i < totalItems; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("dedup-%03d", i)),
			GroupID: gid,
			AtMS:    now + int64(i),
			Payload: []byte("p"),
		}); err != nil {
			tbl.coldGateMu.Unlock()
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	enqCount := tbl.asyncSpill.enqueued.Load()
	if enqCount == 0 || enqCount > 2 {
		tbl.coldGateMu.Unlock()
		t.Fatalf("expected rapid enqueues to coalesce to 1..2 async spill entries, got %d", enqCount)
	}
	tbl.coldGateMu.Unlock()

	tbl.DrainAsyncSpills()

	st := tbl.Stats()
	if st.HotItemCount != 4 || st.ColdItemCount != totalItems-4 {
		t.Fatalf("expected 4 hot + %d cold after deduplicated spill, got stats=%+v", totalItems-4, st)
	}
}

func TestAsyncSpill_BoundedOverflowDoesNotBlock(t *testing.T) {
	ctx := context.Background()
	env := openAsyncRealEnv(t, 4104, nil, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 4)

	// Swap in a tiny-capacity worker (cap=4) to exercise bounded overflow
	// deterministically while coldGateMu is held.
	tbl.asyncSpill.beginStop()
	tbl.asyncSpill.waitStopped()
	tbl.asyncSpill = newAsyncSpillWorker(tbl, 4)

	tbl.coldGateMu.Lock()
	for p := uint64(1); p <= 16; p++ {
		ptr := makePtr(7, 0, 7400+p)
		for i := 0; i < 2; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("ovf-%d-%d", p, i)),
				GroupID: gid,
				AtMS:    now + int64(i*10),
				Payload: []byte("p"),
			}); err != nil {
				tbl.coldGateMu.Unlock()
				t.Fatalf("Enqueue ptr=%d item=%d: %v", p, i, err)
			}
		}
	}
	if dropped := tbl.asyncSpill.dropped.Load(); dropped == 0 {
		tbl.coldGateMu.Unlock()
		t.Fatal("expected bounded async spill queue to drop excess hints without blocking")
	}
	tbl.coldGateMu.Unlock()

	tbl.DrainAsyncSpills()
	// Background maintenance / headroom reclamation still spills dropped pointers cleanly.
	if err := tbl.spillForArenaHeadroom(); err != nil {
		t.Fatalf("spillForArenaHeadroom: %v", err)
	}
	st := tbl.Stats()
	if st.HotItemCount != 16 || st.ColdItemCount != 16 {
		t.Fatalf("expected 16 hot + 16 cold after headroom spill, got stats=%+v", st)
	}
}

func TestAsyncSpill_ArenaPressureFallbackPreventsSpuriousErrArenaFull(t *testing.T) {
	ctx := context.Background()
	// Tight 32 KiB Arena with ~1 KiB payloads: without synchronous
	// reserveArenaCapacity headroom fallback, rapid foreground enqueues that
	// outpace the async spill worker would hit ErrArenaFull.
	env := openAsyncRealEnv(t, 4105, nil, func(o *ShardOptions) {
		o.ArenaMaxBytes = 32 << 10
		o.MaxHotDRAMBytes = 32 << 10
		o.MaxKHot = 4
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(7, 0, 7501)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 5)
	payload := bytes.Repeat([]byte("a"), 1024)

	const totalItems = 120
	for i := 0; i < totalItems; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("tight-%03d", i)),
			GroupID: gid,
			AtMS:    now + int64(i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %d hit unexpected error under tight ArenaMaxBytes: %v", i, err)
		}
	}
	tbl.DrainAsyncSpills()

	st := tbl.Stats()
	if st.BacklogSize != totalItems || st.ColdItemCount == 0 {
		t.Fatalf("expected all %d items preserved with cold spills under tight Arena, got stats=%+v", totalItems, st)
	}
}

func TestAsyncSpill_CleanShutdownAndHotOnlyNoWorker(t *testing.T) {
	// 1. Hot-only Table (Cold == nil) must NOT spawn an async spill worker.
	hotTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Cold = nil
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	if hotTbl.asyncSpill != nil {
		t.Fatal("hot-only table must not spawn asyncSpillWorker")
	}
	hotTbl.DrainAsyncSpills() // must be a safe no-op

	// 2. Cold-enabled Table closed while spills are queued and actively running
	//    must exit cleanly with zero leaked goroutines and zero races.
	ctx := context.Background()
	beforeGoroutines := runtime.NumGoroutine()

	for iter := 0; iter < 5; iter++ {
		env := openAsyncRealEnv(t, uint64(4200+iter), nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		if tbl.asyncSpill == nil {
			t.Fatal("cold-enabled table must start asyncSpillWorker")
		}
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, uint64(iter+1))

		for p := uint64(1); p <= 8; p++ {
			ptr := makePtr(7, 0, 7600+p)
			for i := 0; i < 6; i++ {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("shut-%d-%d-%d", iter, p, i)),
					GroupID: gid,
					AtMS:    now + int64(i*10),
					Payload: []byte("payload"),
				}); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
			}
		}

		// Close immediately while async spills are queued / in flight.
		if err := env.sh.Close(); err != nil {
			t.Fatalf("Shard.Close iter %d: %v", iter, err)
		}
		env.sh = nil
		if err := env.cold.Close(); err != nil {
			t.Fatalf("cold.Close iter %d: %v", iter, err)
		}
		env.cold = nil
		if err := env.w.Close(); err != nil {
			t.Fatalf("wal.Close iter %d: %v", iter, err)
		}
		env.w = nil
	}

	// Give runtime a moment to park/reap exited worker goroutines.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= beforeGoroutines+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after closing 5 cold tables: before=%d after=%d", beforeGoroutines, runtime.NumGoroutine())
}

// ============================================================================
// P0-1 Regression: ShardEngineAdapter.WipeLocal stops oldTbl.asyncSpill BEFORE
// calling cold.WipeForInstall / coldIdx.WipeForInstall.
// ============================================================================

type wipeOrderColdIndex struct {
	*MemColdIndex
	once           sync.Once
	spillStarted   chan struct{}
	releaseSpill   chan struct{}
	wiped          atomic.Bool
	postWipeWrites atomic.Int64
}

func (w *wipeOrderColdIndex) WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error {
	if w.wiped.Load() {
		w.postWipeWrites.Add(1)
	}
	w.once.Do(func() {
		close(w.spillStarted)
		<-w.releaseSpill
	})
	if w.wiped.Load() {
		w.postWipeWrites.Add(1)
	}
	return w.MemColdIndex.WriteSpillBatch(spillEpoch, batch)
}

func (w *wipeOrderColdIndex) PutBatch(spillEpoch uint64, entries []ColdIndexEntry) error {
	if w.wiped.Load() {
		w.postWipeWrites.Add(1)
	}
	return w.MemColdIndex.PutBatch(spillEpoch, entries)
}

func (w *wipeOrderColdIndex) WipeForInstall() error {
	w.wiped.Store(true)
	return w.MemColdIndex.WipeForInstall()
}

func TestAsyncSpill_WipeLocalStopsWorkerBeforeWipeForInstall(t *testing.T) {
	ctx := context.Background()
	idx := &wipeOrderColdIndex{
		MemColdIndex: NewMemColdIndex(),
		spillStarted: make(chan struct{}),
		releaseSpill: make(chan struct{}),
	}
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		seed:        4301,
		coldIdx:     idx,
		autoPersist: true,
		tableOpts: TableOptions{
			MaxKHot:        1,
			MinKHot:        1,
			AsyncColdSpill: AsyncColdSpillEnabled,
		},
	})
	oldTbl := env.adapter.Table()
	if oldTbl == nil || oldTbl.asyncSpill == nil {
		t.Fatal("expected adapter table with active asyncSpillWorker")
	}

	ptr := makePtr(8, 0, 8101)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	for i := 0; i < 4; i++ {
		if _, err := oldTbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("wipe-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte("payload"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Wait until oldTbl.asyncSpill is actively inside WriteSpillBatch.
	select {
	case <-idx.spillStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for asyncSpillWorker to enter WriteSpillBatch")
	}

	// Start WipeLocal concurrently while oldTbl.asyncSpill is mid-spill.
	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- env.adapter.WipeLocal()
	}()

	// WipeLocal MUST wait for oldTbl.Close() (and oldTbl.asyncSpill exit)
	// BEFORE calling coldIdx.WipeForInstall().
	time.Sleep(30 * time.Millisecond)
	if idx.wiped.Load() {
		close(idx.releaseSpill)
		t.Fatal("WipeLocal called WipeForInstall BEFORE oldTbl.asyncSpill finished")
	}

	// Release the in-flight spill so oldTbl.Close() finishes and WipeLocal completes.
	close(idx.releaseSpill)
	select {
	case err := <-wipeDone:
		if err != nil {
			t.Fatalf("WipeLocal: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WipeLocal did not finish after releasing in-flight spill")
	}

	if got := idx.postWipeWrites.Load(); got != 0 {
		t.Fatalf("expected 0 post-wipe writes from old asyncSpillWorker, got %d", got)
	}
	if got := idx.MaxWrittenEpoch(); got != 0 {
		t.Fatalf("expected ColdIndex MaxWrittenEpoch=0 after WipeLocal, got %d", got)
	}
	newTbl := env.adapter.Table()
	if newTbl == nil || newTbl == oldTbl {
		t.Fatalf("expected fresh Table installed after WipeLocal, got %v", newTbl)
	}
}

// ============================================================================
// P1-2A Regression: ErrDuplicateItem for live cold duplicate takes precedence
// over ErrCanceled (matching hot/L0/inProg tier transparency).
// ============================================================================

func TestEnqueue_ColdDuplicateTakesPrecedenceOverCanceled(t *testing.T) {
	ctx := context.Background()
	fIdx := newFaultColdIndex()
	tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.ColdIndex = fIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	ptr := makePtr(8, 0, 8201)
	now := clk.NowMS()
	gLive := makeGroupIDWithTS(now, 10)
	gCanceled := makeGroupIDWithTS(now, 11)

	// Enqueue 2 items under gLive so "cold-dup-item" spills to cold storage.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("hot-head"), GroupID: gLive, AtMS: now + 10, Payload: []byte("h"),
	}); err != nil {
		t.Fatalf("Enqueue hot-head: %v", err)
	}
	rCold, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("cold-dup-item"), GroupID: gLive, AtMS: now + 20, Payload: []byte("c"),
	})
	if err != nil {
		t.Fatalf("Enqueue cold-dup-item: %v", err)
	}
	tbl.DrainAsyncSpills()
	if tbl.Stats().ColdItemCount != 1 {
		t.Fatalf("expected 1 cold item, got %+v", tbl.Stats())
	}

	// Cancel a different group gCanceled so tombstones.blocksEnqueue returns true for gCanceled.
	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{
		GroupID:    gCanceled,
		GroupScope: ptr.Scope.L4,
	}); err != nil {
		t.Fatalf("CancelGroup(gCanceled): %v", err)
	}

	// 1. Enqueue same ItemID ("cold-dup-item") under canceled gCanceled:
	//    MUST return ErrDuplicateItem with ExistingGroupID == gLive, NOT ErrCanceled!
	dupResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("cold-dup-item"), GroupID: gCanceled, AtMS: now + 30, Payload: []byte("dup"),
	})
	if !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("expected ErrDuplicateItem for live cold duplicate under canceled group, got err=%v", err)
	}
	if dupResp.ItemIDHash != rCold.ItemIDHash || dupResp.ExistingGroupID != gLive {
		t.Fatalf("unexpected duplicate resp: got %+v, want hash=%x gid=%x", dupResp, rCold.ItemIDHash, gLive)
	}

	// 2. Enqueue a brand-new unique ItemID under canceled gCanceled:
	//    MUST still return ErrCanceled!
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("fresh-canceled-item"), GroupID: gCanceled, AtMS: now + 40, Payload: []byte("x"),
	}); !errors.Is(err, queue.ErrCanceled) {
		t.Fatalf("expected ErrCanceled for unique item in canceled group, got %v", err)
	}

	// 3. ColdIndex lookup failure on the canceled path must surface the error
	//    instead of silently masking it as ErrCanceled.
	fIdx.failGetItem.Store(true)
	defer fIdx.failGetItem.Store(false)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("cold-dup-item"), GroupID: gCanceled, AtMS: now + 50, Payload: []byte("dup"),
	}); !errors.Is(err, errSimInjectedColdIdx) {
		t.Fatalf("expected injected ColdIndex error, got %v", err)
	}
}

// ============================================================================
// P1-2B Regression: Pre-existing fatal ColdIndex error fast-fails Enqueue
// without appending wasted WAL records.
// ============================================================================

func TestEnqueue_PreExistingFatalColdIndexErrorFastFailsWithoutWALAppend(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	ptr := makePtr(8, 0, 8301)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 20)

	// Populate 1 cold item so coldItemCount > 0.
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*10),
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue seed-%d: %v", i, err)
		}
	}
	tbl.DrainAsyncSpills()
	if tbl.Stats().ColdItemCount != 1 {
		t.Fatalf("expected ColdItemCount=1, got %+v", tbl.Stats())
	}

	// Latch a fatal ColdIndex storage error (e.g. EIO).
	fatalErr := fmt.Errorf("pebble disk failure: %w", syscall.EIO)
	tbl.recordColdIdxFatalErr(fatalErr)
	lsnBefore := log.LastLSN()

	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("after-fatal-unique"),
		GroupID: gid,
		AtMS:    now + 100,
		Payload: []byte("p"),
	})
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("expected pre-existing fatal ColdIndex error (EIO), got %v", err)
	}
	if got := log.LastLSN(); got != lsnBefore {
		t.Fatalf("Enqueue appended wasted WAL record despite fatal ColdIndex error: LSN %d -> %d", lsnBefore, got)
	}
}

// ============================================================================
// P1-3 Regression: Directional restoreGen check prevents stale pre-restore
// hints from wiping live post-restore hints.
// ============================================================================

func TestAsyncSpill_StaleRestoreGenDoesNotWipeNewerHints(t *testing.T) {
	tbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	w := tbl.asyncSpill
	if w == nil {
		t.Fatal("expected asyncSpillWorker")
	}

	// Hold coldGateMu and park the worker on a sentinel item OR directly test
	// enqueue generation semantics while stopping wakeups via holding w.mu?
	// Hold tbl.coldGateMu isn't enough if spillPointerAsync returns early on
	// empty pointer, so construct an isolated non-running ring worker for exact
	// unit verification of directional restoreGen transitions.
	w2 := &asyncSpillWorker{
		tbl:      tbl,
		capLimit: 16,
		lastGen:  0,
		wakeCh:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}
	w2.idleCond = sync.NewCond(&w2.mu)

	ptrGen2 := makePtr(8, 0, 8401)
	ptrStale := makePtr(8, 0, 8402)
	ptrGen3 := makePtr(8, 0, 8403)

	if !w2.enqueue(ptrGen2, 2) {
		t.Fatal("expected enqueue at restoreGen=2 to succeed")
	}
	// Stale hint from restoreGen=1 (< lastGen=2) MUST be ignored without
	// clearing ptrGen2!
	if w2.enqueue(ptrStale, 1) {
		t.Fatal("stale enqueue at restoreGen=1 must be rejected when lastGen=2")
	}
	w2.mu.Lock()
	if w2.count != 1 || w2.lastGen != 2 {
		w2.mu.Unlock()
		t.Fatalf("stale hint corrupted queue: count=%d lastGen=%d, want count=1 lastGen=2", w2.count, w2.lastGen)
	}
	if _, present := w2.queued[ptrGen2]; !present {
		w2.mu.Unlock()
		t.Fatal("stale hint wiped live post-restore ptrGen2 from queued set")
	}
	w2.mu.Unlock()

	// Strictly newer generation (restoreGen=3 > 2) MUST clear stale gen-2 hints
	// and advance lastGen to 3.
	if !w2.enqueue(ptrGen3, 3) {
		t.Fatal("expected enqueue at restoreGen=3 to succeed")
	}
	w2.mu.Lock()
	if w2.count != 1 || w2.lastGen != 3 {
		w2.mu.Unlock()
		t.Fatalf("newer gen did not reset queue: count=%d lastGen=%d, want count=1 lastGen=3", w2.count, w2.lastGen)
	}
	if _, hasOld := w2.queued[ptrGen2]; hasOld {
		w2.mu.Unlock()
		t.Fatal("ptrGen2 should have been cleared when advancing to restoreGen=3")
	}
	if _, hasNew := w2.queued[ptrGen3]; !hasNew {
		w2.mu.Unlock()
		t.Fatal("ptrGen3 missing from queued set")
	}
	w2.mu.Unlock()
}

// ============================================================================
// P1-4 Regression: AsyncColdSpillAuto enables async worker on real clocks and
// stays synchronous under deterministic *sim.SimClock (SimFS.Crash safety).
// ============================================================================

func TestAsyncSpill_AutoModeRespectsSimClockAndRealClock(t *testing.T) {
	// 1. Default (AsyncColdSpillAuto) + real clock + Cold != nil -> async worker active.
	realTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Clock = sys.NewRealClock()
	})
	if realTbl.asyncSpill == nil {
		t.Fatal("AsyncColdSpillAuto with RealClock must start asyncSpillWorker")
	}

	// 2. Default (AsyncColdSpillAuto) + *sim.SimClock + Cold != nil -> sync fallback (no background goroutine).
	simTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Clock = sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	})
	if simTbl.asyncSpill != nil {
		t.Fatal("AsyncColdSpillAuto with SimClock must disable background worker for SimFS.Crash determinism")
	}

	// 3. Explicit AsyncColdSpillEnabled + *sim.SimClock -> async worker active.
	forcedAsyncTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Clock = sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	if forcedAsyncTbl.asyncSpill == nil {
		t.Fatal("AsyncColdSpillEnabled must start asyncSpillWorker even under SimClock")
	}

	// 4. Explicit AsyncColdSpillDisabled + real clock -> sync fallback.
	forcedSyncTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Clock = sys.NewRealClock()
		o.AsyncColdSpill = AsyncColdSpillDisabled
	})
	if forcedSyncTbl.asyncSpill != nil {
		t.Fatal("AsyncColdSpillDisabled must not start asyncSpillWorker even under RealClock")
	}
}

// ============================================================================
// P2-5 Regression: runOne resets w.active via defer finishOne even on panic.
// ============================================================================

func TestAsyncSpill_PanicSafeFinishOne(t *testing.T) {
	w := &asyncSpillWorker{
		tbl:      nil, // intentional nil deref inside runOne to trigger panic
		capLimit: 4,
		wakeCh:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
	}
	w.idleCond = sync.NewCond(&w.mu)

	ptr := makePtr(8, 0, 8501)
	if !w.enqueue(ptr, 0) {
		t.Fatal("enqueue failed")
	}
	entry, ok, closed := w.popNext()
	if !ok || closed {
		t.Fatalf("popNext: ok=%v closed=%v", ok, closed)
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		w.runOne(entry)
	}()
	if !panicked {
		t.Fatal("expected nil-table panic in runOne")
	}

	// Drain MUST return immediately because deferred finishOne cleared w.active.
	done := make(chan struct{})
	go func() {
		w.drain()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("drain hung after recovered panic: w.active stuck true")
	}
}

func TestAsyncSpill_BatchHysteresisAvoidsMicroSpills(t *testing.T) {
	ctx := context.Background()
	const kHot = 32
	hyst := asyncSpillHysteresis(kHot)
	if hyst != 16 {
		t.Fatalf("asyncSpillHysteresis(%d) = %d, want 16", kHot, hyst)
	}
	if got := asyncSpillHysteresis(512); got != asyncSpillMaxHysteresis {
		t.Fatalf("asyncSpillHysteresis(512) = %d, want %d", got, asyncSpillMaxHysteresis)
	}
	if got := asyncSpillHysteresis(0); got != 1 {
		t.Fatalf("asyncSpillHysteresis(0) = %d, want 1", got)
	}

	env := openAsyncRealEnv(t, 4401, nil, func(o *ShardOptions) {
		o.MaxKHot = kHot
		o.MinKHot = kHot
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	ptr := makePtr(8, 0, 8601)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Enqueue kHot + hyst - 1 items: strictly below the hysteresis threshold,
	// so ZERO opportunistic async spills should be enqueued or executed.
	for i := 0; i < kHot+hyst-1; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("hyst-%03d", i)),
			GroupID: gid,
			AtMS:    now + int64(i),
			Payload: []byte("payload"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	tbl.DrainAsyncSpills()

	if enq := tbl.asyncSpill.enqueued.Load(); enq != 0 {
		t.Fatalf("expected 0 async spill hints below hysteresis threshold, got %d", enq)
	}
	st := tbl.Stats()
	if st.HotItemCount != int64(kHot+hyst-1) || st.ColdItemCount != 0 {
		t.Fatalf("expected %d hot + 0 cold below threshold, got stats=%+v", kHot+hyst-1, st)
	}

	// Enqueue 1 more item to hit kHot + hyst: must trigger ONE batched async
	// spill that drains all hyst excess items back down to kHot.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(fmt.Sprintf("hyst-%03d", kHot+hyst-1)),
		GroupID: gid,
		AtMS:    now + int64(kHot+hyst-1),
		Payload: []byte("payload"),
	}); err != nil {
		t.Fatalf("Enqueue threshold item: %v", err)
	}
	tbl.DrainAsyncSpills()

	if enq := tbl.asyncSpill.enqueued.Load(); enq != 1 {
		t.Fatalf("expected exactly 1 batched async spill hint at threshold, got %d", enq)
	}
	st = tbl.Stats()
	if st.HotItemCount != int64(kHot) || st.ColdItemCount != int64(hyst) {
		t.Fatalf("expected %d hot + %d cold after batched async spill, got stats=%+v", kHot, hyst, st)
	}
}
