package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestDebugInspectAndShardsMessagesRoundTrip(t *testing.T) {
	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()

	msgs := []cluster.Message{
		admin.DebugAccountRequest{
			AccountID:  acct.String(),
			FunctionID: fn.String(),
			Limit:      50,
		},
		admin.DebugAccountReply{
			Node:  "n0",
			Shard: 2,
			Snapshot: memory.AccountInspectSnapshot{
				NowMS:         1700000000000,
				AccountID:     acct,
				FunctionID:    fn,
				ActiveSets:    2,
				ActiveLeases:  5,
				TotalCounters: 1,
				Counters: []memory.CounterInspectEntry{{
					CellKey:      "00112233445566778899aabbccddeeff",
					Scope:        "fn",
					EnvID:        env,
					FunctionID:   fn,
					Kind:         constraintapi.ConstraintKindConcurrency,
					KeyHash:      "kh-1",
					Usage:        5,
					Capacity:     5,
					Available:    0,
					ActiveLeases: 5,
					Exhausted:    true,
				}},
			},
		},
		admin.DebugShardsRequest{},
		admin.DebugShardsReply{
			Node: "n1",
			Shards: []cluster.ShardSummary{{
				Shard:             1,
				Node:              "n1",
				Open:              true,
				Term:              3,
				Epoch:             2,
				InSync:            3,
				Replicas:          3,
				WindowSeconds:     60.0,
				EstRPS:            123.4,
				EstLimitedRPS:     12.5,
				RollingUniqueKeys: 45,
				LiveLeases:        9,
				LiveSets:          4,
				LiveSemaphores:    6,
				LiveGCRA:          2,
				TailBytes:         4096,
				TailRecords:       18,
				Pending:           1,
				MaxLag:            2,
			}},
		},
	}

	for _, m := range msgs {
		b, err := cluster.EncodeMessage(nil, m)
		require.NoError(t, err)
		got, err := cluster.DecodeMessage(b)
		require.NoError(t, err)
		require.Equal(t, m, got)
	}
}

func TestClusterInspectAccountEndToEnd(t *testing.T) {
	net, co, _ := startMemCluster(t)
	tbl, _ := co.Node("n0").Table()
	require.Len(t, tbl.Shards, 3)

	acctID := uuid.New()
	targetShard := tbl.ShardOf(acctID)
	primaryNode := tbl.Shards[targetShard].Primary
	require.NotEmpty(t, primaryNode)

	// Pick a seed that is NOT the primary of targetShard to prove 1-RPC routing via Table.
	nonPrimarySeed := ""
	for _, name := range []string{"n0", "n1", "n2"} {
		if name != primaryNode {
			nonPrimarySeed = name
			break
		}
	}
	require.NotEmpty(t, nonPrimarySeed)

	cClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport: net.Transport("client"),
		Seeds:     []string{"n0", "n1", "n2"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cClient.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	envID := uuid.New()
	appID := uuid.New()
	fn1 := uuid.New()
	fn2 := uuid.New()

	// Set up a manual semaphore on acctID.
	_, err = cClient.SetCapacity(ctx, acctID, "app:worker", "sem-cap-1", 4)
	require.NoError(t, err)

	// fn1 acquires 2 leases across account concurrency, fn concurrency, manual semaphore, and throttle.
	semItem := constraintapi.SemaphoreConstraint{ID: "app:worker", Weight: 1, Release: constraintapi.SemaphoreReleaseManual}
	resp1, ierr := cClient.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID:      acctID,
		EnvID:          envID,
		FunctionID:     fn1,
		AppID:          appID,
		IdempotencyKey: "insp-fn1",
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
			{Kind: constraintapi.ConstraintKindSemaphore, Semaphore: &semItem},
			{
				Kind: constraintapi.ConstraintKindThrottle,
				Throttle: &constraintapi.ThrottleConstraint{
					Scope:             enums.ThrottleScopeFn,
					KeyExpressionHash: "th-e",
					EvaluatedKeyHash:  "th-k",
				},
			},
		},
		Amount: 2,
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			Concurrency: constraintapi.ConcurrencyConfig{
				AccountConcurrency:  3,
				FunctionConcurrency: 2,
			},
			Semaphores: []constraintapi.Semaphore{{ID: "app:worker", Weight: 1, Release: constraintapi.SemaphoreReleaseManual}},
			Throttle: []constraintapi.ThrottleConfig{{
				Scope:             enums.ThrottleScopeFn,
				Limit:             2,
				Burst:             0,
				Period:            60,
				KeyExpressionHash: "th-e",
			}},
		},
		LeaseIdempotencyKeys: []string{"insp-fn1-l1", "insp-fn1-l2"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          time.Now(),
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

	// fn2 acquires 1 lease sharing account concurrency.
	_, ierr = cClient.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID:      acctID,
		EnvID:          envID,
		FunctionID:     fn2,
		AppID:          appID,
		IdempotencyKey: "insp-fn2",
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
				AccountConcurrency:  3,
				FunctionConcurrency: 5,
			},
		},
		LeaseIdempotencyKeys: []string{"insp-fn2-l1"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          time.Now(),
		Duration:             30 * time.Second,
		MaximumLifetime:      time.Hour,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	require.NoError(t, ierr)

	// Point admin client ONLY at a non-primary seed; InspectAccount must route to primaryNode.
	adminCl := admin.NewClient(net.Transport("admin"), []string{nonPrimarySeed})
	res, err := adminCl.InspectAccount(ctx, admin.AccountInspectOptions{
		AccountID: acctID,
	})
	require.NoError(t, err)
	require.Equal(t, primaryNode, res.Node)
	require.Equal(t, targetShard, res.Shard)
	require.Equal(t, acctID, res.Snapshot.AccountID)
	require.Equal(t, int64(2), res.Snapshot.ActiveSets)
	require.Equal(t, int64(3), res.Snapshot.ActiveLeases)
	require.Equal(t, 5, res.Snapshot.TotalCounters) // acct conc + fn1 conc + fn2 conc + sem + throttle
	require.False(t, res.Snapshot.Truncated)

	// Function filter narrows to fn1 only (4 counters, 2 active leases).
	fnRes, err := adminCl.InspectAccount(ctx, admin.AccountInspectOptions{
		AccountID:  acctID,
		FunctionID: fn1,
	})
	require.NoError(t, err)
	require.Equal(t, fn1, fnRes.Snapshot.FunctionID)
	require.Equal(t, int64(1), fnRes.Snapshot.ActiveSets)
	require.Equal(t, int64(2), fnRes.Snapshot.ActiveLeases)
	require.Equal(t, 4, fnRes.Snapshot.TotalCounters)

	// SingleNode to non-primary must fail (not primary of targetShard).
	_, err = adminCl.InspectAccount(ctx, admin.AccountInspectOptions{
		AccountID:  acctID,
		SingleNode: true,
	})
	require.Error(t, err)

	// Render text & JSON round-trip.
	var textOut bytes.Buffer
	require.NoError(t, admin.RenderAccountInspect(&textOut, res, false))
	s := textOut.String()
	require.Contains(t, s, fmt.Sprintf("node:           %s\n", primaryNode))
	require.Contains(t, s, fmt.Sprintf("shard:          %d\n", targetShard))
	require.Contains(t, s, "active leases:  3\n")
	require.Contains(t, s, "app:worker")
	require.Contains(t, s, "mode=manual")
	require.Contains(t, s, "th-k")

	var jsonOut bytes.Buffer
	require.NoError(t, admin.RenderAccountInspect(&jsonOut, res, true))
	var decoded admin.AccountInspectResult
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &decoded))
	require.Equal(t, res, decoded)
}

func TestClusterShardsEndToEnd(t *testing.T) {
	net, co, procs := startMemCluster(t)
	tbl, _ := co.Node("n0").Table()
	require.Len(t, tbl.Shards, 3)

	// Find 3 accounts that hash to shards 0, 1, and 2 respectively.
	acctsByShard := make([]uuid.UUID, 3)
	found := 0
	for found < 3 {
		id := uuid.New()
		sh := tbl.ShardOf(id)
		if acctsByShard[sh] == uuid.Nil {
			acctsByShard[sh] = id
			found++
		}
	}

	cClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport: net.Transport("client"),
		Seeds:     []string{"n0", "n1", "n2"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cClient.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()

	envID := uuid.New()
	appID := uuid.New()

	// Shard 0: 1 set, 8 active leases (highest leases).
	fn0 := uuid.New()
	for i := 0; i < 8; i++ {
		_, ierr := cClient.Acquire(ctx, makeClusterAcquireReq(acctsByShard[0], envID, fn0, appID, "s0-whale", 20, fmt.Sprintf("sh0-%d", i)))
		require.NoError(t, ierr)
	}

	// Shard 1: 6 distinct sets, 1 lease each = 6 leases (highest sets).
	fn1 := uuid.New()
	for i := 0; i < 6; i++ {
		_, ierr := cClient.Acquire(ctx, makeClusterAcquireReq(acctsByShard[1], envID, fn1, appID, fmt.Sprintf("s1-k-%d", i), 5, fmt.Sprintf("sh1-%d", i)))
		require.NoError(t, ierr)
	}

	// Shard 2: 2 sets, 2 leases, heavy limited RPS traffic (limit=1, 1-in-8 sampled).
	fn2 := uuid.New()
	for i := 0; i < 160; i++ {
		_, ierr := cClient.Acquire(ctx, makeClusterAcquireReq(acctsByShard[2], envID, fn2, appID, fmt.Sprintf("s2-hot-%d", i%2), 1, fmt.Sprintf("sh2-%d", i)))
		require.NoError(t, ierr)
	}

	adminCl := admin.NewClient(net.Transport("admin"), []string{"n0", "n1", "n2"})

	// Invalid sort rejected cleanly.
	_, err = adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "bogus"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid sort")

	// Sort by leases: shard 0 (8) > shard 1 (6) > shard 2 (2).
	byLeases, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "leases"})
	require.NoError(t, err)
	require.Equal(t, 3, byLeases.Nodes)
	require.Equal(t, 3, byLeases.TotalShards)
	require.Equal(t, "leases", byLeases.SortBy)
	require.Len(t, byLeases.Shards, 3)
	require.Equal(t, 0, byLeases.Shards[0].Shard)
	require.Equal(t, int64(8), byLeases.Shards[0].LiveLeases)
	require.Equal(t, 1, byLeases.Shards[1].Shard)
	require.Equal(t, int64(6), byLeases.Shards[1].LiveLeases)
	require.Equal(t, 2, byLeases.Shards[2].Shard)
	require.Equal(t, int64(2), byLeases.Shards[2].LiveLeases)

	// Sort by sets: shard 1 (6) > shard 2 (2) > shard 0 (1).
	bySets, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "sets", TopN: 2})
	require.NoError(t, err)
	require.Equal(t, 3, bySets.TotalShards)
	require.Len(t, bySets.Shards, 2)
	require.Equal(t, 1, bySets.Shards[0].Shard)
	require.Equal(t, int64(6), bySets.Shards[0].LiveSets)
	require.Equal(t, 2, bySets.Shards[1].Shard)
	require.Equal(t, int64(2), bySets.Shards[1].LiveSets)

	// Sort by rps & limited_rps: shard 2 tops both.
	byRPS, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "rps"})
	require.NoError(t, err)
	require.Equal(t, 2, byRPS.Shards[0].Shard)
	require.Greater(t, byRPS.Shards[0].EstRPS, 0.0)

	byLimRPS, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "limited_rps"})
	require.NoError(t, err)
	require.Equal(t, 2, byLimRPS.Shards[0].Shard)
	require.Greater(t, byLimRPS.Shards[0].EstLimitedRPS, 0.0)

	// Sort by tail, pending, lag all succeed and populate fields.
	byTail, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "tail"})
	require.NoError(t, err)
	require.Len(t, byTail.Shards, 3)
	require.Greater(t, byTail.Shards[0].TailBytes, 0)
	require.Greater(t, byTail.Shards[0].TailRecords, 0)

	byLag, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "lag"})
	require.NoError(t, err)
	require.Len(t, byLag.Shards, 3)

	// Render text & JSON round-trip.
	var textOut bytes.Buffer
	require.NoError(t, admin.RenderShards(&textOut, byLeases, false))
	s := textOut.String()
	require.Contains(t, s, "nodes:   3\n")
	require.Contains(t, s, "shards:  3\n")
	require.Contains(t, s, "sort:    leases\n")
	require.Contains(t, s, "SHARD")
	require.Contains(t, s, "TAIL BYTES")
	require.Contains(t, s, "MAX LAG")

	var jsonOut bytes.Buffer
	require.NoError(t, admin.RenderShards(&jsonOut, byLeases, true))
	var decoded admin.ShardsResult
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &decoded))
	require.Equal(t, byLeases, decoded)

	// Partial node failure records NodeErrors and returns remaining shards.
	procs[2].stop()
	net.Kill("n2")
	partial, err := adminCl.Shards(ctx, admin.ShardsOptions{SortBy: "leases"})
	require.NoError(t, err)
	require.Equal(t, 2, partial.Nodes)
	require.Contains(t, partial.NodeErrors, "n2")
	require.NotEmpty(t, partial.Shards)
}
