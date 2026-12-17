package coldqueue

import (
	"testing"
	"time"
)

func TestWheelScrubCooldown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		blocks int
	}{
		{"retry", 1},
		{"age rewrite", 1},
		{"fully drained", 1},
		{"scrub budget", 2},
		{"empty scan", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, clk := openMaintenanceTestStore(t, 3116, 1)
			defer s.Close()
			for i := range tc.blocks {
				var items []ColdItem
				for j := range 8 {
					lsn := uint64(8*i + j + 1)
					at := clk.NowMS() + 95000 + 60000*int64(i)
					items = append(items, makeTestItem(lsn, PointerHashFromUint64(12), at, clk.NowMS(), lsn, SharedSlotPayloadCap+1))
				}
				if _, err := s.PutFuture(1, items); err != nil {
					t.Fatal(err)
				}
			}
			s.mu.Lock()
			for _, wb := range s.wheel {
				if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
					s.mu.Unlock()
					t.Fatal(err)
				}
			}
			s.mu.Unlock()

			opts := DefragOptions{MaxDeadLSN: 100, MaxScrubBlocks: 1, ScrubBarrierLSN: 200, WheelScrubCooldownMS: 5000, MaxRelocations: 32}
			dead := func(it *ColdItem) bool {
				return (tc.name != "empty scan" && it.EnqueueLSN == 3) || it.EnqueueLSN == 9 || it.EnqueueLSN == 10
			}
			step := func() DefragStats {
				t.Helper()
				opts.NowMS = clk.NowMS()
				st, err := s.DefragStepItems(t.Context(), opts, dead)
				if err != nil {
					t.Fatal(err)
				}
				return st
			}

			before := s.Stats()
			st := step()
			if st.BlocksReclaimed != 0 || len(st.Relocations) != 0 || len(st.DroppedKeys) != 0 || s.Stats().BytesWritten != before.BytesWritten || s.MinLiveSegmentLSN(1) != 1 {
				t.Fatalf("first scrub changed the block or its barrier, stats %+v", st)
			}
			switch tc.name {
			case "scrub budget", "empty scan":
				// the deferred block must leave the only slot for a block
				// with exactly one quarter of its items dead.
				if tc.name == "empty scan" {
					clk.Advance(6 * time.Second)
				} else {
					clk.Advance(time.Second)
				}
				st = step()
				if st.ScrubRewrites != 1 || len(st.DroppedKeys) != 2 || len(st.Relocations) != 6 || s.MinLiveSegmentLSN(1) != 1 {
					t.Fatalf("second block did not use the scrub slot, stats %+v", st)
				}
			case "age rewrite":
				opts.MinAgeRewriteLSN = 100
				st = step()
				if st.AgeRewrites != 1 || len(st.DroppedKeys) != 1 || len(st.Relocations) != 7 || s.MinLiveSegmentLSN(1) != opts.ScrubBarrierLSN {
					t.Fatalf("cooldown delayed tombstone collection, stats %+v", st)
				}
			case "fully drained":
				dead = func(*ColdItem) bool { return true }
				clk.Advance(5 * time.Second)
				st = step()
				if st.BlocksReclaimed != 1 || len(st.DroppedKeys) != 8 || len(st.Relocations) != 0 || st.ScrubRewrites != 0 || s.Stats().WheelBlocks != 0 {
					t.Fatalf("drained block was not retired directly, stats %+v", st)
				}
			case "retry":
				read := s.Stats().BytesRead
				clk.Advance(4999 * time.Millisecond)
				st = step()
				if s.Stats().BytesRead != read || st.BlocksReclaimed != 0 {
					t.Fatalf("scrub read the block before the deadline, stats %+v", st)
				}
				clk.Advance(time.Millisecond)
				st = step()
				if st.ScrubRewrites != 1 || len(st.DroppedKeys) != 1 || len(st.Relocations) != 7 || s.MinLiveSegmentLSN(1) != opts.ScrubBarrierLSN {
					t.Fatalf("small scrub did not finish after the deadline, stats %+v", st)
				}
			}
		})
	}
}

func TestWheelScrubCooldownWithLiveFIFO(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload int
	}{
		{"shared", 128},
		{"dedicated", SharedSlotPayloadCap + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, clk := openMaintenanceTestStore(t, 3117, 0)
			defer s.Close()
			now := clk.NowMS()
			var items []ColdItem
			for lsn := uint64(1); lsn <= 8; lsn++ {
				items = append(items, makeTestItem(lsn, PointerHashFromUint64(12), now+95000, now, lsn, SharedSlotPayloadCap+1))
			}
			if _, err := s.PutFuture(1, items); err != nil {
				t.Fatal(err)
			}
			ptr := PointerHashFromUint64(13)
			live := makeTestItem(9, ptr, now, now, 9, tc.payload)
			if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{live}); err != nil {
				t.Fatal(err)
			}
			if err := s.FlushUpTo(t.Context(), 1, 100); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			err := s.sealAgedActiveWritersLocked(100, 200, 2)
			s.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			opts := DefragOptions{MaxDeadLSN: 100, MaxScrubBlocks: 1, ScrubBarrierLSN: 200, WheelScrubCooldownMS: 5000, MaxRelocations: 8}
			// the wheel block has no dead items on its first scan.
			// the live FIFO must give back the only slot after cancellation.
			for i, want := range []uint64{1, 9, 1, 1} {
				var first uint64
				opts.NowMS = clk.NowMS()
				st, err := s.DefragStepItems(t.Context(), opts, func(it *ColdItem) bool {
					if first == 0 {
						first = it.EnqueueLSN
					}
					return i > 0 && it.EnqueueLSN == 3
				})
				if err != nil {
					t.Fatal(err)
				}
				if first != want {
					t.Fatalf("step %d first LSN = %d, want %d", i, first, want)
				}
				if i == 3 && (st.ScrubRewrites != 1 || len(st.DroppedKeys) != 1 || len(st.Relocations) != 7) {
					t.Fatalf("wheel cancellation did not finish, stats %+v", st)
				}
				clk.Advance(5 * time.Second)
			}
		})
	}
}
