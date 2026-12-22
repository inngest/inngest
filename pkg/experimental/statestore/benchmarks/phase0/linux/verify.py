"""Compare paired Linux RF3 runs from the same fleet, one directory per build."""
import argparse
import csv
import json
import math
import re
import subprocess
import sys
from collections import Counter, defaultdict
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "baseline"))
import baseline
import replication
import sweep
import validation

sweep.CLIENTS.update({"mixed": ("ops/s", "KVSet"), "run_mixed": ("runs/s", "Create")})
LOCK = re.compile(r'^inngest_statestore_lock_hold_max_nanoseconds\{.*?lock="([^"]+)".*\} (\S+)')
WAIT = 'inngest_statestore_peer_commit_wait_duration_microseconds_bucket{'
FLOORS = {
    'kv': '04_kv_flat4k_w1024',
    'mixed': '05_kv_mixed_w512',
    'run_only': '02_run_only_1k_w1024',
    'run_idem': '01_run_idem_1k_w1024',
    'run_mixed': '03_run_mixed_w512',
    'exec': '06_exec_e2e_all4',
}


def write(path, rows):
    if not rows:
        return
    with path.open("w", newline="") as fp:
        w = csv.DictWriter(fp, fieldnames=list(dict.fromkeys(k for r in rows for k in r)))
        w.writeheader()
        w.writerows(rows)


def waits(prom):
    result = Counter()
    for line in prom.read_text().splitlines():
        if line.startswith(WAIT):
            lab = dict(re.findall(r'(\w+)="([^"]*)"', line))
            result[lab['shard_kind'], float(lab['le'])] += int(float(line.split()[-1]))
    return result


def peer_errors(start, end):
    for node in sweep.NODES:
        counts = Counter()
        for sign, path in ((-1, start), (1, end)):
            for line in (path / (node+'.prom')).read_text().splitlines():
                if line.startswith('inngest_statestore_repl_batch_errors_total{'):
                    labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
                    counts[labels['shard_kind'], labels['reason']] += sign * int(float(line.split()[-1]))
        for (kind, reason), n in counts.items():
            if n < 0:
                raise ValueError(f"peer error counter reset on {node} in {end}")
            if n:
                yield dict(node=node, kind=kind, reason=reason, count=n)


def samples(start, end, traces):
    totals = Counter()
    pending = defaultdict(list)
    holds = defaultdict(list)
    gaps = faults = primaries = deficient = 0
    for idx, node in enumerate(sweep.NODES):
        first, last = ('time', 'time') if (start / f'{node}.time').exists() else ('end', 'start')
        a = float((start / f'{node}.{first}').read_text())
        b = float((end / f'{node}.{last}').read_text())
        if b <= a:
            raise ValueError(f"invalid monitor interval on {node} in {end}")
        diff = waits(end / f"{node}.prom")
        diff.subtract(waits(start / f"{node}.prom"))
        if any(x < 0 for x in diff.values()):
            raise ValueError(f"peer histogram reset on {node} in {end}")
        totals.update(diff)
        for snap in traces[idx]:
            if not a <= snap['t'] < b:
                continue
            gaps += int('error' in snap)
            for metric in snap.get("metrics", []):
                m = LOCK.match(metric)
                if m:
                    holds[m[1]].append(float(m[2]) / 1e6)
            for s in snap.get("shards", []):
                faults += int(bool(s.get('unhealthy_err') or s.get('needs_catchup')))
                if s['role'] != 'primary':
                    continue
                primaries += 1
                deficient += int(len(s.get('in_sync') or []) != 3)
                for peer in s.get('peers') or []:
                    if peer.get('commit_wait_lsn'):
                        pending[s['kind']].append(peer.get('commit_wait_pending_us', 0) / 1000)
    result = dict(monitor_errors=gaps, primary_samples=primaries,
                  below_rf3_samples=deficient, faulty_replica_samples=faults)
    for name, values in sorted(holds.items()):
        result[name + '_max_ms'] = round(max(values), 3)
        result[name + '_samples'] = len(values)
    for kind in replication.KINDS:
        hist = {b: n for (k, b), n in totals.items() if k == kind}
        if hist.get(math.inf):
            result[kind + '_completed'] = hist[math.inf]
            result[kind + '_wait_p99_est_ms'] = baseline.p99_ms(hist)
        if pending[kind]:
            result[kind + '_pending_peak_ms'] = max(pending[kind])
    return result


STAGES = ('empty', 'live1000000', 'live200000', 'live100000', 'live0', 'maintenance')


def memory(path):
    log = (path / 'partial.log').read_text()
    for stage in STAGES:
        d = path / stage
        if not all((d / f'{node}.end').exists() for node in sweep.NODES):
            continue
        if stage.startswith('live'):
            duties = re.findall(r'^partial_hold_(start|end) live=' + stage[4:] + r' .*?unix_ms=(\d+)', log, re.M)
            if len(duties) < 2 and not (path / 'ctl-end.log').exists():
                continue
            if [name for name, _ in duties] != ['start', 'end']:
                raise ValueError(f"missing hold for {d}")
            left, right = (int(ms) / 1000 for _, ms in duties)
        for node in sweep.NODES:
            rss = float(sweep.required(r'^Rss:\s+([0-9]+) kB', (d / f'{node}.maps').read_text()))
            heap = [float(sweep.required(r'^go_memstats_heap_alloc_bytes (\S+)', (d / f'{node}.{f}').read_text()))
                    for f in ('before', 'prom')]
            a, b = (float((d / f'{node}.{ext}').read_text()) for ext in ('start', 'end'))
            if stage.startswith('live') and not left <= a <= b <= right:
                raise ValueError(f"memory sample outside hold on {node} in {d}")
            yield dict(stage=stage, node=node, rss_bytes=int(rss*1024), heap_before_bytes=int(heap[0]),
                       heap_after_bytes=int(heap[1]), start=a, end=b)


def extras(path, name):
    status = int((path / (name+'.exit')).read_text())
    for line in (path / (name+'.log')).read_text().splitlines():
        if line.startswith(('KVDIRS op=', 'KVDIRS verified=', 'phase=burst ', 'phase=verify ', 'expiry_result ', 'expiry_done ')):
            fields = dict(re.findall(r'(\w+)=("[^"]*"|\S+)', line))
            yield dict(event=fields.pop('phase', line.split()[0]), exit=status, **fields)


def analyze(root, profiles=False):
    report, probe, telemetry, mem, extra, latency, events = [], [], [], [], [], [], []
    outer, reasons, floors, ops, statuses = [], [], [], [], []
    for d in sorted(root.glob("*/k[0-9]*")):
        if not (d / "monitor0.jsonl").exists():
            continue
        k = int(d.name[1:])
        label = d.parent.name
        info = dict(suite=label, k=k)
        if (d / 'ctl-end.log').exists():
            ctl = json.loads((d / 'ctl-end.log').read_text())
            if not ctl['ok'] or ctl['status']['rf'] != 3 or ctl['status']['under_replicated']:
                raise ValueError(f"unhealthy RF3 at end of {d}")
        if (d / 'partial.log').exists():
            mem.extend({**info, **row} for row in memory(d))
            if profiles:
                for stage in STAGES:
                    heaps = [d / stage / (n+'.heap') for n in sweep.NODES]
                    if all(p.exists() for p in heaps):
                        with (d / stage / 'heap.txt').open('w') as fp:
                            subprocess.run(['go', 'tool', 'pprof', '-top', '-inuse_space', *heaps],
                                           check=True, stdout=fp)
        if (d / 'drain_end/n3.time').exists():
            probe.extend({**info, **row} for row in validation.probe_rows(d, k))
        traces = [[json.loads(x) for x in f.read_text().splitlines(keepends=True) if x.endswith('\n')]
                  for f in (d / f'monitor{i}.jsonl' for i in range(4))]
        for before in sorted(d.glob('*_before')):
            name = before.name.removesuffix('_before')
            after = d / (name + '_after')
            if all((after / (n+'.time')).exists() for n in sweep.NODES):
                outer.extend({**info, 'phase':name, **r} for r in replication.interval(before, after))
        if (d / 'drain_end/n3.time').exists():
            outer.extend({**info, 'phase':'cron', **r} for r in replication.interval(d/'ingest_start', d/'drain_end'))
        for a, b in zip(STAGES, STAGES[1:]):
            if all((d/b/(n+'.end')).exists() for n in sweep.NODES):
                meta = dict(**info, phase=a+'_'+b)
                telemetry.append(dict(**meta, **samples(d/a, d/b, traces)))
                events.extend({**meta, **row} for row in replication.interval(d/a, d/b))
                reasons.extend({**meta, **row} for row in peer_errors(d/a, d/b))
        for start in sorted(d.glob("*_start")):
            name = start.name.removesuffix('_start')
            stop = d / (name + "_end")
            if not all((stop / (n+'.time')).exists() and (stop / (n+'.prom')).exists() for n in sweep.NODES):
                continue
            meta = dict(**info, phase=name)
            telemetry.append(dict(**meta, **samples(start, stop, traces)))
            events.extend({**meta, **row} for row in replication.interval(start, stop))
            reasons.extend({**meta, **row} for row in peer_errors(start, stop))
            if name in sweep.CLIENTS:
                if not (d / (name+'_after/n3.time')).exists():
                    continue
                raw = (d / (name+'.log')).read_text()
                for op, p50, p95, p99, p999 in re.findall(
                        r'^\s*(\w+):\s+([\d.]+) / ([\d.]+) / ([\d.]+) / ([\d.]+)', raw, re.M):
                    latency.append(dict(**meta, op=op, p50_ms=p50, p95_ms=p95, p99_ms=p99, p999_ms=p999))
            if name in FLOORS:
                suite = FLOORS[name]
                data = baseline.measure(d, suite, phase=name)
                misses = baseline.check(suite, data)
                floors.append(dict(**meta, template=suite, passed=not misses,
                                   failures=' | '.join(misses), **data['throughput']))
                server, status = data['server'], data['statuses']
            elif name in ('write_dirs', 'range_dirs', 'ingest', 'drain'):
                server, status = baseline.interval(start, stop)
            else:
                server, status = {}, {}
            ops.extend(dict(**meta, op=op, p99_est_ms=x) for op, x in sorted(server.items()))
            statuses.extend(dict(**meta, status=key, count=x) for key, x in sorted(status.items()))
            if name in ('ingest', 'promotion', 'drain'):
                if not (d / 'drain_end/n3.time').exists():
                    continue
            elif name not in sweep.CLIENTS:
                extra.extend({**meta, **r} for r in extras(d, name))
                if profiles:
                    dest = d / name
                    dest.mkdir(exist_ok=True)
                    sweep.profiles(start, stop, dest)
                continue
            if profiles:
                row = sweep.measure(d, k, name)
            else:
                row = {**sweep.client(d, name), **sweep.server(start, stop)}
            report.append({**meta, **row})
    for name, rows in [('sweep',report),('client',latency),('probes',probe),('telemetry',telemetry),
                       ('memory',mem),('extras',extra),('replication',events),('full_replication',outer),
                       ('floors',floors),('server',ops),('statuses',statuses),
                       ('peer_errors',reasons)]:
        write(root / (name+'.csv'), rows)
    for r in report:
        print(r['suite'],r['phase'],r['rate'],r['unit'],r['latency'],r['p99_ms'],r['errors'],r['violations'])


if __name__ == '__main__':
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("path", type=Path)
    ap.add_argument("--profiles", action="store_true")
    args = ap.parse_args()
    analyze(args.path, args.profiles)
