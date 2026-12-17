import { methodTypes } from '@inngest/components/types/app';
import type { SyncStatus } from '@inngest/components/types/sync';
import type {
  AppQuery,
  SyncQuery,
  GetWorkerConnectionsQuery,
} from '@/gql/graphql';
import { apps, now } from './fixtures';

type App = (typeof apps)[number];
type AppFunction = AppQuery['environment']['app']['functions'][number];
export type AppSync = SyncQuery['sync'] & { status: SyncStatus };
type Worker =
  GetWorkerConnectionsQuery['environment']['workerConnections']['edges'][number]['node'];

const definitions: Record<string, string[]> = {
  'payment-service': [
    'Authorize payment',
    'Capture payment',
    'Issue refund',
    'Send receipt',
  ],
  'email-worker': ['Send email', 'Process bounce', 'Retry delivery'],
  'data-pipeline': [
    'Import records',
    'Normalize events',
    'Update index',
    'Refresh reports',
  ],
  'inngest-agent-network': [
    'Start research',
    ...[
      'Research',
      'Search',
      'Retrieval',
      'Evaluation',
      'Planning',
      'Analysis',
      'Writing',
      'Review',
      'Translation',
      'Publishing',
    ].flatMap((stage) =>
      [
        'request',
        'response',
        'retry',
        'timeout',
        'cancellation',
        'completion',
      ].map((event) => stage + ' ' + event),
    ),
  ],
};

// Independent sync records. A build may fail before registration, and
// registrations can repeat even when there is no new Compute deployment.
const syncHistory: Record<string, [string, number, string, SyncStatus][]> = {
  'payment-service': [
    ['85bf24', 678, 'v1.2.4', 'success'],
    ['625c8e', 8100, 'v1.2.3', 'duplicate'],
    ['419aaf', 9320, 'v1.2.3', 'error'],
    ['233bf1', 97956, 'v1.2.3', 'success'],
  ],
  'email-worker': [
    ['398b03', 7164, 'v2.0.0', 'success'],
    ['82edad', 157800, 'v1.9.9', 'duplicate'],
    ['bcf90b', 205000, 'v1.9.9', 'success'],
  ],
  'data-pipeline': [
    ['919cb1', 86336, 'v3.1.0', 'success'],
    ['6396dc', 190000, 'v3.0.9', 'success'],
  ],
  'inngest-agent-network': [
    ['c0fa86', 178, 'v1.4.2', 'success'],
    ['66ffc9', 172973, 'v1.4.1', 'error'],
    ['c8cf5d', 190000, 'v1.4.0', 'success'],
  ],
};
export function appData(app: App) {
  const connect = app.method === methodTypes.Connect;
  const functions: AppFunction[] = definitions[app.name].map((name, i) => {
    const slug = name.toLowerCase().replaceAll(' ', '-');
    const scheduled = app.name === 'data-pipeline' && !i;
    return {
      id: app.name + '-' + slug,
      name,
      slug,
      triggers: [
        {
          type: (scheduled
            ? 'CRON'
            : 'EVENT') as AppFunction['triggers'][number]['type'],
          value: scheduled ? '0 * * * *' : app.name + '/' + slug + '.requested',
        },
      ],
    };
  });
  const syncs = syncHistory[app.name].map(
    ([id, age, appVersion, status], index): AppSync => {
      const legacy = {
        id: 'legacy-' + app.name,
        slug: 'legacy-handler',
        name: 'Legacy handler',
      };
      const previous = app.name === 'payment-service' && index > 0;
      return {
        id: 'sync_' + id,
        appVersion,
        status,
        lastSyncedAt: new Date(now - age * 1000).toISOString(),
        sdkLanguage: 'JavaScript',
        sdkVersion: 'v4.11.0',
        framework: connect ? null : 'Express',
        platform: 'Inngest Compute',
        url: connect
          ? null
          : 'https://' + app.name + '.example.com/api/inngest',
        error:
          status === 'error'
            ? 'Function registration failed. Two functions use the same ID.'
            : null,
        syncedFunctions:
          status !== 'success'
            ? []
            : previous
            ? [...functions.slice(0, -1), legacy]
            : functions,
        removedFunctions:
          app.name === 'payment-service' && index === 0 ? [legacy] : [],
        commitAuthor: index === 0 ? 'Alex Morgan' : null,
        commitHash: index === 0 ? 'ac91d04' : null,
        commitRef: index === 0 ? 'main' : null,
        commitMessage: index === 0 ? 'Update function registrations' : null,
        repoURL: null,
        vercelDeploymentID: null,
        vercelDeploymentURL: null,
        vercelProjectID: null,
        vercelProjectURL: null,
      };
    },
  );
  const latestSync = syncs[0];
  const workers = Array.from(
    { length: app.workers ?? 0 },
    (_, i) =>
      ({
        id: app.name + '-worker-' + i,
        instanceID: app.instanceIDs.at(-1) + '-' + (i + 1),
        status: 'READY' as Worker['status'],
        connectedAt: new Date(
          Date.parse(latestSync.lastSyncedAt) + i * 1000,
        ).toISOString(),
        lastHeartbeatAt: new Date(now - 1000 * ((i % 4) + 1)).toISOString(),
        appVersion: latestSync.appVersion,
        functionCount: functions.length,
        maxWorkerConcurrency: 20,
      } satisfies Pick<
        Worker,
        | 'id'
        | 'instanceID'
        | 'status'
        | 'connectedAt'
        | 'lastHeartbeatAt'
        | 'appVersion'
        | 'functionCount'
        | 'maxWorkerConcurrency'
      >),
  );
  return {
    functions,
    syncs,
    latestSync,
    workers,
    method: connect ? 'Connect' : 'Serve',
  };
}
