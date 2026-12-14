package shardconform_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	runcold "github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// fatalProgress lists the watermarks that still advance after a fatal error.
// a known health error must not hide a change to a different watermark.
type fatalProgress struct {
	Apply, Checkpoint, Reclaim bool
}

// errorMatrixExpectedFailures records every cell of the Stage 1.8 12-cell error
// class matrix (plus mid-batch and Queue 50-retry escalation checks) that fails
// on current pre-runtime code, together with the exact typed violationCode and
// plan stage that removes it. An entry that unexpectedly starts passing, fails
// with an untyped/setup error, or fails with a different violationCode fails
// the suite automatically via checkExpectation.
var errorMatrixExpectedFailures = map[string]ExpectedFailure{
	// --- KV (kv-mem & kv-pebble): pre-Stage-2.6a Classify(err) & sticky latch ---
	"errmatrix/kv-mem/Apply/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "KVShard.applyPersistedWithGen does not stop after fatal apply error and clears lastApplyErr on subsequent apply",
	},
	"errmatrix/kv-mem/Apply/Transient": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.applyPersistedWithGen latches UnhealthyError on transient errors (no Classify(err))",
	},
	"errmatrix/kv-mem/Apply/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid key",
		Reason:            "KVShard.applyPersistedWithGen latches UnhealthyError on caller validation errors such as kvstore.ErrInvalidKey (no Classify(err))",
	},
	"errmatrix/kv-mem/Read/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolFatalDidNotLatchHealth,
		ExpectedSubstring:  "UnhealthyError() == nil",
		Reason:             "KVShard read path does not classify fatal storage errors into UnhealthyError",
	},
	"errmatrix/kv-mem/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "KVShard.ReclaimWALContext does not stop after fatal flush error and clears flushErr on subsequent flush",
	},
	"errmatrix/kv-mem/Checkpoint/Transient": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on transient errors (no Classify(err))",
	},
	"errmatrix/kv-mem/Checkpoint/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid key",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on caller validation errors such as kvstore.ErrInvalidKey (no Classify(err))",
	},
	"errmatrix/kv-mem/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "KVShard.ReclaimWALContext does not stop after fatal reclaim error and clears flushErr on subsequent reclaim",
	},
	"errmatrix/kv-mem/Reclaim/Transient": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on transient errors during reclaim (no Classify(err))",
	},
	"errmatrix/kv-mem/Reclaim/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid key",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on caller validation errors such as kvstore.ErrInvalidKey during reclaim (no Classify(err))",
	},
	"errmatrix/kv-mem/Apply/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"KVShard.PersistAndApplyCommitted sends the failed record to the engine again"),
	"errmatrix/kv-mem/Checkpoint/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"KVShard.ReclaimWALContext flushes the engine again after a fatal flush error"),
	"errmatrix/kv-mem/Reclaim/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"KVShard.ReclaimWALContext flushes the engine again after a fatal flush error"),
	"errmatrix/kv-mem/midbatch-transient-no-latch": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.applyPersistedWithGen latches UnhealthyError on transient mid-batch apply error",
	},

	"errmatrix/kv-pebble/Apply/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "KVShard.applyPersistedWithGen does not stop after fatal apply error and clears lastApplyErr on subsequent apply",
	},
	"errmatrix/kv-pebble/Apply/Transient": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.applyPersistedWithGen latches UnhealthyError on transient errors (no Classify(err))",
	},
	"errmatrix/kv-pebble/Apply/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid key",
		Reason:            "KVShard.applyPersistedWithGen latches UnhealthyError on caller validation errors such as kvstore.ErrInvalidKey (no Classify(err))",
	},
	"errmatrix/kv-pebble/Read/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolFatalDidNotLatchHealth,
		ExpectedSubstring:  "UnhealthyError() == nil",
		Reason:             "KVShard read path does not classify fatal storage errors into UnhealthyError",
	},
	"errmatrix/kv-pebble/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "KVShard.ReclaimWALContext does not stop after fatal flush error and clears flushErr on subsequent flush",
	},
	"errmatrix/kv-pebble/Checkpoint/Transient": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on transient errors (no Classify(err))",
	},
	"errmatrix/kv-pebble/Checkpoint/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid key",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on caller validation errors such as kvstore.ErrInvalidKey (no Classify(err))",
	},
	"errmatrix/kv-pebble/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "KVShard.ReclaimWALContext does not stop after fatal reclaim error and clears flushErr on subsequent reclaim",
	},
	"errmatrix/kv-pebble/Reclaim/Transient": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on transient errors during reclaim (no Classify(err))",
	},
	"errmatrix/kv-pebble/Reclaim/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid key",
		Reason:            "KVShard.recordFlushErr latches UnhealthyError on caller validation errors such as kvstore.ErrInvalidKey during reclaim (no Classify(err))",
	},
	"errmatrix/kv-pebble/Apply/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"KVShard.PersistAndApplyCommitted sends the failed record to the engine again"),
	"errmatrix/kv-pebble/Checkpoint/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"KVShard.ReclaimWALContext flushes the engine again after a fatal flush error"),
	"errmatrix/kv-pebble/Reclaim/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"KVShard.ReclaimWALContext flushes the engine again after a fatal flush error"),
	"errmatrix/kv-pebble/midbatch-transient-no-latch": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "overlay full",
		Reason:            "KVShard.applyPersistedWithGen latches UnhealthyError on transient mid-batch apply error",
	},

	// --- Queue (queue-mem & queue-pebble): pre-Stage-2.6a flush latch, 50-retry escalation & Classify(err) ---
	// Note: 6 of 12 base cells (Apply/FatalStorage, Apply/Transient, Read/Transient,
	// Read/CallerValidation, Checkpoint/Transient, Reclaim/Transient) already
	// pass on both queue-mem and queue-pebble; the remaining 6 + 50-retry escalation
	// are tracked here for Stage 2.6a.
	"errmatrix/queue-mem/Apply/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolValidationRetriedAsTransient,
		ExpectedSubstring: "retried as transient",
		Reason:            "queue Table.lookupLiveColdItemErrAt wraps ErrColdIndexInvalidArg as errTransientColdIdxRead and retries instead of returning without retry",
	},
	"errmatrix/queue-mem/Read/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "queue applier does not stop after a fatal ColdIndex read error latches UnhealthyError",
	},
	"errmatrix/queue-mem/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "queue Shard.flushAndCheckpointLocked does not stop after fatal latch and clears flushErr on subsequent flush",
	},
	"errmatrix/queue-mem/Checkpoint/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid",
		Reason:            "queue isFatalShardError does not exclude ErrColdIndexInvalidArg/ErrInvalidArg on checkpoint flush",
	},
	"errmatrix/queue-mem/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "queue Shard.ReclaimWAL does not stop after fatal latch and clears flushErr on subsequent reclaim",
	},
	"errmatrix/queue-mem/Checkpoint/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"queue Shard.FlushAndCheckpoint flushes the cold index again after a fatal flush error"),
	"errmatrix/queue-mem/Reclaim/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"queue Shard.ReclaimWAL flushes the cold index again after a fatal flush error"),
	"errmatrix/queue-mem/Reclaim/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid",
		Reason:            "queue isFatalShardError does not exclude ErrColdIndexInvalidArg/ErrInvalidArg on reclaim",
	},

	"errmatrix/queue-pebble/Apply/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolValidationRetriedAsTransient,
		ExpectedSubstring: "retried as transient",
		Reason:            "queue Table.lookupLiveColdItemErrAt wraps ErrColdIndexInvalidArg as errTransientColdIdxRead and retries instead of returning without retry",
	},
	"errmatrix/queue-pebble/Read/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "queue applier does not stop after a fatal ColdIndex read error latches UnhealthyError",
	},
	"errmatrix/queue-pebble/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "queue Shard.flushAndCheckpointLocked does not stop after fatal latch and clears flushErr on subsequent flush",
	},
	"errmatrix/queue-pebble/Checkpoint/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid",
		Reason:            "queue isFatalShardError does not exclude ErrColdIndexInvalidArg/ErrInvalidArg on checkpoint flush",
	},
	"errmatrix/queue-pebble/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Checkpoint: true, Reclaim: true},
		Stage:              "Stage 2.6a",
		ExpectedCode:       ViolLatchClearedOnRetry,
		ExpectedSubstring:  "cleared",
		Reason:             "queue Shard.ReclaimWAL does not stop after fatal latch and clears flushErr on subsequent reclaim",
	},
	"errmatrix/queue-pebble/Checkpoint/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"queue Shard.FlushAndCheckpoint flushes the cold index again after a fatal flush error"),
	"errmatrix/queue-pebble/Reclaim/FatalStorage/no-retry": fatalRetriedXfail("Stage 2.6a",
		"queue Shard.ReclaimWAL flushes the cold index again after a fatal flush error"),
	"errmatrix/queue-pebble/Reclaim/CallerValidation": {
		Stage:             "Stage 2.6a",
		ExpectedCode:      ViolNonFatalLatchedHealth,
		ExpectedSubstring: "invalid",
		Reason:            "queue isFatalShardError does not exclude ErrColdIndexInvalidArg/ErrInvalidArg on reclaim",
	},

	// --- Idempotency (idem-mem & idem-pebble): pre-Stage-4 runtime adoption ---
	"errmatrix/idem-mem/Apply/Transient":                {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-mem/Apply/Transient", Reason: "memory has no injectable storage operation on this path"},
	"errmatrix/idem-mem/Apply/CallerValidation":         {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-mem/Apply/CallerValidation", Reason: "memory has no injectable storage operation on this path"},
	"errmatrix/idem-mem/Read/FatalStorage":              {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-mem/Read/FatalStorage", Reason: "memory has no injectable storage operation on this path"},
	"errmatrix/idem-mem/Read/Transient":                 {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-mem/Read/Transient", Reason: "memory has no injectable storage operation on this path"},
	"errmatrix/idem-mem/Read/CallerValidation":          {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-mem/Read/CallerValidation", Reason: "memory has no injectable storage operation on this path"},
	"errmatrix/idem-pebble/Apply/CallerValidation":      {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-pebble/Apply/CallerValidation", Reason: "no validation fault after stage"},
	"errmatrix/idem-pebble/Checkpoint/Transient":        {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-pebble/Checkpoint/Transient", Reason: "storage faults also halt this backend"},
	"errmatrix/idem-pebble/Checkpoint/CallerValidation": {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-pebble/Checkpoint/CallerValidation", Reason: "storage faults also halt this backend"},
	"errmatrix/idem-pebble/Reclaim/Transient":           {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-pebble/Reclaim/Transient", Reason: "storage faults also halt this backend"},
	"errmatrix/idem-pebble/Reclaim/CallerValidation":    {Stage: "Stage 4.4", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "idem-pebble/Reclaim/CallerValidation", Reason: "storage faults also halt this backend"},

	"errmatrix/idem-mem/health-api": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolMissingHealthAPI,
		ExpectedSubstring: "HealthCheckStore",
		Reason:            "IdemStore has no UnhealthyError latch",
	},
	"errmatrix/idem-pebble/health-api": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolMissingHealthAPI,
		ExpectedSubstring: "HealthCheckStore",
		Reason:            "IdemStore has no UnhealthyError latch",
	},
	"errmatrix/idem-mem/midbatch": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolFaultInjectionUnsupported,
		ExpectedSubstring: "no multi-record apply batch",
		Reason:            "IdemStore applies each claim before commit",
	},
	"errmatrix/idem-pebble/midbatch": {
		Stage:             "Stage 4.4",
		ExpectedCode:      ViolFaultInjectionUnsupported,
		ExpectedSubstring: "no multi-record apply batch",
		Reason:            "IdemStore applies each claim before commit",
	},

	"errmatrix/idem-mem/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Reclaim: true},
		Stage:              "Stage 4.4",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "IdemStore has no fatal latch and applies new claims after a fatal snapshot write error",
	},
	"errmatrix/idem-mem/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Reclaim: true},
		Stage:              "Stage 4.4",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "IdemStore has no fatal latch and applies new claims after a fatal snapshot or WAL sync error",
	},
	"errmatrix/idem-mem/Checkpoint/FatalStorage/no-retry": fatalRetriedXfail("Stage 4.4",
		"IdemStore.ReclaimWALContext writes the snapshot file again after a fatal write error"),
	"errmatrix/idem-mem/Reclaim/FatalStorage/no-retry": fatalRetriedXfail("Stage 4.4",
		"IdemStore.ReclaimWALContext writes the snapshot file again after a fatal write error"),
	"errmatrix/idem-pebble/Read/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Reclaim: true},
		Stage:              "Stage 4.4",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "IdemStore has no fatal latch and applies new claims after a fatal Pebble read error",
	},
	"errmatrix/idem-pebble/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Reclaim: true},
		Stage:              "Stage 4.4",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "IdemStore has no fatal latch and applies new claims after a fatal Pebble flush error",
	},
	"errmatrix/idem-pebble/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Reclaim: true},
		Stage:              "Stage 4.4",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "IdemStore has no fatal latch and applies new claims after a fatal Pebble flush error",
	},

	// --- Run (record/engine.Engine): pre-Stage-5 runtime adoption ---
	"errmatrix/run/Read/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true, Reclaim: true},
		Stage:              "Stage 5.6",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "record/engine.Engine has no fatal latch and applies new writes after a fatal cold read error",
	},
	"errmatrix/run/Checkpoint/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true},
		Stage:              "Stage 5.6",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "record/engine.Engine halts the cold store but applies new writes after a fatal cold write error",
	},
	"errmatrix/run/Reclaim/FatalStorage": {
		ProgressAfterFatal: fatalProgress{Apply: true},
		Stage:              "Stage 5.6",
		ExpectedCode:       ViolFatalDidNotStopApply,
		ExpectedSubstring:  "apply A advanced",
		Reason:             "record/engine.Engine halts the cold store but applies new writes after a fatal cold write error",
	},
	"errmatrix/run/health-api": {
		Stage:             "Stage 5.6",
		ExpectedCode:      ViolMissingHealthAPI,
		ExpectedSubstring: "HealthCheckStore",
		Reason:            "record/engine.Engine has no UnhealthyError latch",
	},
	"errmatrix/run/midbatch": {
		Stage:             "Stage 5.6",
		ExpectedCode:      ViolFaultInjectionUnsupported,
		ExpectedSubstring: "no multi-record apply batch",
		Reason:            "record/engine.Engine applies each mutation before commit",
	},
	"errmatrix/run/Apply/CallerValidation":      {Stage: "Stage 5.6", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "run/Apply/CallerValidation", Reason: "no validation fault after stage"},
	"errmatrix/run/Checkpoint/Transient":        {Stage: "Stage 5.6", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "run/Checkpoint/Transient", Reason: "storage faults also halt this backend"},
	"errmatrix/run/Checkpoint/CallerValidation": {Stage: "Stage 5.6", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "run/Checkpoint/CallerValidation", Reason: "storage faults also halt this backend"},
	"errmatrix/run/Reclaim/Transient":           {Stage: "Stage 5.6", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "run/Reclaim/Transient", Reason: "storage faults also halt this backend"},
	"errmatrix/run/Reclaim/CallerValidation":    {Stage: "Stage 5.6", ExpectedCode: ViolFaultInjectionUnsupported, ExpectedSubstring: "run/Reclaim/CallerValidation", Reason: "storage faults also halt this backend"},
}

// fatalRetriedXfail is the expected failure for a "/no-retry" check that
// fails because the engine sends a failed operation to storage again.
func fatalRetriedXfail(stage, reason string) ExpectedFailure {
	return ExpectedFailure{
		Stage:             stage,
		ExpectedCode:      ViolFatalRetried,
		ExpectedSubstring: "more times after the first failure",
		Reason:            reason,
	}
}

var allFaultPaths = []FaultPath{
	PathApply,
	PathRead,
	PathCheckpoint,
	PathReclaim,
}

var allFaultClasses = []FaultClass{
	FaultFatalStorage,
	FaultTransient,
	FaultCallerValidation,
}

// TestExpectedFailureEnforcement verifies the strict typed Stage 1.2 / 1.8 guard:
//   - Only a matching typed *contractViolation passes an xfailed ID.
//   - An expected failure that starts passing MUST fail with UNEXPECTED PASS.
//   - An unrelated/untyped error (e.g. fixture/setup error before fault injection)
//     MUST fail loudly even on xfailed run/idem cells.
//   - A mismatched violationCode or missing ExpectedSubstring MUST fail loudly.
func TestExpectedFailureEnforcement(t *testing.T) {
	xfails := map[string]ExpectedFailure{
		"demo/known-bug": {
			Stage:             "Stage 2.6a",
			ExpectedCode:      ViolLatchClearedOnRetry,
			ExpectedSubstring: "cleared by post-fatal",
			Reason:            "synthetic xfail",
		},
		"demo/missing-code": {
			Stage:  "Stage 2.6a",
			Reason: "misconfigured empty ExpectedCode",
		},
	}

	// 1. Known bug still fails with exact matching typed violation -> passes with EXPECTED FAILURE log.
	failMsg, logMsg := evalExpectation(xfails, "demo/known-bug",
		newViolation(ViolLatchClearedOnRetry, "UnhealthyError() was cleared by post-fatal retry"))
	require.Empty(t, failMsg)
	require.Contains(t, logMsg, "EXPECTED FAILURE")
	require.Contains(t, logMsg, string(ViolLatchClearedOnRetry))

	failMsg, _ = evalExpectation(xfails, "demo/known-bug", errors.Join(
		newViolation(ViolLatchClearedOnRetry, "cleared by post-fatal retry"),
		errors.New("applied an invalid record"),
	))
	require.Contains(t, failMsg, "MISMATCHED FAILURE")

	// 2. Known bug suddenly passes -> MUST fail with UNEXPECTED PASS!
	failMsg, _ = evalExpectation(xfails, "demo/known-bug", nil)
	require.Contains(t, failMsg, "UNEXPECTED PASS")

	// 3. Unrelated/untyped error (e.g. setup/fixture error before fault injection)
	// on an xfailed ID -> MUST FAIL loudly and NEVER be absorbed!
	failMsg, _ = evalExpectation(xfails, "demo/known-bug", fmt.Errorf("unrelated fixture error before fault injection"))
	require.Contains(t, failMsg, "MISMATCHED FAILURE")

	// 4. Same test directly against an xfailed run/idem cell in errorMatrixExpectedFailures:
	// an unrelated fixture error MUST fail loudly!
	for _, id := range []string{"errmatrix/run/Read/FatalStorage", "errmatrix/run/health-api", "errmatrix/idem-mem/Read/Transient", "errmatrix/idem-pebble/Checkpoint/FatalStorage"} {
		failMsg, _ = evalExpectation(errorMatrixExpectedFailures, id, fmt.Errorf("injected pre-fault fixture failure"))
		require.Contains(t, failMsg, "MISMATCHED FAILURE", "xfailed cell %s must reject untyped fixture errors", id)
	}

	// 5. Wrong typed violationCode -> MUST fail with MISMATCHED VIOLATION CODE!
	failMsg, _ = evalExpectation(xfails, "demo/known-bug",
		newViolation(ViolMissingHealthAPI, "shard does not expose HealthCheckStore"))
	require.Contains(t, failMsg, "MISMATCHED VIOLATION CODE")

	// 6. Right violationCode but wrong detail substring -> MUST fail with MISMATCHED VIOLATION DETAIL!
	failMsg, _ = evalExpectation(xfails, "demo/known-bug",
		newViolation(ViolLatchClearedOnRetry, "different detail message"))
	require.Contains(t, failMsg, "MISMATCHED VIOLATION DETAIL")

	// 7. Misconfigured xfail with empty ExpectedCode -> MUST fail loudly!
	failMsg, _ = evalExpectation(xfails, "demo/missing-code",
		newViolation(ViolLatchClearedOnRetry, "whatever"))
	require.Contains(t, failMsg, "MISCONFIGURED XFAIL")

	// 8. Unknown failure -> MUST fail!
	failMsg, _ = evalExpectation(xfails, "demo/not-expected", fmt.Errorf("regression"))
	require.Contains(t, failMsg, "unexpected failure")

	// 9. Clean pass on non-xfailed check -> passes cleanly.
	failMsg, logMsg = evalExpectation(xfails, "demo/clean", nil)
	require.Empty(t, failMsg)
	require.Empty(t, logMsg)
}

// TestErrorClassMatrix runs the Stage 1.8 12-cell error class matrix
// ({FatalStorage, Transient, CallerValidation} x {Apply, Read, Checkpoint, Reclaim})
// across all 7 engine factories.
func TestErrorClassMatrix(t *testing.T) {
	for fIdx, factory := range allFactories() {
		factory := factory
		t.Run(factory.Name, func(t *testing.T) {
			t.Run("HealthAPI", func(t *testing.T) {
				h := factory.New(t, HarnessOptions{
					ShardID: uint32(490 + fIdx),
					Seed:    uint64(490 + fIdx),
				})
				var err error
				if _, ok := h.UnhealthyError(); !ok {
					err = newViolation(ViolMissingHealthAPI,
						"backend %s does not expose HealthCheckStore.UnhealthyError()", factory.Name)
				}
				checkExpectation(t, errorMatrixExpectedFailures,
					fmt.Sprintf("errmatrix/%s/health-api", factory.Name), err)
			})
			for pIdx, path := range allFaultPaths {
				for cIdx, class := range allFaultClasses {
					path := path
					class := class
					cellName := fmt.Sprintf("%s/%s", path, class)
					shardID := uint32(500 + fIdx*20 + pIdx*4 + cIdx)
					t.Run(cellName, func(t *testing.T) {
						err := runErrorMatrixCell(t, factory, shardID, path, class)
						cellID := fmt.Sprintf("errmatrix/%s/%s/%s", factory.Name, path, class)
						checkExpectation(t, errorMatrixExpectedFailures, cellID, err)
					})
				}
			}
		})
	}
}

func openSeededPrimaryForMatrix(t *testing.T, factory Factory, shardID uint32) ShardHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	h := factory.New(t, HarnessOptions{
		ShardID:        shardID,
		Clock:          clk,
		Seed:           uint64(shardID*17 + 3),
		StartFenced:    false,
		CommitTracking: false,
	})
	h.Store().Unfence(1)
	bLSN, err := h.Store().AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, h.Store().FlushWAL())
	require.NoError(t, h.AdvanceAndApply(ctx, bLSN))

	// Seed one baseline committed write so reads, checkpoints, and reclaims have
	// real state before fault injection.
	h.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		h.Store().SetCommittedLSN(rec.LSN)
		return nil
	}))
	require.NoError(t, h.Put(ctx, "baseline-key", "baseline-val"))
	_, dur, _, _ := h.Store().WALState()
	require.NoError(t, h.AdvanceAndApply(ctx, dur))
	return h
}

func runErrorMatrixCell(t *testing.T, factory Factory, shardID uint32, path FaultPath, class FaultClass) error {
	t.Helper()
	ctx := context.Background()
	h := openSeededPrimaryForMatrix(t, factory, shardID)
	defer h.ClearAllFaults()

	switch class {
	case FaultFatalStorage:
		return runFatalStorageCell(t, ctx, h, path)
	case FaultTransient:
		return runTransientCell(t, ctx, h, path)
	case FaultCallerValidation:
		return runCallerValidationCell(t, ctx, h, path)
	default:
		t.Fatalf("unknown fault class %q", class)
		return nil
	}
}

func unsupportedFault(h ShardHarness, path FaultPath, class FaultClass) error {
	return newViolation(ViolFaultInjectionUnsupported, "no injector for %s/%s/%s", h.FactoryName(), path, class)
}

func requireFault(t *testing.T, h ShardHarness, path FaultPath, class FaultClass, fault FaultHandle, err error) {
	t.Helper()
	require.Positive(t, fault.Hits(), "%s/%s/%s fault did not fire", h.FactoryName(), path, class)
	want := faultErrorForClass(h.EngineKind(), class)
	switch {
	case class == FaultTransient && path == PathApply && h.EngineKind() == EngineRun:
		want = engine.ErrIndexFull
	case class == FaultFatalStorage && h.EngineKind() == EngineRun && (path == PathCheckpoint || path == PathReclaim):
		want = runcold.ErrColdHalted
	case class == FaultFatalStorage:
		want = errors.Unwrap(want)
	}
	require.ErrorIs(t, err, want, "%s/%s/%s returned the wrong error", h.FactoryName(), path, class)
}

// nonFatalHealth returns a violation when a non-fatal error latched the shard
// health.  a backend with no health latch returns nil here.  the HealthAPI
// subtest of TestErrorClassMatrix records that gap as its own expected failure.
func nonFatalHealth(h ShardHarness, path FaultPath) error {
	uErr, ok := h.UnhealthyError()
	if !ok {
		return nil
	}
	if uErr != nil {
		return newViolationWrap(ViolNonFatalLatchedHealth, uErr, "nonfatal error on %s latched UnhealthyError()", path)
	}
	return nil
}

// probeTicks is how many clock steps a retry probe advances.  each step is
// longer than the longest applier backoff, so a background retry loop runs at
// most once per step.
const probeTicks = 10

// maxAttemptsPerTick bounds the storage calls that the retries of one clock
// step can make.  one applier retry can look up the cold index more than once.
// a retry loop with no backoff makes thousands of calls in one step.
const maxAttemptsPerTick = 5

// advanceProbeClock moves the shard clock forward one probe step and gives
// background goroutines real time to run the work the step wakes.
func advanceProbeClock(h ShardHarness) {
	h.Clock().Advance(200 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Millisecond)
	for time.Now().Before(deadline) {
		runtime.Gosched()
	}
}

// probeFatalRetry keeps the fatal fault armed, wakes every background loop,
// and runs the failed path again.  it returns a violation when the shard sends
// the failed operation to storage again.
func probeFatalRetry(ctx context.Context, h ShardHarness, path FaultPath, fault FaultHandle) error {
	start := fault.Hits()
	for i := 0; i < probeTicks; i++ {
		advanceProbeClock(h)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch path {
	case PathApply:
		_ = h.AdvanceAndApply(probeCtx, 0)
	case PathCheckpoint:
		_, _ = h.Checkpoint(probeCtx)
	case PathReclaim:
		_ = h.Reclaim(probeCtx)
	}
	if retries := fault.Hits() - start; retries > 0 {
		return newViolation(ViolFatalRetried,
			"fatal %s error reached storage %d more times after the first failure", path, retries)
	}
	return nil
}

// runFatalStorageCell verifies:
//  1. Setup succeeds (any setup error fails immediately via require.NoError).
//  2. Injecting a fatal storage error on `path` fires and returns the injected
//     error, and latches UnhealthyError() when the backend has a health latch.
//  3. With the fault still armed, apply, checkpoint and reclaim do not send the
//     failed operation to storage again (checked under the "/no-retry" ID).
//  4. Clearing the underlying fault does NOT clear the latch.
//  5. Apply, Checkpoint, and Reclaim STOP after the fatal error (they do not
//     advance A/K/F).
func runFatalStorageCell(t *testing.T, ctx context.Context, h ShardHarness, path FaultPath) error {
	t.Helper()
	id := fmt.Sprintf("errmatrix/%s/%s/%s", h.FactoryName(), path, FaultFatalStorage)
	var triggerApply func(context.Context) (uint64, error)
	if path == PathApply {
		var err error
		triggerApply, err = h.PrepareForApplyFault(ctx)
		require.NoError(t, err, "setup PrepareForApplyFault must succeed")
	}
	if path == PathRead {
		require.NoError(t, h.PrepareForReadFault(ctx, "read-target", "read-val"),
			"setup PrepareForReadFault must succeed")
	}
	if path == PathCheckpoint || path == PathReclaim {
		// Stage one more committed record so checkpoint/reclaim has real work to flush.
		require.NoError(t, h.Put(ctx, "ckpt-target", "ckpt-val"), "setup seed ckpt put must succeed")
		_, dur, _, _ := h.Store().WALState()
		require.NoError(t, h.AdvanceAndApply(ctx, dur), "setup seed ckpt apply must succeed")
	}

	fault, supported := h.InjectFault(path, FaultFatalStorage, -1)
	if !supported {
		return unsupportedFault(h, path, FaultFatalStorage)
	}
	defer fault.Clear()

	// Trigger the target path while the sticky fatal fault is armed.
	var opErr error
	switch path {
	case PathApply:
		_, opErr = triggerApply(ctx)
	case PathRead:
		_, _, opErr = h.Read(ctx, "read-target")
	case PathCheckpoint:
		_, opErr = h.Checkpoint(ctx)
	case PathReclaim:
		opErr = h.Reclaim(ctx)
	}

	// pebble retries failed SST writes internally.  the foreground flush
	// can succeed even when the injector saw the write fail.  a nil result
	// is only correct when every committed overlay entry reached Pebble.
	if h.FactoryName() == "idem-pebble" && (path == PathCheckpoint || path == PathReclaim) && opErr == nil {
		require.True(t, h.MidBatchOverlayEmpty(),
			"%s returned nil but committed overlay entries are not in Pebble", path)
		require.Positive(t, fault.Hits())
	} else {
		requireFault(t, h, path, FaultFatalStorage, fault, opErr)
	}

	uErr, hasHealth := h.UnhealthyError()
	var healthErr error
	switch {
	case !hasHealth:
		// the HealthAPI subtest records the missing latch.  the rest of the
		// cell still checks the error, the retries and the watermarks.
	case uErr == nil:
		healthErr = newViolation(ViolFatalDidNotLatchHealth,
			"UnhealthyError() == nil after fatal storage error on %s (opErr=%v, hits=%d)", path, opErr, fault.Hits())
	default:
		requireFault(t, h, path, FaultFatalStorage, fault, uErr)
	}

	if path != PathRead {
		checkExpectation(t, errorMatrixExpectedFailures, id+"/no-retry", probeFatalRetry(ctx, h, path, fault))
	}

	fault.Clear()
	beforePost := h.Watermarks()

	// the read fixture already has a checkpoint.  stage another write
	// so that a working applier and checkpoint have data to process.
	postCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := h.Put(postCtx, "post-fatal-key", "post-fatal-val"); err == nil {
		_, dur, _, _ := h.Store().WALState()
		_ = h.AdvanceAndApply(postCtx, dur)
	} else if triggerApply != nil {
		_, _ = triggerApply(postCtx)
	} else if beforePost.A < beforePost.C {
		_ = h.AdvanceAndApply(postCtx, beforePost.C)
	}
	_, _ = h.Checkpoint(postCtx)
	_ = h.Reclaim(postCtx)
	require.NoError(t, postCtx.Err(), "post-fault operations did not finish")

	afterPost := h.Watermarks()
	progress := fatalProgress{
		Apply:      afterPost.A > beforePost.A,
		Checkpoint: afterPost.HasK && afterPost.K > beforePost.K,
		Reclaim:    afterPost.HasF && afterPost.F > beforePost.F,
	}
	require.Equal(t, errorMatrixExpectedFailures[id].ProgressAfterFatal, progress,
		"unexpected progression after fatal error on %s (%s -> %s)", path, beforePost, afterPost)
	require.Equal(t, beforePost.R, afterPost.R)
	require.GreaterOrEqual(t, afterPost.A, beforePost.A)
	require.GreaterOrEqual(t, afterPost.K, beforePost.K)
	require.GreaterOrEqual(t, afterPost.F, beforePost.F)
	if progress.Apply {
		require.Equal(t, beforePost.C+1, afterPost.A)
	}
	if progress.Checkpoint {
		require.Equal(t, afterPost.A, afterPost.K)
	}
	if progress.Reclaim {
		require.Equal(t, afterPost.A+1, afterPost.F)
	}

	uErrAfter, stillHasHealth := h.UnhealthyError()
	require.Equal(t, hasHealth, stillHasHealth)
	if hasHealth {
		if healthErr != nil {
			require.NoError(t, uErrAfter, "fatal error was first reported after removing the fault")
			return healthErr
		}
		if uErrAfter == nil {
			return newViolation(ViolLatchClearedOnRetry,
				"UnhealthyError() was cleared by post-fatal write/apply/checkpoint/reclaim on %s (latch must be sticky)", path)
		}
		requireFault(t, h, path, FaultFatalStorage, fault, uErrAfter)
	}
	if afterPost.A > beforePost.A {
		return newViolation(ViolFatalDidNotStopApply,
			"apply A advanced after fatal error on %s (%d -> %d)", path, beforePost.A, afterPost.A)
	}
	if afterPost.HasK && afterPost.K > beforePost.K {
		return newViolation(ViolFatalDidNotStopCheckpoint,
			"checkpoint K advanced after fatal error on %s (%d -> %d)", path, beforePost.K, afterPost.K)
	}
	if afterPost.HasF && afterPost.F > beforePost.F {
		return newViolation(ViolFatalDidNotStopReclaim,
			"reclaim F advanced after fatal error on %s (%d -> %d)", path, beforePost.F, afterPost.F)
	}
	return nil
}

// runTransientCell verifies:
//  1. Setup succeeds (any setup error fails immediately via require.NoError).
//  2. The injected transient fault fires (fault.Hits() > 0) and fails the target op.
//  3. A transient error NEVER latches UnhealthyError().
//  4. During the fault, A and K do not advance past the failing operation.
//  5. Once the fault clears, the shard recovers cleanly and UnhealthyError() stays nil.
func runTransientCell(t *testing.T, ctx context.Context, h ShardHarness, path FaultPath) error {
	t.Helper()
	var triggerApply func(context.Context) (uint64, error)
	if path == PathApply {
		var err error
		triggerApply, err = h.PrepareForApplyFault(ctx)
		require.NoError(t, err, "setup PrepareForApplyFault must succeed")
	}
	if path == PathRead {
		require.NoError(t, h.PrepareForReadFault(ctx, "read-trans", "read-trans-val"),
			"setup PrepareForReadFault must succeed")
	}
	if path == PathCheckpoint || path == PathReclaim {
		require.NoError(t, h.Put(ctx, "ckpt-trans", "ckpt-trans-val"), "setup seed ckpt put must succeed")
		_, dur, _, _ := h.Store().WALState()
		require.NoError(t, h.AdvanceAndApply(ctx, dur), "setup seed ckpt apply must succeed")
	}

	// Arm a sticky transient fault so we can observe the stalled state, then clear
	// it manually to verify recovery.
	fault, supported := h.InjectFault(path, FaultTransient, -1)
	if !supported {
		return unsupportedFault(h, path, FaultTransient)
	}
	defer fault.Clear()

	before := h.Watermarks()
	var targetLSN uint64
	var opErr error
	switch path {
	case PathApply:
		targetLSN, opErr = triggerApply(ctx)
	case PathRead:
		_, _, opErr = h.Read(ctx, "read-trans")
	case PathCheckpoint:
		_, opErr = h.Checkpoint(ctx)
	case PathReclaim:
		opErr = h.Reclaim(ctx)
	}

	requireFault(t, h, path, FaultTransient, fault, opErr)
	healthErr := nonFatalHealth(h, path)
	during := h.Watermarks()
	require.Equal(t, before.A, during.A, "transient error on %s changed A", path)
	require.Equal(t, before.R, during.R, "transient error on %s changed R", path)
	require.Equal(t, before.F, during.F, "transient error on %s changed F", path)
	if path == PathApply && targetLSN > 0 {
		require.Less(t, during.A, targetLSN,
			"apply A advanced to %d (>= target %d) during active transient fault", during.A, targetLSN)
	}
	if before.HasK {
		require.Equal(t, before.K, during.K,
			"checkpoint K advanced (%d -> %d) during active transient fault", before.K, during.K)
	}
	if path != PathRead {
		id := fmt.Sprintf("errmatrix/%s/%s/%s/retry-bound", h.FactoryName(), path, FaultTransient)
		checkExpectation(t, errorMatrixExpectedFailures, id, probeTransientRetry(t, h, path, fault, before))
	}

	// Clear transient fault and verify the shard recovers cleanly!
	fault.Clear()
	switch path {
	case PathApply:
		if targetLSN > 0 {
			require.NoError(t, h.AdvanceAndApply(ctx, targetLSN),
				"recovery AdvanceAndApply(%d) failed after transient fault cleared", targetLSN)
			after := h.Watermarks()
			require.GreaterOrEqual(t, after.A, targetLSN,
				"apply A=%d did not recover to targetLSN=%d after transient fault cleared", after.A, targetLSN)
		} else {
			recovLSN, err := triggerApply(ctx)
			require.NoError(t, err, "recovery triggerApply failed after transient fault cleared")
			after := h.Watermarks()
			require.Greater(t, recovLSN, uint64(0))
			require.GreaterOrEqual(t, after.A, recovLSN,
				"apply A=%d did not recover to recovLSN=%d after transient fault cleared", after.A, recovLSN)
		}
	case PathRead:
		got, ok, err := h.Read(ctx, "read-trans")
		require.NoError(t, err, "recovery Read failed after transient fault cleared")
		require.True(t, ok, "recovery Read must find read-trans")
		require.Equal(t, "read-trans-val", got)
	case PathCheckpoint:
		_, err := h.Checkpoint(ctx)
		require.NoError(t, err, "recovery Checkpoint failed after transient fault cleared")
	case PathReclaim:
		require.NoError(t, h.Reclaim(ctx), "recovery Reclaim failed after transient fault cleared")
	}

	uErrAfter, _ := h.UnhealthyError()
	require.NoError(t, uErrAfter, "health after transient recovery on %s", path)
	return healthErr
}

// probeTransientRetry keeps the transient fault armed and moves the clock
// probeTicks steps.  more than maxAttemptsPerTick storage calls in a step
// returns a violation, because only a retry loop with no backoff makes them.  a retry that moves A,
// K or F fails the test.
func probeTransientRetry(t *testing.T, h ShardHarness, path FaultPath, fault FaultHandle, before Watermarks) error {
	t.Helper()
	start := fault.Hits()
	for i := 0; i < probeTicks; i++ {
		advanceProbeClock(h)
	}
	retries := fault.Hits() - start
	after := h.Watermarks()
	require.Equal(t, before.A, after.A, "A moved during transient retries on %s", path)
	require.Equal(t, before.K, after.K, "K moved during transient retries on %s", path)
	require.Equal(t, before.F, after.F, "F moved during transient retries on %s", path)
	if retries > maxAttemptsPerTick*(probeTicks+1) {
		return newViolation(ViolTransientRetryUnbounded,
			"transient %s error was retried %d times in %d clock steps", path, retries, probeTicks)
	}
	return nil
}

// runCallerValidationCell verifies:
//  1. Setup succeeds (any setup error fails immediately via require.NoError).
//  2. A caller validation error fires (fault.Hits() > 0 when injected) and reaches the caller.
//  3. It NEVER retries as transient and NEVER latches UnhealthyError().
//  4. It changes NO shard state (watermarks unchanged, baseline key intact).
func runCallerValidationCell(t *testing.T, ctx context.Context, h ShardHarness, path FaultPath) error {
	t.Helper()
	var triggerApply func(context.Context) (uint64, error)
	if path == PathApply {
		var err error
		triggerApply, err = h.PrepareForApplyFault(ctx)
		require.NoError(t, err, "setup PrepareForApplyFault must succeed")
	}
	if path == PathRead {
		require.NoError(t, h.PrepareForReadFault(ctx, "read-val-key", "read-val-data"),
			"setup PrepareForReadFault must succeed")
	}
	if path == PathCheckpoint || path == PathReclaim {
		require.NoError(t, h.Put(ctx, "ckpt-val-key", "ckpt-val-data"), "setup seed ckpt put must succeed")
		_, dur, _, _ := h.Store().WALState()
		require.NoError(t, h.AdvanceAndApply(ctx, dur), "setup seed ckpt apply must succeed")
	}

	before := h.Watermarks()
	if path == PathRead {
		if reader, ok := h.(interface{ ReadInvalid(context.Context) error }); ok {
			want := kvstore.ErrInvalidKey
			if h.EngineKind() == EngineQueue {
				want = stqueue.ErrInvalidArg
			}
			require.ErrorIs(t, reader.ReadInvalid(ctx), want)
		}
	}
	if path == PathApply {
		_, invalidErr := h.PutInvalid(ctx)
		want := map[EngineKind]error{
			EngineRun:   engine.ErrOutOfMemory,
			EngineIdem:  statestore.ErrInvalidArg,
			EngineKV:    kvstore.ErrInvalidKey,
			EngineQueue: stqueue.ErrInvalidArg,
		}
		require.ErrorIs(t, invalidErr, want[h.EngineKind()])
		require.Equal(t, before, h.Watermarks(), "invalid input changed the shard before staging")
	}

	fault, supported := h.InjectFault(path, FaultCallerValidation, 1)
	var violation error
	var target uint64
	var opErr error
	if !supported {
		violation = unsupportedFault(h, path, FaultCallerValidation)
		uErr, _ := h.UnhealthyError()
		require.NoError(t, uErr, "invalid input latched a health error")
	} else {
		defer fault.Clear()
		switch path {
		case PathRead:
			_, _, opErr = h.Read(ctx, "read-val-key")
		case PathApply:
			target, opErr = triggerApply(ctx)
		case PathCheckpoint:
			_, opErr = h.Checkpoint(ctx)
		case PathReclaim:
			opErr = h.Reclaim(ctx)
		}
		fault.Clear()
		if path == PathApply && opErr == nil {
			require.Equal(t, 1, fault.Hits())
			require.Greater(t, target, before.A)
			require.Equal(t, target, h.Watermarks().A)
			violation = newViolation(ViolValidationRetriedAsTransient,
				"CallerValidation error on Apply was retried as transient at LSN %d", target)
			require.NoError(t, nonFatalHealth(h, path))
		} else {
			requireFault(t, h, path, FaultCallerValidation, fault, opErr)
			violation = nonFatalHealth(h, path)
		}
	}

	after := h.Watermarks()
	if supported && path == PathApply {
		// the injector runs after commit.  staging and persistence can
		// advance even though the apply attempt failed.
		if opErr != nil {
			require.Equal(t, before.A, after.A, "caller validation error on Apply mutated A")
		}
		require.Equal(t, before.R, after.R, "caller validation error on Apply mutated R")
		require.Equal(t, before.K, after.K, "caller validation error on Apply mutated K")
		require.Equal(t, before.F, after.F, "caller validation error on Apply mutated F")
	} else {
		require.Equal(t, before, after, "caller validation error on %s changed watermarks", path)
	}

	// Verify baseline key is still intact and readable after caller validation error.
	got, ok, err := h.Read(ctx, "baseline-key")
	require.NoError(t, err, "baseline read after CallerValidation error on %s", path)
	require.True(t, ok, "baseline-key missing after CallerValidation error on %s", path)
	require.Equal(t, "baseline-val", got)
	return violation
}

// TestQueueTransientApplyEscalation drives more than 50 background retries of
// a transient cold index read error.  the queue applier must retry with
// backoff, must not latch UnhealthyError, must report ApplyStalled after its
// retry bound, and must clear the stall and apply the record when the fault
// ends.
func TestQueueTransientApplyEscalation(t *testing.T) {
	ctx := context.Background()
	for idx, factory := range allFactories() {
		if factory.Kind != EngineQueue {
			continue
		}
		factory := factory
		shardID := uint32(800 + idx)
		t.Run(factory.Name, func(t *testing.T) {
			err := runQueueTransientEscalation(t, ctx, factory, shardID)
			cellID := fmt.Sprintf("errmatrix/%s/Apply/TransientEscalation", factory.Name)
			checkExpectation(t, errorMatrixExpectedFailures, cellID, err)
		})
	}
}

func runQueueTransientEscalation(t *testing.T, ctx context.Context, factory Factory, shardID uint32) error {
	t.Helper()
	h := openSeededPrimaryForMatrix(t, factory, shardID)
	defer h.ClearAllFaults()

	triggerApply, err := h.PrepareForApplyFault(ctx)
	require.NoError(t, err, "setup PrepareForApplyFault must succeed")

	fault, supported := h.InjectFault(PathApply, FaultTransient, -1)
	require.True(t, supported, "%s must support FaultTransient on PathApply", factory.Name)
	defer fault.Clear()

	// Stage and commit one cold-dependent record; initial attempt hits retry #1.
	before := h.Watermarks()
	targetLSN, trigErr := triggerApply(ctx)
	requireFault(t, h, PathApply, FaultTransient, fault, trigErr)
	require.Greater(t, targetLSN, before.A)

	// Drive >50 consecutive timer-driven background applier retries by advancing
	// SimClock past applierMaxBackoff (100ms) on each retry step. Count retries
	// explicitly via background clock-driven steps so synchronous foreground
	// FlushPendingReplicatedContext calls (which do not increment the background
	// applier's retry counter) cannot mask the 50-retry escalation.
	const wantRetriesWhenFixed = 55
	staller, ok := h.(interface{ ApplyStalled() bool })
	require.True(t, ok, "%s must report an apply stall", factory.Name)
	require.False(t, staller.ApplyStalled(), "apply is stalled after one transient retry")
	bgRetries := 0
	ticks := 0
	hitsBeforeTicks := fault.Hits()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if uErr, hasHealth := h.UnhealthyError(); hasHealth && uErr != nil {
			break
		}
		if bgRetries >= wantRetriesWhenFixed {
			break
		}
		prevHits := fault.Hits()
		ticks++
		h.Clock().Advance(200 * time.Millisecond)
		// Wait briefly for the background applier goroutine to execute the woken
		// retry step before advancing SimClock again.
		stepDeadline := time.Now().Add(50 * time.Millisecond)
		for time.Now().Before(stepDeadline) {
			if fault.Hits() > prevHits {
				bgRetries++
				break
			}
			if uErr, _ := h.UnhealthyError(); uErr != nil {
				break
			}
			runtime.Gosched()
			time.Sleep(100 * time.Microsecond)
		}
	}

	hits := fault.Hits()
	require.GreaterOrEqual(t, hits, 50,
		"expected at least 50 consecutive transient apply retries to fire on %s, got hits=%d bgRetries=%d",
		factory.Name, hits, bgRetries)

	during := h.Watermarks()
	require.Equal(t, before.A, during.A, "A changed during transient retries")
	require.Equal(t, before.K, during.K, "K changed during transient retries")
	uErr, hasHealth := h.UnhealthyError()
	require.True(t, hasHealth, "%s must expose HealthCheckStore.UnhealthyError()", factory.Name)
	if uErr != nil {
		return newViolationWrap(ViolTransientBecameFatalAfterRetries, uErr,
			"transient apply error escalated to fatal UnhealthyError after %d retries (bgSteps=%d)", hits, bgRetries)
	}

	// Once Stage 2.6a removes the 50-retry fatal escalation, verify we drove >50
	// background retries with UnhealthyError()==nil and then recover cleanly when cleared.
	require.Greater(t, bgRetries, 50, "must drive strictly >50 consecutive background transient retries without latching fatal")
	// each clock step wakes the applier once.  more calls than
	// maxAttemptsPerTick in a step means the applier retries with no backoff.
	require.LessOrEqual(t, fault.Hits()-hitsBeforeTicks, maxAttemptsPerTick*(ticks+1),
		"applier made %d attempts in %d clock steps", fault.Hits()-hitsBeforeTicks, ticks)
	require.True(t, staller.ApplyStalled(), "applier passed its retry bound and did not report a stall")
	fault.Clear()
	h.Clock().Advance(200 * time.Millisecond)
	require.NoError(t, h.AdvanceAndApply(ctx, targetLSN),
		"recovery AdvanceAndApply(%d) failed after >50 transient retries cleared", targetLSN)
	after := h.Watermarks()
	require.GreaterOrEqual(t, after.A, targetLSN,
		"apply A=%d did not recover to targetLSN=%d after >50 transient retries", after.A, targetLSN)
	uErrAfter, _ := h.UnhealthyError()
	require.NoError(t, uErrAfter, "UnhealthyError must remain nil after transient recovery")
	require.Eventually(t, func() bool { return !staller.ApplyStalled() }, 2*time.Second, time.Millisecond,
		"apply stall stays set after the applier recovered")
	return nil
}

// TestMidBatchPartialApplyRetainsStaged verifies the Stage 1.8 mid-batch apply
// contract: when a fault hits in the middle of a multi-record committed batch,
// unapplied records remain staged, A stops before the failing record, and once
// the transient fault clears, ALL 3 records (1, 2, AND 3) apply completely with
// exact values and every published outcome is accounted for.
func TestMidBatchPartialApplyRetainsStaged(t *testing.T) {
	ctx := context.Background()
	for idx, factory := range allFactories() {
		factory := factory
		shardID := uint32(900 + idx)
		t.Run(factory.Name, func(t *testing.T) {
			h := openSeededPrimaryForMatrix(t, factory, shardID)
			if !h.SupportsMidBatchApplyFault() {
				checkExpectation(t, errorMatrixExpectedFailures,
					fmt.Sprintf("errmatrix/%s/midbatch", factory.Name),
					newViolation(ViolFaultInjectionUnsupported,
						"%s applies each record before commit and has no multi-record apply batch", factory.Name))
				return
			}

			spec, err := h.PrepareMidBatchApply(ctx)
			require.NoError(t, err)
			require.Len(t, spec.Records, 3)
			require.Len(t, spec.Effects, 3)

			h.ResetMidBatchTracking()

			// Arm sticky mid-batch transient fault so record 1 applies cleanly and
			// record 2 fails.
			fault := h.InjectMidBatchApplyFault(FaultTransient, 1, -1)
			defer fault.Clear()

			targetLSN := spec.Records[2].LSN
			require.NoError(t, h.Store().ApplyReplicatedWithCommit(spec.Records, targetLSN))
			require.NoError(t, h.WAL().PersistCommittedLSN(shardID, targetLSN))

			// Trigger apply while record 2 fails with a transient error.
			applyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			applyErr := h.AdvanceAndApply(applyCtx, targetLSN)
			cancel()
			requireFault(t, h, PathApply, FaultTransient, fault, applyErr)

			// Assert A stopped strictly BEFORE record 2 (at record 1's LSN) and
			// never skipped ahead to record 3!
			during := h.Watermarks()
			require.Equal(t, spec.Records[0].LSN, during.A,
				"A must stop at record 1 (%d) before failing record 2 (%d); got A=%d (%s)",
				spec.Records[0].LSN, spec.Records[1].LSN, during.A, during)

			// On KV, verify record 1 is readable and exactly 1 engine apply outcome
			// (record 1's LSN) completed so far.
			if factory.Kind == EngineKV {
				got1, ok1, rErr := h.Read(ctx, spec.Effects[0].Key)
				require.NoError(t, rErr)
				require.True(t, ok1, "record 1 key %q must be readable once applied", spec.Effects[0].Key)
				require.Equal(t, spec.Effects[0].Val, got1)
				require.Equal(t, []uint64{spec.Records[0].LSN}, h.MidBatchAppliedLSNs(),
					"KV engine must have applied only record 1 before fault clears")
			}
			// On Queue, WithTable rejects primary reads with ErrFenced while an
			// active apply error blocks record 2, ensuring unapplied records 2..3
			// cannot be observed before recovery.
			if factory.Kind == EngineQueue {
				for _, eff := range spec.Effects[1:] {
					_, ok, rErr := h.Read(ctx, eff.Key)
					require.ErrorIs(t, rErr, engine.ErrFenced,
						"queue primary read while mid-batch apply error active must reject with ErrFenced")
					require.False(t, ok)
				}
			}

			// Check health latch during transient mid-batch fault (KV latches
			// lastApplyErr on any non-canceled apply error until Stage 2.6a).
			uErr, hasHealth := h.UnhealthyError()
			require.True(t, hasHealth)
			midBatchXfailID := fmt.Sprintf("errmatrix/%s/midbatch-transient-no-latch", factory.Name)
			var healthCheckErr error
			if uErr != nil {
				healthCheckErr = newViolationWrap(ViolNonFatalLatchedHealth, uErr,
					"transient mid-batch apply fault latched UnhealthyError()")
			}
			checkExpectation(t, errorMatrixExpectedFailures, midBatchXfailID, healthCheckErr)

			// Clear fault and verify records 2 and 3 remained staged and now apply cleanly!
			fault.Clear()
			if factory.Kind == EngineQueue {
				h.Clock().Advance(200 * time.Millisecond)
			}
			require.NoError(t, h.AdvanceAndApply(ctx, targetLSN))

			after := h.Watermarks()
			require.Equal(t, targetLSN, after.A,
				"after fault clears, staged records 2..3 must apply completely through %d; got A=%d",
				targetLSN, after.A)
			assertLSNOrder(t, "midbatch-recovered", h, RolePrimary)
			require.True(t, h.MidBatchOverlayEmpty(),
				"deferred overlay must be drained after recovery so reads hit applied engine state")

			// Verify ALL 3 records (1, 2, AND 3!) are present with exact values!
			// Dropping record 2 on retry fails immediately here.
			verifiedEffects := 0
			for i, eff := range spec.Effects {
				got, ok, rErr := h.Read(ctx, eff.Key)
				require.NoError(t, rErr, "read record %d key %q after recovery", i+1, eff.Key)
				require.True(t, ok, "record %d key %q (LSN=%d) missing after mid-batch recovery", i+1, eff.Key, eff.LSN)
				require.Equal(t, eff.Val, got, "record %d key %q value mismatch after mid-batch recovery", i+1, eff.Key)
				verifiedEffects++
			}
			require.Equal(t, 3, verifiedEffects, "all 3 mid-batch record effects must be verified")

			// Verify exact per-record engine apply outcome count on KV (all 3 LSNs applied!).
			if factory.Kind == EngineKV {
				wantLSNs := []uint64{spec.Records[0].LSN, spec.Records[1].LSN, spec.Records[2].LSN}
				require.Equal(t, wantLSNs, h.MidBatchAppliedLSNs(),
					"KV engine must publish all 3 apply outcomes in exact LSN order (dropping record 2 fails)")
			}

			// On Queue, ALSO verify foreground client outcome publication across a
			// mid-batch transient fault on record 2 (all 3 concurrent callers receive
			// their exact published EnqueueResp outcomes — count == 3!).
			if factory.Kind == EngineQueue {
				verifyQueueMidBatchForegroundOutcomes(t, ctx, factory, shardID+50)
			}
		})
	}
}

// verifyQueueMidBatchForegroundOutcomes ties each client reply to its WAL
// record.  goroutine start order does not determine the LSN.
func verifyQueueMidBatchForegroundOutcomes(t *testing.T, ctx context.Context, factory Factory, shardID uint32) {
	t.Helper()
	h := openSeededPrimaryForMatrix(t, factory, shardID)
	defer h.ClearAllFaults()

	// Spill a cold item so coldItemCount > 0 and every Enqueue apply hits ColdIndex.GetItem.
	require.NoError(t, h.PrepareForReadFault(ctx, "midbatch-fg-cold-seed", "cold-payload"))

	// Hold all 3 staged writes inside ReplicationHook until all 3 are staged in
	// WAL + overlay, so they form one 3-record committed batch when released.
	h.Store().EnableCommitTracking(true)
	var (
		hookMu     sync.Mutex
		stagedRecs []wal.Record
		allStaged  = make(chan struct{})
		release    = make(chan struct{})
	)
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h.Store().SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		hookMu.Lock()
		stagedRecs = append(stagedRecs, cloneWALRecord(rec))
		if len(stagedRecs) == 3 {
			close(allStaged)
		}
		hookMu.Unlock()
		<-release
		return nil
	}))

	type fgOutcome struct {
		idx     int
		key     string
		val     string
		outcome PutOutcome
		err     error
	}
	resCh := make(chan fgOutcome, 3)
	for i := 0; i < 3; i++ {
		i := i
		k := fmt.Sprintf("midbatch-fg-q-%d", i+1)
		v := fmt.Sprintf("midbatch-fg-val-%d", i+1)
		go func() {
			out, err := h.PutWithOutcome(ctx, k, v)
			resCh <- fgOutcome{idx: i, key: k, val: v, outcome: out, err: err}
		}()
	}

	select {
	case <-allStaged:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 3 foreground Queue writes to stage")
	}

	hookMu.Lock()
	records := append([]wal.Record(nil), stagedRecs...)
	hookMu.Unlock()
	byKey := make(map[string]uint64, len(records))
	minLSN, maxLSN := records[0].LSN, records[0].LSN
	for _, rec := range records {
		minLSN = min(minLSN, rec.LSN)
		maxLSN = max(maxLSN, rec.LSN)
		muts, err := queueengine.DecodeMutations(nil, rec.Payload)
		require.NoError(t, err)
		require.Len(t, muts, 1)
		byKey[string(muts[0].ItemID)] = rec.LSN
	}
	require.Len(t, byKey, 3)
	require.Equal(t, minLSN+2, maxLSN)
	require.Equal(t, maxLSN, h.Watermarks().S)

	// Arm sticky mid-batch transient fault after 1 record BEFORE releasing commit!
	fault := h.InjectMidBatchApplyFault(FaultTransient, 1, -1)
	defer fault.Clear()

	// Advance committed LSN to maxLSN BEFORE releasing callers from ReplicationHook
	// so callers enter waitOverlayOutcome with committed >= lsn.
	h.Store().SetCommittedLSN(maxLSN)
	require.NoError(t, h.WAL().PersistCommittedLSN(shardID, maxLSN))
	unblock()

	// Collect all 3 foreground outcomes while record 2's transient fault is active:
	//   - Record 1 (minLSN) MUST publish a clean Applied outcome (err==nil, LSN==minLSN).
	//   - Records 2 and 3 MUST NOT falsely acknowledge (must return ErrMutationOutcomeUnknown,
	//     Applied==false) while remaining staged in the overlay for retry.
	var (
		appliedCount   int
		ambiguousCount int
		seenKeys       = make(map[string]string, 3)
	)
	for len(seenKeys) < 3 {
		select {
		case res := <-resCh:
			require.Contains(t, byKey, res.key)
			require.NotContains(t, seenKeys, res.key)
			seenKeys[res.key] = res.val
			if res.err == nil {
				require.Equal(t, byKey[res.key], res.outcome.LSN)
				require.True(t, res.outcome.Applied, "successful foreground reply for %q must report Applied=true", res.key)
				require.Equal(t, minLSN, res.outcome.LSN,
					"only record 1 (LSN=%d) may acknowledge while record 2 fault is active; %q acked LSN=%d",
					minLSN, res.key, res.outcome.LSN)
				appliedCount++
			} else {
				require.Greater(t, byKey[res.key], minLSN)
				require.False(t, res.outcome.Applied, "errored foreground reply for %q must not report Applied=true", res.key)
				require.ErrorIs(t, res.err, stqueue.ErrMutationOutcomeUnknown,
					"unapplied committed record %q must return ErrMutationOutcomeUnknown, got: %v", res.key, res.err)
				ambiguousCount++
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for all 3 foreground replies (got %d/3)", len(seenKeys))
		}
	}
	require.Equal(t, 1, appliedCount, "exactly record 1 must publish Applied outcome while record 2 fails")
	require.Equal(t, 2, ambiguousCount, "records 2 and 3 must return ErrMutationOutcomeUnknown while record 2 fails")
	require.Greater(t, fault.Hits(), 0, "foreground mid-batch fault on record 2 must fire")
	require.Equal(t, minLSN, h.Watermarks().A, "foreground mid-batch A must stop at first record %d", minLSN)

	// Clear fault and wake applier; staged records 2..3 MUST now apply completely
	// and all 3 items MUST be readable with exact values!
	fault.Clear()
	h.Clock().Advance(200 * time.Millisecond)
	require.NoError(t, h.AdvanceAndApply(ctx, maxLSN))
	require.Equal(t, maxLSN, h.Watermarks().A, "all 3 staged foreground records must apply after fault clears")

	verifiedFG := 0
	for k, wantVal := range seenKeys {
		got, ok, err := h.Read(ctx, k)
		require.NoError(t, err)
		require.True(t, ok, "foreground mid-batch key %q missing after recovery", k)
		require.Equal(t, wantVal, got)
		verifiedFG++
	}
	require.Equal(t, 3, verifiedFG, "all 3 foreground mid-batch items must be present after recovery")
}
