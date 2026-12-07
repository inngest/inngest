package coldqueue

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// BenchmarkAdvanceWheelByteCap measures AdvanceWheel behavior when the next
// item exceeds the remaining MaxBytes budget (2 × 600B items with MaxBytes=1000).
// A 25ms context deadline bounds the pre-fix spin so we can measure exact
// simulated read amplification before and after the fix.
func BenchmarkAdvanceWheelByteCap(b *testing.B) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(77))
	sfs.SetRequireAlignedIO(PageSize)
	st, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	payload := make([]byte, 600)
	baseMS := clk.NowMS()
	futureMS := baseMS + 120_000 // L1 bucket

	b.ResetTimer()
	var totalBytesRead int64
	var totalTimedOut int64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		items := []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(uint64(i*2 + 1)), PointerHash: PointerHashFromUint64(1), AtMS: futureMS, EnqueueLSN: uint64(i*2 + 1), Payload: payload},
			{ItemIDHash: ItemKeyFromUint64(uint64(i*2 + 2)), PointerHash: PointerHashFromUint64(1), AtMS: futureMS, EnqueueLSN: uint64(i*2 + 2), Payload: payload},
		}
		if _, err := st.PutFuture(0, items); err != nil {
			b.Fatalf("PutFuture: %v", err)
		}
		if err := st.FlushUpTo(context.Background(), 0, uint64(i*2+2)); err != nil {
			b.Fatalf("FlushUpTo: %v", err)
		}
		beforeRead := sfs.Stats().BytesRead
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		b.StartTimer()

		_, _, aerr := st.AdvanceWheel(ctx, 0, futureMS+1000, CascadeBudget{MaxItems: 10, MaxBytes: 1000}, nil, func(batch []ColdItem, _ bool) error {
			return nil
		})

		b.StopTimer()
		cancel()
		if aerr != nil {
			totalTimedOut++
		}
		totalBytesRead += sfs.Stats().BytesRead - beforeRead
		// Drain any remaining item so iterations stay isolated.
		_, _, _ = st.AdvanceWheel(context.Background(), 0, futureMS+1000, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
			return nil
		})
	}
	b.ReportMetric(float64(totalBytesRead)/float64(b.N), "sim_bytes_read/op")
	b.ReportMetric(float64(totalTimedOut)/float64(b.N), "timeouts/op")
}

// BenchmarkDedicatedBufferCapWith128KBItems measures peak concurrently open
// 4 MiB dedicated buffers when 8 pointers each append one 128 KiB item with
// MaxDedicatedBuffers = 1.
func BenchmarkDedicatedBufferCapWith128KBItems(b *testing.B) {
	payload := make([]byte, 128<<10)
	b.ResetTimer()
	var peakBufs int64
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(uint64(100 + i)))
		sfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{
			FS:                  sfs,
			Clock:               clk,
			SyncIO:              true,
			MaxDedicatedBuffers: 1,
		})
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		b.StartTimer()
		for p := uint64(1); p <= 8; p++ {
			_, err := st.AppendFIFO(0, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{{
				ItemIDHash:  ItemKeyFromUint64(p),
				PointerHash: PointerHashFromUint64(uint64(p)),
				AtMS:        clk.NowMS(),
				EnqueueLSN:  p,
				Payload:     payload,
			}})
			if err != nil {
				b.Fatalf("AppendFIFO: %v", err)
			}
			st.mu.Lock()
			cur := int64(st.allocatedDedicatedBufs)
			st.mu.Unlock()
			if cur > peakBufs {
				peakBufs = cur
			}
		}
		b.StopTimer()
		_ = st.Close()
	}
	b.ReportMetric(float64(peakBufs), "peak_dedicated_bufs")
}
