import type { Features } from '@inngest/components/types/features';

import { graphql } from '@/gql';
import { useCanQuery } from '@/queries/usePermissions';
import { useSkippableGraphQLQuery } from '@/utils/useGraphQLQuery';

const query = graphql(`
  query GetAccountEntitlements {
    account {
      entitlements: ents {
        history {
          limit
        }
      }
    }
  }
`);

export function useAccountFeatures() {
  const allowed = useCanQuery('accounts:read:get');
  const res = useSkippableGraphQLQuery({
    query,
    variables: {},
    skip: !allowed,
  });

  if (res.data) {
    const features: Features = {
      history: res.data.account.entitlements.history.limit || 7,
    };

    return {
      ...res,
      data: features,
    };
  }

  return res;
}
