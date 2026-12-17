package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

var errPowerOff = errors.New("test: the power is off")

// powerFS fails every operation that starts after off is set.  a process that
// continues after its crash cannot then change the files of the next process.
type powerFS struct {
	*sim.SimFS
	off *atomic.Bool
}

type powerFile struct {
	sys.File
	off *atomic.Bool
}

func (p *powerFS) Open(name string) (sys.File, error) {
	if p.off.Load() {
		return nil, errPowerOff
	}
	f, err := p.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &powerFile{
		File: f,
		off:  p.off,
	}, nil
}

func (p *powerFS) Remove(name string) error {
	if p.off.Load() {
		return errPowerOff
	}
	return p.SimFS.Remove(name)
}

func (p *powerFS) Rename(oldName, newName string) error {
	if p.off.Load() {
		return errPowerOff
	}
	return p.SimFS.Rename(oldName, newName)
}

func (p *powerFS) SyncDir() error {
	if p.off.Load() {
		return errPowerOff
	}
	return p.SimFS.SyncDir()
}

func (p *powerFS) Lock(name string) (io.Closer, error) {
	if p.off.Load() {
		return nil, errPowerOff
	}
	return p.SimFS.Lock(name)
}

func (f *powerFile) Pwrite(b []byte, off int64) (int, error) {
	if f.off.Load() {
		return 0, errPowerOff
	}
	return f.File.Pwrite(b, off)
}

func (f *powerFile) Fdatasync() error {
	if f.off.Load() {
		return errPowerOff
	}
	return f.File.Fdatasync()
}

func (f *powerFile) Truncate(size int64) error {
	if f.off.Load() {
		return errPowerOff
	}
	return f.File.Truncate(size)
}

// slowFaultIdx uses all of the locked time of one delete step in each delete,
// so each step deletes one chunk.  one delete in failEvery fails.
type slowFaultIdx struct {
	*PebbleColdIndex
	clk       *sim.SimClock
	failEvery int64
	calls     atomic.Int64
	failures  atomic.Int64
}

func (x *slowFaultIdx) next() error {
	x.clk.Advance(idxDeleteStepLocked)
	if x.calls.Add(1)%x.failEvery == 0 {
		x.failures.Add(1)
		return errSimInjectedColdIdxRetry
	}
	return nil
}

func (x *slowFaultIdx) DeleteKeys(epoch uint64, keys []ColdIndexDeleteKey) error {
	if err := x.next(); err != nil {
		return err
	}
	return x.PebbleColdIndex.DeleteKeys(epoch, keys)
}

func (x *slowFaultIdx) DeleteShallowFIFOKeys(epoch uint64, keys []ShallowFIFOKey) error {
	if err := x.next(); err != nil {
		return err
	}
	return x.PebbleColdIndex.DeleteShallowFIFOKeys(epoch, keys)
}

// crashItem is one item of the ledger.  an operation counts only if it
// returned before the crash, so an item can also be neither live nor dead.
type crashItem struct {
	id     string
	key    queue.ItemKey
	ptr    queue.PointerKey
	group  *crashGroup
	live   atomic.Bool // the enqueue returned
	ending atomic.Bool // an ack or a cancel started
	dead   atomic.Bool // an ack or a cancel returned
}

func (it *crashItem) certainlyLive() bool { return it.live.Load() && !it.ending.Load() }

// crashGroup blocks new enqueues during its cancel, so the cancel covers every
// item in the group.
type crashGroup struct {
	id       [16]byte
	mu       sync.RWMutex
	canceled bool
}

type crashReach struct {
	crashes          int
	crashesInDrain   int // a crash while the drain had unlocked coldGateMu
	crashesWithQueue int // a crash with keys that the checkpoint already covers
	deleteFailures   int64
	keysDeleted      uint64
	acks, cancels    atomic.Int64
	groupReads       atomic.Int64 // reads that returned a cold item during queued deletes
	removedInQueue   atomic.Int64 // tombstones that GC removed during queued deletes
	missedReads      atomic.Int64 // reads that missed a live item and found it later
}

// crashRig runs one shard at a time on three file systems that share a ledger.
type crashRig struct {
	t      *testing.T
	seed   int64
	off    *atomic.Bool
	idx    *slowFaultIdx
	idxFS  *vfs.MemFS
	env    *realEnv
	mu     sync.Mutex
	items  []*crashItem
	byKey  sync.Map // queue.ItemKey to *crashItem
	groups []*crashGroup
	ptrs   []queue.PointerKey
	seq    atomic.Uint64
	reach  *crashReach
}

const (
	crashGroups = 12
	// crashBacklog keeps more items than a hot window, so refills always retire
	// cold records.
	crashBacklog      = 1200
	crashFailEvery    = 7
	crashRoundMinimum = 300 // acks in a round before its crash
	crashRoundWait    = 30 * time.Second
	crashReadAttempts = 1000
)

func newCrashRig(t *testing.T, seed int64, noShallow bool, reach *crashReach) *crashRig {
	t.Helper()
	r := &crashRig{
		t:     t,
		seed:  seed,
		off:   new(atomic.Bool),
		idxFS: vfs.NewCrashableMem(),
		reach: reach,
	}
	for i := range uint64(4) {
		r.ptrs = append(r.ptrs, perfTestPtr(9, 1, 1, 1, i+1))
	}
	for range crashGroups {
		r.groups = append(r.groups, r.newGroup(1))
	}
	r.env = openRealEnv(t, uint64(seed), func(o *coldqueue.Options) {
		o.PromoteThresholdBytes = 4 << 10
		o.MaxStagingBytes = 32 << 10
	}, func(o *ShardOptions) {
		o.MaxKHot = 1
		o.MinKHot = 1
		o.DisableShallowColdFIFO = noShallow
	})
	// openRealEnv has no hook for the file systems, so replace its first shard.
	r.reopen()
	return r
}

func (r *crashRig) newGroup(nowMS int64) *crashGroup {
	return &crashGroup{id: makeGroupIDWithTS(nowMS, r.seq.Add(1))}
}

// reopen starts the next process on the files that the crash kept.
func (r *crashRig) reopen() {
	r.t.Helper()
	old := r.env.sh
	oldIdx := r.idx
	if old != nil {
		_ = old.Close()
	}
	if oldIdx != nil {
		_ = oldIdx.Close()
	}
	if r.env.cold != nil {
		_ = r.env.cold.Close()
	}
	if r.env.w != nil {
		_ = r.env.w.Close()
	}
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/crash-index",
		FS:            r.idxFS,
		MemTableBytes: 2 << 20,
	})
	require.NoError(r.t, err)
	r.off = new(atomic.Bool)
	r.idx = &slowFaultIdx{
		PebbleColdIndex: idx,
		clk:             r.env.clk,
		failEvery:       crashFailEvery,
	}
	w, err := wal.Open(&powerFS{
		SimFS: r.env.walFS,
		off:   r.off,
	}, wal.WithClock(r.env.clk), wal.WithPerShardLSN(true))
	require.NoError(r.t, err)
	cOpts := r.env.coldOpts
	cOpts.FS = &powerFS{
		SimFS: r.env.coldFS,
		off:   r.off,
	}
	cold, err := coldqueue.Open(cOpts)
	require.NoError(r.t, err)
	sOpts := r.env.shOpts
	sOpts.WAL = w
	sOpts.Cold = cold
	sOpts.ColdIndex = r.idx
	sh, err := OpenShard(context.Background(), sOpts)
	require.NoError(r.t, err)
	r.env.w, r.env.cold, r.env.sh = w, cold, sh
}

func (r *crashRig) pickItem(rnd *rand.Rand) *crashItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.items) == 0 {
		return nil
	}
	return r.items[rnd.Intn(len(r.items))]
}

func (r *crashRig) pickGroup(rnd *rand.Rand) (int, *crashGroup) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := rnd.Intn(len(r.groups))
	return i, r.groups[i]
}

func (r *crashRig) groupItems(g *crashGroup) []*crashItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*crashItem
	for _, it := range r.items {
		if it.group == g {
			out = append(out, it)
		}
	}
	return out
}

// end runs fn, which acks or cancels items.
func (r *crashRig) end(items []*crashItem, fn func() error) error {
	for _, it := range items {
		it.ending.Store(true)
	}
	err := fn()
	if err == nil && !r.off.Load() {
		for _, it := range items {
			it.dead.Store(true)
		}
	}
	return err
}

// failed reports an error of a running process.  after the crash every error
// is correct.
func (r *crashRig) failed(op string, err error) bool {
	if err == nil {
		return false
	}
	if !r.off.Load() {
		r.t.Errorf("seed %d %s: %v", r.seed, op, err)
	}
	return true
}

func (r *crashRig) enqueue(ctx context.Context, tbl *Table, rnd *rand.Rand) {
	if tbl.Stats().BacklogSize > crashBacklog {
		time.Sleep(100 * time.Microsecond)
		return
	}
	_, g := r.pickGroup(rnd)
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.canceled {
		return
	}
	it := &crashItem{
		id:    fmt.Sprintf("c-%d", r.seq.Add(1)),
		ptr:   r.ptrs[rnd.Intn(len(r.ptrs))],
		group: g,
	}
	resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: it.ptr,
		GroupID: g.id,
		ItemID:  []byte(it.id),
		AtMS:    r.env.clk.NowMS(),
		Payload: make([]byte, 200),
	})
	if r.failed("enqueue", err) {
		return
	}
	it.key = resp.ItemIDHash
	if !r.off.Load() {
		it.live.Store(true)
	}
	// a claim can return the item before this line.  the claim then leaves it.
	r.byKey.Store(it.key, it)
	r.mu.Lock()
	r.items = append(r.items, it)
	r.mu.Unlock()
}

func (r *crashRig) claim(ctx context.Context, tbl *Table, rnd *rand.Rand) {
	var dead sync.Map
	r.byKey.Range(func(k, v any) bool {
		if v.(*crashItem).dead.Load() {
			dead.Store(k, true)
		}
		return true
	})
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    r.ptrs[rnd.Intn(len(r.ptrs))],
		MaxItems:   1 + rnd.Intn(24),
		LeaseTTLMS: 30_000,
	})
	if r.failed("claim", err) {
		return
	}
	for _, c := range resp.Items {
		if _, ok := dead.Load(c.ItemIDHash); ok {
			r.t.Errorf("seed %d: claimed dead item %s", r.seed, c.ItemID)
		}
		v, ok := r.byKey.Load(c.ItemIDHash)
		if !ok || rnd.Intn(16) == 0 {
			continue
		}
		it := v.(*crashItem)
		err := r.end([]*crashItem{it}, func() error {
			return tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: c.ItemIDHash,
				LeaseToken: c.LeaseToken,
			})
		})
		// a cancel can remove the lease first.
		if err == nil {
			r.reach.acks.Add(1)
		}
	}
}

func (r *crashRig) cancelItem(ctx context.Context, tbl *Table, rnd *rand.Rand) {
	it := r.pickItem(rnd)
	if it == nil || !it.certainlyLive() {
		return
	}
	err := r.end([]*crashItem{it}, func() error {
		return tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    it.ptr,
			ItemIDHash: it.key,
			GroupID:    it.group.id,
		})
	})
	if err == nil {
		r.reach.cancels.Add(1)
	}
	time.Sleep(300 * time.Microsecond)
}

func (r *crashRig) cancelGroup(ctx context.Context, tbl *Table, rnd *rand.Rand) {
	i, g := r.pickGroup(rnd)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.canceled {
		return
	}
	g.canceled = true
	err := r.end(r.groupItems(g), func() error {
		return tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: g.id})
	})
	r.failed("cancel group", err)
	r.mu.Lock()
	r.groups[i] = r.newGroup(r.env.clk.NowMS())
	r.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
}

func (r *crashRig) readItem(ctx context.Context, tbl *Table, rnd *rand.Rand) {
	it := r.pickItem(rnd)
	if it == nil {
		return
	}
	dead := it.dead.Load()
	_, err := tbl.GetItem(ctx, it.key)
	if r.off.Load() {
		return
	}
	switch {
	case dead && !errors.Is(err, queue.ErrNotFound):
		r.t.Errorf("seed %d: dead item %s is readable, err=%v", r.seed, it.id, err)
	case err != nil && it.certainlyLive():
		r.readAgain(it, func() bool {
			_, err := tbl.GetItem(ctx, it.key)
			return err == nil
		})
	}
}

// readAgain repeats a read that missed a live item.  the item is lost if every
// read misses it.
//
// KNOWN LIMITATION: a claim that takes an item from cold storage marks the old
// record superseded before it adds the item to the tracker.  GetItem and
// ItemsByGroup can miss the item between these two steps.
func (r *crashRig) readAgain(it *crashItem, found func() bool) {
	for range crashReadAttempts {
		if found() {
			r.reach.missedReads.Add(1)
			return
		}
		if r.off.Load() || !it.certainlyLive() {
			return
		}
		time.Sleep(100 * time.Microsecond)
	}
	r.t.Errorf("seed %d: live item %s stays unreadable", r.seed, it.id)
}

func (r *crashRig) readGroup(ctx context.Context, tbl *Table, rnd *rand.Rand) {
	_, g := r.pickGroup(rnd)
	items := r.groupItems(g)
	wasDead := make(map[queue.ItemKey]bool)
	for _, it := range items {
		wasDead[it.key] = it.dead.Load()
	}
	resp, err := tbl.ItemsByGroup(ctx, g.id)
	queued := tbl.hasPendingIdxDeletes.Load()
	if r.failed("group read", err) {
		return
	}
	if r.off.Load() {
		return
	}
	seen := make(map[queue.ItemKey]int)
	cold := false
	for _, s := range resp.Items {
		seen[s.ItemIDHash]++
		cold = cold || s.InCold
		if wasDead[s.ItemIDHash] {
			r.t.Errorf("seed %d: group read returned a dead item", r.seed)
		}
	}
	for _, it := range items {
		n := seen[it.key]
		if n > 1 {
			r.t.Errorf("seed %d: group read returned item %s %d times", r.seed, it.id, n)
		}
		if n == 0 && it.certainlyLive() && !resp.Truncated {
			r.readAgain(it, func() bool {
				again, err := tbl.ItemsByGroup(ctx, g.id)
				return err == nil && slices.ContainsFunc(again.Items, func(s queue.GroupJobSummary) bool {
					return s.ItemIDHash == it.key
				})
			})
		}
	}
	if cold && queued {
		r.reach.groupReads.Add(1)
	}
}

func (r *crashRig) maintain(ctx context.Context, sh *Shard) {
	st, err := sh.MaintainCold(ctx, r.env.clk.NowMS(), 0)
	// a failed delete stays queued and is not an error of this pass.
	r.failed("maintain", err)
	if sh.Table().hasPendingIdxDeletes.Load() {
		r.reach.removedInQueue.Add(int64(st.TombstonesGCd))
	}
}

func (r *crashRig) checkpoint(ctx context.Context, sh *Shard, rnd *rand.Rand) {
	_, err := sh.FlushAndCheckpoint(ctx)
	r.failed("checkpoint", err)
	if rnd.Intn(3) > 0 {
		r.failed("reclaim", sh.ReclaimWAL(ctx))
	}
	time.Sleep(time.Duration(rnd.Intn(4)) * time.Millisecond)
}

// coveredDeletes counts the queued keys that the last checkpoint covers.
func coveredDeletes(tbl *Table) int {
	tbl.coldGateMu.Lock()
	defer tbl.coldGateMu.Unlock()
	n := 0
	for i := range tbl.pendingIdxDeletes {
		if b := &tbl.pendingIdxDeletes[i]; b.upToEpoch <= tbl.committedSpillEpoch.Load() {
			keys, _ := b.size()
			n += keys
		}
	}
	return n
}

// powerLoss stops the process and keeps only synced data.  every file
// operation that a later one depends on returned before that one started, so
// the order below is one consistent state of the three file systems.
func (r *crashRig) powerLoss() {
	r.off.Store(true)
	r.idxFS = r.idxFS.CrashClone(vfs.CrashCloneCfg{
		UnsyncedDataPercent: 0,
	})
	r.env.walFS.Crash(sim.PowerLossDropAll)
	r.env.coldFS.Crash(sim.PowerLossDropAll)
}

// round runs all operations at the same time until the crash.  inDrain puts
// the crash between two delete steps.
func (r *crashRig) round(n int, inDrain bool) {
	r.t.Helper()
	ctx := context.Background()
	sh := r.env.sh
	tbl := sh.Table()
	startAcks := r.reach.acks.Load()
	var (
		once    sync.Once
		wg      sync.WaitGroup
		crashed = make(chan struct{})
	)
	crash := func(queued int, drain bool) {
		once.Do(func() {
			r.powerLoss()
			r.reach.crashes++
			if queued > 0 {
				r.reach.crashesWithQueue++
			}
			if drain {
				r.reach.crashesInDrain++
			}
			close(crashed)
		})
	}
	ready := func() bool { return r.reach.acks.Load()-startAcks >= crashRoundMinimum }
	if inDrain {
		tbl.setIdxDeleteBetweenStepsHook(func() {
			if !ready() {
				return
			}
			if queued := coveredDeletes(tbl); queued > 0 {
				crash(queued, true)
			}
		})
	}
	workers := []func(*rand.Rand){
		func(rnd *rand.Rand) { r.enqueue(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.enqueue(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.claim(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.claim(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.cancelItem(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.cancelGroup(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.readItem(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.readGroup(ctx, tbl, rnd) },
		func(rnd *rand.Rand) { r.checkpoint(ctx, sh, rnd) },
		func(rnd *rand.Rand) { r.maintain(ctx, sh) },
		func(rnd *rand.Rand) {
			// a flush keeps deletes that no checkpoint has synced yet.
			_ = r.idx.Flush(ctx)
			time.Sleep(time.Duration(rnd.Intn(3)) * time.Millisecond)
		},
	}
	for i, fn := range workers {
		rnd := rand.New(rand.NewSource(r.seed<<16 + int64(n)<<8 + int64(i)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !r.off.Load() && !r.t.Failed() {
				fn(rnd)
			}
		}()
	}
	if !inDrain {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(r.seed<<16 + int64(n)<<8 + 255))
			for !ready() && !r.t.Failed() {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(time.Duration(rnd.Intn(20)) * time.Millisecond)
			crash(coveredDeletes(tbl), false)
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-crashed:
	case <-done:
	case <-time.After(crashRoundWait):
		r.t.Errorf("seed %d round %d: no crash after %v, acks=%d", r.seed, n, crashRoundWait, r.reach.acks.Load()-startAcks)
		crash(0, false)
	}
	select {
	case <-done:
	case <-time.After(crashRoundWait):
		r.t.Fatalf("seed %d round %d: a worker did not stop after the crash", r.seed, n)
	}
	r.reach.deleteFailures += r.idx.failures.Load()
	r.reach.keysDeleted += tbl.ColdGateStats().IndexKeysDeleted
	if r.t.Failed() {
		r.t.FailNow()
	}
}

// check compares every item read and group read with the ledger.  an unknown
// item takes the state that the shard reports.
func (r *crashRig) check(when string) {
	r.t.Helper()
	ctx := context.Background()
	tbl := r.env.sh.Table()
	byGroup := make(map[*crashGroup][]*crashItem)
	for _, it := range r.items {
		_, err := tbl.GetItem(ctx, it.key)
		if err != nil && !errors.Is(err, queue.ErrNotFound) {
			r.t.Fatalf("seed %d %s: read %s: %v", r.seed, when, it.id, err)
		}
		found := err == nil
		switch {
		case it.dead.Load() && found:
			r.t.Errorf("seed %d %s: dead item %s is readable", r.seed, when, it.id)
		case it.certainlyLive() && !found:
			r.t.Errorf("seed %d %s: live item %s is lost", r.seed, when, it.id)
		}
		it.live.Store(found)
		it.ending.Store(!found)
		it.dead.Store(!found)
		byGroup[it.group] = append(byGroup[it.group], it)
	}
	for g, items := range byGroup {
		resp, err := tbl.ItemsByGroup(ctx, g.id)
		if err != nil || resp.Truncated {
			r.t.Fatalf("seed %d %s: group read: truncated=%v err=%v", r.seed, when, resp.Truncated, err)
		}
		seen := make(map[queue.ItemKey]int)
		for _, s := range resp.Items {
			seen[s.ItemIDHash]++
		}
		for _, it := range items {
			want := 0
			if it.live.Load() {
				want = 1
			}
			if got := seen[it.key]; got != want {
				r.t.Errorf("seed %d %s: group read returned item %s %d times, want %d", r.seed, when, it.id, got, want)
			}
		}
	}
	if r.t.Failed() {
		r.t.FailNow()
	}
}

// drain delivers every item.  each live item must come exactly once.
func (r *crashRig) drain() {
	r.t.Helper()
	ctx := context.Background()
	tbl := r.env.sh.Table()
	r.env.clk.Advance(time.Hour)
	for {
		resp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 1000})
		require.NoError(r.t, err)
		if resp.Requeued == 0 {
			break
		}
	}
	_, err := tbl.PromoteDue(ctx, r.env.clk.NowMS())
	require.NoError(r.t, err)
	got := make(map[queue.ItemKey]int)
	for _, ptr := range r.ptrs {
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 64,
			})
			require.NoError(r.t, err)
			if len(resp.Items) == 0 {
				break
			}
			for _, c := range resp.Items {
				got[c.ItemIDHash]++
				require.NoError(r.t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: c.ItemIDHash,
					LeaseToken: c.LeaseToken,
				}))
			}
		}
	}
	for _, it := range r.items {
		want := 0
		if it.live.Load() {
			want = 1
		}
		if n := got[it.key]; n != want {
			r.t.Errorf("seed %d: item %s came %d times, want %d", r.seed, it.id, n, want)
		}
	}
}

// TestIdxDeleteCrash_ConcurrentWork loses power while all operations run
// together, and then checks every item against what the clients saw.
func TestIdxDeleteCrash_ConcurrentWork(t *testing.T) {
	const rounds = 4
	seeds := 4
	if lockrank.Enabled {
		// the rank checks make each lock slow, and one round takes seconds.
		seeds = 1
	}
	reach := &crashReach{}
	for seed := range int64(seeds) {
		r := newCrashRig(t, seed+1, seed%2 == 0, reach)
		for n := range rounds {
			r.round(n, n%2 == 0)
			r.reopen()
			r.check(fmt.Sprintf("after crash %d", n))
			// maintenance after the crash also removes tombstones and records.
			for range 3 {
				r.checkpoint(context.Background(), r.env.sh, rand.New(rand.NewSource(1)))
				r.maintain(context.Background(), r.env.sh)
			}
			r.check(fmt.Sprintf("after maintenance %d", n))
		}
		r.drain()
		if t.Failed() {
			return
		}
	}
	t.Logf("crashes=%d in drain=%d with covered keys=%d keys deleted=%d failed deletes=%d acks=%d cancels=%d cold group reads=%d tombstones removed=%d missed reads=%d",
		reach.crashes, reach.crashesInDrain, reach.crashesWithQueue, reach.keysDeleted, reach.deleteFailures,
		reach.acks.Load(), reach.cancels.Load(), reach.groupReads.Load(), reach.removedInQueue.Load(), reach.missedReads.Load())
	require.Equal(t, seeds*rounds, reach.crashes)
	require.GreaterOrEqual(t, reach.crashesInDrain, seeds*rounds/2, "too few crashes between delete steps")
	require.GreaterOrEqual(t, reach.crashesWithQueue, seeds*rounds/2, "too few crashes with keys to delete")
	require.Positive(t, reach.deleteFailures, "no delete failed")
	require.Positive(t, reach.cancels.Load(), "no item was canceled")
	require.Positive(t, reach.groupReads.Load(), "no group read returned a cold item while deletes were queued")
	require.Positive(t, reach.removedInQueue.Load(), "no tombstone was removed while deletes were queued")
}
