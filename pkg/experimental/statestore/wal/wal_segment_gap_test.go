package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// a WAL directory that lost a segment file between two other segment files
// has a gap in the history of every shard that wrote to the lost file.  open
// must fail with ErrCorruptSegment.  the WAL cannot serve records on both
// sides of the gap, and a replay across the gap gives a shard a state that no
// primary had.
func TestWALOpenFailsOnMiddleSegmentLoss(t *testing.T) {
	for _, perShard := range []bool{false, true} {
		for _, shards := range []uint32{1, 3} {
			t.Run(fmt.Sprintf("per_shard_lsn=%v/shards=%d", perShard, shards), func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(9100 + uint64(shards)))
				clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
				opts := []wal.Option{
					wal.WithClock(clk),
					wal.WithSegmentBytes(1024),
					wal.WithLZ4(false),
					wal.WithPerShardLSN(perShard),
				}
				w, err := wal.Open(fs, opts...)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				for i := 0; w.Stats().SealedSegments < 5; i++ {
					if _, err := w.Append(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: 1 + uint32(i)%shards,
						Term:    1,
						Payload: bytes.Repeat([]byte("p"), 200),
					}); err != nil {
						t.Fatalf("Append: %v", err)
					}
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				names, err := fs.List()
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				segs := filterSegFiles(names)
				sort.Strings(segs)
				if len(segs) < 3 {
					t.Fatalf("expected at least 3 segments, got %v", segs)
				}
				lost := segs[len(segs)/2]
				if err := fs.Remove(lost); err != nil {
					t.Fatalf("Remove %s: %v", lost, err)
				}

				w2, err := wal.Open(fs, opts...)
				if err == nil {
					_ = w2.Close()
					t.Fatalf("Open succeeded after segment %s of %v was lost", lost, segs)
				}
				if !errors.Is(err, wal.ErrCorruptSegment) {
					t.Fatalf("expected ErrCorruptSegment after segment %s was lost, got %v", lost, err)
				}
			})
		}
	}
}
