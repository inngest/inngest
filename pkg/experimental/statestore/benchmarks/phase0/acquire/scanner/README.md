# Phase 0.3 scanner and capacity client

Run these commands from `pkg/experimental/statestore`. The first command records
a loopback trial in `benchmarks/YYYY-MM-DD/HHMMSS_<commit>_phase0-scanner/`.
The second runs the fault checks ten times with the race detector. Use
`--check` for the same checks without the detector.

```sh
CGO_ENABLED=0 python3 benchmarks/phase0/acquire/scanner/run.py
python3 benchmarks/phase0/acquire/scanner/run.py --race
```

## What is measured

The harness delivers 32 provisional reservations at once. Each is a singleton
claim from a different custom concurrency backlog under one account and
function. It calls the actual `ssqueue.processClaimedBatch` on 32 goroutines,
with the queue processor, worker semaphore, codecs, migration lookup in memory
and `ItemLeaseConstraintCheck`. Go overlays add a scanner entry point, a batch
submission method on the constraint client, and tests that use both. The
ordinary build excludes these files.

| Mode | How a request reaches the server |
| --- | --- |
| Concurrent | Each scanner calls the normal `cluster.Client.Acquire`. The existing client may combine calls on its streams. |
| Batch | The benchmark collects up to 32 calls from one group. It submits them to one routed client stream when full or after 2 ms. Each call keeps its own completion signal. |

Both modes send one `OpAcquire` per item to the existing server. The prototype
uses the client's routing table, stream writer and reader. Late calls and
groups that cannot enter one stream fall back to `Client.Acquire`. Broken
streams and not-primary responses retry through that method. The initial batch
submission bypasses individual client metrics, pooled call allocation and
the fast-switch path. It assumes one shared deadline and a known group of
reservations. It does not model a production collector discovering groups
across scanner loops.

Each of three trials per mode offers one group every 2 ms for 500 groups
after 10 warmup groups. Mode order alternates between trials. The harness pre-encodes the
items and checks all outcomes after the timed interval. A fresh account per
trial leaves granted leases live. The default loopback setup runs three
constraint nodes and a memory coordinator in one process with one shard.

`SCANNER` lines in `run.log` report mode, trial number, outbound client
request frames per group including retries, grants per second, individual
decision p50 and p99 in microseconds, group launch delay p99 in microseconds,
and requests submitted by the batch method. Grants per second uses the longer
of the one-second offer window and elapsed time through final dispatch.
This test measures latency at 16,000 offered grants/s. It cannot establish
saturation throughput.

The latency clock starts just before the group enters the scanner and stops
for each item when the capacity decision returns. It includes scheduling,
decoding, request construction and batch collection. It excludes the earlier
queue reservation RPC and later confirmation and dispatch. All queue claims
are synthetic. The queue client stubs confirmation and parking. Dispatch records
the item and capacity lease, then releases the semaphore. The benchmark does
not measure queue durability, scanner polling, worker execution or release.

## Correctness checks

- Under a custom limit of one, repeat 16 keys and introduce 16 new ones.
  Only the repeated keys must park. The other 16 must confirm and dispatch.
- Drop a grant frame after the server replies. The scanner must dispatch the
  original lease ID for its idempotency key and account for all 32 items.
- Hold one grant after decoding the reply. At least 16 other items must
  dispatch in concurrent mode and 31 in batch mode before releasing the reply.
  This simulates delayed delivery to the client after the server did its work.
- Delay one scanner before submission. The other 31 must dispatch before the
  missing item enters the scanner. That item must succeed on the fallback path.

## Separate processes on private hosts

Use disposable, isolated hosts. The constraint and Raft ports accept
unauthenticated TCP. Each node keeps its state in memory. The run writes
test leases with fresh random account IDs. The following builds static Linux
ARM64 executables locally.

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 python3 benchmarks/phase0/acquire/scanner/run.py --build-dir /tmp/phase0
```

Place the constraint binary on three nodes and the scanner on a separate load
generator. Set `IP0`, `IP1`, `IP2` to the same ordered private IPv4 addresses
on each host. On each server set `INDEX` to its zero-based position and run
the following command. The server uses TCP 9100 and the next port for Raft.
For local testing, each peer can instead be an explicit IPv4 address and port.

```sh
./constraint -index="$INDEX" -peers="$IP0,$IP1,$IP2"
```

Wait for `READY` on all three servers. Run the scanner with the three seeds.
It uses the real Raft coordinator, one capacity shard and three replicas.
The fault injection happens on the load generator. Stop the three servers
with SIGTERM after the trial.

```sh
export PHASE0_SCANNER_SEEDS="$IP0:9100,$IP1:9100,$IP2:9100"
./scanner -test.v -test.run='^TestScanner' -test.timeout=3m
```

On a load generator with this checkout, use the runner instead to generate
the dated summary and log. The runner uses explicit `--seeds` and defaults to
loopback even when the executable's environment variable is set.

```sh
CGO_ENABLED=0 python3 benchmarks/phase0/acquire/scanner/run.py --seeds "$PHASE0_SCANNER_SEEDS"
```
