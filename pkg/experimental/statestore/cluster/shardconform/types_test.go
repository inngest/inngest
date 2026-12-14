package shardconform_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// EngineKind identifies one of the four replicated storage engine families.
type EngineKind string

const (
	EngineRun   EngineKind = "run"
	EngineIdem  EngineKind = "idem"
	EngineKV    EngineKind = "kv"
	EngineQueue EngineKind = "queue"
)

// ReplicaRole identifies whether a replica is operating as primary or follower.
type ReplicaRole string

const (
	RolePrimary  ReplicaRole = "primary"
	RoleFollower ReplicaRole = "follower"
)

// ShardStore is the structural mirror of cluster.shardStore (cluster/replica.go).
// All four shard engines (*engine.Engine, *cluster.IdemStore, *cluster.KVShard,
// *cluster.QueueShard) satisfy it via Go structural typing.
type ShardStore interface {
	ApplyReplicated(recs []wal.Record) error
	ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error
	FlushPendingReplicated() error
	TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error
	WALState() (term, durableLSN, stagedLSN, prefixHash uint64)
	AppliedLSN() uint64
	CommittedLSN() uint64
	SetCommittedLSN(lsn uint64)

	EnableCommitTracking(enabled bool)
	SetReadCommitWaiter(fn engine.ReadCommitWaiter)

	Fence() (term, lastLSN, prefixHash uint64, err error)
	Unfence(newTerm uint64)
	UnfenceFollower(newTerm uint64)
	IsFenced() bool
	FlushWAL() error
	AppendTermBarrier(term uint64) (uint64, error)
	TruncateWAL(targetTerm, targetLSN, targetHash uint64) error
	SetTerm(term uint64)
	Term() uint64
	SetReplicationHook(hook engine.ReplicationHook)
	RebuildFromWAL(maxLSN uint64) error
}

// HealthCheckStore is the structural mirror of cluster.healthCheckStore.
type HealthCheckStore interface {
	UnhealthyError() error
}

// Watermarks captures the shard's nine contract LSN watermarks (shard/doc.go).
type Watermarks struct {
	S uint64 // Staged: highest LSN assigned by WAL
	D uint64 // Durable: highest LSN in a local fsync
	Q uint64 // Quorum commit (primary replicator, when HasQ is true)
	C uint64 // Committed: commit point held by the store
	A uint64 // Applied: highest LSN for which engine apply completed
	P uint64 // Persisted: highest committed LSN durable in WAL/wal.ckpt
	K uint64 // Checkpoint: engine state outside WAL complete up to K (when HasK is true)
	R uint64 // Replay start: durable WAL checkpoint in wal.ckpt
	F uint64 // Reclaim floor: in-memory coordinator safe LSN (when HasF is true)

	HasQ bool
	HasK bool
	HasF bool
}

func (w Watermarks) String() string {
	return fmt.Sprintf("K=%d(has=%v) P=%d C=%d A=%d D=%d S=%d R=%d F=%d(has=%v) Q=%d(has=%v)",
		w.K, w.HasK, w.P, w.C, w.A, w.D, w.S, w.R, w.F, w.HasF, w.Q, w.HasQ)
}

// CheckLSNOrder validates the permitted LSN watermark relationships from
// shard/doc.go:
//
//	K <= P <= C <= D <= S   (and on primary with Q: C <= Q <= D)
//	K <= A <= C
//	R <= K + 1 and F <= K + 1
//	KV: A <= P
//
// It returns a slice of violation descriptions (empty when compliant).
func (w Watermarks) CheckLSNOrder(kind EngineKind, role ReplicaRole) []string {
	var violations []string
	if w.D > w.S {
		violations = append(violations, fmt.Sprintf("D(%d) > S(%d)", w.D, w.S))
	}
	if w.C > w.D {
		violations = append(violations, fmt.Sprintf("C(%d) > D(%d)", w.C, w.D))
	}
	if w.P > w.C {
		// Persisted commit in WAL is durable and may lag behind C, never exceed C
		// once C is initialized from recovery/commit advancement.
		violations = append(violations, fmt.Sprintf("P(%d) > C(%d)", w.P, w.C))
	}
	if w.A > w.C {
		violations = append(violations, fmt.Sprintf("A(%d) > C(%d)", w.A, w.C))
	}
	if w.HasQ && role == RolePrimary {
		if w.C > w.Q {
			violations = append(violations, fmt.Sprintf("C(%d) > Q(%d)", w.C, w.Q))
		}
		if w.Q > w.D {
			violations = append(violations, fmt.Sprintf("Q(%d) > D(%d)", w.Q, w.D))
		}
	}
	if w.HasK {
		if w.K > w.P {
			violations = append(violations, fmt.Sprintf("K(%d) > P(%d)", w.K, w.P))
		}
		if w.K > w.A {
			violations = append(violations, fmt.Sprintf("K(%d) > A(%d)", w.K, w.A))
		}
		if w.R > w.K+1 {
			violations = append(violations, fmt.Sprintf("R(%d) > K(%d)+1", w.R, w.K))
		}
		if w.HasF && w.F > w.K+1 {
			violations = append(violations, fmt.Sprintf("F(%d) > K(%d)+1", w.F, w.K))
		}
	}
	if kind == EngineKV && w.A > w.P {
		violations = append(violations, fmt.Sprintf("KV A(%d) > P(%d)", w.A, w.P))
	}
	return violations
}

// violationCode classifies the exact contract assertion violated by a known
// pre-refactor engine defect. ExpectedFailure entries MUST match an exact
// violationCode (and optional ExpectedSubstring); untyped errors, setup errors,
// or mismatched codes are NEVER absorbed as expected failures.
type violationCode string

const (
	ViolPrimaryApplyBeforeCommit         violationCode = "primary_apply_before_commit"
	ViolMissingHealthAPI                 violationCode = "missing_health_api"
	ViolFaultInjectionUnsupported        violationCode = "fault_injection_unsupported"
	ViolFatalDidNotLatchHealth           violationCode = "fatal_did_not_latch_health"
	ViolLatchClearedOnRetry              violationCode = "latch_cleared_on_retry"
	ViolFatalDidNotStopApply             violationCode = "fatal_did_not_stop_apply"
	ViolFatalDidNotStopCheckpoint        violationCode = "fatal_did_not_stop_checkpoint"
	ViolFatalDidNotStopReclaim           violationCode = "fatal_did_not_stop_reclaim"
	ViolNonFatalLatchedHealth            violationCode = "non_fatal_latched_health"
	ViolValidationRetriedAsTransient     violationCode = "validation_retried_as_transient"
	ViolTransientBecameFatalAfterRetries violationCode = "transient_became_fatal_after_retries"
	ViolFatalRetried                     violationCode = "fatal_retried"
	ViolTransientRetryUnbounded          violationCode = "transient_retry_unbounded"
	ViolTransientNotRetried              violationCode = "transient_not_retried"
	ViolFenceLostStagedRecord            violationCode = "fence_lost_staged_record"
)

// contractViolation is a typed error emitted strictly at contract assertion
// points (never for fixture/setup errors).
type contractViolation struct {
	Code   violationCode
	Detail string
	Err    error
}

func (v *contractViolation) Error() string {
	if v.Err != nil {
		return fmt.Sprintf("[%s] %s: %v", v.Code, v.Detail, v.Err)
	}
	return fmt.Sprintf("[%s] %s", v.Code, v.Detail)
}

func (v *contractViolation) Unwrap() error {
	return v.Err
}

func newViolation(code violationCode, format string, args ...any) error {
	return &contractViolation{
		Code:   code,
		Detail: fmt.Sprintf(format, args...),
	}
}

func newViolationWrap(code violationCode, err error, format string, args ...any) error {
	return &contractViolation{
		Code:   code,
		Detail: fmt.Sprintf(format, args...),
		Err:    err,
	}
}

// ExpectedFailure documents a known pre-refactor contract violation tracked by
// the conformance suite. An expected failure that starts passing, fails with
// an untyped/setup error, or fails with a different violationCode MUST fail the
// test loudly.
type ExpectedFailure struct {
	Stage              string        // Plan stage that removes this expected failure (e.g. "Stage 2.6a", "Stage 4.4", "Stage 5.6")
	ExpectedCode       violationCode // Required exact typed violationCode that must be observed
	ExpectedSubstring  string        // Optional substring that must appear in the violation message
	Reason             string        // Concise description of the current behavior violating the contract
	ProgressAfterFatal fatalProgress
}

// evalExpectation evaluates the strict typed xfail contract and returns a
// non-empty failMsg if the test must fail (unexpected pass, unexpected failure,
// untyped/setup error, mismatched violationCode, or missing expected substring).
func evalExpectation(xfails map[string]ExpectedFailure, id string, checkErr error) (failMsg string, xfailLog string) {
	xf, expected := xfails[id]
	if !expected {
		if checkErr != nil {
			return fmt.Sprintf("[%s] unexpected failure: %v", id, checkErr), ""
		}
		return "", ""
	}
	if xf.ExpectedCode == "" {
		return fmt.Sprintf("MISCONFIGURED XFAIL [%s]: ExpectedCode must be non-empty", id), ""
	}
	if checkErr == nil {
		return fmt.Sprintf("UNEXPECTED PASS: expected failure %q (code=%s, scheduled for removal in %s: %s) now passes; delete it from the expected-failure table",
			id, xf.ExpectedCode, xf.Stage, xf.Reason), ""
	}
	viol, ok := checkErr.(*contractViolation)
	if !ok {
		return fmt.Sprintf("MISMATCHED FAILURE [%s]: expected typed violation %q, got untyped error (setup/fixture/unrelated errors cannot be absorbed by xfail): %v",
			id, xf.ExpectedCode, checkErr), ""
	}
	if viol.Code != xf.ExpectedCode {
		return fmt.Sprintf("MISMATCHED VIOLATION CODE [%s]: expected %q, got %q (observed: %v)",
			id, xf.ExpectedCode, viol.Code, checkErr), ""
	}
	if xf.ExpectedSubstring != "" && !strings.Contains(viol.Error(), xf.ExpectedSubstring) {
		return fmt.Sprintf("MISMATCHED VIOLATION DETAIL [%s]: expected substring %q in %q",
			id, xf.ExpectedSubstring, viol.Error()), ""
	}
	return "", fmt.Sprintf("EXPECTED FAILURE [%s] (code=%s, removed in %s): %s | observed: %v",
		id, viol.Code, xf.Stage, xf.Reason, checkErr)
}

// checkExpectation enforces the strict typed xfail contract:
//   - If id is NOT in xfails: err must be nil, otherwise t.Fatal.
//   - If id IS in xfails: err must be a *contractViolation matching ExpectedCode
//     (and ExpectedSubstring when set); nil, untyped errors, or mismatched codes
//     always fail loudly.
func checkExpectation(t *testing.T, xfails map[string]ExpectedFailure, id string, err error) {
	t.Helper()
	failMsg, xfailLog := evalExpectation(xfails, id, err)
	if failMsg != "" {
		t.Fatal(failMsg)
	}
	if xfailLog != "" {
		t.Log(xfailLog)
	}
}

// FaultClass represents the three error classes in the shard runtime contract
// (docs/plans/011-statestore-shard-runtime.md "Error classes").
type FaultClass string

const (
	FaultFatalStorage     FaultClass = "FatalStorage"
	FaultTransient        FaultClass = "Transient"
	FaultCallerValidation FaultClass = "CallerValidation"
)

// FaultPath represents the four engine paths in the 12-cell error class matrix.
type FaultPath string

const (
	PathApply      FaultPath = "Apply"
	PathRead       FaultPath = "Read"
	PathCheckpoint FaultPath = "Checkpoint"
	PathReclaim    FaultPath = "Reclaim"
)

// FaultHandle manages one armed fault injection and reports how many times the
// injected fault actually fired.
type FaultHandle struct {
	Clear func()
	Hits  func() int
}

// PutOutcome describes the client-visible outcome returned by an engine write.
type PutOutcome struct {
	Applied  bool
	LSN      uint64 // Non-zero when the engine returns the committed write LSN/version (Queue EnqueueResp.LSN, KV fresh-key Meta.Version).
	ValueLen int
	Summary  string
}

// MidBatchEffect describes one record's expected key/value effect in a 3-record
// mid-batch apply test.
type MidBatchEffect struct {
	LSN uint64
	Key string
	Val string
}

// MidBatchSpec holds the 3 WAL records and all 3 expected effects for
// TestMidBatchPartialApplyRetainsStaged.
type MidBatchSpec struct {
	Records []wal.Record
	Effects []MidBatchEffect
}

// HarnessOptions controls construction of a ShardHarness.
type HarnessOptions struct {
	ShardID        uint32
	Clock          *sim.SimClock
	Seed           uint64
	StartFenced    bool
	CommitTracking bool
}

// ShardHarness abstracts all 7 engine backends behind one uniform test driver.
// Lifecycle operations go strictly through ShardStore and FileSnapshotStore.
type ShardHarness interface {
	FactoryName() string
	EngineKind() EngineKind

	Store() ShardStore
	// FileSnapshot returns the FileSnapshotStore if supported by this backend,
	// or nil for backends that still use legacy byte snapshots (idem-mem until Stage 3.6).
	FileSnapshot() cluster.FileSnapshotStore
	WAL() *wal.WAL
	WALCoord() *wal.NodeWALCoordinator
	Clock() *sim.SimClock

	// AttachReplicator attaches (or detaches when nil) a primary *cluster.Replicator
	// so Watermarks() reports the real quorum commit watermark Q with HasQ=true.
	AttachReplicator(rep *cluster.Replicator)

	// Watermarks reads the current contract LSN watermarks for this shard.
	Watermarks() Watermarks

	// Put performs one logical key/value write on the primary store.
	Put(ctx context.Context, key, val string) error
	// PutWithOutcome performs one logical key/value write and returns the parsed
	// client-visible outcome so conformance tests can verify outcomes against
	// committed WAL records.
	PutWithOutcome(ctx context.Context, key, val string) (PutOutcome, error)
	// PutInvalid performs a mutation with an invalid argument (caller validation error).
	// When the invalid mutation targets a valid readable key (e.g. oversize body
	// or zero runID on a real key), rejectedKey names that key so the reference
	// model can verify it never becomes visible; otherwise rejectedKey is "".
	PutInvalid(ctx context.Context) (rejectedKey string, err error)
	// Read retrieves the logical value for key; returns ("", false, nil) if absent.
	Read(ctx context.Context, key string) (string, bool, error)

	// AdvanceAndApply advances committed LSN to targetLSN and drives any deferred
	// engine apply/persist path so committed records become applied.
	AdvanceAndApply(ctx context.Context, targetLSN uint64) error

	// Checkpoint runs an engine checkpoint/flush pass and returns the checkpoint LSN.
	Checkpoint(ctx context.Context) (uint64, error)
	// Reclaim runs a WAL reclaim pass on the shard.
	Reclaim(ctx context.Context) error

	// UnhealthyError returns (err, true) if the backing shard implements
	// HealthCheckStore, or (nil, false) if the shard does not yet expose a health latch.
	UnhealthyError() (error, bool)

	// PrepareForReadFault seeds a key and flushes/spills it if necessary so a
	// subsequent Read hits the backing engine/storage layer where faults can be injected.
	PrepareForReadFault(ctx context.Context, key, val string) error

	// PrepareForApplyFault prepares the shard (e.g. spilling a cold item for queue)
	// and returns a function that stages and attempts to apply one committed record
	// through the engine's apply path (returning the target LSN and any error).
	PrepareForApplyFault(ctx context.Context) (triggerApply func(ctx context.Context) (targetLSN uint64, err error), err error)

	// PrepareMidBatchApply prepares a 3-record batch where record 1 succeeds,
	// record 2 hits the injected mid-batch fault, and record 3 follows record 2.
	// Returns all 3 records and all 3 expected key/value effects.
	PrepareMidBatchApply(ctx context.Context) (MidBatchSpec, error)

	// InjectFault arms a fault of the given class on the given path.
	// count <= 0 means sticky permanent fault; count > 0 means fail next count calls.
	// Returns a FaultHandle (with Clear and Hits) and a bool indicating whether
	// fault injection on this path is supported by the engine's storage abstraction.
	InjectFault(path FaultPath, class FaultClass, count int) (handle FaultHandle, supported bool)

	// ClearAllFaults disarms every injected fault on this harness.
	ClearAllFaults()

	// SupportsMidBatchApplyFault reports whether this backend supports injecting
	// an error midway through applying a multi-record committed batch.
	SupportsMidBatchApplyFault() bool
	// InjectMidBatchApplyFault arms a fault that fails after applying failAfterRecords
	// records in a batch, returning a FaultHandle.
	InjectMidBatchApplyFault(class FaultClass, failAfterRecords int, count int) FaultHandle
	// ResetMidBatchTracking clears any recorded mid-batch applied-outcome counters
	// before starting a mid-batch test.
	ResetMidBatchTracking()
	// MidBatchAppliedLSNs returns the list of engine-applied LSNs recorded since
	// ResetMidBatchTracking (populated on engines with an intercepted apply layer,
	// e.g. KV).
	MidBatchAppliedLSNs() []uint64
	// MidBatchOverlayEmpty reports whether the deferred overlay has fully drained
	// to the backing engine (true on KV once OverlayBytes()==0, true on Queue once
	// all staged items are applied).
	MidBatchOverlayEmpty() bool

	// Close shuts down the shard store and WAL coordinator.
	Close() error
	// Reopen closes (if still open) and reopens WAL + shard store on the exact
	// same underlying storage (SimFS / PebbleFS / ColdFS).
	Reopen(ctx context.Context) error
}

// Factory constructs a fresh ShardHarness for one of the 7 engine backends.
type Factory struct {
	Name string
	Kind EngineKind
	New  func(t *testing.T, opts HarnessOptions) ShardHarness
}

// replicationHookFunc adapts a plain function to engine.ReplicationHook.
type replicationHookFunc func(ctx context.Context, rec wal.Record) error

func (f replicationHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

// cloneWALRecord deep-copies a WAL record so captured slices are never aliased
// with internal pooled buffers.
func cloneWALRecord(rec wal.Record) wal.Record {
	cp := rec
	if len(rec.Payload) > 0 {
		cp.Payload = append([]byte(nil), rec.Payload...)
	}
	return cp
}

func formatViolations(vs []string) error {
	if len(vs) == 0 {
		return nil
	}
	return fmt.Errorf("LSNOrder violated: %s", strings.Join(vs, "; "))
}
