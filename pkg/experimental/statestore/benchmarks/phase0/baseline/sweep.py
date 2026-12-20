"""Report RF3 stripe trials from client logs and matching server captures."""

import argparse
from collections import Counter
import csv
import json
from pathlib import Path
import re
import subprocess

from baseline import NODES, mutex_delta, p99_ms, required
from stripes import parse, report, upper_bound

CLIENTS = {
    "paced": ("runs/s", "Create"),
    "run_idem": ("runs/s", "Create"),
    "run_only": ("runs/s", "Create"),
    "kv": ("ops/s", "KVSet"),
    "exec": ("workflows/s", "E2EStepLoop"),
}


def client(path, phase):
    log = (path / (phase + ".log" if phase in CLIENTS else "queue.log")).read_text()
    aborted = phase in ("ingest", "promotion", "drain") and re.search(
        r"^queue \d+ claim after \d+: .*arena capacity exhausted\s*\Z", log, re.M)
    if aborted:
        result = dict(errors=int(phase == "drain"), violations=None, retries=None,
                      p50_ms=None, p99_ms=None)
        if phase == "drain":
            return dict(**result, rate=None, unit="jobs/s", latency="Claim")
    else:
        result = dict(errors=int(required(r"Errors=(\d+)", log)),
                  violations=int(required(r"VIOL=(\d+)\s*\Z", log)),
                  retries=None, p50_ms=None, p99_ms=None)
    if phase in CLIENTS:
        unit, op = CLIENTS[phase]
        values = required(r"^\s*" + op + r":\s+(.+)$", log).split(" / ")
        result.update(rate=float(required(r"^Throughput: " + unit + r"=([\d.]+)", log)),
                      unit=unit, latency=op, p50_ms=float(values[0]), p99_ms=float(values[2]))
    else:
        if not aborted and required(r"^acked=(\d+)", log) != required(r"\bjobs=(\d+)", log):
            raise ValueError("incomplete drain")
        if phase == "promotion":
            result.update(rate=None, unit="", latency="")
        elif phase == "ingest":
            result.update(rate=float(required(r"^enq_s=\S+ jobs_per_s=([\d.]+)", log)),
                          unit="jobs/s", latency="", retries=int(required(r"retries=(\d+)", log)))
        else:
            result.update(rate=float(required(r"^acked=.*jobs_per_s=([\d.]+)", log)),
                          unit="jobs/s", latency="Claim",
                          p50_ms=int(required(r"claim_p50_us=(\d+)", log))/1000,
                          p99_ms=int(required(r"claim_p99_us=(\d+)", log))/1000)
    return result


def sample(path):
    data, quorum = Counter(), Counter()
    log = path.read_text()
    data["cpu"] = float(required(r"^process_cpu_seconds_total (\S+)", log))
    for line in log.splitlines():
        if line.startswith("inngest_statestore_controller_actions_total{") and 'result="ok"' in line:
            action = required(r'action="([^"]+)"', line)
            if action in ("rebalance_replica", "rebalance_primary"):
                data[action] += int(float(line.split()[-1]))
        if line.startswith("inngest_statestore_ops_total{") and 'status="timeout"' in line:
            data["timeouts"] += int(float(line.split()[-1]))
        if not line.startswith("inngest_statestore_quorum_commit_duration_microseconds_bucket{"):
            continue
        labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
        n = int(float(line.split()[-1]))
        if labels["result"] == "ok":
            quorum[float(labels["le"])] += n
        elif labels["le"] == "+Inf":
            data["err"] += n
    for stripe in parse(path)[1].values():
        data.update({k: v for k, v in stripe.items() if isinstance(k, float)})
    return data, quorum


def server(start, end):
    cores = sync_rate = cpu_seconds = 0
    counts, quorum = Counter(), Counter()
    for node in NODES:
        a, b = (float((d / f"{node}.time").read_text()) for d in (start, end))
        (before, qa), (after, qb) = (sample(d / f"{node}.prom") for d in (start, end))
        after.subtract(before)
        qb.subtract(qa)
        if b <= a or min(after.values()) < 0 or any(n < 0 for n in qb.values()):
            raise ValueError(f"invalid interval for {node}")
        cpu = after.pop("cpu")
        cpu_seconds += cpu
        cores += cpu / (b-a)
        sync_rate += sum(n for k, n in after.items() if isinstance(k, float)) / (b-a)
        counts.update(after)
        quorum.update(qb)
    syncs = {k: n for k, n in counts.items() if isinstance(k, float)}
    return dict(cores=round(cores, 2), cpu_s=round(cpu_seconds, 3), syncs_s=round(sync_rate),
                sync_p50_upper_us=upper_bound(syncs, 50),
                sync_p99_upper_us=upper_bound(syncs, 99),
                quorum_p99_est_ms=p99_ms(quorum) if quorum[float("inf")] else None, quorum_ok=quorum[float("inf")],
                quorum_err=counts["err"], timeouts=counts["timeouts"],
                rebalance_replica=counts["rebalance_replica"],
                rebalance_primary=counts["rebalance_primary"])


def write_csv(path, rows):
    with path.open("w", newline="") as f:
        writer = csv.DictWriter(f, fieldnames=rows[0].keys())
        writer.writeheader()
        writer.writerows(rows)


def profiles(start, end, dest):
    mutex_delta(start, end, dest, top_args=("-unit=ms", "-nodefraction=0", "-nodecount=0"))
    cpus = [start / f"{n}_cpu.pprof" for n in NODES]
    if any(p.exists() for p in cpus):
        with (dest / "cpu.txt").open("w") as f:
            subprocess.run(["go", "tool", "pprof", "-top", "-cum", *cpus], check=True, stdout=f)
    for line in (dest / "mutex.txt").read_text().splitlines():
        if line.endswith("wal.(*WAL).appendStaged"):
            fields = line.split()
            return dict(append_delay_ms=float(fields[3].removesuffix("ms")),
                        append_pct=float(fields[4].rstrip("%")))
    return dict(append_delay_ms=None, append_pct=None)


def measure(path, k, phase):
    start, end = (path / f"{phase}_{t}" for t in ("start", "end"))
    dest = path / phase
    dest.mkdir(exist_ok=True)
    rows = list(report(start, end, k))
    write_csv(dest / "stripes.csv", rows)
    records = sum(r["records"] for r in rows)
    batches = sum(r["batches"] for r in rows)
    raw = sum(r["raw_bytes"] for r in rows)
    disk = sum(r["disk_bytes"] for r in rows)
    result = dict(k=k, phase=phase, **client(path, phase), **server(start, end),
                  records=records, batches=batches, records_batch=round(records/batches, 2),
                  raw_bytes_batch=round(raw/batches), raw_disk=round(raw/disk, 3),
                  active_stripes=sum(bool(r["records"]) for r in rows),
                  max_stripe_share_pct=round(100*max(r["records"] for r in rows)/records, 2))
    result.update(profiles(start, end, dest))
    result["wal_records_per_cpu_s"] = round(records/result["cpu_s"])
    delay = result["append_delay_ms"]
    result["append_delay_us_per_record"] = round(1000*delay/records, 3) if delay is not None else None
    return result


def summary(rows):
    lines = [
        "Phase 0.5.1    Linux arm64    RF3    12 shards per engine    WAL delay 1 ms",
        "Rates are client measurements. Server counters cover each start to end interval.",
        "Run and paced use runs/s, KV uses ops/s, exec uses workflows/s and Queue uses jobs/s.",
        "The p99 column covers Create, KVSet, E2EStepLoop or Claim. Sync reports a bucket ceiling.",
        "Moves count successful controller actions. Append is cumulative mutex delay share.",
        "",
        " K  Workload        Rate/s  p50 ms  p99 ms  Batch  Raw/disk  Sync us  Append %  Moves  Quorum err  Errors  VIOL",
    ]
    def fmt(v, digits=2):
        return "-" if v is None else f"{v:.{digits}f}"
    for r in rows:
        moves = r["rebalance_replica"] + r["rebalance_primary"]
        rate = "-" if r["rate"] is None else f"{r['rate']:,.1f}"
        violations = "-" if r["violations"] is None else r["violations"]
        lines.append(f"{r['k']:2}  {r['phase']:10}  {rate:>10}  {fmt(r['p50_ms']):>6}  "
                     f"{fmt(r['p99_ms']):>6}  {r['records_batch']:5.1f}  {r['raw_disk']:8.3f}  "
                     f"{fmt(r['sync_p99_upper_us'], 0):>7}  {fmt(r['append_pct']):>8}  "
                     f"{moves:5}  {r['quorum_err']:10}  {r['errors']:6}  {violations:>4}")
    return "\n".join(lines) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("path", type=Path)
    parser.add_argument("--stripes", nargs="+", type=int, default=[1, 2, 4, 8, 16])
    args = parser.parse_args()
    results = []
    for k in args.stripes:
        path = args.path / f"k{k}"
        status = json.loads((path / "ctl-end.log").read_text())
        if not status["ok"] or status["status"]["rf"] != 3 or status["status"]["under_replicated"]:
            raise ValueError(f"incomplete RF3 run in {path}")
        for phase in (*CLIENTS, "ingest", "promotion", "drain"):
            if phase == "promotion" and not (path / "promotion_start").exists():
                continue
            if phase == "paced" and not (path / "paced.log").exists():
                continue
            row = measure(path, k, phase)
            results.append(row)
            print(k, phase, row["rate"], row["p99_ms"], row["append_pct"], flush=True)
    write_csv(args.path / "sweep.csv", results)
    (args.path / "SUMMARY.txt").write_text(summary(results))


if __name__ == "__main__":
    main()
