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

func TestQueueFollowerCatchupSpillsForBlockedRecord(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seeds   int
		minHot  int
		payload int
		prefix  []int
		pin     bool
	}{
		{name: "past_lru_batch", seeds: 80, payload: 280 << 10},
		{name: "below_min_hot", seeds: 4, minHot: 1, payload: 12000},
		{name: "above_cap", seeds: 4, minHot: 1, payload: 20000, pin: true},
		{name: "larger_second_mutation", seeds: 8, payload: 12000, prefix: []int{3000}},
		{name: "third_mutation", seeds: 64, payload: 60000, prefix: []int{3000, 60000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := openRealEnv(t, 7101, nil, func(o *ShardOptions) {
				o.CommitTracking = true
				o.AutoPersist = false
				o.ArenaMaxBytes = int64(tc.seeds) * 4096
				o.MinKHot = tc.minHot
				o.AllowZeroMinKHot = true
			})
			sh := env.sh
			_, _, _, err := sh.Fence()
			require.NoError(t, err)
			require.NoError(t, sh.WipeForInstall())
			require.NoError(t, sh.ResetFromSnapshot(t.Context(), 1, 0, 0))
			require.True(t, sh.IsFenced())
			now := env.clk.NowMS()
			var recs []wal.Record
			var hash uint64
			count := int64(tc.seeds + 1)
			for i := 0; i <= tc.seeds; i++ {
				lsn := uint64(i + 1)
				ptr := makePtr(1, 1, lsn)
				size := 3000
				if i == tc.seeds {
					size = tc.payload
				} else if tc.minHot > 0 && i == 1 {
					// only the second item can spill while each pointer keeps its head.
					ptr = makePtr(1, 1, 1)
				}
				m := makeTestEnqueueMutation(ptr, fmt.Sprintf("item-%d", i), now, now+int64(i), lsn, make([]byte, size))
				muts := []Mutation{m}
				if i == tc.seeds && len(tc.prefix) > 0 {
					muts = nil
					for j, size := range tc.prefix {
						muts = append(muts, makeTestEnqueueMutation(ptr, fmt.Sprintf("prefix-%d", j), now, now, lsn+uint64(j)+1, make([]byte, size)))
						count++
					}
					muts = append(muts, m)
				}
				rec := makeReplicatedQueueRecord(sh.ShardID(), 1, lsn, hash, AppendMutations(nil, muts))
				recs = append(recs, rec)
				hash = rec.PrefixHash
			}
			target := uint64(len(recs))
			require.NoError(t, sh.rt.AppendReplicated(recs))
			tbl := sh.Table()
			var pinned int64
			if tc.pin {
				sh.rt.AdvanceCommit(target - 1)
				require.NoError(t, sh.FlushPendingReplicated())
				_, unpin, err := tbl.pinResidentPointer(makePtr(1, 1, 3), tbl.restoreGen.Load())
				require.NoError(t, err)
				require.NotNil(t, unpin)
				defer unpin()
				pinned = 4096
			}
			sh.rt.AdvanceCommit(target)
			require.NoError(t, sh.FlushPendingReplicatedContext(t.Context()))
			require.Equal(t, target, sh.AppliedLSN())
			require.Zero(t, tbl.OverlayBytes())
			require.Zero(t, tbl.PartialApplyLSN())
			id := []byte(fmt.Sprintf("item-%d", tc.seeds))
			got, err := tbl.GetItem(t.Context(), queue.HashItemID(id))
			require.NoError(t, err)
			require.Len(t, got.Payload, tc.payload)
			needed := arenaChunkBytes(packedItemSize(id, nil, got.Payload))
			require.Equal(t, max(needed+pinned-tbl.ArenaMaxBytes(), 0), tbl.ArenaOverLimitBytes())
			stats := tbl.Stats()
			require.Equal(t, count, stats.HotItemCount+stats.ColdItemCount)
			require.NoError(t, sh.UnhealthyError())
		})
	}
}

func TestQueueFollowerCatchupAtomicBatch(t *testing.T) {
	for _, op := range []string{"cold_claims", "partial_preallocation", "commit_lease"} {
		t.Run(op, func(t *testing.T) {
			env := openRealEnv(t, 7102, nil, func(o *ShardOptions) {
				o.CommitTracking = true
				o.AutoPersist = false
				o.ArenaMaxBytes = 32 << 10
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
			})
			sh := env.sh
			_, _, _, err := sh.Fence()
			require.NoError(t, err)
			require.NoError(t, sh.WipeForInstall())
			require.NoError(t, sh.ResetFromSnapshot(t.Context(), 1, 0, 0))
			tbl := sh.Table()
			now := env.clk.NowMS()
			var lsn, hash uint64
			apply := func(muts ...Mutation) {
				t.Helper()
				lsn++
				rec := makeReplicatedQueueRecord(sh.ShardID(), 1, lsn, hash, AppendMutations(nil, muts))
				hash = rec.PrefixHash
				require.NoError(t, sh.rt.AppendReplicated([]wal.Record{rec}))
				sh.rt.AdvanceCommit(lsn)
				require.NoError(t, sh.FlushPendingReplicatedContext(t.Context()))
				require.Equal(t, lsn, sh.AppliedLSN())
			}
			ptr := makePtr(1, 1, 1)
			claim := func(m Mutation) Mutation {
				return Mutation{Op: OpClaim, Pointer: ptr, GroupID: m.GroupID, ItemIDHash: m.ItemIDHash,
					AtMS: m.AtMS, EnqueueLSN: lsn, LeaseToken: lsn, NowMS: now + 1000, LeaseExpiresAt: now + 6000}
			}
			var batch []Mutation
			seeds := 8
			var available int64
			if op == "partial_preallocation" {
				seeds--
				available = 4096
			}
			if op == "commit_lease" {
				parent := makeTestEnqueueMutation(ptr, "parent", now, now, 10, make([]byte, 3000))
				apply(parent)
				c := claim(parent)
				apply(c)
				batch = append(batch, Mutation{Op: OpAckLease, ItemIDHash: c.ItemIDHash, LeaseToken: c.LeaseToken, NowMS: now + 2000})
				seeds--
			}
			// all chunks must fit together.  earlier allocations roll
			// back if a later one fails.
			sizes := []int{3000, 7000}
			if op == "commit_lease" {
				sizes = append(sizes, 3000)
			}
			var needed int64
			for i, size := range sizes {
				m := makeTestEnqueueMutation(ptr, fmt.Sprintf("item-%d", i), now, now+int64(i), uint64(i+1), make([]byte, size))
				needed += arenaChunkBytes(packedItemSize(m.ItemID, nil, m.Payload))
				if op != "commit_lease" {
					apply(m)
					m = claim(m)
				}
				batch = append(batch, m)
			}
			if op != "commit_lease" {
				require.NoError(t, sh.rt.PersistCommit(lsn))
				require.NoError(t, tbl.spillPointerUpTo(ptr, 0, lsn))
				require.Equal(t, int64(2), tbl.Stats().ColdItemCount)
			}
			for i := range seeds {
				key := uint64(i + 100)
				apply(makeTestEnqueueMutation(makePtr(1, 1, key), fmt.Sprintf("seed-%d", i), now, now, key, make([]byte, 3000)))
			}
			require.Equal(t, available, tbl.arena.AvailableBytes())
			coldBefore := tbl.Stats().ColdItemCount
			apply(batch...)
			require.Zero(t, tbl.ArenaOverLimitBytes())
			require.Equal(t, (needed-available)/4096, tbl.Stats().ColdItemCount-coldBefore)
			require.Zero(t, tbl.OverlayBytes())
			require.Zero(t, tbl.PartialApplyLSN())
			if op != "commit_lease" {
				for _, m := range batch {
					_, ok := tbl.inProg.Validate(m.ItemIDHash, m.LeaseToken)
					require.True(t, ok)
				}
			} else {
				_, ok := tbl.inProg.Validate(batch[0].ItemIDHash, batch[0].LeaseToken)
				require.False(t, ok)
				for _, m := range batch[1:] {
					got, err := tbl.GetItem(t.Context(), m.ItemIDHash)
					require.NoError(t, err)
					require.Equal(t, m.Payload, got.Payload)
				}
			}
		})
	}
}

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
