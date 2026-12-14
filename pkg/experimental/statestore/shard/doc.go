// Package shard manages the WAL, replication and recovery for KV and queue
// shards.  each engine owns its records and decides how to apply them.
//
// # commit and visibility
//
// the engine holds its ordering lock across [Log.Stage] and the insertion into
// its overlay.  otherwise the WAL and the overlay can put two writes in
// different orders.  the engine releases the lock before [Log.Finish] waits
// for replication.
//
// a successful write is committed and visible to later reads.  KV reads the
// committed overlay while the backing store catches up.  queue callers wait
// for the table to apply the record and publish the result.
//
// a follower can commit only the local records it verified in the leader's
// term.  when a batch exceeds the memory budget, the follower can still commit
// a prefix it already verified.  this lets the engine free space without
// accepting the rejected batch.
//
// # WAL and engine progress
//
// [Watermarks] uses the names in spec/ShardLSN.tla.
// [Watermarks.CheckLSNOrder] checks their order.
//
// S is the last LSN assigned by the WAL and D is the last LSN synced
// locally.  Q is the commit point the primary's replicator decides.  with
// commit forwarding enabled, the replicator publishes the store commit point C
// before it wakes callers.
//
// P is the commit point saved in a synced WAL batch or wal.ckpt.  on a
// buffered primary, follower syncs can let C pass D.  P cannot pass D because
// the local WAL must contain the records it marks committed.
//
// A covers complete records applied to the engine.  K covers records in a
// durable engine checkpoint.  a partial record holds back both A and K so
// replay can finish it.
//
//	K <= A <= C <= S
//	K <= P <= C
//	P <= D <= S
//
// when the primary reports Q, C <= Q <= S.  synchronous writes also require
// Q <= D.  followers and synchronous primaries require C <= D.
//
// KV requires A <= P because each apply writes outside the WAL.  queue can
// apply in memory ahead of P, but a spill or checkpoint cannot pass P.
//
// R is the first LSN needed for replay according to wal.ckpt.  F is the lowest
// LSN the running shard needs to keep.  a snapshot pin can lower F without
// changing R.
//
// both R and F are at most K + 1.  [Runtime.ReclaimWAL] checks the pins again
// before it publishes F.  forgetting a shard releases F and preserves P and R
// for recovery.
//
// # fencing and truncation
//
// [Runtime.Fence] blocks primary writes and changes stageGen.  it keeps staged
// records and leaves resetGen unchanged so a waiter can still identify an
// applied result.
//
// [Runtime.Truncate] changes both stageGen and resetGen.  a later write can
// reuse a discarded LSN, so [RecordID] also includes the term and stageGen.  a
// waiter must discard its view of the old records when resetGen changes.
//
// the anchor must cover committed records, checkpoints and any partial work
// the engine cannot undo.  otherwise replay can omit a change that already
// reached storage.
//
// # recovery and snapshot installation
//
// recovery checks the engine files against the WAL before it prunes cold
// data.  if the files are ahead of D, recovery quarantines them.  if the WAL
// lacks the prefix after K, the shard needs a snapshot.
//
// [InitialCommit] bounds the recovered commit point by D when replication
// tracks commits.  a local shard without commit tracking uses D.  replay
// applies records through C and retains the remaining durable records until
// commit or truncation.
//
// [InitialFloor] uses R when wal.ckpt has a replay position.  zero means there
// is no position, so recovery keeps records starting at K + 1.
//
// an install marker tells the next process that the local files are
// incomplete.  [Runtime.ResetFromSnapshot] verifies the snapshot LSN and
// resets the WAL and its checkpoint before removing the marker.  a failed
// install leaves the shard fenced.
//
// # errors
//
// [ClassifyEngineOp] treats an unknown apply error as fatal because skipping a
// committed record makes replicas disagree.  [ClassifyRead] requires an
// explicit storage failure to stop the shard.
//
// a transient apply error leaves the record available for retry.
// [Runtime.ApplyStalled] reports failures while retries continue.
// a deferred checkpoint leaves the reclaim floor in place.
//
// a completed snapshot install clears a shard's storage error.  a halt of the
// shared WAL still affects every shard on the node.
package shard
