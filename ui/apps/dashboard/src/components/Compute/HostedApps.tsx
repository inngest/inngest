import { Link } from '@inngest/components/Link';
import { Time } from '@inngest/components/Time';
import { SyncStatusPill } from '@/components/Apps/SyncStatusPill';
import type { FlattenedApp } from '@/components/Apps/useApps';
import { pathCreator } from '@/utils/urls';

export function HostedApps({
  apps,
  envSlug,
  onAppClick,
}: {
  apps: FlattenedApp[];
  envSlug: string;
  onAppClick: () => void;
}) {
  const sorted = [...apps].sort(
    (a, b) =>
      (b.lastSyncedAt?.getTime() ?? 0) - (a.lastSyncedAt?.getTime() ?? 0),
  );
  return (
    <div className="space-y-5">
      <h1 id="compute-heading" className="text-2xl">
        Hosted apps
      </h1>
      <div className="border-subtle overflow-x-auto rounded-lg border">
        <table
          aria-labelledby="compute-heading"
          className="w-full whitespace-nowrap text-left text-sm"
        >
          <thead className="bg-canvasSubtle text-muted">
            <tr>
              {['App', 'Sync status', 'Functions', 'Last sync'].map((label) => (
                <th key={label} scope="col" className="px-4 py-3 font-normal">
                  {label}
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="divide-light divide-y">
            {sorted.map((app) => (
              <tr key={app.id} className="hover:bg-canvasSubtle">
                <td className="px-4 py-4">
                  <Link
                    onClick={onAppClick}
                    to={pathCreator.app({
                      envSlug,
                      externalAppID: app.externalID,
                    })}
                  >
                    {app.name || app.externalID}
                  </Link>
                </td>
                <td className="px-4 py-4">
                  {app.status ? <SyncStatusPill status={app.status} /> : '—'}
                </td>
                <td className="px-4 py-4">{app.functionCount}</td>
                <td className="text-subtle px-4 py-4">
                  {app.lastSyncedAt ? (
                    <Time value={app.lastSyncedAt} format="relative" />
                  ) : (
                    '—'
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}
