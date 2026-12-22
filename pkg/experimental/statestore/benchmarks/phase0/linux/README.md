# Phase 0 live verification

Run from `pkg/experimental/statestore`. The 2026-12-19 run used four i8g.4xlarge hosts with XFS on local NVMe, a c8g.8xlarge load generator and private RPC endpoints in one availability zone. Keep the cluster isolated. These commands send writes to the supplied nodes.

## Build

```sh
export CGO_ENABLED=0 GOOS=linux GOARCH=arm64
export BIN=$(mktemp -d)
go build -trimpath -ldflags='-s -w' -o "$BIN/claim" ./benchmarks/phase0/linux
go build -o "$BIN/hybrid" ./benchmarks/phase0/hybrid
go build -o "$BIN/overlap" ./benchmarks/phase0/overlap
go build -o "$BIN/walsweep" ./benchmarks/phase0/wal
go test -c -o "$BIN/payload" ./benchmarks/phase0/payload
python3 benchmarks/phase0/acquire/scanner/run.py --build-dir "$BIN"
```

The original `soakv2/statestore_main.go` and `soakv2/clusterctl_main.go` provided the server and convergence check. Build those launchers from the same checkout. Each server used 12 shards per engine, RF3, three initial voters and one joining node, a 32 GiB node memory budget, a 1 ms WAL delay and a claim-work limit of 2,048. The dated `n*.cmd` files record the invocation with the original private addresses. Use fresh addresses for each deployment.

## RF3 Queue

Set `SEEDS` to the three storage seed addresses including port 9000. Run on an isolated load generator. The claim client enqueues 1,229-byte payloads, half pseudorandom, with an identifier unique to the run. It drains each queue with one consumer in batches of up to 32 and checks every returned item, payload, lease and acknowledgement. It fails on duplicates or missing items. The cron deadline is relative to the start of ingestion. The elephant workload interleaves immediate enqueues across 64 queues and waits for ingestion to finish before claiming.

```sh
./claim --seeds="$SEEDS" --jobs=8192 --producers=128
./claim --seeds="$SEEDS" --jobs=5000000 --queues=512 --producers=512 --due=150s
./claim --seeds="$SEEDS" --jobs=5000000 --queues=64 --producers=512
./claim --seeds="$SEEDS" --jobs=5000000 --queues=64 --producers=512 --hold=16s
```

During each run, use a second process to measure unrelated tenants with `./claim --seeds="$SEEDS" --probe=175s`. Each of eight workers uses a separate tenant and performs one enqueue, claim and ack cycle per 40 ms tick. Slow cycles can miss ticks. Delivery measures enqueue start through the successful claim response. It excludes worker execution. A failed operation stops the probe and remains a failure even if the main workload drains. The remote run used a separate build named `probe` to add the independent probe mode while the main job was running.

For the elephant case set `IOReadIOPSMax` on each storage service to 16,000 for the instance-store device. Verify the cgroup `io.max` file on each node. The limit covers block reads charged to the service. Cache hits do not consume that budget. Record client latency including transport and server work. The workload exercises the current queue. The immutable file experiments run separately.

The last command is a separate cold-cache repeat. During the post-ingest hold, sync the isolated data filesystem on each host and request `POSIX_FADV_DONTNEED` on each `shard-*/queue/qblk-*.dat` file. Keep the rest of the host cache intact. Verify the request finishes before `drain_start_ms`. Capture the storage service cgroup's `io.stat`, `io.max` and `io.pressure` before the drain and after the final acknowledgement as `{elephant,cold}-{prefill,post}-io{0,1,2,3}.log`. The first elephant snapshot started about one second into the drain. The cold repeat took its initial snapshot during the hold. Compare block reads across all four services separately from logical payload bytes. Block counters include all three replicas, filesystem readahead and unrelated service work.

Capture `/metrics` from every node before and after each suite in `<name>-{start,end}-n{0,1,2,3}.log`. The summary reports counter deltas for all server RPC traffic and WAL frame bytes. These include background activity, client traffic and other shards. They cannot isolate replication bandwidth or follower cold reads.

## Independent storage and scanner tests

For the [hybrid](../hybrid/README.md) and [overlap](../overlap/README.md) workloads run the compiled binaries on separate NVMe hosts with `GOMAXPROCS=4`, `GOMEMLIMIT=384MiB`, `TMPDIR` on XFS and a dedicated systemd cgroup per test with `MemoryMax=512M` and `MemorySwapMax=0`. Keep the hybrid phases in one cgroup and run each as a fresh process. Capture `memory.peak` and `memory.events` at the end. This limits accounted file cache as well as anonymous memory. Host activity can still affect latency.

```sh
mkdir -p "$TMPDIR/index"
for phase in forced build lookup update resume verify; do
  ./hybrid -dir "$TMPDIR/index" -phase "$phase" -items 100000000 -samples 100000 -window 32768
done
./overlap -n 100000000 -segments 128 -probes 100000 -forced "$TMPDIR/index/forced.bin"
for k in 128 0 1; do
  ./overlap -schedule -n 5000000 -segments "$k" -probes 100000
done
GC_JOBS=5000000 MIXED_JOBS=5000000 REPLAY_JOBS=5000000 ./payload -test.v -test.timeout=15m -test.run='^Test(Relocation|Replay|Mixed)$'
```

Use the [scanner guide](../acquire/scanner/README.md) for the separate three-node constraint cluster and the [WAL guide](../wal/README.md) for single-host sensitivity. The scanner uses real network links with synthetic reservations. The WAL test uses native syncs and independent streams on a single NVMe.

## Analyze a saved run

Run the following with Python 3.10 or later. It reads the raw logs and regenerates the seven CSVs and text summary. The original profiles and logs stay intact.

```sh
RUN_DIR=benchmarks/2026-12-19/144949_fba90a285_phase0-linux
python3 benchmarks/phase0/linux/summarize.py "$RUN_DIR" > "$RUN_DIR/SUMMARY.txt"
```

| File | Contents |
| --- | --- |
| `queue.csv` | One row per workload. Errors and violations refer to the main drain. Inspect `failed_probe_streams` and `probe_failures` separately. |
| `probes.csv` | Every successful tenant cycle with its source file, worker, start time and latency in µs. For cron and warm elephant, drain start is inferred from the deadline and reported ingest duration. Gaps include missed ticks and the stopped cron probe. |
| `io.csv` | Cumulative block counters by device, node and Unix timestamp. Difference successive readings on the same node and device. The numbered samples can extend past the drain. |
| `wal.csv` | Standalone WAL experiments. Filter `scope=WALSWEEP` for whole trials or `scope=STRIPE` for individual files. Summing both double counts writes. |
| `indexes.csv` | Hybrid and Pebble timings, write volume, debt and lookup samples. Use `run=lookup` for the first hybrid reopen. The update process repeats the probes. |
| `payload.csv` | Placement, cancellation during relocation and offline replay. Each row contains fields for one experiment. |
| `scanner.csv` | All six trials with frames per group, reservation rates, decision latency and launch delay. |

Empty fields indicate an unmeasured or inapplicable value. `run.log` records the checkout, local Go version and binary hashes. `n*.cmd` records server launches. Each workload has raw node metrics, CPU and mutex profiles and combined text reports. CPU profiles cover five seconds per node. Mutex snapshots accumulate since process startup. Repeat isolated timing measurements before selecting production settings.

## Matched production verification

Use the same load generator and binaries for both builds.  Change only the server binary.  Start each suite with empty data directories, wait for nine replicas and three primaries of each kind per node and complete the 8,192-job smoke check.  The [December 20 driver](../../2026-12-20/000419_9e6ffbd3e_phase05-rf3/driver) records the sequence and command lines.  It assumes five prepared hosts and does not provision or terminate them.

1. Run KV Flat, KV Mixed, Run with Idem, Exec, Run without Idem and Run Mixed in that order.  Capture the full command and an interior interval for each workload.  Follow with [directory writes and range reads](../kv/dirs/README.md) and [concurrent list removals](../kv/rf3/README.md).
2. Start a fresh cluster for each 5M-job cron storm.  Run the unrelated tenant probe until the drain ends, even if the service rejects requests.  Delay claiming until 15 seconds after the common deadline.
3. Start a fresh cluster for each [partial drain](partial/README.md).  Sample the four processes at each live count.  After the last hold, wait 30 seconds and sample again.  Run [confirmed and provisional expiry](expiry/README.md) on the idle cluster.

From the statestore directory, regenerate the tables and interval profiles with a native Go toolchain.  The argument is the dated directory containing the suite directories.

```sh
python3 -B -m unittest discover -s benchmarks/phase0/linux
python3 -B benchmarks/phase0/linux/verify.py benchmarks/2026-12-20/000419_9e6ffbd3e_phase05-rf3 --profiles
```

The analyzer reads node times and matches the monitor samples to each server interval.  It checks RF3 at convergence, rejects negative counter deltas and checks each heap sample against the client hold timestamps.  An incomplete suite can still have valid individual intervals.  Check for a successful client summary, end convergence and the expected number of rows before using results.  The extra workloads include prefill and verification in the server interval.  Client timing excludes those operations.

- `sweep.csv` and `client.csv` contain workload rates, client latency and server counters.  With `--profiles`, the analyzer also writes per-stripe deltas, mutex profile differences and CPU sample reports.  Mutex delay sums time across waiters.  CPU profiles are short samples.
- `telemetry.csv` contains sampled exclusive lock maxima, sampled pending peer ages, and completed peer wait histogram deltas.  Blank fields mean the measurement was unavailable.  Peer waits can overlap.  The histogram p99 uses linear interpolation.
- `replication.csv` covers the measured server intervals.  `full_replication.csv` covers the entire command including warmup and client shutdown for the six soaks, and ingest through drain for cron.
- `probes.csv` partitions unrelated requests by client wall time.  Percentiles include successful requests.  Rejections have separate counts.
- `memory.csv` separates heap before and after two forced collections from process RSS.  `extras.csv` includes directory rates, list progress, validation and lease recovery results.  The raw logs record errors and individual lease timestamps.
- `floors.csv` applies the six non-queue templates from [floor.json](../baseline/floor.json) to the matching soaks.  Use `server.csv` for per-operation histogram p99 and `statuses.csv` for server responses.  The same rejection can appear under the operation and the rejection reason.  Count it once.  A server response such as a bulk upgrade or conflict does not necessarily fail the client request.  The 5M cron storm and the 300-second full-throttle queue workload exercise different paths.
- `peer_errors.csv` breaks down nonzero replication batch errors by node and reason.  `--profiles` also merges the four in-use heap profiles at each partial-drain hold.
