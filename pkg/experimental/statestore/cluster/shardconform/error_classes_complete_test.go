package shardconform_test

import (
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
)

// ErrorClass is one of the three error classes in the "Error classes" section
// of docs/plans/011-statestore-shard-runtime.md.  Classify(err) maps every
// engine error to one of them.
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
// and concrete error types belong to the four storage engines, WAL, or cluster
// shard layer.
var engineErrorPackages = []string{
	"wal",
	"record",
	"record/engine",
	"record/engine/cold",
	"kvstore",
	"kvstore/engine",
	"kvstore/engine/kvpebble",
	"queue",
	"queue/engine",
	"queue/engine/cold",
	"cluster",
}

// classifiedEngineErrors maps "<relative-pkg>.<ErrName>" to its error class.
// Classify(err) must return the same class for each entry.  a deterministic
// reject that reaches the caller, such as ErrNotFound or ErrDuplicateItem, is
// caller validation because the runtime returns it and does not latch or retry.
var classifiedEngineErrors = map[string]ErrorClass{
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
	"record/engine.ErrSuffixAlreadyApplied":       ClassCallerValidation,
	"record/engine.ErrInstallMarkerIndeterminate": ClassFatalStorage,
	"record/engine.ErrOutOfMemory":                ClassTransient,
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
	"queue.ErrItemLeased":             ClassCallerValidation,
	"queue.ErrOverlayFull":            ClassTransient,
	"queue.ErrArenaFull":              ClassTransient,
	"queue.ErrInvalidArg":             ClassCallerValidation,
	"queue.ErrCanceled":               ClassCallerValidation,
	"queue.ErrNotFenced":              ClassCallerValidation,
	"queue.ErrTruncateBelowCommitted": ClassCallerValidation,
	"queue.ErrSuffixAlreadyApplied":   ClassCallerValidation,
	"queue.ErrSingletonExists":        ClassCallerValidation,
	"queue.ErrRunNotTracked":          ClassCallerValidation,

	// queue/engine
	"queue/engine.ErrRunTrackerCorrupt":         ClassFatalStorage,
	"queue/engine.ErrRunTrackerUndercount":      ClassFatalStorage,
	"queue/engine.ErrBadPayload":                ClassFatalStorage,
	"queue/engine.ErrColdIndexDraining":         ClassTransient,
	"queue/engine.ErrColdIndexCorrupt":          ClassFatalStorage,
	"queue/engine.ErrColdIndexInvalidArg":       ClassCallerValidation,
	"queue/engine.ErrColdIndexInstallNotActive": ClassCallerValidation,
	"queue/engine.ErrColdIndexStaleEpoch":       ClassTransient,
	"queue/engine.ErrWaitTimeout":               ClassTransient,

	// queue/engine/cold
	"queue/engine/cold.ErrCorruptData":                ClassFatalStorage,
	"queue/engine/cold.ErrInvalidArg":                 ClassCallerValidation,
	"queue/engine/cold.ErrItemTooLarge":               ClassCallerValidation,
	"queue/engine/cold.ErrSnapshotNotFound":           ClassCallerValidation,
	"queue/engine/cold.ErrInstallMarkerIndeterminate": ClassFatalStorage,
	"queue/engine/cold.ErrOutOfBlocks":                ClassFatalStorage,
	"queue/engine/cold.ErrSnapshotTooNew":             ClassTransient,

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
}

// controlFlowSentinels lists the sentinels that are in no error class.  each
// one tells the caller about the shard lifecycle or role and not about a
// record or the storage.  Classify(err) must not see them, because a class
// would latch, retry or reject a shard that is only closed, fenced or deposed.
var controlFlowSentinels = map[string]string{
	"wal.ErrWALClosed":                        "the WAL is closed",
	"wal.ErrStaleTerm":                        "the writer is a deposed primary and steps down",
	"record/engine.ErrEngineClosed":           "the engine is closed",
	"record/engine.ErrIndexClosed":            "the run index is closed",
	"record/engine.ErrArenaClosed":            "the slab arena is closed",
	"record/engine.ErrFenced":                 "the runtime fenced the shard",
	"record/engine.ErrMutationOutcomeUnknown": "the runtime cannot tell the caller if the write committed",
	"record/engine.ErrNeedCatchup":            "the shard starts a full catchup",
	"record/engine/cold.ErrStoreClosed":       "the cold store is closed",
	"record/engine/cold.ErrNoEligibleBlock":   "the defrag loop has no block to compact and stops",
	"queue.ErrClosed":                         "the queue store is closed",
	"queue.ErrFenced":                         "the runtime fenced the shard",
	"queue.ErrMutationOutcomeUnknown":         "the runtime cannot tell the caller if the write committed",
	"queue.ErrNeedCatchup":                    "the shard starts a full catchup",
	"queue/engine.ErrColdIndexClosed":         "the cold index is closed",
	"queue/engine.ErrWaitAborted":             "a fence closed the abort channel of the ready wait",
	"queue/engine/cold.ErrStoreClosed":        "the cold queue store is closed",
	"queue/engine/cold.ErrNeedsCatchup":       "the shard starts a full catchup",
	"cluster.ErrNotLeader":                    "the call goes to the coordinator leader",
	"cluster.ErrNotPrimary":                   "the call goes to the shard primary",
	"cluster.ErrReplicaClosed":                "the replica is closed",
	"cluster.ErrTermStale":                    "the sender is a deposed primary and steps down",
	"cluster.ErrNeedCatchup":                  "the follower starts a full catchup",
	"cluster.ErrCatchupAborted":               "the catchup session was stopped",
}

// ErrorTypeClass documents how an exported concrete error type implementing
// Error() string is classified by Stage 2.6a Classify(err).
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
	"record/engine.MaintenanceError": {
		WrapsInner: true,
		Note:       "transparent stage wrapper; Unwrap() returns inner Err for Classify(err)",
	},
	"cluster.NotLeaderError": {
		WrapsInner: true,
		Note:       "Unwrap() returns cluster.ErrNotLeader, a control-flow sentinel",
	},
	"cluster.NotPrimaryError": {
		WrapsInner: true,
		Note:       "Unwrap() returns cluster.ErrNotPrimary, a control-flow sentinel",
	},
	"cluster.WrongShardError": {
		Class: ClassCallerValidation,
		Note:  "Unwrap() returns cluster.ErrWrongShard",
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
		t.Errorf("unclassified exported concrete error types (add to classifiedEngineErrorTypes and Stage 2.6a Classify):\n  %s",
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
