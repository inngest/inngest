package cluster

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// under steady writes a follower report that arrived before the primary report
// is below the commit point of the primary.  the periodic controller loops
// must not refuse the target for that lag, or slow primary transfers,
// rebalance and moves skip each tick.  a newer report that lags and a report
// of an empty WAL must still refuse the target.
func TestTransferTargetDurableLagUsesReportOrder(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_768_900_000, 0))
	tbl, err := NewTable().Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{
				ID:     "n1",
				Addr:   "n1:9000",
				AZ:     "az-a",
				BootID: "b1",
			},
			{
				ID:     "n2",
				Addr:   "n2:9000",
				AZ:     "az-b",
				BootID: "b2",
			},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	row, _ := tbl.Shard(sid)
	tbl, err = tbl.Apply(Command{
		Type:           CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		Term:           row.Term,
	})
	require.NoError(t, err)
	row, _ = tbl.Shard(sid)
	var target string
	for _, id := range row.InSync {
		if id != row.Primary {
			target = id
		}
	}
	require.NotEmpty(t, target)

	const committed = 100
	deadAfter := tbl.LeaseTTL()
	report := func(id string, receivedMono time.Duration, sr ShardReport) NodeReportState {
		sr.ShardID = sid
		sr.Epoch = row.Epoch
		sr.Term = row.Term
		sr.LastTerm = row.Term
		return NodeReportState{
			Report: NodeReport{
				NodeID: id,
				BootID: tbl.Nodes[id].BootID,
				Shards: map[uint32]ShardReport{
					sid: sr,
				},
			},
			ReceivedMono:     receivedMono,
			GrantedUntilMono: receivedMono + deadAfter,
		}
	}

	// the primary reports every report interval and its report is the newest.
	clk.Advance(defaultNodeReportInterval)
	primaryAt := clk.MonoNow()
	older := primaryAt - defaultNodeReportInterval/2
	newer := primaryAt + defaultNodeReportInterval/2
	clk.Advance(defaultNodeReportInterval)
	now := clk.MonoNow()

	for _, tc := range []struct {
		name       string
		receivedAt time.Duration
		durable    uint64
		ineligible bool
	}{
		{
			name:       "older report a few records behind",
			receivedAt: older,
			durable:    committed - 3,
			ineligible: false,
		},
		{
			name:       "newer report a few records behind",
			receivedAt: newer,
			durable:    committed - 3,
			ineligible: true,
		},
		{
			name:       "older report of an empty WAL",
			receivedAt: older,
			durable:    0,
			ineligible: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reports := map[string]NodeReportState{
				row.Primary: report(row.Primary, primaryAt, ShardReport{
					Role:         "primary",
					Open:         true,
					DurableLSN:   committed,
					AppliedLSN:   committed,
					CommittedLSN: committed,
				}),
				target: report(target, tc.receivedAt, ShardReport{
					Role:       "follower",
					DurableLSN: tc.durable,
					AppliedLSN: tc.durable,
				}),
			}
			reason, ineligible := transferTargetReportIneligible(tbl, row, target, reports, now, deadAfter, true)
			require.Equal(t, tc.ineligible, ineligible, "strict check, reason %q", reason)
			_, ineligible = transferTargetReportIneligible(tbl, row, target, reports, now, deadAfter, false)
			require.Equal(t, tc.ineligible, ineligible, "admin check")
		})
	}
}
