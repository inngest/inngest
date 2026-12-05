// Package ssqueue implements Inngest's domain-level queue.QueueShard,
// queue.QueueScanner, queue.QueueScannerRoleProvider, and
// queue.CapacityReleaseNotifier over the statestore queue engine
// (pkg/statestore/queue) and key-value store (pkg/statestore/kvstore).
//
// # Constructors
//
// Use NewEmbedded for single-node local or test setups:
//
//	shard, err := ssqueue.NewEmbedded("")        // zero-disk in-memory
//	shard, err := ssqueue.NewEmbedded(dataDir)   // durable WAL + coldqueue
//
// Use NewCluster to attach the same domain adapter to a replicated Stage 5
// cluster client implementing QueueClient and KVBackend:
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
//     ShardLease, ReleaseShardLease, MigrationLocker, and post-dequeue
//     idempotency tombstones live on KVBackend.
package ssqueue
