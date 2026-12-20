"""Run from statestore with python3 benchmarks/phase0/acquire/scanner/run.py."""

import argparse
from collections import defaultdict
from datetime import datetime
import json
import os
from pathlib import Path
import platform
import shlex
from statistics import median
import subprocess
import sys
from tempfile import TemporaryDirectory

base = Path(__file__).resolve().parent
root = base.parents[3]
paths = {
    base / "constraint/main.go": base / "constraint.go.in",
    root.parent.parent / "constraintapi/cluster/phase0_scanner.go": base / "client.go.in",
    root / "adapters/ssqueue/phase0_scanner.go": base / "scanner.go.in",
    base.parent / "phase0_scanner_test.go": base / "scanner_test.go.in",
}
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--seeds", default="", help="comma-separated dedicated constraint cluster addresses")
parser.add_argument("--check", action="store_true", help="correctness tests only")
parser.add_argument("--race", action="store_true", help="run correctness tests under -race")
parser.add_argument("--build-dir", type=Path, help="build scanner and constraint executables only")
args = parser.parse_args()
check = args.check or args.race
if args.build_dir and (check or args.seeds):
    parser.error("--build-dir only builds binaries")
env = {**os.environ, "PHASE0_SCANNER_SEEDS": args.seeds}

now = datetime.now().astimezone()
commit = subprocess.check_output(
    ["git", "rev-parse", "--short=9", "HEAD"], text=True, cwd=root
).strip()
dest = root / "benchmarks" / f"{now:%Y-%m-%d}" / f"{now:%H%M%S}_{commit}_phase0-scanner"
with TemporaryDirectory() as temp:
    overlay = Path(temp) / "overlay.json"
    overlay.write_text(json.dumps({"Replace": {str(k): str(v) for k, v in paths.items()}}))
    command = ["go", "test", "-overlay", str(overlay), "./benchmarks/phase0/acquire", "-v", "-timeout=3m"]
    if args.build_dir:
        target = args.build_dir.resolve()
        target.mkdir(parents=True, exist_ok=True)
        subprocess.run(["go", "test", "-overlay", str(overlay), "-c", "-o", target / "scanner",
                        "./benchmarks/phase0/acquire"], cwd=root, check=True)
        subprocess.run(["go", "build", "-overlay", str(overlay), "-o", target / "constraint", "./constraint"], cwd=base, check=True)
        sys.exit(0)
    if check:
        command.extend(["-run=^TestScanner(Behavior|LateReservation)$", "-count=10"])
        if args.race:
            command.append("-race")
        subprocess.run(command, cwd=root, env=env, check=True)
        sys.exit(0)

    command.extend(["-run=^TestScanner", "-count=1"])
    dest.mkdir(parents=True)
    print(dest, flush=True)
    with (dest / "run.log").open("w") as log:
        print(now.isoformat(), commit, platform.platform(), file=log)
        print(subprocess.check_output(["go", "version"], text=True).strip(), file=log)
        print("CGO_ENABLED=" + subprocess.check_output(["go", "env", "CGO_ENABLED"], text=True).strip(), file=log)
        print("python3", shlex.join(sys.argv), file=log)
        print(shlex.join(command), file=log, flush=True)
        subprocess.run(command, cwd=root, stdout=log, stderr=subprocess.STDOUT,
                       env=env, check=True)

results = defaultdict(list)
for line in (dest / "run.log").read_text().splitlines():
    if line.startswith("SCANNER "):
        _, name, trial, *row = line.split()
        results[name].append([float(field) for field in row])
assert set(results) == {"concurrent", "batch"} and all(len(rows) == 3 for rows in results.values())

network = ("Dedicated constraint cluster via explicit seeds. Topology and link quality are external."
           if args.seeds else "Local TCP loopback. One process, three constraint nodes, MemCoordinator, one shard, RF=3.")
with (dest / "SUMMARY.txt").open("w") as out:
    print(f"=== 1. PHASE 0.3 SCANNER AND CAPACITY ACQUISITION ({commit}) ===", file=out)
    print(network, file=out)
    print("""After 10 warmup groups, each trial offers one group of 32 every 2 ms, 500 groups total.
The scanner decodes one item per backlog for the same account and function.
Each request has a different custom concurrency key in the group. All grants
remain live. The constraint client uses its default stream and replication settings.

=== 2. MEDIAN OF 3 TRIALS (16,000 offered reservations/s) ===
Mode          Frames/group    Grants/s   p50 us   p99 us   Launch p99 us   Batched/trial""", file=out)
    for mode, rows in results.items():
        frames, rate, p50, p99, late, batched = map(median, zip(*rows))
        print(f"{mode:<14}{frames:>12.3f}{rate:>12,.0f}{p50:>9.1f}{p99:>9.1f}{late:>16.1f}{batched:>16,.0f}", file=out)
    print("""
Each latency starts at simulated reservation delivery to the scanner and ends
when the capacity manager returns for that item. Launch delay measures delivery
after the planned time. Grants/s includes time to drain beyond the offer window.
Frames count outbound client RequestFrames including retries. Batched/trial
counts requests submitted through the prototype, excluding late fallbacks.

=== 3. SCOPE AND CHECKS ===
Both modes use ssqueue.processClaimedBatch and ItemLeaseConstraintCheck. Queue
reservations are synthetic. Confirmation, parking and worker dispatch are stubs.
Concurrent uses Client.Acquire. Batch collects up to 32 for up to 2 ms and adds
the calls to one routed stream. Each answer can finish independently. Broken
streams and not-primary responses retry via Client.Acquire.
Tests cover 16 denials and 16 grants, replay after losing a grant reply,
progress while one answer is withheld and a late arrival after a partial flush.
These fixed-load trials do not estimate peak throughput.""", file=out)
print((dest / "SUMMARY.txt").read_text())
