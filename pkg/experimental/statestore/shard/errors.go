package shard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ErrorClass classifies every error observed by the shard runtime so one
// function (Classify) decides whether to latch health, retry, return to the
// caller, or handle as runtime lifecycle control flow.
type ErrorClass uint8

const (
	// ClassNone indicates nil or an unclassified error (callers apply the
	// operation-specific default via ClassifyEngineOp or ClassifyRead).
	ClassNone ErrorClass = iota
	// ClassFatalStorage indicates unrecoverable storage/WAL corruption or I/O
	// failure: latch UnhealthyError immediately, stop apply/checkpoint/reclaim,
	// never retry, never wrap as transient.
	ClassFatalStorage
	// ClassTransient indicates temporary pressure or contention (e.g. arena full,
	// overlay full, draining cold index, context cancellation): bounded retry,
	// never latch health.
	ClassTransient
	// ClassCallerValidation indicates an invalid caller request or deterministic
	// logical rejection: return to the caller, never latch health, never retry.
	ClassCallerValidation
	// ClassRuntimeControl indicates shard lifecycle or role control flow (fenced,
	// not primary, closed, needs catchup, outcome unknown): never latch health or
	// classify as an engine storage error.
	ClassRuntimeControl
)

// String returns the human-readable name of c.
func (c ErrorClass) String() string {
	switch c {
	case ClassNone:
		return "None"
	case ClassFatalStorage:
		return "FatalStorage"
	case ClassTransient:
		return "Transient"
	case ClassCallerValidation:
		return "CallerValidation"
	case ClassRuntimeControl:
		return "RuntimeControl"
	default:
		return fmt.Sprintf("ErrorClass(%d)", uint8(c))
	}
}

// Classifier is implemented by error types that declare their own ErrorClass.
type Classifier interface {
	ShardErrorClass() ErrorClass
}

// ClassifiedError wraps an error with an explicit ErrorClass while preserving
// errors.Is / errors.As unwrapping.
type ClassifiedError struct {
	Class ErrorClass
	Err   error
}

// Error implements error.
func (e *ClassifiedError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *ClassifiedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ShardErrorClass implements Classifier.
func (e *ClassifiedError) ShardErrorClass() ErrorClass {
	if e == nil {
		return ClassNone
	}
	return e.Class
}

// WrapClass attaches class to err. Returns nil when err is nil.
func WrapClass(class ErrorClass, err error) error {
	if err == nil {
		return nil
	}
	return &ClassifiedError{
		Class: class,
		Err:   err,
	}
}

// Shared runtime lifecycle and storage errors.
var (
	// ErrFenced indicates the shard is fenced against primary writes or reads.
	ErrFenced = errors.New("statestore/shard: fenced")
	// ErrNotPrimary indicates the replica is not the active primary for the shard.
	ErrNotPrimary = errors.New("statestore/shard: not primary")
	// ErrNeedsCatchup indicates local state is incomplete and requires snapshot catchup.
	ErrNeedsCatchup = errors.New("statestore/shard: needs catchup")
	// ErrClosed indicates the shard runtime has been closed.
	ErrClosed = errors.New("statestore/shard: closed")
	// ErrMutationOutcomeUnknown indicates an error occurred after staging a
	// mutation into the WAL, so callers must not blindly retry non-idempotent ops.
	ErrMutationOutcomeUnknown = errors.New("statestore/shard: mutation outcome unknown")
	// ErrMissingWALPrefix indicates the retained WAL no longer covers K+1.
	ErrMissingWALPrefix = errors.New("statestore/shard: missing WAL prefix")
	// ErrWALBehindEngine indicates durable engine state exceeds the WAL durable tip.
	ErrWALBehindEngine = errors.New("statestore/shard: WAL behind engine")
	// ErrInstallMarkerIndeterminate indicates install marker state could not be
	// verified or cleaned up safely on disk.
	ErrInstallMarkerIndeterminate = errors.New("statestore/shard: install marker indeterminate")
	// ErrWALHalted aliases wal.ErrWALHalted so callers can match either sentinel.
	ErrWALHalted = wal.ErrWALHalted
)

// OverloadReason identifies the specific resource or backpressure boundary that
// triggered a retryable OverloadError.
type OverloadReason uint8

const (
	OverloadUnknown OverloadReason = iota
	OverloadOverlayBudget
	OverloadStagedRecords
	OverloadBackpressure
	OverloadArenaMemory
	OverloadWALPending
)

// String returns the canonical wire/metric label for r.
func (r OverloadReason) String() string {
	switch r {
	case OverloadUnknown:
		return "unknown"
	case OverloadOverlayBudget:
		return "overlay_budget"
	case OverloadStagedRecords:
		return "staged_records"
	case OverloadBackpressure:
		return "backpressure"
	case OverloadArenaMemory:
		return "arena_memory"
	case OverloadWALPending:
		return "wal_pending"
	default:
		return fmt.Sprintf("overload_reason(%d)", uint8(r))
	}
}

// OverloadError is a typed retryable overload error shared by client writes and
// follower replication acks.
type OverloadError struct {
	Reason OverloadReason
	Detail string
	Err    error
}

// Error implements error.
func (e *OverloadError) Error() string {
	if e == nil {
		return ""
	}
	base := "statestore/shard: overloaded (" + e.Reason.String() + ")"
	if e.Detail != "" {
		base += ": " + e.Detail
	}
	if e.Err != nil {
		return base + ": " + e.Err.Error()
	}
	return base
}

// Unwrap returns the underlying error, if any.
func (e *OverloadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ShardErrorClass implements Classifier; overload errors are always transient.
func (e *OverloadError) ShardErrorClass() ErrorClass {
	return ClassTransient
}

// IsOverload extracts an *OverloadError from err's unwrap chain.
func IsOverload(err error) (*OverloadError, bool) {
	var oe *OverloadError
	if errors.As(err, &oe) {
		return oe, true
	}
	return nil, false
}

// ErrorClassifierFunc maps an error to its ErrorClass, returning (class, true)
// if recognized or (ClassNone, false) otherwise.
type ErrorClassifierFunc func(error) (ErrorClass, bool)

var (
	regClassifiersMu sync.Mutex
	regClassifiers   atomic.Pointer[[]ErrorClassifierFunc]
)

// RegisterErrorClassifier appends fn to the process-wide classifier registry so
// engine packages can register their exported Err* sentinels without creating
// import cycles with package shard.
func RegisterErrorClassifier(fn ErrorClassifierFunc) {
	if fn == nil {
		return
	}
	regClassifiersMu.Lock()
	defer regClassifiersMu.Unlock()
	var prev []ErrorClassifierFunc
	if p := regClassifiers.Load(); p != nil {
		prev = *p
	}
	next := make([]ErrorClassifierFunc, len(prev)+1)
	copy(next, prev)
	next[len(prev)] = fn
	regClassifiers.Store(&next)
}

// Classify maps err to its ErrorClass without applying an operation-specific
// fallback default. Unrecognized non-nil errors return ClassNone.
func Classify(err error) ErrorClass {
	return classify(err, nil)
}

// ClassifyEngineOp classifies an error returned from Apply, Checkpoint, or
// Recover. Per shard/doc.go, any unrecognized error defaults to
// ClassFatalStorage because silently skipping a committed record diverges
// replicas.
func ClassifyEngineOp(eng Engine, err error) ErrorClass {
	if err == nil {
		return ClassNone
	}
	if c := classify(err, eng); c != ClassNone {
		return c
	}
	return ClassFatalStorage
}

// ClassifyRead classifies an error returned from a read path. Per shard/doc.go,
// any unrecognized error defaults to ClassCallerValidation so a read never
// latches health unless the error is explicitly fatal storage.
func ClassifyRead(eng Engine, err error) ErrorClass {
	if err == nil {
		return ClassNone
	}
	if c := classify(err, eng); c != ClassNone {
		return c
	}
	return ClassCallerValidation
}

func classify(err error, eng Engine) ErrorClass {
	if err == nil {
		return ClassNone
	}

	// Built-in fatal storage errors are checked first so a fatal storage error
	// can never be accidentally downgraded to transient by an outer wrapper.
	if isBuiltinFatalStorage(err) {
		return ClassFatalStorage
	}

	var classifier Classifier
	if errors.As(err, &classifier) && classifier != nil {
		if c := classifier.ShardErrorClass(); c != ClassNone {
			return c
		}
	}

	if isBuiltinRuntimeControl(err) {
		return ClassRuntimeControl
	}
	if isBuiltinWALValidation(err) {
		return ClassCallerValidation
	}

	if eng != nil {
		if c, ok := eng.ClassifyError(err); ok && c != ClassNone {
			return c
		}
	}

	if p := regClassifiers.Load(); p != nil {
		for _, fn := range *p {
			if c, ok := fn(err); ok && c != ClassNone {
				return c
			}
		}
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ClassTransient
	}

	return ClassNone
}

func isBuiltinFatalStorage(err error) bool {
	return errors.Is(err, wal.ErrWALHalted) ||
		errors.Is(err, wal.ErrCorruptSegment) ||
		errors.Is(err, wal.ErrCorruptBatch) ||
		errors.Is(err, ErrInstallMarkerIndeterminate) ||
		errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EROFS)
}

func isBuiltinRuntimeControl(err error) bool {
	return errors.Is(err, ErrFenced) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrNeedsCatchup) ||
		errors.Is(err, ErrClosed) ||
		errors.Is(err, ErrMutationOutcomeUnknown) ||
		errors.Is(err, ErrMissingWALPrefix) ||
		errors.Is(err, ErrWALBehindEngine) ||
		errors.Is(err, wal.ErrWALClosed) ||
		errors.Is(err, wal.ErrStaleTerm)
}

func isBuiltinWALValidation(err error) bool {
	return errors.Is(err, wal.ErrInvalidRecord) ||
		errors.Is(err, wal.ErrNonMonotonicLSN) ||
		errors.Is(err, wal.ErrPrefixHashMismatch) ||
		errors.Is(err, wal.ErrInvalidTermBarrier) ||
		errors.Is(err, wal.ErrTruncateBelowCommitted)
}
