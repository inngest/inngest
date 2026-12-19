package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const (
	idxCrashClaimBatch = idxDeleteStepKeys / 4
	// idxCrashRetired keeps more than one step of keys queued after the hook
	// runs for the second time.
	idxCrashRetired = 4 * idxDeleteStepKeys
	idxCrashItems   = 5 * idxDeleteStepKeys
	idxCrashLeaseMS = 5000
	// idxCrashWait is much longer than one delete step.  a claim that waits for
	// the whole drain never finishes, because the drain waits for the claim.
	idxCrashWait = 10 * time.Second
)

// deleteProbeIdx counts the deletes of pendingIdxDeletes and can run a
// function before the first one.
type deleteProbeIdx struct {
	*PebbleColdIndex
	calls  atomic.Int64
	once   sync.Once
	before func()
}

func (d *deleteProbeIdx) probe() {
	d.calls.Add(1)
	if d.before != nil {
		d.once.Do(d.before)
	}
}

func (d *deleteProbeIdx) DeleteKeys(epoch uint64, keys []ColdIndexDeleteKey) error {
	d.probe()
	return d.PebbleColdIndex.DeleteKeys(epoch, keys)
}

func (d *deleteProbeIdx) DeleteShallowFIFOKeys(epoch uint64, keys []ShallowFIFOKey) error {
	d.probe()
	return d.PebbleColdIndex.DeleteShallowFIFOKeys(epoch, keys)
}

func (d *deleteProbeIdx) DeleteReadyKeys(epoch uint64, ptrs []ColdReadyPtrKey, scopes []ColdReadyScopeKey) error {
	d.probe()
	return d.PebbleColdIndex.DeleteReadyKeys(epoch, ptrs, scopes)
}

// idxCrashEnv runs a shard on file systems that lose unsynced data at a crash.
type idxCrashEnv struct {
	t      *testing.T
	clk    *sim.SimClock
	walFS  *sim.SimFS
	coldFS *sim.SimFS
	idxFS  *vfs.MemFS
	idx    *deleteProbeIdx
	cold   *coldqueue.ODirectFIFOWheelStore
	w      *wal.WAL
	sh     *Shard
}

func openIdxCrashEnv(t *testing.T, seed uint64) *idxCrashEnv {
	t.Helper()
	e := &idxCrashEnv{
		t:      t,
		clk:    sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)),
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		coldFS: sim.NewSimFS(sim.NewRand(seed + 1)),
		idxFS:  vfs.NewCrashableMem(),
	}
	e.coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	require.NoError(t, e.open())
	t.Cleanup(e.close)
	return e
}

func (e *idxCrashEnv) open() error {
	w, err := wal.Open(e.walFS, wal.WithClock(e.clk), wal.WithPerShardLSN(true))
	if err != nil {
		return fmt.Errorf("open wal: %w", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    e.coldFS,
		Clock:                 e.clk,
		SyncIO:                true,
		PromoteThresholdBytes: 16 << 10,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		_ = w.Close()
		return fmt.Errorf("open cold: %w", err)
	}
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/coldidx",
		FS:            e.idxFS,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		return fmt.Errorf("open cold index: %w", err)
	}
	probe := &deleteProbeIdx{
		PebbleColdIndex: idx,
	}
	sh, err := OpenShard(context.Background(), ShardOptions{
		ShardID:           1,
		VShard:            1,
		WAL:               w,
		Cold:              cold,
		ColdIndex:         probe,
		Clock:             e.clk,
		AutoPersist:       true,
		MaxKHot:           2,
		MinKHot:           1,
		DefaultLeaseTTLMS: idxCrashLeaseMS,
	})
	if err != nil {
		_ = idx.Close()
		_ = cold.Close()
		_ = w.Close()
		return fmt.Errorf("open shard: %w", err)
	}
	e.w, e.cold, e.idx, e.sh = w, cold, probe, sh
	return nil
}

func (e *idxCrashEnv) close() {
	if e.sh == nil {
		return
	}
	_ = e.sh.Close()
	_ = e.idx.Close()
	_ = e.cold.Close()
	_ = e.w.Close()
	e.sh = nil
}

// crash drops unsynced data now.  the old shard can continue, but it cannot
// change the files that reopen reads.  flushIdx first writes the cold index
// to disk, so the deletes of this process survive the crash.
func (e *idxCrashEnv) crash(flushIdx bool) {
	e.t.Helper()
	if flushIdx {
		require.NoError(e.t, e.idx.Flush(context.Background()))
	}
	e.idxFS = e.idxFS.CrashClone(vfs.CrashCloneCfg{
		UnsyncedDataPercent: 0,
	})
	e.walFS.Crash(sim.PowerLossDropAll)
	e.coldFS.Crash(sim.PowerLossDropAll)
}

func (e *idxCrashEnv) reopen() error {
	e.close()
	return e.open()
}

// idxCrashModel records which items a client still expects.
type idxCrashModel struct {
	t    *testing.T
	ptrs []queue.PointerKey
	live map[string]bool // item id, false after an ack
	seq  uint64
}

func newIdxCrashModel(t *testing.T) *idxCrashModel {
	m := &idxCrashModel{
		t:    t,
		live: make(map[string]bool),
	}
	// the first pointer exceeds the shallow limit, so its items use ODirect
	// blocks.  the others store their items in the cold index.
	for i := range uint64(4) {
		m.ptrs = append(m.ptrs, makePtr(byte(i+1), 0, 8800+i))
	}
	return m
}

func (m *idxCrashModel) whale() queue.PointerKey { return m.ptrs[0] }

func idxCrashPayload(id string) []byte { return []byte("payload-" + id) }

func (m *idxCrashModel) enqueue(tbl *Table, ptr queue.PointerKey, prefix string, n int, atMS int64) {
	m.t.Helper()
	for i := range n {
		m.seq++
		id := fmt.Sprintf("%s-%05d", prefix, i)
		_, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: makeGroupIDWithTS(atMS, m.seq),
			AtMS:    atMS + int64(i),
			Payload: idxCrashPayload(id),
		})
		require.NoError(m.t, err)
		m.live[id] = true
	}
}

func (m *idxCrashModel) ack(tbl *Table, it queue.ClaimedItem) {
	m.t.Helper()
	require.NoError(m.t, tbl.AckLease(context.Background(), queue.AckLeaseReq{
		ItemIDHash: it.ItemIDHash,
		LeaseToken: it.LeaseToken,
	}))
	m.live[string(it.ItemID)] = false
}

func (m *idxCrashModel) requeue(tbl *Table, it queue.ClaimedItem, atMS int64) {
	m.t.Helper()
	require.NoError(m.t, tbl.Requeue(context.Background(), queue.RequeueReq{
		ItemIDHash: it.ItemIDHash,
		LeaseToken: it.LeaseToken,
		NewAtMS:    atMS,
	}))
}

func (m *idxCrashModel) spill(tbl *Table) {
	m.t.Helper()
	for _, ptr := range m.ptrs {
		require.NoError(m.t, tbl.spillPointerUpToContext(context.Background(), ptr, 0, tbl.persistedCommitLSN.Load()))
	}
}

// retire stores the items in a checkpoint and then claims enough of them to
// queue idxCrashRetired index deletes.  it acks half of the claimed items,
// requeues a quarter at the front and leaves a quarter leased.
func (m *idxCrashModel) retire(e *idxCrashEnv) {
	m.t.Helper()
	ctx := context.Background()
	tbl := e.sh.Table()
	now := e.clk.NowMS()
	small := idxDeleteStepKeys / 8
	for i, ptr := range m.ptrs {
		n := small
		if ptr == m.whale() {
			n = idxCrashItems - small*(len(m.ptrs)-1)
		}
		m.enqueue(tbl, ptr, fmt.Sprintf("p%d", i), n, now)
	}
	_, err := e.sh.FlushAndCheckpoint(ctx)
	require.NoError(m.t, err)
	tier, _, _, ok := pointerTierAndBytes(tbl, m.whale())
	require.True(m.t, ok)
	require.Equal(m.t, ColdStorageTierODirect, tier)
	tier, _, _, ok = pointerTierAndBytes(tbl, m.ptrs[1])
	require.True(m.t, ok)
	require.Equal(m.t, ColdStorageTierPebble, tier)
	require.Zero(m.t, tbl.ColdGateStats().PendingIndexDeleteKeys)

	e.clk.Advance(time.Duration(idxCrashItems) * time.Millisecond)
	var back []queue.ClaimedItem
	claimed := 0
	claim := func(ptr queue.PointerKey, maxItems int) {
		m.t.Helper()
		resp, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  ptr,
			MaxItems: maxItems,
		})
		require.NoError(m.t, cErr)
		require.NotEmpty(m.t, resp.Items)
		for _, it := range resp.Items {
			switch claimed++; claimed % 4 {
			case 0, 1:
				m.ack(tbl, it)
			case 2:
				back = append(back, it)
			}
		}
	}
	for _, ptr := range m.ptrs[1:] {
		claim(ptr, small/2)
	}
	for tbl.ColdGateStats().PendingIndexDeleteKeys < idxCrashRetired {
		claim(m.whale(), idxCrashClaimBatch)
	}
	// refilled items that no claim took keep their old LSN.  only the epoch
	// separates their next cold record from the queued delete.
	require.NoError(m.t, tbl.refillPointerFromCold(ctx, m.whale(), idxCrashClaimBatch, idxCrashClaimBatch))
	for i, it := range back {
		m.requeue(tbl, it, now-int64(len(back)-i))
	}
}

// check delivers every item and compares the result with the model.
func (m *idxCrashModel) check(e *idxCrashEnv) error {
	ctx := context.Background()
	tbl := e.sh.Table()
	e.clk.Advance(time.Hour)
	for {
		resp, err := tbl.Scavenge(ctx, queue.ScavengeReq{
			MaxItems: 1000,
		})
		if err != nil {
			return fmt.Errorf("scavenge: %w", err)
		}
		if resp.Requeued == 0 {
			break
		}
	}
	if _, err := tbl.PromoteDue(ctx, e.clk.NowMS()); err != nil {
		return fmt.Errorf("promote: %w", err)
	}
	got := make(map[string]int)
	for _, ptr := range m.ptrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: idxCrashClaimBatch,
			})
			if err != nil {
				return fmt.Errorf("claim: %w", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				got[id]++
				if string(it.Payload) != string(idxCrashPayload(id)) {
					return fmt.Errorf("item %s has payload %q", id, it.Payload)
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}); err != nil {
					return fmt.Errorf("ack %s: %w", id, err)
				}
			}
		}
	}
	var lost, returned, repeated int
	want := 0
	for id, live := range m.live {
		n := got[id]
		delete(got, id)
		switch {
		case live && n == 0:
			lost++
		case !live && n > 0:
			returned++
		case n > 1:
			repeated++
		}
		if live {
			want++
		}
	}
	if lost+returned+repeated+len(got) > 0 {
		return fmt.Errorf("of %d live items %d lost, %d acked items returned, %d delivered again, %d unknown",
			want, lost, returned, repeated, len(got))
	}
	if st := tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 {
		return fmt.Errorf("items remain after all deliveries: %+v", st)
	}
	if err := tbl.LastColdIdxError(); err != nil {
		return fmt.Errorf("cold index error: %w", err)
	}
	return nil
}

// queuedIdxDeletes returns the newest queued delete of each item.
func queuedIdxDeletes(tbl *Table) map[queue.ItemKey]retiredIdxMask {
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()
	out := make(map[queue.ItemKey]retiredIdxMask)
	for _, b := range tbl.pendingIdxDeletes {
		for _, k := range b.keys {
			if b.upToEpoch > out[k.ItemIDHash].upToEpoch {
				out[k.ItemIDHash] = retiredIdxMask{
					upToEpoch: b.upToEpoch,
					maxMutLSN: k.MaxMutLSN,
				}
			}
		}
	}
	return out
}

func forEachCrashMode(t *testing.T, fn func(t *testing.T, flushIdx bool)) {
	for _, flushIdx := range []bool{false, true} {
		name := "IndexLost"
		if flushIdx {
			name = "IndexFlushed"
		}
		t.Run(name, func(t *testing.T) { fn(t, flushIdx) })
	}
}

// claims, spills and new retirements finish between two delete steps, and no
// item is lost or repeated after a crash.
func TestIdxDeleteCrash_ClaimsProgressBetweenSteps(t *testing.T) {
	forEachCrashMode(t, func(t *testing.T, flushIdx bool) {
		ctx := context.Background()
		e := openIdxCrashEnv(t, 8101)
		m := newIdxCrashModel(t)
		m.retire(e)
		tbl := e.sh.Table()

		steps, twice, respilled := 0, 0, 0
		sameLSN := make(map[queue.ItemKey]struct{})
		var cold []queue.ItemKey
		tbl.setIdxDeleteBetweenStepsHook(func() {
			steps++
			if steps != 1 {
				return
			}
			waitCtx, cancel := context.WithTimeout(ctx, idxCrashWait)
			defer cancel()
			if err := tbl.coldGateMu.LockContext(waitCtx); err != nil {
				t.Errorf("coldGateMu stays locked between two delete steps: %v", err)
				return
			}
			tbl.coldGateMu.Unlock()
			queued := queuedIdxDeletes(tbl)
			require.NotEmpty(t, queued)

			// move the requeued items to cold storage.  each record gets a
			// newer epoch than the delete that is still queued for the item.
			m.spill(tbl)
			for id, del := range queued {
				if ent, _, ok := tbl.lookupLiveColdItem(id); ok {
					require.Greater(t, ent.SpillEpoch, del.upToEpoch)
					respilled++
					if ent.MutLSN <= del.maxMutLSN {
						sameLSN[id] = struct{}{}
					}
				}
			}

			retired := tbl.ColdGateStats().IndexKeysRetired
			type result struct {
				items []queue.ClaimedItem
				err   error
			}
			done := make(chan result, 1)
			go func() {
				resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:  m.whale(),
					MaxItems: idxCrashClaimBatch,
				})
				done <- result{
					items: resp.Items,
					err:   err,
				}
			}()
			var res result
			select {
			case res = <-done:
			case <-time.After(idxCrashWait):
				t.Error("a claim did not finish between two delete steps")
				return
			}
			require.NoError(t, res.err)
			require.Len(t, res.items, idxCrashClaimBatch)
			require.Greater(t, tbl.ColdGateStats().IndexKeysRetired, retired, "the claim must refill from cold storage")

			tbl.pendingIdxRetiredMu.RLock()
			for _, it := range res.items {
				if tbl.pendingIdxRetired[it.ItemIDHash].pending > 1 {
					twice++
				}
			}
			tbl.pendingIdxRetiredMu.RUnlock()
			for i, it := range res.items {
				delete(sameLSN, it.ItemIDHash)
				if i%2 == 0 {
					m.ack(tbl, it)
					continue
				}
				m.requeue(tbl, it, it.AtMS)
				cold = append(cold, it.ItemIDHash)
			}
			m.spill(tbl)
		})
		require.NoError(t, e.sh.ReclaimWAL(ctx))
		require.Greater(t, steps, 1)
		require.Positive(t, respilled, "no item was in cold storage with an older delete queued")
		require.Positive(t, twice, "no item had two queued deletes")
		require.NotEmpty(t, cold)
		require.NotEmpty(t, sameLSN, "no new record had the LSN of its queued delete")
		for id := range sameLSN {
			cold = append(cold, id)
		}
		for _, id := range cold {
			_, _, ok := tbl.lookupLiveColdItem(id)
			require.True(t, ok, "an older delete removed the new record of %x", id)
		}
		st := tbl.ColdGateStats()
		require.Positive(t, st.PendingIndexDeleteKeys)
		require.Greater(t, st.OldestPendingIndexDeleteEpoch, st.CommittedSpillEpoch)

		e.crash(flushIdx)
		require.NoError(t, e.reopen())
		require.NoError(t, m.check(e))
	})
}

func TestIdxDeleteCrash_AfterCheckpointCommit(t *testing.T) {
	forEachCrashMode(t, func(t *testing.T, flushIdx bool) {
		e := openIdxCrashEnv(t, 8201)
		m := newIdxCrashModel(t)
		m.retire(e)
		tbl := e.sh.Table()
		before, ok := e.cold.LatestCheckpoint(1)
		require.True(t, ok)

		crashed := false
		e.idx.before = func() {
			ckpt, ok := e.cold.LatestCheckpoint(1)
			require.True(t, ok)
			require.Greater(t, ckpt.CheckpointLSN, before.CheckpointLSN)
			st := tbl.ColdGateStats()
			require.GreaterOrEqual(t, st.PendingIndexDeleteKeys, int64(idxCrashRetired))
			require.GreaterOrEqual(t, st.CommittedSpillEpoch, st.OldestPendingIndexDeleteEpoch)
			e.crash(flushIdx)
			crashed = true
		}
		// the files are already gone, so the old shard can return any error.
		_ = e.sh.ReclaimWAL(context.Background())
		require.True(t, crashed)
		require.NoError(t, e.reopen())
		require.NoError(t, m.check(e))
	})
}

func TestIdxDeleteCrash_BetweenSteps(t *testing.T) {
	forEachCrashMode(t, func(t *testing.T, flushIdx bool) {
		e := openIdxCrashEnv(t, 8301)
		m := newIdxCrashModel(t)
		m.retire(e)
		tbl := e.sh.Table()
		steps := 0
		var left int64
		tbl.setIdxDeleteBetweenStepsHook(func() {
			if steps++; steps == 2 {
				st := tbl.ColdGateStats()
				left = st.PendingIndexDeleteKeys
				require.Positive(t, st.IndexKeysDeleted)
				e.crash(flushIdx)
			}
		})
		_ = e.sh.ReclaimWAL(context.Background())
		require.GreaterOrEqual(t, steps, 2)
		require.Positive(t, left)
		require.NoError(t, e.reopen())
		require.NoError(t, m.check(e))
	})
}

// leaveIdxDeletes commits a checkpoint and stops its drain after two steps.
// it returns with eligible keys queued and no lock taken.
func leaveIdxDeletes(t *testing.T, e *idxCrashEnv) {
	t.Helper()
	tbl := e.sh.Table()
	steps := 0
	tbl.setIdxDeleteBetweenStepsHook(func() {
		if steps++; steps == 2 {
			e.clk.Advance(checkpointIdxDeleteTotal)
		}
	})
	require.NoError(t, e.sh.ReclaimWAL(context.Background()))
	tbl.setIdxDeleteBetweenStepsHook(nil)
	require.Equal(t, 2, steps)
	st := tbl.ColdGateStats()
	require.Greater(t, st.PendingIndexDeleteKeys, int64(idxDeleteStepKeys))
	require.LessOrEqual(t, st.OldestPendingIndexDeleteEpoch, st.CommittedSpillEpoch)
}

// drainWithHook runs one drain, calls fn after the first step and returns the
// number of index delete calls after fn.
func drainWithHook(t *testing.T, e *idxCrashEnv, fn func()) int64 {
	t.Helper()
	tbl := e.sh.Table()
	idx := e.idx
	steps := 0
	var after int64
	tbl.setIdxDeleteBetweenStepsHook(func() {
		if steps++; steps == 1 {
			fn()
			after = idx.calls.Load()
		}
	})
	tbl.drainPendingIdxDeletes(context.Background(), maintainIdxDeleteLocked, maintainIdxDeleteTotal)
	tbl.setIdxDeleteBetweenStepsHook(nil)
	require.Equal(t, 1, steps, "the drain must stop after the first step")
	return idx.calls.Load() - after
}

func TestIdxDeleteCrash_TableCloseStopsDrain(t *testing.T) {
	e := openIdxCrashEnv(t, 8401)
	m := newIdxCrashModel(t)
	m.retire(e)
	leaveIdxDeletes(t, e)
	tbl := e.sh.Table()
	after := drainWithHook(t, e, func() {
		require.NotEmpty(t, queuedIdxDeletes(tbl))
		require.NoError(t, tbl.Close())
	})
	require.Zero(t, after)
	e.crash(true)
	require.NoError(t, e.reopen())
	require.NoError(t, m.check(e))
}

// a shard close that starts during a checkpoint drain waits for the drain and
// then completes.
func TestIdxDeleteCrash_ShardCloseDuringCheckpointDrain(t *testing.T) {
	e := openIdxCrashEnv(t, 8451)
	m := newIdxCrashModel(t)
	m.retire(e)
	steps := 0
	sh := e.sh
	closed := make(chan error, 1)
	sh.Table().setIdxDeleteBetweenStepsHook(func() {
		if steps++; steps == 1 {
			go func() { closed <- sh.Close() }()
		}
	})
	_ = sh.ReclaimWAL(context.Background())
	require.Positive(t, steps)
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(idxCrashWait):
		t.Fatal("the shard did not close after the drain")
	}
	require.NoError(t, e.reopen())
	require.NoError(t, m.check(e))
}

func TestIdxDeleteCrash_RestoreStopsDrain(t *testing.T) {
	e := openIdxCrashEnv(t, 8501)
	m := newIdxCrashModel(t)
	m.retire(e)
	leaveIdxDeletes(t, e)
	tbl := e.sh.Table()
	after := drainWithHook(t, e, func() {
		require.NotEmpty(t, queuedIdxDeletes(tbl))
		ckpt, ok := e.cold.LatestCheckpoint(1)
		require.True(t, ok)
		require.NoError(t, tbl.RestoreFromCheckpoint(ckpt))
	})
	require.Zero(t, after)
	st := tbl.ColdGateStats()
	require.Zero(t, st.PendingIndexDeleteKeys)
	require.Zero(t, st.OldestPendingIndexDeleteEpoch)
	require.NoError(t, m.check(e))
}

// installIdxCrashSnapshot replaces the state of dst with a pinned snapshot.
func installIdxCrashSnapshot(t *testing.T, src, dst *Shard, pinID, lsn uint64, files []SnapshotFile) {
	t.Helper()
	require.NoError(t, dst.WipeForInstall())
	buf := make([]byte, 32<<10)
	for _, f := range files {
		for off := int64(0); off < f.Size; {
			n, err := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if err != nil && !errors.Is(err, io.EOF) {
				require.NoError(t, err)
			}
			require.Positive(t, n)
			require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
			off += int64(n)
		}
		require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(t, dst.ResetFromSnapshot(context.Background(), 2, lsn, 0xD1E))
	dst.Unfence(0)
}

// a follower wipe restarts the epochs.  the keys queued before it match the
// item ids and cover the epochs of the installed records.
func TestIdxDeleteCrash_WipeStopsDrain(t *testing.T) {
	ctx := context.Background()
	leader := openIdxCrashEnv(t, 8601)
	lm := newIdxCrashModel(t)
	lm.enqueue(leader.sh.Table(), lm.whale(), "p0", idxCrashItems, leader.clk.NowMS())
	lsn, err := leader.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	pinID, snapLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(lsn)
	require.NoError(t, err)
	defer unpin()

	e := openIdxCrashEnv(t, 8651)
	m := newIdxCrashModel(t)
	m.retire(e)
	leaveIdxDeletes(t, e)
	old := e.sh.Table()
	var stale []pendingIdxDeleteBatch
	after := drainWithHook(t, e, func() {
		old.coldGateMu.Lock()
		stale = append(stale, old.pendingIdxDeletes...)
		old.coldGateMu.Unlock()
		installIdxCrashSnapshot(t, leader.sh, e.sh, pinID, snapLSN, files)
	})
	require.Zero(t, after)
	require.NotEmpty(t, stale)
	tbl := e.sh.Table()
	require.NotSame(t, old, tbl)

	// each stale key must match an installed record, or this test could not
	// detect a late delete.
	matched := 0
	for _, b := range stale {
		for _, k := range b.keys {
			ent, _, ok := tbl.lookupLiveColdItem(k.ItemIDHash)
			if ok && ent.SpillEpoch <= b.upToEpoch && ent.MutLSN <= k.MaxMutLSN {
				matched++
			}
		}
	}
	require.Positive(t, matched, "no queued key covers an installed record")
	e.crash(true)
	require.NoError(t, e.reopen())
	require.NoError(t, lm.check(e))
}

// a snapshot pin between two MaintainCold steps writes its own checkpoint,
// deletes no keys and contains every item.
func TestIdxDeleteCrash_PinBetweenSteps(t *testing.T) {
	ctx := context.Background()
	e := openIdxCrashEnv(t, 8701)
	m := newIdxCrashModel(t)
	m.retire(e)
	leaveIdxDeletes(t, e)
	tbl := e.sh.Table()

	var (
		pinID, snapLSN uint64
		files          []SnapshotFile
		unpin          func()
		steps          int
		want           = make(map[string]bool)
	)
	tbl.setIdxDeleteBetweenStepsHook(func() {
		if steps++; steps != 1 {
			return
		}
		// spill after the checkpoint, so the pin must write a new one.
		m.spill(tbl)
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  m.whale(),
			MaxItems: idxCrashClaimBatch,
		})
		require.NoError(t, err)
		require.NotEmpty(t, resp.Items)
		for _, it := range resp.Items {
			m.ack(tbl, it)
		}
		m.enqueue(tbl, m.whale(), "late", idxCrashClaimBatch, e.clk.NowMS())
		m.spill(tbl)
		require.NoError(t, e.cold.FlushUpTo(ctx, 1, tbl.AppliedLSN()))

		before := tbl.ColdGateStats()
		calls := e.idx.calls.Load()
		ckptLSN := e.sh.LastCheckpointLSN()
		require.Positive(t, before.PendingIndexDeleteKeys)
		pinID, snapLSN, files, unpin, err = e.sh.PinSnapshotWithHandle(ckptLSN)
		require.NoError(t, err)
		st := tbl.ColdGateStats()
		require.Greater(t, e.sh.LastCheckpointLSN(), ckptLSN, "the pin must write a checkpoint")
		require.Greater(t, st.CommittedSpillEpoch, before.CommittedSpillEpoch)
		require.Equal(t, calls, e.idx.calls.Load(), "the pin must not delete keys")
		require.GreaterOrEqual(t, st.PendingIndexDeleteKeys, before.PendingIndexDeleteKeys)
		require.Equal(t, before.IndexKeysDeleted, st.IndexKeysDeleted)
		for id, live := range m.live {
			want[id] = live
		}
	})
	_, err := e.sh.MaintainCold(ctx, e.clk.NowMS(), 0)
	require.NoError(t, err)
	tbl.setIdxDeleteBetweenStepsHook(nil)
	require.Greater(t, steps, 1)
	require.NotNil(t, unpin)
	defer unpin()

	// the pinned files stay complete after the source deletes the keys.
	require.Zero(t, tbl.ColdGateStats().PendingIndexDeleteKeys)
	follower := openIdxCrashEnv(t, 8751)
	follower.clk.Advance(time.Duration(e.clk.NowMS()-follower.clk.NowMS()) * time.Millisecond)
	installIdxCrashSnapshot(t, e.sh, follower.sh, pinID, snapLSN, files)
	fm := &idxCrashModel{
		t:    t,
		ptrs: m.ptrs,
		live: want,
	}
	require.NoError(t, fm.check(follower))

	e.crash(true)
	require.NoError(t, e.reopen())
	require.NoError(t, m.check(e))
}

// the crash check must detect deletes that run before their checkpoint is on
// disk.  without this proof the tests above could pass with that bug.
func TestIdxDeleteCrash_EarlyDeleteIsDetected(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("early=%v", early), func(t *testing.T) {
			e := openIdxCrashEnv(t, 8801)
			m := newIdxCrashModel(t)
			m.retire(e)
			tbl := e.sh.Table()
			require.Greater(t, tbl.ColdGateStats().OldestPendingIndexDeleteEpoch, tbl.committedSpillEpoch.Load())
			if early {
				tbl.coldGateMu.Lock()
				tbl.committedSpillEpoch.Store(tbl.currentSpillEpoch.Load())
				tbl.coldGateMu.Unlock()
				for !tbl.drainPendingIdxDeletes(context.Background(), time.Minute, time.Minute) {
				}
				require.NoError(t, tbl.LastColdIdxError())
				require.GreaterOrEqual(t, tbl.ColdGateStats().IndexKeysDeleted, uint64(idxCrashRetired))
			}
			e.crash(true)
			err := e.reopen()
			if err == nil {
				err = m.check(e)
			}
			if !early {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "the crash check did not detect the early deletes")
			t.Logf("detected: %v", err)
		})
	}
}
