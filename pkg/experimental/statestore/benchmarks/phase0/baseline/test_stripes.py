from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from stripes import NODES, report


class StripeIntervals(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.start = Path(tmp.name) / "start"
        self.end = Path(tmp.name) / "end"
        for path, n in ((self.start, 1), (self.end, 2)):
            path.mkdir()
            for node in NODES:
                (path / f"{node}.prom").write_text(
                    'process_start_time_seconds 7\n'
                    'inngest_statestore_wal_stripe_halted{stripe="0"} 0\n'
                    'inngest_statestore_wal_stripe_halted{stripe="1"} 0\n'
                    f'inngest_statestore_wal_stripe_records_total{{stripe="0"}} {9*n}\n'
                    f'inngest_statestore_wal_stripe_batches_total{{stripe="0"}} {3*n}\n'
                    f'inngest_statestore_wal_stripe_fsync_total{{stripe="0",upper_us="100"}} {2*n}\n'
                    f'inngest_statestore_wal_stripe_fsync_total{{upper_us="250",stripe="0"}} {n}\n'
                )

    def test_active_and_idle(self):
        rows = list(report(self.start, self.end, 2))
        self.assertEqual(len(rows), 8)
        self.assertEqual(rows[0]["records_per_batch"], 3)
        self.assertEqual(rows[0]["syncs"], 3)
        self.assertEqual(rows[0]["sync_p50_upper_us"], 100)
        self.assertEqual(rows[0]["sync_p99_upper_us"], 250)
        self.assertIsNone(rows[1]["sync_p99_upper_us"])

    def test_incomplete_and_reset(self):
        with self.assertRaisesRegex(ValueError, "incomplete"):
            list(report(self.start, self.end, 4))
        with self.assertRaisesRegex(ValueError, "counter reset"):
            list(report(self.end, self.start, 2))
        f = self.end / "n1.prom"
        f.write_text(f.read_text().replace("seconds 7", "seconds 9"))
        with self.assertRaisesRegex(ValueError, "restarted"):
            list(report(self.start, self.end, 2))
