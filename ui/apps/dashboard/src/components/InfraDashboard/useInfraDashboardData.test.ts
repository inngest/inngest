// @vitest-environment jsdom
import { renderHook, cleanup } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';

import {
  TIME_RANGE_OPTIONS,
  useInfraDashboardData,
} from './useInfraDashboardData';

const queries = new Set<string>();
const grants = new Set<string>();
vi.mock('@/queries/usePermissions', () => ({
  usePermissions: () => (id: string) => grants.has(id),
}));
vi.mock('@/components/Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env', slug: 'production' }),
}));
vi.mock('urql', async (importOriginal) => ({
  ...(await importOriginal<typeof import('urql')>()),
  useClient: () => ({}),
  useQuery: ({
    query,
    pause,
  }: {
    query: { definitions: { name: { value: string } }[] };
    pause?: boolean;
  }) => {
    if (!pause) queries.add(query.definitions[0].name.value);
    return [{ fetching: !pause }];
  },
}));

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  queries.clear();
  grants.clear();
});

it('only requests permitted overview panels and drops the full cache when access changes', () => {
  const readCache = vi
    .spyOn(Storage.prototype, 'getItem')
    .mockImplementation((key) =>
      JSON.stringify({
        version: Number(key.split(':')[2].slice(1)),
        savedAt: Date.now(),
        data: { planName: 'Cached plan' },
      }),
    );
  const grant = (...permissions: string[]) =>
    permissions.forEach((p) => grants.add(p));
  grant('metrics:read:get');
  const { result, rerender } = renderHook(() =>
    useInfraDashboardData(TIME_RANGE_OPTIONS[0]),
  );
  expect([...queries]).toEqual(['VolumeMetrics']);
  grant(
    'events:read:list',
    'functions:read:list',
    'functions:read:get',
    'apps:read:list',
    'apps:read:get',
  );
  rerender();
  expect(queries.has('InfraDashboardEventsCount')).toBe(true);
  expect(queries.has('GetFunctionsUsage')).toBe(false);
  grant('apps:read:get');
  rerender();
  expect(queries.has('GetFunctionsUsage')).toBe(true);
  expect(queries.has('GetCurrentPlan')).toBe(false);
  expect(queries.has('GetPlans')).toBe(false);
  expect(queries.has('GetBillableExecutions')).toBe(false);
  expect(readCache).not.toHaveBeenCalled();

  grant('billing:read:get', 'accounts:read:get', 'accounts:read:usage');
  rerender();
  expect(queries.has('GetCurrentPlan')).toBe(true);
  expect(queries.has('GetPlans')).toBe(true);
  expect(queries.has('GetBillableExecutions')).toBe(true);
  expect(result.current.data.planName).toBe('Cached plan');
  grants.delete('billing:read:get');
  queries.clear();
  rerender();
  expect(queries.has('GetPlans')).toBe(false);
  expect(result.current.cacheStatus.isUsingCachedData).toBe(false);
  expect(result.current.data.planName).not.toBe('Cached plan');
});
