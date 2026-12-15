import type { Features } from '@inngest/components/types/features';

import { graphql } from '@/gql';
import { useCanQuery } from '@/queries/usePermissions';
import { useSkippableGraphQLQuery } from '@/utils/useGraphQLQuery';

const query = graphql(`
  query GetHistoryLimit {
    account {
      historyLimit
    }
  }
`);

export function useAccountFeatures() {
  const allowed = useCanQuery('accounts:read:profile');
  const res = useSkippableGraphQLQuery({
    query,
    variables: {},
    skip: !allowed,
  });

  if (res.data) {
    const features: Features = {
      history: res.data.account.historyLimit || 7,
    };

    return {
      ...res,
      data: features,
    };
  }

  return res;
}
