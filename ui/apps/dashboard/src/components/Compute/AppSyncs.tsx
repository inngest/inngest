import { ComputeTable } from './ComputeTable';
import { useState } from 'react';
import { Pill } from '@inngest/components/Pill';
import AppDetailsCard from '@inngest/components/Apps/AppDetailsCard';
import {
  RiCheckboxCircleFill,
  RiErrorWarningFill,
  RiLoader4Line,
  RiSubtractLine,
} from '@remixicon/react';
import { AppGitCard } from '../Apps/AppGitCard/AppGitCard';
import { SyncErrorMessage } from '../Apps/SyncErrorMessage';
import { syncKind, syncStatusText } from '../Apps/SyncStatusPill';
import type { AppSync } from './appData';

export function SyncBadge({ status }: { status: AppSync['status'] }) {
  const Icon = {
    success: RiCheckboxCircleFill,
    error: RiErrorWarningFill,
    pending: RiLoader4Line,
    duplicate: RiSubtractLine,
  }[status];
  return (
    <Pill
      appearance="solidBright"
      kind={syncKind[status]}
      icon={<Icon size={13} />}
      iconSide="left"
    >
      {syncStatusText[status]}
    </Pill>
  );
}
export const utc = (iso: string) =>
  new Date(iso).toLocaleString('en-US', {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hourCycle: 'h23',
    timeZone: 'UTC',
  }) + ' UTC';
export function AppSyncs({ syncs }: { syncs: AppSync[] }) {
  const [id, select] = useState<string>();
  const sync = syncs.find((s) => s.id === id) ?? syncs[0];
  if (!sync)
    return <p className="text-muted p-6 text-center">No syncs found</p>;
  return (
    <div className="grid items-start gap-5 lg:grid-cols-[310px_minmax(0,1fr)]">
      <ComputeTable
        rows={syncs}
        onOpen={(s) => select(s.id)}
        highlighted={(s) => sync.id === s.id}
        className="max-h-[60vh] [&_tr>*]:!px-2"
        empty="No syncs found"
        columns={[
          {
            label: 'Sync history',
            render: (s) => (
              <div aria-current={sync.id === s.id}>
                <span className="block text-xs">{utc(s.lastSyncedAt)}</span>
                <code
                  className="text-muted block max-w-40 truncate text-xs"
                  title={s.id}
                >
                  {s.id}
                </code>
              </div>
            ),
          },
          { label: 'Status', render: (s) => <SyncBadge status={s.status} /> },
        ]}
      />
      <div className="min-w-0 space-y-4">
        {sync.error && (
          <div className="bg-error text-error rounded-md p-4 text-sm">
            <SyncErrorMessage error={sync.error} />
          </div>
        )}
        {sync.status === 'duplicate' && (
          <div className="bg-canvasSubtle rounded-md p-4 text-sm">
            Function configurations haven’t changed since the last successful
            sync. Handler code may have changed.
          </div>
        )}
        <AppDetailsCard title="Sync details">
          {[
            ['App version', sync.appVersion],
            ['Language', sync.sdkLanguage],
            ['SDK version', sync.sdkVersion],
            ['Framework', sync.framework],
            ['Platform', sync.platform],
            ['URL', sync.url],
          ].map(([term, value]) =>
            term && value ? (
              <AppDetailsCard.Item
                key={term}
                term={term}
                detail={value}
                className={term === 'URL' ? 'col-span-3' : ''}
              />
            ) : null,
          )}
        </AppDetailsCard>
        {sync.status === 'success' && (
          <section className="space-y-3">
            <h2 className="text-sm font-medium">
              {sync.syncedFunctions.length} synced ·{' '}
              {sync.removedFunctions.length} removed
            </h2>
            <ComputeTable
              rows={[...sync.removedFunctions, ...sync.syncedFunctions]}
              className="max-h-72"
              empty="No functions."
              columns={[
                { label: 'Function', render: (fn) => fn.name },
                {
                  label: 'Slug',
                  render: (fn) => (
                    <code className="text-muted text-xs">{fn.slug}</code>
                  ),
                },
                {
                  label: 'Status',
                  render: (fn) =>
                    sync.removedFunctions.includes(fn) ? (
                      <span className="text-error">Removed</span>
                    ) : (
                      'Synced'
                    ),
                },
              ]}
            />
          </section>
        )}
        <AppGitCard sync={sync} />
      </div>
    </div>
  );
}
