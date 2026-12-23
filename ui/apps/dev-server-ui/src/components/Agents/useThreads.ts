import {
  devServerThreadsScope,
  threadCostSql,
  totalCostSql,
  type ThreadCostRow,
  threadToolCallsSql,
  threadTotalsSql,
  threadsSql,
  toThreadSummaries,
  toThreadTotals,
  type ThreadFilters,
  type ThreadSort,
  type ThreadToolsRow,
  type ThreadTotals,
  type ThreadTotalsRow,
  type ThreadsRow,
} from '@inngest/components/Agents/threadsQuery';
import type { ThreadSummary } from '@inngest/components/Agents/types';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import { useRouterState } from '@tanstack/react-router';
import { useLayoutEffect, useRef, useState } from 'react';

import { ifChanged } from './ifChanged';
import { queryInsights } from './insights';

export function useThreads(filters: ThreadFilters, sort: ThreadSort) {
  return useQuery({
    queryKey: ['agents', 'threads', filters, sort],
    queryFn: (context) =>
      ifChanged(
        context,
        async (): Promise<{
          threads: ThreadSummary[];
          totals: ThreadTotals;
          view: string;
        }> => {
          const now = Date.now();
          const scope = devServerThreadsScope;
          // An agent's page shows no cards, so nothing there needs the total cost.
          const own = filters.includeAsked;
          const [rows, totals, totalCost] = await Promise.all([
            queryInsights<ThreadsRow>(threadsSql(scope, filters, sort, now)),
            queryInsights<ThreadTotalsRow>(
              threadTotalsSql(scope, filters, now),
            ),
            // Cost reads step output as JSON; the list stands without it.
            own
              ? []
              : queryInsights<{ cost_usd: number }>(
                  totalCostSql(scope, filters, now),
                ).catch(() => []),
          ]);
          // A thread another agent started is read by its own key, the rest whole.
          const read = async (asked: boolean) => {
            const keys = rows
              .filter((row) => Boolean(row.parent_thread) === asked)
              .map((row) => row.thread);
            if (keys.length === 0) return [[], []] as const;
            return Promise.all([
              queryInsights<ThreadToolsRow>(
                threadToolCallsSql(scope, keys, asked),
              ),
              queryInsights<ThreadCostRow>(
                threadCostSql(scope, keys, asked),
              ).catch(() => []),
            ]);
          };
          const [whole, asked] = await Promise.all([read(false), read(true)]);
          return {
            view: JSON.stringify([filters, sort]),
            threads: toThreadSummaries(
              rows,
              [...whole[0], ...asked[0]],
              [...whole[1], ...asked[1]],
            ),
            totals: toThreadTotals(totals[0], totalCost[0]?.cost_usd),
          };
        },
      ),
    placeholderData: keepPreviousData,
    refetchInterval: 2000,
    retry: false,
  });
}

// The request client appends the whole request to its message.
export function shortError(error: Error): Error {
  return new Error(error.message.split(': {"response"')[0]);
}

const scrollPositions = new Map<string, number>();

// The list scrolls inside the page, which the router does not restore on Back.
// Positions are kept per history entry, so a fresh visit starts at the top.
export function useScrollMemory() {
  const key = useRouterState({
    select: (s) => s.location.state.__TSR_key ?? s.location.href,
  });
  const path = useRouterState({ select: (s) => s.location.pathname });
  const [element, setElement] = useState<HTMLDivElement | null>(null);
  const shown = useRef<{ element: Element; path: string }>();
  useLayoutEffect(() => {
    if (!element) return;
    const saved = scrollPositions.get(key);
    let restoring: MutationObserver | undefined;
    const settle = () => {
      restoring?.disconnect();
      restoring = undefined;
    };
    const restore = () => {
      element.scrollTop = saved ?? 0;
      if (element.scrollTop >= (saved ?? 0)) settle();
    };
    const save = () => {
      if (!restoring) scrollPositions.set(key, element.scrollTop);
    };
    // The page being left is still here when the address changes, and its place
    // must not be taken for the next one's.
    const moved =
      shown.current?.element === element && shown.current.path !== path;
    shown.current = { element, path };
    if (saved === undefined) {
      if (moved) element.scrollTop = 0;
      save();
    } else {
      // The rows may arrive after the page: try again until it is tall enough.
      restoring = new MutationObserver(restore);
      restoring.observe(element, { childList: true, subtree: true });
      restore();
    }
    // The person scrolling wins over the restore.
    const inputs = ['wheel', 'pointerdown', 'keydown'] as const;
    for (const type of inputs) element.addEventListener(type, settle);
    element.addEventListener('scroll', save, { passive: true });
    return () => {
      settle();
      for (const type of inputs) element.removeEventListener(type, settle);
      element.removeEventListener('scroll', save);
    };
  }, [element, key, path]);
  return setElement;
}
