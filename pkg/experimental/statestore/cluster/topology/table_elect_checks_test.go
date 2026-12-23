package topology

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// transferTableLog has same-term CmdConfirmTermBarrier entries, which an
// aborted transfer proposes, and CmdTransferPrimary entries that fail more
// than one check.  transferTableLogResults (A applied, R refused) and
// transferTableLogWant are the results and the table JSON of a replay.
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

const transferTableLogWant = `{"version":7,"rf":2,"lease_ttl_ms":1500,"max_drift_ms":20,"next_nonce":4,"next_shard_id":4,"nodes":{"n1":{"id":"n1","addr":"n1:9000","az":"az-a","boot_id":"b1","voter":true,"weight":100},"n2":{"id":"n2","addr":"n2:9000","az":"az-b","boot_id":"b2","voter":true,"weight":100},"n3":{"id":"n3","addr":"n3:9000","az":"az-c","boot_id":"b3","voter":true,"weight":100},"n4":{"id":"n4","addr":"n4:9000","az":"az-a","boot_id":"b4","weight":100}},"shards":{"1":{"shard_id":1,"kind":1,"nonce":1,"epoch":7,"term":2,"min_committed_term":2,"primary":"n2","primary_boot_id":"b2","replicas":["n1","n2"],"in_sync":["n1","n2"]},"2":{"shard_id":2,"kind":1,"nonce":2,"epoch":1,"term":1,"min_committed_term":0,"primary":"n3","primary_boot_id":"b3","replicas":["n3","n4"],"in_sync":["n3","n4"]},"3":{"shard_id":3,"kind":2,"nonce":3,"epoch":1,"term":1,"min_committed_term":0,"primary":"n1","primary_boot_id":"b1","replicas":["n1","n2"],"in_sync":["n1","n2"]}},"run_shard_ids":[1,2],"idem_shard_ids":[3],"idem_slots":[[3,4096]],"kv_slots":[],"epochs":[{"epoch_id":1,"start_ms":1000000,"shards":[{"shard_id":1,"weight":100},{"shard_id":2,"weight":100}]}]}`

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

func TestSameTermConfirmAndTransferCheckOrder(t *testing.T) {
	tbl, results, errs := replayTableLog(t, transferTableLog)
	require.Equal(t, transferTableLogResults, results)
	requireTableBytes(t, transferTableLogWant, tbl)

	// entries 6 and 13 have a stale epoch and a stale term, and entry 8 has a
	// stale epoch and the wrong FromNode.  the term check and the FromNode
	// check come before the epoch check.
	require.ErrorIs(t, errs[6], ErrTermStale)
	require.ErrorIs(t, errs[13], ErrTermStale)
	require.ErrorIs(t, errs[8], ErrInvalidCommand)
}

// tableWithExpandTarget returns a table where shard 1 has a confirmed term
// and a replica that is not in sync.
func tableWithExpandTarget(t *testing.T) (*Table, ShardRow, string) {
	t.Helper()
	tbl, err := NewTable().Apply(Command{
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

func TestForceElectOutsideInSyncNeedsAllowDataLoss(t *testing.T) {
	tbl, sr, target := tableWithExpandTarget(t)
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

// otherInSync returns the member of sr.InSync that is not the primary.
func otherInSync(t *testing.T, sr ShardRow) string {
	t.Helper()
	for _, id := range sr.InSync {
		if id != sr.Primary {
			return id
		}
	}
	t.Fatalf("shard %d has no in-sync follower", sr.ShardID)
	return ""
}

func TestElectChecksCandidateBootAndTermAgainstTable(t *testing.T) {
	tbl, sr, _ := tableWithExpandTarget(t)
	follower := otherInSync(t, sr)
	elect := func() Command {
		return Command{
			Type:            CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          follower,
			CandidateBootID: tbl.Nodes[follower].BootID,
			CandidateTerm:   sr.Term,
		}
	}

	t.Run("empty boot ID is refused", func(t *testing.T) {
		cmd := elect()
		cmd.CandidateBootID = ""
		_, err := tbl.Apply(cmd)
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("boot ID of a restarted node is refused", func(t *testing.T) {
		row := tbl.Nodes[follower]
		row.BootID = row.BootID + "-r2"
		rebooted, err := tbl.Apply(Command{
			Type: CmdRegisterNode,
			Node: row,
		})
		require.NoError(t, err)
		_, err = rebooted.Apply(elect())
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("term above the shard term is refused", func(t *testing.T) {
		cmd := elect()
		cmd.CandidateTerm = sr.Term + 1
		_, err := tbl.Apply(cmd)
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("term below the min committed term is refused", func(t *testing.T) {
		require.Equal(t, uint64(1), sr.MinCommittedTerm)
		cmd := elect()
		cmd.CandidateTerm = sr.MinCommittedTerm - 1
		_, err := tbl.Apply(cmd)
		require.ErrorIs(t, err, ErrStaleCandidateTerm)
	})

	t.Run("current boot ID and a term in bounds are accepted", func(t *testing.T) {
		next, err := tbl.Apply(elect())
		require.NoError(t, err)
		got, _ := next.Shard(1)
		require.Equal(t, follower, got.Primary)
	})
}

func TestElectAuthoritativeRestartNeedsPreBarrierRow(t *testing.T) {
	tbl, sr, target := tableWithExpandTarget(t)
	oldPrimary := sr.Primary
	follower := otherInSync(t, sr)

	// the election drops the old primary from InSync.  it stays in
	// PreBarrierInSync until the new primary confirms term 2.
	tbl, err := tbl.Apply(Command{
		Type:            CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          follower,
		CandidateBootID: tbl.Nodes[follower].BootID,
		CandidateTerm:   sr.Term,
		NewInSync:       []string{follower},
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(1)
	require.NotContains(t, sr.InSync, oldPrimary)
	require.Contains(t, sr.PreBarrierInSync, oldPrimary)
	require.Less(t, sr.MinCommittedTerm, sr.Term)
	restart := func(nodeID string) Command {
		return Command{
			Type:                 CmdElectPrimary,
			ShardID:              1,
			ExpectedEpoch:        sr.Epoch,
			ExpectedTerm:         sr.Term,
			NodeID:               nodeID,
			CandidateBootID:      tbl.Nodes[nodeID].BootID,
			CandidateTerm:        sr.MinCommittedTerm,
			AuthoritativeRestart: true,
		}
	}

	t.Run("pre-barrier member without the flag is refused", func(t *testing.T) {
		cmd := restart(oldPrimary)
		cmd.AuthoritativeRestart = false
		_, err := tbl.Apply(cmd)
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("replica outside InSync and PreBarrierInSync is refused", func(t *testing.T) {
		require.NotContains(t, sr.PreBarrierInSync, target)
		_, err := tbl.Apply(restart(target))
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("pre-barrier member after the barrier is confirmed is refused", func(t *testing.T) {
		confirmed, err := tbl.Apply(Command{
			Type:           CmdConfirmTermBarrier,
			ShardID:        1,
			ExpectedEpoch:  sr.Epoch,
			ExpectedTerm:   sr.Term,
			NodeID:         follower,
			ProposerNodeID: follower,
			ProposerBootID: sr.PrimaryBootID,
			Term:           sr.Term,
		})
		require.NoError(t, err)
		csr, _ := confirmed.Shard(1)
		require.Empty(t, csr.PreBarrierInSync)
		cmd := restart(oldPrimary)
		cmd.ExpectedEpoch = csr.Epoch
		cmd.CandidateTerm = csr.Term
		_, err = confirmed.Apply(cmd)
		require.ErrorIs(t, err, ErrInvalidCommand)
	})

	t.Run("pre-barrier member before the barrier is confirmed is accepted", func(t *testing.T) {
		next, err := tbl.Apply(restart(oldPrimary))
		require.NoError(t, err)
		got, _ := next.Shard(1)
		require.Equal(t, oldPrimary, got.Primary)
	})
}

// an operator force election has no report, so it skips the CandidateTerm
// bounds and accepts an empty CandidateBootID.  a boot ID that does not match
// the node row is still refused.
func TestForceElectSkipsReportChecks(t *testing.T) {
	tbl, sr, _ := tableWithExpandTarget(t)
	follower := otherInSync(t, sr)
	force := Command{
		Type:          CmdElectPrimary,
		ShardID:       1,
		ExpectedEpoch: sr.Epoch,
		ExpectedTerm:  sr.Term,
		NodeID:        follower,
		CandidateTerm: sr.Term + 5,
		Force:         true,
	}
	_, err := tbl.Apply(force)
	require.NoError(t, err)

	force.CandidateBootID = "stale-boot"
	_, err = tbl.Apply(force)
	require.ErrorIs(t, err, ErrInvalidCommand)
}
