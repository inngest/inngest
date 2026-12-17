import { ComputeLabel } from './ComputeLabel';
import { SummaryCards } from './SummaryCards';
import { Button } from '@inngest/components/Button';
import {
  RiArrowLeftLine,
  RiCalendarLine,
  RiTimerLine,
  RiRocketLine,
  RiErrorWarningFill,
  RiCheckboxCircleFill,
  RiLoader4Line,
  RiArrowRightSLine,
  RiBox3Line,
} from '@remixicon/react';
import { useState, useRef, useEffect } from 'react';
import { Pill } from '@inngest/components/Pill';

import { apps, deployments, now, type Deployment } from './fixtures';
import { Filter, Search } from './Controls';
import { LogExplorer } from './LogExplorer';
import { windows, type WindowName } from './logs';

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
      kind={failed ? 'error' : busy ? 'info' : 'primary'}
      icon={
        failed ? (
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
export function elapsed(d: Deployment) {
  const age = (now - d.started) / 1000;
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
export function Deployments({
  open,
  appName,
}: {
  appName?: string;

  open: (d: Deployment) => void;
}) {
  const [app, setApp] = useState(appName ?? 'All apps');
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
        {!appName && (
          <Filter
            label="App"
            options={['All apps', ...apps.map((a) => a.name)]}
            value={app}
            onChange={setApp}
          />
        )}
        <Filter
          label="Status"
          options={['All statuses', 'Deploying', 'Deployed', 'Failed']}
          value={status}
          onChange={setStatus}
        />
      </div>
      <div className="bg-canvasSubtle overflow-x-auto rounded-lg p-0.5 pt-0">
        <table className="w-full whitespace-nowrap text-left text-sm [@container(max-width:980px)]:[&_tr>:nth-child(5)]:hidden [@container(max-width:740px)]:[&_tr>:nth-child(4)]:hidden [@container(max-width:740px)]:[&_tr>*]:!px-2">
          <thead className="text-muted text-xs">
            <tr>
              {[
                'App',
                'Version',
                'Status',
                'Duration',
                'Deployment ID',
                'Started',
                '',
              ].map((s) => (
                <th key={s} className="h-9 px-4 font-medium">
                  <ComputeLabel label={s} />
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="bg-canvasBase divide-light divide-y">
            {rows.map((d) => (
              <tr
                key={d.id}
                className="hover:bg-canvasSubtle cursor-pointer [&>td]:px-4 [&>td]:py-4"
                onClick={() => open(d)}
              >
                <td>
                  <button className="flex items-center gap-2 font-medium">
                    <RiBox3Line size={17} />
                    {d.app}
                  </button>
                </td>
                <td>{d.version}</td>
                <td>
                  <Status status={d.status} />
                </td>
                <td>{d.duration}s</td>
                <td>
                  <button className="hover:text-link font-mono text-xs hover:underline">
                    {d.id}
                  </button>
                </td>
                <td>{elapsed(d)}</td>
                <td>
                  <RiArrowRightSLine size={16} />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {!rows.length && (
          <p className="p-6 text-center">No matching deployments.</p>
        )}
      </div>
    </div>
  );
}

export function DeploymentDetail({
  deployment: d,
  onClose,
  origin,
  openApp,
}: {
  deployment: Deployment;
  onClose: () => void;
  origin: string;
  openApp: (name: string) => void;
}) {
  const building = d.buildStatus === 'Building';
  const failed = d.status === 'Failed';
  const hasSync = d.buildStatus === 'Succeeded';
  const syncing = d.status === 'Deploying' && d.buildStatus === 'Succeeded';
  const live = deployments.find(
    (row) => row.app === d.app && row.status === 'Deployed',
  );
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
        <button
          className="text-muted hover:text-basis mb-6 flex items-center gap-1.5 text-sm"
          onClick={onClose}
        >
          <RiArrowLeftLine size={16} />
          Back to {origin}
        </button>
        <div className="mb-6 flex flex-wrap items-center gap-3">
          <h1
            ref={heading}
            tabIndex={-1}
            className="break-all text-2xl font-medium outline-none"
          >
            {d.app}
          </h1>
          <span className="text-muted">{d.version}</span>
          <Status status={status} />
          <Button
            kind="secondary"
            appearance="outlined"
            size="small"
            className="ml-auto"
            onClick={() => openApp(d.app)}
            label="View app"
          />
        </div>
        <SummaryCards
          items={[
            {
              label: 'Started',
              value: started + ' UTC',
              icon: <RiCalendarLine size={16} />,
            },
            {
              label: building || syncing ? 'Elapsed' : 'Duration',
              value:
                d.duration >= 60
                  ? Math.floor(d.duration / 60) + 'm ' + (d.duration % 60) + 's'
                  : d.duration + 's',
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
              ? d.error
              : building
              ? 'Preparing the app image before syncing functions.'
              : 'Registering functions with Inngest.'}
            {live && live.started < d.started && (
              <span className="text-subtle block pt-1 text-xs">
                {live.version} is still live.
              </span>
            )}
          </div>
        )}
        <h2 className="mb-4 mt-8 text-base font-medium">Deployment logs</h2>
        <LogExplorer
          key={d.buildID}
          buildID={d.buildID}
          initialWindow={period}
        />
      </div>
    </section>
  );
}
