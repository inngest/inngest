// Package statestore provides replicated record, queue, and key-value storage.
// [StateStore], [QueueStore], and [KVStore] name the three storage interfaces.
// the clients connect callers to local or cluster stores.
//
// # Operational Guide
//
// ## Pool Isolation & Durability
//
//   - Run KV workloads on dedicated node pools (--shard-kinds=kv), isolated
//     from Run/Idem pools (--shard-kinds=run,idem). Sharing a node WAL with
//     multi-MiB KV writes degrades IdemClaim p99 latency by >1,000x.
//   - Strict per-operation Fdatasync (T_wal = 0) is required on replicated
//     clusters. Replicas assume committed records survive reboot; do not add
//     async DRAM-only acks.
//   - On multi-NVMe hosts, run one statestore process per NVMe drive (separate
//     --data-dir and --port) to scale past the single-WAL-per-node ceiling
//     (~500k raw 512B WAL ops/s on Graviton2 NVMe).
//
// ## Sizing & Memory Budgets
//
//   - Shared Pebble cache (--kv-cache-bytes, default 1 GiB; 4 GiB recommended
//     on large NVMe hosts) and memtable size (--kv-memtable-bytes, default
//     20 MiB, valid range [1 MiB, 4 GiB)) are enforced at shard mount time:
//     cache >= mountedPebbleReplicas * 2 * memtable + minBlockCache (256 MiB).
//   - Each KV shard defaults to a 128 MiB overlay budget (early persist wake
//     at 64 MiB). Size cells to 18-24 KV shards initially so each node hosts
//     6-16 replicas with headroom for failover.
//   - KV replication uses KV-specific thresholds (2s AckTimeout, >=2s
//     BulkAckTimeout, 500ms/10s slow-follower SLA) plus cluster-wide latency
//     spike and majority-degrade guards to prevent self-quarantine cascades
//     during legitimate multi-MiB traffic.
//
// ## Reference Capacity (3x i4g.4xlarge Nitro NVMe, RF=3, 18 KV Shards)
//
//   - Small 512B Loops lifecycle: up to ~324k ops/s (~36k runs/s; Get p50
//     ~200-335us, Set p50 ~1.2-11ms).
//   - Mixed Loops (2 KiB median / 512 KiB p99 / 8 MiB max): up to ~52.5k ops/s
//     (~164 MiB/s logical write, ~490 MiB/s RF=3 replicated).
//   - Sustained large writes: ~195 MiB/s logical (64 KiB), ~162 MiB/s logical
//     (8 MiB). Sustained hot 8 MiB reads: up to ~9.5 GiB/s across 3 nodes.
//   - Recovery under live load: graceful SIGTERM exit ~2-3s, delta catchup
//     ~6-14s, full 2 GiB Pebble snapshot restore ~4s (~514 MiB/s) with
//     negligible client throughput drop.
//
// ## Saturation Signals & Production Alerting
//
// Watch signals in order of onset so alerts fire before client-visible errors:
//
//  1. Small-op / Concurrency Saturation (CPU & queue bound before NVMe):
//     - Early: Get p99/p50 divergence (p99 > 2-5ms while p50 < 300us) and
//     Set p99 > 15ms.
//     - Warning: statestore_kv_apply_lag_lsn > 500-1000 and
//     statestore_kv_persist_latency_us > 2000us (healthy ~500-800us).
//     - Shedding: ErrLimitExceeded (per-shard 32-slot read cap) and transport
//     backpressure rejections. Alert directly on rejection counters: host
//     CPU (~40% idle) and NVMe (<30% util) still look healthy while clients
//     see errors.
//
//  2. Large-Value / Overlay & Write-Bandwidth Saturation:
//     - Early: Set p50/p99 climbing linearly (>50-200ms), NVMe w_await rising
//     (>1-3ms), and WAL segment count growing.
//     - Redline alarm: statestore_kv_overlay_bytes > 50% of budget and
//     statestore_kv_overlay_pressure_wakes_total > 0.
//     - Shedding: kvstore.ErrOverlayFull followed by client timeouts. The
//     cluster remains 18/18 InSync and drains cleanly once load subsides.
//
//  3. Bulk-Read Saturation:
//     - Hot shard (>32 concurrent reads/shard): ErrLimitExceeded isolates the
//     hot shard while other shards stay unaffected.
//     - Cluster-wide 8 MiB reads: NIC + kernel sys CPU (>30%) drives p99 > 1s
//     and bulk-stream backpressure.
//
//  4. Cluster Health Pages:
//     - statestore_shards_under_replicated > 0 sustained (>60s).
//     - Any node marked Degraded or /ready != 200 sustained.
//     - statestore_kv_persist_errors_total > 0 or
//     statestore_kv_sweep_errors_total > 0.
//     - Per-node primary imbalance: failovers can consolidate primaries onto
//     surviving nodes until rebalanced; monitor primary count and RSS skew.
package statestore
