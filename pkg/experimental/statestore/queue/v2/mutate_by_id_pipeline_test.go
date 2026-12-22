package queuev2

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// commitGate is a test log.  it records each staged envelope, and it can delay
// all commits so that a test controls which envelopes are in flight together.
type commitGate struct {
	stageMu sync.Mutex

	mu      sync.Mutex
	envs    []partition.MutationEnvelope
	blocked chan struct{}
}

func (g *commitGate) configure(cfg *Config) {
	cfg.StageLocker = &g.stageMu
	cfg.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
		env.Payload = bytes.Clone(env.Payload)
		g.mu.Lock()
		g.envs = append(g.envs, env)
		blocked := g.blocked
		g.mu.Unlock()
		return func(ctx context.Context) error {
			if blocked == nil {
				return nil
			}
			select {
			case <-blocked:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, false, nil
	}
}

func (g *commitGate) block() {
	g.mu.Lock()
	g.blocked = make(chan struct{})
	g.mu.Unlock()
}

func (g *commitGate) release() {
	g.mu.Lock()
	close(g.blocked)
	g.blocked = nil
	g.mu.Unlock()
}

func (g *commitGate) staged() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.envs)
}

// waitStaged reports whether n envelopes were staged before the timeout.
func (g *commitGate) waitStaged(n int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if g.staged() >= n {
			return true
		}
	}
	return g.staged() >= n
}

type byIDFixture struct {
	gate  *commitGate
	rep   *testReplica
	ptr   queue.PointerKey
	keys  []queue.ItemKey
	nowMS int64
	// token is the lease or the reservation of keys[0].
	token queue.LogicalLeaseToken
}

const byIDTestTTLMS = 10 * 60_000

func newByIDFixture(t *testing.T, seed int64, items int) *byIDFixture {
	t.Helper()
	ctx := context.Background()
	f := &byIDFixture{
		gate: &commitGate{},
		ptr:  makePtr(21, 21, 1),
	}
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	f.rep = newTestReplica(t, seed, clk, 1, 1, RolePrimary, f.gate.configure)
	nowMS := clk.NowMS()
	reqs := make([]queue.EnqueueReq, items)
	for i := range reqs {
		reqs[i] = queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  fmt.Appendf(nil, "by-id-%03d", i),
			GroupID: makeGroupID(nowMS, uint64(i+1)),
			AtMS:    nowMS + DefaultDirectColdLeadMS + 10_000 + int64(i),
			Payload: bytes.Repeat([]byte{byte('a' + i%26)}, 1536),
		}
	}
	resps, err := f.rep.part.EnqueueBatch(ctx, reqs)
	require.NoError(t, err)
	for _, r := range resps {
		f.keys = append(f.keys, r.ItemKey)
	}
	require.NoError(t, f.rep.cstore.FlushSpillBuffers(ctx))
	_, err = f.rep.cstore.FlushPendingSST(ctx)
	require.NoError(t, err)
	clk.Advance(time.Duration(DefaultDirectColdLeadMS+15_000) * time.Millisecond)
	f.nowMS = clk.NowMS()
	return f
}

func (f *byIDFixture) reserve(t *testing.T) {
	t.Helper()
	cb, err := f.rep.part.ClaimBatch(context.Background(), ClaimBatchReq{
		Pointer:     f.ptr,
		MaxItems:    1,
		LeaseTTLMS:  byIDTestTTLMS,
		Provisional: true,
		ClientID:    "w",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	require.Equal(t, f.keys[0], cb.Items[0].ItemKey)
	f.token = cb.Items[0].Token
}

func (f *byIDFixture) confirm() error {
	cr, err := f.rep.part.ConfirmLease(context.Background(), ConfirmLeaseReq{
		ItemKey:    f.keys[0],
		Token:      f.token,
		LeaseTTLMS: byIDTestTTLMS,
		ClientID:   "w",
	})
	if err == nil {
		f.token = cr.Token
	}
	return err
}

type byIDItemState struct {
	AtMS    int64
	Attempt uint32
	Leased  bool
	Payload string
}

type byIDState struct {
	Hot, Cold, InProg, Prov int64
	ColdRows                []string
	Items                   map[queue.ItemKey]byIDItemState
}

func readByIDState(t *testing.T, r *testReplica, ptr queue.PointerKey, keys []queue.ItemKey) byIDState {
	t.Helper()
	ctx := context.Background()
	stats := r.part.Stats()
	out := byIDState{
		Hot:    stats.HotItems,
		Cold:   stats.ColdItems,
		InProg: stats.InProgItems,
		Prov:   stats.ProvisionalItems,
		Items:  map[queue.ItemKey]byIDItemState{},
	}
	if qid, ok := r.part.LookupQueueID(ptr); ok {
		rows, err := r.cstore.ScanDueOrder(ctx, qid, math.MaxInt64, 1000)
		require.NoError(t, err)
		for _, row := range rows {
			out.ColdRows = append(out.ColdRows, fmt.Sprintf("%x at=%d", row.ItemKey, row.AtMS))
		}
	}
	for _, k := range keys {
		it, err := r.part.GetItem(ctx, k)
		if err != nil {
			require.ErrorIs(t, err, queue.ErrNotFound)
			continue
		}
		out.Items[k] = byIDItemState{
			AtMS:    it.AtMS,
			Attempt: it.Attempt,
			Leased:  it.InProgress,
			Payload: string(it.Payload),
		}
	}
	return out
}

// TestMutateItemByIDFollowsInFlightOpsOnSameItem overlaps a by-ID mutation or a
// cancel with another op on the same item.  the result must match the same two ops in series,
// on the primary, on a follower and after a replay of the log.
func TestMutateItemByIDFollowsInFlightOpsOnSameItem(t *testing.T) {
	ctx := context.Background()
	type opFn func(f *byIDFixture) error

	mutate := func(edit func(f *byIDFixture, req *queue.MutateItemByIDReq)) opFn {
		return func(f *byIDFixture) error {
			req := queue.MutateItemByIDReq{ItemIDHash: f.keys[0]}
			edit(f, &req)
			return f.rep.part.MutateItemByID(ctx, req)
		}
	}
	byID := map[string]opFn{
		"reschedule": mutate(func(f *byIDFixture, req *queue.MutateItemByIDReq) {
			req.HasAtMS = true
			req.NewAtMS = f.nowMS + DefaultDirectColdLeadMS + 50_000
		}),
		"reset": mutate(func(_ *byIDFixture, req *queue.MutateItemByIDReq) {
			req.ResetAttempt = true
		}),
		"delete": mutate(func(_ *byIDFixture, req *queue.MutateItemByIDReq) {
			req.Delete = true
		}),
	}
	requeue := func(f *byIDFixture) error {
		attempt := uint32(3)
		return f.rep.part.Requeue(ctx, RequeueReq{
			ItemKey:        f.keys[0],
			Token:          f.token,
			NewAtMS:        f.nowMS + DefaultDirectColdLeadMS + 30_000,
			Attempt:        &attempt,
			Payload:        bytes.Repeat([]byte("Z"), 1700),
			ReplacePayload: true,
			ClientID:       "w",
		})
	}
	ack := func(f *byIDFixture) error {
		return f.rep.part.AckLease(ctx, AckLeaseReq{
			ItemKey:  f.keys[0],
			Token:    f.token,
			ClientID: "w",
		})
	}
	extend := func(f *byIDFixture) error {
		return f.rep.part.ExtendLease(ctx, ExtendLeaseReq{
			ItemKey:       f.keys[0],
			Token:         f.token,
			NewLeaseTTLMS: 2 * byIDTestTTLMS,
			ClientID:      "w",
		})
	}
	cancel := func(f *byIDFixture) error {
		return f.rep.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: f.keys[0]})
	}
	cancelGroup := func(f *byIDFixture) error {
		return f.rep.part.CancelGroup(ctx, queue.CancelGroupReq{
			GroupID: makeGroupID(f.nowMS-DefaultDirectColdLeadMS-15_000, 1),
		})
	}
	confirm := func(f *byIDFixture) error { return f.confirm() }
	scavenge := func(f *byIDFixture) error {
		_, err := f.rep.part.Scavenge(ctx, queue.ScavengeReq{RequeueDelayMS: DefaultDirectColdLeadMS + 20_000})
		return err
	}
	unclaim := func(f *byIDFixture) error {
		return f.rep.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
			Pointer: f.ptr,
			Items: []queue.AckLeaseReq{{
				ItemIDHash:   f.keys[0],
				LeaseToken:   f.token.Token,
				LogicalToken: f.token,
			}},
			RequeueAtMS: f.nowMS + DefaultDirectColdLeadMS + 40_000,
			ClientID:    "w",
		})
	}
	late := queue.HashItemID([]byte("late"))
	enqueueLate := func(f *byIDFixture) error {
		_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  []byte("late"),
			AtMS:    f.nowMS + DefaultDirectColdLeadMS + 45_000,
			Payload: []byte("late"),
		})
		return err
	}
	cancelLate := func(f *byIDFixture) error {
		return f.rep.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: late})
	}
	expired := func(t *testing.T, f *byIDFixture) {
		f.reserve(t)
		require.NoError(t, f.confirm())
		f.rep.clk.Advance((byIDTestTTLMS + 1000) * time.Millisecond)
	}

	idle := func(*testing.T, *byIDFixture) {}
	reserved := func(t *testing.T, f *byIDFixture) { f.reserve(t) }
	leased := func(t *testing.T, f *byIDFixture) {
		f.reserve(t)
		require.NoError(t, f.confirm())
	}
	others := []struct {
		name  string
		setup func(*testing.T, *byIDFixture)
		op    opFn
	}{
		{"requeue", leased, requeue},
		{"ack", leased, ack},
		{"extend", leased, extend},
		{"confirm", reserved, confirm},
		{"cancel", idle, cancel},
		{"cancel leased", leased, cancel},
		{"cancel group", idle, cancelGroup},
		{"reschedule", idle, byID["reschedule"]},
		{"reset", idle, byID["reset"]},
		{"delete", idle, byID["delete"]},
	}

	seed := int64(9500)
	run := func(t *testing.T, setup func(*testing.T, *byIDFixture), first, second opFn) {
		seed += 10
		serial := newByIDFixture(t, seed, 4)
		setup(t, serial)
		wantFirst, wantSecond := first(serial), second(serial)

		f := newByIDFixture(t, seed+1, 4)
		setup(t, f)
		base := f.gate.staged()
		f.gate.block()
		errFirst, errSecond := make(chan error, 1), make(chan error, 1)
		go func() { errFirst <- first(f) }()
		require.True(t, f.gate.waitStaged(base+1, 5*time.Second))
		go func() { errSecond <- second(f) }()
		// an op that does not wait for the first one stages in this window.
		f.gate.waitStaged(base+2, 30*time.Millisecond)
		f.gate.release()

		require.Equal(t, fmt.Sprint(wantFirst), fmt.Sprint(<-errFirst))
		require.Equal(t, fmt.Sprint(wantSecond), fmt.Sprint(<-errSecond))
		want := readByIDState(t, serial.rep, serial.ptr, serial.keys)
		require.Equal(t, want, readByIDState(t, f.rep, f.ptr, f.keys))

		want.Prov = 0
		for name, apply := range map[string]func(*Partition, partition.MutationEnvelope) error{
			"follower": func(p *Partition, env partition.MutationEnvelope) error { return p.ApplyEnvelope(ctx, env) },
			"replay": func(p *Partition, env partition.MutationEnvelope) error {
				return p.ApplyEnvelopeForRecovery(ctx, env)
			},
		} {
			rep := newTestReplica(t, seed+2, f.rep.clk, 1, 1, RoleFollower, nil)
			for _, env := range f.gate.envs {
				require.NoError(t, apply(rep.part, env), name)
			}
			rep.part.SetRole(RolePrimary)
			require.Equal(t, want, readByIDState(t, rep, f.ptr, f.keys), name)
		}
	}
	for _, o := range others {
		for _, name := range []string{"reschedule", "reset", "delete"} {
			t.Run(o.name+" then "+name, func(t *testing.T) { run(t, o.setup, o.op, byID[name]) })
			t.Run(name+" then "+o.name, func(t *testing.T) { run(t, o.setup, byID[name], o.op) })
		}
		t.Run(o.name+" then cancel", func(t *testing.T) { run(t, o.setup, o.op, cancel) })
	}
	t.Run("scavenge then cancel", func(t *testing.T) { run(t, expired, scavenge, cancel) })
	t.Run("unclaim then cancel", func(t *testing.T) { run(t, leased, unclaim, cancel) })
	t.Run("enqueue then cancel", func(t *testing.T) { run(t, idle, enqueueLate, cancelLate) })
}

// TestMutateItemByIDSharesCommits verifies that by-ID mutations of different
// items, and other ops, stage while an earlier mutation waits for its commit.
// if each one waited, every by-ID mutation would cost one full commit.
func TestMutateItemByIDSharesCommits(t *testing.T) {
	ctx := context.Background()
	const items = 16
	f := newByIDFixture(t, 9901, items)
	f.reserve(t)
	require.NoError(t, f.confirm())
	base := f.gate.staged()
	f.gate.block()

	errs := make(chan error, items+1)
	for i := 1; i < items; i++ {
		go func() {
			req := queue.MutateItemByIDReq{ItemIDHash: f.keys[i]}
			switch i % 3 {
			case 0:
				req.ResetAttempt = true
			case 1:
				req.HasAtMS, req.NewAtMS = true, f.nowMS+DefaultDirectColdLeadMS+int64(i)
			case 2:
				req.Delete = true
			}
			errs <- f.rep.part.MutateItemByID(ctx, req)
		}()
	}
	go func() {
		errs <- f.rep.part.AckLease(ctx, AckLeaseReq{
			ItemKey:  f.keys[0],
			Token:    f.token,
			ClientID: "w",
		})
	}()
	go func() {
		_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  []byte("other"),
			AtMS:    f.nowMS,
		})
		errs <- err
	}()
	// no commit finishes before the release, so all of these share one commit.
	shared := f.gate.waitStaged(base+items+1, 5*time.Second)
	inFlight := f.gate.staged() - base
	f.gate.release()
	for range items + 1 {
		require.NoError(t, <-errs)
	}
	require.True(t, shared, "only %d of %d envelopes were in flight together", inFlight, items+1)
}

// TestMutateItemByIDConflictWait verifies the wait for an op on the same item.
// it must not block other items, it must end when the context ends, and it must
// end when the partition stops being the primary.
func TestMutateItemByIDConflictWait(t *testing.T) {
	reset := func(ctx context.Context, f *byIDFixture, i int) error {
		return f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   f.keys[i],
			ResetAttempt: true,
		})
	}
	ctx := context.Background()
	f := newByIDFixture(t, 9911, 3)
	base := f.gate.staged()
	f.gate.block()
	first, other, waiter := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { first <- reset(ctx, f, 0) }()
	require.True(t, f.gate.waitStaged(base+1, 5*time.Second))

	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	require.ErrorIs(t, reset(short, f, 0), context.DeadlineExceeded)

	go func() { waiter <- reset(ctx, f, 0) }()
	// the waiter must reach its wait before the op on the other item starts.
	time.Sleep(20 * time.Millisecond)
	go func() { other <- reset(ctx, f, 1) }()
	require.True(t, f.gate.waitStaged(base+2, 5*time.Second), "a different item waited")
	require.False(t, f.gate.waitStaged(base+3, 20*time.Millisecond), "the same item did not wait")

	// an op that is out of time when it gets the stage lock must not stage.
	f.gate.stageMu.Lock()
	expired, cancel := context.WithCancel(ctx)
	late := make(chan error, 1)
	go func() {
		late <- f.rep.part.CancelGroup(expired, queue.CancelGroupReq{GroupID: makeGroupID(f.nowMS, 99)})
	}()
	time.Sleep(5 * time.Millisecond)
	cancel()
	f.gate.stageMu.Unlock()
	require.ErrorIs(t, <-late, context.Canceled)
	require.Equal(t, base+2, f.gate.staged())

	f.rep.part.SetRole(RoleFollower)
	require.ErrorIs(t, <-waiter, ErrNotPrimary)
	f.gate.release()
	<-first
	<-other
}

// TestMutateItemByIDDropsLateReservation reserves a hot item after the mutation
// starts to apply and before it takes the stripe lock.  if the reservation stays,
// ConfirmLease leases the item at the place that the mutation removed it from.
func TestMutateItemByIDDropsLateReservation(t *testing.T) {
	ctx := context.Background()
	for _, del := range []bool{false, true} {
		t.Run(fmt.Sprintf("delete=%v", del), func(t *testing.T) {
			f := newByIDFixture(t, 9921, 3)
			p, key := f.rep.part, f.keys[0]
			// a due time in the past moves the item to the hot tier.
			require.NoError(t, p.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: key,
				HasAtMS:    true,
				NewAtMS:    f.nowMS - 1000,
			}))
			require.Equal(t, int64(1), p.Stats().HotItems)

			base := f.gate.staged()
			f.gate.block()
			mutated := make(chan error, 1)
			go func() {
				mutated <- p.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: key,
					HasAtMS:    !del,
					NewAtMS:    f.nowMS + DefaultDirectColdLeadMS + 50_000,
					Delete:     del,
				})
			}()
			require.True(t, f.gate.waitStaged(base+1, 5*time.Second))
			st := &p.stripes[f.ptr.StripeIndex()]
			st.mu.Lock()
			f.gate.release()
			// the apply now waits for st.mu.  ClaimBatch reserves under this lock.
			time.Sleep(20 * time.Millisecond)
			h, d, ok := st.store.LookupByPointer(f.ptr)
			require.True(t, ok)
			tok, reserved, err := p.prov.ReserveIf(p.partID, p.ownershipEpoch, nil, provEntry{
				QueueID:          d.QueueID(),
				Pointer:          f.ptr,
				ItemKey:          key,
				EnqueueSeq:       1,
				AtMS:             f.nowMS - 1000,
				LeaseExpiresAtMS: f.nowMS + byIDTestTTLMS,
			})
			if reserved {
				_, _ = st.store.AddProvisional(h, 1)
			}
			st.mu.Unlock()
			require.NoError(t, err)
			require.True(t, reserved)
			require.NoError(t, <-mutated)

			f.token = tok
			require.ErrorIs(t, f.confirm(), queue.ErrInvalidLease)
			got := readByIDState(t, f.rep, f.ptr, f.keys)
			require.Zero(t, got.Prov)
			require.Len(t, got.ColdRows, int(got.Cold))
		})
	}
}

// TestCancelItemCountsWithOtherOpsInFlight cancels a cold item while an op on a
// different item waits for its commit.  the cancel must still lower ColdCount.
func TestCancelItemCountsWithOtherOpsInFlight(t *testing.T) {
	ctx := context.Background()
	f := newByIDFixture(t, 9931, 3)
	base := f.gate.staged()
	f.gate.block()
	errs := make(chan error, 2)
	go func() {
		errs <- f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   f.keys[1],
			ResetAttempt: true,
		})
	}()
	require.True(t, f.gate.waitStaged(base+1, 5*time.Second))
	go func() { errs <- f.rep.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: f.keys[0]}) }()
	require.True(t, f.gate.waitStaged(base+2, 5*time.Second))
	f.gate.release()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)

	got := readByIDState(t, f.rep, f.ptr, f.keys)
	require.Equal(t, int64(2), got.Hot+got.Cold)
	require.Len(t, got.Items, 2)
}

// TestCancelItemBehindUncertainCommit cancels an item while an earlier op on it
// has an unknown outcome.  the cancel must end with its context and must write no
// record.  it must finish when the earlier record commits.
func TestCancelItemBehindUncertainCommit(t *testing.T) {
	ctx := context.Background()
	f := newByIDFixture(t, 9941, 3)
	f.reserve(t)
	require.NoError(t, f.confirm())
	p, base := f.rep.part, f.gate.staged()
	cancel := func(ctx context.Context) error {
		return p.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: f.keys[0]})
	}
	f.gate.block()
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	require.ErrorIs(t, p.Requeue(short, RequeueReq{
		ItemKey:  f.keys[0],
		Token:    f.token,
		NewAtMS:  f.nowMS + DefaultDirectColdLeadMS + 50_000,
		ClientID: "w",
	}), context.DeadlineExceeded)
	require.Equal(t, base+1, f.gate.staged())

	short, stop = context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	require.ErrorIs(t, cancel(short), context.DeadlineExceeded)
	require.Equal(t, base+1, f.gate.staged())

	done := make(chan error, 1)
	go func() { done <- cancel(ctx) }()
	time.Sleep(10 * time.Millisecond)
	f.gate.release()
	seq, err := f.gate.envs[base].LastSeq()
	require.NoError(t, err)
	applied, err := p.ApplyCommittedBySeq(ctx, seq, 0)
	require.NoError(t, err)
	require.True(t, applied)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the cancel did not finish after the earlier record committed")
	}
	got := readByIDState(t, f.rep, f.ptr, f.keys)
	require.Equal(t, int64(2), got.Hot+got.Cold)
	require.Len(t, got.ColdRows, int(got.Cold))
}

// TestCancelLeasedItemDoesNotWait cancels a leased item while a heartbeat of its
// worker and an op on a different item wait for their commits.
func TestCancelLeasedItemDoesNotWait(t *testing.T) {
	ctx := context.Background()
	f := newByIDFixture(t, 9951, 3)
	f.reserve(t)
	require.NoError(t, f.confirm())
	base := f.gate.staged()
	f.gate.block()
	errs := make(chan error, 3)
	go func() {
		errs <- f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   f.keys[1],
			ResetAttempt: true,
		})
	}()
	go func() {
		errs <- f.rep.part.ExtendLease(ctx, ExtendLeaseReq{
			ItemKey:       f.keys[0],
			Token:         f.token,
			NewLeaseTTLMS: byIDTestTTLMS,
			ClientID:      "w",
		})
	}()
	require.True(t, f.gate.waitStaged(base+2, 5*time.Second))
	go func() { errs <- f.rep.part.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: f.keys[0]}) }()
	require.True(t, f.gate.waitStaged(base+3, 5*time.Second), "the cancel waited")
	f.gate.release()
	for range 3 {
		require.NoError(t, <-errs)
	}
	require.Zero(t, f.rep.part.Stats().InProgItems)
}
