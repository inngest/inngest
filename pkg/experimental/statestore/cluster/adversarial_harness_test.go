package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// Stage 1.10: Scoped Adversarial Harness
//
// Two reusable harnesses designed to stay small, fast, and deterministic for
// Stage 1 verification and Stages 2-5 runtime extraction commits:
//
//  1. sim.SetPointHook adversarial driver (`runAdversarialPointInterleaving`):
//     deterministically pauses a goroutine
//     at a target `sim.BuggifyYield` point, executes a concurrent operation
//     (fence, truncate, demote, read, reclaim, snapshot wipe, close) and
//     optional error-class fault injection while suspended, releases the
//     paused goroutine, and asserts safety invariants + LSNOrder + no deadlock
//     within a bounded timeout.
//  2. Two-replica replay comparison harness (`runTwoReplicaReplayComparison`):
//     drives identical committed WAL record streams into two replicas of the
//     same engine — Replica A applies each record in one attempt, while
//     Replica B experiences injected retries, transient faults, partial-apply,
//     or budget pauses — and asserts identical logical state, identical
//     outcomes, and valid watermark order (`LSNOrder`).
// ============================================================================

// adversarialErrorClass enumerates the three error classes defined in
// pkg/experimental/statestore/shard/doc.go plus a no-fault baseline.
type adversarialErrorClass int

const (
	advErrNone adversarialErrorClass = iota
	advErrTransient
	advErrCallerValidation
	advErrFatalStorage
)

func (c adversarialErrorClass) String() string {
	switch c {
	case advErrNone:
		return "none"
	case advErrTransient:
		return "transient"
	case advErrCallerValidation:
		return "caller_validation"
	case advErrFatalStorage:
		return "fatal_storage"
	default:
		return fmt.Sprintf("unknown(%d)", int(c))
	}
}

var (
	errAdversarialTransientKV           = fmt.Errorf("adversarial: injected transient kv apply fault: %w", kvstore.ErrOverlayFull)
	errAdversarialFatalKV               = fmt.Errorf("adversarial: injected fatal kv storage fault: %w", syscall.EIO)
	errAdversarialTransientQueueColdIdx = fmt.Errorf("adversarial: injected transient queue cold index fault: %w", queueengine.ErrColdIndexDraining)
)

// adversarialWatermarks holds a point-in-time snapshot of a shard's LSN
// watermarks matching pkg/experimental/statestore/shard/doc.go:
//
//	K <= P <= C <= D <= S
//	K <= A <= C
//	A <= P  (when RequireApplyLEPersist is true, e.g. KV)
type adversarialWatermarks struct {
	S                     uint64 // Staged
	D                     uint64 // Durable
	C                     uint64 // Committed
	A                     uint64 // Applied
	P                     uint64 // Persisted commit
	K                     uint64 // Checkpoint / durable engine apply
	RequireApplyLEPersist bool
}

func assertAdversarialLSNOrder(t testing.TB, label string, w adversarialWatermarks) {
	t.Helper()
	require.LessOrEqual(t, w.K, w.P, "%s LSNOrder violated: K(%d) > P(%d) (%+v)", label, w.K, w.P, w)
	require.LessOrEqual(t, w.P, w.C, "%s LSNOrder violated: P(%d) > C(%d) (%+v)", label, w.P, w.C, w)
	require.LessOrEqual(t, w.C, w.D, "%s LSNOrder violated: C(%d) > D(%d) (%+v)", label, w.C, w.D, w)
	require.LessOrEqual(t, w.D, w.S, "%s LSNOrder violated: D(%d) > S(%d) (%+v)", label, w.D, w.S, w)
	require.LessOrEqual(t, w.K, w.A, "%s LSNOrder violated: K(%d) > A(%d) (%+v)", label, w.K, w.A, w)
	require.LessOrEqual(t, w.A, w.C, "%s LSNOrder violated: A(%d) > C(%d) (%+v)", label, w.A, w.C, w)
	if w.RequireApplyLEPersist {
		require.LessOrEqual(t, w.A, w.P, "%s LSNOrder violated: KV A(%d) > P(%d) (%+v)", label, w.A, w.P, w)
	}
}

func kvShardWatermarks(sh *KVShard, w *wal.WAL, shardID uint32) adversarialWatermarks {
	_, durable, staged, _ := sh.WALState()
	var persisted uint64
	if w != nil {
		persisted = w.PersistedCommittedLSN(shardID)
	}
	return adversarialWatermarks{
		S:                     staged,
		D:                     durable,
		C:                     sh.CommittedLSN(),
		A:                     sh.AppliedLSN(),
		P:                     persisted,
		K:                     sh.EngineAppliedLSN(),
		RequireApplyLEPersist: true,
	}
}

func queueShardWatermarks(sh *QueueShard, w *wal.WAL, shardID uint32) adversarialWatermarks {
	_, durable, staged, _ := sh.WALState()
	persisted := sh.PersistedCommitLSN()
	if w != nil {
		if wp := w.PersistedCommittedLSN(shardID); wp > persisted {
			persisted = wp
		}
	}
	return adversarialWatermarks{
		S:                     staged,
		D:                     durable,
		C:                     sh.CommittedLSN(),
		A:                     sh.AppliedLSN(),
		P:                     persisted,
		K:                     sh.LastCheckpointLSN(),
		RequireApplyLEPersist: false,
	}
}

// ============================================================================
// Harness 1: sim.SetPointHook Adversarial Interleaving Driver
// ============================================================================

// adversarialPointHookMu serializes callers of runAdversarialPointInterleaving
// because sim.SetPointHook and sim.EnableBuggify are process-global.
var adversarialPointHookMu sync.Mutex

// adversarialInterleavingSpec configures one deterministic interleaving test.
type adversarialInterleavingSpec struct {
	Name          string
	Seed          uint64
	TargetPoint   string
	HitOccurrence int // 1-based hit number to suspend on (default 1)
	Timeout       time.Duration
	FaultClass    adversarialErrorClass

	// AllowConcurrentWaitForPrimary permits ConcurrentOp to block on PrimaryOp
	// (e.g. Close() draining an in-flight op). When false (default), ConcurrentOp
	// must complete while PrimaryOp remains suspended at TargetPoint, catching
	// lock inversions and head-of-line blocking bugs.
	AllowConcurrentWaitForPrimary bool

	// PrimaryOp runs on goroutine 1 and is expected to reach TargetPoint.
	PrimaryOp func(ctx context.Context) error

	// ConcurrentOp runs on goroutine 2 while PrimaryOp is suspended at TargetPoint.
	ConcurrentOp func(ctx context.Context, fault adversarialErrorClass) error

	// InjectFault (optional) is invoked while PrimaryOp is suspended, after
	// ConcurrentOp finishes (or starts when AllowConcurrentWaitForPrimary is true),
	// right before PrimaryOp is released.
	InjectFault func(fault adversarialErrorClass)

	// CheckInvariants (optional) validates post-interleaving invariants.
	CheckInvariants func(t testing.TB, res adversarialInterleavingResult)
}

type adversarialInterleavingResult struct {
	Seed                     uint64
	TargetPoint              string
	HitCount                 int
	ObservedPoints           []string
	FaultClass               adversarialErrorClass
	PrimaryErr               error
	ConcurrentErr            error
	ConcurrentRanWhilePaused bool
}

func runAdversarialPointInterleaving(t testing.TB, spec adversarialInterleavingSpec) adversarialInterleavingResult {
	t.Helper()
	require.NotEmpty(t, spec.TargetPoint, "TargetPoint must be set")
	require.NotNil(t, spec.PrimaryOp, "PrimaryOp must be set")
	require.NotNil(t, spec.ConcurrentOp, "ConcurrentOp must be set")

	if spec.HitOccurrence <= 0 {
		spec.HitOccurrence = 1
	}
	if spec.Timeout <= 0 {
		spec.Timeout = 5 * time.Second
	}

	adversarialPointHookMu.Lock()
	defer adversarialPointHookMu.Unlock()

	if spec.Seed != 0 {
		disable := sim.EnableBuggify(spec.Seed)
		defer disable()
	}

	pausedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseCh) })
	}

	var (
		obsMu    sync.Mutex
		observed []string
		hitCount atomic.Int32
	)

	sim.SetPointHook(func(point string) {
		obsMu.Lock()
		observed = append(observed, point)
		obsMu.Unlock()
		if point != spec.TargetPoint {
			return
		}
		if int(hitCount.Add(1)) == spec.HitOccurrence {
			close(pausedCh)
			<-releaseCh
		}
	})
	defer sim.SetPointHook(nil)

	ctx, cancel := context.WithTimeout(context.Background(), spec.Timeout)
	defer cancel()

	primaryDone := make(chan error, 1)
	go func() {
		primaryDone <- spec.PrimaryOp(ctx)
	}()

	// Always release the paused goroutine and drain primaryDone before returning
	// so t.Cleanup never races with a still-running primary goroutine.
	primaryFinished := false
	var primaryErr error
	defer func() {
		release()
		if !primaryFinished {
			select {
			case <-primaryDone:
			case <-time.After(spec.Timeout):
				t.Errorf("adversarial driver (%s): timed out draining primary goroutine on cleanup", spec.Name)
			}
		}
	}()

	// Wait until PrimaryOp reaches TargetPoint.
	select {
	case <-pausedCh:
	case primaryErr = <-primaryDone:
		primaryFinished = true
		obsMu.Lock()
		pts := slices.Clone(observed)
		obsMu.Unlock()
		t.Fatalf("adversarial driver (%s): PrimaryOp returned (err=%v) before hitting %q (hit=%d/%d, observed=%v)",
			spec.Name, primaryErr, spec.TargetPoint, hitCount.Load(), spec.HitOccurrence, pts)
	case <-time.After(spec.Timeout):
		obsMu.Lock()
		pts := slices.Clone(observed)
		obsMu.Unlock()
		t.Fatalf("adversarial driver (%s): timed out after %v waiting for %q (observed=%v)",
			spec.Name, spec.Timeout, spec.TargetPoint, pts)
	}

	// Execute ConcurrentOp while PrimaryOp is suspended at TargetPoint.
	concDone := make(chan error, 1)
	go func() {
		concDone <- spec.ConcurrentOp(ctx, spec.FaultClass)
	}()

	var (
		concErr            error
		concFinished       bool
		ranWhilePaused     bool
		faultInjectedEarly bool
	)

	if spec.AllowConcurrentWaitForPrimary {
		// Give ConcurrentOp a brief window to either complete immediately or
		// block waiting on PrimaryOp before releasing PrimaryOp.
		select {
		case concErr = <-concDone:
			concFinished = true
			ranWhilePaused = true
		case <-time.After(15 * time.Millisecond):
		}
		if spec.InjectFault != nil {
			spec.InjectFault(spec.FaultClass)
			faultInjectedEarly = true
		}
		release()
	} else {
		select {
		case concErr = <-concDone:
			concFinished = true
			ranWhilePaused = true
		case <-time.After(spec.Timeout):
			release()
			t.Fatalf("adversarial driver (%s): DEADLOCK — ConcurrentOp blocked for %v while PrimaryOp paused at %q",
				spec.Name, spec.Timeout, spec.TargetPoint)
		}
	}

	if !faultInjectedEarly && spec.InjectFault != nil {
		spec.InjectFault(spec.FaultClass)
	}
	release()

	// Wait for PrimaryOp to finish within bounded timeout.
	select {
	case primaryErr = <-primaryDone:
		primaryFinished = true
	case <-time.After(spec.Timeout):
		t.Fatalf("adversarial driver (%s): DEADLOCK — PrimaryOp did not exit within %v after release from %q",
			spec.Name, spec.Timeout, spec.TargetPoint)
	}

	if !concFinished {
		select {
		case concErr = <-concDone:
		case <-time.After(spec.Timeout):
			t.Fatalf("adversarial driver (%s): DEADLOCK — ConcurrentOp did not exit within %v after PrimaryOp release from %q",
				spec.Name, spec.Timeout, spec.TargetPoint)
		}
	}

	obsMu.Lock()
	pts := slices.Clone(observed)
	obsMu.Unlock()

	res := adversarialInterleavingResult{
		Seed:                     spec.Seed,
		TargetPoint:              spec.TargetPoint,
		HitCount:                 int(hitCount.Load()),
		ObservedPoints:           pts,
		FaultClass:               spec.FaultClass,
		PrimaryErr:               primaryErr,
		ConcurrentErr:            concErr,
		ConcurrentRanWhilePaused: ranWhilePaused,
	}
	if spec.CheckInvariants != nil {
		spec.CheckInvariants(t, res)
	}
	return res
}

// ============================================================================
// Harness 2: Two-Replica Replay Comparison Harness
// ============================================================================

type replayFaultMode int

const (
	replayFaultNone replayFaultMode = iota
	replayFaultTransientApply
	replayFaultBudgetPause
	replayFaultPartialApply
)

func (m replayFaultMode) String() string {
	switch m {
	case replayFaultNone:
		return "none"
	case replayFaultTransientApply:
		return "transient_apply"
	case replayFaultBudgetPause:
		return "budget_pause"
	case replayFaultPartialApply:
		return "partial_apply"
	default:
		return fmt.Sprintf("unknown(%d)", int(m))
	}
}

// replayAckOutcome is the part of a follower ack that the leader acts on.
// two replicas fed the same records must send the same values for the same
// durable LSN.  apply latency and AppliedLSN differ by design and are left out.
type replayAckOutcome struct {
	OK           bool
	NeedCatchup  bool
	NeedTruncate bool
	Term         uint64
	LastTerm     uint64
	DurableLSN   uint64
	PrefixHash   uint64
}

func replayAckOutcomeOf(ack ReplAckMsg) replayAckOutcome {
	return replayAckOutcome{
		OK:           ack.OK,
		NeedCatchup:  ack.NeedCatchup,
		NeedTruncate: ack.NeedTruncate,
		Term:         ack.Term,
		LastTerm:     ack.LastTerm,
		DurableLSN:   ack.DurableLSN,
		PrefixHash:   ack.PrefixHash,
	}
}

// feedFollowerBatch sends recs to fol as one replication batch and returns
// the ack values.  a refused batch returns the ack and its error message.
func feedFollowerBatch(
	fol *Follower,
	shardID uint32,
	recs []wal.Record,
	stream []wal.Record,
	leaderCommitted uint64,
	walState func() (uint64, uint64),
) (replayAckOutcome, error) {
	var prevLSN, prevHash uint64
	if len(recs) > 0 {
		prevLSN = recs[0].LSN - 1
		if prevLSN > 0 {
			prevHash = stream[prevLSN-1].PrefixHash
		}
	} else {
		prevLSN, prevHash = walState()
	}
	ack := fol.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               1,
		PrevLSN:            prevLSN,
		PrevPrefixHash:     prevHash,
		LeaderCommittedLSN: leaderCommitted,
		Records:            recs,
	})
	out := replayAckOutcomeOf(ack)
	if !ack.OK {
		return out, errors.New(ack.ErrMsg)
	}
	return out, nil
}

// twoReplicaReplayReplica abstracts a single engine replica for deterministic
// WAL stream replay comparison.
type twoReplicaReplayReplica struct {
	Name string

	// FeedBatch replicates recs, advances commit up to leaderCommittedLSN and
	// returns the follower ack values.
	FeedBatch func(ctx context.Context, recs []wal.Record, leaderCommittedLSN uint64) (replayAckOutcome, error)

	// DrainApply drives apply/flush headroom up to targetLSN. May return a
	// transient error on Replica B so the harness retries while checking LSNOrder.
	DrainApply func(ctx context.Context, targetLSN uint64) error

	// Watermarks returns the replica's current LSN watermarks for LSNOrder checks.
	Watermarks func() adversarialWatermarks

	// HealthErr returns the shard's latched health error, if any.
	HealthErr func() error

	// InjectedFaults (optional) reports how many faults/pauses were actually
	// triggered inside the replica so tests cannot pass vacuously.
	InjectedFaults func() int64

	// Snapshot captures the canonical logical state and observable outcomes for
	// strict equality comparison between Replica A and Replica B.
	Snapshot func(ctx context.Context) (any, error)
}

type twoReplicaReplaySpec struct {
	Name                string
	Records             []wal.Record
	FaultMode           replayFaultMode
	Seed                uint64
	MaxRetriesPerRecord int
	// RequireFaultObserved defaults to true when FaultMode != replayFaultNone
	// and asserts that Replica B experienced at least one injected retry,
	// budget pause, or transient fault.
	RequireFaultObserved *bool

	NewCleanReplica func(t *testing.T) twoReplicaReplayReplica
	NewFaultReplica func(t *testing.T, rng *sim.Rand, mode replayFaultMode) twoReplicaReplayReplica
	AssertEqual     func(t testing.TB, cleanState, faultState any)
}

type twoReplicaReplayResult struct {
	RecordsApplied    int
	CleanRetries      int
	FaultFeedRetries  int
	FaultDrainRetries int
	InjectedFaults    int64
	ComparedLSNs      int
	ComparedAcks      int
	FinalCleanState   any
	FinalFaultState   any
}

func runTwoReplicaReplayComparison(t *testing.T, spec twoReplicaReplaySpec) twoReplicaReplayResult {
	t.Helper()
	require.NotEmpty(t, spec.Records, "%s: Records must be non-empty", spec.Name)
	require.NotNil(t, spec.NewCleanReplica, "%s: NewCleanReplica must be set", spec.Name)
	require.NotNil(t, spec.NewFaultReplica, "%s: NewFaultReplica must be set", spec.Name)
	require.NotNil(t, spec.AssertEqual, "%s: AssertEqual must be set", spec.Name)

	maxRetries := spec.MaxRetriesPerRecord
	if maxRetries <= 0 {
		maxRetries = 32
	}
	requireFault := spec.FaultMode != replayFaultNone
	if spec.RequireFaultObserved != nil {
		requireFault = *spec.RequireFaultObserved
	}

	var prevLSN uint64
	for i, rec := range spec.Records {
		require.Greater(t, rec.LSN, prevLSN, "%s: record[%d] LSN %d must strictly increase over %d", spec.Name, i, rec.LSN, prevLSN)
		prevLSN = rec.LSN
	}
	lastLSN := prevLSN

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	rng := sim.NewRand(spec.Seed)
	clean := spec.NewCleanReplica(t)
	fault := spec.NewFaultReplica(t, rng, spec.FaultMode)

	// 1. Replica A (clean): apply every committed record in a single attempt
	//    and capture per-LSN post-apply state for per-record outcome comparison.
	cleanByLSN := make(map[uint64]any, len(spec.Records))
	cleanAcks := make(map[uint64]replayAckOutcome, len(spec.Records))
	for _, rec := range spec.Records {
		batch := []wal.Record{cloneWALRecord(rec)}
		ack, err := clean.FeedBatch(ctx, batch, rec.LSN)
		require.NoError(t, err, "%s [%s]: clean FeedBatch LSN=%d must succeed in one attempt", spec.Name, clean.Name, rec.LSN)
		require.True(t, ack.OK)
		require.Equal(t, rec.LSN, ack.DurableLSN, "%s [%s]: clean ack durable LSN", spec.Name, clean.Name)
		require.Equal(t, rec.PrefixHash, ack.PrefixHash, "%s [%s]: clean ack prefix hash at LSN=%d", spec.Name, clean.Name, rec.LSN)
		cleanAcks[rec.LSN] = ack
		if clean.DrainApply != nil {
			require.NoError(t, clean.DrainApply(ctx, rec.LSN), "%s [%s]: clean DrainApply LSN=%d must succeed in one attempt", spec.Name, clean.Name, rec.LSN)
		}
		assertAdversarialLSNOrder(t, fmt.Sprintf("%s/%s@LSN=%d", spec.Name, clean.Name, rec.LSN), clean.Watermarks())
		if clean.HealthErr != nil {
			require.NoError(t, clean.HealthErr(), "%s [%s]: clean replica latched health at LSN=%d", spec.Name, clean.Name, rec.LSN)
		}
		snap, err := clean.Snapshot(ctx)
		require.NoError(t, err, "%s [%s]: clean Snapshot@LSN=%d failed", spec.Name, clean.Name, rec.LSN)
		cleanByLSN[rec.LSN] = snap
	}

	// 2. Replica B (faulted): feed the identical stream while absorbing budget
	//    pauses, transient faults, and partial-apply retries, comparing
	//    observable logical outcomes at every applied LSN boundary.
	var (
		feedRetries  int
		drainRetries int
		comparedLSNs = make(map[uint64]bool, len(spec.Records))
		comparedAcks int
	)

	// feedFault sends one batch to the faulted replica and compares its ack
	// with the clean replica's ack at the same durable LSN.  a refused batch
	// must not ask the leader to truncate or to start a catch-up, because the
	// leader acts on those values.
	feedFault := func(recs []wal.Record, commit uint64) error {
		ack, err := fault.FeedBatch(ctx, recs, commit)
		if err != nil {
			require.False(t, ack.NeedTruncate, "%s [%s]: a refused batch at commit=%d asked for a truncate (err=%v)", spec.Name, fault.Name, commit, err)
			require.False(t, ack.NeedCatchup, "%s [%s]: a refused batch at commit=%d asked for a catch-up (err=%v)", spec.Name, fault.Name, commit, err)
			return err
		}
		want, ok := cleanAcks[ack.DurableLSN]
		require.True(t, ok, "%s [%s]: fault ack durable LSN %d is not a record LSN", spec.Name, fault.Name, ack.DurableLSN)
		require.Equal(t, want, ack, "%s [%s]: ack values diverged at durable LSN %d", spec.Name, fault.Name, ack.DurableLSN)
		comparedAcks++
		return nil
	}

	compareAtLSN := func(lsn uint64) {
		if lsn == 0 || comparedLSNs[lsn] {
			return
		}
		expected, ok := cleanByLSN[lsn]
		if !ok {
			return
		}
		wm := fault.Watermarks()
		// Only snapshot when no uncommitted overlay suffix remains above C, so
		// commit-tracking reads on touched keys do not block on uncommitted LSNs.
		if wm.A != lsn || wm.C != lsn || wm.D != lsn {
			return
		}
		got, err := fault.Snapshot(ctx)
		require.NoError(t, err, "%s [%s]: fault Snapshot@LSN=%d failed", spec.Name, fault.Name, lsn)
		spec.AssertEqual(t, expected, got)
		comparedLSNs[lsn] = true
	}

	feedOneFaulted := func(batch []wal.Record, targetCommit uint64, drainAfter bool) {
		for attempt := 0; ; attempt++ {
			cloned := make([]wal.Record, len(batch))
			for i := range batch {
				cloned[i] = cloneWALRecord(batch[i])
			}
			err := feedFault(cloned, targetCommit)
			if err == nil {
				break
			}
			feedRetries++
			require.Less(t, attempt, maxRetries,
				"%s [%s]: FeedBatch commit=%d exceeded %d retries (last err=%v)",
				spec.Name, fault.Name, targetCommit, maxRetries, err)

			// Verify watermark order stays valid even mid-retry.
			assertAdversarialLSNOrder(t, fmt.Sprintf("%s/%s@feed-retry-%d-LSN=%d", spec.Name, fault.Name, attempt, targetCommit), fault.Watermarks())

			if fault.DrainApply != nil {
				_ = fault.DrainApply(ctx, fault.Watermarks().C)
			}
		}

		if drainAfter && fault.DrainApply != nil {
			for attempt := 0; ; attempt++ {
				err := fault.DrainApply(ctx, targetCommit)
				wm := fault.Watermarks()
				assertAdversarialLSNOrder(t, fmt.Sprintf("%s/%s@drain-attempt-%d-LSN=%d", spec.Name, fault.Name, attempt, targetCommit), wm)
				if err == nil && wm.A >= targetCommit {
					break
				}
				drainRetries++
				require.Less(t, attempt, maxRetries,
					"%s [%s]: DrainApply target=%d exceeded %d retries (A=%d C=%d last err=%v)",
					spec.Name, fault.Name, targetCommit, maxRetries, wm.A, wm.C, err)
			}
		}
		if drainAfter {
			compareAtLSN(targetCommit)
		}
	}

	switch spec.FaultMode {
	case replayFaultPartialApply:
		// Stage small multi-record chunks (2-3 records) with staggered commit
		// advances so Replica B experiences mid-batch partial apply and resume.
		for i := 0; i < len(spec.Records); {
			chunkLen := min(len(spec.Records)-i, 2+rng.IntN(2))
			chunk := spec.Records[i : i+chunkLen]
			// First deliver the chunk with commit pinned at the first record in
			// the chunk, then advance commit to the end of the chunk.
			firstLSN := chunk[0].LSN
			endLSN := chunk[len(chunk)-1].LSN
			feedOneFaulted(chunk, firstLSN, true)
			if endLSN > firstLSN {
				feedOneFaulted(nil, endLSN, true)
			}
			i += chunkLen
		}
	case replayFaultBudgetPause:
		// Pipeline uncommitted records ahead of commit (mirroring real
		// pipelined replication) until the replica hits its overlay/staging
		// budget cap and rejects a batch. On rejection, advance commit up to
		// the already-staged durable tip, drain apply to free headroom, and
		// retry the rejected record.
		var committedSoFar uint64
		var stagedTip uint64
		for _, rec := range spec.Records {
			for attempt := 0; ; attempt++ {
				err := feedFault([]wal.Record{cloneWALRecord(rec)}, committedSoFar)
				if err == nil {
					stagedTip = rec.LSN
					break
				}
				feedRetries++
				require.Less(t, attempt, maxRetries,
					"%s [%s]: FeedBatch LSN=%d exceeded %d retries (last err=%v)",
					spec.Name, fault.Name, rec.LSN, maxRetries, err)

				// Verify watermark order stays valid while budget-blocked.
				assertAdversarialLSNOrder(t, fmt.Sprintf("%s/%s@budget-retry-%d-LSN=%d", spec.Name, fault.Name, attempt, rec.LSN), fault.Watermarks())

				// Advance commit to stagedTip and drain apply to reclaim overlay budget.
				if stagedTip > committedSoFar {
					require.NoError(t, feedFault(nil, stagedTip),
						"%s [%s]: commit-only FeedBatch to LSN=%d failed", spec.Name, fault.Name, stagedTip)
					committedSoFar = stagedTip
				}
				if fault.DrainApply != nil && committedSoFar > 0 {
					for dAttempt := 0; ; dAttempt++ {
						dErr := fault.DrainApply(ctx, committedSoFar)
						wm := fault.Watermarks()
						assertAdversarialLSNOrder(t, fmt.Sprintf("%s/%s@budget-drain-%d-LSN=%d", spec.Name, fault.Name, dAttempt, committedSoFar), wm)
						if dErr == nil && wm.A >= committedSoFar {
							break
						}
						drainRetries++
						require.Less(t, dAttempt, maxRetries,
							"%s [%s]: budget DrainApply target=%d exceeded %d retries (A=%d C=%d last err=%v)",
							spec.Name, fault.Name, committedSoFar, maxRetries, wm.A, wm.C, dErr)
					}
					compareAtLSN(committedSoFar)
				}
			}
		}
		if stagedTip > committedSoFar {
			require.NoError(t, feedFault(nil, stagedTip),
				"%s [%s]: final commit-only FeedBatch to LSN=%d failed", spec.Name, fault.Name, stagedTip)
			committedSoFar = stagedTip
		}
		if fault.DrainApply != nil && committedSoFar > 0 {
			for attempt := 0; ; attempt++ {
				err := fault.DrainApply(ctx, committedSoFar)
				wm := fault.Watermarks()
				assertAdversarialLSNOrder(t, fmt.Sprintf("%s/%s@final-drain-%d", spec.Name, fault.Name, attempt), wm)
				if err == nil && wm.A >= committedSoFar {
					break
				}
				drainRetries++
				require.Less(t, attempt, maxRetries,
					"%s [%s]: final DrainApply exceeded %d retries (A=%d C=%d last err=%v)",
					spec.Name, fault.Name, maxRetries, wm.A, wm.C, err)
			}
		}
	default:
		for _, rec := range spec.Records {
			feedOneFaulted([]wal.Record{rec}, rec.LSN, true)
		}
	}

	// Final convergence & invariant checks on both replicas.
	cleanWM := clean.Watermarks()
	faultWM := fault.Watermarks()
	assertAdversarialLSNOrder(t, spec.Name+"/"+clean.Name+"/final", cleanWM)
	assertAdversarialLSNOrder(t, spec.Name+"/"+fault.Name+"/final", faultWM)

	require.Equal(t, lastLSN, cleanWM.C, "%s: clean CommittedLSN mismatch", spec.Name)
	require.Equal(t, lastLSN, cleanWM.A, "%s: clean AppliedLSN mismatch", spec.Name)
	require.Equal(t, lastLSN, faultWM.C, "%s: fault CommittedLSN mismatch", spec.Name)
	require.Equal(t, lastLSN, faultWM.A, "%s: fault AppliedLSN mismatch", spec.Name)

	if clean.HealthErr != nil {
		require.NoError(t, clean.HealthErr(), "%s: clean replica unhealthy after replay", spec.Name)
	}
	if fault.HealthErr != nil {
		require.NoError(t, fault.HealthErr(), "%s: fault replica unhealthy after recovery", spec.Name)
	}

	var injected int64
	if fault.InjectedFaults != nil {
		injected = fault.InjectedFaults()
	}
	if requireFault {
		require.Greater(t, int64(feedRetries+drainRetries)+injected, int64(0),
			"%s: fault mode %s completed with zero retries and zero injected faults — fault injector was not exercised",
			spec.Name, spec.FaultMode)
	}

	cleanState, err := clean.Snapshot(ctx)
	require.NoError(t, err, "%s: clean Snapshot failed", spec.Name)
	faultState, err := fault.Snapshot(ctx)
	require.NoError(t, err, "%s: fault Snapshot failed", spec.Name)
	spec.AssertEqual(t, cleanState, faultState)
	comparedLSNs[lastLSN] = true

	if spec.FaultMode == replayFaultTransientApply || spec.FaultMode == replayFaultNone {
		require.Equal(t, len(spec.Records), len(comparedLSNs),
			"%s: expected per-record outcome comparison at every LSN (%d), got %d",
			spec.Name, len(spec.Records), len(comparedLSNs))
	} else {
		require.GreaterOrEqual(t, len(comparedLSNs), 2,
			"%s: expected multiple intermediate per-LSN outcome comparisons, got %d",
			spec.Name, len(comparedLSNs))
	}

	require.Positive(t, comparedAcks, "%s: no fault ack was compared", spec.Name)

	return twoReplicaReplayResult{
		RecordsApplied:    len(spec.Records),
		CleanRetries:      0,
		FaultFeedRetries:  feedRetries,
		FaultDrainRetries: drainRetries,
		InjectedFaults:    injected,
		ComparedLSNs:      len(comparedLSNs),
		ComparedAcks:      comparedAcks,
		FinalCleanState:   cleanState,
		FinalFaultState:   faultState,
	}
}

// ============================================================================
// Fault-Injecting KV Backend Wrapper (reusable by Stage 2+ KV adversarial tests)
// ============================================================================

type adversarialKVEngine struct {
	kvengine.Engine

	yieldPoint string

	mu                sync.Mutex
	failPerLSN        int
	failuresRemaining map[uint64]int
	nextErr           error
	injectedCount     atomic.Int64
}

func (e *adversarialKVEngine) ArmFailPerLSN(failures int) {
	e.mu.Lock()
	e.failPerLSN = failures
	if e.failuresRemaining == nil {
		e.failuresRemaining = make(map[uint64]int)
	}
	e.mu.Unlock()
}

func (e *adversarialKVEngine) ArmNextError(err error) {
	e.mu.Lock()
	e.nextErr = err
	e.mu.Unlock()
}

func (e *adversarialKVEngine) InjectedCount() int64 {
	return e.injectedCount.Load()
}

// the wrapper yield points.  KV production code has no yield points, so the
// point-hook driver pauses a KV shard only inside these engine calls.
const (
	kvAdvPointApplyBefore = "kv.engine.apply.before"
	kvAdvPointApplyAfter  = "kv.engine.apply.after"
	kvAdvPointFlushBefore = "kv.engine.flush.before"
	kvAdvPointFlushAfter  = "kv.engine.flush.after"
	kvAdvPointGetBefore   = "kv.engine.get.before"
)

// yield calls sim.BuggifyYield at point when the wrapper has yield points.
func (e *adversarialKVEngine) yield(point string) {
	if e.yieldPoint != "" {
		sim.BuggifyYield(point)
	}
}

// takeNextError returns the error that ArmNextError set and clears it.  the
// next Apply, Flush or Get call returns it.
func (e *adversarialKVEngine) takeNextError() error {
	e.mu.Lock()
	err := e.nextErr
	e.nextErr = nil
	e.mu.Unlock()
	if err != nil {
		e.injectedCount.Add(1)
	}
	return err
}

func (e *adversarialKVEngine) Flush() (uint64, error) {
	e.yield(kvAdvPointFlushBefore)
	if err := e.takeNextError(); err != nil {
		return 0, err
	}
	lsn, err := e.Engine.Flush()
	e.yield(kvAdvPointFlushAfter)
	return lsn, err
}

func (e *adversarialKVEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	e.yield(kvAdvPointGetBefore)
	if err := e.takeNextError(); err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	return e.Engine.Get(k)
}

func (e *adversarialKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if e.yieldPoint != "" {
		sim.BuggifyYield(e.yieldPoint)
	}
	if err := e.takeNextError(); err != nil {
		return err
	}

	e.mu.Lock()
	if e.failPerLSN > 0 {
		if e.failuresRemaining == nil {
			e.failuresRemaining = make(map[uint64]int)
		}
		rem, seen := e.failuresRemaining[lsn]
		if !seen {
			rem = e.failPerLSN
		}
		if rem > 0 {
			e.failuresRemaining[lsn] = rem - 1
			e.mu.Unlock()
			e.injectedCount.Add(1)
			return errAdversarialTransientKV
		}
	}
	e.mu.Unlock()

	err := e.Engine.Apply(muts, lsn)
	e.yield(kvAdvPointApplyAfter)
	return err
}

type adversarialKVSnapshotter struct {
	KVSnapshotEngine
	yieldPoint string
	failPerLSN int

	mu  sync.Mutex
	eng *adversarialKVEngine
}

func newAdversarialKVSnapshotter(inner KVSnapshotEngine, yieldPoint string, failPerLSN int) *adversarialKVSnapshotter {
	return &adversarialKVSnapshotter{
		KVSnapshotEngine: inner,
		yieldPoint:       yieldPoint,
		failPerLSN:       failPerLSN,
	}
}

func (s *adversarialKVSnapshotter) Open() (kvengine.Engine, error) {
	inner, err := s.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	wrapped := &adversarialKVEngine{
		Engine:     inner,
		yieldPoint: s.yieldPoint,
		failPerLSN: s.failPerLSN,
	}
	s.mu.Lock()
	s.eng = wrapped
	s.mu.Unlock()
	return wrapped, nil
}

func (s *adversarialKVSnapshotter) CurrentEngine() *adversarialKVEngine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eng
}

func openAdversarialKVShard(
	t testing.TB,
	shardID uint32,
	seed uint64,
	clk *sim.SimClock,
	overlayBytes int64,
	deferApply bool,
	commitTracking bool,
	yieldPoint string,
	failPerLSN int,
) (*KVShard, *wal.WAL, *adversarialKVSnapshotter) {
	t.Helper()
	wfs := sim.NewSimFS(sim.NewRand(seed))
	w, err := wal.Open(wfs,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(32<<20),
	)
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	snap := newAdversarialKVSnapshotter(NewMemKVSnapshotter(nil), yieldPoint, failPerLSN)
	sh, err := OpenKVShard(KVShardConfig{
		ShardID:          shardID,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		Backend:          snap,
		OverlayBytes:     overlayBytes,
		CommitTracking:   commitTracking,
		DeferEngineApply: deferApply,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sh.Close()
		_ = w.Close()
	})
	return sh, w, snap
}

// ============================================================================
// Logical State Snapshots for KV and Queue Replay Comparison
// ============================================================================

type kvLogicalEntry struct {
	Exists  bool
	Version uint64
	Value   []byte
}

type kvLogicalListItem struct {
	ID    string
	Value []byte
}

type kvLogicalSnapshot struct {
	Values map[string]kvLogicalEntry
	Lists  map[string][]kvLogicalListItem
}

func captureKVLogicalSnapshot(
	ctx context.Context,
	sh *KVShard,
	valKeys map[string]kvstore.Key,
	listKeys map[string]kvstore.Key,
) (kvLogicalSnapshot, error) {
	out := kvLogicalSnapshot{
		Values: make(map[string]kvLogicalEntry, len(valKeys)),
		Lists:  make(map[string][]kvLogicalListItem, len(listKeys)),
	}
	for name, k := range valKeys {
		meta, val, err := sh.Table().Get(ctx, k, nil)
		if errors.Is(err, kvstore.ErrNotFound) {
			out.Values[name] = kvLogicalEntry{Exists: false}
			continue
		}
		if err != nil {
			return kvLogicalSnapshot{}, fmt.Errorf("kv Get(%s): %w", name, err)
		}
		out.Values[name] = kvLogicalEntry{
			Exists:  true,
			Version: meta.Version,
			Value:   slices.Clone(val),
		}
	}
	for name, k := range listKeys {
		items, err := sh.Table().Peek(ctx, k, 128, kvstore.NoMaxSeq)
		if errors.Is(err, kvstore.ErrNotFound) {
			out.Lists[name] = nil
			continue
		}
		if err != nil {
			return kvLogicalSnapshot{}, fmt.Errorf("kv Peek(%s): %w", name, err)
		}
		cp := make([]kvLogicalListItem, len(items))
		for i, it := range items {
			cp[i] = kvLogicalListItem{
				ID:    it.ID,
				Value: slices.Clone(it.Value),
			}
		}
		out.Lists[name] = cp
	}
	return out, nil
}

type queueLogicalItem struct {
	Exists           bool
	ItemID           string
	InProgress       bool
	LeaseToken       uint64
	LeaseExpiresAtMS int64
	ClientID         string
	Attempt          uint32
	AtMS             int64
	Payload          []byte
}

type queueLogicalSnapshot struct {
	Items      map[string]queueLogicalItem
	PeekByPtr  map[int][]string
	InProgress int64
}

func captureQueueLogicalSnapshot(
	ctx context.Context,
	sh *QueueShard,
	ptrs []stqueue.PointerKey,
	itemIDs []string,
) (queueLogicalSnapshot, error) {
	tbl := sh.Table()
	if err := tbl.VerifyStripeLRUInvariants(); err != nil {
		return queueLogicalSnapshot{}, fmt.Errorf("VerifyStripeLRUInvariants: %w", err)
	}
	if err := tbl.VerifyRunTrackerInvariants(); err != nil {
		return queueLogicalSnapshot{}, fmt.Errorf("VerifyRunTrackerInvariants: %w", err)
	}
	if err := tbl.VerifySingletonInvariants(); err != nil {
		return queueLogicalSnapshot{}, fmt.Errorf("VerifySingletonInvariants: %w", err)
	}

	out := queueLogicalSnapshot{
		Items:     make(map[string]queueLogicalItem, len(itemIDs)),
		PeekByPtr: make(map[int][]string, len(ptrs)),
	}
	for _, id := range itemIDs {
		it, err := tbl.GetItem(ctx, stqueue.HashItemID([]byte(id)))
		if errors.Is(err, stqueue.ErrNotFound) {
			out.Items[id] = queueLogicalItem{Exists: false}
			continue
		}
		if err != nil {
			return queueLogicalSnapshot{}, fmt.Errorf("queue GetItem(%s): %w", id, err)
		}
		out.Items[id] = queueLogicalItem{
			Exists:           true,
			ItemID:           string(it.ItemID),
			InProgress:       it.InProgress,
			LeaseToken:       it.LeaseToken,
			LeaseExpiresAtMS: it.LeaseExpiresAtMS,
			ClientID:         it.ClientID,
			Attempt:          it.Attempt,
			AtMS:             it.AtMS,
			Payload:          slices.Clone(it.Payload),
		}
	}
	for idx, ptr := range ptrs {
		peeked, err := tbl.PeekPointer(ctx, stqueue.PeekPointerReq{
			Pointer:  ptr,
			MaxItems: 128,
		})
		if err != nil {
			return queueLogicalSnapshot{}, fmt.Errorf("queue PeekPointer(%d): %w", idx, err)
		}
		ids := make([]string, len(peeked))
		for i, it := range peeked {
			ids[i] = string(it.ItemID)
		}
		out.PeekByPtr[idx] = ids
	}
	st := tbl.Stats()
	out.InProgress = st.InProgCount
	return out, nil
}

// ============================================================================
// Smoke Tests: Harness 1 (sim.SetPointHook Driver) on Queue & KV
// ============================================================================

func TestAdversarialPointHookDriverQueue(t *testing.T) {
	t.Run("FenceAtFinishBeforeCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		const shardID uint32 = 301
		sh, w, _ := openTestQueueShard(t, clk, shardID, 30_101, false, func(c *QueueShardConfig) {
			c.StartFenced = false
			c.CommitTracking = false
			c.AutoPersist = true
		})
		sh.Unfence(1)

		ptr := queueTestPtr(1, 10, 100)
		gid := queueTestGroupID(1)

		runAdversarialPointInterleaving(t, adversarialInterleavingSpec{
			Name:        "queue-fence-at-finish-before-commit",
			Seed:        101,
			TargetPoint: "shard.finish.before_commit",
			FaultClass:  advErrNone,
			PrimaryOp: func(ctx context.Context) error {
				_, err := sh.Table().Enqueue(ctx, stqueue.EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte("q-adv-1"),
					AtMS:    clk.NowMS(),
					Payload: []byte("payload-1"),
				})
				return err
			},
			ConcurrentOp: func(_ context.Context, _ adversarialErrorClass) error {
				_, _, _, err := sh.Fence()
				return err
			},
			CheckInvariants: func(t testing.TB, res adversarialInterleavingResult) {
				require.True(t, res.ConcurrentRanWhilePaused, "Fence must complete while primary is paused at shard.finish.before_commit")
				require.NoError(t, res.ConcurrentErr)
				require.Error(t, res.PrimaryErr, "staged primary write fenced before commit must not silently succeed")
				require.True(t, sh.IsFenced())
				require.NoError(t, sh.UnhealthyError())
				assertAdversarialLSNOrder(t, "queue-after-fence-at-finish", queueShardWatermarks(sh, w, shardID))
			},
		})
	})

	t.Run("FenceAndReadAtReclaimAfterFlush", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		const shardID uint32 = 302
		sh, w, _ := openTestQueueShard(t, clk, shardID, 30_102, false, func(c *QueueShardConfig) {
			c.StartFenced = false
			c.CommitTracking = false
			c.AutoPersist = true
		})
		sh.Unfence(1)

		ptr := queueTestPtr(2, 20, 200)
		gid := queueTestGroupID(2)
		for i := range 4 {
			_, err := sh.Table().Enqueue(context.Background(), stqueue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("q-rec-%d", i)),
				AtMS:    clk.NowMS() + int64(i),
				Payload: makeDeterministicVal(512, byte(i+1)),
			})
			require.NoError(t, err)
		}

		runAdversarialPointInterleaving(t, adversarialInterleavingSpec{
			Name:        "queue-fence-read-at-reclaim-after-flush",
			Seed:        102,
			TargetPoint: "shard.reclaim.after_checkpoint",
			FaultClass:  advErrNone,
			PrimaryOp: func(_ context.Context) error {
				return sh.ReclaimWAL()
			},
			ConcurrentOp: func(ctx context.Context, _ adversarialErrorClass) error {
				if _, err := sh.Table().PeekPointer(ctx, stqueue.PeekPointerReq{Pointer: ptr, MaxItems: 16}); err != nil {
					return err
				}
				_, _, _, err := sh.Fence()
				return err
			},
			CheckInvariants: func(t testing.TB, res adversarialInterleavingResult) {
				require.True(t, res.ConcurrentRanWhilePaused, "Read + Fence must not block on paused ReclaimWAL")
				require.NoError(t, res.ConcurrentErr)
				require.NoError(t, res.PrimaryErr)
				require.True(t, sh.IsFenced())
				require.NoError(t, sh.UnhealthyError())
				assertAdversarialLSNOrder(t, "queue-after-reclaim-fence", queueShardWatermarks(sh, w, shardID))
			},
		})
	})

	t.Run("AllPointsMatrix", func(t *testing.T) {
		runQueueAllPointsMatrix(t)
	})
}

// adversarialQueueFaultColdIndex wraps a queue cold index and returns one
// armed error from the next Flush call.  ReclaimWAL flushes the cold index
// when it writes a queue checkpoint, so the error reaches the reclaim path.
type adversarialQueueFaultColdIndex struct {
	queueengine.ColdIndex

	mu       sync.Mutex
	nextErr  error
	injected atomic.Int64
}

func (c *adversarialQueueFaultColdIndex) ArmNextFlushError(err error) {
	c.mu.Lock()
	c.nextErr = err
	c.mu.Unlock()
}

func (c *adversarialQueueFaultColdIndex) Flush(ctx context.Context) error {
	c.mu.Lock()
	err := c.nextErr
	c.nextErr = nil
	c.mu.Unlock()
	if err != nil {
		c.injected.Add(1)
		return err
	}
	return c.ColdIndex.Flush(ctx)
}

var (
	errAdversarialTransientQueueFlush = fmt.Errorf("adversarial: injected transient queue cold index flush fault: %w", queueengine.ErrColdIndexDraining)
	errAdversarialFatalQueueFlush     = fmt.Errorf("adversarial: injected fatal queue cold index flush fault: %w", queueengine.ErrColdIndexCorrupt)
)

// queueAdvFixture is one queue shard with cold items, two claimed leases and
// a cold index that injects Flush errors.
type queueAdvFixture struct {
	sh      *QueueShard
	w       *wal.WAL
	sid     uint32
	clk     *sim.SimClock
	ptr     stqueue.PointerKey
	idx     *adversarialQueueFaultColdIndex
	claimed []stqueue.ClaimedItem
	nextID  int
}

func newQueueAdvFixture(t *testing.T, sid uint32, seed uint64) *queueAdvFixture {
	t.Helper()
	f := &queueAdvFixture{
		sid: sid,
		clk: sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)),
		ptr: queueTestPtr(3, 30, 300),
	}
	f.sh, f.w, _ = openTestQueueShard(t, f.clk, sid, seed, false, func(c *QueueShardConfig) {
		c.StartFenced = false
		c.CommitTracking = false
		c.AutoPersist = true
		c.MaxKHot = 1
		c.MinKHot = 1
		f.idx = &adversarialQueueFaultColdIndex{
			ColdIndex: c.ColdIndex,
		}
		c.ColdIndex = f.idx
	})
	f.sh.Unfence(1)
	ctx := context.Background()
	for range 6 {
		require.NoError(t, f.enqueue(ctx))
	}
	require.NoError(t, f.sh.ReclaimWAL())
	f.clk.Advance(time.Second)
	resp, err := f.sh.Table().ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    f.ptr,
		MaxItems:   2,
		LeaseTTLMS: 60_000,
		ClientID:   "adv-worker",
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 2)
	f.claimed = resp.Items
	require.NoError(t, f.sh.UnhealthyError())
	return f
}

func (f *queueAdvFixture) enqueue(ctx context.Context) error {
	i := f.nextID
	f.nextID++
	_, err := f.sh.Table().Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: f.ptr,
		GroupID: queueTestGroupID(uint64(i%2 + 1)),
		ItemID:  []byte(fmt.Sprintf("adv-q-%d", i)),
		AtMS:    f.clk.NowMS() + int64(i),
		Payload: makeDeterministicVal(256, byte(i+1)),
	})
	return err
}

// followUp writes one new item and reclaims the WAL.  it shows the shard
// still accepts writes and writes a checkpoint after the interleaving.
func (f *queueAdvFixture) followUp(ctx context.Context) error {
	if f.sh.IsFenced() {
		if err := f.sh.FlushPendingReplicatedContext(ctx); err != nil {
			return fmt.Errorf("follow-up flush: %w", err)
		}
		f.sh.Unfence(1)
	}
	if err := f.enqueue(ctx); err != nil {
		return fmt.Errorf("follow-up enqueue: %w", err)
	}
	if err := f.sh.ReclaimWAL(); err != nil {
		return fmt.Errorf("follow-up reclaim: %w", err)
	}
	return nil
}

type queueAdvOp struct {
	name string
	run  func(ctx context.Context, f *queueAdvFixture) error
}

var queueAdvOps = []queueAdvOp{
	{
		name: "enqueue",
		run: func(ctx context.Context, f *queueAdvFixture) error {
			return f.enqueue(ctx)
		},
	},
	{
		name: "reclaim",
		run: func(_ context.Context, f *queueAdvFixture) error {
			return f.sh.ReclaimWAL()
		},
	},
	{
		name: "claim",
		run: func(ctx context.Context, f *queueAdvFixture) error {
			_, err := f.sh.Table().ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:    f.ptr,
				MaxItems:   1,
				LeaseTTLMS: 60_000,
				ClientID:   "adv-worker",
			})
			return err
		},
	},
	{
		name: "ack",
		run: func(ctx context.Context, f *queueAdvFixture) error {
			return f.sh.Table().AckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash: f.claimed[0].ItemIDHash,
				LeaseToken: f.claimed[0].LeaseToken,
				ClientID:   "adv-worker",
			})
		},
	},
	{
		name: "scavenge",
		run: func(ctx context.Context, f *queueAdvFixture) error {
			f.clk.Advance(2 * time.Minute)
			_, err := f.sh.Table().Scavenge(ctx, stqueue.ScavengeReq{
				MaxItems: 16,
			})
			return err
		},
	},
}

// discoverAdversarialPoints runs op once and returns every yield point it
// reaches, in first-reach order.
func discoverAdversarialPoints(t *testing.T, op func() error) []string {
	t.Helper()
	adversarialPointHookMu.Lock()
	defer adversarialPointHookMu.Unlock()
	var (
		mu   sync.Mutex
		seen []string
	)
	sim.SetPointHook(func(point string) {
		mu.Lock()
		if !slices.Contains(seen, point) {
			seen = append(seen, point)
		}
		mu.Unlock()
	})
	err := op()
	sim.SetPointHook(nil)
	require.NoError(t, err, "point discovery op failed")
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(seen)
}

// queueAdvReadWaitsAt lists the pauses where PeekPointer waits for the paused
// operation.  at every other point the read must finish while the operation
// is paused.  a listed read that finishes while paused fails the case, so the
// entry is removed when the wait goes away.
var queueAdvReadWaitsAt = map[string]string{
	"queue.enqueue.before_stage": "Enqueue keeps the stripe lock from before_stripe through staging, " +
		"and PeekPointer takes the same stripe lock",
	"enqueue/shard.stage.before_wal": "Enqueue calls log.Stage while holding the stripe lock, " +
		"and PeekPointer takes the same stripe lock",
	"enqueue/shard.stage.after_wal": "Enqueue calls log.Stage while holding the stripe lock, " +
		"and PeekPointer takes the same stripe lock",
	"claim/shard.stage.before_wal": "ClaimBatch calls log.Stage while holding the stripe lock, " +
		"and PeekPointer takes the same stripe lock",
	"claim/shard.stage.after_wal": "ClaimBatch calls log.Stage while holding the stripe lock, " +
		"and PeekPointer takes the same stripe lock",
	"queue.checkpoint.after_capture": "the checkpoint keeps coldGateMu locked through the cold block flush, " +
		"and PeekPointer on a pointer with cold items takes coldGateMu",
	"coldqueue.checkpoint.before_commit_footer": "the checkpoint keeps coldGateMu locked through the checkpoint file write, " +
		"and PeekPointer on a pointer with cold items takes coldGateMu",
}

var adversarialAllFaultClasses = []adversarialErrorClass{
	advErrNone,
	advErrCallerValidation,
	advErrTransient,
	advErrFatalStorage,
}

// runQueueAllPointsMatrix pauses each queue operation at every yield point
// the operation reaches, and runs each fault class against that pause.
func runQueueAllPointsMatrix(t *testing.T) {
	sid := uint32(320)
	for opIdx, op := range queueAdvOps {
		probe := newQueueAdvFixture(t, sid, uint64(31_000+opIdx))
		sid++
		points := discoverAdversarialPoints(t, func() error {
			return op.run(context.Background(), probe)
		})
		require.NotEmpty(t, points, "queue op %s reaches no yield point", op.name)
		t.Logf("queue op %s reaches %v", op.name, points)
		for pIdx, point := range points {
			for _, fc := range adversarialAllFaultClasses {
				t.Run(fmt.Sprintf("%s/%s/%s", op.name, point, fc), func(t *testing.T) {
					f := newQueueAdvFixture(t, sid, uint64(31_000+opIdx))
					sid++
					// the fence variant runs at every other point.  a fault
					// class needs an unfenced shard to reach the follow-up.
					fence := fc == advErrNone && pIdx%2 == 0
					runQueueAllPointsCase(t, f, op, point, fc, fence)
				})
			}
		}
	}
}

func runQueueAllPointsCase(t *testing.T, f *queueAdvFixture, op queueAdvOp, point string, fc adversarialErrorClass, fence bool) {
	ctx := context.Background()
	readOp := fc != advErrCallerValidation && !fence
	waitReason, readWaits := queueAdvReadWaitsAt[op.name+"/"+point]
	if !readWaits {
		waitReason, readWaits = queueAdvReadWaitsAt[point]
	}
	readWaits = readWaits && readOp
	res := runAdversarialPointInterleaving(t, adversarialInterleavingSpec{
		Name:                          fmt.Sprintf("queue-%s-%s-%s", op.name, point, fc),
		TargetPoint:                   point,
		FaultClass:                    fc,
		AllowConcurrentWaitForPrimary: readWaits,
		PrimaryOp: func(ctx context.Context) error {
			return op.run(ctx, f)
		},
		ConcurrentOp: func(ctx context.Context, fc adversarialErrorClass) error {
			if fc == advErrCallerValidation {
				_, err := f.sh.Table().PeekPointer(ctx, stqueue.PeekPointerReq{
					Pointer:  f.ptr,
					MaxItems: -1,
				})
				return err
			}
			if fence {
				_, _, _, err := f.sh.Fence()
				return err
			}
			_, err := f.sh.Table().PeekPointer(ctx, stqueue.PeekPointerReq{
				Pointer:  f.ptr,
				MaxItems: 16,
			})
			return err
		},
		InjectFault: func(fc adversarialErrorClass) {
			switch fc {
			case advErrTransient:
				f.idx.ArmNextFlushError(errAdversarialTransientQueueFlush)
			case advErrFatalStorage:
				f.idx.ArmNextFlushError(errAdversarialFatalQueueFlush)
			}
		},
	})
	if readWaits {
		require.False(t, res.ConcurrentRanWhilePaused,
			"PeekPointer finished while paused at %s.  remove the queueAdvReadWaitsAt entry (%s)", point, waitReason)
	} else {
		require.True(t, res.ConcurrentRanWhilePaused)
	}
	assertAdversarialLSNOrder(t, "queue-all-points", queueShardWatermarks(f.sh, f.w, f.sid))
	if fc == advErrCallerValidation {
		require.ErrorIs(t, res.ConcurrentErr, stqueue.ErrInvalidArg)
	} else {
		require.NoError(t, res.ConcurrentErr)
	}
	if fence {
		require.True(t, f.sh.IsFenced())
	}

	// the fault fires in the primary op when it flushes the cold index after
	// the pause.  otherwise the follow-up reclaim takes it.
	faultErr := res.PrimaryErr
	consumedByPrimary := f.idx.injected.Load() > 0
	if !consumedByPrimary {
		if !fence {
			require.NoError(t, res.PrimaryErr)
		}
		faultErr = f.followUp(ctx)
	}

	switch fc {
	case advErrNone, advErrCallerValidation:
		require.NoError(t, faultErr, "follow-up after a clean interleaving")
		require.Zero(t, f.idx.injected.Load())
		require.NoError(t, f.sh.UnhealthyError(), "a clean interleaving must not latch health")
	case advErrTransient:
		require.Equal(t, int64(1), f.idx.injected.Load(), "the armed transient flush error did not fire")
		require.ErrorIs(t, faultErr, queueengine.ErrColdIndexDraining)
		require.NoError(t, f.sh.UnhealthyError(), "a transient cold index error must not latch health")
		require.NoError(t, f.followUp(ctx), "the retry after a transient error must succeed")
		require.NoError(t, f.sh.UnhealthyError())
	case advErrFatalStorage:
		require.Equal(t, int64(1), f.idx.injected.Load(), "the armed fatal flush error did not fire")
		require.Error(t, faultErr)
		require.ErrorIs(t, f.sh.UnhealthyError(), queueengine.ErrColdIndexCorrupt, "a corrupt cold index must latch health")
	}
	assertAdversarialLSNOrder(t, "queue-all-points-after-follow-up", queueShardWatermarks(f.sh, f.w, f.sid))
}

func TestAdversarialPointHookDriverKV(t *testing.T) {
	const applyPoint = kvAdvPointApplyBefore

	t.Run("ReadAndFenceAtApplyBeforeEngine", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		const shardID uint32 = 401
		sh, w, _ := openAdversarialKVShard(t, shardID, 40_101, clk, 16<<20, true, true, applyPoint, 0)
		sh.UnfenceFollower(1)

		k := makeKVTestKey("adv-kv", "k1")
		wantVal := makeDeterministicVal(1024, 11)
		payload := kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: 1},
			Value: wantVal,
		})
		rec := wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    shardID,
			Term:       1,
			LSN:        1,
			PrefixHash: wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, payload),
			Payload:    payload,
		}
		require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{rec}, 1))
		require.NoError(t, w.PersistCommittedLSN(shardID, 1))

		runAdversarialPointInterleaving(t, adversarialInterleavingSpec{
			Name:        "kv-read-and-fence-during-apply",
			Seed:        201,
			TargetPoint: applyPoint,
			FaultClass:  advErrNone,
			PrimaryOp: func(_ context.Context) error {
				return sh.ApplyPersisted(1)
			},
			ConcurrentOp: func(ctx context.Context, _ adversarialErrorClass) error {
				// KV reads observe committed overlay even while engine Apply is suspended.
				_, gotVal, err := sh.Table().Get(ctx, k, nil)
				if err != nil {
					return err
				}
				if !slices.Equal(gotVal, wantVal) {
					return fmt.Errorf("read mismatch while apply paused: got len=%d want len=%d", len(gotVal), len(wantVal))
				}
				_, _, _, err = sh.Fence()
				return err
			},
			CheckInvariants: func(t testing.TB, res adversarialInterleavingResult) {
				require.True(t, res.ConcurrentRanWhilePaused, "KV Read + Fence must not deadlock while engine Apply is suspended")
				require.NoError(t, res.ConcurrentErr)
				require.NoError(t, res.PrimaryErr)
				require.True(t, sh.IsFenced())
				require.NoError(t, sh.UnhealthyError())
				wm := kvShardWatermarks(sh, w, shardID)
				assertAdversarialLSNOrder(t, "kv-after-read-fence-apply", wm)
				require.Equal(t, uint64(1), wm.A)
			},
		})
	})

	t.Run("InjectedTransientFaultAndRetryAtApply", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		const shardID uint32 = 402
		sh, w, snap := openAdversarialKVShard(t, shardID, 40_102, clk, 16<<20, true, true, applyPoint, 0)
		sh.UnfenceFollower(1)

		k := makeKVTestKey("adv-kv", "k-transient")
		wantVal := makeDeterministicVal(512, 23)
		payload := kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: 1},
			Value: wantVal,
		})
		rec := wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    shardID,
			Term:       1,
			LSN:        1,
			PrefixHash: wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, payload),
			Payload:    payload,
		}
		require.NoError(t, sh.ApplyReplicatedWithCommit([]wal.Record{rec}, 1))
		require.NoError(t, w.PersistCommittedLSN(shardID, 1))

		runAdversarialPointInterleaving(t, adversarialInterleavingSpec{
			Name:        "kv-transient-fault-during-apply",
			Seed:        202,
			TargetPoint: applyPoint,
			FaultClass:  advErrTransient,
			PrimaryOp: func(_ context.Context) error {
				return sh.ApplyPersisted(1)
			},
			ConcurrentOp: func(ctx context.Context, _ adversarialErrorClass) error {
				_, _, err := sh.Table().Get(ctx, k, nil)
				return err
			},
			InjectFault: func(fc adversarialErrorClass) {
				if fc == advErrTransient {
					snap.CurrentEngine().ArmNextError(errAdversarialTransientKV)
				}
			},
			CheckInvariants: func(t testing.TB, res adversarialInterleavingResult) {
				require.True(t, res.ConcurrentRanWhilePaused)
				require.NoError(t, res.ConcurrentErr)
				require.ErrorIs(t, res.PrimaryErr, errAdversarialTransientKV)
				// A and K must not have moved past the failed record.
				wmFailed := kvShardWatermarks(sh, w, shardID)
				assertAdversarialLSNOrder(t, "kv-during-transient-fault", wmFailed)
				require.Equal(t, uint64(0), wmFailed.A)
				require.Equal(t, uint64(0), wmFailed.K)

				// Subsequent retry succeeds, clears lastApplyErr, and advances A & K.
				require.NoError(t, sh.ApplyPersisted(1))
				require.NoError(t, sh.UnhealthyError())
				wmRecovered := kvShardWatermarks(sh, w, shardID)
				assertAdversarialLSNOrder(t, "kv-after-transient-recovery", wmRecovered)
				require.Equal(t, uint64(1), wmRecovered.A)
				require.Equal(t, uint64(1), wmRecovered.K)
			},
		})
	})

	t.Run("AllPointsMatrix", func(t *testing.T) {
		runKVAllPointsMatrix(t)
	})
}

// kvAdvFixture is one follower KV shard whose engine has the wrapper yield
// points.  stage 0 replicates key k at LSN 1, stage 1 also applies it and
// stage 2 also reclaims the WAL, so the next Get reads the engine.
type kvAdvFixture struct {
	sh   *KVShard
	w    *wal.WAL
	sid  uint32
	snap *adversarialKVSnapshotter
	k    kvstore.Key
	want []byte
	lsn  uint64
	hash uint64
}

func newKVAdvFixture(t *testing.T, sid uint32, seed uint64, stage int) *kvAdvFixture {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	f := &kvAdvFixture{
		sid:  sid,
		k:    makeKVTestKey("adv-kv-all", "k"),
		want: makeDeterministicVal(512, 41),
	}
	f.sh, f.w, f.snap = openAdversarialKVShard(t, sid, seed, clk, 16<<20, true, true, kvAdvPointApplyBefore, 0)
	f.sh.UnfenceFollower(1)
	require.NoError(t, f.replicate(f.k, f.want))
	if stage >= 1 {
		require.NoError(t, f.sh.ApplyPersisted(f.lsn))
	}
	if stage >= 2 {
		require.NoError(t, f.sh.ReclaimWAL())
	}
	require.NoError(t, f.sh.UnhealthyError())
	return f
}

// replicate appends one put of k at the next LSN and commits it.
func (f *kvAdvFixture) replicate(k kvstore.Key, val []byte) error {
	payload := kvengine.AppendMutation(nil, kvengine.Mutation{
		Op:    kvengine.OpPut,
		Key:   k,
		Meta:  kvstore.Meta{Version: 1},
		Value: val,
	})
	lsn := f.lsn + 1
	hash := wal.NextPrefixHash(f.hash, lsn, 1, wal.RecKVOp, payload)
	rec := wal.Record{
		Type:       wal.RecKVOp,
		ShardID:    f.sid,
		Term:       1,
		LSN:        lsn,
		PrefixHash: hash,
		Payload:    payload,
	}
	if err := f.sh.ApplyReplicatedWithCommit([]wal.Record{rec}, lsn); err != nil {
		return err
	}
	if err := f.w.PersistCommittedLSN(f.sid, lsn); err != nil {
		return err
	}
	f.lsn, f.hash = lsn, hash
	return nil
}

// followUp applies everything up to the newest LSN, reclaims the WAL and
// reads k from the engine.  each step calls one wrapped engine method, so
// an armed error that the paused op did not take fires here.
func (f *kvAdvFixture) followUp(ctx context.Context) error {
	if f.sh.IsFenced() {
		f.sh.UnfenceFollower(1)
	}
	if err := f.sh.ApplyPersisted(f.lsn); err != nil {
		return fmt.Errorf("follow-up apply: %w", err)
	}
	if err := f.sh.ReclaimWAL(); err != nil {
		return fmt.Errorf("follow-up reclaim: %w", err)
	}
	_, val, err := f.sh.Table().Get(ctx, f.k, nil)
	if err != nil {
		return fmt.Errorf("follow-up get: %w", err)
	}
	if !slices.Equal(val, f.want) {
		return fmt.Errorf("follow-up get: value mismatch, got len=%d want len=%d", len(val), len(f.want))
	}
	return nil
}

type kvAdvOp struct {
	name  string
	stage int
	run   func(ctx context.Context, f *kvAdvFixture) error
}

var kvAdvOps = []kvAdvOp{
	{
		name:  "apply",
		stage: 0,
		run: func(_ context.Context, f *kvAdvFixture) error {
			return f.sh.ApplyPersisted(f.lsn)
		},
	},
	{
		name:  "reclaim",
		stage: 1,
		run: func(_ context.Context, f *kvAdvFixture) error {
			return f.sh.ReclaimWAL()
		},
	},
	{
		name:  "get",
		stage: 2,
		run: func(ctx context.Context, f *kvAdvFixture) error {
			_, val, err := f.sh.Table().Get(ctx, f.k, nil)
			if err != nil {
				return err
			}
			if !slices.Equal(val, f.want) {
				return fmt.Errorf("get: value mismatch, got len=%d want len=%d", len(val), len(f.want))
			}
			return nil
		},
	},
}

// runKVAllPointsMatrix pauses each KV operation at every wrapper yield point
// it reaches, and runs each fault class against that pause.
func runKVAllPointsMatrix(t *testing.T) {
	sid := uint32(420)
	for opIdx, op := range kvAdvOps {
		probe := newKVAdvFixture(t, sid, uint64(41_000+opIdx), op.stage)
		sid++
		points := discoverAdversarialPoints(t, func() error {
			return op.run(context.Background(), probe)
		})
		require.NotEmpty(t, points, "kv op %s reaches no yield point", op.name)
		t.Logf("kv op %s reaches %v", op.name, points)
		for pIdx, point := range points {
			for _, fc := range adversarialAllFaultClasses {
				t.Run(fmt.Sprintf("%s/%s/%s", op.name, point, fc), func(t *testing.T) {
					f := newKVAdvFixture(t, sid, uint64(41_000+opIdx), op.stage)
					sid++
					fence := fc == advErrNone && pIdx%2 == 0
					runKVAllPointsCase(t, f, op, point, fc, fence)
				})
			}
		}
	}
}

func runKVAllPointsCase(t *testing.T, f *kvAdvFixture, op kvAdvOp, point string, fc adversarialErrorClass, fence bool) {
	ctx := context.Background()
	res := runAdversarialPointInterleaving(t, adversarialInterleavingSpec{
		Name:        fmt.Sprintf("kv-%s-%s-%s", op.name, point, fc),
		TargetPoint: point,
		FaultClass:  fc,
		PrimaryOp: func(ctx context.Context) error {
			return op.run(ctx, f)
		},
		ConcurrentOp: func(ctx context.Context, fc adversarialErrorClass) error {
			if fc == advErrCallerValidation {
				_, _, err := f.sh.Table().Get(ctx, kvstore.Key{}, nil)
				return err
			}
			if fence {
				_, _, _, err := f.sh.Fence()
				return err
			}
			// a key that does not exist reads no engine value, so the read
			// does not reach the paused Get yield point a second time.
			_, _, err := f.sh.Table().Get(ctx, makeKVTestKey("adv-kv-all", "absent"), nil)
			if errors.Is(err, kvstore.ErrNotFound) {
				return nil
			}
			return err
		},
		InjectFault: func(fc adversarialErrorClass) {
			switch fc {
			case advErrTransient:
				f.snap.CurrentEngine().ArmNextError(errAdversarialTransientKV)
			case advErrFatalStorage:
				f.snap.CurrentEngine().ArmNextError(errAdversarialFatalKV)
			}
		},
	})
	require.True(t, res.ConcurrentRanWhilePaused)
	assertAdversarialLSNOrder(t, "kv-all-points", kvShardWatermarks(f.sh, f.w, f.sid))
	if fc == advErrCallerValidation {
		require.Error(t, res.ConcurrentErr)
	} else {
		require.NoError(t, res.ConcurrentErr)
	}
	if fence {
		require.True(t, f.sh.IsFenced())
	}

	eng := f.snap.CurrentEngine()
	faultErr := res.PrimaryErr
	if eng.InjectedCount() == 0 {
		if !fence {
			require.NoError(t, res.PrimaryErr)
		}
		faultErr = f.followUp(ctx)
	}

	switch fc {
	case advErrNone, advErrCallerValidation:
		require.NoError(t, faultErr, "follow-up after a clean interleaving")
		require.Zero(t, eng.InjectedCount())
		require.NoError(t, f.sh.UnhealthyError(), "a clean interleaving must not latch health")
	case advErrTransient:
		require.Equal(t, int64(1), eng.InjectedCount(), "the armed transient engine error did not fire")
		require.ErrorIs(t, faultErr, errAdversarialTransientKV)
		require.NoError(t, f.followUp(ctx), "the retry after a transient error must succeed")
		require.NoError(t, f.sh.UnhealthyError())
	case advErrFatalStorage:
		require.Equal(t, int64(1), eng.InjectedCount(), "the armed fatal engine error did not fire")
		require.ErrorIs(t, faultErr, errAdversarialFatalKV)
		require.ErrorIs(t, f.sh.UnhealthyError(), errAdversarialFatalKV, "a fatal engine read, write, or flush error must latch health")
	}
	assertAdversarialLSNOrder(t, "kv-all-points-after-follow-up", kvShardWatermarks(f.sh, f.w, f.sid))
}

// ============================================================================
// Smoke Tests: Harness 2 (Two-Replica Replay Comparison) on KV & Queue
// ============================================================================

func buildCommittedKVReplayStream(
	t *testing.T,
	shardID uint32,
	clk *sim.SimClock,
) ([]wal.Record, map[string]kvstore.Key, map[string]kvstore.Key) {
	t.Helper()
	ctx := context.Background()
	primary, primaryWAL, _ := openAdversarialKVShard(t, shardID, 50_001, clk, 16<<20, false, false, "", 0)
	primary.Unfence(1)

	valKeys := make(map[string]kvstore.Key, 4)
	for i := range 4 {
		name := fmt.Sprintf("v-%d", i)
		valKeys[name] = makeKVTestKey("replay", name)
	}
	listKeys := make(map[string]kvstore.Key, 2)
	for i := range 2 {
		name := fmt.Sprintf("l-%d", i)
		k, err := kvstore.NewKey([32]byte{1, 2, 3, 4}, kvstore.KindList, "replay", name)
		require.NoError(t, err)
		listKeys[name] = k
	}

	// 1. Initial puts (32 KiB each so tight-budget replicas hit ErrOverlayFull).
	for i := range 4 {
		k := valKeys[fmt.Sprintf("v-%d", i)]
		_, err := primary.Table().Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: makeDeterministicVal(32<<10, byte(i+1)),
		})
		require.NoError(t, err)
	}
	// 2. Overwrite v-1 and delete v-2.
	_, err := primary.Table().Set(ctx, kvstore.SetReq{
		Key:   valKeys["v-1"],
		Value: makeDeterministicVal(32<<10, 99),
	})
	require.NoError(t, err)
	require.NoError(t, primary.Table().Delete(ctx, kvstore.DeleteReq{Key: valKeys["v-2"]}))

	// 3. List pushes (including overwrite by ID).
	for i := range 4 {
		_, err := primary.Table().Push(ctx, kvstore.PushReq{
			Key: listKeys[fmt.Sprintf("l-%d", i%2)],
			Item: kvstore.Item{
				ID:    fmt.Sprintf("item-%d", i%3),
				Value: makeDeterministicVal(16<<10, byte(50+i)),
			},
			Overwrite: true,
		})
		require.NoError(t, err)
	}

	recs := collectShardWALRecords(t, primaryWAL, shardID, 1)
	require.GreaterOrEqual(t, len(recs), 10)
	return recs, valKeys, listKeys
}

func TestAdversarialTwoReplicaReplayKV(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	const shardID uint32 = 501
	recs, valKeys, listKeys := buildCommittedKVReplayStream(t, shardID, clk)

	makeKVReplica := func(
		t *testing.T,
		name string,
		seed uint64,
		overlayBytes int64,
		failPerLSN int,
	) twoReplicaReplayReplica {
		sh, w, snap := openAdversarialKVShard(t, shardID, seed, clk, overlayBytes, true, true, "", failPerLSN)
		sh.UnfenceFollower(1)
		fol := NewFollower(shardID, sh, clk)
		fol.SetWAL(w)

		return twoReplicaReplayReplica{
			Name: name,
			FeedBatch: func(_ context.Context, batch []wal.Record, leaderCommitted uint64) (replayAckOutcome, error) {
				return feedFollowerBatch(fol, shardID, batch, recs, leaderCommitted, func() (uint64, uint64) {
					_, stDur, _, stHash := sh.WALState()
					return stDur, stHash
				})
			},
			DrainApply: func(_ context.Context, targetLSN uint64) error {
				if targetLSN == 0 {
					return nil
				}
				if err := w.PersistCommittedLSN(shardID, targetLSN); err != nil {
					return err
				}
				return sh.ApplyPersisted(targetLSN)
			},
			Watermarks: func() adversarialWatermarks {
				return kvShardWatermarks(sh, w, shardID)
			},
			HealthErr: func() error {
				return sh.UnhealthyError()
			},
			InjectedFaults: func() int64 {
				if eng := snap.CurrentEngine(); eng != nil {
					return eng.InjectedCount()
				}
				return 0
			},
			Snapshot: func(ctx context.Context) (any, error) {
				return captureKVLogicalSnapshot(ctx, sh, valKeys, listKeys)
			},
		}
	}

	modes := []replayFaultMode{
		replayFaultTransientApply,
		replayFaultBudgetPause,
		replayFaultPartialApply,
	}
	for _, mode := range modes {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			res := runTwoReplicaReplayComparison(t, twoReplicaReplaySpec{
				Name:      "kv-replay-" + mode.String(),
				Records:   recs,
				FaultMode: mode,
				Seed:      50_000 + uint64(mode),
				NewCleanReplica: func(t *testing.T) twoReplicaReplayReplica {
					return makeKVReplica(t, "kv-clean", 51_000+uint64(mode), 16<<20, 0)
				},
				NewFaultReplica: func(t *testing.T, rng *sim.Rand, m replayFaultMode) twoReplicaReplayReplica {
					switch m {
					case replayFaultTransientApply:
						return makeKVReplica(t, "kv-fault-transient", rng.Uint64(), 16<<20, 2)
					case replayFaultBudgetPause:
						// 48 KiB overlay forces ErrOverlayFull across 32 KiB values.
						return makeKVReplica(t, "kv-fault-budget", rng.Uint64(), 48<<10, 0)
					case replayFaultPartialApply:
						return makeKVReplica(t, "kv-fault-partial", rng.Uint64(), 16<<20, 1)
					default:
						return makeKVReplica(t, "kv-fault", rng.Uint64(), 16<<20, 0)
					}
				},
				AssertEqual: func(t testing.TB, cleanState, faultState any) {
					require.Equal(t, cleanState, faultState, "KV logical state diverged between clean and faulted replicas")
				},
			})
			finalSnap, ok := res.FinalCleanState.(kvLogicalSnapshot)
			require.True(t, ok, "expected kvLogicalSnapshot")
			for name := range listKeys {
				require.NotEmpty(t, finalSnap.Lists[name],
					"kv %s: list key %q must have non-empty items captured by Peek(NoMaxSeq)", mode, name)
			}
			t.Logf("kv %s: applied=%d comparedLSNs=%d comparedAcks=%d feedRetries=%d drainRetries=%d injectedFaults=%d",
				mode, res.RecordsApplied, res.ComparedLSNs, res.ComparedAcks, res.FaultFeedRetries, res.FaultDrainRetries, res.InjectedFaults)
		})
	}
}

func buildCommittedQueueReplayStream(
	t *testing.T,
	shardID uint32,
	clk *sim.SimClock,
) ([]wal.Record, []stqueue.PointerKey, []string) {
	t.Helper()
	ctx := context.Background()
	primary, primaryWAL, _ := openTestQueueShard(t, clk, shardID, 60_001, false, func(c *QueueShardConfig) {
		c.StartFenced = false
		c.CommitTracking = false
		c.AutoPersist = true
	})
	primary.Unfence(1)

	ptrs := []stqueue.PointerKey{
		queueTestPtr(10, 100, 1),
		queueTestPtr(10, 100, 2),
	}
	var itemIDs []string
	// Enqueue 12 items with 1 KiB payloads across 2 pointers.
	for i := range 12 {
		id := fmt.Sprintf("q-rep-%02d", i)
		itemIDs = append(itemIDs, id)
		var gid [16]byte
		binary.LittleEndian.PutUint64(gid[:8], uint64(i%3+1))
		gid[15] = 0x77
		_, err := primary.Table().Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrs[i%len(ptrs)],
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    clk.NowMS() + int64(i),
			Payload: makeDeterministicVal(1024, byte(i+1)),
		})
		require.NoError(t, err)
	}

	// Advance clock so all items are due, then claim and ack 2 items to exercise
	// multi-op deterministic replay (enqueue + claim + ack).
	clk.Advance(50 * time.Millisecond)
	claimResp, err := primary.Table().ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptrs[0],
		MaxItems:   2,
		LeaseTTLMS: 60_000,
		ClientID:   "replay-worker",
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, 2)

	require.NoError(t, primary.Table().AckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: claimResp.Items[0].ItemIDHash,
		LeaseToken: claimResp.Items[0].LeaseToken,
		ClientID:   "replay-worker",
	}))

	recs := collectShardWALRecords(t, primaryWAL, shardID, 1)
	require.GreaterOrEqual(t, len(recs), 12)
	return recs, ptrs, itemIDs
}

// adversarialQueueColdIndex wraps a queueengine.ColdIndex to inject transient
// ErrColdIndexDraining read faults during WAL apply so two-replica replay tests
// verify retry/convergence without latching fatal shard health.
type adversarialQueueColdIndex struct {
	queueengine.ColdIndex

	armed          atomic.Bool
	mu             sync.Mutex
	failPerItemKey int
	failuresByKey  map[stqueue.ItemKey]int
	injectedCount  atomic.Int64
}

func newAdversarialQueueColdIndex(inner queueengine.ColdIndex, failPerItemKey int) *adversarialQueueColdIndex {
	c := &adversarialQueueColdIndex{
		ColdIndex:      inner,
		failPerItemKey: failPerItemKey,
		failuresByKey:  make(map[stqueue.ItemKey]int),
	}
	c.armed.Store(failPerItemKey > 0)
	return c
}

func (c *adversarialQueueColdIndex) InjectedCount() int64 {
	return c.injectedCount.Load()
}

func (c *adversarialQueueColdIndex) GetItem(
	itemKey stqueue.ItemKey,
	maxValidEpoch uint64,
	aborted []queueengine.EpochRange,
) (queueengine.ColdIndexEntry, bool, error) {
	if c.armed.Load() && c.failPerItemKey > 0 {
		c.mu.Lock()
		rem, seen := c.failuresByKey[itemKey]
		if !seen {
			rem = c.failPerItemKey
		}
		if rem > 0 {
			c.failuresByKey[itemKey] = rem - 1
			c.mu.Unlock()
			c.injectedCount.Add(1)
			return queueengine.ColdIndexEntry{}, false, errAdversarialTransientQueueColdIdx
		}
		c.mu.Unlock()
	}
	return c.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

type queueReplayTelemetry struct {
	pressureHits  func() int64
	coldItems     func() int64
	coldIdxFaults func() int64
}

func TestAdversarialTwoReplicaReplayQueue(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	const shardID uint32 = 601
	recs, ptrs, itemIDs := buildCommittedQueueReplayStream(t, shardID, clk)

	makeQueueReplica := func(
		t *testing.T,
		name string,
		seed uint64,
		overlayBytes int64,
		arenaMaxBytes int64,
		deferApply bool,
		failColdIdxPerKey int,
	) (twoReplicaReplayReplica, queueReplayTelemetry) {
		var (
			pressureHits atomic.Int64
			advColdIdx   *adversarialQueueColdIndex
		)
		sh, w, _ := openTestQueueShard(t, clk, shardID, seed, false, func(c *QueueShardConfig) {
			c.StartFenced = true
			c.CommitTracking = true
			c.DeferApply = deferApply
			if overlayBytes > 0 {
				c.OverlayBytes = overlayBytes
			}
			if arenaMaxBytes > 0 {
				c.ArenaMaxBytes = arenaMaxBytes
				c.MaxHotDRAMBytes = arenaMaxBytes
				c.AllowZeroMinKHot = true
				c.MinKHot = 0
				c.MaxKHot = 2
			}
			if failColdIdxPerKey > 0 {
				advColdIdx = newAdversarialQueueColdIndex(c.ColdIndex, failColdIdxPerKey)
				c.ColdIndex = advColdIdx
			}
			c.OnOverlayPressure = func() {
				pressureHits.Add(1)
			}
		})
		sh.UnfenceFollower(1)
		fol := NewFollower(shardID, sh, clk)
		fol.SetWAL(w)

		tel := queueReplayTelemetry{
			pressureHits: func() int64 {
				return pressureHits.Load()
			},
			coldItems: func() int64 {
				return sh.Table().Stats().ColdItemCount
			},
			coldIdxFaults: func() int64 {
				if advColdIdx == nil {
					return 0
				}
				return advColdIdx.InjectedCount()
			},
		}

		rep := twoReplicaReplayReplica{
			Name: name,
			FeedBatch: func(_ context.Context, batch []wal.Record, leaderCommitted uint64) (replayAckOutcome, error) {
				return feedFollowerBatch(fol, shardID, batch, recs, leaderCommitted, func() (uint64, uint64) {
					_, stDur, _, stHash := sh.WALState()
					return stDur, stHash
				})
			},
			DrainApply: func(ctx context.Context, _ uint64) error {
				return sh.FlushPendingReplicatedContext(ctx)
			},
			Watermarks: func() adversarialWatermarks {
				return queueShardWatermarks(sh, w, shardID)
			},
			HealthErr: func() error {
				return sh.UnhealthyError()
			},
			InjectedFaults: func() int64 {
				var total int64
				if advColdIdx != nil {
					total += advColdIdx.InjectedCount()
				}
				total += pressureHits.Load()
				return total
			},
			Snapshot: func(ctx context.Context) (any, error) {
				if advColdIdx != nil {
					wasArmed := advColdIdx.armed.Swap(false)
					defer advColdIdx.armed.Store(wasArmed)
				}
				return captureQueueLogicalSnapshot(ctx, sh, ptrs, itemIDs)
			},
		}
		return rep, tel
	}

	modes := []replayFaultMode{
		replayFaultTransientApply,
		replayFaultBudgetPause,
		replayFaultPartialApply,
	}
	for _, mode := range modes {
		mode := mode
		t.Run(mode.String(), func(t *testing.T) {
			var faultTel queueReplayTelemetry
			res := runTwoReplicaReplayComparison(t, twoReplicaReplaySpec{
				Name:      "queue-replay-" + mode.String(),
				Records:   recs,
				FaultMode: mode,
				Seed:      60_000 + uint64(mode),
				NewCleanReplica: func(t *testing.T) twoReplicaReplayReplica {
					rep, _ := makeQueueReplica(t, "queue-clean", 61_000+uint64(mode), 16<<20, 0, false, 0)
					return rep
				},
				NewFaultReplica: func(t *testing.T, rng *sim.Rand, m replayFaultMode) twoReplicaReplayReplica {
					var rep twoReplicaReplayReplica
					switch m {
					case replayFaultTransientApply:
						// Tight 8 KiB arena spills early items to ColdIndex so
						// subsequent Enqueue/Claim/Ack applies query ColdIndex
						// and hit injected transient ErrColdIndexDraining faults
						// (6 per key exercises both internal drain retries and
						// external DrainApply retries).
						rep, faultTel = makeQueueReplica(t, "queue-fault-transient", rng.Uint64(), 16<<20, 8<<10, true, 6)
					case replayFaultBudgetPause:
						// 6 KiB overlay with DeferApply admits ~2 items of
						// 1 KiB payload before returning ErrOverlayFull until
						// FlushPendingReplicated drains, while still fitting a
						// single 2-item ClaimBatch record after drain.
						rep, faultTel = makeQueueReplica(t, "queue-fault-budget", rng.Uint64(), 6<<10, 0, true, 0)
					case replayFaultPartialApply:
						// Tight 8 KiB arena with multi-record staggered chunks
						// forces ErrArenaFull cold spills alongside transient
						// ColdIndex faults mid-chunk so DrainApply experiences
						// real partial-apply pauses and external retries before
						// converging to the clean replica.
						rep, faultTel = makeQueueReplica(t, "queue-fault-arena-partial", rng.Uint64(), 16<<20, 8<<10, true, 6)
					default:
						rep, faultTel = makeQueueReplica(t, "queue-fault", rng.Uint64(), 16<<20, 0, true, 0)
					}
					return rep
				},
				AssertEqual: func(t testing.TB, cleanState, faultState any) {
					require.Equal(t, cleanState, faultState, "Queue logical state diverged between clean and faulted replicas")
				},
			})
			switch mode {
			case replayFaultTransientApply:
				require.Greater(t, faultTel.coldIdxFaults(), int64(0), "transient_apply must trigger at least one injected ColdIndex fault")
				require.Greater(t, res.FaultDrainRetries, 0, "transient_apply must observe real external DrainApply retries")
			case replayFaultBudgetPause:
				require.Greater(t, faultTel.pressureHits(), int64(0), "budget_pause must trigger overlay pressure")
				require.Greater(t, res.FaultFeedRetries, 0, "budget_pause must observe real FeedBatch retries")
			case replayFaultPartialApply:
				require.Greater(t, res.InjectedFaults, int64(0), "partial_apply must trigger injected partial-apply faults")
				require.Greater(t, faultTel.coldItems(), int64(0), "partial_apply must spill items to cold storage")
				require.Greater(t, res.FaultDrainRetries, 0, "partial_apply must observe real external DrainApply retries")
			}
			t.Logf("queue %s: applied=%d comparedLSNs=%d comparedAcks=%d feedRetries=%d drainRetries=%d injectedFaults=%d pressureHits=%d coldItems=%d coldIdxFaults=%d",
				mode, res.RecordsApplied, res.ComparedLSNs, res.ComparedAcks, res.FaultFeedRetries, res.FaultDrainRetries, res.InjectedFaults,
				faultTel.pressureHits(), faultTel.coldItems(), faultTel.coldIdxFaults())
		})
	}
}
