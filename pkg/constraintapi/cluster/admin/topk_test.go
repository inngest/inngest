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

func TestDebugTopKMessagesRoundTrip(t *testing.T) {
	shard0 := 0
	acct := uuid.New()
	fn := uuid.New()
	env := uuid.New()

	msgs := []cluster.Message{
		admin.DebugTopKRequest{
			TopN: 25,
		},
		admin.DebugTopKRequest{
			TopN:      10,
			Shard:     &shard0,
			AccountID: acct.String(),
		},
		admin.DebugTopKReply{
			Node:   "n0",
			Shards: 1,
			Snapshot: memory.TopKSnapshot{
				WindowSeconds:     120.5,
				RollingUniqueKeys: 42,
				LiveSets:          7,
				LiveSemaphores:    9,
				LiveGCRA:          3,
				LiveLeases:        5,
				KeysPerFunctionBins: [16]int64{
					0: 2,
					2: 1,
				},
				MaxFunctionKeys: 4,
				TopAccountsByReqs: []memory.AccountTrafficEntry{{
					AccountID:     acct,
					EstReqs:       128,
					EstLimited:    16,
					EstRPS:        1.5,
					EstLimitedRPS: 0.2,
				}},
				TopFunctionsByReqs: []memory.FunctionTrafficEntry{{
					AccountID:     acct,
					EnvID:         env,
					FunctionID:    fn,
					EstReqs:       128,
					EstLimited:    16,
					EstRPS:        1.5,
					EstLimitedRPS: 0.2,
				}},
				TopHotKeys: []memory.HotKeyEntry{{
					AccountID:     acct,
					FunctionID:    fn,
					Kind:          constraintapi.ConstraintKindConcurrency,
					KeyHash:       "kh-1",
					EstReqs:       128,
					EstLimited:    16,
					EstRPS:        1.5,
					EstLimitedRPS: 0.2,
				}},
				TopAccountsBySets: []memory.AccountSetsEntry{{
					AccountID:  acct,
					ActiveSets: 7,
				}},
				TopFunctionsBySets: []memory.FunctionSetsEntry{{
					AccountID:  acct,
					EnvID:      env,
					FunctionID: fn,
					ActiveSets: 4,
				}},
			},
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

func makeClusterAcquireReq(acct, env, fn, app uuid.UUID, keyHash string, limit int, idem string) *constraintapi.CapacityAcquireRequest {
	exprHash := "expr-1"
	return &constraintapi.CapacityAcquireRequest{
		AccountID:      acct,
		EnvID:          env,
		FunctionID:     fn,
		AppID:          app,
		IdempotencyKey: idem,
		Constraints: []constraintapi.ConstraintItem{{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:              enums.ConcurrencyModeStep,
				Scope:             enums.ConcurrencyScopeFn,
				KeyExpressionHash: exprHash,
				EvaluatedKeyHash:  keyHash,
			},
		}},
		Amount: 1,
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			Concurrency: constraintapi.ConcurrencyConfig{
				CustomConcurrencyKeys: []constraintapi.CustomConcurrencyLimit{{
					Mode:              enums.ConcurrencyModeStep,
					Scope:             enums.ConcurrencyScopeFn,
					Limit:             limit,
					KeyExpressionHash: exprHash,
				}},
			},
		},
		LeaseIdempotencyKeys: []string{idem + "-lease"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          time.Now(),
		Duration:             30 * time.Second,
		MaximumLifetime:      time.Hour,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	}
}

// TestClusterTopKEndToEnd runs Acquire and Check traffic across accounts mapped
// to distinct shards on a 3-node cluster and verifies cluster-wide, per-account,
// per-shard, single-node, and partial-failure TopK queries.
func TestClusterTopKEndToEnd(t *testing.T) {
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
	fns := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}

	// Shard 0: acct0, fn0 -> 1 distinct key (bin 0), heavy limited traffic (limit=1, 1-in-8 sampled).
	for i := 0; i < 120; i++ {
		_, ierr := cClient.Acquire(ctx, makeClusterAcquireReq(acctsByShard[0], envID, fns[0], appID, "hot-s0", 1, fmt.Sprintf("s0-%d", i)))
		require.NoError(t, ierr)
	}
	// Shard 1: acct1, fn1 -> 3 distinct keys (bin 2 "3-4"), mix of Acquire + Check.
	for i := 0; i < 120; i++ {
		k := fmt.Sprintf("key-s1-%d", i%3)
		_, ierr := cClient.Acquire(ctx, makeClusterAcquireReq(acctsByShard[1], envID, fns[1], appID, k, 1, fmt.Sprintf("s1-%d", i)))
		require.NoError(t, ierr)
	}
	_, _, ierr := cClient.Check(ctx, &constraintapi.CapacityCheckRequest{
		AccountID:  acctsByShard[1],
		EnvID:      envID,
		FunctionID: fns[1],
		Configuration: constraintapi.ConstraintConfig{
			FunctionVersion: 1,
			Concurrency: constraintapi.ConcurrencyConfig{
				CustomConcurrencyKeys: []constraintapi.CustomConcurrencyLimit{{
					Mode:              enums.ConcurrencyModeStep,
					Scope:             enums.ConcurrencyScopeFn,
					Limit:             1,
					KeyExpressionHash: "expr-1",
				}},
			},
		},
		Constraints: []constraintapi.ConstraintItem{{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:              enums.ConcurrencyModeStep,
				Scope:             enums.ConcurrencyScopeFn,
				KeyExpressionHash: "expr-1",
				EvaluatedKeyHash:  "key-s1-0",
			},
		}},
	})
	require.NoError(t, ierr)

	// Shard 2: acct2, fn2 -> 5 distinct keys (bin 3 "5-8").
	for i := 0; i < 120; i++ {
		k := fmt.Sprintf("key-s2-%d", i%5)
		_, ierr := cClient.Acquire(ctx, makeClusterAcquireReq(acctsByShard[2], envID, fns[2], appID, k, 1, fmt.Sprintf("s2-%d", i)))
		require.NoError(t, ierr)
	}

	adminCl := admin.NewClient(net.Transport("admin"), []string{"n0", "n1", "n2"})

	// 1. Cluster-wide TopK fan-out.
	res, err := adminCl.TopK(ctx, admin.TopKOptions{TopN: 10})
	require.NoError(t, err)
	require.Equal(t, 3, res.Nodes)
	require.Equal(t, 3, res.Shards)
	require.Empty(t, res.NodeErrors)
	require.Equal(t, int64(10), res.Snapshot.LiveSets) // 1 + (3 acquire + 1 check) + 5
	require.Equal(t, int64(5), res.Snapshot.MaxFunctionKeys)
	require.Equal(t, int64(1), res.Snapshot.KeysPerFunctionBins[0]) // fn0: 1 set
	require.Equal(t, int64(1), res.Snapshot.KeysPerFunctionBins[2]) // fn1: 4 sets (bin "3-4")
	require.Equal(t, int64(1), res.Snapshot.KeysPerFunctionBins[3]) // fn2: 5 sets (bin "5-8")
	require.GreaterOrEqual(t, res.Snapshot.RollingUniqueKeys, uint64(8))
	require.Len(t, res.Snapshot.TopAccountsBySets, 3)
	require.Equal(t, acctsByShard[2], res.Snapshot.TopAccountsBySets[0].AccountID)
	require.Equal(t, int64(5), res.Snapshot.TopAccountsBySets[0].ActiveSets)
	require.NotEmpty(t, res.Snapshot.TopAccountsByReqs)
	require.NotEmpty(t, res.Snapshot.TopFunctionsByReqs)
	require.NotEmpty(t, res.Snapshot.TopHotKeys)

	// Verify clean JSON serialization of TopKResult.
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	var decoded admin.TopKResult
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, res, decoded)

	// 2. Per-account TopK (routes directly to that account's primary shard).
	acctRes, err := adminCl.TopK(ctx, admin.TopKOptions{
		TopN:      10,
		AccountID: acctsByShard[1],
	})
	require.NoError(t, err)
	require.Equal(t, 1, acctRes.Nodes)
	require.Equal(t, 1, acctRes.Shards)
	require.Equal(t, int64(4), acctRes.Snapshot.LiveSets) // 3 acquire + 1 check (AppID=uuid.Nil)
	require.Len(t, acctRes.Snapshot.TopAccountsBySets, 1)
	require.Equal(t, acctsByShard[1], acctRes.Snapshot.TopAccountsBySets[0].AccountID)
	for _, e := range acctRes.Snapshot.TopAccountsByReqs {
		require.Equal(t, acctsByShard[1], e.AccountID)
	}

	// 3. Per-shard TopK (shard 0 specifically — verifies Shard *int handles 0).
	shard0 := 0
	sh0Res, err := adminCl.TopK(ctx, admin.TopKOptions{
		TopN:  10,
		Shard: &shard0,
	})
	require.NoError(t, err)
	require.Equal(t, 1, sh0Res.Nodes)
	require.Equal(t, 1, sh0Res.Shards)
	require.Equal(t, int64(1), sh0Res.Snapshot.LiveSets)
	require.Equal(t, acctsByShard[0], sh0Res.Snapshot.TopAccountsBySets[0].AccountID)

	// 4. Single-node TopK.
	singleCl := admin.NewClient(net.Transport("admin"), []string{"n0"})
	singleRes, err := singleCl.TopK(ctx, admin.TopKOptions{
		TopN:       10,
		SingleNode: true,
	})
	require.NoError(t, err)
	require.Equal(t, 1, singleRes.Nodes)
	require.Equal(t, 1, singleRes.Shards)

	// 5. Partial node failure records NodeErrors and still merges healthy nodes.
	procs[2].stop()
	net.Kill("n2")
	partialRes, err := adminCl.TopK(ctx, admin.TopKOptions{TopN: 10})
	require.NoError(t, err)
	require.Equal(t, 2, partialRes.Nodes)
	require.Contains(t, partialRes.NodeErrors, "n2")
	require.Greater(t, partialRes.Snapshot.LiveSets, int64(0))
}

func TestRenderTopK(t *testing.T) {
	acct := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	env := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	fn := uuid.MustParse("33333333-3333-3333-3333-333333333333")

	res := admin.TopKResult{
		Nodes:      3,
		Shards:     256,
		NodeErrors: map[string]string{"n3": "connection refused"},
		Snapshot: memory.TopKSnapshot{
			WindowSeconds:     300.0,
			RollingUniqueKeys: 1234,
			LiveSets:          45,
			LiveSemaphores:    67,
			LiveGCRA:          12,
			LiveLeases:        89,
			MaxFunctionKeys:   10,
			KeysPerFunctionBins: [16]int64{
				0: 5,
				4: 1,
			},
			TopAccountsByReqs: []memory.AccountTrafficEntry{{
				AccountID:     acct,
				EstReqs:       640,
				EstLimited:    64,
				EstRPS:        2.1,
				EstLimitedRPS: 0.2,
			}},
			TopFunctionsByReqs: []memory.FunctionTrafficEntry{{
				AccountID:     acct,
				EnvID:         env,
				FunctionID:    fn,
				EstReqs:       640,
				EstLimited:    64,
				EstRPS:        2.1,
				EstLimitedRPS: 0.2,
			}},
			TopHotKeys: []memory.HotKeyEntry{{
				AccountID:     acct,
				FunctionID:    fn,
				Kind:          constraintapi.ConstraintKindConcurrency,
				KeyHash:       "abc123",
				EstReqs:       640,
				EstLimited:    64,
				EstRPS:        2.1,
				EstLimitedRPS: 0.2,
			}},
			TopAccountsBySets: []memory.AccountSetsEntry{{
				AccountID:    acct,
				ActiveSets:   10,
				ActiveLeases: 42,
			}},
			TopFunctionsBySets: []memory.FunctionSetsEntry{{
				AccountID:    acct,
				EnvID:        env,
				FunctionID:   fn,
				ActiveSets:   10,
				ActiveLeases: 42,
			}},
			TopAccountsByLeases: []memory.AccountSetsEntry{{
				AccountID:    acct,
				ActiveSets:   10,
				ActiveLeases: 42,
			}},
			TopFunctionsByLeases: []memory.FunctionSetsEntry{{
				AccountID:    acct,
				EnvID:        env,
				FunctionID:   fn,
				ActiveSets:   10,
				ActiveLeases: 42,
			}},
		},
	}

	var textOut bytes.Buffer
	require.NoError(t, admin.RenderTopK(&textOut, res, false))
	s := textOut.String()
	require.Contains(t, s, "nodes:                3\n")
	require.Contains(t, s, "shards:               256\n")
	require.Contains(t, s, "rolling unique keys:  1234\n")
	require.Contains(t, s, "live sets:            45\n")
	require.Contains(t, s, "max keys/function:    10\n")
	require.Contains(t, s, "n3: connection refused\n")
	require.Contains(t, s, "KEYS/FUNCTION")
	require.Contains(t, s, "9-16")
	require.Contains(t, s, "top accounts (by reqs):")
	require.Contains(t, s, "top functions (by reqs):")
	require.Contains(t, s, "top hot keys:")
	require.Contains(t, s, "abc123")
	require.Contains(t, s, "top accounts (by active sets):")
	require.Contains(t, s, "top functions (by active sets):")
	require.Contains(t, s, "ACTIVE LEASES")
	require.Contains(t, s, "top accounts (by active leases):")
	require.Contains(t, s, "top functions (by active leases):")

	var jsonOut bytes.Buffer
	require.NoError(t, admin.RenderTopK(&jsonOut, res, true))
	var got admin.TopKResult
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &got))
	require.Equal(t, res, got)
}
