package cluster

import (
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestStartupReclaimWaitsForRegisteredBoot(t *testing.T) {
	for _, k := range []int{1, 4} {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1700000000, 0))
			fs := sim.NewSimFS(sim.NewRand(925))
			cfg := NodeConfig{NodeID: "n3", BootID: "current", Clock: clk, WALFS: fs, WALStripes: k, WALSegmentBytes: 32 << 10, DisableLZ4WAL: true, KeyTTL: time.Hour}
			n, err := NewNode(cfg)
			require.NoError(t, err)
			const sid = 3
			require.NoError(t, n.walLayout.Bind(sid))
			for range 18 {
				_, err = n.shardWAL(sid).Append(wal.Record{Type: wal.RecSaveStep, ShardID: sid, Term: 1, Payload: make([]byte, 8192)})
				require.NoError(t, err)
			}
			require.NoError(t, n.Close())

			// the first table predates the join.  the second still names the
			// previous process.  neither can authorize removal of local WAL files.
			coord := NewMemCoordinator(clk)
			defer coord.Close()
			cfg.Coordinator = coord
			n, err = NewNode(cfg)
			require.NoError(t, err)
			defer n.Close()
			w := n.shardWAL(sid)
			require.Equal(t, uint64(1), w.ShardMinRetainedLSN(sid))
			for i, tc := range []struct {
				boot     string
				assigned bool
				removed  bool
			}{
				{},
				{boot: "previous", assigned: true},
				{boot: "previous"},
				{boot: "current", removed: true},
				{boot: "current"},
			} {
				tbl := &Table{Version: uint64(i + 1), RF: 1, Nodes: map[string]NodeRow{}, Shards: map[uint32]ShardRow{sid: {ShardID: sid, Replicas: []string{"other"}}}}
				if tc.boot != "" {
					tbl.Nodes["n3"] = NodeRow{ID: "n3", BootID: tc.boot, Removed: tc.removed}
				}
				if tc.assigned {
					tbl.Shards[sid] = ShardRow{ShardID: sid, Replicas: []string{"n3"}}
				}
				require.NoError(t, n.ReconcileTable(t.Context(), tbl))
				require.Nil(t, n.Replica(sid))
				count, err := n.ReclaimSharedWAL()
				require.NoError(t, err)
				if tc.boot == "current" && !tc.removed {
					require.True(t, w.IsShardForgotten(sid))
					require.Positive(t, count)
				} else {
					require.False(t, w.IsShardForgotten(sid))
					require.Zero(t, count)
					require.Equal(t, uint64(1), w.ShardMinRetainedLSN(sid))
					require.Zero(t, n.reconciledVersion.Load())
				}
			}
		})
	}
}
