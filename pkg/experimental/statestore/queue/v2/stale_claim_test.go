package queuev2

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// interruptLocker runs before once, just before it takes the stage lock.  a
// direct claim has selected its jobs at that point and has not staged them.
type interruptLocker struct {
	mu     sync.Mutex
	before func()
}

func (l *interruptLocker) Lock() {
	if f := l.before; f != nil {
		l.before = nil
		f()
	}
	l.mu.Lock()
}

func (l *interruptLocker) Unlock() { l.mu.Unlock() }

// interruptReadCtx runs before once, when a claim reads its first cold payload.
// a claim has scanned the index at that point and has not reserved the jobs.
type interruptReadCtx struct {
	context.Context
	before func()
}

func (c *interruptReadCtx) Value(key any) any {
	if f := c.before; f != nil {
		c.before = nil
		f()
	}
	return c.Context.Value(key)
}

type staleClaimFixture struct {
	rep  *testReplica
	lock *interruptLocker
	ptr  queue.PointerKey
	gate *commitGate
	clk  *sim.SimClock
}

// newStaleClaimFixture enqueues jobs that are all due.  the first cold ones are
// in cold storage and the others are in memory.  lateCold makes the jobs in
// memory due first.
func newStaleClaimFixture(t *testing.T, cold, hot int, lateCold bool) *staleClaimFixture {
	t.Helper()
	ctx := context.Background()
	f := &staleClaimFixture{
		lock: &interruptLocker{},
		ptr:  makePtr(31, 31, 1),
		gate: &commitGate{},
	}
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	f.clk = clk
	f.rep = newTestReplica(t, 7, clk, 1, 1, RolePrimary, func(cfg *Config) {
		f.gate.configure(cfg)
		cfg.StageLocker = f.lock
		cfg.DefaultLeaseTTLMS = 3_600_000
		cfg.DefaultProvisionalTTLMS = 3_600_000
	})
	enqueue := func(i int, atMS int64) {
		_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  fmt.Appendf(nil, "stale-%03d", i),
			GroupID: makeGroupID(clk.NowMS(), uint64(i+1)),
			AtMS:    atMS,
			Payload: bytes.Repeat([]byte{byte('a' + i)}, 256),
		})
		require.NoError(t, err)
	}
	for i := range cold {
		enqueue(i, clk.NowMS()+DefaultDirectColdLeadMS+10_000+int64(i))
	}
	require.NoError(t, f.rep.cstore.FlushSpillBuffers(ctx))
	_, err := f.rep.cstore.FlushPendingSST(ctx)
	require.NoError(t, err)
	clk.Advance(time.Duration(DefaultDirectColdLeadMS+15_000) * time.Millisecond)
	hotAtMS := clk.NowMS() - 1_000
	if lateCold {
		hotAtMS -= 60_000
	}
	for i := range hot {
		enqueue(cold+i, hotAtMS+int64(i))
	}
	return f
}

func (f *staleClaimFixture) claim(t *testing.T, ctx context.Context, items int, provisional bool) ClaimBatchResp {
	t.Helper()
	resp, err := f.rep.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     f.ptr,
		MaxItems:    items,
		Provisional: provisional,
	})
	require.NoError(t, err)
	return resp
}

func (f *staleClaimFixture) ack(t *testing.T, it ClaimedItem) {
	t.Helper()
	require.NoError(t, f.rep.part.AckLease(context.Background(), AckLeaseReq{
		ItemKey: it.ItemKey,
		Token:   it.Token,
	}))
}

func (f *staleClaimFixture) checkpoint(t *testing.T) {
	t.Helper()
	_, err := f.rep.part.Checkpoint(context.Background())
	require.NoError(t, err)
}

// claimRecords returns the number of claim ops for a job in the WAL.
func (f *staleClaimFixture) claimRecords(t *testing.T, key queue.ItemKey) int {
	t.Helper()
	n := 0
	for _, env := range f.gate.envs {
		ops, err := DecodeEnvelopeOps(env)
		require.NoError(t, err)
		for _, op := range ops {
			if (op.Kind == OpClaim || op.Kind == OpConfirmLease) && op.ItemKey == key {
				n++
			}
		}
	}
	return n
}

// drain acks items, then claims and acks all other jobs of the pointer.  it
// fails if a job is delivered twice.
func (f *staleClaimFixture) drain(t *testing.T, items []ClaimedItem) map[queue.ItemKey]bool {
	t.Helper()
	ctx := context.Background()
	done := map[queue.ItemKey]bool{}
	if len(items) == 0 {
		items = f.claim(t, ctx, 16, false).Items
	}
	for {
		for _, it := range items {
			require.False(t, done[it.ItemKey], "a job was delivered twice")
			done[it.ItemKey] = true
			if it.Provisional {
				resp, err := f.rep.part.ConfirmLease(ctx, ConfirmLeaseReq{
					ItemKey:    it.ItemKey,
					Token:      it.Token,
					LeaseTTLMS: 3_600_000,
				})
				require.NoError(t, err)
				it.Token = resp.Token
			}
			f.ack(t, it)
		}
		f.checkpoint(t)
		f.clk.Advance(time.Duration(DefaultDirectColdLeadMS+120_000) * time.Millisecond)
		if items = f.claim(t, ctx, 16, false).Items; len(items) == 0 {
			return done
		}
	}
}

// a job that another worker changes while a claim is between selection and the
// WAL must not be leased from the old selection.  an acked job would run again.
// a moved job would keep an index row that no ack can delete.
func TestClaimDropsJobsChangedAfterSelection(t *testing.T) {
	changes := map[string]func(t *testing.T, f *staleClaimFixture, it ClaimedItem){
		"acked": func(t *testing.T, f *staleClaimFixture, it ClaimedItem) {
			f.ack(t, it)
		},
		"acked and checkpointed": func(t *testing.T, f *staleClaimFixture, it ClaimedItem) {
			f.ack(t, it)
			f.checkpoint(t)
		},
		"moved": func(t *testing.T, f *staleClaimFixture, it ClaimedItem) {
			require.NoError(t, f.rep.part.Requeue(context.Background(), RequeueReq{
				ItemKey: it.ItemKey,
				Token:   it.Token,
				NewAtMS: it.AtMS + 1,
				Attempt: new(it.Attempt + 1),
			}))
		},
		"moved to cold": func(t *testing.T, f *staleClaimFixture, it ClaimedItem) {
			require.NoError(t, f.rep.part.Requeue(context.Background(), RequeueReq{
				ItemKey: it.ItemKey,
				Token:   it.Token,
				NewAtMS: f.clk.NowMS() + DefaultDirectColdLeadMS + 60_000,
				Attempt: new(it.Attempt + 1),
			}))
			f.checkpoint(t)
		},
		"canceled and checkpointed": func(t *testing.T, f *staleClaimFixture, it ClaimedItem) {
			require.NoError(t, f.rep.part.CancelItem(context.Background(), queue.CancelItemReq{
				Pointer:    f.ptr,
				ItemIDHash: it.ItemKey,
			}))
			f.checkpoint(t)
		},
	}
	for name, change := range changes {
		for _, tier := range []struct {
			name      string
			cold, hot int
			lateCold  bool
		}{
			{name: "cold", cold: 3},
			{name: "cold head with hot tail", cold: 2, hot: 2},
			{name: "hot", hot: 3},
			{name: "hot head with cold tail", cold: 2, hot: 2, lateCold: true},
		} {
			for _, provisional := range []bool{false, true} {
				if provisional && (tier.cold == 0 || tier.lateCold) {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/provisional=%v", name, tier.name, provisional), func(t *testing.T) {
					ctx := context.Background()
					f := newStaleClaimFixture(t, tier.cold, tier.hot, tier.lateCold)
					var changed queue.ItemKey
					interrupt := func() {
						// a cancel needs an unleased job.  the other changes need a lease.
						got := f.claim(t, ctx, 1, strings.HasPrefix(name, "canceled"))
						require.Len(t, got.Items, 1)
						changed = got.Items[0].ItemKey
						change(t, f, got.Items[0])
					}
					var resp ClaimBatchResp
					if provisional {
						resp = f.claim(t, &interruptReadCtx{Context: ctx, before: interrupt}, 2, true)
					} else {
						f.lock.before = interrupt
						resp = f.claim(t, ctx, 2, false)
					}
					require.NotEqual(t, queue.ItemKey{}, changed, "the other worker claimed no job")
					for _, it := range resp.Items {
						require.NotEqual(t, changed, it.ItemKey, "a claim leased a job from an old selection")
					}

					// a follower whose checkpoint removed the ack record accepts a claim
					// that the primary rejects.  the record must not be in the WAL.
					wantClaims := 1
					if strings.HasPrefix(name, "canceled") {
						wantClaims = 0
					}
					require.Equal(t, wantClaims, f.claimRecords(t, changed), "claim records in the WAL")

					// a second ack of one job lowers the job count twice.  the pointer
					// then looks empty and its last job is never delivered.
					want := tier.cold + tier.hot
					if !strings.HasPrefix(name, "moved") {
						want--
					}
					require.Len(t, f.drain(t, resp.Items), want)
				})
			}
		}
	}
}

// one changed job must not make a direct claim return nothing.  the other jobs
// of the same selection are still valid.
func TestDirectClaimLeasesUnchangedJobsAfterRace(t *testing.T) {
	ctx := context.Background()
	f := newStaleClaimFixture(t, 3, 3, false)
	var other, reserved ClaimBatchResp
	f.lock.before = func() {
		other = f.claim(t, ctx, 1, false)
		f.ack(t, other.Items[0])
		// the checkpoint makes the claim read the index for its other cold jobs.
		f.checkpoint(t)
		reserved = f.claim(t, ctx, 1, true)
	}
	resp := f.claim(t, ctx, 6, false)
	require.Len(t, other.Items, 1)
	require.Len(t, reserved.Items, 1)
	require.Len(t, resp.Items, 4)
	require.Len(t, f.drain(t, append(resp.Items, reserved.Items...)), 5)
}

// a requeue can be in the WAL and not applied when a claim is checked.  the job
// is still leased then.  the claim must not go into the WAL behind the requeue.
func TestDirectClaimDropsJobWithRequeueInFlight(t *testing.T) {
	ctx := context.Background()
	f := newStaleClaimFixture(t, 2, 2, false)
	var changed queue.ItemKey
	requeued := make(chan error, 1)
	f.lock.before = func() {
		it := f.claim(t, ctx, 1, false).Items[0]
		changed = it.ItemKey
		staged := f.gate.staged()
		f.gate.block()
		go func() {
			requeued <- f.rep.part.Requeue(ctx, RequeueReq{
				ItemKey: it.ItemKey,
				Token:   it.Token,
				NewAtMS: it.AtMS + 1,
			})
		}()
		require.True(t, f.gate.waitStaged(staged+1, 5*time.Second))
		time.AfterFunc(50*time.Millisecond, f.gate.release)
	}
	resp := f.claim(t, ctx, 1, false)
	require.NoError(t, <-requeued)
	require.Empty(t, resp.Items)
	require.True(t, resp.RetrySelection)
	require.Equal(t, 1, f.claimRecords(t, changed))
	require.Len(t, f.drain(t, nil), 4)
}

// a claim scans again when shadow-canceled cold jobs fill its first scan. a job
// that was requeued between the scans must have its new attempt and payload.
func TestClaimRereadsJobChangedBetweenScans(t *testing.T) {
	for _, provisional := range []bool{false, true} {
		t.Run(fmt.Sprintf("provisional=%v", provisional), func(t *testing.T) {
			ctx := context.Background()
			// 21 cold + 5 tail cold = 26 due cold items, plus 1 hot item (kept in hot
			// by advancing AtMS so hotLen > 0 disables parallelCold single-chunk mode).
			f := newStaleClaimFixture(t, 21, 0, false)
			const canceledRunMS = 5_000_000
			shadowCanceled := make([]EnqueueResp, 0, 350)
			for i := range 60 {
				enq, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: f.ptr,
					ItemID:  fmt.Appendf(nil, "canceled-%03d", i),
					GroupID: makeGroupID(canceledRunMS, uint64(i+1)),
					AtMS:    f.clk.NowMS() + DefaultDirectColdLeadMS + 10_000 + int64(i),
					Payload: []byte("canceled"),
				})
				require.NoError(t, err)
				shadowCanceled = append(shadowCanceled, enq)
			}
			for i := range 5 {
				_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: f.ptr,
					ItemID:  fmt.Appendf(nil, "tail-live-%03d", i),
					GroupID: makeGroupID(f.clk.NowMS(), uint64(1000+i)),
					AtMS:    f.clk.NowMS() + DefaultDirectColdLeadMS + 20_000 + int64(i),
					Payload: []byte("tail-live"),
				})
				require.NoError(t, err)
			}
			for i := 60; i < 350; i++ {
				enq, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: f.ptr,
					ItemID:  fmt.Appendf(nil, "canceled-%03d", i),
					GroupID: makeGroupID(canceledRunMS, uint64(i+1)),
					AtMS:    f.clk.NowMS() + DefaultDirectColdLeadMS + 30_000 + int64(i),
					Payload: []byte("canceled"),
				})
				require.NoError(t, err)
				shadowCanceled = append(shadowCanceled, enq)
			}
			require.NoError(t, f.rep.cstore.FlushSpillBuffers(ctx))
			_, err := f.rep.cstore.FlushPendingSST(ctx)
			require.NoError(t, err)
			f.clk.Advance(time.Duration(DefaultDirectColdLeadMS+60_000) * time.Millisecond)
			// Enqueue 1 future hot item (not due yet) so hotLen > 0 enables multi-chunk
			// cold cursor scanning without altering the 26 due cold items.
			_, err = f.rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: f.ptr,
				ItemID:  []byte("future-hot-sentinel"),
				GroupID: makeGroupID(f.clk.NowMS(), 9999),
				AtMS:    f.clk.NowMS() + 10_000,
				Payload: []byte("future"),
			})
			require.NoError(t, err)
			for _, enq := range shadowCanceled {
				f.rep.part.tracker.addItemCancelWithShadow(enq.ItemKey, uint64(enq.Seq), true)
			}

			var changed queue.ItemKey
			change := func() {
				it := f.claim(t, ctx, 1, false).Items[0]
				changed = it.ItemKey
				require.NoError(t, f.rep.part.Requeue(ctx, RequeueReq{
					ItemKey:        it.ItemKey,
					Token:          it.Token,
					NewAtMS:        it.AtMS,
					Attempt:        new(uint32(7)),
					ReplacePayload: true,
					Payload:        []byte("new"),
				}))
				f.rep.part.TryReclaimBytes(1 << 20)
			}
			// the first read decodes the job.  the job changes before the second.
			readCtx := &interruptReadCtx{Context: ctx}
			readCtx.before = func() { readCtx.before = change }
			resp := f.claim(t, readCtx, 30, provisional)
			require.Len(t, resp.Items, 26)
			require.Equal(t, changed, resp.Items[0].ItemKey)
			require.Equal(t, uint32(7), resp.Items[0].Attempt)
			require.Equal(t, []byte("new"), resp.Items[0].Payload)
		})
	}
}
