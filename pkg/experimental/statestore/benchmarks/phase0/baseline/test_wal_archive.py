from collections import Counter
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

import wal_archive as wal


ROOT = Path(__file__).resolve().parents[2] / '2026-12-19'


class TestWalArchive(unittest.TestCase):
    def test_k1_archive(self):
        totals = {r['suite']: r for r in wal.extract(ROOT) if r['node'] == 'all'}
        self.assertEqual(len(totals), 7)
        queue = totals[wal.QUEUE]
        self.assertEqual(queue['batches'], 3269996)
        self.assertEqual(queue['fsync_samples'], 3176333)
        self.assertEqual(queue['raw_B_per_batch'], 81566.28)
        self.assertEqual(queue['raw_over_disk'], 7.0336)
        self.assertAlmostEqual(queue['elapsed_s'], 248, delta=1)
        self.assertAlmostEqual(queue['batches_per_s'], 13167, delta=10)
        self.assertEqual(queue['fsync_p99_ms'], 1.04)

    def test_counter_reset_or_process_restart(self):
        start = (123, 150, 151, Counter(raw_bytes=2))
        with self.assertRaisesRegex(ValueError, 'counter reset'):
            wal.delta(start, (123, 160, 161, Counter(raw_bytes=1)))
        with self.assertRaisesRegex(ValueError, 'restarted'):
            wal.delta(start, (155, 160, 161, Counter(raw_bytes=8)))

    def test_rewritten_mtime(self):
        original = ROOT / wal.FLOOR['sources']['queue'] / 't35_start/n0.prom'
        with TemporaryDirectory() as folder:
            file = Path(folder) / 'n0.prom'
            file.write_bytes(original.read_bytes())
            os.utime(file, (0, 0))
            with self.assertRaisesRegex(ValueError, 'mtime'):
                wal.read(file)

    def test_node_rates_and_byte_weighting(self):
        a = Counter(lz4_batches=10, raw_bytes=1000, disk_bytes=200)
        b = Counter(raw_batches=20, raw_bytes=200, disk_bytes=200)
        a.update({100.0: 10, float('inf'): 10})
        b.update({100.0: 20, float('inf'): 20})
        r = wal.row('dummy', 'all', [(2, 2, a), (5, 5, b)])
        self.assertEqual(r['batches_per_s'], 9)
        self.assertEqual(r['raw_B_per_batch'], 40)
        self.assertEqual(r['raw_over_disk'], 3)


if __name__ == '__main__':
    unittest.main()
