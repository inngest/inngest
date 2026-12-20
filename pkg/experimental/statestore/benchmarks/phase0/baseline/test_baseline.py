from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase, main

import baseline as b


class TestFloor(TestCase):
    def setUp(self):
        self.queue = Path(__file__).resolve().parents[2] / '2026-12-19' / b.FLOOR['sources']['queue']

    def test_missing_or_slow_request(self):
        data = dict(errors=0, violations=0, throughput={'workflows/s': 10938, 'steps/s': 39694},
                    statuses={}, server={})
        suite = '06_exec_e2e_all4'
        self.assertTrue(b.check(suite, data))
        data['server'] = dict.fromkeys(b.FLOOR['suites'][suite]['required_ops'], 9.9)
        self.assertFalse(b.check(suite, data))
        data['server']['new_op'] = 10
        self.assertTrue(b.check(suite, data))

    def test_overlay_and_cancel(self):
        if not self.queue.is_dir():
            self.skipTest('requires the archived queue benchmark under benchmarks/2026-12-19')
        data = b.measure(self.queue, b.QUEUE, historical=True)
        self.assertEqual(data['statuses']['rejections/queue/arena_memory'], 93)
        self.assertEqual(data['ack_cancel_races'], 24)
        self.assertFalse(b.check(b.QUEUE, data))
        data['statuses']['rejections/queue/overlay_full'] = 1
        self.assertTrue(b.check(b.QUEUE, data))
        data['statuses'].clear()
        data['errors'] = 1
        self.assertTrue(b.check(b.QUEUE, data))

    def test_restarted_node(self):
        with TemporaryDirectory() as directory:
            dirs = [Path(directory) / str(i) for i in range(2)]
            for i, folder in enumerate(dirs):
                folder.mkdir()
                (folder / 'n0.prom').write_text(f'process_start_time_seconds {i+1}\n')
            with self.assertRaisesRegex(ValueError, 'n0 restarted'):
                b.interval(*dirs)

    def test_capture_and_subtract(self):
        queue = self.queue
        if not queue.is_dir():
            self.skipTest('requires the archived four-node profiles under benchmarks/2026-12-19')

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                node, endpoint = self.path.lstrip('/').split('/', 1)
                suffix = {'metrics': '.prom', 'debug/pprof/mutex': '_mutex.pprof'}[endpoint]
                data = (queue / self.server.sample / (node + suffix)).read_bytes()
                self.send_response(200)
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *args):
                pass

        with TemporaryDirectory() as folder, ThreadingHTTPServer(('127.0.0.1', 0), Handler) as http:
            nodes = [f'http://127.0.0.1:{http.server_port}/{n}' for n in b.NODES]
            start, end = Path(folder) / 'start', Path(folder) / 'end'
            with ThreadPoolExecutor(1) as pool:
                server = pool.submit(http.serve_forever)
                try:
                    for dest, sample in [(start, 't150_mid'), (end, 't275_end')]:
                        http.sample = sample
                        b.capture(dest, nodes)
                finally:
                    http.shutdown()
                server.result()
            _, statuses = b.interval(start, end)
            self.assertEqual(statuses['queue_enqueue/overlay_full'], 93)
            b.mutex_delta(start, end, end)
            for node in b.NODES:
                original = (queue / 't275_end' / f'{node}_mutex.pprof').read_bytes()
                self.assertEqual((end / f'{node}_mutex.pprof').read_bytes(), original)
                self.assertTrue((end / f'{node}_mutex_delta.pprof').stat().st_size)
            self.assertIn('Type: delay', (end / 'mutex.txt').read_text())


if __name__ == '__main__':
    main()
