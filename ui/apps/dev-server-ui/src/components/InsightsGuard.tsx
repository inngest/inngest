import type { ReactNode } from 'react';
import { useBooleanFlag } from '@inngest/components/SharedContext/useBooleanFlag';
import { Navigate } from '@tanstack/react-router';

// InsightsGuard renders its children only when the dev server runs w/ --duckdb
// ("duckdb-insights") or --clickhouse ("clickhouse-insights"). The Insights
// and Sessions resolvers reject every request w/o one of them, so a direct
// link to those pages redirects to the runs page instead of mounting a page
// that can only error.
export function InsightsGuard({ children }: { children: ReactNode }) {
  const { booleanFlag } = useBooleanFlag();
  const duckdb = booleanFlag('duckdb-insights', false);
  const clickhouse = booleanFlag('clickhouse-insights', false);

  if (!duckdb.isReady || !clickhouse.isReady) {
    return null;
  }
  if (!duckdb.value && !clickhouse.value) {
    return <Navigate to="/runs" replace />;
  }
  return <>{children}</>;
}
