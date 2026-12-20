"""Produce one comparison row per complete database and update wave."""

import csv
from pathlib import Path
import sys


def results(log):
    lines = {}
    for line in log.read_text().splitlines():
        fields = dict(field.split('=', 1) for field in line.split() if '=' in field)
        for key in ['go', 'verified_rows', 'open_ms', 'reopen_delta_ms']:
            if key in fields:
                lines[key] = fields
        if 'phase' in fields:
            lines[fields['phase']] = fields
        if 'probe_missing' in fields or 'probe_forced_absent' in fields:
            mode = 'forced' if 'probe_forced_absent' in fields else (
                'missing' if fields['probe_missing'] == 'true' else 'sample')
            lines[(mode, fields['updated'])] = fields
    if lines.get('verified_rows', {}).get('errors') != '0':
        raise ValueError(f'incomplete benchmark {log}')
    for updated in ['false', 'true']:
        if updated == 'true' and lines['go']['schedule'] == 'true':
            continue
        stage, cleanup, reopened = (
            ('delta_flush', 'delta_settled', 'reopen_delta_ms') if updated == 'true'
            else ('flushed', 'settled', 'open_ms'))
        data = lines[cleanup]
        written = sum(int(data[k]) for k in ['ingested_B', 'compacted_B', 'flushed_B'])
        yield dict(
            name=log.stem, items=lines['go']['n'], stage=cleanup,
            build_s=lines[stage]['elapsed_s'], settled_s=data['elapsed_s'],
            cpu_s=data['cpu_s'], table_bytes=written, write_amp=data['write_amp'],
            peak_l0=data['max_l0'], peak_debt_B=data['max_debt_B'],
            remaining_debt_B=data['debt_B'], active=data['active'],
            reopen_ms=lines[reopened][reopened],
            miss_p99_ns=lines['missing', updated]['p99_ns'],
            sample_p99_ns=lines['sample', updated]['p99_ns'],
            forced_p99_ns=lines.get(('forced', updated), {}).get('p99_ns', ''),
            process_peak_rss_B=lines['verified_rows']['peak_rss_B'],
            process_cpu_s=lines['verified_rows']['total_cpu_s'])


if __name__ == '__main__':
    rows = [row for name in sys.argv[1:] for row in results(Path(name))]
    writer = csv.DictWriter(sys.stdout, fieldnames=rows[0], lineterminator='\n')
    writer.writeheader()
    writer.writerows(rows)
