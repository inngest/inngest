# Single-WAL reference measurements

Run from `pkg/experimental/statestore` with Python 3.9 or later and the original, timestamp-preserving archive.

```sh
python3 -B benchmarks/phase0/baseline/wal_archive.py benchmarks/2026-12-19 wal.csv
python3 -B -m unittest discover -s benchmarks/phase0/baseline -p test_wal_archive.py -v
```

The extractor reads the Linux server scrapes named in `floor.json`. The `fba90a285` output label identifies the planning baseline. The actual measurements are `c856a5a2f` for queue and `e6eba509b` for the six other suites. Each node used one WAL on a single NVMe. These summaries involve no new load generation.

## Time windows

Counts and byte ratios come directly from four per-node Prometheus deltas. Rates use elapsed time **estimated** from the original local capture mtimes. The exporter publishes WAL metrics periodically. Transfer latency and update timing limit precision. The script checks each mtime against the most recent Linux Go GC timestamp, rejects stale copies, counter decreases and process restarts. The last GC is an independent sanity check, never the scrape time.

* Queue labels `t35_start` and `t275_end` imply 240 s. The driver log records 20:50:42 to 20:54:50 UTC, or 248 s. File deltas range from 248.24 to 248.42 s. Last-GC deltas range from 247.59 to 248.45 s. Using 240 s overstates the measured batch rate by about 3.5%.
* Run and KV full client windows cover 90 s. The matched server captures cover approximately 56.3 s. Exec windows cover 120 s on the client and about 86.4 s on the servers. Compare equivalent server windows when testing additional stripes.
* Preserve each file's mtime when copying the archive. Record monotonic timestamps at each metrics fetch in new runs.

## Counters

The CSV has one row for each node and an `all` row per suite. Cluster rates sum each node's count divided by its own interval. The two elapsed columns use mean node durations. The byte ratios and p99 use pooled counters and histogram buckets.

`batches` sums the raw and LZ4 counters. `raw_over_disk` divides raw bytes by WAL frame bytes, including frame overhead. A larger ratio indicates less disk traffic per raw byte. `lz4_batch_pct` measures frequency of compression, independent of byte savings. See `wal/wal.go` at the updates to `rawBytesWritten` and `diskBytesWritten`.

`fsync_samples` counts the observations in the fsync histogram. Queue has 3,269,996 batches and 3,176,333 fsync samples. The counters differ, so both rates are reported individually. Neither measures physical device IOPS. Confirm the shape of both counters when changing group commit. Check for smaller batches, lost compression and increased fsync pressure alongside throughput and latency.
