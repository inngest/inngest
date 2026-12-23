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
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestQueueGroupWakeupLivenessFuzz is a general, non-specific randomized
// stateful liveness and work-conservation fuzzer for QueueGroup wakeup paths
// under DeferEngineApply=true.
//
// It exercises all public mutation producers (due & far-future Enqueue,
// EnqueueBatch, ReleaseVolatileTokens, Requeue, CancelItem, PauseScope /
// UnpauseScope, competing non-blocking claims, and intermittent deferred-apply
// flushes) concurrently against all four long-poll waiter classes:
//   - Unscoped group ClaimWorkAnyPartition
//   - Partition-targeted ClaimWork
//   - Scoped ClaimWorkScoped (both group-wide and partition-targeted)
//   - Node-multiplexed ClaimWorkNode-style waiter over nodeQueueWakeHub
//
// Using sim.SimClock with a long virtual MaxWait (30s) and a tight wall-clock
// watchdog ensures any lost wakeup fails deterministically rather than hiding
// behind a short poll timeout.
//
// Env knobs:
//   - QUEUE_WAKEUP_FUZZ_SEEDS (default 16)
//   - QUEUE_WAKEUP_FUZZ_ROUNDS (default 18)
//   - QUEUE_WAKEUP_FUZZ_SEED (optional single seed override)
//   - QUEUE_WAKEUP_FUZZ_TRACE=1 (verbose per-round event log)
func TestQueueGroupWakeupLivenessFuzz(t *testing.T) {
	seeds := envIntDefault("QUEUE_WAKEUP_FUZZ_SEEDS", 16)
	rounds := envIntDefault("QUEUE_WAKEUP_FUZZ_ROUNDS", 18)
	trace := os.Getenv("QUEUE_WAKEUP_FUZZ_TRACE") == "1"

	if single := os.Getenv("QUEUE_WAKEUP_FUZZ_SEED"); single != "" {
		s, err := strconv.ParseUint(single, 10, 64)
		require.NoError(t, err, "invalid QUEUE_WAKEUP_FUZZ_SEED")
		runQueueGroupWakeupFuzzSeed(t, s, rounds, trace)
		return
	}

	for i := range seeds {
		seed := uint64(0x57A4E000 + i + 1)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runQueueGroupWakeupFuzzSeed(t, seed, rounds, trace)
		})
	}
}

func envIntDefault(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

type wakeupFuzzItem struct {
	id          string
	key         stqueue.ItemKey
	partID      partition.PartitionID
	ptr         stqueue.PointerKey
	groupID     [16]byte
	atMS        int64
	leased      bool
	provisional bool
	leaseTok    stqueue.LogicalLeaseToken
	wireTok     uint64
	clientID    string
	claimedItem stqueue.ClaimedItem
}

type wakeupFuzzOracle struct {
	mu          sync.Mutex
	items       map[stqueue.ItemKey]*wakeupFuzzItem
	pausedL4    map[partition.PartitionID]map[[16]byte]bool
	pauseVer    uint64
	nextItemSeq int
}

func newWakeupFuzzOracle(partIDs []partition.PartitionID) *wakeupFuzzOracle {
	o := &wakeupFuzzOracle{
		items:    make(map[stqueue.ItemKey]*wakeupFuzzItem),
		pausedL4: make(map[partition.PartitionID]map[[16]byte]bool, len(partIDs)),
	}
	for _, pid := range partIDs {
		o.pausedL4[pid] = make(map[[16]byte]bool)
	}
	return o
}

func (o *wakeupFuzzOracle) isPausedLocked(pid partition.PartitionID, ptr stqueue.PointerKey) bool {
	return o.pausedL4[pid][ptr.Scope.L4]
}

func scopeFilterMatches(f stqueue.ScopeFilter, s stqueue.ScopePath) bool {
	if f.IsZero() {
		return true
	}
	switch f.Level {
	case stqueue.ScopeLevelL1:
		return s.L1 == f.ScopeID
	case stqueue.ScopeLevelL2:
		return s.L2 == f.ScopeID
	case stqueue.ScopeLevelL3:
		return s.L3 == f.ScopeID
	case stqueue.ScopeLevelL4:
		return s.L4 == f.ScopeID
	default:
		return false
	}
}

func (o *wakeupFuzzOracle) hasMatchingDueLocked(nowMS int64, targetPart partition.PartitionID, filter stqueue.ScopeFilter) bool {
	for _, it := range o.items {
		if it.leased || it.atMS > nowMS {
			continue
		}
		if targetPart.Valid() && it.partID != targetPart {
			continue
		}
		if o.isPausedLocked(it.partID, it.ptr) {
			continue
		}
		if !scopeFilterMatches(filter, it.ptr.Scope) {
			continue
		}
		return true
	}
	return false
}

func (o *wakeupFuzzOracle) countDueLocked(nowMS int64) int {
	n := 0
	for _, it := range o.items {
		if !it.leased && it.atMS <= nowMS && !o.isPausedLocked(it.partID, it.ptr) {
			n++
		}
	}
	return n
}

func (o *wakeupFuzzOracle) pickLeasedLocked(rng *rand.Rand, provisionalOnly bool) *wakeupFuzzItem {
	var cands []*wakeupFuzzItem
	for _, it := range o.items {
		if !it.leased {
			continue
		}
		if provisionalOnly && !it.provisional {
			continue
		}
		cands = append(cands, it)
	}
	if len(cands) == 0 {
		return nil
	}
	return cands[rng.IntN(len(cands))]
}

func (o *wakeupFuzzOracle) pickUnleasedLocked(rng *rand.Rand) *wakeupFuzzItem {
	var cands []*wakeupFuzzItem
	for _, it := range o.items {
		if !it.leased {
			cands = append(cands, it)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	return cands[rng.IntN(len(cands))]
}

func runQueueGroupWakeupFuzzSeed(t *testing.T, seed uint64, rounds int, trace bool) {
	t.Helper()

	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	baseTime := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	partIDs := []partition.PartitionID{1, 2}
	maxEntriesChoices := []int{6, 12, 24, 64}
	maxEntries := maxEntriesChoices[rng.IntN(len(maxEntriesChoices))]
	readyOpts := &queueengine.ReadyHubOptions{
		Clock:      clk,
		MaxEntries: maxEntries,
	}

	qg := openFairnessTestQueueGroup(t, clk, seed, readyOpts, true, partIDs...)
	wakeHub := newNodeQueueWakeHub(clk)
	defer wakeHub.Close()
	qg.ReadyHub().SetWakeSink(func(wake int) { wakeHub.SignalShard(1, wake) })
	qg.ReadyHub().SetExternalWaiterCheck(wakeHub.HasWaiters)

	// Build a multi-tenant, multi-pointer namespace across both partitions.
	const (
		numTenants    = 4
		ptrsPerTenant = 10
	)
	type ptrSpec struct {
		partID partition.PartitionID
		ptr    stqueue.PointerKey
	}
	var allPtrs []ptrSpec
	for tenant := 1; tenant <= numTenants; tenant++ {
		l1 := testBytes16(byte(0x10 + tenant))
		for p := 1; p <= ptrsPerTenant; p++ {
			pid := partIDs[(tenant+p)%len(partIDs)]
			l4 := testBytes16(byte(0x40 + tenant*16 + p))
			ptr := stqueue.PointerKey{
				Scope:    stqueue.ScopePath{L1: l1, L4: l4},
				BucketID: uint64(tenant*16 + p),
			}
			allPtrs = append(allPtrs, ptrSpec{partID: pid, ptr: ptr})
		}
	}

	oracle := newWakeupFuzzOracle(partIDs)
	const epoch = partition.OwnershipEpoch(1)

	logf := func(format string, args ...any) {
		if trace {
			t.Logf("[seed=%d] "+format, append([]any{seed}, args...)...)
		}
	}

	enqueueOne := func(ctx context.Context, ps ptrSpec, atMS int64, tag string) error {
		oracle.mu.Lock()
		oracle.nextItemSeq++
		seq := oracle.nextItemSeq
		oracle.mu.Unlock()

		id := fmt.Sprintf("s%d-%s-%d", seed, tag, seq)
		grp := testBytes16(byte(0x80 + (seq % 120)))
		itemKey := stqueue.HashItemID([]byte(id))
		// Insert into oracle before Enqueue so a concurrent waiter that claims
		// the item immediately after WAL commit always sees it in oracle.items.
		oracle.mu.Lock()
		oracle.items[itemKey] = &wakeupFuzzItem{
			id:      id,
			key:     itemKey,
			partID:  ps.partID,
			ptr:     ps.ptr,
			groupID: grp,
			atMS:    atMS,
		}
		oracle.mu.Unlock()
		_, err := qg.Enqueue(ctx, ps.partID, epoch, stqueue.EnqueueReq{
			Pointer: ps.ptr,
			ItemID:  []byte(id),
			GroupID: grp,
			AtMS:    atMS,
			Payload: []byte("p"),
		})
		if err != nil {
			oracle.mu.Lock()
			delete(oracle.items, itemKey)
			oracle.mu.Unlock()
			return err
		}
		logf("enqueue id=%s part=%d atOffset=%dms", id, ps.partID, atMS-clk.NowMS())
		return nil
	}

	recordClaimErr := func(pid partition.PartitionID, resp stqueue.ClaimWorkResp, clientID string) error {
		nowMS := clk.NowMS()
		oracle.mu.Lock()
		defer oracle.mu.Unlock()
		for _, ci := range resp.Items {
			it, exists := oracle.items[ci.ItemIDHash]
			if !exists {
				return fmt.Errorf("claimed unknown item %x", ci.ItemIDHash)
			}
			if it.leased {
				return fmt.Errorf("double-claimed actively leased item %s", it.id)
			}
			if it.atMS > nowMS {
				return fmt.Errorf("claimed future item %s (at=%d > now=%d)", it.id, it.atMS, nowMS)
			}
			if oracle.isPausedLocked(it.partID, it.ptr) {
				return fmt.Errorf("claimed paused item %s", it.id)
			}
			if it.partID != pid {
				return fmt.Errorf("item %s claimed from wrong partition (got %d want %d)", it.id, pid, it.partID)
			}
			it.leased = true
			it.provisional = ci.Provisional
			it.leaseTok = ci.LogicalToken
			it.wireTok = ci.LeaseToken
			it.clientID = clientID
			it.claimedItem = ci
		}
		return nil
	}

	recordClaim := func(t *testing.T, pid partition.PartitionID, resp stqueue.ClaimWorkResp, clientID string) {
		t.Helper()
		require.NoError(t, recordClaimErr(pid, resp, clientID))
	}

	// releaseOrComplete randomly releases a provisional item back to due-now,
	// requeues a confirmed item, or completes/acks it.
	mutateLeased := func(ctx context.Context, preferDueReturn bool) (returnedDue bool, targetPtr ptrSpec) {
		oracle.mu.Lock()
		var it *wakeupFuzzItem
		if preferDueReturn {
			it = oracle.pickLeasedLocked(rng, true)
			if it == nil {
				it = oracle.pickLeasedLocked(rng, false)
			}
		} else {
			it = oracle.pickLeasedLocked(rng, false)
		}
		if it == nil {
			oracle.mu.Unlock()
			return false, ptrSpec{}
		}
		snap := *it
		oracle.mu.Unlock()

		if snap.provisional && (preferDueReturn || rng.IntN(3) != 0) {
			// Mark unleased in oracle strictly before ReleaseVolatileTokens so
			// a concurrent claimer never observes stale leased=true.
			oracle.mu.Lock()
			if cur, ok := oracle.items[snap.key]; ok {
				cur.leased = false
				cur.provisional = false
			}
			oracle.mu.Unlock()
			// In-memory volatile provisional release (0 WAL; exercises Failure B/C).
			qg.ReleaseVolatileTokens(snap.partID, []stqueue.ClaimedItem{snap.claimedItem})
			logf("releaseVolatile id=%s part=%d", snap.id, snap.partID)
			return snap.atMS <= clk.NowMS(), ptrSpec{partID: snap.partID, ptr: snap.ptr}
		}

		// Confirm provisional lease first if needed so we can Requeue or Ack.
		if snap.provisional {
			conf, err := qg.ConfirmLease(ctx, snap.partID, epoch, queueengine.ConfirmLeaseReq{
				ItemKey:    snap.key,
				Token:      snap.leaseTok,
				ClientID:   snap.clientID,
				LeaseTTLMS: 300_000,
			})
			if err != nil {
				return false, ptrSpec{}
			}
			snap.leaseTok = conf.Token
			oracle.mu.Lock()
			if cur, ok := oracle.items[snap.key]; ok {
				cur.provisional = false
				cur.leaseTok = conf.Token
			}
			oracle.mu.Unlock()
		}

		if preferDueReturn || rng.IntN(2) == 0 {
			newAt := clk.NowMS() - 1
			if !preferDueReturn && rng.IntN(3) == 0 {
				newAt = clk.NowMS() + 600_000
			}
			err := qg.Requeue(ctx, snap.partID, epoch, queueengine.RequeueReq{
				ItemKey:  snap.key,
				Token:    snap.leaseTok,
				NewAtMS:  newAt,
				ClientID: snap.clientID,
			})
			if err == nil {
				oracle.mu.Lock()
				if cur, ok := oracle.items[snap.key]; ok {
					cur.leased = false
					cur.atMS = newAt
				}
				oracle.mu.Unlock()
				logf("requeue id=%s part=%d atOffset=%dms", snap.id, snap.partID, newAt-clk.NowMS())
				return newAt <= clk.NowMS(), ptrSpec{partID: snap.partID, ptr: snap.ptr}
			}
			return false, ptrSpec{}
		}

		err := qg.AckLease(ctx, snap.partID, epoch, queueengine.AckLeaseReq{
			ItemKey:  snap.key,
			Token:    snap.leaseTok,
			ClientID: snap.clientID,
		})
		if err == nil {
			oracle.mu.Lock()
			delete(oracle.items, snap.key)
			oracle.mu.Unlock()
			logf("ack id=%s part=%d", snap.id, snap.partID)
		}
		return false, ptrSpec{}
	}

	// runNodeWaiter mirrors handleQueueClaimWorkNode's Snapshot -> Scan -> Wait loop.
	runNodeWaiter := func(ctx context.Context, clientID string, maxWait time.Duration) (partition.PartitionID, stqueue.ClaimWorkResp, error) {
		deadline := clk.MonoNow() + maxWait
		for {
			if err := ctx.Err(); err != nil {
				return 0, stqueue.ClaimWorkResp{}, err
			}
			snap := wakeHub.Snapshot(nil)
			pid, resp, err := qg.claimWorkAnyPartitionForNode(ctx, stqueue.ClaimWorkReq{
				ClientID:    clientID,
				MaxItems:    1,
				LeaseTTLMS:  300_000,
				Provisional: true,
				MaxWait:     0,
			}, nil)
			if err != nil {
				return 0, stqueue.ClaimWorkResp{}, err
			}
			if len(resp.Items) > 0 {
				return pid, resp, nil
			}
			rem := deadline - clk.MonoNow()
			if rem <= 0 {
				return 0, stqueue.ClaimWorkResp{}, nil
			}
			nextWake := qg.NextReadyWakeMS(clk.NowMS(), 0)
			_, werr := wakeHub.Wait(ctx, snap, nil, clk.NowMS(), nextWake, rem)
			if werr != nil {
				return 0, stqueue.ClaimWorkResp{}, werr
			}
		}
	}

	const (
		waiterUnscoped = iota
		waiterPartition
		waiterScopedGroup
		waiterScopedPart
		waiterNode
		numWaiterKinds
	)

	for round := range rounds {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)

		// Phase 1: Random background churn (mixed due/future enqueues, cancels,
		// pauses, leases, optional flush). This organically populates ReadyHub,
		// overflow state, leases, and unapplied WAL lag without bug-specific wiring.
		churnOps := 1 + rng.IntN(12)
		for range churnOps {
			switch rng.IntN(8) {
			case 0, 1: // Due-now Enqueue
				ps := allPtrs[rng.IntN(len(allPtrs))]
				require.NoError(t, enqueueOne(ctx, ps, clk.NowMS()-int64(1+rng.IntN(50)), fmt.Sprintf("r%d-due", round)))
			case 2: // Far-future direct-cold Enqueue
				ps := allPtrs[rng.IntN(len(allPtrs))]
				require.NoError(t, enqueueOne(ctx, ps, clk.NowMS()+600_000+int64(rng.IntN(60_000)), fmt.Sprintf("r%d-fut", round)))
			case 3: // EnqueueBatch (mixed due + future on same partition)
				pid := partIDs[rng.IntN(len(partIDs))]
				var batchReqs []stqueue.EnqueueReq
				type pendingMeta struct {
					id   string
					ps   ptrSpec
					grp  [16]byte
					atMS int64
				}
				var metas []pendingMeta
				cnt := 2 + rng.IntN(3)
				for range cnt {
					var ps ptrSpec
					for {
						cand := allPtrs[rng.IntN(len(allPtrs))]
						if cand.partID == pid {
							ps = cand
							break
						}
					}
					oracle.mu.Lock()
					oracle.nextItemSeq++
					seq := oracle.nextItemSeq
					oracle.mu.Unlock()
					id := fmt.Sprintf("s%d-r%d-b-%d", seed, round, seq)
					grp := testBytes16(byte(0x80 + (seq % 120)))
					atMS := clk.NowMS() - 1
					if rng.IntN(2) == 0 {
						atMS = clk.NowMS() + 600_000
					}
					batchReqs = append(batchReqs, stqueue.EnqueueReq{
						Pointer: ps.ptr,
						ItemID:  []byte(id),
						GroupID: grp,
						AtMS:    atMS,
						Payload: []byte("b"),
					})
					metas = append(metas, pendingMeta{id: id, ps: ps, grp: grp, atMS: atMS})
				}
				resps, err := qg.EnqueueBatch(ctx, pid, epoch, batchReqs)
				require.NoError(t, err)
				oracle.mu.Lock()
				for i, r := range resps {
					m := metas[i]
					oracle.items[r.ItemKey] = &wakeupFuzzItem{
						id:      m.id,
						key:     r.ItemKey,
						partID:  m.ps.partID,
						ptr:     m.ps.ptr,
						groupID: m.grp,
						atMS:    m.atMS,
					}
				}
				oracle.mu.Unlock()
			case 4: // Competing non-blocking ClaimWork (creates active leases)
				cid := fmt.Sprintf("comp-r%d", round)
				pid, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
					ClientID:    cid,
					MaxItems:    1,
					LeaseTTLMS:  300_000,
					Provisional: rng.IntN(2) == 0,
					MaxWait:     0,
				})
				require.NoError(t, err)
				if len(resp.Items) > 0 {
					recordClaim(t, pid, resp, cid)
				}
			case 5: // Release / Requeue / Ack a leased item
				mutateLeased(ctx, false)
			case 6: // Cancel a random unleased item
				oracle.mu.Lock()
				it := oracle.pickUnleasedLocked(rng)
				var snap wakeupFuzzItem
				hasIt := it != nil
				if hasIt {
					snap = *it
				}
				oracle.mu.Unlock()
				if hasIt {
					err := qg.CancelItem(ctx, snap.partID, epoch, stqueue.CancelItemReq{
						Pointer:    snap.ptr,
						ItemIDHash: snap.key,
						GroupID:    snap.groupID,
					})
					if err == nil {
						oracle.mu.Lock()
						delete(oracle.items, snap.key)
						oracle.mu.Unlock()
						logf("cancel id=%s part=%d", snap.id, snap.partID)
					}
				}
			case 7: // Random flush OR Pause/Unpause toggle
				if rng.IntN(2) == 0 {
					require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
				} else {
					ps := allPtrs[rng.IntN(len(allPtrs))]
					oracle.mu.Lock()
					oracle.pauseVer++
					ver := oracle.pauseVer
					wasPaused := oracle.pausedL4[ps.partID][ps.ptr.Scope.L4]
					oracle.mu.Unlock()
					if !wasPaused {
						if err := qg.PauseScope(ctx, ps.partID, epoch, stqueue.PauseScopeReq{
							Level:   stqueue.ScopeLevelL4,
							ScopeID: ps.ptr.Scope.L4,
							Version: ver,
						}); err == nil {
							oracle.mu.Lock()
							oracle.pausedL4[ps.partID][ps.ptr.Scope.L4] = true
							oracle.mu.Unlock()
							logf("pause part=%d l4=%x", ps.partID, ps.ptr.Scope.L4[:2])
						}
					} else {
						if err := qg.UnpauseScope(ctx, ps.partID, epoch, stqueue.PauseScopeReq{
							Level:   stqueue.ScopeLevelL4,
							ScopeID: ps.ptr.Scope.L4,
							Version: ver,
						}); err == nil {
							oracle.mu.Lock()
							oracle.pausedL4[ps.partID][ps.ptr.Scope.L4] = false
							oracle.mu.Unlock()
							logf("unpause part=%d l4=%x", ps.partID, ps.ptr.Scope.L4[:2])
						}
					}
				}
			}
		}

		// Phase 2: Choose a waiter class and exercise long-poll liveness under
		// concurrent contention and/or post-park transitions.
		waiterKind := rng.IntN(numWaiterKinds)
		targetPS := allPtrs[rng.IntN(len(allPtrs))]
		// Ensure targetPS is unpaused so a matching transition is claimable.
		oracle.mu.Lock()
		isTargetPaused := oracle.pausedL4[targetPS.partID][targetPS.ptr.Scope.L4]
		if isTargetPaused {
			oracle.pauseVer++
		}
		unpauseVer := oracle.pauseVer
		oracle.mu.Unlock()
		if isTargetPaused {
			require.NoError(t, qg.UnpauseScope(ctx, targetPS.partID, epoch, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL4,
				ScopeID: targetPS.ptr.Scope.L4,
				Version: unpauseVer,
			}))
			oracle.mu.Lock()
			oracle.pausedL4[targetPS.partID][targetPS.ptr.Scope.L4] = false
			oracle.mu.Unlock()
		}

		var (
			targetPart partition.PartitionID
			filter     stqueue.ScopeFilter
		)
		switch waiterKind {
		case waiterUnscoped, waiterNode:
			targetPart = 0
		case waiterPartition:
			targetPart = targetPS.partID
		case waiterScopedGroup:
			targetPart = 0
			if rng.IntN(2) == 0 {
				filter = stqueue.ScopeFilter{Level: stqueue.ScopeLevelL1, ScopeID: targetPS.ptr.Scope.L1}
			} else {
				filter = stqueue.ScopeFilter{Level: stqueue.ScopeLevelL4, ScopeID: targetPS.ptr.Scope.L4}
			}
		case waiterScopedPart:
			targetPart = targetPS.partID
			if rng.IntN(2) == 0 {
				filter = stqueue.ScopeFilter{Level: stqueue.ScopeLevelL1, ScopeID: targetPS.ptr.Scope.L1}
			} else {
				filter = stqueue.ScopeFilter{Level: stqueue.ScopeLevelL4, ScopeID: targetPS.ptr.Scope.L4}
			}
		}

		// Optionally drain currently matching due work before launching the
		// waiter so we reliably hit both already-due contention AND parked-waiter
		// wake paths.
		wantParked := rng.IntN(2) == 0
		if wantParked {
			for {
				oracle.mu.Lock()
				hasDue := oracle.hasMatchingDueLocked(clk.NowMS(), targetPart, filter)
				oracle.mu.Unlock()
				if !hasDue {
					break
				}
				cid := fmt.Sprintf("drain-pre-r%d", round)
				var (
					pid  partition.PartitionID
					resp stqueue.ClaimWorkResp
					err  error
				)
				if !filter.IsZero() {
					resp, err = qg.ClaimWorkScoped(ctx, targetPart, epoch, filter, stqueue.ClaimWorkReq{
						ClientID: cid, MaxItems: 1, LeaseTTLMS: 300_000, Provisional: true, MaxWait: 0,
					})
					if len(resp.Items) > 0 {
						pid = resp.Items[0].LogicalToken.PartitionID
					}
				} else if targetPart.Valid() {
					resp, err = qg.ClaimWork(ctx, targetPart, epoch, stqueue.ClaimWorkReq{
						ClientID: cid, MaxItems: 1, LeaseTTLMS: 300_000, Provisional: true, MaxWait: 0,
					})
					pid = targetPart
				} else {
					pid, resp, err = qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
						ClientID: cid, MaxItems: 1, LeaseTTLMS: 300_000, Provisional: true, MaxWait: 0,
					})
				}
				require.NoError(t, err)
				if len(resp.Items) == 0 {
					break
				}
				recordClaim(t, pid, resp, cid)
			}
		}

		type waitResult struct {
			pid  partition.PartitionID
			resp stqueue.ClaimWorkResp
			err  error
		}
		resCh := make(chan waitResult, 1)
		waiterClientID := fmt.Sprintf("waiter-r%d-k%d", round, waiterKind)
		const virtualMaxWait = 30 * time.Second

		go func() {
			var (
				pid  partition.PartitionID
				resp stqueue.ClaimWorkResp
				err  error
			)
			switch waiterKind {
			case waiterUnscoped:
				pid, resp, err = qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
					ClientID:    waiterClientID,
					MaxItems:    1,
					LeaseTTLMS:  300_000,
					Provisional: true,
					MaxWait:     virtualMaxWait,
				})
			case waiterPartition:
				resp, err = qg.ClaimWork(ctx, targetPart, epoch, stqueue.ClaimWorkReq{
					ClientID:    waiterClientID,
					MaxItems:    1,
					LeaseTTLMS:  300_000,
					Provisional: true,
					MaxWait:     virtualMaxWait,
				})
				pid = targetPart
			case waiterScopedGroup, waiterScopedPart:
				var reqEpoch partition.OwnershipEpoch
				if targetPart.Valid() {
					reqEpoch = epoch
				}
				resp, err = qg.ClaimWorkScoped(ctx, targetPart, reqEpoch, filter, stqueue.ClaimWorkReq{
					ClientID:    waiterClientID,
					MaxItems:    1,
					LeaseTTLMS:  300_000,
					Provisional: true,
					MaxWait:     virtualMaxWait,
				})
				if len(resp.Items) > 0 {
					pid = resp.Items[0].LogicalToken.PartitionID
				}
			case waiterNode:
				pid, resp, err = runNodeWaiter(ctx, waiterClientID, virtualMaxWait)
			}
			resCh <- waitResult{pid: pid, resp: resp, err: err}
		}()

		// If wantParked, wait briefly until the waiter actually registers
		// (bounded to 25ms in case siblingBusy parks on partWakeCh instead of ReadyHub).
		if wantParked {
			waitDeadline := time.Now().Add(25 * time.Millisecond)
			for time.Now().Before(waitDeadline) {
				if len(resCh) > 0 {
					break
				}
				if waiterKind == waiterNode {
					if wakeHub.WaiterCount() > 0 {
						break
					}
				} else if qg.ReadyHub().WaiterCount()+qg.ReadyHub().ScopedWaiterCount() > 0 {
					break
				}
				time.Sleep(100 * time.Microsecond)
			}
		}

		// Fire optional unrelated noise (far-future / other-partition enqueue),
		// then guarantee at least one matching due-now item exists without
		// forcing FlushPendingReplicatedContext.
		if rng.IntN(2) == 0 {
			noisePS := allPtrs[rng.IntN(len(allPtrs))]
			require.NoError(t, enqueueOne(ctx, noisePS, clk.NowMS()+600_000, fmt.Sprintf("r%d-noise", round)))
		}

		oracle.mu.Lock()
		alreadyHasMatching := oracle.hasMatchingDueLocked(clk.NowMS(), targetPart, filter)
		oracle.mu.Unlock()
		if !alreadyHasMatching {
			// Either release/requeue a matching leased item, or enqueue a fresh due item.
			triggered := false
			if rng.IntN(3) == 0 {
				oracle.mu.Lock()
				var matchLeased *wakeupFuzzItem
				for _, it := range oracle.items {
					if !it.leased || !it.provisional {
						continue
					}
					if targetPart.Valid() && it.partID != targetPart {
						continue
					}
					if oracle.isPausedLocked(it.partID, it.ptr) {
						continue
					}
					if !scopeFilterMatches(filter, it.ptr.Scope) {
						continue
					}
					if it.atMS <= clk.NowMS() {
						matchLeased = it
						break
					}
				}
				var snap wakeupFuzzItem
				if matchLeased != nil {
					snap = *matchLeased
				}
				oracle.mu.Unlock()
				if matchLeased != nil {
					oracle.mu.Lock()
					if cur, ok := oracle.items[snap.key]; ok {
						cur.leased = false
						cur.provisional = false
					}
					oracle.mu.Unlock()
					qg.ReleaseVolatileTokens(snap.partID, []stqueue.ClaimedItem{snap.claimedItem})
					logf("trigger-release id=%s part=%d waiterKind=%d", snap.id, snap.partID, waiterKind)
					triggered = true
				}
			}
			if !triggered {
				require.NoError(t, enqueueOne(ctx, targetPS, clk.NowMS()-1, fmt.Sprintf("r%d-trig", round)))
			}
		}

		// Optionally spawn concurrent competing workers that race claims/cancels
		// across pointers while the waiter scans—mirroring real multi-executor
		// contention without any bug-specific hooks.
		var compWG sync.WaitGroup
		var compDone atomic.Bool
		var compErrMu sync.Mutex
		var compErr error
		setCompErr := func(err error) {
			if err == nil {
				return
			}
			compErrMu.Lock()
			if compErr == nil {
				compErr = err
			}
			compErrMu.Unlock()
		}
		oracle.mu.Lock()
		dueCount := oracle.countDueLocked(clk.NowMS())
		oracle.mu.Unlock()
		if rng.IntN(2) == 0 && dueCount >= 2 {
			numComp := 1 + rng.IntN(2)
			for c := range numComp {
				compSeed := rng.Uint64()
				compWG.Add(1)
				go func(cidIdx int, cSeed uint64) {
					defer compWG.Done()
					crng := rand.New(rand.NewPCG(cSeed, cSeed^0x517cc1b727220a95))
					// Enqueue one extra matching due item first so our waiter always has >=1 item left.
					_ = enqueueOne(ctx, targetPS, clk.NowMS()-1, fmt.Sprintf("r%d-extra-%d", round, cidIdx))
					for step := 0; step < 8 && !compDone.Load(); step++ {
						oracle.mu.Lock()
						canSteal := oracle.countDueLocked(clk.NowMS()) >= 2
						oracle.mu.Unlock()
						if !canSteal {
							return
						}
						cid := fmt.Sprintf("race-comp-r%d-%d-%d", round, cidIdx, step)
						pid, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
							ClientID: cid, MaxItems: 1, LeaseTTLMS: 300_000, Provisional: true, MaxWait: 0,
						})
						if err != nil || len(resp.Items) == 0 {
							return
						}
						if cerr := recordClaimErr(pid, resp, cid); cerr != nil {
							setCompErr(cerr)
							return
						}
						// Keep matching due work >= 1: either release the stolen volatile
						// lease immediately (updating oracle first) or replenish a matching due item.
						if crng.IntN(2) == 0 {
							oracle.mu.Lock()
							for _, ci := range resp.Items {
								if cur, ok := oracle.items[ci.ItemIDHash]; ok {
									cur.leased = false
									cur.provisional = false
								}
							}
							oracle.mu.Unlock()
							qg.ReleaseVolatileTokens(pid, resp.Items)
						} else {
							_ = enqueueOne(ctx, targetPS, clk.NowMS()-1, fmt.Sprintf("r%d-repl-%d-%d", round, cidIdx, step))
						}
					}
				}(c, compSeed)
			}
		}

		// Universal Bounded Wakeup Liveness check:
		// Advance SimClock by tiny 10ms steps every 100ms wall-clock (max 100ms
		// virtual total vs 30s virtualMaxWait) so transient RetrySelection /
		// siblingBusy 5ms backoff timers can fire without ever approaching the
		// 30s poll timeout. A lost wakeup still stalls and fails at 1s wall-clock.
		deadline := time.Now().Add(1 * time.Second)
		backoffTick := time.NewTicker(100 * time.Millisecond)
		var (
			gotRes  waitResult
			claimed bool
		)
		for !claimed {
			select {
			case gotRes = <-resCh:
				claimed = true
			case <-backoffTick.C:
				if time.Now().After(deadline) {
					break
				}
				clk.Advance(10 * time.Millisecond)
			}
			if !claimed && time.Now().After(deadline) {
				break
			}
		}
		backoffTick.Stop()
		if claimed {
			compDone.Store(true)
			compWG.Wait()
			require.NoError(t, compErr, "seed=%d round=%d competitor invariant error", seed, round)
			require.NoError(t, gotRes.err, "seed=%d round=%d waiterKind=%d wantParked=%v", seed, round, waiterKind, wantParked)
			require.NotEmpty(t, gotRes.resp.Items,
				"seed=%d round=%d waiterKind=%d wantParked=%v: waiter returned empty before virtualMaxWait while due work existed",
				seed, round, waiterKind, wantParked)
			recordClaim(t, gotRes.pid, gotRes.resp, waiterClientID)
		} else {
			hubW := qg.ReadyHub().WaiterCount()
			scopedW := qg.ReadyHub().ScopedWaiterCount()
			nodeW := wakeHub.WaiterCount()
			commLSN := qg.rt.CommittedLSN()
			appLSN := qg.rt.AppliedLSN()
			hubLen := qg.ReadyHub().Len()
			compDone.Store(true)
			cancel()
			compWG.Wait()
			<-resCh
			require.NoError(t, compErr, "seed=%d round=%d competitor invariant error", seed, round)
			t.Fatalf(
				"LOST WAKEUP: seed=%d round=%d waiterKind=%d wantParked=%v targetPart=%d filter=(L%d) committedLSN=%d appliedLSN=%d hubLen=%d hubWaiters=%d scopedWaiters=%d nodeWaiters=%d",
				seed, round, waiterKind, wantParked, targetPart, filter.Level,
				commLSN, appLSN, hubLen, hubW, scopedW, nodeW,
			)
		}
		cancel()
	}

	// End-of-seed drain & resource-return gate (Rules 2 & 7):
	// Unpause everything, release/ack active leases, advance SimClock past all
	// future items, flush pending apply, drain all items to zero, and verify
	// zero orphaned ReadyHub entries or waiters.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()

	for _, pid := range partIDs {
		oracle.mu.Lock()
		var pausedIDs [][16]byte
		for id, p := range oracle.pausedL4[pid] {
			if p {
				pausedIDs = append(pausedIDs, id)
			}
		}
		oracle.mu.Unlock()
		for _, id := range pausedIDs {
			oracle.mu.Lock()
			oracle.pauseVer++
			ver := oracle.pauseVer
			oracle.mu.Unlock()
			require.NoError(t, qg.UnpauseScope(drainCtx, pid, epoch, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL4,
				ScopeID: id,
				Version: ver,
			}))
			oracle.mu.Lock()
			oracle.pausedL4[pid][id] = false
			oracle.mu.Unlock()
		}
	}

	// Ack all currently leased items (confirming provisional ones first).
	oracle.mu.Lock()
	var leasedSnaps []wakeupFuzzItem
	for _, it := range oracle.items {
		if it.leased {
			leasedSnaps = append(leasedSnaps, *it)
		}
	}
	oracle.mu.Unlock()
	for _, snap := range leasedSnaps {
		if snap.provisional {
			conf, err := qg.ConfirmLease(drainCtx, snap.partID, epoch, queueengine.ConfirmLeaseReq{
				ItemKey:    snap.key,
				Token:      snap.leaseTok,
				ClientID:   snap.clientID,
				LeaseTTLMS: 300_000,
			})
			require.NoError(t, err)
			snap.leaseTok = conf.Token
		}
		require.NoError(t, qg.AckLease(drainCtx, snap.partID, epoch, queueengine.AckLeaseReq{
			ItemKey:  snap.key,
			Token:    snap.leaseTok,
			ClientID: snap.clientID,
		}))
		oracle.mu.Lock()
		delete(oracle.items, snap.key)
		oracle.mu.Unlock()
	}

	// Advance SimClock past all far-future items and flush pending apply.
	clk.Advance(20 * time.Minute)
	require.NoError(t, qg.FlushPendingReplicatedContext(drainCtx))

	for {
		pid, resp, err := qg.ClaimWorkAnyPartition(drainCtx, stqueue.ClaimWorkReq{
			ClientID:    "final-drain",
			MaxItems:    16,
			LeaseTTLMS:  300_000,
			Provisional: false,
			MaxWait:     0,
		})
		require.NoError(t, err)
		if len(resp.Items) == 0 {
			break
		}
		recordClaim(t, pid, resp, "final-drain")
		for _, ci := range resp.Items {
			require.NoError(t, qg.AckLease(drainCtx, pid, epoch, queueengine.AckLeaseReq{
				ItemKey:  ci.ItemIDHash,
				Token:    ci.LogicalToken,
				ClientID: "final-drain",
			}))
			oracle.mu.Lock()
			delete(oracle.items, ci.ItemIDHash)
			oracle.mu.Unlock()
		}
	}

	oracle.mu.Lock()
	remaining := len(oracle.items)
	oracle.mu.Unlock()
	require.Zero(t, remaining, "seed=%d: work conservation violation: %d oracle items never drained", seed, remaining)
	require.Zero(t, qg.ReadyHub().WaiterCount(), "seed=%d: leaked ReadyHub waiters after drain", seed)
	require.Zero(t, qg.ReadyHub().ScopedWaiterCount(), "seed=%d: leaked scoped ReadyHub waiters after drain", seed)
	require.Zero(t, wakeHub.WaiterCount(), "seed=%d: leaked nodeQueueWakeHub waiters after drain", seed)
	require.Zero(t, qg.ReadyHub().Len(), "seed=%d: orphaned ReadyHub entries after drain", seed)
}
