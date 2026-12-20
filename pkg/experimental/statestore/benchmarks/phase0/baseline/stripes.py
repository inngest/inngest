"""Summarize two synchronized node captures for one phase of a striped WAL run."""

import argparse
from collections import Counter
import csv
import math
from pathlib import Path
import re

from baseline import NODES, capture, mutex_delta


def parse(path):
    started = None
    stripes = {}
    for line in path.read_text().splitlines():
        if line.startswith("process_start_time_seconds "):
            started = float(line.split()[1])
        if not line.startswith("inngest_statestore_wal_stripe_"):
            continue
        name, labels = line.split("{", 1)
        key = name.removeprefix("inngest_statestore_wal_stripe_")
        tags = dict(re.findall(r'(\w+)="([^"]*)"', labels))
        counters = stripes.setdefault(int(tags["stripe"]), Counter())
        value = int(float(line.split()[1]))
        if key == "fsync_total":
            counters[float(tags["upper_us"])] += value
        elif key.endswith("_total") or key == "halted":
            counters[key] += value
    if started is None or not stripes:
        raise ValueError(f"missing process or stripe metrics in {path}")
    return started, stripes


def upper_bound(counts, pct):
    total = sum(counts.values())
    if total:
        n = 0
        for upper, value in sorted(counts.items()):
            n += value
            if n >= math.ceil(total * pct / 100):
                return upper
    return None


def report(start, end, k):
    for node in NODES:
        (a, before), (b, after) = (parse(path / f"{node}.prom") for path in (start, end))
        if a != b:
            raise ValueError(f"{node} restarted during capture")
        if set(before) != set(after) or set(before) != set(range(k)):
            raise ValueError(f"{node} has incomplete samples for {k} stripes")
        for i in range(k):
            if before[i]["halted"] or after[i]["halted"]:
                raise ValueError(f"{node} stripe {i} halted")
            delta = after[i].copy()
            delta.subtract(before[i])
            if any(v < 0 for v in delta.values()):
                raise ValueError(f"{node} stripe {i} counter reset")
            counts = {key: n for key, n in delta.items() if isinstance(key, float)}
            batches = delta["batches_total"]
            records = delta["records_total"]
            raw, disk = delta["raw_bytes_total"], delta["disk_bytes_total"]
            yield dict(node=node, stripe=i, records=records, batches=batches,
                       raw_bytes=raw, disk_bytes=disk,
                       records_per_batch=records/batches if batches else None,
                       raw_bytes_per_batch=raw/batches if batches else None,
                       raw_disk=raw/disk if disk else None, syncs=sum(counts.values()),
                       sync_p50_upper_us=upper_bound(counts, 50),
                       sync_p99_upper_us=upper_bound(counts, 99))


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("path", type=Path)
    ap.add_argument("--nodes", nargs=len(NODES))
    ap.add_argument("--start", type=Path)
    ap.add_argument("--end", type=Path)
    ap.add_argument("--stripes", type=int)
    args = ap.parse_args()
    if args.nodes:
        if len(set(args.nodes)) != len(NODES) or any((args.start, args.end, args.stripes)):
            ap.error("supply four distinct HTTP addresses for capture")
        capture(args.path, args.nodes)
        return
    if not (args.start and args.end and args.stripes) or args.start.resolve() == args.end.resolve():
        ap.error("supply different --start and --end directories and --stripes")
    rows = list(report(args.start, args.end, args.stripes))
    args.path.mkdir(parents=True)
    mutex_delta(args.start, args.end, args.path)
    with (args.path / "stripes.csv").open("w", newline="") as out:
        writer = csv.DictWriter(out, fieldnames=list(rows[0]))
        writer.writeheader()
        writer.writerows(rows)


if __name__ == "__main__":
    main()
