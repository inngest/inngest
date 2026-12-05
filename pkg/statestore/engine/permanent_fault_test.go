package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func TestEngineCloseUnderPermanentFaults(t *testing.T) {
	cases := []struct {
		name     string
		faultErr error
	}{
		{
			name:     "EIO_AllStoresAndStalledDefrag",
			faultErr: sim.ErrInjectedIO,
		},
		{
			name:     "ENOSPC_AllStoresAndStalledDefrag",
			faultErr: sim.ErrNoSpace,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_760_500_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(uint64(9600 + idx*10 + 1)))
			coldFS := sim.NewSimFS(sim.NewRand(uint64(9600 + idx*10 + 2)))
			auxFS := sim.NewSimFS(sim.NewRand(uint64(9600 + idx*10 + 3)))

			eng, err := New(
				WithClock(clk),
				WithShardID(1),
				WithArenaBytes(4<<20),
				WithMaxRuns(256),
				WithAuxMaxEntries(512),
				WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048)),
				WithColdStore(
					coldFS,
					cold.WithClock(clk),
					cold.WithSyncIO(true),
					// 1 byte/sec stalls paceDefrag on SimClock until Engine.Close
					// signals the cold store to abort defrag pacing.
					cold.WithDefragMaxBytesPerSec(1),
				),
				WithAuxSpillStore(auxFS),
				WithBackgroundMaintenance(40*time.Millisecond),
				WithFlushAge(10*time.Millisecond),
				WithAuxSpillAge(10*time.Millisecond),
				WithKeyTTL(24*time.Hour),
				WithClaimTTL(24*time.Hour),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			// 1. Create a sparse sealed cold block (1 live run, 3 deleted runs) so
			// background maintenance enters DefragStep -> paceDefrag.
			coldIDs := make([]ulid.ULID, 4)
			for i := range coldIDs {
				coldIDs[i] = makeFenceTestRunID(uint64(100 + i))
				if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(coldIDs[i], fmt.Sprintf("defrag-k-%d", i))); err != nil {
					t.Fatalf("CreateRecord(cold %d): %v", i, err)
				}
				if _, err := engAppendItem(ctx, eng, coldIDs[i], "s1", bytes.Repeat([]byte(`"cold-data"`), 96), 0); err != nil {
					t.Fatalf("AppendItem(cold %d): %v", i, err)
				}
				if err := eng.FlushRun(coldIDs[i]); err != nil {
					t.Fatalf("FlushRun(cold %d): %v", i, err)
				}
			}
			entLive, found := eng.index.Lookup(coldIDs[0])
			if !found || entLive.ColdLoc == 0 {
				t.Fatalf("expected live cold run, got found=%v ent=%+v", found, entLive)
			}
			targetBlockID := cold.ColdLoc(entLive.ColdLoc).BlockID()

			if err := eng.SealActiveColdBlock(); err != nil {
				t.Fatalf("SealActiveColdBlock: %v", err)
			}
			for i := 1; i < len(coldIDs); i++ {
				if err := engDelete(ctx, eng, coldIDs[i]); err != nil {
					t.Fatalf("Delete(cold %d): %v", i, err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones(seed): %v", err)
			}

			// 2. Create another cold run and delete it WITHOUT flushing tombstones
			// so pending cold tombstones remain queued when faults arm.
			pendingTombID := makeFenceTestRunID(200)
			if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(pendingTombID, "pending-tomb-k")); err != nil {
				t.Fatalf("CreateRecord(pendingTomb): %v", err)
			}
			if err := eng.FlushRun(pendingTombID); err != nil {
				t.Fatalf("FlushRun(pendingTomb): %v", err)
			}
			if err := engDelete(ctx, eng, pendingTombID); err != nil {
				t.Fatalf("Delete(pendingTomb): %v", err)
			}

			// 3. Create hot runs, local keys, and claims ready for cold flush and aux spill.
			hotIDs := make([]ulid.ULID, 4)
			for i := range hotIDs {
				hotIDs[i] = makeFenceTestRunID(uint64(300 + i))
				if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(hotIDs[i], fmt.Sprintf("hot-k-%d", i))); err != nil {
					t.Fatalf("CreateRecord(hot %d): %v", i, err)
				}
				if _, err := engAppendItem(ctx, eng, hotIDs[i], "s1", bytes.Repeat([]byte(`"hot-step"`), 64), 0); err != nil {
					t.Fatalf("AppendItem(hot %d): %v", i, err)
				}
				if _, _, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(hotIDs[i], fmt.Sprintf("claim-%d", i))); err != nil {
					t.Fatalf("AcquireLease(hot %d): %v", i, err)
				}
			}
			if err := eng.FlushWAL(); err != nil {
				t.Fatalf("FlushWAL: %v", err)
			}

			// Advance SimClock once so background maintenance enters DefragStep -> paceDefrag.
			// Do not advance SimClock again so paceDefrag blocks until Engine.Close signals closing.
			clk.Advance(50 * time.Millisecond)

			deadline := time.Now().Add(2 * time.Second)
			defragEntered := false
			for time.Now().Before(deadline) {
				if meta, ok := eng.cold.BlockMetaCopy(targetBlockID); ok && meta.State == cold.BlockDefragging {
					defragEntered = true
					break
				}
				time.Sleep(time.Millisecond)
			}
			if !defragEntered {
				t.Fatalf("timed out waiting for background maintenance DefragStep to enter BlockDefragging on block %d", targetBlockID)
			}
			time.Sleep(15 * time.Millisecond)

			// Arm sticky permanent write + sync errors on WAL, cold, and aux FileStores.
			// NEVER call ClearFaults() before Engine.Close()!
			walFS.InjectPermanentWriteError(tc.faultErr)
			walFS.InjectPermanentSyncError(tc.faultErr)
			coldFS.InjectPermanentWriteError(tc.faultErr)
			coldFS.InjectPermanentSyncError(tc.faultErr)
			auxFS.InjectPermanentWriteError(tc.faultErr)
			auxFS.InjectPermanentSyncError(tc.faultErr)

			// Trigger active cold flush, aux spill, cold tombstone flush, defrag, and
			// WAL writes concurrently while permanent faults are armed.
			stopWorkers := make(chan struct{})
			var seenFault atomic.Int32
			var workersWG sync.WaitGroup

			launch := func(fn func(iter int) error) {
				workersWG.Add(1)
				go func() {
					defer workersWG.Done()
					for iter := 0; ; iter++ {
						select {
						case <-stopWorkers:
							return
						default:
						}
						if err := fn(iter); err != nil {
							seenFault.Add(1)
							if errors.Is(err, ErrEngineClosed) {
								return
							}
						}
					}
				}()
			}

			// Cold flush worker.
			launch(func(iter int) error {
				if iter%2 == 0 {
					return eng.FlushRun(hotIDs[iter%len(hotIDs)])
				}
				_, err := eng.FlushAgedRuns()
				return err
			})
			// Aux spill worker.
			launch(func(_ int) error {
				_, _, err := eng.SpillAux()
				return err
			})
			// Cold tombstone flush worker.
			launch(func(_ int) error {
				return eng.FlushTombstones()
			})
			// Defrag worker.
			launch(func(_ int) error {
				_, err := eng.DefragStep()
				return err
			})
			// WAL write / reclaim worker.
			launch(func(iter int) error {
				if iter%2 == 0 {
					id := makeFenceTestRunID(uint64(10000 + iter))
					_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, fmt.Sprintf("fault-k-%d", iter)))
					return err
				}
				_, err := eng.ReclaimWAL(0)
				return err
			})

			// Wait until workers actively observe the permanent faults.
			deadline = time.Now().Add(2 * time.Second)
			for seenFault.Load() < 3 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if seenFault.Load() == 0 {
				close(stopWorkers)
				workersWG.Wait()
				t.Fatal("engine workers never observed injected permanent fault before Close")
			}

			// Call Engine.Close() while permanent faults remain armed on all stores.
			closeDone := make(chan struct{})
			go func() {
				_ = eng.Close()
				close(closeDone)
			}()

			select {
			case <-closeDone:
				// Any returned error from failed flush/halt is acceptable;
				// the invariant is timely completion with zero deadlock or panic.
			case <-time.After(5 * time.Second):
				close(stopWorkers)
				t.Fatalf("Engine.Close() deadlocked under permanent %v faults", tc.faultErr)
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
				t.Fatal("concurrent engine workers failed to unblock after Engine.Close()")
			}

			// Second Close must remain idempotent and non-blocking while faults stay armed.
			secondClose := make(chan error, 1)
			go func() {
				secondClose <- eng.Close()
			}()
			select {
			case err := <-secondClose:
				if err != nil {
					t.Fatalf("second Engine.Close() returned error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("second Engine.Close() deadlocked under permanent faults")
			}

			if open := walFS.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked walFS handles after Engine.Close(): got %d, want 0", open)
			}
			if open := coldFS.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked coldFS handles after Engine.Close(): got %d, want 0", open)
			}
			if open := auxFS.Stats().OpenHandles; open != 0 {
				t.Fatalf("leaked auxFS handles after Engine.Close(): got %d, want 0", open)
			}
		})
	}
}
