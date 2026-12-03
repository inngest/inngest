---
TITLE: State Store Availability Verification
AUTHOR: Tony HB
STATUS: Paused
---

# State store availability verification

Status as of 2026-12-03: paused until milestone M3 is green and the follow-on work in
[Sequencing](#sequencing) is done. Check every file and line reference below against the code
before you start, because the code will have moved.

## Context

`pkg/statestore` is a replicated, in-memory run state store. It is built from these parts:
- PacificA replication: a Raft configuration table, plus primary/backup data replication;
- a per-replica event loop with a single task slot;
- a run engine with a WAL, a cold tier, aux spill and snapshots;
- an idempotency store.

Milestone M3 hardened it through 13 review rounds. Reviewers, mutation testing, TLA+ and
everystate model checking, trace conformance and differential oracles found and fixed more than
100 correctness bugs.

Today's verification is strong on **safety under clean failures**. It is weak on **availability
under partial failures and timing**. The last review round found three availability bugs that
no layer caught. They were fixed as part of M3, see [Evidence](#evidence). This plan closes that
class of gap in a systematic way, the same way the replica-determinism oracle closed the "replicas
diverge" class for the data plane.

## Sequencing

Once M3 is green:
1. **Benchmarks** of the state store.
2. **A real client integration**, with the executor using the store end to end.
3. **A refactor that moves executor logic out of the store.** Idempotency keys, TTLs and
   finalization-claim semantics move into a layer above the storage mechanics, so clients choose
   keys and TTLs and the storage stays abstract.
4. **This plan.**

Step 3 is likely to change the apply and replay paths and the claim and idempotency code. That is
part of why this plan waits. Items 3 and 4 below depend on the shape of the report and RPC paths
after that refactor.

## Evidence

These were found in review round 13, on HEAD db3e6fec2 plus a working diff. All three are
availability bugs: no safety violation, just shards without a writable primary.

| ID | Bug | Why no layer caught it |
|---|---|---|
| H1 | One fsync error halts the node WAL (`wal.go` ~2357). Nothing in `cluster/` looked at that. The primary kept renewing its lease and reporting `Open=true`, so `PlanElect` (`controller.go` ~599-651) never failed it over. Every shard on the node rejected writes until a restart. | The specs model a crash as a process stopping, with no "node alive, storage dead" state. Fault injection checks state correctness, not whether the cluster moves away from a broken node. The gates check safety only. |
| H2 | The report loop called a frozen Raft leader over TCP on `n.nodeCtx`, which has no deadline. It waited for the 30 s read timeout while the lease lasts 1.5 s. `Watch` and the sync-promotion propose did the same, and the propose ran while `reconcileMu` was locked. | Every test uses `MemTransport` or the sim network, where a partitioned peer fails at once instead of hanging. No check compares RPC timeouts against `LeaseTTL`. |
| M1 | After an aborted transfer, the same-term `CmdConfirmTermBarrier` gave up after about 1.5 s, and nothing retried it, so the shard waited for a re-election. In one version the transfer RPC also blocked for the whole retry, and `TestPrepareTransferNotRePromotedByUnrelatedTableVersionBump` hung for about 1 run in 40. | The spec models the confirm as an action that eventually succeeds under fairness, which hides any code that gives up. The fix's test covered only a fast retry, not an outage longer than the retry window. |

Repros are kept outside the repo, in `/Users/thb/prj/inngest/statestore-m3-review/repro-round13/r15-control/`:
- `r15_wal_halt_test.go`
- `r15_report_stall_test.go`
- `r15_confirm_abort_test.go`
- `r15_helpers_test.go`

Their `overlay.json` files hold old absolute paths, so rebuild them before you use them. The
review write-ups are in that folder as `review-round13-blind-control.md` and
`review-round13-verify.md`.

**The pattern.** All three are "fails slowly or partially" cases: a node that is alive with dead
storage, a peer that hangs instead of refusing, and an outage longer than a retry window. Every
existing layer checks safety, or clean crash and partition faults.

## Current verification layers (what already exists)

| Layer | Location | Covers | Does not cover |
|---|---|---|---|
| TLA+ protocol spec | `cluster/spec/StateStoreProtocol.tla`, plus focused cfgs Commit, Failover, Transfer, ExpandShrink and Reach | Safety: commit rule, elections, transfer abort, expand and shrink. The focused cfgs finish exhaustively, and the bug cfgs prove each invariant has teeth. | Timing, partial failures, ambiguous Raft results, exhaustive liveness |
| TLA+ actor spec | `cluster/spec/ReplicaActor.tla` and its bug cfgs | The event loop: one task slot, stale completions, deposition wait, catchup against truncate | Retry or give-up policies, timeouts |
| TLA+ peer and engine specs | `ReplicatorPeer.tla`, `EnginePipeline.tla` and their bug cfgs | Replicator per-peer state; the engine commit, flush and reclaim pipeline | Availability |
| Trace conformance | `TestEverystateTraceConformance`, `TestActorConform*` (chaos seeds behind `-statestore.actor.conform.chaos`) | Real runs match the specs | Only what the specs model |
| Go model checker | `TestProtocolBoundedModelChecker` | Protocol safety with the real `PlanElect` | Liveness |
| Oracles | `engine/oracle_differential_test.go` (faults on by default), `cluster/oracle_idem_differential_test.go` | The committed-prefix state of one engine or idem store | Multiple replicas, availability |
| Determinism oracles | `engine/oracle_replica_determinism_test.go`, `cluster/oracle_idem_determinism_test.go` | Replicas reach the same state under different local schedules, crashes and clock skew | Availability, the control plane |
| Purity lint | `engine/apply_purity_test.go`, `cluster/apply_purity_test.go`, `internal/puritycheck` | No local clock, local counter or randomness in apply or replay | Deadlines, RPC paths |
| Gates | `TestGate*`, chaos (`-statestore.chaos.seeds`), linearizability (`-statestore.lin.seeds`) | Safety and linearizability under crashes and clean partitions | Availability, partial failures |
| Mutation testing | Last run in round 12 | Reverts of 25 of 25 ledger fixes were caught | Availability fixes were not in that run |

## Work items

### 1. Partial-failure injection in the cluster sim (about 1-2 h)

- **fsync failure on a live node.** Use per-node fault wrappers around the WAL, cold and aux
  `sys.FileStore`. Reuse the shape of `engine/oracle_faultfs_test.go`. The node process keeps
  running while its storage returns errors or halts.
- **Hanging peers.** Add a mode to `MemTransport` and `sim` net where a call is accepted and
  never answered until the caller's context ends. It must respect deadlines, which is how it
  catches H2-class bugs. Keep the existing "refuse at once" mode.
- **Slow disks.** Add latency on fsync and write, on the sim clock, per node.
- **Acceptance:** each fault kind can be turned on per node and per time window from the chaos and
  buggify gates. The H1 and H2 repros reproduce through these faults with the fixes reverted.

### 2. Availability oracle in the chaos gate (about 1-2 h, after item 1)

- **After faults stop:** every shard has a writable primary within a bound. A writable primary
  means a test write commits.
- **During a single-node fault:** shards with no replica on that node stay writable all the time.
  Shards with a replica there recover within the bound.
- **The bound:** derive it from config, for example `LeaseTTL + MaxDrift + election delay +
  margin`. Do not use a magic number. Make it strict enough to catch H1, H2 and M1, and loose
  enough not to flake. Use seeds and sim time only, never wall clock.
- **Acceptance:** with each of the H1, H2 and M1 fixes reverted, the oracle fails. With the fixes,
  it passes 400 or more seeds.

### 3. Deadline lint (about 1 h)

- This is a Go AST test in the style of `internal/puritycheck`.
- **Entry points:**
  - the report loop;
  - lease renewal;
  - `Coordinator.Watch` and `Propose` call sites;
  - the transfer RPCs;
  - the confirm and promotion proposes;
  - the forwarders (`proposeForward`, the leader-timeout shrink).
- **Flag** any network call (`transport.Call`, `Propose`, `Watch`, `Report`) whose context does
  not get a deadline (`context.WithTimeout` or `WithDeadline`) on its way from the entry point.
  Above all, flag `n.nodeCtx` or `context.Background()` passed straight in.
- **Also flag** a network call made while `reconcileMu` or a replica lock is locked.
- Keep a small allowlist, with a reason for each entry.
- The lint should also make sure the deadline comes from `LeaseTTL`, at least for the lease and
  report paths.
- **Acceptance:** it flags the H2 call sites when the H2 fix is reverted by overlay. Make the lint
  overlay-aware: the purity lint today uses `go/packages` and ignores `go test -overlay`.

### 4. Local fatal conditions must reach the report (about 1-2 h, production code)

- **The design rule.** Any local condition that stops a replica from serving correctly must show
  up in its node report, so the controller elects elsewhere. Conditions:
  - a halted WAL;
  - a store that stays fenced outside a planned transfer;
  - a disk error on cold or aux;
  - quarantine or needs-catchup;
  - a task that is stuck past a bound.

  H1's fix covers the halted WAL. This item makes the rule general, and gives each condition a
  test.
- **Check** that the controller's `unhealthyReport` (`controller.go`) treats each condition as
  unhealthy, and that the replica closes and stops renewing its lease.
- **Acceptance:** one test per condition. Each shows the shard gets a writable primary on another
  node within the availability bound.
- **Decided for M3 (2026-12-03):** a halted WAL makes the replica report `!Open`, not
  `NeedsCatchup`, so a broken disk does not attract catchup streams. Failover takes about 4.6 s.
  The cost is that a follower on the halted node can still be elected, and the controller elects
  elsewhere only after its promotion fails.
- **Follow-up:** add an explicit `WALHalted` (or general unhealthy) flag to `NodeReport`. The
  controller can then skip that node in elections at once, without starting catchup.
- **Also decided for M3:** each attempt to one Raft address ends after `LeaseTTL/3`, then the next
  address is tried. With a 1.5 s lease, that fits all three voters of a 3-node Raft cluster inside
  one lease window when the cached leader drops traffic. Do not loosen it to `LeaseTTL/2`.

### 5. TLA+ liveness that can fail (about 2-3 h)

- **In `StateStoreProtocol.tla`:**
  - let Raft propose results be ambiguous: rejected, timed out, or applied with the reply lost,
    repeatedly, then recover;
  - add a node state "alive, storage failed";
  - model the confirm retry as it is implemented, including any backoff and give-up rule.
- **Liveness property:** under weak fairness on recovery steps only, eventually every shard has a
  serving primary. Check it exhaustively on a small config, not only by simulation.
- **Bug cfgs:** "confirm gives up" and "halted storage reports healthy" must produce liveness
  counterexamples.
- **Acceptance:** TLC and everystate agree. The bug cfgs fail. The fixed model passes.

### Parallelism

- Items 1 and 2 are one stream (2 needs 1).
- Items 3 and 5 can run alongside them; they touch only tests and specs.
- Item 4 changes production report paths, so do it after the executor-logic refactor settles
  those paths.
- Wall clock with parallel agents: about 2.5-3 h. Serial: about 7-10 h.

## Related open items (check status before starting)

These were open at the end of review round 13. Some may be fixed by the time this plan starts.
- **A reused RunID loses its committed idempotency key (high, round 13, a regression).** The
  restore keeps expired keys, and an old same-run entry is treated as covering the new key
  (`wal_codec.go` ~2401, `aux_spill.go` ~1882 and ~1226, `aux.go` ~1098). Fix: a same-run entry
  covers the key only if it is live or its expiry is at or past the key's expiry. Repros are in
  `repro-round13/r15-data` and `r15-verify`.
- **Every restart loads every expired idempotency key of cold runs (medium).** The diff also
  removed the "no disk reads at startup" assertions from three `fix3` tests.
- **The determinism oracle tracks a key's age wrongly when a run is re-created.** That causes
  false failures. A fixed copy is in `repro-round13/r15-verify/repro/oracle_replica_determinism_bornfix_test.go`.
  Gate the oracle at 2000 or more seeds; the RunID regression only shows above 200.
- **Fixes whose tests pass with the fix reverted:**
  - the Delete and Migrate halves of C1 (tests in `repro-round13/r15-verify/repro/r15_c1_gap_test.go`);
  - each half of H2 on its own;
  - morning fixes 4 and 5 (`RebuildFromWALAll` endLSN, the `claimReleaseWaitCh` broadcast);
  - 1b and 1c (the `newerHot` removal);
  - the C1 `plannedTransferLSN` backstop;
  - the C2 `BarrierLSN` gate;
  - U-6, the `needStop` fan-out;
  - L1, which is caught in only 9 of 300 runs.
- **The `follower.go` edits were never applied** (`markVerifiedLocked` at about line 841, and
  skipping the anchor check for a stale same-term truncate). Decide first. The first edit
  conflicts with a deliberate choice: lowering `verifiedLSN` after a skipped stale truncate lets
  the next copy of that truncate run when the primary's anchor list is sparse.
- **Lows from round 13:**
  - a replayed Create on a tombstone slot drops a WAL pin (unreachable in a live cluster);
  - a snapshot can wait until the next commit after a spill error;
  - a follower clock more than 1 h ahead sweeps live claims (the `followerExpiryGrace` design
    limit);
  - `FlushPeers` on the remote transfer path has no deadline;
  - a sync promotion that is retrying its confirm restarts on every new table version.
- **Out of scope for the store, a recommendation only.** Executor finish effects
  (`pkg/execution/executor/finalize.go`) are at-most-once today. If the executor crashes after it
  takes the finalization claim, the finish events are lost. The preferred direction is
  at-least-once:
  - a short claim TTL with a done marker;
  - delete state after publish;
  - a loser returns a retryable error;
  - a deterministic `function.finished` ID, so the runner drops resends.

  The executor-logic refactor in [Sequencing](#sequencing) is the natural place to revisit this.

## References

All of these are outside the repo, in `/Users/thb/prj/inngest/statestore-m3-review/`:
- `crit-ledger.md`: every critical and high finding of rounds 10-13, with its fix, regression
  test and model.
- `fix-plan-round10.md`: the decisions and approvals for the M3 fix rounds.
- `review-round12-*.md`, `review-round13-*.md`: the last two review rounds.
- `fix-reports/`: one report per fix workstream.
- `repro-round10/`, `repro-round13/`: repro tests and mutation diffs.
