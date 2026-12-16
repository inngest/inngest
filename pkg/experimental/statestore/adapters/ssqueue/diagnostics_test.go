package ssqueue_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func makeKeyedQueueItem(acctID, envID, appID, fnID uuid.UUID, runID ulid.ULID, rawID, concKey string) queue.QueueItem {
	it := makeItem(acctID, envID, fnID, runID, rawID, queue.KindStart)
	it.Identifier.AppID = appID
	it.GroupID = rawID
	if concKey != "" {
		it.CustomConcurrencyKeys = []state.CustomConcurrency{
			{Key: concKey, Hash: "event.data.user_id", Limit: 1},
		}
	}
	return queue.QueueItem{
		ID:          rawID,
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        it,
	}
}

func TestDiagnostics_NoisyNeighborAcmeFlow(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC))

	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	otherFnID := uuid.New()

	const freeBuckets uint32 = 4
	free4Buckets := func(_ context.Context, scope stqueue.ScopePath, _ queue.QueueItem) uint32 {
		if uuid.UUID(scope.L1) == acctID {
			return freeBuckets
		}
		return 0
	}

	shard, err := ssqueue.NewEmbedded(t.TempDir(),
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithBucketCountFunc(free4Buckets),
		ssqueue.WithTableOptions(queueengine.TableOptions{
			MaxKHot: 4,
			MinKHot: 4,
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	// Compile-time check that *ssqueue.Shard satisfies DiagnosticsClient.
	var diag ssqueue.DiagnosticsClient = shard

	const whaleKey = "user_id=whale"
	whaleBucketIdx := xxhash.Sum64String(whaleKey) % uint64(freeBuckets)

	// Pick an acme key that hashes into the exact same Free-tier bucket as whale.
	acmeKey := "user_id=acme"
	if xxhash.Sum64String(acmeKey)%uint64(freeBuckets) != whaleBucketIdx {
		for n := 1; n < 1000; n++ {
			cand := fmt.Sprintf("user_id=acme-%d", n)
			if xxhash.Sum64String(cand)%uint64(freeBuckets) == whaleBucketIdx {
				acmeKey = cand
				break
			}
		}
	}
	require.Equal(t, whaleBucketIdx, xxhash.Sum64String(acmeKey)%uint64(freeBuckets))

	// Generate 30 distinct other keys distributed across all 4 buckets, ensuring
	// the whale+acme bucket also has strictly the highest distinct cardinality
	// (12 other keys in whaleBucket + whale + acme = 14 vs 6 in each other bucket).
	var otherKeys []string
	var bucketCounts [freeBuckets]int
	wantPerBucket := func(b uint64) int {
		if b == whaleBucketIdx {
			return 12
		}
		return 6
	}
	for seq := 0; len(otherKeys) < 30; seq++ {
		cand := fmt.Sprintf("user_id=other-%03d", seq)
		b := xxhash.Sum64String(cand) % uint64(freeBuckets)
		if bucketCounts[b] < wantPerBucket(b) {
			bucketCounts[b]++
			otherKeys = append(otherKeys, cand)
		}
	}

	now := clk.Now()
	enqSeq := 0

	// 1. Enqueue 60 noisy-neighbor whale jobs first so they occupy the front of
	//    the whale bucket (hot + cold FIFO).
	for i := range 60 {
		enqSeq++
		qi := makeKeyedQueueItem(acctID, envID, appID, fnID, ulid.Make(), fmt.Sprintf("whale-%02d", i), whaleKey)
		_, err := shard.EnqueueItem(ctx, qi, now.Add(time.Duration(enqSeq)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	// 2. Enqueue 30 other distinct keys across all 4 Free-tier buckets.
	for i, k := range otherKeys {
		enqSeq++
		qi := makeKeyedQueueItem(acctID, envID, appID, fnID, ulid.Make(), fmt.Sprintf("other-%02d", i), k)
		_, err := shard.EnqueueItem(ctx, qi, now.Add(time.Duration(enqSeq)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
	}

	// 3. Enqueue 2 jobs for target customer acme under a shared RunID behind the
	//    whale backlog so both land in real coldqueue.
	acmeRunID := ulid.Make()
	var acmeJobs []queue.QueueItem
	for i := range 2 {
		enqSeq++
		qi := makeKeyedQueueItem(acctID, envID, appID, fnID, acmeRunID, fmt.Sprintf("acme-%d", i), acmeKey)
		enq, err := shard.EnqueueItem(ctx, qi, now.Add(time.Duration(enqSeq)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
		acmeJobs = append(acmeJobs, enq)
	}

	// Add noise on an unrelated function to confirm L4 scope filtering works.
	unrelated := makeKeyedQueueItem(acctID, envID, appID, otherFnID, ulid.Make(), "unrelated-0", "user_id=otherfn")
	_, err = shard.EnqueueItem(ctx, unrelated, now, queue.EnqueueOpts{})
	require.NoError(t, err)

	// Flush & checkpoint so items beyond KHot=4 spill into real coldqueue.
	_, err = shard.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	// Resolve whalePtr from one of acme's stored items.
	acmeStored, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(acmeJobs[1].ID)})
	require.NoError(t, err)
	whalePtr := acmeStored.Pointer
	require.Equal(t, whaleBucketIdx, whalePtr.KeyHash)

	// 4. Claim & ack 5 items from whalePtr with 50ms simulated execution time so
	//    emaExecMS and CompletionRate are populated.
	for i := range 5 {
		clm, err := shard.Client().ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     whalePtr,
			MaxItems:    1,
			LookaheadMS: 5_000,
			LeaseTTLMS:  10_000,
		})
		require.NoError(t, err)
		require.Len(t, clm.Items, 1, "claim warmup %d", i)
		clk.Advance(50 * time.Millisecond)
		err = shard.Client().AckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		})
		require.NoError(t, err)
	}

	// Flush & checkpoint again so KHot=4 remains hot and deep acme jobs live in coldqueue.
	_, err = shard.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	fnScope := stqueue.ScopePath{L1: acctID, L2: envID, L3: appID, L4: fnID}

	// -------------------------------------------------------------------------
	// Flow Step 1: GetQueueOverview (scoped to L4, auto-inferring ScopeLevel)
	// -------------------------------------------------------------------------
	overview, err := diag.GetQueueOverview(ctx, ssqueue.QueueOverviewReq{
		Scope:             &fnScope,
		IncludeHistograms: true,
		IncludeLatency:    true,
		IncludeLittlesLaw: true,
	})
	require.NoError(t, err)
	require.Len(t, overview.Latency, 1)
	require.Equal(t, fnScope, overview.Latency[0].Scope)
	require.Equal(t, uint64(5), overview.Latency[0].QueueWait.Count)
	require.Equal(t, uint64(250_000), overview.Latency[0].Execution.SumUS)
	inspection, err := shard.Inspect(ctx, ssqueue.InspectOptions{IncludeLatency: true, FilterAccount: &acctID})
	require.NoError(t, err)
	require.NotEmpty(t, inspection.Telemetry.Latency)
	require.Equal(t, stqueue.ScopeLevelL1, inspection.Telemetry.Latency[0].Level)
	require.Equal(t, uint64(5), inspection.Telemetry.Latency[0].Execution.Count)
	require.Equal(t, shard.Name(), overview.ShardName)
	require.NotNil(t, overview.ScopeStats)
	require.Equal(t, int64(freeBuckets), overview.ScopeStats.PointerCount)

	// Prove RawKeyHash pass-through: Group HLL must see ~32 distinct raw keys,
	// NOT 4 modulo'd bucket indices!
	require.NotNil(t, overview.GroupCardinality)
	require.InDelta(t, 32.0, overview.GroupCardinality.EstimatedUniqueKeys, 8.0,
		"expected ~32 distinct raw keys (not 4 bounded buckets), got %.1f", overview.GroupCardinality.EstimatedUniqueKeys)
	require.GreaterOrEqual(t, overview.RollingUniqueKeys, uint64(24))

	// Whale+acme bucket must rank #1 across Depth, Cardinality, and Burndown.
	require.Len(t, overview.TopBucketsByDepth, int(freeBuckets))
	require.Equal(t, whalePtr, overview.TopBucketsByDepth[0].Pointer)
	require.Equal(t, freeBuckets, overview.TopBucketsByDepth[0].ConfiguredBuckets)
	require.Equal(t, fnID.String(), overview.TopBucketsByDepth[0].FunctionID)

	require.NotEmpty(t, overview.TopBucketsByCardinality)
	require.Equal(t, whalePtr, overview.TopBucketsByCardinality[0].Pointer)

	require.NotEmpty(t, overview.TopBucketsByBurndown)
	require.Equal(t, whalePtr, overview.TopBucketsByBurndown[0].Pointer)
	require.True(t, overview.TopBucketsByBurndown[0].BurndownKnown)
	require.Greater(t, overview.TopBucketsByBurndown[0].EstBurndownSec, 0.0)

	// Unrelated function must be filtered out of TopBucketsByDepth.
	for _, b := range overview.TopBucketsByDepth {
		require.Equal(t, fnID.String(), b.FunctionID)
	}
	require.NotNil(t, overview.Histograms)
	require.NotEmpty(t, overview.FunctionLittlesLaw)

	// -------------------------------------------------------------------------
	// Flow Step 2: InspectItem for acme's cold-spilled job
	// -------------------------------------------------------------------------
	acmeInspect, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: acmeJobs[1].ID})
	require.NoError(t, err)
	require.Equal(t, acmeJobs[1].ID, acmeInspect.JobID)
	require.NotNil(t, acmeInspect.Item)
	require.Equal(t, acmeJobs[1].ID, acmeInspect.Item.ID)
	require.Equal(t, "cold", acmeInspect.Location)
	require.False(t, acmeInspect.InProgress)
	require.Greater(t, acmeInspect.Position, int64(0))
	require.True(t, acmeInspect.ETAKnown)
	require.Greater(t, acmeInspect.EstStartETASec, 0.0)
	require.Greater(t, acmeInspect.EstFinishETASec, acmeInspect.EstStartETASec)

	require.Greater(t, acmeInspect.Bucket.EstCardinality, 1.5)
	require.Equal(t, freeBuckets, acmeInspect.Bucket.ConfiguredBuckets)
	require.NotEmpty(t, acmeInspect.Bucket.TopKeys)
	require.True(t, strings.Contains(acmeInspect.Bucket.TopKeys[0].KeySample, "whale"),
		"expected top heavy hitter key to contain 'whale', got %q", acmeInspect.Bucket.TopKeys[0].KeySample)
	require.GreaterOrEqual(t, acmeInspect.Bucket.TopKeys[0].Share, 0.5)

	require.Contains(t, acmeInspect.WaitReasons, ssqueue.WaitReasonBucketBacklog)
	require.Contains(t, acmeInspect.WaitReasons, ssqueue.WaitReasonSharedBucketContention)

	// -------------------------------------------------------------------------
	// Flow Step 3: InspectRun for acme's RunID
	// -------------------------------------------------------------------------
	runInspect, err := diag.InspectRun(ctx, acmeRunID)
	require.NoError(t, err)
	require.Equal(t, acmeRunID, runInspect.RunID)
	require.Len(t, runInspect.Items, 2)
	require.Equal(t, acmeJobs[0].ID, runInspect.Items[0].JobID)
	require.Equal(t, acmeJobs[1].ID, runInspect.Items[1].JobID)
	require.Less(t, runInspect.Items[0].Position, runInspect.Items[1].Position)
	for _, it := range runInspect.Items {
		require.True(t, it.ETAKnown)
		require.Contains(t, it.WaitReasons, ssqueue.WaitReasonBucketBacklog)
		require.Contains(t, it.WaitReasons, ssqueue.WaitReasonSharedBucketContention)
	}

	// -------------------------------------------------------------------------
	// Flow Step 4: InspectBucket via synthetic QueueItem + non-destructive SampleLimit
	// -------------------------------------------------------------------------
	depthBefore := acmeInspect.Bucket.Depth
	syntheticAcme := makeKeyedQueueItem(acctID, envID, appID, fnID, ulid.Make(), "synthetic", acmeKey)
	bucketInspect, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{
		Item:        &syntheticAcme,
		SampleLimit: 5,
	})
	require.NoError(t, err)
	require.True(t, bucketInspect.Found)
	require.Equal(t, whalePtr, bucketInspect.Bucket.Pointer)
	require.Equal(t, freeBuckets, bucketInspect.Bucket.ConfiguredBuckets)
	require.Equal(t, depthBefore, bucketInspect.Bucket.Depth)
	require.Len(t, bucketInspect.SampleItems, 5)
	require.Contains(t, bucketInspect.Reasons, ssqueue.WaitReasonBucketBacklog)
	require.Contains(t, bucketInspect.Reasons, ssqueue.WaitReasonSharedBucketContention)

	// Confirm sampling was non-destructive.
	afterSample, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &whalePtr})
	require.NoError(t, err)
	require.Equal(t, depthBefore, afterSample.Bucket.Depth)

	// -------------------------------------------------------------------------
	// Flow Step 5: PeekBucket non-destructively with Limit=10
	// -------------------------------------------------------------------------
	peeked, err := diag.PeekBucket(ctx, ssqueue.PeekBucketReq{
		Item:  &syntheticAcme,
		Limit: 10,
	})
	require.NoError(t, err)
	require.Equal(t, whalePtr, peeked.Pointer)
	require.Len(t, peeked.Items, 10)
	// Verify no items were consumed by PeekBucket.
	afterPeekStats, err := shard.ScopeStats(ctx, fnScope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, overview.ScopeStats.ReadyCount+overview.ScopeStats.FutureCount+overview.ScopeStats.ColdCount,
		afterPeekStats.ReadyCount+afterPeekStats.FutureCount+afterPeekStats.ColdCount)

	// -------------------------------------------------------------------------
	// Flow Step 6: Verify clean JSON marshaling on all diagnostic response types
	// -------------------------------------------------------------------------
	for name, val := range map[string]any{
		"QueueOverviewResp": overview,
		"InspectItemResp":   acmeInspect,
		"InspectRunResp":    runInspect,
		"InspectBucketResp": bucketInspect,
		"PeekBucketResp":    peeked,
	} {
		raw, err := json.Marshal(val)
		require.NoError(t, err, "json.Marshal(%s)", name)
		require.NotEmpty(t, raw, "json.Marshal(%s) empty", name)
	}
}

func TestDiagnostics_WaitReasons_PausedParkedFutureRunning(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC))

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	var diag ssqueue.DiagnosticsClient = shard

	acctID, envID, appID := uuid.New(), uuid.New(), uuid.New()
	now := clk.Now()

	// 1. Running (in-progress leased) job -> WaitReasonRunning, Position == 0.
	fnRunning := uuid.New()
	runJob, err := shard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnRunning, ulid.Make(), "job-running", "k-run"),
		now, queue.EnqueueOpts{})
	require.NoError(t, err)
	leaseID, err := shard.Lease(ctx, runJob, 30*time.Second, now)
	require.NoError(t, err)
	require.NotNil(t, leaseID)

	runningResp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: runJob.ID})
	require.NoError(t, err)
	require.True(t, runningResp.InProgress)
	require.Equal(t, "in_progress", runningResp.Location)
	require.Equal(t, int64(0), runningResp.Position)
	require.Equal(t, []ssqueue.WaitReason{ssqueue.WaitReasonRunning}, runningResp.WaitReasons)

	// 2. Future-scheduled job -> WaitReasonScheduledFuture (ScheduledWaitMS > 0).
	fnFuture := uuid.New()
	futureJob, err := shard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnFuture, ulid.Make(), "job-future", "k-fut"),
		now.Add(5*time.Minute), queue.EnqueueOpts{})
	require.NoError(t, err)

	futureResp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: futureJob.ID})
	require.NoError(t, err)
	require.False(t, futureResp.InProgress)
	require.Greater(t, futureResp.ScheduledWaitMS, int64(0))
	require.Contains(t, futureResp.WaitReasons, ssqueue.WaitReasonScheduledFuture)
	require.NotContains(t, futureResp.WaitReasons, ssqueue.WaitReasonStalledNoCompletions)

	// 3. Paused function -> WaitReasonScopePaused.
	fnPaused := uuid.New()
	pausedJob, err := shard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnPaused, ulid.Make(), "job-paused", "k-paused"),
		now, queue.EnqueueOpts{})
	require.NoError(t, err)
	require.NoError(t, shard.PauseFunction(ctx, queue.Scope{
		AccountID:  acctID,
		EnvID:      envID,
		FunctionID: fnPaused,
	}))

	pausedResp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: pausedJob.ID})
	require.NoError(t, err)
	require.True(t, pausedResp.Bucket.Paused)
	require.Contains(t, pausedResp.WaitReasons, ssqueue.WaitReasonScopePaused)
	require.NotContains(t, pausedResp.WaitReasons, ssqueue.WaitReasonStalledNoCompletions)

	pausedBucket, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &pausedResp.Bucket.Pointer})
	require.NoError(t, err)
	require.True(t, pausedBucket.Found)
	require.Contains(t, pausedBucket.Reasons, ssqueue.WaitReasonScopePaused)

	// 4. Parked bucket -> WaitReasonBucketParked.
	fnParked := uuid.New()
	parkedJob, err := shard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnParked, ulid.Make(), "job-parked", "k-parked"),
		now, queue.EnqueueOpts{})
	require.NoError(t, err)
	parkedStored, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(parkedJob.ID)})
	require.NoError(t, err)
	require.NoError(t, shard.Client().ParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer:  parkedStored.Pointer,
		WakeAtMS: now.Add(2 * time.Minute).UnixMilli(),
	}))

	parkedResp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: parkedJob.ID})
	require.NoError(t, err)
	require.True(t, parkedResp.Bucket.Parked)
	require.Contains(t, parkedResp.WaitReasons, ssqueue.WaitReasonBucketParked)
	require.NotContains(t, parkedResp.WaitReasons, ssqueue.WaitReasonStalledNoCompletions)

	parkedBucket, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &parkedStored.Pointer})
	require.NoError(t, err)
	require.True(t, parkedBucket.Found)
	require.Contains(t, parkedBucket.Reasons, ssqueue.WaitReasonBucketParked)

	// 5. Due unpaused/unparked bucket with 0 completions -> WaitReasonStalledNoCompletions.
	fnStalled := uuid.New()
	stalledJob, err := shard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnStalled, ulid.Make(), "job-stalled", "k-stalled"),
		now, queue.EnqueueOpts{})
	require.NoError(t, err)

	stalledResp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: stalledJob.ID})
	require.NoError(t, err)
	require.Contains(t, stalledResp.WaitReasons, ssqueue.WaitReasonStalledNoCompletions)

	// 6. Error / not-found cases.
	_, err = diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: "nonexistent-job"})
	require.ErrorIs(t, err, queue.ErrQueueItemNotFound)

	missingPtr := stqueue.PointerKey{BucketID: 999999, KeyHash: 12345}
	missingBucket, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &missingPtr})
	require.NoError(t, err)
	require.False(t, missingBucket.Found)
}

func TestDiagnostics_OverviewScopeValidationLimitsAndWaitReasons(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC))

	acctID, envID, appID, fnActive, fnEmpty := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
		ssqueue.WithBucketCountFunc(func(_ context.Context, _ stqueue.ScopePath, _ queue.QueueItem) uint32 {
			return 1 // Force all keys into 1 shared bucket to test contention + Share consistency.
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	var diag ssqueue.DiagnosticsClient = shard
	now := clk.Now()

	// Enqueue 4 items across 2 keys on fnActive into the single shared bucket.
	var jobs []queue.QueueItem
	for i := range 3 {
		qi, err := shard.EnqueueItem(ctx,
			makeKeyedQueueItem(acctID, envID, appID, fnActive, ulid.Make(), fmt.Sprintf("whale-p1-%d", i), "k-whale"),
			now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)
		jobs = append(jobs, qi)
	}
	otherQI, err := shard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnActive, ulid.Make(), "other-p1-0", "k-other"),
		now.Add(10*time.Millisecond), queue.EnqueueOpts{})
	require.NoError(t, err)
	jobs = append(jobs, otherQI)

	// 1. Empty L4 scope MUST report RollingUniqueKeys == 0 (never leak global shard count).
	emptyScope := stqueue.ScopePath{L1: acctID, L2: envID, L3: appID, L4: fnEmpty}
	emptyOverview, err := diag.GetQueueOverview(ctx, ssqueue.QueueOverviewReq{
		Scope:      &emptyScope,
		ScopeLevel: stqueue.ScopeLevelL4,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(0), emptyOverview.RollingUniqueKeys, "empty L4 scope must not leak global RollingUniqueKeys")
	require.Nil(t, emptyOverview.GroupCardinality)

	// 2. Invalid ScopeLevel (> ScopeLevelL4 or zero UUID at target level) MUST fail with ErrInvalidArg.
	_, err = diag.GetQueueOverview(ctx, ssqueue.QueueOverviewReq{
		Scope:      &emptyScope,
		ScopeLevel: stqueue.ScopeLevelPointer,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	zeroL4Scope := stqueue.ScopePath{L1: acctID, L2: envID}
	_, err = diag.GetQueueOverview(ctx, ssqueue.QueueOverviewReq{
		Scope:      &zeroL4Scope,
		ScopeLevel: stqueue.ScopeLevelL4,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	// 3. Negative SampleLimit / Limit MUST fail with ErrInvalidArg; > AbsoluteQueuePeekMax is capped cleanly.
	activeStored, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(jobs[0].ID)})
	require.NoError(t, err)
	sharedPtr := activeStored.Pointer

	_, err = diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &sharedPtr, SampleLimit: -1})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)
	_, err = diag.PeekBucket(ctx, ssqueue.PeekBucketReq{Pointer: &sharedPtr, Limit: -5})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	cappedInspect, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{
		Pointer:     &sharedPtr,
		SampleLimit: int(queue.AbsoluteQueuePeekMax) + 500,
	})
	require.NoError(t, err)
	require.Len(t, cappedInspect.SampleItems, 4)

	cappedPeek, err := diag.PeekBucket(ctx, ssqueue.PeekBucketReq{
		Pointer: &sharedPtr,
		Limit:   int(queue.AbsoluteQueuePeekMax) + 500,
	})
	require.NoError(t, err)
	require.Len(t, cappedPeek.Items, 4)

	// 4. Share MUST be <= 1.0 and consistent between GetQueueOverview and InspectBucket.
	activeScope := stqueue.ScopePath{L1: acctID, L2: envID, L3: appID, L4: fnActive}
	ov, err := diag.GetQueueOverview(ctx, ssqueue.QueueOverviewReq{Scope: &activeScope})
	require.NoError(t, err)
	require.Len(t, ov.TopBucketsByDepth, 1)
	require.NotEmpty(t, ov.TopBucketsByDepth[0].TopKeys)
	require.NotEmpty(t, cappedInspect.Bucket.TopKeys)
	require.InDelta(t, ov.TopBucketsByDepth[0].TopKeys[0].Share, cappedInspect.Bucket.TopKeys[0].Share, 1e-9,
		"Share must be identical between GetQueueOverview and InspectBucket")
	for _, tk := range cappedInspect.Bucket.TopKeys {
		require.GreaterOrEqual(t, tk.Share, 0.0)
		require.LessOrEqual(t, tk.Share, 1.0)
	}

	// 5. WaitReasonSharedBucketContention MUST NOT fire for head-of-queue (Position == 0) item,
	//    while it DOES fire for queued item behind others (Position > 0).
	headInsp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: jobs[0].ID})
	require.NoError(t, err)
	require.Equal(t, int64(0), headInsp.Position)
	require.NotContains(t, headInsp.WaitReasons, ssqueue.WaitReasonSharedBucketContention,
		"head-of-queue item (Position==0) must not be flagged for shared bucket contention")

	tailInsp, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: otherQI.ID})
	require.NoError(t, err)
	require.Greater(t, tailInsp.Position, int64(0))
	require.Contains(t, tailInsp.WaitReasons, ssqueue.WaitReasonSharedBucketContention)

	// 6. WaitReasonStalledNoCompletions MUST NOT fire when InProgCount > 0.
	lid, err := shard.Lease(ctx, jobs[0], 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, lid)

	runningBucket, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &sharedPtr})
	require.NoError(t, err)
	require.Equal(t, int64(1), runningBucket.Bucket.InProgCount)
	require.NotContains(t, runningBucket.Reasons, ssqueue.WaitReasonStalledNoCompletions,
		"bucket with active in-progress work must not be flagged as stalled")

	behindRunning, err := diag.InspectItem(ctx, ssqueue.InspectItemReq{JobID: jobs[1].ID})
	require.NoError(t, err)
	require.NotContains(t, behindRunning.WaitReasons, ssqueue.WaitReasonStalledNoCompletions)

	// Dequeue the leased item so InProgCount drops back to 0.
	jobs[0].LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, jobs[0]))

	// 7. Expired park deadline MUST NOT report WaitReasonBucketParked.
	parkWake := clk.Now().Add(30 * time.Second).UnixMilli()
	require.NoError(t, shard.Client().ParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer:  sharedPtr,
		WakeAtMS: parkWake,
	}))
	parkedNow, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &sharedPtr, NowMS: clk.NowMS()})
	require.NoError(t, err)
	require.Contains(t, parkedNow.Reasons, ssqueue.WaitReasonBucketParked)

	parkedExpired, err := diag.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &sharedPtr, NowMS: parkWake + 1000})
	require.NoError(t, err)
	require.NotContains(t, parkedExpired.Reasons, ssqueue.WaitReasonBucketParked,
		"expired park deadline must not report WaitReasonBucketParked")

	// 8. Cold-Wheel-only pointer with far-future items MUST NOT report WaitReasonStalledNoCompletions.
	coldDir := t.TempDir()
	coldShard, err := ssqueue.NewEmbedded(coldDir,
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = coldShard.Close() }()

	fnCold := uuid.New()
	farFuture := clk.Now().Add(2 * time.Hour)
	coldQI, err := coldShard.EnqueueItem(ctx,
		makeKeyedQueueItem(acctID, envID, appID, fnCold, ulid.Make(), "cold-wheel-diag-1", "k-cold"),
		farFuture, queue.EnqueueOpts{})
	require.NoError(t, err)
	coldStored, err := coldShard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ssqueue.ItemIDHash(coldQI.ID)})
	require.NoError(t, err)

	coldBucket, err := coldShard.InspectBucket(ctx, ssqueue.InspectBucketReq{Pointer: &coldStored.Pointer, NowMS: clk.NowMS()})
	require.NoError(t, err)
	require.True(t, coldBucket.Found)
	require.NotContains(t, coldBucket.Reasons, ssqueue.WaitReasonStalledNoCompletions,
		"far-future Cold-Wheel-only bucket must not be flagged as stalled")
}
