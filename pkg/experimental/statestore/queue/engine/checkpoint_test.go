package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestCheckpointDoesNotBlockForegroundCommits(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(501))
	coldFS := sim.NewSimFS(sim.NewRand(502))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     5,
		VShard:      5,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	ptr := perfTestPtr(1, 1, 1, 5, 5)
	now := clk.NowMS()
	for i := 0; i < 8; i++ {
		if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
			AtMS:    now,
			Payload: []byte("seed"),
		}); err != nil {
			t.Fatalf("seed Enqueue %d: %v", i, err)
		}
	}

	// Deterministic rendezvous: block WriteCheckpoint mid-fsync until foreground
	// Enqueue + ClaimBatch + AckLease ALL commit and complete!
	enteredCkpt := make(chan struct{})
	releaseCkpt := make(chan struct{})
	var once sync.Once
	sim.SetPointHook(func(point string) {
		if point == "coldqueue.checkpoint.before_commit_footer" {
			once.Do(func() {
				close(enteredCkpt)
				<-releaseCkpt
			})
		}
	})
	defer sim.SetPointHook(nil)

	ckptErrCh := make(chan error, 1)
	go func() {
		_, err := sh.FlushAndCheckpoint(ctx)
		ckptErrCh <- err
	}()

	select {
	case <-enteredCkpt:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WriteCheckpoint hook")
	}

	// Foreground Enqueue + ClaimBatch + AckLease MUST complete while checkpoint
	// is parked inside WriteCheckpoint (proving Table.cmu is NOT locked!).
	fgDone := make(chan error, 1)
	go func() {
		if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, 999),
			ItemID:  []byte("fg-during-ckpt"),
			AtMS:    now,
			Payload: []byte("fg-payload"),
		}); err != nil {
			fgDone <- fmt.Errorf("fg Enqueue: %w", err)
			return
		}
		cl, err := sh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5000})
		if err != nil || len(cl.Items) != 1 {
			fgDone <- fmt.Errorf("fg ClaimBatch: items=%d err=%v", len(cl.Items), err)
			return
		}
		if err := sh.Table().AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		}); err != nil {
			fgDone <- fmt.Errorf("fg AckLease: %w", err)
			return
		}
		fgDone <- nil
	}()

	select {
	case err := <-fgDone:
		close(releaseCkpt)
		if err != nil {
			t.Fatalf("foreground ops during checkpoint failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(releaseCkpt)
		t.Fatal("foreground Enqueue/ClaimBatch/AckLease DEADLOCKED on Table.cmu during WriteCheckpoint!")
	}

	if err := <-ckptErrCh; err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if st := sh.Table().Stats(); st.BacklogSize != 8 {
		t.Fatalf("expected BacklogSize=8 (8 seed + 1 fg - 1 acked), got %d", st.BacklogSize)
	}
}

func TestCheckpointSucceedsUnderContinuousLoad(t *testing.T) {
	ctx := context.Background()

	t.Run("table_spill_and_checkpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(701))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 16,
			MinKHot: 8,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		now := clk.NowMS()
		stopCh := make(chan struct{})
		errCh := make(chan error, 8)
		var wg sync.WaitGroup

		// 4 continuous producer/consumer workers with zero idle pauses.
		for w := 0; w < 4; w++ {
			w := w
			ptr := perfTestPtr(1, 1, 1, uint64(w+1), uint64(w+1))
			wg.Add(1)
			go func() {
				defer wg.Done()
				for seq := uint64(1); ; seq++ {
					select {
					case <-stopCh:
						return
					default:
					}
					if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						GroupID: makeGroupIDWithTS(now, uint64(w)*1_000_000+seq),
						ItemID:  []byte(fmt.Sprintf("w%d-item-%d", w, seq)),
						AtMS:    now,
						Payload: []byte("continuous-load-payload"),
					}); err != nil {
						errCh <- fmt.Errorf("worker %d Enqueue: %w", w, err)
						return
					}
					if seq%2 == 0 {
						cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
						if err != nil {
							errCh <- fmt.Errorf("worker %d ClaimBatch: %w", w, err)
							return
						}
						for _, it := range cl.Items {
							if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
								errCh <- fmt.Errorf("worker %d AckLease: %w", w, err)
								return
							}
						}
					}
				}
			}()
		}

		// Concurrently run SpillAndCheckpoint + cold.DefragStep every 20ms for at
		// least 300ms and at least 8 attempts (bounded by a 5s safety ceiling so
		// CPU saturation under -race never starves the test loop itself).
		var attempts, succeeded int
		var lastCkptLSN uint64
		var strictAdvances int
		start := time.Now()
		minDeadline := start.Add(300 * time.Millisecond)
		maxDeadline := start.Add(5 * time.Second)
		for (time.Now().Before(minDeadline) || attempts < 8) && time.Now().Before(maxDeadline) {
			time.Sleep(20 * time.Millisecond)
			attempts++
			ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().PersistedCommitLSN)
			if err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("SpillAndCheckpoint: %v", err)
			}
			if wrote {
				succeeded++
				if ckpt.CheckpointLSN > ckpt.PersistedCommitLSN {
					close(stopCh)
					wg.Wait()
					t.Fatalf("invariant violation: CheckpointLSN=%d > PersistedCommitLSN=%d",
						ckpt.CheckpointLSN, ckpt.PersistedCommitLSN)
				}
				if ckpt.CheckpointLSN > lastCkptLSN {
					strictAdvances++
					lastCkptLSN = ckpt.CheckpointLSN
				}
			}
			if _, err := cold.DefragStep(ctx, clk.NowMS(), tbl.makeWheelCopyCheck()); err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("DefragStep: %v", err)
			}
		}

		close(stopCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("foreground worker error: %v", err)
		}

		if succeeded < 5 {
			t.Fatalf("checkpoint starved under continuous load: succeeded=%d attempts=%d lastCkptLSN=%d",
				succeeded, attempts, lastCkptLSN)
		}
		if strictAdvances < 5 {
			t.Fatalf("checkpointLSN failed to strictly advance >= 5 times: advances=%d lastCkptLSN=%d",
				strictAdvances, lastCkptLSN)
		}
		if succeeded*5 < attempts*4 {
			t.Fatalf("checkpoint write rate too low under continuous load: succeeded=%d attempts=%d",
				succeeded, attempts)
		}
	})

	t.Run("shard_flush_reclaim_defrag", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(702))
		coldFS := sim.NewSimFS(sim.NewRand(703))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     11,
			VShard:      11,
			WAL:         w,
			WALCoord:    coord,
			Cold:        cold,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     16,
			MinKHot:     8,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		defer func() { _ = sh.Close() }()

		now := clk.NowMS()
		stopCh := make(chan struct{})
		errCh := make(chan error, 8)
		var wg sync.WaitGroup

		for worker := 0; worker < 4; worker++ {
			worker := worker
			ptr := perfTestPtr(2, 1, 1, uint64(worker+1), uint64(worker+1))
			wg.Add(1)
			go func() {
				defer wg.Done()
				tbl := sh.Table()
				for seq := uint64(1); ; seq++ {
					select {
					case <-stopCh:
						return
					default:
					}
					if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						GroupID: makeGroupIDWithTS(now, uint64(worker)*1_000_000+seq),
						ItemID:  []byte(fmt.Sprintf("sh-w%d-%d", worker, seq)),
						AtMS:    now,
						Payload: []byte("shard-continuous-payload"),
					}); err != nil {
						errCh <- fmt.Errorf("shard worker %d Enqueue: %w", worker, err)
						return
					}
					if seq%2 == 0 {
						cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 10_000})
						if err != nil {
							errCh <- fmt.Errorf("shard worker %d ClaimBatch: %w", worker, err)
							return
						}
						for _, it := range cl.Items {
							if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
								errCh <- fmt.Errorf("shard worker %d AckLease: %w", worker, err)
								return
							}
						}
					}
				}
			}()
		}

		var attempts int
		var lastCkptLSN uint64
		var strictAdvances int
		start := time.Now()
		minDeadline := start.Add(300 * time.Millisecond)
		maxDeadline := start.Add(5 * time.Second)
		for (time.Now().Before(minDeadline) || attempts < 8) && time.Now().Before(maxDeadline) {
			time.Sleep(20 * time.Millisecond)
			attempts++
			ckptLSN, err := sh.FlushAndCheckpoint(ctx)
			if err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("FlushAndCheckpoint: %v", err)
			}
			if ckptLSN > lastCkptLSN {
				strictAdvances++
				lastCkptLSN = ckptLSN
			}
			if err := sh.ReclaimWAL(ctx); err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("ReclaimWAL: %v", err)
			}
			if _, err := cold.DefragStep(ctx, clk.NowMS(), sh.Table().makeWheelCopyCheck()); err != nil {
				close(stopCh)
				wg.Wait()
				t.Fatalf("DefragStep: %v", err)
			}
		}

		close(stopCh)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("shard foreground worker error: %v", err)
		}

		if strictAdvances < 5 {
			t.Fatalf("Shard FlushAndCheckpoint starved under continuous load: advances=%d lastCkptLSN=%d",
				strictAdvances, lastCkptLSN)
		}
		safeLSN, ok := coord.EffectiveSafeLSN(11)
		if !ok || safeLSN <= 1 {
			t.Fatalf("ReclaimWAL failed to advance WAL safe LSN under load: ok=%v safeLSN=%d lastCkptLSN=%d",
				ok, safeLSN, lastCkptLSN)
		}
		if lastCkptLSN > sh.PersistedCommittedLSN() {
			t.Fatalf("invariant violation: lastCkptLSN=%d > PersistedCommittedLSN=%d",
				lastCkptLSN, sh.PersistedCommittedLSN())
		}
	})
}

func TestCheckpointDeterministicInterleavedCommit(t *testing.T) {
	ctx := context.Background()

	t.Run("persisted_interleaved_commit_succeeds", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(801))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 4,
			MinKHot: 2,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfTestPtr(1, 1, 1, 81, 81)
		now := clk.NowMS()
		for i := 0; i < 8; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: makeGroupIDWithTS(now, uint64(i+1)),
				ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
				AtMS:    now + int64(i),
				Payload: []byte("seed"),
			}); err != nil {
				t.Fatalf("seed Enqueue %d: %v", i, err)
			}
		}

		initialPersisted := tbl.Stats().PersistedCommitLSN
		var hookFired atomic.Bool
		var newEnqLSN atomic.Uint64
		var hookErr atomic.Value

		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.before_capture" && hookFired.CompareAndSwap(false, true) {
				resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: makeGroupIDWithTS(now, 999),
					ItemID:  []byte("interleaved-persisted"),
					AtMS:    now + 100,
					Payload: []byte("interleaved"),
				})
				if err != nil {
					hookErr.Store(err)
					return
				}
				newEnqLSN.Store(resp.LSN)
			}
		})
		defer sim.SetPointHook(nil)

		// Pass the stale pre-interleave initialPersisted, mimicking a caller
		// whose snapshot aged while foreground commits persisted new LSNs.
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, initialPersisted)
		if err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		if !hookFired.Load() {
			t.Fatal("expected queue.checkpoint.before_capture hook to fire")
		}
		if v := hookErr.Load(); v != nil {
			t.Fatalf("interleaved Enqueue failed: %v", v)
		}
		if !wrote {
			t.Fatalf("SpillAndCheckpoint spuriously aborted on interleaved persisted commit (initial=%d new=%d persisted=%d)",
				initialPersisted, newEnqLSN.Load(), tbl.Stats().PersistedCommitLSN)
		}
		if ckpt.CheckpointLSN < newEnqLSN.Load() {
			t.Fatalf("expected ckptLSN >= %d, got %d", newEnqLSN.Load(), ckpt.CheckpointLSN)
		}
		if curPersisted := tbl.Stats().PersistedCommitLSN; ckpt.CheckpointLSN > curPersisted {
			t.Fatalf("invariant violation: ckptLSN=%d > persistedCommitLSN=%d", ckpt.CheckpointLSN, curPersisted)
		}
		gotCkpt, ok := cold.LatestCheckpoint(1)
		if !ok || gotCkpt.CheckpointLSN != ckpt.CheckpointLSN {
			t.Fatalf("cold LatestCheckpoint mismatch: ok=%v got=%d want=%d", ok, gotCkpt.CheckpointLSN, ckpt.CheckpointLSN)
		}
	})

	t.Run("unpersisted_interleaved_commit_refused", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(802))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 4,
			MinKHot: 2,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfTestPtr(1, 1, 1, 82, 82)
		now := clk.NowMS()
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, 1),
			ItemID:  []byte("persisted-seed"),
			AtMS:    now,
			Payload: []byte("seed"),
		}); err != nil {
			t.Fatalf("seed Enqueue: %v", err)
		}
		persistedBefore := tbl.Stats().PersistedCommitLSN

		// Disable AutoPersist so the interleaved commit advances appliedLSN
		// WITHOUT advancing persistedCommitLSN!
		log.AutoPersist = false
		var hookFired atomic.Bool
		var hookErr atomic.Value
		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.before_capture" && hookFired.CompareAndSwap(false, true) {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: makeGroupIDWithTS(now, 2),
					ItemID:  []byte("unpersisted-interleaved"),
					AtMS:    now + 10,
					Payload: []byte("unpersisted"),
				}); err != nil {
					hookErr.Store(err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, persistedBefore)
		if err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		if !hookFired.Load() {
			t.Fatal("expected queue.checkpoint.before_capture hook to fire")
		}
		if v := hookErr.Load(); v != nil {
			t.Fatalf("interleaved unpersisted Enqueue failed: %v", v)
		}
		if wrote {
			t.Fatalf("NothingOutsideWALAbovePersistedCommit VIOLATED: wrote checkpoint at LSN=%d while persistedCommitLSN=%d",
				ckpt.CheckpointLSN, tbl.Stats().PersistedCommitLSN)
		}
		if got, ok := cold.LatestCheckpoint(1); ok && got.CheckpointLSN > persistedBefore {
			t.Fatalf("cold store published checkpoint LSN=%d > persistedCommitLSN=%d", got.CheckpointLSN, persistedBefore)
		}
	})
}

func TestConcurrentCancelAfterCheckpointCutDoesNotCorruptCheckpoint(t *testing.T) {
	ctx := context.Background()

	type cancelKind int
	const (
		cancelItem cancelKind = iota
		cancelPointer
		bulkCancel
	)

	runCase := func(t *testing.T, kind cancelKind, persistedCancel bool, flushBeforeCut bool) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coldFS := sim.NewSimFS(sim.NewRand(uint64(1001 + int(kind)*17)))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4096,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log,
			Clock:   clk,
			Cold:    cold,
			MaxKHot: 1,
			MinKHot: 1,
		})
		if err != nil {
			_ = cold.Close()
			t.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)

		now := clk.NowMS()
		ptr := perfTestPtr(1, 1, 1, 50, 50)
		gid := makeGroupIDWithTS(now, 42)
		payloadX := bytes.Repeat([]byte("X"), 1024)
		if flushBeforeCut {
			// Exceed SharedSlotPayloadCap (~64 KiB) so AppendFIFO allocates a
			// dedicated 0x10 block and populates jobFlagHasColdLoc immediately.
			payloadX = bytes.Repeat([]byte("X"), 65<<10)
		}

		// Enqueue 5 items (LSN 1..5, all persisted). With MaxKHot=1, items 2..5
		// spill to cold (including target item X at index 4 / LSN 5).
		var itemXHash queue.ItemKey
		var enqueuedIDs []string
		for i := 0; i < 5; i++ {
			id := fmt.Sprintf("p0-item-%d", i)
			enqueuedIDs = append(enqueuedIDs, id)
			pl := []byte(fmt.Sprintf("payload-%d", i))
			if i == 4 {
				pl = payloadX
			}
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(id),
				AtMS:    now + int64(i*10),
				Payload: pl,
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			if i == 4 {
				itemXHash = resp.ItemIDHash
			}
		}

		cutLSN := tbl.Stats().PersistedCommitLSN
		if cutLSN != 5 {
			t.Fatalf("expected persistedCommitLSN=5, got %d", cutLSN)
		}
		tbl.DrainAsyncSpills()
		if tbl.Stats().ColdItemCount < 4 {
			t.Fatalf("expected >=4 cold items before checkpoint, got %d", tbl.Stats().ColdItemCount)
		}
		if flushBeforeCut {
			// Flush cold blocks to disk before checkpoint cut so item X also
			// tests on-disk BlockTable.LiveItems protection (in addition to
			// unflushed RAM staging slab protection when flushBeforeCut==false).
			if err := cold.FlushUpTo(ctx, 1, cutLSN); err != nil {
				t.Fatalf("FlushUpTo(%d): %v", cutLSN, err)
			}
		}

		// Configure whether the interleaved LSN 6 cancel is persisted or unpersisted.
		log.AutoPersist = persistedCancel

		var hookFired atomic.Bool
		var hookErr atomic.Value
		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.after_capture" && hookFired.CompareAndSwap(false, true) {
				var err error
				switch kind {
				case cancelItem:
					err = tbl.CancelItem(ctx, queue.CancelItemReq{
						Pointer:    ptr,
						ItemIDHash: itemXHash,
						GroupID:    gid,
					})
				case cancelPointer:
					err = tbl.CancelPointer(ctx, ptr)
				case bulkCancel:
					err = tbl.BulkCancel(ctx, queue.BulkCancelReq{
						GroupScope: ptr.Scope.L4,
						StartMS:    now - 1000,
						EndMS:      now + 1000,
					})
				}
				if err != nil {
					hookErr.Store(err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		// Run SpillAndCheckpoint at LSN 5. Hook injects LSN 6 cancel right after
		// snap capture (while coldGateMu is locked and BEFORE FlushUpTo + WriteCheckpoint).
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, cutLSN)
		if err != nil {
			t.Fatalf("SpillAndCheckpoint: %v", err)
		}
		if !hookFired.Load() {
			t.Fatal("expected queue.checkpoint.after_capture hook to fire")
		}
		if v := hookErr.Load(); v != nil {
			t.Fatalf("interleaved cancel at after_capture failed: %v", v)
		}
		if !wrote || ckpt.CheckpointLSN != cutLSN {
			t.Fatalf("expected checkpoint at LSN=%d, got wrote=%v ckptLSN=%d", cutLSN, wrote, ckpt.CheckpointLSN)
		}

		if !persistedCancel {
			// Unpersisted LSN 6 cancel pointer/bulk drop MUST NOT have drained to cold store yet!
			if !tbl.hasPendingColdOps.Load() && kind != cancelItem {
				t.Fatalf("expected unpersisted LSN 6 cold op to remain queued in pendingColdOps")
			}
		} else {
			// Persisted LSN 6 cancel MUST have drained cleanly after WriteCheckpoint(5)!
			if tbl.hasPendingColdOps.Load() {
				t.Fatalf("expected persisted LSN 6 pendingColdOps to be drained after WriteCheckpoint")
			}
		}

		// Simulate abrupt power loss losing anything above the durable LSN-5
		// checkpoint (simulating failover where unpersisted LSN 6 is lost, or
		// recovery from LSN 1..5).
		_ = tbl.Close()
		coldFS.Crash(sim.PowerLossDropAll)

		cold2, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4096,
		})
		if err != nil {
			t.Fatalf("reopen coldqueue: %v", err)
		}
		defer func() { _ = cold2.Close() }()
		if err := cold2.Recover(ctx); err != nil {
			t.Fatalf("cold2.Recover: %v", err)
		}
		recCkpt, ok := cold2.LatestCheckpoint(1)
		if !ok || recCkpt.CheckpointLSN != cutLSN {
			t.Fatalf("recovered checkpoint mismatch: ok=%v lsn=%d want=%d", ok, recCkpt.CheckpointLSN, cutLSN)
		}

		log2 := NewLocalLog()
		tbl2, err := NewTable(TableOptions{
			VShard:  1,
			Log:     log2,
			Clock:   clk,
			Cold:    cold2,
			MaxKHot: 1,
			MinKHot: 1,
		})
		if err != nil {
			t.Fatalf("NewTable recovery: %v", err)
		}
		defer func() { _ = tbl2.Close() }()
		log2.BindTable(tbl2)

		if err := tbl2.RestoreFromCheckpoint(recCkpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}
		if st := tbl2.Stats(); st.BacklogSize != 5 {
			t.Fatalf("recovered BacklogSize=%d want 5", st.BacklogSize)
		}

		// Advance clock past all 5 items and verify EVERY item (including X)
		// is 100% claimable with intact payload!
		clk.Advance(time.Second)
		gotIDs := make(map[string][]byte)
		for {
			resp, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 8, LeaseTTLMS: 10_000})
			if err != nil {
				t.Fatalf("recovered ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				gotIDs[string(it.ItemID)] = bytes.Clone(it.Payload)
				if err := tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("recovered AckLease: %v", err)
				}
			}
		}
		if len(gotIDs) != len(enqueuedIDs) {
			t.Fatalf("recovered %d items, want %d (got=%v)", len(gotIDs), len(enqueuedIDs), gotIDs)
		}
		for i, id := range enqueuedIDs {
			pl, ok := gotIDs[id]
			if !ok {
				t.Fatalf("missing recovered item %q", id)
			}
			if i == 4 && !bytes.Equal(pl, payloadX) {
				t.Fatalf("item X payload corrupted after recovery: got len=%d want len=%d", len(pl), len(payloadX))
			}
		}
		if st := tbl2.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 {
			t.Fatalf("post-drain stats not empty: backlog=%d cold=%d", st.BacklogSize, st.ColdItemCount)
		}
	}

	t.Run("unpersisted_cancel_item_flushed_block", func(t *testing.T) {
		runCase(t, cancelItem, false, true)
	})
	t.Run("persisted_cancel_item_flushed_block", func(t *testing.T) {
		runCase(t, cancelItem, true, true)
	})
	t.Run("unpersisted_cancel_pointer_ram_slab", func(t *testing.T) {
		runCase(t, cancelPointer, false, false)
	})
	t.Run("persisted_cancel_pointer_ram_slab", func(t *testing.T) {
		runCase(t, cancelPointer, true, false)
	})
	t.Run("unpersisted_cancel_pointer_flushed_block", func(t *testing.T) {
		runCase(t, cancelPointer, false, true)
	})
	t.Run("persisted_cancel_pointer_flushed_block", func(t *testing.T) {
		runCase(t, cancelPointer, true, true)
	})
	t.Run("unpersisted_bulk_cancel_ram_slab", func(t *testing.T) {
		runCase(t, bulkCancel, false, false)
	})
	t.Run("persisted_bulk_cancel_flushed_block", func(t *testing.T) {
		runCase(t, bulkCancel, true, true)
	})
}

func TestShardFlushAndCheckpointClampsToDurableAndCommittedBound(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(1301))
	coldFS := sim.NewSimFS(sim.NewRand(1302))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()
	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     13,
		VShard:      13,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: false,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	now := clk.NowMS()
	ptr := perfTestPtr(1, 1, 1, 13, 13)
	for i := 0; i < 3; i++ {
		if _, err := sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("sh-bound-%d", i)),
			AtMS:    now + int64(i),
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	// Persist ONLY up to LSN 2 in wal.ckpt, while Table has appliedLSN=3 AND
	// artificially raise Table.persistedCommitLSN to 3 (simulating a stale or
	// direct Table.SetPersistedCommitLSN call above wal.PersistedCommittedLSN).
	if err := sh.PersistCommit(2); err != nil {
		t.Fatalf("PersistCommit(2): %v", err)
	}
	sh.Table().SetPersistedCommitLSN(3)

	// Shard.FlushAndCheckpoint MUST clamp to min(wal.PersistedCommittedLSN=2,
	// committedLSN=3, ShardDurableLSN=3) == 2, so applied=3 > 2 MUST NOT write
	// a checkpoint at LSN 3!
	ckptLSN, err := sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if ckptLSN > 2 {
		t.Fatalf("Shard.FlushAndCheckpoint violated durable/persisted bound: ckptLSN=%d > wal.PersistedCommittedLSN=2", ckptLSN)
	}
	if got, ok := cold.LatestCheckpoint(13); ok && got.CheckpointLSN > 2 {
		t.Fatalf("cold store published ckptLSN=%d > wal.PersistedCommittedLSN=2", got.CheckpointLSN)
	}

	// Once wal.ckpt persists LSN 3, FlushAndCheckpoint advances cleanly to 3.
	if err := sh.PersistCommit(3); err != nil {
		t.Fatalf("PersistCommit(3): %v", err)
	}
	ckptLSN, err = sh.FlushAndCheckpoint(ctx)
	if err != nil {
		t.Fatalf("FlushAndCheckpoint after PersistCommit(3): %v", err)
	}
	if ckptLSN != 3 {
		t.Fatalf("expected ckptLSN=3 after PersistCommit(3), got %d", ckptLSN)
	}
}

// ============================================================================
// 5. Checkpoint v1 bounds checking and malformed Explicit flag rejection
// ============================================================================

func TestCheckpointV1_BoundsAndMalformedRejection(t *testing.T) {
	base := ckptSnapshot{
		NextLeaseToken: 10,
	}
	raw := encodeCheckpointPayload(&base)
	// Sanity: valid empty v1 checkpoint decodes cleanly and encodes ckptVersion=1.
	if got := binary.LittleEndian.Uint16(raw[4:6]); got != ckptVersion || ckptVersion != 1 {
		t.Fatalf("unexpected checkpoint version: header=%d const=%d want 1", got, ckptVersion)
	}
	if _, err := decodeCheckpointPayload(raw); err != nil {
		t.Fatalf("decode valid base: %v", err)
	}

	// 0. Reject unsupported checkpoint version.
	badVer := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint16(badVer[4:6], 99)
	if _, err := decodeCheckpointPayload(badVer); err == nil {
		t.Fatalf("expected error on unsupported checkpoint version")
	}

	// Fixed empty trailer after TrackedRuns count:
	// EvictedCold(24) + ShallowCount(4) + CutID(16) + EvictedReadyShallow(32) + PendingFinalizesCount(4) = 80 bytes.
	const evictedRunTrailerLen = 6*8 + 16
	const emptyTrailerLen = 24 + 4 + 16 + 32 + 4 + evictedRunTrailerLen

	// 1. Corrupt SeenEntries count (before ScopePrioCount(4) + PausedCount(4) + TrackedRunsCount(4) + emptyTrailerLen).
	corruptSeen := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptSeen[len(corruptSeen)-emptyTrailerLen-16:len(corruptSeen)-emptyTrailerLen-12], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptSeen); err == nil {
		t.Fatalf("expected error on huge SeenEntries count")
	}

	// 2. Corrupt ScopePriorities count.
	corruptPrio := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptPrio[len(corruptPrio)-emptyTrailerLen-12:len(corruptPrio)-emptyTrailerLen-8], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptPrio); err == nil {
		t.Fatalf("expected error on huge ScopePriorities count")
	}

	// 3. Corrupt PausedScopes count.
	corruptPaused := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptPaused[len(corruptPaused)-emptyTrailerLen-8:len(corruptPaused)-emptyTrailerLen-4], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptPaused); err == nil {
		t.Fatalf("expected error on huge PausedScopes count")
	}

	// 3b. Corrupt TrackedRuns count.
	corruptRuns := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptRuns[len(corruptRuns)-emptyTrailerLen-4:len(corruptRuns)-emptyTrailerLen], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptRuns); err == nil {
		t.Fatalf("expected error on huge TrackedRuns count")
	}

	// 3c. Corrupt PendingFinalizes count.
	corruptPF := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(corruptPF[len(corruptPF)-evictedRunTrailerLen-4:len(corruptPF)-evictedRunTrailerLen], 0x7fffffff)
	if _, err := decodeCheckpointPayload(corruptPF); err == nil {
		t.Fatalf("expected error on huge PendingFinalizes count")
	}

	// 4. Reject Explicit byte > 1 in ScopePriorities.
	withPrio := base
	withPrio.ScopePriorities = []ckptScopePriority{{
		Level:    queue.ScopeLevelL4,
		ScopeID:  makeScopeID(7),
		Priority: 100,
		Version:  1,
		Explicit: true,
	}}
	rawPrio := encodeCheckpointPayload(&withPrio)
	// Layout before emptyTrailerLen: Level(1)+Priority(2)+Version(8)+Explicit(1)+ScopeID(16) + PausedCount(4) + TrackedRunsCount(4).
	expIdx := len(rawPrio) - emptyTrailerLen - 8 - 16 - 1
	if rawPrio[expIdx] != 1 {
		t.Fatalf("unexpected Explicit byte offset: got %d, want 1", rawPrio[expIdx])
	}
	rawPrio[expIdx] = 2
	if _, err := decodeCheckpointPayload(rawPrio); err == nil {
		t.Fatalf("expected error on ScopePriority Explicit=2")
	}
}
