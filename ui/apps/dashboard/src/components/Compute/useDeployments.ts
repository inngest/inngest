import { useQuery } from '@tanstack/react-query';
import { z } from 'zod';
import {
  deployments as samples,
  now as sampleTime,
  type Deployment,
} from './fixtures';
import type { LogSource } from './useComputeLogs';

const deploy = z.object({
  id: z.string().uuid(),
  name: z.string().min(1),
  tag: z.string().optional(),
  status: z.enum(['pending', 'uploaded', 'ready', 'failed']),
  createdAt: z.string().datetime(),
  finishedAt: z.string().datetime().nullish(),
  error: z.string().optional(),
  sync: z
    .object({
      status: z.enum(['syncing', 'synced', 'failed']),
      error: z.string().optional(),
    })
    .nullish(),
});

export function toDeployment(
  row: z.infer<typeof deploy>,
  now: number,
): Deployment {
  const started = Date.parse(row.createdAt);
  const finished = row.finishedAt ? Date.parse(row.finishedAt) : undefined;
  const status =
    row.status === 'failed' || row.sync?.status === 'failed'
      ? 'Failed'
      : row.status === 'pending'
      ? 'Pending'
      : row.status === 'uploaded'
      ? 'Building'
      : row.sync?.status === 'syncing'
      ? 'Syncing'
      : row.sync?.status === 'synced'
      ? 'Synced'
      : 'Build ready';
  return {
    id: row.id,
    buildID: row.id,
    app: row.name,
    version: row.tag || '',
    started,
    status,
    buildStatus:
      row.status === 'ready'
        ? 'Succeeded'
        : row.status === 'failed'
        ? 'Failed'
        : 'Building',
    error: row.sync?.error || row.error,
    duration: Math.max(0, Math.floor(((finished ?? now) - started) / 1000)),
    missingDuration:
      !finished && (row.status === 'failed' || row.status === 'ready'),
  };
}

type Remote = Exclude<LogSource, 'sample'>;
async function read(source: Remote, signal: AbortSignal, id?: string) {
  const response = await source.apiFetch(
    id ? '/v2/deploys/' + encodeURIComponent(id) : '/v2/deploys',
    { signal, cache: 'no-store' },
  );
  if (!response.ok)
    throw new Error(
      response.status === 403
        ? 'Compute deployments are unavailable for this account.'
        : 'Could not load deployment data.',
    );
  return response.json();
}

export function useDeployments(source: LogSource, enabled: boolean) {
  const sample = source === 'sample';
  const query = useQuery({
    queryKey: [
      'compute',
      'deployments',
      sample ? 'sample' : source.environmentID,
    ],
    enabled: !sample && enabled,
    queryFn: async ({ signal }) => {
      if (source === 'sample') return [];
      const result = z
        .object({ data: z.array(deploy) })
        .parse(await read(source, signal));
      return result.data;
    },
    retry: false,
    refetchInterval: ({ state }) =>
      state.error
        ? false
        : state.data?.some(
            (d) => d.status === 'pending' || d.status === 'uploaded',
          )
        ? 5000
        : 30000,
  });
  const now = sample ? sampleTime : Date.now();
  return {
    query,
    now,
    rows: sample
      ? samples
      : (query.data ?? []).map((d) => toDeployment(d, now)),
  };
}

export function useDeployment(source: LogSource, selected: Deployment) {
  const query = useQuery({
    queryKey: [
      'compute',
      'deployment',
      source === 'sample' ? 'sample' : source.environmentID,
      selected.id,
    ],
    enabled: source !== 'sample',
    queryFn: async ({ signal }) => {
      if (source === 'sample') return selected;
      const { data } = z
        .object({ data: deploy })
        .parse(await read(source, signal, selected.id));
      if (data.id !== selected.id) throw new Error('Unexpected deployment ID');
      return toDeployment(data, Date.now());
    },
    retry: false,
    refetchInterval: ({ state }) =>
      state.error ||
      !state.data ||
      ['Failed', 'Synced'].includes(state.data.status)
        ? false
        : state.data.status === 'Build ready'
        ? 30000
        : 5000,
  });
  return { query, deployment: query.data ?? selected };
}
