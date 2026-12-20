# Phase 0.2 cold queue lookup benchmarks

Run `./benchmarks/phase0/lookup/run.sh` from the statestore package. It creates a new dated directory under `benchmarks/` with `SUMMARY.txt`, `run.log`, `lookup.log` and `fanout.log`. Each standalone run uses a temporary directory on the local filesystem. The script defaults to four Go scheduler threads, 5M items, 10K samples per operation and a 100M-item Bloom fanout test. For a quick check, use the smaller settings below.

```sh
ITEMS=250000 SAMPLES=1000 FANOUT=1000000 ./benchmarks/phase0/lookup/run.sh
```

To run individual cases or probe a full 100M-item segment index, use the following commands. The first stress test creates 100M index entries and probes 10K missing keys. The second stress test builds and validates 10M sorted scheduling keys for 5M items. Allow at least 3 GiB of temporary space.

```sh
cd benchmarks/phase0/lookup
export CGO_ENABLED=0 GOMAXPROCS=4
go run . -modes manifest,point,sst,compact,schedule -items 5000000 -samples 10000
go run . -modes fanout -items 100000000 -samples 10000
LOOKUP_STRESS=1 go test -v -count=1 -run '^TestLargeManifestMiss$' .
LOOKUP_STRESS=1 go test -v -count=1 -run '^TestSortedSchedule$' .
```

## What each case measures

All strategies use the same deterministic 128-bit item IDs. A reference occupies 8 bytes and represents the 1-based segment ID and byte offset in a 4 MiB segment with 1,229-byte slots. The input order models a synchronized cron burst. The benchmark measures index costs only. It omits payloads, WAL, replication and network traffic. Concurrent local work and a warm OS file cache affect these results.

| Case | Representation | Recovery measurement |
| --- | --- | --- |
| `manifest` | One Pebble entry per segment with an offset, length and Bloom filter. Candidate hits require an exact check against that segment's sorted 24-byte rows via buffered `ReadAt`. | Open manifests, read the rows and reconstruct the global negative Bloom filter. |
| `point` | Random Pebble point keys and 8-byte values in batches of 512. | Reopen Pebble. |
| `sst` | Sort all rows, write one SST and ingest into an empty Pebble DB. | Reopen Pebble. |
| `compact` | A resident immutable sorted array with a 16-bit prefix directory and global negative Bloom. | Read the array and rebuild the directory and filter. |
| `schedule` | Separate cost of writing two Pebble keys per item with one queue per item at one deadline. Each order key maps to the payload reference. Each eligibility key has an empty value. | Reopen and verify the number of keys outside the timed portion. |
| `TestSortedSchedule` | A single sorted SST with the same pairs of keys as `schedule`. The two streams are merged in key order using a shared sort. | Reopen and compare every key and value outside the timed portion. |
| `fanout` | Global negative Bloom and per-segment Bloom filters with 10 bits per item and four probes. | Builds real filters in memory. It counts candidate segments without reading them. |

The Pebble cases use a 4 MiB memtable, no compression, a 10-bit table Bloom policy and a disabled WAL. The write counter sums completed per-level table bytes flushed, compacted and ingested at final flush. It excludes metadata and any later compaction work. The two file-backed designs also count the exact row file. The resident array count covers index and filter arrays only, excluding Go object overhead, sorting scratch space, Pebble caches, file cache, and cancellation or relocation state. Sorting and ingest into an empty database do not predict the cost of repeated overlapping ingests.

## Correctness and timing

Every timed lookup checks the returned reference. Negative probes must report absence. Duplicate probes sample stored items with replacement. Cancellation probes resolve the item and add a tombstone to an in-memory overlay. The benchmark checks that each tombstone hides its item, then drops the overlay for the independent relocation test. The GC simulation concurrently copies and atomically swaps in-memory segment ID arrays. Each lookup checks the resolved ID. It does not run the production collector or copy payload files. Timing includes checking the key and result. Very short samples can be below the local clock resolution.

The small Go tests verify the full keyspace and an equal number of missing IDs after reopening each index. They cover segment boundaries and a final one-item segment. Normal tests skip the large stress case.

## Recorded full-size run

The [summary](../../2026-12-19/141652_fba90a285_phase0-lookup/SUMMARY.txt) includes both optional stress tests. The timing windows overlap other local workloads. Repeated trials on an isolated host and a populated store are needed to compare sustained rates. These checks exercise standalone indexes with no changes to the running queue.
