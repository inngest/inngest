package wal_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestPerShardLSN_ConcurrentShardsAndReplayRange(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7001))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(4096),
		wal.WithLZ4(true),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	if !w.PerShardLSN() {
		t.Fatalf("expected PerShardLSN() == true")
	}

	const (
		numShards = 8
		perShard  = 40
	)

	var wg sync.WaitGroup
	errs := make(chan error, numShards)
	for s := 0; s < numShards; s++ {
		shardID := uint32(s + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 1; i <= perShard; i++ {
				rec := wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: shardID,
					Term:    1,
					Payload: []byte(fmt.Sprintf("shard-%d-rec-%03d-%s", shardID, i, bytes.Repeat([]byte("x"), 64))),
				}
				// Half the shards use caller-assigned independent LSNs starting at 100;
				// the other half rely on WAL auto-assignment (1..perShard).
				if shardID%2 == 0 {
					rec.LSN = uint64(100 + i)
				}
				lsn, err := w.Append(rec)
				if err != nil {
					errs <- fmt.Errorf("shard %d rec %d: %w", shardID, i, err)
					return
				}
				wantLSN := uint64(i)
				if shardID%2 == 0 {
					wantLSN = uint64(100 + i)
				}
				if lsn != wantLSN {
					errs <- fmt.Errorf("shard %d rec %d: got lsn %d, want %d", shardID, i, lsn, wantLSN)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Verify non-monotonic LSN per shard is rejected while another shard with lower LSN succeeds.
	_, err = w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 2,
		Term:    1,
		LSN:     100 + perShard,
		Payload: []byte("dup"),
	})
	if !errors.Is(err, wal.ErrNonMonotonicLSN) {
		t.Fatalf("expected ErrNonMonotonicLSN for duplicate shard LSN, got %v", err)
	}

	// Shard 99 with LSN 1 must still succeed even though other shards are at LSN 140.
	if lsn, err := w.Append(wal.Record{
		Type:    wal.RecCreateRun,
		ShardID: 99,
		Term:    1,
		LSN:     1,
		Payload: []byte("new-shard"),
	}); err != nil || lsn != 1 {
		t.Fatalf("append shard 99 LSN 1: lsn=%d err=%v", lsn, err)
	}

	// Check getters and ReplayShardRange before and after reopen.
	verify := func(cur *wal.WAL) {
		t.Helper()
		for s := 0; s < numShards; s++ {
			shardID := uint32(s + 1)
			wantLast := uint64(perShard)
			fromLSN := uint64(10)
			maxLSN := uint64(25)
			if shardID%2 == 0 {
				wantLast = uint64(100 + perShard)
				fromLSN = 110
				maxLSN = 125
			}
			if got := cur.ShardDurableLSN(shardID); got != wantLast {
				t.Fatalf("shard %d ShardDurableLSN=%d, want %d", shardID, got, wantLast)
			}
			if got := cur.ShardStagedLSN(shardID); got != wantLast {
				t.Fatalf("shard %d ShardStagedLSN=%d, want %d", shardID, got, wantLast)
			}
			st, ok := cur.ShardStateByID(shardID)
			if !ok || st.DurableLSN != wantLast || st.LastTerm != 1 || st.PrefixHash == 0 {
				t.Fatalf("shard %d ShardStateByID=%+v ok=%v", shardID, st, ok)
			}

			var replayed []uint64
			if err := cur.ReplayShardRange(shardID, fromLSN, maxLSN, func(r wal.Record) error {
				if r.ShardID != shardID {
					t.Fatalf("wrong shard %d in ReplayShardRange(%d)", r.ShardID, shardID)
				}
				replayed = append(replayed, r.LSN)
				return nil
			}); err != nil {
				t.Fatalf("ReplayShardRange shard %d: %v", shardID, err)
			}
			if len(replayed) != int(maxLSN-fromLSN+1) {
				t.Fatalf("shard %d replayed %d records, want %d", shardID, len(replayed), maxLSN-fromLSN+1)
			}
			for i, gotLSN := range replayed {
				if gotLSN != fromLSN+uint64(i) {
					t.Fatalf("shard %d idx %d: got lsn %d, want %d", shardID, i, gotLSN, fromLSN+uint64(i))
				}
			}
		}
	}

	verify(w)
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	verify(w2)
}

func TestPerShardLSN_ShardResetIgnoresPreResetRecordsAndReclaims(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7002))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(2048),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write stale pre-deposition records for shard 1 (LSN 1..30) and unrelated shard 2 (LSN 1..15)
	// spanning multiple sealed segments.
	for i := 1; i <= 30; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    3,
			Payload: []byte(fmt.Sprintf("stale-shard1-%03d-%s", i, bytes.Repeat([]byte("a"), 128))),
		}); err != nil {
			t.Fatalf("append shard 1 %d: %v", i, err)
		}
		if i <= 15 {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte(fmt.Sprintf("live-shard2-%03d-%s", i, bytes.Repeat([]byte("b"), 128))),
			}); err != nil {
				t.Fatalf("append shard 2 %d: %v", i, err)
			}
		}
	}

	// Deposed shard 1 resets to a cold snapshot at term 4, LSN 10, with custom prefix hash.
	const resetHash uint64 = 0xCAFEBABE12345678
	if err := w.AppendShardReset(1, 4, 10, resetHash); err != nil {
		t.Fatalf("AppendShardReset: %v", err)
	}
	st, ok := w.ShardStateByID(1)
	if !ok || st.LastTerm != 4 || st.DurableLSN != 10 || st.PrefixHash != resetHash {
		t.Fatalf("unexpected shard 1 state after reset: %+v ok=%v", st, ok)
	}

	// Append post-reset records for shard 1 (LSN 11..15) and seal segment so
	// reset itself lands in a sealed segment too.
	for i := 11; i <= 15; i++ {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    4,
			Payload: []byte(fmt.Sprintf("post-reset-%d", i)),
		})
		if err != nil {
			t.Fatalf("append post-reset %d: %v", i, err)
		}
		if lsn != uint64(i) {
			t.Fatalf("got post-reset lsn %d, want %d", lsn, i)
		}
	}
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	// Verify ReplayShard for shard 1 from LSN 1 returns ONLY post-reset records 11..15
	// and never resurrects stale pre-reset records 1..30!
	checkReplay := func(cur *wal.WAL, label string) {
		t.Helper()
		var got []string
		if err := cur.ReplayShard(1, 1, func(r wal.Record) error {
			got = append(got, fmt.Sprintf("%d:%s", r.LSN, string(r.Payload)))
			return nil
		}); err != nil {
			t.Fatalf("%s ReplayShard(1): %v", label, err)
		}
		if len(got) != 5 {
			t.Fatalf("%s shard 1 replayed %d records (%v), want 5 post-reset records", label, len(got), got)
		}
		for i := 0; i < 5; i++ {
			want := fmt.Sprintf("%d:post-reset-%d", 11+i, 11+i)
			if got[i] != want {
				t.Fatalf("%s idx %d: got %q, want %q", label, i, got[i], want)
			}
		}
		// Shard 2 must remain completely intact (LSN 1..15).
		var s2Count int
		if err := cur.ReplayShard(2, 1, func(r wal.Record) error {
			s2Count++
			return nil
		}); err != nil {
			t.Fatalf("%s ReplayShard(2): %v", label, err)
		}
		if s2Count != 15 {
			t.Fatalf("%s shard 2 replayed %d records, want 15", label, s2Count)
		}
	}

	checkReplay(w, "before-reopen")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify sealed segment with RecShardReset recovers exact post-reset state.
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if st2, ok := w2.ShardStateByID(1); !ok || st2.DurableLSN != 15 || st2.LastTerm != 4 {
		t.Fatalf("reopened shard 1 state=%+v ok=%v, want DurableLSN=15 LastTerm=4", st2, ok)
	}
	checkReplay(w2, "after-reopen")

	// Pre-reset segments had shard 1 LSN up to 30, while shard 1's checkpoint is now 16 (< 30).
	// Reclaim MUST still be able to reclaim segments strictly older than the reset segment!
	reclaimed, err := w2.Reclaim(func(shardID uint32) uint64 {
		if shardID == 1 {
			return 16
		}
		return 100
	}, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected pre-reset segments to be reclaimed even though pre-reset MaxLSN(30) >= ckpt(16)")
	}

	// Test clean wipe reset to (term=0, newLSN=0, prefixHash=0).
	if err := w2.AppendShardReset(1, 0, 0, 0); err != nil {
		t.Fatalf("AppendShardReset(0,0,0): %v", err)
	}
	if st3, ok := w2.ShardStateByID(1); !ok || st3.LastTerm != 0 || st3.DurableLSN != 0 || st3.PrefixHash != 0 {
		t.Fatalf("after clean wipe state=%+v ok=%v", st3, ok)
	}
	if lsn, err := w2.Append(wal.Record{Type: wal.RecCreateRun, ShardID: 1, Term: 1, Payload: []byte("fresh")}); err != nil || lsn != 1 {
		t.Fatalf("append after clean wipe: lsn=%d err=%v", lsn, err)
	}
}

func TestPerShardLSN_CrashRecoverySimFS(t *testing.T) {
	rng := sim.NewRand(7003)
	fs := sim.NewSimFS(rng)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	durable := make(map[uint32]uint64)
	terms := map[uint32]uint64{1: 1, 2: 1, 3: 1, 4: 1}
	for round := 0; round < 30; round++ {
		shardID := uint32((round % 4) + 1)
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shardID,
			Term:    terms[shardID],
			Payload: bytes.Repeat([]byte{byte(round)}, 256),
		})
		if err != nil {
			t.Fatalf("round %d append: %v", round, err)
		}
		durable[shardID] = lsn
		if round == 14 {
			if err := w.AppendShardReset(1, 2, 2, 0xABCD); err != nil {
				t.Fatalf("reset: %v", err)
			}
			durable[1] = 2
			terms[1] = 2
		}
	}

	// Simulate sudden power loss before Close() by crashing SimFS in-place.
	fs.Crash(sim.PowerLossDropAll)
	_ = w.Close()

	rec, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(2048))
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = rec.Close() }()

	for sid, wantLSN := range durable {
		if got := rec.ShardDurableLSN(sid); got != wantLSN {
			t.Fatalf("shard %d recovered DurableLSN=%d, want %d", sid, got, wantLSN)
		}
	}
}

func TestNodeWALCoordinator_ReclaimSafetyAndAutoSync(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7004))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(1024),
		wal.WithWALDelay(50*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	coord.RegisterShard(1)
	coord.RegisterShard(2)
	// Shard 3 is intentionally NOT registered to test unmounted-shard protection.

	// Verify AutoSync behavior under T_wal > 0.
	coord.SetShardAutoSync(1, true)
	if !coord.IsAutoSync(1) || coord.IsAutoSync(2) || coord.AutoSyncCount() != 1 {
		t.Fatalf("unexpected auto-sync state: s1=%v s2=%v cnt=%d", coord.IsAutoSync(1), coord.IsAutoSync(2), coord.AutoSyncCount())
	}
	if coord.EffectiveWALDelay(1) != 0 || coord.EffectiveWALDelay(2) != 50*time.Millisecond {
		t.Fatalf("unexpected EffectiveWALDelay: s1=%v s2=%v", coord.EffectiveWALDelay(1), coord.EffectiveWALDelay(2))
	}

	// Write a buffered record on RF>=2 shard 2 (should remain staged, not yet durable).
	sa2, err := w.AppendStagedSync(wal.Record{
		Type:    wal.RecCreateRun,
		ShardID: 2,
		Term:    1,
		Payload: bytes.Repeat([]byte("2"), 400),
	}, coord.IsAutoSync(2))
	if err != nil {
		t.Fatalf("AppendStagedSync shard 2: %v", err)
	}
	if err := w.WaitDurable(sa2); err != nil {
		t.Fatalf("WaitDurable shard 2: %v", err)
	}
	if w.ShardDurableLSN(2) != 0 || w.ShardStagedLSN(2) != 1 {
		t.Fatalf("expected shard 2 to remain buffered under T_wal>0: durable=%d staged=%d", w.ShardDurableLSN(2), w.ShardStagedLSN(2))
	}

	// Write an auto-sync record on RF=1 shard 1 (forceSync=true flushes immediately!).
	sa1, err := w.AppendStagedSync(wal.Record{
		Type:    wal.RecCreateRun,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("1"), 400),
	}, coord.IsAutoSync(1))
	if err != nil {
		t.Fatalf("AppendStagedSync shard 1: %v", err)
	}
	if err := w.WaitDurable(sa1); err != nil {
		t.Fatalf("WaitDurable shard 1: %v", err)
	}
	if w.ShardDurableLSN(1) != 1 {
		t.Fatalf("expected shard 1 to be immediately durable in auto-sync mode, got %d", w.ShardDurableLSN(1))
	}

	// Write records on unregistered shard 3 and seal segment 1.
	if _, err := w.AppendSync(wal.Record{
		Type:    wal.RecCreateRun,
		ShardID: 3,
		Term:    1,
		Payload: bytes.Repeat([]byte("3"), 400),
	}); err != nil {
		t.Fatalf("AppendSync shard 3: %v", err)
	}
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if w.Stats().SealedSegments == 0 {
		t.Fatalf("expected at least 1 sealed segment")
	}

	// 1. Neither shard 1 nor shard 2 is checkpointed -> 0 segments reclaimed.
	if n, err := coord.Reclaim(0); err != nil || n != 0 {
		t.Fatalf("uncheckpointed reclaim: n=%d err=%v", n, err)
	}

	// 2. Checkpoint shards 1 and 2, but shard 3 is unmounted -> STILL 0 segments reclaimed!
	coord.UpdateCheckpoint(1, 100)
	coord.UpdateCheckpoint(2, 100)
	if n, err := coord.Reclaim(0); err != nil || n != 0 {
		t.Fatalf("unmounted shard 3 should pin segment: n=%d err=%v", n, err)
	}

	// 3. Pin shard 1 at LSN 1 (and add a second pin at LSN 5 -> min is 1), and forget shard 3.
	unpin1 := coord.PinShard(1, 1)
	unpin2 := coord.PinShard(1, 5)
	coord.ForgetShard(3)
	if safe, ok := coord.EffectiveSafeLSN(1); !ok || safe != 1 {
		t.Fatalf("EffectiveSafeLSN(1)=%d ok=%v, want 1", safe, ok)
	}
	if n, err := coord.Reclaim(0); err != nil || n != 0 {
		t.Fatalf("pinned shard 1 should prevent reclaim: n=%d err=%v", n, err)
	}

	// Release first pin (LSN 1); second pin (LSN 5) allows reclaiming LSN 1!
	unpin1()
	unpin1() // idempotent
	if safe, ok := coord.EffectiveSafeLSN(1); !ok || safe != 5 {
		t.Fatalf("EffectiveSafeLSN(1)=%d ok=%v, want 5", safe, ok)
	}
	unpin2()

	n, err := coord.Reclaim(0)
	if err != nil {
		t.Fatalf("Reclaim after unpin + forget: %v", err)
	}
	if n == 0 {
		t.Fatalf("expected sealed segment(s) to be reclaimed after unpinning and forgetting shard 3")
	}
	if w.Checkpoint(1) == 0 || w.Checkpoint(2) == 0 {
		t.Fatalf("expected wal.ckpt to be persisted for shards 1 and 2: s1=%d s2=%d", w.Checkpoint(1), w.Checkpoint(2))
	}
}

func TestDrainLimiter_DeterministicPacingWithSimClock(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	// 100 MiB/s -> burst is 10 MiB.
	const rate int64 = 100 << 20
	limiter := wal.NewDrainLimiter(rate, clk)

	start := clk.MonoNow()
	// First 10 MiB consumes burst immediately (0 wait).
	if err := limiter.Wait(context.Background(), 10<<20); err != nil {
		t.Fatalf("initial burst Wait: %v", err)
	}
	if elapsed := clk.MonoNow() - start; elapsed != 0 {
		t.Fatalf("expected 0 elapsed for initial burst, got %v", elapsed)
	}

	// Next 50 MiB must sleep exactly 500ms on SimClock.
	done := make(chan error, 1)
	go func() {
		done <- limiter.Wait(context.Background(), 50<<20)
	}()

	// Wait briefly until goroutine registers its timer on SimClock, then advance in steps.
	for i := 0; i < 10; i++ {
		select {
		case err := <-done:
			if i < 4 {
				t.Fatalf("Wait returned too early at step %d: %v", i, err)
			}
			goto finished
		default:
			time.Sleep(2 * time.Millisecond)
			clk.Advance(100 * time.Millisecond)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("Wait: %v", err)
	}
finished:
	if elapsed := clk.MonoNow() - start; elapsed < 500*time.Millisecond {
		t.Fatalf("expected at least 500ms simulated elapsed, got %v", elapsed)
	}

	// Context cancellation unblocks immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := limiter.Wait(ctx, 50<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestSameSegmentShardReset_ReclaimAndSealedMaxLSN(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7010))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// Use a large segment size so pre-reset records 1..200, RecShardReset(10),
	// and post-reset records 11..12 all land in the exact same segment.
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for i := 1; i <= 200; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("pre-%d", i)),
		}); err != nil {
			t.Fatalf("append pre %d: %v", i, err)
		}
	}

	if err := w.AppendShardReset(1, 2, 10, 0x12345678); err != nil {
		t.Fatalf("AppendShardReset: %v", err)
	}
	for i := 11; i <= 12; i++ {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			Payload: []byte(fmt.Sprintf("post-%d", i)),
		})
		if err != nil || lsn != uint64(i) {
			t.Fatalf("append post %d: lsn=%d err=%v", i, lsn, err)
		}
	}
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	// Live ShardSealedMaxLSN must reflect post-reset max (12), not pre-reset 200.
	if got := w.ShardSealedMaxLSN(1); got != 12 {
		t.Fatalf("live ShardSealedMaxLSN(1)=%d, want 12", got)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify sealed segment recovery also rebuilds post-reset spans.
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if got := w2.ShardSealedMaxLSN(1); got != 12 {
		t.Fatalf("reopened ShardSealedMaxLSN(1)=%d, want 12", got)
	}

	// Reclaim with checkpoint 13 (post-reset durable+1) must reclaim the segment
	// instead of staying pinned by pre-reset LSN 200.
	reclaimed, err := w2.Reclaim(func(shardID uint32) uint64 {
		if shardID == 1 {
			return 13
		}
		return 0
	}, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed != 1 {
		t.Fatalf("reclaimed=%d, want 1", reclaimed)
	}
}

func TestAppendShardReset_StaleCheckpointCrashRecovery(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7011))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for i := 1; i <= 100; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("old-%d", i)),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if err := w.SetCheckpoint(1, 100); err != nil {
		t.Fatalf("SetCheckpoint(100): %v", err)
	}

	// Snapshot the stale wal.ckpt (checkpoint=100) before AppendShardReset so we
	// can inject a crash where RecShardReset + post-reset records synced to the
	// segment while wal.ckpt remained stale on disk.
	ckptFile, err := fs.Open("wal.ckpt")
	if err != nil {
		t.Fatalf("open wal.ckpt: %v", err)
	}
	ckptSize, err := ckptFile.Size()
	if err != nil {
		t.Fatalf("stat wal.ckpt: %v", err)
	}
	staleCkpt := make([]byte, ckptSize)
	if _, err := ckptFile.Pread(staleCkpt, 0); err != nil {
		t.Fatalf("read wal.ckpt: %v", err)
	}
	_ = ckptFile.Close()

	if err := w.AppendShardReset(1, 2, 10, 0xCAFE); err != nil {
		t.Fatalf("AppendShardReset: %v", err)
	}
	for i := 11; i <= 12; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			Payload: []byte(fmt.Sprintf("new-%d", i)),
		}); err != nil {
			t.Fatalf("append post-reset %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Restore the stale wal.ckpt=100 on disk to simulate a crash before the
	// lowered wal.ckpt rename became durable.
	f, err := fs.Open("wal.ckpt")
	if err != nil {
		t.Fatalf("reopen wal.ckpt: %v", err)
	}
	if _, err := f.Pwrite(staleCkpt, 0); err != nil {
		t.Fatalf("pwrite stale wal.ckpt: %v", err)
	}
	if err := f.Truncate(int64(len(staleCkpt))); err != nil {
		t.Fatalf("truncate stale wal.ckpt: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("fdatasync stale wal.ckpt: %v", err)
	}
	_ = f.Close()

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatalf("reopen with stale wal.ckpt: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if got := w2.ShardDurableLSN(1); got != 12 {
		t.Fatalf("recovered ShardDurableLSN(1)=%d, want 12", got)
	}
	if got := w2.Checkpoint(1); got != 11 {
		t.Fatalf("recovered Checkpoint(1)=%d, want 11 (clamped to reset base+1)", got)
	}

	var replayed []uint64
	if err := w2.ReplayShard(1, w2.Checkpoint(1), func(r wal.Record) error {
		replayed = append(replayed, r.LSN)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if len(replayed) != 2 || replayed[0] != 11 || replayed[1] != 12 {
		t.Fatalf("replayed LSNs=%v, want [11 12]", replayed)
	}
}

func TestWALReplay_FiltersPreResetRecords(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7012))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write pre-reset records on shard 1 and normal records on shard 2 across two segments.
	for i := 1; i <= 5; i++ {
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 2, Payload: []byte(fmt.Sprintf("s1-old-seg1-%d", i))}); err != nil {
			t.Fatalf("append s1 seg1: %v", err)
		}
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte(fmt.Sprintf("s2-seg1-%d", i))}); err != nil {
			t.Fatalf("append s2 seg1: %v", err)
		}
	}
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	// More pre-reset records on shard 1 in segment 2, then reset in segment 2, then post-reset.
	for i := 6; i <= 8; i++ {
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 2, Payload: []byte(fmt.Sprintf("s1-old-seg2-%d", i))}); err != nil {
			t.Fatalf("append s1 seg2: %v", err)
		}
	}
	if err := w.AppendShardReset(1, 3, 2, 0xBEEF); err != nil {
		t.Fatalf("AppendShardReset: %v", err)
	}
	for i := 3; i <= 4; i++ {
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 3, Payload: []byte(fmt.Sprintf("s1-new-%d", i))}); err != nil {
			t.Fatalf("append s1 post-reset: %v", err)
		}
	}

	verifyReplay := func(cur *wal.WAL, label string) {
		t.Helper()
		var s1Payloads []string
		var s2Count int
		if err := cur.Replay(1, func(r wal.Record) error {
			switch r.ShardID {
			case 1:
				s1Payloads = append(s1Payloads, fmt.Sprintf("%d:%s", r.LSN, string(r.Payload)))
			case 2:
				s2Count++
			}
			return nil
		}); err != nil {
			t.Fatalf("%s Replay: %v", label, err)
		}
		if len(s1Payloads) != 2 || s1Payloads[0] != "3:s1-new-3" || s1Payloads[1] != "4:s1-new-4" {
			t.Fatalf("%s shard 1 Replay=%v, want [3:s1-new-3 4:s1-new-4]", label, s1Payloads)
		}
		if s2Count != 5 {
			t.Fatalf("%s shard 2 Replay count=%d, want 5", label, s2Count)
		}
	}

	verifyReplay(w, "live")
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1<<20))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	verifyReplay(w2, "reopened")
}

func TestNodeWALCoordinator_ConcurrentReclaimAndLifecycleRace(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7013))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	// Create sealed segments for shards 1..4.
	for sid := uint32(1); sid <= 4; sid++ {
		coord.RegisterShard(sid)
		for i := 0; i < 6; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: sid,
				Term:    1,
				Payload: bytes.Repeat([]byte{byte(sid)}, 200),
			}); err != nil {
				t.Fatalf("append shard %d: %v", sid, err)
			}
		}
	}
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	// Shard 1 is always pinned at LSN 1 via PinShard and must NEVER lose records.
	unpin1 := coord.PinShard(1, 1)
	defer unpin1()

	var wg sync.WaitGroup
	// Concurrent Reclaim callers.
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				_, _ = coord.Reclaim(0)
			}
		}()
	}

	// Concurrent lifecycle mutations on shards 1..4.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			coord.UpdateCheckpoint(1, 100)
			coord.ResetShardCheckpoint(1, 1)

			coord.UpdateCheckpoint(2, 100)
			coord.ForgetShard(2)
			coord.RegisterShard(2)
			coord.ResetShardCheckpoint(2, 1)

			coord.UnregisterShard(3)
			coord.RegisterShard(3)
			coord.UpdateCheckpoint(3, 100)

			u := coord.PinShard(4, 1)
			coord.UpdateCheckpoint(4, 100)
			u()
		}
	}()
	wg.Wait()

	// Verify shard 1's records were never prematurely deleted.
	var s1Count int
	if err := w.ReplayShard(1, 1, func(r wal.Record) error {
		s1Count++
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(1): %v", err)
	}
	if s1Count != 6 {
		t.Fatalf("shard 1 lost pinned records: got %d, want 6", s1Count)
	}
}

func TestWALReplayShardRangeOffLockAndDeferredReclaim(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7701))
	clk := sim.NewSimClock(time.Unix(1_760_400_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(2048),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Write enough shard-1 records to span at least one sealed segment plus the
	// active segment so ReplayShardRange pins both a sealed segment and the
	// currently active segment.
	payload := bytes.Repeat([]byte("a"), 512)
	const shard1Total = 8
	for i := 0; i < shard1Total; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Append shard 1 #%d: %v", i, err)
		}
	}
	stBefore := w.Stats()
	if stBefore.SealedSegments < 1 {
		t.Fatalf("expected at least 1 sealed segment before replay, got %+v", stBefore)
	}

	// Capture the oldest sealed segment filename to verify Reclaim defers
	// unlinking it while pinned and removes it once replay finishes.
	filesBefore, err := fs.List()
	if err != nil {
		t.Fatalf("fs.List: %v", err)
	}
	var seg1Name string
	for _, name := range filesBefore {
		if name == "wal-00000001.seg" {
			seg1Name = name
			break
		}
	}
	if seg1Name == "" {
		t.Fatalf("expected wal-00000001.seg in %v", filesBefore)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	replayErrCh := make(chan error, 1)
	var replayedLSNs []uint64
	go func() {
		first := true
		replayErrCh <- w.ReplayShardRange(1, 1, 0, func(rec wal.Record) error {
			if first {
				first = false
				close(entered)
				<-release
			}
			replayedLSNs = append(replayedLSNs, rec.LSN)
			return nil
		})
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ReplayShardRange to enter callback")
	}

	// While ReplayShardRange on shard 1 is paused inside fn(rec), AppendStaged
	// and WaitDurable on shard 2 MUST complete promptly without blocking on
	// ReplayShardRange, even across active-segment seal/rotation.
	appendDone := make(chan error, 1)
	go func() {
		for i := 0; i < 6; i++ {
			sa, err := w.AppendStaged(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: payload,
			}, true)
			if err != nil {
				appendDone <- err
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				appendDone <- err
				return
			}
		}
		appendDone <- nil
	}()
	select {
	case err := <-appendDone:
		if err != nil {
			t.Fatalf("concurrent shard-2 AppendStaged during ReplayShardRange: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatalf("shard-2 AppendStaged blocked while ReplayShardRange on shard 1 was paused")
	}

	// Concurrent Reclaim must stop immediately at pinned wal-00000001.seg so
	// disk always retains a contiguous suffix [seg1, seg2, ..., active] with
	// zero holes across crashes.
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return 1 << 60 }, 0)
	if err != nil {
		close(release)
		t.Fatalf("Reclaim during ReplayShardRange: %v", err)
	}
	if reclaimed != 0 {
		close(release)
		t.Fatalf("expected Reclaim to stop at pinned segment (reclaimed=0), got %d", reclaimed)
	}
	filesWhilePinned, err := fs.List()
	if err != nil {
		close(release)
		t.Fatalf("fs.List while pinned: %v", err)
	}
	hasSeg := func(files []string, want string) bool {
		for _, name := range files {
			if name == want {
				return true
			}
		}
		return false
	}
	if !hasSeg(filesWhilePinned, seg1Name) {
		close(release)
		t.Fatalf("%s was unlinked while still pinned by ReplayShardRange (files=%v)", seg1Name, filesWhilePinned)
	}
	// Verify newer sealed segments were NOT unlinked ahead of pinned seg1.
	if stNow := w.Stats(); stNow.SealedSegments < 2 {
		close(release)
		t.Fatalf("expected >= 2 sealed segments on disk while seg1 is pinned, got %+v", stNow)
	}
	if !hasSeg(filesWhilePinned, "wal-00000002.seg") {
		close(release)
		t.Fatalf("wal-00000002.seg was unlinked ahead of pinned %s (files=%v)", seg1Name, filesWhilePinned)
	}

	// Helper to materialize a fresh SimFS from the current durable on-disk
	// snapshot (simulating a sudden power-loss crash) and verify WAL.Open
	// succeeds cleanly without segment gaps or corruption.
	verifySnapshotOpen := func(label string) {
		t.Helper()
		snapFS := sim.NewSimFS(sim.NewRand(7702))
		for name, data := range fs.DurableSnapshot() {
			f, err := snapFS.Open(name)
			if err != nil {
				t.Fatalf("%s: open %s in snapFS: %v", label, name, err)
			}
			if len(data) > 0 {
				if _, err := f.Pwrite(data, 0); err != nil {
					_ = f.Close()
					t.Fatalf("%s: pwrite %s: %v", label, name, err)
				}
			}
			if err := f.Fdatasync(); err != nil {
				_ = f.Close()
				t.Fatalf("%s: fdatasync %s: %v", label, name, err)
			}
			_ = f.Close()
		}
		if err := snapFS.SyncDir(); err != nil {
			t.Fatalf("%s: syncDir: %v", label, err)
		}
		wSnap, err := wal.Open(snapFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(2048),
			wal.WithLZ4(false),
		)
		if err != nil {
			t.Fatalf("%s: WAL.Open on durable snapshot failed: %v", label, err)
		}
		_ = wSnap.Close()
	}

	// Verify WAL.Open on a crash snapshot while seg1 is pinned succeeds cleanly.
	verifySnapshotOpen("while-pinned")

	// Resume ReplayShardRange and verify it reads all shard-1 records cleanly
	// (including from the rotated active segment handle).
	close(release)
	select {
	case err := <-replayErrCh:
		if err != nil {
			t.Fatalf("ReplayShardRange failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for ReplayShardRange to finish")
	}
	if len(replayedLSNs) != shard1Total {
		t.Fatalf("replayed %d shard-1 records (%v), want %d", len(replayedLSNs), replayedLSNs, shard1Total)
	}
	for i, lsn := range replayedLSNs {
		if lsn != uint64(i+1) {
			t.Fatalf("replayedLSNs[%d] = %d, want %d", i, lsn, i+1)
		}
	}

	// Now that ReplayShardRange has unpinned seg1, the next Reclaim cleanly
	// unlinks the eligible sealed segments in order.
	reclaimedAfter, err := w.Reclaim(func(uint32) uint64 { return 1 << 60 }, 0)
	if err != nil {
		t.Fatalf("Reclaim after unpin: %v", err)
	}
	if reclaimedAfter < 2 {
		t.Fatalf("expected Reclaim after unpin to remove >= 2 sealed segments, got %d", reclaimedAfter)
	}
	filesAfter, err := fs.List()
	if err != nil {
		t.Fatalf("fs.List after reclaim: %v", err)
	}
	if hasSeg(filesAfter, seg1Name) || hasSeg(filesAfter, "wal-00000002.seg") {
		t.Fatalf("expected reclaimed segments to be removed from disk (files=%v)", filesAfter)
	}

	// Verify WAL.Open succeeds cleanly on a crash snapshot after reclaim too.
	verifySnapshotOpen("after-reclaim")

	// Also verify full Replay does not block AppendStaged on another shard.
	enteredFull := make(chan struct{})
	releaseFull := make(chan struct{})
	fullErrCh := make(chan error, 1)
	go func() {
		first := true
		fullErrCh <- w.Replay(1, func(wal.Record) error {
			if first {
				first = false
				close(enteredFull)
				<-releaseFull
			}
			return nil
		})
	}()
	select {
	case <-enteredFull:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Replay to enter callback")
	}
	sa, err := w.AppendStaged(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 3,
		Term:    1,
		Payload: []byte("shard3"),
	}, true)
	if err != nil {
		close(releaseFull)
		t.Fatalf("AppendStaged during Replay: %v", err)
	}
	if err := w.WaitDurable(sa); err != nil {
		close(releaseFull)
		t.Fatalf("WaitDurable during Replay: %v", err)
	}
	close(releaseFull)
	if err := <-fullErrCh; err != nil {
		t.Fatalf("Replay failed: %v", err)
	}
}

func TestWALAppendShardTruncatePreservesPrefixAndDiscardsTailAcrossCrash(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7710))
	clk := sim.NewSimClock(time.Unix(1_760_500_000, 0))

	openWAL := func() *wal.WAL {
		t.Helper()
		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(1024),
			wal.WithLZ4(true),
		)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		return w
	}

	w := openWAL()

	// Write committed LSN 1..5 at Term 1 for shard 1 (plus unrelated shard 2)
	// across multiple segments, recording H5.
	pad := bytes.Repeat([]byte("p"), 200)
	var h5 uint64
	for i := 1; i <= 5; i++ {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: append([]byte(fmt.Sprintf("t1-rec-%d:", i)), pad...),
		})
		if err != nil || lsn != uint64(i) {
			t.Fatalf("append shard 1 LSN %d: lsn=%d err=%v", i, lsn, err)
		}
		if i == 5 {
			st, ok := w.ShardStateByID(1)
			if !ok {
				t.Fatalf("missing shard 1 state at LSN 5")
			}
			h5 = st.PrefixHash
		}
		if i <= 3 {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s2-rec-%d", i)),
			}); err != nil {
				t.Fatalf("append shard 2 #%d: %v", i, err)
			}
		}
	}
	// Rotate segment between committed prefix and uncommitted tail.
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	// Write uncommitted diverged tail LSN 6..8 at Term 1.
	for i := 6; i <= 8; i++ {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: append([]byte(fmt.Sprintf("t1-stale-%d:", i)), pad...),
		})
		if err != nil || lsn != uint64(i) {
			t.Fatalf("append uncommitted %d: lsn=%d err=%v", i, lsn, err)
		}
	}

	// Truncate shard 1 back to (Term=1, LSN=5, Hash=h5), preserving 1..5 and discarding 6..8.
	if err := w.AppendShardTruncate(1, 1, 5, h5); err != nil {
		t.Fatalf("AppendShardTruncate(5): %v", err)
	}
	st, ok := w.ShardStateByID(1)
	if !ok || st.LastTerm != 1 || st.DurableLSN != 5 || st.PrefixHash != h5 {
		t.Fatalf("ShardState after truncate(5) = %+v ok=%v, want (1, 5, 0x%x)", st, ok, h5)
	}

	// Write new Term 2 records at LSN 6' and 7' (chaining from h5).
	var h7Prime uint64
	for i := 6; i <= 7; i++ {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			Payload: append([]byte(fmt.Sprintf("t2-new-%d:", i)), pad...),
		})
		if err != nil || lsn != uint64(i) {
			t.Fatalf("append post-truncate %d: lsn=%d err=%v", i, lsn, err)
		}
		if i == 7 {
			st, _ := w.ShardStateByID(1)
			h7Prime = st.PrefixHash
		}
	}

	checkShard1 := func(cur *wal.WAL, label string, want []string) {
		t.Helper()
		var gotRange []string
		if err := cur.ReplayShardRange(1, 1, 0, func(r wal.Record) error {
			prefix := string(bytes.SplitN(r.Payload, []byte(":"), 2)[0])
			gotRange = append(gotRange, fmt.Sprintf("%d:%d:%s", r.Term, r.LSN, prefix))
			return nil
		}); err != nil {
			t.Fatalf("%s ReplayShardRange(1): %v", label, err)
		}
		if len(gotRange) != len(want) {
			t.Fatalf("%s ReplayShardRange got %v, want %v", label, gotRange, want)
		}
		for i := range want {
			if gotRange[i] != want[i] {
				t.Fatalf("%s ReplayShardRange[%d] = %q, want %q (all=%v)", label, i, gotRange[i], want[i], gotRange)
			}
		}

		var gotFull []string
		var s2Count int
		if err := cur.Replay(1, func(r wal.Record) error {
			if r.ShardID == 1 {
				prefix := string(bytes.SplitN(r.Payload, []byte(":"), 2)[0])
				gotFull = append(gotFull, fmt.Sprintf("%d:%d:%s", r.Term, r.LSN, prefix))
			} else if r.ShardID == 2 {
				s2Count++
			}
			return nil
		}); err != nil {
			t.Fatalf("%s Replay: %v", label, err)
		}
		if len(gotFull) != len(want) {
			t.Fatalf("%s Replay got %v, want %v", label, gotFull, want)
		}
		for i := range want {
			if gotFull[i] != want[i] {
				t.Fatalf("%s Replay[%d] = %q, want %q (all=%v)", label, i, gotFull[i], want[i], gotFull)
			}
		}
		if s2Count != 3 {
			t.Fatalf("%s shard 2 count = %d, want 3", label, s2Count)
		}
	}

	wantFirst := []string{
		"1:1:t1-rec-1",
		"1:2:t1-rec-2",
		"1:3:t1-rec-3",
		"1:4:t1-rec-4",
		"1:5:t1-rec-5",
		"2:6:t2-new-6",
		"2:7:t2-new-7",
	}
	checkShard1(w, "live-after-truncate-1", wantFirst)

	// Close and reopen WAL and verify identical replay across sealed + active segments.
	if err := w.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	w2 := openWAL()
	checkShard1(w2, "reopened-after-truncate-1", wantFirst)

	// Chained double truncation: write Term 2 LSN 8..9, seal segment, then
	// truncate back to LSN 7 (h7Prime) and write Term 3 LSN 8''.
	for i := 8; i <= 9; i++ {
		if _, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			Payload: append([]byte(fmt.Sprintf("t2-stale-%d:", i)), pad...),
		}); err != nil {
			t.Fatalf("append t2-stale-%d: %v", i, err)
		}
	}
	if err := w2.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment 2: %v", err)
	}
	if err := w2.AppendShardTruncate(1, 2, 7, h7Prime); err != nil {
		t.Fatalf("AppendShardTruncate(7): %v", err)
	}
	if lsn, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    3,
		Payload: append([]byte("t3-final-8:"), pad...),
	}); err != nil || lsn != 8 {
		t.Fatalf("append t3-final-8: lsn=%d err=%v", lsn, err)
	}

	wantChained := append(append([]string(nil), wantFirst...), "3:8:t3-final-8")
	checkShard1(w2, "live-after-chained-truncate", wantChained)

	// Simulate sudden crash and reopen.
	fs.Crash(sim.PowerLossDropAll)
	_ = w2.Close()

	w3 := openWAL()
	defer func() { _ = w3.Close() }()
	checkShard1(w3, "reopened-after-crash-chained-truncate", wantChained)

	// Verify truncating further back (nested truncate to LSN 3) discards 4..5,
	// 6'..7', and 8'' while keeping 1..3 intact.
	var h3 uint64
	if err := w3.ReplayShardRange(1, 3, 3, func(r wal.Record) error {
		h3 = r.PrefixHash
		return nil
	}); err != nil || h3 == 0 {
		t.Fatalf("ReplayShardRange(3,3): h3=0x%x err=%v", h3, err)
	}
	if err := w3.AppendShardTruncate(1, 1, 3, h3); err != nil {
		t.Fatalf("AppendShardTruncate(3): %v", err)
	}
	if lsn, err := w3.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    4,
		Payload: append([]byte("t4-nested-4:"), pad...),
	}); err != nil || lsn != 4 {
		t.Fatalf("append t4-nested-4: lsn=%d err=%v", lsn, err)
	}
	if err := w3.Close(); err != nil {
		t.Fatalf("Close 3: %v", err)
	}
	w4 := openWAL()
	defer func() { _ = w4.Close() }()

	wantNested := []string{
		"1:1:t1-rec-1",
		"1:2:t1-rec-2",
		"1:3:t1-rec-3",
		"4:4:t4-nested-4",
	}
	checkShard1(w4, "reopened-after-nested-truncate", wantNested)

	// Verify sealed segments whose pre-truncate LSNs were > 3 can still be
	// reclaimed once checkpoint advances to 5 (past the post-truncate max LSN 4).
	if err := w4.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment 3: %v", err)
	}
	reclaimed, err := w4.Reclaim(func(uint32) uint64 { return 5 }, 0)
	if err != nil {
		t.Fatalf("Reclaim after truncate: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected Reclaim to reclaim sealed segments whose only higher LSNs were truncated")
	}
}

func TestNodeWALCoordinator_ForgetShardPersistsAcrossRestartAndRemount(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(8801))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	openPair := func() (*wal.WAL, *wal.NodeWALCoordinator) {
		t.Helper()
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		return w, wal.NewNodeWALCoordinator(w, clk)
	}

	// Phase 1: Shard 1 and Shard 2 write records into segment 1; seal segment 1.
	w1, coord1 := openPair()
	coord1.RegisterShard(1)
	coord1.RegisterShard(2)
	for i := 1; i <= 5; i++ {
		if _, err := w1.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("s1-seg1-%d", i)),
		}); err != nil {
			t.Fatalf("append s1 %d: %v", i, err)
		}
		if _, err := w1.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte(fmt.Sprintf("s2-seg1-%d", i)),
		}); err != nil {
			t.Fatalf("append s2 %d: %v", i, err)
		}
	}
	if err := w1.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment 1: %v", err)
	}

	// Shard 2 moves away from this node and is forgotten.
	coord1.ForgetShard(2)
	if !w1.IsShardForgotten(2) {
		t.Fatalf("expected shard 2 to be marked forgotten on WAL")
	}

	// Close both WAL and coordinator (simulating node restart).
	if err := coord1.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	// ForgetShard on a closed/nil WAL coordinator must not panic.
	coord1.ForgetShard(2)
	nilCoord := wal.NewNodeWALCoordinator(nil, clk)
	nilCoord.ForgetShard(99)

	// Phase 2: Reopen WAL + fresh NodeWALCoordinator. Only active Shard 1 is
	// mounted; Shard 2 is never registered again.
	w2, coord2 := openPair()
	if !w2.IsShardForgotten(2) {
		t.Fatalf("expected shard 2 forgotten marker to survive restart")
	}
	coord2.RegisterShard(1)
	if _, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("s1-seg2-6"),
	}); err != nil {
		t.Fatalf("append s1 seg2: %v", err)
	}
	coord2.UpdateCheckpoint(1, 7)

	// Reclaim MUST reclaim segment 1 instead of pinning it forever for forgotten shard 2!
	reclaimed, err := coord2.Reclaim(0)
	if err != nil {
		t.Fatalf("Reclaim after restart: %v", err)
	}
	if reclaimed != 1 {
		t.Fatalf("reclaimed = %d, want 1 (segment 1 must not be pinned by forgotten shard 2)", reclaimed)
	}

	// Phase 3: Shard 2 moves BACK to this node (re-mounted via RegisterShard).
	coord2.RegisterShard(2)
	if w2.IsShardForgotten(2) {
		t.Fatalf("RegisterShard(2) must clear forgotten marker on WAL")
	}
	for i := 1; i <= 3; i++ {
		if _, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    2,
			Payload: []byte(fmt.Sprintf("s2-remount-%d", i)),
		}); err != nil {
			t.Fatalf("append remounted s2 %d: %v", i, err)
		}
	}
	if err := w2.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment 2: %v", err)
	}
	if _, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("s1-seg3-7"),
	}); err != nil {
		t.Fatalf("append s1 seg3: %v", err)
	}
	if err := coord2.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}

	// Phase 4: Reopen again. Un-forgetting shard 2 must have persisted across
	// restart, so if shard 2 is not registered yet, segment 2 stays pinned!
	w3, coord3 := openPair()
	defer func() { _ = coord3.Close() }()
	if w3.IsShardForgotten(2) {
		t.Fatalf("remounted shard 2 must not be forgotten after restart")
	}
	coord3.RegisterShard(1)
	coord3.UpdateCheckpoint(1, 100)
	if n, err := coord3.Reclaim(0); err != nil || n != 0 {
		t.Fatalf("unmounted remounted shard 2 must pin segment 2: n=%d err=%v", n, err)
	}

	// Replay shard 2's remounted records and verify all 3 are intact.
	var replayed []string
	if err := w3.ReplayShard(2, 1, func(r wal.Record) error {
		replayed = append(replayed, string(r.Payload))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(2): %v", err)
	}
	if len(replayed) != 3 {
		t.Fatalf("remounted shard 2 replayed %d records (%v), want 3", len(replayed), replayed)
	}

	// Register shard 2 and advance its checkpoint -> segment 2 is now reclaimed.
	coord3.RegisterShard(2)
	coord3.UpdateCheckpoint(2, 100)
	if n, err := coord3.Reclaim(0); err != nil || n != 1 {
		t.Fatalf("Reclaim after checkpointing remounted shard 2: n=%d err=%v, want 1 nil", n, err)
	}
}
