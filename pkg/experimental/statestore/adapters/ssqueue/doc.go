// Package ssqueue implements Inngest's domain-level queue.QueueShard,
// queue.QueueScanner, queue.QueueScannerRoleProvider, and
// queue.CapacityReleaseNotifier over the statestore queue engine
// (pkg/experimental/statestore/queue) and key-value store (pkg/experimental/statestore/kvstore).
//
// # Constructors
//
// Use NewEmbedded for single-node local or test setups:
//
//	shard, err := ssqueue.NewEmbedded("")        // zero-disk in-memory
//	shard, err := ssqueue.NewEmbedded(dataDir)   // durable WAL + coldqueue
//
// use NewCluster with a replicated queue client that implements QueueClient
// and a store that implements KVBackend.
//
//	shard, err := ssqueue.NewCluster(queueClient, kvBackend, opts...)
//
// # Push-Based Execution via QueueScanner
//
// Shard implements queue.QueueScanner, so queue.New(...).Run automatically
// bypasses Redis partition polling, shadow partition scanning, and backlog
// normalization. Instead, the scanner long-polls ClaimWork when local worker
// semaphore capacity is available, runs ItemLeaseConstraintCheck against
// provisionally leased items, confirms capacity-granted leases via
// ConfirmLease before dispatching them to the worker pool, and parks
// constraint-limited pointers via UnclaimAndPark until either the retry delay
// expires or CapacityReleaseNotifier.CapacityReleased wakes the pointer.
//
// # Stateless Adapter & Authoritative Engine State
//
// Shard is a thin, stateless adapter with zero per-item Go heap maps:
//   - LeaseID packs (expiresAtMS [48b], slot [16b], leaseToken [64b]) so
//     ExtendLease, Dequeue, and Requeue operate directly on ItemIDHash +
//     LeaseToken with zero local lease caches.  a lease from Queue v2 packs its
//     LogicalLeaseToken in the last 80 bits instead, so it stays usable after
//     the partition moves to another shard.
//   - Provisional leases (AwaitingConfirm / ProvisionalLeaseUntilMS) are owned atomically
//     by queueengine.Table and pushed to readyHub via ReadyEventObserver.
//   - Active pointer enumeration (Peek, PartitionPeek, AccountPeek,
//     PeekAccountPartitions, StatusCount) queries Table.ListPointers directly,
//     covering L0-future, parked, paused, and sequential-busy pointers across
//     restarts and cluster nodes.
//   - Post-dequeue idempotency uses a single contract: stqueue's atomic
//     bounded seenRing capped at 30 minutes (stqueue.MaxSeenRingTTLMS), with
//     zero KV idemp: fallback; longer deduplication windows are caller-managed.
//   - Attempt, AtMS, and ScavengeCount are first-class engine fields:
//     EnqueueItem passes Attempt, leased Requeue updates Attempt + payload,
//     and unleased MutateItemByID performs metadata-only reschedules, attempt
//     resets, and deletes with zero payload rewrites.
//
// # Domain Mapping
//
//   - ScopePath: L1 = AccountID, L2 = WorkspaceID/EnvID, L3 = AppID,
//     L4 = FunctionID (or deterministic UUIDv5 of "system:<queueName>").
//   - PointerKey: BucketVer = FunctionVersion, BucketID = hash of start/edge +
//     concurrency/throttle expressions, KeyHash = xxhash64 of evaluated key values.
//   - GroupID: RunID ([16]byte ULID).
//   - Payload: protobuf QueueItem via queue.QueueItemToProto / QueueItemFromProto.
//   - LeaseID: standard ULID packing 48-bit LeaseExpiresAtMS, 16-bit Slot, and
//     64-bit LeaseToken.
//   - KV extensions: DebounceOperations, SingletonOperations, RoleLease,
//     ShardLease, ReleaseShardLease, and MigrationLocker live on KVBackend.
package ssqueue
