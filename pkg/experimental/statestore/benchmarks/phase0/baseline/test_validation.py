from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from sweep import client
from validation import probe_rows


class Validation(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name)
        self.queue = self.path / "queue.log"
        self.queue.write_text(
            "begin=x jobs=5000000 due_ms=4000 tag=1000000000\n"
            "enq_s=1 jobs_per_s=5000000 retries=0\ndrain_start_ms=5000\n"
            "queue 17 claim after 16: overloaded (arena_memory): arena capacity exhausted\n"
        )
        self.probes = self.path / "probe.log"
        self.probes.write_text(
            "probe_ms=4000 worker=0 seq=1 enqueue_us=101 delivery_us=202 cycle_us=301\n"
            "reject_ms=5000 worker=0 seq=2 stage=enqueue\n"
            "probe_ms=5100 worker=0 seq=3 enqueue_us=301 delivery_us=902 cycle_us=1050\n"
            "Errors=1 VIOL=0\n1 probe enqueues rejected\n"
        )

    def test_aborted_drain(self):
        self.assertEqual(client(self.path, "ingest")["rate"], 5000000)
        drain = client(self.path, "drain")
        self.assertEqual(drain["errors"], 1)
        for field in ["rate", "p99_ms", "violations"]:
            self.assertIsNone(drain[field])
        rows = {r["phase"]: r for r in probe_rows(self.path, 2)}
        self.assertEqual(rows["promotion"]["successes"], 1)
        self.assertEqual(rows["promotion"]["rejected"], 0)
        self.assertEqual(rows["aborted_drain"]["rejected"], 1)
        self.assertEqual(rows["aborted_drain"]["delivery_p99_ms"], .902)
        self.assertEqual(rows["all"]["successes"], 2)

    def test_unaccounted_rejection(self):
        self.probes.write_text(self.probes.read_text().replace("Errors=1", "Errors=0"))
        with self.assertRaises(ValueError):
            list(probe_rows(self.path, 2))

    def test_unrecognized_failure(self):
        self.queue.write_text(self.queue.read_text().replace("arena capacity exhausted", "unknown"))
        with self.assertRaises(ValueError):
            client(self.path, "drain")
