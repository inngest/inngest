package engine

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestPartitionScavengeFairnessAndLivenessFuzz is a general, non-specific
// randomized multi-tenant liveness, fairness, and work-conservation fuzzer for
// Partition.Scavenge across both lease classes (volatile provisional and
// replicated confirmed) and both pointer modes (normal and sequential/FIFO).
//
// For each seed, it randomly selects a scavenge budget (including 1, odd
// budgets, small budgets, and default 0/256) and a noisy-neighbor storm mode
// (provisional storm, confirmed storm, dual-class storm, or asymmetric burst)
// and enforces four universal properties on every tick:
//  1. Strict budget bound: total scavenged items <= effective MaxItems.
//  2. Work conservation: if total scavenged < effective MaxItems, zero expired
//     leases may remain at nowMS (unused quota must be borrowed in both directions).
//  3. Bounded-tick anti-starvation & FIFO liveness: no expired victim lease
//     (confirmed or provisional) may starve under sustained opposite-class
//     churn, and blocked sequential/FIFO victim queues must become claimable.
//  4. Post-drain resource return: once churn stops and all work drains, zero
//     live items, provisional leases, or in-progress leases remain.
//
// Env knobs:
//   - QUEUE_SCAVENGE_FUZZ_SEEDS (default 16)
//   - QUEUE_SCAVENGE_FUZZ_SEED (optional single seed override)
//   - QUEUE_SCAVENGE_FUZZ_TRACE=1 (verbose per-tick log)
func TestPartitionScavengeFairnessAndLivenessFuzz(t *testing.T) {
	seeds := scavengeFuzzEnvInt("QUEUE_SCAVENGE_FUZZ_SEEDS", 16)
	trace := os.Getenv("QUEUE_SCAVENGE_FUZZ_TRACE") == "1"

	if single := os.Getenv("QUEUE_SCAVENGE_FUZZ_SEED"); single != "" {
		s, err := strconv.ParseUint(single, 10, 64)
		require.NoError(t, err, "invalid QUEUE_SCAVENGE_FUZZ_SEED")
		runPartitionScavengeFairnessSeed(t, s, trace)
		return
	}

	for i := range seeds {
		seed := uint64(0x5CA7E000 + i + 1)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			runPartitionScavengeFairnessSeed(t, seed, trace)
		})
	}
}

func scavengeFuzzEnvInt(key string, def int) int {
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

func runPartitionScavengeFairnessSeed(t *testing.T, seed uint64, trace bool) {
	t.Helper()

	ctx := context.Background()
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	clk := sim.NewSimClock(time.Unix(1766400000, 0))
	rep := newTestReplica(t, int64(seed), clk, 1, 1, RolePrimary, nil)
	p := rep.part

	// Cover single-slot, odd, small, medium, and production-default (0 -> 256)
	// scavenge budgets organically without hardcoding a single scenario.
	budgetChoices := []int{1, 2, 3, 5, 8, 16, 32, 0}
	reqBudget := budgetChoices[int(seed)%len(budgetChoices)]
	if rng.IntN(3) == 0 {
		reqBudget = budgetChoices[rng.IntN(len(budgetChoices))]
	}
	effectiveBudget := reqBudget
	if effectiveBudget <= 0 {
		effectiveBudget = 256
	}

	const (
		stormProvisional = iota // Noisy tenant saturates provisional expiries; victim has confirmed (FIFO) lease
		stormConfirmed          // Noisy tenant saturates confirmed expiries; victim has provisional lease
		stormDual               // Both classes saturate budget; victims exist in both classes
		stormAsymmetric         // One class saturates while the other has 1..3 expired leases (work-conservation check)
		numStormModes
	)
	mode := int(seed/uint64(len(budgetChoices))) % numStormModes
	if rng.IntN(4) == 0 {
		mode = rng.IntN(numStormModes)
	}

	noisyPtr := makePtr(1, 1, 1)
	victimFIFOPtr := makePtr(2, 2, 1)
	victimNormPtr := makePtr(3, 3, 1)

	var itemSeq uint64
	nextID := func(prefix string) []byte {
		itemSeq++
		return fmt.Appendf(nil, "s%d-%s-%d", seed, prefix, itemSeq)
	}

	// Enqueue helper that returns ItemKey.
	enqueue := func(ptr queue.PointerKey, sequential bool, atMS int64, prefix string) queue.ItemKey {
		t.Helper()
		resp, err := p.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr,
			ItemID:     nextID(prefix),
			GroupID:    makeGroupID(atMS, itemSeq+1),
			AtMS:       atMS,
			Sequential: sequential,
			Payload:    []byte("payload"),
		})
		require.NoError(t, err)
		return resp.ItemKey
	}

	// Lease a noisy-neighbor batch of size n in the requested class with short TTL
	// so every item expires on the next tick.
	const leaseTTLMS = int64(50)
	spawnNoisy := func(provisional bool, count int) {
		t.Helper()
		now := clk.NowMS()
		for range count {
			enqueue(noisyPtr, false, now-1, "noisy")
		}
		claimed := 0
		for claimed < count {
			batch := min(count-claimed, 64)
			cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:     noisyPtr,
				MaxItems:    batch,
				LeaseTTLMS:  leaseTTLMS,
				Provisional: provisional,
				ClientID:    "noisy-tenant",
			})
			require.NoError(t, err)
			if len(cl.Items) == 0 {
				break
			}
			claimed += len(cl.Items)
		}
	}

	// Set up victim leases depending on storm mode.
	var (
		hasConfirmedVictim   bool
		hasProvisionalVictim bool
		confirmedVictimKey   queue.ItemKey
		confirmedVictimTok   queue.LogicalLeaseToken
		provisionalVictimKey queue.ItemKey
		fifoWaitingKey       queue.ItemKey
	)

	now0 := clk.NowMS()
	switch mode {
	case stormProvisional, stormDual, stormAsymmetric:
		// Victim tenant A: sequential/FIFO queue with 1 executing confirmed job
		// and 1 queued waiting job blocked behind it until confirmed scavenge runs.
		confirmedVictimKey = enqueue(victimFIFOPtr, true, now0-10, "victim-fifo-1")
		fifoWaitingKey = enqueue(victimFIFOPtr, true, now0-5, "victim-fifo-2")
		cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     victimFIFOPtr,
			MaxItems:    1,
			LeaseTTLMS:  leaseTTLMS,
			Provisional: false,
			ClientID:    "victim-a-exec",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.Equal(t, confirmedVictimKey, cl.Items[0].ItemKey)
		confirmedVictimTok = cl.Items[0].Token
		hasConfirmedVictim = true

		// Confirm FIFO pointer is genuinely blocked while confirmed lease is active.
		blocked, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     victimFIFOPtr,
			MaxItems:    1,
			LeaseTTLMS:  leaseTTLMS,
			Provisional: false,
			ClientID:    "victim-a-exec-2",
		})
		require.NoError(t, err)
		require.Empty(t, blocked.Items, "FIFO pointer must be blocked while head confirmed lease is in-progress")
	}

	switch mode {
	case stormConfirmed, stormDual:
		// Victim tenant B: provisional reservation waiting to be released on expiry.
		provisionalVictimKey = enqueue(victimNormPtr, false, now0-10, "victim-prov")
		cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     victimNormPtr,
			MaxItems:    1,
			LeaseTTLMS:  leaseTTLMS,
			Provisional: true,
			ClientID:    "victim-b-exec",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.Equal(t, provisionalVictimKey, cl.Items[0].ItemKey)
		hasProvisionalVictim = true
	}

	// For asymmetric mode, occasionally flip which class is the 1-item minority
	// vs the >budget majority so both borrowing directions are tested.
	asymmetricProvHeavy := rng.IntN(2) == 0
	if mode == stormAsymmetric && !asymmetricProvHeavy {
		// Make confirmed heavy and provisional the 1-item minority.
		provisionalVictimKey = enqueue(victimNormPtr, false, now0-10, "victim-asym-prov")
		cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     victimNormPtr,
			MaxItems:    1,
			LeaseTTLMS:  leaseTTLMS,
			Provisional: true,
			ClientID:    "victim-asym-exec",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		hasProvisionalVictim = true
	}

	// Seed initial noisy backlog >= effectiveBudget so the very first tick hits
	// full budget saturation.
	noisyWave := effectiveBudget + 1 + rng.IntN(min(effectiveBudget, 16)+1)
	switch mode {
	case stormProvisional:
		spawnNoisy(true, noisyWave)
	case stormConfirmed:
		spawnNoisy(false, noisyWave)
	case stormDual:
		spawnNoisy(true, noisyWave)
		spawnNoisy(false, noisyWave)
	case stormAsymmetric:
		if asymmetricProvHeavy {
			spawnNoisy(true, noisyWave)
		} else {
			spawnNoisy(false, noisyWave)
		}
	}

	// Advance clock past initial lease TTL so all leases are expired.
	clk.Advance(time.Duration(leaseTTLMS+10) * time.Millisecond)

	// Run bounded maintenance ticks under sustained noisy-neighbor churn.
	// Even at budget=1 with dual storms, a fair scheduler recovers a 1-item
	// victim (earliest expiry) within a small constant number of ticks.
	const maxTicks = 10
	confirmedRecoveredTick := -1
	provisionalRecoveredTick := -1
	prevProvExh, prevConfExh := p.ScavengeBudgetExhaustions()

	for tick := 1; tick <= maxTicks; tick++ {
		now := clk.NowMS()
		hadExpiredBefore := p.HasExpiredLeases(now)
		resp, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: reqBudget})
		require.NoError(t, err)

		processed := resp.ProvisionalRequeued + resp.ConfirmedRequeued + resp.DroppedCanceled + resp.ScavengeDropped
		if trace {
			t.Logf("[seed=%d mode=%d budget=%d tick=%d] prov=%d conf=%d drop=%d hasExpiredAfter=%v",
				seed, mode, effectiveBudget, tick,
				resp.ProvisionalRequeued, resp.ConfirmedRequeued,
				resp.DroppedCanceled+resp.ScavengeDropped,
				p.HasExpiredLeases(now),
			)
		}

		// Invariant 1: Strict budget bound.
		require.LessOrEqual(t, processed, effectiveBudget,
			"seed=%d mode=%d tick=%d: scavenge exceeded MaxItems (%d > %d)",
			seed, mode, tick, processed, effectiveBudget)

		// Invariant 2: Work conservation (unused budget must be borrowed across classes).
		if hadExpiredBefore && processed < effectiveBudget {
			require.False(t, p.HasExpiredLeases(now),
				"seed=%d mode=%d tick=%d: work conservation violated: processed=%d < budget=%d yet expired leases remain (provExpired=%v confExpired=%v)",
				seed, mode, tick, processed, effectiveBudget,
				p.prov.HasExpired(now), p.inProg.HasExpired(now))
		}

		// Telemetry invariants: per-class exhaustion counters match remaining
		// expired work and oldest-expired ages stay consistent with heap state.
		curProvExh, curConfExh := p.ScavengeBudgetExhaustions()
		provMoreAfter := p.prov.HasExpired(now)
		confMoreAfter := p.inProg.HasExpired(now)
		if provMoreAfter && processed == effectiveBudget {
			require.Equal(t, prevProvExh+1, curProvExh,
				"seed=%d mode=%d tick=%d: expected provisionalBudgetExhausted increment", seed, mode, tick)
		} else {
			require.Equal(t, prevProvExh, curProvExh,
				"seed=%d mode=%d tick=%d: unexpected provisionalBudgetExhausted increment", seed, mode, tick)
		}
		if confMoreAfter && processed == effectiveBudget {
			require.Equal(t, prevConfExh+1, curConfExh,
				"seed=%d mode=%d tick=%d: expected confirmedBudgetExhausted increment", seed, mode, tick)
		} else {
			require.Equal(t, prevConfExh, curConfExh,
				"seed=%d mode=%d tick=%d: unexpected confirmedBudgetExhausted increment", seed, mode, tick)
		}
		prevProvExh, prevConfExh = curProvExh, curConfExh

		provAge, confAge := p.OldestExpiredLeaseAgesMS(now)
		if !provMoreAfter {
			require.Zero(t, provAge, "seed=%d tick=%d: non-zero provisional age with no expired provisionals", seed, tick)
		}
		if !confMoreAfter {
			require.Zero(t, confAge, "seed=%d tick=%d: non-zero confirmed age with no expired confirmed leases", seed, tick)
		}

		// Check victim recovery progress.
		if hasConfirmedVictim && confirmedRecoveredTick < 0 {
			if _, stillLeased := p.inProg.Validate(confirmedVictimKey, confirmedVictimTok); !stillLeased {
				confirmedRecoveredTick = tick
				// Verify the previously blocked FIFO queue is now immediately claimable!
				cl, cerr := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     victimFIFOPtr,
					MaxItems:    1,
					LeaseTTLMS:  60_000,
					Provisional: false,
					ClientID:    "victim-a-recovered",
				})
				require.NoError(t, cerr)
				require.Len(t, cl.Items, 1, "seed=%d: recovered FIFO victim pointer must be claimable", seed)
				require.Equal(t, confirmedVictimKey, cl.Items[0].ItemKey,
					"seed=%d: FIFO head item must be re-delivered before waiting item %x", seed, fifoWaitingKey)
				require.NoError(t, p.AckLease(ctx, AckLeaseReq{
					ItemKey:  cl.Items[0].ItemKey,
					Token:    cl.Items[0].Token,
					ClientID: "victim-a-recovered",
				}))
				// And the waiting job behind it is now unblocked!
				cl2, cerr := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     victimFIFOPtr,
					MaxItems:    1,
					LeaseTTLMS:  60_000,
					Provisional: false,
					ClientID:    "victim-a-recovered",
				})
				require.NoError(t, cerr)
				require.Len(t, cl2.Items, 1)
				require.Equal(t, fifoWaitingKey, cl2.Items[0].ItemKey)
				require.NoError(t, p.AckLease(ctx, AckLeaseReq{
					ItemKey:  cl2.Items[0].ItemKey,
					Token:    cl2.Items[0].Token,
					ClientID: "victim-a-recovered",
				}))
			}
		}

		if hasProvisionalVictim && provisionalRecoveredTick < 0 {
			if !p.prov.IsReserved(provisionalVictimKey) {
				provisionalRecoveredTick = tick
				cl, cerr := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     victimNormPtr,
					MaxItems:    1,
					LeaseTTLMS:  60_000,
					Provisional: false,
					ClientID:    "victim-b-recovered",
				})
				require.NoError(t, cerr)
				require.Len(t, cl.Items, 1, "seed=%d: recovered provisional victim must be claimable", seed)
				require.Equal(t, provisionalVictimKey, cl.Items[0].ItemKey)
				require.NoError(t, p.AckLease(ctx, AckLeaseReq{
					ItemKey:  cl.Items[0].ItemKey,
					Token:    cl.Items[0].Token,
					ClientID: "victim-b-recovered",
				}))
			}
		}

		if (!hasConfirmedVictim || confirmedRecoveredTick > 0) &&
			(!hasProvisionalVictim || provisionalRecoveredTick > 0) {
			break
		}

		// Sustain noisy-neighbor pressure on every tick (re-claiming noisy items
		// so they keep saturating the budget continuously).
		clk.Advance(time.Duration(leaseTTLMS+10) * time.Millisecond)
		switch mode {
		case stormProvisional:
			// Claim back noisy items provisionally so next tick is still >= effectiveBudget.
			need := effectiveBudget - int(p.prov.Len()) + 2
			if need > 0 {
				cl, cerr := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     noisyPtr,
					MaxItems:    need,
					LeaseTTLMS:  leaseTTLMS,
					Provisional: true,
					ClientID:    "noisy-tenant",
				})
				require.NoError(t, cerr)
				if len(cl.Items) < need {
					spawnNoisy(true, need-len(cl.Items))
				}
			}
		case stormConfirmed:
			need := effectiveBudget - int(p.inProg.Len()) + 2
			if need > 0 {
				cl, cerr := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     noisyPtr,
					MaxItems:    need,
					LeaseTTLMS:  leaseTTLMS,
					Provisional: false,
					ClientID:    "noisy-tenant",
				})
				require.NoError(t, cerr)
				if len(cl.Items) < need {
					spawnNoisy(false, need-len(cl.Items))
				}
			}
		case stormDual:
			if need := effectiveBudget - int(p.prov.Len()) + 1; need > 0 {
				spawnNoisy(true, need)
			}
			if need := effectiveBudget - int(p.inProg.Len()) + 1; need > 0 {
				spawnNoisy(false, need)
			}
		case stormAsymmetric:
			if asymmetricProvHeavy {
				if need := effectiveBudget - int(p.prov.Len()) + 2; need > 0 {
					spawnNoisy(true, need)
				}
			} else {
				if need := effectiveBudget - int(p.inProg.Len()) + 2; need > 0 {
					spawnNoisy(false, need)
				}
			}
		}
		clk.Advance(time.Duration(leaseTTLMS+10) * time.Millisecond)
	}

	// Invariant 3: Anti-starvation (both lease classes must recover within maxTicks).
	if hasConfirmedVictim {
		require.Greater(t, confirmedRecoveredTick, 0,
			"STARVATION: seed=%d mode=%d budget=%d: confirmed FIFO victim lease starved across %d consecutive maintenance ticks (provLen=%d inProgLen=%d)",
			seed, mode, effectiveBudget, maxTicks, p.prov.Len(), p.inProg.Len())
	}
	if hasProvisionalVictim {
		require.Greater(t, provisionalRecoveredTick, 0,
			"STARVATION: seed=%d mode=%d budget=%d: provisional victim lease starved across %d consecutive maintenance ticks (provLen=%d inProgLen=%d)",
			seed, mode, effectiveBudget, maxTicks, p.prov.Len(), p.inProg.Len())
	}

	// Invariant 4: Post-drain resource return (Rules 2 & 7).
	clk.Advance(time.Minute)
	for p.HasExpiredLeases(clk.NowMS()) {
		_, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 256})
		require.NoError(t, err)
	}
	for _, ptr := range []queue.PointerKey{noisyPtr, victimFIFOPtr, victimNormPtr} {
		for {
			cl, err := p.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    64,
				LeaseTTLMS:  60_000,
				Provisional: false,
				ClientID:    "final-drain",
			})
			require.NoError(t, err)
			if len(cl.Items) == 0 {
				break
			}
			for _, it := range cl.Items {
				require.NoError(t, p.AckLease(ctx, AckLeaseReq{
					ItemKey:  it.ItemKey,
					Token:    it.Token,
					ClientID: "final-drain",
				}))
			}
		}
	}
	st := p.Stats()
	require.Zero(t, st.ProvisionalItems, "seed=%d: leaked provisional items after drain", seed)
	require.Zero(t, st.InProgItems, "seed=%d: leaked in-progress items after drain", seed)
	require.Zero(t, st.HotItems, "seed=%d: leaked hot items after drain", seed)
	require.Zero(t, st.ColdItems, "seed=%d: leaked cold items after drain", seed)
	require.False(t, p.HasExpiredLeases(clk.NowMS()), "seed=%d: expired leases remain after drain", seed)
	provAgeAfter, confAgeAfter := p.OldestExpiredLeaseAgesMS(clk.NowMS())
	require.Zero(t, provAgeAfter, "seed=%d: non-zero provisional overdue age after drain", seed)
	require.Zero(t, confAgeAfter, "seed=%d: non-zero confirmed overdue age after drain", seed)
}
