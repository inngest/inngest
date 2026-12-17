package engine

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/stretchr/testify/require"
)

type relocationFaultIndex struct {
	ColdIndex
	beforeGet      func()
	afterWrite     func()
	failAfterWrite error
	failedEpoch    uint64
}

func (idx *relocationFaultIndex) GetItem(key queue.ItemKey, maxValid uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	if idx.beforeGet != nil {
		fn := idx.beforeGet
		idx.beforeGet = nil
		fn()
	}
	return idx.ColdIndex.GetItem(key, maxValid, aborted)
}

func (idx *relocationFaultIndex) WriteSpillBatch(epoch uint64, batch ColdSpillBatch) error {
	if err := idx.ColdIndex.WriteSpillBatch(epoch, batch); err != nil {
		return err
	}
	if idx.afterWrite != nil && len(batch.Items) != 0 {
		idx.afterWrite()
	}
	if idx.failAfterWrite != nil && len(batch.Items) > 0 {
		idx.failedEpoch = epoch
		return idx.failAfterWrite
	}
	return nil
}

func newRelocationEnv(t *testing.T) (*realEnv, *relocationFaultIndex, []queue.ItemKey) {
	idx := &relocationFaultIndex{ColdIndex: NewMemColdIndex()}
	t.Cleanup(func() { _ = idx.Close() })
	e := openRealEnv(t, 78910, nil, func(o *ShardOptions) { o.ColdIndex = idx })
	tbl := e.sh.Table()
	ptr := makePtr(2, 0, 2088)
	now := e.clk.NowMS()
	var keys []queue.ItemKey
	for i := range 96 {
		res, err := tbl.Enqueue(t.Context(), queue.EnqueueReq{
			Pointer: ptr, GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID: []byte(fmt.Sprintf("relocate-%d", i)), AtMS: now + 95000,
			Payload: bytes.Repeat([]byte{byte(i)}, 4096),
		})
		require.NoError(t, err)
		keys = append(keys, res.ItemIDHash)
	}
	_, err := e.sh.FlushAndCheckpoint(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(len(keys)), tbl.Stats().ColdItemCount)
	tbl.defragAgeRewriteLSNWindow = 1
	return e, idx, keys
}

func TestSimColdRelocationCheckpoint(t *testing.T) {
	for _, checkpoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkpoint_after_move=%t", checkpoint), func(t *testing.T) {
			ctx := t.Context()
			env, idx, keys := newRelocationEnv(t)
			tbl := env.sh.Table()
			prev, aborted := tbl.coldIdxReadState()
			old, err := idx.GetItemsBatch(keys, prev, aborted)
			require.NoError(t, err)
			_, err = tbl.MaintainCold(ctx, env.clk.NowMS(), 0, 0)
			require.NoError(t, err)
			cur, aborted := tbl.coldIdxReadState()
			require.Greater(t, cur, prev)
			moved, err := idx.GetItemsBatch(keys, cur, aborted)
			require.NoError(t, err)
			for i, r := range moved {
				require.True(t, r.Found && r.Entry.ColdLoc.Valid)
				require.NotEqual(t, old[i].Entry.ColdLoc, r.Entry.ColdLoc)
				require.Greater(t, r.Entry.SpillEpoch, prev)
				require.Less(t, r.Entry.SpillEpoch, cur)
				g, err := idx.ItemsByGroup(r.Entry.GroupID, cur, aborted)
				require.NoError(t, err)
				require.Len(t, g, 1)
				require.Equal(t, r.Entry.ColdLoc, g[0].ColdLoc)
			}
			if checkpoint {
				// the checkpoint needs a new WAL record to persist the repair epoch.
				_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: makePtr(3, 0, 3), GroupID: makeGroupIDWithTS(env.clk.NowMS(), 999), ItemID: []byte("checkpoint"), AtMS: env.clk.NowMS()})
				require.NoError(t, err)
				_, err = env.sh.FlushAndCheckpoint(ctx)
				require.NoError(t, err)
			}
			env.crashAndReopen(ctx)
			tbl = env.sh.Table()
			cur, aborted = tbl.coldIdxReadState()
			recovered, err := idx.GetItemsBatch(keys, cur, aborted)
			require.NoError(t, err)
			if checkpoint {
				require.Equal(t, moved, recovered)
			} else {
				require.Equal(t, old, recovered)
			}
			for i, key := range keys {
				it, err := tbl.GetItem(ctx, key)
				require.NoError(t, err)
				require.Equal(t, bytes.Repeat([]byte{byte(i)}, 4096), it.Payload)
			}
		})
	}
}

func TestSimColdRelocationFailure(t *testing.T) {
	for _, fault := range []error{ErrColdIndexDraining, ErrColdIndexCorrupt} {
		t.Run(fault.Error(), func(t *testing.T) {
			env, idx, keys := newRelocationEnv(t)
			tbl := env.sh.Table()
			prev, aborted := tbl.coldIdxReadState()
			old, err := idx.GetItemsBatch(keys, prev, aborted)
			require.NoError(t, err)
			idx.failAfterWrite = fault
			_, err = tbl.MaintainCold(t.Context(), env.clk.NowMS(), 0, 0)
			require.ErrorIs(t, err, fault)
			require.Greater(t, idx.failedEpoch, prev)
			cur, aborted := tbl.coldIdxReadState()
			require.Equal(t, prev, cur)
			require.True(t, IsEpochAborted(idx.failedEpoch, aborted))
			if fault == ErrColdIndexCorrupt {
				require.ErrorIs(t, tbl.LastColdIdxFatalError(), fault)
				return
			}
			require.NoError(t, tbl.LastColdIdxFatalError())
			idx.failAfterWrite = nil
			// publishing a later epoch must keep the failed batch invisible.
			tbl.coldGateMu.Lock()
			tbl.setCurrentSpillEpoch(tbl.allocStagedEpochLocked())
			tbl.coldGateMu.Unlock()
			cur, aborted = tbl.coldIdxReadState()
			got, err := idx.GetItemsBatch(keys, cur, aborted)
			require.NoError(t, err)
			require.Equal(t, old, got)
			for i, key := range keys {
				it, err := tbl.GetItem(t.Context(), key)
				require.NoError(t, err)
				require.Equal(t, bytes.Repeat([]byte{byte(i)}, 4096), it.Payload)
			}
		})
	}
}

func TestSimColdRelocationConflicts(t *testing.T) {
	env, idx, _ := newRelocationEnv(t)
	tbl := env.sh.Table()
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()

	// the limit bounds the index work even when an entire block moves.
	st, err := env.cold.DefragStepItems(t.Context(), coldqueue.DefragOptions{
		NowMS: env.clk.NowMS(), MinAgeRewriteLSN: 95, ScrubBarrierLSN: 96, MaxScrubBlocks: 4, MaxRelocations: 8,
	}, func(*coldqueue.ColdItem) bool { return false })
	require.NoError(t, err)
	moves := st.Relocations
	require.Len(t, moves, 8)
	require.Greater(t, st.Survivors, len(moves))
	keys := make([]queue.ItemKey, len(moves))
	for i, move := range moves {
		keys[i] = move.ItemIDHash
	}
	prev, aborted := tbl.coldIdxReadState()
	old, err := idx.GetItemsBatch(keys, prev, aborted)
	require.NoError(t, err)
	for _, r := range old {
		require.True(t, r.Found)
	}

	// a newer spill and a tombstone each supersede the copy on disk.
	newer := old[0].Entry
	newer.MutLSN++
	unhinted := old[1].Entry
	unhinted.ColdLoc = coldqueue.ColdLocHint{}
	require.NoError(t, idx.PutBatch(prev, []ColdIndexEntry{newer, unhinted}))
	require.NoError(t, tbl.tombstones.AddSupersededAt(keys[2], moves[2].LastMutLSN, 97))
	moves[3].GroupID[1]++
	moves[4].PointerHash[0]++
	moves[5].IsWheel = false
	moves[6].EnqueueLSN++

	// cancellation can arrive after the index write but before publication.
	idx.afterWrite = func() {
		got, _, ok := tbl.lookupLiveColdItem(keys[1])
		require.True(t, ok)
		require.False(t, got.ColdLoc.Valid)
		require.NoError(t, tbl.tombstones.AddItem(keys[7], 98))
	}
	n, err := tbl.repairColdHintsLocked(t.Context(), moves)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	cur, aborted := tbl.coldIdxReadState()
	got, err := idx.GetItemsBatch(keys, cur, aborted)
	require.NoError(t, err)
	require.Equal(t, newer.MutLSN, got[0].Entry.MutLSN)
	require.Equal(t, prev, got[0].Entry.SpillEpoch)
	require.Equal(t, moves[1].Destination, got[1].Entry.ColdLoc)
	require.Equal(t, old[2:7], got[2:7])
	for _, i := range []int{2, 7} {
		_, _, found := tbl.lookupLiveColdItem(keys[i])
		require.False(t, found)
	}
}

func TestSimColdRelocationDuringLookup(t *testing.T) {
	env, idx, keys := newRelocationEnv(t)
	tbl := env.sh.Table()
	ctx := t.Context()
	prev, aborted := tbl.coldIdxReadState()
	// the reader has selected an epoch but has not opened its index iterator.
	idx.beforeGet = func() {
		tbl.pendingHintWrites = maxColdRelocations - uint64(len(keys))
		_, err := tbl.MaintainCold(ctx, env.clk.NowMS(), 0, 0)
		require.NoError(t, err)
		require.Equal(t, uint64(maxColdRelocations), tbl.pendingHintWrites)
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: makePtr(3, 0, 3), GroupID: makeGroupIDWithTS(env.clk.NowMS(), 999), ItemID: []byte("checkpoint"), AtMS: env.clk.NowMS()})
		require.NoError(t, err)
		_, err = env.sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		require.Zero(t, tbl.pendingHintWrites)
		stats, err := tbl.MaintainCold(ctx, env.clk.NowMS(), 0, 0)
		require.NoError(t, err)
		require.Positive(t, stats.ColdIdxScrubbedKeys)
		_, ok, err := idx.ColdIndex.GetItem(keys[0], prev, aborted)
		require.NoError(t, err)
		require.False(t, ok)
	}
	got, err := tbl.GetItem(ctx, keys[0])
	require.NoError(t, err)
	require.Nil(t, idx.beforeGet)
	require.Equal(t, []byte("relocate-0"), got.ItemID)
	require.Equal(t, make([]byte, 4096), got.Payload)
}

func TestSimColdRelocationDuplicateMoves(t *testing.T) {
	env, idx, keys := newRelocationEnv(t)
	tbl := env.sh.Table()
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()

	prev, aborted := tbl.coldIdxReadState()
	got, err := idx.GetItemsBatch(keys[:1], prev, aborted)
	require.NoError(t, err)
	require.True(t, got[0].Found)
	ent := got[0].Entry

	firstDest := coldqueue.ColdLocHint{
		BlockID: ent.ColdLoc.BlockID + 10, BlockEpoch: ent.ColdLoc.BlockEpoch + 1,
		BlockType: coldqueue.BlockTypeWheelBucket, SlotOrPage: 1, Valid: true,
	}
	secondDest := coldqueue.ColdLocHint{
		BlockID: ent.ColdLoc.BlockID + 11, BlockEpoch: ent.ColdLoc.BlockEpoch + 2,
		BlockType: coldqueue.BlockTypeWheelBucket, SlotOrPage: 2, Valid: true,
	}
	base := coldqueue.Relocation{
		ColdIndexKey: coldqueue.ColdIndexKey{
			ItemIDHash: ent.ItemIDHash, GroupID: ent.GroupID, PointerHash: ent.PointerHash,
			EnqueueLSN: ent.EnqueueLSN, LastMutLSN: ent.MutLSN,
		},
		VShard:  tbl.vshard,
		IsWheel: ent.IsWheel,
		AtMS:    ent.AtMS,
	}
	m1, m2 := base, base
	m1.Destination = firstDest
	m2.Destination = secondDest

	n, err := tbl.repairColdHintsLocked(t.Context(), []coldqueue.Relocation{m1, m2})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, uint64(1), tbl.pendingHintWrites)

	cur, aborted := tbl.coldIdxReadState()
	after, err := idx.GetItemsBatch(keys[:1], cur, aborted)
	require.NoError(t, err)
	require.True(t, after[0].Found)
	require.Equal(t, secondDest, after[0].Entry.ColdLoc)
}
