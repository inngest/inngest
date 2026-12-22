package queuev2

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type budgetItem struct {
	id      []byte
	ck      []byte
	payload []byte
}

func (b budgetItem) size(overhead int64) int64 {
	return overhead + int64(len(b.id)+len(b.ck)+len(b.payload))
}

// TestClaimBatchByteBudget drains one pointer with a small byte budget.  every
// claim must return the longest prefix of the remaining items that fits, so the
// response size is bounded and no item is passed over.
func TestClaimBatchByteBudget(t *testing.T) {
	const (
		maxBytes = 20_000
		overhead = 300
		total    = 48
	)
	for _, tier := range []string{"hot", "cold", "mixed"} {
		for _, provisional := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/provisional=%v", tier, provisional), func(t *testing.T) {
				clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
				r := newTestReplica(t, 7301, clk, 9, 1, RolePrimary, nil)
				ctx := context.Background()
				ptr := makePtr(1, 10, 100)
				due := clk.NowMS() + DefaultDirectColdLeadMS + 60_000
				want := make([]budgetItem, total)
				enqueue := func(i int) {
					t.Helper()
					resp, err := r.part.Enqueue(ctx, queue.EnqueueReq{
						Pointer:        ptr,
						ItemID:         want[i].id,
						GroupID:        makeGroupID(clk.NowMS(), uint64(i+1)),
						AtMS:           due + int64(i),
						ConstraintKeys: want[i].ck,
						Payload:        want[i].payload,
					})
					if err != nil {
						t.Fatalf("enqueue %d: %v", i, err)
					}
					if wantCold := tier == "cold" || (tier == "mixed" && i%2 == 0); resp.DirectCold != wantCold {
						t.Fatalf("item %d cold=%v, want %v", i, resp.DirectCold, wantCold)
					}
				}
				for i := range want {
					id := fmt.Sprintf("item-%02d-", i)
					want[i] = budgetItem{
						id:      append([]byte(id), bytes.Repeat([]byte{'i'}, (i*53)%(queue.MaxItemIDBytes-len(id)))...),
						ck:      bytes.Repeat([]byte{byte(i)}, (i*997)%6000),
						payload: bytes.Repeat([]byte{byte(i + 1)}, (i*1337)%5000),
					}
				}
				// one item is larger than the whole budget.
				want[20].payload = bytes.Repeat([]byte{0xEE}, 2*maxBytes)
				if tier != "hot" {
					for i := range want {
						if tier == "cold" || i%2 == 0 {
							enqueue(i)
						}
					}
				}
				clk.Advance(time.Duration(due-clk.NowMS()-1000) * time.Millisecond)
				if tier != "cold" {
					for i := range want {
						if tier == "hot" || i%2 == 1 {
							enqueue(i)
						}
					}
				}
				clk.Advance(2 * time.Second)

				next, claims := 0, 0
				for next < total {
					resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:           ptr,
						MaxItems:          total,
						MaxBytes:          maxBytes,
						ItemOverheadBytes: overhead,
						LeaseTTLMS:        600_000,
						Provisional:       provisional,
						ClientID:          "w",
					})
					if err != nil {
						t.Fatalf("claim at %d: %v", next, err)
					}
					if len(resp.Items) == 0 {
						t.Fatalf("claim at %d returned nothing", next)
					}
					claims++
					var got int64
					for _, it := range resp.Items {
						w := want[next]
						if !bytes.Equal(it.ItemID, w.id) || !bytes.Equal(it.ConstraintKeys, w.ck) || !bytes.Equal(it.Payload, w.payload) {
							t.Fatalf("item %d: got %q out of order or with other bytes", next, it.ItemID)
						}
						got += w.size(overhead)
						next++
					}
					if got > maxBytes && len(resp.Items) > 1 {
						t.Fatalf("claim of %d items has %d bytes, budget %d", len(resp.Items), got, maxBytes)
					}
					if next < total && got+want[next].size(overhead) <= maxBytes {
						t.Fatalf("claim stopped at %d with %d bytes although item %d fits", next, got, next)
					}
					if resp.RemainingCount != int64(total-next) {
						t.Fatalf("remaining=%d, want %d", resp.RemainingCount, total-next)
					}
					if next < total && (resp.NextAtMS <= 0 || resp.NextAtMS > clk.NowMS()) {
						t.Fatalf("next due time %d does not report due work at %d", resp.NextAtMS, clk.NowMS())
					}
				}
				if claims < 5 {
					t.Fatalf("budget split %d items into only %d claims", total, claims)
				}
				if n := r.readPool.InUseBytes(); n != 0 {
					t.Fatalf("read pool still has %d bytes in use", n)
				}
			})
		}
	}
}

// TestClaimBatchMaxSizeColdItems uses payloads at the store limit with a read
// pool that fits one of them.  every claim must read only what it returns.
func TestClaimBatchMaxSizeColdItems(t *testing.T) {
	const total = 6
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 7302, clk, 9, 1, RolePrimary, nil)
	ctx := context.Background()
	ptr := makePtr(1, 10, 100)
	for i := range total {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:        ptr,
			ItemID:         []byte(fmt.Sprintf("max-%d", i)),
			GroupID:        makeGroupID(clk.NowMS(), uint64(i+1)),
			AtMS:           clk.NowMS() + int64(i),
			ConstraintKeys: bytes.Repeat([]byte{'k'}, queue.MaxConstraintKeysBytes),
			Payload:        bytes.Repeat([]byte{byte(i + 1)}, queue.MaxItemPayloadBytes),
		}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.part.Stats(); st.ColdItems != total {
		t.Fatalf("cold items=%d, want %d", st.ColdItems, total)
	}
	clk.Advance(time.Second)
	for i := 0; i < total; i += 2 {
		var reads coldlog.ReadCounter
		resp, err := r.part.ClaimBatch(coldlog.WithRangeReadCounter(ctx, &reads), ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    32,
			MaxBytes:    7 << 20,
			LeaseTTLMS:  600_000,
			Provisional: true,
			ClientID:    "w",
		})
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		if len(resp.Items) != 2 {
			t.Fatalf("claim %d returned %d items, want 2", i, len(resp.Items))
		}
		for j, it := range resp.Items {
			if len(it.Payload) != queue.MaxItemPayloadBytes || it.Payload[0] != byte(i+j+1) {
				t.Fatalf("item %d has wrong payload", i+j)
			}
		}
		if got := reads.Bytes.Load(); got > 7<<20 {
			t.Fatalf("claim %d read %d bytes for 2 items", i, got)
		}
	}
}
