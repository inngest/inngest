package shard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ErrorClass tells the runtime whether to retry an operation, stop the shard
// or return the error to the caller.
type ErrorClass uint8

const (
	// ClassNone leaves the default to the operation that failed.
	ClassNone ErrorClass = iota
	// ClassFatalStorage stops apply and reclaim so a damaged record cannot be
	// skipped.
	ClassFatalStorage
	// ClassTransient allows a retry without marking the shard unhealthy.
	ClassTransient
	// ClassCallerValidation returns the rejection to the caller.  repeating
	// the same request cannot fix it.
	ClassCallerValidation
	// ClassRuntimeControl covers changes in role or availability that do not
	// indicate damaged storage.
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

// WrapClass attaches class to a non-nil error.
func WrapClass(class ErrorClass, err error) error {
	if err == nil {
		return nil
	}
	return &ClassifiedError{
		Class: class,
		Err:   err,
	}
}

var (
	// ErrFenced indicates the shard is fenced against primary writes or reads.
	ErrFenced = errors.New("statestore/shard: fenced")
	// ErrNotPrimary indicates the replica is not the active primary for the shard.
	ErrNotPrimary = errors.New("statestore/shard: not primary")
	// ErrNeedsCatchup indicates local state is incomplete and requires snapshot catchup.
	ErrNeedsCatchup = errors.New("statestore/shard: needs catchup")
	// ErrClosed indicates the shard runtime has been closed.
	ErrClosed = errors.New("statestore/shard: closed")
	// ErrMutationOutcomeUnknown means the WAL can still contain the write.  a
	// retry can repeat its effects.
	ErrMutationOutcomeUnknown = errors.New("statestore/shard: mutation outcome unknown")
	// ErrMissingWALPrefix indicates the retained WAL no longer covers K+1.
	ErrMissingWALPrefix = errors.New("statestore/shard: missing WAL prefix")
	// ErrWALBehindEngine indicates durable engine state exceeds the WAL durable tip.
	ErrWALBehindEngine = errors.New("statestore/shard: WAL behind engine")
	// ErrSuffixAlreadyApplied means the primary applied records past the cut
	// to hot slabs.  call TruncateWAL and RebuildFromWAL to undo those writes.
	ErrSuffixAlreadyApplied = errors.New("statestore/shard: suffix already applied")
	// ErrInstallMarkerIndeterminate aliases installmarker.ErrIndeterminate so
	// callers across packages share one sentinel.  keep the shard fenced and
	// retain its WAL records.
	ErrInstallMarkerIndeterminate = installmarker.ErrIndeterminate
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
	OverloadDiskFull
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
	case OverloadDiskFull:
		return "disk_full"
	default:
		return fmt.Sprintf("overload_reason(%d)", uint8(r))
	}
}

var (
	errOverloadDiskFull   = &OverloadError{Reason: OverloadDiskFull, Detail: "node disk headroom below reserve"}
	errOverloadWALPending = &OverloadError{Reason: OverloadWALPending, Detail: "wal pending bytes exceeded limit"}
)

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

// ShardErrorClass allows a retry when the shard has capacity again.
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

// RegisterErrorClassifier lets an engine identify its errors without an import
// cycle between the engine and shard packages.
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

// Classify returns ClassNone for errors it does not recognize.  use
// ClassifyEngineOp or ClassifyRead to apply the default for the operation.
func Classify(err error) ErrorClass {
	return classify(err, nil)
}

// ClassifyEngineOp treats unknown errors as fatal.  skipping a committed
// record makes replicas disagree.
func ClassifyEngineOp(eng Engine, err error) ErrorClass {
	if err == nil {
		return ClassNone
	}
	if c := classify(err, eng); c != ClassNone {
		return c
	}
	return ClassFatalStorage
}

// ClassifyRead treats unknown errors as caller errors.  only a known storage
// failure can stop the shard on a read.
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

	// a wrapper that permits retries must not hide a storage failure.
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
		errors.Is(err, ErrSuffixAlreadyApplied) ||
		errors.Is(err, wal.ErrWALClosed) ||
		errors.Is(err, wal.ErrReplayLimit) ||
		errors.Is(err, wal.ErrReplayPaused) ||
		errors.Is(err, wal.ErrStaleTerm)
}

func isBuiltinWALValidation(err error) bool {
	return errors.Is(err, wal.ErrInvalidRecord) ||
		errors.Is(err, wal.ErrNonMonotonicLSN) ||
		errors.Is(err, wal.ErrPrefixHashMismatch) ||
		errors.Is(err, wal.ErrInvalidTermBarrier) ||
		errors.Is(err, wal.ErrTruncateBelowCommitted)
}

// WALPinReleasedError reports a failed snapshot that already released its
// WAL pin.  catchup must wake reclaim because it received no unpin handle.
type WALPinReleasedError struct {
	Err error
}

func (e *WALPinReleasedError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *WALPinReleasedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
