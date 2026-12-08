package engine

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func newBenchTable(b *testing.B) (*Table, *sim.SimClock) {
	b.Helper()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard: 1,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	b.Cleanup(func() { _ = tbl.Close() })
	return tbl, clk
}

func BenchmarkPointerKeyRouteHash(b *testing.B) {
	p := makePtr(1, 42, 0x123456789ABCDEF)
	b.ReportAllocs()
	var sink uint64
	for i := 0; i < b.N; i++ {
		sink ^= p.RouteHash()
	}
	_ = sink
}

func BenchmarkEnqueue(b *testing.B) {
	ctx := context.Background()
	tbl, clk := newBenchTable(b)
	now := clk.NowMS()
	ptr := makePtr(1, 0, 1)
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 256)
	var idBuf [16]byte

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		binary.LittleEndian.PutUint64(idBuf[:8], uint64(i+1))
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  idBuf[:8],
			GroupID: gid,
			AtMS:    now,
			Payload: payload,
		}); err != nil {
			b.Fatalf("Enqueue: %v", err)
		}
	}
}

func BenchmarkClaimBatchAndAck(b *testing.B) {
	ctx := context.Background()
	tbl, clk := newBenchTable(b)
	now := clk.NowMS()
	ptr := makePtr(1, 0, 1)
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 256)
	var idBuf [8]byte

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		binary.LittleEndian.PutUint64(idBuf[:], uint64(i+1))
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  idBuf[:],
			GroupID: gid,
			AtMS:    now,
			Payload: payload,
		}); err != nil {
			b.Fatalf("Enqueue: %v", err)
		}
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 {
			b.Fatalf("ClaimBatch: %v len=%d", err, len(resp.Items))
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}); err != nil {
			b.Fatalf("AckLease: %v", err)
		}
	}
}

func BenchmarkCommitLease(b *testing.B) {
	ctx := context.Background()
	tbl, clk := newBenchTable(b)
	now := clk.NowMS()
	ptr := makePtr(1, 0, 1)
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 256)
	var idBuf [8]byte

	binary.LittleEndian.PutUint64(idBuf[:], 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  idBuf[:],
		GroupID: gid,
		AtMS:    now,
		Payload: payload,
	}); err != nil {
		b.Fatalf("seed Enqueue: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 {
			b.Fatalf("ClaimBatch: %v len=%d", err, len(resp.Items))
		}
		binary.LittleEndian.PutUint64(idBuf[:], uint64(i+2))
		if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: resp.Items[0].ItemIDHash,
				LeaseToken: resp.Items[0].LeaseToken,
			},
			Next: []queue.EnqueueReq{{
				Pointer: ptr,
				ItemID:  idBuf[:],
				GroupID: gid,
				AtMS:    now,
				Payload: payload,
			}},
		}); err != nil {
			b.Fatalf("CommitLease: %v", err)
		}
	}
}

// BenchmarkMixedSteadyStateB1 models a B1 steady-state multi-pointer workload
// (enqueue -> claim batch of 8 -> commit/ack) across 64 active pointers.
func BenchmarkMixedSteadyStateB1(b *testing.B) {
	ctx := context.Background()
	tbl, clk := newBenchTable(b)
	now := clk.NowMS()
	const numPtrs = 64
	ptrs := make([]queue.PointerKey, numPtrs)
	for i := 0; i < numPtrs; i++ {
		ptrs[i] = makePtr(byte(i%8+1), uint64(i), uint64(i+1))
	}
	gid := makeGroupIDWithTS(now, 1)
	payload := make([]byte, 512)
	var idBuf [8]byte
	seq := uint64(0)

	// Pre-warm 8 items per pointer.
	for p := 0; p < numPtrs; p++ {
		for k := 0; k < 8; k++ {
			seq++
			binary.LittleEndian.PutUint64(idBuf[:], seq)
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  idBuf[:],
				GroupID: gid,
				AtMS:    now,
				Payload: payload,
			}); err != nil {
				b.Fatalf("seed: %v", err)
			}
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ptr := ptrs[i%numPtrs]
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 8})
		if err != nil {
			b.Fatalf("ClaimBatch: %v", err)
		}
		for _, it := range resp.Items {
			seq++
			binary.LittleEndian.PutUint64(idBuf[:], seq)
			if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
				Ack: queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken},
				Next: []queue.EnqueueReq{{
					Pointer: ptr,
					ItemID:  idBuf[:],
					GroupID: gid,
					AtMS:    now,
					Payload: payload,
				}},
			}); err != nil {
				b.Fatalf("CommitLease: %v", err)
			}
		}
	}
}
