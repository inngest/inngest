package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const (
	// kvLifecycleSeedEnv sets the seed of TestKVShardLifecycleUnderLoad.
	kvLifecycleSeedEnv = "STATESTORE_KV_LIFECYCLE_SEED"
	// kvLifecycleDurationEnv sets how long each mode runs its clients, in the
	// format of time.ParseDuration.
	kvLifecycleDurationEnv = "STATESTORE_KV_LIFECYCLE_DURATION"

	kvLifecycleDefaultSeed uint64 = 1
	kvLifecycleDefaultLoad        = 2 * time.Second
	// kvLifecycleTail is how long the writers run after the last lifecycle
	// step.  a write that met a fence leaves its key with more than one
	// possible state, and the next acknowledged write to the key ends that.
	kvLifecycleTail = 150 * time.Millisecond

	// kvLifecycleStall is how long acknowledged writes or lifecycle steps can
	// stop before the test fails.
	kvLifecycleStall = 4 * time.Second

	kvLifecycleWriters   = 6
	kvLifecycleReaders   = 3
	kvLifecycleValueKeys = 12
	kvLifecycleListKeys  = 3
	kvLifecycleItemIDs   = 10
	kvLifecycleMaxItems  = 6
	// kvLifecycleMaxStates is the most states the test tracks for one key.
	kvLifecycleMaxStates = 8
	// kvLifecycleOverlayBytes is small, so writes get ErrOverlayFull when the
	// engine apply is behind.
	kvLifecycleOverlayBytes = 48 << 10
	// kvLifecycleCompoundOverlayBytes is a tight overlay budget for the Pebble
	// compound-boundary test (small enough that mixed large values trigger
	// overlay pressure and ErrOverlayFull, large enough that 64-384 KiB values
	// commit and replicate).
	kvLifecycleCompoundOverlayBytes = 512 << 10
	kvLifecycleCompoundPhaseLoad    = 750 * time.Millisecond
)

type kvLifecycleMode struct {
	name           string
	commitTracking bool
	deferApply     bool
	// pebble also runs the mode on the Pebble backend.
	pebble bool
}

var kvLifecycleModes = []kvLifecycleMode{
	{
		name:           "commit_tracking_deferred_apply",
		commitTracking: true,
		deferApply:     true,
		pebble:         true,
	},
	{
		name:           "commit_tracking",
		commitTracking: true,
	},
	{
		name: "commit_on_finish",
	},
}

// TestKVShardLifecycleUnderLoad runs client reads and writes on a KVShard
// while one goroutine calls the shard lifecycle methods in a random order.
// it fails when acknowledged writes or lifecycle steps stop, and when a key
// does not have the result of its last acknowledged write.
func TestKVShardLifecycleUnderLoad(t *testing.T) {
	seed := kvLifecycleDefaultSeed
	if v := os.Getenv(kvLifecycleSeedEnv); v != "" {
		parsed, err := strconv.ParseUint(v, 10, 64)
		require.NoError(t, err)
		seed = parsed
	}
	load := kvLifecycleDefaultLoad
	if v := os.Getenv(kvLifecycleDurationEnv); v != "" {
		parsed, err := time.ParseDuration(v)
		require.NoError(t, err)
		load = parsed
	}
	t.Logf("%s=%d %s=%s", kvLifecycleSeedEnv, seed, kvLifecycleDurationEnv, load)

	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		for _, mode := range kvLifecycleModes {
			if kind == kvBackendPebble && !mode.pebble {
				continue
			}
			t.Run(mode.name, func(t *testing.T) {
				runKVLifecycle(t, kind, mode, seed, load)
			})
		}
	})
}

// kvLifecycleKey is one key with the prefix that every value written to it
// has.  a reader uses the prefix to find a value that belongs to another key.
type kvLifecycleKey struct {
	key kvstore.Key
	tag string
}

type kvLifecycleRun struct {
	kind          kvBackendKind
	mode          kvLifecycleMode
	overlayBytes  int64
	mixedPayloads bool
	largePad      string
	ctx           context.Context
	clk           *sim.SimClock
	sh            *KVGroup
	pool          *pebblepool.Pool
	memPool       *pebblepool.MemPool
	coord         *wal.NodeWALCoordinator

	// stopLifecycle ends the lifecycle goroutine and stop ends the clients
	// too.  bgStop ends the committer and the node loop, which must run until
	// the clients are done.
	stopLifecycle atomic.Bool
	stop          atomic.Bool
	bgStop        atomic.Bool
	// stalled is set when the watchdog fails the test.  Close is not called
	// then, because it waits for the locks of the goroutines that are stuck.
	stalled bool

	// commitGate stops the committer while the lifecycle goroutine truncates
	// or installs.  without it the committer commits an LSN that the truncate
	// removed.
	commitGate sync.Mutex
	// nodeWake starts a pass of the node loop before its timer.
	nodeWake chan struct{}

	// installGen is odd while a snapshot install is in progress.  a client
	// call that ran during an install has a result with no meaning, because
	// the engine was closed or empty.
	installGen atomic.Uint64

	// term is the last term given to AppendTermBarrier.  only the lifecycle
	// goroutine uses it while it runs.
	term uint64

	valueKeys [][]kvLifecycleKey
	listKeys  [][]kvLifecycleKey
	sweepKeys []kvstore.Key

	// stagedWrites counts acknowledged writes that put a record in the WAL.
	// a write that changes nothing returns without the WAL, even on a fenced
	// shard, so it is not counted.
	stagedWrites     atomic.Int64
	largeValueWrites atomic.Int64
	stepsDone        atomic.Int64
	currentStep      atomic.Pointer[string]

	reads             atomic.Int64
	otherWrites       atomic.Int64
	sweepOps          atomic.Int64
	sweepDeleted      atomic.Int64
	fencedErrs        atomic.Int64
	unknownErrs       atomic.Int64
	overlayFullErrs   atomic.Int64
	refused           atomic.Int64
	checkedReads      atomic.Int64
	pinAborts         atomic.Int64
	truncated         atomic.Int64
	reclaimedSegments atomic.Int64
	stepCounts        []atomic.Int64

	failMu   sync.Mutex
	failures []string
}

// failf records a failure and stops the run.  goroutines call it in place of
// t.Errorf, which panics when the test function has returned.
func (r *kvLifecycleRun) failf(format string, args ...any) {
	r.failMu.Lock()
	if len(r.failures) < 20 {
		r.failures = append(r.failures, fmt.Sprintf(format, args...))
	}
	r.failMu.Unlock()
	r.stop.Store(true)
}

func (r *kvLifecycleRun) takeFailures() []string {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	return slices.Clone(r.failures)
}

// duringInstall reports whether a snapshot install ran at any time since the
// caller read gen from installGen.
func (r *kvLifecycleRun) duringInstall(gen uint64) bool {
	return gen&1 == 1 || r.installGen.Load() != gen
}

// clientErr counts an error that a client can get from a healthy shard and
// records a failure for every other error. Check ErrMutationOutcomeUnknown
// before ErrFenced because post-stage fence errors wrap both.
func (r *kvLifecycleRun) clientErr(op string, err error) {
	switch {
	case errors.Is(err, engine.ErrMutationOutcomeUnknown):
		r.unknownErrs.Add(1)
	case errors.Is(err, engine.ErrFenced):
		r.fencedErrs.Add(1)
	default:
		r.failf("%s: unexpected error: %v", op, err)
	}
}

func openKVLifecycleGroup(
	t *testing.T,
	kind kvBackendKind,
	clk *sim.SimClock,
	walFS sys.FileStore,
	pebFS vfs.FS,
	metaFS sys.FileStore,
	modify func(*KVGroupConfig),
) (*KVGroup, *pebblepool.Pool, *pebblepool.MemPool, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	cfg := KVGroupConfig{
		GroupID:  kvTestShard,
		Clock:    clk,
		WALCoord: coord,
		WAL:      w,
	}
	var (
		pool    *pebblepool.Pool
		memPool *pebblepool.MemPool
	)
	switch kind {
	case kvBackendPebble:
		pool, err = pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pebFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		cfg.PebbleDB = pool.DBForGroup(kvTestShard)
		cfg.PebbleFS = pebFS
		cfg.SnapshotDir = "kvsnap"
	default:
		memPool, err = pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		cfg.MemDB = memPool.DBForGroup(kvTestShard)
		cfg.MetaFS = metaFS
	}
	if modify != nil {
		modify(&cfg)
	}
	sh, err := OpenKVGroup(cfg)
	require.NoError(t, err)
	return sh, pool, memPool, coord
}

func runKVLifecycle(t *testing.T, kind kvBackendKind, mode kvLifecycleMode, seed uint64, load time.Duration) {
	rng := sim.NewRand(seed).Derive(string(kind) + "/" + mode.name)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	r := &kvLifecycleRun{
		kind:     kind,
		mode:     mode,
		ctx:      context.Background(),
		clk:      clk,
		nodeWake: make(chan struct{}, 1),
	}
	var (
		pebFS  vfs.FS
		metaFS sys.FileStore
	)
	if kind == kvBackendPebble {
		pebFS = vfs.NewCrashableMem()
	} else {
		metaFS = sim.NewSimFS(rng.Derive("meta-fs"))
	}
	r.sh, r.pool, r.memPool, r.coord = openKVLifecycleGroup(t, kind, clk, sim.NewSimFS(rng.Derive("wal-fs")), pebFS, metaFS, func(c *KVGroupConfig) {
		c.CommitTracking = mode.commitTracking
		c.DeferEngineApply = mode.deferApply
		c.OverlayBytes = kvLifecycleOverlayBytes
		c.OnOverlayPressure = func() {
			select {
			case r.nodeWake <- struct{}{}:
			default:
			}
		}
	})
	defer r.close(t)

	_, err := r.sh.AppendTermBarrier(1)
	require.NoError(t, err)
	r.term = 1

	writers := make([]*kvLifecycleWriter, kvLifecycleWriters)
	for w := range writers {
		writers[w] = newKVLifecycleWriter(t, r, w, rng.Derive("writer-"+strconv.Itoa(w)))
	}
	for i := range 6 {
		r.sweepKeys = append(r.sweepKeys, kvTestKey(t, kvstore.KindValue, "sweep", fmt.Sprintf("sv-%d", i)))
	}
	for i := range 2 {
		r.sweepKeys = append(r.sweepKeys, kvTestKey(t, kvstore.KindList, "sweep", fmt.Sprintf("sl-%d", i)))
	}
	steps := r.stepTable()
	r.stepCounts = make([]atomic.Int64, len(steps))

	var clients, lifecycle, background sync.WaitGroup
	if mode.commitTracking {
		background.Go(r.committer)
	}
	if mode.deferApply {
		nodeRNG := rng.Derive("node-loop")
		background.Go(func() {
			r.nodeLoop(nodeRNG)
		})
	}
	for _, w := range writers {
		clients.Go(func() {
			w.run(r)
		})
	}
	for i := range kvLifecycleReaders {
		readerRNG := rng.Derive("reader-" + strconv.Itoa(i))
		clients.Go(func() {
			r.reader(readerRNG)
		})
	}
	sweepRNG := rng.Derive("sweeper")
	clients.Go(func() {
		r.sweeper(sweepRNG)
	})
	lifecycleRNG := rng.Derive("lifecycle")
	lifecycle.Go(func() {
		r.lifecycle(steps, lifecycleRNG)
	})

	r.watch(t, load, &lifecycle, &clients)
	r.bgStop.Store(true)
	r.join(t, "committer and node loop", &background)

	var counts []string
	for i := range steps {
		counts = append(counts, fmt.Sprintf("%s=%d", steps[i].name, r.stepCounts[i].Load()))
	}
	t.Logf("staged writes %d, other writes %d, reads %d, checked reads %d, sweep ops %d, sweep deleted %d", r.stagedWrites.Load(), r.otherWrites.Load(), r.reads.Load(), r.checkedReads.Load(), r.sweepOps.Load(), r.sweepDeleted.Load())
	t.Logf("client errors: fenced %d, outcome unknown %d, overlay full %d, refused %d", r.fencedErrs.Load(), r.unknownErrs.Load(), r.overlayFullErrs.Load(), r.refused.Load())
	t.Logf("lifecycle steps: %s", strings.Join(counts, " "))
	t.Logf("truncated records %d, reclaimed WAL segments %d, PinSnapshot ErrCatchupAborted %d", r.truncated.Load(), r.reclaimedSegments.Load(), r.pinAborts.Load())

	if failures := r.takeFailures(); len(failures) > 0 {
		t.Fatalf("%d failures, first ones:\n%s", len(failures), strings.Join(failures, "\n"))
	}
	for i := range steps {
		if !steps[i].skip(r) {
			require.Positive(t, r.stepCounts[i].Load(), "lifecycle step %s did not run", steps[i].name)
		}
	}
	require.Positive(t, r.stagedWrites.Load())
	require.Positive(t, r.sweepOps.Load())
	if r.mode.commitTracking && r.kind == kvBackendMem {
		require.Positive(t, r.unknownErrs.Load(), "expected in-flight writes to surface ErrMutationOutcomeUnknown across lifecycle transitions")
	}

	r.settle(t)
	checked, open := r.verify(t, writers)
	t.Logf("keys with one known state %d, keys with more than one possible state %d", checked, open)
}

// watch stops the lifecycle goroutine after load and the clients after
// kvLifecycleTail more, and returns when all of them are done.  it fails the
// test with all goroutine stacks when acknowledged writes or lifecycle steps
// stop for kvLifecycleStall.  the two are counted apart, because a write on a
// fenced shard returns an error at once and a counter of all calls moves
// even when the shard is stuck.
func (r *kvLifecycleRun) watch(t *testing.T, load time.Duration, lifecycle, clients *sync.WaitGroup) {
	t.Helper()
	lifecycleDone := make(chan struct{})
	go func() {
		lifecycle.Wait()
		close(lifecycleDone)
	}()
	clientsDone := make(chan struct{})
	go func() {
		clients.Wait()
		close(clientsDone)
	}()

	start := time.Now()
	lastWrites, lastSteps := int64(-1), int64(-1)
	writesAt, stepsAt := start, start
	var tailEnd time.Time
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-lifecycleDone:
			lifecycleDone = nil
			tailEnd = time.Now().Add(kvLifecycleTail)
			continue
		case <-clientsDone:
			// a failure stops the clients before the lifecycle goroutine
			// saw the stop.
			r.stopLifecycle.Store(true)
			r.join(t, "lifecycle goroutine", lifecycle)
			return
		case <-tick.C:
		}
		now := time.Now()
		if now.Sub(start) >= load {
			r.stopLifecycle.Store(true)
		}
		if !tailEnd.IsZero() && now.After(tailEnd) {
			r.stop.Store(true)
		}
		if n := r.stagedWrites.Load(); n != lastWrites {
			lastWrites, writesAt = n, now
		}
		if n := r.stepsDone.Load(); n != lastSteps || lifecycleDone == nil {
			lastSteps, stepsAt = n, now
		}
		// after a stop the counters do not move, and the goroutines must
		// return in the same time.
		if now.Sub(writesAt) < kvLifecycleStall && now.Sub(stepsAt) < kvLifecycleStall {
			continue
		}
		step := "none"
		if p := r.currentStep.Load(); p != nil {
			step = *p
		}
		r.stalled = true
		r.stop.Store(true)
		r.stopLifecycle.Store(true)
		r.bgStop.Store(true)
		kvLifecycleDumpGoroutines(t)
		t.Fatalf("no progress: last acknowledged write %s ago (%d total), last lifecycle step %s ago (%d total), lifecycle step in progress: %s, lifecycle stop requested: %v, client stop requested: %v",
			now.Sub(writesAt).Round(time.Millisecond), lastWrites, now.Sub(stepsAt).Round(time.Millisecond), lastSteps, step, r.stopLifecycle.Load(), !tailEnd.IsZero() && now.After(tailEnd))
	}
}

// join waits for goroutines of the test and fails with all goroutine stacks
// when they do not return.
func (r *kvLifecycleRun) join(t *testing.T, what string, wg *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(kvLifecycleStall):
		r.stalled = true
		kvLifecycleDumpGoroutines(t)
		t.Fatalf("%s did not return in %s", what, kvLifecycleStall)
	}
}

func (r *kvLifecycleRun) close(t *testing.T) {
	if r.stalled {
		return
	}
	done := make(chan error, 1)
	go func() {
		var errs []error
		if r.sh != nil {
			errs = append(errs, r.sh.Close())
		}
		if r.pool != nil {
			errs = append(errs, r.pool.Close())
		}
		if r.memPool != nil {
			errs = append(errs, r.memPool.Close())
		}
		if r.coord != nil {
			errs = append(errs, r.coord.Close())
		}
		done <- errors.Join(errs...)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("close: %v", err)
		}
	case <-time.After(kvLifecycleStall):
		kvLifecycleDumpGoroutines(t)
		t.Errorf("Close did not return in %s", kvLifecycleStall)
	}
}

func kvLifecycleDumpGoroutines(t *testing.T) {
	t.Helper()
	var buf bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&buf, 2)
	t.Logf("all goroutine stacks:\n%s", buf.String())
}

// committer plays the replication quorum of a single node.  it commits every
// durable LSN, which is what lets a write return when CommitTracking is on.
func (r *kvLifecycleRun) committer() {
	for !r.bgStop.Load() {
		r.commitGate.Lock()
		durable := r.sh.DurableLSN()
		advanced := durable > r.sh.CommittedLSN()
		if advanced {
			r.sh.SetCommittedLSN(durable)
		}
		r.commitGate.Unlock()
		if !advanced {
			time.Sleep(20 * time.Microsecond)
		}
	}
}

// nodeLoop plays the commit-persist loop of the node.  with DeferEngineApply
// nothing else writes wal.ckpt or moves committed records to the engine, so
// without it the overlay fills and every write returns ErrOverlayFull.
func (r *kvLifecycleRun) nodeLoop(rng *sim.Rand) {
	w := r.coord.WAL()
	for !r.bgStop.Load() {
		if err := w.PersistCommittedAll(); err != nil {
			r.failf("node loop: PersistCommittedAll: %v", err)
			return
		}
		if rng.IntN(2) == 0 {
			r.sh.NotifyPersistedCommit()
		} else if err := r.sh.ApplyPersisted(w.PersistedCommittedLSN(kvTestShard)); err != nil {
			r.failf("node loop: ApplyPersisted: %v", err)
			return
		}
		select {
		case <-r.nodeWake:
		case <-time.After(200 * time.Microsecond):
		}
	}
}

// -----------------------------------------------------------------------------
// lifecycle steps
// -----------------------------------------------------------------------------

type kvLifecycleStep struct {
	name string
	// every runs the step in one cycle out of every.  zero means each cycle.
	every int
	// memOnly keeps the step off the Pebble backend.
	memOnly bool
	run     func(r *kvLifecycleRun, rng *sim.Rand) error
}

func (s *kvLifecycleStep) skip(r *kvLifecycleRun) bool {
	return s.memOnly && r.kind != kvBackendMem
}

// stepTable returns every lifecycle call that the test makes on the
// live primary.  each step leaves the shard unfenced at the current term.
func (r *kvLifecycleRun) stepTable() []kvLifecycleStep {
	return []kvLifecycleStep{
		{
			name: "term_barrier",
			run:  (*kvLifecycleRun).stepTermBarrier,
		},
		{
			name: "fence_unfence",
			run:  (*kvLifecycleRun).stepFenceUnfence,
		},
		{
			name: "fence_follower_promote",
			run:  (*kvLifecycleRun).stepFenceFollowerPromote,
		},
		{
			name: "set_fenced",
			run:  (*kvLifecycleRun).stepSetFenced,
		},
		{
			name: "reclaim_wal",
			run:  (*kvLifecycleRun).stepReclaimWAL,
		},
		{
			name: "flush_pin_snapshot",
			run:  (*kvLifecycleRun).stepFlushPinSnapshot,
		},
		{
			name: "persist_and_apply_committed",
			run:  (*kvLifecycleRun).stepPersistAndApplyCommitted,
		},
		{
			name: "flush_pending_replicated",
			run:  (*kvLifecycleRun).stepFlushPendingReplicated,
		},
		{
			name: "has_pending_apply",
			run:  (*kvLifecycleRun).stepHasPendingApply,
		},
		{
			name: "truncate_suffix",
			run:  (*kvLifecycleRun).stepTruncateSuffix,
		},
		{
			name:  "snapshot_install",
			every: 4,
			run:   (*kvLifecycleRun).stepSnapshotInstall,
		},
	}
}

func (r *kvLifecycleRun) lifecycle(steps []kvLifecycleStep, rng *sim.Rand) {
	order := make([]int, 0, len(steps))
	stopped := func() bool {
		return r.stopLifecycle.Load() || r.stop.Load()
	}
	for cycle := 0; !stopped(); cycle++ {
		order = order[:0]
		for i := range steps {
			if steps[i].skip(r) || (steps[i].every > 0 && cycle%steps[i].every != 0) {
				continue
			}
			order = append(order, i)
		}
		for i := len(order) - 1; i > 0; i-- {
			j := rng.IntN(i + 1)
			order[i], order[j] = order[j], order[i]
		}
		for _, i := range order {
			if stopped() {
				return
			}
			r.currentStep.Store(&steps[i].name)
			if err := steps[i].run(r, rng); err != nil {
				r.failf("lifecycle step %s: %v", steps[i].name, err)
				return
			}
			r.currentStep.Store(nil)
			r.stepCounts[i].Add(1)
			r.stepsDone.Add(1)
			// the pause lets writes through between two steps that fence.
			time.Sleep(rng.DurationRange(200*time.Microsecond, 1500*time.Microsecond))
		}
	}
}

func (r *kvLifecycleRun) promote() error {
	r.term++
	if _, err := r.sh.AppendTermBarrier(r.term); err != nil {
		return fmt.Errorf("AppendTermBarrier(%d): %w", r.term, err)
	}
	r.sh.Unfence(r.term)
	return nil
}

func (r *kvLifecycleRun) stepTermBarrier(_ *sim.Rand) error {
	r.term++
	lsn, err := r.sh.AppendTermBarrier(r.term)
	if err != nil {
		return err
	}
	if got := r.sh.Term(); got != r.term {
		return fmt.Errorf("term %d after AppendTermBarrier(%d) at lsn %d", got, r.term, lsn)
	}
	return nil
}

func (r *kvLifecycleRun) stepFenceUnfence(rng *sim.Rand) error {
	if _, _, _, err := r.sh.Fence(); err != nil {
		return err
	}
	time.Sleep(rng.DurationRange(0, 200*time.Microsecond))
	r.sh.Unfence(r.term)
	return nil
}

// stepFenceFollowerPromote makes the shard a follower and then a primary at
// a new term, which is what a node does when it loses and wins an election.
func (r *kvLifecycleRun) stepFenceFollowerPromote(rng *sim.Rand) error {
	if _, _, _, err := r.sh.Fence(); err != nil {
		return err
	}
	r.sh.UnfenceFollower(r.term)
	time.Sleep(rng.DurationRange(0, 200*time.Microsecond))
	if _, _, _, err := r.sh.Fence(); err != nil {
		return err
	}
	return r.promote()
}

func (r *kvLifecycleRun) stepSetFenced(rng *sim.Rand) error {
	r.sh.SetFenced(true)
	time.Sleep(rng.DurationRange(0, 200*time.Microsecond))
	r.sh.SetFenced(false)
	return nil
}

// stepReclaimWAL does the WAL maintenance of a node.  the seal and the
// coordinator reclaim also keep the WAL files small.  the sim FS copies a
// file on each append, so without them the writes get slower as the run
// gets longer.
func (r *kvLifecycleRun) stepReclaimWAL(_ *sim.Rand) error {
	if err := r.sh.ReclaimWAL(); err != nil {
		return fmt.Errorf("ReclaimWAL: %w", err)
	}
	if err := r.coord.WAL().SealActiveSegment(); err != nil {
		return fmt.Errorf("SealActiveSegment: %w", err)
	}
	n, err := r.coord.Reclaim(0)
	if err != nil {
		return fmt.Errorf("coordinator Reclaim: %w", err)
	}
	r.reclaimedSegments.Add(int64(n))
	return nil
}

func (r *kvLifecycleRun) stepFlushPinSnapshot(_ *sim.Rand) error {
	lsn := r.sh.CommittedLSN()
	if err := r.sh.FlushForSnapshot(r.ctx, lsn, 0); err != nil {
		return fmt.Errorf("FlushForSnapshot(%d): %w", lsn, err)
	}
	pinID, pinned, files, unpin, err := r.sh.PinSnapshotWithHandle(lsn)
	if errors.Is(err, ErrCatchupAborted) {
		r.pinAborts.Add(1)
		return nil
	}
	if err != nil {
		return fmt.Errorf("PinSnapshotWithHandle(%d): %w", lsn, err)
	}
	defer unpin()
	if pinned < lsn {
		return fmt.Errorf("PinSnapshotWithHandle(%d) pinned lsn %d", lsn, pinned)
	}
	buf := make([]byte, 512)
	for _, f := range files {
		if f.Size == 0 {
			continue
		}
		if _, err := r.sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, 0, buf); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("ReadSnapshotChunkForPin(%d, %s): %w", pinID, f.Name, err)
		}
	}
	return nil
}

func (r *kvLifecycleRun) stepPersistAndApplyCommitted(_ *sim.Rand) error {
	return r.sh.PersistAndApplyCommitted()
}

func (r *kvLifecycleRun) stepFlushPendingReplicated(_ *sim.Rand) error {
	return r.sh.FlushPendingReplicated()
}

func (r *kvLifecycleRun) stepHasPendingApply(_ *sim.Rand) error {
	_ = r.sh.HasPendingApply()
	if err := r.sh.LastApplyError(); err != nil {
		return fmt.Errorf("LastApplyError: %w", err)
	}
	if err := r.sh.FlushWAL(); err != nil {
		return fmt.Errorf("FlushWAL: %w", err)
	}
	// each value is read before the value that must be at or above it, so a
	// concurrent advance cannot break the order.
	applied := r.sh.EngineAppliedLSN()
	committed := r.sh.CommittedLSN()
	durable := r.sh.DurableLSN()
	if applied > committed {
		return fmt.Errorf("engine applied lsn %d is above committed lsn %d", applied, committed)
	}
	if committed > durable {
		return fmt.Errorf("committed lsn %d is above durable lsn %d", committed, durable)
	}
	return nil
}

// stepTruncateSuffix drops the uncommitted end of the WAL, which is what a
// primary does after it lost its term.  the anchor is the end of the WAL at a
// fence that the committer cannot pass, so it is at or above the committed
// and the applied LSN.
func (r *kvLifecycleRun) stepTruncateSuffix(rng *sim.Rand) error {
	r.commitGate.Lock()
	defer r.commitGate.Unlock()

	anchorTerm, anchorLSN, anchorHash, err := r.sh.Fence()
	if err != nil {
		return err
	}
	if r.mode.commitTracking {
		// the committer is stopped, so each write that is staged now waits
		// for a commit and is above the anchor.  without CommitTracking a
		// write commits its own record, and the anchor stays at the end of
		// the WAL.
		r.sh.Unfence(r.term)
		time.Sleep(rng.DurationRange(50*time.Microsecond, 300*time.Microsecond))
		if _, _, _, err := r.sh.Fence(); err != nil {
			return err
		}
	}

	dropped := r.sh.DurableLSN() - anchorLSN
	if rng.IntN(2) == 0 {
		if err := r.sh.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash); err != nil {
			return fmt.Errorf("TruncateUnappliedSuffix(%d): %w", anchorLSN, err)
		}
	} else {
		if err := r.sh.TruncateWAL(anchorTerm, anchorLSN, anchorHash); err != nil {
			return fmt.Errorf("TruncateWAL(%d): %w", anchorLSN, err)
		}
		if err := r.sh.RebuildFromWAL(anchorLSN); err != nil {
			return fmt.Errorf("RebuildFromWAL(%d): %w", anchorLSN, err)
		}
	}
	if got := r.sh.DurableLSN(); got != anchorLSN {
		return fmt.Errorf("durable lsn %d after truncate to %d", got, anchorLSN)
	}
	r.truncated.Add(int64(dropped))
	return r.promote()
}

// stepSnapshotInstall installs a snapshot of the shard on the shard itself.
// the snapshot is taken at the end of the WAL on a fenced shard, so the
// install keeps every write.  clients run during the install and their
// results are not checked, because the engine is closed or empty.
func (r *kvLifecycleRun) stepSnapshotInstall(rng *sim.Rand) error {
	r.commitGate.Lock()
	defer r.commitGate.Unlock()

	term, lsn, hash, err := r.sh.Fence()
	if err != nil {
		return err
	}
	if r.mode.commitTracking {
		r.sh.SetCommittedLSN(lsn)
	}
	if err := r.sh.FlushForSnapshot(r.ctx, lsn, 0); err != nil {
		return fmt.Errorf("FlushForSnapshot(%d): %w", lsn, err)
	}
	pinID, pinned, files, unpin, err := r.sh.PinSnapshotWithHandle(lsn)
	if err != nil {
		return fmt.Errorf("PinSnapshotWithHandle(%d): %w", lsn, err)
	}
	defer unpin()
	if pinned != lsn {
		return fmt.Errorf("PinSnapshot(%d) pinned lsn %d on a fenced shard", lsn, pinned)
	}

	r.installGen.Add(1)
	if err := r.sh.WipeForInstall(); err != nil {
		return fmt.Errorf("WipeForInstall: %w", err)
	}
	if rng.IntN(2) == 0 {
		r.sh.AbortSnapshotInstall()
		if !r.sh.NeedsCatchup() {
			return errors.New("NeedsCatchup is false after AbortSnapshotInstall")
		}
		if err := r.sh.WipeForInstall(); err != nil {
			return fmt.Errorf("second WipeForInstall: %w", err)
		}
	}
	buf := make([]byte, 4096)
	for _, f := range files {
		for off := int64(0); off < f.Size; {
			n, rErr := r.sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				return fmt.Errorf("ReadSnapshotChunkForPin(%d, %s, %d): %w", pinID, f.Name, off, rErr)
			}
			if n > 0 {
				if err := r.sh.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]); err != nil {
					return fmt.Errorf("WriteSnapshotChunk(%s, %d): %w", f.Name, off, err)
				}
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		if err := r.sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum); err != nil {
			return fmt.Errorf("FinalizeSnapshotFile(%s): %w", f.Name, err)
		}
	}
	if err := r.sh.ResetFromSnapshot(term, lsn, hash); err != nil {
		return fmt.Errorf("ResetFromSnapshot(%d): %w", lsn, err)
	}
	r.installGen.Add(1)

	if r.sh.NeedsCatchup() {
		return errors.New("NeedsCatchup is true after ResetFromSnapshot")
	}
	if applied, committed := r.sh.EngineAppliedLSN(), r.sh.CommittedLSN(); applied != lsn || committed != lsn {
		return fmt.Errorf("engine applied lsn %d and committed lsn %d after an install at %d", applied, committed, lsn)
	}
	return r.promote()
}

// -----------------------------------------------------------------------------
// writers
// -----------------------------------------------------------------------------

type kvLifecycleValueState struct {
	present bool
	val     string
	exp     int64
}

// kvLifecycleValue is what one writer knows about one of its value keys.
type kvLifecycleValue struct {
	kvLifecycleKey
	// states contains every state the key can have.  an acknowledged write
	// leaves one.  a write that returned an error adds the state it asked
	// for, because its record can be in the WAL.
	states []kvLifecycleValueState
	// open is set when states got too long.  any state is accepted until the
	// next acknowledged Set or Delete.
	open bool
	// ver is the version of the key, and zero for a key that does not exist.
	// it is valid when verKnown is set.
	ver      uint64
	verKnown bool
	// maxVer is the highest version that a Set returned for the key.
	maxVer uint64
	seq    int
}

func (v *kvLifecycleValue) ack(s kvLifecycleValueState) {
	v.states = append(v.states[:0], s)
	v.open = false
}

func (v *kvLifecycleValue) maybe(s kvLifecycleValueState) {
	if v.open || slices.Contains(v.states, s) {
		return
	}
	if len(v.states) >= kvLifecycleMaxStates {
		v.states, v.open = nil, true
		return
	}
	v.states = append(v.states, s)
}

type kvLifecycleItem struct {
	id  string
	val string
}

// kvLifecycleList is what one writer knows about one of its list keys.
// states and open work as in kvLifecycleValue.
type kvLifecycleList struct {
	kvLifecycleKey
	states [][]kvLifecycleItem
	open   bool
	seq    int
}

func (l *kvLifecycleList) has(s []kvLifecycleItem) bool {
	return slices.ContainsFunc(l.states, func(o []kvLifecycleItem) bool {
		return slices.Equal(o, s)
	})
}

func (l *kvLifecycleList) ack(s []kvLifecycleItem) {
	l.states = append(l.states[:0], s)
	l.open = false
}

func (l *kvLifecycleList) maybe(s []kvLifecycleItem) {
	if l.open || l.has(s) {
		return
	}
	if len(l.states) >= kvLifecycleMaxStates {
		l.states, l.open = nil, true
		return
	}
	l.states = append(l.states, s)
}

// narrow replaces each state with the result of fn and drops the states for
// which fn returns false.  it reports whether a state is left.
func (l *kvLifecycleList) narrow(fn func(s []kvLifecycleItem) ([]kvLifecycleItem, bool)) bool {
	if l.open {
		return true
	}
	old := l.states
	l.states = nil
	for _, s := range old {
		if next, ok := fn(s); ok && !l.has(next) {
			l.states = append(l.states, next)
		}
	}
	return len(l.states) > 0
}

func kvLifecycleItemIndex(s []kvLifecycleItem, id string) int {
	return slices.IndexFunc(s, func(it kvLifecycleItem) bool {
		return it.id == id
	})
}

// kvLifecyclePush returns the list after a push that wrote, and false when
// the push writes nothing to this list.
func kvLifecyclePush(s []kvLifecycleItem, it kvLifecycleItem, overwrite bool) ([]kvLifecycleItem, bool) {
	i := kvLifecycleItemIndex(s, it.id)
	switch {
	case i >= 0 && !overwrite:
		return nil, false
	case i >= 0:
		next := slices.Clone(s)
		next[i] = it
		return next, true
	case len(s) >= kvLifecycleMaxItems:
		return nil, false
	default:
		return append(slices.Clone(s), it), true
	}
}

func kvLifecycleRemove(s []kvLifecycleItem, ids []string) []kvLifecycleItem {
	return slices.DeleteFunc(slices.Clone(s), func(it kvLifecycleItem) bool {
		return slices.Contains(ids, it.id)
	})
}

type kvLifecycleWriter struct {
	id     int
	rng    *sim.Rand
	values []kvLifecycleValue
	lists  []kvLifecycleList
	buf    []byte
}

func newKVLifecycleWriter(t *testing.T, r *kvLifecycleRun, id int, rng *sim.Rand) *kvLifecycleWriter {
	t.Helper()
	w := &kvLifecycleWriter{
		id:  id,
		rng: rng,
	}
	var valueKeys, listKeys []kvLifecycleKey
	for i := range kvLifecycleValueKeys {
		name := fmt.Sprintf("w%d-v%d", id, i)
		k := kvLifecycleKey{
			key: kvTestKey(t, kvstore.KindValue, "lifecycle", name),
			tag: name + "_",
		}
		valueKeys = append(valueKeys, k)
		w.values = append(w.values, kvLifecycleValue{
			kvLifecycleKey: k,
			states:         []kvLifecycleValueState{{}},
			verKnown:       true,
		})
	}
	for i := range kvLifecycleListKeys {
		name := fmt.Sprintf("w%d-l%d", id, i)
		k := kvLifecycleKey{
			key: kvTestKey(t, kvstore.KindList, "lifecycle", name),
			tag: name + "_",
		}
		listKeys = append(listKeys, k)
		w.lists = append(w.lists, kvLifecycleList{
			kvLifecycleKey: k,
			states:         [][]kvLifecycleItem{nil},
		})
	}
	r.valueKeys = append(r.valueKeys, valueKeys)
	r.listKeys = append(r.listKeys, listKeys)
	return w
}

func (w *kvLifecycleWriter) run(r *kvLifecycleRun) {
	for !r.stop.Load() {
		w.step(r)
	}
}

func (w *kvLifecycleWriter) step(r *kvLifecycleRun) {
	v := &w.values[w.rng.IntN(len(w.values))]
	l := &w.lists[w.rng.IntN(len(w.lists))]
	switch n := w.rng.IntN(100); {
	case n < 22:
		w.set(r, v, false)
	case n < 34:
		w.set(r, v, true)
	case n < 40:
		w.del(r, v, false)
	case n < 44:
		w.del(r, v, true)
	case n < 54:
		w.extend(r, v)
	case n < 62:
		w.readValue(r, v)
	case n < 82:
		w.push(r, l)
	case n < 90:
		w.remove(r, l)
	case n < 93:
		w.clear(r, l)
	default:
		w.readList(r, l)
	}
}

// expected returns a version check for a conditional write, and whether the
// check is made wrong on purpose so that the write must return ErrConflict.
func (w *kvLifecycleWriter) expected(v *kvLifecycleValue) (*uint64, bool) {
	if !v.verKnown {
		return nil, false
	}
	ver := v.ver
	wrong := w.rng.IntN(4) == 0
	if wrong {
		ver += 1 + uint64(w.rng.IntN(3))
	}
	return &ver, wrong
}

func (w *kvLifecycleWriter) set(r *kvLifecycleRun, v *kvLifecycleValue, conditional bool) {
	v.seq++
	var val string
	if r.mixedPayloads {
		var padLen int
		switch w.rng.IntN(12) {
		case 0, 1:
			// Large value (64 KiB .. 320 KiB) exercising Pebble value separation,
			// tight overlay pressure, RecKVOp, Truncate, and SnapshotInstall.
			padLen = (64 << 10) + w.rng.IntN(256<<10)
		case 2:
			// Oversized boundary value (> 512 KiB overlay budget) testing
			// immediate ErrOverlayFull rejection without corrupting state.
			padLen = (520 << 10) + w.rng.IntN(64<<10)
		case 3:
			// Medium value (4 KiB .. 32 KiB).
			padLen = (4 << 10) + w.rng.IntN(28<<10)
		case 4:
			// Tiny boundary value (just tag + seq).
			padLen = 0
		default:
			// Small value (1 B .. 1 KiB).
			padLen = 1 + w.rng.IntN(1024)
		}
		if padLen == 0 {
			val = v.tag + strconv.Itoa(v.seq)
		} else {
			seqStr := strconv.Itoa(v.seq)
			val = v.tag + seqStr + "_" + r.largePad[:padLen] + "_e" + seqStr
		}
	} else {
		val = v.tag + strconv.Itoa(v.seq) + "_" + strings.Repeat("x", w.rng.IntN(64)<<w.rng.IntN(5))
	}
	req := kvstore.SetReq{
		Key:   v.key,
		Value: []byte(val),
	}
	next := kvLifecycleValueState{
		present: true,
		val:     val,
	}
	if w.rng.IntN(2) == 0 {
		req.TTL = time.Hour
		next.exp = r.clk.NowMS() + time.Hour.Milliseconds()
	}
	wrong := false
	if conditional {
		req.Expected, wrong = w.expected(v)
	}

	gen := r.installGen.Load()
	var meta kvstore.Meta
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		var sErr error
		meta, sErr = tbl.Set(r.ctx, req)
		return sErr
	})
	if r.duringInstall(gen) {
		switch {
		case err == nil:
			// Set always stages in the WAL, so err == nil means it ran on the
			// live table (before Fence or after promote) rather than an aborted
			// empty engine.
			switch {
			case wrong:
				r.failf("Set %s with a wrong Expected %d returned nil during install, version is %d", v.tag, *req.Expected, v.ver)
			case meta.Version <= v.maxVer:
				r.failf("Set %s returned version %d during install, an earlier Set returned %d", v.tag, meta.Version, v.maxVer)
			case v.verKnown && v.ver != 0 && meta.Version != v.ver+1:
				r.failf("Set %s returned version %d after version %d during install", v.tag, meta.Version, v.ver)
			case meta.ExpiresAtMS != next.exp:
				r.failf("Set %s returned expiry %d during install, want %d", v.tag, meta.ExpiresAtMS, next.exp)
			}
			v.ack(next)
			v.ver, v.verKnown, v.maxVer = meta.Version, true, meta.Version
			r.stagedWrites.Add(1)
			if len(req.Value) >= 64<<10 {
				r.largeValueWrites.Add(1)
			}
		case errors.Is(err, engine.ErrMutationOutcomeUnknown):
			r.clientErr("Set", err)
			v.maybe(next)
			v.verKnown = false
		case errors.Is(err, kvstore.ErrConflict):
			r.refused.Add(1)
		case errors.Is(err, kvstore.ErrOverlayFull):
			r.overlayFullErrs.Add(1)
		default:
			r.clientErr("Set", err)
		}
		return
	}
	switch {
	case err == nil:
		switch {
		case wrong:
			r.failf("Set %s with a wrong Expected %d returned nil, version is %d", v.tag, *req.Expected, v.ver)
		case meta.Version <= v.maxVer:
			r.failf("Set %s returned version %d, an earlier Set returned %d", v.tag, meta.Version, v.maxVer)
		case v.verKnown && v.ver != 0 && meta.Version != v.ver+1:
			r.failf("Set %s returned version %d after version %d", v.tag, meta.Version, v.ver)
		case meta.ExpiresAtMS != next.exp:
			r.failf("Set %s returned expiry %d, want %d", v.tag, meta.ExpiresAtMS, next.exp)
		}
		v.ack(next)
		v.ver, v.verKnown, v.maxVer = meta.Version, true, meta.Version
		r.stagedWrites.Add(1)
		if len(req.Value) >= 64<<10 {
			r.largeValueWrites.Add(1)
		}
	case errors.Is(err, kvstore.ErrConflict):
		if !wrong {
			r.failf("Set %s returned ErrConflict, Expected %v, version known %v is %d", v.tag, req.Expected != nil, v.verKnown, v.ver)
		}
		r.refused.Add(1)
	case errors.Is(err, kvstore.ErrOverlayFull):
		r.overlayFullErrs.Add(1)
	default:
		r.clientErr("Set", err)
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			v.maybe(next)
			v.verKnown = false
		}
	}
}

func (w *kvLifecycleWriter) del(r *kvLifecycleRun, v *kvLifecycleValue, conditional bool) {
	req := kvstore.DeleteReq{
		Key: v.key,
	}
	wrong := false
	if conditional {
		req.Expected, wrong = w.expected(v)
	}

	gen := r.installGen.Load()
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		return tbl.Delete(r.ctx, req)
	})
	if r.duringInstall(gen) {
		switch {
		case err == nil:
			// Could be a real delete on the live table or a no-op delete on
			// an empty engine during AbortSnapshotInstall.
			v.maybe(kvLifecycleValueState{})
			v.verKnown = false
			r.otherWrites.Add(1)
		case errors.Is(err, engine.ErrMutationOutcomeUnknown):
			r.clientErr("Delete", err)
			v.maybe(kvLifecycleValueState{})
			v.verKnown = false
		case errors.Is(err, kvstore.ErrConflict):
			r.refused.Add(1)
		case errors.Is(err, kvstore.ErrOverlayFull):
			r.overlayFullErrs.Add(1)
		default:
			r.clientErr("Delete", err)
		}
		return
	}
	switch {
	case err == nil:
		if wrong {
			r.failf("Delete %s with a wrong Expected %d returned nil, version is %d", v.tag, *req.Expected, v.ver)
		}
		v.ack(kvLifecycleValueState{})
		v.ver, v.verKnown = 0, true
		r.otherWrites.Add(1)
	case errors.Is(err, kvstore.ErrConflict):
		if !wrong {
			r.failf("Delete %s returned ErrConflict, Expected %v, version known %v is %d", v.tag, req.Expected != nil, v.verKnown, v.ver)
		}
		r.refused.Add(1)
	case errors.Is(err, kvstore.ErrOverlayFull):
		r.overlayFullErrs.Add(1)
	default:
		r.clientErr("Delete", err)
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			v.maybe(kvLifecycleValueState{})
			v.verKnown = false
		}
	}
}

func (w *kvLifecycleWriter) extend(r *kvLifecycleRun, v *kvLifecycleValue) {
	exp := r.clk.NowMS() + time.Hour.Milliseconds() + w.rng.Int64N(1_000_000)
	extended := func(s kvLifecycleValueState) kvLifecycleValueState {
		if s.present && s.exp != 0 && exp > s.exp {
			s.exp = exp
		}
		return s
	}

	gen := r.installGen.Load()
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		return tbl.Extend(r.ctx, v.key, exp)
	})
	if r.duringInstall(gen) {
		switch {
		case err == nil:
			r.otherWrites.Add(1)
			for _, s := range slices.Clone(v.states) {
				v.maybe(extended(s))
			}
		case errors.Is(err, engine.ErrMutationOutcomeUnknown):
			r.clientErr("Extend", err)
			for _, s := range slices.Clone(v.states) {
				v.maybe(extended(s))
			}
		case errors.Is(err, kvstore.ErrNotFound):
			r.refused.Add(1)
		case errors.Is(err, kvstore.ErrOverlayFull):
			r.overlayFullErrs.Add(1)
		default:
			r.clientErr("Extend", err)
		}
		return
	}
	switch {
	case err == nil:
		r.otherWrites.Add(1)
		if v.open {
			return
		}
		// nil means the key exists, so the states without the key are gone.
		old := v.states
		v.states = nil
		for _, s := range old {
			if s = extended(s); s.present && !slices.Contains(v.states, s) {
				v.states = append(v.states, s)
			}
		}
		if len(v.states) == 0 {
			r.failf("Extend %s returned nil for a key whose last acknowledged write was a Delete", v.tag)
			v.open = true
		}
	case errors.Is(err, kvstore.ErrNotFound):
		if !v.open && !slices.Contains(v.states, kvLifecycleValueState{}) {
			r.failf("Extend %s returned ErrNotFound for a key whose last acknowledged write was a Set", v.tag)
		}
		v.ack(kvLifecycleValueState{})
		v.ver, v.verKnown = 0, true
		r.refused.Add(1)
	case errors.Is(err, kvstore.ErrOverlayFull):
		r.overlayFullErrs.Add(1)
	default:
		r.clientErr("Extend", err)
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			for _, s := range slices.Clone(v.states) {
				v.maybe(extended(s))
			}
		}
	}
}

// readValue checks that a key with one known state reads as that state.  the
// lifecycle steps must not change what the writer of a key reads from it.
func (w *kvLifecycleWriter) readValue(r *kvLifecycleRun, v *kvLifecycleValue) {
	gen := r.installGen.Load()
	var (
		meta kvstore.Meta
		val  []byte
	)
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		var gErr error
		meta, val, gErr = tbl.Get(r.ctx, v.key, w.buf[:0])
		return gErr
	})
	w.buf = val[:0]
	r.reads.Add(1)
	if r.duringInstall(gen) {
		return
	}
	if err != nil && !errors.Is(err, kvstore.ErrNotFound) {
		r.clientErr("Get", err)
		return
	}
	if v.open || len(v.states) != 1 {
		return
	}
	r.checkedReads.Add(1)
	if msg := kvLifecycleValueMismatch(v, meta, val, err); msg != "" {
		r.failf("Get %s during the run: %s", v.tag, msg)
	}
}

// kvLifecycleValueMismatch compares the result of a Get with the one state
// of v.  it returns an empty string when they agree.
func kvLifecycleValueMismatch(v *kvLifecycleValue, meta kvstore.Meta, val []byte, err error) string {
	want := v.states[0]
	switch {
	case errors.Is(err, kvstore.ErrNotFound):
		if want.present {
			return fmt.Sprintf("ErrNotFound, want value %.40q", want.val)
		}
	case err != nil:
		return err.Error()
	case !want.present:
		return fmt.Sprintf("value %.40q version %d, want ErrNotFound", val, meta.Version)
	case string(val) != want.val:
		return fmt.Sprintf("value %.40q, want %.40q", val, want.val)
	case meta.ExpiresAtMS != want.exp:
		return fmt.Sprintf("expiry %d, want %d", meta.ExpiresAtMS, want.exp)
	case v.verKnown && meta.Version != v.ver:
		return fmt.Sprintf("version %d, want %d", meta.Version, v.ver)
	}
	return ""
}

func (w *kvLifecycleWriter) push(r *kvLifecycleRun, l *kvLifecycleList) {
	l.seq++
	id := "i" + strconv.Itoa(w.rng.IntN(kvLifecycleItemIDs))
	var itemVal string
	if r.mixedPayloads {
		var padLen int
		switch w.rng.IntN(8) {
		case 0:
			// Large list item (32 KiB .. 96 KiB).
			padLen = (32 << 10) + w.rng.IntN(64<<10)
		case 1:
			// Medium list item (4 KiB .. 16 KiB).
			padLen = (4 << 10) + w.rng.IntN(12<<10)
		default:
			// Small list item (0 .. 512 B).
			padLen = w.rng.IntN(512)
		}
		seqStr := strconv.Itoa(l.seq)
		if padLen == 0 {
			itemVal = l.tag + id + "_" + seqStr
		} else {
			itemVal = l.tag + id + "_" + seqStr + "_" + r.largePad[:padLen] + "_e" + seqStr
		}
	} else {
		itemVal = l.tag + id + "_" + strconv.Itoa(l.seq) + "_" + strings.Repeat("y", w.rng.IntN(200))
	}
	it := kvLifecycleItem{
		id:  id,
		val: itemVal,
	}
	overwrite := w.rng.IntN(4) == 0

	gen := r.installGen.Load()
	var wrote bool
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		var pErr error
		wrote, pErr = tbl.Push(r.ctx, kvstore.PushReq{
			Key: l.key,
			Item: kvstore.Item{
				ID:    it.id,
				Value: []byte(it.val),
			},
			Overwrite: overwrite,
			MaxItems:  kvLifecycleMaxItems,
		})
		return pErr
	})
	if r.duringInstall(gen) {
		switch {
		case err == nil && wrote:
			// Push(wrote=true) always stages in the WAL, so it ran on the live table.
			if !l.narrow(func(s []kvLifecycleItem) ([]kvLifecycleItem, bool) {
				return kvLifecyclePush(s, it, overwrite)
			}) {
				r.failf("Push %s item %s overwrite %v during install returned (true, nil), which no state of the list allows", l.tag, id, overwrite)
				l.open = true
			}
			r.stagedWrites.Add(1)
		case err == nil:
			r.refused.Add(1)
		case errors.Is(err, engine.ErrMutationOutcomeUnknown):
			r.clientErr("Push", err)
			for _, s := range slices.Clone(l.states) {
				if next, ok := kvLifecyclePush(s, it, overwrite); ok {
					l.maybe(next)
				}
			}
		case errors.Is(err, kvstore.ErrFull):
			r.refused.Add(1)
		case errors.Is(err, kvstore.ErrOverlayFull):
			r.overlayFullErrs.Add(1)
		default:
			r.clientErr("Push", err)
		}
		return
	}
	left := true
	switch {
	case err == nil && wrote:
		left = l.narrow(func(s []kvLifecycleItem) ([]kvLifecycleItem, bool) {
			return kvLifecyclePush(s, it, overwrite)
		})
		r.stagedWrites.Add(1)
	case err == nil:
		// false means the item is in the list and nothing was written.
		left = !overwrite && l.narrow(func(s []kvLifecycleItem) ([]kvLifecycleItem, bool) {
			return s, kvLifecycleItemIndex(s, id) >= 0
		})
		r.refused.Add(1)
	case errors.Is(err, kvstore.ErrFull):
		left = l.narrow(func(s []kvLifecycleItem) ([]kvLifecycleItem, bool) {
			return s, kvLifecycleItemIndex(s, id) < 0 && len(s) >= kvLifecycleMaxItems
		})
		r.refused.Add(1)
	case errors.Is(err, kvstore.ErrOverlayFull):
		r.overlayFullErrs.Add(1)
	default:
		r.clientErr("Push", err)
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			for _, s := range slices.Clone(l.states) {
				if next, ok := kvLifecyclePush(s, it, overwrite); ok {
					l.maybe(next)
				}
			}
		}
	}
	if !left {
		r.failf("Push %s item %s overwrite %v returned (%v, %v), which no state of the list allows", l.tag, id, overwrite, wrote, err)
		l.open = true
	}
}

func (w *kvLifecycleWriter) remove(r *kvLifecycleRun, l *kvLifecycleList) {
	ids := make([]string, 1+w.rng.IntN(3))
	for i := range ids {
		ids[i] = "i" + strconv.Itoa(w.rng.IntN(kvLifecycleItemIDs))
	}

	gen := r.installGen.Load()
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		return tbl.Remove(r.ctx, kvstore.RemoveReq{
			Key: l.key,
			IDs: ids,
		})
	})
	if r.duringInstall(gen) {
		switch {
		case err == nil:
			r.otherWrites.Add(1)
			for _, s := range slices.Clone(l.states) {
				l.maybe(kvLifecycleRemove(s, ids))
			}
		case errors.Is(err, engine.ErrMutationOutcomeUnknown):
			r.clientErr("Remove", err)
			for _, s := range slices.Clone(l.states) {
				l.maybe(kvLifecycleRemove(s, ids))
			}
		case errors.Is(err, kvstore.ErrOverlayFull):
			r.overlayFullErrs.Add(1)
		default:
			r.clientErr("Remove", err)
		}
		return
	}
	switch {
	case err == nil:
		l.narrow(func(s []kvLifecycleItem) ([]kvLifecycleItem, bool) {
			return kvLifecycleRemove(s, ids), true
		})
		r.otherWrites.Add(1)
	case errors.Is(err, kvstore.ErrOverlayFull):
		r.overlayFullErrs.Add(1)
	default:
		r.clientErr("Remove", err)
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			for _, s := range slices.Clone(l.states) {
				l.maybe(kvLifecycleRemove(s, ids))
			}
		}
	}
}

func (w *kvLifecycleWriter) clear(r *kvLifecycleRun, l *kvLifecycleList) {
	gen := r.installGen.Load()
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		return tbl.Clear(r.ctx, l.key)
	})
	if r.duringInstall(gen) {
		switch {
		case err == nil:
			r.otherWrites.Add(1)
			l.maybe(nil)
		case errors.Is(err, engine.ErrMutationOutcomeUnknown):
			r.clientErr("Clear", err)
			l.maybe(nil)
		case errors.Is(err, kvstore.ErrOverlayFull):
			r.overlayFullErrs.Add(1)
		default:
			r.clientErr("Clear", err)
		}
		return
	}
	switch {
	case err == nil:
		l.ack(nil)
		r.otherWrites.Add(1)
	case errors.Is(err, kvstore.ErrOverlayFull):
		r.overlayFullErrs.Add(1)
	default:
		r.clientErr("Clear", err)
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			l.maybe(nil)
		}
	}
}

// readList is readValue for a list.
func (w *kvLifecycleWriter) readList(r *kvLifecycleRun, l *kvLifecycleList) {
	gen := r.installGen.Load()
	var (
		items []kvstore.Item
		st    kvstore.ListStat
	)
	err := r.sh.WithTable(func(tbl *kvengine.Table) error {
		var pErr error
		items, pErr = tbl.Peek(r.ctx, l.key, 0, kvstore.NoMaxSeq)
		if pErr != nil {
			return pErr
		}
		st, pErr = tbl.Stat(r.ctx, l.key)
		return pErr
	})
	r.reads.Add(1)
	if r.duringInstall(gen) {
		return
	}
	if err != nil {
		r.clientErr("Peek and Stat", err)
		return
	}
	if l.open || len(l.states) != 1 {
		return
	}
	r.checkedReads.Add(1)
	if msg := kvLifecycleListMismatch(l.states, false, items, st); msg != "" {
		r.failf("Peek %s during the run: %s", l.tag, msg)
	}
}

// kvLifecycleListMismatch compares the result of Peek and Stat with the
// states a list can have.  it returns an empty string when Peek is one of
// the states and Stat describes the items of Peek.  with anyState it checks
// Stat only.
func kvLifecycleListMismatch(states [][]kvLifecycleItem, anyState bool, items []kvstore.Item, st kvstore.ListStat) string {
	got := make([]kvLifecycleItem, len(items))
	var size, lastSeq uint64
	for i, it := range items {
		got[i] = kvLifecycleItem{
			id:  it.ID,
			val: string(it.Value),
		}
		size += uint64(len(it.Value))
		if it.Seq <= lastSeq {
			return fmt.Sprintf("item %d has seq %d after seq %d", i, it.Seq, lastSeq)
		}
		lastSeq = it.Seq
	}
	if int(st.Count) != len(items) || st.Bytes != size {
		return fmt.Sprintf("Stat count %d bytes %d, Peek has %d items of %d bytes", st.Count, st.Bytes, len(items), size)
	}
	if st.LastSeq < lastSeq {
		return fmt.Sprintf("Stat last seq %d is below item seq %d", st.LastSeq, lastSeq)
	}
	if anyState {
		return ""
	}
	for _, s := range states {
		if slices.Equal(s, got) {
			return ""
		}
	}
	return fmt.Sprintf("items %.200q, want one of %.400q", fmt.Sprint(got), fmt.Sprint(states))
}

// -----------------------------------------------------------------------------
// readers
// -----------------------------------------------------------------------------

// reader reads the keys of every writer.  it does not know what a key
// contains, so it checks that each value was written to the key it came from.
func (r *kvLifecycleRun) reader(rng *sim.Rand) {
	var buf []byte
	for !r.stop.Load() {
		w := rng.IntN(len(r.valueKeys))
		gen := r.installGen.Load()
		switch rng.IntN(3) {
		case 0:
			k := r.valueKeys[w][rng.IntN(len(r.valueKeys[w]))]
			var (
				meta kvstore.Meta
				val  []byte
			)
			err := r.sh.WithTable(func(tbl *kvengine.Table) error {
				var gErr error
				meta, val, gErr = tbl.Get(r.ctx, k.key, buf[:0])
				return gErr
			})
			buf = val[:0]
			switch {
			case r.duringInstall(gen), errors.Is(err, kvstore.ErrNotFound):
			case err != nil:
				r.clientErr("reader Get", err)
			case !bytes.HasPrefix(val, []byte(k.tag)) || int(meta.ValueLen) != len(val) || meta.Version == 0:
				r.failf("reader Get %s: value %.40q, meta %+v", k.tag, val, meta)
			}
		case 1:
			k := r.listKeys[w][rng.IntN(len(r.listKeys[w]))]
			limit := rng.IntN(3)
			var items []kvstore.Item
			err := r.sh.WithTable(func(tbl *kvengine.Table) error {
				var pErr error
				items, pErr = tbl.Peek(r.ctx, k.key, limit, kvstore.NoMaxSeq)
				return pErr
			})
			switch {
			case r.duringInstall(gen):
			case err != nil:
				r.clientErr("reader Peek", err)
			case len(items) > kvLifecycleMaxItems || (limit > 0 && len(items) > limit):
				r.failf("reader Peek %s limit %d: %d items", k.tag, limit, len(items))
			default:
				var lastSeq uint64
				for _, it := range items {
					if !bytes.HasPrefix(it.Value, []byte(k.tag+it.ID+"_")) || it.Seq <= lastSeq {
						r.failf("reader Peek %s: item %s seq %d after seq %d, value %.40q", k.tag, it.ID, it.Seq, lastSeq, it.Value)
					}
					lastSeq = it.Seq
				}
			}
		default:
			k := r.listKeys[w][rng.IntN(len(r.listKeys[w]))]
			var st kvstore.ListStat
			err := r.sh.WithTable(func(tbl *kvengine.Table) error {
				var sErr error
				st, sErr = tbl.Stat(r.ctx, k.key)
				return sErr
			})
			switch {
			case r.duringInstall(gen):
			case err != nil:
				r.clientErr("reader Stat", err)
			case st.Count > kvLifecycleMaxItems:
				r.failf("reader Stat %s: count %d", k.tag, st.Count)
			}
		}
		r.reads.Add(1)
	}
}

// sweeper writes expired keys in a dedicated namespace and runs Table.Sweep
// concurrently with client traffic and lifecycle steps to exercise the full
// Sweep lock-ranking and engine-lifetime path.
func (r *kvLifecycleRun) sweeper(rng *sim.Rand) {
	var cursor []byte
	for !r.stop.Load() {
		gen := r.installGen.Load()
		expiredAt := r.clk.NowMS() - 1
		if rng.IntN(2) == 0 {
			k := r.sweepKeys[rng.IntN(len(r.sweepKeys))]
			var err error
			if k.Kind == kvstore.KindList {
				err = r.sh.WithTable(func(tbl *kvengine.Table) error {
					_, pErr := tbl.Push(r.ctx, kvstore.PushReq{
						Key:         k,
						Item:        kvstore.Item{ID: "exp", Value: []byte("sweep-item")},
						ExpiresAtMS: expiredAt,
						Overwrite:   true,
					})
					return pErr
				})
			} else {
				err = r.sh.WithTable(func(tbl *kvengine.Table) error {
					_, sErr := tbl.Set(r.ctx, kvstore.SetReq{
						Key:         k,
						Value:       []byte("sweep-val"),
						ExpiresAtMS: expiredAt,
					})
					return sErr
				})
			}
			if !r.duringInstall(gen) && err != nil && !errors.Is(err, kvstore.ErrOverlayFull) {
				r.clientErr("sweeper seed", err)
			}
		}

		var (
			next    []byte
			deleted int
		)
		err := r.sh.WithTable(func(tbl *kvengine.Table) error {
			var sErr error
			next, deleted, sErr = tbl.Sweep(r.ctx, cursor, 8)
			return sErr
		})
		r.sweepOps.Add(1)
		if !r.duringInstall(gen) {
			switch {
			case err == nil:
				cursor = next
				r.sweepDeleted.Add(int64(deleted))
			case errors.Is(err, kvstore.ErrOverlayFull):
				r.overlayFullErrs.Add(1)
			default:
				r.clientErr("Sweep", err)
			}
		} else {
			cursor = nil
		}
		time.Sleep(500 * time.Microsecond)
	}
}

// -----------------------------------------------------------------------------
// result
// -----------------------------------------------------------------------------

// settle commits and applies every record in the WAL, so the engine has the
// result of every write that reached the WAL.
func (r *kvLifecycleRun) settle(t *testing.T) {
	t.Helper()
	r.sh.Unfence(r.term)
	require.NoError(t, r.sh.FlushWAL())
	durable := r.sh.DurableLSN()
	r.sh.SetCommittedLSN(durable)
	require.NoError(t, r.coord.WAL().PersistCommittedAll())
	require.NoError(t, r.sh.ApplyPersisted(durable))
	require.NoError(t, r.sh.PersistAndApplyCommitted())

	require.Equal(t, durable, r.sh.CommittedLSN())
	require.Equal(t, durable, r.sh.EngineAppliedLSN())
	require.Equal(t, durable, r.coord.WAL().PersistedCommittedLSN(kvTestShard))
	require.Zero(t, r.sh.Table().OverlayBytes())
	require.False(t, r.sh.HasPendingApply())
	require.NoError(t, r.sh.LastApplyError())
	require.False(t, r.sh.NeedsCatchup())
}

// verify compares the Table and the engine with what each writer knows
// about its keys.  it returns the number of keys with one known state and
// the number of keys with more, which are the keys whose last writes
// returned an error.
func (r *kvLifecycleRun) verify(t *testing.T, writers []*kvLifecycleWriter) (checked, open int) {
	t.Helper()
	tbl := r.sh.Table()
	part := r.sh.partition(defaultKVPartitionIDForGroup(kvTestShard))
	require.NotNil(t, part)
	eng := part.rawEng

	for _, w := range writers {
		for i := range w.values {
			v := &w.values[i]
			meta, val, err := tbl.Get(r.ctx, v.key, nil)
			if err != nil {
				require.ErrorIs(t, err, kvstore.ErrNotFound, "Get %s", v.tag)
			}
			got := kvLifecycleValueState{
				present: err == nil,
				val:     string(val),
				exp:     meta.ExpiresAtMS,
			}

			engMeta, pin, ok, engErr := eng.Get(v.key)
			require.NoError(t, engErr, "engine Get %s", v.tag)
			require.Equal(t, got.present, ok, "%s: engine and Table do not agree that the key exists", v.tag)
			if ok {
				require.Equal(t, got.val, string(pin.Bytes), "%s: engine value", v.tag)
				require.Equal(t, meta.Version, engMeta.Version, "%s: engine version", v.tag)
				require.Equal(t, meta.ExpiresAtMS, engMeta.ExpiresAtMS, "%s: engine expiry", v.tag)
			}
			pin.Release()

			switch {
			case v.open:
				open++
			case len(v.states) == 1:
				checked++
				require.Empty(t, kvLifecycleValueMismatch(v, meta, val, err), "Get %s after the run", v.tag)
			default:
				open++
				require.Contains(t, v.states, got, "%s: the key has a state that no write asked for", v.tag)
			}
		}

		for i := range w.lists {
			l := &w.lists[i]
			items, err := tbl.Peek(r.ctx, l.key, 0, kvstore.NoMaxSeq)
			require.NoError(t, err, "Peek %s", l.tag)
			st, err := tbl.Stat(r.ctx, l.key)
			require.NoError(t, err, "Stat %s", l.tag)

			var engItems []kvstore.Item
			require.NoError(t, eng.ScanListItems(l.key, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
				engItems = append(engItems, kvstore.Item{
					ID:    id,
					Seq:   seq,
					Value: bytes.Clone(val),
				})
				return true
			}), "engine ScanListItems %s", l.tag)
			require.Equal(t, items, engItems, "%s: engine items", l.tag)
			engMeta, ok, engErr := eng.GetMeta(l.key)
			require.NoError(t, engErr, "engine GetMeta %s", l.tag)
			require.Equal(t, len(items) > 0, ok, "%s: engine has a list meta only for a list with items", l.tag)
			require.Equal(t, len(items), int(engMeta.Count), "%s: engine count", l.tag)

			if !l.open && len(l.states) == 1 {
				checked++
			} else {
				open++
			}
			require.Empty(t, kvLifecycleListMismatch(l.states, l.open, items, st), "Peek %s after the run", l.tag)
		}
	}
	return checked, open
}

// TestKVShardLifecyclePebbleCompoundBoundary exercises real Pebble backed by a
// crashable MemFS under a tight overlay budget with mixed small (1 B - 1 KiB)
// and large (64 KiB - 320 KiB, plus >512 KiB oversized) values across
// concurrent RecKVOp traffic, Truncate, SnapshotInstall, and multiple
// power-loss CrashClone reopens followed by full oracle verification.
func TestKVShardLifecyclePebbleCompoundBoundary(t *testing.T) {
	seed := kvLifecycleDefaultSeed + 77
	if v := os.Getenv(kvLifecycleSeedEnv); v != "" {
		parsed, err := strconv.ParseUint(v, 10, 64)
		require.NoError(t, err)
		seed = parsed
	}
	phaseLoad := kvLifecycleCompoundPhaseLoad
	if v := os.Getenv(kvLifecycleDurationEnv); v != "" {
		parsed, err := time.ParseDuration(v)
		require.NoError(t, err)
		phaseLoad = parsed / 2
		if phaseLoad < 100*time.Millisecond {
			phaseLoad = 100 * time.Millisecond
		}
	}

	rng := sim.NewRand(seed).Derive("pebble-compound-boundary")
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(rng.Derive("wal-fs"))
	pebFS := vfs.NewCrashableMem()

	mode := kvLifecycleModes[0] // commit_tracking_deferred_apply
	r := &kvLifecycleRun{
		kind:          kvBackendPebble,
		mode:          mode,
		overlayBytes:  kvLifecycleCompoundOverlayBytes,
		mixedPayloads: true,
		largePad:      strings.Repeat("x", 640<<10),
		ctx:           context.Background(),
		clk:           clk,
		nodeWake:      make(chan struct{}, 1),
	}

	openShard := func() {
		t.Helper()
		r.sh, r.pool, r.memPool, r.coord = openKVLifecycleGroup(t, kvBackendPebble, clk, walFS, pebFS, nil, func(c *KVGroupConfig) {
			c.CommitTracking = mode.commitTracking
			c.DeferEngineApply = mode.deferApply
			c.OverlayBytes = r.overlayBytes
			c.OverlayPressureBytes = r.overlayBytes / 4
			c.OnOverlayPressure = func() {
				select {
				case r.nodeWake <- struct{}{}:
				default:
				}
			}
		})
		require.Equal(t, KVGroupPebbleSnapshotEngineTag, r.sh.SnapshotEngineTag())
	}

	openShard()
	defer r.close(t)

	_, err := r.sh.AppendTermBarrier(1)
	require.NoError(t, err)
	r.term = 1

	const compoundWriters = 4
	const compoundReaders = 2
	writers := make([]*kvLifecycleWriter, compoundWriters)
	for w := range writers {
		writers[w] = newKVLifecycleWriter(t, r, w, rng.Derive("writer-"+strconv.Itoa(w)))
	}
	for i := range 4 {
		r.sweepKeys = append(r.sweepKeys, kvTestKey(t, kvstore.KindValue, "sweep", fmt.Sprintf("sv-%d", i)))
	}
	for i := range 2 {
		r.sweepKeys = append(r.sweepKeys, kvTestKey(t, kvstore.KindList, "sweep", fmt.Sprintf("sl-%d", i)))
	}
	probeKey := kvTestKey(t, kvstore.KindValue, "compound_probe", "unflushed")

	steps := r.stepTable()
	r.stepCounts = make([]atomic.Int64, len(steps))

	runPhase := func(phaseName string) {
		t.Helper()
		r.stopLifecycle.Store(false)
		r.stop.Store(false)
		r.bgStop.Store(false)

		var clients, lifecycle, background sync.WaitGroup
		background.Go(r.committer)
		nodeRNG := rng.Derive(phaseName + "-node-loop")
		background.Go(func() {
			r.nodeLoop(nodeRNG)
		})
		for _, w := range writers {
			clients.Go(func() {
				w.run(r)
			})
		}
		for i := range compoundReaders {
			readerRNG := rng.Derive(phaseName + "-reader-" + strconv.Itoa(i))
			clients.Go(func() {
				r.reader(readerRNG)
			})
		}
		sweepRNG := rng.Derive(phaseName + "-sweeper")
		clients.Go(func() {
			r.sweeper(sweepRNG)
		})
		lifecycleRNG := rng.Derive(phaseName + "-lifecycle")
		lifecycle.Go(func() {
			r.lifecycle(steps, lifecycleRNG)
		})

		r.watch(t, phaseLoad, &lifecycle, &clients)
		r.bgStop.Store(true)
		r.join(t, phaseName+" committer and node loop", &background)

		if failures := r.takeFailures(); len(failures) > 0 {
			t.Fatalf("%s: %d failures, first ones:\n%s", phaseName, len(failures), strings.Join(failures, "\n"))
		}
	}

	writeUnflushedLargeProbe := func(tag string) []byte {
		t.Helper()
		r.sh.Unfence(r.term)
		payload := []byte(tag + "_" + r.largePad[:128<<10] + "_" + tag)
		prevDurable := r.sh.DurableLSN()
		done := make(chan error, 1)
		go func() {
			_, sErr := r.sh.Table().Set(r.ctx, kvstore.SetReq{
				Key:   probeKey,
				Value: payload,
				TTL:   time.Hour,
			})
			done <- sErr
		}()
		require.Eventually(t, func() bool {
			return r.sh.DurableLSN() > prevDurable
		}, 2*time.Second, time.Millisecond)
		r.sh.SetCommittedLSN(r.sh.DurableLSN())
		require.NoError(t, <-done)
		require.NoError(t, r.coord.WAL().PersistCommittedAll())
		require.NoError(t, r.sh.ApplyPersisted(r.sh.CommittedLSN()))
		return payload
	}

	crashAndReopen := func(cfg vfs.CrashCloneCfg, wantProbe []byte) {
		t.Helper()
		// Crash-clone Pebble BEFORE closing so unflushed memtable state is
		// genuinely discarded on the power-loss filesystem image.
		pebFS = pebFS.CrashClone(cfg)
		require.NoError(t, r.sh.Close())
		require.NoError(t, r.pool.Close())
		require.NoError(t, r.coord.Close())
		walFS.Crash(sim.PowerLossDropAll)

		openShard()
		require.False(t, r.sh.NeedsCatchup(), "crash recovery must not falsely latch NeedsCatchup")
		r.settle(t)

		_, gotProbe, gErr := r.sh.Table().Get(r.ctx, probeKey, nil)
		require.NoError(t, gErr, "unflushed probe key must recover from WAL replay after Pebble CrashClone")
		require.Equal(t, wantProbe, gotProbe)
		r.verify(t, writers)
	}

	// concurrent mixed-size load + Truncate + SnapshotInstall -> full power-loss crash.
	runPhase("before_crash")
	require.Positive(t, r.stagedWrites.Load())
	require.Positive(t, r.largeValueWrites.Load(), "expected large (>=64 KiB) values to commit")
	require.Positive(t, r.overlayFullErrs.Load(), "expected tight overlay budget to exercise ErrOverlayFull")
	probe1 := writeUnflushedLargeProbe("crash1")
	crashAndReopen(vfs.CrashCloneCfg{UnsyncedDataPercent: 0}, probe1)

	// continue concurrent load on the crash-recovered shard -> partial power-loss crash.
	r.term++
	_, err = r.sh.AppendTermBarrier(r.term)
	require.NoError(t, err)
	writesBeforeCrash := r.stagedWrites.Load()
	runPhase("after_reopen")
	require.Greater(t, r.stagedWrites.Load(), writesBeforeCrash, "expected reopened shard to commit additional writes")
	for i := range steps {
		if !steps[i].skip(r) {
			require.Positive(t, r.stepCounts[i].Load(), "lifecycle step %s did not run across phases", steps[i].name)
		}
	}

	probe2 := writeUnflushedLargeProbe("crash2")
	crashAndReopen(vfs.CrashCloneCfg{
		UnsyncedDataPercent: 50,
		RNG:                 rand.New(rand.NewPCG(seed, 5050)),
	}, probe2)

	// Final clean flush + close + reopen verifies all data survives in Pebble
	// SSTs/blobs with zero WAL replay required.
	require.NoError(t, r.sh.ReclaimWAL())
	require.NoError(t, r.sh.Close())
	require.NoError(t, r.pool.Close())
	require.NoError(t, r.coord.Close())
	openShard()
	r.sh.Unfence(r.term)
	require.False(t, r.sh.NeedsCatchup())
	require.Zero(t, r.sh.Table().OverlayBytes())
	_, gotProbe, err := r.sh.Table().Get(r.ctx, probeKey, nil)
	require.NoError(t, err)
	require.Equal(t, probe2, gotProbe)
	checked, open := r.verify(t, writers)
	t.Logf("pebble compound boundary passed: staged=%d large=%d overlayFull=%d truncated=%d checked=%d open=%d",
		r.stagedWrites.Load(), r.largeValueWrites.Load(), r.overlayFullErrs.Load(), r.truncated.Load(), checked, open)
}
