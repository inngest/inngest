package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func newDeltaReplayPrimary(t *testing.T, segments int) (*Replica, *sim.SimFS, *sim.SimClock, CatchupStartReqMsg) {
	t.Helper()
	const shardID = 32
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := sim.NewSimFS(sim.NewRand(32))
	fs.SetClock(clk)
	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { require.NoError(t, coord.Close()) })
	store := newMockBoundShardStore(shardID)
	req := CatchupStartReqMsg{ShardID: shardID, FollowerID: "n0", SessionID: 11, LocalTerm: 1, LocalLSN: 1}
	for i := range segments {
		_, err := w.Append(wal.Record{ShardID: shardID, Type: wal.RecKVOp, Term: 1})
		require.NoError(t, err)
		st, _ := w.ShardState(shardID)
		require.NoError(t, store.ApplyReplicated([]wal.Record{{ShardID: shardID, Type: wal.RecKVOp, Term: 1, LSN: st.DurableLSN, PrefixHash: st.PrefixHash}}))
		if i == 0 {
			req.LocalPrefixHash = st.PrefixHash
		}
		require.NoError(t, w.SealActiveSegment())
	}
	r, err := NewReplica(ReplicaConfig{
		ShardID: shardID, Kind: ShardKindKV, NodeID: "n3", BootID: "boot-n3", SelfAddr: "n3",
		Clock: clk, Transport: NewMemTransport(clk), Store: store, WALCoord: coord,
		ResolveAddr: func(id string) string { return id },
	})
	require.NoError(t, err)
	t.Cleanup(r.Stop)
	require.NoError(t, r.ApplyTable(context.Background(), makePrimaryTable(shardID, "n3", []string{"n3"}, []string{"n3"}, 1, 1)))

	// the tail has lost the follower's anchor.  only the shared WAL
	// can supply the missing records.
	st, _ := w.ShardState(shardID)
	r.Tail().ResetWithState(st.LastTerm, st.DurableLSN, st.PrefixHash)
	return r, fs, clk, req
}

func TestCatchupDeltaScanBudget(t *testing.T) {
	r, fs, _, req := newDeltaReplayPrimary(t, maxCatchupDeltaSegments+1)
	before := fs.Stats().BytesRead
	resp := r.HandleCatchupStart(context.Background(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.False(t, resp.DeltaMode)
	require.NotEmpty(t, resp.ColdBlocks)
	require.Equal(t, before, fs.Stats().BytesRead)

	// advancing the anchor by one segment brings the scan to the limit.
	req.SessionID++
	req.LocalLSN++
	req.LocalPrefixHash = wal.NextPrefixHash(req.LocalPrefixHash, 1, req.LocalLSN, wal.RecKVOp, nil)
	resp = r.HandleCatchupStart(context.Background(), req)
	require.True(t, resp.OK, resp.ErrMsg)
	require.True(t, resp.DeltaMode)
	require.Len(t, resp.DeltaRecords, maxCatchupDeltaSegments-1)
	require.Greater(t, fs.Stats().BytesRead, before)
	require.Equal(t, 1, r.ActiveCatchupSessions())
}

func TestCatchupDeltaReplayCanceled(t *testing.T) {
	for _, action := range []string{"rpc", "retry"} {
		t.Run(action, func(t *testing.T) {
			r, fs, clk, req := newDeltaReplayPrimary(t, 4)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := r.cfg.WALCoord.WAL()
			safe := func(uint32) uint64 { return 100 }
			before := fs.Stats().BytesRead

			// the clock fires inside the first header read while all
			// four segments are pinned.  the caller can time out here.
			fs.InjectLatencySpike(time.Millisecond, 1)
			clk.AfterFunc(time.Millisecond, func() {
				n, err := w.Reclaim(safe, 0)
				require.NoError(t, err)
				require.Zero(t, n)
				if action == "rpc" {
					cancel()
					return
				}
				retry := req
				retry.SessionID++
				retry.LocalTerm, retry.LocalLSN, retry.LocalPrefixHash = r.Tail().HeadState()
				other := retry
				other.FollowerID = "n1"
				other.SessionID++
				require.True(t, r.HandleCatchupStart(ctx, other).OK)
				require.Equal(t, 2, r.ActiveCatchupSessions())
				require.True(t, r.HandleCatchupStart(ctx, retry).OK)
			})
			resp := r.HandleCatchupStart(ctx, req)
			require.False(t, resp.OK)
			require.Equal(t, int64(wal.BatchHeaderSize), fs.Stats().BytesRead-before)
			require.Zero(t, r.store.(*mockBoundShardStore).nextPinID)
			n, err := w.Reclaim(safe, 0)
			require.NoError(t, err)
			require.Equal(t, 4, n)
			if action == "rpc" {
				require.Zero(t, r.ActiveCatchupSessions())
			} else {
				require.NoError(t, ctx.Err())
				require.Equal(t, 2, r.ActiveCatchupSessions())
				require.Equal(t, 2, r.Tail().Stats().Subscribers)
			}
		})
	}
}
