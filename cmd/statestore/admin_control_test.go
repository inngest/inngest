package statestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestParseWeightedShards(t *testing.T) {
	t.Run("default weights", func(t *testing.T) {
		got, err := parseWeightedShards("1,2,3")
		require.NoError(t, err)
		require.Equal(t, []cluster.WeightedShard{
			{ShardID: 1, Weight: 1},
			{ShardID: 2, Weight: 1},
			{ShardID: 3, Weight: 1},
		}, got)
	})

	t.Run("explicit and mixed weights with spaces", func(t *testing.T) {
		got, err := parseWeightedShards(" 1:100 , 2 , 3:250 ")
		require.NoError(t, err)
		require.Equal(t, []cluster.WeightedShard{
			{ShardID: 1, Weight: 100},
			{ShardID: 2, Weight: 1},
			{ShardID: 3, Weight: 250},
		}, got)
	})

	invalid := []string{
		"",
		"   ",
		"1,,2",
		",1",
		"1,",
		"0",
		"0:10",
		"1:0",
		"1:-5",
		"-1",
		"1:2:3",
		"abc",
		"1:abc",
		"1,1",
		"1:10,1:20",
		"4294967296",
		"1:4294967296",
	}
	for _, spec := range invalid {
		t.Run("invalid_"+spec, func(t *testing.T) {
			_, err := parseWeightedShards(spec)
			require.Error(t, err, "spec=%q should be rejected", spec)
		})
	}
}

func TestAdminControlCLIFlagValidation(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	const addr = "127.0.0.1:19001"

	cases := []struct {
		name      string
		args      []string
		wantSub   string
		wantCode2 bool
	}{
		{
			name:      "drain missing node",
			args:      []string{"--node-addr", addr, "admin", "drain"},
			wantSub:   "--node is required",
			wantCode2: true,
		},
		{
			name:      "drain missing target",
			args:      []string{"admin", "drain", "--node", "n1"},
			wantSub:   "--node-addr or --seeds is required",
			wantCode2: true,
		},
		{
			name:      "drain unexpected positional arg",
			args:      []string{"--node-addr", addr, "admin", "drain", "--node", "n1", "extra"},
			wantSub:   "unexpected positional",
			wantCode2: true,
		},
		{
			name:      "transfer-primary missing shard",
			args:      []string{"--node-addr", addr, "admin", "transfer-primary", "--to", "n2"},
			wantSub:   "--shard is required",
			wantCode2: true,
		},
		{
			name:      "transfer-primary zero shard",
			args:      []string{"--node-addr", addr, "admin", "transfer-primary", "--shard", "0", "--to", "n2"},
			wantSub:   "--shard must be >= 1",
			wantCode2: true,
		},
		{
			name:      "transfer-primary missing to",
			args:      []string{"--node-addr", addr, "admin", "transfer-primary", "--shard", "1"},
			wantSub:   "--to is required",
			wantCode2: true,
		},
		{
			name:      "move-shard missing from",
			args:      []string{"--node-addr", addr, "admin", "move-shard", "--shard", "1", "--to", "n3"},
			wantSub:   "--from is required",
			wantCode2: true,
		},
		{
			name:      "move-shard missing to",
			args:      []string{"--node-addr", addr, "admin", "move-shard", "--shard", "1", "--from", "n1"},
			wantSub:   "--to is required",
			wantCode2: true,
		},
		{
			name:      "move-shard same from and to",
			args:      []string{"--node-addr", addr, "admin", "move-shard", "--shard", "1", "--from", "n1", "--to", "n1"},
			wantSub:   "different nodes",
			wantCode2: true,
		},
		{
			name:      "force-remove-member missing shard",
			args:      []string{"--node-addr", addr, "admin", "force-remove-member", "--node", "n2"},
			wantSub:   "--shard is required",
			wantCode2: true,
		},
		{
			name:      "force-remove-member missing node",
			args:      []string{"--node-addr", addr, "admin", "force-remove-member", "--shard", "1"},
			wantSub:   "--node is required",
			wantCode2: true,
		},
		{
			name:      "force-elect missing shard",
			args:      []string{"--node-addr", addr, "admin", "force-elect", "--node", "n2"},
			wantSub:   "--shard is required",
			wantCode2: true,
		},
		{
			name:      "force-elect missing node",
			args:      []string{"--node-addr", addr, "admin", "force-elect", "--shard", "1"},
			wantSub:   "--node is required",
			wantCode2: true,
		},
		{
			name:      "add-epoch missing shards",
			args:      []string{"--node-addr", addr, "admin", "add-epoch"},
			wantSub:   "--shards is required",
			wantCode2: true,
		},
		{
			name:      "add-epoch invalid shards spec",
			args:      []string{"--node-addr", addr, "admin", "add-epoch", "--shards", "1:0"},
			wantSub:   "weight must be a positive uint32",
			wantCode2: true,
		},
		{
			name:      "add-epoch duplicate shards",
			args:      []string{"--node-addr", addr, "admin", "add-epoch", "--shards", "1,1"},
			wantSub:   "duplicate shard ID",
			wantCode2: true,
		},
		{
			name:      "add-epoch both start-ms and lead",
			args:      []string{"--node-addr", addr, "admin", "add-epoch", "--shards", "1", "--start-ms", "1700000000000", "--lead", "2m"},
			wantSub:   "not both",
			wantCode2: true,
		},
		{
			name:      "add-epoch non-positive start-ms",
			args:      []string{"--node-addr", addr, "admin", "add-epoch", "--shards", "1", "--start-ms", "0"},
			wantSub:   "--start-ms must be > 0",
			wantCode2: true,
		},
		{
			name:      "add-epoch non-positive lead",
			args:      []string{"--node-addr", addr, "admin", "add-epoch", "--shards", "1", "--lead", "0s"},
			wantSub:   "--lead must be > 0",
			wantCode2: true,
		},
		{
			name:      "remove-node missing node",
			args:      []string{"--node-addr", addr, "admin", "remove-node"},
			wantSub:   "--node is required",
			wantCode2: true,
		},
		{
			name:      "clear-degraded missing node",
			args:      []string{"--node-addr", addr, "admin", "clear-degraded"},
			wantSub:   "--node is required",
			wantCode2: true,
		},
		{
			name:      "clear-degraded missing target",
			args:      []string{"admin", "clear-degraded", "--node", "n1"},
			wantSub:   "--node-addr or --seeds is required",
			wantCode2: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, code, err := runStatestoreCLI(t, tc.args...)
			require.Error(t, err)
			if tc.wantCode2 {
				require.Equal(t, 2, code, "args=%v err=%v", tc.args, err)
			}
			require.ErrorContains(t, err, tc.wantSub)
		})
	}
}

func startTestClusterForAdminCLI(t *testing.T, authToken string) []*clusterfx.Store {
	t.Helper()
	nodeIDs := []string{"cli-n1", "cli-n2", "cli-n3"}
	azs := []string{"az-a", "az-b", "az-c"}

	rpcAddrs := make([]string, len(nodeIDs))
	raftAddrs := make([]string, len(nodeIDs))
	peers := make([]clusterfx.PeerConfig, len(nodeIDs))
	for i, id := range nodeIDs {
		rpcAddrs[i] = reserveLocalTCPAddr(t)
		raftAddrs[i] = reserveLocalTCPAddr(t)
		peers[i] = clusterfx.PeerConfig{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     rpcAddrs[i],
			AZ:       azs[i],
			Voter:    true,
		}
	}

	stores := make([]*clusterfx.Store, len(nodeIDs))
	for i, id := range nodeIDs {
		s, err := clusterfx.New(clusterfx.Config{
			NodeID:            id,
			AZ:                azs[i],
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "",
			DataDir:           t.TempDir(),
			Peers:             peers,
			ShardCount:        1,
			IdemShardCount:    1,
			KVShardCount:      1,
			ReplicationFactor: 2,
			BootstrapExpect:   len(nodeIDs),
			KeyTTL:            24 * time.Hour,
			Security: clusterfx.SecurityConfig{
				AuthToken: authToken,
			},
			Observability: clusterfx.ObservabilityConfig{
				Metrics: clusterfx.MetricsNone,
			},
			Admission: clusterfx.AdmissionConfig{
				DisableDiskAdmission: true,
			},
			Tuning: clusterfx.TuningConfig{
				KVUseMemEngine: true,
				ReportInterval: 50 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				DrainTimeout:   2 * time.Second,
				EngineOpts:     smallEngineOptsForCLI(),
				TuneRaft:       fastRaftForCLI,
			},
			Logger: logger.VoidLogger(),
		})
		require.NoError(t, err)
		stores[i] = s
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range stores {
			s.CutDrain()
		}
		for _, s := range stores {
			_ = s.Stop(stopCtx)
		}
	})

	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
	}
	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "store %s did not become ready", s.NodeID())
	}
	return stores
}

func currentLeaderStore(stores []*clusterfx.Store) *clusterfx.Store {
	for _, s := range stores {
		if s.RaftCoordinator().IsLeader() {
			return s
		}
	}
	return nil
}

func currentLeaderTable(stores []*clusterfx.Store) *cluster.Table {
	if l := currentLeaderStore(stores); l != nil {
		return l.Coordinator().Table()
	}
	return nil
}

func waitLeaderTable(t *testing.T, stores []*clusterfx.Store) *cluster.Table {
	t.Helper()
	var tbl *cluster.Table
	require.Eventually(t, func() bool {
		tbl = currentLeaderTable(stores)
		return tbl != nil
	}, 10*time.Second, 25*time.Millisecond, "expected active raft leader table")
	return tbl
}

// proposeOnLeader submits cmd against whichever store currently holds Raft
// leadership, retrying transient leadership changes under CPU contention.
func proposeOnLeader(t *testing.T, stores []*clusterfx.Store, cmd cluster.Command) *cluster.Table {
	t.Helper()
	var (
		tbl     *cluster.Table
		lastErr error
	)
	require.Eventually(t, func() bool {
		l := currentLeaderStore(stores)
		if l == nil {
			lastErr = cluster.ErrNotLeader
			return false
		}
		var err error
		tbl, err = l.Coordinator().Propose(context.Background(), cmd)
		if err != nil {
			lastErr = err
			if errors.Is(err, cluster.ErrNotLeader) {
				return false
			}
			t.Fatalf("propose %s failed: %v", cmd.Type, err)
		}
		return true
	}, 10*time.Second, 25*time.Millisecond, "propose %s never found stable leader (lastErr=%v)", cmd.Type, lastErr)
	return tbl
}

func TestAdminControlCLIEndToEnd(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	const token = "cli-admin-control-token"

	stores := startTestClusterForAdminCLI(t, token)
	storesByID := make(map[string]*clusterfx.Store, len(stores))
	var leader, follower *clusterfx.Store
	for _, s := range stores {
		storesByID[s.NodeID()] = s
	}
	require.Eventually(t, func() bool {
		leader = currentLeaderStore(stores)
		if leader == nil {
			return false
		}
		for _, s := range stores {
			if s != leader {
				follower = s
				return true
			}
		}
		return false
	}, 10*time.Second, 25*time.Millisecond)
	require.NotNil(t, leader)
	require.NotNil(t, follower)

	// Target the non-leader follower so every CLI command also exercises
	// coordinator leader redirect over CallBulk.
	targetAddr := follower.AdvertiseAddr()
	baseArgs := func(extra ...string) []string {
		return append([]string{"--node-addr", targetAddr, "--auth-token", token}, extra...)
	}

	// Unauthenticated admin command must fail.
	_, code, err := runStatestoreCLI(t, "--node-addr", targetAddr, "admin", "--timeout", "2s", "drain", "--node", follower.NodeID())
	require.Error(t, err)
	require.NotEqual(t, 0, code)

	checkpoints, code, err := runStatestoreCLI(t, baseArgs("--json", "admin", "prepare-restart", "--node", leader.NodeID())...)
	require.NoError(t, err, "out=%s", checkpoints)
	require.Zero(t, code)
	require.Contains(t, checkpoints, leader.NodeID())
	require.Contains(t, checkpoints, `"failed":0`)
	curTbl := waitLeaderTable(t, stores)
	require.False(t, curTbl.Nodes[leader.NodeID()].Drain)

	// 1. admin drain (human-readable) & admin drain --clear (JSON)
	out, code, err := runStatestoreCLI(t, baseArgs("admin", "drain", "--node", follower.NodeID())...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, "node:")
	require.Contains(t, out, follower.NodeID())
	require.Contains(t, out, "drain:          yes")
	require.Contains(t, out, "table version:")

	out, code, err = runStatestoreCLI(t, baseArgs("--json", "admin", "drain", "--node", follower.NodeID(), "--clear")...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	var tbl cluster.Table
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	nRow, ok := tbl.Node(follower.NodeID())
	require.True(t, ok)
	require.False(t, nRow.Drain)

	// 1b. admin clear-degraded (human-readable & --json, preserves Drain, idempotent)
	proposeOnLeader(t, stores, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   follower.NodeID(),
		Degraded: new(true),
		Drain:    new(true),
	})

	out, code, err = runStatestoreCLI(t, baseArgs("admin", "clear-degraded", "--node", follower.NodeID())...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, "node:           "+follower.NodeID())
	require.Contains(t, out, "degraded:       no")
	require.Contains(t, out, "drain:          yes")
	require.Contains(t, out, "table version:")

	// Calling clear-degraded again with --json is idempotent and preserves drain.
	out, code, err = runStatestoreCLI(t, baseArgs("--json", "admin", "clear-degraded", "--node", follower.NodeID())...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	tbl = cluster.Table{}
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	nRow, ok = tbl.Node(follower.NodeID())
	require.True(t, ok)
	require.False(t, nRow.Degraded)
	require.True(t, nRow.Drain)

	// Clear the temporary drain before continuing to transfer-primary tests.
	out, code, err = runStatestoreCLI(t, baseArgs("admin", "drain", "--node", follower.NodeID(), "--clear")...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)

	// 2. admin transfer-primary (human-readable, then back with --json)
	// Wait until any RF+1 replacement triggered during the temporary drain/degraded
	// steps above has settled back to len(Replicas) == 2 so transfer-primary does
	// not race with an in-flight fallback replica move.
	runShardID := tbl.RunShardIDs[0]
	var origPrimary, targetPrimary string
	require.Eventually(t, func() bool {
		cur := currentLeaderTable(stores)
		if cur == nil {
			return false
		}
		sr, ok := cur.Shard(runShardID)
		if !ok || sr.MinCommittedTerm < sr.Term || len(sr.Replicas) != 2 || len(sr.InSync) != 2 || len(sr.Expanding) != 0 {
			return false
		}
		var cand string
		for _, id := range sr.InSync {
			if id != sr.Primary {
				cand = id
				break
			}
		}
		if cand == "" {
			return false
		}
		pRep := storesByID[sr.Primary].Node().Replica(runShardID)
		fRep := storesByID[cand].Node().Replica(runShardID)
		if pRep == nil || !pRep.IsOpen() || fRep == nil || fRep.Mode() != cluster.ModeFollower {
			return false
		}
		repl := pRep.Replicator()
		if repl == nil || repl.PeerAckedLSN(cand) < 1 {
			return false
		}
		origPrimary = sr.Primary
		targetPrimary = cand
		return true
	}, 15*time.Second, 25*time.Millisecond)

	out, code, err = runStatestoreCLI(t, baseArgs(
		"admin", "transfer-primary",
		"--shard", fmt.Sprintf("%d", runShardID),
		"--to", targetPrimary,
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, fmt.Sprintf("shard:          %d (run)", runShardID))
	require.Contains(t, out, "primary:        "+targetPrimary)
	require.Contains(t, out, "table version:")

	// Wait until the new primary is steady with both replicas in sync, then transfer back with --json.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		cur := currentLeaderTable(stores)
		if cur == nil {
			assert.Fail(c, "no raft leader")
			return
		}
		sr, ok := cur.Shard(runShardID)
		if !ok {
			assert.Fail(c, "shard missing")
			return
		}
		pRep := storesByID[sr.Primary].Node().Replica(runShardID)
		fRep := storesByID[origPrimary].Node().Replica(runShardID)
		var peerAck uint64
		if pRep != nil {
			if repl := pRep.Replicator(); repl != nil {
				peerAck = repl.PeerAckedLSN(origPrimary)
			}
		}
		diag := fmt.Sprintf("orig=%s target=%s sr={primary=%s term=%d minTerm=%d replicas=%v insync=%v expanding=%v} pRepOpen=%v fRepNil=%v peerAck=%d",
			origPrimary, targetPrimary, sr.Primary, sr.Term, sr.MinCommittedTerm, sr.Replicas, sr.InSync, sr.Expanding,
			pRep != nil && pRep.IsOpen(), fRep == nil, peerAck)
		if sr.Primary != targetPrimary || sr.MinCommittedTerm < sr.Term || len(sr.Replicas) != 2 || len(sr.InSync) != 2 || len(sr.Expanding) != 0 {
			assert.Fail(c, diag)
			return
		}
		if pRep == nil || !pRep.IsOpen() || fRep == nil || fRep.Mode() != cluster.ModeFollower {
			assert.Fail(c, diag)
			return
		}
		repl := pRep.Replicator()
		if repl == nil || repl.PeerAckedLSN(origPrimary) < 1 {
			assert.Fail(c, diag)
		}
	}, 15*time.Second, 25*time.Millisecond)

	out, code, err = runStatestoreCLI(t, baseArgs(
		"--json",
		"admin", "transfer-primary",
		"--shard", fmt.Sprintf("%d", runShardID),
		"--to", origPrimary,
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	tbl = cluster.Table{}
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	sr, ok := tbl.Shard(runShardID)
	require.True(t, ok)
	require.Equal(t, origPrimary, sr.Primary)

	// 3. admin move-shard (human-readable)
	kvShardID := tbl.KVShardIDs[0]
	var moveFrom, moveTo string
	require.Eventually(t, func() bool {
		cur := currentLeaderTable(stores)
		if cur == nil {
			return false
		}
		kvRow, ok := cur.Shard(kvShardID)
		if !ok || kvRow.MinCommittedTerm < kvRow.Term || len(kvRow.Replicas) != 2 || len(kvRow.InSync) != 2 || len(kvRow.Expanding) != 0 {
			return false
		}
		moveFrom, moveTo = "", ""
		for _, id := range kvRow.Replicas {
			if id != kvRow.Primary {
				moveFrom = id
				break
			}
		}
		for _, s := range stores {
			if !slices.Contains(kvRow.Replicas, s.NodeID()) {
				moveTo = s.NodeID()
				break
			}
		}
		return moveFrom != "" && moveTo != ""
	}, 15*time.Second, 25*time.Millisecond)

	out, code, err = runStatestoreCLI(t, baseArgs(
		"admin", "move-shard",
		"--shard", fmt.Sprintf("%d", kvShardID),
		"--from", moveFrom,
		"--to", moveTo,
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, fmt.Sprintf("shard:          %d (kv)", kvShardID))
	require.Contains(t, out, moveTo)
	require.Contains(t, out, "table version:")

	// 4. admin add-epoch (with default --lead in human-readable mode, then explicit --start-ms with --json)
	out, code, err = runStatestoreCLI(t, baseArgs(
		"admin", "add-epoch",
		"--shards", fmt.Sprintf("%d:100", runShardID),
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, "epoch:")
	require.Contains(t, out, fmt.Sprintf("%d:100", runShardID))
	require.Contains(t, out, "table version:")

	futureStartMS := time.Now().Add(5 * time.Minute).UnixMilli()
	out, code, err = runStatestoreCLI(t, baseArgs(
		"--json",
		"admin", "add-epoch",
		"--shards", fmt.Sprintf("%d", runShardID),
		"--start-ms", fmt.Sprintf("%d", futureStartMS),
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	tbl = cluster.Table{}
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	require.GreaterOrEqual(t, len(tbl.Epochs), 3)
	lastEpoch := tbl.Epochs[len(tbl.Epochs)-1]
	require.Equal(t, futureStartMS, lastEpoch.StartMS)
	require.Equal(t, []cluster.WeightedShard{{ShardID: runShardID, Weight: 1}}, lastEpoch.Shards)

	// 5. admin remove-node: fails on live node holding replicas, succeeds on empty registered node (text & JSON)
	_, code, err = runStatestoreCLI(t, baseArgs("admin", "remove-node", "--node", origPrimary)...)
	require.Error(t, err)
	require.NotEqual(t, 0, code)

	for _, emptyID := range []string{"cli-empty-1", "cli-empty-2"} {
		proposeOnLeader(t, stores, cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: cluster.NodeRow{
				ID:            emptyID,
				Addr:          "127.0.0.1:19991",
				AZ:            "az-a",
				BootID:        emptyID + "-boot",
				FormatVersion: max(tbl.MinFormatVersion, 1),
			},
		})
	}

	out, code, err = runStatestoreCLI(t, baseArgs("admin", "remove-node", "--node", "cli-empty-1")...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, "node:           cli-empty-1")
	require.Contains(t, out, "removed:        yes")
	require.Contains(t, out, "table version:")

	out, code, err = runStatestoreCLI(t, baseArgs("--json", "admin", "remove-node", "--node", "cli-empty-2")...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	tbl = cluster.Table{}
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	emptyRow, ok := tbl.Node("cli-empty-2")
	require.True(t, ok)
	require.True(t, emptyRow.Removed)

	// 6. admin force-remove-member & admin force-elect (including --allow-data-loss)
	idemShardID := tbl.IdemShardIDs[0]
	var idemPrimary, idemFollower string
	require.Eventually(t, func() bool {
		cur := currentLeaderTable(stores)
		if cur == nil {
			return false
		}
		idemRow, ok := cur.Shard(idemShardID)
		if !ok || len(idemRow.Replicas) != 2 || len(idemRow.InSync) != 2 || len(idemRow.Expanding) != 0 {
			return false
		}
		idemPrimary = idemRow.Primary
		idemFollower = ""
		for _, id := range idemRow.InSync {
			if id != idemRow.Primary {
				idemFollower = id
				break
			}
		}
		return idemFollower != ""
	}, 10*time.Second, 25*time.Millisecond)

	out, code, err = runStatestoreCLI(t, baseArgs(
		"admin", "force-remove-member",
		"--shard", fmt.Sprintf("%d", idemShardID),
		"--node", idemFollower,
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, fmt.Sprintf("shard:          %d (idem)", idemShardID))
	require.Contains(t, out, "in sync:        "+idemPrimary)
	require.Contains(t, out, "table version:")

	out, code, err = runStatestoreCLI(t, baseArgs(
		"--json",
		"admin", "force-elect",
		"--shard", fmt.Sprintf("%d", idemShardID),
		"--node", idemPrimary,
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	tbl = cluster.Table{}
	require.NoError(t, json.Unmarshal([]byte(out), &tbl))
	idemRow, ok := tbl.Shard(idemShardID)
	require.True(t, ok)
	require.Equal(t, idemPrimary, idemRow.Primary)

	out, code, err = runStatestoreCLI(t, baseArgs(
		"admin", "force-elect",
		"--shard", fmt.Sprintf("%d", idemShardID),
		"--node", idemFollower,
		"--allow-data-loss",
	)...)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, "primary:        "+idemFollower)
	require.Contains(t, out, "allow data loss: yes")
	require.Contains(t, out, "table version:")

	// 7. Parent root --json flag propagates to admin subcommands too.
	var parentBuf bytes.Buffer
	parent := &cli.Command{
		Name:   "inngest",
		Writer: &parentBuf,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "json"},
		},
		Commands: []*cli.Command{
			Command(),
		},
	}
	err = parent.Run(context.Background(), []string{
		"inngest", "--json", "statestore",
		"--seeds", targetAddr,
		"--auth-token", token,
		"admin", "drain", "--node", follower.NodeID(), "--clear",
	})
	require.NoError(t, err)
	tbl = cluster.Table{}
	require.NoError(t, json.Unmarshal(parentBuf.Bytes(), &tbl))
	nRow, ok = tbl.Node(follower.NodeID())
	require.True(t, ok)
	require.False(t, nRow.Drain)
}

// TestAdminClearDegradedRecoversStuckThreeNodeRF3Cluster verifies that an
// already-degraded 3-node RF=3 cluster (with a shard stuck at 2/3 InSync and
// the degraded node not ready) recovers back to 3/3 InSync and ready after
// running `inngest statestore admin clear-degraded --node <id>`.
func TestAdminClearDegradedRecoversStuckThreeNodeRF3Cluster(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	const token = "cli-rf3-recover-token"

	nodeIDs := []string{"rf3-n1", "rf3-n2", "rf3-n3"}
	azs := []string{"az-a", "az-b", "az-c"}
	rpcAddrs := make([]string, len(nodeIDs))
	raftAddrs := make([]string, len(nodeIDs))
	peers := make([]clusterfx.PeerConfig, len(nodeIDs))
	for i, id := range nodeIDs {
		rpcAddrs[i] = reserveLocalTCPAddr(t)
		raftAddrs[i] = reserveLocalTCPAddr(t)
		peers[i] = clusterfx.PeerConfig{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     rpcAddrs[i],
			AZ:       azs[i],
			Voter:    true,
		}
	}

	stores := make([]*clusterfx.Store, len(nodeIDs))
	for i, id := range nodeIDs {
		s, err := clusterfx.New(clusterfx.Config{
			NodeID:            id,
			AZ:                azs[i],
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "",
			DataDir:           t.TempDir(),
			Peers:             peers,
			ShardCount:        1,
			IdemShardCount:    1,
			ReplicationFactor: 3,
			BootstrapExpect:   len(nodeIDs),
			KeyTTL:            24 * time.Hour,
			Security:          clusterfx.SecurityConfig{AuthToken: token},
			Observability:     clusterfx.ObservabilityConfig{Metrics: clusterfx.MetricsNone},
			Admission:         clusterfx.AdmissionConfig{DisableDiskAdmission: true},
			Tuning: clusterfx.TuningConfig{
				KVUseMemEngine: true,
				ReportInterval: 50 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				DrainTimeout:   2 * time.Second,
				EngineOpts:     smallEngineOptsForCLI(),
				TuneRaft:       fastRaftForCLI,
			},
			Logger: logger.VoidLogger(),
		})
		require.NoError(t, err)
		stores[i] = s
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range stores {
			s.CutDrain()
		}
		for _, s := range stores {
			_ = s.Stop(stopCtx)
		}
	})
	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
	}
	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "store %s did not become ready", s.NodeID())
	}

	var leader *clusterfx.Store
	storesByID := make(map[string]*clusterfx.Store, len(stores))
	for _, s := range stores {
		storesByID[s.NodeID()] = s
		if s.RaftCoordinator().IsLeader() {
			leader = s
		}
	}
	require.NotNil(t, leader)

	tbl := leader.Coordinator().Table()
	runShardID := tbl.RunShardIDs[0]
	sr, ok := tbl.Shard(runShardID)
	require.True(t, ok)
	require.Len(t, sr.InSync, 3)

	// Pick a non-primary replica, shrink it out of InSync, and mark it Degraded=true
	// (simulating an existing 3-node RF=3 cluster already stuck in quarantine).
	var victimID string
	for _, id := range sr.InSync {
		if id != sr.Primary {
			victimID = id
			break
		}
	}
	require.NotEmpty(t, victimID)
	victimStore := storesByID[victimID]

	proposeOnLeader(t, stores, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   victimID,
		Degraded: new(true),
	})

	curTbl := waitLeaderTable(t, stores)
	sr, _ = curTbl.Shard(runShardID)
	proposeOnLeader(t, stores, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        runShardID,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		NodeID:         victimID,
	})

	// Confirm the shard stays stuck at 2/3 InSync and victim is not ready while Degraded.
	require.Never(t, func() bool {
		curTbl := currentLeaderTable(stores)
		if curTbl == nil {
			return false
		}
		cur, ok := curTbl.Shard(runShardID)
		return ok && slices.Contains(cur.InSync, victimID)
	}, 600*time.Millisecond, 50*time.Millisecond, "degraded peer must not rejoin InSync while Degraded=true")
	require.NotEqual(t, "ready", victimStore.ReadyStatus().Status)

	// Clear Degraded via the CLI targeting a non-leader follower address.
	out, code, err := runStatestoreCLI(t,
		"--node-addr", victimStore.AdvertiseAddr(),
		"--auth-token", token,
		"admin", "clear-degraded", "--node", victimID,
	)
	require.NoError(t, err, "out=%s", out)
	require.Zero(t, code)
	require.Contains(t, out, "node:           "+victimID)
	require.Contains(t, out, "degraded:       no")

	// The 3-node RF=3 cluster automatically catches up and returns to 3/3 InSync and ready.
	require.Eventually(t, func() bool {
		curTbl := currentLeaderTable(stores)
		if curTbl == nil {
			return false
		}
		cur, ok := curTbl.Shard(runShardID)
		if !ok || len(cur.InSync) != 3 || !slices.Contains(cur.InSync, victimID) || len(cur.Expanding) != 0 {
			return false
		}
		return victimStore.ReadyStatus().Status == "ready"
	}, 15*time.Second, 50*time.Millisecond, "cleared 3-node RF=3 peer must recover to 3/3 InSync and ready")
}
