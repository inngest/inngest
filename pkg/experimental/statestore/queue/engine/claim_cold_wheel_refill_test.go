package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/stretchr/testify/require"
)

// wheelFutureMS is far enough ahead that a checkpoint spills the item from L0
// to the cold timing wheel.
const wheelFutureMS = int64(10 * time.Minute / time.Millisecond)

type ptrColdState struct {
	resident  bool
	hw        int
	cold      int64
	wheel     int64
	inTransit int64
}

func readPtrColdState(tbl *Table, ptr queue.PointerKey) ptrColdState {
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	defer st.mu.Unlock()
	ps := st.ptrs[ptr]
	if ps == nil {
		return ptrColdState{}
	}
	return ptrColdState{
		resident:  true,
		hw:        ps.hw.Len(),
		cold:      ps.coldCount,
		wheel:     ps.coldWheelCount,
		inTransit: ps.inTransitCount,
	}
}

func refillGateCount(tbl *Table) uint64 {
	return tbl.ColdGateStats().Phases[ColdGateWaitRefill].Count
}

func enqueueItemAt(t *testing.T, tbl *Table, ptr queue.PointerKey, id string, atMS int64) {
	t.Helper()
	_, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(id),
		GroupID: makeGroupIDWithTS(atMS, 1),
		AtMS:    atMS,
		Payload: []byte("payload-" + id),
	})
	require.NoError(t, err, "Enqueue %s", id)
}

// enqueueWheelItems enqueues n items that are due wheelFutureMS from now.  a
// checkpoint later moves them to the cold timing wheel.
func enqueueWheelItems(t *testing.T, tbl *Table, ptr queue.PointerKey, nowMS int64, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		enqueueItemAt(t, tbl, ptr, fmt.Sprintf("wheel-%d", i), nowMS+wheelFutureMS+int64(i))
	}
}

// claimAndAckAll claims one item at a time until the pointer returns no item
// and returns the claimed item IDs in claim order.
func claimAndAckAll(t *testing.T, tbl *Table, ptr queue.PointerKey) []string {
	t.Helper()
	ctx := context.Background()
	var got []string
	for i := 0; i < 1000; i++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 1,
			ClientID: "w",
		})
		require.NoError(t, err)
		if len(resp.Items) == 0 {
			return got
		}
		it := resp.Items[0]
		got = append(got, string(it.ItemID))
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
		}))
	}
	t.Fatalf("claim loop did not end, got %v", got)
	return nil
}

// a pointer with only future cold wheel items has nothing a refill can pop.
// the claim must not lock coldGateMu, and it must still return due hot items.
func TestClaimBatchSkipsRefillForFutureColdWheelItems(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, _, _ := openHookColdEnv(t, 7301, nil, nil)
	ptr := makePtr(3, 0, 7301)
	now := clk.NowMS()

	enqueueWheelItems(t, tbl, ptr, now, 3)
	_, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ptrColdState{
		resident: true,
		cold:     3,
		wheel:    3,
	}, readPtrColdState(tbl, ptr))

	before := refillGateCount(tbl)
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 10,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Empty(t, resp.Items)
	require.Equal(t, before, refillGateCount(tbl), "claim on a cold wheel only pointer locked coldGateMu for a refill")

	enqueueItemAt(t, tbl, ptr, "hot-1", clk.NowMS())
	resp, err = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 10,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	require.Equal(t, "hot-1", string(resp.Items[0].ItemID))
	require.Equal(t, before, refillGateCount(tbl), "claim of a hot item beside cold wheel items locked coldGateMu for a refill")
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: resp.Items[0].ItemIDHash,
		LeaseToken: resp.Items[0].LeaseToken,
	}))

	require.Equal(t, ptrColdState{
		resident: true,
		cold:     3,
		wheel:    3,
	}, readPtrColdState(tbl, ptr))

	// the wheel items are still delivered when they come due.
	clk.Advance(time.Duration(wheelFutureMS+time.Minute.Milliseconds()) * time.Millisecond)
	_, err = tbl.PromoteDue(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, []string{"wheel-0", "wheel-1", "wheel-2"}, claimAndAckAll(t, tbl, ptr))
}

// due cold FIFO items beside future cold wheel items must still be refilled
// and claimed in order.  covers the ODirect FIFO and the shallow cold index
// FIFO.
func TestClaimBatchRefillsDueColdFIFOBesideColdWheel(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		shallow bool
	}{
		{
			name:    "odirect",
			shallow: false,
		},
		{
			name:    "shallow",
			shallow: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh, tbl, clk, _, _, _ := openHookColdEnv(t, 7311, nil, func(o *ShardOptions) {
				if tc.shallow {
					o.ColdIndex = NewMemColdIndex()
					o.DisableColdPointerEviction = true
				}
			})
			ptr := makePtr(3, 0, 7311)
			now := clk.NowMS()

			enqueueWheelItems(t, tbl, ptr, now, 2)
			var want []string
			for i := 1; i <= 6; i++ {
				id := fmt.Sprintf("due-%d", i)
				enqueueItemAt(t, tbl, ptr, id, now+int64(i))
				want = append(want, id)
			}
			tbl.DrainAsyncSpills()
			_, err := sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)
			pre := readPtrColdState(tbl, ptr)
			require.Equal(t, int64(2), pre.wheel)
			require.Greater(t, pre.cold, pre.wheel, "no due item spilled to the cold FIFO: %+v", pre)
			if tc.shallow {
				st := tbl.stripeOf(ptr)
				st.mu.Lock()
				tier := st.ptrs[ptr].coldStorageTier
				st.mu.Unlock()
				require.Equal(t, ColdStorageTierPebble, tier)
			}

			clk.Advance(time.Second)
			before := refillGateCount(tbl)
			require.Equal(t, want, claimAndAckAll(t, tbl, ptr))
			require.Greater(t, refillGateCount(tbl), before, "due cold FIFO items were claimed without a refill")
			require.Equal(t, ptrColdState{
				resident: true,
				cold:     2,
				wheel:    2,
			}, readPtrColdState(tbl, ptr))

			before = refillGateCount(tbl)
			require.Empty(t, claimAndAckAll(t, tbl, ptr))
			require.Equal(t, before, refillGateCount(tbl))
		})
	}
}

// cold wheel items that come due leave the wheel.  PromoteDue inserts them in
// the head window, or in storm mode appends them to the cold FIFO and lowers
// coldWheelCount, so the next claim refills them.
func TestClaimBatchClaimsPromotedColdWheelItems(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		storm bool
	}{
		{
			name:  "head_window",
			storm: false,
		},
		{
			name:  "storm_cold_fifo",
			storm: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 7321, nil, nil)
			ptr := makePtr(3, 0, 7321)
			now := clk.NowMS()

			enqueueWheelItems(t, tbl, ptr, now, 3)
			_, err := sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, ptrColdState{
				resident: true,
				cold:     3,
				wheel:    3,
			}, readPtrColdState(tbl, ptr))

			hc.mu.Lock()
			hc.forceStormMode = tc.storm
			hc.mu.Unlock()
			clk.Advance(time.Duration(wheelFutureMS+time.Minute.Milliseconds()) * time.Millisecond)
			_, err = tbl.PromoteDue(ctx, clk.NowMS())
			require.NoError(t, err)

			post := readPtrColdState(tbl, ptr)
			require.Zero(t, post.wheel, "PromoteDue left coldWheelCount at %d", post.wheel)
			if tc.storm {
				// storm mode fills the head window up to kHot and appends the
				// rest to the cold FIFO.
				require.Positive(t, post.cold, "storm promotion appended nothing to the cold FIFO: %+v", post)
				require.Equal(t, int64(3), int64(post.hw)+post.cold, "%+v", post)
			} else {
				require.Zero(t, post.cold)
				require.Equal(t, 3, post.hw)
			}

			before := refillGateCount(tbl)
			require.Equal(t, []string{"wheel-0", "wheel-1", "wheel-2"}, claimAndAckAll(t, tbl, ptr))
			if tc.storm {
				require.Greater(t, refillGateCount(tbl), before, "promoted cold FIFO items were claimed without a refill")
			}
			require.Zero(t, tbl.Stats().BacklogSize)
		})
	}
}

// a spill moves head window items to the cold FIFO while it locks coldGateMu.
// coldCount counts those items as cold FIFO items before the write ends, so a
// claim in that window waits for the spill and then refills them.
func TestClaimBatchRefillsItemsOfInFlightSpillBesideColdWheel(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 7331, nil, func(o *ShardOptions) {
		o.MaxKHot = 8
		o.MinKHot = 8
	})
	ptr := makePtr(3, 0, 7331)
	now := clk.NowMS()

	enqueueWheelItems(t, tbl, ptr, now, 2)
	for i := 1; i <= 3; i++ {
		enqueueItemAt(t, tbl, ptr, fmt.Sprintf("due-%d", i), now+int64(i))
	}
	tbl.DrainAsyncSpills()
	_, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ptrColdState{
		resident: true,
		hw:       3,
		cold:     2,
		wheel:    2,
	}, readPtrColdState(tbl, ptr))

	inAppend := make(chan struct{})
	release := make(chan struct{})
	hc.mu.Lock()
	hc.onAppendFIFO = func(ph coldqueue.PointerHash, _ coldqueue.LaneID, _ []coldqueue.ColdItem) error {
		if ph == ptr.PointerHash() {
			close(inAppend)
			<-release
		}
		return nil
	}
	hc.mu.Unlock()

	spillDone := make(chan error, 1)
	go func() {
		spillDone <- tbl.spillPointerUpTo(ptr, 1, tbl.Stats().PersistedCommitLSN)
	}()
	select {
	case <-inAppend:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("spill did not reach AppendFIFO")
	}

	mid := readPtrColdState(tbl, ptr)
	require.Equal(t, 1, mid.hw)
	require.Equal(t, int64(4), mid.cold, "in flight spill items are not in coldCount: %+v", mid)
	require.Equal(t, int64(2), mid.wheel)

	clk.Advance(time.Second)
	type claimResult struct {
		resp queue.ClaimBatchResp
		err  error
	}
	claimDone := make(chan claimResult, 1)
	go func() {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 3,
			ClientID: "w",
		})
		claimDone <- claimResult{
			resp: resp,
			err:  err,
		}
	}()
	select {
	case res := <-claimDone:
		close(release)
		<-spillDone
		t.Fatalf("claim did not wait for the spill to refill its items, got %d items err=%v", len(res.resp.Items), res.err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-spillDone)
	hc.mu.Lock()
	hc.onAppendFIFO = nil
	hc.mu.Unlock()

	var res claimResult
	select {
	case res = <-claimDone:
	case <-time.After(5 * time.Second):
		t.Fatal("claim did not finish after the spill")
	}
	require.NoError(t, res.err)
	var got []string
	for _, it := range res.resp.Items {
		got = append(got, string(it.ItemID))
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
		}))
	}
	require.Equal(t, []string{"due-1", "due-2", "due-3"}, got)
	require.Equal(t, ptrColdState{
		resident: true,
		cold:     2,
		wheel:    2,
	}, readPtrColdState(tbl, ptr))
}

// an evicted pointer has no head window.  the claim loads its cold counts from
// the cold index before the refill decision.  a cold wheel only pointer must not
// refill, and a pointer with cold FIFO items must refill them.
func TestClaimBatchColdWheelRefillOnEvictedPointer(t *testing.T) {
	ctx := context.Background()

	t.Run("wheel_only", func(t *testing.T) {
		tbl, clk, _, _, _, _, _ := openColdPtrEvictTestStack(t, 7341, false, nil)
		ptr := makePtr(3, 0, 7341)
		enqueueWheelItems(t, tbl, ptr, clk.NowMS(), 2)
		_, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load())
		require.False(t, readPtrColdState(tbl, ptr).resident)

		before := refillGateCount(tbl)
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: 10,
			ClientID: "w",
		})
		require.NoError(t, err)
		require.Empty(t, resp.Items)
		require.Equal(t, before, refillGateCount(tbl))

		enqueueItemAt(t, tbl, ptr, "hot-1", clk.NowMS())
		require.Equal(t, []string{"hot-1"}, claimAndAckAll(t, tbl, ptr))
		require.Equal(t, before, refillGateCount(tbl))
		s := readPtrColdState(tbl, ptr)
		if s.resident {
			require.Equal(t, int64(2), s.cold)
			require.Equal(t, int64(2), s.wheel)
		}

		clk.Advance(time.Duration(wheelFutureMS+time.Minute.Milliseconds()) * time.Millisecond)
		_, err = tbl.PromoteDue(ctx, clk.NowMS())
		require.NoError(t, err)
		require.Equal(t, []string{"wheel-0", "wheel-1"}, claimAndAckAll(t, tbl, ptr))
	})

	t.Run("cold_fifo", func(t *testing.T) {
		tbl, clk, _, _, _, _, _ := openColdPtrEvictTestStack(t, 7342, false, nil)
		ptr := makePtr(3, 0, 7342)
		now := clk.NowMS()
		enqueueWheelItems(t, tbl, ptr, now, 2)
		var want []string
		for i := 1; i <= 8; i++ {
			id := fmt.Sprintf("due-%d", i)
			enqueueItemAt(t, tbl, ptr, id, now+int64(i))
			want = append(want, id)
		}
		tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
		_, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		pre := readPtrColdState(tbl, ptr)
		require.Greater(t, pre.cold, pre.wheel, "no due item spilled to the cold FIFO: %+v", pre)

		// claim and ack the head window items without a refill, so only cold
		// items remain and the pointer can be evicted.
		clk.Advance(time.Second)
		var got []string
		for readPtrColdState(tbl, ptr).hw > 0 {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: readPtrColdState(tbl, ptr).hw,
				ClientID: "w",
			})
			require.NoError(t, err)
			require.NotEmpty(t, resp.Items)
			for _, it := range resp.Items {
				got = append(got, string(it.ItemID))
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}))
			}
		}
		tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
		_, _, err = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.Equal(t, int64(1), tbl.coldEvictedPtrCount.Load(), "pointer with cold FIFO and cold wheel items was not evicted")
		require.False(t, readPtrColdState(tbl, ptr).resident)

		before := refillGateCount(tbl)
		got = append(got, claimAndAckAll(t, tbl, ptr)...)
		require.Equal(t, want, got)
		require.Greater(t, refillGateCount(tbl), before, "cold FIFO items of an evicted pointer were claimed without a refill")
	})
}

// a restart rebuilds coldCount and coldWheelCount from the checkpoint.  due
// cold FIFO items are refilled and claimed, and the cold wheel items do not
// cause a refill.
func TestClaimBatchColdWheelRefillAfterRestore(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 7351, nil, func(o *ShardOptions) {
		o.MaxKHot = 2
		o.MinKHot = 1
	})
	tbl := env.sh.Table()
	ptr := makePtr(3, 0, 7351)
	now := env.clk.NowMS()

	enqueueWheelItems(t, tbl, ptr, now, 2)
	var want []string
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("due-%d", i)
		enqueueItemAt(t, tbl, ptr, id, now+int64(i))
		want = append(want, id)
	}
	tbl.DrainAsyncSpills()
	_, err := env.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	pre := readPtrColdState(tbl, ptr)
	require.Equal(t, int64(2), pre.wheel)
	require.Greater(t, pre.cold, pre.wheel, "no due item spilled to the cold FIFO: %+v", pre)

	env.crashAndReopen(ctx)
	tbl = env.sh.Table()
	post := readPtrColdState(tbl, ptr)
	require.Equal(t, pre.cold, post.cold, "restore did not rebuild coldCount")
	require.Equal(t, pre.wheel, post.wheel, "restore did not rebuild coldWheelCount")

	env.clk.Advance(time.Second)
	before := refillGateCount(tbl)
	require.Equal(t, want, claimAndAckAll(t, tbl, ptr))
	require.Greater(t, refillGateCount(tbl), before, "due cold FIFO items were claimed without a refill after restore")
	require.Equal(t, ptrColdState{
		resident: true,
		cold:     2,
		wheel:    2,
	}, readPtrColdState(tbl, ptr))

	before = refillGateCount(tbl)
	require.Empty(t, claimAndAckAll(t, tbl, ptr))
	require.Equal(t, before, refillGateCount(tbl))

	env.clk.Advance(time.Duration(wheelFutureMS+time.Minute.Milliseconds()) * time.Millisecond)
	_, err = tbl.PromoteDue(ctx, env.clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, []string{"wheel-0", "wheel-1"}, claimAndAckAll(t, tbl, ptr))
}

// A pointer with coldWheelCount > 0, coldFIFOCount == 0, AND inTransitCount > 0
// must drain its inTransitCold item into HeadWindow and claim it WITHOUT
// locking coldGateMu for a ColdFIFO pop and WITHOUT calling ColdWatermarkMS.
func TestClaimBatchDrainsInTransitBesideColdWheelWithoutColdGateOrWatermark(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 7361, nil, nil)
	ptr := makePtr(3, 0, 7361)
	now := clk.NowMS()

	enqueueWheelItems(t, tbl, ptr, now, 2)
	_, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ptrColdState{
		resident: true,
		cold:     2,
		wheel:    2,
	}, readPtrColdState(tbl, ptr))

	// Inject a pending !FromSpill inTransitCold item (as preserved after an
	// earlier arena-full refill) alongside the 2 future cold wheel items.
	inTransitID := []byte("in-transit-1")
	inTransitHash := queue.HashItemID(inTransitID)
	ci := coldqueue.ColdItem{
		AtMS:       now,
		ItemIDHash: inTransitHash,
		EnqueueLSN: tbl.Stats().CommittedLSN + 1,
		GroupID:    makeGroupIDWithTS(now, 99),
		ItemID:     inTransitID,
		Payload:    []byte("payload-in-transit"),
	}
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	require.NotNil(t, ps)
	tbl.trackerMu.Lock()
	tbl.putInTransitColdLocked(inTransitHash, inTransitColdItem{
		Pointer:   ptr,
		Item:      ci,
		FromSpill: false,
	})
	tbl.trackerMu.Unlock()
	ps.inTransitCount++
	tbl.inTransitCount.Add(1)
	tbl.backlogSize.Add(1)
	st.mu.Unlock()

	gateBefore := refillGateCount(tbl)
	wmBefore := hc.watermarkCalls.Load()

	// Request MaxItems=10 (> 1 inTransit item) so Step 0 completes with
	// insertedTotal < need; refillPointerFromColdOpts must still notice
	// coldCount <= coldWheelCount and return before locking coldGateMu.
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 10,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	require.Equal(t, "in-transit-1", string(resp.Items[0].ItemID))
	require.Equal(t, gateBefore, refillGateCount(tbl), "draining inTransitCold beside cold wheel items must not lock coldGateMu")
	require.Equal(t, wmBefore, hc.watermarkCalls.Load(), "inTransitCold fast-path must not call ColdWatermarkMS")

	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: resp.Items[0].ItemIDHash,
		LeaseToken: resp.Items[0].LeaseToken,
	}))
	require.Equal(t, ptrColdState{
		resident:  true,
		cold:      2,
		wheel:     2,
		inTransit: 0,
	}, readPtrColdState(tbl, ptr))
}

// A pointer with coldWheelCount > 0 and coldFIFOCount == 0 must NOT acquire
// ODirectFIFOWheelStore.mu via ColdWatermarkMS on ClaimBatch, and a direct
// refillPointerFromCold call must exit early without locking coldGateMu.
func TestClaimBatchSkipsColdWatermarkMSForColdWheelOnlyPointer(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 7362, nil, nil)
	ptr := makePtr(3, 0, 7362)
	now := clk.NowMS()

	enqueueWheelItems(t, tbl, ptr, now, 3)
	_, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ptrColdState{
		resident: true,
		cold:     3,
		wheel:    3,
	}, readPtrColdState(tbl, ptr))

	// 1. Empty HW + coldWheel-only: ClaimBatch must not call ColdWatermarkMS or lock coldGateMu.
	wmBefore := hc.watermarkCalls.Load()
	gateBefore := refillGateCount(tbl)
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 10,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Empty(t, resp.Items)
	require.Equal(t, wmBefore, hc.watermarkCalls.Load(), "ClaimBatch called ColdWatermarkMS on coldWheel-only pointer (empty HW)")
	require.Equal(t, gateBefore, refillGateCount(tbl), "ClaimBatch locked coldGateMu on coldWheel-only pointer")

	// 2. Non-empty HW + coldWheel-only: ClaimBatch must not call ColdWatermarkMS or lock coldGateMu.
	enqueueItemAt(t, tbl, ptr, "hot-only-1", now)
	wmBefore = hc.watermarkCalls.Load()
	gateBefore = refillGateCount(tbl)
	resp, err = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	require.Equal(t, "hot-only-1", string(resp.Items[0].ItemID))
	require.Equal(t, wmBefore, hc.watermarkCalls.Load(), "ClaimBatch called ColdWatermarkMS on coldWheel-only pointer (non-empty HW)")
	require.Equal(t, gateBefore, refillGateCount(tbl), "ClaimBatch locked coldGateMu on coldWheel-only pointer (non-empty HW)")

	// 3. Direct refillPointerFromCold early-exit guard on coldWheel-only pointer.
	wmBefore = hc.watermarkCalls.Load()
	gateBefore = refillGateCount(tbl)
	require.NoError(t, tbl.refillPointerFromCold(ctx, ptr, 8, 4))
	require.Equal(t, wmBefore, hc.watermarkCalls.Load(), "refillPointerFromCold called ColdWatermarkMS on coldWheel-only pointer")
	require.Equal(t, gateBefore, refillGateCount(tbl), "refillPointerFromCold locked coldGateMu on coldWheel-only pointer")
}

// A pointer whose ColdFIFO lives in ColdStorageTierPebble has an empty ODirect
// FIFO, so ClaimBatch must evaluate refill using ps.hw.coldFloorMS without
// acquiring ODirectFIFOWheelStore.mu via ColdWatermarkMS.
func TestClaimBatchSkipsColdWatermarkMSOnPebbleTier(t *testing.T) {
	ctx := context.Background()
	sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 7363, nil, func(o *ShardOptions) {
		o.ColdIndex = NewMemColdIndex()
		o.DisableColdPointerEviction = true
		o.MaxKHot = 4
		o.MinKHot = 4
	})
	ptr := makePtr(3, 0, 7363)
	now := clk.NowMS()

	for i := 0; i < 8; i++ {
		enqueueItemAt(t, tbl, ptr, fmt.Sprintf("pebble-%d", i), now+int64(i*10))
	}
	tbl.DrainAsyncSpills()
	_, err := sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	require.NotNil(t, ps)
	require.Equal(t, ColdStorageTierPebble, ps.coldStorageTier)
	require.Equal(t, 4, ps.hw.Len())
	require.Equal(t, int64(4), ps.coldCount)
	st.mu.Unlock()

	// Claim 1 item at now (head at now, coldFloor at now+40 > now, hw.Len=4 >= kHot/2):
	// ClaimBatch does NOT need refill and must NOT call ColdWatermarkMS.
	wmBefore := hc.watermarkCalls.Load()
	gateBefore := refillGateCount(tbl)
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
		ClientID: "w",
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	require.Equal(t, "pebble-0", string(resp.Items[0].ItemID))
	require.Equal(t, wmBefore, hc.watermarkCalls.Load(), "ClaimBatch called ColdWatermarkMS on ColdStorageTierPebble pointer")
	require.Equal(t, gateBefore, refillGateCount(tbl), "ClaimBatch unexpectedly triggered refill on Pebble pointer")
}
