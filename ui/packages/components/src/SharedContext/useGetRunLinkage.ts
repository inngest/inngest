import { useCallback } from 'react';
import { useQuery } from '@tanstack/react-query';

import { useShared } from './SharedContext';

export type GetRunLinkagePayload = {
  runID: string;
  includeFunction: boolean;
};

export type RunDeferSummary = {
  hashedDeferID: string;
  userlandDeferID: string;
  fnSlug: string;
  status: string;
  function?: { name: string; slug: string } | null;
  run: {
    id: string;
    status: string;
  } | null;
};

export type RunDeferredFromSummary = {
  runID: string;
  function?: { name: string; slug: string } | null;
  run: {
    id: string;
    status: string;
  } | null;
};

export type GetRunLinkageData = {
  defers: RunDeferSummary[];
  siblingDefers: RunDeferSummary[];
  // A batched child can descend from several parents, so this is a list.
  deferredFrom: RunDeferredFromSummary[];
};

export type GetRunLinkageResult = {
  error?: Error;
  loading: boolean;
  data?: GetRunLinkageData;
};

type UseGetRunLinkageOptions = {
  runID?: string;
  refetchInterval?: number;
  enabled?: boolean;
};

export const useGetRunLinkage = ({
  runID,
  refetchInterval,
  enabled = true,
}: UseGetRunLinkageOptions) => {
  const shared = useShared();
  const includeFunction = !shared.cloud || !!shared.can?.('functions:read:get');

  const queryResult = useQuery({
    queryKey: ['run-linkage', runID, includeFunction],
    queryFn: useCallback(async () => {
      if (!runID || !shared.getRunLinkage) {
        return undefined;
      }
      const result = await shared.getRunLinkage({ runID, includeFunction });
      if (result.error) {
        throw result.error;
      }
      return result.data;
    }, [shared.getRunLinkage, runID, includeFunction]),
    refetchInterval,
    enabled: enabled && Boolean(shared.getRunLinkage),
  });

  return {
    data: queryResult.data,
    loading: queryResult.isPending,
    error: queryResult.error,
    refetch: queryResult.refetch,
  };
};
