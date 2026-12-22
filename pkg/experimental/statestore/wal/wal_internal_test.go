package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestWALRecoveryFailsClosedOnTermRegression writes a record with a term below
// its shard's last term, which AppendStaged rejects, by lowering the staged
// term first.  Open must fail with ErrCorruptSegment both when it scans the
// active segment and when it reads the footer of a sealed segment.
func TestWALRecoveryFailsClosedOnTermRegression(t *testing.T) {
	for _, seal := range []bool{false, true} {
		name := "active_segment_scan"
		if seal {
			name = "sealed_segment_footer"
		}
		t.Run(name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(7701))
			clk := sim.NewSimClock(time.Time{})
			w, err := Open(fs, WithClock(clk))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			appendTerm := func(term uint64) {
				t.Helper()
				if _, err := w.Append(Record{
					Type:    RecSaveStep,
					ShardID: 1,
					Term:    term,
					Payload: []byte("p"),
				}); err != nil {
					t.Fatalf("Append term %d: %v", term, err)
				}
				if seal {
					if err := w.SealActiveSegment(); err != nil {
						t.Fatalf("SealActiveSegment: %v", err)
					}
				}
			}

			appendTerm(5)
			w.mu.Lock()
			st := w.stagedShards[1]
			st.LastTerm = 0
			w.stagedShards[1] = st
			w.mu.Unlock()
			appendTerm(3)
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			_, err = Open(fs, WithClock(clk))
			if !errors.Is(err, ErrCorruptSegment) || !strings.Contains(err.Error(), "term 3 after term 5") {
				t.Fatalf("Open after term regression: got %v, want ErrCorruptSegment for term 3 after term 5", err)
			}
		})
	}
}

// TestWALIntraSegmentTermRegressionCaughtOnReplay verifies that a term
// regression hidden inside a single sealed segment (term 2 -> term 5 -> term 3,
// where the footer's LastTerm == 3 does not regress against prior segments) is
// rejected with ErrCorruptBatch by both Replay and ReplayShard.
func TestWALIntraSegmentTermRegressionCaughtOnReplay(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7702))
	clk := sim.NewSimClock(time.Time{})
	w, err := Open(fs, WithClock(clk))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	appendTerm := func(term uint64) {
		t.Helper()
		if _, err := w.Append(Record{
			Type:    RecSaveStep,
			ShardID: 1,
			Term:    term,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Append term %d: %v", term, err)
		}
	}

	appendTerm(2)
	appendTerm(5)
	w.mu.Lock()
	st := w.stagedShards[1]
	st.LastTerm = 0
	w.stagedShards[1] = st
	w.mu.Unlock()
	appendTerm(3)
	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := Open(fs, WithClock(clk))
	if err != nil {
		t.Fatalf("Open sealed segment: %v", err)
	}
	defer func() { _ = w2.Close() }()

	if err := w2.Replay(1, func(Record) error { return nil }); !errors.Is(err, ErrCorruptBatch) {
		t.Fatalf("Replay after intra-segment term regression: got %v, want ErrCorruptBatch", err)
	}
	if err := w2.ReplayShard(1, 1, func(Record) error { return nil }); !errors.Is(err, ErrCorruptBatch) {
		t.Fatalf("ReplayShard after intra-segment term regression: got %v, want ErrCorruptBatch", err)
	}
}

// TestWALMalformedTermBarrierCaughtOnOpen verifies that an unsealed segment
// containing a RecTermBarrier with either a malformed payload or violated
// barrier invariants is rejected with ErrCorruptSegment during Open.
func TestWALMalformedTermBarrierCaughtOnOpen(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		term    uint64
	}{
		{
			name:    "bad_payload_length",
			payload: []byte("short"),
			term:    2,
		},
		{
			name: "mismatched_prev_term_and_lsn",
			payload: EncodeTermBarrier(TermBarrierPayload{
				Term:     2,
				PrevTerm: 99,
				PrevLSN:  99,
			}),
			term: 2,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(7710 + uint64(idx)))
			clk := sim.NewSimClock(time.Time{})
			w, err := Open(fs, WithClock(clk), WithLZ4(false))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			firstLSN, err := w.Append(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("init"),
			})
			if err != nil {
				t.Fatalf("Append init: %v", err)
			}
			st, ok := w.ShardState(1)
			if !ok {
				t.Fatalf("missing shard 1 state")
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Append a raw, valid-CRC batch containing the malformed RecTermBarrier directly to wal-00000001.seg.
			badRec := Record{
				Type:    RecTermBarrier,
				ShardID: 1,
				Term:    tc.term,
				LSN:     firstLSN + 1,
				Payload: tc.payload,
			}
			badRec.PrefixHash = NextPrefixHash(st.PrefixHash, badRec.Term, badRec.LSN, badRec.Type, badRec.Payload)
			var scratch batchEncoderScratch
			frame, _, _, err := encodeBatchFrameWithScratch(1, []Record{badRec}, false, &scratch)
			if err != nil {
				t.Fatalf("encodeBatchFrameWithScratch: %v", err)
			}

			f, err := fs.Open("wal-00000001.seg")
			if err != nil {
				t.Fatalf("Open seg: %v", err)
			}
			sz, err := f.Size()
			if err != nil {
				t.Fatalf("Size: %v", err)
			}
			if _, err := f.Pwrite(frame, sz); err != nil {
				t.Fatalf("Pwrite: %v", err)
			}
			if err := f.Fdatasync(); err != nil {
				t.Fatalf("Fdatasync: %v", err)
			}
			_ = f.Close()

			if _, err := Open(fs, WithClock(clk), WithLZ4(false)); !errors.Is(err, ErrCorruptSegment) {
				t.Fatalf("Open with malformed RecTermBarrier (%s): got %v, want ErrCorruptSegment", tc.name, err)
			}
		})
	}
}

func TestCheckpointDecodeRejectsNonZeroReserved(t *testing.T) {
	buf := encodeCheckpoint([]checkpointEntry{{ShardID: 1, LSN: 5}})
	binary.LittleEndian.PutUint16(buf[6:8], 1)
	crcOff := len(buf) - checkpointCRCSize
	binary.LittleEndian.PutUint32(buf[crcOff:], crc32.Checksum(buf[:crcOff], crc32cTable))
	if _, ok := decodeCheckpoint(buf); ok {
		t.Fatalf("decodeCheckpoint accepted non-zero Reserved bytes")
	}
}

// TestShardResetClampsCommitAtomicallyInLeadFlush verifies deterministically
// that RecShardReset and RecShardTruncate clamp w.committed,
// w.persistedCommitted, and w.active.committed inside leadFlushLocked as soon
// as the record becomes durable — before clampCkptAndCommittedLocked runs — so
// a subsequent flush for another shard cannot piggyback the pre-reset commit
// point physically after the reset record.
func TestShardResetClampsCommitAtomicallyInLeadFlush(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recType  RecordType
		resetLSN uint64
		sealed   bool
	}{
		{name: "reset_to_zero_active", recType: RecShardReset, resetLSN: 0, sealed: false},
		{name: "reset_to_zero_sealed", recType: RecShardReset, resetLSN: 0, sealed: true},
		{name: "reset_to_nonzero_active", recType: RecShardReset, resetLSN: 5, sealed: false},
		{name: "reset_to_nonzero_sealed", recType: RecShardReset, resetLSN: 5, sealed: true},
		{name: "truncate_active", recType: RecShardTruncate, resetLSN: 5, sealed: false},
		{name: "truncate_sealed", recType: RecShardTruncate, resetLSN: 5, sealed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(7720))
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			var hashAt5 uint64
			for i := 1; i <= 10; i++ {
				if _, err := w.Append(Record{
					Type:    RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: []byte("pre"),
				}); err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
				if i == 5 {
					st, _ := w.ShardState(1)
					hashAt5 = st.PrefixHash
				}
			}
			// Record an unpersisted commit watermark at 10 (persistedCommitted is 0).
			w.RecordCommittedLSN(1, 10)
			if got := w.CommittedLSN(1); got != 10 {
				t.Fatalf("CommittedLSN(1) = %d, want 10", got)
			}
			if got := w.PersistedCommittedLSN(1); got != 0 {
				t.Fatalf("PersistedCommittedLSN(1) = %d, want 0", got)
			}

			// Flush ONLY the reset/truncate record via AppendStaged + WaitDurable,
			// stopping BEFORE clampCkptAndCommittedLocked would run.
			hash := uint64(0)
			term := uint64(2)
			if tc.recType == RecShardTruncate {
				term = 1
				hash = hashAt5
			} else if tc.resetLSN > 0 {
				hash = 0xCAFE
			}
			rec := Record{
				Type:       tc.recType,
				ShardID:    1,
				Term:       term,
				LSN:        tc.resetLSN,
				PrefixHash: hash,
			}
			sa, err := w.appendStagedWithPrecomputed(&rec, true, false, false, true, nil, nil, 0, false, nil)
			if err != nil {
				t.Fatalf("AppendStaged(%v): %v", tc.recType, err)
			}
			if err := w.WaitDurable(sa); err != nil {
				t.Fatalf("WaitDurable: %v", err)
			}

			// Immediately after WaitDurable, committed and persistedCommitted must
			// already be clamped to <= resetLSN and resetGen incremented.
			if got := w.CommittedLSN(1); got != tc.resetLSN {
				t.Fatalf("CommittedLSN(1) right after WaitDurable = %d, want %d", got, tc.resetLSN)
			}
			if got := w.PersistedCommittedLSN(1); got > tc.resetLSN {
				t.Fatalf("PersistedCommittedLSN(1) right after WaitDurable = %d, want <= %d", got, tc.resetLSN)
			}
			if got := w.ShardResetGen(1); got != 1 {
				t.Fatalf("ShardResetGen(1) right after WaitDurable = %d, want 1", got)
			}

			// Now flush a batch for another shard (shard 2) BEFORE any wal.ckpt update.
			if _, err := w.Append(Record{
				Type:    RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: []byte("other-shard"),
			}); err != nil {
				t.Fatalf("Append shard 2: %v", err)
			}
			if tc.sealed {
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("SealActiveSegment: %v", err)
				}
				if _, err := w.Append(Record{
					Type:    RecSaveStep,
					ShardID: 2,
					Term:    1,
					Payload: []byte("other-shard-seg2"),
				}); err != nil {
					t.Fatalf("Append shard 2 seg2: %v", err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = w2.Close() }()

			if got := w2.CommittedLSN(1); got != tc.resetLSN {
				t.Fatalf("reopened CommittedLSN(1) = %d, want %d", got, tc.resetLSN)
			}
			if got := w2.PersistedCommittedLSN(1); got != tc.resetLSN {
				t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want %d", got, tc.resetLSN)
			}
			if st, ok := w2.ShardState(1); !ok || st.DurableLSN != tc.resetLSN {
				t.Fatalf("reopened ShardState(1) = (%+v, %v), want DurableLSN=%d", st, ok, tc.resetLSN)
			}
		})
	}
}

// TestOpenClampsStaleBatchAndFooterCommitsAfterShardReset verifies recovery
// defense-in-depth: even if an on-disk batch frame or sealed segment footer
// physically after RecShardReset carries a stale pre-reset commit watermark for
// the reset shard, Open clamps it to the shard's post-reset durable LSN.
func TestOpenClampsStaleBatchAndFooterCommitsAfterShardReset(t *testing.T) {
	for _, resetLSN := range []uint64{0, 5} {
		t.Run("active_and_sealed_stale_batch_commit", func(t *testing.T) {
			for _, sealAfter := range []bool{false, true} {
				fs := sim.NewSimFS(sim.NewRand(7730 + resetLSN))
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
				w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				for i := 1; i <= 10; i++ {
					if _, err := w.Append(Record{
						Type:    RecSaveStep,
						ShardID: 1,
						Term:    1,
						Payload: []byte("pre"),
					}); err != nil {
						t.Fatalf("Append s1 %d: %v", i, err)
					}
				}
				if err := w.AppendShardReset(1, 2, resetLSN, 0xCAFE); err != nil {
					t.Fatalf("AppendShardReset(%d): %v", resetLSN, err)
				}
				if _, err := w.Append(Record{
					Type:    RecSaveStep,
					ShardID: 2,
					Term:    1,
					Payload: []byte("s2-1"),
				}); err != nil {
					t.Fatalf("Append s2-1: %v", err)
				}
				s2St, _ := w.ShardState(2)
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				// Directly append a valid-CRC batch for shard 2 carrying a stale
				// pre-reset commit entry (shard 1, LSN 10) physically AFTER RecShardReset.
				rec2 := Record{
					Type:    RecSaveStep,
					ShardID: 2,
					Term:    1,
					LSN:     s2St.DurableLSN + 1,
					Payload: []byte("s2-2-with-stale-commit"),
				}
				rec2.PrefixHash = NextPrefixHash(s2St.PrefixHash, rec2.Term, rec2.LSN, rec2.Type, rec2.Payload)
				var scratch batchEncoderScratch
				frame, _, _, err := encodeBatchFrameFullWithScratch(
					1,
					[]Record{rec2},
					[]checkpointEntry{{ShardID: 1, LSN: 10}},
					false,
					true,
					&scratch,
				)
				if err != nil {
					t.Fatalf("encodeBatchFrameFullWithScratch: %v", err)
				}

				f, err := fs.Open("wal-00000001.seg")
				if err != nil {
					t.Fatalf("Open seg: %v", err)
				}
				sz, err := f.Size()
				if err != nil {
					t.Fatalf("Size: %v", err)
				}
				if _, err := f.Pwrite(frame, sz); err != nil {
					t.Fatalf("Pwrite: %v", err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync: %v", err)
				}
				_ = f.Close()

				w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
				if err != nil {
					t.Fatalf("Open active with stale commit: %v", err)
				}
				if got := w2.CommittedLSN(1); got != resetLSN {
					t.Fatalf("active reopen CommittedLSN(1) = %d, want %d", got, resetLSN)
				}
				if got := w2.PersistedCommittedLSN(1); got != resetLSN {
					t.Fatalf("active reopen PersistedCommittedLSN(1) = %d, want %d", got, resetLSN)
				}
				if sealAfter {
					if err := w2.SealActiveSegment(); err != nil {
						t.Fatalf("SealActiveSegment: %v", err)
					}
					if err := w2.Close(); err != nil {
						t.Fatalf("Close w2: %v", err)
					}
					// Reopen the sealed segment (exercises recoverSealedSegmentWithReset).
					w3, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
					if err != nil {
						t.Fatalf("Open sealed with stale commit: %v", err)
					}
					if got := w3.CommittedLSN(1); got != resetLSN {
						t.Fatalf("sealed reopen CommittedLSN(1) = %d, want %d", got, resetLSN)
					}
					if got := w3.PersistedCommittedLSN(1); got != resetLSN {
						t.Fatalf("sealed reopen PersistedCommittedLSN(1) = %d, want %d", got, resetLSN)
					}
					_ = w3.Close()
				} else {
					_ = w2.Close()
				}
			}
		})
	}

	t.Run("subsequent_sealed_footer_stale_commit_after_reset", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(7740))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		for i := 1; i <= 10; i++ {
			if _, err := w.Append(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: []byte("pre"),
			}); err != nil {
				t.Fatalf("Append s1 %d: %v", i, err)
			}
		}
		if err := w.AppendShardReset(1, 2, 0, 0); err != nil {
			t.Fatalf("AppendShardReset(0): %v", err)
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment seg 1: %v", err)
		}
		if _, err := w.Append(Record{
			Type:    RecSaveStep,
			ShardID: 2,
			Term:    1,
			Payload: []byte("s2-seg2"),
		}); err != nil {
			t.Fatalf("Append s2 seg 2: %v", err)
		}
		// Inject a stale commit entry into seg 2's active.committed right before
		// sealing so seg 2's sealed footer carries (shard 1, LSN 10) without
		// HasShardReset.
		w.mu.Lock()
		w.commitMu.Lock()
		if w.active.committed == nil {
			w.active.committed = make(map[uint32]uint64)
		}
		w.active.committed[1] = 10
		w.commitMu.Unlock()
		w.mu.Unlock()
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment seg 2: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithLZ4(false))
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = w2.Close() }()

		if got := w2.CommittedLSN(1); got != 0 {
			t.Fatalf("reopened CommittedLSN(1) = %d, want 0", got)
		}
		if got := w2.PersistedCommittedLSN(1); got != 0 {
			t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 0", got)
		}
	})
}

func TestNextPrefixHashMatchesPrecomputed(t *testing.T) {
	rng := sim.NewRand(9101)
	sizes := []int{0, 512, 4096, 4097, 8 << 20}

	// Ensure nil and empty non-nil slices produce identical hashes.
	nilHash := NextPrefixHash(0x1234, 7, 1, RecSaveStep, nil)
	emptyHash := NextPrefixHash(0x1234, 7, 1, RecSaveStep, []byte{})
	if nilHash != emptyHash {
		t.Fatalf("nil vs empty hash mismatch: 0x%x != 0x%x", nilHash, emptyHash)
	}

	var prev uint64 = 0xfeedfacecafebeef
	for i, sz := range sizes {
		var payload []byte
		if sz > 0 {
			payload = rng.Bytes(sz)
		}
		term := uint64(i + 1)
		lsn := uint64(i + 10)
		recType := RecSaveStep
		got := NextPrefixHash(prev, term, lsn, recType, payload)
		want := nextPrefixHashWithPayloadHash(prev, term, lsn, recType, xxhash.Sum64(payload))
		if got != want {
			t.Fatalf("size=%d: NextPrefixHash=0x%x, nextPrefixHashWithPayloadHash=0x%x", sz, got, want)
		}
		prev = got
	}
}

func TestWALConcurrentLargeAndSmallAppendStagedArenaBounded(t *testing.T) {
	rng := sim.NewRand(9102)
	fs := sim.NewSimFS(rng)
	clk := sim.NewSimClock(time.Time{})

	w, err := Open(fs,
		WithClock(clk),
		WithPerShardLSN(true),
		WithWALDelay(0),
		WithSegmentBytes(64<<20),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	const (
		largeSize  = 8 << 20
		smallSize  = 512
		largeCount = 4
		smallCount = 64
	)

	// Pre-build deterministic payloads for each shard so verification is exact.
	largePayloads := make([][]byte, largeCount)
	for i := range largePayloads {
		buf := make([]byte, largeSize)
		for off := 0; off < len(buf); off += 4096 {
			binary.LittleEndian.PutUint64(buf[off:off+8], uint64(i+1)<<32|uint64(off))
		}
		buf[len(buf)-1] = byte(i + 1)
		largePayloads[i] = buf
	}
	smallPayloads := make([][]byte, smallCount)
	for i := range smallPayloads {
		buf := make([]byte, smallSize)
		binary.LittleEndian.PutUint64(buf[0:8], uint64(0xA000+i))
		buf[len(buf)-1] = byte(i)
		smallPayloads[i] = buf
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 3)

	// Worker 1: 8 MiB AppendStaged on shard 1, mutating caller buffer right after staging.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var expectedHash uint64
		for i := 0; i < largeCount; i++ {
			callerBuf := bytes.Clone(largePayloads[i])
			sa, err := w.AppendStaged(Record{
				Type:    RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: callerBuf,
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("shard 1 AppendStaged %d: %w", i, err)
				return
			}
			// Immediately clobber caller's slice to verify off-lock clone isolation.
			callerBuf[0] ^= 0xFF
			callerBuf[len(callerBuf)-1] ^= 0xFF

			expectedHash = NextPrefixHash(expectedHash, 1, sa.LSN, RecSaveStep, largePayloads[i])
			if sa.PrefixHash != expectedHash {
				errCh <- fmt.Errorf("shard 1 lsn %d PrefixHash=0x%x want 0x%x", sa.LSN, sa.PrefixHash, expectedHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("shard 1 WaitDurable %d: %w", i, err)
				return
			}
		}
	}()

	// Worker 2: 512 B AppendStaged on shard 2, mutating caller buffer right after staging.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var expectedHash uint64
		for i := 0; i < smallCount; i++ {
			callerBuf := bytes.Clone(smallPayloads[i])
			sa, err := w.AppendStaged(Record{
				Type:    RecSaveStep,
				ShardID: 2,
				Term:    1,
				Payload: callerBuf,
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("shard 2 AppendStaged %d: %w", i, err)
				return
			}
			callerBuf[0] ^= 0xFF
			callerBuf[len(callerBuf)-1] ^= 0xFF

			expectedHash = NextPrefixHash(expectedHash, 1, sa.LSN, RecSaveStep, smallPayloads[i])
			if sa.PrefixHash != expectedHash {
				errCh <- fmt.Errorf("shard 2 lsn %d PrefixHash=0x%x want 0x%x", sa.LSN, sa.PrefixHash, expectedHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("shard 2 WaitDurable %d: %w", i, err)
				return
			}
		}
	}()

	// Worker 3: mixed AppendBatchStaged (8 MiB + 512 B) on shard 3.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var expectedHash uint64
		for i := 0; i < 2; i++ {
			b0 := bytes.Clone(largePayloads[i])
			b1 := bytes.Clone(smallPayloads[i])
			sa, err := w.AppendBatchStaged([]Record{
				{Type: RecSaveStep, ShardID: 3, Term: 1, Payload: b0},
				{Type: RecSaveStep, ShardID: 3, Term: 1, Payload: b1},
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("shard 3 AppendBatchStaged %d: %w", i, err)
				return
			}
			b0[0] ^= 0xFF
			b1[0] ^= 0xFF

			expectedHash = NextPrefixHash(expectedHash, 1, sa.LSN-1, RecSaveStep, largePayloads[i])
			expectedHash = NextPrefixHash(expectedHash, 1, sa.LSN, RecSaveStep, smallPayloads[i])
			if sa.PrefixHash != expectedHash {
				errCh <- fmt.Errorf("shard 3 lsn %d PrefixHash=0x%x want 0x%x", sa.LSN, sa.PrefixHash, expectedHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("shard 3 WaitDurable %d: %w", i, err)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	w.mu.RLock()
	pendingCap := cap(w.pendingArena)
	recycleCap := cap(w.recycleArena)
	w.mu.RUnlock()
	if pendingCap > walScratchMaxCap {
		t.Fatalf("cap(w.pendingArena) = %d, exceeds walScratchMaxCap (%d)", pendingCap, walScratchMaxCap)
	}
	if recycleCap > walScratchMaxCap {
		t.Fatalf("cap(w.recycleArena) = %d, exceeds walScratchMaxCap (%d)", recycleCap, walScratchMaxCap)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := Open(fs,
		WithClock(clk),
		WithPerShardLSN(true),
		WithSegmentBytes(64<<20),
	)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	verifyShard := func(shardID uint32, wantPayloads [][]byte) {
		t.Helper()
		var got []Record
		if err := w2.ReplayShard(shardID, 1, func(r Record) error {
			got = append(got, r)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(%d): %v", shardID, err)
		}
		if len(got) != len(wantPayloads) {
			t.Fatalf("shard %d replayed %d records, want %d", shardID, len(got), len(wantPayloads))
		}
		var prevHash uint64
		for i, r := range got {
			if r.LSN != uint64(i+1) {
				t.Fatalf("shard %d rec %d LSN=%d, want %d", shardID, i, r.LSN, i+1)
			}
			if !bytes.Equal(r.Payload, wantPayloads[i]) {
				t.Fatalf("shard %d rec %d payload mismatch (len got=%d want=%d)", shardID, i, len(r.Payload), len(wantPayloads[i]))
			}
			wantHash := NextPrefixHash(prevHash, r.Term, r.LSN, r.Type, r.Payload)
			if r.PrefixHash != wantHash {
				t.Fatalf("shard %d rec %d PrefixHash=0x%x want 0x%x", shardID, i, r.PrefixHash, wantHash)
			}
			prevHash = wantHash
		}
		st, ok := w2.ShardStateByID(shardID)
		if !ok || st.DurableLSN != uint64(len(wantPayloads)) || st.PrefixHash != prevHash {
			t.Fatalf("shard %d ShardState=%+v ok=%v, want LSN=%d PrefixHash=0x%x", shardID, st, ok, len(wantPayloads), prevHash)
		}
	}

	verifyShard(1, largePayloads)
	verifyShard(2, smallPayloads)
	verifyShard(3, [][]byte{largePayloads[0], smallPayloads[0], largePayloads[1], smallPayloads[1]})
}

func TestWALAdaptiveLZ4MinBatchThreshold(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9103))
	clk := sim.NewSimClock(time.Time{})

	w, err := Open(fs, WithClock(clk), WithLZ4(true), WithWALDelay(0))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Tiny highly-compressible record below minLZ4BatchBytes skips LZ4.
	tiny := bytes.Repeat([]byte("a"), 64)
	if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: tiny}); err != nil {
		t.Fatalf("Append tiny: %v", err)
	}
	if st := w.Stats(); st.LZ4Batches != 0 {
		t.Fatalf("tiny batch (< %d B) used LZ4: LZ4Batches=%d, want 0", minLZ4BatchBytes, st.LZ4Batches)
	}

	// Compressible record >= minLZ4BatchBytes activates LZ4.
	big := bytes.Repeat([]byte("a"), minLZ4BatchBytes)
	if _, err := w.Append(Record{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: big}); err != nil {
		t.Fatalf("Append big: %v", err)
	}
	if st := w.Stats(); st.LZ4Batches != 1 {
		t.Fatalf("batch >= %d B did not activate LZ4: LZ4Batches=%d, want 1", minLZ4BatchBytes, st.LZ4Batches)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	w2, err := Open(fs, WithClock(clk), WithLZ4(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	var got [][]byte
	if err := w2.Replay(1, func(r Record) error {
		got = append(got, r.Payload)
		return nil
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(got) != 2 || !bytes.Equal(got[0], tiny) || !bytes.Equal(got[1], big) {
		t.Fatalf("replay mismatch after adaptive LZ4 threshold")
	}
}

func TestWALStagingRollbackRewindsPendingArena(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9104))
	clk := sim.NewSimClock(time.Time{})

	w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithWALDelay(time.Hour))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Seed one valid small staged record in w.pendingArena.
	if _, err := w.AppendStaged(Record{
		Type:    RecSaveStep,
		ShardID: 1,
		Term:    2,
		Payload: bytes.Repeat([]byte("s"), 128),
	}, false); err != nil {
		t.Fatalf("seed AppendStaged: %v", err)
	}

	w.mu.RLock()
	arenaLenAfterSeed := len(w.pendingArena)
	w.mu.RUnlock()
	if arenaLenAfterSeed != 128 {
		t.Fatalf("arenaLenAfterSeed = %d, want 128", arenaLenAfterSeed)
	}

	// Single AppendStaged with wrong PrefixHash must rewind w.pendingArena.
	if _, err := w.AppendStaged(Record{
		Type:       RecSaveStep,
		ShardID:    1,
		Term:       2,
		PrefixHash: 0xDEAD,
		Payload:    bytes.Repeat([]byte("x"), 256),
	}, false); !errors.Is(err, ErrPrefixHashMismatch) {
		t.Fatalf("AppendStaged bad hash err=%v, want ErrPrefixHashMismatch", err)
	}
	w.mu.RLock()
	arenaLenAfterBadSingle := len(w.pendingArena)
	w.mu.RUnlock()
	if arenaLenAfterBadSingle != arenaLenAfterSeed {
		t.Fatalf("pendingArena leaked after failed AppendStaged: got %d, want %d", arenaLenAfterBadSingle, arenaLenAfterSeed)
	}

	// Mixed AppendBatchStaged (large + small + invalid stale term) must rewind w.pendingArena.
	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: bytes.Repeat([]byte("L"), walInlineArenaThreshold+64)},
		{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: bytes.Repeat([]byte("m"), 200)},
		{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("stale")},
	}, false); !errors.Is(err, ErrStaleTerm) {
		t.Fatalf("AppendBatchStaged stale term err=%v, want ErrStaleTerm", err)
	}
	w.mu.RLock()
	arenaLenAfterBadBatch := len(w.pendingArena)
	w.mu.RUnlock()
	if arenaLenAfterBadBatch != arenaLenAfterSeed {
		t.Fatalf("pendingArena leaked after failed AppendBatchStaged: got %d, want %d", arenaLenAfterBadBatch, arenaLenAfterSeed)
	}
}

func TestWALBufPoolClasses(t *testing.T) {
	cases := []struct {
		size      int
		wantClass int
		wantCap   int
	}{
		{-1, -1, 0},
		{0, -1, 0},
		{1, 0, 8 << 10},
		{walInlineArenaThreshold + 1, 0, 8 << 10},
		{8 << 10, 0, 8 << 10},
		{(8 << 10) + 1, 1, 16 << 10},
		{16 << 10, 1, 16 << 10},
		{32 << 10, 2, 32 << 10},
		{64 << 10, 3, 64 << 10},
		{(64 << 10) + 1, 4, 128 << 10},
		{128 << 10, 4, 128 << 10},
		{256 << 10, 5, 256 << 10},
		{512 << 10, 6, 512 << 10},
		{1 << 20, 7, 1 << 20},
		{2 << 20, 8, 2 << 20},
		{4 << 20, 9, 4 << 20},
		{8 << 20, 10, 8 << 20},
		{(8 << 20) + 44, 11, 16 << 20},
		{16 << 20, 11, 16 << 20},
		{(16 << 20) + 1, -1, 0},
	}
	for _, tc := range cases {
		got := walBufPoolClass(tc.size)
		if got != tc.wantClass {
			t.Fatalf("walBufPoolClass(%d) = %d, want %d", tc.size, got, tc.wantClass)
		}
		if tc.wantClass >= 0 {
			bp := getWALBuf(tc.size)
			if bp == nil {
				t.Fatalf("getWALBuf(%d) = nil, want cap %d", tc.size, tc.wantCap)
			}
			if cap(*bp) != tc.wantCap || len(*bp) != tc.wantCap {
				t.Fatalf("getWALBuf(%d) len=%d cap=%d, want %d", tc.size, len(*bp), cap(*bp), tc.wantCap)
			}
			putWALBuf(bp)
		} else if bp := getWALBuf(tc.size); bp != nil {
			t.Fatalf("getWALBuf(%d) = non-nil, want nil", tc.size)
		}
	}

	// Verify > 16 MiB falls back to bytes.Clone with a nil pool handle.
	huge := bytes.Repeat([]byte{0x5A}, walPoolMaxBytes+64)
	cloned, handle := cloneLargePayload(huge)
	if handle != nil {
		t.Fatalf("cloneLargePayload(>16MiB) returned non-nil handle")
	}
	if len(cloned) != len(huge) || !bytes.Equal(cloned, huge) {
		t.Fatalf("cloneLargePayload(>16MiB) content mismatch")
	}
	huge[0] ^= 0xFF
	if cloned[0] != 0x5A {
		t.Fatalf("cloneLargePayload(>16MiB) aliased caller buffer")
	}
}

func TestWALPooledLargePayloadsConcurrentMutateNoAliasing(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9201))
	clk := sim.NewSimClock(time.Time{})

	w, err := Open(fs,
		WithClock(clk),
		WithPerShardLSN(true),
		WithWALDelay(0),
		WithLZ4(true),
		WithSegmentBytes(32<<20),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	makePattern := func(size int, seed byte) []byte {
		b := make([]byte, size)
		for i := range b {
			b[i] = seed ^ byte(i*31+i>>8)
		}
		return b
	}

	const (
		iters64K  = 16
		iters8M   = 3
		iters512B = 32
	)
	expected := map[uint32][][]byte{
		1: make([][]byte, 0, iters64K),
		2: make([][]byte, 0, iters8M),
		3: make([][]byte, 0, iters512B),
		4: make([][]byte, 0, iters64K*2),
		5: make([][]byte, 0, iters8M*2),
	}
	for i := 0; i < iters64K; i++ {
		expected[1] = append(expected[1], makePattern(64<<10, byte(0x10+i)))
	}
	for i := 0; i < iters8M; i++ {
		expected[2] = append(expected[2], makePattern(8<<20, byte(0x40+i)))
	}
	for i := 0; i < iters512B; i++ {
		expected[3] = append(expected[3], makePattern(512, byte(0x70+i)))
	}
	for i := 0; i < iters64K; i++ {
		expected[4] = append(expected[4], makePattern(64<<10, byte(0x90+i)))
		expected[4] = append(expected[4], makePattern(512, byte(0xB0+i)))
	}
	for i := 0; i < iters8M; i++ {
		expected[5] = append(expected[5], makePattern(8<<20, byte(0xD0+i)))
		expected[5] = append(expected[5], makePattern(512, byte(0xE0+i)))
	}

	errCh := make(chan error, 5)
	var wg sync.WaitGroup
	runSingle := func(shardID uint32, payloads [][]byte) {
		defer wg.Done()
		var prevHash uint64
		for i, want := range payloads {
			buf := bytes.Clone(want)
			sa, err := w.AppendStaged(Record{
				Type:    RecSaveStep,
				ShardID: shardID,
				Term:    1,
				Payload: buf,
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("shard %d iter %d AppendStaged: %w", shardID, i, err)
				return
			}
			// Mutate input immediately before WaitDurable to catch aliasing.
			buf[0] ^= 0xFF
			buf[len(buf)/2] ^= 0xFF
			buf[len(buf)-1] ^= 0xFF

			prevHash = NextPrefixHash(prevHash, 1, sa.LSN, RecSaveStep, want)
			if sa.PrefixHash != prevHash {
				errCh <- fmt.Errorf("shard %d iter %d PrefixHash=0x%x want 0x%x", shardID, i, sa.PrefixHash, prevHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("shard %d iter %d WaitDurable: %w", shardID, i, err)
				return
			}
		}
	}
	runPairBatch := func(shardID uint32, payloads [][]byte) {
		defer wg.Done()
		var prevHash uint64
		for i := 0; i < len(payloads); i += 2 {
			b0 := bytes.Clone(payloads[i])
			b1 := bytes.Clone(payloads[i+1])
			sa, err := w.AppendBatchStaged([]Record{
				{Type: RecSaveStep, ShardID: shardID, Term: 1, Payload: b0},
				{Type: RecSaveStep, ShardID: shardID, Term: 1, Payload: b1},
			}, false)
			if err != nil {
				errCh <- fmt.Errorf("shard %d batch %d AppendBatchStaged: %w", shardID, i/2, err)
				return
			}
			b0[0] ^= 0xFF
			b0[len(b0)-1] ^= 0xFF
			b1[0] ^= 0xFF
			b1[len(b1)-1] ^= 0xFF

			prevHash = NextPrefixHash(prevHash, 1, sa.LSN-1, RecSaveStep, payloads[i])
			prevHash = NextPrefixHash(prevHash, 1, sa.LSN, RecSaveStep, payloads[i+1])
			if sa.PrefixHash != prevHash {
				errCh <- fmt.Errorf("shard %d batch %d PrefixHash=0x%x want 0x%x", shardID, i/2, sa.PrefixHash, prevHash)
				return
			}
			if err := w.WaitDurable(sa); err != nil {
				errCh <- fmt.Errorf("shard %d batch %d WaitDurable: %w", shardID, i/2, err)
				return
			}
		}
	}

	wg.Add(5)
	go runSingle(1, expected[1])
	go runSingle(2, expected[2])
	go runSingle(3, expected[3])
	go runPairBatch(4, expected[4])
	go runPairBatch(5, expected[5])
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	w.mu.RLock()
	pendingPooledLen := len(w.pendingPooled)
	rawPool := w.encScratch.rawBufPool
	framePool := w.encScratch.frameBufPool
	pendingArenaCap := cap(w.pendingArena)
	recycleArenaCap := cap(w.recycleArena)
	w.mu.RUnlock()
	if pendingPooledLen != 0 {
		t.Fatalf("len(w.pendingPooled) = %d after durable flush, want 0", pendingPooledLen)
	}
	if rawPool != nil || framePool != nil {
		t.Fatalf("encScratch retained pooled buffers after flush: raw=%v frame=%v", rawPool != nil, framePool != nil)
	}
	if pendingArenaCap > walScratchMaxCap || recycleArenaCap > walScratchMaxCap {
		t.Fatalf("arena cap exceeded walScratchMaxCap: pending=%d recycle=%d", pendingArenaCap, recycleArenaCap)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(32<<20))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()

	for shardID, wantPayloads := range expected {
		var got []Record
		if err := w2.ReplayShard(shardID, 1, func(r Record) error {
			got = append(got, r)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard(%d): %v", shardID, err)
		}
		if len(got) != len(wantPayloads) {
			t.Fatalf("shard %d replayed %d records, want %d", shardID, len(got), len(wantPayloads))
		}
		var prevHash uint64
		for i, r := range got {
			if !bytes.Equal(r.Payload, wantPayloads[i]) {
				t.Fatalf("shard %d rec %d payload corrupted (len got=%d want=%d)", shardID, i, len(r.Payload), len(wantPayloads[i]))
			}
			wantHash := NextPrefixHash(prevHash, r.Term, r.LSN, r.Type, r.Payload)
			if r.PrefixHash != wantHash {
				t.Fatalf("shard %d rec %d PrefixHash=0x%x want 0x%x", shardID, i, r.PrefixHash, wantHash)
			}
			prevHash = wantHash
		}
	}
}

func TestWALPooledLargePayloadsErrorPathsReleaseCleanly(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(9202))
	clk := sim.NewSimClock(time.Time{})

	w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithWALDelay(time.Hour))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	large64K := bytes.Repeat([]byte{0x33}, 64<<10)
	// Seed one valid large staged record (term=2, lsn=1).
	if _, err := w.AppendStaged(Record{
		Type:    RecSaveStep,
		ShardID: 1,
		Term:    2,
		LSN:     1,
		Payload: large64K,
	}, false); err != nil {
		t.Fatalf("seed AppendStaged: %v", err)
	}

	assertPendingPooled := func(want int, label string) {
		t.Helper()
		w.mu.RLock()
		got := len(w.pendingPooled)
		w.mu.RUnlock()
		if got != want {
			t.Fatalf("%s: len(w.pendingPooled) = %d, want %d", label, got, want)
		}
	}
	assertPendingPooled(1, "after seed")

	// 1. Non-monotonic LSN (single & batch).
	if _, err := w.AppendStaged(Record{
		Type: RecSaveStep, ShardID: 1, Term: 2, LSN: 1, Payload: large64K,
	}, false); !errors.Is(err, ErrNonMonotonicLSN) {
		t.Fatalf("single non-monotonic err=%v, want ErrNonMonotonicLSN", err)
	}
	assertPendingPooled(1, "after single non-monotonic")

	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 1, Term: 2, LSN: 2, Payload: large64K},
		{Type: RecSaveStep, ShardID: 1, Term: 2, LSN: 2, Payload: large64K},
	}, false); !errors.Is(err, ErrNonMonotonicLSN) {
		t.Fatalf("batch non-monotonic err=%v, want ErrNonMonotonicLSN", err)
	}
	assertPendingPooled(1, "after batch non-monotonic")

	// 2. Stale term (single & batch).
	if _, err := w.AppendStaged(Record{
		Type: RecSaveStep, ShardID: 1, Term: 1, LSN: 2, Payload: large64K,
	}, false); !errors.Is(err, ErrStaleTerm) {
		t.Fatalf("single stale term err=%v, want ErrStaleTerm", err)
	}
	assertPendingPooled(1, "after single stale term")

	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 2, Term: 2, Payload: large64K},
		{Type: RecSaveStep, ShardID: 1, Term: 1, Payload: large64K},
	}, false); !errors.Is(err, ErrStaleTerm) {
		t.Fatalf("batch stale term err=%v, want ErrStaleTerm", err)
	}
	assertPendingPooled(1, "after batch stale term")

	// 3. PrefixHash mismatch (single & batch).
	if _, err := w.AppendStaged(Record{
		Type: RecSaveStep, ShardID: 1, Term: 2, PrefixHash: 0xBAD, Payload: large64K,
	}, false); !errors.Is(err, ErrPrefixHashMismatch) {
		t.Fatalf("single bad hash err=%v, want ErrPrefixHashMismatch", err)
	}
	assertPendingPooled(1, "after single bad hash")

	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: large64K},
		{Type: RecSaveStep, ShardID: 1, Term: 2, PrefixHash: 0xBAD, Payload: large64K},
	}, false); !errors.Is(err, ErrPrefixHashMismatch) {
		t.Fatalf("batch bad hash err=%v, want ErrPrefixHashMismatch", err)
	}
	assertPendingPooled(1, "after batch bad hash")

	// 4. Invalid record (Type == 0) in single and batch.
	if _, err := w.AppendStaged(Record{
		Type: 0, ShardID: 1, Term: 2, Payload: large64K,
	}, false); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("single invalid err=%v, want ErrInvalidRecord", err)
	}
	assertPendingPooled(1, "after single invalid")

	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: large64K},
		{Type: 0, ShardID: 1, Term: 2, Payload: large64K},
	}, false); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("batch invalid err=%v, want ErrInvalidRecord", err)
	}
	assertPendingPooled(1, "after batch invalid")

	// 5. Halt with staged large record releases w.pendingPooled, and subsequent
	// calls return ErrWALHalted without leaking.
	w.mu.Lock()
	_ = w.haltLocked("write", errors.New("injected disk error"))
	w.mu.Unlock()
	assertPendingPooled(0, "after haltLocked")

	if _, err := w.AppendStaged(Record{
		Type: RecSaveStep, ShardID: 1, Term: 2, Payload: large64K,
	}, false); !errors.Is(err, ErrWALHalted) {
		t.Fatalf("single halted err=%v, want ErrWALHalted", err)
	}
	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: large64K},
		{Type: RecSaveStep, ShardID: 2, Term: 2, Payload: large64K},
	}, false); !errors.Is(err, ErrWALHalted) {
		t.Fatalf("batch halted err=%v, want ErrWALHalted", err)
	}

	// Close on halted WAL with pending records returns ErrWALHalted and does not
	// double-put already-released pooled buffers.
	if err := w.Close(); !errors.Is(err, ErrWALHalted) {
		t.Fatalf("Close halted err=%v, want ErrWALHalted", err)
	}

	// 6. Closed WAL returns ErrWALClosed cleanly for both single and batch.
	if _, err := w.AppendStaged(Record{
		Type: RecSaveStep, ShardID: 1, Term: 2, Payload: large64K,
	}, false); !errors.Is(err, ErrWALClosed) {
		t.Fatalf("single closed err=%v, want ErrWALClosed", err)
	}
	if _, err := w.AppendBatchStaged([]Record{
		{Type: RecSaveStep, ShardID: 1, Term: 2, Payload: large64K},
		{Type: RecSaveStep, ShardID: 2, Term: 2, Payload: large64K},
	}, false); !errors.Is(err, ErrWALClosed) {
		t.Fatalf("batch closed err=%v, want ErrWALClosed", err)
	}
}

func TestReclaimSpanMaxLSNZeroWithLaterTruncate(t *testing.T) {
	const shardID = 7
	spanZero := &ShardSpan{ShardID: shardID, MinLSN: 0, MaxLSN: 0}

	// A later RecShardTruncate with targetLSN > 0 preserves LSN 0, so the
	// LSN-0 span must remain visible (requiring safe > 0 to reclaim).
	truncKeepZero := map[uint32][]shardTruncateRule{
		shardID: {{segID: 2, targetLSN: 5}},
	}
	effMax, visible := reclaimSpanMax(1, spanZero, nil, truncKeepZero)
	if !visible || effMax != 0 {
		t.Fatalf("reclaimSpanMax(LSN-0, truncate=5) = (%d, %v), want (0, true)", effMax, visible)
	}

	// A later RecShardTruncate with targetLSN == 0 drops the span.
	truncDropZero := map[uint32][]shardTruncateRule{
		shardID: {{segID: 2, targetLSN: 0}},
	}
	effMax, visible = reclaimSpanMax(1, spanZero, nil, truncDropZero)
	if visible || effMax != 0 {
		t.Fatalf("reclaimSpanMax(LSN-0, truncate=0) = (%d, %v), want (0, false)", effMax, visible)
	}

	// A non-zero span is still clamped to targetLSN > 0 and dropped at targetLSN == 0.
	spanPos := &ShardSpan{ShardID: shardID, MinLSN: 1, MaxLSN: 10}
	effMax, visible = reclaimSpanMax(1, spanPos, nil, truncKeepZero)
	if !visible || effMax != 5 {
		t.Fatalf("reclaimSpanMax(1..10, truncate=5) = (%d, %v), want (5, true)", effMax, visible)
	}
	effMax, visible = reclaimSpanMax(1, spanPos, nil, truncDropZero)
	if visible || effMax != 0 {
		t.Fatalf("reclaimSpanMax(1..10, truncate=0) = (%d, %v), want (0, false)", effMax, visible)
	}
}
