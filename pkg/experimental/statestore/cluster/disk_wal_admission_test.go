package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"sync"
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

func newFourEngineNode(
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
		ShardFSFactory:             makeSimShardFSFactory(7100),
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

func TestDiskFullSafetyValveAllFourEnginesAndHysteresis(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const walCapBytes int64 = 1 << 20 // 1 MiB simulated WAL disk
	const fillerFile = "sim_disk_filler.bin"
	const probeInterval = 500 * time.Millisecond

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7001))
	walFS.SetCapacityLimit(walCapBytes)

	node, client, _, tbl, runSID, idemSID, kvSID, queueSID := newFourEngineNode(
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
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "admission", name)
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
	requireAfterDiskProbe(t, clk, probeInterval, func() bool {
		return node.WALCoordinator().DiskFull()
	}, "diskProbeLoop must latch diskFull=true after SimClock advances by DiskProbeInterval")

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
	requireAfterDiskProbe(t, clk, probeInterval, func() bool {
		free, total, _ := node.WALCoordinator().DiskSpaceSnapshot()
		return total == uint64(walCapBytes) && free >= uint64((walCapBytes*12)/100)
	})
	require.True(t, node.WALCoordinator().DiskFull(), "87% used must stay diskFull (hysteresis band 85..90%)")
	checkAllFourRejected("hysteresis87", 20)

	// Free disk to <= 84% used (75%) -> probe clears diskFull -> all 4 engines succeed again!
	setSimFSUsedTarget(t, walFS, fillerFile, walCapBytes, (walCapBytes*75)/100)
	requireAfterDiskProbe(t, clk, probeInterval, func() bool {
		return !node.WALCoordinator().DiskFull()
	}, "diskProbeLoop must clear diskFull below 85% used")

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

func TestWALPendingBytesCapAllFourEngines(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7201))

	// Tiny WALMaxPendingBytes (4 KiB) with long WALDelay so buffered writes stay
	// pending until explicitly flushed.
	const maxPending int64 = 4 << 10
	node, client, _, tbl, runSID, idemSID, kvSID, queueSID := newFourEngineNode(
		t, ctx, clk, walFS, 10*time.Second, maxPending, 0, 0, 500*time.Millisecond,
	)
	require.Equal(t, maxPending, node.WALCoordinator().MaxWALPendingBytes())

	// Pause WAL flush by appending a buffered record > maxPending on an unused
	// shard ID (auto-sync off) while WALDelay=10s keeps it in the WAL buffer.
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
	kvKey, err := kvstore.NewKey(tenant, kvstore.KindValue, "admission-wal", "k1")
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

func TestENOSPCStillHaltsWALCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7301))
	walFS.SetCapacityLimit(512 << 10)

	// zero turns off disk admission.  with admission on, a probe from the
	// startup reclaim can reject the write before it reaches the full disk.
	node, client, _, _, _, _, _, _ := newFourEngineNode(
		t, ctx, clk, walFS, 0, DefaultWALMaxPendingBytes, 0, 0, 500*time.Millisecond,
	)
	require.False(t, node.WALCoordinator().WAL().Halted())

	// startup writes to the WAL can still run.  a limit below the current use
	// fails every later write, so those writes cannot leave free space behind.
	walFS.SetCapacityLimit(1)

	// Next WAL write must hit ENOSPC and cleanly halt the shared WAL.
	// a startup write can halt the WAL first.  the client then waits on the
	// sim clock before it retries.
	stopClock := make(chan struct{})
	var clockWG sync.WaitGroup
	clockWG.Go(func() {
		for {
			select {
			case <-stopClock:
				return
			case <-time.After(time.Millisecond):
				clk.Advance(10 * time.Millisecond)
			}
		}
	})
	rid := ulid.MustNew(uint64(clk.NowMS())+1, nil)
	_, err := client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     rid,
		Meta:   record.RecordMeta{ID: rid},
		Events: [][]byte{bytes.Repeat([]byte("X"), 4096)},
	})
	close(stopClock)
	clockWG.Wait()
	require.Error(t, err)
	require.True(t, node.WALCoordinator().WAL().Halted(), "ENOSPC must halt the shared WAL as last line of defense")
	require.ErrorContains(t, node.WALCoordinator().WAL().HaltErr(), "no space left")
	_, overloaded := shard.IsOverload(err)
	require.False(t, overloaded, "admission rejected the write before it reached the disk: %v", err)

	// Subsequent writes return wal.ErrWALHalted.
	_, err2 := node.WALCoordinator().WAL().Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("after-halt"),
	})
	require.ErrorIs(t, err2, wal.ErrWALHalted)
}

func TestSafetyValveGrowthOnlyDualVolumeAndQueueLoopQuiet(t *testing.T) {
	t.Run("isIgnorableQueueLoopErr_ignores_overload_errors_only", func(t *testing.T) {
		for _, reason := range []shard.OverloadReason{
			shard.OverloadDiskFull,
			shard.OverloadWALPending,
			shard.OverloadArenaMemory,
			shard.OverloadOverlayBudget,
			shard.OverloadStagedRecords,
			shard.OverloadBackpressure,
		} {
			oe := &shard.OverloadError{Reason: reason, Detail: "test"}
			require.True(t, isIgnorableQueueLoopErr(oe), "reason=%s must be ignorable", reason)
			require.True(t, isIgnorableQueueLoopErr(fmt.Errorf("wrapped: %w", oe)), "wrapped reason=%s must be ignorable", reason)
		}
		require.False(t, isIgnorableQueueLoopErr(errors.New("unexpected io corruption")))
		require.False(t, isIgnorableQueueLoopErr(&shard.OverloadError{Reason: shard.OverloadDiskFull, Err: wal.ErrWALHalted}))
	})

	t.Run("growth_writes_reject_while_deletes_acks_tombstones_sweeps_scavenge_succeed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		const walCapBytes int64 = 1 << 20
		const fillerFile = "sim_growth_only_filler.bin"
		const probeInterval = 500 * time.Millisecond

		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7401))
		walFS.SetCapacityLimit(walCapBytes)

		node, client, _, _, runSID, idemSID, kvSID, queueSID := newFourEngineNode(
			t, ctx, clk, walFS, 0, DefaultWALMaxPendingBytes, 90, 85, probeInterval,
		)

		var tenant [32]byte
		tenant[0] = 9
		makeKVKey := func(name string) kvstore.Key {
			k, err := kvstore.NewKey(tenant, kvstore.KindValue, "growth", name)
			require.NoError(t, err)
			return k
		}
		var groupScope, groupID [16]byte
		binary.BigEndian.PutUint64(groupScope[8:], 99)
		groupID[15] = 4
		ptr := stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L4: groupScope},
			BucketVer: 1,
			BucketID:  1,
		}

		// Seed live state across all 4 engines BEFORE disk-full trips.
		seedRunID := ulid.MustNew(uint64(clk.NowMS()), nil)
		_, err := node.Engine(runSID).CreateRecord(ctx, record.CreateRecordReq{
			ID:     seedRunID,
			Meta:   record.RecordMeta{ID: seedRunID},
			Events: [][]byte{[]byte("seed-run")},
		})
		require.NoError(t, err)

		origExpMS := clk.NowMS() + int64(time.Hour/time.Millisecond)
		_, st, err := node.IdemStore(idemSID).Claim(ctx, "acct-g", "idem-tomb", seedRunID, time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)

		kvDelKey := makeKVKey("kv-to-delete")
		kvExpKey := makeKVKey("kv-to-expire")
		require.NoError(t, node.KVShard(kvSID).WithTable(func(kt *kvengine.Table) error {
			if _, sErr := kt.Set(ctx, kvstore.SetReq{Key: kvDelKey, Value: []byte("del-me"), TTL: time.Hour}); sErr != nil {
				return sErr
			}
			_, sErr := kt.Set(ctx, kvstore.SetReq{Key: kvExpKey, Value: []byte("exp-me"), TTL: 100 * time.Millisecond})
			return sErr
		}))

		// Seed 2 queue items: claim both (one for AckLease, one with short lease for Scavenge).
		var ackItemHash stqueue.ItemKey
		var ackLeaseToken uint64
		require.NoError(t, node.QueueShard(queueSID).WithTable(func(qt *queueengine.Table) error {
			if _, eErr := qt.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("q-ack"),
				GroupID: groupID,
				AtMS:    clk.NowMS(),
				Payload: []byte("p-ack"),
			}); eErr != nil {
				return eErr
			}
			if _, eErr := qt.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("q-scav"),
				GroupID: groupID,
				AtMS:    clk.NowMS(),
				Payload: []byte("p-scav"),
			}); eErr != nil {
				return eErr
			}
			c1, cErr := qt.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1,
				OwnerID:    [16]byte{1},
				LeaseTTLMS: 60_000,
			})
			if cErr != nil {
				return cErr
			}
			require.Len(t, c1.Items, 1)
			ackItemHash = c1.Items[0].ItemIDHash
			ackLeaseToken = c1.Items[0].LeaseToken

			c2, cErr := qt.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1,
				OwnerID:    [16]byte{2},
				LeaseTTLMS: 100, // expires after 100ms
			})
			if cErr != nil {
				return cErr
			}
			require.Len(t, c2.Items, 1)
			return nil
		}))

		// Trip diskFull (>90%) and advance past short TTLs (500ms >= 100ms).
		setSimFSUsedTarget(t, walFS, fillerFile, walCapBytes, (walCapBytes*93)/100)
		requireAfterDiskProbe(t, clk, probeInterval, func() bool {
			return node.WALCoordinator().DiskFull()
		})

		// 1. Growth writes on ALL 4 engines MUST reject with OverloadDiskFull.
		newRunID := ulid.MustNew(uint64(clk.NowMS())+1, nil)
		_, runErr := client.CreateRecord(ctx, record.CreateRecordReq{
			ID:     newRunID,
			Meta:   record.RecordMeta{ID: newRunID},
			Events: [][]byte{[]byte("grow-run")},
		})
		assertOverloadReason(t, runErr, shard.OverloadDiskFull, "growth run")

		_, _, idemErr := node.IdemStore(idemSID).Claim(ctx, "acct-g", "idem-grow", newRunID, time.Hour)
		assertOverloadReason(t, idemErr, shard.OverloadDiskFull, "growth idem")

		_, kvErr := client.KVSet(ctx, kvstore.SetReq{Key: makeKVKey("kv-grow"), Value: []byte("grow"), TTL: time.Hour})
		assertOverloadReason(t, kvErr, shard.OverloadDiskFull, "growth kv")

		_, qErr := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("q-grow"),
			GroupID: groupID,
			AtMS:    clk.NowMS(),
			Payload: []byte("grow"),
		})
		assertOverloadReason(t, qErr, shard.OverloadDiskFull, "growth queue")

		// 2. Deletes, idempotency tombstones, KV sweeps, queue acks, and queue scavenge MUST SUCCEED!
		require.NoError(t, node.Engine(runSID).DeleteRecord(ctx, record.DeleteRecordReq{ID: seedRunID}),
			"Run DeleteRecord must bypass disk-full admission")

		require.NoError(t, node.IdemStore(idemSID).TombstoneWithRunID(ctx, "acct-g", "idem-tomb", seedRunID, origExpMS),
			"Idem TombstoneWithRunID must bypass disk-full admission")
		_, tombStatus := node.IdemStore(idemSID).Lookup("acct-g", "idem-tomb")
		require.Equal(t, IdemClaimTombstone, tombStatus)

		require.NoError(t, node.KVShard(kvSID).WithTable(func(kt *kvengine.Table) error {
			if dErr := kt.Delete(ctx, kvstore.DeleteReq{Key: kvDelKey}); dErr != nil {
				return dErr
			}
			_, _, sErr := kt.Sweep(ctx, nil, 16)
			return sErr
		}), "KV Delete and Sweep must bypass disk-full admission")

		require.NoError(t, node.QueueShard(queueSID).WithTable(func(qt *queueengine.Table) error {
			if aErr := qt.AckLease(ctx, stqueue.AckLeaseReq{ItemIDHash: ackItemHash, LeaseToken: ackLeaseToken}); aErr != nil {
				return aErr
			}
			_, scErr := qt.Scavenge(ctx, stqueue.ScavengeReq{})
			return scErr
		}), "Queue AckLease and Scavenge must bypass disk-full admission")
	})

	t.Run("dual_volume_wal_and_datadir_probing", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		const (
			walCapBytes   int64  = 1 << 20
			dataCapBytes  uint64 = 10 << 30 // 10 GiB simulated DataDir volume
			probeInterval        = 500 * time.Millisecond
		)

		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(7501))
		walFS.SetCapacityLimit(walCapBytes)
		// Keep WALFS comfortably at 10% used (90% free) throughout the test!
		setSimFSUsedTarget(t, walFS, "wal_small.bin", walCapBytes, (walCapBytes*10)/100)

		var dataFreeBytes atomic.Uint64
		dataFreeBytes.Store((dataCapBytes * 80) / 100) // 20% used initially

		coord := NewMemCoordinator(clk)
		mt := NewMemTransport(clk)
		const addr = "127.0.0.1:19255"

		_, err := coord.Propose(ctx, Command{
			Type: CmdRegisterNode,
			Node: NodeRow{
				ID:            "n-dual",
				Addr:          addr,
				AZ:            "az-a",
				BootID:        "n-dual-boot-1",
				Voter:         true,
				FormatVersion: CurrentFormatVersion,
			},
		})
		require.NoError(t, err)
		tbl, err := coord.Propose(ctx, Command{
			Type:          CmdInit,
			RF:            1,
			LeaseTTLMS:    30_000,
			NumIdemShards: 1,
		})
		require.NoError(t, err)
		idemSID := tbl.IdemShardIDs[0]

		node, err := NewNode(NodeConfig{
			NodeID:             "n-dual",
			Addr:               addr,
			AZ:                 "az-a",
			BootID:             "n-dual-boot-1",
			Voter:              true,
			RF:                 1,
			Clock:              clk,
			Coordinator:        coord,
			Transport:          mt.Client(addr),
			WALFS:              walFS,
			ShardFSFactory:     makeSimShardFSFactory(7510),
			WALSegmentBytes:    64 << 10,
			DisableLZ4WAL:      true,
			DiskRejectUsedPct:  90,
			DiskRecoverUsedPct: 85,
			DiskProbeInterval:  probeInterval,
			ReportInterval:     10 * time.Second,
			KeyTTL:             24 * time.Hour,
			DataDirDiskSpaceFn: func() (uint64, uint64, bool) {
				return dataFreeBytes.Load(), dataCapBytes, true
			},
		})
		require.NoError(t, err)
		mt.Register(addr, node.HandleRPC)
		t.Cleanup(func() { _ = node.Close() })

		require.NoError(t, node.Start(ctx))
		require.Eventually(t, func() bool {
			rep := node.Replica(idemSID)
			return rep != nil && rep.IsOpen()
		}, 5*time.Second, 5*time.Millisecond)

		require.False(t, node.WALCoordinator().DiskFull())
		rid0 := ulid.MustNew(uint64(clk.NowMS()), nil)
		_, _, err = node.IdemStore(idemSID).Claim(ctx, "acct-d", "k0", rid0, time.Hour)
		require.NoError(t, err)

		// DataDir hits 93% used (7% free) while WAL still has 90% free!
		dataFreeBytes.Store((dataCapBytes * 7) / 100)
		requireAfterDiskProbe(t, clk, probeInterval, func() bool {
			return node.WALCoordinator().DiskFull()
		}, "DataDir > 90%% used must trip DiskFull even when WAL is 90%% free")

		// Verify DiskSpaceSnapshot reports the constrained DataDir volume.
		snapFree, snapTotal, snapFull := node.WALCoordinator().DiskSpaceSnapshot()
		require.True(t, snapFull)
		require.Equal(t, dataCapBytes, snapTotal)
		require.Equal(t, (dataCapBytes*7)/100, snapFree)

		// Primary growth write rejects with OverloadDiskFull.
		rid1 := ulid.MustNew(uint64(clk.NowMS())+1, nil)
		_, _, err = node.IdemStore(idemSID).Claim(ctx, "acct-d", "k1", rid1, time.Hour)
		assertOverloadReason(t, err, shard.OverloadDiskFull, "dual-volume datadir full")

		// SendReport refreshes both volumes and publishes DataDir's constrained space.
		_, err = node.SendReport(ctx)
		require.NoError(t, err)
		reps := coord.LatestReports()
		st, ok := reps["n-dual"]
		require.True(t, ok)
		require.Equal(t, dataCapBytes, st.Report.DiskTotalBytes)
		require.Equal(t, (dataCapBytes*7)/100, st.Report.DiskFreeBytes)

		// Hysteresis: DataDir drops to 87% used (13% free) -> MUST stay diskFull!
		dataFreeBytes.Store((dataCapBytes * 13) / 100)
		requireAfterDiskProbe(t, clk, probeInterval, func() bool {
			free, total, _ := node.WALCoordinator().DiskSpaceSnapshot()
			return total == dataCapBytes && free == (dataCapBytes*13)/100
		})
		require.True(t, node.WALCoordinator().DiskFull())

		// Recovery: DataDir drops to 70% used (30% free) -> DiskFull clears and writes succeed!
		dataFreeBytes.Store((dataCapBytes * 30) / 100)
		requireAfterDiskProbe(t, clk, probeInterval, func() bool {
			return !node.WALCoordinator().DiskFull()
		}, "DataDir < 85%% used must clear DiskFull")

		_, _, err = node.IdemStore(idemSID).Claim(ctx, "acct-d", "k1", rid1, time.Hour)
		require.NoError(t, err)
	})
}

// requireAfterDiskProbe advances the clock until cond is true.  the probe loop
// starts its timer in its own goroutine, so a timer that starts after an
// advance needs another advance before it can fire.
func requireAfterDiskProbe(t *testing.T, clk *sim.SimClock, interval time.Duration, cond func() bool, msg ...any) {
	t.Helper()
	const (
		advances = 20
		wait     = 100 * time.Millisecond
	)
	for range advances {
		clk.Advance(interval)
		for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
			if cond() {
				return
			}
		}
	}
	require.Fail(t, "the disk probe did not reach the expected state", msg...)
}
