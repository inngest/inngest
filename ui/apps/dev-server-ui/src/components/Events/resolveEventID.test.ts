import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { describe, expect, it, vi } from 'vitest';

import {
  isEventNotFoundError,
  isULID,
  parseDevServerSearch,
  readEventIDSearchParam,
  stringifyDevServerSearch,
  withExternalEventIDFallback,
} from './resolveEventID';

describe('resolveEventID', () => {
  it('recognizes valid ULIDs and rejects arbitrary external idempotency keys', () => {
    expect(isULID('01M9XDC0TSDX8W5S7ABRWN9JV7')).toBe(true);
    expect(isULID('01M9XDC0TSSQMRX33YFRFAX40H')).toBe(true);
    expect(isULID('order-123')).toBe(false);
    expect(isULID('')).toBe(false);
    expect(isULID('81M9XDC0TSDX8W5S7ABRWN9JV7')).toBe(false);
  });

  it('detects event-not-found GraphQL errors', () => {
    expect(
      isEventNotFoundError(
        new Error('event not found: 01M9XDC0TSSQMRX33YFRFAX40H'),
      ),
    ).toBe(true);
    expect(
      isEventNotFoundError({
        response: { errors: [{ message: 'event not found: abc' }] },
      }),
    ).toBe(true);
    expect(isEventNotFoundError(new Error('network error'))).toBe(false);
  });

  it('does not invoke fallback lookup when direct internal ID succeeds', async () => {
    const resolveExternalID = vi.fn();
    const onResolved = vi.fn();
    const result = await withExternalEventIDFallback(
      '01M9XDC0TSDX8W5S7ABRWN9JV7',
      async (id) => ({ id }),
      { resolveExternalID, onResolved },
    );

    expect(result).toEqual({ id: '01M9XDC0TSDX8W5S7ABRWN9JV7' });
    expect(resolveExternalID).not.toHaveBeenCalled();
    expect(onResolved).not.toHaveBeenCalled();
  });

  it('coalesces concurrent external ULID fallback lookups and retries with internal ID', async () => {
    const externalID = '01M9XDC0TSSQMRX33YFRFAX40H';
    const internalID = '01M9XDC0TSDX8W5S7ABRWN9JV7';

    const resolveExternalID = vi.fn(async () => {
      await new Promise((r) => setTimeout(r, 10));
      return internalID;
    });
    const onResolved = vi.fn();
    const fetchByInternalID = vi.fn(async (id: string) => {
      if (id === externalID) {
        throw new Error(`event not found: ${id}`);
      }
      return { id };
    });

    const [a, b, c] = await Promise.all([
      withExternalEventIDFallback(externalID, fetchByInternalID, {
        resolveExternalID,
        onResolved,
      }),
      withExternalEventIDFallback(externalID, fetchByInternalID, {
        resolveExternalID,
        onResolved,
      }),
      withExternalEventIDFallback(externalID, fetchByInternalID, {
        resolveExternalID,
        onResolved,
      }),
    ]);

    expect([a, b, c]).toEqual([
      { id: internalID },
      { id: internalID },
      { id: internalID },
    ]);
    expect(resolveExternalID).toHaveBeenCalledTimes(1);
    expect(resolveExternalID).toHaveBeenCalledWith(externalID);
    expect(onResolved).toHaveBeenCalledWith(internalID, externalID);
  });

  it('resolves non-ULID custom idempotency keys without calling direct ULID fetch first', async () => {
    const internalID = '01M9XDC0TSDX8W5S7ABRWN9JV7';
    const resolveExternalID = vi.fn(async () => internalID);
    const onResolved = vi.fn();
    const fetchByInternalID = vi.fn(async (id: string) => ({ id }));

    const result = await withExternalEventIDFallback(
      'order-123',
      fetchByInternalID,
      { resolveExternalID, onResolved },
    );

    expect(result).toEqual({ id: internalID });
    expect(resolveExternalID).toHaveBeenCalledWith('order-123');
    expect(fetchByInternalID).toHaveBeenCalledTimes(1);
    expect(fetchByInternalID).toHaveBeenCalledWith(internalID);
    expect(onResolved).toHaveBeenCalledWith(internalID, 'order-123');
  });

  it('lets callers ignore stale resolutions after navigating to another event', async () => {
    let resolveSlowLookup!: (value: string | null) => void;
    const slowLookup = new Promise<string | null>((resolve) => {
      resolveSlowLookup = resolve;
    });

    let activeEventID = 'slow-ext-a';
    const navigatedTo: string[] = [];
    const onResolved = (internalID: string, requestedEventID: string) => {
      if (requestedEventID === activeEventID && internalID !== activeEventID) {
        navigatedTo.push(internalID);
      }
    };

    const pendingA = withExternalEventIDFallback(
      'slow-ext-a',
      async (id) => ({ id }),
      { resolveExternalID: () => slowLookup, onResolved },
    );

    // User navigates to event B before A's external ID lookup finishes.
    activeEventID = '01M9XDC0TSDX8W5S7ABRWN9JV9';
    resolveSlowLookup('01M9XDC0TSDX8W5S7ABRWN9JV7');
    await pendingA;

    expect(navigatedTo).toEqual([]);
  });

  it('rethrows original error when event does not exist by either ID', async () => {
    const externalID = '01M9XDC0TSSQMRX33YFRFAX40H';
    const resolveExternalID = vi.fn(async () => null);

    await expect(
      withExternalEventIDFallback(
        externalID,
        async () => {
          throw new Error(`event not found: ${externalID}`);
        },
        { resolveExternalID },
      ),
    ).rejects.toThrow(`event not found: ${externalID}`);
  });

  it('preserves JSON-parseable external eventIDs from raw query string', () => {
    expect(
      readEventIDSearchParam(
        '01M9XDC0TSDX8W5S7ABRWN9JV7',
        '?eventID=01M9XDC0TSDX8W5S7ABRWN9JV7',
      ),
    ).toBe('01M9XDC0TSDX8W5S7ABRWN9JV7');
    expect(readEventIDSearchParam(undefined, '?eventID=12345')).toBe('12345');
    expect(readEventIDSearchParam(undefined, '?eventID=9007199254740993')).toBe(
      '9007199254740993',
    );
    expect(readEventIDSearchParam(undefined, '?eventID=1e5')).toBe('1e5');
    expect(readEventIDSearchParam(undefined, '?eventID=true')).toBe('true');
    expect(readEventIDSearchParam(undefined, '?eventID=null')).toBe('null');
    expect(readEventIDSearchParam(undefined, '')).toBeUndefined();
    expect(readEventIDSearchParam(undefined, '?other=1')).toBeUndefined();
  });

  it('preserves numeric-looking eventIDs verbatim through TanStack Router navigation', async () => {
    const rootRoute = createRootRoute();
    const eventRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/event',
    });
    const routeTree = rootRoute.addChildren([eventRoute]);

    for (const rawID of [
      '1e5',
      '1.0',
      '9007199254740993',
      '00123',
      'true',
      'null',
    ]) {
      const router = createRouter({
        routeTree,
        history: createMemoryHistory({
          initialEntries: [`/event?eventID=${encodeURIComponent(rawID)}&page=2`],
        }),
        parseSearch: parseDevServerSearch,
        stringifySearch: stringifyDevServerSearch,
      });
      await router.load();

      const search = router.state.location.search as Record<string, unknown>;
      expect(search.eventID).toBe(rawID);
      expect(search.page).toBe(2);
      expect(
        readEventIDSearchParam(
          typeof search.eventID === 'string' ? search.eventID : undefined,
          router.state.location.searchStr,
        ),
      ).toBe(rawID);
      expect(
        new URLSearchParams(router.state.location.searchStr).get('eventID'),
      ).toBe(rawID);
    }
  });

  it('preserves JSON-encoded string search params (like filterApp) across navigation', async () => {
    const serialized = stringifyDevServerSearch({
      filterApp: '["app-id"]',
    });
    expect(parseDevServerSearch(serialized)).toEqual({
      filterApp: '["app-id"]',
    });

    const withEventID = stringifyDevServerSearch({
      filterApp: '["app-id"]',
      eventID: '12345',
    });
    expect(parseDevServerSearch(withEventID)).toEqual({
      filterApp: '["app-id"]',
      eventID: '12345',
    });

    const rootRoute = createRootRoute();
    const runsRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/runs',
    });
    const routeTree = rootRoute.addChildren([runsRoute]);

    const router = createRouter({
      routeTree,
      history: createMemoryHistory({ initialEntries: ['/runs'] }),
      parseSearch: parseDevServerSearch,
      stringifySearch: stringifyDevServerSearch,
    });
    await router.load();
    await router.navigate({
      to: '/runs',
      search: { filterApp: '["app-id"]' } as Record<string, unknown>,
    });

    const search = router.state.location.search as Record<string, unknown>;
    expect(typeof search.filterApp).toBe('string');
    expect(search.filterApp).toBe('["app-id"]');
  });
});
