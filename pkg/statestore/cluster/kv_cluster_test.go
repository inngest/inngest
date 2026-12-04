package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/stretchr/testify/require"
)

type kvClusterOpts struct {
	numNodes                int
	numRunShards            int
	numKVShards             int
	rf                      int
	useMemEngine            bool
	nodeIDs                 []string
	nodeAZs                 []string
	nodeShardKinds          []ShardKindSet
	leaseTTL                time.Duration
	maxDrift                time.Duration
	reportInterval          time.Duration
	kvCommitPersistInterval time.Duration
	kvSweepInterval         time.Duration
	kvOverlayBytes          int64
	clock                   sys.Clock
	useMemTransport         bool
}

type kvTestCluster struct {
	t          *testing.T
	clk        sys.Clock
	simClk     *sim.SimClock
	coord      *MemCoordinator
	nodes      map[string]*Node
	nodeOrder  []string
	addrs      map[string]string
	transports map[string]*tcp.Transport
	clientTr   *tcp.Transport
	mt         *MemTransport
	client     *Client
	cancel     context.CancelFunc

	closedMu    sync.Mutex
	closedNodes map[string]bool
}

func newKVTestCluster(t *testing.T, opts kvClusterOpts) *kvTestCluster {
	t.Helper()

	if opts.numNodes == 0 {
		opts.numNodes = len(opts.nodeIDs)
	}
	if opts.numNodes == 0 {
		opts.numNodes = 3
	}
	if opts.numRunShards == 0 {
		opts.numRunShards = 1
	}
	if opts.rf == 0 {
		opts.rf = 2
	}
	if opts.reportInterval == 0 {
		opts.reportInterval = 80 * time.Millisecond
	}
	if opts.kvCommitPersistInterval == 0 {
		opts.kvCommitPersistInterval = 25 * time.Millisecond
	}
	if opts.kvSweepInterval == 0 {
		opts.kvSweepInterval = DefaultKVSweepInterval
	}

	clk := opts.clock
	var simClk *sim.SimClock
	if clk == nil {
		clk = sys.NewRealClock()
	} else if sc, ok := clk.(*sim.SimClock); ok {
		simClk = sc
	}

	nodeIDs := opts.nodeIDs
	if len(nodeIDs) == 0 {
		nodeIDs = make([]string, opts.numNodes)
		for i := range opts.numNodes {
			nodeIDs[i] = fmt.Sprintf("n%d", i+1)
		}
	}
	azs := opts.nodeAZs
	if len(azs) == 0 {
		defaultAZs := []string{"az-a", "az-b", "az-c"}
		azs = make([]string, len(nodeIDs))
		for i := range nodeIDs {
			azs[i] = defaultAZs[i%len(defaultAZs)]
		}
	}

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
		LeaseTTL:   opts.leaseTTL,
		MaxDrift:   opts.maxDrift,
	})

	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*Node, len(nodeIDs))
	var transports map[string]*tcp.Transport
	var clientTr *tcp.Transport
	var mt *MemTransport

	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, len(nodeIDs))

	if opts.useMemTransport {
		mt = NewMemTransport(clk)
		for _, id := range nodeIDs {
			addrs[id] = id + ":9000"
		}
	} else {
		transports = make(map[string]*tcp.Transport, len(nodeIDs))
		for _, id := range nodeIDs {
			tr := tcp.New(tcp.Config{
				ControlStreamsPerNode: 2,
				BulkStreamsPerNode:    2,
			})
			nodeID := id
			addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				handlerMu.RLock()
				h := handlers[nodeID]
				handlerMu.RUnlock()
				if h == nil {
					return 0, nil, ErrPeerUnavailable
				}
				return h(ctx, msgID, payload)
			})
			require.NoError(t, err, "tcp listen %s", id)
			transports[id] = tr
			addrs[id] = addr
		}
	}

	initNodes := make([]NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		var kinds ShardKindSet
		if i < len(opts.nodeShardKinds) {
			kinds = opts.nodeShardKinds[i]
		}
		initNodes[i] = NodeRow{
			ID:         id,
			Addr:       addrs[id],
			AZ:         azs[i],
			BootID:     id + "-boot-1",
			Voter:      true,
			ShardKinds: kinds,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	initCmd := Command{
		Type:         CmdInit,
		Nodes:        initNodes,
		RF:           opts.rf,
		NumRunShards: opts.numRunShards,
		NumKVShards:  opts.numKVShards,
	}
	if opts.leaseTTL > 0 {
		initCmd.LeaseTTLMS = opts.leaseTTL.Milliseconds()
	}
	if opts.maxDrift > 0 {
		initCmd.MaxDriftMS = opts.maxDrift.Milliseconds()
	}

	if _, err := coord.Propose(ctx, initCmd); err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	for i, id := range nodeIDs {
		var kinds ShardKindSet
		if i < len(opts.nodeShardKinds) {
			kinds = opts.nodeShardKinds[i]
		}
		var nodeTr RPCTransport
		if opts.useMemTransport {
			nodeTr = mt.Client(addrs[id])
		} else {
			nodeTr = transports[id]
		}

		ncfg := NodeConfig{
			NodeID:                     id,
			Addr:                       addrs[id],
			AZ:                         azs[i],
			BootID:                     id + "-boot-1",
			ShardKinds:                 kinds,
			Clock:                      clk,
			Coordinator:                coord,
			Transport:                  nodeTr,
			ReportInterval:             opts.reportInterval,
			KeyTTL:                     24 * time.Hour,
			ClaimTTL:                   24 * time.Hour,
			KVUseMemEngine:             opts.useMemEngine,
			KVCacheBytes:               64 << 20,
			KVMemTableBytes:            4 << 20,
			KVMinBlockCacheBytes:       8 << 20,
			KVOverlayBytes:             opts.kvOverlayBytes,
			KVCommitPersistInterval:    opts.kvCommitPersistInterval,
			KVCommitPersistMinInterval: 5 * time.Millisecond,
			KVSweepInterval:            opts.kvSweepInterval,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(128),
				engine.WithAuxMaxEntries(256),
			},
		}
		if opts.useMemTransport {
			seedBase := uint64((i + 1) * 1000)
			ncfg.WALFS = sim.NewSimFS(sim.NewRand(seedBase))
			ncfg.ShardFSFactory = makeKVSimShardFSFactory(seedBase + 100)
		} else {
			ncfg.DataDir = t.TempDir()
		}

		node, err := NewNode(ncfg)
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		if opts.useMemTransport {
			mt.Register(addrs[id], node.HandleRPC)
		} else {
			handlerMu.Lock()
			handlers[id] = node.HandleRPC
			handlerMu.Unlock()
		}
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	// Wait until all shard primaries are open, term-barrier confirmed, and
	// followers have acknowledged at least the term barrier.
	kvClusterWaitUntil(t, 10*time.Second, "all kv cluster primaries open and synced", func() bool {
		if simClk != nil {
			simClk.Advance(5 * time.Millisecond)
		}
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	for _, id := range nodeIDs {
		_, err := nodes[id].SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	// Verify the requested KV engine backend was actually mounted on every KV shard.
	tbl := coord.Table()
	for _, sid := range tbl.KVShardIDs {
		sr, ok := tbl.Shard(sid)
		require.True(t, ok)
		for _, nid := range sr.Replicas {
			kv := nodes[nid].KVShard(sid)
			require.NotNil(t, kv, "node %s missing KVShard %d", nid, sid)
			if opts.useMemEngine {
				_, isMem := kv.backend.(*MemKVSnapshotter)
				require.True(t, isMem, "expected MemKVSnapshotter on %s shard %d, got %T", nid, sid, kv.backend)
			} else {
				_, isPebble := kv.backend.(*PebbleKVSnapshotter)
				require.True(t, isPebble, "expected PebbleKVSnapshotter on %s shard %d, got %T", nid, sid, kv.backend)
			}
		}
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	var cTr RPCTransport
	if opts.useMemTransport {
		cTr = mt.Client("client")
	} else {
		clientTr = tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		cTr = clientTr
	}

	client, err := NewClient(ClientConfig{
		Transport:    cTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   10,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &kvTestCluster{
		t:           t,
		clk:         clk,
		simClk:      simClk,
		coord:       coord,
		nodes:       nodes,
		nodeOrder:   nodeIDs,
		addrs:       addrs,
		transports:  transports,
		clientTr:    clientTr,
		mt:          mt,
		client:      client,
		cancel:      cancel,
		closedNodes: make(map[string]bool),
	}
	t.Cleanup(tc.close)
	return tc
}

func (tc *kvTestCluster) stopNode(id string) {
	tc.closedMu.Lock()
	if tc.closedNodes[id] {
		tc.closedMu.Unlock()
		return
	}
	tc.closedNodes[id] = true
	tc.closedMu.Unlock()

	if tc.transports != nil {
		if tr := tc.transports[id]; tr != nil {
			_ = tr.Close()
		}
	}
	if tc.mt != nil {
		tc.mt.Isolate(tc.addrs[id])
	}
	if n := tc.nodes[id]; n != nil {
		_ = n.Close()
	}
}

func (tc *kvTestCluster) close() {
	tc.cancel()
	if tc.clientTr != nil {
		_ = tc.clientTr.Close()
	}
	for _, id := range tc.nodeOrder {
		tc.stopNode(id)
	}
	_ = tc.coord.Close()
}

func makeKVSimShardFSFactory(seedBase uint64) ShardFSFactory {
	var seq atomic.Uint64
	return func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		n := seq.Add(1)
		base := seedBase + uint64(shardID)*31 + n*7
		catchupFS := sim.NewSimFS(sim.NewRand(base + 3))
		if kind == ShardKindIdem || kind == ShardKindKV {
			return nil, nil, catchupFS, nil
		}
		coldFS := sim.NewSimFS(sim.NewRand(base + 1))
		auxFS := sim.NewSimFS(sim.NewRand(base + 2))
		return coldFS, auxFS, catchupFS, nil
	}
}

func kvClusterWaitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cond() {
		return
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func findKVKeysPerShard(t *testing.T, tbl *Table, kind kvstore.Kind, prefix string) map[uint32]kvstore.Key {
	t.Helper()
	out := make(map[uint32]kvstore.Key, len(tbl.KVShardIDs))
	for i := range 50000 {
		if len(out) == len(tbl.KVShardIDs) {
			break
		}
		k := testKVKey(t, kind, byte(i), "ns_kv", fmt.Sprintf("%s_%d", prefix, i))
		sr, ok := tbl.RouteKVKey(k)
		if !ok {
			t.Fatalf("RouteKVKey returned false for valid table")
		}
		if _, exists := out[sr.ShardID]; !exists {
			out[sr.ShardID] = k
		}
	}
	if len(out) != len(tbl.KVShardIDs) {
		t.Fatalf("only found keys for %d/%d KV shards", len(out), len(tbl.KVShardIDs))
	}
	return out
}

func findKVKeysForShard(t *testing.T, tbl *Table, shardID uint32, kind kvstore.Kind, prefix string, count int) []kvstore.Key {
	t.Helper()
	out := make([]kvstore.Key, 0, count)
	for i := range 50000 {
		if len(out) == count {
			break
		}
		k := testKVKey(t, kind, byte(i), "ns_s", fmt.Sprintf("%s_%d", prefix, i))
		sr, ok := tbl.RouteKVKey(k)
		if !ok {
			t.Fatalf("RouteKVKey returned false")
		}
		if sr.ShardID == shardID {
			out = append(out, k)
		}
	}
	if len(out) != count {
		t.Fatalf("only found %d/%d keys for KV shard %d", len(out), count, shardID)
	}
	return out
}

type kvListDump struct {
	Meta  kvstore.Meta
	Items []kvstore.Item
}

type kvEngineDump struct {
	Values map[kvstore.Key]kvstore.Entry
	Lists  map[kvstore.Key]kvListDump
}

func snapshotKVEngineState(t *testing.T, kv *KVShard) kvEngineDump {
	t.Helper()
	kv.applyStateMu.Lock()
	eng := kv.eng
	kv.applyStateMu.Unlock()
	require.NotNil(t, eng)

	dump := kvEngineDump{
		Values: make(map[kvstore.Key]kvstore.Entry),
		Lists:  make(map[kvstore.Key]kvListDump),
	}

	var keys []kvstore.Key
	metas := make(map[kvstore.Key]kvstore.Meta)
	var cursor []byte
	for {
		next, err := eng.ScanMeta(cursor, 256, func(k kvstore.Key, m kvstore.Meta) bool {
			keys = append(keys, k)
			metas[k] = m
			return true
		})
		require.NoError(t, err)
		if next == nil {
			break
		}
		cursor = next
	}

	for _, k := range keys {
		m := metas[k]
		switch k.Kind {
		case kvstore.KindValue:
			gotMeta, pin, ok, err := eng.Get(k)
			require.NoError(t, err)
			require.True(t, ok, "meta existed without value for key %v", k)
			valCopy := append([]byte(nil), pin.Bytes...)
			pin.Release()
			dump.Values[k] = kvstore.Entry{
				Key:   k,
				Meta:  gotMeta,
				Value: valCopy,
			}
		case kvstore.KindList:
			var items []kvstore.Item
			err := eng.ScanListItems(k, 0, kvstore.NoMaxSeq, func(seq uint64, itemID string, val []byte) bool {
				items = append(items, kvstore.Item{
					ID:    itemID,
					Seq:   seq,
					Value: append([]byte(nil), val...),
				})
				return true
			})
			require.NoError(t, err)
			dump.Lists[k] = kvListDump{
				Meta:  m,
				Items: items,
			}
		}
	}
	return dump
}

func forEachKVClusterBackend(t *testing.T, fn func(t *testing.T, useMem bool)) {
	for _, tc := range []struct {
		name   string
		useMem bool
	}{
		{name: "mem", useMem: true},
		{name: "pebble", useMem: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn(t, tc.useMem)
		})
	}
}

// TestKVClusterEndToEndCRUDListsAndBulkLane exercises all 9 Client KV methods
// across 4 KV shards on a real 3-node RF=2 TCP cluster, verifies >256 KiB
// payloads cross the TCP bulk lane (4 MiB value + 512 KiB list item), and
// confirms the node-wide commit-persister loop advances PersistedCommittedLSN
// and drains every shard's overlay into its MemEngine / Pebble engine.
func TestKVClusterEndToEndCRUDListsAndBulkLane(t *testing.T) {
	forEachKVClusterBackend(t, func(t *testing.T, useMem bool) {
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:                3,
			numRunShards:            1,
			numKVShards:             4,
			rf:                      2,
			useMemEngine:            useMem,
			kvCommitPersistInterval: 20 * time.Millisecond,
		})
		ctx := context.Background()
		c := tc.client
		tbl := tc.coord.Table()
		require.Len(t, tbl.KVShardIDs, 4)

		valKeys := findKVKeysPerShard(t, tbl, kvstore.KindValue, "crud_v")
		listKeys := findKVKeysPerShard(t, tbl, kvstore.KindList, "crud_l")

		nowMS := time.Now().UnixMilli()

		// Exercise KVSet, KVGet, KVExtend, KVDelete on every KV shard.
		for idx, sid := range tbl.KVShardIDs {
			k := valKeys[sid]
			_, _, err := c.KVGet(ctx, k)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			// CAS create with Expected == 0.
			initVal := fmt.Appendf(nil, "initial-val-shard-%d", sid)
			m1, err := c.KVSet(ctx, kvstore.SetReq{
				Key:      k,
				Value:    initVal,
				Expected: new(uint64(0)),
			})
			require.NoError(t, err)
			require.NotZero(t, m1.Version)
			require.Equal(t, uint32(len(initVal)), m1.ValueLen)
			require.Zero(t, m1.ExpiresAtMS)

			// Duplicate CAS create with Expected == 0 returns ErrConflict.
			_, err = c.KVSet(ctx, kvstore.SetReq{
				Key:      k,
				Value:    []byte("conflict"),
				Expected: new(uint64(0)),
			})
			require.ErrorIs(t, err, kvstore.ErrConflict)

			// CAS overwrite with Expected == m1.Version and absolute ExpiresAtMS.
			exp1 := nowMS + int64(10*time.Minute/time.Millisecond) + int64(idx*1000)
			val2 := fmt.Appendf(nil, "updated-val-shard-%d", sid)
			m2, err := c.KVSet(ctx, kvstore.SetReq{
				Key:         k,
				Value:       val2,
				Expected:    new(m1.Version),
				ExpiresAtMS: exp1,
			})
			require.NoError(t, err)
			require.Equal(t, m1.Version+1, m2.Version)
			require.Equal(t, exp1, m2.ExpiresAtMS)
			require.Equal(t, uint32(len(val2)), m2.ValueLen)

			// Stale Expected returns ErrConflict.
			_, err = c.KVSet(ctx, kvstore.SetReq{
				Key:      k,
				Value:    []byte("stale"),
				Expected: new(m1.Version),
			})
			require.ErrorIs(t, err, kvstore.ErrConflict)

			// KVGet verifies Meta + Value.
			gotMeta, gotVal, err := c.KVGet(ctx, k)
			require.NoError(t, err)
			require.Equal(t, m2, gotMeta)
			require.Equal(t, val2, gotVal)

			// KVExtend advances ExpiresAtMS while preserving Version and ValueLen.
			exp2 := exp1 + int64(20*time.Minute/time.Millisecond)
			require.NoError(t, c.KVExtend(ctx, k, exp2))
			extMeta, extVal, err := c.KVGet(ctx, k)
			require.NoError(t, err)
			require.Equal(t, m2.Version, extMeta.Version)
			require.Equal(t, m2.ValueLen, extMeta.ValueLen)
			require.Equal(t, exp2, extMeta.ExpiresAtMS)
			require.Equal(t, val2, extVal)

			// KVDelete rejects mismatched Expected version and mismatched ExpectedExpiresAtMS.
			err = c.KVDelete(ctx, kvstore.DeleteReq{
				Key:      k,
				Expected: new(m1.Version),
			})
			require.ErrorIs(t, err, kvstore.ErrConflict)

			err = c.KVDelete(ctx, kvstore.DeleteReq{
				Key:                 k,
				Expected:            new(m2.Version),
				ExpectedExpiresAtMS: new(exp1), // stale expiry
			})
			require.ErrorIs(t, err, kvstore.ErrConflict)

			// Matching Expected + ExpectedExpiresAtMS deletes cleanly.
			err = c.KVDelete(ctx, kvstore.DeleteReq{
				Key:                 k,
				Expected:            new(m2.Version),
				ExpectedExpiresAtMS: new(exp2),
			})
			require.NoError(t, err)

			_, _, err = c.KVGet(ctx, k)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			// Re-seed one live value per shard so all 4 shards retain committed data.
			liveKey := testKVKey(t, kvstore.KindValue, byte(sid), "ns_live", fmt.Sprintf("live_%d", sid))
			_, err = c.KVSet(ctx, kvstore.SetReq{
				Key:   liveKey,
				Value: fmt.Appendf(nil, "live-data-%d", sid),
			})
			require.NoError(t, err)
		}

		// Exercise KVListPush, KVListStat, KVListPeek, KVListRemove, KVListClear across shards.
		for idx, sid := range tbl.KVShardIDs {
			lk := listKeys[sid]
			listExp := nowMS + int64(30*time.Minute/time.Millisecond) + int64(idx*1000)

			// Missing list stat is zero.
			st0, err := c.KVListStat(ctx, lk)
			require.NoError(t, err)
			require.Equal(t, kvstore.ListStat{}, st0)

			// Push new item-1.
			pushed, err := c.KVListPush(ctx, kvstore.PushReq{
				Key:         lk,
				Item:        kvstore.Item{ID: "item-1", Value: []byte("first")},
				ExpiresAtMS: listExp,
			})
			require.NoError(t, err)
			require.True(t, pushed)

			// Duplicate item-1 with Overwrite: false is ignored (pushed == false).
			pushed, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:         lk,
				Item:        kvstore.Item{ID: "item-1", Value: []byte("ignored")},
				Overwrite:   false,
				ExpiresAtMS: listExp,
			})
			require.NoError(t, err)
			require.False(t, pushed)

			// Push item-2.
			pushed, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:         lk,
				Item:        kvstore.Item{ID: "item-2", Value: []byte("second")},
				ExpiresAtMS: listExp,
			})
			require.NoError(t, err)
			require.True(t, pushed)

			itemsBeforeOverwrite, err := c.KVListPeek(ctx, lk, 10, kvstore.NoMaxSeq)
			require.NoError(t, err)
			require.Len(t, itemsBeforeOverwrite, 2)
			seq1 := itemsBeforeOverwrite[0].Seq
			seq2 := itemsBeforeOverwrite[1].Seq
			require.Less(t, seq1, seq2)

			// Overwrite item-1 keeps its original arrival Seq.
			pushed, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:         lk,
				Item:        kvstore.Item{ID: "item-1", Value: []byte("first-overwritten")},
				Overwrite:   true,
				ExpiresAtMS: listExp,
			})
			require.NoError(t, err)
			require.True(t, pushed)

			// MaxItems enforcement -> ErrFull.
			_, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:      lk,
				Item:     kvstore.Item{ID: "item-3", Value: []byte("x")},
				MaxItems: 2,
			})
			require.ErrorIs(t, err, kvstore.ErrFull)

			// MaxBytes enforcement -> ErrFull.
			_, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:      lk,
				Item:     kvstore.Item{ID: "item-3", Value: []byte("0123456789")},
				MaxBytes: int64(len("first-overwritten") + len("second") + 5),
			})
			require.ErrorIs(t, err, kvstore.ErrFull)

			// KVListStat checks Count, Bytes, LastSeq, ExpiresAtMS.
			st, err := c.KVListStat(ctx, lk)
			require.NoError(t, err)
			require.Equal(t, uint32(2), st.Count)
			require.Equal(t, uint64(len("first-overwritten")+len("second")), st.Bytes)
			require.Equal(t, seq2, st.LastSeq)
			require.Equal(t, listExp, st.ExpiresAtMS)

			// KVListPeek with maxSeq == 0 returns empty.
			emptyItems, err := c.KVListPeek(ctx, lk, 10, 0)
			require.NoError(t, err)
			require.Empty(t, emptyItems)

			// KVListPeek bounded by maxSeq == seq1 returns only item-1 with overwritten value.
			bounded, err := c.KVListPeek(ctx, lk, 10, seq1)
			require.NoError(t, err)
			require.Len(t, bounded, 1)
			require.Equal(t, "item-1", bounded[0].ID)
			require.Equal(t, seq1, bounded[0].Seq)
			require.Equal(t, []byte("first-overwritten"), bounded[0].Value)

			// KVListPeek unbounded returns both items in original arrival order.
			allItems, err := c.KVListPeek(ctx, lk, 10, kvstore.NoMaxSeq)
			require.NoError(t, err)
			require.Len(t, allItems, 2)
			require.Equal(t, "item-1", allItems[0].ID)
			require.Equal(t, seq1, allItems[0].Seq)
			require.Equal(t, "item-2", allItems[1].ID)
			require.Equal(t, seq2, allItems[1].Seq)

			if idx%2 == 0 {
				// KVListRemove removes item-1, then removing last item empties Stat.
				require.NoError(t, c.KVListRemove(ctx, kvstore.RemoveReq{
					Key:         lk,
					IDs:         []string{"item-1"},
					ExpiresAtMS: listExp,
				}))
				stMid, err := c.KVListStat(ctx, lk)
				require.NoError(t, err)
				require.Equal(t, uint32(1), stMid.Count)

				require.NoError(t, c.KVListRemove(ctx, kvstore.RemoveReq{
					Key: lk,
					IDs: []string{"item-2"},
				}))
				stEmpty, err := c.KVListStat(ctx, lk)
				require.NoError(t, err)
				require.Equal(t, kvstore.ListStat{}, stEmpty)
			} else {
				// KVListClear clears all items at once.
				require.NoError(t, c.KVListClear(ctx, lk))
				stCleared, err := c.KVListStat(ctx, lk)
				require.NoError(t, err)
				require.Equal(t, kvstore.ListStat{}, stCleared)
				peekAfterClear, err := c.KVListPeek(ctx, lk, 10, kvstore.NoMaxSeq)
				require.NoError(t, err)
				require.Empty(t, peekAfterClear)
			}
		}

		// Bulk-lane test over real TCP: 4 MiB value (Set, Get, Extend) + 512 KiB list item (Push, Peek).
		const fourMiB = 4 << 20
		bigVal := make([]byte, fourMiB)
		for i := range bigVal {
			bigVal[i] = byte((i*17 + 3) & 0xff)
		}
		bigKey := valKeys[tbl.KVShardIDs[0]]
		bulkBefore := tc.clientTr.Stats().BulkRequests

		bigExp1 := nowMS + int64(15*time.Minute/time.Millisecond)
		bigMeta, err := c.KVSet(ctx, kvstore.SetReq{
			Key:         bigKey,
			Value:       bigVal,
			ExpiresAtMS: bigExp1,
		})
		require.NoError(t, err)
		require.Equal(t, uint32(fourMiB), bigMeta.ValueLen)
		require.Greater(t, tc.clientTr.Stats().BulkRequests, bulkBefore, "4 MiB KVSet must cross TCP bulk lane")

		gotBigMeta, gotBigVal, err := c.KVGet(ctx, bigKey)
		require.NoError(t, err)
		require.Equal(t, bigMeta, gotBigMeta)
		require.True(t, bytes.Equal(bigVal, gotBigVal), "4 MiB KVGet payload mismatch")

		// KVExtend preserves ValueLen == 4 MiB and Version without rewriting the value.
		bigExp2 := bigExp1 + int64(30*time.Minute/time.Millisecond)
		require.NoError(t, c.KVExtend(ctx, bigKey, bigExp2))
		extBigMeta, extBigVal, err := c.KVGet(ctx, bigKey)
		require.NoError(t, err)
		require.Equal(t, bigMeta.Version, extBigMeta.Version)
		require.Equal(t, uint32(fourMiB), extBigMeta.ValueLen)
		require.Equal(t, bigExp2, extBigMeta.ExpiresAtMS)
		require.True(t, bytes.Equal(bigVal, extBigVal))

		// 512 KiB list item push + peek over TCP bulk lane.
		const halfMiB = 512 << 10
		bigItemVal := make([]byte, halfMiB)
		for i := range bigItemVal {
			bigItemVal[i] = byte((i*29 + 11) & 0xff)
		}
		bigListKey := listKeys[tbl.KVShardIDs[1]]
		bulkBeforeList := tc.clientTr.Stats().BulkRequests
		pushed, err := c.KVListPush(ctx, kvstore.PushReq{
			Key:  bigListKey,
			Item: kvstore.Item{ID: "bulk-item", Value: bigItemVal},
		})
		require.NoError(t, err)
		require.True(t, pushed)
		require.Greater(t, tc.clientTr.Stats().BulkRequests, bulkBeforeList, "512 KiB KVListPush must cross TCP bulk lane")

		peekBig, err := c.KVListPeek(ctx, bigListKey, 10, kvstore.NoMaxSeq)
		require.NoError(t, err)
		require.Len(t, peekBig, 1)
		require.Equal(t, "bulk-item", peekBig[0].ID)
		require.True(t, bytes.Equal(bigItemVal, peekBig[0].Value))

		// Verify the node-wide kvCommitPersistLoop advances PersistedCommittedLSN
		// and drains committed overlay records into every replica's engine.
		kvClusterWaitUntil(t, 5*time.Second, "node-wide commit persister drains all KV shards", func() bool {
			curTbl := tc.coord.Table()
			for _, sid := range curTbl.KVShardIDs {
				sr, ok := curTbl.Shard(sid)
				if !ok {
					return false
				}
				primaryKV := tc.nodes[sr.Primary].KVShard(sid)
				if primaryKV == nil || primaryKV.CommittedLSN() == 0 {
					return false
				}
				for _, nid := range sr.InSync {
					n := tc.nodes[nid]
					kv := n.KVShard(sid)
					if kv == nil {
						return false
					}
					committed := kv.CommittedLSN()
					if committed < primaryKV.CommittedLSN() {
						return false
					}
					w := n.WALCoordinator().WAL()
					if w.PersistedCommittedLSN(sid) < committed {
						return false
					}
					if kv.EngineAppliedLSN() != committed || kv.AppliedLSN() != committed {
						return false
					}
					if kv.HasPendingApply() {
						return false
					}
				}
			}
			return true
		})
	})
}

// TestKVClusterPrimaryFailoverAndClientRedirect verifies both planned primary
// transfer (NotPrimaryError redirect) and unplanned primary crash failover
// (Controller election + ErrPeerUnavailable redirect) on a 3-node RF=2 TCP
// cluster with zero data loss and monotonic non-repeating versions.
func TestKVClusterPrimaryFailoverAndClientRedirect(t *testing.T) {
	forEachKVClusterBackend(t, func(t *testing.T, useMem bool) {
		leaseTTL := 450 * time.Millisecond
		maxDrift := 20 * time.Millisecond

		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:                3,
			numRunShards:            1,
			numKVShards:             4,
			rf:                      2,
			useMemEngine:            useMem,
			leaseTTL:                leaseTTL,
			maxDrift:                maxDrift,
			reportInterval:          75 * time.Millisecond,
			kvCommitPersistInterval: 25 * time.Millisecond,
		})
		ctx := context.Background()
		c := tc.client
		tbl := tc.coord.Table()

		// Part A: Planned primary transfer + automatic NotPrimaryError client redirect.
		sidA := tbl.KVShardIDs[0]
		srA, ok := tbl.Shard(sidA)
		require.True(t, ok)
		oldPrimaryA := srA.Primary
		var followerA string
		for _, r := range srA.InSync {
			if r != oldPrimaryA {
				followerA = r
				break
			}
		}
		require.NotEmpty(t, followerA)

		keysA := findKVKeysForShard(t, tbl, sidA, kvstore.KindValue, "failover_a", 2)
		listsA := findKVKeysForShard(t, tbl, sidA, kvstore.KindList, "failover_la", 1)

		mA1, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysA[0],
			Value:    []byte("before-transfer"),
			Expected: new(uint64(0)),
		})
		require.NoError(t, err)

		pushed, err := c.KVListPush(ctx, kvstore.PushReq{
			Key:  listsA[0],
			Item: kvstore.Item{ID: "a-1", Value: []byte("item-before-transfer")},
		})
		require.NoError(t, err)
		require.True(t, pushed)

		// Ensure followerA has received all committed writes before transfer.
		kvClusterWaitUntil(t, 5*time.Second, "followerA caught up before transfer", func() bool {
			pKV := tc.nodes[oldPrimaryA].KVShard(sidA)
			fKV := tc.nodes[followerA].KVShard(sidA)
			return pKV != nil && fKV != nil && fKV.DurableLSN() >= pKV.CommittedLSN()
		})

		// Execute planned primary transfer on the cluster without refreshing
		// client c's cached table, so c starts with stale routing to oldPrimaryA
		// and must automatically redirect on NotPrimaryError.
		staleBeforeA, ok := c.Table().Shard(sidA)
		require.True(t, ok)
		require.Equal(t, oldPrimaryA, staleBeforeA.Primary)

		require.NoError(t, tc.nodes[oldPrimaryA].executeTransferPrimary(ctx, sidA, followerA))
		afterTransfer, ok := tc.coord.Table().Shard(sidA)
		require.True(t, ok)
		require.Equal(t, followerA, afterTransfer.Primary)

		// Verify client still caches oldPrimaryA prior to the KV call.
		staleStillA, ok := c.Table().Shard(sidA)
		require.True(t, ok)
		require.Equal(t, oldPrimaryA, staleStillA.Primary)

		// Client automatically redirects on NotPrimaryError with zero data loss.
		gotMetaA, gotValA, err := c.KVGet(ctx, keysA[0])
		require.NoError(t, err)
		require.Equal(t, mA1.Version, gotMetaA.Version)
		require.Equal(t, []byte("before-transfer"), gotValA)

		refreshedA, ok := c.Table().Shard(sidA)
		require.True(t, ok)
		require.Equal(t, followerA, refreshedA.Primary)

		// Subsequent write on new primary produces a strictly higher version.
		mA2, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysA[0],
			Value:    []byte("after-transfer"),
			Expected: new(mA1.Version),
		})
		require.NoError(t, err)
		require.Greater(t, mA2.Version, mA1.Version)

		// Delete + recreate yields a strictly higher non-repeating version.
		require.NoError(t, c.KVDelete(ctx, kvstore.DeleteReq{
			Key:      keysA[0],
			Expected: new(mA2.Version),
		}))
		mA3, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysA[0],
			Value:    []byte("recreated-after-transfer"),
			Expected: new(uint64(0)),
		})
		require.NoError(t, err)
		require.Greater(t, mA3.Version, mA2.Version)

		// Verify list survived planned transfer intact.
		itemsA, err := c.KVListPeek(ctx, listsA[0], 10, kvstore.NoMaxSeq)
		require.NoError(t, err)
		require.Len(t, itemsA, 1)
		require.Equal(t, "a-1", itemsA[0].ID)
		require.Equal(t, []byte("item-before-transfer"), itemsA[0].Value)

		// Part B: Unplanned primary crash + Controller election + ErrPeerUnavailable redirect.
		sidB := tbl.KVShardIDs[1]
		srB, ok := tc.coord.Table().Shard(sidB)
		require.True(t, ok)
		crashedPrimary := srB.Primary
		var survivingFollower string
		for _, r := range srB.InSync {
			if r != crashedPrimary {
				survivingFollower = r
				break
			}
		}
		require.NotEmpty(t, survivingFollower)

		// Start Controller using a surviving node's RPC wiring for failover election.
		ctrl := NewController(tc.coord, tc.nodes[survivingFollower].ControllerConfig(ControllerConfig{
			Clock:         tc.clk,
			LeaseTTL:      leaseTTL,
			MaxDrift:      maxDrift,
			NodeDeadAfter: 500 * time.Millisecond,
			StepInterval:  50 * time.Millisecond,
		}))
		ctrl.Start(ctx)
		t.Cleanup(ctrl.Stop)

		keysB := findKVKeysForShard(t, tc.coord.Table(), sidB, kvstore.KindValue, "failover_b", 2)
		listsB := findKVKeysForShard(t, tc.coord.Table(), sidB, kvstore.KindList, "failover_lb", 1)

		mB1, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysB[0],
			Value:    []byte("before-crash-v1"),
			Expected: new(uint64(0)),
		})
		require.NoError(t, err)
		mB2, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysB[0],
			Value:    []byte("before-crash-v2"),
			Expected: new(mB1.Version),
		})
		require.NoError(t, err)
		require.Greater(t, mB2.Version, mB1.Version)

		for i := range 3 {
			okPush, pushErr := c.KVListPush(ctx, kvstore.PushReq{
				Key:  listsB[0],
				Item: kvstore.Item{ID: fmt.Sprintf("b-%d", i), Value: fmt.Appendf(nil, "crash-item-%d", i)},
			})
			require.NoError(t, pushErr)
			require.True(t, okPush)
		}
		statBeforeCrash, err := c.KVListStat(ctx, listsB[0])
		require.NoError(t, err)
		require.Equal(t, uint32(3), statBeforeCrash.Count)

		// Confirm client currently routes sidB to crashedPrimary before crashing it.
		cachedRowB, ok := c.Table().Shard(sidB)
		require.True(t, ok)
		require.Equal(t, crashedPrimary, cachedRowB.Primary)

		// Crash the primary node of sidB.
		tc.stopNode(crashedPrimary)

		// Wait for Controller to elect survivingFollower and for it to open as primary.
		kvClusterWaitUntil(t, 10*time.Second, "controller elects surviving follower after crash", func() bool {
			cur, exists := tc.coord.Table().Shard(sidB)
			if !exists || cur.Primary != survivingFollower || cur.MinCommittedTerm < cur.Term {
				return false
			}
			rep := tc.nodes[survivingFollower].Replica(sidB)
			return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
		})

		// Client still holds stale table pointing to crashedPrimary; KVGet hits
		// ErrPeerUnavailable, refreshes from surviving seeds, and redirects!
		gotMetaB, gotValB, err := c.KVGet(ctx, keysB[0])
		require.NoError(t, err)
		require.Equal(t, mB2.Version, gotMetaB.Version)
		require.Equal(t, []byte("before-crash-v2"), gotValB)

		refreshedB, ok := c.Table().Shard(sidB)
		require.True(t, ok)
		require.Equal(t, survivingFollower, refreshedB.Primary)

		// List items survived crash with zero data loss.
		itemsB, err := c.KVListPeek(ctx, listsB[0], 10, kvstore.NoMaxSeq)
		require.NoError(t, err)
		require.Len(t, itemsB, 3)
		for i := range 3 {
			require.Equal(t, fmt.Sprintf("b-%d", i), itemsB[i].ID)
			require.Equal(t, fmt.Appendf(nil, "crash-item-%d", i), itemsB[i].Value)
		}

		// Writes continue on the promoted primary with monotonic non-repeating versions.
		mB3, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysB[0],
			Value:    []byte("after-crash-v3"),
			Expected: new(mB2.Version),
		})
		require.NoError(t, err)
		require.Greater(t, mB3.Version, mB2.Version)

		require.NoError(t, c.KVDelete(ctx, kvstore.DeleteReq{
			Key:      keysB[0],
			Expected: new(mB3.Version),
		}))
		mB4, err := c.KVSet(ctx, kvstore.SetReq{
			Key:      keysB[0],
			Value:    []byte("after-crash-recreated"),
			Expected: new(uint64(0)),
		})
		require.NoError(t, err)
		require.Greater(t, mB4.Version, mB3.Version)

		// New list push receives strictly greater Seq.
		okPush, err := c.KVListPush(ctx, kvstore.PushReq{
			Key:  listsB[0],
			Item: kvstore.Item{ID: "b-after", Value: []byte("after-crash-item")},
		})
		require.NoError(t, err)
		require.True(t, okPush)
		statAfterCrash, err := c.KVListStat(ctx, listsB[0])
		require.NoError(t, err)
		require.Equal(t, uint32(4), statAfterCrash.Count)
		require.Greater(t, statAfterCrash.LastSeq, statBeforeCrash.LastSeq)
	})
}

// TestKVClusterFullCatchupAndShardMoveUnderLoad expands and moves a KV shard
// onto a third node while concurrent writers hammer KVSet, KVExtend, and
// KVListPush through Client, verifying PinSnapshot full catchup succeeds under
// live writes, the new replica joins InSync, and all replicas converge to
// identical logical KV and list state.
func TestKVClusterFullCatchupAndShardMoveUnderLoad(t *testing.T) {
	forEachKVClusterBackend(t, func(t *testing.T, useMem bool) {
		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:                3,
			numRunShards:            1,
			numKVShards:             1,
			rf:                      2,
			useMemEngine:            useMem,
			kvCommitPersistInterval: 20 * time.Millisecond,
		})
		ctx := context.Background()
		c := tc.client
		tbl := tc.coord.Table()
		require.Len(t, tbl.KVShardIDs, 1)

		sid := tbl.KVShardIDs[0]
		origRow, ok := tbl.Shard(sid)
		require.True(t, ok)
		require.Len(t, origRow.Replicas, 2)
		require.Len(t, origRow.InSync, 2)

		primaryID := origRow.Primary
		var followerID, thirdNodeID string
		for _, r := range origRow.InSync {
			if r != primaryID {
				followerID = r
				break
			}
		}
		for _, nid := range tc.nodeOrder {
			if !slices.Contains(origRow.Replicas, nid) {
				thirdNodeID = nid
				break
			}
		}
		require.NotEmpty(t, followerID)
		require.NotEmpty(t, thirdNodeID)

		// Pre-seed values (including a 300 KiB blob so Pebble writes SST + blob
		// files) and lists before starting live writers and catchup.
		nowMS := time.Now().UnixMilli()
		baseExp := nowMS + int64(time.Hour/time.Millisecond)

		const numValKeys = 16
		const numListKeys = 4
		valKeys := make([]kvstore.Key, numValKeys)
		for i := range numValKeys {
			valKeys[i] = testKVKey(t, kvstore.KindValue, byte(i+1), "load_ns", fmt.Sprintf("vk_%d", i))
			val := fmt.Appendf(nil, "seed-val-%d", i)
			if i == 0 {
				val = bytes.Repeat([]byte("S"), 300<<10)
			}
			_, err := c.KVSet(ctx, kvstore.SetReq{
				Key:         valKeys[i],
				Value:       val,
				ExpiresAtMS: baseExp,
			})
			require.NoError(t, err)
		}
		listKeys := make([]kvstore.Key, numListKeys)
		for i := range numListKeys {
			listKeys[i] = testKVKey(t, kvstore.KindList, byte(i+50), "load_ns", fmt.Sprintf("lk_%d", i))
			for j := range 3 {
				_, err := c.KVListPush(ctx, kvstore.PushReq{
					Key:         listKeys[i],
					Item:        kvstore.Item{ID: fmt.Sprintf("seed-%d", j), Value: fmt.Appendf(nil, "seed-item-%d-%d", i, j)},
					ExpiresAtMS: baseExp,
				})
				require.NoError(t, err)
			}
		}

		// Wait for seeded data to drain into the primary engine so PinSnapshot
		// ships real on-disk state alongside concurrent live writes.
		kvClusterWaitUntil(t, 5*time.Second, "seeded writes drained to engine", func() bool {
			kv := tc.nodes[primaryID].KVShard(sid)
			return kv != nil && kv.EngineAppliedLSN() >= kv.CommittedLSN() && !kv.HasPendingApply()
		})

		// Start concurrent background writers hammering KVSet, KVExtend, and KVListPush.
		stopWriters := make(chan struct{})
		var (
			writersWG     sync.WaitGroup
			writeCount    atomic.Int64
			writerErrMu   sync.Mutex
			writerErrs    []error
		)
		recordErr := func(err error) {
			writerErrMu.Lock()
			writerErrs = append(writerErrs, err)
			writerErrMu.Unlock()
		}

		const numWriters = 4
		for w := range numWriters {
			writersWG.Add(1)
			go func(workerID int) {
				defer writersWG.Done()
				iter := 0
				for {
					select {
					case <-stopWriters:
						return
					default:
					}
					iter++
					vk := valKeys[(workerID*4+iter)%numValKeys]
					if iter%3 == 0 {
						// KVExtend on a live key.
						exp := baseExp + int64(iter*1000)
						if err := c.KVExtend(ctx, vk, exp); err != nil && !errors.Is(err, kvstore.ErrOverlayFull) {
							recordErr(fmt.Errorf("worker %d KVExtend #%d: %w", workerID, iter, err))
							return
						}
					} else {
						// KVSet with varied sizes (up to 8 KiB).
						payloadLen := 128 + ((workerID*997 + iter*37) % (8 << 10))
						val := bytes.Repeat([]byte{byte('a' + (workerID+iter)%26)}, payloadLen)
						if _, err := c.KVSet(ctx, kvstore.SetReq{
							Key:         vk,
							Value:       val,
							ExpiresAtMS: baseExp + int64(iter*500),
						}); err != nil && !errors.Is(err, kvstore.ErrOverlayFull) {
							recordErr(fmt.Errorf("worker %d KVSet #%d: %w", workerID, iter, err))
							return
						}
					}

					lk := listKeys[(workerID+iter)%numListKeys]
					itemID := fmt.Sprintf("w%d-it-%d", workerID, iter%12)
					if _, err := c.KVListPush(ctx, kvstore.PushReq{
						Key:         lk,
						Item:        kvstore.Item{ID: itemID, Value: fmt.Appendf(nil, "v-%d-%d", workerID, iter)},
						Overwrite:   iter%2 == 0,
						ExpiresAtMS: baseExp + int64(iter*500),
					}); err != nil && !errors.Is(err, kvstore.ErrOverlayFull) {
						recordErr(fmt.Errorf("worker %d KVListPush #%d: %w", workerID, iter, err))
						return
					}

					writeCount.Add(1)
					time.Sleep(time.Millisecond)
				}
			}(w)
		}

		// Wait until writers are actively producing load before starting shard move.
		kvClusterWaitUntil(t, 5*time.Second, "background writers active", func() bool {
			return writeCount.Load() >= 20
		})

		writesBeforeMove := writeCount.Load()
		bulkBeforeThird := tc.transports[thirdNodeID].Stats().BulkRequests

		// Step 1 of RF+1 move: PlanMoveShard emits CmdAddReplica for thirdNodeID.
		ctrl := NewController(tc.coord, tc.nodes[primaryID].ControllerConfig(ControllerConfig{
			Clock: tc.clk,
		}))
		addCmd, planned := ctrl.PlanMoveShard(tc.coord.Table(), sid, followerID, thirdNodeID)
		require.True(t, planned)
		require.Equal(t, CmdAddReplica, addCmd.Type)
		require.Equal(t, thirdNodeID, addCmd.NodeID)
		_, err := tc.coord.Propose(ctx, addCmd)
		require.NoError(t, err)

		// Wait for thirdNodeID to complete full snapshot catchup + tail sync
		// under live write load and join InSync (len(InSync) == 3).
		kvClusterWaitUntil(t, 15*time.Second, "thirdNodeID completes full catchup and joins InSync", func() bool {
			sr, exists := tc.coord.Table().Shard(sid)
			return exists && slices.Contains(sr.InSync, thirdNodeID) && len(sr.InSync) == 3
		})

		writesAfterExpand := writeCount.Load()
		require.Greater(t, writesAfterExpand, writesBeforeMove, "expected live writes to complete during catchup")
		require.Greater(t, tc.transports[thirdNodeID].Stats().BulkRequests, bulkBeforeThird,
			"expected thirdNodeID full catchup to stream snapshot over TCP bulk lane")

		// Let writers run briefly against all 3 InSync replicas, then stop cleanly.
		time.Sleep(50 * time.Millisecond)
		close(stopWriters)
		writersWG.Wait()

		writerErrMu.Lock()
		errsCopy := slices.Clone(writerErrs)
		writerErrMu.Unlock()
		require.Empty(t, errsCopy, "unexpected background writer errors: %v", errsCopy)

		// Wait until all 3 InSync replicas have committed and drained all writes to their engines.
		kvClusterWaitUntil(t, 5*time.Second, "all 3 replicas converge and drain engine apply", func() bool {
			pKV := tc.nodes[primaryID].KVShard(sid)
			if pKV == nil || pKV.CommittedLSN() == 0 {
				return false
			}
			wantLSN := pKV.CommittedLSN()
			for _, nid := range []string{primaryID, followerID, thirdNodeID} {
				kv := tc.nodes[nid].KVShard(sid)
				if kv == nil {
					return false
				}
				if kv.CommittedLSN() != wantLSN || kv.EngineAppliedLSN() != wantLSN || kv.HasPendingApply() {
					return false
				}
			}
			return true
		})

		// Compare full logical KV and list state across all 3 replicas byte-for-byte.
		primaryDump := snapshotKVEngineState(t, tc.nodes[primaryID].KVShard(sid))
		followerDump := snapshotKVEngineState(t, tc.nodes[followerID].KVShard(sid))
		thirdDump := snapshotKVEngineState(t, tc.nodes[thirdNodeID].KVShard(sid))

		require.Len(t, primaryDump.Values, numValKeys)
		require.Len(t, primaryDump.Lists, numListKeys)
		require.True(t, reflect.DeepEqual(primaryDump, followerDump), "follower state diverged from primary")
		require.True(t, reflect.DeepEqual(primaryDump, thirdDump), "caught-up third node state diverged from primary")

		// Complete the RF+1 replica move: shrink followerID out of InSync and remove replica.
		shrinkCmd, ok := ctrl.PlanMoveShard(tc.coord.Table(), sid, followerID, thirdNodeID)
		require.True(t, ok)
		require.Equal(t, CmdShrinkInSync, shrinkCmd.Type)
		curRow, _ := tc.coord.Table().Shard(sid)
		require.NoError(t, tc.nodes[primaryID].SendPrimaryShrink(ctx, primaryID, sid, followerID, curRow.Term, curRow.Epoch))

		removeCmd, ok := ctrl.PlanMoveShard(tc.coord.Table(), sid, followerID, thirdNodeID)
		require.True(t, ok)
		require.Equal(t, CmdRemoveReplica, removeCmd.Type)
		_, err = tc.coord.Propose(ctx, removeCmd)
		require.NoError(t, err)

		kvClusterWaitUntil(t, 5*time.Second, "followerID unmounts removed KV replica", func() bool {
			return tc.nodes[followerID].KVShard(sid) == nil
		})

		finalRow, ok := tc.coord.Table().Shard(sid)
		require.True(t, ok)
		require.ElementsMatch(t, []string{primaryID, thirdNodeID}, finalRow.Replicas)
		require.ElementsMatch(t, []string{primaryID, thirdNodeID}, finalRow.InSync)

		// Verify client reads & writes continue cleanly after move completion.
		postMeta, err := c.KVSet(ctx, kvstore.SetReq{
			Key:   valKeys[0],
			Value: []byte("post-move-write"),
		})
		require.NoError(t, err)
		gotMeta, gotVal, err := c.KVGet(ctx, valKeys[0])
		require.NoError(t, err)
		require.Equal(t, postMeta.Version, gotMeta.Version)
		require.Equal(t, []byte("post-move-write"), gotVal)
	})
}

// TestKVClusterSweepAndDedicatedNodePool verifies:
//  1. Primary kvSweepLoop expires keys and lists on the primary and replicates
//     the deletes to followers so both primary and follower engines physically
//     remove the expired entries.
//  2. Dedicated node pools (Run-only vs KV-only ShardKinds) place KV shards
//     strictly on KV-accepting nodes and refuse moving a KV shard onto a
//     run-only node.
func TestKVClusterSweepAndDedicatedNodePool(t *testing.T) {
	t.Run("PrimarySweepReplicatesDeletesToFollower", func(t *testing.T) {
		baseTime := time.UnixMilli(1_760_000_000_000).UTC()
		simClk := sim.NewSimClock(baseTime)

		tc := newKVTestCluster(t, kvClusterOpts{
			numNodes:                3,
			numRunShards:            1,
			numKVShards:             2,
			rf:                      2,
			useMemEngine:            true,
			clock:                   simClk,
			useMemTransport:         true,
			reportInterval:          100 * time.Millisecond,
			kvCommitPersistInterval: 40 * time.Millisecond,
			kvSweepInterval:         150 * time.Millisecond,
		})
		ctx := context.Background()
		c := tc.client
		tbl := tc.coord.Table()

		sid := tbl.KVShardIDs[0]
		sr, ok := tbl.Shard(sid)
		require.True(t, ok)
		primaryID := sr.Primary
		var followerID string
		for _, r := range sr.InSync {
			if r != primaryID {
				followerID = r
				break
			}
		}
		require.NotEmpty(t, followerID)

		valKeys := findKVKeysForShard(t, tbl, sid, kvstore.KindValue, "sweep_v", 2)
		listKeys := findKVKeysForShard(t, tbl, sid, kvstore.KindList, "sweep_l", 2)
		kExpire, kKeep := valKeys[0], valKeys[1]
		lExpire, lKeep := listKeys[0], listKeys[1]

		_, err := c.KVSet(ctx, kvstore.SetReq{
			Key:   kExpire,
			Value: []byte("soon-expired"),
			TTL:   1 * time.Second,
		})
		require.NoError(t, err)
		_, err = c.KVSet(ctx, kvstore.SetReq{
			Key:   kKeep,
			Value: []byte("still-alive"),
			TTL:   1 * time.Hour,
		})
		require.NoError(t, err)

		for i := range 3 {
			_, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:  lExpire,
				Item: kvstore.Item{ID: fmt.Sprintf("exp-%d", i), Value: fmt.Appendf(nil, "e-%d", i)},
				TTL:  1 * time.Second,
			})
			require.NoError(t, err)
		}
		for i := range 2 {
			_, err = c.KVListPush(ctx, kvstore.PushReq{
				Key:  lKeep,
				Item: kvstore.Item{ID: fmt.Sprintf("keep-%d", i), Value: fmt.Appendf(nil, "k-%d", i)},
				TTL:  1 * time.Hour,
			})
			require.NoError(t, err)
		}

		// Step 1: Advance SimClock slightly so kvCommitPersistLoop drains the
		// initial writes into BOTH primary and follower engines before expiry.
		kvClusterWaitUntil(t, 5*time.Second, "initial writes drained into primary and follower engines", func() bool {
			simClk.Advance(25 * time.Millisecond)
			pKV := tc.nodes[primaryID].KVShard(sid)
			fKV := tc.nodes[followerID].KVShard(sid)
			if pKV == nil || fKV == nil {
				return false
			}
			want := pKV.CommittedLSN()
			return want > 0 &&
				pKV.EngineAppliedLSN() == want && !pKV.HasPendingApply() &&
				fKV.CommittedLSN() == want && fKV.EngineAppliedLSN() == want && !fKV.HasPendingApply()
		})

		pDumpBefore := snapshotKVEngineState(t, tc.nodes[primaryID].KVShard(sid))
		fDumpBefore := snapshotKVEngineState(t, tc.nodes[followerID].KVShard(sid))
		require.Contains(t, pDumpBefore.Values, kExpire)
		require.Contains(t, fDumpBefore.Values, kExpire)
		require.Contains(t, pDumpBefore.Lists, lExpire)
		require.Contains(t, fDumpBefore.Lists, lExpire)
		lsnBeforeSweep := tc.nodes[primaryID].KVShard(sid).CommittedLSN()

		// Step 2: Advance SimClock past the 1s TTL while keeping leases renewed.
		// Primary kvSweepLoop stages deletes for kExpire and lExpire, replicates
		// them to followerID, and kvCommitPersistLoop drains them into both engines.
		kvClusterWaitUntil(t, 5*time.Second, "primary sweep expires entries and replicates deletes to follower", func() bool {
			simClk.Advance(100 * time.Millisecond)
			for _, id := range tc.nodeOrder {
				_, _ = tc.nodes[id].SendReport(ctx)
			}
			pKV := tc.nodes[primaryID].KVShard(sid)
			fKV := tc.nodes[followerID].KVShard(sid)
			if pKV == nil || fKV == nil {
				return false
			}
			if pKV.CommittedLSN() <= lsnBeforeSweep {
				return false
			}
			want := pKV.CommittedLSN()
			if pKV.EngineAppliedLSN() != want || pKV.HasPendingApply() {
				return false
			}
			if fKV.CommittedLSN() != want || fKV.EngineAppliedLSN() != want || fKV.HasPendingApply() {
				return false
			}
			pDump := snapshotKVEngineState(t, pKV)
			fDump := snapshotKVEngineState(t, fKV)
			_, pHasVal := pDump.Values[kExpire]
			_, fHasVal := fDump.Values[kExpire]
			_, pHasList := pDump.Lists[lExpire]
			_, fHasList := fDump.Lists[lExpire]
			return !pHasVal && !fHasVal && !pHasList && !fHasList
		})

		// Verify physical engine state on both primary and follower matches:
		// expired value and list are gone; unexpired value and list remain intact.
		pDumpAfter := snapshotKVEngineState(t, tc.nodes[primaryID].KVShard(sid))
		fDumpAfter := snapshotKVEngineState(t, tc.nodes[followerID].KVShard(sid))
		require.True(t, reflect.DeepEqual(pDumpAfter, fDumpAfter), "post-sweep follower state diverged from primary")
		require.NotContains(t, pDumpAfter.Values, kExpire)
		require.NotContains(t, pDumpAfter.Lists, lExpire)
		require.Contains(t, pDumpAfter.Values, kKeep)
		require.Contains(t, pDumpAfter.Lists, lKeep)
		require.Len(t, pDumpAfter.Lists[lKeep].Items, 2)

		// Also verify via Client RPCs.
		_, _, err = c.KVGet(ctx, kExpire)
		require.ErrorIs(t, err, kvstore.ErrNotFound)
		expStat, err := c.KVListStat(ctx, lExpire)
		require.NoError(t, err)
		require.Equal(t, kvstore.ListStat{}, expStat)

		_, keepVal, err := c.KVGet(ctx, kKeep)
		require.NoError(t, err)
		require.Equal(t, []byte("still-alive"), keepVal)
		keepStat, err := c.KVListStat(ctx, lKeep)
		require.NoError(t, err)
		require.Equal(t, uint32(2), keepStat.Count)
	})

	t.Run("DedicatedNodePoolsPlacementAndMoveGuard", func(t *testing.T) {
		runOnly := NewShardKindSet(ShardKindRun)
		kvOnly := NewShardKindSet(ShardKindKV)

		runNodeIDs := []string{"r1", "r2", "r3"}
		kvNodeIDs := []string{"k1", "k2", "k3"}

		tc := newKVTestCluster(t, kvClusterOpts{
			nodeIDs:        append(slices.Clone(runNodeIDs), kvNodeIDs...),
			nodeAZs:        []string{"az-a", "az-b", "az-c", "az-a", "az-b", "az-c"},
			nodeShardKinds: []ShardKindSet{runOnly, runOnly, runOnly, kvOnly, kvOnly, kvOnly},
			numRunShards:   3,
			numKVShards:    4,
			rf:             2,
			useMemEngine:   true,
		})
		ctx := context.Background()
		c := tc.client
		tbl := tc.coord.Table()
		require.NoError(t, tbl.ValidateInvariants())

		// Every run shard must live exclusively on run nodes; every KV shard
		// must live exclusively on KV nodes.
		for _, sid := range tbl.RunShardIDs {
			sr, ok := tbl.Shard(sid)
			require.True(t, ok)
			for _, nid := range sr.Replicas {
				require.Contains(t, runNodeIDs, nid, "run shard %d placed on non-run node %s", sid, nid)
				require.NotNil(t, tc.nodes[nid].Engine(sid))
			}
			for _, knid := range kvNodeIDs {
				require.Nil(t, tc.nodes[knid].Engine(sid))
			}
		}
		for _, sid := range tbl.KVShardIDs {
			sr, ok := tbl.Shard(sid)
			require.True(t, ok)
			for _, nid := range sr.Replicas {
				require.Contains(t, kvNodeIDs, nid, "kv shard %d placed on non-kv node %s", sid, nid)
				require.NotNil(t, tc.nodes[nid].KVShard(sid))
			}
			for _, rnid := range runNodeIDs {
				require.Nil(t, tc.nodes[rnid].KVShard(sid))
			}
		}

		// Live client KV operations succeed across all 4 KV shards.
		valKeys := findKVKeysPerShard(t, tbl, kvstore.KindValue, "pool_v")
		for _, sid := range tbl.KVShardIDs {
			k := valKeys[sid]
			_, err := c.KVSet(ctx, kvstore.SetReq{
				Key:   k,
				Value: fmt.Appendf(nil, "pool-val-%d", sid),
			})
			require.NoError(t, err)
			_, val, err := c.KVGet(ctx, k)
			require.NoError(t, err)
			require.Equal(t, fmt.Appendf(nil, "pool-val-%d", sid), val)
		}

		// Moving a KV shard onto ANY run-only node must be refused by Controller,
		// Coordinator (CmdAddReplica), and Client.MoveShard.
		targetKVShard := tbl.KVShardIDs[0]
		targetRow, ok := tbl.Shard(targetKVShard)
		require.True(t, ok)
		fromKVNode := targetRow.Replicas[1]
		if fromKVNode == targetRow.Primary {
			fromKVNode = targetRow.Replicas[0]
		}

		ctrl := NewController(tc.coord, tc.nodes[targetRow.Primary].ControllerConfig(ControllerConfig{
			Clock: tc.clk,
		}))
		for _, rnid := range runNodeIDs {
			_, planned := ctrl.PlanMoveShard(tc.coord.Table(), targetKVShard, fromKVNode, rnid)
			require.False(t, planned, "PlanMoveShard must refuse moving KV shard %d onto run-only node %s", targetKVShard, rnid)

			_, err := tc.coord.Propose(ctx, Command{
				Type:          CmdAddReplica,
				ShardID:       targetKVShard,
				ExpectedEpoch: targetRow.Epoch,
				NodeID:        rnid,
			})
			require.ErrorIs(t, err, ErrInvalidCommand, "CmdAddReplica must refuse KV shard on run-only node %s", rnid)

			err = c.MoveShard(ctx, targetKVShard, fromKVNode, rnid)
			require.ErrorIs(t, err, ErrInvalidCommand, "Client.MoveShard must refuse KV shard on run-only node %s", rnid)
		}

		// Moving the KV shard onto the 3rd KV-only node succeeds and preserves data.
		var thirdKVNode string
		for _, knid := range kvNodeIDs {
			if !slices.Contains(targetRow.Replicas, knid) {
				thirdKVNode = knid
				break
			}
		}
		require.NotEmpty(t, thirdKVNode)

		moveCtx, moveCancel := context.WithTimeout(ctx, 10*time.Second)
		defer moveCancel()
		require.NoError(t, c.MoveShard(moveCtx, targetKVShard, fromKVNode, thirdKVNode))

		afterMoveTbl := tc.coord.Table()
		require.NoError(t, afterMoveTbl.ValidateInvariants())
		afterRow, ok := afterMoveTbl.Shard(targetKVShard)
		require.True(t, ok)
		for _, nid := range afterRow.Replicas {
			require.Contains(t, kvNodeIDs, nid)
		}
		require.Contains(t, afterRow.InSync, thirdKVNode)
		require.NotContains(t, afterRow.Replicas, fromKVNode)

		// Data written before the move remains readable on the KV pool.
		_, val, err := c.KVGet(ctx, valKeys[targetKVShard])
		require.NoError(t, err)
		require.Equal(t, fmt.Appendf(nil, "pool-val-%d", targetKVShard), val)
	})
}
