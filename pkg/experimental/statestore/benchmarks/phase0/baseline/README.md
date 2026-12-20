# Phase 0.1 regression check

Run the commands below from `pkg/experimental/statestore`. Python 3 and the Go toolchain are required. The two source directories in `floor.json` hold the archived 4-node RF3 measurements. The code at `fba90a285` is the starting point for new experiments. The queue numbers come from `c856a5a2f` and the other six suites from `e6eba509b`.

## Reproduce the floor

```sh
python3 benchmarks/phase0/baseline/baseline.py --historical benchmarks/2026-12-19
python3 -B -m unittest discover -s benchmarks/phase0/baseline -v
```

The tool checks each final workload window against the unrounded log rates, the p99 limits from the archived server histogram summaries, and the client create and cold-load limits. The end-to-end check requires all 13 baseline operations and tests all observed operations against the strict 10 ms ceiling. It reports non-OK statuses, rejects server errors, workload errors, violations and queue overlay budget rejections, and fails on missing input or process restarts. Throughput peaks, CPU and bandwidth are diagnostic only. Use the hardware and workloads in the archived README when comparing results.

The queue overlay budget check reads the rejection **reason**. In `cluster/metrics.go`, the RPC status `overlay_full` also covers arena memory and other admission limits. The archived t35–t275 interval contains 93 arena rejections and one invalid unclaim. The plan classifies 24 historical ack errors as cancellation races. That classification applies only to the pinned archive log digest. For new runs, an ack error counts as a failure unless the benchmark reports a matching `ack_cancel_races=N` field in the final `Errors:` line. Only report cancellations verified by the workload.

## Capture a suite

Use the existing workload command in place of the arguments after `--command`. Supply four distinct storage HTTP base URLs with metrics and mutex profiling enabled. Use an empty timestamped output directory under `benchmarks/YYYY-MM-DD`. Reuse the same directory for each of the seven unique suite names in `floor.json`. The wrapper runs the supplied command once and does not provision nodes.

```sh
runner=benchmarks/phase0/baseline/baseline.py
out=benchmarks/$(date +%F)/$(date +%H%M%S)_$(git rev-parse --short HEAD)_all-engines
python3 "$runner" "$out" --suite 02_run_only_1k_w1024 \
    --nodes "$N0" "$N1" "$N2" "$N3" --command "$@"
```

Run this from a shell script with the workload program and its arguments in `"$@"`. Start and end captures run concurrently across nodes and bracket the entire command. Include any warmup in both control and candidate runs. The original queue archive only has metrics for t35–t275, so rerun the control for matched full-window comparisons.

Each suite produces `<suite>.log`, `<suite>_start/` and `<suite>_end/`. The end directory contains the original snapshots, a separate `nN_mutex_delta.pprof` per node from `go tool pprof -base`, and the aggregate cumulative view in `mutex.txt`. Cumulative rows can overlap. Never add caller and callee percentages.

After the full run, check all seven suites with one command. A nonzero exit indicates missing evidence, a failed command, or a regression.

```sh
python3 "$runner" "$out" > "$out/SUMMARY.txt"
```

## Phase 0.5.1 interval captures

Use separate directories for each stripe count. In a fresh directory per workload, collect the first snapshot before starting writes. Collect the second snapshot at the end of the interval. Use the same node order throughout the run.

```sh
tool=benchmarks/phase0/baseline/stripes.py
python3 "$tool" "$run/ingest_start" --nodes "$N0" "$N1" "$N2" "$N3"
# run the workload between the two captures.
python3 "$tool" "$run/ingest_end" --nodes "$N0" "$N1" "$N2" "$N3"
python3 "$tool" "$run/ingest" --start "$run/ingest_start" --end "$run/ingest_end" --stripes 4
```

Repeat for promotion, drain and steady state. The report rejects a changed process start time, a missing stripe, a halted stripe or decreasing counters. It writes per-node mutex deltas, an aggregate mutex profile in text, and one CSV row per node and stripe. Sync quantiles are the upper boundaries of noncumulative duration buckets, in microseconds. Each sync contributes once. Counter deltas reflect the metrics publishing cadence. Allow a reporting tick before the final scrape.

### Production RF3 sweep

Each trial uses its own `kN/` directory. Collect `run_idem`, `run_only`, `kv`, `exec` and `queue` client logs. For a fixed rate comparison include `paced.log`. Capture each workload in `<phase>_start/` and `<phase>_end/`. Split Queue into `ingest` and `drain` using the hold between them. Each capture needs the four Prometheus scrapes, Unix times in seconds in `n0.time` through `n3.time` and the four mutex profiles. CPU profiles in the start directory are optional. Save the final RF3 convergence check in `ctl-end.log`.

From the statestore package, summarize the three sets of trials from 2026-12-19 as follows.

```sh
d=benchmarks/2026-12-19/151944_fba90a285_phase051-linux
python3 -B benchmarks/phase0/baseline/sweep.py "$d"
python3 -B benchmarks/phase0/baseline/sweep.py "$d/balanced" --stripes 1 2 4 8
python3 -B benchmarks/phase0/baseline/sweep.py "$d/engine" --stripes 4
```

Each invocation writes `sweep.csv` under its input path, plus `stripes.csv`, per-process mutex differences and aggregate profile reports per phase. Compare the controller action counts before treating samples as steady state. `quorum_err` counts server observations across all engines and includes retries. Client errors and violations are separate columns. The quorum p99 estimate interpolates the successful commit histogram. Sync percentiles report the inclusive upper bound of the first bucket containing the percentile. CPU seconds include warmup and shutdown work within the capture. `wal_records_per_cpu_s` counts replicated records on all four hosts. `append_delay_us_per_record` divides sampled aggregate mutex delay attributed to `wal.(*WAL).appendStaged` by replicated records in that interval. Concurrent waiters can contribute overlapping delay. This statistic cannot measure lock hold time.

### Live validation

From the statestore package, set `results` to the dated validation directory.  Each workload directory contains one or more `kN` directories.  The paired snapshots must cover the same processes.

```sh
python3 -B benchmarks/phase0/baseline/validation.py "$results/sustained" "$results/cold" "$results/cold-elephant" "$results/cold-exact"
python3 -B benchmarks/phase0/baseline/replication.py "$results"
```

`probes.csv` counts successful cycles and rejected enqueues separately.  An aborted drain has no completed throughput or claim percentiles.  The immutable overlay also produces `k4/cold.csv` with per-replica writes, payload file reads and cgroup operations.  `replication.csv` reports successful proposals to remove or add in-sync replicas and all replication batch errors per engine.  Peer timeouts are a subset of peer errors.  A zero quorum error count alone cannot establish continuous full replication.
