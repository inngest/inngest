import { useCallback } from 'react';
import type {
  GetRunPayload,
  GetRunResult,
} from '@inngest/components/SharedContext/useGetRun';
import { useClient } from 'urql';

import { useEnvironment } from '@/components/Environments/environment-context';
import { getFragmentData, graphql } from '@/gql';

const traceDetailsFragment = graphql(`
  fragment TraceDetails on RunTraceSpan {
    name
    status
    attempts
    queuedAt
    scheduledAt
    startedAt
    endedAt
    isRoot
    isUserland
    userlandSpan {
      spanName
      spanKind
      serviceName
      scopeName
      scopeVersion
      spanAttrs
      resourceAttrs
    }
    metadata {
      kind
      scope
      values
      updatedAt
    }
    outputID
    stepID
    spanID
    groupID
    stepOp
    stepType
    groupKind
    origin
    stepInfo {
      __typename
      ... on InvokeStepInfo {
        triggeringEventID
        functionID
        timeout
        returnEventID
        runID
        timedOut
      }
      ... on SleepStepInfo {
        sleepUntil
      }
      ... on WaitForEventStepInfo {
        eventName
        expression
        timeout
        foundEventID
        timedOut
      }
    }
    response {
      statusCode
      headers
    }
  }
`);

// Cloud caps query complexity at 600 (`ComplexityLimit` in the monorepo's
// pkg/config/appconfig/appconfig.go). Each level costs ~65, so these 5 levels
// cost ~324 of it. Deeper spans (extra machines, command retries, failed
// attempts in CI traces) aren't shown until span children are loaded lazily.
// The budget is checked in src/gql/runTraceComplexity.test.ts.
const query = graphql(`
  query GetRunTrace($envID: ID!, $runID: String!, $preview: Boolean, $includeFunction: Boolean!, $includeApp: Boolean!) {
    workspace(id: $envID) {
      run(runID: $runID) {
        function @include(if: $includeFunction) {
          app @include(if: $includeApp) {
            name
            externalID
          }
          id
          name
          slug
        }
        status
        trace(preview: $preview) {
          ...TraceDetails
          childrenSpans {
            ...TraceDetails
            childrenSpans {
              ...TraceDetails
              childrenSpans {
                ...TraceDetails
                childrenSpans {
                  ...TraceDetails
                }
              }
            }
          }
        }
      }
    }
  }
`);

export function useGetRun() {
  const envID = useEnvironment().id;
  const client = useClient();

  return useCallback(
    async ({
      runID,
      preview,
      includeApp,
      includeFunction,
    }: GetRunPayload): Promise<GetRunResult> => {
      const result = await client
        .query(
          query,
          {
            envID,
            runID,
            preview: preview ?? false,
            includeApp,
            includeFunction,
          },
          { requestPolicy: 'network-only' },
        )
        .toPromise();

      if (result.error) {
        return {
          loading: false,
          error: result.error,
          data: undefined,
        };
      }

      if (!result.data) {
        return {
          loading: false,
          error: new Error('no data returned'),
          data: undefined,
        };
      }

      const { run } = result.data.workspace;
      if (!run) {
        return {
          loading: false,
          error: new Error('missing run'),
          data: undefined,
        };
      }

      const fn = run.function;
      const trace = getFragmentData(traceDetailsFragment, run.trace);

      if (!trace) {
        return {
          loading: false,
          error: new Error('missing trace'),
          data: undefined,
        };
      }

      return {
        loading: false,
        error: undefined,
        data: {
          ...run,
          app: fn?.app,
          id: runID,
          fn,
          trace,
        },
      };
    },
    [envID, client],
  );
}
