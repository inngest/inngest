package coldstore

import (
	"context"
	"encoding/binary"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/zeebo/xxh3"
)

func makeULIDGroupWithTS(tsMS int64, low uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.BigEndian.PutUint64(g[8:16], low)
	return g
}

func mix64GroupHashForTest(gid [16]byte) uint64 {
	hi := binary.BigEndian.Uint64(gid[0:8])
	lo := binary.BigEndian.Uint64(gid[8:16])
	return mix64(hi ^ mix64(lo^0x9e3779b97f4a7c15))
}

func makeMix64CollidingGroupPair() ([16]byte, [16]byte) {
	// Pick distinct lo1 != lo2 and solve hi2 so both have identical mix64 hash.
	var g1, g2 [16]byte
	const c = 0x9e3779b97f4a7c15
	hi1 := uint64(0x0192_0000_0001_0001)
	lo1 := uint64(0x1122_3344_5566_7788)
	lo2 := uint64(0x99aa_bbcc_ddee_ff00)
	hi2 := hi1 ^ mix64(lo1^c) ^ mix64(lo2^c)
	binary.BigEndian.PutUint64(g1[0:8], hi1)
	binary.BigEndian.PutUint64(g1[8:16], lo1)
	binary.BigEndian.PutUint64(g2[0:8], hi2)
	binary.BigEndian.PutUint64(g2[8:16], lo2)
	return g1, g2
}

func countFamilyKeys(t *testing.T, s *Store, fam byte) int {
	t.Helper()
	low, up := familyBounds(fam)
	cnt := 0
	if err := s.scanRange(low, up, func(_, _ []byte) error {
		cnt++
		return nil
	}); err != nil {
		t.Fatalf("scanRange(0x%02x): %v", fam, err)
	}
	return cnt
}

func countMetaSubtypeKeys(t *testing.T, s *Store, subtype byte) int {
	t.Helper()
	low := []byte{FamilyMeta, subtype}
	up := []byte{FamilyMeta, subtype + 1}
	cnt := 0
	if err := s.scanRange(low, up, func(_, _ []byte) error {
		cnt++
		return nil
	}); err != nil {
		t.Fatalf("scanRange(0x7C|0x%02x): %v", subtype, err)
	}
	return cnt
}

// TestWaveB1_PartitionWide0x7BExactLookupAndCrossQueueMove verifies A5 + C10
// at the coldstore layer: partition-wide 0x7B key ([0x7B|ItemKey|EnqSeq]),
// O(1) LookupExactByItemKey across queues and tiers, bloom negative short-circuit,
// cross-queue rewrite move at the same EnqueueSeq, and 4-family bijection.
func TestWaveB1_PartitionWide0x7BExactLookupAndCrossQueueMove(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	h.store.EnableSingleCut(0)

	const numQueues = 5
	keys := make([]queue.ItemKey, numQueues+1)
	groups := make([][16]byte, numQueues+1)
	for q := uint64(1); q <= numQueues; q++ {
		keys[q] = makeTestItemKey(100 + q)
		groups[q] = makeULIDGroupWithTS(1_700_000_000_000+int64(q*1000), q)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    q,
			AtMS:       10_000 + int64(q*100),
			ItemKey:    keys[q],
			EnqueueSeq: q,
			WALSeq:     q,
			GroupID:    groups[q],
			Payload:    makePayload(q, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold(q=%d): %v", q, err)
		}
	}

	// Verify O(1) LookupExactByItemKey finds buffered/pending items across all queues.
	for q := uint64(1); q <= numQueues; q++ {
		got, ok, err := h.store.LookupExactByItemKey(ctx, keys[q])
		if err != nil || !ok {
			t.Fatalf("LookupExactByItemKey(pre-cut q=%d): ok=%v err=%v", q, ok, err)
		}
		if got.QueueID != q || got.GroupID != groups[q] || got.EnqueueSeq != q {
			t.Fatalf("LookupExactByItemKey(pre-cut q=%d) = %+v", q, got)
		}
	}
	// Missing key returns false without error.
	if _, ok, err := h.store.LookupExactByItemKey(ctx, makeTestItemKey(99999)); err != nil || ok {
		t.Fatalf("LookupExactByItemKey(miss): ok=%v err=%v", ok, err)
	}

	// Flush + ingest + commit cut 5 so all 5 items live in Pebble 0x78/0x79/0x7B/0x7A.
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync(5): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(5): %v", err)
	}
	cut5 := mustBeginCut(t, h.store, 5)
	if err := h.store.CommitCheckpointCut(ctx, cut5); err != nil {
		t.Fatalf("CommitCheckpointCut(5): %v", err)
	}

	// Verify 4-family Pebble counts match exact 5 items.
	if n78, n79, n7B := countFamilyKeys(t, h.store, FamilyGroup), countFamilyKeys(t, h.store, FamilyOrder), countFamilyKeys(t, h.store, FamilyExactItem); n78 != 5 || n79 != 5 || n7B != 5 {
		t.Fatalf("4-family count mismatch after cut 5: 0x78=%d 0x79=%d 0x7B=%d, want 5", n78, n79, n7B)
	}

	// Cross-queue move of keys[2] from q=2 -> q=9 at the SAME EnqueueSeq=2 (MutSeq=6).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID:    9,
		AtMS:       25_000,
		ItemKey:    keys[2],
		EnqueueSeq: 2,
		MutSeq:     6,
		WALSeq:     6,
		GroupID:    groups[2],
		Payload:    makePayload(202, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold(move q2->q9): %v", err)
	}
	// Before cut 6, overlay must resolve keys[2] to q=9 (not stale q=2).
	if got, ok, err := h.store.LookupExactByItemKey(ctx, keys[2]); err != nil || !ok || got.QueueID != 9 || got.AtMS != 25_000 {
		t.Fatalf("LookupExactByItemKey(in-overlay move) = %+v ok=%v err=%v", got, ok, err)
	}

	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync(6): %v", err)
	}
	cut6 := mustBeginCut(t, h.store, 6)
	if err := h.store.CommitCheckpointCut(ctx, cut6); err != nil {
		t.Fatalf("CommitCheckpointCut(6): %v", err)
	}

	// Post-cut: keys[2] is strictly on q=9, old q=2 0x78/0x79 are gone, and 4-family counts remain 5.
	got, ok, err := h.store.LookupExactByItemKey(ctx, keys[2])
	if err != nil || !ok || got.QueueID != 9 || got.AtMS != 25_000 || got.GroupID != groups[2] {
		t.Fatalf("LookupExactByItemKey(post-cut move) = %+v ok=%v err=%v", got, ok, err)
	}
	if q2Items, err := h.store.ScanDueOrder(ctx, 2, math.MaxInt64, 10); err != nil || len(q2Items) != 0 {
		t.Fatalf("old q=2 still has items after move: %+v err=%v", q2Items, err)
	}
	if n78, n79, n7B := countFamilyKeys(t, h.store, FamilyGroup), countFamilyKeys(t, h.store, FamilyOrder), countFamilyKeys(t, h.store, FamilyExactItem); n78 != 5 || n79 != 5 || n7B != 5 {
		t.Fatalf("4-family count mismatch after cross-queue move: 0x78=%d 0x79=%d 0x7B=%d, want 5", n78, n79, n7B)
	}
}

// TestWaveB1_Exact16BGroupIndex0x78NoCollisionAndFinalizeImmune verifies A11 + C7
// at the coldstore layer using BOTH an xxh3 64-bit colliding pair AND a mix64
// 64-bit colliding pair:
//   - GroupItems returns exact 16B matches only.
//   - CancelGroup under Single-Cut eagerly sweeps [0x78|g1] at CommitCheckpointCut
//     without writing 0x7C|0x02 tombstones, preserves ItemFlagFinalize, and never
//     touches colliding g2.
func TestWaveB1_Exact16BGroupIndex0x78NoCollisionAndFinalizeImmune(t *testing.T) {
	xxh1 := [16]byte{0xb8, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0x5d, 0x17, 0xb5, 0x08, 0x3b, 0xbc, 0x56, 0xaf}
	xxh2 := [16]byte{0xb9, 0x39, 0x42, 0xea, 0x7b, 0x73, 0x82, 0x67, 0xf4, 0xd8, 0xd0, 0x0b, 0x3b, 0xbc, 0x56, 0xae}
	if xxh1 == xxh2 || xxh3.Hash(xxh1[:]) != xxh3.Hash(xxh2[:]) {
		t.Fatal("xxh3 test pair must be distinct and collide")
	}
	mix1, mix2 := makeMix64CollidingGroupPair()
	if mix1 == mix2 || mix64GroupHashForTest(mix1) != mix64GroupHashForTest(mix2) {
		t.Fatal("mix64 test pair must be distinct and collide")
	}

	for _, tc := range []struct {
		name   string
		g1, g2 [16]byte
	}{
		{"xxh3_collision", xxh1, xxh2},
		{"mix64_collision", mix1, mix2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			// Enqueue 2 regular items + 1 finalize item for g1 across q=1,2, and 3 regular items for g2 across q=1,2.
			entries := []SpillEntry{
				{QueueID: 1, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1, GroupID: tc.g1, Payload: makePayload(1, 128)},
				{QueueID: 2, AtMS: 1100, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2, GroupID: tc.g1, Payload: makePayload(2, 128)},
				{QueueID: 1, AtMS: 1200, ItemKey: makeTestItemKey(3), EnqueueSeq: 3, WALSeq: 3, GroupID: tc.g1, Flags: queue.ItemFlagFinalize, Payload: makePayload(3, 128)},
				{QueueID: 1, AtMS: 1300, ItemKey: makeTestItemKey(4), EnqueueSeq: 4, WALSeq: 4, GroupID: tc.g2, Payload: makePayload(4, 128)},
				{QueueID: 2, AtMS: 1400, ItemKey: makeTestItemKey(5), EnqueueSeq: 5, WALSeq: 5, GroupID: tc.g2, Payload: makePayload(5, 128)},
				{QueueID: 2, AtMS: 1500, ItemKey: makeTestItemKey(6), EnqueueSeq: 6, WALSeq: 6, GroupID: tc.g2, Payload: makePayload(6, 128)},
			}
			for _, e := range entries {
				if _, err := h.store.PutDirectCold(ctx, e); err != nil {
					t.Fatalf("PutDirectCold(seq=%d): %v", e.EnqueueSeq, err)
				}
			}
			if err := h.store.FlushAndSync(ctx); err != nil {
				t.Fatalf("FlushAndSync(6): %v", err)
			}
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatalf("FlushPendingSST(6): %v", err)
			}
			if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, 6)); err != nil {
				t.Fatalf("CommitCheckpointCut(6): %v", err)
			}

			// Cancel g1 at seq=7 under Single-Cut: overlay immediately hides g1 regular items, keeps g1 finalize + all g2.
			if err := h.store.CancelGroup(ctx, 0, tc.g1, 7); err != nil {
				t.Fatalf("CancelGroup(g1): %v", err)
			}
			g1Pre, err := h.store.GroupItems(ctx, tc.g1)
			if err != nil || len(g1Pre) != 1 || g1Pre[0].Flags&queue.ItemFlagFinalize == 0 {
				t.Fatalf("GroupItems(g1 pre-cut) = %+v err=%v, want only finalize item", g1Pre, err)
			}
			g2Pre, err := h.store.GroupItems(ctx, tc.g2)
			if err != nil || len(g2Pre) != 3 {
				t.Fatalf("GroupItems(g2 pre-cut) = %d err=%v, want 3 surviving items", len(g2Pre), err)
			}

			// Commit cut 7: eagerly sweeps g1 non-finalize rows via [0x78|g1], writes ZERO 0x7C|0x02 tombstones.
			if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, 7)); err != nil {
				t.Fatalf("CommitCheckpointCut(7): %v", err)
			}
			if c02 := countMetaSubtypeKeys(t, h.store, 0x02); c02 != 0 {
				t.Fatalf("expected 0 0x7C|0x02 group cancel tombstones after CommitCheckpointCut, got %d", c02)
			}
			// Exactly 4 live items remain (1 g1 finalize + 3 g2).
			if n78, n79, n7B := countFamilyKeys(t, h.store, FamilyGroup), countFamilyKeys(t, h.store, FamilyOrder), countFamilyKeys(t, h.store, FamilyExactItem); n78 != 4 || n79 != 4 || n7B != 4 {
				t.Fatalf("4-family count mismatch after eager 0x78 cancel: 0x78=%d 0x79=%d 0x7B=%d, want 4", n78, n79, n7B)
			}
			g1Post, err := h.store.GroupItems(ctx, tc.g1)
			if err != nil || len(g1Post) != 1 || g1Post[0].ItemKey != makeTestItemKey(3) {
				t.Fatalf("GroupItems(g1 post-cut) = %+v err=%v, want finalize key 3", g1Post, err)
			}
			g2Post, err := h.store.GroupItems(ctx, tc.g2)
			if err != nil || len(g2Post) != 3 {
				t.Fatalf("GroupItems(g2 post-cut) = %d err=%v, want 3", len(g2Post), err)
			}
		})
	}
}

// TestWaveB1_C6ZeroPayloadReadWindowedBulkCancelGCSweep verifies C6 at the
// coldstore layer with >256 cold items so CommitCheckpointCut spills 0x7C|0x05
// to Pebble and RunMaintenanceGC finishes sweeping with ZERO coldlog payload reads,
// preserving ItemFlagFinalize, outside-window items, and post-cancel live arrivals,
// and returning segments & raw keys to 0 post-drain.
func TestWaveB1_C6ZeroPayloadReadWindowedBulkCancelGCSweep(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	h.store.EnableSingleCut(0)

	const (
		qID           uint64 = 1
		winStartMS    int64  = 1_700_000_100_000
		winEndMS      int64  = 1_700_000_200_000
		inWinRegular         = 350 // > 256 inline threshold so 0x7C|0x05 spills to Pebble GC!
		inWinFinalize        = 5
		outWinRegular        = 150
		postCancel           = 95
	)

	var seq uint64
	var survivors []SpillEntry

	// 1. In-window regular items (must be swept by C6).
	for i := 0; i < inWinRegular; i++ {
		seq++
		ts := winStartMS + int64(i*100)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(seq), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: makeULIDGroupWithTS(ts, seq),
			Payload: makePayload(seq, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold(inWin %d): %v", i, err)
		}
	}
	// 2. In-window ItemFlagFinalize items (must NEVER be canceled or swept).
	for i := 0; i < inWinFinalize; i++ {
		seq++
		ts := winStartMS + int64(i*100)
		e := SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(seq), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: makeULIDGroupWithTS(ts, seq),
			Flags: queue.ItemFlagFinalize, Payload: makePayload(seq, 256),
		}
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold(fin %d): %v", i, err)
		}
		survivors = append(survivors, e)
	}
	// 3. Outside-window items (both before winStartMS and after winEndMS).
	for i := 0; i < outWinRegular; i++ {
		seq++
		ts := winStartMS - 50_000 + int64(i*100)
		if i%2 == 1 {
			ts = winEndMS + 50_000 + int64(i*100)
		}
		e := SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(seq), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: makeULIDGroupWithTS(ts, seq),
			Payload: makePayload(seq, 256),
		}
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold(outWin %d): %v", i, err)
		}
		survivors = append(survivors, e)
	}

	// Flush + seal + ingest + commit initial cut so all 505 items live in sealed cold segments + Pebble.
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(init): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(init): %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, seq)); err != nil {
		t.Fatalf("CommitCheckpointCut(init): %v", err)
	}

	// 4. Issue windowed BulkCancel covering [winStartMS, winEndMS] at cancelSeq.
	seq++
	cancelSeq := seq
	if err := h.store.BulkCancelWindow(ctx, qID, winStartMS, winEndMS, cancelSeq); err != nil {
		t.Fatalf("BulkCancelWindow: %v", err)
	}

	// 5. Enqueue post-cancel live arrivals INSIDE [winStartMS, winEndMS] with EnqueueSeq > cancelSeq.
	for i := 0; i < postCancel; i++ {
		seq++
		ts := winStartMS + int64(i*100)
		e := SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(seq), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: makeULIDGroupWithTS(ts, seq),
			Payload: makePayload(seq, 256),
		}
		if _, err := h.store.PutDirectCold(ctx, e); err != nil {
			t.Fatalf("PutDirectCold(postCancel %d): %v", i, err)
		}
		survivors = append(survivors, e)
	}

	// Flush + seal + ingest post-cancel arrivals, then commit cut.
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal(post): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(post): %v", err)
	}
	preadsBefore := h.ioPool.PreadCount()
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, seq)); err != nil {
		t.Fatalf("CommitCheckpointCut(cancel+post): %v", err)
	}

	// Because >256 in-window rows existed, 0x7C|0x05 must be persisted for GC to finish sweeping.
	if c05 := countMetaSubtypeKeys(t, h.store, MetaSubtypeWindowedBulkCancel); c05 == 0 {
		t.Fatalf("expected 0x7C|0x05 spillover marker for >256 windowed cancel rows, got 0")
	}

	// Run C6 sweepWindowedBulkCancels until all remaining in-window rows are swept with ZERO coldlog preads.
	for round := 0; round < 8; round++ {
		if _, _, err := h.store.sweepWindowedBulkCancels(ctx); err != nil {
			t.Fatalf("sweepWindowedBulkCancels round %d: %v", round, err)
		}
	}
	preadsAfter := h.ioPool.PreadCount()
	if preadsAfter != preadsBefore {
		t.Fatalf("C6 violated zero-payload-read invariant: coldlog PreadCount grew %d -> %d", preadsBefore, preadsAfter)
	}
	t.Logf("C6 coldstore sweep (%d in-window canceled rows): coldlog preads=%d", inWinRegular, preadsAfter-preadsBefore)

	wantSurvivors := len(survivors) // 5 + 150 + 95 = 250
	if n78, n79, n7B := countFamilyKeys(t, h.store, FamilyGroup), countFamilyKeys(t, h.store, FamilyOrder), countFamilyKeys(t, h.store, FamilyExactItem); n78 != wantSurvivors || n79 != wantSurvivors || n7B != wantSurvivors {
		t.Fatalf("post-C6-sweep 4-family mismatch: 0x78=%d 0x79=%d 0x7B=%d, want %d", n78, n79, n7B, wantSurvivors)
	}

	// Verify every survivor is still readable and every in-window regular item is gone.
	gotOrder, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, wantSurvivors+50)
	if err != nil || len(gotOrder) != wantSurvivors {
		t.Fatalf("ScanDueOrder post-C6 = %d err=%v, want %d", len(gotOrder), err, wantSurvivors)
	}

	// Drain all remaining survivors, commit cut, run GC, and assert 0 keys + 0 segments + 0 0x7C|0x05 (Rule #2).
	for _, e := range survivors {
		seq++
		if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
			t.Fatalf("DeleteItemWithWALSeq(seq=%d): %v", e.EnqueueSeq, err)
		}
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, seq)); err != nil {
		t.Fatalf("CommitCheckpointCut(drain): %v", err)
	}
	if err := h.store.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex(drain): %v", err)
	}
	for round := 0; round < 4; round++ {
		if _, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{MaxRelocateSegments: 8}); err != nil {
			t.Fatalf("RunMaintenanceGC drain %d: %v", round, err)
		}
	}

	for _, fam := range []byte{FamilyGroup, FamilyOrder, FamilyEligibility, FamilyExactItem} {
		if cnt := countFamilyKeys(t, h.store, fam); cnt != 0 {
			t.Fatalf("post-drain family 0x%02x has %d leaked keys", fam, cnt)
		}
	}
	if c02, c05 := countMetaSubtypeKeys(t, h.store, 0x02), countMetaSubtypeKeys(t, h.store, MetaSubtypeWindowedBulkCancel); c02 != 0 || c05 != 0 {
		t.Fatalf("post-drain cancel tombstones leaked: 0x7C|0x02=%d 0x7C|0x05=%d", c02, c05)
	}
	if segs := h.clog.ListSegments(); len(segs) != 0 {
		t.Fatalf("post-drain leaked %d coldlog segments", len(segs))
	}
}

// TestWaveB1_RealPebbleC7AndC10Latency benchmarks C10 (LookupExactByItemKey)
// and C7 (GroupItems via 0x78 prefix seek) on a real Pebble-backed Store so
// numbers reflect real LSM SeekGE latency rather than MemPartitionHandle map sorting.
func TestWaveB1_RealPebbleC7AndC10Latency(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	h.store.EnableSingleCut(0)

	const totalItems = 10_000
	const numQueues = 2_000
	targetGID := makeULIDGroupWithTS(1_700_000_555_000, 777_777)
	var targetKey queue.ItemKey

	for i := uint64(1); i <= totalItems; i++ {
		qID := (i % numQueues) + 1
		gid := makeULIDGroupWithTS(1_700_000_000_000+int64(i), i)
		ik := makeTestItemKey(i)
		if i == 5_000 {
			targetKey = ik
		}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 100_000 + int64(i), ItemKey: ik,
			EnqueueSeq: i, WALSeq: i, GroupID: gid, Payload: makePayload(i, 64),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", i, err)
		}
	}
	for j := uint64(1); j <= 3; j++ {
		seq := totalItems + j
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 100_000 + int64(seq), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: targetGID, Payload: makePayload(seq, 64),
		}); err != nil {
			t.Fatalf("PutDirectCold(target %d): %v", j, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, totalItems+3)); err != nil {
		t.Fatalf("CommitCheckpointCut: %v", err)
	}

	preadsBefore := h.ioPool.PreadCount()

	// C10: Partition-wide 0x7B miss + cold hit on 2,000 queues / 10,003 items.
	const iters = 200
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		if _, ok, err := h.store.LookupExactByItemKey(ctx, makeTestItemKey(999_999+uint64(i))); err != nil || ok {
			t.Fatalf("LookupExactByItemKey(miss): ok=%v err=%v", ok, err)
		}
	}
	c10Miss := time.Since(t0) / iters

	t1 := time.Now()
	for i := 0; i < iters; i++ {
		got, ok, err := h.store.LookupExactByItemKey(ctx, targetKey)
		if err != nil || !ok || got.EnqueueSeq != 5_000 {
			t.Fatalf("LookupExactByItemKey(hit): got=%+v ok=%v err=%v", got, ok, err)
		}
	}
	c10Hit := time.Since(t1) / iters

	// C7: GroupItems via [0x78|targetGID] prefix seek across 10,000 unrelated items.
	t2 := time.Now()
	for i := 0; i < iters; i++ {
		items, err := h.store.GroupItems(ctx, targetGID)
		if err != nil || len(items) != 3 {
			t.Fatalf("GroupItems(target): len=%d err=%v, want 3", len(items), err)
		}
	}
	c7Dur := time.Since(t2) / iters
	preadsAfter := h.ioPool.PreadCount()

	t.Logf("Real Pebble (%d queues, %d items): C10 miss=%v C10 hit=%v C7 GroupItems(3/10003)=%v coldlog_preads=%d",
		numQueues, totalItems+3, c10Miss, c10Hit, c7Dur, preadsAfter-preadsBefore)
	if preadsAfter != preadsBefore {
		t.Fatalf("expected 0 coldlog preads for C7/C10 index queries, got %d", preadsAfter-preadsBefore)
	}
}

// TestWaveB1_UnsaturatedWindowedBulkCancelNoResurrectBufferedAndPending is the
// P0 regression test for Finding 1: an unsaturated (<=256) WindowedBulkCancel
// committed without a prior FlushPendingSST must still prune matching items
// from bufferedItems and pendingExact so a subsequent FlushPendingSST cannot
// resurrect them into Pebble.
func TestWaveB1_UnsaturatedWindowedBulkCancelNoResurrectBufferedAndPending(t *testing.T) {
	const (
		qID        uint64 = 1
		winStartMS int64  = 1_700_000_100_000
		winEndMS   int64  = 1_700_000_200_000
	)

	for _, tc := range []struct {
		name           string
		flushToPending bool
	}{
		{"bufferedItems", false},
		{"pendingExact", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
				c.SingleCut = true
			})
			defer h.close()

			inWinGID := makeULIDGroupWithTS(winStartMS+5_000, 1)
			entry := SpillEntry{
				QueueID:    qID,
				AtMS:       10_000,
				ItemKey:    makeTestItemKey(1),
				EnqueueSeq: 1,
				WALSeq:     1,
				GroupID:    inWinGID,
				Payload:    makePayload(1, 256),
			}
			if tc.flushToPending {
				if _, err := h.store.PutDirectCold(ctx, entry); err != nil {
					t.Fatalf("PutDirectCold: %v", err)
				}
				if err := h.store.FlushAndSync(ctx); err != nil {
					t.Fatalf("FlushAndSync: %v", err)
				}
				h.store.metaMu.Lock()
				pendN := len(h.store.pendingExact)
				h.store.metaMu.Unlock()
				if pendN != 1 {
					t.Fatalf("expected 1 item in pendingExact, got %d", pendN)
				}
			} else {
				if err := h.store.Spill(ctx, entry); err != nil {
					t.Fatalf("Spill: %v", err)
				}
				h.store.metaMu.Lock()
				bufN := len(h.store.bufferedItems)
				h.store.metaMu.Unlock()
				if bufN != 1 {
					t.Fatalf("expected 1 item in bufferedItems, got %d", bufN)
				}
			}

			// Unsaturated (<=256) BulkCancelWindow + BeginCheckpointCut + CommitCheckpointCut
			// WITHOUT calling FlushPendingSST beforehand.
			if err := h.store.BulkCancelWindow(ctx, qID, winStartMS, winEndMS, 2); err != nil {
				t.Fatalf("BulkCancelWindow: %v", err)
			}
			cut := mustBeginCut(t, h.store, 2)
			if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
				t.Fatalf("CommitCheckpointCut: %v", err)
			}

			// Flush spill buffers & SST: canceled item MUST NOT resurrect!
			if err := h.store.FlushAndSync(ctx); err != nil {
				t.Fatalf("post-commit FlushAndSync: %v", err)
			}
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatalf("post-commit FlushPendingSST: %v", err)
			}

			got, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10)
			if err != nil || len(got) != 0 {
				t.Fatalf("canceled item resurrected! ScanDueOrder=%+v err=%v", got, err)
			}
			for _, fam := range []byte{FamilyGroup, FamilyOrder, FamilyEligibility, FamilyExactItem} {
				if cnt := countFamilyKeys(t, h.store, fam); cnt != 0 {
					t.Fatalf("raw Pebble family 0x%02x has %d resurrected keys, want 0", fam, cnt)
				}
			}
			assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "unsaturated-"+tc.name)
		})
	}
}

// TestWaveB1_IdempotentCommitCheckpointCutRefreshesWindowedBulkCount is the P1
// regression test for Finding 2: all 3 idempotent CommitCheckpointCut early-return
// paths must call refreshWindowedBulkCancelCountMetaLocked when clearing inFlightCut.
func TestWaveB1_IdempotentCommitCheckpointCutRefreshesWindowedBulkCount(t *testing.T) {
	const (
		qID        uint64 = 1
		winStartMS int64  = 1_700_000_100_000
		winEndMS   int64  = 1_700_000_200_000
	)

	for _, tc := range []struct {
		name string
		mode int // 0=fast early return, 1=post-wait early return, 2=Phase A inside applyIndex
	}{
		{"fast_early_return", 0},
		{"post_wait_early_return", 1},
		{"phase_a_apply_index_return", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
				c.SingleCut = true
			})
			defer h.close()

			if err := h.store.BulkCancelWindow(ctx, qID, winStartMS, winEndMS, 5); err != nil {
				t.Fatalf("BulkCancelWindow: %v", err)
			}
			cut := mustBeginCut(t, h.store, 5)
			if got := h.store.windowedBulkCancelCount.Load(); got != 1 {
				t.Fatalf("expected windowedBulkCancelCount=1 while inFlightCut pinned, got %d", got)
			}

			switch tc.mode {
			case 0:
				h.store.metaMu.Lock()
				h.store.appliedCutSeq = cut.CutSeq
				h.store.appliedCutGen = cut.CutGen
				h.store.metaMu.Unlock()
			case 1:
				buildDone := make(chan struct{})
				h.store.metaMu.Lock()
				h.store.buildActive = true
				h.store.buildDone = buildDone
				h.store.appliedCutSeq = cut.CutSeq
				h.store.appliedCutGen = cut.CutGen
				h.store.metaMu.Unlock()
				go func() {
					time.Sleep(10 * time.Millisecond)
					h.store.metaMu.Lock()
					h.store.buildActive = false
					close(buildDone)
					h.store.buildDone = nil
					h.store.metaMu.Unlock()
				}()
			case 2:
				h.store.metaMu.Lock()
				h.store.beforeCommitCutApplyHook = func() {
					h.store.metaMu.Lock()
					h.store.appliedCutSeq = cut.CutSeq
					h.store.appliedCutGen = cut.CutGen
					h.store.metaMu.Unlock()
				}
				h.store.metaMu.Unlock()
			}

			if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
				t.Fatalf("CommitCheckpointCut: %v", err)
			}
			if h.store.HasInFlightCut() {
				t.Fatalf("expected inFlightCut cleared after idempotent CommitCheckpointCut")
			}
			if got := h.store.windowedBulkCancelCount.Load(); got != 0 {
				t.Fatalf("windowedBulkCancelCount=%d after idempotent CommitCheckpointCut, want 0", got)
			}
		})
	}
}

// TestWaveB1_ConcurrentBulkCancelWindowNotSkippedBySweep is the P1 regression
// test for Finding 3: a concurrent BulkCancelWindow with CancelSeq <= pl.maxSeq
// arriving while sweepWindowedBulkCancels is running must bump windowedBulkGen
// so the in-flight sweep cannot clobber sweptWindowedBulkSeq and cause the new
// rule to be skipped on the next GC tick.
func TestWaveB1_ConcurrentBulkCancelWindowNotSkippedBySweep(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID       uint64 = 1
		winAStart int64  = 1_700_000_100_000
		winAEnd   int64  = 1_700_000_150_000
		winBStart int64  = 1_700_000_300_000
		winBEnd   int64  = 1_700_000_350_000
	)

	// Insert 5 rows in Window A (seq 1..5) and 5 rows in Window B (seq 6..10).
	for i := uint64(1); i <= 5; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, GroupID: makeULIDGroupWithTS(winAStart+int64(i*100), i),
			Payload: makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(A %d): %v", i, err)
		}
	}
	for i := uint64(6); i <= 10; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, GroupID: makeULIDGroupWithTS(winBStart+int64(i*100), i),
			Payload: makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(B %d): %v", i, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Register Window A rule with high CancelSeq=20.
	if err := h.store.BulkCancelWindow(ctx, qID, winAStart, winAEnd, 20); err != nil {
		t.Fatalf("BulkCancelWindow(A): %v", err)
	}

	// Inject a concurrent Window B rule with CancelSeq=15 <= pl.maxSeq(20)
	// right after sweepWindowedBulkCancels snapshots its plan!
	var hookErr error
	hookFired := false
	h.store.metaMu.Lock()
	h.store.afterWinBulkPlanHook = func() {
		if hookFired {
			return
		}
		hookFired = true
		hookErr = h.store.BulkCancelWindow(ctx, qID, winBStart, winBEnd, 15)
	}
	h.store.metaMu.Unlock()

	if _, pending1, err := h.store.sweepWindowedBulkCancels(ctx); err != nil {
		t.Fatalf("sweepWindowedBulkCancels #1: %v", err)
	} else if !pending1 {
		t.Fatalf("expected pending=true after concurrent BulkCancelWindow bumped windowedBulkGen")
	}
	h.store.metaMu.Lock()
	h.store.afterWinBulkPlanHook = nil
	sweptAfter1 := h.store.sweptWindowedBulkSeq[qID]
	h.store.metaMu.Unlock()
	if !hookFired || hookErr != nil {
		t.Fatalf("afterWinBulkPlanHook fired=%v err=%v", hookFired, hookErr)
	}
	if sweptAfter1 >= 20 {
		t.Fatalf("sweepWindowedBulkCancels clobbered sweptWindowedBulkSeq to %d despite concurrent BulkCancelWindow", sweptAfter1)
	}
	// Window A rows should be swept; Window B rows still exist until next GC tick.
	if n79 := countFamilyKeys(t, h.store, FamilyOrder); n79 != 5 {
		t.Fatalf("after tick 1 expected 5 Window B rows remaining in 0x79, got %d", n79)
	}

	// Tick 2 MUST NOT skip Window B!
	if _, pending2, err := h.store.sweepWindowedBulkCancels(ctx); err != nil {
		t.Fatalf("sweepWindowedBulkCancels #2: %v", err)
	} else if pending2 {
		t.Fatalf("expected pending=false after tick 2 completed sweep")
	}
	for _, fam := range []byte{FamilyGroup, FamilyOrder, FamilyEligibility, FamilyExactItem} {
		if cnt := countFamilyKeys(t, h.store, fam); cnt != 0 {
			t.Fatalf("after tick 2 family 0x%02x has %d unswept keys (Window B was skipped!)", fam, cnt)
		}
	}
	h.store.metaMu.Lock()
	sweptAfter2 := h.store.sweptWindowedBulkSeq[qID]
	_, hasCur := h.store.windowedBulkCursor[qID]
	h.store.metaMu.Unlock()
	if sweptAfter2 != 20 || hasCur {
		t.Fatalf("after tick 2 expected sweptWindowedBulkSeq=20 and no cursor, got seq=%d hasCur=%v", sweptAfter2, hasCur)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "concurrent-winbulk-sweep")
}

// TestWaveB1_WindowedBulkSweepScanBudgetAndCursorResume is the P2 regression
// test for Finding 4 (Rule #5 scalability): a queue with >scanBudget out-of-window
// rows must yield cleanly after scanning at most scanBudget rows, resume from its
// volatile cursor on subsequent GC ticks until reaching the end, and reset the
// cursor when a new BulkCancelWindow rule arrives.
func TestWaveB1_WindowedBulkSweepScanBudgetAndCursorResume(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		qID           uint64 = 1
		outWinCount          = 350 // > 256 inline threshold AND > scanBudget(100)
		inWinCount           = 10
		winStartMS    int64  = 1_700_000_500_000
		winEndMS      int64  = 1_700_000_600_000
		earlyWinStart int64  = 1_700_000_100_000
		earlyWinEnd   int64  = 1_700_000_100_500
		scanBudget           = 100
	)

	var seq uint64
	// 350 out-of-window rows at AtMS 10_001..10_350 (first 5 in earlyWin for cursor-reset test).
	for i := 1; i <= outWinCount; i++ {
		seq++
		ts := int64(1_700_000_200_000) + int64(i*10)
		if i <= 5 {
			ts = earlyWinStart + int64(i*50)
		}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 10_000 + int64(i), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: makeULIDGroupWithTS(ts, seq),
			Payload: makePayload(seq, 64),
		}); err != nil {
			t.Fatalf("PutDirectCold(outWin %d): %v", i, err)
		}
	}
	// 10 in-window rows at the tail (AtMS 20_001..20_010).
	for i := 1; i <= inWinCount; i++ {
		seq++
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 20_000 + int64(i), ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: makeULIDGroupWithTS(winStartMS+int64(i*100), seq),
			Payload: makePayload(seq, 64),
		}); err != nil {
			t.Fatalf("PutDirectCold(inWin %d): %v", i, err)
		}
	}

	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, seq)); err != nil {
		t.Fatalf("CommitCheckpointCut(init): %v", err)
	}

	// Issue windowed BulkCancel covering tail 10 rows; queue has 360 rows > 256 so 0x7C|0x05 spills!
	seq++
	cancelSeq := seq
	if err := h.store.BulkCancelWindow(ctx, qID, winStartMS, winEndMS, cancelSeq); err != nil {
		t.Fatalf("BulkCancelWindow: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, seq)); err != nil {
		t.Fatalf("CommitCheckpointCut(winCancel): %v", err)
	}
	if c05 := countMetaSubtypeKeys(t, h.store, MetaSubtypeWindowedBulkCancel); c05 != 1 {
		t.Fatalf("expected 1 0x7C|0x05 spillover key, got %d", c05)
	}

	// Bound scan budget to 100 rows per tick.
	h.store.metaMu.Lock()
	h.store.testWindowedBulkScanBudget = scanBudget
	h.store.metaMu.Unlock()

	preadsBefore := h.ioPool.PreadCount()

	// Ticks 1..3: scan 100 rows each (all out-of-window), yield cleanly, advance cursor monotonically,
	// do NOT advance sweptWindowedBulkSeq, and tail 10 rows remain unswept until tick 4!
	var prevCur scanOrderFloor
	for tick := 1; tick <= 3; tick++ {
		if _, pending, err := h.store.sweepWindowedBulkCancels(ctx); err != nil {
			t.Fatalf("sweepWindowedBulkCancels tick %d: %v", tick, err)
		} else if !pending {
			t.Fatalf("tick %d: expected pending=true while scanBudget yielded mid-queue", tick)
		}
		if !h.store.HasUnsweptWindowedBulkCancels() {
			t.Fatalf("tick %d: expected HasUnsweptWindowedBulkCancels=true while cursor active", tick)
		}
		h.store.metaMu.Lock()
		cur, hasCur := h.store.windowedBulkCursor[qID]
		swept := h.store.sweptWindowedBulkSeq[qID]
		h.store.metaMu.Unlock()
		if !hasCur {
			t.Fatalf("tick %d: expected active resume cursor after hitting scanBudget=%d", tick, scanBudget)
		}
		if swept != 0 {
			t.Fatalf("tick %d: sweptWindowedBulkSeq=%d before reaching end of queue, want 0", tick, swept)
		}
		if tick > 1 && compareScanOrderFloor(cur.atMS, cur.itemKey, prevCur) <= 0 {
			t.Fatalf("tick %d: resume cursor did not advance: prev=%+v cur=%+v", tick, prevCur, cur)
		}
		prevCur = cur
		if n79 := countFamilyKeys(t, h.store, FamilyOrder); n79 != outWinCount+inWinCount {
			t.Fatalf("tick %d: expected %d rows still in 0x79 before tail reached, got %d", tick, outWinCount+inWinCount, n79)
		}
	}

	// Tick 4: scans remaining 60 rows (50 out-of-window + 10 in-window tail), sweeps all 10,
	// reaches end of queue, clears cursor, and advances sweptWindowedBulkSeq = cancelSeq!
	if swept4, pending4, err := h.store.sweepWindowedBulkCancels(ctx); err != nil {
		t.Fatalf("sweepWindowedBulkCancels tick 4: %v", err)
	} else if swept4 != inWinCount || pending4 {
		t.Fatalf("tick 4: got swept=%d pending=%v, want swept=%d pending=false", swept4, pending4, inWinCount)
	}
	if h.store.HasUnsweptWindowedBulkCancels() {
		t.Fatalf("tick 4: expected HasUnsweptWindowedBulkCancels=false after sweep completion")
	}
	h.store.metaMu.Lock()
	_, hasCur := h.store.windowedBulkCursor[qID]
	swept := h.store.sweptWindowedBulkSeq[qID]
	h.store.metaMu.Unlock()
	if hasCur || swept != cancelSeq {
		t.Fatalf("tick 4: expected completed sweep (hasCur=%v swept=%d want=%d)", hasCur, swept, cancelSeq)
	}
	if n79 := countFamilyKeys(t, h.store, FamilyOrder); n79 != outWinCount {
		t.Fatalf("after tick 4 expected %d surviving out-of-window rows, got %d", outWinCount, n79)
	}
	if h.ioPool.PreadCount() != preadsBefore {
		t.Fatalf("expected 0 coldlog preads during budgeted sweep, got %d", h.ioPool.PreadCount()-preadsBefore)
	}

	// Now verify a second BulkCancelWindow covering the first 5 early rows resets the cursor
	// and sweeps them cleanly across budgeted ticks!
	seq++
	cancelSeq2 := seq
	if err := h.store.BulkCancelWindow(ctx, qID, earlyWinStart, earlyWinEnd, cancelSeq2); err != nil {
		t.Fatalf("BulkCancelWindow #2: %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, seq)); err != nil {
		t.Fatalf("CommitCheckpointCut(winCancel #2): %v", err)
	}
	for tick := 1; tick <= 6; tick++ {
		if _, _, err := h.store.sweepWindowedBulkCancels(ctx); err != nil {
			t.Fatalf("sweep #2 tick %d: %v", tick, err)
		}
	}
	if n79 := countFamilyKeys(t, h.store, FamilyOrder); n79 != outWinCount-5 {
		t.Fatalf("after rule #2 sweep expected %d rows, got %d", outWinCount-5, n79)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "budgeted-cursor-resume")
}

// TestWaveB1_StandaloneCrossQueueAndChangedGroupOverwriteSameItemKeySeq is the
// P2 regression test for Finding 5: standalone post-cut (EnqueueSeq > effCut)
// cross-queue or changed-GroupID overwrites at identical (ItemKey, EnqueueSeq)
// must detect the existing partition-wide 0x7B row in hasPebbleOrderCollision,
// route through activeCut.rewrites -> CommitCheckpointCut Step 3, and preserve
// exact 0x78 <-> 0x7B <-> 0x79 <-> 0x7A 4-family symmetry.
func TestWaveB1_StandaloneCrossQueueAndChangedGroupOverwriteSameItemKeySeq(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	g1 := makeULIDGroupWithTS(1_700_000_111_000, 1)
	g2 := makeULIDGroupWithTS(1_700_000_222_000, 2)
	k1 := makeTestItemKey(101)
	k2 := makeTestItemKey(102)

	// Put k1 (q=1, seq=5, g1) and k2 (q=3, seq=6, g1) and flush directly to Pebble
	// WITHOUT advancing appliedCutSeq (effCut stays 0, so seq=5,6 are post-cut!).
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 1, AtMS: 10_000, ItemKey: k1, EnqueueSeq: 5, WALSeq: 5,
		GroupID: g1, Payload: makePayload(5, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1 init): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 3, AtMS: 15_000, ItemKey: k2, EnqueueSeq: 6, WALSeq: 6,
		GroupID: g1, Payload: makePayload(6, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(k2 init): %v", err)
	}
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync(init): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(init): %v", err)
	}

	// Standalone post-cut cross-queue + changed-GroupID overwrite of k1 at identical (k1, seq=5):
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 2, AtMS: 20_000, ItemKey: k1, EnqueueSeq: 5, WALSeq: 7,
		GroupID: g2, Payload: makePayload(501, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(k1 cross-queue rewrite): %v", err)
	}
	// Standalone post-cut changed-GroupID overwrite of k2 at identical (k2, seq=6) on same queue & AtMS:
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: 3, AtMS: 15_000, ItemKey: k2, EnqueueSeq: 6, WALSeq: 8,
		GroupID: g2, Payload: makePayload(601, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(k2 changed-group rewrite): %v", err)
	}

	// Flush spill buffers & SST: both overwrites MUST route into activeCut.rewrites
	// (k2 immediately via 0x79 changed-GroupID collision; k1 via FlushPendingSST's
	// partition-wide 0x7B conflict interception) without overwriting Pebble directly!
	if err := h.store.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync(post): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(post): %v", err)
	}
	h.store.metaMu.Lock()
	rwCount := len(h.store.activeCut.rewrites)
	pendCount := len(h.store.pendingExact)
	bufCount := len(h.store.bufferedItems)
	h.store.metaMu.Unlock()
	if rwCount != 2 || pendCount != 0 || bufCount != 0 {
		t.Fatalf("expected both overwrites routed to activeCut.rewrites after FlushPendingSST: rewrites=%d pending=%d buffered=%d", rwCount, pendCount, bufCount)
	}
	if err := h.store.CommitCheckpointCut(ctx, mustBeginCut(t, h.store, 8)); err != nil {
		t.Fatalf("CommitCheckpointCut(8): %v", err)
	}

	// Exact 4-family bijection & accounting check (0x78 <-> 0x7B <-> 0x79 <-> 0x7A)!
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "standalone-crossqueue-changedgroup")

	if n78, n79, n7A, n7B := countFamilyKeys(t, h.store, FamilyGroup), countFamilyKeys(t, h.store, FamilyOrder), countFamilyKeys(t, h.store, FamilyEligibility), countFamilyKeys(t, h.store, FamilyExactItem); n78 != 2 || n79 != 2 || n7A != 2 || n7B != 2 {
		t.Fatalf("4-family count mismatch: 0x78=%d 0x79=%d 0x7A=%d 0x7B=%d, want 2", n78, n79, n7A, n7B)
	}
	if g1Items, err := h.store.GroupItems(ctx, g1); err != nil || len(g1Items) != 0 {
		t.Fatalf("old group g1 still has items: %+v err=%v", g1Items, err)
	}
	if g2Items, err := h.store.GroupItems(ctx, g2); err != nil || len(g2Items) != 2 {
		t.Fatalf("new group g2 items=%d err=%v, want 2", len(g2Items), err)
	}
	if q1Items, err := h.store.ScanDueOrder(ctx, 1, math.MaxInt64, 10); err != nil || len(q1Items) != 0 {
		t.Fatalf("old queue 1 still has items: %+v err=%v", q1Items, err)
	}
	if q2Items, err := h.store.ScanDueOrder(ctx, 2, math.MaxInt64, 10); err != nil || len(q2Items) != 1 || q2Items[0].ItemKey != k1 || q2Items[0].GroupID != g2 {
		t.Fatalf("queue 2 items=%+v err=%v, want k1 with g2", q2Items, err)
	}
	if q3Items, err := h.store.ScanDueOrder(ctx, 3, math.MaxInt64, 10); err != nil || len(q3Items) != 1 || q3Items[0].ItemKey != k2 || q3Items[0].GroupID != g2 {
		t.Fatalf("queue 3 items=%+v err=%v, want k2 with g2", q3Items, err)
	}
}
