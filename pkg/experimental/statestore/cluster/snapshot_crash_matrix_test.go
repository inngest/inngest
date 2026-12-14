package cluster

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// Stage 1.5: Unified Snapshot Crash Matrix over all 7 engine factories
// ============================================================================

// stage3XFail records a named expected failure for behavior that Stage 3 will
// implement. It MUST specify a concrete expected error (wantErr and/or
// wantSubstr) so unrelated setup/runtime failures can never be silently
// absorbed. If the assertion unexpectedly passes against current code, the
// test fails loudly so the xfail entry is removed immediately.
type stage3XFail struct {
	stage3Item string
	reason     string
	wantErr    error
	wantSubstr string
}

var (
	errStage3IdemNoFileSnapStore   = errors.New("in-memory IdemStore does not implement FileSnapshotStore yet")
	errStage3CorruptSnapAccepted   = errors.New("corrupted snapshot chunk was accepted without checksum/integrity error at finalize/install")
	errStage3IdemNoEngineTagCheck  = errors.New("in-memory IdemStore did not reject mismatched engine tag with ErrSnapshotEngineMismatch")
	errStage3ReadBlockedDuringWipe = errors.New("concurrent read blocked across WipeForInstall instead of failing fast with transient error")
	errStage3ReadAllowedDuringWipe = errors.New("read succeeded during active wipe instead of failing fast with transient error")
	errStage3RunColdLoadLivelock   = errors.New("run LoadItemsByID livelocked retrying ErrInvalidColdLoc after WipeForInstall")
	errStage3RunWipeNotFenced      = errors.New("run engine latched NeedsCatchup after WipeForInstall but stayed unfenced")
)

func assertOrExpectStage3XFail(t *testing.T, factoryName string, xf *stage3XFail, err error) {
	t.Helper()
	if xf == nil {
		require.NoError(t, err)
		return
	}
	if xf.wantErr == nil && xf.wantSubstr == "" {
		t.Fatalf("invalid stage3XFail [%s] on %s: must specify wantErr or wantSubstr", xf.stage3Item, factoryName)
	}
	if err == nil {
		t.Fatalf("UNEXPECTED PASS on %s: %s (%s) now passes — remove this Stage 3 expected failure entry",
			factoryName, xf.stage3Item, xf.reason)
	}
	if xf.wantErr != nil && !errors.Is(err, xf.wantErr) {
		t.Fatalf("UNEXPECTED ERROR on %s for [%s]: got %v, want errors.Is(_, %v)",
			factoryName, xf.stage3Item, err, xf.wantErr)
	}
	if xf.wantSubstr != "" && !strings.Contains(err.Error(), xf.wantSubstr) {
		t.Fatalf("UNEXPECTED ERROR on %s for [%s]: got %q, want substring %q",
			factoryName, xf.stage3Item, err.Error(), xf.wantSubstr)
	}
	t.Logf("EXPECTED FAILURE [%s] on %s: %s (observed: %v)",
		xf.stage3Item, factoryName, xf.reason, err)
}

var errMatrixSimulatedCrash = errors.New("snapshot matrix: simulated power-loss crash")
var errMatrixInjectedInstallRecovery = errors.New("snapshot matrix: injected crash during install recovery")

// ============================================================================
// Crashable & Hookable Filesystem Wrappers (sys.FileStore + vfs.FS)
// ============================================================================

type matrixSimFSHooks struct {
	onOpen      func(name string) error
	onPwrite    func(name string, off int64, p []byte) error
	onFdatasync func(name string) error
	onRemove    func(name string) error
	onRename    func(oldName, newName string) error
	onSyncDir   func() error
}

// matrixHookFS wraps a *sim.SimFS with per-open crash isolation (so closing an
// abandoned pre-crash store never writes to the post-crash SimFS) and optional
// fault/pause hooks.
type matrixHookFS struct {
	inner   *sim.SimFS
	crashed atomic.Bool

	mu    sync.RWMutex
	hooks matrixSimFSHooks
}

func newMatrixHookFS(inner *sim.SimFS) *matrixHookFS {
	return &matrixHookFS{inner: inner}
}

func (f *matrixHookFS) setHooks(h matrixSimFSHooks) {
	f.mu.Lock()
	f.hooks = h
	f.mu.Unlock()
}

func (f *matrixHookFS) getHooks() matrixSimFSHooks {
	f.mu.RLock()
	h := f.hooks
	f.mu.RUnlock()
	return h
}

func (f *matrixHookFS) markCrashed() {
	f.crashed.Store(true)
}

func (f *matrixHookFS) Open(name string) (sys.File, error) {
	if f.crashed.Load() {
		return nil, errMatrixSimulatedCrash
	}
	if fn := f.getHooks().onOpen; fn != nil {
		if err := fn(name); err != nil {
			return nil, err
		}
	}
	file, err := f.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &matrixHookFile{File: file, fs: f, name: name}, nil
}

func (f *matrixHookFS) Remove(name string) error {
	if f.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := f.getHooks().onRemove; fn != nil {
		if err := fn(name); err != nil {
			return err
		}
	}
	return f.inner.Remove(name)
}

func (f *matrixHookFS) Rename(oldName, newName string) error {
	if f.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := f.getHooks().onRename; fn != nil {
		if err := fn(oldName, newName); err != nil {
			return err
		}
	}
	return f.inner.Rename(oldName, newName)
}

func (f *matrixHookFS) List() ([]string, error) {
	if f.crashed.Load() {
		return nil, errMatrixSimulatedCrash
	}
	return f.inner.List()
}

func (f *matrixHookFS) SyncDir() error {
	if f.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := f.getHooks().onSyncDir; fn != nil {
		if err := fn(); err != nil {
			return err
		}
	}
	return f.inner.SyncDir()
}

type matrixHookFile struct {
	sys.File
	fs   *matrixHookFS
	name string
}

func (mf *matrixHookFile) Pwrite(p []byte, off int64) (int, error) {
	if mf.fs.crashed.Load() {
		return 0, errMatrixSimulatedCrash
	}
	if fn := mf.fs.getHooks().onPwrite; fn != nil {
		if err := fn(mf.name, off, p); err != nil {
			return 0, err
		}
	}
	return mf.File.Pwrite(p, off)
}

func (mf *matrixHookFile) Fdatasync() error {
	if mf.fs.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := mf.fs.getHooks().onFdatasync; fn != nil {
		if err := fn(mf.name); err != nil {
			return err
		}
	}
	return mf.File.Fdatasync()
}

type matrixVFSHooks struct {
	onCreate    func(name string) error
	onRemove    func(name string) error
	onRemoveAll func(name string) error
	onRename    func(oldName, newName string) error
}

// matrixHookVFS wraps a crashable *vfs.MemFS with fault/pause hooks.
type matrixHookVFS struct {
	vfs.FS
	mem     *vfs.MemFS
	crashed atomic.Bool

	mu    sync.RWMutex
	hooks matrixVFSHooks
}

func newMatrixHookVFS(mem *vfs.MemFS) *matrixHookVFS {
	return &matrixHookVFS{FS: mem, mem: mem}
}

func (v *matrixHookVFS) markCrashed() {
	v.crashed.Store(true)
}

func (v *matrixHookVFS) setHooks(h matrixVFSHooks) {
	v.mu.Lock()
	v.hooks = h
	v.mu.Unlock()
}

func (v *matrixHookVFS) getHooks() matrixVFSHooks {
	v.mu.RLock()
	h := v.hooks
	v.mu.RUnlock()
	return h
}

func (v *matrixHookVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if v.crashed.Load() {
		return nil, errMatrixSimulatedCrash
	}
	if fn := v.getHooks().onCreate; fn != nil {
		if err := fn(name); err != nil {
			return nil, err
		}
	}
	return v.FS.Create(name, category)
}

func (v *matrixHookVFS) Remove(name string) error {
	if v.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := v.getHooks().onRemove; fn != nil {
		if err := fn(name); err != nil {
			return err
		}
	}
	return v.FS.Remove(name)
}

func (v *matrixHookVFS) RemoveAll(name string) error {
	if v.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := v.getHooks().onRemoveAll; fn != nil {
		if err := fn(name); err != nil {
			return err
		}
	}
	return v.FS.RemoveAll(name)
}

func (v *matrixHookVFS) Rename(oldName, newName string) error {
	if v.crashed.Load() {
		return errMatrixSimulatedCrash
	}
	if fn := v.getHooks().onRename; fn != nil {
		if err := fn(oldName, newName); err != nil {
			return err
		}
	}
	return v.FS.Rename(oldName, newName)
}

// matrixInterceptTransport wraps an RPCTransport so tests can alter catchup
// responses (e.g., EngineTag mismatch or chunk bit-flip in transit).
type matrixInterceptTransport struct {
	base   RPCTransport
	onResp func(msgID uint8, respID uint8, respPayload []byte) (uint8, []byte, error)
}

func (t *matrixInterceptTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	rID, rPay, err := t.base.Call(ctx, addr, msgID, payload)
	if err != nil || t.onResp == nil {
		return rID, rPay, err
	}
	return t.onResp(msgID, rID, rPay)
}

func (t *matrixInterceptTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	rID, rPay, err := t.base.CallBulk(ctx, addr, msgID, payload)
	if err != nil || t.onResp == nil {
		return rID, rPay, err
	}
	return t.onResp(msgID, rID, rPay)
}

// ============================================================================
// Engine Factory Definitions (all 7 factories)
// ============================================================================

type snapFactoryID string

const (
	snapFactoryRun        snapFactoryID = "run"
	snapFactoryIdemMem    snapFactoryID = "idem_mem"
	snapFactoryIdemPebble snapFactoryID = "idem_pebble"
	snapFactoryKVMem      snapFactoryID = "kv_mem"
	snapFactoryKVPebble   snapFactoryID = "kv_pebble"
	snapFactoryQueueMem   snapFactoryID = "queue_mem_cold"
	snapFactoryQueuePeb   snapFactoryID = "queue_pebble_cold"
)

type snapMatrixFactory struct {
	id        snapFactoryID
	shardKind ShardKind
	hasFile   bool
	isQueue   bool
}

var allSnapMatrixFactories = []snapMatrixFactory{
	{id: snapFactoryRun, shardKind: ShardKindRun, hasFile: true},
	{id: snapFactoryIdemMem, shardKind: ShardKindIdem, hasFile: false},
	{id: snapFactoryIdemPebble, shardKind: ShardKindIdem, hasFile: true},
	{id: snapFactoryKVMem, shardKind: ShardKindKV, hasFile: true},
	{id: snapFactoryKVPebble, shardKind: ShardKindKV, hasFile: true},
	{id: snapFactoryQueueMem, shardKind: ShardKindQueue, hasFile: true, isQueue: true},
	{id: snapFactoryQueuePeb, shardKind: ShardKindQueue, hasFile: true, isQueue: true},
}

// snapMatrixNodeOpts tunes a matrix node instance.
type snapMatrixNodeOpts struct {
	shardID         uint32
	seed            uint64
	commitTracking  bool
	startFenced     bool
	queueForceEvict bool // use MaxKHot=1, MinKHot=1 so items spill into ColdIndex
}

// snapMatrixNode holds one replica's WAL, storage filesystems, and opened
// shard store, supporting deterministic writes, reads, snapshot pin/install,
// abrupt power-loss crash, and reopen across all 7 engine factories.
type snapMatrixNode struct {
	factory snapMatrixFactory
	opts    snapMatrixNodeOpts
	clk     sys.Clock

	// Underlying durable storage state surviving across abrupt crashes.
	rawWALFS  *sim.SimFS
	rawEngFS  *sim.SimFS // coldFS (run, queue) or snapFS/metaFS (idem_mem, kv_mem)
	pebbleMem *vfs.MemFS // crashable MemFS (idem_pebble, kv_pebble, queue_pebble_cold)
	pebbleDir string

	// Per-generation hook wrappers attached to the currently open store.
	walHook    *matrixHookFS
	engHook    *matrixHookFS
	pebbleHook *matrixHookVFS

	// Currently open handles.
	wal      *wal.WAL
	walCoord *wal.NodeWALCoordinator
	store    shardStore
	snap     FileSnapshotStore

	// Concrete typed handles (at most one non-nil).
	runEng   *engine.Engine
	idemSt   *IdemStore
	kvSh     *KVShard
	queueSh  *QueueShard
	coldQ    *coldqueue.ODirectFIFOWheelStore
	qPebIdx  *queueengine.PebbleColdIndex
	qMemIdx  *queueengine.MemColdIndex
	kvSnap   KVSnapshotEngine
	reopened int
}

func newSnapMatrixNode(t *testing.T, f snapMatrixFactory, clk sys.Clock, opts snapMatrixNodeOpts) *snapMatrixNode {
	t.Helper()
	if opts.shardID == 0 {
		opts.shardID = 101
	}
	if opts.seed == 0 {
		opts.seed = 7001
	}
	n := &snapMatrixNode{
		factory:   f,
		opts:      opts,
		clk:       clk,
		rawWALFS:  sim.NewSimFS(sim.NewRand(opts.seed*31 + 1)),
		rawEngFS:  sim.NewSimFS(sim.NewRand(opts.seed*31 + 2)),
		pebbleMem: vfs.NewCrashableMem(),
		pebbleDir: fmt.Sprintf("pebble-%s-%d", f.id, opts.shardID),
	}
	if f.isQueue {
		n.rawEngFS.SetRequireAlignedIO(coldqueue.PageSize)
	}
	require.NoError(t, n.open())
	return n
}

func (n *snapMatrixNode) open() error {
	n.walHook = newMatrixHookFS(n.rawWALFS)
	n.engHook = newMatrixHookFS(n.rawEngFS)
	n.pebbleHook = newMatrixHookVFS(n.pebbleMem)
	return n.openWithPreparedHooks()
}

func (n *snapMatrixNode) openWithPreparedHooks() error {
	return n.openWithHooksAfterWAL(matrixSimFSHooks{})
}

func (n *snapMatrixNode) openWithHooksAfterWAL(postWALHooks matrixSimFSHooks) error {
	w, err := wal.Open(n.walHook, wal.WithClock(n.clk), wal.WithPerShardLSN(true))
	if err != nil {
		return err
	}
	if postWALHooks.onOpen != nil || postWALHooks.onPwrite != nil || postWALHooks.onFdatasync != nil ||
		postWALHooks.onRemove != nil || postWALHooks.onRename != nil || postWALHooks.onSyncDir != nil {
		n.walHook.setHooks(postWALHooks)
	}
	wc := wal.NewNodeWALCoordinator(w, n.clk)
	n.wal = w
	n.walCoord = wc

	cleanupWAL := func() {
		_ = wc.Close()
		n.wal = nil
		n.walCoord = nil
	}

	switch n.factory.id {
	case snapFactoryRun:
		eng, err := engine.New(
			engine.WithClock(n.clk),
			engine.WithShardID(n.opts.shardID),
			engine.WithSharedWAL(wc),
			engine.WithColdStore(n.engHook, cold.WithSyncIO(true), cold.WithClock(n.clk)),
			engine.WithArenaBytes(4<<20),
			engine.WithMaxRuns(1024),
			engine.WithKeyTTL(24*time.Hour),
			engine.WithCommitTracking(n.opts.commitTracking),
			engine.WithStartFenced(n.opts.startFenced),
		)
		if err != nil {
			cleanupWAL()
			return err
		}
		n.runEng = eng
		n.store = eng
		n.snap = runEngineSnapshot{Engine: eng}
		return nil

	case snapFactoryIdemMem:
		st, err := NewIdemStore(IdemStoreConfig{
			ShardID:        n.opts.shardID,
			Clock:          n.clk,
			WALCoord:       wc,
			SnapFS:         n.engHook,
			DefaultTTL:     24 * time.Hour,
			CommitTracking: n.opts.commitTracking,
			StartFenced:    n.opts.startFenced,
		})
		if err != nil {
			cleanupWAL()
			return err
		}
		n.idemSt = st
		n.store = st
		n.snap = nil // Stage 3.6 converts in-memory idem to FileSnapshotStore.
		return nil

	case snapFactoryIdemPebble:
		st, err := NewIdemStore(IdemStoreConfig{
			ShardID:             n.opts.shardID,
			Clock:               n.clk,
			WALCoord:            wc,
			PebbleDir:           n.pebbleDir,
			PebbleFS:            n.pebbleHook,
			PebbleCacheBytes:    8 << 20,
			PebbleMemTableBytes: 256 << 10,
			DefaultTTL:          24 * time.Hour,
			CommitTracking:      n.opts.commitTracking,
			StartFenced:         n.opts.startFenced,
		})
		if err != nil {
			cleanupWAL()
			return err
		}
		n.idemSt = st
		n.store = st
		n.snap = st.FileSnapshotStore()
		return nil

	case snapFactoryKVMem:
		backend := NewMemKVSnapshotterWithFS(nil, n.engHook)
		sh, err := OpenKVShard(KVShardConfig{
			ShardID:        n.opts.shardID,
			Clock:          n.clk,
			WALCoord:       wc,
			Backend:        backend,
			OverlayBytes:   2 << 20,
			CommitTracking: n.opts.commitTracking,
			StartFenced:    n.opts.startFenced,
		})
		if err != nil {
			cleanupWAL()
			return err
		}
		n.kvSnap = backend
		n.kvSh = sh
		n.store = sh
		n.snap = sh
		return nil

	case snapFactoryKVPebble:
		backend, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           n.pebbleDir,
			FS:            n.pebbleHook,
			MemTableBytes: 256 << 10,
		})
		if err != nil {
			cleanupWAL()
			return err
		}
		sh, err := OpenKVShard(KVShardConfig{
			ShardID:        n.opts.shardID,
			Clock:          n.clk,
			WALCoord:       wc,
			Backend:        backend,
			OverlayBytes:   2 << 20,
			CommitTracking: n.opts.commitTracking,
			StartFenced:    n.opts.startFenced,
		})
		if err != nil {
			_ = backend.Close()
			cleanupWAL()
			return err
		}
		n.kvSnap = backend
		n.kvSh = sh
		n.store = sh
		n.snap = sh
		return nil

	case snapFactoryQueueMem, snapFactoryQueuePeb:
		coldStore, err := coldqueue.Open(coldqueue.Options{
			FS:                    n.engHook,
			Clock:                 n.clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			cleanupWAL()
			return err
		}
		var coldIdx queueengine.ColdIndex
		if n.factory.id == snapFactoryQueuePeb {
			pIdx, pErr := queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
				Dir:           n.pebbleDir,
				FS:            n.pebbleHook,
				MemTableBytes: 256 << 10,
			})
			if pErr != nil {
				_ = coldStore.Close()
				cleanupWAL()
				return pErr
			}
			n.qPebIdx = pIdx
			coldIdx = pIdx
		} else {
			mIdx := queueengine.NewMemColdIndex()
			n.qMemIdx = mIdx
			coldIdx = mIdx
		}
		maxKHot := 64
		minKHot := 32
		if n.factory.id == snapFactoryQueuePeb || n.opts.queueForceEvict {
			maxKHot = 1
			minKHot = 1
		}
		qs, err := OpenQueueShard(QueueShardConfig{
			ShardID:                 n.opts.shardID,
			VShard:                  coldqueue.VShardID(n.opts.shardID),
			Clock:                   n.clk,
			WALCoord:                wc,
			ColdStore:               coldStore,
			ColdIndex:               coldIdx,
			StartFenced:             n.opts.startFenced,
			CommitTracking:          n.opts.commitTracking,
			DeferApply:              false,
			AutoPersistInWAL:        !n.opts.commitTracking,
			OverlayBytes:            2 << 20,
			MaxKHot:                 maxKHot,
			MinKHot:                 minKHot,
			L0SlotMaxBytes:          1024,
			DefaultProvisionalTTLMS: 2000,
			DefaultLeaseTTLMS:       5000,
		})
		if err != nil {
			_ = coldStore.Close()
			if n.qPebIdx != nil {
				_ = n.qPebIdx.Close()
				n.qPebIdx = nil
			}
			cleanupWAL()
			return err
		}
		n.coldQ = coldStore
		n.queueSh = qs
		n.store = qs
		n.snap = qs
		return nil

	default:
		cleanupWAL()
		return fmt.Errorf("unknown factory %q", n.factory.id)
	}
}

func (n *snapMatrixNode) closeHandles() {
	switch n.factory.id {
	case snapFactoryRun:
		if n.runEng != nil {
			_ = n.runEng.Close()
			n.runEng = nil
		}
	case snapFactoryIdemMem, snapFactoryIdemPebble:
		if n.idemSt != nil {
			_ = n.idemSt.Close()
			n.idemSt = nil
		}
	case snapFactoryKVMem, snapFactoryKVPebble:
		if n.kvSh != nil {
			_ = n.kvSh.Close()
			n.kvSh = nil
		}
		n.kvSnap = nil
	case snapFactoryQueueMem, snapFactoryQueuePeb:
		if n.queueSh != nil {
			_ = n.queueSh.Close()
			n.queueSh = nil
		}
		n.coldQ = nil
		n.qPebIdx = nil
		n.qMemIdx = nil
	}
	if n.walCoord != nil {
		_ = n.walCoord.Close()
		n.walCoord = nil
		n.wal = nil
	}
	n.store = nil
	n.snap = nil
}

// crashAbrupt simulates abrupt power loss (SIGKILL / power cut):
//  1. Isolates the pre-crash SimFS hooks so abandoning/closing old handles
//     cannot write a single byte to the post-crash disk.
//  2. Snapshots the synced Pebble MemFS state via CrashClone BEFORE closing
//     the old Pebble DB on the abandoned pre-crash MemFS.
//  3. Drops all un-Fdatasynced/un-SyncDired state on SimFS via PowerLossDropAll.
//  4. Releases pre-crash goroutines and off-heap mmaps cleanly.
func (n *snapMatrixNode) crashAbrupt() {
	if n.walHook != nil {
		n.walHook.markCrashed()
	}
	if n.engHook != nil {
		n.engHook.markCrashed()
	}
	if n.pebbleHook != nil {
		n.pebbleHook.markCrashed()
	}
	if n.pebbleMem != nil {
		n.pebbleMem = n.pebbleMem.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	}
	if n.rawWALFS != nil {
		n.rawWALFS.Crash(sim.PowerLossDropAll)
	}
	if n.rawEngFS != nil {
		n.rawEngFS.Crash(sim.PowerLossDropAll)
	}
	if n.runEng != nil {
		n.runEng.AbandonAfterCrash()
		n.runEng = nil
	}
	n.closeHandles()
}

func (n *snapMatrixNode) freezeDiskForAbruptCrash() {
	if n.walHook != nil {
		n.walHook.markCrashed()
	}
	if n.engHook != nil {
		n.engHook.markCrashed()
	}
	if n.pebbleHook != nil {
		n.pebbleHook.markCrashed()
	}
}

func (n *snapMatrixNode) crashAndReopen(t *testing.T) {
	t.Helper()
	n.crashAbrupt()
	n.reopened++
	require.NoError(t, n.open())
}

func (n *snapMatrixNode) reopenWithHooks(
	walHooks matrixSimFSHooks,
	engHooks matrixSimFSHooks,
	pebHooks matrixVFSHooks,
) error {
	n.reopened++
	n.walHook = newMatrixHookFS(n.rawWALFS)
	n.walHook.setHooks(walHooks)
	n.engHook = newMatrixHookFS(n.rawEngFS)
	n.engHook.setHooks(engHooks)
	n.pebbleHook = newMatrixHookVFS(n.pebbleMem)
	n.pebbleHook.setHooks(pebHooks)
	return n.openWithPreparedHooks()
}

// reopenWithPostWALOpenHooks opens the WAL cleanly (allowing wal.Open segment
// redirty/truncation recovery to finish) and then arms postWALHooks right before
// opening the shard engine, targeting install/quarantine recovery writes rather
// than wal.Open's own startup redirty.
func (n *snapMatrixNode) reopenWithPostWALOpenHooks(
	postWALHooks matrixSimFSHooks,
	engHooks matrixSimFSHooks,
	pebHooks matrixVFSHooks,
) error {
	n.reopened++
	n.walHook = newMatrixHookFS(n.rawWALFS)
	n.engHook = newMatrixHookFS(n.rawEngFS)
	n.engHook.setHooks(engHooks)
	n.pebbleHook = newMatrixHookVFS(n.pebbleMem)
	n.pebbleHook.setHooks(pebHooks)
	return n.openWithHooksAfterWAL(postWALHooks)
}

func (n *snapMatrixNode) needsCatchup() bool {
	if n.snap != nil {
		return n.snap.NeedsCatchup()
	}
	if n.idemSt != nil {
		return n.idemSt.NeedsCatchup()
	}
	return false
}

func (n *snapMatrixNode) wireReplica(cfg *ReplicaConfig) {
	cfg.Kind = n.factory.shardKind
	switch n.factory.id {
	case snapFactoryRun:
		cfg.Engine = n.runEng
	case snapFactoryIdemMem, snapFactoryIdemPebble:
		cfg.IdemStore = n.idemSt
	default:
		cfg.Store = n.store
	}
}

// matrixOpTimeout bounds each read and write in the matrix.  a read that
// waits for a commit that never comes fails the test in seconds and does not
// wait for the go test timeout.
const matrixOpTimeout = 5 * time.Second

// matrixCatchupTimeout bounds one full catch-up through the Replica.
const matrixCatchupTimeout = 60 * time.Second

// Deterministic logical keys/values indexed by integer idx.
func matrixRunID(idx int) ulid.ULID {
	var id ulid.ULID
	binary.BigEndian.PutUint64(id[0:8], 1_700_000_000_000+uint64(idx))
	binary.BigEndian.PutUint64(id[8:16], uint64(idx+1)*0x9e3779b97f4a7c15)
	return id
}

func matrixKVKey(idx int) kvstore.Key {
	var tenant [32]byte
	tenant[0] = 0x42
	k, err := kvstore.NewKey(tenant, kvstore.KindValue, "snap-matrix", fmt.Sprintf("k-%04d", idx))
	if err != nil {
		panic(err)
	}
	return k
}

func matrixQueuePtr(idx int) stqueue.PointerKey {
	// Place items across a few pointers so both hot and cold spill paths run.
	return queueTestPtr(1, 1, uint64(idx%2+1))
}

func matrixQueueItemID(idx int) string {
	return fmt.Sprintf("q-item-%04d", idx)
}

func matrixPayload(idx int) string {
	return fmt.Sprintf("snap-matrix-payload-%04d-%s", idx, strings.Repeat("v", 64))
}

// matrixPayloadGen returns the sender value for gen 0 and a different value
// for each receiver generation, so a stale receiver value cannot pass a read.
func matrixPayloadGen(idx, gen int) string {
	if gen == 0 {
		return matrixPayload(idx)
	}
	return fmt.Sprintf("stale-g%d-payload-%04d-%s", gen, idx, strings.Repeat("s", 64))
}

// matrixIdemRunID returns the run ID that an idempotency claim stores for
// idx.  receiver generations claim the same key with a different run ID.
func matrixIdemRunID(idx, gen int) ulid.ULID {
	return matrixRunID(idx + gen*100_000)
}

// seedWrite performs a single committed write on a standalone node (one not
// driven by a Replica/Replicator), temporarily toggling CommitTracking off so
// Finish commits locally without waiting for a quorum replicator.
func (n *snapMatrixNode) seedWrite(ctx context.Context, idx int) error {
	return n.seedOp(func() error { return n.write(ctx, idx) })
}

// seedOp runs op on a standalone node and commits it locally.
func (n *snapMatrixNode) seedOp(op func() error) error {
	if n.opts.commitTracking {
		n.store.EnableCommitTracking(false)
		defer n.store.EnableCommitTracking(true)
	}
	if err := op(); err != nil {
		return err
	}
	_, dur, _, _ := n.store.WALState()
	if dur > 0 {
		if err := n.wal.PersistCommittedLSN(n.opts.shardID, dur); err != nil {
			return err
		}
		n.store.SetCommittedLSN(dur)
	}
	return nil
}

// seedReceiverState gives a receiver its own history before an install.  it
// writes stale values for keys the sender also has, deletes some of them,
// checkpoints, and writes more records after the checkpoint so they are only
// in the WAL and the overlay.  the part before the checkpoint is short, so
// the WAL checkpoint stays below the sender snapshot LSN and the WAL extends
// above it.  an install that keeps any receiver state fails the reads after
// it.  it returns the keys that only the receiver wrote.
func seedReceiverState(t *testing.T, ctx context.Context, recv *snapMatrixNode) []int {
	t.Helper()
	_, err := recv.store.AppendTermBarrier(1)
	require.NoError(t, err)
	seed := func(op func() error) {
		t.Helper()
		require.NoError(t, recv.seedOp(op), "factory=%s receiver seed", recv.factory.id)
	}
	seed(func() error { return recv.writeGen(ctx, 0, 1) })
	seed(func() error { return recv.writeGen(ctx, 1, 1) })
	seed(func() error { return recv.del(ctx, 1, 1) })
	require.NoError(t, recv.flushAndCheckpoint(ctx))

	seed(func() error { return recv.writeGen(ctx, 2, 1) })
	seed(func() error { return recv.writeGen(ctx, 3, 1) })
	seed(func() error { return recv.del(ctx, 3, 1) })
	if recv.factory.shardKind == ShardKindKV {
		seed(func() error { return recv.writeGen(ctx, 2, 2) })
	}
	receiverOnly := make([]int, 0, 24)
	for i := 100; i < 124; i++ {
		seed(func() error { return recv.writeGen(ctx, i, 1) })
		receiverOnly = append(receiverOnly, i)
	}
	seed(func() error { return recv.del(ctx, 100, 1) })
	seed(func() error { return recv.del(ctx, 101, 1) })
	return receiverOnly
}

func (n *snapMatrixNode) write(ctx context.Context, idx int) error {
	return n.writeGen(ctx, idx, 0)
}

// writeGen writes key idx with the value of generation gen.  gen 0 is the
// sender value.
func (n *snapMatrixNode) writeGen(ctx context.Context, idx, gen int) error {
	ctx, cancel := context.WithTimeout(ctx, matrixOpTimeout)
	defer cancel()
	val := matrixPayloadGen(idx, gen)
	switch n.factory.id {
	case snapFactoryRun:
		id := matrixRunID(idx)
		if _, err := n.runEng.CreateRecord(ctx, record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:   id,
				Body: []byte("meta-" + val),
			},
			Events: [][]byte{[]byte("ev-" + val)},
		}); err != nil {
			return err
		}
		_, err := n.runEng.AppendItem(ctx, record.AppendItemReq{
			ID:     id,
			ItemID: "step-0",
			Data:   []byte(val),
		})
		return err

	case snapFactoryIdemMem, snapFactoryIdemPebble:
		_, st, err := n.idemSt.Claim(ctx, "acct-1", fmt.Sprintf("idem-k-%04d", idx), matrixIdemRunID(idx, gen), 24*time.Hour)
		if err != nil {
			return err
		}
		if st != IdemClaimCreated && st != IdemClaimExists {
			return fmt.Errorf("unexpected idem status %v", st)
		}
		return nil

	case snapFactoryKVMem, snapFactoryKVPebble:
		return n.kvSh.WithTable(func(tbl *kvengine.Table) error {
			_, err := tbl.Set(ctx, kvstore.SetReq{
				Key:   matrixKVKey(idx),
				Value: []byte(val),
			})
			return err
		})

	case snapFactoryQueueMem, snapFactoryQueuePeb:
		return n.queueSh.WithTable(func(tbl *queueengine.Table) error {
			_, err := tbl.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: matrixQueuePtr(idx),
				ItemID:  []byte(matrixQueueItemID(idx)),
				GroupID: queueTestGroupID(uint64(idx + 1)),
				AtMS:    n.clk.NowMS() + int64((idx+1)*100),
				Payload: []byte(val),
			})
			return err
		})

	default:
		return fmt.Errorf("unknown factory %q", n.factory.id)
	}
}

// del deletes key idx.  gen names the generation that wrote it, because an
// idempotency tombstone must carry the run ID of the claim.
func (n *snapMatrixNode) del(ctx context.Context, idx, gen int) error {
	ctx, cancel := context.WithTimeout(ctx, matrixOpTimeout)
	defer cancel()
	switch n.factory.id {
	case snapFactoryRun:
		return n.runEng.DeleteRecord(ctx, record.DeleteRecordReq{ID: matrixRunID(idx)})
	case snapFactoryIdemMem, snapFactoryIdemPebble:
		return n.idemSt.TombstoneWithRunID(ctx, "acct-1", fmt.Sprintf("idem-k-%04d", idx), matrixIdemRunID(idx, gen), 0)
	case snapFactoryKVMem, snapFactoryKVPebble:
		return n.kvSh.WithTable(func(tbl *kvengine.Table) error {
			return tbl.Delete(ctx, kvstore.DeleteReq{Key: matrixKVKey(idx)})
		})
	case snapFactoryQueueMem, snapFactoryQueuePeb:
		return n.queueSh.WithTable(func(tbl *queueengine.Table) error {
			return tbl.CancelItem(ctx, stqueue.CancelItemReq{
				Pointer:    matrixQueuePtr(idx),
				ItemIDHash: stqueue.HashItemID([]byte(matrixQueueItemID(idx))),
				GroupID:    queueTestGroupID(uint64(idx + 1)),
			})
		})
	default:
		return fmt.Errorf("unknown factory %q", n.factory.id)
	}
}

// verifyAbsent checks that none of idxs is readable.
func (n *snapMatrixNode) verifyAbsent(t *testing.T, ctx context.Context, idxs []int) {
	t.Helper()
	for _, i := range idxs {
		found, val, err := n.read(ctx, i)
		require.NoError(t, err, "factory=%s read(%d)", n.factory.id, i)
		require.False(t, found, "factory=%s receiver key %d survived the install (value %q)", n.factory.id, i, val)
	}
}

func (n *snapMatrixNode) read(ctx context.Context, idx int) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, matrixOpTimeout)
	defer cancel()
	switch n.factory.id {
	case snapFactoryRun:
		id := matrixRunID(idx)
		exists, err := n.runEng.RecordExists(ctx, id)
		if err != nil || !exists {
			return false, "", err
		}
		items, err := n.runEng.LoadItemsByID(ctx, id, []string{"step-0"})
		if err != nil {
			return false, "", err
		}
		b, ok := items["step-0"]
		return ok, string(b), nil

	case snapFactoryIdemMem, snapFactoryIdemPebble:
		runID, st, err := n.idemSt.LookupContext(ctx, "acct-1", fmt.Sprintf("idem-k-%04d", idx))
		if err != nil {
			return false, "", err
		}
		if st != IdemClaimExists {
			return false, "", nil
		}
		return true, runID.String(), nil

	case snapFactoryKVMem, snapFactoryKVPebble:
		var (
			found bool
			got   string
		)
		err := n.kvSh.WithTable(func(tbl *kvengine.Table) error {
			_, val, gErr := tbl.Get(ctx, matrixKVKey(idx), nil)
			if errors.Is(gErr, kvstore.ErrNotFound) {
				return nil
			}
			if gErr != nil {
				return gErr
			}
			found = true
			got = string(val)
			return nil
		})
		return found, got, err

	case snapFactoryQueueMem, snapFactoryQueuePeb:
		var (
			found bool
			got   string
		)
		err := n.queueSh.WithTable(func(tbl *queueengine.Table) error {
			it, gErr := tbl.GetItem(ctx, stqueue.HashItemID([]byte(matrixQueueItemID(idx))))
			if errors.Is(gErr, stqueue.ErrNotFound) {
				return nil
			}
			if gErr != nil {
				return gErr
			}
			found = true
			got = string(it.Payload)
			return nil
		})
		return found, got, err

	default:
		return false, "", fmt.Errorf("unknown factory %q", n.factory.id)
	}
}

func (n *snapMatrixNode) expectedVal(idx int) string {
	switch n.factory.id {
	case snapFactoryIdemMem, snapFactoryIdemPebble:
		return matrixRunID(idx).String()
	default:
		return matrixPayload(idx)
	}
}

func (n *snapMatrixNode) verifyCommittedPrefix(t *testing.T, ctx context.Context, count int) {
	t.Helper()
	for i := range count {
		found, val, err := n.read(ctx, i)
		require.NoError(t, err, "factory=%s read(%d)", n.factory.id, i)
		require.True(t, found, "factory=%s item %d missing", n.factory.id, i)
		require.Equal(t, n.expectedVal(i), val, "factory=%s item %d value mismatch", n.factory.id, i)
	}
	found, _, err := n.read(ctx, count)
	require.NoError(t, err, "factory=%s read(%d) beyond prefix", n.factory.id, count)
	require.False(t, found, "factory=%s item %d should not exist beyond committed prefix", n.factory.id, count)
}

func (n *snapMatrixNode) flushAndCheckpoint(ctx context.Context) error {
	_, dur, _, _ := n.store.WALState()
	if n.opts.commitTracking && dur > n.store.CommittedLSN() {
		n.store.SetCommittedLSN(dur)
	}
	switch n.factory.id {
	case snapFactoryRun:
		return n.runEng.FlushDirtyForSnapshot(ctx, dur, 0)
	case snapFactoryIdemMem:
		return n.idemSt.ReclaimWAL()
	case snapFactoryIdemPebble:
		if err := n.snap.FlushForSnapshot(ctx, dur, 0); err != nil {
			return err
		}
		return n.idemSt.ReclaimWAL()
	case snapFactoryKVMem, snapFactoryKVPebble:
		if err := n.kvSh.FlushForSnapshot(ctx, dur, 0); err != nil {
			return err
		}
		return n.kvSh.ReclaimWAL()
	case snapFactoryQueueMem, snapFactoryQueuePeb:
		if n.factory.id == snapFactoryQueuePeb || n.opts.queueForceEvict {
			_, _ = n.queueSh.MaintainCold(ctx, n.clk.NowMS())
		}
		if err := n.queueSh.FlushForSnapshot(ctx, dur, 0); err != nil {
			return err
		}
		return n.queueSh.ReclaimWAL()
	default:
		return nil
	}
}

type snapFilePayload struct {
	file SnapshotFile
	data []byte
}

type capturedSnapshot struct {
	term       uint64
	snapLSN    uint64
	prefixHash uint64
	files      []snapFilePayload
	idemBlob   []byte // populated only for idem_mem
}

func (n *snapMatrixNode) captureSnapshot(t *testing.T, ctx context.Context, minSnapLSN uint64) capturedSnapshot {
	t.Helper()
	term, dur, _, hash := n.store.WALState()
	if minSnapLSN == 0 {
		minSnapLSN = dur
	}
	if n.opts.commitTracking && dur > n.store.CommittedLSN() {
		n.store.SetCommittedLSN(dur)
	}

	if n.factory.id == snapFactoryIdemMem {
		blob, actualLSN, err := n.idemSt.SnapshotUpToWithLSN(minSnapLSN)
		require.NoError(t, err)
		actualTerm, actualHash := n.lookupAnchor(t, actualLSN, term, hash)
		return capturedSnapshot{
			term:       actualTerm,
			snapLSN:    actualLSN,
			prefixHash: actualHash,
			idemBlob:   blob,
		}
	}

	if n.factory.isQueue && (n.factory.id == snapFactoryQueuePeb || n.opts.queueForceEvict) {
		_, _ = n.queueSh.MaintainCold(ctx, n.clk.NowMS())
	}
	require.NoError(t, n.snap.FlushForSnapshot(ctx, minSnapLSN, 0))

	var (
		pinID     uint64
		hasPinID  bool
		actualLSN uint64
		files     []SnapshotFile
		unpin     func()
		err       error
	)
	if ps, ok := n.snap.(PinnedSnapshotStore); ok {
		pinID, actualLSN, files, unpin, err = ps.PinSnapshotWithHandle(minSnapLSN)
		hasPinID = true
	} else {
		actualLSN, files, unpin, err = n.snap.PinSnapshot(minSnapLSN)
	}
	require.NoError(t, err)
	defer unpin()

	payloads := make([]snapFilePayload, 0, len(files))
	buf := make([]byte, 64<<10)
	for _, sf := range files {
		data := make([]byte, 0, sf.Size)
		for off := int64(0); off < sf.Size; {
			var (
				nr   int
				rErr error
			)
			if hasPinID {
				nr, rErr = n.snap.(PinnedSnapshotStore).ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
			} else {
				nr, rErr = n.snap.ReadSnapshotChunk(sf.Family, sf.Name, off, buf)
			}
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("read snapshot chunk %s: %v", sf.Name, rErr)
			}
			if nr > 0 {
				data = append(data, buf[:nr]...)
				off += int64(nr)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		payloads = append(payloads, snapFilePayload{file: sf, data: data})
	}
	actualTerm, actualHash := n.lookupAnchor(t, actualLSN, term, hash)
	return capturedSnapshot{
		term:       actualTerm,
		snapLSN:    actualLSN,
		prefixHash: actualHash,
		files:      payloads,
	}
}

func (n *snapMatrixNode) lookupAnchor(t *testing.T, targetLSN, fallbackTerm, fallbackHash uint64) (uint64, uint64) {
	t.Helper()
	if targetLSN == 0 {
		return fallbackTerm, 0
	}
	if st, ok := n.wal.ShardState(n.opts.shardID); ok && st.DurableLSN == targetLSN && st.PrefixHash != 0 {
		return st.LastTerm, st.PrefixHash
	}
	if anc, ok := n.wal.ShardResetAnchor(n.opts.shardID); ok && anc.LSN == targetLSN && anc.PrefixHash != 0 {
		return anc.Term, anc.PrefixHash
	}
	var (
		foundTerm uint64
		foundHash uint64
		found     bool
	)
	err := n.wal.ReplayShardRange(n.opts.shardID, targetLSN, targetLSN, func(rec wal.Record) error {
		if rec.LSN == targetLSN {
			foundTerm = rec.Term
			foundHash = rec.PrefixHash
			found = true
		}
		return nil
	})
	require.NoError(t, err)
	if found {
		return foundTerm, foundHash
	}
	return fallbackTerm, fallbackHash
}

func (n *snapMatrixNode) installCapturedSnapshot(snap capturedSnapshot, chunkSize int) error {
	if n.factory.id == snapFactoryIdemMem {
		return n.idemSt.Restore(snap.idemBlob, snap.term, snap.snapLSN, snap.prefixHash)
	}
	if err := n.snap.WipeForInstall(); err != nil {
		return err
	}
	for _, fp := range snap.files {
		cs := chunkSize
		if cs <= 0 {
			// Split small files into ~4 chunks while keeping 4 MiB cold blocks
			// fast (<= 16 Pwrites per block under -race).
			cs = max(len(fp.data)/4, 64)
			if cs > 256<<10 {
				cs = 256 << 10
			}
		}
		for off := 0; off < len(fp.data); off += cs {
			end := min(off+cs, len(fp.data))
			if err := n.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, int64(off), fp.data[off:end]); err != nil {
				n.snap.AbortSnapshotInstall()
				return err
			}
		}
		if err := n.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name); err != nil {
			n.snap.AbortSnapshotInstall()
			return err
		}
	}
	if err := n.snap.ResetFromSnapshot(snap.term, snap.snapLSN, snap.prefixHash); err != nil {
		n.snap.AbortSnapshotInstall()
		return err
	}
	return nil
}

// ============================================================================
// 2-Node Replica Cluster Helper (all 7 factories)
// ============================================================================

type matrixReplicaCluster struct {
	clk          sys.Clock
	coord        *MemCoordinator
	mt           *MemTransport
	tbl          *Table
	shardID      uint32
	primaryID    string
	followerID   string
	primaryAddr  string
	followerAddr string

	primaryNode  *snapMatrixNode
	followerNode *snapMatrixNode
	primaryRep   *Replica
	followerRep  *Replica
}

func newMatrixReplicaCluster(
	t *testing.T,
	f snapMatrixFactory,
	clk sys.Clock,
	seed uint64,
	wrapFollowerTransport func(RPCTransport) RPCTransport,
) *matrixReplicaCluster {
	t.Helper()
	cl := newMatrixPrimaryClusterStopped(t, f, clk, seed)
	fNode := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:        cl.shardID,
		seed:           seed + 500,
		commitTracking: true,
		startFenced:    true,
	})
	// the follower applies the table first.  the primary then finds it on
	// the first connect, which matters with a SimClock that no test advances.
	cl.attachFollower(t, fNode, wrapFollowerTransport)
	cl.startPrimary(t)
	return cl
}

// newMatrixPrimaryCluster starts a two-node cluster with only the primary
// Replica running.  the follower is out of InSync, so the primary commits
// alone until attachFollower and a catch-up add the follower.
func newMatrixPrimaryCluster(t *testing.T, f snapMatrixFactory, clk sys.Clock, seed uint64) *matrixReplicaCluster {
	t.Helper()
	cl := newMatrixPrimaryClusterStopped(t, f, clk, seed)
	cl.startPrimary(t)
	return cl
}

// startPrimary applies the table on the primary Replica and acknowledges its
// first report, so the primary keeps its lease.
func (cl *matrixReplicaCluster) startPrimary(t *testing.T) {
	t.Helper()
	require.NoError(t, cl.primaryRep.ApplyTable(context.Background(), cl.tbl))
	sent := cl.primaryRep.OnReportSent()
	cl.primaryRep.OnReportAck(sent, 60*time.Second, cl.clk.NowMS())
}

// newMatrixPrimaryClusterStopped builds the cluster and the primary Replica
// and does not apply the table.
func newMatrixPrimaryClusterStopped(t *testing.T, f snapMatrixFactory, clk sys.Clock, seed uint64) *matrixReplicaCluster {
	t.Helper()
	ctx := context.Background()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	cmd := Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "node-1", Addr: "node-1:9000", AZ: "az-a", BootID: "boot-node-1"},
			{ID: "node-2", Addr: "node-2:9000", AZ: "az-b", BootID: "boot-node-2"},
		},
		RF: 2,
	}
	switch f.shardKind {
	case ShardKindRun:
		cmd.NumRunShards = 1
	case ShardKindIdem:
		cmd.NumIdemShards = 1
	case ShardKindKV:
		cmd.NumKVShards = 1
	case ShardKindQueue:
		cmd.NumQueueShards = 1
	}
	tbl, err := coord.Propose(ctx, cmd)
	require.NoError(t, err)

	var shardID uint32
	switch f.shardKind {
	case ShardKindRun:
		shardID = tbl.RunShardIDs[0]
	case ShardKindIdem:
		shardID = tbl.IdemShardIDs[0]
	case ShardKindKV:
		shardID = tbl.KVShardIDs[0]
	case ShardKindQueue:
		shardID = tbl.QueueShardIDs[0]
	}
	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	followerID := row.Replicas[1]
	if followerID == row.Primary {
		followerID = row.Replicas[0]
	}
	// Shrink follower out of InSync so primary commits solo until RunFullCatchup.
	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)

	mt := NewMemTransport(clk)
	pNode := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:        shardID,
		seed:           seed,
		commitTracking: true,
		startFenced:    true,
	})

	pAddr := row.Primary + ":9000"
	fAddr := followerID + ":9000"

	pCfg := ReplicaConfig{
		ShardID:           shardID,
		NodeID:            row.Primary,
		BootID:            "boot-" + row.Primary,
		SelfAddr:          pAddr,
		Clock:             clk,
		WALCoord:          pNode.walCoord,
		Coordinator:       coord,
		Transport:         mt.Client(pAddr),
		CatchupChunkBytes: matrixCatchupChunkBytes(f),
	}
	pNode.wireReplica(&pCfg)
	pRep, err := NewReplica(pCfg)
	require.NoError(t, err)
	mt.Register(pAddr, pRep.HandleRPC)
	t.Cleanup(func() {
		pRep.Stop()
		pNode.closeHandles()
	})

	return &matrixReplicaCluster{
		clk:          clk,
		coord:        coord,
		mt:           mt,
		tbl:          tbl,
		shardID:      shardID,
		primaryID:    row.Primary,
		followerID:   followerID,
		primaryAddr:  pAddr,
		followerAddr: fAddr,
		primaryNode:  pNode,
		primaryRep:   pRep,
	}
}

// matrixCatchupChunkBytes keeps catch-up chunks small enough that each file
// takes several chunks.
func matrixCatchupChunkBytes(f snapMatrixFactory) int {
	switch f.id {
	case snapFactoryKVMem, snapFactoryIdemMem:
		return 512
	case snapFactoryRun:
		return 4 << 10
	default:
		return 64 << 10
	}
}

// attachFollower starts the follower Replica on fNode with the current open
// handles of fNode.
func (cl *matrixReplicaCluster) attachFollower(t *testing.T, fNode *snapMatrixNode, wrapFollowerTransport func(RPCTransport) RPCTransport) {
	t.Helper()
	require.Equal(t, cl.shardID, fNode.opts.shardID, "follower node must use the cluster shard ID")
	fTransport := RPCTransport(cl.mt.Client(cl.followerAddr))
	if wrapFollowerTransport != nil {
		fTransport = wrapFollowerTransport(fTransport)
	}
	fCfg := ReplicaConfig{
		ShardID:            cl.shardID,
		NodeID:             cl.followerID,
		BootID:             "boot-" + cl.followerID,
		SelfAddr:           cl.followerAddr,
		Clock:              cl.clk,
		WALCoord:           fNode.walCoord,
		Coordinator:        cl.coord,
		Transport:          fTransport,
		CatchupChunkBytes:  matrixCatchupChunkBytes(fNode.factory),
		CatchupConcurrency: 1,
	}
	fNode.wireReplica(&fCfg)
	fRep, err := NewReplica(fCfg)
	require.NoError(t, err)
	cl.mt.Register(cl.followerAddr, fRep.HandleRPC)
	t.Cleanup(func() {
		fRep.Stop()
		fNode.closeHandles()
	})
	require.NoError(t, fRep.ApplyTable(context.Background(), cl.coord.Table()))
	cl.followerNode = fNode
	cl.followerRep = fRep
}

// matrixReplayHookPoint is the yield point in Replica.runCatchup after the
// install appends the reset record and before the live records replay.
const matrixReplayHookPoint = "replica.catchup.before_replay_live"

// installViaCatchup runs the N13 install on recv through a follower Replica
// and a full catch-up from the primary.  a latched receiver first releases
// its WAL floor, as the node reclaim loop does.  at matrixReplayHookPoint the
// WAL coordinator must retain the shard again.  without that, a coordinator
// reclaim deletes the WAL segments with the reset record and the records
// that follow it.
func (cl *matrixReplicaCluster) installViaCatchup(t *testing.T, recv *snapMatrixNode) {
	t.Helper()
	if recv.needsCatchup() {
		recv.releaseWALFloor(t)
		_, registered := recv.walCoord.EffectiveSafeLSN(recv.opts.shardID)
		require.False(t, registered, "factory=%s a latched shard must release its WAL floor", recv.factory.id)
	}
	cl.attachFollower(t, recv, nil)

	// 0 means the point did not run, 1 means registered, 2 means not registered.
	var registeredAtReplay atomic.Int32
	adversarialPointHookMu.Lock()
	sim.SetPointHook(func(point string) {
		if point != matrixReplayHookPoint {
			return
		}
		state := int32(2)
		if _, ok := recv.walCoord.EffectiveSafeLSN(recv.opts.shardID); ok {
			state = 1
		}
		registeredAtReplay.CompareAndSwap(0, state)
	})
	ctx, cancel := context.WithTimeout(context.Background(), matrixCatchupTimeout)
	err := cl.followerRep.RunFullCatchup(ctx, cl.primaryAddr, sim.NewSimFS(sim.NewRand(uint64(cl.shardID)+991)))
	cancel()
	sim.SetPointHook(nil)
	adversarialPointHookMu.Unlock()
	require.NoError(t, err, "factory=%s full catch-up", recv.factory.id)
	require.EqualValues(t, 1, registeredAtReplay.Load(),
		"factory=%s the WAL coordinator must retain the shard after the reset record (0=point not reached, 2=not registered)", recv.factory.id)
	require.False(t, recv.needsCatchup(), "factory=%s NeedsCatchup must clear after the catch-up install", recv.factory.id)
	matrixWaitUntil(t, 10*time.Second, "follower rejoins InSync", func() bool {
		row, ok := cl.coord.Table().Shard(cl.shardID)
		return ok && slices.Contains(row.InSync, cl.followerID)
	})
}

// releaseWALFloor runs the reclaim pass of a latched shard.  the shard calls
// ForgetShard on the WAL coordinator, as the node reclaim loop does for a
// shard that waits for a snapshot.
func (n *snapMatrixNode) releaseWALFloor(t *testing.T) {
	t.Helper()
	var err error
	switch n.factory.id {
	case snapFactoryRun:
		_, err = n.runEng.ReclaimWAL(0)
	case snapFactoryIdemMem, snapFactoryIdemPebble:
		err = n.idemSt.ReclaimWAL()
	case snapFactoryKVMem, snapFactoryKVPebble:
		err = n.kvSh.ReclaimWAL()
	case snapFactoryQueueMem, snapFactoryQueuePeb:
		err = n.queueSh.ReclaimWAL()
	}
	require.NoError(t, err, "factory=%s reclaim on a latched shard", n.factory.id)
}

// installViaCatchupAndCrash installs on recv through the Replica, writes more
// items on the primary, crashes the follower after they replicate, and
// checks that the reopened follower has the sender prefix, the new items,
// and none of receiverOnly.
func (cl *matrixReplicaCluster) installViaCatchupAndCrash(t *testing.T, recv *snapMatrixNode, senderItems int, receiverOnly []int) {
	t.Helper()
	ctx := context.Background()
	cl.installViaCatchup(t, recv)

	const postInstallItems = 4
	for i := senderItems; i < senderItems+postInstallItems; i++ {
		require.NoError(t, cl.primaryNode.write(ctx, i), "factory=%s primary write %d after the install", recv.factory.id, i)
	}
	_, primaryDur, _, _ := cl.primaryNode.store.WALState()
	matrixWaitUntil(t, 10*time.Second, "follower applies the writes after the install", func() bool {
		return recv.store.CommittedLSN() >= primaryDur && recv.store.AppliedLSN() >= primaryDur
	})

	recv.freezeDiskForAbruptCrash()
	cl.followerRep.Stop()
	recv.crashAbrupt()
	recv.reopened++
	require.NoError(t, recv.open(), "factory=%s reopen after the crash", recv.factory.id)
	require.False(t, recv.needsCatchup(), "factory=%s a crash after a complete install must not latch NeedsCatchup", recv.factory.id)
	_, recvDur, _, _ := recv.store.WALState()
	require.GreaterOrEqual(t, recvDur, primaryDur, "factory=%s replicated records after the install must survive the crash", recv.factory.id)
	recv.store.SetCommittedLSN(primaryDur)
	recv.store.Unfence(cl.primaryNode.store.Term())
	recv.verifyCommittedPrefix(t, ctx, senderItems+postInstallItems)
	recv.verifyAbsent(t, ctx, receiverOnly)
}

// matrixPrimaryWriteSender writes items 0..n-1 on the cluster primary in two
// batches with a checkpoint between them, so file snapshots have more than
// one file.
func (cl *matrixReplicaCluster) matrixPrimaryWriteSender(t *testing.T, n int) {
	t.Helper()
	ctx := context.Background()
	p := cl.primaryNode
	half := n / 2
	for i := range half {
		require.NoError(t, p.write(ctx, i))
	}
	require.NoError(t, p.flushAndCheckpoint(ctx))
	for i := half; i < n; i++ {
		require.NoError(t, p.write(ctx, i))
	}
}

func matrixWaitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func isInstallMarkerName(name string) bool {
	return strings.HasSuffix(name, "install.inprogress")
}

// ============================================================================
// Main Table-Driven Matrix Test Entry Point
// ============================================================================

func TestSnapshotCrashMatrix(t *testing.T) {
	t.Run("1_N13_ReceiverCrashAndReopen", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario1N13ReceiverCrashes(t, f, uint64(1100+i*100))
			})
		}
	})

	t.Run("2_DoubleCrash_InstallAndQuarantine", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario2DoubleCrash(t, f, uint64(2100+i*100))
			})
		}
	})

	t.Run("3_N12_SenderConcurrencyAndPinIsolation", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario3SenderConcurrency(t, f, uint64(3100+i*100))
			})
		}
	})

	t.Run("4_N13_AbortAndReinstall", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario4AbortAndReinstall(t, f, uint64(4100+i*100))
			})
		}
	})

	t.Run("5_Corruption_BitFlipAndCleanRetry", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario5Corruption(t, f, uint64(5100+i*100))
			})
		}
	})

	t.Run("6_ContinuousWritesDuringTransfer", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario6ContinuousWrites(t, f, uint64(6100+i*100))
			})
		}
	})

	t.Run("7_ExactAndFuzzySnapshotLSN", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario7ExactAndFuzzyLSN(t, f, uint64(7100+i*100))
			})
		}
	})

	t.Run("8_EngineTagMismatchRefusedBeforeWipe", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario8EngineTagMismatch(t, f, uint64(8100+i*100))
			})
		}
	})

	t.Run("9_MultiFamilyCutCheck_Queue", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			if !f.isQueue {
				continue
			}
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario9MultiFamilyCutCheck(t, f, uint64(9100+i*100))
			})
		}
	})

	t.Run("10_ConcurrentReadsDuringWipe", func(t *testing.T) {
		for i, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				runMatrixScenario10ConcurrentReadsDuringWipe(t, f, uint64(10100+i*100))
			})
		}
	})
}

// ============================================================================
// Scenario 1: Receiver crash after each step of N13, then reopen
// ============================================================================

func runMatrixScenario1N13ReceiverCrashes(t *testing.T, f snapMatrixFactory, seed uint64) {
	const senderItems = 8

	// each step crashes after one more step of N13.  the reset record is
	// durable only from after_reset_before_marker_removal on, so every
	// earlier step must reopen latched.  a receiver that reopens complete
	// before the reset record replays its own WAL over the snapshot.
	steps := []struct {
		name      string
		mustLatch bool
	}{
		{name: "after_marker_write", mustLatch: true},
		{name: "after_wipe", mustLatch: true},
		{name: "mid_chunk_write", mustLatch: true},
		{name: "after_finalize", mustLatch: true},
		{name: "after_commit_before_reset", mustLatch: true},
		{name: "after_reset_before_marker_removal"},
		{name: "after_marker_removal"},
	}

	var latchedCount, completeCount atomic.Int32
	for sIdx, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sys.NewRealClock()
			cl := newMatrixPrimaryCluster(t, f, clk, seed+uint64(sIdx*7))
			cl.matrixPrimaryWriteSender(t, senderItems)
			snap := cl.primaryNode.captureSnapshot(t, ctx, 0)
			require.Greater(t, snap.snapLSN, uint64(0))

			recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        cl.shardID,
				seed:           seed + uint64(10+sIdx*5),
				commitTracking: true,
				startFenced:    false,
			})
			defer recv.closeHandles()
			receiverOnly := seedReceiverState(t, ctx, recv)
			_, recvDur, _, _ := recv.store.WALState()
			require.Greater(t, recvDur, snap.snapLSN, "receiver WAL must extend above the snapshot LSN")

			if f.id == snapFactoryIdemMem {
				injectIdemMemN13Crash(t, recv, snap, step.name)
			} else {
				injectFileSnapN13Crash(t, recv, snap, step.name)
			}

			// Abrupt power loss (PowerLossDropAll + Pebble CrashClone) and clean reopen.
			recv.crashAndReopen(t)

			// Binary outcome invariant: EITHER catch-up latch set OR snapshot
			// complete (committed prefix matches sender). No third state!
			if recv.needsCatchup() {
				latchedCount.Add(1)
				require.NotEqual(t, "after_marker_removal", step.name,
					"crash after marker removal must complete install rather than latching NeedsCatchup")
				recv.store.Unfence(snap.term)
				require.True(t, recv.store.IsFenced(), "a latched shard must stay fenced after Unfence")
				cl.installViaCatchupAndCrash(t, recv, senderItems, receiverOnly)
				return
			}
			completeCount.Add(1)
			require.False(t, step.mustLatch,
				"factory=%s step=%s reopened without NeedsCatchup before the reset record was durable", f.id, step.name)
			recv.store.Unfence(snap.term)
			recv.verifyCommittedPrefix(t, ctx, senderItems)
			recv.verifyAbsent(t, ctx, receiverOnly)
		})
	}
	require.Greater(t, latchedCount.Load(), int32(0),
		"factory %s must observe NeedsCatchup latched branch across N13 crash points", f.id)
	require.Greater(t, completeCount.Load(), int32(0),
		"factory %s must observe snapshot-complete branch across N13 crash points", f.id)
}

func injectIdemMemN13Crash(t *testing.T, recv *snapMatrixNode, snap capturedSnapshot, step string) {
	t.Helper()
	switch step {
	case "after_marker_write", "after_wipe", "mid_chunk_write":
		// Write durable install marker (and partial/empty tmp file) before WAL reset.
		require.NoError(t, engine.WriteInstallMarker(recv.engHook))
		if step == "mid_chunk_write" {
			f, err := recv.engHook.Open(idemSnapTmpFilename)
			require.NoError(t, err)
			_, err = f.Pwrite([]byte("partial-snap"), 0)
			require.NoError(t, err)
			require.NoError(t, f.Fdatasync())
			require.NoError(t, f.Close())
			require.NoError(t, recv.engHook.SyncDir())
		}
	case "after_finalize", "after_commit_before_reset":
		// Stage full idem.snap.tmp + durable marker inside Restore, then freeze
		// all disk writes abruptly at WAL AppendShardReset (preventing any
		// post-fault graceful cleanup before PowerLossDropAll).
		recv.walHook.setHooks(matrixSimFSHooks{
			onPwrite: func(name string, _ int64, _ []byte) error {
				recv.freezeDiskForAbruptCrash()
				return errMatrixSimulatedCrash
			},
		})
		err := recv.idemSt.Restore(snap.idemBlob, snap.term, snap.snapLSN, snap.prefixHash)
		require.ErrorContains(t, err, errMatrixSimulatedCrash.Error())
	case "after_reset_before_marker_removal":
		// Allow WAL AppendShardReset + idem.snap commit, then cut power abruptly
		// right before marker removal (so no rollback writes touch disk before
		// PowerLossDropAll).
		recv.engHook.setHooks(matrixSimFSHooks{
			onRemove: func(name string) error {
				if isInstallMarkerName(name) {
					recv.freezeDiskForAbruptCrash()
					return errMatrixSimulatedCrash
				}
				return nil
			},
		})
		err := recv.idemSt.Restore(snap.idemBlob, snap.term, snap.snapLSN, snap.prefixHash)
		require.ErrorContains(t, err, errMatrixSimulatedCrash.Error())
	case "after_marker_removal":
		// Complete Restore including durable marker removal, then abrupt power loss.
		require.NoError(t, recv.idemSt.Restore(snap.idemBlob, snap.term, snap.snapLSN, snap.prefixHash))
	}
}

func injectFileSnapN13Crash(t *testing.T, recv *snapMatrixNode, snap capturedSnapshot, step string) {
	t.Helper()
	switch step {
	case "after_marker_write":
		// Cut power abruptly right after the durable install marker is written,
		// before wipe removes old files.
		var sawMarker atomic.Bool
		switch recv.factory.id {
		case snapFactoryIdemPebble, snapFactoryKVPebble:
			recv.pebbleHook.setHooks(matrixVFSHooks{
				onCreate: func(name string) error {
					if isInstallMarkerName(name) {
						sawMarker.Store(true)
					}
					return nil
				},
				onRemoveAll: func(name string) error {
					if sawMarker.Load() {
						recv.freezeDiskForAbruptCrash()
						return errMatrixSimulatedCrash
					}
					return nil
				},
			})
		default:
			recv.engHook.setHooks(matrixSimFSHooks{
				onOpen: func(name string) error {
					if isInstallMarkerName(name) {
						sawMarker.Store(true)
					}
					return nil
				},
				onRemove: func(name string) error {
					if sawMarker.Load() && !isInstallMarkerName(name) {
						recv.freezeDiskForAbruptCrash()
						return errMatrixSimulatedCrash
					}
					return nil
				},
			})
		}
		err := recv.snap.WipeForInstall()
		require.ErrorContains(t, err, errMatrixSimulatedCrash.Error())
		require.True(t, sawMarker.Load(), "expected install marker to be written")

	case "after_wipe":
		require.NoError(t, recv.snap.WipeForInstall())

	case "mid_chunk_write":
		require.NoError(t, recv.snap.WipeForInstall())
		require.NotEmpty(t, snap.files)
		for _, fp := range snap.files {
			if len(fp.data) > 1 {
				require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data[:len(fp.data)/2]))
				return
			}
		}
		t.Fatal("snapshot has no file for a partial chunk")

	case "after_finalize":
		require.NoError(t, recv.snap.WipeForInstall())
		for _, fp := range snap.files {
			if len(fp.data) > 0 {
				require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
			}
			require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name))
		}

	case "after_commit_before_reset":
		require.NoError(t, recv.snap.WipeForInstall())
		for _, fp := range snap.files {
			if len(fp.data) > 0 {
				require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
			}
			require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name))
		}
		// Cut power abruptly on WAL AppendShardReset so CommitInstall/reload
		// finished on engine FS while no reset record or post-fault cleanup
		// reaches disk before PowerLossDropAll + CrashClone.
		recv.walHook.setHooks(matrixSimFSHooks{
			onPwrite: func(_ string, _ int64, _ []byte) error {
				recv.freezeDiskForAbruptCrash()
				return errMatrixSimulatedCrash
			},
		})
		err := recv.snap.ResetFromSnapshot(snap.term, snap.snapLSN, snap.prefixHash)
		require.ErrorContains(t, err, errMatrixSimulatedCrash.Error())

	case "after_reset_before_marker_removal":
		require.NoError(t, recv.snap.WipeForInstall())
		for _, fp := range snap.files {
			if len(fp.data) > 0 {
				require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
			}
			require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name))
		}
		// Allow CommitInstall + WAL AppendShardReset + PersistCommittedLSN, then
		// simulate abrupt power loss right before marker removal so no error
		// cleanup runs before PowerLossDropAll + CrashClone.
		switch recv.factory.id {
		case snapFactoryIdemPebble, snapFactoryKVPebble:
			recv.pebbleHook.setHooks(matrixVFSHooks{
				onRemove: func(name string) error {
					if isInstallMarkerName(name) {
						recv.freezeDiskForAbruptCrash()
						return errMatrixSimulatedCrash
					}
					return nil
				},
			})
		default:
			recv.engHook.setHooks(matrixSimFSHooks{
				onRemove: func(name string) error {
					if isInstallMarkerName(name) {
						recv.freezeDiskForAbruptCrash()
						return errMatrixSimulatedCrash
					}
					return nil
				},
			})
		}
		err := recv.snap.ResetFromSnapshot(snap.term, snap.snapLSN, snap.prefixHash)
		require.ErrorContains(t, err, errMatrixSimulatedCrash.Error())

	case "after_marker_removal":
		// Full install completes including durable marker removal, then abrupt
		// power loss immediately afterward must reopen with snapshot complete.
		require.NoError(t, recv.installCapturedSnapshot(snap, 0))
	}
}

// ============================================================================
// Scenario 2: Double crash during install and during quarantine
// ============================================================================

func requireInterruptedRecovery(t *testing.T, hits int32, err error) {
	t.Helper()
	require.Positive(t, hits, "recovery hook did not fire (err=%v)", err)
	// the WAL embeds the storage error in the halt message.
	require.ErrorContains(t, err, errMatrixInjectedInstallRecovery.Error())
	require.NotContains(t, err.Error(), "redirty")
}

func runMatrixScenario2DoubleCrash(t *testing.T, f snapMatrixFactory, seed uint64) {
	const senderItems = 6
	clk := sys.NewRealClock()

	t.Run("during_install", func(t *testing.T) {
		ctx := context.Background()
		cl := newMatrixPrimaryCluster(t, f, clk, seed)
		cl.matrixPrimaryWriteSender(t, senderItems)
		snap := cl.primaryNode.captureSnapshot(t, ctx, 0)
		recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
			shardID:        cl.shardID,
			seed:           seed + 20,
			commitTracking: true,
			startFenced:    false,
		})
		defer recv.closeHandles()
		receiverOnly := seedReceiverState(t, ctx, recv)

		// Begin install and write partial chunk (or marker+tmp for idem_mem), then Crash #1.
		if f.id == snapFactoryIdemMem {
			injectIdemMemN13Crash(t, recv, snap, "mid_chunk_write")
		} else {
			injectFileSnapN13Crash(t, recv, snap, "mid_chunk_write")
		}
		recv.crashAbrupt()

		// Reopen #1 lets wal.Open finish cleanly (so segment redirty at wal.go
		// is NOT the fault point), then faults the install recovery operation
		// itself (WAL reset or engine wipe/cleanup during marker recovery).
		var recoveryHits atomic.Int32
		err := recv.reopenWithPostWALOpenHooks(
			matrixSimFSHooks{
				onPwrite: func(_ string, _ int64, _ []byte) error {
					recoveryHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
			},
			matrixSimFSHooks{
				onRemove: func(_ string) error {
					recoveryHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
				onPwrite: func(_ string, _ int64, _ []byte) error {
					recoveryHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
			},
			matrixVFSHooks{
				onRemove: func(_ string) error {
					recoveryHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
				onRemoveAll: func(_ string) error {
					recoveryHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
			},
		)
		requireInterruptedRecovery(t, recoveryHits.Load(), err)
		recv.crashAbrupt()

		// Reopen #2 cleanly -> deterministic NeedsCatchup latch.
		require.NoError(t, recv.open())
		require.True(t, recv.needsCatchup(), "double crash mid-install must land in NeedsCatchup")
		recv.store.Unfence(snap.term)
		require.True(t, recv.store.IsFenced(), "a latched shard must stay fenced after Unfence")

		// Clean reinstall completes and matches sender.
		cl.installViaCatchupAndCrash(t, recv, senderItems, receiverOnly)
	})

	t.Run("during_quarantine", func(t *testing.T) {
		ctx := context.Background()
		cl := newMatrixPrimaryCluster(t, f, clk, seed+30)
		cl.matrixPrimaryWriteSender(t, senderItems)
		recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
			shardID:        cl.shardID,
			seed:           seed + 40,
			commitTracking: true,
			startFenced:    false,
		})
		defer recv.closeHandles()
		_, err := recv.store.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, recv.seedWrite(ctx, 77))
		require.NoError(t, recv.seedWrite(ctx, 78))
		require.NoError(t, recv.flushAndCheckpoint(ctx))
		recv.closeHandles()

		// Simulate total WAL loss (D == 0 while local engine has K > 0), triggering
		// quarantine / local-data-ahead-of-WAL recovery on reopen. Reopen with
		// StartFenced: true matching production Replica startup.
		recv.rawWALFS = sim.NewSimFS(sim.NewRand(seed + 49))
		recv.opts.startFenced = true

		// Reopen #1: fail during quarantine move/wipe AFTER the durable marker is
		// written -> Crash #1 mid-quarantine.
		quarantineErr := errors.New("injected crash mid-quarantine")
		var engHooks matrixSimFSHooks
		var pebHooks matrixVFSHooks
		switch f.id {
		case snapFactoryRun:
			// Run engine writes install.inprogress then removes cold blocks.
			engHooks.onRemove = func(name string) error {
				if !isInstallMarkerName(name) {
					return quarantineErr
				}
				return nil
			}
		case snapFactoryIdemPebble, snapFactoryKVPebble:
			pebHooks.onRename = func(_, newName string) error {
				if strings.Contains(newName, "quarantine") {
					return quarantineErr
				}
				return nil
			}
		default:
			engHooks.onRename = func(_, newName string) error {
				if strings.Contains(newName, sys.QuarantineDir) {
					return quarantineErr
				}
				return nil
			}
		}
		err = recv.reopenWithHooks(matrixSimFSHooks{}, engHooks, pebHooks)
		require.ErrorContains(t, err, quarantineErr.Error())
		recv.crashAbrupt()

		// Reopen #2: let wal.Open finish cleanly, then fail on the WAL reset or
		// quarantine cleanup during recovery (Crash #2 mid-recovery).
		var quarHits atomic.Int32
		err = recv.reopenWithPostWALOpenHooks(
			matrixSimFSHooks{
				onPwrite: func(_ string, _ int64, _ []byte) error {
					quarHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
			},
			matrixSimFSHooks{
				onRemove: func(_ string) error {
					quarHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
			},
			matrixVFSHooks{
				onRemove: func(_ string) error {
					quarHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
				onRemoveAll: func(_ string) error {
					quarHits.Add(1)
					return errMatrixInjectedInstallRecovery
				},
			},
		)
		requireInterruptedRecovery(t, quarHits.Load(), err)
		recv.crashAbrupt()

		// Reopen #3 cleanly -> deterministic NeedsCatchup latch, pre-quarantine data
		// must NOT be readable or silently revived.
		require.NoError(t, recv.open())
		require.True(t, recv.needsCatchup(), "double crash during quarantine must land in NeedsCatchup")
		// Unfence must refuse to clear fenced while NeedsCatchup is latched.
		recv.store.Unfence(1)
		require.True(t, recv.store.IsFenced(), "quarantined shard must stay fenced until snapshot install")

		// Clean snapshot install restores sender's committed prefix cleanly.
		// quarantined pre-loss data must not reappear.
		cl.installViaCatchupAndCrash(t, recv, senderItems, []int{77, 78})
	})
}

// ============================================================================
// Scenario 3: Sender concurrency during N12 + pin outliving checkpoint/reclaim
// ============================================================================

func runMatrixScenario3SenderConcurrency(t *testing.T, f snapMatrixFactory, seed uint64) {
	t.Run("pin_outlives_checkpoint_reclaim", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		node := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
			shardID: 103,
			seed:    seed,
		})
		defer node.closeHandles()
		_, err := node.store.AppendTermBarrier(1)
		require.NoError(t, err)

		// Batch 1: write items 0..2 and flush/checkpoint.
		for i := range 3 {
			require.NoError(t, node.write(ctx, i))
		}
		require.NoError(t, node.flushAndCheckpoint(ctx))
		_, lsn1, _, _ := node.store.WALState()

		if f.id == snapFactoryIdemMem {
			// In-memory IdemStore returns an immutable snapshot slice (Stage 3.6
			// will move it onto FileSnapshotStore). Verify the snapshot bytes do
			// not mutate when newer writes + ReclaimWAL overwrite idem.snap.
			blob1, snapLSN1, err := node.idemSt.SnapshotUpToWithLSN(lsn1)
			require.NoError(t, err)
			require.Equal(t, lsn1, snapLSN1)
			ref := bytes.Clone(blob1)

			for i := 3; i < 8; i++ {
				require.NoError(t, node.write(ctx, i))
			}
			require.NoError(t, node.idemSt.ReclaimWAL())
			require.Equal(t, ref, blob1, "pinned idem_mem snapshot slice mutated after newer writes/reclaim")
			return
		}

		// Pin snapshot #1 (using PinSnapshotWithHandle when implemented).
		var (
			pinID1   uint64
			hasPinID bool
			files1   []SnapshotFile
			unpin1   func()
		)
		if ps, ok := node.snap.(PinnedSnapshotStore); ok {
			pinID1, _, files1, unpin1, err = ps.PinSnapshotWithHandle(lsn1)
			hasPinID = true
		} else {
			_, files1, unpin1, err = node.snap.PinSnapshot(lsn1)
		}
		require.NoError(t, err)
		defer unpin1()

		readFile := func(sf SnapshotFile) ([]byte, error) {
			buf := make([]byte, 64<<10)
			out := make([]byte, 0, sf.Size)
			for off := int64(0); off < sf.Size; {
				var (
					nr   int
					rErr error
				)
				if hasPinID {
					nr, rErr = node.snap.(PinnedSnapshotStore).ReadSnapshotChunkForPin(pinID1, sf.Family, sf.Name, off, buf)
				} else {
					nr, rErr = node.snap.ReadSnapshotChunk(sf.Family, sf.Name, off, buf)
				}
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					return nil, rErr
				}
				if nr > 0 {
					out = append(out, buf[:nr]...)
					off += int64(nr)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			return out, nil
		}

		// Record exact bytes of every pinned file in pin #1 right after pinning.
		refBytes := make(map[string][]byte, len(files1))
		for _, sf := range files1 {
			b, rErr := readFile(sf)
			require.NoError(t, rErr)
			refBytes[fmt.Sprintf("%d:%s", sf.Family, sf.Name)] = b
		}

		// While pin #1 is STILL HELD, overwrite/append batch 2, flush, checkpoint,
		// reclaim WAL, and take + release a second pin #2.
		for i := 3; i < 9; i++ {
			require.NoError(t, node.write(ctx, i))
		}
		require.NoError(t, node.flushAndCheckpoint(ctx))
		_, lsn2, _, _ := node.store.WALState()
		if ps, ok := node.snap.(PinnedSnapshotStore); ok {
			_, _, _, unpin2, pErr := ps.PinSnapshotWithHandle(lsn2)
			require.NoError(t, pErr)
			unpin2()
		} else {
			_, _, unpin2, pErr := node.snap.PinSnapshot(lsn2)
			require.NoError(t, pErr)
			unpin2()
		}

		// Re-read EVERY file of pin #1: must either return the exact pinned bytes
		// recorded earlier OR return an error — NEVER bytes from newer files!
		for _, sf := range files1 {
			got, rErr := readFile(sf)
			if rErr != nil {
				continue
			}
			key := fmt.Sprintf("%d:%s", sf.Family, sf.Name)
			require.Equal(t, refBytes[key], got,
				"pin #1 file %s returned mutated/newer bytes after checkpoint+reclaim", sf.Name)
		}
	})

	t.Run("concurrent_fence_demote_reclaim_apply", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		cl := newMatrixReplicaCluster(t, f, clk, seed+50, nil)

		for i := range 5 {
			require.NoError(t, cl.primaryNode.write(ctx, i))
		}

		// Start and hold a live pinned catch-up session so every concurrent
		// operation (writes, checkpoint/reclaim, chunk read, and demotion)
		// is deterministically synchronized while ActiveCatchupSessions() > 0.
		startResp := cl.primaryRep.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			SessionID:         100,
			FollowerID:        cl.followerID,
			FollowerAddr:      cl.followerAddr,
			NeedsFullSnapshot: true,
			SkipLiveStream:    f.hasFile,
		})
		require.True(t, startResp.OK, "HandleCatchupStart must succeed on live primary: %s", startResp.ErrMsg)
		require.Greater(t, cl.primaryRep.ActiveCatchupSessions(), 0,
			"sender must have an active pinned catch-up session before concurrent writes/demotion")

		// Execute acknowledged writes + flush/checkpoint WHILE the catch-up
		// session is actively pinned.
		var ackedWhileActive int
		for idx := 5; idx < 11; idx++ {
			require.Greater(t, cl.primaryRep.ActiveCatchupSessions(), 0,
				"catch-up session must stay active during write %d", idx)
			require.NoError(t, cl.primaryNode.write(ctx, idx),
				"primary write %d must succeed while catch-up session is active", idx)
			ackedWhileActive++
			if idx%3 == 0 {
				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))
			}
		}
		require.GreaterOrEqual(t, ackedWhileActive, 6,
			"must complete acknowledged primary writes while catch-up session is active")

		var receivedChunk bool
		for _, b := range startResp.ColdBlocks {
			if b.Size == 0 {
				continue
			}
			respID, payload, err := cl.primaryRep.HandleRPC(ctx, MsgCatchupBlockChunkReq, EncodeCatchupChunkReq(CatchupChunkReqMsg{
				ShardID:   cl.shardID,
				SessionID: startResp.SessionID,
				Filename:  b.Filename,
				Offset:    0,
				Length:    int32(min(b.Size, 256)),
			}))
			require.NoError(t, err)
			require.EqualValues(t, MsgCatchupBlockChunkResp, respID)
			chunk, err := DecodeCatchupChunkResp(payload)
			require.NoError(t, err)
			require.True(t, chunk.OK, chunk.ErrMsg)
			require.Equal(t, startResp.SessionID, chunk.SessionID)
			require.NotEmpty(t, chunk.Data)
			receivedChunk = true
			break
		}
		if f.hasFile {
			require.True(t, receivedChunk, "no snapshot chunk received before demotion")
		}

		// Mid-flight (with the pinned session STILL LIVE): fence & demote
		// primary by transferring/bumping term via coordinator.
		require.Greater(t, cl.primaryRep.ActiveCatchupSessions(), 0,
			"catch-up session must still be active right before primary demotion")
		row, _ := cl.coord.Table().Shard(cl.shardID)
		demotedTbl := cl.coord.Table().Clone()
		rCopy := row
		rCopy.Epoch++
		rCopy.Term++
		rCopy.Primary = cl.followerID
		rCopy.PrimaryBootID = "boot-" + cl.followerID
		rCopy.InSync = []string{cl.followerID}
		demotedTbl.Shards[cl.shardID] = rCopy
		require.NoError(t, cl.primaryRep.ApplyTable(ctx, demotedTbl))

		// After demotion, primary must reject new HandleCatchupStart with not-primary
		// and clean up the live active catchup session (releasing all pins).
		resp := cl.primaryRep.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           cl.shardID,
			SessionID:         9999,
			FollowerID:        cl.followerID,
			FollowerAddr:      cl.followerAddr,
			NeedsFullSnapshot: true,
		})
		require.False(t, resp.OK, "demoted primary must refuse HandleCatchupStart")
		matrixWaitUntil(t, 2*time.Second, "demoted primary cleans up all catchup sessions", func() bool {
			return cl.primaryRep.ActiveCatchupSessions() == 0
		})
	})
}

// ============================================================================
// Scenario 4: Abort from every step of N13, then second install over remains
// ============================================================================

func runMatrixScenario4AbortAndReinstall(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	const senderItems = 6
	sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID: 104,
		seed:    seed,
	})
	defer sender.closeHandles()
	_, err := sender.store.AppendTermBarrier(1)
	require.NoError(t, err)
	// Write in two flushed batches so file-based snapshots span multiple files/SSTs.
	for i := range 3 {
		require.NoError(t, sender.write(ctx, i))
	}
	require.NoError(t, sender.flushAndCheckpoint(ctx))
	for i := 3; i < senderItems; i++ {
		require.NoError(t, sender.write(ctx, i))
	}
	snap := sender.captureSnapshot(t, ctx, 0)

	if f.id == snapFactoryIdemMem {
		// Verify current idem_mem retry-over-failed-Restore works cleanly AND record
		// named xfail for Stage 3.6 (FileSnapshotStore step-by-step abort).
		t.Run("failed_restore_retry_over_remains", func(t *testing.T) {
			recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        104,
				seed:           seed + 10,
				commitTracking: true,
				startFenced:    false,
			})
			defer recv.closeHandles()
			_, err := recv.store.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, recv.seedWrite(ctx, 55))

			// Fail Restore while staging idem.snap.tmp (without halting the WAL),
			// leaving partial staging files on snapFS.
			recv.engHook.setHooks(matrixSimFSHooks{
				onFdatasync: func(name string) error {
					if name == idemSnapTmpFilename {
						return errors.New("abort restore during staging")
					}
					return nil
				},
			})
			require.Error(t, recv.idemSt.Restore(snap.idemBlob, snap.term, snap.snapLSN, snap.prefixHash))

			// Clear fault and run second clean Restore over the remains.
			recv.engHook.setHooks(matrixSimFSHooks{})
			require.NoError(t, recv.idemSt.Restore(snap.idemBlob, snap.term, snap.snapLSN, snap.prefixHash))
			require.False(t, recv.needsCatchup())
			recv.store.Unfence(snap.term)
			recv.verifyCommittedPrefix(t, ctx, senderItems)
		})
		t.Run("file_snapshot_store_abort_steps", func(t *testing.T) {
			var checkErr error
			if sender.idemSt.FileSnapshotStore() == nil {
				checkErr = errStage3IdemNoFileSnapStore
			}
			assertOrExpectStage3XFail(t, string(f.id), &stage3XFail{
				stage3Item: "Stage 3.6",
				reason:     "in-memory idempotency snapshot is not yet a FileSnapshotStore with WipeForInstall/WriteSnapshotChunk/AbortSnapshotInstall",
				wantErr:    errStage3IdemNoFileSnapStore,
			}, checkErr)
		})
		return
	}

	abortPoints := []string{"after_wipe", "mid_chunk_write", "after_finalize"}
	for idx, pt := range abortPoints {
		t.Run(pt, func(t *testing.T) {
			realClk := sys.NewRealClock()
			cl := newMatrixPrimaryCluster(t, f, realClk, seed+uint64(idx*7))
			cl.matrixPrimaryWriteSender(t, senderItems)
			snap := cl.primaryNode.captureSnapshot(t, ctx, 0)
			recv := newSnapMatrixNode(t, f, realClk, snapMatrixNodeOpts{
				shardID:        cl.shardID,
				seed:           seed + uint64(20+idx*5),
				commitTracking: true,
				startFenced:    false,
			})
			defer recv.closeHandles()
			receiverOnly := seedReceiverState(t, ctx, recv)

			require.NoError(t, recv.snap.WipeForInstall())
			switch pt {
			case "after_wipe":
				// Abort immediately after wipe.
			case "mid_chunk_write":
				require.NotEmpty(t, snap.files)
				fp := snap.files[0]
				if len(fp.data) > 1 {
					require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data[:len(fp.data)/2]))
				}
			case "after_finalize":
				for _, fp := range snap.files {
					if len(fp.data) > 0 {
						require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
					}
					require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name))
				}
			}

			recv.snap.AbortSnapshotInstall()
			require.True(t, recv.needsCatchup(), "NeedsCatchup must stay latched after abort at %s", pt)
			recv.store.Unfence(snap.term)
			var fenceErr error
			if !recv.store.IsFenced() {
				fenceErr = errStage3RunWipeNotFenced
			}
			var fenceXFail *stage3XFail
			if f.id == snapFactoryRun {
				// the Replica fences before it calls WipeForInstall, so only a
				// direct call shows this.  stageWAL checks only fenced, so
				// client writes stage on the wiped engine.
				fenceXFail = &stage3XFail{
					stage3Item: "Stage 3.1",
					reason:     "run WipeColdAndAuxForInstall sets needsCatchup and not fenced, and stageWAL checks only fenced",
					wantErr:    errStage3RunWipeNotFenced,
				}
			}
			assertOrExpectStage3XFail(t, string(f.id), fenceXFail, fenceErr)

			// Second clean install over the remains MUST succeed and match committed prefix.
			cl.installViaCatchupAndCrash(t, recv, senderItems, receiverOnly)
		})
	}
}

// ============================================================================
// Scenario 5: Corruption (bit flip in one chunk -> reject, abort, clean retry)
// ============================================================================

func runMatrixScenario5Corruption(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	const senderItems = 5
	sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID: 105,
		seed:    seed,
	})
	defer sender.closeHandles()
	_, err := sender.store.AppendTermBarrier(1)
	require.NoError(t, err)
	// Write in two flushed batches so Pebble snapshots contain at least two SSTs
	// (an older user-key SST and a newer metadata SST). Flipping a data-block bit
	// in the older SST tests Stage 3.5 per-file manifest checksums without hitting
	// Pebble's default DataCorruption Fatalf/os.Exit during openDB meta reads.
	for i := range 3 {
		require.NoError(t, sender.write(ctx, i))
	}
	require.NoError(t, sender.flushAndCheckpoint(ctx))
	for i := 3; i < senderItems; i++ {
		require.NoError(t, sender.write(ctx, i))
	}
	snap := sender.captureSnapshot(t, ctx, 0)

	// Build a corrupted copy by flipping a bit inside a payload byte (not the
	// header magic) so we test true per-file integrity/checksum enforcement.
	corrupt := capturedSnapshot{
		term:       snap.term,
		snapLSN:    snap.snapLSN,
		prefixHash: snap.prefixHash,
		idemBlob:   bytes.Clone(snap.idemBlob),
		files:      make([]snapFilePayload, len(snap.files)),
	}
	for i, fp := range snap.files {
		corrupt.files[i] = snapFilePayload{
			file: fp.file,
			data: bytes.Clone(fp.data),
		}
	}

	flipped := false
	if f.id == snapFactoryIdemMem {
		// Flip a bit inside the first entry's runID bytes (not magic/version/lengths).
		if len(corrupt.idemBlob) > 20 {
			corrupt.idemBlob[len(corrupt.idemBlob)-12] ^= 0x01
			flipped = true
		}
	} else {
		// For Pebble checkpoints (idem_pebble, kv_pebble, queue_pebble_cold),
		// flip 1 bit in a numeric option value inside OPTIONS-* (e.g., after
		// "bytes_per_sync=" — toggling '0'<->'1', '8'<->'9' keeps valid INI syntax).
		// Before Stage 3.5 per-file manifest checksums, FinalizeSnapshotFile and
		// pebble.Open silently accept it without triggering Pebble's default
		// DataCorruption Fatalf/os.Exit during background compaction; once Stage 3.5
		// lands, per-file checksum verification at FinalizeSnapshotFile rejects it.
		targetIdx := -1
		flipPos := -1
		for i, fp := range corrupt.files {
			if strings.HasPrefix(fp.file.Name, "OPTIONS-") && len(fp.data) > 0 {
				if idx := bytes.Index(fp.data, []byte("bytes_per_sync=")); idx >= 0 {
					pos := idx + len("bytes_per_sync=")
					if pos < len(fp.data) && fp.data[pos] >= '0' && fp.data[pos] <= '9' {
						targetIdx = i
						flipPos = pos
						break
					}
				}
			}
		}
		if targetIdx == -1 {
			for i, fp := range corrupt.files {
				if len(fp.data) == 0 {
					continue
				}
				if strings.HasSuffix(fp.file.Name, ".dat") || fp.file.Name == kvMemSnapFilename {
					if targetIdx == -1 || len(fp.data) > len(corrupt.files[targetIdx].data) {
						targetIdx = i
					}
				}
			}
			if targetIdx == -1 {
				for i, fp := range corrupt.files {
					if len(fp.data) > 0 {
						targetIdx = i
						break
					}
				}
			}
			require.NotEqual(t, -1, targetIdx, "expected at least one non-empty snapshot file")
			data := corrupt.files[targetIdx].data
			flipPos = len(data) / 2
			if idx := bytes.Index(data, []byte("snap-matrix-payload-")); idx >= 0 {
				flipPos = idx + 10
			}
		}
		require.NotEqual(t, -1, targetIdx, "expected at least one non-empty snapshot file")
		corrupt.files[targetIdx].data[flipPos] ^= 0x01
		flipped = true
	}
	require.True(t, flipped, "expected to flip one bit in snapshot payload")

	recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:        105,
		seed:           seed + 25,
		commitTracking: true,
		startFenced:    false,
	})
	defer recv.closeHandles()

	installErr := recv.installCapturedSnapshot(corrupt, 0)

	// Determine whether this factory lacks Stage 3.5 per-file manifest checksums
	// today (silent acceptance of a flipped payload bit during install).
	var xfail *stage3XFail
	switch f.id {
	case snapFactoryKVMem:
		require.ErrorIs(t, installErr, ErrInvalidMessage)
		require.ErrorContains(t, installErr, "checksum mismatch")
	case snapFactoryQueueMem:
		require.ErrorIs(t, installErr, coldqueue.ErrCorruptData)
		require.ErrorContains(t, installErr, "CRC mismatch")
	case snapFactoryIdemMem:
		xfail = &stage3XFail{
			stage3Item: "Stage 3.5 / Stage 3.6",
			reason:     "in-memory IdemSnapshot wire blob has no whole-file checksum and is not yet a FileSnapshotStore",
			wantErr:    errStage3CorruptSnapAccepted,
		}
	case snapFactoryRun, snapFactoryIdemPebble, snapFactoryKVPebble, snapFactoryQueuePeb:
		xfail = &stage3XFail{
			stage3Item: "Stage 3.5",
			reason:     "no per-file manifest checksum checked at FinalizeSnapshotFile; bit-flip in cold block / Pebble manifest file is not rejected at install time",
			wantErr:    errStage3CorruptSnapAccepted,
		}
	}

	var checkErr error
	if installErr == nil {
		checkErr = errStage3CorruptSnapAccepted
	}
	assertOrExpectStage3XFail(t, string(f.id), xfail, checkErr)

	// Regardless of whether the corrupt install was rejected or hit xfail, a
	// subsequent clean install MUST succeed and restore exact sender data.
	require.NoError(t, recv.installCapturedSnapshot(snap, 0))
	require.False(t, recv.needsCatchup())
	recv.store.Unfence(snap.term)
	recv.verifyCommittedPrefix(t, ctx, senderItems)
}

// ============================================================================
// Scenario 6: Continuous writes during transfer (all 4 kinds / 7 factories)
// ============================================================================

func runMatrixScenario6ContinuousWrites(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sys.NewRealClock()

	// the follower uses one worker.  pause the first data chunk so the
	// next chunk cannot start until the writes finish.  in-memory idem
	// sends the entire snapshot in the start response.
	transferActive := make(chan struct{})
	releaseTransfer := make(chan struct{})
	var pauseOnce sync.Once
	var chunks atomic.Int32
	var writesDuringActiveTransfer atomic.Int64
	var chunkAfterWrites atomic.Bool
	const concurrentWrites = 8
	wrapTransfer := func(base RPCTransport) RPCTransport {
		return &matrixInterceptTransport{
			base: base,
			onResp: func(reqID, respID uint8, payload []byte) (uint8, []byte, error) {
				switch {
				case !f.hasFile && reqID == MsgCatchupStartReq && respID == MsgCatchupStartResp:
					if resp, err := DecodeCatchupStartResp(payload); err != nil || !resp.OK {
						return respID, payload, nil
					}
				case reqID == MsgCatchupBlockChunkReq && respID == MsgCatchupBlockChunkResp,
					reqID == MsgCatchupAuxChunkReq && respID == MsgCatchupAuxChunkResp:
					chunk, err := DecodeCatchupChunkResp(payload)
					if err != nil || !chunk.OK || len(chunk.Data) == 0 {
						return respID, payload, nil
					}
					chunks.Add(1)
					if writesDuringActiveTransfer.Load() == concurrentWrites {
						chunkAfterWrites.Store(true)
					}
				default:
					return respID, payload, nil
				}
				pauseOnce.Do(func() {
					close(transferActive)
					select {
					case <-releaseTransfer:
					case <-time.After(10 * time.Second):
					}
				})
				return respID, payload, nil
			},
		}
	}

	cl := newMatrixReplicaCluster(t, f, clk, seed, wrapTransfer)

	// Seed initial committed writes before catchup begins.
	const initialWrites = 6
	for i := range initialWrites {
		require.NoError(t, cl.primaryNode.write(ctx, i))
	}

	// Background writer blocks deterministically until RunFullCatchup has a
	// live pinned catch-up session (ActiveCatchupSessions() > 0), executes
	// acknowledged writes WHILE the transfer is actively in progress, then
	// releases the transfer to complete.
	var (
		writerDone   = make(chan struct{})
		committedCnt atomic.Int64
		writerErr    atomic.Pointer[error]
	)
	committedCnt.Store(initialWrites)

	go func() {
		defer close(writerDone)
		defer close(releaseTransfer)
		select {
		case <-transferActive:
		case <-time.After(5 * time.Second):
			err := errors.New("timed out waiting for active catch-up session")
			writerErr.CompareAndSwap(nil, &err)
			return
		}
		if cl.primaryRep.ActiveCatchupSessions() <= 0 {
			err := errors.New("expected ActiveCatchupSessions() > 0 while transfer is paused")
			writerErr.CompareAndSwap(nil, &err)
			return
		}
		idx := initialWrites
		for range concurrentWrites {
			if cl.primaryRep.ActiveCatchupSessions() <= 0 {
				err := fmt.Errorf("catch-up session disappeared before write %d", idx)
				writerErr.CompareAndSwap(nil, &err)
				return
			}
			if err := cl.primaryNode.write(ctx, idx); err != nil {
				writerErr.CompareAndSwap(nil, &err)
				return
			}
			idx++
			committedCnt.Store(int64(idx))
			writesDuringActiveTransfer.Add(1)
		}
	}()

	catchupFS := sim.NewSimFS(sim.NewRand(seed + 900))
	catchupCtx, catchupCancel := context.WithTimeout(ctx, matrixCatchupTimeout)
	catchupErr := cl.followerRep.RunFullCatchup(catchupCtx, cl.primaryAddr, catchupFS)
	catchupCancel()
	<-writerDone
	require.NoError(t, catchupErr)
	if ep := writerErr.Load(); ep != nil {
		t.Fatalf("concurrent writer during active transfer failed: %v", *ep)
	}
	require.Equal(t, int64(concurrentWrites), writesDuringActiveTransfer.Load(),
		"must complete all %d acknowledged writes while catch-up session is actively in progress", concurrentWrites)

	if f.hasFile {
		require.GreaterOrEqual(t, chunks.Load(), int32(2))
		require.True(t, chunkAfterWrites.Load(), "no data chunk followed the acknowledged writes")
	}

	// Wait for follower to rejoin InSync and converge to the final primary LSN.
	matrixWaitUntil(t, 5*time.Second, "follower rejoins InSync", func() bool {
		row, ok := cl.coord.Table().Shard(cl.shardID)
		return ok && slices.Contains(row.InSync, cl.followerID)
	})

	// Issue one post-catchup write to verify normal steady-state replication works.
	finalIdx := int(committedCnt.Load())
	require.NoError(t, cl.primaryNode.write(ctx, finalIdx))
	totalCommitted := finalIdx + 1

	_, primaryDur, _, _ := cl.primaryNode.store.WALState()
	matrixWaitUntil(t, 5*time.Second, "follower catches up to primary committed LSN", func() bool {
		return cl.followerNode.store.CommittedLSN() >= primaryDur &&
			cl.followerNode.store.AppliedLSN() >= primaryDur
	})

	require.False(t, cl.followerRep.NeedsCatchup(), "follower must not need catchup after full transfer")
	cl.followerNode.store.Unfence(cl.primaryNode.store.Term())
	cl.followerNode.verifyCommittedPrefix(t, ctx, totalCommitted)
}

// ============================================================================
// Scenario 7: Exact and fuzzy snapshot LSN + post-snapshot WAL replay
// ============================================================================

func runMatrixScenario7ExactAndFuzzyLSN(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID: 107,
		seed:    seed,
	})
	defer sender.closeHandles()
	_, err := sender.store.AppendTermBarrier(1)
	require.NoError(t, err)

	// Batch 1 (items 0..2) -> exact LSN1.
	for i := range 3 {
		require.NoError(t, sender.write(ctx, i))
	}
	_, lsn1, _, _ := sender.store.WALState()

	// Exact snapshot at LSN1.
	exactSnap := sender.captureSnapshot(t, ctx, lsn1)
	require.Equal(t, lsn1, exactSnap.snapLSN, "exact snapshot should pin at LSN1")

	// Batch 2 (items 3..5) -> LSN2 > LSN1; flush/checkpoint so cold/engine state
	// advances to LSN2, then request a snapshot with minSnapLSN=LSN1 (fuzzy:
	// actualSnapLSN >= LSN1, or cold blocks already contain LSN2).
	// For run engine, also issue a non-idempotent IncrementMetaSize(+50) on run 0
	// BEFORE flushing to cold so the fuzzy cold block already reflects +50 while
	// WAL replay starts at lsn1+1; disabling retainCatchupColdDedup would double-
	// apply +50 and fail the exact MetaSize assertion below.
	for i := 3; i < 6; i++ {
		require.NoError(t, sender.write(ctx, i))
	}
	if f.id == snapFactoryRun {
		require.NoError(t, sender.runEng.IncrementMetaSize(ctx, matrixRunID(0), 50))
	}
	require.NoError(t, sender.flushAndCheckpoint(ctx))
	_, lsn2, _, _ := sender.store.WALState()
	require.Greater(t, lsn2, lsn1)

	fuzzySnap := sender.captureSnapshot(t, ctx, lsn1)
	require.GreaterOrEqual(t, fuzzySnap.snapLSN, lsn1)

	// Batch 3 (items 6..8) -> LSN3 > LSN2 (post-snapshot WAL records to replay).
	for i := 6; i < 9; i++ {
		require.NoError(t, sender.write(ctx, i))
	}
	var expectedRun0MetaSize int64
	if f.id == snapFactoryRun {
		require.NoError(t, sender.runEng.IncrementMetaSize(ctx, matrixRunID(0), 25))
		readCtx, readCancel := context.WithTimeout(ctx, matrixOpTimeout)
		sec, loadErr := sender.runEng.LoadSections(readCtx, matrixRunID(0), record.SectionMeta)
		readCancel()
		require.NoError(t, loadErr)
		expectedRun0MetaSize = sec.Meta.MetaSize
		require.GreaterOrEqual(t, expectedRun0MetaSize, int64(75))
	}
	_, lsn3, _, _ := sender.store.WALState()
	require.Greater(t, lsn3, lsn2)

	verifyRunMetaSize := func(t *testing.T, recv *snapMatrixNode, label string) {
		t.Helper()
		if f.id != snapFactoryRun {
			return
		}
		readCtx, readCancel := context.WithTimeout(ctx, matrixOpTimeout)
		sec, loadErr := recv.runEng.LoadSections(readCtx, matrixRunID(0), record.SectionMeta)
		readCancel()
		require.NoError(t, loadErr, "%s: LoadSections(run 0) failed", label)
		require.Equal(t, expectedRun0MetaSize, sec.Meta.MetaSize,
			"%s: run 0 MetaSize mismatch (non-idempotent IncrementMetaSize double-applied or lost)", label)
	}

	// Helper to collect sender WAL records in (fromLSN..toLSN].
	collectWALRange := func(fromLSN, toLSN uint64) []wal.Record {
		var recs []wal.Record
		rErr := sender.wal.ReplayShardRange(sender.opts.shardID, fromLSN, toLSN, func(rec wal.Record) error {
			recs = append(recs, rec)
			return nil
		})
		require.NoError(t, rErr)
		return recs
	}

	// Subcase A: Exact snapshot install at LSN1 + replay WAL (LSN1+1..LSN3).
	t.Run("exact_lsn_plus_wal_replay", func(t *testing.T) {
		recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
			shardID:        107,
			seed:           seed + 20,
			commitTracking: true,
			startFenced:    true,
		})
		defer recv.closeHandles()

		require.NoError(t, recv.installCapturedSnapshot(exactSnap, 0))
		require.False(t, recv.needsCatchup())
		recv.store.UnfenceFollower(exactSnap.term)

		recs := collectWALRange(exactSnap.snapLSN+1, lsn3)
		require.NotEmpty(t, recs)
		require.NoError(t, recv.store.ApplyReplicatedWithCommit(recs, lsn3))
		require.NoError(t, recv.store.FlushPendingReplicated())
		require.NoError(t, recv.wal.PersistCommittedLSN(recv.opts.shardID, lsn3))
		recv.store.SetCommittedLSN(lsn3)

		recv.store.Unfence(exactSnap.term)
		recv.verifyCommittedPrefix(t, ctx, 9)
		verifyRunMetaSize(t, recv, "exact_after_replay")

		// Reopen cleanly and verify installed + replayed state survives restart.
		recv.closeHandles()
		require.NoError(t, recv.open())
		recv.store.SetCommittedLSN(lsn3)
		recv.store.Unfence(exactSnap.term)
		recv.verifyCommittedPrefix(t, ctx, 9)
		verifyRunMetaSize(t, recv, "exact_after_reopen")
	})

	// Subcase B: Fuzzy snapshot (minSnapLSN=LSN1 while flushed state covers LSN2)
	// + replay WAL (fuzzySnap.snapLSN+1..LSN3).
	t.Run("fuzzy_lsn_plus_wal_replay", func(t *testing.T) {
		recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
			shardID:        107,
			seed:           seed + 40,
			commitTracking: true,
			startFenced:    true,
		})
		defer recv.closeHandles()

		require.NoError(t, recv.installCapturedSnapshot(fuzzySnap, 0))
		require.False(t, recv.needsCatchup())
		recv.store.UnfenceFollower(fuzzySnap.term)

		recs := collectWALRange(fuzzySnap.snapLSN+1, lsn3)
		require.NotEmpty(t, recs)
		require.NoError(t, recv.store.ApplyReplicatedWithCommit(recs, lsn3))
		require.NoError(t, recv.store.FlushPendingReplicated())
		require.NoError(t, recv.wal.PersistCommittedLSN(recv.opts.shardID, lsn3))
		recv.store.SetCommittedLSN(lsn3)

		recv.store.Unfence(fuzzySnap.term)
		recv.verifyCommittedPrefix(t, ctx, 9)
		verifyRunMetaSize(t, recv, "fuzzy_after_replay")

		// Reopen cleanly and verify installed + replayed state survives restart.
		recv.closeHandles()
		require.NoError(t, recv.open())
		recv.store.SetCommittedLSN(lsn3)
		recv.store.Unfence(fuzzySnap.term)
		recv.verifyCommittedPrefix(t, ctx, 9)
		verifyRunMetaSize(t, recv, "fuzzy_after_reopen")
	})
}

// ============================================================================
// Scenario 8: Engine tag mismatch refused before local wipe
// ============================================================================

func runMatrixScenario8EngineTagMismatch(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// Intercept MsgCatchupStartResp on the follower side to inject a mismatched
	// EngineTag while keeping all other snapshot metadata valid.
	var injectedMismatch atomic.Bool
	wrapMismatch := func(base RPCTransport) RPCTransport {
		return &matrixInterceptTransport{
			base: base,
			onResp: func(reqID, respID uint8, respPayload []byte) (uint8, []byte, error) {
				if reqID == MsgCatchupStartReq && respID == MsgCatchupStartResp {
					resp, err := DecodeCatchupStartResp(respPayload)
					if err == nil && resp.OK {
						resp.EngineTag = "wrong-engine-tag/999"
						injectedMismatch.Store(true)
						return respID, EncodeCatchupStartResp(resp), nil
					}
				}
				return respID, respPayload, nil
			},
		}
	}

	cl := newMatrixReplicaCluster(t, f, clk, seed, wrapMismatch)

	// Write items 0..2 on primary and wait for normal replication to commit them
	// onto the follower so the follower has real committed local data before
	// RunFullCatchup requests a full snapshot.
	require.NoError(t, cl.primaryNode.write(ctx, 0))
	require.NoError(t, cl.primaryNode.write(ctx, 1))
	require.NoError(t, cl.primaryNode.write(ctx, 2))
	_, pDur, _, _ := cl.primaryNode.store.WALState()
	matrixWaitUntil(t, 2*time.Second, "follower replicates initial items 0..2", func() bool {
		return cl.followerNode.store.CommittedLSN() >= pDur &&
			cl.followerNode.store.AppliedLSN() >= pDur
	})

	catchupFS := sim.NewSimFS(sim.NewRand(seed + 888))
	catchupCtx, catchupCancel := context.WithTimeout(ctx, matrixCatchupTimeout)
	err := cl.followerRep.RunFullCatchup(catchupCtx, cl.primaryAddr, catchupFS)
	catchupCancel()
	require.True(t, injectedMismatch.Load(), "no successful start response to change (err=%v)", err)

	if f.id == snapFactoryIdemMem {
		var checkErr error
		if err == nil {
			checkErr = errStage3IdemNoEngineTagCheck
		} else {
			require.ErrorIs(t, err, ErrSnapshotEngineMismatch)
		}
		assertOrExpectStage3XFail(t, string(f.id), &stage3XFail{
			stage3Item: "Stage 3.6",
			reason:     "in-memory IdemStore uses legacy r.idem catchup branch without SnapshotEngineTag check",
			wantErr:    errStage3IdemNoEngineTagCheck,
		}, checkErr)
		return
	}

	require.ErrorIs(t, err, ErrSnapshotEngineMismatch, "mismatched engine tag must be refused")
	require.False(t, cl.followerNode.needsCatchup(), "local store must NOT enter NeedsCatchup on refused tag")

	// Local committed data 0..2 must remain completely intact!
	cl.followerNode.verifyCommittedPrefix(t, ctx, 3)

	// Primary must have cleaned up its catchup session and unpinned cleanly.
	matrixWaitUntil(t, 2*time.Second, "primary cleans up aborted session after tag mismatch", func() bool {
		return cl.primaryRep.ActiveCatchupSessions() == 0
	})
}

// ============================================================================
// Scenario 9: Multi-family cut check (Queue: Block family Cut A + Aux Cut B)
// ============================================================================

func runMatrixScenario9MultiFamilyCutCheck(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// Create two independent queue primaries with MaxKHot=1, MinKHot=1 so both
	// spill items into ColdQueueStore + ColdIndex and stamp distinct non-zero
	// 128-bit CutIDs even at identical CheckpointLSN and CutEpoch.
	primA := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:         109,
		seed:            seed,
		queueForceEvict: true,
	})
	defer primA.closeHandles()
	_, err := primA.store.AppendTermBarrier(1)
	require.NoError(t, err)
	for i := range 5 {
		require.NoError(t, primA.write(ctx, i))
	}
	snapA := primA.captureSnapshot(t, ctx, 0)

	primB := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:         109,
		seed:            seed + 100,
		queueForceEvict: true,
	})
	defer primB.closeHandles()
	_, err = primB.store.AppendTermBarrier(1)
	require.NoError(t, err)
	for i := range 5 {
		require.NoError(t, primB.write(ctx, i))
	}
	snapB := primB.captureSnapshot(t, ctx, 0)

	// Verify both cuts have identical snapLSN / CheckpointLSN and CutEpoch,
	// yet distinct non-zero 128-bit CutIDs so the mixed install isolates the
	// CutID check specifically (not LSN or epoch divergence).
	require.Equal(t, snapA.snapLSN, snapB.snapLSN, "Cut A and Cut B must share identical snapLSN")
	coldIdxOf := func(n *snapMatrixNode) queueengine.ColdIndex {
		if n.qPebIdx != nil {
			return n.qPebIdx
		}
		return n.qMemIdx
	}
	idxA := coldIdxOf(primA)
	idxB := coldIdxOf(primB)
	require.NotNil(t, idxA, "primA must have an active ColdIndex")
	require.NotNil(t, idxB, "primB must have an active ColdIndex")
	epochA := idxA.CommittedEpoch()
	epochB := idxB.CommittedEpoch()
	require.Greater(t, epochA, uint64(0), "Cut A CommittedEpoch must be non-zero")
	require.Equal(t, epochA, epochB, "Cut A and Cut B must share identical CutEpoch")
	bindA, foundA, err := idxA.GetCheckpointCut(epochA)
	require.NoError(t, err)
	require.True(t, foundA, "Cut A must have a durable ColdCheckpointCutBinding")
	bindB, foundB, err := idxB.GetCheckpointCut(epochB)
	require.NoError(t, err)
	require.True(t, foundB, "Cut B must have a durable ColdCheckpointCutBinding")
	require.Equal(t, snapA.snapLSN, bindA.CheckpointLSN)
	require.Equal(t, bindA.CheckpointLSN, bindB.CheckpointLSN, "Cut A and Cut B must share identical CheckpointLSN")
	require.Equal(t, bindA.CutEpoch, bindB.CutEpoch, "Cut A and Cut B must share identical binding CutEpoch")
	require.NotEqual(t, [16]byte{}, bindA.CutID, "Cut A CutID must be non-zero")
	require.NotEqual(t, [16]byte{}, bindB.CutID, "Cut B CutID must be non-zero")
	require.NotEqual(t, bindA.CutID, bindB.CutID, "Cut A and Cut B must have distinct 128-bit CutIDs")

	// Mix Block family from Cut A with Aux family from Cut B.
	var mixedFiles []snapFilePayload
	var blockCount, auxCount int
	for _, fp := range snapA.files {
		if fp.file.Family == SnapshotFamilyBlock {
			mixedFiles = append(mixedFiles, fp)
			blockCount++
		}
	}
	for _, fp := range snapB.files {
		if fp.file.Family == SnapshotFamilyAux {
			mixedFiles = append(mixedFiles, fp)
			auxCount++
		}
	}
	require.Greater(t, blockCount, 0, "expected block family files from Cut A")
	require.Greater(t, auxCount, 0, "expected aux family files from Cut B")

	recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:         109,
		seed:            seed + 200,
		commitTracking:  true,
		startFenced:     true,
		queueForceEvict: true,
	})
	defer recv.closeHandles()

	// Perform install with mixed Cut A blocks + Cut B cold index.
	require.NoError(t, recv.snap.WipeForInstall())
	for _, fp := range mixedFiles {
		if len(fp.data) > 0 {
			require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
		}
		require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name))
	}
	err = recv.snap.ResetFromSnapshot(snapA.term, snapA.snapLSN, snapA.prefixHash)
	require.Error(t, err, "mismatched CutID across block and aux families MUST fail cut check")
	require.ErrorContains(t, err, "ColdIndex cut binding mismatch", "error must identify ColdIndex cut binding mismatch")
	require.ErrorContains(t, err, fmt.Sprintf("cutID=%x", bindA.CutID), "error must include checkpoint CutID from Cut A")
	require.ErrorContains(t, err, fmt.Sprintf("CutID:%v", bindB.CutID), "error must include aux binding CutID from Cut B")

	// Assert:
	//  1. Install marker remains durably on disk and NeedsCatchup stays true.
	require.True(t, recv.needsCatchup(), "NeedsCatchup must remain true after cut check failure")
	require.True(t, recv.coldQ.HasInstallMarker(), "install marker must remain on disk after cut check failure")

	//  2. WAL has NO RecShardReset record for this shard on the fresh receiver.
	rst, hasReset := recv.wal.ShardResetAnchor(recv.opts.shardID)
	require.False(t, hasReset,
		"WAL must not have any reset record on fresh receiver after failed cut check (got %+v)", rst)

	//  3. Abort + clean install with matching Cut B blocks + Cut B aux succeeds.
	recv.snap.AbortSnapshotInstall()
	require.NoError(t, recv.installCapturedSnapshot(snapB, 0))
	require.False(t, recv.needsCatchup())
	require.False(t, recv.coldQ.HasInstallMarker())
	recv.store.Unfence(snapB.term)
	recv.verifyCommittedPrefix(t, ctx, 5)
}

// ============================================================================
// Scenario 10: Concurrent reads during WipeForInstall (Stage 3.1b)
// ============================================================================

func runMatrixScenario10ConcurrentReadsDuringWipe(t *testing.T, f snapMatrixFactory, seed uint64) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	node := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
		shardID:        110,
		seed:           seed,
		commitTracking: true,
		startFenced:    false,
	})
	defer node.closeHandles()

	_, err := node.store.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, node.seedWrite(ctx, 0))
	require.NoError(t, node.flushAndCheckpoint(ctx))
	node.verifyCommittedPrefix(t, ctx, 1)

	// Pause the wipe operation mid-flight on disk I/O so we can issue concurrent
	// reads while WipeForInstall is genuinely active.
	wipeEntered := make(chan struct{})
	releaseWipe := make(chan struct{})
	var enterOnce sync.Once
	signalAndWait := func() {
		enterOnce.Do(func() {
			close(wipeEntered)
			<-releaseWipe
		})
	}

	var (
		wipeDone = make(chan error, 1)
		idemBlob []byte
		idemTerm uint64
		idemLSN  uint64
		idemHash uint64
	)
	if f.id == snapFactoryIdemMem {
		// Capture a valid snapshot blob for Restore (since idem_mem has no
		// WipeForInstall until Stage 3.6).
		sc := node.captureSnapshot(t, ctx, 0)
		idemBlob, idemTerm, idemLSN, idemHash = sc.idemBlob, sc.term, sc.snapLSN, sc.prefixHash
		node.engHook.setHooks(matrixSimFSHooks{
			onFdatasync: func(name string) error {
				if name == idemSnapTmpFilename {
					signalAndWait()
				}
				return nil
			},
		})
		go func() {
			wipeDone <- node.idemSt.Restore(idemBlob, idemTerm, idemLSN, idemHash)
		}()
	} else {
		var sawMarker atomic.Bool
		switch f.id {
		case snapFactoryIdemPebble, snapFactoryKVPebble:
			node.pebbleHook.setHooks(matrixVFSHooks{
				onCreate: func(name string) error {
					if isInstallMarkerName(name) {
						sawMarker.Store(true)
					}
					return nil
				},
				onRemoveAll: func(_ string) error {
					if sawMarker.Load() {
						signalAndWait()
					}
					return nil
				},
			})
		default:
			node.engHook.setHooks(matrixSimFSHooks{
				onOpen: func(name string) error {
					if isInstallMarkerName(name) {
						sawMarker.Store(true)
					}
					return nil
				},
				onSyncDir: func() error {
					if sawMarker.Load() {
						signalAndWait()
					}
					return nil
				},
			})
		}
		go func() {
			wipeDone <- node.snap.WipeForInstall()
		}()
	}

	select {
	case <-wipeEntered:
	case wErr := <-wipeDone:
		t.Fatalf("wipe exited before hitting pause hook: %v", wErr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WipeForInstall to enter disk wipe")
	}

	// Issue a concurrent read while WipeForInstall is paused mid-wipe.
	// Note for run engine: LoadItemsByID on a TierCold run spins forever retrying
	// cold.ErrInvalidColdLoc after e.cold.Wipe() leaves stale TierCold entries in
	// e.index (deadlocking Close() on lifecycleMu.LockAll() until Stage 3.1b adds
	// a fast-fail installing/needsCatchup guard on run reads). Use RecordExists
	// here so we observe the Stage 3.1b blocking behavior without hanging Close().
	type readResult struct {
		found bool
		err   error
	}
	readDone := make(chan readResult, 1)
	go func() {
		if f.id == snapFactoryRun {
			readCtx, readCancel := context.WithTimeout(ctx, matrixOpTimeout)
			defer readCancel()
			found, rErr := node.runEng.RecordExists(readCtx, matrixRunID(0))
			readDone <- readResult{found: found, err: rErr}
			return
		}
		found, _, rErr := node.read(ctx, 0)
		readDone <- readResult{found: found, err: rErr}
	}()

	// Also exercise a background queue scrub/inspect read during wipe to ensure
	// it never deadlocks the install.
	var scrubDone chan struct{}
	if f.isQueue {
		scrubDone = make(chan struct{})
		go func() {
			defer close(scrubDone)
			_ = node.queueSh.HasMaterializablePendingFinalizes()
		}()
	}

	var fastFailErr error
	select {
	case res := <-readDone:
		close(releaseWipe)
		if res.err == nil {
			fastFailErr = fmt.Errorf("%w (found=%v)", errStage3ReadAllowedDuringWipe, res.found)
		} else if !errors.Is(res.err, engine.ErrFenced) {
			fastFailErr = fmt.Errorf("read during wipe returned an unexpected error: %w", res.err)
		}
	case <-time.After(50 * time.Millisecond):
		// Read is blocked waiting for WipeForInstall to finish; release wipe and
		// verify NO deadlock occurs.
		close(releaseWipe)
		select {
		case <-readDone:
		case <-time.After(5 * time.Second):
			t.Fatal("DEADLOCK: concurrent read did not unblock after WipeForInstall completed")
		}
		fastFailErr = errStage3ReadBlockedDuringWipe
	}

	select {
	case wErr := <-wipeDone:
		require.NoError(t, wErr, "WipeForInstall must complete cleanly without deadlock")
	case <-time.After(5 * time.Second):
		t.Fatal("DEADLOCK: WipeForInstall did not finish after release")
	}
	if scrubDone != nil {
		select {
		case <-scrubDone:
		case <-time.After(5 * time.Second):
			t.Fatal("DEADLOCK: background queue scrub/inspect read deadlocked WipeForInstall")
		}
	}

	var xfail *stage3XFail
	switch f.id {
	case snapFactoryRun:
		xfail = &stage3XFail{
			stage3Item: "Stage 3.1b",
			reason:     "run Engine.WipeColdAndAuxForInstall holds lifecycleMu.LockAll() while LoadItemsByID/RecordExists blocks on lifecycleMu.RLock()",
			wantErr:    errStage3ReadBlockedDuringWipe,
		}
	case snapFactoryIdemMem:
		xfail = &stage3XFail{
			stage3Item: "Stage 3.1b / Stage 3.6",
			reason:     "in-memory IdemStore lacks WipeForInstall and Restore does not fast-fail reads with a transient error",
			wantErr:    errStage3ReadAllowedDuringWipe,
		}
	}
	assertOrExpectStage3XFail(t, string(f.id), xfail, fastFailErr)

	// after WipeForInstall the run index still points at the wiped cold
	// blocks, and LoadItemsByID retries cold.ErrInvalidColdLoc with no end.
	// the looping call keeps lifecycleMu, so Engine.Close never returns.  the
	// probe runs in a child process that counts the retries, and the parent
	// kills it.
	if f.id == snapFactoryRun {
		t.Run("run_LoadItemsByID_livelock_after_wipe", func(t *testing.T) {
			livelockErr := probeRunLoadItemsByIDLivelockInSubprocess(t)
			assertOrExpectStage3XFail(t, string(f.id), &stage3XFail{
				stage3Item: "Stage 3.1b",
				reason:     "run Engine.LoadItemsByID livelocks retrying cold.ErrInvalidColdLoc on stale TierCold index entry after WipeColdAndAuxForInstall",
				wantErr:    errStage3RunColdLoadLivelock,
			}, livelockErr)
		})
	}
}

// matrixCountingClock counts MonoNow calls.  the run engine reads the clock
// twice for each cold read, so the count shows how many times LoadItemsByID
// went around its retry loop.  the count stays at zero while the engine is idle.
type matrixCountingClock struct {
	sys.Clock
	monoReads atomic.Int64
}

func (c *matrixCountingClock) MonoNow() time.Duration {
	c.monoReads.Add(1)
	return c.Clock.MonoNow()
}

const (
	loadStarted    = "SNAP_MATRIX_READY_FOR_LOAD"
	loadCompleted  = "SNAP_MATRIX_LOAD_DONE"
	loadLivelocked = "SNAP_MATRIX_LOAD_LIVELOCK"
	loadStalled    = "SNAP_MATRIX_LOAD_STALL"

	// matrixLivelockClockReads is the number of clock reads inside one
	// LoadItemsByID call that the helper reports as a livelock.  one call
	// that returns reads the clock fewer than ten times.
	matrixLivelockClockReads = 1_000_000
	// matrixLivelockStallAfter is how long the helper waits with no new clock
	// read before it reports a blocked call.  a blocked call is a different
	// failure from a loop and does not match the livelock entry.
	matrixLivelockStallAfter = 30 * time.Second
	// matrixLivelockVerdictTimeout bounds the wait for the helper's verdict.
	matrixLivelockVerdictTimeout = 120 * time.Second
)

// TestSnapshotCrashMatrixRunLoadItemsByIDLivelockHelper runs in a child
// process for 10_ConcurrentReadsDuringWipe/run.  it prints one verdict line on
// stdout.  a looping LoadItemsByID keeps lifecycleMu, so Engine.Close never
// returns and the parent kills this process.
func TestSnapshotCrashMatrixRunLoadItemsByIDLivelockHelper(t *testing.T) {
	if os.Getenv("STATESTORE_SNAP_MATRIX_LIVELOCK_HELPER") != "1" {
		t.Skip("helper subprocess for TestSnapshotCrashMatrix/10_ConcurrentReadsDuringWipe/run")
	}
	ctx := context.Background()
	clk := &matrixCountingClock{
		Clock: sim.NewSimClock(time.Unix(1_700_000_000, 0)),
	}
	node := newSnapMatrixNode(t, allSnapMatrixFactories[0], clk, snapMatrixNodeOpts{
		shardID:        111,
		seed:           10150,
		commitTracking: true,
		startFenced:    false,
	})

	_, err := node.store.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, node.seedWrite(ctx, 0))
	require.NoError(t, node.flushAndCheckpoint(ctx))
	node.verifyCommittedPrefix(t, ctx, 1)

	require.NoError(t, node.snap.WipeForInstall())

	loadCtx, loadCancel := context.WithTimeout(ctx, matrixCatchupTimeout)
	defer loadCancel()
	base := clk.monoReads.Load()
	loadDone := make(chan error, 1)
	_, _ = fmt.Fprintln(os.Stdout, loadStarted)
	go func() {
		_, lErr := node.runEng.LoadItemsByID(loadCtx, matrixRunID(0), []string{"step-0"})
		loadDone <- lErr
	}()

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	lastReads, lastProgress := base, time.Now()
	for {
		select {
		case lErr := <-loadDone:
			_, _ = fmt.Fprintln(os.Stdout, loadCompleted)
			require.ErrorIs(t, lErr, engine.ErrFenced)
			node.closeHandles()
			return
		case <-tick.C:
		}
		reads := clk.monoReads.Load()
		if reads-base >= matrixLivelockClockReads {
			_, _ = fmt.Fprintf(os.Stdout, "%s clock_reads=%d\n", loadLivelocked, reads-base)
			select {}
		}
		if reads != lastReads {
			lastReads, lastProgress = reads, time.Now()
		} else if time.Since(lastProgress) > matrixLivelockStallAfter {
			_, _ = fmt.Fprintf(os.Stdout, "%s clock_reads=%d\n", loadStalled, reads-base)
			select {}
		}
	}
}

// probeRunLoadItemsByIDLivelockInSubprocess runs the helper and returns
// errStage3RunColdLoadLivelock only when the helper counted the retry loop.
// a slow child, a blocked call or a crash returns a different error.
func probeRunLoadItemsByIDLivelockInSubprocess(t *testing.T) error {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSnapshotCrashMatrixRunLoadItemsByIDLivelockHelper$")
	cmd.Env = append(os.Environ(), "STATESTORE_SNAP_MATRIX_LIVELOCK_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	var stderr, stdoutBuf bytes.Buffer
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Start())

	signals := make(chan string, 4)
	waitCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			fmt.Fprintln(&stdoutBuf, line)
			if strings.HasPrefix(line, "SNAP_MATRIX_") {
				signals <- line
			}
		}
		close(signals)
		waitCh <- errors.Join(scanner.Err(), cmd.Wait())
	}()
	kill := func() error {
		_ = cmd.Process.Kill()
		return <-waitCh
	}
	failed := func(stage string, waitErr error) error {
		return fmt.Errorf("livelock helper failed %s: err=%v stdout=%q stderr=%q",
			stage, waitErr, stdoutBuf.String(), stderr.String())
	}

	deadline := time.After(matrixLivelockVerdictTimeout)
	for {
		select {
		case line, ok := <-signals:
			switch {
			case !ok:
				return failed("without a verdict", <-waitCh)
			case line == loadStarted:
				continue
			case line == loadCompleted:
				select {
				case wErr := <-waitCh:
					if wErr != nil {
						return failed("after LoadItemsByID", wErr)
					}
					return nil
				case <-time.After(matrixLivelockVerdictTimeout):
					return failed("closing after LoadItemsByID", kill())
				}
			case strings.HasPrefix(line, loadLivelocked):
				_ = kill()
				return fmt.Errorf("%w (%s)", errStage3RunColdLoadLivelock, line)
			case strings.HasPrefix(line, loadStalled):
				return failed("with LoadItemsByID blocked and not looping", kill())
			}
		case <-deadline:
			return failed("waiting for a verdict", kill())
		}
	}
}
