# Phase 0.2 payload experiments

Run from `pkg/experimental/statestore`. Use a local filesystem with at least 18 GiB of scratch space and run each large case individually. The ordinary Go tests use small inputs.

```sh
JOBS=5000000 POINTERS=64 HOT_JOBS=10000 ./benchmarks/phase0/payload/run.sh
MIXED_JOBS=5000000 ./benchmarks/phase0/payload/mixed.sh
GC_JOBS=5000000 ./benchmarks/phase0/payload/relocate.sh
REUSE_JOBS=5000000 ./benchmarks/phase0/payload/reuse.sh
REPLAY_JOBS=5000000 ./benchmarks/phase0/payload/replay.sh
```

## Placement

The first runner compares the existing cold store with a payload-only prototype. Both use files. The experimental log keeps one payload inside a 64 KiB window and packs up to 64 windows per segment. The hot case uses the current queue table and a Pebble cold index.

The mixed experiment first constructs the intended physical order. It then writes every 1,229-byte payload and drains one queue at a time, skipping a deterministic 12.49% of jobs. Read amplification divides bytes fetched by bytes delivered. Writes use all jobs as the denominator. The application LRU starts empty at each size. The OS can cache file pages.

The arrival order interleaves **batches of 32**. Each queue has increasing due times. Sorting orders the jobs in each 4 MiB spill by queue and then arrival. Promotion starts at the batch that reaches the configured backlog. Previous records stay mixed. The skewed workload adds 16 short queues every four rounds. Each short queue receives at most 128 jobs, about 154 KiB, before the next set replaces it.

| Placement | Read amplification, 64 long queues | Read amplification, skewed | Skewed promotions |
| --- | ---: | ---: | ---: |
| Arrival order | 3.008× | 2.660× | 0 |
| Sort each spill | 2.272× | 2.282× | 0 |
| Sort and promote at 64 KiB | 1.150× | 1.168× | 7,872 |
| Sort and promote at 128 KiB | 1.150× | 1.188× | 7,872 |
| Sort and promote at 256 KiB | 1.150× | 1.150× | 64 |

These are Linux results with a 128 MiB cache. The 256 KiB threshold filters out the short queues by construction. Test other size distributions before choosing a default. Offline packing omits the memory cost of concurrent stream buffers and the time spent waiting for a spill batch. The measured latency covers local reads. The [RF3 driver](../linux/README.md) separately measures the current queue RPC.

## Physical relocation and cancellation

The test writes one file containing 4 MiB segments. It first persists a set of individual cancellations. GC copies live payloads based on that snapshot. After the first quarter of the scan, two readers probe random items while three writers submit item, group and bulk cancellations through the production mutation codec and WAL. Groups contain eight jobs. Bulk cancellation selects one of 16 scopes and an inclusive timestamp range.

A read lock pins the current file and offset array. The writer syncs and renames the copy and swaps the offsets under the write lock. Recovery independently scans the published file and replays the cancellation WAL before and after rename. The checks cover duplicate IDs, payload markers, missing live jobs and every tombstone. The first case tests clean reopen at two publication boundaries.

The [process-exit cases](../../2026-12-19/150336_fba90a285_phase0-relocation/SUMMARY.txt) run the same workload in a child that exits mid-copy after the cancellation WAL flush, after syncing the copy, after rename or after directory sync. The parent opens the file and WAL and checks the entire live set and all tombstones. Each exit recovered 3,954,114 jobs and 1,045,886 tombstones at 5M inputs on macOS. Set `GC_CRASH_JOBS` to override the size independently of `GC_JOBS`. The runner also checks the current queue engine's cancellation and ID reuse tests separately. The prototype excludes power loss, concurrent enqueues, job ID reuse, finalizers and the production snapshot protocol.

At 5M jobs the copy wrote 5,410,586,624 bytes. It retained 4,375,578 payloads, including 421,464 jobs cancelled after the snapshot. Exactly 3,954,114 jobs remained visible after each reopen. Count the copy separately as 0.881× the original logical payload volume. The stale copies still occupy space until another collection.

## Duplicate enqueue and ID reuse

The [500k-job run](../../2026-12-19/155422_fba90a285_phase0-reuse/SUMMARY.txt) used the same 4 MiB segments, 64 KiB windows, offset index, mutation codec and WAL as the relocation experiment. Run `REUSE_JOBS=500000 ./benchmarks/phase0/payload/reuse.sh` to reproduce it, or use the command above on Linux with 18 GiB of scratch space. The small race test runs with `go test -race -count=2 -run '^TestRelocationReuse$' ./benchmarks/phase0/payload`.

One in 256 IDs is reused. Half are canceled before GC takes its snapshot. The others race an enqueue against cancellation during the copy. A pending enqueue with a recorded cancellation must stay invisible on replay. Retained tombstones reject reuse. After the test permits collection, two writers compete for each ID. Both must report the same winner. A second cancellation and race replace the jobs that GC copied. A neighboring ID stays canceled and another keeps its original payload. Retries race publication of the new offsets.

The child exits without closing files after a WAL sync, mid-copy, after syncing the copy, after rename, after directory sync or after checking the new offsets. The parent discards the replacement file, scans the published original records, replays the WAL and checks every winner against a separate list of caller outcomes. Rejected retries must leave the WAL LSN unchanged.

Five exits recovered 498,046 live jobs, 1,954 canceled IDs and 1,954 replacements from 2,931 accepted writes. The WAL-sync exit adds one accepted enqueue before it reaches the replacement file. Recovery found all 498,047 live jobs. These are local process exits with the OS cache intact. The harness controls tombstone eligibility and serializes writer batches through WAL sync. It tests replay and publication correctness, excluding production tombstone retention, distributed ownership and throughput.

## Lazy lease replay

The replay case encodes real queue mutations in a local WAL. A scheduling map holds item hashes and enqueue LSNs. The active lease holds only the enqueue LSN, token and expiry. A separate map holds local payload offsets. Claim, extension, ack and requeue access scheduling and lease metadata only. At 5M jobs this gave zero exact reference probes and zero cold payload bytes during lease replay. Inspecting the 50,000 requeued jobs then required 50,000 probes.

The map still includes acknowledged payloads. Production GC must retain a recoverable reference while a lease can be requeued and eventually retire dead entries. This experiment excludes a live follower, a promotion barrier, payload replacement and disk lookup latency.
