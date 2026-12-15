package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func setSimFSUsedTarget(t *testing.T, fs *sim.SimFS, fillerName string, capBytes, targetUsedBytes int64) {
	t.Helper()
	_ = fs.Remove(fillerName)
	free, total, ok := fs.DiskSpace()
	require.True(t, ok)
	require.Equal(t, uint64(capBytes), total)
	curUsed := capBytes - int64(free)
	need := targetUsedBytes - curUsed
	if need <= 0 {
		return
	}
	f, err := fs.Open(fillerName)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	buf := bytes.Repeat([]byte{0x5A}, int(need))
	_, err = f.Pwrite(buf, 0)
	require.NoError(t, err)
	require.NoError(t, f.Fdatasync())
}

func assertOverloadReason(t *testing.T, err error, want shard.OverloadReason, label string) {
	t.Helper()
	require.Error(t, err, "%s: expected overload error", label)
	oe, ok := shard.IsOverload(err)
	require.True(t, ok, "%s: expected *shard.OverloadError, got %T (%v)", label, err, err)
	require.Equal(t, want, oe.Reason, "%s: unexpected overload reason (%v)", label, err)
	// Verify KV never masks disk_full or wal_pending as kvstore.ErrOverlayFull.
	if want == shard.OverloadDiskFull || want == shard.OverloadWALPending {
		require.False(t, errors.Is(err, kvstore.ErrOverlayFull),
			"%s: %s must not be masked as kvstore.ErrOverlayFull", label, want)
	}
}

func newStage7FourEngineNode(
	t *testing.T,
	ctx context.Context,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	walDelay time.Duration,
	walMaxPending int64,
	diskRejectPct, diskRecoverPct int,
	diskProbeInterval time.Duration,
) (*Node, *Client, *MemCoordinator, *Table, uint32, uint32, uint32, uint32) {
	t.Helper()

	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const addr = "127.0.0.1:19201"

	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:            "n1",
			Addr:          addr,
			AZ:            "az-a",
			BootID:        "n1-boot-1",
			Voter:         true,
			FormatVersion: CurrentFormatVersion,
		},
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		RF:             1,
		LeaseTTLMS:     30_000,
		NumRunShards:   1,
		NumIdemShards:  1,
		NumKVShards:    1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	require.Len(t, tbl.RunShardIDs, 1)
	require.Len(t, tbl.IdemShardIDs, 1)
	require.Len(t, tbl.KVShardIDs, 1)
	require.Len(t, tbl.QueueShardIDs, 1)

	runSID := tbl.RunShardIDs[0]
	idemSID := tbl.IdemShardIDs[0]
	kvSID := tbl.KVShardIDs[0]
	queueSID := tbl.QueueShardIDs[0]

	node, err := NewNode(NodeConfig{
		NodeID:                     "n1",
		Addr:                       addr,
		AZ:                         "az-a",
		BootID:                     "n1-boot-1",
		Voter:                      true,
		RF:                         1,
		Clock:                      clk,
		Coordinator:                coord,
		Transport:                  mt.Client(addr),
		WALFS:                      walFS,
		ShardFSFactory:             makeStage6SimShardFSFactory(7100),
		WALSegmentBytes:            64 << 10,
		WALDelay:                   walDelay,
		WALMaxPendingBytes:         walMaxPending,
		DisableLZ4WAL:              true,
		DiskRejectUsedPct:          diskRejectPct,
		DiskRecoverUsedPct:         diskRecoverPct,
		DiskProbeInterval:          diskProbeInterval,
		ReportInterval:             10 * time.Second, // keep diskProbeLoop cleanly isolated while lease (30s) stays open
		KeyTTL:                     24 * time.Hour,
		RunArenaBytes:              8 << 20,
		RunMaxRuns:                 512,
		RunIndexSprigs:             4,
		RunMaintInterval:           -1,
		KVUseMemEngine:             true,
		KVCommitPersistInterval:    25 * time.Millisecond,
		KVCommitPersistMinInterval: 5 * time.Millisecond,
		QueueUseMemCold:            true,
		QueueUseMemColdIndex:       true,
		QueueLeaderInterval:        50 * time.Millisecond,
		QueueMaintInterval:         200 * time.Millisecond,
		EngineOpts:                 []engine.Option{engine.WithMaxOverflowBytes(8 << 20)},
	})
	require.NoError(t, err)
	mt.Register(addr, node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	require.NoError(t, node.Start(ctx))
	require.Eventually(t, func() bool {
		for _, sid := range []uint32{runSID, idemSID, kvSID, queueSID} {
			rep := node.Replica(sid)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		if qs := node.QueueShard(queueSID); qs == nil || qs.ReadyHub().IsResyncing() {
			return false
		}
		return true
	}, 5*time.Second, 5*time.Millisecond, "all 4 engine primaries must open")

	client, err := NewClient(ClientConfig{
		Coordinator: coord,
		Transport:   mt.Client("client-1"),
		Seeds:       []string{addr},
		Clock:       clk,
		MaxRetries:  1,
	})
	require.NoError(t, err)
	_, err = client.RefreshTable(ctx)
	require.NoError(t, err)

	return node, client, coord, tbl, runSID, idemSID, kvSID, queueSID
}

func callIdemClaimRPC(ctx context.Context, node *Node, tbl *Table, idemSID uint32, acct, key string, runID ulid.ULID) error {
	sr, ok := tbl.Shard(idemSID)
	if !ok {
		return fmt.Errorf("missing idem shard %d", idemSID)
	}
	reqBytes := EncodeIdemClaimReq(IdemClaimReq{
		Header: ClientHeader{
			ShardID:      idemSID,
			Epoch:        sr.Epoch,
			TableVersion: tbl.Version,
		},
		AccountID: acct,
		IdemKey:   key,
		RunID:     runID,
	})
	respID, respBytes, err := node.HandleRPC(ctx, MsgIdemClaim, reqBytes)
	if err != nil {
		return err
	}
	if respID != MsgIdemClaim {
		return fmt.Errorf("unexpected idem claim resp id %d", respID)
	}
	resp, err := DecodeIdemClaimResp(respBytes)
	if err != nil {
		return err
	}
	if resp.Err.Code != WireErrNone {
		if resp.Err.Code != WireErrOverloaded {
			return fmt.Errorf("expected WireErrOverloaded, got code=%d (%s)", resp.Err.Code, resp.Err.Msg)
		}
		return DecodeWireError(resp.Err)
	}
	return nil
}

func TestStage7DiskFullSafetyValveAllFourEnginesAndHysteresis(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const walCapBytes int64 = 1 << 20 // 1 MiB simulated WAL disk
	const fillerFile = "sim_disk_filler.bin"
	const probeInterval = 500 * time.Millisecond

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7001))
	walFS.SetCapacityLimit(walCapBytes)

	node, client, _, tbl, runSID, idemSID, kvSID, queueSID := newStage7FourEngineNode(
		t, ctx, clk, walFS, 0, DefaultWALMaxPendingBytes, 90, 85, probeInterval,
	)

	var tenant [32]byte
	tenant[0] = 1
	var groupScope, groupID [16]byte
	binary.BigEndian.PutUint64(groupScope[8:], 77)
	groupID[15] = 9
	ptr := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L4: groupScope},
		BucketVer: 1,
		BucketID:  1,
	}

	makeKVKey := func(name string) kvstore.Key {
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "stage7", name)
		require.NoError(t, err)
		return k
	}

	// 0. Baseline writes on all 4 engines succeed before disk pressure.
	require.False(t, node.WALCoordinator().DiskFull())
	baselineRunID := ulid.MustNew(uint64(clk.NowMS()), nil)
	_, err := client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     baselineRunID,
		Meta:   record.RecordMeta{ID: baselineRunID},
		Events: [][]byte{[]byte("baseline-run")},
	})
	require.NoError(t, err)
	require.NoError(t, callIdemClaimRPC(ctx, node, tbl, idemSID, "acct-1", "idem-base", baselineRunID))
	_, err = client.KVSet(ctx, kvstore.SetReq{Key: makeKVKey("kv-base"), Value: []byte("v0"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("q-base"),
		GroupID: groupID,
		AtMS:    clk.NowMS(),
		Payload: []byte("q0"),
	})
	require.NoError(t, err)

	// 1. Fill SimFS past 90% used (~92%) and let SimClock advance hit diskProbeLoop.
	setSimFSUsedTarget(t, walFS, fillerFile, walCapBytes, (walCapBytes*92)/100)
	clk.Advance(probeInterval)
	require.Eventually(t, func() bool {
		return node.WALCoordinator().DiskFull()
	}, 2*time.Second, 2*time.Millisecond, "diskProbeLoop must latch diskFull=true after SimClock advances by DiskProbeInterval")

	// Shared WAL must NOT be halted.
	require.False(t, node.WALCoordinator().WAL().Halted(), "disk admission must NOT halt shared WAL")

	// Primary client writes on ALL 4 ENGINES fail immediately with OverloadDiskFull
	// both directly and over client RPC (WireErrOverloaded).
	checkAllFourRejected := func(phase string, seq uint64) {
		t.Helper()
		rid := ulid.MustNew(uint64(clk.NowMS())+seq, nil)

		// (a) Run engine — direct + client RPC.
		_, runErr := node.Engine(runSID).CreateRecord(ctx, record.CreateRecordReq{
			ID:     rid,
			Meta:   record.RecordMeta{ID: rid},
			Events: [][]byte{[]byte("reject-run")},
		})
		assertOverloadReason(t, runErr, shard.OverloadDiskFull, phase+" run direct")

		_, runRPCErr := client.CreateRecord(ctx, record.CreateRecordReq{
			ID:     rid,
			Meta:   record.RecordMeta{ID: rid},
			Events: [][]byte{[]byte("reject-run-rpc")},
		})
		assertOverloadReason(t, runRPCErr, shard.OverloadDiskFull, phase+" run rpc")

		// (b) Idem engine — direct + RPC (WireErrOverloaded).
		_, _, idemErr := node.IdemStore(idemSID).Claim(ctx, "acct-1", fmt.Sprintf("idem-%s-%d", phase, seq), rid, time.Hour)
		assertOverloadReason(t, idemErr, shard.OverloadDiskFull, phase+" idem direct")

		idemRPCErr := callIdemClaimRPC(ctx, node, tbl, idemSID, "acct-1", fmt.Sprintf("idem-rpc-%s-%d", phase, seq), rid)
		assertOverloadReason(t, idemRPCErr, shard.OverloadDiskFull, phase+" idem rpc")

		// (c) KV engine — direct + client RPC (must NOT be masked as ErrOverlayFull).
		kvDirectErr := node.KVShard(kvSID).WithTable(func(kt *kvengine.Table) error {
			_, setErr := kt.Set(ctx, kvstore.SetReq{
				Key:   makeKVKey(fmt.Sprintf("kv-direct-%s-%d", phase, seq)),
				Value: []byte("reject-kv"),
				TTL:   time.Hour,
			})
			return setErr
		})
		assertOverloadReason(t, kvDirectErr, shard.OverloadDiskFull, phase+" kv direct")

		_, kvRPCErr := client.KVSet(ctx, kvstore.SetReq{
			Key:   makeKVKey(fmt.Sprintf("kv-rpc-%s-%d", phase, seq)),
			Value: []byte("reject-kv-rpc"),
			TTL:   time.Hour,
		})
		assertOverloadReason(t, kvRPCErr, shard.OverloadDiskFull, phase+" kv rpc")

		// (d) Queue engine — direct + client RPC.
		qDirectErr := node.QueueShard(queueSID).WithTable(func(qt *queueengine.Table) error {
			_, enqErr := qt.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "q-direct-%s-%d", phase, seq),
				GroupID: groupID,
				AtMS:    clk.NowMS(),
				Payload: []byte("reject-q"),
			})
			return enqErr
		})
		assertOverloadReason(t, qDirectErr, shard.OverloadDiskFull, phase+" queue direct")

		_, qRPCErr := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "q-rpc-%s-%d", phase, seq),
			GroupID: groupID,
			AtMS:    clk.NowMS(),
			Payload: []byte("reject-q-rpc"),
		})
		assertOverloadReason(t, qRPCErr, shard.OverloadDiskFull, phase+" queue rpc")
	}

	checkAllFourRejected("above90", 10)

	// 2. Recovery & maintenance operations are NOT blocked while diskFull == true.
	require.True(t, node.WALCoordinator().DiskFull())

	// (a) Run FlushRun succeeds while diskFull == true.
	require.NoError(t, node.Engine(runSID).FlushRun(baselineRunID), "FlushRun must succeed while diskFull")

	// (b) ReclaimSharedWAL succeeds while diskFull == true.
	_, err = node.ReclaimSharedWAL()
	require.NoError(t, err, "ReclaimSharedWAL must succeed while diskFull")

	// (c) Follower AppendTermBarrier, ApplyReplicated, and TruncateWAL all succeed
	// on the SAME diskFull NodeWALCoordinator!
	const followerSID uint32 = 909
	followerIdem, err := NewIdemStore(IdemStoreConfig{
		ShardID:        followerSID,
		Clock:          clk,
		WALCoord:       node.WALCoordinator(),
		DefaultTTL:     time.Hour,
		CommitTracking: true,
		StartFenced:    true,
	})
	require.NoError(t, err)
	defer func() { _ = followerIdem.Close() }()

	// AppendTermBarrier succeeds while diskFull == true.
	barrierLSN, err := followerIdem.AppendTermBarrier(1)
	require.NoError(t, err, "AppendTermBarrier must succeed while diskFull")
	require.Equal(t, uint64(1), barrierLSN)
	followerIdem.SetCommittedLSN(barrierLSN)
	require.NoError(t, followerIdem.FlushPendingReplicated())
	followerIdem.UnfenceFollower(1)

	// ApplyReplicated succeeds while diskFull == true (uncommitted LSN 2).
	_, _, _, prevHash := followerIdem.WALState()
	rec2 := wal.Record{
		Type:    wal.RecUpdateMeta,
		ShardID: followerSID,
		Term:    1,
		LSN:     2,
		Payload: encodeIdemWALPayload(idemWALOpClaim, "acct-f", "k-f", baselineRunID, clk.NowMS()+60_000),
	}
	rec2.PrefixHash = wal.NextPrefixHash(prevHash, rec2.Term, rec2.LSN, rec2.Type, rec2.Payload)
	require.NoError(t, followerIdem.ApplyReplicatedWithCommit([]wal.Record{rec2}, barrierLSN),
		"follower ApplyReplicatedWithCommit must succeed while diskFull")

	// Fence + TruncateWAL succeeds while diskFull == true.
	_, _, _, err = followerIdem.Fence()
	require.NoError(t, err)
	require.NoError(t, followerIdem.TruncateWAL(1, barrierLSN, prevHash),
		"TruncateWAL must succeed while diskFull")
	require.False(t, node.WALCoordinator().WAL().Halted())

	// 3. 90% / 85% hysteresis: free disk to 87% used -> STILL rejected!
	setSimFSUsedTarget(t, walFS, fillerFile, walCapBytes, (walCapBytes*87)/100)
	clk.Advance(probeInterval)
	// Wait one report/probe cycle to ensure probe actually ran.
	require.Eventually(t, func() bool {
		free, total, _ := node.WALCoordinator().DiskSpaceSnapshot()
		return total == uint64(walCapBytes) && free >= uint64((walCapBytes*12)/100)
	}, 2*time.Second, 2*time.Millisecond)
	require.True(t, node.WALCoordinator().DiskFull(), "87% used must stay diskFull (hysteresis band 85..90%)")
	checkAllFourRejected("hysteresis87", 20)

	// Free disk to <= 84% used (75%) -> probe clears diskFull -> all 4 engines succeed again!
	setSimFSUsedTarget(t, walFS, fillerFile, walCapBytes, (walCapBytes*75)/100)
	clk.Advance(probeInterval)
	require.Eventually(t, func() bool {
		return !node.WALCoordinator().DiskFull()
	}, 2*time.Second, 2*time.Millisecond, "diskProbeLoop must clear diskFull below 85% used")

	recovRunID := ulid.MustNew(uint64(clk.NowMS())+100, nil)
	_, err = client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     recovRunID,
		Meta:   record.RecordMeta{ID: recovRunID},
		Events: [][]byte{[]byte("recovered-run")},
	})
	require.NoError(t, err, "Run CreateRecord must recover after disk drops below 85%")
	require.NoError(t, callIdemClaimRPC(ctx, node, tbl, idemSID, "acct-1", "idem-recovered", recovRunID),
		"Idem Claim must recover after disk drops below 85%")
	_, err = client.KVSet(ctx, kvstore.SetReq{Key: makeKVKey("kv-recovered"), Value: []byte("v-ok"), TTL: time.Hour})
	require.NoError(t, err, "KV Set must recover after disk drops below 85%")
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("q-recovered"),
		GroupID: groupID,
		AtMS:    clk.NowMS(),
		Payload: []byte("q-ok"),
	})
	require.NoError(t, err, "Queue Enqueue must recover after disk drops below 85%")
}

func TestStage7WALPendingBytesCapAllFourEngines(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7201))

	// Tiny WALMaxPendingBytes (4 KiB) with long WALDelay so buffered writes stay
	// pending until explicitly flushed.
	const maxPending int64 = 4 << 10
	node, client, _, tbl, runSID, idemSID, kvSID, queueSID := newStage7FourEngineNode(
		t, ctx, clk, walFS, 10*time.Second, maxPending, 0, 0, 500*time.Millisecond,
	)
	require.Equal(t, maxPending, node.WALCoordinator().MaxWALPendingBytes())

	// Pause WAL flush by appending a buffered record > maxPending on an unused
	// shard ID (auto-sync off) while WALDelay=10s holds it in the WAL buffer.
	_, err := node.WALCoordinator().WAL().Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 9999,
		Term:    1,
		Payload: bytes.Repeat([]byte("P"), int(maxPending)+512),
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, node.WALCoordinator().WALPendingBytes(), maxPending)

	var tenant [32]byte
	tenant[0] = 2
	var groupScope, groupID [16]byte
	binary.BigEndian.PutUint64(groupScope[8:], 88)
	groupID[15] = 3
	ptr := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L4: groupScope},
		BucketVer: 1,
		BucketID:  1,
	}
	kvKey, err := kvstore.NewKey(tenant, kvstore.KindValue, "stage7-wal", "k1")
	require.NoError(t, err)
	rid := ulid.MustNew(uint64(clk.NowMS())+1, nil)

	// Primary writes on all 4 engines reject with OverloadWALPending.
	_, err = client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     rid,
		Meta:   record.RecordMeta{ID: rid},
		Events: [][]byte{[]byte("pending-run")},
	})
	assertOverloadReason(t, err, shard.OverloadWALPending, "run wal_pending rpc")

	err = callIdemClaimRPC(ctx, node, tbl, idemSID, "acct-1", "idem-pending", rid)
	assertOverloadReason(t, err, shard.OverloadWALPending, "idem wal_pending rpc")

	_, err = client.KVSet(ctx, kvstore.SetReq{Key: kvKey, Value: []byte("pending-kv"), TTL: time.Hour})
	assertOverloadReason(t, err, shard.OverloadWALPending, "kv wal_pending rpc")

	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("q-pending"),
		GroupID: groupID,
		AtMS:    clk.NowMS(),
		Payload: []byte("pending-q"),
	})
	assertOverloadReason(t, err, shard.OverloadWALPending, "queue wal_pending rpc")

	// Verify shard.Runtime admission reject counters incremented.
	_, walRejRun := node.Engine(runSID).Runtime().AdmissionRejectCounts()
	_, walRejIdem := node.IdemStore(idemSID).Runtime().AdmissionRejectCounts()
	_, walRejKV := node.KVShard(kvSID).Runtime().AdmissionRejectCounts()
	_, walRejQueue := node.QueueShard(queueSID).Runtime().AdmissionRejectCounts()
	require.Positive(t, walRejRun)
	require.Positive(t, walRejIdem)
	require.Positive(t, walRejKV)
	require.Positive(t, walRejQueue)

	// Resume flush -> WALPendingBytes drops to 0 -> writes succeed on all 4 engines!
	require.NoError(t, node.WALCoordinator().WAL().Flush())
	require.Zero(t, node.WALCoordinator().WALPendingBytes())

	_, err = client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     rid,
		Meta:   record.RecordMeta{ID: rid},
		Events: [][]byte{[]byte("ok-run")},
	})
	require.NoError(t, err)
	require.NoError(t, callIdemClaimRPC(ctx, node, tbl, idemSID, "acct-1", "idem-ok", rid))
	_, err = client.KVSet(ctx, kvstore.SetReq{Key: kvKey, Value: []byte("ok-kv"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("q-ok"),
		GroupID: groupID,
		AtMS:    clk.NowMS(),
		Payload: []byte("ok-q"),
	})
	require.NoError(t, err)
}

func TestStage7ENOSPCStillHaltsWALCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	const walCapBytes int64 = 512 << 10
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7301))
	walFS.SetCapacityLimit(walCapBytes)

	node, client, _, _, _, _, _, _ := newStage7FourEngineNode(
		t, ctx, clk, walFS, 0, DefaultWALMaxPendingBytes, 90, 85, 500*time.Millisecond,
	)
	require.False(t, node.WALCoordinator().DiskFull())
	require.False(t, node.WALCoordinator().WAL().Halted())

	// Bypass admission by filling the entire remaining SimFS capacity to 100%
	// externally BEFORE the next probe tick fires.
	setSimFSUsedTarget(t, walFS, "external_hog.bin", walCapBytes, walCapBytes)
	require.False(t, node.WALCoordinator().DiskFull(), "admission latch has not probed yet")

	// Next WAL write must hit ENOSPC and cleanly halt the shared WAL.
	rid := ulid.MustNew(uint64(clk.NowMS())+1, nil)
	_, err := client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     rid,
		Meta:   record.RecordMeta{ID: rid},
		Events: [][]byte{bytes.Repeat([]byte("X"), 4096)},
	})
	require.Error(t, err)
	require.True(t, node.WALCoordinator().WAL().Halted(), "ENOSPC must halt the shared WAL as last line of defense")
	require.Error(t, node.WALCoordinator().WAL().HaltErr())

	// Subsequent writes return wal.ErrWALHalted.
	_, err2 := node.WALCoordinator().WAL().Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("after-halt"),
	})
	require.ErrorIs(t, err2, wal.ErrWALHalted)
}
