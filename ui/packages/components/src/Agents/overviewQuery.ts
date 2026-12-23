// Insights SQL and time buckets for an agent's Overview. The thread set is the
// one the lists use, so the numbers agree with them.
import {
  listed,
  quote,
  sinceSql,
  startedByAgent,
  stepCostSql,
  type ThreadFilters,
  type ThreadsScope,
} from './threadsQuery';
import type { ThreadStatus } from './types';

export type BucketUnit = 'minute' | 'hour' | 'day' | 'week' | 'month';
export type BucketStep = { count: number; unit: BucketUnit };

const unitMs: Record<BucketUnit, number> = {
  minute: 60_000,
  hour: 3_600_000,
  day: 86_400_000,
  week: 604_800_000,
  month: 2_592_000_000,
};

const steps: BucketStep[] = [
  { count: 1, unit: 'minute' },
  { count: 2, unit: 'minute' },
  { count: 5, unit: 'minute' },
  { count: 15, unit: 'minute' },
  { count: 1, unit: 'hour' },
  { count: 3, unit: 'hour' },
  { count: 6, unit: 'hour' },
  { count: 1, unit: 'day' },
  { count: 1, unit: 'week' },
  { count: 1, unit: 'month' },
];

const windows: Record<string, { span: number; step: BucketStep }> = {
  '1h': { span: 3_600_000, step: { count: 2, unit: 'minute' } },
  '24h': { span: 86_400_000, step: { count: 1, unit: 'hour' } },
  '7d': { span: 604_800_000, step: { count: 6, unit: 'hour' } },
};

// For all time, the finest step that needs no more than about 30 bars.
export function bucketStep(time: string, spanMs: number): BucketStep {
  return (
    windows[time]?.step ??
    steps.find((step) => spanMs / (step.count * unitMs[step.unit]) <= 30) ??
    steps[steps.length - 1]!
  );
}

// The start of the bucket holding `at`, on the reader's clock.
function floorTo(at: Date, { count, unit }: BucketStep): Date {
  const d = new Date(at);
  if (unit === 'minute') d.setMinutes(d.getMinutes() - (d.getMinutes() % count), 0, 0);
  else d.setMinutes(0, 0, 0);
  if (unit === 'hour') d.setHours(d.getHours() - (d.getHours() % count));
  if (unit === 'day' || unit === 'week' || unit === 'month') d.setHours(0);
  if (unit === 'week') d.setDate(d.getDate() - ((d.getDay() + 6) % 7));
  if (unit === 'month') d.setDate(1);
  return d;
}

function after(at: Date, { count, unit }: BucketStep): Date {
  const d = new Date(at);
  if (unit === 'minute' || unit === 'hour') d.setTime(d.getTime() + count * unitMs[unit]);
  else if (unit === 'day') d.setDate(d.getDate() + count);
  else if (unit === 'week') d.setDate(d.getDate() + 7 * count);
  else d.setMonth(d.getMonth() + count);
  // A clock change moves the boundary off the step.
  return unit === 'hour' && count > 1 ? floorTo(d, { count, unit }) : d;
}

export function bucketStarts(from: number, to: number, step: BucketStep): number[] {
  const starts: number[] = [];
  for (let at = floorTo(new Date(from), step); at.getTime() <= to; at = after(at, step)) {
    starts.push(at.getTime());
  }
  return starts;
}

export type Bucket = Record<ThreadStatus, number> & { start: number };

export type OverviewCountRow = { bucket: string; status: ThreadStatus; threads: number };

export function toBuckets(
  rows: OverviewCountRow[],
  time: string,
  step: BucketStep,
  first: number,
  now: number
): Bucket[] {
  const span = windows[time]?.span;
  const buckets = bucketStarts(span ? now - span : first, now, step).map(
    (start): Bucket => ({ start, Completed: 0, Running: 0, Failed: 0, Cancelled: 0 })
  );
  for (const row of rows) {
    // The database may start a bucket a clock change away from ours.
    const at = new Date(row.bucket).getTime() + 60_000;
    let index = buckets.length - 1;
    while (index > 0 && buckets[index]!.start > at) index--;
    const bucket = buckets[index];
    if (bucket) bucket[row.status] += Number(row.threads);
  }
  return buckets;
}

const asked = (filters: ThreadFilters): ThreadFilters => ({ ...filters, includeAsked: true });

// When the earliest thread was last active, for all time's first bar.
export function overviewFirstSql(scope: ThreadsScope, filters: ThreadFilters, now: number) {
  return `
SELECT min(last_activity_at) AS first
FROM (${listed(scope, asked(filters), true, now)}
)
`;
}

// Threads by status and by the bucket they were last active in.
export function overviewCountsSql(
  scope: ThreadsScope,
  filters: ThreadFilters,
  step: BucketStep,
  timeZone: string,
  now: number
) {
  return `
SELECT
  toStartOfInterval(last_activity_at, INTERVAL ${step.count} ${step.unit}, ${quote(
    timeZone
  )}) AS bucket,
  multiIf(open_runs > 0, 'Running', last_status IN ('Failed', 'Cancelled'), last_status, 'Completed') AS status,
  count() AS threads
FROM (${listed(scope, asked(filters), true, now)}
)
GROUP BY bucket, status
`;
}

// What the agent's own model calls cost in the listed threads, so it agrees
// with the agents list. Dev server only.
export function overviewCostSql(scope: ThreadsScope, filters: ThreadFilters, now: number) {
  const since = sinceSql(filters.time, now);
  const narrowed = Boolean(filters.status || filters.tool || filters.search.trim());
  const threads = `(SELECT thread FROM (${listed(scope, asked(filters), true, now)}\n))`;
  return `
SELECT ${stepCostSql} AS cost_usd
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE r.function_slug = ${quote(filters.agent)} AND s.id LIKE 'agent:model:%'${
    since ? ` AND s.started_at >= ${since}` : ''
  }${
    narrowed
      ? `\n  AND (r.sessions.id[indexOf(r.sessions.key, 'agent_session')] IN ${threads}
  OR r.sessions.id[indexOf(r.sessions.key, 'agent_thread')] IN ${threads})`
      : ''
  }
`;
}

// The agents this one asked: their thread keys end in the asker's address. Dev
// server only.
export function helpersSql(address: string, time: string, now: number) {
  const since = sinceSql(time, now);
  return `
SELECT function_slug, count() AS runs
FROM runs
WHERE has(sessions.key, 'agent_session')
  AND function_slug NOT LIKE '%-thread'
  AND ${startedByAgent()}
  AND arrayElement(splitByChar('.', sessions.id[indexOf(sessions.key, 'agent_thread')]), -1) = ${quote(
    encodeURIComponent(address)
  )}${since ? `\n  AND queued_at >= ${since}` : ''}
GROUP BY function_slug
ORDER BY runs DESC, function_slug
`;
}
