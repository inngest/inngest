package memory

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func newTestManager(t testing.TB, clock clockwork.Clock, opts ...Option) *Manager {
	t.Helper()
	all := append([]Option{
		WithShardName("topk-test"),
		WithClock(clock),
		WithSweepInterval(0),
	}, opts...)
	m, err := NewManager(all...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func makeConcurrencyReq(acct, env, fn, app uuid.UUID, keyHash string, limit int, now time.Time, idem string) *constraintapi.CapacityAcquireRequest {
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency: constraintapi.ConcurrencyConfig{
			FunctionConcurrency: limit,
		},
	}
	item := constraintapi.ConstraintItem{
		Kind: constraintapi.ConstraintKindConcurrency,
		Concurrency: &constraintapi.ConcurrencyConstraint{
			Mode:  enums.ConcurrencyModeStep,
			Scope: enums.ConcurrencyScopeFn,
		},
	}
	if keyHash != "" {
		exprHash := "expr-hash"
		cfg.Concurrency.CustomConcurrencyKeys = []constraintapi.CustomConcurrencyLimit{{
			Mode:              enums.ConcurrencyModeStep,
			Scope:             enums.ConcurrencyScopeFn,
			Limit:             limit,
			KeyExpressionHash: exprHash,
		}}
		item.Concurrency.KeyExpressionHash = exprHash
		item.Concurrency.EvaluatedKeyHash = keyHash
	}
	return &constraintapi.CapacityAcquireRequest{
		AccountID:            acct,
		EnvID:                env,
		FunctionID:           fn,
		AppID:                app,
		IdempotencyKey:       idem,
		Constraints:          []constraintapi.ConstraintItem{item},
		Amount:               1,
		Configuration:        cfg,
		LeaseIdempotencyKeys: []string{idem + "-lease"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          now,
		Duration:             5 * time.Second,
		MaximumLifetime:      time.Hour,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	}
}

func TestHLL12Accuracy(t *testing.T) {
	for _, n := range []int{10, 1_000, 10_000} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			var h hll12
			for i := 0; i < n; i++ {
				h.add(hashCellKey(cellKey{a: uint64(i + 1), b: uint64(i*7 + 3)}))
			}
			got := h.count()
			relErr := math.Abs(float64(got)-float64(n)) / float64(n)
			// Linear counting for n=10 is exact within ±1; for 1k/10k HLL p=12
			// has standard error ~1.04/sqrt(4096) ≈ 1.6%, well within 5%.
			maxErr := 0.05
			if n == 10 {
				maxErr = 0.15 // ±1 out of 10
			}
			require.LessOrEqualf(t, relErr, maxErr, "n=%d got=%d relErr=%.4f", n, got, relErr)
		})
	}

	// Merge of two disjoint HLLs should approximate their union.
	var a, b hll12
	for i := 0; i < 2500; i++ {
		a.add(hashCellKey(cellKey{a: uint64(i + 1), b: 1}))
	}
	for i := 2500; i < 5000; i++ {
		b.add(hashCellKey(cellKey{a: uint64(i + 1), b: 1}))
	}
	a.mergeFrom(&b)
	got := a.count()
	relErr := math.Abs(float64(got)-5000.0) / 5000.0
	require.LessOrEqual(t, relErr, 0.05, "merged got=%d", got)
}

func TestSpaceSavingHeavyHittersAndZeroAllocs(t *testing.T) {
	var ss spaceSaving[uuid.UUID]

	heavy1 := uuid.New()
	heavy2 := uuid.New()
	heavy3 := uuid.New()

	// Feed 3 heavy hitters mixed with a long tail of 1000 noise keys.
	for i := 0; i < 2000; i++ {
		ss.add(heavy1, 64, 0, 0)
		if i%2 == 0 {
			ss.add(heavy2, 64, 0, 0)
		}
		if i%4 == 0 {
			ss.add(heavy3, 8, 8, 8)
		}
		// Noise tail: 1000 distinct keys each appearing twice.
		noiseID := uuid.UUID{byte(i % 1000), byte((i % 1000) >> 8), 0xaa}
		ss.add(noiseID, 64, 0, 0)
	}

	require.Equal(t, topKCapacity, ss.n, "sketch must stay bounded at topKCapacity")

	var found1, found2, found3 ssEntry[uuid.UUID]
	var maxNoise int64
	for i := 0; i < ss.n; i++ {
		e := ss.entries[i]
		switch e.key {
		case heavy1:
			found1 = e
		case heavy2:
			found2 = e
		case heavy3:
			found3 = e
		default:
			if e.reqs > maxNoise {
				maxNoise = e.reqs
			}
		}
	}
	require.Greater(t, found1.reqs, found2.reqs)
	require.Greater(t, found2.reqs, maxNoise)
	require.Equal(t, int64(2000*64), found1.reqs)
	require.Equal(t, int64(2000), found1.samples)
	require.Equal(t, int64(0), found1.reqsErr)
	require.Equal(t, int64(1000*64), found2.reqs)
	require.Equal(t, int64(500*8), found3.limited)
	require.Equal(t, int64(500*8), found3.exhausted)

	// Verify zero heap allocations on update.
	key := uuid.New()
	allocs := testing.AllocsPerRun(100, func() {
		ss.add(key, 64, 0, 0)
	})
	require.Zero(t, allocs, "spaceSaving.add must do zero heap allocations")
}

func TestTopKWindowRotation(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)

	acctA := uuid.New()
	acctB := uuid.New()
	envID := uuid.New()
	fnA := uuid.New()
	fnB := uuid.New()
	appID := uuid.New()

	// Populate window 1 (t=0..1m) with limited traffic for acctA (1-in-8 sampled).
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		req := makeConcurrencyReq(acctA, envID, fnA, appID, fmt.Sprintf("kA-%d", i%5), 1, clk.Now(), fmt.Sprintf("w1-%d", i))
		_, err := m.Acquire(ctx, req)
		require.NoError(t, err)
	}
	clk.Advance(time.Minute)

	snap1 := m.TopK(TopKOptions{TopN: 10})
	require.InDelta(t, 60.0, snap1.WindowSeconds, 0.1)
	require.GreaterOrEqual(t, snap1.RollingUniqueKeys, uint64(4))
	require.NotEmpty(t, snap1.TopAccountsByReqs)
	require.Equal(t, acctA, snap1.TopAccountsByReqs[0].AccountID)
	require.Greater(t, snap1.TopAccountsByReqs[0].EstRPS, 0.0)
	require.Greater(t, snap1.TopAccountsByReqs[0].EstLimited, int64(0))

	// Advance past 5m boundary (t=5m30s): acctA rotates into prev, cur is fresh.
	clk.Advance(4*time.Minute + 30*time.Second)
	m.housekeep(m.nowMS())

	// Add traffic for acctB in cur window.
	for i := 0; i < 200; i++ {
		req := makeConcurrencyReq(acctB, envID, fnB, appID, fmt.Sprintf("kB-%d", i%5), 1, clk.Now(), fmt.Sprintf("w2-%d", i))
		_, err := m.Acquire(ctx, req)
		require.NoError(t, err)
	}

	snap2 := m.TopK(TopKOptions{TopN: 10})
	// Effective window = 5m (prev) + 30s (cur) = 330s.
	require.InDelta(t, 330.0, snap2.WindowSeconds, 0.1)
	// Both acctA (in prev) and acctB (in cur) should be present.
	seen := map[uuid.UUID]bool{}
	for _, e := range snap2.TopAccountsByReqs {
		seen[e.AccountID] = true
	}
	require.True(t, seen[acctA], "acctA from prev window should still appear")
	require.True(t, seen[acctB], "acctB from cur window should appear")

	// Advance another 5m (t=10m30s): acctA ages out completely; acctB rotates to prev.
	clk.Advance(5 * time.Minute)
	snap3 := m.TopK(TopKOptions{TopN: 10})
	require.InDelta(t, 330.0, snap3.WindowSeconds, 0.1)
	seen = map[uuid.UUID]bool{}
	for _, e := range snap3.TopAccountsByReqs {
		seen[e.AccountID] = true
	}
	require.False(t, seen[acctA], "acctA should have aged out after 2 windows")
	require.True(t, seen[acctB], "acctB should remain in prev window")

	// Advance 12m (> 2 windows): both cur and prev reset completely.
	clk.Advance(12 * time.Minute)
	snap4 := m.TopK(TopKOptions{TopN: 10})
	require.InDelta(t, 1.0, snap4.WindowSeconds, 0.1)
	require.Empty(t, snap4.TopAccountsByReqs)
	require.Equal(t, uint64(0), snap4.RollingUniqueKeys)
}

func TestTopKLiveSetsHistogramFilterAndMerge(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m1 := newTestManager(t, clk)
	m2 := newTestManager(t, clk)

	ctx := context.Background()
	acct1 := uuid.New()
	acct2 := uuid.New()
	envID := uuid.New()
	appID := uuid.New()

	fn1 := uuid.New() // 1 key -> bin 0 ("1")
	fn2 := uuid.New() // 2 keys -> bin 1 ("2")
	fn3 := uuid.New() // 5 keys -> bin 3 ("5-8")
	fn4 := uuid.New() // 10 keys -> bin 4 ("9-16") (acct2)

	createSets := func(m *Manager, acct, fn uuid.UUID, n int) {
		for i := 0; i < n; i++ {
			req := makeConcurrencyReq(acct, envID, fn, appID, fmt.Sprintf("key-%s-%d", fn.String()[:8], i), 10, clk.Now(), fmt.Sprintf("set-%s-%d", fn.String()[:8], i))
			_, err := m.Acquire(ctx, req)
			require.NoError(t, err)
		}
	}

	createSets(m1, acct1, fn1, 1)
	createSets(m1, acct1, fn2, 2)
	createSets(m1, acct1, fn3, 5)
	createSets(m2, acct2, fn4, 10)

	// Verify bin helper boundary values.
	require.Equal(t, 0, keysPerFunctionBin(1))
	require.Equal(t, 1, keysPerFunctionBin(2))
	require.Equal(t, 2, keysPerFunctionBin(3))
	require.Equal(t, 2, keysPerFunctionBin(4))
	require.Equal(t, 3, keysPerFunctionBin(5))
	require.Equal(t, 3, keysPerFunctionBin(8))
	require.Equal(t, 4, keysPerFunctionBin(9))
	require.Equal(t, 4, keysPerFunctionBin(16))
	require.Equal(t, 14, keysPerFunctionBin(16384))
	require.Equal(t, 15, keysPerFunctionBin(16385))
	require.Equal(t, 15, keysPerFunctionBin(100000))

	snap1 := m1.TopK(TopKOptions{TopN: 10})
	require.Equal(t, int64(8), snap1.LiveSets)
	require.Equal(t, int64(8), snap1.LiveLeases)
	require.Equal(t, int64(8), snap1.LiveSemaphores)
	require.Equal(t, int64(5), snap1.MaxFunctionKeys)
	require.Equal(t, int64(1), snap1.KeysPerFunctionBins[0]) // fn1 (1)
	require.Equal(t, int64(1), snap1.KeysPerFunctionBins[1]) // fn2 (2)
	require.Equal(t, int64(1), snap1.KeysPerFunctionBins[3]) // fn3 (5)
	require.Len(t, snap1.TopAccountsBySets, 1)
	require.Equal(t, int64(8), snap1.TopAccountsBySets[0].ActiveSets)
	require.Len(t, snap1.TopFunctionsBySets, 3)
	require.Equal(t, fn3, snap1.TopFunctionsBySets[0].FunctionID)
	require.Equal(t, int64(5), snap1.TopFunctionsBySets[0].ActiveSets)

	// AccountID filter on m1 for an absent account returns 0 live sets.
	filteredEmpty := m1.TopK(TopKOptions{AccountID: acct2})
	require.Equal(t, int64(0), filteredEmpty.LiveSets)
	require.Empty(t, filteredEmpty.TopAccountsBySets)
	require.Empty(t, filteredEmpty.TopFunctionsBySets)

	// AccountID filter on m1 for acct1 returns all 8 sets.
	filteredHit := m1.TopK(TopKOptions{AccountID: acct1})
	require.Equal(t, int64(8), filteredHit.LiveSets)

	// Merge m1 + m2 snapshots.
	snap2 := m2.TopK(TopKOptions{TopN: 10})
	merged := MergeTopK([]TopKSnapshot{snap1, snap2}, 10)
	require.Equal(t, int64(18), merged.LiveSets)
	require.Equal(t, int64(18), merged.LiveLeases)
	require.Equal(t, int64(10), merged.MaxFunctionKeys)
	require.Equal(t, int64(1), merged.KeysPerFunctionBins[0])
	require.Equal(t, int64(1), merged.KeysPerFunctionBins[1])
	require.Equal(t, int64(1), merged.KeysPerFunctionBins[3])
	require.Equal(t, int64(1), merged.KeysPerFunctionBins[4])
	require.Len(t, merged.TopAccountsBySets, 2)
	require.Equal(t, acct2, merged.TopAccountsBySets[0].AccountID)
	require.Equal(t, int64(10), merged.TopAccountsBySets[0].ActiveSets)
	require.Equal(t, acct1, merged.TopAccountsBySets[1].AccountID)
	require.Equal(t, int64(8), merged.TopAccountsBySets[1].ActiveSets)
	require.Len(t, merged.TopFunctionsBySets, 4)
	require.Equal(t, fn4, merged.TopFunctionsBySets[0].FunctionID)

	// Truncation to topN=2.
	mergedTop2 := MergeTopK([]TopKSnapshot{snap1, snap2}, 2)
	require.Len(t, mergedTop2.TopFunctionsBySets, 2)
}

func TestFollowerDoesNotAllocateTopKUntilPromote(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	follower := newTestManager(t, clk, WithFollower())
	require.Nil(t, follower.topk.Load(), "follower must not allocate topk tracker")

	// Calling TopK on a follower is safe and returns empty traffic snapshot.
	snap := follower.TopK(TopKOptions{})
	require.Equal(t, 0.0, snap.WindowSeconds)
	require.Equal(t, uint64(0), snap.RollingUniqueKeys)
	require.Empty(t, snap.TopAccountsByReqs)

	// Promoting initializes the topk tracker.
	follower.Promote(nil)
	require.NotNil(t, follower.topk.Load(), "Promote must initialize topk tracker")

	ctx := context.Background()
	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()
	for i := 0; i < 100; i++ {
		req := makeConcurrencyReq(acct, env, fn, app, "hot-after-promote", 1, clk.Now(), fmt.Sprintf("p-%d", i))
		_, err := follower.Acquire(ctx, req)
		require.NoError(t, err)
	}
	snap = follower.TopK(TopKOptions{})
	require.GreaterOrEqual(t, snap.WindowSeconds, 1.0)
	require.GreaterOrEqual(t, snap.RollingUniqueKeys, uint64(1))
	require.NotEmpty(t, snap.TopAccountsByReqs)
}

func TestTopKConcurrentRace(t *testing.T) {
	clk := clockwork.NewRealClock()
	m := newTestManager(t, clk)

	ctx := context.Background()
	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writers running Acquire.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				req := makeConcurrencyReq(acct, env, fn, app, fmt.Sprintf("k-%d", i%16), 2, clk.Now(), fmt.Sprintf("g%d-%d", gid, i))
				_, _ = m.Acquire(ctx, req)
			}
		}(g)
	}

	// Readers running Check.
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_, _, _ = m.Check(ctx, &constraintapi.CapacityCheckRequest{
					AccountID:  acct,
					EnvID:      env,
					FunctionID: fn,
					Configuration: constraintapi.ConstraintConfig{
						FunctionVersion: 1,
						Concurrency: constraintapi.ConcurrencyConfig{
							FunctionConcurrency: 2,
						},
					},
					Constraints: []constraintapi.ConstraintItem{{
						Kind: constraintapi.ConstraintKindConcurrency,
						Concurrency: &constraintapi.ConcurrencyConstraint{
							Mode:  enums.ConcurrencyModeStep,
							Scope: enums.ConcurrencyScopeFn,
						},
					}},
				})
			}
		}()
	}

	// Concurrent TopK snapshots + housekeeping.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = m.TopK(TopKOptions{TopN: 10})
			if i%10 == 0 {
				m.hkMu.Lock()
				m.housekeep(m.nowMS())
				m.hkMu.Unlock()
			}
			time.Sleep(time.Millisecond)
		}
		close(stop)
	}()

	wg.Wait()
}

func BenchmarkSpaceSavingAdd(b *testing.B) {
	var ss spaceSaving[uuid.UUID]
	keys := make([]uuid.UUID, 128)
	for i := range keys {
		keys[i] = uuid.New()
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ss.add(keys[i&127], 64, 0, 0)
	}
}

func TestTopKFullyGrantedLastSlotNotLimited(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)
	ctx := context.Background()

	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()

	// Every acquire consumes the single slot (full grant: granted == 1 == requested)
	// and immediately releases it, so every acquire exhausts the slot (rec.ne > 0)
	// without ever suffering a grant shortfall.  Loop until at least 3 samples
	// are recorded (capped at 4096) so the test is immune to sampling variance.
	var snap TopKSnapshot
	for i := 0; i < 4096; i++ {
		req := makeConcurrencyReq(acct, env, fn, app, "", 1, clk.Now(), fmt.Sprintf("full-%d", i))
		resp, err := m.Acquire(ctx, req)
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)
		require.Empty(t, resp.LimitingConstraints)
		require.NotEmpty(t, resp.ExhaustedConstraints)

		_, err = m.Release(ctx, &constraintapi.CapacityReleaseRequest{
			IdempotencyKey: fmt.Sprintf("rel-%d", i),
			AccountID:      acct,
			LeaseID:        resp.Leases[0].LeaseID,
			Source:         req.Source,
		})
		require.NoError(t, err)

		if (i+1)%64 == 0 {
			snap = m.TopK(TopKOptions{TopN: 10})
			if len(snap.TopAccountsByReqs) == 1 && snap.TopAccountsByReqs[0].Samples >= 3 {
				break
			}
		}
	}

	snap = m.TopK(TopKOptions{TopN: 10})
	require.Len(t, snap.TopAccountsByReqs, 1)
	got := snap.TopAccountsByReqs[0]
	require.GreaterOrEqual(t, got.Samples, int64(3))
	// Each fully-granted sample must take the 1-in-64 (weight=64) group, not 1-in-8.
	require.Equal(t, got.Samples*64, got.EstReqs)
	require.Equal(t, int64(0), got.EstLimited, "fully granted requests must not count as limited")
	require.Equal(t, got.EstReqs, got.EstExhausted, "exhaustion must be tracked separately")
	require.Equal(t, int64(0), snap.TopHotKeys[0].EstLimited)
	require.Equal(t, got.EstReqs, snap.TopHotKeys[0].EstExhausted)
}

func TestTopKHotKeysSeparateScopesAndShareAccountCounters(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)
	tk := m.topk.Load()
	require.NotNil(t, tk)

	acct := uuid.New()
	env := uuid.New()
	fn1 := uuid.New()
	fn2 := uuid.New()
	app := uuid.New()

	buildReq := func(fn uuid.UUID, idem string) *constraintapi.CapacityAcquireRequest {
		return &constraintapi.CapacityAcquireRequest{
			AccountID:      acct,
			EnvID:          env,
			FunctionID:     fn,
			AppID:          app,
			IdempotencyKey: idem,
			Constraints: []constraintapi.ConstraintItem{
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
			},
			Amount: 1,
			Configuration: constraintapi.ConstraintConfig{
				FunctionVersion: 1,
				Concurrency: constraintapi.ConcurrencyConfig{
					AccountConcurrency:  1000,
					FunctionConcurrency: 1000,
				},
			},
			LeaseIdempotencyKeys: []string{idem + "-l"},
			LeaseRunIDs:          map[string]ulid.ULID{},
			CurrentTime:          clk.Now(),
			Duration:             5 * time.Second,
			MaximumLifetime:      time.Hour,
			Source: constraintapi.LeaseSource{
				Service:           constraintapi.ServiceExecutor,
				Location:          constraintapi.CallerLocationItemLease,
				RunProcessingMode: constraintapi.RunProcessingModeBackground,
			},
		}
	}

	// Resolve real constraintSets via m.resolve so rc.hot counter identity
	// matches production Acquire/Check, then feed deterministic samples.
	set1, _, err := m.resolve(buildReq(fn1, "f1"))
	require.NoError(t, err)
	set2, _, err := m.resolve(buildReq(fn2, "f2"))
	require.NoError(t, err)

	rec := &acquireRecord{requested: 1, granted: 1}
	nowMS := m.nowMS()
	for range 3 {
		tk.recordAcquire(nowMS, set1, rec, 64)
	}
	for range 5 {
		tk.recordAcquire(nowMS, set2, rec, 64)
	}

	snap := m.TopK(TopKOptions{TopN: 10})
	// Expect exactly 3 hot keys: 1 shared account concurrency counter, 1 fn1 counter, 1 fn2 counter.
	require.Len(t, snap.TopHotKeys, 3)

	var acctEntry, fn1Entry, fn2Entry *HotKeyEntry
	for i := range snap.TopHotKeys {
		e := &snap.TopHotKeys[i]
		require.NotEmpty(t, e.CellKey)
		switch {
		case e.Scope == "account":
			acctEntry = e
		case e.Scope == "fn" && e.FunctionID == fn1:
			fn1Entry = e
		case e.Scope == "fn" && e.FunctionID == fn2:
			fn2Entry = e
		}
	}
	require.NotNil(t, acctEntry, "shared account concurrency counter must be present as one entry")
	require.Equal(t, uuid.Nil, acctEntry.FunctionID, "account-scoped counter must not carry a single function ID")
	require.NotNil(t, fn1Entry, "fn1 concurrency counter must be separate from account concurrency")
	require.NotNil(t, fn2Entry, "fn2 concurrency counter must be separate from account concurrency")
	require.Equal(t, int64(3*64), fn1Entry.EstReqs)
	require.Equal(t, int64(3), fn1Entry.Samples)
	require.Equal(t, int64(5*64), fn2Entry.EstReqs)
	require.Equal(t, int64(5), fn2Entry.Samples)
	require.Equal(t, int64(8*64), acctEntry.EstReqs)
	require.Equal(t, int64(8), acctEntry.Samples)
	require.NotEqual(t, acctEntry.CellKey, fn1Entry.CellKey)
	require.NotEqual(t, acctEntry.CellKey, fn2Entry.CellKey)
	require.NotEqual(t, fn1Entry.CellKey, fn2Entry.CellKey)
}

func TestTopKContinuousKeyDoesNotAgeOutOfHLL(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)
	ctx := context.Background()

	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()

	// Send traffic to the exact same key every minute for 15 minutes (3 windows)
	// while housekeeping runs, keeping the set cached in m.sets.
	for min := 0; min < 15; min++ {
		req := makeConcurrencyReq(acct, env, fn, app, "steady-key", 10, clk.Now(), fmt.Sprintf("steady-%d", min))
		resp, err := m.Acquire(ctx, req)
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)
		_, err = m.Release(ctx, &constraintapi.CapacityReleaseRequest{
			IdempotencyKey: fmt.Sprintf("steady-rel-%d", min),
			AccountID:      acct,
			LeaseID:        resp.Leases[0].LeaseID,
			Source:         req.Source,
		})
		require.NoError(t, err)

		m.hkMu.Lock()
		m.housekeep(m.nowMS())
		m.hkMu.Unlock()

		snap := m.TopK(TopKOptions{TopN: 10})
		require.Equal(t, uint64(1), snap.RollingUniqueKeys, "continuously active key must not age out at minute %d", min)
		clk.Advance(time.Minute)
	}
}

func TestTopKEvictionTracksErrorBoundAndSamples(t *testing.T) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(t, clk)
	tk := m.topk.Load()
	require.NotNil(t, tk)

	// Fill all 64 slots of the account sketch with 64 busy tenants (100 samples * 64 = 6400 each).
	busy := make([]uuid.UUID, topKCapacity)
	tk.mu.Lock()
	for i := range busy {
		busy[i] = uuid.New()
		for range 100 {
			tk.cur.accounts.add(busy[i], 64, 0, 0)
		}
	}
	// Now 1 quiet tenant arrives with a single sample of weight 64 and evicts one slot.
	quiet := uuid.New()
	tk.cur.accounts.add(quiet, 64, 0, 0)
	tk.mu.Unlock()

	// Account-filtered view must surface the eviction error bound and raw sample count.
	filtered := m.TopK(TopKOptions{TopN: 10, AccountID: quiet})
	require.Len(t, filtered.TopAccountsByReqs, 1)
	got := filtered.TopAccountsByReqs[0]
	require.Equal(t, quiet, got.AccountID)
	require.Equal(t, int64(6464), got.EstReqs)
	require.Equal(t, int64(6400), got.EstReqsError)
	require.Equal(t, int64(1), got.Samples)
	require.Equal(t, int64(64), got.EstReqs-got.EstReqsError, "guaranteed lower bound must equal observed weight")

	// Global ranking must place all 63 busy tenants (guaranteed 6400) ahead of
	// the quiet evicted-slot tenant (guaranteed 64).
	all := m.TopK(TopKOptions{TopN: topKCapacity})
	require.Len(t, all.TopAccountsByReqs, topKCapacity)
	require.Equal(t, quiet, all.TopAccountsByReqs[topKCapacity-1].AccountID)
	require.Equal(t, int64(0), all.TopAccountsByReqs[0].EstReqsError)
	require.Equal(t, int64(100), all.TopAccountsByReqs[0].Samples)
}

func BenchmarkHLL12Add(b *testing.B) {
	var h hll12
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.add(hashCellKey(cellKey{a: uint64(i), b: uint64(i * 31)}))
	}
}

func BenchmarkManagerTopK(b *testing.B) {
	clk := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	m := newTestManager(b, clk)
	ctx := context.Background()
	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()
	app := uuid.New()
	for i := 0; i < 200; i++ {
		req := makeConcurrencyReq(acct, env, fn, app, fmt.Sprintf("k-%d", i), 10, clk.Now(), fmt.Sprintf("b-%d", i))
		_, err := m.Acquire(ctx, req)
		require.NoError(b, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.TopK(TopKOptions{TopN: 20})
	}
}
