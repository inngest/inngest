package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func makeDeterministicULID(seed uint64) ulid.ULID {
	var id ulid.ULID
	// Stamp non-zero timestamp in first 6 bytes and deterministic entropy in last 10 bytes.
	ts := uint64(1_700_000_000_000) + (seed & 0xFFFF)
	id[0] = byte(ts >> 40)
	id[1] = byte(ts >> 32)
	id[2] = byte(ts >> 24)
	id[3] = byte(ts >> 16)
	id[4] = byte(ts >> 8)
	id[5] = byte(ts)
	h1 := xxhash.Sum64([]byte(fmt.Sprintf("k1:%d", seed)))
	h2 := xxhash.Sum64([]byte(fmt.Sprintf("k2:%d", seed)))
	binary.LittleEndian.PutUint64(id[6:14], h1)
	binary.LittleEndian.PutUint16(id[14:16], uint16(h2))
	return id
}

// verifyRunIndexInvariants exhaustively validates every sprig's hash chains,
// live/tomb/hot counts, hotSlots exactness, tombMeta, coldVer, and FIFO
// tombstone doubly-linked list invariants.
func verifyRunIndexInvariants(t *testing.T, idx *RunIndex) {
	t.Helper()
	spPtr := idx.sprigs.Load()
	if spPtr == nil {
		t.Fatalf("verifyRunIndexInvariants: sprigs nil")
	}
	sprigs := *spPtr
	var totalBytes int64
	for si := range sprigs {
		sp := &sprigs[si]
		sp.mu.RLock()

		if int(sp.slotCap.Load()) != len(sp.entries) {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: slotCap=%d != len(entries)=%d", si, sp.slotCap.Load(), len(sp.entries))
		}
		if int(sp.bumpSlot) > len(sp.entries) {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: bumpSlot=%d > len(entries)=%d", si, sp.bumpSlot, len(sp.entries))
		}
		totalBytes += int64(len(sp.region))

		// 1. Scan all slots for ground-truth counts and hot set.
		var (
			liveCnt uint32
			tombCnt uint32
		)
		wantHot := make(map[uint32]struct{})
		nonEmpty := make(map[uint32]bool)
		tombSet := make(map[uint32]bool)
		for slot := uint32(0); slot < sp.bumpSlot; slot++ {
			e := &sp.entries[slot]
			tier := e.TierState()
			if tier == TierEmpty {
				continue
			}
			nonEmpty[slot] = true
			if e.IsLive() {
				liveCnt++
			}
			if isHotTier(tier) {
				wantHot[slot] = struct{}{}
			}
			if tier == TierTombstone {
				tombCnt++
				tombSet[slot] = true
			}
			if tier != TierCold && e.HasColdVerOverride() {
				sp.mu.RUnlock()
				t.Fatalf("sprig %d slot %d: non-cold tier %d has ColdVerOverride bit set", si, slot, tier)
			}
		}

		if got := sp.liveCount.Load(); got != liveCnt {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: liveCount=%d != actual=%d", si, got, liveCnt)
		}
		if got := sp.tombCount.Load(); got != tombCnt {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: tombCount=%d != actual=%d", si, got, tombCnt)
		}
		if got := sp.hotCount.Load(); int(got) != len(wantHot) {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: hotCount=%d != actual=%d", si, got, len(wantHot))
		}
		if len(sp.hotSlots) != len(wantHot) {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: len(hotSlots)=%d != actual=%d", si, len(sp.hotSlots), len(wantHot))
		}
		for s := range wantHot {
			if _, ok := sp.hotSlots[s]; !ok {
				sp.mu.RUnlock()
				t.Fatalf("sprig %d: hot slot %d missing from hotSlots", si, s)
			}
		}

		// 2. Verify every non-empty slot is reachable in its hash bucket chain.
		seenInHash := make(map[uint32]bool, len(nonEmpty))
		for b := uint32(0); b < sp.numBuckets; b++ {
			cur := sp.buckets[b]
			hops := 0
			for cur != 0 {
				hops++
				if hops > len(sp.entries)+1 {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d bucket %d: hash chain cycle", si, b)
				}
				slot := cur - 1
				if int(slot) >= len(sp.entries) {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d bucket %d: out-of-bounds slot %d (cap=%d)", si, b, slot, len(sp.entries))
				}
				e := &sp.entries[slot]
				if e.TierState() == TierEmpty {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d bucket %d: TierEmpty slot %d in hash chain", si, b, slot)
				}
				wantB := bucketIndex(xxhash.Sum64(e.RunID[:]), sp.numBuckets)
				if wantB != b {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d slot %d: in bucket %d, want %d", si, slot, b, wantB)
				}
				if seenInHash[slot] {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d slot %d: duplicate in hash chain", si, slot)
				}
				seenInHash[slot] = true
				next := e.NextSlot()
				if next == NilSlot {
					break
				}
				cur = next + 1
			}
		}
		if len(seenInHash) != len(nonEmpty) {
			sp.mu.RUnlock()
			t.Fatalf("sprig %d: hash chains contain %d entries, want %d", si, len(seenInHash), len(nonEmpty))
		}

		// 3. Verify doubly-linked FIFO tombstone list matches tombSet.
		seenTombs := make(map[uint32]bool, len(tombSet))
		if sp.tombHead == NilSlot {
			if sp.tombTail != NilSlot || len(tombSet) != 0 {
				sp.mu.RUnlock()
				t.Fatalf("sprig %d: tombHead=NilSlot but tombTail=%d tombSet=%d", si, sp.tombTail, len(tombSet))
			}
		} else {
			cur := sp.tombHead
			prev := NilSlot
			for cur != NilSlot {
				if int(cur) >= len(sp.entries) {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d: tomb list out-of-bounds slot %d", si, cur)
				}
				if seenTombs[cur] {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d: tomb list cycle at slot %d", si, cur)
				}
				seenTombs[cur] = true
				e := &sp.entries[cur]
				if e.TierState() != TierTombstone {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d: tomb list slot %d has non-tombstone tier %d", si, cur, e.TierState())
				}
				wantPrevEnc := uint32(0)
				if prev != NilSlot {
					wantPrevEnc = prev + 1
				}
				if e.tombPrev() != wantPrevEnc {
					sp.mu.RUnlock()
					t.Fatalf("sprig %d: tomb slot %d prevEnc=%d, want %d", si, cur, e.tombPrev(), wantPrevEnc)
				}
				prev = cur
				nextEnc := e.tombNext()
				if nextEnc == 0 {
					if cur != sp.tombTail {
						sp.mu.RUnlock()
						t.Fatalf("sprig %d: tomb list ended at %d, tombTail=%d", si, cur, sp.tombTail)
					}
					break
				}
				cur = nextEnc - 1
			}
			if len(seenTombs) != len(tombSet) {
				sp.mu.RUnlock()
				t.Fatalf("sprig %d: tomb list has %d entries, want %d", si, len(seenTombs), len(tombSet))
			}
		}

		// 4. Verify tombMeta and coldVer only reference valid slots of the right tier.
		for s := range sp.tombMeta {
			if !tombSet[s] {
				sp.mu.RUnlock()
				t.Fatalf("sprig %d: tombMeta has non-tombstone slot %d", si, s)
			}
		}
		for s := range sp.coldVer {
			if int(s) >= len(sp.entries) || sp.entries[s].TierState() != TierCold || !sp.entries[s].HasColdVerOverride() {
				sp.mu.RUnlock()
				t.Fatalf("sprig %d: coldVer has invalid/non-cold slot %d", si, s)
			}
		}

		sp.mu.RUnlock()
	}

	if got := idx.allocatedBytes.Load(); got != totalBytes {
		t.Fatalf("RunIndex allocatedBytes=%d != sum(sprig.region)=%d", got, totalBytes)
	}
}

func TestRunIndexBudgetAtomicsAndWatermarks(t *testing.T) {
	// Nil receiver safety.
	var nilB *RunIndexBudget
	if nilB.LimitBytes() != 0 || nilB.UsedBytes() != 0 || nilB.FillRatio() != 0 || nilB.SoftPressure() || nilB.SoftRejects() != 0 {
		t.Fatalf("nil RunIndexBudget returned non-zero state")
	}
	if !nilB.Reserve(1024) {
		t.Fatalf("nil RunIndexBudget.Reserve should return true")
	}
	nilB.Release(1024)
	nilB.RecordSoftReject()

	// Unlimited budget (<= 0).
	unlim := NewRunIndexBudget(0)
	if unlim.LimitBytes() != 0 || unlim.FillRatio() != 0 || unlim.SoftPressure() {
		t.Fatalf("unlimited budget unexpected state")
	}
	if !unlim.Reserve(1 << 30) {
		t.Fatalf("unlimited budget refused reserve")
	}
	if unlim.UsedBytes() != 1<<30 || unlim.SoftPressure() || unlim.FillRatio() != 0 {
		t.Fatalf("unlimited budget after reserve unexpected state")
	}
	unlim.Release(2 << 30)
	if unlim.UsedBytes() != 0 {
		t.Fatalf("Release should clamp at 0, got %d", unlim.UsedBytes())
	}

	// Bounded budget: exact 85% watermark boundary.
	b := NewRunIndexBudget(1000)
	if !b.Reserve(849) {
		t.Fatalf("Reserve(849) failed")
	}
	if b.SoftPressure() {
		t.Fatalf("SoftPressure should be false at 849/1000")
	}
	if !b.Reserve(1) {
		t.Fatalf("Reserve(1) failed")
	}
	if !b.SoftPressure() {
		t.Fatalf("SoftPressure should be true at 850/1000")
	}
	if b.Reserve(151) {
		t.Fatalf("Reserve(151) should fail when used=850 limit=1000")
	}
	if !b.Reserve(150) {
		t.Fatalf("Reserve(150) should succeed at exact 1000/1000")
	}
	if b.UsedBytes() != 1000 {
		t.Fatalf("UsedBytes = %d, want 1000", b.UsedBytes())
	}
	b.RecordSoftReject()
	b.RecordSoftReject()
	if b.SoftRejects() != 2 {
		t.Fatalf("SoftRejects = %d, want 2", b.SoftRejects())
	}

	// Concurrent CAS Reserve/Release stress.
	cb := NewRunIndexBudget(100)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				if cb.Reserve(10) {
					if used := cb.UsedBytes(); used > 100 {
						t.Errorf("concurrent Reserve exceeded limit: %d > 100", used)
					}
					cb.Release(10)
				}
			}
		}()
	}
	wg.Wait()
	if cb.UsedBytes() != 0 {
		t.Fatalf("concurrent Reserve/Release leaked bytes: %d", cb.UsedBytes())
	}
}

func TestGrowablePerSprig64xConcurrentRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(4201)
	walFS, coldFS := newTieredSimFS(rng)
	budget := NewRunIndexBudget(64 << 20)

	// Start tiny: 16 initial runs across 4 sprigs = 4 slots/sprig.
	// Growing to >= 256 slots/sprig is >= 64x per-sprig doubling!
	estInit, err := EstimateInitialRunIndexBytes(0, 16, 4)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(32<<20),
		WithRunIndexBudget(budget),
		WithInitialMaxRuns(16),
		WithNumSprigs(4),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithFlushAge(2*time.Second),
		WithTombstoneTTL(5*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if got := eng.IndexStats().AllocatedBytes; got != estInit {
		t.Fatalf("initial AllocatedBytes = %d, want EstimateInitialRunIndexBytes = %d", got, estInit)
	}
	if got := budget.UsedBytes(); got != estInit {
		t.Fatalf("initial budget.UsedBytes = %d, want %d", got, estInit)
	}
	initSprigCap := eng.IndexStats().MaxSprigCapacity
	if initSprigCap != 4 {
		t.Fatalf("initial MaxSprigCapacity = %d, want 4", initSprigCap)
	}

	// Track ground-truth live runs safely across concurrent workers.
	const numWorkers = 8
	const runsPerWorker = 220 // 1,760 total runs across 4 sprigs (~440/sprig -> 512 slots/sprig = 128x!)
	type runRecord struct {
		id      ulid.ULID
		stepVal string
		deleted bool
	}
	records := make([]runRecord, numWorkers*runsPerWorker)
	for i := range records {
		records[i] = runRecord{
			id:      makeDeterministicULID(uint64(i + 1)),
			stepVal: fmt.Sprintf(`{"w":%d}`, i),
		}
	}

	var stopMaint atomic.Bool
	var maintWG sync.WaitGroup
	maintWG.Add(3)
	// Concurrent Lookup / LoadSections reader goroutine.
	go func() {
		defer maintWG.Done()
		for i := 0; !stopMaint.Load(); i++ {
			id := records[i%len(records)].id
			_, _ = eng.IndexLookup(id)
			_, _ = eng.LoadSections(ctx, id, record.SectionMeta|record.SectionItems)
		}
	}()
	// Concurrent FlushAgedRuns + DefragStep goroutine.
	go func() {
		defer maintWG.Done()
		for !stopMaint.Load() {
			clk.Advance(100 * time.Millisecond)
			_, _ = eng.FlushAgedRuns()
			_, _ = eng.DefragStep()
		}
	}()
	// Concurrent FlushDirtyForSnapshot goroutine.
	go func() {
		defer maintWG.Done()
		for !stopMaint.Load() {
			if lsn := eng.WALStats().DurableLSN; lsn > 0 {
				_ = eng.FlushDirtyForSnapshot(ctx, lsn, 0)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	var workerWG sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		w := w
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			base := w * runsPerWorker
			for j := 0; j < runsPerWorker; j++ {
				rec := &records[base+j]
				if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(rec.id, fmt.Sprintf("k-%d-%d", w, j))); err != nil {
					t.Errorf("CreateRecord(%d,%d): %v", w, j, err)
					return
				}
				if _, err := engAppendItem(ctx, eng, rec.id, "s1", []byte(rec.stepVal), 16); err != nil {
					t.Errorf("AppendItem(%d,%d): %v", w, j, err)
					return
				}
				// Delete ~15% of runs to exercise tombstones, TombMeta, and FIFO links across doublings.
				if j%7 == 0 {
					if err := engDelete(ctx, eng, rec.id); err != nil {
						t.Errorf("DeleteRecord(%d,%d): %v", w, j, err)
						return
					}
					rec.deleted = true
				}
			}
		}()
	}
	workerWG.Wait()
	stopMaint.Store(true)
	maintWG.Wait()

	// Verify 64x+ per-sprig growth happened!
	st := eng.IndexStats()
	if st.MaxSprigCapacity < initSprigCap*64 {
		t.Fatalf("MaxSprigCapacity = %d, want >= %d (64x initial %d)", st.MaxSprigCapacity, initSprigCap*64, initSprigCap)
	}
	if budget.UsedBytes() != st.AllocatedBytes {
		t.Fatalf("budget.UsedBytes=%d != IndexStats.AllocatedBytes=%d", budget.UsedBytes(), st.AllocatedBytes)
	}

	// Verify every surviving live run is intact and every deleted run is gone.
	wantLive := int64(0)
	for i := range records {
		rec := &records[i]
		items, err := engLoadItems(ctx, eng, rec.id)
		if rec.deleted {
			if len(items) != 0 {
				t.Fatalf("deleted run %d still returned items: %v", i, items)
			}
			continue
		}
		wantLive++
		if err != nil {
			t.Fatalf("LoadItems live run %d: %v", i, err)
		}
		if string(items["s1"]) != rec.stepVal {
			t.Fatalf("live run %d step s1 = %q, want %q", i, string(items["s1"]), rec.stepVal)
		}
	}
	if st.LiveRuns != wantLive {
		t.Fatalf("IndexStats.LiveRuns = %d, want %d", st.LiveRuns, wantLive)
	}

	verifyRunIndexInvariants(t, eng.index)

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := budget.UsedBytes(); got != 0 {
		t.Fatalf("budget.UsedBytes after Close = %d, want 0", got)
	}
}

func TestRunIndexSharedBudgetSoftWatermarkAndHardCap(t *testing.T) {
	ctx := context.Background()

	t.Run("SoftWatermark85PctShedsNewCreatesAndResumesAfterDrain", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		// 4 engines, each with 4 sprigs, initialRuns=16 (4 slots/sprig = 4096 B/sprig = 16 KiB/engine).
		// 4 engines initial = 64 KiB.
		// When a sprig doubles past 128 slots -> 8 KiB/sprig (+4 KiB), 256 slots -> 12 KiB/sprig (+4 KiB),
		// 512 slots -> 20 KiB/sprig (+8 KiB).
		// Choose budget = 96 KiB so:
		//   initial = 64 KiB (66.7% < 85%)
		//   85% soft watermark = 81.6 KiB (83,558 B)
		//   After 5 page-doublings (+20 KiB total -> 84 KiB = 87.5%), SoftPressure() == true while still < 100%!
		const budgetLimit = 96 << 10
		budget := NewRunIndexBudget(budgetLimit)

		engines := make([]*Engine, 4)
		for i := range engines {
			rng := sim.NewRand(uint64(5000 + i))
			walFS, coldFS := newTieredSimFS(rng)
			eng, err := New(
				WithClock(clk),
				WithArenaBytes(8<<20),
				WithRunIndexBudget(budget),
				WithInitialMaxRuns(16),
				WithNumSprigs(4),
				WithWALStore(walFS),
				WithColdStore(coldFS),
				WithTombstoneTTL(10*time.Second),
				WithKeyTTL(testDefaultKeyTTL),
			)
			if err != nil {
				t.Fatalf("New engine %d: %v", i, err)
			}
			engines[i] = eng
			if eng.RunIndexBudget() != budget {
				t.Fatalf("engine %d RunIndexBudget() mismatch", i)
			}
		}
		defer func() {
			for _, eng := range engines {
				_ = eng.Close()
			}
		}()

		if budget.SoftPressure() {
			t.Fatalf("unexpected SoftPressure at init: used=%d limit=%d", budget.UsedBytes(), budget.LimitBytes())
		}

		// Grow across the 4 engines until SoftPressure() trips (>= 85%).
		created := make([][]ulid.ULID, 4)
		var seq uint64
		for !budget.SoftPressure() && seq < 10_000 {
			eIdx := int(seq % 4)
			seq++
			id := makeDeterministicULID(seq)
			_, err := engines[eIdx].CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("k-%d", seq)))
			if err != nil {
				if errors.Is(err, ErrIndexBudgetSoftLimit) {
					break
				}
				t.Fatalf("CreateRecord before soft limit: %v", err)
			}
			created[eIdx] = append(created[eIdx], id)
		}
		if !budget.SoftPressure() {
			t.Fatalf("expected SoftPressure() == true after growth (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
		}

		// 1. Under soft pressure, client CreateRecord may still use already-allocated
		// free slots (zero new budget bytes), and MUST reject with ErrIndexBudgetSoftLimit
		// once a target sprig is full and would need to grow.
		usedAtSoftTrip := budget.UsedBytes()
		beforeRejects := budget.SoftRejects()
		for i, eng := range engines {
			rejected := false
			for attempt := 0; attempt < 10_000; attempt++ {
				seq++
				newID := makeDeterministicULID(seq)
				_, err := eng.CreateRecord(ctx, testSimpleCreateReq(newID, fmt.Sprintf("reject-%d", seq)))
				if err != nil {
					if !errors.Is(err, ErrIndexBudgetSoftLimit) {
						t.Fatalf("engine %d CreateRecord under soft pressure = %v, want ErrIndexBudgetSoftLimit", i, err)
					}
					rejected = true
					break
				}
				created[i] = append(created[i], newID)
			}
			if !rejected {
				t.Fatalf("engine %d never hit ErrIndexBudgetSoftLimit when filling sprigs under soft pressure", i)
			}
		}
		if gotUsed := budget.UsedBytes(); gotUsed != usedAtSoftTrip {
			t.Fatalf("budget.UsedBytes grew under soft pressure: before=%d after=%d", usedAtSoftTrip, gotUsed)
		}
		if got := budget.SoftRejects(); got != beforeRejects+4 {
			t.Fatalf("SoftRejects = %d, want %d", got, beforeRejects+4)
		}

		// 2. Idempotent CreateRecord for an EXISTING live run must return ErrAlreadyExists (NOT ErrIndexBudgetSoftLimit).
		existingID := created[0][0]
		if _, err := engines[0].CreateRecord(ctx, testSimpleCreateReq(existingID, "dup")); !errors.Is(err, statestore.ErrAlreadyExists) {
			t.Fatalf("CreateRecord on existing live run under soft pressure = %v, want ErrAlreadyExists", err)
		}

		// 3. In-flight mutations on existing runs MUST succeed under soft pressure!
		if _, err := engAppendItem(ctx, engines[0], existingID, "step-1", []byte(`{"ok":true}`), 32); err != nil {
			t.Fatalf("AppendItem under soft pressure: %v", err)
		}
		if err := engines[0].UpdateRecordMeta(ctx, existingID, testMetaPatch(7, clk.Now(), true, false)); err != nil {
			t.Fatalf("UpdateRecordMeta under soft pressure: %v", err)
		}
		if err := engines[0].IncrementMetaSize(ctx, existingID, 64); err != nil {
			t.Fatalf("IncrementMetaSize under soft pressure: %v", err)
		}
		if err := engines[0].SetPending(ctx, existingID, []string{"p1"}); err != nil {
			t.Fatalf("SetPending under soft pressure: %v", err)
		}
		if err := engPutSubRecord(ctx, engines[0], existingID, record.SubRecord{
			Label:   "defer",
			Key:     "d1",
			Status:  testSubStatusPending,
			Payload: []byte(`{}`),
		}); err != nil {
			t.Fatalf("PutSubRecord under soft pressure: %v", err)
		}

		// 4. Migrate (ReplaceIfExists=true) MUST succeed under soft pressure!
		migReq := testSimpleCreateReq(existingID, "mig-key")
		migReq.ReplaceIfExists = true
		if _, err := engines[0].CreateRecord(ctx, migReq); err != nil {
			t.Fatalf("Migrate under soft pressure: %v", err)
		}

		// 5. ApplyReplicated (replication path) MUST succeed under soft pressure!
		seq++
		repID := makeDeterministicULID(seq)
		repRec, err := makeReplicatedCreateWALRecord(engines[1], repID, engines[1].WALStats().DurableLSN+1)
		if err != nil {
			t.Fatalf("makeReplicatedCreateWALRecord: %v", err)
		}
		if err := engines[1].ApplyReplicated([]wal.Record{repRec}); err != nil {
			t.Fatalf("ApplyReplicated under soft pressure: %v", err)
		}
		if _, found := engines[1].IndexLookup(repID); !found {
			t.Fatalf("replicated run %s not found after ApplyReplicated under soft pressure", repID)
		}

		// 6. Delete runs across all 4 engines, expire tombstones, reclaim, and shrink idle sprigs back below 85%.
		for i, eng := range engines {
			for _, id := range created[i] {
				if err := engDelete(ctx, eng, id); err != nil {
					t.Fatalf("DeleteRecord(%d): %v", i, err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones(%d): %v", i, err)
			}
		}
		// Advance clock past tombstone TTL and reclaim expired tombstones on each sprig.
		clk.Advance(20 * time.Second)
		for _, eng := range engines {
			spPtr := eng.index.sprigs.Load()
			sprigs := *spPtr
			nowSec := eng.nowSec()
			for si := range sprigs {
				sp := &sprigs[si]
				sp.mu.Lock()
				sp.reclaimExpiredLocked(nowSec, eng.index.tombstoneTTLSec, len(sp.entries), true)
				sp.mu.Unlock()
			}
		}

		// Shrink repeatedly until back at initialCap (each call halves once).
		totalFreed := int64(0)
		for round := 0; round < 10; round++ {
			roundFreed := int64(0)
			for _, eng := range engines {
				_, f := eng.ShrinkIdleSprigs()
				roundFreed += f
			}
			totalFreed += roundFreed
			if roundFreed == 0 {
				break
			}
		}
		if totalFreed <= 0 {
			t.Fatalf("expected ShrinkIdleSprigs to release bytes, freed=%d", totalFreed)
		}
		if budget.SoftPressure() {
			t.Fatalf("expected SoftPressure() == false after shrink (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
		}

		// 7. Client CreateRecord MUST resume succeeding!
		seq++
		resumedID := makeDeterministicULID(seq)
		if _, err := engines[0].CreateRecord(ctx, testSimpleCreateReq(resumedID, "resumed")); err != nil {
			t.Fatalf("CreateRecord after shrinking below soft watermark: %v", err)
		}

		for _, eng := range engines {
			verifyRunIndexInvariants(t, eng.index)
			if err := eng.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}
		if budget.UsedBytes() != 0 {
			t.Fatalf("budget.UsedBytes after closing all 4 engines = %d, want 0", budget.UsedBytes())
		}
	})

	t.Run("HardCap100PctRefusesGrowthEvictsTombsThenErrIndexFull", func(t *testing.T) {
		// Single sprig starting at 128 slots:
		//   128 slots -> 128*32 + 160*4 = 4736 -> rounded to 8192 B (8 KiB).
		//   256 slots -> 256*32 + 320*4 = 9472 -> rounded to 12288 B (12 KiB).
		// Set budget = 8192 B (exact initial footprint -> 100% hard cap, zero growth room!).
		est, err := EstimateInitialRunIndexBytes(0, 128, 1)
		if err != nil {
			t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
		}
		if est != 8192 {
			t.Fatalf("EstimateInitialRunIndexBytes(0, 128, 1) = %d, want 8192", est)
		}
		budget := NewRunIndexBudget(est)
		idx, err := NewRunIndexWithConfig(RunIndexConfig{
			MaxRuns:         0,
			InitialRuns:     128,
			NumSprigs:       1,
			TombstoneTTLSec: 300,
			Budget:          budget,
		})
		if err != nil {
			t.Fatalf("NewRunIndexWithConfig: %v", err)
		}
		defer func() { _ = idx.Close() }()

		// Fill all 128 slots with live runs.
		ids := make([]ulid.ULID, 128)
		for i := range ids {
			ids[i] = makeDeterministicULID(uint64(9000 + i))
			sp, bi, ok := idx.tryLockSprig(ids[i])
			if !ok {
				t.Fatalf("tryLockSprig failed")
			}
			slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
			if err != nil {
				sp.mu.Unlock()
				t.Fatalf("allocSlotLockedWithOverdraft(%d): %v", i, err)
			}
			sp.insertNewLocked(bi, slot, makeRunIndexEntry(ids[i], uint64(i+1), 1, TierHot, false))
			sp.liveCount.Add(1)
			sp.mu.Unlock()
		}

		// Delete 4 runs (creating 4 unexpired within-TTL tombstones).
		for i := 0; i < 4; i++ {
			if _, _, ok := idx.Delete(ids[i], 1010); !ok {
				t.Fatalf("Delete(%d) failed", i)
			}
		}

		// Attempt to allocate 4 more runs while within TTL (nowSec=1020):
		// growLocked MUST be denied by 100% hard budget cap, so it MUST fall back to
		// early unexpired-tombstone eviction!
		for i := 0; i < 4; i++ {
			nid := makeDeterministicULID(uint64(9900 + i))
			sp, bi, _ := idx.tryLockSprig(nid)
			slot, _, _, err := sp.allocSlotLockedWithOverdraft(1020, idx.tombstoneTTLSec, false)
			if err != nil {
				sp.mu.Unlock()
				t.Fatalf("expected early tombstone eviction for insert %d, got err: %v", i, err)
			}
			sp.insertNewLocked(bi, slot, makeRunIndexEntry(nid, uint64(i+1), 1, TierHot, false))
			sp.liveCount.Add(1)
			sp.mu.Unlock()
		}
		st := idx.Stats()
		if st.EarlyTombEvictions == 0 {
			t.Fatalf("expected EarlyTombEvictions > 0 when hard cap prevents growth")
		}
		if budget.UsedBytes() > budget.LimitBytes() {
			t.Fatalf("budget exceeded hard cap: used=%d limit=%d", budget.UsedBytes(), budget.LimitBytes())
		}
		if st.Capacity != 128 {
			t.Fatalf("Capacity grew to %d despite 100%% hard cap", st.Capacity)
		}

		// Now all 128 slots are live -> next alloc MUST return ErrIndexFull!
		extraID := makeDeterministicULID(99999)
		sp, _, _ := idx.tryLockSprig(extraID)
		_, _, _, err = sp.allocSlotLockedWithOverdraft(1020, idx.tombstoneTTLSec, false)
		sp.mu.Unlock()
		if !errors.Is(err, ErrIndexFull) {
			t.Fatalf("expected ErrIndexFull at 100%% live capacity, got %v", err)
		}

		verifyRunIndexInvariants(t, idx)
		if err := idx.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if budget.UsedBytes() != 0 {
			t.Fatalf("budget.UsedBytes after Close = %d, want 0", budget.UsedBytes())
		}
	})
}

func makeReplicatedCreateWALRecord(eng *Engine, id ulid.ULID, lsn uint64) (wal.Record, error) {
	nowMS := eng.clock.Now().UTC().UnixMilli()
	req := testSimpleCreateReq(id, fmt.Sprintf("rep-%s", id))
	metaAux, err := encodeMetaAux(req.Meta.Body, metaAuxKeys{
		LocalKeys:       req.Keys.LocalKeys,
		GlobalKey:       req.Keys.GlobalKey,
		IdemExpiresAtMS: nowMS + testDefaultKeyTTL.Milliseconds(),
	})
	if err != nil {
		return wal.Record{}, err
	}
	evBytes, err := encodeEvents(req.Events)
	if err != nil {
		return wal.Record{}, err
	}
	hdr := hotRunHeader{
		RunID:      id,
		AuxVersion: req.Meta.AuxVersion,
		EventSize:  uint32(len(req.Events[0])),
	}
	payload, err := encodeWALCreateRun(nowMS, id, &hdr, metaAux, evBytes, nil, nil, 1)
	if err != nil {
		return wal.Record{}, err
	}
	term := eng.Term()
	_, _, _, prevHash := eng.WALState()
	return wal.Record{
		LSN:        lsn,
		Term:       term,
		ShardID:    eng.shardID,
		Type:       wal.RecRunOp,
		PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, wal.RecRunOp, payload),
		Payload:    payload,
	}, nil
}

func TestShrinkIdleSprigsCompactionAndHysteresis(t *testing.T) {
	budget := NewRunIndexBudget(64 << 20)
	// Single sprig starting at 32 slots -> grow to 512 slots (16x, 20 KiB).
	idx, err := NewRunIndexWithConfig(RunIndexConfig{
		MaxRuns:         0,
		InitialRuns:     32,
		NumSprigs:       1,
		TombstoneTTLSec: 60,
		Budget:          budget,
	})
	if err != nil {
		t.Fatalf("NewRunIndexWithConfig: %v", err)
	}
	defer func() { _ = idx.Close() }()

	// Insert 400 runs so sprig grows 32 -> 64 -> 128 -> 256 -> 512 (20 KiB).
	const total = 400
	ids := make([]ulid.ULID, total)
	for i := 0; i < total; i++ {
		ids[i] = makeDeterministicULID(uint64(20_000 + i))
		sp, bi, _ := idx.tryLockSprig(ids[i])
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlotLockedWithOverdraft(%d): %v", i, err)
		}
		tier := TierHot
		loc := uint64(i + 1)
		gen := uint32(1)
		if i%3 == 0 {
			tier = TierCold
			loc = uint64(0xCAFE0000 + i)
			gen = 5
		} else if i%3 == 1 {
			tier = TierColdWithHotDelta
			loc = uint64(0xBEEF0000 + i)
			gen = 3
		}
		ent := sp.insertNewLocked(bi, slot, makeRunIndexEntry(ids[i], loc, gen, tier, i%5 == 0))
		if tier == TierCold && i%6 == 0 {
			// Populate sparse coldVer override (ver != gen) to verify remapping!
			sp.setColdVerOverrideLocked(slot, ent, 17)
		}
		sp.liveCount.Add(1)
		sp.mu.Unlock()
	}

	stPeak := idx.Stats()
	if stPeak.MaxSprigCapacity != 512 {
		t.Fatalf("peak MaxSprigCapacity = %d, want 512", stPeak.MaxSprigCapacity)
	}
	peakBytes := stPeak.AllocatedBytes
	if budget.UsedBytes() != peakBytes {
		t.Fatalf("budget.UsedBytes=%d != peakBytes=%d", budget.UsedBytes(), peakBytes)
	}

	// Delete 245 runs (leaving 155 live = ~30.3% of 512 >= 25% hysteresis threshold).
	for i := 0; i < 245; i++ {
		if _, _, ok := idx.Delete(ids[i], 1000); !ok {
			t.Fatalf("Delete(%d) failed", i)
		}
	}
	// Reclaim all 245 expired tombstones at nowSec=1100.
	sp := &(*idx.sprigs.Load())[0]
	sp.mu.Lock()
	reclaimed := sp.reclaimExpiredLocked(1100, idx.tombstoneTTLSec, 512, true)
	sp.mu.Unlock()
	if reclaimed != 245 {
		t.Fatalf("reclaimed = %d, want 245", reclaimed)
	}

	// Hysteresis check: at 155/512 (~30.3% >= 25%), ShrinkIdleSprigs MUST NOT shrink!
	if shrunk, freed := idx.ShrinkIdleSprigs(); shrunk != 0 || freed != 0 {
		t.Fatalf("hysteresis violated at 30%% fill: shrunk=%d freed=%d, want (0, 0)", shrunk, freed)
	}

	// Now delete 60 more runs at t=1100 and reclaim them at t=1200 -> 95 live,
	// then delete 10 more at t=1200 (unexpired tombstones with custom tombMeta!).
	for i := 245; i < 305; i++ {
		if _, _, ok := idx.Delete(ids[i], 1100); !ok {
			t.Fatalf("Delete(%d) failed", i)
		}
	}
	sp.mu.Lock()
	sp.reclaimExpiredLocked(1200, idx.tombstoneTTLSec, 512, true)
	sp.mu.Unlock()

	// Create 10 unexpired tombstones (ids[305..314]) with distinct tombMeta fields
	// so total active = 85 live + 10 tombstones = 95 < 128 (25% of 512).
	for i := 305; i < 315; i++ {
		sp, bi, _ := idx.tryLockSprig(ids[i])
		slot, _, found := sp.findLocked(bi, ids[i])
		if !found {
			sp.mu.Unlock()
			t.Fatalf("ids[%d] missing", i)
		}
		sp.markTombstoneWithGenLocked(slot, uint32(1200+i-305), uint32(10+i))
		sp.setTombMetaLocked(slot, tombSlotMeta{
			LastTouchSec:      uint32(1200 + i - 305),
			ColdBlockVer:      uint32(100 + i),
			DeleteLSN:         uint64(5000 + i),
			FirstUnflushedLSN: uint64(4000 + i),
		})
		sp.mu.Unlock()
	}

	// First shrink: 512 -> 256 (active = 95 < 128).
	shrunk, freed := idx.ShrinkIdleSprigs()
	if shrunk != 1 || freed <= 0 {
		t.Fatalf("first ShrinkIdleSprigs = (%d, %d), want (1, >0)", shrunk, freed)
	}
	stAfter1 := idx.Stats()
	if stAfter1.MaxSprigCapacity != 256 {
		t.Fatalf("after shrink 1: MaxSprigCapacity = %d, want 256", stAfter1.MaxSprigCapacity)
	}
	if stAfter1.AllocatedBytes != peakBytes-freed {
		t.Fatalf("after shrink 1: AllocatedBytes = %d, want %d", stAfter1.AllocatedBytes, peakBytes-freed)
	}
	if budget.UsedBytes() != stAfter1.AllocatedBytes {
		t.Fatalf("after shrink 1: budget.UsedBytes = %d, want %d", budget.UsedBytes(), stAfter1.AllocatedBytes)
	}

	// At 95/256 (~37% >= 25%), a second shrink must NOT happen!
	if s2, f2 := idx.ShrinkIdleSprigs(); s2 != 0 || f2 != 0 {
		t.Fatalf("second ShrinkIdleSprigs at 37%% fill = (%d, %d), want (0, 0)", s2, f2)
	}

	// Verify ALL 85 surviving live runs (ids[315..399]) and ALL 10 tombstones (ids[305..314])
	// including exact Loc, Generation, HasInbox, coldVer override, and tombMeta!
	for i := 315; i < total; i++ {
		sp, bi, _ := idx.tryRLockSprig(ids[i])
		slot, ent, found := sp.findLocked(bi, ids[i])
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			t.Fatalf("surviving live run %d lost after shrink", i)
		}
		wantTier := TierHot
		wantLoc := uint64(i + 1)
		wantGen := uint32(1)
		if i%3 == 0 {
			wantTier = TierCold
			wantLoc = uint64(0xCAFE0000 + i)
			wantGen = 5
		} else if i%3 == 1 {
			wantTier = TierColdWithHotDelta
			wantLoc = uint64(0xBEEF0000 + i)
			wantGen = 3
		}
		if ent.TierState() != wantTier || ent.Loc != wantLoc || ent.Generation != wantGen || ent.HasInbox() != (i%5 == 0) {
			sp.mu.RUnlock()
			t.Fatalf("surviving live run %d corrupted: got=(tier=%d loc=%x gen=%d inbox=%v) want=(tier=%d loc=%x gen=%d inbox=%v)",
				i, ent.TierState(), ent.Loc, ent.Generation, ent.HasInbox(), wantTier, wantLoc, wantGen, i%5 == 0)
		}
		if wantTier == TierCold && i%6 == 0 {
			if cv := sp.coldVerOverrideLocked(slot, ent); cv != 17 {
				sp.mu.RUnlock()
				t.Fatalf("surviving cold run %d coldVer override = %d, want 17", i, cv)
			}
		}
		sp.mu.RUnlock()
	}
	for i := 305; i < 315; i++ {
		sp, bi, _ := idx.tryRLockSprig(ids[i])
		slot, ent, found := sp.findLocked(bi, ids[i])
		if !found || ent.TierState() != TierTombstone {
			sp.mu.RUnlock()
			t.Fatalf("surviving tombstone %d lost after shrink", i)
		}
		tm := sp.tombMetaLocked(slot)
		if tm.DeleteLSN != uint64(5000+i) || tm.ColdBlockVer != uint32(100+i) || tm.FirstUnflushedLSN != uint64(4000+i) {
			sp.mu.RUnlock()
			t.Fatalf("surviving tombstone %d tombMeta corrupted: %+v", i, tm)
		}
		sp.mu.RUnlock()
	}
	verifyRunIndexInvariants(t, idx)

	// Delete remaining live runs, expire & reclaim everything, then shrink all the way down to initialCap=32.
	for i := 315; i < total; i++ {
		_, _, _ = idx.Delete(ids[i], 1250)
	}
	sp.mu.Lock()
	sp.reclaimExpiredLocked(2000, idx.tombstoneTTLSec, 512, true)
	sp.mu.Unlock()

	for round := 0; round < 10; round++ {
		s, _ := idx.ShrinkIdleSprigs()
		if s == 0 {
			break
		}
	}
	stFloor := idx.Stats()
	if stFloor.MaxSprigCapacity != 32 {
		t.Fatalf("shrunk floor MaxSprigCapacity = %d, want initialCap 32", stFloor.MaxSprigCapacity)
	}
	verifyRunIndexInvariants(t, idx)
}

// checkpointLSNFullScanOracle computes the exact brute-force full-scan
// equivalent of checkpointLSNUnlocked for equivalence testing.
func checkpointLSNFullScanOracle(e *Engine) uint64 {
	if !e.hasWAL() {
		return 0
	}
	snapshotLSN := e.shardDurableLSN()
	if applied := e.AppliedLSN(); applied < snapshotLSN {
		snapshotLSN = applied
	}
	if e.isCommitTracking() {
		if committed := e.CommittedLSN(); committed < snapshotLSN {
			snapshotLSN = committed
		}
	}
	minLSN := snapshotLSN + 1
	spPtr := e.index.sprigs.Load()
	if spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sp := &sprigs[i]
			sp.mu.RLock()
			limit := int(sp.bumpSlot)
			if limit > len(sp.entries) {
				limit = len(sp.entries)
			}
			for slot := 0; slot < limit; slot++ {
				ent := &sp.entries[slot]
				tier := ent.TierState()
				if tier == TierHot || tier == TierColdWithHotDelta || tier == TierFlushing {
					if lsn := e.slotFirstUnflushedLSNLocked(sp, uint32(slot), ent, uint32(i)); lsn > 0 && lsn < minLSN {
						minLSN = lsn
					}
				} else if tier == TierTombstone {
					tm := sp.tombMetaLocked(uint32(slot))
					if ent.ColdTombState() == coldTombPending && tm.DeleteLSN > 0 && tm.DeleteLSN < minLSN {
						minLSN = tm.DeleteLSN
					}
					if tm.DeleteLSN > snapshotLSN && tm.FirstUnflushedLSN > 0 && tm.FirstUnflushedLSN < minLSN {
						minLSN = tm.FirstUnflushedLSN
					}
				}
			}
			sp.mu.RUnlock()
		}
	}
	e.tombMu.Lock()
	for _, dels := range e.unpersistedColdDeletes {
		for _, del := range dels {
			if del.lsn > 0 && del.lsn < minLSN {
				minLSN = del.lsn
			}
		}
	}
	e.tombMu.Unlock()
	return minLSN
}

func TestHotSlotsOracleEquivalence(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	simRng := sim.NewRand(7777)
	walFS, coldFS := newTieredSimFS(simRng)
	budget := NewRunIndexBudget(32 << 20)

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithRunIndexBudget(budget),
		WithInitialMaxRuns(16),
		WithNumSprigs(4),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithFlushAge(5*time.Second),
		WithTombstoneTTL(10*time.Second),
		WithWALCheckpointBudget(4096),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	prng := rand.New(rand.NewSource(12345))
	const numKeys = 120
	ids := make([]ulid.ULID, numKeys)
	for i := range ids {
		ids[i] = makeDeterministicULID(uint64(30_000 + i))
	}

	assertOracle := func(step int, op string) {
		t.Helper()
		if err := eng.FlushPendingReplicatedContext(ctx); err != nil {
			t.Fatalf("step %d (%s): FlushPendingReplicatedContext: %v", step, op, err)
		}
		verifyRunIndexInvariants(t, eng.index)
		gotCP := eng.CheckpointLSN()
		wantCP := checkpointLSNFullScanOracle(eng)
		if gotCP != wantCP {
			t.Fatalf("step %d (%s): CheckpointLSN=%d != full-scan oracle=%d", step, op, gotCP, wantCP)
		}
		// Verify HotRuns stat matches full scan.
		var scanHot int64
		sprigs := *eng.index.sprigs.Load()
		for i := range sprigs {
			sp := &sprigs[i]
			sp.mu.RLock()
			for s := uint32(0); s < sp.bumpSlot; s++ {
				if isHotTier(sp.entries[s].TierState()) {
					scanHot++
				}
			}
			sp.mu.RUnlock()
		}
		if gotHot := eng.IndexStats().HotRuns; gotHot != scanHot {
			t.Fatalf("step %d (%s): IndexStats.HotRuns=%d != scanHot=%d", step, op, gotHot, scanHot)
		}
	}

	for step := 0; step < 300; step++ {
		idx := prng.Intn(numKeys)
		id := ids[idx]
		op := prng.Intn(10)
		var opName string
		switch op {
		case 0, 1: // CreateRecord
			opName = "create"
			_, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("k-%d-%d", idx, step)))
			if err != nil && !errors.Is(err, statestore.ErrAlreadyExists) && !errors.Is(err, statestore.ErrTombstoned) {
				t.Fatalf("step %d create: %v", step, err)
			}
		case 2: // AppendItem (also exercises cold wakeup TierCold -> TierColdWithHotDelta!)
			opName = "append"
			_, err := engAppendItem(ctx, eng, id, fmt.Sprintf("st-%d", step), []byte(`{"v":1}`), 8)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("step %d append: %v", step, err)
			}
		case 3: // UpdateRecordMeta (also exercises cold wakeup!)
			opName = "updateMeta"
			err := eng.UpdateRecordMeta(ctx, id, testMetaPatch(int64(step), clk.Now(), true, false))
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("step %d updateMeta: %v", step, err)
			}
		case 4: // FlushRun (TierHot / TierColdWithHotDelta -> TierCold)
			opName = "flushRun"
			err := eng.FlushRun(id)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("step %d flushRun: %v", step, err)
			}
		case 5: // Migrate (ReplaceIfExists=true on new, hot, cold, delta, or tombstone!)
			opName = "migrate"
			req := testSimpleCreateReq(id, fmt.Sprintf("mig-%d-%d", idx, step))
			req.ReplaceIfExists = true
			if _, err := eng.CreateRecord(ctx, req); err != nil {
				t.Fatalf("step %d migrate: %v", step, err)
			}
		case 6: // DeleteRecord
			opName = "delete"
			if err := engDelete(ctx, eng, id); err != nil {
				t.Fatalf("step %d delete: %v", step, err)
			}
		case 7: // Advance clock + FlushAgedRuns (verify count matches full-scan aged candidates!)
			opName = "flushAged"
			if err := eng.FlushPendingReplicatedContext(ctx); err != nil {
				t.Fatalf("step %d FlushPendingReplicatedContext: %v", step, err)
			}
			clk.Advance(6 * time.Second)
			nowSec := eng.nowSec()
			var wantAged int
			sprigs := *eng.index.sprigs.Load()
			for i := range sprigs {
				sp := &sprigs[i]
				sp.mu.RLock()
				for s := uint32(0); s < sp.bumpSlot; s++ {
					ent := &sp.entries[s]
					tier := ent.TierState()
					if tier == TierHot || tier == TierColdWithHotDelta {
						lt := eng.slotLastTouchSecLocked(sp, s, ent, uint32(i))
						if nowSec >= lt && nowSec-lt >= eng.flushAgeSec {
							wantAged++
						}
					}
				}
				sp.mu.RUnlock()
			}
			gotFlushed, err := eng.FlushAgedRuns()
			if err != nil {
				t.Fatalf("step %d FlushAgedRuns: %v", step, err)
			}
			if gotFlushed != wantAged {
				t.Fatalf("step %d FlushAgedRuns=%d != full-scan aged count=%d", step, gotFlushed, wantAged)
			}
		case 8: // FlushForWALBudget
			opName = "flushWALBudget"
			if _, err := eng.FlushForWALBudget(); err != nil {
				t.Fatalf("step %d FlushForWALBudget: %v", step, err)
			}
		case 9: // Expire/reclaim + ShrinkIdleSprigs
			opName = "shrink"
			clk.Advance(15 * time.Second)
			_ = eng.FlushTombstones()
			eng.ShrinkIdleSprigs()
		}
		assertOracle(step, opName)
	}
}

func BenchmarkMaintenanceTick5MColdRuns(b *testing.B) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	simRng := sim.NewRand(9999)
	walFS, coldFS := newTieredSimFS(simRng)

	const (
		numCold = 5_000_000
		numHot  = 16
	)
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithMaxRuns(numCold+4096),
		WithNumSprigs(DefaultIndexSprigs),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithFlushAge(300*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Populate 5,000,000 TierCold entries directly into RunIndex (zero hotSlots entries).
	sprigs := *eng.index.sprigs.Load()
	perSprig := (numCold + len(sprigs) - 1) / len(sprigs)
	for si := range sprigs {
		sp := &sprigs[si]
		sp.mu.Lock()
		for j := 0; j < perSprig; j++ {
			var rid [16]byte
			binary.LittleEndian.PutUint32(rid[0:4], uint32(si))
			binary.LittleEndian.PutUint32(rid[4:8], uint32(j))
			slot := sp.bumpSlot
			sp.bumpSlot++
			sp.entries[slot] = makeRunIndexEntry(rid, uint64(cold.EncodeColdLoc(1, 1, 1, false, false)), 1, TierCold, false)
		}
		sp.liveCount.Add(uint32(perSprig))
		sp.mu.Unlock()
	}

	// Create 16 real TierHot runs so hotSlots is non-empty.
	for i := 0; i < numHot; i++ {
		id := makeDeterministicULID(uint64(800_000 + i))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("hot-%d", i))); err != nil {
			b.Fatalf("CreateRecord hot %d: %v", i, err)
		}
	}

	st := eng.IndexStats()
	if st.LiveRuns < numCold || st.HotRuns != numHot {
		b.Fatalf("unexpected setup stats: LiveRuns=%d HotRuns=%d", st.LiveRuns, st.HotRuns)
	}

	b.Run("CheckpointLSN", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if lsn := eng.CheckpointLSN(); lsn == 0 {
				b.Fatalf("CheckpointLSN == 0")
			}
		}
	})

	b.Run("FlushAgedRuns_NoAged", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			n, err := eng.FlushAgedRuns()
			if err != nil || n != 0 {
				b.Fatalf("FlushAgedRuns = (%d, %v), want (0, nil)", n, err)
			}
		}
	})
}

// TestCreateRecordReuseExpiredTombstoneUnderSoftPressure checks slot reuse
// at 85% or more of the shared RunIndexBudget.  reclaimExpiredLocked must
// skip reuseSlot because adding it to freeHead corrupts the free list and
// slot generation.
func TestCreateRecordReuseExpiredTombstoneUnderSoftPressure(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	estInit, err := EstimateInitialRunIndexBytes(256, 16, 1)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	// Budget fits 2 pages (8192 B): 1 page for engA + 1 page for engB => 100% (>=85% SoftPressure).
	budget := NewRunIndexBudget(estInit * 2)

	engA, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithInitialMaxRuns(16),
		WithNumSprigs(1),
		WithRunIndexBudget(budget),
		WithTombstoneTTL(5*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New engA: %v", err)
	}
	defer func() { _ = engA.Close() }()

	// Create id1, delete it so it sits at tombHead, then advance past tombstoneTTL.
	id1 := makeDeterministicULID(910001)
	if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(id1, "k1")); err != nil {
		t.Fatalf("CreateRecord(id1): %v", err)
	}
	origEnt, foundOrig := engA.index.Lookup(id1)
	if !foundOrig || !origEnt.IsLive() {
		t.Fatalf("expected live entry for id1")
	}
	origGen := origEnt.Generation
	if err := engDelete(ctx, engA, id1); err != nil {
		t.Fatalf("Delete(id1): %v", err)
	}
	tombEnt, found := engA.index.Lookup(id1)
	if !found || tombEnt.TierState() != TierTombstone {
		t.Fatalf("expected tombstone for id1, got found=%v tier=%v", found, tombEnt.TierState())
	}
	tombGen := tombEnt.Generation

	// Fill the remaining 15 slots of engA's 16-slot sprig with live runs BEFORE
	// advancing the clock so id1's unexpired tombstone stays intact at slot 0 and
	// the sprig has zero free slots left once id1 expires.
	for i := 0; i < 15; i++ {
		fillID := makeDeterministicULID(uint64(910010 + i))
		if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(fillID, fmt.Sprintf("fill-%d", i))); err != nil {
			t.Fatalf("CreateRecord(fill %d): %v", i, err)
		}
	}
	clk.Advance(10 * time.Second)

	// Open engB to push the shared budget to 100% (>= 85% SoftPressure).
	engB, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithInitialMaxRuns(16),
		WithNumSprigs(1),
		WithRunIndexBudget(budget),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New engB: %v", err)
	}
	if !budget.SoftPressure() {
		t.Fatalf("expected SoftPressure() == true (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
	}

	// Reusing id1's expired tombstone consumes 0 new slots/bytes and MUST succeed
	// with Generation == tombGen + 1 (> origGen) and MUST NOT put id1's slot on freeHead.
	if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(id1, "k1-reused")); err != nil {
		t.Fatalf("CreateRecord(id1 reuse) under soft pressure failed: %v", err)
	}
	liveEnt, found := engA.index.Lookup(id1)
	if !found || !liveEnt.IsLive() || liveEnt.Generation != tombGen+1 || liveEnt.Generation <= origGen {
		t.Fatalf("Lookup(id1) after reuse = (found=%v live=%v gen=%d), want live gen=%d (origGen=%d)",
			found, liveEnt.IsLive(), liveEnt.Generation, tombGen+1, origGen)
	}

	// a new run in the full 16 slot sprig grows it to 32 slots.  both sizes map
	// one 4 KiB page, so the growth reserves 0 budget bytes and the create is
	// admitted under soft pressure.
	usedBefore := budget.UsedBytes()
	idGrow := makeDeterministicULID(910002)
	if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(idGrow, "k-grow")); err != nil {
		t.Fatalf("CreateRecord(new) with a 0 byte growth under soft pressure: %v", err)
	}
	if got := budget.UsedBytes(); got != usedBefore {
		t.Fatalf("budget use moved from %d to %d on a 0 byte growth", usedBefore, got)
	}

	// Release engB so budget exits SoftPressure, then create other runs and assert
	// id1 is NOT overwritten and freeHead is uncorrupted.
	_ = engB.Close()
	if budget.SoftPressure() {
		t.Fatalf("expected SoftPressure() == false after closing engB")
	}
	for i := 0; i < 8; i++ {
		otherID := makeDeterministicULID(uint64(910100 + i))
		if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(otherID, fmt.Sprintf("other-%d", i))); err != nil {
			t.Fatalf("CreateRecord(other %d): %v", i, err)
		}
	}
	liveEnt2, found2 := engA.index.Lookup(id1)
	if !found2 || !liveEnt2.IsLive() || liveEnt2.RunID != id1 || liveEnt2.Generation != tombGen+1 {
		t.Fatalf("id1 corrupted after subsequent creates: found=%v ent=%+v", found2, liveEnt2)
	}
}

// TestResetInMemoryStateAtomicBudgetConcurrentGrowth checks RebuildFromWALAll
// on a grown shard under a tight shared RunIndexBudget.  the reset reuses
// the index, counts its bytes once, and reserves its initial budget so
// sibling shards cannot take it.
func TestResetInMemoryStateAtomicBudgetConcurrentGrowth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	estInit, err := EstimateInitialRunIndexBytes(256, 16, 1)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	// Budget allows Shard A to grow once (2*estInit) + Shard B at init (1*estInit) = 3*estInit.
	budget := NewRunIndexBudget(estInit * 3)

	walFS := sim.NewSimFS(sim.NewRand(9201))
	engA, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithInitialMaxRuns(16),
		WithNumSprigs(1),
		WithRunIndexBudget(budget),
		WithWALStore(walFS),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New engA: %v", err)
	}
	defer func() { _ = engA.Close() }()

	engB, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithInitialMaxRuns(16),
		WithNumSprigs(1),
		WithRunIndexBudget(budget),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New engB: %v", err)
	}
	defer func() { _ = engB.Close() }()

	// grow Shard A past 1 OS page (4096 B contains up to 64 slots; the 65th run
	// doubles to 128 slots = 8192 B = 2*estInit, bringing total budget to 3*estInit = 100%).
	for i := 0; i < 80; i++ {
		id := makeDeterministicULID(uint64(920000 + i))
		if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("a-%d", i))); err != nil {
			if errors.Is(err, ErrIndexBudgetSoftLimit) {
				break
			}
			t.Fatalf("engA CreateRecord(%d): %v", i, err)
		}
	}
	if engA.IndexStats().AllocatedBytes <= estInit {
		t.Fatalf("expected engA to grow above %d, got %d", estInit, engA.IndexStats().AllocatedBytes)
	}

	// Concurrently reset Shard A while Shard B aggressively tries to create/grow.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id := makeDeterministicULID(uint64(930000 + (i % 64)))
			_, _ = engB.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("b-%d", i)))
		}
	}()

	for iter := 0; iter < 10; iter++ {
		if err := engA.RebuildFromWALAll(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("iter %d RebuildFromWALAll failed under tight budget: %v", iter, err)
		}
		if engA.index == nil {
			close(stop)
			wg.Wait()
			t.Fatalf("iter %d engA.index became nil", iter)
		}
	}
	close(stop)
	wg.Wait()

	wantUsed := engA.IndexStats().AllocatedBytes + engB.IndexStats().AllocatedBytes
	if got := budget.UsedBytes(); got != wantUsed {
		t.Fatalf("budget.UsedBytes() = %d, want exact sum %d (A=%d B=%d)",
			got, wantUsed, engA.IndexStats().AllocatedBytes, engB.IndexStats().AllocatedBytes)
	}
}

// TestShrinkIdleSprigsReclaimsExpiredTombstonesWithoutCreateTraffic checks
// a shard that grows into SoftPressure and then deletes and expires its runs.
// ShrinkIdleSprigs alone (including on
// fenced followers, with zero CreateRecord traffic) must reclaim expired
// tombstones, shrink sprigs back to initial floor, and clear SoftPressure.
func TestShrinkIdleSprigsReclaimsExpiredTombstonesWithoutCreateTraffic(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	estInit, err := EstimateInitialRunIndexBytes(1024, 16, 1)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	// Budget sized so growing to 128 slots (~8192 B) enters SoftPressure (>=85%),
	// while initial floor (4096 B) is 50% (well below 85%).
	budget := NewRunIndexBudget(estInit * 2)

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(4<<20),
		WithMaxRuns(1024),
		WithInitialMaxRuns(16),
		WithNumSprigs(1),
		WithRunIndexBudget(budget),
		WithTombstoneTTL(5*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Burst enough runs to grow the sprig and enter SoftPressure.
	ids := make([]ulid.ULID, 0, 70)
	for i := 0; i < 70; i++ {
		id := makeDeterministicULID(uint64(940000 + i))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("burst-%d", i))); err != nil {
			if errors.Is(err, ErrIndexBudgetSoftLimit) {
				break
			}
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
		ids = append(ids, id)
	}
	if !budget.SoftPressure() {
		t.Fatalf("expected SoftPressure after burst (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
	}

	// Delete every run -> sprig is full of tombstones, 0 live runs.
	for _, id := range ids {
		if err := engDelete(ctx, eng, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if eng.IndexStats().LiveRuns != 0 || eng.IndexStats().Tombstones != int64(len(ids)) {
		t.Fatalf("unexpected pre-expire stats: %+v", eng.IndexStats())
	}

	// Advance clock past tombstoneTTL, fence as a follower, and do NO CreateRecord calls.
	clk.Advance(10 * time.Second)
	_, _, _, _ = eng.Fence()

	var totalFreed int64
	for i := 0; i < 8; i++ {
		shrunk, freed := eng.ShrinkIdleSprigs()
		totalFreed += freed
		if shrunk == 0 {
			break
		}
	}

	st := eng.IndexStats()
	if st.Tombstones != 0 {
		t.Fatalf("expected all expired tombstones reclaimed, got %d", st.Tombstones)
	}
	if st.AllocatedBytes != estInit {
		t.Fatalf("AllocatedBytes = %d, want initial floor %d (totalFreed=%d)", st.AllocatedBytes, estInit, totalFreed)
	}
	if budget.SoftPressure() {
		t.Fatalf("expected SoftPressure cleared after idle shrink (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
	}
}

// TestEmptySparseMapsResetToNilAndNegativeInitialRunsRejected checks that
// empty hotSlots, tombMeta, and coldVer reset to nil.  negative InitialRuns
// fails even when Budget is nil.
func TestEmptySparseMapsResetToNilAndNegativeInitialRunsRejected(t *testing.T) {
	// negative InitialRuns must fail even with Budget == nil.
	if _, err := NewRunIndexWithConfig(RunIndexConfig{MaxRuns: 64, InitialRuns: -1}); err == nil {
		t.Fatal("expected error for negative InitialRuns with nil Budget")
	}

	// hotSlots, tombMeta, and coldVer reset to nil when empty.
	idx, err := NewRunIndex(64, 1, 5)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}
	defer func() { _ = idx.Close() }()

	sprigs := *idx.sprigs.Load()
	sp := &sprigs[0]
	id := makeDeterministicULID(950001)

	sp.mu.Lock()
	slot, _, _, err := sp.allocSlotLockedWithOverdraft(100, 5, false)
	if err != nil {
		sp.mu.Unlock()
		t.Fatalf("allocSlotLocked: %v", err)
	}
	ent := sp.insertNewLocked(0, slot, makeRunIndexEntry(id, 1, 1, TierHot, false))
	sp.liveCount.Add(1)
	sp.setColdVerOverrideLocked(slot, ent, 2)
	if sp.hotSlots == nil || sp.coldVer == nil {
		sp.mu.Unlock()
		t.Fatal("expected hotSlots and coldVer to be non-nil while populated")
	}
	sp.clearColdVerOverrideLocked(slot, ent)
	if sp.coldVer != nil {
		sp.mu.Unlock()
		t.Fatal("expected coldVer == nil after deleting last entry")
	}
	sp.markTombstoneLocked(slot, 100)
	if sp.hotSlots != nil {
		sp.mu.Unlock()
		t.Fatal("expected hotSlots == nil after transitioning last hot run to tombstone")
	}
	if sp.tombMeta == nil {
		sp.mu.Unlock()
		t.Fatal("expected tombMeta != nil while tombstone exists")
	}
	reclaimed := sp.reclaimExpiredLocked(200, 5, 16, true)
	if reclaimed != 1 || sp.tombMeta != nil {
		sp.mu.Unlock()
		t.Fatalf("expected reclaimed=1 and tombMeta==nil, got reclaimed=%d tombMeta=%v", reclaimed, sp.tombMeta)
	}
	sp.mu.Unlock()
}
