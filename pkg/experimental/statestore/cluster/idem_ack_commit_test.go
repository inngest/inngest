package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// an idem claim must not return to the client until the commit LSN reaches
// the LSN of the claim record.  the replication hook here sends the record
// and does not advance the commit LSN, as when the followers have not acked.
// an earlier ack lets a client start a run for a claim that a failover drops.
// a duplicate claim of the same key must also wait for that commit.
func TestIdemClaimAckWaitsForCommit(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_720_000, 0))
			w, err := wal.Open(sim.NewSimFS(sim.NewRand(4711)), wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
			defer func() { _ = s.Close() }()
			barrierLSN, err := s.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, s.FlushWAL())
			s.SetCommittedLSN(barrierLSN)
			require.NoError(t, s.FlushPendingReplicated())
			s.Unfence(1)

			var sentLSN atomic.Uint64
			sent := make(chan struct{}, 4)
			s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				sentLSN.Store(rec.LSN)
				sent <- struct{}{}
				return nil
			}))

			type claimResult struct {
				run       ulid.ULID
				st        IdemClaimStatus
				err       error
				committed uint64
			}
			claim := func(run ulid.ULID) <-chan claimResult {
				out := make(chan claimResult, 1)
				go func() {
					got, st, err := s.Claim(ctx, "acct", "K", run, time.Hour)
					out <- claimResult{
						run:       got,
						st:        st,
						err:       err,
						committed: s.CommittedLSN(),
					}
				}()
				return out
			}

			first := claim(idemTestRun(1))
			select {
			case <-sent:
			case <-time.After(10 * time.Second):
				t.Fatal("the claim record did not reach the replication hook")
			}
			claimLSN := sentLSN.Load()
			require.Greater(t, claimLSN, barrierLSN)
			dup := claim(idemTestRun(2))

			select {
			case r := <-first:
				t.Fatalf("claim acked at commit %d before commit reached LSN %d (err=%v)", r.committed, claimLSN, r.err)
			case r := <-dup:
				t.Fatalf("duplicate claim acked at commit %d before commit reached LSN %d (err=%v)", r.committed, claimLSN, r.err)
			case <-time.After(300 * time.Millisecond):
			}

			s.SetCommittedLSN(claimLSN)
			for i, ch := range []<-chan claimResult{first, dup} {
				want := []IdemClaimStatus{IdemClaimCreated, IdemClaimExists}[i]
				select {
				case r := <-ch:
					require.NoError(t, r.err)
					require.Equal(t, idemTestRun(1), r.run)
					require.Equal(t, want, r.st)
					require.GreaterOrEqual(t, r.committed, claimLSN)
				case <-time.After(10 * time.Second):
					t.Fatal("claim did not return after the commit LSN reached its record")
				}
			}
		})
	}
}
