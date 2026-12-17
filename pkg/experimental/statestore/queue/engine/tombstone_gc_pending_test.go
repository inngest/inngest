package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// markHookIndex runs onMark after a refill removed the cold block and before
// the retired key is recorded.
type markHookIndex struct {
	ColdIndex
	onMark func()
}

func (x *markHookIndex) MarkDeleted(epoch uint64, keys []ColdIndexDeleteKey) error {
	if fn := x.onMark; fn != nil {
		x.onMark = nil
		fn()
	}
	return x.ColdIndex.MarkDeleted(epoch, keys)
}

type gcEnv struct {
	*realEnv
	fs  *vfs.MemFS
	idx *markHookIndex
}

func openGCIndex(t *testing.T, fs *vfs.MemFS) *markHookIndex {
	t.Helper()
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/gc-index",
		FS:            fs,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("open cold index: %v", err)
	}
	return &markHookIndex{ColdIndex: idx}
}

func newGCEnv(t *testing.T, seed uint64, noShallow bool) *gcEnv {
	t.Helper()
	e := &gcEnv{fs: vfs.NewCrashableMem()}
	e.idx = openGCIndex(t, e.fs)
	e.realEnv = openRealEnv(t, seed, func(o *coldqueue.Options) {
		o.PromoteThresholdBytes = 4 << 10
		o.MaxStagingBytes = 32 << 10
	}, func(o *ShardOptions) {
		o.ColdIndex = e.idx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.DisableShallowColdFIFO = noShallow
	})
	return e
}

func (e *gcEnv) crash(t *testing.T) {
	t.Helper()
	e.fs = e.fs.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	e.idx = openGCIndex(t, e.fs)
	e.shOpts.ColdIndex = e.idx
	e.crashAndReopen(context.Background())
}

func (e *gcEnv) enqueue(t *testing.T, ptr queue.PointerKey, gid [16]byte, prefix string, n int) []queue.ItemKey {
	t.Helper()
	keys := make([]queue.ItemKey, 0, n)
	for i := range n {
		resp, err := e.sh.Table().Enqueue(context.Background(), queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("%s-%d", prefix, i)),
			AtMS:    e.clk.NowMS() + int64(i),
			Payload: make([]byte, 200),
		})
		if err != nil {
			t.Fatalf("enqueue %s-%d: %v", prefix, i, err)
		}
		keys = append(keys, resp.ItemIDHash)
	}
	return keys
}

func (e *gcEnv) claimAndAck(t *testing.T, ptr queue.PointerKey, rounds, maxItems int) {
	t.Helper()
	ctx := context.Background()
	for range rounds {
		resp, err := e.sh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   maxItems,
			LeaseTTLMS: 30_000,
		})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		for _, it := range resp.Items {
			if err := e.sh.Table().AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("ack: %v", err)
			}
		}
	}
}

func (e *gcEnv) checkpoint(t *testing.T) {
	t.Helper()
	if _, err := e.sh.FlushAndCheckpoint(context.Background()); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := e.sh.ReclaimWAL(context.Background()); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
}

func (e *gcEnv) maintain(t *testing.T) ColdMaintStats {
	t.Helper()
	st, err := e.sh.MaintainCold(context.Background(), e.clk.NowMS(), 0)
	if err != nil {
		t.Fatalf("maintain: %v", err)
	}
	return st
}

// TestTombstoneGC_RunsWithDeletesAlwaysPending retires new keys in every
// interval and between delete steps, so the queue is never empty.  each
// checkpoint must still free the tombstones of earlier intervals.
func TestTombstoneGC_RunsWithDeletesAlwaysPending(t *testing.T) {
	const intervals = 20
	for _, staleFloor := range []bool{false, true} {
		t.Run(fmt.Sprintf("staleEvictedFloor=%v", staleFloor), func(t *testing.T) {
			e := newGCEnv(t, 6, true)
			tbl := e.sh.Table()
			if staleFloor {
				tbl.coldGateMu.Lock()
				tbl.setEvictedShallowTombSafeLSNLocked(1)
				tbl.coldGateMu.Unlock()
			}
			ptr := perfTestPtr(9, 1, 1, 1, 1)
			var next uint64
			retire := func(n int) {
				tbl.coldGateMu.Lock()
				defer tbl.coldGateMu.Unlock()
				keys := make([]ColdIndexDeleteKey, n)
				for i := range keys {
					next++
					keys[i] = ColdIndexDeleteKey{
						ItemIDHash: drainItemKey(next),
						MaxMutLSN:  tbl.appliedLSN.Load(),
					}
				}
				tbl.queuePendingIdxDeletesLocked(keys)
			}
			betweenSteps := 0
			tbl.setIdxDeleteBetweenStepsHook(func() {
				betweenSteps++
				retire(idxDeleteStepKeys)
			})

			removed := 0
			for i := range intervals {
				e.checkpoint(t)
				gid := makeGroupIDWithTS(e.clk.NowMS(), uint64(i+1))
				e.enqueue(t, ptr, gid, fmt.Sprintf("gc-%d", i), 6)
				e.clk.Advance(time.Second)
				e.claimAndAck(t, ptr, 8, 1)
				if err := tbl.CancelGroup(context.Background(), queue.CancelGroupReq{GroupID: gid}); err != nil {
					t.Fatalf("cancel group: %v", err)
				}
				retire(2 * idxDeleteStepKeys)
				removed += e.maintain(t).TombstonesGCd
				if !tbl.hasPendingIdxDeletes.Load() {
					t.Fatalf("interval %d: the delete queue is empty", i)
				}
			}
			if betweenSteps < intervals-1 {
				t.Fatalf("keys were retired between steps %d times, want at least %d", betweenSteps, intervals-1)
			}
			// a tombstone needs one later checkpoint to pass the WAL floor and
			// one more to leave the limit of the previous cut.
			if groups, _, _, _, _ := tbl.tombstones.Counts(); groups > 3 || removed == 0 {
				t.Fatalf("group tombstones left=%d removed=%d after %d intervals", groups, removed, intervals)
			}
		})
	}
}

// TestTombstoneGC_KeepsTombstoneForReader follows the steps of
// lookupLiveColdItemErrAt.  a refill and a GC run after the reader checked the
// retired keys and before it checks the tombstones.
func TestTombstoneGC_KeepsTombstoneForReader(t *testing.T) {
	ctx := context.Background()
	e := newGCEnv(t, 5, true)
	tbl := e.sh.Table()
	ptr := perfTestPtr(9, 1, 1, 1, 1)
	gid := makeGroupIDWithTS(e.clk.NowMS(), 1)
	keys := e.enqueue(t, ptr, gid, "reader", 5)
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: keys[2],
		GroupID:    gid,
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	e.checkpoint(t)
	e.clk.Advance(time.Second)

	maxValid, aborted := tbl.coldIdxReadState()
	ent, found, err := tbl.coldIdx.GetItem(keys[2], maxValid, aborted)
	if err != nil || !found || tbl.isColdIdxEntryRetired(ent.ItemIDHash, ent.SpillEpoch, ent.MutLSN) {
		t.Fatalf("canceled item is not in cold storage: found=%v err=%v", found, err)
	}
	e.claimAndAck(t, ptr, 4, 8)
	if !tbl.isColdIdxEntryRetired(ent.ItemIDHash, ent.SpillEpoch, ent.MutLSN) {
		t.Fatal("the refill did not retire the canceled item")
	}
	e.maintain(t)
	if maxValid < tbl.committedSpillEpoch.Load() {
		t.Fatal("a checkpoint ran, so the reader would retry")
	}
	if !tbl.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, ent.GroupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
		t.Fatal("GC removed the tombstone, so the reader returns a canceled item")
	}
}

// TestTombstoneGC_WaitsForRefillToRecordKeys starts MaintainCold while a
// refill removed a cold block but did not record the retired key.
func TestTombstoneGC_WaitsForRefillToRecordKeys(t *testing.T) {
	ctx := context.Background()
	e := newGCEnv(t, 5, true)
	tbl := e.sh.Table()
	ptr := perfTestPtr(9, 1, 1, 1, 1)
	gid := makeGroupIDWithTS(e.clk.NowMS(), 1)
	keys := e.enqueue(t, ptr, gid, "pop", 5)
	for _, k := range keys[1:] {
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: k,
			GroupID:    gid,
		}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	}
	// live cold items of another pointer keep coldItemCount above zero, so the
	// lookup reads the index.
	other := perfTestPtr(9, 1, 1, 1, 2)
	e.enqueue(t, other, makeGroupIDWithTS(e.clk.NowMS(), 2), "other", 5)
	e.checkpoint(t)
	e.clk.Advance(time.Second)

	ran := false
	done := make(chan error, 1)
	e.idx.onMark = func() {
		ran = true
		_, before, _, _, _ := tbl.tombstones.Counts()
		go func() {
			_, err := e.sh.MaintainCold(ctx, e.clk.NowMS(), 0)
			done <- err
		}()
		time.Sleep(100 * time.Millisecond)
		if _, after, _, _, _ := tbl.tombstones.Counts(); after != before {
			t.Errorf("GC removed %d tombstones before the refill recorded its keys", before-after)
		}
		if _, _, live, err := tbl.lookupLiveColdItemErr(keys[2]); live || err != nil {
			t.Errorf("canceled item: live=%v err=%v", live, err)
		}
	}
	e.claimAndAck(t, ptr, 3, 8)
	if !ran {
		t.Fatal("no refill retired a key")
	}
	if err := <-done; err != nil {
		t.Fatalf("maintain: %v", err)
	}
}

type gcModelItem struct {
	key  queue.ItemKey
	gid  [16]byte
	ptr  queue.PointerKey
	dead string
}

// TestTombstoneGC_RandomCrashModel checks after every operation that each
// canceled or acked item stays absent and each live item stays readable.
func TestTombstoneGC_RandomCrashModel(t *testing.T) {
	const (
		seeds = 24
		steps = 250
	)
	var removedWhilePending, crashes int
	for seed := 1; seed <= seeds; seed++ {
		e := newGCEnv(t, uint64(seed), seed%2 == 0)
		gc, cr := runGCModel(t, e, seed, steps)
		removedWhilePending += gc
		crashes += cr
		if t.Failed() {
			return
		}
	}
	if removedWhilePending == 0 || crashes < seeds {
		t.Fatalf("weak run: removed while pending=%d crashes=%d", removedWhilePending, crashes)
	}
}

func runGCModel(t *testing.T, e *gcEnv, seed, steps int) (removedWhilePending, crashes int) {
	t.Helper()
	ctx := context.Background()
	r := rand.New(rand.NewSource(int64(seed)))
	ptrs := []queue.PointerKey{
		perfTestPtr(9, 1, 1, 1, 1),
		perfTestPtr(9, 1, 1, 1, 2),
		perfTestPtr(9, 1, 1, 2, 3),
	}
	var (
		items    []*gcModelItem
		groupSeq uint64
		ptrSeq   = uint64(100)
	)
	byKey := make(map[queue.ItemKey]*gcModelItem)
	newGroup := func() [16]byte {
		groupSeq++
		return makeGroupIDWithTS(e.clk.NowMS(), groupSeq)
	}
	groups := [][16]byte{newGroup(), newGroup(), newGroup()}
	kill := func(why string, match func(*gcModelItem) bool) {
		for _, it := range items {
			if it.dead == "" && match(it) {
				it.dead = why
			}
		}
	}
	must := func(op string, err error) {
		if err != nil {
			t.Fatalf("seed %d %s: %v", seed, op, err)
		}
	}

	for step := range steps {
		tbl := e.sh.Table()
		op := "crash"
		switch x := r.Intn(100); {
		case x < 40:
			op = "enqueue"
			gid, ptr := groups[r.Intn(3)], ptrs[r.Intn(3)]
			for range 1 + r.Intn(6) {
				resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte(fmt.Sprintf("model-%d", len(items))),
					AtMS:    e.clk.NowMS() + int64(len(items)%7),
					Payload: make([]byte, 200),
				})
				if errors.Is(err, queue.ErrCanceled) {
					break
				}
				must(op, err)
				it := &gcModelItem{
					key: resp.ItemIDHash,
					gid: gid,
					ptr: ptr,
				}
				items = append(items, it)
				byKey[it.key] = it
			}
		case x < 58:
			op = "claim"
			e.clk.Advance(20 * time.Millisecond)
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptrs[r.Intn(3)],
				MaxItems:   1 + r.Intn(4),
				LeaseTTLMS: 30_000,
			})
			must(op, err)
			for _, c := range resp.Items {
				it := byKey[c.ItemIDHash]
				if it.dead != "" {
					t.Fatalf("seed %d step %d: claimed an item that is dead (%s)", seed, step, it.dead)
				}
				must("ack", tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: c.ItemIDHash,
					LeaseToken: c.LeaseToken,
				}))
				it.dead = "ack"
			}
		case x < 66:
			op = "cancel item"
			for _, it := range items {
				if it.dead == "" && r.Intn(8) == 0 {
					must(op, tbl.CancelItem(ctx, queue.CancelItemReq{
						Pointer:    it.ptr,
						ItemIDHash: it.key,
						GroupID:    it.gid,
					}))
					it.dead = op
					break
				}
			}
		case x < 71:
			op = "cancel group"
			i := r.Intn(3)
			gid := groups[i]
			must(op, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}))
			kill(op, func(it *gcModelItem) bool { return it.gid == gid })
			groups[i] = newGroup()
		case x < 74:
			op = "cancel pointer"
			i := r.Intn(3)
			ptr := ptrs[i]
			must(op, tbl.CancelPointer(ctx, ptr))
			kill(op, func(it *gcModelItem) bool { return it.ptr == ptr })
			if r.Intn(10) < 7 {
				ptrSeq++
				ptrs[i].BucketID, ptrs[i].KeyHash = ptrSeq, ptrSeq
			}
		case x < 76:
			op = "bulk cancel"
			scope := ptrs[0].Scope.L4
			must(op, tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: scope,
				StartMS:    0,
				EndMS:      e.clk.NowMS(),
			}))
			kill(op, func(it *gcModelItem) bool { return it.ptr.Scope.L4 == scope })
			e.clk.Advance(5 * time.Millisecond)
			groups = [][16]byte{newGroup(), newGroup(), newGroup()}
		case x < 86:
			op = "checkpoint"
			_, err := e.sh.FlushAndCheckpoint(ctx)
			must(op, err)
			if r.Intn(4) > 0 {
				must("reclaim", e.sh.ReclaimWAL(ctx))
			}
		case x < 96:
			op = "maintain"
			st := e.maintain(t)
			if tbl.hasPendingIdxDeletes.Load() {
				removedWhilePending += st.TombstonesGCd
			}
		default:
			crashes++
			e.crash(t)
		}

		for _, it := range items {
			_, err := e.sh.GetItem(ctx, it.key)
			if it.dead != "" && !errors.Is(err, queue.ErrNotFound) {
				t.Fatalf("seed %d step %d after %s: dead item (%s) is readable, err=%v", seed, step, op, it.dead, err)
			}
			if it.dead == "" && err != nil {
				t.Fatalf("seed %d step %d after %s: live item is lost: %v", seed, step, op, err)
			}
		}
	}
	return removedWhilePending, crashes
}

// TestTombstoneGC_StopsAfterRestore restores a checkpoint between the delete
// steps of MaintainCold.  the restore brings back a canceled item, so the GC
// at the end of the same pass must not remove its tombstone.
func TestTombstoneGC_StopsAfterRestore(t *testing.T) {
	ctx := context.Background()
	e := newGCEnv(t, 5, true)
	tbl := e.sh.Table()
	ptr := perfTestPtr(9, 1, 1, 1, 1)
	gid := makeGroupIDWithTS(e.clk.NowMS(), 1)
	keys := e.enqueue(t, ptr, gid, "restore", 5)
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: keys[2],
		GroupID:    gid,
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	other := perfTestPtr(9, 1, 1, 1, 2)
	e.enqueue(t, other, makeGroupIDWithTS(e.clk.NowMS(), 2), "other", 5)
	e.checkpoint(t)

	tbl.coldGateMu.Lock()
	tbl.queuePendingIdxDeletesLocked(drainDeleteKeys(0, 4*idxDeleteStepKeys, 1))
	ckpt, wrote, err := tbl.checkpointCutUnderColdGateLocked(ctx, nil)
	tbl.coldGateMu.Unlock()
	if err != nil || !wrote {
		t.Fatalf("checkpoint: wrote=%v err=%v", wrote, err)
	}
	e.clk.Advance(time.Second)
	e.claimAndAck(t, ptr, 4, 8)

	restored := false
	tbl.setIdxDeleteBetweenStepsHook(func() {
		if restored {
			return
		}
		restored = true
		if err := tbl.RestoreFromCheckpoint(ckpt); err != nil {
			t.Fatalf("restore: %v", err)
		}
	})
	if _, err := tbl.MaintainCold(ctx, e.clk.NowMS(), ckpt.CheckpointLSN+1, 0); err != nil {
		t.Fatalf("maintain: %v", err)
	}
	if !restored {
		t.Fatal("the restore did not run between delete steps")
	}
	if _, _, live, err := tbl.lookupLiveColdItemErr(keys[2]); live || err != nil {
		t.Fatalf("canceled item after the restore: live=%v err=%v", live, err)
	}
}

// TestIdxDelete_CrashScrubsQueuedRecords loses the delete queue in a crash
// after its checkpoint.  the records are hidden, and a scrub must remove them.
func TestIdxDelete_CrashScrubsQueuedRecords(t *testing.T) {
	ctx := context.Background()
	const records = 2 * maintainColdIdxScrubBudget
	e := newGCEnv(t, 5, true)
	tbl := e.sh.Table()
	ptr := perfTestPtr(9, 1, 1, 1, 1)
	e.enqueue(t, ptr, makeGroupIDWithTS(e.clk.NowMS(), 1), "crash", 3)

	keys := drainDeleteKeys(0, records, 1)
	entries := make([]ColdIndexEntry, len(keys))
	for i, k := range keys {
		entries[i] = ColdIndexEntry{
			ItemIDHash: k.ItemIDHash,
			GroupID:    k.GroupID,
			AtMS:       1,
			EnqueueLSN: 1,
			MutLSN:     1,
		}
	}
	tbl.coldGateMu.Lock()
	epoch := tbl.allocStagedEpochLocked()
	err := tbl.coldIdx.PutBatch(epoch, entries)
	tbl.publishStagedEpochLocked(epoch)
	tbl.queuePendingIdxDeletesLocked(keys)
	_, wrote, ckptErr := tbl.checkpointCutUnderColdGateLocked(ctx, nil)
	tbl.coldGateMu.Unlock()
	if err != nil || ckptErr != nil || !wrote {
		t.Fatalf("put=%v checkpoint=%v wrote=%v", err, ckptErr, wrote)
	}
	onDisk := func() int {
		n := 0
		for _, k := range keys {
			_, ok, err := e.sh.Table().coldIdx.GetItem(k.ItemIDHash, epoch, nil)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if ok {
				n++
			}
		}
		return n
	}

	e.crash(t)
	if got := onDisk(); got != records || e.sh.Table().hasPendingIdxDeletes.Load() {
		t.Fatalf("after the crash: records=%d want %d, pending=%v", got, records, e.sh.Table().hasPendingIdxDeletes.Load())
	}
	// each record has a delete marker, and a second pass confirms the result.
	for range 4*records/maintainColdIdxScrubBudget + 4 {
		e.checkpoint(t)
		e.maintain(t)
	}
	if got := onDisk(); got != 0 {
		t.Fatalf("%d of %d deleted records are still on disk", got, records)
	}
}

// TestReproH5 verifies that an idle shard with a pending post-crash cold index
// scrub reports HasPendingColdMaintWork()==true so maintenance schedules
// MaintainCold until all deleted records are scrubbed, and then transitions
// HasPendingColdMaintWork() back to false so idle shards stop spinning.
func TestReproH5(t *testing.T) {
	const records = 2 * maintainColdIdxScrubBudget
	for _, tc := range []struct {
		name   string
		marked bool
		ignore bool
	}{
		{"control_every_pass", true, true},
		{"primary_marked_once", true, false},
		{"follower_not_marked", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newGCEnv(t, 5, true)
			tbl := e.sh.Table()
			ptr := perfTestPtr(9, 1, 1, 1, 1)
			e.enqueue(t, ptr, makeGroupIDWithTS(e.clk.NowMS(), 1), "crash", 1)
			e.claimAndAck(t, ptr, 1, 8)
			keys := drainDeleteKeys(0, records, 1)
			entries := make([]ColdIndexEntry, len(keys))
			for i, k := range keys {
				entries[i] = ColdIndexEntry{
					ItemIDHash: k.ItemIDHash,
					GroupID:    k.GroupID,
					AtMS:       1,
					EnqueueLSN: 1,
					MutLSN:     1,
				}
			}
			tbl.coldGateMu.Lock()
			epoch := tbl.allocStagedEpochLocked()
			err := tbl.coldIdx.PutBatch(epoch, entries)
			tbl.publishStagedEpochLocked(epoch)
			tbl.queuePendingIdxDeletesLocked(keys)
			_, wrote, ckptErr := tbl.checkpointCutUnderColdGateLocked(ctx, nil)
			tbl.coldGateMu.Unlock()
			if err != nil || ckptErr != nil || !wrote {
				t.Fatalf("put=%v checkpoint=%v wrote=%v", err, ckptErr, wrote)
			}
			e.crash(t)
			tbl = e.sh.Table()
			st := tbl.Stats()
			seq, done := tbl.coldPtrVersionWriteSeq.Load(), tbl.coldPtrVersionScrubbedSeq.Load()
			if seq < done+coldPtrVersionScrubThreshold || st.ColdItemCount != 0 {
				t.Fatal("the shard is not idle with a scrub requested")
			}
			if !tbl.HasPendingColdMaintWork() {
				t.Fatal("HasPendingColdMaintWork() must be true while post-crash scrub is pending")
			}
			dirty := tc.marked || tbl.HasPendingColdMaintWork()
			passes := 0
			for dirty && passes < 64 {
				passes++
				stats, err := e.sh.MaintainCold(ctx, e.clk.NowMS(), 0)
				if err != nil {
					t.Fatal(err)
				}
				did := stats.FIFOItemsTrimmed > 0 || stats.WheelItemsTrimmed > 0 || stats.DefragReclaimed > 0 ||
					stats.BlocksFreed > 0 || stats.TombstonesGCd > 0 || stats.ColdIdxScrubbedKeys > 0
				dirty = tc.ignore || did || tbl.HasPendingColdMaintWork()
			}
			left := 0
			for _, k := range keys {
				_, ok, err := tbl.coldIdx.GetItem(k.ItemIDHash, epoch, nil)
				if err != nil {
					t.Fatal(err)
				}
				if ok {
					left++
				}
			}
			if left != 0 {
				t.Fatalf("%d passes, %d of %d deleted records left", passes, left, records)
			}
			if tbl.HasPendingColdMaintWork() {
				t.Fatalf("HasPendingColdMaintWork() must return false after all %d deleted records are scrubbed", records)
			}
		})
	}
}
