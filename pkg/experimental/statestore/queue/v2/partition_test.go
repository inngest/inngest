package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type recordingSink struct {
	mu       sync.Mutex
	ready    []queue.PointerKey
	empty    []queue.PointerKey
	parked   []queue.PointerKey
	unparked []queue.PointerKey
}

func (s *recordingSink) OnPointerReady(ptr queue.PointerKey, _ int64, _ int64) {
	s.mu.Lock()
	s.ready = append(s.ready, ptr)
	s.mu.Unlock()
}

func (s *recordingSink) OnPointerEmpty(ptr queue.PointerKey) {
	s.mu.Lock()
	s.empty = append(s.empty, ptr)
	s.mu.Unlock()
}

func (s *recordingSink) OnPointerParked(ptr queue.PointerKey, _ int64) {
	s.mu.Lock()
	s.parked = append(s.parked, ptr)
	s.mu.Unlock()
}

func (s *recordingSink) OnPointerUnparked(ptr queue.PointerKey, _ int64, _ int64) {
	s.mu.Lock()
	s.unparked = append(s.unparked, ptr)
	s.mu.Unlock()
}

// followerIdxSpy independently counts 0x7B (exact item) and 0x79 (order) reads
// on IndexBackend during Follower replay.
type followerIdxSpy struct {
	inner            coldstore.IndexBackend
	trackFollower    atomic.Bool
	inApply          atomic.Int32
	exactProbes      atomic.Uint64 // 0x7B outside Apply (must be 0 on ALL follower ops)
	leaseOrderProbes atomic.Uint64 // 0x79 during lease ops (Claim/Confirm/Extend/Requeue/Scavenge)
	trackLeaseOp     atomic.Bool
}

func (s *followerIdxSpy) Get(k []byte) ([]byte, bool, error) {
	if s.trackFollower.Load() && len(k) > 0 {
		if k[0] == coldstore.FamilyExactItem && s.inApply.Load() == 0 {
			s.exactProbes.Add(1)
		}
		if s.trackLeaseOp.Load() && (k[0] == coldstore.FamilyExactItem || k[0] == coldstore.FamilyOrder) {
			s.leaseOrderProbes.Add(1)
		}
	}
	return s.inner.Get(k)
}

func (s *followerIdxSpy) NewIter(lo, hi []byte) (coldstore.IndexIter, error) {
	if s.trackFollower.Load() && len(lo) > 0 {
		// Point/prefix probes on FamilyExactItem (len > 1) come from
		// LookupByItemKey / ResolveExactItem; full-family [0x7B, 0x7C) scans
		// (len == 1) are internal SST-ingest builders in coldstore.
		if lo[0] == coldstore.FamilyExactItem && len(lo) > 1 && s.inApply.Load() == 0 {
			s.exactProbes.Add(1)
		}
		if s.trackLeaseOp.Load() && (lo[0] == coldstore.FamilyExactItem || lo[0] == coldstore.FamilyOrder) {
			s.leaseOrderProbes.Add(1)
		}
	}
	return s.inner.NewIter(lo, hi)
}

func (s *followerIdxSpy) Apply(fn func(w coldstore.IndexWriter) error, lsn uint64) error {
	s.inApply.Add(1)
	defer s.inApply.Add(-1)
	return s.inner.Apply(fn, lsn)
}

func (s *followerIdxSpy) Flush(ctx context.Context) error { return s.inner.Flush(ctx) }
func (s *followerIdxSpy) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	s.inApply.Add(1)
	defer s.inApply.Add(-1)
	return s.inner.IngestSortedSST(ctx, it, opts)
}

// followerFSSpy independently counts Pread calls on coldlog segments during Follower replay.
type followerFSSpy struct {
	inner         sys.FileStore
	trackFollower atomic.Bool
	segPreads     atomic.Uint64
}

type followerFileSpy struct {
	inner  sys.File
	name   string
	parent *followerFSSpy
}

func (f *followerFileSpy) Pread(p []byte, off int64) (int, error) {
	if f.parent.trackFollower.Load() && strings.HasPrefix(f.name, "seg-") && strings.HasSuffix(f.name, ".dat") {
		f.parent.segPreads.Add(1)
	}
	return f.inner.Pread(p, off)
}

func (f *followerFileSpy) Pwrite(p []byte, off int64) (int, error) { return f.inner.Pwrite(p, off) }
func (f *followerFileSpy) Fdatasync() error                        { return f.inner.Fdatasync() }
func (f *followerFileSpy) Truncate(size int64) error               { return f.inner.Truncate(size) }
func (f *followerFileSpy) Size() (int64, error)                    { return f.inner.Size() }
func (f *followerFileSpy) Close() error                            { return f.inner.Close() }

func (fs *followerFSSpy) Open(name string) (sys.File, error) {
	f, err := fs.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &followerFileSpy{inner: f, name: name, parent: fs}, nil
}

func (fs *followerFSSpy) Remove(name string) error { return fs.inner.Remove(name) }
func (fs *followerFSSpy) Rename(oldName, newName string) error {
	return fs.inner.Rename(oldName, newName)
}
func (fs *followerFSSpy) List() ([]string, error) { return fs.inner.List() }
func (fs *followerFSSpy) SyncDir() error          { return fs.inner.SyncDir() }

type testReplica struct {
	fs       *sim.SimFS
	fsSpy    *followerFSSpy
	clk      *sim.SimClock
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	clog     *coldlog.Store
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	idx      coldstore.IndexBackend
	idxSpy   *followerIdxSpy
	cstore   *coldstore.Store
	sink     *recordingSink
	part     *Partition
}

func newTestReplica(
	t *testing.T,
	seed int64,
	clk *sim.SimClock,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	role Role,
	cfgFn func(*Config),
) *testReplica {
	t.Helper()
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(uint64(seed)))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	fsSpy := &followerFSSpy{inner: fs}
	if clk == nil {
		clk = sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	}
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fsSpy,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           rp,
		PartitionID:        uint32(partID),
		Epoch:              uint64(epoch),
		SegmentTargetBytes: 256 << 10,
		FlushThreshold:     64 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog.Open: %v", err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("OpenMemPool: %v", err)
	}
	mh, err := mp.CreatePartition(ctx, 1, partID, uint64(epoch))
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if err := mp.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("FlushContext after CreatePartition: %v", err)
	}
	idxSpy := &followerIdxSpy{inner: coldstore.NewMemBackend(mh)}
	cstore, err := coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          clog,
		Index:            idxSpy,
		Clock:            clk,
		DirectColdLeadMS: DefaultDirectColdLeadMS,
	})
	if err != nil {
		t.Fatalf("coldstore.Open: %v", err)
	}
	sink := &recordingSink{}
	cfg := Config{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		Role:           role,
		ColdStore:      cstore,
		Index:          idxSpy,
		FS:             fsSpy,
		Clock:          clk,
		ReadySink:      sink,
	}
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	p, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Partition.Open: %v", err)
	}
	r := &testReplica{
		fs:       fs,
		fsSpy:    fsSpy,
		clk:      clk,
		ioPool:   ioPool,
		readPool: rp,
		clog:     clog,
		memPool:  mp,
		memPart:  mh,
		idx:      idxSpy,
		idxSpy:   idxSpy,
		cstore:   cstore,
		sink:     sink,
		part:     p,
	}
	t.Cleanup(func() { r.close() })
	return r
}

func (r *testReplica) close() {
	if r.part != nil {
		_ = r.part.Close()
		r.part = nil
	}
	if r.cstore != nil {
		_ = r.cstore.Close()
		r.cstore = nil
	}
	if r.clog != nil {
		_ = r.clog.Close()
		r.clog = nil
	}
	if r.memPart != nil {
		_ = r.memPart.Close()
		r.memPart = nil
	}
	if r.memPool != nil {
		_ = r.memPool.Close()
		r.memPool = nil
	}
	if r.ioPool != nil {
		r.ioPool.Close()
		r.ioPool = nil
	}
	if r.readPool != nil {
		r.readPool.Close()
		r.readPool = nil
	}
}

func (r *testReplica) crashAndReopen(t *testing.T, partID partition.PartitionID, epoch partition.OwnershipEpoch, role Role, cfgFn func(*Config)) {
	t.Helper()
	ctx := context.Background()

	// Close current handles without flushing un-synced state.
	_ = r.part.Close()
	_ = r.cstore.Close()
	_ = r.clog.Close()
	_ = r.memPart.Close()

	// Simulate sudden power loss on both SimFS and MemPool.
	r.fs.Crash(sim.PowerLossDropAll)
	if err := r.memPool.DBForGroup(1).Crash(); err != nil {
		t.Fatalf("MemDB.Crash: %v", err)
	}

	clog, err := coldlog.Open(coldlog.Config{
		FS:                 r.fs,
		Clock:              r.clk,
		IOPool:             r.ioPool,
		ReadPool:           r.readPool,
		PartitionID:        uint32(partID),
		Epoch:              uint64(epoch),
		SegmentTargetBytes: 256 << 10,
		FlushThreshold:     64 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog reopen: %v", err)
	}
	mh, err := r.memPool.OpenPartition(1, partID)
	if err != nil {
		t.Fatalf("OpenPartition after crash: %v", err)
	}
	idx := coldstore.NewMemBackend(mh)
	cstore, err := coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          clog,
		Index:            idx,
		Clock:            r.clk,
		DirectColdLeadMS: DefaultDirectColdLeadMS,
	})
	if err != nil {
		t.Fatalf("coldstore reopen: %v", err)
	}
	cfg := Config{
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		Role:           role,
		ColdStore:      cstore,
		Index:          idx,
		FS:             r.fs,
		Clock:          r.clk,
		ReadySink:      r.sink,
	}
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	p, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Partition reopen: %v", err)
	}
	r.clog = clog
	r.memPart = mh
	r.idx = idx
	r.cstore = cstore
	r.part = p
}

func makePtr(l1ID, l4ID uint64, keyHash uint64) queue.PointerKey {
	var p queue.PointerKey
	binary.BigEndian.PutUint64(p.Scope.L1[0:8], l1ID)
	binary.BigEndian.PutUint64(p.Scope.L4[0:8], l4ID)
	p.BucketVer = 1
	p.BucketID = 1
	p.KeyHash = keyHash
	return p
}

func makeGroupID(tsMS int64, seq uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.BigEndian.PutUint64(g[8:16], seq)
	return g
}

// Test 1: RF3 Primary + 2 Followers Parity & Zero Follower Hydration.
func TestPartitionRF3ParityAndZeroFollowerHydration(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	const partID = partition.PartitionID(7)
	const epoch = partition.OwnershipEpoch(1)

	f1 := newTestReplica(t, 102, clk, partID, epoch, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 4
	})
	f2 := newTestReplica(t, 103, clk, partID, epoch, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 4
	})

	var replicatedWAL []wal.Record
	primary := newTestReplica(t, 101, clk, partID, epoch, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 4
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			// Verify RecPartitionBatch WAL wire round-trip on every replicated op.
			rec, err := EncodeWALRecord(1, 1, env)
			if err != nil {
				return err
			}
			rec.LSN = uint64(env.FirstSeq)
			decoded, err := wal.DecodePartitionBatchRecord(rec, false)
			if err != nil {
				return err
			}
			replicatedWAL = append(replicatedWAL, rec)
			isLeaseOnly := false
			if ops, derr := DecodeEnvelopeOps(decoded); derr == nil && len(ops) > 0 {
				isLeaseOnly = true
				for _, op := range ops {
					switch op.Kind {
					case OpClaim, OpConfirmLease, OpExtendLease:
					default:
						isLeaseOnly = false
					}
				}
			}
			for _, flw := range []*testReplica{f1, f2} {
				flw.fsSpy.trackFollower.Store(true)
				flw.idxSpy.trackFollower.Store(true)
				flw.idxSpy.trackLeaseOp.Store(isLeaseOnly)
				aerr := flw.part.ApplyEnvelope(ctx, decoded)
				flw.idxSpy.trackLeaseOp.Store(false)
				flw.idxSpy.trackFollower.Store(false)
				flw.fsSpy.trackFollower.Store(false)
				if aerr != nil {
					return aerr
				}
			}
			return nil
		}
	})

	now := clk.NowMS()
	pHot := makePtr(1, 10, 100)
	pCold := makePtr(1, 10, 200)
	gMain := makeGroupID(now, 1)
	gCancel := makeGroupID(now+1000, 2)
	gBulk := makeGroupID(now+5000, 3)

	// 1. Hot Enqueue + EnqueueBatch (including spill past HotHeadMaxItems=4).
	rHot1, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pHot,
		ItemID:  []byte("hot-1"),
		GroupID: gMain,
		AtMS:    now,
		Payload: []byte("payload-hot-1"),
	})
	if err != nil || rHot1.DirectCold {
		t.Fatalf("Enqueue hot-1: resp=%+v err=%v", rHot1, err)
	}

	batchReqs := make([]queue.EnqueueReq, 5)
	for i := range batchReqs {
		batchReqs[i] = queue.EnqueueReq{
			Pointer: pHot,
			ItemID:  []byte(fmt.Sprintf("hot-batch-%d", i)),
			GroupID: gMain,
			AtMS:    now + int64((i+1)*10),
			Payload: []byte(fmt.Sprintf("payload-batch-%d", i)),
		}
	}
	bResps, err := primary.part.EnqueueBatch(ctx, batchReqs)
	if err != nil || len(bResps) != 5 {
		t.Fatalf("EnqueueBatch: len=%d err=%v", len(bResps), err)
	}

	// 2. Direct-to-cold far-future enqueues (> DirectColdLeadMS=60s).
	coldPayload1 := bytes.Repeat([]byte("COLD-A-"), 64)
	coldPayload2 := bytes.Repeat([]byte("COLD-B-"), 64)
	rCold1, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pCold,
		ItemID:  []byte("cold-1"),
		GroupID: gMain,
		AtMS:    now + 120_000,
		Payload: coldPayload1,
	})
	if err != nil || !rCold1.DirectCold {
		t.Fatalf("Enqueue cold-1: resp=%+v err=%v", rCold1, err)
	}
	rCold2, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pCold,
		ItemID:  []byte("cold-2"),
		GroupID: gMain,
		AtMS:    now + 121_000,
		Payload: coldPayload2,
	})
	if err != nil || !rCold2.DirectCold {
		t.Fatalf("Enqueue cold-2: resp=%+v err=%v", rCold2, err)
	}

	// Enqueue items for CancelItem, CancelGroup, and BulkCancel.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pHot, ItemID: []byte("cancel-me"), GroupID: gMain, AtMS: now + 500, Payload: []byte("bye"),
	}); err != nil {
		t.Fatalf("Enqueue cancel-me: %v", err)
	}
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pCold, ItemID: []byte("cancel-grp-cold"), GroupID: gCancel, AtMS: now + 130_000, Payload: []byte("grp"),
	}); err != nil {
		t.Fatalf("Enqueue cancel-grp-cold: %v", err)
	}
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pHot, ItemID: []byte("bulk-cancel-hot"), GroupID: gBulk, AtMS: now + 600, Payload: []byte("blk"),
	}); err != nil {
		t.Fatalf("Enqueue bulk-cancel-hot: %v", err)
	}

	// 3. ParkBucket & WakeGroup.
	if err := primary.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: pHot, TTLMS: 30_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	parkedClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: pHot, MaxItems: 2})
	if err != nil || !parkedClaim.Parked || len(parkedClaim.Items) != 0 {
		t.Fatalf("expected parked claim to return Parked=true, got %+v err=%v", parkedClaim, err)
	}
	if err := primary.part.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: pHot.Scope.L4}); err != nil {
		t.Fatalf("WakeGroup: %v", err)
	}

	// 4. Provisional ClaimBatch -> ConfirmLease -> ExtendLease -> Requeue -> Claim -> CommitLease.
	provClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     pHot,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2000,
		ClientID:    "worker-1",
	})
	if err != nil || len(provClaim.Items) != 1 || !provClaim.Items[0].Provisional {
		t.Fatalf("provisional ClaimBatch: %+v err=%v", provClaim, err)
	}
	confResp, err := primary.part.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey:    provClaim.Items[0].ItemKey,
		Token:      provClaim.Items[0].Token,
		LeaseTTLMS: 10_000,
		ClientID:   "worker-1",
	})
	if err != nil || !confResp.Token.IsValid() {
		t.Fatalf("ConfirmLease: %+v err=%v", confResp, err)
	}
	// Reusing old volatile token after confirm must fail with ErrInvalidLease.
	if err := primary.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey: provClaim.Items[0].ItemKey, Token: provClaim.Items[0].Token, NewLeaseTTLMS: 5000,
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease on stale volatile token, got %v", err)
	}
	if err := primary.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey: provClaim.Items[0].ItemKey, Token: confResp.Token, NewLeaseTTLMS: 15_000,
	}); err != nil {
		t.Fatalf("ExtendLease: %v", err)
	}
	if err := primary.part.Requeue(ctx, RequeueReq{
		ItemKey: provClaim.Items[0].ItemKey, Token: confResp.Token, NewAtMS: now + 5,
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}

	// Claim confirmed + CommitLease (atomic ack + follow-up).
	clk.Advance(100 * time.Millisecond)
	confClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:  pHot,
		MaxItems: 2,
		ClientID: "worker-2",
	})
	if err != nil || len(confClaim.Items) != 2 {
		t.Fatalf("confirmed ClaimBatch: len=%d err=%v", len(confClaim.Items), err)
	}
	commitResps, err := primary.part.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{ItemKey: confClaim.Items[0].ItemKey, Token: confClaim.Items[0].Token},
		Next: []queue.EnqueueReq{{
			Pointer: pHot,
			ItemID:  []byte("followup-1"),
			GroupID: gMain,
			AtMS:    now + 700,
			Payload: []byte("followup-payload"),
		}},
	})
	if err != nil || len(commitResps) != 1 {
		t.Fatalf("CommitLease: resps=%+v err=%v", commitResps, err)
	}
	if err := primary.part.AckLease(ctx, AckLeaseReq{
		ItemKey: confClaim.Items[1].ItemKey, Token: confClaim.Items[1].Token,
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}

	// 5. CancelItem, CancelGroup, BulkCancel.
	if err := primary.part.CancelItem(ctx, queue.CancelItemReq{
		Pointer: pHot, ItemIDHash: queue.HashItemID([]byte("cancel-me")),
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if err := primary.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gCancel}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	if err := primary.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: pHot.Scope.L4, StartMS: now + 4000, EndMS: now + 6000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	// 6. Advance clock so direct-to-cold items become due; claim both cold items on Primary!
	clk.Advance(130 * time.Second)
	coldClaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    pCold,
		MaxItems:   10,
		LeaseTTLMS: 20_000,
		ClientID:   "cold-worker",
	})
	if err != nil {
		t.Fatalf("ClaimBatch cold: %v", err)
	}
	if len(coldClaim.Items) != 2 {
		t.Fatalf("expected 2 due cold items (cancel-grp-cold excluded), got %d", len(coldClaim.Items))
	}
	if !bytes.Equal(coldClaim.Items[0].Payload, coldPayload1) || !bytes.Equal(coldClaim.Items[1].Payload, coldPayload2) {
		t.Fatalf("cold payload mismatch")
	}

	// Extend one cold lease and scavenge the other after expiry.
	if err := primary.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token, NewLeaseTTLMS: 60_000,
	}); err != nil {
		t.Fatalf("ExtendLease cold-1: %v", err)
	}
	clk.Advance(25 * time.Second)
	scavResp, err := primary.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10, RequeueDelayMS: 0})
	if err != nil || scavResp.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge cold-2: resp=%+v err=%v", scavResp, err)
	}

	// Re-claim cold-2 so BOTH cold-1 and cold-2 are actively leased mid-failover.
	coldReclaim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    pCold,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "cold-worker-2",
	})
	if err != nil || len(coldReclaim.Items) != 1 || !bytes.Equal(coldReclaim.Items[0].Payload, coldPayload2) {
		t.Fatalf("reclaim cold-2: %+v err=%v", coldReclaim, err)
	}

	// 6b. SetScopePriority (L4 + Pointer), PauseScope, and UnpauseScope across RF3!
	if err := primary.part.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelL4, ScopeID: pHot.Scope.L4, Priority: 50, Version: 1, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority L4: %v", err)
	}
	if err := primary.part.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level: queue.ScopeLevelPointer, Pointer: pHot, Priority: 90, Version: 2, Explicit: true,
	}); err != nil {
		t.Fatalf("SetScopePriority Pointer: %v", err)
	}
	if err := primary.part.PauseScope(ctx, queue.PauseScopeReq{
		Level: queue.ScopeLevelL4, ScopeID: pHot.Scope.L4, Version: 1,
	}); err != nil {
		t.Fatalf("PauseScope: %v", err)
	}
	if !primary.part.IsScopePaused(queue.ScopeLevelL4, pHot.Scope.L4) || !f1.part.IsScopePaused(queue.ScopeLevelL4, pHot.Scope.L4) || !f2.part.IsScopePaused(queue.ScopeLevelL4, pHot.Scope.L4) {
		t.Fatalf("PauseScope did not replicate across RF3")
	}
	if err := primary.part.UnpauseScope(ctx, queue.PauseScopeReq{
		Level: queue.ScopeLevelL4, ScopeID: pHot.Scope.L4, Version: 2,
	}); err != nil {
		t.Fatalf("UnpauseScope: %v", err)
	}
	if primary.part.IsScopePaused(queue.ScopeLevelL4, pHot.Scope.L4) || f1.part.IsScopePaused(queue.ScopeLevelL4, pHot.Scope.L4) || f2.part.IsScopePaused(queue.ScopeLevelL4, pHot.Scope.L4) {
		t.Fatalf("UnpauseScope did not replicate across RF3")
	}
	if primary.part.ResolvePriority(pHot) != 90 || f1.part.ResolvePriority(pHot) != 90 || f2.part.ResolvePriority(pHot) != 90 {
		t.Fatalf("pointer priority parity mismatch: p=%d f1=%d f2=%d",
			primary.part.ResolvePriority(pHot), f1.part.ResolvePriority(pHot), f2.part.ResolvePriority(pHot))
	}

	// Claim one volatile provisional item on Primary right before failover to
	// verify provisional tokens are fenced on failover and item remains claimable!
	preFailoverProv, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: pHot, MaxItems: 1, Provisional: true, LeaseTTLMS: 10_000, ClientID: "old-prov",
	})
	if err != nil || len(preFailoverProv.Items) != 1 {
		t.Fatalf("pre-failover provisional claim: %+v err=%v", preFailoverProv, err)
	}

	// Verify ZERO follower cold payload reads & ZERO follower exact-index probes
	// (both Partition counters AND independent FS/IndexBackend spies) + FULL stats & Arena parity!
	pStats := primary.part.Stats()
	pArenaLive := primary.part.Arena().Stats().LiveBytes
	for idx, f := range []*testReplica{f1, f2} {
		if got := f.part.FollowerColdPayloadReads(); got != 0 {
			t.Fatalf("follower %d FollowerColdPayloadReads=%d, want 0", idx+1, got)
		}
		if got := f.part.FollowerExactIndexProbes(); got != 0 {
			t.Fatalf("follower %d FollowerExactIndexProbes=%d, want 0", idx+1, got)
		}
		if got := f.fsSpy.segPreads.Load(); got != 0 {
			t.Fatalf("follower %d independent FS coldlog Preads=%d, want 0", idx+1, got)
		}
		if got := f.idxSpy.exactProbes.Load(); got != 0 {
			t.Fatalf("follower %d independent IndexBackend 0x7B exact probes=%d, want 0", idx+1, got)
		}
		if got := f.idxSpy.leaseOrderProbes.Load(); got != 0 {
			t.Fatalf("follower %d independent IndexBackend lease-op 0x7B/0x79 probes=%d, want 0", idx+1, got)
		}
		fStats := f.part.Stats()
		if fStats.AppliedSeq != pStats.AppliedSeq ||
			fStats.NextQueueID != pStats.NextQueueID ||
			fStats.HotItems != pStats.HotItems ||
			fStats.ColdItems != pStats.ColdItems ||
			fStats.InProgItems != pStats.InProgItems ||
			fStats.LivePointers != pStats.LivePointers {
			t.Fatalf("follower %d full stats parity mismatch:\n  primary =%+v\n  follower=%+v", idx+1, pStats, fStats)
		}
		if fLive := f.part.Arena().Stats().LiveBytes; fLive != pArenaLive {
			t.Fatalf("follower %d Arena LiveBytes=%d != primary %d", idx+1, fLive, pArenaLive)
		}
	}

	// 7. Failover: demote old primary, promote Follower 1 to Primary mid-lease!
	primary.part.SetRole(RoleFollower)
	f1.part.SetRole(RolePrimary)

	// Demoted primary must reject all primary mutating RPCs with ErrNotPrimary.
	if _, err := primary.part.Enqueue(ctx, queue.EnqueueReq{Pointer: pHot, ItemID: []byte("demoted-enq"), AtMS: now, Payload: []byte("x")}); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("demoted primary Enqueue: expected ErrNotPrimary, got %v", err)
	}
	if _, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: pHot, MaxItems: 1}); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("demoted primary ClaimBatch: expected ErrNotPrimary, got %v", err)
	}
	if err := primary.part.AckLease(ctx, AckLeaseReq{ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token}); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("demoted primary AckLease: expected ErrNotPrimary, got %v", err)
	}
	if err := primary.part.ExtendLease(ctx, ExtendLeaseReq{ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token, NewLeaseTTLMS: 1000}); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("demoted primary ExtendLease: expected ErrNotPrimary, got %v", err)
	}
	if err := primary.part.Requeue(ctx, RequeueReq{ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token, NewAtMS: now}); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("demoted primary Requeue: expected ErrNotPrimary, got %v", err)
	}
	if _, err := primary.part.ConfirmLease(ctx, ConfirmLeaseReq{ItemKey: preFailoverProv.Items[0].ItemKey, Token: preFailoverProv.Items[0].Token}); !errors.Is(err, ErrNotPrimary) {
		t.Fatalf("demoted primary ConfirmLease: expected ErrNotPrimary, got %v", err)
	}
	// Old provisional token from former primary must fail with ErrInvalidLease on promoted Follower 1!
	if _, err := f1.part.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey: preFailoverProv.Items[0].ItemKey, Token: preFailoverProv.Items[0].Token,
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease on old primary provisional token after failover, got %v", err)
	}

	// Self-check FS spy: flush f1's active coldlog segment to disk so a real
	// cold payload read executes file.Pread on seg-*.dat and MUST increment
	// segPreads > 0 so filename drift can never silently disarm the spy.
	if err := f1.cstore.FlushAndSync(ctx); err != nil {
		t.Fatalf("f1 FlushAndSync before spy self-check: %v", err)
	}
	f1.fsSpy.trackFollower.Store(true)
	gotP1, err := f1.part.ReadLeasedPayload(ctx, coldClaim.Items[0].ItemKey)
	f1.fsSpy.trackFollower.Store(false)
	if err != nil || !bytes.Equal(gotP1, coldPayload1) {
		t.Fatalf("post-failover lazy resolve cold-1: len=%d err=%v", len(gotP1), err)
	}
	if f1.fsSpy.segPreads.Load() == 0 {
		t.Fatalf("FS coldlog spy self-check failed: expected segPreads > 0 on real cold read")
	}
	gotP2, err := f1.part.ReadLeasedPayload(ctx, coldReclaim.Items[0].ItemKey)
	if err != nil || !bytes.Equal(gotP2, coldPayload2) {
		t.Fatalf("post-failover lazy resolve cold-2: len=%d err=%v", len(gotP2), err)
	}

	// Extend, Requeue, and Ack on promoted Follower 1 must succeed!
	if err := f1.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token, NewLeaseTTLMS: 30_000,
	}); err != nil {
		t.Fatalf("post-failover ExtendLease: %v", err)
	}
	if err := f1.part.Requeue(ctx, RequeueReq{
		ItemKey: coldReclaim.Items[0].ItemKey, Token: coldReclaim.Items[0].Token, NewAtMS: clk.NowMS(),
	}); err != nil {
		t.Fatalf("post-failover Requeue: %v", err)
	}
	if err := f1.part.AckLease(ctx, AckLeaseReq{
		ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token,
	}); err != nil {
		t.Fatalf("post-failover AckLease: %v", err)
	}
	// Stale token after Ack fails with ErrInvalidLease.
	if err := f1.part.AckLease(ctx, AckLeaseReq{
		ItemKey: coldClaim.Items[0].ItemKey, Token: coldClaim.Items[0].Token,
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("expected ErrInvalidLease on already-acked token, got %v", err)
	}

	// Drain promoted Follower 1 completely and verify CancelItem, CancelGroup,
	// and BulkCancel items are permanently absent while pre-failover provisional
	// item is cleanly delivered!
	clk.Advance(30 * time.Second)
	seenOnF1 := make(map[string]bool)
	for _, ptr := range []queue.PointerKey{pHot, pCold} {
		for {
			dr, err := f1.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 16})
			if err != nil {
				t.Fatalf("drain f1: %v", err)
			}
			if len(dr.Items) == 0 {
				break
			}
			for _, it := range dr.Items {
				seenOnF1[string(it.ItemID)] = true
				if err := f1.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token}); err != nil {
					t.Fatalf("drain f1 ack %q: %v", string(it.ItemID), err)
				}
			}
		}
	}
	for _, forbidden := range []string{"cancel-me", "cancel-grp-cold", "bulk-cancel-hot"} {
		if seenOnF1[forbidden] {
			t.Fatalf("canceled item %q resurrected on promoted follower f1", forbidden)
		}
	}
	if !seenOnF1[string(preFailoverProv.Items[0].ItemID)] {
		t.Fatalf("expected pre-failover provisional item %q to be delivered on f1", string(preFailoverProv.Items[0].ItemID))
	}
	if !seenOnF1["cold-2"] || !seenOnF1["followup-1"] {
		t.Fatalf("expected requeued cold-2 and followup-1 on f1, got %v", seenOnF1)
	}

	// Advance epoch and verify stale epoch / wrong partition envelopes fail closed.
	if err := f1.part.SetOwnershipEpoch(2); err != nil {
		t.Fatalf("SetOwnershipEpoch(2): %v", err)
	}
	staleEnv, err := EncodeEnvelope(partID, 1, f1.part.AppliedSeq()+1, []WALOp{{Kind: OpCancelGroup, GroupID: gMain}})
	if err != nil {
		t.Fatalf("EncodeEnvelope stale: %v", err)
	}
	if err := f1.part.ApplyEnvelope(ctx, staleEnv); !errors.Is(err, ErrEpochStale) {
		t.Fatalf("expected ErrEpochStale, got %v", err)
	}
	wrongPartEnv, err := EncodeEnvelope(partID+99, 2, f1.part.AppliedSeq()+1, []WALOp{{Kind: OpCancelGroup, GroupID: gMain}})
	if err != nil {
		t.Fatalf("EncodeEnvelope wrongPart: %v", err)
	}
	if err := f1.part.ApplyEnvelope(ctx, wrongPartEnv); !errors.Is(err, partition.ErrWrongPartition) {
		t.Fatalf("expected ErrWrongPartition, got %v", err)
	}

	if len(primary.sink.ready) == 0 || len(primary.sink.parked) == 0 || len(primary.sink.unparked) == 0 {
		t.Fatalf("expected ReadySink callbacks: ready=%d parked=%d unparked=%d",
			len(primary.sink.ready), len(primary.sink.parked), len(primary.sink.unparked))
	}
	if len(replicatedWAL) == 0 {
		t.Fatalf("expected non-empty replicated WAL records")
	}
}

// Test 2: Zero Hot Arena Bytes for Cold Delivery + Whale vs Quiet Tenant Isolation.
func TestPartitionZeroColdArenaAndWhaleIsolation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))

	// Part A: Zero hot Arena bytes for direct-to-cold ingest, promotion, and delivery.
	rCold := newTestReplica(t, 201, clk, 11, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 60_000
	})
	now := clk.NowMS()
	pCold := makePtr(1, 1, 1)
	const coldCount = 20
	for i := 0; i < coldCount; i++ {
		resp, err := rCold.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pCold,
			ItemID:  []byte(fmt.Sprintf("far-cold-%02d", i)),
			AtMS:    now + 120_000 + int64(i*100),
			Payload: bytes.Repeat([]byte{byte(i + 1)}, 1024),
		})
		if err != nil || !resp.DirectCold {
			t.Fatalf("direct-to-cold enqueue %d failed: resp=%+v err=%v", i, resp, err)
		}
	}

	aStats := rCold.part.Arena().Stats()
	if aStats.LiveBytes != 0 || aStats.AllocatedBytes != 0 {
		t.Fatalf("expected 0 Arena bytes after direct-to-cold ingest, got live=%d alloc=%d", aStats.LiveBytes, aStats.AllocatedBytes)
	}

	// Advance clock to due time and claim all cold items (provisional + confirmed).
	clk.Advance(180 * time.Second)
	prov, err := rCold.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: pCold, MaxItems: 5, Provisional: true, LeaseTTLMS: 5000,
	})
	if err != nil || len(prov.Items) != 5 {
		t.Fatalf("provisional cold ClaimBatch: len=%d err=%v", len(prov.Items), err)
	}
	for _, it := range prov.Items {
		if _, err := rCold.part.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemKey: it.ItemKey, Token: it.Token, LeaseTTLMS: 10_000,
		}); err != nil {
			t.Fatalf("ConfirmLease cold: %v", err)
		}
	}
	conf, err := rCold.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer: pCold, MaxItems: 15, Provisional: false, LeaseTTLMS: 10_000,
	})
	if err != nil || len(conf.Items) != 15 {
		t.Fatalf("confirmed cold ClaimBatch: len=%d err=%v", len(conf.Items), err)
	}
	for _, it := range conf.Items {
		got, err := rCold.part.ReadLeasedPayload(ctx, it.ItemKey)
		if err != nil || !bytes.Equal(got, it.Payload) {
			t.Fatalf("ReadLeasedPayload mismatch: err=%v", err)
		}
	}

	// Exercise cold in-place Requeue (Attempt unchanged, same AtMS/Pointer) + AckLease,
	// proving 0 hot Arena bytes are ever allocated across the full cold lifecycle.
	sameAttempt := uint32(0)
	if err := rCold.part.Requeue(ctx, RequeueReq{
		ItemKey: conf.Items[0].ItemKey, Token: conf.Items[0].Token,
		NewAtMS: conf.Items[0].AtMS, Attempt: &sameAttempt,
	}); err != nil {
		t.Fatalf("cold in-place Requeue: %v", err)
	}
	for _, it := range conf.Items[1:] {
		if err := rCold.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token}); err != nil {
			t.Fatalf("cold AckLease: %v", err)
		}
	}

	aStats = rCold.part.Arena().Stats()
	if aStats.LiveBytes != 0 || aStats.AllocatedBytes != 0 {
		t.Fatalf("expected 0 Arena bytes after full cold delivery + requeue + ack, got live=%d alloc=%d", aStats.LiveBytes, aStats.AllocatedBytes)
	}

	// Part B: Whale vs Quiet Tenant isolation using ElasticArenaBudget ReservedHeadroomBytes.
	budget := NewElasticArenaBudget(ArenaBudgetConfig{
		TotalBytes:            64 << 10, // 64 KiB total
		ReservedHeadroomBytes: 16 << 10, // 16 KiB headroom strictly for quiet tenants (48 KiB general)
		TenantSoftCapBytes:    12 << 10, // quiet tenants stay <= 12 KiB
		ChunkBytes:            4 << 10,
		PerArenaFloorBytes:    4 << 10,
	})
	defer budget.Close()

	rIso := newTestReplica(t, 202, clk, 12, 1, RolePrimary, func(c *Config) {
		c.Budget = budget
		c.HotHeadMaxItems = 1024
	})
	pWhale := makePtr(999, 1, 1)
	pQuiet := makePtr(1, 2, 2)
	now2 := clk.NowMS()

	// Whale bursts 60 items x 2 KiB (> 48 KiB general pool): general fills up,
	// excess whale items overflow cleanly to coldstore (0 errors).
	whaleCold := 0
	for i := 0; i < 60; i++ {
		resp, err := rIso.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pWhale,
			ItemID:  []byte(fmt.Sprintf("whale-%03d", i)),
			AtMS:    now2 + int64(i),
			Payload: bytes.Repeat([]byte("W"), 2000),
		})
		if err != nil {
			t.Fatalf("whale enqueue %d failed: %v", i, err)
		}
		if resp.DirectCold {
			whaleCold++
		}
	}
	if whaleCold == 0 {
		t.Fatalf("expected whale burst to spill excess items to coldstore once general pool saturated")
	}

	// Quiet tenant enqueues 8 hot items x 1 KiB (< 12 KiB soft cap): must stay
	// 100% hot in Arena out of ReservedHeadroomBytes with ZERO rejections!
	for i := 0; i < 8; i++ {
		resp, err := rIso.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: pQuiet,
			ItemID:  []byte(fmt.Sprintf("quiet-%02d", i)),
			AtMS:    now2 + int64(i),
			Payload: bytes.Repeat([]byte("Q"), 900),
		})
		if err != nil {
			t.Fatalf("quiet enqueue %d rejected: %v", i, err)
		}
		if resp.DirectCold {
			t.Fatalf("expected quiet tenant item %d to allocate hot from ReservedHeadroomBytes, but went cold", i)
		}
	}
	bStats := budget.Stats()
	if bStats.HeadroomHits == 0 {
		t.Fatalf("expected quiet tenant to draw from ReservedHeadroomBytes (HeadroomHits=%d)", bStats.HeadroomHits)
	}

	// Drain and verify all 60 whale items and all 8 quiet items are delivered intact.
	clk.Advance(time.Second)
	drainPointer := func(ptr queue.PointerKey, wantCount int, wantPrefix string, wantPay byte) {
		t.Helper()
		seen := make(map[string]bool, wantCount)
		for {
			res, err := rIso.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 16})
			if err != nil {
				t.Fatalf("drain %s: %v", wantPrefix, err)
			}
			if len(res.Items) == 0 {
				break
			}
			for _, it := range res.Items {
				id := string(it.ItemID)
				if !strings.HasPrefix(id, wantPrefix) {
					t.Fatalf("unexpected item %q on %s pointer", id, wantPrefix)
				}
				if len(it.Payload) == 0 || it.Payload[0] != wantPay {
					t.Fatalf("corrupt payload on %q", id)
				}
				seen[id] = true
				if err := rIso.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token}); err != nil {
					t.Fatalf("ack %q: %v", id, err)
				}
			}
		}
		if len(seen) != wantCount {
			t.Fatalf("%s drained %d unique items, want %d", wantPrefix, len(seen), wantCount)
		}
	}
	drainPointer(pWhale, 60, "whale-", 'W')
	drainPointer(pQuiet, 8, "quiet-", 'Q')
	if live := rIso.part.Arena().Stats().LiveBytes; live != 0 {
		t.Fatalf("expected 0 LiveBytes after draining whale+quiet, got %d", live)
	}
}

// Test 3: Paused Applier (DeferEngineApply) + Crash Recovery (SimFS.Crash + MemPool.Crash) + Epoch Bounce-Back.
func TestPartitionDeferApplyCrashAndEpochBounceBack(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	const partID = partition.PartitionID(21)

	r := newTestReplica(t, 301, clk, partID, 1, RolePrimary, func(c *Config) {
		c.DeferEngineApply = true
	})

	var walLog []partition.MutationEnvelope
	now := clk.NowMS()
	ptr := makePtr(5, 50, 500)

	// Stage 3 batches ahead of apply.
	env1, err := r.part.PrepareEnvelope([]WALOp{
		makeEnqueueWALOp(queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("d-hot-1"), AtMS: now, Payload: []byte("p1"),
		}, queue.HashItemID([]byte("d-hot-1")), now),
	})
	if err != nil {
		t.Fatalf("PrepareEnvelope 1: %v", err)
	}
	env2, err := r.part.PrepareEnvelope([]WALOp{
		makeEnqueueWALOp(queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("d-cold-1"), AtMS: now + 120_000, Payload: []byte("p2-cold"),
		}, queue.HashItemID([]byte("d-cold-1")), now),
	})
	if err != nil {
		t.Fatalf("PrepareEnvelope 2: %v", err)
	}
	env3Uncommitted, err := r.part.PrepareEnvelope([]WALOp{
		makeEnqueueWALOp(queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("d-uncommitted"), AtMS: now + 130_000, Payload: []byte("never"),
		}, queue.HashItemID([]byte("d-uncommitted")), now),
	})
	if err != nil {
		t.Fatalf("PrepareEnvelope 3: %v", err)
	}

	if err := r.part.StageEnvelope(env1); err != nil {
		t.Fatalf("StageEnvelope 1: %v", err)
	}
	if err := r.part.StageEnvelope(env2); err != nil {
		t.Fatalf("StageEnvelope 2: %v", err)
	}
	if err := r.part.StageEnvelope(env3Uncommitted); err != nil {
		t.Fatalf("StageEnvelope 3: %v", err)
	}

	// Before CommitUpTo, nothing is applied or visible.
	if r.part.AppliedSeq() != 0 || r.part.StagedSeq() != 3 {
		t.Fatalf("expected applied=0 staged=3, got applied=%d staged=%d", r.part.AppliedSeq(), r.part.StagedSeq())
	}
	if ok, _, err := r.part.ApplyNextCommitted(ctx); err != nil || ok {
		t.Fatalf("ApplyNextCommitted before commit should be no-op: ok=%v err=%v", ok, err)
	}

	// Commit only env1 and env2; truncate env3Uncommitted.
	r.part.CommitUpTo(2)
	walLog = append(walLog, env1, env2)
	r.part.TruncateUncommitted()
	if r.part.StagedSeq() != 2 || r.part.CommittedSeq() != 2 {
		t.Fatalf("after TruncateUncommitted: staged=%d committed=%d", r.part.StagedSeq(), r.part.CommittedSeq())
	}

	n, err := r.part.ApplyAllCommitted(ctx)
	if err != nil || n != 2 || r.part.AppliedSeq() != 2 {
		t.Fatalf("ApplyAllCommitted: n=%d applied=%d err=%v", n, r.part.AppliedSeq(), err)
	}

	// Crash #1: Mid-direct-cold before checkpoint (WALReclaimFloor must pin at 1).
	if floor := r.part.WALReclaimFloor(); floor != 1 {
		t.Fatalf("expected WALReclaimFloor=1 before checkpoint, got %d", floor)
	}
	r.crashAndReopen(t, partID, 1, RolePrimary, nil)
	for _, env := range walLog {
		if err := r.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("replay env %d after crash 1: %v", env.FirstSeq, err)
		}
	}
	if st := r.part.Stats(); st.HotItems != 1 || st.ColdItems != 1 {
		t.Fatalf("after crash 1 replay: want hot=1 cold=1, got %+v", st)
	}

	// Switch to synchronous mode with WAL capture, run claim + commitLease + checkpoint.
	r.crashAndReopen(t, partID, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walLog = append(walLog, env)
			return nil
		}
	})
	// Replay persisted WAL log first.
	for _, env := range walLog {
		if err := r.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("replay before checkpoint: %v", err)
		}
	}

	claim1, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
	if err != nil || len(claim1.Items) != 1 {
		t.Fatalf("claim hot-1: %+v err=%v", claim1, err)
	}

	// Crash #2: Mid-lease before checkpoint!
	r.crashAndReopen(t, partID, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walLog = append(walLog, env)
			return nil
		}
	})
	for _, env := range walLog {
		if err := r.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatalf("replay after crash 2: %v", err)
		}
	}
	if st := r.part.Stats(); st.InProgItems != 1 || st.ColdItems != 1 {
		t.Fatalf("after crash 2 replay: want inProg=1 cold=1, got %+v", st)
	}

	// CommitLease (ack d-hot-1 + enqueue d-hot-2), then Checkpoint!
	if _, err := r.part.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{ItemKey: claim1.Items[0].ItemKey, Token: claim1.Items[0].Token},
		Next: []queue.EnqueueReq{{
			Pointer: ptr, ItemID: []byte("d-hot-2"), AtMS: now + 10, Payload: []byte("p3"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease: %v", err)
	}
	ckpt, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if floor := r.part.WALReclaimFloor(); floor != 0 {
		t.Fatalf("expected WALReclaimFloor=0 immediately after Checkpoint, got %d", floor)
	}

	// Enqueue one more item post-checkpoint and crash #3!
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr, ItemID: []byte("d-post-ckpt"), AtMS: now + 20, Payload: []byte("p4"),
	}); err != nil {
		t.Fatalf("Enqueue post-ckpt: %v", err)
	}
	reclaimFloor := r.part.WALReclaimFloor()
	if reclaimFloor <= uint64(ckpt.CheckpointSeq) {
		t.Fatalf("expected reclaimFloor > checkpointSeq (%d), got %d", ckpt.CheckpointSeq, reclaimFloor)
	}

	r.crashAndReopen(t, partID, 1, RolePrimary, nil)
	if r.part.CheckpointSeq() != ckpt.CheckpointSeq || r.part.AppliedSeq() != ckpt.CheckpointSeq {
		t.Fatalf("expected checkpoint restore to seq %d, got ckpt=%d applied=%d",
			ckpt.CheckpointSeq, r.part.CheckpointSeq(), r.part.AppliedSeq())
	}

	// Replay ONLY WAL records >= reclaimFloor (proving checkpoint dropped earlier WAL need),
	// AND also replay an older record to verify idempotent skip (PartitionSeq <= appliedSeq).
	if err := r.part.ApplyEnvelope(ctx, walLog[0]); err != nil {
		t.Fatalf("idempotent skip of already-applied envelope failed: %v", err)
	}
	for _, env := range walLog {
		if uint64(env.FirstSeq) >= reclaimFloor {
			if err := r.part.ApplyEnvelope(ctx, env); err != nil {
				t.Fatalf("replay post-ckpt env %d: %v", env.FirstSeq, err)
			}
		}
	}

	// Verify exact recovered state: d-hot-1 is acked (never resurrected), d-hot-2, d-post-ckpt, d-cold-1 present.
	clk.Advance(180 * time.Second)
	drained, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 10})
	if err != nil {
		t.Fatalf("ClaimBatch recovered: %v", err)
	}
	if len(drained.Items) != 3 {
		t.Fatalf("expected exactly 3 live items after recovery, got %d", len(drained.Items))
	}
	wantIDs := []string{"d-hot-2", "d-post-ckpt", "d-cold-1"}
	for i, w := range wantIDs {
		if string(drained.Items[i].ItemID) != w {
			t.Fatalf("item[%d] = %q, want %q", i, string(drained.Items[i].ItemID), w)
		}
	}

	// Epoch bounce-back G1(epoch 1) -> G2(epoch 2) -> G1(epoch 3):
	// old epoch-1 envelopes from shared G1 WAL must fail with ErrEpochStale
	// and never corrupt epoch-3 state!
	if err := r.part.SetOwnershipEpoch(3); err != nil {
		t.Fatalf("SetOwnershipEpoch(3): %v", err)
	}
	if err := r.part.ApplyEnvelope(ctx, walLog[0]); !errors.Is(err, ErrEpochStale) {
		t.Fatalf("expected ErrEpochStale on G1 bounce-back epoch-1 envelope, got %v", err)
	}
	// Regressing epoch must fail with ErrEpochStale.
	if err := r.part.SetOwnershipEpoch(2); !errors.Is(err, ErrEpochStale) {
		t.Fatalf("expected ErrEpochStale on epoch regression, got %v", err)
	}
}
