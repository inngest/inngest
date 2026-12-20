"""Summarize the Linux microbenchmarks separately from the RF3 queue runs."""

from pathlib import Path
import csv
import math
import re
import statistics
import sys


def fields(line):
    return dict(token.split("=", 1) for token in line.split() if "=" in token)


def rows(root, name, prefix):
    return [fields(line) for line in (root / (name + ".log")).read_text().splitlines()
            if line.startswith(prefix)]


def totals(root, prefix):
    values = {}
    for i in range(4):
        source = (root / f"{prefix}-n{i}.log").read_text().splitlines()
        for line in source:
            for key in ("rpc_received_bytes_total", "rpc_sent_bytes_total", "wal_bytes_written_bytes_total"):
                if line.startswith("inngest_statestore_" + key + "{"):
                    if key.startswith("wal"):
                        key += "_" + re.search('kind="([^"]+)"', line).group(1)
                    values[key] = values.get(key, 0) + int(float(line.split()[1]))
    return values


def queue_run(root, label, tables):
    name = root / (label + ".log")
    data = name.read_text().splitlines()
    print(f"\n=== {label} on the current replicated queue ===")
    for line in data:
        if not line.startswith("enqueued="):
            print(line)
    if not data or "Errors=0 VIOL=0" not in data[-1]:
        raise ValueError("missing successful queue drain for " + label)
    setup = fields(data[0])
    stats = fields(data[-1])
    if setup["jobs"] != stats["acked"]:
        raise ValueError("wrong item count")
    ingest = rows(root, label, "enq_s=")[0]
    result = {"workload": label, **setup, "enqueue_jobs_s": ingest["jobs_per_s"],
              "retries": ingest["retries"], "enq_s": ingest["enq_s"], **stats}
    result["drain_jobs_s"] = result.pop("jobs_per_s")
    tables["queue"].append(result)
    a, b = totals(root, label + "-start"), totals(root, label + "-end")
    if len(a) != 4 or a.keys() != b.keys() or any(a[k] > b[k] for k in a):
        raise ValueError("incomplete or reset server counters")
    for k in sorted(a):
        print(f"{k}={b[k]-a[k]}")
        result[k] = b[k]-a[k]
    if label in ("elephant", "cold"):
        read_bytes = read_ops = 0
        for i in range(4):
            paths = list(root.glob(f"{label}[0-9]*-io{i}.log"))
            paths.extend(root / f"{label}-{stage}-io{i}.log" for stage in ("prefill", "post"))
            snapshots = {}
            for path in paths:
                raw = path.read_text().splitlines()
                cap = next((line for line in raw if "riops=16000" in line), "")
                if "-prefill-" in path.name and not cap:
                    raise ValueError(f"missing IOPS cap in {path}")
                device = cap.split()[0] if cap else None
                counters = [line for line in raw if "rbytes=" in line and
                            (device is None or line.split()[0] == device)]
                if len(counters) != 1:
                    raise ValueError(f"ambiguous device in {path}")
                point = {"workload": label, "node": i, "unix_s": raw[0], "source": path.name,
                         "device": counters[0].split()[0], "riops": fields(cap).get("riops", ""),
                         **fields(counters[0])}
                snapshots[path.name] = point
                tables["io"].append(point)
            pre, post = (snapshots[f"{label}-{stage}-io{i}.log"] for stage in ("prefill", "post"))
            if pre["device"] != post["device"] or any(int(pre[k]) > int(post[k]) for k in ("rbytes", "rios")):
                raise ValueError("changed device or reset read counters")
            read_bytes += int(post["rbytes"]) - int(pre["rbytes"])
            read_ops += int(post["rios"]) - int(pre["rios"])
        print(f"service_block_reads={read_ops} service_read_bytes={read_bytes} across all replicas")
        result.update(service_block_reads=read_ops, service_read_bytes=read_bytes)
    sources = sorted(root.glob(label + "-probe*.log"))
    if not sources:
        raise ValueError("missing tenant probe for " + label)
    failures = []
    for source in sources:
        lines = source.read_text().strip().splitlines()
        if not lines or lines[-1] != "Errors=0 VIOL=0":
            failures.append(source.name + " " + (lines[-1] if lines else "empty"))
            print("FAILED probe stream", failures[-1])
    result.update(probe_streams=len(sources), failed_probe_streams=len(failures),
                  probe_failures=" | ".join(failures))
    print("Probe latency includes successful samples only.")
    delay = max(0, -int(ingest["until_due_ms"]))
    start = int(setup["due_ms"]) + delay
    marker = rows(root, label, "drain_start_ms=")
    if marker:
        start = int(marker[0]["drain_start_ms"])
    end = start + 1000 * float(stats["drain_s"])
    result["drain_start_ms"] = start
    probes = [{"workload": label, "source": source.name, **r}
              for source in sources for r in rows(root, source.stem, "probe_ms=")]
    for window, low, high in [("before", 0, start), ("drain", start, end), ("after", end, math.inf)]:
        vals = [r for r in probes if low <= int(r["probe_ms"]) < high]
        if not vals:
            continue
        for r in vals:
            r.update(window=window, since_drain_ms=int(r["probe_ms"]) - start)
        tables["probes"].extend(vals)
        result[window + "_n"] = len(vals)
        print("probe_window=%s n=%d" % (window, len(vals)), end="")
        for key in ("enqueue_us", "delivery_us", "cycle_us"):
            v = sorted(int(r[key]) for r in vals)
            p99 = v[math.ceil(len(v)*.99)-1]
            result[f"{window}_{key}_p99"] = p99
            print(f" {key}_p99={p99}", end="")
        print()


def main(root):
    tables = {key: [] for key in ("queue", "probes", "io", "wal", "indexes", "scanner", "payload")}
    print("=== Phase 0 on four i8g.4xlarge and one c8g.8xlarge Spot instances ===")
    print("Network counters include all storage RPCs. WAL counts cover all replicas.")
    print("Separate cold storage experiments used individual NVMe hosts. Timing windows overlap.")
    for name in ("cron", "elephant", "cold"):
        queue_run(root, name, tables)
    print("\n=== Scanner on three constraint servers, 32 reservations per group ===")
    data = (root / "scanner.log").read_text()
    assert data.strip().endswith("PASS")
    for mode in ("concurrent", "batch"):
        samples = [line.split() for line in data.splitlines() if line.startswith("SCANNER " + mode + " ")]
        assert len(samples) == 3
        keys = ("mode", "trial", "frames_per_group", "grants_s", "p50_us", "p99_us",
                "launch_p99_us", "batched")
        for sample in samples:
            tables["scanner"].append(dict(zip(keys, sample[1:], strict=True)))
        print(mode, "frames/group, grants/s, p50_us, p99_us (medians)",
              *(statistics.median(float(r[j]) for r in samples) for j in range(3, 7)))
    print("\n=== Queue placement, relocation and replay ===")
    data = (root / "payload.log").read_text()
    assert data.strip().endswith("PASS")
    for line in data.splitlines():
        if any(k in line for k in ("gc_jobs=", "replay_jobs=", "mixed_jobs=")):
            tables["payload"].append(fields(line))
            print(line.strip())
    for name in ("schedule_sst1", "schedule_sst128", "schedule_batch512", "point_sst128", "hybrid"):
        print("\n===", name, "with MemoryMax=512M ===")
        lines = (root / (name + ".log")).read_text().splitlines()
        assert "oom_kill 0" in lines and "oom 0" in lines
        if name != "hybrid":
            assert any(line.startswith("verified_rows=") and line.endswith("errors=0") for line in lines)
        else:
            assert any(line.startswith("verified=100000000") and "overlay=false" in line for line in lines)
        run = name
        for line in lines:
            if line.startswith("run="):
                run = fields(line)["run"]
            elif line.startswith("window_bytes="):
                tables["indexes"][-1].update(fields(line))
            elif line.startswith(("phase=", "probe_", "open_ms=", "reopen_delta_ms=", "verified")):
                tables["indexes"].append({"workload": name, "run": run, **fields(line)})
            if line.startswith(("run=", "phase=", "window_bytes=", "open_ms=", "reopen_delta_ms=",
                                "verified", "probe_", "oom", "max ")) or line.isdecimal():
                print(line)
    for path in sorted(root.glob("wal-node*.log")):
        print("\n=== Standalone WAL sensitivity", path.name, "===")
        for line in path.read_text().splitlines():
            if line.startswith(("PREFLIGHT", "WALSWEEP")):
                print(line)
            if line.startswith(("WALSWEEP ", "STRIPE ")):
                tables["wal"].append({"source": path.name, "scope": line.split()[0], **fields(line)})
    tables["io"].sort(key=lambda r: float(r["unix_s"]))
    tables["probes"].sort(key=lambda r: int(r["probe_ms"]))
    for name, data in tables.items():
        columns = dict.fromkeys(key for row in data for key in row)
        with (root / (name + ".csv")).open("w", newline="") as out:
            writer = csv.DictWriter(out, fieldnames=list(columns))
            writer.writeheader()
            writer.writerows(data)


if __name__ == "__main__":
    main(Path(sys.argv[1]))
