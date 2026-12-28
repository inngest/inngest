// Register browser-consumed flags here. Before merging a new entry, enable
// "SDKs using client-side ID" for the flag in LaunchDarkly.
export const clientFeatureFlags = [
  'advanced-observability',
  'ai-overview-dashboard',
  // Dev-server only: served by the devserver's /dev features map, not LaunchDarkly.
  'clickhouse-insights',
  'clickhouse-reads',
  'clickhouse-sessions',
  'connect-worker-concurrency-metrics',
  'dashboard-rbac',
  'dedicated-slack-channel',
  // Dev-server only: served by the devserver's /dev features map, not LaunchDarkly.
  'duckdb-insights',
  'duckdb-reads',
  'enable-step-metadata',
  'hobby-execution-limit-ui',
  'incident-banner',
  'insights-charts',
  'legacy-scores-page-enabled',
  'overdue-invoice-banner',
  'polling-disabled',
  'supabase-integration',
  'webhook-failure-rows',
] as const;

export type ClientFeatureFlagKey = (typeof clientFeatureFlags)[number];
