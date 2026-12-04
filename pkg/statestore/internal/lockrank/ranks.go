// Package lockrank gives each mutex of the KV path a place in one lock
// order.  a build with the tag lockrank panics when a goroutine locks two
// of them against that order, so a test on one goroutine finds a deadlock
// that needs two goroutines to occur.  a build without the tag uses plain
// sync mutexes.
package lockrank

// the ranks, in lock order.  a goroutine that has a lock of one rank locks
// only the ranks below it in this file, and never a second lock of the same
// rank.  the array length of a rank is its place in the order.
// TestRanksAreInOrder fails when the lengths do not go up by one.
type (
	// KVSweep is Table.smu.  Sweep keeps it locked while Log.Finish locks KVShard.applyMu.
	KVSweep [1]struct{}
	// KVReclaim is KVShard.reclaimMu.
	KVReclaim [2]struct{}
	// KVApply is KVShard.applyMu.
	KVApply [3]struct{}
	// KVReplicated is Table.rmu.
	KVReplicated [4]struct{}
	// KVCommit is Table.cmu.
	KVCommit [5]struct{}
	// KVStripe is the mu of one stripe of Table.  a goroutine never has two of them.
	KVStripe [6]struct{}
	// KVQueue is Table.qmu.  a write keeps it locked while Log.Stage locks KVShard.stageMu.
	KVQueue [7]struct{}
	// KVStage is KVShard.stageMu.
	KVStage [8]struct{}
	// KVApplyState is KVShard.applyStateMu.
	KVApplyState [9]struct{}
	// KVCommitWait is KVShard.commitWaitMu.
	KVCommitWait [10]struct{}
	// KVUnfence is KVShard.unfenceMu.
	KVUnfence [11]struct{}
	// KVHook is KVShard.hookMu.
	KVHook [12]struct{}
	// KVWaiter is KVShard.waiterMu.
	KVWaiter [13]struct{}
	// KVTail is KVShard.tailMu.
	KVTail [14]struct{}
)
