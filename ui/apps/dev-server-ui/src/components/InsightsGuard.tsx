import type { ReactNode } from 'react';
import { useBooleanFlag } from '@inngest/components/SharedContext/useBooleanFlag';
import { Navigate } from '@tanstack/react-router';

// InsightsGuard renders its children only when the dev server has Insights
// enabled ("duckdb-insights" or "clickhouse-insights").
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

// SessionsGuard renders its children when either DuckDB or ClickHouse is alive
// ("duckdb-insights" or "clickhouse-sessions"). ClickHouse Sessions reads via
// Handle.Read, so it remains available in remote/cloud mode even when
// --clickhouse-readonly-dsn is omitted and Insights SQL is disabled.
export function SessionsGuard({ children }: { children: ReactNode }) {
  const { booleanFlag } = useBooleanFlag();
  const duckdb = booleanFlag('duckdb-insights', false);
  const clickhouse = booleanFlag('clickhouse-sessions', false);

  if (!duckdb.isReady || !clickhouse.isReady) {
    return null;
  }
  if (!duckdb.value && !clickhouse.value) {
    return <Navigate to="/runs" replace />;
  }
  return <>{children}</>;
}
