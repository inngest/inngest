import type { Features } from '@inngest/components/types/features';

import { graphql } from '@/gql';
import type {
  GetAccountEntitlementsQuery,
  GetHistoryLimitQuery,
} from '@/gql/graphql';
import { useCanQuery } from '@/queries/usePermissions';
import { useSkippableGraphQLQuery } from '@/utils/useGraphQLQuery';

const entitlements = graphql(`
  query GetAccountEntitlements {
    account {
      ents {
        history {
          limit
        }
      }
    }
  }
`);

const historyLimit = graphql(`
  query GetHistoryLimit {
    account {
      historyLimit
    }
  }
`);

export function useAccountFeatures() {
  const allowed = useCanQuery('accounts:read:profile');
  const fullAccount = useCanQuery('accounts:read:get');
  const res = useSkippableGraphQLQuery<
    GetAccountEntitlementsQuery | GetHistoryLimitQuery,
    Record<string, never>
  >({
    query: fullAccount ? entitlements : historyLimit,
    variables: {},
    skip: !allowed,
  });

  if (res.data) {
    const { account } = res.data;
    const limit =
      'historyLimit' in account
        ? account.historyLimit
        : account.ents.history.limit;
    const features: Features = {
      history: limit || 7,
    };

    return {
      ...res,
      data: features,
    };
  }

  return res;
}
