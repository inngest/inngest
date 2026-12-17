package coldqueue

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func wheelLookup(it ColdItem) ReadItemReq {
	return ReadItemReq{Ptr: it.PointerHash, ItemIDHash: it.ItemIDHash, EnqueueLSN: it.EnqueueLSN, MutLSN: effectiveItemLSN(it), AtMS: it.AtMS}
}

func wheelStorm(t testing.TB, n int) (*ODirectFIFOWheelStore, *hookFS, []ColdItem, []ReadItemReq) {
	t.Helper()
	fs := newHookFS(3807)
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := clk.NowMS()
	items := make([]ColdItem, n)
	for i := range items {
		items[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(777), now+95000, now, uint64(i+1), 4096)
	}
	hints, err := s.PutFuture(1, items)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FlushUpTo(context.Background(), 1, math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	reqs := make([]ReadItemReq, n)
	for i, it := range items {
		reqs[i] = wheelLookup(it)
		reqs[i].Hint = hints[i]
	}
	return s, fs, items, reqs
}

func BenchmarkWheelPointReads(b *testing.B) {
	for _, test := range []struct {
		name    string
		stride  int
		rewrite bool
	}{
		{"dense", 1, false}, {"sparse", 112, false}, {"stale", 1, true},
	} {
		b.Run(test.name, func(b *testing.B) {
			s, _, _, all := wheelStorm(b, 5120)
			if test.rewrite {
				_, err := s.DefragStepItems(context.Background(), DefragOptions{MinAgeRewriteLSN: 100000, ScrubBarrierLSN: 200000, MaxScrubBlocks: 8}, func(*ColdItem) bool { return false })
				if err != nil {
					b.Fatal(err)
				}
			}
			reqs := make([]ReadItemReq, 32)
			for i := range reqs {
				reqs[i] = all[513+i*test.stride]
			}
			before := s.InspectionStats()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := s.ReadItemsBatch(context.Background(), 1, reqs)
				if err != nil {
					b.Fatal(err)
				}
				for j, r := range out {
					if !r.Found || r.Item.ItemIDHash != reqs[j].ItemIDHash {
						b.Fatalf("missing item %d", j)
					}
				}
			}
			b.StopTimer()
			after := s.InspectionStats()
			b.ReportMetric(float64(after.BytesRead-before.BytesRead)/float64(b.N), "read-B/op")
			b.ReportMetric(float64(after.WheelFallbackSegments-before.WheelFallbackSegments)/float64(b.N), "segments/op")
		})
	}
}

func TestWheelBatchAfterDefrag(t *testing.T) {
	for _, mode := range []string{"one dead", "age"} {
		t.Run(mode, func(t *testing.T) {
			s, _, items, reqs := wheelStorm(t, 1024)
			opts := DefragOptions{MaxDeadLSN: 2000, ScrubBarrierLSN: 2000}
			if mode == "age" {
				opts.MinAgeRewriteLSN = 1500
				opts.MaxDeadLSN = 0
			}
			st, err := s.DefragStepItems(t.Context(), opts, func(it *ColdItem) bool {
				return mode == "one dead" && it.EnqueueLSN == 4
			})
			if err != nil || st.BlocksReclaimed < 1 {
				t.Fatalf("defrag reclaimed %d blocks, err %v", st.BlocksReclaimed, err)
			}
			// the final 64 items in the sealed block force a full scan.
			end := 1
			for end < len(reqs) && reqs[end].Hint.BlockID == reqs[1].Hint.BlockID {
				end++
			}
			if end < 65 || end == len(reqs) {
				t.Fatalf("unexpected block end %d", end)
			}
			batch := reqs[end-64 : end]
			for _, valid := range []bool{true, false} {
				for i := range batch {
					batch[i].Hint.Valid = valid
				}
				before := s.InspectionStats()
				out, err := s.ReadItemsBatch(t.Context(), 1, batch)
				if err != nil || len(out) != len(batch) {
					t.Fatalf("read %d items, err %v", len(out), err)
				}
				for i, r := range out {
					if !r.Found {
						t.Fatalf("missing item %d", i)
					}
					assertItemsEqual(t, r.Item, items[end-64+i])
				}
				after := s.Stats().Inspection
				if after.WheelFallbackSegments-before.WheelFallbackSegments != 1 || after.WheelFallbackItems-before.WheelFallbackItems != 64 ||
					after.Items-before.Items != 64 || after.LiveHintMisses != 0 ||
					(valid && after.StaleHints-before.StaleHints != 64) || (!valid && after.MissingHints-before.MissingHints != 64) {
					t.Fatalf("hint valid %v, counts changed from %+v to %+v", valid, before, after)
				}
				if n := after.BytesRead - before.BytesRead; n < 3<<20 || n >= 5<<20 {
					t.Fatalf("read %d bytes for 64 misses", n)
				}
			}
		})
	}
}

func TestWheelBatchHintWindows(t *testing.T) {
	s, _, items, reqs := wheelStorm(t, 1024)
	for _, tc := range []struct {
		name               string
		start, step, count int
		bytes              int64
	}{
		{"single", 81, 1, 1, 4 * PageSize},
		{"sparse", 81, 100, 8, 8 * 4 * PageSize},
		{"dense", 81, 1, 32, 64 * PageSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var batch []ReadItemReq
			for i := tc.count - 1; i >= 0; i-- {
				batch = append(batch, reqs[tc.start+i*tc.step])
			}
			before := s.InspectionStats()
			out, err := s.ReadItemsBatch(t.Context(), 1, batch)
			if err != nil || len(out) != len(batch) {
				t.Fatalf("read %d, err %v", len(out), err)
			}
			for i, r := range out {
				if !r.Found {
					t.Fatalf("missing item %d", i)
				}
				assertItemsEqual(t, r.Item, items[tc.start+(tc.count-1-i)*tc.step])
			}
			after := s.InspectionStats()
			if after.BytesRead-before.BytesRead != tc.bytes || after.WheelFallbackItems != 0 || (tc.count == 1 && after.SingleReads != 1) {
				t.Fatalf("want %d bytes without fallback, counts changed from %+v to %+v", tc.bytes, before, after)
			}
		})
	}
}

func TestWheelBatchHintPageEndsWithLargeItem(t *testing.T) {
	s, _, clk := openTestStore(t, 477, func(o *Options) { o.PromoteThresholdBytes = 1 })
	now := clk.NowMS()
	var items []ColdItem
	for i, size := range []int{64, 200, 300, 384 << 10, 256 << 10} {
		items = append(items, makeTestItem(uint64(i+1), PointerHashFromUint64(1), now+95000, now, uint64(i+1), size))
	}
	hints, err := s.PutFuture(1, items)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	for _, wb := range s.wheel {
		if wb.dedicated != nil {
			err = s.flushDedicatedLocked(wb.dedicated, true)
		}
	}
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !hints[1].Valid || hints[1].SlotOrPage != hints[3].SlotOrPage {
		t.Fatal("items did not share a start page")
	}
	var reqs []ReadItemReq
	for i := 1; i <= 3; i++ {
		r := wheelLookup(items[i])
		r.Hint = hints[i]
		reqs = append(reqs, r)
	}
	out, err := s.ReadItemsBatch(t.Context(), 1, reqs)
	if err != nil || len(out) != 3 {
		t.Fatalf("read %d, err %v", len(out), err)
	}
	for i, r := range out {
		if !r.Found {
			t.Fatalf("missing item %d", i)
		}
		assertItemsEqual(t, r.Item, items[i+1])
	}
	if st := s.InspectionStats(); st.WheelFallbackItems != 0 || st.BytesRead < 384<<10 || st.BytesRead > 400<<10 {
		t.Fatalf("unexpected reads %+v", st)
	}
}

func TestWheelBatchMixedLookups(t *testing.T) {
	s, _, clk := openTestStore(t, 499, nil)
	now := clk.NowMS()
	var items []ColdItem
	for i, delta := range []int64{95000, 96000, 3 * 3600000, 2 * 86400000, 20000, 180000} {
		items = append(items, makeTestItem(uint64(i+1), PointerHashFromUint64(uint64(i+1)), now+delta, now, uint64(i+1), 1024))
	}
	old := items[0]
	items[0].LastMutLSN = 100
	items[0].Payload = []byte("current")
	if _, err := s.AppendFIFO(1, old.PointerHash, LaneNormal, false, []ColdItem{old}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutFuture(1, items[:4]); err != nil {
		t.Fatal(err)
	}
	if err := s.FlushUpTo(t.Context(), 1, math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutFuture(1, items[4:]); err != nil {
		t.Fatal(err)
	}
	var reqs []ReadItemReq
	for _, i := range []int{2, 0, 4, 1, 3, 5, 0, 0, 0, 0, 1, 4} {
		reqs = append(reqs, wheelLookup(items[i]))
	}
	reqs[1].MutLSN = 0
	reqs[2].Hint = ColdLocHint{Valid: true, BlockID: 999, BlockEpoch: 1}
	reqs[6].AtMS = 0
	reqs[7].EnqueueLSN++
	reqs[8].MutLSN++
	reqs[9].ItemIDHash = ItemKeyFromUint64(888)
	before := s.Stats()
	out, err := s.ReadItemsBatch(t.Context(), 1, reqs)
	if err != nil || len(out) != len(reqs) {
		t.Fatalf("read %d, err %v", len(out), err)
	}
	after := s.Stats()
	if after.LiveItems != before.LiveItems || after.Inspection.WheelFallbackSegments != 4 {
		t.Fatalf("unexpected scans or lost items %+v", after)
	}
	for i, q := range reqs {
		item, ok, err := s.ReadItemAt(t.Context(), 1, q.Ptr, q.ItemIDHash, q.EnqueueLSN, q.MutLSN, q.AtMS, q.Hint)
		if err != nil || out[i].Found != ok {
			t.Fatalf("item %d found %v, want %v, err %v", i, out[i].Found, ok, err)
		}
		if ok {
			assertItemsEqual(t, out[i].Item, item)
		}
	}
}

func TestWheelBatchDefragDuringRead(t *testing.T) {
	s, fs, items, _ := wheelStorm(t, 1024)
	started := make(chan struct{})
	resume := make(chan struct{})
	finished := make(chan struct{})
	var out []ReadItemResult
	var readErr error
	// pause the first disk read after it pins the original block.  defrag
	// can then replace the block before the reader asks for the next page.
	_, err := s.DefragStepItems(t.Context(), DefragOptions{MaxDeadLSN: 2000}, func(it *ColdItem) bool {
		if it.EnqueueLSN != 4 {
			return false
		}
		fs.mu.Lock()
		fs.onReadAt = func(string, []byte, int64) error {
			fs.mu.Lock()
			fs.onReadAt = nil
			fs.mu.Unlock()
			close(started)
			<-resume
			return nil
		}
		fs.mu.Unlock()
		go func() {
			defer close(finished)
			batch := []ReadItemReq{wheelLookup(items[3]), wheelLookup(items[900])}
			out, readErr = s.ReadItemsBatch(t.Context(), 1, batch)
		}()
		select {
		case <-started:
		case <-finished:
			t.Fatalf("read ended before disk access, err %v", readErr)
		}
		return true
	})
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	default:
		t.Fatal("no defrag")
	}
	<-finished
	if readErr != nil || len(out) != 2 || out[0].Found || !out[1].Found || s.InspectionStats().Restarts != 1 {
		t.Fatalf("stale result after restart, err %v, stats %+v", readErr, s.InspectionStats())
	}
	assertItemsEqual(t, out[1].Item, items[900])
}

func TestWheelBatchCorruption(t *testing.T) {
	s, fs, items, reqs := wheelStorm(t, 1024)
	file := blockFileName(reqs[1].Hint.BlockID)
	fs.InjectBitRot(file, 100*PageSize+100, 1)
	batch := []ReadItemReq{wheelLookup(items[1]), wheelLookup(items[900])}
	out, err := s.ReadItemsBatch(t.Context(), 1, batch)
	if !errors.Is(err, ErrCorruptData) || out != nil {
		t.Fatalf("got %d results and err %v", len(out), err)
	}
	fs.ClearBitRot(file)
	out, err = s.ReadItemsBatch(t.Context(), 1, batch)
	if err != nil || len(out) != 2 || !out[0].Found || !out[1].Found {
		t.Fatalf("retry failed, err %v", err)
	}
}

func TestWheelBatchCancelBetweenWindows(t *testing.T) {
	s, fs, items, _ := wheelStorm(t, 1024)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs.onReadAt = func(string, []byte, int64) error { cancel(); return nil }
	out, err := s.ReadItemsBatch(ctx, 1, []ReadItemReq{wheelLookup(items[800]), wheelLookup(items[900])})
	if !errors.Is(err, context.Canceled) || out != nil || s.InspectionStats().BytesRead != 64*PageSize {
		t.Fatalf("read after cancellation, err %v stats %+v", err, s.InspectionStats())
	}
}

func TestReadItemsStalePageInLiveBlock(t *testing.T) {
	for _, owner := range []string{"wheel", "fifo"} {
		t.Run(owner, func(t *testing.T) {
			s, _, clk := openTestStore(t, 1147, func(o *Options) { o.PromoteThresholdBytes = 1 })
			now := clk.NowMS()
			ptr := PointerHashFromUint64(343)
			items := make([]ColdItem, 1024)
			for i := range items {
				items[i] = makeTestItem(uint64(i+1), ptr, now+95000, now, uint64(i+1), 4096)
			}
			// the first hint still names a live copy.  a newer copy in
			// the same block starts outside the four-page read.
			items[7] = items[1]
			items[7].Payload = []byte("newest")
			items[7].LastMutLSN = 8
			var hints []ColdLocHint
			var err error
			if owner == "wheel" {
				hints, err = s.PutFuture(1, items)
			} else {
				hints, err = s.AppendFIFO(1, ptr, LaneNormal, false, items)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.FlushUpTo(t.Context(), 1, math.MaxUint64); err != nil {
				t.Fatal(err)
			}
			old, fresh := hints[1], hints[7]
			if !old.Valid || !fresh.Valid || old.BlockID != fresh.BlockID || old.BlockEpoch != fresh.BlockEpoch || fresh.SlotOrPage < old.SlotOrPage+4 {
				t.Fatalf("expected separate windows of one block, got %+v and %+v", old, fresh)
			}
			for _, typ := range []BlockType{old.BlockType, 0} {
				for _, mut := range []uint64{8, 0} {
					q := wheelLookup(items[7])
					q.MutLSN = mut
					q.Hint = old
					q.Hint.BlockType = typ
					before := s.InspectionStats()
					got, found, err := s.ReadItemAt(t.Context(), 1, ptr, q.ItemIDHash, q.EnqueueLSN, q.MutLSN, q.AtMS, q.Hint)
					if err != nil || !found || got.LastMutLSN != 8 {
						t.Errorf("scalar type %x mutation %d got version %d, found %v err %v", typ, mut, got.LastMutLSN, found, err)
					}
					out, err := s.ReadItemsBatch(t.Context(), 1, []ReadItemReq{q, q})
					if err != nil || len(out) != 2 {
						t.Fatalf("batch type %x mutation %d got %d results, err %v", typ, mut, len(out), err)
					}
					if mut == 0 && s.InspectionStats().BypassedHints-before.BypassedHints != 3 {
						t.Fatal("unknown mutation did not bypass the page hint")
					}
					for _, r := range out {
						if !r.Found || r.Item.LastMutLSN != 8 {
							t.Errorf("batch type %x mutation %d got version %d, found %v", typ, mut, r.Item.LastMutLSN, r.Found)
						}
					}
				}
			}
		})
	}
}

func TestReadItemsDedicatedFIFOHintWithNewerWheelCopy(t *testing.T) {
	s, _, clk := openTestStore(t, 1148, nil)
	now := clk.NowMS()
	ptr := PointerHashFromUint64(7)
	old := makeTestItem(1, ptr, now, now, 1, 70<<10)
	hints, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{old})
	if err != nil || !hints[0].Valid || hints[0].BlockType != BlockTypeFIFODedicated {
		t.Fatalf("dedicated FIFO hint missing, err %v", err)
	}
	newest := old
	newest.AtMS += 95000
	newest.LastMutLSN = 100
	newest.Payload = []byte("moved")
	if _, err := s.PutFuture(1, []ColdItem{newest}); err != nil {
		t.Fatal(err)
	}
	current := wheelLookup(newest)
	current.Hint = hints[0]
	unknown := current
	unknown.MutLSN = 0
	unknown.AtMS = 0
	batch := []ReadItemReq{current, unknown, unknown}
	for _, q := range batch {
		got, found, err := s.ReadItemAt(t.Context(), 1, ptr, q.ItemIDHash, q.EnqueueLSN, q.MutLSN, q.AtMS, q.Hint)
		if err != nil || !found {
			t.Fatalf("mutation %d found %v err %v", q.MutLSN, found, err)
		}
		assertItemsEqual(t, got, newest)
	}
	out, err := s.ReadItemsBatch(t.Context(), 1, batch)
	if err != nil || len(out) != len(batch) {
		t.Fatalf("got %d results, err %v", len(out), err)
	}
	for _, r := range out {
		assertItemsEqual(t, r.Item, newest)
	}
}
