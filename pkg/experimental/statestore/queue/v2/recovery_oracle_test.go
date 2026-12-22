package queuev2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// the recovery oracle runs a random script against two replicas and a plain
// map.  the map changes only when the API reports success, so an item that a
// replica loses, brings back, or changes is visible at the next step.

const (
	oraclePartID     partition.PartitionID = 81
	oracleLeaseMS                          = 4_000
	oracleProvMS                           = 1_500
	oracleDirectLead                       = 90_000
)

var errOracleFault = errors.New("injected storage fault")

// oracleFault makes every write fail after left more writes.  the test then
// crashes the replica, so the disk contains a prefix of the interrupted work.
type oracleFault struct {
	// coldlog recovery writes several segments at the same time.
	mu    sync.Mutex
	armed bool
	left  int
	fired bool
}

func (f *oracleFault) write() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.armed {
		return nil
	}
	if f.left > 0 {
		f.left--
		return nil
	}
	f.fired = true
	return errOracleFault
}

func (f *oracleFault) arm(n int) { f.set(true, n) }
func (f *oracleFault) disarm()   { f.set(false, 0) }

func (f *oracleFault) set(armed bool, left int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed, f.left, f.fired = armed, left, false
}

type oracleFS struct {
	sys.FileStore
	fault *oracleFault
	// during runs once, just before the next checkpoint file is durable.
	during *func()
}

type oracleFile struct {
	sys.File
	fault *oracleFault
}

func (s *oracleFS) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &oracleFile{File: f, fault: s.fault}, nil
}

func (s *oracleFS) Remove(name string) error {
	if err := s.fault.write(); err != nil {
		return err
	}
	return s.FileStore.Remove(name)
}

func (s *oracleFS) Rename(from, to string) error {
	if err := s.fault.write(); err != nil {
		return err
	}
	if fn := *s.during; fn != nil && to == DefaultCheckpointFile {
		*s.during = nil
		onOtherGoroutine(fn)
	}
	return s.FileStore.Rename(from, to)
}

func (s *oracleFS) SyncDir() error {
	if err := s.fault.write(); err != nil {
		return err
	}
	return s.FileStore.SyncDir()
}

func (f *oracleFile) Pwrite(p []byte, off int64) (int, error) {
	if err := f.fault.write(); err != nil {
		return 0, err
	}
	return f.File.Pwrite(p, off)
}

func (f *oracleFile) Fdatasync() error {
	if err := f.fault.write(); err != nil {
		return err
	}
	return f.File.Fdatasync()
}

// oracleIndex flushes the shared index after some batches.  in production the
// checkpoint or maintenance of another partition in the same group does this.
type oracleIndex struct {
	coldstore.IndexBackend
	fault   *oracleFault
	batches int
	every   int
	// failAfterIngest makes every write after the next ingest fail.
	failAfterIngest *bool
}

func (b *oracleIndex) Apply(fn func(w coldstore.IndexWriter) error, lsn uint64) error {
	if err := b.fault.write(); err != nil {
		return err
	}
	if err := b.IndexBackend.Apply(fn, lsn); err != nil {
		return err
	}
	b.batches++
	if b.every > 0 && b.batches%b.every == 0 {
		return b.IndexBackend.Flush(context.Background())
	}
	return nil
}

func (b *oracleIndex) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	if err := b.fault.write(); err != nil {
		return pebblepool.IngestStats{}, err
	}
	st, err := b.IndexBackend.IngestSortedSST(ctx, it, opts)
	if *b.failAfterIngest {
		*b.failAfterIngest = false
		b.fault.arm(0)
	}
	return st, err
}

func (b *oracleIndex) Flush(ctx context.Context) error {
	if err := b.fault.write(); err != nil {
		return err
	}
	return b.IndexBackend.Flush(ctx)
}

type oracleReplica struct {
	name     string
	clk      *sim.SimClock
	fs       *sim.SimFS
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	clog     *coldlog.Store
	cstore   *coldstore.Store
	part     *Partition
	fault    oracleFault
	during   func()
	every    int
	walFloor partition.PartitionSeq
	leaked   bool

	failFlushAfterIngest bool
	// arenaMax is the arena size of the next open.
	arenaMax int64
}

func newOracleReplica(name string, seed int64, clk *sim.SimClock, every int) (*oracleReplica, error) {
	r := &oracleReplica{
		name:     name,
		clk:      clk,
		fs:       sim.NewSimFS(sim.NewRand(uint64(seed))),
		ioPool:   sys.NewIOPool(0, true),
		every:    every,
		walFloor: 1,
		arenaMax: 24 << 10,
	}
	r.fs.SetRequireAlignedIO(coldlog.PageSize)
	var err error
	if r.readPool, err = coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	}); err != nil {
		return nil, err
	}
	if r.memPool, err = pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk); err != nil {
		return nil, err
	}
	h, err := r.memPool.CreatePartition(context.Background(), 1, oraclePartID, 1)
	if err != nil {
		return nil, err
	}
	if err := h.Close(); err != nil {
		return nil, err
	}
	return r, r.memPool.DBForGroup(1).FlushContext(context.Background())
}

func (r *oracleReplica) open(role Role, epoch partition.OwnershipEpoch, onEnv func(partition.MutationEnvelope) error) error {
	fs := &oracleFS{
		FileStore: r.fs,
		fault:     &r.fault,
		during:    &r.during,
	}
	var err error
	if r.clog, err = coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              r.clk,
		IOPool:             r.ioPool,
		ReadPool:           r.readPool,
		PartitionID:        uint32(oraclePartID),
		Epoch:              uint64(epoch),
		SegmentTargetBytes: 64 << 10,
		FlushThreshold:     16 << 10,
	}); err != nil {
		return fmt.Errorf("coldlog open: %w", err)
	}
	if r.memPart, err = r.memPool.OpenPartition(1, oraclePartID); err != nil {
		return fmt.Errorf("index open: %w", err)
	}
	idx := &oracleIndex{
		IndexBackend: coldstore.NewMemBackend(r.memPart),
		fault:        &r.fault,
		every:        r.every,

		failAfterIngest: &r.failFlushAfterIngest,
	}
	if r.cstore, err = coldstore.Open(coldstore.Config{
		SingleCut:        true,
		ColdLog:          r.clog,
		Index:            idx,
		Clock:            r.clk,
		DirectColdLeadMS: oracleDirectLead,
	}); err != nil {
		return fmt.Errorf("coldstore open: %w", err)
	}
	if r.part, err = Open(context.Background(), Config{
		PartitionID:             oraclePartID,
		OwnershipEpoch:          epoch,
		Role:                    role,
		ColdStore:               r.cstore,
		Index:                   idx,
		FS:                      fs,
		Clock:                   r.clk,
		ReadySink:               &recordingSink{},
		ArenaMaxBytes:           r.arenaMax,
		HotHeadMaxItems:         8,
		DefaultLeaseTTLMS:       oracleLeaseMS,
		DefaultProvisionalTTLMS: oracleProvMS,
		OnEnvelope:              onEnv,
	}); err != nil {
		return fmt.Errorf("partition open: %w", err)
	}
	return nil
}

// itemRows counts the order and exact rows in the index.
func (r *oracleReplica) itemRows() (int, error) {
	it, err := r.memPart.NewIter([]byte{coldstore.FamilyOrder}, []byte{coldstore.FamilyMeta})
	if err != nil {
		return 0, err
	}
	defer func() { _ = it.Close() }()
	n := 0
	for ok := it.First(); ok; ok = it.Next() {
		n++
	}
	return n, it.Error()
}

// coldCounts compares each ColdCount with the rows in the index, and each
// InProgCount with the leases on the pointer.
func (r *oracleReplica) coldCounts(ctx context.Context) error {
	leased := make(map[uint64]int)
	leases := r.part.inProg.SnapshotAll()
	onPtr := make(map[queue.PointerKey]int)
	for _, e := range leases {
		onPtr[e.Pointer]++
	}
	for ptr, want := range onPtr {
		st := &r.part.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		n := 0
		if _, d, ok := st.store.LookupByPointer(ptr); ok {
			n = int(d.InProgCount())
		}
		st.mu.Unlock()
		if n != want {
			return fmt.Errorf("leasecount: replica %s counts %d leases on a pointer, and it has %d", r.name, n, want)
		}
	}
	for _, e := range leases {
		if !e.IsCold {
			continue
		}
		if _, found, err := r.cstore.LookupExactItem(ctx, e.QueueID, e.ItemKey, e.EnqueueSeq); err != nil {
			return err
		} else if found {
			leased[e.QueueID]++
		}
	}
	for i := range r.part.stripes {
		st := &r.part.stripes[i]
		counts := make(map[uint64]int)
		st.mu.Lock()
		for qid := range st.liveQIDs {
			if _, d, ok := st.store.LookupByID(qid); ok {
				counts[qid] = int(d.ColdCount())
			}
		}
		st.mu.Unlock()
		for qid, n := range counts {
			items, err := r.cstore.ScanDueOrder(ctx, qid, math.MaxInt64, 1<<20)
			if err != nil {
				return err
			}
			if want := len(items) - leased[qid]; n != want {
				return fmt.Errorf("coldcount: replica %s counts %d cold items, and the index has %d", r.name, n, want)
			}
		}
	}
	return nil
}

func (r *oracleReplica) shut() {
	if r.part != nil {
		_ = r.part.Close()
	}
	if r.cstore != nil {
		_ = r.cstore.Close()
	}
	if r.clog != nil {
		_ = r.clog.Close()
	}
	if r.memPart != nil {
		_ = r.memPart.Close()
	}
	r.part, r.cstore, r.clog, r.memPart = nil, nil, nil, nil
}

// oracleOp is one script step.  a to d are raw random numbers that the runner
// maps to live items, so a script stays valid when the shrinker removes steps.
type oracleOp struct {
	kind       string
	a, b, c, d int
}

func (o oracleOp) String() string {
	return fmt.Sprintf("{%q, %d, %d, %d, %d},", o.kind, o.a, o.b, o.c, o.d)
}

var oracleWeights = []struct {
	kind string
	n    int
}{
	{"enqueue", 20},
	{"batch", 3},
	{"again", 7},
	{"claim", 15},
	{"confirm", 4},
	{"extend", 2},
	{"requeue", 11},
	{"unclaim", 4},
	{"ack", 6},
	{"ackbatch", 2},
	{"commit", 5},
	{"advance", 6},
	{"cancelitem", 4},
	{"cancelgroup", 2},
	{"cancelbulk", 1},
	{"cancelptr", 1},
	{"mutate", 4},
	{"checkpoint", 5},
	{"gc", 4},
	{"reclaim", 4},
	{"flush", 4},
	{"duringckpt", 3},
	{"faultckpt", 2},
	{"faultflush", 2},
	{"faultgc", 1},
	{"faultapply", 1},
	{"crash", 4},
	{"crashtwice", 2},
	{"stopreplay", 3},
	{"promote", 1},
}

func oracleScript(rng *rand.Rand, steps int) []oracleOp {
	total := 0
	for _, w := range oracleWeights {
		total += w.n
	}
	out := make([]oracleOp, 0, steps)
	for range steps {
		x := rng.Intn(total)
		for _, w := range oracleWeights {
			if x -= w.n; x < 0 {
				out = append(out, oracleOp{
					kind: w.kind,
					a:    rng.Intn(1 << 20),
					b:    rng.Intn(1 << 20),
					c:    rng.Intn(1 << 20),
					d:    rng.Intn(1 << 20),
				})
				break
			}
		}
	}
	return out
}

type oracleItem struct {
	req     queue.EnqueueReq
	ptr     queue.PointerKey
	at      int64
	payload []byte
	attempt uint32
	leased  bool
	prov    bool
	token   queue.LogicalLeaseToken
	expires int64
}

type oracleRun struct {
	ctx      context.Context
	mode     sim.PowerLossMode
	clk      *sim.SimClock
	pri, fol *oracleReplica
	epoch    partition.OwnershipEpoch
	wal      []partition.MutationEnvelope
	folErr   error
	model    map[queue.ItemKey]*oracleItem
	known    []queue.EnqueueReq
	groups   [][16]byte
	ptrs     []queue.PointerKey

	canceledPtrs map[queue.PointerKey]struct{}

	seq   int
	trace func(string, ...any)
	stats map[string]int
	// stopReplay is the number of WAL envelopes that recovery still applies
	// before it stops.  zero means that it applies all of them.
	stopReplay int
}

func newOracleRun(seed int64, mode sim.PowerLossMode, trace func(string, ...any)) (*oracleRun, error) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	run := &oracleRun{
		ctx:   context.Background(),
		mode:  mode,
		clk:   clk,
		epoch: 1,
		model: make(map[queue.ItemKey]*oracleItem),
		ptrs:  []queue.PointerKey{makePtr(1, 10, 1), makePtr(1, 10, 2), makePtr(1, 20, 3), makePtr(1, 20, 4)},
		trace: trace,
		stats: make(map[string]int),

		canceledPtrs: make(map[queue.PointerKey]struct{}),
	}
	var err error
	if run.pri, err = newOracleReplica("a", seed, clk, []int{0, 1, 3, 7}[seed%4]); err != nil {
		return run, err
	}
	if run.fol, err = newOracleReplica("b", seed+1_000_003, clk, []int{0, 2, 5}[seed%3]); err != nil {
		return run, err
	}
	if err = run.pri.open(RolePrimary, 1, run.onEnvelope); err != nil {
		return run, err
	}
	return run, run.fol.open(RoleFollower, 1, run.onEnvelope)
}

func (r *oracleRun) close() {
	for _, rep := range []*oracleReplica{r.pri, r.fol} {
		if rep != nil {
			rep.shut()
			rep.ioPool.Close()
		}
	}
}

func runOracleScript(seed int64, mode sim.PowerLossMode, script []oracleOp, trace func(string, ...any)) (map[string]int, error) {
	run, err := newOracleRun(seed, mode, trace)
	defer run.close()
	if err != nil {
		return nil, err
	}
	for i, op := range script {
		run.trace("step %d now=%d %s", i, run.clk.NowMS()%10_000_000, op)
		if err = run.step(op); err == nil {
			err = run.compare()
		}
		if err != nil {
			return run.stats, fmt.Errorf("step %d %s: %w", i, op.kind, err)
		}
		run.stats[op.kind]++
	}
	return run.stats, run.drain()
}

func (r *oracleRun) onEnvelope(env partition.MutationEnvelope) error {
	env.Payload = bytes.Clone(env.Payload)
	r.wal = append(r.wal, env)
	if r.folErr == nil {
		r.folErr = r.fol.part.ApplyEnvelope(r.ctx, env)
	}
	return nil
}

func (r *oracleRun) sorted(keep func(*oracleItem) bool) []*oracleItem {
	var out []*oracleItem
	for _, it := range r.model {
		if keep(it) {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b *oracleItem) int { return bytes.Compare(a.req.ItemID, b.req.ItemID) })
	return out
}

func (r *oracleRun) pick(n int, keep func(*oracleItem) bool) *oracleItem {
	all := r.sorted(keep)
	if len(all) == 0 {
		return nil
	}
	return all[n%len(all)]
}

func (it *oracleItem) key() queue.ItemKey { return queue.HashItemID(it.req.ItemID) }

func (r *oracleRun) remove(it *oracleItem) { delete(r.model, it.key()) }

func (r *oracleRun) payload(tag string, n int) []byte {
	size := 200 + n%1_200
	switch x := n % 100; {
	case x < 3:
		size = 29_000
	case x < 12:
		size = 7_000 + n%400
	}
	buf := bytes.Repeat([]byte{byte('a' + n%26)}, size)
	copy(buf, tag)
	return buf
}

func (r *oracleRun) newReq(op oracleOp) queue.EnqueueReq {
	now := r.clk.NowMS()
	r.seq++
	var gid [16]byte
	if len(r.groups) > 0 && op.a%3 == 0 {
		gid = r.groups[op.b%len(r.groups)]
	} else {
		gid = makeGroupID(now, uint64(r.seq))
		r.groups = append(r.groups, gid)
	}
	at := now + int64(op.c%2_000)
	if op.d%2 == 0 {
		at = now + oracleDirectLead + int64(op.c%30_000)
	}
	return queue.EnqueueReq{
		Pointer: r.ptrs[op.b%len(r.ptrs)],
		ItemID:  fmt.Appendf(nil, "i%05d", r.seq),
		GroupID: gid,
		AtMS:    at,
		Payload: r.payload(fmt.Sprintf("p%d:", r.seq), op.d),
	}
}

func (r *oracleRun) add(req queue.EnqueueReq) error {
	k := queue.HashItemID(req.ItemID)
	if r.model[k] != nil {
		return fmt.Errorf("enqueue accepted a live item %s twice", req.ItemID)
	}
	r.model[k] = &oracleItem{
		req:     req,
		ptr:     req.Pointer,
		at:      req.AtMS,
		payload: req.Payload,
		attempt: req.Attempt,
	}
	if !slices.ContainsFunc(r.known, func(o queue.EnqueueReq) bool { return bytes.Equal(o.ItemID, req.ItemID) }) {
		r.known = append(r.known, req)
	}
	return nil
}

func (r *oracleRun) lookaheadPayload(it *oracleItem, got ClaimedItem) error {
	if !bytes.Equal(got.Payload, it.payload) {
		return fmt.Errorf("claim of %s returned payload %.12q, want %.12q", it.req.ItemID, got.Payload, it.payload)
	}
	if got.AtMS != it.at || got.Pointer != it.ptr || got.Attempt != it.attempt || got.GroupID != it.req.GroupID {
		return fmt.Errorf("claim of %s returned at=%d attempt=%d, want at=%d attempt=%d", it.req.ItemID, got.AtMS, got.Attempt, it.at, it.attempt)
	}
	return nil
}

// leaseErr reports a rejected operation on a lease that is still valid.
func (r *oracleRun) leaseErr(it *oracleItem, what string, err error) error {
	if it.expires <= r.clk.NowMS() || it.token.OwnershipEpoch != r.epoch {
		return nil
	}
	return fmt.Errorf("%s of leased item %s failed: %w", what, it.req.ItemID, err)
}

func (r *oracleRun) step(op oracleOp) error {
	ctx, p, now := r.ctx, r.pri.part, r.clk.NowMS()
	leased := func(it *oracleItem) bool { return it.leased }
	firm := func(it *oracleItem) bool { return it.leased && !it.prov }
	switch op.kind {
	case "enqueue":
		req := r.newReq(op)
		if _, err := p.Enqueue(ctx, req); err == nil {
			return r.add(req)
		} else if !errors.Is(err, queue.ErrCanceled) {
			return err
		}
	case "batch":
		reqs := make([]queue.EnqueueReq, 2+op.a%3)
		for i := range reqs {
			reqs[i] = r.newReq(oracleOp{a: 1, b: op.b + i, c: op.c + i, d: op.d + i})
		}
		if _, err := p.EnqueueBatch(ctx, reqs); errors.Is(err, queue.ErrCanceled) {
			return nil
		} else if err != nil {
			return err
		}
		for _, req := range reqs {
			if err := r.add(req); err != nil {
				return err
			}
		}
	case "again":
		if len(r.known) == 0 {
			return nil
		}
		req := r.known[op.a%len(r.known)]
		if op.b%2 == 0 {
			// the client did not see the first result and sends the request again.
			req = r.known[len(r.known)-1]
		} else {
			req.AtMS = now + int64(op.c%2_000)
			if op.d%2 == 0 {
				req.AtMS = now + oracleDirectLead + int64(op.c%30_000)
			}
			req.Payload = r.payload("again:", op.d)
		}
		live := r.model[queue.HashItemID(req.ItemID)]
		if live != nil && live.ptr != req.Pointer {
			// KNOWN LIMITATION: duplicate checks read the requested pointer only,
			// so an item that a requeue moved to another pointer is not found.
			return nil
		}
		_, err := p.Enqueue(ctx, req)
		switch {
		case err == nil:
			return r.add(req)
		case errors.Is(err, queue.ErrDuplicateItem) && live == nil:
			return fmt.Errorf("item %s is not live, but enqueue returned %w", req.ItemID, err)
		}
	case "claim":
		resp, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     r.ptrs[op.a%len(r.ptrs)],
			MaxItems:    1 + op.b%4,
			LookaheadMS: []int64{0, 3_000, 200_000}[op.c%3],
			LeaseTTLMS:  oracleLeaseMS,
			Provisional: op.d%4 == 0,
			ClientID:    "w",
		})
		if err != nil {
			return err
		}
		for _, got := range resp.Items {
			it := r.model[got.ItemKey]
			if it == nil {
				return fmt.Errorf("claim returned item %s that is not live", got.ItemID)
			}
			if it.leased && !it.prov {
				return fmt.Errorf("claim returned leased item %s", got.ItemID)
			}
			if err := r.lookaheadPayload(it, got); err != nil {
				return err
			}
			it.leased, it.prov, it.token, it.expires = true, got.Provisional, got.Token, got.LeaseExpiresAtMS
			r.trace("  claimed %s cold=%v prov=%v", got.ItemID, got.IsCold, got.Provisional)
		}
	case "confirm":
		it := r.pick(op.a, func(it *oracleItem) bool { return it.prov })
		if it == nil {
			return nil
		}
		resp, err := p.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemKey:    it.key(),
			Token:      it.token,
			LeaseTTLMS: oracleLeaseMS,
			ClientID:   "w",
		})
		if err != nil {
			return r.leaseErr(it, "confirm", err)
		}
		it.prov, it.token, it.expires = false, resp.Token, resp.LeaseExpiresAtMS
	case "extend":
		it := r.pick(op.a, firm)
		if it == nil {
			return nil
		}
		if err := p.ExtendLease(ctx, ExtendLeaseReq{
			ItemKey:       it.key(),
			Token:         it.token,
			NewLeaseTTLMS: 5_000,
			ClientID:      "w",
		}); err != nil {
			return r.leaseErr(it, "extend", err)
		}
		it.expires = now + 5_000
	case "requeue":
		it := r.pick(op.a, firm)
		if it == nil {
			return nil
		}
		req := RequeueReq{
			ItemKey:  it.key(),
			Token:    it.token,
			NewAtMS:  now + int64(1_000+op.b%4_000),
			ClientID: "w",
		}
		switch op.c % 4 {
		case 0:
			req.NewAtMS = it.at
		case 1:
			req.NewAtMS = now + oracleDirectLead + 5_000 + int64(op.b%100)
		}
		payload, attempt, ptr := it.payload, it.attempt+1, it.ptr
		if op.d%3 > 0 {
			payload = r.payload(fmt.Sprintf("rq%d:", op.d), op.b)
			req.ReplacePayload, req.Payload = true, payload
			attempt++
			req.Attempt = &attempt
		}
		if err := p.Requeue(ctx, req); err != nil {
			return r.leaseErr(it, "requeue", err)
		}
		r.trace("  requeued %s at=%d", it.req.ItemID, req.NewAtMS)
		it.leased, it.at, it.payload, it.attempt, it.ptr = false, req.NewAtMS, payload, attempt, ptr
		if op.a%4 == 0 {
			// the client sends the same request again.  the token is spent.
			if err := p.Requeue(ctx, req); err == nil {
				return fmt.Errorf("requeue of %s accepted a spent token", it.req.ItemID)
			}
		}
	case "unclaim":
		it := r.pick(op.a, leased)
		if it == nil {
			return nil
		}
		req := queue.UnclaimAndParkReq{
			Pointer: it.ptr,
			Items: []queue.AckLeaseReq{{
				ItemIDHash:   it.key(),
				LeaseToken:   it.token.Token,
				LogicalToken: it.token,
			}},
			ClientID: "w",
		}
		if op.b%2 == 0 {
			req.RequeueAtMS = now + int64(op.c%120_000)
		}
		if err := p.UnclaimAndPark(ctx, req); err != nil {
			return r.leaseErr(it, "unclaim", err)
		}
		if req.RequeueAtMS > 0 && !it.prov {
			it.at = req.RequeueAtMS
		}
		it.leased, it.prov = false, false
	case "ack":
		it := r.pick(op.a, firm)
		if it == nil {
			return nil
		}
		req := AckLeaseReq{
			ItemKey:  it.key(),
			Token:    it.token,
			ClientID: "w",
		}
		if op.b%3 == 0 {
			req.IdempotencyTTLMS = 5_000
		}
		if err := p.AckLease(ctx, req); err != nil {
			return r.leaseErr(it, "ack", err)
		}
		r.trace("  acked %s", it.req.ItemID)
		r.remove(it)
	case "ackbatch":
		its := r.sorted(firm)
		if len(its) == 0 {
			return nil
		}
		its = its[:min(len(its), 1+op.a%4)]
		var req queue.AckLeaseBatchReq
		for _, it := range its {
			req.Items = append(req.Items, queue.AckLeaseReq{
				ItemIDHash:   it.key(),
				LeaseToken:   it.token.Token,
				LogicalToken: it.token,
				ClientID:     "w",
			})
		}
		resp, err := p.AckLeaseBatch(ctx, req)
		if err != nil {
			return err
		}
		for i, it := range its {
			if err := resp.Results[i].Err; err != nil {
				if err := r.leaseErr(it, "batch ack", err); err != nil {
					return err
				}
				continue
			}
			r.remove(it)
		}
	case "commit":
		it := r.pick(op.a, firm)
		if it == nil {
			return nil
		}
		next := r.newReq(oracleOp{a: 1, b: op.b, c: op.c, d: op.d})
		if _, err := p.CommitLease(ctx, CommitLeaseReq{
			Ack: AckLeaseReq{
				ItemKey:  it.key(),
				Token:    it.token,
				ClientID: "w",
			},
			Next: []queue.EnqueueReq{next},
		}); errors.Is(err, queue.ErrCanceled) {
			return nil
		} else if err != nil {
			return r.leaseErr(it, "commit", err)
		}
		r.remove(it)
		return r.add(next)
	case "advance":
		r.clk.Advance(time.Duration(500+op.a%4_000) * time.Millisecond)
		now = r.clk.NowMS()
		if op.b%4 == 0 {
			return nil
		}
		if _, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10_000}); err != nil {
			return err
		}
		for _, it := range r.sorted(leased) {
			if it.expires > now {
				continue
			}
			if !it.prov {
				it.at = now
			}
			it.leased, it.prov = false, false
		}
	case "cancelitem":
		it := r.pick(op.a, func(*oracleItem) bool { return true })
		if it == nil {
			return nil
		}
		if err := p.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    it.ptr,
			ItemIDHash: it.key(),
			GroupID:    it.req.GroupID,
		}); err != nil {
			return err
		}
		r.trace("  canceled %s", it.req.ItemID)
		r.remove(it)
	case "cancelgroup":
		if len(r.groups) == 0 {
			return nil
		}
		g := r.groups[op.a%len(r.groups)]
		if err := p.CancelGroup(ctx, queue.CancelGroupReq{GroupID: g}); err != nil {
			return err
		}
		for _, it := range r.sorted(func(it *oracleItem) bool { return it.req.GroupID == g }) {
			r.remove(it)
		}
	case "cancelbulk":
		req := queue.BulkCancelReq{
			GroupScope: r.ptrs[op.a%len(r.ptrs)].Scope.L4,
			StartMS:    now - 6_000,
			EndMS:      now - 1_000,
		}
		if err := p.BulkCancel(ctx, req); err != nil {
			return err
		}
		for _, it := range r.sorted(func(it *oracleItem) bool {
			ts := groupTimestampMS(it.req.GroupID)
			return it.ptr.Scope.L4 == req.GroupScope && ts >= req.StartMS && ts <= req.EndMS
		}) {
			r.remove(it)
		}
	case "cancelptr":
		ptr := r.ptrs[op.a%len(r.ptrs)]
		if err := p.CancelPointer(ctx, ptr); err != nil {
			return err
		}
		r.canceledPtrs[ptr] = struct{}{}
		for _, it := range r.sorted(func(it *oracleItem) bool { return it.ptr == ptr }) {
			r.remove(it)
		}
	case "mutate":
		it := r.pick(op.a, func(it *oracleItem) bool { return !it.leased })
		if it == nil {
			return nil
		}
		req := queue.MutateItemByIDReq{
			ItemIDHash:   it.key(),
			Pointer:      &it.ptr,
			UnleasedOnly: true,
		}
		switch op.b % 3 {
		case 0:
			req.Delete = true
			if op.c%2 == 0 {
				req.IdempotencyTTLMS = 60_000
			}
		case 1:
			req.ResetAttempt = true
		}
		if op.b%3 != 0 {
			req.HasAtMS, req.NewAtMS = true, now+int64(op.c%120_000)
		}
		if err := p.MutateItemByID(ctx, req); err != nil {
			return fmt.Errorf("mutate of live item %s: %w", it.req.ItemID, err)
		}
		if req.Delete {
			r.remove(it)
			return nil
		}
		it.at = req.NewAtMS
		if req.ResetAttempt {
			it.attempt = 0
		}
	case "checkpoint":
		_, err := r.replica(op.a).part.Checkpoint(ctx)
		return err
	case "gc":
		return r.gc(r.replica(op.a))
	case "reclaim":
		r.replica(op.a).part.TryReclaimBytes(int64(1+op.b%4) << 12)
	case "flush":
		return r.replica(op.a).memPool.DBForGroup(1).FlushContext(ctx)
	case "duringckpt":
		// other operations run between the snapshot and the durable file.
		var opErr error
		rep, rng := r.replica(op.a), rand.New(rand.NewSource(int64(op.b)))
		rep.during = func() {
			kinds := []string{"enqueue", "claim", "claim", "requeue", "requeue", "unclaim", "ack", "mutate", "cancelitem", "reclaim", "flush"}
			for range 1 + op.c%8 {
				if opErr = r.step(oracleOp{
					kind: kinds[rng.Intn(len(kinds))],
					a:    rng.Intn(1 << 20),
					b:    rng.Intn(1 << 20),
					c:    rng.Intn(1 << 20),
					d:    rng.Intn(1 << 20),
				}); opErr != nil {
					return
				}
			}
		}
		_, err := rep.part.Checkpoint(ctx)
		rep.during = nil
		return errors.Join(opErr, err)
	case "faultckpt":
		rep := r.replica(op.a)
		rep.fault.arm(op.b % 24)
		_, err := rep.part.Checkpoint(ctx)
		return r.crashAfterFault(rep, err, op.c)
	case "faultflush":
		rep := r.replica(op.a)
		rep.fault.arm(op.b % 6)
		_, err := rep.cstore.FlushPendingSST(ctx)
		return r.crashAfterFault(rep, err, op.c)
	case "faultgc":
		rep := r.replica(op.a)
		rep.fault.arm(op.b % 12)
		return r.crashAfterFault(rep, r.gc(rep), op.c)
	case "faultapply":
		// the follower stops in the middle of an apply.
		r.fol.fault.arm(op.b % 4)
		err := r.step(oracleOp{
			kind: []string{"requeue", "cancelitem", "ack", "mutate", "enqueue", "advance"}[op.d%6],
			a:    op.a,
			b:    op.b / 4,
			c:    op.c,
			d:    op.d / 6,
		})
		folErr := r.folErr
		r.folErr = nil
		if err != nil {
			return err
		}
		return r.crashAfterFault(r.fol, folErr, op.c)
	case "crash":
		return r.crash(r.replica(op.a), op.b, -1)
	case "crashtwice":
		// the replica stops again while it recovers.
		return r.crash(r.replica(op.a), op.b, op.c%40)
	case "stopreplay":
		// the replica stops in the middle of WAL replay.  the index can keep the
		// rows that recovery deleted and rewrote so far, and a checkpoint can run.
		rep := r.replica(op.a)
		r.stopReplay = 1 + op.c%24
		err := r.crash(rep, op.b, -1)
		stopped := r.stopReplay == 0
		r.stopReplay = 0
		if err != nil || !stopped {
			return err
		}
		if op.d%4 < 2 {
			if _, err := rep.part.Checkpoint(ctx); err != nil {
				return err
			}
		}
		if op.d%2 == 0 {
			if _, err := rep.cstore.FlushPendingSST(ctx); err != nil {
				return err
			}
			if err := rep.memPool.DBForGroup(1).FlushContext(ctx); err != nil {
				return err
			}
		}
		return r.crash(rep, op.b, -1)
	case "promote":
		return r.promote(op)
	default:
		return fmt.Errorf("unknown script step %q", op.kind)
	}
	return nil
}

// scopeCancels reports whether the index can contain canceled rows.  GC
// removes them later.
func (r *oracleRun) scopeCancels() bool {
	return r.stats["cancelbulk"]+r.stats["cancelgroup"]+r.stats["cancelptr"] > 0
}

func (r *oracleRun) replica(n int) *oracleReplica {
	if n%2 == 0 {
		return r.pri
	}
	return r.fol
}

func (r *oracleRun) gc(rep *oracleReplica) error {
	_, err := rep.cstore.RunMaintenanceGC(r.ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio: 0.9,
		SealIdleAge:       time.Second,
	})
	return err
}

func (r *oracleRun) crashAfterFault(rep *oracleReplica, err error, n int) error {
	if !rep.fault.fired {
		rep.fault.disarm()
		return err
	}
	return r.crash(rep, n, -1)
}

// crash drops everything that is not durable and recovers the replica from its
// disk and the WAL.  recoverFault stops the first recovery after that many
// writes and crashes again.
func (r *oracleRun) crash(rep *oracleReplica, n, recoverFault int) error {
	role := RoleFollower
	if rep == r.pri {
		role = RolePrimary
		for _, it := range r.model {
			if !it.prov {
				continue
			}
			it.leased, it.prov = false, false
		}
	}
	rep.advanceWALFloor()
	rep.shut()
	power := func() error {
		rep.fault.disarm()
		rep.fs.Crash(r.mode)
		return rep.memPool.DBForGroup(1).Crash()
	}
	if err := power(); err != nil {
		return err
	}
	if recoverFault >= 0 {
		rep.fault.arm(recoverFault)
		err := r.recover(rep, role, n)
		if !rep.fault.fired {
			rep.fault.disarm()
			return err
		}
		// the group does not trim the WAL of a partition that is still replaying.
		rep.shut()
		if err := power(); err != nil {
			return err
		}
	}
	return r.recover(rep, role, n)
}

// advanceWALFloor records which envelopes the group is allowed to drop.
func (rep *oracleReplica) advanceWALFloor() {
	floor := partition.PartitionSeq(rep.part.WALReclaimFloor())
	if floor == 0 {
		floor = rep.part.AppliedSeq() + 1
	}
	// the group keeps each applied record until a checkpoint contains it.
	floor = min(floor, rep.part.CheckpointSeq()+1)
	rep.walFloor = max(rep.walFloor, floor)
}

func (r *oracleRun) recover(rep *oracleReplica, role Role, n int) error {
	epoch := partition.OwnershipEpoch(1)
	if len(r.wal) > 0 {
		epoch = r.wal[0].OwnershipEpoch
	}
	for _, env := range r.wal {
		if env.FirstSeq < rep.walFloor {
			epoch = env.OwnershipEpoch
		}
	}
	if err := rep.open(role, epoch, r.onEnvelope); err != nil {
		return fmt.Errorf("replica %s: %w", rep.name, err)
	}
	// KNOWN LIMITATION: without a checkpoint, replay writes new rows under new
	// QueueIDs.  the old rows use disk space until a restart from a checkpoint.
	rep.leaked = rep.part.CheckpointSeq() == 0
	next := rep.part.AppliedSeq() + 1
	if n%2 == 0 || next < rep.walFloor {
		// the WAL often starts before the checkpoint.
		next = rep.walFloor
	}
	for _, env := range r.wal {
		if env.FirstSeq < next {
			continue
		}
		if env.FirstSeq <= rep.part.AppliedSeq() && env.OwnershipEpoch < rep.part.OwnershipEpoch() {
			// the group applier skips these by their epoch.
			continue
		}
		if env.OwnershipEpoch > rep.part.OwnershipEpoch() {
			if err := rep.part.SetOwnershipEpoch(env.OwnershipEpoch); err != nil {
				return err
			}
		}
		if err := rep.part.ApplyEnvelope(r.ctx, env); err != nil {
			return fmt.Errorf("replica %s replay seq %d: %w", rep.name, env.FirstSeq, err)
		}
		if r.stopReplay > 0 {
			if r.stopReplay--; r.stopReplay == 0 {
				return nil
			}
		}
	}
	if rep.part.OwnershipEpoch() < r.epoch {
		if err := rep.part.SetOwnershipEpoch(r.epoch); err != nil {
			return err
		}
	}
	r.trace("  replica %s recovered, applied=%d", rep.name, rep.part.AppliedSeq())
	if r.scopeCancels() {
		return nil
	}
	return rep.coldCounts(r.ctx)
}

func (r *oracleRun) promote(op oracleOp) error {
	r.epoch++
	r.pri, r.fol = r.fol, r.pri
	if err := r.pri.part.SetOwnershipEpoch(r.epoch); err != nil {
		return err
	}
	r.pri.part.SetRole(RolePrimary)
	for _, it := range r.model {
		if it.prov {
			it.leased, it.prov = false, false
		}
	}
	return r.crash(r.fol, op.b, -1)
}

// compare checks every live item on both replicas against the map.
func (r *oracleRun) compare() error {
	if r.folErr != nil {
		return fmt.Errorf("follower apply: %w", r.folErr)
	}
	for _, rep := range []*oracleReplica{r.pri, r.fol} {
		if rep != r.pri {
			rep.part.role.Store(uint32(RolePrimary))
		}
		seen := make(map[queue.ItemKey]struct{})
		for _, g := range r.groups {
			resp, err := rep.part.ItemsByGroup(r.ctx, g)
			if err != nil {
				return fmt.Errorf("replica %s: %w", rep.name, err)
			}
			for _, got := range resp.Items {
				it := r.model[got.ItemIDHash]
				if it == nil {
					return fmt.Errorf("extra: replica %s has item %x at=%d seq=%d cold=%v", rep.name, got.ItemIDHash[:4], got.AtMS, got.EnqueueLSN, got.InCold)
				}
				seen[got.ItemIDHash] = struct{}{}
				if got.Pointer != it.ptr || got.AtMS != it.at {
					return fmt.Errorf("stale: replica %s has item %s at=%d, want at=%d", rep.name, it.req.ItemID, got.AtMS, it.at)
				}
			}
		}
		for _, it := range r.sorted(func(*oracleItem) bool { return true }) {
			if _, ok := seen[it.key()]; !ok {
				return fmt.Errorf("missing: replica %s lost item %s at=%d leased=%v", rep.name, it.req.ItemID, it.at, it.leased)
			}
			lease, ok := rep.part.inProg.Get(it.key())
			if firm := it.leased && !it.prov; ok != firm || (firm && lease.Token != it.token) {
				return fmt.Errorf("lease: replica %s item %s leased=%v, want %v", rep.name, it.req.ItemID, ok, firm)
			}
		}
		if rep != r.pri {
			rep.part.role.Store(uint32(RoleFollower))
		}
	}
	return r.compareRecords()
}

// compareRecords checks the state that decides if a replica accepts an enqueue
// or finalizes a run.  a difference shows only when a later WAL record is
// applied, so the item checks can miss it.
func (r *oracleRun) compareRecords() error {
	nowSec := msToSec(r.clk.NowMS())
	for _, req := range r.known {
		key := queue.HashItemID(req.ItemID)
		if a, b := r.pri.part.seen.Contains(key, nowSec), r.fol.part.seen.Contains(key, nowSec); a != b {
			return fmt.Errorf("idempotency: item %s is recorded on %s=%v and %s=%v", req.ItemID, r.pri.name, a, r.fol.name, b)
		}
		if a, b := r.pri.part.runs.HasItem(key), r.fol.part.runs.HasItem(key); a != b {
			return fmt.Errorf("runitem: item %s is in its run on %s=%v and %s=%v", req.ItemID, r.pri.name, a, r.fol.name, b)
		}
	}
	return nil
}

// drain claims and acks everything on each replica.
func (r *oracleRun) drain() error {
	r.clk.Advance(10 * time.Minute)
	for _, rep := range []*oracleReplica{r.fol, r.pri} {
		p := rep.part
		p.cfg.OnEnvelope = nil
		p.SetRole(RolePrimary)
		want := make(map[queue.ItemKey]*oracleItem)
		for k, it := range r.model {
			want[k] = it
		}
		if _, err := p.Scavenge(r.ctx, queue.ScavengeReq{MaxItems: 10_000}); err != nil {
			return err
		}
		for range 2 {
			for _, ptr := range r.ptrs {
				for {
					resp, err := p.ClaimBatch(r.ctx, ClaimBatchReq{
						Pointer:    ptr,
						MaxItems:   32,
						LeaseTTLMS: 60_000,
						ClientID:   "drain",
					})
					if err != nil {
						return fmt.Errorf("drain: replica %s: %w", rep.name, err)
					}
					if len(resp.Items) == 0 {
						break
					}
					for _, got := range resp.Items {
						it := want[got.ItemKey]
						if it == nil {
							return fmt.Errorf("drain: replica %s delivered item %s that is not live", rep.name, got.ItemID)
						}
						if !bytes.Equal(got.Payload, it.payload) || got.Attempt != it.attempt || got.Pointer != it.ptr {
							return fmt.Errorf("drain: replica %s delivered old content of item %s", rep.name, got.ItemID)
						}
						delete(want, got.ItemKey)
						if err := p.AckLease(r.ctx, AckLeaseReq{
							ItemKey:  got.ItemKey,
							Token:    got.Token,
							ClientID: "drain",
						}); err != nil {
							return err
						}
					}
				}
			}
			for range 3 {
				r.clk.Advance(2 * time.Second)
				if _, err := p.Checkpoint(r.ctx); err != nil {
					return fmt.Errorf("drain checkpoint: %w", err)
				}
				if err := r.gc(rep); err != nil {
					return fmt.Errorf("drain gc: %w", err)
				}
			}
		}
		for _, it := range want {
			return fmt.Errorf("drain: replica %s never delivered item %s (%d missing)", rep.name, it.req.ItemID, len(want))
		}
		rows, err := rep.itemRows()
		if err != nil {
			return err
		}
		if rows != 0 && !rep.leaked && !r.scopeCancels() {
			// GC removes the rows of a canceled scope later.
			return fmt.Errorf("orphan: replica %s has %d index rows after drain", rep.name, rows)
		}
		if st := p.Stats(); st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 || st.ProvisionalItems != 0 {
			return fmt.Errorf("count: replica %s is not empty after drain, hot=%d cold=%d leased=%d", rep.name, st.HotItems, st.ColdItems, st.InProgItems)
		}
	}
	return nil
}

func oracleEnv(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

var oracleModes = []struct {
	name string
	mode sim.PowerLossMode
}{
	{"dropall", sim.PowerLossDropAll},
	{"reorder", sim.PowerLossReorderSubset},
	{"torn", sim.PowerLossTornPage},
}

func oracleQuiet(string, ...any) {}

// TestRecoveryOracle runs random scripts with crashes at every kind of step.
// QUEUE_ORACLE_SEEDS sets the number of seeds for each power loss mode,
// QUEUE_ORACLE_FROM the first seed, and QUEUE_ORACLE_STEPS the script length.
// QUEUE_ORACLE_SHRINK=1 reduces each failing script and prints its trace.
func TestRecoveryOracle(t *testing.T) {
	seeds, steps := 40, 400
	if testing.Short() {
		seeds = 5
	}
	if lockrank.Enabled {
		// the lock order checks make a seed about 100 times slower.
		seeds, steps = 2, 150
	}
	seeds = oracleEnv("QUEUE_ORACLE_SEEDS", seeds)
	from := oracleEnv("QUEUE_ORACLE_FROM", 1)
	steps = oracleEnv("QUEUE_ORACLE_STEPS", steps)
	for _, m := range oracleModes {
		t.Run(m.name, func(t *testing.T) {
			for seed := int64(from); seed < int64(from+seeds); seed++ {
				t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
					t.Parallel()
					script := oracleScript(rand.New(rand.NewSource(seed)), steps)
					if seed%2 == 0 {
						// without scope cancels, the oracle also checks the rows.
						for i := range script {
							if slices.Contains([]string{"cancelgroup", "cancelbulk", "cancelptr"}, script[i].kind) {
								script[i].kind = "cancelitem"
							}
						}
					}
					stats, err := runOracleScript(seed, m.mode, script, oracleQuiet)
					if err == nil {
						return
					}
					t.Errorf("seed %d: %v (steps done %v)", seed, err, stats)
					if os.Getenv("QUEUE_ORACLE_SHRINK") == "" {
						return
					}
					small := shrinkOracleScript(seed, m.mode, script, err)
					_, err = runOracleScript(seed, m.mode, small, t.Logf)
					t.Logf("%d steps remain: %v", len(small), err)
				})
			}
		})
	}
}

// oracleClass is the part of an error that stays the same while a script
// shrinks.
func oracleClass(err error) string {
	s := err.Error()
	for _, c := range []string{"segment not found", "extra", "missing", "stale", "lease:", "not live", "never delivered", "old content", "orphan", "count:"} {
		if strings.Contains(s, c) {
			return c
		}
	}
	return "other"
}

func shrinkOracleScript(seed int64, mode sim.PowerLossMode, script []oracleOp, orig error) []oracleOp {
	fails := func(s []oracleOp) bool {
		_, err := runOracleScript(seed, mode, s, oracleQuiet)
		return err != nil && oracleClass(err) == oracleClass(orig)
	}
	for size := len(script) / 2; size > 0; size /= 2 {
		for again := true; again; {
			again = false
			for i := 0; i+size <= len(script); {
				cut := slices.Concat(script[:i], script[i+size:])
				if fails(cut) {
					script, again = cut, true
					continue
				}
				i += size
			}
			if size > 1 {
				break
			}
		}
	}
	return script
}
