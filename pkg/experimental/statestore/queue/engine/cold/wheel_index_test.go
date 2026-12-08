package coldqueue

import (
	"context"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func assertWheelIndexParity(t *testing.T, s *ODirectFIFOWheelStore) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()

	// 1. Every tree in s.wheelIndex must be non-empty and satisfy all B-tree invariants.
	expectedByLevel := make(map[wheelLevelKey][]int64)
	for wk := range s.wheel {
		lk := wheelLevelKey{vshard: wk.vshard, level: wk.level}
		expectedByLevel[lk] = append(expectedByLevel[lk], wk.bucketTimeSec)
	}
	for lk := range expectedByLevel {
		sort.Slice(expectedByLevel[lk], func(i, j int) bool {
			return expectedByLevel[lk][i] < expectedByLevel[lk][j]
		})
	}

	if len(s.wheelIndex) != len(expectedByLevel) {
		t.Fatalf("wheelIndex level count mismatch: got %d, want %d", len(s.wheelIndex), len(expectedByLevel))
	}

	for lk, tr := range s.wheelIndex {
		if tr == nil || tr.Len() == 0 {
			t.Fatalf("wheelIndex[%+v] contains nil or empty tree (not pruned)", lk)
		}
		if err := tr.VerifyInvariants(); err != nil {
			t.Fatalf("wheelIndex[%+v] invariant violation: %v", lk, err)
		}

		want := expectedByLevel[lk]
		if tr.Len() != len(want) {
			t.Fatalf("wheelIndex[%+v] len=%d, want %d", lk, tr.Len(), len(want))
		}

		// Walk via wheelIndexNextLocked and verify exact sorted sequence matches s.wheel.
		var got []int64
		minSec := int64(math.MinInt64)
		for {
			sec, ok := s.wheelIndexNextLocked(lk.vshard, lk.level, minSec, math.MaxInt64)
			if !ok {
				break
			}
			got = append(got, sec)
			if sec == math.MaxInt64 {
				break
			}
			minSec = sec + 1
		}
		if len(got) != len(want) {
			t.Fatalf("wheelIndex[%+v] walked %d keys, want %d", lk, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("wheelIndex[%+v] key[%d]=%d, want %d", lk, i, got[i], want[i])
			}
		}
	}
}

func TestWheelSecTreeEdgeCases(t *testing.T) {
	var tr wheelSecTree

	if tr.Len() != 0 {
		t.Fatalf("empty Len=%d, want 0", tr.Len())
	}
	if _, ok := tr.Min(); ok {
		t.Fatalf("empty Min returned ok=true")
	}
	if _, ok := tr.NextAtOrAfter(math.MinInt64, math.MaxInt64); ok {
		t.Fatalf("empty NextAtOrAfter returned ok=true")
	}
	if tr.Delete(0) {
		t.Fatalf("empty Delete returned true")
	}
	if err := tr.VerifyInvariants(); err != nil {
		t.Fatalf("empty VerifyInvariants: %v", err)
	}

	// Negative, zero, and int64 boundary keys.
	extremes := []int64{
		math.MinInt64,
		math.MinInt64 + 1,
		-1_000_000,
		-60,
		-1,
		0,
		1,
		60,
		1_000_000,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}
	for _, k := range extremes {
		if !tr.Insert(k) {
			t.Fatalf("Insert(%d) returned false", k)
		}
		if tr.Insert(k) {
			t.Fatalf("duplicate Insert(%d) returned true", k)
		}
	}
	if tr.Len() != len(extremes) {
		t.Fatalf("Len=%d, want %d", tr.Len(), len(extremes))
	}
	if minK, ok := tr.Min(); !ok || minK != math.MinInt64 {
		t.Fatalf("Min=(%d,%v), want (%d,true)", minK, ok, math.MinInt64)
	}

	// Inverted range must return false.
	if _, ok := tr.NextAtOrAfter(10, 5); ok {
		t.Fatalf("NextAtOrAfter(10, 5) returned ok=true")
	}

	// Exact boundary queries.
	cases := []struct {
		minSec int64
		maxSec int64
		want   int64
		wantOK bool
	}{
		{math.MinInt64, math.MinInt64, math.MinInt64, true},
		{math.MinInt64 + 1, math.MinInt64 + 1, math.MinInt64 + 1, true},
		{math.MinInt64 + 2, -1_000_001, 0, false},
		{math.MinInt64 + 2, -1_000_000, -1_000_000, true},
		{-59, -2, 0, false},
		{-59, -1, -1, true},
		{-1, 1, -1, true},
		{2, 59, 0, false},
		{2, 60, 60, true},
		{math.MaxInt64, math.MaxInt64, math.MaxInt64, true},
		{math.MaxInt64 - 1, math.MaxInt64, math.MaxInt64 - 1, true},
	}
	for _, tc := range cases {
		got, ok := tr.NextAtOrAfter(tc.minSec, tc.maxSec)
		if ok != tc.wantOK || (ok && got != tc.want) {
			t.Fatalf("NextAtOrAfter(%d, %d) = (%d, %v), want (%d, %v)",
				tc.minSec, tc.maxSec, got, ok, tc.want, tc.wantOK)
		}
	}

	// Delete missing key on a 2-level tree with a 1-key root whose two children
	// each have wheelTreeMinKeys: forces top-down root merge during a miss and
	// verifies root collapse keeps all B-tree invariants intact.
	var mergeMiss wheelSecTree
	for i := int64(0); i < int64(wheelTreeMaxKeys+1); i++ {
		if !mergeMiss.Insert(i * 2) {
			t.Fatalf("mergeMiss.Insert(%d) returned false", i*2)
		}
	}
	if mergeMiss.root.leaf || mergeMiss.root.n != 1 {
		t.Fatalf("expected 2-level tree with 1-key root, got leaf=%v n=%d", mergeMiss.root.leaf, mergeMiss.root.n)
	}
	// Delete one key from the right child so both children have exactly wheelTreeMinKeys.
	if !mergeMiss.Delete(int64(wheelTreeMaxKeys) * 2) {
		t.Fatalf("failed to trim right child")
	}
	if mergeMiss.Delete(3) {
		t.Fatalf("Delete of missing key 3 returned true")
	}
	if err := mergeMiss.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after miss-triggered root merge: %v", err)
	}
	if mergeMiss.Len() != wheelTreeMaxKeys {
		t.Fatalf("mergeMiss Len=%d, want %d", mergeMiss.Len(), wheelTreeMaxKeys)
	}

	// Delete all keys from extremes tree.
	for _, k := range extremes {
		if !tr.Delete(k) {
			t.Fatalf("Delete(%d) returned false", k)
		}
		if tr.Delete(k) {
			t.Fatalf("second Delete(%d) returned true", k)
		}
		if err := tr.VerifyInvariants(); err != nil {
			t.Fatalf("VerifyInvariants after Delete(%d): %v", k, err)
		}
	}
	if tr.Len() != 0 || tr.root != nil {
		t.Fatalf("tree not empty after deleting all keys: len=%d root=%v", tr.Len(), tr.root)
	}
}

func TestWheelSecTreeStress10k(t *testing.T) {
	rng := sim.NewRand(20261208)
	var tr wheelSecTree
	ref := make(map[int64]struct{}, 10_000)

	const total = 10_000
	keys := make([]int64, total)
	for i := 0; i < total; i++ {
		// Mix negative and positive timestamps across a wide sparse range.
		keys[i] = int64(i-5_000)*7 + int64(rng.IntN(5))
	}
	// Shuffle insertion order.
	for i := len(keys) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		keys[i], keys[j] = keys[j], keys[i]
	}

	for i, k := range keys {
		_, existed := ref[k]
		got := tr.Insert(k)
		if got == existed {
			t.Fatalf("Insert(%d) returned %v, existed=%v", k, got, existed)
		}
		ref[k] = struct{}{}
		if i%500 == 0 {
			if err := tr.VerifyInvariants(); err != nil {
				t.Fatalf("VerifyInvariants during insert %d: %v", i, err)
			}
		}
	}
	// Duplicate pass on existing keys (including full nodes).
	for i := 0; i < 500; i++ {
		if tr.Insert(keys[i]) {
			t.Fatalf("duplicate Insert(%d) returned true", keys[i])
		}
	}
	if err := tr.VerifyInvariants(); err != nil {
		t.Fatalf("VerifyInvariants after 10k inserts: %v", err)
	}
	if tr.Len() != len(ref) {
		t.Fatalf("Len=%d, want %d", tr.Len(), len(ref))
	}

	sorted := make([]int64, 0, len(ref))
	for k := range ref {
		sorted = append(sorted, k)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	if minK, ok := tr.Min(); !ok || minK != sorted[0] {
		t.Fatalf("Min=(%d,%v), want (%d,true)", minK, ok, sorted[0])
	}

	// Verify full ascending cursor walk matches sorted slice.
	minSec := int64(math.MinInt64)
	for idx, want := range sorted {
		got, ok := tr.NextAtOrAfter(minSec, math.MaxInt64)
		if !ok || got != want {
			t.Fatalf("walk idx=%d: NextAtOrAfter(%d, MaxInt64)=(%d,%v), want (%d,true)", idx, minSec, got, ok, want)
		}
		minSec = got + 1
	}
	if _, ok := tr.NextAtOrAfter(minSec, math.MaxInt64); ok {
		t.Fatalf("expected end of walk, got extra key")
	}

	// Verify 1,000 random range queries against sort.Search.
	for i := 0; i < 1_000; i++ {
		lo := int64(rng.IntN(80_000)) - 40_000
		hi := lo + int64(rng.IntN(500)) - 50
		got, gotOK := tr.NextAtOrAfter(lo, hi)

		var want int64
		wantOK := false
		if lo <= hi {
			pos := sort.Search(len(sorted), func(idx int) bool { return sorted[idx] >= lo })
			if pos < len(sorted) && sorted[pos] <= hi {
				want = sorted[pos]
				wantOK = true
			}
		}
		if gotOK != wantOK || (gotOK && got != want) {
			t.Fatalf("range [%d,%d]: got (%d,%v), want (%d,%v)", lo, hi, got, gotOK, want, wantOK)
		}
	}

	// Delete in mixed patterns:
	// 1) First 2,000 smallest (exercises borrowFromNext & left-edge merges)
	// 2) Last 2,000 largest (exercises borrowFromPrev & right-edge merges)
	// 3) Remaining keys in random order interspersed with misses.
	for i := 0; i < 2_000; i++ {
		k := sorted[i]
		if !tr.Delete(k) {
			t.Fatalf("Delete min %d returned false", k)
		}
		delete(ref, k)
		if i%250 == 0 {
			if err := tr.VerifyInvariants(); err != nil {
				t.Fatalf("VerifyInvariants after delete-min %d: %v", i, err)
			}
		}
	}
	for i := len(sorted) - 1; i >= len(sorted)-2_000; i-- {
		k := sorted[i]
		if !tr.Delete(k) {
			t.Fatalf("Delete max %d returned false", k)
		}
		delete(ref, k)
		if i%250 == 0 {
			if err := tr.VerifyInvariants(); err != nil {
				t.Fatalf("VerifyInvariants after delete-max %d: %v", i, err)
			}
		}
	}

	rem := sorted[2_000 : len(sorted)-2_000]
	for i := len(rem) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		rem[i], rem[j] = rem[j], rem[i]
	}
	for i, k := range rem {
		// Probe non-existent key occasionally to exercise miss-path merges.
		if i%17 == 0 {
			miss := k + 999_999
			if _, ok := ref[miss]; !ok {
				if tr.Delete(miss) {
					t.Fatalf("Delete missing %d returned true", miss)
				}
			}
		}
		if !tr.Delete(k) {
			t.Fatalf("Delete rand %d returned false", k)
		}
		delete(ref, k)
		if i%500 == 0 {
			if err := tr.VerifyInvariants(); err != nil {
				t.Fatalf("VerifyInvariants after delete-rand %d: %v", i, err)
			}
		}
	}

	if tr.Len() != 0 || tr.root != nil {
		t.Fatalf("expected empty tree after deleting all 10k keys, got len=%d root=%v", tr.Len(), tr.root)
	}
	if err := tr.VerifyInvariants(); err != nil {
		t.Fatalf("final VerifyInvariants: %v", err)
	}
}

func TestWheelIndexParityLifecycle(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(7741))
	fs.SetRequireAlignedIO(PageSize)
	baseTime := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	openStore := func() *ODirectFIFOWheelStore {
		t.Helper()
		s, err := Open(Options{
			FS:                    fs,
			Clock:                 clk,
			SyncIO:                true,
			MaxStagingBytes:       256 << 10,
			PromoteThresholdBytes: 8 << 10,
			StormThresholdBytes:   8 << 10,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return s
	}

	s := openStore()
	defer func() { _ = s.Close() }()
	assertWheelIndexParity(t, s)

	nowMS := clk.NowMS()
	var nextID uint64 = 1
	mkItem := func(atMS int64, payloadLen int) ColdItem {
		id := nextID
		nextID++
		p := make([]byte, payloadLen)
		for i := range p {
			p[i] = byte(id)
		}
		return ColdItem{
			ItemIDHash:  ItemKeyFromUint64(id),
			PointerHash: PointerHashFromUint64(100 + (id % 4)),
			AtMS:        atMS,
			EnqueueLSN:  id,
			Payload:     p,
		}
	}

	// 1. Seed items across L0, L1, L2, L3 on vshard 0 and vshard 1.
	//    - L0 bucket at nowMS+5s with two items in the same second: +5000ms (due at +5200ms) and +5800ms (deferredSameBucket!)
	//    - Heavy L1 bucket at nowMS+5m (> StormThresholdBytes) to exercise stormMode.
	//    - Heavy L3 bucket at nowMS+2d (all items in same L2 hour -> promotes to 0x12, seals, and fast-forwards L3->L2!).
	//    - Additional L2 & L3 buckets for TrimDeadWheel, DefragStepItems, and recovery.
	l0DueItem := mkItem(nowMS+5_000, 32)
	l0DeferredItem := mkItem(nowMS+5_800, 32)

	var v0Items []ColdItem
	v0Items = append(v0Items, l0DueItem, l0DeferredItem)

	// Heavy L1 bucket (stormMode trigger).
	l1StormBase := nowMS + 5*60_000
	for i := 0; i < 12; i++ {
		v0Items = append(v0Items, mkItem(l1StormBase+int64(i)*100, 1024))
	}

	// L2 buckets across two hours (first hour will have dead items for TrimDeadWheel,
	// second hour will be cascaded/recovered).
	l2Hour1 := nowMS + 2*3600_000
	l2Hour2 := nowMS + 4*3600_000
	var deadIDs = make(map[ItemKey]bool)
	for i := 0; i < 4; i++ {
		it := mkItem(l2Hour1+int64(i)*1000, 64)
		deadIDs[it.ItemIDHash] = true
		v0Items = append(v0Items, it)
	}
	for i := 0; i < 4; i++ {
		v0Items = append(v0Items, mkItem(l2Hour2+int64(i)*1000, 64))
	}

	// Heavy L3 bucket whose items all fall into a single L2 hour so L3->L2 fast-forwards.
	l3FastFwdBase := nowMS + 3*86400_000 + 3600_000
	for i := 0; i < 16; i++ {
		v0Items = append(v0Items, mkItem(l3FastFwdBase+int64(i)*1000, 1024))
	}

	// Another L3 bucket further out for defrag + recovery.
	l3FarBase := nowMS + 5*86400_000 + 7200_000
	for i := 0; i < 6; i++ {
		it := mkItem(l3FarBase+int64(i)*1000, 128)
		if i < 3 {
			deadIDs[it.ItemIDHash] = true
		}
		v0Items = append(v0Items, it)
	}

	if _, err := s.PutFuture(0, v0Items); err != nil {
		t.Fatalf("PutFuture(0): %v", err)
	}
	// Put a couple items on vshard 1 as well to verify vshard isolation.
	if _, err := s.PutFuture(1, []ColdItem{
		mkItem(nowMS+10_000, 64),
		mkItem(nowMS+3*3600_000, 64),
	}); err != nil {
		t.Fatalf("PutFuture(1): %v", err)
	}
	assertWheelIndexParity(t, s)

	// Flush active buffers so the L3 fast-forward block is sealed 0x12.
	if err := s.FlushUpTo(ctx, 0, nextID); err != nil {
		t.Fatalf("FlushUpTo(0): %v", err)
	}
	// Force-seal active dedicated wheel buffers so L3 fast-forward triggers.
	s.mu.Lock()
	for _, wb := range s.wheel {
		if wb.dedicated != nil {
			if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("flushDedicatedLocked: %v", err)
			}
		}
	}
	s.mu.Unlock()
	assertWheelIndexParity(t, s)

	// 2. Test L0 promotion with deferredSameBucket (deadlineMS = nowMS + 5200ms).
	//    l0DueItem (+5000ms) is promoted, l0DeferredItem (+5800ms) stays in same L0 bucket
	//    without looping.
	var promotedL0 []ItemKey
	pCount, _, err := s.AdvanceWheel(ctx, 0, nowMS+5_200, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, stormMode bool) error {
		for _, it := range batch {
			promotedL0 = append(promotedL0, it.ItemIDHash)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel(L0 deferred): %v", err)
	}
	if pCount != 1 || len(promotedL0) != 1 || promotedL0[0] != l0DueItem.ItemIDHash {
		t.Fatalf("expected only l0DueItem promoted, got count=%d ids=%v", pCount, promotedL0)
	}
	assertWheelIndexParity(t, s)

	// Next tick past +5800ms promotes l0DeferredItem and prunes the L0 bucket.
	promotedL0 = nil
	pCount, _, err = s.AdvanceWheel(ctx, 0, nowMS+6_000, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, stormMode bool) error {
		for _, it := range batch {
			promotedL0 = append(promotedL0, it.ItemIDHash)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel(L0 second tick): %v", err)
	}
	if pCount != 1 || len(promotedL0) != 1 || promotedL0[0] != l0DeferredItem.ItemIDHash {
		t.Fatalf("expected l0DeferredItem promoted, got count=%d ids=%v", pCount, promotedL0)
	}
	assertWheelIndexParity(t, s)

	// 3. Test L1 promotion with stormMode and budget cap (first 5 items, then rest).
	sawStorm := false
	totalStormPromoted := 0
	for {
		p, _, err := s.AdvanceWheel(ctx, 0, l1StormBase+60_000, CascadeBudget{MaxItems: 5}, nil, func(batch []ColdItem, stormMode bool) error {
			if stormMode {
				sawStorm = true
			}
			totalStormPromoted += len(batch)
			return nil
		})
		if err != nil {
			t.Fatalf("AdvanceWheel(L1 storm): %v", err)
		}
		assertWheelIndexParity(t, s)
		if p == 0 {
			break
		}
	}
	if !sawStorm {
		t.Fatalf("expected stormMode=true for heavy L1 bucket")
	}
	if totalStormPromoted != 12 {
		t.Fatalf("expected 12 storm items promoted, got %d", totalStormPromoted)
	}

	// 4. Test TrimDeadWheel across levels & budget cap (trims dead L2 hour1 items).
	trimStats, err := s.TrimDeadWheel(ctx, 0, l2Hour1/1000+3600, CascadeBudget{MaxItems: 2}, func(it *ColdItem) bool {
		return deadIDs[it.ItemIDHash]
	})
	if err != nil {
		t.Fatalf("TrimDeadWheel(budget=2): %v", err)
	}
	if trimStats.ItemsTrimmed != 2 {
		t.Fatalf("TrimDeadWheel(budget=2) trimmed %d, want 2", trimStats.ItemsTrimmed)
	}
	assertWheelIndexParity(t, s)

	trimStats, err = s.TrimDeadWheel(ctx, 0, l2Hour1/1000+3600, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
		return deadIDs[it.ItemIDHash]
	})
	if err != nil {
		t.Fatalf("TrimDeadWheel(rest): %v", err)
	}
	if trimStats.ItemsTrimmed != 2 {
		t.Fatalf("TrimDeadWheel(rest) trimmed %d, want 2", trimStats.ItemsTrimmed)
	}
	assertWheelIndexParity(t, s)

	// 5. Trigger L3 -> L2 fast-forward by advancing to within 15m of l3FastFwdBase day.
	ffBefore := s.Stats().FastForwards
	l3AdvanceMS := (bucketTimeSecFor(WheelLevelL3, l3FastFwdBase) - 60) * 1000
	if _, _, err := s.AdvanceWheel(ctx, 0, l3AdvanceMS, CascadeBudget{MaxItems: 64}, nil, func(batch []ColdItem, stormMode bool) error {
		return nil
	}); err != nil {
		t.Fatalf("AdvanceWheel(L3 fast-forward): %v", err)
	}
	if s.Stats().FastForwards <= ffBefore {
		t.Fatalf("expected L3->L2 fast-forward to occur (before=%d, after=%d)", ffBefore, s.Stats().FastForwards)
	}
	assertWheelIndexParity(t, s)

	// 6. Flush, DefragStepItems (reclaiming dead items in l3FarBase), and checkpoint.
	if err := s.FlushUpTo(ctx, 0, nextID); err != nil {
		t.Fatalf("FlushUpTo(0) before defrag: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, nextID); err != nil {
		t.Fatalf("FlushUpTo(1) before defrag: %v", err)
	}
	if _, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:            clk.NowMS(),
		MaxDeadLSN:       nextID,
		MaxScrubBlocks:   4,
		MinAgeRewriteLSN: nextID + 1,
		ScrubBarrierLSN:  nextID + 1,
	}, func(it *ColdItem) bool {
		return deadIDs[it.ItemIDHash]
	}); err != nil {
		t.Fatalf("DefragStepItems: %v", err)
	}
	assertWheelIndexParity(t, s)

	if err := s.WriteCheckpoint(ctx, 0, CheckpointData{CheckpointLSN: nextID}); err != nil {
		t.Fatalf("WriteCheckpoint(0): %v", err)
	}
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: nextID}); err != nil {
		t.Fatalf("WriteCheckpoint(1): %v", err)
	}
	assertWheelIndexParity(t, s)

	// 7. Close + reopen + Recover and verify wheelIndex matches recovered s.wheel.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2 := openStore()
	defer func() { _ = s2.Close() }()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	assertWheelIndexParity(t, s2)

	// Verify rebuildWheelIndexLocked preserves exact parity after clearing.
	s2.mu.Lock()
	s2.wheelIndex = nil
	s2.rebuildWheelIndexLocked()
	s2.mu.Unlock()
	assertWheelIndexParity(t, s2)

	// Drain remaining items via AdvanceWheel after recovery to confirm the
	// recovered index drives cascades & promotion cleanly to completion.
	farFutureMS := l3FarBase + 2*86400_000
	var finalPromoted int
	for iter := 0; iter < 100; iter++ {
		p, _, err := s2.AdvanceWheel(ctx, 0, farFutureMS, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
			return deadIDs[it.ItemIDHash]
		}, func(batch []ColdItem, stormMode bool) error {
			finalPromoted += len(batch)
			return nil
		})
		if err != nil {
			t.Fatalf("post-recovery AdvanceWheel: %v", err)
		}
		assertWheelIndexParity(t, s2)
		if p == 0 {
			break
		}
	}
	// Remaining live vshard-0 items: 16 (l3FastFwdBase) + 3 (l3FarBase live) = 19.
	if finalPromoted != 19 {
		t.Fatalf("post-recovery promoted=%d, want 19", finalPromoted)
	}
}

func TestTrimDeadWheelSameBucketSecLevelOrder(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(8812))
	fs.SetRequireAlignedIO(PageSize)
	baseTime := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC) // aligned to 86400s boundary
	clk := sim.NewSimClock(baseTime)

	s, err := Open(Options{
		FS:              fs,
		Clock:           clk,
		SyncIO:          true,
		MaxStagingBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Place one dead item in L0, L1, L2, and L3 all sharing the exact same bucketTimeSec
	// by seeding directly at aligned timestamps via putWheelItemLocked.
	alignedSec := baseTime.Unix() + 86400
	alignedMS := alignedSec * 1000
	s.mu.Lock()
	for lvl := uint8(0); lvl < 4; lvl++ {
		it := ColdItem{
			ItemIDHash:  ItemKeyFromUint64(uint64(lvl + 1)),
			PointerHash: PointerHashFromUint64(1),
			AtMS:        alignedMS,
			EnqueueLSN:  uint64(lvl + 1),
			Payload:     []byte("dead"),
		}
		if _, err := s.putWheelItemLocked(0, lvl, alignedSec, it, -1, nil, nil); err != nil {
			s.mu.Unlock()
			t.Fatalf("putWheelItemLocked(lvl=%d): %v", lvl, err)
		}
	}
	s.mu.Unlock()
	assertWheelIndexParity(t, s)

	var seenOrder []ItemKey
	st, err := s.TrimDeadWheel(ctx, 0, alignedSec, CascadeBudget{MaxItems: 10}, func(it *ColdItem) bool {
		seenOrder = append(seenOrder, it.ItemIDHash)
		return true
	})
	if err != nil {
		t.Fatalf("TrimDeadWheel: %v", err)
	}
	if st.ItemsTrimmed != 4 {
		t.Fatalf("ItemsTrimmed=%d, want 4", st.ItemsTrimmed)
	}
	for i := 0; i < 4; i++ {
		want := ItemKeyFromUint64(uint64(i + 1))
		if seenOrder[i] != want {
			t.Fatalf("trim order[%d]=%v, want %v (L0..L3 order)", i, seenOrder[i], want)
		}
	}
	assertWheelIndexParity(t, s)
}
