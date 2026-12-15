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
- Introduce an optional capacity manager capability. The direct Redis manager
  implements it. Cloud transport and other backends use their existing dispatch
  path until they implement the capability.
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
