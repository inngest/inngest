import argparse
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import math
from pathlib import Path
import re
import subprocess
import sys
import time
from urllib.request import urlopen

FLOOR = json.loads(Path(__file__).with_name('floor.json').read_text())
NODES = [f'n{i}' for i in range(FLOOR['cluster']['storage_nodes'])]
QUEUE = 'queuesoak_full'


def capture(path, nodes):
    def collect(pair):
        name, addr = pair
        (path / f"{name}.time").write_text(f"{time.time()}\n")
        for suffix, endpoint in [('.prom', 'metrics'), ('_mutex.pprof', 'debug/pprof/mutex')]:
            with urlopen(f"{addr.rstrip('/')}/{endpoint}", timeout=15) as resp:
                (path / (name + suffix)).write_bytes(resp.read())

    path.mkdir(parents=True)
    with ThreadPoolExecutor(len(nodes)) as pool:
        list(pool.map(collect, zip(NODES, nodes)))


def scrape(path):
    counts = Counter()
    for line in path.read_text().splitlines():
        if line.startswith('process_start_time_seconds '):
            counts['start'] = float(line.split()[1])
        elif line.startswith('inngest_statestore_rejections_total{'):
            labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
            key = ('rejections/' + labels['shard_kind'], labels['reason'])
            counts[key] += int(float(line.split()[-1]))
        elif line.startswith(('inngest_statestore_op_duration_microseconds_bucket{',
                              'inngest_statestore_ops_total{')):
            labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
            key = (labels['op'], labels.get('status') or float(labels['le']))
            counts[key] += int(float(line.split()[-1]))
    if 'start' not in counts:
        raise ValueError(f'missing process start in {path}')
    return counts


def p99_ms(buckets):
    rank = buckets[math.inf] * .99
    lower = seen = 0
    for upper, n in sorted(buckets.items()):
        if n >= rank:
            if math.isinf(upper):
                raise ValueError('p99 exceeds last finite bucket')
            return round((lower + (upper - lower) * (rank - seen) / (n - seen)) / 1000, 2)
        lower, seen = upper, n
    raise ValueError('missing histogram buckets')


def interval(start, end):
    delta = Counter()
    for node in NODES:
        before, after = (scrape(path / f'{node}.prom') for path in (start, end))
        if before.pop('start') != after.pop('start'):
            raise ValueError(f'{node} restarted during the suite')
        after.subtract(before)
        if any(n < 0 for n in after.values()):
            raise ValueError(f'counter reset on {node}')
        if not any(n for (_, label), n in after.items() if label == math.inf):
            raise ValueError(f'no server latency samples from {node}')
        delta.update(after)
    hist = defaultdict(dict)
    status = {}
    for (op, label), value in delta.items():
        if isinstance(label, float):
            hist[op][label] = value
        elif label != 'ok' and value:
            status[f'{op}/{label}'] = value
    return {op: p99_ms(b) for op, b in hist.items() if b[math.inf]}, status


def mutex_delta(start, end, dest, *, top_args=()):
    profiles = []
    for node in NODES:
        filename = f'{node}_mutex.pprof'
        out = dest / f"{node}_mutex_delta.pprof"
        subprocess.run(['go', 'tool', 'pprof', '-proto', '-output', out,
                        '-base', start / filename, end / filename], check=True)
        profiles.append(out)
    with (dest / 'mutex.txt').open('w') as out:
        subprocess.run(['go', 'tool', 'pprof', '-top', '-cum', '-sample_index=delay',
                        *top_args, *profiles], stdout=out, check=True)


def required(pattern, text):
    found = re.search(pattern, text, re.M)
    if not found:
        raise ValueError(f'missing field matching {pattern}')
    return found.group(1)


def measure(path, suite, historical=False, *, phase=None):
    phase = phase or suite
    log = (path / f'{phase}.log').read_text()
    template = FLOOR['suites'][suite]
    if float(required(r'elapsed=([\d.]+)s', log)) != template['seconds']:
        raise ValueError(f'wrong duration in {suite}')
    rates = required(r'^Throughput: (.+)$', log)
    throughput = {k: float(required(r'\b' + k + r'=([\d.]+)', rates)) for k in template['min_throughput']}
    client = {op: float(required(r'^\s*' + op + r':\s+[\d.]+ / [\d.]+ / ([\d.]+)', log))
              for op in template.get('max_client_p99_ms', {})}
    start, end = path / (phase + '_start'), path / (phase + '_end')
    if historical and suite == QUEUE:
        start, end = path / 't35_start', path / 't275_end'
    server, status = interval(start, end)
    races = 0
    if suite == QUEUE:
        line = required(r'^Errors: (.*)$', log)
        counts = {k: int(required(r'\b' + k + r'=(\d+)', line)) for k in ('enq', 'claim', 'confirm', 'ack')}
        fields = dict(re.findall(r'(\w+)=(\d+)', line))
        races = int(fields.get('ack_cancel_races', 0))
        if historical:
            if hashlib.sha256(log.encode()).hexdigest() != template['historical_log_sha256']:
                raise ValueError('unrecognized archived queue log')
            races = template['historical_ack_cancel_races']
        if races > counts['ack']:
            raise ValueError('ack cancel races exceed ack errors')
        errors = sum(counts.values()) - races
    else:
        errors = int(required(r'^Errors=(\d+)', log))
    violations = int(required(r'^(?:Errors=\d+ )?VIOL=(\d+)', log))
    return dict(throughput=throughput, client=client, server=server, statuses=status,
                errors=errors, violations=violations, ack_cancel_races=races)


def check(suite, data):
    limits = FLOOR['suites'][suite]
    failures = []
    for label in ['errors', 'violations']:
        if data[label]:
            failures.append(f"{label}={data[label]}")
    for key, count in data['statuses'].items():
        if key.endswith('/error') or (suite == QUEUE and key == 'rejections/queue/overlay_full'):
            failures.append(f'{key}={count}')
    if suite == QUEUE:
        statuses = data['statuses']
        coarse = sum(n for k, n in statuses.items()
                     if k.startswith('queue_') and k.endswith('/overlay_full'))
        rejections = sum(n for k, n in statuses.items()
                         if k.startswith('rejections/queue/') and k.split('/')[-1] in {
                             'overlay_full', 'staged_records', 'backpressure', 'arena_memory',
                             'wal_pending', 'disk_full', 'overloaded'})
        if coarse > rejections:
            failures.append('missing queue overload reasons')
    for key, floor in limits['min_throughput'].items():
        if data['throughput'][key] < floor:
            failures.append(f'{key} below {floor}')
    for kind in ['server', 'client']:
        for op, limit in limits.get(f'max_{kind}_p99_ms', {}).items():
            if data[kind].get(op, math.inf) > limit:
                failures.append(f'{kind} {op} p99 missing or above {limit} ms')
    if 'required_ops' in limits:
        for op in sorted(set(limits['required_ops']) | data['server'].keys()):
            if data['server'].get(op, math.inf) >= limits['all_server_p99_ms_below']:
                failures.append(f'{op} p99 missing or at least 10 ms')
    return failures


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('folder', type=Path)
    parser.add_argument('--historical', action='store_true')
    parser.add_argument('--suite', choices=FLOOR['suites'])
    parser.add_argument('--nodes', nargs=4)
    parser.add_argument('--command', nargs=argparse.REMAINDER)
    args = parser.parse_args()
    if args.nodes or args.command is not None:
        if not (args.suite and args.nodes and len(set(args.nodes)) == 4 and args.command and not args.historical):
            parser.error('capture requires one suite, four distinct node URLs and a command')
        path = args.folder
        start, end = path / (args.suite + '_start'), path / (args.suite + '_end')
        capture(start, args.nodes)
        try:
            with (path / (args.suite + '.log')).open('x') as out:
                result = subprocess.run(args.command, stdout=out, stderr=subprocess.STDOUT)
        finally:
            capture(end, args.nodes)
        interval(start, end)
        mutex_delta(start, end, end)
        result.check_returncode()
    failed = False
    for suite in [args.suite] if args.suite else FLOOR['suites']:
        folder = args.folder
        if args.historical:
            folder /= FLOOR['sources']['queue' if suite == QUEUE else 'other']
        data = measure(folder, suite, args.historical)
        problems = check(suite, data)
        print(f'=== {suite} ===')
        print(json.dumps(data, sort_keys=True, allow_nan=False))
        print('FAIL ' + ', '.join(problems) if problems else 'PASS')
        failed |= bool(problems)
    return int(failed)


if __name__ == '__main__':
    sys.exit(main())
