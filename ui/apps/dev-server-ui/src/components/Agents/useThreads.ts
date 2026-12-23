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
import { useLayoutEffect, useState } from 'react';

import { queryInsights } from './insights';

export function useThreads(filters: ThreadFilters, sort: ThreadSort) {
  return useQuery({
    queryKey: ['agents', 'threads', filters, sort],
    queryFn: async (): Promise<{
      threads: ThreadSummary[];
      totals: ThreadTotals;
    }> => {
      const now = Date.now();
      const scope = devServerThreadsScope;
      const [rows, totals, totalCost] = await Promise.all([
        queryInsights<ThreadsRow>(threadsSql(scope, filters, sort, now)),
        queryInsights<ThreadTotalsRow>(threadTotalsSql(scope, filters, now)),
        // Cost reads step output as JSON; the list stands without it.
        queryInsights<{ cost_usd: number }>(
          totalCostSql(scope, filters, now),
        ).catch(() => []),
      ]);
      const keys = rows.map((row) => row.thread);
      const [tools, costs] =
        keys.length > 0
          ? await Promise.all([
              queryInsights<ThreadToolsRow>(threadToolCallsSql(scope, keys)),
              queryInsights<ThreadCostRow>(threadCostSql(scope, keys)).catch(
                () => [],
              ),
            ])
          : [[], []];
      return {
        threads: toThreadSummaries(rows, tools, costs),
        totals: toThreadTotals(totals[0], totalCost[0]?.cost_usd),
      };
    },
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
  const [element, setElement] = useState<HTMLDivElement | null>(null);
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
    if (saved === undefined) save();
    else {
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
  }, [element, key]);
  return setElement;
}
