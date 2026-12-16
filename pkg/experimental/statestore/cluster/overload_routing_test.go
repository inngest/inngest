package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestReplAckOverloadReasonCodecRoundTrip(t *testing.T) {
	base := ReplAckMsg{
		ShardID:    17,
		Epoch:      3,
		Term:       2,
		OK:         false,
		LastTerm:   2,
		DurableLSN: 10,
		AppliedLSN: 8,
		PrefixHash: 0xdeadbeef,
		ErrMsg:     "budget exceeded",
	}
	// Unknown (zero) OverloadReason uses the same fixed wire layout so future
	// trailing extensions cannot be misparsed as OverloadReason.
	encPlain := EncodeReplAck(base)
	decPlain, err := DecodeReplAck(encPlain)
	require.NoError(t, err)
	require.Equal(t, shard.OverloadUnknown, decPlain.OverloadReason)

	for _, reason := range []shard.OverloadReason{
		shard.OverloadOverlayBudget,
		shard.OverloadStagedRecords,
		shard.OverloadBackpressure,
		shard.OverloadArenaMemory,
		shard.OverloadWALPending,
	} {
		in := base
		in.OverloadReason = reason
		enc := EncodeReplAck(in)
		require.Equal(t, len(encPlain), len(enc))
		out, err := DecodeReplAck(enc)
		require.NoError(t, err)
		require.Equal(t, reason, out.OverloadReason)
		require.Equal(t, in.ErrMsg, out.ErrMsg)
		require.Equal(t, in.DurableLSN, out.DurableLSN)
		require.Equal(t, in.AppliedLSN, out.AppliedLSN)
	}
}

type typedOverloadMockStore struct {
	shardStore
	term       uint64
	durable    uint64
	applied    uint64
	committed  uint64
	hash       uint64
	returnErr  error
	healthErr  error
	applyCalls atomic.Int32
	flushCalls atomic.Int32
}

func (m *typedOverloadMockStore) ApplyReplicated(recs []wal.Record) error {
	return m.ApplyReplicatedWithCommit(recs, 0)
}

func (m *typedOverloadMockStore) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	m.applyCalls.Add(1)
	if len(recs) == 0 {
		if leaderCommittedLSN > m.committed {
			m.committed = leaderCommittedLSN
		}
		return nil
	}
	if m.returnErr != nil {
		return m.returnErr
	}
	for _, r := range recs {
		m.term = r.Term
		m.durable = r.LSN
		m.applied = r.LSN
		m.hash = r.PrefixHash
	}
	if leaderCommittedLSN > m.committed {
		m.committed = leaderCommittedLSN
	}
	return nil
}

func (m *typedOverloadMockStore) FlushPendingReplicated() error {
	m.flushCalls.Add(1)
	m.returnErr = nil
	return nil
}

func (m *typedOverloadMockStore) TruncateUnappliedSuffix(_, _, _ uint64) error { return nil }
func (m *typedOverloadMockStore) WALState() (uint64, uint64, uint64, uint64) {
	return m.term, m.durable, m.durable, m.hash
}
func (m *typedOverloadMockStore) AppliedLSN() uint64        { return m.applied }
func (m *typedOverloadMockStore) CommittedLSN() uint64      { return m.committed }
func (m *typedOverloadMockStore) SetCommittedLSN(lsn uint64) { m.committed = lsn }
func (m *typedOverloadMockStore) UnhealthyError() error     { return m.healthErr }

func TestTypedOverloadErrorRouting(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, []byte("r1"))
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecKVOp, []byte("r2"))
	rec2 := wal.Record{Type: wal.RecKVOp, ShardID: 11, Term: 1, LSN: 2, PrefixHash: h2, Payload: []byte("r2")}

	t.Run("follower_sets_typed_overload_reason_and_replicator_routes_on_reason_only", func(t *testing.T) {
		st := &typedOverloadMockStore{
			term:      1,
			durable:   1,
			applied:   0,
			hash:      h1,
			returnErr: &shard.OverloadError{Reason: shard.OverloadStagedRecords, Detail: "staging cap"},
		}
		f := NewFollower(11, st, clk)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 11, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: h1,
			LeaderCommittedLSN: 1, Records: []wal.Record{rec2},
		})
		require.False(t, ack.OK)
		require.False(t, ack.NeedCatchup)
		require.Equal(t, shard.OverloadStagedRecords, ack.OverloadReason)
		require.Equal(t, uint64(1), st.CommittedLSN(), "verified commit must still be delivered on typed overload")
		require.True(t, isOverloadAck(ack))

		// Downgraded generic error (even containing "overlay full" text) must NOT
		// produce a typed OverloadReason or trigger overload ack routing.
		stGeneric := &typedOverloadMockStore{
			term:      1,
			durable:   1,
			applied:   0,
			hash:      h1,
			returnErr: errors.New("statestore/kvstore: overlay full"),
		}
		fGeneric := NewFollower(11, stGeneric, clk)
		ackGeneric := fGeneric.HandleBatch(ReplBatchMsg{
			ShardID: 11, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: h1,
			LeaderCommittedLSN: 1, Records: []wal.Record{rec2},
		})
		require.False(t, ackGeneric.OK)
		require.Equal(t, shard.OverloadUnknown, ackGeneric.OverloadReason)
		require.False(t, isOverloadAck(ackGeneric))
	})

	t.Run("catchup_drains_on_typed_overload_and_rejects_generic", func(t *testing.T) {
		st := &typedOverloadMockStore{
			term:      1,
			durable:   1,
			applied:   1,
			hash:      h1,
			returnErr: &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Detail: "full"},
		}
		cr := &Replica{cfg: ReplicaConfig{Clock: clk}, store: st, follower: NewFollower(11, st, clk)}
		err := cr.applyCatchupBatchWithDrain(context.Background(), []wal.Record{rec2}, 1, nil)
		require.NoError(t, err)
		require.Equal(t, int32(1), st.flushCalls.Load(), "typed overload must trigger catchup overlay drain")

		stGeneric := &typedOverloadMockStore{
			term:      1,
			durable:   1,
			applied:   1,
			hash:      h1,
			returnErr: errors.New("generic overlay full error"),
		}
		crGeneric := &Replica{cfg: ReplicaConfig{Clock: clk}, store: stGeneric, follower: NewFollower(11, stGeneric, clk)}
		err = crGeneric.applyCatchupBatchWithDrain(context.Background(), []wal.Record{rec2}, 1, nil)
		require.Error(t, err)
		require.Equal(t, int32(0), stGeneric.flushCalls.Load(), "generic error must not trigger overload drain")
	})

	t.Run("metrics_classifyRPCError_counts_every_OverloadReason", func(t *testing.T) {
		cases := []struct {
			name    string
			err     error
			wantRej rejectionReason
			wantLbl string
		}{
			{"kv_overlay_full", kvstore.ErrOverlayFull, rejOverlayFull, "overlay_full"},
			{"queue_overlay_full", stqueue.ErrOverlayFull, rejOverlayFull, "overlay_full"},
			{"queue_arena_full", stqueue.ErrArenaFull, rejOverloadArenaMemory, "arena_memory"},
			{"idem_overlay_full", ErrIdemOverlayFull, rejOverlayFull, "overlay_full"},
			{"typed_overlay_budget", &shard.OverloadError{Reason: shard.OverloadOverlayBudget}, rejOverlayFull, "overlay_full"},
			{"typed_staged_records", &shard.OverloadError{Reason: shard.OverloadStagedRecords}, rejOverloadStagedRecords, "staged_records"},
			{"typed_backpressure", &shard.OverloadError{Reason: shard.OverloadBackpressure}, rejOverloadBackpressure, "backpressure"},
			{"typed_arena_memory", &shard.OverloadError{Reason: shard.OverloadArenaMemory}, rejOverloadArenaMemory, "arena_memory"},
			{"typed_wal_pending", &shard.OverloadError{Reason: shard.OverloadWALPending}, rejOverloadWALPending, "wal_pending"},
			{"typed_unknown", &shard.OverloadError{Reason: shard.OverloadUnknown}, rejOverloaded, "overloaded"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				st, rej, isRej := classifyRPCError(fmt.Errorf("rpc: %w", tc.err))
				require.Equal(t, statusOverlayFull, st)
				require.True(t, isRej)
				require.Equal(t, tc.wantRej, rej)
				require.Equal(t, tc.wantLbl, rejectionReasonNames[rej])
			})
		}

		// Generic error with "overlay full" text must NOT classify as an overload rejection.
		st, _, isRej := classifyRPCError(errors.New("statestore/kvstore: overlay full"))
		require.Equal(t, statusError, st)
		require.False(t, isRej)
	})
}

func TestFollowerRejectsDataBatchAndHeartbeatWhenStoreUnhealthy(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecQueueOp, []byte("r1"))
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecQueueOp, []byte("r2"))
	rec2 := wal.Record{Type: wal.RecQueueOp, ShardID: 19, Term: 1, LSN: 2, PrefixHash: h2, Payload: []byte("r2")}

	t.Run("data_batch_pre_wal_rejection", func(t *testing.T) {
		st := &typedOverloadMockStore{
			term:      1,
			durable:   1,
			applied:   1,
			hash:      h1,
			healthErr: syscall.EIO,
		}
		f := NewFollower(19, st, clk)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 19, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: h1,
			LeaderCommittedLSN: 1, Records: []wal.Record{rec2},
		})
		require.False(t, ack.OK)
		require.True(t, ack.NeedCatchup)
		require.True(t, f.ApplyDiverged())
		require.Equal(t, int32(0), st.applyCalls.Load(), "unhealthy store must reject data batch pre-WAL")
		require.Contains(t, ack.ErrMsg, "store unhealthy")
	})

	t.Run("heartbeat_pre_wal_rejection", func(t *testing.T) {
		st := &typedOverloadMockStore{
			term:      1,
			durable:   1,
			applied:   1,
			hash:      h1,
			healthErr: syscall.EIO,
		}
		f := NewFollower(19, st, clk)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID: 19, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: h1,
			LeaderCommittedLSN: 1,
		})
		require.False(t, ack.OK)
		require.True(t, ack.NeedCatchup)
		require.True(t, f.ApplyDiverged())
		require.Equal(t, int32(0), st.applyCalls.Load(), "unhealthy store must reject heartbeat pre-WAL")
		require.Contains(t, ack.ErrMsg, "store unhealthy")
	})
}
