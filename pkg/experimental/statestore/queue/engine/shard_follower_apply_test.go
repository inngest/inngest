package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestQueueFollowerAppliedPrefixAcrossBarrierAndReset(t *testing.T) {
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{commitTracking: true, disableBgApplier: true})
	rt, tbl := env.rt, env.adapter.Table()
	require.NoError(t, rt.UnfenceFollower(1))
	const reset = uint64(10000)
	const first = reset + maxFollowerApplyRecords + 1
	const end = first + maxFollowerApplyRecords + 1
	require.NoError(t, rt.AppendShardReset(1, reset, 123))

	// the barrier has no overlay record.  the first pass must include its
	// LSN and leave the next term's records staged.
	ptr := makePtr(1, 1, 771)
	now := env.clk.NowMS()
	var records []wal.Record
	var tailBytes int64
	prevHash := uint64(123)
	for lsn := reset + 1; lsn <= end; lsn++ {
		var rec wal.Record
		if lsn == first {
			payload := wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: lsn - 1})
			rec = wal.Record{
				Type: wal.RecTermBarrier, ShardID: env.shardID, Term: 2, LSN: lsn, Payload: payload,
				PrefixHash: wal.NextPrefixHash(prevHash, 2, lsn, wal.RecTermBarrier, payload),
			}
		} else {
			term := uint64(1)
			if lsn > first {
				term = 2
			}
			rec = encodeTestEnqueueRecord(env.shardID, term, lsn, prevHash, ptr, fmt.Sprintf("job-%d", lsn),
				makeGroupIDWithTS(now, lsn), now, now, []byte("payload"))
			if lsn > first {
				tailBytes += queueOverlayRecordCost(len(rec.Payload))
			}
		}
		prevHash = rec.PrefixHash
		records = append(records, rec)
	}
	require.NoError(t, rt.AppendReplicated(records))
	rt.AdvanceCommit(end)
	progressed, retry, err := rt.StepApply(t.Context())
	require.NoError(t, err)
	require.True(t, progressed)
	require.False(t, retry)
	require.Equal(t, first, rt.AppliedLSN())
	require.Equal(t, first, tbl.AppliedLSN())
	require.Equal(t, tailBytes, tbl.OverlayBytes())
	require.Equal(t, int64(maxFollowerApplyRecords), tbl.Stats().HotItemCount)

	rt.PauseAndDrainApply()
	progressed, _, err = rt.StepApply(t.Context())
	rt.ResumeApply()
	require.NoError(t, err)
	require.False(t, progressed)
	require.Equal(t, first, rt.AppliedLSN())
	require.NoError(t, rt.DrainApply(t.Context()))
	require.Equal(t, end, rt.AppliedLSN())
	require.Equal(t, end, tbl.AppliedLSN())
	require.Zero(t, tbl.OverlayBytes())
	require.Equal(t, int64(end-reset-1), tbl.Stats().HotItemCount)
}

func TestQueueFollowerTransientFaultAfterPrefix(t *testing.T) {
	idx := &transientGetItemColdIndex{ColdIndex: NewMemColdIndex(), err: ErrColdIndexDraining}
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{commitTracking: true, disableBgApplier: true, coldIdx: idx})
	rt, tbl := env.rt, env.adapter.Table()
	require.NoError(t, rt.UnfenceFollower(1))
	ptr := makePtr(1, 1, 772)
	now := env.clk.NowMS()
	seed := makeTestEnqueueMutation(ptr, "cold", now, now+600000, 1, []byte("payload"))
	rec := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, AppendMutations(nil, []Mutation{seed}))
	require.NoError(t, rt.AppendReplicated([]wal.Record{rec}))
	rt.AdvanceCommit(1)
	require.NoError(t, rt.DrainApply(t.Context()))
	require.NoError(t, rt.PersistCommit(1))
	require.NoError(t, tbl.spillFutureUpTo(1))
	require.Equal(t, int64(1), tbl.Stats().ColdItemCount)

	const first = uint64(1 + maxFollowerApplyRecords)
	var records []wal.Record
	for lsn := uint64(2); lsn <= first; lsn++ {
		payload := AppendMutations(nil, []Mutation{{
			Op: OpSetScopePriority, ScopeLevel: queue.ScopeLevelPointer, Pointer: ptr,
			Priority: 1, PriorityVersion: lsn, Explicit: true,
		}})
		rec = makeReplicatedQueueRecord(env.shardID, 1, lsn, rec.PrefixHash, payload)
		records = append(records, rec)
	}
	payload := AppendMutations(nil, []Mutation{{Op: OpMutateItemByID, ItemIDHash: seed.ItemIDHash, MutateDelete: true, NowMS: now}})
	rec = makeReplicatedQueueRecord(env.shardID, 1, first+1, rec.PrefixHash, payload)
	require.NoError(t, rt.AppendReplicated(append(records, rec)))
	rt.AdvanceCommit(rec.LSN)
	idx.failRemaining.Store(10)
	progressed, retry, err := rt.StepApplyUpTo(t.Context(), rec.LSN)
	require.NoError(t, err)
	require.True(t, progressed)
	require.False(t, retry)
	require.Equal(t, first, rt.AppliedLSN())
	require.Equal(t, queueOverlayRecordCost(len(payload)), tbl.OverlayBytes())

	progressed, retry, err = rt.StepApplyUpTo(t.Context(), rec.LSN)
	require.ErrorIs(t, err, ErrColdIndexDraining)
	require.False(t, progressed)
	require.True(t, retry)
	require.Equal(t, first, rt.AppliedLSN())
	require.Equal(t, first, tbl.AppliedLSN())
	require.Equal(t, queueOverlayRecordCost(len(payload)), tbl.OverlayBytes())
	idx.failRemaining.Store(0)
	require.NoError(t, rt.DrainApply(t.Context()))
	require.Equal(t, rec.LSN, rt.AppliedLSN())
	require.Zero(t, tbl.OverlayBytes())
	_, err = tbl.GetItem(t.Context(), seed.ItemIDHash)
	require.ErrorIs(t, err, queue.ErrNotFound)
	require.NoError(t, rt.UnhealthyError())
}

func TestQueueFollowerPartialRecordAfterControlGap(t *testing.T) {
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		commitTracking: true, disableBgApplier: true,
		tableOpts: TableOptions{ArenaMaxBytes: 4 << 10},
	})
	require.NoError(t, env.rt.UnfenceFollower(1))
	staging, tbl := env.adapter.staging, env.adapter.Table()
	const gap = uint64(1 << 40)
	staging.SetLastLSN(gap)
	staging.AdvanceCommit(gap)
	res := staging.Apply(gap)
	require.NoError(t, res.Err)
	require.Equal(t, gap, res.AppliedThrough)

	ptr, now := makePtr(1, 1, 774), env.clk.NowMS()
	payload := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "first", now, now, 1, make([]byte, 3000)),
		makeTestEnqueueMutation(ptr, "second", now, now, 2, make([]byte, 3000)),
	})
	require.NoError(t, staging.Add(gap+1, payload))
	staging.SetLastLSN(2 * gap)
	staging.AdvanceCommit(2 * gap)
	res = staging.Apply(2 * gap)
	require.ErrorIs(t, res.Err, queue.ErrArenaFull)
	require.True(t, res.Partial)
	require.Equal(t, gap, res.AppliedThrough)
	require.Equal(t, gap+1, tbl.PartialApplyLSN())
	require.Equal(t, queueOverlayRecordCost(len(payload)), staging.Bytes())

	staging.forceNextApply.Store(true)
	res = staging.Apply(2 * gap)
	require.NoError(t, res.Err)
	require.False(t, res.Partial)
	require.Equal(t, gap+1, res.AppliedThrough)
	require.Equal(t, int64(2), tbl.Stats().HotItemCount)
	require.Zero(t, staging.Bytes())
	res = staging.Apply(2 * gap)
	require.NoError(t, res.Err)
	require.Equal(t, 2*gap, res.AppliedThrough)
}

func TestQueueFollowerAdmissionDuringApply(t *testing.T) {
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{commitTracking: true, disableBgApplier: true})
	tbl, staging := env.adapter.Table(), env.adapter.staging
	now := env.clk.NowMS()
	ptr := makePtr(1, 1, 773)
	payload := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "one", now, now, 1, nil),
		makeTestEnqueueMutation(ptr, "two", now, now, 2, nil),
	})
	staging.maxOverlayBytes.Store(queueOverlayRecordCost(len(payload)))
	first := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, payload)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{first}))
	valid := []shard.AdmitItem{{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: payload}}
	require.Zero(t, testing.AllocsPerRun(100, func() {
		ok, err := staging.Admit(valid)
		if ok || err != nil {
			t.Fatal(ok, err)
		}
	}))

	// a full overlay must still reject a malformed suffix before WAL append.
	// the applier can hold the table lock while the follower sends a rejection.
	bad := makeReplicatedQueueRecord(env.shardID, 1, 2, first.PrefixHash, payload[:len(payload)-1])
	second := makeReplicatedQueueRecord(env.shardID, 1, 2, first.PrefixHash, payload)
	done := make(chan [2]error, 1)
	tbl.cmu.Lock()
	go func() {
		done <- [2]error{
			env.rt.AppendReplicated([]wal.Record{second}),
			env.rt.AppendReplicated([]wal.Record{bad}),
		}
	}()
	select {
	case errs := <-done:
		tbl.cmu.Unlock()
		overload, ok := shard.IsOverload(errs[0])
		require.True(t, ok)
		require.Equal(t, shard.OverloadOverlayBudget, overload.Reason)
		require.ErrorIs(t, errs[1], ErrBadPayload)
	case <-time.After(5 * time.Second):
		tbl.cmu.Unlock()
		t.Fatal("admission waited for the applier")
	}
	require.Equal(t, uint64(1), env.rt.DurableLSN())
	require.Equal(t, queueOverlayRecordCost(len(payload)), tbl.OverlayBytes())
}
