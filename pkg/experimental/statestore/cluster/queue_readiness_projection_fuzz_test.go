package cluster

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestQueueGroupReadinessProjectionFuzz is a general, non-specific randomized
// stateful fuzzer checking authoritative Partition <-> ReadyHub <-> ptrToPart
// <-> ElasticReadyHubBudget projection parity across:
//   - Normal and FIFO (Sequential=true) pointers
//   - Provisional claims, competing ClaimBatch/ClaimWork races, releases, acks
//   - ParkBucket, expired parks, WakeGroup, and CancelItem
//   - PauseScope, UnpauseScope, SetScopePriority (including WAL-committed
//     ErrMutationOutcomeUnknown paths without RPC post-hooks), and PriorityHint
//   - Direct-cold / future items + PromoteDueColdPointers / ProbeOverflowIntoHub /
//     probeReadyIntoHub / SyncReadyHub
//   - Role step-down (SetRole(RoleFollower) / SetRole(RolePrimary)) and WipeLocal
//
// Universal per-step invariants (zero bug-specific hooks):
//  1. ReadyHub.VerifyInvariants() always holds.
//  2. Follower / wiped QueueGroup holds 0 ReadyHub entries, 0 ElasticReadyHubBudget
//     credits, and 0 ptrToPart entries.
//  3. Active primary ReadyHub matches authoritative Partition.PointerReadinessEvent:
//     no evicted provisionally-blocked FIFO pointers, no starved unpaused pointers,
//     no stale priorities, no phantom due work when all live pointers are empty/
//     paused/future/parked, and no orphaned ptrToPart entries.
//  4. Post-drain resource return: ReadyHub.Len()==0, BudgetGranted()==0,
//     ptrToPart empty, QueueIDPointerCacheLen()==0.
//
// Env knobs:
//   - QUEUE_PROJ_FUZZ_SEEDS (default 16)
//   - QUEUE_PROJ_FUZZ_STEPS (default 35)
//   - QUEUE_PROJ_FUZZ_SEED (single seed override)
//   - QUEUE_PROJ_FUZZ_TRACE=1
func TestQueueGroupReadinessProjectionFuzz(t *testing.T) {
	seeds := envIntDefault("QUEUE_PROJ_FUZZ_SEEDS", 16)
	steps := envIntDefault("QUEUE_PROJ_FUZZ_STEPS", 35)
	trace := os.Getenv("QUEUE_PROJ_FUZZ_TRACE") == "1"

	if single := os.Getenv("QUEUE_PROJ_FUZZ_SEED"); single != "" {
		s, err := strconv.ParseUint(single, 10, 64)
		require.NoError(t, err, "invalid QUEUE_PROJ_FUZZ_SEED")
		runQueueGroupReadinessProjectionSeed(t, s, steps, trace)
		return
	}

	for i := range seeds {
		seed := uint64(0x901E0000 + i + 1)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runQueueGroupReadinessProjectionSeed(t, seed, steps, trace)
		})
	}
}

func openProjectionTestQueueGroup(
	t *testing.T,
	clk sys.Clock,
	seed uint64,
	readyHub *queueengine.ReadyHub,
	readyOpts *queueengine.ReadyHubOptions,
	deferApply bool,
	partIDs ...partition.PartitionID,
) *QueueGroup {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mp.Close() })

	openFS, removeFS := newSimColdLogFSFactory(seed + 1)
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               fmt.Sprintf("proj-n-%d", seed),
		WAL:                  w,
		MemDB:                mp.DBForGroup(1),
		Clock:                clk,
		InitialRole:          queueengine.RolePrimary,
		CommitTracking:       false,
		DeferEngineApply:     deferApply,
		ColdLogFSFactory:     openFS,
		ColdLogRemoveFS:      removeFS,
		DirectColdLeadMS:     60_000,
		ColdLogDisableAdvise: true,
		ReadyHub:             readyHub,
		ReadyHubOpts:         readyOpts,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = qg.Close() })

	ctx := context.Background()
	if len(partIDs) == 0 {
		partIDs = []partition.PartitionID{defaultQueuePartitionIDForGroup(1)}
	}
	epoch := partition.OwnershipEpoch(1)
	for _, pid := range partIDs {
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err = qg.ensurePartition(ctx, pid, epoch, true, epoch)
		require.NoError(t, err)
	}
	return qg
}

func runQueueGroupReadinessProjectionSeed(t *testing.T, seed uint64, steps int, trace bool) {
	t.Helper()

	ctx := context.Background()
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))

	lowCap := seed%2 == 0
	sharedHubMode := seed%3 == 0

	maxEntries := 128
	if lowCap {
		maxEntries = 3
	}
	budget := queueengine.NewElasticReadyHubBudget(queueengine.ElasticReadyHubBudgetConfig{
		TotalEntries: 256,
		PerHubFloor:  4,
	})
	readyOpts := &queueengine.ReadyHubOptions{
		Clock:      clk,
		MaxEntries: maxEntries,
		Budget:     budget,
	}

	var sharedHub *queueengine.ReadyHub
	var siblingPtr stqueue.PointerKey
	if sharedHubMode {
		sharedHub = queueengine.NewReadyHubWithOptions(*readyOpts)
		t.Cleanup(func() { sharedHub.Close() })
		siblingPtr = stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: testBytes16(0xEE), L4: testBytes16(0xEF)},
			BucketID: 999,
		}
		// Seed a far-future sibling entry belonging to another QueueGroup sharing
		// the hub so it never interferes with due-work checks yet proves shared-hub
		// step-down/eviction preserves sibling state while clearing our entries.
		sharedHub.OnReadyEvent(stqueue.ReadyEvent{
			Kind:     stqueue.ReadyEventReady,
			Pointer:  siblingPtr,
			MinAtMS:  clk.NowMS() + 3600_000,
			Count:    1,
			Priority: 100,
		})
	}

	partIDs := []partition.PartitionID{1, 2}
	qg := openProjectionTestQueueGroup(t, clk, seed, sharedHub, readyOpts, true, partIDs...)
	partEpoch := map[partition.PartitionID]partition.OwnershipEpoch{1: 1, 2: 1}

	type ptrSpec struct {
		partID     partition.PartitionID
		ptr        stqueue.PointerKey
		sequential bool
	}

	// Build a multi-tenant set of normal + FIFO pointers sharing L1 & L4 scopes
	// so L1/L4-level Pause/Unpause/PriorityHint/SetScopePriority affect sibling pointers.
	l1A := testBytes16(0xA1)
	l1B := testBytes16(0xB2)
	l4Shared := testBytes16(0x41)
	l4FIFO := testBytes16(0x42)
	l4Other := testBytes16(0x43)

	ptrs := []ptrSpec{
		{partID: 1, ptr: stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1A, L4: l4Shared}, BucketID: 1}, sequential: false},
		{partID: 1, ptr: stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1A, L4: l4Shared}, BucketID: 2}, sequential: false},
		{partID: 1, ptr: stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1A, L4: l4FIFO}, BucketID: 3}, sequential: true},
		{partID: 2, ptr: stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1B, L4: l4Other}, BucketID: 4}, sequential: false},
		{partID: 2, ptr: stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1B, L4: l4Other}, BucketID: 5}, sequential: true},
	}

	type trackedItem struct {
		partID     partition.PartitionID
		ptr        stqueue.PointerKey
		itemIDHash stqueue.ItemKey
	}
	type trackedLease struct {
		partID      partition.PartitionID
		ptr         stqueue.PointerKey
		item        stqueue.ClaimedItem
		provisional bool
		clientID    string
		expiresAtMS int64
	}
	var items []trackedItem
	var leases []trackedLease
	var pauseVer uint64
	var prioVer uint64
	var itemSeq uint64
	pausedL4 := make(map[partition.PartitionID]map[[16]byte]bool)
	pausedL1 := make(map[partition.PartitionID]map[[16]byte]bool)
	for _, pid := range partIDs {
		pausedL4[pid] = make(map[[16]byte]bool)
		pausedL1[pid] = make(map[[16]byte]bool)
	}

	logf := func(format string, args ...any) {
		if trace {
			t.Logf("[seed=%d lowCap=%v shared=%v] "+format, append([]any{seed, lowCap, sharedHubMode}, args...)...)
		}
	}

	ptrToPartSnap := func() map[stqueue.PointerKey]partition.PartitionID {
		qg.ptrPartMu.RLock()
		out := make(map[stqueue.PointerKey]partition.PartitionID, len(qg.ptrToPart))
		for k, v := range qg.ptrToPart {
			out[k] = v
		}
		qg.ptrPartMu.RUnlock()
		return out
	}

	ptrToPartLen := func() int {
		qg.ptrPartMu.RLock()
		n := len(qg.ptrToPart)
		qg.ptrPartMu.RUnlock()
		return n
	}

	// checkProjectionInvariants enforces universal Partition <-> ReadyHub <->
	// ptrToPart <-> ElasticReadyHubBudget parity.
	checkProjectionInvariants := func(step int, label string) {
		t.Helper()
		require.NoError(t, qg.ReadyHub().VerifyInvariants(), "seed=%d step=%d (%s): ReadyHub invariants broken", seed, step, label)

		if qg.Role() == queueengine.RoleFollower {
			if !sharedHubMode {
				require.Zero(t, qg.ReadyHub().Len(),
					"seed=%d step=%d (%s): follower ReadyHub must be empty (stale entries leaked)", seed, step, label)
				require.Zero(t, qg.ReadyHub().BudgetGranted(),
					"seed=%d step=%d (%s): follower ReadyHub leaked ElasticReadyHubBudget credits", seed, step, label)
			} else {
				// Shared hub: NONE of this group's pointers may remain in ReadyHub,
				// and when not cap-evicted (!lowCap), siblingPtr must survive.
				for _, ps := range ptrs {
					require.False(t, qg.ReadyHub().HasPointer(ps.ptr),
						"seed=%d step=%d (%s): follower leaked bucket=%d into shared ReadyHub", seed, step, label, ps.ptr.BucketID)
				}
				if !lowCap {
					require.True(t, qg.ReadyHub().HasPointer(siblingPtr),
						"seed=%d step=%d (%s): follower step-down wiped sibling entry from shared ReadyHub", seed, step, label)
				}
			}
			require.Zero(t, ptrToPartLen(),
				"seed=%d step=%d (%s): follower ptrToPart must be empty", seed, step, label)
			return
		}

		// Flush deferred apply so Partition state and ReadyHub reflect all committed WAL ops.
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		nowMS := clk.NowMS()
		overflowed := qg.ReadyHub().IsOverflowed()

		// Every entry in ptrToPart MUST map to an active, non-frozen, non-reclaimed partition.
		p2p := ptrToPartSnap()
		for ptr, pid := range p2p {
			p := qg.partition(pid)
			require.NotNil(t, p, "seed=%d step=%d (%s): ptrToPart references missing partition %d", seed, step, label, pid)
			require.True(t, p.isActiveForReady(),
				"seed=%d step=%d (%s): ptrToPart contains pointer bucket=%d from inactive/frozen partition %d",
				seed, step, label, ptr.BucketID, pid)
		}
		// Every pointer owned by this group that is resident in ReadyHub MUST have
		// a ptrToPart entry (critical for shared-hub eviction on step-down/reset).
		for _, ps := range ptrs {
			if qg.ReadyHub().HasPointer(ps.ptr) {
				pid, ok := p2p[ps.ptr]
				require.True(t, ok && pid == ps.partID,
					"seed=%d step=%d (%s): resident ReadyHub pointer bucket=%d missing/mismatched in ptrToPart (ok=%v pid=%d want=%d)",
					seed, step, label, ps.ptr.BucketID, ok, pid, ps.partID)
			}
		}
		if label == "syncReadyHub" && !sharedHubMode {
			// Immediately after SyncReadyHub on an owned hub, ptrToPart MUST be an
			// exact bijection with ReadyHub (zero cap/stale-rejected leaks).
			require.Equal(t, qg.ReadyHub().Len(), len(p2p),
				"seed=%d step=%d (%s): SyncReadyHub ptrToPart/ReadyHub mismatch (ptrToPart=%d ReadyHub=%d)",
				seed, step, label, len(p2p), qg.ReadyHub().Len())
			for ptr := range p2p {
				require.True(t, qg.ReadyHub().HasPointer(ptr),
					"seed=%d step=%d (%s): SyncReadyHub leaked non-resident bucket=%d into ptrToPart",
					seed, step, label, ptr.BucketID)
			}
		}

		anyAuthoritativeDue := false
		for _, ps := range ptrs {
			part := qg.partition(ps.partID)
			if part == nil || part.Retired.Load() || part.qv2 == nil || !part.isActiveForReady() {
				continue
			}
			ev, ok := part.qv2.PointerReadinessEvent(ps.ptr)
			if !ok {
				continue
			}

			// Check for expired parks via ExpiredParkedReadyEvents to verify
			// PointerReadinessEvent agrees on expired parks too!
			expiredParkDue := false
			if expEvs, _ := part.qv2.ExpiredParkedReadyEvents(nowMS); len(expEvs) > 0 {
				for _, eev := range expEvs {
					if eev.Pointer == ps.ptr {
						// PointerReadinessEvent must NOT report ReadyEventParked
						// once the park is expired (Finding #4).
						require.NotEqual(t, stqueue.ReadyEventParked, ev.Kind,
							"seed=%d step=%d (%s): PointerReadinessEvent returned ReadyEventParked for expired park bucket=%d",
							seed, step, label, ps.ptr.BucketID)
						if !eev.AwaitingConfirm && eev.Count > 0 && eev.MinAtMS <= nowMS {
							expiredParkDue = true
						}
					}
				}
			}

			if ev.Kind == stqueue.ReadyEventReady && !ev.AwaitingConfirm && ev.Count > 0 && ev.MinAtMS <= nowMS {
				anyAuthoritativeDue = true
			}
			if expiredParkDue {
				anyAuthoritativeDue = true
			}

			if !overflowed {
				_, _, _, _, stillParked, _ := part.qv2.PointerCounts(ps.ptr)
				if ev.Kind == stqueue.ReadyEventReady && ev.AwaitingConfirm && (!stillParked || label == "pauseToggle" || label == "syncReadyHub") {
					require.True(t, qg.ReadyHub().IsAwaitingConfirm(ps.ptr),
						"seed=%d step=%d (%s): provisionally-blocked pointer (seq=%v bucket=%d) must remain AwaitingConfirm in ReadyHub instead of being evicted",
						seed, step, label, ps.sequential, ps.ptr.BucketID)
				}
				if ev.Kind == stqueue.ReadyEventReady && !ev.AwaitingConfirm && ev.Count > 0 {
					wantPrio := part.qv2.ResolvePriority(ps.ptr)
					if gotPrio, resident := qg.ReadyHub().IndexedPriority(ps.ptr); resident {
						require.Equal(t, wantPrio, gotPrio,
							"seed=%d step=%d (%s): ReadyHub indexed B+Tree priority drift for bucket=%d (got=%d want=%d)",
							seed, step, label, ps.ptr.BucketID, gotPrio, wantPrio)
					}
				}
			}
		}

		// If authoritative Partition state has a pointer with genuinely due
		// unreserved work (ProvisionalCount == 0 rules out a provisionally-reserved
		// hot head masking a future remaining item that ReadyHub legitimately holds
		// in transient deferral), ReadyHub MUST report HasDueWork==true.
		if !overflowed && anyAuthoritativeDue {
			nonParkDue := false
			for _, ps := range ptrs {
				part := qg.partition(ps.partID)
				if part == nil || part.Retired.Load() || part.qv2 == nil || !part.isActiveForReady() {
					continue
				}
				if ev, ok := part.qv2.PointerReadinessEvent(ps.ptr); ok && ev.Kind == stqueue.ReadyEventReady && !ev.AwaitingConfirm && ev.Count > 0 && ev.ProvisionalCount == 0 && ev.MinAtMS <= nowMS {
					// When a pointer is still flagged parked (not yet unparked via WAL),
					// it only enters ReadyHub after UnparkExpired, OpUnpauseScope, or probeReadyIntoHub.
					_, _, _, _, parked, _ := part.qv2.PointerCounts(ps.ptr)
					if !parked || label == "pauseToggle" {
						nonParkDue = true
						break
					}
				}
			}
			if nonParkDue {
				if !qg.ReadyHub().HasDueWork(nowMS, 0) {
					var details string
					for _, ps := range ptrs {
						part := qg.partition(ps.partID)
						if part != nil && part.qv2 != nil {
							ev, ok := part.qv2.PointerReadinessEvent(ps.ptr)
							details += fmt.Sprintf(" [b=%d ok=%v kind=%d cnt=%d minAt=%d now=%d await=%v hubAwait=%v]",
								ps.ptr.BucketID, ok, ev.Kind, ev.Count, ev.MinAtMS, nowMS, ev.AwaitingConfirm, qg.ReadyHub().IsAwaitingConfirm(ps.ptr))
						}
					}
					t.Fatalf("seed=%d step=%d (%s): authoritative Partition has due selectable work but ReadyHub.HasDueWork()==false (hubLen=%d hasDef=%v)%s",
						seed, step, label, qg.ReadyHub().Len(), qg.ReadyHub().HasDeferrals(), details)
				}
			}
		}

		// If NO pointer is due now (all are empty, paused, future, awaitingConfirm, or future-parked),
		// ReadyHub MUST NOT report phantom due work!
		if !anyAuthoritativeDue {
			if qg.ReadyHub().HasDueWork(nowMS, 0) {
				selPtr, selPrio, selNext, selVer, selOK := qg.ReadyHub().SelectNext(nowMS, 0)
				var details string
				for _, ps := range ptrs {
					part := qg.partition(ps.partID)
					if part != nil && part.qv2 != nil {
						ev, ok := part.qv2.PointerReadinessEvent(ps.ptr)
						details += fmt.Sprintf(" [b=%d ok=%v kind=%d cnt=%d minAt=%d now=%d await=%v hubAwait=%v]",
							ps.ptr.BucketID, ok, ev.Kind, ev.Count, ev.MinAtMS, nowMS, ev.AwaitingConfirm, qg.ReadyHub().IsAwaitingConfirm(ps.ptr))
					}
				}
				t.Fatalf("seed=%d step=%d (%s): ReadyHub reports phantom due work (selOK=%v selBucket=%d selPrio=%d selNext=%d selVer=%d hubLen=%d)%s",
					seed, step, label, selOK, selPtr.BucketID, selPrio, selNext, selVer, qg.ReadyHub().Len(), details)
			}
		}

		// Verify NextReadyWakeMS is strictly read-only (never mutates SelectSeq,
		// ReadyHub membership, or ptrToPart) and agrees on immediate due work.
		selSeqBefore := qg.ReadyHub().SelectSeq()
		hubLenBefore := qg.ReadyHub().Len()
		p2pBefore := ptrToPartLen()
		wakeMS := qg.NextReadyWakeMS(nowMS, 0)
		require.Equal(t, selSeqBefore, qg.ReadyHub().SelectSeq(),
			"seed=%d step=%d (%s): NextReadyWakeMS mutated ReadyHub.SelectSeq", seed, step, label)
		require.Equal(t, hubLenBefore, qg.ReadyHub().Len(),
			"seed=%d step=%d (%s): NextReadyWakeMS mutated ReadyHub.Len", seed, step, label)
		require.Equal(t, p2pBefore, ptrToPartLen(),
			"seed=%d step=%d (%s): NextReadyWakeMS mutated ptrToPart", seed, step, label)
		if anyAuthoritativeDue {
			require.Equal(t, nowMS, wakeMS,
				"seed=%d step=%d (%s): NextReadyWakeMS=%d != nowMS=%d while authoritative due work exists",
				seed, step, label, wakeMS, nowMS)
		}
	}

	for step := range steps {
		op := rng.IntN(14)
		switch op {
		case 0, 1: // Enqueue (normal, FIFO, far-future cold, or with PriorityHint)
			ps := ptrs[rng.IntN(len(ptrs))]
			itemSeq++
			now := clk.NowMS()
			atMS := now - 1
			if rng.IntN(3) == 0 {
				atMS = now + 120_000 // future / direct-cold
			}
			itemID := fmt.Appendf(nil, "s%d-st%d-%d", seed, step, itemSeq)
			req := stqueue.EnqueueReq{
				Pointer:    ps.ptr,
				ItemID:     itemID,
				GroupID:    testBytes16(byte(0x50 + (itemSeq % 100))),
				AtMS:       atMS,
				Sequential: ps.sequential,
				Payload:    []byte("body"),
			}
			if rng.IntN(3) == 0 {
				prioVer++
				req.PriorityHint = uint16(50 + rng.IntN(150))
				req.PriorityScopeLevel = stqueue.ScopeLevelL4
				req.PriorityVersion = prioVer
			}
			_, err := qg.Enqueue(ctx, ps.partID, partEpoch[ps.partID], req)
			require.NoError(t, err)
			items = append(items, trackedItem{partID: ps.partID, ptr: ps.ptr, itemIDHash: stqueue.HashItemID(itemID)})
			logf("step=%d enqueue bucket=%d seq=%v future=%v prioHint=%d", step, ps.ptr.BucketID, ps.sequential, atMS > now, req.PriorityHint)
			checkProjectionInvariants(step, "enqueue")

		case 2: // ClaimWorkAnyPartition (provisional) + optional competing ClaimBatch on same pointer
			cid := fmt.Sprintf("w-%d", step)
			pid, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
				ClientID:    cid,
				MaxItems:    1,
				LeaseTTLMS:  30_000,
				Provisional: true,
				MaxWait:     0,
			})
			require.NoError(t, err)
			if len(resp.Items) > 0 {
				leases = append(leases, trackedLease{
					partID:      pid,
					ptr:         resp.Pointer,
					item:        resp.Items[0],
					provisional: true,
					clientID:    cid,
					expiresAtMS: resp.Items[0].LeaseExpiresAtMS,
				})
				logf("step=%d claimWork bucket=%d", step, resp.Pointer.BucketID)
				if rng.IntN(2) == 0 {
					part := qg.partition(pid)
					batchResp, berr := qg.ClaimBatch(ctx, pid, partEpoch[pid], queueengine.ClaimBatchReq{
						Pointer:     resp.Pointer,
						MaxItems:    1,
						LeaseTTLMS:  30_000,
						Provisional: true,
						ClientID:    cid + "-racer",
					})
					require.NoError(t, berr)
					if len(batchResp.Items) == 0 {
						if part != nil && part.qv2 != nil {
							if ev, okEv := part.qv2.PointerReadinessEvent(resp.Pointer); okEv && ev.Kind == stqueue.ReadyEventReady && ev.AwaitingConfirm {
								require.True(t, batchResp.AwaitingConfirm,
									"seed=%d step=%d: empty ClaimBatch on provisionally-blocked pointer (bucket=%d) must return AwaitingConfirm=true, got %+v",
									seed, step, resp.Pointer.BucketID, batchResp)
							}
						}
					} else {
						conv := convertClaimedItems(batchResp.Items, clk.NowMS())
						leases = append(leases, trackedLease{
							partID:      pid,
							ptr:         resp.Pointer,
							item:        conv[0],
							provisional: true,
							clientID:    cid + "-racer",
							expiresAtMS: conv[0].LeaseExpiresAtMS,
						})
					}
				}
			}
			checkProjectionInvariants(step, "claimWork")

		case 3: // ReleaseVolatileTokens or Confirm+Ack an existing lease
			if len(leases) > 0 {
				idx := rng.IntN(len(leases))
				l := leases[idx]
				leases[idx] = leases[len(leases)-1]
				leases = leases[:len(leases)-1]
				if l.provisional && rng.IntN(2) == 0 {
					qg.ReleaseVolatileTokens(l.partID, []stqueue.ClaimedItem{l.item})
					logf("step=%d releaseVolatile bucket=%d", step, l.ptr.BucketID)
				} else {
					tok := l.item.LogicalToken
					if l.provisional {
						conf, cerr := qg.ConfirmLease(ctx, l.partID, partEpoch[l.partID], queueengine.ConfirmLeaseReq{
							ItemKey:    l.item.ItemIDHash,
							Token:      tok,
							LeaseTTLMS: 30_000,
							ClientID:   l.clientID,
						})
						if cerr == nil {
							tok = conf.Token
						} else {
							continue
						}
					}
					_ = qg.AckLease(ctx, l.partID, partEpoch[l.partID], queueengine.AckLeaseReq{
						ItemKey:  l.item.ItemIDHash,
						Token:    tok,
						ClientID: l.clientID,
					})
					logf("step=%d ack bucket=%d", step, l.ptr.BucketID)
				}
				checkProjectionInvariants(step, "releaseOrAck")
			}

		case 4: // ParkBucket + optional clock advance past park + probeReadyIntoHub
			ps := ptrs[rng.IntN(len(ptrs))]
			_ = qg.ParkBucket(ctx, ps.partID, partEpoch[ps.partID], stqueue.ParkBucketReq{
				Pointer: ps.ptr,
				TTLMS:   50,
			})
			if rng.IntN(2) == 0 {
				clk.Advance(60 * time.Millisecond)
				_, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
					ClientID: fmt.Sprintf("park-probe-%d", step), MaxItems: 1, LeaseTTLMS: 30_000, Provisional: true, MaxWait: 0,
				})
				require.NoError(t, err)
				if len(resp.Items) > 0 {
					leases = append(leases, trackedLease{
						partID:      resp.Items[0].LogicalToken.PartitionID,
						ptr:         resp.Pointer,
						item:        resp.Items[0],
						provisional: true,
						clientID:    fmt.Sprintf("park-probe-%d", step),
						expiresAtMS: resp.Items[0].LeaseExpiresAtMS,
					})
				}
			}
			logf("step=%d park bucket=%d", step, ps.ptr.BucketID)
			checkProjectionInvariants(step, "park")

		case 5: // PauseScope / UnpauseScope (L1 or L4; 50% normal RPC, 50% WAL-applied without RPC post-hook)
			ps := ptrs[rng.IntN(len(ptrs))]
			pauseVer++
			useL1 := rng.IntN(3) == 0
			var level uint8
			var scopeID [16]byte
			var stateMap map[[16]byte]bool
			if useL1 {
				level = stqueue.ScopeLevelL1
				scopeID = ps.ptr.Scope.L1
				stateMap = pausedL1[ps.partID]
			} else {
				level = stqueue.ScopeLevelL4
				scopeID = ps.ptr.Scope.L4
				stateMap = pausedL4[ps.partID]
			}
			wasPaused := stateMap[scopeID]
			req := stqueue.PauseScopeReq{
				Level:   level,
				ScopeID: scopeID,
				Version: pauseVer,
			}
			simulateUnknown := rng.IntN(2) == 0
			if !wasPaused {
				if simulateUnknown {
					part := qg.partition(ps.partID)
					require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
					require.NoError(t, part.qv2.PauseScope(ctx, req))
				} else {
					require.NoError(t, qg.PauseScope(ctx, ps.partID, partEpoch[ps.partID], req))
				}
				stateMap[scopeID] = true
				logf("step=%d pause part=%d lvl=%d unknown=%v", step, ps.partID, level, simulateUnknown)
			} else {
				if simulateUnknown {
					part := qg.partition(ps.partID)
					require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
					require.NoError(t, part.qv2.UnpauseScope(ctx, req))
				} else {
					require.NoError(t, qg.UnpauseScope(ctx, ps.partID, partEpoch[ps.partID], req))
				}
				stateMap[scopeID] = false
				logf("step=%d unpause part=%d lvl=%d unknown=%v", step, ps.partID, level, simulateUnknown)
			}
			checkProjectionInvariants(step, "pauseToggle")

		case 6: // SetScopePriority (50% normal RPC, 50% WAL-applied without RPC post-hook)
			ps := ptrs[rng.IntN(len(ptrs))]
			prioVer++
			req := stqueue.SetScopePriorityReq{
				Level:    stqueue.ScopeLevelL4,
				ScopeID:  ps.ptr.Scope.L4,
				Priority: uint16(20 + rng.IntN(200)),
				Version:  prioVer,
			}
			simulateUnknown := rng.IntN(2) == 0
			if simulateUnknown {
				part := qg.partition(ps.partID)
				require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
				require.NoError(t, part.qv2.SetScopePriority(ctx, req))
			} else {
				require.NoError(t, qg.SetScopePriority(ctx, ps.partID, partEpoch[ps.partID], req))
			}
			logf("step=%d setPriority part=%d prio=%d unknown=%v", step, ps.partID, req.Priority, simulateUnknown)
			checkProjectionInvariants(step, "setScopePriority")

		case 7: // PromoteDueColdPointers + ProbeOverflowIntoHub + SyncReadyHub
			_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
			qg.ProbeOverflowIntoHub(ctx, clk.NowMS(), 0, rng.IntN(2) == 0)
			if rng.IntN(2) == 0 {
				require.NoError(t, qg.SyncReadyHub(ctx))
				logf("step=%d promote+probe+sync", step)
				checkProjectionInvariants(step, "syncReadyHub")
			} else {
				logf("step=%d promote+probe", step)
				checkProjectionInvariants(step, "promoteProbe")
			}

		case 8: // Step-down to Follower (concurrently racing SyncReadyHub / PromoteDueColdPointers) then re-promote
			var raceWG sync.WaitGroup
			raceWG.Add(1)
			go func() {
				defer raceWG.Done()
				_ = qg.SyncReadyHub(ctx)
				_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
			}()
			qg.SetRole(queueengine.RoleFollower)
			raceWG.Wait()
			var kept []trackedLease
			for _, l := range leases {
				if !l.provisional {
					kept = append(kept, l)
				}
			}
			leases = kept
			logf("step=%d stepDownFollower", step)
			checkProjectionInvariants(step, "stepDownFollower")

			qg.OnBecamePrimary()
			logf("step=%d rePromotePrimary", step)
			checkProjectionInvariants(step, "rePromotePrimary")

		case 9: // Clock advance (small or past future items) + Scavenge/Unpark
			if rng.IntN(3) == 0 {
				clk.Advance(130 * time.Second)
			} else {
				clk.Advance(25 * time.Millisecond)
			}
			for _, pid := range partIDs {
				_, _, _, _ = qg.RunPartitionLeaderMaint(ctx, pid, partEpoch[pid], clk.NowMS(), stqueue.ScavengeReq{}, 64)
			}
			nowAfter := clk.NowMS()
			var stillLive []trackedLease
			for _, l := range leases {
				if l.expiresAtMS > nowAfter {
					stillLive = append(stillLive, l)
				}
			}
			leases = stillLive
			logf("step=%d clockAdvance+maint", step)
			checkProjectionInvariants(step, "clockAdvanceMaint")

		case 10: // Concurrent probe + WakeGroup race
			ps := ptrs[rng.IntN(len(ptrs))]
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				qg.ProbeOverflowIntoHub(ctx, clk.NowMS(), 0, true)
			}()
			_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
			_ = qg.WakeGroup(ctx, ps.partID, partEpoch[ps.partID], stqueue.WakeGroupReq{Pointer: &ps.ptr})
			wg.Wait()
			logf("step=%d concurrentProbeWake", step)
			checkProjectionInvariants(step, "concurrentProbeWake")

		case 11: // Unpark expired
			for _, pid := range partIDs {
				_, _, _ = qg.UnparkExpired(ctx, pid, partEpoch[pid], clk.NowMS(), 64)
			}
			logf("step=%d unparkExpired", step)
			checkProjectionInvariants(step, "unparkExpired")

		case 12: // CancelItem
			if len(items) > 0 {
				idx := rng.IntN(len(items))
				it := items[idx]
				items[idx] = items[len(items)-1]
				items = items[:len(items)-1]
				_ = qg.CancelItem(ctx, it.partID, partEpoch[it.partID], stqueue.CancelItemReq{
					Pointer:    it.ptr,
					ItemIDHash: it.itemIDHash,
				})
				logf("step=%d cancelItem bucket=%d", step, it.ptr.BucketID)
				checkProjectionInvariants(step, "cancelItem")
			}

		case 13: // FreezePartition racing publishers -> assert evicted -> UnfreezePartition
			pid := partIDs[rng.IntN(len(partIDs))]
			ep := partEpoch[pid]
			var raceWG sync.WaitGroup
			raceWG.Add(1)
			go func() {
				defer raceWG.Done()
				_ = qg.SyncReadyHub(ctx)
				_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
				qg.ProbeOverflowIntoHub(ctx, clk.NowMS(), 0, true)
			}()
			_, ferr := qg.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   pid,
				ExpectedEpoch: ep,
			})
			raceWG.Wait()
			require.NoError(t, ferr)
			// Verify no pointers from the frozen partition survive in ptrToPart or ReadyHub.
			checkProjectionInvariants(step, "freezePartition")

			nextEp := ep + 1
			_, uerr := qg.UnfreezePartition(ctx, PartUnfreezeReq{
				PartitionID:   pid,
				ExpectedEpoch: ep,
				NewEpoch:      nextEp,
			})
			require.NoError(t, uerr)
			partEpoch[pid] = nextEp
			// Drop stale-epoch tracked leases for this partition.
			var kept []trackedLease
			for _, l := range leases {
				if l.partID != pid {
					kept = append(kept, l)
				}
			}
			leases = kept
			require.NoError(t, qg.SyncReadyHub(ctx))
			logf("step=%d freeze+unfreeze part=%d epoch=%d->%d", step, pid, ep, nextEp)
			checkProjectionInvariants(step, "syncReadyHub")
		}
	}

	// End-of-seed drain & resource-return gate (Rules 2 & 7).
	for _, pid := range partIDs {
		for l1, isP := range pausedL1[pid] {
			if isP {
				pauseVer++
				require.NoError(t, qg.UnpauseScope(ctx, pid, partEpoch[pid], stqueue.PauseScopeReq{
					Level: stqueue.ScopeLevelL1, ScopeID: l1, Version: pauseVer,
				}))
				pausedL1[pid][l1] = false
			}
		}
		for l4, isP := range pausedL4[pid] {
			if isP {
				pauseVer++
				require.NoError(t, qg.UnpauseScope(ctx, pid, partEpoch[pid], stqueue.PauseScopeReq{
					Level: stqueue.ScopeLevelL4, ScopeID: l4, Version: pauseVer,
				}))
				pausedL4[pid][l4] = false
			}
		}
	}
	clk.Advance(10 * time.Minute)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	for _, pid := range partIDs {
		for {
			sc, unp, serr, uerr := qg.RunPartitionLeaderMaint(ctx, pid, partEpoch[pid], clk.NowMS(), stqueue.ScavengeReq{MaxItems: 256}, 256)
			require.NoError(t, serr)
			require.NoError(t, uerr)
			if sc.Requeued == 0 && sc.DroppedCanceled == 0 && sc.ScavengeDropped == 0 && unp.Unparked == 0 && !unp.HasMore {
				break
			}
		}
	}
	_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
	for {
		pid, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
			ClientID: "final-drain", MaxItems: 16, LeaseTTLMS: 60_000, Provisional: false, MaxWait: 0,
		})
		require.NoError(t, err)
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			require.NoError(t, qg.AckLease(ctx, pid, partEpoch[pid], queueengine.AckLeaseReq{
				ItemKey: it.ItemIDHash, Token: it.LogicalToken, ClientID: "final-drain",
			}))
		}
	}
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.NoError(t, qg.SyncReadyHub(ctx))
	require.NoError(t, qg.ReadyHub().VerifyInvariants())
	if !sharedHubMode {
		require.Zero(t, qg.ReadyHub().Len(), "seed=%d: ReadyHub not empty after drain", seed)
		require.Zero(t, qg.ReadyHub().BudgetGranted(), "seed=%d: ElasticReadyHubBudget credits leaked after drain", seed)
	} else {
		for _, ps := range ptrs {
			require.False(t, qg.ReadyHub().HasPointer(ps.ptr),
				"seed=%d: shared ReadyHub leaked bucket=%d after drain", seed, ps.ptr.BucketID)
		}
		if !lowCap {
			require.True(t, qg.ReadyHub().HasPointer(siblingPtr),
				"seed=%d: shared ReadyHub lost sibling pointer after drain", seed)
		}
	}
	require.Zero(t, ptrToPartLen(), "seed=%d: ptrToPart leaked after drain", seed)
	require.Zero(t, qg.QueueIDPointerCacheLen(), "seed=%d: qidToPtr cache leaked after drain", seed)

	// Exercise resetGroupMemory / WipeForInstall path: ensure ReadyHub + ptrToPart stay
	// clean (and sibling entry survives in shared mode).
	qg.SetRole(queueengine.RoleFollower)
	require.NoError(t, qg.WipeForInstall())
	require.NoError(t, qg.ReadyHub().VerifyInvariants())
	require.Zero(t, ptrToPartLen(), "seed=%d: ptrToPart non-empty after WipeForInstall", seed)
	if !sharedHubMode {
		require.Zero(t, qg.ReadyHub().Len(), "seed=%d: ReadyHub non-empty after WipeForInstall", seed)
		require.Zero(t, qg.ReadyHub().BudgetGranted(), "seed=%d: budget leaked after WipeForInstall", seed)
	} else {
		for _, ps := range ptrs {
			require.False(t, qg.ReadyHub().HasPointer(ps.ptr),
				"seed=%d: shared ReadyHub leaked bucket=%d after WipeForInstall", seed, ps.ptr.BucketID)
		}
		if !lowCap {
			require.True(t, qg.ReadyHub().HasPointer(siblingPtr),
				"seed=%d: WipeForInstall corrupted sibling entry in shared ReadyHub", seed)
		}
	}
}

// TestQueueGroupReadinessProjectionConcurrentStress runs concurrent mutators,
// probes/resyncs, and partition/role lifecycle invalidations under -race,
// -tags=lockrank, and -tags=invariants across both owned (low-cap overflow) and
// shared ReadyHub modes.
func TestQueueGroupReadinessProjectionConcurrentStress(t *testing.T) {
	for _, sharedHubMode := range []bool{false, true} {
		name := "owned_lowcap"
		if sharedHubMode {
			name = "shared_lowcap"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
			budget := queueengine.NewElasticReadyHubBudget(queueengine.ElasticReadyHubBudgetConfig{
				TotalEntries: 64,
				PerHubFloor:  2,
			})
			readyOpts := &queueengine.ReadyHubOptions{
				Clock:      clk,
				MaxEntries: 3,
				Budget:     budget,
			}
			var sharedHub *queueengine.ReadyHub
			if sharedHubMode {
				sharedHub = queueengine.NewReadyHubWithOptions(*readyOpts)
				t.Cleanup(func() { sharedHub.Close() })
				sharedHub.OnReadyEvent(stqueue.ReadyEvent{
					Kind:     stqueue.ReadyEventReady,
					Pointer:  stqueue.PointerKey{Scope: stqueue.ScopePath{L1: testBytes16(0xEE), L4: testBytes16(0xEF)}, BucketID: 999},
					MinAtMS:  clk.NowMS() + 3600_000,
					Count:    1,
					Priority: 100,
				})
			}

			qg := openProjectionTestQueueGroup(t, clk, 0x7711, sharedHub, readyOpts, true, 1, 2)
			l1 := testBytes16(0xC1)
			l4A := testBytes16(0xD1)
			l4B := testBytes16(0xD2)
			part1Ptrs := []stqueue.PointerKey{
				{Scope: stqueue.ScopePath{L1: l1, L4: l4A}, BucketID: 1},
				{Scope: stqueue.ScopePath{L1: l1, L4: l4A}, BucketID: 2},
				{Scope: stqueue.ScopePath{L1: l1, L4: l4A}, BucketID: 3},
			}
			part2Ptrs := []stqueue.PointerKey{
				{Scope: stqueue.ScopePath{L1: l1, L4: l4B}, BucketID: 4},
				{Scope: stqueue.ScopePath{L1: l1, L4: l4B}, BucketID: 5},
			}

			var stop atomic.Bool
			var p2Epoch atomic.Uint64
			p2Epoch.Store(1)

			var wg sync.WaitGroup
			// Goroutine 1: live mutations (enqueue hot+cold, claim, park, pause/unpause).
			wg.Add(1)
			go func() {
				defer wg.Done()
				var seq uint64
				for !stop.Load() {
					seq++
					now := clk.NowMS()
					at := now - 1
					if seq%3 == 0 {
						at = now + 90_000
					}
					pid := partition.PartitionID(1)
					ep := partition.OwnershipEpoch(1)
					ptr := part1Ptrs[seq%uint64(len(part1Ptrs))]
					if seq%2 == 0 {
						pid = 2
						ep = partition.OwnershipEpoch(p2Epoch.Load())
						ptr = part2Ptrs[seq%uint64(len(part2Ptrs))]
					}
					_, _ = qg.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
						Pointer:            ptr,
						ItemID:             fmt.Appendf(nil, "stress-%d", seq),
						GroupID:            testBytes16(byte(seq % 64)),
						AtMS:               at,
						PriorityHint:       uint16(40 + (seq % 120)),
						PriorityScopeLevel: stqueue.ScopeLevelL4,
						PriorityVersion:    seq,
						Payload:            []byte("p"),
					})
					if seq%5 == 0 {
						_, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
							ClientID: "stress-c", MaxItems: 1, LeaseTTLMS: 10_000, Provisional: true, MaxWait: 0,
						})
						if err == nil && len(resp.Items) > 0 {
							qg.ReleaseVolatileTokens(resp.Items[0].LogicalToken.PartitionID, resp.Items)
						}
					}
					if seq%7 == 0 {
						_ = qg.PauseScope(ctx, 1, 1, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: l4A, Version: seq})
						_ = qg.UnpauseScope(ctx, 1, 1, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: l4A, Version: seq + 1})
					}
				}
			}()

			// Goroutine 2: continuous probes & resyncs racing lifecycle invalidations.
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					_ = qg.SyncReadyHub(ctx)
					_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
					qg.ProbeOverflowIntoHub(ctx, clk.NowMS(), 0, true)
					if p := qg.partition(2); p != nil {
						qg.syncPartitionReadyIntoHub(p)
					}
				}
			}()

			// Main goroutine: lifecycle invalidations (Freeze/Unfreeze part 2, SetRole Follower/Primary).
			for round := range 8 {
				time.Sleep(10 * time.Millisecond)
				if round%2 == 0 {
					ep := partition.OwnershipEpoch(p2Epoch.Load())
					if _, err := qg.FreezePartition(ctx, PartFreezeReq{PartitionID: 2, ExpectedEpoch: ep}); err == nil {
						// While part 2 is frozen, neither ReadyHub nor ptrToPart may hold part 2 pointers.
						for _, p2 := range part2Ptrs {
							require.False(t, qg.ReadyHub().HasPointer(p2),
								"round=%d: frozen partition 2 pointer bucket=%d resurrected in ReadyHub", round, p2.BucketID)
						}
						qg.ptrPartMu.RLock()
						for ptr, pid := range qg.ptrToPart {
							if pid == 2 {
								qg.ptrPartMu.RUnlock()
								t.Fatalf("round=%d: frozen partition 2 pointer bucket=%d resurrected in ptrToPart", round, ptr.BucketID)
							}
						}
						qg.ptrPartMu.RUnlock()
						nextEp := ep + 1
						require.NoError(t, func() error {
							_, uerr := qg.UnfreezePartition(ctx, PartUnfreezeReq{
								PartitionID: 2, ExpectedEpoch: ep, NewEpoch: nextEp,
							})
							return uerr
						}())
						p2Epoch.Store(uint64(nextEp))
					}
				} else {
					qg.SetRole(queueengine.RoleFollower)
					qg.ptrPartMu.RLock()
					p2pLen := len(qg.ptrToPart)
					qg.ptrPartMu.RUnlock()
					require.Zero(t, p2pLen, "round=%d: follower ptrToPart resurrected while racing publishers", round)
					if !sharedHubMode {
						require.Zero(t, qg.ReadyHub().Len(), "round=%d: follower ReadyHub resurrected while racing publishers", round)
					} else {
						for _, p1 := range part1Ptrs {
							require.False(t, qg.ReadyHub().HasPointer(p1), "round=%d: follower leaked p1 bucket=%d into shared hub", round, p1.BucketID)
						}
						for _, p2 := range part2Ptrs {
							require.False(t, qg.ReadyHub().HasPointer(p2), "round=%d: follower leaked p2 bucket=%d into shared hub", round, p2.BucketID)
						}
					}
					qg.OnBecamePrimary()
				}
			}

			stop.Store(true)
			wg.Wait()
			require.NoError(t, qg.ReadyHub().VerifyInvariants())
		})
	}
}

// TestQueueGroupSyncReadyHubOwnedCapRejectDoesNotLeakPtrToPart verifies that
// SyncReadyHub on an owned ReadyHub with MaxEntries < active pointers never
// leaks cap-rejected pointers into ptrToPart.
func TestQueueGroupSyncReadyHubOwnedCapRejectDoesNotLeakPtrToPart(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	readyOpts := &queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 2}
	qg := openProjectionTestQueueGroup(t, clk, 0xA101, nil, readyOpts, true, 1)
	l1 := testBytes16(0x11)
	l4 := testBytes16(0x22)
	for i := uint64(1); i <= 5; i++ {
		_, err := qg.Enqueue(ctx, 1, 1, stqueue.EnqueueReq{
			Pointer: stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1, L4: l4}, BucketID: i},
			ItemID:  fmt.Appendf(nil, "cap-%d", i),
			GroupID: testBytes16(byte(i)),
			AtMS:    clk.NowMS() - 1,
			Payload: []byte("x"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, qg.SyncReadyHub(ctx))
	require.Equal(t, 2, qg.ReadyHub().Len())
	qg.ptrPartMu.RLock()
	p2pLen := len(qg.ptrToPart)
	for ptr := range qg.ptrToPart {
		require.True(t, qg.ReadyHub().HasPointer(ptr), "ptrToPart leaked cap-rejected bucket=%d", ptr.BucketID)
	}
	qg.ptrPartMu.RUnlock()
	require.Equal(t, 2, p2pLen, "ptrToPart must equal ReadyHub.Len after owned SyncReadyHub")
}

// TestQueueGroupSharedHubRapidRoleBounceEvictsStale verifies that a rapid
// SetRole(RoleFollower) -> SetRole(RolePrimary) bounce on a shared ReadyHub
// (!ownsReadyHub) still evicts stale pointers while preserving sibling entries.
func TestQueueGroupSharedHubRapidRoleBounceEvictsStale(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	sharedHub := queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 64})
	t.Cleanup(func() { sharedHub.Close() })

	sibPtr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: testBytes16(0xEE), L4: testBytes16(0xEF)}, BucketID: 99}
	sharedHub.OnReadyEvent(stqueue.ReadyEvent{
		Kind: stqueue.ReadyEventReady, Pointer: sibPtr, MinAtMS: clk.NowMS() + 60_000, Count: 1, Priority: 100,
	})

	qg := openProjectionTestQueueGroup(t, clk, 0xA102, sharedHub, nil, true, 1)
	ptr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: testBytes16(0x31), L4: testBytes16(0x32)}, BucketID: 1}
	_, err := qg.Enqueue(ctx, 1, 1, stqueue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("bounce-1"), GroupID: testBytes16(1), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.True(t, sharedHub.HasPointer(ptr))

	// Race rapid Follower -> Primary bounces concurrently.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		qg.SetRole(queueengine.RoleFollower)
	}()
	go func() {
		defer wg.Done()
		qg.SetRole(queueengine.RolePrimary)
	}()
	wg.Wait()

	// Final step-down must always leave ptr evicted and sibPtr intact.
	qg.SetRole(queueengine.RoleFollower)
	require.False(t, sharedHub.HasPointer(ptr), "shared hub leaked ptr after rapid bounce")
	require.True(t, sharedHub.HasPointer(sibPtr), "shared hub dropped sibling pointer")
	require.NoError(t, sharedHub.VerifyInvariants())
}

// TestQueueGroupFrozenPartitionExcludedFromPriorityPartsAndHub verifies item #8
// (frozen partition excluded from lock-free priorityParts) and item #1
// (evictPartitionFromReadyHub clears ReadyHub + ptrToPart and bumps syncGen).
func TestQueueGroupFrozenPartitionExcludedFromPriorityPartsAndHub(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	qg := openProjectionTestQueueGroup(t, clk, 0xA103, nil, &queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 64}, true, 1, 2)
	l1 := testBytes16(0x41)
	l4 := testBytes16(0x42)
	p1 := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1, L4: l4}, BucketID: 1}
	p2 := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1, L4: l4}, BucketID: 2}

	// Set explicit priority 200 on partition 1 and 50 on partition 2 for same L4.
	require.NoError(t, qg.SetScopePriority(ctx, 1, 1, stqueue.SetScopePriorityReq{
		Level: stqueue.ScopeLevelL4, ScopeID: l4, Priority: 200, Version: 1,
	}))
	require.NoError(t, qg.SetScopePriority(ctx, 2, 1, stqueue.SetScopePriorityReq{
		Level: stqueue.ScopeLevelL4, ScopeID: l4, Priority: 50, Version: 1,
	}))
	_, err := qg.Enqueue(ctx, 1, 1, stqueue.EnqueueReq{
		Pointer: p1, ItemID: []byte("f1"), GroupID: testBytes16(1), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)
	_, err = qg.Enqueue(ctx, 2, 1, stqueue.EnqueueReq{
		Pointer: p2, ItemID: []byte("f2"), GroupID: testBytes16(2), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.Equal(t, uint16(200), qg.resolvePriorityLockFree(p2))

	syncBefore := qg.ReadyHub().SyncGen()
	_, err = qg.FreezePartition(ctx, PartFreezeReq{PartitionID: 1, ExpectedEpoch: 1})
	require.NoError(t, err)
	require.Greater(t, qg.ReadyHub().SyncGen(), syncBefore, "FreezePartition must bump ReadyHub.SyncGen via EvictPointers")
	require.False(t, qg.ReadyHub().HasPointer(p1), "frozen partition 1 pointer must be evicted from ReadyHub")
	require.True(t, qg.ReadyHub().HasPointer(p2), "active partition 2 pointer must remain in ReadyHub")
	// Partition 1 is now frozen so resolvePriorityLockFree must skip it and return partition 2's priority 50.
	require.Equal(t, uint16(50), qg.resolvePriorityLockFree(p2))
}

// TestQueueGroupNextReadyWakeMSIsReadOnlyAndSeesExpiredParks verifies item #9:
// NextReadyWakeMS is strictly read-only (does not bump SelectSeq or mutate
// ReadyHub/ptrToPart), and SyncReadyHub seeds expired-park pointers via
// ExpiredParkedReadyEvents.
func TestQueueGroupNextReadyWakeMSIsReadOnlyAndSeesExpiredParks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	qg := openProjectionTestQueueGroup(t, clk, 0xA104, nil, &queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 64}, true, 1)
	ptr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: testBytes16(0x51), L4: testBytes16(0x52)}, BucketID: 1}
	_, err := qg.Enqueue(ctx, 1, 1, stqueue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("pk-1"), GroupID: testBytes16(1), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.ParkBucket(ctx, 1, 1, stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 100}))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.False(t, qg.ReadyHub().HasPointer(ptr))

	// Advance past park TTL without calling UnparkExpired yet.
	clk.Advance(150 * time.Millisecond)
	nowMS := clk.NowMS()

	// NextReadyWakeMS must detect the expired park as immediately due WITHOUT mutating SelectSeq or ReadyHub!
	selBefore := qg.ReadyHub().SelectSeq()
	require.Equal(t, nowMS, qg.NextReadyWakeMS(nowMS, 0))
	require.Equal(t, selBefore, qg.ReadyHub().SelectSeq(), "NextReadyWakeMS must not mutate SelectSeq")
	require.False(t, qg.ReadyHub().HasPointer(ptr), "NextReadyWakeMS must not mutate ReadyHub")

	// SyncReadyHub must seed expired-park pointers into ReadyHub + ptrToPart.
	require.NoError(t, qg.SyncReadyHub(ctx))
	require.True(t, qg.ReadyHub().HasPointer(ptr), "SyncReadyHub must seed expired-park pointer")
	require.True(t, qg.ReadyHub().HasDueWork(nowMS, 0))
}

// TestQueueGroupExpiredParkUnpauseAndColdEventSeqFencing verifies:
//   - OpUnpauseScope & PointerReadinessEvent treat expired parks as due (not parked)
//   - PromoteDueColdPointers keeps valid EventSeq fencing on cold-only pointers
func TestQueueGroupExpiredParkUnpauseAndColdEventSeqFencing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	qg := openProjectionTestQueueGroup(t, clk, 0xA105, nil, &queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 64}, true, 1)
	l1 := testBytes16(0x61)
	l4 := testBytes16(0x62)
	ptr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1, L4: l4}, BucketID: 1}
	_, err := qg.Enqueue(ctx, 1, 1, stqueue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("ep-1"), GroupID: testBytes16(1), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.ParkBucket(ctx, 1, 1, stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 100}))
	require.NoError(t, qg.PauseScope(ctx, 1, 1, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: l4, Version: 1}))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	// Advance past park expiry while paused, then unpause via WAL-applied
	// Partition.UnpauseScope directly (simulating ErrMutationOutcomeUnknown).
	clk.Advance(150 * time.Millisecond)
	part := qg.partition(1)
	require.NoError(t, part.qv2.UnpauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: l4, Version: 2}))

	ev, ok := part.qv2.PointerReadinessEvent(ptr)
	require.True(t, ok)
	require.Equal(t, stqueue.ReadyEventReady, ev.Kind, "PointerReadinessEvent must not return ReadyEventParked for expired park")
	require.True(t, qg.ReadyHub().HasDueWork(clk.NowMS(), 0), "OpUnpauseScope must publish expired-park pointer to ReadyHub")
}

// TestQueueGroupSharedHubCloseEvictsAfterRuntimeClose verifies that closing a
// primary QueueGroup sharing a ReadyHub (!ownsReadyHub) while publishers race
// leaves zero leaked pointers in the shared hub or ptrToPart while preserving
// sibling entries.
func TestQueueGroupSharedHubCloseEvictsAfterRuntimeClose(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))
	sharedHub := queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 64})
	t.Cleanup(func() { sharedHub.Close() })

	sibPtr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: testBytes16(0xEE), L4: testBytes16(0xEF)}, BucketID: 99}
	sharedHub.OnReadyEvent(stqueue.ReadyEvent{
		Kind: stqueue.ReadyEventReady, Pointer: sibPtr, MinAtMS: clk.NowMS() + 60_000, Count: 1, Priority: 100,
	})

	qg := openProjectionTestQueueGroup(t, clk, 0xA106, sharedHub, nil, true, 1)
	ptr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: testBytes16(0x71), L4: testBytes16(0x72)}, BucketID: 1}
	_, err := qg.Enqueue(ctx, 1, 1, stqueue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("close-1"), GroupID: testBytes16(1), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.True(t, sharedHub.HasPointer(ptr))

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			_ = qg.SyncReadyHub(ctx)
			_, _ = qg.PromoteDueColdPointers(ctx, clk.NowMS())
		}
	}()
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, qg.Close())
	stop.Store(true)
	wg.Wait()

	require.False(t, sharedHub.HasPointer(ptr), "Close() leaked pointer into shared ReadyHub")
	require.True(t, sharedHub.HasPointer(sibPtr), "Close() dropped sibling pointer from shared ReadyHub")
	qg.ptrPartMu.RLock()
	p2pLen := len(qg.ptrToPart)
	qg.ptrPartMu.RUnlock()
	require.Zero(t, p2pLen, "Close() left non-empty ptrToPart")
	require.NoError(t, sharedHub.VerifyInvariants())
}

// TestQueueGroupMarkCPActivatedRefreshesPriorityParts verifies that when a
// destination partition activates via ActivatePartition (qPartOpActivate with
// cpActivatedEpoch == 0) and later receives MarkCPActivated, priorityParts is
// refreshed BEFORE syncPartitionReadyIntoHub so ReadyHub indexes the migrated
// partition's scope/pointer priorities instead of falling back to default.
func TestQueueGroupMarkCPActivatedRefreshesPriorityParts(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC))
	qg := openProjectionTestQueueGroup(t, clk, 0xA107, nil, &queueengine.ReadyHubOptions{Clock: clk, MaxEntries: 64}, true, 1)

	const dstPartID = partition.PartitionID(2)
	const dstEpoch = partition.OwnershipEpoch(2)

	// Step 1: Activate destination partition via qPartOpActivate while CP has not
	// yet committed OwnerActivated (cpActivatedEpoch == 0).
	_, err := qg.ActivatePartition(ctx, PartActivateReq{
		PartitionID: dstPartID,
		Epoch:       dstEpoch,
	}, nil)
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	dstPart := qg.partition(dstPartID)
	require.NotNil(t, dstPart)
	require.False(t, dstPart.isActiveForReady(), "partition must remain inactive for ReadyHub before MarkCPActivated")

	// Seed migrated priority + due work on dstPart (as imported by snapshot prior
	// to CP activation).
	l1 := testBytes16(0x81)
	l4 := testBytes16(0x82)
	ptr := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: l1, L4: l4}, BucketID: 1}
	require.NoError(t, dstPart.qv2.SetScopePriority(ctx, stqueue.SetScopePriorityReq{
		Level: stqueue.ScopeLevelL4, ScopeID: l4, Priority: 222, Version: 1,
	}))
	_, err = dstPart.qv2.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("mig-1"), GroupID: testBytes16(1), AtMS: clk.NowMS() - 1, Payload: []byte("x"),
	})
	require.NoError(t, err)

	// Before MarkCPActivated, dstPart is excluded from priorityParts and ReadyHub.
	require.Equal(t, uint16(stqueue.DefaultScopePriority), qg.resolvePriorityLockFree(ptr))
	require.False(t, qg.ReadyHub().HasPointer(ptr))

	// Step 2: CP commits OwnerActivated=true -> MarkCPActivated must refresh
	// priorityParts BEFORE syncPartitionReadyIntoHub populates ReadyHub.
	qg.MarkCPActivated(dstPartID, dstEpoch)

	require.True(t, dstPart.isActiveForReady())
	require.Equal(t, uint16(222), qg.resolvePriorityLockFree(ptr),
		"MarkCPActivated must refresh priorityParts so lock-free resolver sees migrated partition priorities")
	require.Equal(t, uint16(222), qg.resolveScopePriorityLockFree(stqueue.ScopeLevelL4, ptr.Scope),
		"MarkCPActivated must refresh priorityParts so scope resolver sees migrated partition priorities")
	gotPrio, resident := qg.ReadyHub().IndexedPriority(ptr)
	require.True(t, resident, "MarkCPActivated must sync active partition pointers into ReadyHub")
	require.Equal(t, uint16(222), gotPrio, "ReadyHub must index migrated partition priority weight, not default")
	require.NoError(t, qg.ReadyHub().VerifyInvariants())
}
