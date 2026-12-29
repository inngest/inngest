import { z } from 'zod';
import type { InngestAPIFetch } from '@/queries/useInngestAPIFetch';
import type { LogPage, LogRequest } from './logs';

const responseSchema = z.object({
  data: z.array(
    z.object({
      timestamp: z.string().datetime(),
      kind: z.enum(['APP', 'BUILD', 'DEPLOY', 'SANDBOX']),
      stream: z.enum(['STDOUT', 'STDERR']),
      body: z.string(),
      instanceId: z.string(),
      partial: z.boolean().optional(),
    }),
  ),
  page: z.object({ hasMore: z.boolean(), cursor: z.string().optional() }),
});

const kinds = {
  APP: 'app',
  BUILD: 'build',
  DEPLOY: 'deploy',
  SANDBOX: 'sandbox',
} as const;

export class LogReadError extends Error {}

export async function fetchLogPage(
  apiFetch: InngestAPIFetch,
  request: LogRequest,
  signal: AbortSignal,
  cursor?: string,
  deploymentOnly = false,
): Promise<LogPage> {
  const { start, end, kind, stream, instanceID, buildID, search } = request;
  if (end <= start || end - start > 7 * 86400000)
    throw new LogReadError('Choose a time range of up to 7 days.');
  if (request.instanceIDs)
    throw new LogReadError('Choose a single instance to view logs.');
  const params = new URLSearchParams({
    from: new Date(start).toISOString(),
    until: new Date(end).toISOString(),
    limit: '200',
  });
  if (kind) params.set('kind', kind.toUpperCase());
  else if (deploymentOnly) {
    // buildId alone also returns running app instances.
    params.append('kind', 'BUILD');
    params.append('kind', 'DEPLOY');
  }
  if (stream) params.set('stream', stream.toUpperCase());
  if (instanceID) params.set('instanceId', instanceID);
  if (buildID) params.set('buildId', buildID);
  if (search) params.set('search', search);
  if (cursor) params.set('cursor', cursor);
  const response = await apiFetch('/v2/compute/logs?' + params, {
    signal,
    cache: 'no-store',
  });
  if (!response.ok) {
    const messages: Record<number, string> = {
      400: 'Check your log filters and time range.',
      401: 'Sign in again to view logs.',
      403: 'You don’t have permission to read Compute logs in this environment.',
      404: 'Compute logs are unavailable for this environment.',
      429: 'Too many requests. Wait a moment before refreshing.',
      501: 'Compute logs are unavailable on the dev server.',
    };
    throw new LogReadError(
      messages[response.status] ?? 'Unable to load logs. Try refreshing.',
    );
  }
  const { data, page } = responseSchema.parse(await response.json());
  if (page.hasMore && (!page.cursor || page.cursor === cursor))
    throw new LogReadError(
      'Unable to continue reading logs. Refresh to try again.',
    );
  return {
    lines: data.map(({ instanceId, kind, stream, ...line }) => ({
      ...line,
      instanceID: instanceId,
      kind: kinds[kind],
      stream: stream === 'STDOUT' ? 'stdout' : 'stderr',
    })),
    nextCursor: page.hasMore ? page.cursor : undefined,
  };
}
