import { useState } from 'react';
import { Search } from '@inngest/components/Forms/Search';
import { Link } from '@inngest/components/Link';
import { Time } from '@inngest/components/Time';
import { RiArrowRightSLine } from '@remixicon/react';
import {
  SyncStatusPill,
  syncStatusText,
} from '@/components/Apps/SyncStatusPill';
import type { FlattenedApp } from '@/components/Apps/useApps';
import { pathCreator } from '@/utils/urls';

const labels: Record<string, string> = {
  ...syncStatusText,
  unknown: 'Unknown',
};

function statusOf(app: FlattenedApp) {
  return app.status && Object.hasOwn(labels, app.status)
    ? app.status
    : 'unknown';
}

export function HostedApps({
  apps,
  envSlug,
  track,
}: {
  apps: FlattenedApp[];
  envSlug: string;
  track: (action: string, details?: Record<string, string>) => void;
}) {
  const [search, setSearch] = useState('');
  const [status, setStatus] = useState('');
  const query = search.trim().toLowerCase();
  const filtered = apps
    .filter(
      (app) =>
        (!status || statusOf(app) === status) &&
        [app.name, app.externalID].some((value) =>
          value?.toLowerCase().includes(query),
        ),
    )
    .sort(
      (a, b) =>
        (b.lastSyncedAt?.getTime() ?? 0) - (a.lastSyncedAt?.getTime() ?? 0),
    );
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h1 id="compute-heading" className="text-base font-medium">
          Hosted apps
        </h1>
        <div className="flex flex-wrap items-center gap-2">
          <Search
            aria-label="Search apps"
            placeholder="Search apps"
            inngestSize="base"
            value={search}
            onUpdate={(value) => {
              if (!search.trim() && value.trim()) track('hosted_apps_searched');
              setSearch(value);
            }}
          />
          <select
            aria-label="Sync status"
            className="border-muted bg-canvasBase h-8 rounded-md border px-2 text-sm"
            value={status}
            onChange={(event) => {
              setStatus(event.target.value);
              track('hosted_apps_filtered', {
                sync_status: event.target.value || 'all',
              });
            }}
          >
            <option value="">All statuses</option>
            {Object.entries(labels).map(([key, label]) => (
              <option key={key} value={key}>
                {label}
              </option>
            ))}
          </select>
        </div>
      </div>
      <div className="bg-canvasSubtle overflow-x-auto rounded-lg p-0.5">
        <table
          aria-labelledby="compute-heading"
          className="w-full border-separate border-spacing-0 whitespace-nowrap text-left text-sm"
        >
          <thead className="text-subtle">
            <tr>
              {['Sync status', 'App', 'Functions', 'Last sync'].map((label) => (
                <th key={label} scope="col" className="px-4 py-2.5 font-normal">
                  {label}
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="bg-canvasBase [&_td]:border-light [&_td]:border-b [&_td]:px-4 [&_td]:py-5 [&_td:first-child]:border-l [&_td:last-child]:border-r [&_tr:first-child_td]:border-t [&_tr:first-child_td:first-child]:rounded-tl-md [&_tr:first-child_td:last-child]:rounded-tr-md [&_tr:last-child_td:first-child]:rounded-bl-md [&_tr:last-child_td:last-child]:rounded-br-md">
            {filtered.map((app) => (
              <tr key={app.id} className="relative hover:bg-canvasSubtle">
                <td className="w-36">
                  <SyncStatusPill status={statusOf(app)} />
                </td>
                <td>
                  <Link
                    className="text-basis after:absolute after:inset-0"
                    onClick={() => track('hosted_app_clicked')}
                    to={pathCreator.app({
                      envSlug,
                      externalAppID: app.externalID,
                    })}
                  >
                    <span className="max-w-[min(36vw,420px)] truncate">
                      {app.name || app.externalID}
                    </span>
                  </Link>
                </td>
                <td className="w-40 tabular-nums">{app.functionCount}</td>
                <td className="text-subtle w-60">
                  <div className="flex items-center justify-between gap-3">
                    {app.lastSyncedAt ? (
                      <Time value={app.lastSyncedAt} copyable={false} />
                    ) : (
                      '—'
                    )}
                    <RiArrowRightSLine
                      aria-hidden
                      className="text-muted h-4 w-4"
                    />
                  </div>
                </td>
              </tr>
            ))}
            {!filtered.length && (
              <tr>
                <td colSpan={4} className="text-subtle text-center">
                  <span role="status">No matching apps.</span>{' '}
                  <button
                    className="text-link"
                    onClick={() => {
                      setSearch('');
                      setStatus('');
                      track('hosted_apps_filters_cleared');
                    }}
                  >
                    Clear filters
                  </button>
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}
