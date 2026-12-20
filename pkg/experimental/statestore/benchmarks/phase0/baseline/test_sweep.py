from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from sweep import NODES, client, server


class Sweep(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name)

    def test_client(self):
        (self.path / "run_idem.log").write_text(
            "Throughput: runs/s=123.4 ops/s=432.1\n"
            "  Create:    3.00 / 6.00 / 7.80 / 9.90\nErrors=2 VIOL=1\n")
        row = client(self.path, "run_idem")
        self.assertEqual((row["rate"], row["p99_ms"]), (123.4, 7.8))
        self.assertEqual((row["errors"], row["violations"]), (2, 1))

    def test_queue(self):
        path = self.path / "queue.log"
        log = ("begin=x jobs=100 queues=2\nenq_s=2 jobs_per_s=50 retries=3\n"
               "acked=100 drain_s=1 jobs_per_s=100 claim_p50_us=123 "
               "claim_p99_us=3456 Errors=0 VIOL=0\n")
        path.write_text(log)
        ingest, drain = (client(self.path, phase) for phase in ("ingest", "drain"))
        self.assertEqual((ingest["rate"], ingest["retries"]), (50, 3))
        self.assertEqual((drain["rate"], drain["p99_ms"]), (100, 3.456))
        path.write_text(log.replace("acked=100", "acked=98"))
        with self.assertRaisesRegex(ValueError, "incomplete"):
            client(self.path, "drain")

    def test_counter_deltas(self):
        start, end = self.path / "start", self.path / "end"
        for d, n in ((start, 5), (end, 7)):
            d.mkdir()
            for node in NODES:
                (d / f"{node}.time").write_text(str(n))
                (d / f"{node}.prom").write_text(
                    "process_start_time_seconds 1\n"
                    f"process_cpu_seconds_total {n*4}\n"
                    f'inngest_statestore_wal_stripe_fsync_total{{stripe="0",upper_us="100"}} {90*n}\n'
                    f'inngest_statestore_wal_stripe_fsync_total{{stripe="1",upper_us="250"}} {10*n}\n'
                    f'inngest_statestore_quorum_commit_duration_microseconds_bucket{{result="ok",le="1000"}} {100*n}\n'
                    f'inngest_statestore_quorum_commit_duration_microseconds_bucket{{result="ok",le="+Inf"}} {100*n}\n'
                    f'inngest_statestore_quorum_commit_duration_microseconds_bucket{{result="err",le="+Inf"}} {n}\n'
                    f'inngest_statestore_ops_total{{status="timeout"}} {n}\n'
                    f'inngest_statestore_controller_actions_total{{result="ok",action="rebalance_primary"}} {n}\n')
        row = server(start, end)
        self.assertEqual((row["cores"], row["syncs_s"]), (16, 400))
        self.assertEqual((row["sync_p50_upper_us"], row["sync_p99_upper_us"]), (100, 250))
        self.assertEqual((row["quorum_p99_est_ms"], row["quorum_err"]), (0.99, 8))
        self.assertEqual((row["timeouts"], row["rebalance_primary"]), (8, 8))
