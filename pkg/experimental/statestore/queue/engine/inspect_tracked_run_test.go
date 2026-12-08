package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// TestInspectTrackedRunFailsClosed checks that a run the tracker cannot see
// returns ErrRunNotTracked and never a zero "no jobs" answer.
func TestInspectTrackedRunFailsClosed(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _ := newFinalizeTestTable(t, false, 0)

	sc := makeFullScope(1, 2, 3, 701)
	other := makeFullScope(1, 2, 3, 702)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(clk.NowMS(), 1)

	// not tracked, and a queued Start is not tracked either.
	if _, err := tbl.InspectTrackedRun(sc.L4, runID); !errors.Is(err, queue.ErrRunNotTracked) {
		t.Fatalf("unknown run: want ErrRunNotTracked, got %v", err)
	}
	startResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("inspect-start"),
		GroupID:         runID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("pl"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := tbl.InspectTrackedRun(sc.L4, runID); !errors.Is(err, queue.ErrRunNotTracked) {
		t.Fatalf("queued Start: want ErrRunNotTracked, got %v", err)
	}

	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  2_000,
		ClientID:    "w1",
	})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: startResp.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	}); err != nil {
		t.Fatalf("ConfirmLease: %v", err)
	}

	// tracked, by its own L4 and by the zero scope.
	for _, l4 := range [][16]byte{sc.L4, {}} {
		ins, err := tbl.InspectTrackedRun(l4, runID)
		if err != nil {
			t.Fatalf("tracked run l4=%x: %v", l4, err)
		}
		if !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing {
			t.Fatalf("tracked run l4=%x: got %+v", l4, ins)
		}
	}

	// tracked under another L4.
	if ins, err := tbl.InspectTrackedRun(other.L4, runID); !errors.Is(err, queue.ErrRunNotTracked) || ins != (queue.InspectRunResp{}) {
		t.Fatalf("L4 mismatch: want ErrRunNotTracked and zero resp, got %+v %v", ins, err)
	}
}
