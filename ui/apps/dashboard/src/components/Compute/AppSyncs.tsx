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
      <section className="bg-canvasSubtle rounded-lg p-0.5">
        <h2 className="text-muted px-4 py-3 text-sm">Sync history</h2>
        <div className="divide-light border-subtle bg-canvasBase max-h-[60vh] divide-y overflow-auto rounded-md border">
          {syncs.map((s) => (
            <button
              key={s.id}
              aria-current={sync.id === s.id}
              onClick={() => select(s.id)}
              className="hover:bg-canvasSubtle aria-[current=true]:bg-canvasSubtle flex w-full flex-wrap items-center justify-between gap-2 px-4 py-4 text-left"
            >
              <span className="space-y-1">
                <span className="block text-sm">{utc(s.lastSyncedAt)}</span>
                <code className="text-muted block text-xs">{s.id}</code>
              </span>
              <SyncBadge status={s.status} />
            </button>
          ))}
        </div>
      </section>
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
          <section className="bg-canvasSubtle rounded-lg p-0.5">
            <h2 className="text-muted px-4 py-3 text-sm">
              {sync.syncedFunctions.length} synced ·{' '}
              {sync.removedFunctions.length} removed
            </h2>
            <div className="bg-canvasBase border-subtle divide-light max-h-72 divide-y overflow-auto rounded-md border">
              {[...sync.removedFunctions, ...sync.syncedFunctions].map((fn) => (
                <div
                  key={fn.id}
                  className="flex items-center justify-between gap-4 px-4 py-3 text-sm"
                >
                  <span>{fn.name}</span>
                  <code className="text-muted mr-auto hidden text-xs sm:block">
                    {fn.slug}
                  </code>
                  {sync.removedFunctions.includes(fn) ? (
                    <span className="text-error text-xs">Removed</span>
                  ) : (
                    <span className="text-muted text-xs">Synced</span>
                  )}
                </div>
              ))}
            </div>
          </section>
        )}
        <AppGitCard sync={sync} />
      </div>
    </div>
  );
}
