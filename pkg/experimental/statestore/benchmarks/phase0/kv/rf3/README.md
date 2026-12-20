# KV list progress on Linux RF3

Build from the statestore directory and run on the load generator with RPC seed addresses.

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /tmp/kv-rf3 ./benchmarks/phase0/kv/rf3
/tmp/kv-rf3 --seeds="$SEEDS" > kv-list.log 2>&1
```

The default workload alternates three control and writer pairs.  Each burst uses a fresh list in the same directory, so all rounds route to one KV shard.  The harness checks for a primary and three in-sync replicas before preload.  Four workers push 4,096 distinct targets after one sentinel.  A 500 ms pause lets apply catch up.  The harness does not inspect server caches or assert that every lookup reached disk.

A common start signal releases 64 goroutines removing the same 4,096 IDs.  The writer phase also repeatedly overwrites the sentinel through a separate TCP transport.  The control phase has no concurrent writer.  The test counts completed RPCs.  Simultaneous server execution depends on request scheduling.

Each `phase=burst` line reports successful removal latency percentiles in milliseconds, total elapsed time, errors, and writer counts and latencies.  A percentile of -1 means there were no successful samples.  With 64 successful removals, p99 is the slowest call.  The writer can finish one last in-flight push after the removals.  Use `pushes_before_last_remove` to distinguish progress during the burst.  The `phase=verify` line checks the survivor count, bytes, arrival sequence, latest acknowledged value and list sequence watermark.  A successful trial clears the list.

Slow bursts report outstanding calls every second.  Each burst has a 10 s deadline.  On failure the harness skips further rounds of that mode and exits nonzero after the other mode.  A timed-out RPC can still have changed the list.  The process has a 90 s overall context deadline.

Use `--rounds=1 --preload-workers=8` for a shorter trial, `--mode=control` or `--mode=writer` to isolate a phase, and `--settle` and `--timeout` to adjust the preload pause and burst deadline.
