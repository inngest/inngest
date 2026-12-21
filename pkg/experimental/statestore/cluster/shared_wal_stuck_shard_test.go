package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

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
func stuckNodeGrowthBound(healthyRun, healthyKV, healthyIdem, healthyQueue int) int64 {
	perRound := int64(healthyRun+healthyKV+healthyQueue)*stuckNodeWritesPerRnd*(stuckNodeBlobBytes+stuckNodeRecOverhead) +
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
	qPebble  *vfs.MemFS
	// markerFault is the file operation that fails for every install marker
	// file on the Pebble disks and queue cold stores.
	markerFault atomic.Int32
}

const (
	stuckMarkerNoFault int32 = iota
	stuckMarkerWriteFault
	stuckMarkerSyncFault
	stuckMarkerDirFault
	stuckMarkerDirAndRemoveFault
	stuckMarkerListFault
	stuckMarkerReopenFault
)

var errStuckNodeMarkerFault = errors.New("injected install marker fault")

func isPebbleInstallMarkerPath(fs vfs.FS, name string) bool {
	return fs.PathBase(name) == installmarker.FileName &&
		strings.HasSuffix(fs.PathDir(name), ".marker")
}

// stuckMarkerFS applies markerFault to the install marker files on a Pebble
// disk.
type stuckMarkerFS struct {
	vfs.FS
	d *stuckNodeDisks
}

func (fs stuckMarkerFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if fs.d.markerFault.Load() == stuckMarkerReopenFault && isPebbleInstallMarkerPath(fs.FS, name) {
		// pebble removes an existing file before it retries Create.  if the
		// retry fails the next process cannot see the install marker.
		if err := fs.FS.Remove(name); err != nil {
			return nil, err
		}
		return nil, syscall.ENOSPC
	}
	f, err := fs.FS.Create(name, category)
	if err != nil || !isPebbleInstallMarkerPath(fs.FS, name) {
		return f, err
	}
	return stuckMarkerFile{
		File: f,
		d:    fs.d,
	}, nil
}

func (fs stuckMarkerFS) OpenReadWrite(name string, category vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	if fs.d.markerFault.Load() == stuckMarkerReopenFault && isPebbleInstallMarkerPath(fs.FS, name) {
		return nil, syscall.ENOSPC
	}
	f, err := fs.FS.OpenReadWrite(name, category, opts...)
	if err != nil || !isPebbleInstallMarkerPath(fs.FS, name) {
		return f, err
	}
	return stuckMarkerFile{File: f, d: fs.d}, nil
}

// OpenDir reports a missing directory for a directory with an install marker
// file in it, so the sync of that directory fails.
func (fs stuckMarkerFS) OpenDir(name string) (vfs.File, error) {
	if fault := fs.d.markerFault.Load(); fault == stuckMarkerDirFault || fault == stuckMarkerDirAndRemoveFault {
		names, _ := fs.FS.List(name)
		for _, n := range names {
			if n == installmarker.FileName {
				return nil, os.ErrNotExist
			}
		}
	}
	return fs.FS.OpenDir(name)
}

func (fs stuckMarkerFS) Remove(name string) error {
	if fs.d.markerFault.Load() == stuckMarkerDirAndRemoveFault && isPebbleInstallMarkerPath(fs.FS, name) {
		return errStuckNodeMarkerFault
	}
	return fs.FS.Remove(name)
}

func (fs stuckMarkerFS) Stat(name string) (vfs.FileInfo, error) {
	if fs.d.markerFault.Load() == stuckMarkerListFault && isPebbleInstallMarkerPath(fs.FS, name) {
		return nil, errStuckNodeMarkerFault
	}
	return fs.FS.Stat(name)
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

// stuckMarkerFileStore applies markerFault to install marker files on a
// FileStore (used by queue cold storage).
type stuckMarkerFileStore struct {
	sys.FileStore
	d *stuckNodeDisks
}

func (fs stuckMarkerFileStore) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil || !strings.HasSuffix(name, "install.inprogress") {
		return f, err
	}
	return stuckMarkerSysFile{
		File: f,
		d:    fs.d,
	}, nil
}

func (fs stuckMarkerFileStore) SyncDir() error {
	if fault := fs.d.markerFault.Load(); fault == stuckMarkerDirFault || fault == stuckMarkerDirAndRemoveFault {
		names, _ := fs.FileStore.List()
		for _, n := range names {
			if strings.HasSuffix(n, "install.inprogress") {
				return os.ErrNotExist
			}
		}
	}
	return fs.FileStore.SyncDir()
}

func (fs stuckMarkerFileStore) Remove(name string) error {
	if fs.d.markerFault.Load() == stuckMarkerDirAndRemoveFault && strings.HasSuffix(name, "install.inprogress") {
		return errStuckNodeMarkerFault
	}
	return fs.FileStore.Remove(name)
}

func (fs stuckMarkerFileStore) List() ([]string, error) {
	if fs.d.markerFault.Load() == stuckMarkerListFault {
		return nil, errStuckNodeMarkerFault
	}
	return fs.FileStore.List()
}

type stuckMarkerSysFile struct {
	sys.File
	d *stuckNodeDisks
}

func (f stuckMarkerSysFile) Pwrite(p []byte, off int64) (int, error) {
	if f.d.markerFault.Load() == stuckMarkerWriteFault {
		return 0, errStuckNodeMarkerFault
	}
	return f.File.Pwrite(p, off)
}

func (f stuckMarkerSysFile) Fdatasync() error {
	if f.d.markerFault.Load() == stuckMarkerSyncFault {
		return errStuckNodeMarkerFault
	}
	return f.File.Fdatasync()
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
		qPebble:  vfs.NewCrashableMem(),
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

func (d *stuckNodeDisks) shardFiles(sid uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
	fs, ok := d.shardFS[sid]
	if !ok {
		return nil, nil, nil, fmt.Errorf("no disks for shard %d", sid)
	}
	var coldFS sys.FileStore = fs[0]
	if kind == ShardKindQueue {
		coldFS = stuckMarkerFileStore{FileStore: fs[0], d: d}
	}
	return coldFS, fs[1], fs[2], nil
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
	d.qPebble = d.qPebble.CrashClone(vfs.CrashCloneCfg{})
}

type stuckWALNode struct {
	t      *testing.T
	ctx    context.Context
	clk    *sim.SimClock
	rng    *sim.Rand
	disks  *stuckNodeDisks
	node   *Node
	tbl    *Table
	runs   []uint32
	kvs    []uint32
	idems  []uint32
	queues []uint32
	seq    uint64

	runIDs     map[uint32][]ulid.ULID
	flushed    map[uint32]int
	claims     map[uint32]map[string]ulid.ULID
	kvVals     map[uint32]map[kvstore.Key][]byte
	kvNext     map[uint32]int
	queueItems map[uint32]map[stqueue.ItemKey][]byte
	maxDisk    int64
	// started is true after the first node process opened the disks.
	started bool
	// quiet stops the heartbeats that churn sends to the stuck shard, as a
	// follower that is cut off from its primary sees.
	quiet      bool
	walStripes int
	// memIdem keeps idem shards in memory and SnapFS with no Pebble, as on a
	// sim node.
	memIdem bool
}

func newStuckWALNode(t *testing.T, seed uint64) *stuckWALNode {
	return newStuckWALNodeWith(t, seed, false)
}

func newStuckWALNodeWith(t *testing.T, seed uint64, memIdem bool) *stuckWALNode {
	t.Helper()
	return newStuckWALNodeWithStripes(t, seed, memIdem, 0)
}

func newStuckWALNodeWithStripes(t *testing.T, seed uint64, memIdem bool, stripes int) *stuckWALNode {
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
		Type:           CmdInit,
		RF:             1,
		NumRunShards:   2,
		NumIdemShards:  2,
		NumKVShards:    2,
		NumQueueShards: 2,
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
		t:          t,
		ctx:        ctx,
		clk:        clk,
		rng:        rng,
		disks:      newStuckNodeDisks(rng, slices.Sorted(maps.Keys(tbl.Shards))),
		tbl:        tbl,
		runs:       tbl.RunShardIDs,
		kvs:        tbl.KVShardIDs,
		idems:      tbl.IdemShardIDs,
		queues:     tbl.QueueShardIDs,
		runIDs:     make(map[uint32][]ulid.ULID),
		flushed:    make(map[uint32]int),
		claims:     make(map[uint32]map[string]ulid.ULID),
		kvVals:     make(map[uint32]map[kvstore.Key][]byte),
		kvNext:     make(map[uint32]int),
		queueItems: make(map[uint32]map[stqueue.ItemKey][]byte),
		memIdem:    memIdem,
		walStripes: stripes,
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
	idemFS := n.disks.pebbleFS(n.disks.idPebble)
	if n.memIdem {
		idemFS = nil
	}
	node, err := NewNode(NodeConfig{
		NodeID:             "n1",
		Addr:               "n1",
		AZ:                 "az-a",
		BootID:             "n1-boot-1",
		Voter:              true,
		WALFS:              n.disks.walFS,
		WALStripes:         n.walStripes,
		WALSegmentBytes:    stuckNodeSegBytes,
		WALKeepReplayBytes: stuckNodeKeepReplay,
		// the default byte trigger is 2 GiB.  this node has 32 KiB segments,
		// so the trigger is two segments above the replay budget.
		StuckFenceEscalateBytes: stuckNodeKeepReplay + 2*stuckNodeSegBytes,
		DisableLZ4WAL:           true,
		ShardFSFactory:          n.disks.shardFiles,
		IdemPebbleFS:            idemFS,
		KVPebbleFS:              n.disks.pebbleFS(n.disks.kvPebble),
		QueuePebbleFS:           n.disks.pebbleFS(n.disks.qPebble),
		Clock:                   n.clk,
		KeyTTL:                  time.Hour,
		ClaimTTL:                time.Hour,
		RunMaintInterval:        -1,
		KVSweepInterval:         time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(8 << 20),
			engine.WithMaxRuns(1024),
			engine.WithWALCheckpointBudget(stuckNodeKeepReplay),
		},
	})
	require.NoError(n.t, err)
	n.node = node
	if !n.started {
		// the table confirms stuckNodeTerm, so the WAL of a new node has the
		// barrier of that term for each shard.
		for _, sid := range n.shardIDs() {
			if node.walLayout != nil {
				require.NoError(n.t, node.walLayout.Bind(sid))
			}
			_, err = node.shardWAL(sid).AppendTermBarrier(sid, stuckNodeTerm, 0, 0)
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

// heartbeat records a batch from the primary n2 of shard sid, as a live
// primary sends at least once each idle heartbeat interval.  a fenced
// follower that does not hear from its primary does not escalate.
func (n *stuckWALNode) heartbeat(sid uint32) {
	n.t.Helper()
	n.mounted(sid).replica.notePrimaryContact(stuckNodeTerm)
}

// appendUncommittedRecord copies the last data record of shard sid in w to the
// next LSN of store and passes the current commit point as the leader commit.
// this is a follower whose primary sent a record and stopped before the
// commit arrived.  the record is durable and not applied, so the WAL floor of
// the shard must stop at it.  it returns the LSN of the record.
func appendUncommittedRecord(t *testing.T, w *wal.WAL, store followerStore, sid uint32) uint64 {
	t.Helper()
	term, durable, _, prefixHash := store.WALState()
	committed := store.CommittedLSN()
	var rec wal.Record
	require.NoError(t, w.ReplayShardRange(sid, 0, durable, func(r wal.Record) error {
		switch r.Type {
		case wal.RecTermBarrier, wal.RecShardReset, wal.RecShardTruncate, wal.RecCheckpoint:
			return nil
		}
		rec = r
		rec.Payload = bytes.Clone(r.Payload)
		return nil
	}))
	require.NotZero(t, rec.LSN, "shard %d has no data record in the WAL", sid)
	rec.Term = term
	rec.LSN = durable + 1
	rec.PrefixHash = wal.NextPrefixHash(prefixHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
	require.NoError(t, store.ApplyReplicatedWithCommit([]wal.Record{rec}, committed))
	_, durable, _, _ = store.WALState()
	require.Equal(t, rec.LSN, durable, "shard %d did not append the record", sid)
	require.Equal(t, committed, store.CommittedLSN(), "shard %d committed the record", sid)
	return rec.LSN
}

func (n *stuckWALNode) writeRun(sid uint32) error {
	id := ulid.MustNew(uint64(n.clk.NowMS()), bytes.NewReader(n.rng.Bytes(10)))
	_, err := n.node.Engine(sid).CreateRecord(n.ctx, record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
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
	err := n.node.KVShard(sid).WithTable(func(tbl *kvengine.Table) error {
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

func (n *stuckWALNode) writeQueue(sid uint32) error {
	n.seq++
	ptr := stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: [16]byte{byte(sid)},
			L2: [16]byte{1},
			L3: [16]byte{2},
			L4: [16]byte{3},
		},
		BucketVer: 1,
		BucketID:  uint64(sid),
		KeyHash:   uint64(sid),
	}
	var gid [16]byte
	gid[0] = byte(n.seq)
	gid[1] = byte(n.seq >> 8)
	itemID := fmt.Appendf(nil, "stuck-item-%06d", n.seq)
	payload := n.rng.Bytes(stuckNodeBlobBytes)
	var resp stqueue.EnqueueResp
	err := n.node.QueueShard(sid).WithTable(func(tbl *queueengine.Table) error {
		var opErr error
		resp, opErr = tbl.Enqueue(n.ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: gid,
			AtMS:    n.clk.NowMS(),
			Payload: payload,
		})
		return opErr
	})
	if err == nil {
		if n.queueItems[sid] == nil {
			n.queueItems[sid] = make(map[stqueue.ItemKey][]byte)
		}
		n.queueItems[sid][resp.ItemIDHash] = payload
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
	case ShardKindQueue:
		for j := 0; j < stuckNodeWritesPerRnd; j++ {
			if err := n.writeQueue(sid); err != nil {
				return fmt.Errorf("queue shard %d: %w", sid, err)
			}
			n.sample()
		}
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
		// RunMaintInterval is -1 in newStuckWALNode to keep SimClock
		// deterministic, so run FlushForWALBudget here as the background
		// maintenance tick does.  the tick skips a fenced shard, and the node
		// kicks the flush for it when the WAL is over its budget.
		for _, sid := range n.runs {
			eng := n.node.Engine(sid)
			kick := !eng.IsFenced() || shouldKickRunWALBudget(n.mounted(sid), w.Stats())
			if kick && !eng.NeedsCatchup() {
				if _, err := eng.FlushForWALBudget(); err != nil {
					n.t.Fatalf("round %d run shard %d FlushForWALBudget: %v", r, sid, err)
				}
			}
		}
		if stuck != 0 && !n.quiet {
			n.heartbeat(stuck)
		}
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
				require.NoError(n.t, kv.WithTable(func(tbl *kvengine.Table) error {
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
		case ShardKindQueue:
			qs := n.node.QueueShard(sid)
			for itemKey, want := range src.queueItems[sid] {
				item, err := qs.Shard().GetItem(n.ctx, itemKey)
				require.NoError(n.t, err, "queue shard %d lost item %x", sid, itemKey)
				require.True(n.t, bytes.Equal(want, item.Payload), "queue shard %d changed item payload %x", sid, itemKey)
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
	pinID, snapLSN, files, unpin, err := srcSnap.PinSnapshotWithHandle(durable)
	require.NoError(n.t, err)
	require.Equal(n.t, durable, snapLSN, "source pinned a different snapshot LSN")

	dstSnap := n.mounted(sid).snap
	_, _, _, _ = n.mounted(sid).mountedStore().Fence()
	require.NoError(n.t, dstSnap.WipeForInstall())
	buf := make([]byte, 64<<10)
	for _, f := range files {
		var off int64
		for {
			k, rErr := srcSnap.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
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
		require.NoError(n.t, dstSnap.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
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
		{
			name:  "queue",
			kind:  ShardKindQueue,
			shard: func(n *stuckWALNode) uint32 { return n.queues[0] },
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
	healthyRun, healthyKV, healthyIdem, healthyQueue := len(n.runs), len(n.kvs), len(n.idems), len(n.queues)
	switch kind {
	case ShardKindRun:
		healthyRun--
	case ShardKindKV:
		healthyKV--
	case ShardKindIdem:
		healthyIdem--
	case ShardKindQueue:
		healthyQueue--
	}
	bound = stuckNodeGrowthBound(healthyRun, healthyKV, healthyIdem, healthyQueue)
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
				require.LessOrEqual(t, n.maxDisk, bound,
					"node WAL grew past the bound after %s shard %d recovered (sealed=%d)", kind.name, stuck, n.wal().Stats().SealedSegments)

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

// TestNodeSharedWALFencedShardBoundedGrowth checks a fenced follower outside
// InSync of each shard kind.  its primary sent one more record and went silent
// before the commit, so the follower WAL floor stops at that record.  when its
// pinned WAL bytes pass the byte trigger, it must write install.inprogress,
// need catchup and release the segments, so the node WAL stays in its bound.
// the receiver_latch case also sets the follower receiver latch, as every
// failed catchup does after the fence.  then it reopens after a crash with
// NeedsCatchup and recovers with a snapshot install.
func TestNodeSharedWALFencedShardBoundedGrowth(t *testing.T) {
	for _, kind := range stuckNodeKinds() {
		for _, receiverLatch := range []bool{false, true} {
			name := kind.name
			if receiverLatch {
				name += "/receiver_latch"
			}
			t.Run(name, func(t *testing.T) {
				testFencedShardBoundedGrowth(t, kind, receiverLatch)
			})
		}
	}
}

func testFencedShardBoundedGrowth(t *testing.T, kind stuckNodeKind, receiverLatch bool) {
	n := newStuckWALNode(t, 5701)
	src := newStuckWALNode(t, 5702)
	stuck := kind.shard(n)
	bound, rounds := stuckNodeBound(n, kind.kind)
	n.disks.walFS.SetCapacityLimit(4 * bound)

	require.NoError(t, n.writeRound(0, false))
	n.applyKV(0)

	// stuck becomes a follower of n2 outside InSync and is fenced, as a
	// catchup that keeps failing leaves it.  it has a durable record above
	// its commit point.
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
	store := n.mounted(stuck).mountedStore()
	_, _, _, err := store.Fence()
	require.NoError(t, err)
	require.True(t, store.IsFenced())
	require.False(t, n.mounted(stuck).snap.NeedsCatchup())
	pending := appendUncommittedRecord(t, n.wal(), store, stuck)
	require.Equal(t, store.CommittedLSN()+1, pending)
	if receiverLatch {
		n.mounted(stuck).replica.Follower().SetNeedsCatchup(true)
		require.True(t, n.mounted(stuck).replica.NeedsCatchup())
	}

	// the fenced follower checkpoints its applied records, and its WAL floor
	// stops at the record that is not committed.
	n.maxDisk = 0
	n.churn(stuck, 1, bound)
	floor, registered := n.node.WALCoordinator().EffectiveSafeLSN(stuck)
	require.True(t, registered)
	require.Equal(t, pending, floor, "fenced follower %d must move its WAL floor to the record above its commit point", stuck)
	n.churn(stuck, rounds-1, bound)
	require.LessOrEqual(t, n.maxDisk, bound, "node WAL grew past the bound while %s shard %d is fenced", kind.name, stuck)
	require.True(t, n.mounted(stuck).snap.NeedsCatchup(), "fenced follower %d must escalate to NeedsCatchup", stuck)
	require.True(t, n.mounted(stuck).replica.NeedsCatchup(), "follower replica %d must report NeedsCatchup", stuck)
	require.True(t, n.wal().IsShardForgotten(stuck), "escalated shard %d must be forgotten in wal.ckpt", stuck)
	require.GreaterOrEqual(t, n.node.metrics.stuckFencedEscalations.Load(), uint64(1), "escalation metric must increment")

	// install.inprogress is synced before ForgetShard, so the shard reopens
	// after a crash with NeedsCatchup.  the healthy shards keep all data.
	healthy := slices.DeleteFunc(n.shardIDs(), func(sid uint32) bool { return sid == stuck })
	n.crashAndReopen(stuck)
	require.True(t, n.mounted(stuck).snap.NeedsCatchup(),
		"escalated shard %d lost NeedsCatchup after crash-restart", stuck)
	n.requireData(n, healthy)

	// a snapshot install from the primary recovers the shard.
	n.installFrom(src, stuck, func() {})
	require.False(t, n.mounted(stuck).snap.NeedsCatchup(), "recovered shard %d must clear NeedsCatchup", stuck)
	// the primary accepts CatchupDone.  the follower clears its receiver
	// latch, and the next table apply removes the fence.  a shard that stays
	// fenced above the byte trigger needs catchup again.
	n.mounted(stuck).replica.Follower().SetNeedsCatchup(false)
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
	require.False(t, n.mounted(stuck).mountedStore().IsFenced(), "shard %d must be unfenced after the catchup", stuck)
	n.churn(stuck, 2, bound)
	n.crashAndReopen(stuck)
	require.False(t, n.mounted(stuck).snap.NeedsCatchup(), "recovered shard %d must stay clear across crash", stuck)
	n.requireData(n, healthy)
	n.requireData(src, []uint32{stuck})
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
				switch kind.kind {
				case ShardKindKV:
					err := n.node.KVShard(stuck).RebuildFromWAL(1)
					require.ErrorIs(t, err, ErrNeedCatchup, "rollback below the applied LSN must be refused")
				case ShardKindIdem:
					err := n.node.IdemStore(stuck).RebuildFromWAL(1)
					require.ErrorIs(t, err, ErrNeedCatchup, "rollback below the applied LSN must be refused")
				case ShardKindQueue:
					// AbortSnapshotInstall latches NeedsCatchup in memory without
					// persisting a marker so the subsequent reclaim pass exercises
					// releaseWALForNeedsCatchup under the active marker fault.
					_, _, _, err := n.mounted(stuck).mountedStore().Fence()
					require.NoError(t, err)
					n.mounted(stuck).snap.AbortSnapshotInstall()
				}
				require.True(t, n.mounted(stuck).snap.NeedsCatchup(), "shard %d must need catchup", stuck)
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

// TestNodeSharedWALFencedShardTimeTriggerAndMarkerFault checks fenced follower escalation
// time trigger (StuckFenceEscalateAfter with byte trigger disabled) across all
// shard kinds, plus marker-write-fault safety (never forgetting the shard when
// persisting install.inprogress fails).
func TestNodeSharedWALFencedShardTimeTriggerAndMarkerFault(t *testing.T) {
	for _, kind := range stuckNodeKinds() {
		t.Run(kind.name, func(t *testing.T) {
			n := newStuckWALNode(t, 5901)
			stuck := kind.shard(n)
			// Configure time-only escalation (5m) with byte trigger disabled.
			n.node.cfg.StuckFenceEscalateBytes = -1
			n.node.cfg.StuckFenceEscalateAfter = 5 * time.Minute

			require.NoError(t, n.writeRound(0, false))
			n.applyKV(0)
			// Seal at least one segment containing stuck's unflushed records.
			require.NoError(t, n.wal().SealActiveSegment())

			// Demote stuck to a non-InSync follower and fence it.
			require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
			_, _, _, err := n.mounted(stuck).mountedStore().Fence()
			require.NoError(t, err)

			// First reclaim pass starts the fenced-since monotonic clock.
			_, err = n.node.ReclaimSharedWAL()
			require.NoError(t, err)
			require.False(t, n.mounted(stuck).snap.NeedsCatchup())
			require.False(t, n.wal().IsShardForgotten(stuck))

			// Just under 5 minutes: must not escalate yet.
			n.clk.Advance(5*time.Minute - time.Second)
			n.heartbeat(stuck)
			_, err = n.node.ReclaimSharedWAL()
			require.NoError(t, err)
			require.False(t, n.mounted(stuck).snap.NeedsCatchup())
			require.False(t, n.wal().IsShardForgotten(stuck))

			// For KV/Idem Pebble shards, inject a marker write fault and verify
			// escalation refuses to latch NeedsCatchup or call ForgetShard.
			if kind.kind != ShardKindRun {
				n.disks.markerFault.Store(stuckMarkerWriteFault)
				n.clk.Advance(2 * time.Second)
				n.heartbeat(stuck)
				_, err = n.node.ReclaimSharedWAL()
				require.NoError(t, err)
				require.False(t, n.mounted(stuck).snap.NeedsCatchup(),
					"must not latch NeedsCatchup when install marker write fails")
				require.False(t, n.wal().IsShardForgotten(stuck),
					"must not forget shard in wal.ckpt when install marker write fails")
				n.disks.markerFault.Store(stuckMarkerNoFault)
			} else {
				n.clk.Advance(2 * time.Second)
				n.heartbeat(stuck)
			}

			// Crossing 5m with healthy disk escalates immediately and forgets WAL.
			_, err = n.node.ReclaimSharedWAL()
			require.NoError(t, err)
			require.True(t, n.mounted(stuck).snap.NeedsCatchup(), "time trigger must escalate to NeedsCatchup")
			require.True(t, n.mounted(stuck).replica.NeedsCatchup(), "follower replica must latch NeedsCatchup")
			require.True(t, n.wal().IsShardForgotten(stuck), "escalated shard must be forgotten in wal.ckpt")

			// Crash-restart preserves NeedsCatchup because install.inprogress was
			// durably synced before ForgetShard.
			n.crashAndReopen(stuck)
			require.True(t, n.mounted(stuck).snap.NeedsCatchup(),
				"shard %d lost NeedsCatchup across crash-restart", stuck)
		})
	}
}

func TestNodeStuckFenceRechecksByteTrigger(t *testing.T) {
	for _, event := range []string{"install", "unregistered", "checkpoint", "refenced", "expanding", "new_term", "checkpoint_after_cancel", "still_pinned", "creeps"} {
		t.Run(event, func(t *testing.T) {
			n := newStuckWALNode(t, 5959)
			sid := n.runs[0]
			require.NoError(t, n.writeShard(sid, false))
			require.NoError(t, n.wal().SealActiveSegment())
			tbl := n.tableFor(sid)
			require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
			ms := n.mounted(sid)
			_, _, _, err := ms.mountedStore().Fence()
			require.NoError(t, err)
			ms.recordCatchupFailure()
			st := n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 1, 0)
			require.Equal(t, "bytes", st.triggerReason)
			require.True(t, st.eligibleForEscalate)

			ctx, cancel := context.WithCancel(n.ctx)
			defer cancel()
			ms.catchupMu.Lock()
			ms.catchupCancel = cancel
			ms.catchupMu.Unlock()
			coord := n.node.WALCoordinator()
			// a floor above the last record of the shard ends its pin.
			_, durable, _, _ := ms.mountedStore().WALState()
			switch event {
			case "install":
				// before the marker write, the old floor still pins the WAL
				// and the store has not yet set NeedsCatchup.
				checked := false
				sim.SetPointHook(func(point string) {
					if point == "shard.install.before_marker" {
						checked = true
						require.False(t, ms.snap.NeedsCatchup())
						require.False(t, n.node.escalateStuckFencedShard(ms, st))
						require.NoError(t, ctx.Err())
					}
				})
				defer sim.SetPointHook(nil)
				require.NoError(t, ms.snap.WipeForInstall())
				defer ms.snap.AbortSnapshotInstall()
				require.True(t, checked)
				require.True(t, ms.replica.storeRuntime().Installing())
			case "unregistered":
				coord.UnregisterShard(sid)
			case "checkpoint":
				coord.ResetShardCheckpoint(sid, durable+1)
			case "creeps":
				// the floor moves, and the shard still pins more than the cap.
				coord.ResetShardCheckpoint(sid, st.safeLSN+1)
				require.True(t, n.node.isShardPinningWALAbove(sid, st.safeLSN+1, st.byteCap))
			case "refenced":
				n.node.resetFencedTracking(ms)
				ms.recordCatchupFailure()
			case "expanding", "new_term":
				next := tbl.Clone()
				next.Version++
				sr := next.Shards[sid]
				if event == "expanding" {
					sr.Expanding = []string{n.node.cfg.NodeID}
				} else {
					sr.Term++
				}
				next.Shards[sid] = sr
				n.node.advanceTable(next, false)
			case "checkpoint_after_cancel":
				ms.catchupWG.Add(1)
				go func() {
					defer ms.catchupWG.Done()
					<-ctx.Done()
					coord.ResetShardCheckpoint(sid, durable+1)
				}()
			}

			escalated := n.node.escalateStuckFencedShard(ms, st)
			require.Equal(t, event == "still_pinned" || event == "creeps", escalated)
			if event == "still_pinned" || event == "creeps" || event == "checkpoint_after_cancel" {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
			} else {
				require.NoError(t, ctx.Err())
			}
			if event != "install" {
				require.Equal(t, escalated, n.wal().IsShardForgotten(sid))
				require.Equal(t, escalated, ms.snap.NeedsCatchup())
			}
		})
	}
}

// a replay batch that finishes after the cancel raises the applied LSN and
// leaves the WAL floor unchanged.  the byte trigger must still release the WAL.
func TestNodeStuckFenceByteTriggerDuringReplay(t *testing.T) {
	n := newStuckWALNode(t, 5962)
	src := newStuckWALNode(t, 5963)
	sid := n.queues[0]
	tbl := n.tableFor(sid)
	require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
	ms := n.mounted(sid)
	store := ms.mountedStore()
	n.installFrom(src, sid, func() {})
	require.NoError(t, n.wal().SealActiveSegment())
	require.NoError(t, src.writeShard(sid, false))
	st := n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 1, 0)
	require.Equal(t, "bytes", st.triggerReason)
	require.True(t, st.eligibleForEscalate)

	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	before := store.AppliedLSN()
	var after, floor uint64
	replayed := make(chan error, 1)
	ms.catchupMu.Lock()
	ms.catchupCancel = cancel
	ms.catchupWG.Add(1)
	ms.catchupMu.Unlock()
	go func() {
		defer ms.catchupWG.Done()
		<-ctx.Done()
		err := src.wal().ReplayShardRange(sid, before+1, 0, func(rec wal.Record) error {
			return ms.replica.applyCatchupBatchWithDrain(n.ctx, []wal.Record{rec}, rec.LSN, nil)
		})
		if err == nil {
			_, durable, _, _ := store.WALState()
			err = ms.replica.drainCatchupOverlay(n.ctx, durable)
		}
		after = store.AppliedLSN()
		floor, _ = n.node.WALCoordinator().EffectiveSafeLSN(sid)
		replayed <- err
	}()

	escalated := n.node.escalateStuckFencedShard(ms, st)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NoError(t, <-replayed)
	require.Greater(t, after, before)
	require.Equal(t, st.safeLSN, floor)
	require.True(t, escalated)
	require.True(t, n.wal().IsShardForgotten(sid))
	require.True(t, ms.snap.NeedsCatchup())
}

// TestNodeStuckFenceGraceIgnoresProgress checks an InSync follower that
// replays a record before each assessment and still pins more than the byte
// trigger.  it must report Stuck one grace after the first assessment that
// found it over the trigger.  if progress restarts the grace, the follower
// never reports Stuck and its pinned WAL can fill the disk.
func TestNodeStuckFenceGraceIgnoresProgress(t *testing.T) {
	n := newStuckWALNode(t, 5964)
	src := newStuckWALNode(t, 5965)
	sid := n.queues[0]
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(sid)))
	ms := n.mounted(sid)
	store := ms.mountedStore()
	n.installFrom(src, sid, func() {})
	require.NoError(t, n.wal().SealActiveSegment())
	next := n.node.tablePtr.Load().Clone()
	next.Version++
	sr := next.Shards[sid]
	sr.InSync = append(slices.Clone(sr.InSync), n.node.cfg.NodeID)
	next.Shards[sid] = sr
	n.node.advanceTable(next, false)
	require.True(t, store.IsFenced())

	grace := n.node.stuckFenceMinBytesFence()
	require.Positive(t, grace)
	const steps = 4
	for step := 0; step <= steps+1; step++ {
		if step > 0 {
			n.clk.Advance(grace / steps)
			before := store.AppliedLSN()
			require.NoError(t, src.writeShard(sid, false))
			more, err := n.replayNext(src, sid)
			require.NoError(t, err)
			require.True(t, more)
			require.Greater(t, store.AppliedLSN(), before, "step %d made no progress", step)
		}
		st := n.node.assessFencedShard(ms, n.node.tablePtr.Load(), n.clk.MonoNow(), 1, n.node.stuckFenceTimeCap())
		require.False(t, st.eligibleForEscalate, "an InSync follower must not escalate")
		require.Equal(t, step >= steps, st.triggered, "step %d of %d", step, steps)
		if st.triggered {
			require.Equal(t, "bytes", st.triggerReason)
		}
		require.Equal(t, st.triggered, ms.stuckFenced.Load())
	}
}

func TestQueueCatchupRetryLSNHistories(t *testing.T) {
	n := newStuckWALNode(t, 5958)
	sid := n.queues[0]
	tbl := n.tableFor(sid)
	coord := n.node.WALCoordinator()
	store := newMockBoundShardStore(sid)
	_, _, _, err := store.Fence()
	require.NoError(t, err)
	r := &Replica{cfg: ReplicaConfig{Clock: n.clk}, store: store, snap: store}
	const limit = 2 * time.Second

	// cover four LSNs at each of four installs.  each retry can fail
	// before or after the timer check, including at LSN zero.
	for trace := range uint64(256) {
		lsns := []uint64{trace >> 6, trace >> 4 & 3, trace >> 2 & 3, trace & 3}
		for early := range 8 {
			ms := &mountedShard{shardID: sid, replica: r}
			deadline := n.clk.MonoNow() + limit
			for i, lsn := range lsns {
				require.NoError(t, store.ResetFromSnapshot(1, lsn, 0))
				coord.ResetShardCheckpoint(sid, lsn+1)
				if i == 0 {
					ms.recordCatchupFailure()
					continue
				}
				n.clk.Advance(time.Second)
				failed := early&(1<<(i-1)) != 0
				if failed {
					ms.recordCatchupFailure()
				} else if lsn > slices.Max(lsns[:i]) {
					deadline = n.clk.MonoNow() + limit
				}
				st := n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
				require.Equal(t, n.clk.MonoNow() >= deadline, st.triggered, "LSNs %v early %03b", lsns[:i+1], early)
				if !failed {
					ms.recordCatchupFailure()
				}
			}
		}
	}
}

func TestQueueCatchupRetryProgressRestartsFenceTime(t *testing.T) {
	n := newStuckWALNode(t, 5954)
	src := newStuckWALNode(t, 5955)
	sid := n.queues[0]
	tbl := n.tableFor(sid)
	require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
	ms := n.mounted(sid)
	const limit = 10 * time.Minute
	assess := func(tbl *Table) fencedShardAssessment {
		return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
	}

	n.installFrom(src, sid, func() {})
	ms.replica.Follower().SetNeedsCatchup(true)
	ms.recordCatchupFailure()
	failedLSN := ms.mountedStore().AppliedLSN()
	require.True(t, assess(tbl).eligibleForStuck)
	n.clk.Advance(11 * time.Minute)
	expired := assess(tbl)
	require.Equal(t, "time", expired.triggerReason)
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	ms.catchupMu.Lock()
	ms.catchupCancel = cancel
	ms.catchupMu.Unlock()
	n.installFrom(src, sid, func() {
		require.Greater(t, ms.mountedStore().AppliedLSN(), failedLSN)
		n.heartbeat(sid)
		require.False(t, n.node.escalateStuckFencedShard(ms, expired))
		require.NoError(t, ctx.Err())
		st := assess(tbl)
		require.True(t, st.eligibleForEscalate)
		require.Zero(t, st.fencedDur)
		require.False(t, st.triggered)
		require.False(t, n.node.escalateStuckFencedShard(ms, st))

		for _, expanding := range []bool{false, true} {
			protected := tbl.Clone()
			row := protected.Shards[sid]
			if expanding {
				row.Expanding = []string{n.node.cfg.NodeID}
			} else {
				row.InSync = append(row.InSync, n.node.cfg.NodeID)
			}
			protected.Shards[sid] = row
			st := assess(protected)
			require.True(t, st.eligibleForStuck)
			require.False(t, st.eligibleForEscalate)
			require.False(t, st.triggered)
			require.False(t, ms.stuckFenced.Load())
		}
		require.False(t, n.node.escalateStuckFencedShard(ms, expired))
		require.NoError(t, ctx.Err())
	})
	require.False(t, ms.snap.NeedsCatchup())
	ms.mountedStore().UnfenceFollower(stuckNodeTerm)
	require.False(t, assess(tbl).eligibleForStuck)
	require.False(t, ms.fencedRetry)
	require.Zero(t, ms.fencedRetryLSN)
}

func TestQueueCatchupRetryReplayAfterReadFault(t *testing.T) {
	n := newStuckWALNode(t, 5956)
	src := newStuckWALNode(t, 5957)
	sid := n.queues[0]
	tbl := n.tableFor(sid)
	require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
	ms := n.mounted(sid)
	store := ms.mountedStore()
	const limit = 10 * time.Minute
	assess := func() fencedShardAssessment {
		return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
	}

	n.installFrom(src, sid, func() {})
	failedLSN := store.AppliedLSN()
	require.NoError(t, src.writeShard(sid, false))
	require.NoError(t, src.wal().SealActiveSegment())
	readSuffix := func() error {
		return src.wal().ReplayShardRange(sid, failedLSN+1, 0, func(rec wal.Record) error {
			return ms.replica.applyCatchupBatchWithDrain(n.ctx, []wal.Record{rec}, failedLSN, nil)
		})
	}
	src.disks.walFS.InjectReadError(syscall.EIO, 1)
	require.ErrorIs(t, readSuffix(), syscall.EIO)
	ms.recordCatchupFailure()
	require.True(t, assess().eligibleForStuck)
	n.clk.Advance(limit / 2)

	// the same seed reproduces the snapshot and the WAL up to the read fault.
	n.installFrom(newStuckWALNode(t, 5957), sid, func() {
		require.Less(t, store.AppliedLSN(), failedLSN)
		require.Equal(t, limit/2, assess().fencedDur)
		ms.recordCatchupFailure()
	})
	require.Equal(t, failedLSN, store.AppliedLSN())
	require.Equal(t, limit/2, assess().fencedDur)
	require.NoError(t, readSuffix())
	_, durable, _, _ := store.WALState()
	require.Greater(t, durable, failedLSN)
	require.Equal(t, failedLSN, store.AppliedLSN())
	n.clk.Advance(limit / 2)
	expired := assess()
	require.Equal(t, "time", expired.triggerReason)

	// finish an in-flight apply while escalation waits for catchup to stop.
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	ms.catchupMu.Lock()
	ms.catchupCancel = cancel
	ms.catchupWG.Add(1)
	ms.catchupMu.Unlock()
	drained := make(chan error, 1)
	go func() {
		defer ms.catchupWG.Done()
		<-ctx.Done()
		drained <- ms.replica.drainCatchupOverlay(n.ctx, durable)
	}()
	n.heartbeat(sid)
	require.False(t, n.node.escalateStuckFencedShard(ms, expired))
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NoError(t, <-drained)
	require.False(t, n.wal().IsShardForgotten(sid))
	require.Equal(t, durable, store.AppliedLSN())
	require.Zero(t, assess().fencedDur)
	n.clk.Advance(limit)
	require.Equal(t, "time", assess().triggerReason)
}

func TestQueueCatchupRetryTimeoutWhileWaiting(t *testing.T) {
	for _, event := range []string{"failed_replay", "refenced", "refenced_after_cancel", "second_escalation"} {
		t.Run(event, func(t *testing.T) {
			n := newStuckWALNode(t, 5960)
			src := newStuckWALNode(t, 5961)
			sid := n.queues[0]
			tbl := n.tableFor(sid)
			require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
			ms := n.mounted(sid)
			store := ms.mountedStore()
			const limit = 10 * time.Second
			assess := func() fencedShardAssessment {
				return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
			}
			n.installFrom(src, sid, func() {})
			ms.recordCatchupFailure()
			n.clk.Advance(limit)
			n.heartbeat(sid)
			expired := assess()
			require.Equal(t, "time", expired.triggerReason)
			lsn := store.AppliedLSN()

			if event == "failed_replay" {
				floor, ok := n.node.WALCoordinator().EffectiveSafeLSN(sid)
				require.True(t, ok)
				require.NoError(t, src.writeShard(sid, false))
				require.NoError(t, src.wal().ReplayShardRange(sid, lsn+1, 0, func(rec wal.Record) error {
					return ms.replica.applyCatchupBatchWithDrain(n.ctx, []wal.Record{rec}, rec.LSN, nil)
				}))
				_, durable, _, _ := store.WALState()
				require.NoError(t, ms.replica.drainCatchupOverlay(n.ctx, durable))
				require.Greater(t, store.AppliedLSN(), lsn)
				ms.recordCatchupFailure()
				current, ok := n.node.WALCoordinator().EffectiveSafeLSN(sid)
				require.True(t, ok)
				require.Equal(t, floor, current)
				require.True(t, n.node.escalateStuckFencedShard(ms, expired))
				require.True(t, n.wal().IsShardForgotten(sid))
				return
			}

			if event == "second_escalation" {
				require.True(t, n.node.escalateStuckFencedShard(ms, assess()))
				n.installFrom(src, sid, func() {})
				require.Greater(t, store.AppliedLSN(), lsn)
			}
			ctx, cancel := context.WithCancel(n.ctx)
			defer cancel()
			ms.catchupMu.Lock()
			ms.catchupCancel = cancel
			ms.catchupMu.Unlock()

			// a new fence can start at the same LSN before reclaim takes
			// the lock or while it waits for the canceled catchup to exit.
			refence := func() error {
				store.UnfenceFollower(stuckNodeTerm)
				n.node.resetFencedTracking(ms)
				_, _, _, err := store.Fence()
				ms.recordCatchupFailure()
				return err
			}
			switch event {
			case "refenced":
				require.NoError(t, refence())
				require.Equal(t, lsn, store.AppliedLSN())
			case "refenced_after_cancel":
				ms.catchupWG.Add(1)
				done := make(chan error, 1)
				go func() {
					defer ms.catchupWG.Done()
					<-ctx.Done()
					done <- refence()
				}()
				require.False(t, n.node.escalateStuckFencedShard(ms, expired))
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.NoError(t, <-done)
				require.Equal(t, lsn, store.AppliedLSN())
			}
			require.False(t, assess().triggered)
			require.False(t, n.node.escalateStuckFencedShard(ms, expired))
			if event != "refenced_after_cancel" {
				require.NoError(t, ctx.Err())
			}
			require.False(t, ms.snap.NeedsCatchup())
			require.False(t, n.wal().IsShardForgotten(sid))
		})
	}
}

func TestQueueCatchupRetryPreservesFenceTime(t *testing.T) {
	n := newStuckWALNode(t, 5952)
	src := newStuckWALNode(t, 5953)
	sid := n.queues[0]
	tbl := n.tableFor(sid)
	require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
	ms := n.mounted(sid)
	const limit = 10 * time.Second
	assess := func() fencedShardAssessment {
		return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
	}

	n.installFrom(src, sid, func() {})
	ms.replica.Follower().SetNeedsCatchup(true)
	ms.recordCatchupFailure()
	require.True(t, assess().eligibleForStuck)
	first, registered := n.node.WALCoordinator().EffectiveSafeLSN(sid)
	require.True(t, registered)
	n.clk.Advance(limit / 2)
	require.NoError(t, ms.snap.WipeForInstall())
	require.False(t, assess().eligibleForStuck)
	ms.snap.AbortSnapshotInstall()

	n.installFrom(src, sid, func() {})
	ms.recordCatchupFailure()
	second, registered := n.node.WALCoordinator().EffectiveSafeLSN(sid)
	require.True(t, registered)
	require.Greater(t, second, first)
	require.False(t, assess().triggered)
	n.clk.Advance(limit / 2)
	n.heartbeat(sid)
	st := assess()
	require.Equal(t, limit, st.fencedDur)
	require.Equal(t, "time", st.triggerReason)
	n.disks.markerFault.Store(stuckMarkerWriteFault)
	require.False(t, n.node.escalateStuckFencedShard(ms, st))
	require.False(t, ms.snap.NeedsCatchup())
	require.False(t, n.wal().IsShardForgotten(sid))
	n.disks.markerFault.Store(stuckMarkerNoFault)
	st = assess()
	require.Equal(t, limit, st.fencedDur)
	require.True(t, n.node.escalateStuckFencedShard(ms, st))
	require.True(t, ms.snap.NeedsCatchup())
	require.True(t, n.wal().IsShardForgotten(sid))
	_, registered = n.node.WALCoordinator().EffectiveSafeLSN(sid)
	require.False(t, registered)
}

// TestNodeStuckFenceEscalationNeedsLivePrimary checks that a fenced follower
// outside InSync escalates only while its primary sends batches or
// heartbeats.  when the primary goes quiet for longer than the lease TTL, the
// follower keeps its WAL records, so the controller can still elect it if the
// primary failed.  when the heartbeats resume, it escalates at once.
func TestNodeStuckFenceEscalationNeedsLivePrimary(t *testing.T) {
	const escalateAfter = 10 * time.Second
	for _, tc := range []struct {
		name string
		// quiet stops the heartbeats of the primary before the time trigger.
		quiet bool
	}{
		{
			name: "heartbeats_arrive",
		},
		{
			name:  "heartbeats_stop_then_resume",
			quiet: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newStuckWALNode(t, 5951)
			stuck := n.runs[0]
			n.node.cfg.StuckFenceEscalateBytes = -1
			n.node.cfg.StuckFenceEscalateAfter = escalateAfter
			maxAge := max(n.tbl.LeaseTTL(), 2*defaultIdleHeartbeatInterval)
			step := maxAge / 4
			// the last heartbeat comes more than maxAge before the time trigger.
			stopAt := escalateAfter - maxAge - step

			require.NoError(t, n.writeRound(0, false))
			n.applyKV(0)
			require.NoError(t, n.wal().SealActiveSegment())
			require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
			_, _, _, err := n.mounted(stuck).mountedStore().Fence()
			require.NoError(t, err)
			_, durable, _, _ := n.mounted(stuck).mountedStore().WALState()

			// the primary n2 is ahead of the follower, so each heartbeat has an
			// LSN gap and the follower stays fenced.
			heartbeat := func() {
				t.Helper()
				payload := EncodeReplBatch(ReplBatchMsg{
					ShardID:            stuck,
					Epoch:              n.tbl.Shards[stuck].Epoch,
					Term:               stuckNodeTerm,
					PrevLSN:            durable + 100,
					LeaderCommittedLSN: durable + 100,
				})
				respID, resp, err := n.node.HandleRPC(n.ctx, MsgReplBatch, payload)
				require.NoError(t, err)
				require.Equal(t, MsgReplAck, respID)
				ack, err := DecodeReplAck(resp)
				require.NoError(t, err)
				require.False(t, ack.OK, "the follower must not apply a heartbeat with an LSN gap")
			}
			escalated := func() bool {
				return n.mounted(stuck).snap.NeedsCatchup()
			}

			heartbeat()
			_, err = n.node.ReclaimSharedWAL()
			require.NoError(t, err)
			fencedAt := n.clk.MonoNow()
			lastHeartbeat := fencedAt
			for n.clk.MonoNow()-fencedAt < escalateAfter+2*maxAge {
				n.clk.Advance(step)
				if !tc.quiet || n.clk.MonoNow()-fencedAt <= stopAt {
					heartbeat()
					lastHeartbeat = n.clk.MonoNow()
				}
				_, err = n.node.ReclaimSharedWAL()
				require.NoError(t, err)
				if escalated() {
					require.GreaterOrEqual(t, n.clk.MonoNow()-fencedAt, escalateAfter, "the follower escalated before the time trigger")
					break
				}
			}
			if !tc.quiet {
				require.True(t, escalated(), "a fenced follower that hears from its primary must escalate after %s", escalateAfter)
				require.True(t, n.wal().IsShardForgotten(stuck), "an escalated shard must be forgotten in wal.ckpt")
				return
			}
			require.False(t, escalated(),
				"a fenced follower must not escalate when its primary has sent nothing for %s (bound %s)",
				n.clk.MonoNow()-lastHeartbeat, maxAge)
			require.False(t, n.wal().IsShardForgotten(stuck), "a follower with a quiet primary must keep its WAL records")
			require.True(t, n.mounted(stuck).stuckFenced.Load(), "the time trigger must still fire")

			// the primary sends again.  the next reclaim escalates the follower
			// without a new wait for the time trigger.
			heartbeat()
			_, err = n.node.ReclaimSharedWAL()
			require.NoError(t, err)
			require.True(t, escalated(), "a fenced follower must escalate once its primary sends again")
			require.True(t, n.mounted(stuck).replica.NeedsCatchup())
			require.True(t, n.wal().IsShardForgotten(stuck), "an escalated shard must be forgotten in wal.ckpt")
		})
	}
}

// TestNodeStuckFenceByteTriggerIgnoresQuietPrimary checks that a fenced
// follower outside InSync that hears nothing from its primary escalates when
// its pinned WAL bytes pass the byte trigger.  the primary sent one record and
// went quiet before the commit, so the follower WAL floor stops at that
// record and the follower pins every later segment.  the WAL disk is capped
// at four times the node bound, so a follower that keeps its segments stops
// the writes of every healthy shard with ErrWALHalted.  the time trigger is off,
// not yet due, or already due while the primary is quiet.
func TestNodeStuckFenceByteTriggerIgnoresQuietPrimary(t *testing.T) {
	for _, kind := range stuckNodeKinds() {
		for _, tc := range []struct {
			name string
			// escalateAfter returns StuckFenceEscalateAfter for the contact
			// bound maxAge.
			escalateAfter func(maxAge time.Duration) time.Duration
			// due is true when the time trigger fires before the byte trigger.
			due bool
		}{
			{
				name:          "time_trigger_off",
				escalateAfter: func(time.Duration) time.Duration { return -1 },
			},
			{
				name:          "time_trigger_not_due",
				escalateAfter: func(time.Duration) time.Duration { return DefaultStuckFenceEscalateAfter },
			},
			{
				name:          "time_trigger_due",
				escalateAfter: func(maxAge time.Duration) time.Duration { return maxAge },
				due:           true,
			},
		} {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				n := newStuckWALNode(t, 5961)
				stuck := kind.shard(n)
				maxAge := max(n.tbl.LeaseTTL(), 2*defaultIdleHeartbeatInterval)
				escalateAfter := tc.escalateAfter(maxAge)
				n.node.cfg.StuckFenceEscalateAfter = escalateAfter
				bound, rounds := stuckNodeBound(n, kind.kind)
				n.disks.walFS.SetCapacityLimit(4 * bound)

				require.NoError(t, n.writeRound(0, false))
				n.applyKV(0)
				require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
				store := n.mounted(stuck).mountedStore()
				_, _, _, err := store.Fence()
				require.NoError(t, err)
				pending := appendUncommittedRecord(t, n.wal(), store, stuck)
				n.heartbeat(stuck)
				_, err = n.node.ReclaimSharedWAL()
				require.NoError(t, err)
				fencedAt := n.clk.MonoNow()
				floor, registered := n.node.WALCoordinator().EffectiveSafeLSN(stuck)
				require.True(t, registered)
				require.LessOrEqual(t, floor, pending, "fenced follower %d moved its WAL floor past a record that is not committed", stuck)

				// the primary goes quiet for longer than the contact bound.
				n.quiet = true
				n.clk.Advance(maxAge + stuckNodeRoundStep)
				_, err = n.node.ReclaimSharedWAL()
				require.NoError(t, err)
				require.False(t, n.mounted(stuck).replica.heardFromPrimary(stuckNodeTerm, n.clk.MonoNow(), maxAge))
				require.False(t, n.mounted(stuck).snap.NeedsCatchup(),
					"a follower below the byte trigger must not escalate while its primary is quiet")
				require.Equal(t, tc.due, n.mounted(stuck).stuckFenced.Load(),
					"only a due time trigger can fire below the byte trigger")

				reclaimedBefore := n.wal().Stats().ReclaimedSegments
				n.maxDisk = 0
				n.churn(stuck, rounds, bound)
				require.False(t, n.mounted(stuck).replica.heardFromPrimary(stuckNodeTerm, n.clk.MonoNow(), maxAge))
				if !tc.due && escalateAfter > 0 {
					require.Less(t, n.clk.MonoNow()-fencedAt, escalateAfter, "the time trigger must not be due")
				}
				require.LessOrEqual(t, n.maxDisk, bound,
					"node WAL grew past the bound while %s shard %d is fenced and its primary is quiet", kind.name, stuck)
				require.True(t, n.mounted(stuck).snap.NeedsCatchup(),
					"the byte trigger must escalate a fenced follower with a quiet primary")
				require.True(t, n.mounted(stuck).replica.NeedsCatchup())
				require.True(t, n.wal().IsShardForgotten(stuck), "an escalated shard must be forgotten in wal.ckpt")
				require.GreaterOrEqual(t, n.wal().Stats().ReclaimedSegments-reclaimedBefore, int64(rounds/2),
					"ReclaimSharedWAL did not free the segments of the escalated shard")
			})
		}
	}
}

// TestNodeSharedWALFencedInSyncFollowerShrinkAndRecover checks how a 2-node
// RF=2 cluster removes a stuck follower and lets it rejoin.
//
//  1. ShardReport.Stuck round-trips cleanly over JSON/RPC wire encoding.
//  2. A fenced InSync follower with a durable record above its commit point
//     moves its WAL floor only up to that record.  when it hits the stuck
//     trigger it reports Stuck=true and does NOT escalate locally while still
//     in InSync.
//  3. Controller observes Stuck=true with len(InSync) > 1 and healthy primary,
//     and proposes CmdShrinkInSync.
//  4. Once the follower observes removal from InSync, local escalation
//     writes durable install.inprogress, latches NeedsCatchup, forgets the
//     shard, reclaims pinned WAL segments, catches up via snapshot from the
//     primary, and rejoins InSync with all data intact.
func TestNodeSharedWALFencedInSyncFollowerShrinkAndRecover(t *testing.T) {
	// Verify wire round-trip of ShardReport.Stuck.
	wireRep := NodeReport{
		NodeID: "n2",
		BootID: "n2-boot",
		Shards: map[uint32]ShardReport{
			1: {ShardID: 1, Role: "follower", Term: 1, Stuck: true},
		},
	}
	raw, err := EncodeReportReq(wireRep)
	require.NoError(t, err)
	decoded, err := DecodeReportReq(raw)
	require.NoError(t, err)
	require.True(t, decoded.Shards[1].Stuck, "ShardReport.Stuck must survive wire encode/decode")

	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC))
	rng := sim.NewRand(6101)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })

	transport := NewMemTransport(clk)
	for _, id := range []string{"n1", "n2"} {
		_, err := coord.Propose(ctx, Command{
			Type: CmdRegisterNode,
			Node: NodeRow{
				ID:     id,
				Addr:   id,
				AZ:     "az-" + id,
				BootID: id + "-boot-1",
				Voter:  true,
			},
		})
		require.NoError(t, err)
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            2,
		NumRunShards:  2,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	// Ensure deterministic primary=n1, replicas=[n1,n2], inSync=[n1,n2] for every shard.
	for _, sid := range slices.Sorted(maps.Keys(tbl.Shards)) {
		sr := tbl.Shards[sid]
		if sr.Primary != "n1" {
			tbl, err = coord.Propose(ctx, Command{
				Type:            CmdElectPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    sr.Term,
				NodeID:          "n1",
				CandidateBootID: "n1-boot-1",
				CandidateTerm:   sr.MinCommittedTerm,
				NewInSync:       []string{"n1", "n2"},
			})
			require.NoError(t, err)
		}
	}

	allShards := slices.Sorted(maps.Keys(tbl.Shards))
	disks1 := newStuckNodeDisks(rng.Derive("n1"), allShards)
	disks2 := newStuckNodeDisks(rng.Derive("n2"), allShards)

	makeNode := func(id string, d *stuckNodeDisks) *Node {
		nd, err := NewNode(NodeConfig{
			NodeID:                  id,
			Addr:                    id,
			AZ:                      "az-" + id,
			BootID:                  id + "-boot-1",
			Voter:                   true,
			WALFS:                   d.walFS,
			WALSegmentBytes:         stuckNodeSegBytes,
			WALKeepReplayBytes:      0,
			DisableLZ4WAL:           true,
			ShardFSFactory:          d.shardFiles,
			IdemPebbleFS:            d.pebbleFS(d.idPebble),
			KVPebbleFS:              d.pebbleFS(d.kvPebble),
			Clock:                   clk,
			Coordinator:             coord,
			Transport:               transport.Client(id),
			KeyTTL:                  time.Hour,
			RunMaintInterval:        -1,
			KVSweepInterval:         time.Hour,
			AckTimeout:              30 * time.Second,
			StuckFenceEscalateBytes: -1,
			StuckFenceEscalateAfter: 10 * time.Second,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(8 << 20),
				engine.WithMaxRuns(1024),
			},
		})
		require.NoError(t, err)
		transport.Register(id, nd.HandleRPC)
		t.Cleanup(func() { _ = nd.Close() })
		return nd
	}

	n1 := makeNode("n1", disks1)
	n2 := makeNode("n2", disks2)
	sid := tbl.RunShardIDs[0]
	healthyRun := tbl.RunShardIDs[1]

	ctrl := NewController(coord, ControllerConfig{
		Clock: clk,
		PrimaryShrinkFunc: func(ctx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			if primaryNodeID == "n1" {
				return n1.Replica(shardID).ProposeShrinkMember(ctx, targetNodeID, expectedTerm, expectedEpoch)
			}
			return n2.Replica(shardID).ProposeShrinkMember(ctx, targetNodeID, expectedTerm, expectedEpoch)
		},
	})

	// Wait for n1 to confirm term barriers on ALL shards with n2 and open as primary.
	require.Eventually(t, func() bool {
		clk.Advance(50 * time.Millisecond)
		cur := coord.Table()
		_ = n1.ReconcileTable(ctx, cur)
		_ = n2.ReconcileTable(ctx, cur)
		_, _ = n1.SendReport(ctx)
		_, _ = n2.SendReport(ctx)
		cur = coord.Table()
		for _, id := range allShards {
			sr := cur.Shards[id]
			if sr.Primary != "n1" || sr.MinCommittedTerm != sr.Term || !slices.Contains(sr.InSync, "n2") || !n1.Replica(id).IsOpen() {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)

	// Write committed runs on primary n1 (replicated to n2).
	var created []ulid.ULID
	for i := range 4 {
		id := ulid.MustNew(uint64(clk.NowMS()+int64(i)), bytes.NewReader(rng.Bytes(10)))
		_, err := n1.Engine(sid).CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id},
			Events: [][]byte{rng.Bytes(stuckNodeBlobBytes)},
		})
		require.NoError(t, err)
		created = append(created, id)
	}
	// n2 flushes the committed runs, so they do not keep its WAL floor down.
	for _, id := range created {
		require.Eventually(t, func() bool {
			_ = n2.Engine(sid).FlushPendingReplicated()
			return n2.Engine(sid).FlushRun(id) == nil
		}, 5*time.Second, 10*time.Millisecond)
	}
	// Also write enough on healthyRun to produce additional sealed segments on n2.
	var healthyCreated []ulid.ULID
	for i := range 10 {
		id := ulid.MustNew(uint64(clk.NowMS()+100+int64(i)), bytes.NewReader(rng.Bytes(10)))
		_, err := n1.Engine(healthyRun).CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id},
			Events: [][]byte{rng.Bytes(stuckNodeBlobBytes)},
		})
		require.NoError(t, err)
		healthyCreated = append(healthyCreated, id)
	}
	// Ensure n2 has received and applied the replicated commits before flushing.
	require.NoError(t, n2.Engine(healthyRun).FlushPendingReplicated())
	for _, id := range healthyCreated {
		require.Eventually(t, func() bool {
			_ = n2.Engine(healthyRun).FlushPendingReplicated()
			return n2.Engine(healthyRun).FlushRun(id) == nil
		}, 5*time.Second, 10*time.Millisecond)
	}

	// Ensure n2 has reconciled the latest table version BEFORE fencing sid so
	// subsequent SendReport replies do not trigger an async ReconcileTable that
	// unfences the simulated stuck follower.
	latestTbl := coord.Table()
	require.NoError(t, n1.ReconcileTable(ctx, latestTbl))
	require.NoError(t, n2.ReconcileTable(ctx, latestTbl))
	_, err = n1.SendReport(ctx)
	require.NoError(t, err)
	_, err = n2.SendReport(ctx)
	require.NoError(t, err)

	// Partition replication traffic between n1 and n2 while both still report
	// to the coordinator, then fence n2 on sid (simulating a fenced InSync
	// follower whose replication/catchup stream cannot make progress).
	transport.Partition("n1", "n2")
	n2.mu.RLock()
	ms2 := n2.replicas[sid]
	n2.mu.RUnlock()
	store2 := ms2.mountedStore()
	_, _, _, err = store2.Fence()
	require.NoError(t, err)
	// n2 contains a durable record of sid above its commit point, as a
	// follower does when the commit of a record it received never arrives.
	// the sealed segment with that record must stay until n2 escalates.
	pendingLSN := appendUncommittedRecord(t, n2.WALCoordinator().WAL(), store2, sid)
	require.NoError(t, n2.WALCoordinator().WAL().SealActiveSegment())

	// the fenced follower checkpoints its applied records and moves its WAL
	// floor up to the pending record.  this first pass also starts the
	// fenced-since timer.
	_, err = n2.ReclaimSharedWAL()
	require.NoError(t, err)
	floor, registered := n2.WALCoordinator().EffectiveSafeLSN(sid)
	require.True(t, registered)
	require.Equal(t, pendingLSN, floor, "n2 must move its WAL floor of shard %d to the record above its commit point", sid)

	// advance past StuckFenceEscalateAfter (10s) in lease-preserving steps so
	// n1 keeps its primary lease live.
	_, err = n1.SendReport(ctx)
	require.NoError(t, err)
	_, err = n2.SendReport(ctx)
	require.NoError(t, err)
	require.False(t, coord.LatestReports()["n2"].Report.Shards[sid].Stuck)

	for range 22 {
		clk.Advance(500 * time.Millisecond)
		_, err = n1.SendReport(ctx)
		require.NoError(t, err)
		_, err = n2.SendReport(ctx)
		require.NoError(t, err)
	}
	require.True(t, ms2.mountedStore().IsFenced(), "n2 shard %d must still be fenced", sid)
	_, err = n2.ReclaimSharedWAL()
	require.NoError(t, err)
	floor, _ = n2.WALCoordinator().EffectiveSafeLSN(sid)
	require.Equal(t, pendingLSN, floor, "n2 moved its WAL floor of shard %d past a record that is not committed", sid)

	// While still in InSync: MUST report Stuck=true and MUST NOT locally escalate!
	require.True(t, coord.LatestReports()["n2"].Report.Shards[sid].Stuck,
		"fenced InSync follower must report ShardReport.Stuck=true")
	require.False(t, ms2.snap.NeedsCatchup(),
		"Design A1 MUST NOT locally escalate while follower is still in InSync")
	require.False(t, n2.WALCoordinator().WAL().IsShardForgotten(sid),
		"InSync follower must not be forgotten before controller shrinks InSync")

	// Controller step shrinks stuck n2 out of InSync.
	require.NoError(t, ctrl.Step(ctx))
	afterShrink := coord.Table()
	require.Equal(t, []string{"n1"}, afterShrink.Shards[sid].InSync,
		"controller must shrink stuck InSync follower out of InSync")

	// n2 observes removal from InSync in ReconcileTable and escalates locally,
	// persists durable install.inprogress, forgets shard, reclaims pinned WAL,
	// and kicks off snapshot catchup!
	require.NoError(t, n1.ReconcileTable(ctx, afterShrink))
	// the partition drops the heartbeats of n1.  n2 records one, as it does
	// from a live primary whose records it cannot apply, or it does not
	// escalate.
	ms2.replica.notePrimaryContact(afterShrink.Shards[sid].Term)
	require.NoError(t, n2.ReconcileTable(ctx, afterShrink))
	require.True(t, ms2.snap.NeedsCatchup() || n2.metrics.stuckFencedEscalations.Load() >= 1,
		"n2 must escalate once shrunk out of InSync")
	require.GreaterOrEqual(t, n2.metrics.stuckFencedEscalations.Load(), uint64(1))

	// Reclaim frees the previously pinned sealed WAL segments on n2 while
	// still partitioned from n1.
	reclaimed, err := n2.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Greater(t, reclaimed, 0, "pinned sealed WAL segments must be reclaimed after A1 escalation")

	// Heal the n1 <-> n2 link so background snapshot catchup completes and
	// primary n1 expands n2 back into InSync.
	transport.Heal("n1", "n2")
	require.Eventually(t, func() bool {
		clk.Advance(200 * time.Millisecond)
		_, _ = n1.SendReport(ctx)
		_, _ = n2.SendReport(ctx)
		cur := coord.Table()
		_ = n1.ReconcileTable(ctx, cur)
		_ = n2.ReconcileTable(ctx, cur)
		return slices.Contains(cur.Shards[sid].InSync, "n2") && !ms2.replica.NeedsCatchup()
	}, 10*time.Second, 20*time.Millisecond, "recovered follower must catch up and rejoin InSync")

	// Verify n2 recovered all committed records written on n1.
	for _, id := range created {
		ok, err := n2.Engine(sid).RecordExists(ctx, id)
		require.NoError(t, err)
		require.True(t, ok, "recovered follower missing run %s", id)
	}
}

// TestNodeSharedWALFencedEscalationSafetyExclusions checks which replicas
// keep their WAL records during follower escalation and removal.
//
//  1. A serving primary (even if fenced past byte and time triggers).
//  2. A shard with no primary or with node in PreBarrierInSync / Expanding.
//  3. The sole remaining InSync member (len(InSync) == 1).
//  4. An InSync follower when the primary does not cover CommittedLSN.
func TestNodeSharedWALFencedEscalationSafetyExclusions(t *testing.T) {
	ctx := context.Background()
	n := newStuckWALNode(t, 6201)
	sid := n.runs[0]
	n.node.cfg.StuckFenceEscalateBytes = stuckNodeSegBytes
	n.node.cfg.StuckFenceEscalateAfter = 5 * time.Second

	require.NoError(t, n.writeRound(0, false))
	n.applyKV(0)
	require.NoError(t, n.wal().SealActiveSegment())
	// Fence primary sid and advance past both byte & time bounds.
	_, _, _, err := n.mounted(sid).mountedStore().Fence()
	require.NoError(t, err)
	n.clk.Advance(time.Minute)
	_, err = n.node.ReclaimSharedWAL()
	require.NoError(t, err)
	require.False(t, n.mounted(sid).snap.NeedsCatchup(), "primary must NEVER escalate")
	require.False(t, n.wal().IsShardForgotten(sid), "primary must NEVER be forgotten")
	require.False(t, n.mounted(sid).stuckFenced.Load(), "primary must NEVER report Stuck")

	// keep PreBarrierInSync and Expanding members out of local escalation.
	for _, tc := range []struct {
		name  string
		setup func(sr *ShardRow)
	}{
		{
			name: "in_sync",
			setup: func(sr *ShardRow) {
				sr.Primary = "n2"
				sr.Replicas = []string{"n2", "n1"}
				sr.InSync = []string{"n2", "n1"}
			},
		},
		{
			name: "pre_barrier_in_sync",
			setup: func(sr *ShardRow) {
				sr.Primary = "n2"
				sr.Replicas = []string{"n2", "n1"}
				sr.InSync = []string{"n2"}
				sr.PreBarrierInSync = []string{"n1"}
			},
		},
		{
			name: "expanding",
			setup: func(sr *ShardRow) {
				sr.Primary = "n2"
				sr.Replicas = []string{"n2", "n1"}
				sr.InSync = []string{"n2"}
				sr.Expanding = []string{"n1"}
			},
		},
		{
			name: "no_primary",
			setup: func(sr *ShardRow) {
				sr.Primary = ""
				sr.Replicas = []string{"n1"}
				sr.InSync = []string{"n1"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl := n.tbl.Clone()
			tbl.Version += 10
			sr := tbl.Shards[sid]
			tc.setup(&sr)
			tbl.Shards[sid] = sr
			n.node.advanceTable(tbl, true)
			n.clk.Advance(time.Minute)
			n.heartbeat(sid)
			_, err := n.node.ReclaimSharedWAL()
			require.NoError(t, err)
			require.False(t, n.mounted(sid).snap.NeedsCatchup(), "%s must NOT locally escalate", tc.name)
			require.False(t, n.wal().IsShardForgotten(sid), "%s must NOT be forgotten", tc.name)
		})
	}

	// Controller exclusions: never shrink sole InSync member, primary, or when
	// primary lacks commit coverage.
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC))
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{Clock: clk, LeaderID: "n1", LeaderAddr: "n1"})
	t.Cleanup(func() { _ = coord.Close() })
	for _, id := range []string{"n1", "n2"} {
		_, err := coord.Propose(ctx, Command{
			Type: CmdRegisterNode,
			Node: NodeRow{ID: id, Addr: id, AZ: "az-" + id, BootID: id + "-b1", Voter: true},
		})
		require.NoError(t, err)
	}
	tbl, err := coord.Propose(ctx, Command{Type: CmdInit, RF: 2, NumRunShards: 1})
	require.NoError(t, err)
	s0 := tbl.RunShardIDs[0]
	sr := tbl.Shards[s0]
	if sr.Term == 0 {
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         s0,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          "n1",
			CandidateBootID: "n1-b1",
			CandidateTerm:   sr.MinCommittedTerm,
			NewInSync:       []string{"n1", "n2"},
		})
		require.NoError(t, err)
		sr = tbl.Shards[s0]
	}
	tbl, err = coord.Propose(ctx, Command{
		Type: CmdConfirmTermBarrier, ShardID: s0, ExpectedEpoch: sr.Epoch, ExpectedTerm: sr.Term,
		Term: sr.Term, ProposerNodeID: sr.Primary, ProposerBootID: sr.PrimaryBootID,
	})
	require.NoError(t, err)
	sr = tbl.Shards[s0]
	primary := sr.Primary
	follower := "n2"
	if primary == "n2" {
		follower = "n1"
	}

	// Report Stuck=true on follower, but primary DurableLSN < CommittedLSN -> must NOT shrink!
	_, err = coord.Report(ctx, NodeReport{
		NodeID: primary, BootID: primary + "-b1", SentMono: clk.MonoNow(),
		Shards: map[uint32]ShardReport{
			s0: {ShardID: s0, Role: "primary", Open: true, Term: sr.Term, DurableLSN: 5, CommittedLSN: 10},
		},
	})
	require.NoError(t, err)
	_, err = coord.Report(ctx, NodeReport{
		NodeID: follower, BootID: follower + "-b1", SentMono: clk.MonoNow(),
		Shards: map[uint32]ShardReport{
			s0: {ShardID: s0, Role: "follower", Term: sr.Term, Stuck: true},
		},
	})
	require.NoError(t, err)
	ctrl := NewController(coord, ControllerConfig{Clock: clk})
	require.NoError(t, ctrl.Step(ctx))
	require.Len(t, coord.Table().Shards[s0].InSync, 2, "must not shrink when primary does not cover CommittedLSN")

	// Shrink to sole InSync member (now primary covers CommittedLSN).
	_, err = coord.Report(ctx, NodeReport{
		NodeID: primary, BootID: primary + "-b1", SentMono: clk.MonoNow(),
		Shards: map[uint32]ShardReport{
			s0: {ShardID: s0, Role: "primary", Open: true, Term: sr.Term, DurableLSN: 10, CommittedLSN: 10},
		},
	})
	require.NoError(t, err)
	require.NoError(t, ctrl.Step(ctx))
	require.Equal(t, []string{primary}, coord.Table().Shards[s0].InSync)

	// Even if sole InSync primary reports Stuck=true, controller must NEVER shrink it.
	_, err = coord.Report(ctx, NodeReport{
		NodeID: primary, BootID: primary + "-b1", SentMono: clk.MonoNow(),
		Shards: map[uint32]ShardReport{
			s0: {ShardID: s0, Role: "primary", Open: true, Term: sr.Term, DurableLSN: 10, CommittedLSN: 10, Stuck: true},
		},
	})
	require.NoError(t, err)
	require.NoError(t, ctrl.Step(ctx))
	require.Equal(t, []string{primary}, coord.Table().Shards[s0].InSync, "sole InSync member must NEVER be shrunk")
}

// TestNodeStartupWALReclaimAcrossQuickRestarts checks startup reclaim.
// walReclaimLoop runs a reclaim pass right after initial
// ReconcileTable mounts local shards, so obsolete sealed WAL segments are
// reclaimed across quick restarts (<30s) without waiting for the 30s ticker.
func TestNodeStartupWALReclaimAcrossQuickRestarts(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC))
	rng := sim.NewRand(6301)

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })
	_, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n1", Addr: "n1", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	allShards := slices.Sorted(maps.Keys(tbl.Shards))
	disks := newStuckNodeDisks(rng, allShards)

	runSID := tbl.RunShardIDs[0]
	openAndStart := func(bootSeq int) *Node {
		bootID := fmt.Sprintf("n1-boot-%d", bootSeq)
		nd, err := NewNode(NodeConfig{
			NodeID:             "n1",
			Addr:               "n1",
			AZ:                 "az-a",
			BootID:             bootID,
			Voter:              true,
			WALFS:              disks.walFS,
			WALSegmentBytes:    stuckNodeSegBytes,
			WALKeepReplayBytes: 0,
			DisableLZ4WAL:      true,
			ShardFSFactory:     disks.shardFiles,
			IdemPebbleFS:       disks.pebbleFS(disks.idPebble),
			KVPebbleFS:         disks.pebbleFS(disks.kvPebble),
			Clock:              clk,
			Coordinator:        coord,
			KeyTTL:             time.Hour,
			RunMaintInterval:   -1,
			KVSweepInterval:    time.Hour,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(8 << 20),
				engine.WithMaxRuns(1024),
			},
		})
		require.NoError(t, err)
		require.NoError(t, nd.Start(ctx))
		// Promote any restarted RF=1 shard if needed via Controller.
		ctrl := NewController(coord, ControllerConfig{Clock: clk})
		for range 8 {
			clk.Advance(time.Second)
			_, _ = nd.SendReport(ctx)
			_ = ctrl.Step(ctx)
			_ = nd.ReconcileTable(ctx, coord.Table())
			_, _ = nd.SendReport(ctx)
		}
		// Wait for any asynchronous WaitLeaseBeforeOpen promotion goroutine to
		// complete and receive its lease grant without advancing SimClock any
		// further (keeping total elapsed sim time well below the 30s ticker).
		require.Eventually(t, func() bool {
			_, _ = nd.SendReport(ctx)
			_ = nd.ReconcileTable(ctx, coord.Table())
			rep := nd.Replica(runSID)
			return rep != nil && rep.IsOpen()
		}, 5*time.Second, 5*time.Millisecond, "boot %d: primary failed to open after lease wait", bootSeq)
		return nd
	}

	for restart := 1; restart <= 3; restart++ {
		nd := openAndStart(restart)
		require.Eventually(t, func() bool {
			return nd.Replica(runSID) != nil && nd.Replica(runSID).IsOpen()
		}, 5*time.Second, 10*time.Millisecond)

		// write and flush runs until two sealed WAL segments exist, without
		// advancing the SimClock.  a reclaim pass that a report of openAndStart
		// woke can free sealed segments while the writes run.
		for i := 0; i < 96 && nd.WALCoordinator().WAL().Stats().SealedSegments < 2; i++ {
			id := ulid.MustNew(uint64(clk.NowMS()+int64(restart*1000+i)), bytes.NewReader(rng.Bytes(10)))
			_, err := nd.Engine(runSID).CreateRecord(ctx, record.CreateRecordReq{
				ID:     id,
				Meta:   record.RecordMeta{ID: id},
				Events: [][]byte{rng.Bytes(stuckNodeBlobBytes)},
			})
			require.NoError(t, err)
			require.NoError(t, nd.Engine(runSID).FlushRun(id))
		}
		require.GreaterOrEqual(t, nd.WALCoordinator().WAL().Stats().SealedSegments, 2,
			"restart %d should produce sealed WAL segments before closing", restart)
		require.NoError(t, nd.Close())

		// Quick restart: advance clock by only 2 seconds before opening (well
		// under the 30s periodic walReclaimLoop tick; openAndStart advances 8s
		// total to satisfy WaitLeaseBeforeOpen without ever reaching 30s).
		clk.Advance(2 * time.Second)
		reopened := openAndStart(restart*10 + 1)
		require.True(t, reopened.Replica(runSID).IsOpen(), "restarted primary must be open")
		// Do NOT advance clock by 30s and do NOT call ReclaimSharedWAL manually:
		// walReclaimLoop's startup/unfence pass must reclaim obsolete sealed segments!
		require.Eventually(t, func() bool {
			return reopened.WALCoordinator().WAL().Stats().ReclaimedSegments > 0
		}, 5*time.Second, 10*time.Millisecond,
			"restart %d: startup WAL reclaim did not free obsolete sealed segments without waiting 30s", restart)
		require.NoError(t, reopened.Close())
		clk.Advance(2 * time.Second)
	}
}

// TestNodeParallelMountPreReservesRunIndexBudget checks that mountShardsParallel
// reserves each planned Run shard's initial RunIndex
// footprint from n.runIndexBudget BEFORE launching workers, so an early shard
// whose cold/WAL recovery grows its RunIndex cannot starve sibling Run shards'
// initial RunIndex allocations.
func TestNodeParallelMountPreReservesRunIndexBudget(t *testing.T) {
	const (
		numShards   = 4
		numSprigs   = 2
		initialRuns = 16
	)
	perShardInit, err := engine.EstimateInitialRunIndexBytes(0, initialRuns, numSprigs)
	require.NoError(t, err)
	require.Greater(t, perShardInit, int64(0))

	// Budget contains all 4 shards' initial allocations PLUS room for only 1 sprig
	// doubling (~perShardInit). Without upfront pre-reservation, Shard 1
	// recovering >100 runs would grow its sprigs to consume >3*perShardInit,
	// starving Shards 2..4 of their initial perShardInit allocation!
	budgetBytes := int64(numShards)*perShardInit + perShardInit

	for _, concurrency := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", concurrency), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 7, 4, 0, 0, 0, time.UTC))
			rng := sim.NewRand(6401)
			coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{Clock: clk, LeaderID: "n1", LeaderAddr: "n1"})
			t.Cleanup(func() { _ = coord.Close() })
			_, err := coord.Propose(ctx, Command{
				Type: CmdRegisterNode,
				Node: NodeRow{ID: "n1", Addr: "n1", AZ: "az-a", BootID: "n1-b1", Voter: true},
			})
			require.NoError(t, err)
			tbl, err := coord.Propose(ctx, Command{
				Type:         CmdInit,
				RF:           1,
				NumRunShards: numShards,
			})
			require.NoError(t, err)
			tbl = tbl.Clone()
			tbl.Version++
			for sid, sr := range tbl.Shards {
				sr.Primary = "n1"
				sr.PrimaryBootID = "n1-b1"
				sr.Replicas = []string{"n1"}
				sr.InSync = []string{"n1"}
				sr.Term = 1
				sr.MinCommittedTerm = 1
				sr.Epoch = 1
				tbl.Shards[sid] = sr
			}
			shardIDs := slices.Sorted(maps.Keys(tbl.Shards))
			disks := newStuckNodeDisks(rng, shardIDs)

			// First boot with generous budget: populate shard 1 with enough runs
			// that recovering it grows both sprigs multiple times.
			seedNode, err := NewNode(NodeConfig{
				NodeID:              "n1",
				Addr:                "n1",
				AZ:                  "az-a",
				BootID:              "n1-b1",
				Voter:               true,
				WALFS:               disks.walFS,
				WALSegmentBytes:     1 << 20,
				DisableLZ4WAL:       true,
				ShardFSFactory:      disks.shardFiles,
				Clock:               clk,
				KeyTTL:              time.Hour,
				RunMaintInterval:    -1,
				RunIndexBudgetBytes: budgetBytes * 16,
				EngineOpts: []engine.Option{
					engine.WithArenaBytes(8 << 20),
					engine.WithNumSprigs(numSprigs),
					engine.WithInitialMaxRuns(initialRuns),
				},
			})
			require.NoError(t, err)
			for _, sid := range shardIDs {
				_, err = seedNode.WALCoordinator().WAL().AppendTermBarrier(sid, 1, 0, 0)
				require.NoError(t, err)
			}
			require.NoError(t, seedNode.ReconcileTable(ctx, tbl))
			for _, sid := range shardIDs {
				seedNode.Replica(sid).OnReportAckTagged(1, 1, clk.MonoNow(), stuckNodeLeaseTTL, clk.NowMS())
			}
			heavyShard := shardIDs[0]
			for i := range 64 {
				id := ulid.MustNew(uint64(clk.NowMS()+int64(i)), bytes.NewReader(rng.Bytes(10)))
				_, err := seedNode.Engine(heavyShard).CreateRecord(ctx, record.CreateRecordReq{
					ID:     id,
					Meta:   record.RecordMeta{ID: id},
					Events: [][]byte{[]byte("payload")},
				})
				require.NoError(t, err)
			}
			require.NoError(t, seedNode.Close())

			// Restart with tight budgetBytes: pre-reservation MUST ensure all 4
			// Run shards reserve their initial footprint cleanly without
			// heavyShard starving shards 2..4!
			reopened, err := NewNode(NodeConfig{
				NodeID:              "n1",
				Addr:                "n1",
				AZ:                  "az-a",
				BootID:              "n1-b2",
				Voter:               true,
				WALFS:               disks.walFS,
				WALSegmentBytes:     1 << 20,
				DisableLZ4WAL:       true,
				ShardFSFactory:      disks.shardFiles,
				Clock:               clk,
				KeyTTL:              time.Hour,
				RunMaintInterval:    -1,
				MountConcurrency:    concurrency,
				RunIndexBudgetBytes: budgetBytes,
				EngineOpts: []engine.Option{
					engine.WithArenaBytes(8 << 20),
					engine.WithNumSprigs(numSprigs),
					engine.WithInitialMaxRuns(initialRuns),
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })

			// Reconcile mounts all 4 shards via mountShardsParallel. Both
			// heavyShard (via replay overdraft) and all 3 sibling Run shards
			// (via atomic WithPreReservedRunIndexBytes handoff) MUST mount cleanly!
			require.NoError(t, reopened.ReconcileTable(ctx, tbl))
			require.NotNil(t, reopened.Engine(heavyShard),
				"heavy Run shard %d must mount cleanly via replay overdraft", heavyShard)
			for _, sid := range shardIDs[1:] {
				require.NotNil(t, reopened.Engine(sid),
					"sibling Run shard %d must mount cleanly via initial budget pre-reservation", sid)
			}
			// Verify no pre-reserved bytes were leaked in RunIndexBudget.
			var sumAllocated int64
			for _, sid := range shardIDs {
				if eng := reopened.Engine(sid); eng != nil {
					sumAllocated += eng.IndexStats().AllocatedBytes
				}
			}
			require.Equal(t, sumAllocated, reopened.RunIndexBudget().UsedBytes(),
				"RunIndexBudget.UsedBytes must equal mounted engines' allocated bytes (zero leak)")

			// verify RunIndex overdraft debug fields and metrics export cleanly.
			status := reopened.Status()
			require.Equal(t, reopened.RunIndexBudget().ReplayOverdrafts(), status.RunIndexReplayOverdrafts)
			require.Equal(t, reopened.RunIndexBudget().OverdraftBytes(), status.RunIndexOverdraftBytes)
			require.Equal(t, reopened.RunIndexBudget().PeakOverdraftBytes(), status.RunIndexPeakOverdraftBytes)
			reopened.FlushMetrics(ctx, true)
			reopened.FlushMetrics(ctx, false)
		})
	}
}

// EscalateStuckFenced writes install.inprogress so a restart cannot reopen
// the shard from an old idem.snap that matches the WAL reset record.
func TestNodeSharedWALNonPebbleIdemEscalateSurvivesCrashRestart(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7701)

	walFS := sim.NewSimFS(rng.Derive("wal"))
	snapFS := sim.NewSimFS(rng.Derive("idem-snap"))
	const shardID = uint32(11)

	openStack := func() (*wal.WAL, *wal.NodeWALCoordinator, *IdemStore) {
		w, err := wal.Open(walFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(stuckNodeSegBytes),
			wal.WithLZ4(false),
		)
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:        shardID,
			Clock:          clk,
			WALCoord:       coord,
			SnapFS:         snapFS,
			DefaultTTL:     time.Hour,
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, err)
		return w, coord, idem
	}

	// Build a valid idempotency snapshot payload from a temporary in-memory
	// source store and restore it into idem1 so idem.snap exists and matches
	// the WAL reset anchor (the exact condition where non-Pebble
	// rebuildFromWAL used to clear install.inprogress when RegisterShard had
	// already cleared wal.IsShardForgotten).
	srcIdem, err := NewIdemStore(IdemStoreConfig{
		ShardID:    shardID,
		Clock:      clk,
		DefaultTTL: time.Hour,
	})
	require.NoError(t, err)
	id := ulid.MustNew(uint64(clk.NowMS()), bytes.NewReader(rng.Bytes(10)))
	_, _, err = srcIdem.Claim(ctx, "acct-1", "k-1", id, time.Hour)
	require.NoError(t, err)
	snapPayload, err := srcIdem.Snapshot()
	require.NoError(t, err)
	require.NoError(t, srcIdem.Close())

	w1, coord1, idem1 := openStack()
	require.NoError(t, idem1.Restore(snapPayload, 1, 1, 0x1234))
	require.False(t, idem1.NeedsCatchup())

	// Fence the follower and escalate it as stuck.
	_, _, _, err = idem1.Fence()
	require.NoError(t, err)
	require.True(t, idem1.IsFenced())

	escalated, err := idem1.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated, "first EscalateStuckFenced must report false->true transition")
	require.True(t, idem1.NeedsCatchup())
	require.True(t, w1.IsShardForgotten(shardID))

	// Repeated EscalateStuckFenced must deduplicate cleanly.
	escalatedAgain, err := idem1.EscalateStuckFenced()
	require.NoError(t, err)
	require.False(t, escalatedAgain, "second EscalateStuckFenced must not double-count transition")

	// Unfence must refuse while NeedsCatchup is latched.
	idem1.Unfence(2)
	require.True(t, idem1.IsFenced(), "Unfence must refuse while NeedsCatchup is latched")

	// Simulate sudden crash (drop unsynced data) and restart without calling Close.
	_ = idem1.Close()
	_ = coord1.Close()
	walFS.Crash(sim.PowerLossDropAll)
	snapFS.Crash(sim.PowerLossDropAll)

	w2, coord2, idem2 := openStack()
	defer func() {
		_ = idem2.Close()
		_ = coord2.Close()
	}()

	require.True(t, idem2.NeedsCatchup(),
		"reopened non-Pebble IdemStore must preserve NeedsCatchup after stuck-fenced escalation")
	marked, err := engine.HasInstallMarker(snapFS)
	require.NoError(t, err)
	require.True(t, marked, "install.inprogress marker must remain on disk after restart")
	require.True(t, w2.IsShardForgotten(shardID),
		"reopened escalated IdemStore must remain forgotten in shared WAL until catchup restores it")
	idem2.Unfence(3)
	require.True(t, idem2.IsFenced(), "Unfence must still refuse on reopened escalated IdemStore")
}

// a shard that needs catchup cannot serve writes.  promotion and catchup
// must not reopen it after EscalateStuckFenced removes it from WAL retention.
func TestNodeSharedWALEscalateRaceWithPromotionAndCatchup(t *testing.T) {
	t.Run("race_with_promotion", func(t *testing.T) {
		ctx := context.Background()
		for iter := range 12 {
			clk := sim.NewSimClock(time.Date(2026, 12, 7, 6, 0, 0, 0, time.UTC))
			rng := sim.NewRand(uint64(8100 + iter))
			const shardID = uint32(1)
			disks := newStuckNodeDisks(rng, []uint32{shardID})

			w, err := wal.Open(disks.walFS,
				wal.WithClock(clk),
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(stuckNodeSegBytes),
				wal.WithLZ4(false),
			)
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)

			eng, err := engine.New(
				engine.WithShardID(shardID),
				engine.WithClock(clk),
				engine.WithSharedWAL(walCoord),
				engine.WithColdStore(disks.shardFS[shardID][0]),
				engine.WithCommitTracking(true),
				engine.WithStartFenced(true),
				engine.WithKeyTTL(time.Hour),
				engine.WithArenaBytes(4<<20),
				engine.WithMaxRuns(256),
			)
			require.NoError(t, err)

			rep, err := NewReplica(ReplicaConfig{
				ShardID:  shardID,
				Kind:     ShardKindRun,
				NodeID:   "n1",
				BootID:   "n1-b1",
				SelfAddr: "n1",
				Clock:    clk,
				WALCoord: walCoord,
				Engine:   eng,
			})
			require.NoError(t, err)

			tbl := NewTable()
			tbl.Version = 1
			tbl.RF = 1
			tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: "n1", BootID: "n1-b1", Voter: true}
			tbl.Shards[shardID] = ShardRow{
				ShardID:          shardID,
				Kind:             ShardKindRun,
				Replicas:         []string{"n1"},
				InSync:           []string{"n1"},
				Primary:          "n1",
				PrimaryBootID:    "n1-b1",
				Term:             1,
				MinCommittedTerm: 1,
				Epoch:            1,
			}

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = rep.ApplyTable(ctx, tbl)
			}()
			go func() {
				defer wg.Done()
				_, _ = eng.EscalateStuckFenced()
			}()
			wg.Wait()

			// Core fenced follower escalation safety invariant: NEVER both serving/unfenced AND
			// escalated/forgotten!
			if rep.Mode() == ModePrimary || !eng.IsFenced() {
				require.False(t, eng.NeedsCatchup(),
					"iter %d: serving/unfenced primary must never have NeedsCatchup=true", iter)
				require.False(t, w.IsShardForgotten(shardID),
					"iter %d: serving/unfenced primary must never be forgotten in shared WAL", iter)
			}
			if eng.NeedsCatchup() || w.IsShardForgotten(shardID) {
				require.NotEqual(t, ModePrimary, rep.Mode(),
					"iter %d: escalated/forgotten shard must never reach ModePrimary", iter)
				require.True(t, eng.IsFenced(),
					"iter %d: escalated/forgotten shard must stay fenced", iter)
			}

			rep.Stop()
			require.NoError(t, eng.Close())
			require.NoError(t, walCoord.Close())
		}
	})

	t.Run("race_with_promotion_queue", func(t *testing.T) {
		ctx := context.Background()
		for iter := range 12 {
			clk := sim.NewSimClock(time.Date(2026, 12, 7, 6, 5, 0, 0, time.UTC))
			rng := sim.NewRand(uint64(8120 + iter))
			const shardID = uint32(7)
			disks := newStuckNodeDisks(rng, []uint32{shardID})

			w, err := wal.Open(disks.walFS,
				wal.WithClock(clk),
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(stuckNodeSegBytes),
				wal.WithLZ4(false),
			)
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)

			coldStore, err := coldqueue.Open(coldqueue.Options{
				FS:     disks.shardFS[shardID][0],
				Clock:  clk,
				SyncIO: true,
			})
			require.NoError(t, err)

			qs, err := OpenQueueShard(QueueShardConfig{
				ShardID:        shardID,
				VShard:         coldqueue.VShardID(shardID),
				Clock:          clk,
				WALCoord:       walCoord,
				WAL:            w,
				ColdStore:      coldStore,
				ColdIndex:      queueengine.NewMemColdIndex(),
				StartFenced:    true,
				CommitTracking: true,
				DeferApply:     true,
			})
			require.NoError(t, err)

			rep, err := NewReplica(ReplicaConfig{
				ShardID:  shardID,
				Kind:     ShardKindQueue,
				NodeID:   "n1",
				BootID:   "n1-b1",
				SelfAddr: "n1",
				Clock:    clk,
				WALCoord: walCoord,
				Store:    qs,
			})
			require.NoError(t, err)

			tbl := NewTable()
			tbl.Version = 1
			tbl.RF = 1
			tbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: "n1", BootID: "n1-b1", Voter: true}
			tbl.Shards[shardID] = ShardRow{
				ShardID:          shardID,
				Kind:             ShardKindQueue,
				Replicas:         []string{"n1"},
				InSync:           []string{"n1"},
				Primary:          "n1",
				PrimaryBootID:    "n1-b1",
				Term:             1,
				MinCommittedTerm: 1,
				Epoch:            1,
			}

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = rep.ApplyTable(ctx, tbl)
			}()
			go func() {
				defer wg.Done()
				_, _ = qs.EscalateStuckFenced()
			}()
			wg.Wait()

			if rep.Mode() == ModePrimary || !qs.IsFenced() {
				require.False(t, qs.NeedsCatchup(),
					"iter %d: serving/unfenced queue primary must never have NeedsCatchup=true", iter)
				require.False(t, coldStore.HasInstallMarker(),
					"iter %d: serving/unfenced queue primary must never have install marker on disk", iter)
				require.False(t, w.IsShardForgotten(shardID),
					"iter %d: serving/unfenced queue primary must never be forgotten in shared WAL", iter)
			}
			if qs.NeedsCatchup() || w.IsShardForgotten(shardID) {
				require.NotEqual(t, ModePrimary, rep.Mode(),
					"iter %d: escalated/forgotten queue shard must never reach ModePrimary", iter)
				require.True(t, qs.IsFenced(),
					"iter %d: escalated/forgotten queue shard must stay fenced", iter)
			}

			rep.Stop()
			require.NoError(t, qs.Close())
			require.NoError(t, walCoord.Close())
		}
	})

	t.Run("promoting_primary_excluded_from_assessment", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 7, 6, 15, 0, 0, time.UTC))
		rng := sim.NewRand(8150)
		const shardID = uint32(1)
		disks := newStuckNodeDisks(rng, []uint32{shardID})

		n1, err := NewNode(NodeConfig{
			NodeID:                  "n1",
			Addr:                    "n1",
			AZ:                      "az-a",
			BootID:                  "n1-b1",
			Voter:                   true,
			WALFS:                   disks.walFS,
			WALSegmentBytes:         stuckNodeSegBytes,
			WALKeepReplayBytes:      stuckNodeKeepReplay,
			DisableLZ4WAL:           true,
			ShardFSFactory:          disks.shardFiles,
			Clock:                   clk,
			KeyTTL:                  time.Hour,
			RunMaintInterval:        -1,
			StuckFenceEscalateAfter: time.Second,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxRuns(256),
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n1.Close() })

		// Build a routing table where n1 is promoting asynchronously (WaitLeaseBeforeOpen=true)
		// so replica sits in ModeInit with IsPromoting() == true while still fenced.
		promoteTbl := NewTable()
		promoteTbl.Version = 1
		promoteTbl.RF = 1
		promoteTbl.Nodes["n1"] = NodeRow{ID: "n1", Addr: "n1", BootID: "n1-b1", Voter: true}
		promoteTbl.Shards[shardID] = ShardRow{
			ShardID:             shardID,
			Kind:                ShardKindRun,
			Replicas:            []string{"n1"},
			InSync:              []string{"n1"},
			Primary:             "n1",
			PrimaryBootID:       "n1-b1",
			Term:                1,
			MinCommittedTerm:    0,
			Epoch:               1,
			WaitLeaseBeforeOpen: true,
		}
		require.NoError(t, n1.ReconcileTable(ctx, promoteTbl))
		rep1 := n1.Replica(shardID)
		require.True(t, rep1.IsPromoting(), "async promotion must report IsPromoting() == true")
		require.Equal(t, ModeInit, rep1.Mode())

		// Even if assessFencedShard is given a stale table where Primary != n1,
		// IsPromoting() must still exclude it from Stuck/escalation!
		staleTbl := promoteTbl.Clone()
		sr := staleTbl.Shards[shardID]
		sr.Primary = "n2"
		sr.InSync = []string{"n2"}
		staleTbl.Shards[shardID] = sr

		n1.mu.RLock()
		ms1 := n1.replicas[shardID]
		n1.mu.RUnlock()
		st := n1.assessFencedShard(ms1, staleTbl, clk.MonoNow()+time.Minute, 1, time.Second)
		require.False(t, st.eligibleForStuck)
		require.False(t, st.eligibleForEscalate)
		require.False(t, st.triggered)
	})

	t.Run("race_with_catchup_finish_and_active_catchup_cancel", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 7, 6, 30, 0, 0, time.UTC))
		rng := sim.NewRand(8201)
		const shardID = uint32(1)
		disks := newStuckNodeDisks(rng, []uint32{shardID})

		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{Clock: clk, LeaderID: "n1", LeaderAddr: "n1"})
		t.Cleanup(func() { _ = coord.Close() })
		_, err := coord.Propose(ctx, Command{
			Type: CmdRegisterNode,
			Node: NodeRow{ID: "n1", Addr: "n1", AZ: "az-a", BootID: "n1-b1", Voter: true},
		})
		require.NoError(t, err)
		_, err = coord.Propose(ctx, Command{
			Type: CmdRegisterNode,
			Node: NodeRow{ID: "n2", Addr: "n2", AZ: "az-b", BootID: "n2-b1", Voter: true},
		})
		require.NoError(t, err)
		tbl, err := coord.Propose(ctx, Command{
			Type:         CmdInit,
			RF:           2,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		tbl = tbl.Clone()
		tbl.Version++
		sr := tbl.Shards[shardID]
		sr.Primary = "n1"
		sr.PrimaryBootID = "n1-b1"
		sr.Replicas = []string{"n1", "n2"}
		sr.InSync = []string{"n1"} // n2 is out of InSync -> eligible for local escalation
		sr.Term = 1
		sr.MinCommittedTerm = 1
		sr.Epoch = 1
		tbl.Shards[shardID] = sr

		// Wire a transport where n1 is unreachable so n2's catchup goroutine
		// loops retrying while n2 stays fenced.
		tr := NewMemTransport(clk)
		n2, err := NewNode(NodeConfig{
			NodeID:                  "n2",
			Addr:                    "n2",
			AZ:                      "az-b",
			BootID:                  "n2-b1",
			Voter:                   true,
			WALFS:                   disks.walFS,
			WALSegmentBytes:         stuckNodeSegBytes,
			WALKeepReplayBytes:      stuckNodeKeepReplay,
			DisableLZ4WAL:           true,
			ShardFSFactory:          disks.shardFiles,
			Clock:                   clk,
			Transport:               tr.Client("n2"),
			KeyTTL:                  time.Hour,
			RunMaintInterval:        -1,
			StuckFenceEscalateAfter: 5 * time.Second,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxRuns(256),
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n2.Close() })

		// Seed a durable WAL term barrier on n2 so shard 1 is an existing
		// follower with local WAL data (NeedsCatchup == false) pinning the
		// shared WAL while out of InSync.
		_, err = n2.WALCoordinator().WAL().AppendTermBarrier(shardID, 1, 0, 0)
		require.NoError(t, err)
		require.NoError(t, n2.ReconcileTable(ctx, tbl))
		eng2 := n2.Engine(shardID)
		rep2 := n2.Replica(shardID)
		require.NotNil(t, eng2)
		_, _, _, err = eng2.Fence()
		require.NoError(t, err)
		require.True(t, eng2.IsFenced())
		require.False(t, rep2.NeedsCatchup())

		// Confirm a catchup goroutine was launched by ReconcileTable (since n2
		// is out of InSync), then advance past StuckFenceEscalateAfter and
		// trigger ReclaimSharedWAL -> escalateStuckFencedShard, which must
		// cancel the active catchup cleanly and escalate without deadlock/race.
		_, _ = n2.ReclaimSharedWAL()
		clk.Advance(6 * time.Second)
		// n1 is unreachable for the catchup.  n2 records a heartbeat of n1, or
		// it does not escalate.
		rep2.notePrimaryContact(1)
		_, err = n2.ReclaimSharedWAL()
		require.NoError(t, err)
		require.True(t, eng2.NeedsCatchup(), "stuck fenced follower must escalate to NeedsCatchup")
		require.True(t, eng2.IsFenced(), "escalated follower must remain fenced")
		require.True(t, n2.WALCoordinator().WAL().IsShardForgotten(shardID))

		// Directly exercise handleCatchupFinish after escalation: UnfenceFollower
		// must refuse to unfence and handleCatchupFinish must reject transition
		// to ModeFollower with ErrCatchupAborted!
		doneCh := make(chan struct{})
		beginCh := make(chan catchupBeginReply, 1)
		cancelCtx, cancelFn := context.WithCancel(ctx)
		defer cancelFn()
		// Wait briefly if a retry catchup started after escalation so we can
		// stop it and drive the event loop deterministically.
		n2.mu.RLock()
		ms2 := n2.replicas[shardID]
		n2.mu.RUnlock()
		ms2.catchupMu.Lock()
		if ms2.catchupCancel != nil {
			ms2.catchupCancel()
			ms2.catchupCancel = nil
		}
		ms2.catchupMu.Unlock()
		ms2.catchupWG.Wait()

		require.True(t, rep2.sendEvent(ctx, evCatchupBegin{cancel: cancelFn, doneCh: doneCh, replyCh: beginCh}))
		beginRes := <-beginCh
		require.NoError(t, beginRes.err)
		enterCh := make(chan error, 1)
		require.True(t, rep2.sendEvent(ctx, evCatchupEnterMode{doneCh: doneCh, replyCh: enterCh}))
		require.NoError(t, <-enterCh)
		require.Equal(t, ModeCatchup, rep2.Mode())

		finCh := make(chan error, 1)
		require.True(t, rep2.sendEvent(ctx, evCatchupFinish{
			doneCh:  doneCh,
			success: true,
			epoch:   1,
			term:    1,
			replyCh: finCh,
		}))
		finErr := <-finCh
		require.ErrorIs(t, finErr, ErrCatchupAborted,
			"handleCatchupFinish must reject completion while store is NeedsCatchup/fenced")
		require.Equal(t, ModeCatchup, rep2.Mode(),
			"rejected catchup finish must NOT transition escalated replica to ModeFollower")
		require.True(t, rep2.NeedsCatchup())
		require.True(t, eng2.IsFenced())
		close(doneCh)
		_ = cancelCtx
	})
}

// TestNodeStuckFenceDefaults checks the default triggers of a fenced
// follower.  the byte trigger is the larger of 10% of the free WAL disk
// space and 2 GiB, and the time trigger is 10 minutes.  a lower byte trigger
// makes a follower need catchup at the normal size of the WAL.
func TestNodeStuckFenceDefaults(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC))
	simNode, err := NewNode(NodeConfig{
		NodeID: "n1",
		Addr:   "n1",
		AZ:     "az-a",
		BootID: "n1-b1",
		WALFS:  sim.NewSimFS(sim.NewRand(1)),
		Clock:  clk,
		KeyTTL: time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = simNode.Close() })
	require.Equal(t, DefaultStuckFenceEscalateMinBytes, simNode.stuckFenceByteCap(),
		"a WAL disk with no free space data must use the 2 GiB byte trigger")
	require.Equal(t, 10*time.Minute, simNode.stuckFenceTimeCap())
	require.Equal(t, time.Minute, simNode.stuckFenceMinBytesFence())

	walDir := t.TempDir()
	dirNode, err := NewNode(NodeConfig{
		NodeID:  "n1",
		Addr:    "n1",
		AZ:      "az-a",
		BootID:  "n1-b1",
		DataDir: t.TempDir(),
		WALDir:  walDir,
		Clock:   clk,
		KeyTTL:  time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = dirNode.Close() })
	for _, tc := range []struct {
		free uint64
		want int64
	}{
		{
			free: 1 << 30,
			want: DefaultStuckFenceEscalateMinBytes,
		},
		{
			free: 100 << 30,
			want: 10 << 30,
		},
		{
			free: 1 << 40,
			want: DefaultStuckFenceEscalateMaxBytes,
		},
	} {
		dirNode.diskSpaceProbe = func(dir string) (uint64, uint64) {
			require.Equal(t, walDir, dir)
			return tc.free, 2 << 40
		}
		require.Equal(t, tc.want, dirNode.stuckFenceByteCap(), "byte trigger must clamp 10%% of %d free bytes", tc.free)
	}
}

// TestNodeSharedWALInSyncByteTriggerWaitsForMinFence checks that a fenced
// InSync follower that pins WAL bytes above the byte trigger reports Stuck
// only after one tenth of StuckFenceEscalateAfter.  without the wait, a short
// fence for a truncate on a term change reports Stuck at once, and the
// controller removes a healthy follower from InSync.
func TestNodeSharedWALInSyncByteTriggerWaitsForMinFence(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC))

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1",
	})
	t.Cleanup(func() { _ = coord.Close() })
	for _, id := range []string{"n1", "n2"} {
		_, err := coord.Propose(ctx, Command{
			Type: CmdRegisterNode,
			Node: NodeRow{
				ID:     id,
				Addr:   id,
				AZ:     "az-" + id,
				BootID: id + "-b1",
				Voter:  true,
			},
		})
		require.NoError(t, err)
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           2,
		NumRunShards: 2,
	})
	require.NoError(t, err)
	tbl = tbl.Clone()
	tbl.Version++
	for sid, sr := range tbl.Shards {
		sr.Primary = "n1"
		sr.PrimaryBootID = "n1-b1"
		sr.Replicas = []string{"n1", "n2"}
		sr.InSync = []string{"n1", "n2"}
		sr.Term = 1
		sr.MinCommittedTerm = 1
		sr.Epoch = 1
		tbl.Shards[sid] = sr
	}

	const escalateAfter = 10 * time.Minute
	byteCap := stuckNodeKeepReplay + 2*stuckNodeSegBytes
	n2, err := NewNode(NodeConfig{
		NodeID:                  "n2",
		Addr:                    "n2",
		AZ:                      "az-n2",
		BootID:                  "n2-b1",
		Voter:                   true,
		DataDir:                 t.TempDir(),
		WALDir:                  t.TempDir(),
		WALSegmentBytes:         stuckNodeSegBytes,
		WALKeepReplayBytes:      stuckNodeKeepReplay,
		StuckFenceEscalateBytes: byteCap,
		StuckFenceEscalateAfter: escalateAfter,
		DisableLZ4WAL:           true,
		Clock:                   clk,
		Coordinator:             coord,
		KeyTTL:                  time.Hour,
		RunMaintInterval:        -1,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(256),
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n2.Close() })

	// shard 1 has WAL data, so it mounts as a follower that does not need
	// catchup.
	w := n2.WALCoordinator().WAL()
	_, err = w.AppendTermBarrier(1, 1, 0, 0)
	require.NoError(t, err)
	require.NoError(t, n2.ReconcileTable(ctx, tbl))

	// shard 1 pins segment 1 while shard 2 fills the WAL past the byte trigger.
	_, err = w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("p"), 4<<10),
	})
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("x"), 4<<10)
	for int64(w.Stats().SealedSegments)*stuckNodeSegBytes <= byteCap+stuckNodeSegBytes {
		_, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: payload,
		})
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
	require.Greater(t, w.ShardExcessSealedMaxLSN(1, byteCap), uint64(0),
		"shard 1 must pin sealed WAL segments above the byte trigger (stats=%+v)", w.Stats())
	_, _, _, err = n2.Engine(1).Fence()
	require.NoError(t, err)

	stuck := func() bool {
		t.Helper()
		_, err := n2.SendReport(ctx)
		require.NoError(t, err)
		rep, ok := coord.LatestReports()["n2"]
		require.True(t, ok)
		return rep.Report.Shards[1].Stuck
	}
	minFence := escalateAfter / 10
	require.False(t, stuck(), "a fence that just started must not report Stuck")
	clk.Advance(minFence - time.Second)
	require.False(t, stuck(), "a fence shorter than %v must not report Stuck", minFence)
	clk.Advance(time.Second)
	require.True(t, stuck(), "a fence of %v above the byte trigger must report Stuck", minFence)
	require.False(t, n2.Replica(1).storeNeedsCatchup(), "an InSync follower must not escalate")
}

// blockingMarkerFileStore intercepts Pwrite on install.inprogress so tests can
// deterministically pause EscalateStuckFenced mid-marker-write and deliver a
// concurrent Unfence, UnfenceFollower, or AppendTermBarrier.
type blockingMarkerFileStore struct {
	sys.FileStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	failErr error
}

func (b *blockingMarkerFileStore) Open(name string) (sys.File, error) {
	f, err := b.FileStore.Open(name)
	if err != nil || !strings.HasSuffix(name, installmarker.FileName) {
		return f, err
	}
	return &blockingMarkerSysFile{
		File:  f,
		store: b,
	}, nil
}

type blockingMarkerSysFile struct {
	sys.File
	store *blockingMarkerFileStore
}

func (f *blockingMarkerSysFile) Pwrite(p []byte, off int64) (int, error) {
	f.store.once.Do(func() {
		close(f.store.entered)
		<-f.store.release
	})
	if f.store.failErr != nil {
		return 0, f.store.failErr
	}
	return f.File.Pwrite(p, off)
}

// cleanupQueueShardWithin closes qs at test cleanup and fails the test when
// the close takes longer than d.  after a test failure it closes the engine
// shard first.  this ends an Unfence call that a broken escalate path leaves
// in a loop, so QueueShard.Close can lock resyncMu and the test fails fast.
func cleanupQueueShardWithin(t *testing.T, qs *QueueShard, d time.Duration) {
	t.Helper()
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if t.Failed() {
				_ = qs.Shard().Close()
			}
			_ = qs.Close()
		}()
		select {
		case <-done:
		case <-time.After(d):
			t.Errorf("QueueShard.Close did not return within %v", d)
		}
	})
}

// TestNodeSharedWALQueueEscalateFailDoesNotLoseUnfence verifies:
//  1. A failed EscalateStuckFenced racing with concurrent Unfence or
//     UnfenceFollower does NOT drop the unfence: Unfence/UnfenceFollower waits
//     for the in-flight marker write off unfenceMu and completes cleanly once
//     WriteInstallMarker fails (fenced == false, needsCatchup == false, marker
//     removed, shard not forgotten).
//  2. AppendTermBarrier racing with a succeeding EscalateStuckFenced waits for
//     escalation and rejects with ErrNeedCatchup without ever un-forgetting the
//     escalated shard in wal.ckpt.
func TestNodeSharedWALQueueEscalateFailDoesNotLoseUnfence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		follower bool
	}{
		{name: "unfence_primary", follower: false},
		{name: "unfence_follower", follower: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
			rng := sim.NewRand(9401)
			const shardID = uint32(11)
			walFS := sim.NewSimFS(rng.Derive("wal"))
			rawColdFS := sim.NewSimFS(rng.Derive("cold"))
			blockFS := &blockingMarkerFileStore{
				FileStore: rawColdFS,
				entered:   make(chan struct{}),
				release:   make(chan struct{}),
				failErr:   errStuckNodeMarkerFault,
			}

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			coldStore, err := coldqueue.Open(coldqueue.Options{FS: blockFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)

			qs, err := OpenQueueShard(QueueShardConfig{
				ShardID:        shardID,
				VShard:         coldqueue.VShardID(shardID),
				Clock:          clk,
				WALCoord:       walCoord,
				WAL:            w,
				ColdStore:      coldStore,
				ColdIndex:      queueengine.NewMemColdIndex(),
				StartFenced:    true,
				CommitTracking: true,
				DeferApply:     true,
			})
			require.NoError(t, err)
			cleanupQueueShardWithin(t, qs, 10*time.Second)

			escDone := make(chan struct{})
			var releaseOnce sync.Once
			releaseMarker := func() {
				releaseOnce.Do(func() { close(blockFS.release) })
			}
			defer releaseMarker()

			var escalated bool
			var escErr error
			go func() {
				defer close(escDone)
				escalated, escErr = qs.EscalateStuckFenced()
			}()

			select {
			case <-blockFS.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for EscalateStuckFenced to enter marker write")
			}

			unfenceDone := make(chan struct{})
			go func() {
				defer close(unfenceDone)
				if tc.follower {
					qs.UnfenceFollower(2)
				} else {
					qs.Unfence(2)
				}
			}()

			// Unfence must block until the in-flight escalation completes rather
			// than returning early and dropping the unfence.
			select {
			case <-unfenceDone:
				releaseMarker()
				select {
				case <-escDone:
				case <-time.After(5 * time.Second):
				}
				t.Fatal("Unfence returned early while EscalateStuckFenced was still in flight")
			case <-time.After(15 * time.Millisecond):
			}

			releaseMarker()
			select {
			case <-escDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for EscalateStuckFenced to finish")
			}
			select {
			case <-unfenceDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Unfence to finish")
			}

			require.False(t, escalated, "failed marker write must not escalate")
			require.ErrorIs(t, escErr, errStuckNodeMarkerFault)
			require.False(t, qs.NeedsCatchup(), "failed escalation must keep NeedsCatchup=false")
			require.False(t, qs.IsFenced(), "concurrent Unfence must not be lost after failed EscalateStuckFenced")
			require.False(t, coldStore.HasInstallMarker(), "failed marker write must not leave install.inprogress behind")
			require.False(t, w.IsShardForgotten(shardID), "failed escalation must not forget shard in wal.ckpt")
		})
	}

	// Verify the converse: when an in-flight EscalateStuckFenced SUCCEEDS, a
	// concurrent Unfence / UnfenceFollower waiting in waitEscalationLocked MUST
	// re-check needsCatchup and remain fenced rather than clearing fenced=false.
	for _, tc := range []struct {
		name     string
		follower bool
	}{
		{name: "succeeding_escalation_blocks_unfence_primary", follower: false},
		{name: "succeeding_escalation_blocks_unfence_follower", follower: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 2, 0, 0, time.UTC))
			rng := sim.NewRand(9403)
			const shardID = uint32(13)
			walFS := sim.NewSimFS(rng.Derive("wal"))
			rawColdFS := sim.NewSimFS(rng.Derive("cold"))
			blockFS := &blockingMarkerFileStore{
				FileStore: rawColdFS,
				entered:   make(chan struct{}),
				release:   make(chan struct{}),
			}

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			coldStore, err := coldqueue.Open(coldqueue.Options{FS: blockFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)

			qs, err := OpenQueueShard(QueueShardConfig{
				ShardID:        shardID,
				VShard:         coldqueue.VShardID(shardID),
				Clock:          clk,
				WALCoord:       walCoord,
				WAL:            w,
				ColdStore:      coldStore,
				ColdIndex:      queueengine.NewMemColdIndex(),
				StartFenced:    true,
				CommitTracking: true,
				DeferApply:     true,
			})
			require.NoError(t, err)
			cleanupQueueShardWithin(t, qs, 10*time.Second)

			var releaseOnce sync.Once
			releaseMarker := func() {
				releaseOnce.Do(func() { close(blockFS.release) })
			}
			defer releaseMarker()

			escDone := make(chan struct{})
			var escalated bool
			var escErr error
			go func() {
				defer close(escDone)
				escalated, escErr = qs.EscalateStuckFenced()
			}()

			select {
			case <-blockFS.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for EscalateStuckFenced to enter marker write")
			}

			unfenceDone := make(chan struct{})
			go func() {
				defer close(unfenceDone)
				if tc.follower {
					qs.UnfenceFollower(2)
				} else {
					qs.Unfence(2)
				}
			}()

			select {
			case <-unfenceDone:
				releaseMarker()
				select {
				case <-escDone:
				case <-time.After(5 * time.Second):
				}
				t.Fatal("Unfence returned early while succeeding EscalateStuckFenced was still in flight")
			case <-time.After(15 * time.Millisecond):
			}

			releaseMarker()
			select {
			case <-escDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for EscalateStuckFenced to finish")
			}
			select {
			case <-unfenceDone:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for Unfence to finish")
			}

			require.NoError(t, escErr)
			require.True(t, escalated, "marker write succeeded so escalation must succeed")
			require.True(t, qs.NeedsCatchup(), "escalated shard must remain in NeedsCatchup")
			require.True(t, qs.IsFenced(), "concurrent Unfence/UnfenceFollower must re-check needsCatchup after waitEscalationLocked and stay fenced")
			require.True(t, coldStore.HasInstallMarker())
			require.True(t, w.IsShardForgotten(shardID))
		})
	}

	t.Run("append_term_barrier_waits_for_succeeding_escalation", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 5, 0, 0, time.UTC))
		rng := sim.NewRand(9402)
		const shardID = uint32(12)
		walFS := sim.NewSimFS(rng.Derive("wal"))
		rawColdFS := sim.NewSimFS(rng.Derive("cold"))
		blockFS := &blockingMarkerFileStore{
			FileStore: rawColdFS,
			entered:   make(chan struct{}),
			release:   make(chan struct{}),
		}

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
		require.NoError(t, err)
		walCoord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = walCoord.Close() })

		coldStore, err := coldqueue.Open(coldqueue.Options{FS: blockFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)

		qs, err := OpenQueueShard(QueueShardConfig{
			ShardID:        shardID,
			VShard:         coldqueue.VShardID(shardID),
			Clock:          clk,
			WALCoord:       walCoord,
			WAL:            w,
			ColdStore:      coldStore,
			ColdIndex:      queueengine.NewMemColdIndex(),
			StartFenced:    true,
			CommitTracking: true,
			DeferApply:     true,
		})
		require.NoError(t, err)
		cleanupQueueShardWithin(t, qs, 10*time.Second)

		var releaseOnce sync.Once
		releaseMarker := func() {
			releaseOnce.Do(func() { close(blockFS.release) })
		}
		defer releaseMarker()

		escDone := make(chan struct{})
		var escalated bool
		var escErr error
		go func() {
			defer close(escDone)
			escalated, escErr = qs.EscalateStuckFenced()
		}()

		select {
		case <-blockFS.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for EscalateStuckFenced to enter marker write")
		}

		barrierDone := make(chan error, 1)
		go func() {
			_, bErr := qs.AppendTermBarrier(3)
			barrierDone <- bErr
		}()

		select {
		case bErr := <-barrierDone:
			releaseMarker()
			select {
			case <-escDone:
			case <-time.After(5 * time.Second):
			}
			t.Fatalf("AppendTermBarrier returned early (%v) while escalation was in flight", bErr)
		case <-time.After(15 * time.Millisecond):
		}

		releaseMarker()
		select {
		case <-escDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for EscalateStuckFenced to finish")
		}
		var bErr error
		select {
		case bErr = <-barrierDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for AppendTermBarrier to finish")
		}

		require.NoError(t, escErr)
		require.True(t, escalated, "escalation must succeed when marker write succeeds")
		require.ErrorIs(t, bErr, ErrNeedCatchup, "AppendTermBarrier must reject escalated shard")
		require.True(t, qs.NeedsCatchup())
		require.True(t, w.IsShardForgotten(shardID), "AppendTermBarrier must never un-forget an escalated shard")
	})
}

// TestNodeSharedWALFailedMarkerWriteCleansUpAndPreservesData verifies that when
// WriteInstallMarker fails (write, sync, or dir sync error) on a shard with no
// pre-existing marker, the partial install.inprogress file is removed so the
// shard can unfence, commit new writes, close cleanly, and reopen with all
// committed data intact (NOT reset to LSN 0 / NeedsCatchup). It also verifies
// that a failed rewrite does NOT remove a pre-existing valid install marker.
func TestNodeSharedWALFailedMarkerWriteCleansUpAndPreservesData(t *testing.T) {
	faults := []struct {
		name string
		kind int32
	}{
		{name: "write_error", kind: stuckMarkerWriteFault},
		{name: "sync_error", kind: stuckMarkerSyncFault},
		{name: "dir_sync_error", kind: stuckMarkerDirFault},
	}

	for _, fault := range faults {
		t.Run("queue/"+fault.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 10, 0, 0, time.UTC))
			rng := sim.NewRand(9411)
			const shardID = uint32(21)
			disks := newStuckNodeDisks(rng, []uint32{shardID})
			coldFS, _, _, err := disks.shardFiles(shardID, ShardKindQueue)
			require.NoError(t, err)

			openQ := func(startFenced bool) (*wal.NodeWALCoordinator, *coldqueue.ODirectFIFOWheelStore, *QueueShard) {
				w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
				require.NoError(t, err)
				walCoord := wal.NewNodeWALCoordinator(w, clk)
				coldStore, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
				require.NoError(t, err)
				qs, err := OpenQueueShard(QueueShardConfig{
					ShardID:     shardID,
					VShard:      coldqueue.VShardID(shardID),
					Clock:       clk,
					WALCoord:    walCoord,
					WAL:         w,
					ColdStore:   coldStore,
					ColdIndex:   queueengine.NewMemColdIndex(),
					StartFenced: startFenced,
				})
				require.NoError(t, err)
				return walCoord, coldStore, qs
			}

			walCoord, coldStore, qs := openQ(false)
			ptr := stqueue.PointerKey{
				Scope:     stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   1,
			}
			enqueueItem := func(id string, payload []byte) stqueue.ItemKey {
				var resp stqueue.EnqueueResp
				require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
					var opErr error
					resp, opErr = tbl.Enqueue(ctx, stqueue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(id),
						GroupID: [16]byte{1},
						AtMS:    clk.NowMS(),
						Payload: payload,
					})
					return opErr
				}))
				return resp.ItemIDHash
			}

			k1 := enqueueItem("item-1", []byte("payload-1"))
			_, _, _, err = qs.Fence()
			require.NoError(t, err)

			// Inject marker fault and attempt EscalateStuckFenced.
			disks.markerFault.Store(fault.kind)
			escalated, escErr := qs.EscalateStuckFenced()
			require.False(t, escalated)
			require.Error(t, escErr)
			require.False(t, coldStore.HasInstallMarker(), "failed marker write must not leave install.inprogress behind")
			require.False(t, qs.NeedsCatchup())

			// Clear fault, unfence, write a second committed item, close cleanly, and reopen.
			disks.markerFault.Store(stuckMarkerNoFault)
			qs.Unfence(2)
			require.False(t, qs.IsFenced())
			k2 := enqueueItem("item-2", []byte("payload-2"))
			require.NoError(t, qs.FlushWAL())
			require.NoError(t, qs.Close())
			require.NoError(t, walCoord.Close())

			walCoord2, coldStore2, qs2 := openQ(false)
			defer func() {
				_ = qs2.Close()
				_ = walCoord2.Close()
			}()
			require.False(t, coldStore2.HasInstallMarker(), "reopened queue shard must not see a stale install marker")
			require.False(t, qs2.NeedsCatchup(), "reopened queue shard must not enter NeedsCatchup")
			it1, err := qs2.Shard().GetItem(ctx, k1)
			require.NoError(t, err)
			require.Equal(t, []byte("payload-1"), it1.Payload)
			it2, err := qs2.Shard().GetItem(ctx, k2)
			require.NoError(t, err)
			require.Equal(t, []byte("payload-2"), it2.Payload)

			// A failed rewrite must NOT remove a pre-existing valid marker.
			require.NoError(t, coldStore2.WriteInstallMarker())
			require.True(t, coldStore2.HasInstallMarker())
			disks.markerFault.Store(fault.kind)
			require.Error(t, coldStore2.WriteInstallMarker())
			disks.markerFault.Store(stuckMarkerNoFault)
			require.True(t, coldStore2.HasInstallMarker(), "failed rewrite must preserve pre-existing install marker")
		})

		t.Run("kv_pebble/"+fault.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 15, 0, 0, time.UTC))
			rng := sim.NewRand(9412)
			const shardID = uint32(22)
			disks := newStuckNodeDisks(rng, []uint32{shardID})
			pebFS := disks.pebbleFS(disks.kvPebble)

			openKV := func() (*wal.NodeWALCoordinator, *pebblepool.Pool, *KVGroup) {
				w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
				require.NoError(t, err)
				walCoord := wal.NewNodeWALCoordinator(w, clk)
				pool, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "kv/pool-22",
					FS:            pebFS,
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 256 << 10,
					Clock:         clk,
				})
				require.NoError(t, err)
				kv, err := OpenKVGroup(KVGroupConfig{
					GroupID:     shardID,
					Clock:       clk,
					WALCoord:    walCoord,
					WAL:         w,
					PebbleDB:    pool.DBForGroup(shardID),
					PebbleFS:    pebFS,
					SnapshotDir: "kv/shard-22",
				})
				require.NoError(t, err)
				return walCoord, pool, kv
			}

			walCoord, pool, kv := openKV()
			var tenant [32]byte
			tenant[0] = 7
			k1, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "k1")
			require.NoError(t, err)
			k2, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "k2")
			require.NoError(t, err)

			setKV := func(sh *KVGroup, k kvstore.Key, v []byte) {
				require.NoError(t, sh.WithTable(func(tbl *kvengine.Table) error {
					_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: v, TTL: time.Hour})
					return setErr
				}))
			}
			getKV := func(sh *KVGroup, k kvstore.Key) []byte {
				var got []byte
				require.NoError(t, sh.WithTable(func(tbl *kvengine.Table) error {
					_, v, getErr := tbl.Get(ctx, k, nil)
					got = v
					return getErr
				}))
				return got
			}

			setKV(kv, k1, []byte("val-1"))
			_, _, _, err = kv.Fence()
			require.NoError(t, err)

			disks.markerFault.Store(fault.kind)
			escalated, escErr := kv.EscalateStuckFenced()
			require.False(t, escalated)
			require.Error(t, escErr)
			hasMarker, err := kv.HasInstallMarker()
			require.NoError(t, err)
			require.False(t, hasMarker, "failed kv marker write must not leave install.inprogress behind")
			require.False(t, kv.NeedsCatchup())

			disks.markerFault.Store(stuckMarkerNoFault)
			kv.Unfence(2)
			require.False(t, kv.IsFenced())
			setKV(kv, k2, []byte("val-2"))
			require.NoError(t, kv.Close())
			require.NoError(t, pool.Close())
			require.NoError(t, walCoord.Close())

			walCoord2, pool2, kv2 := openKV()
			defer func() {
				_ = kv2.Close()
				_ = pool2.Close()
				_ = walCoord2.Close()
			}()
			hasMarker, err = kv2.HasInstallMarker()
			require.NoError(t, err)
			require.False(t, hasMarker)
			require.False(t, kv2.NeedsCatchup(), "reopened kv shard must not enter NeedsCatchup")
			require.Equal(t, []byte("val-1"), getKV(kv2, k1))
			require.Equal(t, []byte("val-2"), getKV(kv2, k2))

			// Pre-existing valid marker must survive a failed rewrite.
			require.NoError(t, kv2.writeInstallMarker())
			disks.markerFault.Store(fault.kind)
			require.Error(t, kv2.writeInstallMarker())
			disks.markerFault.Store(stuckMarkerNoFault)
			hasMarker, err = kv2.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, hasMarker, "failed rewrite must preserve pre-existing kv install marker")
		})
	}

	t.Run("kv_mem_snapshotter_cleanup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 20, 0, 0, time.UTC))
		rng := sim.NewRand(9413)
		disks := newStuckNodeDisks(rng, []uint32{23})
		metaFS := stuckMarkerFileStore{FileStore: disks.shardFS[23][0], d: disks}
		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = memPool.Close() })
		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID: 23,
			Clock:   clk,
			MemDB:   memPool.DBForGroup(23),
			MetaFS:  metaFS,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = kv.Close() })

		disks.markerFault.Store(stuckMarkerWriteFault)
		require.Error(t, kv.writeInstallMarker())
		hasMarker, err := kv.HasInstallMarker()
		require.NoError(t, err)
		require.False(t, hasMarker, "KVGroup MetaFS must clean up marker on failed write")

		disks.markerFault.Store(stuckMarkerNoFault)
		require.NoError(t, kv.writeInstallMarker())
		disks.markerFault.Store(stuckMarkerSyncFault)
		require.Error(t, kv.writeInstallMarker())
		disks.markerFault.Store(stuckMarkerNoFault)
		hasMarker, err = kv.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker, "KVGroup MetaFS must preserve pre-existing marker on failed rewrite")
	})
}

func TestNodeSharedWALPebbleReinstallKeepsMarkerAfterWALRelease(t *testing.T) {
	for _, kind := range []ShardKind{ShardKindKV, ShardKindIdem} {
		t.Run(kind.String(), func(t *testing.T) {
			n := newStuckWALNode(t, 9435)
			sid := n.kvs[0]
			escalate := n.node.KVShard(sid).EscalateStuckFenced
			hasMarker := n.node.KVShard(sid).HasInstallMarker
			if kind == ShardKindIdem {
				sid = n.idems[0]
				escalate = n.node.IdemStore(sid).EscalateStuckFenced
				hasMarker = n.node.IdemStore(sid).pebble.hasInstallMarker
			}
			require.NoError(t, n.writeShard(sid, false))
			ms := n.mounted(sid)
			_, _, _, err := ms.mountedStore().Fence()
			require.NoError(t, err)
			ok, err := escalate()
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, n.wal().IsShardForgotten(sid))

			n.disks.markerFault.Store(stuckMarkerReopenFault)
			err = ms.snap.WipeForInstall()
			require.ErrorIs(t, err, syscall.ENOSPC)
			require.ErrorIs(t, err, engine.ErrInstallMarkerIndeterminate)
			require.True(t, ms.snap.NeedsCatchup())
			require.True(t, n.wal().IsShardForgotten(sid))
			marked, err := hasMarker()
			require.NoError(t, err)
			require.True(t, marked)

			// a process restart keeps an unsynced unlink visible.  a power
			// loss can restore the old directory and hide the error.
			n.disks.markerFault.Store(stuckMarkerNoFault)
			require.NoError(t, n.node.Close())
			n.node = nil
			n.open(sid)
			require.True(t, n.mounted(sid).snap.NeedsCatchup())
			require.True(t, n.mounted(sid).mountedStore().IsFenced())
		})
	}
}

func TestNodeSharedWALCompoundMarkerCleanupFailureStaysFenced(t *testing.T) {
	testIndeterminateInstallMarker(t, false)
}

func TestNodeSharedWALSnapshotMarkerCleanupFailureStaysFenced(t *testing.T) {
	testIndeterminateInstallMarker(t, true)
}

func testIndeterminateInstallMarker(t *testing.T, install bool) {
	markerError := func(t *testing.T, escalate func() (bool, error), wipe func() error) error {
		t.Helper()
		if install {
			return wipe()
		}
		escalated, err := escalate()
		require.False(t, escalated)
		return err
	}
	faultCases := []struct {
		name  string
		fault int32
	}{
		{name: "dir_sync_and_remove_fail", fault: stuckMarkerDirAndRemoveFault},
		{name: "pre_open_list_or_stat_fail", fault: stuckMarkerListFault},
	}

	for _, fc := range faultCases {
		t.Run("queue/"+fc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC))
			rng := sim.NewRand(9431)
			const shardID = uint32(41)
			disks := newStuckNodeDisks(rng, []uint32{shardID})
			coldFS, _, _, err := disks.shardFiles(shardID, ShardKindQueue)
			require.NoError(t, err)

			w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			coldStore, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)

			qs, err := OpenQueueShard(QueueShardConfig{
				ShardID:   shardID,
				VShard:    coldqueue.VShardID(shardID),
				Clock:     clk,
				WALCoord:  walCoord,
				WAL:       w,
				ColdStore: coldStore,
				ColdIndex: queueengine.NewMemColdIndex(),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = qs.Close() })

			ptr := stqueue.PointerKey{
				Scope:     stqueue.ScopePath{L1: [16]byte{4}, L2: [16]byte{1}},
				BucketVer: 1,
				BucketID:  41,
				KeyHash:   41,
			}
			require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
				_, enqErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte("item-1"),
					GroupID: [16]byte{1},
					AtMS:    clk.NowMS(),
					Payload: []byte("payload-1"),
				})
				return enqErr
			}))
			_, _, _, err = qs.Fence()
			require.NoError(t, err)

			disks.markerFault.Store(fc.fault)
			markerErr := markerError(t, qs.EscalateStuckFenced, qs.WipeForInstall)
			require.ErrorIs(t, markerErr, coldqueue.ErrInstallMarkerIndeterminate)
			require.True(t, qs.IsFenced())
			require.True(t, qs.NeedsCatchup())
			require.True(t, coldStore.NeedsCatchup())
			require.False(t, w.IsShardForgotten(shardID), "indeterminate marker failure must keep shared WAL pinned")

			disks.markerFault.Store(stuckMarkerNoFault)
			if fc.fault == stuckMarkerDirAndRemoveFault {
				require.True(t, coldStore.HasInstallMarker(), "failed remove must leave install.inprogress on disk")
			}

			// Clearing the disk fault must NOT allow Unfence/UnfenceFollower or serving writes.
			qs.Unfence(2)
			require.True(t, qs.IsFenced(), "queue shard must refuse Unfence while indeterminate marker latch is active")
			qs.UnfenceFollower(2)
			require.True(t, qs.IsFenced(), "queue shard must refuse UnfenceFollower while indeterminate marker latch is active")
			require.ErrorIs(t, qs.WithTable(func(*queueengine.Table) error { return nil }), stqueue.ErrFenced)
			_, barrierErr := qs.AppendTermBarrier(2)
			require.ErrorIs(t, barrierErr, ErrNeedCatchup)
			require.False(t, w.IsShardForgotten(shardID), "shared WAL must remain pinned until clean catchup or durable marker")
		})

		t.Run("kv_pebble/"+fc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 35, 0, 0, time.UTC))
			rng := sim.NewRand(9432)
			const shardID = uint32(42)
			disks := newStuckNodeDisks(rng, []uint32{shardID})
			pebFS := disks.pebbleFS(disks.kvPebble)

			w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			pool, err := pebblepool.Open(pebblepool.PoolConfig{
				Dir:           "kv/pool-42",
				FS:            pebFS,
				Class:         pebblepool.ClassKV,
				NumDBs:        1,
				MemTableBytes: 256 << 10,
				Clock:         clk,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })

			kv, err := OpenKVGroup(KVGroupConfig{
				GroupID:     shardID,
				Clock:       clk,
				WALCoord:    walCoord,
				WAL:         w,
				PebbleDB:    pool.DBForGroup(shardID),
				PebbleFS:    pebFS,
				SnapshotDir: "kv/shard-42",
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = kv.Close() })

			var tenant [32]byte
			tenant[0] = 42
			k1, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "k1")
			require.NoError(t, err)
			require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
				return setErr
			}))
			_, _, _, err = kv.Fence()
			require.NoError(t, err)

			disks.markerFault.Store(fc.fault)
			markerErr := markerError(t, kv.EscalateStuckFenced, kv.WipeForInstall)
			require.ErrorIs(t, markerErr, engine.ErrInstallMarkerIndeterminate)
			require.True(t, kv.IsFenced())
			require.True(t, kv.NeedsCatchup())
			require.False(t, w.IsShardForgotten(shardID), "indeterminate KV marker failure must keep shared WAL pinned")

			disks.markerFault.Store(stuckMarkerNoFault)
			if fc.fault == stuckMarkerDirAndRemoveFault {
				hasMarker, err := kv.HasInstallMarker()
				require.NoError(t, err)
				require.True(t, hasMarker, "failed remove must leave KV install.inprogress on disk")
			}

			kv.Unfence(2)
			require.True(t, kv.IsFenced(), "KV shard must refuse Unfence while indeterminate marker latch is active")
			kv.UnfenceFollower(2)
			require.True(t, kv.IsFenced(), "KV shard must refuse UnfenceFollower while indeterminate marker latch is active")
			err = kv.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2"), TTL: time.Hour})
				return setErr
			})
			require.ErrorIs(t, err, engine.ErrFenced)
			require.False(t, w.IsShardForgotten(shardID))
		})

		t.Run("idem_pebble/"+fc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 40, 0, 0, time.UTC))
			rng := sim.NewRand(9433)
			const shardID = uint32(43)
			disks := newStuckNodeDisks(rng, []uint32{shardID})
			pebFS := disks.pebbleFS(disks.idPebble)

			w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			idem, err := NewIdemStore(IdemStoreConfig{
				ShardID:    shardID,
				Clock:      clk,
				WALCoord:   walCoord,
				WAL:        w,
				DefaultTTL: time.Hour,
				PebbleDir:  "idem/shard-43",
				PebbleFS:   pebFS,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = idem.Close() })

			_, _, err = idem.Claim(ctx, "acct-43", "key-1", ulid.ULID{1}, time.Hour)
			require.NoError(t, err)
			_, _, _, err = idem.Fence()
			require.NoError(t, err)

			disks.markerFault.Store(fc.fault)
			markerErr := markerError(t, idem.EscalateStuckFenced, (idemPebbleFileSnap{s: idem}).WipeForInstall)
			require.ErrorIs(t, markerErr, engine.ErrInstallMarkerIndeterminate)
			require.True(t, idem.IsFenced())
			require.True(t, idem.NeedsCatchup())
			require.False(t, w.IsShardForgotten(shardID), "indeterminate idem marker failure must keep shared WAL pinned")

			disks.markerFault.Store(stuckMarkerNoFault)
			idem.Unfence(2)
			require.True(t, idem.IsFenced(), "idem shard must refuse Unfence while indeterminate marker latch is active")
			idem.UnfenceFollower(2)
			require.True(t, idem.IsFenced(), "idem shard must refuse UnfenceFollower while indeterminate marker latch is active")
			_, _, err = idem.Claim(ctx, "acct-43", "key-2", ulid.ULID{2}, time.Hour)
			require.ErrorIs(t, err, engine.ErrFenced)
			require.False(t, w.IsShardForgotten(shardID))
		})

		t.Run("idem_file/"+fc.name, func(t *testing.T) {
			const sid = uint32(45)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			disks := newStuckNodeDisks(sim.NewRand(9436), []uint32{sid})
			fs := stuckMarkerFileStore{FileStore: disks.shardFS[sid][0], d: disks}
			w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = coord.Close() })
			idem, err := NewIdemStore(IdemStoreConfig{
				ShardID: sid, Clock: clk, WALCoord: coord, WAL: w, DefaultTTL: time.Hour, SnapFS: fs,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = idem.Close() })
			ctx := context.Background()
			_, _, err = idem.Claim(ctx, "acct", "key-1", ulid.ULID{1}, time.Hour)
			require.NoError(t, err)
			_, _, _, err = idem.Fence()
			require.NoError(t, err)

			restore := func() error { return idem.Restore(nil, 2, 77, 0x5555) }
			disks.markerFault.Store(fc.fault)
			require.ErrorIs(t, markerError(t, idem.EscalateStuckFenced, restore), engine.ErrInstallMarkerIndeterminate)
			disks.markerFault.Store(stuckMarkerNoFault)
			marked, err := engine.HasInstallMarker(fs)
			require.NoError(t, err)
			require.Equal(t, fc.fault == stuckMarkerDirAndRemoveFault, marked)
			require.True(t, idem.NeedsCatchup())
			idem.Unfence(2)
			require.True(t, idem.IsFenced())
			idem.UnfenceFollower(2)
			require.True(t, idem.IsFenced())
			_, _, err = idem.Claim(ctx, "acct", "key-2", ulid.ULID{2}, time.Hour)
			require.ErrorIs(t, err, engine.ErrFenced)
			require.False(t, w.IsShardForgotten(sid))

			require.NoError(t, restore())
			marked, err = engine.HasInstallMarker(fs)
			require.NoError(t, err)
			require.False(t, marked)
			require.False(t, idem.NeedsCatchup())
			idem.Unfence(2)
			_, _, err = idem.Claim(ctx, "acct", "key-2", ulid.ULID{2}, time.Hour)
			require.NoError(t, err)
		})

		t.Run("run_engine/"+fc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 45, 0, 0, time.UTC))
			rng := sim.NewRand(9434)
			const shardID = uint32(44)
			disks := newStuckNodeDisks(rng, []uint32{shardID})
			coldFS := stuckMarkerFileStore{FileStore: disks.shardFS[shardID][0], d: disks}

			w, err := wal.Open(disks.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			eng, err := engine.New(
				engine.WithClock(clk),
				engine.WithShardID(shardID),
				engine.WithSharedWAL(walCoord),
				engine.WithColdStore(coldFS),
				engine.WithArenaBytes(4<<20),
				engine.WithMaxRuns(64),
				engine.WithKeyTTL(time.Hour),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = eng.Close() })

			var runID ulid.ULID
			runID[15] = 44
			_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     runID,
				Meta:   record.RecordMeta{ID: runID},
				Events: [][]byte{[]byte(`{"ok":true}`)},
			})
			require.NoError(t, err)
			_, _, _, err = eng.Fence()
			require.NoError(t, err)

			disks.markerFault.Store(fc.fault)
			markerErr := markerError(t, eng.EscalateStuckFenced, eng.WipeColdAndAuxForInstall)
			require.ErrorIs(t, markerErr, engine.ErrInstallMarkerIndeterminate)
			require.True(t, eng.IsFenced())
			require.True(t, eng.NeedsCatchup())
			eng.ClearNeedsCatchup()
			require.True(t, eng.NeedsCatchup())
			require.False(t, w.IsShardForgotten(shardID), "indeterminate run marker failure must keep shared WAL pinned")

			disks.markerFault.Store(stuckMarkerNoFault)
			eng.Unfence(2)
			require.True(t, eng.IsFenced(), "run shard must refuse Unfence while indeterminate marker latch is active")
			eng.UnfenceFollower(2)
			require.True(t, eng.IsFenced(), "run shard must refuse UnfenceFollower while indeterminate marker latch is active")
			runID2 := runID
			runID2[15] = 45
			_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
				ID:     runID2,
				Meta:   record.RecordMeta{ID: runID2},
				Events: [][]byte{[]byte(`{"ok":true}`)},
			})
			require.ErrorIs(t, err, engine.ErrFenced)
			require.False(t, w.IsShardForgotten(shardID))
		})
	}
}

type faultQueueColdIndex struct {
	queueengine.ColdIndex
	getItemErr atomic.Pointer[error]
}

func (f *faultQueueColdIndex) GetItem(itemKey stqueue.ItemKey, maxValidEpoch uint64, aborted []queueengine.EpochRange) (queueengine.ColdIndexEntry, bool, error) {
	if p := f.getItemErr.Load(); p != nil && *p != nil {
		return queueengine.ColdIndexEntry{}, false, *p
	}
	return f.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

func (f *faultQueueColdIndex) GetItemsBatch(keys []stqueue.ItemKey, maxValidEpoch uint64, aborted []queueengine.EpochRange) ([]queueengine.ColdItemLookupResult, error) {
	if p := f.getItemErr.Load(); p != nil && *p != nil && len(keys) > 0 {
		return nil, *p
	}
	return f.ColdIndex.GetItemsBatch(keys, maxValidEpoch, aborted)
}

// TestNodeSharedWALQueueCommitAdvanceSurfacesFatalColdIndexErr verifies that a
// fatal ColdIndex error during commit advancement in ApplyReplicatedWithCommit
// is latched on UnhealthyError and returned to the caller instead of masked as
// nil / ordinary overlay pressure (so Follower latches ApplyDiverged +
// NeedCatchup on overlay-full commit advancement).
func TestNodeSharedWALQueueCommitAdvanceSurfacesFatalColdIndexErr(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 13, 10, 20, 0, 0, time.UTC))
	rng := sim.NewRand(9421)
	const shardID = uint32(31)
	walFS := sim.NewSimFS(rng.Derive("wal"))
	coldFS := sim.NewSimFS(rng.Derive("cold"))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	coldStore, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	faultIdx := &faultQueueColdIndex{ColdIndex: queueengine.NewMemColdIndex()}

	qs, err := OpenQueueShard(QueueShardConfig{
		ShardID:         shardID,
		VShard:          coldqueue.VShardID(shardID),
		Clock:           clk,
		WAL:             w,
		ColdStore:       coldStore,
		ColdIndex:       faultIdx,
		StartFenced:     true,
		CommitTracking:  true,
		DeferApply:      true,
		OverlayBytes:    12 << 10,
		MaxHotDRAMBytes: 256,
		MaxKHot:         1,
		MinKHot:         1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = qs.Close() })

	// Seed 2 items on ptr with MaxKHot=1 so item 2 spills to cold during
	// ReclaimWALContext, giving coldIdx a committed epoch (maxValidEpoch > 0).
	// OpCancelItem needs the cold index after item 2 spills.
	ptr := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L1: [16]byte{31}, L2: [16]byte{1}, L3: [16]byte{2}, L4: [16]byte{3}},
		BucketVer: 1,
		BucketID:  31,
		KeyHash:   31,
	}
	now := clk.NowMS()
	item1Hash := stqueue.HashItemID([]byte("hot-item-1"))
	item2Hash := stqueue.HashItemID([]byte("cold-item-2"))
	pl1 := queueengine.AppendMutations(nil, []queueengine.Mutation{
		{
			Op:         queueengine.OpEnqueue,
			Pointer:    ptr,
			GroupID:    [16]byte{1},
			ItemIDHash: item1Hash,
			ItemID:     []byte("hot-item-1"),
			AtMS:       now,
			NowMS:      now,
			Payload:    bytes.Repeat([]byte("a"), 512),
		},
		{
			Op:         queueengine.OpEnqueue,
			Pointer:    ptr,
			GroupID:    [16]byte{2},
			ItemIDHash: item2Hash,
			ItemID:     []byte("cold-item-2"),
			AtMS:       now,
			NowMS:      now,
			Payload:    bytes.Repeat([]byte("a"), 512),
		},
	})
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecQueueOp, pl1)
	rec1 := wal.Record{Type: wal.RecQueueOp, ShardID: shardID, Term: 1, LSN: 1, PrefixHash: h1, Payload: pl1}

	qs.UnfenceFollower(1)
	require.NoError(t, qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 1))
	require.NoError(t, qs.FlushPendingReplicated())
	require.NoError(t, qs.ReclaimWALContext(ctx))
	_, err = qs.Shard().Table().MaintainCold(ctx, now, 0, 0)
	require.NoError(t, err)
	require.NoError(t, qs.ReclaimWALContext(ctx))
	require.Greater(t, faultIdx.MaxWrittenEpoch(), uint64(0), "item 2 must spill into ColdIndex")

	// Replicate LSN 2 uncommitted: a duplicate OpEnqueue for the spilled cold
	// item (which hits coldItemBloom and MUST probe ColdIndex) with enough
	// payload to fill most of the 12 KiB overlay so LSN 3 triggers ErrOverlayFull.
	pl2 := queueengine.AppendMutations(nil, []queueengine.Mutation{
		{
			Op:         queueengine.OpCancelItem,
			ItemIDHash: item2Hash,
			NowMS:      now + 2,
		},
		{
			Op:         queueengine.OpEnqueue,
			Pointer:    ptr,
			GroupID:    [16]byte{2},
			ItemIDHash: item2Hash,
			ItemID:     []byte("cold-item-2"),
			AtMS:       now + 2,
			NowMS:      now + 2,
			Payload:    bytes.Repeat([]byte("b"), 4500),
		},
	})
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecQueueOp, pl2)
	rec2 := wal.Record{Type: wal.RecQueueOp, ShardID: shardID, Term: 1, LSN: 2, PrefixHash: h2, Payload: pl2}
	require.NoError(t, qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 1))

	// LSN 3 exceeds the 8 KiB overlay budget while LSN 2 is still uncommitted.
	pl3 := queueengine.AppendMutations(nil, []queueengine.Mutation{{
		Op:         queueengine.OpEnqueue,
		Pointer:    ptr,
		GroupID:    [16]byte{3},
		ItemIDHash: stqueue.HashItemID([]byte("overflow-item-3")),
		ItemID:     []byte("overflow-item-3"),
		AtMS:       now + 3,
		NowMS:      now + 3,
		Payload:    bytes.Repeat([]byte("c"), 4500),
	}})
	h3 := wal.NextPrefixHash(h2, 1, 3, wal.RecQueueOp, pl3)
	rec3 := wal.Record{Type: wal.RecQueueOp, ShardID: shardID, Term: 1, LSN: 3, PrefixHash: h3, Payload: pl3}

	// the index read for LSN 2 must fail even when LSN 3 cannot fit.
	var eio error = syscall.EIO
	faultIdx.getItemErr.Store(&eio)

	f := NewFollower(shardID, qs, clk)
	batch := ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               1,
		PrevLSN:            2,
		PrevPrefixHash:     h2,
		LeaderCommittedLSN: 2,
		Records:            []wal.Record{rec3},
	}
	ack := f.HandleBatch(batch)
	require.False(t, ack.OK)
	// Under shard.Runtime, SetCommittedLSN(2) performs zero synchronous Apply
	// and wakes the background applier asynchronously. Wait for the applier to
	// hit the injected fatal cold-index EIO and latch UnhealthyError, then
	// verify HandleBatch surfaces NeedCatchup + ApplyDiverged.
	require.Eventually(t, func() bool {
		return errors.Is(qs.UnhealthyError(), syscall.EIO)
	}, 5*time.Second, time.Millisecond, "fatal cold-index error must latch Shard.UnhealthyError")
	if !ack.NeedCatchup {
		// Next heartbeat / commit-advance batch observes the latched fatal
		// UnhealthyError and transitions the follower to NeedCatchup + ApplyDiverged.
		hb := batch
		hb.Records = nil
		ack = f.HandleBatch(hb)
		require.False(t, ack.OK)
	}
	require.True(t, ack.NeedCatchup, "fatal cold-index error during overlay-full commit advance must request catchup (errMsg=%q)", ack.ErrMsg)
	require.True(t, f.ApplyDiverged(), "fatal cold-index error during overlay-full commit advance must latch ApplyDiverged")
	require.ErrorIs(t, qs.UnhealthyError(), syscall.EIO, "fatal cold-index error must latch Shard.UnhealthyError")
}

type blockingMarkerVFS struct {
	vfs.FS
	arm     atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (fs *blockingMarkerVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if isPebbleInstallMarkerPath(fs.FS, name) && fs.arm.CompareAndSwap(true, false) {
		close(fs.entered)
		<-fs.release
	}
	return fs.FS.Create(name, category)
}

func TestNodeSharedWALKVWipeForInstallResistsConcurrentUnfence(t *testing.T) {
	ctx := context.Background()

	for _, startFenced := range []bool{true, false} {
		name := "unfenced_before_wipe"
		if startFenced {
			name = "fenced_before_wipe"
		}
		t.Run(name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC))
			rng := sim.NewRand(9451)
			const shardID = uint32(51)
			walFS := sim.NewSimFS(rng.Derive("wal"))
			blockFS := &blockingMarkerVFS{
				FS:      vfs.NewCrashableMem(),
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = walCoord.Close() })

			pool, err := pebblepool.Open(pebblepool.PoolConfig{
				Dir:           "kv/pool-51",
				FS:            blockFS,
				Class:         pebblepool.ClassKV,
				NumDBs:        1,
				MemTableBytes: 256 << 10,
				Clock:         clk,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })

			kv, err := OpenKVGroup(KVGroupConfig{
				GroupID:     shardID,
				Clock:       clk,
				WALCoord:    walCoord,
				WAL:         w,
				PebbleDB:    pool.DBForGroup(shardID),
				PebbleFS:    blockFS,
				SnapshotDir: "kv/shard-51",
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = kv.Close() })

			var tenant [32]byte
			tenant[0] = 51
			k1, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "k1")
			require.NoError(t, err)
			require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
				return setErr
			}))
			if startFenced {
				_, _, _, err = kv.Fence()
				require.NoError(t, err)
			}

			blockFS.arm.Store(true)
			wipeDone := make(chan error, 1)
			go func() {
				wipeDone <- kv.WipeForInstall()
			}()

			select {
			case <-blockFS.entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("KVShard.WipeForInstall did not reach VFS marker creation")
			}

			stopRace := make(chan struct{})
			var unfenceAttempts atomic.Int64
			var raceWG sync.WaitGroup
			for g := 0; g < 2; g++ {
				raceWG.Add(1)
				isFollower := g == 1
				go func() {
					defer raceWG.Done()
					term := uint64(2)
					for {
						select {
						case <-stopRace:
							return
						default:
						}
						if isFollower {
							kv.UnfenceFollower(term)
						} else {
							kv.Unfence(term)
						}
						term++
						unfenceAttempts.Add(1)
						runtime.Gosched()
					}
				}()
			}

			waitStart := time.Now()
			for unfenceAttempts.Load() < 50 && time.Since(waitStart) < 2*time.Second {
				runtime.Gosched()
			}
			close(blockFS.release)

			var wipeErr error
			select {
			case wipeErr = <-wipeDone:
			case <-time.After(5 * time.Second):
				close(stopRace)
				raceWG.Wait()
				t.Fatalf("KVShard.WipeForInstall did not complete after releasing VFS barrier")
			}

			afterTarget := unfenceAttempts.Load() + 50
			waitAfter := time.Now()
			for unfenceAttempts.Load() < afterTarget && time.Since(waitAfter) < 2*time.Second {
				runtime.Gosched()
			}
			close(stopRace)
			raceWG.Wait()

			require.NoError(t, wipeErr)
			require.True(t, kv.NeedsCatchup(), "KVShard.WipeForInstall must latch NeedsCatchup")
			require.True(t, kv.IsFenced(), "KVShard.WipeForInstall must remain fenced despite concurrent Unfence/UnfenceFollower")

			kv.Unfence(999)
			kv.UnfenceFollower(1000)
			require.True(t, kv.IsFenced(), "subsequent Unfence/UnfenceFollower must not reopen KVShard")
			require.True(t, kv.NeedsCatchup())

			err = kv.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2"), TTL: time.Hour})
				return setErr
			})
			require.ErrorIs(t, err, engine.ErrFenced)

			kv.AbortSnapshotInstall()
			require.True(t, kv.NeedsCatchup())
			require.True(t, kv.IsFenced())
			kv.Unfence(1001)
			require.True(t, kv.IsFenced())
		})
	}
}

type dirSyncEIOVFS struct {
	vfs.FS
	failDirSync atomic.Bool
	openCalls   atomic.Int64
}

func (fs *dirSyncEIOVFS) OpenDir(name string) (vfs.File, error) {
	f, err := fs.FS.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &dirSyncEIOFile{File: f, parent: fs}, nil
}

func (fs *dirSyncEIOVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if isPebbleInstallMarkerPath(fs.FS, name) {
		fs.openCalls.Add(1)
	}
	return fs.FS.Create(name, category)
}

func (fs *dirSyncEIOVFS) OpenReadWrite(name string, category vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	if isPebbleInstallMarkerPath(fs.FS, name) {
		fs.openCalls.Add(1)
	}
	return fs.FS.OpenReadWrite(name, category, opts...)
}

type dirSyncEIOFile struct {
	vfs.File
	parent *dirSyncEIOVFS
}

func (f *dirSyncEIOFile) Sync() error {
	if f.parent.failDirSync.Load() {
		return syscall.EIO
	}
	return f.File.Sync()
}

func TestNodeSharedWALPebbleMkdirSyncEIOWithExistingMarker(t *testing.T) {
	t.Run("kv_pebble", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 14, 1, 10, 0, 0, time.UTC))
		rng := sim.NewRand(9461)
		const shardID = uint32(52)
		walFS := sim.NewSimFS(rng.Derive("wal"))
		eioFS := &dirSyncEIOVFS{FS: vfs.NewCrashableMem()}

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
		require.NoError(t, err)
		walCoord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = walCoord.Close() })

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kv/pool-52",
			FS:            eioFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })

		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID:     shardID,
			Clock:       clk,
			WALCoord:    walCoord,
			WAL:         w,
			PebbleDB:    pool.DBForGroup(shardID),
			PebbleFS:    eioFS,
			SnapshotDir: "kv/shard-52",
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = kv.Close() })

		var tenant [32]byte
		tenant[0] = 52
		k1, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "k1")
		require.NoError(t, err)
		require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
			_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
			return setErr
		}))
		_, _, _, err = kv.Fence()
		require.NoError(t, err)

		// Pre-create install.inprogress on disk without latching NeedsCatchup on KVGroup.
		require.NoError(t, kv.writeInstallMarker())
		hasMarker, err := kv.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker)
		require.False(t, kv.NeedsCatchup())
		require.False(t, w.IsShardForgotten(shardID))

		// Inject EIO on OpenDir().Sync() during sys.MkdirAllSynced.
		eioFS.openCalls.Store(0)
		eioFS.failDirSync.Store(true)
		escalated, escErr := kv.EscalateStuckFenced()
		eioFS.failDirSync.Store(false)

		require.False(t, escalated)
		require.ErrorIs(t, escErr, syscall.EIO)
		require.ErrorIs(t, escErr, engine.ErrInstallMarkerIndeterminate)
		require.Zero(t, eioFS.openCalls.Load(), "EIO must occur in MkdirAllSynced before opening marker file")
		require.True(t, kv.IsFenced(), "KVGroup must remain fenced after indeterminate MkdirAllSynced EIO")
		require.True(t, kv.NeedsCatchup(), "KVGroup must latch NeedsCatchup when existing marker hits MkdirAllSynced EIO")
		require.False(t, w.IsShardForgotten(shardID), "indeterminate MkdirAllSynced EIO must keep shared WAL pinned")

		hasMarker, err = kv.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker, "existing install.inprogress must remain on disk")

		kv.Unfence(2)
		kv.UnfenceFollower(2)
		require.True(t, kv.IsFenced(), "KVShard must refuse Unfence/UnfenceFollower after indeterminate MkdirAllSynced EIO")
		err = kv.WithTable(func(tbl *kvengine.Table) error {
			_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2"), TTL: time.Hour})
			return setErr
		})
		require.ErrorIs(t, err, engine.ErrFenced)
		require.False(t, w.IsShardForgotten(shardID))
	})

	t.Run("idem_pebble", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 14, 1, 15, 0, 0, time.UTC))
		rng := sim.NewRand(9462)
		const shardID = uint32(53)
		walFS := sim.NewSimFS(rng.Derive("wal"))
		eioFS := &dirSyncEIOVFS{FS: vfs.NewCrashableMem()}

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
		require.NoError(t, err)
		walCoord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = walCoord.Close() })

		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:    shardID,
			Clock:      clk,
			WALCoord:   walCoord,
			WAL:        w,
			DefaultTTL: time.Hour,
			PebbleDir:  "idem/shard-53",
			PebbleFS:   eioFS,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idem.Close() })

		_, _, err = idem.Claim(ctx, "acct-53", "key-1", ulid.ULID{1}, time.Hour)
		require.NoError(t, err)
		_, _, _, err = idem.Fence()
		require.NoError(t, err)

		// Pre-create install.inprogress on disk without latching NeedsCatchup on IdemStore.
		require.NoError(t, idem.pebble.writeInstallMarker())
		hasMarker, err := idem.pebble.hasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker)
		require.False(t, idem.NeedsCatchup())
		require.False(t, w.IsShardForgotten(shardID))

		// Inject EIO on OpenDir().Sync() during sys.MkdirAllSynced.
		eioFS.openCalls.Store(0)
		eioFS.failDirSync.Store(true)
		escalated, escErr := idem.EscalateStuckFenced()
		eioFS.failDirSync.Store(false)

		require.False(t, escalated)
		require.ErrorIs(t, escErr, syscall.EIO)
		require.ErrorIs(t, escErr, engine.ErrInstallMarkerIndeterminate)
		require.Zero(t, eioFS.openCalls.Load(), "EIO must occur in MkdirAllSynced before opening marker file")
		require.True(t, idem.IsFenced(), "IdemStore must remain fenced after indeterminate MkdirAllSynced EIO")
		require.True(t, idem.NeedsCatchup(), "IdemStore must latch NeedsCatchup when existing marker hits MkdirAllSynced EIO")
		require.False(t, w.IsShardForgotten(shardID), "indeterminate MkdirAllSynced EIO must keep shared WAL pinned")

		hasMarker, err = idem.pebble.hasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker, "existing install.inprogress must remain on disk")

		idem.Unfence(2)
		idem.UnfenceFollower(2)
		require.True(t, idem.IsFenced(), "IdemStore must refuse Unfence/UnfenceFollower after indeterminate MkdirAllSynced EIO")
		_, _, err = idem.Claim(ctx, "acct-53", "key-2", ulid.ULID{2}, time.Hour)
		require.ErrorIs(t, err, engine.ErrFenced)
		require.False(t, w.IsShardForgotten(shardID))
	})
}

// TestReproH3StaleTimeout verifies that an expired fence timeout from either
// a first catchup attempt or a retry cannot cancel or discard a snapshot that
// installed before escalation acquired reconcileMu.
func TestReproH3StaleTimeout(t *testing.T) {
	for _, retry := range []bool{true, false} {
		t.Run(map[bool]string{true: "control_retry", false: "first_attempt"}[retry], func(t *testing.T) {
			n := newStuckWALNode(t, 5960)
			src := newStuckWALNode(t, 5961)
			sid := n.queues[0]
			tbl := n.tableFor(sid)
			require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
			ms := n.mounted(sid)
			_, _, _, err := ms.mountedStore().Fence()
			require.NoError(t, err)
			const limit = 10 * time.Second
			assess := func() fencedShardAssessment {
				return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
			}
			if retry {
				ms.recordCatchupFailure()
			}
			assess()
			n.clk.Advance(limit)
			n.heartbeat(sid)
			expired := assess()
			require.Equal(t, "time", expired.triggerReason)
			ctx, cancel := context.WithCancel(n.ctx)
			defer cancel()
			ms.catchupMu.Lock()
			ms.catchupCancel = cancel
			ms.catchupMu.Unlock()
			before := ms.mountedStore().AppliedLSN()
			n.installFrom(src, sid, func() {
				require.Greater(t, ms.mountedStore().AppliedLSN(), before)
				escalated := n.node.escalateStuckFencedShard(ms, expired)
				require.False(t, escalated, "the old timeout discarded the installed snapshot")
				require.NoError(t, ctx.Err())
			})
		})
	}
}

// TestReproH3AbortedEscalationRestartsCatchup verifies that if escalation
// cancels an active catchup and then aborts (due to progress completing while
// waiting or a storage fault during EscalateStuckFenced), catchup is restarted
// so the fenced follower is not left idle.
func TestReproH3AbortedEscalationRestartsCatchup(t *testing.T) {
	for _, tc := range []string{"progress_during_wait", "escalate_marker_fault"} {
		t.Run(tc, func(t *testing.T) {
			n := newStuckWALNode(t, 5962)
			src := newStuckWALNode(t, 5963)
			sid := n.queues[0]
			tbl := n.tableFor(sid)
			require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
			ms := n.mounted(sid)
			store := ms.mountedStore()
			const limit = 10 * time.Second
			assess := func() fencedShardAssessment {
				return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
			}

			n.installFrom(src, sid, func() {})
			failedLSN := store.AppliedLSN()
			require.NoError(t, src.writeShard(sid, false))
			require.NoError(t, src.wal().SealActiveSegment())
			if tc == "progress_during_wait" {
				require.NoError(t, src.wal().ReplayShardRange(sid, failedLSN+1, 0, func(rec wal.Record) error {
					return ms.replica.applyCatchupBatchWithDrain(n.ctx, []wal.Record{rec}, failedLSN, nil)
				}))
			}
			_, durable, _, _ := store.WALState()

			assess()
			n.clk.Advance(limit)
			n.heartbeat(sid)
			expired := assess()
			require.Equal(t, "time", expired.triggerReason)

			if tc == "escalate_marker_fault" {
				n.disks.markerFault.Store(stuckMarkerWriteFault)
			}

			// Enable transport after ReconcileTable so maybeStartCatchup is active
			// only when escalation's abort path invokes it.
			n.node.transport = NewMemTransport(n.clk)

			ctx, cancel := context.WithCancel(n.ctx)
			defer cancel()
			ms.catchupMu.Lock()
			ms.catchupCancel = cancel
			ms.catchupWG.Add(1)
			ms.catchupMu.Unlock()
			drained := make(chan error, 1)
			go func() {
				defer ms.catchupWG.Done()
				<-ctx.Done()
				if tc == "progress_during_wait" {
					drained <- ms.replica.drainCatchupOverlay(n.ctx, durable)
					return
				}
				drained <- nil
			}()

			require.False(t, n.node.escalateStuckFencedShard(ms, expired))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.NoError(t, <-drained)
			require.False(t, n.wal().IsShardForgotten(sid))

			ms.catchupMu.Lock()
			restarted := ms.catchingUp && ms.catchupCancel != nil
			ms.catchupMu.Unlock()
			require.True(t, restarted, "aborted post-cancel escalation must restart catchup for fenced follower")
		})
	}
}

// TestReproH4TimerSurvivesUnfence verifies that unfencing a follower via
// ReconcileTable (or Replica's OnUnfence hook) resets fenced tracking so a
// subsequent fence starts with a fresh timer.
func TestReproH4TimerSurvivesUnfence(t *testing.T) {
	for _, reset := range []bool{true, false} {
		for _, retry := range []bool{false, true} {
			t.Run(map[bool]string{true: "control_reset", false: "reconcile_only"}[reset]+map[bool]string{true: "_retry", false: "_first"}[retry], func(t *testing.T) {
				n := newStuckWALNode(t, 5960)
				src := newStuckWALNode(t, 5961)
				sid := n.queues[0]
				tbl := n.tableFor(sid)
				require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
				ms := n.mounted(sid)
				store := ms.mountedStore()
				const limit = 10 * time.Second
				assess := func() fencedShardAssessment {
					return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
				}
				n.installFrom(src, sid, func() {})
				if retry {
					ms.recordCatchupFailure()
				}
				assess()
				n.clk.Advance(limit)
				require.True(t, store.IsFenced())

				next := tbl.Clone()
				next.Version++
				require.NoError(t, n.node.ReconcileTable(n.ctx, next))
				require.False(t, store.IsFenced(), "reconcile did not unfence the follower")
				tbl = next
				if reset {
					n.node.resetFencedTracking(ms)
				}
				_, _, _, err := store.Fence()
				require.NoError(t, err)
				n.heartbeat(sid)
				st := assess()
				got := n.node.escalateStuckFencedShard(ms, st)
				require.Zero(t, st.fencedDur, "the new fence inherited the old timer")
				require.False(t, got)
			})
		}
	}
}
