# Statestore Phase 0 experiments

[Plan 015](../../../../../docs/plans/015-statestore-v2-architecture.md) · [Local run index](../2026-12-19/README_fba90a285_phase0.md)

The first Linux and macOS experiments use `fba90a285`.  The December 20 comparison uses the striped WAL commit `9e6ffbd3e` as its control.  Dated directories contain local artifacts and are ignored by Git.

## Local follow-up on 2026-12-20

- [Idem reclaim](../2026-12-20/072817_8ccd77118_idem-reclaim/README.md) and [harness](idem/reclaim/README.md).  All 71 memtable stalls started in explicit DB.Flush.  Both versions stalled on all three 30-second ticks.  The RF3 difference remains open.  Direct staging calls removed about 80 B of allocations per fresh claim in the benchmark.
- [KV promotion](../2026-12-20/072932_8ccd77118_phase1-kv-promotion/README.md) and [harness](kv/promotion/README.md).  Keep the threshold of 64 pending names.  Deferral to 256 saved bookkeeping without improving the serial Pebble writes.  Deferring all work until the first range took up to 9.22 ms at 32,768 pending names.
- [Phase 1 adversarial review](phase1-review.md).  In-memory embedded startup fails on 8ccd77118.  A KV-only candidate restores all seven failing tests.  Other reproductions cover input buffer reuse, delayed publication after destination death, conflicting runtime policies and lease conversion.  Resolve these before wiring migration.

## Linux RF3 verification on 2026-12-20

[Paired results](../2026-12-20/000419_9e6ffbd3e_phase05-rf3/README.md) · [Performance floors](../2026-12-20/000419_9e6ffbd3e_phase05-rf3/floors.csv) · [Reproduction and analysis](linux/README.md#matched-production-verification)

The fixed server matches `265b3ff5b`.  Both builds used the same four i8g.4xlarge nodes with K=4, RF3 and 12 shards per engine.  The six main soaks met the throughput floors in the first pair.  Only the two uniform 1 KiB Run suites cleared every latency check.  The 5M cron workload does not replace the five-minute queue regression suite.

| Measurement | 9e6ffbd3e | Fixed |
| --- | ---: | ---: |
| 1M tenants, loaded cluster Go heap after two GCs | 9,933 MiB | 7,319 MiB |
| Same cluster after drain and maintenance | 3,006 MiB | 780 MiB |
| Mixed expiry, last confirmed successor observed | 422 ms | 426 ms |
| Mixed expiry, last provisional successor observed | 212 ms | 425 ms |
| 64 simultaneous removals of 4,096 IDs with a writer, p99 | 6,686–6,833 ms | 31–33 ms |
| 5M cron drain jobs/s | 52,054 | 67,923 |
| Unrelated enqueue rejections during drain | 3 | 0 |
| Unrelated delivery p99 during drain | 97.6 ms | 123.2 ms |

The partial drain used 11-byte payloads.  Subtracting the empty process heaps and dividing by three million job replicas gives about 3,381 vs 2,470 Go heap bytes per copy at full load.  This includes process overhead and excludes native allocations.  It does not predict RSS or the size of a 100M-job cold queue.  Both builds missed the 25 ms isolation target.  See [Plan 015](../../../../../docs/plans/015-statestore-v2-architecture.md#next-engineering-work) for the next experiments.

## Local queue, KV and telemetry checks on 9e6ffbd3e

These runs use the working tree on the striped WAL commit, with ordered staging parked.  The Apple M4 Max results measure local CPU and memory.  They do not predict Linux RF3 throughput or storage latency.

| Test | Before | After |
| --- | ---: | ---: |
| [100K simultaneous deferrals](../2026-12-19/223243_9e6ffbd3e_phase053-expiry/SUMMARY.txt), maximum ReadyHub hold | 195–209 ms | 430–670 µs |
| [100K provisional reservations](../2026-12-19/234115_9e6ffbd3e_phase05-fixes/expiry-after.log), idle expiry check | 2.84 ms | 39–43 ns |
| [1M queues and 1M tenants](../2026-12-19/234115_9e6ffbd3e_phase05-fixes/queue-drain.txt), loaded Go heap | 2,644 MiB | 1,812 MiB |
| Same table after drain and GC | 890 MiB | 17 MiB |
| [Packed 1,229 or 1,331 byte payload](../2026-12-19/223247_9e6ffbd3e_phase055-queue/SUMMARY.txt), allocation per item | 4 KiB | 2 KiB |
| [KV Range](../2026-12-19/234408_9e6ffbd3e_phase057-kv-fixes/SUMMARY.txt), 32,768 pending names, 10 live keys | 4.18 ms | 3.96 µs |
| Same Range with only tombstones, first page | 5.57 ms | 18.3 µs |

The memory matrix uses 11-byte payloads and reports heap separately from mapped arena and tracker bytes.  The benchmark also records heap after a second GC.  Across [four extra 10K-queue runs](../2026-12-19/223341_9e6ffbd3e_phase05-telemetry/cardinality-10k.log), heap after the first GC varied from 17.0 to 35.5 MiB.  After the second GC it was 17.0 MiB in all four runs.  Both versions retain 548 MiB of those mappings immediately after drain.  The KV measurements use the in-memory engine.  The index embeds the tree node in the 896-byte record.  Maintaining 32,768 pending names took 402 ns per link and unlink pair with no separate node allocation.  A tombstone-heavy range may return an empty page with a continuation cursor.  Follow the cursor to finish the scan.  [Lock timing](../2026-12-19/223341_9e6ffbd3e_phase05-telemetry/holds.log) adds about 50 ns per uncontended exclusive lock and unlock in this local benchmark.  The December 20 comparison includes lock timing in the fixed build.

[Review fixes and raw results](../2026-12-19/234115_9e6ffbd3e_phase05-fixes/README.md) include expiry under continued arrivals, partial drains, a restore between Idem gate acquisition and engine pinning, and list writes during an off-lock read.  Both 4,096-ID removal probes now finish in one pass.  The [reader benchmark](kv/run.py) isolates the time to publish changed IDs to active readers and measures registration separately.  Run `GOMAXPROCS=3 python3 benchmarks/phase0/kv/run.py` from the statestore directory.  Check KV Flat, KV Mixed, large write-heavy directories and simultaneous cold reads of one list on Linux RF3.

## Sustained Linux RF3 validation

[Results and interval profiles](../2026-12-19/155328_fba90a285_phase0-validation/README.md) · [Idem comparison](idem/rf3/README.md) · [Immutable payloads](coldlog/README.md) · [Failover checks](linux/failover/README.md)

The longer K=2 and K=4 comparison supersedes the short throughput ranking below.  K=4 led Run + Idem by 9.8%.  K=2 led mixed execution by 4.7% and had lower KVSet and step-loop p99.  Keep one stripe as the compatibility default.  Testing ordered KV and Idem staging separately showed no clear client benefit.

On the existing queue, the K=2 storm admitted 5M jobs and all 3,000 probes between due time and claims.  Ten unrelated enqueues failed during active drain and an arena error stopped the main workload.  K=4 completed the drain with no rejections and 903 ms claim p99.  In that drain, cold refill accounted for 56.66% of mutex delay and WAL append for 0.09%.

The [RF3 payload prototype](../2026-12-19/155328_fba90a285_phase0-validation/README.md#live-rf3-immutable-payload-experiment) drained 5M cron jobs in 17.81 s.  Unrelated delivery p99 still reached 115.47 ms.  Under a 16K read IOPS cap, a one-item read reduced application amplification to 1.00×, with 10.8× more device requests than the larger buffer and 97 ms claim p99.  Both lease handoff tests passed.

The [startup investigation](../2026-12-19/155328_fba90a285_phase0-validation/README.md#restart-and-wal-retention) reproduced premature WAL cleanup with one and four stripes.  Wait for a routing table containing the current process's registration before mounting or discarding recovered shards.  Two guarded restarts each recovered 144 replicas locally.

## Linux validation on 2026-12-19

[Linux reproduction](linux/README.md) · [Dated run](../2026-12-19/144949_fba90a285_phase0-linux/SUMMARY.txt) · [Payload experiments](payload/README.md) · [Hybrid](hybrid/README.md) · [Overlapping SSTs](overlap/README.md) · [Scanner](acquire/scanner/README.md) · [WAL](wal/README.md)

Four Linux i8g.4xlarge storage hosts used local XFS NVMe. A c8g.8xlarge load generator shared their availability zone. The production RF3 queue and the standalone candidate storage benchmarks used separate processes. Some intervals overlapped. Use the cluster run to diagnose the existing implementation and the standalone experiments to select candidates for integration.

### Current queue on Linux RF3

Each run enqueued and acknowledged 5M jobs with 1,229-byte payloads. The load generator checked every ID, payload and acknowledgement. It used 512 producers and then one consumer per queue, sharing 16 clients. Claim timings cover nonempty `QueueClaimBatch` calls for up to 32 jobs, including network time. The cron deadline was 150 seconds after the start of ingestion. The other runs drained after ingestion or the cache eviction hold.

| Workload | Enqueue jobs/s | Drain jobs/s | First delivery from drain start | Claim p50 | Claim p99 | Unrelated delivery p99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Cron, 512 queues | 195,794 | 65,857 | 2.35 ms | 45.99 ms | 1,100.74 ms | 99.46 ms |
| Elephant, 64 queues, warm | 172,777 | 45,088 | 10.91 ms | 1.56 ms | 142.53 ms | 38.67 ms |
| Elephant, 64 queues, after eviction | 219,073 | 47,678 | 13.36 ms | 18.98 ms | 162.54 ms | 50.65 ms |

**The current queue missed the isolation target.** The cron load retried 44 enqueues. An unrelated tenant probe stopped on `arena_memory` about three seconds into the drain. A second probe started about 34 seconds into the drain. The last column covers successful samples during parts of each drain (5,916, 15,933 and 10,354 samples). It measures enqueue start through delivery to the client, a lower bound on time to start execution. All three p99s exceeded 25 ms. The failed probe is in [the original log](../2026-12-19/144949_fba90a285_phase0-linux/cron-probe.log).

Both elephant runs used a 16K read IOPS cap per storage service. The warm snapshots began about one second into the drain and recorded zero block reads. In the repeat, a 16 s hold allowed each node to sync the data filesystem and request eviction of queue payload files. Service counters recorded 177,270 block reads and 20.02 GB across all replicas. These counters include readahead and other service work. They cannot establish logical payload read amplification or prove the cap was binding. The cold p99 exceeded the 5 ms goal. The two runs had different queue IDs and timing.

Five-second CPU samples per node attributed 49.3% of cron CPU and 52.1% of cold elephant CPU to `readDiskDedicatedChunk` including its callees. CRC32C alone accounted for 21.6% and 20.7% respectively. These shares overlap. Compare the same profiles after integrating immutable streams.

### Immutable payloads and relocation

With 5M jobs, 12.49% cancellations and a 128 MiB cache, sorting each mixed spill by queue and due time cut read amplification from 3.008× to 2.272× across 64 long queues. In the skewed case, moving queues to dedicated files at 256 KiB gave 1.150× and promoted 64 queues. Thresholds of 64 and 128 KiB promoted 7,872 queues. The short queues in this test peaked around 154 KiB. Validate the threshold with other backlog distributions.

The relocation test copied 4,375,578 jobs while item, group and bulk cancellations raced with random reads. Reopening the WAL and files on either side of publication recovered 3,954,114 live jobs and hid 421,464 obsolete copies. A separate [macOS process-exit test](../2026-12-19/150336_fba90a285_phase0-relocation/SUMMARY.txt) recovered the same live set and all 1,045,886 tombstones at four points during relocation. Reuse of the same ID during relocation remains open. Offline lease replay made zero payload reads and zero index probes. Inspection of 50K requeues then resolved their references.

### Cold item index under a 512 MiB cgroup limit

Both processes used four Go execution threads, a 384 MiB Go soft limit and zero swap. The cgroup also constrained file cache. The 100M input keys, 100K random probes of each kind, and 1M changes were identical. Each build started empty. The Pebble build repeatedly ingested SSTs over the same key space. The compact design partitioned and sorted all rows once. Further steady-state ingestion into existing hybrid buckets remains unmeasured.

| Measurement | 256 sorted files with a global Bloom | Pebble with 128 segments per SST |
| --- | ---: | ---: |
| Initial bytes written including scratch or compaction | 4.800 GB | 17.792 GB |
| Build CPU | 15.29 s | 133.13 s |
| Open including required index reconstruction | 18.66 s | 7.18 ms |
| Missing key p99 | 113 µs | 189 µs |
| Present key p99 | 515 µs | 153 µs |
| Forced global Bloom positive, absent key p99 | 437 µs | 191 µs |
| Writes for 800K moves and 200K deletions | 2.424 GB | 506 MB |

The hybrid rebuilt a 125 MB Bloom on open. Pebble loaded blocks on demand. The hybrid's 32 KiB interpolation window needed an extra read for 1.427% of hits. The Bloom rejected 98.778% of ordinary misses without a file read. Both approaches verified the resulting state. The hybrid retained tombstone slots and Pebble verified 99.8M surviving rows. A deliberately interrupted merge wrote a further 1.21 GB in the recovery experiment. The table excludes those fault-injection writes. Pebble still estimated 56 MB of compaction debt after the update wave.

**Direction.** Keep the global negative filter in front of the exact lookup and keep ordinary lease transitions independent of it. A direct reference in every bucket makes randomly scattered physical moves expensive. The local [sensitivity run](../2026-12-19/144803_fba90a285_phase0-hybrid-sensitivity/SUMMARY.txt) rewrote 1,001× the changed bytes for 100K random relocations, 101× for 1M random relocations and 2.56× for 1M relocations confined to four buckets. Sorting the same uniform update set cannot reduce the number of buckets touched. Measure the real update distribution and any additional indirection before committing to a bespoke index.

### Scheduling keys under sustained overlap

All three builds verified 10M rows and reached zero estimated compaction debt. Each job contributed 56 logical key and value bytes across two keys.

| Input | Table bytes per job | Process CPU | Peak sampled L0 sublevels |
| --- | ---: | ---: | ---: |
| 512-job write batches | 480.24 | 19.83 s | 12 |
| One SST per 3,412-job segment | 291.71 | 19.43 s | 830 |
| One SST per 128 segments | 210.10 | 6.72 s | 8 |

Aggregating up to 436,736 jobs per ingest saved 56% of table writes against batches. The earlier 70.22 B/job covered one SST in an empty store. Validate bounded flush time, foreground stalls and claim latency with ongoing overlapping ingestion.

### Routing and WAL sensitivity

The three constraint nodes ran in separate processes over private TCP. Median trial results at 16K reservations/s were 11.78 frames per group, 721 µs p50 and 1,249 µs p99 for concurrent acquisition. The batched path reached one frame, 696 µs p50 and 1,129 µs p99. Both sustained the offered rate. Partial denials, a lost response, a slow group and a late reservation passed. The harness invokes the real scanner on synthetic claims and stubs final dispatch.

Two hosts ran opposite orders of K=1,2,4,8,16 on native WALs. Each accepted 240K records/s at every K. K=4 averaged 56.4 records per batch and about 4,257 syncs/s, with a raw/disk ratio of 6.72 versus 6.78 at K=1. Replica append through local durability fell from 414–418 µs p99 at K=1 to 300–314 µs at K=4. Native sync p99 increased from 121–125 to 138–145 µs. With 12 shard IDs, K=16 had four idle stripes. These fixed-load standalone trials cannot measure the saturation point or determine the final RF3 stripe count.

### Production WAL stripes on Linux RF3

[Procedure and raw captures](../2026-12-19/151944_fba90a285_phase051-linux/README.md) · [Balanced trials](../2026-12-19/151944_fba90a285_phase051-linux/balanced/sweep.csv) · [Engine comparison](../2026-12-19/151944_fba90a285_phase051-linux/engine/sweep.csv) · [Initial sweep](../2026-12-19/151944_fba90a285_phase051-linux/sweep.csv)

Each row below required three primaries and nine replicas per engine on each host. The initial K=1, 2, 4, 8 and 16 sweep started sooner. The controller was still moving replicas during Run and KV in that sweep. Use it to study startup. It provides no balanced K=16 measurement.

The timed tests ran once per layout for 12 seconds after a 3-second warmup. Paced Create uses Run + Idem at a target of 30K runs/s. The other rates use fixed concurrency. Run + Idem includes 25% duplicate checks. Queue measures one million immediate jobs, 256 queues and separate enqueue and drain intervals. The engine comparison assigns one of four WALs to each engine. The other layouts distribute shards across the WALs.

| Layout | Paced Create p99 ms | Run + Idem/s | Run/s | KV ops/s | KVSet p99 ms | Workflows/s | Step loop p99 ms | Enqueues/s | Drains/s | Claim p99 ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| K=1 | 15.73 | 49,875 | 70,824 | 445,976 | 8.36 | 11,108 | 14.30 | 229,333 | 368,216 | 161.50 |
| K=2 | 5.38 | 65,374 | 94,999 | 510,828 | 9.34 | 13,516 | 13.72 | 300,316 | 369,848 | 160.49 |
| K=4 | 4.77 | 72,095 | 102,584 | 519,546 | 10.39 | 14,060 | 14.03 | 308,788 | 439,625 | 135.17 |
| K=8 | 5.54 | 76,760 | 105,098 | 516,770 | 11.26 | 12,990 | 15.61 | 311,852 | 370,565 | 151.55 |
| Per engine | 5.52 | 60,451 | 71,528 | 450,692 | 8.39 | 11,347 | 20.59 | 230,111 | 357,690 | 168.69 |

**Short trials.** K=4 completed 4% more workflows per second than K=2. K=2 had lower KVSet and step-loop p99. At K=1, 4 and 8 the end-to-end workflow test averaged 50.3, 11.7 and 7.7 WAL records per batch. Estimated mutex delay under `appendStaged` fell from 55.1 to 14.5 to 6.0 µs per replicated record. The step loop still slowed at K=8. For KV, K=4 traded higher throughput for a higher write tail. At K=4 the client Create path with Idem still cost 29.7% of Run-only throughput. A generic KV test does not evaluate the remaining two Idem designs.

**Separate queue delivery from append performance.** After placement, K=4 reduced estimated append delay per enqueued WAL record from 19.8 to 6.1 µs. During drain the corresponding K=1 and K=4 values were 1.1 and 1.6 µs. The first trial and the balanced repeat disagreed about the fastest drain. The 5M synchronized deadline, cold follower reads and unrelated tenant admission remain separate checks.

All client trials reported zero final errors and violations. Run and KV background verification was off. Some complete command intervals recorded server-side timeouts. See [interior samples](../2026-12-19/151944_fba90a285_phase051-linux/inner.csv) and the procedure for coverage. The 20 interior samples recorded zero quorum errors and timeouts. No interior sample was taken for balanced K=4. Do not infer an error-free server or a steady-state error rate from these short runs.

## Reproduce local tests

Run from `pkg/experimental/statestore` with Python 3 and Go. Run the full workloads sequentially and allow over 16 GiB of temporary disk space for replay. The first command needs the original seven archived workloads. Each prototype runner writes a new `benchmarks/YYYY-MM-DD/HHMMSS_revision_phase0-name/` directory with a summary and logs.

```sh
python3 benchmarks/phase0/baseline/baseline.py --historical benchmarks/2026-12-19
LOOKUP_STRESS=1 ./benchmarks/phase0/lookup/run.sh
JOBS=5000000 POINTERS=64 HOT_JOBS=10000 ./benchmarks/phase0/payload/run.sh
REPLAY_JOBS=5000000 ./benchmarks/phase0/payload/replay.sh
MIXED_JOBS=5000000 ./benchmarks/phase0/payload/mixed.sh
GC_JOBS=5000000 ./benchmarks/phase0/payload/relocate.sh
./benchmarks/phase0/hybrid/run.sh
POINT_BATCH=1 ./benchmarks/phase0/overlap/run.sh
CGO_ENABLED=0 python3 benchmarks/phase0/acquire/scanner/run.py
CGO_ENABLED=0 python3 benchmarks/phase0/acquire/run.py
CREATES=1024 ./benchmarks/phase0/idem/run.sh
```

For smaller correctness checks, run the following commands.

```sh
python3 -B -m unittest discover -s benchmarks/phase0/baseline -v
CGO_ENABLED=0 go test -count=1 . ./benchmarks/phase0/...
```

## 0.1 Regression floor

All seven archived suites passed. Queue used `c856a5a2f` and the other six used `e6eba509b`. The branch patch at `fa82b9b30` matches `db8e37bbe`. The removed rolling upgrade test expected an obsolete retry behavior. No test or model restoration was required.

The queue archive contains 93 enqueue responses labeled `overlay_full`. The reason counter attributes all 93 to `arena_memory`. One unclaim returned `invalid_arg`. The plan treats 24 ack errors as cancellation races. Only the pinned historical log receives this treatment because the log lacks individual causes. New runs must identify those cancellations.

The [capture wrapper](baseline/README.md) takes independent mutex and Prometheus snapshots on each of four nodes before and after a suite. A fixture exercised the wrapper with archived data. The Linux follow-up ran targeted workloads on a fresh cluster. A full seven-suite rerun remains pending.

## 0.2 Cold queue

### Lookup and scheduling

The [index benchmark](lookup/README.md) checked 5M items and sampled 10,000 lookups per operation. Bytes written include completed table writes at the final flush and any separate index file. The compact design also held 126.5 MB in resident arrays.

| Lookup | Index bytes written per item | Duplicate lookup p99 |
| --- | ---: | ---: |
| Segment manifests and two Bloom levels | 25.28 | 123.38 µs |
| Pebble point writes | 126.00 | 11.08 µs |
| Sorted SST ingest | 34.80 | 6.04 µs |
| Compact sorted resident index | 24.00 | 0.50 µs |

With 100M IDs in 29,309 segments, 116 of 10,000 absent probes passed the global Bloom filter. They caused 39,610 buffered exact reads, or 341 per false positive. Overall miss p99 was 2.331 ms. The [Linux comparison](#cold-item-index-under-a-512-mib-cgroup-limit) tested a compact directory under a fixed memory budget.

Writing both scheduling keys for 5M jobs took 424.41 B/job in batches and 70.22 B/job via a single sorted SST into an empty database. All 10M sorted rows were checked after reopen. The [overlap test](#scheduling-keys-under-sustained-overlap) includes compaction debt.

### Payload placement and replay

Each placement run used 5M items of 1,229 bytes. The current store writes full cold records. The prototype writes payloads and keeps offsets in memory. It uses 4 MiB immutable segments and a 4 MiB read cache. Reads use buffered files. The heavy queue test models a 16K IOPS limit. These drain measurements exclude the scanner and `ClaimBatch` RPC.

| Drain read bytes per payload byte | Current | Immutable |
| --- | ---: | ---: |
| One cron deadline | 1.936 | 1.006 |
| Dedicated heavy queue streams | 1.622 | 1.006 |
| Mixed stream | 1.622 | 2.641 |

The [Linux sweep](#immutable-payloads-and-relocation) varied the threshold for moving a busy queue out of the mixed stream. The 10K-job hot enqueue, claim, extend and ack loop wrote zero cold payload bytes and left the cold index epoch unchanged.

Offline replay used a real WAL and queue codec with experimental lease metadata. Lease replay read zero cold payload bytes across 5M jobs. A separate pass verified 50,000 requeued payloads. Enqueue WAL bytes were 1.138× logical payload size, lifecycle WAL bytes were 1.350× and cold writes were 1.006×. Encoded mutations totaled 8,280,450,000 bytes per peer before transport. Physical GC and server traffic are measured separately. This test cannot establish live follower behavior.

## 0.3 Capacity and create paths

The original loopback capacity test used 32 backlogs on one constraint shard with three replicas over loopback TCP. Values are medians of three trials. The direct frame tests bypass client routing and retries.

| Mode | Frames per group | Group p50 | Group p99 |
| --- | ---: | ---: | ---: |
| Serial client | 32.00 | 1,599 µs | 2,717 µs |
| Concurrent client | 8.99 | 232 µs | 484 µs |
| Serial direct | 32.00 | 1,417 µs | 2,557 µs |
| One direct frame | 1.00 | 143 µs | 470 µs |

The [Linux scanner comparison](#routing-and-wal-sensitivity) used concurrent acquisition as the baseline and exercised retries and partial denials.

The RF1 create test used four Run shards, 64 workers, 1,024 creates and 256 retries. The table gives the median of each metric over three trials. Separate stores wrote 2,048 WAL records. Colocation wrote 1,024 and used an in-memory owner map with the Run global key. Sixteen competing writers agreed on one owner.

| Path | Local WALs | Records per batch | Creates/s | p50 ms | p99 ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| Idem + Run | 1 | 31.51 | 3,791 | 16.21 | 20.04 |
| KV + Run | 1 | 31.03 | 1,735 | 36.14 | 48.08 |
| Colocated | 1 | 28.44 | 6,206 | 8.05 | 16.73 |
| Idem + Run | 4 | 6.01 | 886 | 61.21 | 141.11 |
| KV + Run | 4 | 3.55 | 277 | 200.69 | 471.97 |
| Colocated | 4 | 5.66 | 1,690 | 29.06 | 77.84 |

**Use the macOS create timings for local diagnostics only.** The [macOS WAL path](../../sys/fdatasync_other.go) calls `os.File.Sync`, which attempts `F_FULLFSYNC` in this Go toolchain. The [Linux path](../../sys/fdatasync_linux.go) calls `fdatasync`. Four local WALs produced smaller batches and lower throughput in all three cases. This run did not measure sync latency separately, so it cannot isolate the cost of additional syncs or predict the effect of striping on Linux.

Use the [K=4 Linux RF3 comparison](../2026-12-19/155328_fba90a285_phase0-validation/README.md#idem-experiments) for the decision.  With 12M creates plus 3M retries each, dedicated reached 115.4K/s, KV 120.8K/s and guarded colocation 148.2K/s.  All three saw temporary reductions in in-sync membership.  Target a single Run WAL record for generated IDs.  Keep dedicated Idem authoritative until the replacement preserves direct external ID access, independent expiry and a single owner through a crash during deletion.  The comparison covers completed deletes, expiry, restart and failover.
