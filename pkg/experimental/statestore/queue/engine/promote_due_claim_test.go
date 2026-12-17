package engine

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type countingColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	advanceCalls atomic.Int64
	putCalls     atomic.Int64
}

func (c *countingColdStore) PutFuture(vshard coldqueue.VShardID, items []coldqueue.ColdItem) ([]coldqueue.ColdLocHint, error) {
	c.putCalls.Add(1)
	return c.ODirectFIFOWheelStore.PutFuture(vshard, items)
}

func (c *countingColdStore) AdvanceWheelWithStats(
	ctx context.Context,
	vshard coldqueue.VShardID,
	nowMS int64,
	budget coldqueue.CascadeBudget,
	isCanceled coldqueue.ItemTombstoneCheck,
	onDue func(batch []coldqueue.ColdItem, stormMode bool) error,
) (coldqueue.AdvanceWheelStats, error) {
	c.advanceCalls.Add(1)
	return c.ODirectFIFOWheelStore.AdvanceWheelWithStats(ctx, vshard, nowMS, budget, isCanceled, onDue)
}

func openCountingColdShard(t *testing.T, seed uint64, clk sys.Clock) (*Shard, *Table, *countingColdStore, *ReadyHub) {
	t.Helper()
	ctx := context.Background()
	walFS := sim.NewSimFS(sim.NewRand(seed*19 + 3))
	coldFS := sim.NewSimFS(sim.NewRand(seed*37 + 5))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	rawCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       32 << 10,
	})
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	cc := &countingColdStore{ODirectFIFOWheelStore: rawCold}
	hub := NewReadyHub(clk, 0, 0)
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:                 31,
		VShard:                  31,
		WAL:                     w,
		Cold:                    cc,
		Clock:                   clk,
		Observer:                hub,
		MaxKHot:                 8,
		MinKHot:                 4,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
		AutoPersist:             true,
	})
	if err != nil {
		_ = rawCold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = rawCold.Close()
		_ = w.Close()
	})
	return sh, sh.Table(), cc, hub
}

type offsetRealClock struct {
	*sys.RealClock
	offsetMS atomic.Int64
}

func (c *offsetRealClock) Now() time.Time {
	return c.RealClock.Now().Add(time.Duration(c.offsetMS.Load()) * time.Millisecond)
}

func (c *offsetRealClock) NowMS() int64 {
	return c.RealClock.NowMS() + c.offsetMS.Load()
}

func TestPromoteDueForClaimScheduleSkipAndBucketEndDrain(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(base)
	sh, tbl, cc, _ := openCountingColdShard(t, 4101, clk)
	ptr := makePtr(31, 0, 9001)
	now := clk.NowMS()

	// Enqueue two items into the same L1 minute bucket (+65.200s and +65.800s -> bucket 60s)
	// plus a second L1 bucket (+125.500s -> bucket 120s), and spill them to the cold wheel.
	for i, offsetMS := range []int64{65_200, 65_800, 125_500} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("cold-item-%d", i)),
			GroupID: makeGroupIDWithTS(now+int64(i), uint64(i+1)),
			AtMS:    now + offsetMS,
			Payload: []byte("payload"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 3 || st.L0ItemCount != 0 {
		t.Fatalf("expected 3 items in cold wheel (0 L0), got stats=%+v", st)
	}

	// First PromoteDueForClaim populates coldNextPromoteMS = (bucket 60s) - 5s = now + 55_000.
	n, deferred, err := tbl.PromoteDueForClaim(ctx, now)
	if err != nil || deferred || n != 0 {
		t.Fatalf("initial PromoteDueForClaim: n=%d deferred=%v err=%v", n, deferred, err)
	}
	callsAfterInit := cc.advanceCalls.Load()
	if callsAfterInit != 1 {
		t.Fatalf("expected 1 AdvanceWheelWithStats call, got %d", callsAfterInit)
	}
	wantNext := now + 55_000
	if got := tbl.coldNextPromoteMS.Load(); got != wantNext {
		t.Fatalf("coldNextPromoteMS=%d, want %d", got, wantNext)
	}

	// Repeated claim-path calls before the 5s lookahead boundary must skip cold wheel completely.
	for step := int64(1_000); step <= 54_000; step += 5_000 {
		n, deferred, err = tbl.PromoteDueForClaim(ctx, now+step)
		if err != nil || deferred || n != 0 {
			t.Fatalf("skip call at +%dms: n=%d deferred=%v err=%v", step, n, deferred, err)
		}
	}
	if got := cc.advanceCalls.Load(); got != callsAfterInit {
		t.Fatalf("expected 0 redundant AdvanceWheelWithStats calls before deadline, got +%d", got-callsAfterInit)
	}

	// Advancing to now+55_100ms triggers L1 bucket 60s -> cascades +65.200s/+65.800s to L0
	// bucket 65s; then advancing to now+60_100ms (horizon +65.100s) aligns via
	// coldWheelBucketEndMS to +65.999s so BOTH +65.200s and +65.800s drain in ONE pass
	// with zero deferredSameBucket PutFuture re-inserts.
	clk.Advance(55*time.Second + 100*time.Millisecond)
	n, deferred, err = tbl.PromoteDueForClaim(ctx, clk.NowMS())
	if err != nil || deferred || n != 0 {
		t.Fatalf("cascade L1->L0 at +55.1s: n=%d deferred=%v err=%v", n, deferred, err)
	}
	if got := tbl.coldNextPromoteMS.Load(); got != now+60_000 {
		t.Fatalf("coldNextPromoteMS for L0 1s bucket 65s=%d, want %d", got, now+60_000)
	}
	clk.Advance(5 * time.Second)
	putsBefore := cc.putCalls.Load()
	n, deferred, err = tbl.PromoteDueForClaim(ctx, clk.NowMS())
	if err != nil || deferred || n != 2 {
		t.Fatalf("promote L0 1s edge bucket: n=%d deferred=%v err=%v", n, deferred, err)
	}
	if got := cc.putCalls.Load(); got != putsBefore {
		t.Fatalf("expected 0 PutFuture re-inserts on 1s edge bucket, got +%d", got-putsBefore)
	}
	if got := tbl.coldNextPromoteMS.Load(); got != now+115_000 {
		t.Fatalf("coldNextPromoteMS after first bucket=%d, want %d", got, now+115_000)
	}

	// Advance past the second bucket (+125.5s) -> wheel becomes empty -> caches MaxInt64.
	clk.Advance(65 * time.Second)
	n, deferred, err = tbl.PromoteDueForClaim(ctx, clk.NowMS())
	if err != nil || deferred || n != 1 {
		t.Fatalf("promote final bucket: n=%d deferred=%v err=%v", n, deferred, err)
	}
	if got := tbl.coldNextPromoteMS.Load(); got != math.MaxInt64 {
		t.Fatalf("coldNextPromoteMS on empty wheel=%d, want MaxInt64", got)
	}
	callsEmpty := cc.advanceCalls.Load()
	if n, deferred, err = tbl.PromoteDueForClaim(ctx, clk.NowMS()+10_000); err != nil || deferred || n != 0 {
		t.Fatalf("empty wheel skip: n=%d deferred=%v err=%v", n, deferred, err)
	}
	if got := cc.advanceCalls.Load(); got != callsEmpty {
		t.Fatalf("expected 0 AdvanceWheelWithStats calls on empty wheel, got +%d", got-callsEmpty)
	}

	// Enqueuing + spilling a new cold-wheel item must invalidate coldNextPromoteMS back to 0.
	curNow := clk.NowMS()
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("cold-item-after-empty"),
		GroupID: makeGroupIDWithTS(curNow+10, 99),
		AtMS:    curNow + 70_000,
		Payload: []byte("payload"),
	}); err != nil {
		t.Fatalf("Enqueue after empty: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint after empty: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 1 || st.L0ItemCount != 0 {
		t.Fatalf("expected 1 cold item after spill, got %+v", st)
	}
	if got := tbl.coldNextPromoteMS.Load(); got != 0 {
		t.Fatalf("expected PutFuture to reset coldNextPromoteMS=0, got %d", got)
	}
	clk.Advance(70 * time.Second)
	n, deferred, err = tbl.PromoteDueForClaim(ctx, clk.NowMS())
	if err != nil || deferred || n != 1 {
		t.Fatalf("promote after reset: n=%d deferred=%v err=%v", n, deferred, err)
	}
}

func TestPromoteDueForClaimTryLockNonBlockingAndWakeBound(t *testing.T) {
	ctx := context.Background()
	clk := &offsetRealClock{RealClock: sys.NewRealClock()}
	sh, tbl, _, hub := openCountingColdShard(t, 4102, clk)
	ptr := makePtr(31, 0, 9002)
	now := clk.NowMS()

	// Enqueue an item (>60s), spill it into the cold wheel, then advance the offset
	// real clock past atMS so the item is due in cold wheel AND claimable in ClaimBatch.
	atMS := now + 62_000
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("deferred-cold-item"),
		GroupID: makeGroupIDWithTS(now, 1),
		AtMS:    atMS,
		Payload: []byte("hello"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 1 || st.L0ItemCount != 0 {
		t.Fatalf("expected 1 cold wheel item, got %+v", st)
	}
	clk.offsetMS.Store(65_000)
	curNow := clk.NowMS()

	// Hold coldGateMu to simulate a non-promoter (e.g. WriteCheckpoint) holding the gate.
	tbl.coldGateMu.Lock()

	n, deferred, err := tbl.PromoteDueForClaim(ctx, curNow)
	if err != nil || n != 0 || !deferred {
		tbl.coldGateMu.Unlock()
		t.Fatalf("PromoteDueForClaim under coldGateMu contention: n=%d deferred=%v err=%v", n, deferred, err)
	}

	// TryClaimWorkOnce must bound NextWakeMS to <= nowMS + claimWorkOverflowRetryMS instead of 0.
	deps := ClaimWorkDeps{
		Hub:    hub,
		Clock:  clk,
		Margin: -1,
		WithTable: func(fn func(*Table) error) error {
			return sh.WithTable(fn)
		},
	}
	tryRes, err := TryClaimWorkOnce(ctx, deps, queue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 5000,
	})
	if err != nil {
		tbl.coldGateMu.Unlock()
		t.Fatalf("TryClaimWorkOnce: %v", err)
	}
	if len(tryRes.Resp.Items) != 0 {
		tbl.coldGateMu.Unlock()
		t.Fatalf("expected 0 items while coldGateMu held, got %d", len(tryRes.Resp.Items))
	}
	if tryRes.NextWakeMS == 0 || tryRes.NextWakeMS > clk.NowMS()+claimWorkOverflowRetryMS+50 {
		tbl.coldGateMu.Unlock()
		t.Fatalf("TryClaimWorkOnce NextWakeMS=%d, want bounded retry near nowMS+10ms (%d)", tryRes.NextWakeMS, curNow+claimWorkOverflowRetryMS)
	}

	// RunClaimWork must wake promptly once coldGateMu is released after 25ms, rather than
	// parking for the full 2s MaxWait (since releasing coldGateMu emits no ReadyEvent).
	doneCh := make(chan queue.ClaimWorkResp, 1)
	errCh := make(chan error, 1)
	start := time.Now()
	go func() {
		resp, rErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:   1,
			MaxWait:    2 * time.Second,
			LeaseTTLMS: 5000,
		})
		if rErr != nil {
			errCh <- rErr
			return
		}
		doneCh <- resp
	}()

	time.Sleep(25 * time.Millisecond)
	tbl.coldGateMu.Unlock()

	select {
	case rErr := <-errCh:
		t.Fatalf("RunClaimWork error: %v", rErr)
	case resp := <-doneCh:
		elapsed := time.Since(start)
		if len(resp.Items) != 1 || string(resp.Items[0].ItemID) != "deferred-cold-item" {
			t.Fatalf("RunClaimWork unexpected items: %+v", resp.Items)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("RunClaimWork took %v after coldGateMu release (expected prompt retry <= 500ms)", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("RunClaimWork stalled waiting for cold item after coldGateMu release")
	}
}

func TestPromoteDueForClaimScheduleUnknownFailSafe(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(4103))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// fakeColdQueueStore implements ColdMaintenanceStore with ScheduleKnown=false, HasNextBucket=false.
	fc := newFakeColdQueueStore()
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:                 32,
		VShard:                  32,
		WAL:                     w,
		Cold:                    fc,
		Clock:                   clk,
		MaxKHot:                 8,
		MinKHot:                 4,
		DefaultProvisionalTTLMS: 1000,
		DefaultLeaseTTLMS:       5000,
		AutoPersist:             true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() { _ = sh.Close() })
	tbl := sh.Table()
	ptr := makePtr(32, 0, 9003)
	now := clk.NowMS()

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("fake-cold-future"),
		GroupID: makeGroupIDWithTS(now, 1),
		AtMS:    now + 70_000,
		Payload: []byte("must-not-strand"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 1 || st.L0ItemCount != 0 {
		t.Fatalf("expected 1 cold item on fake store, got %+v", st)
	}

	// Calling PromoteDueForClaim early must NOT cache MaxInt64 because ScheduleKnown=false.
	n, deferred, err := tbl.PromoteDueForClaim(ctx, now)
	if err != nil || deferred || n != 0 {
		t.Fatalf("early PromoteDueForClaim: n=%d deferred=%v err=%v", n, deferred, err)
	}
	if got := tbl.coldNextPromoteMS.Load(); got != 0 {
		t.Fatalf("expected coldNextPromoteMS=0 when ScheduleKnown=false, got %d", got)
	}

	// Advancing to due time must still promote via PromoteDueForClaim.
	clk.Advance(70 * time.Second)
	n, deferred, err = tbl.PromoteDueForClaim(ctx, clk.NowMS())
	if err != nil || deferred || n != 1 {
		t.Fatalf("due PromoteDueForClaim with fakeColdQueueStore: n=%d deferred=%v err=%v", n, deferred, err)
	}
}

func TestPromoteDueForClaimL2CascadeBudgetHitDoesNotThrottle(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(4104))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	store, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       32 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := clk.NowMS()
	// Place 6 items in L2 (> 1h out, e.g. +70m). At +66m they are within L2's 5m
	// pre-cascade window (cascade L2->L1) while NOT yet due for promotion to head.
	ptr := makePtr(33, 0, 9004)
	items := make([]coldqueue.ColdItem, 6)
	for i := range items {
		id := []byte(fmt.Sprintf("l2-item-%d", i))
		items[i] = coldqueue.ColdItem{
			ItemIDHash:  queue.HashItemID(id),
			GroupID:     makeGroupIDWithTS(now+int64(i), uint64(i+1)),
			PointerHash: ptr.PointerHash(),
			AtMS:        now + int64(70*time.Minute/time.Millisecond),
			EnqueueLSN:  uint64(i + 1),
			LastMutLSN:  uint64(i + 1),
			ItemID:      id,
			Payload:     []byte("p"),
		}
	}
	if _, err := store.PutFuture(33, items); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}

	// Advance at +66m with MaxItems=2: L2->L1 hits cascade budget with Promoted==0.
	advNow := now + int64(66*time.Minute/time.Millisecond)
	stats, err := store.AdvanceWheelWithStats(
		ctx, 33, advNow,
		coldqueue.CascadeBudget{MaxItems: 2, PromoteDeadlineMS: coldWheelBucketEndMS(advNow + L0ImmediateHorizonMS)},
		nil,
		func(batch []coldqueue.ColdItem, stormMode bool) error { return nil },
	)
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats: %v", err)
	}
	if !stats.ScheduleKnown {
		t.Fatalf("expected ScheduleKnown=true, got %+v", stats)
	}
	if !stats.BudgetHit {
		t.Fatalf("expected BudgetHit=true when L2->L1 cascade hits MaxItems, got %+v", stats)
	}
	if stats.Promoted != 0 {
		t.Fatalf("expected Promoted=0 during pre-cascade, got %d", stats.Promoted)
	}
}

func TestColdWheelBucketEndMSBoundaries(t *testing.T) {
	cases := []struct {
		in   int64
		want int64
	}{
		{0, 999},
		{1, 999},
		{999, 999},
		{1000, 1999},
		{-1, -1},
		{-1000, -1},
		{-1001, -1001},
		{math.MaxInt64, math.MaxInt64},
		{math.MaxInt64 - 500, math.MaxInt64},
	}
	for _, tc := range cases {
		if got := coldWheelBucketEndMS(tc.in); got != tc.want {
			t.Errorf("coldWheelBucketEndMS(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
