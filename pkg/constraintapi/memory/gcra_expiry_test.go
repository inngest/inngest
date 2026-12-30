package memory

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func gcraBucketTotalKeys(e *gcraExpiryIndex) int {
	total := 0
	e.buckets.Range(func(_, v any) bool {
		b := v.(*gcraExpiryBucket)
		b.mu.Lock()
		total += len(b.keys)
		b.mu.Unlock()
		return true
	})
	return total
}

func gcraTableExactLen(t *gcraTable) int {
	n := 0
	t.each(func(cellKey, gcraEntry) { n++ })
	return n
}

func gcraTableNonNilShards(t *gcraTable) int {
	n := 0
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		if sh.m != nil {
			n++
		}
		sh.mu.Unlock()
	}
	return n
}

func TestGCRAExpiryOExpiredSkipsLongLivedCells(t *testing.T) {
	ctx := context.Background()
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))

	primary, err := NewManager(
		WithShardName("gcra-primary"),
		WithClock(clock),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = primary.Close() }()

	follower, err := NewManager(
		WithShardName("gcra-follower"),
		WithClock(clock),
		WithFollower(),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()

	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	src := constraintapi.LeaseSource{
		Service:  constraintapi.ServiceExecutor,
		Location: constraintapi.CallerLocationItemLease,
	}
	nowMS := clock.Now().UnixMilli()

	// Seed 2,000 long-lived (24h) GCRA entries directly on the follower via RecTAT
	// (mirroring StateRecords / replication of 24h rate limits) and 50 on the
	// primary via Acquire.
	const followerLongCount = 2000
	recs := make([]Record, 0, followerLongCount+5)
	longExpiryMS := nowMS + int64((24*time.Hour)/time.Millisecond)
	shortExpiryMS := nowMS + int64((2*time.Second)/time.Millisecond)
	for i := range followerLongCount {
		k := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "expr", fmt.Sprintf("long-%d", i))
		recs = append(recs, Record{
			Kind:        RecTAT,
			KeyA:        k.a,
			KeyB:        k.b,
			TAT:         float64(longExpiryMS) * 1e6,
			ExpiresAtMS: longExpiryMS,
			Version:     uint64(nowMS)<<tatVersionShift + uint64(i+1),
		})
	}
	for i := range 5 {
		k := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "expr", fmt.Sprintf("short-%d", i))
		recs = append(recs, Record{
			Kind:        RecTAT,
			KeyA:        k.a,
			KeyB:        k.b,
			TAT:         float64(shortExpiryMS) * 1e6,
			ExpiresAtMS: shortExpiryMS,
			Version:     uint64(nowMS)<<tatVersionShift + uint64(followerLongCount+i+1),
		})
	}
	require.NoError(t, follower.Apply(recs))
	require.Equal(t, followerLongCount+5, gcraTableExactLen(&follower.gcra))
	require.Equal(t, int64(followerLongCount+5), follower.gcra.len())
	// Replicated 24h entries land directly in the 24h bucket (2 buckets total: 2s + 24h).
	require.Equal(t, 2, follower.gcraExpiry.bucketCount())

	// Primary: 50 long-lived (24h) + 5 short-lived (2s) rate-limit keys via Acquire.
	const primaryLongCount = 50
	for i := range primaryLongCount {
		keyHash := fmt.Sprintf("p-long-%d", i)
		cfg := constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			RateLimit: []constraintapi.RateLimitConfig{{
				Scope:             enums.RateLimitScopeFn,
				Limit:             1,
				Period:            int((24 * time.Hour).Seconds()),
				KeyExpressionHash: "expr-long",
			}},
		}
		resp, ierr := primary.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			IdempotencyKey:       fmt.Sprintf("acq-long-%d", i),
			AccountID:            accountID,
			EnvID:                envID,
			FunctionID:           fnID,
			Amount:               1,
			LeaseIdempotencyKeys: []string{fmt.Sprintf("lease-long-%d", i)},
			CurrentTime:          clock.Now(),
			Duration:             5 * time.Second,
			MaximumLifetime:      time.Minute,
			Source:               src,
			Configuration:        cfg,
			Constraints: []constraintapi.ConstraintItem{{
				Kind: constraintapi.ConstraintKindRateLimit,
				RateLimit: &constraintapi.RateLimitConstraint{
					Scope:             enums.RateLimitScopeFn,
					KeyExpressionHash: "expr-long",
					EvaluatedKeyHash:  keyHash,
				},
			}},
		})
		require.NoError(t, ierr)
		require.Len(t, resp.Leases, 1)
	}
	for i := range 5 {
		keyHash := fmt.Sprintf("p-short-%d", i)
		cfg := constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			RateLimit: []constraintapi.RateLimitConfig{{
				Scope:             enums.RateLimitScopeFn,
				Limit:             1,
				Period:            2,
				KeyExpressionHash: "expr-short",
			}},
		}
		resp, ierr := primary.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			IdempotencyKey:       fmt.Sprintf("acq-short-%d", i),
			AccountID:            accountID,
			EnvID:                envID,
			FunctionID:           fnID,
			Amount:               1,
			LeaseIdempotencyKeys: []string{fmt.Sprintf("lease-short-%d", i)},
			CurrentTime:          clock.Now(),
			Duration:             5 * time.Second,
			MaximumLifetime:      time.Minute,
			Source:               src,
			Configuration:        cfg,
			Constraints: []constraintapi.ConstraintItem{{
				Kind: constraintapi.ConstraintKindRateLimit,
				RateLimit: &constraintapi.RateLimitConstraint{
					Scope:             enums.RateLimitScopeFn,
					KeyExpressionHash: "expr-short",
					EvaluatedKeyHash:  keyHash,
				},
			}},
		})
		require.NoError(t, ierr)
		require.Len(t, resp.Leases, 1)
	}
	require.Equal(t, primaryLongCount+5, gcraTableExactLen(&primary.gcra))
	require.Equal(t, int64(primaryLongCount+5), primary.gcra.len())
	// Primary's entries also land directly in their true expiry buckets (2s + 24h).
	require.Equal(t, 2, primary.gcraExpiry.bucketCount())

	// Advance 5s: short-lived entries expire and are dropped; long-lived entries remain.
	clock.Advance(5 * time.Second)
	follower.FollowerHousekeep()
	require.Equal(t, followerLongCount, gcraTableExactLen(&follower.gcra))
	require.Equal(t, int64(followerLongCount), follower.gcra.len())
	require.Equal(t, 1, follower.gcraExpiry.bucketCount())

	primary.housekeep(primary.nowMS())
	require.Equal(t, primaryLongCount, gcraTableExactLen(&primary.gcra))
	require.Equal(t, int64(primaryLongCount), primary.gcra.len())
	require.Equal(t, 1, primary.gcraExpiry.bucketCount())
	require.Equal(t, primaryLongCount, gcraBucketTotalKeys(primary.gcraExpiry))

	// Advance past 24h: all remaining entries are dropped and empty shard maps reset to nil.
	clock.Advance(24*time.Hour + 5*time.Second)
	follower.FollowerHousekeep()
	require.Zero(t, gcraTableExactLen(&follower.gcra))
	require.Zero(t, follower.gcra.len())
	require.Zero(t, follower.gcraExpiry.bucketCount())
	require.Zero(t, gcraTableNonNilShards(&follower.gcra), "emptied shard maps must release backing memory")

	primary.housekeep(primary.nowMS())
	require.Zero(t, gcraTableExactLen(&primary.gcra))
	require.Zero(t, primary.gcra.len())
	require.Zero(t, primary.gcraExpiry.bucketCount())
	require.Zero(t, gcraTableNonNilShards(&primary.gcra), "emptied shard maps must release backing memory")
}

func TestGCRAExpiryHotKeySingleBucketEntry(t *testing.T) {
	ctx := context.Background()
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))

	m, err := NewManager(
		WithShardName("gcra-hot"),
		WithClock(clock),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	src := constraintapi.LeaseSource{
		Service:  constraintapi.ServiceExecutor,
		Location: constraintapi.CallerLocationItemLease,
	}
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		RateLimit: []constraintapi.RateLimitConfig{{
			Scope:             enums.RateLimitScopeFn,
			Limit:             1000,
			Period:            100,
			KeyExpressionHash: "hot-expr",
		}},
	}
	ci := constraintapi.ConstraintItem{
		Kind: constraintapi.ConstraintKindRateLimit,
		RateLimit: &constraintapi.RateLimitConstraint{
			Scope:             enums.RateLimitScopeFn,
			KeyExpressionHash: "hot-expr",
			EvaluatedKeyHash:  "hot-key",
		},
	}

	// Hammer the same hot key 200 times within the same window, advancing time
	// slightly on each call so TAT and expiresAt move forward on every update.
	for i := range 200 {
		clock.Advance(50 * time.Millisecond)
		resp, ierr := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			IdempotencyKey:       fmt.Sprintf("hot-%d", i),
			AccountID:            accountID,
			EnvID:                envID,
			FunctionID:           fnID,
			Amount:               1,
			LeaseIdempotencyKeys: []string{fmt.Sprintf("hot-lease-%d", i)},
			CurrentTime:          clock.Now(),
			Duration:             5 * time.Second,
			MaximumLifetime:      time.Minute,
			Source:               src,
			Configuration:        cfg,
			Constraints:          []constraintapi.ConstraintItem{ci},
		})
		require.NoError(t, ierr)
		require.Len(t, resp.Leases, 1)
	}

	require.Equal(t, 1, gcraTableExactLen(&m.gcra))
	require.Equal(t, 1, gcraBucketTotalKeys(m.gcraExpiry), "hot key must have only one entry in the expiry index")

	// Advance 2s and housekeep: entry is still live (~10s TAT ahead) and re-schedules once.
	clock.Advance(2 * time.Second)
	m.housekeep(m.nowMS())
	require.Equal(t, 1, gcraTableExactLen(&m.gcra))
	require.Equal(t, int64(1), m.gcra.len())
	require.Equal(t, 1, gcraBucketTotalKeys(m.gcraExpiry))

	// Advance past expiry with no more updates: entry is dropped cleanly.
	clock.Advance(30 * time.Second)
	m.housekeep(m.nowMS())
	require.Zero(t, gcraTableExactLen(&m.gcra))
	require.Zero(t, m.gcra.len())
	require.Zero(t, m.gcraExpiry.bucketCount())
}

func TestGCRAExpiryCheckDoesNotAllocateEntry(t *testing.T) {
	ctx := context.Background()
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	m, err := NewManager(
		WithShardName("gcra-check"),
		WithClock(clock),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	_, uerr, ierr := m.Check(ctx, &constraintapi.CapacityCheckRequest{
		AccountID:  accountID,
		EnvID:      envID,
		FunctionID: fnID,
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			RateLimit: []constraintapi.RateLimitConfig{{
				Scope:             enums.RateLimitScopeFn,
				Limit:             1,
				Period:            3600,
				KeyExpressionHash: "expr",
			}},
		},
		Constraints: []constraintapi.ConstraintItem{{
			Kind: constraintapi.ConstraintKindRateLimit,
			RateLimit: &constraintapi.RateLimitConstraint{
				Scope:             enums.RateLimitScopeFn,
				KeyExpressionHash: "expr",
				EvaluatedKeyHash:  "never-written",
			},
		}},
	})
	require.NoError(t, uerr)
	require.NoError(t, ierr)
	require.Zero(t, m.gcra.len(), "read-only Check must not insert empty GCRA entries")
	require.Zero(t, gcraTableNonNilShards(&m.gcra))
}

func TestGCRAExpiryRollbackReindexesEarlier(t *testing.T) {
	ctx := context.Background()
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))

	m, err := NewManager(
		WithShardName("gcra-rollback"),
		WithClock(clock),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	accountID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	src := constraintapi.LeaseSource{
		Service:  constraintapi.ServiceExecutor,
		Location: constraintapi.CallerLocationItemLease,
	}
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency: constraintapi.ConcurrencyConfig{
			FunctionConcurrency: 1,
		},
		RateLimit: []constraintapi.RateLimitConfig{{
			Scope:             enums.RateLimitScopeFn,
			Limit:             10,
			Period:            int((24 * time.Hour).Seconds()),
			KeyExpressionHash: "rb-expr",
		}},
	}
	rlCI := constraintapi.ConstraintItem{
		Kind: constraintapi.ConstraintKindRateLimit,
		RateLimit: &constraintapi.RateLimitConstraint{
			Scope:             enums.RateLimitScopeFn,
			KeyExpressionHash: "rb-expr",
			EvaluatedKeyHash:  "rb-key",
		},
	}
	concCI := constraintapi.ConstraintItem{
		Kind: constraintapi.ConstraintKindConcurrency,
		Concurrency: &constraintapi.ConcurrencyConstraint{
			Scope: enums.ConcurrencyScopeFn,
			Mode:  enums.ConcurrencyModeStep,
		},
	}

	resp, ierr := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		IdempotencyKey:       "rb-1",
		AccountID:            accountID,
		EnvID:                envID,
		FunctionID:           fnID,
		Amount:               1,
		LeaseIdempotencyKeys: []string{"rb-lease-1"},
		CurrentTime:          clock.Now(),
		Duration:             5 * time.Second,
		MaximumLifetime:      time.Minute,
		Source:               src,
		Configuration:        cfg,
		Constraints:          []constraintapi.ConstraintItem{rlCI, concCI},
	})
	require.NoError(t, ierr)
	require.Len(t, resp.Leases, 1)

	clock.Advance(2 * time.Second)
	m.housekeep(m.nowMS())
	require.Equal(t, 1, gcraTableExactLen(&m.gcra))

	key := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "rb-expr", "rb-key")
	sh := m.gcra.shard(key)
	sh.mu.Lock()
	oldBucket := sh.m[key].indexedBucket
	sh.mu.Unlock()

	rc := &resolvedConstraint{
		item:     rlCI,
		limits:   constraintapi.ConstraintLimits{Limit: 10, Period: int(24 * time.Hour)},
		stateKey: key,
		period:   float64(24 * time.Hour),
	}
	var vw view
	m.rollbackGCRA(passCtx{nowMS: m.nowMS(), nowNS: clock.Now().UnixNano()}, rc, 1, &vw)

	sh.mu.Lock()
	newBucket := sh.m[key].indexedBucket
	sh.mu.Unlock()
	require.Less(t, newBucket, oldBucket, "rollback should schedule the entry in an earlier bucket")

	clock.Advance(3 * time.Second)
	m.housekeep(m.nowMS())
	require.Zero(t, gcraTableExactLen(&m.gcra))
	require.Zero(t, m.gcra.len())
}

func TestFollowerHousekeepCellsConcurrentWithApply(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	follower, err := NewManager(
		WithShardName("gcra-race"),
		WithClock(clock),
		WithFollower(),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()

	accountID, fnID := uuid.New(), uuid.New()
	var stop atomic.Bool
	var wg sync.WaitGroup

	// Background goroutine continuously runs FollowerHousekeepCells concurrently with Apply.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			follower.FollowerHousekeepCells()
		}
	}()

	baseMS := clock.Now().UnixMilli()
	const longKeys = 200
	longExpiry := baseMS + int64((time.Hour)/time.Millisecond)
	for round := range 20 {
		clock.Advance(2 * time.Second)
		nowMS := clock.Now().UnixMilli()
		batch := make([]Record, 0, longKeys+50)
		for i := range longKeys {
			k := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "long", fmt.Sprintf("k-%d", i))
			batch = append(batch, Record{
				Kind:        RecTAT,
				KeyA:        k.a,
				KeyB:        k.b,
				TAT:         float64(longExpiry) * 1e6,
				ExpiresAtMS: longExpiry,
				Version:     uint64(nowMS)<<tatVersionShift + uint64(round*1000+i+1),
			})
		}
		for i := range 25 {
			k := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "short", fmt.Sprintf("r-%d-%d", round, i))
			exp := nowMS + 1000
			batch = append(batch, Record{
				Kind:        RecTAT,
				KeyA:        k.a,
				KeyB:        k.b,
				TAT:         float64(exp) * 1e6,
				ExpiresAtMS: exp,
				Version:     uint64(nowMS)<<tatVersionShift + uint64(i+1),
			})
			sk := cellKeyOf('u', accountID, fmt.Sprintf("sem-%d", i), "")
			batch = append(batch,
				Record{Kind: RecDelta, KeyA: sk.a, KeyB: sk.b, Value: 1},
				Record{Kind: RecDelta, KeyA: sk.a, KeyB: sk.b, Value: -1},
			)
		}
		require.NoError(t, follower.Apply(batch))
		follower.FollowerHousekeepPages()
	}

	stop.Store(true)
	wg.Wait()

	// Advance past short-lived entries and run a final cleanup: all 200 long-lived keys remain intact.
	clock.Advance(10 * time.Second)
	follower.FollowerHousekeep()
	require.Equal(t, longKeys, gcraTableExactLen(&follower.gcra))
	require.Equal(t, int64(longKeys), follower.gcra.len())
	for i := range longKeys {
		k := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "long", fmt.Sprintf("k-%d", i))
		_, present := follower.gcra.load(k, follower.nowMS())
		require.True(t, present, "long-lived key %d must survive concurrent housekeeping", i)
	}
}

func TestFollowerHousekeepDoesNotReviveOlderRecTATInBatch(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	follower, err := NewManager(
		WithShardName("gcra-no-revive"),
		WithClock(clock),
		WithFollower(),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()

	accountID, fnID := uuid.New(), uuid.New()
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			follower.FollowerHousekeepCells()
		}
	}()

	for round := range 25 {
		key := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "revive", fmt.Sprintf("k-%d", round))
		nowMS := clock.Now().UnixMilli()
		expiredAt := nowMS - 1000
		futureAt := nowMS + int64(time.Hour/time.Millisecond)
		newerVer := uint64(nowMS)<<tatVersionShift + 2
		olderVer := uint64(nowMS)<<tatVersionShift + 1

		require.NoError(t, follower.Apply([]Record{{
			Kind:        RecTAT,
			KeyA:        key.a,
			KeyB:        key.b,
			TAT:         float64(expiredAt) * 1e6,
			ExpiresAtMS: expiredAt,
			Version:     newerVer,
		}}))

		batch := make([]Record, 0, 502)
		batch = append(batch, Record{
			Kind:        RecTAT,
			KeyA:        key.a,
			KeyB:        key.b,
			TAT:         float64(expiredAt) * 1e6,
			ExpiresAtMS: expiredAt,
			Version:     newerVer,
		})
		for j := range 500 {
			sk := cellKeyOf('u', accountID, fmt.Sprintf("pad-%d", j), "")
			batch = append(batch, Record{Kind: RecDelta, KeyA: sk.a, KeyB: sk.b, Value: 0})
		}
		batch = append(batch, Record{
			Kind:        RecTAT,
			KeyA:        key.a,
			KeyB:        key.b,
			TAT:         float64(futureAt) * 1e6,
			ExpiresAtMS: futureAt,
			Version:     olderVer,
		})

		clock.Advance(2 * time.Second)
		require.NoError(t, follower.Apply(batch))

		_, present := follower.gcra.load(key, follower.nowMS())
		require.False(t, present, "older RecTAT in round %d must not revive expired entry", round)
	}

	stop.Store(true)
	wg.Wait()
}

func TestResolveStreamingHashParityAndZeroAllocs(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	m, err := NewManager(
		WithShardName("resolve-allocs"),
		WithClock(clock),
		WithSweepInterval(0),
	)
	require.NoError(t, err)
	defer func() { _ = m.Close() }()

	accountID, envID, fnID, appID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	leaseKeys := make([]string, 8)
	leaseRuns := make(map[string]ulid.ULID, 8)
	for i := range leaseKeys {
		k := fmt.Sprintf("lease-idempotency-key-number-%02d-with-extra-padding", i)
		leaseKeys[i] = k
		leaseRuns[k] = ulid.Make()
	}

	req := &constraintapi.CapacityAcquireRequest{
		IdempotencyKey:       "acquire-idempotency-key-with-realistic-production-length",
		AccountID:            accountID,
		EnvID:                envID,
		FunctionID:           fnID,
		AppID:                appID,
		Amount:               8,
		LeaseIdempotencyKeys: leaseKeys,
		LeaseRunIDs:          leaseRuns,
		CurrentTime:          clock.Now(),
		Duration:             20 * time.Second,
		MaximumLifetime:      5 * time.Minute,
		Source: constraintapi.LeaseSource{
			Service:  constraintapi.ServiceExecutor,
			Location: constraintapi.CallerLocationItemLease,
		},
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 7,
			Concurrency: constraintapi.ConcurrencyConfig{
				AccountConcurrency:  3000,
				FunctionConcurrency: 50,
				CustomConcurrencyKeys: []constraintapi.CustomConcurrencyLimit{{
					Scope:             enums.ConcurrencyScopeFn,
					Mode:              enums.ConcurrencyModeStep,
					Limit:             10,
					KeyExpressionHash: "expr-hash-concurrency-custom-key-0123456789abcdef",
				}},
			},
			RateLimit: []constraintapi.RateLimitConfig{{
				Scope:             enums.RateLimitScopeFn,
				Limit:             100,
				Period:            60,
				KeyExpressionHash: "expr-hash-ratelimit-custom-key-0123456789abcdef",
			}},
		},
		Constraints: []constraintapi.ConstraintItem{
			{Kind: constraintapi.ConstraintKindConcurrency, Concurrency: &constraintapi.ConcurrencyConstraint{Scope: enums.ConcurrencyScopeAccount, Mode: enums.ConcurrencyModeStep}},
			{Kind: constraintapi.ConstraintKindConcurrency, Concurrency: &constraintapi.ConcurrencyConstraint{Scope: enums.ConcurrencyScopeFn, Mode: enums.ConcurrencyModeStep}},
			{Kind: constraintapi.ConstraintKindConcurrency, Concurrency: &constraintapi.ConcurrencyConstraint{Scope: enums.ConcurrencyScopeFn, Mode: enums.ConcurrencyModeStep, KeyExpressionHash: "expr-hash-concurrency-custom-key-0123456789abcdef", EvaluatedKeyHash: "eval-hash-concurrency-0123456789abcdef"}},
			{Kind: constraintapi.ConstraintKindRateLimit, RateLimit: &constraintapi.RateLimitConstraint{Scope: enums.RateLimitScopeFn, KeyExpressionHash: "expr-hash-ratelimit-custom-key-0123456789abcdef", EvaluatedKeyHash: "eval-hash-ratelimit-0123456789abcdef"}},
		},
	}

	// Verify exact byte-for-byte hash parity with contiguous byte-buffer hashing.
	buf, ierr := appendSetIdentity(nil, req.AccountID, req.EnvID, req.FunctionID, req.AppID, req.Configuration, req.Constraints)
	require.NoError(t, ierr)
	buf = appendStr(buf, "acq")
	buf = appendStr(buf, req.IdempotencyKey)
	buf = appendInt(buf, req.Amount)
	buf = appendU64(buf, uint64(req.MaximumLifetime.Milliseconds()))
	buf = appendInt(buf, int(req.Source.Service))
	buf = appendInt(buf, int(req.Source.Location))
	buf = appendInt(buf, int(req.Source.RunProcessingMode))
	buf = appendInt(buf, len(req.LeaseIdempotencyKeys))
	for _, k := range req.LeaseIdempotencyKeys {
		buf = appendStr(buf, k)
	}
	buf = appendInt(buf, len(req.LeaseRunIDs))
	sortedKeys := make([]string, 0, len(req.LeaseRunIDs))
	for k := range req.LeaseRunIDs {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)
	for _, k := range sortedKeys {
		v := req.LeaseRunIDs[k]
		buf = appendStr(buf, k)
		buf = appendBytes(buf, v[:])
	}
	wantAcqKey := xxhash.Sum64(buf)

	// Warm up cached constraintSet, then verify hash parity and 0 allocs/op.
	_, gotAcqKey, ierr := m.resolve(req)
	require.NoError(t, ierr)
	require.Equal(t, wantAcqKey, gotAcqKey)

	allocs := testing.AllocsPerRun(50, func() {
		_, _, _ = m.resolve(req)
	})
	require.Zero(t, allocs, "cached resolve() for multi-constraint 8-lease batch must allocate 0 bytes")
}

func BenchmarkHousekeepWithLiveGCRA(b *testing.B) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	follower, err := NewManager(
		WithShardName("gcra-bench"),
		WithClock(clock),
		WithFollower(),
		WithSweepInterval(0),
	)
	require.NoError(b, err)
	defer func() { _ = follower.Close() }()

	accountID, fnID := uuid.New(), uuid.New()
	nowMS := clock.Now().UnixMilli()
	const liveCount = 200_000
	// Place expiry far beyond b.N*5s so every iteration runs with all 200k entries live.
	longExpiryMS := nowMS + int64((100*365*24*time.Hour)/time.Millisecond)
	recs := make([]Record, liveCount)
	for i := range liveCount {
		k := scopedKey('r', accountID, int(enums.RateLimitScopeFn), fnID, "bench", fmt.Sprintf("key-%d", i))
		recs[i] = Record{
			Kind:        RecTAT,
			KeyA:        k.a,
			KeyB:        k.b,
			TAT:         float64(longExpiryMS) * 1e6,
			ExpiresAtMS: longExpiryMS,
			Version:     uint64(nowMS)<<tatVersionShift + uint64(i+1),
		}
	}
	require.NoError(b, follower.Apply(recs))

	b.ResetTimer()
	for range b.N {
		clock.Advance(5 * time.Second)
		follower.FollowerHousekeep()
	}
	b.StopTimer()
	require.Equal(b, liveCount, gcraTableExactLen(&follower.gcra))
}
