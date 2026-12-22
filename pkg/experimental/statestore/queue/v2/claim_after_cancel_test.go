package queuev2

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// a checkpoint deletes the record of an applied cancel, and each replica runs
// its own checkpoints.  a claim that is in the WAL behind the cancel of its job
// is then rejected on one replica and accepted on another.
func TestClaimNeverFollowsCancelOfItsJobInWAL(t *testing.T) {
	ctx := context.Background()
	cancels := map[string]func(f *staleClaimFixture, it ClaimedItem) error{
		"item": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    f.ptr,
				ItemIDHash: it.ItemKey,
			})
		},
		"group": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.CancelGroup(ctx, queue.CancelGroupReq{
				GroupID: it.GroupID,
			})
		},
		"bulk": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: f.ptr.Scope.L4,
				StartMS:    0,
				EndMS:      f.clk.NowMS() + 1,
			})
		},
		"pointer": func(f *staleClaimFixture, it ClaimedItem) error {
			return f.rep.part.CancelPointer(ctx, f.ptr)
		},
	}
	for name, cancel := range cancels {
		for i := range 12 {
			confirm, inFlight, jobs := i&1 != 0, i&2 != 0, [][2]int{{4, 1}, {1, 0}, {0, 1}}[i/4]
			t.Run(fmt.Sprintf("%s/confirm=%v/inFlight=%v/cold=%d/hot=%d", name, confirm, inFlight, jobs[0], jobs[1]), func(t *testing.T) {
				f := newStaleClaimFixture(t, jobs[0], jobs[1], false)
				head := f.claim(t, ctx, 1, true).Items[0]
				canceled := make(chan error, 2)
				startCancel := func() {
					if !inFlight {
						canceled <- cancel(f, head)
						return
					}
					staged := f.gate.staged()
					f.gate.block()
					go func() { canceled <- cancel(f, head) }()
					require.True(t, f.gate.waitStaged(staged+1, 5*time.Second))
					// a new cold job in the same queue keeps the cold count of a
					// follower above zero after its checkpoint.
					go func() {
						_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
							Pointer: f.ptr,
							ItemID:  []byte("later"),
							GroupID: makeGroupID(f.clk.NowMS(), 99),
							AtMS:    f.clk.NowMS() + DefaultDirectColdLeadMS + 10_000,
							Payload: []byte("later"),
						})
						canceled <- err
					}()
					require.True(t, f.gate.waitStaged(staged+2, 5*time.Second))
					time.AfterFunc(50*time.Millisecond, f.gate.release)
				}
				if confirm {
					startCancel()
					_, err := f.rep.part.ConfirmLease(ctx, ConfirmLeaseReq{
						ItemKey:    head.ItemKey,
						Token:      head.Token,
						LeaseTTLMS: 3_600_000,
					})
					require.Error(t, err)
				} else {
					f.rep.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
						ItemIDHash: head.ItemKey,
						LeaseToken: head.Token.Token,
					}})
					f.lock.before = startCancel
					for _, it := range f.claim(t, ctx, 1, false).Items {
						require.NotEqual(t, head.ItemKey, it.ItemKey)
					}
				}
				require.NoError(t, <-canceled)
				if inFlight {
					require.NoError(t, <-canceled)
				}

				follower := newTestReplica(t, 8, sim.NewSimClock(time.UnixMilli(f.clk.NowMS())), 1, 1, RoleFollower, nil)
				for _, env := range f.gate.envs {
					require.NoError(t, follower.part.ApplyEnvelope(ctx, env))
					_, err := follower.part.Checkpoint(ctx)
					require.NoError(t, err)
				}
				require.False(t, follower.part.inProg.Contains(head.ItemKey), "a follower leased a canceled job")
				require.Equal(t, f.rep.part.inProg.Len(), follower.part.inProg.Len())
			})
		}
	}
}

// checkpointAfterGC runs cold GC before the checkpoint.  a checkpoint deletes the
// record of a group cancel only when no cold job is left.
func checkpointAfterGC(t *testing.T, r *testReplica) {
	t.Helper()
	ctx := context.Background()
	_, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	r.clk.Advance(time.Second)
	for range 2 {
		_, err = r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   1,
			RelocateIdleAge:     time.Nanosecond,
			MaxRelocateSegments: 8,
			SealIdleAge:         time.Nanosecond,
		})
		require.NoError(t, err)
	}
	_, err = r.part.Checkpoint(ctx)
	require.NoError(t, err)
}

// a claim selects the only cold job of a queue.  the job is then canceled and a
// new cold job arrives.  each replica deletes the cancel record at a different
// time, so the claim must not reach the WAL.
func TestClaimPausedAcrossCancelLeavesNewJob(t *testing.T) {
	ctx := context.Background()
	for i := range 8 {
		confirm, primaryGC, single := i&1 != 0, i&2 != 0, i&4 != 0
		t.Run(fmt.Sprintf("confirm=%v/primaryGC=%v/cancelItem=%v", confirm, primaryGC, single), func(t *testing.T) {
			f := newStaleClaimFixture(t, 1, 0, false)
			job := f.claim(t, ctx, 1, true).Items[0]
			change := func() {
				if single {
					require.NoError(t, f.rep.part.CancelItem(ctx, queue.CancelItemReq{
						Pointer:    f.ptr,
						ItemIDHash: job.ItemKey,
					}))
				} else {
					require.NoError(t, f.rep.part.CancelGroup(ctx, queue.CancelGroupReq{
						GroupID: job.GroupID,
					}))
				}
				if primaryGC {
					checkpointAfterGC(t, f.rep)
				}
				_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: f.ptr,
					ItemID:  []byte("new"),
					GroupID: makeGroupID(f.clk.NowMS(), 99),
					AtMS:    f.clk.NowMS() + DefaultDirectColdLeadMS + 10_000,
					Payload: []byte("new"),
				})
				require.NoError(t, err)
			}
			if confirm {
				change()
				_, err := f.rep.part.ConfirmLease(ctx, ConfirmLeaseReq{
					ItemKey:    job.ItemKey,
					Token:      job.Token,
					LeaseTTLMS: 3_600_000,
				})
				require.Error(t, err)
			} else {
				f.rep.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
					ItemIDHash: job.ItemKey,
					LeaseToken: job.Token.Token,
				}})
				f.lock.before = change
				require.Empty(t, f.claim(t, ctx, 1, false).Items)
			}

			for _, gc := range []bool{false, true} {
				follower := newTestReplica(t, 8, sim.NewSimClock(time.UnixMilli(f.clk.NowMS())), 1, 1, RoleFollower, nil)
				for _, env := range f.gate.envs {
					require.NoError(t, follower.part.ApplyEnvelope(ctx, env))
					if gc {
						checkpointAfterGC(t, follower)
						require.Empty(t, follower.part.tracker.groupCancels)
					}
				}
				require.False(t, follower.part.inProg.Contains(job.ItemKey), "a follower leased a canceled job")
				if gc {
					require.EqualValues(t, 1, follower.part.Stats().ColdItems, "a follower lost the new job")
				}
			}
			require.False(t, f.rep.part.inProg.Contains(job.ItemKey))
			require.Zero(t, f.claimRecords(t, job.ItemKey), "the claim of a canceled job is in the WAL")
		})
	}
}

// stagedCancelFn returns a cancel of the job it, or of a job in another scope when
// other is set.
func stagedCancelFn(f *staleClaimFixture, kind string, it ClaimedItem, other bool) func(ctx context.Context) error {
	ptr, key, group := f.ptr, it.ItemKey, it.GroupID
	if other {
		ptr, key, group = makePtr(77, 77, 5), queue.HashItemID([]byte("other")), makeGroupID(f.clk.NowMS(), 99)
	}
	return func(ctx context.Context) error {
		switch kind {
		case "item":
			return f.rep.part.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    ptr,
				ItemIDHash: key,
			})
		case "group":
			return f.rep.part.CancelGroup(ctx, queue.CancelGroupReq{
				GroupID: group,
			})
		case "bulk":
			return f.rep.part.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				StartMS:    0,
				EndMS:      f.clk.NowMS() + 1,
			})
		default:
			return f.rep.part.CancelPointer(ctx, ptr)
		}
	}
}

// a cancel stays in the WAL and does not commit.  claims of other jobs must not
// wait for it, or one caller that cancels in a loop stops the partition.  the
// job of the cancel must not be claimed or confirmed.  when the cancel is
// discarded, the job must be claimable at once.
func TestUnappliedCancelBlocksOnlyItsJob(t *testing.T) {
	for _, kind := range []string{"item", "group", "bulk", "pointer"} {
		for _, other := range []bool{true, false} {
			for _, provisional := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/other=%v/provisional=%v", kind, other, provisional), func(t *testing.T) {
					ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
					defer stop()
					f := newStaleClaimFixture(t, 2, 0, false)
					first := f.claim(t, ctx, 1, true).Items[0]
					claimBatch := func(items int, provisional bool) (ClaimBatchResp, error) {
						return f.rep.part.ClaimBatch(ctx, ClaimBatchReq{
							Pointer:     f.ptr,
							MaxItems:    items,
							Provisional: provisional,
						})
					}

					staged := f.gate.staged()
					f.gate.block()
					cancelCtx, abandon := context.WithCancel(ctx)
					canceled := make(chan error, 1)
					go func() { canceled <- stagedCancelFn(f, kind, first, other)(cancelCtx) }()
					require.True(t, f.gate.waitStaged(staged+1, 10*time.Second))

					if other {
						// a claim that waits for the cancel never stages its record.
						confirmed := make(chan error, 2)
						go func() {
							_, err := f.rep.part.ConfirmLease(ctx, ConfirmLeaseReq{
								ItemKey:    first.ItemKey,
								Token:      first.Token,
								LeaseTTLMS: 3_600_000,
							})
							confirmed <- err
						}()
						require.True(t, f.gate.waitStaged(staged+2, 10*time.Second), "a confirm waited for the cancel of another job")
						if provisional {
							resp, err := claimBatch(1, true)
							require.NoError(t, err)
							require.Len(t, resp.Items, 1)
							confirmed <- nil
						} else {
							go func() {
								_, err := claimBatch(1, false)
								confirmed <- err
							}()
							require.True(t, f.gate.waitStaged(staged+3, 10*time.Second), "a claim waited for the cancel of another job")
						}
						f.gate.release()
						require.NoError(t, <-canceled)
						require.NoError(t, <-confirmed)
						require.NoError(t, <-confirmed)
						abandon()
						return
					}

					// the scanner does not run a job when its confirm returns ErrCanceled.
					resp, err := f.rep.part.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
						Items: []queue.ConfirmLeaseReq{{
							ItemIDHash: first.ItemKey,
							LeaseToken: first.Token.Token,
						}},
					})
					require.NoError(t, err)
					require.ErrorIs(t, resp.Results[0].Err, queue.ErrCanceled)
					got, err := claimBatch(1, provisional)
					require.NoError(t, err)
					require.Empty(t, got.Items)
					require.True(t, got.RetrySelection, "a claim reported an empty queue")
					require.Equal(t, staged+1, f.gate.staged(), "a claim of a canceled job is in the WAL")

					abandon()
					require.Error(t, <-canceled)
					f.gate.release()
					f.rep.part.TruncateUncommitted()
					got, err = claimBatch(1, provisional)
					require.NoError(t, err)
					require.Len(t, got.Items, 1)
					require.Equal(t, first.ItemKey, got.Items[0].ItemKey)
				})
			}
		}
	}
}

// a finalize job runs after its run is canceled, so a cancel must not match it.
func TestCancelsJobSkipsFinalize(t *testing.T) {
	ptr := makePtr(31, 31, 1)
	group := makeGroupID(1_000, 1)
	key := queue.HashItemID([]byte("job"))
	cancels := []stagedCancel{
		{
			seq:  10,
			kind: OpCancelItem,
			id:   [16]byte(key),
		},
		{
			seq:  10,
			kind: OpCancelGroup,
			id:   group,
		},
		{
			seq:  10,
			kind: OpCancelPointer,
			id:   [16]byte(ptr.PointerHash()),
		},
		{
			seq:     10,
			kind:    OpBulkCancel,
			id:      ptr.Scope.L4,
			startMS: 0,
			endMS:   math.MaxInt64,
		},
		{
			seq: 10,
		},
	}
	for i := range cancels {
		require.True(t, cancelsJob(cancels[i:i+1], ptr, key, group, 0, 5))
		require.True(t, cancelsJob(cancels[i:i+1], ptr, key, group, 0, 10))
		require.False(t, cancelsJob(cancels[i:i+1], ptr, key, group, 0, 11))
		require.False(t, cancelsJob(cancels[i:i+1], ptr, key, group, queue.ItemFlagFinalize, 5))
	}
}

// two confirms of one reservation overlap.  the second one finds the job leased
// by the first.  it must not go into the WAL behind the ack or the cancel of the
// job.
func TestRetriedConfirmNeverFollowsEndOfItsJob(t *testing.T) {
	ctx := context.Background()
	for _, end := range []string{"ack", "item", "group", "bulk", "pointer"} {
		t.Run(end, func(t *testing.T) {
			f := newStaleClaimFixture(t, 4, 0, false)
			job := f.claim(t, ctx, 1, true).Items[0]
			req := ConfirmLeaseReq{
				ItemKey:    job.ItemKey,
				Token:      job.Token,
				LeaseTTLMS: 3_600_000,
			}
			ended := make(chan error, 1)
			f.lock.before = func() {
				first, err := f.rep.part.ConfirmLease(ctx, req)
				require.NoError(t, err)
				staged := f.gate.staged()
				f.gate.block()
				go func() {
					if end != "ack" {
						ended <- stagedCancelFn(f, end, job, false)(ctx)
						return
					}
					ended <- f.rep.part.AckLease(ctx, AckLeaseReq{
						ItemKey: job.ItemKey,
						Token:   first.Token,
					})
				}()
				require.True(t, f.gate.waitStaged(staged+1, 5*time.Second))
				time.AfterFunc(50*time.Millisecond, f.gate.release)
			}
			_, err := f.rep.part.ConfirmLease(ctx, req)
			require.Error(t, err)
			require.NoError(t, <-ended)

			follower := newTestReplica(t, 8, sim.NewSimClock(time.UnixMilli(f.clk.NowMS())), 1, 1, RoleFollower, nil)
			for _, env := range f.gate.envs {
				require.NoError(t, follower.part.ApplyEnvelope(ctx, env))
				_, err := follower.part.Checkpoint(ctx)
				require.NoError(t, err)
			}
			require.False(t, follower.part.inProg.Contains(job.ItemKey), "a follower leased a finished job")
			require.Equal(t, 1, f.claimRecords(t, job.ItemKey))
		})
	}
}

// a cancel can apply after a provisional claim checks for cancels and before it
// reserves the job.  the cancel has then already removed the reservations, so
// nothing removes the new one.
func TestProvisionalClaimChecksCancelAfterReservation(t *testing.T) {
	ctx := context.Background()
	f := newStaleClaimFixture(t, 2, 0, false)
	p := f.rep.part
	job := f.claim(t, ctx, 1, true).Items[0]
	p.prov.ClearAll()

	// the claim calls this hook just before it reserves its jobs.  the reservation
	// lock then stops it until the cancel is recorded.
	p.cfg.HasPendingSequentialEnqueue = func(queue.PointerKey) bool {
		p.cfg.HasPendingSequentialEnqueue = nil
		locked := make(chan struct{})
		go func() {
			p.prov.mu.Lock()
			close(locked)
			time.Sleep(60 * time.Millisecond)
			p.prov.mu.Unlock()
		}()
		<-locked
		time.AfterFunc(30*time.Millisecond, func() {
			p.tracker.addItemCancel(job.ItemKey, job.EnqueueSeq+100)
		})
		return false
	}
	resp := f.claim(t, ctx, 1, true)
	require.Empty(t, resp.Items, "a claim reserved a canceled job")
	require.False(t, p.prov.IsReserved(job.ItemKey))
	require.Zero(t, p.Stats().ProvisionalItems)
	require.True(t, resp.RetrySelection)
}

// a partition without a checkpoint file deletes its cancel records in
// AckCheckpointPersisted.  a claim that scanned the index before the cancel must
// read the index again.
func TestClaimRereadsIndexAfterExternalCheckpoint(t *testing.T) {
	ctx := context.Background()
	for _, provisional := range []bool{false, true} {
		t.Run(fmt.Sprintf("provisional=%v", provisional), func(t *testing.T) {
			f := newStaleClaimFixture(t, 3, 0, false)
			f.rep.part.cfg.FS = nil
			job := f.claim(t, ctx, 1, true).Items[0]
			f.rep.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
				ItemIDHash: job.ItemKey,
				LeaseToken: job.Token.Token,
			}})
			claimCtx := &interruptReadCtx{
				Context: ctx,
				before: func() {
					require.NoError(t, f.rep.part.CancelItem(ctx, queue.CancelItemReq{
						Pointer:    f.ptr,
						ItemIDHash: job.ItemKey,
					}))
					info, err := f.rep.part.Checkpoint(ctx)
					require.NoError(t, err)
					require.NoError(t, f.rep.part.AckCheckpointPersisted(info.CheckpointSeq, info.CheckpointWALSeq))
				},
			}
			for _, it := range f.claim(t, claimCtx, 3, provisional).Items {
				require.NotEqual(t, job.ItemKey, it.ItemKey, "a canceled job was leased")
			}
			require.Nil(t, claimCtx.before)
		})
	}
}
