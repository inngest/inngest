import { parseSearchWith, stringifySearchWith } from '@tanstack/react-router';

import { client } from '@/store/baseApi';

// Crockford Base32 26-char ULID (first char 0-7 to stay within 128 bits).
const ULID_RE = /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/i;

const RESOLVE_EVENT_BY_EXTERNAL_ID_QUERY = `
  query ResolveEventByExternalID($celQuery: String!) {
    eventsV2(
      first: 1
      filter: {
        from: "1970-01-01T00:00:00Z"
        query: $celQuery
        includeInternalEvents: true
      }
    ) {
      edges {
        node {
          id
        }
      }
    }
  }
`;

type ResolveEventResponse = {
  eventsV2: {
    edges: Array<{ node: { id: string } }>;
  };
};

export type ExternalEventResolver = (
  externalID: string,
) => Promise<string | null>;

// Coalesce concurrent fallback lookups triggered in parallel by EventDetails'
// details / payload / runs fetches for the same external event ID.
const inFlightLookups = new Map<string, Promise<string | null>>();

export function isULID(value: string): boolean {
  return ULID_RE.test(value);
}

const defaultParseSearch = parseSearchWith(JSON.parse);
// The parser makes strings like "88121" go out quoted, so they come back as strings.
const defaultStringifySearch = stringifySearchWith(JSON.stringify, JSON.parse);

// parseDevServerSearch wraps TanStack Router's default JSON search parser
// while preserving `eventID` as its exact raw string so numeric-looking
// external IDs (e.g. "12345", "1e5", "1.0", "9007199254740993", "true",
// "null") are never coerced or rounded before route components read them.
export function parseDevServerSearch(
  searchStr: string,
): Record<string, unknown> {
  const parsed = defaultParseSearch(searchStr) as Record<string, unknown>;
  const rawEventID = new URLSearchParams(searchStr).get('eventID');
  if (rawEventID !== null) {
    parsed.eventID = rawEventID;
  }
  return parsed;
}

// stringifyDevServerSearch serializes `eventID` as an unquoted raw string
// query parameter so round-tripping through TanStack Router never wraps
// numeric-looking eventIDs in JSON quotes or normalizes them.
export function stringifyDevServerSearch(
  search: Record<string, unknown>,
): string {
  if (typeof search.eventID !== 'string') {
    return defaultStringifySearch(search);
  }
  const { eventID, ...rest } = search;
  const restStr = defaultStringifySearch(rest);
  const params = new URLSearchParams(
    restStr.startsWith('?') ? restStr.slice(1) : restStr,
  );
  params.set('eventID', eventID);
  const serialized = params.toString();
  return serialized ? `?${serialized}` : '';
}

// readEventIDSearchParam returns the raw string eventID query param even when
// TanStack Router's JSON.parse search parser coerced a numeric/boolean/null
// external event ID (e.g. "12345", "1e5", "true", "null") to a non-string.
export function readEventIDSearchParam(
  parsedEventID: string | undefined,
  searchStr: string,
): string | undefined {
  if (parsedEventID) {
    return parsedEventID;
  }
  const raw = new URLSearchParams(searchStr).get('eventID');
  return raw || undefined;
}

export function isEventNotFoundError(error: unknown): boolean {
  if (!error || typeof error !== 'object') return false;
  if (
    'message' in error &&
    typeof (error as { message: unknown }).message === 'string' &&
    (error as { message: string }).message
      .toLowerCase()
      .includes('event not found')
  ) {
    return true;
  }
  const respErrors = (
    error as { response?: { errors?: Array<{ message?: unknown }> } }
  ).response?.errors;
  if (Array.isArray(respErrors)) {
    return respErrors.some(
      (e) =>
        typeof e?.message === 'string' &&
        e.message.toLowerCase().includes('event not found'),
    );
  }
  return false;
}

export async function defaultResolveExternalEventID(
  externalID: string,
): Promise<string | null> {
  const celQuery = `event.id == ${JSON.stringify(externalID)}`;
  const data = await client.request<ResolveEventResponse>(
    RESOLVE_EVENT_BY_EXTERNAL_ID_QUERY,
    { celQuery },
  );
  return data.eventsV2.edges[0]?.node.id ?? null;
}

function resolveCoalesced(
  externalID: string,
  resolveFn: ExternalEventResolver,
): Promise<string | null> {
  const existing = inFlightLookups.get(externalID);
  if (existing) return existing;

  const promise = resolveFn(externalID).finally(() => {
    inFlightLookups.delete(externalID);
  });
  inFlightLookups.set(externalID, promise);
  return promise;
}

// withExternalEventIDFallback lets /event?eventID=<id> accept both Inngest's
// internal ULID and an external event.id / idempotency key (such as
// insights_events.id or runs.inputs[*].id for invoked/finished/custom-id
// events). Normal internal ULIDs take the direct path with zero extra queries.
export async function withExternalEventIDFallback<T>(
  eventID: string,
  fetchByInternalID: (internalID: string) => Promise<T>,
  options?: {
    onResolved?: (internalID: string, requestedEventID: string) => void;
    resolveExternalID?: ExternalEventResolver;
  },
): Promise<T> {
  const resolveFn = options?.resolveExternalID ?? defaultResolveExternalEventID;

  if (!isULID(eventID)) {
    const resolved = await resolveCoalesced(eventID, resolveFn);
    if (!resolved) {
      throw new Error(`event not found: ${eventID}`);
    }
    options?.onResolved?.(resolved, eventID);
    return fetchByInternalID(resolved);
  }

  try {
    return await fetchByInternalID(eventID);
  } catch (err) {
    if (!isEventNotFoundError(err)) {
      throw err;
    }
    let resolved: string | null = null;
    try {
      resolved = await resolveCoalesced(eventID, resolveFn);
    } catch {
      throw err;
    }
    if (!resolved || resolved === eventID) {
      throw err;
    }
    options?.onResolved?.(resolved, eventID);
    return fetchByInternalID(resolved);
  }
}
