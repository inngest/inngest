import { useCopyToClipboard } from '@inngest/components/hooks/useCopyToClipboard';
import { CopyButton } from '@inngest/components/CopyButton';
import { IDCell } from '@inngest/components/Table';
import { ComputeTable } from './ComputeTable';
import { SummaryCards } from './SummaryCards';
import { Button } from '@inngest/components/Button';
import {
  RiTimeLine,
  RiArrowLeftLine,
  RiCalendarLine,
  RiTimerLine,
  RiPriceTag3Line,
  RiRocketLine,
  RiErrorWarningFill,
  RiCheckboxCircleFill,
  RiLoader4Line,
} from '@remixicon/react';
import { useState, useRef, useEffect } from 'react';
import { Pill } from '@inngest/components/Pill';

import type { LogSource } from './useComputeLogs';
import { useDeployment } from './useDeployments';
import { deployments, now as sampleTime, type Deployment } from './fixtures';
import { Filter, Search } from './Controls';
import { LogExplorer } from './LogExplorer';
import { windows, type WindowName } from './logs';

export function VersionPill({ version }: { version: string }) {
  if (!version) return <>—</>;
  return (
    <Pill
      appearance="outlined"
      icon={<RiPriceTag3Line size={12} />}
      iconSide="left"
      className="gap-1 font-mono"
    >
      <span className="max-w-32 truncate" title={version}>
        {version}
      </span>
    </Pill>
  );
}

export function Status({ status }: { status: string }) {
  const failed =
    status === 'Failed' ||
    status === 'Build failed' ||
    status === 'Sync failed';
  const busy = ['Building', 'Deploying', 'Syncing'].includes(status);
  return (
    <Pill
      appearance="solidBright"
      className="gap-1"
      iconSide="left"
      kind={
        status === 'Pending'
          ? 'default'
          : failed
          ? 'error'
          : busy
          ? 'info'
          : 'primary'
      }
      icon={
        status === 'Pending' ? (
          <RiTimeLine size={13} />
        ) : failed ? (
          <RiErrorWarningFill size={13} />
        ) : busy ? (
          <RiLoader4Line size={13} className="motion-safe:animate-spin" />
        ) : (
          <RiCheckboxCircleFill size={13} />
        )
      }
    >
      {status}
    </Pill>
  );
}
function durationLabel({ duration, missingDuration }: Deployment) {
  if (missingDuration) return '—';
  const minutes = Math.floor(duration / 60);
  const seconds = duration % 60;
  return minutes
    ? [minutes + 'm', seconds ? seconds + 's' : ''].join(' ').trim()
    : seconds + 's';
}

export function elapsed(d: Deployment, now = sampleTime) {
  const age = Math.max(0, (now - d.started) / 1000);
  const [seconds, unit]: [number, Intl.RelativeTimeFormatUnit] =
    age >= 86400
      ? [86400, 'day']
      : age >= 3600
      ? [3600, 'hour']
      : age >= 60
      ? [60, 'minute']
      : [1, 'second'];
  return new Intl.RelativeTimeFormat('en', { style: 'short' }).format(
    -Math.floor(age / seconds),
    unit,
  );
}
function DeploymentID({ id }: { id: string }) {
  const { isCopying, handleCopyClick } = useCopyToClipboard();
  return (
    <div className="group flex items-center gap-1">
      <IDCell>{id}</IDCell>
      <span
        onClick={(event) => event.stopPropagation()}
        className="opacity-0 group-hover:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100"
      >
        <CopyButton
          size="small"
          iconOnly
          code={id}
          ariaLabel="Copy deployment ID"
          isCopying={isCopying}
          handleCopyClick={handleCopyClick}
        />
      </span>
    </div>
  );
}

export function RecentDeployments({
  now,
  remote,
  rows,
  open,
  viewAll,
}: {
  now: number;
  remote: boolean;
  rows: Deployment[];
  open: (d: Deployment) => void;
  viewAll: () => void;
}) {
  return (
    <section className="min-w-0 space-y-3 [container-type:inline-size]">
      <div className="flex items-center justify-between">
        <h2 className="text-sm font-medium">Recent deployments</h2>
        <Button
          kind="secondary"
          size="small"
          appearance="outlined"
          label="View all"
          onClick={viewAll}
        />
      </div>
      <ComputeTable
        rows={rows}
        onOpen={open}
        empty="No recent deployments."
        className={
          '[@container(max-width:500px)]:[&_tr>:nth-child(3)]:hidden [@container(max-width:380px)]:[&_tr>:last-child]:hidden'
        }
        columns={[
          {
            label: 'App',
            render: (d: Deployment) => (
              <div className="font-medium">
                <span className="block max-w-[42cqw] truncate" title={d.app}>
                  {d.app}
                </span>
                <div className="hidden [@container(max-width:500px)]:block">
                  <VersionPill version={d.version} />
                </div>
              </div>
            ),
          },
          {
            label: remote ? 'Build status' : 'Status',
            render: (d) => <Status status={d.status} />,
          },
          {
            label: remote ? 'Tag' : 'Version',
            render: (d) => <VersionPill version={d.version} />,
          },
          { label: 'Started', render: (d) => elapsed(d, now) },
        ]}
      />
    </section>
  );
}

export function Deployments({
  deployments,
  now,
  remote,
  open,
  initialApp,
}: {
  deployments: Deployment[];
  now: number;
  remote: boolean;
  initialApp?: string;

  open: (d: Deployment) => void;
}) {
  const [app, setApp] = useState(initialApp ?? 'All apps');
  const [search, setSearch] = useState('');
  const [status, setStatus] = useState('All statuses');
  const [period, setPeriod] = useState<WindowName>('Last 7 days');
  const rows = deployments.filter(
    (d) =>
      d.started >= now - windows[period] * 60000 &&
      (app === 'All apps' || app === d.app) &&
      (status === 'All statuses' || status === d.status) &&
      [d.app, d.id, d.version].some((s) =>
        s.toLowerCase().includes(search.toLowerCase()),
      ),
  );
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="w-64">
          <Search label="Search deployments" onChange={setSearch} />
        </div>
        <Filter
          label="Time range"
          options={Object.keys(windows)}
          value={period}
          onChange={(s) => setPeriod(s as WindowName)}
        />
        <Filter
          label="App"
          options={['All apps', ...new Set(deployments.map((d) => d.app))]}
          value={app}
          onChange={setApp}
        />
        <Filter
          label="Status"
          options={[
            'All statuses',
            ...new Set(deployments.map((d) => d.status)),
          ]}
          value={status}
          onChange={setStatus}
        />
      </div>
      <ComputeTable
        rows={rows}
        onOpen={open}
        empty="No matching deployments."
        className="[@container(max-width:540px)]:[&_tr>:nth-child(3)]:hidden [@container(max-width:540px)]:[&_tr>:nth-child(6)]:hidden [@container(max-width:740px)]:[&_tr>:nth-child(4)]:hidden [@container(max-width:740px)]:[&_tr>:nth-child(5)]:hidden"
        columns={[
          {
            label: 'App',
            render: (d) => (
              <span className="font-medium">
                {d.app}
                <span className="text-muted hidden text-xs font-normal [@container(max-width:540px)]:block">
                  <VersionPill version={d.version} /> · {elapsed(d, now)}
                </span>
              </span>
            ),
          },
          {
            label: remote ? 'Build status' : 'Status',
            render: (d) => <Status status={d.status} />,
          },
          {
            label: remote ? 'Tag' : 'Version',
            render: (d) => <VersionPill version={d.version} />,
          },
          { label: remote ? 'Build time' : 'Duration', render: durationLabel },
          {
            label: 'Deployment ID',
            render: (d) => <DeploymentID id={d.id} />,
          },
          { label: 'Started', render: (d) => elapsed(d, now) },
        ]}
      />
    </div>
  );
}

export function DeploymentDetail({
  deployment: selected,
  source,
  onClose,
  origin,
}: {
  deployment: Deployment;
  source: LogSource;
  onClose: () => void;
  origin: string;
}) {
  const { deployment: d, query } = useDeployment(source, selected);
  const remote = source !== 'sample';
  const now = remote ? Date.now() : sampleTime;
  const building = d.buildStatus === 'Building' && d.status !== 'Pending';
  const failed = d.status === 'Failed';
  const hasSync = d.buildStatus === 'Succeeded';
  const syncing =
    d.status === 'Syncing' ||
    (d.status === 'Deploying' && d.buildStatus === 'Succeeded');
  const live =
    !remote &&
    deployments.find((row) => row.app === d.app && row.status === 'Deployed');
  const status = failed
    ? hasSync
      ? 'Sync failed'
      : 'Build failed'
    : building
    ? 'Building'
    : syncing
    ? 'Syncing'
    : d.status;
  const period = now - d.started < 86400000 ? 'Last 24 hours' : 'Last 7 days';
  const started = new Date(d.started).toLocaleString('en-US', {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hourCycle: 'h23',
    timeZone: 'UTC',
  });
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    const previous = document.activeElement;
    heading.current?.focus({ preventScroll: true });
    return () => {
      if (previous instanceof HTMLElement)
        previous.focus({ preventScroll: true });
    };
  }, []);
  return (
    <section
      className="bg-canvasBase text-basis min-h-0 flex-1 overflow-y-auto"
      aria-label="Deployment details"
    >
      <div className="mx-auto max-w-[1320px] px-6 py-6 [container-type:inline-size]">
        <Button
          kind="secondary"
          appearance="ghost"
          className="text-muted mb-5 -ml-2"
          icon={<RiArrowLeftLine />}
          iconSide="left"
          label={`Back to ${origin}`}
          onClick={onClose}
        />
        <div className="mb-6 flex flex-wrap items-center gap-3">
          <h1
            ref={heading}
            tabIndex={-1}
            className="break-all text-2xl font-medium outline-none"
          >
            {d.app}
          </h1>
          <Status status={status} />
          <VersionPill version={d.version} />
        </div>
        {remote && query.isError && (
          <p role="alert" className="text-error mb-4 text-sm">
            Could not refresh deployment details.{' '}
            <button className="text-link" onClick={() => void query.refetch()}>
              Retry
            </button>
          </p>
        )}
        <SummaryCards
          items={[
            {
              label: 'Started',
              value: started + ' UTC',
              icon: <RiCalendarLine size={16} />,
            },
            {
              label: remote
                ? d.buildStatus === 'Building'
                  ? 'Elapsed'
                  : 'Build time'
                : building || syncing
                ? 'Elapsed'
                : 'Duration',
              value: durationLabel(d),
              icon: <RiTimerLine size={16} />,
            },
            {
              label: 'Deployment ID',
              value: d.id,
              icon: <RiRocketLine size={16} />,
              copy: true,
            },
          ]}
        />
        {(failed || building || syncing) && (
          <div
            className={
              failed
                ? 'bg-error text-error mt-5 rounded-md px-4 py-3 text-sm'
                : 'bg-canvasSubtle mt-5 rounded-md px-4 py-3 text-sm'
            }
          >
            {failed
              ? d.error || 'No error message was provided.'
              : building
              ? 'Preparing the app image.'
              : 'Registering functions with Inngest.'}
            {live && live.started < d.started && (
              <span className="text-subtle block pt-1 text-xs">
                {live.version} is still live.
              </span>
            )}
          </div>
        )}
        <h2 className="mb-4 mt-8 text-base font-medium">Deployment logs</h2>
        {remote && now - d.started >= 30 * 86400000 ? (
          <p className="text-muted text-sm">
            Deployment logs are retained for 30 days.
          </p>
        ) : (
          <LogExplorer
            logSource={source}
            deploymentStart={remote ? d.started : undefined}
            key={d.buildID}
            buildID={d.buildID}
            initialWindow={period}
          />
        )}
      </div>
    </section>
  );
}
