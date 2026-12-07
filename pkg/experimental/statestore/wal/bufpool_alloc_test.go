//go:build !race

package wal

import (
	"bytes"
	"runtime"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type testDiscardFile struct{ size int64 }

func (f *testDiscardFile) Pread([]byte, int64) (int, error) { return 0, nil }
func (f *testDiscardFile) Pwrite(p []byte, off int64) (int, error) {
	if end := off + int64(len(p)); end > f.size {
		f.size = end
	}
	return len(p), nil
}
func (f *testDiscardFile) Fdatasync() error          { return nil }
func (f *testDiscardFile) Truncate(size int64) error { f.size = size; return nil }
func (f *testDiscardFile) Size() (int64, error)      { return f.size, nil }
func (f *testDiscardFile) Close() error              { return nil }

type testDiscardFileStore struct{}

func (testDiscardFileStore) Open(string) (sys.File, error) { return &testDiscardFile{}, nil }
func (testDiscardFileStore) Remove(string) error           { return nil }
func (testDiscardFileStore) Rename(string, string) error   { return nil }
func (testDiscardFileStore) List() ([]string, error)       { return nil, nil }
func (testDiscardFileStore) SyncDir() error                { return nil }

// TestWALPooledLargePayloadsSteadyStateAllocs verifies that steady-state 64 KiB
// and 8 MiB WAL staging and flushing reuse pooled buffers instead of allocating
// full payloads per op. Guarded by !race because Go's race detector randomly
// drops 25% of sync.Pool.Put calls.
func TestWALPooledLargePayloadsSteadyStateAllocs(t *testing.T) {
	cases := []struct {
		name         string
		payloadSizes []int
		iters        int
		stageOnly    bool
		maxBytesOp   uint64
	}{
		{"Single64KiB", []int{64 << 10}, 50, false, 1024},
		{"Single8MiB", []int{8 << 20}, 10, false, 1024},
		{"Batch64KiB", []int{64 << 10, 64 << 10}, 50, false, 1024},
		{"Batch8MiBMixed", []int{8 << 20, 64 << 10}, 10, false, 1024},
		{"Batch8MiBStaged", []int{8 << 20, 8 << 20}, 10, true, 1024},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Time{})
			delay := time.Duration(0)
			if tc.stageOnly {
				delay = time.Hour
			}
			w, err := Open(testDiscardFileStore{},
				WithClock(clk),
				WithWALDelay(delay),
				WithLZ4(true),
				WithMaxBatchBytes(32<<20),
				WithSegmentBytes(256<<20),
			)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = w.Close() }()

			recs := make([]Record, len(tc.payloadSizes))
			totalPayload := 0
			for i, sz := range tc.payloadSizes {
				totalPayload += sz
				recs[i] = Record{
					Type:    RecSaveStep,
					ShardID: uint32(i + 1),
					Term:    1,
					Payload: bytes.Repeat([]byte(`{"k":"v"}`), sz/9+1)[:sz],
				}
			}

			stageOnce := func() StagedAppend {
				if len(recs) == 1 {
					sa, err := w.AppendStaged(recs[0], false)
					if err != nil {
						t.Fatalf("AppendStaged: %v", err)
					}
					return sa
				}
				sa, err := w.AppendBatchStaged(recs, false)
				if err != nil {
					t.Fatalf("AppendBatchStaged: %v", err)
				}
				return sa
			}
			runOnce := func() {
				sa := stageOnce()
				if err := w.WaitDurable(sa); err != nil {
					t.Fatalf("WaitDurable: %v", err)
				}
			}

			// Pin GOMAXPROCS(1) and warm up after GC so sync.Pool stays hot.
			prevProcs := runtime.GOMAXPROCS(1)
			defer runtime.GOMAXPROCS(prevProcs)
			runtime.GC()
			if tc.stageOnly {
				stageOnce()
				if err := w.Flush(); err != nil {
					t.Fatalf("warmup Flush: %v", err)
				}
				stageOnce()
				if err := w.Flush(); err != nil {
					t.Fatalf("warmup Flush 2: %v", err)
				}
			} else {
				runOnce()
				runOnce()
			}

			var totalAlloc uint64
			for i := 0; i < tc.iters; i++ {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				if tc.stageOnly {
					stageOnce()
				} else {
					runOnce()
				}
				runtime.ReadMemStats(&after)
				totalAlloc += after.TotalAlloc - before.TotalAlloc
				if tc.stageOnly {
					if err := w.Flush(); err != nil {
						t.Fatalf("Flush: %v", err)
					}
				}
			}

			bytesPerOp := totalAlloc / uint64(tc.iters)
			if bytesPerOp > tc.maxBytesOp {
				t.Fatalf("%s allocated %d B/op (want <= %d B/op; unpooled payload is %d B)",
					tc.name, bytesPerOp, tc.maxBytesOp, totalPayload)
			}
		})
	}
}
