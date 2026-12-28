import {
  transformFramework,
  transformLanguage,
  transformPlatform,
} from '@inngest/components/utils/appsParser';

import { graphql } from '@/gql';
import { useCanQuery } from '@/queries/usePermissions';
import { useGraphQLQuery } from '@/utils/useGraphQLQuery';

const query = graphql(`
  query App($envID: ID!, $externalAppID: String!, $includeFunctions: Boolean!) {
    environment: workspace(id: $envID) {
      app: appByExternalID(externalID: $externalAppID) {
        id
        externalID
        functions @include(if: $includeFunctions) {
          id
          name
          slug
          triggers {
            type
            value
          }
        }
        appVersion
        name
        method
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
          commitAuthor
          commitHash
          commitMessage
          commitRef
          error
          framework
          id
          lastSyncedAt
          platform
          repoURL
          sdkLanguage
          sdkVersion
          status
          url
          vercelDeploymentID
          vercelDeploymentURL
          vercelProjectID
          vercelProjectURL
          appVersion
        }
      }
    }
  }
`);

export const useApp = ({
  envID,
  externalAppID,
}: {
  envID: string;
  externalAppID: string;
}) => {
  const includeFunctions = useCanQuery(
    'functions:read:list',
    'functions:read:get',
  );
  const res = useGraphQLQuery({
    pollIntervalInMilliseconds: 10_000,
    query,
    variables: { envID, externalAppID, includeFunctions },
  });

  if (res.data) {
    const { app } = res.data.environment;
    let latestSync = null;
    if (app.latestSync) {
      latestSync = {
        ...app.latestSync,
        lastSyncedAt: new Date(app.latestSync.lastSyncedAt),
        framework: transformFramework(app.latestSync.framework),
        platform: transformPlatform(app.latestSync.platform),
        sdkLanguage: transformLanguage(app.latestSync.sdkLanguage),
      };
    }

    return {
      ...res,
      data: {
        ...app,
        latestSync,
      },
    };
  }

  return { ...res, data: undefined };
};
