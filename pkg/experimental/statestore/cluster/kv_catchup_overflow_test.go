package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type pebbleKVCatchupNode struct {
	id       string
	addr     string
	fs       vfs.FS
	dir      string
	snap     *PebbleKVSnapshotter
	shard    *KVShard
	walCoord *wal.NodeWALCoordinator
	replica  *Replica
}

func newPebbleKVCatchupNode(
	t *testing.T,
	shardID uint32,
	nodeID string,
	addr string,
	clk sys.Clock,
	coord *MemCoordinator,
	mt *MemTransport,
	tailMaxBytes int,
	liveBufSize int,
	onIntercept func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error),
) *pebbleKVCatchupNode {
	t.Helper()
	walFS := sim.NewSimFS(sim.NewRand(uint64(shardID)*1000 + uint64(len(nodeID))*37 + uint64(nodeID[len(nodeID)-1])))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = walCoord.Close() })

	pebbleFS := vfs.NewMem()
	pebbleDir := "/data/" + nodeID + "-kv"
	snap, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           pebbleDir,
		FS:            pebbleFS,
		MemTableBytes: 2 << 20, // 2 MiB memtable so 512 KiB-1 MiB loop states flush into multiple SSTs
	})
	require.NoError(t, err)

	sh, err := OpenKVShard(KVShardConfig{
		ShardID:          shardID,
		Clock:            clk,
		WALCoord:         walCoord,
		Backend:          snap,
		OverlayBytes:     32 << 20,
		DeferEngineApply: true,
		CommitTracking:   true,
		StartFenced:      true,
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
		WALCoord:            walCoord,
		Coordinator:         coord,
		Transport:           mt,
		Store:               sh,
		TailMaxBytes:        tailMaxBytes,
		TailMaxRecords:      64,
		CatchupLiveBufSize:  liveBufSize,
		CatchupStallTimeout: 30 * time.Second,
		CatchupChunkBytes:   512 << 10,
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

	return &pebbleKVCatchupNode{
		id:       nodeID,
		addr:     addr,
		fs:       pebbleFS,
		dir:      pebbleDir,
		snap:     snap,
		shard:    sh,
		walCoord: walCoord,
		replica:  rep,
	}
}

func makeIncompressibleLoopState(key string, size int, seed uint64) []byte {
	val := make([]byte, size)
	x := seed ^ 0x9e3779b97f4a7c15
	if x == 0 {
		x = 1
	}
	for i := 0; i < len(val); i += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		rem := min(8, len(val)-i)
		for j := range rem {
			val[i+j] = byte(x >> (8 * j))
		}
	}
	copy(val, []byte(key+":"))
	return val
}

func writeKVLoopState(t *testing.T, ctx context.Context, sh *KVShard, key string, size int, fill byte) []byte {
	t.Helper()
	k := kvTestKey(t, kvstore.KindValue, "acct-loops", key)
	val := makeIncompressibleLoopState(key, size, uint64(fill)*2654435761+uint64(len(key)))
	err := sh.WithTable(func(tbl *kvengine.Table) error {
		_, err := tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: val,
		})
		return err
	})
	require.NoError(t, err)
	return val
}

func readKVLoopState(t *testing.T, ctx context.Context, sh *KVShard, key string) []byte {
	t.Helper()
	k := kvTestKey(t, kvstore.KindValue, "acct-loops", key)
	var got []byte
	err := sh.WithTable(func(tbl *kvengine.Table) error {
		_, val, err := tbl.Get(ctx, k, nil)
		if err != nil {
			return err
		}
		got = append([]byte(nil), val...)
		return nil
	})
	require.NoError(t, err)
	return got
}

// TestCatchupStartCodecRoundTripSkipLiveStreamAndInstanceID verifies wire
// encoding and backwards-compatible decoding for SkipLiveStream and
// SnapshotInstanceID.
func TestCatchupStartCodecRoundTripSkipLiveStreamAndInstanceID(t *testing.T) {
	req := CatchupStartReqMsg{
		ShardID:           7,
		Epoch:             2,
		Term:              3,
		SessionID:         99,
		FollowerID:        "n2",
		FollowerAddr:      "n2:9000",
		LocalTerm:         1,
		LocalLSN:          10,
		LocalPrefixHash:   0xabc,
		NeedsFullSnapshot: true,
		SkipLiveStream:    true,
		PacePrewarm:       true,
	}
	decReq, err := DecodeCatchupStartReq(EncodeCatchupStartReq(req))
	require.NoError(t, err)
	require.Equal(t, req, decReq)

	// Default booleans (SkipLiveStream=false, PacePrewarm=false) emit the same
	// fixed wire length so future trailing extensions cannot be misparsed.
	reqDefault := req
	reqDefault.SkipLiveStream = false
	reqDefault.PacePrewarm = false
	defaultWire := EncodeCatchupStartReq(reqDefault)
	fullWire := EncodeCatchupStartReq(req)
	require.Equal(t, len(defaultWire), len(fullWire), "expected fixed wire length regardless of SkipLiveStream/PacePrewarm")
	decDefault, err := DecodeCatchupStartReq(defaultWire)
	require.NoError(t, err)
	require.Equal(t, reqDefault, decDefault)

	// SkipLiveStream=true, PacePrewarm=false also emits fixed wire length.
	reqSkipOnly := req
	reqSkipOnly.PacePrewarm = false
	skipOnlyWire := EncodeCatchupStartReq(reqSkipOnly)
	require.Equal(t, len(defaultWire), len(skipOnlyWire), "expected fixed wire length for SkipLiveStream=true, PacePrewarm=false")
	decSkipOnly, err := DecodeCatchupStartReq(skipOnlyWire)
	require.NoError(t, err)
	require.Equal(t, reqSkipOnly, decSkipOnly)

	// Response with SnapshotInstanceID and no AuxSegments.
	resp := CatchupStartRespMsg{
		ShardID:            7,
		OK:                 true,
		SessionID:          99,
		Term:               3,
		SnapLSN:            42,
		PrefixHash:         0xdef,
		EngineTag:          KVPebbleSnapshotEngineTag,
		ColdBlocks:         []CatchupBlockInfo{{Filename: "000005.sst", Size: 1 << 20}},
		SnapshotInstanceID: 0x123456789abcdef0,
	}
	decResp, err := DecodeCatchupStartResp(EncodeCatchupStartResp(resp))
	require.NoError(t, err)
	require.Equal(t, resp, decResp)

	// Response with both AuxSegments and SnapshotInstanceID.
	respWithAux := resp
	respWithAux.AuxSegments = []CatchupAuxInfo{{Filename: "aux-1", Size: 4096, Kind: "idx", SegID: 1}}
	decRespWithAux, err := DecodeCatchupStartResp(EncodeCatchupStartResp(respWithAux))
	require.NoError(t, err)
	require.Equal(t, respWithAux, decRespWithAux)
}

// TestKVCatchupLiveOverflowDuringColdCopyPrewarmsAndConverges verifies that
// when a KV Pebble snapshot containing large (512 KiB-1 MiB) loop state values
// overflows the live subscriber buffer during the initial cold copy, the
// follower does NOT discard its progress and retry forever: it runs a
// copy-only prewarm pass (SkipLiveStream=true) to transfer immutable SSTs
// without attaching a live buffer, then reuses those SSTs in the final live
// round so only the small delta SSTs + metadata cross while Stream 0 runs,
// reaching InSync with full data parity.
func TestKVCatchupLiveOverflowDuringColdCopyPrewarmsAndConverges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const (
		shardID      uint32 = 1
		tailMaxBytes        = 2 << 20 // 2 MiB: a few 512 KiB KV live writes overflow sub.maxBytes
		liveBufSize         = 4
	)

	var (
		mu                sync.Mutex
		startReqs         []CatchupStartReqMsg
		prewarmSSTs       = make(map[string]int)
		finalLiveSSTs     = make(map[string]int)
		round1SID         uint64
		prewarmSID        uint64
		finalLiveSID      uint64
		overflowTriggered atomic.Bool
		blockLiveOnce     sync.Once
		liveBlocked       = make(chan struct{})
		releaseLive       = make(chan struct{})
		releaseLiveOnce   sync.Once
		burstStarted      = make(chan struct{})
		burstOnce         sync.Once
		burstDone         = make(chan struct{})
		expected          = make(map[string][]byte)
	)
	unblockLive := func() {
		releaseLiveOnce.Do(func() { close(releaseLive) })
	}
	defer unblockLive()

	primary := newPebbleKVCatchupNode(t, shardID, "n1", "n1:9000", clk, coord, mt, tailMaxBytes, liveBufSize,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			switch msgID {
			case MsgCatchupStartReq:
				req, err := DecodeCatchupStartReq(payload)
				if err == nil {
					mu.Lock()
					startReqs = append(startReqs, req)
					if round1SID == 0 && !req.SkipLiveStream {
						round1SID = req.SessionID
					} else if req.SkipLiveStream {
						prewarmSID = req.SessionID
					} else if prewarmSID != 0 && !req.SkipLiveStream {
						finalLiveSID = req.SessionID
					}
					mu.Unlock()
				}
			case MsgCatchupBlockChunkReq:
				req, err := DecodeCatchupChunkReq(payload)
				if err == nil && req.Filename != "" {
					mu.Lock()
					r1, pw, fl := round1SID, prewarmSID, finalLiveSID
					if req.SessionID == pw && strings.HasSuffix(req.Filename, ".sst") {
						prewarmSSTs[req.Filename]++
					} else if req.SessionID == fl && strings.HasSuffix(req.Filename, ".sst") {
						finalLiveSSTs[req.Filename]++
					}
					mu.Unlock()
					if req.SessionID == r1 && strings.HasSuffix(req.Filename, ".sst") {
						burstOnce.Do(func() {
							close(burstStarted)
							<-burstDone
						})
					}
				}
			}
			return next()
		},
	)

	follower := newPebbleKVCatchupNode(t, shardID, "n2", "n2:9000", clk, coord, mt, tailMaxBytes, liveBufSize,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch && !overflowTriggered.Load() {
				blockLiveOnce.Do(func() {
					close(liveBlocked)
					select {
					case <-releaseLive:
					case <-ctx.Done():
					}
				})
			}
			return next()
		},
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: primary.id, Addr: primary.addr, AZ: "az-a", BootID: primary.id + "-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: follower.id, Addr: follower.addr, AZ: "az-b", BootID: follower.id + "-boot", Voter: true},
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(primary.replica, clk, 60*time.Second)

	// Seed 12 large loop-state KV entries (512 KiB each = 6 MiB across multiple
	// Pebble SSTs with 2 MiB memtable).
	for i := range 12 {
		k := fmt.Sprintf("loop-seed-%02d", i)
		expected[k] = writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('A'+i))
	}
	require.NoError(t, primary.shard.FlushForSnapshot(ctx, primary.shard.CommittedLSN(), 0))
	require.NotZero(t, primary.shard.SnapshotInstanceID())

	// Add follower as a non-InSync replica so CatchupDone can register it as Expanding.
	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        follower.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))

	// While Round 1 is mid-way through copying its first SST, write a burst of
	// large 512 KiB KV loop updates while the slow link delays round 1's first
	// live batch -> deterministically overflows sub.ch / sub.maxBytes!
	go func() {
		defer close(burstDone)
		select {
		case <-burstStarted:
		case <-ctx.Done():
			return
		}
		// Write 1 large record to launch the blocked live batch RPC, then wait
		// for it to block on the follower's slow link before bursting past the
		// 2 MiB / 4-record live buffer cap.
		v0 := writeKVLoopState(t, ctx, primary.shard, "loop-live-00", 512<<10, '0')
		mu.Lock()
		expected["loop-live-00"] = v0
		mu.Unlock()
		select {
		case <-liveBlocked:
		case <-ctx.Done():
			return
		}
		for i := 1; i <= 8; i++ {
			k := fmt.Sprintf("loop-live-%02d", i)
			v := writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('1'+i))
			mu.Lock()
			expected[k] = v
			mu.Unlock()
		}
		overflowTriggered.Store(true)
		unblockLive()
	}()

	catchupFS := sim.NewSimFS(sim.NewRand(7701))
	require.NoError(t, follower.replica.RunFullCatchup(ctx, primary.addr, catchupFS))
	<-burstDone

	// Verify Round 1 overflowed, a prewarm pass ran with SkipLiveStream=true,
	// and the final live round reused the immutable SSTs transferred in prewarm.
	require.GreaterOrEqual(t, primary.replica.Tail().OverflowedSubscribers(), uint64(1),
		"expected Round 1 live buffer overflow during cold copy")

	mu.Lock()
	var sawPrewarm, sawFinalLive bool
	for _, r := range startReqs {
		if r.SkipLiveStream {
			sawPrewarm = true
		} else if sawPrewarm {
			sawFinalLive = true
		}
	}
	reusedCount := 0
	for sst := range prewarmSSTs {
		if finalLiveSSTs[sst] == 0 {
			reusedCount++
		}
	}
	mu.Unlock()

	require.True(t, sawPrewarm, "expected follower to run SkipLiveStream prewarm pass after cold-copy live overflow")
	require.True(t, sawFinalLive, "expected follower to run final live catchup round after prewarm")
	require.Greater(t, reusedCount, 0, "expected final live round to reuse immutable SSTs copied during prewarm (prewarm=%v final=%v)", prewarmSSTs, finalLiveSSTs)

	// Wait for follower to reach InSync and verify post-catchup writes replicate.
	require.Eventually(t, func() bool {
		row, ok := coord.Table().Shard(shardID)
		return ok && slices.Contains(row.InSync, follower.id)
	}, 10*time.Second, 10*time.Millisecond, "follower did not reach InSync")

	// Apply updated InSync table on both primary and follower and verify post-catchup write replicates.
	inSyncTbl := coord.Table()
	require.NoError(t, primary.replica.ApplyTable(ctx, inSyncTbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, inSyncTbl))
	postVal := writeKVLoopState(t, ctx, primary.shard, "loop-post-catchup", 512<<10, 'Z')
	mu.Lock()
	expected["loop-post-catchup"] = postVal
	mu.Unlock()

	require.Eventually(t, func() bool {
		_, pLSN, _, _ := primary.shard.WALState()
		_, fLSN, _, _ := follower.shard.WALState()
		return fLSN >= pLSN && follower.shard.CommittedLSN() >= pLSN
	}, 5*time.Second, 10*time.Millisecond)

	// Verify exact WAL hash parity and full value parity for every seeded,
	// live-burst, and post-catchup KV loop state.
	_, pLSN, _, pHash := primary.shard.WALState()
	_, fLSN, _, fHash := follower.shard.WALState()
	require.Equal(t, pLSN, fLSN)
	require.Equal(t, pHash, fHash)

	mu.Lock()
	defer mu.Unlock()
	for k, want := range expected {
		got := readKVLoopState(t, ctx, follower.shard, k)
		require.True(t, bytes.Equal(want, got), "value mismatch for key %s", k)
	}

	require.Zero(t, primary.replica.ActiveCatchupSessions())
	require.Zero(t, primary.replica.Tail().Stats().Subscribers)
	require.False(t, primary.replica.CatchupPacingStats().Active, "pacing must be OFF once follower is InSync")
}

// TestKVCatchupLiveOverflowInstanceIDRotationInvalidatesReuseCache verifies
// that if a primary's SnapshotInstanceID changes between rounds (e.g. DB
// reopen or snapshot replacement), the follower discards its cached SSTs and
// copies cleanly from the new instance without ever mixing SSTs across DBs.
func TestKVCatchupLiveOverflowInstanceIDRotationInvalidatesReuseCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const shardID uint32 = 1
	var (
		mu            sync.Mutex
		round1SID     uint64
		finalLiveSID  uint64
		finalLiveSSTs = make(map[string]int)
		rotated       atomic.Bool
		burstStarted  = make(chan struct{})
		burstOnce     sync.Once
		burstDone     = make(chan struct{})
		liveBlocked   = make(chan struct{})
		blockLiveOnce sync.Once
		releaseLive   = make(chan struct{})
		releaseOnce   sync.Once
		overflowArmed atomic.Bool
		expected      = make(map[string][]byte)
	)
	unblockLive := func() { releaseOnce.Do(func() { close(releaseLive) }) }
	defer unblockLive()

	var primary *pebbleKVCatchupNode
	primary = newPebbleKVCatchupNode(t, shardID, "n1", "n1:9000", clk, coord, mt, 2<<20, 4,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			switch msgID {
			case MsgCatchupStartReq:
				req, err := DecodeCatchupStartReq(payload)
				if err == nil {
					// Simulate primary DB instance rotation before the final live round.
					if !req.SkipLiveStream && overflowArmed.Load() && rotated.CompareAndSwap(false, true) {
						primary.snap.instanceID.Store(nextSnapshotInstanceID())
					}
					mu.Lock()
					if round1SID == 0 && !req.SkipLiveStream {
						round1SID = req.SessionID
					} else if !req.SkipLiveStream && rotated.Load() {
						finalLiveSID = req.SessionID
					}
					mu.Unlock()
				}
			case MsgCatchupBlockChunkReq:
				req, err := DecodeCatchupChunkReq(payload)
				if err == nil && req.Filename != "" {
					mu.Lock()
					if req.SessionID == round1SID && strings.HasSuffix(req.Filename, ".sst") {
						mu.Unlock()
						burstOnce.Do(func() {
							close(burstStarted)
							<-burstDone
						})
					} else {
						if req.SessionID == finalLiveSID && strings.HasSuffix(req.Filename, ".sst") {
							finalLiveSSTs[req.Filename]++
						}
						mu.Unlock()
					}
				}
			}
			return next()
		},
	)

	follower := newPebbleKVCatchupNode(t, shardID, "n2", "n2:9000", clk, coord, mt, 2<<20, 4,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch && !overflowArmed.Load() {
				blockLiveOnce.Do(func() {
					close(liveBlocked)
					select {
					case <-releaseLive:
					case <-ctx.Done():
					}
				})
			}
			return next()
		},
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: primary.id, Addr: primary.addr, AZ: "az-a", BootID: primary.id + "-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: follower.id, Addr: follower.addr, AZ: "az-b", BootID: follower.id + "-boot", Voter: true},
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(primary.replica, clk, 60*time.Second)

	for i := range 8 {
		k := fmt.Sprintf("rot-seed-%02d", i)
		expected[k] = writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('a'+i))
	}
	require.NoError(t, primary.shard.FlushForSnapshot(ctx, primary.shard.CommittedLSN(), 0))

	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        follower.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))

	go func() {
		defer close(burstDone)
		select {
		case <-burstStarted:
		case <-ctx.Done():
			return
		}
		v0 := writeKVLoopState(t, ctx, primary.shard, "rot-live-00", 512<<10, '0')
		mu.Lock()
		expected["rot-live-00"] = v0
		mu.Unlock()
		select {
		case <-liveBlocked:
		case <-ctx.Done():
			return
		}
		for i := 1; i <= 6; i++ {
			k := fmt.Sprintf("rot-live-%02d", i)
			v := writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('1'+i))
			mu.Lock()
			expected[k] = v
			mu.Unlock()
		}
		overflowArmed.Store(true)
		unblockLive()
	}()

	require.NoError(t, follower.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(7702))))
	<-burstDone

	require.True(t, rotated.Load(), "expected SnapshotInstanceID rotation before final live round")
	mu.Lock()
	require.NotEmpty(t, finalLiveSSTs, "after SnapshotInstanceID rotation, final live round must re-download SSTs rather than reusing cached files")
	mu.Unlock()

	require.Eventually(t, func() bool {
		row, ok := coord.Table().Shard(shardID)
		return ok && slices.Contains(row.InSync, follower.id)
	}, 10*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	for k, want := range expected {
		got := readKVLoopState(t, ctx, follower.shard, k)
		require.True(t, bytes.Equal(want, got), "value mismatch for key %s", k)
	}
}

// TestKVCatchupPersistentSlowLinkContinuousWritesConverges is a deterministic
// SimClock simulation of a KV follower on a persistent slow link (never
// removed!) while a continuous primary writer writes 512 KiB loop states faster
// than the unpaced link can absorb. The expected outcome is that catchup does
// NOT retry forever: the follower converges to InSync with full WAL and value
// parity while the slow link and continuous writer remain active, and primary
// pacing releases cleanly at InSync.
func TestKVCatchupPersistentSlowLinkContinuousWritesConverges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const (
		shardID         uint32 = 1
		tailMaxBytes           = 2 << 20 // 2 MiB: 4 x 512 KiB writes fill sub.maxBytes
		liveBufSize            = 4
		chunkDelay             = 120 * time.Millisecond
		liveBatchDelay         = 250 * time.Millisecond
		writeInterval          = 5 * time.Millisecond // unpaced ~100 MiB/s >> slow link; paced (100ms) = 5 MiB/s < slow link
		loopPayloadSize        = 512 << 10
	)

	var (
		slowLinkActive atomic.Bool
		mu             sync.Mutex
		expected       = make(map[string][]byte)
		prewarmSeen    atomic.Int32
	)

	primary := newPebbleKVCatchupNode(t, shardID, "n1", "n1:9000", clk, coord, mt, tailMaxBytes, liveBufSize,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupStartReq {
				if req, err := DecodeCatchupStartReq(payload); err == nil && req.SkipLiveStream {
					prewarmSeen.Add(1)
				}
			}
			if slowLinkActive.Load() && msgID == MsgCatchupBlockChunkReq {
				if req, err := DecodeCatchupChunkReq(payload); err == nil && req.Filename != "" {
					_ = sleepClock(ctx, clk, chunkDelay)
				}
			}
			return next()
		},
	)
	follower := newPebbleKVCatchupNode(t, shardID, "n2", "n2:9000", clk, coord, mt, tailMaxBytes, liveBufSize,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if slowLinkActive.Load() && (msgID == MsgCatchupLiveBatch || msgID == MsgReplBatch) {
				_ = sleepClock(ctx, clk, liveBatchDelay)
			}
			return next()
		},
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: primary.id, Addr: primary.addr, AZ: "az-a", BootID: primary.id + "-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: follower.id, Addr: follower.addr, AZ: "az-b", BootID: follower.id + "-boot", Voter: true},
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(primary.replica, clk, 60*time.Second)

	// Seed 16 x 512 KiB = 8 MiB across multiple Pebble SSTs so cold copy spans
	// multiple live-buffer overflow windows on the persistent slow link.
	for i := range 16 {
		k := fmt.Sprintf("sim-seed-%02d", i)
		expected[k] = writeKVLoopState(t, ctx, primary.shard, k, loopPayloadSize, byte('A'+i))
		if (i+1)%4 == 0 {
			require.NoError(t, primary.shard.FlushForSnapshot(ctx, primary.shard.CommittedLSN(), 0))
		}
	}

	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        follower.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))

	// Turn on the persistent slow link and continuous writer BEFORE catchup
	// starts, and keep BOTH running until the follower is InSync.
	slowLinkActive.Store(true)

	stopClock := make(chan struct{})
	clockDone := make(chan struct{})
	go func() {
		defer close(clockDone)
		ticks := 0
		for {
			select {
			case <-stopClock:
				return
			default:
			}
			clk.Advance(time.Millisecond)
			ticks++
			if ticks%250 == 0 {
				grantKVTestLease(primary.replica, clk, 60*time.Second)
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()

	stopWriter := make(chan struct{})
	writerDone := make(chan struct{})
	var writerErr atomic.Value
	var liveWrites atomic.Int32
	go func() {
		defer close(writerDone)
		seq := 0
		for {
			select {
			case <-stopWriter:
				return
			default:
			}
			k := fmt.Sprintf("sim-live-%03d", seq)
			seq++
			val := makeIncompressibleLoopState(k, loopPayloadSize, uint64(seq)*1000003+7)
			err := primary.shard.WithTable(func(tbl *kvengine.Table) error {
				_, err := tbl.Set(ctx, kvstore.SetReq{
					Key:   kvTestKey(t, kvstore.KindValue, "acct-loops", k),
					Value: val,
				})
				return err
			})
			if err != nil {
				if errors.Is(err, kvstore.ErrOverlayFull) {
					_ = sleepClock(ctx, clk, writeInterval)
					continue
				}
				if ctx.Err() == nil {
					writerErr.CompareAndSwap(nil, err)
				}
				return
			}
			mu.Lock()
			expected[k] = val
			mu.Unlock()
			liveWrites.Add(1)
			if err := sleepClock(ctx, clk, writeInterval); err != nil {
				return
			}
		}
	}()

	catchupErr := follower.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8801)))
	if catchupErr != nil {
		close(stopWriter)
		<-writerDone
		close(stopClock)
		<-clockDone
		t.Fatalf("RunFullCatchup failed under persistent slow link + continuous KV writes: %v", catchupErr)
	}

	// Wait for follower to enter InSync while slow link and continuous writer remain active.
	require.Eventually(t, func() bool {
		row, ok := coord.Table().Shard(shardID)
		return ok && slices.Contains(row.InSync, follower.id)
	}, 15*time.Second, 5*time.Millisecond, "follower did not reach InSync while persistent slow link and continuous writer were active")

	close(stopWriter)
	<-writerDone
	// Apply InSync table so both replicas converge to the final write before stopping clock.
	inSyncTbl := coord.Table()
	require.NoError(t, primary.replica.ApplyTable(ctx, inSyncTbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, inSyncTbl))
	require.Eventually(t, func() bool {
		_, pLSN, _, _ := primary.shard.WALState()
		_, fLSN, _, _ := follower.shard.WALState()
		return fLSN >= pLSN && follower.shard.CommittedLSN() >= pLSN
	}, 10*time.Second, 5*time.Millisecond)

	close(stopClock)
	<-clockDone

	if v := writerErr.Load(); v != nil {
		t.Fatalf("continuous writer error: %v", v)
	}
	require.Greater(t, liveWrites.Load(), int32(4), "expected continuous KV writes throughout catchup")
	require.GreaterOrEqual(t, primary.replica.Tail().OverflowedSubscribers(), uint64(1), "expected slow link to trigger live-buffer overflow during cold copy")
	require.GreaterOrEqual(t, prewarmSeen.Load(), int32(1), "expected prewarm pass after live-buffer overflow")

	_, pLSN, _, pHash := primary.shard.WALState()
	_, fLSN, _, fHash := follower.shard.WALState()
	require.Equal(t, pLSN, fLSN)
	require.Equal(t, pHash, fHash)

	mu.Lock()
	defer mu.Unlock()
	for k, want := range expected {
		got := readKVLoopState(t, ctx, follower.shard, k)
		require.True(t, bytes.Equal(want, got), "value mismatch for key %s", k)
	}

	require.Zero(t, primary.replica.ActiveCatchupSessions())
	require.Zero(t, primary.replica.Tail().Stats().Subscribers)
	require.False(t, primary.replica.CatchupPacingStats().Active)
}

// TestKVCatchupLiveOverflowCompactionPrunesStaleSSTs verifies that when Pebble
// flushes/compacts between the prewarm pass and the final live round, stale
// SSTs cached during prewarm are pruned before ResetFromSnapshot so Pebble
// opens cleanly with the exact final manifest and latest values.
func TestKVCatchupLiveOverflowCompactionPrunesStaleSSTs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const shardID uint32 = 1
	var (
		mu              sync.Mutex
		round1SID       uint64
		prewarmDoneOnce sync.Once
		prewarmDoneRan  atomic.Bool
		prewarmSSTs     = make(map[string]struct{})
		finalSSTs       = make(map[string]struct{})
		burstStarted    = make(chan struct{})
		burstOnce       sync.Once
		burstDone       = make(chan struct{})
		liveBlocked     = make(chan struct{})
		blockLiveOnce   sync.Once
		releaseLive     = make(chan struct{})
		releaseOnce     sync.Once
		overflowDone    atomic.Bool
		expected        = make(map[string][]byte)
	)
	unblockLive := func() { releaseOnce.Do(func() { close(releaseLive) }) }
	defer unblockLive()

	var primary *pebbleKVCatchupNode
	primary = newPebbleKVCatchupNode(t, shardID, "n1", "n1:9000", clk, coord, mt, 2<<20, 4,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			switch msgID {
			case MsgCatchupStartReq:
				req, err := DecodeCatchupStartReq(payload)
				if err == nil {
					mu.Lock()
					if round1SID == 0 && !req.SkipLiveStream {
						round1SID = req.SessionID
					}
					mu.Unlock()
					// Between prewarm completion and the final live round,
					// overwrite all seeded keys across multiple flushes so
					// Pebble compacts away at least one prewarmed SST.
					if !req.SkipLiveStream && overflowDone.Load() {
						prewarmDoneOnce.Do(func() {
							prewarmDoneRan.Store(true)
							for pass := range 4 {
								for i := range 8 {
									k := fmt.Sprintf("cmp-seed-%02d", i)
									v := writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('M'+pass*8+i))
									mu.Lock()
									expected[k] = v
									mu.Unlock()
								}
								_ = primary.shard.FlushForSnapshot(ctx, primary.shard.CommittedLSN(), 0)
							}
						})
					}
					respID, respPayload, nextErr := next()
					if nextErr == nil && respID == MsgCatchupStartResp {
						if resp, decErr := DecodeCatchupStartResp(respPayload); decErr == nil && resp.OK {
							mu.Lock()
							if req.SkipLiveStream {
								for _, b := range resp.ColdBlocks {
									if strings.HasSuffix(b.Filename, ".sst") {
										prewarmSSTs[b.Filename] = struct{}{}
									}
								}
							} else if overflowDone.Load() {
								clear(finalSSTs)
								for _, b := range resp.ColdBlocks {
									if strings.HasSuffix(b.Filename, ".sst") {
										finalSSTs[b.Filename] = struct{}{}
									}
								}
							}
							mu.Unlock()
						}
					}
					return respID, respPayload, nextErr
				}
			case MsgCatchupBlockChunkReq:
				req, err := DecodeCatchupChunkReq(payload)
				if err == nil && req.Filename != "" {
					mu.Lock()
					r1 := round1SID
					mu.Unlock()
					if req.SessionID == r1 && strings.HasSuffix(req.Filename, ".sst") {
						burstOnce.Do(func() {
							close(burstStarted)
							<-burstDone
						})
					}
				}
			}
			return next()
		},
	)
	follower := newPebbleKVCatchupNode(t, shardID, "n2", "n2:9000", clk, coord, mt, 2<<20, 4,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch && !overflowDone.Load() {
				blockLiveOnce.Do(func() {
					close(liveBlocked)
					select {
					case <-releaseLive:
					case <-ctx.Done():
					}
				})
			}
			return next()
		},
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: primary.id, Addr: primary.addr, AZ: "az-a", BootID: primary.id + "-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: follower.id, Addr: follower.addr, AZ: "az-b", BootID: follower.id + "-boot", Voter: true},
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(primary.replica, clk, 60*time.Second)

	for i := range 8 {
		k := fmt.Sprintf("cmp-seed-%02d", i)
		expected[k] = writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('a'+i))
	}
	require.NoError(t, primary.shard.FlushForSnapshot(ctx, primary.shard.CommittedLSN(), 0))

	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        follower.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))

	go func() {
		defer close(burstDone)
		select {
		case <-burstStarted:
		case <-ctx.Done():
			return
		}
		v0 := writeKVLoopState(t, ctx, primary.shard, "cmp-live-00", 512<<10, '0')
		mu.Lock()
		expected["cmp-live-00"] = v0
		mu.Unlock()
		select {
		case <-liveBlocked:
		case <-ctx.Done():
			return
		}
		for i := 1; i <= 6; i++ {
			k := fmt.Sprintf("cmp-live-%02d", i)
			v := writeKVLoopState(t, ctx, primary.shard, k, 512<<10, byte('1'+i))
			mu.Lock()
			expected[k] = v
			mu.Unlock()
		}
		overflowDone.Store(true)
		unblockLive()
	}()

	require.NoError(t, follower.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8802))))
	<-burstDone

	require.Eventually(t, func() bool {
		row, ok := coord.Table().Shard(shardID)
		return ok && slices.Contains(row.InSync, follower.id)
	}, 10*time.Second, 10*time.Millisecond)

	require.True(t, prewarmDoneRan.Load(), "expected overwrite+compaction hook between prewarm and final live round")

	mu.Lock()
	var staleSSTs []string
	for sst := range prewarmSSTs {
		if _, ok := finalSSTs[sst]; !ok {
			staleSSTs = append(staleSSTs, sst)
		}
	}
	mu.Unlock()
	require.NotEmpty(t, prewarmSSTs, "expected prewarm pass to observe SSTs")
	require.NotEmpty(t, finalSSTs, "expected final live round to observe SSTs")
	require.NotEmpty(t, staleSSTs, "expected Pebble compaction between prewarm and final round to obsolete at least one prewarm SST")

	entries, err := follower.fs.List(follower.dir)
	require.NoError(t, err)
	for _, stale := range staleSSTs {
		require.NotContains(t, entries, stale, "stale compacted prewarm SST %s was not pruned from follower Pebble dir", stale)
	}

	mu.Lock()
	defer mu.Unlock()
	for k, want := range expected {
		got := readKVLoopState(t, ctx, follower.shard, k)
		require.True(t, bytes.Equal(want, got), "value mismatch for key %s after compaction + pruning", k)
	}
}

// TestKVCatchupLiveOverflowExhaustsRoundsFailsCleanly verifies the failure
// guardrail: when EVERY live round overflows (e.g. permanently broken live
// stream), RunFullCatchup bounds its overflow rounds, aborts cleanly, wipes
// staging via AbortSnapshotInstall while keeping NeedsCatchup + IsFenced,
// unpins all primary checkpoints, and releases primary write pacing.
func TestKVCatchupLiveOverflowExhaustsRoundsFailsCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const shardID uint32 = 1
	var (
		mu             sync.Mutex
		liveRounds     int
		prewarmRounds  int
		liveSessionIDs = make(map[uint64]bool)
		burstStarted   = make(map[uint64]bool)
		liveBlockMu    sync.Mutex
		liveBlockCh    = make(chan struct{})
		seq            atomic.Int32
	)
	blockLive := func() {
		liveBlockMu.Lock()
		liveBlockCh = make(chan struct{})
		liveBlockMu.Unlock()
	}
	unblockLive := func() {
		liveBlockMu.Lock()
		select {
		case <-liveBlockCh:
		default:
			close(liveBlockCh)
		}
		liveBlockMu.Unlock()
	}
	defer unblockLive()

	var primary *pebbleKVCatchupNode
	primary = newPebbleKVCatchupNode(t, shardID, "n1", "n1:9000", clk, coord, mt, 2<<20, 2,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			switch msgID {
			case MsgCatchupStartReq:
				req, err := DecodeCatchupStartReq(payload)
				if err == nil {
					mu.Lock()
					if req.SkipLiveStream {
						prewarmRounds++
					} else {
						liveRounds++
						liveSessionIDs[req.SessionID] = true
						blockLive()
					}
					mu.Unlock()
				}
			case MsgCatchupBlockChunkReq:
				req, err := DecodeCatchupChunkReq(payload)
				if err == nil && req.Filename != "" {
					mu.Lock()
					isLive := liveSessionIDs[req.SessionID]
					firstForSess := isLive && !burstStarted[req.SessionID]
					if firstForSess {
						burstStarted[req.SessionID] = true
					}
					mu.Unlock()
					if firstForSess {
						// Burst large KV writes while live batches are held so
						// sub.maxBytes=2 MiB overflows BEFORE handleCatchupChunk
						// reads the chunk on every live round.
						beforeOverflow := primary.replica.Tail().OverflowedSubscribers()
						for primary.replica.Tail().OverflowedSubscribers() == beforeOverflow {
							n := seq.Add(1)
							writeKVLoopState(t, ctx, primary.shard, fmt.Sprintf("fail-live-%03d", n), 512<<10, byte('0'+(n%10)))
						}
						unblockLive()
					}
				}
			}
			return next()
		},
	)

	follower := newPebbleKVCatchupNode(t, shardID, "n2", "n2:9000", clk, coord, mt, 2<<20, 2,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch {
				liveBlockMu.Lock()
				ch := liveBlockCh
				liveBlockMu.Unlock()
				select {
				case <-ch:
				case <-ctx.Done():
				}
			}
			return next()
		},
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: primary.id, Addr: primary.addr, AZ: "az-a", BootID: primary.id + "-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: follower.id, Addr: follower.addr, AZ: "az-b", BootID: follower.id + "-boot", Voter: true},
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	grantKVTestLease(primary.replica, clk, 60*time.Second)

	for i := range 6 {
		writeKVLoopState(t, ctx, primary.shard, fmt.Sprintf("fail-seed-%02d", i), 512<<10, byte('A'+i))
	}
	require.NoError(t, primary.shard.FlushForSnapshot(ctx, primary.shard.CommittedLSN(), 0))

	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        follower.id,
	})
	require.NoError(t, err)
	require.NoError(t, primary.replica.ApplyTable(ctx, tbl))
	require.NoError(t, follower.replica.ApplyTable(ctx, tbl))

	err = follower.replica.RunFullCatchup(ctx, primary.addr, sim.NewSimFS(sim.NewRand(8803)))
	require.Error(t, err)
	require.ErrorIs(t, err, ErrCatchupAborted)
	require.Contains(t, err.Error(), errCatchupLiveOverflow.Error())

	mu.Lock()
	gotPrewarm, gotLive := prewarmRounds, liveRounds
	mu.Unlock()
	require.Equal(t, maxCatchupOverflowRounds, gotPrewarm, "expected bounded prewarm rounds")
	require.Equal(t, maxCatchupOverflowRounds+1, gotLive, "expected bounded live rounds")

	// Follower must fail closed and clean up staging; primary must release all
	// pins, subscribers, and write pacing immediately.
	require.True(t, follower.shard.NeedsCatchup())
	require.True(t, follower.shard.IsFenced())
	require.Eventually(t, func() bool {
		return primary.replica.ActiveCatchupSessions() == 0 &&
			primary.replica.Tail().Stats().Subscribers == 0 &&
			!primary.replica.CatchupPacingStats().Active
	}, 5*time.Second, 10*time.Millisecond)

	// Verify VFS directly: the durable <dir>.marker/install.inprogress
	// fail-closed marker MUST remain on the follower until a future catchup
	// completes, while zero staging (.install) or checkpoint pin (.pin*)
	// directories remain on either follower or primary.
	followerEntries, listErr := follower.fs.List("/data")
	require.NoError(t, listErr)
	require.Contains(t, followerEntries, "n2-kv.marker",
		"expected durable fail-closed install marker dir to remain on follower")
	_, statErr := follower.fs.Stat("/data/n2-kv.marker/" + installmarker.FileName)
	require.NoError(t, statErr,
		"expected durable fail-closed install marker file to remain on follower")
	for _, entry := range followerEntries {
		require.False(t, strings.HasSuffix(entry, ".install") || strings.Contains(entry, ".pin"),
			"unexpected leftover follower staging/pin dir: %s", entry)
	}
	primaryEntries, listErr := primary.fs.List("/data")
	require.NoError(t, listErr)
	for _, entry := range primaryEntries {
		require.False(t, strings.HasSuffix(entry, ".install") || strings.Contains(entry, ".pin"),
			"unexpected leftover primary staging/pin dir: %s", entry)
	}
}

// TestIdemPebbleCatchupLiveOverflowDuringColdCopyPrewarmsAndConverges verifies
// that the shared Pebble FileSnapshotStore path on IdemStore (idem-pebble/1)
// also recovers from live-buffer overflow during cold copy via prewarm + SST
// reuse and reaches InSync with exact key parity.
func TestIdemPebbleCatchupLiveOverflowDuringColdCopyPrewarmsAndConverges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const shardID uint32 = 2
	const liveBufSize = 4

	openIdemNode := func(
		nodeID, addr string,
		seed uint64,
		onIntercept func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error),
	) (*IdemStore, *Replica) {
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })
		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:             shardID,
			Clock:               clk,
			WALCoord:            wc,
			DefaultTTL:          24 * time.Hour,
			CommitTracking:      true,
			StartFenced:         true,
			PebbleDir:           "/data/" + nodeID + "-idem",
			PebbleFS:            vfs.NewMem(),
			PebbleMemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idem.Close() })

		rep, err := NewReplica(ReplicaConfig{
			ShardID:             shardID,
			Kind:                ShardKindIdem,
			NodeID:              nodeID,
			BootID:              nodeID + "-boot",
			SelfAddr:            addr,
			Clock:               clk,
			WALCoord:            wc,
			Coordinator:         coord,
			Transport:           mt,
			IdemStore:           idem,
			TailMaxBytes:        1 << 20,
			TailMaxRecords:      64,
			CatchupLiveBufSize:  liveBufSize,
			CatchupStallTimeout: 30 * time.Second,
			CatchupChunkBytes:   16 << 10,
			ResolveAddr:         func(id string) string { return id + ":9000" },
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
		return idem, rep
	}

	var (
		mu             sync.Mutex
		round1SID      uint64
		prewarmSIDs    = make(map[uint64]bool)
		finalLiveSID   uint64
		prewarmSSTs    = make(map[string]struct{})
		finalManifest  = make(map[string]struct{})
		finalReqSSTs   = make(map[string]struct{})
		prewarmSeen    atomic.Int32
		burstStarted   = make(chan struct{})
		burstOnce      sync.Once
		burstDone      = make(chan struct{})
		liveBlocked    = make(chan struct{})
		blockLiveOnce  sync.Once
		releaseLive    = make(chan struct{})
		releaseOnce    sync.Once
		overflowDone   atomic.Bool
		expectedClaims = make(map[string]ulid.ULID)
	)
	unblockLive := func() { releaseOnce.Do(func() { close(releaseLive) }) }
	defer unblockLive()

	var pIdem *IdemStore
	pIdem, pRep := openIdemNode("n1", "n1:9000", 9101,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			switch msgID {
			case MsgCatchupStartReq:
				if req, err := DecodeCatchupStartReq(payload); err == nil {
					mu.Lock()
					if round1SID == 0 && !req.SkipLiveStream {
						round1SID = req.SessionID
					} else if req.SkipLiveStream {
						prewarmSIDs[req.SessionID] = true
					} else {
						finalLiveSID = req.SessionID
					}
					mu.Unlock()
					if req.SkipLiveStream {
						prewarmSeen.Add(1)
						// finish compaction before the prewarm snapshot.  if
						// pebble replaces both SSTs between snapshots, the
						// follower has no file to reuse.
						if err := pIdem.FileSnapshotStore().FlushForSnapshot(ctx, pIdem.CommittedLSN(), 0); err != nil {
							return 0, nil, err
						}
						if err := pIdem.pebble.db.Compact(ctx, nil, []byte{0xff}, false); err != nil {
							return 0, nil, err
						}
					}
					respID, respPayload, nextErr := next()
					if nextErr == nil && respID == MsgCatchupStartResp {
						if resp, decErr := DecodeCatchupStartResp(respPayload); decErr == nil && resp.OK && !req.SkipLiveStream && req.SessionID != round1SID {
							mu.Lock()
							clear(finalManifest)
							for _, b := range resp.ColdBlocks {
								if strings.HasSuffix(b.Filename, ".sst") {
									finalManifest[b.Filename] = struct{}{}
								}
							}
							mu.Unlock()
						}
					}
					return respID, respPayload, nextErr
				}
			case MsgCatchupBlockChunkReq:
				if req, err := DecodeCatchupChunkReq(payload); err == nil && req.Filename != "" {
					mu.Lock()
					r1 := round1SID
					isPrewarm := prewarmSIDs[req.SessionID]
					isFinal := finalLiveSID != 0 && req.SessionID == finalLiveSID
					if strings.HasSuffix(req.Filename, ".sst") {
						if isPrewarm {
							prewarmSSTs[req.Filename] = struct{}{}
						} else if isFinal {
							finalReqSSTs[req.Filename] = struct{}{}
						}
					}
					mu.Unlock()
					if req.SessionID == r1 && strings.HasSuffix(req.Filename, ".sst") {
						burstOnce.Do(func() {
							close(burstStarted)
							<-burstDone
						})
					}
				}
			}
			return next()
		},
	)
	fIdem, fRep := openIdemNode("n2", "n2:9000", 9102,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupLiveBatch && !overflowDone.Load() {
				blockLiveOnce.Do(func() {
					close(liveBlocked)
					select {
					case <-releaseLive:
					case <-ctx.Done():
					}
				})
			}
			return next()
		},
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot", Voter: true},
		},
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot", Voter: true},
	})
	require.NoError(t, err)
	require.NoError(t, pRep.ApplyTable(ctx, tbl))
	grantKVTestLease(pRep, clk, 60*time.Second)

	// Seed enough idempotency keys to produce Pebble SSTs.
	for i := range 256 {
		k := fmt.Sprintf("idem-seed-%04d", i)
		runID := idemTestRun(i + 1)
		got, st, err := pIdem.Claim(ctx, "acct", k, runID, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		require.Equal(t, runID, got)
		expectedClaims[k] = runID
	}
	require.NoError(t, pIdem.FileSnapshotStore().FlushForSnapshot(ctx, pIdem.CommittedLSN(), 0))

	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        "n2",
	})
	require.NoError(t, err)
	require.NoError(t, pRep.ApplyTable(ctx, tbl))
	require.NoError(t, fRep.ApplyTable(ctx, tbl))

	go func() {
		defer close(burstDone)
		select {
		case <-burstStarted:
		case <-ctx.Done():
			return
		}
		r0 := idemTestRun(1000)
		_, _, err := pIdem.Claim(ctx, "acct", "idem-live-00", r0, 24*time.Hour)
		require.NoError(t, err)
		mu.Lock()
		expectedClaims["idem-live-00"] = r0
		mu.Unlock()
		select {
		case <-liveBlocked:
		case <-ctx.Done():
			return
		}
		for i := 1; i <= 12; i++ {
			k := fmt.Sprintf("idem-live-%02d", i)
			rid := idemTestRun(1000 + i)
			_, _, err := pIdem.Claim(ctx, "acct", k, rid, 24*time.Hour)
			require.NoError(t, err)
			mu.Lock()
			expectedClaims[k] = rid
			mu.Unlock()
		}
		overflowDone.Store(true)
		unblockLive()
	}()

	require.NoError(t, fRep.RunFullCatchup(ctx, "n1:9000", sim.NewSimFS(sim.NewRand(8804))))
	<-burstDone

	require.GreaterOrEqual(t, pRep.Tail().OverflowedSubscribers(), uint64(1))
	require.GreaterOrEqual(t, prewarmSeen.Load(), int32(1))
	mu.Lock()
	reusedCount := 0
	for sst := range finalManifest {
		if _, wasPrewarmed := prewarmSSTs[sst]; wasPrewarmed {
			if _, reRequested := finalReqSSTs[sst]; !reRequested {
				reusedCount++
			}
		}
	}
	mu.Unlock()
	require.Greater(t, reusedCount, 0, "expected final live round on idem-pebble to reuse prewarmed SSTs without re-downloading")
	require.Eventually(t, func() bool {
		row, ok := coord.Table().Shard(shardID)
		return ok && slices.Contains(row.InSync, "n2")
	}, 10*time.Second, 10*time.Millisecond)

	inSyncTbl := coord.Table()
	require.NoError(t, pRep.ApplyTable(ctx, inSyncTbl))
	require.NoError(t, fRep.ApplyTable(ctx, inSyncTbl))

	_, pLSN, _, pHash := pIdem.WALState()
	_, fLSN, _, fHash := fIdem.WALState()
	require.Equal(t, pLSN, fLSN)
	require.Equal(t, pHash, fHash)

	mu.Lock()
	defer mu.Unlock()
	for k, wantRun := range expectedClaims {
		gotRun, st, err := fIdem.LookupContext(ctx, "acct", k)
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, st, "missing key %s on follower", k)
		require.Equal(t, wantRun, gotRun)
	}
	require.Zero(t, pRep.ActiveCatchupSessions())
	require.Zero(t, pRep.Tail().Stats().Subscribers)
	require.False(t, pRep.CatchupPacingStats().Active)
}
