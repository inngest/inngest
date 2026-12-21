package cluster

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestReplicatorRF1DurabilityUnderWALDelay verifies that RF=1 primaries (both
// IdemStore and KVShard) always force synchronous WAL durability even when
// WALDelay > 0, so acknowledged writes survive an immediate simulated power
// loss without calling WAL.Flush, while RF>=2 primaries continue to allow
// buffered primary WAL group-commit.
func TestReplicatorRF1DurabilityUnderWALDelay(t *testing.T) {
	t.Run("IdemStore_RF1_WALDelay50ms_PowerLossRecovery", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_769_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		const (
			nodeID   = "n-rf1-idem"
			nodeAddr = "n-rf1-idem:9000"
			bootID   = "boot-rf1-idem-1"
		)
		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{{
				ID:         nodeID,
				Addr:       nodeAddr,
				AZ:         "az-a",
				BootID:     bootID,
				Voter:      true,
				ShardKinds: NewShardKindSet(ShardKindIdem),
			}},
			RF:            1,
			NumRunShards:  0,
			NumIdemShards: 1,
			LeaseTTLMS:    (24 * time.Hour).Milliseconds(),
		})
		require.NoError(t, err)

		dataDir := t.TempDir()
		walFS := sim.NewSimFS(sim.NewRand(8801))
		node, err := NewNode(NodeConfig{
			NodeID:        nodeID,
			Addr:          nodeAddr,
			AZ:            "az-a",
			BootID:        bootID,
			Voter:         true,
			RF:            1,
			ShardKinds:    NewShardKindSet(ShardKindIdem),
			DataDir:       dataDir,
			WALFS:         walFS,
			WALDelay:      50 * time.Millisecond,
			DisableLZ4WAL: true,
			Clock:         clk,
			Coordinator:   coord,
			Transport:     mt.Client(nodeAddr),
			KeyTTL:        24 * time.Hour,
		})
		require.NoError(t, err)
		mt.Register(nodeAddr, node.HandleRPC)
		require.NoError(t, node.Start(ctx))

		var sid uint32
		tbl := coord.Table()
		for id := range tbl.Shards {
			sid = id
		}
		require.NotZero(t, sid)

		require.Eventually(t, func() bool {
			rep := node.Replica(sid)
			return rep != nil && rep.IsOpen()
		}, 5*time.Second, 5*time.Millisecond)

		require.True(t, node.WALCoordinator().IsAutoSync(sid), "RF=1 primary shard must enable WAL auto-sync")

		idem := node.IdemStore(sid)
		require.NotNil(t, idem)

		runID := idemTestRun(42)
		got, st, err := idem.Claim(ctx, "acct-rf1", "key-rf1", runID, time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		require.Equal(t, runID, got)

		committed := idem.CommittedLSN()
		durable := node.WALCoordinator().WAL().ShardDurableLSN(sid)
		require.GreaterOrEqual(t, durable, committed, "RF=1 acknowledged write must be durable in primary WAL immediately")

		// Simulate immediate power-loss crash BEFORE closing/flushing the live WAL.
		walFS.Crash(sim.PowerLossDropAll)
		_ = node.Close()

		// Reopen WAL + IdemStore from crashed disk and verify the write survived.
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc2 := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = wc2.Close() }()

		recovered, err := NewIdemStore(IdemStoreConfig{
			ShardID:        sid,
			Clock:          clk,
			WALCoord:       wc2,
			DefaultTTL:     24 * time.Hour,
			PebbleDir:      filepath.Join(dataDir, "shard-1", "idem"),
			CommitTracking: false,
			StartFenced:    false,
		})
		require.NoError(t, err)
		defer func() { _ = recovered.Close() }()

		recRun, recSt := recovered.Lookup("acct-rf1", "key-rf1")
		require.Equal(t, IdemClaimExists, recSt, "RF=1 acknowledged IdemStore write must survive power-loss crash")
		require.Equal(t, runID, recRun)
	})

	t.Run("KVShard_RF1_WALDelay50ms_PowerLossRecovery", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_769_001_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		const (
			nodeID   = "n-rf1-kv"
			nodeAddr = "n-rf1-kv:9000"
			bootID   = "boot-rf1-kv-1"
		)
		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{{
				ID:         nodeID,
				Addr:       nodeAddr,
				AZ:         "az-a",
				BootID:     bootID,
				Voter:      true,
				ShardKinds: NewShardKindSet(ShardKindKV),
			}},
			RF:           1,
			NumRunShards: 0,
			NumKVShards:  1,
			LeaseTTLMS:   (24 * time.Hour).Milliseconds(),
		})
		require.NoError(t, err)

		walFS := sim.NewSimFS(sim.NewRand(8802))
		node, err := NewNode(NodeConfig{
			NodeID:        nodeID,
			Addr:          nodeAddr,
			AZ:            "az-a",
			BootID:        bootID,
			Voter:         true,
			RF:            1,
			ShardKinds:    NewShardKindSet(ShardKindKV),
			DataDir:       t.TempDir(),
			WALFS:         walFS,
			WALDelay:      50 * time.Millisecond,
			DisableLZ4WAL: true,
			Clock:         clk,
			Coordinator:   coord,
			Transport:     mt.Client(nodeAddr),
			KeyTTL:        24 * time.Hour,
		})
		require.NoError(t, err)
		mt.Register(nodeAddr, node.HandleRPC)
		require.NoError(t, node.Start(ctx))

		var sid uint32
		tbl := coord.Table()
		for id := range tbl.Shards {
			sid = id
		}
		require.NotZero(t, sid)

		require.Eventually(t, func() bool {
			rep := node.Replica(sid)
			return rep != nil && rep.IsOpen()
		}, 5*time.Second, 5*time.Millisecond)

		require.True(t, node.WALCoordinator().IsAutoSync(sid), "RF=1 KV primary shard must enable WAL auto-sync")

		kvs := node.KVShard(sid)
		require.NotNil(t, kvs)

		k := kvTestKey(t, kvstore.KindValue, "rf1-kv", "durable-key")
		kvTbl := kvs.TableForKey(tbl, k)
		require.NotNil(t, kvTbl)
		_, err = kvTbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("durable-val")})
		require.NoError(t, err)

		committed := kvs.CommittedLSN()
		durable := node.WALCoordinator().WAL().ShardDurableLSN(sid)
		require.GreaterOrEqual(t, durable, committed, "RF=1 acknowledged KV write must be durable in primary WAL immediately")

		walFS.Crash(sim.PowerLossDropAll)
		_ = node.Close()

		// Reopen WAL + KVGroup from crashed disk and verify the write survived.
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc2 := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = wc2.Close() }()

		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()

		recovered, err := OpenKVGroup(KVGroupConfig{
			GroupID:        sid,
			Clock:          clk,
			WALCoord:       wc2,
			MemDB:          mp.DBForGroup(sid),
			CommitTracking: false,
			StartFenced:    false,
		})
		require.NoError(t, err)
		defer func() { _ = recovered.Close() }()

		recTbl := recovered.TableForKey(tbl, k)
		require.NotNil(t, recTbl)
		_, gotVal, err := recTbl.Get(ctx, k, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("durable-val"), gotVal, "RF=1 acknowledged KV write must survive power-loss crash")
	})

	t.Run("RF2_PrimaryStaysBufferedUntilShrunkToRF1", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_769_002_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true, ShardKinds: NewShardKindSet(ShardKindIdem)},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true, ShardKinds: NewShardKindSet(ShardKindIdem)},
			},
			RF:            2,
			NumRunShards:  0,
			NumIdemShards: 1,
			LeaseTTLMS:    (24 * time.Hour).Milliseconds(),
		})
		require.NoError(t, err)

		walFS1 := sim.NewSimFS(sim.NewRand(8811))
		walFS2 := sim.NewSimFS(sim.NewRand(8812))
		dataDir1 := t.TempDir()
		dataDir2 := t.TempDir()
		makeNode := func(id, az, boot, dataDir string, fs *sim.SimFS) *Node {
			n, nErr := NewNode(NodeConfig{
				NodeID:        id,
				Addr:          id + ":9000",
				AZ:            az,
				BootID:        boot,
				Voter:         true,
				RF:            2,
				ShardKinds:    NewShardKindSet(ShardKindIdem),
				DataDir:       dataDir,
				WALFS:         fs,
				WALDelay:      50 * time.Millisecond,
				DisableLZ4WAL: true,
				Clock:         clk,
				Coordinator:   coord,
				Transport:     mt.Client(id + ":9000"),
				KeyTTL:        24 * time.Hour,
			})
			require.NoError(t, nErr)
			mt.Register(id+":9000", n.HandleRPC)
			return n
		}
		n1 := makeNode("n1", "az-a", "b1", dataDir1, walFS1)
		n2 := makeNode("n2", "az-b", "b2", dataDir2, walFS2)
		defer func() { _ = n2.Close() }()
		require.NoError(t, n1.Start(ctx))
		require.NoError(t, n2.Start(ctx))

		var sid uint32
		for id := range coord.Table().Shards {
			sid = id
		}
		require.NotZero(t, sid)

		nodes := map[string]*Node{"n1": n1, "n2": n2}
		fsMap := map[string]*sim.SimFS{"n1": walFS1, "n2": walFS2}
		dirMap := map[string]string{"n1": dataDir1, "n2": dataDir2}

		var primID, folID string
		require.Eventually(t, func() bool {
			clk.Advance(20 * time.Millisecond)
			sr, ok := coord.Table().Shard(sid)
			if !ok || len(sr.InSync) != 2 {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			primID = sr.Primary
			for _, id := range sr.InSync {
				if id != primID {
					folID = id
				}
			}
			return true
		}, 5*time.Second, 5*time.Millisecond)

		primNode := nodes[primID]
		require.False(t, primNode.WALCoordinator().IsAutoSync(sid), "RF>=2 primary with WALDelay>0 must keep buffered primary WAL enabled")

		// Shrink follower out of InSync -> RF=1 degraded primary must switch to IsAutoSync == true.
		sr, _ := coord.Table().Shard(sid)
		require.NoError(t, primNode.Replica(sid).ProposeShrinkMember(ctx, folID, sr.Term, sr.Epoch))

		require.Eventually(t, func() bool {
			return primNode.WALCoordinator().IsAutoSync(sid)
		}, 5*time.Second, 5*time.Millisecond, "shrinking InSync to RF=1 must enable WAL auto-sync")

		// Write at degraded RF=1 and verify immediate power-loss durability.
		runID := idemTestRun(99)
		_, st, err := primNode.IdemStore(sid).Claim(ctx, "acct-deg", "key-deg", runID, time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		require.GreaterOrEqual(t, primNode.WALCoordinator().WAL().ShardDurableLSN(sid), primNode.IdemStore(sid).CommittedLSN())

		fsMap[primID].Crash(sim.PowerLossDropAll)
		_ = primNode.Close()
		_ = nodes[folID].Close()

		wRec, err := wal.Open(fsMap[primID], wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wcRec := wal.NewNodeWALCoordinator(wRec, clk)
		defer func() { _ = wcRec.Close() }()

		recStore, err := NewIdemStore(IdemStoreConfig{
			ShardID:        sid,
			Clock:          clk,
			WALCoord:       wcRec,
			DefaultTTL:     24 * time.Hour,
			PebbleDir:      filepath.Join(dirMap[primID], "shard-1", "idem"),
			CommitTracking: false,
			StartFenced:    false,
		})
		require.NoError(t, err)
		defer func() { _ = recStore.Close() }()

		gotRun, gotSt := recStore.Lookup("acct-deg", "key-deg")
		require.Equal(t, IdemClaimExists, gotSt)
		require.Equal(t, runID, gotRun)
	})
}

// TestReplicatorRF1TransitionRaceFlushesPrimaryWAL tests the exact Layer-2
// transition races where a write was staged with forceSync=false while
// InSync had 2 nodes right before InSync shrank to 1 node (RF=1).
func TestReplicatorRF1TransitionRaceFlushesPrimaryWAL(t *testing.T) {
	t.Run("ShrinkBeforeOnMutationFlushesPrimaryWAL", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_769_010_000, 0))
		const shardID uint32 = 9101

		walFS := sim.NewSimFS(sim.NewRand(8901))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(50*time.Millisecond))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = wc.Close() }()

		mt := NewMemTransport(clk)
		// Follower drops/delays all batches so it never acks.
		blockPeer := make(chan struct{})
		defer close(blockPeer)
		mt.Register("f1:9000", func(rCtx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
			select {
			case <-blockPeer:
				return 0, nil, ErrNotPrimary
			case <-rCtx.Done():
				return 0, nil, rCtx.Err()
			}
		})

		tail := NewTail(0, 0)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:     shardID,
			NodeID:      "p",
			Epoch:       1,
			Term:        1,
			Replicas:    []string{"p", "f1"},
			InSync:      []string{"p", "f1"},
			Clock:       clk,
			Transport:   mt.Client("p:9000"),
			Tail:        tail,
			WAL:         w,
			SetAutoSync: func(v bool) { wc.SetShardAutoSync(shardID, v) },
			ResolveAddr: func(id string) string { return id + ":9000" },
		})
		defer rep.Stop()

		require.False(t, wc.IsAutoSync(shardID), "RF=2 replicator must leave auto-sync disabled")

		// Stage a record with forceSync=false BEFORE shrinking InSync 2 -> 1.
		rec := wal.Record{
			Type:    wal.RecUpdateMeta,
			ShardID: shardID,
			Term:    1,
			Payload: encodeIdemWALPayload(idemWALOpClaim, "acct-race", "k-race-1", idemTestRun(701), clk.NowMS()+time.Hour.Milliseconds()),
		}
		sa, err := w.AppendStagedSync(rec, false)
		require.NoError(t, err)
		rec.LSN = sa.LSN
		rec.Term = sa.Term
		rec.PrefixHash = sa.PrefixHash
		require.Less(t, w.ShardDurableLSN(shardID), rec.LSN, "record must start buffered (undurable) before transition")

		// Shrink InSync from [p, f1] to [p] BEFORE OnMutationWithLocalSync runs!
		rep.UpdateMembers(2, 1, []string{"p", "f1"}, []string{"p"}, nil)
		require.True(t, wc.IsAutoSync(shardID), "shrinking to RF=1 must enable auto-sync")

		// waitLocal calls WaitDurable(sa), which returns nil immediately because sa
		// was staged with forceSync=false. OnMutationWithLocalSync MUST detect
		// actualDurable < rec.LSN at RF=1 and flush primary WAL before committing!
		err = rep.OnMutationWithLocalSync(ctx, rec, func() error {
			return w.WaitDurable(sa)
		})
		require.NoError(t, err)
		require.GreaterOrEqual(t, rep.CommittedLSN(), rec.LSN)
		require.GreaterOrEqual(t, w.ShardDurableLSN(shardID), rec.LSN, "RF=1 commit MUST NOT return before primary WAL is durable")

		// Verify power-loss crash recovery without calling WAL.Flush.
		walFS.Crash(sim.PowerLossDropAll)
		_ = wc.Close()
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w2.Close() }()
		require.GreaterOrEqual(t, w2.ShardDurableLSN(shardID), rec.LSN, "flushed RF=1 record must survive power-loss crash")
	})

	t.Run("ShrinkWhileBlockedInWaitCommittedFlushesPrimaryWAL", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_769_020_000, 0))
		const shardID uint32 = 9102

		walFS := sim.NewSimFS(sim.NewRand(8902))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(50*time.Millisecond))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = wc.Close() }()

		mt := NewMemTransport(clk)
		peerReached := make(chan struct{}, 1)
		blockPeer := make(chan struct{})
		defer close(blockPeer)
		mt.Register("f1:9000", func(rCtx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
			select {
			case peerReached <- struct{}{}:
			default:
			}
			select {
			case <-blockPeer:
				return 0, nil, ErrNotPrimary
			case <-rCtx.Done():
				return 0, nil, rCtx.Err()
			}
		})

		tail := NewTail(0, 0)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:     shardID,
			NodeID:      "p",
			Epoch:       1,
			Term:        1,
			Replicas:    []string{"p", "f1"},
			InSync:      []string{"p", "f1"},
			Clock:       clk,
			Transport:   mt.Client("p:9000"),
			Tail:        tail,
			WAL:         w,
			SetAutoSync: func(v bool) { wc.SetShardAutoSync(shardID, v) },
			ResolveAddr: func(id string) string { return id + ":9000" },
		})
		defer rep.Stop()

		rec := wal.Record{
			Type:    wal.RecUpdateMeta,
			ShardID: shardID,
			Term:    1,
			Payload: encodeIdemWALPayload(idemWALOpClaim, "acct-race", "k-race-2", idemTestRun(702), clk.NowMS()+time.Hour.Milliseconds()),
		}
		sa, err := w.AppendStagedSync(rec, false)
		require.NoError(t, err)
		rec.LSN = sa.LSN
		rec.Term = sa.Term
		rec.PrefixHash = sa.PrefixHash
		require.Less(t, w.ShardDurableLSN(shardID), rec.LSN)

		// Start OnMutationWithLocalSync while InSync=[p, f1]. waitLocal returns nil
		// immediately (buffered primary) and caller blocks in WaitCommitted waiting
		// on stalled f1.
		mutDone := make(chan error, 1)
		go func() {
			mutDone <- rep.OnMutationWithLocalSync(ctx, rec, func() error {
				return w.WaitDurable(sa)
			})
		}()

		select {
		case <-peerReached:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for replicator to contact f1")
		}
		// Still uncommitted and undurable while f1 is in InSync and stalled.
		require.Zero(t, rep.CommittedLSN())
		require.Less(t, w.ShardDurableLSN(shardID), rec.LSN)

		// Now shrink f1 out of InSync -> RF=1! WaitCommitted must wake, flush
		// primary WAL, and only then commit & return nil.
		rep.UpdateMembers(2, 1, []string{"p", "f1"}, []string{"p"}, nil)

		select {
		case mErr := <-mutDone:
			require.NoError(t, mErr)
		case <-time.After(2 * time.Second):
			t.Fatal("OnMutationWithLocalSync did not complete after shrinking InSync to RF=1")
		}

		require.GreaterOrEqual(t, rep.CommittedLSN(), rec.LSN)
		require.GreaterOrEqual(t, w.ShardDurableLSN(shardID), rec.LSN, "RF=1 commit after shrink MUST flush primary WAL")

		// Verify power-loss crash recovery without calling WAL.Flush.
		walFS.Crash(sim.PowerLossDropAll)
		_ = wc.Close()
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w2.Close() }()
		require.GreaterOrEqual(t, w2.ShardDurableLSN(shardID), rec.LSN)

		// Also verify Pebble-backed IdemStore recovers the exact key from the crashed WAL.
		wc2 := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = wc2.Close() }()
		recStore, err := NewIdemStore(IdemStoreConfig{
			ShardID:    shardID,
			Clock:      clk,
			WALCoord:   wc2,
			DefaultTTL: 24 * time.Hour,
			PebbleDir:  filepath.Join(t.TempDir(), "idem-rf1-rec"),
		})
		require.NoError(t, err)
		defer func() { _ = recStore.Close() }()
		gotRun, gotSt := recStore.Lookup("acct-race", "k-race-2")
		require.Equal(t, IdemClaimExists, gotSt)
		require.Equal(t, idemTestRun(702), gotRun)
	})
}
