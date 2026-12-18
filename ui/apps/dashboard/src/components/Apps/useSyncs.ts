import { graphql } from '@/gql';
import { useCanQuery } from '@/queries/usePermissions';
import { useGraphQLQuery } from '@/utils/useGraphQLQuery';

const query = graphql(`
  query AppSyncs($envID: ID!, $externalAppID: String!, $includeFunctions: Boolean!) {
    environment: workspace(id: $envID) {
      app: appByExternalID(externalID: $externalAppID) {
        id
        syncs(first: 40) {
          commitAuthor
          commitHash
          commitMessage
          commitRef
          framework
          id
          lastSyncedAt
          platform
          repoURL
          sdkLanguage
          sdkVersion
          status
          syncedFunctions: deployedFunctions @include(if: $includeFunctions) {
            id
            name
            slug
          }
          url
          vercelDeploymentID
          vercelDeploymentURL
          vercelProjectID
          vercelProjectURL
        }
      }
    }
  }
`);

export const useSyncs = ({
  envID,
  externalAppID,
}: {
  envID: string;
  externalAppID: string;
}) => {
  const includeFunctions = useCanQuery('functions:read:list');
  const res = useGraphQLQuery({
    query,
    variables: { envID, externalAppID, includeFunctions },
  });

  if (res.data) {
    const { app } = res.data.environment;

    const syncs = app.syncs.map((sync) => {
      return {
        ...sync,
        lastSyncedAt: new Date(sync.lastSyncedAt),
      };
    });

    return {
      ...res,
      data: syncs,
    };
  }

  return res;
};
