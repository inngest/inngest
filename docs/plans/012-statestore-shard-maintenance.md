---
TITLE: State store maintenance and shard runtime simplification
STATUS: Draft
---

# State store maintenance and shard runtime simplification

This work follows the KV and queue extraction in [plan 011](011-statestore-shard-runtime.md).
Keep the work in small commits so the maintenance changes and the runtime changes can
ship independently.  Paths below are relative to `pkg/experimental/statestore`.

## Effort and order relative to plan 011

Start stage 3 of plan 011 as soon as stage 2 is complete.  Snapshot verification
and install ordering do not depend on the node's maintenance decisions.  With
one engineer who knows the runtime, allow 5 to 8 engineer-days for this plan,
including verification.  The estimate excludes the snapshot work in plan 011.

| Work | Engineer-days | When to do it |
| --- | --- | --- |
| 1. Queue eligibility | 1–2 | Can run alongside stage 3.  Keep the pin check behind the queue shard so changes to pin handles stay local. |
| 2. Periodic passes | 1–2 | Follow section 1.  Keep fixes for lost commit notifications independent of the refactor. |
| 3. Runtime construction | 1 | Before stage 4 wires idempotency into the runtime, so it can use the smaller set of choices. |
| 4. Lifecycle state | 2–3 | After stage 3 settles the order of install, reset and WAL registration.  Remove any duplication that remains. |

The largest uncertainty is sharing the flush worker.  If KV and queue need
different completion rules, share only worker ownership and cancellation.
Keep each caller's completion check in its own package.

## Ownership

| Owner | Decision |
| --- | --- |
| Node | When to run a pass, which mounted replica can serve it, how much work to run concurrently and when to sync the shared WAL |
| Queue engine | Whether a leader pass or cold maintenance still has work, including work that becomes due without a write |
| KV engine | Whether keys can still expire and whether apply can consume a saved commit |
| Shard runtime | Which records can be committed, applied and reclaimed, and which operations must finish before a reset or close |

Keep the existing five dirty sets and the separate run and idempotency scan.  Keep
queue scheduling details out of `shard.Engine`.  The node still dispatches typed
operations such as `PromoteDue` and `Sweep`.  It should never inspect a cold block,
cast an engine adapter or interpret engine statistics to schedule a pass.

## 1. Move queue eligibility into the engine

- [ ] Move the decisions in `queueShardHasLeaderWork` and `queueShardHasMaintWork`
  from `cluster/node_queue.go` to `queue/engine` as `Shard.HasLeaderWork()` and
  `Shard.HasMaintenanceWork()`.  Forward them through `cluster.QueueShard`.  Keep
  lease, primary and catch-up checks at the point of dispatch in the node.
- [ ] Have the table answer the questions below from its own state.  Keep snapshot
  pins and pending apply on the queue shard.  Let the cold store report pending
  block work.  Use the same predicates after a pass and when seeding a mounted shard.

| Pass | Work that keeps the shard scheduled |
| --- | --- |
| Queue leader | Pending apply, overlay records, backlog, hot and cold items, delayed or parked items, active leases, pending finalizes and tracked runs |
| Queue maintenance | Active snapshot pins, cold items, tombstones, bulk cancels, deferred cold operations, pending index deletes, aborted epochs, blocks to clean and staging slabs |
| KV sweep | Keys that can expire after an idle interval, including data restored from a checkpoint or snapshot |

- [ ] Keep `ReadyHub` deferrals and claim replay expiry in `cluster.QueueShard`,
  which owns those objects.  Check whether either can outlive the last table
  item.  If so, include it in the wrapper's leader decision and mark the shard
  when that work is created without a WAL write.
- [ ] Avoid `Table.Stats()` and `cold.Stats()` in eligibility checks.  The former
  can enumerate ready pointers for paused scopes.  The latter walks every block
  under the store lock.  Read existing counts and flags first.  Where no cheap
  count exists, keep the shard marked until a maintenance pass confirms it is
  idle.  Exercise block allocation, release, restore and wipe before adding
  another cached count.
- [ ] Keep promotion and mount callbacks cheap.  Mark candidate passes and let
  the worker inspect the table after releasing `Node.mu`.  Use the existing
  table pin while inspecting replaceable storage.  A paused table needs a
  retry.  A closed or unmounted shard needs no further visit.

### Acceptance

The node has no queue eligibility helpers, adapter assertions or
statistics reads for these decisions.  An empty queue with an aborted cold index
epoch still gets cleaned.  A future item becomes ready without a second write.

## 2. Give each periodic pass one scheduling rule

- [ ] Keep `fanoutRuntimeDirty` as the common entry point for writes.  Each pass
  drains its own marks and marks unfinished work again.  Never clear a new mark
  at the end of a pass.  Exercise a write between the last eligibility check
  and return, lease loss followed by reopening, and remount under the same ID.
- [ ] Move the KV data hint from `cluster.KVShard` into the KV table or staging
  object that receives primary and replayed mutations.  Preserve the conservative
  hint across restore.  A control record alone must not start repeated sweeps.
  Keep the sweep cursor in the node and discard it on unmount.
- [ ] In `cluster/node_kv.go`, use the existing `deferredApplyShard` boundary
  for commit work.  Keep the distinction between `HasUnpersistedCommit` and
  `SyncDurableCommitToWAL`.  The former keeps the shard scheduled even when
  the latter cannot advance the WAL yet.
  Let each shard report whether a sync would unblock work and handle the
  notification after a pass.  Move KV tracing into the KV implementation.
  Remove the concrete KV and queue assertions from the shared pass.
- [ ] Preserve one batched `PersistCommittedAll` call per pass.  When a buffered
  primary commits ahead of local durability, retain the mark until the WAL
  catches up.  Publish at most `min(C, D)` to the WAL.  Check again after the
  sync and notify the engine even if the WAL batch already saved the commit.
  Queue spills can need that notification even when apply has finished.
- [ ] Share the pending reclaim check for KV and queue through their existing
  shard methods.  Keep retrying failed passes and checking fenced shards that
  still hold WAL segments.  Preserve the independent run and idempotency paths.

### Acceptance

After work drains, an idle shard receives no repeated visits.
An idle buffered write reaches the backing store without a second mutation.
A lease lapse, pause or snapshot install cannot strand a pending mark.

## 3. Reduce the choices at runtime construction

`shard.RuntimeConfig` has 27 fields at `ef2c1cbf3`.  Start with the two production
constructors, `cluster.OpenKVShard` and `queue/engine.OpenShard`.  Record the
supported behavior before replacing flags.

| Caller | Write becomes visible | Who saves the commit | Who drives apply |
| --- | --- | --- | --- |
| Mounted KV | Committed overlay | Node, before backing store writes | Worker after persistence |
| Standalone KV with immediate apply | Committed overlay | Local finish | Caller |
| Mounted queue | Applied record | Node or runtime before spill or checkpoint | Worker |
| Local queue in `clients/queue/local.go` | Applied record | Same WAL batch as the record | Caller |

- [ ] Derive visibility and the requirement to persist before apply from the
  engine's declared behavior.  Remove those choices from the node.  Keep them
  distinct in the runtime because queue can apply in memory ahead of persistence.
- [ ] Replace `AutoPersist` and `AutoPersistInWAL` with one local commit policy
  covering deferred persistence, explicit sync and commit in the WAL batch.
  Keep replication tracking separate because `Replica` enables it after open.
  Preserve recovery of local records through D and replicated records through C.
- [ ] Replace `ExternalCommitPersist` and `DisableBackgroundApplier` with one
  apply mode.  The caller drives apply, a worker runs on commit, or a worker
  waits for the node to save the commit.  Resolve the mode in each constructor.
  Validate it before recovery and reject an external sync with no owner to
  deliver it.  Retain direct apply for deterministic callers.
- [ ] Resolve the WAL once.  Keep explicit WAL-only and coordinator-backed
  operation.  Check for inconsistent WAL and coordinator inputs before recovery.
  Move the two background apply probes out of the public constructor while
  preserving when they run relative to the apply drain.

### Acceptance

Count the independent settings before and after.  Each remaining
choice has a caller that needs it.  Moving identical flags into a nested struct
does not reduce the count.  Keep the runtime free of KV and queue type switches.

## 4. Remove duplicate lifecycle state

- [ ] Make the runtime the sole owner of the replication hook and read waiter.
  Remove the KV copies and unused accessors after checking their callers.
  Keep the queue and KV error translations at their package boundaries.
- [ ] Extract the common wait and worker ownership from both implementations
  of `FlushPendingReplicatedContext`.  A canceled waiter must leave the shared
  flush running.  Track the worker through `Close` and keep per-caller targets.
  KV checks the applied LSN after every pass.  Queue currently lets the worker's
  first caller return after one attempt while joiners recheck their targets.
  Preserve that distinction in this change and keep each engine's flush work local.
- [ ] Replace repeated clearing of apply errors, retry state and validation LSNs
  in `runtime_apply.go`, `runtime_follower.go` and `runtime_install.go` with a
  helper that requires `applyStateMu`.  Keep fatal storage errors separate.
  Only a completed install clears a shard error.  It cannot clear a shared WAL halt.
- [ ] Share the WAL release after a durable marker in `runtime_fence.go`.
  Preserve P and R when releasing F.  Keep rollback of a failed snapshot install
  separate because it discards the provisional positions.  Keep the ordering of
  marker writes, waiter wakeups and registration visible at each call site.

### Acceptance

A fence retains staged records.  Truncation changes both
generations.  A stale waiter cannot accept a replacement at the same LSN.
Close drains workers without holding locks those workers need.

## Verification for the implementation

- [ ] Cover the eligibility matrix in the engine packages.  Keep scheduling
  and visited-shard assertions in `cluster/node_dirty_passes_test.go`.
  Include a paused scope with evicted pointers and an empty table with only
  pending cleanup.  Confirm eligibility performs no cold reads.
- [ ] Run the existing shard interleaving, lifecycle, WAL guard and conformance
  cases with the race detector and lock ordering checks.  Include cancellation
  after staging, buffered commit before local sync, partial queue apply, marker
  failure, promotion and concurrent flush cancellation.
- [ ] Compare idle visits and pass cost at the same shard counts and active
  fractions as plan 011.  Record the constructor field count, removed duplicate
  fields, allocations and replicated write latency alongside the output of
  `scripts/statestore-lifecycle-duplication.sh`.  Keep the existing load limits.

Run from the repository root after implementation.

```sh
(
  cd pkg/experimental/statestore || exit 1
  go test -race -tags 'lockrank invariants' . ./shard ./wal ./kvstore/engine \
    ./queue/engine ./cluster ./cluster/shardconform
)
scripts/statestore-lifecycle-duplication.sh
scripts/check-plan-status.sh
```
