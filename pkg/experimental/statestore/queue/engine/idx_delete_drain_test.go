package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"runtime"
	"slices"
	"sort"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// drainCheckpointStore records the epoch of the last checkpoint that is on
// disk.  the delete tests compare each delete with it, not with the Table.
type drainCheckpointStore struct {
	*hookColdStore
	durableEpoch uint64
	writeErr     error
	afterWrite   func()
}

func (s *drainCheckpointStore) CutCheckpoint(vshard coldqueue.VShardID, ckpt coldqueue.CheckpointData) (coldqueue.CheckpointWriter, error) {
	snap, err := decodeCheckpointPayload(ckpt.Payload)
	if err != nil {
		return nil, err
	}
	w, err := s.hookColdStore.CutCheckpoint(vshard, ckpt)
	if err != nil {
		return nil, err
	}
	return ckptWriter{
		write: func(ctx context.Context) error {
			if s.writeErr != nil {
				return s.writeErr
			}
			if err := w.Write(ctx); err != nil {
				return err
			}
			s.durableEpoch = snap.ColdIdxCommittedEpoch
			if s.afterWrite != nil {
				s.afterWrite()
			}
			return nil
		},
		commit:  w.Commit,
		recycle: w.Recycle,
	}, nil
}

// drainColdIndex advances the clock for each deleted key and fails the test
// when a delete is not covered by the checkpoint on disk.
type drainColdIndex struct {
	*MemColdIndex
	t       *testing.T
	clk     *sim.SimClock
	store   *drainCheckpointStore
	keyCost time.Duration
	fail    func(keys []ColdIndexDeleteKey) error

	// lockRun is the delete time since the last unlock.
	lockRun    time.Duration
	maxLockRun time.Duration
	calls      int

	itemKeys    int
	shallowKeys int
	readyKeys   int
}

func (x *drainColdIndex) observeDelete(kind string, epoch uint64, n int) {
	if epoch == 0 || epoch > x.store.durableEpoch {
		x.t.Errorf("%s deletes %d keys at epoch %d, but the checkpoint on disk covers epoch %d", kind, n, epoch, x.store.durableEpoch)
	}
	if n > idxDeleteChunkKeys {
		x.t.Errorf("%s deletes %d keys in one call, limit is %d", kind, n, idxDeleteChunkKeys)
	}
	x.calls++
	x.lockRun += time.Duration(n) * x.keyCost
	x.maxLockRun = max(x.maxLockRun, x.lockRun)
	x.clk.Advance(time.Duration(n) * x.keyCost)
}

func (x *drainColdIndex) DeleteKeys(epoch uint64, keys []ColdIndexDeleteKey) error {
	x.observeDelete("DeleteKeys", epoch, len(keys))
	if x.fail != nil {
		if err := x.fail(keys); err != nil {
			return err
		}
	}
	x.itemKeys += len(keys)
	return x.MemColdIndex.DeleteKeys(epoch, keys)
}

func (x *drainColdIndex) DeleteShallowFIFOKeys(epoch uint64, keys []ShallowFIFOKey) error {
	x.observeDelete("DeleteShallowFIFOKeys", epoch, len(keys))
	x.shallowKeys += len(keys)
	return x.MemColdIndex.DeleteShallowFIFOKeys(epoch, keys)
}

func (x *drainColdIndex) DeleteReadyKeys(epoch uint64, ptrs []ColdReadyPtrKey, scopes []ColdReadyScopeKey) error {
	x.observeDelete("DeleteReadyKeys", epoch, len(ptrs)+len(scopes))
	x.readyKeys += len(ptrs) + len(scopes)
	return x.MemColdIndex.DeleteReadyKeys(epoch, ptrs, scopes)
}

type idxDrainEnv struct {
	t     *testing.T
	sh    *Shard
	tbl   *Table
	clk   *sim.SimClock
	idx   *drainColdIndex
	store *drainCheckpointStore
	seq   uint64
}

func newIdxDrainEnv(t *testing.T, keyCost time.Duration) *idxDrainEnv {
	t.Helper()
	idx := &drainColdIndex{
		MemColdIndex: NewMemColdIndex(),
		t:            t,
		keyCost:      keyCost,
	}
	store := &drainCheckpointStore{}
	sh, tbl, clk, _, hc, _ := openHookColdEnv(t, 9100, nil, func(o *ShardOptions) {
		store.hookColdStore = o.Cold.(*hookColdStore)
		o.Cold = store
		o.ColdIndex = idx
	})
	require.NotNil(t, hc)
	idx.clk = clk
	idx.store = store
	return &idxDrainEnv{
		t:     t,
		sh:    sh,
		tbl:   tbl,
		clk:   clk,
		idx:   idx,
		store: store,
	}
}

// enqueue moves appliedLSN, so the next checkpoint has new work to save.
func (e *idxDrainEnv) enqueue() {
	e.t.Helper()
	e.seq++
	now := e.clk.NowMS()
	_, err := e.tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: makePtr(7, e.seq, e.seq),
		ItemID:  fmt.Appendf(nil, "live-%d", e.seq),
		GroupID: makeGroupIDWithTS(now, e.seq),
		AtMS:    now,
		Payload: []byte("p"),
	})
	require.NoError(e.t, err)
}

// checkpoint saves one checkpoint and requires that it is on disk.
func (e *idxDrainEnv) checkpoint(ctx context.Context) coldqueue.CheckpointData {
	e.t.Helper()
	e.enqueue()
	ckpt, wrote, err := e.tbl.SpillAndCheckpoint(ctx, e.tbl.AppliedLSN())
	require.NoError(e.t, err)
	require.True(e.t, wrote)
	require.Equal(e.t, e.tbl.AppliedLSN(), e.tbl.CheckpointLSN())
	require.Equal(e.t, e.store.durableEpoch, e.tbl.committedSpillEpoch.Load())
	return ckpt
}

// checkpointNoDeletes saves a checkpoint and cancels its context before the
// deletes start.
func (e *idxDrainEnv) checkpointNoDeletes() {
	e.t.Helper()
	before := e.idx.itemKeys
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := e.store.afterWrite
	e.store.afterWrite = cancel
	e.checkpoint(ctx)
	e.store.afterWrite = old
	require.Equal(e.t, before, e.idx.itemKeys)
}

// maintain uses the WAL floor of the last checkpoint, as the shard does after
// it reclaims the WAL.
func (e *idxDrainEnv) maintain() {
	e.t.Helper()
	var walFloor uint64
	if ckpt := e.tbl.CheckpointLSN(); ckpt > 0 {
		walFloor = ckpt + 1
	}
	_, err := e.tbl.MaintainCold(context.Background(), e.clk.NowMS(), walFloor, 0)
	require.NoError(e.t, err)
}

func drainItemKey(i uint64) queue.ItemKey {
	return queue.HashItemID(binary.BigEndian.AppendUint64([]byte("drain-"), i))
}

func drainDeleteKeys(from, n int, mutLSN uint64) []ColdIndexDeleteKey {
	out := make([]ColdIndexDeleteKey, n)
	for i := range out {
		out[i] = ColdIndexDeleteKey{
			ItemIDHash: drainItemKey(uint64(from + i)),
			GroupID:    makeGroupIDWithTS(1_000, uint64(from+i)),
			MaxMutLSN:  mutLSN,
		}
	}
	return out
}

// retire queues deletes for n items that start at from.
func (e *idxDrainEnv) retire(from, n int, mutLSN uint64) {
	e.tbl.coldGateMu.Lock()
	defer e.tbl.coldGateMu.Unlock()
	e.tbl.queuePendingIdxDeletesLocked(drainDeleteKeys(from, n, mutLSN))
}

// put writes one index record for each item at a new epoch.
func (e *idxDrainEnv) put(from, n int, mutLSN uint64) {
	e.t.Helper()
	ents := make([]ColdIndexEntry, n)
	for i, k := range drainDeleteKeys(from, n, mutLSN) {
		ents[i] = ColdIndexEntry{
			ItemIDHash: k.ItemIDHash,
			GroupID:    k.GroupID,
			AtMS:       1,
			EnqueueLSN: 1,
			MutLSN:     mutLSN,
		}
	}
	e.tbl.coldGateMu.Lock()
	defer e.tbl.coldGateMu.Unlock()
	ep := e.tbl.allocStagedEpochLocked()
	require.NoError(e.t, e.tbl.coldIdx.PutBatch(ep, ents))
	e.tbl.publishStagedEpochLocked(ep)
}

func (e *idxDrainEnv) retireShallowAndReady(from, shallow, ptrs, scopes int) {
	var (
		sk []ShallowFIFOKey
		pk []ColdReadyPtrKey
		rk []ColdReadyScopeKey
	)
	for i := range shallow {
		sk = append(sk, ShallowFIFOKey{
			Lane:       coldqueue.LaneNormal,
			AtMS:       int64(from + i),
			ItemIDHash: drainItemKey(uint64(from + i)),
			MaxMutLSN:  1,
		})
	}
	for i := range ptrs {
		pk = append(pk, ColdReadyPtrKey{
			MinAtMS: int64(from + i),
		})
	}
	for i := range scopes {
		rk = append(rk, ColdReadyScopeKey{
			MinAtMS: int64(from + i),
		})
	}
	t := e.tbl
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	ep := t.allocStagedEpochLocked()
	t.recordPendingIdxDeleteBatchLocked(ep, nil, sk)
	t.recordPendingReadyIdxDeletesLocked(ep, pk, rk)
	t.publishStagedEpochLocked(ep)
}

// checkQueue recounts pendingIdxDeletes and compares the result with the
// gauges and the masks.
func (e *idxDrainEnv) checkQueue() {
	e.t.Helper()
	t := e.tbl
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	var (
		keys   int
		bytes  int64
		oldest uint64
	)
	perItem := make(map[queue.ItemKey]int)
	for i := range t.pendingIdxDeletes {
		b := &t.pendingIdxDeletes[i]
		n, sz := b.size()
		require.NotZero(e.t, n, "an empty batch stays in the queue")
		keys += n
		bytes += sz
		if oldest == 0 || b.upToEpoch < oldest {
			oldest = b.upToEpoch
		}
		for _, k := range b.keys {
			perItem[k.ItemIDHash]++
			require.True(e.t, t.isColdIdxEntryRetired(k.ItemIDHash, b.upToEpoch, k.MaxMutLSN),
				"queued key at epoch %d has no mask", b.upToEpoch)
		}
	}
	failed := t.failedIdxDeletes
	require.LessOrEqual(e.t, failed, len(t.pendingIdxDeletes))
	for i := range t.pendingIdxDeletes {
		ep := t.pendingIdxDeletes[i].upToEpoch
		if i < failed {
			require.LessOrEqual(e.t, ep, t.committedSpillEpoch.Load(), "a batch without a checkpoint cannot fail")
		} else if i > failed {
			require.GreaterOrEqual(e.t, ep, t.pendingIdxDeletes[i-1].upToEpoch, "the queue must be in epoch order")
		}
	}
	require.Equal(e.t, failed > 0, t.lastIdxDeleteErr.Load() != nil, "the error must exist exactly while a failed batch is queued")
	st := t.ColdGateStats()
	require.Equal(e.t, int64(keys), st.PendingIndexDeleteKeys)
	require.Equal(e.t, bytes, st.PendingIndexDeleteBytes)
	require.Equal(e.t, oldest, st.OldestPendingIndexDeleteEpoch)
	require.Equal(e.t, keys > 0, t.hasPendingIdxDeletes.Load())

	t.pendingIdxRetiredMu.RLock()
	defer t.pendingIdxRetiredMu.RUnlock()
	require.Len(e.t, t.pendingIdxRetired, len(perItem), "a mask remains without a queued key")
	for id, n := range perItem {
		require.Equal(e.t, n, t.pendingIdxRetired[id].pending)
	}
}

// itemRecords lists the item and group records without their epochs, because
// two runs can use different epochs for the same record.
func (e *idxDrainEnv) itemRecords() []string {
	m := e.idx.MemColdIndex
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id, byEpoch := range m.items {
		for _, ent := range byEpoch {
			out = append(out, fmt.Sprintf("i %x %d %v", id, ent.MutLSN, ent.deleted))
		}
	}
	for gid, items := range m.groups {
		for id, byEpoch := range items {
			for _, ent := range byEpoch {
				out = append(out, fmt.Sprintf("g %x %x %d %v", gid, id, ent.MutLSN, ent.deleted))
			}
		}
	}
	sort.Strings(out)
	return out
}

// stepsFor returns the number of steps until used reaches limit.
func stepsFor(limit, step time.Duration) int {
	return int((limit + step - 1) / step)
}

// drainStepKeys returns the number of keys in a full step.
func drainStepKeys(keyCost time.Duration) int {
	n := 0
	for n < idxDeleteStepKeys && time.Duration(n)*keyCost < idxDeleteStepLocked {
		n += idxDeleteChunkKeys
	}
	return n
}

func TestIdxDeleteDrain_CheckpointStopsAtLockBudget(t *testing.T) {
	const keyCost = time.Millisecond
	e := newIdxDrainEnv(t, keyCost)
	stepKeys := drainStepKeys(keyCost)
	steps := stepsFor(checkpointIdxDeleteLocked, time.Duration(stepKeys)*keyCost)
	total := (steps + 3) * stepKeys
	e.put(0, total, 1)
	e.retire(0, total, 1)

	before := e.tbl.CheckpointLSN()
	e.checkpoint(context.Background())
	require.Greater(t, e.tbl.CheckpointLSN(), before)
	require.Equal(t, steps*stepKeys, e.idx.itemKeys)
	st := e.tbl.ColdGateStats()
	require.Equal(t, int64(total-e.idx.itemKeys), st.PendingIndexDeleteKeys)
	require.Equal(t, uint64(1), st.IndexDeleteBudgetExhausted)
	require.NoError(t, e.tbl.LastColdIdxError())
	e.checkQueue()

	// no new checkpoint is needed to delete the keys that remain.
	passes := 0
	for e.tbl.hasPendingIdxDeletes.Load() {
		before := e.idx.itemKeys
		e.maintain()
		require.Greater(t, e.idx.itemKeys, before)
		e.checkQueue()
		passes++
	}
	require.Positive(t, passes)
	require.Equal(t, total, e.idx.itemKeys)
	require.Empty(t, e.itemRecords())
}

func TestIdxDeleteDrain_CanceledAfterCheckpointIsSuccess(t *testing.T) {
	const total = 3 * idxDeleteStepKeys
	runs := map[string]func(e *idxDrainEnv, ctx context.Context) uint64{
		"SpillAndCheckpoint": func(e *idxDrainEnv, ctx context.Context) uint64 {
			return e.checkpoint(ctx).CheckpointLSN
		},
		"Adapter": func(e *idxDrainEnv, ctx context.Context) uint64 {
			e.enqueue()
			res := e.sh.adapter.Checkpoint(ctx, e.tbl.AppliedLSN(), nil)
			require.NoError(e.t, res.Err)
			require.False(e.t, res.Deferred)
			return res.CoveredLSN
		},
	}
	for name, run := range runs {
		// the context expires before the first step or between two steps.
		for _, stepsDone := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s_%d_steps", name, stepsDone), func(t *testing.T) {
				e := newIdxDrainEnv(t, time.Microsecond)
				e.retire(0, total, 1)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if stepsDone == 0 {
					e.store.afterWrite = cancel
				} else {
					e.tbl.setIdxDeleteBetweenStepsHook(cancel)
				}
				covered := run(e, ctx)
				require.Error(t, ctx.Err())
				require.Equal(t, e.tbl.AppliedLSN(), covered)
				require.Equal(t, covered, e.tbl.CheckpointLSN())
				require.Equal(t, stepsDone*idxDeleteStepKeys, e.idx.itemKeys)
				require.Equal(t, uint64(1), e.tbl.ColdGateStats().IndexDeleteBudgetExhausted)
				require.NoError(t, e.tbl.LastColdIdxError())
				e.checkQueue()

				e.maintain()
				require.Equal(t, total, e.idx.itemKeys)
				e.checkQueue()
			})
		}
	}
}

func TestIdxDeleteDrain_WaitUsesTotalLimitOnly(t *testing.T) {
	const (
		keyCost = time.Microsecond
		wait    = checkpointIdxDeleteTotal/3 + time.Millisecond
	)
	e := newIdxDrainEnv(t, keyCost)
	// the first step does not wait.  each later step adds one wait, and the
	// wait that reaches the limit does not start a step.
	steps := stepsFor(checkpointIdxDeleteTotal, wait)
	total := (steps + 2) * idxDeleteStepKeys
	e.retire(0, total, 1)
	waits := 0
	e.tbl.setIdxDeleteBetweenStepsHook(func() {
		// another session keeps the lock while the next step waits for it.
		waits++
		locked := make(chan struct{})
		go func() {
			e.tbl.coldGateMu.Lock()
			close(locked)
			e.clk.Advance(wait)
			e.tbl.coldGateMu.Unlock()
		}()
		<-locked
	})
	e.checkpoint(context.Background())
	// the last hook also starts a wait.  stop it before the next assertion.
	e.tbl.coldGateMu.Lock()
	e.tbl.coldGateMu.Unlock() //nolint:staticcheck

	require.Equal(t, steps, waits)
	require.Equal(t, steps*idxDeleteStepKeys, e.idx.itemKeys)
	st := e.tbl.ColdGateStats()
	require.Equal(t, uint64(1), st.IndexDeleteBudgetExhausted)
	require.Equal(t, uint64(steps), st.Phases[ColdGateIndexDelete].Count)
	require.Equal(t, time.Duration(steps*idxDeleteStepKeys)*keyCost, st.Phases[ColdGateIndexDelete].Total)
	require.Less(t, st.Phases[ColdGateIndexDelete].Total, checkpointIdxDeleteLocked)
}

func TestIdxDeleteDrain_LateStepDoesNotStart(t *testing.T) {
	e := newIdxDrainEnv(t, time.Microsecond)
	e.retire(0, 4*idxDeleteStepKeys, 1)
	hooks := 0
	e.tbl.setIdxDeleteBetweenStepsHook(func() {
		hooks++
		e.clk.Advance(checkpointIdxDeleteTotal + time.Second)
	})
	e.checkpoint(context.Background())
	require.Equal(t, 1, hooks)
	require.Equal(t, idxDeleteStepKeys, e.idx.itemKeys)
	require.Equal(t, uint64(1), e.tbl.ColdGateStats().IndexDeleteBudgetExhausted)
	e.checkQueue()
}

func TestIdxDeleteDrain_WaitEndsAtTotalLimit(t *testing.T) {
	e := newIdxDrainEnv(t, time.Microsecond)
	e.retire(0, 4*idxDeleteStepKeys, 1)
	e.enqueue()
	release := make(chan struct{})
	unlocked := make(chan struct{})
	waits := 0
	e.tbl.setIdxDeleteBetweenStepsHook(func() {
		waits++
		if waits > 1 {
			return
		}
		locked := make(chan struct{})
		go func() {
			defer close(unlocked)
			e.tbl.coldGateMu.Lock()
			defer e.tbl.coldGateMu.Unlock()
			close(locked)
			// small advances let the drain wait for the lock before the limit.
			for range 100 {
				e.clk.Advance(checkpointIdxDeleteTotal / 100)
				time.Sleep(100 * time.Microsecond)
			}
			<-release
		}()
		<-locked
	})
	type result struct {
		wrote bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		_, wrote, err := e.tbl.SpillAndCheckpoint(context.Background(), e.tbl.AppliedLSN())
		done <- result{
			wrote: wrote,
			err:   err,
		}
	}()
	var (
		res     result
		stalled bool
	)
	select {
	case res = <-done:
	case <-time.After(20 * time.Second):
		stalled = true
	}
	close(release)
	if stalled {
		res = <-done
	}
	require.False(t, stalled, "the checkpoint still waits for coldGateMu after the total limit")
	require.NoError(t, res.err)
	require.True(t, res.wrote)
	require.Equal(t, 1, waits)
	<-unlocked
	require.Equal(t, idxDeleteStepKeys, e.idx.itemKeys)
	require.Equal(t, uint64(1), e.tbl.ColdGateStats().IndexDeleteBudgetExhausted)
	e.checkQueue()
}

// a large backlog must not make one step longer.  claims wait for the full
// step.
func TestIdxDeleteDrain_BacklogDoesNotGrowStep(t *testing.T) {
	const (
		keyCost     = time.Millisecond
		committed   = 4096
		uncommitted = 120_000
		batch       = 1000
		maxLock     = idxDeleteStepLocked + idxDeleteChunkKeys*keyCost
	)
	e := newIdxDrainEnv(t, keyCost)
	e.retire(0, committed, 1)
	e.checkpointNoDeletes()
	for from := committed; from < committed+uncommitted; from += batch {
		e.retire(from, batch, 1)
	}
	hooks := 0
	e.tbl.setIdxDeleteBetweenStepsHook(func() {
		hooks++
		e.idx.lockRun = 0
	})
	passes := 0
	for e.idx.itemKeys < committed {
		before := e.idx.itemKeys
		e.idx.lockRun = 0
		e.maintain()
		require.Greater(t, e.idx.itemKeys, before)
		passes++
	}
	require.Equal(t, committed, e.idx.itemKeys)
	require.Equal(t, int64(uncommitted), e.tbl.ColdGateStats().PendingIndexDeleteKeys)
	require.Positive(t, e.idx.maxLockRun)
	require.LessOrEqual(t, e.idx.maxLockRun, maxLock)
	require.GreaterOrEqual(t, hooks+passes, committed/drainStepKeys(keyCost))
	ph := e.tbl.ColdGateStats().Phases[ColdGateIndexDelete]
	require.Equal(t, time.Duration(committed)*keyCost, ph.Total)
	require.Equal(t, e.idx.maxLockRun, ph.RecentMax)
	e.checkQueue()
}

// passes that stop with keys left get larger limits, so the backlog shrinks
// without longer steps.
func TestIdxDeleteDrain_MaintainLimitsGrowAndReset(t *testing.T) {
	const keyCost = 100 * time.Microsecond
	e := newIdxDrainEnv(t, keyCost)
	stepKeys := drainStepKeys(keyCost)
	passKeys := func(scale int) int {
		limit := time.Duration(scale) * maintainIdxDeleteLocked
		return stepsFor(limit, time.Duration(stepKeys)*keyCost) * stepKeys
	}
	var want []int
	total := 0
	for scale := 1; ; scale = min(2*scale, maintainIdxDeleteMaxScale) {
		want = append(want, passKeys(scale))
		total += passKeys(scale)
		if len(want) > 2 && want[len(want)-2] == passKeys(scale) {
			break
		}
	}
	require.Greater(t, want[1], want[0])
	require.Equal(t, passKeys(maintainIdxDeleteMaxScale), want[len(want)-1])

	e.retire(0, total+stepKeys, 1)
	e.checkpointNoDeletes()
	for i, n := range want {
		before := e.idx.itemKeys
		e.maintain()
		require.Equal(t, n, e.idx.itemKeys-before, "pass %d", i)
	}
	e.maintain()
	require.False(t, e.tbl.hasPendingIdxDeletes.Load())

	e.retire(total+stepKeys, total, 1)
	e.checkpointNoDeletes()
	before := e.idx.itemKeys
	e.maintain()
	require.Equal(t, want[0], e.idx.itemKeys-before, "a pass that finished must reset the limits")
}

func TestIdxDeleteDrain_UncommittedQueueCostsNothing(t *testing.T) {
	const (
		small = 500
		large = 500_000
		// a step that reads the full queue is about 1000 times slower on the
		// large queue.
		maxRatio = 50
	)
	measure := func(n int) (allocs float64, fastest time.Duration) {
		e := newIdxDrainEnv(t, 0)
		e.checkpoint(context.Background())
		e.tbl.coldGateMu.Lock()
		defer e.tbl.coldGateMu.Unlock()
		keys := drainDeleteKeys(0, 1, 1)
		first := e.tbl.currentSpillEpoch.Load()
		require.Greater(t, first, e.store.durableEpoch)
		for i := range n {
			e.tbl.appendPendingIdxDeletesLocked(pendingIdxDeleteBatch{
				upToEpoch: first + uint64(i),
				keys:      keys,
			})
		}
		step := func() {
			var pass idxDeletePass
			if _, ok := e.tbl.claimNextIdxDeleteLocked(&pass, idxDeleteStepKeys); ok {
				t.Error("a step without a covered key reports more work")
			}
		}
		allocs = testing.AllocsPerRun(20, step)
		fastest = time.Hour
		for range 20 {
			at := time.Now()
			for range 50 {
				step()
			}
			fastest = min(fastest, time.Since(at))
		}
		require.Zero(t, e.idx.calls)
		require.Len(t, e.tbl.pendingIdxDeletes, n)
		require.Equal(t, int64(n), e.tbl.ColdGateStats().PendingIndexDeleteKeys)
		require.Equal(t, first, e.tbl.ColdGateStats().OldestPendingIndexDeleteEpoch)
		return allocs, fastest
	}
	smallAllocs, smallTime := measure(small)
	largeAllocs, largeTime := measure(large)
	t.Logf("%d batches: %v allocs, %v.  %d batches: %v allocs, %v", small, smallAllocs, smallTime, large, largeAllocs, largeTime)
	require.Equal(t, smallAllocs, largeAllocs)
	require.Less(t, largeTime, maxRatio*max(smallTime, time.Microsecond))
}

func TestIdxDeleteDrain_BacklogLevelsOff(t *testing.T) {
	const (
		keyCost   = 100 * time.Microsecond
		passes    = 10
		intervals = 24
		batch     = 500

		// the keys that the lock limits allow in one interval.
		checkpointCap  = int(checkpointIdxDeleteLocked / keyCost)
		maintainCap    = passes * int(maintainIdxDeleteLocked/keyCost)
		maintainMaxCap = maintainIdxDeleteMaxScale * maintainCap
		retired        = checkpointCap + maintainMaxCap/4
		surplus        = checkpointCap + maintainMaxCap - retired
		// the burst needs several intervals of the largest limits.
		burst = 3 * surplus
	)
	require.Greater(t, retired, checkpointCap+maintainCap, "the first MaintainCold limits must not be sufficient")

	e := newIdxDrainEnv(t, keyCost)
	next := 0
	retire := func(n int) {
		for n > 0 {
			k := min(n, batch)
			e.retire(next, k, 1)
			next += k
			n -= k
		}
	}
	retire(burst + retired)
	backlog := make([]int64, 0, intervals)
	for range intervals {
		e.checkpoint(context.Background())
		for p := range passes {
			e.maintain()
			retire(retired*(p+1)/passes - retired*p/passes)
		}
		backlog = append(backlog, e.tbl.ColdGateStats().PendingIndexDeleteKeys)
	}
	e.checkQueue()
	t.Logf("retired per interval %d, burst %d, backlog %v", retired, burst, backlog)

	require.Greater(t, backlog[0], int64(retired), "the burst must last more than one interval")
	require.LessOrEqual(t, slices.Max(backlog), int64(burst+retired))
	// keys of the last interval wait for the next checkpoint.  all older keys
	// must be deleted.
	for _, n := range backlog[intervals/2:] {
		require.Equal(t, int64(retired), n)
	}
	require.Positive(t, e.tbl.ColdGateStats().IndexDeleteBudgetExhausted)
	require.Equal(t, burst+intervals*retired, e.idx.itemKeys)
}

// drainOverlapScenario writes item 0 three times and retires two of the
// copies in different batches.  the third copy stays live.
func drainOverlapScenario(e *idxDrainEnv) (items int) {
	const n = 2 * idxDeleteStepKeys
	e.put(0, n, 10)
	e.retire(0, n, 10)
	e.put(0, 1, 20)
	e.put(n, n, 20)
	e.tbl.coldGateMu.Lock()
	e.tbl.queuePendingIdxDeletesLocked(append(drainDeleteKeys(n, n, 20), drainDeleteKeys(0, 1, 20)...))
	e.tbl.coldGateMu.Unlock()
	e.put(0, 1, 30)
	return 2 * n
}

func TestIdxDeleteDrain_CheckpointAndMaintainInterleave(t *testing.T) {
	// the reference deletes each batch in one call.
	ref := newIdxDrainEnv(t, 0)
	drainOverlapScenario(ref)
	ref.checkpointNoDeletes()
	ref.tbl.coldGateMu.Lock()
	for _, b := range ref.tbl.pendingIdxDeletes {
		require.NoError(t, ref.idx.MemColdIndex.DeleteKeys(b.upToEpoch, b.keys))
	}
	ref.tbl.coldGateMu.Unlock()
	want := ref.itemRecords()
	require.Len(t, want, 2, "only the live copy of item 0 remains as an item and a group record")

	// one step uses the full first limit of MaintainCold, so a pass that runs in
	// a hook leaves keys for its caller.
	const keyCost = maintainIdxDeleteLocked/idxDeleteChunkKeys + time.Microsecond
	stepKeys := drainStepKeys(keyCost)
	require.Equal(t, 1, stepsFor(maintainIdxDeleteLocked, time.Duration(stepKeys)*keyCost))

	type runner struct {
		name  string
		outer func(e *idxDrainEnv)
		inner func(e *idxDrainEnv)
	}
	adapterCheckpoint := func(e *idxDrainEnv) {
		// this path does not lock Table.reclaimMu, so MaintainCold can run in
		// the hook.
		e.enqueue()
		res := e.sh.adapter.Checkpoint(context.Background(), e.tbl.AppliedLSN(), nil)
		require.NoError(e.t, res.Err)
		require.False(e.t, res.Deferred)
	}
	for _, r := range []runner{
		{
			name:  "maintain_inside_checkpoint",
			outer: adapterCheckpoint,
			inner: func(e *idxDrainEnv) { e.maintain() },
		},
		{
			name: "checkpoint_inside_maintain",
			outer: func(e *idxDrainEnv) {
				e.checkpointNoDeletes()
				e.maintain()
			},
			inner: func(e *idxDrainEnv) { e.checkpoint(context.Background()) },
		},
	} {
		t.Run(r.name, func(t *testing.T) {
			e := newIdxDrainEnv(t, keyCost)
			total := drainOverlapScenario(e)
			item := drainItemKey(0)
			var (
				inHook      bool
				innerRuns   int
				overlapSeen int
			)
			check := func() {
				e.checkQueue()
				e.tbl.coldGateMu.Lock()
				defer e.tbl.coldGateMu.Unlock()
				e.tbl.pendingIdxRetiredMu.RLock()
				it := e.tbl.pendingIdxRetired[item]
				e.tbl.pendingIdxRetiredMu.RUnlock()
				if it.pending == 1 {
					overlapSeen++
					require.True(t, e.tbl.isColdIdxEntryRetired(item, 1, 20))
				}
				// the live copy has a newer epoch than both retirements.
				require.False(t, e.tbl.isColdIdxEntryRetired(item, e.tbl.currentSpillEpoch.Load(), 30))
			}
			e.tbl.setIdxDeleteBetweenStepsHook(func() {
				check()
				if inHook {
					return
				}
				inHook = true
				defer func() { inHook = false }()
				before := e.idx.itemKeys
				r.inner(e)
				if e.idx.itemKeys > before {
					innerRuns++
				}
				check()
			})
			r.outer(e)
			for i := 0; e.tbl.hasPendingIdxDeletes.Load(); i++ {
				require.Less(t, i, total/stepKeys+1)
				e.maintain()
			}
			require.Positive(t, innerRuns, "both callers must delete keys")
			require.Positive(t, overlapSeen, "the first key of item 0 must be deleted before its second key")
			e.tbl.pendingIdxRetiredMu.RLock()
			require.Empty(t, e.tbl.pendingIdxRetired)
			e.tbl.pendingIdxRetiredMu.RUnlock()
			require.Equal(t, total+1, e.idx.itemKeys, "each key must be deleted one time")
			require.Equal(t, want, e.itemRecords())
			e.checkQueue()
		})
	}
}

func TestIdxDeleteDrain_NeverDeletesAboveCommittedEpoch(t *testing.T) {
	const n = idxDeleteStepKeys + 10
	e := newIdxDrainEnv(t, 0)
	retireAll := func(from int) {
		e.retire(from, n, 1)
		e.retireShallowAndReady(from, n, n, n)
	}
	deleted := func() int {
		return e.idx.itemKeys + e.idx.shallowKeys + e.idx.readyKeys
	}

	// no checkpoint covers these keys.
	retireAll(0)
	e.maintain()
	require.Zero(t, deleted())

	// a failed checkpoint write does not cover them.
	errWrite := fmt.Errorf("injected checkpoint write error: %w", ErrColdIndexDraining)
	e.store.writeErr = errWrite
	committed := e.tbl.committedSpillEpoch.Load()
	e.enqueue()
	_, wrote, err := e.tbl.SpillAndCheckpoint(context.Background(), e.tbl.AppliedLSN())
	require.ErrorIs(t, err, errWrite)
	require.False(t, wrote)
	require.Equal(t, committed, e.tbl.committedSpillEpoch.Load())
	e.maintain()
	require.Zero(t, deleted())
	e.checkQueue()

	// keys retired between two steps stay queued until the next checkpoint.
	e.store.writeErr = nil
	retiredInHook := false
	e.tbl.setIdxDeleteBetweenStepsHook(func() {
		if !retiredInHook {
			retiredInHook = true
			retireAll(n)
		}
	})
	e.checkpoint(context.Background())
	require.True(t, retiredInHook)
	require.Equal(t, n, e.idx.itemKeys)
	require.Equal(t, n, e.idx.shallowKeys)
	require.Equal(t, 2*n, e.idx.readyKeys)
	require.Equal(t, int64(4*n), e.tbl.ColdGateStats().PendingIndexDeleteKeys)
	require.Greater(t, e.tbl.ColdGateStats().OldestPendingIndexDeleteEpoch, e.store.durableEpoch)
	e.maintain()
	require.Equal(t, 4*n, deleted())
	e.checkQueue()

	e.checkpoint(context.Background())
	require.Equal(t, 8*n, deleted())
	e.checkQueue()
}

func TestIdxDeleteDrain_RetryKeepsNewerHydrationError(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	errDelete := errors.New("injected delete error")
	errHydrate := errors.New("injected hydration error")
	e.retire(0, 10, 1)
	e.idx.fail = func([]ColdIndexDeleteKey) error { return errDelete }
	e.checkpoint(context.Background())
	require.ErrorIs(t, e.tbl.LastColdIdxError(), errDelete)
	require.ErrorIs(t, e.sh.BackgroundError(), errDelete)
	e.checkQueue()

	e.tbl.recordColdIdxRetryErr(errHydrate)
	e.idx.fail = nil
	e.maintain()
	require.Equal(t, 10, e.idx.itemKeys)
	require.Nil(t, e.tbl.lastIdxDeleteErr.Load())
	require.ErrorIs(t, e.tbl.LastColdIdxError(), errHydrate)
	require.ErrorIs(t, e.sh.BackgroundError(), errHydrate)

	e.checkpoint(context.Background())
	require.NoError(t, e.tbl.LastColdIdxError())
	require.NoError(t, e.sh.BackgroundError())
}

func TestIdxDeleteDrain_CheckpointClearsOnlyOlderErrors(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	errBefore := errors.New("error before the checkpoint")
	errDuring := errors.New("error during the checkpoint")
	// queued deletes must not prevent the clear.
	e.retire(0, 10, 1)
	e.tbl.recordColdIdxRetryErr(errBefore)
	e.checkpointNoDeletes()
	require.True(t, e.tbl.hasPendingIdxDeletes.Load())
	require.NoError(t, e.tbl.LastColdIdxError())

	e.tbl.recordColdIdxRetryErr(errBefore)
	e.store.afterWrite = func() { e.tbl.recordColdIdxRetryErr(errDuring) }
	e.checkpoint(context.Background())
	require.ErrorIs(t, e.tbl.LastColdIdxError(), errDuring)

	e.store.afterWrite = nil
	e.checkpoint(context.Background())
	require.NoError(t, e.tbl.LastColdIdxError())

	// a checkpoint that fails does not clear the error.
	e.tbl.recordColdIdxRetryErr(errBefore)
	e.store.writeErr = errors.New("injected checkpoint write error")
	e.enqueue()
	_, _, err := e.tbl.SpillAndCheckpoint(context.Background(), e.tbl.AppliedLSN())
	require.Error(t, err)
	require.ErrorIs(t, e.tbl.LastColdIdxError(), errBefore)
}

func TestIdxDeleteDrain_FailingBatchDoesNotStopOthers(t *testing.T) {
	const (
		batches = 6
		n       = 20
		bad     = 2
	)
	e := newIdxDrainEnv(t, 0)
	errDelete := errors.New("injected delete error")
	poison := drainItemKey(bad * n)
	failures := 0
	e.idx.fail = func(keys []ColdIndexDeleteKey) error {
		for _, k := range keys {
			if k.ItemIDHash == poison {
				failures++
				return errDelete
			}
		}
		return nil
	}
	for i := range batches {
		e.retire(i*n, n, 1)
	}
	e.checkpoint(context.Background())
	require.Equal(t, bad*n, e.idx.itemKeys, "the pass stops at the failed batch")
	e.maintain()
	require.Equal(t, (batches-1)*n, e.idx.itemKeys)
	require.Greater(t, failures, 1, "each pass must try the bad batch again")
	e.checkQueue()

	// one pass deletes all new keys while the bad batch remains.
	for i := batches; i < 2*batches; i++ {
		e.retire(i*n, n, 1)
		before := failures
		e.checkpoint(context.Background())
		require.Equal(t, i*n, e.idx.itemKeys)
		require.Greater(t, failures, before)
		require.Equal(t, int64(n), e.tbl.ColdGateStats().PendingIndexDeleteKeys)
		require.ErrorIs(t, e.sh.BackgroundError(), errDelete)
		e.checkQueue()
	}

	e.idx.fail = nil
	e.maintain()
	require.NoError(t, e.sh.BackgroundError())
	require.Equal(t, 2*batches*n, e.idx.itemKeys)
	e.checkQueue()
}

func TestIdxDeleteDrain_SeveralBadChunks(t *testing.T) {
	const (
		n    = idxDeleteChunkKeys
		bad  = 5
		good = 10
	)
	e := newIdxDrainEnv(t, 0)
	errDelete := errors.New("injected delete error")
	badChunks := make(map[queue.ItemKey]bool)
	for i := range bad {
		badChunks[drainItemKey(uint64(i*n+7))] = true
	}
	e.idx.fail = func(keys []ColdIndexDeleteKey) error {
		for _, k := range keys {
			if badChunks[k.ItemIDHash] {
				return errDelete
			}
		}
		return nil
	}
	for i := range bad + good {
		e.retire(i*n, n, 1)
	}
	e.checkpoint(context.Background())
	// each pass can find one new bad chunk.
	for range bad {
		e.maintain()
		e.checkQueue()
	}
	require.Equal(t, good*n, e.idx.itemKeys)
	require.Equal(t, bad, e.tbl.failedIdxDeletes)

	// known bad chunks do not stop new keys in any pass.
	next := bad + good
	for range 3 * bad {
		e.retire(next*n, n, 1)
		next++
		e.checkpoint(context.Background())
		require.Equal(t, (next-bad)*n, e.idx.itemKeys)
		require.ErrorIs(t, e.sh.BackgroundError(), errDelete)
		e.checkQueue()
	}

	// the chunks recover one at a time.  new keys arrive in each interval, and
	// each pass tries a different failed chunk.
	for i := bad - 1; i >= 0; i-- {
		require.ErrorIs(t, e.sh.BackgroundError(), errDelete)
		delete(badChunks, drainItemKey(uint64(i*n+7)))
		for passes := 0; e.tbl.failedIdxDeletes > i; passes++ {
			require.LessOrEqual(t, passes, bad)
			e.retire(next*n, n, 1)
			next++
			e.checkpoint(context.Background())
			e.checkQueue()
		}
	}
	require.NoError(t, e.sh.BackgroundError())
	require.Equal(t, next*n, e.idx.itemKeys)
}

// a pass that never reaches the end of the queue must still try a failed
// batch, or the delete error stays under constant load.
func TestIdxDeleteDrain_FailedBatchDoesNotWaitForQueue(t *testing.T) {
	const keyCost = time.Millisecond
	e := newIdxDrainEnv(t, keyCost)
	errDelete := errors.New("injected delete error")
	e.idx.fail = func([]ColdIndexDeleteKey) error { return errDelete }
	e.retire(0, 10, 1)
	e.checkpoint(context.Background())
	require.Equal(t, 1, e.tbl.failedIdxDeletes)

	e.idx.fail = nil
	e.retire(10, 4*int(checkpointIdxDeleteLocked/keyCost), 1)
	e.checkpoint(context.Background())
	e.checkQueue()
	require.Equal(t, uint64(1), e.tbl.ColdGateStats().IndexDeleteBudgetExhausted)
	require.Positive(t, e.tbl.ColdGateStats().PendingIndexDeleteKeys)
	require.Zero(t, e.tbl.failedIdxDeletes)
	require.NoError(t, e.sh.BackgroundError())
}

func TestIdxDeleteDrain_ErrorStaysWhileFailedKeyIsQueued(t *testing.T) {
	const (
		n   = 4096
		bad = 400
	)
	e := newIdxDrainEnv(t, 0)
	errDelete := errors.New("injected delete error")
	badKey := drainItemKey(bad)
	failures := 0
	e.idx.fail = func(keys []ColdIndexDeleteKey) error {
		for _, k := range keys {
			if k.ItemIDHash == badKey {
				failures++
				return errDelete
			}
		}
		return nil
	}
	e.put(bad, 1, 1)
	e.retire(0, n, 1)
	e.retire(n, n, 1)
	stepsChecked := 0
	requireErr := func() {
		t.Helper()
		if failures > 0 {
			stepsChecked++
			require.Positive(t, e.tbl.pendingIdxRetired[badKey].pending)
			require.ErrorIs(t, e.tbl.LastColdIdxError(), errDelete)
		}
	}
	e.tbl.setIdxDeleteBetweenStepsHook(requireErr)
	e.checkpoint(context.Background())
	require.Positive(t, failures)
	requireErr()
	// only the call that contains the bad key remains.
	for passes := 0; e.idx.itemKeys < 2*n-idxDeleteChunkKeys; passes++ {
		require.Less(t, passes, 2*n/idxDeleteStepKeys)
		e.maintain()
		requireErr()
		e.checkQueue()
	}
	for range 3 {
		e.checkpoint(context.Background())
		e.maintain()
		requireErr()
		e.checkQueue()
	}
	require.Greater(t, stepsChecked, 6)
	require.Equal(t, 2*n-idxDeleteChunkKeys, e.idx.itemKeys)

	e.tbl.setIdxDeleteBetweenStepsHook(nil)
	e.idx.fail = nil
	e.maintain()
	require.NoError(t, e.tbl.LastColdIdxError())
	require.Equal(t, 2*n, e.idx.itemKeys)
	require.Empty(t, e.itemRecords())
	e.checkQueue()
}

func TestIdxDeleteDrain_LowerEpochKeepsOrder(t *testing.T) {
	const n = 10
	for _, withFailed := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed_batch_%v", withFailed), func(t *testing.T) {
			e := newIdxDrainEnv(t, 0)
			tbl := e.tbl
			errDelete := errors.New("injected delete error")
			if withFailed {
				e.idx.fail = func([]ColdIndexDeleteKey) error { return errDelete }
				e.retire(0, n, 1)
				e.checkpoint(context.Background())
				require.Equal(t, 1, tbl.failedIdxDeletes)
			}
			tbl.coldGateMu.Lock()
			low := tbl.allocStagedEpochLocked()
			mid := tbl.allocStagedEpochLocked()
			tbl.publishStagedEpochLocked(mid)
			tbl.coldGateMu.Unlock()
			e.checkpointNoDeletes()
			require.LessOrEqual(t, mid, e.store.durableEpoch)

			// the last two batches are covered by the checkpoint, but they arrive
			// behind a batch that is not.
			e.retire(n, n, 1)
			tbl.coldGateMu.Lock()
			tbl.recordPendingIdxDeleteBatchLocked(mid, drainDeleteKeys(2*n, n, 1), nil)
			tbl.recordPendingIdxDeleteBatchLocked(low, drainDeleteKeys(3*n, n, 1), nil)
			head := tbl.pendingIdxDeletes[tbl.failedIdxDeletes].upToEpoch
			tbl.coldGateMu.Unlock()
			require.Equal(t, low, head)
			e.checkQueue()

			e.idx.fail = nil
			want := 2 * n
			if withFailed {
				want += n
			}
			e.maintain()
			require.Equal(t, want, e.idx.itemKeys)
			require.Equal(t, int64(n), tbl.ColdGateStats().PendingIndexDeleteKeys)
			e.checkQueue()
			e.checkpoint(context.Background())
			require.Equal(t, want+n, e.idx.itemKeys)
			e.checkQueue()
		})
	}
}

func TestIdxDeleteDrain_OneFailureClearsUnderLoad(t *testing.T) {
	const n = 20
	e := newIdxDrainEnv(t, 0)
	errDelete := errors.New("injected delete error")
	failures := 0
	e.idx.fail = func([]ColdIndexDeleteKey) error {
		if failures == 0 {
			failures++
			return errDelete
		}
		return nil
	}
	next := 0
	retire := func() {
		e.retire(next, n, 1)
		next += n
	}
	retire()
	e.store.afterWrite = func() {
		// the checkpoint already locked coldGateMu.
		e.tbl.queuePendingIdxDeletesLocked(drainDeleteKeys(next, n, 1))
		next += n
	}
	e.checkpoint(context.Background())
	require.Equal(t, 1, failures)
	require.ErrorIs(t, e.sh.BackgroundError(), errDelete)

	e.maintain()
	require.True(t, e.tbl.hasPendingIdxDeletes.Load(), "new keys must wait for the next checkpoint")
	require.NoError(t, e.sh.BackgroundError())
	for range 3 {
		before := e.tbl.CheckpointLSN()
		e.checkpoint(context.Background())
		require.Greater(t, e.tbl.CheckpointLSN(), before, "the WAL floor must advance")
		e.maintain()
		require.True(t, e.tbl.hasPendingIdxDeletes.Load())
		require.NoError(t, e.sh.BackgroundError())
		e.checkQueue()
	}
}

func TestIdxDeleteDrain_GaugesMatchQueue(t *testing.T) {
	for seed := range int64(8) {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			e := newIdxDrainEnv(t, 500*time.Microsecond)
			errDelete := errors.New("injected delete error")
			e.idx.fail = func([]ColdIndexDeleteKey) error {
				if rng.Intn(8) == 0 {
					return errDelete
				}
				return nil
			}
			var (
				next     int
				ckpt     coldqueue.CheckpointData
				ops      [6]int
				leftover int
			)
			for range 120 {
				op := rng.Intn(len(ops))
				ops[op]++
				switch op {
				case 0:
					n := 1 + rng.Intn(3*idxDeleteStepKeys)
					e.retire(next, n, uint64(1+rng.Intn(3)))
					next += n
				case 1:
					// retire earlier items again.
					n := 1 + rng.Intn(idxDeleteStepKeys)
					e.retire(rng.Intn(next+1), n, uint64(1+rng.Intn(3)))
				case 2:
					n := 1 + rng.Intn(idxDeleteStepKeys)
					e.retireShallowAndReady(next, n, rng.Intn(50), rng.Intn(50))
					next += n
				case 3:
					ckpt = e.checkpoint(context.Background())
				case 4:
					e.checkpointNoDeletes()
				case 5:
					e.maintain()
				}
				e.checkQueue()
				st := e.tbl.ColdGateStats()
				require.Equal(t, st.IndexKeysRetired, st.IndexKeysDeleted+uint64(st.PendingIndexDeleteKeys))
				require.Equal(t, uint64(e.idx.itemKeys+e.idx.shallowKeys+e.idx.readyKeys), st.IndexKeysDeleted)
				if st.OldestPendingIndexDeleteEpoch > 0 && st.OldestPendingIndexDeleteEpoch <= st.CommittedSpillEpoch {
					leftover++
				}
			}
			for op, n := range ops {
				require.Positive(t, n, "op %d did not run", op)
			}
			require.Positive(t, leftover, "no pass left keys that a checkpoint covers")
			require.Positive(t, e.idx.itemKeys)

			requireZero := func() {
				t.Helper()
				st := e.tbl.ColdGateStats()
				require.Zero(t, st.PendingIndexDeleteKeys)
				require.Zero(t, st.PendingIndexDeleteBytes)
				require.Zero(t, st.OldestPendingIndexDeleteEpoch)
				require.NoError(t, e.tbl.LastColdIdxError())
			}
			e.retire(next, 10, 1)
			require.Positive(t, e.tbl.ColdGateStats().PendingIndexDeleteKeys)
			e.store.durableEpoch = 0
			require.NoError(t, e.tbl.RestoreFromCheckpoint(ckpt))
			requireZero()
			e.checkQueue()

			e.retire(next, 10, 1)
			require.Positive(t, e.tbl.ColdGateStats().PendingIndexDeleteKeys)
			require.NoError(t, e.tbl.Close())
			requireZero()
		})
	}
}

// TestIdxDeleteDrain_KeepsUpAtProductionIntervals uses the cost per key that
// Pebble had on a local disk and the default 30 s between checkpoints.  the
// queue must not grow from one interval to the next.
func TestIdxDeleteDrain_KeepsUpAtProductionIntervals(t *testing.T) {
	const (
		keyCost            = 60 * time.Microsecond
		secondsPerInterval = 30
		intervals          = 12
	)
	for _, perSecond := range []int{2000, 8000} {
		t.Run(fmt.Sprintf("%d_keys_per_second", perSecond), func(t *testing.T) {
			e := newIdxDrainEnv(t, keyCost)
			next := 0
			var pending []int64
			for range intervals {
				for range secondsPerInterval {
					e.retire(next, perSecond, 1)
					next += perSecond
					e.clk.Advance(time.Second)
					e.maintain()
				}
				e.checkpoint(context.Background())
				pending = append(pending, e.tbl.coldGate.pendingKeys.Load())
			}
			last, middle := pending[intervals-1], pending[intervals/2]
			if last > middle {
				t.Fatalf("the queue grows: %v", pending)
			}
			if limit := int64(perSecond * secondsPerInterval); last > limit {
				t.Fatalf("pending=%d, want at most one interval of %d keys", last, limit)
			}
		})
	}
}

// TestIdxDeleteDrain_ErrorKeepsMaintainLimits fails a delete while MaintainCold
// is behind.  the pass leaves keys in the queue, so the next pass must not go
// back to the first limits.
func TestIdxDeleteDrain_ErrorKeepsMaintainLimits(t *testing.T) {
	const keyCost = maintainIdxDeleteLocked / idxDeleteStepKeys
	e := newIdxDrainEnv(t, keyCost)
	e.retire(0, 8*idxDeleteStepKeys, 1)
	e.checkpointNoDeletes()

	e.maintain()
	behind := e.tbl.idxDeleteMaintBehind.Load()
	require.Positive(t, behind, "the first pass must stop at its limit")

	failed := 0
	e.idx.fail = func([]ColdIndexDeleteKey) error {
		failed++
		return errors.New("injected delete error")
	}
	e.maintain()
	require.Positive(t, failed)
	require.True(t, e.tbl.hasPendingIdxDeletes.Load())
	require.Greater(t, e.tbl.idxDeleteMaintBehind.Load(), behind)

	e.idx.fail = nil
	for range 8 {
		e.maintain()
	}
	require.False(t, e.tbl.hasPendingIdxDeletes.Load())
	require.Zero(t, e.tbl.idxDeleteMaintBehind.Load())
	require.Equal(t, 8*idxDeleteStepKeys, e.idx.itemKeys)
}

// TestIdxDeleteDrain_FailedBatchAttemptedOncePerPass verifies that a single
// failing batch is attempted once (not twice) in a pass that also drains queued
// work to empty, and that idxDeleteMaintBehind stays clamped at its maximum.
func TestIdxDeleteDrain_FailedBatchAttemptedOncePerPass(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	errDelete := errors.New("injected delete error")
	badKey := drainItemKey(0)
	badAttempts := 0
	e.idx.fail = func(keys []ColdIndexDeleteKey) error {
		for _, k := range keys {
			if k.ItemIDHash == badKey {
				badAttempts++
				return errDelete
			}
		}
		return nil
	}

	e.retire(0, 4, 1)
	e.checkpoint(context.Background())
	require.Equal(t, 1, e.tbl.failedIdxDeletes)
	require.Equal(t, 1, badAttempts)

	// Queue fresh work alongside the failed batch.  The pass must try the failed
	// batch once, drain the queued work, and stop without retrying the failed
	// batch a second time in the same pass.
	badAttempts = 0
	e.retire(100, 16, 1)
	e.checkpoint(context.Background())
	require.Equal(t, 1, badAttempts, "failed batch must be attempted once per pass")
	require.Equal(t, 16, e.idx.itemKeys, "queued work must still drain")
	require.Equal(t, 1, e.tbl.failedIdxDeletes)
	e.checkQueue()

	// Repeated failing MaintainCold passes must clamp idxDeleteMaintBehind at
	// idxDeleteMaintBehindMax instead of growing unboundedly.
	for range 20 {
		badAttempts = 0
		e.retire(200, 4, 1)
		e.checkpointNoDeletes()
		e.maintain()
		require.Equal(t, 1, badAttempts, "failed batch must be attempted once per maintain pass")
		require.LessOrEqual(t, e.tbl.idxDeleteMaintBehind.Load(), int32(idxDeleteMaintBehindMax))
	}
	require.Equal(t, int32(idxDeleteMaintBehindMax), e.tbl.idxDeleteMaintBehind.Load())
}

// TestIdxDeleteDrain_FailedChunkClonesSlices verifies that when a <=32-key
// chunk taken from a much larger batch fails, the parked batch clones its slice
// so its capacity is bounded and it does not retain the original backing array.
func TestIdxDeleteDrain_FailedChunkClonesSlices(t *testing.T) {
	const largeBatch = 2048
	for _, failIndex := range []int{0, largeBatch - 1} {
		t.Run(fmt.Sprintf("fail_at_%d", failIndex), func(t *testing.T) {
			e := newIdxDrainEnv(t, 0)
			errDelete := errors.New("injected delete error")
			badKey := drainItemKey(uint64(failIndex))
			e.idx.fail = func(keys []ColdIndexDeleteKey) error {
				for _, k := range keys {
					if k.ItemIDHash == badKey {
						return errDelete
					}
				}
				return nil
			}

			keys := drainDeleteKeys(0, largeBatch, 1)
			e.tbl.coldGateMu.Lock()
			e.tbl.queuePendingIdxDeletesLocked(keys)
			queued := e.tbl.pendingIdxDeletes[0].keys
			e.tbl.coldGateMu.Unlock()
			origStart := uintptr(unsafe.Pointer(unsafe.SliceData(queued)))
			origEnd := origStart + uintptr(cap(queued))*unsafe.Sizeof(queued[0])

			e.checkpoint(context.Background())

			e.tbl.coldGateMu.Lock()
			require.Equal(t, 1, e.tbl.failedIdxDeletes)
			failed := e.tbl.pendingIdxDeletes[0]
			e.tbl.coldGateMu.Unlock()

			require.NotEmpty(t, failed.keys)
			require.LessOrEqual(t, len(failed.keys), idxDeleteChunkKeys)
			require.Equal(t, len(failed.keys), cap(failed.keys), "parked failed chunk must have exact-sized capacity")

			gotPtr := uintptr(unsafe.Pointer(unsafe.SliceData(failed.keys)))
			require.False(t, gotPtr >= origStart && gotPtr < origEnd,
				"parked failed chunk must not alias the original large batch backing array")
			runtime.KeepAlive(queued)
		})
	}
}

// TestIdxDeleteDrain_RunIdxDeleteRecordsNonRetryableNonFatalErr verifies that
// drainPendingRunIdxDeletesUpToLocked records errors that are neither fatal
// nor retryable so runIdxDeleteFailed is never latched silently.
func TestIdxDeleteDrain_RunIdxDeleteRecordsNonRetryableNonFatalErr(t *testing.T) {
	e := newIdxDrainEnv(t, 0)
	runErr := ErrColdIndexStaleEpoch
	e.tbl.coldIdx = &runDeleteErrColdIdx{ColdIndex: e.tbl.coldIdx, err: runErr}

	e.tbl.coldGateMu.Lock()
	e.tbl.recordPendingRunIdxDeletesLocked(1, ColdRunDeleteKeys{
		Runs: [][16]byte{{1}},
	})
	e.tbl.drainPendingRunIdxDeletesUpToLocked(1)
	failed := e.tbl.runIdxDeleteFailed
	e.tbl.coldGateMu.Unlock()

	require.True(t, failed)
	require.ErrorIs(t, e.tbl.LastColdIdxError(), runErr)
	require.NoError(t, e.tbl.LastColdIdxFatalError())

	e.tbl.coldIdx.(*runDeleteErrColdIdx).err = nil
	e.tbl.coldGateMu.Lock()
	e.tbl.drainPendingRunIdxDeletesUpToLocked(1)
	failed = e.tbl.runIdxDeleteFailed
	e.tbl.coldGateMu.Unlock()

	require.False(t, failed)
	require.NoError(t, e.tbl.LastColdIdxError())
}

type runDeleteErrColdIdx struct {
	ColdIndex
	err error
}

func (r *runDeleteErrColdIdx) DeleteRunKeys(upToEpoch uint64, keys ColdRunDeleteKeys) error {
	if r.err != nil {
		return r.err
	}
	return r.ColdIndex.DeleteRunKeys(upToEpoch, keys)
}
