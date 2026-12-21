import { useInfiniteQuery } from '@tanstack/react-query';
import type { InngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { readPage, deployments, instances, now } from './fixtures';
import { describeLine, type LogRequest } from './logs';
import { fetchLogPage, LogReadError } from './restLogs';

export type LogSource =
  | 'sample'
  | { environmentID: string; apiFetch: InngestAPIFetch };

const day = 86400000;
// [oldest, newest] offsets from the start of a fresh read.
export const logWindows = {
  'Last 5 minutes': [300000, 0],
  'Last hour': [3600000, 0],
  'Last 24 hours': [day, 0],
  'Last 7 days': [7 * day, 0],
  '7–14 days ago': [14 * day, 7 * day],
  '14–21 days ago': [21 * day, 14 * day],
  '21–28 days ago': [28 * day, 21 * day],
  '28–30 days ago': [30 * day, 28 * day],
} as const;
export type LogWindow = keyof typeof logWindows;
type NextPage = { cursor: string; anchor: number };

export function useComputeLogs({
  source,
  deploymentStart,
  period,
  errorsOnly,
  paused,
  ...filters
}: Omit<LogRequest, 'start' | 'end' | 'instanceIDs'> & {
  source: LogSource;
  deploymentStart?: number;
  period: LogWindow;
  errorsOnly: boolean;
  paused: boolean;
}) {
  const sample = source === 'sample';
  const [fromOffset, untilOffset] = logWindows[period];
  // Historical windows never advance. Avoid automatically repeating slow
  // searches or refetching an entire cursor chain while it is being read.
  const canPoll = (pages: number) =>
    !sample &&
    !untilOffset &&
    !filters.search &&
    pages <= 1 &&
    (deploymentStart === undefined ||
      Date.now() - deploymentStart + 60000 < 7 * day);
  const query = useInfiniteQuery({
    queryKey: [
      'compute',
      'logs',
      sample ? 'sample' : source.environmentID,
      period,
      deploymentStart,
      filters,
      sample && errorsOnly,
    ],
    initialPageParam: undefined as NextPage | undefined,
    queryFn: async ({ pageParam, signal }) => {
      // Freeze both bounds across cursors. A refresh starts a new window
      // and rereads late arrivals, including lines with identical timestamps.
      const anchor = pageParam?.anchor ?? (sample ? now : Date.now());
      const start =
        deploymentStart === undefined
          ? anchor - fromOffset
          : Math.max(
              anchor - 30 * day,
              Math.min(deploymentStart - 60000, anchor - 60000),
            );
      const request = {
        ...filters,
        start,
        end:
          deploymentStart === undefined
            ? anchor - untilOffset
            : Math.min(anchor, start + 7 * day),
      };
      const page = sample
        ? readPage(request, pageParam?.cursor, errorsOnly)
        : await fetchLogPage(
            source.apiFetch,
            request,
            signal,
            pageParam?.cursor,
            deploymentStart !== undefined,
          );
      return { ...page, request, anchor };
    },
    getNextPageParam: ({ nextCursor, anchor }) =>
      nextCursor ? { cursor: nextCursor, anchor } : undefined,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    gcTime: 0,
    refetchInterval: ({ state }) =>
      paused || state.error || !canPoll(state.data?.pages.length ?? 0)
        ? false
        : 10000,
  });
  const pages = query.data?.pages;
  const loaded = pages?.flatMap((page) => page.lines) ?? [];
  const lines =
    errorsOnly && !sample
      ? loaded.filter((line) => describeLine(line).error)
      : loaded;
  return {
    ...query,
    pollingAvailable: !query.isError && canPoll(pages?.length ?? 0),
    request: pages?.[0]?.request,
    instances: sample
      ? instances
      : Array.from(new Set(loaded.map((line) => line.instanceID))),
    builds: sample ? deployments.map((d) => d.buildID) : [],
    lines,
    errorMessage:
      query.error instanceof LogReadError
        ? query.error.message
        : 'Unable to load logs. Try refreshing.',
  };
}
