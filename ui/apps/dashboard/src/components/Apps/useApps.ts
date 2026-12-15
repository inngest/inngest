import { methodTypes } from '@inngest/components/types/app';
import type { Function } from '@inngest/components/types/function';
import {
  transformFramework,
  transformLanguage,
  transformPlatform,
} from '@inngest/components/utils/appsParser';
import { useQuery } from '@tanstack/react-query';
import { useClient } from 'urql';

import { graphql } from '@/gql';
import { useCanQuery } from '@/queries/usePermissions';
import { type AppsQuery } from '@/gql/graphql';

export type FlattenedApp = Omit<
  AppsQuery['environment']['apps'][number],
  'latestSync' | 'functions'
> & {
  __typename?: 'App';
  /** True for serve apps deployed on Inngest Compute (method INNGEST_SERVE). */
  isDeployedOnInngest?: boolean;
  lastSyncedAt?: Date;
  error?: string | null;
  framework?: string | null;
  platform?: string | null;
  sdkLanguage?: string;
  sdkVersion?: string;
  status?: string;
  url?: string | null;
  functions?: Function[];
};

const query = graphql(`
  query Apps($envID: ID!, $filter: AppsFilter!, $includeFunctions: Boolean!) {
    environment: workspace(id: $envID) {
      apps(filter: $filter) {
        id
        externalID
        functionCount
        isArchived
        name
        method
        isParentArchived
        sdkFeatureReadiness {
          aiMetadataExtraction {
            ready
            reason
          }
          extendedTraces {
            ready
            reason
          }
        }
        latestSync {
          error
          framework
          id
          lastSyncedAt
          platform
          sdkLanguage
          sdkVersion
          status
          url
        }
        functions @include(if: $includeFunctions) {
          id
          name
          slug
          triggers {
            type
            value
          }
        }
      }
    }
  }
`);

export function useApps({
  envID,
  isArchived,
  userId,
}: {
  envID: string;
  isArchived: boolean;
  userId: string | null | undefined;
}) {
  const client = useClient();
  const includeFunctions = useCanQuery(
    'functions:read:list',
    'functions:read:get',
  );

  return useQuery({
    queryKey: ['apps', envID, isArchived, userId, includeFunctions],
    queryFn: async () => {
      const result = await client
        .query(
          query,
          { envID, filter: { archived: isArchived }, includeFunctions },
          { requestPolicy: 'network-only' },
        )
        .toPromise();

      if (result.error) {
        throw result.error;
      }

      if (result.data) {
        // We are flattening the latestSync data to match the structure used in the DevServer
        const apps = result.data.environment.apps
          .map(({ latestSync, functions, ...app }) => {
            const latestSyncData: Omit<
              FlattenedApp,
              keyof typeof app | 'functions'
            > = latestSync
              ? {
                  lastSyncedAt: new Date(latestSync.lastSyncedAt),
                  error: latestSync.error,
                  framework: transformFramework(latestSync.framework),
                  platform: transformPlatform(latestSync.platform),
                  sdkLanguage: transformLanguage(latestSync.sdkLanguage),
                  sdkVersion: latestSync.sdkVersion,
                  status: latestSync.status,
                  url: latestSync.url,
                }
              : {
                  lastSyncedAt: undefined,
                  error: undefined,
                  framework: undefined,
                  platform: undefined,
                  sdkLanguage: undefined,
                  sdkVersion: undefined,
                  status: undefined,
                  url: undefined,
                };

            // If this is of type "API", the app URL is actually
            // just the app name.  This is the domain name that the
            // app operates under.  For these, setting the latestSycnData's
            // URL is fine and makes this show correctly in our app.
            if (app.method === methodTypes.Api) {
              latestSyncData.url = app.name;
            }

            return {
              ...app,
              ...latestSyncData,
              // Only serve apps deployed on Inngest Compute sync with this
              // method. Hosted connect apps report CONNECT, like self-hosted
              // ones, so they don't get the pill yet.
              isDeployedOnInngest: app.method === methodTypes.InngestServe,
              functions: functions?.map((fn) => ({
                ...fn,
                triggers: fn.triggers,
              })),
              __typename: 'App' as const,
            };
          })
          .filter(
            (app) =>
              app.lastSyncedAt ||
              app.method === methodTypes.Api ||
              app.method === methodTypes.InngestServe,
          );

        return apps;
      }
      return [];
    },
    refetchInterval: 2000,
  });
}
