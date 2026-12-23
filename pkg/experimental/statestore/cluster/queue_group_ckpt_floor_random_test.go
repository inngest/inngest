package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

var errCkptFloorRandomDiskDead = errors.New("ckpt floor random test: disk power lost")

type ckptFloorRandomDisk struct {
	mu      sync.Mutex
	gen     atomic.Int64
	events  atomic.Int64
	crashAt atomic.Int64
	rng     *sim.Rand
	walFS   *sim.SimFS
	cold    map[partition.PartitionID]*sim.SimFS
	peb     *vfs.MemFS
	seed    uint64
	full    atomic.Bool // sidecar writes return ENOSPC
}

type ckptFloorRandomFS struct {
	d    *ckptFloorRandomDisk
	fs   *sim.SimFS
	gen  int64
	cold bool
}

type ckptFloorRandomFile struct {
	sys.File
	w *ckptFloorRandomFS
}

func (w *ckptFloorRandomFS) ev() error {
	if w.d.gen.Load() != w.gen {
		return errCkptFloorRandomDiskDead
	}
	target := w.d.crashAt.Load()
	if n := w.d.events.Add(1); target > 0 && n == target {
		if w.d.crashFromEvent(target) {
			return errCkptFloorRandomDiskDead
		}
	}
	return nil
}

func (d *ckptFloorRandomDisk) pebbleFS() *vfs.MemFS {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.peb
}

func (d *ckptFloorRandomDisk) crash() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.crashLocked()
}

func (d *ckptFloorRandomDisk) crashFromEvent(target int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.crashAt.Load() != target {
		return false
	}
	d.crashLocked()
	return true
}

func (d *ckptFloorRandomDisk) disarm() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.crashAt.Load() == -1 {
		return false
	}
	d.crashAt.Store(0)
	return true
}

func (d *ckptFloorRandomDisk) crashLocked() {
	d.crashAt.Store(-1)
	d.gen.Add(1)
	d.peb = d.peb.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	d.walFS.Crash(sim.PowerLossDropAll)
	for _, f := range d.cold {
		f.Crash(sim.PowerLossDropAll)
	}
}

func (w *ckptFloorRandomFS) Open(n string) (sys.File, error) {
	if err := w.ev(); err != nil {
		return nil, err
	}
	if w.cold && w.d.full.Load() && strings.HasPrefix(n, "qgroup_ckpt.") && strings.HasSuffix(n, ".tmp") {
		return nil, syscall.ENOSPC
	}
	f, err := w.fs.Open(n)
	if err != nil {
		return nil, err
	}
	return &ckptFloorRandomFile{File: f, w: w}, nil
}

func (w *ckptFloorRandomFS) Remove(n string) error {
	if err := w.ev(); err != nil {
		return err
	}
	return w.fs.Remove(n)
}

func (w *ckptFloorRandomFS) Rename(a, b string) error {
	if err := w.ev(); err != nil {
		return err
	}
	return w.fs.Rename(a, b)
}

func (w *ckptFloorRandomFS) List() ([]string, error) { return w.fs.List() }

func (w *ckptFloorRandomFS) SyncDir() error {
	if err := w.ev(); err != nil {
		return err
	}
	return w.fs.SyncDir()
}

func (w *ckptFloorRandomFS) Lock(n string) (io.Closer, error) { return w.fs.Lock(n) }

func (f *ckptFloorRandomFile) Pwrite(p []byte, off int64) (int, error) {
	if err := f.w.ev(); err != nil {
		return 0, err
	}
	return f.File.Pwrite(p, off)
}

func (f *ckptFloorRandomFile) Fdatasync() error {
	if err := f.w.ev(); err != nil {
		return err
	}
	return f.File.Fdatasync()
}

type ckptFloorRandomRig struct {
	t     *testing.T
	d     *ckptFloorRandomDisk
	clk   sys.Clock
	wc    *wal.NodeWALCoordinator
	pool  *pebblepool.Pool
	qg    *QueueGroup
	must  map[partition.PartitionID]map[string]bool
	maybe map[partition.PartitionID]map[string]bool
	seq   int
}

const (
	ckptFloorRandomOutboxKind = outbox.OpKind(200)
	ckptFloorRandomPartC      = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 3)
)

func (r *ckptFloorRandomRig) dead() bool { return r.d.crashAt.Load() == -1 }

func (r *ckptFloorRandomRig) openDisk() error {
	gen := r.d.gen.Load()
	w, err := wal.Open(&ckptFloorRandomFS{d: r.d, fs: r.d.walFS, gen: gen}, wal.WithClock(r.clk), wal.WithPerShardLSN(true))
	if err != nil {
		return err
	}
	r.wc = wal.NewNodeWALCoordinator(w, r.clk)
	r.pool, err = pebblepool.Open(pebblepool.PoolConfig{
		Dir:           "pool",
		FS:            r.d.pebbleFS(),
		Class:         pebblepool.ClassQueue,
		NumDBs:        1,
		MemTableBytes: 1 << 20,
		Clock:         r.clk,
	})
	return err
}

func (r *ckptFloorRandomRig) openGroup() error {
	gen := r.d.gen.Load()
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               "n1",
		WALCoord:             r.wc,
		PebbleDB:             r.pool.DBForGroup(1),
		PebbleFS:             r.d.pebbleFS(),
		Clock:                r.clk,
		InitialRole:          queueengine.RolePrimary,
		ColdLogDisableAdvise: true,
		ColdLogFSFactory: func(pid partition.PartitionID) (sys.FileStore, error) {
			r.d.mu.Lock()
			defer r.d.mu.Unlock()
			if r.d.gen.Load() != gen {
				return nil, errCkptFloorRandomDiskDead
			}
			fs := r.d.cold[pid]
			if fs == nil {
				fs = sim.NewSimFS(sim.NewRand(r.d.seed + uint64(pid)*17))
				r.d.cold[pid] = fs
			}
			return &ckptFloorRandomFS{d: r.d, fs: fs, gen: gen, cold: true}, nil
		},
		ColdLogRemoveFS: func(pid partition.PartitionID) error {
			r.d.mu.Lock()
			defer r.d.mu.Unlock()
			if r.d.gen.Load() == gen {
				delete(r.d.cold, pid)
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	r.qg = qg
	_ = qg.RegisterOutboxHandler(ckptFloorRandomOutboxKind, func(context.Context, outbox.Txn, partition.PartitionSeq, outbox.Intent) (outbox.Outcome, error) {
		return outbox.Accepted(nil), nil
	})
	for _, p := range qg.sortedPartitionsSnapshot() {
		p.Mu.Lock()
		ep := p.LocalEpoch
		if p.Active {
			p.CPActivatedEpoch = ep
		}
		act := p.Active
		p.Mu.Unlock()
		qg.meta.RecordCPKnownEpoch(p.PartID, ep)
		if act {
			qg.meta.RecordCPActivatedEpoch(p.PartID, ep)
		}
	}
	return nil
}

func (r *ckptFloorRandomRig) ptr(pid partition.PartitionID) stqueue.PointerKey {
	return makeQueuePointerForGroup(makeQueueV2Scope16(0xCA48, uint64(pid-ckptGapA+1)), 1, uint64(pid-ckptGapA+1))
}

func (r *ckptFloorRandomRig) state(pid partition.PartitionID) (ep partition.OwnershipEpoch, active, frozen, ok bool) {
	p := r.qg.partition(pid)
	if p == nil {
		return 0, false, false, false
	}
	p.Mu.RLock()
	defer p.Mu.RUnlock()
	return p.LocalEpoch, p.Active, p.Frozen, !p.Reclaimed
}

func (r *ckptFloorRandomRig) enqueue(ctx context.Context, pid partition.PartitionID) {
	ep, act, fr, ok := r.state(pid)
	if !ok || !act || fr {
		return
	}
	id := fmt.Sprintf("j%d-%d", pid, r.seq)
	r.seq++
	r.maybe[pid][id] = true
	_, err := r.qg.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
		Pointer: r.ptr(pid),
		ItemID:  []byte(id),
		AtMS:    r.clk.Now().UnixMilli(),
	})
	if err == nil && !r.dead() {
		delete(r.maybe[pid], id)
		r.must[pid][id] = true
	}
}

func (r *ckptFloorRandomRig) verify(where string) {
	r.t.Helper()
	require.False(r.t, r.qg.Runtime().NeedsCatchup(), "%s: recovery deleted the state of the group", where)
	require.NoError(r.t, r.qg.FlushPendingReplicated(), where)
	for _, pid := range []partition.PartitionID{ckptGapA, ckptGapB, ckptFloorRandomPartC} {
		ep, act, fr, ok := r.state(pid)
		if len(r.must[pid]) == 0 && !ok {
			continue
		}
		require.True(r.t, ok, "%s: partition %d is gone, want %d jobs", where, pid, len(r.must[pid]))
		if !act || fr {
			continue
		}
		items, err := r.qg.PeekPointer(context.Background(), pid, ep, stqueue.PeekPointerReq{
			Pointer:  r.ptr(pid),
			UntilMS:  1 << 60,
			MaxItems: 100000,
		})
		require.NoError(r.t, err, where)
		got := map[string]bool{}
		for _, it := range items {
			got[string(it.ItemID)] = true
		}
		for id := range r.must[pid] {
			require.True(r.t, got[id], "%s: job %s lost", where, id)
		}
		for id := range got {
			require.True(r.t, r.must[pid][id] || r.maybe[pid][id], "%s: job %s came back", where, id)
		}
	}
}

func ckptFloorRandomEnv(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

// TestQueueGroupCheckpointFloorRandomPowerLoss runs randomized multi-partition
// queue-group operations (enqueues, cancels, outbox deliveries, freeze/unfreeze,
// snapshot staging/install/activation/reclaim, concurrent checkpoints, Pebble
// flushes, ENOSPC sidecar failures, remounts, and mid-I/O + recovery power
// losses) and verifies that WAL checkpoint floors never discard uncheckpointed
// records or wipe group state on recovery.
func TestQueueGroupCheckpointFloorRandomPowerLoss(t *testing.T) {
	defaultN := 50
	defaultSteps := 60
	if testing.Short() {
		defaultN = 10
		defaultSteps = 30
	}
	base := ckptFloorRandomEnv("QV2_CKPT_FLOOR_BASE", 1)
	n := ckptFloorRandomEnv("QV2_CKPT_FLOOR_N", defaultN)
	steps := ckptFloorRandomEnv("QV2_CKPT_FLOOR_STEPS", defaultSteps)

	src := newCkptGapRig(t, ckptFloorRandomPartC)
	src.enqueue(ckptFloorRandomPartC, 3)
	src.checkpoint()
	snap, err := src.qg.ReadPartitionSnapshotChunk(t.Context(), PartSnapReadReq{
		PartitionID:    ckptFloorRandomPartC,
		OwnershipEpoch: 1,
	})
	require.NoError(t, err)
	require.True(t, snap.Done)
	src.stop()

	var crashes, midCrashes, reopens atomic.Int64
	for i := range n {
		seed := uint64(base + i)
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			runQueueGroupCheckpointFloorRandom(t, seed, steps, snap, &crashes, &midCrashes, &reopens)
		})
	}
	t.Logf("crashes=%d mid=%d reopens=%d", crashes.Load(), midCrashes.Load(), reopens.Load())
}

func runQueueGroupCheckpointFloorRandom(t *testing.T, seed uint64, steps int, snap PartSnapReadResp, crashes, mid, reopens *atomic.Int64) {
	rng := sim.NewRand(seed)
	r := &ckptFloorRandomRig{
		t:   t,
		clk: newOffsetWallClock(),
		d: &ckptFloorRandomDisk{
			rng:   rng,
			walFS: sim.NewSimFS(sim.NewRand(seed + 9)),
			cold:  map[partition.PartitionID]*sim.SimFS{},
			peb:   vfs.NewCrashableMem(),
			seed:  seed,
		},
		must:  map[partition.PartitionID]map[string]bool{},
		maybe: map[partition.PartitionID]map[string]bool{},
	}
	for _, p := range []partition.PartitionID{ckptGapA, ckptGapB, ckptFloorRandomPartC} {
		r.must[p], r.maybe[p] = map[string]bool{}, map[string]bool{}
	}
	require.NoError(t, r.openDisk())
	require.NoError(t, r.openGroup())
	for _, p := range []partition.PartitionID{ckptGapA, ckptGapB} {
		r.qg.meta.RecordCPKnownEpoch(p, 1)
		require.NoError(t, r.qg.InitPartition(t.Context(), p, 1))
		r.qg.meta.RecordCPActivatedEpoch(p, 1)
		pp := r.qg.partition(p)
		pp.Mu.Lock()
		pp.CPActivatedEpoch = 1
		pp.Mu.Unlock()
	}
	cEpoch := partition.OwnershipEpoch(1)
	var trace []string
	defer func() {
		if t.Failed() {
			t.Logf("seed %d trace: %s", seed, strings.Join(trace, " "))
		}
	}()
	var bg sync.WaitGroup
	reboot := func(why string) {
		bg.Wait()
		_ = r.qg.Close()
		_ = r.pool.Close()
		_ = r.wc.Close()
		r.d.crashAt.Store(0)
		r.d.full.Store(false)
		// A second power loss can occur during recovery.
		for k := 0; ; k++ {
			if k < 3 && rng.Chance(0.3) {
				r.d.crashAt.Store(r.d.events.Load() + 1 + int64(rng.IntN(40)))
			}
			err := r.openDisk()
			if err == nil {
				err = r.openGroup()
				if err == nil && !r.dead() {
					break
				}
				if err == nil {
					_ = r.qg.Close()
				}
			}
			if !r.dead() {
				require.NoError(t, err, why)
			}
			trace = append(trace, "CRASH-IN-OPEN")
			if r.pool != nil {
				_ = r.pool.Close()
			}
			if r.wc != nil {
				_ = r.wc.Close()
			}
			r.d.crashAt.Store(0)
		}
		r.d.crashAt.Store(0)
		r.verify(why)
	}
	for s := 0; s < steps; s++ {
		if r.dead() {
			trace = append(trace, "CRASH-MID")
			mid.Add(1)
			reboot(fmt.Sprintf("step %d mid", s))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		pid := []partition.PartitionID{ckptGapA, ckptGapB, ckptFloorRandomPartC}[rng.IntN(3)]
		switch k := rng.IntN(100); {
		case k < 34:
			trace = append(trace, fmt.Sprintf("enq%d", pid-ckptGapA))
			for range 1 + rng.IntN(3) {
				r.enqueue(ctx, pid)
			}
		case k < 40:
			ep, act, fr, ok := r.state(pid)
			if ok && act && !fr {
				trace = append(trace, fmt.Sprintf("outbox%d", pid-ckptGapA))
				r.seq++
				_, _ = r.qg.DeliverOutbox(ctx, pid, ep, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: 7, SourceOpID: partition.PartitionSeq(r.seq)},
					DestPartID: pid,
					Kind:       ckptFloorRandomOutboxKind,
				})
			}
		case k < 45:
			ep, act, fr, ok := r.state(pid)
			if ok && act && !fr {
				for id := range r.must[pid] {
					trace = append(trace, fmt.Sprintf("cancel%d", pid-ckptGapA))
					delete(r.must[pid], id)
					r.maybe[pid][id] = true
					if err := r.qg.CancelItem(ctx, pid, ep, stqueue.CancelItemReq{
						Pointer:    r.ptr(pid),
						ItemIDHash: stqueue.HashItemID([]byte(id)),
					}); err == nil && !r.dead() {
						delete(r.maybe[pid], id)
					}
					break
				}
			}
		case k < 53:
			ep, act, fr, ok := r.state(pid)
			if !ok || !act {
				break
			}
			if !fr {
				trace = append(trace, fmt.Sprintf("freeze%d", pid-ckptGapA))
				_, _ = r.qg.FreezePartition(ctx, PartFreezeReq{PartitionID: pid, ExpectedEpoch: ep})
				break
			}
			fallthrough
		case k < 60:
			ep, act, fr, ok := r.state(pid)
			if ok && act && fr {
				trace = append(trace, fmt.Sprintf("unfreeze%d", pid-ckptGapA))
				_, err := r.qg.UnfreezePartition(ctx, PartUnfreezeReq{PartitionID: pid, ExpectedEpoch: ep, NewEpoch: ep + 1})
				if err == nil {
					r.qg.meta.RecordCPKnownEpoch(pid, ep+1)
					r.qg.MarkCPActivated(pid, ep+1)
				}
			}
		case k < 72:
			bgck := rng.Chance(0.5)
			save := rng.Chance(0.7)
			trace = append(trace, fmt.Sprintf("ckpt(bg=%v,save=%v)", bgck, save))
			qg, wc := r.qg, r.wc
			f := func() {
				_ = qg.ReclaimWALContext(context.Background())
				if save {
					_ = wc.PersistCheckpoints()
				}
			}
			if bgck {
				bg.Add(1)
				go func() { defer bg.Done(); f() }()
			} else {
				f()
			}
		case k < 76:
			trace = append(trace, "savefloor")
			_ = r.wc.PersistCheckpoints()
		case k < 82:
			trace = append(trace, "flush")
			_, _ = r.qg.flushDBContext(ctx)
		case k < 88: // stage, install, activate, or reclaim partition C
			ep, act, _, ok := r.state(ckptFloorRandomPartC)
			switch {
			case ok && act:
				if rng.Chance(0.4) {
					trace = append(trace, "reclaimC")
					for id := range r.must[ckptFloorRandomPartC] {
						r.maybe[ckptFloorRandomPartC][id] = true
					}
					r.must[ckptFloorRandomPartC] = map[string]bool{}
					_, _ = r.qg.ReclaimPartition(ctx, PartReclaimReq{PartitionID: ckptFloorRandomPartC, ReclaimBelowEpoch: ep + 1})
					cEpoch = max(cEpoch, ep+1)
				}
			default:
				cEpoch++
				commit := rng.Chance(0.6)
				trace = append(trace, fmt.Sprintf("stageC(ep=%d,commit=%v)", cEpoch, commit))
				req := PartSnapInstallReq{
					PartitionID:   ckptFloorRandomPartC,
					ExpectedEpoch: cEpoch,
					TargetGen:     uint64(cEpoch),
					SnapID:        snap.SnapID + uint64(cEpoch),
					SnapSeq:       snap.SnapSeq,
					Entries:       snap.Entries,
					Final:         true,
				}
				var err error
				if commit {
					_, err = r.qg.InstallPartitionSnapshotChunk(ctx, req)
				} else {
					_, err = r.qg.StagePartitionSnapshotChunk(ctx, req)
				}
				if err != nil && !r.dead() {
					trace = append(trace, "ERR:"+err.Error())
				}
				if err == nil && commit && rng.Chance(0.8) {
					for i := range 3 {
						r.maybe[ckptFloorRandomPartC][fmt.Sprintf("job-%d-%d", ckptFloorRandomPartC, i)] = true
					}
					r.qg.meta.RecordCPKnownEpoch(ckptFloorRandomPartC, cEpoch)
					_, err = r.qg.ActivatePartition(ctx, PartActivateReq{
						PartitionID: ckptFloorRandomPartC,
						Epoch:       cEpoch,
						TargetGen:   uint64(cEpoch),
						ExpectedSeq: req.SnapSeq,
					}, nil)
					if err == nil {
						r.qg.MarkCPActivated(ckptFloorRandomPartC, cEpoch)
					}
					trace = append(trace, fmt.Sprintf("activateC(err=%v)", err))
					if err == nil && !r.dead() {
						for i := range 3 {
							id := fmt.Sprintf("job-%d-%d", ckptFloorRandomPartC, i)
							delete(r.maybe[ckptFloorRandomPartC], id)
							r.must[ckptFloorRandomPartC][id] = true
						}
					}
				}
			}
		case k < 90:
			bg.Wait()
			if r.dead() {
				break
			}
			trace = append(trace, "ENOSPC-ckpt")
			r.d.full.Store(true)
			_ = r.qg.ReclaimWALContext(ctx)
			_ = r.wc.PersistCheckpoints()
			r.d.full.Store(false)
		case k < 93:
			bg.Wait()
			if !r.d.disarm() {
				break
			}
			trace = append(trace, "REMOUNT")
			reopens.Add(1)
			_ = r.qg.Close()
			require.NoError(t, r.openGroup())
			r.verify(fmt.Sprintf("step %d remount", s))
		case k < 96:
			if r.dead() {
				break
			}
			trace = append(trace, "POWERLOSS")
			crashes.Add(1)
			r.d.crash()
			reboot(fmt.Sprintf("step %d power loss", s))
		default:
			if r.d.crashAt.Load() == 0 {
				trace = append(trace, "arm")
				r.d.crashAt.Store(r.d.events.Load() + 1 + int64(rng.IntN(120)))
			}
		}
		cancel()
	}
	bg.Wait()
	if !r.dead() {
		r.d.crash()
	}
	reboot("end")
	_ = r.qg.Close()
	_ = r.pool.Close()
	_ = r.wc.Close()
}
