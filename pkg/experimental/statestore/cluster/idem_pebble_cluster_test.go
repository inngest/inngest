package cluster_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestIdemPebbleClusterEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodeIDs := []string{"n1", "n2", "n3"}
	azs := []string{"az-a", "az-b", "az-c"}

	dataDirs := make(map[string]string, len(nodeIDs))
	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*cluster.Node, len(nodeIDs))
	bootSeq := make(map[string]int, len(nodeIDs))

	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, len(nodeIDs))

	for _, id := range nodeIDs {
		dataDirs[id] = t.TempDir()
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(rpcCtx, msgID, payload)
		})
		require.NoError(t, err)
		transports[id] = tr
		addrs[id] = addr
		defer func(tr *tcp.Transport) { _ = tr.Close() }(tr)
	}

	initNodes := make([]cluster.NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		bootSeq[id] = 1
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: fmt.Sprintf("%s-boot-%d", id, bootSeq[id]),
			Voter:  true,
		}
	}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            3,
		NumRunShards:  0,
		NumIdemShards: 2,
		LeaseTTLMS:    (1500 * time.Millisecond).Milliseconds(),
		MaxDriftMS:    (50 * time.Millisecond).Milliseconds(),
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:        clk,
		LeaseTTL:     1500 * time.Millisecond,
		MaxDrift:     50 * time.Millisecond,
		StepInterval: 50 * time.Millisecond,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			handlerMu.RLock()
			n := nodes[fromNodeID]
			handlerMu.RUnlock()
			if n == nil {
				return cluster.ErrNotPrimary
			}
			return n.SendTransferPrimary(callCtx, fromNodeID, shardID, toNodeID, expectedTerm)
		},
		PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			handlerMu.RLock()
			n := nodes[primaryNodeID]
			handlerMu.RUnlock()
			if n == nil {
				return cluster.ErrNotPrimary
			}
			return n.SendPrimaryShrink(callCtx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
		},
	})
	ctrl.Start(ctx)
	defer ctrl.Stop()

	startNode := func(i int, id string) {
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:               id,
			Addr:                 addrs[id],
			AZ:                   azs[i],
			BootID:               fmt.Sprintf("%s-boot-%d", id, bootSeq[id]),
			Voter:                true,
			RF:                   3,
			DataDir:              dataDirs[id],
			Clock:                clk,
			Coordinator:          coord,
			Controller:           ctrl,
			Transport:            transports[id],
			ReportInterval:       100 * time.Millisecond,
			AckTimeout:           400 * time.Millisecond,
			KeyTTL:               24 * time.Hour,
			IdemPebbleCacheBytes:    32 << 20,
			IdemPebbleMemTableBytes: 2 << 20,
			IdemMinBlockCacheBytes:  8 << 20,
		})
		require.NoError(t, err)
		handlerMu.Lock()
		nodes[id] = node
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
		require.NoError(t, node.Start(ctx))
	}

	stopNode := func(id string) {
		handlerMu.Lock()
		n := nodes[id]
		handlers[id] = nil
		nodes[id] = nil
		handlerMu.Unlock()
		if n != nil {
			require.NoError(t, n.Close())
		}
	}

	for i, id := range nodeIDs {
		startNode(i, id)
	}
	defer func() {
		for _, id := range nodeIDs {
			stopNode(id)
		}
	}()

	waitAllOpenAndInSync := func(label string, wantInSync int) {
		waitUntil(t, 20*time.Second, label, func() bool {
			tbl := coord.Table()
			if tbl == nil || len(tbl.Shards) != 2 {
				return false
			}
			for _, sr := range tbl.Shards {
				if sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < wantInSync {
					return false
				}
				handlerMu.RLock()
				p := nodes[sr.Primary]
				handlerMu.RUnlock()
				if p == nil {
					return false
				}
				rep := p.Replica(sr.ShardID)
				if rep == nil || !rep.IsOpen() {
					return false
				}
			}
			return true
		})
	}

	waitAllOpenAndInSync("initial 3-node idem pebble cluster open and RF=3 in-sync", 3)

	// 1. Verify every mounted IdemStore is Pebble-backed with chunked FileSnapshotStore ("idem-pebble/1").
	tbl := coord.Table()
	for _, sr := range tbl.Shards {
		require.Equal(t, cluster.ShardKindIdem, sr.Kind)
		for _, id := range nodeIDs {
			idem := nodes[id].IdemStore(sr.ShardID)
			require.NotNil(t, idem, "node %s missing idem shard %d", id, sr.ShardID)
			require.Equal(t, cluster.IdemPebbleSnapshotEngineTag, idem.FileSnapshotStore().SnapshotEngineTag(), "disk-backed node %s shard %d must use Pebble FileSnapshotStore", id, sr.ShardID)
		}
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	defer func() { _ = clientTr.Close() }()
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   clientTr,
		Coordinator: coord,
		Clock:       clk,
		Seeds:       []string{addrs["n1"], addrs["n2"], addrs["n3"]},
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	claimRPC := func(acct, key string, runID ulid.ULID) cluster.IdemClaimResp {
		t.Helper()
		var lastErr error
		for range 20 {
			cur := coord.Table()
			sr, ok := cur.RouteIdem(acct, key)
			require.True(t, ok)
			nr, ok := cur.Node(sr.Primary)
			require.True(t, ok)
			reqBytes := cluster.EncodeIdemClaimReq(cluster.IdemClaimReq{
				Header: cluster.ClientHeader{
					ShardID:      sr.ShardID,
					TableVersion: cur.Version,
				},
				AccountID: acct,
				IdemKey:   key,
				RunID:     runID,
			})
			_, respBytes, callErr := clientTr.Call(ctx, nr.Addr, cluster.MsgIdemClaim, reqBytes)
			if callErr != nil {
				lastErr = callErr
				time.Sleep(25 * time.Millisecond)
				continue
			}
			resp, decErr := cluster.DecodeIdemClaimResp(respBytes)
			require.NoError(t, decErr)
			if wErr := cluster.DecodeWireError(resp.Err); wErr != nil {
				lastErr = wErr
				time.Sleep(25 * time.Millisecond)
				continue
			}
			return resp
		}
		t.Fatalf("claimRPC(%s, %s) failed after retries: %v", acct, key, lastErr)
		return cluster.IdemClaimResp{}
	}

	// 2. Claim 200 idempotency keys across both shards and verify duplicate-claim & lookup semantics.
	const numKeys = 200
	expected := make(map[string]ulid.ULID, numKeys+40)
	for i := range numKeys {
		key := fmt.Sprintf("idem-pebble-key-%04d", i)
		runID := ulid.Make()
		res := claimRPC("acct-1", key, runID)
		require.Equal(t, cluster.IdemClaimCreated, res.Status)
		require.Equal(t, runID, res.RunID)
		expected[key] = runID

		// Duplicate claim returns IdemClaimExists with original RunID.
		dupRes := claimRPC("acct-1", key, ulid.Make())
		require.Equal(t, cluster.IdemClaimExists, dupRes.Status)
		require.Equal(t, runID, dupRes.RunID)
	}

	// 3. Reclaim shared WAL on all nodes to flush committed entries to Pebble SSTs
	// and verify no monolithic idem.snap file was written.
	for _, id := range nodeIDs {
		_, err := nodes[id].ReclaimSharedWAL()
		require.NoError(t, err)
		for _, sr := range tbl.Shards {
			idemDir := filepath.Join(dataDirs[id], fmt.Sprintf("shard-%d", sr.ShardID), "idem")
			_, statErr := os.Stat(filepath.Join(idemDir, "idem.snap"))
			require.ErrorIs(t, statErr, os.ErrNotExist, "Pebble-backed idem shard must not write monolithic idem.snap")
		}
	}

	// 4. Crash & restart a primary node on its existing DataDir, verifying failover AND durable recovery.
	tbl = coord.Table()
	var shard0 cluster.ShardRow
	for _, sr := range tbl.Shards {
		shard0 = sr
		break
	}
	origPrimary := shard0.Primary
	origPrimaryIdx := slices.Index(nodeIDs, origPrimary)
	require.GreaterOrEqual(t, origPrimaryIdx, 0)

	stopNode(origPrimary)

	// Wait for failover to a new primary for shard0.
	waitUntil(t, 10*time.Second, "failover after stopping origPrimary", func() bool {
		cur := coord.Table()
		sr, ok := cur.Shard(shard0.ShardID)
		if !ok || sr.Primary == "" || sr.Primary == origPrimary || sr.MinCommittedTerm < sr.Term {
			return false
		}
		handlerMu.RLock()
		p := nodes[sr.Primary]
		handlerMu.RUnlock()
		return p != nil && p.Replica(sr.ShardID) != nil && p.Replica(sr.ShardID).IsOpen()
	})

	// Write additional keys while origPrimary is down.
	for i := numKeys; i < numKeys+30; i++ {
		key := fmt.Sprintf("idem-pebble-key-%04d", i)
		runID := ulid.Make()
		res := claimRPC("acct-1", key, runID)
		require.Equal(t, cluster.IdemClaimCreated, res.Status)
		expected[key] = runID
	}

	// Restart origPrimary on same DataDir (crash recovery + catchup).
	bootSeq[origPrimary]++
	startNode(origPrimaryIdx, origPrimary)
	waitAllOpenAndInSync("restarted node rejoins RF=3 in-sync", 3)

	// 5. Wipe a follower's DataDir completely and restart it with a fresh BootID
	// so it MUST execute full chunked idem-pebble/1 FileSnapshotStore catchup from the primary!
	tbl = coord.Table()
	freshNode := ""
	for _, id := range nodeIDs {
		isPrimaryAnywhere := false
		for _, sr := range tbl.Shards {
			if sr.Primary == id {
				isPrimaryAnywhere = true
				break
			}
		}
		if !isPrimaryAnywhere {
			freshNode = id
			break
		}
	}
	if freshNode == "" {
		for _, id := range nodeIDs {
			if id != tbl.Shards[shard0.ShardID].Primary {
				freshNode = id
				break
			}
		}
	}
	freshIdx := slices.Index(nodeIDs, freshNode)
	require.GreaterOrEqual(t, freshIdx, 0)

	stopNode(freshNode)
	// Issue writes targeting every Idem shard so primaries immediately detect
	// the stopped follower and shrink it out of InSync.
	for i := range 8 {
		k := fmt.Sprintf("idem-pebble-trigger-shrink-%02d", i)
		rid := ulid.Make()
		res := claimRPC("acct-1", k, rid)
		require.Equal(t, cluster.IdemClaimCreated, res.Status)
		expected[k] = rid
	}
	waitUntil(t, 10*time.Second, "freshNode removed from InSync after stop", func() bool {
		cur := coord.Table()
		for _, sr := range cur.Shards {
			if slices.Contains(sr.InSync, freshNode) {
				return false
			}
		}
		return true
	})

	// Write a post-stop key and reclaim WAL on surviving nodes so the wiped
	// follower must transfer a full chunked Pebble checkpoint snapshot.
	postKey := "idem-pebble-post-wipe-key"
	postRunID := ulid.Make()
	res := claimRPC("acct-1", postKey, postRunID)
	require.Equal(t, cluster.IdemClaimCreated, res.Status)
	expected[postKey] = postRunID

	for _, id := range nodeIDs {
		if id == freshNode {
			continue
		}
		_, err := nodes[id].ReclaimSharedWAL()
		require.NoError(t, err)
	}

	// Replace freshNode's DataDir with a brand-new empty directory and restart it.
	dataDirs[freshNode] = t.TempDir()
	bootSeq[freshNode]++
	startNode(freshIdx, freshNode)

	waitAllOpenAndInSync("wiped follower completes chunked idem-pebble/1 catchup and rejoins RF=3", 3)

	// 6. Transfer primary of EVERY Idem shard to freshNode and verify ALL keys survive via client.LookupKey!
	tbl = coord.Table()
	for _, sr := range tbl.Shards {
		if sr.Primary == freshNode {
			continue
		}
		err := nodes[sr.Primary].SendTransferPrimary(ctx, sr.Primary, sr.ShardID, freshNode, sr.Term)
		require.NoError(t, err, "transfer shard %d primary %s -> %s", sr.ShardID, sr.Primary, freshNode)
	}
	waitUntil(t, 10*time.Second, "freshNode is open primary on all idem shards", func() bool {
		cur := coord.Table()
		for _, sr := range cur.Shards {
			if sr.Primary != freshNode || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[freshNode].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})

	for key, wantRunID := range expected {
		got, err := client.LookupKey(ctx, record.GlobalKeyRef{
			Namespace: "acct-1",
			Key:       key,
		}, nil)
		require.NoError(t, err, "lookup %s", key)
		require.Equal(t, record.TTLKeyExists, got.Status, "key=%s", key)
		require.Equal(t, wantRunID, got.Value, "key=%s", key)
	}
}
