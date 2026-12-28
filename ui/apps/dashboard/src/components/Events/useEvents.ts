import { useCallback } from 'react';
import { useClient } from 'urql';

import { useEnvironment } from '@/components/Environments/environment-context';
import { graphql } from '@/gql';
import { useCanQuery } from '@/queries/usePermissions';

export const eventsQuery = graphql(`
  query GetEventsV2(
    $envID: ID!
    $cursor: String
    $startTime: Time!
    $endTime: Time
    $celQuery: String = null
    $eventNames: [String!] = null
    $includeInternalEvents: Boolean = false
    $includeRuns: Boolean!
  ) {
    environment: workspace(id: $envID) {
      eventsV2(
        first: 50
        after: $cursor
        filter: {
          from: $startTime
          until: $endTime
          query: $celQuery
          eventNames: $eventNames
          includeInternalEvents: $includeInternalEvents
        }
      ) {
        edges {
          node {
            name
            id
            receivedAt
            runs @include(if: $includeRuns) {
              status
              id
              startedAt
              endedAt
              function {
                name
                slug
              }
            }
          }
        }
        totalCount
        pageInfo {
          hasNextPage
          endCursor
          hasPreviousPage
          startCursor
        }
      }
    }
  }
`);

type EventsQueryVariables = {
  eventNames: string[] | null;
  cursor: string | null;
  source?: string;
  startTime: string;
  endTime: string | null;
  celQuery?: string;
  includeInternalEvents?: boolean;
};

function useCanReadEventRuns() {
  return useCanQuery(
    'runs:read:list',
    'functions:read:get',
    'runs:read:get_trace',
  );
}

export function useEvents() {
  const includeRuns = useCanReadEventRuns();
  const envID = useEnvironment().id;
  const client = useClient();

  return useCallback(
    async ({
      cursor,
      endTime,
      eventNames,
      startTime,
      celQuery,
      includeInternalEvents,
    }: EventsQueryVariables) => {
      const result = await client
        .query(
          eventsQuery,
          {
            envID,
            startTime,
            endTime,
            cursor,
            celQuery,
            eventNames,
            includeInternalEvents,
            includeRuns,
          },
          { requestPolicy: 'network-only' },
        )
        .toPromise();

      if (result.error) {
        throw new Error(result.error.message);
      }

      if (!result.data) {
        throw new Error('no data returned');
      }

      const eventsData = result.data.environment.eventsV2;
      const events = eventsData.edges.map(({ node }) => ({
        ...node,
        receivedAt: new Date(node.receivedAt),
        runs: node.runs?.map((run) => ({
          fnName: run.function.name,
          fnSlug: run.function.slug,
          status: run.status,
          id: run.id,
          completedAt: run.endedAt ? new Date(run.endedAt) : undefined,
          startedAt: run.startedAt ? new Date(run.startedAt) : undefined,
        })),
      }));

      return {
        events,
        pageInfo: eventsData.pageInfo,
        totalCount: eventsData.totalCount,
      };
    },
    [client, envID, includeRuns],
  );
}

export const eventQuery = graphql(`
  query GetEventV2($envID: ID!, $eventID: ULID!) {
    environment: workspace(id: $envID) {
      eventV2(id: $eventID) {
        name
        id
        receivedAt
        idempotencyKey
        occurredAt
        version
        source {
          name
        }
      }
    }
  }
`);

export function useEventDetails() {
  const envID = useEnvironment().id;
  const client = useClient();

  return useCallback(
    async ({ eventID }: { eventID: string }) => {
      const result = await client
        .query(
          eventQuery,
          {
            envID,
            eventID,
          },
          { requestPolicy: 'network-only' },
        )
        .toPromise();

      if (result.error) {
        throw new Error(result.error.message);
      }

      if (!result.data) {
        throw new Error('no data returned');
      }

      const eventData = result.data.environment.eventV2;
      return {
        ...eventData,
        receivedAt: new Date(eventData.receivedAt),
        occurredAt: eventData.occurredAt
          ? new Date(eventData.occurredAt)
          : undefined,
      };
    },
    [client, envID],
  );
}

export const eventPayloadQuery = graphql(`
  query GetEventPayload($envID: ID!, $eventID: ULID!) {
    environment: workspace(id: $envID) {
      eventV2(id: $eventID) {
        raw
      }
    }
  }
`);

export function useEventPayload() {
  const envID = useEnvironment().id;
  const client = useClient();

  return useCallback(
    async ({ eventID }: { eventID: string }) => {
      const result = await client
        .query(
          eventPayloadQuery,
          {
            envID,
            eventID,
          },
          { requestPolicy: 'network-only' },
        )
        .toPromise();

      if (result.error) {
        throw new Error(result.error.message);
      }

      if (!result.data) {
        throw new Error('no data returned');
      }

      const eventData = result.data.environment.eventV2.raw;
      return { payload: eventData };
    },
    [client, envID],
  );
}

const eventRunsQuery = graphql(`
  query GetEventV2Runs($envID: ID!, $eventID: ULID!) {
    environment: workspace(id: $envID) {
      eventV2(id: $eventID) {
        name
        runs {
          status
          id
          startedAt
          endedAt
          function {
            name
            slug
          }
          trace(preview: true) {
            skipReason
            skipExistingRunID
          }
        }
      }
    }
  }
`);

export function useEventRuns() {
  const envID = useEnvironment().id;
  const client = useClient();
  const allowed = useCanReadEventRuns();

  const getRuns = useCallback(
    async ({ eventID }: { eventID: string }) => {
      const result = await client
        .query(
          eventRunsQuery,
          {
            envID,
            eventID,
          },
          { requestPolicy: 'network-only' },
        )
        .toPromise();

      if (result.error) {
        throw new Error(result.error.message);
      }

      if (!result.data) {
        throw new Error('no data returned');
      }

      const eventData = result.data.environment.eventV2;
      return {
        ...eventData,
        runs: eventData.runs.map((run) => ({
          fnName: run.function.name,
          fnSlug: run.function.slug,
          status: run.status,
          id: run.id,
          completedAt: run.endedAt ? new Date(run.endedAt) : undefined,
          startedAt: run.startedAt ? new Date(run.startedAt) : undefined,
          skipReason: run.trace?.skipReason ?? undefined,
          skipExistingRunID: run.trace?.skipExistingRunID ?? undefined,
        })),
      };
    },
    [client, envID],
  );
  return allowed ? getRuns : undefined;
}
