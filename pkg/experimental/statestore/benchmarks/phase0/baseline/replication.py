"""Count replication retries and membership changes independently of client errors."""

from collections import Counter
from pathlib import Path
import re
import sys

from sweep import NODES, write_csv

KINDS = ('run', 'kv', 'idem', 'queue')
FIELDS = ('peer_errors', 'peer_timeouts', 'timeout_shrink', 'shrink_in_sync',
          'expand_in_sync', 'write_stalls')


def events(text):
    counts = Counter()
    for line in text.splitlines():
        if not line.startswith('inngest_statestore_'):
            continue
        name = line.partition('{')[0].removeprefix('inngest_statestore_')
        if name in ('repl_batch_errors_total', 'replica_proposals_total'):
            tags = dict(re.findall(r'(\w+)="([^"]*)"', line))
            kind = tags['shard_kind']
            if name == 'repl_batch_errors_total':
                counts[kind, 'peer_errors'] += int(float(line.split()[-1]))
                if tags['reason'] != 'timeout':
                    continue
                field = 'peer_timeouts'
            else:
                if tags['result'] != 'ok' or tags['action'] not in FIELDS:
                    continue
                field = tags['action']
        elif name in ('idem_pebble_write_stalls_total', 'kv_pebble_write_stalls_total'):
            kind, field = name.split('_')[0], 'write_stalls'
        else:
            continue
        counts[kind, field] += int(float(line.split()[-1]))
    return counts


def interval(start, end):
    result = Counter()
    for node in NODES:
        before, after = [events((d / (node+'.prom')).read_text()) for d in (start, end)]
        after.subtract(before)
        if any(v < 0 for v in after.values()):
            raise ValueError(f'counter reset on {node} at {end}')
        result.update(after)
    for kind in KINDS:
        yield dict(kind=kind, **{field: result[kind, field] for field in FIELDS})


def report(root):
    rows = []
    for d in sorted(root.glob('*/k[0-9]*')):
        for start in sorted(d.glob('*start')):
            end = start.with_name(start.name[:-5] + 'end')
            if not end.is_dir() or not (start / 'n0.prom').is_file():
                continue
            for row in interval(start, end):
                rows.append(dict(suite=d.parent.name, layout=d.name,
                                 phase=start.name.removesuffix('_start'), **row))
    write_csv(root / 'replication.csv', rows)


if __name__ == '__main__':
    report(Path(sys.argv[1]))
