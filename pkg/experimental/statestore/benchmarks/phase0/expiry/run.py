"""Run the queue expiry microbenchmarks without modifying the engine package."""
import argparse
import json
from pathlib import Path
import subprocess
import tempfile

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--baseline", help="git revision before batching and the heap, with current hold timers")
args = parser.parse_args()
here = Path(__file__).resolve().parent
root = here.parents[2]
engine = root / "queue/engine"
with tempfile.TemporaryDirectory() as tmp:
    overlay = Path(tmp) / "overlay.json"
    paths = {str(engine / "phase05_expiry_bench_test.go"): str(here / "expiry_test.go.txt")}
    if args.baseline:
        for name, rank in [("ready_hub.go", "QueueReady"), ("prov_store.go", "QueueProv")]:
            source = subprocess.check_output(["git", "show", f"{args.baseline}:./{name}"], cwd=engine, text=True)
            mutex = f"lockrank.Mutex[lockrank.{rank}]"
            if source.count(mutex) != 1:
                raise ValueError(f"expected one {mutex} in {name}")
            dest = Path(tmp) / name
            dest.write_text(source.replace(mutex, f"lockrank.TimedMutex[lockrank.{rank}]"))
            paths[str(engine / name)] = str(dest)
        paths[str(engine / "expiry_batch_test.go")] = ""
    overlay.write_text(json.dumps({"Replace": paths}))
    for name, duration in [("Deferrals", "1x"), ("Provisional", "300ms")]:
        subprocess.run(["go", "test", "-overlay", str(overlay), "-run=^$", "-bench=^BenchmarkPhase05" + name,
                        "-benchtime=" + duration, "-count=3", "./queue/engine"], cwd=root, check=True)
