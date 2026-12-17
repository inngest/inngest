package engine

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

const coldClaimPoint = "queue.claim.before_cold_in_progress"

// TestColdClaimKeepsItemReadable stops a claim before the cold item is in
// progress.  readers must find the item then, and also when the claim ends
// after they searched the in-memory state and before they search cold storage.
func TestColdClaimKeepsItemReadable(t *testing.T) {
	const wait = 20 * time.Second
	getItem := func(tbl *Table, _ [16]byte, key queue.ItemKey) (bool, error) {
		item, err := tbl.GetItem(context.Background(), key)
		return err == nil && item.ItemIDHash == key, err
	}
	byGroup := func(tbl *Table, gid [16]byte, key queue.ItemKey) (bool, error) {
		resp, err := tbl.ItemsByGroup(context.Background(), gid)
		return slices.ContainsFunc(resp.Items, func(s queue.GroupJobSummary) bool {
			return s.ItemIDHash == key
		}), err
	}
	for _, tc := range []struct {
		name string
		read func(*Table, [16]byte, queue.ItemKey) (bool, error)
		// readPoint is empty when the read runs while the claim is stopped.
		readPoint string
	}{
		{name: "GetItem during claim", read: getItem},
		{name: "ItemsByGroup during claim", read: byGroup},
		{name: "GetItem across claim", read: getItem, readPoint: "queue.get_item.before_dead_check"},
		{name: "ItemsByGroup across claim", read: byGroup, readPoint: "queue.items_by_group.before_cold_scan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/i",
				FS:            vfs.NewMem(),
				MemTableBytes: 1 << 20,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer idx.Close()
			e := openRealEnv(t, 1, nil, func(o *ShardOptions) {
				o.ColdIndex = idx
				o.MaxKHot = 1
				o.MinKHot = 1
			})
			defer e.sh.Close()
			tbl := e.sh.Table()
			ptr := perfTestPtr(9, 1, 1, 1, 1)
			gid := makeGroupIDWithTS(1, 1)
			for _, id := range []string{"a", "b", "c", "d"} {
				if _, err := tbl.Enqueue(t.Context(), queue.EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte(id),
					AtMS:    e.clk.NowMS(),
					Payload: make([]byte, 200),
				}); err != nil {
					t.Fatal(err)
				}
			}
			resp, err := tbl.ItemsByGroup(t.Context(), gid)
			if err != nil {
				t.Fatal(err)
			}
			var cold []queue.ItemKey
			for _, it := range resp.Items {
				if it.InCold {
					cold = append(cold, it.ItemIDHash)
				}
			}
			if len(cold) == 0 {
				t.Fatal("no item is in cold storage")
			}

			claimStopped, claimGo := make(chan struct{}), make(chan struct{})
			readStopped, readGo := make(chan struct{}), make(chan struct{})
			var claimOnce, readOnce, releaseOnce sync.Once
			sim.SetPointHook(func(point string) {
				switch {
				case point == coldClaimPoint:
					claimOnce.Do(func() {
						close(claimStopped)
						<-claimGo
					})
				case tc.readPoint != "" && point == tc.readPoint:
					readOnce.Do(func() {
						close(readStopped)
						<-readGo
					})
				}
			})
			defer sim.SetPointHook(nil)
			releaseClaim := func() { releaseOnce.Do(func() { close(claimGo) }) }
			defer releaseClaim()
			await := func(what string, ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(wait):
					t.Fatalf("timed out waiting for %s", what)
				}
			}

			claimDone := make(chan struct{})
			var claimed queue.ClaimBatchResp
			var claimErr error
			go func() {
				defer close(claimDone)
				claimed, claimErr = tbl.ClaimBatch(context.Background(), queue.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   4,
					LeaseTTLMS: 60_000,
				})
			}()
			await("the claim of a cold item", claimStopped)

			missing := make(chan queue.ItemKey, len(cold))
			readErrs := make(chan error, len(cold))
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				for _, key := range cold {
					found, err := tc.read(tbl, gid, key)
					if !found {
						missing <- key
						readErrs <- err
					}
				}
			}()
			if tc.readPoint != "" {
				await("the reader", readStopped)
				releaseClaim()
				await("the claim", claimDone)
				close(readGo)
			}
			await("the reads", readDone)
			releaseClaim()
			await("the claim", claimDone)
			if claimErr != nil {
				t.Fatal(claimErr)
			}
			if !slices.ContainsFunc(claimed.Items, func(it queue.ClaimedItem) bool {
				return slices.Contains(cold, it.ItemIDHash)
			}) {
				t.Fatal("the claim took no cold item")
			}
			if n := len(missing); n > 0 {
				t.Fatalf("%d of %d live items were reported missing, first error %v", n, len(cold), <-readErrs)
			}
		})
	}
}
