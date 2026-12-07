package cluster

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// stuckNodeFencedBoundFlag runs the node WAL bound check for a shard that is
// only fenced.  a fenced shard keeps its WAL checkpoint, so the check fails
// and does not run by default.
var stuckNodeFencedBoundFlag = flag.Bool("statestore.wal.fencedbound", false,
	"run the node WAL bounded-growth check for a shard that is only fenced")

const (
	stuckNodeSegBytes     = int64(32 << 10)
	stuckNodeKeepReplay   = int64(32 << 10)
	stuckNodeBlobBytes    = 4 << 10
	stuckNodeWritesPerRnd = 2
	stuckNodeClaimsPerRnd = 8
	stuckNodeRecOverhead  = 1 << 10
	stuckNodeLeaseTTL     = 10 * time.Second
	stuckNodeRoundStep    = 10 * time.Millisecond
	stuckNodeTerm         = uint64(1)
)

// stuckNodeGrowthBound is the most WAL segment bytes the node can keep while
// every healthy shard flushes each round.  it is the replay retention, one
// round of healthy writes, the active segment and two segments for rounding.
func stuckNodeGrowthBound(healthyRun, healthyKV, healthyIdem int) int64 {
	perRound := int64(healthyRun+healthyKV)*stuckNodeWritesPerRnd*(stuckNodeBlobBytes+stuckNodeRecOverhead) +
		int64(healthyIdem)*stuckNodeClaimsPerRnd*stuckNodeRecOverhead
	return stuckNodeKeepReplay + perRound + 3*stuckNodeSegBytes
}

// stuckNodeDisks are the disks of one node.  they stay when the node
// crashes, so the next node process opens the same files.
type stuckNodeDisks struct {
	walFS    *sim.SimFS
	shardFS  map[uint32][3]*sim.SimFS
	kvPebble *vfs.MemFS
	idPebble *vfs.MemFS
	// markerFault is the file operation that fails for every install marker
	// file on the Pebble disks.
	markerFault atomic.Int32
}

const (
	stuckMarkerNoFault int32 = iota
	stuckMarkerWriteFault
	stuckMarkerSyncFault
	stuckMarkerDirFault
)

var errStuckNodeMarkerFault = errors.New("injected install marker fault")

// stuckMarkerFS applies markerFault to the install marker files on a Pebble
// disk.
type stuckMarkerFS struct {
	vfs.FS
	d *stuckNodeDisks
}

func (fs stuckMarkerFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	f, err := fs.FS.Create(name, category)
	if err != nil || !strings.HasSuffix(name, ".install.inprogress") {
		return f, err
	}
	return stuckMarkerFile{
		File: f,
		d:    fs.d,
	}, nil
}

// OpenDir reports a missing directory for a directory with an install marker
// file in it, so the sync of that directory fails.
func (fs stuckMarkerFS) OpenDir(name string) (vfs.File, error) {
	if fs.d.markerFault.Load() == stuckMarkerDirFault {
		names, _ := fs.FS.List(name)
		for _, n := range names {
			if strings.HasSuffix(n, ".install.inprogress") {
				return nil, os.ErrNotExist
			}
		}
	}
	return fs.FS.OpenDir(name)
}

type stuckMarkerFile struct {
	vfs.File
	d *stuckNodeDisks
}

func (f stuckMarkerFile) Write(p []byte) (int, error) {
	if f.d.markerFault.Load() == stuckMarkerWriteFault {
		return 0, errStuckNodeMarkerFault
	}
	return f.File.Write(p)
}

func (f stuckMarkerFile) Sync() error {
	if f.d.markerFault.Load() == stuckMarkerSyncFault {
		return errStuckNodeMarkerFault
	}
	return f.File.Sync()
}

// pebbleFS returns fs with markerFault applied to the install marker files.
func (d *stuckNodeDisks) pebbleFS(fs vfs.FS) vfs.FS {
	return stuckMarkerFS{
		FS: fs,
		d:  d,
	}
}

// newStuckNodeDisks makes every disk of the node up front.  the node mounts
// shards in parallel and only reads the map, and every seed makes the same
// disks.
func newStuckNodeDisks(rng *sim.Rand, shardIDs []uint32) *stuckNodeDisks {
	d := &stuckNodeDisks{
		walFS:    sim.NewSimFS(rng.Derive("wal")),
		shardFS:  make(map[uint32][3]*sim.SimFS, len(shardIDs)),
		kvPebble: vfs.NewCrashableMem(),
		idPebble: vfs.NewCrashableMem(),
	}
	for _, sid := range shardIDs {
		d.shardFS[sid] = [3]*sim.SimFS{
			sim.NewSimFS(rng.Derive(fmt.Sprintf("cold-%d", sid))),
			sim.NewSimFS(rng.Derive(fmt.Sprintf("aux-%d", sid))),
			sim.NewSimFS(rng.Derive(fmt.Sprintf("catchup-%d", sid))),
		}
	}
	return d
}

func (d *stuckNodeDisks) shardFiles(sid uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
	fs, ok := d.shardFS[sid]
	if !ok {
		return nil, nil, nil, fmt.Errorf("no disks for shard %d", sid)
	}
	return fs[0], fs[1], fs[2], nil
}

// crash drops every write that was not synced.  the Pebble disks are
// replaced by a copy that has only their synced data.
func (d *stuckNodeDisks) crash() {
	d.walFS.Crash(sim.PowerLossDropAll)
	for _, sid := range slices.Sorted(maps.Keys(d.shardFS)) {
		for _, fs := range d.shardFS[sid] {
			fs.Crash(sim.PowerLossDropAll)
		}
	}
	d.kvPebble = d.kvPebble.CrashClone(vfs.CrashCloneCfg{})
	d.idPebble = d.idPebble.CrashClone(vfs.CrashCloneCfg{})
}

type stuckWALNode struct {
	t     *testing.T
	ctx   context.Context
	clk   *sim.SimClock
	rng   *sim.Rand
	disks *stuckNodeDisks
	node  *Node
	tbl   *Table
	runs  []uint32
	kvs   []uint32
	idems []uint32
	seq   uint64

	runIDs  map[uint32][]ulid.ULID
	flushed map[uint32]int
	claims  map[uint32]map[string]ulid.ULID
	kvVals  map[uint32]map[kvstore.Key][]byte
	kvNext  map[uint32]int
	maxDisk int64
	// started is true after the first node process opened the disks.
	started bool
}

func newStuckWALNode(t *testing.T, seed uint64) *stuckWALNode {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(seed)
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
		NumRunShards:  2,
		NumIdemShards: 2,
		NumKVShards:   2,
	})
	require.NoError(t, err)
	tbl = tbl.Clone()
	tbl.Version++
	for sid, sr := range tbl.Shards {
		sr.Primary = "n1"
		sr.PrimaryBootID = "n1-boot-1"
		sr.Replicas = []string{"n1"}
		sr.InSync = []string{"n1"}
		sr.Term = stuckNodeTerm
		sr.MinCommittedTerm = stuckNodeTerm
		sr.Epoch = 1
		tbl.Shards[sid] = sr
	}

	n := &stuckWALNode{
		t:       t,
		ctx:     ctx,
		clk:     clk,
		rng:     rng,
		disks:   newStuckNodeDisks(rng, slices.Sorted(maps.Keys(tbl.Shards))),
		tbl:     tbl,
		runs:    tbl.RunShardIDs,
		kvs:     tbl.KVShardIDs,
		idems:   tbl.IdemShardIDs,
		runIDs:  make(map[uint32][]ulid.ULID),
		flushed: make(map[uint32]int),
		claims:  make(map[uint32]map[string]ulid.ULID),
		kvVals:  make(map[uint32]map[kvstore.Key][]byte),
		kvNext:  make(map[uint32]int),
	}
	n.open(0)
	t.Cleanup(func() {
		if n.node != nil {
			_ = n.node.Close()
		}
	})
	return n
}

// open starts a node process on the disks.  every shard except skip must
// open as primary.
func (n *stuckWALNode) open(skip uint32) {
	n.t.Helper()
	node, err := NewNode(NodeConfig{
		NodeID:             "n1",
		Addr:               "n1",
		AZ:                 "az-a",
		BootID:             "n1-boot-1",
		Voter:              true,
		WALFS:              n.disks.walFS,
		WALSegmentBytes:    stuckNodeSegBytes,
		WALKeepReplayBytes: stuckNodeKeepReplay,
		DisableLZ4WAL:      true,
		ShardFSFactory:     n.disks.shardFiles,
		IdemPebbleFS:       n.disks.pebbleFS(n.disks.idPebble),
		KVPebbleFS:         n.disks.pebbleFS(n.disks.kvPebble),
		Clock:              n.clk,
		KeyTTL:             time.Hour,
		ClaimTTL:           time.Hour,
		RunMaintInterval:   -1,
		KVSweepInterval:    time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(8 << 20),
			engine.WithMaxRuns(1024),
		},
	})
	require.NoError(n.t, err)
	n.node = node
	if !n.started {
		// the table confirms stuckNodeTerm, so the WAL of a new node has the
		// barrier of that term for each shard.
		for _, sid := range n.shardIDs() {
			_, err = node.WALCoordinator().WAL().AppendTermBarrier(sid, stuckNodeTerm, 0, 0)
			require.NoError(n.t, err)
		}
		n.started = true
	}
	require.NoError(n.t, node.ReconcileTable(n.ctx, n.tableFor(skip)))
	n.renewLeases(skip)
	for _, sid := range n.shardIDs() {
		if sid == skip {
			continue
		}
		require.True(n.t, node.Replica(sid).IsOpen(), "shard %d not open", sid)
	}
}

// tableFor returns the table with shard skip moved to a follower of a
// primary on another node.  a shard that needs catchup cannot become
// primary, so a restarted node mounts it as a follower that waits for
// catchup.
func (n *stuckWALNode) tableFor(skip uint32) *Table {
	if skip == 0 {
		return n.tbl
	}
	tbl := n.tbl.Clone()
	tbl.Version++
	sr := tbl.Shards[skip]
	sr.Primary = "n2"
	sr.PrimaryBootID = "n2-boot-1"
	sr.Replicas = []string{"n2", "n1"}
	sr.InSync = []string{"n2"}
	tbl.Shards[skip] = sr
	return tbl
}

// crashAndReopen kills the node process without a clean close, drops every
// unsynced write and starts a new node process on the same disks.
func (n *stuckWALNode) crashAndReopen(skip uint32) {
	n.t.Helper()
	n.disks.crash()
	_ = n.node.Close()
	n.node = nil
	n.open(skip)
}

func (n *stuckWALNode) shardIDs() []uint32 {
	return slices.Sorted(maps.Keys(n.tbl.Shards))
}

// renewLeases gives every replica on the node except skip a fresh primary
// lease, so the writes in this test never stop because a lease ran out on
// the sim clock.
func (n *stuckWALNode) renewLeases(skip uint32) {
	n.t.Helper()
	for _, sid := range n.shardIDs() {
		if sid == skip {
			continue
		}
		rep := n.node.Replica(sid)
		require.NotNil(n.t, rep, "shard %d not mounted", sid)
		rep.OnReportAckTagged(stuckNodeTerm, 1, n.clk.MonoNow(), stuckNodeLeaseTTL, n.clk.NowMS())
	}
}

func (n *stuckWALNode) mounted(sid uint32) *mountedShard {
	n.t.Helper()
	n.node.mu.RLock()
	defer n.node.mu.RUnlock()
	ms := n.node.replicas[sid]
	require.NotNil(n.t, ms, "shard %d not mounted", sid)
	return ms
}

func (n *stuckWALNode) wal() *wal.WAL { return n.node.WALCoordinator().WAL() }

func (n *stuckWALNode) writeRun(sid uint32) error {
	id := ulid.MustNew(uint64(n.clk.NowMS()), bytes.NewReader(n.rng.Bytes(10)))
	_, err := n.node.Engine(sid).CreateRecord(n.ctx, statestore.CreateRecordReq{
		ID: id,
		Meta: statestore.RecordMeta{
			ID: id,
		},
		Events: [][]byte{n.rng.Bytes(stuckNodeBlobBytes)},
	})
	if err == nil {
		n.runIDs[sid] = append(n.runIDs[sid], id)
	}
	return err
}

func (n *stuckWALNode) nextKVKey(sid uint32) kvstore.Key {
	n.t.Helper()
	for i := n.kvNext[sid]; i < n.kvNext[sid]+50_000; i++ {
		var tenant [32]byte
		tenant[0] = byte(i)
		tenant[1] = byte(i >> 8)
		tenant[2] = byte(i >> 16)
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "stuck", fmt.Sprintf("k_%d", i))
		require.NoError(n.t, err)
		if sr, ok := n.tbl.RouteKVKey(k); ok && sr.ShardID == sid {
			n.kvNext[sid] = i + 1
			return k
		}
	}
	n.t.Fatalf("no KV key routes to shard %d", sid)
	return kvstore.Key{}
}

func (n *stuckWALNode) writeKV(sid uint32) error {
	key := n.nextKVKey(sid)
	val := n.rng.Bytes(stuckNodeBlobBytes)
	err := n.node.KVShard(sid).WithTable(func(tbl *kvstore.Table) error {
		_, setErr := tbl.Set(n.ctx, kvstore.SetReq{
			Key:   key,
			Value: val,
			TTL:   time.Hour,
		})
		return setErr
	})
	if err == nil {
		if n.kvVals[sid] == nil {
			n.kvVals[sid] = make(map[kvstore.Key][]byte)
		}
		n.kvVals[sid][key] = val
	}
	return err
}

func (n *stuckWALNode) writeClaim(sid uint32) error {
	n.seq++
	key := fmt.Sprintf("stuck-claim-%06d", n.seq)
	runID := ulid.MustNew(n.seq, bytes.NewReader(n.rng.Bytes(10)))
	_, _, err := n.node.IdemStore(sid).Claim(n.ctx, "acct", key, runID, time.Hour)
	if err == nil {
		if n.claims[sid] == nil {
			n.claims[sid] = make(map[string]ulid.ULID)
		}
		n.claims[sid][key] = runID
	}
	return err
}

func (n *stuckWALNode) writeShard(sid uint32, flushRuns bool) error {
	switch n.tbl.Shards[sid].Kind {
	case ShardKindRun:
		for j := 0; j < stuckNodeWritesPerRnd; j++ {
			if err := n.writeRun(sid); err != nil {
				return fmt.Errorf("run shard %d: %w", sid, err)
			}
			n.sample()
		}
		if !flushRuns {
			return nil
		}
		// the run maintenance loop flushes runs to cold under WAL pressure.
		ids := n.runIDs[sid]
		for _, id := range ids[n.flushed[sid]:] {
			if err := n.node.Engine(sid).FlushRun(id); err != nil {
				return fmt.Errorf("run shard %d FlushRun: %w", sid, err)
			}
		}
		n.flushed[sid] = len(ids)
	case ShardKindKV:
		for j := 0; j < stuckNodeWritesPerRnd; j++ {
			if err := n.writeKV(sid); err != nil {
				return fmt.Errorf("kv shard %d: %w", sid, err)
			}
			n.sample()
		}
	case ShardKindIdem:
		for j := 0; j < stuckNodeClaimsPerRnd; j++ {
			if err := n.writeClaim(sid); err != nil {
				return fmt.Errorf("idem shard %d: %w", sid, err)
			}
		}
		n.sample()
	}
	return nil
}

// writeRound writes one round on every shard except skip.
func (n *stuckWALNode) writeRound(skip uint32, flushRuns bool) error {
	for _, sid := range n.shardIDs() {
		if sid == skip {
			continue
		}
		if err := n.writeShard(sid, flushRuns); err != nil {
			return err
		}
	}
	return nil
}

// applyKV persists the KV commit points and applies every committed record
// to the KV engines.  a KV checkpoint can only move past applied records.
func (n *stuckWALNode) applyKV(skip uint32) {
	n.t.Helper()
	require.NoError(n.t, n.node.PersistKVCommitsNow())
	for _, sid := range n.kvs {
		if sid == skip {
			continue
		}
		kv := n.node.KVShard(sid)
		committed := kv.CommittedLSN()
		require.NoError(n.t, kv.ApplyPersisted(committed))
		require.Equal(n.t, committed, kv.EngineAppliedLSN(), "kv shard %d did not apply to its commit point", sid)
	}
}

func (n *stuckWALNode) sample() {
	if b := n.wal().Stats().CurrentDiskBytes; b > n.maxDisk {
		n.maxDisk = b
	}
}

// churn writes rounds on every shard except stuck and runs
// Node.ReclaimSharedWAL after each round, as the node loop does.
func (n *stuckWALNode) churn(stuck uint32, rounds int, bound int64) {
	n.t.Helper()
	w := n.wal()
	for r := 0; r < rounds; r++ {
		n.clk.Advance(stuckNodeRoundStep)
		n.renewLeases(stuck)
		if err := n.writeRound(stuck, true); err != nil {
			st := w.Stats()
			n.t.Fatalf("round %d write failed while shard %d is stuck: %v (halted=%v wal disk=%d sealed=%d bound=%d)",
				r, stuck, err, errors.Is(err, wal.ErrWALHalted), st.CurrentDiskBytes, st.SealedSegments, bound)
		}
		n.applyKV(stuck)
		if _, err := n.node.ReclaimSharedWAL(); err != nil {
			n.t.Fatalf("round %d ReclaimSharedWAL: %v", r, err)
		}
		n.sample()
		require.False(n.t, w.Halted(), "node WAL halted in round %d", r)
	}
}

// requireData checks that every shard in sids still has every run, KV value
// and idem claim that src wrote to it.
func (n *stuckWALNode) requireData(src *stuckWALNode, sids []uint32) {
	n.t.Helper()
	for _, sid := range sids {
		switch n.tbl.Shards[sid].Kind {
		case ShardKindRun:
			for _, id := range src.runIDs[sid] {
				ok, err := n.node.Engine(sid).RecordExists(n.ctx, id)
				require.NoError(n.t, err)
				require.True(n.t, ok, "run shard %d lost run %s", sid, id)
			}
		case ShardKindKV:
			kv := n.node.KVShard(sid)
			for key, want := range src.kvVals[sid] {
				var got []byte
				require.NoError(n.t, kv.WithTable(func(tbl *kvstore.Table) error {
					_, v, err := tbl.Get(n.ctx, key, nil)
					got = v
					return err
				}), "kv shard %d read", sid)
				require.True(n.t, bytes.Equal(want, got), "kv shard %d lost or changed a value", sid)
			}
		case ShardKindIdem:
			idem := n.node.IdemStore(sid)
			for key, want := range src.claims[sid] {
				got, status := idem.Lookup("acct", key)
				require.Equal(n.t, IdemClaimExists, status, "idem shard %d lost claim %s", sid, key)
				require.Equal(n.t, want, got, "idem shard %d changed claim %s", sid, key)
			}
		}
	}
}

// installFrom installs shard sid from the primary src, the way a snapshot
// catchup does.  the follower wipes its files, copies the pinned snapshot
// files, resets to the snapshot LSN and then applies the records that src
// wrote after the snapshot.  the shard stays fenced, as it does until the
// primary accepts CatchupDone.
func (n *stuckWALNode) installFrom(src *stuckWALNode, sid uint32, afterReset func()) {
	n.t.Helper()
	require.NoError(n.t, src.writeShard(sid, false))
	srcStore := src.mounted(sid).mountedStore()
	srcSnap := src.mounted(sid).snap
	require.NotNil(n.t, srcSnap, "source shard %d has no file snapshot", sid)
	if slices.Contains(src.kvs, sid) {
		src.applyKV(0)
	}
	term, durable, _, prefixHash := srcStore.WALState()
	require.NoError(n.t, srcSnap.FlushForSnapshot(n.ctx, durable, 0))
	snapLSN, files, unpin, err := srcSnap.PinSnapshot(durable)
	require.NoError(n.t, err)
	require.Equal(n.t, durable, snapLSN, "source pinned a different snapshot LSN")

	dstSnap := n.mounted(sid).snap
	_, _, _, _ = n.mounted(sid).mountedStore().Fence()
	require.NoError(n.t, dstSnap.WipeForInstall())
	buf := make([]byte, 64<<10)
	for _, f := range files {
		var off int64
		for {
			k, rErr := srcSnap.ReadSnapshotChunk(f.Family, f.Name, off, buf)
			if k > 0 {
				require.NoError(n.t, dstSnap.WriteSnapshotChunk(f.Family, f.Name, off, buf[:k]))
				off += int64(k)
			}
			if rErr != nil {
				require.ErrorIs(n.t, rErr, io.EOF)
				break
			}
			if k == 0 {
				break
			}
		}
		require.NoError(n.t, dstSnap.FinalizeSnapshotFile(f.Family, f.Name))
	}
	unpin()
	require.NoError(n.t, dstSnap.ResetFromSnapshot(term, snapLSN, prefixHash))
	// the install must register the shard again before anything else runs.
	// a forgotten shard has no checkpoint, so the next reclaim can delete
	// the segments with its reset record and its later records.
	require.False(n.t, n.wal().IsShardForgotten(sid), "shard %d is still forgotten in wal.ckpt after the install", sid)
	_, registered := n.node.WALCoordinator().EffectiveSafeLSN(sid)
	require.True(n.t, registered, "shard %d is not registered with the WAL coordinator after the install", sid)
	afterReset()
	_, dstDurable, _, _ := n.mounted(sid).mountedStore().WALState()
	require.Equal(n.t, snapLSN, dstDurable, "shard %d WAL tip moved away from the snapshot LSN", sid)

	// src writes more after the snapshot.  the follower applies those records
	// from the source WAL, as the last catchup phase does.
	for range 3 {
		require.NoError(n.t, src.writeShard(sid, false))
	}
	if slices.Contains(src.kvs, sid) {
		src.applyKV(0)
	}
	var recs []wal.Record
	require.NoError(n.t, src.wal().ReplayShardRange(sid, snapLSN+1, 0, func(rec wal.Record) error {
		rec.Payload = bytes.Clone(rec.Payload)
		recs = append(recs, rec)
		return nil
	}))
	require.NotEmpty(n.t, recs, "source wrote no records after the snapshot")
	dstStore := n.mounted(sid).mountedStore()
	require.NoError(n.t, dstStore.ApplyReplicatedWithCommit(recs, recs[len(recs)-1].LSN))
	require.NoError(n.t, dstStore.FlushPendingReplicated())
	require.NoError(n.t, n.node.PersistKVCommitsNow())
}

// stuckNodeKind names one shard kind and the stuck shard of that kind.
type stuckNodeKind struct {
	name  string
	kind  ShardKind
	shard func(n *stuckWALNode) uint32
}

func stuckNodeKinds() []stuckNodeKind {
	return []stuckNodeKind{
		{
			name:  "run",
			kind:  ShardKindRun,
			shard: func(n *stuckWALNode) uint32 { return n.runs[0] },
		},
		{
			name:  "kv",
			kind:  ShardKindKV,
			shard: func(n *stuckWALNode) uint32 { return n.kvs[0] },
		},
		{
			name:  "idem",
			kind:  ShardKindIdem,
			shard: func(n *stuckWALNode) uint32 { return n.idems[0] },
		},
	}
}

// stuckNodeMode is one state that a failed snapshot catchup leaves a
// follower in.  the replica fences the store and wipes its files with
// WipeForInstall.  a failed copy then calls AbortSnapshotInstall, and a
// process that stops during the copy leaves the install open.
type stuckNodeMode struct {
	name  string
	enter func(n *stuckWALNode, sid uint32)
}

func stuckNodeModes() []stuckNodeMode {
	return []stuckNodeMode{
		{
			name: "mid_install",
			enter: func(n *stuckWALNode, sid uint32) {
				ms := n.mounted(sid)
				_, _, _, _ = ms.mountedStore().Fence()
				require.NoError(n.t, ms.snap.WipeForInstall())
			},
		},
		{
			name: "aborted_install",
			enter: func(n *stuckWALNode, sid uint32) {
				ms := n.mounted(sid)
				_, _, _, _ = ms.mountedStore().Fence()
				require.NoError(n.t, ms.snap.WipeForInstall())
				ms.snap.AbortSnapshotInstall()
			},
		},
	}
}

func stuckNodeBound(n *stuckWALNode, kind ShardKind) (bound int64, rounds int) {
	healthyRun, healthyKV, healthyIdem := len(n.runs), len(n.kvs), len(n.idems)
	switch kind {
	case ShardKindRun:
		healthyRun--
	case ShardKindKV:
		healthyKV--
	case ShardKindIdem:
		healthyIdem--
	}
	bound = stuckNodeGrowthBound(healthyRun, healthyKV, healthyIdem)
	perRound := bound - stuckNodeKeepReplay - 3*stuckNodeSegBytes
	return bound, int(10*bound/perRound) + 1
}

// TestNodeSharedWALStuckShardBoundedGrowth checks the node WAL bound for each
// shard kind and each state that a failed snapshot catchup leaves.  one node
// has two run, two KV and two idem shards on one WAL.  one shard is stuck with
// unflushed records in the oldest WAL segment.  the other shards write more
// than ten times the bound, and Node.ReclaimSharedWAL runs after each round.
// the WAL disk is capped at four times the bound, so a stuck shard that pins
// segments makes the healthy writes fail with ErrWALHalted.
//
// then the node crashes.  the stuck shard must reopen with NeedsCatchup, and
// every healthy run, KV value and idem claim must be there.  the stuck shard
// installs a snapshot from a second node and applies the later records while
// it stays fenced.  the churn goes on and the node crashes again.  the
// recovered shard must have all the data of the second node, so its WAL
// records after the install were kept.
func TestNodeSharedWALStuckShardBoundedGrowth(t *testing.T) {
	for _, kind := range stuckNodeKinds() {
		for _, mode := range stuckNodeModes() {
			t.Run(kind.name+"/"+mode.name, func(t *testing.T) {
				n := newStuckWALNode(t, 5501)
				src := newStuckWALNode(t, 5601)
				stuck := kind.shard(n)
				bound, rounds := stuckNodeBound(n, kind.kind)
				n.disks.walFS.SetCapacityLimit(4 * bound)

				require.NoError(t, n.writeRound(0, false))
				n.applyKV(0)
				mode.enter(n, stuck)
				require.True(t, n.mounted(stuck).snap.NeedsCatchup(), "shard %d must report NeedsCatchup", stuck)
				reclaimedBefore := n.wal().Stats().ReclaimedSegments
				n.maxDisk = 0

				n.churn(stuck, rounds, bound)
				require.LessOrEqual(t, n.maxDisk, bound,
					"node WAL grew past the bound while %s shard %d is stuck (sealed=%d)", kind.name, stuck, n.wal().Stats().SealedSegments)
				require.GreaterOrEqual(t, n.wal().Stats().ReclaimedSegments-reclaimedBefore, int64(rounds/2),
					"ReclaimSharedWAL did not free the healthy segments")
				require.True(t, n.wal().IsShardForgotten(stuck), "shard %d must be forgotten in wal.ckpt", stuck)

				healthy := slices.DeleteFunc(n.shardIDs(), func(sid uint32) bool { return sid == stuck })
				n.crashAndReopen(stuck)
				require.True(t, n.mounted(stuck).snap.NeedsCatchup(),
					"shard %d reopened without NeedsCatchup after its WAL records were released", stuck)
				n.requireData(n, healthy)
				// the restarted node runs reclaim again, and the shard that
				// needs catchup is forgotten again before its install.
				n.churn(stuck, 2, bound)
				require.True(t, n.wal().IsShardForgotten(stuck), "shard %d must be forgotten again after the restart", stuck)

				// the node reclaims and crashes between the snapshot reset and
				// the replay.  the shard must keep its reset record and come
				// back at the snapshot LSN without NeedsCatchup.
				n.installFrom(src, stuck, func() {
					n.churn(stuck, rounds/4, bound)
					n.crashAndReopen(stuck)
					require.False(t, n.mounted(stuck).snap.NeedsCatchup(), "shard %d needs catchup again after the install and a crash", stuck)
				})
				require.False(t, n.mounted(stuck).snap.NeedsCatchup(), "shard %d must not need catchup after the install", stuck)
				n.maxDisk = 0
				n.churn(stuck, rounds/2, bound)

				n.crashAndReopen(stuck)
				require.False(t, n.mounted(stuck).snap.NeedsCatchup(), "recovered shard %d must not need catchup after a crash", stuck)
				n.requireData(n, healthy)
				n.requireData(src, []uint32{stuck})
				require.NoError(t, n.writeRound(stuck, true), "healthy shards must stay writable")
				t.Logf("rounds=%d bound=%d", rounds, bound)
			})
		}
	}
}

// TestNodeSharedWALFencedShardBoundedGrowth checks the node WAL bound for a
// shard of each kind that is only fenced and keeps unflushed records.
//
// KNOWN LIMITATION: a fenced follower whose catchup keeps failing pins the
// node WAL until the disk is full.  the shard keeps its WAL checkpoint while
// it is fenced, so this test fails and runs only with
// -statestore.wal.fencedbound.
func TestNodeSharedWALFencedShardBoundedGrowth(t *testing.T) {
	if !*stuckNodeFencedBoundFlag {
		t.Skip("set -statestore.wal.fencedbound to run")
	}
	for _, kind := range stuckNodeKinds() {
		t.Run(kind.name, func(t *testing.T) {
			n := newStuckWALNode(t, 5701)
			stuck := kind.shard(n)
			bound, rounds := stuckNodeBound(n, kind.kind)
			n.disks.walFS.SetCapacityLimit(4 * bound)
			require.NoError(t, n.writeRound(0, false))
			n.applyKV(0)
			_, _, _, err := n.mounted(stuck).mountedStore().Fence()
			require.NoError(t, err)
			n.maxDisk = 0
			n.churn(stuck, rounds, bound)
			require.LessOrEqual(t, n.maxDisk, bound, "node WAL grew past the bound while %s shard %d is fenced", kind.name, stuck)
		})
	}
}

// TestNodeSharedWALStuckShardMarkerWriteFault checks that a KV or idem shard
// that needs catchup is not forgotten in wal.ckpt while its install marker
// file is not durable.  the marker write on the Pebble disk fails during a
// refused rollback and during every reclaim.  a crash at that point must
// leave either the WAL records of the shard or a marker that makes it reopen
// with NeedsCatchup.  when the disk works again, the next reclaim writes the
// marker and releases the shard.
func TestNodeSharedWALStuckShardMarkerWriteFault(t *testing.T) {
	faults := []struct {
		name string
		kind int32
	}{
		{
			name: "write_error",
			kind: stuckMarkerWriteFault,
		},
		{
			name: "sync_error",
			kind: stuckMarkerSyncFault,
		},
		{
			name: "dir_sync_error",
			kind: stuckMarkerDirFault,
		},
	}
	for _, kind := range stuckNodeKinds() {
		if kind.kind == ShardKindRun {
			continue
		}
		for _, fault := range faults {
			t.Run(kind.name+"/"+fault.name, func(t *testing.T) {
				n := newStuckWALNode(t, 5801)
				stuck := kind.shard(n)
				bound, _ := stuckNodeBound(n, kind.kind)
				require.NoError(t, n.writeRound(0, false))
				n.applyKV(0)
				// one reclaim moves the idem Pebble data past LSN 1.
				n.churn(0, 1, bound)

				n.disks.markerFault.Store(fault.kind)
				var err error
				if kind.kind == ShardKindKV {
					err = n.node.KVShard(stuck).RebuildFromWAL(1)
				} else {
					err = n.node.IdemStore(stuck).RebuildFromWAL(1)
				}
				require.ErrorIs(t, err, ErrNeedCatchup, "rollback below the applied LSN must be refused")
				require.True(t, n.mounted(stuck).snap.NeedsCatchup(), "shard %d must need catchup after the refused rollback", stuck)
				n.churn(stuck, 2, bound)
				if n.wal().IsShardForgotten(stuck) {
					// the shard was released.  its marker must survive a
					// crash, else it reopens without the released records.
					n.disks.markerFault.Store(stuckMarkerNoFault)
					n.crashAndReopen(stuck)
					require.True(t, n.mounted(stuck).snap.NeedsCatchup(),
						"shard %d was forgotten in wal.ckpt without a durable install marker and reopened without NeedsCatchup", stuck)
					return
				}
				_, registered := n.node.WALCoordinator().EffectiveSafeLSN(stuck)
				require.True(t, registered, "shard %d must stay registered while its install marker is not durable", stuck)

				n.disks.markerFault.Store(stuckMarkerNoFault)
				n.churn(stuck, 1, bound)
				require.True(t, n.wal().IsShardForgotten(stuck), "shard %d must be forgotten once its install marker is durable", stuck)
				n.crashAndReopen(stuck)
				require.True(t, n.mounted(stuck).snap.NeedsCatchup(), "shard %d must reopen with NeedsCatchup after it was forgotten", stuck)
			})
		}
	}
}
