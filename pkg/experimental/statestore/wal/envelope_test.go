package wal_test

import (
	"bytes"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestRecPartitionBatchMetadata(t *testing.T) {
	if wal.RecPartitionBatch != 20 {
		t.Fatalf("RecPartitionBatch = %d, want 20", wal.RecPartitionBatch)
	}
	if got := wal.RecPartitionBatch.String(); got != "PartitionBatch" {
		t.Fatalf("RecPartitionBatch.String() = %q, want %q", got, "PartitionBatch")
	}
}

func TestPartitionBatchRecordRoundTripThroughWAL(t *testing.T) {
	for _, lz4 := range []bool{false, true} {
		name := "raw"
		if lz4 {
			name = "lz4"
		}
		t.Run(name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(2026))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

			w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			const shardID uint32 = 3
			const term uint64 = 2
			const partID partition.PartitionID = 1007
			const epoch partition.OwnershipEpoch = 4

			var seq partition.Sequencer
			type wantEntry struct {
				lsn        uint64
				prefixHash uint64
				env        partition.MutationEnvelope
			}
			var expected []wantEntry
			prevHash := uint64(0)

			// Mix a legacy v1 record before partition batches to confirm v1
			// layout and per-shard rolling PrefixHash continuity.
			legacyRec := wal.Record{
				Type:    wal.RecKVOp,
				ShardID: shardID,
				Term:    term,
				Payload: []byte("legacy-v1-kv-record"),
			}
			legacyLSN, err := w.Append(legacyRec)
			if err != nil {
				t.Fatalf("Append legacy: %v", err)
			}
			prevHash = wal.NextPrefixHash(prevHash, term, legacyLSN, wal.RecKVOp, legacyRec.Payload)

			batches := []struct {
				count   uint32
				payload []byte
			}{
				{count: 1, payload: nil},
				{count: 3, payload: bytes.Repeat([]byte("kv-mutation-batch-"), 32)},
				{count: 7, payload: []byte{0x01, 0x02, 0x03, 0xFE, 0xFF}},
			}

			for i, b := range batches {
				firstSeq, err := seq.NextRange(b.count)
				if err != nil {
					t.Fatalf("batch %d NextRange: %v", i, err)
				}
				env := partition.MutationEnvelope{
					PartitionID:    partID,
					OwnershipEpoch: epoch,
					FirstSeq:       firstSeq,
					BatchCount:     b.count,
					Payload:        append([]byte(nil), b.payload...),
				}
				rec, err := wal.NewPartitionBatchRecord(shardID, term, env)
				if err != nil {
					t.Fatalf("batch %d NewPartitionBatchRecord: %v", i, err)
				}
				if rec.LSN != 0 {
					t.Fatalf("batch %d rec.LSN = %d, want 0 before WAL append", i, rec.LSN)
				}
				if wantLen := partition.EnvelopeHeaderSize + len(b.payload); len(rec.Payload) != wantLen {
					t.Fatalf("batch %d encoded len = %d, want %d (29-byte header + %d payload)", i, len(rec.Payload), wantLen, len(b.payload))
				}
				lsn, err := w.Append(rec)
				if err != nil {
					t.Fatalf("batch %d Append: %v", i, err)
				}
				prevHash = wal.NextPrefixHash(prevHash, term, lsn, wal.RecPartitionBatch, rec.Payload)
				env.GroupLSN = partition.GroupLSN(lsn)
				expected = append(expected, wantEntry{
					lsn:        lsn,
					prefixHash: prevHash,
					env:        env,
				})
			}

			if err := w.Flush(); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Reopen WAL from SimFS and verify full replay.
			w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(lz4))
			if err != nil {
				t.Fatalf("Reopen: %v", err)
			}
			defer func() {
				if err := w2.Close(); err != nil {
					t.Fatalf("Close reopened WAL: %v", err)
				}
			}()

			var got []wal.Record
			if err := w2.ReplayShard(shardID, 1, func(r wal.Record) error {
				got = append(got, r)
				return nil
			}); err != nil {
				t.Fatalf("ReplayShard: %v", err)
			}
			if len(got) != 1+len(expected) {
				t.Fatalf("replayed %d records, want %d", len(got), 1+len(expected))
			}

			// First record is legacy v1; confirm DecodePartitionBatchRecord rejects it.
			if _, err := wal.DecodePartitionBatchRecord(got[0], false); !errors.Is(err, wal.ErrInvalidRecord) {
				t.Fatalf("DecodePartitionBatchRecord(legacy) = %v, want ErrInvalidRecord", err)
			}

			// Verify rolling hash & envelope decode across all partition batches.
			replayHash := wal.NextPrefixHash(0, got[0].Term, got[0].LSN, got[0].Type, got[0].Payload)
			if got[0].PrefixHash != replayHash {
				t.Fatalf("legacy PrefixHash = 0x%x, want 0x%x", got[0].PrefixHash, replayHash)
			}
			var prevSeq partition.PartitionSeq
			for i, want := range expected {
				rec := got[i+1]
				if rec.Type != wal.RecPartitionBatch {
					t.Fatalf("record %d type = %s, want PartitionBatch", i, rec.Type)
				}
				if rec.LSN != want.lsn {
					t.Fatalf("record %d LSN = %d, want %d", i, rec.LSN, want.lsn)
				}
				replayHash = wal.NextPrefixHash(replayHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
				if rec.PrefixHash != want.prefixHash || rec.PrefixHash != replayHash {
					t.Fatalf("record %d PrefixHash = 0x%x, want 0x%x (recomputed 0x%x)", i, rec.PrefixHash, want.prefixHash, replayHash)
				}

				for _, zeroCopy := range []bool{false, true} {
					env, err := wal.DecodePartitionBatchRecord(rec, zeroCopy)
					if err != nil {
						t.Fatalf("record %d DecodePartitionBatchRecord(zeroCopy=%v): %v", i, zeroCopy, err)
					}
					if env.GroupLSN != want.env.GroupLSN {
						t.Fatalf("record %d GroupLSN = %d, want %d", i, env.GroupLSN, want.env.GroupLSN)
					}
					if env.PartitionID != want.env.PartitionID ||
						env.OwnershipEpoch != want.env.OwnershipEpoch ||
						env.FirstSeq != want.env.FirstSeq ||
						env.BatchCount != want.env.BatchCount {
						t.Fatalf("record %d envelope mismatch: got %+v, want %+v", i, env, want.env)
					}
					if !bytes.Equal(env.Payload, want.env.Payload) {
						t.Fatalf("record %d payload mismatch: got %x, want %x", i, env.Payload, want.env.Payload)
					}
					if zeroCopy && len(env.Payload) > 0 && cap(env.Payload) != len(env.Payload) {
						t.Fatalf("record %d zero-copy cap(Payload) = %d, want %d", i, cap(env.Payload), len(env.Payload))
					}
				}

				if err := partition.ValidateContiguousNextSeq(prevSeq, want.env.FirstSeq); err != nil {
					t.Fatalf("record %d ValidateContiguousNextSeq: %v", i, err)
				}
				lastSeq, err := want.env.LastSeq()
				if err != nil {
					t.Fatalf("record %d LastSeq: %v", i, err)
				}
				prevSeq = lastSeq
			}
		})
	}
}

func TestPartitionBatchRecordZeroCopyCapSafetyAndIsolation(t *testing.T) {
	env := partition.MutationEnvelope{
		GroupLSN:       77,
		PartitionID:    99,
		OwnershipEpoch: 5,
		FirstSeq:       200,
		BatchCount:     2,
		Payload:        []byte("batch-body"),
	}
	rec, err := wal.NewPartitionBatchRecord(1, 3, env)
	if err != nil {
		t.Fatalf("NewPartitionBatchRecord: %v", err)
	}
	// NewPartitionBatchRecord must never forward env.GroupLSN into Record.LSN.
	if rec.LSN != 0 {
		t.Fatalf("rec.LSN = %d, want 0 (WAL must assign physical LSN)", rec.LSN)
	}
	// Simulate WAL assignment before decoding.
	rec.LSN = 77

	// Place rec.Payload inside a larger backing slice with trailing sentinel bytes.
	sentinel := []byte("SENTINEL_GUARD")
	backing := make([]byte, 0, len(rec.Payload)+len(sentinel))
	backing = append(backing, rec.Payload...)
	backing = append(backing, sentinel...)
	rec.Payload = backing[:len(rec.Payload)] // cap > len

	zc, err := wal.DecodePartitionBatchRecord(rec, true)
	if err != nil {
		t.Fatalf("DecodePartitionBatchRecord(zeroCopy=true): %v", err)
	}
	if zc.GroupLSN != 77 {
		t.Fatalf("zc.GroupLSN = %d, want 77", zc.GroupLSN)
	}
	if cap(zc.Payload) != len(zc.Payload) {
		t.Fatalf("zero-copy cap(Payload) = %d, want %d", cap(zc.Payload), len(zc.Payload))
	}
	_ = append(zc.Payload, "MUTATION"...)
	if !bytes.Equal(backing[len(rec.Payload):], sentinel) {
		t.Fatalf("zero-copy append overwrote trailing sentinel: got %q, want %q", backing[len(rec.Payload):], sentinel)
	}

	// Copy decode must survive subsequent mutations to rec.Payload.
	cp, err := wal.DecodePartitionBatchRecord(rec, false)
	if err != nil {
		t.Fatalf("DecodePartitionBatchRecord(zeroCopy=false): %v", err)
	}
	rec.Payload[len(rec.Payload)-1] ^= 0xFF
	if !bytes.Equal(cp.Payload, env.Payload) {
		t.Fatalf("copy-decoded payload changed after mutating rec.Payload")
	}
}

func TestPartitionBatchRecordValidationErrors(t *testing.T) {
	// Invalid envelopes fail NewPartitionBatchRecord with ErrInvalidRecord + partition error.
	badEnv := partition.MutationEnvelope{
		PartitionID:    1,
		OwnershipEpoch: 1,
		FirstSeq:       math.MaxUint64,
		BatchCount:     2,
	}
	if _, err := wal.NewPartitionBatchRecord(0, 1, badEnv); !errors.Is(err, wal.ErrInvalidRecord) || !errors.Is(err, partition.ErrPartitionSeqOverflow) {
		t.Fatalf("NewPartitionBatchRecord(overflow) = %v, want ErrInvalidRecord + ErrPartitionSeqOverflow", err)
	}

	validRec, err := wal.NewPartitionBatchRecord(0, 1, partition.MutationEnvelope{
		PartitionID:    1,
		OwnershipEpoch: 1,
		FirstSeq:       1,
		BatchCount:     1,
		Payload:        []byte("ok"),
	})
	if err != nil {
		t.Fatalf("NewPartitionBatchRecord: %v", err)
	}
	// Pre-append record (rec.LSN == 0) must fail closed on DecodePartitionBatchRecord.
	if _, err := wal.DecodePartitionBatchRecord(validRec, true); !errors.Is(err, wal.ErrInvalidRecord) {
		t.Fatalf("DecodePartitionBatchRecord(LSN=0) = %v, want ErrInvalidRecord", err)
	}
	if _, err := wal.DecodePartitionBatchRecord(validRec, false); !errors.Is(err, wal.ErrInvalidRecord) {
		t.Fatalf("DecodePartitionBatchRecord(LSN=0, copy) = %v, want ErrInvalidRecord", err)
	}

	validRec.LSN = 10

	// Wrong RecordType fails DecodePartitionBatchRecord.
	wrongType := validRec
	wrongType.Type = wal.RecQueueOp
	if _, err := wal.DecodePartitionBatchRecord(wrongType, true); !errors.Is(err, wal.ErrInvalidRecord) {
		t.Fatalf("DecodePartitionBatchRecord(wrongType) = %v, want ErrInvalidRecord", err)
	}

	// Truncated header (< 29 bytes) fails with ErrInvalidRecord + partition.ErrInvalidEnvelope + partition.ErrShortBuffer.
	truncated := validRec
	truncated.Payload = append([]byte(nil), validRec.Payload[:partition.EnvelopeHeaderSize-1]...)
	if _, err := wal.DecodePartitionBatchRecord(truncated, true); !errors.Is(err, wal.ErrInvalidRecord) || !errors.Is(err, partition.ErrInvalidEnvelope) || !errors.Is(err, partition.ErrShortBuffer) {
		t.Fatalf("DecodePartitionBatchRecord(truncated) = %v, want ErrInvalidRecord + ErrInvalidEnvelope + ErrShortBuffer", err)
	}

	// Unsupported version fails with ErrInvalidRecord + partition.ErrUnsupportedEnvelopeVersion.
	badVer := validRec
	badVer.Payload = append([]byte(nil), validRec.Payload...)
	badVer.Payload[0] = 99
	if _, err := wal.DecodePartitionBatchRecord(badVer, true); !errors.Is(err, wal.ErrInvalidRecord) || !errors.Is(err, partition.ErrUnsupportedEnvelopeVersion) {
		t.Fatalf("DecodePartitionBatchRecord(badVer) = %v, want ErrInvalidRecord + ErrUnsupportedEnvelopeVersion", err)
	}
}

func TestPartitionBatchRecordSingleBufferPutEnvelopeHeader(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(5051))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	body := []byte("engine-serialized-batch-direct-into-wal-buf")
	buf := make([]byte, partition.EnvelopeHeaderSize+len(body))
	copy(buf[partition.EnvelopeHeaderSize:], body)
	env := partition.MutationEnvelope{
		PartitionID:    88,
		OwnershipEpoch: 6,
		FirstSeq:       41,
		BatchCount:     5,
	}
	if err := partition.PutEnvelopeHeader(buf, env); err != nil {
		t.Fatalf("PutEnvelopeHeader: %v", err)
	}

	lsn, err := w.Append(wal.Record{
		Type:    wal.RecPartitionBatch,
		ShardID: 4,
		Term:    2,
		Payload: buf,
	})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() {
		if err := w2.Close(); err != nil {
			t.Fatalf("Close reopened: %v", err)
		}
	}()

	var count int
	if err := w2.ReplayShard(4, 1, func(r wal.Record) error {
		count++
		got, err := wal.DecodePartitionBatchRecord(r, true)
		if err != nil {
			return err
		}
		if got.GroupLSN != partition.GroupLSN(lsn) ||
			got.PartitionID != env.PartitionID ||
			got.OwnershipEpoch != env.OwnershipEpoch ||
			got.FirstSeq != env.FirstSeq ||
			got.BatchCount != env.BatchCount ||
			!bytes.Equal(got.Payload, body) {
			t.Fatalf("decoded envelope mismatch: got %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if count != 1 {
		t.Fatalf("replayed %d records, want 1", count)
	}
}

func TestPartitionBatchRecordIgnoresSourceGroupLSNOnMigrationForward(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(3031))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	destWAL, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Open dest WAL: %v", err)
	}

	// Simulate an envelope decoded from a source group at high physical LSN 5000.
	srcEnv := partition.MutationEnvelope{
		GroupLSN:       5000,
		PartitionID:    404,
		OwnershipEpoch: 9,
		FirstSeq:       1200,
		BatchCount:     4,
		Payload:        []byte("migrated-mutation-batch"),
	}
	rec, err := wal.NewPartitionBatchRecord(2, 1, srcEnv)
	if err != nil {
		t.Fatalf("NewPartitionBatchRecord: %v", err)
	}
	if rec.LSN != 0 {
		t.Fatalf("NewPartitionBatchRecord forwarded GroupLSN: rec.LSN = %d, want 0", rec.LSN)
	}

	assignedLSN, err := destWAL.Append(rec)
	if err != nil {
		t.Fatalf("destWAL.Append: %v", err)
	}
	if assignedLSN != 1 {
		t.Fatalf("destination WAL assigned LSN = %d, want 1 (must not jump to source GroupLSN 5000)", assignedLSN)
	}
	if err := destWAL.Close(); err != nil {
		t.Fatalf("Close destWAL: %v", err)
	}

	reopened, err := wal.Open(fs, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("Reopen destWAL: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Fatalf("Close reopened destWAL: %v", err)
		}
	}()

	var replayed []partition.MutationEnvelope
	if err := reopened.ReplayShard(2, 1, func(r wal.Record) error {
		env, err := wal.DecodePartitionBatchRecord(r, false)
		if err != nil {
			return err
		}
		replayed = append(replayed, env)
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("replayed %d envelopes, want 1", len(replayed))
	}
	got := replayed[0]
	if got.GroupLSN != 1 {
		t.Fatalf("replayed GroupLSN = %d, want 1", got.GroupLSN)
	}
	if got.PartitionID != srcEnv.PartitionID ||
		got.OwnershipEpoch != srcEnv.OwnershipEpoch ||
		got.FirstSeq != srcEnv.FirstSeq ||
		got.BatchCount != srcEnv.BatchCount ||
		!bytes.Equal(got.Payload, srcEnv.Payload) {
		t.Fatalf("replayed logical envelope mismatch: got %+v, want %+v", got, srcEnv)
	}
}

func TestPartitionBatchRecordPerShardLSN(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(4041))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open per-shard-LSN WAL: %v", err)
	}

	type shardSpec struct {
		shardID uint32
		partID  partition.PartitionID
	}
	shards := []shardSpec{
		{shardID: 10, partID: 1001},
		{shardID: 20, partID: 2002},
	}

	wantHash := make(map[uint32][]uint64, len(shards))
	for _, sp := range shards {
		var prevHash uint64
		for step := uint64(1); step <= 3; step++ {
			env := partition.MutationEnvelope{
				GroupLSN:       9999, // must be ignored in favor of per-shard LSN
				PartitionID:    sp.partID,
				OwnershipEpoch: 2,
				FirstSeq:       partition.PartitionSeq(step),
				BatchCount:     1,
				Payload:        []byte{byte(sp.shardID), byte(step)},
			}
			rec, err := wal.NewPartitionBatchRecord(sp.shardID, 1, env)
			if err != nil {
				t.Fatalf("shard %d step %d NewPartitionBatchRecord: %v", sp.shardID, step, err)
			}
			lsn, err := w.Append(rec)
			if err != nil {
				t.Fatalf("shard %d step %d Append: %v", sp.shardID, step, err)
			}
			if lsn != step {
				t.Fatalf("shard %d step %d assigned per-shard LSN = %d, want %d", sp.shardID, step, lsn, step)
			}
			prevHash = wal.NextPrefixHash(prevHash, 1, lsn, wal.RecPartitionBatch, rec.Payload)
			wantHash[sp.shardID] = append(wantHash[sp.shardID], prevHash)
		}
	}

	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Reopen per-shard-LSN WAL: %v", err)
	}
	defer func() {
		if err := w2.Close(); err != nil {
			t.Fatalf("Close reopened WAL: %v", err)
		}
	}()

	for _, sp := range shards {
		var count uint64
		if err := w2.ReplayShard(sp.shardID, 1, func(r wal.Record) error {
			count++
			if r.LSN != count {
				t.Fatalf("shard %d replayed LSN = %d, want %d", sp.shardID, r.LSN, count)
			}
			if r.PrefixHash != wantHash[sp.shardID][count-1] {
				t.Fatalf("shard %d step %d PrefixHash = 0x%x, want 0x%x", sp.shardID, count, r.PrefixHash, wantHash[sp.shardID][count-1])
			}
			env, err := wal.DecodePartitionBatchRecord(r, true)
			if err != nil {
				return err
			}
			if env.GroupLSN != partition.GroupLSN(count) {
				t.Fatalf("shard %d step %d GroupLSN = %d, want %d", sp.shardID, count, env.GroupLSN, count)
			}
			if env.PartitionID != sp.partID || env.FirstSeq != partition.PartitionSeq(count) {
				t.Fatalf("shard %d step %d unexpected envelope: %+v", sp.shardID, count, env)
			}
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(%d): %v", sp.shardID, err)
		}
		if count != 3 {
			t.Fatalf("shard %d replayed %d records, want 3", sp.shardID, count)
		}
	}
}

func TestDecodePartitionBatchRecordZeroCopyAllocs(t *testing.T) {
	rec, err := wal.NewPartitionBatchRecord(2, 5, partition.MutationEnvelope{
		PartitionID:    9,
		OwnershipEpoch: 3,
		FirstSeq:       100,
		BatchCount:     4,
		Payload:        []byte("hot-replay-payload"),
	})
	if err != nil {
		t.Fatalf("NewPartitionBatchRecord: %v", err)
	}
	rec.LSN = 42

	allocs := testing.AllocsPerRun(1000, func() {
		env, err := wal.DecodePartitionBatchRecord(rec, true)
		if err != nil {
			t.Fatal(err)
		}
		if env.GroupLSN != 42 {
			t.Fatal("unexpected GroupLSN")
		}
	})
	if allocs != 0 {
		t.Fatalf("DecodePartitionBatchRecord(zeroCopy=true) allocs/op = %v, want 0", allocs)
	}
}
