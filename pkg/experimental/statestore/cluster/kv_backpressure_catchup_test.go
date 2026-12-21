package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func openBackpressureKVShard(
	t *testing.T,
	shardID uint32,
	clk sys.Clock,
	overlayBytes int64,
	deferApply bool,
	commitTracking bool,
	onPressure func(),
) (*KVGroup, *wal.NodeWALCoordinator) {
	t.Helper()
	wfs := sim.NewSimFS(sim.NewRand(uint64(shardID) + 9001))
	w, err := wal.Open(wfs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(32<<20),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })
	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mp.Close() })
	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:           shardID,
		Clock:             clk,
		WALCoord:          coord,
		WAL:               w,
		MemDB:             mp.DBForGroup(shardID),
		OverlayBytes:      overlayBytes,
		CommitTracking:    commitTracking,
		DeferEngineApply:  deferApply,
		OnOverlayPressure: onPressure,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })
	return sh, coord
}

func makeKVTestKey(ns, name string) kvstore.Key {
	k, err := kvstore.NewKey([32]byte{1, 2, 3, 4}, kvstore.KindValue, ns, name)
	if err != nil {
		panic(err)
	}
	return k
}

func makeDeterministicVal(size int, seed byte) []byte {
	v := make([]byte, size)
	for i := range v {
		v[i] = seed + byte(i%251)
	}
	return v
}

func recordKVSetOnPrimary(t *testing.T, ctx context.Context, sh interface{ Table() *kvengine.Table }, k kvstore.Key, val []byte) {
	t.Helper()
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: val})
	require.NoError(t, err)
}

func collectShardWALRecords(t *testing.T, w *wal.WAL, shardID uint32, fromLSN uint64) []wal.Record {
	t.Helper()
	var recs []wal.Record
	err := w.ReplayShard(shardID, fromLSN, func(rec wal.Record) error {
		recs = append(recs, cloneWALRecord(rec))
		return nil
	})
	require.NoError(t, err)
	return recs
}

func TestKVFollowerBackpressureAdvancesVerifiedCommit(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	const shardID uint32 = 101

	// Primary produces genuine WAL records with valid rolling PrefixHashes.
	primaryShard, primaryCoord := openBackpressureKVShard(t, shardID, clk, 16<<20, false, false, nil)
	primaryShard.Unfence(1)

	const (
		valSize      = 64 << 10 // 64 KiB
		overlayLimit = 256 << 10
	)
	for i := range 6 {
		k := makeKVTestKey("bp", fmt.Sprintf("k-%d", i))
		recordKVSetOnPrimary(t, ctx, primaryShard, k, makeDeterministicVal(valSize, byte(i+1)))
	}
	allRecs := collectShardWALRecords(t, primaryCoord.WAL(), shardID, 1)
	require.Len(t, allRecs, 6)

	var pressureCalls atomic.Int32
	followerShard, followerCoord := openBackpressureKVShard(t, shardID, clk, overlayLimit, true, true, func() {
		pressureCalls.Add(1)
	})
	followerShard.UnfenceFollower(1)

	fol := NewFollower(shardID, followerShard, clk)
	fol.SetWAL(followerCoord.WAL())

	// Fill the follower's 256 KiB overlay with uncommitted records (3 x 64 KiB
	// pooled into 3 x 128 KiB? Wait: 64 KiB + header rounds to 128 KiB power-of-2
	// buffer class, so add one record at a time until the next one would reject).
	var filled int
	for i := range allRecs {
		var prevLSN, prevHash uint64
		if i > 0 {
			prevLSN = allRecs[i-1].LSN
			prevHash = allRecs[i-1].PrefixHash
		}
		ack := fol.HandleBatch(ReplBatchMsg{
			ShardID:            shardID,
			Epoch:              1,
			Term:               1,
			PrevLSN:            prevLSN,
			PrevPrefixHash:     prevHash,
			LeaderCommittedLSN: 0, // deliberately uncommitted
			Records:            allRecs[i : i+1],
		})
		if !ack.OK {
			require.Contains(t, ack.ErrMsg, kvstore.ErrOverlayFull.Error())
			break
		}
		filled = i + 1
	}
	require.Greater(t, filled, 0, "expected at least one record admitted before overlay filled")
	require.Less(t, filled, len(allRecs), "expected overlay to fill before all 6 records")
	require.Equal(t, uint64(0), followerShard.CommittedLSN(), "records must start uncommitted")

	durableTip := allRecs[filled-1]
	nextRec := allRecs[filled]

	// Probe (c1): Mismatched PrevPrefixHash in a new term must trigger truncate
	// and MUST NOT advance CommittedLSN.
	mismatchAck := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              2,
		Term:               2,
		PrevLSN:            durableTip.LSN,
		PrevPrefixHash:     durableTip.PrefixHash ^ 0xdeadbeef,
		LeaderCommittedLSN: durableTip.LSN,
		Records:            []wal.Record{nextRec},
	})
	require.False(t, mismatchAck.OK)
	require.True(t, mismatchAck.NeedTruncate)
	require.Equal(t, uint64(0), followerShard.CommittedLSN())

	// Probe (c2): Unverified higher-term batch (PrevPrefixHash == 0) rejected
	// with ErrOverlayFull MUST NOT advance CommittedLSN.
	unverifiedRec := nextRec
	unverifiedRec.Term = 2
	unverifiedAck := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              2,
		Term:               2,
		PrevLSN:            durableTip.LSN,
		PrevPrefixHash:     0,
		LeaderCommittedLSN: durableTip.LSN,
		Records:            []wal.Record{unverifiedRec},
	})
	require.False(t, unverifiedAck.OK)
	require.False(t, unverifiedAck.NeedCatchup)
	require.Contains(t, unverifiedAck.ErrMsg, kvstore.ErrOverlayFull.Error())
	require.Equal(t, uint64(0), followerShard.CommittedLSN(), "unverified higher-term batch must not advance CommittedLSN")

	// Also simulate a restart (SyncFromStore clears verifiedTerm/verifiedLSN) and
	// verify that an unverified same-term batch still does NOT advance commit.
	fol.SyncFromStore()
	unverifiedRestartAck := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               1,
		PrevLSN:            durableTip.LSN,
		PrevPrefixHash:     0,
		LeaderCommittedLSN: durableTip.LSN,
		Records:            []wal.Record{nextRec},
	})
	require.False(t, unverifiedRestartAck.OK)
	require.Contains(t, unverifiedRestartAck.ErrMsg, kvstore.ErrOverlayFull.Error())
	require.Equal(t, uint64(0), followerShard.CommittedLSN(), "post-restart unverified batch must not advance CommittedLSN")

	// Probe (a): Verified batch (matching PrevPrefixHash) rejected with
	// ErrOverlayFull MUST STILL advance follower CommittedLSN and signal pressure.
	pressureBefore := pressureCalls.Load()
	verifiedAck := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               1,
		PrevLSN:            durableTip.LSN,
		PrevPrefixHash:     durableTip.PrefixHash,
		LeaderCommittedLSN: durableTip.LSN,
		Records:            []wal.Record{nextRec},
	})
	require.False(t, verifiedAck.OK)
	require.False(t, verifiedAck.NeedCatchup)
	require.Contains(t, verifiedAck.ErrMsg, kvstore.ErrOverlayFull.Error())
	require.Equal(t, durableTip.LSN, followerShard.CommittedLSN(), "verified rejected batch must advance CommittedLSN")
	require.Greater(t, pressureCalls.Load(), pressureBefore, "overlay pressure callback must fire")

	// Probe (a2): A subsequent verified rejected batch when CommittedLSN is
	// ALREADY raised to durableTip.LSN (while AppliedLSN still lags at 0) must
	// still kick apply drain / overlay pressure so the follower never stalls.
	pressureBeforeSecond := pressureCalls.Load()
	verifiedAgainAck := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               1,
		PrevLSN:            durableTip.LSN,
		PrevPrefixHash:     durableTip.PrefixHash,
		LeaderCommittedLSN: durableTip.LSN,
		Records:            []wal.Record{nextRec},
	})
	require.False(t, verifiedAgainAck.OK)
	require.False(t, verifiedAgainAck.NeedCatchup)
	require.Contains(t, verifiedAgainAck.ErrMsg, kvstore.ErrOverlayFull.Error())
	require.Greater(t, pressureCalls.Load(), pressureBeforeSecond, "overlay pressure callback must still fire when CommittedLSN >= verifiedCommit > AppliedLSN")

	// Probe (b): Draining committed records frees the overlay and the retry succeeds.
	require.NoError(t, followerShard.FlushPendingReplicated())
	require.Equal(t, durableTip.LSN, followerShard.AppliedLSN())
	require.Zero(t, followerShard.Table().OverlayBytes())

	retryAck := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               1,
		PrevLSN:            durableTip.LSN,
		PrevPrefixHash:     durableTip.PrefixHash,
		LeaderCommittedLSN: durableTip.LSN,
		Records:            []wal.Record{nextRec},
	})
	require.True(t, retryAck.OK, "retry after drain failed: %s", retryAck.ErrMsg)
	require.Equal(t, nextRec.LSN, retryAck.DurableLSN)
}

func TestKVReplicatorBackpressureRecoversUnderSustainedLoad(t *testing.T) {
	t.Run("RecoversWithoutSpuriousShrink", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		const shardID uint32 = 102

		primaryShard, primaryCoord := openBackpressureKVShard(t, shardID, clk, 16<<20, false, false, nil)
		primaryShard.Unfence(1)

		// Generate 16 x 64 KiB writes (>4x the follower's 256 KiB overlay budget).
		const (
			numKeys = 16
			valSize = 64 << 10
		)
		expected := make(map[string][]byte, numKeys)
		for i := range numKeys {
			name := fmt.Sprintf("key-%02d", i)
			val := makeDeterministicVal(valSize, byte(i+10))
			expected[name] = val
			recordKVSetOnPrimary(t, ctx, primaryShard, makeKVTestKey("rep", name), val)
		}
		recs := collectShardWALRecords(t, primaryCoord.WAL(), shardID, 1)
		require.Len(t, recs, numKeys)

		// Set up a KV follower with a tight 256 KiB overlay and a realistic delayed
		// drain (35ms — longer than 3 fast 5ms retries!).
		drainWake := make(chan struct{}, 1)
		followerShard, followerCoord := openBackpressureKVShard(t, shardID, clk, 256<<10, true, true, func() {
			select {
			case drainWake <- struct{}{}:
			default:
			}
		})
		followerShard.UnfenceFollower(1)
		fol := NewFollower(shardID, followerShard, clk)
		fol.SetWAL(followerCoord.WAL())

		drainStop := make(chan struct{})
		var drainWG sync.WaitGroup
		drainWG.Add(1)
		go func() {
			defer drainWG.Done()
			for {
				select {
				case <-drainStop:
					return
				case <-drainWake:
					// Simulate DefaultKVCommitPersistMinInterval + Pebble apply latency
					// (> 3 * 5ms retry interval).
					select {
					case <-drainStop:
						return
					case <-time.After(35 * time.Millisecond):
					}
					_ = followerShard.FlushPendingReplicated()
				}
			}
		}()
		t.Cleanup(func() {
			close(drainStop)
			drainWG.Wait()
		})

		mt := NewMemTransport(clk)
		var (
			overlayFullAcks  atomic.Int32
			commitHeartbeats atomic.Int32
		)
		mt.Register("n2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID != MsgReplBatch {
				return 0, nil, fmt.Errorf("unexpected msg %d", msgID)
			}
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			if len(batch.Records) == 0 && batch.LeaderCommittedLSN > 0 {
				commitHeartbeats.Add(1)
			}
			ack := fol.HandleBatch(batch)
			if !ack.OK && strings.Contains(ack.ErrMsg, kvstore.ErrOverlayFull.Error()) {
				overlayFullAcks.Add(1)
			}
			return MsgReplAck, EncodeReplAck(ack), nil
		})

		var slowCalls atomic.Int32
		tail := NewTail(32<<20, 4096)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:              shardID,
			NodeID:               "n1",
			Epoch:                1,
			Term:                 1,
			Replicas:             []string{"n1", "n2"},
			InSync:               []string{"n1", "n2"},
			Clock:                clk,
			Transport:            mt,
			Tail:                 tail,
			MaxBatchBytes:        80 << 10, // one 64 KiB record per batch for steady sustained pressure
			RetryBackoff:         5 * time.Millisecond,
			SlowFollowerDuration: 2 * time.Second,
			OnSlowFollower: func(_ string, _ bool, _ uint64) {
				slowCalls.Add(1)
			},
		})
		t.Cleanup(rep.Stop)

		// Stream all records under sustained load.
		for _, rec := range recs {
			tail.Append(rec)
			rep.SetHeadLSN(rec.LSN)
		}

		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		require.NoError(t, rep.WaitCommitted(waitCtx, recs[len(recs)-1].LSN))

		require.Greater(t, overlayFullAcks.Load(), int32(0), "expected follower overlay backpressure rejections")
		require.Greater(t, commitHeartbeats.Load(), int32(0), "expected replicator commit heartbeat before retry under sustained load")
		require.Zero(t, slowCalls.Load(), "transient draining overlay backpressure must not trigger slow-follower shrink")

		// Final commit + drain on follower and verify every single key matches.
		followerShard.SetCommittedLSN(recs[len(recs)-1].LSN)
		require.NoError(t, followerShard.FlushPendingReplicated())
		for name, want := range expected {
			_, got, err := followerShard.Table().Get(ctx, makeKVTestKey("rep", name), nil)
			require.NoError(t, err, "missing key %s on follower", name)
			require.True(t, bytes.Equal(want, got), "value mismatch for key %s", name)
		}
	})

	t.Run("StalledOverlayEscalatesAfterSlowFollowerDuration", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		const shardID uint32 = 103

		primaryShard, primaryCoord := openBackpressureKVShard(t, shardID, clk, 16<<20, false, false, nil)
		primaryShard.Unfence(1)

		for i := range 6 {
			recordKVSetOnPrimary(t, ctx, primaryShard, makeKVTestKey("stall", fmt.Sprintf("k-%d", i)), makeDeterministicVal(64<<10, byte(i+1)))
		}
		recs := collectShardWALRecords(t, primaryCoord.WAL(), shardID, 1)

		// Follower with NO background drain: overlay fills and stays stuck at
		// AppliedLSN == 0.
		followerShard, followerCoord := openBackpressureKVShard(t, shardID, clk, 256<<10, true, true, nil)
		followerShard.UnfenceFollower(1)
		fol := NewFollower(shardID, followerShard, clk)
		fol.SetWAL(followerCoord.WAL())

		mt := NewMemTransport(clk)
		var overlayFullCount atomic.Int32

		const stallDuration = 120 * time.Millisecond
		var (
			slowMu       sync.Mutex
			slowFiredAt  time.Time
			slowHard     bool
			slowCount    int
			firstFullAt  atomic.Int64
			recordedFull sync.Once
		)
		mt.Register("n2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			ack := fol.HandleBatch(batch)
			if !ack.OK && strings.Contains(ack.ErrMsg, kvstore.ErrOverlayFull.Error()) {
				recordedFull.Do(func() {
					firstFullAt.Store(time.Now().UnixNano())
				})
				overlayFullCount.Add(1)
			}
			return MsgReplAck, EncodeReplAck(ack), nil
		})

		tail := NewTail(16<<20, 4096)
		rep := NewReplicator(ReplicatorConfig{
			ShardID:              shardID,
			NodeID:               "n1",
			Epoch:                1,
			Term:                 1,
			Replicas:             []string{"n1", "n2"},
			InSync:               []string{"n1", "n2"},
			Clock:                clk,
			Transport:            mt,
			Tail:                 tail,
			MaxBatchBytes:        80 << 10,
			RetryBackoff:         5 * time.Millisecond,
			SlowFollowerDuration: stallDuration,
			OnSlowFollower: func(_ string, isHard bool, _ uint64) {
				slowMu.Lock()
				if slowCount == 0 {
					slowFiredAt = time.Now()
					slowHard = isHard
				}
				slowCount++
				slowMu.Unlock()
			},
		})
		t.Cleanup(rep.Stop)

		for _, rec := range recs {
			tail.Append(rec)
			rep.SetHeadLSN(rec.LSN)
		}

		require.Eventually(t, func() bool {
			slowMu.Lock()
			defer slowMu.Unlock()
			return slowCount > 0
		}, 3*time.Second, 10*time.Millisecond, "expected stalled overlay follower to escalate to OnSlowFollower")

		slowMu.Lock()
		firedAt := slowFiredAt
		hard := slowHard
		slowMu.Unlock()

		require.True(t, hard, "stalled overlay should escalate as hard slow-follower")
		require.GreaterOrEqual(t, overlayFullCount.Load(), int32(4), "should retry past 3 fast attempts before escalating")
		firstFull := time.Unix(0, firstFullAt.Load())
		require.GreaterOrEqual(t, firedAt.Sub(firstFull), stallDuration-20*time.Millisecond,
			"escalation must wait for SlowFollowerDuration rather than firing after 3 fast retries")
	})
}

type kvCatchupReplicaNode struct {
	id       string
	addr     string
	shard    *KVGroup
	walCoord *wal.NodeWALCoordinator
	replica  *Replica
}

func newKVCatchupReplicaNode(
	t *testing.T,
	shardID uint32,
	nodeID string,
	addr string,
	clk sys.Clock,
	coord *MemCoordinator,
	mt *MemTransport,
	overlayBytes int64,
	deferApply bool,
	onIntercept func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error),
) *kvCatchupReplicaNode {
	t.Helper()
	sh, walCoord := openBackpressureKVShard(t, shardID, clk, overlayBytes, deferApply, true, nil)
	rep, err := NewReplica(ReplicaConfig{
		ShardID:             shardID,
		Kind:                ShardKindKV,
		NodeID:              nodeID,
		BootID:              nodeID + "-boot",
		SelfAddr:            addr,
		Clock:               clk,
		WALCoord:            walCoord,
		Coordinator:         coord,
		Transport:           mt,
		Store:               sh,
		TailMaxBytes:        64 << 20,
		TailMaxRecords:      4096,
		CatchupLiveBufSize:  2048,
		CatchupStallTimeout: 30 * time.Second,
		ResolveAddr: func(id string) string {
			return id + ":9000"
		},
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)

	mt.Register(addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if onIntercept != nil {
			return onIntercept(msgID, payload, func() (uint8, []byte, error) {
				return rep.HandleRPC(ctx, msgID, payload)
			})
		}
		return rep.HandleRPC(ctx, msgID, payload)
	})

	return &kvCatchupReplicaNode{
		id:       nodeID,
		addr:     addr,
		shard:    sh,
		walCoord: walCoord,
		replica:  rep,
	}
}

func TestKVCatchupFullSnapshotLargeLiveStreamExceedsOverlay(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const (
		shardID              uint32 = 1
		followerOverlayBytes int64  = 4 << 20 // 4 MiB tight budget
		liveWriteCount              = 20
		liveValueBytes              = 1 << 20 // 20 x 1 MiB = 20 MiB (5x overlay budget!)
	)

	chunkStarted := make(chan struct{})
	releaseChunk := make(chan struct{})
	var pauseOnce sync.Once

	n1 := newKVCatchupReplicaNode(t, shardID, "n1", "n1:9000", clk, coord, mt, 64<<20, false,
		func(msgID uint8, _ []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupBlockChunkReq {
				pauseOnce.Do(func() {
					close(chunkStarted)
					<-releaseChunk
				})
			}
			return next()
		},
	)
	n2 := newKVCatchupReplicaNode(t, shardID, "n2", "n2:9000", clk, coord, mt, followerOverlayBytes, true, nil)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "n1-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "n2-boot", Voter: true},
	})
	require.NoError(t, err)

	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	require.Equal(t, n1.id, row.Primary)
	primary, follower := n1, n2

	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(primary.replica, clk, 60*time.Second)

	// Populate initial snapshot data on primary so CatchupBlockChunkReq runs.
	initialKeys := make(map[string][]byte, 4)
	for i := range 4 {
		name := fmt.Sprintf("init-%d", i)
		val := makeDeterministicVal(128<<10, byte(i+1))
		initialKeys[name] = val
		recordKVSetOnPrimary(t, ctx, primary.shard, makeKVTestKey("snap", name), val)
	}
	require.NoError(t, primary.shard.FlushPendingReplicated())

	// Add follower as replica to the shard.
	curRow, _ := coord.Table().Shard(shardID)
	if !containsNode(curRow.Replicas, follower.id) {
		tbl, err = coord.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       shardID,
			ExpectedEpoch: curRow.Epoch,
			NodeID:        follower.id,
		})
		require.NoError(t, err)
	}
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))

	// Run full catchup in background; once snapshot transfer begins, stream 20 x 1 MiB
	// live writes on primary so all 20 land in catchup.wal for replay.
	catchupFS := sim.NewSimFS(sim.NewRand(777))
	catchupErrCh := make(chan error, 1)
	go func() {
		catchupErrCh <- follower.replica.RunFullCatchup(ctx, primary.addr, catchupFS)
	}()

	select {
	case <-chunkStarted:
	case err := <-catchupErrCh:
		t.Fatalf("catchup exited before chunk transfer started: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for snapshot chunk transfer to start")
	}

	liveKeys := make(map[string][]byte, liveWriteCount)
	for i := range liveWriteCount {
		name := fmt.Sprintf("live-%02d", i)
		val := makeDeterministicVal(liveValueBytes, byte(i+40))
		liveKeys[name] = val
		recordKVSetOnPrimary(t, ctx, primary.shard, makeKVTestKey("live", name), val)
	}

	// release snapshot copy so replays all 20 MiB into the 4 MiB overlay.
	close(releaseChunk)

	select {
	case err := <-catchupErrCh:
		require.NoError(t, err, "RunFullCatchup must succeed on first attempt without ErrOverlayFull")
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for RunFullCatchup to finish")
	}

	// Commit and drain any trailing committed records on the follower, then verify
	// every initial and live key is durable and readable byte-for-byte.
	primaryCommitted := primary.shard.CommittedLSN()
	require.Greater(t, primaryCommitted, uint64(0))
	follower.shard.SetCommittedLSN(primaryCommitted)
	require.NoError(t, follower.shard.FlushPendingReplicated())
	require.GreaterOrEqual(t, follower.shard.DurableLSN(), primaryCommitted)

	for name, want := range initialKeys {
		_, got, err := follower.shard.Table().Get(ctx, makeKVTestKey("snap", name), nil)
		require.NoError(t, err, "missing initial key %s", name)
		require.True(t, bytes.Equal(want, got), "initial key %s mismatch", name)
	}
	for name, want := range liveKeys {
		_, got, err := follower.shard.Table().Get(ctx, makeKVTestKey("live", name), nil)
		require.NoError(t, err, "missing live key %s", name)
		require.True(t, bytes.Equal(want, got), "live key %s mismatch", name)
	}
}

func TestKVCatchupDeltaReplayExceedsOverlay(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const (
		shardID              uint32 = 1
		followerOverlayBytes int64  = 2 << 20 // 2 MiB tight budget
		deltaWriteCount             = 16
		deltaValueBytes             = 512 << 10 // 16 x 512 KiB = 8 MiB (4x overlay budget!)
	)

	var sawDeltaStream atomic.Bool
	n1 := newKVCatchupReplicaNode(t, shardID, "n1", "n1:9000", clk, coord, mt, 64<<20, false,
		func(msgID uint8, _ []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			respID, respPayload, err := next()
			if err == nil && msgID == MsgCatchupStartReq && respID == MsgCatchupStartResp {
				if resp, decErr := DecodeCatchupStartResp(respPayload); decErr == nil && resp.OK && resp.DeltaMode && resp.DeltaStream {
					sawDeltaStream.Store(true)
				}
			}
			return respID, respPayload, err
		},
	)
	n2 := newKVCatchupReplicaNode(t, shardID, "n2", "n2:9000", clk, coord, mt, followerOverlayBytes, true, nil)

	// the test writes the base records directly to the follower WAL.
	// normal replication can append LSN 1 first or fill the gap before catchup.
	mt.SetDropHook(func(_, to string, id uint8, _ []byte, _ bool) error {
		if to == n2.addr && id == MsgReplBatch {
			return ErrPeerUnavailable
		}
		return nil
	})

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "n1-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "n2-boot", Voter: true},
	})
	require.NoError(t, err)

	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	require.Equal(t, n1.id, row.Primary)

	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(n1.replica, clk, 60*time.Second)

	// Write 2 initial large keys (1 MiB total) on primary and replicate them to
	// follower WITHOUT committing/draining on the follower so the follower's 2 MiB
	// overlay already starts >50% occupied with uncommitted records!
	initKeys := make(map[string][]byte, 2)
	for i := range 2 {
		name := fmt.Sprintf("base-%d", i)
		val := makeDeterministicVal(deltaValueBytes, byte(i+1))
		initKeys[name] = val
		recordKVSetOnPrimary(t, ctx, n1.shard, makeKVTestKey("delta", name), val)
	}
	baseRecs := collectShardWALRecords(t, n1.walCoord.WAL(), shardID, 1)
	require.NotEmpty(t, baseRecs)

	curRow, _ := coord.Table().Shard(shardID)
	if !containsNode(curRow.Replicas, n2.id) {
		tbl, err = coord.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       shardID,
			ExpectedEpoch: curRow.Epoch,
			NodeID:        n2.id,
		})
		require.NoError(t, err)
	}
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))

	// Seed follower directly with the matching base records (uncommitted so
	// overlay contains them prior to delta catchup).
	require.NoError(t, n2.shard.ApplyReplicatedWithCommit(baseRecs, 0))
	n2.replica.follower.SyncFromStore()
	require.Equal(t, uint64(0), n2.shard.CommittedLSN())
	require.Greater(t, n2.shard.Table().OverlayBytes(), int64(0))

	deltaKeys := make(map[string][]byte, deltaWriteCount)
	for i := range deltaWriteCount {
		name := fmt.Sprintf("delta-%02d", i)
		val := makeDeterministicVal(deltaValueBytes, byte(i+20))
		deltaKeys[name] = val
		recordKVSetOnPrimary(t, ctx, n1.shard, makeKVTestKey("delta", name), val)
	}
	// RunCatchup should choose DeltaMode and replay all 8 MiB cleanly with
	// byte-bounded batches + overlay drains (including draining the pre-existing
	// uncommitted base records!).
	catchupFS := sim.NewSimFS(sim.NewRand(888))
	err = n2.replica.RunCatchup(ctx, n1.addr, catchupFS)
	require.NoError(t, err, "delta RunCatchup must succeed without ErrOverlayFull")
	mt.SetDropHook(nil)
	require.True(t, sawDeltaStream.Load())

	primaryCommitted := n1.shard.CommittedLSN()
	n2.shard.SetCommittedLSN(primaryCommitted)
	require.NoError(t, n2.shard.FlushPendingReplicated())
	require.GreaterOrEqual(t, n2.shard.DurableLSN(), primaryCommitted)

	for name, want := range initKeys {
		_, got, err := n2.shard.Table().Get(ctx, makeKVTestKey("delta", name), nil)
		require.NoError(t, err, "missing base key %s", name)
		require.True(t, bytes.Equal(want, got), "base key %s mismatch", name)
	}
	for name, want := range deltaKeys {
		_, got, err := n2.shard.Table().Get(ctx, makeKVTestKey("delta", name), nil)
		require.NoError(t, err, "missing delta key %s", name)
		require.True(t, bytes.Equal(want, got), "delta key %s mismatch", name)
	}
}

func grantKVTestLease(r *Replica, clk sys.Clock, ttl time.Duration) {
	sent := r.OnReportSent()
	r.OnReportAck(sent, ttl, clk.NowMS())
}

func containsNode(nodes []string, target string) bool {
	for _, n := range nodes {
		if n == target {
			return true
		}
	}
	return false
}

// Sanity check that typed OverloadReason ack detection ignores error text and
// requires a non-unknown OverloadReason with !OK, !NeedCatchup, !NeedTruncate.
func TestKVOverlayFullAckDetection(t *testing.T) {
	err := fmt.Errorf("apply failed: %w", kvstore.ErrOverlayFull)
	require.True(t, errors.Is(err, kvstore.ErrOverlayFull))
	oe, ok := asOverloadError(err)
	require.True(t, ok)
	require.Equal(t, shard.OverloadOverlayBudget, oe.Reason)
	require.True(t, isOverloadAck(ReplAckMsg{OK: false, OverloadReason: shard.OverloadOverlayBudget, ErrMsg: err.Error()}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, ErrMsg: err.Error()}), "string-only ErrMsg without typed OverloadReason must not match")
	require.False(t, isOverloadAck(ReplAckMsg{OK: true, OverloadReason: shard.OverloadOverlayBudget, ErrMsg: err.Error()}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, NeedCatchup: true, OverloadReason: shard.OverloadOverlayBudget, ErrMsg: err.Error()}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, NeedTruncate: true, OverloadReason: shard.OverloadOverlayBudget, ErrMsg: err.Error()}))
	require.False(t, isOverloadAck(ReplAckMsg{OK: false, ErrMsg: "io error"}))
}

type slowApplyKVController struct {
	delayEnabled atomic.Bool
	applyDelay   time.Duration
	applyCalls   atomic.Int32
}

type slowApplyKVEngine struct {
	kvengine.Engine
	owner *slowApplyKVController
}

var _ kvengine.PartitionSeqEngine = (*slowApplyKVEngine)(nil)

func (e *slowApplyKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if e.owner.delayEnabled.Load() && e.owner.applyDelay > 0 {
		e.owner.applyCalls.Add(1)
		time.Sleep(e.owner.applyDelay)
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *slowApplyKVEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	if e.owner.delayEnabled.Load() && e.owner.applyDelay > 0 {
		e.owner.applyCalls.Add(1)
		time.Sleep(e.owner.applyDelay)
	}
	return e.Engine.(kvengine.PartitionSeqEngine).ApplyWithPartitionSeq(muts, groupLSN, partSeq)
}

func (e *slowApplyKVEngine) AppliedPartitionSeq() partition.PartitionSeq {
	return e.Engine.(kvengine.PartitionSeqEngine).AppliedPartitionSeq()
}

func TestKVCatchupReplayKeepalivePreventsStallTimeout(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	// the first chunk waits for these writes.  keep them small so the
	// copy watchdog does not expire before replay starts under -race.
	const (
		shardID              uint32 = 1
		stallTimeout                = 80 * time.Millisecond // replay watchdog limit = 4 * 80ms = 320ms
		followerOverlayBytes int64  = 256 << 10
		liveWriteCount              = 16
		liveValueBytes              = 64 << 10
		perDrainDelay               = 90 * time.Millisecond // at least 4 drains x 90ms exceeds the 320ms watchdog limit
	)

	chunkStarted := make(chan struct{})
	releaseChunk := make(chan struct{})
	var (
		pauseOnce      sync.Once
		keepalivesSeen atomic.Int32
	)

	openNode := func(
		nodeID string,
		addr string,
		overlayBytes int64,
		deferApply bool,
		slowCtrl *slowApplyKVController,
		onIntercept func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error),
	) *kvCatchupReplicaNode {
		t.Helper()
		wfs := sim.NewSimFS(sim.NewRand(uint64(shardID) + 9101 + uint64(len(nodeID))))
		w, err := wal.Open(wfs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(32<<20),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		wCoord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wCoord.Close() })
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = mp.Close() })
		var wrapFn func(kvengine.Engine) kvengine.Engine
		if slowCtrl != nil {
			wrapFn = func(eng kvengine.Engine) kvengine.Engine {
				return &slowApplyKVEngine{Engine: eng, owner: slowCtrl}
			}
		}
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:          shardID,
			Clock:            clk,
			WALCoord:         wCoord,
			WAL:              w,
			MemDB:            mp.DBForGroup(shardID),
			OverlayBytes:     overlayBytes,
			CommitTracking:   true,
			DeferEngineApply: deferApply,
			wrapEngine:       wrapFn,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sh.Close() })
		rep, err := NewReplica(ReplicaConfig{
			ShardID:             shardID,
			Kind:                ShardKindKV,
			NodeID:              nodeID,
			BootID:              nodeID + "-boot",
			SelfAddr:            addr,
			Clock:               clk,
			WALCoord:            wCoord,
			Coordinator:         coord,
			Transport:           mt,
			Store:               sh,
			TailMaxBytes:        64 << 20,
			TailMaxRecords:      4096,
			CatchupLiveBufSize:  2048,
			CatchupStallTimeout: stallTimeout,
			ResolveAddr: func(id string) string {
				return id + ":9000"
			},
		})
		require.NoError(t, err)
		t.Cleanup(rep.Stop)

		mt.Register(addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if onIntercept != nil {
				return onIntercept(msgID, payload, func() (uint8, []byte, error) {
					return rep.HandleRPC(rpcCtx, msgID, payload)
				})
			}
			return rep.HandleRPC(rpcCtx, msgID, payload)
		})
		return &kvCatchupReplicaNode{
			id:       nodeID,
			addr:     addr,
			shard:    sh,
			walCoord: wCoord,
			replica:  rep,
		}
	}

	n1 := openNode("n1", "n1:9000", 64<<20, false, nil,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupBlockChunkReq {
				if req, decErr := DecodeCatchupChunkReq(payload); decErr == nil && req.Filename == "" && req.Length == 0 && req.Offset > 0 {
					keepalivesSeen.Add(1)
				} else {
					pauseOnce.Do(func() {
						close(chunkStarted)
						<-releaseChunk
					})
				}
			}
			return next()
		},
	)
	slowBackend := &slowApplyKVController{
		applyDelay: perDrainDelay,
	}
	n2 := openNode("n2", "n2:9000", followerOverlayBytes, true, slowBackend, nil)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "n1-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "n2-boot", Voter: true},
	})
	require.NoError(t, err)

	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(n1.replica, clk, 60*time.Second)

	initialKeys := make(map[string][]byte, 2)
	for i := range 2 {
		name := fmt.Sprintf("init-%d", i)
		val := makeDeterministicVal(128<<10, byte(i+1))
		initialKeys[name] = val
		recordKVSetOnPrimary(t, ctx, n1.shard, makeKVTestKey("p3", name), val)
	}
	require.NoError(t, n1.shard.FlushPendingReplicated())

	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        n2.id,
	})
	require.NoError(t, err)
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))

	catchupFS := sim.NewSimFS(sim.NewRand(789))
	catchupErrCh := make(chan error, 1)
	go func() {
		catchupErrCh <- n2.replica.RunFullCatchup(ctx, n1.addr, catchupFS)
	}()

	select {
	case <-chunkStarted:
	case err := <-catchupErrCh:
		t.Fatalf("catchup exited before snapshot chunk transfer started: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for snapshot chunk transfer to start")
	}

	liveKeys := make(map[string][]byte, liveWriteCount)
	for i := range liveWriteCount {
		name := fmt.Sprintf("live-%02d", i)
		val := makeDeterministicVal(liveValueBytes, byte(i+30))
		liveKeys[name] = val
		recordKVSetOnPrimary(t, ctx, n1.shard, makeKVTestKey("p3", name), val)
	}

	// the gap fits in the primary tail.  wait for the last live record or
	// the follower can close the stream with only one batch to replay.
	_, lastLSN, _, _ := n1.shard.WALState()
	n2.replica.catchupRecvMu.Lock()
	recv := n2.replica.catchupRecv
	n2.replica.catchupRecvMu.Unlock()
	if recv == nil {
		close(releaseChunk)
		t.Fatal("missing catchup receiver during snapshot copy")
	}
	for {
		recv.mu.Lock()
		ready, notify := recv.lastLSN >= lastLSN, recv.notifyCh
		recv.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-notify:
		case <-time.After(stallTimeout):
			close(releaseChunk)
			t.Fatal("live writes did not reach the catchup WAL")
		}
	}

	slowBackend.delayEnabled.Store(true)
	replayStart := time.Now()
	close(releaseChunk)

	select {
	case err := <-catchupErrCh:
		require.NoError(t, err, "active replay exceeding 4*CatchupStallTimeout must stay alive via progress keepalives")
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for RunFullCatchup to finish")
	}
	replayElapsed := time.Since(replayStart)
	slowBackend.delayEnabled.Store(false)

	require.Greater(t, replayElapsed, 4*stallTimeout, "expected replay duration (%v) to exceed 4*CatchupStallTimeout (%v)", replayElapsed, 4*stallTimeout)
	require.GreaterOrEqual(t, slowBackend.applyCalls.Load(), int32(4), "expected multiple overlay drains during replay")
	require.GreaterOrEqual(t, keepalivesSeen.Load(), int32(2), "expected replay progress keepalives to refresh the primary watchdog")

	primaryCommitted := n1.shard.CommittedLSN()
	n2.shard.SetCommittedLSN(primaryCommitted)
	require.NoError(t, n2.shard.FlushPendingReplicated())
	for name, want := range initialKeys {
		_, got, err := n2.shard.Table().Get(ctx, makeKVTestKey("p3", name), nil)
		require.NoError(t, err, "missing initial key %s", name)
		require.True(t, bytes.Equal(want, got), "initial key %s mismatch", name)
	}
	for name, want := range liveKeys {
		_, got, err := n2.shard.Table().Get(ctx, makeKVTestKey("p3", name), nil)
		require.NoError(t, err, "missing live key %s", name)
		require.True(t, bytes.Equal(want, got), "live key %s mismatch", name)
	}
}

func TestKVMutationReleasesTableBeforePacing(t *testing.T) {
	s, _ := openBackpressureKVShard(t, 91, sys.NewRealClock(), 1<<20, false, false, nil)
	s.Unfence(1)
	waiting := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	s.SetReplicationHook(runRecordHookFunc(func(ctx context.Context, _ wal.Record) error {
		if !engine.DeferPostCommitWait(ctx, func() {
			close(waiting)
			<-resume
		}) {
			return errors.New("missing deferred wait")
		}
		return nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	require.NotNil(t, s.Table())
	part := s.partition(defaultKVPartitionIDForGroup(s.GroupID()))
	require.NotNil(t, part)
	go func() {
		done <- s.withPartitionMutation(ctx, part, 1, func(ctx context.Context, tbl *kvengine.Table) error {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: makeKVTestKey("pace", "key"), Value: []byte("value")})
			return err
		})
	}()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("mutation returned before pacing, err = %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("mutation never started pacing")
	}
	require.Zero(t, s.Table().OverlayBytes())
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pacing blocked Close")
	}
	cancel()
	release()
	require.NoError(t, <-done)
}

func TestWithDeferredPostCommitWaitSafety(t *testing.T) {
	// WithDeferredPostCommitWait(nil) must not panic and must produce a usable context.
	ctx, finish := engine.WithDeferredPostCommitWait(nil) //nolint:staticcheck // intentionally testing nil-ctx safety
	require.NotNil(t, ctx)

	// Nil callbacks and nil contexts must be rejected cleanly.
	require.False(t, engine.DeferPostCommitWait(ctx, nil))
	require.False(t, engine.DeferPostCommitWaitContext(ctx, nil))
	require.False(t, engine.DeferPostCommitWait(nil, func() {}))                       //nolint:staticcheck // intentionally testing nil-ctx safety
	require.False(t, engine.DeferPostCommitWaitContext(nil, func(context.Context) {})) //nolint:staticcheck // intentionally testing nil-ctx safety

	var (
		plainCalls atomic.Int32
		ctxCalls   atomic.Int32
		ctxErr     atomic.Pointer[error]
	)
	require.True(t, engine.DeferPostCommitWait(ctx, func() {
		plainCalls.Add(1)
	}))
	require.True(t, engine.DeferPostCommitWaitContext(ctx, func(waitCtx context.Context) {
		ctxCalls.Add(1)
		if waitCtx == nil {
			err := errors.New("nil waitCtx")
			ctxErr.Store(&err)
			return
		}
		if err := waitCtx.Err(); err != nil {
			ctxErr.Store(&err)
		}
	}))
	require.Zero(t, plainCalls.Load())
	require.Zero(t, ctxCalls.Load())

	// Calling finish() twice must run deferred waits exactly once.
	finish()
	finish()
	require.Equal(t, int32(1), plainCalls.Load())
	require.Equal(t, int32(1), ctxCalls.Load())
	require.Nil(t, ctxErr.Load())

	// Deferring after finish() must return false and must not invoke the callback.
	require.False(t, engine.DeferPostCommitWait(ctx, func() {
		t.Fatal("late DeferPostCommitWait callback must not run")
	}))
	require.False(t, engine.DeferPostCommitWaitContext(ctx, func(context.Context) {
		t.Fatal("late DeferPostCommitWaitContext callback must not run")
	}))
}

func TestKVSweepBatchExecutesDeferredPacingWait(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	s, _ := openBackpressureKVShard(t, 92, clk, 1<<20, false, false, nil)
	s.Unfence(1)

	const numKeys = 4
	ctx := t.Context()
	for i := range numKeys {
		_, err := s.Table().Set(ctx, kvstore.SetReq{
			Key:   makeKVTestKey("sweep-pace", fmt.Sprintf("key-%d", i)),
			Value: []byte("v"),
			TTL:   time.Second,
		})
		require.NoError(t, err)
	}
	require.Zero(t, s.Table().OverlayBytes())

	// Expire all seeded keys so SweepBatch enters the concurrent default:
	// finishCtx, cancel := context.WithCancel(ctx); defer cancel() path.
	clk.Advance(2 * time.Second)

	var (
		sweepReturned      atomic.Bool
		hookCalls          atomic.Int32
		waitCalls          atomic.Int32
		earlyWaits         atomic.Int32
		canceledWaitCtxs   atomic.Int32
		uncanceledHookCtxs atomic.Int32
	)
	s.SetReplicationHook(runRecordHookFunc(func(hookCtx context.Context, _ wal.Record) error {
		hookCalls.Add(1)
		if !engine.DeferPostCommitWaitContext(hookCtx, func(waitCtx context.Context) {
			waitCalls.Add(1)
			if !sweepReturned.Load() {
				earlyWaits.Add(1)
			}
			if waitCtx == nil || waitCtx.Err() != nil {
				canceledWaitCtxs.Add(1)
			}
			if !errors.Is(hookCtx.Err(), context.Canceled) {
				uncanceledHookCtxs.Add(1)
			}
		}) {
			return errors.New("missing deferred wait")
		}
		return nil
	}))

	part := s.partition(defaultKVPartitionIDForGroup(s.GroupID()))
	require.NotNil(t, part)
	var scanned, deleted int
	err := s.withPartitionMutation(ctx, part, 1, func(mutCtx context.Context, tbl *kvengine.Table) error {
		var sweepErr error
		_, scanned, deleted, sweepErr = tbl.SweepBatch(mutCtx, nil, 100)
		sweepReturned.Store(true)
		return sweepErr
	})
	require.NoError(t, err)
	require.Equal(t, numKeys, scanned)
	require.Equal(t, numKeys, deleted)
	require.Equal(t, int32(numKeys), hookCalls.Load())
	require.Equal(t, int32(numKeys), waitCalls.Load())
	require.Zero(t, earlyWaits.Load(), "deferred waits must execute after SweepBatch returns")
	require.Zero(t, canceledWaitCtxs.Load(), "SweepBatch's defer cancel() must not cancel deferred waitCtx")
	require.Zero(t, uncanceledHookCtxs.Load(), "expected SweepBatch concurrent path to cancel child finishCtx on return")
}

func TestQueueMutationReleasesTableBeforePacing(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	s, _, _ := openTestQueueShard(t, clk, 93, 93_001, false, func(c *QueueShardConfig) {
		c.DeferApply = false
		c.CommitTracking = false
	})
	s.Unfence(1)

	waiting := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()

	s.SetReplicationHook(runRecordHookFunc(func(ctx context.Context, _ wal.Record) error {
		if !engine.DeferPostCommitWaitContext(ctx, func(waitCtx context.Context) {
			close(waiting)
			select {
			case <-resume:
			case <-waitCtx.Done():
			}
		}) {
			return errors.New("missing deferred wait")
		}
		return nil
	}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.withMutation(ctx, func(ctx context.Context, tbl *queueengine.Table) error {
			_, err := tbl.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: queueTestPtr(1, 10, 93),
				GroupID: queueTestGroupID(93),
				ItemID:  []byte("q-pace-1"),
				AtMS:    clk.NowMS(),
				Payload: []byte("value"),
			})
			return err
		})
	}()

	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("queue mutation returned before pacing, err = %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("queue mutation never started pacing")
	}

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("queue pacing blocked Close")
	}

	cancel()
	release()
	require.NoError(t, <-done)
}
