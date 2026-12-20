"""Run from statestore with python3 benchmarks/phase0/acquire/run.py."""

from collections import defaultdict
from datetime import datetime
from pathlib import Path
import platform
import shlex
from statistics import median
import subprocess

root = Path(__file__).resolve().parents[3]
now = datetime.now().astimezone()
commit = subprocess.check_output(
    ["git", "rev-parse", "--short=9", "HEAD"], text=True, cwd=root
).strip()
dest = root / "benchmarks" / f"{now:%Y-%m-%d}" / f"{now:%H%M%S}_{commit}_phase0-acquire"
dest.mkdir(parents=True)
print(dest, flush=True)

command = [
    "go", "test", "./benchmarks/phase0/acquire", "-v",
    "-run=^TestMixedDecisionsAndRetry$", "-bench=^BenchmarkAcquire32$",
    "-benchtime=500x", "-count=3", "-timeout=3m",
]
with (dest / "run.log").open("w") as log:
    print(now.isoformat(), commit, platform.platform(), file=log)
    print(subprocess.check_output(["go", "version"], text=True).strip(), file=log)
    print(shlex.join(command), file=log, flush=True)
    subprocess.run(command, cwd=root, stdout=log, stderr=subprocess.STDOUT, check=True)

results = defaultdict(list)
for line in (dest / "run.log").read_text().splitlines():
    if not line.startswith("BenchmarkAcquire32/") or "frames/group" not in line:
        continue
    name, count, *fields = line.split()
    mode = name.split("/")[1].split("-")[0]
    assert int(count) == 500
    results[mode].append(dict(zip(fields[1::2], map(float, fields[::2]))))

assert len(results) == 4 and all(len(rows) == 3 for rows in results.values())
with (dest / "SUMMARY.txt").open("w") as out:
    print(f"=== 1. PHASE 0.3 CAPACITY ACQUISITION ({commit}) ===", file=out)
    print("""Local TCP loopback, one process, 3 constraint nodes, MemCoordinator, RF=3, one shard.
Each group requests 32 leases under one account and function with 32 different
custom concurrency keys. All three concurrency limits are enabled. Each request
uses Amount=1 and its own idempotency key and RunID. Default acquire commit level
waits for two copies. One group at a time. Grants remain live through the run.

=== 2. MEDIAN OF 3 TRIALS (10 warmup + 500 measured groups per trial) ===
Mode                  Frames/group   Grants/s   Group p50 us   Group p99 us""", file=out)
    for mode, rows in results.items():
        frames, rate, p50, p99 = [
            median(row[k] for row in rows)
            for k in ("frames/group", "grants/s", "p50-us", "p99-us")
        ]
        print(f"{mode:<22}{frames:>12.2f}{rate:>11,.0f}{p50:>15,.1f}{p99:>15,.1f}", file=out)
    print("""
Latency starts after request construction and ends when all 32 answers arrive.
Throughput includes request construction and result validation. Frame counts
exclude replication and count client request frames only.

=== 3. SCOPE AND CHECKS ===
client_serial and client_concurrent use cluster.Client.Acquire. Concurrent calls
can share frames across the client's default streams. wire_serial and wire_batch
use a preconnected primary stream without routing or retries. Only the latter
pair isolates explicit framing. The AcquireBatch prototype sends 32 independent
OpAcquire requests via one existing RequestFrame. It implements no new server API.
The scanner, external network, mixed accounts, and failover are outside this run.

Every timed lease matched its idempotency key. A separate mixed-decision test
prefilled alternating backlogs and verified 16 grants and 16 denials, then
replayed the same requests in all four modes and checked the lease identities.
Errors=0 VIOL=0""", file=out)
print((dest / "SUMMARY.txt").read_text())
