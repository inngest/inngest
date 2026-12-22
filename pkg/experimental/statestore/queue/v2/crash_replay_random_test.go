package queuev2

import (
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func crashReplayEnv(name string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return fallback
}

// TestCrashReplayRandom compares a queue that loses power at random writes with
// a follower that never does.  both apply the same WAL.
//
// QUEUE_CRASH_SEEDS, QUEUE_CRASH_FROM and QUEUE_CRASH_STEPS select a longer run.
// QUEUE_CRASH_OFF runs the same operations without power loss.
func TestCrashReplayRandom(t *testing.T) {
	seeds, steps := 24, 400
	if lockrank.Enabled {
		// the lock order checks make a seed about 100 times slower.
		seeds, steps = 3, 80
	}
	from := crashReplayEnv("QUEUE_CRASH_FROM", 1)
	seeds = crashReplayEnv("QUEUE_CRASH_SEEDS", seeds)
	steps = crashReplayEnv("QUEUE_CRASH_STEPS", steps)
	for seed := from; seed < from+seeds; seed++ {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			w := newCrashWorld(t, int64(seed))
			defer func() {
				t.Logf("mode=%d crashes=%d records=%d", w.h.cut.mode, w.crashes, len(w.h.log))
			}()
			for step := range steps {
				w.step(step)
			}
			w.finish()
		})
	}
}

type crashLease struct {
	key         queue.ItemKey
	token       queue.LogicalLeaseToken
	groupID     [16]byte
	atMS        int64
	provisional bool
}

type crashWorld struct {
	h       *crashReplay
	ref     *testReplica
	rng     *rand.Rand
	label   string
	crashes int
	// untilCut counts the writes before the next power loss.  zero is none.
	untilCut int
	// inCheckpoint runs once, before the checkpoint file replaces the old one.
	inCheckpoint func()
	// reclaimed is the last WAL sequence that replay cannot read.
	reclaimed partition.PartitionSeq
	// scopeCancels adds group and bulk cancels.  they leave rows of cancelled
	// items in the index, so the other half of the seeds has stricter checks.
	scopeCancels bool
	ptrs         []queue.PointerKey
	groups       [][16]byte
	reqs         []queue.EnqueueReq
	leases       []crashLease
	ids          int
}

func newCrashWorld(t *testing.T, seed int64) *crashWorld {
	w := &crashWorld{
		rng:          rand.New(rand.NewSource(seed)),
		scopeCancels: seed%2 == 0,
		ptrs: []queue.PointerKey{
			makePtr(1, 10, 1),
			makePtr(1, 10, 2),
			makePtr(1, 20, 3),
		},
	}
	leaseTTL := func(c *Config) {
		c.DefaultLeaseTTLMS = 4_000
		c.DefaultProvisionalTTLMS = 1_500
	}
	w.h = newCrashReplay(t, func(c *Config) {
		leaseTTL(c)
		c.ArenaMaxBytes = 24 << 10
		c.HotHeadMaxItems = 8
	})
	w.ref = newTestReplica(t, seed+1_000, w.h.clk, crashPartition, crashEpoch, RoleFollower, func(c *Config) {
		leaseTTL(c)
		c.ArenaMaxBytes = 256 << 20
		c.HotHeadMaxItems = 4096
	})
	w.h.onEnvelope = func(env partition.MutationEnvelope) error {
		require.NoError(t, w.ref.part.ApplyEnvelope(w.h.ctx, env), w.label)
		return nil
	}
	w.h.cut.mode = []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}[seed%3]
	w.arm()
	return w
}

// arm selects the write that loses power.
func (w *crashWorld) arm() {
	w.untilCut = 1 + w.rng.Intn(120)
	if os.Getenv("QUEUE_CRASH_OFF") != "" {
		w.untilCut = 0
	}
	// an index flush covers all partitions of a group, so it can run after any
	// index write.
	flushOneIn := []int{0, 3, 20}[w.rng.Intn(3)]
	w.h.cut.at = func(event string) bool {
		if fn := w.inCheckpoint; fn != nil && event == "rename "+DefaultCheckpointFile {
			w.inCheckpoint = nil
			onOtherGoroutine(fn)
			if w.h.cut.dead {
				return false
			}
		}
		if event == "applied" && flushOneIn > 0 && w.rng.Intn(flushOneIn) == 0 {
			w.h.flushIndex()
		}
		if w.untilCut == 0 {
			return false
		}
		w.untilCut--
		return w.untilCut == 0
	}
}

// quiet runs fn without power loss.
func (w *crashWorld) quiet(fn func()) {
	at := w.h.cut.at
	w.h.cut.at = nil
	fn()
	w.h.cut.at = at
}

func (w *crashWorld) payload(tag string) []byte {
	switch x := w.rng.Intn(100); {
	case x < 3:
		return makeRealisticPayload(w.rng, tag, 29_000, 30_000)
	case x < 12:
		return makeRealisticPayload(w.rng, tag, 7_000, 7_400)
	default:
		return makeRealisticPayload(w.rng, tag, 1_000, 1_600)
	}
}

func (w *crashWorld) newRequest(groupID [16]byte, inMS int64) queue.EnqueueReq {
	w.ids++
	return queue.EnqueueReq{
		Pointer: w.ptrs[w.rng.Intn(len(w.ptrs))],
		ItemID:  fmt.Appendf(nil, "i%d", w.ids),
		GroupID: groupID,
		AtMS:    w.h.clk.NowMS() + inMS,
		Payload: w.payload(fmt.Sprintf("p%d:", w.ids)),
	}
}

func (w *crashWorld) coveredByCancel(match func(queue.EnqueueReq) bool) {
	for _, req := range w.reqs {
		if match(req) {
			w.h.scopeCancelled[queue.HashItemID(req.ItemID)] = true
		}
	}
}

func (w *crashWorld) step(step int) {
	what, err := w.operation(w.rng.Intn(100))
	w.label = fmt.Sprintf("step %d %s", step, what)
	if w.h.cut.dead {
		w.recover()
		w.quiet(w.compare)
		return
	}
	if err != nil && !isLogicalRejectErr(err) {
		w.h.t.Fatalf("%s: %v", w.label, err)
	}
	if step%5 == 0 {
		w.quiet(w.compare)
	}
}

// operation runs one queue or maintenance operation.
func (w *crashWorld) operation(n int) (string, error) {
	var (
		ctx  = w.h.ctx
		part = w.h.r.part
		cold = w.h.r.cstore
		clk  = w.h.clk
		rng  = w.rng
	)
	takeLease := func() (crashLease, bool) {
		if len(w.leases) == 0 {
			return crashLease{}, false
		}
		i := rng.Intn(len(w.leases))
		l := w.leases[i]
		if l.provisional {
			return crashLease{}, false
		}
		w.leases = slices.Delete(w.leases, i, i+1)
		return l, true
	}
	backoff := func(l crashLease) int64 {
		switch rng.Intn(6) {
		case 0:
			return l.atMS
		case 1, 2:
			return clk.NowMS() + 95_000
		default:
			return clk.NowMS() + 1_000 + int64(rng.Intn(4_000))
		}
	}

	switch {
	case n < 26:
		var reqs []queue.EnqueueReq
		for range 1 + rng.Intn(3) {
			gid := makeGroupID(clk.NowMS(), uint64(w.ids+1))
			if len(w.groups) > 0 && rng.Intn(3) == 0 {
				gid = w.groups[rng.Intn(len(w.groups))]
			} else {
				w.groups = append(w.groups, gid)
			}
			inMS := int64(rng.Intn(2_000))
			if rng.Intn(2) == 0 {
				inMS = 90_000 + int64(rng.Intn(30_000))
			}
			req := w.newRequest(gid, inMS)
			req.FinalizeOnEmpty = rng.Intn(4) == 0
			reqs = append(reqs, req)
		}
		w.reqs = append(w.reqs, reqs...)
		if len(reqs) == 1 {
			_, err := part.Enqueue(ctx, reqs[0])
			return "enqueue", err
		}
		_, err := part.EnqueueBatch(ctx, reqs)
		return "enqueue batch", err

	case n < 32 && len(w.reqs) > 0:
		_, err := part.Enqueue(ctx, w.reqs[rng.Intn(len(w.reqs))])
		return "enqueue again", err

	case n < 47:
		resp, err := part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     w.ptrs[rng.Intn(len(w.ptrs))],
			MaxItems:    1 + rng.Intn(6),
			LookaheadMS: 3_000,
			LeaseTTLMS:  4_000,
			Provisional: rng.Intn(4) == 0,
			ClientID:    "w",
		})
		for _, it := range resp.Items {
			w.leases = append(w.leases, crashLease{
				key:         it.ItemKey,
				token:       it.Token,
				groupID:     it.GroupID,
				atMS:        it.AtMS,
				provisional: it.Provisional,
			})
		}
		return "claim", err

	case n < 52 && len(w.leases) > 0:
		i := rng.Intn(len(w.leases))
		l := w.leases[i]
		if !l.provisional {
			_ = part.ExtendLease(ctx, ExtendLeaseReq{
				ItemKey:       l.key,
				Token:         l.token,
				NewLeaseTTLMS: 5_000,
				ClientID:      "w",
			})
			return "extend", nil
		}
		resp, err := part.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemKey:    l.key,
			Token:      l.token,
			LeaseTTLMS: 4_000,
			ClientID:   "w",
		})
		if err != nil {
			w.leases = slices.Delete(w.leases, i, i+1)
		} else {
			w.leases[i].provisional = false
			w.leases[i].token = resp.Token
		}
		return "confirm", nil

	case n < 61:
		l, ok := takeLease()
		if !ok {
			return "requeue", nil
		}
		req := RequeueReq{
			ItemKey:  l.key,
			Token:    l.token,
			NewAtMS:  backoff(l),
			ClientID: "w",
		}
		if rng.Intn(3) > 0 {
			req.ReplacePayload = true
			req.Payload = w.payload("requeued:")
		}
		_ = part.Requeue(ctx, req)
		return "requeue", nil

	case n < 63:
		l, ok := takeLease()
		if !ok {
			return "unclaim", nil
		}
		for _, req := range w.reqs {
			if queue.HashItemID(req.ItemID) != l.key {
				continue
			}
			_ = part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer: req.Pointer,
				Items: []queue.AckLeaseReq{
					{
						ItemIDHash: l.key,
						LeaseToken: l.token.Token,
					},
				},
				RequeueAtMS: backoff(l),
				ClientID:    "w",
			})
			break
		}
		return "unclaim", nil

	case n < 72:
		l, ok := takeLease()
		if !ok {
			return "ack", nil
		}
		ack := AckLeaseReq{
			ItemKey:  l.key,
			Token:    l.token,
			ClientID: "w",
		}
		if rng.Intn(2) == 0 {
			ack.IdempotencyTTLMS = int64(rng.Intn(2)) * 60_000
			_ = part.AckLease(ctx, ack)
			return "ack", nil
		}
		next := w.newRequest(l.groupID, int64(rng.Intn(1_500)))
		w.reqs = append(w.reqs, next)
		_, _ = part.CommitLease(ctx, CommitLeaseReq{
			Ack:  ack,
			Next: []queue.EnqueueReq{next},
		})
		return "commit lease", nil

	case n < 77:
		advance := 800 + rng.Intn(3_000)
		if rng.Intn(8) == 0 {
			advance = 95_000
		}
		clk.Advance(time.Duration(advance) * time.Millisecond)
		_, err := part.Scavenge(ctx, queue.ScavengeReq{
			MaxItems: 32,
		})
		return "scavenge", err

	case n < 81 && len(w.reqs) > 0:
		req := w.reqs[rng.Intn(len(w.reqs))]
		mut := queue.MutateItemByIDReq{
			Pointer:    &req.Pointer,
			ItemIDHash: queue.HashItemID(req.ItemID),
		}
		switch rng.Intn(4) {
		case 0:
			mut.ResetAttempt = true
		case 1:
			mut.HasAtMS = true
			mut.NewAtMS = clk.NowMS() + int64(rng.Intn(100_000))
		case 2:
			mut.Delete = true
			mut.IdempotencyTTLMS = 60_000
		default:
			mut.Delete = true
		}
		_ = part.MutateItemByID(ctx, mut)
		return "mutate", nil

	case n < 85 && len(w.reqs) > 0:
		req := w.reqs[rng.Intn(len(w.reqs))]
		kind := rng.Intn(8)
		if !w.scopeCancels {
			kind = 7
		}
		switch kind {
		case 0:
			w.coveredByCancel(func(r queue.EnqueueReq) bool {
				return r.GroupID == req.GroupID
			})
			_ = part.CancelGroup(ctx, queue.CancelGroupReq{
				GroupID: req.GroupID,
			})
			return "cancel group", nil
		case 1, 2:
			startMS, endMS := clk.NowMS()-4_000, clk.NowMS()-1_000
			w.coveredByCancel(func(r queue.EnqueueReq) bool {
				createdMS := groupTimestampMS(r.GroupID)
				return r.Pointer.Scope.L4 == req.Pointer.Scope.L4 && createdMS >= startMS && createdMS <= endMS
			})
			_ = part.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: req.Pointer.Scope.L4,
				StartMS:    startMS,
				EndMS:      endMS,
			})
			return "bulk cancel", nil
		default:
			_ = part.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    req.Pointer,
				ItemIDHash: queue.HashItemID(req.ItemID),
				GroupID:    req.GroupID,
			})
			return "cancel", nil
		}

	case n < 90:
		if rng.Intn(3) == 0 {
			w.inCheckpoint = func() {
				for range 1 + rng.Intn(4) {
					_, _ = w.operation(rng.Intn(72))
				}
				w.h.r.part.TryReclaimBytes(8 << 10)
			}
		}
		_, err := part.Checkpoint(ctx)
		w.inCheckpoint = nil
		if err == nil && !w.h.cut.dead {
			err = w.h.r.idx.Flush(ctx)
		}
		if err == nil {
			w.reclaimWAL()
		}
		return "checkpoint", err

	case n < 96:
		st, err := cold.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			SealIdleAge:       time.Duration(rng.Intn(3)) * time.Second,
			DeferFlush:        rng.Intn(3) > 0,
			RelocateLiveRatio: 0.25 + 0.5*float64(rng.Intn(2)),
		})
		if err == nil && st.NeedsFlush {
			tok, berr := cold.BeginExternalFlush(ctx)
			if berr != nil {
				return "gc", berr
			}
			err = w.h.r.idx.Flush(ctx)
			cold.EndExternalFlush(tok, err)
			if err == nil {
				_, err = cold.FinalizeRecycledSegments(ctx)
			}
		}
		if err == nil {
			w.reclaimWAL()
		}
		return "gc", err

	case n < 98:
		_, err := cold.FlushPendingSST(ctx)
		return "flush", err

	default:
		part.TryReclaimBytes(8 << 10)
		return "spill", nil
	}
}

// reclaimWAL drops the WAL that the partition no longer needs.
func (w *crashWorld) reclaimWAL() {
	if w.h.cut.dead {
		return
	}
	seq := w.h.r.part.AppliedSeq()
	if floor := w.h.r.part.WALReclaimFloor(); floor > 0 {
		seq = min(seq, partition.PartitionSeq(floor-1))
	}
	w.reclaimed = max(w.reclaimed, seq)
	// recovery deletes the cold rows of items enqueued after the checkpoint.
	// an item is lost if the WAL no longer contains its enqueue.
	for key, it := range w.items(w.ref.part) {
		if it.seq > uint64(w.h.r.part.CheckpointSeq()) {
			require.Greater(w.h.t, it.seq, uint64(w.reclaimed), "%s: the WAL of item %x is gone", w.label, key[:4])
		}
	}
}

func (w *crashWorld) recover() {
	t := w.h.t
	at := w.h.cut.at
	for try := 0; ; try++ {
		w.crashes++
		where := w.h.cut.last
		w.untilCut = 0
		if try < 3 && w.rng.Intn(3) == 0 {
			w.untilCut = 1 + w.rng.Intn(25)
		}
		w.h.cut.at = at
		err := w.h.cut.reopen(w.h.cfg)
		for _, env := range w.h.log {
			if err != nil || w.h.cut.dead {
				break
			}
			if last, _ := env.LastSeq(); last <= w.reclaimed {
				continue
			}
			err = w.h.r.part.ApplyEnvelopeForRecovery(w.h.ctx, env)
			if err != nil && isLogicalRejectErr(err) {
				err = nil
			}
		}
		if w.h.cut.dead {
			continue
		}
		require.NoError(t, err, "%s: recovery after power loss at %q", w.label, where)
		w.label += fmt.Sprintf(" power loss at %q", where)
		break
	}
	if len(w.h.log) > 0 {
		last, _ := w.h.log[len(w.h.log)-1].LastSeq()
		require.Equal(t, last, w.h.r.part.AppliedSeq(), w.label)
	}
	w.leases = slices.DeleteFunc(w.leases, func(l crashLease) bool {
		return l.provisional
	})
	w.arm()
}

type crashItem struct {
	ptr     queue.PointerKey
	atMS    int64
	seq     uint64
	attempt uint32
	payload string
}

// items returns every item that the partition can still deliver.
func (w *crashWorld) items(p *Partition) map[queue.ItemKey]crashItem {
	role := p.Role()
	p.SetRole(RolePrimary)
	defer p.SetRole(role)
	out := make(map[queue.ItemKey]crashItem)
	for _, req := range w.reqs {
		it, err := p.GetItem(w.h.ctx, queue.HashItemID(req.ItemID))
		if errors.Is(err, queue.ErrNotFound) || errors.Is(err, queue.ErrCanceled) {
			continue
		}
		require.NoError(w.h.t, err, w.label)
		out[it.ItemIDHash] = crashItem{
			ptr:     it.Pointer,
			atMS:    it.AtMS,
			seq:     it.EnqueueLSN,
			attempt: it.Attempt,
			payload: string(it.Payload),
		}
	}
	return out
}

func (w *crashWorld) compare() {
	t := w.h.t
	t.Helper()
	want, got := w.items(w.ref.part), w.items(w.h.r.part)
	for key, it := range want {
		have, ok := got[key]
		require.True(t, ok, "%s: item %x is missing", w.label, key[:4])
		require.True(t, it == have, "%s: item %x differs, want at=%d seq=%d attempt=%d, got at=%d seq=%d attempt=%d", w.label, key[:4], it.atMS, it.seq, it.attempt, have.atMS, have.seq, have.attempt)
	}
	for key := range got {
		_, ok := want[key]
		require.True(t, ok, "%s: item %x is extra", w.label, key[:4])
	}

	type lease struct {
		token queue.LogicalLeaseToken
		item  crashItem
	}
	leases := func(p *Partition) map[queue.ItemKey]lease {
		out := make(map[queue.ItemKey]lease)
		for _, e := range p.inProg.SnapshotAll() {
			out[e.ItemKey] = lease{
				token: e.Token,
				item: crashItem{
					ptr:     e.Pointer,
					atMS:    e.AtMS,
					seq:     e.EnqueueSeq,
					attempt: e.Attempt,
				},
			}
		}
		return out
	}
	require.True(t, maps.Equal(leases(w.ref.part), leases(w.h.r.part)), "%s: leases differ", w.label)
	require.NoError(t, checkColdIndex(w.h.r.idx, w.h.scopeCancelled), w.label)
	require.NoError(t, checkColdCounts(w.h.ctx, w.h.r.part, w.h.scopeCancelled), w.label)
}

// finish delivers every item on both queues and compares them.
func (w *crashWorld) finish() {
	t, ctx := w.h.t, w.h.ctx
	w.label = "drain"
	w.h.cut.at = nil
	w.compare()
	w.h.onEnvelope = nil
	w.ref.part.SetRole(RolePrimary)
	w.h.clk.Advance(10 * time.Minute)
	ptrs := append(slices.Clone(w.ptrs), queue.FinalizePointer(w.ptrs[0].Scope), queue.FinalizePointer(w.ptrs[2].Scope))
	want := drainAllPointers(t, ctx, w.ref.part, ptrs)
	got := drainAllPointers(t, ctx, w.h.r.part, ptrs)
	for _, ptr := range ptrs {
		require.Equal(t, len(want[ptr]), len(got[ptr]), "delivered items")
		for i, rec := range want[ptr] {
			have := got[ptr][i]
			require.True(t, rec.itemKey == have.itemKey && rec.attempt == have.attempt && string(rec.payload) == string(have.payload),
				"delivery %d is %x, want %x", i, have.itemKey[:4], rec.itemKey[:4])
		}
	}
	for range 4 {
		w.h.clk.Advance(12 * time.Second)
		_, err := w.h.r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			SealIdleAge: time.Second,
		})
		require.NoError(t, err)
		_, err = w.h.r.part.Checkpoint(ctx)
		require.NoError(t, err)
	}
	require.Zero(t, w.h.r.part.WALReclaimFloor())
	for ptr, recs := range drainAllPointers(t, ctx, w.h.r.part, ptrs) {
		require.Zero(t, len(recs), "items came back on %x", ptr.KeyHash)
	}
	require.NoError(t, checkColdIndex(w.h.r.idx, w.h.scopeCancelled))
	st := w.h.r.part.Stats()
	require.Zero(t, st.HotItems+st.ColdItems+st.InProgItems, "%+v", st)
}
