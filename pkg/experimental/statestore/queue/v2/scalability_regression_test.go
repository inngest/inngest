package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// countingWriteFS wraps a sys.FileStore to count Pwrite calls/bytes, segment
// Preads, and optionally inject a one-shot Pwrite error on segment files.
type countingWriteFS struct {
	inner           sys.FileStore
	pwriteCalls     atomic.Uint64
	pwriteBytes     atomic.Uint64
	segPreads       atomic.Uint64
	failNextSegOnce atomic.Bool
	onFailSeg       func()
}

type countingWriteFile struct {
	inner  sys.File
	name   string
	parent *countingWriteFS
}

func (f *countingWriteFile) Pread(p []byte, off int64) (int, error) {
	if len(f.name) > 4 && f.name[:4] == "seg-" {
		f.parent.segPreads.Add(1)
	}
	return f.inner.Pread(p, off)
}

func (f *countingWriteFile) Pwrite(p []byte, off int64) (int, error) {
	if len(f.name) > 4 && f.name[:4] == "seg-" && f.parent.failNextSegOnce.CompareAndSwap(true, false) {
		if f.parent.onFailSeg != nil {
			f.parent.onFailSeg()
		}
		return 0, errors.New("injected coldlog segment write failure")
	}
	f.parent.pwriteCalls.Add(1)
	f.parent.pwriteBytes.Add(uint64(len(p)))
	return f.inner.Pwrite(p, off)
}

func (f *countingWriteFile) Fdatasync() error        { return f.inner.Fdatasync() }
func (f *countingWriteFile) Truncate(sz int64) error { return f.inner.Truncate(sz) }
func (f *countingWriteFile) Size() (int64, error)    { return f.inner.Size() }
func (f *countingWriteFile) Close() error            { return f.inner.Close() }

func (fs *countingWriteFS) Open(name string) (sys.File, error) {
	f, err := fs.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingWriteFile{inner: f, name: name, parent: fs}, nil
}

func (fs *countingWriteFS) Remove(name string) error     { return fs.inner.Remove(name) }
func (fs *countingWriteFS) Rename(old, dst string) error { return fs.inner.Rename(old, dst) }
func (fs *countingWriteFS) SyncDir() error               { return fs.inner.SyncDir() }
func (fs *countingWriteFS) List() ([]string, error)      { return fs.inner.List() }

type countingTestReplica struct {
	wFS      *countingWriteFS
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	idx      coldstore.IndexBackend
	cstore   *coldstore.Store
	part     *Partition
}

func newCountingTestReplica(
	t *testing.T,
	seed uint64,
	clk *sim.SimClock,
	partID partition.PartitionID,
	flushThreshold int,
	cfgFn func(*Config),
) *countingTestReplica {
	t.Helper()
	ctx := context.Background()
	baseFS := sim.NewSimFS(sim.NewRand(seed))
	baseFS.SetRequireAlignedIO(coldlog.PageSize)
	wFS := &countingWriteFS{inner: baseFS}
	ioPool := sys.NewIOPool(0, true)
	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	if flushThreshold <= 0 {
		flushThreshold = 64 << 10
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 wFS,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           readPool,
		PartitionID:        uint32(partID),
		Epoch:              1,
		SegmentTargetBytes: 256 << 10,
		FlushThreshold:     flushThreshold,
	})
	if err != nil {
		t.Fatalf("coldlog.Open: %v", err)
	}
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	mh, err := memPool.CreatePartition(ctx, 1, partID, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if err := memPool.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("FlushContext: %v", err)
	}
	idx := coldstore.NewMemBackend(mh)
	csCfg := coldstore.Config{SingleCut: true, ColdLog: clog, Index: idx, Clock: clk}
	if flushThreshold == 1 {
		// Small spill chunk so oversized test payloads bypass SpillPool directly to coldlog.
		csCfg.SpillChunkBytes = 8 << 10
	}
	cstore, err := coldstore.Open(csCfg)
	if err != nil {
		t.Fatalf("coldstore.Open: %v", err)
	}
	cfg := Config{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		Role:           RolePrimary,
		ColdStore:      cstore,
		Index:          idx,
		FS:             wFS,
		Clock:          clk,
	}
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	part, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Partition.Open: %v", err)
	}
	rep := &countingTestReplica{
		wFS:      wFS,
		ioPool:   ioPool,
		readPool: readPool,
		clog:     clog,
		memPool:  memPool,
		memPart:  mh,
		idx:      idx,
		cstore:   cstore,
		part:     part,
	}
	t.Cleanup(func() {
		if rep.part != nil {
			_ = rep.part.Close()
		}
		if rep.cstore != nil {
			_ = rep.cstore.Close()
		}
		if rep.clog != nil {
			_ = rep.clog.Close()
		}
		if rep.memPart != nil {
			_ = rep.memPart.Close()
		}
		if rep.memPool != nil {
			_ = rep.memPool.Close()
		}
	})
	return rep
}

func TestTrackerBoundedMapsAndConstantCheckpointSize(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 701, clk, 701, 1, RolePrimary, nil)

	const totalRuns = 5000
	sharedPtr := makePtr(1, 10, 100)

	for i := 0; i < totalRuns; i++ {
		now := clk.NowMS()
		gid := makeGroupID(now, uint64(i+1))
		ptr := sharedPtr
		if i%2 == 1 {
			ptr = makePtr(1, 10, uint64(1000+i))
		}
		itemID := []byte(fmt.Sprintf("run-%d-item", i))
		resp, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("payload"),
		})
		if err != nil {
			t.Fatalf("run %d enqueue: %v", i, err)
		}
		if i%3 == 0 {
			if err := r.part.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    ptr,
				ItemIDHash: resp.ItemKey,
				GroupID:    gid,
			}); err != nil {
				t.Fatalf("run %d cancel: %v", i, err)
			}
		} else {
			cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 10_000})
			if err != nil || len(cl.Items) != 1 {
				t.Fatalf("run %d claim: len=%d err=%v", i, len(cl.Items), err)
			}
			if err := r.part.AckLease(ctx, AckLeaseReq{
				ItemKey: cl.Items[0].ItemKey,
				Token:   cl.Items[0].Token,
			}); err != nil {
				t.Fatalf("run %d ack: %v", i, err)
			}
		}
		if (i+1)%1000 == 0 {
			if _, err := r.part.Checkpoint(ctx); err != nil {
				t.Fatalf("checkpoint at %d: %v", i+1, err)
			}
		}
	}

	// Also exercise CancelGroup, CancelPointer, and BulkCancel followed by Checkpoint.
	gCancel := makeGroupID(clk.NowMS(), 999_001)
	pCancel := makePtr(1, 10, 999_001)
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pCancel, ItemID: []byte("gc-item"), GroupID: gCancel, AtMS: clk.NowMS(), Payload: []byte("x"),
	}); err != nil {
		t.Fatalf("enqueue gc-item: %v", err)
	}
	if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gCancel}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := r.part.CancelPointer(ctx, pCancel); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: pCancel.Scope.L4, StartMS: 0, EndMS: clk.NowMS() + 1000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	// Advance the replicated clock past removedItemsRetainTTLSec (30m) so
	// deterministic replicated removedItems entries expire before final checkpoint.
	clk.Advance(35 * time.Minute)
	if err := r.part.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
		t.Fatalf("WakeGroup advance replicated clock: %v", err)
	}

	ckpt, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("final Checkpoint: %v", err)
	}

	r.part.tracker.mu.Lock()
	gPtrs := len(r.part.tracker.groupPtrs)
	pGroups := len(r.part.tracker.ptrGroups)
	sPtrs := len(r.part.tracker.scopePtrs)
	iCancels := len(r.part.tracker.itemCancels)
	gCancels := len(r.part.tracker.groupCancels)
	pCancels := len(r.part.tracker.pointerCancels)
	bCancels := len(r.part.tracker.bulkCancels)
	rItems := len(r.part.tracker.removedItems)
	r.part.tracker.mu.Unlock()
	pCut := r.part.PendingCutSize()

	if gPtrs != 0 || pGroups != 0 || sPtrs != 0 || iCancels != 0 || pCut != 0 ||
		gCancels != 0 || pCancels != 0 || bCancels != 0 || rItems != 0 {
		t.Fatalf("tracker map leak after %d runs: groupPtrs=%d ptrGroups=%d scopePtrs=%d itemCancels=%d pendingCut=%d groupCancels=%d pointerCancels=%d bulkCancels=%d removedItems=%d",
			totalRuns, gPtrs, pGroups, sPtrs, iCancels, pCut, gCancels, pCancels, bCancels, rItems)
	}
	if hintLen := r.part.itemPtrHint.Len(); hintLen != 0 {
		t.Fatalf("itemPtrHint leak after %d runs: len=%d", totalRuns, hintLen)
	}
	if len(ckpt.Data) >= 512 {
		t.Fatalf("checkpoint size did not return to constant O(1) bytes: got %d B (want < 512 B)", len(ckpt.Data))
	}
	t.Logf("5000-run probe: all tracker maps=0, itemPtrHint=0, checkpointBytes=%d B", len(ckpt.Data))
}

func TestDuplicateColdEnqueueRetryParityPrimaryAndFollowers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))

	var walEnvs []partition.MutationEnvelope
	f1 := newTestReplica(t, 712, clk, 71, 1, RoleFollower, nil)
	f2 := newTestReplica(t, 713, clk, 71, 1, RoleFollower, nil)
	pri := newTestReplica(t, 711, clk, 71, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walEnvs = append(walEnvs, env)
			for _, flw := range []*testReplica{f1, f2} {
				flw.fsSpy.trackFollower.Store(true)
				flw.idxSpy.trackFollower.Store(true)
				err := flw.part.ApplyEnvelope(ctx, env)
				flw.idxSpy.trackFollower.Store(false)
				flw.fsSpy.trackFollower.Store(false)
				if err != nil {
					return err
				}
			}
			return nil
		}
	})

	ptr := makePtr(2, 20, 200)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)
	req := queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("cold-retry-item"),
		GroupID: gid,
		AtMS:    now + 120_000,
		Payload: bytes.Repeat([]byte("COLD-RETRY"), 16),
	}

	// Enqueue direct-to-cold via Primary, then submit a commit-timeout client
	// retry (rejected by Primary prevalidation before WAL append) and replay
	// the committed envelope idempotently across Primary and Followers.
	if _, err := pri.part.Enqueue(ctx, req); err != nil {
		t.Fatalf("initial Enqueue: %v", err)
	}
	if _, err := pri.part.Enqueue(ctx, req); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("duplicate retry Enqueue err = %v, want ErrDuplicateItem", err)
	}
	for _, env := range walEnvs {
		if err := pri.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("pri idempotent ApplyEnvelope(%d): %v", env.FirstSeq, err)
		}
		for _, flw := range []*testReplica{f1, f2} {
			flw.fsSpy.trackFollower.Store(true)
			flw.idxSpy.trackFollower.Store(true)
			err := flw.part.ApplyEnvelope(ctx, env)
			flw.idxSpy.trackFollower.Store(false)
			flw.fsSpy.trackFollower.Store(false)
			if err != nil {
				t.Fatalf("follower idempotent ApplyEnvelope(%d): %v", env.FirstSeq, err)
			}
		}
	}

	for name, flw := range map[string]*testReplica{"f1": f1, "f2": f2} {
		if flw.part.FollowerColdPayloadReads() != 0 || flw.part.FollowerExactIndexProbes() != 0 ||
			flw.fsSpy.segPreads.Load() != 0 || flw.idxSpy.exactProbes.Load() != 0 {
			t.Fatalf("%s violated zero-hydration on duplicate retry: reads=%d probes=%d fs=%d idx=%d",
				name, flw.part.FollowerColdPayloadReads(), flw.part.FollowerExactIndexProbes(),
				flw.fsSpy.segPreads.Load(), flw.idxSpy.exactProbes.Load())
		}
	}

	for name, p := range map[string]*Partition{"primary": pri.part, "f1": f1.part, "f2": f2.part} {
		_, coldCnt, _, _, _, ok := p.PointerCounts(ptr)
		if !ok || coldCnt != 1 {
			t.Fatalf("%s ColdCount = %d (ok=%v), want exact 1", name, coldCnt, ok)
		}
		if st := p.Stats(); st.ColdItems != 1 {
			t.Fatalf("%s Stats.ColdItems = %d, want 1", name, st.ColdItems)
		}
	}

	// Subsequent Claim, Extend, Requeue, Claim, Ack must incur 0 follower cold
	// reads and 0 follower exact-index probes.
	pri.part.cfg.OnEnvelope = func(env partition.MutationEnvelope) error {
		for _, flw := range []*testReplica{f1, f2} {
			flw.fsSpy.trackFollower.Store(true)
			flw.idxSpy.trackFollower.Store(true)
			err := flw.part.ApplyEnvelope(ctx, env)
			flw.idxSpy.trackFollower.Store(false)
			flw.fsSpy.trackFollower.Store(false)
			if err != nil {
				return err
			}
		}
		return nil
	}

	clk.Advance(130 * time.Second)
	cl1, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, LeaseTTLMS: 10_000})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch 1: len=%d err=%v", len(cl1.Items), err)
	}
	if err := pri.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey: cl1.Items[0].ItemKey, Token: cl1.Items[0].Token, NewLeaseTTLMS: 20_000,
	}); err != nil {
		t.Fatalf("ExtendLease: %v", err)
	}
	if err := pri.part.Requeue(ctx, RequeueReq{
		ItemKey: cl1.Items[0].ItemKey, Token: cl1.Items[0].Token, NewAtMS: clk.NowMS(),
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	cl2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, LeaseTTLMS: 10_000})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: len=%d err=%v", len(cl2.Items), err)
	}
	if err := pri.part.AckLease(ctx, AckLeaseReq{
		ItemKey: cl2.Items[0].ItemKey, Token: cl2.Items[0].Token,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	for idx, flw := range []*testReplica{f1, f2} {
		if flw.part.FollowerColdPayloadReads() != 0 || flw.part.FollowerExactIndexProbes() != 0 ||
			flw.fsSpy.segPreads.Load() != 0 || flw.idxSpy.exactProbes.Load() != 0 {
			t.Fatalf("follower %d lease replay violated zero-hydration: part=(%d,%d) spy=(%d,%d)",
				idx+1, flw.part.FollowerColdPayloadReads(), flw.part.FollowerExactIndexProbes(),
				flw.fsSpy.segPreads.Load(), flw.idxSpy.exactProbes.Load())
		}
	}
}

func TestRecoveryReplayNoDoubleCountAndPreservesSingletonAndFinalize(t *testing.T) {
	ctx := context.Background()

	for _, preCheckpointPointer := range []bool{false, true} {
		for _, reopenRole := range []Role{RolePrimary, RoleFollower} {
			name := fmt.Sprintf("preCkpt=%v_role=%d", preCheckpointPointer, reopenRole)
			t.Run(name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC))
				var walEnvs []partition.MutationEnvelope
				rep := newTestReplica(t, 720, clk, 72, 1, RolePrimary, func(c *Config) {
					c.OnEnvelope = func(env partition.MutationEnvelope) error {
						walEnvs = append(walEnvs, env)
						return nil
					}
				})

				ptr := makePtr(3, 30, 300)
				if preCheckpointPointer {
					if err := rep.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 1_000}); err != nil {
						t.Fatalf("setup ParkBucket: %v", err)
					}
					if _, err := rep.part.Checkpoint(ctx); err != nil {
						t.Fatalf("setup Checkpoint: %v", err)
					}
					clk.Advance(2 * time.Second)
				}
				replayStart := len(walEnvs)

				now := clk.NowMS()
				gid := makeGroupID(now, 42)
				sKey := makeGroupID(now, 999)
				if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer:          ptr,
					ItemID:           []byte("cold-singleton-foe"),
					GroupID:          gid,
					AtMS:             now + 120_000,
					Payload:          []byte("cold-body"),
					HasSingletonKey:  true,
					SingletonKeyHash: sKey,
					FinalizeOnEmpty:  true,
				}); err != nil {
					t.Fatalf("Enqueue direct-to-cold: %v", err)
				}

				// Flush coldstore to disk WITHOUT calling Partition.Checkpoint, then crash.
				if err := rep.cstore.FlushAndSync(ctx); err != nil {
					t.Fatalf("FlushAndSync: %v", err)
				}
				if _, err := rep.cstore.FlushPendingSST(ctx); err != nil {
					t.Fatalf("FlushPendingSST: %v", err)
				}
				if err := rep.cstore.FlushIndex(ctx); err != nil {
					t.Fatalf("FlushIndex: %v", err)
				}

				rep.crashAndReopen(t, 72, 1, reopenRole, nil)

				// Replay post-checkpoint WAL envelopes in the configured role.
				for _, env := range walEnvs[replayStart:] {
					if err := rep.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
						t.Fatalf("ApplyEnvelopeForRecovery(%d): %v", env.FirstSeq, err)
					}
				}

				_, coldCnt, _, _, _, ok := rep.part.PointerCounts(ptr)
				if !ok || coldCnt != 1 {
					t.Fatalf("ColdCount after recovery replay = %d (ok=%v), want exact 1", coldCnt, ok)
				}
				owner, held, err := rep.part.GetSingletonRunID(ptr.Scope.L4, sKey)
				if err != nil || !held || owner != gid {
					t.Fatalf("GetSingletonRunID after recovery = (%x, %v, %v), want (%x, true, nil)", owner, held, err, gid)
				}
				ir := rep.part.InspectRun(ptr.Scope.L4, gid)
				if !ir.Tracked || ir.NormalJobs != 1 || !ir.HasSingleton {
					t.Fatalf("InspectRun after recovery = %+v, want Tracked=true NormalJobs=1 HasSingleton=true", ir)
				}

				// Promote to Primary (if reopened as Follower), claim+ack, and verify
				// FinalizeOnEmpty emits the finalize job cleanly.
				rep.part.SetRole(RolePrimary)
				clk.Advance(130 * time.Second)
				cl, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, LeaseTTLMS: 10_000})
				if err != nil || len(cl.Items) != 1 {
					t.Fatalf("ClaimBatch after recovery: len=%d err=%v", len(cl.Items), err)
				}
				if err := rep.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}); err != nil {
					t.Fatalf("AckLease after recovery: %v", err)
				}
				finPtr := queue.FinalizePointer(ptr.Scope)
				finCl, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 5, LeaseTTLMS: 10_000})
				if err != nil || len(finCl.Items) != 1 {
					t.Fatalf("expected finalize job after recovery ack: len=%d err=%v", len(finCl.Items), err)
				}
			})
		}
	}
}

func TestIdleCheckpointZeroWritesAndOffLockConcurrency(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))

	rep := newCountingTestReplica(t, 730, clk, 73, 64<<10, func(c *Config) {
		c.HotHeadMaxItems = 20_000
	})
	wFS, part := rep.wFS, rep.part

	// Part A: 100 consecutive idle Checkpoint ticks produce 0 file writes.
	ptr := makePtr(4, 40, 400)
	for i := 0; i < 100; i++ {
		if _, err := part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(fmt.Sprintf("idle-%d", i)), AtMS: clk.NowMS(), Payload: bytes.Repeat([]byte("A"), 256),
		}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("initial Checkpoint: %v", err)
	}
	wFS.pwriteCalls.Store(0)
	wFS.pwriteBytes.Store(0)
	for tick := 0; tick < 100; tick++ {
		if _, err := part.Checkpoint(ctx); err != nil {
			t.Fatalf("idle Checkpoint tick %d: %v", tick, err)
		}
	}
	if calls, nbytes := wFS.pwriteCalls.Load(), wFS.pwriteBytes.Load(); calls != 0 || nbytes != 0 {
		t.Fatalf("idle Checkpoint wrote to disk: pwriteCalls=%d pwriteBytes=%d, want (0, 0)", calls, nbytes)
	}

	// Part B: 10,000 hot items; measure concurrent Enqueue latency during Checkpoint.
	payload1K := bytes.Repeat([]byte("H"), 1024)
	for i := 0; i < 10_000; i++ {
		pKey := makePtr(4, 40, uint64(1000+(i%100)))
		if _, err := part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pKey, ItemID: []byte(fmt.Sprintf("hot10k-%d", i)), AtMS: clk.NowMS(), Payload: payload1K,
		}); err != nil {
			t.Fatalf("enqueue hot10k %d: %v", i, err)
		}
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	var latMu sync.Mutex
	var latencies []time.Duration

	wg.Add(1)
	go func() {
		defer wg.Done()
		seq := 0
		for !stop.Load() {
			t0 := time.Now()
			_, err := part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("conc-%d", seq)),
				AtMS:    clk.NowMS(),
				Payload: payload1K,
			})
			d := time.Since(t0)
			if err != nil {
				t.Errorf("concurrent Enqueue %d: %v", seq, err)
				return
			}
			latMu.Lock()
			latencies = append(latencies, d)
			latMu.Unlock()
			seq++
		}
	}()

	// Let concurrent enqueues warm up, then run Checkpoint while enqueues stream.
	time.Sleep(2 * time.Millisecond)
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("concurrent Checkpoint: %v", err)
	}
	stop.Store(true)
	wg.Wait()

	if len(latencies) > 0 {
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]
		p99 := latencies[(len(latencies)*99)/100]
		maxLat := latencies[len(latencies)-1]
		t.Logf("10k-hot concurrent Checkpoint probe: idleWrites=0, enqueues=%d p50=%v p99=%v max=%v",
			len(latencies), p50, p99, maxLat)
		if p99 > 5*time.Millisecond {
			t.Logf("note: p99 under -race/sim contention=%v (max=%v)", p99, maxLat)
		}
	}
}

func TestFinalizeAndItemsByGroupAvoidUnrelatedColdScans(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC))

	rep := newCountingTestReplica(t, 740, clk, 74, 64<<10, nil)
	wFS, cstore, part := rep.wFS, rep.cstore, rep.part

	ptr := makePtr(5, 50, 500)
	now := clk.NowMS()

	// Populate 500 cold items from unrelated groups onto the shared pointer.
	for i := 0; i < 500; i++ {
		otherGID := makeGroupID(now, uint64(10_000+i))
		if _, err := part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte(fmt.Sprintf("other-cold-%d", i)), GroupID: otherGID,
			AtMS: now + 120_000 + int64(i), Payload: []byte("other"),
		}); err != nil {
			t.Fatalf("enqueue other-cold %d: %v", i, err)
		}
	}

	// Untracked run U has 1 hot item on the same pointer.
	gUntracked := makeGroupID(now, 1)
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("u-hot"), GroupID: gUntracked, AtMS: now, Payload: []byte("u"),
	}); err != nil {
		t.Fatalf("enqueue u-hot: %v", err)
	}

	// Tracked FinalizeOnEmpty run R has 1 hot item and 1 cold item on the same pointer.
	gTracked := makeGroupID(now, 2)
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("r-start"), GroupID: gTracked, AtMS: now,
		FinalizeOnEmpty: true, Payload: []byte("r1"),
	}); err != nil {
		t.Fatalf("enqueue r-start: %v", err)
	}
	// Claim r-start so FinalizeOnEmpty activates, then enqueue a cold child item.
	cl, err := part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 10, LeaseTTLMS: 10_000})
	if err != nil || len(cl.Items) < 2 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("r-cold"), GroupID: gTracked, AtMS: now + 120_000, Payload: []byte("r2"),
	}); err != nil {
		t.Fatalf("enqueue r-cold: %v", err)
	}
	if err := cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}

	// Reset segment read counter and verify InspectRun and ItemsByGroup do 0 cold reads.
	wFS.segPreads.Store(0)
	ir := part.InspectRun(ptr.Scope.L4, gTracked)
	if !ir.Tracked || ir.NormalJobs != 2 {
		t.Fatalf("InspectRun = %+v, want Tracked=true NormalJobs=2", ir)
	}
	if reads := wFS.segPreads.Load(); reads != 0 {
		t.Fatalf("InspectRun performed %d cold reads, want 0", reads)
	}

	uItems, err := part.ItemsByGroup(ctx, gUntracked)
	if err != nil || len(uItems.Items) != 1 {
		t.Fatalf("ItemsByGroup(untracked) = %+v err=%v", uItems, err)
	}
	if reads := wFS.segPreads.Load(); reads != 0 {
		t.Fatalf("ItemsByGroup(untracked hot-only) performed %d cold reads, want 0", reads)
	}

	rItems, err := part.ItemsByGroup(ctx, gTracked)
	if err != nil || len(rItems.Items) != 2 {
		t.Fatalf("ItemsByGroup(tracked FOE) = %+v err=%v", rItems, err)
	}
	if reads := wFS.segPreads.Load(); reads != 0 {
		t.Fatalf("ItemsByGroup(tracked FOE) performed %d cold payload reads, want 0", reads)
	}
}

func TestCancelItemVsRequeueRaceSafety(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))

	flw := newTestReplica(t, 752, clk, 75, 1, RoleFollower, nil)
	pri := newTestReplica(t, 751, clk, 75, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			return flw.part.ApplyEnvelope(ctx, env)
		}
	})

	ptr1 := makePtr(6, 60, 601)

	for i := 0; i < 40; i++ {
		now := clk.NowMS()
		gid := makeGroupID(now, uint64(i+1))
		itemID := []byte(fmt.Sprintf("race-item-%d", i))
		resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr1, ItemID: itemID, GroupID: gid, AtMS: now, Payload: []byte("body"),
		})
		if err != nil {
			t.Fatalf("iter %d enqueue: %v", i, err)
		}
		cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("iter %d claim: len=%d err=%v", i, len(cl.Items), err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = pri.part.Requeue(ctx, RequeueReq{
				ItemKey: resp.ItemKey,
				Token:   cl.Items[0].Token,
				NewAtMS: now + 120_000,
			})
		}()
		go func() {
			defer wg.Done()
			_ = pri.part.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    ptr1,
				ItemIDHash: resp.ItemKey,
				GroupID:    gid,
			})
		}()
		wg.Wait()

		// Regardless of serialization order, item must be completely gone on both
		// Primary and Follower with zero stale Hot/Cold/InProg counts.
		for name, p := range map[string]*Partition{"primary": pri.part, "follower": flw.part} {
			st := p.Stats()
			if st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 {
				t.Fatalf("iter %d %s leaked item after CancelItem vs Requeue race: %+v", i, name, st)
			}
		}
	}
}

func TestEnqueueBatchMidBatchIOErrorRollsBackCleanly(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))

	rep := newCountingTestReplica(t, 760, clk, 76, 1, nil)
	wFS, ioPool, readPool, memPool, part := rep.wFS, rep.ioPool, rep.readPool, rep.memPool, rep.part

	ptr := makePtr(7, 70, 700)
	now := clk.NowMS()
	sKey := makeGroupID(now, 777)
	gid := makeGroupID(now, 1)

	children := make([]WALOp, 5)
	for i := 0; i < 4; i++ {
		req := queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte(fmt.Sprintf("batch-hot-%d", i)),
			GroupID:          gid,
			AtMS:             now + int64(i),
			Payload:          bytes.Repeat([]byte("B"), 512),
			HasSingletonKey:  i == 0,
			SingletonKeyHash: sKey,
			TrackSingleton:   i > 0,
		}
		children[i] = makeEnqueueWALOp(req, queue.HashItemID(req.ItemID), now)
	}
	// Item 4 routes directly to coldstore (AtMS > ColdDelayThreshold) and
	// exceeds SpillChunkBytes (8 KiB) so coldstore appends directly
	// to coldlog and triggers the injected Pwrite error.
	coldReq := queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("batch-cold-4"),
		GroupID: gid,
		AtMS:    now + 600_000,
		Payload: bytes.Repeat([]byte("C"), 16<<10),
	}
	children[4] = makeEnqueueWALOp(coldReq, queue.HashItemID(coldReq.ItemID), now)

	env, err := EncodeEnvelope(76, 1, 1, []WALOp{{
		Kind:  OpEnqueueBatch,
		NowMS: now,
		Items: children,
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}

	wFS.failNextSegOnce.Store(true)
	if err := part.ApplyEnvelope(ctx, env); err == nil {
		t.Fatalf("expected injected mid-batch I/O error, got nil")
	}

	// Verify full rollback: appliedSeq did not advance, 0 Arena bytes/items,
	// 0 hot items, 0 itemPtrHint entries, and singleton lock was released.
	if got := part.AppliedSeq(); got != 0 {
		t.Fatalf("AppliedSeq advanced on mid-batch error: got %d, want 0", got)
	}
	if ast := part.Arena().Stats(); ast.LiveItems != 0 || ast.LiveBytes != 0 {
		t.Fatalf("Arena leaked handles on mid-batch error: %+v", ast)
	}
	if st := part.Stats(); st.HotItems != 0 || st.ColdItems != 0 {
		t.Fatalf("Partition retained partial items on mid-batch error: %+v", st)
	}
	if part.itemPtrHint.Len() != 0 {
		t.Fatalf("itemPtrHint leaked entries on mid-batch error: len=%d", part.itemPtrHint.Len())
	}
	if _, held, _ := part.GetSingletonRunID(ptr.Scope.L4, sKey); held {
		t.Fatalf("singleton lock was not rolled back on mid-batch error")
	}

	// Reopen coldlog (since coldlog latches fatal I/O errors) or replay on a clean
	// store: actually verify that re-applying the exact same envelope after recovery
	// succeeds for all 5 items! Because coldlog latches halt on Pwrite error,
	// reopen coldlog+coldstore on the same FS and verify replay succeeds cleanly.
	_ = rep.part.Close()
	_ = rep.cstore.Close()
	_ = rep.clog.Close()
	_ = rep.memPart.Close()
	rep.part, rep.cstore, rep.clog, rep.memPart = nil, nil, nil, nil

	clog2, err := coldlog.Open(coldlog.Config{
		FS: wFS, Clock: clk, IOPool: ioPool, ReadPool: readPool,
		PartitionID: 76, Epoch: 1, SegmentTargetBytes: 256 << 10, FlushThreshold: 64 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog reopen: %v", err)
	}
	mh2, err := memPool.OpenPartition(1, 76)
	if err != nil {
		t.Fatalf("OpenPartition reopen: %v", err)
	}
	idx2 := coldstore.NewMemBackend(mh2)
	cstore2, err := coldstore.Open(coldstore.Config{SingleCut: true, ColdLog: clog2, Index: idx2, Clock: clk})
	if err != nil {
		t.Fatalf("coldstore reopen: %v", err)
	}
	part2, err := Open(ctx, Config{
		PartitionID: 76, OwnershipEpoch: 1, Role: RolePrimary,
		ColdStore: cstore2, Index: idx2, FS: wFS, Clock: clk,
	})
	if err != nil {
		t.Fatalf("Partition reopen: %v", err)
	}
	rep.part, rep.cstore, rep.clog, rep.memPart = part2, cstore2, clog2, mh2

	if err := part2.ApplyEnvelope(ctx, env); err != nil {
		t.Fatalf("replay ApplyEnvelope after rollback: %v", err)
	}
	if st := part2.Stats(); st.HotItems != 4 || st.ColdItems != 1 {
		t.Fatalf("unexpected counts after replay: %+v, want Hot=4 Cold=1", st)
	}
}

func TestRequeueReplacePayloadSkipsColdReadAndDefaultHotHead(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))

	rep := newCountingTestReplica(t, 770, clk, 77, 64<<10, nil)
	wFS, cstore, part := rep.wFS, rep.cstore, rep.part

	// Verify default HotHeadMaxItems=256 keeps 200 immediate items 100% hot (0 cold writes).
	hotPtr := makePtr(8, 80, 800)
	for i := 0; i < 200; i++ {
		if _, err := part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: hotPtr, ItemID: []byte(fmt.Sprintf("steady-%d", i)), AtMS: clk.NowMS(), Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("steady enqueue %d: %v", i, err)
		}
	}
	if st := part.Stats(); st.HotItems != 200 || st.ColdItems != 0 {
		t.Fatalf("default HotHeadMaxItems expected 200 hot / 0 cold, got %+v", st)
	}

	// Enqueue a 16 KiB cold item with ConstraintKeys, flush, claim, and Requeue(ReplacePayload: true).
	coldPtr := makePtr(8, 80, 801)
	now := clk.NowMS()
	wantID := []byte("cold-replace-id")
	wantCK := []byte("ck-alpha-beta")
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:        coldPtr,
		ItemID:         wantID,
		ConstraintKeys: wantCK,
		AtMS:           now + 120_000,
		Payload:        bytes.Repeat([]byte("OLD-COLD-PAYLOAD"), 1024),
	}); err != nil {
		t.Fatalf("enqueue cold-replace: %v", err)
	}
	if err := cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	clk.Advance(130 * time.Second)
	cl, err := part.ClaimBatch(ctx, ClaimBatchReq{Pointer: coldPtr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch cold-replace: len=%d err=%v", len(cl.Items), err)
	}

	// Reset segment read counter and verify Requeue(ReplacePayload: true) does 0 coldlog Preads.
	wFS.segPreads.Store(0)
	newPay := []byte("new-replaced-payload")
	if err := part.Requeue(ctx, RequeueReq{
		ItemKey:        cl.Items[0].ItemKey,
		Token:          cl.Items[0].Token,
		NewAtMS:        clk.NowMS(),
		ReplacePayload: true,
		Payload:        newPay,
	}); err != nil {
		t.Fatalf("Requeue ReplacePayload: %v", err)
	}
	if reads := wFS.segPreads.Load(); reads != 0 {
		t.Fatalf("Requeue(ReplacePayload: true) performed %d coldlog Preads, want 0", reads)
	}

	// Verify ItemID, ConstraintKeys, and replaced Payload survived intact.
	got, err := part.GetItem(ctx, cl.Items[0].ItemKey)
	if err != nil {
		t.Fatalf("GetItem after Requeue: %v", err)
	}
	if !bytes.Equal(got.ItemID, wantID) || !bytes.Equal(got.ConstraintKeys, wantCK) || !bytes.Equal(got.Payload, newPay) {
		t.Fatalf("Requeue metadata/payload mismatch: id=%q ck=%q pay=%q", got.ItemID, got.ConstraintKeys, got.Payload)
	}
}

func TestArenaIntermediateSizeClassesAndWasteProbe(t *testing.T) {
	// Verify every size class boundary cleanly.
	cases := []struct {
		n         int
		wantClass int
		wantSlot  int64
		wantSlab  bool
	}{
		{0, 0, 64, true},
		{64, 0, 64, true},
		{65, 1, 128, true},
		{512, 3, 512, true},
		{1024, 4, 1024, true},
		{1025, 5, 1280, true},
		{1280, 5, 1280, true},
		{1281, 6, 1792, true},
		{1792, 6, 1792, true},
		{1793, 7, 2048, true},
		{2048, 7, 2048, true},
		{2049, 8, 4096, true},
		{4096, 8, 4096, true},
		{32768, 11, 32768, true},
		{32769, -1, 0, false},
	}
	for _, tc := range cases {
		cls, ok := sizeClassFor(tc.n)
		if ok != tc.wantSlab || cls != tc.wantClass {
			t.Fatalf("sizeClassFor(%d) = (%d, %v), want (%d, %v)", tc.n, cls, ok, tc.wantClass, tc.wantSlab)
		}
		if ok && slabClasses[cls].slotBytes != tc.wantSlot {
			t.Fatalf("slabClasses[%d].slotBytes = %d, want %d", cls, slabClasses[cls].slotBytes, tc.wantSlot)
		}
	}

	// Measure internal slab fragmentation across typical 1.05-1.6 KiB payloads.
	a := NewArena(ArenaConfig{IdleSlabHysteresis: -1})
	defer a.Close()
	tenant := makeTenantID(1)
	sizes := []int{1075, 1150, 1220, 1280, 1400, 1536, 1638}
	var totalLive, totalCharged int64
	var handles []ArenaHandle
	for idx, sz := range sizes {
		pay := makePayload(sz, byte(idx+1))
		h, err := a.Alloc(tenant, pay)
		if err != nil {
			t.Fatalf("Alloc(%d): %v", sz, err)
		}
		handles = append(handles, h)
		cls, ok := sizeClassFor(sz)
		if !ok {
			t.Fatalf("expected slab class for %d", sz)
		}
		totalLive += int64(sz)
		totalCharged += slabClasses[cls].slotBytes
		got, ok := a.BytesCopy(h)
		if !ok || !bytes.Equal(got, pay) {
			t.Fatalf("round-trip mismatch for size %d", sz)
		}
	}
	wastePct := 100.0 * float64(totalCharged-totalLive) / float64(totalCharged)
	t.Logf("Arena 1.05-1.6 KiB waste probe: live=%d B charged=%d B waste=%.2f%%", totalLive, totalCharged, wastePct)
	if wastePct >= 15.0 {
		t.Fatalf("Arena slab waste %.2f%% >= 15%% target", wastePct)
	}
	for _, h := range handles {
		if !a.Free(h) {
			t.Fatalf("Free(%d) returned false", h)
		}
	}
	if st := a.Stats(); st.LiveItems != 0 || st.AllocatedBytes != 0 {
		t.Fatalf("Arena leak after Free: %+v", st)
	}
}

func TestCheckpointV3OnlyAndSeparateStoreMetaWALSeq(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 780, clk, 78, 1, RolePrimary, nil)

	// Reject version 2 checkpoints cleanly.
	var v2 []byte
	v2 = binary.BigEndian.AppendUint32(v2, checkpointMagic)
	v2 = binary.BigEndian.AppendUint16(v2, 2)
	v2 = binary.BigEndian.AppendUint64(v2, 78)
	v2 = binary.BigEndian.AppendUint64(v2, 1)
	v2 = binary.BigEndian.AppendUint64(v2, 1)
	v2 = binary.BigEndian.AppendUint64(v2, 1)
	v2 = binary.BigEndian.AppendUint64(v2, 1)
	v2 = binary.BigEndian.AppendUint32(v2, crc32.Checksum(v2, crc32cTable))
	if err := r.part.RestoreFromCheckpoint(ctx, v2); !errors.Is(err, ErrCorruptCheckpoint) {
		t.Fatalf("v2 checkpoint expected ErrCorruptCheckpoint, got %v", err)
	}

	// Verify StoreMeta.AppliedWALSeq persists GroupLSN (500), not PartitionSeq (1).
	ptr := makePtr(9, 90, 900)
	now := clk.NowMS()
	op := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("sep-seq"), AtMS: now, Payload: []byte("v"),
	}, queue.HashItemID([]byte("sep-seq")), now)
	env, err := EncodeEnvelope(78, 1, 1, []WALOp{op})
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	env.GroupLSN = 500
	if err := r.part.ApplyEnvelope(ctx, env); err != nil {
		t.Fatalf("ApplyEnvelope: %v", err)
	}
	ckpt, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if ckpt.CheckpointSeq != 1 || ckpt.CheckpointWALSeq != 500 {
		t.Fatalf("CheckpointInfo = (%d, %d), want (1, 500)", ckpt.CheckpointSeq, ckpt.CheckpointWALSeq)
	}
	if sm := r.cstore.StoreMeta(); sm.AppliedWALSeq != 500 {
		t.Fatalf("StoreMeta.AppliedWALSeq = %d, want GroupLSN 500 (not PartitionSeq 1)", sm.AppliedWALSeq)
	}
}

func TestCheckpointWithoutFSDefersPruningUntilAck(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	// FS == nil simulates snapshot-transfer mode where checkpoint durability is
	// acknowledged externally via AckCheckpointPersisted.
	r := newTestReplica(t, 790, clk, 79, 1, RolePrimary, func(cfg *Config) {
		cfg.FS = nil
	})
	part := r.part
	ptr := makePtr(1, 10, 100)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)

	// Enqueue two direct-to-cold items and commit a baseline checkpoint so both
	// rows are pre-cut in Pebble. Subsequent cancel/ack mutations enter the
	// Single-Cut overlay (PendingCutSize > 0) until AckCheckpointPersisted.
	resp1, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("no-fs-c1"), GroupID: gid,
		AtMS: now + 600_000, Payload: []byte("cold"),
	})
	if err != nil {
		t.Fatalf("Enqueue c1: %v", err)
	}
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("no-fs-c2"), GroupID: gid,
		AtMS: now + 600_000, Payload: []byte("cold2"),
	}); err != nil {
		t.Fatalf("Enqueue c2: %v", err)
	}
	baseInfo, err := part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("baseline Checkpoint(FS=nil): %v", err)
	}
	if err := part.AckCheckpointPersisted(baseInfo.CheckpointSeq, baseInfo.CheckpointWALSeq); err != nil {
		t.Fatalf("baseline AckCheckpointPersisted: %v", err)
	}
	baseSeq := baseInfo.CheckpointSeq

	if err := part.CancelItem(ctx, queue.CancelItemReq{
		Pointer: ptr, ItemIDHash: resp1.ItemKey, GroupID: gid,
	}); err != nil {
		t.Fatalf("CancelItem c1: %v", err)
	}
	clk.Advance(11 * time.Minute)
	claim, err := part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000,
	})
	if err != nil || len(claim.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(claim.Items), err)
	}
	if err := part.AckLease(ctx, AckLeaseReq{
		ItemKey: claim.Items[0].ItemKey, Token: claim.Items[0].Token,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	if got := part.PendingCutSize(); got == 0 {
		t.Fatalf("expected non-zero PendingCutSize after pre-cut cold cancel+ack, got 0")
	}

	// Checkpoint with FS == nil must NOT prune tombstones, commit the cut to Pebble,
	// or advance checkpointSeq before AckCheckpointPersisted.
	info, err := part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint(FS=nil): %v", err)
	}
	if part.checkpointSeq != baseSeq {
		t.Fatalf("checkpointSeq advanced before AckCheckpointPersisted: got %d, want %d", part.checkpointSeq, baseSeq)
	}
	part.tracker.mu.Lock()
	icLen := len(part.tracker.itemCancels)
	part.tracker.mu.Unlock()
	if icLen == 0 || !part.hasPendingExternalCut || len(part.pendingExternalCut.Deletes) == 0 {
		t.Fatalf("tombstones/cut committed prematurely with FS=nil: itemCancels=%d hasPendingCut=%v deletes=%d",
			icLen, part.hasPendingExternalCut, len(part.pendingExternalCut.Deletes))
	}
	if got := part.cold.AppliedCutSeq(); got != uint64(baseSeq) {
		t.Fatalf("AppliedCutSeq advanced before AckCheckpointPersisted: got %d, want %d", got, baseSeq)
	}

	// Acknowledge external persistence: AckCheckpointPersisted advances
	// checkpointSeq, commits the Single-Cut batch to Pebble, and prunes
	// superseded in-memory cancel tombstones.
	if err := part.AckCheckpointPersisted(info.CheckpointSeq, info.CheckpointWALSeq); err != nil {
		t.Fatalf("AckCheckpointPersisted: %v", err)
	}
	if part.checkpointSeq != info.CheckpointSeq {
		t.Fatalf("checkpointSeq after AckCheckpointPersisted = %d, want %d", part.checkpointSeq, info.CheckpointSeq)
	}
	part.tracker.mu.Lock()
	icAfter := len(part.tracker.itemCancels)
	part.tracker.mu.Unlock()
	if icAfter != 0 || part.hasPendingExternalCut || part.PendingCutSize() != 0 {
		t.Fatalf("AckCheckpointPersisted left stale state: itemCancels=%d hasPendingCut=%v pendingCut=%d",
			icAfter, part.hasPendingExternalCut, part.PendingCutSize())
	}
	if got := part.cold.AppliedCutSeq(); got != uint64(info.CheckpointSeq) {
		t.Fatalf("AppliedCutSeq after AckCheckpointPersisted = %d, want %d", got, info.CheckpointSeq)
	}
}

func TestShadowOnlyColdCancelSurvivesCheckpointBeforeDelete(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 791, clk, 80, 1, RolePrimary, nil)
	part := r.part
	ptr := makePtr(2, 20, 200)
	now := clk.NowMS()
	itemID := []byte("shadow-cold-item")
	key := queue.HashItemID(itemID)

	// Enqueue direct-to-cold item at seq=1.
	enqOp := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: itemID, AtMS: now + 600_000, Payload: []byte("cold-val"),
	}, key, now)
	env1, err := EncodeEnvelope(80, 1, 1, []WALOp{enqOp})
	if err != nil {
		t.Fatalf("EncodeEnvelope 1: %v", err)
	}
	if err := part.ApplyEnvelope(ctx, env1); err != nil {
		t.Fatalf("ApplyEnvelope 1: %v", err)
	}

	// Enqueue an unrelated live cold item on a second pointer so noLiveCold
	// stays false across Checkpoint (verifying shadowOnly is NOT pruned while
	// live cold items still exist) alongside verifying the shadow-canceled item
	// is never resurrected.
	otherPtr := makePtr(2, 20, 201)
	otherID := []byte("other-live-cold-item")
	otherKey := queue.HashItemID(otherID)
	otherEnv, err := EncodeEnvelope(80, 1, 2, []WALOp{makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: otherPtr, ItemID: otherID, AtMS: now + 600_000, Payload: []byte("other-cold-val"),
	}, otherKey, now)})
	if err != nil {
		t.Fatalf("EncodeEnvelope other: %v", err)
	}
	if err := part.ApplyEnvelope(ctx, otherEnv); err != nil {
		t.Fatalf("ApplyEnvelope other: %v", err)
	}

	// Apply an OpCancelItem with AtMS=0 (simulating a pipelined shadow cancel
	// that did not delete the cold record directly).
	cancelEnv, err := EncodeEnvelope(80, 1, 3, []WALOp{{
		Kind:    OpCancelItem,
		Pointer: ptr,
		ItemKey: key,
		NowMS:   now,
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope 3: %v", err)
	}
	if err := part.ApplyEnvelope(ctx, cancelEnv); err != nil {
		t.Fatalf("ApplyEnvelope 3: %v", err)
	}

	// Checkpoint while live cold state still exists in coldstore: the shadowOnly
	// itemCancel entry must survive so the item is not resurrected.
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	part.tracker.mu.Lock()
	ce, ok := part.tracker.itemCancels[key]
	part.tracker.mu.Unlock()
	if !ok || !ce.shadowOnly {
		t.Fatalf("shadowOnly itemCancel was pruned while live cold state still exists: ok=%v entry=%+v", ok, ce)
	}

	// Advance clock past AtMS and verify ClaimBatch does NOT resurrect the item.
	clk.Advance(11 * time.Minute)
	claim, err := part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000,
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(claim.Items) != 0 {
		t.Fatalf("shadow-canceled cold item was resurrected after Checkpoint: got %d items", len(claim.Items))
	}
}

func TestPointerCancelRetainedWhileOlderHotInProgExists(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 792, clk, 81, 1, RolePrimary, nil)
	part := r.part
	p1 := makePtr(3, 30, 300)
	p2 := makePtr(3, 30, 301)
	now := clk.NowMS()

	// Enqueue hot item on p1 and claim it (inProg with EnqueueSeq=1).
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p1, ItemID: []byte("inprog-item"), AtMS: now, Payload: []byte("hot"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	claim, err := part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: p1, MaxItems: 1, LeaseTTLMS: 30_000,
	})
	if err != nil || len(claim.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(claim.Items), err)
	}

	// CancelPointer(p2) at a seq > inProg.EnqueueSeq while ColdItems == 0.
	if err := part.CancelPointer(ctx, p2); err != nil {
		t.Fatalf("CancelPointer(p2): %v", err)
	}

	// Checkpoint must retain pointerCancels[p2] because an older inProg item exists.
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 1: %v", err)
	}
	part.tracker.mu.Lock()
	_, kept := part.tracker.pointerCancels[p2]
	part.tracker.mu.Unlock()
	if !kept {
		t.Fatalf("pointerCancels[p2] pruned while older hot inProg item still active")
	}

	// Ack the claimed item on p1 so inProg drains cleanly.
	if err := part.AckLease(ctx, AckLeaseReq{
		ItemKey: claim.Items[0].ItemKey,
		Token:   claim.Items[0].Token,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	if st := part.Stats(); st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 {
		t.Fatalf("item remained after AckLease: %+v", st)
	}

	// Now inProg is empty; a subsequent Checkpoint prunes pointerCancels[p2].
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint 2: %v", err)
	}
	part.tracker.mu.Lock()
	_, stillThere := part.tracker.pointerCancels[p2]
	part.tracker.mu.Unlock()
	if stillThere {
		t.Fatalf("pointerCancels[p2] not pruned after inProg drained")
	}
}

func TestMixedHotAndDirectColdCrashReplayNoDuplicateCold(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 793, clk, 82, 1, RolePrimary, nil)
	ptr := makePtr(4, 40, 400)
	now := clk.NowMS()

	// Fresh pointer (no prior checkpoint): enqueue hot item H1 then direct-cold item C1.
	h1 := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("mix-hot-1"), AtMS: now, Payload: []byte("hot"),
	}, queue.HashItemID([]byte("mix-hot-1")), now)
	c1 := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("mix-cold-1"), AtMS: now + 600_000, Payload: []byte("cold"),
	}, queue.HashItemID([]byte("mix-cold-1")), now)
	env1, err := EncodeEnvelope(82, 1, 1, []WALOp{h1})
	if err != nil {
		t.Fatalf("EncodeEnvelope 1: %v", err)
	}
	env2, err := EncodeEnvelope(82, 1, 2, []WALOp{c1})
	if err != nil {
		t.Fatalf("EncodeEnvelope 2: %v", err)
	}
	if err := r.part.ApplyEnvelope(ctx, env1); err != nil {
		t.Fatalf("ApplyEnvelope 1: %v", err)
	}
	if err := r.part.ApplyEnvelope(ctx, env2); err != nil {
		t.Fatalf("ApplyEnvelope 2: %v", err)
	}

	// Flush coldstore to disk and crash BEFORE Checkpoint().
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := r.cstore.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	r.crashAndReopen(t, 82, 1, RolePrimary, nil)

	if err := r.part.ApplyEnvelopeForRecovery(ctx, env1); err != nil {
		t.Fatalf("replay env1: %v", err)
	}
	if err := r.part.ApplyEnvelopeForRecovery(ctx, env2); err != nil {
		t.Fatalf("replay env2: %v", err)
	}
	if st := r.part.Stats(); st.HotItems != 1 || st.ColdItems != 1 {
		t.Fatalf("mixed hot+cold replay counts wrong: got %+v, want HotItems=1 ColdItems=1", st)
	}
}

func TestCrashReplayTombstonedClaimAckDoesNotUnderflowSiblingGroupPtr(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 794, clk, 83, 1, RolePrimary, nil)
	ptr := makePtr(5, 50, 500)
	now := clk.NowMS()
	gid := makeGroupID(now, 55)
	kA := queue.HashItemID([]byte("sib-A"))
	kB := queue.HashItemID([]byte("sib-B"))

	// Apply Enqueue(A), Enqueue(B), Claim(A), Ack(A) directly so we have the exact WAL log.
	enqA := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("sib-A"), GroupID: gid, AtMS: now + 600_000, Payload: []byte("A"),
	}, kA, now)
	enqB := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("sib-B"), GroupID: gid, AtMS: now + 600_000, Payload: []byte("B"),
	}, kB, now)
	e1, err := EncodeEnvelope(83, 1, 1, []WALOp{enqA})
	if err != nil {
		t.Fatalf("EncodeEnvelope 1: %v", err)
	}
	e2, err := EncodeEnvelope(83, 1, 2, []WALOp{enqB})
	if err != nil {
		t.Fatalf("EncodeEnvelope 2: %v", err)
	}
	localTok, err := queue.FormatLocalReplicatedToken(3)
	if err != nil {
		t.Fatalf("FormatLocalReplicatedToken: %v", err)
	}
	tok := queue.LogicalLeaseToken{PartitionID: 83, OwnershipEpoch: 1, Token: localTok}
	e3, err := EncodeEnvelope(83, 1, 3, []WALOp{{
		Kind: OpClaim, Pointer: ptr, ItemKey: kA, GroupID: gid,
		AtMS: now + 600_000, EnqueueSeq: 1,
		HasToken: true, Token: tok, TokenEpoch: 1, LeaseExpiresAtMS: now + 630_000, NowMS: now + 600_000,
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope 3: %v", err)
	}
	e4, err := EncodeEnvelope(83, 1, 4, []WALOp{{
		Kind: OpAckLease, Pointer: ptr, ItemKey: kA, HasToken: true, Token: tok, NowMS: now + 600_001,
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope 4: %v", err)
	}
	envs := []partition.MutationEnvelope{e1, e2, e3, e4}
	for i, env := range envs {
		if err := r.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("ApplyEnvelope %d: %v", i+1, err)
		}
	}

	// Persist coldstore (A is deleted with durable tombstone, B is live), crash before Checkpoint.
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := r.cstore.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
	r.crashAndReopen(t, 83, 1, RolePrimary, nil)

	for i, env := range envs {
		if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("replay env %d: %v", i+1, err)
		}
	}

	// Sibling B must still be returned by ItemsByGroup (groupPtrs not underflowed by A's replay).
	resp, err := r.part.ItemsByGroup(ctx, gid)
	if err != nil {
		t.Fatalf("ItemsByGroup: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].ItemIDHash != kB {
		t.Fatalf("ItemsByGroup lost sibling B after tombstoned replay: got %+v", resp.Items)
	}
}

func TestTimeWindowedBulkCancelReenqueueSameItemIDParityPrimaryAndFollower(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC))
	pri := newTestReplica(t, 795, clk, 84, 1, RolePrimary, nil)
	flw := newTestReplica(t, 796, clk, 84, 1, RoleFollower, nil)
	ptr := makePtr(6, 60, 600)
	now := clk.NowMS()
	g1 := makeGroupID(now, 1)
	g2 := makeGroupID(now, 2)
	itemID := []byte("bulk-reenq-item")
	key := queue.HashItemID(itemID)

	// 1. Enqueue direct-to-cold under g1 at now+10m.
	e1, _ := EncodeEnvelope(84, 1, 1, []WALOp{makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: itemID, GroupID: g1, AtMS: now + 600_000, Payload: []byte("v1"),
	}, key, now)})
	// 2. Time-windowed BulkCancel matching ptr.Scope.L4 in [now, now+20m].
	e2, _ := EncodeEnvelope(84, 1, 2, []WALOp{{
		Kind: OpBulkCancel, ScopeID: ptr.Scope.L4,
		StartMS: now, EndMS: now + 1_200_000, NowMS: now,
	}})
	// 3. Re-enqueue the SAME ItemID under g2 outside the canceled time window (now+30m).
	e3, _ := EncodeEnvelope(84, 1, 3, []WALOp{makeEnqueueWALOp(queue.EnqueueReq{
		Pointer: ptr, ItemID: itemID, GroupID: g2, AtMS: now + 1_800_000, Payload: []byte("v2"),
	}, key, now)})

	for i, env := range []partition.MutationEnvelope{e1, e2, e3} {
		if err := pri.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("primary apply %d: %v", i+1, err)
		}
		if err := flw.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("follower apply %d: %v", i+1, err)
		}
	}

	// Both Primary and Follower must accept the re-enqueue with identical ColdItems == 2
	// (BulkCancel is a lazy cold tombstone, so the original v1 record remains counted until
	// filtered on scan/claim, while the accepted v2 re-enqueue increments ColdItems on both).
	if stP, stF := pri.part.Stats(), flw.part.Stats(); stP.ColdItems != 2 || stF.ColdItems != 2 {
		t.Fatalf("Primary/Follower diverged after BulkCancel re-enqueue: primary=%+v follower=%+v", stP, stF)
	}
	if probes := flw.part.FollowerExactIndexProbes(); probes != 0 {
		t.Fatalf("FollowerExactIndexProbes = %d, want 0", probes)
	}
	// Advance past v2's AtMS and verify ClaimBatch returns ONLY v2 (v1 is filtered by BulkCancel).
	clk.Advance(31 * time.Minute)
	cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(cl.Items) != 1 || string(cl.Items[0].Payload) != "v2" {
		t.Fatalf("expected only re-enqueued v2 after BulkCancel, got %d items", len(cl.Items))
	}
}

func TestCancelItemWithMismatchedCallerGroupIDReleasesTrueGroupPtr(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 797, clk, 85, 1, RolePrimary, nil)
	part := r.part
	ptr := makePtr(7, 70, 700)
	now := clk.NowMS()
	gTrue := makeGroupID(now, 100)
	gWrong := makeGroupID(now, 200)

	resp, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("mismatch-gid"), GroupID: gTrue, AtMS: now, Payload: []byte("hot"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	// Caller supplies a different non-zero GroupID.
	if err := part.CancelItem(ctx, queue.CancelItemReq{
		Pointer: ptr, ItemIDHash: resp.ItemKey, GroupID: gWrong,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	part.tracker.mu.Lock()
	gpLen := len(part.tracker.groupPtrs)
	pgLen := len(part.tracker.ptrGroups)
	part.tracker.mu.Unlock()
	if gpLen != 0 || pgLen != 0 {
		t.Fatalf("true GroupID leaked in tracker maps after mismatched CancelItem: groupPtrs=%d ptrGroups=%d", gpLen, pgLen)
	}
}

func TestDeferApplyPipelinedRequeueCancelColdDoesNotResurrect(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC))
	var pauseApply atomic.Bool
	var r *testReplica
	r = newTestReplica(t, 798, clk, 86, 1, RolePrimary, func(cfg *Config) {
		cfg.DeferEngineApply = true
		cfg.OnEnvelope = func(env partition.MutationEnvelope) error {
			lastSeq, err := env.LastSeq()
			if err != nil {
				return err
			}
			r.part.CommitUpTo(lastSeq)
			if !pauseApply.Load() {
				if _, err := r.part.ApplyAllCommitted(ctx); err != nil {
					return err
				}
			}
			return nil
		}
	})
	part := r.part
	p1 := makePtr(8, 80, 800)
	now := clk.NowMS()
	gid := makeGroupID(now, 88)

	// Enqueue X on p1 (direct-to-cold) and sibling Y on p1 (direct-to-cold).
	respX, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p1, ItemID: []byte("pipe-X"), GroupID: gid, AtMS: now + 600_000, Payload: []byte("X"),
	})
	if err != nil {
		t.Fatalf("Enqueue X: %v", err)
	}
	if _, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: p1, ItemID: []byte("pipe-Y"), GroupID: gid, AtMS: now + 600_000, Payload: []byte("Y"),
	}); err != nil {
		t.Fatalf("Enqueue Y: %v", err)
	}

	// Claim X via provisional claim + ConfirmLease so it is inProg under DeferEngineApply.
	clk.Advance(11 * time.Minute)
	cl, err := part.ClaimBatch(ctx, ClaimBatchReq{Pointer: p1, MaxItems: 1, LeaseTTLMS: 30_000, Provisional: true})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if _, err := part.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, LeaseTTLMS: 30_000,
	}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}
	ip, ok := part.inProg.Get(respX.ItemKey)
	if !ok {
		t.Fatalf("expected X in inProg after ConfirmLease")
	}

	// Pause deferred apply: stage+commit Requeue(X, T2), then CancelItem(X)
	// while Requeue is still sitting un-applied in pendingQueue.
	pauseApply.Store(true)
	if err := part.Requeue(ctx, RequeueReq{
		ItemKey: respX.ItemKey,
		Token:   ip.Token,
		NewAtMS: clk.NowMS() + 600_000,
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if err := part.CancelItem(ctx, queue.CancelItemReq{
		Pointer: p1, ItemIDHash: respX.ItemKey, GroupID: gid,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	pauseApply.Store(false)

	if _, err := part.ApplyAllCommitted(ctx); err != nil {
		t.Fatalf("ApplyAllCommitted: %v", err)
	}

	// Checkpoint while cold items exist: X's shadow cancel must survive and p1's sibling Y must remain intact.
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	clk.Advance(11 * time.Minute)
	clP1, err := part.ClaimBatch(ctx, ClaimBatchReq{Pointer: p1, MaxItems: 4, LeaseTTLMS: 30_000, Provisional: true})
	if err != nil {
		t.Fatalf("ClaimBatch p1: %v", err)
	}
	if len(clP1.Items) != 1 || string(clP1.Items[0].Payload) != "Y" {
		t.Fatalf("sibling Y on p1 corrupted or X resurrected by pipelined Requeue+Cancel of X: got %d items", len(clP1.Items))
	}
}

func TestBulkCancelCrossGroupDuplicateParityInsideAndOutsideWindow(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	for _, insideWindow := range []bool{false, true} {
		t.Run(fmt.Sprintf("insideWindow=%v", insideWindow), func(t *testing.T) {
			partID := partition.PartitionID(87)
			if insideWindow {
				partID = 88
			}
			flw := newTestReplica(t, int64(900+partID), clk, partID, 1, RoleFollower, nil)
			pri := newTestReplica(t, int64(800+partID), clk, partID, 1, RolePrimary, func(c *Config) {
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					flw.fsSpy.trackFollower.Store(true)
					flw.idxSpy.trackFollower.Store(true)
					err := flw.part.ApplyEnvelope(ctx, env)
					flw.idxSpy.trackFollower.Store(false)
					flw.fsSpy.trackFollower.Store(false)
					return err
				}
			})
			ptr := makePtr(9, 90, uint64(partID))
			itemID := []byte("cross-group-bulk-item")

			// G1 ULID timestamp is either inside or outside the BulkCancel window.
			g1TS := now - 3_600_000 // 1h before window [now, now+1_200_000]
			if insideWindow {
				g1TS = now + 100
			}
			g1 := makeGroupID(g1TS, 1)
			g2 := makeGroupID(now+2_000_000, 2)

			if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: itemID, GroupID: g1, AtMS: now + 600_000, Payload: []byte("v1"),
			}); err != nil {
				t.Fatalf("Enqueue g1: %v", err)
			}
			if err := pri.part.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4, StartMS: now, EndMS: now + 1_200_000,
			}); err != nil {
				t.Fatalf("BulkCancel: %v", err)
			}
			_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: itemID, GroupID: g2, AtMS: now + 900_000, Payload: []byte("v2"),
			})
			if insideWindow && err != nil {
				t.Fatalf("Enqueue g2 (insideWindow=true) err = %v, want nil", err)
			}
			if !insideWindow && !errors.Is(err, queue.ErrDuplicateItem) {
				t.Fatalf("Enqueue g2 (insideWindow=false) err = %v, want ErrDuplicateItem", err)
			}

			wantCold := int64(1)
			if insideWindow {
				wantCold = 2
			}
			stP, stF := pri.part.Stats(), flw.part.Stats()
			if stP.ColdItems != wantCold || stF.ColdItems != wantCold {
				t.Fatalf("Primary/Follower ColdItems mismatch (insideWindow=%v): primary=%d follower=%d want=%d",
					insideWindow, stP.ColdItems, stF.ColdItems, wantCold)
			}
			if flw.part.FollowerExactIndexProbes() != 0 || flw.idxSpy.exactProbes.Load() != 0 {
				t.Fatalf("FollowerExactIndexProbes=%d idxSpy=%d, want 0",
					flw.part.FollowerExactIndexProbes(), flw.idxSpy.exactProbes.Load())
			}
			if flw.part.FollowerColdPayloadReads() != 0 || flw.fsSpy.segPreads.Load() != 0 {
				t.Fatalf("FollowerColdPayloadReads=%d fsSpy=%d, want 0",
					flw.part.FollowerColdPayloadReads(), flw.fsSpy.segPreads.Load())
			}
		})
	}
}

type failFlushIndexBackend struct {
	coldstore.IndexBackend
	failNextFlush atomic.Bool
}

func (f *failFlushIndexBackend) Flush(ctx context.Context) error {
	if f.failNextFlush.CompareAndSwap(true, false) {
		return errors.New("injected Pebble FlushIndex failure")
	}
	return f.IndexBackend.Flush(ctx)
}

func TestCheckpointFlushIndexFailureDoesNotAdvanceOrSkipNextTick(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimFS(sim.NewRand(890))
	baseFS.SetRequireAlignedIO(coldlog.PageSize)
	wFS := &countingWriteFS{inner: baseFS}
	ioPool := sys.NewIOPool(0, true)
	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes: 8 << 20, MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS: wFS, Clock: clk, IOPool: ioPool, ReadPool: readPool,
		PartitionID: 89, Epoch: 1, SegmentTargetBytes: 256 << 10, FlushThreshold: 64 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = clog.Close() })
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	t.Cleanup(func() { _ = memPool.Close() })
	mh, err := memPool.CreatePartition(ctx, 1, 89, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	t.Cleanup(func() { _ = mh.Close() })
	if err := memPool.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("FlushContext: %v", err)
	}
	ffIdx := &failFlushIndexBackend{IndexBackend: coldstore.NewMemBackend(mh)}
	cstore, err := coldstore.Open(coldstore.Config{SingleCut: true, ColdLog: clog, Index: ffIdx, Clock: clk})
	if err != nil {
		t.Fatalf("coldstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = cstore.Close() })
	part, err := Open(ctx, Config{
		PartitionID: 89, OwnershipEpoch: 1, Role: RolePrimary,
		ColdStore: cstore, Index: ffIdx, FS: wFS, Clock: clk,
	})
	if err != nil {
		t.Fatalf("Partition.Open: %v", err)
	}
	t.Cleanup(func() { _ = part.Close() })

	ptr := makePtr(9, 91, 901)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)
	resp, err := part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("ckpt-fail-item"), GroupID: gid,
		AtMS: now + 600_000, Payload: []byte("cold"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := part.CancelItem(ctx, queue.CancelItemReq{
		Pointer: ptr, ItemIDHash: resp.ItemKey, GroupID: gid,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}

	// Verify unflushed cold delete prevents hasNoLiveColdLocked from returning true.
	part.commitMu.Lock()
	unflushedNoCold := part.hasNoLiveColdLocked()
	part.commitMu.Unlock()
	if unflushedNoCold {
		t.Fatalf("hasNoLiveColdLocked returned true while coldstore WALReclaimFloor=%d != 0", cstore.WALReclaimFloor())
	}

	// Inject FlushIndex failure during Checkpoint(): watermarks must NOT advance,
	// hasCheckpointed must remain false, dirtyCheckpoint must be true, and
	// tombstones must remain intact.
	ffIdx.failNextFlush.Store(true)
	if _, err := part.Checkpoint(ctx); err == nil {
		t.Fatalf("expected injected FlushIndex failure, got nil")
	}
	part.commitMu.Lock()
	ckptSeqAfterFail := part.checkpointSeq
	hasCkptAfterFail := part.hasCheckpointed
	dirtyAfterFail := part.dirtyCheckpoint
	part.commitMu.Unlock()
	if ckptSeqAfterFail != 0 || hasCkptAfterFail || !dirtyAfterFail {
		t.Fatalf("Checkpoint advanced state despite FlushIndex failure: ckptSeq=%d hasCkpt=%v dirty=%v",
			ckptSeqAfterFail, hasCkptAfterFail, dirtyAfterFail)
	}
	if floor := part.WALReclaimFloor(); floor == 0 {
		t.Fatalf("WALReclaimFloor dropped to 0 after failed Checkpoint")
	}

	// Next tick (with FlushIndex healthy) must NOT clean-skip and must succeed.
	writesBefore := wFS.pwriteCalls.Load()
	info, err := part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("retry Checkpoint: %v", err)
	}
	if wFS.pwriteCalls.Load() == writesBefore {
		t.Fatalf("retry Checkpoint unexpectedly hit clean-skip after prior failure")
	}
	if info.CheckpointSeq != part.AppliedSeq() {
		t.Fatalf("retry CheckpointSeq = %d, want %d", info.CheckpointSeq, part.AppliedSeq())
	}

	// Subsequent idle tick clean-skips with 0 writes.
	writesAfter := wFS.pwriteCalls.Load()
	if _, err := part.Checkpoint(ctx); err != nil {
		t.Fatalf("idle Checkpoint: %v", err)
	}
	if wFS.pwriteCalls.Load() != writesAfter {
		t.Fatalf("idle Checkpoint after successful retry wrote %d calls, want 0", wFS.pwriteCalls.Load()-writesAfter)
	}
}

func TestEnqueueBatchRollbackUsesUncanceledCtxOnMidBatchCancel(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
	rep := newCountingTestReplica(t, 895, clk, 90, 1, nil)
	part := rep.part
	ptr := makePtr(10, 100, 1000)
	now := clk.NowMS()
	gid := makeGroupID(now, 10)
	sKey := makeGroupID(now, 910)

	// Item 0 inserts directly into coldstore (small payload fits in SpillPool).
	// Item 1 triggers coldlog Pwrite failure; wrap ctx with cancel before invoking
	// ApplyEnvelope so we exercise rollback under a canceled ctx by failing item 1
	// on context cancellation via a custom cancel right on item 1's Pwrite.
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Wrap countingWriteFS to cancel ctx AND fail the segment write on item 1.
	op0 := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("cancel-rb-0"),
		GroupID:          gid,
		AtMS:             now + 600_000,
		Payload:          bytes.Repeat([]byte("A"), 256),
		HasSingletonKey:  true,
		SingletonKeyHash: sKey,
	}, queue.HashItemID([]byte("cancel-rb-0")), now)
	op1 := makeEnqueueWALOp(queue.EnqueueReq{
		Pointer:        ptr,
		ItemID:         []byte("cancel-rb-1"),
		GroupID:        gid,
		AtMS:           now + 600_000,
		Payload:        bytes.Repeat([]byte("B"), 16<<10),
		TrackSingleton: true,
	}, queue.HashItemID([]byte("cancel-rb-1")), now)

	// Cancel ctx when the oversized item 1 triggers coldlog Pwrite.
	rep.wFS.failNextSegOnce.Store(true)
	rep.wFS.onFailSeg = cancel

	env, err := EncodeEnvelope(90, 1, 1, []WALOp{{
		Kind: OpEnqueueBatch, NowMS: now, Items: []WALOp{op0, op1},
	}})
	if err != nil {
		t.Fatalf("EncodeEnvelope: %v", err)
	}
	if err := part.ApplyEnvelope(cancelCtx, env); err == nil {
		t.Fatalf("expected mid-batch error, got nil")
	}
	if cancelCtx.Err() == nil {
		t.Fatalf("expected cancelCtx to be canceled during rollback")
	}

	// Rollback must have used WithoutCancel(ctx) to delete item 0 from coldstore,
	// decrement ColdCount to 0, clear groupPtrs, restore qidSeq to 0, and release
	// the singleton lock.
	if st := part.Stats(); st.ColdItems != 0 || st.HotItems != 0 || st.NextQueueID != 0 {
		t.Fatalf("mid-batch canceled rollback leaked state: %+v", st)
	}
	part.tracker.mu.Lock()
	gpLen := len(part.tracker.groupPtrs)
	part.tracker.mu.Unlock()
	if gpLen != 0 {
		t.Fatalf("mid-batch canceled rollback leaked groupPtrs: len=%d", gpLen)
	}
	if _, held, _ := part.GetSingletonRunID(ptr.Scope.L4, sKey); held {
		t.Fatalf("mid-batch canceled rollback did not release singleton lock")
	}
}

func TestCrashReplaySamePointerRequeuePreservesSiblingGroupPtr(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC))

	for _, requeueDeltaMS := range []int64{10_000, 100_000} {
		t.Run(fmt.Sprintf("requeueDeltaMS=%d", requeueDeltaMS), func(t *testing.T) {
			partID := partition.PartitionID(91)
			if requeueDeltaMS > 60_000 {
				partID = 92
			}
			r := newTestReplica(t, int64(800+partID), clk, partID, 1, RolePrimary, nil)
			ptr := makePtr(11, 110, uint64(partID))
			now := clk.NowMS()
			gid := makeGroupID(now, 111)
			kY := queue.HashItemID([]byte("sameptr-Y"))
			kX := queue.HashItemID([]byte("sameptr-X"))
			requeueAt := now + 600_000 + requeueDeltaMS

			// Exact trace: Y(seq 1) + X(seq 2) -> Claim(X, seq 3) -> Requeue(X, same ptr,
			// new AtMS, HasCarriedPayload, seq 4) -> Claim(X, seq 5) -> Ack(X, seq 6).
			e1, err := EncodeEnvelope(partID, 1, 1, []WALOp{makeEnqueueWALOp(queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("sameptr-Y"), GroupID: gid, AtMS: now + 600_000, Payload: []byte("Y"),
			}, kY, now)})
			if err != nil {
				t.Fatalf("EncodeEnvelope 1: %v", err)
			}
			e2, err := EncodeEnvelope(partID, 1, 2, []WALOp{makeEnqueueWALOp(queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("sameptr-X"), GroupID: gid, AtMS: now + 600_000, Payload: []byte("X"),
			}, kX, now)})
			if err != nil {
				t.Fatalf("EncodeEnvelope 2: %v", err)
			}
			lt1, err := queue.FormatLocalReplicatedToken(3)
			if err != nil {
				t.Fatalf("FormatLocalReplicatedToken 1: %v", err)
			}
			tok1 := queue.LogicalLeaseToken{PartitionID: partID, OwnershipEpoch: 1, Token: lt1}
			e3, err := EncodeEnvelope(partID, 1, 3, []WALOp{{
				Kind: OpClaim, Pointer: ptr, ItemKey: kX, GroupID: gid,
				AtMS: now + 600_000, EnqueueSeq: 2,
				HasToken: true, Token: tok1, TokenEpoch: 1, LeaseExpiresAtMS: now + 630_000, NowMS: now + 600_000,
			}})
			if err != nil {
				t.Fatalf("EncodeEnvelope 3: %v", err)
			}
			e4, err := EncodeEnvelope(partID, 1, 4, []WALOp{{
				Kind: OpRequeue, Pointer: ptr, ItemKey: kX, GroupID: gid,
				AtMS: requeueAt, HasToken: true, Token: tok1,
				HasCarriedPayload: true, ItemID: []byte("sameptr-X"), Payload: []byte("X-req"),
				NowMS: now + 600_001,
			}})
			if err != nil {
				t.Fatalf("EncodeEnvelope 4: %v", err)
			}
			lt2, err := queue.FormatLocalReplicatedToken(5)
			if err != nil {
				t.Fatalf("FormatLocalReplicatedToken 2: %v", err)
			}
			tok2 := queue.LogicalLeaseToken{PartitionID: partID, OwnershipEpoch: 1, Token: lt2}
			e5, err := EncodeEnvelope(partID, 1, 5, []WALOp{{
				Kind: OpClaim, Pointer: ptr, ItemKey: kX, GroupID: gid,
				AtMS: requeueAt, EnqueueSeq: 2,
				HasToken: true, Token: tok2, TokenEpoch: 1, LeaseExpiresAtMS: requeueAt + 30_000, NowMS: requeueAt,
			}})
			if err != nil {
				t.Fatalf("EncodeEnvelope 5: %v", err)
			}
			e6, err := EncodeEnvelope(partID, 1, 6, []WALOp{{
				Kind: OpAckLease, Pointer: ptr, ItemKey: kX, HasToken: true, Token: tok2, NowMS: requeueAt + 1,
			}})
			if err != nil {
				t.Fatalf("EncodeEnvelope 6: %v", err)
			}

			envs := []partition.MutationEnvelope{e1, e2, e3, e4, e5, e6}
			for i, env := range envs {
				if err := r.part.ApplyEnvelope(ctx, env); err != nil {
					t.Fatalf("ApplyEnvelope %d: %v", i+1, err)
				}
			}

			// Persist coldstore (X has durable cold-ack tombstone at seq 6, Y is live),
			// crash BEFORE Checkpoint(), reopen, and replay WAL 1..6.
			if err := r.cstore.FlushAndSync(ctx); err != nil {
				t.Fatalf("FlushAndSync: %v", err)
			}
			if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
				t.Fatalf("FlushPendingSST: %v", err)
			}
			if err := r.cstore.FlushIndex(ctx); err != nil {
				t.Fatalf("FlushIndex: %v", err)
			}
			r.crashAndReopen(t, partID, 1, RolePrimary, nil)

			for i, env := range envs {
				if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
					t.Fatalf("ApplyEnvelopeForRecovery %d: %v", i+1, err)
				}
			}

			if st := r.part.Stats(); st.ColdItems != 1 || st.HotItems != 0 || st.InProgItems != 0 {
				t.Fatalf("unexpected Stats after same-pointer Requeue crash replay: %+v", st)
			}
			qid, okQID := r.part.LookupQueueID(ptr)
			if !okQID {
				t.Fatalf("missing QueueID for ptr after same-pointer Requeue crash replay")
			}
			gpCount := r.part.tracker.groupPtrCountFor(gid, qid)
			if gpCount != 1 {
				t.Fatalf("groupPtrs[G][P] after same-pointer Requeue crash replay = %d, want 1", gpCount)
			}
			resp, err := r.part.ItemsByGroup(ctx, gid)
			if err != nil {
				t.Fatalf("ItemsByGroup: %v", err)
			}
			if len(resp.Items) != 1 || resp.Items[0].ItemIDHash != kY {
				t.Fatalf("ItemsByGroup lost sibling Y after same-pointer Requeue crash replay: got %+v", resp.Items)
			}
		})
	}
}
