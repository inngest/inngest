package cluster

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// a transfer target must report the records that the primary committed.  a
// follower that restarted on an empty disk reports no error and stays in
// InSync, so without the check the controller picks it, and as primary it
// loses the committed records.
func TestTransferTargetMustStoreCommittedRecords(t *testing.T) {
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
			{
				ID:     "n3",
				Addr:   "n3:9000",
				AZ:     "az-c",
				BootID: "b3",
			},
		},
		RF:           3,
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
	require.Equal(t, row.Term, row.MinCommittedTerm)
	var followers []string
	for _, id := range row.InSync {
		if id != row.Primary {
			followers = append(followers, id)
		}
	}
	require.Len(t, followers, 2)
	empty, healthy := followers[0], followers[1]

	const committed = 100
	now := clk.MonoNow()
	report := func(id string, sr ShardReport) NodeReportState {
		sr.ShardID = sid
		sr.Epoch = row.Epoch
		sr.Term = row.Term
		return NodeReportState{
			Report: NodeReport{
				NodeID: id,
				BootID: tbl.Nodes[id].BootID,
				Shards: map[uint32]ShardReport{
					sid: sr,
				},
			},
			ReceivedMono:     now,
			GrantedUntilMono: now + time.Second,
		}
	}
	reports := map[string]NodeReportState{
		row.Primary: report(row.Primary, ShardReport{
			Role:         "primary",
			Open:         true,
			LastTerm:     row.Term,
			DurableLSN:   committed,
			AppliedLSN:   committed,
			CommittedLSN: committed,
		}),
		// the empty replica has the lowest apply latency, so a controller
		// without the check prefers it.
		empty: report(empty, ShardReport{
			Role: "follower",
		}),
		healthy: report(healthy, ShardReport{
			Role:            "follower",
			LastTerm:        row.Term,
			DurableLSN:      committed,
			AppliedLSN:      committed,
			CommittedLSN:    committed,
			LocalApplyP99US: 10,
		}),
	}
	c := NewController(nil, ControllerConfig{
		Clock: clk,
	})

	_, ok := c.isHealthyFollowerForTransfer(tbl, row, empty, reports, now)
	require.False(t, ok, "a target with an empty WAL must not take a transfer")
	require.Equal(t, healthy, c.pickHealthyFollowerForTransfer(tbl, row, reports, now))

	// a target with records of the confirmed term that ends below the commit
	// point misses committed records too.
	lagging := reports[empty]
	sr := lagging.Report.Shards[sid]
	sr.LastTerm = row.Term
	sr.DurableLSN = committed - 1
	lagging.Report.Shards[sid] = sr
	reports[empty] = lagging
	_, ok = c.isHealthyFollowerForTransfer(tbl, row, empty, reports, now)
	require.False(t, ok, "a target below the commit point must not take a transfer")

	sr.DurableLSN = committed
	lagging.Report.Shards[sid] = sr
	reports[empty] = lagging
	_, ok = c.isHealthyFollowerForTransfer(tbl, row, empty, reports, now)
	require.True(t, ok, "a target at the commit point can take a transfer")
}

// committedStubStore is a follower store with a WAL that ends at durable and
// a commit point at committed.  it counts the truncate calls and does every
// truncate that it gets.
type committedStubStore struct {
	durable   uint64
	committed uint64
	truncates int
}

func (s *committedStubStore) ApplyReplicated([]wal.Record) error { return nil }
func (s *committedStubStore) ApplyReplicatedWithCommit([]wal.Record, uint64) error {
	return nil
}
func (s *committedStubStore) FlushPendingReplicated() error { return nil }
func (s *committedStubStore) TruncateUnappliedSuffix(anchorLSN, _, _ uint64) error {
	s.truncates++
	s.durable = anchorLSN
	s.committed = min(s.committed, anchorLSN)
	return nil
}
func (s *committedStubStore) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return 1, s.durable, s.durable, 0xab
}
func (s *committedStubStore) AppliedLSN() uint64       { return s.durable }
func (s *committedStubStore) CommittedLSN() uint64     { return s.committed }
func (s *committedStubStore) SetCommittedLSN(l uint64) { s.committed = l }

// a follower must not drop records at or below its commit point when a
// primary of a higher term starts a new log at LSN 1.  the shared WAL also
// refuses that truncate, and this test checks the follower without it.
func TestFollowerRefusesNewLogBelowCommitPoint(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_768_900_000, 0))
	store := &committedStubStore{
		durable:   5,
		committed: 3,
	}
	f := NewFollower(1, store, clk)
	ack := f.HandleBatch(ReplBatchMsg{
		ShardID: 1,
		Epoch:   2,
		Term:    2,
		Records: []wal.Record{
			{
				Type:       wal.RecTermBarrier,
				ShardID:    1,
				Term:       2,
				LSN:        1,
				PrefixHash: 0x5eed,
				Payload: wal.EncodeTermBarrier(wal.TermBarrierPayload{
					Term: 2,
				}),
			},
		},
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedCatchup)
	require.Zero(t, store.truncates, "the follower must not truncate below its commit point")
	require.Equal(t, uint64(5), store.durable)
}
