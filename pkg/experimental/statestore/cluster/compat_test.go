package cluster

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func mustDecodeClusterHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func goldenClusterULID(seed byte) ulid.ULID {
	var id ulid.ULID
	for i := range id {
		id[i] = seed + byte(i)
	}
	return id
}

// Frozen binary and JSON compatibility fixtures for pkg/statestore/cluster.
const (
	goldenIdemDiskSnapHex = "534d44490103000000000000002a0000000000000008070605040302010200000006000000616363742d61060000006b2d6c697665101112131415161718191a1b1c1d1e1f80561cd08b0100000006000000616363742d62060000006b2d746f6d62202122232425262728292a2b2c2d2e2f004553d08b010000018fff0e9a"
	goldenIdemWireSnapHex = "4d454449010200000006000000616363742d61060000006b2d6c697665101112131415161718191a1b1c1d1e1f80561cd08b0100000006000000616363742d62060000006b2d746f6d62202122232425262728292a2b2c2d2e2f004553d08b01000001"

	goldenTableLegacyV1JSON = `{"version":2,"rf":2,"next_nonce":3,"next_shard_id":3,"nodes":{"node-1":{"id":"node-1","addr":"10.0.0.1:9001","az":"az-a","boot_id":"boot-1","voter":true,"weight":100},"node-2":{"id":"node-2","addr":"10.0.0.2:9001","az":"az-b","boot_id":"boot-2","voter":true,"weight":100}},"shards":{"1":{"shard_id":1,"kind":1,"nonce":1,"epoch":1,"term":1,"min_committed_term":1,"primary":"node-1","primary_boot_id":"boot-1","replicas":["node-1","node-2"],"in_sync":["node-1","node-2"]},"2":{"shard_id":2,"kind":2,"nonce":2,"epoch":1,"term":1,"min_committed_term":1,"primary":"node-2","primary_boot_id":"boot-2","replicas":["node-2","node-1"],"in_sync":["node-2","node-1"]}},"run_shard_ids":[1],"idem_shard_ids":[2],"idem_slots":[[2,4096]],"epochs":[{"epoch_id":1,"start_ms":1700000000000,"shards":[{"shard_id":1,"weight":100}]}]}`

	goldenTableMixedPoolJSON = `{"version":12,"rf":2,"lease_ttl_ms":10000,"max_drift_ms":500,"next_nonce":4,"next_shard_id":4,"max_leader_now_ms":1700000010000,"nodes":{"node-1":{"id":"node-1","addr":"10.0.0.1:9001","az":"az-a","boot_id":"boot-1b","prev_boot_id":"boot-1a","retired_boot_ids":["boot-1a"],"voter":true,"weight":100,"shard_kinds":6},"node-2":{"id":"node-2","addr":"10.0.0.2:9001","az":"az-b","boot_id":"boot-2a","voter":true,"degraded":true,"weight":100,"shard_kinds":14},"node-3":{"id":"node-3","addr":"10.0.0.3:9001","az":"az-c","boot_id":"boot-3a","drain":true,"weight":50,"shard_kinds":8}},"shards":{"1":{"shard_id":1,"kind":1,"nonce":1,"epoch":4,"term":3,"min_committed_term":2,"primary":"node-1","primary_boot_id":"boot-1b","replicas":["node-1","node-2"],"in_sync":["node-1"],"expanding":["node-2"],"pre_barrier_in_sync":["node-1","node-2"],"wait_lease_before_open":true},"2":{"shard_id":2,"kind":2,"nonce":2,"epoch":2,"term":2,"min_committed_term":2,"primary":"node-1","primary_boot_id":"boot-1b","replicas":["node-1","node-2"],"in_sync":["node-1","node-2"]},"3":{"shard_id":3,"kind":3,"nonce":3,"epoch":3,"term":2,"min_committed_term":2,"primary":"node-2","primary_boot_id":"boot-2a","replicas":["node-2","node-3"],"in_sync":["node-2"],"expanding":["node-3"]}},"run_shard_ids":[1],"idem_shard_ids":[2],"idem_slots":[[2,4096]],"kv_shard_ids":[3],"kv_slots":[[3,4096]],"epochs":[{"epoch_id":1,"start_ms":1700000000000,"shards":[{"shard_id":1,"weight":100}]}]}`

	goldenCmdInitJSON            = `{"type":"init","nodes":[{"id":"node-1","addr":"10.0.0.1:9001","az":"az-a","boot_id":"boot-1","voter":true,"weight":100,"shard_kinds":14}],"rf":1,"num_run_shards":2,"num_idem_shards":1,"num_kv_shards":1,"initial_epoch_start_ms":1700000000000,"lease_ttl_ms":10000,"max_drift_ms":500,"node":{"id":"","addr":"","az":"","boot_id":""}}`
	goldenCmdTransferPrimaryJSON = `{"type":"transfer_primary","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":3,"expected_epoch":4,"expected_term":2,"proposer_node_id":"node-1","proposer_boot_id":"boot-1","candidate_boot_id":"boot-2","from_node":"node-1","to_node":"node-2"}`
	goldenCmdExpandInSyncJSON    = `{"type":"expand_in_sync","node":{"id":"","addr":"","az":"","boot_id":""},"shard_id":3,"expected_epoch":4,"expected_term":2,"node_id":"node-2","proposer_node_id":"node-1","proposer_boot_id":"boot-1","candidate_boot_id":"boot-2"}`
	goldenCmdSetNodeDegradedJSON = `{"type":"set_node_degraded","node":{"id":"","addr":"","az":"","boot_id":""},"node_id":"node-2","degraded":true,"drain":false}`
)

func TestGoldenIdemSnapshots(t *testing.T) {
	run1 := goldenClusterULID(0x10)
	run2 := goldenClusterULID(0x20)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	exp1 := clk.NowMS() + time.Hour.Milliseconds()
	exp2 := clk.NowMS() + 2*time.Hour.Milliseconds()

	wantItems := []idemSnapItem{
		{
			mk: idemMapKey{accountID: "acct-a", key: "k-live"},
			ent: idemEntry{
				runID:       run1,
				expiresAtMS: exp1,
				tombstoned:  false,
			},
		},
		{
			mk: idemMapKey{accountID: "acct-b", key: "k-tomb"},
			ent: idemEntry{
				runID:       run2,
				expiresAtMS: exp2,
				tombstoned:  true,
			},
		},
	}

	t.Run("disk_IDMS", func(t *testing.T) {
		const (
			wantTerm   uint64 = 3
			wantLSN    uint64 = 42
			wantPrefix uint64 = 0x0102030405060708
		)

		encFS := sim.NewSimFS(sim.NewRand(101))
		encStore, err := NewIdemStore(IdemStoreConfig{
			ShardID:    10,
			Clock:      clk,
			SnapFS:     encFS,
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = encStore.Close() }()

		encStore.reclaimMu.Lock()
		encStore.applyMu.Lock()
		require.NoError(t, encStore.stageDiskSnapshotLocked(wantTerm, wantLSN, wantPrefix, wantItems))
		require.NoError(t, encStore.commitDiskSnapshotLocked())
		encStore.applyMu.Unlock()
		encStore.reclaimMu.Unlock()

		f, err := encFS.Open(idemSnapFilename)
		require.NoError(t, err)
		sz, err := f.Size()
		require.NoError(t, err)
		encoded := make([]byte, sz)
		_, err = f.Pread(encoded, 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		frozen := mustDecodeClusterHex(t, goldenIdemDiskSnapHex)
		decFS := sim.NewSimFS(sim.NewRand(102))
		df, err := decFS.Open(idemSnapFilename)
		require.NoError(t, err)
		_, err = df.Pwrite(frozen, 0)
		require.NoError(t, err)
		require.NoError(t, df.Fdatasync())
		require.NoError(t, df.Close())
		require.NoError(t, decFS.SyncDir())

		decStore, err := NewIdemStore(IdemStoreConfig{
			ShardID:    10,
			Clock:      clk,
			SnapFS:     decFS,
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = decStore.Close() }()

		decStore.applyMu.Lock()
		gotTerm, gotLSN, gotPrefix, gotItems, err := decStore.readDiskSnapshotFileLocked(idemSnapFilename)
		decStore.applyMu.Unlock()
		require.NoError(t, err)
		require.Equal(t, wantTerm, gotTerm)
		require.Equal(t, wantLSN, gotLSN)
		require.Equal(t, wantPrefix, gotPrefix)
		require.Equal(t, wantItems, gotItems)

		gotID1, st1 := decStore.Lookup("acct-a", "k-live")
		require.Equal(t, IdemClaimExists, st1)
		require.Equal(t, run1, gotID1)
		gotID2, st2 := decStore.Lookup("acct-b", "k-tomb")
		require.Equal(t, IdemClaimTombstone, st2)
		require.Equal(t, run2, gotID2)

		require.Equal(t, frozen, encoded)
	})

	t.Run("wire_IDEM", func(t *testing.T) {
		ctx := context.Background()
		srcStore, err := NewIdemStore(IdemStoreConfig{
			ShardID:    11,
			Clock:      clk,
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = srcStore.Close() }()

		_, st, err := srcStore.Claim(ctx, "acct-a", "k-live", run1, time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		_, st, err = srcStore.Claim(ctx, "acct-b", "k-tomb", run2, 2*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		require.NoError(t, srcStore.TombstoneWithRunID(ctx, "acct-b", "k-tomb", run2, exp2))

		encoded, err := srcStore.SnapshotUpTo(0)
		require.NoError(t, err)

		frozen := mustDecodeClusterHex(t, goldenIdemWireSnapHex)
		dstStore, err := NewIdemStore(IdemStoreConfig{
			ShardID:    11,
			Clock:      clk,
			SnapFS:     sim.NewSimFS(sim.NewRand(103)),
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = dstStore.Close() }()

		require.NoError(t, dstStore.Restore(frozen, 2, 10, 0xabcdef))
		gotID1, st1 := dstStore.Lookup("acct-a", "k-live")
		require.Equal(t, IdemClaimExists, st1)
		require.Equal(t, run1, gotID1)
		gotID2, st2 := dstStore.Lookup("acct-b", "k-tomb")
		require.Equal(t, IdemClaimTombstone, st2)
		require.Equal(t, run2, gotID2)

		reEncoded, err := dstStore.SnapshotUpTo(0)
		require.NoError(t, err)
		require.Equal(t, frozen, encoded)
		require.Equal(t, frozen, reEncoded)
	})
}

func TestGoldenTableJSON(t *testing.T) {
	t.Run("legacy_v1_pre_kv", func(t *testing.T) {
		tbl, err := DecodeTable([]byte(goldenTableLegacyV1JSON))
		require.NoError(t, err)
		require.Equal(t, uint64(2), tbl.Version)
		require.Equal(t, 2, tbl.RF)
		require.Equal(t, []uint32{1}, tbl.RunShardIDs)
		require.Equal(t, []uint32{2}, tbl.IdemShardIDs)
		require.Empty(t, tbl.KVShardIDs)

		n1, ok := tbl.Node("node-1")
		require.True(t, ok)
		require.Equal(t, ShardKindSet(0), n1.ShardKinds)
		require.True(t, n1.ShardKinds.Accepts(ShardKindRun))
		require.True(t, n1.ShardKinds.Accepts(ShardKindIdem))
		require.True(t, n1.ShardKinds.Accepts(ShardKindKV))

		runRow, ep, ok := tbl.RouteRun(ulid.MustNew(1_700_000_000_500, nil))
		require.True(t, ok)
		require.Equal(t, uint32(1), runRow.ShardID)
		require.Equal(t, uint64(1), ep.EpochID)

		idemRow, ok := tbl.RouteIdem("acct-a", "k1")
		require.True(t, ok)
		require.Equal(t, uint32(2), idemRow.ShardID)

		// Round-trip re-encode and decode must preserve every routing property.
		raw, err := tbl.MarshalBinary()
		require.NoError(t, err)
		roundTripped, err := DecodeTable(raw)
		require.NoError(t, err)
		require.Equal(t, tbl.Version, roundTripped.Version)
		require.Equal(t, tbl.Nodes, roundTripped.Nodes)
		require.Equal(t, tbl.Shards, roundTripped.Shards)
		require.Equal(t, tbl.RunShardIDs, roundTripped.RunShardIDs)
		require.Equal(t, tbl.IdemShardIDs, roundTripped.IdemShardIDs)
		require.Equal(t, tbl.KVShardIDs, roundTripped.KVShardIDs)
	})

	t.Run("mixed_pool_run_idem_kv", func(t *testing.T) {
		want := &Table{
			Version:        12,
			RF:             2,
			LeaseTTLMS:     10_000,
			MaxDriftMS:     500,
			NextNonce:      4,
			NextShardID:    4,
			MaxLeaderNowMS: 1_700_000_010_000,
			Nodes: map[string]NodeRow{
				"node-1": {
					ID:             "node-1",
					Addr:           "10.0.0.1:9001",
					AZ:             "az-a",
					BootID:         "boot-1b",
					PrevBootID:     "boot-1a",
					RetiredBootIDs: []string{"boot-1a"},
					Voter:          true,
					Weight:         100,
					ShardKinds:     NewShardKindSet(ShardKindRun, ShardKindIdem),
				},
				"node-2": {
					ID:         "node-2",
					Addr:       "10.0.0.2:9001",
					AZ:         "az-b",
					BootID:     "boot-2a",
					Voter:      true,
					Degraded:   true,
					Weight:     100,
					ShardKinds: NewShardKindSet(ShardKindRun, ShardKindIdem, ShardKindKV),
				},
				"node-3": {
					ID:         "node-3",
					Addr:       "10.0.0.3:9001",
					AZ:         "az-c",
					BootID:     "boot-3a",
					Drain:      true,
					Weight:     50,
					ShardKinds: NewShardKindSet(ShardKindKV),
				},
			},
			Shards: map[uint32]ShardRow{
				1: {
					ShardID:             1,
					Kind:                ShardKindRun,
					Nonce:               1,
					Epoch:               4,
					Term:                3,
					MinCommittedTerm:    2,
					Primary:             "node-1",
					PrimaryBootID:       "boot-1b",
					Replicas:            []string{"node-1", "node-2"},
					InSync:              []string{"node-1"},
					Expanding:           []string{"node-2"},
					PreBarrierInSync:    []string{"node-1", "node-2"},
					WaitLeaseBeforeOpen: true,
				},
				2: {
					ShardID:          2,
					Kind:             ShardKindIdem,
					Nonce:            2,
					Epoch:            2,
					Term:             2,
					MinCommittedTerm: 2,
					Primary:          "node-1",
					PrimaryBootID:    "boot-1b",
					Replicas:         []string{"node-1", "node-2"},
					InSync:           []string{"node-1", "node-2"},
				},
				3: {
					ShardID:          3,
					Kind:             ShardKindKV,
					Nonce:            3,
					Epoch:            3,
					Term:             2,
					MinCommittedTerm: 2,
					Primary:          "node-2",
					PrimaryBootID:    "boot-2a",
					Replicas:         []string{"node-2", "node-3"},
					InSync:           []string{"node-2"},
					Expanding:        []string{"node-3"},
				},
			},
			RunShardIDs:  []uint32{1},
			IdemShardIDs: []uint32{2},
			IdemSlots:    NewEvenSlotTable([]uint32{2}),
			KVShardIDs:   []uint32{3},
			KVSlots:      NewEvenSlotTable([]uint32{3}),
			Epochs: []PlacementEpoch{
				{
					EpochID: 1,
					StartMS: 1_700_000_000_000,
					Shards:  []WeightedShard{{ShardID: 1, Weight: 100}},
				},
			},
		}
		want.normalize()

		encoded, err := want.MarshalBinary()
		require.NoError(t, err)

		got, err := DecodeTable([]byte(goldenTableMixedPoolJSON))
		require.NoError(t, err)
		require.Equal(t, want, got)

		// Verify routing works on the decoded mixed-pool table.
		var tb [32]byte
		copy(tb[:], "tenant-golden")
		kvKey, err := kvstore.NewKey(tb, kvstore.KindValue, "ns", "k")
		require.NoError(t, err)
		kvRow, ok := got.RouteKVKey(kvKey)
		require.True(t, ok)
		require.Equal(t, uint32(3), kvRow.ShardID)

		reEncoded, err := got.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, goldenTableMixedPoolJSON, string(encoded))
		require.Equal(t, goldenTableMixedPoolJSON, string(reEncoded))
	})
}

func TestGoldenRaftCommandsJSON(t *testing.T) {
	boolTrue := true
	boolFalse := false

	cases := []struct {
		name       string
		want       Command
		frozenJSON string
	}{
		{
			name: "CmdInit",
			want: Command{
				Type: CmdInit,
				Nodes: []NodeRow{
					{
						ID:         "node-1",
						Addr:       "10.0.0.1:9001",
						AZ:         "az-a",
						BootID:     "boot-1",
						Voter:      true,
						Weight:     100,
						ShardKinds: NewShardKindSet(ShardKindRun, ShardKindIdem, ShardKindKV),
					},
				},
				RF:                  1,
				NumRunShards:        2,
				NumIdemShards:       1,
				NumKVShards:         1,
				InitialEpochStartMS: 1_700_000_000_000,
				LeaseTTLMS:          10_000,
				MaxDriftMS:          500,
			},
			frozenJSON: goldenCmdInitJSON,
		},
		{
			name: "CmdTransferPrimary",
			want: Command{
				Type:            CmdTransferPrimary,
				ShardID:         3,
				ExpectedEpoch:   4,
				ExpectedTerm:    2,
				FromNode:        "node-1",
				ToNode:          "node-2",
				ProposerNodeID:  "node-1",
				ProposerBootID:  "boot-1",
				CandidateBootID: "boot-2",
			},
			frozenJSON: goldenCmdTransferPrimaryJSON,
		},
		{
			name: "CmdExpandInSync",
			want: Command{
				Type:            CmdExpandInSync,
				ShardID:         3,
				ExpectedEpoch:   4,
				ExpectedTerm:    2,
				NodeID:          "node-2",
				ProposerNodeID:  "node-1",
				ProposerBootID:  "boot-1",
				CandidateBootID: "boot-2",
			},
			frozenJSON: goldenCmdExpandInSyncJSON,
		},
		{
			name: "CmdSetNodeDegraded",
			want: Command{
				Type:     CmdSetNodeDegraded,
				NodeID:   "node-2",
				Degraded: &boolTrue,
				Drain:    &boolFalse,
			},
			frozenJSON: goldenCmdSetNodeDegradedJSON,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := EncodeCommand(tc.want)
			require.NoError(t, err)

			got, err := DecodeCommand([]byte(tc.frozenJSON))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.frozenJSON, string(encoded))
		})
	}
}

func TestIdemCatchupSnapshotExceedsControlLane(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	node1Tr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
		ReadTimeout:           10 * time.Second,
		WriteTimeout:          10 * time.Second,
	})
	defer func() { _ = node1Tr.Close() }()

	node2Tr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
		ReadTimeout:           10 * time.Second,
		WriteTimeout:          10 * time.Second,
	})
	defer func() { _ = node2Tr.Close() }()

	var node1Rep, node2Rep atomic.Pointer[Replica]
	node1Addr, err := node1Tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		rep := node1Rep.Load()
		if rep == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return rep.HandleRPC(ctx, msgID, payload)
	})
	require.NoError(t, err)

	node2Addr, err := node2Tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		rep := node2Rep.Load()
		if rep == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return rep.HandleRPC(ctx, msgID, payload)
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "node-1", Addr: node1Addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: node2Addr, AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	require.Len(t, tbl.IdemShardIDs, 1)
	idemShardID := tbl.IdemShardIDs[0]

	row, ok := tbl.Shard(idemShardID)
	require.True(t, ok)
	primaryID := row.Primary
	followerID := "node-2"
	if primaryID == "node-2" {
		followerID = "node-1"
	}

	tblRF1, err := coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        idemShardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)

	makeNode := func(nodeID, addr, bootID string, tr *tcp.Transport, seed uint64) (*IdemStore, *Replica, *wal.NodeWALCoordinator, *sim.SimFS, *sim.SimFS) {
		walFS := sim.NewSimFS(sim.NewRand(seed))
		snapFS := sim.NewSimFS(sim.NewRand(seed + 100))
		w, wErr := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, wErr)
		wc := wal.NewNodeWALCoordinator(w, clk)
		st, sErr := NewIdemStore(IdemStoreConfig{
			ShardID:    idemShardID,
			Clock:      clk,
			WALCoord:   wc,
			SnapFS:     snapFS,
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, sErr)
		rep, rErr := NewReplica(ReplicaConfig{
			ShardID:     idemShardID,
			Kind:        ShardKindIdem,
			NodeID:      nodeID,
			BootID:      bootID,
			SelfAddr:    addr,
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Transport:   tr,
			IdemStore:   st,
		})
		require.NoError(t, rErr)
		return st, rep, wc, walFS, snapFS
	}

	pAddr, pBoot := node1Addr, "b1"
	pTr := node1Tr
	fAddr, fBoot := node2Addr, "b2"
	fTr := node2Tr
	if primaryID == "node-2" {
		pAddr, pBoot, pTr = node2Addr, "b2", node2Tr
		fAddr, fBoot, fTr = node1Addr, "b1", node1Tr
	}

	pStore, pRep, pWC, _, _ := makeNode(primaryID, pAddr, pBoot, pTr, 501)
	if primaryID == "node-1" {
		node1Rep.Store(pRep)
	} else {
		node2Rep.Store(pRep)
	}
	defer func() { pRep.Stop(); _ = pStore.Close(); _ = pWC.Close() }()

	require.NoError(t, pRep.ApplyTable(ctx, tblRF1))
	sent := pRep.OnReportSent()
	pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())

	// Populate enough idempotency claims and tombstones that the wire snapshot
	// strictly exceeds tcp.MaxSmallFrameBytes (256 KiB), forcing bulk-lane framing.
	const entryCount = 2600
	keyPad := string(bytes.Repeat([]byte("k"), 96))
	type entrySpec struct {
		acct       string
		key        string
		runID      ulid.ULID
		tombstoned bool
	}
	specs := make([]entrySpec, entryCount)
	baseTS := uint64(clk.NowMS())
	for i := range entryCount {
		acct := fmt.Sprintf("acct-%03d", i%16)
		key := fmt.Sprintf("idem-%05d-%s", i, keyPad)
		runID := ulid.MustNew(baseTS+uint64(i), nil)
		_, st, cErr := pStore.Claim(ctx, acct, key, runID, 2*time.Hour)
		require.NoError(t, cErr)
		require.Equal(t, IdemClaimCreated, st)
		tomb := i%7 == 0
		if tomb {
			require.NoError(t, pStore.TombstoneWithRunID(ctx, acct, key, runID, clk.NowMS()+2*time.Hour.Milliseconds()))
		}
		specs[i] = entrySpec{acct: acct, key: key, runID: runID, tombstoned: tomb}
	}

	primarySnap, err := pStore.SnapshotUpTo(0)
	require.NoError(t, err)
	require.Greater(t, len(primarySnap), tcp.MaxSmallFrameBytes,
		"expected idem snapshot (%d bytes) to exceed control-lane MaxSmallFrameBytes (%d)",
		len(primarySnap), tcp.MaxSmallFrameBytes)

	// Bring the fresh empty follower online after the primary has accumulated
	// >256 KiB of idempotency state so RunCatchup must transfer the full snapshot.
	fStore, fRep, fWC, fWALFS, fSnapFS := makeNode(followerID, fAddr, fBoot, fTr, 601)
	if followerID == "node-1" {
		node1Rep.Store(fRep)
	} else {
		node2Rep.Store(fRep)
	}
	defer func() { fRep.Stop(); _ = fStore.Close(); _ = fWC.Close() }()
	require.NoError(t, fRep.ApplyTable(ctx, tblRF1))
	require.Zero(t, fStore.AppliedLSN(), "fresh follower must start at LSN 0")

	beforeStats := fTr.Stats()
	catchupFS := sim.NewSimFS(sim.NewRand(701))
	require.NoError(t, fRep.RunCatchup(ctx, pAddr, catchupFS))
	afterStats := fTr.Stats()
	require.Greater(t, afterStats.BulkRequests, beforeStats.BulkRequests,
		"catchup start with >256 KiB idem snapshot must use bulk lane")
	require.GreaterOrEqual(t, afterStats.BytesRecv-beforeStats.BytesRecv, uint64(len(primarySnap)),
		"expected bulk-lane catchup to transfer at least %d snapshot bytes", len(primarySnap))
	require.Equal(t, beforeStats.Errors, afterStats.Errors, "bulk-lane catchup must complete without transport errors")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sr, ok := coord.Table().Shard(idemShardID)
		if ok && slices.Contains(sr.InSync, followerID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sr, ok := coord.Table().Shard(idemShardID)
	require.True(t, ok)
	require.Contains(t, sr.InSync, followerID)

	followerSnap, err := fStore.SnapshotUpTo(0)
	require.NoError(t, err)
	require.Equal(t, primarySnap, followerSnap, "follower snapshot must match primary byte-for-byte")

	for _, sp := range specs {
		gotID, st := fStore.Lookup(sp.acct, sp.key)
		if sp.tombstoned {
			require.Equal(t, IdemClaimTombstone, st, "key %s", sp.key)
		} else {
			require.Equal(t, IdemClaimExists, st, "key %s", sp.key)
		}
		require.Equal(t, sp.runID, gotID, "key %s", sp.key)
	}

	// Reopen the follower store from persisted idem.snap + WAL to verify durable recovery.
	fRep.Stop()
	require.NoError(t, fStore.Close())
	require.NoError(t, fWC.Close())

	reopenWAL, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	reopenWC := wal.NewNodeWALCoordinator(reopenWAL, clk)
	defer func() { _ = reopenWC.Close() }()
	reopened, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemShardID,
		Clock:      clk,
		WALCoord:   reopenWC,
		SnapFS:     fSnapFS,
		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()

	reopenedSnap, err := reopened.SnapshotUpTo(0)
	require.NoError(t, err)
	require.Equal(t, primarySnap, reopenedSnap, "reopened follower snapshot must match primary byte-for-byte")
}
