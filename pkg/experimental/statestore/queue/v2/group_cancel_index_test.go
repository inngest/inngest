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
)

func assertGroupCancelHashesMatch(t *testing.T, tr *trackerStore, wantGroups int) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.groupCancels) != wantGroups {
		t.Fatalf("groupCancels has %d entries, want %d", len(tr.groupCancels), wantGroups)
	}
	want := make(map[uint64]uint64)
	for gid, ent := range tr.groupCancels {
		h := groupIDHash64(gid)
		want[h] = max(want[h], ent.seq)
	}
	if len(want) != len(tr.groupCancelHashes) {
		t.Fatalf("groupCancelHashes has %d entries, want %d", len(tr.groupCancelHashes), len(want))
	}
	for h, seq := range want {
		if got := tr.groupCancelHashes[h]; got != seq {
			t.Fatalf("groupCancelHashes[%x] = %d, want %d", h, got, seq)
		}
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
			items[i].GroupIDHash = uint64(i + 12345)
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
				if tr.isGroupHashCanceledAt(items[0].GroupIDHash, 1) {
					t.Fatal("live group hash reported as canceled")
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

func TestGroupCancelHashesFollowAddPruneAndRestore(t *testing.T) {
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
	assertGroupCancelHashesMatch(t, r.part.tracker, 20)

	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	// the restored partition has its cancels only from the checkpoint file.
	crashAndReopenWithSpies(t, r, 911, 1, RolePrimary, nil)
	assertGroupCancelHashesMatch(t, r.part.tracker, 20)

	tr := r.part.tracker
	tr.mu.Lock()
	third := tr.groupCancels[makeGroupID(now, 3)].seq
	tr.mu.Unlock()
	// the repeated cancel is the newest, so it is the only one that stays.
	if !tr.pruneScopeCancelsUpTo(third-1, 0, true) {
		t.Fatal("prune removed nothing")
	}
	assertGroupCancelHashesMatch(t, tr, 1)
	if !tr.pruneScopeCancelsUpTo(third, 0, true) {
		t.Fatal("prune removed nothing")
	}
	assertGroupCancelHashesMatch(t, tr, 0)
}

// one canceled group can be pruned while another canceled group with the same
// hash stays.  its old jobs must stay hidden and newer jobs must stay visible.
func TestGroupCancelHashCollisionKeepsRemainingCancel(t *testing.T) {
	first := [16]byte{0xb8, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0x5d, 0x17, 0xb5, 0x08, 0x3b, 0xbc, 0x56, 0xaf}
	second := [16]byte{0xb9, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0xf4, 0xd8, 0xd0, 0x0b, 0x3b, 0xbc, 0x56, 0xae}
	gHash := groupIDHash64(first)
	if first == second || groupIDHash64(second) != gHash {
		t.Fatal("the two groups must be different and have the same hash")
	}
	for _, prunedFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("prunedFirst=%v", prunedFirst), func(t *testing.T) {
			tr := newTrackerStore()
			old, kept := first, second
			if !prunedFirst {
				old, kept = second, first
			}
			tr.addGroupCancel(kept, 20, 20)
			tr.addGroupCancel(old, 10, 10)
			check := func(label string) {
				t.Helper()
				items := []coldstore.ColdItem{
					{GroupIDHash: gHash, EnqueueSeq: 5},
					{GroupIDHash: gHash, EnqueueSeq: 20},
					{GroupIDHash: gHash, EnqueueSeq: 21},
				}
				got, needPayload := tr.filterColdCandidatesMeta(queue.PointerKey{}, items, nil)
				if len(got) != 1 || got[0].EnqueueSeq != 21 || needPayload {
					t.Fatalf("%s: visible jobs %+v needPayload=%v, want only sequence 21", label, got, needPayload)
				}
				if !tr.isGroupHashCanceledAt(gHash, 20) || tr.isGroupHashCanceledAt(gHash, 21) {
					t.Fatalf("%s: wrong cancel sequence for the shared hash", label)
				}
			}
			check("before prune")
			if !tr.pruneScopeCancelsUpTo(10, 0, true) {
				t.Fatal("prune removed nothing")
			}
			assertGroupCancelHashesMatch(t, tr, 1)
			check("after prune")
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
