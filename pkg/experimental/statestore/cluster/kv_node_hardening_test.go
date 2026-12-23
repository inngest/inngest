package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type ckptCountingFS struct {
	sys.FileStore
	ckptRenames atomic.Int64
}

func (f *ckptCountingFS) Rename(oldName, newName string) error {
	if newName == "wal.ckpt" || strings.HasSuffix(newName, "/wal.ckpt") {
		f.ckptRenames.Add(1)
	}
	return f.FileStore.Rename(oldName, newName)
}

func hardeningEngineOpts() []engine.Option {
	return []engine.Option{
		engine.WithArenaBytes(16 << 20),
		engine.WithMaxOverflowBytes(16 << 20),
		engine.WithMaxRuns(256),
	}
}

func hardeningWaitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func findHardeningKVKey(t *testing.T, tbl *Table, shardID uint32, kind kvstore.Kind, ns string, start int) kvstore.Key {
	t.Helper()
	for i := start; i < start+50_000; i++ {
		var tenant [32]byte
		tenant[0] = byte(i)
		tenant[1] = byte(i >> 8)
		k, err := kvstore.NewKey(tenant, kind, ns, fmt.Sprintf("k_%d", i))
		require.NoError(t, err)
		sr, ok := tbl.RouteKVKey(k)
		if ok && sr.ShardID == shardID {
			return k
		}
	}
	t.Fatalf("could not find KV key routing to shard %d", shardID)
	return kvstore.Key{}
}

func makeHardeningBytes(seed uint64, n int) []byte {
	out := make([]byte, n)
	x := seed | 1
	for i := range out {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		out[i] = byte(x)
	}
	return out
}

// TestKVNodeHardeningStalledApplyNoCkptStorm verifies that when KV engine apply
// is stalled and overlay pressure repeatedly wakes the commit-persist loop,
// wal.ckpt is not rewritten in a 10ms storm, and PersistKVCommitsNow performs
// zero wal.ckpt I/O when no KV shard has an unpersisted commit watermark.
func TestKVNodeHardeningStalledApplyNoCkptStorm(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })

	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n1",
			Addr:   "n1",
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		},
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 0,
		NumKVShards:   1,
	})
	require.NoError(t, err)
	require.Len(t, tbl.KVShardIDs, 1)
	require.Len(t, tbl.RunShardIDs, 1)
	kvSID := tbl.KVShardIDs[0]
	runSID := tbl.RunShardIDs[0]

	walFS := &ckptCountingFS{FileStore: sim.NewSimFS(sim.NewRand(9101))}
	node, err := NewNode(NodeConfig{
		NodeID: "n1",
		Addr:   "n1",
		AZ:     "az-a",
		BootID: "n1-boot-1",
		Voter:  true,
		WALFS:  walFS,
		ShardFSFactory: func(uint32, ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			return sim.NewSimFS(sim.NewRand(9102)), sim.NewSimFS(sim.NewRand(9103)), sim.NewSimFS(sim.NewRand(9104)), nil
		},
		Clock:                      clk,
		Coordinator:                coord,
		KeyTTL:                     time.Hour,
		ClaimTTL:                   time.Hour,
		EngineOpts:                 hardeningEngineOpts(),
		KVUseMemEngine:             true,
		KVOverlayBytes:             128 << 10,
		KVOverlayPressureBytes:     8 << 10,
		KVCommitPersistInterval:    100 * time.Millisecond,
		KVCommitPersistMinInterval: 10 * time.Millisecond,
		KVSweepInterval:            time.Hour,
		ReportInterval:             40 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	require.NoError(t, node.Start(ctx))

	hardeningWaitUntil(t, 5*time.Second, "kv and run shards open as primary", func() bool {
		rKV := node.Replica(kvSID)
		rRun := node.Replica(runSID)
		return rKV != nil && rKV.IsOpen() && rRun != nil && rRun.IsOpen()
	})

	kv := node.KVShard(kvSID)
	require.NotNil(t, kv)

	// Block the KV apply worker inside ApplyPersisted so overlay remains above
	// pressure threshold while writes and wakes arrive.
	applyEntered := make(chan struct{})
	releaseApply := make(chan struct{})
	var enterOnce sync.Once
	hook := func() {
		enterOnce.Do(func() { close(applyEntered) })
		<-releaseApply
	}
	kv.beforeApplyHook.Store(&hook)

	// Write enough bytes to cross the 8 KiB overlay pressure threshold and kick
	// off one apply attempt (which then blocks on releaseApply).
	key := findHardeningKVKey(t, tbl, kvSID, kvstore.KindValue, "storm", 0)
	err = kv.WithTable(func(kvTbl *kvengine.Table) error {
		for i := range 4 {
			_, setErr := kvTbl.Set(ctx, kvstore.SetReq{
				Key:   key,
				Value: makeHardeningBytes(uint64(i+1), 4<<10),
				TTL:   time.Hour,
			})
			if setErr != nil {
				return setErr
			}
		}
		return nil
	})
	require.NoError(t, err)

	select {
	case <-applyEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for KV apply worker to enter beforeApplyHook")
	}

	// Record baseline wal.ckpt rewrites once apply is stalled, then hammer with
	// repeated overlay-pressure writes and wakes over 450ms (would cause ~45
	// wal.ckpt rewrites at 10ms intervals if unguarded).
	beforeRenames := walFS.ckptRenames.Load()
	for i := range 20 {
		err = kv.WithTable(func(kvTbl *kvengine.Table) error {
			_, setErr := kvTbl.Set(ctx, kvstore.SetReq{
				Key:   key,
				Value: makeHardeningBytes(uint64(100+i), 1<<10),
				TTL:   time.Hour,
			})
			return setErr
		})
		require.NoError(t, err)
		node.signalKVCommitPersist()
		time.Sleep(20 * time.Millisecond)
	}
	stormRenames := walFS.ckptRenames.Load() - beforeRenames
	require.LessOrEqual(t, stormRenames, int64(2),
		"stalled apply with repeated overlay-pressure wakes must not storm wal.ckpt (got %d rewrites)", stormRenames)

	metricsSnap := node.KVMetrics()
	require.Positive(t, metricsSnap.OverlayPressureWakes)
	require.Positive(t, metricsSnap.OverlayBytes)
	require.Positive(t, metricsSnap.MaxApplyLagLSN)

	// Unblock apply and verify all pending writes drain cleanly.
	kv.beforeApplyHook.Store(nil)
	close(releaseApply)
	require.NoError(t, node.PersistKVCommitsNow())
	hardeningWaitUntil(t, 5*time.Second, "kv apply drains after unblock", func() bool {
		return kv.EngineAppliedLSN() == kv.CommittedLSN() && !kv.HasPendingApply()
	})

	// Advance only the non-KV Run shard's in-memory committed watermark and
	// verify PersistKVCommitsNow performs ZERO wal.ckpt rewrites because no KV
	// shard has an unpersisted commit watermark.
	w := node.WALCoordinator().WAL()
	runCommit := w.CommittedLSN(runSID)
	w.RecordCommittedLSN(runSID, runCommit+10)

	renamesBeforeNoop := walFS.ckptRenames.Load()
	for range 5 {
		require.NoError(t, node.PersistKVCommitsNow())
	}
	require.Equal(t, renamesBeforeNoop, walFS.ckptRenames.Load(),
		"PersistKVCommitsNow must not rewrite wal.ckpt when only non-KV shards have unpersisted commits")
}

// TestKVNodeHardeningBulkLaneIsolation300StalledReads verifies that 300 stalled
// reads against one KV shard fail fast beyond the per-shard cap (32) instead of
// occupying all 256 node bulk handler slots, keeping healthy KV shards and
// 300 KiB bulk Run calls responsive.
func TestKVNodeHardeningBulkLaneIsolation300StalledReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })

	nodeTr := tcp.New(tcp.Config{LoopbackOnly: true})
	t.Cleanup(func() { _ = nodeTr.Close() })
	clientTr := tcp.New(tcp.Config{LoopbackOnly: true})
	t.Cleanup(func() { _ = clientTr.Close() })

	var nodePtr atomic.Pointer[Node]
	addr, err := nodeTr.Listen("127.0.0.1:0", func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		n := nodePtr.Load()
		if n == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return n.HandleRPC(rpcCtx, msgID, payload)
	})
	require.NoError(t, err)

	_, err = coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n1",
			Addr:   addr,
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		},
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 0,
		NumKVShards:   2,
	})
	require.NoError(t, err)
	require.Len(t, tbl.KVShardIDs, 2)
	shardA := tbl.KVShardIDs[0]
	shardB := tbl.KVShardIDs[1]

	node, err := NewNode(NodeConfig{
		NodeID:         "n1",
		Addr:           addr,
		AZ:             "az-a",
		BootID:         "n1-boot-1",
		Voter:          true,
		DataDir:        t.TempDir(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      nodeTr,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Hour,
		EngineOpts:     hardeningEngineOpts(),
		KVUseMemEngine: true,
		ReportInterval: 40 * time.Millisecond,
	})
	require.NoError(t, err)
	nodePtr.Store(node)
	t.Cleanup(func() { _ = node.Close() })
	require.NoError(t, node.Start(ctx))

	hardeningWaitUntil(t, 5*time.Second, "all shards open as primary", func() bool {
		for sid := range tbl.Shards {
			r := node.Replica(sid)
			if r == nil || !r.IsOpen() {
				return false
			}
		}
		return true
	})

	client, err := NewClient(ClientConfig{
		Coordinator: coord,
		Transport:   clientTr,
		Seeds:       []string{addr},
		Clock:       clk,
	})
	require.NoError(t, err)

	keyA := findHardeningKVKey(t, tbl, shardA, kvstore.KindValue, "iso_a", 0)
	keyB := findHardeningKVKey(t, tbl, shardB, kvstore.KindValue, "iso_b", 0)
	valB := makeHardeningBytes(42, 64<<10)

	_, err = client.KVSet(ctx, kvstore.SetReq{Key: keyA, Value: []byte("init-a"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = client.KVSet(ctx, kvstore.SetReq{Key: keyB, Value: valB, TTL: time.Hour})
	require.NoError(t, err)

	kvA := node.KVShard(shardA)
	require.NotNil(t, kvA)

	// leave a write uncommitted on keyA so KVGet(keyA) blocks in ReadCommitWaiter.
	origHook := kvA.getReplicationHook()
	origWaiter := kvA.getReadCommitWaiter()
	writeStaged := make(chan struct{})
	var stageOnce sync.Once
	unblockCh := make(chan struct{})
	var activeInEngine atomic.Int32
	var maxInEngine atomic.Int32

	kvA.SetReplicationHook(idemRecordHook(func(hctx context.Context, r wal.Record) error {
		stageOnce.Do(func() { close(writeStaged) })
		select {
		case <-unblockCh:
		case <-hctx.Done():
			return hctx.Err()
		}
		if origHook != nil {
			return origHook.OnMutation(hctx, r)
		}
		return nil
	}))
	kvA.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
		cur := activeInEngine.Add(1)
		for {
			prev := maxInEngine.Load()
			if cur <= prev || maxInEngine.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer activeInEngine.Add(-1)
		select {
		case <-unblockCh:
			if origWaiter != nil {
				return origWaiter(wctx, lsn)
			}
			return nil
		case <-wctx.Done():
			return contextCauseOrErr(wctx)
		}
	})

	writeCtx, writeCancel := context.WithCancel(ctx)
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		_, _ = client.KVSet(writeCtx, kvstore.SetReq{Key: keyA, Value: []byte("uncommitted-a"), TTL: time.Hour})
	}()

	select {
	case <-writeStaged:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shard A write to stage")
	}

	// Launch 300 concurrent stalled reads on shard A (> 256 transport bulk cap!).
	const totalStalled = 300
	stallCtx, stallCancel := context.WithCancel(ctx)
	var (
		stallWG   sync.WaitGroup
		limitErrs atomic.Int32
	)
	for range totalStalled {
		stallWG.Add(1)
		go func() {
			defer stallWG.Done()
			_, _, getErr := client.KVGet(stallCtx, keyA)
			if errors.Is(getErr, statestore.ErrLimitExceeded) {
				limitErrs.Add(1)
			}
		}()
	}

	// Wait for shard A's 32 slots to fill and excess calls to fail fast.
	hardeningWaitUntil(t, 5*time.Second, "shard A saturated at 32 and excess failed fast", func() bool {
		return activeInEngine.Load() == int32(defaultKVMaxConcurrentBulkReadsPerShard) &&
			limitErrs.Load() >= int32(totalStalled-defaultKVMaxConcurrentBulkReadsPerShard)
	})
	require.LessOrEqual(t, maxInEngine.Load(), int32(defaultKVMaxConcurrentBulkReadsPerShard))

	// Healthy KV shard B must respond promptly while shard A is saturated.
	startHealthy := time.Now()
	for range 10 {
		hCtx, hCancel := context.WithTimeout(ctx, 2*time.Second)
		_, gotVal, getErr := client.KVGet(hCtx, keyB)
		hCancel()
		require.NoError(t, getErr)
		require.Equal(t, valB, gotVal)
	}
	require.Less(t, time.Since(startHealthy), 2*time.Second)

	// A 300 KiB bulk Run call on the same node must also succeed promptly.
	runID := ulid.MustNew(uint64(time.Now().UnixMilli()), nil)
	bigEvent := makeHardeningBytes(99, 300<<10)
	runStart := time.Now()
	runCtx, runCancel := context.WithTimeout(ctx, 2*time.Second)
	_, err = client.CreateRecord(runCtx, record.CreateRecordReq{
		ID:     runID,
		Meta:   record.RecordMeta{ID: runID},
		Events: [][]byte{bigEvent},
	})
	runCancel()
	require.NoError(t, err, "300 KiB bulk run call must succeed while shard A has 300 stalled reads")
	require.Less(t, time.Since(runStart), 2*time.Second)

	stallCancel()
	writeCancel()
	kvA.SetReplicationHook(origHook)
	kvA.SetReadCommitWaiter(origWaiter)
	close(unblockCh)
	stallWG.Wait()
	writerWG.Wait()
}

// TestKVNodeHardeningOrphanShardWALCleanup verifies that if a shard is removed
// from a node's routing table assignment while the node is shut down, restarting
// and reconciling the new routing table forgets the orphan shard in the shared
// WAL so ReclaimSharedWAL reclaims its obsolete segments.
func TestKVNodeHardeningOrphanShardWALCleanup(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })

	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n1",
			Addr:   "n1",
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		},
	})
	require.NoError(t, err)
	_, err = coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n2",
			Addr:   "n2",
			AZ:     "az-b",
			BootID: "n2-boot-1",
			Voter:  true,
		},
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            1,
		NumRunShards:  0,
		NumIdemShards: 0,
		NumKVShards:   2,
	})
	require.NoError(t, err)
	require.Len(t, tbl.KVShardIDs, 2)

	// force both KV shards onto n1 before the crash.
	tbl1 := tbl.Clone()
	tbl1.Version++
	s1 := tbl1.KVShardIDs[0]
	s2 := tbl1.KVShardIDs[1]
	for _, sid := range []uint32{s1, s2} {
		sr := tbl1.Shards[sid]
		sr.Primary = "n1"
		sr.PrimaryBootID = "n1-boot-1"
		sr.Replicas = []string{"n1"}
		sr.InSync = []string{"n1"}
		sr.Term = 1
		sr.MinCommittedTerm = 1
		sr.Epoch = 1
		tbl1.Shards[sid] = sr
	}

	dataDir := t.TempDir()
	openNode := func(bootID string) *Node {
		n, openErr := NewNode(NodeConfig{
			NodeID:                  "n1",
			Addr:                    "n1",
			AZ:                      "az-a",
			BootID:                  bootID,
			Voter:                   true,
			DataDir:                 dataDir,
			WALSegmentBytes:         32 << 10,
			WALKeepReplayBytes:      0,
			Clock:                   clk,
			KeyTTL:                  time.Hour,
			ClaimTTL:                time.Hour,
			KVUseMemEngine:          false,
			KVCacheBytes:            96 << 20,
			KVMemTableBytes:         4 << 20,
			KVMinBlockCacheBytes:    8 << 20,
			KVCommitPersistInterval: 20 * time.Millisecond,
			DisableLZ4WAL:           true,
		})
		require.NoError(t, openErr)
		return n
	}

	node1 := openNode("n1-boot-1")
	appendTermOneBarriers(t, node1, s1, s2)
	require.NoError(t, node1.ReconcileTable(ctx, tbl1))
	for _, sid := range []uint32{s1, s2} {
		rep := node1.Replica(sid)
		require.NotNil(t, rep)
		rep.OnReportAckTagged(1, 1, clk.MonoNow(), 10*time.Second, clk.NowMS())
		require.True(t, rep.IsOpen())
	}

	// Write enough data to s1 to roll multiple 32 KiB WAL segments.
	kv1 := node1.KVShard(s1)
	require.NotNil(t, kv1)
	k1 := findHardeningKVKey(t, tbl1, s1, kvstore.KindValue, "orphan", 0)
	err = kv1.WithTable(func(kvTbl *kvengine.Table) error {
		for i := range 12 {
			_, setErr := kvTbl.Set(ctx, kvstore.SetReq{
				Key:   k1,
				Value: makeHardeningBytes(uint64(i+1), 8<<10),
				TTL:   time.Hour,
			})
			if setErr != nil {
				return setErr
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, node1.PersistKVCommitsNow())
	hardeningWaitUntil(t, 5*time.Second, "s1 engine applied", func() bool {
		return kv1.EngineAppliedLSN() == kv1.CommittedLSN() && kv1.CommittedLSN() >= 12
	})
	segsAfterS1 := node1.WALCoordinator().WAL().Stats().Segments
	require.Greater(t, segsAfterS1, 1, "expected multiple WAL segments after writing to s1")

	// Shut down node1 cleanly WITHOUT unmounting s1 (simulates shard moved away while node is down).
	require.NoError(t, node1.Close())

	// While node1 is down, move s1 off n1 onto n2 while s2 stays on n1.
	tbl2 := tbl1.Clone()
	tbl2.Version++
	sr1 := tbl2.Shards[s1]
	sr1.Primary = "n2"
	sr1.PrimaryBootID = "n2-boot-1"
	sr1.Replicas = []string{"n2"}
	sr1.InSync = []string{"n2"}
	sr1.Term = 2
	sr1.Epoch = 2
	tbl2.Shards[s1] = sr1

	sr2 := tbl2.Shards[s2]
	sr2.PrimaryBootID = "n1-boot-2"
	tbl2.Shards[s2] = sr2

	// Restart node1 and reconcile tbl2: s1 is no longer assigned and must be
	// automatically forgotten in the WAL.
	node1Restarted := openNode("n1-boot-2")
	t.Cleanup(func() { _ = node1Restarted.Close() })
	w := node1Restarted.WALCoordinator().WAL()
	require.False(t, w.IsShardForgotten(s1), "s1 should not be forgotten before reconciling tbl2")

	require.NoError(t, node1Restarted.ReconcileTable(ctx, tbl2))
	require.Nil(t, node1Restarted.KVShard(s1), "s1 must not be mounted after restart")
	require.True(t, w.IsShardForgotten(s1), "reconciling tbl2 must forget orphan shard s1 in WAL")
	require.False(t, w.IsShardForgotten(s2), "assigned shard s2 must not be forgotten")

	// Write to s2 to seal another segment, drain s2, and verify ReclaimSharedWAL
	// reclaims the old WAL segments that previously held s1's records.
	rep2 := node1Restarted.Replica(s2)
	require.NotNil(t, rep2)
	rep2.OnReportAckTagged(1, 1, clk.MonoNow(), 10*time.Second, clk.NowMS())
	kv2 := node1Restarted.KVShard(s2)
	require.NotNil(t, kv2)
	k2 := findHardeningKVKey(t, tbl2, s2, kvstore.KindValue, "stay", 0)
	err = kv2.WithTable(func(kvTbl *kvengine.Table) error {
		for i := range 8 {
			_, setErr := kvTbl.Set(ctx, kvstore.SetReq{
				Key:   k2,
				Value: makeHardeningBytes(uint64(500+i), 8<<10),
				TTL:   time.Hour,
			})
			if setErr != nil {
				return setErr
			}
		}
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, node1Restarted.PersistKVCommitsNow())
	hardeningWaitUntil(t, 5*time.Second, "s2 engine applied", func() bool {
		return kv2.EngineAppliedLSN() == kv2.CommittedLSN() && kv2.CommittedLSN() >= 8
	})

	reclaimed, err := node1Restarted.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Greater(t, reclaimed, 0, "ReclaimSharedWAL must reclaim old WAL segments once orphan shard s1 is forgotten")
}

// TestKVNodeHardeningCacheBudgetAndMemTableRange verifies both
// NodeConfig.KVMemTableBytes range validation and mount-time enforcement of
// ValidateKVCacheBudget for Pebble-backed KV shards.
func TestKVNodeHardeningCacheBudgetAndMemTableRange(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	t.Run("KVMemTableBytes range validation", func(t *testing.T) {
		for _, bad := range []int{-1, 1024, 512 << 10, 4 << 30, 8 << 30} {
			_, err := NewNode(NodeConfig{
				NodeID:          "n-bad",
				DataDir:         t.TempDir(),
				Clock:           clk,
				KeyTTL:          time.Hour,
				ClaimTTL:        time.Hour,
				KVMemTableBytes: bad,
			})
			require.ErrorIs(t, err, statestore.ErrInvalidArg, "KVMemTableBytes=%d must be rejected", bad)
		}
		for _, good := range []int{0, 1 << 20, 20 << 20, 64 << 20} {
			n, err := NewNode(NodeConfig{
				NodeID:          "n-good",
				DataDir:         t.TempDir(),
				Clock:           clk,
				KeyTTL:          time.Hour,
				ClaimTTL:        time.Hour,
				KVMemTableBytes: good,
			})
			require.NoError(t, err, "KVMemTableBytes=%d must be accepted", good)
			require.NoError(t, n.Close())
		}
	})

	t.Run("mount-time cache budget caps Pebble KV shards at four", func(t *testing.T) {
		// With node-wide pebblepool-kv (default 1 DB), mounting 11 KV groups
		// shares ONE Pebble DB and stays well inside the 64 MiB cache budget.
		node, err := NewNode(NodeConfig{
			NodeID:               "n-pebble-cap",
			Addr:                 "n-pebble-cap",
			AZ:                   "az-a",
			BootID:               "boot-1",
			DataDir:              t.TempDir(),
			Clock:                clk,
			KeyTTL:               time.Hour,
			ClaimTTL:             time.Hour,
			KVUseMemEngine:       false,
			KVPebblePoolDBs:      1,
			KVCacheBytes:         64 << 20,
			KVMemTableBytes:      4 << 20,
			KVMinBlockCacheBytes: 8 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = node.Close() })

		tbl := NewTable()
		tbl.Version = 1
		tbl.RF = 1
		tbl.Nodes["n-pebble-cap"] = NodeRow{
			ID:     "n-pebble-cap",
			Addr:   "n-pebble-cap",
			BootID: "boot-1",
		}
		for i := uint32(1); i <= 11; i++ {
			tbl.Shards[i] = ShardRow{
				ShardID:          i,
				Kind:             ShardKindKV,
				Primary:          "n-pebble-cap",
				PrimaryBootID:    "boot-1",
				Replicas:         []string{"n-pebble-cap"},
				InSync:           []string{"n-pebble-cap"},
				Term:             1,
				MinCommittedTerm: 1,
				Epoch:            1,
			}
			tbl.KVShardIDs = append(tbl.KVShardIDs, i)
		}

		appendTermOneBarriers(t, node, tbl.KVShardIDs...)
		require.NoError(t, node.ReconcileTable(ctx, tbl))
		require.Len(t, node.mountedKVShards(), 11)
		require.Equal(t, 11, node.KVMetrics().MountedShards)

		// However, configuring KVPebblePoolDBs=4 with a cache budget too small
		// for 4 Pebble DBs (4 * 3 * 4 MiB = 48 MiB > 40 - 8 MiB) must fail at
		// mount time with ErrInvalidArg.
		nodeSmall, err := NewNode(NodeConfig{
			NodeID:               "n-pebble-cap",
			Addr:                 "n-pebble-cap",
			AZ:                   "az-a",
			BootID:               "boot-1",
			DataDir:              t.TempDir(),
			Clock:                clk,
			KeyTTL:               time.Hour,
			ClaimTTL:             time.Hour,
			KVUseMemEngine:       false,
			KVPebblePoolDBs:      4,
			KVCacheBytes:         40 << 20,
			KVMemTableBytes:      4 << 20,
			KVMinBlockCacheBytes: 8 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = nodeSmall.Close() })
		appendTermOneBarriers(t, nodeSmall, tbl.KVShardIDs...)
		err = nodeSmall.ReconcileTable(ctx, tbl)
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "kv cache")
		require.Empty(t, nodeSmall.mountedKVShards())
	})
}

// appendTermOneBarriers writes the term 1 barrier of each shard to the WAL of
// n.  the tables in these tests confirm term 1, so every replica of the shard
// has that barrier.
func appendTermOneBarriers(t *testing.T, n *Node, shardIDs ...uint32) {
	t.Helper()
	w := n.WALCoordinator().WAL()
	for _, sid := range shardIDs {
		_, err := w.AppendTermBarrier(sid, 1, 0, 0)
		require.NoError(t, err)
	}
}

type failingSweepBackend struct {
	KVSnapshotEngine
	err error
}

type failingSweepEngine struct {
	kvengine.Engine
	err error
}

func (e *failingSweepEngine) ScanMeta(cursor []byte, _ int, _ func(k kvstore.Key, m kvstore.Meta) bool) ([]byte, error) {
	return cursor, e.err
}

func (e *failingSweepEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
	}
	return e.Engine.Apply(muts, groupLSN)
}

func (e *failingSweepEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.AppliedPartitionSeq()
	}
	return 0
}

func (b *failingSweepBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return &failingSweepEngine{Engine: eng, err: b.err}, nil
}

// TestKVNodeHardeningSweepLoggingAndMetrics verifies sweepMountedKVShards
// increments sweep counters, logs unexpected errors with slog.Warn, and skips
// benign role/shutdown errors.
func TestKVNodeHardeningSweepLoggingAndMetrics(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(9201)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })
	// the tables below confirm term 1, so the WAL has the barrier of each
	// shard.
	for _, sid := range []uint32{1, 2} {
		_, err = w.AppendTermBarrier(sid, 1, 0, 0)
		require.NoError(t, err)
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	sweepPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sweepPool.Close() })

	// 1. Unexpected sweep error is counted and logged.
	sweepErr := errors.New("injected scan corruption")
	kvBad, err := OpenKVGroup(KVGroupConfig{
		GroupID:        1,
		Clock:          clk,
		WALCoord:       wc,
		MemDB:          sweepPool.DBForGroup(1),
		CommitTracking: true,
		StartFenced:    true,
		wrapEngine: func(eng kvengine.Engine) kvengine.Engine {
			return &failingSweepEngine{Engine: eng, err: sweepErr}
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kvBad.Close() })

	repBad, err := NewReplica(ReplicaConfig{
		ShardID:     1,
		Kind:        ShardKindKV,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1",
		Clock:       clk,
		WALCoord:    wc,
		Coordinator: coord,
		Store:       kvBad,
	})
	require.NoError(t, err)
	t.Cleanup(repBad.Stop)

	tbl := NewTable()
	tbl.Version = 1
	tbl.RF = 1
	tbl.Shards[1] = ShardRow{
		ShardID:          1,
		Kind:             ShardKindKV,
		Primary:          "n1",
		PrimaryBootID:    "b1",
		Replicas:         []string{"n1"},
		InSync:           []string{"n1"},
		Term:             1,
		MinCommittedTerm: 1,
		Epoch:            1,
	}
	tbl.KVShardIDs = []uint32{1}
	require.NoError(t, repBad.ApplyTable(ctx, tbl))
	require.NoError(t, kvBad.SyncPartitionsFromTable(tbl))
	repBad.OnReportAckTagged(1, 1, clk.MonoNow(), 10*time.Second, clk.NowMS())
	require.True(t, repBad.IsOpen())

	node := &Node{
		cfg:   NodeConfig{NodeID: "n1", BootID: "b1", KVSweepBatchLimit: 64},
		clock: clk,
		replicas: map[uint32]*mountedShard{
			1: {shardID: 1, kind: ShardKindKV, kvGroup: kvBad, replica: repBad},
		},
	}

	cursors := map[uint32][]byte{}
	initialized := map[uint32]bool{}
	node.sweepMountedKVShards(ctx, cursors, initialized)

	m := node.KVMetrics()
	require.Equal(t, uint64(1), m.SweepPasses)
	require.Equal(t, uint64(1), m.SweepErrors)
	require.Contains(t, logBuf.String(), "kv ttl sweep failed")
	require.Contains(t, logBuf.String(), "injected scan corruption")

	// 2. Context cancellation is NOT counted as a sweep error or logged.
	logBuf.Reset()
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	// Verify benign context.Canceled returned from Scan is skipped cleanly.
	kvCanceled, err := OpenKVGroup(KVGroupConfig{
		GroupID:        2,
		Clock:          clk,
		WALCoord:       wc,
		MemDB:          sweepPool.DBForGroup(2),
		CommitTracking: true,
		StartFenced:    true,
		wrapEngine: func(eng kvengine.Engine) kvengine.Engine {
			return &failingSweepEngine{Engine: eng, err: context.Canceled}
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kvCanceled.Close() })
	repCanceled, err := NewReplica(ReplicaConfig{
		ShardID:     2,
		Kind:        ShardKindKV,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1",
		Clock:       clk,
		WALCoord:    wc,
		Coordinator: coord,
		Store:       kvCanceled,
	})
	require.NoError(t, err)
	t.Cleanup(repCanceled.Stop)
	tbl2 := tbl.Clone()
	tbl2.Version = 2
	tbl2.Shards[2] = ShardRow{
		ShardID:          2,
		Kind:             ShardKindKV,
		Primary:          "n1",
		PrimaryBootID:    "b1",
		Replicas:         []string{"n1"},
		InSync:           []string{"n1"},
		Term:             1,
		MinCommittedTerm: 1,
		Epoch:            1,
	}
	tbl2.KVShardIDs = []uint32{1, 2}
	require.NoError(t, repCanceled.ApplyTable(ctx, tbl2))
	require.NoError(t, kvCanceled.SyncPartitionsFromTable(tbl2))
	repCanceled.OnReportAckTagged(1, 1, clk.MonoNow(), 10*time.Second, clk.NowMS())
	node.replicas = map[uint32]*mountedShard{
		2: {shardID: 2, kind: ShardKindKV, kvGroup: kvCanceled, replica: repCanceled},
	}
	node.sweepMountedKVShards(ctx, cursors, initialized)
	_ = canceledCtx
	require.Equal(t, uint64(1), node.KVMetrics().SweepErrors, "context.Canceled must not increment SweepErrors")
	require.Empty(t, logBuf.String(), "context.Canceled must not log a warning")
}

// TestKVNodeHardeningNegativeRPCAccessControl directly invokes
// handleKVClientRPC and validateKVShardAccess with rogue/malformed requests
// that a normal Client never constructs: wrong-shard routing, follower writes
// and reads, KV RPCs targeting Run and Idem shards, and mid-read lease loss.
func TestKVNodeHardeningNegativeRPCAccessControl(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })

	mt := NewMemTransport(clk)
	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n1",
			Addr:   "n1",
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		},
	})
	require.NoError(t, err)
	_, err = coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{
			ID:     "n2",
			Addr:   "n2",
			AZ:     "az-b",
			BootID: "n2-boot-1",
			Voter:  true,
		},
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
		NumKVShards:   2,
	})
	require.NoError(t, err)
	require.Len(t, tbl.RunShardIDs, 1)
	require.Len(t, tbl.IdemShardIDs, 1)
	require.Len(t, tbl.KVShardIDs, 2)

	runSID := tbl.RunShardIDs[0]
	idemSID := tbl.IdemShardIDs[0]
	kvPrimarySID := tbl.KVShardIDs[0]
	kvFollowerSID := tbl.KVShardIDs[1]

	// Arrange deterministic primary/follower ownership so n1 hosts:
	// - runSID (primary)
	// - idemSID (primary)
	// - kvPrimarySID (primary on n1, follower on n2)
	// - kvFollowerSID (primary on n2, follower on n1)
	tbl = tbl.Clone()
	tbl.Version++
	setOwners := func(sid uint32, primary, pBoot string) {
		sr := tbl.Shards[sid]
		sr.Primary = primary
		sr.PrimaryBootID = pBoot
		sr.Replicas = []string{"n1", "n2"}
		sr.InSync = []string{"n1", "n2"}
		sr.Term = 1
		sr.MinCommittedTerm = 1
		sr.Epoch = 1
		tbl.Shards[sid] = sr
	}
	setOwners(runSID, "n1", "n1-boot-1")
	setOwners(idemSID, "n1", "n1-boot-1")
	setOwners(kvPrimarySID, "n1", "n1-boot-1")
	setOwners(kvFollowerSID, "n2", "n2-boot-1")

	makeNode := func(id, boot string) *Node {
		n, nErr := NewNode(NodeConfig{
			NodeID: id,
			Addr:   id,
			AZ:     "az-a",
			BootID: boot,
			Voter:  true,
			WALFS:  sim.NewSimFS(sim.NewRand(uint64(id[1]) * 101)),
			ShardFSFactory: func(uint32, ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				return sim.NewSimFS(sim.NewRand(9301)), sim.NewSimFS(sim.NewRand(9302)), sim.NewSimFS(sim.NewRand(9303)), nil
			},
			Clock:          clk,
			Transport:      mt,
			KeyTTL:         time.Hour,
			ClaimTTL:       time.Hour,
			EngineOpts:     hardeningEngineOpts(),
			KVUseMemEngine: true,
		})
		require.NoError(t, nErr)
		mt.Register(id, n.HandleRPC)
		return n
	}

	n1 := makeNode("n1", "n1-boot-1")
	n2 := makeNode("n2", "n2-boot-1")
	for _, n := range []*Node{n1, n2} {
		appendTermOneBarriers(t, n, runSID, idemSID, kvPrimarySID, kvFollowerSID)
	}
	t.Cleanup(func() { _ = n1.Close(); _ = n2.Close() })

	require.NoError(t, n2.ReconcileTable(ctx, tbl))
	require.NoError(t, n1.ReconcileTable(ctx, tbl))
	// Re-apply once both nodes have mounted so any initial follower handshake is ready.
	for _, sid := range []uint32{runSID, idemSID, kvPrimarySID} {
		n1.Replica(sid).OnReportAckTagged(1, 1, clk.MonoNow(), 30*time.Second, clk.NowMS())
		require.True(t, n1.Replica(sid).IsOpen())
	}
	n2.Replica(kvFollowerSID).OnReportAckTagged(1, 1, clk.MonoNow(), 30*time.Second, clk.NowMS())
	require.Eventually(t, func() bool {
		return n2.Replica(kvFollowerSID).IsOpen()
	}, 5*time.Second, 2*time.Millisecond)
	require.Equal(t, ModeFollower, n1.Replica(kvFollowerSID).Mode())

	keyOnPrimary := findHardeningKVKey(t, tbl, kvPrimarySID, kvstore.KindValue, "neg_p", 0)
	keyOnFollower := findHardeningKVKey(t, tbl, kvFollowerSID, kvstore.KindValue, "neg_f", 0)
	listOnPrimary := findHardeningKVKey(t, tbl, kvPrimarySID, kvstore.KindList, "neg_lp", 0)
	listOnFollower := findHardeningKVKey(t, tbl, kvFollowerSID, kvstore.KindList, "neg_lf", 0)

	// 1. Key routing to a different shard -> WrongShardError with expected shard ID.
	t.Run("wrong shard routing returns WrongShardError with expected shard", func(t *testing.T) {
		_, _, _, _, _, err := n1.validateKVShardAccess(ClientHeader{ShardID: kvFollowerSID}, keyOnPrimary, true)
		var wse *WrongShardError
		require.ErrorAs(t, err, &wse)
		require.Equal(t, kvFollowerSID, wse.ShardID)
		require.Equal(t, kvPrimarySID, wse.ExpectedShardID)

		reqBytes, encErr := appendKVGetReq(nil, KVGetReq{
			Header: ClientHeader{ShardID: kvFollowerSID},
			Key:    keyOnPrimary,
		})
		require.NoError(t, encErr)
		_, respBytes, rpcErr := n1.handleKVClientRPC(ctx, MsgKVGet, reqBytes)
		require.NoError(t, rpcErr)
		resp, decErr := DecodeKVGetResp(respBytes)
		require.NoError(t, decErr)
		var wireWSE *WrongShardError
		require.ErrorAs(t, DecodeWireError(resp.Err), &wireWSE)
		require.Equal(t, kvPrimarySID, wireWSE.ExpectedShardID)
	})

	// 2. All KV writes sent to a follower replica are rejected with ErrNotPrimary.
	t.Run("writes to follower replica rejected with ErrNotPrimary", func(t *testing.T) {
		hdr := ClientHeader{ShardID: kvFollowerSID}

		setReq, err := appendKVSetReq(nil, KVSetReq{Header: hdr, Key: keyOnFollower, Value: []byte("v")})
		require.NoError(t, err)
		_, respBytes, err := n1.handleKVClientRPC(ctx, MsgKVSet, setReq)
		require.NoError(t, err)
		setResp, err := DecodeKVSetResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(setResp.Err), ErrNotPrimary)

		delReq, err := appendKVDeleteReq(nil, KVDeleteReq{Header: hdr, Key: keyOnFollower})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVDelete, delReq)
		require.NoError(t, err)
		delResp, err := DecodeKVDeleteResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(delResp.Err), ErrNotPrimary)

		extReq, err := appendKVExtendReq(nil, KVExtendReq{Header: hdr, Key: keyOnFollower, ExpiresAtMS: clk.NowMS() + 60_000})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVExtend, extReq)
		require.NoError(t, err)
		extResp, err := DecodeKVExtendResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(extResp.Err), ErrNotPrimary)

		pushReq, err := appendKVListPushReq(nil, KVListPushReq{
			Header: hdr,
			Key:    listOnFollower,
			Item:   kvstore.Item{ID: "i1", Value: []byte("v1")},
		})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVListPush, pushReq)
		require.NoError(t, err)
		pushResp, err := DecodeKVListPushResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(pushResp.Err), ErrNotPrimary)

		remReq, err := appendKVListRemoveReq(nil, KVListRemoveReq{Header: hdr, Key: listOnFollower, IDs: []string{"i1"}})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVListRemove, remReq)
		require.NoError(t, err)
		remResp, err := DecodeKVListRemoveResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(remResp.Err), ErrNotPrimary)

		clrReq, err := appendKVListClearReq(nil, KVListClearReq{Header: hdr, Key: listOnFollower})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVListClear, clrReq)
		require.NoError(t, err)
		clrResp, err := DecodeKVListClearResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(clrResp.Err), ErrNotPrimary)
	})

	// 3. All KV reads sent to a follower replica are rejected with ErrNotPrimary.
	t.Run("reads to follower replica rejected with ErrNotPrimary", func(t *testing.T) {
		hdr := ClientHeader{ShardID: kvFollowerSID}

		getReq, err := appendKVGetReq(nil, KVGetReq{Header: hdr, Key: keyOnFollower})
		require.NoError(t, err)
		_, respBytes, err := n1.handleKVClientRPC(ctx, MsgKVGet, getReq)
		require.NoError(t, err)
		getResp, err := DecodeKVGetResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(getResp.Err), ErrNotPrimary)

		peekReq, err := appendKVListPeekReq(nil, KVListPeekReq{Header: hdr, Key: listOnFollower, Limit: 10})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVListPeek, peekReq)
		require.NoError(t, err)
		peekResp, err := DecodeKVListPeekResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(peekResp.Err), ErrNotPrimary)

		statReq, err := appendKVListStatReq(nil, KVListStatReq{Header: hdr, Key: listOnFollower})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVListStat, statReq)
		require.NoError(t, err)
		statResp, err := DecodeKVListStatResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(statResp.Err), ErrNotPrimary)
	})

	// 4. KV RPC addressed to a mounted Run shard or Idem shard is rejected cleanly.
	t.Run("KV RPC addressed to Run or Idem shard rejected as WrongShardError", func(t *testing.T) {
		for _, nonKV := range []struct {
			name string
			sid  uint32
		}{
			{name: "run shard", sid: runSID},
			{name: "idem shard", sid: idemSID},
		} {
			_, _, _, _, _, accessErr := n1.validateKVShardAccess(ClientHeader{ShardID: nonKV.sid}, keyOnPrimary, true)
			var wse *WrongShardError
			require.ErrorAs(t, accessErr, &wse, nonKV.name)
			require.Equal(t, nonKV.sid, wse.ShardID)
			require.Equal(t, kvPrimarySID, wse.ExpectedShardID)

			// Also test when table is cleared so route check passes and the
			// ms.kv == nil guard itself rejects the mounted non-KV shard.
			setReq, err := appendKVSetReq(nil, KVSetReq{
				Header: ClientHeader{ShardID: nonKV.sid},
				Key:    keyOnPrimary,
				Value:  []byte("rogue"),
			})
			require.NoError(t, err)
			_, respBytes, err := n1.handleKVClientRPC(ctx, MsgKVSet, setReq)
			require.NoError(t, err)
			setResp, err := DecodeKVSetResp(respBytes)
			require.NoError(t, err)
			require.ErrorIs(t, DecodeWireError(setResp.Err), ErrWrongShard, nonKV.name)
		}

		// Direct check of the ms.kv == nil branch with no table present.
		nNoTbl := &Node{
			replicas: map[uint32]*mountedShard{
				runSID:  {shardID: runSID, kind: ShardKindRun, eng: n1.Engine(runSID), replica: n1.Replica(runSID)},
				idemSID: {shardID: idemSID, kind: ShardKindIdem, idem: n1.IdemStore(idemSID), replica: n1.Replica(idemSID)},
			},
		}
		for _, sid := range []uint32{runSID, idemSID} {
			_, _, _, _, _, err := nNoTbl.validateKVShardAccess(ClientHeader{ShardID: sid}, keyOnPrimary, false)
			var wse *WrongShardError
			require.ErrorAs(t, err, &wse)
			require.Contains(t, wse.Reason, "kv shard not mounted")
		}
	})

	// 5. Mid-read lease loss causes recheckRead to reject and clear response data.
	t.Run("mid-read lease loss clears response and returns ErrNotPrimary", func(t *testing.T) {
		// Seed a value and list item on kvPrimarySID first.
		setReq, err := appendKVSetReq(nil, KVSetReq{
			Header: ClientHeader{ShardID: kvPrimarySID},
			Key:    keyOnPrimary,
			Value:  []byte("secret-value"),
			TTL:    time.Hour,
		})
		require.NoError(t, err)
		_, respBytes, err := n1.handleKVClientRPC(ctx, MsgKVSet, setReq)
		require.NoError(t, err)
		setResp, err := DecodeKVSetResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, DecodeWireError(setResp.Err))

		pushReq, err := appendKVListPushReq(nil, KVListPushReq{
			Header: ClientHeader{ShardID: kvPrimarySID},
			Key:    listOnPrimary,
			Item:   kvstore.Item{ID: "i1", Value: []byte("item-1")},
			TTL:    time.Hour,
		})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVListPush, pushReq)
		require.NoError(t, err)
		pushResp, err := DecodeKVListPushResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, DecodeWireError(pushResp.Err))

		// Stage an uncommitted write on keyOnPrimary and revoke n1's primary
		// lease while KVGet is blocked inside ReadCommitWaiter so the read
		// completes AFTER lease loss and recheckRead catches it.
		kvP := n1.KVShard(kvPrimarySID)
		origHook := kvP.getReplicationHook()
		origWaiter := kvP.getReadCommitWaiter()
		writeStaged := make(chan struct{})
		releaseWrite := make(chan struct{})
		var stageOnce sync.Once
		kvP.SetReplicationHook(idemRecordHook(func(hctx context.Context, r wal.Record) error {
			stageOnce.Do(func() { close(writeStaged) })
			select {
			case <-releaseWrite:
			case <-hctx.Done():
				return hctx.Err()
			}
			if origHook != nil {
				return origHook.OnMutation(hctx, r)
			}
			return nil
		}))
		kvP.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
			// Revoke the primary lease mid-read before returning nil so the
			// read itself finishes and recheckRead must reject it.
			n1.Replica(kvPrimarySID).lease.Revoke()
			return nil
		})

		writeCtx, writeCancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		var releaseOnce sync.Once
		cleanupStaged := func() {
			releaseOnce.Do(func() {
				writeCancel()
				kvP.SetReplicationHook(origHook)
				kvP.SetReadCommitWaiter(origWaiter)
				close(releaseWrite)
				wg.Wait()
			})
		}
		defer cleanupStaged()

		wg.Add(1)
		go func() {
			defer wg.Done()
			reqBytes, _ := appendKVSetReq(nil, KVSetReq{
				Header: ClientHeader{ShardID: kvPrimarySID},
				Key:    keyOnPrimary,
				Value:  []byte("pending"),
				TTL:    time.Hour,
			})
			_, _, _ = n1.handleKVClientRPC(writeCtx, MsgKVSet, reqBytes)
		}()
		select {
		case <-writeStaged:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for staged write")
		}

		getReq, err := appendKVGetReq(nil, KVGetReq{
			Header: ClientHeader{ShardID: kvPrimarySID},
			Key:    keyOnPrimary,
		})
		require.NoError(t, err)
		_, respBytes, err = n1.handleKVClientRPC(ctx, MsgKVGet, getReq)
		require.NoError(t, err)
		getResp, err := DecodeKVGetResp(respBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(getResp.Err), ErrNotPrimary,
			"mid-read lease loss must fail KVGet with ErrNotPrimary")
		require.Empty(t, getResp.Value, "mid-read lease loss must clear value in response")
		require.Zero(t, getResp.Meta.Version, "mid-read lease loss must clear meta in response")

		cleanupStaged()

		// Direct recheckRead verification on the now-closed/lease-lost replica.
		n1.mu.RLock()
		msP := n1.replicas[kvPrimarySID]
		n1.mu.RUnlock()
		require.ErrorIs(t, recheckRead(msP, 1, nil), ErrNotPrimary)
		_ = slices.Contains(tbl.KVShardIDs, kvPrimarySID)
	})
}

func TestKVZeroCopyDecodeAndPeekPagination(t *testing.T) {
	ctx := context.Background()

	// Verify borrowed decoders slice directly into the input buffer with cap == len
	// so callers cannot overwrite trailing bytes via append.
	valKey := kvstore.Key{Kind: kvstore.KindValue}
	valKey.NSLen = uint8(copy(valKey.NS[:], "zc"))
	valKey.NameLen = uint8(copy(valKey.Name[:], "k1"))
	origVal := bytes.Repeat([]byte{0x5A, 0xA5, 0x3C, 0xC3}, 16<<10) // 64 KiB

	setWire, err := EncodeKVSetReq(KVSetReq{
		Header: ClientHeader{ShardID: 1, Epoch: 2, TableVersion: 3},
		Key:    valKey,
		Value:  origVal,
		TTL:    time.Hour,
	})
	require.NoError(t, err)
	borrowedSet, err := decodeKVSetReqBorrowed(setWire)
	require.NoError(t, err)
	require.Equal(t, origVal, borrowedSet.Value)
	require.Equal(t, len(borrowedSet.Value), cap(borrowedSet.Value))
	require.Same(t, &setWire[bytes.Index(setWire, origVal)], &borrowedSet.Value[0],
		"decodeKVSetReqBorrowed must alias the input payload slice")

	listKey := kvstore.Key{Kind: kvstore.KindList}
	listKey.NSLen = uint8(copy(listKey.NS[:], "zc"))
	listKey.NameLen = uint8(copy(listKey.Name[:], "l1"))
	pushWire, err := EncodeKVListPushReq(KVListPushReq{
		Header: ClientHeader{ShardID: 1, Epoch: 2, TableVersion: 3},
		Key:    listKey,
		Item:   kvstore.Item{ID: "it-1", Value: origVal},
		TTL:    time.Hour,
	})
	require.NoError(t, err)
	borrowedPush, err := decodeKVListPushReqBorrowed(pushWire)
	require.NoError(t, err)
	require.Equal(t, origVal, borrowedPush.Item.Value)
	require.Equal(t, len(borrowedPush.Item.Value), cap(borrowedPush.Item.Value))
	require.Same(t, &pushWire[bytes.Index(pushWire, origVal)], &borrowedPush.Item.Value[0],
		"decodeKVListPushReqBorrowed must alias the input payload slice")

	// End-to-end poison-buffer test on a live node: mutate request payload
	// buffers immediately after handleKVClientRPC returns and verify stored data
	// is unaffected, plus paginate 4 x 8 MiB list items via MinSeq / Truncated.
	h := newKVTestCluster(t, kvClusterOpts{
		numNodes:     2,
		numKVShards:  1,
		rf:           2,
		useMemEngine: true,
	})

	tbl := h.coord.Table()
	require.NotNil(t, tbl)
	sr, ok := tbl.RouteKVKey(valKey)
	require.True(t, ok)
	primaryNode := h.nodes[sr.Primary]

	// Poison KVSet payload immediately after handler returns.
	liveSetWire, err := EncodeKVSetReq(KVSetReq{
		Header: ClientHeader{ShardID: sr.ShardID, Epoch: sr.Epoch, TableVersion: tbl.Version},
		Key:    valKey,
		Value:  origVal,
		TTL:    time.Hour,
	})
	require.NoError(t, err)
	_, setRespBytes, err := primaryNode.handleKVClientRPC(ctx, MsgKVSet, liveSetWire)
	require.NoError(t, err)
	for i := range liveSetWire {
		liveSetWire[i] = 0xFF
	}
	setResp, err := DecodeKVSetResp(setRespBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(setResp.Err))

	gotMeta, gotVal, err := h.client.KVGet(ctx, valKey)
	require.NoError(t, err)
	require.Equal(t, setResp.Meta.Version, gotMeta.Version)
	require.Equal(t, origVal, gotVal, "poisoning input buffer after KVSet must not corrupt stored value")

	// Poison KVListPush payload immediately after handler returns.
	listSR, ok := tbl.RouteKVKey(listKey)
	require.True(t, ok)
	listPrimary := h.nodes[listSR.Primary]
	livePushWire, err := EncodeKVListPushReq(KVListPushReq{
		Header: ClientHeader{ShardID: listSR.ShardID, Epoch: listSR.Epoch, TableVersion: tbl.Version},
		Key:    listKey,
		Item:   kvstore.Item{ID: "poison-item", Value: origVal},
		TTL:    time.Hour,
	})
	require.NoError(t, err)
	_, pushRespBytes, err := listPrimary.handleKVClientRPC(ctx, MsgKVListPush, livePushWire)
	require.NoError(t, err)
	for i := range livePushWire {
		livePushWire[i] = 0xEE
	}
	pushResp, err := DecodeKVListPushResp(pushRespBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(pushResp.Err))
	require.True(t, pushResp.Pushed)

	items, trunc, err := h.client.KVListPeekPage(ctx, listKey, 10, 0, kvstore.NoMaxSeq)
	require.NoError(t, err)
	require.False(t, trunc)
	require.Len(t, items, 1)
	require.Equal(t, origVal, items[0].Value, "poisoning input buffer after KVListPush must not corrupt stored item")

	// Paginate 4 x 8 MiB list items (> 32 MiB encoded response) across two pages.
	bigListKey := kvstore.Key{Kind: kvstore.KindList}
	bigListKey.NSLen = uint8(copy(bigListKey.NS[:], "zc"))
	bigListKey.NameLen = uint8(copy(bigListKey.Name[:], "big4x8m"))
	eightMiB := bytes.Repeat([]byte("M"), kvstore.MaxValueBytes)
	for i := range 4 {
		pushed, pushErr := h.client.KVListPush(ctx, kvstore.PushReq{
			Key:  bigListKey,
			Item: kvstore.Item{ID: fmt.Sprintf("big-%d", i), Value: eightMiB},
			TTL:  time.Hour,
		})
		require.NoError(t, pushErr)
		require.True(t, pushed)
	}

	page1, trunc1, err := h.client.KVListPeekPage(ctx, bigListKey, 0, 0, kvstore.NoMaxSeq)
	require.NoError(t, err)
	require.True(t, trunc1, "4 x 8 MiB list must truncate cleanly at 32 MiB wire budget")
	require.Len(t, page1, 3)
	require.Equal(t, "big-0", page1[0].ID)
	require.Equal(t, "big-2", page1[2].ID)

	page2, trunc2, err := h.client.KVListPeekPage(ctx, bigListKey, 0, page1[len(page1)-1].Seq+1, kvstore.NoMaxSeq)
	require.NoError(t, err)
	require.False(t, trunc2, "second page should finish the 4 x 8 MiB list")
	require.Len(t, page2, 1)
	require.Equal(t, "big-3", page2[0].ID)
	require.Len(t, page2[0].Value, kvstore.MaxValueBytes)
}

// TestKVNodeHardeningBulkReadSheddingRetriesAndRecovers verifies end-to-end on a
// real Node that transient kvBulkReadSem saturation triggers ErrKVBulkReadLimit
// retries in Client.KVGet and Client.KVListPeek so reads recover once a slot
// frees, while persistent saturation exhausts retries with both
// ErrKVBulkReadLimit and statestore.ErrLimitExceeded.
func TestKVNodeHardeningBulkReadSheddingRetriesAndRecovers(t *testing.T) {
	ctx := context.Background()
	h := newKVTestCluster(t, kvClusterOpts{
		numNodes:     2,
		numKVShards:  1,
		rf:           2,
		useMemEngine: true,
	})

	valKey := kvstore.Key{Kind: kvstore.KindValue}
	valKey.NSLen = uint8(copy(valKey.NS[:], "shed"))
	valKey.NameLen = uint8(copy(valKey.Name[:], "val1"))
	listKey := kvstore.Key{Kind: kvstore.KindList}
	listKey.NSLen = uint8(copy(listKey.NS[:], "shed"))
	listKey.NameLen = uint8(copy(listKey.Name[:], "list1"))

	wantVal := []byte("recovered-after-shed")
	_, err := h.client.KVSet(ctx, kvstore.SetReq{Key: valKey, Value: wantVal, TTL: time.Hour})
	require.NoError(t, err)
	pushed, err := h.client.KVListPush(ctx, kvstore.PushReq{
		Key:  listKey,
		Item: kvstore.Item{ID: "i1", Value: []byte("item-val")},
		TTL:  time.Hour,
	})
	require.NoError(t, err)
	require.True(t, pushed)

	tbl := h.coord.Table()
	sr, ok := tbl.RouteKVKey(valKey)
	require.True(t, ok)
	primaryNode := h.nodes[sr.Primary]
	primaryNode.mu.RLock()
	ms := primaryNode.replicas[sr.ShardID]
	primaryNode.mu.RUnlock()
	require.NotNil(t, ms)

	// 1. Saturate all kvBulkReadSem slots transiently, start KVGet + KVListPeek,
	// then free the slots after 35 ms; both calls must retry and succeed.
	semCap := cap(ms.kvBulkReadSem)
	for range semCap {
		ms.kvBulkReadSem <- struct{}{}
	}
	releaseTimer := time.AfterFunc(35*time.Millisecond, func() {
		for range semCap {
			<-ms.kvBulkReadSem
		}
	})
	defer releaseTimer.Stop()

	var wg sync.WaitGroup
	var getErr, peekErr error
	var gotVal []byte
	var gotItems []kvstore.Item

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, gotVal, getErr = h.client.KVGet(ctx, valKey)
	}()
	go func() {
		defer wg.Done()
		gotItems, peekErr = h.client.KVListPeek(ctx, listKey, 10, kvstore.NoMaxSeq)
	}()
	wg.Wait()

	require.NoError(t, getErr, "KVGet should recover after transient bulk read shedding")
	require.Equal(t, wantVal, gotVal)
	require.NoError(t, peekErr, "KVListPeek should recover after transient bulk read shedding")
	require.Len(t, gotItems, 1)
	require.Equal(t, "i1", gotItems[0].ID)

	// 2. Keep all slots held until a short-retry client exhausts retries; verify
	// it surfaces an error matching both ErrKVBulkReadLimit and ErrLimitExceeded.
	for range semCap {
		ms.kvBulkReadSem <- struct{}{}
	}
	defer func() {
		for range semCap {
			<-ms.kvBulkReadSem
		}
	}()

	shortClient, err := NewClient(ClientConfig{
		Transport:    h.client.transport,
		Coordinator:  h.coord,
		Clock:        h.client.clock,
		MaxRetries:   2,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	_, _, err = shortClient.KVGet(ctx, valKey)
	require.ErrorIs(t, err, ErrKVBulkReadLimit)
	require.ErrorIs(t, err, statestore.ErrLimitExceeded)
}
