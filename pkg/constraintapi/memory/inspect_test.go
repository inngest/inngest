package memory

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestInspectAccountAllConstraintKindsAndDeduplication(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)
	ctx := context.Background()

	acctID := uuid.New()
	otherAcct := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fn1 := uuid.New()
	fn2 := uuid.New()

	// Uninitialized manual semaphore (capacity=0) + initialized manual semaphore (capacity=5, weight=2) + auto semaphore.
	uninitSem := constraintapi.SemaphoreConstraint{ID: "app:uninit", Weight: 1, Release: constraintapi.SemaphoreReleaseManual}
	manualSem := constraintapi.SemaphoreConstraint{ID: "app:manual", Weight: 2, Release: constraintapi.SemaphoreReleaseManual}
	autoSem := constraintapi.SemaphoreConstraint{ID: "app:auto", Weight: 1, Release: constraintapi.SemaphoreReleaseAuto}
	_, err := m.SetCapacity(ctx, acctID, manualSem.ID, "cap-manual", 5)
	require.NoError(t, err)
	_, err = m.SetCapacity(ctx, acctID, autoSem.ID, "cap-auto", 4)
	require.NoError(t, err)

	// 1. fn1 acquires 2 leases sharing account concurrency (limit=3), fn1 concurrency (limit=2),
	//    manual semaphore (cap=5, weight=2), auto semaphore (cap=4, weight=1),
	//    rate limit (limit=10, period=60s -> burst=1, emission=6s, 2 units fills burst+1),
	//    throttle (limit=2, burst=0, period=20s -> emission=10s, 2 units fills it).
	fn1Config := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency: constraintapi.ConcurrencyConfig{
			AccountConcurrency:  3,
			FunctionConcurrency: 2,
		},
		Semaphores: []constraintapi.Semaphore{
			{ID: manualSem.ID, Weight: 2, Release: constraintapi.SemaphoreReleaseManual},
			{ID: autoSem.ID, Weight: 1, Release: constraintapi.SemaphoreReleaseAuto},
		},
		RateLimit: []constraintapi.RateLimitConfig{{
			Scope:             enums.RateLimitScopeFn,
			Limit:             10,
			Period:            60,
			KeyExpressionHash: "rl-expr",
		}},
		Throttle: []constraintapi.ThrottleConfig{{
			Scope:             enums.ThrottleScopeFn,
			Limit:             2,
			Burst:             0,
			Period:            20,
			KeyExpressionHash: "th-expr",
		}},
	}
	fn1Constraints := []constraintapi.ConstraintItem{
		{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeAccount,
			},
		},
		{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeFn,
			},
		},
		{Kind: constraintapi.ConstraintKindSemaphore, Semaphore: &manualSem},
		{Kind: constraintapi.ConstraintKindSemaphore, Semaphore: &autoSem},
		{
			Kind: constraintapi.ConstraintKindRateLimit,
			RateLimit: &constraintapi.RateLimitConstraint{
				Scope:             enums.RateLimitScopeFn,
				KeyExpressionHash: "rl-expr",
				EvaluatedKeyHash:  "rl-key-1",
			},
		},
		{
			Kind: constraintapi.ConstraintKindThrottle,
			Throttle: &constraintapi.ThrottleConstraint{
				Scope:             enums.ThrottleScopeFn,
				KeyExpressionHash: "th-expr",
				EvaluatedKeyHash:  "th-key-1",
			},
		},
	}

	resp1, ierr := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID:            acctID,
		EnvID:                envID,
		FunctionID:           fn1,
		AppID:                appID,
		IdempotencyKey:       "fn1-acq",
		Constraints:          fn1Constraints,
		Amount:               2,
		Configuration:        fn1Config,
		LeaseIdempotencyKeys: []string{"fn1-l1", "fn1-l2"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          clk.Now(),
		Duration:             30 * time.Second,
		MaximumLifetime:      time.Hour,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	require.NoError(t, ierr)
	require.Len(t, resp1.Leases, 2)

	// 2. fn2 acquires 1 lease sharing the same account concurrency counter (bringing usage to 3/3)
	//    plus its own fn concurrency (limit=5) and an uninitialized manual semaphore check.
	fn2Config := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency: constraintapi.ConcurrencyConfig{
			AccountConcurrency:  3,
			FunctionConcurrency: 5,
		},
	}
	fn2Constraints := []constraintapi.ConstraintItem{
		{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeAccount,
			},
		},
		{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeFn,
			},
		},
	}
	resp2, ierr := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID:            acctID,
		EnvID:                envID,
		FunctionID:           fn2,
		AppID:                appID,
		IdempotencyKey:       "fn2-acq",
		Constraints:          fn2Constraints,
		Amount:               1,
		Configuration:        fn2Config,
		LeaseIdempotencyKeys: []string{"fn2-l1"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          clk.Now(),
		Duration:             30 * time.Second,
		MaximumLifetime:      time.Hour,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	require.NoError(t, ierr)
	require.Len(t, resp2.Leases, 1)

	// Attempt acquire against uninitialized manual semaphore (capacity=0 -> denied, but set is interned).
	respUninit, ierr := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID:      acctID,
		EnvID:          envID,
		FunctionID:     fn2,
		AppID:          appID,
		IdempotencyKey: "fn2-uninit",
		Constraints:    []constraintapi.ConstraintItem{{Kind: constraintapi.ConstraintKindSemaphore, Semaphore: &uninitSem}},
		Amount:         1,
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			Semaphores:      []constraintapi.Semaphore{{ID: uninitSem.ID, Weight: 1, Release: constraintapi.SemaphoreReleaseManual}},
		},
		LeaseIdempotencyKeys: []string{"fn2-uninit-l1"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          clk.Now(),
		Duration:             30 * time.Second,
		MaximumLifetime:      time.Hour,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	require.NoError(t, ierr)
	require.Empty(t, respUninit.Leases)

	// Add noise from another account to ensure InspectAccount isolates acctID.
	_, ierr = m.Acquire(ctx, makeConcurrencyReq(otherAcct, envID, uuid.New(), appID, "noise", 10, clk.Now(), "other-1"))
	require.NoError(t, ierr)

	snap := m.InspectAccount(AccountInspectOptions{AccountID: acctID})
	require.Equal(t, clk.Now().UnixMilli(), snap.NowMS)
	require.Equal(t, acctID, snap.AccountID)
	require.Equal(t, int64(3), snap.ActiveSets)
	require.Equal(t, int64(3), snap.ActiveLeases)
	require.False(t, snap.Truncated)
	// Deduplicated counters:
	// 1. account concurrency (shared by fn1 + fn2 -> deduplicated into 1 entry!)
	// 2. fn1 concurrency
	// 3. fn2 concurrency
	// 4. manualSem
	// 5. autoSem
	// 6. uninitSem
	// 7. fn1 rate limit
	// 8. fn1 throttle
	require.Equal(t, 8, snap.TotalCounters)
	require.Len(t, snap.Counters, 8)

	// Verify exhausted entries are all sorted before non-exhausted entries.
	seenNonExhausted := false
	for _, c := range snap.Counters {
		if !c.Exhausted {
			seenNonExhausted = true
		} else {
			require.False(t, seenNonExhausted, "exhausted counters must sort before non-exhausted")
		}
	}

	byKindKey := map[string]CounterInspectEntry{}
	for _, c := range snap.Counters {
		id := fmt.Sprintf("%s:%s:%s:%s", c.Scope, c.Kind, c.FunctionID, c.KeyHash)
		byKindKey[id] = c
	}

	// Shared account concurrency: usage=3, capacity=3, available=0, active_leases=3 (2 from fn1 + 1 from fn2), exhausted=true.
	acctConc := byKindKey[fmt.Sprintf("account:%s:%s:", constraintapi.ConstraintKindConcurrency, uuid.Nil)]
	require.Equal(t, int64(3), acctConc.Usage)
	require.Equal(t, int64(3), acctConc.Capacity)
	require.Equal(t, int64(0), acctConc.Available)
	require.Equal(t, int64(3), acctConc.ActiveLeases)
	require.True(t, acctConc.Exhausted)

	// fn1 concurrency: usage=2, capacity=2, available=0, active_leases=2, exhausted=true.
	fn1Conc := byKindKey[fmt.Sprintf("fn:%s:%s:", constraintapi.ConstraintKindConcurrency, fn1)]
	require.Equal(t, int64(2), fn1Conc.Usage)
	require.Equal(t, int64(2), fn1Conc.Capacity)
	require.Equal(t, int64(0), fn1Conc.Available)
	require.Equal(t, int64(2), fn1Conc.ActiveLeases)
	require.True(t, fn1Conc.Exhausted)

	// fn2 concurrency: usage=1, capacity=5, available=4, active_leases=1, exhausted=false.
	fn2Conc := byKindKey[fmt.Sprintf("fn:%s:%s:", constraintapi.ConstraintKindConcurrency, fn2)]
	require.Equal(t, int64(1), fn2Conc.Usage)
	require.Equal(t, int64(5), fn2Conc.Capacity)
	require.Equal(t, int64(4), fn2Conc.Available)
	require.Equal(t, int64(1), fn2Conc.ActiveLeases)
	require.False(t, fn2Conc.Exhausted)

	// manualSem: usage=4 (2 leases * weight 2), capacity=5, available=1, weight=2, 4+2>5 -> exhausted=true!
	manEntry := byKindKey[fmt.Sprintf("account:%s:%s:%s", constraintapi.ConstraintKindSemaphore, uuid.Nil, manualSem.ID)]
	require.Equal(t, int64(4), manEntry.Usage)
	require.Equal(t, int64(5), manEntry.Capacity)
	require.Equal(t, int64(1), manEntry.Available)
	require.Equal(t, int64(2), manEntry.Weight)
	require.Equal(t, "manual", manEntry.ReleaseMode)
	require.True(t, manEntry.Exhausted)

	// autoSem: usage=2, capacity=4, available=2, weight=1, mode=auto, exhausted=false.
	autoEntry := byKindKey[fmt.Sprintf("account:%s:%s:%s", constraintapi.ConstraintKindSemaphore, uuid.Nil, autoSem.ID)]
	require.Equal(t, int64(2), autoEntry.Usage)
	require.Equal(t, int64(4), autoEntry.Capacity)
	require.Equal(t, int64(2), autoEntry.Available)
	require.Equal(t, int64(1), autoEntry.Weight)
	require.Equal(t, "auto", autoEntry.ReleaseMode)
	require.False(t, autoEntry.Exhausted)

	// uninitSem: capacity=0, usage=0, exhausted=true!
	uninitEntry := byKindKey[fmt.Sprintf("account:%s:%s:%s", constraintapi.ConstraintKindSemaphore, uuid.Nil, uninitSem.ID)]
	require.Equal(t, int64(0), uninitEntry.Usage)
	require.Equal(t, int64(0), uninitEntry.Capacity)
	require.Equal(t, int64(0), uninitEntry.Available)
	require.Equal(t, "manual", uninitEntry.ReleaseMode)
	require.True(t, uninitEntry.Exhausted)

	// Rate limit (nanosecond TAT converted to ms): limit=10, period=60000ms, burst=1, emission=6000ms.
	// 2 units consumed => TAT = now + 12000ms, RetryAfterMS = 6000ms, Exhausted = true.
	rlEntry := byKindKey[fmt.Sprintf("fn:%s:%s:rl-key-1", constraintapi.ConstraintKindRateLimit, fn1)]
	require.Equal(t, 10, rlEntry.Limit)
	require.Equal(t, int64(60_000), rlEntry.PeriodMS)
	require.Equal(t, 1, rlEntry.Burst)
	require.Equal(t, clk.Now().UnixMilli()+12_000, rlEntry.TATMS)
	require.Equal(t, int64(6_000), rlEntry.RetryAfterMS)
	require.True(t, rlEntry.Exhausted)
	require.Greater(t, rlEntry.ExpiresAtMS, clk.Now().UnixMilli())

	// Throttle (millisecond TAT): limit=2, burst=0, period=20000ms, emission=10000ms.
	// 2 units consumed => TAT = now + 20000ms, RetryAfterMS = 10000ms, Exhausted = true.
	thEntry := byKindKey[fmt.Sprintf("fn:%s:%s:th-key-1", constraintapi.ConstraintKindThrottle, fn1)]
	require.Equal(t, 2, thEntry.Limit)
	require.Equal(t, int64(20_000), thEntry.PeriodMS)
	require.Equal(t, 0, thEntry.Burst)
	require.Equal(t, clk.Now().UnixMilli()+20_000, thEntry.TATMS)
	require.Equal(t, int64(10_000), thEntry.RetryAfterMS)
	require.True(t, thEntry.Exhausted)

	// Advance clock by 6s: rate limit becomes un-exhausted (RetryAfterMS=0), throttle drops to 4000ms.
	clk.Advance(6 * time.Second)
	snapLater := m.InspectAccount(AccountInspectOptions{AccountID: acctID, FunctionID: fn1})
	require.Equal(t, fn1, snapLater.FunctionID)
	require.Equal(t, int64(1), snapLater.ActiveSets)
	require.Equal(t, int64(2), snapLater.ActiveLeases)
	require.Equal(t, 6, snapLater.TotalCounters)

	byKindLater := map[constraintapi.ConstraintKind]CounterInspectEntry{}
	for _, c := range snapLater.Counters {
		if c.Kind == constraintapi.ConstraintKindRateLimit || c.Kind == constraintapi.ConstraintKindThrottle {
			byKindLater[c.Kind] = c
		}
	}
	require.Equal(t, int64(0), byKindLater[constraintapi.ConstraintKindRateLimit].RetryAfterMS)
	require.False(t, byKindLater[constraintapi.ConstraintKindRateLimit].Exhausted)
	require.Equal(t, int64(4_000), byKindLater[constraintapi.ConstraintKindThrottle].RetryAfterMS)
	require.True(t, byKindLater[constraintapi.ConstraintKindThrottle].Exhausted)

	// Limit + Truncated check.
	trunc := m.InspectAccount(AccountInspectOptions{AccountID: acctID, Limit: 3})
	require.Equal(t, 8, trunc.TotalCounters)
	require.True(t, trunc.Truncated)
	require.Len(t, trunc.Counters, 3)
	for _, c := range trunc.Counters {
		require.True(t, c.Exhausted, "top 3 counters should all be exhausted")
	}
}

func TestActiveLeasesLifecycleReplicationAndTopKByLeases(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	primaryLog := NewLog()
	primary := newTestManager(t, clk, WithLog(primaryLog), WithNonce(42))
	follower := newTestManager(t, clk, WithFollower(), WithNonce(42))
	ctx := context.Background()

	drainToFollower := func() {
		recs, batch := primaryLog.Drain(nil)
		if len(recs) > 0 {
			require.NoError(t, follower.Apply(recs))
		}
		if batch != nil {
			batch.AckAll()
		}
	}

	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()

	// Acquire 3 leases in one request.
	req := makeConcurrencyReq(acct, env, fn, app, "k1", 10, clk.Now(), "acq-3")
	req.Amount = 3
	req.LeaseIdempotencyKeys = []string{"l1", "l2", "l3"}
	req.CommitLevel = constraintapi.CommitLevelPrimary
	resp, ierr := primary.Acquire(ctx, req)
	require.NoError(t, ierr)
	require.Len(t, resp.Leases, 3)
	drainToFollower()

	// Verify activeLeases == 3 and housekeeping does NOT evict the set while leases are live.
	primary.housekeep(primary.nowMS())
	primary.housekeep(primary.nowMS())
	snap := primary.TopK(TopKOptions{TopN: 10})
	require.Equal(t, int64(1), snap.LiveSets)
	require.Equal(t, int64(3), snap.LiveLeases)
	require.Len(t, snap.TopAccountsByLeases, 1)
	require.Equal(t, int64(3), snap.TopAccountsByLeases[0].ActiveLeases)
	require.Len(t, snap.TopFunctionsByLeases, 1)
	require.Equal(t, int64(3), snap.TopFunctionsByLeases[0].ActiveLeases)

	// Extend lease 0 -> activeLeases must remain 3.
	extResp, ierr := primary.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
		IdempotencyKey: "ext-0",
		AccountID:      acct,
		LeaseID:        resp.Leases[0].LeaseID,
		Duration:       20 * time.Second,
		CommitLevel:    constraintapi.CommitLevelPrimary,
	})
	require.NoError(t, ierr)
	require.NotNil(t, extResp.LeaseID)
	drainToFollower()
	require.Equal(t, int64(3), primary.TopK(TopKOptions{}).TopAccountsByLeases[0].ActiveLeases)

	// Release lease 1 -> activeLeases drops to 2.
	_, ierr = primary.Release(ctx, &constraintapi.CapacityReleaseRequest{
		IdempotencyKey: "rel-1",
		AccountID:      acct,
		LeaseID:        resp.Leases[1].LeaseID,
		CommitLevel:    constraintapi.CommitLevelPrimary,
	})
	require.NoError(t, ierr)
	drainToFollower()
	require.Equal(t, int64(2), primary.TopK(TopKOptions{}).TopAccountsByLeases[0].ActiveLeases)

	// Export from primary into a fresh follower, apply, promote, and verify activeLeases == 2 immediately!
	snapFollower := newTestManager(t, clk, WithFollower(), WithNonce(42))
	var exported []Record
	primary.Freeze(func() {
		primary.Export(func(r Record) {
			exported = append(exported, r)
		})
	})
	require.NoError(t, snapFollower.Apply(exported))
	snapFollower.Promote(nil)

	promSnap := snapFollower.TopK(TopKOptions{TopN: 10})
	require.Equal(t, int64(1), promSnap.LiveSets)
	require.Equal(t, int64(2), promSnap.LiveLeases)
	require.Len(t, promSnap.TopAccountsByLeases, 1)
	require.Equal(t, acct, promSnap.TopAccountsByLeases[0].AccountID)
	require.Equal(t, int64(2), promSnap.TopAccountsByLeases[0].ActiveLeases)

	// Also promote the WAL follower and confirm exact count == 2.
	follower.Promote(nil)
	walSnap := follower.TopK(TopKOptions{TopN: 10})
	require.Equal(t, int64(2), walSnap.TopAccountsByLeases[0].ActiveLeases)

	// Advance clock past lease 2 expiry (5s) -> Scavenge reclaims lease 2, activeLeases becomes 1.
	clk.Advance(6 * time.Second)
	reclaimed, err := primary.Scavenge(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, reclaimed)
	require.Equal(t, int64(1), primary.TopK(TopKOptions{}).TopAccountsByLeases[0].ActiveLeases)

	// Advance past extended lease expiry (20s total) -> Scavenge reclaims final lease, activeLeases becomes 0.
	clk.Advance(20 * time.Second)
	reclaimed, err = primary.Scavenge(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, reclaimed)
	afterAll := primary.TopK(TopKOptions{})
	require.Equal(t, int64(0), afterAll.LiveLeases)
	require.Empty(t, afterAll.TopAccountsByLeases)

	// Once activeLeases == 0, two housekeeping rounds drop the unused set.
	primary.housekeep(primary.nowMS())
	primary.housekeep(primary.nowMS())
	require.Equal(t, int64(0), primary.TopK(TopKOptions{}).LiveSets)
}

func TestTopKByLeasesWhaleAndMerge(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	m1 := newTestManager(t, clk)
	m2 := newTestManager(t, clk)
	ctx := context.Background()

	env := uuid.New()
	app := uuid.New()

	// On m1: whale account has 1 set with 12 live leases.
	whaleAcct := uuid.New()
	whaleFn := uuid.New()
	for i := 0; i < 12; i++ {
		req := makeConcurrencyReq(whaleAcct, env, whaleFn, app, "whale-key", 100, clk.Now(), fmt.Sprintf("whale-%d", i))
		resp, ierr := m1.Acquire(ctx, req)
		require.NoError(t, ierr)
		require.Len(t, resp.Leases, 1)
	}

	// On m2: wide account has 6 distinct sets with 1 lease each (6 leases total).
	wideAcct := uuid.New()
	wideFn := uuid.New()
	for i := 0; i < 6; i++ {
		req := makeConcurrencyReq(wideAcct, env, wideFn, app, fmt.Sprintf("wide-%d", i), 10, clk.Now(), fmt.Sprintf("wide-%d", i))
		resp, ierr := m2.Acquire(ctx, req)
		require.NoError(t, ierr)
		require.Len(t, resp.Leases, 1)
	}

	snap1 := m1.TopK(TopKOptions{TopN: 10})
	snap2 := m2.TopK(TopKOptions{TopN: 10})
	merged := MergeTopK([]TopKSnapshot{snap1, snap2}, 10)

	// By sets: wideAcct (6 sets, 6 leases) > whaleAcct (1 set, 12 leases).
	require.Len(t, merged.TopAccountsBySets, 2)
	require.Equal(t, wideAcct, merged.TopAccountsBySets[0].AccountID)
	require.Equal(t, int64(6), merged.TopAccountsBySets[0].ActiveSets)
	require.Equal(t, int64(6), merged.TopAccountsBySets[0].ActiveLeases)
	require.Equal(t, whaleAcct, merged.TopAccountsBySets[1].AccountID)
	require.Equal(t, int64(1), merged.TopAccountsBySets[1].ActiveSets)
	require.Equal(t, int64(12), merged.TopAccountsBySets[1].ActiveLeases)

	// By leases: whaleAcct (12 leases, 1 set) > wideAcct (6 leases, 6 sets), with no double counting!
	require.Len(t, merged.TopAccountsByLeases, 2)
	require.Equal(t, whaleAcct, merged.TopAccountsByLeases[0].AccountID)
	require.Equal(t, int64(12), merged.TopAccountsByLeases[0].ActiveLeases)
	require.Equal(t, int64(1), merged.TopAccountsByLeases[0].ActiveSets)
	require.Equal(t, wideAcct, merged.TopAccountsByLeases[1].AccountID)
	require.Equal(t, int64(6), merged.TopAccountsByLeases[1].ActiveLeases)

	require.Len(t, merged.TopFunctionsByLeases, 2)
	require.Equal(t, whaleFn, merged.TopFunctionsByLeases[0].FunctionID)
	require.Equal(t, int64(12), merged.TopFunctionsByLeases[0].ActiveLeases)
}

func TestShardMetricsSummaryWindowRotation(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)
	ctx := context.Background()

	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()

	// Drive limited traffic (limit=1, 1-in-8 sampled) in window 1.
	for i := 0; i < 200; i++ {
		req := makeConcurrencyReq(acct, env, fn, app, fmt.Sprintf("k-%d", i%4), 1, clk.Now(), fmt.Sprintf("w1-%d", i))
		_, ierr := m.Acquire(ctx, req)
		require.NoError(t, ierr)
	}
	clk.Advance(time.Minute)

	s1 := m.ShardMetricsSummary()
	require.InDelta(t, 60.0, s1.WindowSeconds, 0.1)
	require.Greater(t, s1.EstRPS, 0.0)
	require.Greater(t, s1.EstLimitedRPS, 0.0)
	require.GreaterOrEqual(t, s1.RollingUniqueKeys, uint64(3))
	require.Equal(t, int64(4), s1.LiveSets)
	require.Equal(t, int64(4), s1.LiveLeases)
	require.Equal(t, int64(4), s1.LiveSemaphores)

	// Rotate into window 2 (t = 5m30s): prev holds window 1 traffic.
	clk.Advance(4*time.Minute + 30*time.Second)
	s2 := m.ShardMetricsSummary()
	require.InDelta(t, 330.0, s2.WindowSeconds, 0.1)
	require.Greater(t, s2.EstRPS, 0.0)
	require.Greater(t, s2.EstLimitedRPS, 0.0)

	// Advance > 2 full windows (t = 17m30s): traffic resets to 0 while live state stays exact.
	clk.Advance(12 * time.Minute)
	s3 := m.ShardMetricsSummary()
	require.InDelta(t, 1.0, s3.WindowSeconds, 0.1)
	require.Equal(t, 0.0, s3.EstRPS)
	require.Equal(t, 0.0, s3.EstLimitedRPS)
	require.Equal(t, uint64(0), s3.RollingUniqueKeys)
	require.Equal(t, int64(4), s3.LiveSets)
	require.Equal(t, int64(4), s3.LiveLeases)
}
