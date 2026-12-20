"""Measure metadata updates during concurrent cold reads of the same list."""
import json
from pathlib import Path
import subprocess
import tempfile

here = Path(__file__).resolve().parent
root = here.parents[2]
engine = root / "kvstore/engine"
with tempfile.TemporaryDirectory() as tmp:
    overlay = Path(tmp) / "overlay.json"
    paths = {str(engine / "phase05_readers_test.go"): str(here / "readers_test.go.txt")}
    overlay.write_text(json.dumps({"Replace": paths}))
    subprocess.run(["go", "test", "-overlay", str(overlay), "-run=^$", "-bench=^BenchmarkPhase05ListReader",
                    "-benchtime=200ms", "-count=3", "./kvstore/engine"], cwd=root, check=True)
