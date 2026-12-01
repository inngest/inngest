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
