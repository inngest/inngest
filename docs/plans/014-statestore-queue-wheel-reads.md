---
TITLE: Bound cold wheel reads during queue follower replay
STATUS: Active
---

# Bound cold wheel reads during queue follower replay

Fix the repeated reads first.  Batch wheel misses and keep physical locations
useful after compaction.  Ship those changes independently of scheduling,
admission and memory policy so the next soak can measure their effects.

## Evidence

- [x] Check the mixed workload, node samples and replica placement.
  The generator sends 16 × 320 items of 4 KiB to one pointer at one due time
  95 seconds ahead.  This is 20 MiB of payload.  The initial L1 bucket spans
  a minute and can include other pointers.  In the December 17 UTC samples
  for storm 7, n0 and n2 reached 56.21 and 56.69 MiB at 05:38:56.
  At 05:39:06 n3 served 30 claims/s with a 4,880 ms p99.  The saved shard
  tables place shard 37 on these three nodes with n3 as primary.
  The node metric sums queue overlays.  The 2 GiB budget divided among 36
  mounted shards gives 56.89 MiB each.  The samples alone cannot attribute
  all those bytes to shard 37 or measure time spent waiting on that shard.
- [x] Reproduce a stale hint with one dropped item and with zero drops.
  At `a04748184`, temporary Go tests used aligned SimFS reads and
  `Stats().BytesRead` deltas.  For the last 64 items of the second dedicated
  wheel block, the original hints cost 0.266 MiB.  Removing one interior
  item cost 259.164 MiB on the next lookup with the old hints.  An age
  rewrite with all items alive cost 259.391 MiB.  One traversal of that
  replacement segment found all 64 in 4.121 MiB.
- [x] Replay lean claims through two local tables with separate Pebble indexes.
  Enqueue 5,120 distinct items with equal due times.  Replicate the enqueue
  records, call `spillFutureUpTo` and `FlushUpTo` on the follower, then run
  three `MaintainCold` passes before any claim.  Advance the clock 96 seconds,
  promote only on the primary and replay 160 batches of 32.  Check every
  lease token, ID, constraint key, payload and the final run tracker digest.
  The two runs differed only in the age window.  The shorter window forced
  six block reclamations and left every Pebble hint unchanged.

| Follower replay experiment | Cold reads during claims |
| --- | ---: |
| Default 100,000 LSN window, no relocation | 743.5 MiB |
| 10 LSN window, age rewrites, zero trims | 9,717.2 MiB |
| Same rewrites with a temporary grouped L1 scan | 3,054.2 MiB |

The grouped experiment covered one known due time and known mutation LSNs.
It reduced reads by 3.2× in this fixture.  A single batch can touch several
blocks and successive batches can reread them.  These are simulated byte
counts.  The live read volume, exact rewrite trigger and end-to-end speedup
remain unmeasured.  The supplied follower stack identifies the scan path.
A block epoch alone does not identify the reason for a rewrite.

## P0. Bound reads and repair hints

- [x] Add [the read regression](../../pkg/experimental/statestore/queue/engine/cold/inspect_wheel_batch_test.go)
  and [the follower replay](../../pkg/experimental/statestore/queue/engine/cold_storm_test.go).
  The CI case replays 256 items.  The benchmark uses all 5,120.
  Per-shard debug output includes `queue_overlay_bytes`, `queue_overlay_budget`,
  `queue_cold_reads` and `queue_defrag`.  The counters distinguish missing,
  bypassed, obsolete and live but unsuccessful hints.  Inspection bytes
  also include peeks and position estimates.  Defrag counters report rewrite
  reasons, survivors, drops, successful hint updates and time spent on repairs.
- [x] Batch phase 3 in
  [ReadItemsBatch](../../pkg/experimental/statestore/queue/engine/cold/inspect.go).
  Group by virtual shard and bucket across pointers.  Snapshot one level
  at a time from L3 down to L0 because items can cascade during a read.
  Reuse the FIFO matcher and restore prior candidates after a defrag restart.
  Keep the scalar search for singletons and unknown due times.
- [x] Test the last 64 items of a sealed block after a single drop and
  after an age rewrite with zero drops.  Require less than 5 MiB and one
  traversal with stale or absent hints.  Cover mixed levels, duplicate
  requests, staging slabs, shared slots, promotion, cancellation, corruption
  and concurrent compaction.
- [x] Use a four-page initial read for an isolated dedicated hint.  Nearby
  hints share a 64-page read.  A page miss cannot exclude the whole block.
  When the mutation LSN is unknown, bypass even a valid hint and find the
  newest eligible copy across FIFO and wheel.  This costs more for those
  callers.  Lean claim replay supplies the mutation LSN.
- [x] Collect replacement pages and slots in
  [defrag.go](../../pkg/experimental/statestore/queue/engine/cold/defrag.go)
  after each segment swap, including installed slots on a partial failure.
  Keep up to 4,096 locations per pass and no payloads.  Excess moves use
  fallback.  Match live, non-shallow wheel and FIFO records by item, group,
  pointer, shard, due time, enqueue LSN and mutation LSN.  The previous
  location can be stale or absent.
- [x] [Repair hints](../../pkg/experimental/statestore/queue/engine/cold_relocation.go)
  under the cold gate after accounting for drops.  Write item and group
  records in one fresh staged epoch, abort on error, publish on success
  and advance the writable epoch.  The scrub can reclaim older locations
  for the same logical copy once a checkpoint covers the replacement.
  An unlocked lookup retries if a checkpoint overtakes its index view.
- [x] Exercise checkpoint recovery on each side of publication, failed
  writes, cancellation, newer mutations, shared destinations and block reuse.
  The EveryState repair model checked 159,010 distinct states for logical
  copy selection and retirement.  The negative control omitted the mutation
  check and violated `InvColdIndexMatchesCold`.  Go tests cover physical
  movement and concurrent reads.
- [x] Defer optional dedicated wheel rewrites below 25% dead once for
  five seconds.  Rotate blocks with empty scans across FIFO, shared and
  wheel candidates.  Preserve mandatory age rewrites and scrub barriers
  so tombstone collection can advance.

## P1. Limit the impact of a slow follower

- [x] Bound [follower apply](../../pkg/experimental/statestore/queue/engine/shard_adapter.go)
  at 256 overlay records per call.  Include control-only gaps up to the
  next record and pass the same target through the entire apply.  Test
  disabled background apply, partial records, reset, recovery from faults
  and synchronous drains.
- [x] Validate ordinary admission without the table commit mutex or shared
  decode storage.  Check current overlay use after validation.  Malformed
  records still return errors at capacity.  Resets and truncations use
  ordered accounting under the mutex.  Test rejection before WAL append.
- [x] Prefer healthy primaries in
  [ClaimWorkNode](../../pkg/experimental/statestore/cluster/node_queue_wake.go)
  after checking nonce replay.  Allow one probe per degraded shard.  For a
  required peer's overlay rejection, keep the shard deprioritized through
  the last rejected LSN even if a smaller retry succeeds.  Timeouts and
  repeated transport failures use the first uncommitted LSN in the batch.
  Recovery follows commit progress.  A new single-record rejection can
  still follow a successful single-record retry.
- [x] Stop on an ambiguous claim.  A claim that timed out after append can
  still commit.  A bounded node-local cache retains ambiguous nonces for
  the requested lease TTL so a lost error reply does not immediately send
  the same nonce to a sibling.  Eviction, expiry and node restart end this
  protection.  Test RF=3 with a blocked required peer and two healthy local
  sibling primaries, pressure combinations, filtered requests and retries.

## Validation and rollout

Three local runs of `BenchmarkFollowerWheelStorm` produced the same byte
counts in each configuration.  The measurements cover cold reads during
claims and exclude maintenance writes, replication latency and hardware
effects.  The forced rewrite case updated 5,120 hints and required no wheel
fallback during replay.

| Simulated follower | Original reads | Updated reads |
| --- | ---: | ---: |
| No forced relocation | 743.5 MiB | 270.0 MiB |
| Age rewrite with zero drops | 9,717.2 MiB | 314.9 MiB |

- [ ] Repeat the RF=3 mixed soak with and without storms under the same
  memory limits, first without injected faults.  Include at least three
  storms per candidate.  Track per-shard inspection bytes, hint outcomes,
  gate time, index size and scrub rate.  A full repair batch writes up to
  8,192 item and group records.  Scrub scans up to 4,096 keys across all
  families per maintenance step, so check for growing index history.
- [ ] Require correct payloads, zero duplicate or lost claims, continued
  checkpoint and tombstone progress, no storm-driven overlay exhaustion or
  commit timeouts, and sustained sibling service.  Record claim, enqueue
  and ack latency alongside apply and commit progress.  Keep WAL and
  on-disk formats unchanged.  Defer elastic staging and equal-time refill
  changes until measured separately.
