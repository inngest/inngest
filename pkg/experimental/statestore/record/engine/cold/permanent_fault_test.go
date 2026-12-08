package cold_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func TestColdCloseUnderPermanentFaultAndStalledDefrag(t *testing.T) {
	cases := []struct {
		name          string
		faultErr      error
		faultWrite    bool
		faultSync     bool
		stalledDefrag bool
	}{
		{
			name:          "EIO_PermanentWriteAndSync_WithStalledPacedDefrag",
			faultErr:      sim.ErrInjectedIO,
			faultWrite:    true,
			faultSync:     true,
			stalledDefrag: true,
		},
		{
			name:          "ENOSPC_PermanentWriteAndSync_WithStalledPacedDefrag",
			faultErr:      sim.ErrNoSpace,
			faultWrite:    true,
			faultSync:     true,
			stalledDefrag: true,
		},
		{
			name:          "EIO_PermanentSyncOnly_PendingTombstonesAndDefrag",
			faultErr:      sim.ErrInjectedIO,
			faultWrite:    false,
			faultSync:     true,
			stalledDefrag: false,
		},
		{
			name:          "ENOSPC_PermanentWriteAndSync_ConcurrentWritersAndTombstones",
			faultErr:      sim.ErrNoSpace,
			faultWrite:    true,
			faultSync:     true,
			stalledDefrag: false,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rng := sim.NewRand(uint64(8100 + idx))
			clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
			fs := sim.NewSimFS(rng.Derive("disk"))
			fs.SetRequireAlignedIO(cold.PageSize)

			opts := []cold.Option{
				cold.WithClock(clk),
				cold.WithSyncIO(true),
			}
			if tc.stalledDefrag {
				// 1 byte/sec forces paceDefrag to block on SimClock until Close()
				// signals closingCh.
				opts = append(opts, cold.WithDefragMaxBytesPerSec(1))
			}

			st, err := cold.Open(fs, opts...)
			if err != nil {
				t.Fatalf("cold.Open: %v", err)
			}

			type idxEnt struct {
				loc cold.ColdLoc
				gen uint32
			}
			var indexMu sync.Mutex
			index := make(map[ulid.ULID]idxEnt)

			// Populate a sparse sealed block (1 live run, 4 deleted runs) so
			// DefragOneBlock has an eligible sealed block immediately.
			var firstBlockRuns []ulid.ULID
			for i := 0; i < 5; i++ {
				r := makeRunData(rng, uint64(clk.NowMS())+uint64(i+1), 1, 256, 0, 0, 256, []int{16 << 10})
				loc, err := st.WriteRun(r)
				if err != nil {
					t.Fatalf("seed WriteRun(%d): %v", i, err)
				}
				index[r.RunID] = idxEnt{loc: loc, gen: 1}
				firstBlockRuns = append(firstBlockRuns, r.RunID)
			}
			targetBlockID := index[firstBlockRuns[0]].loc.BlockID()

			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock: %v", err)
			}
			for _, id := range firstBlockRuns[1:] {
				e := index[id]
				if _, _, err := st.DeleteRun(id, e.gen, e.loc); err != nil {
					t.Fatalf("DeleteRun(%s): %v", id, err)
				}
				delete(index, id)
			}
			if _, err := st.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}

			// Write an additional live run in the new active block and stage an
			// unflushed tombstone so Close() also exercises its tombstone flush path.
			extra := makeRunData(rng, uint64(clk.NowMS())+100, 1, 256, 0, 0, 256, []int{8 << 10})
			extraLoc, err := st.WriteRun(extra)
			if err != nil {
				t.Fatalf("WriteRun(extra): %v", err)
			}
			if _, _, err := st.DeleteRun(extra.RunID, 1, extraLoc); err != nil {
				t.Fatalf("DeleteRun(extra): %v", err)
			}

			callbacks := cold.DefragCallbacks{
				IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
					indexMu.Lock()
					defer indexMu.Unlock()
					e, ok := index[runID]
					return ok && e.gen == gen && e.loc == oldLoc
				},
				LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
					indexMu.Lock()
					defer indexMu.Unlock()
					e, ok := index[runID]
					return e.loc, e.gen, ok
				},
				Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
					indexMu.Lock()
					defer indexMu.Unlock()
					e, ok := index[runID]
					if !ok || e.gen != gen || e.loc != oldLoc {
						return false
					}
					index[runID] = idxEnt{loc: newLoc, gen: gen}
					return true
				},
			}

			var workersWG sync.WaitGroup
			if tc.stalledDefrag {
				// Start DefragOneBlock before arming faults so it relocates a chunk
				// and enters the SimClock paceDefrag wait.
				workersWG.Add(1)
				go func() {
					defer workersWG.Done()
					_, _ = st.DefragOneBlock(callbacks)
				}()

				deadline := time.Now().Add(2 * time.Second)
				entered := false
				for time.Now().Before(deadline) {
					if meta, ok := st.BlockMetaCopy(targetBlockID); ok && meta.State == cold.BlockDefragging {
						entered = true
						break
					}
					time.Sleep(time.Millisecond)
				}
				if !entered {
					t.Fatalf("timed out waiting for block %d to enter BlockDefragging", targetBlockID)
				}
				// Allow DefragOneBlock to reach paceDefrag before arming permanent faults.
				time.Sleep(15 * time.Millisecond)
			}

			// Arm sticky permanent faults. NEVER disarm before Close().
			if tc.faultWrite {
				fs.InjectPermanentWriteError(tc.faultErr)
			}
			if tc.faultSync {
				fs.InjectPermanentSyncError(tc.faultErr)
			}

			stopWorkers := make(chan struct{})
			var seenFault atomic.Int32
			for g := 0; g < 4; g++ {
				workerRNG := rng.Derive(fmt.Sprintf("worker-%d", g))
				workerID := g
				workersWG.Add(1)
				go func() {
					defer workersWG.Done()
					for iter := 0; ; iter++ {
						select {
						case <-stopWorkers:
							return
						default:
						}
						var opErr error
						switch (iter + workerID) % 4 {
						case 0:
							r := makeRunData(workerRNG, uint64(clk.NowMS())+uint64(1000+workerID*1000+iter), 1, 128, 0, 0, 128, []int{4096})
							_, opErr = st.WriteRun(r)
						case 1:
							_, opErr = st.FlushTombstones()
						case 2:
							_, opErr = st.DefragOneBlock(callbacks)
						case 3:
							opErr = st.SealActiveBlock()
						}
						if opErr != nil {
							seenFault.Add(1)
							if errors.Is(opErr, cold.ErrStoreClosed) {
								return
							}
						}
					}
				}()
			}

			// Wait until concurrent operations actively hit the permanent fault.
			deadline := time.Now().Add(2 * time.Second)
			for seenFault.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if seenFault.Load() == 0 {
				close(stopWorkers)
				workersWG.Wait()
				t.Fatal("cold store workers never observed injected permanent fault before Close")
			}

			// Close while permanent faults remain armed and defrag/writers are active.
			closeDone := make(chan struct{})
			go func() {
				_ = st.Close()
				close(closeDone)
			}()

			select {
			case <-closeDone:
			case <-time.After(5 * time.Second):
				close(stopWorkers)
				t.Fatalf("cold.Store.Close() deadlocked under permanent %v fault", tc.faultErr)
			}

			close(stopWorkers)
			workersDone := make(chan struct{})
			go func() {
				workersWG.Wait()
				close(workersDone)
			}()
			select {
			case <-workersDone:
			case <-time.After(5 * time.Second):
				t.Fatal("cold store workers (or stalled DefragOneBlock) failed to unblock after Close()")
			}

			// Second Close must be idempotent and non-blocking while faults stay armed.
			secondClose := make(chan error, 1)
			go func() {
				secondClose <- st.Close()
			}()
			select {
			case err := <-secondClose:
				if err != nil {
					t.Fatalf("second cold.Store.Close() returned error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("second cold.Store.Close() deadlocked under permanent fault")
			}

			if open := fs.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked open handles after cold.Store.Close(): got %d, want 0", open)
			}
		})
	}
}

type coldFuzzRunOracle struct {
	data           *cold.ColdRunData
	loc            cold.ColdLoc
	gen            uint32
	summary        cold.Summary
	deletedPending bool
	deletedDurable bool
}

func TestColdDoubleCrashLifecycleFuzz(t *testing.T) {
	const numSeeds = 16
	crashModes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	for seed := uint64(0); seed < numSeeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			rng := sim.NewRand(8400 + seed)
			clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
			fs := sim.NewSimFS(rng.Derive("disk"))
			fs.SetRequireAlignedIO(cold.PageSize)

			oracle := make(map[ulid.ULID]*coldFuzzRunOracle)
			var ids []ulid.ULID
			var seq uint64

			newSummary := func(gen uint32) cold.Summary {
				var s cold.Summary
				copy(s[:], rng.Bytes(cold.SummarySize))
				s[0] |= 1
				s[1] = byte(gen)
				return s
			}

			pickLive := func() *coldFuzzRunOracle {
				var live []*coldFuzzRunOracle
				for _, id := range ids {
					if e := oracle[id]; e != nil && !e.deletedPending && !e.deletedDurable {
						live = append(live, e)
					}
				}
				if len(live) == 0 {
					return nil
				}
				return live[rng.IntN(len(live))]
			}

			defragCallbacks := func() cold.DefragCallbacks {
				return cold.DefragCallbacks{
					IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
						e, ok := oracle[runID]
						return ok && !e.deletedPending && !e.deletedDurable && e.gen == gen && e.loc == oldLoc
					},
					LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
						e, ok := oracle[runID]
						if !ok || e.deletedPending || e.deletedDurable {
							return 0, 0, false
						}
						return e.loc, e.gen, true
					},
					Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
						e, ok := oracle[runID]
						if !ok || e.deletedPending || e.deletedDurable || e.gen != gen || e.loc != oldLoc {
							return false
						}
						e.loc = newLoc
						return true
					},
				}
			}

			makeFuzzRun := func(jumbo bool) *cold.ColdRunData {
				seq++
				var stepSizes []int
				if jumbo {
					// >256 KiB forces Jumbo + Manifest layout.
					stepSizes = []int{300 << 10}
				} else {
					nSteps := 1 + rng.IntN(3)
					stepSizes = make([]int, nSteps)
					for i := range stepSizes {
						stepSizes[i] = 256 + rng.IntN(8<<10)
					}
				}
				r := makeRunData(rng, uint64(clk.NowMS())+seq, 1, 192, 0, 0, 192, stepSizes)
				r.Summary = newSummary(1)
				return r
			}

			runPhase := func(st *cold.Store, phase string, ops int) {
				for i := 0; i < ops; i++ {
					clk.Advance(time.Duration(1+rng.IntN(20)) * time.Millisecond)
					switch roll := rng.IntN(100); {
					case roll < 28:
						// Write a normal or jumbo run.
						r := makeFuzzRun(rng.IntN(4) == 0)
						loc, err := st.WriteRun(r)
						if err != nil {
							t.Fatalf("%s op %d WriteRun: %v", phase, i, err)
						}
						oracle[r.RunID] = &coldFuzzRunOracle{
							data:    r,
							loc:     loc,
							gen:     r.Generation,
							summary: r.Summary,
						}
						ids = append(ids, r.RunID)
					case roll < 42:
						// Batch write 2..4 small runs.
						n := 2 + rng.IntN(3)
						batch := make([]*cold.ColdRunData, n)
						for j := range batch {
							batch[j] = makeFuzzRun(false)
						}
						locs, err := st.WriteRunsBatch(batch)
						if err != nil {
							t.Fatalf("%s op %d WriteRunsBatch: %v", phase, i, err)
						}
						for j, r := range batch {
							oracle[r.RunID] = &coldFuzzRunOracle{
								data:    r,
								loc:     locs[j],
								gen:     r.Generation,
								summary: r.Summary,
							}
							ids = append(ids, r.RunID)
						}
					case roll < 58:
						// AppendDelta on an existing live run (normal or manifest).
						e := pickLive()
						if e == nil {
							continue
						}
						nextGen := e.gen + 1
						newMeta := rng.Bytes(192)
						stepID := fmt.Sprintf("delta-%d-%d", seq, nextGen)
						step := cold.ColdStep{
							ID:         stepID,
							Data:       rng.Bytes(512 + rng.IntN(4096)),
							StackIndex: uint16(len(e.data.Steps)),
							Flags:      uint16(nextGen & 0xF),
						}
						sum := newSummary(nextGen)
						newLoc, err := st.AppendDelta(e.loc, nextGen, newMeta, nil, []cold.ColdStep{step}, sum)
						if err != nil {
							t.Fatalf("%s op %d AppendDelta(%s, gen=%d): %v", phase, i, e.data.RunID, nextGen, err)
						}
						e.loc = newLoc
						e.gen = nextGen
						e.summary = sum
						e.data.Generation = nextGen
						e.data.MetaBytes = newMeta
						e.data.Summary = sum
						e.data.Steps = append(e.data.Steps, step)
						e.data.StackIDs = append(e.data.StackIDs, stepID)
					case roll < 74:
						// Delete a live run (queues tombstone).
						e := pickLive()
						if e == nil {
							continue
						}
						if _, _, err := st.DeleteRun(e.data.RunID, e.gen, e.loc); err != nil {
							t.Fatalf("%s op %d DeleteRun(%s): %v", phase, i, e.data.RunID, err)
						}
						e.deletedPending = true
					case roll < 84:
						// Flush tombstones durably.
						if _, err := st.FlushTombstones(); err != nil {
							t.Fatalf("%s op %d FlushTombstones: %v", phase, i, err)
						}
						for _, id := range ids {
							if e := oracle[id]; e != nil && e.deletedPending {
								e.deletedPending = false
								e.deletedDurable = true
							}
						}
					case roll < 91:
						// Seal active block (also flushes tombstones if any are written on seal).
						if err := st.SealActiveBlock(); err != nil {
							t.Fatalf("%s op %d SealActiveBlock: %v", phase, i, err)
						}
					case roll < 97:
						// Defrag an eligible sealed block.  defrag aborts while the block
						// has a manifest or delta of a run whose tombstone is pending.
						_, err := st.DefragOneBlock(defragCallbacks())
						if err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) && !errors.Is(err, cold.ErrDefragAborted) {
							t.Fatalf("%s op %d DefragOneBlock: %v", phase, i, err)
						}
					default:
						// Recycle freed jumbo blocks.
						if _, err := st.RecycleFreedBlocks(); err != nil {
							t.Fatalf("%s op %d RecycleFreedBlocks: %v", phase, i, err)
						}
					}
				}
			}

			verifyRecovered := func(st *cold.Store, rec *cold.RecoveredState, stage string) {
				t.Helper()
				seen := make(map[ulid.ULID]bool, len(rec.LiveRuns))
				for runID, rr := range rec.LiveRuns {
					seen[runID] = true
					e, ok := oracle[runID]
					if !ok {
						t.Fatalf("%s: recovered phantom run %s not in oracle", stage, runID)
					}
					if e.deletedDurable {
						t.Fatalf("%s: durably deleted run %s resurrected after crash", stage, runID)
					}
					if rr.Generation != e.gen {
						t.Fatalf("%s: run %s Generation=%d, want %d", stage, runID, rr.Generation, e.gen)
					}
					if rr.Summary != e.summary {
						t.Fatalf("%s: run %s Summary mismatch", stage, runID)
					}
					got, err := st.ReadRun(rr.Loc)
					if err != nil {
						t.Fatalf("%s: ReadRun(%s, loc=%v): %v", stage, runID, rr.Loc, err)
					}
					assertRunDataEqual(t, got, e.data)
					// Update oracle loc to recovered loc and clear pending delete if it survived.
					e.loc = rr.Loc
					e.deletedPending = false
				}
				for _, id := range ids {
					e := oracle[id]
					if seen[id] || e.deletedDurable {
						continue
					}
					if e.deletedPending {
						// Tombstone was persisted (e.g., during seal or defrag) before crash.
						e.deletedPending = false
						e.deletedDurable = true
						continue
					}
					t.Fatalf("%s: live durable run %s (gen=%d loc=%v) missing after crash recovery", stage, id, e.gen, e.loc)
				}
			}

			// Phase 1 -> Crash #1 -> Recover #1 -> Verify.
			st1, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("cold.Open initial: %v", err)
			}
			runPhase(st1, "p1", 30+rng.IntN(20))
			// Leave st1 unclosed and simulate abrupt power loss.
			fs.Crash(crashModes[rng.IntN(len(crashModes))])

			st2, rec1, err := recoverFresh(t, fs, clk)
			if err != nil {
				t.Fatalf("Recover #1: %v", err)
			}
			verifyRecovered(st2, rec1, "after-crash-1")

			// Phase 2 -> Crash #2 -> Recover #2 -> Verify.
			runPhase(st2, "p2", 30+rng.IntN(20))
			fs.Crash(crashModes[rng.IntN(len(crashModes))])

			st3, rec2, err := recoverFresh(t, fs, clk)
			if err != nil {
				t.Fatalf("Recover #2: %v", err)
			}
			verifyRecovered(st3, rec2, "after-crash-2")
		})
	}
}
