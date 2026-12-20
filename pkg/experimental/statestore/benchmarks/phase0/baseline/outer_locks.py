"""Attribute interval mutex delay to the KV and Idem unlock sites in the RF3 sweep."""

import argparse
from collections import Counter, defaultdict
import csv
from pathlib import Path
import re
import subprocess
import sys

from baseline import NODES
from stripes import report

# the profiles include inlined unlocks.  the caller's file and line identify
# which mutex the holder released.  a method name alone also includes nested WAL calls.
KV = "kvstore/engine/overlay.go"
IDEM = "cluster/idem_shard.go"
STAGING = {KV: {326, 333, 395, 410}, IDEM: {1122, 1301}}
OTHER_QMU = {555, 622, 731, 753, 816}
LOG_CALL = {KV: {324, 393}, IDEM: {1110, 1292}}
ORDERED_LOG_CALL = {KV: {414, 423}, IDEM: {816}}
ORDERED_QMU = {418: "publish_qmu", 422: "serial_qmu",
               570: "other_qmu", 637: "other_qmu", 746: "other_qmu", 768: "other_qmu", 831: "other_qmu"}
ORDERED_FIELDS = ("publish_qmu", "serial_qmu", "other_qmu", "idem_read", "idem_write",
                  "stage_read", "fence_write", "nested_append", "inclusive", "all_append",
                  "publication_wait", "commit_wait")
WAL = "wal.(*WAL).appendStaged"
APP = "/experimental/statestore/"
SEQ = re.compile(r"^\s*(\d+):\s+0x[0-9a-f]+\s+(?:M=\d+\s+)?(.*)")
SAMPLE = re.compile(r"^\s*(-?\d+)\s+(-?\d+):\s*(.*)")
FRAME = re.compile(r"^(\S+)\s+(\S+):(\d+):\d+(?:\s|$)")


def samples(raw):
    header, rest = raw.split("\nLocations\n", 1)
    if "\ncontentions/count delay/nanoseconds\n" not in header + "\n":
        raise ValueError("expected mutex counts and delays in ns")
    locations = defaultdict(list)
    current = None
    for line in rest.split("\nMappings\n", 1)[0].splitlines():
        m = SEQ.match(line)
        if m:
            current = int(m[1])
            line = m[2]
        m = FRAME.match(line.strip())
        if m and current is not None:
            locations[current].append((m[1].split(APP)[-1], m[2].split(APP)[-1], int(m[3])))
    for line in header.splitlines():
        m = SAMPLE.match(line)
        if not m:
            continue
        events, delay = int(m[1]), int(m[2])
        if min(events, delay) < 0:
            raise ValueError("negative mutex delta, check capture order and process restart")
        frames = [frame for loc in m[3].split() for frame in locations[int(loc)]]
        yield events, delay, frames


def ordered_release(frames):
    release = None
    for name, file, line in frames:
        if name in {"sync.(*Mutex).Unlock", "internal/sync.(*Mutex).Unlock",
                    "sync.(*RWMutex).Unlock", "sync.(*RWMutex).RUnlock"}:
            release = name
            continue
        if release in {"sync.(*Mutex).Unlock", "internal/sync.(*Mutex).Unlock"} and file == KV:
            return ORDERED_QMU.get(line)
        if release == "sync.(*RWMutex).RUnlock":
            if file == IDEM and line == 814:
                return "idem_read"
            if file == "shard/runtime_stage.go":
                return "stage_read"
        if release == "sync.(*RWMutex).Unlock":
            if file == "cluster/idem_shard_adapter.go" and line in {62, 86, 92}:
                return "idem_write"
            if file == "shard/runtime_fence.go" and line in {89, 112}:
                return "fence_write"
        return None


def publication_delays(raw):
    # the block profile records waiting goroutines.  the mutex profile
    # records releases and cannot measure the wait for a predecessor.
    counts = Counter()
    for events, delay, frames in samples(raw):
        for name, file, line in frames:
            if file != "shard/runtime_order.go":
                continue
            if line == 75 and name.startswith("shard.(*Runtime).StageOrdered"):
                label = "publication_wait"
            elif line == 48 and name.startswith("shard.(*publicationOrder).waitThrough"):
                label = "commit_wait"
            else:
                continue
            counts[label] += delay
            counts[label + "_events"] += events
            break
    return counts


def classify(frames, target, ordered=False):
    names = [name for name, _, _ in frames]
    wal = WAL in names
    if target == KV:
        inclusive = any(name in {"kvstore/engine.(*Table).stageLocked",
                                 "kvstore/engine.(*Table).stageBatchLocked"} for name in names)
    else:
        inclusive = any(name == "cluster.(*IdemStore).Claim" or
                        name.startswith("cluster.(*IdemStore).TombstoneWithRunID") for name in names)
    if inclusive:
        yield "inclusive"
    if wal:
        yield "all_append"
    if ordered:
        if wal and any(file == target and line in ORDERED_LOG_CALL[target] for _, file, line in frames):
            yield "nested_append"
        label = ordered_release(frames)
        if label:
            yield label
        return
    nested = any(file == target and line in LOG_CALL[target] for _, file, line in frames)
    if nested:
        yield "nested_append" if wal else "nested_other"
        return

    # only mutex wrappers may precede the release site.  an unlock from
    # another callee in the same stack belongs to that callee.
    unlocked = False
    for name, file, line in frames:
        if name in {"sync.(*Mutex).Unlock", "internal/sync.(*Mutex).Unlock"}:
            unlocked = True
            continue
        if unlocked and file == target:
            if line in STAGING[target]:
                yield "outer"
            elif target == KV and line in OTHER_QMU:
                yield "other_qmu"
        return


def tally(raw, target, ordered=False):
    counts = Counter()
    for events, delay, frames in samples(raw):
        counts["total"] += delay
        for label in classify(frames, target, ordered):
            counts[label] += delay
            counts[label + "_events"] += events
    return counts


def summarize(k, phase, nodes, span, ordered=False):
    all_counts = sum(nodes.values(), Counter())
    records = all_counts["records"]
    if not records or not all_counts["total"] or any(row["records"] <= 0 for row in nodes.values()):
        raise ValueError("missing WAL records or mutex delay")
    if ordered:
        row = dict(k=k, phase=phase, min_span_s=round(min(span), 3), max_span_s=round(max(span), 3),
                   records=records, block_profiles=all_counts["block_profiles"],
                   total_mutex_ns=all_counts["total"])
        for key in ORDERED_FIELDS:
            delay = all_counts.get(key)
            row[key + "_events"] = all_counts.get(key + "_events")
            row[key + "_ns"] = delay
            row[key + "_us_per_record"] = delay / records / 1000 if delay is not None else None
        return row
    omitted = [(all_counts["outer"] - row["outer"]) / (records - row["records"]) / 1000
               for row in nodes.values()]
    row = dict(k=k, phase=phase, lock="qmu" if phase == "kv" else "stageOrderMu",
               min_span_s=round(min(span), 3), max_span_s=round(max(span), 3),
               records=records, outer_events=all_counts["outer_events"],
               outer_delay_ns=all_counts["outer"],
               outer_pct=round(100 * all_counts["outer"] / all_counts["total"], 3),
               omit_low=round(min(omitted), 4), omit_high=round(max(omitted), 4))
    for key in ("outer", "nested_append", "nested_other", "inclusive", "all_append", "other_qmu", "total"):
        row[key + "_us_per_record"] = round(all_counts[key] / records / 1000, 4)
    return row


def measure(folder, k, phase, ordered=False):
    start, end = [folder / f"{phase}_{suffix}" for suffix in ("start", "end")]
    files = [d / (node + suffix) for d in (start, end)
             for node in NODES for suffix in (".time", ".prom", "_mutex.pprof")]
    if any(not f.is_file() or f.stat().st_size == 0 for f in files):
        raise FileNotFoundError(f"incomplete capture for {folder}/{phase}")
    records = Counter()
    for row in report(start, end, k):
        records[row["node"]] += row["records"]
    nodes, span = {}, []
    block = ordered and all((d / f"{node}_block.pprof").is_file() and
                            (d / f"{node}_block.pprof").stat().st_size
                            for d in (start, end) for node in NODES)
    for node in NODES:
        a, b = [float((d / f"{node}.time").read_text()) for d in (start, end)]
        if b <= a:
            raise ValueError(f"reversed capture for {node}")
        span.append(b - a)
        filename = f"{node}_mutex.pprof"
        raw = subprocess.check_output(["go", "tool", "pprof", "-raw",
                                       "-base", start / filename, end / filename], text=True)
        counts = tally(raw, KV if phase == "kv" else IDEM, ordered)
        if block:
            filename = f"{node}_block.pprof"
            raw = subprocess.check_output(["go", "tool", "pprof", "-raw",
                                           "-base", start / filename, end / filename], text=True)
            counts.update(publication_delays(raw))
            counts["block_profiles"] = 1
        counts["records"] = records[node]
        nodes[node] = counts
    return summarize(k, phase, nodes, span, ordered)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    parser.add_argument("--phases", nargs="+", default=["kv", "run_idem", "paced", "run_only"],
                        choices=["kv", "run_idem", "paced", "run_only"])
    parser.add_argument("--stripes", nargs="+", type=int)
    parser.add_argument("--partial", action="store_true", help="skip missing captures in an ongoing sweep")
    parser.add_argument("--csv", action="store_true")
    parser.add_argument("--ordered", action="store_true", help="use Phase 0.5.2 ordered publication sites")
    args = parser.parse_args()
    ks = args.stripes or sorted(int(path.name[1:]) for path in args.directory.glob("k[0-9]*") if path.is_dir())
    rows = []
    for phase in args.phases:
        for k in ks:
            try:
                rows.append(measure(args.directory / f"k{k}", k, phase, args.ordered))
            except FileNotFoundError as err:
                if not args.partial:
                    raise
                print(err, file=sys.stderr)
    if not rows:
        parser.error("no complete intervals")
    if args.csv:
        out = csv.DictWriter(sys.stdout, fieldnames=rows[0])
        out.writeheader()
        out.writerows(rows)
        return
    if args.ordered:
        print("Phase 0.5.2 sampled delay in us per server WAL record across all replicas.")
        print("KV qmu releases cover ordered publication, serial fallback and maintenance separately.")
        print("Idem stageOrderMu readers stage primary mutations. Writers add, truncate or reset.")
        print("Runtime.stageMu readers cover runtime_stage.go. Fence writers cover runtime_fence.go.")
        print("Nested append falls within the target stage call. Inclusive and all append overlap it.")
        print("Publication and commit waits require block profiles for every node. A dash means no measurement.")
        print(" K phase       records block_nodes " + " ".join(ORDERED_FIELDS))
        for row in rows:
            values = [row[key + "_us_per_record"] for key in ORDERED_FIELDS]
            formatted = " ".join("-" if v is None else f"{v:.5g}" for v in values)
            print(f"{row['k']:2} {row['phase']:9} {row['records']:9} {row['block_profiles']:11} {formatted}")
        return
    print("Mutex delay in us per server WAL record, summed over all replica nodes.")
    print("Outer counts only the staging unlock. Other qmu includes apply and maintenance.")
    print("Nested append is inside stageLog or StageWithHook. All append includes it.")
    print("Inclusive covers the entire stageLocked, stageBatchLocked or Idem claim and tombstone stack.")
    print("Cumulative columns overlap. Never add them. Omit range drops one of four hosts at a time.")
    print(" K phase       records    outer    %    omit range      nested append  inclusive  all append  other qmu")
    for r in rows:
        print(f"{r['k']:2} {r['phase']:9} {r['records']:9d} {r['outer_us_per_record']:8.3f} "
              f"{r['outer_pct']:5.1f} {r['omit_low']:7.3f}-{r['omit_high']:7.3f} "
              f"{r['nested_append_us_per_record']:10.3f} {r['inclusive_us_per_record']:11.3f} "
              f"{r['all_append_us_per_record']:11.3f} {r['other_qmu_us_per_record']:10.3f}")
    print("The profiles sample contention at unlock. Delay sums time across blocked goroutines.")
    print("A single run on four hosts supports a sensitivity check. It supplies no trial-level confidence interval.")
    print("Source sites match the captured binaries. Verify line numbers before analyzing a changed build.")


if __name__ == "__main__":
    main()
