import { useInfiniteQuery } from '@tanstack/react-query';
import { readPage, deployments, instances, now } from './fixtures';
import { windows, type WindowName, type LogRequest } from './logs';

// Replace this adapter with the cursor endpoint. A scoped instance list must
// never fall back to an account-wide request, even when the list is empty.
export function useComputeLogs({
  period,
  errorsOnly,
  ...filters
}: Omit<LogRequest, 'start' | 'end'> & {
  period: WindowName;
  errorsOnly: boolean;
}) {
  const request = {
    ...filters,
    start: now - windows[period] * 60000,
    end: now,
  };
  const query = useInfiniteQuery({
    queryKey: ['compute', 'logs', request, errorsOnly],
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) => readPage(request, pageParam, errorsOnly),
    getNextPageParam: (page) => page.nextCursor,
    retry: false,
    refetchOnWindowFocus: false,
  });
  return {
    ...query,
    request,
    instances: filters.instanceIDs ?? instances,
    builds: deployments.map((d) => d.buildID),
    lines: query.data?.pages.flatMap((page) => page.lines) ?? [],
  };
}
