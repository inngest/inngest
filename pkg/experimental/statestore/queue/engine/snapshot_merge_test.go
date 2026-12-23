package engine

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestMergeTopKAndClientDeathSnapshots(t *testing.T) {
	var ptr queue.PointerKey
	ptr.Scope.L1[0] = 1
	ptr.Scope.L4[0] = 2
	ptr.KeyHash = 10

	merged := MergeTopKSnapshots(
		queue.TopKSnapshot{
			WindowSeconds: 10,
			BacklogSize:   5,
			InProgCount:   2,
			TopBucketsByBurndown: []queue.BucketRankingEntry{{
				Pointer:       ptr,
				Depth:         5,
				BurndownKnown: false,
			}},
			Latency: []queue.ScopeLatency{{
				Scope:               ptr.Scope,
				Level:               queue.ScopeLevelL4,
				OldestEligibleAgeMS: 100,
			}},
		},
		queue.TopKSnapshot{
			WindowSeconds:  10,
			BacklogSize:    7,
			InProgCount:    1,
			LatencyPartial: true,
			TopBucketsByBurndown: []queue.BucketRankingEntry{{
				Pointer:        ptr,
				Depth:          7,
				CompletionRate: 3,
				BurndownKnown:  true,
				BurndownSource: "bucket",
			}},
			Latency: []queue.ScopeLatency{{
				Scope:               ptr.Scope,
				Level:               queue.ScopeLevelL4,
				OldestEligibleAgeMS: 250,
			}},
		},
	)
	require.Equal(t, int64(12), merged.BacklogSize)
	require.Equal(t, int64(3), merged.InProgCount)
	require.Equal(t, int64(15), merged.TotalWIP)
	require.True(t, merged.LatencyPartial)
	require.Len(t, merged.Latency, 1)
	require.Equal(t, int64(250), merged.Latency[0].OldestEligibleAgeMS)
	require.Len(t, merged.TopBucketsByBurndown, 1)
	require.True(t, merged.TopBucketsByBurndown[0].BurndownKnown)
	require.InDelta(t, 4.0, merged.TopBucketsByBurndown[0].EstBurndownSec, 1e-6)

	deaths := MergeClientDeathSnapshots(
		queue.ClientDeathSnapshot{
			Clients: []queue.ClientDeathEntry{{ClientID: "w1", ConfirmedDeaths: 2, LastDeathAtMS: 100}},
		},
		queue.ClientDeathSnapshot{
			Clients: []queue.ClientDeathEntry{
				{ClientID: "w1", ConfirmedDeaths: 3, StaleTokenRejects: 1, LastDeathAtMS: 200},
				{ClientID: "w2", ConfirmedDeaths: 1, LastDeathAtMS: 150},
			},
		},
	)
	require.Len(t, deaths.Clients, 2)
	require.Equal(t, "w1", deaths.Clients[0].ClientID)
	require.Equal(t, uint64(5), deaths.Clients[0].ConfirmedDeaths)
	require.Equal(t, int64(200), deaths.Clients[0].LastDeathAtMS)
}
