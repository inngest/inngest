# Cold item lookup by hash bucket

Run `./benchmarks/phase0/hybrid/run.sh` from the statestore package. It writes `SUMMARY.txt`, `run.log` and per-phase logs to a new dated run directory under `benchmarks/`. The default 100M-row test needs about 2.5 GB of temporary storage and at least 270 open file descriptors. Use a smaller smoke run to verify the workflow.

```sh
ITEMS=100000 SAMPLES=1000 ./benchmarks/phase0/hybrid/run.sh
```

## Layout and lifecycle

The benchmark hashes the same deterministic 16-byte item IDs as [the initial lookup test](../lookup/README.md). The first byte picks one of 256 buckets. Each file contains sorted 24-byte rows with the full item ID and an 8-byte reference. The reference stores a 1-based segment number and 1,229-byte slot offset. The high bit marks a relocated item. Zero records a deletion. The build partitions unsorted input into temporary files, sorts each file in memory and writes the final index. Both writes count toward amplification. Four sort workers cap the number of buckets in memory.

Each phase runs in a new process. Open scans the index to recover the global Bloom filter with ten bits per item and four probes. A query checks the filter, checks the bucket's mutable delta and scales the remaining 56 high bits of the ID by the row count. It issues one buffered positional read centered on that estimate. If the answer lies outside this window, it reads the adjacent window and then binary searches any remaining range. Exact comparison uses all 16 bytes. Each probe worker reuses one window. There is no application cache of index blocks.

## Measurement

The default test uses 100,000 deterministic probes of each type. The [overlapping SST test](../overlap/) uses the same IDs and forced misses. Natural misses use the next sequential IDs after the construction range. Random base hits use Go PCG seeds 234 and 456. Forced misses use the first 100,000 absent IDs that pass the global filter. Window sizes are 24,576 and 32,768 bytes. Positional reads round down to a whole number of rows. `passes` counts positive Bloom tests. `fallbacks` counts lookups that required a second read. `preads` and `read_bytes` count calls to File.ReadAt and requested bytes, including reads that hit the OS cache.

The delta changes existing keys only. Every hundredth ID changes and every five hundredth becomes a tombstone. The map holds at most one million entries. Each run writes a single synced delta batch. The merge sorts the delta keys in each bucket and replaces the bucket with one linear pass. Random probes overlap publication. A fresh process restarts after half the buckets were published, with the next replacement file complete but unpublished. Recovery ignores that file, replays the delta over the old and new buckets, and verifies every reference and tombstone. A full re-merge then retires the delta. A final process verifies all 100M keys again. The interruption is controlled and does not simulate power loss.

Peak RSS uses the process high-water mark, with GOMAXPROCS=4 and a 384 MiB Go soft memory limit. The target RSS is 512 MiB including transient arrays. The OS page cache stays warm across processes. CPU time includes system and user time. During the merge it includes concurrent probe CPU, so those windows cannot be added together. The interrupted pass writes additional bytes beyond a normal full merge. Its operations-per-second figure uses the offered delta size, so use full_merge for completed merge throughput.

This local metadata experiment excludes payload copying, replication, the production WAL and actual device cache eviction. It updates existing references only and does not test insertion of new keys during a merge. Other jobs ran on this host. Use physical device and workload isolation before sizing production hardware.

## Cache and relocation sensitivity

Run `./benchmarks/phase0/hybrid/sensitivity.sh` for a second 100M-row build with 10,000 probes of each kind. Set `ITEMS=100000 SAMPLES=2048` for a smoke test. This test uses one process. Its RSS high-water mark includes construction, probe generation and verification.

The test compares buffered reads immediately after filter reconstruction with reads from a fresh copy of each bucket. On macOS it sets `F_NOCACHE` on both the copy writer and reader and disables read-ahead. On Linux it issues `FADV_DONTNEED` on the synced copy before each window size and `FADV_RANDOM` on the reader. These hints apply only to test files. Linux can repopulate the page cache during a probe sequence. Neither path proves that every read reached physical media. Other operating systems skip the cache cases.

The test then reopens the index with default buffering and measures three separate relocation batches. Each writes a synced delta, replaces touched buckets in order, and retires the delta. An untimed scan checks the updated references after each batch. The benchmark excludes key selection, payload movement and concurrent lookups from these measurements. Uniform batches select every thousandth or hundredth input ID. The local batch takes the first million IDs in buckets 0 through 3. This intentionally favorable case requires the GC batch to be grouped by hash prefix. Selecting neighboring jobs from a segment written in time order gives no such guarantee.

## 100M-row results

The [main run](../../2026-12-19/144450_fba90a285_phase0-hybrid/SUMMARY.txt) wrote 4.80 GB to build a 2.40 GB base. Rebuilding the 125 MB filter took 3.13 to 3.26 seconds from a warm OS cache. The largest process RSS was 317.8 MiB. The interrupted merge wrote 1.21 GB before recovery. Both scans verified 100M keys, including 200,000 tombstones.

Of 100,000 ordinary misses, 1,222 passed the filter. For 100,000 true hits a 24 KiB window needed a second read 5,734 times. A 32 KiB window cut that to 1,427, increasing requested bytes from 2.60 to 3.32 GB. The full key comparison and fallback are necessary even for uniformly distributed IDs.

The [sensitivity run](../../2026-12-19/144803_fba90a285_phase0-hybrid-sensitivity/SUMMARY.txt) repeated 10,000 probes per type with and without macOS cache hints. All values in the table are microseconds.

| Window and read mode | Natural miss p99 | Hit p50 | Hit p99 | Forced miss p99 |
| --- | ---: | ---: | ---: | ---: |
| 24 KiB buffered | 3.21 | 2.29 | 4.71 | 5.46 |
| 24 KiB cache bypass | 137 | 166 | 2,523 | 2,701 |
| 32 KiB buffered | 2.92 | 2.58 | 5.58 | 5.29 |
| 32 KiB cache bypass | 144 | 154 | 1,741 | 1,613 |

The filter admitted 116 natural misses in this sample. At that rate the overall p99 includes only the fastest reads. Forced misses show the full cost of checking absent keys on disk. Other processes were compacting on the same volume while these probes ran. The two window sizes ran sequentially, so differences in the tail may reflect changing disk contention.

The same process peaked at 348.9 MiB and verified each batch of relocations. The table includes delta staging and the completed merge. The denominator for write amplification is 24 bytes per update.

| Relocations | Buckets touched | Metadata written | Write amplification | Wall seconds | CPU seconds |
| --- | ---: | ---: | ---: | ---: | ---: |
| 100k uniform | 256 | 2,402.4 MB | 1,001× | 5.79 | 1.10 |
| 1M uniform | 256 | 2,424 MB | 101× | 6.58 | 1.38 |
| 1M concentrated | 4 | 61.54 MB | 2.56× | 0.56 | 0.32 |

When every bucket changes, amplification equals one plus the base row count divided by the batch size. Batching ten times as many changes spread the same 2.40 GB rewrite over ten times as many updates. Reaching 11× with uniform changes to this index would require 10M updates per merge, ten times the tested delta capacity. Grouping an existing uniform batch by bucket before applying it leaves all 256 buckets dirty. A small rewrite requires a different distribution of relocated IDs or a way to defer rewriting sparsely changed buckets.

## Verification

```sh
cd benchmarks/phase0/hybrid
CGO_ENABLED=0 go vet .
go test -race -ldflags=-linkmode=internal -count=1 .
```

The tests exercise skewed keys that share the high 64 bits, forced false positives, exact fallback, interrupted replacement and probes while compacting.

## Paired Bloom and relocation experiment

Run `./benchmarks/phase0/hybrid/compare.sh` from the statestore package. The defaults are 3,412,000 initial rows, 20,000 probes per class, four Go threads and a 320 MiB Go soft limit. `ITEMS` and `SAMPLES` override the first two. The original `run.sh` and `sensitivity.sh` still measure the full-scan variant.

The [paired run](../../2026-12-19/155633_fba90a285_phase0-point-bloom/SUMMARY.txt) used one process per engine, reopening the index between phases. The OS cache stayed warm. Each engine verified all 3,684,960 final IDs and references. They passed the same 247 of 20,000 absent IDs to exact lookup. The Bloom has ten bits per final key, rounded to whole words, and four probes. A positive answer always requires an exact match. Forced misses select subsequent absent IDs that pass this filter.

| Operation | Hybrid | Pebble |
| --- | ---: | ---: |
| Initial build including first Bloom | 168.38 MB | 243.31 MB |
| 272,960 inserts including second Bloom | 30.81 MB | 152.88 MB |
| 272,960 moves using direct references | 39.31 MB | 152.66 MB |
| Final base rewrite and Bloom rebuild | 93.05 MB | No extra pass |
| Total direct bytes written | 331.55 MB | 548.85 MB |
| Peak process RSS | 31.0 MiB | 192.2 MiB |
| Reopen after inserts | 6.01 ms including replay | 26.68 ms |
| Reopen with current insert checkpoint | 3.62 ms | 26.68 ms |

The hybrid counts temporary partitions, initial base, every input run and intermediate merge, manifests and Bloom files. The segment table is a separate experiment. Pebble counts tables ingested, flushed and compacted plus Bloom files. Its `write_amp` phase counters cover tables only. The last phase reported no estimated debt. The test uses the existing Pebble settings with 128 segments per SST, a 128 MiB block cache, table filters, no compression and disabled WAL. Timings include the Pebble settle wait. Both workloads omit payloads, replication, filesystem metadata and device-level amplification. Neither is a power-loss simulation.

### Restart behavior

The hybrid writes a CRC32C-protected manifest with a random index ID, a base generation, a replay position and the contiguous range of waves in each active file. It syncs immutable files and the directory before publishing the manifest by synced rename. Each 48-byte Bloom header carries the ID, generation, position, capacity and CRC32C of the header fields and bit set. The reader validates these fields before using the filter. It replays each newer run, including all keys of any merged run crossing the checkpoint, and checks the replayed bytes against the run CRC. A missing or incomplete replay range stops recovery. With the original checkpoint, the test replayed 6,551,040 bytes of insertions. A new checkpoint removed that scan.

A missing, corrupt, wrong-index, wrong-generation or future Bloom file enables exact-only searches. The full compaction deliberately leaves the old filter in place. All 20,000 ordinary misses then read the exact index until the new filter was rebuilt and synced in 46.77 ms. This experiment rebuilds synchronously. It assumes a readable, intact exact index. It does not verify every base page at open.

Pebble stores the Bloom position under a one-byte key. It flushes the deletion of that key before adding new IDs. After flushing the data it stores the new position and writes the filter. Losing either marker or failing validation disables the filter. The paired timing run requires a matching checkpoint and aborts if it cannot measure that path. The move-only phase preserves the key set.

### Update distribution and exact fan-out

Eight waves insert new IDs followed by eight waves moving disjoint whole segments. Each wave covers one percent of the initial count rounded down to a whole number of 3,412-item segments. Every hundredth segment moves in one wave. The hashes span all buckets. The alternative segment table remaps one 32-bit segment number to another while leaving the offset unchanged. Publishing the complete map after each wave wrote **2,880 bytes** in total for 80 changed segments. This only applies when relocation preserves offsets. Repacking survivors requires a different mapping.

The hybrid buffers at most one million 24-byte rows. Each batch becomes a sorted immutable run. Two runs covering the same number of waves merge by streaming both files, with newer references winning. This schedule retains at most four live runs plus a base for the 16 waves. After the last wave the experiment folds the remaining run into the base. It measures one bounded cycle. The direct move phase alone wrote 6.00× logical bytes. Its last wave cost 31.00×, followed by the separate base rewrite. Account for both costs before choosing a compaction interval.

| Buffered lookup stage | Natural miss p99 | Sampled hit p99 | Forced miss p99 | Exact work for 20k forced misses |
| --- | ---: | ---: | ---: | --- |
| Four runs plus base, after move seven | 7.71 µs | 11.46 µs | 12.33 µs | 100,083 positional reads |
| One run plus base, after move eight | 3.71 µs | 6.88 µs | 7.67 µs | 40,336 positional reads |
| Segment map after move eight | 4.13 µs | 6.17 µs | 6.54 µs | 40,083 positional reads |
| Rewritten base | 2.38 µs | 3.75 µs | 5.17 µs | 20,000 positional reads |
| Pebble after move eight | 3.08 µs | 8.33 µs | 7.42 µs | 20,000 Gets, 5,347 block cache misses |

Hybrid files use 32 KiB interpolation windows and exact fallback. Runs cover the whole hash range, so their fallback rate depends on the run size. A file call can hit the OS page cache. Pebble reports aggregate cache hits and misses in each probe interval. Those include all block types and any background work. Neither counter directly measures device IOPS.

### Linux ARM64 at 100M initial rows

Build on the development host from the statestore package. Use the two resulting binaries on the Linux target.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/point-hybrid ./benchmarks/phase0/hybrid
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/point-pebble ./benchmarks/phase0/overlap
```

Run sequentially under the same 512 MiB cgroup. Set `TMPDIR` to a writable directory on the volume being measured. Allow at least 300 file descriptors, approximately 6 GB of scratch space for the hybrid and additional space for Pebble compaction. A 12 GB free-space allowance is a starting estimate. The 100M run adds 7,997,728 keys and moves the same number. Both programs print `peak_rss_B` and delete their temporary directories on a clean exit.

```sh
export GOMAXPROCS=4 GOMEMLIMIT=320MiB
./point-hybrid -phase tiers -items 100000000 -samples 100000 >hybrid.log 2>&1
./point-pebble -point-bloom -n 100000000 -segments 128 -probes 100000 >pebble.log 2>&1
```

The local results above used Darwin arm64 with other jobs on the host. The Go memory limit is soft. The Linux command requires a separate cgroup to enforce the cap.
