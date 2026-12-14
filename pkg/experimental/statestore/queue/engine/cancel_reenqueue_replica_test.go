package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// reenqueueReplica is a table that applies another table's WAL through
// AddReplicated.  its own log is used only after promote.
type reenqueueReplica struct {
	name    string
	tbl     *Table
	log     *LocalLog
	shipped uint64
}

func newReenqueueReplica(t *testing.T, name string) *reenqueueReplica {
	t.Helper()
	tbl, log, _, _, _ := newTestTable(t)
	return &reenqueueReplica{
		name: name,
		tbl:  tbl,
		log:  log,
	}
}

// ship applies each committed record of src after r.shipped, up to upTo.
func (r *reenqueueReplica) ship(t *testing.T, src *LocalLog, upTo uint64) {
	t.Helper()
	for _, rec := range src.RecordsAfter(r.shipped) {
		if rec.LSN > upTo {
			break
		}
		require.NoError(t, r.tbl.AddReplicated(rec.LSN, rec.Payload), r.name)
		r.tbl.SetPersistedCommitLSN(rec.LSN)
		r.tbl.AdvanceCommit(rec.LSN)
		require.Equal(t, rec.LSN, r.tbl.AppliedLSN(), r.name)
		r.shipped = rec.LSN
	}
}

// collect removes each tombstone below lsn+1, which is what a WAL roll past
// lsn allows.  only this replica loses the tombstones.
func (r *reenqueueReplica) collect(t *testing.T, lsn uint64) {
	t.Helper()
	require.Positive(t, r.tbl.tombstones.GC(0, lsn+1, 0), r.name)
}

// install writes a checkpoint of r and restores r from it, which is what a
// snapshot install does.
func (r *reenqueueReplica) install(t *testing.T, ctx context.Context) {
	t.Helper()
	ckpt, wrote, err := r.tbl.SpillAndCheckpoint(ctx, r.shipped)
	require.NoError(t, err, r.name)
	require.True(t, wrote, r.name)
	require.NoError(t, r.tbl.RestoreFromCheckpoint(ckpt), r.name)
	require.Equal(t, r.shipped, r.tbl.AppliedLSN(), r.name)
}

// promote makes r the primary.  its log continues after the last applied
// record.
func (r *reenqueueReplica) promote() {
	r.log.SetBaseLSN(r.shipped)
}

type reenqueueView struct {
	Found      bool
	Payload    string
	Pointer    queue.PointerKey
	EnqueueLSN uint64
	InProgress bool
}

func viewReenqueueItem(t *testing.T, tbl *Table, key queue.ItemKey) reenqueueView {
	t.Helper()
	it, err := tbl.GetItem(context.Background(), key)
	if errors.Is(err, queue.ErrNotFound) {
		return reenqueueView{}
	}
	require.NoError(t, err)
	return reenqueueView{
		Found:      true,
		Payload:    string(it.Payload),
		Pointer:    it.Pointer,
		EnqueueLSN: it.EnqueueLSN,
		InProgress: it.InProgress,
	}
}

// runAtPoint runs fn once when the operation in op reaches point, in the
// goroutine of op.
func runAtPoint(t *testing.T, point string, fn func(), op func() error) error {
	t.Helper()
	once := sync.OnceFunc(fn)
	sim.SetPointHook(func(p string) {
		if p == point {
			once()
		}
	})
	defer sim.SetPointHook(nil)
	return op()
}

// TestReenqueueOutcomeIgnoresTombstoneGC races a cancel with a re-enqueue of
// the same target.  one replica collects the tombstone before it applies the
// re-enqueue.  every replica, a replay and a snapshot install must reach the
// outcome that the WAL record states.
func TestReenqueueOutcomeIgnoresTombstoneGC(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"item", "group", "pointer"} {
		for _, op := range []string{"enqueue", "commit_lease"} {
			for _, timing := range []string{"pending", "collected"} {
				for _, collector := range []string{"leader", "follower"} {
					name := fmt.Sprintf("%s/%s/%s/%s", kind, op, timing, collector)
					t.Run(name, func(t *testing.T) {
						leader, llog, clk, _, _ := newTestTable(t)
						now := clk.NowMS()
						src := makePtr(3, 0, 100)
						dst := makePtr(3, 0, 200)
						parentGID := makeGroupIDWithTS(now, 1)
						gid := makeGroupIDWithTS(now, 2)

						parent, err := leader.Enqueue(ctx, queue.EnqueueReq{
							Pointer: src,
							GroupID: parentGID,
							ItemID:  []byte("parent"),
							Payload: []byte("parent"),
							AtMS:    now,
						})
						require.NoError(t, err)
						next := queue.EnqueueReq{
							Pointer: dst,
							GroupID: gid,
							ItemID:  []byte("target"),
							Payload: []byte("original"),
							AtMS:    now,
						}
						key := queue.HashItemID(next.ItemID)
						if kind == "item" {
							// a worker finishes the first copy, so the cancel finds no
							// live item and only installs the item tombstone.
							_, err = leader.Enqueue(ctx, next)
							require.NoError(t, err)
							claim, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
								Pointer:  dst,
								MaxItems: 1,
								ClientID: "worker",
							})
							require.NoError(t, err)
							require.Len(t, claim.Items, 1)
							require.NoError(t, leader.AckLease(ctx, queue.AckLeaseReq{
								ItemIDHash: key,
								LeaseToken: claim.Items[0].LeaseToken,
								ClientID:   "worker",
							}))
						}
						var lease uint64
						if op == "commit_lease" {
							claim, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
								Pointer:  src,
								MaxItems: 1,
								ClientID: "worker",
							})
							require.NoError(t, err)
							require.Len(t, claim.Items, 1)
							lease = claim.Items[0].LeaseToken
						}
						next.Payload = []byte("replacement")

						// from here on the test commits each record by hand.
						llog.AutoCommit = false
						cancelTarget := func() {
							var err error
							switch kind {
							case "item":
								err = leader.CancelItem(ctx, queue.CancelItemReq{
									Pointer:    dst,
									ItemIDHash: key,
									GroupID:    gid,
								})
							case "group":
								err = leader.CancelGroup(ctx, queue.CancelGroupReq{
									GroupID:    gid,
									GroupScope: dst.Scope.L4,
								})
							case "pointer":
								err = leader.CancelPointer(ctx, dst)
							}
							require.NoError(t, err)
						}
						var cancelLSN uint64
						point := "queue.enqueue.before_stripe"
						if op == "commit_lease" {
							point = "queue.enqueue.before_stage"
						}
						opErr := runAtPoint(t, point, func() {
							cancelTarget()
							cancelLSN = llog.LastLSN()
							if timing == "collected" {
								llog.CommitUpTo(cancelLSN, true)
								require.Equal(t, cancelLSN, leader.AppliedLSN())
								if collector == "leader" {
									require.Positive(t, leader.tombstones.GC(0, cancelLSN+1, 0))
								}
							}
						}, func() error {
							if op == "enqueue" {
								_, err := leader.Enqueue(ctx, next)
								return err
							}
							_, err := leader.CommitLease(ctx, queue.CommitLeaseReq{
								Ack: queue.AckLeaseReq{
									ItemIDHash: parent.ItemIDHash,
									LeaseToken: lease,
									ClientID:   "worker",
								},
								Next: []queue.EnqueueReq{next},
							})
							return err
						})
						require.NotZero(t, cancelLSN, "the operation did not reach %s", point)

						// the leader rejects before the WAL only when it still has
						// an applied tombstone.
						rejectedAtStage := timing == "collected" && collector == "follower"
						if rejectedAtStage {
							require.ErrorIs(t, opErr, queue.ErrCanceled)
							require.Equal(t, cancelLSN, llog.LastLSN())
						} else {
							require.NoError(t, opErr)
							require.Equal(t, cancelLSN+1, llog.LastLSN())
						}
						if timing == "pending" {
							llog.CommitUpTo(cancelLSN, true)
							if collector == "leader" {
								require.Positive(t, leader.tombstones.GC(0, cancelLSN+1, 0))
							}
						}
						last := llog.LastLSN()
						llog.CommitUpTo(last, true)
						require.Equal(t, last, leader.AppliedLSN())

						follower := newReenqueueReplica(t, "follower")
						installed := newReenqueueReplica(t, "snapshot install")
						for _, r := range []*reenqueueReplica{follower, installed} {
							r.ship(t, llog, cancelLSN)
							if collector == "follower" {
								r.collect(t, cancelLSN)
							}
							if r == installed {
								r.install(t, ctx)
							}
							r.ship(t, llog, last)
						}
						replay := newReenqueueReplica(t, "replay")
						replay.ship(t, llog, last)

						accepted := timing == "collected" && collector == "leader"
						wantTarget := reenqueueView{}
						if accepted {
							wantTarget = reenqueueView{
								Found:      true,
								Payload:    "replacement",
								Pointer:    dst,
								EnqueueLSN: last,
							}
						}
						wantParent := reenqueueView{
							Found:      true,
							Payload:    "parent",
							Pointer:    src,
							EnqueueLSN: parent.LSN,
							InProgress: op == "commit_lease",
						}
						if op == "commit_lease" && accepted {
							wantParent = reenqueueView{}
						}
						for _, r := range []*reenqueueReplica{{name: "leader", tbl: leader}, follower, installed, replay} {
							require.Equal(t, last, r.tbl.AppliedLSN(), r.name)
							require.Equal(t, wantTarget, viewReenqueueItem(t, r.tbl, key), r.name)
							got := viewReenqueueItem(t, r.tbl, parent.ItemIDHash)
							require.Equal(t, wantParent, got, r.name)
							if accepted {
								// a replica that kept the tombstone must admit the next
								// request exactly as the leader that collected it.
								require.False(t, r.tbl.tombstones.blocksEnqueue(&Mutation{
									ItemIDHash: queue.HashItemID([]byte("after")),
									GroupID:    gid,
									Pointer:    dst,
								}), r.name)
							}
						}
					})
				}
			}
		}
	}
}

// TestReenqueueAfterFailoverMatchesOldPrimary collects a tombstone on the
// primary only, accepts a re-enqueue there, and then moves the primary to the
// follower that kept the tombstone.  the next request on the new primary must
// get the result the old primary gives.
func TestReenqueueAfterFailoverMatchesOldPrimary(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"item", "group", "pointer"} {
		t.Run(kind, func(t *testing.T) {
			leaderTbl, llog, clk, _, _ := newTestTable(t)
			leader := &reenqueueReplica{
				name: "old primary",
				tbl:  leaderTbl,
				log:  llog,
			}
			follower := newReenqueueReplica(t, "new primary")
			now := clk.NowMS()
			dst := makePtr(4, 0, 300)
			gid := makeGroupIDWithTS(now, 3)
			first := queue.EnqueueReq{
				Pointer: dst,
				GroupID: gid,
				ItemID:  []byte("first"),
				Payload: []byte("original"),
				AtMS:    now,
			}
			if kind == "item" {
				_, err := leader.tbl.Enqueue(ctx, first)
				require.NoError(t, err)
			}
			var err error
			switch kind {
			case "item":
				err = leader.tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    dst,
					ItemIDHash: queue.HashItemID(first.ItemID),
					GroupID:    gid,
				})
			case "group":
				err = leader.tbl.CancelGroup(ctx, queue.CancelGroupReq{
					GroupID:    gid,
					GroupScope: dst.Scope.L4,
				})
			case "pointer":
				err = leader.tbl.CancelPointer(ctx, dst)
			}
			require.NoError(t, err)
			cancelLSN := llog.LastLSN()
			follower.ship(t, llog, cancelLSN)
			leader.collect(t, cancelLSN)

			first.Payload = []byte("replacement")
			_, err = leader.tbl.Enqueue(ctx, first)
			require.NoError(t, err)
			follower.ship(t, llog, llog.LastLSN())
			leader.shipped = llog.LastLSN()

			follower.promote()
			second := first
			second.ItemID = []byte("second")
			second.Payload = []byte("second")
			if kind == "item" {
				// the same item comes back after a worker finishes it.
				claim, err := follower.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:  dst,
					MaxItems: 1,
					ClientID: "worker",
				})
				require.NoError(t, err)
				require.Len(t, claim.Items, 1)
				require.NoError(t, follower.tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: claim.Items[0].ItemIDHash,
					LeaseToken: claim.Items[0].LeaseToken,
					ClientID:   "worker",
				}))
				second.ItemID = first.ItemID
			}
			_, err = follower.tbl.Enqueue(ctx, second)
			require.NoError(t, err, "the new primary rejects a request that the old primary accepts")
			leader.ship(t, follower.log, follower.log.LastLSN())

			want := viewReenqueueItem(t, follower.tbl, queue.HashItemID(second.ItemID))
			require.True(t, want.Found)
			require.Equal(t, "second", want.Payload)
			require.Equal(t, follower.tbl.AppliedLSN(), leader.tbl.AppliedLSN())
			require.Equal(t, want, viewReenqueueItem(t, leader.tbl, queue.HashItemID(second.ItemID)))
		})
	}
}

// TestSamePointerRequeueAfterFailoverKeepsItem puts an item on a pointer that
// only the follower still has a tombstone for.  after failover, a requeue that
// names the same pointer must keep the item on both replicas.
func TestSamePointerRequeueAfterFailoverKeepsItem(t *testing.T) {
	ctx := context.Background()
	for _, arrival := range []string{"enqueue", "move"} {
		t.Run(arrival, func(t *testing.T) {
			leaderTbl, llog, clk, _, _ := newTestTable(t)
			leader := &reenqueueReplica{
				name: "old primary",
				tbl:  leaderTbl,
				log:  llog,
			}
			follower := newReenqueueReplica(t, "new primary")
			now := clk.NowMS()
			src := makePtr(5, 0, 400)
			dst := makePtr(5, 0, 401)
			item := queue.EnqueueReq{
				Pointer: dst,
				GroupID: makeGroupIDWithTS(now, 4),
				ItemID:  []byte("kept"),
				Payload: []byte("kept"),
				AtMS:    now,
			}
			key := queue.HashItemID(item.ItemID)
			if arrival == "move" {
				item.Pointer = src
				_, err := leader.tbl.Enqueue(ctx, item)
				require.NoError(t, err)
			}
			require.NoError(t, leader.tbl.CancelPointer(ctx, dst))
			cancelLSN := llog.LastLSN()
			follower.ship(t, llog, cancelLSN)
			leader.collect(t, cancelLSN)

			if arrival == "move" {
				claim, err := leader.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:  src,
					MaxItems: 1,
					ClientID: "worker",
				})
				require.NoError(t, err)
				require.Len(t, claim.Items, 1)
				require.NoError(t, leader.tbl.Requeue(ctx, queue.RequeueReq{
					ItemIDHash: key,
					LeaseToken: claim.Items[0].LeaseToken,
					NewPointer: &dst,
					NewAtMS:    now,
					ClientID:   "worker",
				}))
			} else {
				_, err := leader.tbl.Enqueue(ctx, item)
				require.NoError(t, err)
			}
			follower.ship(t, llog, llog.LastLSN())
			leader.shipped = llog.LastLSN()
			before := viewReenqueueItem(t, leader.tbl, key)
			require.True(t, before.Found)
			require.Equal(t, dst, before.Pointer)
			require.Equal(t, before, viewReenqueueItem(t, follower.tbl, key))
			_, kept := follower.tbl.tombstones.IsPointerCanceled(dst.PointerHash())
			require.True(t, kept)

			follower.promote()
			claim, err := follower.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  dst,
				MaxItems: 1,
				ClientID: "worker",
			})
			require.NoError(t, err)
			require.Len(t, claim.Items, 1)
			require.NoError(t, follower.tbl.Requeue(ctx, queue.RequeueReq{
				ItemIDHash: key,
				LeaseToken: claim.Items[0].LeaseToken,
				NewPointer: &dst,
				NewAtMS:    now + 1000,
				ClientID:   "worker",
			}))
			leader.ship(t, follower.log, follower.log.LastLSN())

			want := before
			want.InProgress = false
			for _, r := range []*reenqueueReplica{leader, follower} {
				require.Equal(t, follower.tbl.AppliedLSN(), r.tbl.AppliedLSN(), r.name)
				require.Equal(t, want, viewReenqueueItem(t, r.tbl, key), r.name)
			}
		})
	}
}

// TestSupersedeItemFailureMarksShardUnhealthy checks that a replica that
// cannot replace an item tombstone stops 0x13 checkpoints.  without this, only
// that replica keeps the tombstone and rejects the next re-enqueue.
func TestSupersedeItemFailureMarksShardUnhealthy(t *testing.T) {
	tbl, _, _, _, _ := newTestTable(t)
	key := queue.HashItemID([]byte("closed"))
	require.NoError(t, tbl.tombstones.AddItem(key, 5))
	require.NoError(t, tbl.tombstones.superseded.Close())

	tbl.supersedeItemTombLocked(key, 7)
	require.Error(t, tbl.LastColdIdxFatalError())
	_, ok := tbl.tombstones.IsItemCanceled(key)
	require.True(t, ok)
}
