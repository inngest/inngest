package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestCatchupDeltaResumeWithinChunk(t *testing.T) {
	p, f, store, mt, _ := newDeltaTracePair(t)
	w := p.cfg.WALCoord.WAL()
	require.NoError(t, w.ReplayShard(p.shardID, 2, func(rec wal.Record) error {
		return store.ApplyReplicated([]wal.Record{rec})
	}))
	f.Follower().SyncFromStore()
	term, anchor, _, hash := store.WALState()
	p.Tail().ResetWithState(term, anchor, hash)

	// the final record fits in the same reply but needs a second WAL append.
	recs := make([]wal.Record, catchupReplayMaxBatchRecords+1)
	for i := range recs {
		lsn := anchor + uint64(i) + 1
		hash = wal.NextPrefixHash(hash, term, lsn, wal.RecKVOp, nil)
		recs[i] = wal.Record{ShardID: p.shardID, Term: term, Type: wal.RecKVOp, LSN: lsn, PrefixHash: hash}
	}
	_, err := w.AppendBatch(recs)
	require.NoError(t, err)
	target := recs[len(recs)-1].LSN
	require.NoError(t, p.store.ApplyReplicatedWithCommit(recs, target))
	for _, rec := range recs {
		p.Tail().AppendAndHead(rec)
	}

	var starts, commits []uint64
	var sizes []int
	mt.Register("p", func(ctx context.Context, id uint8, data []byte) (uint8, []byte, error) {
		rid, reply, err := p.HandleRPC(ctx, id, data)
		require.NoError(t, err)
		switch id {
		case MsgCatchupStartReq:
			req, err := DecodeCatchupStartReq(data)
			require.NoError(t, err)
			starts = append(starts, req.LocalLSN)
		case MsgCatchupDeltaChunkReq:
			resp, err := DecodeCatchupDeltaChunkResp(reply)
			require.NoError(t, err)
			require.True(t, resp.EOF)
			sizes = append(sizes, len(resp.Records))
		}
		return rid, reply, err
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store.beforeCommit = func(commit uint64) { commits = append(commits, commit) }
	store.afterApply = cancel
	tmp := sim.NewSimFS(sim.NewRand(3))
	require.ErrorIs(t, f.RunCatchup(ctx, "p", tmp), context.Canceled)
	require.Equal(t, []uint64{target - 1}, commits)
	require.Equal(t, target-1, store.CommittedLSN())
	require.True(t, store.IsFenced())
	require.Equal(t, ModeCatchup, f.Mode())
	require.False(t, f.Follower().HasFatalDivergence())

	store.afterApply = nil
	require.NoError(t, f.RunCatchup(t.Context(), "p", tmp))
	require.Equal(t, []uint64{anchor, target - 1}, starts)
	require.Equal(t, []int{len(recs), 1}, sizes)
	require.Equal(t, []uint64{target - 1, target}, commits)
	require.Equal(t, target, store.CommittedLSN())
	require.Equal(t, target, store.AppliedLSN())
	require.False(t, store.IsFenced())
}

type singleRecordReplayStore struct {
	*mockBoundShardStore
	commits []uint64
}

func (s *singleRecordReplayStore) ApplyReplicatedWithCommit(records []wal.Record, commit uint64) error {
	s.commits = append(s.commits, commit)
	if len(records) > 1 {
		return &shard.OverloadError{Reason: shard.OverloadOverlayBudget}
	}
	return s.mockBoundShardStore.ApplyReplicatedWithCommit(records, commit)
}

func TestCatchupDeltaCommitBoundsOnOverlayRetry(t *testing.T) {
	for _, leader := range []uint64{2, 3} {
		store := &singleRecordReplayStore{mockBoundShardStore: newMockBoundShardStore(1)}
		r := &Replica{store: store, cfg: ReplicaConfig{Clock: sim.NewSimClock(time.Unix(1, 0))}}
		recs := make([]wal.Record, 3)
		var hash uint64
		for i := range recs {
			lsn := uint64(i + 1)
			hash = wal.NextPrefixHash(hash, 1, lsn, wal.RecKVOp, nil)
			recs[i] = wal.Record{ShardID: 1, Term: 1, Type: wal.RecKVOp, LSN: lsn, PrefixHash: hash}
		}
		require.NoError(t, store.mockBoundShardStore.ApplyReplicatedWithCommit(recs[:1], 0))
		require.NoError(t, r.applyCatchupBatchWithDrain(t.Context(), recs[1:], leader, nil))
		// the drain commits LSN 1.  the first single record can commit only LSN 2.
		require.Equal(t, []uint64{leader, 1, leader, 2, leader}, store.commits)
		require.Equal(t, leader, store.CommittedLSN())
	}
}
