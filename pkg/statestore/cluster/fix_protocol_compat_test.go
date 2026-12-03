package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/stretchr/testify/require"
)

// v1TableLog is a Raft log of a cluster that the binary before table protocol
// 2 created.  it also has the entries that nodes on this binary add during a
// rolling upgrade: a registration with Protocols, CmdBeginExpand,
// CmdAbortExpand and a cluster-wide CmdSetProtocol.  v1TableLogResults and
// v1TableLogWant are the results (A applied, R refused) and the table JSON
// that the older binary gives for this log.  a voter on this binary must give
// the same, or the voters keep different tables.
const v1TableLog = `
{"type":"init","nodes":[{"id":"n1","addr":"n1:9000","az":"az-a","boot_id":"b1","voter":true},{"id":"n2","addr":"n2:9000","az":"az-b","boot_id":"b2","voter":true},{"id":"n3","addr":"n3:9000","az":"az-c","boot_id":"b3","voter":true},{"id":"n4","addr":"n4:9000","az":"az-a","boot_id":"b4"}],"rf":2,"num_run_shards":2,"num_idem_shards":1,"initial_epoch_start_ms":1000000,"node":{"id":"","addr":"","az":"","boot_id":""}}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":1,"expected_term":1,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":1}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":1,"expected_term":1,"node_id":"n3","proposer_node_id":"n3","proposer_boot_id":"b3","term":1}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":3,"expected_epoch":1,"expected_term":1,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":1}
{"type":"add_replica","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":2,"node_id":"n3"}
{"type":"expand_in_sync","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":1,"node_id":"n3","proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b3"}
{"type":"add_replica","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":2,"node_id":"n1"}
{"type":"begin_expand","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":3,"expected_term":1,"node_id":"n1","proposer_node_id":"n3","proposer_boot_id":"b3","candidate_boot_id":"b1"}
{"type":"abort_expand","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":3,"expected_term":1,"node_id":"n1","proposer_node_id":"n3","proposer_boot_id":"b3"}
{"type":"shrink_in_sync","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":4,"expected_term":1,"node_id":"n2","proposer_node_id":"n1","proposer_boot_id":"b1"}
{"type":"elect_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":3,"node_id":"n1","force":true}
{"type":"elect_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":3,"node_id":"n1","force":true,"allow_data_loss":true}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":4,"expected_term":2,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":2}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":2,"expected_epoch":5,"expected_term":2,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":2}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":5,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b3","from_node":"n1","to_node":"n3"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":5,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b3","from_node":"n1","to_node":"n3"}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":6,"expected_term":2,"node_id":"n3","proposer_node_id":"n3","proposer_boot_id":"b3","term":2}
{"type":"add_epoch","node":{"id":"","addr":"","az":"","boot_id":""},"start_ms":2100000,"leader_now_ms":2000000,"epoch_shards":[{"shard_id":1,"weight":100},{"shard_id":2,"weight":50}]}
{"type":"add_shards","node":{"id":"","addr":"","az":"","boot_id":""},"count":1,"shard_kind":1}
{"type":"set_node_degraded","node":{"id":"","addr":"","az":"","boot_id":""},"node_id":"n4","degraded":true}
{"type":"remove_replica","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":7,"node_id":"n2"}
{"type":"register_node","node":{"id":"n2","addr":"n2:9000","az":"az-b","boot_id":"b2-r2","voter":true}}
{"type":"register_node","node":{"id":"n3","addr":"n3:9000","az":"az-c","boot_id":"b3-r2","voter":true,"protocols":{"table":2}}}
{"type":"set_protocol","node":{"id":"","addr":"","az":"","boot_id":""},"protocol_key":"table","protocol_version":2}
{"type":"set_protocol","node":{"id":"","addr":"","az":"","boot_id":""},"node_id":"n1","protocol_key":"table","protocol_version":2}
{"type":"remove_node","node":{"id":"","addr":"","az":"","boot_id":""},"node_id":"n4","force":true}
`

const v1TableLogResults = "AAAAAAARRARAAAARAAAAAAARAA"

const v1TableLogWant = `{"version":21,"rf":2,"lease_ttl_ms":1500,"max_drift_ms":20,"next_nonce":5,"next_shard_id":5,"max_leader_now_ms":2000000,"nodes":{"n1":{"id":"n1","addr":"n1:9000","az":"az-a","boot_id":"b1","voter":true,"weight":100,"protocols":{"table":2}},"n2":{"id":"n2","addr":"n2:9000","az":"az-b","boot_id":"b2-r2","prev_boot_id":"b2","retired_boot_ids":["b2"],"voter":true,"weight":100},"n3":{"id":"n3","addr":"n3:9000","az":"az-c","boot_id":"b3-r2","prev_boot_id":"b3","retired_boot_ids":["b3"],"voter":true,"weight":100,"protocols":{"table":2}},"n4":{"id":"n4","addr":"n4:9000","az":"az-a","boot_id":"b4","degraded":true,"removed":true,"weight":100}},"shards":{"1":{"shard_id":1,"kind":1,"nonce":1,"epoch":8,"term":2,"min_committed_term":2,"primary":"n3","primary_boot_id":"b3","replicas":["n1","n3"],"in_sync":["n1","n3"]},"2":{"shard_id":2,"kind":1,"nonce":2,"epoch":6,"term":2,"min_committed_term":2,"primary":"n1","primary_boot_id":"b1","replicas":["n3","n4","n1"],"in_sync":["n1"]},"3":{"shard_id":3,"kind":2,"nonce":3,"epoch":2,"term":1,"min_committed_term":1,"primary":"n1","primary_boot_id":"b1","replicas":["n1","n2"],"in_sync":["n1","n2"]},"4":{"shard_id":4,"kind":1,"nonce":4,"epoch":1,"term":1,"min_committed_term":0,"primary":"n2","primary_boot_id":"b2","replicas":["n2","n4"],"in_sync":["n2","n4"]}},"run_shard_ids":[1,2,4],"idem_shard_ids":[3],"epochs":[{"epoch_id":1,"start_ms":1000000,"shards":[{"shard_id":1,"weight":100},{"shard_id":2,"weight":100}]},{"epoch_id":2,"start_ms":2100000,"shards":[{"shard_id":1,"weight":100},{"shard_id":2,"weight":50}]}]}`

// transferTableLog has same-term CmdConfirmTermBarrier entries, which an
// aborted transfer proposes, and CmdTransferPrimary entries that fail more
// than one check.  the results and the table are those of the binary before
// table protocol 2.
const transferTableLog = `
{"type":"init","nodes":[{"id":"n1","addr":"n1:9000","az":"az-a","boot_id":"b1","voter":true},{"id":"n2","addr":"n2:9000","az":"az-b","boot_id":"b2","voter":true},{"id":"n3","addr":"n3:9000","az":"az-c","boot_id":"b3","voter":true},{"id":"n4","addr":"n4:9000","az":"az-a","boot_id":"b4"}],"rf":2,"num_run_shards":2,"num_idem_shards":1,"initial_epoch_start_ms":1000000,"node":{"id":"","addr":"","az":"","boot_id":""}}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":1,"expected_term":1,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":1}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":2,"expected_term":1,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":1}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":1,"node_id":"n1","proposer_node_id":"n1","proposer_boot_id":"b1","term":1}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":4,"expected_term":2,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":2,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":4,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n3","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n3","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":4,"expected_term":1,"proposer_node_id":"n2","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":1,"proposer_node_id":"n2","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":4,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":4,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":3,"expected_term":1,"proposer_node_id":"n1","proposer_boot_id":"b1","candidate_boot_id":"b2","from_node":"n1","to_node":"n2"}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":5,"expected_term":2,"node_id":"n2","proposer_node_id":"n2","proposer_boot_id":"b2","term":2}
{"type":"confirm_term_barrier","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":1,"expected_epoch":6,"expected_term":2,"node_id":"n2","proposer_node_id":"n2","proposer_boot_id":"b2","term":2}
`

const transferTableLogResults = "AAAARRRRRRRARRAA"

const transferTableLogWant = `{"version":7,"rf":2,"lease_ttl_ms":1500,"max_drift_ms":20,"next_nonce":4,"next_shard_id":4,"nodes":{"n1":{"id":"n1","addr":"n1:9000","az":"az-a","boot_id":"b1","voter":true,"weight":100},"n2":{"id":"n2","addr":"n2:9000","az":"az-b","boot_id":"b2","voter":true,"weight":100},"n3":{"id":"n3","addr":"n3:9000","az":"az-c","boot_id":"b3","voter":true,"weight":100},"n4":{"id":"n4","addr":"n4:9000","az":"az-a","boot_id":"b4","weight":100}},"shards":{"1":{"shard_id":1,"kind":1,"nonce":1,"epoch":7,"term":2,"min_committed_term":2,"primary":"n2","primary_boot_id":"b2","replicas":["n1","n2"],"in_sync":["n1","n2"]},"2":{"shard_id":2,"kind":1,"nonce":2,"epoch":1,"term":1,"min_committed_term":0,"primary":"n3","primary_boot_id":"b3","replicas":["n3","n4"],"in_sync":["n3","n4"]},"3":{"shard_id":3,"kind":2,"nonce":3,"epoch":1,"term":1,"min_committed_term":0,"primary":"n1","primary_boot_id":"b1","replicas":["n1","n2"],"in_sync":["n1","n2"]}},"run_shard_ids":[1,2],"idem_shard_ids":[3],"epochs":[{"epoch_id":1,"start_ms":1000000,"shards":[{"shard_id":1,"weight":100},{"shard_id":2,"weight":100}]}]}`

func replayTableLog(t *testing.T, log string) (*Table, string, []error) {
	t.Helper()
	tbl := NewTable()
	var results strings.Builder
	var errs []error
	for i, line := range strings.Split(strings.TrimSpace(log), "\n") {
		cmd, err := DecodeCommand([]byte(line))
		require.NoError(t, err, "entry %d", i)
		next, err := tbl.Apply(cmd)
		errs = append(errs, err)
		if err != nil {
			results.WriteByte('R')
			continue
		}
		results.WriteByte('A')
		tbl = next
	}
	return tbl, results.String(), errs
}

func requireTableBytes(t *testing.T, want string, tbl *Table) {
	t.Helper()
	got, err := tbl.MarshalBinary()
	require.NoError(t, err)
	var wantIndent, gotIndent bytes.Buffer
	require.NoError(t, json.Indent(&wantIndent, []byte(want), "", "  "))
	require.NoError(t, json.Indent(&gotIndent, got, "", "  "))
	require.Equal(t, wantIndent.String(), gotIndent.String())
	require.Equal(t, want, string(got))

	// a node that restores the table from a Raft snapshot has the same bytes.
	restored, err := DecodeTable(got)
	require.NoError(t, err)
	again, err := restored.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, want, string(again))
}

func TestV1TableLogReplayMatchesOlderBinary(t *testing.T) {
	tbl, results, _ := replayTableLog(t, v1TableLog)
	require.Equal(t, v1TableLogResults, results)
	requireTableBytes(t, v1TableLogWant, tbl)
	require.Equal(t, uint32(1), tbl.effectiveProtocolVersion())
}

func TestSameTermConfirmAndTransferOrderMatchOlderBinary(t *testing.T) {
	tbl, results, errs := replayTableLog(t, transferTableLog)
	require.Equal(t, transferTableLogResults, results)
	requireTableBytes(t, transferTableLogWant, tbl)

	// only the error of a refused transfer differs from the older binary.
	// entries 6 and 13 have a stale epoch and a stale term, and entry 8 has a
	// stale epoch and the wrong FromNode.  the older binary returns
	// ErrEpochMismatch for all three.
	require.ErrorIs(t, errs[6], ErrTermStale)
	require.ErrorIs(t, errs[13], ErrTermStale)
	require.ErrorIs(t, errs[8], ErrInvalidCommand)
}

// v1TableWithExpandTarget returns a v1 table where shard 1 has a confirmed
// term and a replica that is not in sync.
func v1TableWithExpandTarget(t *testing.T) (*Table, ShardRow, string) {
	t.Helper()
	tbl, err := NewTable().Apply(Command{
		Type:            CmdInit,
		ProtocolVersion: 1,
		Nodes: []NodeRow{
			{
				ID:        "n1",
				Addr:      "n1:9000",
				AZ:        "az-a",
				BootID:    "b1",
				Voter:     true,
				Protocols: map[string]uint32{"table": 2},
			},
			{
				ID:        "n2",
				Addr:      "n2:9000",
				AZ:        "az-b",
				BootID:    "b2",
				Voter:     true,
				Protocols: map[string]uint32{"table": 2},
			},
			{
				ID:     "n3",
				Addr:   "n3:9000",
				AZ:     "az-c",
				BootID: "b3",
			},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, _ := tbl.Shard(1)
	tbl, err = tbl.Apply(Command{
		Type:           CmdConfirmTermBarrier,
		ShardID:        1,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(1)
	var target string
	for _, id := range []string{"n1", "n2", "n3"} {
		if !slices.Contains(sr.Replicas, id) {
			target = id
		}
	}
	tbl, err = tbl.Apply(Command{
		Type:          CmdAddReplica,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        target,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(1)
	return tbl, sr, target
}

func TestV1TableRefusesExpandCommands(t *testing.T) {
	tbl, sr, target := v1TableWithExpandTarget(t)
	_, err := tbl.Apply(Command{
		Type:            CmdBeginExpand,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		ProposerNodeID:  sr.Primary,
		ProposerBootID:  sr.PrimaryBootID,
		CandidateBootID: tbl.Nodes[target].BootID,
		NodeID:          target,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	_, err = tbl.Apply(Command{
		Type:           CmdAbortExpand,
		ShardID:        1,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		NodeID:         target,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
}

func TestV1TableForceElectNeedsAllowDataLoss(t *testing.T) {
	tbl, sr, target := v1TableWithExpandTarget(t)
	_, err := tbl.Apply(Command{
		Type:          CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        target,
		Force:         true,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	_, err = tbl.Apply(Command{
		Type:          CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		NodeID:        target,
		Force:         true,
		AllowDataLoss: true,
	})
	require.NoError(t, err)
}

func TestSetProtocolNeedsTableEntryOnEveryVoter(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	nodes := []NodeRow{
		{
			ID:     "n1",
			Addr:   "n1:9000",
			AZ:     "az-a",
			BootID: "b1",
			Voter:  true,
		},
		{
			ID:     "n2",
			Addr:   "n2:9000",
			AZ:     "az-b",
			BootID: "b2",
			Voter:  true,
		},
	}
	_, err := coord.Propose(ctx, Command{
		Type:            CmdInit,
		ProtocolVersion: 1,
		Nodes:           nodes,
		RF:              2,
		NumRunShards:    1,
	})
	require.NoError(t, err)
	raise := Command{
		Type:            CmdSetProtocol,
		ProtocolKey:     "table",
		ProtocolVersion: 2,
	}

	// the rows have no "table" entry, which is what a binary before table
	// protocol 2 registers.  such a voter refuses the raise.
	_, err = coord.Propose(ctx, raise)
	require.ErrorIs(t, err, ErrInvalidCommand)

	// a node on this binary registers its table protocol, also when the rest
	// of its row is already current.
	for _, row := range nodes {
		n := &Node{
			cfg: NodeConfig{
				NodeID: row.ID,
				Addr:   row.Addr,
				AZ:     row.AZ,
				BootID: row.BootID,
				Voter:  true,
			},
			coord: coord,
		}
		require.True(t, n.maybeRegisterNode(ctx))
		got, ok := coord.Table().Node(row.ID)
		require.True(t, ok)
		require.Equal(t, CurrentTableProtocolVersion, got.Protocols["table"])
		if row.ID == "n1" {
			_, err = coord.Propose(ctx, raise)
			require.ErrorIs(t, err, ErrInvalidCommand)
		}
	}
	tbl, err := coord.Propose(ctx, raise)
	require.NoError(t, err)
	require.Equal(t, uint32(2), tbl.effectiveProtocolVersion())
}

func TestTransferWireIDsKeepOlderLayouts(t *testing.T) {
	require.NotContains(t, []uint8{15, 16}, MsgTransferPrimaryReq)
	require.NotContains(t, []uint8{15, 16}, MsgTransferPrimaryResp)

	// a controller on the older binary sends its prepare request in the old
	// layout.  the node answers in the old layout and refuses.
	n := &Node{}
	for _, abort := range []bool{false, true} {
		req := EncodeTransferPrepareReq(TransferPrepareReqMsg{
			ShardID:      7,
			Epoch:        9,
			ExpectedTerm: 3,
			TargetNodeID: "node-0000000002",
			Abort:        abort,
		})
		respID, respBytes, err := n.HandleRPC(context.Background(), 15, req)
		require.NoError(t, err)
		require.Equal(t, uint8(16), respID)
		resp, err := DecodeTransferPrepareResp(respBytes)
		require.NoError(t, err)
		require.Equal(t, uint32(7), resp.ShardID)
		require.False(t, resp.OK)
		require.NotEmpty(t, resp.ErrMsg)
	}
}

func TestCatchupLiveBatchLeavesOutCommitForOlderFollower(t *testing.T) {
	msg := CatchupLiveBatchMsg{
		ShardID:        1,
		SessionID:      2,
		Term:           3,
		BaseTerm:       3,
		BaseLSN:        10,
		BasePrefixHash: 99,
	}
	// the older decoder reads exactly 48 bytes for a batch with no records
	// and refuses trailing bytes.
	require.Len(t, EncodeCatchupLiveBatch(msg), 48)
	msg.LeaderCommittedLSN = 12
	b := EncodeCatchupLiveBatch(msg)
	require.Len(t, b, 56)
	got, err := DecodeCatchupLiveBatch(b)
	require.NoError(t, err)
	require.Equal(t, uint64(12), got.LeaderCommittedLSN)

	tbl := NewTable()
	tbl.Nodes["old"] = NodeRow{ID: "old"}
	tbl.Nodes["new"] = NodeRow{
		ID:        "new",
		Protocols: map[string]uint32{"table": CurrentTableProtocolVersion},
	}
	require.False(t, peerDecodesLiveCommit(tbl, "old"))
	require.False(t, peerDecodesLiveCommit(tbl, "missing"))
	require.False(t, peerDecodesLiveCommit(nil, "new"))
	require.True(t, peerDecodesLiveCommit(tbl, "new"))
}

func TestLeaderTimeoutShrinkFallsBackForOlderLeader(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_765_000_000, 0))
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{
				ID:     "n1",
				Addr:   "n1:9000",
				AZ:     "az-a",
				BootID: "b1",
				Voter:  true,
			},
			{
				ID:     "n2",
				Addr:   "n2:9000",
				AZ:     "az-b",
				BootID: "b2",
				Voter:  true,
			},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, _ := tbl.Shard(1)
	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdConfirmTermBarrier,
		ShardID:        1,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(1)
	var follower string
	for _, id := range sr.InSync {
		if id != sr.Primary {
			follower = id
		}
	}

	// the leader runs the older binary.  it has no MsgLeaderTimeoutShrinkReq
	// and takes proposals through MsgProposeReq.
	mt := NewMemTransport(clk)
	mt.Register("old-leader:9000", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID != MsgProposeReq {
			return 0, nil, fmt.Errorf("%w: unsupported coordinator msgID %d", ErrInvalidMessage, msgID)
		}
		cmd, err := DecodeProposeReq(payload)
		if err != nil {
			return 0, nil, err
		}
		next, err := coord.Propose(ctx, cmd)
		b, encErr := EncodeProposeResp(next, err)
		return MsgProposeResp, b, encErr
	})
	rc, err := NewRemoteCoordinator(RemoteCoordinatorConfig{
		Transport: mt.Client(sr.Primary + ":9000"),
		Seeds:     []string{"old-leader:9000"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	n := &Node{
		cfg: NodeConfig{
			NodeID: sr.Primary,
			Addr:   sr.Primary + ":9000",
			BootID: sr.PrimaryBootID,
		},
		coord:     rc,
		transport: mt.Client(sr.Primary + ":9000"),
	}

	err = n.forwardLeaderTimeoutShrink(ctx, 1, follower, sr.Primary, sr.PrimaryBootID, sr.Term, sr.Epoch)
	require.NoError(t, err)
	after, _ := coord.Table().Shard(1)
	require.NotContains(t, after.InSync, follower)
}
