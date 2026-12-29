import { describe, expect, it } from 'vitest';
import { toDeployment } from './useDeployments';

const row = {
  id: '4870384f-eb8a-4f34-883f-f63ec9b11902',
  name: 'agent',
  tag: 'latest',
  createdAt: '2026-12-16T09:00:00Z',
  status: 'ready',
} as const;
const now = Date.parse('2026-12-16T09:02:00Z');

describe('Compute deployments', () => {
  it('uses the build UUID for logs without assuming sync success', () => {
    expect(
      toDeployment({ ...row, finishedAt: '2026-12-16T09:01:00Z' }, now),
    ).toMatchObject({
      buildID: row.id,
      id: row.id,
      version: 'latest',
      duration: 60,
      status: 'Build ready',
    });
  });
  it('distinguishes a failed sync from a failed build', () => {
    expect(
      toDeployment(
        { ...row, sync: { status: 'failed', error: 'Sync rejected' } },
        now,
      ),
    ).toMatchObject({
      buildStatus: 'Succeeded',
      status: 'Failed',
      error: 'Sync rejected',
      missingDuration: true,
    });
    expect(
      toDeployment({ ...row, status: 'failed', error: 'Build rejected' }, now),
    ).toMatchObject({
      buildStatus: 'Failed',
      status: 'Failed',
      error: 'Build rejected',
    });
  });
  it('reports elapsed time for unfinished builds', () => {
    expect(toDeployment({ ...row, status: 'pending' }, now)).toMatchObject({
      duration: 120,
      status: 'Pending',
      missingDuration: false,
    });
    expect(toDeployment({ ...row, status: 'uploaded' }, now).status).toBe(
      'Building',
    );
  });
});
