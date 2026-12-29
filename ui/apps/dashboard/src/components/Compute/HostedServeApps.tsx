import { gql, useQuery, type TypedDocumentNode } from 'urql';
import { SyncStatusPill } from '../Apps/SyncStatusPill';
import { VersionPill } from './Deployments';
import { ComputeTable } from './ComputeTable';

type ServeApp = {
  name: string;
  externalID: string;
  functionCount: number;
  appVersion?: string | null;
  latestSync?: { status: string; lastSyncedAt: string } | null;
};
const query: TypedDocumentNode<
  { workspace: { apps: ServeApp[] } },
  { envID: string }
> = gql`
  query ComputeServeApps($envID: ID!) {
    workspace(id: $envID) {
      apps(filter: { archived: false, method: INNGEST_SERVE }) {
        name
        externalID
        functionCount
        appVersion
        latestSync {
          status
          lastSyncedAt
        }
      }
    }
  }
`;

// CONNECT is also used by externally hosted workers. Only INNGEST_SERVE
// identifies a hosted app unambiguously in the current Apps API.
export function HostedServeApps({ envID }: { envID: string }) {
  const [{ data, error, fetching }, refresh] = useQuery({
    query,
    variables: { envID },
    requestPolicy: 'cache-and-network',
  });
  return (
    <section className="space-y-3">
      <h2 className="font-medium">Hosted Serve apps</h2>
      {error ? (
        <p role="alert">
          Could not load hosted apps.{' '}
          <button
            className="text-link"
            onClick={() => refresh({ requestPolicy: 'network-only' })}
          >
            Retry
          </button>
        </p>
      ) : (
        <ComputeTable
          rows={data?.workspace?.apps ?? []}
          empty={fetching ? 'Loading hosted apps…' : 'No hosted Serve apps.'}
          columns={[
            {
              label: 'App',
              render: (a) => (
                <span className="font-medium">{a.name || a.externalID}</span>
              ),
            },
            {
              label: 'Sync status',
              render: (a) =>
                a.latestSync ? (
                  <SyncStatusPill status={a.latestSync.status} />
                ) : (
                  '—'
                ),
            },
            {
              label: 'Version',
              render: (a) => <VersionPill version={a.appVersion ?? ''} />,
            },
            { label: 'Functions', render: (a) => a.functionCount },
            {
              label: 'Last sync',
              render: (a) =>
                a.latestSync
                  ? new Date(a.latestSync.lastSyncedAt).toLocaleString()
                  : '—',
            },
          ]}
        />
      )}
    </section>
  );
}
