package engine

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestColdClaimKeepsItemReadable stops a claim before the cold item is in
// progress.  readers must find the item then, and also when the claim ends
// after they searched the in-memory state and before they search cold storage.
func TestColdClaimKeepsItemReadable(t *testing.T) {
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
		{
			name: "GetItem during claim",
			read: getItem,
		},
		{
			name: "ItemsByGroup during claim",
			read: byGroup,
		},
		{
			name:      "GetItem across claim",
			read:      getItem,
			readPoint: "queue.get_item.before_dead_check",
		},
		{
			name:      "ItemsByGroup across claim",
			read:      byGroup,
			readPoint: "queue.items_by_group.before_cold_scan",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testColdClaimRead(t, tc.readPoint, tc.read)
		})
	}
}

func testColdClaimRead(t *testing.T, readPoint string, read func(*Table, [16]byte, queue.ItemKey) (bool, error)) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(5152))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       128 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/i",
		FS:            vfs.NewMem(),
		MemTableBytes: 1 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = idx.Close() }()
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:    8,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: idx,
		MaxKHot:   4,
		MinKHot:   1,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 200, 1)
	gid := makeGroupIDWithTS(now, 3001)
	ids := []string{"a", "b", "c", "d", "e", "f"}
	for i, id := range ids {
		_, err := tbl.Enqueue(t.Context(), queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    now + int64(i+1),
			Payload: []byte("pl"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(ptr, 1, tbl.Stats().AppliedLSN))
	id := ids[len(ids)-1]
	key := queue.HashItemID([]byte(id))
	item, err := tbl.GetItem(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, queue.ItemLocCold, item.Location)

	// ClaimBatch moves cold items to memory first.  a replicated claim takes
	// the item directly from cold storage.
	clk.Advance(time.Second)
	now = clk.NowMS()
	lsn := tbl.Stats().AppliedLSN + 1
	require.NoError(t, tbl.AddReplicated(lsn, AppendMutations(nil, []Mutation{{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     key,
		GroupID:        gid,
		AtMS:           item.AtMS,
		EnqueueLSN:     item.EnqueueLSN,
		ExpectedMutLSN: item.EnqueueLSN,
		NowMS:          now,
		LeaseToken:     tbl.leaseTokenPrefix | 777,
		LeaseExpiresAt: now + 30_000,
		OwnerID:        [16]byte{1},
		ItemID:         []byte(id),
		Payload:        []byte("pl"),
	}})))
	tbl.committed.Store(lsn)
	tbl.SetPersistedCommitLSN(lsn)

	claimStopped, claimGo := make(chan struct{}), make(chan struct{})
	readStopped, readGo := make(chan struct{}), make(chan struct{})
	var claimOnce, readOnce sync.Once
	releaseClaim := sync.OnceFunc(func() { close(claimGo) })
	releaseRead := sync.OnceFunc(func() { close(readGo) })
	sim.SetPointHook(func(point string) {
		switch {
		case point == "queue.claim.before_cold_in_progress":
			claimOnce.Do(func() {
				close(claimStopped)
				<-claimGo
			})
		case readPoint != "" && point == readPoint:
			readOnce.Do(func() {
				close(readStopped)
				<-readGo
			})
		}
	})
	defer sim.SetPointHook(nil)
	// table close waits for the locks of a stopped claim or read.
	defer releaseClaim()
	defer releaseRead()
	await := func(what string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}

	claimDone, readDone := make(chan struct{}), make(chan struct{})
	var claimErr, readErr error
	var found bool
	go func() {
		defer close(claimDone)
		claimErr = tbl.Apply(lsn)
	}()
	await("the claim of a cold item", claimStopped)
	go func() {
		defer close(readDone)
		found, readErr = read(tbl, gid, key)
	}()
	if readPoint != "" {
		await("the reader", readStopped)
		releaseClaim()
		await("the claim", claimDone)
		releaseRead()
	}
	await("the read", readDone)
	releaseClaim()
	await("the claim", claimDone)
	require.NoError(t, claimErr)
	require.True(t, found, "a live item was reported missing: %v", readErr)

	item, err = tbl.GetItem(t.Context(), key)
	require.NoError(t, err)
	require.True(t, item.InProgress)
}
