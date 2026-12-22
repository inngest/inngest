package queuev2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	crashPartition partition.PartitionID    = 91
	crashEpoch     partition.OwnershipEpoch = 1
)

var errPowerCut = errors.New("power cut")

// powerCut stops one replica at a chosen disk or index write.  every later
// write fails, and the files and the index keep only what was durable.
type powerCut struct {
	r *testReplica
	// at reports whether the power fails at this event.  nil never fails.
	at   func(event string) bool
	mode sim.PowerLossMode
	dead bool
	last string
}

func (c *powerCut) event(name string) error {
	if !c.dead && c.at != nil && c.at(name) {
		c.cut(name)
	}
	if c.dead {
		return errPowerCut
	}
	return nil
}

// onOtherGoroutine runs fn on another goroutine and waits for it.  the events
// fire inside a write that has locks, and the lock order check is per goroutine.
func onOtherGoroutine(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

func (c *powerCut) cut(name string) {
	c.dead = true
	c.last = name
	c.r.fs.Crash(c.mode)
	onOtherGoroutine(func() { _ = c.r.memPool.DBForGroup(1).Crash() })
}

type powerCutFS struct {
	sys.FileStore
	c *powerCut
}

type powerCutFile struct {
	sys.File
	c    *powerCut
	name string
}

func (f *powerCutFS) Open(name string) (sys.File, error) {
	if f.c.dead {
		return nil, errPowerCut
	}
	file, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &powerCutFile{
		File: file,
		c:    f.c,
		name: name,
	}, nil
}

func (f *powerCutFS) Remove(name string) error {
	if err := f.c.event("remove " + name); err != nil {
		return err
	}
	return f.FileStore.Remove(name)
}

func (f *powerCutFS) Rename(from, to string) error {
	if err := f.c.event("rename " + to); err != nil {
		return err
	}
	return f.FileStore.Rename(from, to)
}

func (f *powerCutFS) SyncDir() error {
	if err := f.c.event("syncdir"); err != nil {
		return err
	}
	return f.FileStore.SyncDir()
}

func (f *powerCutFile) Pwrite(b []byte, off int64) (int, error) {
	if err := f.c.event("pwrite " + f.name); err != nil {
		return 0, err
	}
	return f.File.Pwrite(b, off)
}

func (f *powerCutFile) Fdatasync() error {
	if err := f.c.event("sync " + f.name); err != nil {
		return err
	}
	return f.File.Fdatasync()
}

func (f *powerCutFile) Truncate(size int64) error {
	if err := f.c.event("truncate " + f.name); err != nil {
		return err
	}
	return f.File.Truncate(size)
}

type powerCutIndex struct {
	coldstore.IndexBackend
	c *powerCut
}

func (i *powerCutIndex) Apply(fn func(coldstore.IndexWriter) error, lsn uint64) error {
	if err := i.c.event("apply"); err != nil {
		return err
	}
	if err := i.IndexBackend.Apply(fn, lsn); err != nil {
		return err
	}
	return i.c.event("applied")
}

func (i *powerCutIndex) Flush(ctx context.Context) error {
	if err := i.c.event("flush"); err != nil {
		return err
	}
	return i.IndexBackend.Flush(ctx)
}

func (i *powerCutIndex) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	if err := i.c.event("ingest"); err != nil {
		return pebblepool.IngestStats{}, err
	}
	st, err := i.IndexBackend.IngestSortedSST(ctx, it, opts)
	if err != nil {
		return st, err
	}
	return st, i.c.event("ingested")
}

// reopen closes the replica and opens it again from its durable files.
func (c *powerCut) reopen(cfgFn func(*Config)) error {
	r := c.r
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
	c.dead = false

	fs := &powerCutFS{
		FileStore: r.fs,
		c:         c,
	}
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              r.clk,
		IOPool:             r.ioPool,
		ReadPool:           r.readPool,
		PartitionID:        uint32(crashPartition),
		Epoch:              uint64(crashEpoch),
		SegmentTargetBytes: 64 << 10,
		FlushThreshold:     8 << 10,
		// one worker keeps the order of the writes the same in every run.
		RecoveryWorkers: 1,
	})
	if err != nil {
		return fmt.Errorf("open coldlog: %w", err)
	}
	r.clog = clog
	if r.memPart, err = r.memPool.OpenPartition(1, crashPartition); err != nil {
		return fmt.Errorf("open index partition: %w", err)
	}
	idx := &powerCutIndex{
		IndexBackend: coldstore.NewMemBackend(r.memPart),
		c:            c,
	}
	r.idx = idx
	if r.cstore, err = coldstore.Open(coldstore.Config{
		ColdLog:          clog,
		Index:            idx,
		Clock:            r.clk,
		DirectColdLeadMS: DefaultDirectColdLeadMS,
	}); err != nil {
		return fmt.Errorf("open coldstore: %w", err)
	}
	cfg := Config{
		PartitionID:    crashPartition,
		OwnershipEpoch: crashEpoch,
		Role:           RolePrimary,
		ColdStore:      r.cstore,
		Index:          idx,
		FS:             fs,
		Clock:          r.clk,
		ReadySink:      r.sink,
	}
	cfgFn(&cfg)
	if r.part, err = Open(context.Background(), cfg); err != nil {
		return fmt.Errorf("open partition: %w", err)
	}
	return nil
}

// checkColdIndex checks that the three cold index families agree.  an order
// row without its exact row is delivered after its item is gone, and a wrong
// eligibility count makes a queue look ready or empty when it is not.
//
// scopeCancelled lists the items that a group or bulk cancel covers.  their rows
// stay until GC, and an enqueue of the same item shares their order row and
// eligibility count.  these rows are not checked.
func checkColdIndex(idx coldstore.IndexBackend, scopeCancelled map[queue.ItemKey]bool) error {
	type itemID struct {
		qid uint64
		key queue.ItemKey
		seq uint64
	}
	type due struct {
		qid uint64
		at  int64
	}
	type row struct {
		at  int64
		ref coldlog.PayloadRef
	}
	order := make(map[itemID]row)
	orderKeys := make(map[string]uint64)
	orderKey := func(qid uint64, at int64, key queue.ItemKey) string {
		return fmt.Sprintf("%d/%d/%x", qid, at, key[:])
	}
	counts := make(map[due]int)
	eligible := make(map[due]int)
	exact := make(map[itemID]row)

	it, err := idx.NewIter([]byte{coldstore.FamilyOrder}, []byte{coldstore.FamilyExactItem + 1})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for ok := it.First(); ok; ok = it.Next() {
		k := it.LogicalKey()
		switch k[0] {
		case coldstore.FamilyOrder:
			qid, at, key, err := coldstore.DecodeOrderKey(k)
			if err != nil {
				return err
			}
			v, err := coldstore.DecodeOrderVal(it.Value())
			if err != nil {
				return err
			}
			id := itemID{qid, key, v.EnqueueSeq}
			if prev, dup := order[id]; dup {
				return fmt.Errorf("item %x seq=%d has order rows at %d and %d", key[:4], v.EnqueueSeq, prev.at, at)
			}
			order[id] = row{at, v.Ref}
			orderKeys[orderKey(qid, at, key)] = v.EnqueueSeq
			counts[due{qid, at}]++
		case coldstore.FamilyEligibility:
			at, qid, err := coldstore.DecodeEligibilityKey(k)
			if err != nil {
				return err
			}
			n, _, _, err := coldstore.DecodeEligibilityVal(it.Value())
			if err != nil {
				return err
			}
			eligible[due{qid, at}] = int(n)
		case coldstore.FamilyExactItem:
			key, seq, err := coldstore.DecodeExactItemKey(k)
			if err != nil {
				return err
			}
			v, err := coldstore.DecodeExactItemVal(it.Value())
			if err != nil {
				return err
			}
			exact[itemID{v.QueueID, key, seq}] = row{v.AtMS, v.Ref}
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	for id, o := range order {
		x, ok := exact[id]
		if scopeCancelled[id.key] {
			continue
		}
		if !ok || x != o {
			return fmt.Errorf("order row q=%d item=%x seq=%d %+v has exact row %+v (found=%v)", id.qid, id.key[:4], id.seq, o, x, ok)
		}
	}
	for id, x := range exact {
		if scopeCancelled[id.key] {
			continue
		}
		if seq, ok := orderKeys[orderKey(id.qid, x.at, id.key)]; !ok || seq != id.seq {
			return fmt.Errorf("exact row q=%d item=%x seq=%d %+v has order seq=%d (found=%v)", id.qid, id.key[:4], id.seq, x, seq, ok)
		}
	}
	for d, n := range counts {
		if eligible[d] < n || (eligible[d] > n && len(scopeCancelled) == 0) {
			return fmt.Errorf("q=%d at=%d has %d order rows and eligibility count %d", d.qid, d.at, n, eligible[d])
		}
	}
	for d, n := range eligible {
		if counts[d] == 0 && len(scopeCancelled) == 0 {
			return fmt.Errorf("q=%d at=%d has no order rows and eligibility count %d", d.qid, d.at, n)
		}
	}
	return nil
}

// checkColdCounts checks each ColdCount against the cold items that are not
// leased.  queues that wait for a cancel reconcile are skipped.  the rows of
// scopeCancelled items stay in the index until a reconcile, with or without a
// place in the count.
func checkColdCounts(ctx context.Context, p *Partition, scopeCancelled map[queue.ItemKey]bool) error {
	leased := make(map[uint64]int)
	for _, e := range p.inProg.SnapshotAll() {
		if !e.IsCold {
			continue
		}
		if _, found, err := p.cold.LookupExactItem(ctx, e.QueueID, e.ItemKey, e.EnqueueSeq); err != nil {
			return err
		} else if found {
			leased[e.QueueID]++
		}
	}
	dirty := make(map[uint64]bool)
	for _, packed := range p.tracker.peekDirtyColdCancelBatch(1 << 20) {
		_, qid := unpackQID(packed)
		dirty[qid] = true
	}
	for i := range p.stripes {
		st := &p.stripes[i]
		got := make(map[uint64]int)
		st.mu.Lock()
		for qid := range st.liveQIDs {
			if _, d, ok := st.store.LookupByID(qid); ok {
				got[qid] = int(d.ColdCount())
			}
		}
		st.mu.Unlock()
		for qid, n := range got {
			if dirty[qid] {
				continue
			}
			items, err := p.cold.ScanDueOrder(ctx, qid, farFutureMS, 1<<20)
			if err != nil {
				return err
			}
			want, cancelled := len(items)-leased[qid], 0
			for _, it := range items {
				if scopeCancelled[it.ItemKey] {
					cancelled++
				}
			}
			if n < want-cancelled || (cancelled == 0 && n != want) {
				return fmt.Errorf("queue %d has ColdCount=%d and %d unleased cold items, %d of them cancelled", desc.QueueIDSeqNum(qid), n, want, cancelled)
			}
		}
	}
	return nil
}

const farFutureMS = int64(1) << 60

// crashReplay runs queue operations on one replica and keeps their WAL.
type crashReplay struct {
	t   *testing.T
	ctx context.Context
	clk *sim.SimClock
	r   *testReplica
	cut *powerCut
	log []partition.MutationEnvelope
	cfg func(*Config)
	ptr queue.PointerKey
	// scopeCancelled lists the items that a bulk cancel can cover.
	scopeCancelled map[queue.ItemKey]bool
	enqueued       []queue.ItemKey
	onEnvelope     func(partition.MutationEnvelope) error
	// beforeReplay runs before each WAL record in a replay.
	beforeReplay func(h *crashReplay)
	// steady ignores failPower, so a case also runs without a crash.
	steady bool
}

func newCrashReplay(t *testing.T, cfgFn func(*Config)) *crashReplay {
	h := &crashReplay{
		t:   t,
		ctx: context.Background(),
		clk: sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)),
		ptr: makePtr(1, 10, 1),

		scopeCancelled: make(map[queue.ItemKey]bool),
	}
	h.cfg = func(c *Config) {
		if cfgFn != nil {
			cfgFn(c)
		}
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			h.log = append(h.log, env)
			if h.onEnvelope != nil {
				return h.onEnvelope(env)
			}
			return nil
		}
	}
	h.r = newTestReplica(t, 1, h.clk, crashPartition, crashEpoch, RolePrimary, h.cfg)
	h.cut = &powerCut{
		r: h.r,
	}
	require.NoError(t, h.cut.reopen(h.cfg))
	return h
}

// failPower cuts the power at the nth write of this kind.
func (h *crashReplay) failPower(event string, n int) {
	if h.steady {
		return
	}
	h.cut.at = func(got string) bool {
		if got == event {
			n--
		}
		return n == 0
	}
}

func (h *crashReplay) enqueue(id string, inMS int64, opts ...func(*queue.EnqueueReq)) {
	h.t.Helper()
	req := queue.EnqueueReq{
		Pointer: h.ptr,
		ItemID:  []byte(id),
		GroupID: makeGroupID(h.clk.NowMS(), uint64(id[0])),
		AtMS:    h.clk.NowMS() + inMS,
		Payload: []byte(id),
	}
	for _, opt := range opts {
		opt(&req)
	}
	_, err := h.r.part.Enqueue(h.ctx, req)
	require.NoError(h.t, err)
	h.enqueued = append(h.enqueued, queue.HashItemID(req.ItemID))
}

// claim leases the only due item.
func (h *crashReplay) claim(id string) ClaimedItem {
	h.t.Helper()
	resp, err := h.r.part.ClaimBatch(h.ctx, ClaimBatchReq{
		Pointer:    h.ptr,
		MaxItems:   8,
		LeaseTTLMS: 30_000,
		ClientID:   "w",
	})
	require.NoError(h.t, err)
	require.Len(h.t, resp.Items, 1)
	require.Equal(h.t, queue.HashItemID([]byte(id)), resp.Items[0].ItemKey)
	return resp.Items[0]
}

func (h *crashReplay) requeue(it ClaimedItem, inMS int64) {
	h.t.Helper()
	require.NoError(h.t, h.r.part.Requeue(h.ctx, RequeueReq{
		ItemKey:  it.ItemKey,
		Token:    it.Token,
		NewAtMS:  h.clk.NowMS() + inMS,
		ClientID: "w",
	}))
}

func (h *crashReplay) ack(it ClaimedItem) error {
	return h.r.part.AckLease(h.ctx, AckLeaseReq{
		ItemKey:  it.ItemKey,
		Token:    it.Token,
		ClientID: "w",
	})
}

func (h *crashReplay) cancel(id string) error {
	return h.r.part.CancelItem(h.ctx, queue.CancelItemReq{
		Pointer:    h.ptr,
		ItemIDHash: queue.HashItemID([]byte(id)),
	})
}

func (h *crashReplay) mutate(id string, req queue.MutateItemByIDReq) {
	h.t.Helper()
	req.Pointer = &h.ptr
	req.ItemIDHash = queue.HashItemID([]byte(id))
	require.NoError(h.t, h.r.part.MutateItemByID(h.ctx, req))
}

// cancelRuns cancels the runs that started in this time window.
func (h *crashReplay) cancelRuns(startMS, endMS int64) {
	h.t.Helper()
	require.NoError(h.t, h.r.part.BulkCancel(h.ctx, queue.BulkCancelReq{
		GroupScope: h.ptr.Scope.L4,
		StartMS:    startMS,
		EndMS:      endMS,
	}))
	for _, key := range h.enqueued {
		h.scopeCancelled[key] = true
	}
}

func (h *crashReplay) checkpoint() {
	h.t.Helper()
	_, err := h.r.part.Checkpoint(h.ctx)
	require.NoError(h.t, err)
	require.NoError(h.t, h.r.idx.Flush(h.ctx))
}

func (h *crashReplay) flushIndex() {
	h.t.Helper()
	require.NoError(h.t, h.r.memPool.DBForGroup(1).FlushContext(h.ctx))
}

// flush makes every cold row durable ahead of the next checkpoint.
func (h *crashReplay) flush() {
	h.t.Helper()
	_, err := h.r.cstore.FlushPendingSST(h.ctx)
	require.NoError(h.t, err)
	h.flushIndex()
}

func (h *crashReplay) crash() {
	h.t.Helper()
	if !h.cut.dead {
		h.cut.cut("test")
	}
	h.cut.at = nil
	require.NoError(h.t, h.cut.reopen(h.cfg))
}

func (h *crashReplay) replay(log []partition.MutationEnvelope) {
	h.t.Helper()
	for _, env := range log {
		if h.beforeReplay != nil {
			h.beforeReplay(h)
		}
		if err := h.r.part.ApplyEnvelopeForRecovery(h.ctx, env); err != nil && !isLogicalRejectErr(err) {
			require.NoError(h.t, err)
		}
	}
}

func (h *crashReplay) checkStore() {
	h.t.Helper()
	h.flush()
	require.NoError(h.t, checkColdIndex(h.r.idx, h.scopeCancelled))
	require.NoError(h.t, checkColdCounts(h.ctx, h.r.part, h.scopeCancelled))
}

// deliver claims and acks everything that is due in the next hour.
func (h *crashReplay) deliver() []string {
	h.t.Helper()
	h.clk.Advance(time.Hour)
	_, err := h.r.part.Scavenge(h.ctx, queue.ScavengeReq{MaxItems: 64})
	require.NoError(h.t, err)
	h.clk.Advance(time.Minute)
	got := []string{}
	for _, ptr := range []queue.PointerKey{h.ptr, queue.FinalizePointer(h.ptr.Scope)} {
		for {
			resp, err := h.r.part.ClaimBatch(h.ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   8,
				LeaseTTLMS: 30_000,
				ClientID:   "w",
			})
			require.NoError(h.t, err)
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				name := string(it.Payload)
				if queue.IsFinalizePointer(ptr) {
					name = "finalize"
				}
				got = append(got, name)
				require.NoError(h.t, h.ack(it))
			}
		}
	}
	slices.Sort(got)
	return got
}

type crashReplayCase struct {
	name   string
	config func(*Config)
	// run changes the queue after the checkpoint.  the crash comes after it.
	run func(h *crashReplay)
	// beforeReplay runs before each replayed WAL record.
	beforeReplay func(h *crashReplay)
	// after runs on the recovered queue.
	after func(h *crashReplay)
	// want lists the payloads that are delivered after recovery.
	want []string
}

// runCrashReplayCase runs one case without a crash, with one crash, and with a
// second crash after each replayed WAL record.  every run must deliver want.
func runCrashReplayCase(t *testing.T, tc crashReplayCase) {
	run := func(t *testing.T, steady bool, recover func(h *crashReplay)) {
		h := newCrashReplay(t, tc.config)
		h.steady = steady
		h.beforeReplay = tc.beforeReplay
		tc.run(h)
		recover(h)
		h.checkStore()
		if tc.after != nil {
			tc.after(h)
		}
		h.checkpoint()
		h.checkStore()
		require.Equal(t, tc.want, h.deliver())
		for range 3 {
			h.checkpoint()
			_, err := h.r.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
				SealIdleAge: time.Second,
			})
			require.NoError(t, err)
			h.checkStore()
			require.Empty(t, h.deliver())
		}
		st := h.r.part.Stats()
		require.Zero(t, st.HotItems+st.ColdItems+st.InProgItems, "%+v", st)
		// an entry that stays here is never removed, because its item is gone.
		require.Empty(t, h.r.part.tracker.groupPtrs)
	}

	var records int
	t.Run("no_crash", func(t *testing.T) {
		run(t, true, func(*crashReplay) {})
	})
	t.Run("crash", func(t *testing.T) {
		run(t, false, func(h *crashReplay) {
			records = len(h.log)
			h.crash()
			h.replay(h.log)
		})
	})
	for n := range records + 1 {
		t.Run(fmt.Sprintf("crash_again_after_%d", n), func(t *testing.T) {
			run(t, false, func(h *crashReplay) {
				h.crash()
				h.replay(h.log[:n])
				h.flush()
				h.crash()
				h.replay(h.log)
			})
		})
	}
}

func smallHotHead(c *Config) {
	c.HotHeadMaxItems = 1
}

// TestCrashReplayMeetsItsOwnIndexWrites covers a cold index that is durable
// ahead of the checkpoint.  replay then applies each WAL record to rows that
// already contain its effect.
func TestCrashReplayMeetsItsOwnIndexWrites(t *testing.T) {
	const (
		soon = int64(2_000)
		far  = int64(600_000)
	)
	reclaim := func(h *crashReplay) {
		require.Positive(h.t, h.r.part.TryReclaimBytes(1<<20))
	}
	leased := func(h *crashReplay, opts ...func(*queue.EnqueueReq)) ClaimedItem {
		h.enqueue("x", 0, opts...)
		it := h.claim("x")
		h.checkpoint()
		return it
	}
	unclaim := func(h *crashReplay, it ClaimedItem) {
		require.NoError(h.t, h.r.part.UnclaimAndPark(h.ctx, queue.UnclaimAndParkReq{
			Pointer: h.ptr,
			Items: []queue.AckLeaseReq{
				{
					ItemIDHash: it.ItemKey,
					LeaseToken: it.Token.Token,
				},
			},
			ClientID: "w",
		}))
	}
	// a queue with one cold item keeps its descriptor in the checkpoint.
	withSibling := func(h *crashReplay) {
		h.enqueue("z", 2*far)
		h.checkpoint()
	}

	for _, tc := range []crashReplayCase{
		{
			name: "cancel_after_requeue_to_cold",
			run: func(h *crashReplay) {
				h.requeue(leased(h), far)
				require.NoError(h.t, h.cancel("x"))
				h.flush()
			},
			want: []string{},
		},
		{
			name: "cancel_group_after_requeue_to_cold",
			run: func(h *crashReplay) {
				it := leased(h)
				h.enqueue("z", 2*far)
				h.requeue(it, far)
				require.NoError(h.t, h.r.part.CancelGroup(h.ctx, queue.CancelGroupReq{
					GroupID: it.GroupID,
				}))
				h.flush()
			},
			want: []string{"z"},
		},
		{
			name: "cancel_pointer_after_requeue_to_cold",
			run: func(h *crashReplay) {
				h.requeue(leased(h), far)
				require.NoError(h.t, h.r.part.CancelPointer(h.ctx, h.ptr))
				h.flush()
			},
			want: []string{},
		},
		{
			name: "bulk_cancel_after_requeue_to_cold",
			run: func(h *crashReplay) {
				it := leased(h)
				h.requeue(it, far)
				h.cancelRuns(h.clk.NowMS()-1_000, h.clk.NowMS()+1_000)
				h.enqueue("z", 2*far, func(r *queue.EnqueueReq) {
					r.GroupID = makeGroupID(h.clk.NowMS()+5_000, 9)
				})
				h.flush()
			},
			want: []string{"z"},
		},
		{
			name: "ack_after_requeue_to_cold",
			run: func(h *crashReplay) {
				it := leased(h)
				h.enqueue("z", 2*far)
				h.requeue(it, far)
				h.clk.Advance(time.Duration(far+soon) * time.Millisecond)
				require.NoError(h.t, h.ack(h.claim("x")))
				h.flush()
			},
			want: []string{"z"},
		},
		{
			name: "unclaim_to_cold",
			run: func(h *crashReplay) {
				it := leased(h)
				h.enqueue("z", 2*far)
				require.NoError(h.t, h.r.part.UnclaimAndPark(h.ctx, queue.UnclaimAndParkReq{
					Pointer: h.ptr,
					Items: []queue.AckLeaseReq{
						{
							ItemIDHash: it.ItemKey,
							LeaseToken: it.Token.Token,
						},
					},
					RequeueAtMS: h.clk.NowMS() + far,
					ClientID:    "w",
				}))
				require.NoError(h.t, h.cancel("x"))
				h.flush()
			},
			want: []string{"z"},
		},
		{
			name: "enqueue_again_after_delete",
			run: func(h *crashReplay) {
				it := leased(h)
				h.enqueue("z", 2*far)
				h.requeue(it, far)
				h.mutate("x", queue.MutateItemByIDReq{
					Delete: true,
				})
				h.enqueue("x", far)
				h.flush()
			},
			want: []string{"x", "z"},
		},
		{
			name: "delete_after_requeue_to_cold",
			run: func(h *crashReplay) {
				h.requeue(leased(h), far)
				h.mutate("x", queue.MutateItemByIDReq{
					Delete: true,
				})
				h.flush()
			},
			want: []string{},
		},
		{
			name: "ack_after_unclaim_in_place",
			run: func(h *crashReplay) {
				it := leased(h)
				h.enqueue("z", 4*far)
				h.requeue(it, far)
				h.clk.Advance(time.Duration(far+soon) * time.Millisecond)
				unclaim(h, h.claim("x"))
				require.NoError(h.t, h.ack(h.claim("x")))
				h.flush()
			},
			want: []string{"z"},
		},
		{
			name: "ack_after_spill_during_replay",
			run: func(h *crashReplay) {
				h.enqueue("x", 0)
				h.enqueue("z", 4*far)
				h.checkpoint()
				h.requeue(h.claim("x"), far)
				h.clk.Advance(time.Duration(far+soon) * time.Millisecond)
				require.NoError(h.t, h.ack(h.claim("x")))
				h.flush()
			},
			beforeReplay: func(h *crashReplay) {
				h.r.part.TryReclaimBytes(1 << 20)
			},
			want: []string{"z"},
		},
		{
			name: "unclaim_in_place_after_checkpoint_of_lease",
			run: func(h *crashReplay) {
				h.enqueue("x", far)
				h.enqueue("z", 4*far)
				h.clk.Advance(time.Duration(far+soon) * time.Millisecond)
				it := h.claim("x")
				h.checkpoint()
				unclaim(h, it)
				h.requeue(h.claim("x"), far)
				h.flush()
			},
			want: []string{"x", "z"},
		},
		{
			name: "mutate_cold_item_after_ack_of_last_sibling",
			run: func(h *crashReplay) {
				h.enqueue("x", far)
				h.enqueue("y", 0)
				h.checkpoint()
				require.NoError(h.t, h.ack(h.claim("y")))
				h.mutate("x", queue.MutateItemByIDReq{
					ResetAttempt: true,
				})
				h.flush()
			},
			want: []string{"x"},
		},
		{
			name: "requeue_cold_item_after_ack_of_last_sibling",
			run: func(h *crashReplay) {
				h.enqueue("x", far)
				h.enqueue("y", 0)
				h.checkpoint()
				require.NoError(h.t, h.ack(h.claim("y")))
				h.clk.Advance(time.Duration(far+soon) * time.Millisecond)
				h.requeue(h.claim("x"), far)
				h.flush()
			},
			want: []string{"x"},
		},
		{
			name: "delete_of_cold_item_keeps_idempotency_and_finalize",
			run: func(h *crashReplay) {
				h.enqueue("x", 0, func(r *queue.EnqueueReq) {
					r.FinalizeOnEmpty = true
				})
				h.requeue(h.claim("x"), far)
				h.checkpoint()
				h.mutate("x", queue.MutateItemByIDReq{
					Delete:           true,
					IdempotencyTTLMS: 24 * 3_600_000,
				})
				h.flush()
			},
			after: func(h *crashReplay) {
				_, err := h.r.part.Enqueue(h.ctx, queue.EnqueueReq{
					Pointer: h.ptr,
					ItemID:  []byte("x"),
					AtMS:    h.clk.NowMS(),
					Payload: []byte("x"),
				})
				require.ErrorIs(h.t, err, queue.ErrIdempotentDuplicate)
			},
			want: []string{"finalize"},
		},
		{
			name: "reschedule_before_cold_ack",
			run: func(h *crashReplay) {
				h.enqueue("z", 2*far)
				h.requeue(leased(h), far)
				h.mutate("x", queue.MutateItemByIDReq{
					HasAtMS: true,
					NewAtMS: h.clk.NowMS() + far + soon,
				})
				h.clk.Advance(time.Duration(far+2*soon) * time.Millisecond)
				require.NoError(h.t, h.ack(h.claim("x")))
				h.flush()
			},
			want: []string{"z"},
		},
		{
			name: "cancel_tombstone_without_row_delete",
			run: func(h *crashReplay) {
				h.enqueue("x", far)
				h.enqueue("z", 2*far)
				h.checkpoint()
				// the tombstone is durable.  the row delete is not.
				h.cut.at = func(event string) bool {
					if event == "applied" {
						h.flushIndex()
						h.failPower("apply", 1)
					}
					return false
				}
				_ = h.cancel("x")
			},
			want: []string{"z"},
		},
		{
			name: "ack_tombstone_without_row_delete",
			run: func(h *crashReplay) {
				h.enqueue("x", far)
				h.enqueue("z", 2*far)
				h.checkpoint()
				h.clk.Advance(time.Duration(far+soon) * time.Millisecond)
				it := h.claim("x")
				h.cut.at = func(event string) bool {
					if event == "applied" {
						h.flushIndex()
						h.failPower("apply", 1)
					}
					return false
				}
				_ = h.ack(it)
			},
			want: []string{"z"},
		},
		{
			name: "spill_after_requeue",
			run: func(h *crashReplay) {
				withSibling(h)
				h.enqueue("x", 0)
				h.requeue(h.claim("x"), soon)
				reclaim(h)
				h.flush()
			},
			want: []string{"x", "z"},
		},
		{
			name:   "spill_by_enqueue_after_requeue",
			config: smallHotHead,
			run: func(h *crashReplay) {
				withSibling(h)
				h.enqueue("x", 0)
				h.requeue(h.claim("x"), soon)
				h.enqueue("a", 0)
				h.flush()
			},
			want: []string{"a", "x", "z"},
		},
		{
			name:   "scavenge_to_cold",
			config: smallHotHead,
			run: func(h *crashReplay) {
				withSibling(h)
				h.enqueue("x", 0)
				h.claim("x")
				h.enqueue("a", 0)
				h.clk.Advance(time.Minute)
				resp, err := h.r.part.Scavenge(h.ctx, queue.ScavengeReq{
					MaxItems: 8,
				})
				require.NoError(h.t, err)
				require.EqualValues(h.t, 1, resp.Requeued)
				h.flush()
			},
			want: []string{"a", "x", "z"},
		},
		{
			name: "ack_after_requeue_and_spill",
			run: func(h *crashReplay) {
				withSibling(h)
				h.enqueue("x", 0)
				h.requeue(h.claim("x"), soon)
				reclaim(h)
				h.flush()
				h.clk.Advance(time.Duration(2*soon) * time.Millisecond)
				require.NoError(h.t, h.ack(h.claim("x")))
			},
			want: []string{"z"},
		},
		{
			name: "spill_during_checkpoint",
			run: func(h *crashReplay) {
				withSibling(h)
				h.enqueue("x", 0)
				it := h.claim("x")
				// the checkpoint contains the lease.  the spill runs before the
				// checkpoint file is durable.
				moved := false
				h.cut.at = func(event string) bool {
					if event == "rename "+DefaultCheckpointFile && !moved {
						moved = true
						onOtherGoroutine(func() {
							h.requeue(it, soon)
							reclaim(h)
						})
					}
					return false
				}
				h.checkpoint()
				require.True(h.t, moved)
				h.flush()
			},
			want: []string{"x", "z"},
		},
		{
			name:   "spill_by_enqueue_during_checkpoint",
			config: smallHotHead,
			run: func(h *crashReplay) {
				withSibling(h)
				h.enqueue("x", 0)
				it := h.claim("x")
				moved := false
				h.cut.at = func(event string) bool {
					if event == "rename "+DefaultCheckpointFile && !moved {
						moved = true
						onOtherGoroutine(func() {
							h.requeue(it, soon)
							h.enqueue("a", 0)
						})
					}
					return false
				}
				h.checkpoint()
				require.True(h.t, moved)
				h.flush()
			},
			want: []string{"a", "x", "z"},
		},
		{
			name: "requeue_to_cold_with_lost_marker",
			run: func(h *crashReplay) {
				it := leased(h)
				h.requeue(it, far)
				// the rows are durable.  the rewrite marker is not.
				h.failPower("ingested", 1)
				_, _ = h.r.cstore.FlushPendingSST(h.ctx)
			},
			want: []string{"x"},
		},
		{
			name: "enqueue_again_after_bulk_cancel",
			run: func(h *crashReplay) {
				withSibling(h)
				at := h.clk.NowMS() + far
				gid := makeGroupID(h.clk.NowMS()+100, 7)
				same := func(r *queue.EnqueueReq) {
					r.AtMS = at
					r.GroupID = gid
				}
				h.enqueue("x", far, same)
				h.cancelRuns(h.clk.NowMS()+50, h.clk.NowMS()+200)
				h.enqueue("x", far, same)
				h.flush()
			},
			want: []string{"x", "z"},
		},
		{
			name: "enqueue_again_after_hot_ack",
			run: func(h *crashReplay) {
				withSibling(h)
				at := h.clk.NowMS()
				h.enqueue("x", 0)
				require.NoError(h.t, h.ack(h.claim("x")))
				h.enqueue("x", 0, func(r *queue.EnqueueReq) {
					r.AtMS = at
				})
				reclaim(h)
				h.flush()
			},
			want: []string{"x", "z"},
		},
		{
			name: "cold_enqueue_batch",
			run: func(h *crashReplay) {
				withSibling(h)
				var reqs []queue.EnqueueReq
				for _, id := range []string{"a", "b", "c"} {
					reqs = append(reqs, queue.EnqueueReq{
						Pointer: h.ptr,
						ItemID:  []byte(id),
						AtMS:    h.clk.NowMS() + far,
						Payload: []byte(id),
					})
				}
				_, err := h.r.part.EnqueueBatch(h.ctx, reqs)
				require.NoError(h.t, err)
				h.flush()
			},
			want: []string{"a", "b", "c", "z"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runCrashReplayCase(t, tc)
		})
	}
}
