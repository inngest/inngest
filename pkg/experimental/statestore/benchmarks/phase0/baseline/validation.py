"""Summarize paired Linux captures, including unrelated tenant probes."""
from collections import Counter
from pathlib import Path
import json
import math
import re
import sys

from stripes import report
from sweep import CLIENTS, NODES, measure, required, server, summary, write_csv


def counters(path):
    result = Counter()
    for node in NODES:
        result.update(json.loads((path / (node + ".json")).read_text()))
    return result


def probe_rows(path, k):
    queue = (path / "queue.log").read_text()
    probes = (path / "probe.log").read_text()
    enq = int(required(r"tag=(\d+)", queue)) // 1000000
    due = int(required(r"due_ms=(\d+)", queue))
    finish = enq + round(float(required(r"enq_s=([\d.]+)", queue)) * 1000)
    drain = int(required(r"drain_start_ms=(\d+)", queue))
    duration = re.search(r"drain_s=([\d.]+)", queue)
    end = drain + round(float(duration[1]) * 1000) if duration else math.inf
    windows = [("ingest", enq, finish), ("hold", finish, max(finish, due)),
               ("promotion" if due > finish else "eviction", max(finish, due), drain),
               ("drain", drain, end)]
    ok = [(int(ms), int(a), int(b), int(c)) for ms, a, b, c in re.findall(
        r"^probe_ms=(\d+) .*?enqueue_us=(\d+) delivery_us=(\d+) cycle_us=(\d+)", probes, re.M)]
    refused = list(map(int, re.findall(r"^reject_ms=(\d+)", probes, re.M)))
    status = re.search(r"^Errors=(\d+) VIOL=(\d+)$", probes, re.M)
    if not ok or not status or int(status[1]) != len(refused) or int(status[2]):
        raise ValueError(f"incomplete probe run at {path}")
    for phase, start, stop in [*windows, ("all", 0, math.inf)]:
        if start == stop:
            continue
        rows = [r for r in ok if start <= r[0] < stop]
        failures = [ms for ms in refused if start <= ms < stop]
        if phase == "drain" and not duration:
            phase = "aborted_drain"
        row = dict(k=k, phase=phase, successes=len(rows), rejected=len(failures),
                   first_rejection_from_due_ms=min(failures)-due if failures else None)
        for i, name in enumerate(["enqueue", "delivery", "cycle"], 1):
            row[name+"_p99_ms"] = (sorted(r[i] for r in rows)[math.ceil(len(rows)*.99)-1] / 1000
                                   if rows else None)
        yield row


def cold_rows(path, phases):
    payload = int(required(r"jobs=(\d+)", (path / "queue.log").read_text())) * 1229
    for phase in [*phases, "lifecycle"]:
        if phase == "lifecycle":
            a, b = "ingest_start", "drain_end"
        else:
            a, b = phase+"_start", phase+"_end"
        before, after = counters(path / a), counters(path / b)
        after.subtract(before)
        if min(after.values()) < 0:
            raise ValueError(f"counter reset during {phase}")
        secs = sum(float((path / b / (n+".time")).read_text()) -
                   float((path / a / (n+".time")).read_text()) for n in NODES) / len(NODES)
        stripes = list(report(path/a, path/b, int(path.name[1:])))
        wal_bytes = sum(s["disk_bytes"] for s in stripes)
        io = Counter()
        if phase != "promotion":
            for i in range(len(NODES)):
                raw = [(path / f"{name}-io{i}.log").read_text() for name in (a, b)]
                secs_io = float(raw[1].splitlines()[0]) - float(raw[0].splitlines()[0])
                for field in ["rbytes", "wbytes", "rios", "wios"]:
                    lo, hi = (sum(int(n) for n in re.findall(r"\b"+field+r"=(\d+)", x))
                              for x in raw)
                    if hi < lo or secs_io <= 0:
                        raise ValueError(f"invalid {field} interval")
                    io[field] += hi - lo
                    if field == "rios":
                        io["max_node_read_iops"] = max(io["max_node_read_iops"],
                                                        round((hi-lo)/secs_io))
        yield dict(phase=phase, seconds=round(secs, 3), **after, **io,
                   wal_bytes=wal_bytes, wal_wa_per_replica=round(wal_bytes/(3*payload), 5),
                   replica_MB_s=round((after["repl_in"]+after["repl_out"])/1e6/secs, 2),
                   cold_ra=round(after["claim_read_bytes"]/payload, 5),
                   cold_wa_per_replica=round(after["cold_written"]/(3*payload), 5),
                   sst_bytes_per_replica_job=round(after["schedule_table_bytes"]*1229/(3*payload), 2))


def analyze(root):
    rows, probes, windows = [], [], []
    for path in sorted(root.glob("k[0-9]*")):
        k = int(path.name[1:])
        if not (path / "ctl-end.log").exists():
            raise ValueError(f"missing end status in {path}")
        status = json.loads((path / "ctl-end.log").read_text())
        if not status["ok"] or status["status"]["rf"] != 3 or status["status"]["under_replicated"]:
            raise ValueError(f"incomplete RF3 trial at {path}")
        for phase in CLIENTS:
            if not (path / (phase+".log")).exists():
                continue
            rows.append(measure(path, k, phase))
            for a, b in [("before", "start"), ("start", "end"), ("end", "after")]:
                windows.append(dict(k=k, phase=phase, interval=a+"_"+b,
                                    **server(path/(phase+"_"+a), path/(phase+"_"+b))))
        if (path / "queue.log").exists():
            phases = ["ingest", "drain"]
            if (path / "promotion_start").exists():
                phases.insert(1, "promotion")
            rows.extend(measure(path, k, p) for p in phases)
            probes.extend(probe_rows(path, k))
            if (path / "ingest_start/n0.json").exists():
                write_csv(path / "cold.csv", list(cold_rows(path, phases)))
    if probes:
        write_csv(root / "probes.csv", probes)
    if windows:
        write_csv(root / "windows.csv", windows)
    write_csv(root / "sweep.csv", rows)
    (root / "SUMMARY.txt").write_text(summary(rows))
    print(summary(rows))


if __name__ == "__main__":
    for arg in sys.argv[1:]:
        analyze(Path(arg))
