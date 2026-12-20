# Overlapping external SSTs

This Phase 0.2 experiment keeps the lookup and scheduling key formats used by [lookup](../lookup/README.md). Each source segment has up to 3,412 rows, representing a 4 MiB payload segment with 1,229-byte jobs. Each external SST sorts only a bounded consecutive chunk of the input. Random IDs make the tables overlap. The database stays open during ingestion and normal background compaction runs throughout.

Run from `pkg/experimental/statestore`.

```sh
CGO_ENABLED=0 GOMAXPROCS=4 go test -count=1 ./benchmarks/phase0/overlap
ITEMS=10101 SCHEDULED=10101 PROBES=100 POINT_BATCH=1 ./benchmarks/phase0/overlap/run.sh
./benchmarks/phase0/overlap/run.sh
```

The last command runs the main matrix sequentially. Allow at least 8 GiB of scratch space. `OUTPUT` can select a new results directory. `POINT_BATCH=1` adds a separate point-index build in 512-item write batches. Each process uses four Go execution threads, a 384 MiB soft Go memory limit and a 128 MiB Pebble cache limit. These settings target a 512 MiB working budget. The RSS measurement includes other mappings and the cache may also count against the Go limit. No OS page cache limit is imposed.

The runner saves `run.log`, `tests.log`, individual workload logs, `SUMMARY.txt` and `results.csv`. To regenerate the summary and CSV run `./benchmarks/phase0/overlap/summarize.sh "$OUTPUT"`. A partial log fails the summary check. For individual completed cases use `python3 benchmarks/phase0/overlap/results.py "$OUTPUT"/schedule_*.log`.

## Workloads

* **Point** uses 100M distinct 16-byte IDs and 8-byte references, grouped into 128 segments per SST. This gives a maximum of 436,736 rows per SST and 229 successive ingests. At reopen the benchmark checks 100k absent IDs, 100k existing IDs sampled with PCG seeds 234 and 456, and the same 100k forced global Bloom false positives as the hybrid benchmark. The forced sequence tests Pebble directly with those IDs. Pebble's own Bloom implementation can reject them.
* **Relocations and deletes** change 1% of point entries. Every 500th ID is deleted and the remaining IDs divisible by 100 get the high bit of their reference flipped. This uses 512 mutations per batch. After flush, settle, close and reopen, all probe sequences repeat against the updated reference function. The second hit sample includes expected deletions. A complete iterator pass checks the final row count of 99.8M. Values are checked on sampled IDs and exhaustively in the small tests.
* **Schedule** uses 5M IDs, one queue per ID and one common deadline. The 32-byte order key has an 8-byte reference. The 16-byte eligibility key has an empty value. Each ingest merges the two sorted streams into the same file. Compare 1,466 one-segment SSTs, 12 bounded 128-segment SSTs and 512-item write batches. Both key types are checked for each probe and the iterator verifies 10M rows. Reported probe latency covers the order key. The small unit test checks every key and value after restart.

## Measurement

`flushed` includes generating, sorting, writing and ingesting the external files or committing write batches, followed by a final Pebble flush. `settled` includes the wait for three consecutive 100 ms samples with no active compaction, limited to 120 s. The database can still have debt at that point. The benchmark does not force full-range compaction. `delta_flush` and `delta_settled` use a new phase clock and a reopened database.

WA is the sum of completed table bytes ingested, flushed and compacted across all levels, divided by logical key and value bytes. Deletes contribute 16 logical bytes each. This excludes filesystem metadata, Pebble manifests, the application WAL, network, payload files and replication. CPU is process user plus system time. L0 sublevel count, debt and disk maxima are sampled after ingests, periodically during batches and during the settle wait. Peaks between samples are possible. Each p99 is the order statistic of individual synchronous Pebble Get durations. Every reopen drops the previous Pebble block cache. The OS cache stays warm.

The [hybrid benchmark](../hybrid/README.md) keeps tombstones as 24-byte rows. Pebble deletes the corresponding keys. This produces 24 MB and 22.4 MB of logical update data respectively. Compare written bytes as well as ratios. A hybrid open rebuilds its Bloom filter, while Pebble loads table data on demand. Include reopen and query costs when comparing the two. Compactions that finish during the first query pass are outside both the build and delta reporting windows.

The local measurements use Pebble with no compression, a 10-bit Bloom policy, 4 MiB memtables, no WAL and the queue L0 settings. The measured processes share local disk and CPU. They do not establish Linux NVMe or RF3 latency, physical IOPS, crash recovery, or a safe production batching threshold.

## December 19 run

The original [run log](../../2026-12-19/144324_fba90a285_phase0-overlap/run.log) records overlapping point and schedule processes on Darwin arm64. The same 100k global Bloom false positives were used for the two point cases. The extra 1M-item pilot in `pilot.csv` uses a separate 10k probe set and both one and 128 segments per SST. Run `PILOT=1 POINT_BATCH=1 ./benchmarks/phase0/overlap/run.sh` to run all cases sequentially.

The pilot illustrates why each workload includes a delta wave. With 128 segments per SST, the 1M-item build had 1.46× write amplification with 35.1 MB of debt. The next 224 kB of logical mutations wrote 35.2 MB of tables as the debt cleared. Compare both phases together and check outstanding debt.

| 100M point items | CPU s | Written GB | Write amplification | Remaining debt MB | Reopen ms | Miss p99 µs | Sample p99 µs | Forced miss p99 µs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 128 segments per SST | 126.17 | 17.457 | 7.27 | 0 | 34.28 | 11.38 | 9.00 | 9.42 |
| 1% delta after SSTs | 3.14 | 0.508 | 22.66 | 59.76 | 41.62 | 12.42 | 10.29 | 10.50 |
| 512-item write batches | 241.51 | 38.641 | 16.10 | 66.24 | 41.53 | 12.00 | 10.00 | 10.63 |
| 1% delta after batches | 2.92 | 0.551 | 24.62 | 0 | 28.64 | 11.92 | 9.67 | 10.25 |

The last of the 229 files was accepted at 116.27 s. The final flush completed at 407.54 s and the last active compaction finished by 436.86 s. Peak estimated debt was 8.54 GB, compared with 3.42 GB on disk after the build settled. The 512-item write batches took 557.26 s to settle with 2.15 GB peak debt. Peak process RSS reached 384.1 MiB for SSTs and 386.4 MiB for write batches, including both reopens. Both cases verified the expected 99.8M live rows.

The [hybrid run](../../2026-12-19/144450_fba90a285_phase0-hybrid/SUMMARY.txt) used 14.43 CPU s and 4.80 GB of temporary and final writes for the same initial keys. A full merge of 1% changes wrote 2.40 GB in addition to the 24 MB delta, excluding the extra interrupted pass. These two costs favor different designs. Pebble's delta wrote fewer bytes and left 59.76 MB of estimated debt. The hybrid build produced fewer bytes and took less CPU, with a roughly 3.2 s scan on open.

| 5M scheduling items | Build + settle CPU s | SST write amplification | Peak L0 sublevels | Peak estimated debt MiB | Process peak RSS MiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| One segment per SST | 19.05 | 5.53 | 667 | 530.4 | 333.6 |
| 128 segments per SST | 7.12 | 3.75 | 9 | 574.3 | 330.9 |
| 512-item write batches | 19.53 | 7.96 | 11 | 266.7 | 332.0 |

All three scheduling cases reached zero estimated debt and verified 10M final rows. Aggregation reduced CPU and total table writes in this sample. It also accumulated the largest sampled byte debt. A threshold based solely on L0 sublevels would miss that backlog.
