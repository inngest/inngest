import type { QueryClient, QueryKey } from '@tanstack/react-query';

import { queryInsights } from './insights';

// Windows slide on even when nothing runs, so an answer is not kept for longer.
const keepMs = 30_000;
const pulseMs = 1000;

const pulseSql = `
SELECT count() AS n, countIf(ended_at IS NULL) AS open, toString(max(queued_at)) AS queued,
  toString(max(started_at)) AS started, toString(max(ended_at)) AS ended
FROM runs
UNION ALL
SELECT count(), countIf(ended_at IS NULL), toString(max(run_queued_at)),
  toString(max(started_at)), toString(max(ended_at))
FROM step_attempts`;

let pulse: { at: number; value: Promise<string> } | undefined;

// Shared by everything polling at about the same time.
function readPulse(): Promise<string> {
  if (!pulse || Date.now() - pulse.at > pulseMs) {
    pulse = {
      at: Date.now(),
      value: queryInsights(pulseSql).then((rows) =>
        rows
          .map((row) => JSON.stringify(row))
          .sort()
          .join(),
      ),
    };
  }
  return pulse.value;
}

const seen = new Map<string, { stamp: string; at: number }>();

// Polls cheaply: `read` runs only once a run or step has been recorded since the
// last answer, or `also` differs.
export async function ifChanged<T>(
  { client, queryKey }: { client: QueryClient; queryKey: QueryKey },
  read: () => Promise<T>,
  also = '',
): Promise<T> {
  const key = JSON.stringify(queryKey);
  // Taken before reading, so what lands meanwhile is read next time.
  const stamp = (await readPulse()) + also;
  const at = Date.now();
  const last = seen.get(key);
  const held = client.getQueryData<T>(queryKey);
  if (held !== undefined && last?.stamp === stamp && at - last.at < keepMs)
    return held;
  const data = await read();
  seen.set(key, { stamp, at });
  return data;
}
