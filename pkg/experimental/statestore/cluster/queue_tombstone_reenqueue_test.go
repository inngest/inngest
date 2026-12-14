package cluster_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	q "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestQueueTombstoneStaggeredGCReenqueue collects tombstones on one replica
// only.  a re-enqueue of a canceled item ID, group ID or pointer, a CommitLease
// successor and a Requeue to a new pointer must give the same items on the
// primary and the follower at the same applied LSN, also after a transfer.
func TestQueueTombstoneStaggeredGCReenqueue(t *testing.T) {
	setupTwoNodeCluster := func(t *testing.T, seed uint64) (context.Context, *gateCluster, *queueGateWorkload, q.PointerKey, [16]byte, cluster.ShardRow) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		t.Cleanup(cancel)

		opts := gateClusterOpts{
			baseMS: 1_750_000_000_000,
			nodes: []gateNodeSpec{
				{ID: "n1", AZ: "az-a"},
				{ID: "n2", AZ: "az-b"},
			},
			rf:            2,
			partitionable: true,
		}
		f := &queueGateFactory{}
		f.ConfigureNode(&opts, 1)
		// automatic maintenance stays off.  the test picks the replica that
		// collects each tombstone.
		opts.queueMaintInterval = time.Hour

		gc := newGateCluster(t, opts)
		w := f.NewWorkload(t, gc, seed).(*queueGateWorkload)
		ptr, gid := w.makePointer(1)
		row, ok := gc.coord.Table().RouteQueueGroup(ptr.Scope.L4)
		require.True(t, ok)
		require.Len(t, row.InSync, 2)
		return ctx, gc, w, ptr, gid, row
	}

	followerOf := func(t *testing.T, row cluster.ShardRow) string {
		t.Helper()
		for _, nid := range row.InSync {
			if nid != row.Primary {
				return nid
			}
		}
		t.Fatal("no follower in InSync")
		return ""
	}

	transferAndVerify := func(t *testing.T, ctx context.Context, gc *gateCluster, ptr q.PointerKey, row cluster.ShardRow, to string, itemHash q.ItemKey, wantPayload []byte) {
		t.Helper()
		readReq := q.GetItemReq{ItemIDHash: itemHash, Pointer: &ptr, GroupScope: ptr.Scope.L4}
		before, err := gc.client.QueueGetItem(ctx, readReq)
		require.NoError(t, err)
		require.Equal(t, wantPayload, before.Payload)

		gateRunWithClock(t, gc, func() { err = gc.client.TransferPrimary(ctx, row.ShardID, to) })
		require.NoError(t, err)
		gc.sendAllReports(ctx)
		_, err = gc.client.RefreshTable(ctx)
		require.NoError(t, err)
		row2, ok := gc.coord.Table().RouteQueueGroup(ptr.Scope.L4)
		require.True(t, ok)
		require.Equal(t, to, row2.Primary)

		var after q.StoredItem
		gateRunWithClock(t, gc, func() { after, err = gc.client.QueueGetItem(ctx, readReq) })
		require.NoError(t, err)
		require.Equal(t, wantPayload, after.Payload)
	}

	assertEqualWatermarksAndItem := func(t *testing.T, ctx context.Context, gc *gateCluster, row cluster.ShardRow, itemHash q.ItemKey, wantPayload []byte) {
		t.Helper()
		var refC, refA uint64
		for i, nid := range row.InSync {
			sh := gc.nodes[nid].QueueShard(row.ShardID)
			c, a := sh.CommittedLSN(), sh.AppliedLSN()
			require.Equal(t, c, a, "node=%s C != A", nid)
			if i == 0 {
				refC, refA = c, a
			} else {
				require.Equal(t, refC, c, "node=%s committed LSN mismatch", nid)
				require.Equal(t, refA, a, "node=%s applied LSN mismatch", nid)
			}
			it, err := sh.Table().GetItem(ctx, itemHash)
			require.NoError(t, err, "acknowledged replacement absent on %s (primary=%v)", nid, nid == row.Primary)
			require.Equal(t, wantPayload, it.Payload)
		}
	}

	t.Run("cancel_item", func(t *testing.T) {
		ctx, gc, w, ptr, gid, row := setupTwoNodeCluster(t, 702142)
		primary := gc.nodes[row.Primary]
		ps := primary.QueueShard(row.ShardID)

		req := q.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("reuse-item"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS() + 60_000,
			Payload: []byte("original"),
		}
		resp, err := gc.client.QueueEnqueue(ctx, req)
		require.NoError(t, err)
		require.NoError(t, gc.client.QueueCancelItem(ctx, q.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: resp.ItemIDHash,
			GroupID:    gid,
		}))
		w.DrainAllReplicas(t, ctx, "cancel-item", nil)
		for _, nid := range row.InSync {
			sh := gc.nodes[nid].QueueShard(row.ShardID)
			_, err := sh.Table().GetItem(ctx, resp.ItemIDHash)
			require.ErrorIs(t, err, q.ErrNotFound)
		}

		// only the primary reclaims WAL and runs MaintainCold.  the follower
		// keeps the item tombstone.
		_, err = primary.ReclaimSharedWAL()
		require.NoError(t, err)
		m, err := ps.MaintainCold(ctx, gc.clk.NowMS())
		require.NoError(t, err)
		require.Positive(t, m.TombstonesGCd)

		// the same item ID comes back with a new payload.
		req.Payload = []byte("replacement-item")
		_, err = gc.client.QueueEnqueue(ctx, req)
		require.NoError(t, err)
		w.DrainAllReplicas(t, ctx, "reenqueue-item", nil)

		assertEqualWatermarksAndItem(t, ctx, gc, row, resp.ItemIDHash, req.Payload)
		transferAndVerify(t, ctx, gc, ptr, row, followerOf(t, row), resp.ItemIDHash, req.Payload)
	})

	t.Run("cancel_group", func(t *testing.T) {
		ctx, gc, w, ptr, gid, row := setupTwoNodeCluster(t, 702143)
		primary := gc.nodes[row.Primary]
		ps := primary.QueueShard(row.ShardID)

		origReq := q.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("grp-orig"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS(),
			Payload: []byte("original-group-item"),
		}
		origResp, err := gc.client.QueueEnqueue(ctx, origReq)
		require.NoError(t, err)
		require.NoError(t, gc.client.QueueCancelGroup(ctx, q.CancelGroupReq{
			GroupID:    gid,
			GroupScope: ptr.Scope.L4,
		}))
		w.DrainAllReplicas(t, ctx, "cancel-group", nil)
		for _, nid := range row.InSync {
			sh := gc.nodes[nid].QueueShard(row.ShardID)
			_, err := sh.Table().GetItem(ctx, origResp.ItemIDHash)
			require.ErrorIs(t, err, q.ErrNotFound)
		}

		// the primary collects the group tombstone.  the follower keeps it.
		_, err = primary.ReclaimSharedWAL()
		require.NoError(t, err)
		m, err := ps.MaintainCold(ctx, gc.clk.NowMS())
		require.NoError(t, err)
		require.Positive(t, m.TombstonesGCd)

		// a new item goes into the canceled group.
		replReq := q.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("grp-replacement"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS(),
			Payload: []byte("replacement-group-item"),
		}
		replResp, err := gc.client.QueueEnqueue(ctx, replReq)
		require.NoError(t, err)
		w.DrainAllReplicas(t, ctx, "reenqueue-group", nil)

		assertEqualWatermarksAndItem(t, ctx, gc, row, replResp.ItemIDHash, replReq.Payload)
		to := followerOf(t, row)
		transferAndVerify(t, ctx, gc, ptr, row, to, replResp.ItemIDHash, replReq.Payload)

		// the new primary keeps the older group tombstone.  the new item must
		// still claim, extend and ack.
		var clm q.ClaimBatchResp
		gateRunWithClock(t, gc, func() {
			clm, err = gc.client.QueueClaimBatch(ctx, q.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1,
				LeaseTTLMS: 10_000,
				ClientID:   "w-group",
			})
		})
		require.NoError(t, err)
		require.Len(t, clm.Items, 1)
		require.Equal(t, replResp.ItemIDHash, clm.Items[0].ItemIDHash)

		gateRunWithClock(t, gc, func() {
			_, err = gc.client.QueueExtendLease(ctx, q.ExtendLeaseReq{
				ItemIDHash:    clm.Items[0].ItemIDHash,
				LeaseToken:    clm.Items[0].LeaseToken,
				NewLeaseTTLMS: 15_000,
				ClientID:      "w-group",
			})
		})
		require.NoError(t, err)

		gateRunWithClock(t, gc, func() {
			err = gc.client.QueueAckLease(ctx, q.AckLeaseReq{
				ItemIDHash: clm.Items[0].ItemIDHash,
				LeaseToken: clm.Items[0].LeaseToken,
				ClientID:   "w-group",
			})
		})
		require.NoError(t, err)
	})

	t.Run("cancel_pointer", func(t *testing.T) {
		ctx, gc, w, ptr, gid, row := setupTwoNodeCluster(t, 702144)
		primary := gc.nodes[row.Primary]
		ps := primary.QueueShard(row.ShardID)

		origReq := q.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("ptr-orig"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS() + 60_000,
			Payload: []byte("original-ptr-item"),
		}
		origResp, err := gc.client.QueueEnqueue(ctx, origReq)
		require.NoError(t, err)
		require.NoError(t, gc.client.QueueCancelPointer(ctx, ptr))
		w.DrainAllReplicas(t, ctx, "cancel-pointer", nil)
		for _, nid := range row.InSync {
			sh := gc.nodes[nid].QueueShard(row.ShardID)
			_, err := sh.Table().GetItem(ctx, origResp.ItemIDHash)
			require.ErrorIs(t, err, q.ErrNotFound)
		}

		// the primary collects the pointer tombstone.  the follower keeps it.
		_, err = primary.ReclaimSharedWAL()
		require.NoError(t, err)
		m, err := ps.MaintainCold(ctx, gc.clk.NowMS())
		require.NoError(t, err)
		require.Positive(t, m.TombstonesGCd)

		// a new item goes onto the canceled pointer.
		replReq := q.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("ptr-replacement"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS() + 60_000,
			Payload: []byte("replacement-ptr-item"),
		}
		replResp, err := gc.client.QueueEnqueue(ctx, replReq)
		require.NoError(t, err)
		w.DrainAllReplicas(t, ctx, "reenqueue-pointer", nil)

		assertEqualWatermarksAndItem(t, ctx, gc, row, replResp.ItemIDHash, replReq.Payload)
		transferAndVerify(t, ctx, gc, ptr, row, followerOf(t, row), replResp.ItemIDHash, replReq.Payload)
	})

	t.Run("commit_lease_successor_after_cancel_item", func(t *testing.T) {
		ctx, gc, w, ptr, gid, row := setupTwoNodeCluster(t, 702145)
		primary := gc.nodes[row.Primary]
		ps := primary.QueueShard(row.ShardID)

		// the successor ID is enqueued and canceled before the parent commits.
		parentResp, err := gc.client.QueueEnqueue(ctx, q.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cl-parent"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS(),
			Payload: []byte("parent-payload"),
		})
		require.NoError(t, err)
		succID := []byte("cl-succ-reuse")
		succResp, err := gc.client.QueueEnqueue(ctx, q.EnqueueReq{
			Pointer: ptr,
			ItemID:  succID,
			GroupID: gid,
			AtMS:    gc.clk.NowMS() + 60_000,
			Payload: []byte("succ-original"),
		})
		require.NoError(t, err)
		require.NoError(t, gc.client.QueueCancelItem(ctx, q.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: succResp.ItemIDHash,
			GroupID:    gid,
		}))
		w.DrainAllReplicas(t, ctx, "cancel-succ", nil)

		// the primary collects the item tombstone.  the follower keeps it.
		_, err = primary.ReclaimSharedWAL()
		require.NoError(t, err)
		m, err := ps.MaintainCold(ctx, gc.clk.NowMS())
		require.NoError(t, err)
		require.Positive(t, m.TombstonesGCd)

		// the parent commits with the canceled successor ID in one record.
		clm, err := gc.client.QueueClaimBatch(ctx, q.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "w-cl",
		})
		require.NoError(t, err)
		require.Len(t, clm.Items, 1)
		require.Equal(t, parentResp.ItemIDHash, clm.Items[0].ItemIDHash)

		wantPayload := []byte("succ-replacement")
		resps, err := gc.client.QueueCommitLease(ctx, q.CommitLeaseReq{
			Ack: q.AckLeaseReq{
				ItemIDHash: clm.Items[0].ItemIDHash,
				LeaseToken: clm.Items[0].LeaseToken,
				ClientID:   "w-cl",
			},
			Next: []q.EnqueueReq{
				{
					Pointer: ptr,
					ItemID:  succID,
					GroupID: gid,
					AtMS:    gc.clk.NowMS() + 60_000,
					Payload: wantPayload,
				},
			},
		})
		require.NoError(t, err)
		require.Len(t, resps, 1)
		require.Equal(t, succResp.ItemIDHash, resps[0].ItemIDHash)
		w.DrainAllReplicas(t, ctx, "commit-lease-succ", nil)

		assertEqualWatermarksAndItem(t, ctx, gc, row, succResp.ItemIDHash, wantPayload)
		transferAndVerify(t, ctx, gc, ptr, row, followerOf(t, row), succResp.ItemIDHash, wantPayload)
	})

	t.Run("requeue_move_after_cancel_pointer", func(t *testing.T) {
		ctx, gc, w, ptrA, gid, row := setupTwoNodeCluster(t, 702146)
		primary := gc.nodes[row.Primary]
		ps := primary.QueueShard(row.ShardID)

		// ptrB has the same L4 scope, so it is on the same shard.
		ptrB := ptrA
		ptrB.BucketID = ptrA.BucketID + 1

		// only the primary collects the tombstone of ptrB.
		require.NoError(t, gc.client.QueueCancelPointer(ctx, ptrB))
		w.DrainAllReplicas(t, ctx, "cancel-ptrB", nil)

		_, err := primary.ReclaimSharedWAL()
		require.NoError(t, err)
		m, err := ps.MaintainCold(ctx, gc.clk.NowMS())
		require.NoError(t, err)
		require.Positive(t, m.TombstonesGCd)

		// the item starts on ptrA and a Requeue moves it to ptrB.
		wantPayload := []byte("moved-to-ptrB")
		enqResp, err := gc.client.QueueEnqueue(ctx, q.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("move-item"),
			GroupID: gid,
			AtMS:    gc.clk.NowMS(),
			Payload: wantPayload,
		})
		require.NoError(t, err)

		clm, err := gc.client.QueueClaimBatch(ctx, q.ClaimBatchReq{
			Pointer:    ptrA,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "w-move",
		})
		require.NoError(t, err)
		require.Len(t, clm.Items, 1)

		require.NoError(t, gc.client.QueueRequeue(ctx, q.RequeueReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
			NewAtMS:    gc.clk.NowMS() + 60_000,
			NewPointer: &ptrB,
			ClientID:   "w-move",
		}))
		w.DrainAllReplicas(t, ctx, "requeue-move", nil)

		assertEqualWatermarksAndItem(t, ctx, gc, row, enqResp.ItemIDHash, wantPayload)
		transferAndVerify(t, ctx, gc, ptrB, row, followerOf(t, row), enqResp.ItemIDHash, wantPayload)
	})

	t.Run("move_older_item_and_requeue_after_transfer", func(t *testing.T) {
		ctx, gc, w, src, gid, row := setupTwoNodeCluster(t, 702147)
		dst := src
		dst.BucketID++
		parent := q.EnqueueReq{Pointer: src, GroupID: gid, ItemID: []byte("moved"), AtMS: gc.clk.NowMS(), Payload: []byte("keep")}
		resp, err := gc.client.QueueEnqueue(ctx, parent)
		require.NoError(t, err)
		require.NoError(t, gc.client.QueueCancelPointer(ctx, dst))
		w.DrainAllReplicas(t, ctx, "destination canceled", nil)
		primary := gc.nodes[row.Primary]
		_, err = primary.ReclaimSharedWAL()
		require.NoError(t, err)
		stats, err := primary.QueueShard(row.ShardID).MaintainCold(ctx, gc.clk.NowMS())
		require.NoError(t, err)
		require.Positive(t, stats.TombstonesGCd)

		claim := func(ptr q.PointerKey) q.AckLeaseReq {
			t.Helper()
			var c q.ClaimBatchResp
			gateRunWithClock(t, gc, func() {
				c, err = gc.client.QueueClaimBatch(ctx, q.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "worker"})
			})
			require.NoError(t, err)
			require.Len(t, c.Items, 1)
			require.Equal(t, resp.ItemIDHash, c.Items[0].ItemIDHash)
			require.Equal(t, resp.LSN, c.Items[0].EnqueueLSN)
			return q.AckLeaseReq{ItemIDHash: resp.ItemIDHash, LeaseToken: c.Items[0].LeaseToken, ClientID: "worker"}
		}
		requeue := func(from q.PointerKey) {
			t.Helper()
			ack := claim(from)
			gateRunWithClock(t, gc, func() {
				err = gc.client.QueueRequeue(ctx, q.RequeueReq{ItemIDHash: ack.ItemIDHash, LeaseToken: ack.LeaseToken, ClientID: ack.ClientID, NewPointer: &dst, NewAtMS: gc.clk.NowMS()})
			})
			require.NoError(t, err)
			w.DrainAllReplicas(t, ctx, "item requeued", nil)
			assertEqualWatermarksAndItem(t, ctx, gc, row, resp.ItemIDHash, parent.Payload)
		}
		requeue(src)
		transferAndVerify(t, ctx, gc, dst, row, followerOf(t, row), resp.ItemIDHash, parent.Payload)
		requeue(dst)
		next := parent
		next.Pointer = dst
		next.ItemID = []byte("successor")
		ack := claim(dst)
		_, err = gc.client.QueueCommitLease(ctx, q.CommitLeaseReq{Ack: ack, Next: []q.EnqueueReq{next}})
		require.NoError(t, err)
		w.DrainAllReplicas(t, ctx, "successor after transfer", nil)
		assertEqualWatermarksAndItem(t, ctx, gc, row, q.HashItemID(next.ItemID), next.Payload)
	})

	for _, op := range []string{"enqueue", "commit_lease", "move"} {
		for _, collect := range []string{"primary", "follower"} {
			t.Run(op+"_during_cancel_gc_"+collect, func(t *testing.T) {
				ctx, gc, w, src, gid, row := setupTwoNodeCluster(t, 702148)
				dst := src
				dst.BucketID++
				parent := q.EnqueueReq{Pointer: src, GroupID: gid, ItemID: []byte("parent"), AtMS: gc.clk.NowMS(), Payload: []byte("initial")}
				resp, err := gc.client.QueueEnqueue(ctx, parent)
				require.NoError(t, err)
				c, err := gc.client.QueueClaimBatch(ctx, q.ClaimBatchReq{Pointer: src, MaxItems: 1, LeaseTTLMS: 60_000, ClientID: "worker"})
				require.NoError(t, err)
				require.Len(t, c.Items, 1)
				ack := q.AckLeaseReq{ItemIDHash: resp.ItemIDHash, LeaseToken: c.Items[0].LeaseToken, ClientID: "worker"}
				next := q.EnqueueReq{Pointer: dst, GroupID: [16]byte{5}, ItemID: []byte("next"), AtMS: gc.clk.NowMS(), Payload: []byte("replacement")}
				w.DrainAllReplicas(t, ctx, "before cancellation", nil)

				point := "queue.enqueue.before_stage"
				if op == "enqueue" && collect == "primary" {
					// maintenance needs the same stripe as enqueue.  pause before
					// taking it so the primary can collect the tombstone.
					point = "queue.enqueue.before_stripe"
				} else if op == "move" {
					point = "queue.move.before_stage"
				}
				ready, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				sim.SetPointHook(func(p string) {
					if p == point {
						close(ready)
						select {
						case <-resume:
						case <-ctx.Done():
							t.Error("timed out waiting for cancellation and collection")
						}
					}
				})
				defer sim.SetPointHook(nil)
				done := make(chan error, 1)
				go func() {
					var err error
					switch op {
					case "enqueue":
						_, err = gc.client.QueueEnqueue(ctx, next)
					case "commit_lease":
						_, err = gc.client.QueueCommitLease(ctx, q.CommitLeaseReq{Ack: ack, Next: []q.EnqueueReq{next}})
					case "move":
						err = gc.client.QueueRequeue(ctx, q.RequeueReq{ItemIDHash: resp.ItemIDHash, LeaseToken: ack.LeaseToken, NewAtMS: gc.clk.NowMS(), ClientID: "worker", NewPointer: &dst})
					}
					done <- err
				}()
				select {
				case <-ready:
				case err := <-done:
					t.Fatalf("operation returned before staging with %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if op == "enqueue" {
					require.NoError(t, gc.client.QueueCancelGroup(ctx, q.CancelGroupReq{GroupID: next.GroupID, GroupScope: dst.Scope.L4}))
				} else {
					require.NoError(t, gc.client.QueueCancelPointer(ctx, dst))
				}
				w.DrainAllReplicas(t, ctx, "cancellation committed", nil)
				node := gc.nodes[row.Primary]
				if collect == "follower" {
					node = gc.nodes[followerOf(t, row)]
				}
				_, err = node.ReclaimSharedWAL()
				require.NoError(t, err)
				stats, err := node.QueueShard(row.ShardID).MaintainCold(ctx, gc.clk.NowMS())
				require.NoError(t, err)
				require.Positive(t, stats.TombstonesGCd)
				release()
				err = <-done
				if op == "move" || collect == "primary" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, q.ErrCanceled)
				}
				w.DrainAllReplicas(t, ctx, "after cancellation", nil)
				want := gc.nodes[row.Primary].QueueShard(row.ShardID).CommittedLSN()
				for _, n := range row.InSync {
					s := gc.nodes[n].QueueShard(row.ShardID)
					require.Equal(t, want, s.AppliedLSN())
					cur, e := s.Table().GetItem(ctx, resp.ItemIDHash)
					switch {
					case op == "move" && collect == "primary":
						require.NoError(t, e)
						require.Equal(t, dst, cur.Pointer)
						require.Equal(t, resp.LSN, cur.EnqueueLSN)
					case op == "move" || (op == "commit_lease" && collect == "primary"):
						require.ErrorIs(t, e, q.ErrNotFound)
					default:
						require.NoError(t, e)
						require.True(t, cur.InProgress)
					}
					got, e := s.Table().GetItem(ctx, q.HashItemID(next.ItemID))
					if op != "move" && collect == "primary" {
						require.NoError(t, e)
						require.Equal(t, next.Payload, got.Payload)
					} else {
						require.ErrorIs(t, e, q.ErrNotFound)
					}
				}
			})
		}
	}
}
