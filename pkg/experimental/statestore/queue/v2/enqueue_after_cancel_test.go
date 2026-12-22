package queuev2

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// lateJob is a log that enqueues a job, cancels it, and then enqueues another
// job in the same run on the same pointer.
type lateJob struct {
	primary *testReplica
	envs    []partition.MutationEnvelope
	ptr     queue.PointerKey
	// jobs counts the jobs that must stay in the queue on all pointers.
	jobs int64
	// want is the payload of each job that must run on ptr, by due time.
	want []string
	// dueIn is the time until every job in the log is due.
	dueIn time.Duration
}

// verify claims every job on the pointer.  the canceled job must not run.
func (l *lateJob) verify(t *testing.T, name string, r *testReplica) {
	t.Helper()
	ctx := context.Background()
	r.part.SetRole(RolePrimary)
	require.NoError(t, r.cstore.FlushSpillBuffers(ctx))
	_, err := r.cstore.FlushPendingSST(ctx)
	require.NoError(t, err)
	// the checkpoint corrects ColdCount and prunes the cancel records.
	_, err = r.part.Checkpoint(ctx)
	require.NoError(t, err)
	st := r.part.Stats()
	require.Equal(t, l.jobs, st.HotItems+st.ColdItems, name)

	var got []string
	for {
		cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    l.ptr,
			MaxItems:   10,
			LeaseTTLMS: 60_000,
			ClientID:   "w",
		})
		require.NoError(t, err, name)
		if len(cb.Items) == 0 {
			break
		}
		for _, it := range cb.Items {
			got = append(got, string(it.Payload))
			require.NoError(t, r.part.AckLease(ctx, AckLeaseReq{
				ItemKey:  it.ItemKey,
				Token:    it.Token,
				ClientID: "w",
			}))
		}
	}
	require.Equal(t, l.want, got, name)
}

func forEachLateJob(t *testing.T, seed int64, fn func(*testing.T, int64, *lateJob)) {
	ctx := context.Background()
	const (
		coldLead = DefaultDirectColdLeadMS + 60_000
		oldID    = "job"
	)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	now := start.UnixMilli()
	ptr := makePtr(31, 31, 1)
	parentPtr := makePtr(31, 32, 2)
	gid := makeGroupID(now, 7)

	cancels := []struct {
		name   string
		cancel func(*Partition) error
		// wide cancels also remove the neighbor.
		wide bool
	}{
		{"item", func(p *Partition) error {
			return p.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: queue.HashItemID([]byte(oldID))})
		}, false},
		{"group", func(p *Partition) error {
			return p.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid})
		}, false},
		{"pointer", func(p *Partition) error { return p.CancelPointer(ctx, ptr) }, true},
		{"bulk", func(p *Partition) error {
			return p.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				EndMS:      math.MaxInt64,
			})
		}, true},
		{"bulk window", func(p *Partition) error {
			return p.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				StartMS:    now - 1000,
				EndMS:      now + 1000,
			})
		}, false},
	}
	enqueues := []struct {
		name    string
		enqueue func(*Partition, queue.EnqueueReq) error
	}{
		{"enqueue", func(p *Partition, req queue.EnqueueReq) error {
			_, err := p.Enqueue(ctx, req)
			return err
		}},
		{"batch", func(p *Partition, req queue.EnqueueReq) error {
			_, err := p.EnqueueBatch(ctx, []queue.EnqueueReq{req})
			return err
		}},
		{"commit lease", func(p *Partition, req queue.EnqueueReq) error {
			cb, err := p.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    parentPtr,
				MaxItems:   1,
				LeaseTTLMS: 60_000,
				ClientID:   "w",
			})
			if err != nil {
				return err
			}
			_, err = p.CommitLease(ctx, CommitLeaseReq{
				Ack: AckLeaseReq{
					ItemKey:  cb.Items[0].ItemKey,
					Token:    cb.Items[0].Token,
					ClientID: "w",
				},
				Next: []queue.EnqueueReq{req},
			})
			return err
		}},
	}
	news := []struct {
		name string
		lead int64
	}{
		{"hot", 0},
		{"same due time", coldLead},
		{"new due time", coldLead + 5_000},
	}
	run := func(t *testing.T, seed int64, cancel func(*Partition) error, old string, lead int64, enqueue func(*Partition, queue.EnqueueReq) error, newID string, neighbor, wide bool) *lateJob {
		gate := &commitGate{}
		l := &lateJob{
			primary: newTestReplica(t, seed, sim.NewSimClock(start), 1, 1, RolePrimary, gate.configure),
			ptr:     ptr,
			want:    []string{"new"},
			dueIn:   time.Duration(coldLead+10_000) * time.Millisecond,
		}
		p := l.primary.part
		oldAt := now
		if old != "hot" {
			oldAt += coldLead
		}
		reqs := []queue.EnqueueReq{
			{
				Pointer: parentPtr,
				ItemID:  []byte("parent"),
				GroupID: makeGroupID(now-60_000, 8),
				AtMS:    now,
				Payload: []byte("parent"),
			},
		}
		if neighbor {
			reqs = append(reqs, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("neighbor"),
				GroupID: makeGroupID(now-60_000, 9),
				AtMS:    now + coldLead + 8_000,
				Payload: []byte("neighbor"),
			})
			if !wide {
				l.want = append(l.want, "neighbor")
			}
		}
		_, err := p.EnqueueBatch(ctx, reqs)
		require.NoError(t, err)
		_, err = p.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(oldID),
			GroupID: gid,
			AtMS:    oldAt,
			Payload: []byte("old"),
		})
		require.NoError(t, err)
		if old == "indexed" {
			require.NoError(t, l.primary.cstore.FlushSpillBuffers(ctx))
			_, err = l.primary.cstore.FlushPendingSST(ctx)
			require.NoError(t, err)
		}
		require.NoError(t, cancel(p))
		req := queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(newID),
			GroupID: gid,
			AtMS:    now + lead,
			Payload: []byte("new"),
		}
		_, err = p.PrevalidateEnqueue(ctx, req)
		require.NoError(t, err)
		require.NoError(t, enqueue(p, req))
		_, err = p.Enqueue(ctx, req)
		require.ErrorIs(t, err, queue.ErrDuplicateItem)
		l.jobs = int64(len(l.want))
		if _, err := p.GetItem(ctx, queue.HashItemID([]byte("parent"))); err == nil {
			l.jobs++
		}
		l.envs = gate.envs
		return l
	}
	for _, c := range cancels {
		for _, old := range []string{"hot", "pending", "indexed"} {
			for _, n := range news {
				for _, e := range enqueues {
					for _, newID := range []string{oldID, "other"} {
						for _, neighbor := range []bool{false, true} {
							seed += 10
							t.Run(fmt.Sprintf("%s/old %s/new %s/%s/id %s/neighbor %t", c.name, old, n.name, e.name, newID, neighbor), func(t *testing.T) {
								fn(t, seed, run(t, seed, c.cancel, old, n.lead, e.enqueue, newID, neighbor, c.wide))
							})
						}
					}
				}
			}
		}
	}
}

// TestEnqueueAfterCancelRuns verifies that a cancel removes only the jobs that
// are in the queue at its position in the log.  a later job in the same run, on
// the same pointer or with the same ID must run once.
func TestEnqueueAfterCancelRuns(t *testing.T) {
	ctx := context.Background()
	forEachLateJob(t, 12_000, func(t *testing.T, seed int64, l *lateJob) {
		follower := newTestReplica(t, seed+1, l.primary.clk, 1, 1, RoleFollower, nil)
		replay := newTestReplica(t, seed+2, l.primary.clk, 1, 1, RoleFollower, nil)
		for _, env := range l.envs {
			require.NoError(t, follower.part.ApplyEnvelope(ctx, env))
			require.NoError(t, replay.part.ApplyEnvelopeForRecovery(ctx, env))
		}
		l.primary.clk.Advance(l.dueIn)
		l.verify(t, "primary", l.primary)
		l.verify(t, "follower", follower)
		l.verify(t, "replay", replay)
	})
}

// TestSecondCancelKeepsHiddenColdRow cancels a cold job with a record that has no
// position, so its row stays in the index.  the same ID is then enqueued hot and
// canceled again.  the first job must not run after a checkpoint.  the neighbor
// keeps the pointer, so a claim reads the cold rows of the pointer.
func TestSecondCancelKeepsHiddenColdRow(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 11_990, clk, 1, 1, RolePrimary, nil)
	ptr := makePtr(33, 33, 1)
	now := clk.NowMS()
	key := queue.HashItemID([]byte("job"))
	enqueue := func(id string, at int64) WALOp {
		return makeEnqueueWALOp(queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    at,
			Payload: []byte(id),
		}, queue.HashItemID([]byte(id)), now)
	}
	cancel := WALOp{
		Kind:    OpCancelItem,
		Pointer: ptr,
		ItemKey: key,
		NowMS:   now,
	}
	const lead = DefaultDirectColdLeadMS + 60_000
	for i, op := range []WALOp{enqueue("neighbor", now+lead), enqueue("job", now+lead), cancel, enqueue("job", now), cancel} {
		env, err := EncodeEnvelope(1, 1, partition.PartitionSeq(i+1), []WALOp{op})
		require.NoError(t, err)
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	require.NoError(t, r.cstore.FlushSpillBuffers(ctx))
	_, err := r.cstore.FlushPendingSST(ctx)
	require.NoError(t, err)
	_, err = r.part.Checkpoint(ctx)
	require.NoError(t, err)
	clk.Advance(time.Duration(lead+1000) * time.Millisecond)
	cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   10,
		LeaseTTLMS: 60_000,
		ClientID:   "w",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	require.Equal(t, "neighbor", string(cb.Items[0].Payload))
}
