# Phase 0 KV directory load

Build in this directory, then run on the load generator with the private RPC addresses of an isolated test cluster.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o kvdirs-linux-arm64 .
./kvdirs-linux-arm64 --seeds="$SEEDS" --duration=30s --readers=0
./kvdirs-linux-arm64 --seeds="$SEEDS" --duration=30s
```

Each invocation creates a new tenant and leaves the data on the cluster. The default prefill writes 32,768 distinct 1 KiB values per KV shard. With 12 shards the run stores 393,216 keys. Set `--dirs=1` to concentrate writes on a single directory.

The timed phase uses 2,048 closed-loop writers and 24 readers across 16 independent transports. Each key has one writer, which updates it in place. Readers scan 64 keys per page in both directions. Every page must match the expected names, row count, order and continuation cursor. After writers stop, the verifier checks all keys and their last acknowledged versions even with `--readers=0`.

The `KVDIRS op=set` and `KVDIRS op=range` lines report successful calls per second and p50 and p99 latency in ms, including client retries. One range call is one page. Latencies include successful RPCs only. Throughput includes draining requests that started during the measurement window. Prefill and final verification are excluded. Treat a nonzero exit code as a failed trial even if the final count matches.

Setup has 60 seconds, each measured RPC has 5 seconds and final verification has 30 seconds. A process watchdog exits after the requested duration plus 105 seconds.
