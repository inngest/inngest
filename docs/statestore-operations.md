# State Store Operational Playbook

Production operations, sizing, observability, alerting, lifecycle management, and incident response guide for the Inngest replicated State Store (`pkg/experimental/statestore`).

All throughput, latency (`P50 / P95 / P99 / P99.9`), resource, and recovery-time baselines in this guide are grounded in four multi-hour AWS Spot/NVMe soak campaigns totaling **>13 billion operations** across `i8g.4xlarge` and `i8g.16xlarge` clusters in both 3-AZ and single-AZ topologies.

---

## Table of Contents

1. [Architecture Mental Model](#1-architecture-mental-model)
2. [Capacity Planning & Empirical Soak Baselines](#2-capacity-planning--empirical-soak-baselines)
3. [Key Configuration Reference](#3-key-configuration-reference)
4. [Complete Metrics Reference (212 Metrics)](#4-complete-metrics-reference-212-metrics)
5. [Alerting Matrix & SLOs](#5-alerting-matrix--slos)
6. [Cluster Lifecycle & Day-2 Operations](#6-cluster-lifecycle--day-2-operations)
   - [6.6 16h+ Soak Findings: Operational Gotchas, Backpressure & Recent Fixes](#66-16h-soak-findings-operational-gotchas-backpressure--recent-fixes)
7. [Incident Response Playbooks (RB-1 through RB-13)](#7-incident-response-playbooks-rb-1-through-rb-13)
8. [Diagnostic Quick-Reference Cheat Sheet](#8-diagnostic-quick-reference-cheat-sheet)

---

## 1. Architecture Mental Model

The State Store separates **control-plane metadata** from **data-plane replication**:

- **Control Plane (Embedded HashiCorp Raft, `pkg/experimental/statestore/cluster/raftcoord`):**
  - Maintains the versioned routing table (`Table`), node leases (`LeaseTTL = 1.5s`, `MaxDrift = 20ms`), shard replica sets (`Replicas`, `InSync`, `Expanding`), and shard `Term` / `Primary`.
  - Runs **`TargetVoters = 3`** Raft voters spread across availability zones (`--az`); additional nodes (`4..N`) join as Raft **non-voters** (learners).
  - The Raft leader runs the **Controller** (`StepInterval = 250ms`) for shard failover, slow-follower shrinking, anti-flap quarantine (`Degraded`), primary/replica rebalancing, and **automatic dead-voter replacement** (`VoterDeadAfter = 10s`, `VoterReplaceAfter = 5m`).
- **Data Plane (PacificA Primary-Backup Replication, `pkg/experimental/statestore/cluster/replicator.go`):**
  - Each shard has one **Primary** and `RF - 1` **Followers** (`RF = 3` in production).
  - Writes append to the node-shared **WAL** (`Fdatasync` per group-commit batch, LZ4-compressed by default) and replicate synchronously to **all `InSync` and `tableExpanding` peers** before committing (`ackedLSN >= committed`).
  - Reads are served locally by the primary while it holds a valid monotonic lease (`LeaseTTL + MaxDrift = 1520ms` fencing barrier guarantees linearizable reads with zero follower round-trips).
- **Shard Kinds (`--shard-kinds`):**
  - `run` — Execution run state: off-heap `RunIndex` (anonymous mmap, bounded by node-wide `RunIndexBudget`) + 4 MiB hot slab arena + 4 MiB O_DIRECT cold block tier with background defragmentation.
  - `idem` — Idempotency claims & tombstones backed by an in-memory overlay + Pebble. Every cluster hosting `run` shards **must** host `idem` shards (`--idem-shards > 0`).
  - `kv` — Durable KV & list store (Loops) backed by an in-memory overlay (`128 MiB`/shard) + shared-cache Pebble.
  - `queue` — Queue shards with off-heap finalize reservation, run tracker, and Pebble cold index.
- **Node Identity & Disk Generations (`@g<gen>`):**
  - Each formatted data directory carries a persistent store generation. Wiping a node's NVMe and restarting on the same IP/hostname mints a new `@g<gen>`, preventing stale Raft votes, empty-replica primary promotions, or silent log divergence.

### Non-Negotiable Production Rules

1. **Isolate KV pools from Run/Idem and Queue pools** (`--shard-kinds=kv` vs `--shard-kinds=run,idem` / `queue`). Sharing a node-wide WAL with multi-MiB KV writes degrades `IdemClaim` / `Run` write `P99` latency by >1,000× under heavy large-value traffic, and Pebble compaction across colocated KV/Idem/Queue-index DBs competes heavily for CPU (~21%) and heap headroom.
2. **Keep the production default of `--wal-delay=1ms`.** Primaries group concurrent writes before syncing the WAL.  Followers flush replicated batches immediately.  Setting `0s` forces immediate batch syncs and can saturate NVMe under load.  Both settings keep WAL sync enabled.
3. **One process per NVMe drive on multi-NVMe hosts.** Each process defaults to one WAL stripe.  On `i8g.16xlarge` (4× 3.75 TB NVMe), run 4 processes with distinct `--data-dir`, `--bind-addr`, `--raft-addr`, and `--http-addr` to scale throughput ~3.8–3.9×.

---

## 2. Capacity Planning & Empirical Soak Baselines

### 2.1 Reference Hardware Profiles

| Profile | Hardware | Processes / Host | Recommended Shards (`RF=3`) | Verified Role |
|---|---|---|---|---|
| **Standard 3-Node Cell** | `3× i8g.4xlarge` (16 Graviton4 vCPU, 128 GiB RAM, 1× 3.75 TB NVMe, 15 Gbps) | 1 | `state`: 12 Run + 12 Idem<br>`loops`: 12–24 KV<br>`mixed` (dev/small): 12R + 12I + 12KV | Sustains **4.8×–6.4×** current full prod fleet traffic on one 3-node cell |
| **High-Density 3-Node Cell** | `3× i8g.16xlarge` (64 Graviton4 vCPU, 512 GiB RAM, 4× 3.75 TB NVMe) | 4 (1 per NVMe) | `48 Run + 48 Idem` (96 shards) | Sustains **15×–17×** current prod fleet (`89.6k runs/s`, `537.8k ops/s`, `1.91 GB/s` write) |
| **Elastic Spot/AZ Fleet** | `3 ↔ 6× i8g.4xlarge` | 1 | Same as Standard Cell (`TargetVoters = 3`) | Zero-RF-dip scale-out/scale-in, automated Ship-of-Theseus voter rotation |

> **Production Fleet Headroom Reference:** Current prod fleet baseline (9 ScyllaDB nodes, 4.6 TB RAM) runs `2,838 runs/s` avg / `5,296 runs/s` 7d peak, `56.4k ops/s` avg / `81.1k ops/s` peak, `76 MB/s` avg / `123 MB/s` peak logical writes, and `48M–62M` active runs (`~260–520 GB` RF=1 footprint). At 62M active runs, a `3× i8g.4xlarge` cell uses **`~2.77 GiB` `RunIndex` RAM/host** (`2.2%` of 128 GiB) and **`~260–520 GB` NVMe/host** (`7–14%` of 3.75 TB).

### 2.2 Steady-State Calibration (`3× i8g.4xlarge`, `RF=3`, 0 Errors, 0 Violations)

Measured with `--wal-delay=0s`, `4 KB` Run payloads (6 ops/run: Create + 3 Steps + Load + Idem + Delete) and KV Loop lifecycles (13 ops/loop):

| Topology & Group | Workers | Sustained Throughput | Op | P50 (ms) | P95 (ms) | P99 (ms) | **P99.9 (ms)** |
|---|---|---|---|---:|---:|---:|---:|
| **3-AZ `state`** (12R+12I) | 1024 | `21,738 runs/s` (`130.5k ops/s`, `256 MB/s W`) | Create / Step / Load / Del | `13.41 / 8.04 / 0.43 / 8.05` | `19.08 / 12.13 / 0.92 / 12.16` | `23.18 / 16.33 / 1.61 / 16.33` | **`31.66 / 24.06 / 3.05 / 24.02`** |
| **1-AZ `state`** (12R+12I) | 1024 | `21,909 runs/s` (`131.5k ops/s`, `258 MB/s W`) | Create / Step / Load / Del | `12.33 / 8.15 / 0.25 / 8.18` | `18.26 / 12.26 / 0.56 / 12.33` | `22.89 / 16.43 / 1.36 / 16.54` | **`33.49 / 23.23 / 2.87 / 22.68`** |
| **3-AZ `loops`** (12 KV) | 1024 | `17,064 loops/s` (`221.8k kv_ops/s`, `626 W / 373 R MB/s`) | Set / Get / Push / Peek / Del | `5.02 / 0.45 / 4.96 / 0.49 / 10.05` | `8.88 / 1.34 / 8.63 / 1.14 / 15.70` | `11.91 / 2.56 / 11.58 / 2.50 / 19.84` | **`16.47 / 4.86 / 16.15 / 5.21 / 24.97`** |
| **1-AZ `loops`** (12 KV) | 1024 | `17,388 loops/s` (`225.0k kv_ops/s`) | Set / Get / Push / Peek / Del | `4.76 / 0.34 / 4.66 / 0.38 / 9.48` | `8.94 / 1.19 / 8.76 / 0.91 / 16.18` | `13.21 / 2.28 / 12.94 / 2.20 / 21.65` | **`18.93 / 4.95 / 18.79 / 4.85 / 26.96`** |
| **3-AZ `mixed` Run** (12R+12I+12KV) | 768+768 | `15,600 runs/s` (`93.6k ops/s`, `184 MB/s W`) | Create / Step / Load / Del | `14.28 / 8.23 / 0.43 / 8.49` | `20.09 / 12.56 / 0.87 / 12.71` | `25.34 / 16.40 / 1.53 / 16.89` | **`31.16 / 22.35 / 3.00 / 22.71`** |
| **3-AZ `mixed` KV** (12R+12I+12KV) | 768+768 | `8,897 loops/s` (`115.7k kv_ops/s`, `325 W / 194 R MB/s`) | Set / Get / Push / Peek / Del | `7.28 / 0.44 / 7.24 / 0.48 / 14.67` | `12.44 / 1.39 / 12.18 / 1.13 / 22.12` | `16.54 / 3.11 / 16.30 / 3.05 / 27.70` | **`22.63 / 7.19 / 22.31 / 7.11 / 35.21`** |

- **3-AZ vs. Single-AZ trade-off:** Single-AZ eliminates cross-AZ data transfer costs (`$0` inter-AZ) and shaves `~0.14–0.18 ms` off read `P50` (`0.43 → 0.25 ms`), while write throughput and `P99 / P99.9` are virtually identical because WAL batching and `Fdatasync` dominate write latency. Use **3-AZ** whenever AZ failure survival is required; use **single-AZ** only for ephemeral/staging or AZ-pinned cells.

### 2.3 Sustained Multi-Hour Chaos Soak Performance (Including Live Failovers, Scale Churn, Wipes & Netem)

| Soak & Workload | Sustained Rate & Volume | Op | P50 (ms) | P95 (ms) | P99 (ms) | **P99.9 (ms)** |
|---|---|---|---:|---:|---:|---:|
| **5h 3-AZ `state` Hot** (`3↔6× 4xl`, 12 waves) | `25,094 runs/s` (`150.1k ops/s`, `2.53B` ops) | Create / Step / Load / Del | `18.47 / 8.77 / 0.42 / 8.74` | `31.69 / 17.75 / 1.31 / 17.64` | `43.37 / 25.70 / 2.45 / 25.52` | **`72.47 / 41.82 / 5.97 / 40.77`** |
| **5h 3-AZ `state` Cold** (`10–90m` hold) | `1,499 create/s`, `1,231 reopen/s` (`25.2M` runs) | ColdLoad / ColdAppend / ColdReload / ColdDel | `0.52 / 11.79 / 0.41 / 12.17` | `1.35 / 24.02 / 1.27 / 24.36` | `2.33 / 34.30 / 2.33 / 35.00` | **`8.23 / 56.04 / 5.64 / 58.99`** |
| **5h 3-AZ `loops` KV** (`3↔6× 4xl`, 12 waves) | `19,679 loops/s` (`254.6k kv_ops/s`, `719 W / 429 R MB/s`, `3.37B` ops) | Set / Get / Push / Peek / Del | `5.72 / 0.60 / 5.59 / 0.75 / 11.54` | `13.86 / 2.58 / 13.48 / 5.35 / 24.55` | `22.12 / 16.75 / 21.15 / 53.13 / 37.43` | **`47.61 / 78.80 / 43.66 / 86.99 / 66.10`** |
| **5h 3-AZ `mixed` Hot** (`3↔6× 4xl`) | `13,625 runs/s` (`81.5k ops/s`, `1.38B` ops) | Create / Step / Load / Del | `19.93 / 11.40 / 0.41 / 11.33` | `40.27 / 25.46 / 1.37 / 25.25` | `58.24 / 39.37 / 2.53 / 38.73` | **`96.63 / 64.22 / 6.71 / 63.32`** |
| **5h 3-AZ `mixed` KV** (`3↔6× 4xl`) | `7,866 loops/s` (`101.8k kv_ops/s`, `1.72B` ops) | Set / Get / Push / Peek / Del | `9.77 / 0.43 / 9.61 / 0.52 / 19.79` | `24.23 / 2.70 / 23.75 / 3.17 / 43.02` | `37.41 / 8.38 / 36.57 / 14.28 / 62.53` | **`62.21 / 24.57 / 59.18 / 43.40 / 96.71`** |
| **5h 3-AZ `mixed` Cold** (`10–90m` hold) | `999 create/s`, `822 reopen/s` (`16.9M` runs) | ColdLoad / ColdAppend / ColdReload / ColdDel | `0.53 / 15.00 / 0.42 / 15.53` | `1.54 / 34.70 / 1.42 / 34.87` | `2.78 / 52.25 / 2.71 / 54.34` | **`13.96 / 79.26 / 8.69 / 84.55`** |
| **2h 1-AZ `state` Hot** (19 aggressive waves) | `23,826 runs/s` (`142.5k ops/s`) | Create / Step / Load / Del | `16.52 / 9.79 / 0.30 / 9.73` | `29.90 / 18.86 / 1.02 / 18.66` | `43.17 / 26.55 / 2.59 / 26.34` | **`306.71* / 49.59 / 5.76 / 47.98`** |
| **2h 1-AZ `loops` KV** (19 aggressive waves) | `17,388 loops/s` (`225.0k kv_ops/s`, `636 W / 380 R MB/s`) | Set / Get / Push / Peek / Del | `5.91 / 0.34 / 5.71 / 0.43 / 12.00` | `17.02 / 2.44 / 16.55 / 5.40 / 30.13` | `26.29 / 12.15 / 25.47 / 40.58 / 43.05` | **`45.49 / 41.39 / 42.89 / 59.33 / 62.50`** |

*\*The `306.71 ms` Create `P99.9` in the 2h 1-AZ soak included active A3 catchup write-pacing windows (`2.78M` pacing waits during forced full-wipe drills) and 19 chaos waves.*

### 2.4 Payload Bandwidth & Concurrency Saturation Curves (`3× i8g.4xlarge`, Post-Pipelining)

| Workload / Payload Tier | Workers | Peak Throughput | Logical Write | Step P50 / P99 (ms) | Load P50 / P99 (ms) | Limiting Factor |
|---|---:|---:|---:|---|---|---|
| `1 KB` Run+Idem | 1024 | `29,260 runs/s` (`175.6k ops/s`) | `87.4 MB/s` | `5.47 / 11.10` | `0.43 / 2.05` | CPU / WAL batch mutex (~46% host CPU) |
| `16 KB` Run+Idem | 512 | `15,290 runs/s` (`91.8k ops/s`) | `717.9 MB/s` | `5.52 / 10.28` | `0.47 / 1.99` | Balanced CPU + network |
| `64 KB` Run+Idem | 512 | `8,479 runs/s` (`50.9k ops/s`) | `1,592.0 MB/s` | `10.26 / 18.71` | `1.38 / 4.62` | Approaching 15 Gbps NIC |
| `128 KB` Run+Idem | 256 | `3,942 runs/s` | `1,480.3 MB/s` | `11.06 / 21.03` | `1.54 / 5.62` | 15 Gbps NIC (~4.4 GB/s RF=3 total) |
| `512 KB` Run+Idem | 128 | `1,140 runs/s` | `1,712.9 MB/s` | `16.78 / 49.87` | `16.01 / 77.10` | 15 Gbps loadgen NIC cap |
| `1 MB` Run+Idem | 96 | `572 runs/s` | `1,724.8 MB/s` | `22.24 / 88.12` | `45.44 / 203.97` | 15 Gbps loadgen NIC cap |
| **Mixed `1 KB–3 MB`** | 512 | `5,820 runs/s` (`34.9k ops/s`) | `1,515.7 MB/s` | Small `13.44 / 33.30`<br>Bulk `21.48 / 59.75` | `1.36 / 28.14` | NIC / bulk lane |

**Saturation Knee Rule (`3→4× i8g.4xlarge` mixed soak):**
- Optimal operating point: **<= 65–70% host CPU** (`~190–210k combined ops/s` across 3–4 nodes; Run `P99/P99.9` `< 30 / 60 ms`, KV `Set P99/P99.9` `< 25 / 40 ms`).
- Pushing concurrency past the knee (`2,688w → 3,200w`, host CPU `74–82%`) **reduces** aggregate throughput (`210k → 190k ops/s`) while inflating write `P99.9` (`35 → 88 ms`) and KV `Get P99.9` (`12.5 → 43.6 ms`). Scale out horizontally or add NVMe processes before host CPU sustains `> 70%`.

### 2.5 Resource Footprints & Memory/Disk Sizing Formulas

Observed steady-state footprints across 5-hour & 2-hour soaks on `i8g.4xlarge` (128 GiB RAM, 3.75 TB NVMe):

| Group (Final 3 Nodes) | RSS / Node | Disk / Node | Final WAL Bytes (Sealed Segs) | Cold Disk (Cluster Sum) | SMART NVMe TBW (5h) | NVMe Wear |
|---|---|---|---|---|---|---|
| `state` (12R+12I + 90m Cold) | `6.7–8.4 GiB` | `302–303 GiB` | `140–194 MiB` (`0–1` segs) | `839 GiB` (`215k` blocks) | `1.49–1.51 TB` | `0%` (`cw=0`) |
| `loops` (12 KV, `719 MB/s` W) | `4.9–6.5 GiB` | `45 GiB` | `138–140 MiB` (`0` segs) | `0` | `5.06–6.01 TB` | `0%` (`cw=0`) |
| `mixed` (12R+12I+12KV + Cold) | `9.2–11.5 GiB` | `197 GiB` | `130–137 MiB` (`0–1` segs) | `496 GiB` (`127k` blocks) | `2.13–3.27 TB` | `0%` (`cw=0`) |

**Sizing Formulas (Enforced at Startup/Mount):**

1. **`RunIndexBudget` (Off-Heap mmap, `pkg/experimental/statestore/cluster/memlimit.go` & `node.go`):**
   - Auto-default (`--run-index-budget-bytes=0`): **`40%` of cgroup/host RAM** (min `64 MiB`), e.g. `~49.4 GiB` per `128 GiB` host.
   - **Soft watermark = `85%`** (`DefaultRunIndexSoftWatermarkPermille = 850`): above 85%, new client `CreateRecord` calls are shed with `ErrIndexBudgetSoftLimit` while updates, deletes, cold flushes, and WAL replay/replication continue (via overdraft).
   - **Startup safety guard (`ValidateRunIndexBudgetWithInitial`):** Node refuses to boot if `replicasPerNode * initialRunIndexBytes` (`~2.5 MiB/shard` for `65,536` initial runs across 128 sprigs) exceeds the budget or hits `>= 85%`.
   - **Rule of thumb:** `~45–50 bytes/live-run` in `RunIndex` at steady sprig fill (`60–90%`). Size `--run-index-budget-bytes` for at least **`2×` peak active runs × 64 bytes** across all hosted Run replicas (including failover headroom).
2. **Pebble Shared Cache (`--kv-cache-bytes`, `pkg/experimental/statestore/cluster/kv_shard.go` & `memlimit.go`):**
   - Enforced at shard mount:
     ```
     KVCacheBytes >= (kvReplicas * 2 * KVMemTableBytes)
                   + (queueReplicas * 2 * QueueColdIndexMemTableBytes)
                   + 256 MiB (min block cache)
     ```
   - Role-aware auto-defaults (`NodeOffHeapBudgetRatios`):
     - **Mixed 4-engine node:** `8%` of host RAM (min `1 GiB`, `--kv-memtable-bytes = 20 MiB`).
     - **Dedicated KV-only node (`--shard-kinds=kv`):** scales up to `50%` of RAM (`CGO=1`) / `40%` (`CGO=0`).
     - **Dedicated Queue-only node (`--shard-kinds=queue`):** `45%` Queue Arena + `5%` Finalize Pool + **`15%` ColdIndex Pebble cache** (`65%` off-heap total, e.g., `9.6 GiB` on `64 GiB` RAM / `19.2 GiB` on `128 GiB` RAM). Pebble shares one block cache across ColdIndex `'i'` 10-bit prefix Bloom filters (`~1.25 B/key`) and `'s'/'r'/'p'/'q'` SST data/index blocks; `15%` keeps multi-billion cold-item filter sets resident in DRAM without shrinking the Queue Arena, preventing cold scans from evicting `'i'` Bloom filters and turning negative `Enqueue` cold-dedup checks into NVMe reads. If per-node cold backlogs exceed ~4–5B keys and filter-block cache misses appear, raise `--kv-cache-bytes` explicitly or scale out Queue nodes.
3. **Hot Slab Arena (`--run-arena-bytes`):** Default `512 MiB` per Run shard (4 MiB slabs). With 12 Run shards per host at `RF=3`, worst-case hot slab memory is `6 GiB/host`; pressure flush triggers at `75%` (`--run-high-watermark=0.75`) or `5m` age (`--run-flush-age=300s`).
4. **Disk Budget:** Keep **>= 30% free NVMe** to leave headroom for: (a) cold block defragmentation (`50%` live threshold, `14d` sleeper threshold at `< 95%`), (b) full snapshot installs during node replacement (`~45–300 GB`), and (c) shared WAL buffering before A1 byte escalation triggers at `clamp(10% free, 2 GiB, 16 GiB)`.

---

## 3. Key Configuration Reference

All CLI flags accept `STATE_STORE_<UPPER_SNAKE>` environment variables (`cmd/statestore/cmd.go`).

| Subsystem | CLI Flag (`Config` Field) | Exact Default | Production Guidance |
|---|---|---|---|
| **Identity & Net** | `--node-id`, `--az`, `--bind-addr`, `--advertise-addr`, `--raft-addr`, `--raft-advertise-addr`, `--http-addr` | `--http-addr :8080` (`--raft-advertise-addr` defaults to `--raft-addr`) | `--bind-addr` is required; always set `--az` to the real cloud AZ (or failure domain) so Raft voters and shard replicas spread across 3 AZs |
| **Bootstrap** | `--bootstrap-expect`, `--peers`, `--join`, `--no-bootstrap`, `--rf` | `--rf 2` (if expect ≥ 2) | Set `--bootstrap-expect=3 --rf=3 --peers=id=raftAddr@rpcAddr@az,...` on initial 3 voters; set `--join=<seeds> --no-bootstrap` on scaling nodes `4..N` |
| **Shard Pool** | `--shard-kinds`, `--shards`, `--idem-shards`, `--kv-shards`, `--queue-shards` | `16R / 4I / 0KV / 0Q` | Isolate pools: `--shard-kinds=run,idem` (`12–48` Run + `12–48` Idem) vs `--shard-kinds=kv` (`12–24` KV) |
| **Security** | `--auth-token-file`, `--accepted-auth-tokens-file`, `--debug-auth-token-file`, `--tls-cert`, `--tls-key`, `--tls-ca`, `--tls-mtls` | disabled | Always enable TLS/mTLS + `--auth-token-file` in prod (use `--accepted-auth-tokens-file` for zero-downtime token rotation). When cluster auth is enabled without `--debug-auth-token-file`, plain-HTTP `/debug/*` fails closed (`403`); use `inngest statestore debug` over TLS RPC or configure a distinct `--debug-auth-token-file` for loopback-only plain-HTTP `/debug/*` (or configure `HTTPServerTLS`) |
| **WAL** | `--wal-dir`, `--wal-delay`, `--disable-lz4-wal` | `<data-dir>/wal`, `1ms`, LZ4 enabled (`64 MiB` segs) | Keep `--wal-delay=1ms` and LZ4 enabled.  With `WALKeepReplayBytes=0`, reclaim runs every `30s` and on startup. |
| **WAL stripes** | `--wal-stripes` or `STATE_STORE_WAL_STRIPES` | `1` | Choose 1–16 stripes on a new WAL directory.  For multiple stripes, `wal-stripes` in that directory records the shard bindings.  Reuse the same count on restart.  A mismatch stops startup.  All stripes share disk headroom and the node's pending byte limit. |
| **A1 Stuck Fence** | `StuckFenceEscalateAfter`, `StuckFenceEscalateBytes` | `10m` / `clamp(10% free, 2 GiB, 16 GiB)` | Time trigger checks primary liveness (within `LeaseTTL`); byte trigger escalates regardless of primary reachability to prevent node-wide ENOSPC (`1m` min fence on `InSync` peers) |
| **Run Engine** | `--run-index-budget-bytes`, `--run-arena-bytes`, `--run-flush-age`, `--run-high-watermark`, `--key-ttl` | `40% RAM` / `512 MiB` / `300s` / `0.75` / `24h` | Rely on 40% auto-budget in sized containers; monitor soft pressure (`85%`) |
| **Pebble compactions** | `--pebble-max-concurrent-compactions` | `4` per node | KV, Idem and Queue ColdIndex share the slots.  Zero selects the default.  Pebble schedules flushes, downloads and delete-only compactions separately. |
| **Pebble file deletion** | `--pebble-target-byte-deletion-rate` | `0` (disabled) | Target bytes per second per DB for obsolete SST files.  Pebble can exceed the target when space runs low or obsolete files accumulate. |
| **KV, Queue & Idem Caches** | `--kv-cache-bytes`, `--kv-memtable-bytes`, `--idem-pebble-cache-bytes` | auto (`8%` mixed / `15%` Queue-only / `50%` KV-only) / `20 MiB` / auto (`>= 128 MiB`) | Queue-only nodes auto-size `45%` QueueArena + `5%` Finalize + `15%` ColdIndex Pebble (`9.6 GiB` on `64 GiB` RAM) to keep `'i'` 10-bit Bloom filters resident at billion-item cold scale; override `--kv-cache-bytes` upward for extreme cold backlogs |
| **Replication** | `--ack-timeout`, `--repl-max-in-flight`, `--repl-max-in-flight-bulk`, `--repl-max-bulk-batch-bytes`, `--max-concurrent-catchups` | `100ms` (`2s` KV) / `4` / `2` / `4 MiB` / `4` per pool | Run shards have one catchup pool.  Idem, KV and queue shards share the other.  A mixed node can run up to 8 catchups by default.  The node byte budget is `clamp(RAM/16, 16M, 512M)` and the per-shard in-flight budget is `clamp(RAM/(40*shards), 1M, 8M)`. |
| **Snapshot bandwidth** | `--catchup-bandwidth-bytes-per-sec`, `--catchup-flush-bytes-per-sec` | `256 MiB/s` per follower node / `128 MiB/s` per run snapshot flush | Both pools share the follower download limit.  Each concurrent run snapshot flush on the primary has its own limit.  Set either flag to zero for its default or a negative value to disable that limit. |
| **A3 Pacing** | `catchupLiveReplayPaceAfterNoShrink`, `maxCatchupPaceInterval`, `maxCatchupPaceWait`, `maxCatchupPacingBudget` | `3` passes, `100ms` maximum interval, `250ms` maximum reservation, `60s` maximum write pacing per session | Delays primary write replies after commit during slow replay, live stream pressure or an overflow retry |
| **Leases & Raft** | `--lease-ttl`, `--max-drift`, `--report-interval`, `TargetVoters`, `VoterDeadAfter`, `VoterReplaceAfter` | `1.5s` / `20ms` / `300ms` / `3` / `10s` / `5m` | Raft `Heartbeat=1s`, `Election=1s`, `LeaderLease=500ms`, `SnapshotThreshold=8192`, auto voter replace **enabled** |
| **Controller SLA** | `SlowFollowerThresholdUS`, `SlowPrimaryThresholdUS`, `AntiFlapMaxShrinks` | Run/Idem: `50ms` (`5s`), healthy `25ms`; KV: `500ms` (`10s`), healthy `250ms`; `3` slow-shrink episodes in `10m` → `Degraded` (requires spare pool capacity $\ge \max(\lfloor N/2 \rfloor + 1, \text{RF})$) | `NodeDeadAfter=2s`, `ReplaceAfter=5m`, `MaxConcurrentReplicaMoves=1`/kind, `RF1CircuitBreakerRatio=0.10`, `CorrelatedAZBrownoutThreshold=2` |
| **Lifecycle** | `--drain-timeout`, `--metrics`, `--metrics-interval`, `--pprof` | `30s` / `prometheus` / `1s` / `false` | First `SIGTERM` or `SIGINT` checkpoints shards and drains primaries within the same budget.  A second signal cancels both steps. |

---

## 4. Complete Metrics Reference (212 Metrics)

### Naming, Units & Prometheus Exposition

- Every metric is registered via OpenTelemetry (`pkg/telemetry/metrics/statestore.go`, `pkg/experimental/statestore/cluster/metrics.go`, `pkg/experimental/statestore/cluster/clusterfx/metrics.go`, `pkg/experimental/statestore/cluster/raftcoord/metrics.go`) with the `inngest_` prefix and flushed every **`1s`** (zeroed on graceful shutdown).
- **Prometheus `/metrics` naming transformation:** The OTel Prometheus exporter appends full unit names when the metric name does not already end in the full unit token:
  - Unit `By` → `_bytes` (so `..._wal_bytes_written_total` exports as `inngest_statestore_wal_bytes_written_bytes_total`, and `..._replication_lag_bytes_max` exports as `inngest_statestore_replication_lag_bytes_max_bytes`; names already ending in `_bytes` or `_bytes_total` stay unchanged).
  - Unit `ms` → `_milliseconds` (even when the OTel name ends in `_ms`, e.g., `inngest_statestore_lease_min_remaining_ms_milliseconds`, `inngest_statestore_kv_persist_latency_ms_milliseconds`, `inngest_statestore_raftcoord_raft_last_contact_milliseconds`).
  - Unit `us` → `_microseconds` (e.g., `inngest_statestore_op_duration_microseconds_{bucket,sum,count}`, `inngest_statestore_kv_persist_latency_us_microseconds`).
  - Counters end in `_total`; histograms emit `_bucket`, `_sum`, `_count`.
- **Cardinality discipline:** Labels are strictly bounded enums (`shard_kind`, `role`, `mode`, `kind`, `status`, `result`, `op`, `reason`, `direction`, `stage`, `action`, `state`, `compression`, `lane`, `tier`, `block_kind`, `trigger`, `volume`, `age`, `lock`). **Never** node ID, shard ID, run ID, or tenant ID.
- **Standard Histogram Buckets:**
  - Latency (`us`): `25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 25000, 50000, 100000, 250000, 1000000, 5000000`
  - Maintenance / Pacing (`ms`): `1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 5000, 10000, 30000`
  - Catchup Transfer (`ms`): `10, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 300000`
  - Raft Apply (`ms`): `1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 5000, 10000`
  - LSN Lag: `0, 1, 10, 100, 1000, 4096, 10000, 100000, 1000000`
  - Byte Lag (`By`): `0, 1KiB, 16KiB, 64KiB, 256KiB, 1MiB, 4MiB, 16MiB, 64MiB, 256MiB`
  - Payload Size (`By`): `64, 256, 1KiB, 4KiB, 16KiB, 64KiB, 256KiB, 1MiB, 4MiB, 8MiB`

### 4.1 Client, Store RPC & TCP Transport (18 Metrics)

| OTel Metric Name | Type (Unit) | Labels | Healthy Soak Range / Meaning |
|---|---|---|---|
| `inngest_statestore_ops_total` | Counter | `op`, `status`, `shard_kind` | `status="ok"` dominates; `bulk_upgrade` is normal for >256 KiB KV reads; watch `error`/`timeout`/`overlay_full`/`limit_exceeded` |
| `inngest_statestore_op_duration` | Histogram (`us`) | `op`, `shard_kind` | Server-side latency: Load `p50 ~30us / p99 <3ms`, Run write `p99 <25ms`, KV Get `p50 ~50us` |
| `inngest_statestore_client_retries_total` | Counter | `op`, `reason` | Near 0 in steady state; brief spikes expected during failover/transfer |
| `inngest_statestore_rpc_in_flight` | Gauge | `shard_kind` | Tracks active RPC concurrency per node |
| `inngest_statestore_rpc_connections` | Gauge | — | Stable (`~4–12` streams × peers + client pool) |
| `inngest_statestore_rpc_sent_bytes_total` | Counter (`By`) | — | Cluster + client transport egress bytes |
| `inngest_statestore_rpc_received_bytes_total` | Counter (`By`) | — | Cluster + client transport ingress bytes |
| `inngest_statestore_rejections_total` | Counter | `shard_kind`, `reason` | `0` in steady state; reasons: `overlay_full`, `staged_records`, `backpressure`, `arena_memory`, `wal_pending`, `disk_full`, `limit_exceeded`, `index_full`, `index_budget_soft_limit`, `slab_oom`, `not_primary`, `wrong_shard`, `fenced`, `overloaded`, `invalid_arg`, `too_large`, `timeout` |
| `inngest_statestore_payload_bytes_total` | Counter (`By`) | `shard_kind`, `direction` | Cumulative logical read/write payload bytes |
| `inngest_statestore_payload_bytes` | Histogram (`By`) | `shard_kind`, `direction` | Payload size distribution (`read`/`write`) |
| `inngest_statestore_transport_dials_total` | Counter | `result` | `ok` on startup/peer join; watch sustained `failed` or `auth_failed` |
| `inngest_statestore_transport_handler_slots_in_use` | Gauge | `lane` | Active slots per lane (`control`, `repl`, `coord`, `bulk`, `repl_bulk`); compare to limits (`2048` control, `128` coord, `max(512,8*shards)` repl, `max(256,4*shards)` bulk) |
| `inngest_statestore_transport_cancel_frames_total` | Counter | `direction` | Context cancellation frames (`sent`/`received`) |
| `inngest_statestore_transport_bulk_recv_bytes` | Gauge (`By`) | — | Buffered bytes in bulk receive queues; healthy `<< limit` |
| `inngest_statestore_transport_bulk_recv_limit_bytes` | Gauge (`By`) | — | Configured bulk receive limit (`clamp(RAM/16, 64M, 512M)`) |
| `inngest_statestore_transport_overloads_total` | Counter | `lane`, `reason` | **Must be `0`** (`0` across >2.4 TB in soaks); reasons: `bulk_recv_budget`, `pending_budget`, `overload_queue_saturated` |
| `inngest_statestore_transport_accept_errors_total` | Counter | — | Must be `0` (non-zero indicates FD exhaustion or listener errors) |
| `inngest_statestore_transport_stream_errors_total` | Counter | — | Near `0` in steady state; spikes during peer crashes/partitions |

### 4.2 Run Engine, `RunIndexBudget` & Cold Tier (41 Metrics)

The two live age gauges sum the latest completed scan from each open primary.  A scan takes about five minutes and can take longer under load.  A new primary contributes zero until its first scan completes.  Each run's age comes from its ULID when its index slot is read.  The ranges have inclusive upper limits.  An old run can still be active.

| OTel Metric Name | Type (Unit) | Labels | Healthy Soak Range / Meaning |
|---|---|---|---|
| `inngest_statestore_live_records` | Gauge | `tier`, `shard_kind` | Total live Run records across mounted shards (`tier="all"`) |
| `inngest_statestore_run_live_by_age` | Gauge | `age` | Live runs in `0_5m`, `5m_1h`, `1h_6h`, `6h_24h`, `1d_7d`, `7d_30d`, `30d_90d`, `90d_365d` and `over_365d` |
| `inngest_statestore_run_live_bytes_by_age` | Gauge (`By`) | `age` | Estimated hot slab chunks, cold pages and jumbo blocks per range.  Hot defer payloads use their stored length.  Prometheus exports `inngest_statestore_run_live_bytes_by_age_bytes` |
| `inngest_statestore_hot_slab_bytes` | Gauge (`By`) | `shard_kind` | Allocated hot slab arena bytes; stays `< 75%` of capacity via pressure flush |
| `inngest_statestore_hot_slab_capacity_bytes` | Gauge (`By`) | `shard_kind` | Total hot slab capacity (`512 MiB × mounted Run shards`) |
| `inngest_statestore_hot_slab_free_slabs` | Gauge | — | Free 4 MiB slabs in hot pool; watch approaching `0` |
| `inngest_statestore_run_index_entries` | Gauge | `state` | `live` + `tombstone` entries in off-heap `RunIndex` |
| `inngest_statestore_run_index_capacity` | Gauge | — | Total `RunIndex` slot capacity across mounted shards |
| `inngest_statestore_run_index_bytes` | Gauge (`By`) | — | Off-heap anonymous mmap bytes allocated for `RunIndex` |
| `inngest_statestore_run_index_max_sprig_fill_permille` | Gauge | — | Max sprig occupancy (`0..1000`); transient `900–1000` before sprig growth is normal if budget has headroom |
| `inngest_statestore_run_index_early_tomb_evictions_total` | Counter | — | Within-TTL (`5m`) tombstones evicted early due to sprig pressure |
| `inngest_statestore_run_index_budget_used_bytes` | Gauge (`By`) | — | Bytes reserved against node-wide `RunIndexBudget` (`1–2%` in 5h soak) |
| `inngest_statestore_run_index_budget_bytes` | Gauge (`By`) | — | Configured node-wide `RunIndexBudget` (`40%` RAM default) |
| `inngest_statestore_run_index_soft_pressure` | Gauge | — | **`0`** (`1` when `used >= 85%` of budget → shedding new `CreateRecord`) |
| `inngest_statestore_run_index_soft_rejects_total` | Counter | — | **`0`**; increments when client `CreateRecord` is shed at `85%` watermark |
| `inngest_statestore_run_index_replay_overdrafts_total` | Counter | — | **`0`**; non-zero means WAL replay exceeded `RunIndexBudget` (allowed so recovery never deadlocks) |
| `inngest_statestore_run_index_overdraft_bytes` | Gauge (`By`) | — | **`0`**; bytes currently reserved above `RunIndexBudget` |
| `inngest_statestore_run_index_replicated_apply_overdraft_bytes` | Gauge (`By`) | — | **`0`**; bytes above budget from follower replicated apply |
| `inngest_statestore_run_index_replicated_apply_overdrafts_total` | Counter | — | **`0`**; count of follower applies pushing past budget |
| `inngest_statestore_run_maintenance_errors_total` | Counter | `stage` | **`0`**; background run-engine maintenance errors |
| `inngest_statestore_cold_disk_bytes` | Gauge (`By`) | `block_kind` | Allocated capacity in 4 MiB standard (`cold`) and `jumbo` blocks |
| `inngest_statestore_run_age_at_delete_total` | Counter | `age` | Run age from the ULID at primary deletion.  Disjoint ranges with inclusive upper limits are `0_1s`, `1_10s`, `10_60s`, `1_5m`, `5_15m`, `15_60m`, `1_24h` and `over_24h` |
| `inngest_statestore_cold_live_bytes` | Gauge (`By`) | — | Live record pages in standard blocks |
| `inngest_statestore_cold_nonlive_bytes` | Gauge (`By`) | — | Standard block capacity outside live pages.  Includes unused space, metadata and tombstones |
| `inngest_statestore_cold_defrag_eligible_blocks` | Gauge | — | Unpinned sealed standard blocks that pass the defrag age and density checks |
| `inngest_statestore_cold_defrag_zero_live_blocks` | Gauge | — | Eligible blocks with zero live bytes.  These blocks can still contain required tombstones |
| `inngest_statestore_cold_defrag_eligible_nonlive_bytes` | Gauge (`By`) | — | Estimated reclaim backlog within eligible blocks |
| `inngest_statestore_cold_defrag_oldest_eligible_seconds` | Gauge (`s`) | — | Age since creation of the oldest eligible block.  Zero when none qualify |
| `inngest_statestore_cold_blocks` | Gauge | `state` | Counts of `allocated`, `jumbo`, and `free` 4 MiB cold blocks |
| `inngest_statestore_cold_reads_total` | Counter | `result` | `ok` vs `err`; `err` should be `0` |
| `inngest_statestore_cold_read_duration` | Histogram (`us`) | `result` | Soak baseline: mean `~51 us`, `92% <= 100 us`, `99.9% <= 1 ms` |
| `inngest_statestore_cold_flushes_total` | Counter | `result` | `ok` vs `err`; `err` should be `0` |
| `inngest_statestore_cold_flush_bytes_total` | Counter (`By`) | — | All cold writes including metadata, tombstones and defrag |
| `inngest_statestore_cold_run_flush_bytes_total` | Counter (`By`) | `reason` | Synced run pages including manifests, deltas and jumbo blocks.  Reasons are `age`, `pressure`, `wal_budget`, `restart` and `other` (including explicit flushes) |
| `inngest_statestore_cold_flush_duration` | Histogram (`ms`) | — | Hot-to-cold flush cycle latency |
| `inngest_statestore_cold_defrags_total` | Counter | `result` | `ok` vs `err`; rare transient `err` during shard close/failover is benign; sustained `err` warrants inspection |
| `inngest_statestore_cold_defrag_duration` | Histogram (`ms`) | — | Cold defrag cycle duration with default live copy pacing of `100 MiB/s` per disk-backed shard |
| `inngest_statestore_cold_defrag_recycled_bytes_total` | Counter (`By`) | — | Gross standard block capacity retired by defrag.  Use data volume free space for net recovery |
| `inngest_statestore_cold_defrag_copied_bytes_total` | Counter (`By`) | — | Record pages copied by defrag, including writes before a relocation abort |
| `inngest_statestore_cold_defrag_aborts_total` | Counter | — | Safety aborts included in `cold_defrags_total{result="err"}` |
| `inngest_statestore_cold_halted` | Gauge | — | **Must be `0`**; `1` = fatal NVMe/cold I/O error halted cold tier |

### 4.3 Shared WAL & Disk (17 Metrics)

| OTel Metric Name | Type (Unit) | Labels | Healthy Soak Range / Meaning |
|---|---|---|---|
| `inngest_statestore_wal_bytes` | Gauge (`By`) | — | Steady-state **`130–250 MiB`** (`0–2` sealed `64 MiB` segs); sustained growth `> 2 GiB` means a shard is pinning the WAL |
| `inngest_statestore_wal_segments` | Gauge | `state` | `active = 1`, `sealed = 0–2` steady state |
| `inngest_statestore_wal_bytes_written_total` | Counter (`By`) | `kind` | `raw` (uncompressed) vs `disk` (post-LZ4) — tracks compression ratio & write amplification |
| `inngest_statestore_wal_batches_total` | Counter | `compression` | `lz4` vs `raw` group-commit batches |
| `inngest_statestore_wal_fsync_duration` | Histogram (`us`) | — | NVMe `Fdatasync` latency; healthy Nitro NVMe `< 500–2000 us` |
| `inngest_statestore_wal_halted` | Gauge | — | `1` if any stripe has halted.  Check `halted_wal_stripes` on `/health`. |
| `inngest_statestore_wal_stripe_{halted,pending_bytes,fsync_max_us}` | Gauge | `stripe` | Per-stripe halt flag, pending bytes and maximum sync duration in the last reporting interval.  A single stripe has label `stripe="0"`. |
| `inngest_statestore_wal_stripe_fsync_total` | Counter | `stripe`, `upper_us` | Each sync increments one duration bucket.  Sum the rates across buckets for syncs per second.  The last bucket uses `+Inf`. |
| `inngest_statestore_wal_stripe_{records,batches,raw_bytes,disk_bytes}_total` | Counter | `stripe` | Compare rates by stripe to detect skew.  Node totals already include these writes. |
| `inngest_statestore_wal_errors_total` | Counter | `op` | **Must be `0`** (`fsync`, `write`, `rotate`, `checkpoint`, `reclaim`, `forget`) |
| `inngest_statestore_wal_reclaims_total` | Counter | `result` | Periodic (`30s`) + startup reclaim passes; `err` should be `0` |
| `inngest_statestore_wal_reclaimed_segments_total` | Counter | — | Monotonically rising under write traffic (`731–32k` in soaks) |
| `inngest_statestore_wal_autosync_shards` | Gauge | — | Number of shards participating in WAL auto-sync |
| `inngest_statestore_disk_free_bytes` | Gauge (`By`) | `volume` | Free bytes per volume (`volume="wal"` or `volume="data"`); keep `> 30%` of total |
| `inngest_statestore_disk_total_bytes` | Gauge (`By`) | `volume` | Total bytes per volume (`volume="wal"` or `volume="data"`) |
| `inngest_statestore_disk_full` | Gauge | `volume` | **`0`**; `1` when that volume (`volume="wal"` or `volume="data"`) tripped the disk-full write admission latch |
| `inngest_statestore_pebble_compaction_limit` | Gauge | None | Maximum concurrent compactions the node scheduler permits |
| `inngest_statestore_pebble_compaction_slots_in_use` | Gauge | None | Slots reserved or in use across all DBs on this node |
| `inngest_statestore_pebble_compaction_waiting_dbs` | Gauge | None | DBs waiting for a node slot that have room under their own limit |
| `inngest_statestore_pebble_compaction_registered_dbs` | Gauge | None | Open DBs on this scheduler, including temporary opens during snapshot installs |

Compare nodes with similar write rates.  If all slots stay busy and DBs keep waiting,
check `inngest_statestore_pebble_compaction_debt_bytes` and
`inngest_statestore_pebble_l0_files` by `shard_kind`.  If both keep growing,
test a higher limit on one node and compare WAL fsync p99 with its peers.
Track KV stalls by reason.  A memtable stall means a writer waited for a flush.
An L0 stall means a writer waited for compaction.

### 4.4 KV & Idempotency Storage (25 Metrics)

| OTel Metric Name | Type (Unit) | Labels | Healthy Soak Range / Meaning |
|---|---|---|---|
| `inngest_statestore_kv_overlay_bytes` | Gauge (`By`) | — | Buffered KV overlay bytes; healthy `< 50%` of budget (`< 64 MiB`/shard) |
| `inngest_statestore_kv_overlay_budget_bytes` | Gauge (`By`) | — | Total KV overlay budget (`128 MiB × mounted KV shards`) |
| `inngest_statestore_kv_overlay_pressure_wakes_total` | Counter | — | Early persist wakes above 50% overlay; sustained rate = approaching write-bandwidth ceiling |
| `inngest_statestore_kv_apply_lag_lsn` | Gauge | — | Max `applied - persisted` LSN lag; healthy `< 500`, warning `> 1000` |
| `inngest_statestore_kv_commit_waits_total` | Counter | — | Calls to `Replicator.WaitCommitted` on KV shards that started below the target LSN. Counted on return, including errors and cancellations. |
| `inngest_statestore_kv_commit_wait_duration` | Histogram (`us`) | — | Elapsed time for those calls, including reads waiting on writes. |
| `inngest_statestore_kv_commit_wakeups_total` | Counter | `result` | Commit channel wakeups per waiter. The observed commit LSN stayed `unchanged`, advanced below the target (`partial`), or reached the target (`committed`). |
| `inngest_statestore_kv_persist_latency_ms` | Gauge (`ms`) | — | Latest KV overlay persist flush latency (ms) |
| `inngest_statestore_kv_persist_latency_us` | Gauge (`us`) | — | Latest KV overlay persist flush latency (us); healthy `500–800 us`, warning `> 2000 us` |
| `inngest_statestore_kv_persist_duration` | Histogram (`us`) | — | KV overlay persist latency distribution |
| `inngest_statestore_kv_persist_errors_total` | Counter | — | **Must be `0`** |
| `inngest_statestore_kv_sweep_runs_total` | Counter | — | Periodic (`5s`) TTL expiration sweeps |
| `inngest_statestore_kv_sweep_keys_deleted_total` | Counter | — | Expired KV keys deleted |
| `inngest_statestore_kv_sweep_errors_total` | Counter | — | **Must be `0`** |
| `inngest_statestore_kv_apply_errors_total` | Counter | — | **Must be `0`** |
| `inngest_statestore_kv_pebble_bg_errors_total` | Counter | `kind` | **Must be `0`** (`compaction`, `flush`, `other`) |
| `inngest_statestore_kv_pebble_write_stalls_total` | Counter | — | Pebble stall events. Check the batch metrics below to distinguish flush pressure from compaction pressure. |
| `inngest_statestore_kv_pebble_stalled_batches_total` | Counter | `reason` | Apply batches that waited for a memtable flush (`memtable`) or L0 compaction (`l0`). A batch can count once for each reason. |
| `inngest_statestore_kv_pebble_stall_duration_total` | Counter (`us`) | `reason` | Cumulative time spent waiting for each limit, recorded when Pebble returns from apply. |
| `inngest_statestore_kv_pebble_write_stalls_active` | Gauge | — | **`0`**; `> 0` = KV shard actively stalling writes in Pebble |
| `inngest_statestore_kv_flush_errors_total` | Counter | — | **Must be `0`** |
| `inngest_statestore_idem_overlay_items` | Gauge | — | Entries buffered in Idem write overlay |
| `inngest_statestore_idem_persist_errors_total` | Counter | — | **Must be `0`** |
| `inngest_statestore_idem_pebble_bg_errors_total` | Counter | `kind` | **Must be `0`** (`compaction`, `flush`, `other`) |
| `inngest_statestore_idem_pebble_write_stalls_total` | Counter | — | `0` in healthy steady state |

For a KV soak, compare the number of wakeups per wait with p99 wait latency.
The histogram caps samples per flush, so use the exact wait counter for the ratio.
The result labels describe progress when each waiter resumed. Several peer acknowledgments can arrive before it runs.

```promql
sum by (result) (rate(inngest_statestore_kv_commit_wakeups_total[5m]))
  / scalar(sum(rate(inngest_statestore_kv_commit_waits_total[5m])))

histogram_quantile(0.99, sum by (le) (rate(inngest_statestore_kv_commit_wait_duration_microseconds_bucket[5m])))
```

Compare stall time in seconds by cause over the same window. Use the change in
`kv_pebble_memtable_stall_us` and `kv_pebble_l0_stall_us` in `/debug/shards` to locate affected shards.

```promql
sum by (reason) (increase(inngest_statestore_kv_pebble_stall_duration_microseconds_total[5m])) / 1e6
```

### 4.5 Replication, Catchup, A1/A3, Leases & Controller (59 Metrics)

| OTel Metric Name | Type (Unit) | Labels | Healthy Soak Range / Meaning |
|---|---|---|---|
| `inngest_statestore_shards` | Gauge | `shard_kind`, `role`, `mode` | Hosted replicas by role (`primary`/`follower`) and mode (`primary`, `follower`, `catchup`, `init`, `unmounted`) |
| `inngest_statestore_replica_skew` | Gauge | `shard_kind` | Maximum minus minimum assigned replicas across eligible nodes.  Healthy values are 0 or 1. |
| `inngest_statestore_replica_skew_valid` | Gauge | `shard_kind` | 1 when the current leader has sampled at least one eligible node for this kind.  Ignore skew when this is 0. |
| `inngest_statestore_replica_imbalanced_seconds` | Gauge | `shard_kind` | Continuous time at skew ≥ 2 on this leader.  Returns to 0 on recovery or leadership change. |
| `inngest_statestore_replica_rebalance_last_success_timestamp_seconds` | Gauge | `shard_kind` | Unix seconds of the last completed voluntary move on this leader.  0 means no such completion was observed. |
| `inngest_statestore_replica_rebalance_blocked` | Gauge | `shard_kind`, `reason` | 1 for the current reason an imbalanced pool cannot start another move. |
| `inngest_statestore_shards_under_replicated` | Gauge | `shard_kind` | **`0`** steady state; transient `> 0` during chaos/rebalance (`< 60s`) |
| `inngest_statestore_shards_single_copy` | Gauge | `shard_kind` | **`0`**; `> 0` means `len(InSync) == 1` on `RF > 1` (zero fault tolerance remaining) |
| `inngest_statestore_shards_kept_data` | Gauge | `shard_kind` | **`0`**; `> 0` means replicas on this node need a snapshot and keep their old files until a primary sends one → **[RB-13](#rb-13-replicas-that-keep-data-and-wait-for-a-snapshot)** |
| `inngest_statestore_primaries_not_open` | Gauge | `shard_kind` | **`0`**; sustained `> 0` means writes to those shards are unavailable |
| `inngest_statestore_shards_apply_stalled` | Gauge | `shard_kind` | **`0`**; `> 0` means mounted shard runtime apply loop is stalled on errors or headroom waits |
| `inngest_statestore_node_degraded` | Gauge | — | **`0`**; `1` if table marks `Degraded`, WAL halted, cold halted, or any shard unhealthy |
| `inngest_statestore_fences_total` | Counter | `shard_kind`, `reason` | Primary fencing ops; spikes during failovers/partitions |
| `inngest_statestore_stuck_fenced_escalations_total` | Counter | `shard_kind`, `trigger` | **Design A1:** fenced followers escalated to `needs-catchup` to release pinned WAL (`trigger="time"` or `"bytes"`); `0` steady state, expected during prolonged partitions/chaos |
| `inngest_statestore_table_version` | Gauge | — | Latest routing table version applied; must agree across all live nodes |
| `inngest_statestore_replication_lag_lsn_max` | Gauge | `shard_kind` | Max LSN lag across `InSync`/`Expanding` peers; healthy `< 100–500` |
| `inngest_statestore_replication_lag_bytes_max` | Gauge (`By`) | `shard_kind` | Max estimated byte lag across peers |
| `inngest_statestore_replication_lag_lsn` | Histogram | `shard_kind` | Peer LSN lag distribution |
| `inngest_statestore_replication_lag_bytes` | Histogram (`By`) | `shard_kind` | Peer byte lag distribution |
| `inngest_statestore_catchup_transfers_total` | Counter | `kind`, `stage`, `result` | `delta` / `full` catchup starts & completions (`ok`, `err`, `aborted`) |
| `inngest_statestore_catchup_transfer_bytes_total` | Counter (`By`) | `kind` | Bytes copied during `delta` / `full` catchups |
| `inngest_statestore_catchup_transfer_duration` | Histogram (`ms`) | `kind`, `result` | Soak baselines: delta `6–14s`, full `20–70s` (up to `~200s` under extreme saturation) |
| `inngest_statestore_catchup_pacing_active_shards` | Gauge | `shard_kind` | **Design A3:** `0` steady state; `> 0` during high-write catchup convergence |
| `inngest_statestore_catchup_pacing_reservations_total` | Counter | `shard_kind` | All pacing reservations, including immediate slots |
| `inngest_statestore_catchup_pacing_saturated_total` | Counter | `shard_kind` | Reservations that would push the next slot past 250 ms |
| `inngest_statestore_catchup_pacing_reservation_horizon` | Gauge (`us`) | `shard_kind` | Longest remaining time to the next slot across paced shards |
| `inngest_statestore_catchup_pacing_interval` | Gauge (`us`) | `shard_kind` | Largest effective pacing interval across shards |
| `inngest_statestore_catchup_pacing_min_interval` | Gauge (`us`) | `shard_kind` | Highest minimum interval set by live stream pressure or overflow across active sessions |
| `inngest_statestore_catchup_pacing_waits_total` | Counter | `shard_kind` | Primary writes that waited after commit |
| `inngest_statestore_catchup_pacing_wait_duration` | Histogram (`ms`) | `shard_kind` | **Design A3:** wait duration distribution (`~1.8 ms` mean in 1-AZ soak) |
| `inngest_statestore_lease_renewals_total` | Counter | `result` | Periodic primary lease renewals (`ok` vs `err`) |
| `inngest_statestore_lease_renewal_duration` | Histogram (`ms`) | `result` | Lease renewal RPC latency; healthy `< 5–20 ms` |
| `inngest_statestore_lease_renewal_errors_total` | Counter | `reason` | `0` steady state; spikes during Raft leader election (`~1–2s`) |
| `inngest_statestore_lease_min_remaining_ms` | Gauge (`ms`) | — | **Healthy `> 1000 ms`** (`1,206–1,356 ms` in 5h soak, TTL `1,500 ms`); `< 500 ms` risks read/write fencing |
| `inngest_statestore_quorum_commit_duration` | Histogram (`us`) | `shard_kind`, `result` | Append-to-quorum-commit latency |
| `inngest_statestore_peer_commit_wait_duration` | Histogram (`us`) | `shard_kind` | Each required peer contributes a sample when it acknowledges a previously blocked commit target. Waits can overlap across peers. |
| `inngest_statestore_lock_hold_max` | Gauge (`ns`) | `lock` | Maximum completed exclusive hold per process since the last flush. Idle intervals report zero. Values include scheduler pauses during the hold. |
| `inngest_statestore_slow_follower_events_total` | Counter | `action` | `0` steady state; rises during network/NVMe brownouts |
| `inngest_statestore_isr_changes_total` | Counter | `action`, `reason` | ISR shrinks/expands (`0` in steady state) |
| `inngest_statestore_tombstone_outbox_depth` | Gauge | — | Queued tombstones across up to 64 lanes.  Each lane has 4,096 slots shared by pending deletes and queued keys, plus 8 delivery workers. |
| `inngest_statestore_tombstone_outbox_retries_total` | Counter | `result` | Delivery retries and full lanes.  A full lane increments `result="backpressure"` and rejects new keyed deletes before they enter the WAL.  Retry the delete when capacity returns. |
| `inngest_statestore_tombstone_outbox_delivered_total` | Counter | — | Delivered cross-shard tombstones |
| `inngest_statestore_tombstone_outbox_failures_total` | Counter | `reason` | Watch for exhausted retries.  The queue is in memory and shutdown can interrupt delivery. |
| `inngest_statestore_tombstone_reemit_runs_total` | Counter | `result` | Recovery re-emission passes (`10m` window) |
| `inngest_statestore_catchup_failures_total` | Counter | `shard_kind`, `kind`, `role`, `reason` | Reasons: `start_rpc`, `start_rejected`, `stall_timeout`, `tail_overflow`, `pacing_budget`, `live_stream`, `chunk_copy`, `install`, `replay`, `done_rpc`, `aborted`, `canceled`, `other` |
| `inngest_statestore_catchup_retries_total` | Counter | `shard_kind` | Retries per shard kind (`1–14` total across 5h chaos soak) |
| `inngest_statestore_tail_subscriber_overflows_total` | Counter | `shard_kind` | **Must be `0`** (`0` across 5h + 2h soaks after A3 catchup pacing) |
| `inngest_statestore_repl_batch_errors_total` | Counter | `shard_kind`, `reason` | Replication batch send/ack errors (`0` steady state) |
| `inngest_statestore_repl_budget_blocks_total` | Counter | `shard_kind` | Replication sends stalled waiting on node byte budget |
| `inngest_statestore_repl_byte_budget_used_bytes` | Gauge (`By`) | — | Bytes currently reserved in node replication byte budget |
| `inngest_statestore_repl_byte_budget_limit_bytes` | Gauge (`By`) | — | Configured node replication byte budget (`clamp(RAM/16, 16M, 512M)`) |
| `inngest_statestore_follower_divergences_total` | Counter | `shard_kind`, `reason` | **Must be `0`**; any increment triggers catchup/truncate — investigate immediately |
| `inngest_statestore_replica_proposals_total` | Counter | `shard_kind`, `action`, `result` | Replica-initiated membership proposals |
| `inngest_statestore_controller_steps_total` | Counter | `result` | Controller tick completions (`4/s` on Raft leader) |
| `inngest_statestore_controller_actions_total` | Counter | `action`, `result` | Failovers, shrinks, rebalances, moves executed by controller |
| `inngest_statestore_controller_failover_blocked_total` | Counter | `reason` | Failovers blocked by safety gates (RF=1 circuit breaker, wiped primary, correlated AZ brownout) |
| `inngest_statestore_reconcile_total` | Counter | `result` | Node routing-table reconciliation passes (`ok`/`err`) |
| `inngest_statestore_shard_mount_errors_total` | Counter | `shard_kind` | **Must be `0`**; non-zero = shard failed to open/mount (e.g., Pebble cache budget or disk error) |
| `inngest_statestore_node_register_attempts_total` | Counter | `result` | Registration attempts on startup / rejoin |
| `inngest_statestore_remote_coord_watch_errors_total` | Counter | — | Remote coordinator watch stream errors (if running non-embedded client/node) |

#### Reading peer waits and lock holds

For a primary shard, inspect the peer debug records alongside the quorum histogram.  `commit_wait_lsn` is the first locally eligible commit target still waiting on that peer.  `commit_wait_pending_us` reports its current age.  Further appends keep that target in place until a commit check observes its acknowledgement.  A peer leaving the required set or starting a new process discards the unfinished wait.  `commit_wait_p99_us` and `commit_wait_samples` cover up to 128 completed waits in the last 10 seconds.  A healthy peer can be waiting at the same time as a slow one.  Adding their latencies overstates the delay seen by a client.

The seven lock labels are `ready_hub`, `prov_store`, `queue_stripe`, `queue_commit`, `queue_cold_gate`, `kv_stripe` and `wal`.  The WAL gauge covers writers.  Each flush takes the process maximum across all shards and WAL stripes, including any other nodes in the same process.  Use a mutex profile for time spent waiting to acquire a lock.

### 4.6 Queue Shards & Run Tracker (30 Metrics)

| OTel Metric Name | Type (Unit) | Labels | Healthy Range / Meaning |
|---|---|---|---|
| `inngest_statestore_queue_claim_work_active` | Gauge | — | Active `ClaimWork` long-poll RPCs on this node (limit `--claim-work-limit`, default `512`) |
| `inngest_statestore_queue_claim_work_limit_rejected_total` | Counter | — | `ClaimWork` RPCs rejected by node-wide limit (`0` healthy) |
| `inngest_statestore_queue_overlay_bytes` | Gauge (`By`) | — | Queue overlay bytes across mounted queue shards |
| `inngest_statestore_queue_overlay_budget_bytes` | Gauge (`By`) | — | Configured queue overlay budget (`64 MiB × mounted queue shards`) |
| `inngest_statestore_queue_apply_lag_lsn` | Gauge | — | Max `committed - applied` LSN lag |
| `inngest_statestore_queue_persist_lag_lsn` | Gauge | — | Max `committed - persisted` LSN lag |
| `inngest_statestore_queue_checkpoint_lag_lsn` | Gauge | — | Max `durable - checkpoint` LSN lag |
| `inngest_statestore_queue_unhealthy_shards` | Gauge | — | **Must be `0`**; `> 0` triggers `node_degraded = 1` |
| `inngest_statestore_queue_finalize_rearms_total` | Counter | — | Finalize job re-arms caused by late enqueues (primaries) |
| `inngest_statestore_queue_finalize_reserved_bytes` | Gauge (`By`) | — | Off-heap arena bytes reserved for pending finalize jobs (primaries) |
| `inngest_statestore_queue_tracked_runs` | Gauge | — | Runs tracked in queue run tracker (primaries) |
| `inngest_statestore_queue_finalize_on_empty_runs` | Gauge | — | Tracked runs armed for finalize-on-empty (primaries) |
| `inngest_statestore_queue_finalizing_runs` | Gauge | — | Tracked runs with an active finalize job (primaries) |
| `inngest_statestore_queue_finalize_jobs_queued` | Gauge | — | Finalize jobs waiting in hot window or L0 (primaries) |
| `inngest_statestore_queue_finalize_oldest_queued_age_ms` | Gauge (`ms`) | — | Age since earliest due time of a queued finalize job (primaries) |
| `inngest_statestore_queue_run_tracker_repairs_total` | Counter | `kind` | Reconcile repairs (`enqueue_finalize`, `rearm`, `drop_missing`, `retrack_finalize`, `add_missing`) |
| `inngest_statestore_queue_run_tracker_check_failures_total` | Counter | `kind` | Run tracker vs table disagreements found by reconcile pass |
| `inngest_statestore_queue_run_tracker_anomalies_total` | Counter | `kind` | Apply anomalies (`duplicate_finalize`, `cross_run_add`, `prealloc_miss`) — **must be `0`** |
| `inngest_statestore_queue_run_tracker_digest_mismatches_total` | Counter | — | **Must be `0`**; replica digest mismatch at same LSN |
| `inngest_statestore_queue_run_tracker_undercounts_total` | Counter | — | **Must be `0`**; finalize inspection found live jobs missing from tracker |
| `inngest_statestore_queue_cold_gate_phase_total` | Counter | `stage` | Uses of `coldGateMu` by phase (`wait_refill`, `wait_checkpoint`, `prepare`, `hydrate`, `capture`, `cold_flush`, `index_flush`, `encode`, `write`, `checkpoint`, `index_delete`, `maintain`).  `checkpoint` includes the phases from `prepare` to `write` |
| `inngest_statestore_queue_cold_gate_phase_duration_us_total` | Counter (`us`) | `stage` | Time in each phase.  Claims that need cold items wait while any phase except the two waits runs |
| `inngest_statestore_queue_cold_gate_phase_recent_max_us` | Gauge (`us`) | `stage` | Slowest observation of the last one to two minutes on this node |
| `inngest_statestore_queue_index_delete_keys_retired_total` | Counter | — | Cold index keys queued for deletion after a checkpoint |
| `inngest_statestore_queue_index_delete_keys_deleted_total` | Counter | — | Queued cold index keys deleted.  This rate must keep up with the retired rate |
| `inngest_statestore_queue_index_delete_budget_exhausted_total` | Counter | — | Delete passes that stopped with keys left |
| `inngest_statestore_queue_index_delete_pending_keys` | Gauge | — | Cold index keys waiting for deletion |
| `inngest_statestore_queue_index_delete_pending_bytes` | Gauge (`By`) | — | Memory used by the waiting keys |
| `inngest_statestore_queue_index_delete_epoch_lag` | Gauge | — | Largest difference between the committed spill epoch and the oldest waiting key |
| `inngest_statestore_queue_index_delete_since_tombstone_gc_ms` | Gauge (`ms`) | — | Longest time since a shard completed tombstone GC |

### 4.7 Embedded Raft Coordinator (22 Metrics)

| OTel Metric Name | Type (Unit) | Labels | Healthy Soak Range / Meaning |
|---|---|---|---|
| `inngest_statestore_raftcoord_raft_leader` | Gauge | — | Exactly `1` node in cluster has `1`, all others `0` |
| `inngest_statestore_raftcoord_raft_leader_known` | Gauge | — | **`1`** on all live nodes; `0` = no quorum / election stall |
| `inngest_statestore_raftcoord_raft_role` | Gauge | `role` | `1` for current role (`leader`, `follower`, `candidate`, `shutdown`) |
| `inngest_statestore_raftcoord_raft_term` | Gauge | — | Stable in steady state; rapid climb = election storm |
| `inngest_statestore_raftcoord_raft_leader_changes_total` | Counter | `kind` | `0` steady state; expected on leader restart/kill |
| `inngest_statestore_raftcoord_raft_commit_lag` | Gauge | — | `CommitIndex - AppliedIndex`; healthy `0` |
| `inngest_statestore_raftcoord_raft_last_contact` | Gauge (`ms`) | — | `0` on leader, `< 300 ms` on followers; `> 1000 ms` risks election |
| `inngest_statestore_raftcoord_raft_voters` | Gauge | — | **`3`** (`TargetVoters`) |
| `inngest_statestore_raftcoord_raft_nonvoters` | Gauge | — | `cluster_nodes - 3` (`0` on a 3-node cluster) |
| `inngest_statestore_raftcoord_raft_applies_total` | Counter | `status` | `ok`, `not_leader`, `canceled`, `failed`; watch `failed` |
| `inngest_statestore_raftcoord_raft_apply_duration` | Histogram (`ms`) | — | Leader Raft log apply latency; healthy `p99 < 25 ms` |
| `inngest_statestore_raftcoord_table_proposals_total` | Counter | `kind`, `status` | Table proposals by `CommandType` (`ok`, `not_leader`, `canceled`, `rejected`, `failed`) |
| `inngest_statestore_raftcoord_table_commands_total` | Counter | `kind`, `result` | FSM command applications (`ok`/`error`) |
| `inngest_statestore_raftcoord_reports_total` | Counter | `status` | Node heartbeat reports (`~3.3/s` per node) |
| `inngest_statestore_raftcoord_raft_membership_changes_total` | Counter | `kind`, `result` | Voter promotions, non-voter adds, dead-voter replacements, prunes; watch `result="error"` |
| `inngest_statestore_raftcoord_discovery_rounds_total` | Counter | `result` | Seed discovery rounds while unclustered (`0` once joined) |
| `inngest_statestore_raftcoord_table_version` | Gauge | — | Latest committed table version |
| `inngest_statestore_raftcoord_leader_live_nodes` | Gauge | — | Active leased nodes (leader only, post-grace) |
| `inngest_statestore_raftcoord_leader_dead_nodes` | Gauge | — | **`0`** steady state (leader only) |
| `inngest_statestore_raftcoord_leader_removed_nodes` | Gauge | — | Removed nodes retained in table history (leader only) |
| `inngest_statestore_raftcoord_leader_shards_without_primary` | Gauge | — | **`0`** (leader only); `> 0` = immediate outage on those shards |
| `inngest_statestore_raftcoord_leader_report_age_max` | Gauge (`ms`) | — | Healthy `< 600 ms` (`ReportInterval = 300 ms`; `NodeDeadAfter = 2000 ms`) |

---

## 5. Alerting Matrix & SLOs

### 5.1 Saturation Onset Ladder (Detect Before Clients See Errors)

Watch saturation signals in order so on-call scales out before shedding begins:

1. **Small-Op / Concurrency Saturation (CPU & mutex bound before NVMe):**
   - *Early:* Load/Get `P99/P50` divergence (`P99 > 3–5 ms` while `P50 < 0.5 ms`); Write `P99 > 25 ms` or `P99.9 > 50 ms`; host CPU `> 65%`.
   - *Warning (KV):* `kv_apply_lag_lsn > 500–1000` and `kv_persist_latency_us > 2000` (healthy `500–800 us`).
   - *Shedding:* `rejections_total{reason=~"limit_exceeded|overloaded"}` rises — **alert directly on rejection counters**, because host CPU (`~40%` idle) and NVMe (`< 30%` util) can still look healthy while hot shards shed reads (`KVMaxConcurrentBulkReadsPerShard = 64`).
2. **Large-Value / Write-Bandwidth Saturation:**
   - *Early:* `kv_overlay_bytes / kv_overlay_budget_bytes > 0.5` and `kv_overlay_pressure_wakes_total > 0`; `wal_fsync_duration` climbing (`> 3–5 ms`); NIC approaching line rate.
   - *Shedding:* `rejections_total{reason="overlay_full"}` (`ErrOverlayFull`, client-retried) and `kv_pebble_write_stalls_active > 0`.
3. **Memory / `RunIndexBudget` Pressure:**
   - *Early:* `run_index_budget_used_bytes / run_index_budget_bytes > 0.70`.
   - *Shedding:* `run_index_soft_pressure == 1` (`>= 85%`) and `run_index_soft_rejects_total > 0`.
4. **Disk / Shared WAL Pressure:**
   - *Early:* `wal_bytes > 1 GiB` or `wal_segments{state="sealed"} > 16` sustained `> 2m`.
   - *Escalation:* `stuck_fenced_escalations_total` increments (`trigger="bytes"` or `"time"`), or `disk_free_bytes / disk_total_bytes < 0.25`.

### 5.2 Page Alerts (Sev-1 / Sev-2 — Wake On-Call)

| Alert Name | PromQL Expression | For | Impact & Runbook |
|---|---|---|---|
| **StateStoreWALHalted** | `max(inngest_statestore_wal_halted) > 0` | `0m` | Fatal WAL error on one or more stripes.  See **[RB-8](#rb-8-fatal-storage-halt-wal_halted--cold_halted)** |
| **StateStoreColdHalted** | `max(inngest_statestore_cold_halted) > 0` | `0m` | Fatal NVMe cold-tier error; node degraded → **[RB-8](#rb-8-fatal-storage-halt-wal_halted--cold_halted)** |
| **StateStoreShardsWithoutPrimary** | `max(inngest_statestore_raftcoord_leader_shards_without_primary) > 0` | `15s` | Writes & reads failing for affected shards → **[RB-12](#rb-12-total-quorum-loss--disaster-recovery)** |
| **StateStorePrimariesNotOpen** | `sum(inngest_statestore_primaries_not_open) > 0` | `30s` | Assigned primary unable to open → **[RB-2](#rb-2-empty-disk-node-replacement-on-reused-ip)** / **[RB-12](#rb-12-total-quorum-loss--disaster-recovery)** |
| **StateStoreRaftNoLeader** | `max(inngest_statestore_raftcoord_raft_leader_known) == 0` or `sum(inngest_statestore_raftcoord_raft_leader) != 1` | `15s` | Control plane has no quorum → **[RB-1](#rb-1-dead-raft-voter--active-raft-leader-loss)** |
| **StateStoreSingleCopyShard** | `sum(inngest_statestore_shards_single_copy) > 0` | `2m` | `RF=3` shard down to 1 `InSync` copy (next failure = outage/data risk) → **[RB-4](#rb-4-slow-follower-brownout--degraded-node-triage)** / **[RB-6](#rb-6-catchup-pacing-active-a3--tail-overflows)** |
| **StateStoreShardsKeptData** | `sum(inngest_statestore_shards_kept_data) > 0` | `5m` | Replicas need a snapshot and no healthy replica has sent one yet. If the shard has no primary, their files can be the only copy. Do not delete a data directory → **[RB-13](#rb-13-replicas-that-keep-data-and-wait-for-a-snapshot)** |
| **StateStoreStuckFollowerBlocksWrites** | `sum(increase(inngest_statestore_controller_actions_total{action="timeout_shrink",result="blocked_circuit_breaker"}[2m])) > 0` | `1m` | A follower is alive but does not ack, and the circuit breaker keeps it in `InSync`.  Writes to its shards stall → **[RB-4](#rb-4-slow-follower-brownout--degraded-node-triage)** |
| **StateStoreFollowerDivergence** | `increase(inngest_statestore_follower_divergences_total[5m]) > 0` | `0m` | Replica log divergence detected → inspect immediately, check disk/transport |
| **StateStoreQueueIntegrityAnomaly** | `increase(inngest_statestore_queue_run_tracker_anomalies_total[5m]) > 0` or `increase(inngest_statestore_queue_run_tracker_digest_mismatches_total[5m]) > 0` or `increase(inngest_statestore_queue_run_tracker_undercounts_total[5m]) > 0` | `0m` | Queue run-tracker invariant violation → capture `/debug/shards` & logs immediately |
| **StateStoreQueueColdDataMissing** | `increase(inngest_statestore_queue_cold_segment_missing_total[5m]) > 0` | `0m` | A primary skips Queue v2 jobs because their cold data is not on that node.  The jobs stay in the index, and a replica that has the data can deliver them.  Keep the data directories of every replica, find the pointer in the `claims skip jobs whose payload is gone` log line, and move the primary to a healthy replica |
| **StateStoreRunIndexSoftRejects** | `max(inngest_statestore_run_index_soft_pressure) == 1` or `increase(inngest_statestore_run_index_soft_rejects_total[2m]) > 0` | `1m` | Node shedding new `CreateRecord` at 85% `RunIndexBudget` → **[RB-7](#rb-7-runindexbudget-soft-pressure-or-replay-overdraft)** |
| **StateStoreDiskCritical** | `(inngest_statestore_disk_total_bytes > 0 and (inngest_statestore_disk_free_bytes / inngest_statestore_disk_total_bytes) < 0.15) or inngest_statestore_disk_full > 0` | `2m` | Risk of node-wide ENOSPC / WAL halt on `volume="wal"` or `volume="data"` → **[RB-5](#rb-5-shared-wal-disk-filling--stuck-fenced-shard)** |
| **StateStoreStorageErrors** | `increase(inngest_statestore_wal_errors_total[5m]) > 0` or `increase(inngest_statestore_kv_persist_errors_total[5m]) > 0` or `increase(inngest_statestore_idem_persist_errors_total[5m]) > 0` or `increase(inngest_statestore_kv_pebble_bg_errors_total[5m]) > 0` or `increase(inngest_statestore_idem_pebble_bg_errors_total[5m]) > 0` | `1m` | Persistent storage engine error → **[RB-8](#rb-8-fatal-storage-halt-wal_halted--cold_halted)** |
| **StateStoreLeaseDangerLow** | `min(inngest_statestore_lease_min_remaining_ms_milliseconds) < 500` (where primaries > 0) | `15s` | Primaries close to lease expiry (`TTL=1500ms`) → check Raft leader & network |
| **StateStoreRaftVoterReplaceErrors** | `increase(inngest_statestore_raftcoord_raft_membership_changes_total{result="error"}[10m]) > 0` | `2m` | Auto dead-voter replacement failing → **[RB-1](#rb-1-dead-raft-voter--active-raft-leader-loss)** |
| **StateStoreHighErrorRate** | `sum(rate(inngest_statestore_ops_total{status=~"error|timeout|fenced"}[2m])) / sum(rate(inngest_statestore_ops_total[2m])) > 0.005` | `2m` | >0.5% client-visible error rate (note: `bulk_upgrade` is excluded) → triage via `/debug/status` & `/debug/shards` |

### Cold reclaim alerts

The run maintenance worker wakes when a sealed block falls below half full or a tombstone batch reaches disk.  It checks pins and block epochs before each retirement.  The periodic pass also finds blocks released by snapshots and blocks that age into eligibility.  The five-second default interval no longer sets the maximum reclaim rate.

| Data volume and backlog | Attempts per pass | Record copy budget | Time budget | Pause with work left |
|---|---:|---:|---:|---:|
| Above 30% free, fewer than 16 candidates | 16 | 4 MiB | 25 ms | 10 ms |
| At most 30% free or at least 16 candidates | 32 | 8 MiB | 50 ms | 2 ms |
| At most 20% free | 64 | 16 MiB | 100 ms | 1 ms |

The worker normally selects the sparsest blocks first and reserves every eighth slot for an older eligible block with live records.  Only a batch with an abort and no successful retirements switches the next scan to circular block ID order.  When pins or required tombstones prevent a retirement, the worker continues through the remaining candidates within the pass limits.

The lowest free-space threshold takes precedence.  Without a data volume sample the worker uses backlog alone.  Each pass checks these limits between files and yields when a WAL or hot slab flush is waiting.  One file can exceed the time or copy budget.  A zero-copy retirement still costs two file syncs.  If a block contains only tombstones and at least half a block of them are still required, the worker leaves the file in place and excludes it from the eligible count for one minute.  This prevents a rewrite from immediately creating another eligible block.  These limits leave the configured copy throttle and write admission thresholds unchanged.

Load [cold-reclaim.rules.yml](statestore/cold-reclaim.rules.yml) through Prometheus `rule_files` and scrape each node at least every 30 seconds.  The rules evaluate each node independently.  Set the forecast fraction to the configured disk rejection threshold in free space (`0.10` for the default 90% used).  An absolute free-byte reserve can trigger admission earlier.

| Alert | Trigger |
|---|---|
| `StateStoreColdBacklogGrowing` | Eligible nonlive bytes trend upward for 10 minutes |
| `StateStoreColdReclaimStalled` | Eligible blocks persist for 2 minutes with no recent recycling, including before the first retirement |
| `StateStoreColdOldBlocks` | Oldest eligible age grows at roughly wall-clock speed for 10 minutes while other blocks retire |
| `StateStoreDataDiskLow` | Data volume below 30% free for 2 minutes |
| `StateStoreDataDiskFilling` | Five-minute trend projects less than 10% free in 30 minutes for 2 minutes |

Inspect `/debug/shards` to locate the backlog.  Compare `rate(inngest_statestore_cold_run_flush_bytes_total[5m])` by reason with recycled and copied byte rates.  Block age includes time before eligibility, so verify persistent sparse blocks with repeat samples.  If free space falls while reclaim debt stays flat, check live bytes, jumbo blocks, shared WAL and snapshot installs.

Validate with `promtool test rules docs/statestore/cold-reclaim.test.yml`.

### Replica placement alerts

Load [replica-skew.rules.yml](statestore/replica-skew.rules.yml) through Prometheus `rule_files`.  Scrape every coordinator at least once every 30 seconds with the same stable `cluster` target label for a given store and a distinct value for each store.  The rules group by `cluster` and `shard_kind`.  A missing cluster label combines stores.  Route the warning and critical severities through Alertmanager.  See [replica skew with healthy primaries](#replica-skew-with-healthy-primaries) for diagnosis.

| Alert | Severity | Trigger |
|---|---|---|
| `StateStoreReplicaSkew` | Warning | Skew ≥ 2 continuously for 10 minutes |
| `StateStoreReplicaRebalanceStalled` | Critical | Skew ≥ 2 for 20 minutes without a completed voluntary move |
| `StateStoreReplicaSkewProlonged` | Critical | Skew ≥ 2 for an hour, even if moves complete |

The rules evaluate every 30 seconds.  They ignore scrapes at least 60 seconds old and keep the last valid result for up to two minutes across a leader election.  If controller steps stop, fresh scrapes can still contain the previous observation.  Check `controller.steps_total` for progress.  A valid sample below two clears the timers immediately.  A newer completion timestamp restarts only the stall timer.  Losing a leader's timestamp does not count as progress.  Keep the comparison offset equal to the evaluation interval.

Run these checks from the repository root before loading changes.

```sh
promtool check rules docs/statestore/replica-skew.rules.yml
promtool test rules docs/statestore/replica-skew.test.yml
```

### 5.3 Warning Alerts (Sev-3 — Investigate During Business Hours / Scale Out)

| Alert Name | PromQL Expression | For | Meaning & Runbook |
|---|---|---|---|
| **StateStoreUnderReplicated** | `sum(inngest_statestore_shards_under_replicated) > 0` | `3m` | Shard still `< RF` beyond normal catchup window (`20–70s`) → **[RB-6](#rb-6-catchup-pacing-active-a3--tail-overflows)** / **[RB-10](#rb-10-shard-stuck-in-expanding-state)** |
| **StateStoreNodeDegraded** | `max(inngest_statestore_node_degraded) > 0` | `5m` | Node quarantined `Degraded` (anti-flap) or shard unhealthy → **[RB-4](#rb-4-slow-follower-brownout--degraded-node-triage)** |
| **StateStoreRaftVotersBelowTarget** | `max(inngest_statestore_raftcoord_raft_voters) < 3` | `10m` | Auto-voter replacement (`~316s`) did not restore 3 voters (e.g., no spare non-voter) → **[RB-1](#rb-1-dead-raft-voter--active-raft-leader-loss)** |
| **StateStoreWALPinned** | `inngest_statestore_wal_bytes > 2147483648` (2 GiB) | `5m` | Shared WAL growing past 2 GiB (normal `< 250 MiB`) → **[RB-5](#rb-5-shared-wal-disk-filling--stuck-fenced-shard)** |
| **StateStoreStuckFencedEscalation** | `increase(inngest_statestore_stuck_fenced_escalations_total[10m]) > 0` | `0m` | Design A1 escalated a stuck fenced shard to protect WAL disk → **[RB-5](#rb-5-shared-wal-disk-filling--stuck-fenced-shard)** |
| **StateStoreTailSubscriberOverflow** | `increase(inngest_statestore_tail_subscriber_overflows_total[5m]) > 0` | `0m` | Catchup tail overflowed despite A3 pacing → **[RB-6](#rb-6-catchup-pacing-active-a3--tail-overflows)** |
| **StateStoreCatchupPacingProlonged** | `sum(inngest_statestore_catchup_pacing_active_shards) > 0` | `3m` | Repeated or overlapping catchup sessions have paced primary writes for over 3 minutes → **[RB-6](#rb-6-catchup-pacing-active-a3--tail-overflows)** |
| **StateStoreRunIndexApproachingSoftLimit** | `(inngest_statestore_run_index_budget_used_bytes / inngest_statestore_run_index_budget_bytes) > 0.70` | `5m` | Plan scale-out before 85% soft shedding → **[RB-7](#rb-7-runindexbudget-soft-pressure-or-replay-overdraft)** |
| **StateStoreRunIndexOverdraft** | `max(inngest_statestore_run_index_overdraft_bytes) > 0` | `2m` | Replay/replication exceeded budget → **[RB-7](#rb-7-runindexbudget-soft-pressure-or-replay-overdraft)** |
| **StateStoreKVOverlayPressure** | `(inngest_statestore_kv_overlay_bytes / inngest_statestore_kv_overlay_budget_bytes) > 0.50` or `max(inngest_statestore_kv_pebble_write_stalls_active) > 0` | `2m` | KV write-bandwidth saturation → **[RB-9](#rb-9-kv-overlay-pressure-pebble-stalls--read-shedding)** |
| **StateStoreTransportOverload** | `increase(inngest_statestore_transport_overloads_total[5m]) > 0` | `1m` | Transport bulk/pending budget saturated → check network & scale out |
| **StateStoreRejectionsSustained** | `sum(rate(inngest_statestore_rejections_total{reason=~"limit_exceeded|overlay_full|slab_oom|index_full|backpressure"}[2m])) > 1` | `2m` | Hot shard or node shedding client requests → check `/debug/topk` & **[RB-9](#rb-9-kv-overlay-pressure-pebble-stalls--read-shedding)** |
| **StateStoreDiskWarning** | `inngest_statestore_disk_total_bytes > 0 and (inngest_statestore_disk_free_bytes / inngest_statestore_disk_total_bytes) < 0.25` | `10m` | Below 25% free NVMe on `volume="wal"` or `volume="data"` → inspect cold blocks & WAL |
| **StateStoreTombstoneOutboxBacklog** | `max(inngest_statestore_tombstone_outbox_depth) > 1024` or `increase(inngest_statestore_tombstone_outbox_retries_total{result="backpressure"}[5m]) > 0` or `increase(inngest_statestore_tombstone_outbox_failures_total[5m]) > 0` | `2m` | Cross-shard Idem tombstone delivery lagging or hitting backpressure (4,096 slots per lane) |
| **StateStoreFailoverBlocked** | `increase(inngest_statestore_controller_failover_blocked_total[5m]) > 0` | `1m` | Safety breaker blocked failover (`RF1`, wiped primary, or correlated AZ brownout) |
| **StateStoreLatencySLO** | Run Read `P99.9 > 15ms`; Run Write `P99.9 > 100ms`; KV Get `P99.9 > 30ms`; KV Set `P99.9 > 80ms` | `5m` | Sustained latency SLO breach → check host CPU, A3 pacing, primary skew ([RB-11](#rb-11-post-failover-primary-imbalance)) |

> **Known Observability Gap (Track for Follow-Up):** There is not yet a dedicated `inngest_statestore_expanding_max_age_ms` gauge for how long a shard has been stuck in `Expanding`. Until added, monitor `StateStoreUnderReplicated` (>3m) and check `/debug/shards` for peers with `expanding != []` (see [RB-10](#rb-10-shard-stuck-in-expanding-state)).

---

## 6. Cluster Lifecycle & Day-2 Operations

### 6.1 Bootstrapping a New 3-Node Cluster

Start 3 voter nodes across 3 AZs with identical `--bootstrap-expect=3`, `--rf=3`, shard counts, and `--peers`:

```bash
# Example: Dedicated Run + Idem pool node (repeat on n0/az-a, n1/az-b, n2/az-c)
inngest statestore node \
  --node-id=n0-d0 \
  --az=us-east-2a \
  --bind-addr=0.0.0.0:9000 \
  --advertise-addr=10.0.1.10:9000 \
  --raft-addr=10.0.1.10:9001 \
  --http-addr=0.0.0.0:8080 \
  --data-dir=/mnt/nvme0/statestore \
  --bootstrap-expect=3 \
  --peers=n0-d0=10.0.1.10:9001@10.0.1.10:9000@us-east-2a,n1-d0=10.0.2.10:9001@10.0.2.10:9000@us-east-2b,n2-d0=10.0.3.10:9001@10.0.3.10:9000@us-east-2c \
  --rf=3 \
  --shard-kinds=run,idem \
  --shards=12 \
  --idem-shards=12 \
  --wal-delay=1ms \
  --metrics=prometheus \
  --auth-token-file=/etc/statestore/auth.token \
  --tls-cert=/etc/statestore/tls.crt \
  --tls-key=/etc/statestore/tls.key \
  --tls-ca=/etc/statestore/ca.crt \
  --tls-mtls
```

For a dedicated KV pool, replace `--shard-kinds=run,idem --shards=12 --idem-shards=12` with `--shard-kinds=kv --kv-shards=18 --kv-cache-bytes=4294967296`.

**Verify bootstrap convergence:**
- `curl -s http://10.0.1.10:8080/ready` returns `200 {"status":"ready",...}`. If `503`, inspect `reason` and `missing_seeds`.
- `inngest statestore status --seeds=10.0.1.10:9000,10.0.2.10:9000,10.0.3.10:9000 --cluster` shows 3 live nodes, `voters=3`, `under_replicated=0`.

### 6.2 Scaling Out (`3 → 4 → 6` Nodes)

1. Provision the new NVMe host(s) in balanced AZs with **empty `--data-dir`**.
2. Start with `--join=<seed1:9000,seed2:9000,seed3:9000> --no-bootstrap` (do **not** set `--bootstrap-expect` on joining nodes) and matching `--shard-kinds`, TLS, and auth token.
3. The node discovers the Raft leader, joins Raft as a **non-voter** (`--voter=false` automatically on join), registers in the routing table, and returns `/ready = 200` within `~1–5s`.
4. **Automatic Rebalancing:** After `ReplicaRebalanceSettle = 15s`, the controller moves replicas using zero-RF-dip `RF+1` moves (`MaxConcurrentReplicaMoves = 1` per shard kind, `ReplicaMoveTimeout = 5m`) and rebalances primaries (`PrimaryRebalanceSettle = 10s`).
   - *Soak timing benchmark:* Adding a 4th/5th/6th node converges to symmetric replica & primary counts in **`~150–280s`** on `state`/`loops` under full write load (`0` errors, `0` RF dips).

### 6.3 Scaling Down & Decommissioning a Node (`6 → 5 → 3`)

1. **Drain the node first** via `cluster.Client.DrainNode(ctx, nodeID, true)` (sets `Drain=true` in the routing table via `MsgAdminDrainNode`).
   - `/ready` immediately transitions to `503` (`reason="draining"`).
   - The controller transfers all primaries off the draining node and migrates its follower replicas onto remaining nodes (keeping `RF=3` throughout; if a voter is being drained, Raft auto-voter replacement swaps a healthy non-voter into the voter set first).
2. **Wait for evacuation:** Confirm via `/debug/shards` (or `inngest statestore debug shards`) that `mounted_shards == 0` on the draining node and `under_replicated == 0` cluster-wide.
   - *Soak timing benchmark:* `50–170s` per scale-down step under full load (after the `checkExpandLocked` continuous-write fix).
3. **Stop & terminate the node:** Send `SIGTERM` (`inngest statestore node` drains up to `--drain-timeout=30s`, closes within `10s`, exits `0`).
4. **Automatic Raft Non-Voter Pruning:** After `ReplaceAfter = 5m` (`~323–325s` observed in soaks), the Raft leader automatically prunes the departed dead non-voter from the Raft configuration (`voters=3, nonvoters=0` restored automatically).

### 6.4 Graceful Rolling Restarts & Zero-Downtime Upgrades

> **Data-Loss Prevention Rule:** On an `RF = 3` pool, **never overlap node restarts**. Never advance on a fixed timer (`sleep 75s`); two overlapping restarts plus `ProposeTimeoutShrink` / failover can collapse a shard's `InSync` set to `RF = 1` (`shards_single_copy > 0`). If a Spot termination or hardware failure hits that sole surviving `InSync` node before followers finish catchup, committed data on that shard can be stranded (`no_candidate`).

A restarted node waits for its own boot ID in the routing table before it mounts replicas or discards unassigned WAL records.  Use a unique boot ID for each process.  Check the restarted node's `/ready` endpoint and verify replication again.  The first cluster status response can still describe the previous process.

#### Hard Invariants (Must Hold Before Stopping Any Node)

Verify across **every live node** in the pool before initiating a restart (including Node #1):

1. `inngest_statestore_shards_under_replicated == 0` cluster-wide.
2. `inngest_statestore_shards_single_copy == 0` (every shard has `len(in_sync) >= 2`, and at `under_replicated == 0` all shards are `RF = 3`).
3. `inngest_statestore_primaries_not_open == 0` and zero shards have `expanding != []` in `/debug/table`.
4. `/ready == 200` on every node in the pool and `inngest_statestore_node_degraded == 0`.
5. Free disk headroom (`disk_free_bytes > 30%`) and healthy WAL (`wal_bytes < 2 GiB`) so restarted nodes do not stall behind multi-minute WAL replay (`startup` tail eviction risks full snapshot transfers).

#### Standard Rolling Upgrade Procedure (Zero-RF-Dip)

1. **Pre-stage & verify binary on all hosts first** (zero downtime step): copy the new binary alongside the running one (keeping a `.prev` rollback copy) and verify SHA-256 checksums on every node before restarting any service.
2. **Pre-flight cluster convergence**: run `inngest statestore status --cluster` (or inspect `/debug/table` and `/metrics`) and confirm all 5 invariants above hold.
3. **Gracefully stop ONE target node**:
   - **Optional preparation for busy nodes.** Run `inngest statestore --node-addr <rpc-address> admin --timeout 60s prepare-restart --node <node-id>` while the node serves traffic.  This checkpoints the selected node without draining it.  You can also transfer primaries to `InSync` peers with `admin transfer-primary`.
   - Send one `SIGTERM` or `SIGINT`.  The node sets `/ready` to 503 and logs the start of checkpointing while replication continues.  Checkpointing gets up to 5 seconds or one quarter of the remaining drain window, whichever is shorter.  The node logs the number of covered, skipped, pending and failed shards, then transfers primaries with the remaining time.  The default `--drain-timeout` is 30 seconds.  `--skip-drain` skips both steps.
   - *Caution with `admin drain`:* `DrainNode` also triggers controller replica evacuation off the draining node after `ReplicaRebalanceSettle` (`15s`). Use `TransferPrimary` + `SIGTERM` for fast binary restarts without migrating multi-GB cold shards; if you use `admin drain --node <id>`, run `admin drain --node <id> --clear` immediately once the upgraded node rejoins.
   - Allow the drain window plus 10 seconds for close.  A second signal cancels checkpointing and drain.  An in-flight disk sync can still take time to finish.  Interrupted or partial checkpoints leave more WAL to replay at startup.
4. **Atomically swap binary & start** on the **exact same `--data-dir` and `--node-id`**.
5. **Wait for full cluster convergence (no fixed timeout shortcut)**:
   - Poll `/health` (`started: true`) and `/ready == 200` on the restarted node (allow up to `10m` on high-write pools with large WAL replay).
   - Confirm the live binary checksum matches the staged release.
   - Poll **every node** in the cluster until `shards_under_replicated == 0`, `shards_single_copy == 0`, `primaries_not_open == 0`, and all `/debug/table` shards have `len(in_sync) >= RF` and `expanding == []` before moving to the next node.
   - *Soak timing benchmark:* Full 6-node rolling restart under `140–250k ops/s` completes in **`96–212s`** (`loops`/`state`, up to `~460s` on heavy 3-AZ cold workloads) with `0` consistency violations.

#### Preemption & Interrupted-Rollout Safeguards

- **Spot / preemptible instances:** Wire cloud termination listeners (e.g., EC2 IMDSv2 `spot/instance-action` 2-minute notice) to immediately trigger `admin drain --node <id>` + primary transfers before termination so Spot nodes never die while holding sole `InSync` ownership or active primaries.
- **Unexpected failure mid-rollout:** If any node crashes, restarts unexpectedly, or receives a Spot termination notice during or shortly after a rolling upgrade, **halt the rollout immediately**. Wait for replacement and full catchup convergence (`under_replicated == 0`, `single_copy == 0`) before restarting any other node.
- **Emergency rollout on an already under-replicated cluster:** Never restart a node that appears as the sole `InSync` member (`len(in_sync) == 1`) of any shard. Inspect `/debug/table` first and upgrade lagging/non-sole-`InSync` nodes first, waiting for `under_replicated == 0` before touching healthy sole-`InSync` holders.

#### Improving Under-Replication Recovery (Observed Soak Bottlenecks)

During the `200k+ ops/s` `exec-e2e` soak (16–19 GiB `run` shards), clearing `under_replicated > 0` took >15m when multiple `run` shards needed catchup. Observed bottlenecks and follow-up optimizations:

1. **Catchup wait time.** `CatchupSem` (`4` node-wide slots) suffered head-of-line starvation during `exec-e2e` recovery (`31 of 35` `runCatchup` goroutines blocked >`14m` on `CatchupSem` while `4` multi-GB `run` snapshots transferred), starving zero-lag `idem`, `kv`, and `queue` shards from completing their sub-second `RegisterExpanding` handshake. Run snapshots now use separate slots from `idem`, `kv`, and `queue`.  Delta catchups still wait behind full snapshots in the same pool.  Remaining work includes separating delta catchups, excluding queue time from `escalateStuckFencedShardLocked`, and prioritizing shards with a single copy or shards that block WAL reclamation.
2. **Snapshot bandwidth.** The soak used a shared download limit of `128 MiB/s` with `9–15 GiB/min` of WAL writes.  Followers now default to `256 MiB/s`.  Check disk latency and network use when tuning this limit.  On upgrade, `STATE_STORE_CATCHUP_BANDWIDTH_BYTES_PER_SEC` controls downloads only.  If you previously set a custom limit for both operations, set `STATE_STORE_CATCHUP_FLUSH_BYTES_PER_SEC` to the same value to retain the old flush rate.
3. **Checkpoint coverage and snapshot pins.** The shutdown checkpoint pass reduces local replay.  A delta rejoin also requires a matching WAL prefix and enough retained history on the primary.  Keep snapshot WAL pins scoped to active transfers.
4. **Fast-path `BeginExpand` / `ExpandInSync` when lag hits zero:** Followers that already reached `mode="follower"` with `applied_lsn ≈ committed_lsn` still waited minutes under high write load (`abort_expand` / retry backoff). Prioritize expansion proposals when `len(in_sync) < 2`.

#### Latency-Neutral Rolling Upgrade Improvements

During clean `unified` rolling restarts (`110–123k ops/s`), `ClaimWork` shifted briefly from `p50=7 ms / p99=40–48 ms` to `p50=8–12 ms / p99=50–90 ms` (with `123–218 ms` handoff ticks). Planned improvements to make rolling releases latency-neutral:

1. **Stagger `CmdTransferPrimary` rather than concurrent bulk handoff:** `Store.Stop()` drains up to `16` primaries concurrently (`defaultDrainConcurrency = 16`), bunching client routing refreshes and WAL/lease transitions. Stagger primary transfers (`1` shard every `100–250ms`) *before* stopping the node while `/ready = 503`.
2. **Eliminate the `N -> N-1` capacity squeeze (`N+1` or blue/green surge):** On pools running at high utilization, restarting 1 of 4 nodes pushes remaining nodes `+33%` load until catchup and primary rebalance finish. Either size with `N+1` headroom or scale out `+1` surge node on the new SHA, rebalance zero-RF-dip, and drain the oldest node cleanly.
3. **Delta catchup and snapshot I/O.** Measure delta fallback after planned restarts.  Pace background catchup I/O below NVMe and CPU saturation to protect foreground `WaitCommitted` and `ClaimWork` traffic.
4. **Two-phase drain signaling before transport teardown:** Advertise `Drain=true` / `/ready=503` and allow in-flight RPCs/routing caches to settle briefly before closing active TCP streams so clients avoid reconnect/retry spikes.

#### Rollback Floor & Format Compatibility

- **Oldest supported rollback build:** The initial production launch build (`FormatVersion = 1`, WAL `segmentVersion = 1`, TCP `protocolVersion = 1`) is the minimum supported rollback floor. Never roll back a node to pre-launch development builds.
- **Enforcement:**
  - Each node persists `<data-dir>/format.json` (`{"format_version":1,"min_reader_version":1}`) atomically before opening the WAL or Pebble and fails closed (`ErrIncompatibleFormat`) if `min_reader_version` exceeds the binary's `CurrentFormatVersion`.
  - WAL `Open` validates `wal.ckpt` before segment recovery and fails closed on CRC-valid unsupported segment versions/flags, batch versions/flags, or checkpoint versions without truncating or deleting segments.
  - `Table.MinFormatVersion` (initialized via `CmdInit` and exposed with each node's `format_version` on `GET /debug/status`) rejects `CmdRegisterNode` from nodes below the cluster floor.
- **Future format changes (v2+):** Use a two-phase rollout — ship readers that understand the new format first while keeping `min_reader_version` at the previous version, then raise `min_reader_version` / `Table.MinFormatVersion` (via `CmdSetMinFormatVersion`) only after all nodes are upgraded and rollback to the old version is no longer needed.

### 6.5 Admin Tooling Surface (CLI vs. Wire RPC / Go API)

| Capability | CLI (`inngest statestore ...`) | HTTP Endpoint | Wire RPC / Go API |
|---|---|---|---|
| Node & cluster status | `status [--cluster]` | `GET /debug/status` | `MsgAdminStatus` (`admin.Client.Status`) |
| Health / Readiness | `debug ready` (exit `1` if not ready) | `GET /health`, `GET /ready` | `MsgAdminDebugReady` |
| Routing table | `debug table` | `GET /debug/table` | `MsgGetTableReq` |
| Shard details & peers | `debug shards [--cluster]`, `debug shard <id>` | `GET /debug/shards`, `GET /debug/shard?id=N` | `MsgAdminDebugShards`, `MsgAdminDebugShard` |
| Raft & auto-voter state | `debug raft` | `GET /debug/raft` | `MsgAdminDebugRaft` |
| Leader heartbeats & seed probe | `debug reports [--discover]` | `GET /debug/reports[?discover=1]` | `MsgAdminDebugReports` |
| Hot keys / noisy tenant | `debug topk`, `debug tenant <id>` | `GET /debug/topk`, `GET /debug/tenant?tenant=X` | `MsgAdminDebugTopK`, `MsgAdminDebugTenant` |
| Drain / Undrain node | `admin drain --node <id> [--clear]` | — | `cluster.Client.DrainNode(ctx, nodeID, drain)` (`MsgAdminDrainNode`) |
| Planned primary transfer | `admin transfer-primary --shard <id> --to <node>` | — | `cluster.Client.TransferPrimary(ctx, shardID, toNodeID)` (`MsgAdminTransferPrimary`) |
| Planned `RF+1` replica move | `admin move-shard --shard <id> --from <node> --to <node>` | — | `cluster.Client.MoveShard(ctx, shardID, from, to)` (`MsgAdminMoveShard`) |
| Add epoch | `admin add-epoch --shards <spec> [--start-ms <ms> \| --lead <dur>]` | — | `cluster.Client.AddEpoch(ctx, startMS, shards)` (`MsgAdminAddEpoch`) |
| Remove empty node | `admin remove-node --node <id>` | — | `cluster.Client.RemoveNode(ctx, nodeID)` (`MsgAdminRemoveNode`) |
| Force remove dead follower | `admin force-remove-member --shard <id> --node <id>` | — | `cluster.Client.ForceRemoveMember(ctx, shardID, nodeID)` (`MsgAdminForceRemoveMember`) |
| Emergency primary election | `admin force-elect --shard <id> --node <id> [--allow-data-loss]` | — | `cluster.Client.ForceElect` / `ForceElectAllowDataLoss` (`MsgAdminForceElect`) |
| Clear `Degraded` flag | `admin clear-degraded --node <id>` | — | `cluster.Client.ClearNodeDegraded(ctx, nodeID)` (`MsgAdminClearNodeDegraded`) |
| Manual Raft voter swap | *(RaftCoord Go API)* | — | `raftcoord.ReplaceVoter` / `AddVoter` / `RemoveServer` |

---

### 6.6 16h+ Soak Findings: Operational Gotchas, Backpressure & Recent Fixes

This review section summarizes operational failure modes, built-in backpressure limits, and recent fixes surfaced during the `16h+` `unified` + `exec-e2e` AWS NVMe soak campaign (`sha=3e7e99ee7af8` and preceding builds).

#### Operational Gotchas Requiring Operator / Design Attention

1. **Cold disk growth during the `exec-e2e` soak**
   - **Soak build.**  Deleting a run reduced the live byte count, but its file kept consuming space until recycling.  The worker attempted up to eight 4 MiB blocks every five seconds with a 500 ms time budget.  This limited gross reclaim to 6.4 MiB/s per shard, or about 60 MB/s across nine shards.
   - **Observed load.**  At 6× `execsoak` (8.8k workflows/s and 32k steps/s), 20% of workflows slept for 45–90 seconds.  With `--run-flush-age=30s`, age flushes wrote about 140 MB/s per node while the hot slab used 2.25 GiB of 4.83 GiB and in-flight workflows held steady at 250k.  Disk usage grew by about 80 MB/s until `n3-d0` had 85 GiB free.  Reducing load to 1× with 2% sleepers let free space rise to 94 GiB within minutes.
   - **Old sparse blocks.**  The soak build selected blocks by live bytes, so newer empty blocks could keep older blocks with surviving runs waiting indefinitely.  The live index on `n3-d0` included roughly 627k entries from earlier runs.  Defrag preserves live records.  Check workflow ownership and expiration before treating old entries as abandoned.
   - **Current behavior.**  The worker wakes on cold storage changes and adjusts its pass budget to backlog and data volume headroom.  A block that needs no record copies consumes no copy budget.  The worker still verifies pins and tombstones before recycling the file.  See [Cold reclaim alerts](#cold-reclaim-alerts) for scheduling limits and Prometheus rules.
   - **Operator action.**  Keep the production default `--run-flush-age=300s` unless measurements justify a change.  Load the alert rules and compare flush bytes by reason with eligible nonlive bytes and data volume free space.  If the backlog grows while free space falls, reduce incoming work and inspect `/debug/shards` for blocked reclaim.

2. **`100 ms` Single-Timeout Eviction + Go GC / Queue `coldGateMu` Contention Loop (`unified`)**
   - **Root causes identified in live trace (`sha=3e7e99ee7af8`):**
     - **Zero-tolerance control-lane eviction:** Non-KV shards (`queue`, `run`, `idem`) use `defaultAckTimeout = 100ms` (`cluster/replicator.go`) while followers hold `Follower.mu` across `WAL.WaitDurable` (`cluster/follower.go`). On the **first** timeout (`errs == 1`), `handleDataBatchResult` fires `noteClaimBackpressure` and `ProposeTimeoutShrink` / `CmdAbortExpand` (`cluster/replica.go`), evicting healthy followers on any brief >100ms pause.
     - **Tight GC headroom + Pebble compaction CPU (~21%) triggering >50–77ms STW pauses (`n5-d0`):** With `HeapAlloc ~9.3 GiB` vs. `NextGC ~10.4 GiB` (~10% headroom) plus ~21% CPU in Pebble `compactAndWrite` across colocated `kv`/`idem`/`queue-idx` DBs, `n5-d0` hit `4.03 GCs/s` (`p99 = 57.15ms`, `max = 76.7ms`) and `4.15ms` median `wal_fsync_p99` (`88.5ms` max), triggering simultaneous multi-shard `100ms` timeout bursts (`2,688` delta catchups) and `table_version` churn (`42,000+`).
     - **Queue cold/index bloat & `coldGateMu` serialization (`shard 45` on `n4-d0`):** `shard 45` (`4.5 GiB` `qblk`, `1.2 GiB` / `153` SSTs in `queue-idx`, `7.83M` defrag survivors) spent `531ms` avg (`625–722ms` max) holding `coldGateMu` in `SpillAndCheckpoint` (`queue/engine/table_checkpoint.go`), while `refillPointerFromColdOpts` (`queue/engine/spill_refill.go`) clamped `batchSize` to **`1` item** whenever both priority and normal cold lanes were non-empty (`3.27M` `wait_refill` waits). Combined with `n4-d0` hosting all 3 queue primaries replicating to `n5-d0`, `ClaimWork` / `Enqueue` `P99` doubled (`93.7–96.5ms` avg, `192–203ms` spikes).
     - **WAL floor freeze on rapid evict/catchup (`shard/runtime_reclaim.go`):** When `shard 45` flipped into catchup/fence during a `514–722ms` checkpoint, `ReclaimWAL` exited via `abortStale` after `advanceCheckpointLSN` before updating `wal_coord_safe_lsn` (`113k` LSNs behind `checkpoint_lsn`), pinning sealed WAL segments on `n5-d0` into **`32.6–49.9 GiB` sawteeth** at `~850 MiB/s` until an uninterrupted reclaim cleared them.
   - **Follow-up fixes:** Increase non-KV `defaultAckTimeout` and require multiple consecutive/windowed timeouts before `ProposeTimeoutShrink` / `CmdAbortExpand`; move `WriteCheckpoint` sync off `coldGateMu` and lift the `batchSize=1` dual-lane refill clamp; keep `UpdateCheckpointGuarded` up to date on valid persisted pre-fence prefixes; isolate KV from Queue/Run pools; and leave adequate `GOMEMLIMIT` / Go GC heap headroom.

3. **Shared WAL Pinning & `StuckFenceEscalateBytes` (`[2 GiB, 16 GiB]`) Loops Under High Write Rates**
   - Because shards on a node share one WAL, one slow/fenced shard pins sealed segments for the whole node (observed up to `~14.8 GiB/min` WAL growth on stalled older builds).
   - Conversely, `stuckFenceByteCap()` (`clamp(diskFree/10, 2 GiB, 16 GiB)` in `cluster/node.go`) measures node-wide sealed WAL growth: under `9–15 GiB/min` write load, any catchup/replay lasting >1–2m can trip `escalated stuck fenced follower ... trigger=bytes`, aborting `20–23 GiB` transfers in a loop (observed 4–5× per shard before `sha=3e7e99ee7af8`).  A fenced follower in catchup now checkpoints its committed records, so a slow replay moves its WAL floor and no longer trips the byte trigger.  `fenceTriggerCurrentLocked` decides a `trigger="bytes"` release on the shard's WAL use at its current floor: replay progress or a floor that moves a little does not stop the release while the shard still pins more than the cap. Tune `StuckFenceEscalateBytes` carefully on ultra-high-WAL-rate pools (**[RB-5](#rb-5-shared-wal-disk-filling--stuck-fenced-shard)**).

4. **`Queue` Slab Arena OOM Cliff on Sudden Burst Transitions**
   - Dropping `sleeper-pct` from `20% → 2%` at `384` `execsoak` producers removed sleep backpressure and immediately triggered `[AppendItem] engine: slab arena out of memory` (`ErrOutOfMemory`), rather than degrading smoothly via overload errors. Size queue slab headroom for peak un-throttled enqueue bursts or enforce caller admission limits.

5. **Dynamic Node Inventory & Dashboard Observability Blind Spots**
   - Spot/ASG replacements change host IPs and `--node-id`s (`n2-d0 → n5-d0`); automation, load balancers, and chaos/probe tooling must refresh target inventories dynamically rather than holding static seed/IP lists.
   - Ensure dedicated E2E/Exec monitoring explicitly graphs `cold_disk_gib`, `cold_blocks`, `run_index_entries{state="live"}`, and cold-garbage lag (for example, `pkg/experimental/statestore/soak_12h.html` currently hides the `Storage and compaction` section on `exec-e2e`).

#### Built-In Backpressure & Admission Reference (Operators)

Operators should distinguish **healthy typed retryable shedding** (`inngest_statestore_rejections_total`, `inngest_statestore_run_index_soft_rejects_total`) from **fatal storage halts** (`wal_halted`, `cold_halted`) and **unbounded paths**:

| Boundary | Trigger Condition | Error / Wire Surface | Operator Impact & Behavior |
|---|---|---|---|
| **`RunIndexBudget` soft cap** | `RunIndex` memory `>= 85%` of budget | `ErrIndexBudgetSoftLimit` (`WireErrIndexBudgetSoftLimit`) | Rejects new `CreateRecord`; deletes, cold flushes, WAL replay, and follower apply continue via overdraft (**[RB-7](#rb-7-runindexbudget-soft-pressure-or-replay-overdraft)**). |
| **Shard admission overload** | Overlay full (`KV`/`Queue`/`Idem`), queue arena full (`stqueue.ErrArenaFull`), staged-records/backpressure caps, WAL pending bytes (`OverloadWALPending`), or low disk reserve (`OverloadDiskFull`) | `*shard.OverloadError` (`WireErrOverloaded`, `ReplAckMsg.OverloadReason`) | Retryable transient overload across client RPCs and replication acks (`reason=overlay_full\|arena_memory\|staged_records\|backpressure\|wal_pending\|disk_full`). |
| **KV bulk read cap** | `> 64` concurrent bulk reads/shard | `reason="limit_exceeded"` | Protects KV shard latency from uncached fan-out reads (**[RB-9](#rb-9-kv-overlay-pressure-pebble-stalls--read-shedding)**). |
| **Catchup write pacing (`A3`)** | Slow follower replay behind primary | Pacing wait `<= 250 ms`/write (max `60s` or 8 stall timeouts) | Smooths primary write `P99.9` temporarily (`100–350 ms`); falls back to unpaced full snapshot on budget expiry (**[RB-6](#rb-6-catchup-pacing-active-a3--tail-overflows)**). |
| **`RF=1` shrink circuit breaker** | Dropping live slow follower would put `> 10%` of shard kind at `RF=1` (or any drop if `< 10` shards) | `controller: action blocked by circuit breaker` | Intentionally stalls shard writes until follower acks or is stopped/dead (**[RB-4](#rb-4-slow-follower-brownout--degraded-node-triage)**). |
| **Fatal storage halt** | NVMe EIO / ENOSPC on WAL or Cold | `wal_halted == 1` / `cold_halted == 1`.  A partial WAL halt can keep `/ready` at 200. | Latches fail-closed; **do not** clear in place — drain and replace host (**[RB-8](#rb-8-fatal-storage-halt-wal_halted--cold_halted)**). |
| **Cold reclaim lag** | Eligible nonlive bytes grow while data volume free space falls | Sustained growth can trigger `disk_full` | [Adaptive reclaim](#cold-reclaim-alerts) starts before disk admission closes.  Check age flushes and reduce incoming work if reclaim falls behind. |
| **Queue bursts** | Sudden fast-workflow `AppendItem` bursts | `engine: slab arena out of memory` | Reserve queue slab headroom and limit caller concurrency. |

#### Recent Soak Fixes Landed (Verify Present in Release Candidates)

- **Strict sole-`InSync` rollout guard:** Refuse restarts on any node holding the sole `InSync` replica of any shard (`len(in_sync) == 1`); recover `RF=0` stranding only via `MsgAdminForceElect` (`ForceElectAllowDataLoss`, **[RB-12](#rb-12-total-quorum-loss--disaster-recovery)**).
- **Pre-`SIGTERM` shutdown checkpoint pass & `admin prepare-restart`:** Flushes shard checkpoints before shutdown so restarted followers rejoin via small delta WAL copies rather than multi-GB full snapshots (see [Section 6.4](#64-graceful-rolling-restarts--zero-downtime-upgrades)).
- **Per-shard-kind catchup semaphores & `256 MiB/s` follower download default:** Splits `run` catchups from `idem`/`kv`/`queue` (`runCatchupSem` / `nonRunCatchupSem`) so tiny shards never starve behind multi-GB `run` snapshots (see [Section 6.4](#64-graceful-rolling-restarts--zero-downtime-upgrades)).
- **`checkExpandLocked` `committed_lsn` fix & `MaxPersistedLSN` optimization:** Unblocks follower `Expanding → InSync` promotion under continuous writes (**[RB-10](#rb-10-shard-stuck-in-expanding-state)**) and eliminates queue `cloneCheckpointData` CPU burn.
- **`assessFencedShard` / `fenceTriggerCurrentLocked` safety checks & typed `OverloadReason` propagation:** Re-validates catchup install/fence state before canceling transfers on `trigger=bytes` (`cluster/node.go`), and propagates `shard.OverloadReason` across `WireErrOverloaded` and `ReplAckMsg`.

---

## 7. Incident Response Playbooks (RB-1 through RB-13)

### RB-1: Dead Raft Voter / Active Raft Leader Loss

**Symptoms:** `inngest_statestore_raftcoord_leader_dead_nodes > 0`, brief leader election (`1–2s`), or `StateStoreRaftVotersBelowTarget` / `StateStoreRaftVoterReplaceErrors`.

**What Happens Automatically (Verified 12/12 in 5h + 2h Soaks):**
- Surviving 2 voters elect a new Raft leader within `~1–2s` (client ops continue uninterrupted).
- After `VoterDeadAfter = 10s` + `VoterReplaceAfter = 5m`, the leader automatically runs `ReplaceVoter` (adds/verifies caught-up non-voter in the missing AZ → removes dead voter → promotes replacement) in **`~315–344s` total** (`auto_replacements_ok++`, `auto_replacements_err == 0`).

**Operator Actions:**
1. Inspect `/debug/raft` on the Raft leader (`auto_voter_replace.tracked_dead_voters`, `last_voter_replace_err`, `members`).
2. **If `non_voters == 0` (3-node cluster with no spare):** Provision a replacement node immediately (`--join=<surviving-seeds>` in the dead voter's AZ). Once it joins as a caught-up non-voter and `VoterReplaceAfter` elapses, auto-replacement promotes it automatically.
3. **If `auto_replacements_err > 0`:** Check `last_voter_replace_err` (common cause: replacement node unreachable on `--raft-addr` port or TLS/auth mismatch). Fix connectivity; retry runs every `5s`.
4. **If 2 of 3 voters are permanently lost (total Raft quorum loss):** Raft cannot elect a leader without manual Raft recovery (`peers.json` recovery on the sole survivor with the highest `table_version`, then join two fresh nodes).

---

### RB-2: Empty-Disk Node Replacement on Reused IP

**Symptoms:** A host or StatefulSet pod lost its NVMe volume and restarted on the **same IP/node-id** with an empty `--data-dir`. `under_replicated > 0` briefly while shards catch up.

**What Happens Automatically (Verified 6/6 in 1-AZ Soak):**
- Node mints a new disk generation (`@g<old> → @g<new>`).
- Inbound Raft vote gate and PacificA empty-replica safety **refuse** to grant stale votes, open primaries from LSN 0, or accept `TransferPrimary` until full catchup reaches `InSync` (`0` empty-target transfers accepted).
- All shards execute full snapshot catchup (`~20–55s` in soaks) and return to `InSync`.

**Operator Actions:**
1. Verify via `/debug/shards` that shards are in `catchup` or `follower` mode (not stuck in `init`).
2. Confirm `/debug/reports` shows the new `boot_id` / generation is reporting (`alive: true`).
3. Wait for `under_replicated == 0` and `/ready == 200` before performing any further maintenance.
4. **Never** run `ForceElectAllowDataLoss` pointing at an empty-disk node.

---

### RB-3: Pruned Non-Voter Restart / Long Network Partition Recovery

**Symptoms:** A non-voter node was stopped or partitioned longer than `ReplaceAfter = 5m` (pruned from Raft at `~325s`), then restarted on its **intact** NVMe disk.

**What Happens Automatically (Verified 3/3 in 1-AZ Soak):**
- Option 1 latch-free Raft rejoin detects leader silence (`rejoinAfter = 4s`), probes `--join` seeds, re-enters Raft as a non-voter with **`same_gen=1`**, catches up deltas/snapshots, and converges to `/ready == 200, under_replicated == 0`.
- **Exception:** If the node was explicitly **removed** (`CmdRemoveNode`), it exits with **exit code `3`** and must not be restarted on the old identity — wipe `--data-dir` and join with a fresh `--node-id` if adding capacity back.

**Operator Actions:**
1. Check `inngest statestore debug ready` and `/debug/raft` to confirm the node reappeared in `members` and `last_contact_ms < 500`.
2. If discovery is failing, run `inngest statestore debug reports --discover` to see which seeds are unreachable or rejecting auth/TLS.

---

### RB-4: Slow Follower, Brownout & `Degraded` Node Triage

**Symptoms:** `inngest_statestore_slow_follower_events_total` rising, `isr_changes_total` shrinks, or `inngest_statestore_node_degraded == 1`.

**How Protection Works:**
- Primaries track windowed peer ack latency (normalized against `64 MiB/s` floor wire rate). Sustained latency above **`50 ms` for `5s`** (Run/Idem) or **`500 ms` for `10s`** (KV) shrinks the slow follower out of ISR so client writes stay fast.
- **Anti-flap quarantine:** Correlated multi-shard shrink bursts on the same node coalesce into distinct episodes; `3` slow-shrink episodes within `10m` mark the node **`Degraded`** in the routing table, subject to spare pool capacity (`remainingHealthy >= max(poolActive/2+1, RF)`). On a 4+ node cluster (or pool with spare capacity), the controller quarantines the node and evacuates its shards with zero RF dip. On a 3-node `RF=3` cluster (or 3-node `RF=3` pool with no spare capacity), automatic quarantine is skipped so shards stay placed and rejoin `InSync` automatically via per-shard cooldown + latency hysteresis (50% ceiling: `25 ms` Run/Idem, `250 ms` KV) with **0 process restarts**.
- **RF=1 circuit breaker:** A primary can drop a follower that is alive but does not ack within the ack timeout.  The breaker blocks a drop from two copies to one if more than 10% of the shards of that kind would then have one copy.  A kind with fewer than 10 shards can never make this drop while the follower is alive.  Writes to the shard stall until the follower acks or is dead.  With `--rf=3`, this limit does not apply to the first stuck follower because two copies remain.

**Operator Actions:**
1. Check `/debug/status` (`node_degraded`, `wal.halted`, `disk_free_bytes`) and `/debug/reports` (`degraded: true`, per-shard `ack_p99_us`) to confirm **why** the node is degraded (network `tc`/packet loss, noisy-neighbor EBS/NVMe stall, CPU starvation, or halted storage).
2. Fix the underlying host/network issue (verify `wal_halted == 0` and `cold_halted == 0`; if either is `1`, jump to **[RB-8](#rb-8-fatal-storage-halt-wal_halted--cold_halted)**).
3. If the node is healthy and `degraded` remains latched (either on a 4+ node cluster where replicas were evacuated or on an already-degraded 3-node cluster), run `inngest statestore admin clear-degraded --node <id>` (idempotent; preserves `Drain` and `DrainBootID`) or replace the host. Verify `node_degraded == 0` and `under_replicated == 0`.
4. For `StateStoreStuckFollowerBlocksWrites`, find `follower` and `shard_id` in the leader log line `controller: action blocked by circuit breaker`.  First check that the primary is healthy.  Then restart or stop the stuck follower.  After the follower is dead, the primary can drop it and writes continue with one copy until a replica catches up.

---

### RB-5: Shared WAL Disk Filling / Stuck Fenced Shard

**Symptoms:** `inngest_statestore_wal_bytes > 2 GiB`, `wal_segments{state="sealed"}` climbing, `inngest_statestore_stuck_fenced_escalations_total` incrementing, or `StateStoreDiskWarning/Critical`.

**How Protection Works (Design A1 + Bug E):**
- All shards on a node share one WAL; a single stuck/fenced follower can pin the oldest WAL checkpoint LSN.
- A fenced shard checkpoints the records it applied up to its commit point and moves its WAL floor.  It pins the WAL only when it contains records above its commit point: a former primary with uncommitted applied records, or a follower whose primary went silent before a commit.
- **Time trigger (`10m`):** If an unprotected fenced follower has heard from its primary within `LeaseTTL`, A1 escalates it to `needs-catchup` (releasing its WAL pin).
- **Byte trigger** (`clamp(10% WAL disk free, 2 GiB, 16 GiB)`) applies even when the primary is unreachable.  A fenced `InSync` follower reports itself stuck one minute (by default) after the first reclaim pass that finds it over the cap.  Replay progress does not restart that minute.  It must leave the protected set before the node can release its WAL records.
- Before canceling catchup and again before releasing the WAL, the node checks the current shard assignment, fence, WAL registration and snapshot install state.  A stale byte trigger cannot cancel a copy that has already entered installation.
- **Startup reclaim (Bug E):** Reclaims eligible sealed segments on boot so `<30s` crash-restart loops never accumulate WAL segments.

**Operator Actions:**
1. Check `/debug/status` for `wal_reclaim_errors` and `wal.reclaim_blocked_by`.  The last reclaim pass reports the first retained segment that blocked deletion.  For `reason="floor"`, use its `shard_id`.  The segment stays until the safe LSN exceeds its maximum LSN for that shard.  A replay or concurrent reset can also hold a segment for one pass.
2. Find that shard in `/debug/shards`.  Compare `checkpoint_lsn`, `min_active_pin_lsn`, `wal_coord_safe_lsn`, `wal_registered`, `fenced` and `needs_catchup` across reclaim passes.  An active snapshot holds records after its cut.  For an Idem shard, correlate `active_catchup_sessions`, `last_catchup_err` and `idem_last_persist_err` with `catchup_failures_total{shard_kind="idem"}` on both peers.  A blocked checkpoint or fence can retain the same segment after the snapshot ends.
3. If a shard is stuck because its primary is dead and unreachable across a partition, restore connectivity or confirm the shard is failing over on the Raft leader (`/debug/table`).
4. If disk is `< 15%` free and a single non-primary shard is pinning the WAL, draining the node (`DrainNode`) or restarting it (if `RF=3` has 2 healthy peers elsewhere) lets catchup truncate and reclaim immediately.

---

### RB-6: Catchup Pacing Active (`A3`) & Tail Overflows

**Symptoms:** `inngest_statestore_catchup_pacing_active_shards > 0`, `catchup_pacing_waits_total` rising, elevated write `P99.9` (`100–350 ms`), or `tail_subscriber_overflows_total > 0`.

**How Protection Works (Design A3):**
- A3 delays replies after commit to slow primary writes during catchup. Each reservation extends the schedule by at most 100 ms. The schedule stops at 250 ms ahead of the current time. At that limit, multiple writes can share a slot and the write rate can exceed the replay target.
- After two consecutive passes that shrink the gap, A3 can halve the session floor. Both live delivery and replay must support the faster rate. The slower of the two sets the lower bound. The live subscriber must stay below half its record and byte limits. A shorter effective interval reduces the remaining reservation time proportionally. Existing timers keep their wake times.
- To measure saturation, divide `rate(inngest_statestore_catchup_pacing_saturated_total[1m])` by `rate(inngest_statestore_catchup_pacing_reservations_total[1m])` for the same node and shard kind during active pacing. Compare sustained saturation with replication lag, catchup failures and tail overflows. The three timing gauges export with the Prometheus suffix `_microseconds`. Each is an independent maximum and can come from a different shard.
- A session can pace writes for at most 60 seconds or eight stall timeouts, whichever is shorter.  If the budget expires during full snapshot preparation or file transfer, the primary stops pacing writes and keeps the session open.  The stall watchdog still ends an idle transfer.
- If the budget expires during a delta transfer or live replay, the primary ends the session and forces one unpaced full snapshot for that follower.  During unpaced fallback replay the gap must reach a new minimum within four stall timeouts, or the primary ends the session and releases the WAL pin.  Repeated polls at the same LSN and live batch acknowledgments do not count as replay progress.
- KV expiration pauses on paced shards.  Each batch stages at most 32 deletes.  KV replies wait for pacing after releasing the overlay records and the engine.  The timer leaves 10 ms for the reply when the context carries a deadline.

**Operator Actions:**
1. Short bursts (`< 60–90s`) during node replacement or disk wipe are **expected and healthy** — no action needed if `catchup_pacing_active_shards` returns to `0`.
2. If pacing persists `> 3m` or `catchup_failures_total{reason=~"pacing_budget|tail_overflow|stall_timeout"}` rises:
   - For repeated `start_rpc` failures, compare the follower timeout with the primary's `catchup start rejected` log for that shard.  The default start deadline is 120 seconds.  Individual chunk requests use 30 seconds.  A canceled start on the primary can also follow a follower restart or a change of term.
   - Check the **target follower**'s NVMe latency (`wal_fsync_duration`), host CPU, and network bandwidth (a throttled follower cannot absorb replay).
   - Check `/debug/topk` on the primary for a single runaway tenant saturating one shard.
   - If the follower host is degraded, drain/replace it (`DrainNode`) so the shard catches up on a healthy host.

---

### RB-7: `RunIndexBudget` Soft Pressure or Replay Overdraft

**Symptoms:** `inngest_statestore_run_index_soft_pressure == 1`, `run_index_soft_rejects_total > 0` (`ErrIndexBudgetSoftLimit`), or `run_index_overdraft_bytes > 0` / `run_index_replay_overdrafts_total > 0`.

**Behavior:**
- At **85%** of `RunIndexBudget`, new client `CreateRecord` calls are rejected to protect host RAM from OOM, while step saves, deletes, cold flushes, WAL replay, and follower replication are allowed (via temporary overdraft so recovery never deadlocks).

**Operator Actions:**
1. Check `inngest_statestore_run_index_entries{state="live"}` vs `{state="tombstone"}` and `/debug/topk?kind=run` to see whether this is organic growth (more concurrent active runs) or a runaway tenant creating millions of runs without deleting them.
2. **Immediate relief (capacity):** Scale out the cluster (add nodes with `--join=...`) so the controller migrates Run shards off the pressured nodes, reducing replicas per host.
3. **If host has spare RAM:** Verify container cgroup memory limit and `--run-index-budget-bytes` (default `40%` of RAM). Remember the startup guard refuses to boot if initial `RunIndex` allocations would already hit `>= 85%`.
4. **If `run_index_overdraft_bytes > 0` after crash recovery:** Monitor host RSS (`free -m`); once deletes/expirations bring used bytes back below budget, `overdraft_bytes` returns to `0` automatically.

---

### RB-8: Fatal Storage Halt (`wal_halted` / `cold_halted`)

**Symptoms:** `inngest_statestore_wal_halted == 1` or `inngest_statestore_cold_halted == 1`, `node_degraded == 1`, `wal_errors_total > 0` or `cold_flushes_total{result="err"} > 0`.

**Check which shards are affected.**  On nodes with multiple WAL stripes, `/debug/status` lists each stripe in `wal_stripes` and `/debug/shards` reports `wal_stripe` and `wal_halted` per shard.  Stripe numbers start at zero.  A partial halt leaves the other stripes in service.  Readiness fails if every assigned shard uses a halted stripe or a remaining shard fails its readiness checks.  A halt on every stripe fails both `/health` and `/ready`.  Disk headroom applies to the whole node.

**Why This Latches:** Both the WAL (`fsyncgate`) and Cold store intentionally halt on fatal I/O errors (e.g., failing NVMe, read-only filesystem remount, ENOSPC) rather than risking silent corruption or un-fsynced acks. **Do not try to un-halt in place.**

**Operator Actions:**
1. Check `dmesg -T` / `nvme smart-log` and `df -h` on the host to distinguish **ENOSPC** vs **hardware NVMe failure**.
2. Confirm on surviving nodes (`/debug/table`) that the controller has failed over primaries off the halted node (`shards_without_primary == 0`).
3. **Drain and terminate the host** (`DrainNode(ctx, nodeID, true)` → stop process → terminate instance). Do **not** reuse a suspect NVMe volume.
4. Launch a fresh replacement instance (`--join=<seeds>`). If the halted node was a Raft voter, auto-voter replacement rotates it out after `5m` (`~316s`) once a healthy non-voter is present (see **[RB-1](#rb-1-dead-raft-voter--active-raft-leader-loss)**).

---

### RB-9: KV Overlay Pressure, Pebble Stalls & Read Shedding

**Symptoms:** `kv_overlay_bytes > 50%` of budget, `kv_overlay_pressure_wakes_total` rising, `kv_pebble_write_stalls_active > 0`, `rejections_total{shard_kind="kv",reason="overlay_full"}` or `reason="limit_exceeded"`.

**Operator Actions:**
1. **If `reason="limit_exceeded"` (hot-shard read cap = `64` concurrent bulk reads/shard):**
   - Run `inngest statestore debug topk --kind=kv` to identify the hot shard and tenant.
   - Isolate or rate-limit the hot key/tenant at the caller, or verify whether clients are issuing uncached fan-out reads of multi-MiB values.
2. **If `reason="overlay_full"` or `kv_pebble_write_stalls_active > 0`:**
   - Check host NVMe `w_await` (`iostat -xz 1`), `kv_persist_latency_us` (healthy `500–800 us`), and `--kv-cache-bytes` (ensure `>= 4 GiB` on large KV nodes, not default `1 GiB`).
   - Confirm KV shards are **not** colocated with heavy Run/Idem workloads (`--shard-kinds=kv`).
   - Add KV pool nodes to spread shards across more NVMe drives (`18–24` KV shards across `3–6` nodes).

---

### RB-10: Shard Stuck in `Expanding` State

**Symptoms:** `inngest_statestore_shards_under_replicated > 0` sustained `> 3m` during a rebalance, scale-down, or catchup, while the target follower looks completely healthy.

**Context (Caught Live in 2h 1-AZ Soak):** Earlier builds required `p.ackedLSN >= headLSN` in `Replicator.checkExpandLocked`, which could stall a busy shard (`~9,000+ writes/s`) in `Expanding` for minutes while `acked_lsn == committed_lsn`. Current builds finish `Expanding → InSync` once `p.ackedLSN >= committed` (and `BootID` is unchanged), completing in a few to tens of milliseconds (one Raft `CmdExpandInSync` round trip).

**Operator Actions:**
1. Inspect the shard primary: `inngest statestore debug shard <shard_id>` (or `curl .../debug/shard?id=<shard_id>`).
2. Check the `expanding` peer entry:
   - **If `acked_lsn < committed_lsn`:** Peer is lagging or unreachable — check peer `ack_p99_us`, transport errors, and follower WAL `fsync` latency (see **[RB-4](#rb-4-slow-follower-brownout--degraded-node-triage)** / **[RB-6](#rb-6-catchup-pacing-active-a3--tail-overflows)**).
   - **If `acked_lsn == committed_lsn` and still stuck in `Expanding`:** Check Raft leader health (`/debug/raft`) and `replica_proposals_total` / `raftcoord_table_proposals_total{kind="expand_in_sync"}` for rejected/failed proposals (and confirm binary version includes the `checkExpandLocked` fix).
   - **If stuck due to a dead/restarted peer (`BootID` changed):** The primary aborts the expand automatically (`CmdAbortExpand`) and retries catchup; check `controller.last_action_err` on the Raft leader if it does not clear within `30s`.

---

### RB-11: Post-Failover Primary Imbalance

**Symptoms:** `under_replicated == 0`, all nodes `/ready == 200`, yet one node has `2×` CPU/latency while another sits nearly idle.

**Operator Actions:**
1. Check `primaries_by_kind` on every node via `inngest statestore status --cluster`.
2. Automatic primary rebalancing runs after `PrimaryRebalanceSettle = 10s` (`PrimaryRebalanceInterval = 3s`), **provided** candidate followers have ack latency below the healthy transfer ceiling (`25 ms` Run/Idem, `250 ms` KV).
3. If primaries are not moving back automatically, inspect `/debug/reports` on the Raft leader for per-shard `ack_p99_us` and check `controller.last_action_err` in `/debug/status`.
4. To move a primary immediately when safe, invoke `cluster.Client.TransferPrimary(ctx, shardID, toNodeID)` against an `InSync` peer.

---

### Replica skew with healthy primaries

On the leader, inspect `controller.replica_balance` in `/debug/status`.  Each kind counts the first RF primary and follower assignments in the routing table.  The temporary RF+1 target takes the donor’s place in the count when the donor leaves.  A stalled copy cannot clear the alert.  Every live node that accepts the kind and reports the registered boot counts, even with zero replicas.  Removed, draining and degraded nodes are excluded.

| Active reason | What to check |
|---|---|
| `node_dead`, `node_draining`, `node_degraded`, `boot_mismatch` | Compare `/debug/reports` with the routing table.  A dead node stops blocking its kind once `ReplaceAfter` elapses and its last replica of that kind leaves. |
| `replacement`, `under_replicated`, `primary_unhealthy`, `insufficient_nodes` | Check replica membership, term barriers, primary health and the number of eligible nodes relative to RF. |
| `settling`, `interval`, `move_in_flight`, `cooldown` | Check catchup progress and recent aborts.  A move completes when the donor leaves and all RF replicas are in sync. |
| `disabled`, `no_candidate`, `sync_budget`, `proposal_failed` | Check controller settings, eligible targets, `sync_budget_exceeded_total` and `last_action_err`. |

The timestamp tracks voluntary moves that start and finish under the same leader.  The routing table does not identify the origin of a move recovered after failover.  Administrative moves, emergency replacements and aborts do not count.

---

### RB-12: Total Quorum Loss / Disaster Recovery

**Symptoms:** `inngest_statestore_raftcoord_leader_shards_without_primary > 0` sustained `> 15s`, or an entire shard's `InSync` set is permanently lost (e.g., simultaneous multi-AZ hardware loss).

**Decision Tree (Preserve Durability First):**

1. **Case A — Primary is alive, 1 follower is dead, and normal shrink is blocked:**
   - Use `cluster.Client.ForceRemoveMember(ctx, shardID, deadNodeID)` (`MsgAdminForceRemoveMember`). Only removes a **non-primary** member via `CmdShrinkInSync{Force: true}`. Zero data loss.
2. **Case B — Primary is permanently dead, at least one `InSync` (or `PreBarrierInSync`) follower is alive:**
   - Controller fails over automatically within `~2–4s`. If blocked by a safety breaker (`controller_failover_blocked_total`, e.g., RF=1 circuit breaker or correlated AZ brownout), verify the surviving `InSync` candidate in `/debug/table` and run:
     - `cluster.Client.ForceElect(ctx, shardID, candidateNodeID)` (**`AllowDataLoss = false`**).
   - Safe: only elects a member of `InSync` or `PreBarrierInSync`, sets `WaitLeaseBeforeOpen = true` so the old primary's lease expires before writes resume. Zero committed data loss.
3. **Case C — ALL `InSync` members of a shard are permanently destroyed (only stale out-of-ISR replica remains):**
   - **STOP and confirm** no `InSync` disk can be recovered first — this operation **permanently accepts data loss** for records not present on the chosen replica.
   - Identify the surviving non-removed replica with the **highest `durable_lsn`** via `/debug/shards`.
   - Invoke `cluster.Client.ForceElectAllowDataLoss(ctx, shardID, bestReplicaNodeID)`.
   - Guardrails enforced by the FSM: resets `InSync = [bestReplicaNodeID]` (rejects multi-member `NewInSync`), sets `WaitLeaseBeforeOpen = true`, bumps `Term`, and catches up other replicas from the newly elected primary.
   - Document the incident, affected shard ID, and LSN gap for post-mortem audit.

---

### RB-13: Replicas That Keep Data and Wait for a Snapshot

**Symptoms:** `inngest_statestore_shards_kept_data > 0`, or the log line `shard needs a snapshot and keeps its local data until a primary sends one`.

**What it means:** The replica cannot use its files (for example, WAL records are missing, or the replica stayed fenced too long). It reports no usable WAL progress to the cluster and never becomes primary, but it deletes nothing. A node restart does not change this. The old files are deleted only after a primary starts sending a full snapshot (`wipe.started` is written first).

**What is on disk** in the shard's keep directory:

| File | Content |
| --- | --- |
| `kept.json` | Reason, last term, committed and durable LSN, checkpoint LSN of the shard and of each partition, and the first and last LSN of the gap |
| `wal-*` | The records of this shard, copied from the shared WAL |
| Checkpoint, block, and segment files | Unchanged |

Run shards store `kept.json` and `wal-*` in `run-<id>.keep`, and Idem shards on Pebble store them in `shard-<id>/idem.keep`. `/debug/shards` exposes the contents of `kept.json` as `kept_data`.

**Actions:**
1. If the shard has a primary, wait. The replica installs a snapshot and the gauge returns to `0`.
2. If the shard has no primary, **do not** delete any data directory and **do not** replace a disk. Copy the data directories first.
3. Compare the replicas with `curl -sf -H "$AUTH" "$HOST/debug/shards" | jq '.shards[] | select(.kept_data) | {shard_id, kept_data}'` on each node. The replica with the highest `committed_lsn` and smallest gap holds the most complete data.
4. Choose between recovery vs. accepting data loss:
   - **No lossless automated recovery:** There is currently no automated command that recovers or promotes a shard directly from kept data without data loss.
   - **Explicitly accepting data loss without wiping the node:** A forced election (`ForceElectAllowDataLoss`) refuses an empty replica while any non-removed peer replica of the shard reports `kept_data` (the error names that replica). To accept data loss cleanly without wiping the node, remove dead/unneeded peer replicas first (`ForceRemoveMember`), then invoke `ForceElectAllowDataLoss` on the sole remaining replica (including a sole remaining `kept_data` replica) — this resets that replica at LSN 0 and resumes the shard cleanly.

**Limits & Manual Cleanup Warning:**
- The legacy queue is not covered; its replicas still delete their files when they need a snapshot.
- If the disk is full, copying the WAL records can fail. At node startup the mount fails and nothing is deleted. On a running node the error is logged and the shared WAL still releases the records so other shards are not stalled, meaning the kept files may have a gap.
- If a shard with kept data moves to another node, its files remain on the old node. **NEVER delete a shared `pebblepool` directory by hand** — Queue v2 and KV groups share Pebble pool DBs with other healthy shards on the same node, so deleting the shared Pebble directory destroys unrelated live shards! Once the moved shard is confirmed healthy elsewhere, you may remove only the per-shard keep metadata files (`kept.json`, `wal-*`, `install.inprogress`) in that shard's own metadata directory (or `run-<id>.keep` / `shard-<id>/idem.keep` / per-shard cold directory).

---

## 8. Diagnostic Quick-Reference Cheat Sheet

### CLI Commands

```bash
export STATE_STORE_SEEDS="10.0.1.10:9000,10.0.2.10:9000,10.0.3.10:9000"
export STATE_STORE_AUTH_TOKEN_FILE="/etc/statestore/auth.token"

# Cluster overview (nodes, roles, primaries, WAL, disk, Raft leader)
inngest statestore status --cluster

# Readiness check (exits 1 if not ready; lists missing_seeds or unmounted shards)
inngest statestore debug ready --node-addr=10.0.1.10:9000

# Raft quorum, term, members, and auto-voter replacement status
inngest statestore debug raft --node-addr=10.0.1.10:9000

# Leader heartbeat table + non-mutating seed reachability probe
inngest statestore debug reports --discover

# All shards across the cluster (or single shard auto-routed to primary)
inngest statestore debug shards --cluster
inngest statestore debug shard 12

# Full versioned routing table JSON
inngest statestore debug table --json

# Hot-key & noisy-tenant attribution (1-in-16 sampled; errors 1-in-1)
inngest statestore debug topk --top=20 --kind=run
inngest statestore debug tenant <tenant-id> --kind=kv
```

### HTTP `/debug/*` & `/metrics` One-Liners

```bash
# Plain-HTTP /debug/* requires loopback + --debug-auth-token-file when cluster auth is enabled
# (for remote inspection, use 'inngest statestore debug' over TLS RPC or configure HTTPServerTLS).
AUTH="Authorization: Bearer $(cat /etc/statestore/debug.token)"
HOST="http://127.0.0.1:8080"

# Liveness & Readiness (no auth required)
curl -sf "$HOST/health" | jq .
curl -s  "$HOST/ready"  | jq '{status, reason, missing_seeds, assigned_shards, mounted_shards, open_primaries}'

# Node status + Raft + Controller summary
curl -sf -H "$AUTH" "$HOST/debug/status" | jq '{node_id, table_version, min_lease_remaining_ms, wal, run_index_soft_pressure, run_index_overdraft_bytes, raft, controller}'

# Find under-replicated, fenced, expanding, or lagging shards on this node
curl -sf -H "$AUTH" "$HOST/debug/shards" | jq '.shards[] | select(.fenced == true or (.expanding | length) > 0 or (.in_sync | length) < (.replicas | length) or .unhealthy_err != "") | {shard_id, kind, role, mode, open, fenced, term, replicas, in_sync, expanding, committed_lsn, durable_lsn, applied_lsn, checkpoint_lsn, min_active_pin_lsn, wal_coord_safe_lsn, apply_lag_lsn, needs_catchup, unhealthy_err, queue_cold_gate, peers}'

# Check Raft auto-voter replacement & dead voter timers (run on Raft leader)
curl -sf -H "$AUTH" "$HOST/debug/raft" | jq '{is_leader, state, term, voters, non_voters, auto_voter_replace, members}'

# Check per-node liveness, Degraded/Drain flags, and worst ack_p99_us (run on Raft leader)
curl -sf -H "$AUTH" "$HOST/debug/reports" | jq '{leader_id, table_version, nodes: [.nodes[] | {node_id, az, alive, degraded, drain, age_ms, disk_free_gb: ((.disk_free_bytes // 0)/1073741824 | floor), shard_count}]}'

# Quick Prometheus health grep
curl -sf "$HOST/metrics" | grep -E 'statestore_(wal_halted|cold_halted|node_degraded|shards_under_replicated|shards_single_copy|shards_kept_data|primaries_not_open|run_index_soft_pressure|run_index_overdraft_bytes|stuck_fenced_escalations|catchup_pacing_active|tail_subscriber_overflows|lease_min_remaining_ms|raftcoord_raft_voters|raftcoord_leader_shards_without_primary)'
```

#### Key Diagnostic Fields (`/debug/status` & `/debug/shards`)

- `wal.reclaim_blocked_by` (`/debug/status`): reports the first sealed WAL segment retained by the last reclaim pass (`reason`, `segment_id`, `shard_id`, `max_lsn`, `safe_lsn`) so operators can pinpoint which shard or transient replay/reset holds WAL space.
- `wal_coord_safe_lsn` (`/debug/shards`): effective safe LSN tracked by the node's WAL reclaim coordinator for that shard; compare against `checkpoint_lsn`, `min_active_pin_lsn`, and `wal.reclaim_blocked_by.max_lsn` during WAL-pin triage.
- `queue_cold_gate` (`/debug/shards`, queue shards): per-shard `coldGateMu` phase counts/durations (`phases.<stage>.{count,total_us,recent_max_us}`) and deferred cold-index delete backlog (`pending_index_delete_keys`, `pending_index_delete_bytes`, `oldest_pending_epoch`, `committed_spill_epoch`, `index_keys_retired`, `index_keys_deleted`, `index_delete_budget_exhausted`, `since_tombstone_gc_ms`).
