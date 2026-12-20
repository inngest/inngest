from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from replication import NODES, interval


class Replication(unittest.TestCase):
    def test_fleet_deltas(self):
        with TemporaryDirectory() as tmp:
            a, b = (Path(tmp) / d for d in ('start', 'end'))
            for path in (a, b):
                path.mkdir()
                for node in NODES:
                    (path / (node+'.prom')).touch()
            (a / 'n0.prom').write_text(
                'inngest_statestore_repl_batch_errors_total{reason="timeout",shard_kind="run"} 1\n')
            (b / 'n0.prom').write_text(
                'inngest_statestore_repl_batch_errors_total{reason="timeout",shard_kind="run"} 4\n'
                'inngest_statestore_repl_batch_errors_total{reason="other",shard_kind="run"} 2\n'
                'inngest_statestore_replica_proposals_total{action="timeout_shrink",result="err",shard_kind="run"} 5\n'
                'inngest_statestore_replica_proposals_total{action="timeout_shrink",result="ok",shard_kind="run"} 1\n')
            (b / 'n2.prom').write_text('inngest_statestore_idem_pebble_write_stalls_total{} 3\n')
            rows = {x['kind']: x for x in interval(a, b)}
            self.assertEqual(rows['run']['peer_errors'], 5)
            self.assertEqual(rows['run']['peer_timeouts'], 3)
            self.assertEqual(rows['run']['timeout_shrink'], 1)
            self.assertEqual(rows['idem']['write_stalls'], 3)
            with self.assertRaises(ValueError):
                list(interval(b, a))
