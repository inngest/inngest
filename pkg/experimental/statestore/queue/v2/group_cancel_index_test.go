package queuev2

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/zeebo/xxh3"
)

func assertGroupCancelsCount(t *testing.T, tr *trackerStore, wantGroups int) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.groupCancels) != wantGroups {
		t.Fatalf("groupCancels has %d entries, want %d", len(tr.groupCancels), wantGroups)
	}
}

func TestColdCandidateFilterCostIndependentOfGroupCancelCount(t *testing.T) {
	cost := func(cancels int) time.Duration {
		tr := newTrackerStore()
		for i := range cancels {
			var gid [16]byte
			binary.BigEndian.PutUint64(gid[8:], uint64(i+1))
			tr.addGroupCancel(gid, 1<<40, 1)
		}
		items := make([]coldstore.ColdItem, 32)
		for i := range items {
			items[i].EnqueueSeq = uint64(i + 1)
			binary.BigEndian.PutUint64(items[i].GroupID[8:], uint64(i+1_000_000))
		}
		dst := make([]coldstore.ColdItem, 0, len(items))
		best := time.Duration(math.MaxInt64)
		for range 30 {
			start := time.Now()
			for range 4 {
				kept, needPayload := tr.filterColdCandidatesMeta(queue.PointerKey{}, items, dst)
				if len(kept) != len(items) || needPayload {
					t.Fatalf("kept=%d needPayload=%v, want %d live items and no payload check", len(kept), needPayload, len(items))
				}
				if tr.isGroupCanceledAt(items[0].GroupID, 1) {
					t.Fatal("live group reported as canceled")
				}
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	small, large := cost(1_000), cost(100_000)
	// a scan of all cancels makes this ratio about 100.
	if large > 25*max(small, time.Microsecond) {
		t.Fatalf("filter cost grows with cancel count: 1k cancels %v, 100k cancels %v", small, large)
	}
}

func TestGroupCancelsPrunedAcrossCheckpointBehindSleeper(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 911, clk, 911, 1, RolePrimary, nil)
	now := clk.NowMS()
	cancel := func(n uint64) {
		t.Helper()
		if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: makeGroupID(now, n)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: makePtr(1, 1, 1),
		ItemID:  []byte("sleeper"),
		GroupID: makeGroupID(now, 1<<40),
		AtMS:    now + 7*86_400_000,
		Payload: []byte("sleep"),
	}); err != nil {
		t.Fatal(err)
	}
	for i := range uint64(20) {
		cancel(i + 1)
	}
	cancel(3) // a repeated cancel raises the sequence of the same group.
	assertGroupCancelsCount(t, r.part.tracker, 20)

	// Under Single-Cut + 0x78 exact group index, Checkpoint eagerly sweeps all
	// pre-cut group cancels and prunes tracker.groupCancels to 0 even while an
	// unrelated sleeping cold job remains!
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	assertGroupCancelsCount(t, r.part.tracker, 0)

	// Restored partition also has 0 groupCancels from checkpoint.bin.
	crashAndReopenWithSpies(t, r, 911, 1, RolePrimary, nil)
	assertGroupCancelsCount(t, r.part.tracker, 0)

	// Verify tracker prune semantics directly.
	tr := newTrackerStore()
	g1 := makeGroupID(now, 1)
	g3 := makeGroupID(now, 3)
	tr.addGroupCancel(g1, 10, 10)
	tr.addGroupCancel(g3, 25, 25)
	if !tr.pruneScopeCancelsUpTo(24, 0, false, nil) {
		t.Fatal("prune removed nothing")
	}
	assertGroupCancelsCount(t, tr, 1)
	if !tr.pruneScopeCancelsUpTo(25, 0, false, nil) {
		t.Fatal("prune removed nothing")
	}
	assertGroupCancelsCount(t, tr, 0)
}

// A11: Two distinct 16-byte GroupIDs that collide under xxh3 64-bit hash must
// NEVER affect each other when filtering or pruning exact group cancels.
func TestGroupCancelExactMatchNoHashCollision(t *testing.T) {
	first := [16]byte{0xb8, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0x5d, 0x17, 0xb5, 0x08, 0x3b, 0xbc, 0x56, 0xaf}
	second := [16]byte{0xb9, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0xf4, 0xd8, 0xd0, 0x0b, 0x3b, 0xbc, 0x56, 0xae}
	if first == second || xxh3.Hash(first[:]) != xxh3.Hash(second[:]) {
		t.Fatal("the two groups must be different and share the same 64-bit xxh3 hash")
	}
	for _, cancelFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelFirst=%v", cancelFirst), func(t *testing.T) {
			tr := newTrackerStore()
			canceled, live := first, second
			if !cancelFirst {
				canceled, live = second, first
			}
			tr.addGroupCancel(canceled, 20, 20)
			items := []coldstore.ColdItem{
				{GroupID: canceled, EnqueueSeq: 5},
				{GroupID: canceled, EnqueueSeq: 20},
				{GroupID: canceled, EnqueueSeq: 21},
				{GroupID: live, EnqueueSeq: 5},
				{GroupID: live, EnqueueSeq: 20},
			}
			got, needPayload := tr.filterColdCandidatesMeta(queue.PointerKey{}, items, nil)
			if needPayload {
				t.Fatal("needPayload = true, want false")
			}
			if len(got) != 3 ||
				got[0].GroupID != canceled || got[0].EnqueueSeq != 21 ||
				got[1].GroupID != live || got[1].EnqueueSeq != 5 ||
				got[2].GroupID != live || got[2].EnqueueSeq != 20 {
				t.Fatalf("visible jobs %+v, want canceled@21 + live@5 + live@20", got)
			}
			if tr.isGroupCanceledAt(live, 5) {
				t.Fatal("colliding live group falsely reported as canceled")
			}
			if !tr.isGroupCanceledAt(canceled, 20) || tr.isGroupCanceledAt(canceled, 21) {
				t.Fatal("wrong cancel sequence for canceled group")
			}
		})
	}
}

// cold storage can list a job of a canceled run after a crash, and its payload
// can be gone.  the claim and the count must skip it without a payload read.
func TestCanceledGroupColdItemsSkippedWithoutPayloadRead(t *testing.T) {
	for _, role := range []Role{RolePrimary, RoleFollower} {
		t.Run(fmt.Sprintf("role=%v", role), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
			fol := newTestReplica(t, 922, clk, 921, 1, RoleFollower, nil)
			pri := newTestReplica(t, 921, clk, 921, 1, RolePrimary, func(c *Config) {
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					return fol.part.ApplyEnvelope(ctx, env)
				}
			})
			now := clk.NowMS()
			ptr := makePtr(1, 1, 1)
			canceled, live := makeGroupID(now, 7), makeGroupID(now, 8)
			for i, gid := range [][16]byte{canceled, live, canceled} {
				if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "job-%d", i),
					GroupID: gid,
					AtMS:    now + 120_000,
					Payload: []byte("payload"),
				}); err != nil {
					t.Fatal(err)
				}
			}
			r := pri
			if role == RoleFollower {
				r = fol
			}
			if _, err := r.part.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			tr := r.part.tracker
			qids := tr.qidsForGroup(live)
			if len(qids) != 1 {
				t.Fatalf("live group has %d pointers, want 1", len(qids))
			}
			_, qid := unpackQID(qids[0])
			items, err := r.cstore.ScanDueOrder(ctx, qid, math.MaxInt64, 10)
			if err != nil || len(items) != 3 {
				t.Fatalf("cold scan: %d items, err=%v", len(items), err)
			}

			// the last enqueue has sequence 3, so a cancel at 2 leaves it alive.
			// only the tracker has this cancel, so the cold scan returns the jobs.
			for _, tc := range []struct {
				cancelSeq uint64
				want      int
			}{
				{cancelSeq: 2, want: 2},
				{cancelSeq: 3, want: 1},
			} {
				tr.addGroupCancel(canceled, tc.cancelSeq, 1)
				kept, needPayload := tr.filterColdCandidatesMeta(ptr, items, nil)
				if len(kept) != tc.want || needPayload {
					t.Fatalf("cancel at %d: kept=%d needPayload=%v, want %d and no payload read", tc.cancelSeq, len(kept), needPayload, tc.want)
				}
				tr.markDirtyColdCancelQID(qids[0])
				var notifs []readyNotification
				r.part.commitMu.Lock()
				r.part.reconcileDirtyColdCancelQIDsLocked(ctx, &notifs)
				r.part.commitMu.Unlock()
				if _, cold, _, _, _, _ := r.part.PointerCounts(ptr); int(cold) != tc.want {
					t.Fatalf("cancel at %d: cold count = %d, want %d", tc.cancelSeq, cold, tc.want)
				}
			}
		})
	}
}
