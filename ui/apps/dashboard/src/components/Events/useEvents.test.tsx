// @vitest-environment jsdom
import { cleanup, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useEventRuns, useEvents } from './useEvents';
import { useEventTypes } from '../EventTypes/useEventTypes';

const { query, canQuery } = vi.hoisted(() => ({
  query: vi.fn(),
  canQuery: vi.fn(),
}));
vi.mock('urql', () => ({ useClient: () => ({ query }) }));
vi.mock('@/components/Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env' }),
}));
vi.mock('@/queries/usePermissions', () => ({ useCanQuery: canQuery }));
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

it.each([false, true])(
  'loads events with run access set to %s',
  async (allowed) => {
    canQuery.mockReturnValue(allowed);
    const node = {
      name: 'order',
      receivedAt: '2026-12-01T00:00:00Z',
      ...(allowed && { runs: [] }),
    };
    query.mockReturnValue({
      toPromise: async () => ({
        data: { environment: { eventsV2: { edges: [{ node }] } } },
      }),
    });
    const { result } = renderHook(() => ({
      events: useEvents(),
      runs: useEventRuns(),
    }));
    const { events } = await result.current.events({
      cursor: null,
      eventNames: null,
      startTime: node.receivedAt,
      endTime: null,
    });
    expect(query.mock.calls[0]?.[1]).toMatchObject({ includeRuns: allowed });
    expect(events[0]?.name).toBe('order');
    expect(events[0]?.runs).toEqual(allowed ? [] : undefined);
    expect(Boolean(result.current.runs)).toBe(allowed);
  },
);

it('loads event types without related functions', async () => {
  query.mockReturnValue({
    toPromise: async () => ({
      data: {
        environment: { eventTypesV2: { edges: [{ node: { name: 'order' } }] } },
      },
    }),
  });
  const { result } = renderHook(() => useEventTypes(false));
  const { events } = await result.current({
    cursor: null,
    nameSearch: null,
    archived: false,
  });
  expect(query.mock.calls[0]?.[1]).toMatchObject({ includeFunctions: false });
  expect(events[0]).toMatchObject({ name: 'order', functions: [] });
});
