package shardconform_test

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	runcold "github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ErrorClass identifies how the shard must handle an engine error.
type ErrorClass string

const (
	ClassFatalStorage     ErrorClass = "FatalStorage"
	ClassTransient        ErrorClass = "Transient"
	ClassCallerValidation ErrorClass = "CallerValidation"
)

func (c ErrorClass) valid() bool {
	switch c {
	case ClassFatalStorage, ClassTransient, ClassCallerValidation:
		return true
	default:
		return false
	}
}

// engineErrorPackages lists every package whose exported Err* sentinel errors
// and concrete error types belong to the shared shard runtime, the four storage
// engines, WAL, or cluster shard layer.
var engineErrorPackages = []string{
	"shard",
	"wal",
	"record",
	"record/engine",
	"record/engine/cold",
	"kvstore",
	"kvstore/engine",
	"kvstore/engine/kvpebble",
	"queue",
	"queue/engine",
	"cluster",
	"cluster/topology",
	"cluster/wire",
	"cluster/partgroup",
}

// classifiedEngineErrors maps "<relative-pkg>.<ErrName>" to its error class.
// Classify(err) must return the same class for each entry.  a deterministic
// reject that reaches the caller, such as ErrNotFound or ErrDuplicateItem, is
// caller validation because the runtime returns it and does not latch or retry.
var classifiedEngineErrors = map[string]ErrorClass{
	// shard
	"shard.ErrInstallMarkerIndeterminate": ClassFatalStorage,
	"shard.ErrWALHalted":                  ClassFatalStorage,

	// wal
	"wal.ErrWALHalted":              ClassFatalStorage,
	"wal.ErrCorruptSegment":         ClassFatalStorage,
	"wal.ErrCorruptBatch":           ClassFatalStorage,
	"wal.ErrInvalidRecord":          ClassCallerValidation,
	"wal.ErrNonMonotonicLSN":        ClassCallerValidation,
	"wal.ErrPrefixHashMismatch":     ClassCallerValidation,
	"wal.ErrInvalidTermBarrier":     ClassCallerValidation,
	"wal.ErrTruncateBelowCommitted": ClassCallerValidation,

	// record
	"record.ErrNotFound":          ClassCallerValidation,
	"record.ErrAlreadyExists":     ClassCallerValidation,
	"record.ErrTombstoned":        ClassCallerValidation,
	"record.ErrDuplicateItem":     ClassCallerValidation,
	"record.ErrIdempotentItem":    ClassCallerValidation,
	"record.ErrLimitExceeded":     ClassCallerValidation,
	"record.ErrAggregateExceeded": ClassCallerValidation,
	"record.ErrSubRecordNotFound": ClassCallerValidation,
	"record.ErrMailboxClosed":     ClassCallerValidation,
	"record.ErrInvalidArg":        ClassCallerValidation,

	// record/engine
	"record/engine.ErrCorruptFrame":               ClassFatalStorage,
	"record/engine.ErrIndexFull":                  ClassTransient,
	"record/engine.ErrIndexBudgetSoftLimit":       ClassTransient,
	"record/engine.ErrInstallMarkerIndeterminate": ClassFatalStorage,
	"record/engine.ErrOutOfMemory":                ClassTransient,
	"record/engine.ErrOverlayFull":                ClassTransient,
	"record/engine.ErrChunkTooLarge":              ClassCallerValidation,
	"record/engine.ErrInvalidSize":                ClassCallerValidation,
	"record/engine.ErrInvalidHandle":              ClassFatalStorage,
	"record/engine.ErrCorruptFreeChunk":           ClassFatalStorage,
	"record/engine.ErrColdNotConfigured":          ClassCallerValidation,

	// record/engine/cold
	"record/engine/cold.ErrColdHalted":        ClassFatalStorage,
	"record/engine/cold.ErrInvalidColdLoc":    ClassTransient,
	"record/engine/cold.ErrBlockDefragging":   ClassTransient,
	"record/engine/cold.ErrDefragAborted":     ClassTransient,
	"record/engine/cold.ErrCorruptData":       ClassFatalStorage,
	"record/engine/cold.ErrStepTooLarge":      ClassCallerValidation,
	"record/engine/cold.ErrRunTooLarge":       ClassCallerValidation,
	"record/engine/cold.ErrBlockLimitReached": ClassFatalStorage,

	// kvstore
	"kvstore.ErrNotFound":    ClassCallerValidation,
	"kvstore.ErrInvalidArg":  ClassCallerValidation,
	"kvstore.ErrConflict":    ClassCallerValidation,
	"kvstore.ErrFull":        ClassCallerValidation,
	"kvstore.ErrTooLarge":    ClassCallerValidation,
	"kvstore.ErrOverlayFull": ClassTransient,
	"kvstore.ErrInvalidKey":  ClassCallerValidation,

	// kvstore/engine
	"kvstore/engine.ErrBadPayload": ClassFatalStorage,

	// queue
	"queue.ErrNotFound":               ClassCallerValidation,
	"queue.ErrDuplicateItem":          ClassCallerValidation,
	"queue.ErrIdempotentDuplicate":    ClassCallerValidation,
	"queue.ErrInvalidLease":           ClassCallerValidation,
	"queue.ErrInvalidLeaseToken":      ClassCallerValidation,
	"queue.ErrItemLeased":             ClassCallerValidation,
	"queue.ErrOverlayFull":            ClassTransient,
	"queue.ErrArenaFull":              ClassTransient,
	"queue.ErrInvalidArg":             ClassCallerValidation,
	"queue.ErrCanceled":               ClassCallerValidation,
	"queue.ErrNotFenced":              ClassCallerValidation,
	"queue.ErrTruncateBelowCommitted": ClassCallerValidation,
	"queue.ErrSingletonExists":        ClassCallerValidation,
	"queue.ErrRunNotTracked":          ClassCallerValidation,

	// queue/engine
	"queue/engine.ErrEpochStale":         ClassCallerValidation,
	"queue/engine.ErrCorruptOp":          ClassFatalStorage,
	"queue/engine.ErrCorruptCheckpoint":  ClassFatalStorage,
	"queue/engine.ErrColdSegmentMissing": ClassFatalStorage,
	"queue/engine.ErrApplyIncomplete":    ClassFatalStorage,
	"queue/engine.ErrReplayIncomplete":   ClassFatalStorage,
	"queue/engine.ErrWaitTimeout":        ClassTransient,

	// cluster
	"cluster.ErrNoIdemShards":           ClassCallerValidation,
	"cluster.ErrEpochMismatch":          ClassCallerValidation,
	"cluster.ErrStaleCandidateTerm":     ClassCallerValidation,
	"cluster.ErrClockSkewTooHigh":       ClassCallerValidation,
	"cluster.ErrCircuitBreakerOpen":     ClassTransient,
	"cluster.ErrInvalidCommand":         ClassCallerValidation,
	"cluster.ErrShardNotFound":          ClassCallerValidation,
	"cluster.ErrNodeNotFound":           ClassCallerValidation,
	"cluster.ErrAlreadyExists":          ClassCallerValidation,
	"cluster.ErrIncompatibleFormat":     ClassFatalStorage,
	"cluster.ErrIdemOverlayFull":        ClassTransient,
	"cluster.ErrNotFenced":              ClassCallerValidation,
	"cluster.ErrWrongShard":             ClassCallerValidation,
	"cluster.ErrCatchupStalled":         ClassTransient,
	"cluster.ErrSnapshotUnsupported":    ClassCallerValidation,
	"cluster.ErrSnapshotEngineMismatch": ClassCallerValidation,
	"cluster.ErrPeerUnavailable":        ClassTransient,
	"cluster.ErrInvalidMessage":         ClassCallerValidation,
	"cluster.ErrIdemTombstone":          ClassCallerValidation,
	"cluster.ErrTransferInProgress":     ClassTransient,
	"cluster.ErrKVBulkReadLimit":        ClassTransient,
	"cluster.ErrFullSnapshotLimit":      ClassTransient,
	"cluster.ErrPartFrozen":             ClassTransient,
	"cluster.ErrPartFutureEpoch":        ClassTransient,
	"cluster.ErrPartNotFound":           ClassCallerValidation,
	"cluster.ErrPartReclaimed":          ClassCallerValidation,
	"cluster.ErrPartSeqGap":             ClassCallerValidation,
	"cluster.ErrPartStaleEpoch":         ClassCallerValidation,
	"cluster.ErrPartTargetDead":         ClassTransient,
	"cluster.ErrPartitionMoved":         ClassCallerValidation,
	"cluster.ErrPartitionNotFound":      ClassCallerValidation,

	// cluster/topology
	"cluster/topology.ErrAlreadyExists":      ClassCallerValidation,
	"cluster/topology.ErrClockSkewTooHigh":   ClassCallerValidation,
	"cluster/topology.ErrEpochMismatch":      ClassCallerValidation,
	"cluster/topology.ErrIncompatibleFormat": ClassFatalStorage,
	"cluster/topology.ErrInvalidCommand":     ClassCallerValidation,
	"cluster/topology.ErrNodeNotFound":       ClassCallerValidation,
	"cluster/topology.ErrPartitionNotFound":  ClassCallerValidation,
	"cluster/topology.ErrShardNotFound":      ClassCallerValidation,
	"cluster/topology.ErrStaleCandidateTerm": ClassCallerValidation,

	// cluster/wire
	"cluster/wire.ErrCatchupStalled":         ClassTransient,
	"cluster/wire.ErrCircuitBreakerOpen":     ClassTransient,
	"cluster/wire.ErrIdemOverlayFull":        ClassTransient,
	"cluster/wire.ErrIdemTombstone":          ClassCallerValidation,
	"cluster/wire.ErrInvalidMessage":         ClassCallerValidation,
	"cluster/wire.ErrKVBulkReadLimit":        ClassTransient,
	"cluster/wire.ErrNotFenced":              ClassCallerValidation,
	"cluster/wire.ErrPartFrozen":             ClassTransient,
	"cluster/wire.ErrPartFutureEpoch":        ClassTransient,
	"cluster/wire.ErrPartNotFound":           ClassCallerValidation,
	"cluster/wire.ErrPartReclaimed":          ClassCallerValidation,
	"cluster/wire.ErrPartSeqGap":             ClassCallerValidation,
	"cluster/wire.ErrPartStaleEpoch":         ClassCallerValidation,
	"cluster/wire.ErrPartTargetDead":         ClassTransient,
	"cluster/wire.ErrPartitionMoved":         ClassCallerValidation,
	"cluster/wire.ErrPeerUnavailable":        ClassTransient,
	"cluster/wire.ErrSnapshotEngineMismatch": ClassCallerValidation,
	"cluster/wire.ErrSnapshotUnsupported":    ClassCallerValidation,
	"cluster/wire.ErrTransferInProgress":     ClassTransient,
	"cluster/wire.ErrWrongShard":             ClassCallerValidation,
}

// controlFlowSentinels lists the sentinels that are in no error class.  each
// one tells the caller about the shard lifecycle or role and not about a
// record or the storage.  Classify(err) must not see them, because a class
// would latch, retry or reject a shard that is only closed, fenced or deposed.
var controlFlowSentinels = map[string]string{
	"shard.ErrFenced":                           "the shard runtime is fenced",
	"shard.ErrNotPrimary":                       "the replica is not the active shard primary",
	"shard.ErrNeedsCatchup":                     "the shard needs snapshot catchup",
	"shard.ErrClosed":                           "the shard runtime is closed",
	"shard.ErrMutationOutcomeUnknown":           "the runtime cannot tell the caller if the write committed",
	"shard.ErrMissingWALPrefix":                 "the retained WAL no longer covers K+1",
	"shard.ErrWALBehindEngine":                  "durable engine state exceeds the WAL durable tip",
	"shard.ErrSuffixAlreadyApplied":             "run primary already applied mutations past the truncation anchor into hot slabs",
	"wal.ErrWALClosed":                          "the WAL is closed",
	"wal.ErrStaleTerm":                          "the writer is a deposed primary and steps down",
	"wal.ErrReplayLimit":                        "the catchup range is too large to scan and the follower gets a full snapshot",
	"wal.ErrReplayPaused":                       "the replay callback stopped the scan and the cursor reads the next batch later",
	"record/engine.ErrEngineClosed":             "the engine is closed",
	"record/engine.ErrIndexClosed":              "the run index is closed",
	"record/engine.ErrArenaClosed":              "the slab arena is closed",
	"record/engine.ErrFenced":                   "the runtime fenced the shard",
	"record/engine.ErrMutationOutcomeUnknown":   "the runtime cannot tell the caller if the write committed",
	"record/engine.ErrNeedCatchup":              "the shard starts a full catchup",
	"record/engine.ErrSuffixAlreadyApplied":     "run primary already applied mutations past the truncation anchor into hot slabs",
	"record/engine/cold.ErrStoreClosed":         "the cold store is closed",
	"record/engine/cold.ErrNoEligibleBlock":     "the defrag loop has no block to compact and stops",
	"kvstore/engine.ErrClosed":                  "the kv engine is closed",
	"queue.ErrClosed":                           "the queue store is closed",
	"queue.ErrFenced":                           "the runtime fenced the shard",
	"queue.ErrMutationOutcomeUnknown":           "the runtime cannot tell the caller if the write committed",
	"queue.ErrNeedCatchup":                      "the shard starts a full catchup",
	"queue.ErrSuffixAlreadyApplied":             "truncation anchor already applied",
	"queue/engine.ErrNotPrimary":                "the replica is not the active partition primary",
	"queue/engine.ErrPreStageAbort":             "the mutation aborted before staging any WAL record",
	"queue/engine.ErrCheckpointCutDiverged":     "checkpoint ahead of durable coldstore cut; catchup required",
	"queue/engine.ErrMissingColdRow":            "leased cold row missing from index; catchup required",
	"queue/engine.ErrWaitAborted":               "a fence closed the abort channel of the ready wait",
	"cluster.ErrNotLeader":                      "the call goes to the coordinator leader",
	"cluster.ErrNotPrimary":                     "the call goes to the shard primary",
	"cluster.ErrReplicaClosed":                  "the replica is closed",
	"cluster.ErrTermStale":                      "the sender is a deposed primary and steps down",
	"cluster.ErrNeedCatchup":                    "the follower starts a full catchup",
	"cluster.ErrCatchupAborted":                 "the catchup session was stopped",
	"cluster/topology.ErrNotPrimary":            "the call goes to the shard primary",
	"cluster/topology.ErrTermStale":             "the sender is a deposed primary and steps down",
	"cluster/wire.ErrCatchupAborted":            "the catchup session was stopped",
	"cluster/wire.ErrNeedCatchup":               "the follower starts a full catchup",
	"cluster/wire.ErrNotLeader":                 "the call goes to the coordinator leader",
	"cluster/wire.ErrReplicaClosed":             "the replica is closed",
}

// ErrorTypeClass documents how an exported concrete error type implementing
// Error() string is classified by Classify(err).
type ErrorTypeClass struct {
	Class      ErrorClass // Direct class, or "" when WrapsInner is true.
	WrapsInner bool       // True for transparent wrapper types whose Unwrap() error is classified directly.
	Note       string
}

func (c ErrorTypeClass) valid() bool {
	if c.WrapsInner {
		return c.Class == ""
	}
	return c.Class.valid()
}

// classifiedEngineErrorTypes is the authoritative classification table for
// exported concrete types implementing Error() string across engineErrorPackages.
var classifiedEngineErrorTypes = map[string]ErrorTypeClass{
	"shard.ClassifiedError": {
		WrapsInner: true,
		Note:       "attaches an explicit shard.ErrorClass via ShardErrorClass() while unwrapping to inner Err",
	},
	"shard.WALPinReleasedError": {
		WrapsInner: true,
		Note:       "tells catchup that the snapshot released its WAL pin; Unwrap() returns inner Err",
	},
	"shard.OverloadError": {
		Class: ClassTransient,
		Note:  "implements shard.Classifier returning shard.ClassTransient",
	},
	"record/engine.MaintenanceError": {
		WrapsInner: true,
		Note:       "transparent stage wrapper; Unwrap() returns inner Err for Classify(err)",
	},
	"queue/engine.PreStageAbortError": {
		WrapsInner: true,
		Note:       "marks pre-stage OnEnvelope aborts while unwrapping inner Err",
	},
	"cluster/wire.NotLeaderError": {
		WrapsInner: true,
		Note:       "Unwrap() returns cluster/wire.ErrNotLeader, a control-flow sentinel",
	},
	"cluster/wire.NotPrimaryError": {
		WrapsInner: true,
		Note:       "Unwrap() returns cluster/topology.ErrNotPrimary, a control-flow sentinel",
	},
	"cluster/wire.WrongShardError": {
		Class: ClassCallerValidation,
		Note:  "Unwrap() returns cluster/wire.ErrWrongShard",
	},
	"cluster/wire.PartitionMovedError": {
		Class: ClassCallerValidation,
		Note:  "Unwrap() returns cluster/wire.ErrPartitionMoved",
	},
}

func statestoreRootDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	// thisFile is <root>/cluster/shardconform/error_classes_complete_test.go
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

// discoverExportedErrors parses every non-test Go source file in dir with
// go/parser + go/ast and returns all top-level exported var/const identifiers
// starting with "Err".
func discoverExportedErrors(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q): %v", dir, err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			t.Fatalf("parser.ParseFile(%q): %v", fullPath, err)
		}
		for _, decl := range file.Decls {
			genDecl, ok := decl.(*ast.GenDecl)
			if !ok || (genDecl.Tok != token.VAR && genDecl.Tok != token.CONST) {
				continue
			}
			for _, spec := range genDecl.Specs {
				valSpec, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, ident := range valSpec.Names {
					if ident.IsExported() && strings.HasPrefix(ident.Name, "Err") {
						seen[ident.Name] = struct{}{}
					}
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// discoverExportedErrorTypes parses every non-test Go source file in dir and
// returns all exported concrete type names that define a method Error() string.
func discoverExportedErrorTypes(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q): %v", dir, err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			t.Fatalf("parser.ParseFile(%q): %v", fullPath, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name == nil || fn.Name.Name != "Error" {
				continue
			}
			if fn.Type == nil || fn.Type.Params.NumFields() != 0 || fn.Type.Results == nil || fn.Type.Results.NumFields() != 1 {
				continue
			}
			resIdent, ok := fn.Type.Results.List[0].Type.(*ast.Ident)
			if !ok || resIdent.Name != "string" {
				continue
			}
			if len(fn.Recv.List) != 1 {
				continue
			}
			recvType := fn.Recv.List[0].Type
			if star, ok := recvType.(*ast.StarExpr); ok {
				recvType = star.X
			}
			// Handle generic receiver types (e.g. *MyErr[T]) if any are ever added.
			if idx, ok := recvType.(*ast.IndexExpr); ok {
				recvType = idx.X
			} else if idxList, ok := recvType.(*ast.IndexListExpr); ok {
				recvType = idxList.X
			}
			if ident, ok := recvType.(*ast.Ident); ok && ident.IsExported() {
				seen[ident.Name] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// TestErrorClassesComplete parses every engine package with go/parser + go/ast
// and verifies that every exported Err* sentinel and every exported concrete
// error type implementing Error() string is classified (and that no stale
// classifications remain).
func TestErrorClassesComplete(t *testing.T) {
	root := statestoreRootDir(t)
	discovered := make(map[string]bool)
	discoveredTypes := make(map[string]bool)
	var unclassified []string
	var unclassifiedTypes []string

	for _, relPkg := range engineErrorPackages {
		dir := filepath.Join(root, filepath.FromSlash(relPkg))
		names := discoverExportedErrors(t, dir)
		for _, errName := range names {
			key := fmt.Sprintf("%s.%s", relPkg, errName)
			discovered[key] = true
			cls, ok := classifiedEngineErrors[key]
			_, isControl := controlFlowSentinels[key]
			switch {
			case ok && isControl:
				t.Errorf("error %q is in an error class and in controlFlowSentinels", key)
			case isControl:
			case !ok:
				unclassified = append(unclassified, key)
			case !cls.valid():
				t.Errorf("error %q has invalid ErrorClass %q", key, cls)
			}
		}

		typeNames := discoverExportedErrorTypes(t, dir)
		for _, typeName := range typeNames {
			key := fmt.Sprintf("%s.%s", relPkg, typeName)
			discoveredTypes[key] = true
			tc, ok := classifiedEngineErrorTypes[key]
			if !ok {
				unclassifiedTypes = append(unclassifiedTypes, key)
				continue
			}
			if !tc.valid() {
				t.Errorf("error type %q has invalid ErrorTypeClass %+v", key, tc)
			}
		}
	}

	if len(unclassified) > 0 {
		sort.Strings(unclassified)
		t.Errorf("unclassified exported engine errors (add to classifiedEngineErrors or controlFlowSentinels):\n  %s",
			strings.Join(unclassified, "\n  "))
	}

	var stale []string
	for key := range classifiedEngineErrors {
		if !discovered[key] {
			stale = append(stale, key)
		}
	}
	for key := range controlFlowSentinels {
		if !discovered[key] {
			stale = append(stale, key)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("stale entries in classifiedEngineErrors or controlFlowSentinels not found in AST:\n  %s",
			strings.Join(stale, "\n  "))
	}

	if len(unclassifiedTypes) > 0 {
		sort.Strings(unclassifiedTypes)
		t.Errorf("unclassified exported concrete error types (add to classifiedEngineErrorTypes and Classify):\n  %s",
			strings.Join(unclassifiedTypes, "\n  "))
	}

	var staleTypes []string
	for key := range classifiedEngineErrorTypes {
		if !discoveredTypes[key] {
			staleTypes = append(staleTypes, key)
		}
	}
	if len(staleTypes) > 0 {
		sort.Strings(staleTypes)
		t.Errorf("stale entries in classifiedEngineErrorTypes not found in AST:\n  %s",
			strings.Join(staleTypes, "\n  "))
	}

	t.Logf("verified %d exported Err* sentinels (%d control flow) and %d concrete error types across %d packages",
		len(discovered), len(controlFlowSentinels), len(discoveredTypes), len(engineErrorPackages))
}

// runtimePackages lists the packages that use shard.Runtime
// whose exported Err* sentinels must be recognized by production
// shard.Classify(err) with the exact class recorded in this test file.
var runtimePackages = []string{
	"shard",
	"wal",
	"kvstore",
	"kvstore/engine",
	"queue",
	"queue/engine",
	"record",
	"record/engine",
	"record/engine/cold",
}

// runtimeSentinelValues binds every exported Err* sentinel in
// runtimePackages to its runtime value so TestShardClassifyMatchesTable
// cross-checks production shard.Classify(err) against classifiedEngineErrors
// and controlFlowSentinels. Importing kvengine, queueengine, and record/engine
// also guarantees their init()-registered shard error classifiers are active.
var runtimeSentinelValues = map[string]error{
	// shard
	"shard.ErrFenced":                     shard.ErrFenced,
	"shard.ErrNotPrimary":                 shard.ErrNotPrimary,
	"shard.ErrNeedsCatchup":               shard.ErrNeedsCatchup,
	"shard.ErrClosed":                     shard.ErrClosed,
	"shard.ErrMutationOutcomeUnknown":     shard.ErrMutationOutcomeUnknown,
	"shard.ErrMissingWALPrefix":           shard.ErrMissingWALPrefix,
	"shard.ErrWALBehindEngine":            shard.ErrWALBehindEngine,
	"shard.ErrSuffixAlreadyApplied":       shard.ErrSuffixAlreadyApplied,
	"shard.ErrInstallMarkerIndeterminate": shard.ErrInstallMarkerIndeterminate,
	"shard.ErrWALHalted":                  shard.ErrWALHalted,

	// wal
	"wal.ErrWALHalted":              wal.ErrWALHalted,
	"wal.ErrCorruptSegment":         wal.ErrCorruptSegment,
	"wal.ErrCorruptBatch":           wal.ErrCorruptBatch,
	"wal.ErrInvalidRecord":          wal.ErrInvalidRecord,
	"wal.ErrNonMonotonicLSN":        wal.ErrNonMonotonicLSN,
	"wal.ErrPrefixHashMismatch":     wal.ErrPrefixHashMismatch,
	"wal.ErrInvalidTermBarrier":     wal.ErrInvalidTermBarrier,
	"wal.ErrTruncateBelowCommitted": wal.ErrTruncateBelowCommitted,
	"wal.ErrReplayLimit":            wal.ErrReplayLimit,
	"wal.ErrReplayPaused":           wal.ErrReplayPaused,
	"wal.ErrWALClosed":              wal.ErrWALClosed,
	"wal.ErrStaleTerm":              wal.ErrStaleTerm,

	// kvstore
	"kvstore.ErrNotFound":    kvstore.ErrNotFound,
	"kvstore.ErrInvalidArg":  kvstore.ErrInvalidArg,
	"kvstore.ErrConflict":    kvstore.ErrConflict,
	"kvstore.ErrFull":        kvstore.ErrFull,
	"kvstore.ErrTooLarge":    kvstore.ErrTooLarge,
	"kvstore.ErrOverlayFull": kvstore.ErrOverlayFull,
	"kvstore.ErrInvalidKey":  kvstore.ErrInvalidKey,

	// kvstore/engine
	"kvstore/engine.ErrBadPayload": kvengine.ErrBadPayload,
	"kvstore/engine.ErrClosed":     kvengine.ErrClosed,

	// queue
	"queue.ErrNotFound":               queue.ErrNotFound,
	"queue.ErrDuplicateItem":          queue.ErrDuplicateItem,
	"queue.ErrIdempotentDuplicate":    queue.ErrIdempotentDuplicate,
	"queue.ErrInvalidLease":           queue.ErrInvalidLease,
	"queue.ErrInvalidLeaseToken":      queue.ErrInvalidLeaseToken,
	"queue.ErrItemLeased":             queue.ErrItemLeased,
	"queue.ErrOverlayFull":            queue.ErrOverlayFull,
	"queue.ErrArenaFull":              queue.ErrArenaFull,
	"queue.ErrInvalidArg":             queue.ErrInvalidArg,
	"queue.ErrCanceled":               queue.ErrCanceled,
	"queue.ErrNotFenced":              queue.ErrNotFenced,
	"queue.ErrTruncateBelowCommitted": queue.ErrTruncateBelowCommitted,
	"queue.ErrSuffixAlreadyApplied":   queue.ErrSuffixAlreadyApplied,
	"queue.ErrSingletonExists":        queue.ErrSingletonExists,
	"queue.ErrRunNotTracked":          queue.ErrRunNotTracked,
	"queue.ErrClosed":                 queue.ErrClosed,
	"queue.ErrFenced":                 queue.ErrFenced,
	"queue.ErrMutationOutcomeUnknown": queue.ErrMutationOutcomeUnknown,
	"queue.ErrNeedCatchup":            queue.ErrNeedCatchup,

	// queue/engine
	"queue/engine.ErrEpochStale":            queueengine.ErrEpochStale,
	"queue/engine.ErrNotPrimary":            queueengine.ErrNotPrimary,
	"queue/engine.ErrCorruptOp":             queueengine.ErrCorruptOp,
	"queue/engine.ErrCorruptCheckpoint":     queueengine.ErrCorruptCheckpoint,
	"queue/engine.ErrColdSegmentMissing":    queueengine.ErrColdSegmentMissing,
	"queue/engine.ErrCheckpointCutDiverged": queueengine.ErrCheckpointCutDiverged,
	"queue/engine.ErrMissingColdRow":        queueengine.ErrMissingColdRow,
	"queue/engine.ErrPreStageAbort":         queueengine.ErrPreStageAbort,
	"queue/engine.ErrApplyIncomplete":       queueengine.ErrApplyIncomplete,
	"queue/engine.ErrReplayIncomplete":      queueengine.ErrReplayIncomplete,
	"queue/engine.ErrWaitTimeout":           queueengine.ErrWaitTimeout,
	"queue/engine.ErrWaitAborted":           queueengine.ErrWaitAborted,

	// record
	"record.ErrNotFound":          record.ErrNotFound,
	"record.ErrAlreadyExists":     record.ErrAlreadyExists,
	"record.ErrTombstoned":        record.ErrTombstoned,
	"record.ErrDuplicateItem":     record.ErrDuplicateItem,
	"record.ErrIdempotentItem":    record.ErrIdempotentItem,
	"record.ErrLimitExceeded":     record.ErrLimitExceeded,
	"record.ErrAggregateExceeded": record.ErrAggregateExceeded,
	"record.ErrSubRecordNotFound": record.ErrSubRecordNotFound,
	"record.ErrMailboxClosed":     record.ErrMailboxClosed,
	"record.ErrInvalidArg":        record.ErrInvalidArg,

	// record/engine
	"record/engine.ErrCorruptFrame":               engine.ErrCorruptFrame,
	"record/engine.ErrIndexFull":                  engine.ErrIndexFull,
	"record/engine.ErrIndexBudgetSoftLimit":       engine.ErrIndexBudgetSoftLimit,
	"record/engine.ErrSuffixAlreadyApplied":       engine.ErrSuffixAlreadyApplied,
	"record/engine.ErrInstallMarkerIndeterminate": engine.ErrInstallMarkerIndeterminate,
	"record/engine.ErrOutOfMemory":                engine.ErrOutOfMemory,
	"record/engine.ErrOverlayFull":                engine.ErrOverlayFull,
	"record/engine.ErrChunkTooLarge":              engine.ErrChunkTooLarge,
	"record/engine.ErrInvalidSize":                engine.ErrInvalidSize,
	"record/engine.ErrInvalidHandle":              engine.ErrInvalidHandle,
	"record/engine.ErrCorruptFreeChunk":           engine.ErrCorruptFreeChunk,
	"record/engine.ErrColdNotConfigured":          engine.ErrColdNotConfigured,
	"record/engine.ErrEngineClosed":               engine.ErrEngineClosed,
	"record/engine.ErrIndexClosed":                engine.ErrIndexClosed,
	"record/engine.ErrArenaClosed":                engine.ErrArenaClosed,
	"record/engine.ErrFenced":                     engine.ErrFenced,
	"record/engine.ErrMutationOutcomeUnknown":     engine.ErrMutationOutcomeUnknown,
	"record/engine.ErrNeedCatchup":                engine.ErrNeedCatchup,

	// record/engine/cold
	"record/engine/cold.ErrColdHalted":        runcold.ErrColdHalted,
	"record/engine/cold.ErrInvalidColdLoc":    runcold.ErrInvalidColdLoc,
	"record/engine/cold.ErrBlockDefragging":   runcold.ErrBlockDefragging,
	"record/engine/cold.ErrDefragAborted":     runcold.ErrDefragAborted,
	"record/engine/cold.ErrCorruptData":       runcold.ErrCorruptData,
	"record/engine/cold.ErrStepTooLarge":      runcold.ErrStepTooLarge,
	"record/engine/cold.ErrRunTooLarge":       runcold.ErrRunTooLarge,
	"record/engine/cold.ErrBlockLimitReached": runcold.ErrBlockLimitReached,
	"record/engine/cold.ErrStoreClosed":       runcold.ErrStoreClosed,
	"record/engine/cold.ErrNoEligibleBlock":   runcold.ErrNoEligibleBlock,
}

func expectedShardErrorClass(t *testing.T, key string) shard.ErrorClass {
	t.Helper()
	if _, isControl := controlFlowSentinels[key]; isControl {
		return shard.ClassRuntimeControl
	}
	cls, ok := classifiedEngineErrors[key]
	if !ok {
		t.Fatalf("sentinel %q missing from classifiedEngineErrors and controlFlowSentinels", key)
	}
	switch cls {
	case ClassFatalStorage:
		return shard.ClassFatalStorage
	case ClassTransient:
		return shard.ClassTransient
	case ClassCallerValidation:
		return shard.ClassCallerValidation
	default:
		t.Fatalf("sentinel %q has unknown ErrorClass %q", key, cls)
		return shard.ClassNone
	}
}

// TestShardClassifyMatchesTable cross-checks production shard.Classify(err)
// against the authoritative table for every exported Err* sentinel in all
// packages that use shard.Runtime (shard, wal, kvstore, kvstore/engine, queue,
// queue/engine, record, record/engine, record/engine/cold),
// both directly and when wrapped.
func TestShardClassifyMatchesTable(t *testing.T) {
	root := statestoreRootDir(t)
	discovered := make(map[string]bool)
	var missing []string

	for _, relPkg := range runtimePackages {
		dir := filepath.Join(root, filepath.FromSlash(relPkg))
		for _, errName := range discoverExportedErrors(t, dir) {
			key := fmt.Sprintf("%s.%s", relPkg, errName)
			discovered[key] = true
			errVal, ok := runtimeSentinelValues[key]
			if !ok {
				missing = append(missing, key)
				continue
			}
			if errVal == nil {
				t.Errorf("runtimeSentinelValues[%q] is nil", key)
				continue
			}
			want := expectedShardErrorClass(t, key)
			if got := shard.Classify(errVal); got != want {
				t.Errorf("shard.Classify(%s) = %s, want %s", key, got, want)
			}
			wrapped := fmt.Errorf("wrapped %s: %w", key, errVal)
			if got := shard.Classify(wrapped); got != want {
				t.Errorf("shard.Classify(wrapped %s) = %s, want %s", key, got, want)
			}
		}
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("exported runtime-migrated sentinels missing from runtimeSentinelValues:\n  %s",
			strings.Join(missing, "\n  "))
	}

	var stale []string
	for key := range runtimeSentinelValues {
		if !discovered[key] {
			stale = append(stale, key)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("stale entries in runtimeSentinelValues not found in AST:\n  %s",
			strings.Join(stale, "\n  "))
	}

	for _, reason := range []shard.OverloadReason{
		shard.OverloadOverlayBudget,
		shard.OverloadStagedRecords,
		shard.OverloadBackpressure,
		shard.OverloadArenaMemory,
		shard.OverloadWALPending,
		shard.OverloadDiskFull,
	} {
		if got := shard.Classify(&shard.OverloadError{Reason: reason}); got != shard.ClassTransient {
			t.Errorf("shard.Classify(&shard.OverloadError{Reason: %s}) = %s, want %s", reason, got, shard.ClassTransient)
		}
	}
	if got := shard.OverloadDiskFull.String(); got != "disk_full" {
		t.Errorf("shard.OverloadDiskFull.String() = %q, want %q", got, "disk_full")
	}
	if got := shard.Classify(shard.WrapClass(shard.ClassTransient, kvstore.ErrNotFound)); got != shard.ClassTransient {
		t.Errorf("shard.Classify(WrapClass(Transient, ...)) = %s, want %s", got, shard.ClassTransient)
	}
	for _, tc := range []struct {
		name  string
		inner error
		want  shard.ErrorClass
	}{
		{name: "fatal_storage", inner: wal.ErrWALHalted, want: shard.ClassFatalStorage},
		{name: "transient_overload", inner: &shard.OverloadError{Reason: shard.OverloadBackpressure}, want: shard.ClassTransient},
		{name: "transient_context", inner: context.Canceled, want: shard.ClassTransient},
		{name: "runtime_control", inner: shard.ErrClosed, want: shard.ClassRuntimeControl},
		{name: "nil_inner", inner: nil, want: shard.ClassNone},
		{name: "unclassified_inner", inner: errors.New("unclassified"), want: shard.ClassNone},
	} {
		err := &shard.WALPinReleasedError{Err: tc.inner}
		if got := shard.Classify(err); got != tc.want {
			t.Errorf("shard.Classify(&shard.WALPinReleasedError{Err: %s}) = %s, want %s", tc.name, got, tc.want)
		}
		if tc.inner != nil {
			wrapped := fmt.Errorf("outer: %w", err)
			if got := shard.Classify(wrapped); got != tc.want {
				t.Errorf("shard.Classify(wrapped WALPinReleasedError %s) = %s, want %s", tc.name, got, tc.want)
			}
		}
	}

	t.Logf("cross-checked production shard.Classify(err) on %d runtime-migrated sentinels across %d packages",
		len(discovered), len(runtimePackages))
}
