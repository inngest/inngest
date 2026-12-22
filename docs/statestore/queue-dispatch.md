# Grouped queue dispatch and optional executor credits

[Plan 015](../plans/015-statestore-v2-architecture.md#vertical-slice-implementation-sequence)
keeps single-pointer long polling through Phase 6 Run integration and
Phase 7 cross-engine isolation and recovery.  After Phase 7 passes,
[Phase 8](../plans/015-statestore-v2-architecture.md#phase-8--grouped-claims-and-batched-constraints)
introduces grouped claims and repeats the same tests.  Phase 9 verifies
the release on grouped long polling.  All phases through release work
without executor credits or persistent work streams.

**[Phase 10.6](../plans/015-statestore-v2-architecture.md#106-optional-executor-credits-and-streaming)
is optional, after Phase 9.**  Revisit it only if measurements show wasted
claims, avoidable cold reads or serial RPCs leaving workers idle despite
eligible backlog.  Keep it off by default.  The credit protocol and APIs
below describe a possible follow-up.  The [metadata-first experiment](#optional-107-experiment-with-metadata-first-delivery)
has a separate decision in Phase 10.7.

Adding storage nodes should increase scheduling capacity without multiplying
the work sent to an executor that has only a few free workers.  Make one
manager responsible for all the capacity in a worker pool.  Give storage
nodes permission to send bounded amounts of work from that pool.

Ship grouped claims first.  Then measure how much persistent streaming adds
over pipelined RPCs with the same credit limits.  The API sketches, window
sizes and distribution policy below are proposals.

## How work reaches a worker today

The [cluster scanner](../../pkg/experimental/statestore/adapters/ssqueue/scanner.go)
discovers nodes hosting primary queue shards.  It runs one long poll per
node across the node's primaries.  A [node wake hub](../../pkg/experimental/statestore/cluster/node_queue_wake.go)
wakes parked requests on readiness and topology changes.  The
[TCP transport](../../pkg/experimental/statestore/cluster/tcp/transport.go)
already pools connections.  A job arriving at an idle node can wake a
waiting executor immediately.

| Current clustered path | Default |
| --- | --- |
| Outstanding `ClaimWorkNode` requests per executor per node | 1 |
| Maximum items per response | 32 from one pointer on one shard |
| Concurrent batches being processed per node | 16 |
| Maximum server park interval | 15 s |
| Provisional reservation lifetime | 2 s |
| Confirmation and completion | Batched |

See the [scanner options](../../pkg/experimental/statestore/adapters/ssqueue/options.go)
and [claim protocol](../../pkg/experimental/statestore/queue/claim.go).
The scanner estimates demand from available workers minus the items still
waiting for local admission **on that node**.  It reserves no worker slots
during an idle long poll.  Once a response arrives, it can start another
request while the previous batch goes through admission.

```text
ClaimWorkNode → volatile reservation and payload delivery
              → decode, filters, pause and migration checks
              → worker TryAcquire
              → constraint checks for compatible items
              → confirm accepted leases, release or park rejected items
              → Dispatch → ProcessItem → worker releases slot
```

The actual semaphore limits local execution.  The estimate used to request
work cannot reserve that capacity across nodes.  If eight scanners all see
32 free slots, they can request 256 items at once.  With no intervening
completions, up to 224 items cannot run immediately.  Each may already have
cost a reservation, a cold read, a network transfer, a decode and an unclaim.
Until release or expiry, other executors cannot use that reservation.

There is a second limit.  A single poller issues the next request after the
previous response arrives.  Under continuous backlog, the acquisition ceiling
per executor and node is approximately items per response divided by claim
RPC duration.  These examples exclude admission and execution costs.

| Claim RPC duration | 1 item per response | 32 items per response |
| --- | ---: | ---: |
| 100 µs | 10,000/s | 320,000/s |
| 250 µs | 4,000/s | 128,000/s |
| 500 µs | 2,000/s | 64,000/s |
| 1 ms | 1,000/s | 32,000/s |
| 2 ms | 500/s | 16,000/s |

## What each milestone buys

| Concern | 8.1 grouped RPCs | 10.6 optional credits and streaming |
| --- | --- | --- |
| Many singleton queues | Combine independent pointers in one response | Send consecutive frames while capacity remains |
| Constraint traffic | Batch decisions across backlogs | Limit the number awaiting decisions |
| Busy executor | Keep the existing local semaphore check | Reserve capacity once across all nodes before delivery |
| Cold reads and memory | Bound each response | Bound outstanding work across responses and nodes |
| Idle executor | Keep readiness wakes | Measure the extra delay when a node must request credits |
| Fairness | Preserve per-pointer scheduling and independent denials | Account for service across nodes and partitions |

Neither milestone removes the durable confirmation step or the cost of
replication.  Expect the largest gains under sustained backlog, bursts and
skew.  Measure first-job latency separately because the current parked RPC
already handles idle arrivals efficiently.

### 8.1 Group independent claims

Return `Groups []ClaimGroup` with routing identity, pointer, priority and
items per group.  Bound selection by item count, bytes and elapsed time.
Send available work immediately.  Never wait for a frame to fill.

Batch compatible requests through `CapacityManager.AcquireBatch`.  Preserve
each item's attempt key, throttle semantics and semaphore ownership.  Let
each group finish as its decision becomes available.  A slow or denied group
must leave other groups free to confirm and dispatch.  Route confirmations
by partition and owner.  A shared frame gives no cross-partition atomicity.
Use the existing token checks for each lease.  Release or park each
rejected group according to its own constraint and retry time.

The [Phase 0 Linux scanner experiment](../../pkg/experimental/statestore/benchmarks/phase0/README.md#routing-and-wal-sensitivity)
ran at 16K reservations/s against three constraint processes.  Both variants
sustained the offered rate.

| Acquisition for 32 backlogs | Concurrent | Batched |
| --- | ---: | ---: |
| Frames per group | 11.78 | 1.00 |
| p50 | 721 µs | 696 µs |
| p99 | 1,249 µs | 1,129 µs |

That harness used synthetic claims and stubbed final dispatch.  It supports
batching constraints.  It leaves the end-to-end streaming benefit unmeasured.
The plan's 5× p50 target uses **serial** RPCs as the baseline.

### Phase 8 exit

Use the shared scanner path for single-item and multi-item groups.  Reuse
lease fencing, admission, confirmation recovery, release and worker dispatch.
Repeat the Phase 7 S4 workload with grouped polling.  Compare [variant B
against variant A](#rf3-comparison) during operator-initiated moves,
failover, skew and overload.  Verify L1 fairness across functions on
different partitions, unrelated delivery p99 below 25 ms, lease fencing
and recovery progress.  Require these checks even if the credit experiment
never runs.

## 10.6 Optional delivery with a bounded window

Use one logical bidirectional stream per executor and storage node hosting
eligible primaries.  Stream count is independent of the number of accounts,
functions, partitions and queue keys.  The manager belongs to the worker pool
and covers every scanner and other caller that can consume its slots.

```text
                  Executor worker pool
                          ▲
                       Dispatch
                          ▲
           grouped admission and confirmation
                          ▲
              one global credit manager
               /       /        \       \
           stream A  stream B  stream C  stream D
              ↕         ↕         ↕         ↕
           node A    node B    node C    node D
```

With a grant for 256 jobs, a node can send eight frames of 32 without
waiting for eight claim requests.  Replenishment can overlap delivery.
When the window is empty, keep due metadata available and stop preparing
payloads for that stream.  Preserve the Phase 5 limits on read buffers and
tenant headroom even when a receiver stops reading.

## The three budgets

Start with strict admission.  Each offered item needs both an execution slot
and a provisional credit.  Bound payload bytes separately.  Start with zero
idle grants and [compare a small idle reserve](#idle-nodes) under the same limits.

| Budget | Charge | Return |
| --- | --- | --- |
| Execution | Reserve a real slot before granting permission to send | Unused grant returned, rejection resolved, or worker exits |
| Provisional | Reserve room for an outstanding offer | Unused grant returned, reservation confirmed, released or known expired |
| Inbound bytes | Reserve room for a bounded delivery | Unused bytes returned or the last charged buffer released |

For one pool, count each unit exactly once in each applicable equation.

```text
free slots + unused execution grants + offers in transit or admission
  + confirmed awaiting dispatch + running + other slot users = worker slots

unused provisional grants + unresolved offers ≤ provisional limit

unused byte grants + charged in-flight and retained bytes ≤ inbound limit
```

Unresolved ownership stays charged.  A pending shrink is a request against
the existing balance.  It adds nothing to free capacity.  A sent frame
moves units from unused grants to outstanding work even if the receiver has yet to observe it.
Count rejected items until the applicable resources are safe to return.
A confirmed job can release its provisional credit and keep its execution
slot.  A buffer retained after dispatch still consumes bytes.

Reserve a bounded encoded size before reading cold payloads.  Include
framing, decompression and additional live copies in the memory accounting.
Define an explicit bounded path for a single legal item larger than a normal
frame so it cannot stall the queue or bypass the pool limit.  Keep control
traffic and lease recovery able to progress when the data window is full.

### Example with four nodes

A pool has 1,024 slots, 768 running jobs and no other reservations.  With a
256-item provisional limit, it can grant at most 256 more offers across all
nodes, subject to bytes.  One possible distribution follows.

| Node | Execution grants | Provisional grants |
| --- | ---: | ---: |
| A | 160 | 160 |
| B | 64 | 64 |
| C | 16 | 16 |
| D | 16 | 16 |
| **Total** | **256** | **256** |

A sends 32 jobs across 20 pointers.  After 24 confirmations and eight
resolved denials, 224 execution grants remain unused, 24 slots belong to
accepted jobs, and eight slots are free.  All 32 provisional credits can be
reused.  The eight free slots can go to any eligible node.  A worker exit
returns another slot.  Buffer releases return bytes independently.

Now replay the initial split with A idle and B backlogged.  Ask A to shrink
its 160 slots to 32.  Until A acknowledges, B still has 64.  If A has spent
nothing, it returns 128 and B can grow to 192.  If A committed 48 offers
before applying the shrink, it returns only 112.  B can grow to 176 and A
cannot spend any more.  The 48 offers keep their own reservations.  In
both cases move the matching provisional and byte budgets before sending
more jobs to B.

## Optional package boundary

| Owner | Responsibility |
| --- | --- |
| `queue/credits` | Transport-independent grant accounting, session and delivery fences, shrink, settlement, expiry and simulation.  Expose a policy interface with immutable demand and budget snapshots. |
| Executor integration in `adapters/ssqueue` | Opt in for the whole pool, supply real worker reservations, select and configure the allocation policy, and run admission and dispatch. |
| Storage stream handler | Publish bounded demand summaries, validate grant limits, select eligible work and fairly share it among eligible streams. |
| Queue engine | Own readiness, partition fences, reservations and durable lease transitions for both delivery modes. |

The base queue engine and grouped RPC path must work without a credit
manager.  Keep `queue/credits` independent of transport, executor domain
types and configuration services.  Inject time and events for deterministic
tests.  Keep algorithms that change with deployment policy in the executor.
No credit state belongs in the WAL, snapshots or job records.

With the option absent, allocate no grant tables, hint subscriptions,
credit timers or streams.  A node can serve separate pools in different
modes.  Use one mode per pool.  If a pool changes modes, quiesce issuance,
fence and reconcile outstanding work before switching.  Preserve running
worker ownership.  A broken stream cannot start an independent poller
against the same slots.

## Executor API

Keep the [scanner contract](../../pkg/execution/queue/scanner.go) and the
[processor's dispatch path](../../pkg/execution/queue/processor.go).
The adapter owns delivery, admission and stream management.  Function
execution, lease extension, retries, completion and acknowledgements keep
their existing semantics.  Derive the worker limit from the pool.

The following Go sketches use illustrative limits.  The first call is the
default.  The second opts one worker pool into streaming.  `source` is an
executor-provided [policy configuration source](#configuration-api).

```go
shard, err := ssqueue.NewCluster(client, kvBackend)
```

```go
shard, err := ssqueue.NewCluster(client, kvBackend,
    ssqueue.WithStreamingPush(ssqueue.PushOptions{
        MaxProvisionalItems:  256,
        MaxInboundBytes:      16 << 20,
        MaxItemsPerFrame:     32,
        MaxBytesPerFrame:     256 << 10,
        AdmissionConcurrency: 32,
        PolicySource:         source,
        Policies: map[string]credits.Policy{
            "weighted":    weightedPolicy,
            "round_robin": roundRobinPolicy,
        },
    }),
)
```

Register implementations at executor startup.  Validate the initial
configuration before issuing grants.  If explicit opt-in lacks a valid
initial policy or a supported transport, return a startup error.
Never silently change delivery mode while a pool has outstanding grants.

Add a stream interface beside the existing
[node client](../../pkg/experimental/statestore/adapters/ssqueue/client.go).
Without `WithStreamingPush`, use grouped RPCs.  Keep embedded scanning local.
Use explicit benchmark settings for the experimental pipelined variant.
Both supported modes use the same queue format and lease protocol.
There is no mixed-version wire negotiation.

```go
type StreamingQueueClient interface {
    QueuePrimaryNodeIDs() []string
    OpenWorkStream(context.Context, string, Subscribe) (WorkStream, error)
}

type WorkStream interface {
    Send(context.Context, ClientFrame) error
    Recv(context.Context) (ServerFrame, error)
    Close() error
}

type WorkerCapacity interface {
    TryReserve() (WorkerReservation, bool)
    NotifyAvailable() <-chan struct{}
}

type WorkerReservation interface {
    Release()
}
```

The [tracking semaphore](../../pkg/util/tracking_semaphore.go) exposes an
approximate availability count.  Use successful acquisition as the source
of truth for each grant.  A notification only prompts another attempt.
Transfer the reservation to the dispatched item on successful handoff.
The scanner owns cleanup before handoff.  The [worker](../../pkg/execution/queue/worker.go)
owns release on exit afterward.  Replace the corresponding raw semaphore
release so each reservation returns exactly once.  Include other users of
the same pool, such as [item hints](../../pkg/execution/queue/item_hints.go).

## Stream protocol

A credit permits delivery.  A queue lease establishes ownership of an item.
A capacity lease authorizes execution under customer constraints.  Require
all applicable permissions before dispatch.  Transport identifiers never
replace lease tokens, ownership epochs or operation IDs.

Use the existing binary codec conventions.  Key every grant by
`(ExecutorID, SessionID, NodeID, StreamGeneration, GrantID)`.  Use a fresh
session ID on process start and advance the generation on reconnect.
The sketches omit the common envelope after subscription.

```go
type Subscribe struct {
    ExecutorID       [16]byte
    SessionID        [16]byte
    StreamGeneration uint64
    Filters          WorkFilters
    MaxItemsPerFrame uint32
    MaxBytesPerFrame uint32
}

type Credits struct {
    Exec  uint32
    Prov  uint32
    Bytes uint64
}

type GrantCredits struct {
    GrantID    uint64
    Amount     Credits
    LifetimeMS uint32
    Account    *[16]byte
}

type ShrinkGrant struct {
    GrantID   uint64
    ShrinkSeq uint64
    Limit     Credits
}

type ShrinkAck struct {
    GrantID       uint64
    ShrinkSeq     uint64
    TotalReturned Credits
    TotalSpent    Credits
    Closed        bool
}

type ReservationExpired struct {
    GrantID    uint64
    DeliveryID uint64
    Expired    Credits
}

type DemandHint struct {
    Seq      uint64
    Accounts []AccountDemand
    More     bool
}

type AccountDemand struct {
    AccountID   [16]byte
    Priority    uint16
    DueItems    uint32
    DueBytes    uint64
    OldestDueMS int64
}

type WorkFrame struct {
    GrantID    uint64
    DeliveryID uint64
    Consumed   Credits
    Groups     []ClaimGroup
}

type ClaimGroup struct {
    PartitionID partition.PartitionID
    Epoch       partition.OwnershipEpoch
    Pointer     queue.PointerKey
    Priority    uint16
    Items       []queue.ClaimedItem
}
```

1. **Subscribe.** Register routing and queue filters.  Keep executor-side
   checks for decoded items, current pauses and migration locks.  Refresh
   subscriptions as primary ownership changes.
2. **Grant.** The executor reserves all three budgets and sends an incremental
   grant.  Scope grant IDs to the stream generation.  Apply each grant once.
   Do not broadcast a snapshot of the pool's free capacity to every node.
3. **Send.** The primary selects eligible groups.  Reserve against one grant
   before doing delivery work and debit it before making the frame visible.
   Reject invalid counts or sizes.  Keep a bounded record of unsettled
   deliveries.  Treat an ambiguous write as potentially delivered.
4. **Admit.** Deduplicate delivery IDs before starting any capacity request.
   Resolve each group independently through the 8.1 path.  Retain normal
   lease confirmation and recovery RPCs for the initial streaming experiment.
   Keep slow decisions off the stream reader.
5. **Return.** Replenish released capacity with fresh grant IDs.  Use
   cumulative acknowledgements for partial returns and final closure.
   Retire deduplication state only after a settlement watermark or a fence
   makes late duplicates harmless.

### Grant expiry and acknowledged shrink

The node starts a bounded monotonic timer when it first accepts a grant.
Reject zero or excessive lifetimes.  A duplicate cannot extend the timer
or reopen a closed grant.  Check expiry at reservation and at send, even
if the timer callback is late.  On expiry, close the unused balance and
emit a final `ShrinkAck`.  A node that runs out of eligible work can do
this early.  Grant expiry leaves spent reservations on their own deadlines.

When a node needs credits and the pool has none free, shrink grants on
nodes with the largest unused balances relative to current eligible demand.

1. Send `ShrinkGrant` with a decreasing **lifetime spend ceiling** for each
   budget.  A zero ceiling revokes the whole unused balance.  Permit one
   pending shrink per grant.  Retry with the same sequence and limits.
   Stop replenishing that grant while waiting.  The executor keeps the
   requested units charged to the original node and excludes them from
   further requests and redistribution.
2. Serialize shrink, expiry and delivery debits on the node.  For each
   budget, keep `max(0, Limit - TotalSpent)` unused units, capped at the
   current unused balance.  Return the rest.  Count work already reserved
   for preparation as spent.  Settle cancellations by delivery ID.  A late
   preparation cannot publish after closure.  Release its reservation and
   buffers before reporting the cancellation.
3. Send `ShrinkAck` after the lower ceiling takes effect.  Include cumulative
   totals even if the return is zero.  For each budget,
   `original = TotalSpent + TotalReturned + still spendable`.  Spent is
   cumulative across completed work.  Settled items release their own
   resources once and never replenish the original grant.
4. Apply only the increase in `TotalReturned` for this grant.  Validate
   totals and sequence before freeing slots.  An ack may arrive ahead of
   frames included in `TotalSpent`.  Keep those units charged.  Replay the
   ack on duplicate shrink, ignore older sequences and let final closure
   supersede any pending shrink.  A timeout triggers reconciliation.
   It never creates free credits.

### Disconnect and recovery

Suppose a node sends 32 items and the connection breaks before the executor
sees the frame.  Reissuing all 32 credits on reconnect could admit both the
old and new work.  Fence callbacks and frames from the old generation before
granting on the replacement.  Preserve ownership for items already accepted
locally, including in-flight confirmations and running workers.

**Revoke unused grants immediately on stream loss.**  Each endpoint fences
the generation as soon as it detects loss.  The node stops new spends and
closes unused balances.  The executor rejects late frames and keeps
uncertain units charged until it learns which were unused.  An asymmetric
disconnect can delay node detection.  Grant expiry bounds that exposure.
On reconnect, reconcile the old identity with final cumulative balances
and a list of outstanding delivery IDs, charges and provisional tokens.
Allow settlement for fenced identities only against retained records.

**Keep in-flight frames charged.**  For a frame lost before local admission,
the node verifies that its provisional tokens expired and reports
`ReservationExpired` only after the node's reservation expiry plus
[Table.MaxDrift()](../../pkg/experimental/statestore/cluster/table.go).
Use the last expiry for a frame with several tokens.  Deduplicate by grant
and delivery ID.  Release the corresponding charges once, after local
buffers are released.  The executor cannot infer expiry from its own clock,
a missing ack or the grant timer.  A pending or successful confirmation
requires token-based resolution and keeps its local slot until cleanup or
worker exit.

**Fence restarts.**  A replacement subscription for a stable executor ID
invalidates the previous session on that node before granting work.
Check the active session and generation at spend and publication.  Reject
old messages, including delayed subscriptions from superseded connections.
Use a node-issued connection challenge for replacement so replaying an old
session ID cannot displace the active stream.  A restarted executor accepts
no work from its former session.

If the original node is permanently lost, the successor needs to establish
an ownership fence and rule out a committed confirmation before reporting
the old volatile reservations gone.  Require the same expiry margin.
Model how to obtain this proof when the failed node held the only delivery
record.  Until that proof exists, keep ambiguous units charged and surface
their age.  This is a recovery requirement for 10.6.2.

### Partition freeze and handoff

Scope grants to nodes.  Recheck the partition epoch and freeze state before
reserving and publishing each group.  On freeze, remove that partition's
demand, cancel unpublished work safely and immediately return surplus
credits.  Keep only what other eligible local primaries can use.  Resolve
spent offers under the old identity.  Never transfer a grant across nodes.

On a planned move, use the placement notification to open and authenticate
a zero-credit destination stream before cutover.  On activation, refresh
demand and issue fresh credits from the pool.  On abort, wake the original
owner.  For an unexpected promotion, open the new stream immediately on
the topology event and measure the extra delay to first dispatch.

### Failure cases

| Failure | Required outcome |
| --- | --- |
| Duplicate grant, return or frame | No additional spend, refund, capacity acquisition or dispatch |
| Executor dies before confirmation | Volatile offers expire and any acquired constraint leases recover |
| Primary fails before confirmation | A stale reservation cannot confirm on the new owner |
| Confirmation reply lost | Resolve by token and current lease state before dispatch or cleanup |
| Dispatch fails after confirmation | Release the local slot and capacity lease, then resolve queue ownership through the normal cleanup path |
| Executor or primary dies after confirmation | RF3 retains committed lease state and normal expiry permits recovery |
| Migration or delayed old frame | Check session, generation, partition owner and lease token at their respective boundaries |
| Slow reader or full byte window | Stop delivery work and retain bounded buffers while control traffic progresses |
| Graceful shutdown | Stop grants, revoke unused balances, drain or release provisional work and preserve running ownership |

Keep credits ephemeral.  Restart discards the process's streams and uses a
fresh session.  Durable queue ownership continues to follow the replicated
lease protocol.  Followers replay lease metadata with zero cold payload reads.
Test restart with delayed old messages and a lagging applier.  Make no
exactly-once execution claim across worker crashes.

## Distribution and fairness

The executor chooses **where to grant**.  Each storage node chooses **which
eligible executor receives the next item**.  These are separate scheduling
decisions.  A larger credit window sets a higher limit on outstanding work.
It buys no extra share of a tenant's jobs.

### Demand and allocation

1. Each node publishes sequenced `DemandHint` snapshots of eligible due
   items, bytes, priority and oldest due time by L1 account.  Apply the
   stream's filters.  Wake on the first eligible item and clear demand on
   drain, park or freeze.  Coalesce subsequent changes and periodically
   refresh active demand.  A hint requires no claim or payload read.
2. Bound the summary per stream.  Include the oldest eligible account and
   rotate the remaining entries across active accounts.  Set `More` on
   truncation.  Absence from a partial report cannot establish zero demand.
   Expire stale entries, request another page when necessary and discard
   older sequences.  Keep the cost of producing and fanning out summaries
   in the benchmark.
3. The initial executor policy uses weighted deficit round robin.  Combine
   rows for the same [L1 account](../../pkg/experimental/statestore/adapters/ssqueue/codec.go)
   across nodes.  Accrue a single weighted allowance per eligible account
   per round, regardless of partition count.  Use the configured tier and
   environment weights.  Reserve every fourth pick for earliest due work.
   Keep these picks separate when measuring weighted shares.
4. For each chosen account, prefer the node with the most eligible demand
   left after subtracting outstanding grants for that account.  Break ties
   by oldest due time and rotate equal candidates.  Issue a small
   account-scoped grant bounded by demand, remaining allowance and all three
   budgets.  Debit the allowance on grant, refund unused returns once and
   charge delivered items once even on denial.  Cap accumulated allowance
   to prevent a previously blocked account dominating the next burst.
5. Rebalance on demand, slot release, settlement and periodic refresh.
   Shrink surplus grants when another node has eligible demand.  Keep the
   [acknowledged shrink rules](#grant-expiry-and-acknowledged-shrink)
   independent of the allocation algorithm.  The node applies ReadyHub
   eligibility and priority within the selected scope.  Account-scoped
   grants cannot be spent on a different account.

A per-pool policy only sees the demand visible to its streams.  Test the
combined result across executors with different filters, staggered hints
and uneven capacity.  Compare equally weighted accounts on one and eight
partitions.  Measure the plan's 50/35/15 tier and 4:1 environment shares on
weighted picks and the oldest eligible age separately.  Quantify error from
truncated summaries before claiming fleet-wide fairness.

### Idle nodes

An even split of 1,024 slots over 64 nodes leaves only 16 usable if a single
node has all the work.  Compare two explicit policies at fixed pool size.

| Policy | Idle cost | First eligible job |
| --- | --- | --- |
| Zero grants plus wake, initial default | No reserved slots or payload bytes | A demand hint travels to the executor and a grant travels back before delivery.  Budget one extra round trip. |
| Minimum idle grant | Reserve a small unscoped item and byte allowance per selected idle node | The node can immediately send matching work while that grant remains valid. |

Cap the **total** idle reserve across the pool.  If it cannot cover every
node, rotate the subset and use wake signals elsewhere.  Charge unscoped
deliveries to the actual account on receipt.  Shrink idle grants first
under contention.  Report first-job p50/p99, idle slot-seconds, peak
stranded bytes, time to move capacity from A to B and useful throughput.
Repeat after a partition move with and without a preconnected destination.

### Selection among executors on a node

Spread a tenant's work over eligible executors using equal-weight deficit
round robin by item.  Choose the ready account first.  Skip streams that
are fenced, blocked, filtered out, lack a matching grant or lack bytes.
Limit each turn to a bounded quantum, charge each item in a frame and move
on without waiting for a slow reader.  A sole eligible executor may consume
all available work.  A large grant alone never wins priority.

Keep a bounded rotation cursor for active accounts and retire it on
inactivity.  Avoid a table for every account and executor pair.  Test one
hot account with unequal grant sizes, slow readers and executor churn.
Measure per-executor service and longest wait while continuously eligible.

### Live policy changes

Keep storage's contract stable.  It reports demand, enforces grants and
rotates eligible receivers.  The executor policy proposes allocations and
shrinks.  Only the credit manager can mutate balances or reserve workers.

### Declarative policy evaluation

Keep the optional evaluator in `queue/credits/policy`.  Implement a bounded
set of signals, normalization, weighting, allocation strategies and limits.
The executor can combine these primitives through versioned configuration.
For example, prioritize eligible demand and oldest due age, discount recent
denials and cap each node's share of the pool.  Apply the same evaluator to
recorded snapshots, shadow decisions and live proposals.  Adding a primitive
requires an executor change.  Only the manager can enforce or release a
reservation.  The configuration example below shows the initial settings
for registered strategies.

### Allocation API

Define the policy contract in `queue/credits`.  The executor supplies the
implementation.  Use the same snapshot and proposal types for live decisions,
simulation and shadow comparisons.

```go
type Policy interface {
    Plan(Snapshot) []Adjustment
}

type Snapshot struct {
    Now      time.Time
    Config   PolicyConfig
    Free     Credits
    Nodes    []NodeView
    Service  []AccountService
}

type NodeView struct {
    NodeID     string
    Generation uint64
    Demand     DemandHint
    Grants     []GrantView
}

type GrantView struct {
    GrantID       uint64
    Account       *[16]byte
    Limit         Credits
    ObservedSpent Credits
    PendingShrink *Credits
}

type AccountService struct {
    AccountID [16]byte
    Deficit   int64
    Delivered uint64
    Denied    uint64
}

type Adjustment struct {
    NodeID     string
    Generation uint64
    Account    *[16]byte
    GrantID    uint64
    Amount     Credits
}
```

A zero `GrantID` requests a fresh grant of `Amount`.  A nonzero ID requests
a shrink to the absolute lifetime ceiling in `Amount`.  A zero ceiling
revokes all unused units.  Only the manager assigns grant IDs, sequence
numbers, expiry and session identity.  A nil account permits an unscoped
idle grant within the configured pool reserve.

`Plan` runs on a read-only snapshot outside accounting locks.  Bound the
number of proposals per pass.  Discard results from superseded policy
revisions or stream generations.  Validate each proposal against the live
budgets, worker reservations, demand, filters and prior accepted proposals.
`ObservedSpent` can lag the sender.  A policy cannot spend a pending return
or directly release a reservation.  Keep accounting and service history in
the manager so running a shadow policy has no side effects.

For example, the manager invokes the same policy twice when moving capacity
from A to B.  On the first pass it can shrink A.  A later snapshot includes
the units actually returned.  Only then can it grant them to B.

```go
shrink := credits.Adjustment{
    NodeID: "A", Generation: 7, GrantID: 42,
    Amount: credits.Credits{Exec: 32, Prov: 32, Bytes: 32 << 10},
}

grant := credits.Adjustment{
    NodeID: "B", Generation: 3, Account: &accountID,
    Amount: credits.Credits{Exec: 112, Prov: 112, Bytes: 112 << 10},
}
```

This example assumes 1 KiB per item including overhead and 48 items
already spent from A's original grant of 160.  The manager still validates
the actual byte balance.

### Configuration API

Use a versioned configuration per executor pool.  The source can read from
the existing deployment configuration service or a local test fixture.
The storage service never reads this configuration.

```go
type PolicySource interface {
    Load(ctx context.Context) (credits.PolicyConfig, error)
    Watch(ctx context.Context, after uint64) (<-chan credits.PolicyConfig, error)
}
```

`Load` returns a complete snapshot.  `Watch` delivers complete revisions
newer than `after`, including updates between load and subscription.  On
watch closure, reload and resume from the last applied revision with bounded
backoff.  Stop the watch when the pool context closes.

Define the settings in `queue/credits`.  Keep pool hard limits and stream
identity outside the live policy.

```go
type PolicyConfig struct {
    Revision            uint64    `json:"revision"`
    Policy              string    `json:"policy"`
    QuantumItems        uint32    `json:"quantum_items"`
    MaxGrantItems       uint32    `json:"max_grant_items"`
    GrantLifetimeMS     uint32    `json:"grant_lifetime_ms"`
    RefreshMS           uint32    `json:"refresh_ms"`
    MinIdleItemsPerNode uint32    `json:"min_idle_items_per_node"`
    MaxIdleItemsPerPool uint32    `json:"max_idle_items_per_pool"`
    TierWeights         [3]uint32 `json:"tier_weights"`
    EnvironmentWeights  [2]uint32 `json:"environment_weights"`
}
```

An example serialized `credits.PolicyConfig` selects one of the registered
policies.  Durations are in milliseconds.  The minimum idle grant applies
per selected idle node and the reserve caps its total across the pool.

```json
{
  "revision": 42,
  "policy": "weighted",
  "quantum_items": 8,
  "max_grant_items": 32,
  "grant_lifetime_ms": 100,
  "refresh_ms": 10,
  "min_idle_items_per_node": 0,
  "max_idle_items_per_pool": 0,
  "tier_weights": [50, 35, 15],
  "environment_weights": [4, 1]
}
```

Use Enterprise, Pro, Free order for tiers and Prod, Preview order for
environments.  To trial minimum grants, publish revision 43 with one idle
item per node and a pool cap of eight.  To switch algorithms, publish
revision 44 with `"policy": "round_robin"`.  Lifetime changes apply to new
grants only.  Reject unknown names, invalid weights, nonpositive lifetimes
and settings outside local hard limits.  Return policy status through
executor telemetry with active revision, last rejected revision and reason,
outstanding units, pending returns and oldest unresolved grant age.

| Change | How to deploy |
| --- | --- |
| Weights, grant quantum, idle reserve, refresh interval or choice among installed policies | Publish a versioned configuration to executor pools.  No process restart. |
| New allocation algorithm using the same hints and grant protocol | Deploy executor code only.  Storage continues serving the same messages. |
| Storage selection parameters such as receiver quantum, demand page size, hint refresh, grant lifetime ceiling or frames in flight per stream | Commit a new [storage dispatch configuration](#storage-dispatch-configuration) revision.  No storage restart. |
| New storage signal, enforcement rule or receiver selection algorithm | Review the storage contract separately.  These can require a storage release. |

Use an executor-side configuration watcher.  Validate the complete revision
against supported policies and hard resource limits.  Reject stale or invalid
updates and keep the last good configuration if the source is unavailable.
Apply a revision atomically at a scheduling boundary.  Keep service history,
session IDs, grant IDs, outstanding offers and all existing reservations.
Use normal shrink and expiry to reach lower limits.  Stop new issuance
against an exceeded limit until usage falls.  Changing policy never
resets accounting.

Compare a candidate in shadow mode against the same snapshots without
issuing grants.  Canary by executor pool, label measurements by policy and
revision, then expand or roll back by publishing a newer revision with the
previous settings.  Exercise mixed revisions across executors, a switch
during a pending shrink, invalid configuration and rollback under load.
No storage restart or grant reset is part of these tests.

### Storage dispatch configuration

Storage algorithms stay fixed.  Their parameters change at runtime through
the replicated control-plane [Table](../../pkg/experimental/statestore/cluster/table.go),
the same path that carries `CmdSetMinFormatVersion`.  An operator commits a
versioned `CmdSetDispatchConfig` through an admin RPC.  Each node applies
the newest revision from its Table watch at a scheduling boundary.  This
configuration is separate from the executor `PolicyConfig`.

```go
type DispatchConfig struct {
    Revision           uint64
    ReceiverQuantum    uint32
    MaxDemandAccounts  uint32
    DemandRefreshMS    uint32
    MaxGrantLifetimeMS uint32
    MaxFramesInFlight  uint32
}
```

`ReceiverQuantum` bounds the items one executor receives per turn.
`MaxDemandAccounts` bounds one `DemandHint` page.  `MaxGrantLifetimeMS`
caps the lifetime a node accepts.  `MaxFramesInFlight` applies per stream.

Only the primary reads these values when it selects and sends work.  They
never enter the WAL, snapshots or job records, so followers and partition
moves need no agreement on them.  The coordinator validates each revision
against compiled hard limits before commit, and each node validates it again
on apply.  A node keeps its last valid revision and reports the active
revision in telemetry.  Nodes can run different revisions during
propagation, because grant checks, generation fences and lease tokens do not
depend on these values.  A lower lifetime ceiling applies to new grants
only.

## Implementation and validation

| Slice | Deliverable |
| --- | --- |
| 8.1 | Grouped selection, constraint acquisition and independent confirmation over existing RPCs |
| 10.6.1 | Optional `queue/credits` package, exact pool reservations, ownership transfer and global item and byte limits |
| 10.6.2 | Credit protocol, TLA+ model, negative controls and deterministic simulation |
| 10.6.3 | Bidirectional streams, generation fences and reconciliation |
| 10.6.4 | Demand hints, live executor policy updates, storage dispatch configuration, idle grants and acknowledged shrink |
| 10.6.5 | Cross-partition account fairness and starvation tests |
| 10.6.6 | Linux RF3 comparison and opt-in rollout decision |

For Phase 10.6, model grant, spend, send, receive, acquire, confirm, dispatch, release,
shrink, acknowledge, expire, revoke and fence as separate transitions.
Inject lost, duplicated, delayed and reordered messages, partition moves,
crashes and reconnects between steps.  Include one slot with many nodes, zero available bytes, a lost
return after partial spend, and a stalled constraint group beside a healthy
one.  Verify conservation, bounded memory, eventual recovery with healthy
peers, and continued service to eligible accounts.  Negative controls should
break conservation on double refund and admit stale delivery without fencing.
Drive the manager with randomized policies, executor configuration revisions
and storage dispatch revisions.  Verify that no proposal or revision breaks
the three budget equations or a hard limit.  A bad policy can only cost
fairness or latency.
Check Go traces against the model and repeat fault cases under RF3 failover,
deferred apply, race detection, lock ranking and runtime invariants.

Simulate a 160-to-32 shrink with zero and 48 concurrent spends, a lost
shrink ack followed by expiry, duplicate closure, an ack overtaking a frame,
a session restart and one-sided loss across the drift boundary.  Check that
no unresolved credit moves twice.  Test freeze, abort and promotion while
a shrink is pending.  Verify grouped polling with the package disabled.

### RF3 comparison

| Variant | Delivery | What the comparison measures |
| --- | --- | --- |
| A | Current single-pointer node long poll | Baseline |
| B | Grouped node long poll | Benefit of grouping over A |
| C | Pipelined grouped RPCs with conserved credits | Effect of pipelining and pool-wide accounting over B |
| D | Persistent streams with the same credits | Incremental benefit of streaming over C |

Archive A at Phase 7 exit and B at Phase 8 exit.  Save both binary revisions
and workload settings so Phase 8 can rerun A alongside B on matched hardware.
In Phase 10.6, refresh B after cleanup and compare C and D
against it.  Use archived A for historical context.  Phase 9 can remove
the old scanner without losing the comparison.

Match worker counts, offered load, placement, payload distribution and
constraint mix.  Match windows and frame limits between C and D.  Alternate
run order and retain raw data under the package's
[benchmarks directory](../../pkg/experimental/statestore/benchmarks/).
Use the real worker path and report errors alongside successful latencies.

Exercise millions of singleton queues, deep homogeneous queues, mixed
loads, one hot node, a 5M-job cron storm, 90–99% denials, large payloads,
slow readers, delayed acks, reconnects and active migration.  Vary node
count at fixed executor capacity, then executor count at fixed storage
capacity.  Measure idle-to-first-delivery and continuous backlog separately.

Record useful dispatches/s, CPU per dispatch, claims and rejected bytes per
dispatch, cold read amplification, worker utilization, idle reserved slots,
oldest unresolved grant, provisional and byte high-water marks, per-account
service, oldest due age and p99 latency at each stage.  Report constraint
wait separately from queue selection, delivery, confirmation and start.

Apply the following Plan 015 gates at declared load and available capacity.

- Acquire 32 singleton backlogs in one frame with at least 5× lower p50
  than serial acquisition.  Preserve per-pointer fencing and group isolation.
- Target selection-to-delivery p99 below 5 ms, mixed enqueue-to-delivery
  p99 below 25 ms and unconstrained due-to-start p99 below 25 ms.
- Retain Phase 5 isolation, zero follower cold reads, bounded outstanding
  work and cross-partition fairness during disconnects and reconnects.
- Verify that no committed job is lost, each lease generation has at most
  one valid owner and each operation commits at most once.  Require zero
  duplicate dispatches during healthy migration.

B remains the default.  Measure C against B to justify the optional credit
model and D against C to isolate streaming.  Report the cost with credits
disabled.  Offer streaming only if it improves useful throughput, CPU
efficiency or tail latency without breaking the gates.  Every enabled
credit transport must conserve all three budgets.

## Optional 10.7 experiment with metadata-first delivery

After Phase 9, use the grouped RPC path if measurements show substantial
payload I/O for denied work.  Compare full and metadata-only offers without
requiring the credit experiment.

```text
Full payload     ClaimWork(metadata + payload) → AcquireBatch → Confirm → Dispatch
Metadata first   ClaimWork(metadata) → AcquireBatch → Confirm → payload in reply → Dispatch
```

Return accepted payloads with the confirmation response to avoid another
round trip.  Reserve response bytes before confirmation.  Test a lost reply
after durable confirmation and require token-checked recovery of the
payload.  Keep the full-payload path as the hot, unconstrained control.

The scanner currently needs decoded concurrency keys, throttle information,
semaphores and other item fields.  Measure the added metadata per job,
whether both paths make identical admission decisions, and the cold reads,
network bytes and decoding saved per denial.  Keep this experiment separate
from both the core release gates and Phase 10.6.
