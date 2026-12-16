package wal_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestWALLZ4AndRawRoundTrip(t *testing.T) {
	allTypes := []wal.RecordType{
		wal.RecCreateRun,
		wal.RecSaveStep,
		wal.RecUpdateMeta,
		wal.RecSavePending,
		wal.RecDeleteRun,
		wal.RecDeferOp,
		wal.RecInboxOp,
		wal.RecMigrateRun,
		wal.RecTermBarrier,
		wal.RecCheckpoint,
		wal.RecIncrementMetaSize,
		wal.RecConsumePause,
		wal.RecClaimFinalization,
		wal.RecReleaseFinalization,
		wal.RecKVOp,
		wal.RecQueueOp,
	}

	if got := wal.RecQueueOp.String(); got != "QueueOp" {
		t.Fatalf("RecQueueOp.String() = %q, want %q", got, "QueueOp")
	}

	t.Run("lz4_compressible", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(101))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		var expected []wal.Record
		for i, rt := range allTypes {
			// Highly compressible JSON-like payload.
			payload := bytes.Repeat([]byte(fmt.Sprintf(`{"step":"step-%d","status":"ok","type":"%s"}`, i, rt.String())), 16)
			if rt == wal.RecTermBarrier {
				// shard 0 last wrote term 2 at LSN 5, when i was 4.
				payload = wal.EncodeTermBarrier(wal.TermBarrierPayload{
					Term:     3,
					PrevTerm: 2,
					PrevLSN:  5,
				})
			}
			origCopy := append([]byte(nil), payload...)
			rec := wal.Record{
				Type:    rt,
				ShardID: uint32(i % 4),
				Term:    uint64(i/4 + 1),
				Payload: payload,
			}
			lsn, err := w.Append(rec)
			if err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			// Mutating caller's slice after Append must not affect WAL.
			payload[0] ^= 0xFF
			rec.LSN = lsn
			rec.Payload = origCopy
			expected = append(expected, rec)
		}

		st := w.Stats()
		if st.LZ4Batches == 0 {
			t.Fatalf("expected LZ4 compression to be used, got LZ4Batches=0")
		}
		if st.DiskBytesWritten >= st.RawBytesWritten {
			t.Fatalf("expected LZ4 to shrink disk bytes: disk=%d raw=%d", st.DiskBytesWritten, st.RawBytesWritten)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		var got []wal.Record
		if err := w2.Replay(1, func(r wal.Record) error {
			got = append(got, r)
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if len(got) != len(expected) {
			t.Fatalf("replayed %d records, want %d", len(got), len(expected))
		}
		for i := range expected {
			if got[i].Type != expected[i].Type ||
				got[i].ShardID != expected[i].ShardID ||
				got[i].Term != expected[i].Term ||
				got[i].LSN != expected[i].LSN ||
				!bytes.Equal(got[i].Payload, expected[i].Payload) {
				t.Fatalf("record %d mismatch: got=%+v want=%+v", i, got[i], expected[i])
			}
		}
	})

	t.Run("lz4_fallback_raw_on_incompressible_and_disabled", func(t *testing.T) {
		for _, lz4Enabled := range []bool{true, false} {
			rng := sim.NewRand(202)
			fs := sim.NewSimFS(rng)
			clk := sim.NewSimClock(time.Time{})

			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4Enabled))
			if err != nil {
				t.Fatalf("Open(lz4=%v): %v", lz4Enabled, err)
			}
			incompressible := rng.Bytes(4096)
			lsn, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 0x12345678,
				Term:    0x1122334455667788,
				Payload: incompressible,
			})
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if lsn != 1 {
				t.Fatalf("got lsn %d, want 1", lsn)
			}
			if st := w.Stats(); st.LZ4Batches != 0 {
				t.Fatalf("expected raw fallback (LZ4Batches=0), got %d (lz4Enabled=%v)", st.LZ4Batches, lz4Enabled)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4Enabled))
			if err != nil {
				t.Fatalf("Reopen: %v", err)
			}
			var got []wal.Record
			if err := w2.Replay(1, func(r wal.Record) error {
				got = append(got, r)
				return nil
			}); err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if len(got) != 1 || !bytes.Equal(got[0].Payload, incompressible) {
				t.Fatalf("round-trip mismatch: got=%+v", got)
			}
			_ = w2.Close()
		}
	})

	t.Run("validation_errors_are_atomic", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(303))
		clk := sim.NewSimClock(time.Time{})
		w, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		// Caller-assigned LSN works when strictly monotonic.
		lsn, err := w.Append(wal.Record{Type: wal.RecCreateRun, ShardID: 1, Term: 1, LSN: 10, Payload: []byte("a")})
		if err != nil || lsn != 10 {
			t.Fatalf("Append explicit LSN: lsn=%d err=%v", lsn, err)
		}
		// Non-monotonic LSN rejected.
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 10, Payload: []byte("b")}); !errors.Is(err, wal.ErrNonMonotonicLSN) {
			t.Fatalf("expected ErrNonMonotonicLSN, got %v", err)
		}
		// Zero RecordType rejected atomically in batch (first record must not commit).
		if _, err := w.AppendBatch([]wal.Record{
			{Type: wal.RecSaveStep, ShardID: 1, Term: 1, LSN: 11, Payload: []byte("ok")},
			{Type: 0, ShardID: 1, Term: 1, LSN: 12, Payload: []byte("bad")},
		}); !errors.Is(err, wal.ErrInvalidRecord) {
			t.Fatalf("expected ErrInvalidRecord, got %v", err)
		}
		if w.DurableLSN() != 10 || w.StagedLSN() != 10 {
			t.Fatalf("rejected batch mutated LSN: durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
		}
		// Wrong caller-supplied PrefixHash rejected.
		if _, err := w.Append(wal.Record{
			Type:       wal.RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        11,
			PrefixHash: 0xDEADBEEF,
			Payload:    []byte("bad-hash"),
		}); !errors.Is(err, wal.ErrPrefixHashMismatch) {
			t.Fatalf("expected ErrPrefixHashMismatch, got %v", err)
		}
		if w.DurableLSN() != 10 {
			t.Fatalf("expected DurableLSN=10, got %d", w.DurableLSN())
		}
	})
}

func TestWALPrefixHashContinuityAndTermBarrier(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(404))
	clk := sim.NewSimClock(time.Time{})

	// Configure non-zero T_wal to prove AppendTermBarrier bypasses T_wal and flushes immediately.
	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(5*time.Second),
		wal.WithSegmentBytes(512),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	expectedHash := make(map[uint32]uint64)
	var expectedRecs []wal.Record

	recordExpected := func(rec wal.Record) {
		h := wal.NextPrefixHash(expectedHash[rec.ShardID], rec.Term, rec.LSN, rec.Type, rec.Payload)
		expectedHash[rec.ShardID] = h
		rec.PrefixHash = h
		expectedRecs = append(expectedRecs, rec)
	}

	// stage exactly 5 records under T_wal=5s (not durable yet).
	for i := 0; i < 5; i++ {
		shard := uint32(i % 3)
		payload := []byte(fmt.Sprintf("buffered-payload-%d", i))
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shard,
			Term:    1,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		recordExpected(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shard,
			Term:    1,
			LSN:     lsn,
			Payload: payload,
		})
	}
	if w.DurableLSN() != 0 || w.StagedLSN() != 5 {
		t.Fatalf("expected staged=5 durable=0 under T_wal, got staged=%d durable=%d", w.StagedLSN(), w.DurableLSN())
	}

	// AppendTermBarrier MUST immediately flush all 5 buffered records + RecTermBarrier!
	barrierLSN, err := w.AppendTermBarrier(1, 2, 1, 5)
	if err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}
	if barrierLSN != 6 {
		t.Fatalf("barrierLSN=%d, want 6", barrierLSN)
	}
	if w.DurableLSN() != 6 || w.StagedLSN() != 6 {
		t.Fatalf("expected durable=6 staged=6 immediately after AppendTermBarrier, got durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
	}
	tbPayload := wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 5})
	recordExpected(wal.Record{
		Type:    wal.RecTermBarrier,
		ShardID: 1,
		Term:    2,
		LSN:     barrierLSN,
		Payload: tbPayload,
	})

	// Write enough records to trigger multiple segment seals & rotations.
	w.SetWALDelay(0)
	for i := 0; i < 30; i++ {
		shard := uint32(i % 3)
		payload := bytes.Repeat([]byte{byte('a' + i%26)}, 48)
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecUpdateMeta,
			ShardID: shard,
			Term:    2,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Append rot %d: %v", i, err)
		}
		recordExpected(wal.Record{
			Type:    wal.RecUpdateMeta,
			ShardID: shard,
			Term:    2,
			LSN:     lsn,
			Payload: payload,
		})
	}

	if st := w.Stats(); st.SealedSegments < 2 {
		t.Fatalf("expected >= 2 sealed segments, got %d", st.SealedSegments)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify per-shard states (LastTerm, DurableLSN, PrefixHash)
	// reconstructed from sealed footers + active segment match exactly!
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	for shardID, wantHash := range expectedHash {
		st, ok := w2.ShardState(shardID)
		if !ok {
			t.Fatalf("missing ShardState for shard %d", shardID)
		}
		if st.PrefixHash != wantHash {
			t.Fatalf("shard %d PrefixHash=0x%x, want 0x%x", shardID, st.PrefixHash, wantHash)
		}
		if st.LastTerm != 2 {
			t.Fatalf("shard %d LastTerm=%d, want 2", shardID, st.LastTerm)
		}
	}

	// Replay and verify RecTermBarrier payload + every PrefixHash.
	var replayed []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		replayed = append(replayed, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(replayed) != len(expectedRecs) {
		t.Fatalf("replayed %d records, want %d", len(replayed), len(expectedRecs))
	}
	for i := range expectedRecs {
		if replayed[i].PrefixHash != expectedRecs[i].PrefixHash {
			t.Fatalf("record %d (lsn %d) PrefixHash=0x%x, want 0x%x", i, replayed[i].LSN, replayed[i].PrefixHash, expectedRecs[i].PrefixHash)
		}
	}
	tb, err := wal.DecodeTermBarrier(replayed[5].Payload)
	if err != nil {
		t.Fatalf("DecodeTermBarrier: %v", err)
	}
	if tb.Term != 2 || tb.PrevTerm != 1 || tb.PrevLSN != 5 {
		t.Fatalf("unexpected TermBarrierPayload: %+v", tb)
	}
}

func TestWALSegmentRotationAndShardIndexSkipping(t *testing.T) {
	rng := sim.NewRand(505)
	fs := sim.NewSimFS(rng)
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(1024),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write 12 segments worth of data across shards 1..6, placing target shard 99
	// ONLY in segment 1 and segment 8 (so ~10+ sealed segments do NOT contain shard 99).
	var wantShard99 []wal.Record
	writeRec := func(shard uint32, sz int) {
		p := rng.Bytes(sz)
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shard,
			Term:    1,
			Payload: p,
		})
		if err != nil {
			t.Fatalf("Append shard %d: %v", shard, err)
		}
		if shard == 99 {
			wantShard99 = append(wantShard99, wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: shard,
				Term:    1,
				LSN:     lsn,
				Payload: p,
			})
		}
	}

	// Put shard 99 in the middle of segment 1.
	writeRec(1, 300)
	writeRec(99, 120)
	writeRec(2, 700) // seals seg 1

	// Write 6 segments with ONLY shards 1..6 (no shard 99).
	for s := 0; s < 6; s++ {
		writeRec(uint32(1+(s%6)), 600)
		writeRec(uint32(1+((s+1)%6)), 600) // seals segment
	}

	// Put shard 99 at the end of segment 8.
	writeRec(3, 600)
	writeRec(99, 120)
	writeRec(4, 400) // seals seg 8

	// Write 4 more segments without shard 99.
	for s := 0; s < 4; s++ {
		writeRec(uint32(1+(s%6)), 600)
		writeRec(uint32(1+((s+2)%6)), 600)
	}

	st := w.Stats()
	if st.SealedSegments < 10 {
		t.Fatalf("expected >= 10 sealed segments, got %d", st.SealedSegments)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen via fast-path footers.
	beforeOpenRead := fs.Stats().BytesRead
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(1024), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	openBytesRead := fs.Stats().BytesRead - beforeOpenRead

	// Measure full Replay BytesRead vs ReplayShard(99) BytesRead.
	beforeFull := fs.Stats().BytesRead
	var totalRecords int
	if err := w2.Replay(1, func(r wal.Record) error {
		totalRecords++
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	fullBytesRead := fs.Stats().BytesRead - beforeFull
	if openBytesRead >= fullBytesRead {
		t.Fatalf("expected fast-path Open to read far less than full Replay: open=%d full=%d", openBytesRead, fullBytesRead)
	}

	beforeShard99 := fs.Stats().BytesRead
	var gotShard99 []wal.Record
	if err := w2.ReplayShard(99, 1, func(r wal.Record) error {
		gotShard99 = append(gotShard99, r)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(99): %v", err)
	}
	shard99BytesRead := fs.Stats().BytesRead - beforeShard99

	if len(gotShard99) != len(wantShard99) {
		t.Fatalf("ReplayShard(99) got %d records, want %d", len(gotShard99), len(wantShard99))
	}
	for i := range wantShard99 {
		if gotShard99[i].LSN != wantShard99[i].LSN || !bytes.Equal(gotShard99[i].Payload, wantShard99[i].Payload) {
			t.Fatalf("shard 99 record %d mismatch", i)
		}
	}
	// Shard 99 only appeared in 2 tiny batches across 12+ segments; BytesRead
	// must be < 10% of full Replay!
	if shard99BytesRead*10 >= fullBytesRead {
		t.Fatalf("ReplayShard(99) read too many bytes (%d vs full %d); index skipping failed", shard99BytesRead, fullBytesRead)
	}

	// Absent shard must read literally 0 bytes!
	beforeAbsent := fs.Stats().BytesRead
	if err := w2.ReplayShard(777, 1, func(r wal.Record) error {
		t.Fatalf("unexpected record for absent shard: %+v", r)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(777): %v", err)
	}
	if delta := fs.Stats().BytesRead - beforeAbsent; delta != 0 {
		t.Fatalf("expected 0 BytesRead for absent shard, got %d", delta)
	}

	// Shard 99 with fromLSN > its MaxLSN must also read literally 0 bytes!
	beforeHighLSN := fs.Stats().BytesRead
	maxLSN99 := wantShard99[len(wantShard99)-1].LSN
	if err := w2.ReplayShard(99, maxLSN99+1, func(r wal.Record) error {
		t.Fatalf("unexpected record above maxLSN: %+v", r)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(99, max+1): %v", err)
	}
	if delta := fs.Stats().BytesRead - beforeHighLSN; delta != 0 {
		t.Fatalf("expected 0 BytesRead when fromLSN > MaxLSN, got %d", delta)
	}

	// ReplayShard(99, secondRec.LSN) skips the first segment completely and only reads 1 batch!
	beforeSecond := fs.Stats().BytesRead
	var gotSecond []wal.Record
	if err := w2.ReplayShard(99, wantShard99[1].LSN, func(r wal.Record) error {
		gotSecond = append(gotSecond, r)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard(99, second): %v", err)
	}
	secondBytesRead := fs.Stats().BytesRead - beforeSecond
	if len(gotSecond) != 1 || gotSecond[0].LSN != wantShard99[1].LSN {
		t.Fatalf("expected only second record, got %+v", gotSecond)
	}
	if secondBytesRead >= shard99BytesRead {
		t.Fatalf("expected skipping first segment to read fewer bytes: %d vs %d", secondBytesRead, shard99BytesRead)
	}
}

func TestWALDelayGroupCommitAndLiveSetWALDelay(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(606))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(20*time.Millisecond),
		wal.WithMaxBatchBytes(256),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	if w.WALDelay() != 20*time.Millisecond {
		t.Fatalf("WALDelay=%v, want 20ms", w.WALDelay())
	}

	// stage two small records before T_wal expires.
	if _, err := w.Append(wal.Record{Type: wal.RecCreateRun, ShardID: 1, Term: 1, Payload: []byte("r1")}); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	clk.Advance(10 * time.Millisecond)
	if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("r2")}); err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if w.StagedLSN() != 2 || w.DurableLSN() != 0 {
		t.Fatalf("expected staged=2 durable=0, got staged=%d durable=%d", w.StagedLSN(), w.DurableLSN())
	}
	if fs.Stats().FdatasyncCount != 0 {
		t.Fatalf("expected 0 Fdatasync calls while staged, got %d", fs.Stats().FdatasyncCount)
	}

	// MaybeFlush before delay elapsed must be a no-op.
	flushed, err := w.MaybeFlush()
	if err != nil || flushed {
		t.Fatalf("MaybeFlush before delay: flushed=%v err=%v", flushed, err)
	}

	// Stage a 3rd record before T_wal expires, then advance past T_wal:
	// the background flush timer auto-flushes all 3 records in a single batch.
	if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("r3")}); err != nil {
		t.Fatalf("Append 3: %v", err)
	}
	if w.DurableLSN() != 0 || w.StagedLSN() != 3 {
		t.Fatalf("expected staged=3 durable=0 before delay elapsed, got staged=%d durable=%d", w.StagedLSN(), w.DurableLSN())
	}
	clk.Advance(15 * time.Millisecond) // total 25ms >= 20ms
	if w.DurableLSN() != 3 || w.StagedLSN() != 3 {
		t.Fatalf("expected durable=3 staged=3 after delay elapsed, got durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
	}
	if w.Stats().BatchesWritten != 1 {
		t.Fatalf("expected 1 group-committed batch, got %d", w.Stats().BatchesWritten)
	}

	// Exceeding maxBatchBytes (256B) flushes immediately even before T_wal expires.
	if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: bytes.Repeat([]byte("x"), 300)}); err != nil {
		t.Fatalf("Append large: %v", err)
	}
	if w.DurableLSN() != 4 {
		t.Fatalf("expected immediate flush when pendingBytes >= maxBatchBytes, durable=%d", w.DurableLSN())
	}

	// Explicit FlushSync drains pending records immediately.
	if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("r5")}); err != nil {
		t.Fatalf("Append 5: %v", err)
	}
	if w.DurableLSN() != 4 || w.StagedLSN() != 5 {
		t.Fatalf("expected durable=4 staged=5, got durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
	}
	if err := w.FlushSync(); err != nil {
		t.Fatalf("FlushSync: %v", err)
	}
	if w.DurableLSN() != 5 {
		t.Fatalf("expected durable=5 after FlushSync, got %d", w.DurableLSN())
	}

	// Live SetWALDelay(0) switches immediately to synchronous durability.
	w.SetWALDelay(0)
	if w.WALDelay() != 0 {
		t.Fatalf("WALDelay=%v, want 0", w.WALDelay())
	}
	if _, err := w.Append(wal.Record{Type: wal.RecDeleteRun, ShardID: 1, Term: 1, Payload: []byte("r6")}); err != nil {
		t.Fatalf("Append 6: %v", err)
	}
	if w.DurableLSN() != 6 {
		t.Fatalf("expected durable=6 immediately after SetWALDelay(0), got %d", w.DurableLSN())
	}
}

func TestWALCheckpointReclaim(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(707))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(512),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write records across 3 shards producing several sealed segments + 1 active segment.
	for i := 0; i < 40; i++ {
		shard := uint32(1 + (i % 3))
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shard,
			Term:    1,
			Payload: bytes.Repeat([]byte{byte('A' + i%26)}, 64),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}

	st := w.Stats()
	if st.SealedSegments < 4 {
		t.Fatalf("expected >= 4 sealed segments, got %d", st.SealedSegments)
	}
	initialSealed := st.SealedSegments

	// Pin segments with a single lagging shard (shard 2 stuck at checkpointLSN=1).
	checkpoints := map[uint32]uint64{
		1: 1000,
		2: 1, // lagging!
		3: 1000,
	}
	reclaimed, err := w.Reclaim(func(shardID uint32) uint64 { return checkpoints[shardID] }, 0)
	if err != nil {
		t.Fatalf("Reclaim (pinned): %v", err)
	}
	if reclaimed != 0 {
		t.Fatalf("expected 0 reclaimed while shard 2 is lagging, got %d", reclaimed)
	}
	if w.PinnedSegments() != int64(initialSealed) {
		t.Fatalf("expected PinnedSegments=%d, got %d", initialSealed, w.PinnedSegments())
	}

	if b := w.Stats().ReclaimBlockedBy; b.Reason != "floor" || b.ShardID != 2 || b.SafeLSN != 1 || b.MaxLSN < 2 {
		t.Fatalf("expected shard 2 to block reclaim, got %+v", b)
	}

	// Advance shard 2's checkpointLSN past everything, but keep replay retention
	// for at least 1 sealed segment (~600 bytes).
	checkpoints[2] = 1000
	reclaimed, err = w.Reclaim(func(shardID uint32) uint64 { return checkpoints[shardID] }, 600)
	if err != nil {
		t.Fatalf("Reclaim (keepReplayBytes): %v", err)
	}
	if reclaimed == 0 || reclaimed >= initialSealed {
		t.Fatalf("expected partial reclaim respecting keepReplayBytes, got reclaimed=%d initialSealed=%d", reclaimed, initialSealed)
	}
	if w.PinnedSegments() != 0 {
		t.Fatalf("expected PinnedSegments=0 after shard 2 caught up, got %d", w.PinnedSegments())
	}
	if b := w.Stats().ReclaimBlockedBy; b != (wal.ReclaimBlocker{}) {
		t.Fatalf("replay retention reported a blocker %+v", b)
	}
	if w.OldestRetainedLSN() <= 1 {
		t.Fatalf("expected OldestRetainedLSN to advance after Reclaim, got %d", w.OldestRetainedLSN())
	}

	// Now reclaim with keepReplayBytes=0: all remaining sealed segments must reclaim,
	// leaving ONLY the active segment.
	reclaimed2, err := w.Reclaim(func(shardID uint32) uint64 { return checkpoints[shardID] }, 0)
	if err != nil {
		t.Fatalf("Reclaim (all): %v", err)
	}
	if reclaimed+reclaimed2 != initialSealed {
		t.Fatalf("total reclaimed=%d, want %d", reclaimed+reclaimed2, initialSealed)
	}
	if w.PinnedSegments() != 0 {
		t.Fatalf("expected PinnedSegments=0, got %d", w.PinnedSegments())
	}
	if got := w.Stats().SealedSegments; got != 0 {
		t.Fatalf("expected 0 sealed segments left, got %d", got)
	}

	// Write one more record to active segment, close, and reopen cleanly.
	nextLSN, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("post-reclaim")})
	if err != nil {
		t.Fatalf("Append post-reclaim: %v", err)
	}
	if nextLSN != 41 {
		t.Fatalf("expected nextLSN=41, got %d", nextLSN)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(512), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen after reclaim: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if w2.DurableLSN() != 41 {
		t.Fatalf("reopened DurableLSN=%d, want 41", w2.DurableLSN())
	}
	var got []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay after reclaim: %v", err)
	}
	if len(got) == 0 || got[len(got)-1].LSN != 41 {
		t.Fatalf("expected last replayed LSN=41, got %+v", got)
	}
}

// TestWALFsyncgateHaltsNeverSilentlyLosesData proves Linux fsyncgate safety:
// once Fdatasync fails, the WAL latches ErrWALHalted and NEVER retries
// Fdatasync on the same dirty segment (which would silently return nil on Linux
// while losing data on crash).
func TestWALFsyncgateHaltsNeverSilentlyLosesData(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(808))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var acked []wal.Record
	for i := 0; i < 20; i++ {
		p := []byte(fmt.Sprintf("acked-record-%03d", i))
		rec := wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i % 4),
			Term:    1,
			Payload: p,
		}
		lsn, err := w.Append(rec)
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		rec.LSN = lsn
		acked = append(acked, rec)
	}

	// Inject a single fsync failure (SimFS clears dirty pending list just like
	// Linux fsyncgate; a naive retry would falsely succeed!).
	fs.InjectSyncError(sim.ErrInjectedIO, 1)

	_, err = w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("doomed-by-fsyncgate"),
	})
	if !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("expected ErrWALHalted on sync error, got %v", err)
	}
	if !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("expected wrapped sim.ErrInjectedIO, got %v", err)
	}
	if !w.Halted() {
		t.Fatalf("expected Halted() == true")
	}
	if w.DurableLSN() != 20 {
		t.Fatalf("expected DurableLSN to stay 20, got %d", w.DurableLSN())
	}

	// Capture FdatasyncCount right after halt; NO further Fdatasync may occur!
	syncCountAfterHalt := fs.Stats().FdatasyncCount

	if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("after-halt")}); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent Append: expected ErrWALHalted, got %v", err)
	}
	if _, err := w.AppendBatch([]wal.Record{{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-after-halt")}}); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent AppendBatch: expected ErrWALHalted, got %v", err)
	}
	if _, err := w.AppendTermBarrier(1, 2, 1, 20); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent AppendTermBarrier: expected ErrWALHalted, got %v", err)
	}
	if _, err := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("sync-after-halt")}); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent AppendSync: expected ErrWALHalted, got %v", err)
	}
	if err := w.Flush(); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent Flush: expected ErrWALHalted, got %v", err)
	}
	if err := w.FlushSync(); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent FlushSync: expected ErrWALHalted, got %v", err)
	}
	if _, err := w.Reclaim(func(uint32) uint64 { return 1000 }, 0); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent Reclaim: expected ErrWALHalted, got %v", err)
	}
	if err := w.Close(); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("Close after halt with dropped staged record: expected ErrWALHalted, got %v", err)
	}

	if gotSyncs := fs.Stats().FdatasyncCount; gotSyncs != syncCountAfterHalt {
		t.Fatalf("fsyncgate VIOLATION: Fdatasync was retried after halt (%d -> %d)", syncCountAfterHalt, gotSyncs)
	}

	// Crash and reopen: every previously acknowledged record (all 20) must be 100% intact.
	fs.Crash(sim.PowerLossDropAll)

	w2, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Reopen after crash: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if w2.DurableLSN() != 20 {
		t.Fatalf("recovered DurableLSN=%d, want 20", w2.DurableLSN())
	}
	var got []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay after crash: %v", err)
	}
	if len(got) != len(acked) {
		t.Fatalf("recovered %d records, want %d", len(got), len(acked))
	}
	for i := range acked {
		if got[i].LSN != acked[i].LSN || !bytes.Equal(got[i].Payload, acked[i].Payload) {
			t.Fatalf("record %d mismatch after crash recovery", i)
		}
	}

	// Post-recovery writes must succeed cleanly.
	lsn, err := w2.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 2, Payload: []byte("recovered-ok")})
	if err != nil || lsn != 21 {
		t.Fatalf("post-recovery Append: lsn=%d err=%v", lsn, err)
	}
}

func TestWALBitRotAndOrphanRecovery(t *testing.T) {
	t.Run("sealed_batch_bitrot_detected_on_replay", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(901))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 6; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte("z"), 80),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Flip a bit inside the first sealed segment's batch payload.
		fs.InjectBitRot("wal-00000001.seg", int64(wal.SegmentHeaderSize+wal.BatchHeaderSize+4), 0x04)

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open (fast path): %v", err)
		}
		defer func() { _ = w2.Close() }()

		err = w2.Replay(1, func(r wal.Record) error { return nil })
		if !errors.Is(err, wal.ErrCorruptBatch) {
			t.Fatalf("expected ErrCorruptBatch on Replay of bit-rotted segment, got %v", err)
		}
		err = w2.ReplayShard(1, 1, func(r wal.Record) error { return nil })
		if !errors.Is(err, wal.ErrCorruptBatch) {
			t.Fatalf("expected ErrCorruptBatch on ReplayShard of bit-rotted segment, got %v", err)
		}
	})

	t.Run("sealed_footer_bitrot_falls_back_to_batch_scan", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(902))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 6; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: uint32(1 + i%2),
				Term:    1,
				Payload: bytes.Repeat([]byte("m"), 80),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Flip a bit in wal-00000001.seg's trailing SegmentTrailer.
		snap := fs.DurableSnapshot()
		seg1Len := int64(len(snap["wal-00000001.seg"]))
		fs.InjectBitRot("wal-00000001.seg", seg1Len-2, 0x80)

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open with footer bit-rot should fall back cleanly: %v", err)
		}
		defer func() { _ = w2.Close() }()

		var count int
		if err := w2.Replay(1, func(r wal.Record) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if count != 6 {
			t.Fatalf("expected all 6 records recovered, got %d", count)
		}
	})

	t.Run("orphan_empty_trailing_segment_cleaned_up", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(903))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(wal.Record{Type: wal.RecCreateRun, ShardID: 1, Term: 1, Payload: []byte("hello")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Create an orphan empty trailing segment (as if crashed mid-rotation).
		f, err := fs.Open("wal-00000002.seg")
		if err != nil {
			t.Fatalf("create orphan: %v", err)
		}
		_, _ = f.Pwrite([]byte("IW"), 0) // partial 2-byte header
		_ = f.Fdatasync()
		_ = f.Close()
		_ = fs.SyncDir()

		w2, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Reopen with orphan: %v", err)
		}
		defer func() { _ = w2.Close() }()

		if w2.DurableLSN() != 1 {
			t.Fatalf("DurableLSN=%d, want 1", w2.DurableLSN())
		}
		names, _ := fs.List()
		segs := filterSegFiles(names)
		if len(segs) != 1 || segs[0] != "wal-00000001.seg" {
			t.Fatalf("expected orphan removed, got files %v", names)
		}
	})

	t.Run("non_last_corrupt_header_fails_open", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(904))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 6; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte("k"), 80),
			}); err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
		_ = w.Close()

		fs.InjectBitRot("wal-00000001.seg", 0, 0x01)
		if _, err := wal.Open(fs, wal.WithClock(clk)); !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment, got %v", err)
		}
	})
}

// TestWALCrashRecoveryFuzz exercises interleaved writes, rotations,
// RecTermBarrier, Reclaim, all 3 SimFS power-loss modes, ErrNoSpace, and
// InjectBitRot across multiple deterministic seeds, proving 0 lost acknowledged
// records, 0 corrupt records, exact PrefixHash continuity, and monotonic LSNs.
func TestWALCrashRecoveryFuzz(t *testing.T) {
	seeds := []uint64{1, 2, 7, 13, 42, 99, 256, 1337, 2026, 99999}
	modes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := sim.NewRand(seed)
			fs := sim.NewSimFS(rng.Derive("fs"))
			clk := sim.NewSimClock(time.Time{})

			const numShards = 6
			segBytes := int64(512 + rng.IntN(1024))
			useLZ4 := rng.Chance(0.7)

			openWAL := func() *wal.WAL {
				w, err := wal.Open(fs,
					wal.WithClock(clk),
					wal.WithSegmentBytes(segBytes),
					wal.WithMaxBatchBytes(2048),
					wal.WithLZ4(useLZ4),
				)
				if err != nil {
					t.Fatalf("seed=%d Open failed: %v", seed, err)
				}
				return w
			}

			w := openWAL()

			// Ground-truth oracle of all acknowledged (durable) records by LSN.
			ackedByLSN := make(map[uint64]wal.Record)
			// All attempted records (including buffered/indeterminate) by LSN,
			// so if an un-acknowledged write survived a crash we can still verify
			// its exact bytes and PrefixHash!
			allAttempted := make(map[uint64]wal.Record)
			shardTerm := make([]uint64, numShards)
			for i := range shardTerm {
				shardTerm[i] = 1
			}
			// shardLast is the last staged term and LSN of each shard, which a
			// term barrier must name as its PrevTerm and PrevLSN.
			shardLast := make(map[uint32]wal.ShardState)
			stageRec := func(r wal.Record) {
				shardLast[r.ShardID] = wal.ShardState{
					ShardID:    r.ShardID,
					LastTerm:   r.Term,
					DurableLSN: r.LSN,
				}
			}
			shardCheckpoints := make(map[uint32]uint64)
			var maxAckedLSN uint64

			// Track currently staged (un-flushed under T_wal > 0) records.
			var stagedBatch []wal.Record
			promoteStagedToAcked := func(upToLSN uint64) {
				var remaining []wal.Record
				for _, r := range stagedBatch {
					if r.LSN <= upToLSN {
						ackedByLSN[r.LSN] = r
						if r.LSN > maxAckedLSN {
							maxAckedLSN = r.LSN
						}
					} else {
						remaining = append(remaining, r)
					}
				}
				stagedBatch = remaining
			}

			verifyRecovered := func(w *wal.WAL, stage string) {
				oldest := w.OldestRetainedLSN()
				durable := w.DurableLSN()

				if durable < maxAckedLSN {
					t.Fatalf("seed=%d (%s): DATA LOSS! recovered DurableLSN=%d < maxAckedLSN=%d", seed, stage, durable, maxAckedLSN)
				}

				replayed := make(map[uint64]wal.Record)
				perShardGot := make(map[uint32][]wal.Record)
				perShardPrevHash := make(map[uint32]uint64)
				var prevLSN uint64

				if err := w.Replay(1, func(r wal.Record) error {
					if r.LSN <= prevLSN {
						t.Fatalf("seed=%d (%s): non-monotonic LSN %d after %d", seed, stage, r.LSN, prevLSN)
					}
					prevLSN = r.LSN

					// Verify PrefixHash continuity on every consecutive record per shard.
					if prevHash, seen := perShardPrevHash[r.ShardID]; seen {
						wantHash := wal.NextPrefixHash(prevHash, r.Term, r.LSN, r.Type, r.Payload)
						if r.PrefixHash != wantHash {
							t.Fatalf("seed=%d (%s): shard %d lsn %d PrefixHash mismatch got=0x%x want=0x%x",
								seed, stage, r.ShardID, r.LSN, r.PrefixHash, wantHash)
						}
					}
					perShardPrevHash[r.ShardID] = r.PrefixHash

					// Every recovered record must match an attempted record verbatim (zero corruption!).
					orig, ok := allAttempted[r.LSN]
					if !ok {
						t.Fatalf("seed=%d (%s): phantom/corrupt record LSN %d never written", seed, stage, r.LSN)
					}
					if orig.Type != r.Type || orig.ShardID != r.ShardID || orig.Term != r.Term || !bytes.Equal(orig.Payload, r.Payload) {
						t.Fatalf("seed=%d (%s): corrupt record content at LSN %d", seed, stage, r.LSN)
					}

					replayed[r.LSN] = r
					perShardGot[r.ShardID] = append(perShardGot[r.ShardID], r)
					return nil
				}); err != nil {
					t.Fatalf("seed=%d (%s): Replay failed: %v", seed, stage, err)
				}

				// Verify ZERO lost acknowledged records with LSN >= oldest.
				for lsn, want := range ackedByLSN {
					if oldest > 0 && lsn < oldest {
						continue
					}
					got, ok := replayed[lsn]
					if !ok {
						t.Fatalf("seed=%d (%s): LOST acknowledged record LSN %d (oldest=%d durable=%d)", seed, stage, lsn, oldest, durable)
					}
					if got.Type != want.Type || got.ShardID != want.ShardID || got.Term != want.Term || !bytes.Equal(got.Payload, want.Payload) {
						t.Fatalf("seed=%d (%s): acknowledged record LSN %d mutated", seed, stage, lsn)
					}
				}

				// Any extra valid durable records that survived an indeterminate error
				// become acknowledged going forward.
				for lsn, r := range replayed {
					ackedByLSN[lsn] = r
					if lsn > maxAckedLSN {
						maxAckedLSN = lsn
					}
				}
				// Prune any attempted records > durable that were dropped on crash.
				for lsn := range allAttempted {
					if lsn > durable {
						delete(allAttempted, lsn)
					}
				}
				stagedBatch = nil

				// Verify ReplayShard matches Replay for every shard.
				for s := uint32(0); s < numShards; s++ {
					var shardGot []wal.Record
					if err := w.ReplayShard(s, 1, func(r wal.Record) error {
						shardGot = append(shardGot, r)
						return nil
					}); err != nil {
						t.Fatalf("seed=%d (%s): ReplayShard(%d) failed: %v", seed, stage, s, err)
					}
					wantSlice := perShardGot[s]
					if len(shardGot) != len(wantSlice) {
						t.Fatalf("seed=%d (%s): ReplayShard(%d) len=%d want=%d", seed, stage, s, len(shardGot), len(wantSlice))
					}
					for i := range wantSlice {
						if shardGot[i].LSN != wantSlice[i].LSN || shardGot[i].PrefixHash != wantSlice[i].PrefixHash || !bytes.Equal(shardGot[i].Payload, wantSlice[i].Payload) {
							t.Fatalf("seed=%d (%s): ReplayShard(%d)[%d] mismatch", seed, stage, s, i)
						}
					}
				}

				if handles := fs.Stats().OpenHandles; handles > 1 {
					t.Fatalf("seed=%d (%s): leaked OpenHandles=%d (want <= 1)", seed, stage, handles)
				}

				// Staged records that the crash dropped are gone, and a barrier
				// that failed with an I/O error can still be on disk.
				clear(shardLast)
				for s, st := range w.AllShardStates() {
					shardLast[s] = st
					shardTerm[s] = max(shardTerm[s], st.LastTerm)
				}
			}

			const steps = 120
			for step := 0; step < steps; step++ {
				clk.Advance(time.Duration(1+rng.IntN(15)) * time.Millisecond)

				op := rng.IntN(100)
				switch {
				case op < 45:
					// Append single record (occasionally with compressible or random payload).
					shard := uint32(rng.IntN(numShards))
					var payload []byte
					if rng.Chance(0.5) {
						payload = bytes.Repeat([]byte{byte('a' + rng.IntN(26))}, 16+rng.IntN(160))
					} else {
						payload = rng.Bytes(8 + rng.IntN(140))
					}
					rt := wal.RecordType(1 + rng.IntN(14))
					if rt == wal.RecTermBarrier {
						rt = wal.RecSaveStep
					}
					rec := wal.Record{
						Type:    rt,
						ShardID: shard,
						Term:    shardTerm[shard],
						Payload: payload,
					}
					lsn, err := w.Append(rec)
					if err != nil {
						if !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("seed=%d step=%d unexpected Append err: %v", seed, step, err)
						}
						// Halted (e.g. ENOSPC); crash & recover below.
						fs.SetCapacityLimit(0)
						fs.Crash(modes[rng.IntN(len(modes))])
						w = openWAL()
						verifyRecovered(w, fmt.Sprintf("step=%d-post-halt", step))
						continue
					}
					rec.LSN = lsn
					allAttempted[lsn] = rec
					stagedBatch = append(stagedBatch, rec)
					stageRec(rec)
					promoteStagedToAcked(w.DurableLSN())

				case op < 62:
					// AppendBatch of 2..5 records.
					n := 2 + rng.IntN(4)
					batch := make([]wal.Record, n)
					for i := 0; i < n; i++ {
						shard := uint32(rng.IntN(numShards))
						batch[i] = wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: shard,
							Term:    shardTerm[shard],
							Payload: rng.Bytes(12 + rng.IntN(80)),
						}
					}
					prevStaged := w.StagedLSN()
					lastLSN, err := w.AppendBatch(batch)
					if err != nil {
						if !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("seed=%d step=%d unexpected AppendBatch err: %v", seed, step, err)
						}
						fs.SetCapacityLimit(0)
						fs.Crash(modes[rng.IntN(len(modes))])
						w = openWAL()
						verifyRecovered(w, fmt.Sprintf("step=%d-batch-halt", step))
						continue
					}
					for i := range batch {
						batch[i].LSN = prevStaged + uint64(i+1)
						allAttempted[batch[i].LSN] = batch[i]
						stagedBatch = append(stagedBatch, batch[i])
						stageRec(batch[i])
					}
					if lastLSN != prevStaged+uint64(n) {
						t.Fatalf("seed=%d step=%d lastLSN=%d want %d", seed, step, lastLSN, prevStaged+uint64(n))
					}
					promoteStagedToAcked(w.DurableLSN())

				case op < 72:
					// AppendTermBarrier (always immediate Fdatasync!).
					shard := uint32(rng.IntN(numShards))
					prevTerm := shardLast[shard].LastTerm
					prevLSN := shardLast[shard].DurableLSN
					newTerm := shardTerm[shard] + 1
					lsn, err := w.AppendTermBarrier(shard, newTerm, prevTerm, prevLSN)
					if err != nil {
						if !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("seed=%d step=%d unexpected TermBarrier err: %v", seed, step, err)
						}
						fs.SetCapacityLimit(0)
						fs.Crash(modes[rng.IntN(len(modes))])
						w = openWAL()
						verifyRecovered(w, fmt.Sprintf("step=%d-tb-halt", step))
						continue
					}
					shardTerm[shard] = newTerm
					rec := wal.Record{
						Type:    wal.RecTermBarrier,
						ShardID: shard,
						Term:    newTerm,
						LSN:     lsn,
						Payload: wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: newTerm, PrevTerm: prevTerm, PrevLSN: prevLSN}),
					}
					allAttempted[lsn] = rec
					stagedBatch = append(stagedBatch, rec)
					stageRec(rec)
					promoteStagedToAcked(w.DurableLSN())

				case op < 80:
					// Toggle T_wal live or Flush.
					if rng.Chance(0.5) {
						if rng.Chance(0.5) {
							w.SetWALDelay(0)
						} else {
							w.SetWALDelay(time.Duration(5+rng.IntN(40)) * time.Millisecond)
						}
					} else {
						if err := w.Flush(); err != nil && !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("seed=%d step=%d unexpected Flush err: %v", seed, step, err)
						}
						promoteStagedToAcked(w.DurableLSN())
					}

				case op < 88:
					// Advance checkpoints and Reclaim.
					durable := w.DurableLSN()
					if durable > 2 {
						for s := uint32(0); s < numShards; s++ {
							if rng.Chance(0.7) {
								cand := uint64(1 + rng.Int64N(int64(durable)))
								if cand > shardCheckpoints[s] {
									shardCheckpoints[s] = cand
								}
							}
						}
					}
					keep := int64(0)
					if rng.Chance(0.4) {
						keep = segBytes
					}
					if _, err := w.Reclaim(func(s uint32) uint64 { return shardCheckpoints[s] }, keep); err != nil {
						if !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("seed=%d step=%d unexpected Reclaim err: %v", seed, step, err)
						}
						fs.Crash(modes[rng.IntN(len(modes))])
						w = openWAL()
						verifyRecovered(w, fmt.Sprintf("step=%d-reclaim-halt", step))
					}

				case op < 94:
					// Simulate ENOSPC fault -> verify WAL halts cleanly, then recover & reclaim.
					curBytes := fs.Stats().TotalDurableBytes
					fs.SetCapacityLimit(curBytes + 16)
					enospcRec := wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 0,
						Term:    shardTerm[0],
						Payload: bytes.Repeat([]byte("n"), 256),
					}
					var err error
					enospcRec.LSN, err = w.Append(enospcRec)
					if err != nil {
						if !errors.Is(err, wal.ErrWALHalted) {
							t.Fatalf("seed=%d step=%d ENOSPC expected ErrWALHalted, got %v", seed, step, err)
						}
						// Reopen STILL under capacity limit (Open must succeed without writing!)
						_ = w.Close()
						fs.Crash(sim.PowerLossDropAll)
						w = openWAL()
						verifyRecovered(w, fmt.Sprintf("step=%d-enospc", step))
						// Reclaim to free space, then lift limit.
						fs.SetCapacityLimit(0)
					} else {
						stageRec(enospcRec)
						// Under T_wal > 0, Append only staged in memory; flush to hit ENOSPC.
						if fErr := w.Flush(); fErr != nil {
							if !errors.Is(fErr, wal.ErrWALHalted) {
								t.Fatalf("seed=%d step=%d ENOSPC flush expected ErrWALHalted, got %v", seed, step, fErr)
							}
							_ = w.Close()
							fs.Crash(sim.PowerLossDropAll)
							w = openWAL()
							verifyRecovered(w, fmt.Sprintf("step=%d-enospc-flush", step))
						} else {
							promoteStagedToAcked(w.DurableLSN())
						}
						fs.SetCapacityLimit(0)
					}

				default:
					// Abrupt SIGKILL crash with one of the 3 PowerLossModes!
					// Also occasionally inject an un-fdatasynced garbage write or bit-rot
					// on a sealed segment (asserting detection) before clearing.
					mode := modes[rng.IntN(len(modes))]
					if rng.Chance(0.35) {
						// Inject an un-fdatasynced partial write at the tail of the latest segment
						// to exercise PowerLossTornPage / PowerLossReorderSubset tail recovery.
						names, _ := fs.List()
						segs := filterSegFiles(names)
						if len(segs) > 0 {
							last := segs[len(segs)-1]
							if f, oErr := fs.Open(last); oErr == nil {
								if sz, sErr := f.Size(); sErr == nil {
									_, _ = f.Pwrite(rng.Bytes(600), sz)
								}
								_ = f.Close()
							}
						}
					}

					// Abrupt crash without calling w.Close()!
					// Resetting clk models SIGKILL terminating the crashed
					// process's in-memory timers while preserving wall time.
					fs.Crash(mode)
					clk = sim.NewSimClock(clk.Now())

					// Optionally verify bit-rot detection on a sealed segment if one exists.
					if rng.Chance(0.2) {
						names, _ := fs.List()
						segs := filterSegFiles(names)
						if len(segs) >= 2 {
							target := segs[0]
							snap := fs.DurableSnapshot()
							// The first batch starts after the header and its
							// shard states, which are StateLen bytes long.
							dataOff := wal.SegmentHeaderSize
							if len(snap[target]) >= wal.SegmentHeaderSize {
								dataOff += int(binary.LittleEndian.Uint32(snap[target][36:40]))
							}
							if len(snap[target]) > dataOff+wal.BatchHeaderSize+4 {
								rotOff := int64(dataOff + wal.BatchHeaderSize + 1)
								fs.InjectBitRot(target, rotOff, 0x01)
								wCheck, openErr := wal.Open(fs,
									wal.WithClock(clk),
									wal.WithSegmentBytes(512),
									wal.WithMaxBatchBytes(200),
									wal.WithLZ4(true),
								)
								if openErr != nil {
									if !errors.Is(openErr, wal.ErrCorruptBatch) {
										t.Fatalf("seed=%d step=%d expected ErrCorruptBatch on injected bit-rot in %s@%d, got %v",
											seed, step, target, rotOff, openErr)
									}
								} else {
									if rErr := wCheck.Replay(1, func(wal.Record) error { return nil }); !errors.Is(rErr, wal.ErrCorruptBatch) {
										t.Fatalf("seed=%d step=%d expected ErrCorruptBatch on injected bit-rot in %s@%d, got %v",
											seed, step, target, rotOff, rErr)
									}
									_ = wCheck.Close()
								}
								fs.ClearBitRot(target)
							}
						}
					}

					w = openWAL()
					verifyRecovered(w, fmt.Sprintf("step=%d-crash-mode-%d", step, mode))
				}
			}

			// Final clean close + reopen + full verification.
			if err := w.Flush(); err != nil {
				t.Fatalf("seed=%d final Flush: %v", seed, err)
			}
			promoteStagedToAcked(w.DurableLSN())
			if err := w.Close(); err != nil {
				t.Fatalf("seed=%d final Close: %v", seed, err)
			}
			if handles := fs.Stats().OpenHandles; handles != 0 {
				t.Fatalf("seed=%d leaked OpenHandles=%d after Close", seed, handles)
			}

			wFinal := openWAL()
			verifyRecovered(wFinal, "final")
			if err := wFinal.Close(); err != nil {
				t.Fatalf("seed=%d wFinal Close: %v", seed, err)
			}
			if handles := fs.Stats().OpenHandles; handles != 0 {
				t.Fatalf("seed=%d leaked OpenHandles=%d after final Close", seed, handles)
			}
		})
	}
}

func TestWALOSFileStoreSmoke(t *testing.T) {
	store, err := sys.NewOSFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewOSFileStore: %v", err)
	}

	w, err := wal.Open(store, wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	for i := 0; i < 20; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i % 3),
			Term:    1,
			Payload: bytes.Repeat([]byte("os-test-"), 12),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	// shard 0 wrote every third record, so its last LSN is 19.
	if _, err := w.AppendTermBarrier(0, 2, 1, 19); err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(store, wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if w2.DurableLSN() != 21 {
		t.Fatalf("DurableLSN=%d, want 21", w2.DurableLSN())
	}
	var count int
	if err := w2.Replay(1, func(r wal.Record) error {
		count++
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if count != 21 {
		t.Fatalf("Replayed %d records, want 21", count)
	}
}

func TestWALCorruptTrailerFooterOffOverflowNoPanic(t *testing.T) {
	makeOverflowTrailer := func(fileSize int64) [wal.SegmentTrailerSize]byte {
		const maxU32 = uint64(0xFFFFFFFF)
		// Choose FooterOff so FooterOff + uint64(FooterLen) wraps uint64 back to
		// uint64(fileSize - SegmentTrailerSize), bypassing a naive addition check.
		target := uint64(fileSize - wal.SegmentTrailerSize)
		overflowOff := target - maxU32 // wraps to 0xFFFFFFFF_00000000 + target + 1

		var tr [wal.SegmentTrailerSize]byte
		binary.LittleEndian.PutUint64(tr[0:8], overflowOff)
		binary.LittleEndian.PutUint32(tr[8:12], uint32(maxU32))
		binary.LittleEndian.PutUint32(tr[12:16], 0)
		copy(tr[16:20], []byte("IEND"))
		binary.LittleEndian.PutUint16(tr[20:22], 1)
		binary.LittleEndian.PutUint16(tr[22:24], 0)
		return tr
	}

	t.Run("sealed_segment_overflow_trailer", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(1001))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 6; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: uint32(1 + i%2),
				Term:    1,
				Payload: bytes.Repeat([]byte("o"), 80),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if w.Stats().SealedSegments < 1 {
			t.Fatalf("expected >= 1 sealed segment")
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Overwrite wal-00000001.seg's trailer with an overflow-wrapping FooterOff + FooterLen=0xFFFFFFFF.
		f, err := fs.Open("wal-00000001.seg")
		if err != nil {
			t.Fatalf("fs.Open seg1: %v", err)
		}
		sz, err := f.Size()
		if err != nil {
			t.Fatalf("f.Size: %v", err)
		}
		tr := makeOverflowTrailer(sz)
		if _, err := f.Pwrite(tr[:], sz-wal.SegmentTrailerSize); err != nil {
			t.Fatalf("Pwrite corrupt trailer: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()

		// Open must NOT allocate 4 GiB or panic; it falls back to batch scan and recovers all 6 records.
		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen after corrupt overflow trailer: %v", err)
		}
		defer func() { _ = w2.Close() }()

		var count int
		if err := w2.Replay(1, func(r wal.Record) error {
			count++
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if count != 6 {
			t.Fatalf("replayed %d records, want 6", count)
		}
	})

	t.Run("active_segment_trailing_overflow_trailer", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(1002))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 3; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("rec-%d", i)),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Append a bogus overflow trailer to the active segment tail.
		f, err := fs.Open("wal-00000001.seg")
		if err != nil {
			t.Fatalf("fs.Open seg1: %v", err)
		}
		sz, err := f.Size()
		if err != nil {
			t.Fatalf("f.Size: %v", err)
		}
		newSize := sz + wal.SegmentTrailerSize
		tr := makeOverflowTrailer(newSize)
		if _, err := f.Pwrite(tr[:], sz); err != nil {
			t.Fatalf("Pwrite trailing corrupt trailer: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen active segment with overflow trailer: %v", err)
		}
		defer func() { _ = w2.Close() }()

		if w2.DurableLSN() != 3 {
			t.Fatalf("DurableLSN=%d, want 3", w2.DurableLSN())
		}
	})
}

func TestWALReclaimAllPriorSegmentsPreservesDurableLSNAcrossRestart(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(1101))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(256),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write records until segments 1 and 2 are sealed and segment 3 is an empty active segment.
	var lastLSN uint64
	for w.Stats().SealedSegments < 2 {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(1 + (lastLSN % 3)),
			Term:    1,
			Payload: bytes.Repeat([]byte("r"), 96),
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		lastLSN = lsn
	}

	st := w.Stats()
	if st.Segments != 3 || st.SealedSegments != 2 {
		t.Fatalf("expected 3 segments (2 sealed, 1 empty active), got segments=%d sealed=%d", st.Segments, st.SealedSegments)
	}
	if spans, ok := w.SegmentSpans(3); !ok || len(spans) != 0 {
		t.Fatalf("expected empty active segment 3, ok=%v spans=%d", ok, len(spans))
	}

	// Reclaim both sealed segments (1 & 2), leaving ONLY the empty active segment 3.
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return lastLSN + 1 }, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed != 2 {
		t.Fatalf("reclaimed=%d, want 2", reclaimed)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen with ONLY the empty active segment 3 on disk.
	w2, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(256),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if w2.DurableLSN() != lastLSN {
		t.Fatalf("reopened DurableLSN=%d, want %d (must not reset to 0)", w2.DurableLSN(), lastLSN)
	}
	if w2.StagedLSN() != lastLSN {
		t.Fatalf("reopened StagedLSN=%d, want %d (must not reset to 0)", w2.StagedLSN(), lastLSN)
	}
	if w2.OldestRetainedLSN() != lastLSN+1 {
		t.Fatalf("reopened OldestRetainedLSN=%d, want %d", w2.OldestRetainedLSN(), lastLSN+1)
	}

	// Next assigned LSN must remain strictly monotonic (lastLSN + 1, NEVER 1).
	nextLSN, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    2,
		Payload: []byte("after-empty-restart"),
	})
	if err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	if nextLSN != lastLSN+1 {
		t.Fatalf("nextLSN=%d, want %d", nextLSN, lastLSN+1)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close w2: %v", err)
	}

	// Second reopen verifies the new record replays cleanly at lastLSN+1.
	w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen w3: %v", err)
	}
	defer func() { _ = w3.Close() }()

	if w3.DurableLSN() != lastLSN+1 {
		t.Fatalf("w3 DurableLSN=%d, want %d", w3.DurableLSN(), lastLSN+1)
	}
	var got []wal.Record
	if err := w3.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay w3: %v", err)
	}
	if len(got) != 1 || got[0].LSN != lastLSN+1 || string(got[0].Payload) != "after-empty-restart" {
		t.Fatalf("unexpected replayed records: %+v", got)
	}
}

func TestWALAppendSyncBypassesDelay(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(1201))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(10*time.Second),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Flush/FlushSync when empty must be an O(1) no-op with zero disk I/O.
	if err := w.Flush(); err != nil {
		t.Fatalf("empty Flush: %v", err)
	}
	if err := w.FlushSync(); err != nil {
		t.Fatalf("empty FlushSync: %v", err)
	}
	if st := fs.Stats(); st.FdatasyncCount != 0 || st.BytesWritten != 0 {
		t.Fatalf("expected 0 I/O on empty Flush, got fdatasync=%d bytesWritten=%d", st.FdatasyncCount, st.BytesWritten)
	}

	// stage two records under 10s WALDelay (not durable yet).
	for i := 0; i < 2; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("staged-%d", i)),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	if w.DurableLSN() != 0 || w.StagedLSN() != 2 {
		t.Fatalf("expected durable=0 staged=2, got durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
	}
	if fs.Stats().FdatasyncCount != 0 {
		t.Fatalf("expected 0 Fdatasync while staged, got %d", fs.Stats().FdatasyncCount)
	}

	// AppendSync must flush staged records + new record immediately without advancing clock!
	lsn3, err := w.AppendSync(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("sync-3"),
	})
	if err != nil {
		t.Fatalf("AppendSync 3: %v", err)
	}
	if lsn3 != 3 || w.DurableLSN() != 3 || w.StagedLSN() != 3 {
		t.Fatalf("after AppendSync 3: lsn=%d durable=%d staged=%d", lsn3, w.DurableLSN(), w.StagedLSN())
	}
	syncAfter3 := fs.Stats().FdatasyncCount
	if syncAfter3 == 0 {
		t.Fatalf("expected FdatasyncCount > 0 after AppendSync")
	}

	// AppendSync with nothing pending must also flush immediately under 10s delay.
	lsn4, err := w.AppendSync(wal.Record{
		Type:    wal.RecUpdateMeta,
		ShardID: 2,
		Term:    1,
		Payload: []byte("sync-4"),
	})
	if err != nil {
		t.Fatalf("AppendSync 4: %v", err)
	}
	if lsn4 != 4 || w.DurableLSN() != 4 {
		t.Fatalf("after AppendSync 4: lsn=%d durable=%d", lsn4, w.DurableLSN())
	}
	syncAfter4 := fs.Stats().FdatasyncCount
	if syncAfter4 <= syncAfter3 {
		t.Fatalf("expected FdatasyncCount to increase on second AppendSync (%d -> %d)", syncAfter3, syncAfter4)
	}

	// Empty Flush after AppendSync must still perform zero extra Fdatasyncs.
	if err := w.Flush(); err != nil {
		t.Fatalf("post-sync empty Flush: %v", err)
	}
	if fs.Stats().FdatasyncCount != syncAfter4 {
		t.Fatalf("expected no Fdatasync on empty Flush (%d -> %d)", syncAfter4, fs.Stats().FdatasyncCount)
	}

	// Simulate abrupt power loss without Close: all 4 records must be durable!
	fs.Crash(sim.PowerLossDropAll)
	w2, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Reopen after crash: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if w2.DurableLSN() != 4 {
		t.Fatalf("recovered DurableLSN=%d, want 4", w2.DurableLSN())
	}
	var got []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != 4 || string(got[2].Payload) != "sync-3" || string(got[3].Payload) != "sync-4" {
		t.Fatalf("unexpected recovered records: %+v", got)
	}
}

func TestWALTrailingSegmentHeaderBitRotFailsClosed(t *testing.T) {
	t.Run("sole_non_empty_segment_header_bitrot_fails_closed", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(1301))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 5; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: uint32(1 + i%2),
				Term:    1,
				Payload: []byte(fmt.Sprintf("durable-record-%d", i)),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		snap := fs.DurableSnapshot()
		if sz := len(snap["wal-00000001.seg"]); sz <= wal.SegmentHeaderSize {
			t.Fatalf("expected non-empty segment > %d bytes, got %d", wal.SegmentHeaderSize, sz)
		}

		// Test 1-bit flips across the 48-byte segment header (magic, SegmentID, BaseLSN, CRC, StateLen, SealNonce).
		for _, off := range []int64{0, 4, 8, 24, 32, 39, 47} {
			fs.InjectBitRot("wal-00000001.seg", off, 0x01)
			_, openErr := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
			if !errors.Is(openErr, wal.ErrCorruptSegment) {
				t.Fatalf("bit-rot at header offset %d: expected ErrCorruptSegment, got %v", off, openErr)
			}
			// Segment file MUST NOT be deleted on header bit-rot.
			names, err := fs.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			segs := filterSegFiles(names)
			if len(segs) != 1 || segs[0] != "wal-00000001.seg" {
				t.Fatalf("bit-rot at header offset %d: segment was deleted or altered, files=%v", off, names)
			}
			fs.ClearBitRot("wal-00000001.seg")
		}

		// Clearing bit-rot proves the segment remained intact on disk with all 5 records.
		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen after clearing bit-rot: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != 5 {
			t.Fatalf("DurableLSN=%d, want 5", w2.DurableLSN())
		}
	})

	t.Run("trailing_non_empty_segment_after_sealed_fails_closed", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(1302))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Write until segment 1 seals and segment 2 is created, then write a durable record to segment 2.
		for w.Stats().SealedSegments < 1 {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte("a"), 96),
			}); err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
		lastLSN, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("trailing-seg-durable"),
		})
		if err != nil {
			t.Fatalf("Append trailing: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		fs.InjectBitRot("wal-00000002.seg", 12, 0x02)
		if _, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false)); !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment for corrupt non-empty trailing segment, got %v", err)
		}
		names, err := fs.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		segs := filterSegFiles(names)
		if len(segs) != 2 || segs[1] != "wal-00000002.seg" {
			t.Fatalf("expected wal-00000002.seg preserved, got files=%v", names)
		}
		fs.ClearBitRot("wal-00000002.seg")

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen after clearing bit-rot: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != lastLSN {
			t.Fatalf("DurableLSN=%d, want %d", w2.DurableLSN(), lastLSN)
		}
	})

	t.Run("orphan_torn_trailing_segment_le_header_size_recovers_cleanly", func(t *testing.T) {
		cases := []struct {
			name string
			data []byte
		}{
			{name: "empty_0B", data: nil},
			{name: "truncated_12B", data: []byte("IWAL\x01\x00\x00\x00\x02\x00\x00\x00")},
			{name: "torn_full_header_bad_crc", data: bytes.Repeat([]byte{0x00}, wal.SegmentHeaderSize)},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(1310 + uint64(idx)))
				clk := sim.NewSimClock(time.Time{})

				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				if _, err := w.Append(wal.Record{
					Type:    wal.RecCreateRun,
					ShardID: 1,
					Term:    1,
					Payload: []byte("kept"),
				}); err != nil {
					t.Fatalf("Append: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				f, err := fs.Open("wal-00000002.seg")
				if err != nil {
					t.Fatalf("create orphan: %v", err)
				}
				if len(tc.data) > 0 {
					if _, err := f.Pwrite(tc.data, 0); err != nil {
						t.Fatalf("Pwrite orphan: %v", err)
					}
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync orphan: %v", err)
				}
				_ = f.Close()
				if err := fs.SyncDir(); err != nil {
					t.Fatalf("SyncDir: %v", err)
				}

				w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
				if err != nil {
					t.Fatalf("Reopen with <= 40B orphan (%s): %v", tc.name, err)
				}
				defer func() { _ = w2.Close() }()

				if w2.DurableLSN() != 1 {
					t.Fatalf("DurableLSN=%d, want 1", w2.DurableLSN())
				}
				names, err := fs.List()
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				segs := filterSegFiles(names)
				if len(segs) != 1 || segs[0] != "wal-00000001.seg" {
					t.Fatalf("expected orphan removed, got files=%v", names)
				}
			})
		}
	})

	t.Run("sole_remaining_empty_active_segment_after_reclaim_fails_closed", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(1320))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		lsn1, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("initial"),
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		barrierLSN, err := w.AppendTermBarrier(1, 7, 1, lsn1)
		if err != nil {
			t.Fatalf("AppendTermBarrier: %v", err)
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if n, err := w.Reclaim(func(uint32) uint64 { return math.MaxUint64 }, 0); err != nil || n != 1 {
			t.Fatalf("Reclaim: n=%d err=%v, want 1 nil", n, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Only the empty active segment wal-00000002.seg remains, carrying BaseLSN and LastTerm=7.
		names, err := fs.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		segs := filterSegFiles(names)
		if len(segs) != 1 || segs[0] != "wal-00000002.seg" {
			t.Fatalf("expected only wal-00000002.seg remaining, got %v", names)
		}

		// Bit-rot on its header MUST fail closed with ErrCorruptSegment and MUST NOT delete the file.
		fs.InjectBitRot("wal-00000002.seg", 12, 0x04)
		if _, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false)); !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment on sole remaining empty active segment bit-rot, got %v", err)
		}
		names, err = fs.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		segs = filterSegFiles(names)
		if len(segs) != 1 || segs[0] != "wal-00000002.seg" {
			t.Fatalf("sole remaining active segment was deleted on header bit-rot: files=%v", names)
		}
		fs.ClearBitRot("wal-00000002.seg")

		// Clearing bit-rot confirms BaseLSN and LastTerm floor survived intact.
		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen after clearing bit-rot: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != barrierLSN {
			t.Fatalf("DurableLSN=%d, want %d", w2.DurableLSN(), barrierLSN)
		}
		if st, ok := w2.ShardState(1); !ok || st.LastTerm != 7 {
			t.Fatalf("ShardState(1) = %+v ok=%v, want LastTerm 7", st, ok)
		}
	})
}

func TestWALStatsSealedMaxLSN(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(1401))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Fresh WAL has no segments and SealedMaxLSN == 0.
	if st := w.Stats(); st.SealedSegments != 0 || st.SealedMaxLSN != 0 {
		t.Fatalf("fresh WAL: SealedSegments=%d SealedMaxLSN=%d, want 0, 0", st.SealedSegments, st.SealedMaxLSN)
	}

	// Appending to the active segment without sealing keeps SealedMaxLSN == 0.
	lsn1, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("small")})
	if err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if st := w.Stats(); st.SealedSegments != 0 || st.SealedMaxLSN != 0 || st.DurableLSN != lsn1 {
		t.Fatalf("before rotation: got %+v", st)
	}

	// Write until the first segment seals and rotates.
	var firstSealedMax uint64
	for w.Stats().SealedSegments == 0 {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("s"), 96),
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		firstSealedMax = lsn
	}

	if st := w.Stats(); st.SealedSegments != 1 || st.SealedMaxLSN != firstSealedMax {
		t.Fatalf("after 1st rotation: SealedSegments=%d SealedMaxLSN=%d, want 1, %d", st.SealedSegments, st.SealedMaxLSN, firstSealedMax)
	}

	// Writing a small record into the new active segment must NOT advance SealedMaxLSN.
	activeLSN, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("active-only")})
	if err != nil {
		t.Fatalf("Append active: %v", err)
	}
	if st := w.Stats(); st.SealedSegments != 1 || st.SealedMaxLSN != firstSealedMax || st.DurableLSN != activeLSN {
		t.Fatalf("after active append: SealedSegments=%d SealedMaxLSN=%d DurableLSN=%d, want 1, %d, %d",
			st.SealedSegments, st.SealedMaxLSN, st.DurableLSN, firstSealedMax, activeLSN)
	}

	// Rotate a second segment and verify SealedMaxLSN advances to the newest sealed segment's MaxLSN.
	var secondSealedMax uint64
	for w.Stats().SealedSegments < 2 {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: bytes.Repeat([]byte("t"), 96),
		})
		if err != nil {
			t.Fatalf("Append seg2: %v", err)
		}
		secondSealedMax = lsn
	}
	if st := w.Stats(); st.SealedSegments != 2 || st.SealedMaxLSN != secondSealedMax {
		t.Fatalf("after 2nd rotation: SealedSegments=%d SealedMaxLSN=%d, want 2, %d", st.SealedSegments, st.SealedMaxLSN, secondSealedMax)
	}

	// Verify SealedMaxLSN persists across Close + Open.
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if st := w2.Stats(); st.SealedSegments != 2 || st.SealedMaxLSN != secondSealedMax {
		t.Fatalf("after reopen: SealedSegments=%d SealedMaxLSN=%d, want 2, %d", st.SealedSegments, st.SealedMaxLSN, secondSealedMax)
	}

	// Reclaiming all sealed segments resets SealedMaxLSN back to 0.
	reclaimed, err := w2.Reclaim(func(uint32) uint64 { return secondSealedMax + 1 }, 0)
	if err != nil || reclaimed != 2 {
		t.Fatalf("Reclaim: reclaimed=%d err=%v, want 2, nil", reclaimed, err)
	}
	if st := w2.Stats(); st.SealedSegments != 0 || st.SealedMaxLSN != 0 {
		t.Fatalf("after reclaim all: SealedSegments=%d SealedMaxLSN=%d, want 0, 0", st.SealedSegments, st.SealedMaxLSN)
	}
}

func TestWALScratchReuseAndLargeBurstRoundTrip(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(4242))
	clk := sim.NewSimClock(time.Time{})
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithWALDelay(time.Millisecond), wal.WithLZ4(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Normal small records staged together into pendingArena, then flushed.
	small := bytes.Repeat([]byte("a"), 512)
	for i := 0; i < 64; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i % 4),
			Term:    1,
			Payload: small,
		}); err != nil {
			t.Fatalf("Append small %d: %v", i, err)
		}
	}
	// Oversized 3 MiB record (> 2 MiB walScratchMaxCap) triggers early flush and
	// releases oversized scratch buffers afterwards.
	big := bytes.Repeat([]byte("B"), 3<<20)
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: big,
	}); err != nil {
		t.Fatalf("Append big: %v", err)
	}
	// Follow up with another small record after scratch shrink.
	if _, err := w.AppendSync(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 2,
		Term:    1,
		Payload: []byte("after-big"),
	}); err != nil {
		t.Fatalf("AppendSync after big: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	count := 0
	var gotBigLen int
	var gotLast []byte
	if err := w2.Replay(0, func(r wal.Record) error {
		count++
		if count == 65 {
			gotBigLen = len(r.Payload)
		}
		if count == 66 {
			gotLast = append([]byte(nil), r.Payload...)
		}
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if count != 66 || gotBigLen != len(big) || string(gotLast) != "after-big" {
		t.Fatalf("replay mismatch: count=%d bigLen=%d last=%q", count, gotBigLen, string(gotLast))
	}
}

// hookFileStore wraps a sys.FileStore to intercept Pwrite, Truncate, Fdatasync,
// and SyncDir calls for deterministic fault injection, ordering verification,
// and latency simulation in tests.
type hookFileStore struct {
	sys.FileStore
	onPwrite    func(name string, off int64, n int) error
	onTruncate  func(name string, size int64) error
	onFdatasync func() error
	onSyncDir   func() error
}

func (h *hookFileStore) Open(name string) (sys.File, error) {
	f, err := h.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &hookFile{
		File:        f,
		name:        name,
		onPwrite:    h.onPwrite,
		onTruncate:  h.onTruncate,
		onFdatasync: h.onFdatasync,
	}, nil
}

func (h *hookFileStore) SyncDir() error {
	if h.onSyncDir != nil {
		if err := h.onSyncDir(); err != nil {
			return err
		}
	}
	return h.FileStore.SyncDir()
}

type hookFile struct {
	sys.File
	name        string
	onPwrite    func(name string, off int64, n int) error
	onTruncate  func(name string, size int64) error
	onFdatasync func() error
}

func (hf *hookFile) Pwrite(p []byte, off int64) (int, error) {
	if hf.onPwrite != nil {
		if err := hf.onPwrite(hf.name, off, len(p)); err != nil {
			return 0, err
		}
	}
	return hf.File.Pwrite(p, off)
}

func (hf *hookFile) Truncate(size int64) error {
	if hf.onTruncate != nil {
		if err := hf.onTruncate(hf.name, size); err != nil {
			return err
		}
	}
	return hf.File.Truncate(size)
}

func (hf *hookFile) Fdatasync() error {
	if hf.onFdatasync != nil {
		if err := hf.onFdatasync(); err != nil {
			return err
		}
	}
	return hf.File.Fdatasync()
}

// TestWALIdleShardFlushTimer checks that the clock timer flushes records
// staged under T_wal > 0 on an idle shard.  no later Append, Flush or Close is
// needed.
func TestWALIdleShardFlushTimer(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(5101))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithWALDelay(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	lsn, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("idle-shard-record"),
	})
	if err != nil || lsn != 1 {
		t.Fatalf("Append: lsn=%d err=%v", lsn, err)
	}
	if w.DurableLSN() != 0 || w.StagedLSN() != 1 {
		t.Fatalf("expected durable=0 staged=1 immediately after Append, got durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
	}

	// Advancing less than T_wal must not flush prematurely.
	clk.Advance(5 * time.Millisecond)
	if w.DurableLSN() != 0 {
		t.Fatalf("expected durable=0 at 5ms < 10ms, got %d", w.DurableLSN())
	}

	// Advancing past T_wal with NO further appends must automatically flush!
	clk.Advance(10 * time.Millisecond) // total 15ms >= 10ms
	if w.DurableLSN() != 1 {
		t.Fatalf("expected DurableLSN=1 after idle timer fired at 15ms, got %d", w.DurableLSN())
	}
	if st := w.Stats(); st.PendingRecords != 0 || st.BatchesWritten != 1 {
		t.Fatalf("unexpected stats after idle flush: %+v", st)
	}

	// Simulate abrupt power loss WITHOUT calling w.Close()!
	fs.Crash(sim.PowerLossDropAll)

	w2, err := wal.Open(fs, wal.WithClock(sim.NewSimClock(clk.Now())))
	if err != nil {
		t.Fatalf("Reopen after crash: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if w2.DurableLSN() != 1 {
		t.Fatalf("recovered DurableLSN=%d, want 1", w2.DurableLSN())
	}
	var got []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != 1 || string(got[0].Payload) != "idle-shard-record" {
		t.Fatalf("unexpected replayed records: %+v", got)
	}
}

// TestWALSetWALDelayDropFlushesIdleShard checks that a live SetWALDelay call
// flushes or reschedules the records staged on an idle shard.
func TestWALSetWALDelayDropFlushesIdleShard(t *testing.T) {
	t.Run("drop_to_zero_flushes_immediately", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(5102))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithWALDelay(10*time.Second),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("flush-on-zero"),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if w.DurableLSN() != 0 {
			t.Fatalf("expected durable=0 before SetWALDelay(0), got %d", w.DurableLSN())
		}

		// Dropping T_wal from 10s -> 0 must flush immediately with NO further appends.
		w.SetWALDelay(0)
		if w.DurableLSN() != 1 {
			t.Fatalf("expected DurableLSN=1 immediately after SetWALDelay(0), got %d", w.DurableLSN())
		}

		// Survives power loss without Close().
		fs.Crash(sim.PowerLossDropAll)
		w2, err := wal.Open(fs, wal.WithClock(sim.NewSimClock(clk.Now())))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != 1 {
			t.Fatalf("recovered DurableLSN=%d, want 1", w2.DurableLSN())
		}
	})

	t.Run("drop_to_shorter_delay_reschedules_timer", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(5103))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithWALDelay(10*time.Second),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("flush-on-5ms"),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if w.DurableLSN() != 0 {
			t.Fatalf("expected durable=0, got %d", w.DurableLSN())
		}

		// Drop 10s -> 5ms; must remain staged until 5ms elapses, then flush.
		w.SetWALDelay(5 * time.Millisecond)
		if w.DurableLSN() != 0 {
			t.Fatalf("expected durable=0 right after SetWALDelay(5ms), got %d", w.DurableLSN())
		}
		clk.Advance(6 * time.Millisecond)
		if w.DurableLSN() != 1 {
			t.Fatalf("expected DurableLSN=1 after advancing 6ms, got %d", w.DurableLSN())
		}

		// Survives power loss without Close().
		fs.Crash(sim.PowerLossDropAll)
		w2, err := wal.Open(fs, wal.WithClock(sim.NewSimClock(clk.Now())))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != 1 {
			t.Fatalf("recovered DurableLSN=%d, want 1", w2.DurableLSN())
		}
	})

	t.Run("drop_below_elapsed_age_flushes_immediately", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(5104))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithWALDelay(10*time.Second),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 3,
			Term:    1,
			Payload: []byte("already-expired"),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		clk.Advance(8 * time.Millisecond)
		if w.DurableLSN() != 0 {
			t.Fatalf("expected durable=0 at 8ms < 10s, got %d", w.DurableLSN())
		}

		// elapsed (8ms) >= newDelay (5ms): must flush immediately!
		w.SetWALDelay(5 * time.Millisecond)
		if w.DurableLSN() != 1 {
			t.Fatalf("expected DurableLSN=1 when elapsed >= newDelay, got %d", w.DurableLSN())
		}
	})
}

// TestWALReclaimNeverDeletesLastSegmentWhenActiveNil checks that Reclaim keeps
// the newest segment after a failed segment roll leaves w.active nil and every
// segment sealed.  without that segment, Open loses DurableLSN.
func TestWALReclaimNeverDeletesLastSegmentWhenActiveNil(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(5201))
	clk := sim.NewSimClock(time.Time{})

	var failSyncDir atomic.Bool
	hfs := &hookFileStore{
		FileStore: fs,
		onSyncDir: func() error {
			if failSyncDir.Swap(false) {
				return sim.ErrInjectedIO
			}
			return nil
		},
	}

	w, err := wal.Open(hfs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(256),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Seal segment 1 cleanly so we have >= 1 sealed segment + active segment 2.
	for w.Stats().SealedSegments < 1 {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("a"), 96),
		}); err != nil {
			t.Fatalf("Append seg1: %v", err)
		}
	}

	// Write 1 small record into segment 2 (below segmentBytes=256), then fail
	// SyncDir during openNewActiveSegmentLocked on the next record so segment 2
	// seals cleanly while segment 3 fails to activate (leaving w.active == nil).
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("b"), 60),
	}); err != nil {
		t.Fatalf("Append seg2 pre-roll: %v", err)
	}
	if w.Stats().SealedSegments != 1 {
		t.Fatalf("expected 1 sealed segment before triggering roll, got %d", w.Stats().SealedSegments)
	}
	failSyncDir.Store(true)
	lastLSN, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("c"), 128),
	})
	if err != nil {
		t.Fatalf("triggering Append should succeed since batch is durable before roll: %v", err)
	}
	if !w.Halted() {
		t.Fatalf("expected WAL halted after failed rotation SyncDir")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Simulate crash so the unsynced orphan segment 3 disappears, leaving ONLY
	// sealed segments 1 & 2 on disk. Reopening yields a healthy WAL with
	// w2.active == nil and all segments sealed!
	fs.Crash(sim.PowerLossDropAll)

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	st := w2.Stats()
	if st.Segments != 2 || st.SealedSegments != 2 {
		t.Fatalf("expected 2 sealed segments and active==nil, got segments=%d sealed=%d", st.Segments, st.SealedSegments)
	}
	if w2.DurableLSN() != lastLSN {
		t.Fatalf("DurableLSN=%d, want %d", w2.DurableLSN(), lastLSN)
	}

	// Reclaim with checkpoint above all LSNs and keepReplayBytes=0 MUST retain
	// at least the newest segment!
	reclaimed, err := w2.Reclaim(func(uint32) uint64 { return lastLSN + 100 }, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed != 1 {
		t.Fatalf("reclaimed=%d, want 1 (must retain last remaining segment)", reclaimed)
	}
	if st := w2.Stats(); st.Segments != 1 || st.SealedSegments != 1 {
		t.Fatalf("expected 1 segment remaining after Reclaim, got %+v", st)
	}
	if w2.PinnedSegments() != 0 {
		t.Fatalf("expected PinnedSegments=0, got %d", w2.PinnedSegments())
	}

	// Second Reclaim with only 1 segment left and active==nil must reclaim 0.
	reclaimed2, err := w2.Reclaim(func(uint32) uint64 { return lastLSN + 100 }, 0)
	if err != nil || reclaimed2 != 0 {
		t.Fatalf("second Reclaim: reclaimed=%d err=%v, want 0, nil", reclaimed2, err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close w2: %v", err)
	}

	// Reopen and verify DurableLSN is preserved (NEVER reset to 0/1!).
	w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen w3: %v", err)
	}
	defer func() { _ = w3.Close() }()
	if w3.DurableLSN() != lastLSN {
		t.Fatalf("w3 DurableLSN=%d, want %d", w3.DurableLSN(), lastLSN)
	}
	nextLSN, err := w3.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    2,
		Payload: []byte("post-reclaim-monotonic"),
	})
	if err != nil || nextLSN != lastLSN+1 {
		t.Fatalf("post-reclaim Append: lsn=%d err=%v, want %d, nil", nextLSN, err, lastLSN+1)
	}
}

// TestWALOpenFdatasyncsUnsealedActiveSegment checks that Open calls Fdatasync
// on a recovered unsealed active segment, also when it truncates nothing.  Open
// fails closed if Fdatasync returns an error.
func TestWALOpenFdatasyncsUnsealedActiveSegment(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(5301))
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("valid-%d", i)),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Segment is cleanly closed with valid records and zero trailing garbage
	// (validEnd == size, zero truncation needed). Inject an Fdatasync error on
	// Open: Open MUST call Fdatasync and fail closed with that error!
	fs.InjectSyncError(sim.ErrInjectedIO, 1)
	if _, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false)); !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("expected Open to fail with ErrInjectedIO on active segment Fdatasync failure, got %v", err)
	}
	if handles := fs.Stats().OpenHandles; handles != 0 {
		t.Fatalf("leaked OpenHandles=%d after failed Open", handles)
	}

	// Retry Open cleanly: FdatasyncCount must increment by 1 and recover all 3 records.
	syncBefore := fs.Stats().FdatasyncCount
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen cleanly: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if got := fs.Stats().FdatasyncCount; got != syncBefore+1 {
		t.Fatalf("expected FdatasyncCount to increment by 1 on Open (%d -> %d)", syncBefore, got)
	}
	if w2.DurableLSN() != 3 {
		t.Fatalf("DurableLSN=%d, want 3", w2.DurableLSN())
	}
}

// TestWALMidSegmentBitRotFailsClosed checks that bit-rot in a batch header or
// payload in the middle of an unsealed active segment fails with
// ErrCorruptSegment.  a silent truncate there drops the valid batches after
// it.  corruption in the last batch still truncates cleanly.
func TestWALMidSegmentBitRotFailsClosed(t *testing.T) {
	findBatchOffsets := func(t *testing.T, data []byte, want int) []int64 {
		t.Helper()
		var offs []int64
		pos := int64(wal.SegmentHeaderSize)
		for pos < int64(len(data)) {
			idx := bytes.Index(data[pos:], []byte("IBAT"))
			if idx < 0 {
				break
			}
			off := pos + int64(idx)
			compLen := int64(binary.LittleEndian.Uint32(data[off+8 : off+12]))
			offs = append(offs, off)
			pos = off + wal.BatchHeaderSize + compLen
		}
		if len(offs) != want {
			t.Fatalf("found %d batch offsets, want %d (offs=%v)", len(offs), want, offs)
		}
		return offs
	}

	for _, lz4Enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("lz4_%v", lz4Enabled), func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(5401))
			clk := sim.NewSimClock(time.Time{})

			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4Enabled))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			for i := 1; i <= 5; i++ {
				payload := bytes.Repeat([]byte(fmt.Sprintf("batch-%d-payload-", i)), 8)
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: uint32(i % 3),
					Term:    1,
					Payload: payload,
				}); err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			snap := fs.DurableSnapshot()
			segName := "wal-00000001.seg"
			segBytes := snap[segName]
			offs := findBatchOffsets(t, segBytes, 5)
			batch2Off := offs[1]
			batch5Off := offs[4]

			// 1. Header bit-flips in batch 2 (magic, CompressedLen, CRC32C) MUST fail closed!
			for _, rel := range []int64{0, 8, 20, 36} {
				fs.InjectBitRot(segName, batch2Off+rel, 0x01)
				_, openErr := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4Enabled))
				if !errors.Is(openErr, wal.ErrCorruptSegment) {
					t.Fatalf("batch 2 header bit-rot (rel=%d): expected ErrCorruptSegment, got %v", rel, openErr)
				}
				// File must NOT have been truncated on mid-segment corruption.
				if gotLen := len(fs.DurableSnapshot()[segName]); gotLen != len(segBytes) {
					t.Fatalf("batch 2 header bit-rot truncated segment: len=%d want %d", gotLen, len(segBytes))
				}
				fs.ClearBitRot(segName)
			}

			// 2. Payload bit-flip in batch 2 MUST fail closed!
			fs.InjectBitRot(segName, batch2Off+wal.BatchHeaderSize+4, 0x08)
			if _, openErr := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4Enabled)); !errors.Is(openErr, wal.ErrCorruptSegment) {
				t.Fatalf("batch 2 payload bit-rot: expected ErrCorruptSegment, got %v", openErr)
			}
			if gotLen := len(fs.DurableSnapshot()[segName]); gotLen != len(segBytes) {
				t.Fatalf("batch 2 payload bit-rot truncated segment: len=%d want %d", gotLen, len(segBytes))
			}
			fs.ClearBitRot(segName)

			// 3. Genuine tail corruption on batch 5 (the last batch) MUST truncate and recover batches 1..4!
			fs.InjectBitRot(segName, batch5Off+wal.BatchHeaderSize+2, 0x10)
			w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4Enabled))
			if err != nil {
				t.Fatalf("tail corruption on batch 5 should truncate cleanly, got %v", err)
			}
			defer func() { _ = w2.Close() }()
			if w2.DurableLSN() != 4 {
				t.Fatalf("after tail truncation of batch 5: DurableLSN=%d, want 4", w2.DurableLSN())
			}
			var replayed []uint64
			if err := w2.Replay(1, func(r wal.Record) error {
				replayed = append(replayed, r.LSN)
				return nil
			}); err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if len(replayed) != 4 || replayed[0] != 1 || replayed[3] != 4 {
				t.Fatalf("replayed LSNs=%v, want [1 2 3 4]", replayed)
			}
		})
	}
}

// TestWALPostSyncRotationFailureCommitsTriggeringBatchAndHaltsFuture checks
// that a sealAndRotateLocked failure after a durable Fdatasync returns nil to
// the triggering Append, so callers do not roll back a committed record.  the
// WAL halts for later appends, and reopen recovers the record.
func TestWALPostSyncRotationFailureCommitsTriggeringBatchAndHaltsFuture(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(5501))
	clk := sim.NewSimClock(time.Time{})

	var failOnSyncCall atomic.Int64
	var syncCalls atomic.Int64
	hfs := &hookFileStore{
		FileStore: fs,
		onFdatasync: func() error {
			n := syncCalls.Add(1)
			if target := failOnSyncCall.Load(); target > 0 && n == target {
				return sim.ErrInjectedIO
			}
			return nil
		},
	}

	w, err := wal.Open(hfs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(256),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Write 1 small record into segment 1 (header=40 + batch1=~100 = ~140 < 256).
	lsn1, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("p"), 64),
	})
	if err != nil || lsn1 != 1 {
		t.Fatalf("Append 1: lsn=%d err=%v", lsn1, err)
	}
	if w.Stats().SealedSegments != 0 {
		t.Fatalf("expected 0 sealed segments after record 1")
	}

	// Next Append will do:
	//   syncCalls+1: batch 2 Fdatasync (MUST succeed!)
	//   syncCalls+2: footer Fdatasync inside sealAndRotateLocked (FAIL THIS ONE!)
	failOnSyncCall.Store(syncCalls.Load() + 2)

	lsn2, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: bytes.Repeat([]byte("q"), 128),
	})
	if err != nil || lsn2 != 2 {
		t.Fatalf("triggering Append must succeed since batch 2 is already Fdatasync'd: lsn=%d err=%v", lsn2, err)
	}
	if w.DurableLSN() != 2 {
		t.Fatalf("DurableLSN=%d, want 2", w.DurableLSN())
	}
	if !w.Halted() {
		t.Fatalf("expected w.Halted() == true after post-sync rotation failure")
	}

	// Every future Append must fail with ErrWALHalted!
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("must-fail"),
	}); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent Append: expected ErrWALHalted, got %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Crash (dropping unsynced footer) and reopen: BOTH record 1 and record 2
	// MUST recover cleanly!
	fs.Crash(sim.PowerLossDropAll)
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Reopen after crash: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if w2.DurableLSN() != 2 {
		t.Fatalf("recovered DurableLSN=%d, want 2", w2.DurableLSN())
	}
	var got []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != 2 || got[1].LSN != 2 || !bytes.Equal(got[1].Payload, bytes.Repeat([]byte("q"), 128)) {
		t.Fatalf("unexpected recovered records: len=%d", len(got))
	}
}

// TestWALConcurrentGroupCommitTwalZero checks that concurrent writers with
// T_wal == 0 share group-commit batches, because w.mu is released across
// Pwrite and Fdatasync.  it runs with no data races under -race.
func TestWALConcurrentGroupCommitTwalZero(t *testing.T) {
	t.Run("simulated_fdatasync_latency_coalesces", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(5601))
		hfs := &hookFileStore{
			FileStore: fs,
			onFdatasync: func() error {
				time.Sleep(2 * time.Millisecond)
				return nil
			},
		}

		w, err := wal.Open(hfs,
			wal.WithClock(sys.NewRealClock()),
			wal.WithWALDelay(0),
			wal.WithSegmentBytes(64<<20),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		const (
			workers   = 32
			perWorker = 5
			totalRecs = workers * perWorker
		)
		start := make(chan struct{})
		lsns := make(chan uint64, totalRecs)
		errs := make(chan error, totalRecs)

		var wg sync.WaitGroup
		for g := 0; g < workers; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < perWorker; i++ {
					lsn, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: uint32(g % 8),
						Term:    1,
						Payload: []byte(fmt.Sprintf("w%02d-i%02d", g, i)),
					})
					if err != nil {
						errs <- err
						return
					}
					lsns <- lsn
				}
			}()
		}
		close(start)
		wg.Wait()
		close(lsns)
		close(errs)

		for err := range errs {
			t.Fatalf("concurrent Append error: %v", err)
		}

		seen := make(map[uint64]bool, totalRecs)
		for lsn := range lsns {
			if seen[lsn] {
				t.Fatalf("duplicate LSN %d assigned", lsn)
			}
			seen[lsn] = true
		}
		if len(seen) != totalRecs {
			t.Fatalf("got %d unique LSNs, want %d", len(seen), totalRecs)
		}

		st := w.Stats()
		if st.DurableLSN != totalRecs || st.RecordsWritten != totalRecs {
			t.Fatalf("unexpected stats: durable=%d records=%d want=%d", st.DurableLSN, st.RecordsWritten, totalRecs)
		}
		if st.BatchesWritten >= totalRecs {
			t.Fatalf("expected group-commit coalescing (BatchesWritten < %d), got %d", totalRecs, st.BatchesWritten)
		}
		t.Logf("T_wal=0 group commit: %d records coalesced into %d batches", totalRecs, st.BatchesWritten)

		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen and verify every record replays cleanly in strict LSN order.
		w2, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != totalRecs {
			t.Fatalf("reopened DurableLSN=%d, want %d", w2.DurableLSN(), totalRecs)
		}
		var replayed uint64
		if err := w2.Replay(1, func(r wal.Record) error {
			replayed++
			if r.LSN != replayed {
				return fmt.Errorf("expected LSN %d, got %d", replayed, r.LSN)
			}
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if replayed != totalRecs {
			t.Fatalf("replayed %d records, want %d", replayed, totalRecs)
		}
	})

	t.Run("os_filestore_concurrent_writers_readers_reclaim", func(t *testing.T) {
		store, err := sys.NewOSFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewOSFileStore: %v", err)
		}
		w, err := wal.Open(store,
			wal.WithClock(sys.NewRealClock()),
			wal.WithWALDelay(0),
			wal.WithSegmentBytes(4096),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		const (
			workers   = 32
			perWorker = 4
			totalRecs = workers * perWorker
		)
		start := make(chan struct{})
		stopBG := make(chan struct{})
		var bgWG sync.WaitGroup

		// Background readers & reclaimer exercising concurrency with w.flushing.
		bgWG.Add(2)
		go func() {
			defer bgWG.Done()
			for {
				select {
				case <-stopBG:
					return
				default:
					_ = w.Stats()
					_ = w.Replay(1, func(wal.Record) error { return nil })
				}
			}
		}()
		go func() {
			defer bgWG.Done()
			for {
				select {
				case <-stopBG:
					return
				default:
					_, _ = w.Reclaim(func(uint32) uint64 { return 0 }, 0)
				}
			}
		}()

		var wg sync.WaitGroup
		errCh := make(chan error, totalRecs)
		for g := 0; g < workers; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < perWorker; i++ {
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: uint32(g % 4),
						Term:    1,
						Payload: bytes.Repeat([]byte{byte('a' + (g+i)%26)}, 96),
					}); err != nil {
						errCh <- err
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		close(stopBG)
		bgWG.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("OSFileStore concurrent Append: %v", err)
		}

		st := w.Stats()
		if st.DurableLSN != totalRecs {
			t.Fatalf("DurableLSN=%d, want %d", st.DurableLSN, totalRecs)
		}
		t.Logf("OSFileStore T_wal=0 group commit: %d records in %d batches", totalRecs, st.BatchesWritten)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
}

func TestWALUnifiedStreamWithStripesNoOpAndOrderedReplay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{name: "Twal0", delay: 0},
		{name: "Twal2ms", delay: 2 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				numWorkers = 16
				numShards  = 64
				perWorker  = 40
				totalRecs  = numWorkers * perWorker
			)

			fs, err := sys.NewOSFileStore(t.TempDir())
			if err != nil {
				t.Fatalf("NewOSFileStore: %v", err)
			}
			clk := sys.NewRealClock()
			w, err := wal.Open(fs,
				wal.WithClock(clk),
				wal.WithStripes(8), // backwards-compatible no-op
				wal.WithWALDelay(tc.delay),
				wal.WithSegmentBytes(1<<10),
				wal.WithLZ4(true),
			)
			if err != nil {
				t.Fatalf("wal.Open: %v", err)
			}
			if w.Stripes() != 1 || w.IsStriped() {
				t.Fatalf("Stripes()=%d IsStriped()=%v, want 1 false", w.Stripes(), w.IsStriped())
			}

			type writtenRec struct {
				lsn     uint64
				shardID uint32
				payload []byte
			}
			results := make([][]writtenRec, numWorkers)
			errCh := make(chan error, numWorkers)
			start := make(chan struct{})
			var wg sync.WaitGroup

			for g := 0; g < numWorkers; g++ {
				g := g
				results[g] = make([]writtenRec, 0, perWorker)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for i := 0; i < perWorker; i++ {
						shardID := uint32((g*4 + (i % 4)) % numShards)
						payload := []byte(fmt.Sprintf("worker-%02d-iter-%03d-shard-%02d-padding-for-lz4-compression-repeat-repeat", g, i, shardID))
						lsn, appErr := w.Append(wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: shardID,
							Term:    1,
							Payload: payload,
						})
						if appErr != nil {
							errCh <- appErr
							return
						}
						results[g] = append(results[g], writtenRec{lsn: lsn, shardID: shardID, payload: payload})
					}
				}()
			}
			close(start)
			wg.Wait()
			close(errCh)
			for appErr := range errCh {
				t.Fatalf("concurrent Append: %v", appErr)
			}

			if err := w.Flush(); err != nil {
				t.Fatalf("Flush: %v", err)
			}

			// Verify all on-disk filenames use the single unified stream wal-XXXXXXXX.seg.
			names, err := fs.List()
			if err != nil {
				t.Fatalf("fs.List: %v", err)
			}
			if len(names) == 0 {
				t.Fatalf("expected at least 1 segment file")
			}
			for _, name := range names {
				if name == "wal.lock" {
					continue
				}
				if !strings.HasPrefix(name, "wal-") || strings.HasPrefix(name, "wal-s") || !strings.HasSuffix(name, ".seg") {
					t.Fatalf("unexpected WAL filename %q", name)
				}
			}

			// Build ground truth map by LSN and verify uniqueness + global count.
			byLSN := make(map[uint64]writtenRec, totalRecs)
			byShard := make(map[uint32][]writtenRec, numShards)
			var maxLSN uint64
			for _, list := range results {
				for _, r := range list {
					if r.lsn == 0 {
						t.Fatalf("got zero LSN")
					}
					if _, dup := byLSN[r.lsn]; dup {
						t.Fatalf("duplicate global LSN %d", r.lsn)
					}
					byLSN[r.lsn] = r
					byShard[r.shardID] = append(byShard[r.shardID], r)
					if r.lsn > maxLSN {
						maxLSN = r.lsn
					}
				}
			}
			if len(byLSN) != totalRecs || maxLSN != totalRecs {
				t.Fatalf("len(byLSN)=%d maxLSN=%d, want %d", len(byLSN), maxLSN, totalRecs)
			}
			if st := w.Stats(); st.DurableLSN != totalRecs || st.StagedLSN != totalRecs || st.RecordsWritten != totalRecs {
				t.Fatalf("unexpected Stats after Flush: %+v", st)
			}

			// Verify strict global LSN-ordered Replay.
			var prevLSN uint64
			replayed := 0
			if err := w.Replay(1, func(rec wal.Record) error {
				if rec.LSN <= prevLSN {
					return fmt.Errorf("non-monotonic replay LSN %d after %d", rec.LSN, prevLSN)
				}
				prevLSN = rec.LSN
				want, ok := byLSN[rec.LSN]
				if !ok {
					return fmt.Errorf("unexpected replayed LSN %d", rec.LSN)
				}
				if rec.ShardID != want.shardID || !bytes.Equal(rec.Payload, want.payload) {
					return fmt.Errorf("LSN %d mismatch: got shard=%d payload=%q, want shard=%d payload=%q",
						rec.LSN, rec.ShardID, rec.Payload, want.shardID, want.payload)
				}
				replayed++
				return nil
			}); err != nil {
				t.Fatalf("Replay(1): %v", err)
			}
			if replayed != totalRecs {
				t.Fatalf("Replay(1) got %d records, want %d", replayed, totalRecs)
			}

			// Verify ReplayShard for every shard.
			for shardID := uint32(0); shardID < numShards; shardID++ {
				want := byShard[shardID]
				var got []wal.Record
				if err := w.ReplayShard(shardID, 1, func(rec wal.Record) error {
					got = append(got, rec)
					return nil
				}); err != nil {
					t.Fatalf("ReplayShard(%d): %v", shardID, err)
				}
				if len(got) != len(want) {
					t.Fatalf("ReplayShard(%d) len=%d, want %d", shardID, len(got), len(want))
				}
				for i := range got {
					if got[i].LSN != want[i].lsn || !bytes.Equal(got[i].Payload, want[i].payload) {
						t.Fatalf("ReplayShard(%d)[%d] mismatch", shardID, i)
					}
				}
			}

			// Verify SetWALDelay(10s -> 0) flushes immediately.
			w.SetWALDelay(10 * time.Second)
			for s := uint32(0); s < 8; s++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: s,
					Term:    1,
					Payload: []byte(fmt.Sprintf("delayed-%d", s)),
				}); err != nil {
					t.Fatalf("delayed Append %d: %v", s, err)
				}
			}
			if st := w.Stats(); st.DurableLSN >= st.StagedLSN {
				t.Fatalf("expected pending buffered records under T_wal=10s, got durable=%d staged=%d", st.DurableLSN, st.StagedLSN)
			}
			w.SetWALDelay(0)
			wantTotal := uint64(totalRecs + 8)
			if st := w.Stats(); st.DurableLSN != wantTotal || st.StagedLSN != wantTotal || st.PendingRecords != 0 {
				t.Fatalf("expected SetWALDelay(0) to flush immediately, got %+v", st)
			}

			// Verify single-stream Reclaim.
			stBefore := w.Stats()
			if stBefore.SealedSegments == 0 {
				t.Fatalf("expected sealed segments before Reclaim, got %+v", stBefore)
			}
			reclaimed, err := w.Reclaim(func(uint32) uint64 { return stBefore.SealedMaxLSN + 1 }, 0)
			if err != nil {
				t.Fatalf("Reclaim: %v", err)
			}
			if reclaimed == 0 {
				t.Fatalf("expected reclaimed > 0")
			}

			var wantRetained []wal.Record
			if err := w.Replay(1, func(rec wal.Record) error {
				wantRetained = append(wantRetained, rec)
				return nil
			}); err != nil {
				t.Fatalf("Replay before reopen: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			w2, err := wal.Open(fs, wal.WithClock(clk))
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = w2.Close() }()
			if w2.DurableLSN() != wantTotal || w2.LastLSN() != wantTotal {
				t.Fatalf("reopened DurableLSN=%d LastLSN=%d, want %d", w2.DurableLSN(), w2.LastLSN(), wantTotal)
			}
			var gotRetained []wal.Record
			if err := w2.Replay(1, func(rec wal.Record) error {
				gotRetained = append(gotRetained, rec)
				return nil
			}); err != nil {
				t.Fatalf("Replay after reopen: %v", err)
			}
			if len(gotRetained) != len(wantRetained) {
				t.Fatalf("reopened Replay len=%d, want %d", len(gotRetained), len(wantRetained))
			}
			nextLSN, err := w2.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 3,
				Term:    1,
				Payload: []byte("post-reopen"),
			})
			if err != nil || nextLSN != wantTotal+1 {
				t.Fatalf("post-reopen Append: lsn=%d err=%v, want %d nil", nextLSN, err, wantTotal+1)
			}
		})
	}
}

// TestWALRecoveryRedirtiesPagesBeforeFdatasync checks that reopening an
// unsealed active segment writes [0, lastValidOff) again in 256 KiB chunks
// before Truncate and Fdatasync.  this includes an empty segment that has only
// its header.
func TestWALRecoveryRedirtiesPagesBeforeFdatasync(t *testing.T) {
	t.Run("non_empty_with_torn_tail_and_chunked_redirty", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(6101))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false), wal.WithSegmentBytes(4<<20))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Write > 256 KiB of records so redirty exercises multiple 256 KiB chunks.
		payload := bytes.Repeat([]byte("redirty-chunk-payload-"), 1500) // ~33 KB
		for i := 0; i < 10; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: payload,
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		segName := "wal-00000001.seg"
		validSize := int64(len(fs.DurableSnapshot()[segName]))
		if validSize <= 256<<10 {
			t.Fatalf("expected active segment > 256 KiB, got %d", validSize)
		}

		// Append torn tail bytes after validSize.
		rawF, err := fs.Open(segName)
		if err != nil {
			t.Fatalf("Open raw: %v", err)
		}
		if _, err := rawF.Pwrite([]byte("IBAT-torn-tail-garbage"), validSize); err != nil {
			t.Fatalf("Pwrite torn tail: %v", err)
		}
		if err := rawF.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync raw: %v", err)
		}
		_ = rawF.Close()

		type opEvent struct {
			kind string
			off  int64
			n    int64
		}
		var events []opEvent
		hfs := &hookFileStore{
			FileStore: fs,
			onPwrite: func(_ string, off int64, n int) error {
				events = append(events, opEvent{kind: "pwrite", off: off, n: int64(n)})
				return nil
			},
			onTruncate: func(_ string, size int64) error {
				events = append(events, opEvent{kind: "truncate", n: size})
				return nil
			},
			onFdatasync: func() error {
				events = append(events, opEvent{kind: "fdatasync"})
				return nil
			},
		}

		w2, err := wal.Open(hfs, wal.WithClock(clk), wal.WithLZ4(false), wal.WithSegmentBytes(4<<20))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		if w2.DurableLSN() != 10 {
			t.Fatalf("DurableLSN=%d, want 10", w2.DurableLSN())
		}

		// Verify exact event ordering: contiguous Pwrites covering [0..validSize),
		// then Truncate(validSize), then Fdatasync.
		var covered int64
		truncIdx := -1
		syncIdx := -1
		pwriteChunks := 0
		for i, ev := range events {
			switch ev.kind {
			case "pwrite":
				if truncIdx != -1 || syncIdx != -1 {
					t.Fatalf("Pwrite occurred after truncate/fdatasync: events=%+v", events)
				}
				if ev.off != covered {
					t.Fatalf("non-contiguous Pwrite at off=%d want %d (events=%+v)", ev.off, covered, events)
				}
				if ev.n > 256<<10 {
					t.Fatalf("Pwrite chunk %d exceeded 256 KiB bound", ev.n)
				}
				covered += ev.n
				pwriteChunks++
			case "truncate":
				if syncIdx != -1 {
					t.Fatalf("Truncate occurred after Fdatasync: events=%+v", events)
				}
				if ev.n != validSize {
					t.Fatalf("Truncate(%d), want %d", ev.n, validSize)
				}
				truncIdx = i
			case "fdatasync":
				syncIdx = i
			}
		}
		if covered != validSize {
			t.Fatalf("Pwrite covered %d bytes, want %d", covered, validSize)
		}
		if pwriteChunks < 2 {
			t.Fatalf("expected >= 2 bounded 256 KiB Pwrite chunks, got %d", pwriteChunks)
		}
		if truncIdx < 0 || syncIdx < 0 || truncIdx >= syncIdx {
			t.Fatalf("expected Pwrite -> Truncate -> Fdatasync, got events=%+v", events)
		}
	})

	t.Run("header_only_active_segment_redirties_header", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(6102))
		clk := sim.NewSimClock(time.Time{})

		// force rotation to create an empty segment 2 that contains only its
		// header and the shard states after it.
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false), wal.WithSegmentBytes(128))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("x"), 128),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		hdrLen := len(fs.DurableSnapshot()["wal-00000002.seg"])
		if hdrLen <= wal.SegmentHeaderSize {
			t.Fatalf("segment 2 is %d bytes, want a header with shard states", hdrLen)
		}

		var order []string
		var wroteHeader bool
		hfs := &hookFileStore{
			FileStore: fs,
			onPwrite: func(name string, off int64, n int) error {
				order = append(order, fmt.Sprintf("pwrite:%s:%d:%d", name, off, n))
				if name == "wal-00000002.seg" && off == 0 && n == hdrLen {
					wroteHeader = true
				}
				return nil
			},
			onFdatasync: func() error {
				order = append(order, "fdatasync")
				return nil
			},
		}

		w2, err := wal.Open(hfs, wal.WithClock(clk), wal.WithLZ4(false), wal.WithSegmentBytes(128))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		if !wroteHeader {
			t.Fatalf("expected %dB header Pwrite on empty active segment, order=%v", hdrLen, order)
		}
		if len(order) != 2 || order[1] != "fdatasync" {
			t.Fatalf("expected [pwrite:wal-00000002.seg:0:%d fdatasync], got %v", hdrLen, order)
		}
	})

	t.Run("pwrite_error_on_redirty_fails_closed", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(6103))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("hello"),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		hfs := &hookFileStore{
			FileStore: fs,
			onPwrite: func(string, int64, int) error {
				return sim.ErrInjectedIO
			},
		}
		if _, err := wal.Open(hfs, wal.WithClock(clk), wal.WithLZ4(false)); !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("expected ErrInjectedIO on redirty Pwrite failure, got %v", err)
		}
		if handles := fs.Stats().OpenHandles; handles != 0 {
			t.Fatalf("leaked OpenHandles=%d", handles)
		}
	})
}

// TestWALSegmentIDSaltedCRCPreventsCrossSegmentFalsePositive verifies that
// BatchCRC32C is salted with SegmentID: embedding a complete, valid "IBAT"
// batch frame from segment 1 (with FirstLSN > segment 2's durableLSN) inside a
// torn tail of segment 2 does NOT falsely trigger ErrCorruptSegment, while real
// mid-segment corruption inside segment 2 still fails closed.
func TestWALSegmentIDSaltedCRCPreventsCrossSegmentFalsePositive(t *testing.T) {
	// Step 1: Produce a valid raw "IBAT" batch frame from segment 1 (segID=1)
	// with a high LSN (1000) so FirstLSN > target segment 2's durableLSN.
	srcFS := sim.NewSimFS(sim.NewRand(6201))
	srcClk := sim.NewSimClock(time.Time{})
	srcW, err := wal.Open(srcFS, wal.WithClock(srcClk), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("open src WAL: %v", err)
	}
	if _, err := srcW.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 7,
		Term:    1,
		LSN:     1000,
		Payload: []byte("valid-frame-from-segment-1"),
	}); err != nil {
		t.Fatalf("src Append: %v", err)
	}
	if err := srcW.Close(); err != nil {
		t.Fatalf("src Close: %v", err)
	}
	seg1Raw := srcFS.DurableSnapshot()["wal-00000001.seg"]
	if len(seg1Raw) <= wal.SegmentHeaderSize+wal.BatchHeaderSize {
		t.Fatalf("unexpected short seg1Raw len=%d", len(seg1Raw))
	}
	foreignBatchFrame := append([]byte(nil), seg1Raw[wal.SegmentHeaderSize:]...)
	if !bytes.HasPrefix(foreignBatchFrame, []byte("IBAT")) {
		t.Fatalf("expected foreignBatchFrame to start with IBAT")
	}

	// Step 2: Create a WAL that rotates to segment 2 (segID=2) while keeping
	// segment 2 unsealed after writing goodLSN + embeddedPayload.
	fs := sim.NewSimFS(sim.NewRand(6202))
	clk := sim.NewSimClock(time.Time{})
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false), wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Fill segment 1 (> 512B) until segment 1 seals and rotates to an empty segment 2.
	for w.Stats().SealedSegments == 0 {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("a"), 200),
		}); err != nil {
			t.Fatalf("Append seg1: %v", err)
		}
	}
	if st := w.Stats(); st.Segments != 2 || st.SealedSegments != 1 {
		t.Fatalf("expected 2 segments (1 sealed), got %+v", st)
	}

	// Write a valid record to segment 2, then a trailing record whose payload
	// embeds the literal segment-1 IBAT batch frame (keeping segment 2 < 512B
	// so segment 2 remains active and unsealed).
	goodLSN, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("seg2-good-record"),
	})
	if err != nil {
		t.Fatalf("Append seg2 good: %v", err)
	}
	seg2SnapBeforeTail := len(fs.DurableSnapshot()["wal-00000002.seg"])

	embeddedPayload := append([]byte("user-step-output-prefix:"), foreignBatchFrame...)
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: embeddedPayload,
	}); err != nil {
		t.Fatalf("Append seg2 tail with embedded IBAT: %v", err)
	}
	if st := w.Stats(); st.Segments != 2 || st.SealedSegments != 1 {
		t.Fatalf("expected segment 2 to remain active/unsealed, got %+v", st)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Corrupt the outer batch header of the trailing batch in segment 2 (at
	// seg2SnapBeforeTail) to simulate a torn tail write containing the literal
	// segment-1 IBAT frame inside its body.
	fs.InjectBitRot("wal-00000002.seg", int64(seg2SnapBeforeTail+36), 0xFF)

	// Reopen MUST NOT falsely flag ErrCorruptSegment: segID=2 salt rejects the
	// embedded segID=1 frame, so segment 2 truncates cleanly to goodLSN!
	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false), wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("expected clean tail truncation despite embedded seg1 IBAT frame, got %v", err)
	}
	defer func() { _ = w2.Close() }()
	if w2.DurableLSN() != goodLSN {
		t.Fatalf("recovered DurableLSN=%d, want %d", w2.DurableLSN(), goodLSN)
	}
}

// TestWALAppendStagedWaitDurable verifies that AppendStaged returns without
// blocking on disk Fdatasync while WaitDurable provides lock-free follower
// wakeup and exact error propagation on Fdatasync failure.
func TestWALAppendStagedWaitDurable(t *testing.T) {
	t.Run("does_not_block_on_fdatasync", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(6301))
		syncEntered := make(chan struct{}, 1)
		releaseSync := make(chan struct{})
		var syncCalls atomic.Int64

		hfs := &hookFileStore{
			FileStore: fs,
			onFdatasync: func() error {
				// Call 1 is segment header creation; call 2 is batch 1 Fdatasync.
				if syncCalls.Add(1) == 2 {
					select {
					case syncEntered <- struct{}{}:
					default:
					}
					<-releaseSync
				}
				return nil
			},
		}

		w, err := wal.Open(hfs, wal.WithClock(sys.NewRealClock()), wal.WithWALDelay(0))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		// Start batch 1 and block inside its Fdatasync.
		sa1, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("batch-1"),
		}, false)
		if err != nil || sa1.LSN != 1 {
			t.Fatalf("AppendStaged 1: sa=%+v err=%v", sa1, err)
		}
		wait1Done := make(chan error, 1)
		go func() {
			wait1Done <- w.WaitDurable(sa1)
		}()

		<-syncEntered

		// While batch 1 is blocked inside Fdatasync, AppendStaged MUST return
		// immediately without waiting for disk I/O!
		doneStage := make(chan struct{})
		var sa2 wal.StagedAppend
		var stageErr error
		go func() {
			sa2, stageErr = w.AppendStaged(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte("batch-2"),
			}, true)
			close(doneStage)
		}()

		select {
		case <-doneStage:
		case <-time.After(2 * time.Second):
			close(releaseSync)
			t.Fatalf("AppendStaged blocked while Fdatasync was in flight")
		}
		if stageErr != nil || sa2.LSN != 2 {
			close(releaseSync)
			t.Fatalf("AppendStaged 2: sa=%+v err=%v", sa2, stageErr)
		}

		close(releaseSync)
		if err := <-wait1Done; err != nil {
			t.Fatalf("WaitDurable 1: %v", err)
		}
		if err := w.WaitDurable(sa2); err != nil {
			t.Fatalf("WaitDurable 2: %v", err)
		}
		if w.DurableLSN() != 2 {
			t.Fatalf("DurableLSN=%d, want 2", w.DurableLSN())
		}
	})

	t.Run("halted_wakes_all_staged_followers_with_error", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(6302))
		var syncCalls atomic.Int64
		hfs := &hookFileStore{
			FileStore: fs,
			onFdatasync: func() error {
				n := syncCalls.Add(1)
				if n == 1 {
					return nil // segment header
				}
				time.Sleep(5 * time.Millisecond)
				return sim.ErrInjectedIO
			},
		}

		w, err := wal.Open(hfs, wal.WithClock(sys.NewRealClock()), wal.WithWALDelay(0))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		const workers = 32
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for g := 0; g < workers; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				sa, err := w.AppendStaged(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: uint32(g % 4),
					Term:    1,
					Payload: []byte("fail-batch"),
				}, true)
				if err != nil {
					errs <- err
					return
				}
				errs <- w.WaitDurable(sa)
			}()
		}
		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			if !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("expected ErrWALHalted for every worker, got %v", err)
			}
		}
		if !w.Halted() {
			t.Fatalf("expected w.Halted() == true")
		}
	})
}

// TestWALOffLockRotationDoesNotStallCompletedBatchFollowers verifies that
// closing batchDone BEFORE off-lock segment rotation lets all followers in the
// triggering batch return immediately AND lets new writers call AppendStaged
// without blocking while footer Fdatasync / SyncDir runs.
func TestWALOffLockRotationDoesNotStallCompletedBatchFollowers(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(6401))
	rotationStarted := make(chan struct{}, 1)
	releaseRotation := make(chan struct{})
	var syncCalls atomic.Int64
	var batch1Done atomic.Bool

	hfs := &hookFileStore{
		FileStore: fs,
		onFdatasync: func() error {
			n := syncCalls.Add(1)
			switch n {
			case 1:
				// Segment 1 header sync.
				return nil
			case 2:
				// Seed batch 1 sync; brief pause so followers coalesce into batch 2.
				batch1Done.Store(true)
				time.Sleep(15 * time.Millisecond)
				return nil
			case 3:
				// Batch 2 (all 16 workers, exceeds SegmentBytes) sync succeeds!
				return nil
			case 4:
				// Footer Fdatasync inside off-lock rotation: block here!
				select {
				case rotationStarted <- struct{}{}:
				default:
				}
				<-releaseRotation
				return nil
			default:
				return nil
			}
		},
	}

	w, err := wal.Open(hfs,
		wal.WithClock(sys.NewRealClock()),
		wal.WithWALDelay(0),
		wal.WithSegmentBytes(512),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Kick off batch 1 so batch 2 coalesces all 16 concurrent workers while
	// batch 1 is sleeping in Fdatasync.
	seedDone := make(chan error, 1)
	go func() {
		_, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 0,
			Term:    1,
			Payload: []byte("seed"),
		})
		seedDone <- err
	}()
	for !batch1Done.Load() {
		time.Sleep(time.Millisecond)
	}

	const workers = 16
	workerDone := make(chan error, workers)
	for g := 0; g < workers; g++ {
		g := g
		go func() {
			_, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: uint32(g % 4),
				Term:    1,
				Payload: bytes.Repeat([]byte("r"), 64),
			})
			workerDone <- err
		}()
	}

	if err := <-seedDone; err != nil {
		t.Fatalf("seed Append: %v", err)
	}

	// Wait until rotation is blocked on footer Fdatasync.
	select {
	case <-rotationStarted:
	case <-time.After(3 * time.Second):
		close(releaseRotation)
		t.Fatalf("rotation did not start")
	}

	// All (workers - 1) followers from the triggering batch MUST have returned
	// already without waiting for releaseRotation!
	returnedBeforeRotation := 0
	deadline := time.After(2 * time.Second)
	for returnedBeforeRotation < workers-1 {
		select {
		case err := <-workerDone:
			if err != nil {
				close(releaseRotation)
				t.Fatalf("follower Append error: %v", err)
			}
			returnedBeforeRotation++
		case <-deadline:
			close(releaseRotation)
			t.Fatalf("only %d/%d followers returned before rotation unblocked", returnedBeforeRotation, workers-1)
		}
	}

	// A new writer calling AppendStaged MUST NOT block on w.mu during rotation!
	saNext, err := w.AppendStaged(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 3,
		Term:    1,
		Payload: []byte("staged-during-rotation"),
	}, false)
	if err != nil {
		close(releaseRotation)
		t.Fatalf("AppendStaged during rotation: %v", err)
	}

	// Unblock rotation; remaining leader and new staged record must complete.
	close(releaseRotation)
	if err := <-workerDone; err != nil {
		t.Fatalf("leader Append error: %v", err)
	}
	if err := w.WaitDurable(saNext); err != nil {
		t.Fatalf("WaitDurable after rotation: %v", err)
	}

	wantLSN := uint64(1 + workers + 1)
	if w.DurableLSN() != wantLSN {
		t.Fatalf("DurableLSN=%d, want %d", w.DurableLSN(), wantLSN)
	}
	if w.Stats().SealedSegments < 1 {
		t.Fatalf("expected >= 1 sealed segment, got %+v", w.Stats())
	}
}

// TestWAL256WorkersTwalZeroAndTwoMs exercises 256 concurrent goroutines against
// OSFileStore with segment rotation under both T_wal=0 and T_wal=2ms, checking
// group-commit coalescing, zero duplicate/missing LSNs, and clean replay.
func TestWAL256WorkersTwalZeroAndTwoMs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{name: "Twal0", delay: 0},
		{name: "Twal2ms", delay: 2 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, err := sys.NewOSFileStore(t.TempDir())
			if err != nil {
				t.Fatalf("NewOSFileStore: %v", err)
			}
			w, err := wal.Open(fs,
				wal.WithClock(sys.NewRealClock()),
				wal.WithWALDelay(tc.delay),
				wal.WithSegmentBytes(256<<10),
				wal.WithLZ4(true),
			)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			const (
				workers   = 256
				perWorker = 8
				totalRecs = workers * perWorker
			)
			payload := bytes.Repeat([]byte(`{"step":"ok","v":1},`), 16)
			start := make(chan struct{})
			lsnCh := make(chan uint64, totalRecs)
			errCh := make(chan error, totalRecs)

			var wg sync.WaitGroup
			for g := 0; g < workers; g++ {
				g := g
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for i := 0; i < perWorker; i++ {
						lsn, appErr := w.Append(wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: uint32(g & 63),
							Term:    1,
							Payload: payload,
						})
						if appErr != nil {
							errCh <- appErr
							return
						}
						lsnCh <- lsn
					}
				}()
			}
			t0 := time.Now()
			close(start)
			wg.Wait()
			if err := w.Flush(); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			elapsed := time.Since(t0)
			close(lsnCh)
			close(errCh)

			for appErr := range errCh {
				t.Fatalf("Append error: %v", appErr)
			}
			seen := make(map[uint64]bool, totalRecs)
			for lsn := range lsnCh {
				if seen[lsn] {
					t.Fatalf("duplicate LSN %d", lsn)
				}
				seen[lsn] = true
			}
			if len(seen) != totalRecs {
				t.Fatalf("unique LSNs=%d, want %d", len(seen), totalRecs)
			}

			st := w.Stats()
			if st.DurableLSN != totalRecs || st.RecordsWritten != totalRecs {
				t.Fatalf("stats=%+v, want durable=records=%d", st, totalRecs)
			}
			if st.BatchesWritten >= totalRecs/4 {
				t.Fatalf("expected strong 256-worker coalescing (BatchesWritten < %d), got %d", totalRecs/4, st.BatchesWritten)
			}
			t.Logf("%s 256 workers: %d recs in %d batches (%d segs) in %v",
				tc.name, totalRecs, st.BatchesWritten, st.Segments, elapsed)

			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			w2, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()), wal.WithSegmentBytes(256<<10))
			if err != nil {
				t.Fatalf("Reopen: %v", err)
			}
			defer func() { _ = w2.Close() }()
			if w2.DurableLSN() != totalRecs {
				t.Fatalf("reopened DurableLSN=%d, want %d", w2.DurableLSN(), totalRecs)
			}
			var count uint64
			if err := w2.Replay(1, func(r wal.Record) error {
				count++
				if r.LSN != count {
					return fmt.Errorf("replay LSN=%d want %d", r.LSN, count)
				}
				return nil
			}); err != nil || count != totalRecs {
				t.Fatalf("Replay count=%d err=%v, want %d nil", count, err, totalRecs)
			}
		})
	}
}

// TestWALOpenAdoptedSegmentSyncsDir checks that Open calls SyncDir before it
// exposes an adopted unsealed active segment as durable.  without SyncDir, a
// power loss can drop a segment whose directory entry was never synced, and
// LSNs go backwards.
func TestWALOpenAdoptedSegmentSyncsDir(t *testing.T) {
	t.Run("unsynced_initial_segment_survives_reopen_and_power_loss", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7101))
		clk := sim.NewSimClock(time.Time{})

		// Fail SyncDir during initial segment creation so wal-00000001.seg has a
		// valid Fdatasync'd header in liveDir but is NOT yet in durableDir.
		var failFirstSyncDir atomic.Bool
		failFirstSyncDir.Store(true)
		hfsCreate := &hookFileStore{
			FileStore: fs,
			onSyncDir: func() error {
				if failFirstSyncDir.Swap(false) {
					return sim.ErrInjectedIO
				}
				return nil
			},
		}

		w1, err := wal.Open(hfsCreate, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open w1: %v", err)
		}
		if _, err := w1.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("aborted-before-dir-sync"),
		}); !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("expected ErrWALHalted on initial SyncDir failure, got %v", err)
		}
		_ = w1.Close()

		// Open MUST fail closed (and leak zero file handles) if SyncDir fails
		// while adopting the unsealed active segment.
		hfsFailOpen := &hookFileStore{
			FileStore: fs,
			onSyncDir: func() error {
				return sim.ErrInjectedIO
			},
		}
		if _, err := wal.Open(hfsFailOpen, wal.WithClock(clk), wal.WithLZ4(false)); !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("expected Open to fail with ErrInjectedIO when SyncDir fails on adoption, got %v", err)
		}
		if handles := fs.Stats().OpenHandles; handles != 0 {
			t.Fatalf("leaked OpenHandles=%d after failed adoption SyncDir", handles)
		}

		// Clean reopen MUST invoke SyncDir() on the adopted active segment.
		var openSyncDirCalls atomic.Int64
		hfsCount := &hookFileStore{
			FileStore: fs,
			onSyncDir: func() error {
				openSyncDirCalls.Add(1)
				return nil
			},
		}
		syncDirBefore := fs.Stats().SyncDirCount
		w2, err := wal.Open(hfsCount, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open w2: %v", err)
		}
		if openSyncDirCalls.Load() < 1 || fs.Stats().SyncDirCount <= syncDirBefore {
			t.Fatalf("expected Open to call SyncDir on adopted segment (hook=%d, stats %d -> %d)",
				openSyncDirCalls.Load(), syncDirBefore, fs.Stats().SyncDirCount)
		}

		// Append 5 records into the adopted segment and then suffer abrupt power loss.
		const numRecs = 5
		for i := 1; i <= numRecs; i++ {
			lsn, err := w2.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: uint32(i % 3),
				Term:    1,
				Payload: []byte(fmt.Sprintf("adopted-rec-%d", i)),
			})
			if err != nil || lsn != uint64(i) {
				t.Fatalf("Append %d: lsn=%d err=%v", i, lsn, err)
			}
		}

		// Abrupt power loss WITHOUT calling w2.Close()!
		fs.Crash(sim.PowerLossDropAll)

		w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open w3 after power loss: %v", err)
		}
		defer func() { _ = w3.Close() }()

		if w3.DurableLSN() != numRecs {
			t.Fatalf("post-power-loss DurableLSN=%d, want %d", w3.DurableLSN(), numRecs)
		}
		var got []wal.Record
		if err := w3.Replay(1, func(r wal.Record) error {
			got = append(got, r)
			return nil
		}); err != nil {
			t.Fatalf("Replay w3: %v", err)
		}
		if len(got) != numRecs {
			t.Fatalf("replayed %d records, want %d", len(got), numRecs)
		}
		for i := 0; i < numRecs; i++ {
			wantPayload := fmt.Sprintf("adopted-rec-%d", i+1)
			if got[i].LSN != uint64(i+1) || string(got[i].Payload) != wantPayload {
				t.Fatalf("record %d mismatch: got LSN=%d payload=%q, want LSN=%d payload=%q",
					i, got[i].LSN, string(got[i].Payload), i+1, wantPayload)
			}
		}
		nextLSN, err := w3.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			Payload: []byte("monotonic-after-power-loss"),
		})
		if err != nil || nextLSN != numRecs+1 {
			t.Fatalf("next Append after power loss: lsn=%d err=%v, want %d nil", nextLSN, err, numRecs+1)
		}
	})

	t.Run("unsynced_rotated_segment_survives_reopen_and_power_loss", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7102))
		clk := sim.NewSimClock(time.Time{})

		var failSyncDir atomic.Bool
		hfs := &hookFileStore{
			FileStore: fs,
			onSyncDir: func() error {
				if failSyncDir.Swap(false) {
					return sim.ErrInjectedIO
				}
				return nil
			},
		}

		w1, err := wal.Open(hfs,
			wal.WithClock(clk),
			wal.WithSegmentBytes(256),
			wal.WithLZ4(false),
		)
		if err != nil {
			t.Fatalf("Open w1: %v", err)
		}
		if _, err := w1.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("a"), 80),
		}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}

		// Fail SyncDir when rotation creates segment 2: segment 1 seals cleanly,
		// segment 2 has a valid Fdatasync'd header in liveDir but NOT in durableDir.
		failSyncDir.Store(true)
		lsn2, err := w1.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: bytes.Repeat([]byte("b"), 140),
		})
		if err != nil || lsn2 != 2 {
			t.Fatalf("Append 2: lsn=%d err=%v", lsn2, err)
		}
		if !w1.Halted() {
			t.Fatalf("expected w1 halted after rotation SyncDir failure")
		}
		if err := w1.Close(); err != nil {
			t.Fatalf("Close w1: %v", err)
		}

		// Reopen WITHOUT prior power loss: w2 adopts segment 2 and MUST SyncDir it.
		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open w2: %v", err)
		}
		lsn3, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("in-adopted-seg2"),
		})
		if err != nil || lsn3 != 3 {
			t.Fatalf("Append 3 in adopted seg2: lsn=%d err=%v", lsn3, err)
		}

		// Now power loss! Both seg1 (LSNs 1-2) and adopted seg2 (LSN 3) MUST survive.
		fs.Crash(sim.PowerLossDropAll)

		w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256), wal.WithLZ4(false))
		if err != nil {
			t.Fatalf("Open w3: %v", err)
		}
		defer func() { _ = w3.Close() }()

		if w3.DurableLSN() != 3 {
			t.Fatalf("post-power-loss DurableLSN=%d, want 3", w3.DurableLSN())
		}
		var replayed int
		if err := w3.Replay(1, func(r wal.Record) error {
			replayed++
			if r.LSN != uint64(replayed) {
				return fmt.Errorf("got LSN %d, want %d", r.LSN, replayed)
			}
			return nil
		}); err != nil || replayed != 3 {
			t.Fatalf("Replay: count=%d err=%v, want 3 nil", replayed, err)
		}
	})
}

// TestWALAbandonedStagedAppendDoesNotHangWritersOrClose checks that a caller
// that stages a record with AppendStaged and returns without WaitDurable does
// not hang later writers, Flush or Close.  it covers T_wal=0 and a batch that
// is already in flight.
func TestWALAbandonedStagedAppendDoesNotHangWritersOrClose(t *testing.T) {
	t.Run("idle_abandoned_staged_then_concurrent_writers_flush_close", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7201))
		w, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()), wal.WithWALDelay(0))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Intentionally abandon this StagedAppend without calling WaitDurable!
		abandoned, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("abandoned-lsn-1"),
		}, false)
		if err != nil || abandoned.LSN != 1 {
			t.Fatalf("AppendStaged abandoned: sa=%+v err=%v", abandoned, err)
		}

		// Subsequent concurrent writers MUST complete cleanly without hanging.
		const workers = 32
		done := make(chan error, 1)
		go func() {
			var wg sync.WaitGroup
			errCh := make(chan error, workers)
			start := make(chan struct{})
			for g := 0; g < workers; g++ {
				g := g
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if g%2 == 0 {
						_, appErr := w.Append(wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: uint32(g % 4),
							Term:    1,
							Payload: []byte(fmt.Sprintf("writer-%d", g)),
						})
						if appErr != nil {
							errCh <- appErr
						}
					} else {
						sa, stErr := w.AppendStaged(wal.Record{
							Type:    wal.RecSaveStep,
							ShardID: uint32(g % 4),
							Term:    1,
							Payload: []byte(fmt.Sprintf("staged-writer-%d", g)),
						}, true)
						if stErr != nil {
							errCh <- stErr
							return
						}
						if wErr := w.WaitDurable(sa); wErr != nil {
							errCh <- wErr
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			close(errCh)
			for e := range errCh {
				done <- e
				return
			}
			if err := w.Flush(); err != nil {
				done <- err
				return
			}
			done <- w.Close()
		}()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("writers/Flush/Close failed: %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("HANG: writers/Flush/Close blocked after abandoned AppendStaged")
		}

		// Reopen and verify abandoned LSN 1 + all 32 worker records are durable.
		w2, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != uint64(1+workers) {
			t.Fatalf("DurableLSN=%d, want %d", w2.DurableLSN(), 1+workers)
		}
	})

	t.Run("abandoned_while_batch_in_flight_does_not_hang_followers", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7202))
		syncEntered := make(chan struct{}, 1)
		releaseSync := make(chan struct{})
		var syncCalls atomic.Int64

		hfs := &hookFileStore{
			FileStore: fs,
			onFdatasync: func() error {
				// Call 1 = segment header; Call 2 = batch 1 (block here).
				if syncCalls.Add(1) == 2 {
					select {
					case syncEntered <- struct{}{}:
					default:
					}
					<-releaseSync
				}
				return nil
			},
		}

		w, err := wal.Open(hfs, wal.WithClock(sys.NewRealClock()), wal.WithWALDelay(0))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Start batch 1 and block inside Fdatasync.
		batch1Done := make(chan error, 1)
		go func() {
			_, appErr := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("batch-1"),
			})
			batch1Done <- appErr
		}()
		<-syncEntered

		// Stage an abandoned record into batch 2 while batch 1 is in flight,
		// and intentionally NEVER call WaitDurable on it!
		abandoned, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("abandoned-batch-2-first"),
		}, false)
		if err != nil || abandoned.LSN != 2 {
			close(releaseSync)
			t.Fatalf("AppendStaged abandoned: sa=%+v err=%v", abandoned, err)
		}

		// Now launch 16 concurrent writers that stage into batch 2 and call WaitDurable.
		const followers = 16
		followersDone := make(chan error, followers)
		for g := 0; g < followers; g++ {
			g := g
			go func() {
				_, appErr := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: uint32(g % 4),
					Term:    1,
					Payload: []byte(fmt.Sprintf("batch2-follower-%d", g)),
				})
				followersDone <- appErr
			}()
		}

		// Give followers a moment to coalesce into batch 2, then release batch 1.
		time.Sleep(5 * time.Millisecond)
		close(releaseSync)

		deadline := time.After(1 * time.Second)
		select {
		case err := <-batch1Done:
			if err != nil {
				t.Fatalf("batch 1 Append: %v", err)
			}
		case <-deadline:
			t.Fatalf("HANG: batch 1 did not finish")
		}
		for i := 0; i < followers; i++ {
			select {
			case err := <-followersDone:
				if err != nil {
					t.Fatalf("batch 2 follower %d Append: %v", i, err)
				}
			case <-deadline:
				t.Fatalf("HANG: batch 2 followers blocked after abandoned first staged append (%d/%d done)", i, followers)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if w.DurableLSN() != uint64(2+followers) {
			t.Fatalf("DurableLSN=%d, want %d", w.DurableLSN(), 2+followers)
		}
	})

	t.Run("single_abandoned_staged_then_immediate_close", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7203))
		w, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()), wal.WithWALDelay(0))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		sa, err := w.AppendStaged(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("abandoned-before-close"),
		}, false)
		if err != nil || sa.LSN != 1 {
			t.Fatalf("AppendStaged: sa=%+v err=%v", sa, err)
		}

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- w.Close()
		}()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("HANG: Close blocked after abandoned AppendStaged")
		}

		w2, err := wal.Open(fs, wal.WithClock(sys.NewRealClock()))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != 1 {
			t.Fatalf("DurableLSN=%d, want 1", w2.DurableLSN())
		}
	})
}

// TestWALOpenRejectsLegacyStripedFiles checks that Open fails closed with
// ErrCorruptSegment when a legacy striped WAL file ("wal-s*") is in the
// directory.  if Open ignores the file, LSNs restart at 1.
func TestWALOpenRejectsLegacyStripedFiles(t *testing.T) {
	t.Run("standalone_legacy_striped_file", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7301))
		f, err := fs.Open("wal-s00-00000001.seg")
		if err != nil {
			t.Fatalf("Open legacy file: %v", err)
		}
		if _, err := f.Pwrite([]byte("legacy-striped-data"), 0); err != nil {
			t.Fatalf("Pwrite: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}

		_, err = wal.Open(fs, wal.WithClock(sim.NewSimClock(time.Time{})))
		if !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment for legacy wal-s* file, got %v", err)
		}
		if !strings.Contains(err.Error(), "wal-s00-00000001.seg") {
			t.Fatalf("expected error to name legacy file, got %v", err)
		}
	})

	t.Run("legacy_striped_file_alongside_valid_segment", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7302))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("valid-rec"),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Plant an unrelated file (must be ignored) AND a legacy wal-s* file (must reject).
		other, err := fs.Open("checkpoint-00000001.chk")
		if err != nil {
			t.Fatalf("Open other: %v", err)
		}
		_ = other.Close()

		legacy, err := fs.Open("wal-s03-00000009.seg")
		if err != nil {
			t.Fatalf("Open legacy: %v", err)
		}
		_ = legacy.Close()
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}

		if _, err := wal.Open(fs, wal.WithClock(clk)); !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment with legacy wal-s* alongside valid segment, got %v", err)
		}

		// Removing only the legacy wal-s* file allows Open to succeed cleanly
		// while still ignoring unrelated checkpoint files.
		if err := fs.Remove("wal-s03-00000009.seg"); err != nil {
			t.Fatalf("Remove legacy: %v", err)
		}
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
		w2, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open after removing legacy file: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != 1 {
			t.Fatalf("DurableLSN=%d, want 1", w2.DurableLSN())
		}
	})
}

// TestWALCloseReturnsErrorWhenHaltedWithDroppedRecords verifies that WAL.Close
// returns ErrWALHalted (wrapping the underlying cause) rather than nil whenever
// a halted WAL has dropped staged or pending records (durableLSN < stagedLSN or
// len(pending) > 0), without retrying Fdatasync.
func TestWALCloseReturnsErrorWhenHaltedWithDroppedRecords(t *testing.T) {
	t.Run("halted_during_sync_drops_staged_record", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7401))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithWALDelay(0))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 3; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("durable-%d", i)),
			}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}

		fs.InjectSyncError(sim.ErrInjectedIO, 1)
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("dropped-record"),
		}); !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("Append under sync failure: expected ErrWALHalted, got %v", err)
		}
		if w.DurableLSN() != 3 || w.StagedLSN() != 4 {
			t.Fatalf("expected durable=3 staged=4, got durable=%d staged=%d", w.DurableLSN(), w.StagedLSN())
		}

		syncsBeforeClose := fs.Stats().FdatasyncCount
		closeErr := w.Close()
		if !errors.Is(closeErr, wal.ErrWALHalted) {
			t.Fatalf("Close on halted WAL with dropped record: expected ErrWALHalted, got %v", closeErr)
		}
		if !errors.Is(closeErr, sim.ErrInjectedIO) {
			t.Fatalf("Close error should wrap root cause ErrInjectedIO, got %v", closeErr)
		}
		if got := fs.Stats().FdatasyncCount; got != syncsBeforeClose {
			t.Fatalf("Close retried Fdatasync after halt (%d -> %d)", syncsBeforeClose, got)
		}
		if handles := fs.Stats().OpenHandles; handles != 0 {
			t.Fatalf("leaked OpenHandles=%d after Close", handles)
		}
	})

	t.Run("halted_with_buffered_pending_records_under_twal", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7402))
		clk := sim.NewSimClock(time.Time{})

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithWALDelay(time.Hour))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("pending-1"),
		}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("pending-2"),
		}); err != nil {
			t.Fatalf("Append 2: %v", err)
		}

		// Fail segment header Fdatasync during Flush so pending records remain
		// unsynced (len(w.pending) > 0 && durableLSN < stagedLSN).
		fs.InjectSyncError(sim.ErrInjectedIO, 1)
		if err := w.Flush(); !errors.Is(err, wal.ErrWALHalted) {
			t.Fatalf("Flush under sync error: expected ErrWALHalted, got %v", err)
		}
		if st := w.Stats(); st.PendingRecords != 2 || st.DurableLSN != 0 || st.StagedLSN != 2 {
			t.Fatalf("unexpected stats after halt with pending records: %+v", st)
		}

		syncsBeforeClose := fs.Stats().FdatasyncCount
		closeErr := w.Close()
		if !errors.Is(closeErr, wal.ErrWALHalted) {
			t.Fatalf("Close on halted WAL with pending records: expected ErrWALHalted, got %v", closeErr)
		}
		if !errors.Is(closeErr, sim.ErrInjectedIO) {
			t.Fatalf("Close error should wrap ErrInjectedIO, got %v", closeErr)
		}
		if got := fs.Stats().FdatasyncCount; got != syncsBeforeClose {
			t.Fatalf("Close retried Fdatasync after halt (%d -> %d)", syncsBeforeClose, got)
		}
		if handles := fs.Stats().OpenHandles; handles != 0 {
			t.Fatalf("leaked OpenHandles=%d after Close", handles)
		}
	})
}

// TestWALSealActiveSegmentEnablesReclaim checks that SealActiveSegment flushes
// pending records and seals an aging active segment off-lock, so Reclaim can
// delete it on quiet shards.  LSNs stay monotonic across a crash and reopen.
func TestWALSealActiveSegmentEnablesReclaim(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7501))
	clk := sim.NewSimClock(time.Time{})

	// Use large SegmentBytes (64 MiB) so normal small appends never auto-rotate.
	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithSegmentBytes(wal.DefaultSegmentBytes),
		wal.WithWALDelay(10*time.Millisecond),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Sealing an empty WAL is a no-op with zero I/O.
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment on empty WAL: %v", err)
	}
	if st := w.Stats(); st.Segments != 0 || st.SealedSegments != 0 {
		t.Fatalf("expected 0 segments on empty WAL, got %+v", st)
	}

	// stage three small records under T_wal > 0 (so they are still pending!).
	for i := 1; i <= 3; i++ {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: uint32(i),
			Term:    1,
			Payload: []byte(fmt.Sprintf("quiet-shard-rec-%d", i)),
		})
		if err != nil || lsn != uint64(i) {
			t.Fatalf("Append %d: lsn=%d err=%v", i, lsn, err)
		}
	}
	if w.DurableLSN() != 0 || w.StagedLSN() != 3 {
		t.Fatalf("expected staged=3 durable=0 before seal, got staged=%d durable=%d", w.StagedLSN(), w.DurableLSN())
	}

	// Reclaim before sealing cannot reclaim anything because no segment is sealed.
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return 100 }, 0)
	if err != nil || reclaimed != 0 {
		t.Fatalf("Reclaim before seal: reclaimed=%d err=%v, want 0 nil", reclaimed, err)
	}

	// SealActiveSegment flushes pending records, seals segment 1, and rotates to empty segment 2!
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	st := w.Stats()
	if st.DurableLSN != 3 || st.PendingRecords != 0 || st.SealedSegments != 1 || st.Segments != 2 {
		t.Fatalf("unexpected stats after SealActiveSegment: %+v", st)
	}

	// Calling SealActiveSegment again when active segment is empty is a zero-I/O no-op.
	syncsBefore := fs.Stats().FdatasyncCount
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("second SealActiveSegment: %v", err)
	}
	if fs.Stats().FdatasyncCount != syncsBefore {
		t.Fatalf("second SealActiveSegment on empty active segment performed unexpected Fdatasync")
	}
	if st := w.Stats(); st.SealedSegments != 1 || st.Segments != 2 {
		t.Fatalf("unexpected stats after second SealActiveSegment: %+v", st)
	}

	// Now Reclaim MUST reclaim the sealed segment 1!
	reclaimed, err = w.Reclaim(func(uint32) uint64 { return 100 }, 0)
	if err != nil || reclaimed != 1 {
		t.Fatalf("Reclaim after SealActiveSegment: reclaimed=%d err=%v, want 1 nil", reclaimed, err)
	}
	if st := w.Stats(); st.SealedSegments != 0 || st.Segments != 1 || st.ReclaimedSegments != 1 {
		t.Fatalf("unexpected stats after Reclaim: %+v", st)
	}

	// Abrupt power loss after sealing & reclaiming: empty segment 2's BaseLSN
	// header preserves DurableLSN == 3 across restart!
	fs.Crash(sim.PowerLossDropAll)

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(wal.DefaultSegmentBytes))
	if err != nil {
		t.Fatalf("Reopen after crash: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if w2.DurableLSN() != 3 {
		t.Fatalf("recovered DurableLSN=%d, want 3", w2.DurableLSN())
	}
	nextLSN, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    2,
		Payload: []byte("post-seal-reclaim"),
	})
	if err != nil || nextLSN != 4 {
		t.Fatalf("Append after reopen: lsn=%d err=%v, want 4 nil", nextLSN, err)
	}
}

// filterSegFiles returns only WAL segment filenames (wal-*.seg) from a FileStore.List result.
func filterSegFiles(names []string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, "wal-") && strings.HasSuffix(n, ".seg") {
			out = append(out, n)
		}
	}
	return out
}

// buildValidBatchFrame encodes a well-formed, CRC32C-valid uncompressed IBAT
// batch frame salted with segID containing a single record.
func buildValidBatchFrame(segID uint64, rec wal.Record) []byte {
	const recordHeaderSize = 36
	raw := make([]byte, recordHeaderSize+len(rec.Payload))
	raw[0] = byte(rec.Type)
	binary.LittleEndian.PutUint32(raw[4:8], rec.ShardID)
	binary.LittleEndian.PutUint64(raw[8:16], rec.Term)
	binary.LittleEndian.PutUint64(raw[16:24], rec.LSN)
	binary.LittleEndian.PutUint64(raw[24:32], rec.PrefixHash)
	binary.LittleEndian.PutUint32(raw[32:36], uint32(len(rec.Payload)))
	copy(raw[recordHeaderSize:], rec.Payload)

	frame := make([]byte, wal.BatchHeaderSize+len(raw))
	copy(frame[0:4], "IBAT")
	frame[4] = 1
	binary.LittleEndian.PutUint32(frame[8:12], uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[12:16], uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[16:20], 1)
	binary.LittleEndian.PutUint64(frame[20:28], rec.LSN)
	binary.LittleEndian.PutUint64(frame[28:36], rec.LSN)
	copy(frame[wal.BatchHeaderSize:], raw)

	tab := crc32.MakeTable(crc32.Castagnoli)
	var segIDBytes [8]byte
	binary.LittleEndian.PutUint64(segIDBytes[:], segID)
	crc := crc32.Update(0, tab, segIDBytes[:])
	crc = crc32.Update(crc, tab, frame[4:36])
	crc = crc32.Update(crc, tab, raw)
	binary.LittleEndian.PutUint32(frame[36:40], crc)
	return frame
}

// sealTail returns footer and then a trailer that points at footerOff.  The
// trailer CRC is CRC32C over (segID, sealNonce) LE16, the footer and the
// trailer, matching the sealed segment format.
func sealTail(footerOff int, segID, sealNonce uint64, footer []byte) []byte {
	tr := make([]byte, wal.SegmentTrailerSize)
	binary.LittleEndian.PutUint64(tr[0:8], uint64(footerOff))
	binary.LittleEndian.PutUint32(tr[8:12], uint32(len(footer)))
	copy(tr[16:20], "IEND")
	binary.LittleEndian.PutUint16(tr[20:22], 1)
	var salt [16]byte
	binary.LittleEndian.PutUint64(salt[0:8], segID)
	binary.LittleEndian.PutUint64(salt[8:16], sealNonce)
	tab := crc32.MakeTable(crc32.Castagnoli)
	crc := crc32.Update(0, tab, salt[:])
	crc = crc32.Update(crc, tab, footer)
	crc = crc32.Update(crc, tab, tr[0:12])
	crc = crc32.Update(crc, tab, tr[16:24])
	binary.LittleEndian.PutUint32(tr[12:16], crc)
	return append(append([]byte(nil), footer...), tr...)
}

// footerBytes encodes a segment footer with the given LSN bounds and spans.
func footerBytes(minLSN, maxLSN uint64, spans ...wal.ShardSpan) []byte {
	b := make([]byte, 24+48*len(spans))
	copy(b[0:4], "IFTR")
	binary.LittleEndian.PutUint32(b[4:8], uint32(len(spans)))
	binary.LittleEndian.PutUint64(b[8:16], minLSN)
	binary.LittleEndian.PutUint64(b[16:24], maxLSN)
	for i, sp := range spans {
		e := b[24+48*i:]
		binary.LittleEndian.PutUint32(e[0:4], sp.ShardID)
		binary.LittleEndian.PutUint32(e[4:8], sp.FirstOff)
		binary.LittleEndian.PutUint32(e[8:12], sp.LastOff)
		binary.LittleEndian.PutUint64(e[12:20], sp.MinLSN)
		binary.LittleEndian.PutUint64(e[20:28], sp.MaxLSN)
		binary.LittleEndian.PutUint32(e[28:32], sp.RecordCount)
		binary.LittleEndian.PutUint64(e[32:40], sp.LastTerm)
		binary.LittleEndian.PutUint64(e[40:48], sp.LastPrefixHash)
	}
	return b
}

// TestWALForgedSealInPayloadIsNotTrusted appends a record whose payload ends
// with a footer and trailer, so the active segment ends like a sealed one.
// Close does not seal the active segment, so the next Open must scan it and
// keep every acknowledged record.
func TestWALForgedSealInPayloadIsNotTrusted(t *testing.T) {
	// every record in a batch starts with a 36-byte record header.
	const recordHeaderSize = 36
	oneSpan := func(off int) wal.ShardSpan {
		return wal.ShardSpan{
			ShardID:     1,
			FirstOff:    uint32(off),
			LastOff:     uint32(off),
			MinLSN:      4,
			MaxLSN:      4,
			RecordCount: 1,
			LastTerm:    1,
		}
	}
	forgeries := []struct {
		name string
		// tail returns the bytes that end the payload.  seg is the segment
		// before the append, batchOff is where the payload's batch starts and
		// tailOff is where the returned bytes start in the segment.
		tail func(seg []byte, batchOff, tailOff int) []byte
	}{
		{
			// wrong salt and no spans.
			name: "unsalted_no_spans",
			tail: func(seg []byte, batchOff, tailOff int) []byte {
				return sealTail(tailOff, 0, 0, footerBytes(0, 0))
			},
		},
		{
			// the correct (SegmentID, SealNonce) salt, but the footer starts
			// inside the payload of the last batch instead of where that batch ends.
			name: "header_salt_footer_inside_batch",
			tail: func(seg []byte, batchOff, tailOff int) []byte {
				sealNonce := binary.LittleEndian.Uint64(seg[40:48])
				return sealTail(tailOff, 1, sealNonce, footerBytes(4, 4, oneSpan(batchOff)))
			},
		},
		{
			// a batch frame header inside the payload that ends where the
			// footer starts, but wrong salt.
			name: "embedded_frame_no_salt",
			tail: func(seg []byte, batchOff, tailOff int) []byte {
				frame := make([]byte, wal.BatchHeaderSize+8)
				copy(frame[0:4], "IBAT")
				frame[4] = 1
				binary.LittleEndian.PutUint32(frame[8:12], 8)
				binary.LittleEndian.PutUint32(frame[12:16], 8)
				binary.LittleEndian.PutUint32(frame[16:20], 1)
				binary.LittleEndian.PutUint64(frame[20:28], 4)
				binary.LittleEndian.PutUint64(frame[28:36], 4)
				footer := footerBytes(4, 4, oneSpan(tailOff))
				return append(frame, sealTail(tailOff+len(frame), 0, 0, footer)...)
			},
		},
		{
			// a complete, valid-CRC inner IBAT batch + salted IFTR + IEND using
			// the real (SegmentID, SealNonce) read from disk (FirstOff != dataOff).
			name: "embedded_valid_crc_frame_with_header_salt",
			tail: func(seg []byte, batchOff, tailOff int) []byte {
				frame := buildValidBatchFrame(1, wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					LSN:     4,
					Payload: []byte("forged"),
				})
				footer := footerBytes(4, 4, oneSpan(tailOff))
				sealNonce := binary.LittleEndian.Uint64(seg[40:48])
				return append(frame, sealTail(tailOff+len(frame), 1, sealNonce, footer)...)
			},
		},
	}

	for _, fg := range forgeries {
		for _, lz4 := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/lz4=%v", fg.name, lz4), func(t *testing.T) {
				rng := sim.NewRand(7301)
				fs := sim.NewSimFS(rng)
				clk := sim.NewSimClock(time.Time{})
				open := func() *wal.WAL {
					w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
					if err != nil {
						t.Fatalf("Open: %v", err)
					}
					return w
				}

				w := open()
				var want [][]byte
				for i := 0; i < 3; i++ {
					p := []byte(fmt.Sprintf("acked-%d", i))
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1,
						Term:    1,
						Payload: p,
					}); err != nil {
						t.Fatalf("Append %d: %v", i, err)
					}
					want = append(want, p)
				}

				seg := fs.DurableSnapshot()["wal-00000001.seg"]
				batchOff := len(seg)
				// a long random prefix costs LZ4 more in literal lengths than
				// the zero bytes in the tail save, so the batch is stored raw
				// and the tail is the last bytes of the segment.
				payload := rng.Bytes(64 << 10)
				tailOff := batchOff + wal.BatchHeaderSize + recordHeaderSize + len(payload)
				payload = append(payload, fg.tail(seg, batchOff, tailOff)...)
				if lsn, err := w.Append(wal.Record{
					Type:    wal.RecDeferOp,
					ShardID: 1,
					Term:    1,
					Payload: payload,
				}); err != nil || lsn != 4 {
					t.Fatalf("Append forged payload: lsn=%d err=%v, want 4", lsn, err)
				}
				want = append(want, payload)
				if got := fs.DurableSnapshot()["wal-00000001.seg"]; !bytes.HasSuffix(got, payload) {
					t.Fatalf("segment does not end with the raw payload")
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				w2 := open()
				defer func() { _ = w2.Close() }()
				if got := w2.DurableLSN(); got != 4 {
					t.Fatalf("DurableLSN after reopen = %d, want 4", got)
				}
				lsn, err := w2.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte("after-reopen"),
				})
				if err != nil || lsn != 5 {
					t.Fatalf("Append after reopen: lsn=%d err=%v, want 5", lsn, err)
				}
				want = append(want, []byte("after-reopen"))

				// a checkpoint of 0 keeps every segment that has a span, so
				// only a segment with no spans can be reclaimed.
				if _, err := w2.Reclaim(func(uint32) uint64 { return 0 }, 0); err != nil {
					t.Fatalf("Reclaim: %v", err)
				}
				var got [][]byte
				if err := w2.Replay(1, func(r wal.Record) error {
					got = append(got, r.Payload)
					return nil
				}); err != nil {
					t.Fatalf("Replay: %v", err)
				}
				if len(got) != len(want) {
					t.Fatalf("replayed %d records, want %d", len(got), len(want))
				}
				for i := range want {
					if !bytes.Equal(got[i], want[i]) {
						t.Fatalf("record %d payload mismatch", i)
					}
				}
			})
		}
	}

	// Single-batch active segment attack: even when the attacker reads the real
	// (SegmentID, SealNonce) from disk and sets FirstOff=dataOff, LastOff=tailOff
	// with a complete valid-CRC inner IBAT batch + salted IFTR + IEND, Open must
	// STILL reject the forged footer because the real first batch at dataOff
	// extends past footerOff.
	for _, lz4 := range []bool{true, false} {
		t.Run(fmt.Sprintf("single_batch_valid_crc_inner_frame_known_salt/lz4=%v", lz4), func(t *testing.T) {
			rng := sim.NewRand(7399)
			fs := sim.NewSimFS(rng)
			clk := sim.NewSimClock(time.Time{})
			open := func() *wal.WAL {
				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				return w
			}

			w := open()
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("seg1-rec"),
			}); err != nil {
				t.Fatalf("Append seg1: %v", err)
			}
			// Seal segment 1 so empty active segment 2 is on disk with its SealNonce readable.
			if err := w.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}

			seg2 := fs.DurableSnapshot()["wal-00000002.seg"]
			dataOff := len(seg2)
			payload := rng.Bytes(64 << 10)
			tailOff := dataOff + wal.BatchHeaderSize + recordHeaderSize + len(payload)
			innerFrame := buildValidBatchFrame(2, wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				LSN:     2,
				Payload: []byte("inner-forged"),
			})
			forgedSpan := wal.ShardSpan{
				ShardID:     1,
				FirstOff:    uint32(dataOff),
				LastOff:     uint32(tailOff),
				MinLSN:      2,
				MaxLSN:      2,
				RecordCount: 1,
				LastTerm:    1,
			}
			footer := footerBytes(2, 2, forgedSpan)
			payload = append(payload, innerFrame...)
			sealNonce := binary.LittleEndian.Uint64(seg2[40:48])
			payload = append(payload, sealTail(tailOff+len(innerFrame), 2, sealNonce, footer)...)

			lsn, err := w.Append(wal.Record{
				Type:    wal.RecDeferOp,
				ShardID: 1,
				Term:    1,
				Payload: payload,
			})
			if err != nil || lsn != 2 {
				t.Fatalf("Append forged single-batch payload: lsn=%d err=%v, want 2", lsn, err)
			}
			if got := fs.DurableSnapshot()["wal-00000002.seg"]; !bytes.HasSuffix(got, payload) {
				t.Fatalf("segment 2 does not end with the raw forged payload")
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			w2 := open()
			defer func() { _ = w2.Close() }()
			if st := w2.Stats(); st.SealedSegments != 1 {
				t.Fatalf("SealedSegments = %d, want 1 (segment 2 must NOT be treated as sealed)", st.SealedSegments)
			}
			var got [][]byte
			if err := w2.Replay(1, func(r wal.Record) error {
				got = append(got, r.Payload)
				return nil
			}); err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if len(got) != 2 || !bytes.Equal(got[0], []byte("seg1-rec")) || !bytes.Equal(got[1], payload) {
				t.Fatalf("recovered records mismatch: got %d records", len(got))
			}
		})
	}

	t.Run("seal_nonce_makes_header_crc_unpredictable", func(t *testing.T) {
		clk := sys.NewRealClock()
		makeFirstSeg := func(seed uint64) []byte {
			fs := sim.NewSimFS(sim.NewRand(seed))
			w, err := wal.Open(fs, wal.WithClock(clk))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("a")}); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			return fs.DurableSnapshot()["wal-00000001.seg"]
		}
		segA := makeFirstSeg(1)
		segB := makeFirstSeg(2)
		if bytes.Equal(segA[40:48], segB[40:48]) {
			t.Fatalf("expected distinct random SealNonce across independent segments, both got %x", segA[40:48])
		}
		if bytes.Equal(segA[32:36], segB[32:36]) {
			t.Fatalf("expected distinct HeaderCRC32C across independent segments, both got %x", segA[32:36])
		}
	})

	t.Run("sim_clock_seal_nonce_is_deterministic", func(t *testing.T) {
		makeFirstSeg := func() []byte {
			fs := sim.NewSimFS(sim.NewRand(7701))
			clk := sim.NewSimClock(time.Unix(1700000000, 0))
			w, err := wal.Open(fs, wal.WithClock(clk))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("deterministic")}); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			return fs.DurableSnapshot()["wal-00000001.seg"]
		}
		segA := makeFirstSeg()
		segB := makeFirstSeg()
		if !bytes.Equal(segA, segB) {
			t.Fatalf("expected byte-identical segment files under SimClock with same seed")
		}
	})
}

// TestWALTermRules checks that a record cannot go back to an older term on
// its shard, and that a term barrier must start a newer term directly after
// the shard's last record.
func TestWALTermRules(t *testing.T) {
	t.Run("rejections", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7401))
		clk := sim.NewSimClock(time.Time{})
		w, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		appendRec := func(w *wal.WAL, shard uint32, term uint64) (uint64, error) {
			return w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: shard,
				Term:    term,
				Payload: []byte("p"),
			})
		}
		if _, err := appendRec(w, 1, 1); err != nil {
			t.Fatalf("Append shard 1: %v", err)
		}
		if _, err := appendRec(w, 2, 1); err != nil {
			t.Fatalf("Append shard 2: %v", err)
		}
		if lsn, err := w.AppendTermBarrier(1, 7, 1, 1); err != nil || lsn != 3 {
			t.Fatalf("AppendTermBarrier term 7: lsn=%d err=%v, want 3", lsn, err)
		}

		rejects := []struct {
			name string
			call func() error
			want error
		}{
			{
				name: "record_below_last_term",
				call: func() error {
					_, err := appendRec(w, 1, 3)
					return err
				},
				want: wal.ErrStaleTerm,
			},
			{
				name: "batch_record_below_last_term",
				call: func() error {
					_, err := w.AppendBatch([]wal.Record{
						{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("ok")},
						{Type: wal.RecSaveStep, ShardID: 1, Term: 6, Payload: []byte("stale")},
					})
					return err
				},
				want: wal.ErrStaleTerm,
			},
			{
				name: "staged_record_below_last_term",
				call: func() error {
					_, err := w.AppendStaged(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1,
						Term:    6,
						Payload: []byte("stale"),
					}, false)
					return err
				},
				want: wal.ErrStaleTerm,
			},
			{
				name: "barrier_below_last_term",
				call: func() error {
					_, err := w.AppendTermBarrier(1, 2, 9, 999)
					return err
				},
				want: wal.ErrInvalidTermBarrier,
			},
			{
				name: "barrier_at_last_term",
				call: func() error {
					_, err := w.AppendTermBarrier(1, 7, 7, 3)
					return err
				},
				want: wal.ErrInvalidTermBarrier,
			},
			{
				name: "barrier_prev_term_not_last_term",
				call: func() error {
					_, err := w.AppendTermBarrier(1, 8, 1, 3)
					return err
				},
				want: wal.ErrInvalidTermBarrier,
			},
			{
				name: "barrier_prev_lsn_not_shard_last_lsn",
				call: func() error {
					_, err := w.AppendTermBarrier(1, 8, 7, 2)
					return err
				},
				want: wal.ErrInvalidTermBarrier,
			},
			{
				name: "barrier_record_term_not_payload_term",
				call: func() error {
					_, err := w.Append(wal.Record{
						Type:    wal.RecTermBarrier,
						ShardID: 1,
						Term:    9,
						Payload: wal.EncodeTermBarrier(wal.TermBarrierPayload{
							Term:     8,
							PrevTerm: 7,
							PrevLSN:  3,
						}),
					})
					return err
				},
				want: wal.ErrInvalidTermBarrier,
			},
			{
				name: "barrier_payload_malformed",
				call: func() error {
					_, err := w.Append(wal.Record{
						Type:    wal.RecTermBarrier,
						ShardID: 1,
						Term:    8,
						Payload: []byte("not-a-barrier"),
					})
					return err
				},
				want: wal.ErrInvalidRecord,
			},
		}
		for _, rc := range rejects {
			if err := rc.call(); !errors.Is(err, rc.want) {
				t.Fatalf("%s: got %v, want %v", rc.name, err, rc.want)
			}
			if w.StagedLSN() != 3 || w.DurableLSN() != 3 {
				t.Fatalf("%s: rejected append moved staged=%d durable=%d, want 3", rc.name, w.StagedLSN(), w.DurableLSN())
			}
		}

		if lsn, err := appendRec(w, 1, 7); err != nil || lsn != 4 {
			t.Fatalf("Append at last term: lsn=%d err=%v, want 4", lsn, err)
		}
		if lsn, err := w.AppendTermBarrier(1, 8, 7, 4); err != nil || lsn != 5 {
			t.Fatalf("AppendTermBarrier term 8: lsn=%d err=%v, want 5", lsn, err)
		}
		// a shard with no records has term 0 and last LSN 0.
		if lsn, err := w.AppendTermBarrier(3, 1, 0, 0); err != nil || lsn != 6 {
			t.Fatalf("AppendTermBarrier on new shard: lsn=%d err=%v, want 6", lsn, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		for shard, wantTerm := range map[uint32]uint64{1: 8, 2: 1, 3: 1} {
			if st, ok := w2.ShardState(shard); !ok || st.LastTerm != wantTerm {
				t.Fatalf("shard %d after reopen: state=%+v found=%v, want LastTerm %d", shard, st, ok, wantTerm)
			}
		}
		if _, err := appendRec(w2, 1, 7); !errors.Is(err, wal.ErrStaleTerm) {
			t.Fatalf("Append below term after reopen: got %v, want ErrStaleTerm", err)
		}
	})

	t.Run("barrier_follows_staged_record", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7402))
		clk := sim.NewSimClock(time.Time{})
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithWALDelay(5*time.Second))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("staged"),
		})
		if err != nil || w.DurableLSN() != 0 {
			t.Fatalf("Append under T_wal: lsn=%d durable=%d err=%v", lsn, w.DurableLSN(), err)
		}
		if got, err := w.AppendTermBarrier(1, 2, 1, lsn); err != nil || got != lsn+1 {
			t.Fatalf("AppendTermBarrier after staged record: lsn=%d err=%v", got, err)
		}
		if w.DurableLSN() != lsn+1 {
			t.Fatalf("DurableLSN=%d, want %d", w.DurableLSN(), lsn+1)
		}
	})
}

// TestWALShardStateSurvivesReclaim seals and reclaims every segment that contains
// a shard's records.  The header of the segment that remains keeps each shard's
// term, last LSN and prefix hash, so a reopen still knows the term floor.
func TestWALShardStateSurvivesReclaim(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7501))
	clk := sim.NewSimClock(time.Time{})
	open := func() *wal.WAL {
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithSegmentBytes(256))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		return w
	}

	w := open()
	lastLSN := make(map[uint32]uint64)
	for i := 0; i < 12; i++ {
		shard := uint32(1 + i%2)
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: shard,
			Term:    1,
			Payload: bytes.Repeat([]byte{byte('a' + i)}, 48),
		})
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		lastLSN[shard] = lsn
	}
	barrierLSN, err := w.AppendTermBarrier(1, 9, 1, lastLSN[1])
	if err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}
	want := w.AllShardStates()
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if n, err := w.Reclaim(func(uint32) uint64 { return math.MaxUint64 }, 0); err != nil || n < 2 {
		t.Fatalf("Reclaim: n=%d err=%v, want >= 2 segments", n, err)
	}
	if st := w.Stats(); st.Segments != 1 || st.SealedSegments != 0 {
		t.Fatalf("after Reclaim: %+v, want only the empty active segment", st)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2 := open()
	defer func() { _ = w2.Close() }()
	if got := w2.AllShardStates(); !maps.Equal(got, want) {
		t.Fatalf("AllShardStates after reclaim and reopen = %+v, want %+v", got, want)
	}
	if st, ok := w2.ShardState(1); !ok || st.LastTerm != 9 || st.DurableLSN != barrierLSN {
		t.Fatalf("ShardState(1) = %+v found=%v, want LastTerm 9 DurableLSN %d", st, ok, barrierLSN)
	}
	if _, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    8,
		Payload: []byte("stale"),
	}); !errors.Is(err, wal.ErrStaleTerm) {
		t.Fatalf("Append below term floor: got %v, want ErrStaleTerm", err)
	}

	p := []byte("after-reclaim")
	lsn, err := w2.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    9,
		Payload: p,
	})
	if err != nil || lsn != barrierLSN+1 {
		t.Fatalf("Append after reclaim: lsn=%d err=%v, want %d", lsn, err, barrierLSN+1)
	}
	var got []wal.Record
	if err := w2.Replay(1, func(r wal.Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	wantHash := wal.NextPrefixHash(want[1].PrefixHash, 9, lsn, wal.RecSaveStep, p)
	if len(got) != 1 || got[0].PrefixHash != wantHash {
		t.Fatalf("replayed %+v, want one record with PrefixHash 0x%x", got, wantHash)
	}
	if _, err := w2.AppendTermBarrier(1, 10, 9, lsn); err != nil {
		t.Fatalf("AppendTermBarrier after reclaim: %v", err)
	}
}

// TestWALOpenLocksDirectory opens a second WAL on a directory while the first
// one is open.  Two writers truncate and overwrite each other's segments, so
// the second Open must fail until the first one closes.
func TestWALOpenLocksDirectory(t *testing.T) {
	stores := []struct {
		name string
		// pair returns two FileStores for one directory.
		pair func(t *testing.T) (sys.FileStore, sys.FileStore)
	}{
		{
			name: "sim",
			pair: func(t *testing.T) (sys.FileStore, sys.FileStore) {
				fs := sim.NewSimFS(sim.NewRand(7601))
				return fs, fs
			},
		},
		{
			name: "os",
			pair: func(t *testing.T) (sys.FileStore, sys.FileStore) {
				dir := t.TempDir()
				a, err := sys.NewOSFileStore(dir)
				if err != nil {
					t.Fatalf("NewOSFileStore: %v", err)
				}
				b, err := sys.NewOSFileStore(dir)
				if err != nil {
					t.Fatalf("NewOSFileStore: %v", err)
				}
				return a, b
			},
		},
	}
	appendRec := func(t *testing.T, w *wal.WAL) uint64 {
		t.Helper()
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("p"),
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		return lsn
	}

	for _, st := range stores {
		t.Run(st.name, func(t *testing.T) {
			a, b := st.pair(t)
			if _, ok := a.(sys.Locker); !ok {
				t.Skip("OSFileStore does not implement sys.Locker on this platform")
			}
			w1, err := wal.Open(a)
			if err != nil {
				t.Fatalf("Open first: %v", err)
			}
			appendRec(t, w1)
			if w2, err := wal.Open(b); !errors.Is(err, sys.ErrLocked) {
				if w2 != nil {
					_ = w2.Close()
				}
				t.Fatalf("Open second: got %v, want sys.ErrLocked", err)
			}
			if lsn := appendRec(t, w1); lsn != 2 {
				t.Fatalf("Append after rejected Open: lsn=%d, want 2", lsn)
			}
			if err := w1.Close(); err != nil {
				t.Fatalf("Close first: %v", err)
			}

			w2, err := wal.Open(b)
			if err != nil {
				t.Fatalf("Open after Close: %v", err)
			}
			if got := w2.DurableLSN(); got != 2 {
				t.Fatalf("DurableLSN=%d, want 2", got)
			}
			if err := w2.Close(); err != nil {
				t.Fatalf("Close second: %v", err)
			}
		})
	}

	t.Run("sim_crash_releases_lock", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7602))
		w1, err := wal.Open(fs)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		appendRec(t, w1)
		fs.Crash(sim.PowerLossDropAll)

		w2, err := wal.Open(fs)
		if err != nil {
			t.Fatalf("Open after crash: %v", err)
		}
		defer func() { _ = w2.Close() }()
		// closing the WAL from before the crash must not release the lock
		// that w2 took after it.
		_ = w1.Close()
		if w3, err := wal.Open(fs); !errors.Is(err, sys.ErrLocked) {
			if w3 != nil {
				_ = w3.Close()
			}
			t.Fatalf("Open while w2 is open: got %v, want sys.ErrLocked", err)
		}
	})
}

// TestWALRepeatedInitialSegmentENOSPCRecovers verifies that repeated ENOSPC
// failures during initial segment creation do not advance nextSegID or leave an
// unrecoverable orphan, while bit-rot on a sole post-Reclaim empty active
// segment (id > 1, non-zero header) still fails closed with ErrCorruptSegment.
func TestWALRepeatedInitialSegmentENOSPCRecovers(t *testing.T) {
	t.Run("repeated_enospc_on_initial_segment_creation", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7711))
		clk := sim.NewSimClock(time.Unix(1700000000, 0))

		// Cap disk below SegmentHeaderSize so initial segment creation fails
		// with ENOSPC after creating the file entry.
		fs.SetCapacityLimit(16)

		for attempt := 1; attempt <= 2; attempt++ {
			w, err := wal.Open(fs, wal.WithClock(clk))
			if err != nil {
				t.Fatalf("attempt %d Open: %v", attempt, err)
			}
			_, err = w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("blocked"),
			})
			if !errors.Is(err, wal.ErrWALHalted) {
				t.Fatalf("attempt %d Append under ENOSPC: got %v, want ErrWALHalted", attempt, err)
			}
			if closeErr := w.Close(); closeErr != nil && !errors.Is(closeErr, wal.ErrWALHalted) {
				t.Fatalf("attempt %d Close: %v", attempt, closeErr)
			}

			// Simulate a torn partial header (<= SegmentHeaderSize) left behind
			// on attempt 2 as well as the 0-byte file from attempt 1.
			if attempt == 2 {
				f, openErr := fs.Open("wal-00000001.seg")
				if openErr != nil {
					t.Fatalf("open partial seg: %v", openErr)
				}
				if _, wErr := f.Pwrite([]byte("IWAL\x01\x00\x00\x00"), 0); wErr != nil {
					t.Fatalf("write partial header: %v", wErr)
				}
				_ = f.Fdatasync()
				_ = f.Close()
				_ = fs.SyncDir()
			}
		}

		// Clear ENOSPC; Open must remove the orphan and allow clean Append + reopen.
		fs.SetCapacityLimit(0)
		w, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open after repeated ENOSPC: %v", err)
		}
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("recovered-ok"),
		})
		if err != nil || lsn != 1 {
			t.Fatalf("Append after recovery: lsn=%d err=%v, want 1 nil", lsn, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Reopen after recovery: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.DurableLSN() != 1 {
			t.Fatalf("DurableLSN=%d, want 1", w2.DurableLSN())
		}
		var got [][]byte
		if err := w2.Replay(1, func(r wal.Record) error {
			got = append(got, r.Payload)
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if len(got) != 1 || !bytes.Equal(got[0], []byte("recovered-ok")) {
			t.Fatalf("replayed %q, want [recovered-ok]", got)
		}
	})

	t.Run("sole_partial_header_higher_id_orphan_removed_while_post_reclaim_bitrot_fails_closed", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7712))
		clk := sim.NewSimClock(time.Unix(1700000000, 0))

		// A sole segment with size <= SegmentHeaderSize (even with id == 2,
		// e.g. 20 bytes from a partial header write) cannot be a post-Reclaim
		// active segment (which carries at least one shard state, >= 76 bytes)
		// and must be cleaned up on Open without advancing nextSegID.
		f, err := fs.Open("wal-00000002.seg")
		if err != nil {
			t.Fatalf("create partial-header orphan: %v", err)
		}
		if _, err := f.Pwrite(bytes.Repeat([]byte("I"), 20), 0); err != nil {
			t.Fatalf("write partial header: %v", err)
		}
		_ = f.Fdatasync()
		_ = f.Close()
		_ = fs.SyncDir()

		w, err := wal.Open(fs, wal.WithClock(clk))
		if err != nil {
			t.Fatalf("Open with sole 20-byte partial-header seg 2: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    3,
			Payload: []byte("before-reclaim"),
		}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		// nextSegID must not have been advanced by the removed sole orphan.
		if names, err := fs.List(); err != nil {
			t.Fatalf("List: %v", err)
		} else if segs := filterSegFiles(names); len(segs) != 1 || segs[0] != "wal-00000001.seg" {
			t.Fatalf("expected sole orphan removal to keep nextSegID=1, got %v", segs)
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if n, err := w.Reclaim(func(uint32) uint64 { return math.MaxUint64 }, 0); err != nil || n != 1 {
			t.Fatalf("Reclaim: n=%d err=%v, want 1 nil", n, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Now only the empty active segment wal-00000002.seg (>= 76 bytes,
		// containing 48B header + 28B shard state) remains with durable BaseLSN
		// and shard term floor; bit-rot on its header must fail closed and
		// must not delete the file.
		if gotSize := len(fs.DurableSnapshot()["wal-00000002.seg"]); gotSize < wal.SegmentHeaderSize+28 {
			t.Fatalf("post-Reclaim active segment size=%d, want >= %d", gotSize, wal.SegmentHeaderSize+28)
		}
		fs.InjectBitRot("wal-00000002.seg", 8, 0x01)
		if _, err := wal.Open(fs, wal.WithClock(clk)); !errors.Is(err, wal.ErrCorruptSegment) {
			t.Fatalf("Open with bit-rot on sole post-Reclaim segment: got %v, want ErrCorruptSegment", err)
		}
		names, err := fs.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if segs := filterSegFiles(names); len(segs) != 1 || segs[0] != "wal-00000002.seg" {
			t.Fatalf("sole post-Reclaim segment must not be deleted on bit-rot, got %v", names)
		}
	})
}

// TestWALSealedLastBatchCorruptionHandling verifies both trailing (isLast) and
// non-last sealed segment handling when the last batch payload suffers bit-rot:
//   - Open trusts the verified (SegmentID, SealNonce)-salted footer without
//     truncating the corrupt last batch: DurableLSN stays at the sealed MaxLSN
//     and the next Append gets MaxLSN + 1 (never reusing an acknowledged LSN).
//   - Replay over the corrupted segment fails closed with ErrCorruptBatch.
//   - Once checkpoint advances past the corrupted segment, Reclaim deletes it
//     cleanly and subsequent Replay succeeds.
func TestWALSealedLastBatchCorruptionHandling(t *testing.T) {
	// Helper to locate the payload offset of the second batch in a segment that
	// has zero initial shard states (segment 1) and two single-record batches.
	secondBatchPayloadOff := func(t *testing.T, segBytes []byte) int64 {
		t.Helper()
		dataOff := int64(wal.SegmentHeaderSize) + int64(binary.LittleEndian.Uint32(segBytes[36:40]))
		firstCompLen := int64(binary.LittleEndian.Uint32(segBytes[dataOff+8 : dataOff+12]))
		secondBatchOff := dataOff + wal.BatchHeaderSize + firstCompLen
		if secondBatchOff+wal.BatchHeaderSize+1 >= int64(len(segBytes)) {
			t.Fatalf("unexpected segment layout: len=%d secondBatchOff=%d", len(segBytes), secondBatchOff)
		}
		return secondBatchOff + wal.BatchHeaderSize + 1
	}

	t.Run("trailing_sealed_corrupt_last_batch_opens_preserves_lsn_fails_replay_and_reclaims", func(t *testing.T) {
		for _, lz4 := range []bool{false, true} {
			t.Run(fmt.Sprintf("lz4=%v", lz4), func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(7721))
				clk := sim.NewSimClock(time.Unix(1700000000, 0))

				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				for i := 0; i < 2; i++ {
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1,
						Term:    1,
						Payload: bytes.Repeat([]byte(fmt.Sprintf("batch-%d-", i)), 16),
					}); err != nil {
						t.Fatalf("Append %d: %v", i, err)
					}
				}
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				// Remove the empty newly rotated segment 2 so sealed segment 1
				// is the trailing segment on disk (matching a crash right after
				// sealing segment 1 before creating segment 2).
				if err := fs.Remove("wal-00000002.seg"); err != nil {
					t.Fatalf("Remove seg 2: %v", err)
				}
				if err := fs.SyncDir(); err != nil {
					t.Fatalf("SyncDir: %v", err)
				}

				snap := fs.DurableSnapshot()["wal-00000001.seg"]
				origSize := len(snap)
				rotOff := secondBatchPayloadOff(t, snap)
				fs.InjectBitRot("wal-00000001.seg", rotOff, 0x01)

				// Open trusts the verified sealed footer without truncating the
				// corrupt batch or rolling back DurableLSN.
				w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
				if err != nil {
					t.Fatalf("Open on trailing sealed segment with corrupt last batch: %v", err)
				}
				defer func() { _ = w2.Close() }()

				if gotSize := len(fs.DurableSnapshot()["wal-00000001.seg"]); gotSize != origSize {
					t.Fatalf("trailing sealed segment was truncated: size=%d, want %d", gotSize, origSize)
				}
				if got := w2.DurableLSN(); got != 2 {
					t.Fatalf("DurableLSN = %d, want 2", got)
				}

				// Replay over segment 1 must fail closed with ErrCorruptBatch.
				if err := w2.Replay(0, func(wal.Record) error { return nil }); !errors.Is(err, wal.ErrCorruptBatch) {
					t.Fatalf("Replay(0) over corrupt trailing sealed segment: got %v, want ErrCorruptBatch", err)
				}

				// Next Append gets MaxLSN + 1 (3), never reusing the corrupt batch's LSN,
				// and creates active segment 2.
				nextLSN, err := w2.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte("after-corrupt-sealed"),
				})
				if err != nil || nextLSN != 3 {
					t.Fatalf("Append after reopen: lsn=%d err=%v, want 3 nil", nextLSN, err)
				}

				// Replay starting past segment 1 (LSN 3) succeeds.
				var liveLSNs []uint64
				if err := w2.Replay(3, func(r wal.Record) error {
					liveLSNs = append(liveLSNs, r.LSN)
					return nil
				}); err != nil {
					t.Fatalf("Replay(3): %v", err)
				}
				if len(liveLSNs) != 1 || liveLSNs[0] != 3 {
					t.Fatalf("Replay(3) LSNs = %v, want [3]", liveLSNs)
				}

				// Once checkpoint passes segment 1 (maxLSN=2 < 3), Reclaim removes it cleanly.
				reclaimed, err := w2.Reclaim(func(uint32) uint64 { return 3 }, 0)
				if err != nil || reclaimed != 1 {
					t.Fatalf("Reclaim: reclaimed=%d err=%v, want 1 nil", reclaimed, err)
				}
				var afterLSNs []uint64
				if err := w2.Replay(0, func(r wal.Record) error {
					afterLSNs = append(afterLSNs, r.LSN)
					return nil
				}); err != nil {
					t.Fatalf("Replay(0) after Reclaim: %v", err)
				}
				if len(afterLSNs) != 1 || afterLSNs[0] != 3 {
					t.Fatalf("Replay(0) after Reclaim LSNs = %v, want [3]", afterLSNs)
				}
			})
		}
	})

	t.Run("non_last_sealed_corrupt_last_batch_opens_reclaims_and_fails_replay", func(t *testing.T) {
		for _, lz4 := range []bool{false, true} {
			t.Run(fmt.Sprintf("lz4=%v", lz4), func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(7722))
				clk := sim.NewSimClock(time.Unix(1700000000, 0))

				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				// Write two batches into segment 1 and seal it.
				for i := 0; i < 2; i++ {
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1,
						Term:    1,
						Payload: bytes.Repeat([]byte(fmt.Sprintf("seg1-batch-%d-", i)), 16),
					}); err != nil {
						t.Fatalf("Append seg1 %d: %v", i, err)
					}
				}
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment 1: %v", err)
				}
				// Write two batches into segment 2 and seal it.
				for i := 0; i < 2; i++ {
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1,
						Term:    1,
						Payload: bytes.Repeat([]byte(fmt.Sprintf("seg2-batch-%d-", i)), 16),
					}); err != nil {
						t.Fatalf("Append seg2 %d: %v", i, err)
					}
				}
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment 2: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				// Corrupt a payload byte inside segment 1's last batch while
				// keeping its footer CRC valid.
				seg1Bytes := fs.DurableSnapshot()["wal-00000001.seg"]
				origSize := len(seg1Bytes)
				rotOff := secondBatchPayloadOff(t, seg1Bytes)
				fs.InjectBitRot("wal-00000001.seg", rotOff, 0x01)

				// Open must succeed without truncating segment 1.
				w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
				if err != nil {
					t.Fatalf("Open with bit-rot in non-last sealed segment: %v", err)
				}
				defer func() { _ = w2.Close() }()

				if gotSize := len(fs.DurableSnapshot()["wal-00000001.seg"]); gotSize != origSize {
					t.Fatalf("non-last sealed segment was truncated: size=%d, want %d", gotSize, origSize)
				}
				if got := w2.DurableLSN(); got != 4 {
					t.Fatalf("DurableLSN = %d, want 4", got)
				}

				// Next Append gets MaxLSN + 1 (5).
				nextLSN, err := w2.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte("after-non-last-corrupt"),
				})
				if err != nil || nextLSN != 5 {
					t.Fatalf("Append after reopen: lsn=%d err=%v, want 5 nil", nextLSN, err)
				}

				// Replay covering segment 1 must still fail closed with ErrCorruptBatch.
				if err := w2.Replay(0, func(wal.Record) error { return nil }); !errors.Is(err, wal.ErrCorruptBatch) {
					t.Fatalf("Replay(0) over corrupt non-last sealed segment: got %v, want ErrCorruptBatch", err)
				}

				// Replay starting after segment 1 (LSN 3) succeeds.
				var liveLSNs []uint64
				if err := w2.Replay(3, func(r wal.Record) error {
					liveLSNs = append(liveLSNs, r.LSN)
					return nil
				}); err != nil {
					t.Fatalf("Replay(3): %v", err)
				}
				if len(liveLSNs) != 3 || liveLSNs[0] != 3 || liveLSNs[1] != 4 || liveLSNs[2] != 5 {
					t.Fatalf("Replay(3) LSNs = %v, want [3 4 5]", liveLSNs)
				}

				// Reclaim can delete segment 1 once its checkpoint passes (maxLSN=2 < 3).
				reclaimed, err := w2.Reclaim(func(uint32) uint64 { return 3 }, 0)
				if err != nil || reclaimed != 1 {
					t.Fatalf("Reclaim: reclaimed=%d err=%v, want 1 nil", reclaimed, err)
				}
				// After segment 1 is reclaimed, Replay(0) succeeds cleanly over segments 2 and 3.
				var afterLSNs []uint64
				if err := w2.Replay(0, func(r wal.Record) error {
					afterLSNs = append(afterLSNs, r.LSN)
					return nil
				}); err != nil {
					t.Fatalf("Replay(0) after Reclaim: %v", err)
				}
				if len(afterLSNs) != 3 || afterLSNs[0] != 3 || afterLSNs[1] != 4 || afterLSNs[2] != 5 {
					t.Fatalf("Replay(0) after Reclaim LSNs = %v, want [3 4 5]", afterLSNs)
				}
			})
		}
	})
}

func TestWALForgetShardPersistenceAndRemount(t *testing.T) {
	t.Run("direct_reclaim_after_restart_and_remount_paths", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8901))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for _, sid := range []uint32{1, 2, 3} {
			for i := 1; i <= 4; i++ {
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: sid,
					Term:    1,
					Payload: []byte(fmt.Sprintf("s%d-%d", sid, i)),
				}); err != nil {
					t.Fatalf("append s%d-%d: %v", sid, i, err)
				}
			}
		}
		if err := w.SetCheckpoint(2, 3); err != nil {
			t.Fatalf("SetCheckpoint(2): %v", err)
		}
		if err := w.PersistCommittedLSN(2, 3); err != nil {
			t.Fatalf("PersistCommittedLSN(2): %v", err)
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("s1-seg2"),
		}); err != nil {
			t.Fatalf("append s1 seg2: %v", err)
		}

		// forget shards 2 and 3; ForgetShard preserves on-disk checkpoint (R) and
		// persisted committed (P) watermarks for shard 2 while marking it forgotten.
		if err := w.ForgetShard(2); err != nil {
			t.Fatalf("ForgetShard(2): %v", err)
		}
		if err := w.ForgetShard(3); err != nil {
			t.Fatalf("ForgetShard(3): %v", err)
		}
		if got := w.Checkpoint(2); got != 3 {
			t.Fatalf("Checkpoint(2) after ForgetShard = %d, want 3 (ForgetShard preserves R)", got)
		}
		if got := w.CommittedLSN(2); got != 3 || w.PersistedCommittedLSN(2) != 3 {
			t.Fatalf("committed(2) after ForgetShard = (%d, %d), want (3, 3) (ForgetShard preserves P)", got, w.PersistedCommittedLSN(2))
		}

		// Repeating ForgetShard on an already-forgotten shard must be a zero-I/O no-op.
		syncBefore := fs.Stats().SyncDirCount
		if err := w.ForgetShard(2); err != nil {
			t.Fatalf("repeat ForgetShard(2): %v", err)
		}
		if fs.Stats().SyncDirCount != syncBefore {
			t.Fatalf("repeat ForgetShard performed unexpected SyncDir")
		}

		// Power loss & reopen.
		fs.Crash(sim.PowerLossDropAll)
		_ = w.Close()

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen after ForgetShard: %v", err)
		}
		gotForg := w2.ForgottenShards()
		if len(gotForg) != 2 || gotForg[0] != 2 || gotForg[1] != 3 {
			t.Fatalf("ForgottenShards() = %v, want [2 3]", gotForg)
		}

		// Direct WAL.Reclaim ignores durably forgotten shards 2 & 3 even when callback returns 0 for them.
		n, err := w2.Reclaim(func(sid uint32) uint64 {
			if sid == 1 {
				return 5
			}
			return 0
		}, 0)
		if err != nil || n != 1 {
			t.Fatalf("Reclaim after restart: n=%d err=%v, want 1 nil", n, err)
		}

		// Re-mount shard 2 via bare Append and immediately crash without writing wal.ckpt:
		// Open must detect durable LSN > forgottenAtLSN and auto-un-forget shard 2!
		if _, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 2,
			Term:    2,
			Payload: []byte("s2-after-remount"),
		}); err != nil {
			t.Fatalf("append remounted shard 2: %v", err)
		}
		if w2.IsShardForgotten(2) {
			t.Fatalf("Append must clear forgotten marker in memory for shard 2")
		}
		// Re-mount shard 3 via AppendShardReset (durably clears forgotten marker in wal.ckpt).
		if err := w2.AppendShardReset(3, 2, 0, 0); err != nil {
			t.Fatalf("AppendShardReset(3): %v", err)
		}
		if w2.IsShardForgotten(3) {
			t.Fatalf("AppendShardReset must clear forgotten marker for shard 3")
		}

		fs.Crash(sim.PowerLossDropAll)
		_ = w2.Close()

		w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen after remount: %v", err)
		}
		defer func() { _ = w3.Close() }()
		if w3.IsShardForgotten(2) {
			t.Fatalf("shard 2 must be auto-un-forgotten after crash recovery of post-forget Append")
		}
		if w3.IsShardForgotten(3) {
			t.Fatalf("shard 3 must remain un-forgotten after AppendShardReset")
		}
		if len(w3.ForgottenShards()) != 0 {
			t.Fatalf("ForgottenShards() = %v, want empty", w3.ForgottenShards())
		}

		// UnforgetShard on a non-forgotten shard is a zero-I/O no-op.
		syncBefore = fs.Stats().SyncDirCount
		if err := w3.UnforgetShard(2); err != nil {
			t.Fatalf("UnforgetShard no-op: %v", err)
		}
		if fs.Stats().SyncDirCount != syncBefore {
			t.Fatalf("UnforgetShard no-op performed unexpected SyncDir")
		}
	})

	t.Run("unforget_via_set_checkpoint_and_unforget_method", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8902))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for _, sid := range []uint32{1, 2} {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: sid,
				Term:    1,
				Payload: []byte("init"),
			}); err != nil {
				t.Fatalf("append s%d: %v", sid, err)
			}
		}
		if err := w.ForgetShard(1); err != nil {
			t.Fatalf("ForgetShard(1): %v", err)
		}
		if err := w.ForgetShard(2); err != nil {
			t.Fatalf("ForgetShard(2): %v", err)
		}
		if err := w.SetCheckpoint(1, 2); err != nil {
			t.Fatalf("SetCheckpoint(1, 2): %v", err)
		}
		if err := w.UnforgetShard(2); err != nil {
			t.Fatalf("UnforgetShard(2): %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := w.ForgetShard(1); !errors.Is(err, wal.ErrWALClosed) {
			t.Fatalf("ForgetShard on closed WAL = %v, want ErrWALClosed", err)
		}
		if err := w.UnforgetShard(1); !errors.Is(err, wal.ErrWALClosed) {
			t.Fatalf("UnforgetShard on closed WAL = %v, want ErrWALClosed", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.IsShardForgotten(1) || w2.IsShardForgotten(2) {
			t.Fatalf("expected both shards un-forgotten after reopen, got %v", w2.ForgottenShards())
		}
		if got := w2.Checkpoint(1); got != 2 {
			t.Fatalf("Checkpoint(1) = %d, want 2", got)
		}
	})
}

func TestWALAppendBatchStaged(t *testing.T) {
	t.Run("empty_single_multi_and_force_sync", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8911))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithWALDelay(100*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Empty batch: zero I/O, WaitDurable is a no-op.
		statsBefore := fs.Stats()
		saEmpty, err := w.AppendBatchStaged(nil, true)
		if err != nil {
			t.Fatalf("AppendBatchStaged(nil): %v", err)
		}
		if saEmpty.LSN != 0 {
			t.Fatalf("empty sa.LSN = %d, want 0", saEmpty.LSN)
		}
		if err := w.WaitDurable(saEmpty); err != nil {
			t.Fatalf("WaitDurable(empty): %v", err)
		}
		if after := fs.Stats(); after.FdatasyncCount != statsBefore.FdatasyncCount {
			t.Fatalf("empty AppendBatchStaged performed disk I/O")
		}

		// Single-record batch with forceSync=false under T_wal > 0 stays buffered.
		sa1, err := w.AppendBatchStaged([]wal.Record{
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("one")},
		}, false)
		if err != nil {
			t.Fatalf("AppendBatchStaged(single, false): %v", err)
		}
		if sa1.LSN != 1 {
			t.Fatalf("sa1.LSN = %d, want 1", sa1.LSN)
		}
		if err := w.WaitDurable(sa1); err != nil {
			t.Fatalf("WaitDurable(sa1): %v", err)
		}
		if w.DurableLSN() != 0 {
			t.Fatalf("expected forceSync=false under T_wal>0 to remain buffered, DurableLSN=%d", w.DurableLSN())
		}

		// Multi-record batch with forceSync=false stays buffered too.
		sa2, err := w.AppendBatchStaged([]wal.Record{
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("two")},
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("three")},
			{Type: wal.RecKVOp, ShardID: 2, Term: 1, Payload: []byte("s2-one")},
		}, false)
		if err != nil {
			t.Fatalf("AppendBatchStaged(multi, false): %v", err)
		}
		if sa2.LSN != 1 { // last record is shard 2 LSN 1
			t.Fatalf("sa2.LSN = %d, want 1", sa2.LSN)
		}
		if err := w.WaitDurable(sa2); err != nil {
			t.Fatalf("WaitDurable(sa2): %v", err)
		}
		if w.DurableLSN() != 0 {
			t.Fatalf("expected buffered DurableLSN=0, got %d", w.DurableLSN())
		}
		if w.ShardStagedLSN(1) != 3 || w.ShardStagedLSN(2) != 1 {
			t.Fatalf("staged LSNs = (%d, %d), want (3, 1)", w.ShardStagedLSN(1), w.ShardStagedLSN(2))
		}

		// Multi-record batch with forceSync=true flushes everything immediately on WaitDurable.
		sa3, err := w.AppendBatchStaged([]wal.Record{
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("four")},
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("five")},
		}, true)
		if err != nil {
			t.Fatalf("AppendBatchStaged(multi, true): %v", err)
		}
		if sa3.LSN != 5 || sa3.Term != 1 || sa3.PrefixHash == 0 {
			t.Fatalf("unexpected sa3 = %+v", sa3)
		}
		if err := w.WaitDurable(sa3); err != nil {
			t.Fatalf("WaitDurable(sa3): %v", err)
		}
		if w.ShardDurableLSN(1) != 5 || w.ShardDurableLSN(2) != 1 {
			t.Fatalf("durable LSNs = (%d, %d), want (5, 1)", w.ShardDurableLSN(1), w.ShardDurableLSN(2))
		}
		if st, ok := w.ShardState(1); !ok || st.PrefixHash != sa3.PrefixHash {
			t.Fatalf("ShardState(1) = %+v ok=%v, want PrefixHash 0x%x", st, ok, sa3.PrefixHash)
		}

		fs.Crash(sim.PowerLossDropAll)
		_ = w.Close()

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if w2.ShardDurableLSN(1) != 5 || w2.ShardDurableLSN(2) != 1 {
			t.Fatalf("reopened durable LSNs = (%d, %d), want (5, 1)", w2.ShardDurableLSN(1), w2.ShardDurableLSN(2))
		}
		var s1Payloads []string
		if err := w2.ReplayShard(1, 1, func(r wal.Record) error {
			s1Payloads = append(s1Payloads, string(r.Payload))
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(1): %v", err)
		}
		want := []string{"one", "two", "three", "four", "five"}
		if len(s1Payloads) != len(want) {
			t.Fatalf("replayed %v, want %v", s1Payloads, want)
		}
		for i := range want {
			if s1Payloads[i] != want[i] {
				t.Fatalf("replayed[%d] = %q, want %q", i, s1Payloads[i], want[i])
			}
		}
	})

	t.Run("error_atomicity_no_partial_staging", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8912))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Second))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		// Seed shard 1 at LSN 2, Term 3.
		saSeed, err := w.AppendBatchStaged([]wal.Record{
			{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 1, Payload: []byte("a")},
			{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 2, Payload: []byte("b")},
		}, true)
		if err != nil {
			t.Fatalf("seed AppendBatchStaged: %v", err)
		}
		if err := w.WaitDurable(saSeed); err != nil {
			t.Fatalf("seed WaitDurable: %v", err)
		}
		seedState, _ := w.ShardState(1)

		badBatches := []struct {
			name    string
			recs    []wal.Record
			wantErr error
		}{
			{
				name: "invalid_record_type_in_middle",
				recs: []wal.Record{
					{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 3, Payload: []byte("ok")},
					{Type: 0, ShardID: 1, Term: 3, LSN: 4, Payload: []byte("bad")},
				},
				wantErr: wal.ErrInvalidRecord,
			},
			{
				name: "non_monotonic_lsn_on_second_record",
				recs: []wal.Record{
					{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 3, Payload: []byte("ok")},
					{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 3, Payload: []byte("dup")},
				},
				wantErr: wal.ErrNonMonotonicLSN,
			},
			{
				name: "stale_term_on_second_record",
				recs: []wal.Record{
					{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 3, Payload: []byte("ok")},
					{Type: wal.RecKVOp, ShardID: 1, Term: 2, LSN: 4, Payload: []byte("stale")},
				},
				wantErr: wal.ErrStaleTerm,
			},
			{
				name: "prefix_hash_mismatch_on_second_record",
				recs: []wal.Record{
					{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 3, Payload: []byte("ok")},
					{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 4, PrefixHash: 0xDEAD, Payload: []byte("bad-hash")},
				},
				wantErr: wal.ErrPrefixHashMismatch,
			},
		}

		for _, tc := range badBatches {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := w.AppendBatchStaged(tc.recs, true); !errors.Is(err, tc.wantErr) {
					t.Fatalf("AppendBatchStaged err = %v, want %v", err, tc.wantErr)
				}
				if w.ShardStagedLSN(1) != 2 || w.ShardDurableLSN(1) != 2 {
					t.Fatalf("partial staging leaked: staged=%d durable=%d, want 2", w.ShardStagedLSN(1), w.ShardDurableLSN(1))
				}
				if st := w.Stats(); st.PendingRecords != 0 {
					t.Fatalf("PendingRecords = %d, want 0", st.PendingRecords)
				}
				if st, _ := w.ShardState(1); st != seedState {
					t.Fatalf("ShardState mutated: got %+v, want %+v", st, seedState)
				}
			})
		}

		// Subsequent valid batch must succeed cleanly from LSN 3.
		saOK, err := w.AppendBatchStaged([]wal.Record{
			{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 3, Payload: []byte("c")},
			{Type: wal.RecKVOp, ShardID: 1, Term: 3, LSN: 4, Payload: []byte("d")},
		}, true)
		if err != nil {
			t.Fatalf("valid AppendBatchStaged after errors: %v", err)
		}
		if err := w.WaitDurable(saOK); err != nil {
			t.Fatalf("WaitDurable: %v", err)
		}
		if w.ShardDurableLSN(1) != 4 {
			t.Fatalf("ShardDurableLSN(1) = %d, want 4", w.ShardDurableLSN(1))
		}
	})

	t.Run("concurrent_group_commit_race", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8913))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		const (
			numShards = 6
			batches   = 15
			batchLen  = 4
		)
		errCh := make(chan error, numShards)
		var wg sync.WaitGroup
		for s := 1; s <= numShards; s++ {
			wg.Add(1)
			go func(shardID uint32) {
				defer wg.Done()
				for b := 0; b < batches; b++ {
					recs := make([]wal.Record, batchLen)
					for k := 0; k < batchLen; k++ {
						recs[k] = wal.Record{
							Type:    wal.RecKVOp,
							ShardID: shardID,
							Term:    1,
							Payload: []byte(fmt.Sprintf("s%d-b%d-k%d", shardID, b, k)),
						}
					}
					sa, err := w.AppendBatchStaged(recs, b%2 == 0)
					if err != nil {
						errCh <- fmt.Errorf("shard %d batch %d stage: %w", shardID, b, err)
						return
					}
					if err := w.WaitDurable(sa); err != nil {
						errCh <- fmt.Errorf("shard %d batch %d wait: %w", shardID, b, err)
						return
					}
				}
			}(uint32(s))
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Closed WAL rejects AppendBatchStaged.
		if _, err := w.AppendBatchStaged([]wal.Record{
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("closed")},
			{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("closed2")},
		}, true); !errors.Is(err, wal.ErrWALClosed) {
			t.Fatalf("AppendBatchStaged on closed WAL = %v, want ErrWALClosed", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		const wantPerShard = batches * batchLen
		for s := uint32(1); s <= numShards; s++ {
			if got := w2.ShardDurableLSN(s); got != wantPerShard {
				t.Fatalf("shard %d DurableLSN = %d, want %d", s, got, wantPerShard)
			}
			var count int
			if err := w2.ReplayShard(s, 1, func(r wal.Record) error {
				count++
				if r.LSN != uint64(count) {
					return fmt.Errorf("shard %d LSN=%d, want %d", s, r.LSN, count)
				}
				return nil
			}); err != nil {
				t.Fatalf("ReplayShard(%d): %v", s, err)
			}
			if count != wantPerShard {
				t.Fatalf("shard %d replayed %d records, want %d", s, count, wantPerShard)
			}
		}
	})
}

func TestWALConcurrentLargeAndSmallAppendStaged(t *testing.T) {
	rng := sim.NewRand(9201)
	fs := sim.NewSimFS(rng)
	clk := sim.NewSimClock(time.Time{})

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithWALDelay(0),
		wal.WithSegmentBytes(64<<20),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	const (
		largeSize  = 8 << 20
		smallSize  = 512
		largeCount = 3
		smallCount = 48
	)

	largePayloads := make([][]byte, largeCount)
	for i := range largePayloads {
		buf := make([]byte, largeSize)
		binary.LittleEndian.PutUint64(buf[0:8], uint64(i+1))
		binary.LittleEndian.PutUint64(buf[len(buf)-8:], uint64(0xCAFE0000+i))
		largePayloads[i] = buf
	}
	smallPayloads := make([][]byte, smallCount)
	for i := range smallPayloads {
		buf := make([]byte, smallSize)
		binary.LittleEndian.PutUint64(buf[0:8], uint64(0xBEEF0000+i))
		smallPayloads[i] = buf
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		var prevHash uint64
		for i, p := range largePayloads {
			cp := bytes.Clone(p)
			sa, err := w.AppendStaged(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: cp,
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("large %d AppendStaged: %w", i, err)
				return
			}
			cp[0] ^= 0xFF
			prevHash = wal.NextPrefixHash(prevHash, 1, sa.LSN, wal.RecSaveStep, p)
			if sa.PrefixHash != prevHash {
				errCh <- fmt.Errorf("large %d PrefixHash=0x%x want 0x%x", i, sa.PrefixHash, prevHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("large %d WaitDurable: %w", i, err)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		var prevHash uint64
		for i, p := range smallPayloads {
			cp := bytes.Clone(p)
			sa, err := w.AppendStaged(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: cp,
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("small %d AppendStaged: %w", i, err)
				return
			}
			cp[0] ^= 0xFF
			prevHash = wal.NextPrefixHash(prevHash, 1, sa.LSN, wal.RecSaveStep, p)
			if sa.PrefixHash != prevHash {
				errCh <- fmt.Errorf("small %d PrefixHash=0x%x want 0x%x", i, sa.PrefixHash, prevHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("small %d WaitDurable: %w", i, err)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<20),
	)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	checkShard := func(shardID uint32, want [][]byte) {
		t.Helper()
		var got []wal.Record
		if err := w2.ReplayShard(shardID, 1, func(r wal.Record) error {
			got = append(got, r)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(%d): %v", shardID, err)
		}
		if len(got) != len(want) {
			t.Fatalf("shard %d got %d records, want %d", shardID, len(got), len(want))
		}
		var prev uint64
		for i, r := range got {
			if !bytes.Equal(r.Payload, want[i]) {
				t.Fatalf("shard %d rec %d payload mismatch", shardID, i)
			}
			prev = wal.NextPrefixHash(prev, r.Term, r.LSN, r.Type, r.Payload)
			if r.PrefixHash != prev {
				t.Fatalf("shard %d rec %d PrefixHash=0x%x want 0x%x", shardID, i, r.PrefixHash, prev)
			}
		}
	}

	checkShard(1, largePayloads)
	checkShard(2, smallPayloads)
}

func TestShardMinRetainedLSN(t *testing.T) {
	for _, perShard := range []bool{false, true} {
		name := "global"
		if perShard {
			name = "per_shard"
		}
		t.Run(name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(9101))
			clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
			openWAL := func() *wal.WAL {
				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(perShard))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				return w
			}

			w := openWAL()

			// Empty WAL returns 0.
			if got := w.ShardMinRetainedLSN(1); got != 0 {
				t.Fatalf("empty WAL ShardMinRetainedLSN(1) = %d, want 0", got)
			}

			// Active segment only.
			s1LSN1, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")})
			if err != nil {
				t.Fatalf("append s1-1: %v", err)
			}
			s2LSN1, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2-1")})
			if err != nil {
				t.Fatalf("append s2-1: %v", err)
			}
			s1LSN2, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-2")})
			if err != nil {
				t.Fatalf("append s1-2: %v", err)
			}

			if got := w.ShardMinRetainedLSN(1); got != s1LSN1 {
				t.Fatalf("active-only ShardMinRetainedLSN(1) = %d, want %d", got, s1LSN1)
			}
			if got := w.ShardMinRetainedLSN(2); got != s2LSN1 {
				t.Fatalf("active-only ShardMinRetainedLSN(2) = %d, want %d", got, s2LSN1)
			}
			if got := w.ShardMinRetainedLSN(99); got != 0 {
				t.Fatalf("active-only ShardMinRetainedLSN(99) = %d, want 0", got)
			}

			// Seal first segment and append only shard 1 to the new active segment.
			if err := w.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}
			s1LSN3, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-3")})
			if err != nil {
				t.Fatalf("append s1-3: %v", err)
			}

			// Sealed + active segments: still reports oldest retained LSN.
			if got := w.ShardMinRetainedLSN(1); got != s1LSN1 {
				t.Fatalf("sealed+active ShardMinRetainedLSN(1) = %d, want %d", got, s1LSN1)
			}
			if got := w.ShardMinRetainedLSN(2); got != s2LSN1 {
				t.Fatalf("sealed+active ShardMinRetainedLSN(2) = %d, want %d", got, s2LSN1)
			}

			// Persists identically across Close + Open.
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			// Closed WAL returns 0.
			if got := w.ShardMinRetainedLSN(1); got != 0 {
				t.Fatalf("closed WAL ShardMinRetainedLSN(1) = %d, want 0", got)
			}

			w = openWAL()
			if got := w.ShardMinRetainedLSN(1); got != s1LSN1 {
				t.Fatalf("reopened ShardMinRetainedLSN(1) = %d, want %d", got, s1LSN1)
			}
			if got := w.ShardMinRetainedLSN(2); got != s2LSN1 {
				t.Fatalf("reopened ShardMinRetainedLSN(2) = %d, want %d", got, s2LSN1)
			}

			// Reclaim first sealed segment (contains s1LSN1..s1LSN2 and s2LSN1).
			reclaimed, err := w.Reclaim(func(sid uint32) uint64 {
				switch sid {
				case 1:
					return s1LSN2 + 1
				case 2:
					return s2LSN1 + 1
				default:
					return 0
				}
			}, 0)
			if err != nil || reclaimed != 1 {
				t.Fatalf("Reclaim first segment = (%d, %v), want (1, nil)", reclaimed, err)
			}
			if got := w.ShardMinRetainedLSN(1); got != s1LSN3 {
				t.Fatalf("post-reclaim ShardMinRetainedLSN(1) = %d, want %d", got, s1LSN3)
			}
			if got := w.ShardMinRetainedLSN(2); got != 0 {
				t.Fatalf("post-reclaim ShardMinRetainedLSN(2) = %d, want 0", got)
			}

			// Seal and reclaim remaining segment for shard 1.
			if err := w.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment 2: %v", err)
			}
			reclaimed, err = w.Reclaim(func(uint32) uint64 { return s1LSN3 + 1 }, 0)
			if err != nil || reclaimed != 1 {
				t.Fatalf("Reclaim second segment = (%d, %v), want (1, nil)", reclaimed, err)
			}
			if got := w.ShardMinRetainedLSN(1); got != 0 {
				t.Fatalf("all-reclaimed ShardMinRetainedLSN(1) = %d, want 0", got)
			}

			if perShard {
				// ShardReset to LSN 0 followed by record at LSN 1 in the same
				// segment must never return 0 once a positive-LSN record exists.
				if err := w.AppendShardReset(1, 0, 0, 0); err != nil {
					t.Fatalf("AppendShardReset(0): %v", err)
				}
				if got := w.ShardMinRetainedLSN(1); got != 0 {
					t.Fatalf("after reset(0) only, ShardMinRetainedLSN(1) = %d, want 0", got)
				}
				lsnAfterReset, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("after-reset-0")})
				if err != nil {
					t.Fatalf("append after reset(0): %v", err)
				}
				if got := w.ShardMinRetainedLSN(1); got == 0 || got > lsnAfterReset {
					t.Fatalf("after reset(0)+append(%d), ShardMinRetainedLSN(1) = %d, want in [1, %d]", lsnAfterReset, got, lsnAfterReset)
				}

				// Seal, reopen, and verify same conservative bound after reset(0).
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment after reset(0): %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close after reset(0): %v", err)
				}
				w = openWAL()
				if got := w.ShardMinRetainedLSN(1); got == 0 || got > lsnAfterReset {
					t.Fatalf("reopened after reset(0)+append(%d), ShardMinRetainedLSN(1) = %d, want in [1, %d]", lsnAfterReset, got, lsnAfterReset)
				}

				// Reset to a higher LSN in a new segment skips pre-reset segments.
				if err := w.AppendShardReset(1, 2, 500, 0x1234); err != nil {
					t.Fatalf("AppendShardReset(500): %v", err)
				}
				lsn501, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 2, Payload: []byte("after-reset-500")})
				if err != nil {
					t.Fatalf("append after reset(500): %v", err)
				}
				minAfterReset := w.ShardMinRetainedLSN(1)
				if minAfterReset < 500 || minAfterReset > lsn501 {
					t.Fatalf("after reset(500)+append(%d), ShardMinRetainedLSN(1) = %d, want in [500, %d]", lsn501, minAfterReset, lsn501)
				}
				// Verify conservative invariant against ReplayShard.
				if err := w.ReplayShard(1, 0, func(r wal.Record) error {
					if r.LSN < minAfterReset {
						t.Fatalf("ReplayShard delivered LSN %d < ShardMinRetainedLSN %d", r.LSN, minAfterReset)
					}
					return nil
				}); err != nil {
					t.Fatalf("ReplayShard: %v", err)
				}
			}

			if err := w.Close(); err != nil {
				t.Fatalf("final Close: %v", err)
			}
		})
	}
}

func TestWALRecordAndPersistCommittedLSNCappedAtDurableNotStaged(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9101))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(50*time.Millisecond))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Stage LSN 1 without syncing (S=1, D=0).
	sa, err := w.AppendStaged(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 7,
		Term:    1,
		Payload: []byte("buffered"),
	}, false)
	if err != nil {
		t.Fatalf("AppendStaged: %v", err)
	}
	if sa.LSN != 1 {
		t.Fatalf("staged LSN = %d, want 1", sa.LSN)
	}
	if got := w.ShardDurableLSN(7); got != 0 {
		t.Fatalf("precondition ShardDurableLSN(7) = %d, want 0", got)
	}
	if got := w.ShardStagedLSN(7); got != 1 {
		t.Fatalf("precondition ShardStagedLSN(7) = %d, want 1", got)
	}

	// Recording or persisting commit above D=0 must cap at durable (0), never staged (1).
	w.RecordCommittedLSN(7, 1)
	if got := w.CommittedLSN(7); got != 0 {
		t.Fatalf("CommittedLSN(7) while D=0 = %d, want 0 (must cap at durable, not staged)", got)
	}
	if err := w.PersistCommittedAll(); err != nil {
		t.Fatalf("PersistCommittedAll while D=0: %v", err)
	}
	if got := w.PersistedCommittedLSN(7); got != 0 {
		t.Fatalf("PersistedCommittedLSN(7) after PersistCommittedAll while D=0 = %d, want 0", got)
	}
	if err := w.PersistCommittedLSN(7, 1); err != nil {
		t.Fatalf("PersistCommittedLSN(7, 1) while D=0: %v", err)
	}
	if got := w.PersistedCommittedLSN(7); got != 0 {
		t.Fatalf("PersistedCommittedLSN(7) after PersistCommittedLSN while D=0 = %d, want 0", got)
	}

	// Once flushed (D=1), RecordCommittedLSN and PersistCommittedAll must persist 1.
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := w.ShardDurableLSN(7); got != 1 {
		t.Fatalf("ShardDurableLSN(7) after Flush = %d, want 1", got)
	}
	w.RecordCommittedLSN(7, 1)
	if err := w.PersistCommittedAll(); err != nil {
		t.Fatalf("PersistCommittedAll after Flush: %v", err)
	}
	if got := w.PersistedCommittedLSN(7); got != 1 {
		t.Fatalf("PersistedCommittedLSN(7) after Flush = %d, want 1", got)
	}
}

func TestWALForgetShardPreservesDiskPAndRAcrossRestartAndReclaim(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9102))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for _, sid := range []uint32{1, 2} {
		for i := 1; i <= 4; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: sid,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s%d-%d", sid, i)),
			}); err != nil {
				t.Fatalf("append s%d-%d: %v", sid, i, err)
			}
		}
	}
	if err := w.SetCheckpoint(2, 3); err != nil {
		t.Fatalf("SetCheckpoint(2, 3): %v", err)
	}
	if err := w.PersistCommittedLSN(2, 4); err != nil {
		t.Fatalf("PersistCommittedLSN(2, 4): %v", err)
	}
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("s1-seg2"),
	}); err != nil {
		t.Fatalf("append s1 seg2: %v", err)
	}

	// ForgetShard must preserve on-disk R (Checkpoint) and P (PersistedCommittedLSN).
	if err := w.ForgetShard(2); err != nil {
		t.Fatalf("ForgetShard(2): %v", err)
	}
	if !w.IsShardForgotten(2) {
		t.Fatalf("IsShardForgotten(2) = false, want true")
	}
	if got := w.Checkpoint(2); got != 3 {
		t.Fatalf("Checkpoint(2) after ForgetShard = %d, want 3", got)
	}
	if got := w.PersistedCommittedLSN(2); got != 4 {
		t.Fatalf("PersistedCommittedLSN(2) after ForgetShard = %d, want 4", got)
	}
	// Truncate below preserved P=4 must still be rejected.
	if err := w.AppendShardTruncate(2, 1, 2, 0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("AppendShardTruncate(2, 2) after ForgetShard = %v, want ErrTruncateBelowCommitted", err)
	}

	// Crash and reopen: R=3 and P=4 must survive on disk while shard 2 remains forgotten.
	fs.Crash(sim.PowerLossDropAll)
	_ = w.Close()

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen 1: %v", err)
	}
	if !w2.IsShardForgotten(2) {
		t.Fatalf("reopen 1: IsShardForgotten(2) = false, want true")
	}
	if got := w2.Checkpoint(2); got != 3 {
		t.Fatalf("reopen 1: Checkpoint(2) = %d, want 3", got)
	}
	if got := w2.PersistedCommittedLSN(2); got != 4 {
		t.Fatalf("reopen 1: PersistedCommittedLSN(2) = %d, want 4", got)
	}

	// Reclaim must still reclaim segment 1 because shard 2 is forgotten.
	n, err := w2.Reclaim(func(sid uint32) uint64 {
		if sid == 1 {
			return 5
		}
		return 0
	}, 0)
	if err != nil || n != 1 {
		t.Fatalf("Reclaim after ForgetShard = (%d, %v), want (1, nil)", n, err)
	}

	// Crash and reopen AFTER segment 1 was deleted: R=3 and P=4 must STILL be preserved!
	fs.Crash(sim.PowerLossDropAll)
	_ = w2.Close()

	w3, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen 2: %v", err)
	}
	defer func() { _ = w3.Close() }()
	if !w3.IsShardForgotten(2) {
		t.Fatalf("reopen 2: IsShardForgotten(2) = false, want true")
	}
	if got := w3.Checkpoint(2); got != 3 {
		t.Fatalf("reopen 2: Checkpoint(2) = %d, want 3", got)
	}
	if got := w3.PersistedCommittedLSN(2); got != 4 {
		t.Fatalf("reopen 2: PersistedCommittedLSN(2) = %d, want 4", got)
	}
	if err := w3.AppendShardTruncate(2, 1, 2, 0); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("reopen 2: AppendShardTruncate(2, 2) = %v, want ErrTruncateBelowCommitted", err)
	}

	// AppendShardReset resets shard 2 cleanly (un-forgetting and clearing R/P to 0).
	if err := w3.AppendShardReset(2, 2, 0, 0); err != nil {
		t.Fatalf("AppendShardReset(2, 0): %v", err)
	}
	if w3.IsShardForgotten(2) {
		t.Fatalf("IsShardForgotten(2) after AppendShardReset = true, want false")
	}
	if got := w3.Checkpoint(2); got != 0 {
		t.Fatalf("Checkpoint(2) after AppendShardReset(0) = %d, want 0", got)
	}
	if got := w3.PersistedCommittedLSN(2); got != 0 {
		t.Fatalf("PersistedCommittedLSN(2) after AppendShardReset(0) = %d, want 0", got)
	}
}
