package wal_test

import (
	"bytes"
	"math/rand"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestWALLZ4LargeBatchFastPathAndCap(t *testing.T) {
	t.Run("incompressible large batch >256KiB skips LZ4 and recovers cleanly", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7101))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Deterministic high-entropy payload (512 KiB: > 256 KiB sample threshold, <= 1 MiB cap).
		rng := rand.New(rand.NewSource(42))
		payload := make([]byte, 512<<10)
		_, _ = rng.Read(payload)

		lsn, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: payload})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}

		st := w.Stats()
		if st.LZ4Batches != 0 || st.RawBatches != 1 {
			t.Fatalf("incompressible 512 KiB batch stats: LZ4Batches=%d RawBatches=%d, want 0/1", st.LZ4Batches, st.RawBatches)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen and verify exact byte-for-byte recovery.
		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		var got []byte
		if err := w2.Replay(0, func(r wal.Record) error {
			if r.LSN == lsn {
				got = append([]byte(nil), r.Payload...)
			}
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("recovered payload mismatch: got len %d, want %d", len(got), len(payload))
		}
	})

	t.Run("compressible 512KiB batch compresses while >1MiB default cap writes raw", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7102))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		compressible512K := bytes.Repeat([]byte(`{"event":"step.completed","status":"ok","data":"aaaaaaaaaa"}`), (512<<10)/60)
		lsn1, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: compressible512K})
		if err != nil {
			t.Fatalf("Append 512K: %v", err)
		}
		st := w.Stats()
		if st.LZ4Batches != 1 || st.RawBatches != 0 {
			t.Fatalf("compressible 512 KiB batch stats: LZ4Batches=%d RawBatches=%d, want 1/0", st.LZ4Batches, st.RawBatches)
		}

		// > 1 MiB default cap must bypass LZ4 even for compressible data.
		compressible1500K := bytes.Repeat([]byte(`{"k":"vvvvvvvvvvvvvvvvvvvvvv"}`), (1536<<10)/30)
		lsn2, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: compressible1500K})
		if err != nil {
			t.Fatalf("Append 1.5M: %v", err)
		}
		st = w.Stats()
		if st.LZ4Batches != 1 || st.RawBatches != 1 {
			t.Fatalf("after 1.5 MiB batch stats: LZ4Batches=%d RawBatches=%d, want 1/1", st.LZ4Batches, st.RawBatches)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		recovered := map[uint64][]byte{}
		if err := w2.Replay(0, func(r wal.Record) error {
			recovered[r.LSN] = append([]byte(nil), r.Payload...)
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if !bytes.Equal(recovered[lsn1], compressible512K) {
			t.Fatalf("lsn1 mismatch")
		}
		if !bytes.Equal(recovered[lsn2], compressible1500K) {
			t.Fatalf("lsn2 mismatch")
		}
	})

	t.Run("WithLZ4MaxBatchBytes overrides default cap", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7103))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true), wal.WithLZ4MaxBatchBytes(2<<20))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		compressible1500K := bytes.Repeat([]byte(`{"k":"vvvvvvvvvvvvvvvvvvvvvv"}`), (1536<<10)/30)
		if _, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: compressible1500K}); err != nil {
			t.Fatalf("Append 1.5M: %v", err)
		}
		st := w.Stats()
		if st.LZ4Batches != 1 || st.RawBatches != 0 {
			t.Fatalf("WithLZ4MaxBatchBytes(2MiB) stats: LZ4Batches=%d RawBatches=%d, want 1/0", st.LZ4Batches, st.RawBatches)
		}
	})
}
