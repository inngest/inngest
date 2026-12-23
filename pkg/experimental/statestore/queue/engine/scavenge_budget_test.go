package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestScavengeSharedBudget(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		budget, provisional, confirmed int
		wantProv, wantConfirmed        int
	}{
		{"equal", 8, 10, 10, 4, 4},
		{"odd", 5, 10, 10, 2, 3},
		{"lend to confirmed", 8, 1, 10, 1, 7},
		{"lend to provisional", 8, 10, 1, 7, 1},
		{"provisional only", 8, 9, 0, 8, 0},
		{"confirmed only", 8, 0, 9, 0, 8},
		{"exact fit", 8, 6, 2, 6, 2},
		{"under budget", 8, 2, 1, 2, 1},
		{"single slot", 1, 4, 4, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1766400000, 0))
			p := newTestReplica(t, 571, clk, 1, 1, RolePrimary, nil).part
			for k, n := range []int{tc.provisional, tc.confirmed} {
				if n == 0 {
					continue
				}
				ptr := makePtr(uint64(k+1), uint64(k+1), 1)
				for i := range n {
					_, err := p.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr, ItemID: []byte(fmt.Sprintf("item-%d-%d", k, i)),
						GroupID: makeGroupID(clk.NowMS(), uint64(k+1)), AtMS: clk.NowMS(), Payload: []byte("body"),
					})
					require.NoError(t, err)
				}
				got, err := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer: ptr, MaxItems: n, Provisional: k == 0, LeaseTTLMS: 10, ClientID: "worker",
				})
				require.NoError(t, err)
				require.Len(t, got.Items, n)
			}
			clk.Advance(10 * time.Millisecond)
			req := queue.ScavengeReq{MaxItems: tc.budget}
			before := p.AppliedSeq()
			r, err := p.Scavenge(ctx, req)
			require.NoError(t, err)
			require.Equal(t, tc.wantProv, r.ProvisionalRequeued)
			require.Equal(t, tc.wantConfirmed, r.ConfirmedRequeued)
			require.Equal(t, tc.wantProv+tc.wantConfirmed, r.Requeued)
			require.Equal(t, tc.wantConfirmed, int(p.AppliedSeq()-before))
			prov, confirmed := p.ScavengeBudgetExhaustions()
			require.Equal(t, tc.provisional > tc.wantProv, prov == 1)
			require.Equal(t, tc.confirmed > tc.wantConfirmed, confirmed == 1)
			clk.Advance(25 * time.Millisecond)
			provAge, confirmedAge := p.OldestExpiredLeaseAgesMS(clk.NowMS())
			require.Equal(t, 25*int64(prov), provAge)
			require.Equal(t, 25*int64(confirmed), confirmedAge)
			if tc.budget == 1 {
				for i := 1; i < 8; i++ {
					r, err = p.Scavenge(ctx, req)
					require.NoError(t, err)
					require.Equal(t, i%2, r.ProvisionalRequeued)
					require.Equal(t, 1-i%2, r.ConfirmedRequeued)
				}
			}
			_, err = p.Scavenge(ctx, queue.ScavengeReq{})
			require.NoError(t, err)
			require.False(t, p.HasExpiredLeases(clk.NowMS()))
			provAge, confirmedAge = p.OldestExpiredLeaseAgesMS(clk.NowMS())
			require.Zero(t, provAge)
			require.Zero(t, confirmedAge)
		})
	}
}
