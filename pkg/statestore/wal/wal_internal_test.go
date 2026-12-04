package wal

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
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
			sa, err := w.AppendStaged(Record{
				Type:       tc.recType,
				ShardID:    1,
				Term:       term,
				LSN:        tc.resetLSN,
				PrefixHash: hash,
			}, true)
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
