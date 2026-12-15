---
TITLE: Key Queue semaphore admission
STATUS: Draft
---

# Key Queue semaphore admission

A refill can reserve concurrency before a queue item is ready to execute. Dispatch
currently replaces that reservation with a semaphore-only lease for items that
need a semaphore. Only the replacement follows the item's renewal and release
path. Short jobs can hold concurrency until expiry, and long jobs can lose it
while still running.

## First PR

- Add an opt-in for bulk Connect semaphore acquisition during capacity-leased
  refill. Enable it in the single-process Dev Server. Cloud should enable it
  only after every reader of the ready queue understands the lease metadata.
- A batch qualifies when every item belongs to the same app and requires exactly
  one matching, keyless, weight-one, auto-release app semaphore. Keep archived
  workspace and disabled semaphore checks on their existing paths.
- Acquire the app semaphore alongside the backlog constraints. Record its ID on
  each granted queue item lease. Preserve that metadata across pre-dispatch
  renewal. Dispatch may reuse a lease only when its recorded app slot covers
  the item's requirement.
- Worker disconnects reduce capacity for new grants. Existing grants remain
  valid until release or expiry. Connect still routes work to live workers.
- Exercise batch admission, saved lease metadata, reuse, renewal, release,
  expiry, and the existing paths for old or ineligible items.

## Follow-up PR

- Add an atomic dispatch admission path for missing semaphore constraints.
  It must preserve a live refill reservation and respect throttle already
  charged for this attempt. Existing sibling leases keep their constraints.
- Store manual claims separately from the queue-item lease. The owner identity
  includes tenant, semaphore bucket, owner type and owner ID. The start item
  supplies the run ID, and retries reuse matching claims even at full capacity.
- Put a run's claim and its item capacity in the same admission transaction.
  The item lease renews and releases only item-owned capacity. Scavenging
  returns the item-owned capacity after a crash. It leaves run-owned capacity
  available to a recovered attempt of the same run.
- Finalization releases actual owned claims even if `StartedAt` was never
  written. Finalization and admission must serialize so delayed start attempts
  cannot recreate released claims for a terminal run. Terminal cleanup must be
  retryable after an executor crash and missed cleanup needs reconciliation.
- Preserve existing manual leases and finalization during rollout. Use a
  distinct protocol mode so older capacity stores cannot silently accept
  requests that require durable ownership. Verify both Redis and any enabled
  replicated store, including failover and retry.
