package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func makeAuditTenantPtr(l1, l4 uint32) queue.PointerKey {
	var s1, s2, s3, s4 [16]byte
	binary.BigEndian.PutUint32(s1[12:], l1)
	s2[15] = 1
	s3[15] = 1
	binary.BigEndian.PutUint32(s4[12:], l4)
	return queue.PointerKey{
		Scope:    queue.ScopePath{L1: s1, L2: s2, L3: s3, L4: s4},
		BucketID: 1,
	}
}

// TestProbeOverflowIntoHub_ColdPerL1Quota verifies M1 for cold overflow:
// when a whale L1 tenant has many cold-evicted L4 functions ahead of a small
// tenant's cold-evicted L4s, scanColdOverflowPass enforces MaxEntriesPerL1 so
// the small tenant is admitted in a single rotating cold probe and coldOverflowed
// is NOT falsely cleared while whale pointers were skipped due to quota.
func TestProbeOverflowIntoHub_ColdPerL1Quota(t *testing.T) {
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 9101, false, func(o *TableOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    o.Clock,
			MaxEntries:               16,
			MaxEntriesPerScope:       4,
			MaxEntriesPerL1:          4,
			OverflowProbeInterval:    1,
			RotationDispatchInterval: 2,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 1
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)

	// Enqueue 40 distinct L4 functions for whale L1=1 (earlier timestamp),
	// followed by 2 distinct L4 functions for small tenant L1=2.
	for fn := uint32(1); fn <= 40; fn++ {
		ptr := makeAuditTenantPtr(1, fn)
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("whale-cold-%d", fn), gid, baseMS-100, []byte("w"))
	}
	small1 := makeAuditTenantPtr(2, 1001)
	small2 := makeAuditTenantPtr(2, 1002)
	enqueueReadyJob(t, tbl, small1, "small-cold-1", gid, baseMS-50, []byte("s1"))
	enqueueReadyJob(t, tbl, small2, "small-cold-2", gid, baseMS-50, []byte("s2"))

	// Evict all 42 pointers to ColdIndex.
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(42), tbl.evictedReadyPtrCount.Load())

	// Clear hub and mark it cold-overflowed; run a single rotating cold probe.
	hub.SyncReadyBounded(nil, false, dramProbeCursor{}, true, coldProbeCursor{}, 0, 0)
	res, err := tbl.ProbeOverflowIntoHub(hub, baseMS, 0, true)
	require.NoError(t, err)
	require.Positive(t, res.Seeded)

	hub.mu.Lock()
	_, hasSmall1 := hub.ready[small1]
	_, hasSmall2 := hub.ready[small2]
	whaleCount := hub.l1TotalCount[effectiveL1Key(makeAuditTenantPtr(1, 1).Scope)]
	hub.mu.Unlock()

	require.True(t, hasSmall1 && hasSmall2,
		"small tenant L1=2 must be admitted in a single rotating cold probe (hasSmall1=%v hasSmall2=%v whaleCount=%d foundDue=%d seeded=%d)",
		hasSmall1, hasSmall2, whaleCount, res.FoundDue, res.Seeded)
	require.LessOrEqual(t, whaleCount, 4, "whale L1=1 count must not exceed MaxEntriesPerL1=4")
	require.True(t, hub.coldOverflowed.Load(), "coldOverflowed must remain true when whale pointers were skipped by perL1Quota")
	require.NoError(t, hub.VerifyInvariants())
}

// TestSyncReadyHubErr_BoundedPerL1Quota verifies M1 + M2 on startup sync:
// when a whale tenant fills stripe fronts, bounded SyncReadyHubErr enforces
// MaxEntriesPerL1, admits small tenants immediately, marks dramOverflowed with
// a resumable cursor, and atomically binds priority resolvers.
func TestSyncReadyHubErr_BoundedPerL1Quota(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC))
	ll := NewLocalLog()

	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 4,
		MaxEntriesPerL1:    4,
	})
	defer hub.Close()

	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    ll,
		Clock:  clk,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	// Set explicit L1 priority for small tenant to verify atomic resolver binding (M2).
	small1 := makeAuditTenantPtr(2, 2001)
	small2 := makeAuditTenantPtr(2, 2002)
	require.NoError(t, tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL1,
		ScopeID:  small1.Scope.L1,
		Priority: 250,
		Explicit: true,
	}))

	nowMS := clk.NowMS()
	// Enqueue 40 distinct L4 functions for whale L1=1 ahead of small tenant L1=2.
	for fn := uint32(1); fn <= 40; fn++ {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makeAuditTenantPtr(1, fn),
			ItemID:  []byte(fmt.Sprintf("sync-whale-%d", fn)),
			AtMS:    nowMS - 100,
			Payload: []byte("w"),
		})
		require.NoError(t, err)
	}
	for i, p := range []queue.PointerKey{small1, small2} {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p,
			ItemID:  []byte(fmt.Sprintf("sync-small-%d", i)),
			AtMS:    nowMS - 50,
			Payload: []byte("s"),
		})
		require.NoError(t, err)
	}

	require.NoError(t, tbl.SyncReadyHubErr(hub))

	hub.mu.Lock()
	eSmall1 := hub.ready[small1]
	eSmall2 := hub.ready[small2]
	whaleCount := hub.l1TotalCount[effectiveL1Key(makeAuditTenantPtr(1, 1).Scope)]
	dramCur := hub.dramCursor
	hasResolvers := hub.resolvePriority != nil && hub.resolveScopePriority != nil
	hub.mu.Unlock()

	require.NotNil(t, eSmall1, "small1 must be admitted immediately by bounded SyncReadyHubErr")
	require.NotNil(t, eSmall2, "small2 must be admitted immediately by bounded SyncReadyHubErr")
	require.Equal(t, uint16(250), eSmall1.priority)
	require.Equal(t, uint16(250), eSmall2.priority)
	require.Equal(t, 4, whaleCount, "whale L1=1 must be capped at MaxEntriesPerL1=4 during SyncReadyHubErr")
	require.True(t, hub.IsDRAMOverflowed(), "dramOverflowed must be set when whale pointers exceed perL1Quota")
	require.True(t, dramCur.stripe > 0 || dramCur.offset > 0, "dramCursor must record the first skipped whale offset")
	require.True(t, hasResolvers, "SyncReadyHubErr must atomically bind both priority resolvers")
	require.NoError(t, hub.VerifyInvariants())
}

// TestProbeOverflowIntoHub_DRAMPerL1DeferredNeedsRetry verifies M5:
// when a whale tenant's perL1Quota pointers are transiently deferred in ReadyHub
// and sit before a small tenant (causing the DRAM pass to hit maxDRAMExamined
// before finishing all stripes), a non-rotating probe returns Seeded == 0 AND
// NeedsRetry == true so ClaimWork retries from the saved cursor instead of
// parking indefinitely.
func TestProbeOverflowIntoHub_DRAMPerL1DeferredNeedsRetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 21, 10, 0, 0, time.UTC))
	ll := NewLocalLog()

	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         8,
		MaxEntriesPerScope: 4,
		MaxEntriesPerL1:    4,
	})
	defer hub.Close()

	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    ll,
		Clock:  clk,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	nowMS := clk.NowMS()

	// Pick 140 whale L1=1 pointers that all hash to stripe 0 (> maxDRAMExamined=128)
	// so the first non-rotating DRAM pass exhausts maxDRAMExamined on stripe 0
	// before reaching the small tenant on the last stripe.
	var whalePtrs []queue.PointerKey
	for fn := uint32(1); len(whalePtrs) < 140; fn++ {
		p := makeAuditTenantPtr(1, fn)
		if p.StripeIndex() == 0 {
			whalePtrs = append(whalePtrs, p)
		}
	}
	var smallPtr queue.PointerKey
	for fn := uint32(1); ; fn++ {
		p := makeAuditTenantPtr(2, fn)
		if p.StripeIndex() == queue.StripeCount-1 {
			smallPtr = p
			break
		}
	}

	for i, p := range whalePtrs {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p,
			ItemID:  []byte(fmt.Sprintf("retry-whale-%d", i)),
			AtMS:    nowMS - 100,
			Payload: []byte("w"),
		})
		require.NoError(t, err)
	}
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: smallPtr,
		ItemID:  []byte("retry-small"),
		AtMS:    nowMS - 50,
		Payload: []byte("s"),
	})
	require.NoError(t, err)

	// Seed only the first 4 whale pointers (perL1Quota=4) into hub and defer
	// them transiently so seedOverflowReadyGuarded returns seeded == 0 for them.
	initEvents := make([]queue.ReadyEvent, 0, 4)
	for i := range 4 {
		initEvents = append(initEvents, queue.ReadyEvent{
			Kind:     queue.ReadyEventReady,
			Pointer:  whalePtrs[i],
			MinAtMS:  nowMS - 100,
			Count:    1,
			Priority: queue.DefaultScopePriority,
		})
	}
	hub.SyncReadyBounded(initEvents, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
	for i := range 4 {
		hub.DeferTransient(whalePtrs[i], nowMS+5_000)
	}

	// Pass 1 (non-rotating): collects whalePtrs[0..3] (FoundDue=4), skips
	// whalePtrs[4..127] by perL1Quota until maxDRAMExamined=128, gets Seeded=0
	// because whalePtrs[0..3] are deferred -> MUST report NeedsRetry=true!
	res1, err := tbl.ProbeOverflowIntoHub(hub, nowMS, 0, false)
	require.NoError(t, err)
	require.Equal(t, 4, res1.FoundDue)
	require.Equal(t, 0, res1.Seeded)
	require.True(t, res1.NeedsRetry, "non-rotating probe hitting budget with Seeded==0 must set NeedsRetry=true")
	require.False(t, res1.Complete)

	// Pass 2 (retry from saved cursor): finishes stripe 0 and discovers smallPtr
	// on the last stripe!
	res2, err := tbl.ProbeOverflowIntoHub(hub, nowMS, 0, false)
	require.NoError(t, err)
	require.Positive(t, res2.Seeded)

	hub.mu.Lock()
	_, hasSmall := hub.ready[smallPtr]
	hub.mu.Unlock()
	require.True(t, hasSmall, "retry probe from saved cursor must admit small tenant L1=2")
	require.NoError(t, hub.VerifyInvariants())
}
