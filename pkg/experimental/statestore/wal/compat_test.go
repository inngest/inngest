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
		badFrame := buildCustomBatchFrame(1, batchVersion, 0, 1, 1, []Record{badRec}, nil)
		corruptSeg := append(hdrBytes, badFrame...)
		writeRawSegment(t, fs, segName, corruptSeg)

		if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptBatch) {
			t.Fatalf("Open with CRC-valid corrupt PrefixHash on sole batch: got %v, want ErrCorruptBatch", err)
		}
		if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, corruptSeg) {
			t.Fatalf("Open mutated/truncated segment on CRC-valid PrefixHash mismatch: len=%d, want %d", len(after), len(corruptSeg))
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
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPerShardLSN, 1, 2, badRecs, nil)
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
		badFrame := buildCustomBatchFrame(1, batchVersion, batchFlagPerShardLSN, 1, 1, []Record{dupRec}, nil)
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
		badFrame := buildCustomBatchFrame(1, batchVersion, 0, 1, 1, []Record{dupRec}, nil)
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
		badBatch1 := buildCustomBatchFrame(1, batchVersion, 0, 1, 1, []Record{badRec1}, nil)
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
		badBatch2 := buildCustomBatchFrame(1, batchVersion, 0, 2, 2, []Record{badRec2}, nil)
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
		futureFrame := buildCustomBatchFrame(1, batchVersion, 1<<7, 1, 1, []Record{rec}, nil)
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
		futureFrame := buildCustomBatchFrame(1, batchVersion+1, 0, 1, 1, []Record{rec}, nil)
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

// TestPrefixHashKnownAnswerVectors pins hardcoded golden outputs for
// NextPrefixHash so any accidental change to the hash input fails CI immediately.
func TestPrefixHashKnownAnswerVectors(t *testing.T) {
	largePayload := make([]byte, 5000)
	for i := range largePayload {
		largePayload[i] = byte((i*31 + 17) & 0xff)
	}
	tbPayload := EncodeTermBarrier(TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 7})

	const (
		emptyWant = uint64(0x80b3910fd7e5fa20)
		p1Want    = uint64(0x33a204a1821d4944)
		p2Want    = uint64(0x52e7822d85fc5b6f)
		largeWant = uint64(0xa7d9098c6a564888)
		tbWant    = uint64(0xdaf69c98587820cb)
	)

	cases := []struct {
		name    string
		prev    uint64
		term    uint64
		lsn     uint64
		recType RecordType
		payload []byte
		want    uint64
	}{
		{name: "nil_payload", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: nil, want: emptyWant},
		{name: "empty_payload", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: []byte{}, want: emptyWant},
		{name: "small_payload_1", prev: 0, term: 1, lsn: 1, recType: RecSaveStep, payload: []byte("step-payload-1"), want: p1Want},
		{name: "chained_payload_2", prev: p1Want, term: 1, lsn: 2, recType: RecSaveStep, payload: []byte("step-payload-2"), want: p2Want},
		{name: "large_payload", prev: 0x1122334455667788, term: 3, lsn: 42, recType: RecSaveStep, payload: largePayload, want: largeWant},
		{name: "term_barrier", prev: p1Want, term: 2, lsn: 8, recType: RecTermBarrier, payload: tbPayload, want: tbWant},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NextPrefixHash(tc.prev, tc.term, tc.lsn, tc.recType, tc.payload)
			if got != tc.want {
				t.Fatalf("NextPrefixHash = 0x%016x, want 0x%016x", got, tc.want)
			}
			var ref [33]byte
			binary.LittleEndian.PutUint64(ref[0:8], tc.prev)
			binary.LittleEndian.PutUint64(ref[8:16], tc.term)
			binary.LittleEndian.PutUint64(ref[16:24], tc.lsn)
			ref[24] = byte(tc.recType)
			binary.LittleEndian.PutUint64(ref[25:33], xxhash.Sum64(tc.payload))
			if refHash := xxhash.Sum64(ref[:]); got != refHash {
				t.Fatalf("NextPrefixHash = 0x%016x differs from reference 0x%016x", got, refHash)
			}
		})
	}
}

// TestFutureSegmentHeaderFailsClosedWithoutOrphanDeletion verifies that a
// CRC-valid segment header with a future segmentVersion or unknown flags
// always fails closed with ErrCorruptSegment and is NEVER deleted as an orphan
// trailing segment.
func TestFutureSegmentHeaderFailsClosedWithoutOrphanDeletion(t *testing.T) {
	cases := []struct {
		name      string
		hasPrior  bool
		version   uint16
		flags     uint16
		withBatch bool
	}{
		{
			name:      "trailing_after_prior_future_version_header_only",
			hasPrior:  true,
			version:   segmentVersion + 1,
			flags:     segmentFlagPerShardLSN,
			withBatch: false,
		},
		{
			name:      "trailing_after_prior_future_version_with_batch",
			hasPrior:  true,
			version:   segmentVersion + 1,
			flags:     segmentFlagPerShardLSN,
			withBatch: true,
		},
		{
			name:      "trailing_after_prior_unknown_flag",
			hasPrior:  true,
			version:   segmentVersion,
			flags:     segmentFlagPerShardLSN | (1 << 1),
			withBatch: true,
		},
		{
			name:      "sole_segment_future_version_header_only",
			hasPrior:  false,
			version:   segmentVersion + 1,
			flags:     segmentFlagPerShardLSN,
			withBatch: false,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(8400 + uint64(i)))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

			var targetSegID uint64 = 1
			var baseState []ShardState
			if tc.hasPrior {
				w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("seg1-rec")}); err != nil {
					t.Fatalf("Append: %v", err)
				}
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment: %v", err)
				}
				st, _ := w.ShardState(1)
				baseState = []ShardState{st}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				targetSegID = 2
			}

			segName := segmentFilename(targetSegID)
			futureSeg := encodeSegmentHeader(segmentHeader{
				Version:    tc.version,
				Flags:      tc.flags,
				SegmentID:  targetSegID,
				CreatedSec: clk.Now().Unix(),
				BaseLSN:    uint64(len(baseState)),
				SealNonce:  0x123456789abcdef0,
				States:     baseState,
			})
			if tc.withBatch {
				prevHash := uint64(0)
				lsn := uint64(1)
				if len(baseState) > 0 {
					prevHash = baseState[0].PrefixHash
					lsn = baseState[0].DurableLSN + 1
				}
				rec := Record{
					Type:    RecSaveStep,
					ShardID: 1,
					Term:    1,
					LSN:     lsn,
					Payload: []byte("future-seg-rec"),
				}
				rec.PrefixHash = NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
				futureSeg = append(futureSeg, buildCustomBatchFrame(targetSegID, batchVersion+1, batchFlagPerShardLSN, lsn, lsn, []Record{rec}, nil)...)
			}
			writeRawSegment(t, fs, segName, futureSeg)

			w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
			if !errors.Is(err, ErrCorruptSegment) {
				if w2 != nil {
					_ = w2.Close()
				}
				t.Fatalf("Open(%s): got %v, want ErrCorruptSegment", tc.name, err)
			}
			after, exists := fs.DurableSnapshot()[segName]
			if !exists {
				t.Fatalf("Open(%s) deleted future segment %s as an orphan", tc.name, segName)
			}
			if !bytes.Equal(after, futureSeg) {
				t.Fatalf("Open(%s) mutated future segment %s: len=%d, want %d", tc.name, segName, len(after), len(futureSeg))
			}
		})
	}
}

// TestFutureCheckpointFailsClosedWithoutMutatingSegments verifies that Open
// validates wal.ckpt before running segment recovery so a future checkpoint
// version never truncates or deletes any WAL segment on disk.
func TestFutureCheckpointFailsClosedWithoutMutatingSegments(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(8450))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("rec-1")}); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if err := w.SetCheckpoint(1, 1); err != nil {
		t.Fatalf("SetCheckpoint: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Append torn bytes onto the active segment that recoverSegment would
	// normally truncate if segment recovery ran before checkpoint validation.
	segName := segmentFilename(1)
	segWithTail := append(append([]byte(nil), fs.DurableSnapshot()[segName]...), []byte("torn-tail-bytes-must-not-be-truncated")...)
	writeRawSegment(t, fs, segName, segWithTail)

	// Write a CRC-valid future wal.ckpt (version 4).
	ckpt := append([]byte(nil), fs.DurableSnapshot()[checkpointFilename]...)
	binary.LittleEndian.PutUint16(ckpt[4:6], checkpointVersionV3+1)
	crcOff := len(ckpt) - checkpointCRCSize
	binary.LittleEndian.PutUint32(ckpt[crcOff:], crc32.Checksum(ckpt[:crcOff], crc32cTable))
	writeRawSegment(t, fs, checkpointFilename, ckpt)

	w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
	if !errors.Is(err, ErrCorruptSegment) {
		if w2 != nil {
			_ = w2.Close()
		}
		t.Fatalf("Open with future wal.ckpt v4: got %v, want ErrCorruptSegment", err)
	}
	if after := fs.DurableSnapshot()[segName]; !bytes.Equal(after, segWithTail) {
		t.Fatalf("Open mutated %s before rejecting future wal.ckpt: len=%d, want %d", segName, len(after), len(segWithTail))
	}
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

		for _, useLZ4 := range []bool{false, true} {
			frame, _, _, err := encodeBatchFrameFullWithScratch(7, []Record{rec}, commits, useLZ4, true, &scratch)
			if err != nil {
				t.Fatalf("encodeBatchFrameFullWithScratch(lz4=%v): %v", useLZ4, err)
			}
			bhdr, err := decodeBatchHeader(frame[:BatchHeaderSize])
			if err != nil {
				t.Fatalf("decodeBatchHeader(lz4=%v): %v", useLZ4, err)
			}
			if bhdr.Flags&batchFlagHasCommits == 0 {
				t.Fatalf("expected batchFlagHasCommits set (lz4=%v), got flags=0x%x", useLZ4, bhdr.Flags)
			}
			gotRecs, gotCommits, err := decodeBatchPayloadWithCommits(7, frame[:BatchHeaderSize], bhdr, frame[BatchHeaderSize:])
			if err != nil {
				t.Fatalf("decodeBatchPayloadWithCommits(lz4=%v): %v", useLZ4, err)
			}
			if len(gotRecs) != 1 || gotRecs[0].PrefixHash != rec.PrefixHash {
				t.Fatalf("decoded records mismatch (lz4=%v): %+v", useLZ4, gotRecs)
			}
			if len(gotCommits) != 2 || gotCommits[0] != commits[0] || gotCommits[1] != commits[1] {
				t.Fatalf("decoded commits mismatch (lz4=%v): %+v", useLZ4, gotCommits)
			}
		}

		// Batch without commits must NOT set batchFlagHasCommits.
		noCommitFrame, _, _, err := encodeBatchFrameFullWithScratch(7, []Record{rec}, nil, false, false, &scratch)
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

		// Unknown batch flags (bits 3..7) and unsupported versions must be rejected.
		for _, badBit := range []uint8{1 << 3, 1 << 4, 1 << 5, 1 << 6, 1 << 7} {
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
		badCommitFrame := buildCustomBatchFrame(7, batchVersion, batchFlagHasCommits, 1, 1, []Record{rec}, []checkpointEntry{{ShardID: 1, LSN: 0}})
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
			if _, err := decodeSegmentTrailer(badTr); !errors.Is(err, errUnsupportedTrailerFormat) {
				t.Fatalf("decodeSegmentTrailer(flag 0x%x): got %v, want errUnsupportedTrailerFormat", badFlag, err)
			}
		}
		for _, badVer := range []uint16{0, trailerVersion + 1} {
			badTr := append([]byte(nil), trBytes...)
			binary.LittleEndian.PutUint16(badTr[20:22], badVer)
			if _, err := decodeSegmentTrailer(badTr); !errors.Is(err, errUnsupportedTrailerFormat) {
				t.Fatalf("decodeSegmentTrailer(version %d): got %v, want errUnsupportedTrailerFormat", badVer, err)
			}
		}

		// Unknown segment header flags and unsupported segment versions must be rejected.
		for _, badFlag := range []uint16{1 << 1, 1 << 15} {
			badSegHdr := encodeSegmentHeader(segmentHeader{
				Version:   segmentVersion,
				Flags:     badFlag,
				SegmentID: 1,
			})
			if _, err := decodeSegmentHeader(badSegHdr); !errors.Is(err, errUnsupportedSegmentFormat) {
				t.Fatalf("decodeSegmentHeader(flag 0x%x): got %v, want errUnsupportedSegmentFormat", badFlag, err)
			}
		}
		for _, badVer := range []uint16{0, segmentVersion + 1} {
			badSegHdr := encodeSegmentHeader(segmentHeader{
				Version:   badVer,
				SegmentID: 1,
			})
			if _, err := decodeSegmentHeader(badSegHdr); !errors.Is(err, errUnsupportedSegmentFormat) {
				t.Fatalf("decodeSegmentHeader(version %d): got %v, want errUnsupportedSegmentFormat", badVer, err)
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
	frame, _, _, err := encodeBatchFrameFullWithScratch(1, []Record{rec3}, nil, false, false, &scratch)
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

// TestFutureSealedTrailerFailsClosedWithoutTruncationOrMetadataLoss verifies
// that a CRC-valid sealed trailer with a future trailerVersion or unknown
// trailerFlags fails closed on BOTH a sealed last segment (never truncating
// the footer/trailer) and a non-last sealed segment (never silently discarding
// footer metadata via footerOnlyCorrupt), while a bit-rotted trailer with an
// invalid CRC still recovers cleanly.
func TestFutureSealedTrailerFailsClosedWithoutTruncationOrMetadataLoss(t *testing.T) {
	rewriteTrailer := func(t *testing.T, segID uint64, segBytes []byte, mutate func(tr []byte), recomputeCRC bool) []byte {
		t.Helper()
		hdrLen := SegmentHeaderSize + headerStateLen(segBytes[:SegmentHeaderSize])
		hdr, err := decodeSegmentHeader(segBytes[:hdrLen])
		if err != nil {
			t.Fatalf("decodeSegmentHeader: %v", err)
		}
		out := append([]byte(nil), segBytes...)
		trOff := len(out) - SegmentTrailerSize
		tr := out[trOff:]
		rawTr, err := parseSegmentTrailerRaw(tr)
		if err != nil {
			t.Fatalf("parseSegmentTrailerRaw: %v", err)
		}
		mutate(tr)
		if recomputeCRC {
			footerBytes := out[rawTr.FooterOff:uint64(trOff)]
			crc := computeFooterCRC32C(segID, hdr.SealNonce, footerBytes, tr)
			binary.LittleEndian.PutUint32(tr[12:16], crc)
		}
		return out
	}

	buildMultiSegmentWAL := func(t *testing.T, seed uint64, sealLast bool) (*sim.SimFS, *sim.SimClock) {
		t.Helper()
		fs := sim.NewSimFS(sim.NewRand(seed))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// Segment 1: 3 records across 2 shards + piggybacked commit watermark.
		for i := 1; i <= 2; i++ {
			if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("seg1-s1")}); err != nil {
				t.Fatalf("Append seg1 s1: %v", err)
			}
		}
		w.RecordCommittedLSN(1, 2)
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("seg1-s2")}); err != nil {
			t.Fatalf("Append seg1 s2: %v", err)
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("Seal seg1: %v", err)
		}
		// Segment 2: 2 records + commit watermark.
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("seg2-s1")}); err != nil {
			t.Fatalf("Append seg2 s1: %v", err)
		}
		w.RecordCommittedLSN(1, 3)
		if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 2, Term: 1, Payload: []byte("seg2-s2")}); err != nil {
			t.Fatalf("Append seg2 s2: %v", err)
		}
		if sealLast {
			if err := w.SealActiveSegment(); err != nil {
				t.Fatalf("Seal seg2: %v", err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Remove empty active seg3 when sealLast is true so seg2 is the sealed last segment.
		if sealLast {
			if err := fs.Remove(segmentFilename(3)); err != nil {
				t.Fatalf("Remove seg3: %v", err)
			}
			if err := fs.SyncDir(); err != nil {
				t.Fatalf("SyncDir: %v", err)
			}
		}
		return fs, clk
	}

	cases := []struct {
		name      string
		sealLast  bool
		targetSeg uint64
		mutate    func(tr []byte)
	}{
		{
			name:      "last_sealed_future_version",
			sealLast:  true,
			targetSeg: 2,
			mutate:    func(tr []byte) { binary.LittleEndian.PutUint16(tr[20:22], trailerVersion+1) },
		},
		{
			name:      "last_sealed_unknown_flag",
			sealLast:  true,
			targetSeg: 2,
			mutate: func(tr []byte) {
				flags := binary.LittleEndian.Uint16(tr[22:24])
				binary.LittleEndian.PutUint16(tr[22:24], flags|(1<<3))
			},
		},
		{
			name:      "non_last_sealed_future_version",
			sealLast:  false,
			targetSeg: 1,
			mutate:    func(tr []byte) { binary.LittleEndian.PutUint16(tr[20:22], trailerVersion+1) },
		},
		{
			name:      "non_last_sealed_unknown_flag",
			sealLast:  false,
			targetSeg: 1,
			mutate: func(tr []byte) {
				flags := binary.LittleEndian.Uint16(tr[22:24])
				binary.LittleEndian.PutUint16(tr[22:24], flags|(1<<3))
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, clk := buildMultiSegmentWAL(t, 9400+uint64(i), tc.sealLast)
			segName := segmentFilename(tc.targetSeg)
			futureSeg := rewriteTrailer(t, tc.targetSeg, fs.DurableSnapshot()[segName], tc.mutate, true)
			writeRawSegment(t, fs, segName, futureSeg)

			w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
			if !errors.Is(err, ErrCorruptSegment) {
				if w != nil {
					_ = w.Close()
				}
				t.Fatalf("Open(%s): got %v, want ErrCorruptSegment", tc.name, err)
			}
			after := fs.DurableSnapshot()[segName]
			if !bytes.Equal(after, futureSeg) {
				t.Fatalf("Open(%s) mutated %s: len=%d, want %d", tc.name, segName, len(after), len(futureSeg))
			}
		})
	}

	// Control: bit-rot on a non-last sealed segment's trailer flag/version bit
	// WITHOUT updating CRC32C still falls back cleanly to batch scan recovery.
	t.Run("control_bit_rotted_trailer_bad_crc_recovers", func(t *testing.T) {
		fs, clk := buildMultiSegmentWAL(t, 9450, false)
		segName := segmentFilename(1)
		rotted := rewriteTrailer(t, 1, fs.DurableSnapshot()[segName], func(tr []byte) {
			binary.LittleEndian.PutUint16(tr[20:22], trailerVersion+1)
		}, false)
		writeRawSegment(t, fs, segName, rotted)

		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open with CRC-invalid bit-rotted trailer: got %v, want nil", err)
		}
		defer func() { _ = w.Close() }()
		st1, ok1 := w.ShardState(1)
		st2, ok2 := w.ShardState(2)
		if !ok1 || st1.DurableLSN != 3 || !ok2 || st2.DurableLSN != 2 {
			t.Fatalf("recovered shard states = (s1=%+v ok=%v, s2=%+v ok=%v), want s1=3 s2=2", st1, ok1, st2, ok2)
		}
	})
}
