import { StrictMode, useEffect } from 'react';
import { act, cleanup, render } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { EventComponent } from '@/routes/_dashboard/event/index';

const fixtures = vi.hoisted(() => ({
  parsedEventID: undefined as string | undefined,
  searchStr: '',
  navigate: vi.fn(),
  request: vi.fn(),
  pendingFetches: [] as Array<Promise<unknown>>,
}));

vi.mock('@tanstack/react-router', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@tanstack/react-router')>()),
  createFileRoute: () => (options: Record<string, unknown>) => ({
    options,
    useNavigate: () => fixtures.navigate,
  }),
  useLocation: (opts?: { select?: (loc: { searchStr: string }) => unknown }) =>
    opts?.select
      ? opts.select({ searchStr: fixtures.searchStr })
      : { searchStr: fixtures.searchStr },
}));

vi.mock('@inngest/components/hooks/useSearchParams', () => ({
  useSearchParam: () => [fixtures.parsedEventID, vi.fn(), vi.fn()],
}));

vi.mock('@inngest/components/Events/useReplayModal', () => ({
  useReplayModal: () => ({
    isModalVisible: false,
    selectedEvent: null,
    openModal: vi.fn(),
    closeModal: vi.fn(),
  }),
}));

vi.mock('@/components/Event/SendEventModal', () => ({
  default: () => null,
}));

vi.mock('@/components/Events/ExpandedRowActions', () => ({
  ExpandedRowActions: () => null,
}));

vi.mock('@/store/baseApi', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/store/baseApi')>()),
  client: {
    request: (...args: Array<unknown>) => fixtures.request(...args),
  },
}));

vi.mock('@inngest/components/Events/EventDetails', () => ({
  EventDetails: ({
    eventID,
    getEventDetails,
  }: {
    eventID: string;
    getEventDetails: (vars: { eventID: string }) => Promise<unknown>;
  }) => {
    useEffect(() => {
      fixtures.pendingFetches.push(getEventDetails({ eventID }));
    }, [eventID, getEventDetails]);
    return <div data-testid="event-details">{eventID}</div>;
  },
}));

type Deferred<T> = {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (reason?: unknown) => void;
};

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeEventResponse(id: string) {
  return {
    eventV2: {
      id,
      name: 'test/event',
      receivedAt: '2026-01-01T00:00:00Z',
      occurredAt: '2026-01-01T00:00:00Z',
    },
  };
}

function makeResolveResponse(id: string | null) {
  return {
    eventsV2: {
      edges: id ? [{ node: { id } }] : [],
    },
  };
}

function setEventID(eventID: string) {
  fixtures.parsedEventID = eventID;
  fixtures.searchStr = `?eventID=${encodeURIComponent(eventID)}`;
}

describe('EventComponent external eventID resolution', () => {
  beforeEach(() => {
    fixtures.parsedEventID = undefined;
    fixtures.searchStr = '';
    fixtures.navigate.mockReset();
    fixtures.request.mockReset();
    fixtures.pendingFetches = [];
  });

  afterEach(() => {
    cleanup();
  });

  it('navigates with replace when an external eventID resolves while mounted', async () => {
    const externalID = 'ext-mounted-1';
    const internalID = '01M9XDC0TSDX8W5S7ABRWN9JV7';
    const lookup = createDeferred<ReturnType<typeof makeResolveResponse>>();

    fixtures.request.mockImplementation(
      (_doc: unknown, vars: { celQuery?: string; eventID?: string }) => {
        if (vars.celQuery) {
          return lookup.promise;
        }
        return Promise.resolve(makeEventResponse(vars.eventID ?? internalID));
      },
    );

    setEventID(externalID);
    render(<EventComponent />);

    await act(async () => {
      lookup.resolve(makeResolveResponse(internalID));
      await Promise.all(fixtures.pendingFetches);
    });

    expect(fixtures.navigate).toHaveBeenCalledTimes(1);
    const call = fixtures.navigate.mock.calls[0]?.[0] as {
      search: (prev: Record<string, unknown>) => Record<string, unknown>;
      replace: boolean;
    };
    expect(call.replace).toBe(true);
    expect(call.search({ tab: 'payload', eventID: externalID })).toEqual({
      tab: 'payload',
      eventID: internalID,
    });
  });

  it('does not navigate when an in-flight lookup resolves after EventComponent unmounts', async () => {
    const externalID = 'ext-unmount-1';
    const internalID = '01M9XDC0TSDX8W5S7ABRWN9JV8';
    const lookup = createDeferred<ReturnType<typeof makeResolveResponse>>();

    fixtures.request.mockImplementation(
      (_doc: unknown, vars: { celQuery?: string; eventID?: string }) => {
        if (vars.celQuery) {
          return lookup.promise;
        }
        return Promise.resolve(makeEventResponse(vars.eventID ?? internalID));
      },
    );

    setEventID(externalID);
    const { unmount } = render(<EventComponent />);

    // User navigates away from /event before the external-ID lookup finishes.
    unmount();

    await act(async () => {
      lookup.resolve(makeResolveResponse(internalID));
      await Promise.all(fixtures.pendingFetches);
    });

    expect(fixtures.navigate).not.toHaveBeenCalled();
  });

  it('does not navigate when an in-flight lookup for a previous eventID resolves after switching events', async () => {
    const oldExternalID = 'ext-prev-1';
    const newExternalID = 'ext-next-2';
    const oldInternalID = '01M9XDC0TSDX8W5S7ABRWN9JV1';
    const newInternalID = '01M9XDC0TSDX8W5S7ABRWN9JV2';

    const lookups = new Map<
      string,
      Deferred<ReturnType<typeof makeResolveResponse>>
    >([
      [oldExternalID, createDeferred()],
      [newExternalID, createDeferred()],
    ]);

    fixtures.request.mockImplementation(
      (_doc: unknown, vars: { celQuery?: string; eventID?: string }) => {
        if (vars.celQuery) {
          for (const [id, deferred] of lookups.entries()) {
            if (vars.celQuery.includes(id)) {
              return deferred.promise;
            }
          }
          return Promise.resolve(makeResolveResponse(null));
        }
        return Promise.resolve(makeEventResponse(vars.eventID ?? ''));
      },
    );

    setEventID(oldExternalID);
    const { rerender } = render(<EventComponent />);
    const oldFetch = fixtures.pendingFetches[0];

    // Switch to another event before the first lookup finishes.
    setEventID(newExternalID);
    rerender(<EventComponent />);
    const newFetch = fixtures.pendingFetches[1];

    await act(async () => {
      lookups.get(oldExternalID)?.resolve(makeResolveResponse(oldInternalID));
      await oldFetch;
    });

    expect(fixtures.navigate).not.toHaveBeenCalled();

    await act(async () => {
      lookups.get(newExternalID)?.resolve(makeResolveResponse(newInternalID));
      await newFetch;
    });

    expect(fixtures.navigate).toHaveBeenCalledTimes(1);
    const call = fixtures.navigate.mock.calls[0]?.[0] as {
      search: (prev: Record<string, unknown>) => Record<string, unknown>;
      replace: boolean;
    };
    expect(call.replace).toBe(true);
    expect(call.search({ eventID: newExternalID })).toEqual({
      eventID: newInternalID,
    });
  });

  it('remains safe under React StrictMode double-effect invocation and still guards real unmount', async () => {
    const mountedExternalID = 'ext-strict-mounted-1';
    const mountedInternalID = '01M9XDC0TSDX8W5S7ABRWN9JV3';
    const mountedLookup =
      createDeferred<ReturnType<typeof makeResolveResponse>>();

    fixtures.request.mockImplementation(
      (_doc: unknown, vars: { celQuery?: string; eventID?: string }) => {
        if (vars.celQuery) {
          return mountedLookup.promise;
        }
        return Promise.resolve(
          makeEventResponse(vars.eventID ?? mountedInternalID),
        );
      },
    );

    setEventID(mountedExternalID);
    const mountedView = render(
      <StrictMode>
        <EventComponent />
      </StrictMode>,
    );

    await act(async () => {
      mountedLookup.resolve(makeResolveResponse(mountedInternalID));
      await Promise.all(fixtures.pendingFetches);
    });

    expect(fixtures.navigate).toHaveBeenCalled();
    const call = fixtures.navigate.mock.calls[0]?.[0] as {
      search: (prev: Record<string, unknown>) => Record<string, unknown>;
      replace: boolean;
    };
    expect(call.replace).toBe(true);
    expect(call.search({ eventID: mountedExternalID })).toEqual({
      eventID: mountedInternalID,
    });

    mountedView.unmount();

    // Now verify that a real unmount under StrictMode still suppresses navigation.
    fixtures.navigate.mockReset();
    fixtures.pendingFetches = [];
    const unmountedExternalID = 'ext-strict-unmount-2';
    const unmountedInternalID = '01M9XDC0TSDX8W5S7ABRWN9JV4';
    const unmountedLookup =
      createDeferred<ReturnType<typeof makeResolveResponse>>();

    fixtures.request.mockImplementation(
      (_doc: unknown, vars: { celQuery?: string; eventID?: string }) => {
        if (vars.celQuery) {
          return unmountedLookup.promise;
        }
        return Promise.resolve(
          makeEventResponse(vars.eventID ?? unmountedInternalID),
        );
      },
    );

    setEventID(unmountedExternalID);
    const unmountedView = render(
      <StrictMode>
        <EventComponent />
      </StrictMode>,
    );

    unmountedView.unmount();

    await act(async () => {
      unmountedLookup.resolve(makeResolveResponse(unmountedInternalID));
      await Promise.all(fixtures.pendingFetches);
    });

    expect(fixtures.navigate).not.toHaveBeenCalled();
  });
});
