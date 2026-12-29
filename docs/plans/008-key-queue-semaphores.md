---
TITLE: Key Queue semaphore admission
STATUS: Draft
---

# Key Queue semaphore admission

A Key Queue refill reserves ordinary concurrency and throttle and gives each
admitted item one lease. Dispatch previously acquired a second lease for an
item's semaphores. The executor renewed and released only the second lease.
A short job could leave concurrency reserved until expiry. A long job could
lose its concurrency slot while still running.

## PR #5456

- Reserve Connect worker capacity at dispatch, immediately before leasing the
  queue item.
- On a live refill lease, atomically claim its missing semaphores and renew the
  lease. A blocked acquire leaves the existing reservation in place. Reuse
  throttle admission already paid at refill.
- Keep each lease independent of its siblings from the same refill batch.
  When the refill lease has expired or is missing, acquire all applicable
  capacity in a single dispatch request.
- Use `AddLeaseConstraints` with the existing `ConstraintItem` type. Accept
  semaphores today and reject other kinds before updating capacity. Keep
  `ExtendLease` for renewal.
- Carry the request over the Cloud capacity-manager RPC and support it in Redis
  and the replicated capacity store. The replica log records the new constraint
  set and lease ID together. A retry after failover can recover the same lease.
- Keep legacy dispatch available during rollout when the backend explicitly
  reports that it cannot add constraints. Transport failures are retried as
  errors because the new lease may already exist. The replicated store enables
  the operation when every node supports protocol version 2.
- Verify denied admission, successful dispatch, retries, release, renewal past
  the original deadline, and abandonment before dispatch.

## PR #5457

- Put manual semaphore claims in a durable owner record. For run concurrency,
  use the run ID. A retry reuses its claim even when the semaphore is full.
- Acquire the owner claim and item capacity in the same operation. Item release
  and scavenging return item-owned slots. Finalization closes the owner and
  returns its manual slot once, including cancellation before StartedAt.
- Keep legacy manual claims compatible. Reconcile missed terminal release
  against authoritative run state. Keep owned mode disabled by default until
  the serving backends, lifecycle recovery, and terminal record retention
  support rollout.

### Ownership rollout

Redis stores each owner's claims by semaphore bucket and records when an owner
closes to reject late admissions. The owner index supports bounded reconciliation
against run state. A live or sleeping run keeps its claim. If terminal cleanup
missed the capacity release and deleted the run state, reconciliation returns it.

Ownership is disabled by default. Cloud's owner RPCs use the Redis capacity
manager and reject owned admission on the replicated store. The per-account
Cloud opt-in records a semaphore owner on newly scheduled runs and their start
items. Both paths use manual release. Existing items and run metadata without
an owner continue to use the legacy handoff.

Keep opted-in accounts on their existing Redis capacity shard while owned runs
are active. The client compares the shard of the run owner with the shard of
the item lease before admitting work. Reconciliation checks authoritative run
state and closes terminal claims on the shard that listed them. It continues
when new owned admission is disabled.

Keep the legacy handoff and finalization path until queued legacy starts,
retries, and active legacy runs have drained.

Run owners can first claim a semaphore for 30 days after their run ID timestamp.
An outstanding claim can be reused after that window. A closed run is fenced
until the end of the window, after which an absent owner cannot be admitted.
Other owner types need their own admission deadline before expiring fences.
Each Redis capacity store shares a reconciliation cursor and a short scan lease
across callers. If a caller dies, the next complete scan revisits its page.
