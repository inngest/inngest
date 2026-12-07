package wal

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// writeRawSegment writes raw bytes as segName in fs and syncs both the file
// and parent directory.
func writeRawSegment(t *testing.T, fs *sim.SimFS, segName string, data []byte) {
	t.Helper()
	f, err := fs.Open(segName)
	if err != nil {
		t.Fatalf("Open %s: %v", segName, err)
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		t.Fatalf("Truncate %s: %v", segName, err)
	}
	if _, err := f.Pwrite(data, 0); err != nil {
		_ = f.Close()
		t.Fatalf("Pwrite %s: %v", segName, err)
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		t.Fatalf("Fdatasync %s: %v", segName, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close %s: %v", segName, err)
	}
	if err := fs.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}
}

// buildCustomBatchFrame encodes recs directly with explicit header version,
// flags, and a valid SegmentID-salted CRC32C so tests can exercise semantic
// corruption and format-compatibility edge cases without breaking transport CRC.
func buildCustomBatchFrame(segID uint64, version uint8, flags uint8, firstLSN, lastLSN uint64, recs []Record, commits []checkpointEntry) []byte {
	var raw []byte
	for i := range recs {
		raw = appendEncodedRecord(raw, &recs[i])
	}
	if len(commits) > 0 {
		var cntBuf [4]byte
		binary.LittleEndian.PutUint32(cntBuf[:], uint32(len(commits)))
		raw = append(raw, cntBuf[:]...)
		var entryBuf [checkpointEntrySize]byte
		for _, c := range commits {
			binary.LittleEndian.PutUint32(entryBuf[0:4], c.ShardID)
			binary.LittleEndian.PutUint64(entryBuf[4:12], c.LSN)
			raw = append(raw, entryBuf[:]...)
		}
	}
	frame := make([]byte, BatchHeaderSize+len(raw))
	copy(frame[0:4], batchMagic[:])
	frame[4] = version
	frame[5] = flags
	binary.LittleEndian.PutUint32(frame[8:12], uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[12:16], uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[16:20], uint32(len(recs)))
	binary.LittleEndian.PutUint64(frame[20:28], firstLSN)
	binary.LittleEndian.PutUint64(frame[28:36], lastLSN)
	copy(frame[BatchHeaderSize:], raw)

	crc := computeBatchCRC32C(segID, frame[4:36], frame[BatchHeaderSize:])
	binary.LittleEndian.PutUint32(frame[36:40], crc)
	return frame
}

func findBatchOffsetsInSegment(t *testing.T, segBytes []byte, want int) []int64 {
	t.Helper()
	var offs []int64
	pos := int64(SegmentHeaderSize) + headerStateLen(segBytes[:SegmentHeaderSize])
	for pos < int64(len(segBytes)) {
		if len(segBytes[pos:]) < BatchHeaderSize || string(segBytes[pos:pos+4]) != "IBAT" {
			t.Fatalf("expected IBAT at offset %d", pos)
		}
		compLen := int64(binary.LittleEndian.Uint32(segBytes[pos+8 : pos+12]))
		offs = append(offs, pos)
		pos += BatchHeaderSize + compLen
	}
	if len(offs) != want {
		t.Fatalf("found %d batches, want %d (offs=%v)", len(offs), want, offs)
	}
	return offs
}

// TestOpenFailsClosedOnCRCValidSemanticCorruption verifies that unsealed
// segment recovery NEVER truncates a batch frame that passes its
// SegmentID-salted CRC32C when semantic or format validation fails (PrefixHash
// mismatch, non-monotonic per-shard or global LSN, unknown flags, or
// unsupported batch version).
func TestOpenFailsClosedOnCRCValidSemanticCorruption(t *testing.T) {
	const segName = "wal-00000001.seg"

	t.Run("sole_batch_bad_prefix_hash", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8101))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("only-batch")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		st, ok := w.ShardState(1)
		if !ok {
			t.Fatalf("missing shard 1 state")
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)

		badRec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: ^st.PrefixHash,
			Payload:    []byte("only-batch"),
		}
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPrefixHashV2, 1, 1, []Record{badRec}, nil)
		corruptSeg := append(hdrBytes, badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid corrupt PrefixHash on sole batch: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open mutated/truncated segment on CRC-valid PrefixHash mismatch: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("sole_batch_bad_prefix_hash_unflagged", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8102))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("only-batch")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		st, _ := w.ShardState(1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)
		rec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: ^st.PrefixHash, // matches neither v1 nor v2
			Payload:    []byte("only-batch"),
		}
		badFrame := buildCustomBatchFrame(1, batchVersion, 0, 1, 1, []Record{rec}, nil)
		corruptSeg := append(hdrBytes, badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with unflagged corrupt PrefixHash: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open mutated/truncated segment: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("sole_batch_v1_hash_with_v2_flag", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8111))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("only-batch")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)
		rec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: LegacyNextPrefixHash(0, 1, 1, RecSaveStep, []byte("only-batch")),
			Payload:    []byte("only-batch"),
		}
		// batchFlagPrefixHashV2 is set, so v1 hashes MUST be rejected.
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPrefixHashV2, 1, 1, []Record{rec}, nil)
		corruptSeg := append(hdrBytes, badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with v1 hash and batchFlagPrefixHashV2 set: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open mutated/truncated segment: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("mixed_v1_v2_prefix_hash_single_batch", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			firstV2  bool
			secondV2 bool
		}{
			{name: "v2_then_v1", firstV2: true, secondV2: false},
			{name: "v1_then_v2", firstV2: false, secondV2: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(8112))
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

				w, err := Open(fs, WithClock(clk), WithLZ4(false))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("init")}); err != nil {
					t.Fatalf("Append: %v", err)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				origSeg := fs.DurableSnapshot()[segName]
				hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)

				p1 := []byte("mixed-rec-1")
				p2 := []byte("mixed-rec-2")
				var h1, h2 uint64
				if tc.firstV2 {
					h1 = NextPrefixHash(0, 1, 1, RecSaveStep, p1)
				} else {
					h1 = LegacyNextPrefixHash(0, 1, 1, RecSaveStep, p1)
				}
				if tc.secondV2 {
					h2 = NextPrefixHash(h1, 1, 2, RecSaveStep, p2)
				} else {
					h2 = LegacyNextPrefixHash(h1, 1, 2, RecSaveStep, p2)
				}
				mixedRecs := []Record{
					{Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1},
					{Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2},
				}
				badFrame := buildCustomBatchFrame(1, batchVersion, 0, 1, 2, mixedRecs, nil)
				corruptSeg := append(hdrBytes, badFrame...)
				writeRawSegment(t, fs, segName, corruptSeg)

				if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
					t.Fatalf("Open with mixed v1/v2 batch (%s): got %v, want ErrCorruptBatch", tc.name, err)
				}
				if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
					t.Fatalf("Open mutated/truncated segment on mixed batch (%s): len=%d, want %d", tc.name, len(after), len(corruptSeg))
				}
			})
		}
	})

	t.Run("sole_batch_corrupt_per_shard_lsn_intra_batch", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8103))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("init")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)

		h1 := NextPrefixHash(0, 1, 2, RecSaveStep, []byte("r1"))
		h2 := NextPrefixHash(h1, 1, 1, RecSaveStep, []byte("r2"))
		badRecs := []Record{
			{Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 2, PrefixHash: h1, Payload: []byte("r1")},
			{Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 1, PrefixHash: h2, Payload: []byte("r2")},
		}
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPerShardLSN|batchFlagPrefixHashV2, 1, 2, badRecs, nil)
		corruptSeg := append(hdrBytes, badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid intra-batch non-monotonic per-shard LSN: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment on intra-batch per-shard LSN corruption: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("last_batch_corrupt_per_shard_lsn_inter_batch", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8104))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-1")}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		st1, _ := w.ShardState(1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Append a second CRC-valid batch whose per-shard LSN repeats LSN 1
		// (passes decodeBatchPayloadWithCommits, fails verifyBatchPerShardLSNs).
		dupRec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: NextPrefixHash(st1.PrefixHash, 1, 1, RecSaveStep, []byte("dup-lsn")),
			Payload:    []byte("dup-lsn"),
		}
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPerShardLSN|batchFlagPrefixHashV2, 1, 1, []Record{dupRec}, nil)
		corruptSeg := append(append([]byte(nil), fs.DurableSnapshot()[segName]...), badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid duplicate per-shard LSN on last batch: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment on inter-batch per-shard LSN corruption: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("last_batch_corrupt_global_lsn", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8105))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-1")}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		st1, _ := w.ShardState(1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		dupRec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: NextPrefixHash(st1.PrefixHash, 1, 1, RecSaveStep, []byte("dup-global-lsn")),
			Payload:    []byte("dup-global-lsn"),
		}
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPrefixHashV2, 1, 1, []Record{dupRec}, nil)
		corruptSeg := append(append([]byte(nil), fs.DurableSnapshot()[segName]...), badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid non-monotonic global LSN on last batch: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment on global LSN corruption: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("two_batches_batch1_bad_prefix_hash", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8106))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-1")}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		st1, _ := w.ShardState(1)
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-2")}); err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		offs := findBatchOffsetsInSegment(t, origSeg, 2)
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)
		batch2Bytes := append([]byte(nil), origSeg[offs[1]:]...)

		badRec1 := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: ^st1.PrefixHash,
			Payload:    []byte("batch-1"),
		}
		badBatch1 := buildCustomBatchFrame(1, batchVersion, batchFlagPrefixHashV2, 1, 1, []Record{badRec1}, nil)
		corruptSeg := append(append(hdrBytes, badBatch1...), batch2Bytes...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid bad PrefixHash on batch 1 of 2: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment on batch 1 PrefixHash corruption: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("two_batches_batch2_bad_prefix_hash", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8107))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-1")}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-2")}); err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		st2, _ := w.ShardState(1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		offs := findBatchOffsetsInSegment(t, origSeg, 2)
		prefixBytes := append([]byte(nil), origSeg[:offs[1]]...)

		badRec2 := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        2,
			PrefixHash: ^st2.PrefixHash,
			Payload:    []byte("batch-2"),
		}
		badBatch2 := buildCustomBatchFrame(1, batchVersion, batchFlagPrefixHashV2, 2, 2, []Record{badRec2}, nil)
		corruptSeg := append(prefixBytes, badBatch2...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid bad PrefixHash on batch 2 of 2: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment on batch 2 PrefixHash corruption: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("sole_batch_unknown_flag_valid_crc", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8108))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("future-flag")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		st, _ := w.ShardState(1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)
		rec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: st.PrefixHash,
			Payload:    []byte("future-flag"),
		}
		futureFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPrefixHashV2|(1<<7), 1, 1, []Record{rec}, nil)
		corruptSeg := append(hdrBytes, futureFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid unknown batch flag: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment with unknown batch flag: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("sole_batch_unsupported_version_valid_crc", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8109))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("future-ver")}); err != nil {
			t.Fatalf("Append: %v", err)
		}
		st, _ := w.ShardState(1)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		hdrBytes := append([]byte(nil), origSeg[:SegmentHeaderSize]...)
		rec := Record{
			Type:       RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        1,
			PrefixHash: st.PrefixHash,
			Payload:    []byte("future-ver"),
		}
		futureFrame := buildCustomBatchFrame(1, batchVersion+1, batchFlagPrefixHashV2, 1, 1, []Record{rec}, nil)
		corruptSeg := append(hdrBytes, futureFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid unsupported batch version: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open truncated segment with unsupported batch version: len=%d, want %d", len(after), len(corruptSeg))
		}
	})

	t.Run("control_torn_last_batch_crc_mismatch_still_truncates", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8110))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-1")}); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch-2")}); err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		origSeg := fs.DurableSnapshot()[segName]
		offs := findBatchOffsetsInSegment(t, origSeg, 2)
		// Flip a flag bit WITHOUT updating CRC32C: genuine torn tail write.
		fs.InjectBitRot(segName, offs[1]+5, 0x80)

		w2, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open with torn last batch (CRC mismatch): got %v, want nil", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.DurableLSN(); got != 1 {
			t.Fatalf("DurableLSN after torn tail truncation = %d, want 1", got)
		}
	})
}

// TestPrefixHashKnownAnswerVectors pins hardcoded golden outputs for both the
// current v2 NextPrefixHash and the v1 LegacyNextPrefixHash formulas so any
// accidental change to either hash input fails CI immediately.
func TestPrefixHashKnownAnswerVectors(t *testing.T) {
	largePayload := make([]byte, 5000)
	for i := range largePayload {
		largePayload[i] = byte((i*31 + 17) & 0xff)
	}
	tbPayload := EncodeTermBarrier(TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 7})

	const (
		v2EmptyWant = uint64(0x80b3910fd7e5fa20)
		v2P1Want    = uint64(0x33a204a1821d4944)
		v2P2Want    = uint64(0x52e7822d85fc5b6f)
		v2LargeWant = uint64(0xa7d9098c6a564888)
		v2TBWant    = uint64(0xdaf69c98587820cb)

		v1EmptyWant = uint64(0x6a958f1d5c5a1243)
		v1P1Want    = uint64(0x962b429cbcfa46f4)
		v1P2Want    = uint64(0xc0768d04131eccd2)
		v1LargeWant = uint64(0x8d36b21cbf47c961)
		v1TBWant    = uint64(0x0d06ec493315b6da)
	)

	v2Cases := []struct {
		name    string
		prev    uint64
		term    uint64
		lsn     uint64
		recType RecordType
		payload []byte
		want    uint64
	}{
		{name: "v2_nil_payload", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: nil, want: v2EmptyWant},
		{name: "v2_empty_payload", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: []byte{}, want: v2EmptyWant},
		{name: "v2_small_payload_1", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: []byte("step-payload-1"), want: v2P1Want},
		{name: "v2_chained_payload_2", prev: v2P1Want, term: 1, lsn: 2, recType: RecSaveStep, payload: []byte("step-payload-2"), want: v2P2Want},
		{name: "v2_large_payload", prev: 0x1122334455667788, term: 3, lsn: 42, recType: RecSaveStep, payload: largePayload, want: v2LargeWant},
		{name: "v2_term_barrier", prev: v2P1Want, term: 2, lsn: 8, recType: RecTermBarrier, payload: tbPayload, want: v2TBWant},
	}

	for _, tc := range v2Cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NextPrefixHash(tc.prev, tc.term, tc.lsn, tc.recType, tc.payload)
			if got != tc.want {
				t.Fatalf("NextPrefixHash = 0x%016x, want 0x%016x", got, tc.want)
			}
			// Independently verify the exact v2 formula layout.
			var ref [33]byte
			binary.LittleEndian.PutUint64(ref[0:8], tc.prev)
			binary.LittleEndian.PutUint64(ref[8:16], tc.term)
			binary.LittleEndian.PutUint64(ref[16:24], tc.lsn)
			ref[24] = byte(tc.recType)
			binary.LittleEndian.PutUint64(ref[25:33], xxhash.Sum64(tc.payload))
			if refHash := xxhash.Sum64(ref[:]); got != refHash {
				t.Fatalf("NextPrefixHash = 0x%016x differs from reference 0x%016x", got, refHash)
			}
			// v2 and v1 must remain distinct for every vector.
			if v1 := LegacyNextPrefixHash(tc.prev, tc.term, tc.lsn, tc.recType, tc.payload); v1 == got {
				t.Fatalf("expected v1 and v2 hashes to differ, both got 0x%016x", got)
			}
		})
	}

	v1Cases := []struct {
		name    string
		prev    uint64
		term    uint64
		lsn     uint64
		recType RecordType
		payload []byte
		want    uint64
	}{
		{name: "v1_nil_payload", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: nil, want: v1EmptyWant},
		{name: "v1_empty_payload", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: []byte{}, want: v1EmptyWant},
		{name: "v1_small_payload_1", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: []byte("step-payload-1"), want: v1P1Want},
		{name: "v1_chained_payload_2", prev: v1P1Want, term: 1, lsn: 2, recType: RecSaveStep, payload: []byte("step-payload-2"), want: v1P2Want},
		{name: "v1_large_payload", prev: 0x1122334455667788, term: 3, lsn: 42, recType: RecSaveStep, payload: largePayload, want: v1LargeWant},
		{name: "v1_term_barrier", prev: v1P1Want, term: 2, lsn: 8, recType: RecTermBarrier, payload: tbPayload, want: v1TBWant},
	}

	for _, tc := range v1Cases {
		t.Run(tc.name, func(t *testing.T) {
			got := LegacyNextPrefixHash(tc.prev, tc.term, tc.lsn, tc.recType, tc.payload)
			if got != tc.want {
				t.Fatalf("LegacyNextPrefixHash = 0x%016x, want 0x%016x", got, tc.want)
			}
			// Independently verify the exact v1 formula layout.
			ref := make([]byte, 25+len(tc.payload))
			binary.LittleEndian.PutUint64(ref[0:8], tc.prev)
			binary.LittleEndian.PutUint64(ref[8:16], tc.term)
			binary.LittleEndian.PutUint64(ref[16:24], tc.lsn)
			ref[24] = byte(tc.recType)
			copy(ref[25:], tc.payload)
			if refHash := xxhash.Sum64(ref); got != refHash {
				t.Fatalf("LegacyNextPrefixHash = 0x%016x differs from reference 0x%016x", got, refHash)
			}
		})
	}
}

// TestGoldenLegacyV1SegmentUpgradeCompat checks in real binary fixtures
// encoded in the legacy v1 PrefixHash format (no batchFlagPrefixHashV2, no
// batchFlagHasCommits) and verifies Open preserves every durable record with
// zero data loss, exact payload recovery, and seamless v1 -> v2 hash-chain
// continuation across subsequent appends, restarts, and segment seals.
func TestGoldenLegacyV1SegmentUpgradeCompat(t *testing.T) {
	const (
		// Hardcoded golden v1 PrefixHash values for the checked-in fixtures.
		wantV1HashLSN1   = uint64(0x06d78a086fc96d48)
		wantV1HashLSN2   = uint64(0xffee715284bf9438)
		wantV1HashShard2 = uint64(0x6e42df03a5e1c7af)

		// Golden binary fixture: unsealed 1-batch legacy v1 WAL segment (flags=0x00).
		// Record 1: ShardID=1, Term=1, LSN=1, Type=RecSaveStep, Payload="legacy-v1-step-1".
		legacyV1Seg1BatchHex = "" +
			"4957414c02000000010000000000000000f15365000000000000000000000000" +
			"c8baa08a00000000080706050403020149424154010000003400000034000000" +
			"0100000001000000000000000100000000000000eb23db360200000001000000" +
			"01000000000000000100000000000000486dc96f088ad706100000006c656761" +
			"63792d76312d737465702d31"

		// Golden binary fixture: unsealed 2-batch legacy v1 WAL segment (flags=0x00).
		// Record 1: ShardID=1, Term=1, LSN=1, Type=RecSaveStep, Payload="legacy-v1-step-1".
		// Record 2: ShardID=1, Term=1, LSN=2, Type=RecSaveStep, Payload="legacy-v1-step-2".
		legacyV1Seg2BatchHex = legacyV1Seg1BatchHex +
			"4942415401000000340000003400000001000000020000000000000002000000" +
			"00000000d140f02f020000000100000001000000000000000200000000000000" +
			"3894bf845271eeff100000006c65676163792d76312d737465702d32"

		// Golden binary fixture: unsealed 2-batch per-shard legacy v1 WAL segment
		// (segmentFlags=segmentFlagPerShardLSN, batchFlags=batchFlagPerShardLSN only).
		// Batch 1: Shard 1 LSN 1 ("legacy-v1-step-1"), Shard 2 LSN 1 ("legacy-v1-shard2-step-1").
		// Batch 2: Shard 1 LSN 2 ("legacy-v1-step-2").
		legacyV1PerShardSegHex = "" +
			"4957414c02000100010000000000000000f15365000000000000000000000000" +
			"4e42712800000000181716151413121149424154010200006f0000006f000000" +
			"0200000001000000000000000100000000000000f84c9b580200000001000000" +
			"01000000000000000100000000000000486dc96f088ad706100000006c656761" +
			"63792d76312d737465702d310200000002000000010000000000000001000000" +
			"00000000afc7e1a503df426e170000006c65676163792d76312d736861726432" +
			"2d737465702d3149424154010200003400000034000000010000000200000000" +
			"000000020000000000000069c06e660200000001000000010000000000000002" +
			"000000000000003894bf845271eeff100000006c65676163792d76312d737465" +
			"702d32"
	)

	decodeHex := func(t *testing.T, s string) []byte {
		t.Helper()
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatalf("hex.DecodeString: %v", err)
		}
		return b
	}

	t.Run("one_batch_legacy_v1_upgrade", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8201))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rawSeg := decodeHex(t, legacyV1Seg1BatchHex)
		writeRawSegment(t, fs, "wal-00000001.seg", rawSeg)

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open legacy v1 1-batch segment: %v", err)
		}
		if got := w.DurableLSN(); got != 1 {
			t.Fatalf("DurableLSN = %d, want 1", got)
		}
		st, ok := w.ShardState(1)
		if !ok || st.DurableLSN != 1 || st.PrefixHash != wantV1HashLSN1 {
			t.Fatalf("ShardState(1) = (%+v, %v), want LSN=1 PrefixHash=0x%016x", st, ok, wantV1HashLSN1)
		}

		var replayed []Record
		if err := w.Replay(1, func(r Record) error {
			replayed = append(replayed, r)
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if len(replayed) != 1 || replayed[0].LSN != 1 || replayed[0].Type != RecSaveStep ||
			string(replayed[0].Payload) != "legacy-v1-step-1" || replayed[0].PrefixHash != wantV1HashLSN1 {
			t.Fatalf("unexpected replayed records: %+v", replayed)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	t.Run("two_batch_legacy_v1_upgrade_and_v2_continuation", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8202))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rawSeg := decodeHex(t, legacyV1Seg2BatchHex)
		writeRawSegment(t, fs, "wal-00000001.seg", rawSeg)

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open legacy v1 2-batch segment: %v", err)
		}
		if got := w.DurableLSN(); got != 2 {
			t.Fatalf("DurableLSN = %d, want 2", got)
		}
		st, ok := w.ShardState(1)
		if !ok || st.DurableLSN != 2 || st.PrefixHash != wantV1HashLSN2 {
			t.Fatalf("ShardState(1) = (%+v, %v), want LSN=2 PrefixHash=0x%016x", st, ok, wantV1HashLSN2)
		}

		// Append a new v2 record onto the upgraded segment and verify the hash
		// chains cleanly from the recovered v1 PrefixHash.
		lsn3, err := w.Append(Record{
			Type:    RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("post-upgrade-v2-step-3"),
		})
		if err != nil {
			t.Fatalf("Append post-upgrade record: %v", err)
		}
		if lsn3 != 3 {
			t.Fatalf("lsn3 = %d, want 3", lsn3)
		}
		wantV2HashLSN3 := NextPrefixHash(wantV1HashLSN2, 1, 3, RecSaveStep, []byte("post-upgrade-v2-step-3"))
		st3, _ := w.ShardState(1)
		if st3.PrefixHash != wantV2HashLSN3 {
			t.Fatalf("post-upgrade PrefixHash = 0x%016x, want 0x%016x", st3.PrefixHash, wantV2HashLSN3)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen the mixed v1+v2 unsealed segment and verify all 3 records survive.
		// Default Open leaves batchFlagPrefixHashV2 clear for rollback safety while
		// still writing v2 PrefixHashes on new batches.
		segAfter := fs.DurableSnapshot()["wal-00000001.seg"]
		offs := findBatchOffsetsInSegment(t, segAfter, 3)
		if segAfter[offs[0]+5]&batchFlagPrefixHashV2 != 0 || segAfter[offs[1]+5]&batchFlagPrefixHashV2 != 0 {
			t.Fatalf("legacy batches unexpectedly gained v2 flag")
		}
		if segAfter[offs[2]+5]&batchFlagPrefixHashV2 != 0 {
			t.Fatalf("default Open unexpectedly set batchFlagPrefixHashV2 on batch 3 (flags=0x%x)", segAfter[offs[2]+5])
		}

		w2, err := Open(fs, WithClock(clk), WithLZ4(false), WithEmitPrefixHashV2Flag(true))
		if err != nil {
			t.Fatalf("Reopen mixed v1+v2 unsealed segment: %v", err)
		}
		if got := w2.DurableLSN(); got != 3 {
			t.Fatalf("reopened DurableLSN = %d, want 3", got)
		}
		var gotRecs []Record
		if err := w2.Replay(1, func(r Record) error {
			gotRecs = append(gotRecs, r)
			return nil
		}); err != nil {
			t.Fatalf("Replay after reopen: %v", err)
		}
		wantPayloads := []string{"legacy-v1-step-1", "legacy-v1-step-2", "post-upgrade-v2-step-3"}
		wantHashes := []uint64{wantV1HashLSN1, wantV1HashLSN2, wantV2HashLSN3}
		if len(gotRecs) != 3 {
			t.Fatalf("replayed %d records, want 3", len(gotRecs))
		}
		for i, r := range gotRecs {
			if r.LSN != uint64(i+1) || string(r.Payload) != wantPayloads[i] || r.PrefixHash != wantHashes[i] {
				t.Fatalf("record %d mismatch: got (lsn=%d payload=%q hash=0x%016x), want (lsn=%d payload=%q hash=0x%016x)",
					i, r.LSN, r.Payload, r.PrefixHash, i+1, wantPayloads[i], wantHashes[i])
			}
		}

		// Seal the mixed v1+v2 segment, append a flagged-v2 record to segment 2, and reopen.
		if err := w2.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if _, err := w2.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("seg2-v2-step-4")}); err != nil {
			t.Fatalf("Append seg2: %v", err)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("Close w2: %v", err)
		}
		seg2Bytes := fs.DurableSnapshot()["wal-00000002.seg"]
		seg2Offs := findBatchOffsetsInSegment(t, seg2Bytes, 1)
		if seg2Bytes[seg2Offs[0]+5]&batchFlagPrefixHashV2 == 0 {
			t.Fatalf("batch in seg2 with WithEmitPrefixHashV2Flag(true) missing batchFlagPrefixHashV2 (flags=0x%x)", seg2Bytes[seg2Offs[0]+5])
		}

		w3, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen after sealing mixed v1+v2 segment: %v", err)
		}
		defer func() { _ = w3.Close() }()
		if got := w3.DurableLSN(); got != 4 {
			t.Fatalf("DurableLSN after seal+reopen = %d, want 4", got)
		}
		var all []Record
		if err := w3.Replay(1, func(r Record) error {
			all = append(all, r)
			return nil
		}); err != nil {
			t.Fatalf("Replay after seal+reopen: %v", err)
		}
		if len(all) != 4 || string(all[0].Payload) != "legacy-v1-step-1" || string(all[3].Payload) != "seg2-v2-step-4" {
			t.Fatalf("unexpected records after seal+reopen: count=%d", len(all))
		}
	})

	t.Run("per_shard_legacy_v1_upgrade", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8203))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		rawSeg := decodeHex(t, legacyV1PerShardSegHex)
		writeRawSegment(t, fs, "wal-00000001.seg", rawSeg)

		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open per-shard legacy v1 segment: %v", err)
		}
		defer func() { _ = w.Close() }()

		st1, ok1 := w.ShardState(1)
		st2, ok2 := w.ShardState(2)
		if !ok1 || st1.DurableLSN != 2 || st1.PrefixHash != wantV1HashLSN2 {
			t.Fatalf("ShardState(1) = (%+v, %v), want LSN=2 PrefixHash=0x%016x", st1, ok1, wantV1HashLSN2)
		}
		if !ok2 || st2.DurableLSN != 1 || st2.PrefixHash != wantV1HashShard2 {
			t.Fatalf("ShardState(2) = (%+v, %v), want LSN=1 PrefixHash=0x%016x", st2, ok2, wantV1HashShard2)
		}
	})
}

// TestUpgradeAndRollbackWith1890a9753UnflaggedV2WAL verifies two-way
// compatibility with pre-flag v2 WAL segments (written by commit 1890a9753 with
// v2 PrefixHashes and batchFlagPrefixHashV2 clear):
//  1. Opening a checked-in golden unflagged-v2 WAL preserves all records LSN 1..N.
//  2. Default writes leave batchFlagPrefixHashV2 clear so a strict 1890a9753
//     decoder rejecting any flags outside 0x07 accepts the segment intact on
//     rollback, while WithEmitPrefixHashV2Flag(true) stamps bit 3 and reopens
//     cleanly on current binaries.
func TestUpgradeAndRollbackWith1890a9753UnflaggedV2WAL(t *testing.T) {
	const (
		wantHashLSN1 = uint64(0x96a368cdbe28dcdb)
		wantHashLSN2 = uint64(0x348c9c5b9689c462)
		wantHashLSN3 = uint64(0x4e298730b3583291)

		// Golden binary fixture: unsealed 2-batch unflagged-v2 WAL segment matching
		// commit 1890a9753 (flags=0x00, v2 PrefixHash on every record).
		// Batch 1: LSN 1 ("v2-unflagged-step-1"), LSN 2 ("v2-unflagged-step-2").
		// Batch 2: LSN 3 ("v2-unflagged-step-3").
		unflaggedV2SegHex = "" +
			"4957414c02000000010000000000000000f15365000000000000000000000000" +
			"c8baa08a00000000080706050403020149424154010000006e0000006e000000" +
			"0200000001000000000000000200000000000000873f1ab30200000001000000" +
			"01000000000000000100000000000000dbdc28becd68a3961300000076322d75" +
			"6e666c61676765642d737465702d310200000001000000010000000000000002" +
			"0000000000000062c489965b9c8c341300000076322d756e666c61676765642d" +
			"737465702d324942415401000000370000003700000001000000030000000000" +
			"00000300000000000000d974a7b8020000000100000001000000000000000300" +
			"000000000000913258b33087294e1300000076322d756e666c61676765642d73" +
			"7465702d33"
	)

	// strict1890a9753DecodeSegment mirrors commit 1890a9753's batch decoder:
	// it accepts only flags within 0x07 (LZ4 | PerShardLSN | HasCommits) and
	// validates every record's v2 PrefixHash chain.
	strict1890a9753DecodeSegment := func(segID uint64, segBytes []byte) ([]Record, error) {
		hdr, err := decodeSegmentHeader(segBytes[:SegmentHeaderSize+headerStateLen(segBytes[:SegmentHeaderSize])])
		if err != nil {
			return nil, err
		}
		const allowed1890a9753Flags = batchFlagLZ4 | batchFlagPerShardLSN | batchFlagHasCommits
		pos := int64(SegmentHeaderSize) + headerStateLen(segBytes[:SegmentHeaderSize])
		shardHashes := make(map[uint32]uint64, len(hdr.States))
		for _, st := range hdr.States {
			shardHashes[st.ShardID] = st.PrefixHash
		}
		var all []Record
		for pos < int64(len(segBytes)) {
			hdrRaw := segBytes[pos : pos+BatchHeaderSize]
			bhdr, err := decodeBatchHeader(hdrRaw)
			if err != nil {
				return nil, err
			}
			if bhdr.Flags & ^allowed1890a9753Flags != 0 {
				return nil, errors.New("unknown batch flags for 1890a9753")
			}
			payloadEnd := pos + BatchHeaderSize + int64(bhdr.CompressedLen)
			recs, _, err := decodeBatchPayloadWithCommits(segID, hdrRaw, bhdr, segBytes[pos+BatchHeaderSize:payloadEnd])
			if err != nil {
				return nil, err
			}
			for _, rec := range recs {
				want := NextPrefixHash(shardHashes[rec.ShardID], rec.Term, rec.LSN, rec.Type, rec.Payload)
				if rec.PrefixHash != want {
					return nil, errors.New("prefix hash mismatch for 1890a9753")
				}
				shardHashes[rec.ShardID] = rec.PrefixHash
				all = append(all, rec)
			}
			pos = payloadEnd
		}
		return all, nil
	}

	t.Run("upgrade_golden_unflagged_v2_fixture", func(t *testing.T) {
		rawSeg, err := hex.DecodeString(unflaggedV2SegHex)
		if err != nil {
			t.Fatalf("hex.DecodeString: %v", err)
		}
		offs := findBatchOffsetsInSegment(t, rawSeg, 2)
		for i, off := range offs {
			if rawSeg[off+5]&batchFlagPrefixHashV2 != 0 {
				t.Fatalf("fixture batch %d unexpectedly has batchFlagPrefixHashV2 set (flags=0x%x)", i, rawSeg[off+5])
			}
		}

		// Sanity-check that the fixture itself is accepted by the 1890a9753 decoder.
		if recs, err := strict1890a9753DecodeSegment(1, rawSeg); err != nil || len(recs) != 3 {
			t.Fatalf("strict 1890a9753 decode of fixture: len=%d err=%v, want 3, nil", len(recs), err)
		}

		fs := sim.NewSimFS(sim.NewRand(8251))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		writeRawSegment(t, fs, "wal-00000001.seg", rawSeg)

		w, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open unflagged-v2 golden segment: %v", err)
		}
		if got := w.DurableLSN(); got != 3 {
			t.Fatalf("DurableLSN = %d, want 3", got)
		}
		st, ok := w.ShardState(1)
		if !ok || st.DurableLSN != 3 || st.PrefixHash != wantHashLSN3 {
			t.Fatalf("ShardState(1) = (%+v, %v), want LSN=3 PrefixHash=0x%016x", st, ok, wantHashLSN3)
		}

		var replayed []Record
		if err := w.Replay(1, func(r Record) error {
			replayed = append(replayed, r)
			return nil
		}); err != nil {
			t.Fatalf("Replay: %v", err)
		}
		wantPayloads := []string{"v2-unflagged-step-1", "v2-unflagged-step-2", "v2-unflagged-step-3"}
		wantHashes := []uint64{wantHashLSN1, wantHashLSN2, wantHashLSN3}
		if len(replayed) != 3 {
			t.Fatalf("replayed %d records, want 3", len(replayed))
		}
		for i, r := range replayed {
			if r.LSN != uint64(i+1) || string(r.Payload) != wantPayloads[i] || r.PrefixHash != wantHashes[i] {
				t.Fatalf("record %d mismatch: got (lsn=%d payload=%q hash=0x%016x), want (lsn=%d payload=%q hash=0x%016x)",
					i, r.LSN, r.Payload, r.PrefixHash, i+1, wantPayloads[i], wantHashes[i])
			}
		}

		// Append LSN 4 after upgrade and verify reopen preserves LSN 1..4.
		lsn4, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("post-upgrade-step-4")})
		if err != nil || lsn4 != 4 {
			t.Fatalf("Append LSN 4: lsn=%d err=%v", lsn4, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		w2, err := Open(fs, WithClock(clk), WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen after upgrade+append: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.DurableLSN(); got != 4 {
			t.Fatalf("reopened DurableLSN = %d, want 4", got)
		}
	})

	t.Run("default_head_rollback_to_1890a9753_and_opt_in_v2_flag", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8252))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		// Default HEAD (EmitPrefixHashV2Flag: false) writes v2 hashes with bit 3 clear.
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(true))
		if err != nil {
			t.Fatalf("Open default HEAD: %v", err)
		}
		payloads := [][]byte{
			[]byte("rollback-step-1"),
			bytes.Repeat([]byte("compressible-rollback-step-2-"), 32),
		}
		for i, p := range payloads {
			if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: p}); err != nil {
				t.Fatalf("Append %d: %v", i+1, err)
			}
		}
		w.RecordCommittedLSN(1, 2)
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("rollback-step-3-with-commit")}); err != nil {
			t.Fatalf("Append 3: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		segBytes := fs.DurableSnapshot()["wal-00000001.seg"]
		offs := findBatchOffsetsInSegment(t, segBytes, 3)
		for i, off := range offs {
			if segBytes[off+5]&batchFlagPrefixHashV2 != 0 {
				t.Fatalf("default HEAD batch %d set batchFlagPrefixHashV2 (flags=0x%x), breaking rollback to 1890a9753", i, segBytes[off+5])
			}
		}

		// A strict 1890a9753 decoder (rejecting any flag outside 0x07) must accept
		// every batch written by default HEAD and preserve LSN 1..3 intact.
		gotRecs, err := strict1890a9753DecodeSegment(1, segBytes)
		if err != nil {
			t.Fatalf("strict 1890a9753 decoder rejected default HEAD segment: %v", err)
		}
		if len(gotRecs) != 3 || gotRecs[0].LSN != 1 || gotRecs[1].LSN != 2 || gotRecs[2].LSN != 3 {
			t.Fatalf("strict 1890a9753 decoder recovered %d records, want LSN 1..3", len(gotRecs))
		}

		// Opt-in WithEmitPrefixHashV2Flag(true) stamps bit 3 on new batches while
		// reopening cleanly on HEAD alongside the earlier unflagged-v2 batches.
		w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false), WithEmitPrefixHashV2Flag(true))
		if err != nil {
			t.Fatalf("Open with WithEmitPrefixHashV2Flag(true): %v", err)
		}
		if _, err := w2.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("phase2-flagged-v2-step-4")}); err != nil {
			t.Fatalf("Append 4: %v", err)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("Close w2: %v", err)
		}

		segAfter := fs.DurableSnapshot()["wal-00000001.seg"]
		offsAfter := findBatchOffsetsInSegment(t, segAfter, 4)
		if segAfter[offsAfter[3]+5]&batchFlagPrefixHashV2 == 0 {
			t.Fatalf("batch 4 with WithEmitPrefixHashV2Flag(true) missing bit 3 (flags=0x%x)", segAfter[offsAfter[3]+5])
		}
		if _, err := strict1890a9753DecodeSegment(1, segAfter); err == nil {
			t.Fatalf("expected strict 1890a9753 decoder to reject flagged-v2 batch 4")
		}

		w3, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("HEAD reopen of mixed unflagged-v2 + flagged-v2 segment: %v", err)
		}
		defer func() { _ = w3.Close() }()
		st, ok := w3.ShardState(1)
		if !ok || st.DurableLSN != 4 {
			t.Fatalf("ShardState(1) = (%+v, %v), want DurableLSN=4", st, ok)
		}
	})
}

// TestCheckpointAndCommitFlagCompatMatrix exercises the wire format matrix for
// wal.ckpt (v1, v2, v3), batchFlagHasCommits, trailerFlagHasCommits, and
// unknown-flag / unknown-version rejection across segment, batch, and trailer
// decoders.
func TestCheckpointAndCommitFlagCompatMatrix(t *testing.T) {
	t.Run("checkpoint_v1_v2_v3_codec_matrix", func(t *testing.T) {
		const (
			// Frozen golden hex fixtures for wal.ckpt v1, v2, and v3 wire layouts.
			// Any accidental change to header layout, section ordering, or CRC32C
			// framing will fail these byte-exact assertions immediately.
			goldenCkptV1Hex = "" +
				"4957434b0100000002000000010000000a00000000000000030000001e000000" +
				"000000008313f9aa"
			goldenCkptV2Hex = "" +
				"4957434b0200000002000000010000000a00000000000000030000001e000000" +
				"0000000002000000010000000c00000000000000020000001900000000000000" +
				"2276888f"
			goldenCkptV3Hex = "" +
				"4957434b0300000002000000010000000a00000000000000030000001e000000" +
				"0000000002000000010000000c00000000000000020000001900000000000000" +
				"010000000400000028000000000000003a8e80cc"
			goldenCkptV3ForgottenOnlyHex = "" +
				"4957434b03000000000000000000000001000000040000002800000000000000" +
				"eea8fdf2"
		)

		mustDecodeHex := func(s string) []byte {
			t.Helper()
			b, err := hex.DecodeString(s)
			if err != nil {
				t.Fatalf("hex.DecodeString: %v", err)
			}
			return b
		}

		ckpts := []checkpointEntry{{ShardID: 1, LSN: 10}, {ShardID: 3, LSN: 30}}
		commits := []checkpointEntry{{ShardID: 1, LSN: 12}, {ShardID: 2, LSN: 25}}
		forgotten := []checkpointEntry{{ShardID: 4, LSN: 40}}

		// v1: checkpoints only (no commits, no forgotten).
		goldenV1 := mustDecodeHex(goldenCkptV1Hex)
		v1Buf := encodeCheckpointV3(ckpts, nil, nil)
		if !bytes.Equal(v1Buf, goldenV1) {
			t.Fatalf("encodeCheckpointV3(v1) drifted from golden fixture:\n got=%x\nwant=%x", v1Buf, goldenV1)
		}
		if gotVer := binary.LittleEndian.Uint16(goldenV1[4:6]); gotVer != checkpointVersion {
			t.Fatalf("golden v1 version = %d, want %d", gotVer, checkpointVersion)
		}
		gotCkpts, gotCommits, gotForgotten, ok := decodeCheckpointV3(goldenV1)
		if !ok {
			t.Fatalf("decodeCheckpointV3(golden v1) failed")
		}
		if len(gotCkpts) != 2 || gotCkpts[0] != ckpts[0] || gotCkpts[1] != ckpts[1] ||
			len(gotCommits) != 0 || len(gotForgotten) != 0 {
			t.Fatalf("v1 golden decode mismatch: ckpts=%v commits=%v forgotten=%v", gotCkpts, gotCommits, gotForgotten)
		}

		// v2: checkpoints + commits, len(forgotten)==0 MUST emit v2 (not v3) for clean rollback.
		goldenV2 := mustDecodeHex(goldenCkptV2Hex)
		v2Buf := encodeCheckpointV3(ckpts, commits, nil)
		if !bytes.Equal(v2Buf, goldenV2) {
			t.Fatalf("encodeCheckpointV3(v2) drifted from golden fixture:\n got=%x\nwant=%x", v2Buf, goldenV2)
		}
		if gotVer := binary.LittleEndian.Uint16(goldenV2[4:6]); gotVer != checkpointVersionV2 {
			t.Fatalf("golden v2 version = %d, want %d", gotVer, checkpointVersionV2)
		}
		gotCkpts, gotCommits, gotForgotten, ok = decodeCheckpointV3(goldenV2)
		if !ok {
			t.Fatalf("decodeCheckpointV3(golden v2) failed")
		}
		if len(gotCkpts) != 2 || len(gotCommits) != 2 || gotCommits[1] != commits[1] || len(gotForgotten) != 0 {
			t.Fatalf("v2 golden decode mismatch: ckpts=%v commits=%v forgotten=%v", gotCkpts, gotCommits, gotForgotten)
		}

		// v3: len(forgotten) > 0 emits v3 and preserves all three sections.
		goldenV3 := mustDecodeHex(goldenCkptV3Hex)
		v3Buf := encodeCheckpointV3(ckpts, commits, forgotten)
		if !bytes.Equal(v3Buf, goldenV3) {
			t.Fatalf("encodeCheckpointV3(v3) drifted from golden fixture:\n got=%x\nwant=%x", v3Buf, goldenV3)
		}
		if gotVer := binary.LittleEndian.Uint16(goldenV3[4:6]); gotVer != checkpointVersionV3 {
			t.Fatalf("golden v3 version = %d, want %d", gotVer, checkpointVersionV3)
		}
		gotCkpts, gotCommits, gotForgotten, ok = decodeCheckpointV3(goldenV3)
		if !ok {
			t.Fatalf("decodeCheckpointV3(golden v3) failed")
		}
		if len(gotCkpts) != 2 || len(gotCommits) != 2 || len(gotForgotten) != 1 || gotForgotten[0] != forgotten[0] {
			t.Fatalf("v3 golden decode mismatch: ckpts=%v commits=%v forgotten=%v", gotCkpts, gotCommits, gotForgotten)
		}

		// v3 with empty ckpts and empty commits, non-empty forgotten.
		goldenV3ForgottenOnly := mustDecodeHex(goldenCkptV3ForgottenOnlyHex)
		v3ForgottenOnly := encodeCheckpointV3(nil, nil, forgotten)
		if !bytes.Equal(v3ForgottenOnly, goldenV3ForgottenOnly) {
			t.Fatalf("encodeCheckpointV3(v3 forgotten-only) drifted from golden fixture:\n got=%x\nwant=%x", v3ForgottenOnly, goldenV3ForgottenOnly)
		}
		if gotVer := binary.LittleEndian.Uint16(goldenV3ForgottenOnly[4:6]); gotVer != checkpointVersionV3 {
			t.Fatalf("golden v3 forgotten-only version = %d, want %d", gotVer, checkpointVersionV3)
		}
		gotCkpts, gotCommits, gotForgotten, ok = decodeCheckpointV3(goldenV3ForgottenOnly)
		if !ok || len(gotCkpts) != 0 || len(gotCommits) != 0 || len(gotForgotten) != 1 || gotForgotten[0] != forgotten[0] {
			t.Fatalf("v3 forgotten-only golden decode mismatch: ok=%v ckpts=%v commits=%v forgotten=%v", ok, gotCkpts, gotCommits, gotForgotten)
		}

		// Negative checks: unknown checkpoint versions (0, 4) with valid CRC32C must be rejected.
		for _, badVer := range []uint16{0, 4} {
			bad := append([]byte(nil), v2Buf...)
			binary.LittleEndian.PutUint16(bad[4:6], badVer)
			crcOff := len(bad) - checkpointCRCSize
			binary.LittleEndian.PutUint32(bad[crcOff:], crc32.Checksum(bad[:crcOff], crc32cTable))
			if _, _, _, ok := decodeCheckpointV3(bad); ok {
				t.Fatalf("decodeCheckpointV3 accepted unsupported version %d", badVer)
			}
		}

		// Negative check: unsorted entries in forgotten section must be rejected.
		unsortedV3 := encodeCheckpointV3(ckpts, commits, []checkpointEntry{{ShardID: 5, LSN: 1}, {ShardID: 5, LSN: 2}})
		if _, _, _, ok := decodeCheckpointV3(unsortedV3); ok {
			t.Fatalf("decodeCheckpointV3 accepted duplicate ShardID in forgotten section")
		}
	})

	t.Run("wal_on_disk_checkpoint_version_progression", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8301))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 0; i < 3; i++ {
			if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1")}); err != nil {
				t.Fatalf("Append s1: %v", err)
			}
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("s2")}); err != nil {
			t.Fatalf("Append s2: %v", err)
		}

		// 1. SetCheckpoint alone emits v1.
		if err := w.SetCheckpoint(1, 2); err != nil {
			t.Fatalf("SetCheckpoint: %v", err)
		}
		ckptBytes := fs.DurableSnapshot()[checkpointFilename]
		if gotVer := binary.LittleEndian.Uint16(ckptBytes[4:6]); gotVer != checkpointVersion {
			t.Fatalf("after SetCheckpoint only: wal.ckpt version = %d, want %d", gotVer, checkpointVersion)
		}

		// 2. PersistCommittedLSN without ForgetShard emits v2 (NOT v3).
		if err := w.PersistCommittedLSN(1, 3); err != nil {
			t.Fatalf("PersistCommittedLSN: %v", err)
		}
		ckptBytes = fs.DurableSnapshot()[checkpointFilename]
		if gotVer := binary.LittleEndian.Uint16(ckptBytes[4:6]); gotVer != checkpointVersionV2 {
			t.Fatalf("after PersistCommittedLSN (no forgotten shards): wal.ckpt version = %d, want %d", gotVer, checkpointVersionV2)
		}

		// 3. ForgetShard emits v3.
		if err := w.ForgetShard(2); err != nil {
			t.Fatalf("ForgetShard(2): %v", err)
		}
		ckptBytes = fs.DurableSnapshot()[checkpointFilename]
		if gotVer := binary.LittleEndian.Uint16(ckptBytes[4:6]); gotVer != checkpointVersionV3 {
			t.Fatalf("after ForgetShard(2): wal.ckpt version = %d, want %d", gotVer, checkpointVersionV3)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen and verify checkpoint, persisted commit, and forgotten shard all survived.
		w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("Reopen after v3 wal.ckpt: %v", err)
		}
		defer func() { _ = w2.Close() }()
		if got := w2.Checkpoint(1); got != 2 {
			t.Fatalf("reopened Checkpoint(1) = %d, want 2", got)
		}
		if got := w2.PersistedCommittedLSN(1); got != 3 {
			t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 3", got)
		}
		if got := w2.forgotten[2]; got != 1 {
			t.Fatalf("reopened forgotten[2] = %d, want 1", got)
		}
		if got := w2.Checkpoint(2); got != 0 {
			t.Fatalf("reopened Checkpoint(2) = %d, want 0", got)
		}
		if got := w2.PersistedCommittedLSN(2); got != 0 {
			t.Fatalf("reopened PersistedCommittedLSN(2) = %d, want 0", got)
		}
	})

	t.Run("end_to_end_piggybacked_commits_unsealed_and_sealed", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(8302))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-1")}); err != nil {
			t.Fatalf("Append s1-1: %v", err)
		}
		w.RecordCommittedLSN(1, 1)
		// Second batch piggybacks shard 1's commit watermark via batchFlagHasCommits.
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-2")}); err != nil {
			t.Fatalf("Append s1-2: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Verify unsealed reopen recovers piggybacked commit watermark without wal.ckpt.
		if _, hasCkpt := fs.DurableSnapshot()[checkpointFilename]; hasCkpt {
			t.Fatalf("expected no wal.ckpt file yet")
		}
		w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen unsealed with batchFlagHasCommits: %v", err)
		}
		if got := w2.PersistedCommittedLSN(1); got != 1 {
			t.Fatalf("unsealed PersistedCommittedLSN(1) = %d, want 1", got)
		}

		// Record commit watermark 2, flush a third batch so it piggybacks into
		// the active segment, then seal segment 1 (emits trailerFlagHasCommits)
		// and reopen via the sealed-footer fast path.
		w2.RecordCommittedLSN(1, 2)
		if _, err := w2.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("s1-3")}); err != nil {
			t.Fatalf("Append s1-3: %v", err)
		}
		if err := w2.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("Close w2: %v", err)
		}

		seg1Bytes := fs.DurableSnapshot()["wal-00000001.seg"]
		tr, err := decodeSegmentTrailer(seg1Bytes[len(seg1Bytes)-SegmentTrailerSize:])
		if err != nil {
			t.Fatalf("decodeSegmentTrailer(seg1): %v", err)
		}
		if tr.Flags&trailerFlagHasCommits == 0 {
			t.Fatalf("sealed segment 1 trailer missing trailerFlagHasCommits: flags=0x%x", tr.Flags)
		}

		w3, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Reopen sealed with trailerFlagHasCommits: %v", err)
		}
		defer func() { _ = w3.Close() }()
		if got := w3.PersistedCommittedLSN(1); got != 2 {
			t.Fatalf("sealed PersistedCommittedLSN(1) = %d, want 2", got)
		}
	})

	t.Run("batch_and_trailer_commit_flags_and_unknown_flag_rejection", func(t *testing.T) {
		var scratch batchEncoderScratch
		rec := Record{
			Type:    RecSaveStep,
			ShardID: 1,
			Term:    1,
			LSN:     1,
			Payload: bytes.Repeat([]byte("compressible-commit-payload-"), 32),
		}
		rec.PrefixHash = NextPrefixHash(0, 1, 1, RecSaveStep, rec.Payload)
		commits := []checkpointEntry{{ShardID: 1, LSN: 1}, {ShardID: 2, LSN: 5}}

		for _, emitV2Flag := range []bool{false, true} {
			for _, useLZ4 := range []bool{false, true} {
				frame, _, _, err := encodeBatchFrameFullWithScratch(7, []Record{rec}, commits, useLZ4, true, emitV2Flag, &scratch)
				if err != nil {
					t.Fatalf("encodeBatchFrameFullWithScratch(lz4=%v emitV2=%v): %v", useLZ4, emitV2Flag, err)
				}
				bhdr, err := decodeBatchHeader(frame[:BatchHeaderSize])
				if err != nil {
					t.Fatalf("decodeBatchHeader(lz4=%v emitV2=%v): %v", useLZ4, emitV2Flag, err)
				}
				if bhdr.Flags&batchFlagHasCommits == 0 {
					t.Fatalf("expected batchFlagHasCommits set (lz4=%v emitV2=%v), got flags=0x%x", useLZ4, emitV2Flag, bhdr.Flags)
				}
				gotV2Flag := bhdr.Flags&batchFlagPrefixHashV2 != 0
				if gotV2Flag != emitV2Flag {
					t.Fatalf("batchFlagPrefixHashV2 = %v, want %v (lz4=%v flags=0x%x)", gotV2Flag, emitV2Flag, useLZ4, bhdr.Flags)
				}
				gotRecs, gotCommits, err := decodeBatchPayloadWithCommits(7, frame[:BatchHeaderSize], bhdr, frame[BatchHeaderSize:])
				if err != nil {
					t.Fatalf("decodeBatchPayloadWithCommits(lz4=%v emitV2=%v): %v", useLZ4, emitV2Flag, err)
				}
				if len(gotRecs) != 1 || gotRecs[0].PrefixHash != rec.PrefixHash {
					t.Fatalf("decoded records mismatch (lz4=%v emitV2=%v): %+v", useLZ4, emitV2Flag, gotRecs)
				}
				if len(gotCommits) != 2 || gotCommits[0] != commits[0] || gotCommits[1] != commits[1] {
					t.Fatalf("decoded commits mismatch (lz4=%v emitV2=%v): %+v", useLZ4, emitV2Flag, gotCommits)
				}
			}
		}

		// Batch without commits must NOT set batchFlagHasCommits.
		noCommitFrame, _, _, err := encodeBatchFrameFullWithScratch(7, []Record{rec}, nil, false, false, false, &scratch)
		if err != nil {
			t.Fatalf("encodeBatchFrameFullWithScratch(no commits): %v", err)
		}
		noCommitHdr, err := decodeBatchHeader(noCommitFrame[:BatchHeaderSize])
		if err != nil {
			t.Fatalf("decodeBatchHeader(no commits): %v", err)
		}
		if noCommitHdr.Flags&batchFlagHasCommits != 0 {
			t.Fatalf("unexpected batchFlagHasCommits on commitless batch: flags=0x%x", noCommitHdr.Flags)
		}

		// Unknown batch flags (bits 4..7) and unsupported versions must be rejected.
		for _, badBit := range []uint8{1 << 4, 1 << 5, 1 << 6, 1 << 7} {
			hdrCopy := append([]byte(nil), noCommitFrame[:BatchHeaderSize]...)
			hdrCopy[5] |= badBit
			if _, err := decodeBatchHeader(hdrCopy); !errors.Is(err, errUnsupportedBatchFormat) {
				t.Fatalf("decodeBatchHeader(flag 0x%x): got %v, want errUnsupportedBatchFormat", badBit, err)
			}
		}
		for _, badVer := range []uint8{0, batchVersion + 1} {
			hdrCopy := append([]byte(nil), noCommitFrame[:BatchHeaderSize]...)
			hdrCopy[4] = badVer
			if _, err := decodeBatchHeader(hdrCopy); !errors.Is(err, errUnsupportedBatchFormat) {
				t.Fatalf("decodeBatchHeader(version %d): got %v, want errUnsupportedBatchFormat", badVer, err)
			}
		}

		// Malformed batch commit sections with valid CRC must be rejected.
		badCommitFrame := buildCustomBatchFrame(7, batchVersion, batchFlagHasCommits|batchFlagPrefixHashV2, 1, 1, []Record{rec}, []checkpointEntry{{ShardID: 1, LSN: 0}})
		badCommitHdr, err := decodeBatchHeader(badCommitFrame[:BatchHeaderSize])
		if err != nil {
			t.Fatalf("decodeBatchHeader(zero commit LSN): %v", err)
		}
		if _, _, err := decodeBatchPayloadWithCommits(7, badCommitFrame[:BatchHeaderSize], badCommitHdr, badCommitFrame[BatchHeaderSize:]); err == nil {
			t.Fatalf("decodeBatchPayloadWithCommits accepted zero LSN commit watermark")
		}

		// Trailer + footer round-trip with and without trailerFlagHasCommits.
		spans := []ShardSpan{{
			ShardID:        1,
			FirstOff:       SegmentHeaderSize,
			LastOff:        SegmentHeaderSize,
			MinLSN:         1,
			MaxLSN:         1,
			RecordCount:    1,
			LastTerm:       1,
			LastPrefixHash: rec.PrefixHash,
		}}
		footerOff := uint64(SegmentHeaderSize + len(noCommitFrame))
		ftWithCommits, err := encodeFooterAndTrailer(7, 0xCAFE, footerOff, 1, 1, spans, commits, trailerFlagPerShardLSN)
		if err != nil {
			t.Fatalf("encodeFooterAndTrailer(with commits): %v", err)
		}
		trBytes := ftWithCommits[len(ftWithCommits)-SegmentTrailerSize:]
		footerBytes := ftWithCommits[:len(ftWithCommits)-SegmentTrailerSize]
		tr, err := decodeSegmentTrailer(trBytes)
		if err != nil {
			t.Fatalf("decodeSegmentTrailer(with commits): %v", err)
		}
		if tr.Flags&trailerFlagHasCommits == 0 {
			t.Fatalf("expected trailerFlagHasCommits set, got 0x%x", tr.Flags)
		}
		foot, err := decodeSegmentFooter(7, 0xCAFE, SegmentHeaderSize, footerBytes, trBytes, tr)
		if err != nil {
			t.Fatalf("decodeSegmentFooter(with commits): %v", err)
		}
		if len(foot.Commits) != 2 || foot.Commits[0] != commits[0] || foot.Commits[1] != commits[1] {
			t.Fatalf("footer commits mismatch: %+v", foot.Commits)
		}

		ftNoCommits, err := encodeFooterAndTrailer(7, 0xCAFE, footerOff, 1, 1, spans, nil, trailerFlagPerShardLSN)
		if err != nil {
			t.Fatalf("encodeFooterAndTrailer(no commits): %v", err)
		}
		trNoCommits, err := decodeSegmentTrailer(ftNoCommits[len(ftNoCommits)-SegmentTrailerSize:])
		if err != nil {
			t.Fatalf("decodeSegmentTrailer(no commits): %v", err)
		}
		if trNoCommits.Flags&trailerFlagHasCommits != 0 {
			t.Fatalf("unexpected trailerFlagHasCommits when commits empty: 0x%x", trNoCommits.Flags)
		}

		// Unknown trailer flags and unsupported trailer versions must be rejected.
		for _, badFlag := range []uint16{1 << 3, 1 << 8, 1 << 15} {
			badTr := append([]byte(nil), trBytes...)
			binary.LittleEndian.PutUint16(badTr[22:24], tr.Flags|badFlag)
			if _, err := decodeSegmentTrailer(badTr); err == nil {
				t.Fatalf("decodeSegmentTrailer accepted unknown flag 0x%x", badFlag)
			}
		}
		for _, badVer := range []uint16{0, trailerVersion + 1} {
			badTr := append([]byte(nil), trBytes...)
			binary.LittleEndian.PutUint16(badTr[20:22], badVer)
			if _, err := decodeSegmentTrailer(badTr); err == nil {
				t.Fatalf("decodeSegmentTrailer accepted unsupported version %d", badVer)
			}
		}

		// Unknown segment header flags and unsupported segment versions must be rejected.
		for _, badFlag := range []uint16{1 << 1, 1 << 15} {
			badSegHdr := encodeSegmentHeader(segmentHeader{
				Version:   segmentVersion,
				Flags:     badFlag,
				SegmentID: 1,
			})
			if _, err := decodeSegmentHeader(badSegHdr); err == nil {
				t.Fatalf("decodeSegmentHeader accepted unknown flag 0x%x", badFlag)
			}
		}
		for _, badVer := range []uint16{1, segmentVersion + 1} {
			badSegHdr := encodeSegmentHeader(segmentHeader{
				Version:   badVer,
				SegmentID: 1,
			})
			if _, err := decodeSegmentHeader(badSegHdr); err == nil {
				t.Fatalf("decodeSegmentHeader accepted unsupported version %d", badVer)
			}
		}
	})
}

func TestReservedNonZeroFailsClosed(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9301))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := Open(fs, WithClock(clk), WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 1; i <= 2; i++ {
		if _, err := w.Append(Record{
			Type:    RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("valid"),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	st1, _ := w.ShardState(1)
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Build a valid 3rd batch frame with a non-zero Reserved field and a valid
	// SegmentID-salted CRC32C, simulating a future format using Reserved bytes.
	rec3 := Record{
		Type:    RecSaveStep,
		ShardID: 1,
		Term:    1,
		LSN:     3,
		Payload: []byte("future-reserved"),
	}
	rec3.PrefixHash = NextPrefixHash(st1.PrefixHash, rec3.Term, rec3.LSN, rec3.Type, rec3.Payload)

	var scratch batchEncoderScratch
	frame, _, _, err := encodeBatchFrameFullWithScratch(1, []Record{rec3}, nil, false, false, false, &scratch)
	if err != nil {
		t.Fatalf("encodeBatchFrameFullWithScratch: %v", err)
	}
	futureFrame := append([]byte(nil), frame...)
	binary.LittleEndian.PutUint16(futureFrame[6:8], 0x0001)
	crc := computeBatchCRC32C(1, futureFrame[4:36], futureFrame[BatchHeaderSize:])
	binary.LittleEndian.PutUint32(futureFrame[36:40], crc)

	if _, err := decodeBatchHeader(futureFrame[:BatchHeaderSize]); !errors.Is(err, errUnsupportedBatchFormat) {
		t.Fatalf("decodeBatchHeader(Reserved!=0) = %v, want errUnsupportedBatchFormat", err)
	}

	segName := segmentFilename(1)
	origBytes := fs.DurableSnapshot()[segName]
	withFuture := append(append([]byte(nil), origBytes...), futureFrame...)
	writeRawSegment(t, fs, segName, withFuture)

	// Open must fail closed with ErrCorruptBatch and must NOT truncate the segment.
	if w2, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
		if w2 != nil {
			_ = w2.Close()
		}
		t.Fatalf("Open with CRC-valid Reserved!=0 batch = %v, want ErrCorruptBatch", err)
	}
	afterBytes := fs.DurableSnapshot()[segName]
	if len(afterBytes) != len(withFuture) {
		t.Fatalf("segment size changed from %d to %d (must fail closed without truncation)", len(withFuture), len(afterBytes))
	}

	// Contrast: a torn crash tail with non-zero Reserved and an invalid CRC32C
	// is still safely truncated during recovery.
	tornFrame := append([]byte(nil), futureFrame...)
	tornFrame[36] ^= 0xFF
	withTorn := append(append([]byte(nil), origBytes...), tornFrame...)
	writeRawSegment(t, fs, segName, withTorn)

	w3, err := Open(fs, WithClock(clk), WithLZ4(false))
	if err != nil {
		t.Fatalf("Open with CRC-invalid torn tail: %v", err)
	}
	defer func() { _ = w3.Close() }()
	if got := w3.DurableLSN(); got != 2 {
		t.Fatalf("recovered DurableLSN after torn tail = %d, want 2", got)
	}
}
