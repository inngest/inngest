import { describe, it, expect } from 'vitest';
import { now, readPage, apps, deployments } from './fixtures';
import { describeLine, histogram } from './logs';

const range = { start: now - 300000, end: now };
describe('Compute log source', () => {
  it('preserves same-time records, including blank lines, in API order', () => {
    const { lines } = readPage({ ...range, instanceID: 'vm-7f21' });
    expect(lines).toHaveLength(11);
    const group = lines.filter((l) => l.timestamp.endsWith('16.012Z'));
    expect(group.map((l) => l.body.slice(0, 5))).toEqual([
      '(node',
      'To pr',
      '- If ',
      '',
      '(Use ',
    ]);
    expect(describeLine(lines[0])).toMatchObject({
      message: 'starting',
      error: false,
    });
    expect(describeLine(lines[9]).error).toBe(true);
    expect(lines[8].stream).toBe('stdout');
  });
  it('keeps pages disjoint, retains fragments and counts streams in loaded lines', () => {
    const first = readPage(range);
    expect(first.nextCursor).toBeTruthy();
    const second = readPage(range, first.nextCursor);
    expect(second.nextCursor).toBeUndefined();
    expect(first.lines.at(-1)!.timestamp < second.lines[0].timestamp).toBe(
      true,
    );
    expect(
      second.lines.filter((l) => l.partial).map((l) => l.body.length),
    ).toEqual([16384, 13]);
    const buckets = histogram(first.lines, range.start, range.end);
    expect(buckets.reduce((sum, b) => sum + b.stderr, 0)).toEqual(10);
    expect(buckets.reduce((sum, b) => sum + b.stdout, 0)).toEqual(5);
  });
  it('intersects an app instance list with the selected VM, stream and raw search', () => {
    const scope = { ...range, instanceIDs: apps[0].instanceIDs };
    expect(new Set(readPage(scope).lines.map((l) => l.instanceID))).toEqual(
      new Set(scope.instanceIDs),
    );
    expect(
      readPage({
        ...scope,
        instanceID: 'vm-7f21',
        stream: 'stdout',
        search: 'SERVING',
      }).lines,
    ).toHaveLength(1);
    expect(readPage({ ...scope, instanceIDs: [] }).lines).toEqual([]);
    expect(readPage({ ...scope, instanceID: 'vm-102a' }).lines).toEqual([]);
  });
  it('isolates build and sync output and never invents a sync after failure', () => {
    const scope = {
      start: now - 86400000,
      end: now,
      buildID: deployments[1].buildID,
    };
    expect(readPage(scope).lines.map((line) => line.kind)).toEqual([
      'build',
      'build',
      'build',
      'deploy',
    ]);
    expect(readPage({ ...scope, kind: 'build' }).lines).toHaveLength(3);
    expect(readPage({ ...scope, kind: 'deploy' }).lines).toHaveLength(1);
    const failed = {
      ...scope,
      buildID: deployments.find((d) => d.buildStatus === 'Failed')!.buildID,
    };
    expect(readPage({ ...failed, kind: 'build' }).lines.at(-1)?.stream).toBe(
      'stderr',
    );
    expect(readPage({ ...failed, kind: 'deploy' }).lines).toHaveLength(0);
  });
  it('shows registration errors in sync output after a successful build', () => {
    const failed = deployments.find(
      (d) => d.status === 'Failed' && d.buildStatus === 'Succeeded',
    )!;
    const scope = {
      start: now - 7 * 86400000,
      end: now,
      buildID: failed.buildID,
    };
    expect(readPage({ ...scope, kind: 'build' }).lines.at(-1)?.stream).toBe(
      'stdout',
    );
    expect(readPage({ ...scope, kind: 'deploy' }).lines).toMatchObject([
      { stream: 'stderr', body: failed.error },
    ]);
  });
  it('finds errors across pages without treating all stderr as errors', () => {
    const scope = { start: now - 7 * 86400000, end: now };
    const errors = readPage(scope, undefined, true).lines;
    expect(errors.map((l) => l.kind)).toEqual(['deploy', 'build', 'app']);
    expect(
      readPage({ ...range, instanceID: 'vm-7f21' }, undefined, true).lines.map(
        (l) => describeLine(l).message,
      ),
    ).toEqual(['could not establish connection']);
    expect(
      readPage({ ...scope, stream: 'stdout' }, undefined, true).lines,
    ).toEqual([]);
  });
  it('requires a valid time window inside the retention period', () => {
    expect(() => readPage({ start: now, end: now })).toThrow();
    expect(() => readPage({ start: now - 31 * 86400000, end: now })).toThrow();
    expect(
      readPage({ start: now - 30 * 86400000, end: now }).lines,
    ).toHaveLength(15);
  });
});
