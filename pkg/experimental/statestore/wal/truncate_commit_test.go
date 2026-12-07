package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// a truncate below a commit point that is recorded in memory but not yet
// persisted in wal.ckpt is refused.  it writes nothing, so a failing wal.ckpt
// write does not halt the WAL and the commit point stays.  a truncate to the
// recorded commit point is accepted and keeps it.
func TestTruncateBelowRecordedCommitRefused(t *testing.T) {
	fs := newCkptFaultFS(8711)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var hashAt35, hashAt38 uint64
	for i := 1; i <= 40; i++ {
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte(fmt.Sprintf("rec-%d", i)),
		}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		st, _ := w.ShardState(1)
		switch i {
		case 35:
			hashAt35 = st.PrefixHash
		case 38:
			hashAt38 = st.PrefixHash
		}
	}
	if err := w.PersistCommittedLSN(1, 30); err != nil {
		t.Fatalf("PersistCommittedLSN(30): %v", err)
	}
	w.RecordCommittedLSN(1, 38)
	staleBytes := readWALCkptBytes(t, fs.SimFS)

	// a write of wal.ckpt halts the WAL from here on.
	fs.mu.Lock()
	fs.failOpen = "wal.ckpt.tmp"
	fs.mu.Unlock()
	if err := w.AppendShardTruncate(1, 1, 35, hashAt35); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
		t.Fatalf("AppendShardTruncate(35) err = %v, want ErrTruncateBelowCommitted", err)
	}
	if got := w.CommittedLSN(1); got != 38 {
		t.Fatalf("CommittedLSN(1) after refused truncate(35) = %d, want 38", got)
	}
	if got := w.PersistedCommittedLSN(1); got != 30 {
		t.Fatalf("PersistedCommittedLSN(1) after refused truncate(35) = %d, want 30", got)
	}
	if st, _ := w.ShardState(1); st.DurableLSN != 40 {
		t.Fatalf("DurableLSN after refused truncate(35) = %d, want 40", st.DurableLSN)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush after refused truncate(35): %v", err)
	}
	if !bytes.Equal(readWALCkptBytes(t, fs.SimFS), staleBytes) {
		t.Fatalf("refused truncate(35) rewrote wal.ckpt")
	}

	if err := w.AppendShardTruncate(1, 1, 38, hashAt38); err != nil {
		t.Fatalf("AppendShardTruncate(38): %v", err)
	}
	if got := w.CommittedLSN(1); got != 38 {
		t.Fatalf("CommittedLSN(1) after truncate(38) = %d, want 38", got)
	}
	fs.mu.Lock()
	fs.failOpen = ""
	fs.mu.Unlock()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w2, err := wal.Open(fs.SimFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = w2.Close() }()
	if st, _ := w2.ShardState(1); st.DurableLSN != 38 {
		t.Fatalf("reopened DurableLSN = %d, want 38", st.DurableLSN)
	}
	if got := w2.PersistedCommittedLSN(1); got < 30 || got > 38 {
		t.Fatalf("reopened PersistedCommittedLSN(1) = %d, want 30..38", got)
	}
}

func TestAppendBatchTruncateGlobalLSN(t *testing.T) {
	t.Run("explicit_and_auto_lsn_after_truncate_in_same_batch", func(t *testing.T) {
		for idx, sealBeforeReopen := range []bool{false, true} {
			name := "unsealed"
			if sealBeforeReopen {
				name = "sealed"
			}
			t.Run(name, func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(uint64(9401 + idx)))
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
				w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(false))
				if err != nil {
					t.Fatalf("Open: %v", err)
				}

				var hashAt5 uint64
				for i := 1; i <= 10; i++ {
					lsn, err := w.Append(wal.Record{
						Type:    wal.RecKVOp,
						ShardID: 1,
						Term:    1,
						Payload: []byte(fmt.Sprintf("orig-%d", i)),
					})
					if err != nil {
						t.Fatalf("Append %d: %v", i, err)
					}
					if lsn != uint64(i) {
						t.Fatalf("Append %d got LSN %d", i, lsn)
					}
					if i == 5 {
						st, _ := w.ShardState(1)
						hashAt5 = st.PrefixHash
					}
				}

				// Batch containing [RecShardTruncate(5), RecKVOp(6)] must succeed
				// in global-LSN mode rather than failing with ErrNonMonotonicLSN.
				lastLSN, err := w.AppendBatch([]wal.Record{
					{
						Type:       wal.RecShardTruncate,
						ShardID:    1,
						Term:       1,
						LSN:        5,
						PrefixHash: hashAt5,
					},
					{
						Type:    wal.RecKVOp,
						ShardID: 1,
						Term:    1,
						LSN:     6,
						Payload: []byte("new-6"),
					},
				})
				if err != nil {
					t.Fatalf("AppendBatch([Truncate(5), KVOp(6)]): %v", err)
				}
				if lastLSN != 6 || w.StagedLSN() != 6 || w.DurableLSN() != 6 || w.ShardDurableLSN(1) != 6 {
					t.Fatalf("after batch truncate+6: last=%d staged=%d durable=%d shard=%d, want all 6",
						lastLSN, w.StagedLSN(), w.DurableLSN(), w.ShardDurableLSN(1))
				}

				// Auto-assigned LSN (0) after RecShardTruncate(5) in the same batch
				// must also assign LSN 6 cleanly.
				if _, err := w.Append(wal.Record{
					Type:    wal.RecKVOp,
					ShardID: 1,
					Term:    1,
					Payload: []byte("extra-7"),
				}); err != nil {
					t.Fatalf("Append extra-7: %v", err)
				}
				lastLSN, err = w.AppendBatch([]wal.Record{
					{
						Type:       wal.RecShardTruncate,
						ShardID:    1,
						Term:       1,
						LSN:        5,
						PrefixHash: hashAt5,
					},
					{
						Type:    wal.RecKVOp,
						ShardID: 1,
						Term:    1,
						LSN:     0,
						Payload: []byte("auto-6"),
					},
				})
				if err != nil {
					t.Fatalf("AppendBatch([Truncate(5), KVOp(auto)]): %v", err)
				}
				if lastLSN != 6 || w.StagedLSN() != 6 || w.DurableLSN() != 6 || w.ShardDurableLSN(1) != 6 {
					t.Fatalf("after auto batch truncate+6: last=%d staged=%d durable=%d shard=%d, want all 6",
						lastLSN, w.StagedLSN(), w.DurableLSN(), w.ShardDurableLSN(1))
				}

				if sealBeforeReopen {
					if err := w.SealActiveSegment(); err != nil {
						t.Fatalf("SealActiveSegment: %v", err)
					}
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(false))
				if err != nil {
					t.Fatalf("reopen: %v", err)
				}
				defer func() { _ = w2.Close() }()

				if w2.DurableLSN() != 6 || w2.ShardDurableLSN(1) != 6 {
					t.Fatalf("reopened durable=%d shard=%d, want 6, 6", w2.DurableLSN(), w2.ShardDurableLSN(1))
				}
				var payloads []string
				var lsns []uint64
				if err := w2.ReplayShard(1, 0, func(rec wal.Record) error {
					lsns = append(lsns, rec.LSN)
					payloads = append(payloads, string(rec.Payload))
					return nil
				}); err != nil {
					t.Fatalf("ReplayShard: %v", err)
				}
				if len(lsns) != 6 || lsns[0] != 1 || lsns[5] != 6 || payloads[5] != "auto-6" {
					t.Fatalf("replayed lsns=%v payloads=%v, want [1..6] ending with auto-6", lsns, payloads)
				}
			})
		}
	})

	t.Run("multi_shard_global_lsn_does_not_regress", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(9405))
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(false))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		var hashAt2 uint64
		for i := 1; i <= 3; i++ {
			if _, err := w.Append(wal.Record{
				Type:    wal.RecKVOp,
				ShardID: 1,
				Term:    1,
				Payload: []byte(fmt.Sprintf("s1-%d", i)),
			}); err != nil {
				t.Fatalf("append s1 %d: %v", i, err)
			}
			if i == 2 {
				st, _ := w.ShardState(1)
				hashAt2 = st.PrefixHash
			}
		}
		// Introduce shard 2 at global LSN 4.
		if lsn, err := w.Append(wal.Record{
			Type:    wal.RecKVOp,
			ShardID: 2,
			Term:    1,
			Payload: []byte("s2-4"),
		}); err != nil || lsn != 4 {
			t.Fatalf("append s2: lsn=%d err=%v, want 4 nil", lsn, err)
		}

		// With 2 shards in global-LSN mode, truncating shard 1 to 2 must NOT
		// regress global LSN below shard 2's LSN 4.
		lastLSN, err := w.AppendBatch([]wal.Record{
			{
				Type:       wal.RecShardTruncate,
				ShardID:    1,
				Term:       1,
				LSN:        2,
				PrefixHash: hashAt2,
			},
			{
				Type:    wal.RecKVOp,
				ShardID: 1,
				Term:    1,
				LSN:     0,
				Payload: []byte("s1-5"),
			},
		})
		if err != nil {
			t.Fatalf("multi-shard AppendBatch: %v", err)
		}
		if lastLSN != 5 || w.DurableLSN() != 5 {
			t.Fatalf("multi-shard lastLSN=%d DurableLSN=%d, want 5, 5", lastLSN, w.DurableLSN())
		}
	})
}
