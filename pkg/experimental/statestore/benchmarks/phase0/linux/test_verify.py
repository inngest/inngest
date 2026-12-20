from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

import verify


class Verify(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)

    def snapshot(self, name, timestamp, count):
        path = self.root / name
        path.mkdir()
        for node in verify.sweep.NODES:
            (path / (node+'.time')).write_text(str(timestamp))
            (path / (node+'.prom')).write_text(''.join(
                verify.WAIT + 'shard_kind="queue",le="' + le + '"} ' + str(count) + '\n'
                for le in ('1000', '+Inf')))
        return path

    def test_waits(self):
        start = self.snapshot('a', 100, 23)
        end = self.snapshot('b', 110, 28)
        lock = 'inngest_statestore_lock_hold_max_nanoseconds{lock="wal"} '
        primary = dict(role='primary', kind='queue', in_sync=['a', 'b', 'c'],
                       peers=[dict(commit_wait_lsn=42, commit_wait_pending_us=3200)])
        trace = [dict(t=99, error='old'), dict(t=100, metrics=[lock+'450000'], shards=[primary]),
                 dict(t=102, error='scrape failed'), dict(t=110, metrics=[lock+'900000'])]
        traces = [trace, [], [], []]
        row = verify.samples(start, end, traces)
        self.assertEqual(row['monitor_errors'], 1)
        self.assertEqual(row['primary_samples'], 1)
        self.assertEqual(row['below_rf3_samples'], 0)
        self.assertEqual(row['wal_max_ms'], .45)
        self.assertEqual(row['queue_completed'], 20)
        self.assertEqual(row['queue_wait_p99_est_ms'], .99)
        self.assertEqual(row['queue_pending_peak_ms'], 3.2)
        with self.assertRaisesRegex(ValueError, 'reset'):
            verify.samples(start, self.snapshot('c', 115, 2), traces)

    def test_hold(self):
        path = self.root / 'live0'
        path.mkdir()
        (self.root / 'partial.log').write_text(
            'partial_hold_start live=0 enqueued=100 acked=100 unix_ms=1000 hold_ms=15000\n'
            'partial_hold_end live=0 enqueued=100 acked=100 unix_ms=16000\n')
        for node in verify.sweep.NODES:
            for ext, data in [('start', '2'), ('end', '3'), ('maps', 'Rss: 128 kB'),
                              ('before', 'go_memstats_heap_alloc_bytes 5e4'),
                              ('prom', 'go_memstats_heap_alloc_bytes 1024')]:
                (path / (node+'.'+ext)).write_text(data)
        rows = list(verify.memory(self.root))
        self.assertEqual(len(rows), 4)
        self.assertEqual(rows[0]['heap_after_bytes'], 1024)
        self.assertEqual(rows[0]['rss_bytes'], 128*1024)
        (path / 'n2.end').write_text('17')
        with self.assertRaisesRegex(ValueError, 'outside hold'):
            list(verify.memory(self.root))

    def test_lists(self):
        (self.root / 'lists.log').write_text(
            'phase=burst mode=writer errors=1 remove_error="deadline exceeded"\n'
            'phase=verify mode=writer verified=false\n')
        (self.root / 'lists.exit').write_text('1')
        burst, check = verify.extras(self.root, 'lists')
        self.assertEqual(burst['event'], 'burst')
        self.assertEqual(burst['exit'], 1)
        self.assertEqual(burst['remove_error'], '"deadline exceeded"')
        self.assertNotIn('phase', burst)
        self.assertEqual(check['verified'], 'false')
