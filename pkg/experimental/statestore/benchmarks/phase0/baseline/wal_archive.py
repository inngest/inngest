"""Extract WAL counters from the original four-node benchmark scrapes."""

import argparse
from collections import Counter
import csv
from pathlib import Path
import re
import statistics

from baseline import FLOOR, NODES, QUEUE, p99_ms


def read(path):
    counters = Counter()
    started = last_gc = None
    for line in path.read_text().splitlines():
        if line.startswith('process_start_time_seconds '):
            started = float(line.split()[1])
        elif line.startswith('go_memstats_last_gc_time_seconds '):
            last_gc = float(line.split()[1])
        elif line.startswith('inngest_statestore_wal_'):
            metric = line.split('{')[0].removeprefix('inngest_statestore_wal_')
            labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
            if metric == 'batches_total':
                key = labels['compression'] + '_batches'
            elif metric == 'bytes_written_bytes_total':
                key = labels['kind'] + '_bytes'
            elif metric == 'fsync_duration_microseconds_bucket':
                key = float(labels['le'])
            else:
                continue
            counters[key] += int(float(line.split()[-1]))
    required = {'lz4_batches', 'raw_batches', 'raw_bytes', 'disk_bytes', float('inf')}
    if not started or not last_gc or not required.issubset(counters):
        raise ValueError(f'missing WAL or timing data in {path}')
    mtime = path.stat().st_mtime
    if not -2 <= mtime - last_gc <= 10:
        raise ValueError(f'{path} mtime does not match the original scrape window')
    return started, last_gc, mtime, counters


def delta(before, after):
    start, gc, timestamp, counts = before
    next_start, next_gc, next_timestamp, end = after
    if next_start != start:
        raise ValueError('node restarted between scrapes')
    elapsed = next_timestamp - timestamp
    if elapsed <= 0 or next_gc <= gc:
        raise ValueError('non-increasing timestamps')
    diff = end.copy()
    diff.subtract(counts)
    if any(v < 0 for v in diff.values()):
        raise ValueError('WAL counter reset between scrapes')
    return elapsed, next_gc - gc, diff


def row(suite, node, intervals):
    values = Counter()
    batch_rate = fsync_rate = 0
    times = []
    for elapsed, gc_elapsed, diff in intervals:
        values.update(diff)
        times.append(elapsed)
        batch_rate += (diff['lz4_batches'] + diff['raw_batches']) / elapsed
        fsync_rate += diff[float('inf')] / elapsed
    batches = values['lz4_batches'] + values['raw_batches']
    raw, disk = values['raw_bytes'], values['disk_bytes']
    if not batches or not raw or not disk:
        raise ValueError(f'empty WAL interval for {suite} {node}')
    buckets = {k: v for k, v in values.items() if isinstance(k, float)}
    return dict(suite=suite, node=node, elapsed_s=round(statistics.mean(times), 3),
                last_gc_delta_s=round(statistics.mean(i[1] for i in intervals), 3),
                batches=batches, batches_per_s=round(batch_rate, 2),
                raw_bytes=raw, disk_bytes=disk,
                raw_B_per_batch=round(raw / batches, 2),
                disk_B_per_batch=round(disk / batches, 2),
                raw_over_disk=round(raw / disk, 4),
                lz4_batch_pct=round(100 * values['lz4_batches'] / batches, 3),
                fsync_samples=buckets[float('inf')], fsync_samples_per_s=round(fsync_rate, 2),
                fsync_p99_ms=p99_ms(buckets))


def extract(root):
    for suite in FLOOR['suites']:
        if suite == QUEUE:
            path = root / FLOOR['sources']['queue']
            start, end = path / 't35_start', path / 't275_end'
        else:
            path = root / FLOOR['sources']['other']
            start, end = path / (suite + '_start'), path / (suite + '_end')
        intervals = []
        for node in NODES:
            pair = delta(*(read(p / f'{node}.prom') for p in (start, end)))
            intervals.append(pair)
            yield row(suite, node, [pair])
        yield row(suite, 'all', intervals)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('archive', type=Path)
    parser.add_argument('csv', type=Path)
    args = parser.parse_args()
    rows = list(extract(args.archive))
    with args.csv.open('w', newline='') as out:
        writer = csv.DictWriter(out, fieldnames=rows[0])
        writer.writeheader()
        writer.writerows(rows)
    print('=== PHASE 0 K=1 WAL BASELINE FROM ARCHIVED LINUX PROMETHEUS DATA ===')
    print('Queue c856a5a2f, other suites e6eba509b. Four i8g.4xlarge nodes, RF=3, one WAL per node.')
    print('Capture times are mtime estimates. Rates sum per-node deltas divided by each interval.')
    print('Queue t35 to t275 spans about 248s by wall clock. The nominal 240s inflates rates.')
    print('Raw/disk is a byte ratio. Fsync/s uses independent histogram sample counts.')
    print()
    print('suite                      mean_s   batches  batches/s   raw_B/b   disk_B/b  raw/disk  LZ4_pct  fsync/s  p99_ms')
    for r in rows:
        if r['node'] == 'all':
            print('{suite:26} {elapsed_s:6.2f} {batches:9} {batches_per_s:10.1f} {raw_B_per_batch:9.1f} '
                  '{disk_B_per_batch:10.1f} {raw_over_disk:9.3f} {lz4_batch_pct:8.2f} '
                  '{fsync_samples_per_s:8.1f} {fsync_p99_ms:7.2f}'.format(**r))


if __name__ == '__main__':
    main()
