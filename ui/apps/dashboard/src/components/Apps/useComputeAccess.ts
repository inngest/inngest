import { useQuery as useGraphQLQuery } from 'urql';
import { ComputeVerificationDocument } from '@/components/ComputeVerification/operations';

export function useComputeAccessState(enabled: boolean, accountID: unknown) {
  const checkAccess = enabled && typeof accountID === 'string';
  const [access] = useGraphQLQuery({
    query: ComputeVerificationDocument,
    pause: !checkAccess,
    requestPolicy: 'network-only',
  });
  const account = access.data?.account;
  const status = account?.computeVerification?.status;
  const compute =
    checkAccess &&
    !access.fetching &&
    !access.error &&
    account?.id === accountID &&
    (status === 'REQUIRED' || status === 'VERIFIED')
      ? { accountID: account.id, status }
      : null;
  return { compute, isPending: checkAccess && !!access.fetching };
}

/** The verify page for an account the compute cards show, as Sandboxes links it. */
export function computeVerifyHref(accountID: string) {
  const query = new URLSearchParams({
    account_id: accountID,
    source: 'dashboard',
  });
  return `/verify?${query}`;
}

export function useComputeAccess(enabled: boolean, accountID: unknown) {
  return useComputeAccessState(enabled, accountID).compute;
}
