package queuev2

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type ackWriteProbe struct {
	coldstore.IndexBackend
	failure error
	calls   int
}

func (p *ackWriteProbe) Apply(fn func(coldstore.IndexWriter) error, lsn uint64) error {
	p.calls++
	return p.IndexBackend.Apply(func(w coldstore.IndexWriter) error {
		if err := fn(w); err != nil {
			return err
		}
		return p.failure
	}, lsn)
}

func TestIndexedColdAckRF3(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1700000000, 0))
	var log []partition.MutationEnvelope
	primary := newTestReplica(t, 200, clk, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error { log = append(log, env); return nil }
	})
	defer primary.close()
	f1 := newTestReplica(t, 201, clk, 1, 1, RoleFollower, nil)
	defer f1.close()
	f2 := newTestReplica(t, 202, clk, 1, 1, RoleFollower, nil)
	defer f2.close()
	ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
	for i := range 33 {
		resp, err := primary.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: fmt.Appendf(nil, "cold-%d", i), AtMS: clk.NowMS() + 120000, Payload: []byte("cold")})
		if err != nil || !resp.DirectCold {
			t.Fatalf("enqueue %d %+v %v", i, resp, err)
		}
	}
	for _, r := range []*testReplica{primary, f1, f2} {
		if r != primary {
			for _, env := range log {
				if err := r.part.ApplyEnvelope(ctx, env); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := r.cstore.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(3 * time.Minute)
	cl, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60000})
	if err != nil || len(cl.Items) != 32 {
		t.Fatalf("claim %d %v", len(cl.Items), err)
	}
	for _, r := range []*testReplica{f1, f2} {
		if err := r.part.ApplyEnvelope(ctx, log[len(log)-1]); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []*testReplica{primary, f1, f2} {
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// change the local segment after the claim on one follower only.
	for _, m := range f1.cstore.ListSegmentManifests() {
		if _, err := f1.cstore.RelocateSegment(ctx, m.SegmentID); err != nil {
			t.Fatal(err)
		}
	}
	probe := &ackWriteProbe{IndexBackend: primary.idxSpy.inner}
	primary.idxSpy.inner = probe
	req := queue.AckLeaseBatchReq{}
	for _, it := range cl.Items {
		req.Items = append(req.Items, queue.AckLeaseReq{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token})
	}
	res, err := primary.part.AckLeaseBatch(ctx, req)
	if err != nil || len(res.Results) != 32 {
		t.Fatalf("ack results=%d err=%v", len(res.Results), err)
	}
	// Under Single-Cut, pre-checkpoint cold ACKs defer into activeCut.deletes
	// (0 immediate Pebble writes, preserving PreCkptImmutable) and commit all
	// 32 deletes in one atomic Pebble Apply batch on the next Checkpoint.
	if probe.calls != 0 {
		t.Fatalf("expected 0 immediate Pebble writes for pre-checkpoint cold ACKs under Single-Cut, got %d", probe.calls)
	}
	for _, r := range res.Results {
		if r.Err != nil {
			t.Fatal(r.Err)
		}
	}
	ack := log[len(log)-1]
	ack.GroupLSN = 700
	for _, r := range []*testReplica{f1, f2} {
		if err := r.part.ApplyEnvelope(ctx, ack); err != nil {
			t.Fatal(err)
		}
		if err := r.part.ApplyEnvelope(ctx, ack); err != nil {
			t.Fatal(err)
		}
		if got := r.cstore.WALReclaimFloor(); got != 700 {
			t.Fatalf("unflushed floor=%d", got)
		}
		if got, err := r.cstore.ScanDueEligibility(ctx, clk.NowMS(), 10); err != nil || len(got) != 1 || got[0].Count != 1 {
			t.Fatalf("post-ack overlay eligibility %+v %v", got, err)
		}
	}
	// Fail CommitCheckpointCut's atomic Pebble Apply once on f1, verify
	// inFlightCut stays pinned and retry Checkpoint commits all 32 deletes cleanly.
	fail := errors.New("fail before index commit")
	fp := &ackWriteProbe{IndexBackend: f1.idxSpy.inner}
	f1.idxSpy.inner = fp
	f1.part.SetBeforeCommitCutHookForTest(func() error {
		fp.failure = fail
		return nil
	})
	if _, err := f1.part.Checkpoint(ctx); !errors.Is(err, fail) {
		t.Fatalf("expected failed CommitCheckpointCut apply, got %v", err)
	}
	f1.part.SetBeforeCommitCutHookForTest(nil)
	fp.failure = nil
	if !f1.cstore.HasInFlightCut() {
		t.Fatal("expected inFlightCut pinned after failed CommitCheckpointCut")
	}
	// Both followers restart from their durable checkpoints (f1 with checkpoint.bin
	// carrying pendingCut.Deletes, f2 from pre-ACK checkpoint replaying ack).
	for _, r := range []*testReplica{f1, f2} {
		crashAndReopenWithSpies(t, r, 1, 1, RoleFollower, nil)
		if err := r.part.ApplyEnvelope(ctx, ack); err != nil {
			t.Fatal(err)
		}
		r.part.SetRole(RolePrimary)
		if got, err := r.cstore.ScanDueEligibility(ctx, clk.NowMS(), 10); err != nil || len(got) != 1 || got[0].Count != 1 {
			t.Fatalf("replay eligibility %+v %v", got, err)
		}
		got, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60000})
		if err != nil || len(got.Items) != 1 || slices.ContainsFunc(cl.Items, func(it ClaimedItem) bool { return it.ItemKey == got.Items[0].ItemKey }) {
			t.Fatalf("after restart got %d items err=%v", len(got.Items), err)
		}
	}
}

func TestAdmitMatchesDecode(t *testing.T) {
	env, err := EncodeEnvelope(1, 1, 1, []WALOp{{Kind: OpEnqueueBatch, Items: []WALOp{{Kind: OpEnqueue, ItemID: []byte("id"), Payload: []byte("payload"), ClientID: "client"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateEnvelopeOps(env); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { _ = ValidateEnvelopeOps(env) }); n != 0 {
		t.Fatalf("admission allocated %.0f times", n)
	}
	check := func(env partition.MutationEnvelope) {
		t.Helper()
		_, err := DecodeEnvelopeOps(env)
		if got := ValidateEnvelopeOps(env); (got == nil) != (err == nil) {
			t.Fatalf("validation %v decode %v", got, err)
		}
	}
	raw := env.Payload
	for i := range raw {
		env.Payload = raw[:i:i]
		check(env)
		env.Payload = raw
		raw[i] ^= 0xff
		check(env)
		raw[i] ^= 0xff
	}
	env.BatchCount++
	check(env)
}

func TestSeenCheckpointOrder(t *testing.T) {
	var entries []seenRingEntry
	for i := range 10000 {
		k := queue.HashItemID(fmt.Appendf(nil, "seen-%d", i))
		if i%2 == 0 {
			clear(k[:12])
		}
		entries = append(entries, seenRingEntry{ItemKey: k, ExpSec: uint32(i)})
	}
	want := slices.Clone(entries)
	slices.SortFunc(want, func(a, b seenRingEntry) int {
		if a.ItemKey.Less(b.ItemKey) {
			return -1
		}
		if b.ItemKey.Less(a.ItemKey) {
			return 1
		}
		return 0
	})
	sortSeenEntries(entries, 0)
	if !slices.Equal(entries, want) {
		t.Fatal("checkpoint order changed")
	}
}

func TestSortSeenEntries(t *testing.T) {
	refSort := func(in []seenRingEntry) []seenRingEntry {
		want := slices.Clone(in)
		slices.SortFunc(want, func(a, b seenRingEntry) int {
			return a.ItemKey.Compare(b.ItemKey)
		})
		return want
	}

	makeRandom := func(n int, prefixClear int) []seenRingEntry {
		out := make([]seenRingEntry, n)
		var buf [32]byte
		for i := range n {
			k := queue.HashItemID(fmt.Appendf(buf[:0], "sort-seen-%d-%d", prefixClear, i))
			if prefixClear > 0 {
				clear(k[:prefixClear])
			}
			out[i] = seenRingEntry{ItemKey: k, ExpSec: uint32(1000 + i)}
		}
		return out
	}

	// Verify exact match against reference sort for unique-key inputs.
	uniqueCases := []struct {
		name    string
		entries []seenRingEntry
	}{
		{name: "empty", entries: nil},
		{name: "empty_non_nil", entries: []seenRingEntry{}},
		{name: "single", entries: makeRandom(1, 0)},
		{name: "two_sorted", entries: func() []seenRingEntry {
			s := makeRandom(2, 0)
			return refSort(s)
		}()},
		{name: "two_reversed", entries: func() []seenRingEntry {
			s := refSort(makeRandom(2, 0))
			slices.Reverse(s)
			return s
		}()},
		{name: "insertion_47", entries: makeRandom(47, 0)},
		{name: "insertion_48", entries: makeRandom(48, 0)},
		{name: "insertion_49", entries: makeRandom(49, 0)},
		{name: "radix_127", entries: makeRandom(127, 0)},
		{name: "radix_128", entries: makeRandom(128, 0)},
		{name: "radix_129", entries: makeRandom(129, 0)},
		{name: "boundary_511", entries: makeRandom(511, 0)},
		{name: "boundary_512", entries: makeRandom(512, 0)},
		{name: "boundary_513", entries: makeRandom(513, 0)},
		{name: "radix10_16383", entries: makeRandom(16383, 0)},
		{name: "radix10_16384", entries: makeRandom(16384, 0)},
		{name: "radix10_16385", entries: makeRandom(16385, 0)},
		{name: "100k_random", entries: makeRandom(100_000, 0)},
		{name: "all_same_prefix_7_depth7_boundary", entries: makeRandom(2000, 7)},
		{name: "all_same_prefix_8", entries: makeRandom(2000, 8)},
		{name: "all_same_prefix_12", entries: makeRandom(10_000, 12)},
		{name: "all_same_prefix_14", entries: func() []seenRingEntry {
			// Generate 2000 distinct 16-bit suffixes (odd multiplier mod 2^16 is a bijection).
			out := make([]seenRingEntry, 2000)
			for i := range 2000 {
				v := uint16(i * 40503)
				var k queue.ItemKey
				k[14] = byte(v >> 8)
				k[15] = byte(v)
				out[i] = seenRingEntry{ItemKey: k, ExpSec: uint32(1000 + i)}
			}
			return out
		}()},
		{name: "all_same_prefix_15", entries: func() []seenRingEntry {
			out := make([]seenRingEntry, 256)
			for i := range 256 {
				var k queue.ItemKey
				k[15] = byte(255 - i)
				out[i] = seenRingEntry{ItemKey: k, ExpSec: uint32(i)}
			}
			return out
		}()},
		{name: "already_sorted_10k", entries: refSort(makeRandom(10_000, 0))},
		{name: "reverse_sorted_10k", entries: func() []seenRingEntry {
			s := refSort(makeRandom(10_000, 0))
			slices.Reverse(s)
			return s
		}()},
		{name: "reverse_sorted_prefix8_10k", entries: func() []seenRingEntry {
			s := refSort(makeRandom(10_000, 8))
			slices.Reverse(s)
			return s
		}()},
		{name: "radix10_heavy_skew_subbucket_recurse", entries: func() []seenRingEntry {
			// Put 600 keys into the exact same 10-bit bucket (same byte 0 and top 2 bits of byte 1),
			// plus 100 distinct keys in other buckets to trigger Radix10 -> recursive Radix fallback.
			out := make([]seenRingEntry, 0, 700)
			var buf [32]byte
			for i := range 600 {
				k := queue.HashItemID(fmt.Appendf(buf[:0], "skew-%d", i))
				k[0] = 0x42
				k[1] &= 0x3f // top 2 bits = 00
				out = append(out, seenRingEntry{ItemKey: k, ExpSec: uint32(i)})
			}
			for i := range 100 {
				k := queue.HashItemID(fmt.Appendf(buf[:0], "other-%d", i))
				k[0] = byte(i + 1)
				if k[0] == 0x42 {
					k[0] = 0x43
				}
				out = append(out, seenRingEntry{ItemKey: k, ExpSec: uint32(1000 + i)})
			}
			return out
		}()},
	}

	for _, tc := range uniqueCases {
		t.Run(tc.name, func(t *testing.T) {
			got := slices.Clone(tc.entries)
			want := refSort(tc.entries)
			sortSeenEntries(got, 0)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: sorted output differs from canonical ItemKey order (len=%d)", tc.name, len(got))
			}
		})
	}

	// Duplicate/all-identical key safety: must terminate in O(N), preserve exact
	// multiset of entries, and remain non-decreasing in ItemKey.
	t.Run("duplicate_and_identical_keys", func(t *testing.T) {
		var sameKey queue.ItemKey
		for i := range sameKey {
			sameKey[i] = 0xab
		}
		var outlierLow, outlierHigh queue.ItemKey
		outlierLow[0] = 0x01
		outlierHigh[0] = 0xff

		entries := make([]seenRingEntry, 0, 5002)
		entries = append(entries, seenRingEntry{ItemKey: outlierHigh, ExpSec: 99999})
		for i := range 5000 {
			entries = append(entries, seenRingEntry{ItemKey: sameKey, ExpSec: uint32(i)})
		}
		entries = append(entries, seenRingEntry{ItemKey: outlierLow, ExpSec: 88888})

		got := slices.Clone(entries)
		sortSeenEntries(got, 0)
		if len(got) != len(entries) {
			t.Fatalf("len=%d want %d", len(got), len(entries))
		}
		for i := 1; i < len(got); i++ {
			if got[i].ItemKey.Less(got[i-1].ItemKey) {
				t.Fatalf("out of order at %d", i)
			}
		}
		// Compare exact multisets by sorting both by (ItemKey, ExpSec).
		fullCmp := func(a, b seenRingEntry) int {
			if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
				return c
			}
			return cmp.Compare(a.ExpSec, b.ExpSec)
		}
		want := slices.Clone(entries)
		slices.SortFunc(want, fullCmp)
		slices.SortFunc(got, fullCmp)
		if !slices.Equal(got, want) {
			t.Fatal("duplicate-key sort did not preserve exact entry multiset")
		}
	})

	// Concurrent sort stress for scratch pool safety under -race.
	t.Run("concurrent_pool_safety", func(t *testing.T) {
		sizes := []int{64, 512, 4096, 10_000, 20_000}
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for iter := range 5 {
					sz := sizes[(id+iter)%len(sizes)]
					in := makeRandom(sz, (id+iter)%3*4)
					want := refSort(in)
					sortSeenEntries(in, 0)
					if !slices.Equal(in, want) {
						t.Errorf("goroutine %d iter %d size %d: order mismatch", id, iter, sz)
						return
					}
				}
			}(g)
		}
		wg.Wait()
	})
}

func TestSortSeenEntriesSeenRingParity(t *testing.T) {
	// Verify dense seenRing Add, update-across-buckets, Contains, Evict, Prune,
	// Snapshot+Sort, Restore, and post-drain memory release.
	ring := newSeenRing()
	ring.maxEntries = 100

	// 1. Add 60 entries in minute 10 (expSec=600..659) and 40 in minute 11 (expSec=660..699).
	keys := make([]queue.ItemKey, 120)
	for i := range keys {
		keys[i] = queue.HashItemID(fmt.Appendf(nil, "ring-item-%d", i))
	}
	for i := range 60 {
		ring.Add(keys[i], uint32(600+i), 500)
	}
	for i := 60; i < 100; i++ {
		ring.Add(keys[i], uint32(660+(i-60)), 500)
	}
	// Update keys[0..9] to minute 12 (expSec=720..729) so minute 10 has stale entries.
	for i := range 10 {
		ring.Add(keys[i], uint32(720+i), 500)
	}
	// Lower expiry update must be ignored.
	ring.Add(keys[0], 610, 500)
	// Expired add (expSec <= nowSec) must be ignored.
	ring.Add(keys[119], 500, 500)
	if ring.Contains(keys[119], 499) {
		t.Fatal("expired add must not be inserted")
	}

	// 2. Adding key 100 hits maxEntries=100 -> must evict minute 10 ONLY (keys[10..59]),
	// keeping keys[0..9] (moved to minute 12!) and keys[60..99] (minute 11!).
	ring.Add(keys[100], 730, 500)
	for i := range 10 {
		if !ring.Contains(keys[i], 700) {
			t.Fatalf("moved key %d should survive minute-10 eviction", i)
		}
	}
	for i := 10; i < 60; i++ {
		if ring.Contains(keys[i], 500) {
			t.Fatalf("minute-10 key %d should have been evicted", i)
		}
	}
	for i := 60; i < 101; i++ {
		if !ring.Contains(keys[i], 500) {
			t.Fatalf("key %d should remain live", i)
		}
	}

	// 3. Snapshot + Sort + Restore round-trip determinism in two different insertion orders.
	snap1, maxSec1 := ring.Snapshot()
	sortSeenEntries(snap1, 0)

	ring2 := newSeenRing()
	ring2.maxEntries = 100
	rev := slices.Clone(snap1)
	slices.Reverse(rev)
	ring2.Restore(rev, maxSec1)
	snap2, maxSec2 := ring2.Snapshot()
	sortSeenEntries(snap2, 0)
	if maxSec1 != maxSec2 || !slices.Equal(snap1, snap2) {
		t.Fatalf("snapshot round-trip mismatch: len1=%d len2=%d", len(snap1), len(snap2))
	}

	// 4. Checkpoint encoding byte-identical between two snapshots with shuffled seenEntries.
	enc1, err := encodeCheckpointSnapshot(&checkpointSnapshot{
		partID:      1,
		epoch:       1,
		seenEntries: slices.Clone(snap1),
		seenMaxSec:  maxSec1,
	})
	if err != nil {
		t.Fatalf("encode 1: %v", err)
	}
	enc2, err := encodeCheckpointSnapshot(&checkpointSnapshot{
		partID:      1,
		epoch:       1,
		seenEntries: rev,
		seenMaxSec:  maxSec2,
	})
	if err != nil {
		t.Fatalf("encode 2: %v", err)
	}
	if !bytes.Equal(enc1, enc2) {
		t.Fatal("encodeCheckpointSnapshot bytes diverged for identical seenRing sets in different order")
	}

	// 5. Partial prune (minute 11 expired at nowSec=720 -> curMK=12) then full drain (nowSec=800).
	ring.Prune(720)
	for i := 60; i < 100; i++ {
		if ring.Contains(keys[i], 500) {
			t.Fatalf("minute-11 key %d should have been pruned at nowSec=720", i)
		}
	}
	for i := range 10 {
		if !ring.Contains(keys[i], 700) {
			t.Fatalf("minute-12 key %d should still be live at nowSec=720", i)
		}
	}
	ring.Prune(800)
	snapEmpty, _ := ring.Snapshot()
	if len(snapEmpty) != 0 || ring.nonEmpty.Load() || len(ring.entries) != 0 || len(ring.itemIdx) != 0 || len(ring.buckets) != 0 || cap(ring.entries) != 0 {
		t.Fatalf("post-drain seenRing not cleanly reset: snap=%d nonEmpty=%v entries=%d/%d idx=%d buckets=%d",
			len(snapEmpty), ring.nonEmpty.Load(), len(ring.entries), cap(ring.entries), len(ring.itemIdx), len(ring.buckets))
	}
}

func TestStagedSequentialChildAfterLease(t *testing.T) {
	key := queue.ItemKey{12}
	env, err := EncodeEnvelope(1, 1, 1, []WALOp{{Kind: OpAckLease}, {Kind: OpCommitLease, Items: []WALOp{{Kind: OpEnqueue, ItemKey: key, Sequential: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ForEachStagedEnqueue(env, func(op *WALOp) {
		if op.ItemKey != key || !op.Sequential {
			t.Fatal("wrong staged child")
		}
		n++
	})
	if n != 1 {
		t.Fatalf("found %d staged enqueues", n)
	}
}

func makeBenchmarkSeenEntries(n int, sharedPrefix bool) []seenRingEntry {
	entries := make([]seenRingEntry, n)
	var buf [32]byte
	for i := range n {
		k := queue.HashItemID(fmt.Appendf(buf[:0], "bench-seen-%d", i))
		if sharedPrefix {
			clear(k[:12])
		}
		entries[i] = seenRingEntry{ItemKey: k, ExpSec: uint32(1_700_000_000 + (i % 1800))}
	}
	return entries
}

func BenchmarkSortSeenEntries(b *testing.B) {
	cases := []struct {
		name         string
		n            int
		sharedPrefix bool
	}{
		{name: "10k_random", n: 10_000},
		{name: "64k_random", n: 64_000},
		{name: "250k_random", n: 250_000},
		{name: "64k_shared_prefix", n: 64_000, sharedPrefix: true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			base := makeBenchmarkSeenEntries(tc.n, tc.sharedPrefix)
			work := make([]seenRingEntry, tc.n)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				copy(work, base)
				b.StartTimer()
				sortSeenEntries(work, 0)
			}
		})
	}
}

func BenchmarkSeenRingSnapshot(b *testing.B) {
	for _, n := range []int{10_000, 64_000, 250_000} {
		b.Run(fmt.Sprintf("%dk", n/1000), func(b *testing.B) {
			base := makeBenchmarkSeenEntries(n, false)
			ring := newSeenRing()
			ring.Restore(base, 1_700_000_000)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				snap, _ := ring.Snapshot()
				if len(snap) != n {
					b.Fatalf("len=%d want %d", len(snap), n)
				}
			}
		})
		b.Run(fmt.Sprintf("%dk_snapshot_and_sort", n/1000), func(b *testing.B) {
			base := makeBenchmarkSeenEntries(n, false)
			ring := newSeenRing()
			ring.Restore(base, 1_700_000_000)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				snap, _ := ring.Snapshot()
				sortSeenEntries(snap, 0)
				if len(snap) != n {
					b.Fatalf("len=%d want %d", len(snap), n)
				}
			}
		})
	}
}
