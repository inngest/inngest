package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type clockDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c clockDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func newTestClaimWorkEnv(t *testing.T, start time.Time) (*sim.SimClock, *ReadyHub, *Table, ClaimWorkDeps) {
	t.Helper()
	clk := sim.NewSimClock(start)
	hub := NewReadyHub(clk, 64, 4)
	t.Cleanup(hub.Close)

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      ll,
		Clock:    clk,
		Observer: hub,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	t.Cleanup(func() { _ = tbl.Close() })
	ll.BindTable(tbl)
	tbl.SyncReadyHub(hub)

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}
	return clk, hub, tbl, deps
}

func waitForHubWaiters(t *testing.T, hub *ReadyHub, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for hub.WaiterCount() < want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := hub.WaiterCount(); got < want {
		t.Fatalf("WaiterCount = %d, want >= %d", got, want)
	}
}

func TestClaimWorkImmediateAndParkWake(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	clk, hub, tbl, deps := newTestClaimWorkEnv(t, baseTime)

	ptr := testReadyHubPtr(1, 1)
	var owner [16]byte
	owner[0] = 0xAA

	// 1. Immediate claim when due work is already present.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("imm-1"),
		AtMS:    clk.NowMS(),
		Payload: []byte("payload-1"),
	}); err != nil {
		t.Fatalf("Enqueue imm-1: %v", err)
	}

	resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		OwnerID:     owner,
		ClientID:    "worker-1",
		MaxItems:    4,
		Provisional: true,
		LeaseTTLMS:  queue.DefaultProvisionalTTLMS,
		MaxWait:     time.Second,
	})
	if err != nil {
		t.Fatalf("RunClaimWork immediate: %v", err)
	}
	if resp.Pointer != ptr || len(resp.Items) != 1 || string(resp.Items[0].ItemID) != "imm-1" {
		t.Fatalf("unexpected immediate resp: %+v", resp)
	}
	if resp.Items[0].ClientID != "worker-1" || !resp.Items[0].Provisional {
		t.Fatalf("expected provisional claim for worker-1, got %+v", resp.Items[0])
	}
	// Confirm the provisional lease so ptr is no longer deferred awaitingConfirm.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: resp.Items[0].ItemIDHash,
		LeaseToken: resp.Items[0].LeaseToken,
		LeaseTTLMS: queue.DefaultLeaseTTLMS,
		ClientID:   "worker-1",
	}); err != nil {
		t.Fatalf("ConfirmLease imm-1: %v", err)
	}

	// 2. Parked RunClaimWork wakes immediately when an item is enqueued (OnReadyEvent).
	type result struct {
		resp queue.ClaimWorkResp
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		r, e := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			OwnerID:     owner,
			ClientID:    "worker-2",
			MaxItems:    2,
			Provisional: true,
			LeaseTTLMS:  queue.DefaultProvisionalTTLMS,
			MaxWait:     4 * time.Second,
		})
		resCh <- result{resp: r, err: e}
	}()

	waitForHubWaiters(t, hub, 1)

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("wake-1"),
		AtMS:    clk.NowMS(),
		Payload: []byte("payload-wake"),
	}); err != nil {
		t.Fatalf("Enqueue wake-1: %v", err)
	}

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("RunClaimWork wake err: %v", res.err)
		}
		if len(res.resp.Items) != 1 || string(res.resp.Items[0].ItemID) != "wake-1" {
			t.Fatalf("unexpected wake resp: %+v", res.resp)
		}
		if res.resp.Pointer != ptr {
			t.Fatalf("Pointer = %+v, want %+v", res.resp.Pointer, ptr)
		}
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: res.resp.Items[0].ItemIDHash,
			LeaseToken: res.resp.Items[0].LeaseToken,
			LeaseTTLMS: queue.DefaultLeaseTTLMS,
			ClientID:   "worker-2",
		}); err != nil {
			t.Fatalf("ConfirmLease wake-1: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked RunClaimWork did not wake after Enqueue")
	}

	// 3. Future item scheduled within MaxWait wakes when SimClock advances to its AtMS.
	futureAtMS := clk.NowMS() + 300
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("future-1"),
		AtMS:    futureAtMS,
		Payload: []byte("payload-future"),
	}); err != nil {
		t.Fatalf("Enqueue future-1: %v", err)
	}

	go func() {
		r, e := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			OwnerID:     owner,
			ClientID:    "worker-3",
			MaxItems:    1,
			Provisional: false,
			MaxWait:     time.Second,
		})
		resCh <- result{resp: r, err: e}
	}()

	waitForHubWaiters(t, hub, 1)
	clk.Advance(300 * time.Millisecond)

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("RunClaimWork future wake err: %v", res.err)
		}
		if len(res.resp.Items) != 1 || string(res.resp.Items[0].ItemID) != "future-1" {
			t.Fatalf("unexpected future resp: %+v", res.resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked RunClaimWork did not claim future item after SimClock.Advance")
	}
}

func TestClaimWorkNonceReplayAndExpiry(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)
	clk, _, tbl, deps := newTestClaimWorkEnv(t, baseTime)

	replay := NewClaimWorkReplayCache(4)
	deps.Replay = replay

	ptr := testReadyHubPtr(2, 1)
	for i := 1; i <= 3; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("item-%d", i)),
			AtMS:    clk.NowMS() + int64(i-1),
			Payload: []byte(fmt.Sprintf("payload-%d", i)),
		}); err != nil {
			t.Fatalf("Enqueue item-%d: %v", i, err)
		}
	}

	var owner [16]byte
	owner[0] = 0x11

	req1 := queue.ClaimWorkReq{
		OwnerID:     owner,
		Seq:         1,
		ClientID:    "w1",
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  queue.DefaultProvisionalTTLMS, // 2000ms
		LookaheadMS: 100,
		MaxWait:     time.Second,
	}
	first, err := RunClaimWork(ctx, deps, req1)
	if err != nil {
		t.Fatalf("first RunClaimWork: %v", err)
	}
	if len(first.Items) != 1 || string(first.Items[0].ItemID) != "item-1" {
		t.Fatalf("first resp = %+v, want item-1", first)
	}
	origToken := first.Items[0].LeaseToken
	origExpMS := first.Items[0].LeaseExpiresAtMS
	if origExpMS != clk.NowMS()+queue.DefaultProvisionalTTLMS {
		t.Fatalf("LeaseExpiresAtMS = %d, want %d", origExpMS, clk.NowMS()+queue.DefaultProvisionalTTLMS)
	}

	// mutate caller's slice to ensure replay cache contains an independent copy.
	first.Items[0].Payload[0] = 'X'
	first.Items[0].LeaseToken = 0

	// Retry with same (OwnerID, Seq) while >= DefaultClaimWorkReplayMinRemainingMS
	// (200ms) remains: returns identical item & LeaseToken without double-claiming item-2!
	clk.Advance(time.Duration(queue.DefaultProvisionalTTLMS-queue.DefaultClaimWorkReplayMinRemainingMS) * time.Millisecond) // exactly 200ms remaining
	retry, err := RunClaimWork(ctx, deps, req1)
	if err != nil {
		t.Fatalf("retry RunClaimWork: %v", err)
	}
	if len(retry.Items) != 1 ||
		string(retry.Items[0].ItemID) != "item-1" ||
		retry.Items[0].LeaseToken != origToken ||
		string(retry.Items[0].Payload) != "payload-1" {
		t.Fatalf("retry resp = %+v, want cloned item-1 with token %d", retry, origToken)
	}
	if st := tbl.Stats(); st.InProgCount != 1 {
		t.Fatalf("InProgCount = %d after replay hit, want 1 (must not double-claim)", st.InProgCount)
	}

	// Confirm item-1 (matching the real provisional ClaimWork -> ConfirmLease flow)
	// so ptr exits awaitingConfirm once the replay entry enters near-expiry.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: retry.Items[0].ItemIDHash,
		LeaseToken: retry.Items[0].LeaseToken,
		LeaseTTLMS: queue.DefaultLeaseTTLMS,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("ConfirmLease item-1: %v", err)
	}

	// Advance 1ms so only 199ms remains (< DefaultClaimWorkReplayMinRemainingMS):
	// near-expiry entry is rejected and evicted, and the retry claims fresh work (item-2).
	clk.Advance(time.Millisecond)
	afterExpiry, err := RunClaimWork(ctx, deps, req1)
	if err != nil {
		t.Fatalf("afterExpiry RunClaimWork: %v", err)
	}
	if len(afterExpiry.Items) != 1 || string(afterExpiry.Items[0].ItemID) != "item-2" {
		t.Fatalf("afterExpiry resp = %+v, want item-2", afterExpiry)
	}
	if afterExpiry.Items[0].LeaseToken == origToken {
		t.Fatal("expected new LeaseToken after replay expiry")
	}
	// Confirm item-2's provisional lease so ptr is selectable again after Clear().
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: afterExpiry.Items[0].ItemIDHash,
		LeaseToken: afterExpiry.Items[0].LeaseToken,
		LeaseTTLMS: queue.DefaultLeaseTTLMS,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("ConfirmLease item-2: %v", err)
	}

	// Replay.Clear() invalidates cached entries immediately (e.g. on Fence / ResetFromSnapshot).
	if replay.Len() != 1 {
		t.Fatalf("replay.Len() = %d, want 1", replay.Len())
	}
	replay.Clear()
	if replay.Len() != 0 {
		t.Fatalf("replay.Len() after Clear = %d, want 0", replay.Len())
	}

	// Same (OwnerID, Seq) after Clear() misses cache and claims item-3.
	afterClear, err := RunClaimWork(ctx, deps, req1)
	if err != nil {
		t.Fatalf("afterClear RunClaimWork: %v", err)
	}
	if len(afterClear.Items) != 1 || string(afterClear.Items[0].ItemID) != "item-3" {
		t.Fatalf("afterClear resp = %+v, want item-3", afterClear)
	}

	// Verify bounded eviction in ClaimWorkReplayCache (maxEntries = 4).
	nowMS := clk.NowMS()
	replay.Clear()
	for seq := uint64(1); seq <= 6; seq++ {
		replay.Record(
			ClaimWorkNonceKey{OwnerID: owner, Seq: seq},
			queue.ClaimWorkResp{
				Pointer: ptr,
				Items:   []queue.ClaimedItem{{ItemID: []byte(fmt.Sprintf("k-%d", seq)), LeaseToken: seq}},
			},
			nowMS+1000,
			nowMS,
		)
	}
	if replay.Len() != 4 {
		t.Fatalf("replay.Len() = %d, want capped at 4", replay.Len())
	}
	if _, ok := replay.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 1}, nowMS); ok {
		t.Fatal("expected oldest entry seq=1 to be evicted")
	}
	if _, ok := replay.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: 2}, nowMS); ok {
		t.Fatal("expected second-oldest entry seq=2 to be evicted")
	}
	for seq := uint64(3); seq <= 6; seq++ {
		got, ok := replay.Lookup(ClaimWorkNonceKey{OwnerID: owner, Seq: seq}, nowMS)
		if !ok || len(got.Items) != 1 || got.Items[0].LeaseToken != seq {
			t.Fatalf("expected seq=%d to remain cached, got (%+v, ok=%v)", seq, got, ok)
		}
	}
}

func TestClaimWorkFenceChAbortsParkedCall(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	clk, hub, _, deps := newTestClaimWorkEnv(t, baseTime)

	fenceCh := make(chan struct{})
	deps.FenceCh = fenceCh

	// 1. Park RunClaimWork, then close FenceCh + Hub.WakeAll() -> immediate ErrFenced.
	errCh := make(chan error, 1)
	go func() {
		_, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  queue.MaxClaimWorkParkSlice,
		})
		errCh <- err
	}()

	waitForHubWaiters(t, hub, 1)

	close(fenceCh)
	hub.WakeAll()

	select {
	case err := <-errCh:
		if !errors.Is(err, queue.ErrFenced) {
			t.Fatalf("RunClaimWork after FenceCh close = %v, want ErrFenced", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parked RunClaimWork did not abort promptly on FenceCh close")
	}

	// 2. Pre-closed FenceCh returns ErrFenced even when a replay cache hit exists.
	var owner [16]byte
	owner[0] = 0x22
	replay := NewClaimWorkReplayCache(8)
	replay.Record(
		ClaimWorkNonceKey{OwnerID: owner, Seq: 7},
		queue.ClaimWorkResp{Items: []queue.ClaimedItem{{ItemID: []byte("cached"), LeaseToken: 99}}},
		clk.NowMS()+5000,
		clk.NowMS(),
	)
	deps.Replay = replay
	if _, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		OwnerID:  owner,
		Seq:      7,
		MaxItems: 1,
		MaxWait:  time.Second,
	}); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("RunClaimWork with pre-closed FenceCh and replay entry = %v, want ErrFenced", err)
	}

	// 3. End-to-end check with real queue.Shard (WithTable + FenceCh + Fence()).
	walFS := sim.NewSimFS(sim.NewRand(6001))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	shardHub := NewReadyHub(clk, 64, 4)
	defer shardHub.Close()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:  1,
		VShard:   1,
		WAL:      w,
		Clock:    clk,
		Observer: shardHub,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	shardDeps := ClaimWorkDeps{
		Clock:     clk,
		Hub:       shardHub,
		WithTable: sh.WithTable,
		FenceCh:   sh.FenceCh(),
	}
	go func() {
		_, cErr := RunClaimWork(ctx, shardDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  queue.MaxClaimWorkParkSlice,
		})
		errCh <- cErr
	}()

	waitForHubWaiters(t, shardHub, 1)

	if _, _, _, err := sh.Fence(); err != nil {
		t.Fatalf("sh.Fence: %v", err)
	}
	shardHub.WakeAll()

	select {
	case err := <-errCh:
		if !errors.Is(err, queue.ErrFenced) {
			t.Fatalf("Shard RunClaimWork after sh.Fence = %v, want ErrFenced", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shard RunClaimWork did not abort promptly after sh.Fence")
	}
}

func TestClaimWorkResyncingWaitsForSyncDone(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHub(clk, 64, 4)
	defer hub.Close()

	// Create a Table WITHOUT attaching hub as Observer initially (simulating a
	// newly promoted primary whose ReadyHub is empty/stale before SyncReadyHub).
	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    ll,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	ptr := testReadyHubPtr(3, 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("synced-item-1"),
		AtMS:    clk.NowMS(),
		Payload: []byte("synced-payload"),
	}); err != nil {
		t.Fatalf("Enqueue synced-item-1: %v", err)
	}

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	// Mark hub as resyncing (during promotion).
	hub.SetResyncing(true)

	type result struct {
		resp queue.ClaimWorkResp
		err  error
	}
	resCh := make(chan result, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		r, e := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  queue.DefaultProvisionalTTLMS,
			MaxWait:     3 * time.Second,
		})
		resCh <- result{resp: r, err: e}
	}()
	<-started

	// Advance clock partway (1s < 3s) and verify RunClaimWork stays blocked on resync
	// and does NOT return empty early.
	clk.Advance(time.Second)
	select {
	case res := <-resCh:
		t.Fatalf("RunClaimWork returned prematurely while resyncing: resp=%+v err=%v", res.resp, res.err)
	case <-time.After(25 * time.Millisecond):
	}

	// Complete promotion resync: SyncReadyHub(hub) + SetResyncing(false).
	tbl.SyncReadyHub(hub)
	hub.SetResyncing(false)

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("RunClaimWork after resync err: %v", res.err)
		}
		if len(res.resp.Items) != 1 || string(res.resp.Items[0].ItemID) != "synced-item-1" {
			t.Fatalf("RunClaimWork after resync = %+v, want synced-item-1", res.resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork did not wake and claim synced item after resync completed")
	}

	// Also verify that if MaxWait expires while still resyncing, RunClaimWork
	// returns empty with nil error (never selects from a half-synced hub).
	hub.SetResyncing(true)
	resTimeoutCh := make(chan result, 1)
	go func() {
		r, e := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  200 * time.Millisecond,
		})
		resTimeoutCh <- result{resp: r, err: e}
	}()

	// Wait briefly for RunClaimWork to register its SimClock timer, then advance past 200ms.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		clk.Advance(50 * time.Millisecond)
		select {
		case res := <-resTimeoutCh:
			if res.err != nil {
				t.Fatalf("RunClaimWork resync timeout err = %v, want nil", res.err)
			}
			if len(res.resp.Items) != 0 {
				t.Fatalf("expected empty resp on resync timeout, got %+v", res.resp)
			}
			hub.SetResyncing(false)
			return
		default:
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatal("RunClaimWork did not return empty when MaxWait expired during resync")
}

func TestClaimWorkMarginAndMaxParkSlice(t *testing.T) {
	baseTime := time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)
	clk, hub, tbl, deps := newTestClaimWorkEnv(t, baseTime)

	type result struct {
		resp queue.ClaimWorkResp
		err  error
	}

	// 1. Park duration is capped at MaxClaimWorkParkSlice - DefaultClaimWorkMargin
	// when MaxWait is much larger and ctx has no deadline.
	resCh := make(chan result, 1)
	go func() {
		r, e := RunClaimWork(context.Background(), deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  30 * time.Second,
		})
		resCh <- result{resp: r, err: e}
	}()

	waitForHubWaiters(t, hub, 1)

	maxExpectedPark := queue.MaxClaimWorkParkSlice - queue.DefaultClaimWorkMargin
	clk.Advance(maxExpectedPark - time.Millisecond)
	select {
	case res := <-resCh:
		t.Fatalf("RunClaimWork returned early before MaxClaimWorkParkSlice - Margin: %+v", res)
	case <-time.After(15 * time.Millisecond):
	}
	if hub.WaiterCount() != 1 {
		t.Fatalf("WaiterCount = %d at MaxClaimWorkParkSlice-Margin-1ms, want 1", hub.WaiterCount())
	}

	clk.Advance(time.Millisecond)
	select {
	case res := <-resCh:
		if res.err != nil || len(res.resp.Items) != 0 {
			t.Fatalf("RunClaimWork at MaxClaimWorkParkSlice-Margin = (%+v, %v), want (empty, nil)", res.resp, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork did not return at MaxClaimWorkParkSlice - Margin")
	}

	// 1b. With no ctx deadline, req.MaxWait also has DefaultClaimWorkMargin subtracted
	// (200ms - 25ms = 175ms), while Margin < 0 opts out and preserves exact MaxWait.
	go func() {
		r, e := RunClaimWork(context.Background(), deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  200 * time.Millisecond,
		})
		resCh <- result{resp: r, err: e}
	}()
	waitForHubWaiters(t, hub, 1)
	clk.Advance(174 * time.Millisecond)
	select {
	case res := <-resCh:
		t.Fatalf("RunClaimWork(MaxWait=200ms) returned early at 174ms: %+v", res)
	case <-time.After(15 * time.Millisecond):
	}
	clk.Advance(time.Millisecond)
	select {
	case res := <-resCh:
		if res.err != nil || len(res.resp.Items) != 0 {
			t.Fatalf("RunClaimWork(MaxWait=200ms) = (%+v, %v), want (empty, nil)", res.resp, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork(MaxWait=200ms) did not return at 175ms")
	}

	noMarginDeps := deps
	noMarginDeps.Margin = -1
	go func() {
		r, e := RunClaimWork(context.Background(), noMarginDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  200 * time.Millisecond,
		})
		resCh <- result{resp: r, err: e}
	}()
	waitForHubWaiters(t, hub, 1)
	clk.Advance(199 * time.Millisecond)
	select {
	case res := <-resCh:
		t.Fatalf("RunClaimWork(Margin=-1, MaxWait=200ms) returned early at 199ms: %+v", res)
	case <-time.After(15 * time.Millisecond):
	}
	clk.Advance(time.Millisecond)
	select {
	case res := <-resCh:
		if res.err != nil || len(res.resp.Items) != 0 {
			t.Fatalf("RunClaimWork(Margin=-1, MaxWait=200ms) = (%+v, %v), want (empty, nil)", res.resp, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork(Margin=-1, MaxWait=200ms) did not return at 200ms")
	}

	// 2. Park duration is capped at wall-clock (ctx deadline - DefaultClaimWorkMargin)
	// even when deps.Clock is a SimClock in a different epoch.
	dlCtx := clockDeadlineContext{
		Context:  context.Background(),
		deadline: time.Now().Add(200 * time.Millisecond),
	}
	go func() {
		r, e := RunClaimWork(dlCtx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  queue.MaxClaimWorkParkSlice,
		})
		resCh <- result{resp: r, err: e}
	}()

	waitForHubWaiters(t, hub, 1)

	// Wall-clock deadline was ~200ms ahead -> park budget is ~175ms (advance
	// 150ms first to prove it is still parked, then +30ms to cross ~175ms).
	clk.Advance(150 * time.Millisecond)
	select {
	case res := <-resCh:
		t.Fatalf("RunClaimWork returned before deadline - Margin: %+v", res)
	case <-time.After(15 * time.Millisecond):
	}
	if hub.WaiterCount() != 1 {
		t.Fatalf("WaiterCount = %d at 150ms < deadline-Margin, want 1", hub.WaiterCount())
	}

	clk.Advance(30 * time.Millisecond)
	select {
	case res := <-resCh:
		if res.err != nil || len(res.resp.Items) != 0 {
			t.Fatalf("RunClaimWork at deadline-Margin = (%+v, %v), want (empty, nil)", res.resp, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork did not return at deadline - DefaultClaimWorkMargin")
	}

	// 3. Tiny or already-past wall-clock deadline (<= Margin, including negative)
	// performs ONE immediate attempt without parking (empty queue).
	for _, tc := range []struct {
		name   string
		offset time.Duration
	}{
		{name: "below_margin", offset: queue.DefaultClaimWorkMargin - 5*time.Millisecond},
		{name: "past_negative", offset: -10 * time.Millisecond},
	} {
		tinyCtx := clockDeadlineContext{
			Context:  context.Background(),
			deadline: time.Now().Add(tc.offset),
		}
		resp, err := RunClaimWork(tinyCtx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  queue.MaxClaimWorkParkSlice,
		})
		if err != nil {
			t.Fatalf("%s empty queue err = %v, want nil", tc.name, err)
		}
		if len(resp.Items) != 0 {
			t.Fatalf("%s empty queue items = %+v, want empty", tc.name, resp.Items)
		}
		if hub.WaiterCount() != 0 {
			t.Fatalf("%s WaiterCount = %d, want 0", tc.name, hub.WaiterCount())
		}
	}

	// 4. Tiny deadline (<= Margin) still claims immediately available work on its single attempt.
	tinyCtx := clockDeadlineContext{
		Context:  context.Background(),
		deadline: time.Now().Add(queue.DefaultClaimWorkMargin - 5*time.Millisecond),
	}
	ptr := testReadyHubPtr(4, 1)
	if _, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("tiny-dl-item"),
		AtMS:    clk.NowMS(),
		Payload: []byte("ok"),
	}); err != nil {
		t.Fatalf("Enqueue tiny-dl-item: %v", err)
	}
	resp, err := RunClaimWork(tinyCtx, deps, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  queue.MaxClaimWorkParkSlice,
	})
	if err != nil {
		t.Fatalf("tiny deadline ready item err = %v, want nil", err)
	}
	if len(resp.Items) != 1 || string(resp.Items[0].ItemID) != "tiny-dl-item" {
		t.Fatalf("tiny deadline ready item resp = %+v, want tiny-dl-item", resp)
	}

	// 5. RealClock + context.WithTimeout (<= Margin) also returns immediately without parking.
	realClk := sys.NewRealClock()
	realHub := NewReadyHub(realClk, 64, 4)
	defer realHub.Close()
	realLog := NewLocalLog()
	realTbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      realLog,
		Clock:    realClk,
		Observer: realHub,
	})
	if err != nil {
		t.Fatalf("NewTable real: %v", err)
	}
	defer func() { _ = realTbl.Close() }()
	realLog.BindTable(realTbl)
	realTbl.SyncReadyHub(realHub)

	realCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	startWall := time.Now()
	realResp, err := RunClaimWork(realCtx, ClaimWorkDeps{
		Clock:     realClk,
		Hub:       realHub,
		WithTable: func(fn func(*Table) error) error { return fn(realTbl) },
	}, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  queue.MaxClaimWorkParkSlice,
	})
	if err != nil {
		t.Fatalf("RealClock tiny timeout err = %v, want nil", err)
	}
	if len(realResp.Items) != 0 {
		t.Fatalf("RealClock tiny timeout items = %+v, want empty", realResp.Items)
	}
	if elapsed := time.Since(startWall); elapsed >= 15*time.Millisecond {
		t.Fatalf("RealClock tiny timeout parked for %v (should not park when deadline <= Margin)", elapsed)
	}
}

func TestClaimWorkWallAbortAndCheckPrimaryWrite(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)
	_, hub, _, deps := newTestClaimWorkEnv(t, baseTime)

	// 1. Both FenceCh and WallAbortCh set: closing WallAbortCh returns (empty, nil) with no goroutine leak.
	fenceCh := make(chan struct{})
	wallAbortCh := make(chan struct{})
	deps.FenceCh = fenceCh
	deps.WallAbortCh = wallAbortCh

	type result struct {
		resp queue.ClaimWorkResp
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		r, e := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  queue.MaxClaimWorkParkSlice,
		})
		resCh <- result{resp: r, err: e}
	}()

	waitForHubWaiters(t, hub, 1)
	close(wallAbortCh)

	select {
	case res := <-resCh:
		if res.err != nil || len(res.resp.Items) != 0 {
			t.Fatalf("WallAbortCh result = (%+v, %v), want (empty, nil)", res.resp, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork did not exit promptly on WallAbortCh close")
	}

	// 2. CheckPrimaryWrite returning an error aborts on wake.
	var primaryErr atomic.Value
	deps.WallAbortCh = nil
	deps.CheckPrimaryWrite = func() error {
		if v := primaryErr.Load(); v != nil {
			return v.(error)
		}
		return nil
	}

	go func() {
		r, e := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  queue.MaxClaimWorkParkSlice,
		})
		resCh <- result{resp: r, err: e}
	}()

	waitForHubWaiters(t, hub, 1)
	primaryErr.Store(queue.ErrFenced)
	hub.WakeAll()

	select {
	case res := <-resCh:
		if !errors.Is(res.err, queue.ErrFenced) {
			t.Fatalf("CheckPrimaryWrite wake err = %v, want ErrFenced", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunClaimWork did not abort when CheckPrimaryWrite failed on wake")
	}

	// 3. Concurrent ClaimWorkReplayCache stress test under -race.
	replay := NewClaimWorkReplayCache(32)
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var o [16]byte
			o[0] = byte(id + 1)
			for seq := uint64(1); seq <= 100; seq++ {
				key := ClaimWorkNonceKey{OwnerID: o, Seq: seq}
				replay.Record(key, queue.ClaimWorkResp{
					Items: []queue.ClaimedItem{{ItemID: []byte("x"), LeaseToken: seq}},
				}, int64(seq)+1000, int64(seq))
				_, _ = replay.Lookup(key, int64(seq))
			}
		}(g)
	}
	wg.Wait()
	if replay.Len() > 32 {
		t.Fatalf("replay.Len() = %d, exceeds maxEntries=32", replay.Len())
	}
}

func TestClaimWork_BoundedDeferralReleaseFindsDuePastFirstBatch(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 18, 19, 0, 0, 0, time.UTC)
	clk, hub, tbl, deps := newTestClaimWorkEnv(t, baseTime)
	nowMS := clk.NowMS()

	const futureCount = readyHubSelectDeferralReleaseBatch + 72 // 200 > 128 batch cap
	for i := range futureCount {
		ptr := testReadyHubPtrID(uint32(i+1), 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("fut-%d", i)),
			AtMS:    nowMS + 60_000,
		}); err != nil {
			t.Fatalf("Enqueue future %d: %v", i, err)
		}
		hub.DeferTransient(ptr, nowMS-int64(futureCount-i+10))
	}

	duePtr1 := testReadyHubPtrID(9001, 1)
	duePtr2 := testReadyHubPtrID(9002, 1)
	for idx, ptr := range []queue.PointerKey{duePtr1, duePtr2} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("due-%d", idx+1)),
			AtMS:    nowMS - 10,
		}); err != nil {
			t.Fatalf("Enqueue due %d: %v", idx+1, err)
		}
	}

	// 1. RunClaimWork with MaxWait=0 (non-blocking) must drain past the 200 future-due
	// expired deferrals and immediately claim duePtr1 without advancing SimClock.
	hub.DeferTransient(duePtr1, nowMS-2)
	hub.DeferTransient(duePtr2, nowMS-1)
	resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		MaxWait:     0,
		OwnerID:     [16]byte{1},
	})
	if err != nil {
		t.Fatalf("RunClaimWork(MaxWait=0): %v", err)
	}
	if len(resp.Items) != 1 || (resp.Pointer != duePtr1 && resp.Pointer != duePtr2) {
		t.Fatalf("RunClaimWork got (%+v, items=%d), want one of duePtr1/duePtr2", resp.Pointer, len(resp.Items))
	}

	// 2. Re-defer the 200 future pointers and the remaining due pointer; TryClaimWorkOnce
	// must also spin past the first 128-entry batch and immediately claim the remaining due item.
	remPtr := duePtr2
	if resp.Pointer == duePtr2 {
		remPtr = duePtr1
	}
	for i := range futureCount {
		hub.DeferTransient(testReadyHubPtrID(uint32(i+1), 1), nowMS-int64(futureCount-i+10))
	}
	hub.DeferTransient(remPtr, nowMS-1)

	tr, err := TryClaimWorkOnce(ctx, deps, queue.ClaimWorkReq{
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		OwnerID:     [16]byte{2},
	})
	if err != nil {
		t.Fatalf("TryClaimWorkOnce: %v", err)
	}
	if len(tr.Resp.Items) != 1 || tr.Resp.Pointer != remPtr {
		t.Fatalf("TryClaimWorkOnce got (%+v, items=%d), want %+v", tr.Resp.Pointer, len(tr.Resp.Items), remPtr)
	}
}

func TestClaimWork_ConcurrentWaitersWakeOneIfDueNoLostWakeup(t *testing.T) {
	t.Run("NonProvisionalSameAtMSCascade", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		hub := NewReadyHub(clk, 64, 4)
		defer hub.Close()

		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      ll,
			Clock:    clk,
			Observer: hub,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)
		tbl.SyncReadyHub(hub)

		deps := ClaimWorkDeps{
			Clock: clk,
			Hub:   hub,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}

		const (
			numWaiters = 8
			numItems   = 16
		)
		var (
			claimedCount atomic.Int32
			mu           sync.Mutex
			seen         = make(map[string]int, numItems)
			errCh        = make(chan error, numWaiters)
			wg           sync.WaitGroup
		)
		claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		for w := range numWaiters {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var owner [16]byte
				owner[0] = byte(id + 1)
				for claimedCount.Load() < numItems {
					resp, cErr := RunClaimWork(claimCtx, deps, queue.ClaimWorkReq{
						OwnerID:     owner,
						ClientID:    fmt.Sprintf("w-%d", id),
						MaxItems:    1,
						Provisional: false,
						LeaseTTLMS:  5000,
						MaxWait:     2 * time.Second,
					})
					if cErr != nil {
						if errors.Is(cErr, context.Canceled) {
							return
						}
						errCh <- cErr
						return
					}
					for _, it := range resp.Items {
						mu.Lock()
						seen[string(it.ItemID)]++
						mu.Unlock()
						if claimedCount.Add(1) >= numItems {
							cancel()
							return
						}
					}
				}
			}(w)
		}

		waitForHubWaiters(t, hub, numWaiters)

		// Enqueue all items with the exact same AtMS on a single pointer so only the
		// first enqueue fires an edge-triggered OnReadyEvent; WakeOneIfDue must
		// cascade wakes across all parked waiters for the remaining items.
		ptr := testReadyHubPtr(1, 1)
		sameAt := clk.NowMS() - 10
		for i := range numItems {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("same-at-%d", i)),
				AtMS:    sameAt,
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		wg.Wait()
		close(errCh)
		for cErr := range errCh {
			t.Fatalf("RunClaimWork error: %v", cErr)
		}
		if got := claimedCount.Load(); got != numItems {
			t.Fatalf("claimedCount = %d, want %d", got, numItems)
		}
		if len(seen) != numItems {
			t.Fatalf("unique claimed items = %d, want %d", len(seen), numItems)
		}
	})

	t.Run("ProvisionalMultiPointerCascade", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		hub := NewReadyHub(clk, 64, 4)
		defer hub.Close()

		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      ll,
			Clock:    clk,
			Observer: hub,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)
		tbl.SyncReadyHub(hub)

		deps := ClaimWorkDeps{
			Clock: clk,
			Hub:   hub,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}

		const (
			numWaiters = 8
			numItems   = 24
		)
		var (
			claimedCount atomic.Int32
			mu           sync.Mutex
			seen         = make(map[string]int, numItems)
			errCh        = make(chan error, numWaiters)
			wg           sync.WaitGroup
		)
		claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		for w := range numWaiters {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				var owner [16]byte
				owner[0] = byte(id + 1)
				for claimedCount.Load() < numItems {
					resp, cErr := RunClaimWork(claimCtx, deps, queue.ClaimWorkReq{
						OwnerID:     owner,
						ClientID:    fmt.Sprintf("pw-%d", id),
						MaxItems:    1,
						Provisional: true,
						LeaseTTLMS:  5000,
						MaxWait:     2 * time.Second,
					})
					if cErr != nil {
						if errors.Is(cErr, context.Canceled) {
							return
						}
						errCh <- cErr
						return
					}
					for _, it := range resp.Items {
						mu.Lock()
						seen[string(it.ItemID)]++
						mu.Unlock()
						if claimedCount.Add(1) >= numItems {
							cancel()
							return
						}
					}
				}
			}(w)
		}

		waitForHubWaiters(t, hub, numWaiters)

		nowMS := clk.NowMS()
		for i := range numItems {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: testReadyHubPtrID(uint32(i+1), 1),
				ItemID:  []byte(fmt.Sprintf("prov-%d", i)),
				AtMS:    nowMS - 10,
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}

		wg.Wait()
		close(errCh)
		for cErr := range errCh {
			t.Fatalf("RunClaimWork error: %v", cErr)
		}
		if got := claimedCount.Load(); got != numItems {
			t.Fatalf("claimedCount = %d, want %d", got, numItems)
		}
		if len(seen) != numItems {
			t.Fatalf("unique claimed items = %d, want %d", len(seen), numItems)
		}
	})
}

func TestClaimWorkReplayRecordEvictsFromHead(t *testing.T) {
	var owner [16]byte
	owner[0] = 0x42
	nowMS := int64(10_000)
	key := func(seq uint64) ClaimWorkNonceKey {
		return ClaimWorkNonceKey{
			OwnerID: owner,
			Seq:     seq,
		}
	}
	resp := func(seq uint64) queue.ClaimWorkResp {
		return queue.ClaimWorkResp{
			Items: []queue.ClaimedItem{{
				ItemID:     []byte(fmt.Sprintf("item-%04d", seq)),
				LeaseToken: seq,
			}},
		}
	}
	requirePresent := func(t *testing.T, c *ClaimWorkReplayCache, atMS int64, present []uint64, absent []uint64) {
		t.Helper()
		for _, seq := range present {
			if _, ok := c.Lookup(key(seq), atMS); !ok {
				t.Fatalf("seq %d missing, want present", seq)
			}
		}
		for _, seq := range absent {
			if _, ok := c.Lookup(key(seq), atMS); ok {
				t.Fatalf("seq %d present, want evicted", seq)
			}
		}
	}

	t.Run("entry cap evicts oldest first", func(t *testing.T) {
		c := NewClaimWorkReplayCache(4)
		for seq := uint64(1); seq <= 6; seq++ {
			c.Record(key(seq), resp(seq), nowMS+10_000, nowMS)
		}
		if c.Len() != 4 {
			t.Fatalf("Len() = %d, want 4", c.Len())
		}
		requirePresent(t, c, nowMS, []uint64{3, 4, 5, 6}, []uint64{1, 2})
	})

	t.Run("re-record moves entry to newest", func(t *testing.T) {
		c := NewClaimWorkReplayCache(3)
		for seq := uint64(1); seq <= 3; seq++ {
			c.Record(key(seq), resp(seq), nowMS+10_000, nowMS)
		}
		c.Record(key(1), resp(1), nowMS+10_000, nowMS)
		c.Record(key(4), resp(4), nowMS+10_000, nowMS)
		requirePresent(t, c, nowMS, []uint64{1, 3, 4}, []uint64{2})
	})

	t.Run("byte cap evicts oldest first", func(t *testing.T) {
		entryBytes := estimateClaimWorkRespBytes(resp(1))
		c := NewClaimWorkReplayCache(100)
		c.maxBytes = 3 * entryBytes
		for seq := uint64(1); seq <= 5; seq++ {
			c.Record(key(seq), resp(seq), nowMS+10_000, nowMS)
		}
		if c.Len() != 3 || c.TotalBytes() != 3*entryBytes {
			t.Fatalf("Len()=%d TotalBytes()=%d, want 3 and %d", c.Len(), c.TotalBytes(), 3*entryBytes)
		}
		requirePresent(t, c, nowMS, []uint64{3, 4, 5}, []uint64{1, 2})
	})

	t.Run("expired head is evicted before live entries", func(t *testing.T) {
		c := NewClaimWorkReplayCache(3)
		c.Record(key(1), resp(1), nowMS+500, nowMS)
		c.Record(key(2), resp(2), nowMS+10_000, nowMS)
		c.Record(key(3), resp(3), nowMS+10_000, nowMS)
		// at nowMS+400 seq 1 has 100ms left, which is below minRemainingMS.
		later := nowMS + 400
		c.Record(key(4), resp(4), later+10_000, later)
		if c.Len() != 3 {
			t.Fatalf("Len() = %d, want 3", c.Len())
		}
		requirePresent(t, c, later, []uint64{2, 3, 4}, []uint64{1})
	})
}

func BenchmarkClaimWorkReplayRecordAtCap(b *testing.B) {
	c := NewClaimWorkReplayCache(0)
	var owner [16]byte
	owner[0] = 0x7f
	nowMS := int64(10_000)
	resp := queue.ClaimWorkResp{
		Items: []queue.ClaimedItem{{
			ItemID:     []byte("item-bench"),
			LeaseToken: 1,
			Payload:    []byte("payload"),
		}},
	}
	seq := uint64(0)
	for ; seq < uint64(queue.DefaultClaimWorkReplayMaxEntries); seq++ {
		c.Record(ClaimWorkNonceKey{OwnerID: owner, Seq: seq}, resp, nowMS+60_000, nowMS)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		c.Record(ClaimWorkNonceKey{OwnerID: owner, Seq: seq}, resp, nowMS+60_000, nowMS)
	}
	if c.Len() != queue.DefaultClaimWorkReplayMaxEntries {
		b.Fatalf("Len() = %d, want %d", c.Len(), queue.DefaultClaimWorkReplayMaxEntries)
	}
}
