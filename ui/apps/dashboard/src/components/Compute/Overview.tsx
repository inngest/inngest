import { TextCell } from '@inngest/components/Table';
import { Card } from '@inngest/components/Card';
import { ComputeTable } from './ComputeTable';
import { MetricTooltip } from './MetricTooltip';
import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Pill } from '@inngest/components/Pill';
import { RiArrowRightSLine, RiErrorWarningFill } from '@remixicon/react';
import {
  ResponsiveContainer,
  LineChart,
  Line,
  CartesianGrid,
  XAxis,
  YAxis,
  Tooltip,
} from 'recharts';
import { apps, deployments, now, type Deployment } from './fixtures';
import { Filter, Search } from './Controls';
import { Status, VersionPill, elapsed } from './Deployments';

type App = (typeof apps)[number];
export function ResourceUsage({
  days,
  appName,
}: {
  days: number;
  appName?: string;
}) {
  const [app, setApp] = useState(appName ?? 'All apps');
  const index = apps.findIndex((a) => a.name === app);
  const data = Array.from({ length: 84 }, (_, i) => {
    const time = now - ((83 - i) * days * 86400000) / 84;
    const x = i + index * 7;
    return {
      time,
      CPU: Math.round(
        (apps[index]?.cpu ?? 35) *
          (1 + 0.3 * Math.sin(x * 0.45) + 0.13 * Math.cos(x * 1.7)),
      ),
      Memory: Math.round(
        (apps[index]?.memory ?? 50) *
          (1 + 0.13 * Math.cos(x * 0.31) + 0.03 * Math.sin(x * 2)),
      ),
    };
  });
  return (
    <section className="border-subtle min-w-0 space-y-4 rounded-lg border p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="font-medium">Resource usage</h2>
        {appName ? (
          <span className="text-muted text-xs">Last 24 hours · UTC</span>
        ) : (
          <Filter
            label="Resource usage by app"
            value={app}
            onChange={setApp}
            options={['All apps', ...apps.map((a) => a.name)]}
          />
        )}
      </div>
      <ResponsiveContainer width="100%" height={200}>
        <LineChart data={data}>
          <CartesianGrid vertical={false} stroke="currentColor" opacity={0.1} />
          <XAxis
            dataKey="time"
            tickFormatter={(t) =>
              appName
                ? new Date(t).toISOString().slice(11, 16)
                : new Date(t).toLocaleString(
                    'en-US',
                    days === 1
                      ? { hour: 'numeric', timeZone: 'UTC' }
                      : { month: 'short', day: 'numeric', timeZone: 'UTC' },
                  )
            }
            tickLine={false}
            axisLine={false}
            fontSize={12}
            ticks={data
              .filter((_, i) => i % 12 === 0)
              .map((point) => point.time)}
            minTickGap={16}
          />
          <YAxis
            width={42}
            domain={[0, 100]}
            ticks={[0, 25, 50, 75, 100]}
            unit="%"
            fontSize={12}
            tickLine={false}
            axisLine={false}
          />
          <Tooltip
            wrapperStyle={{ outline: 'none' }}
            cursor={{
              stroke: 'currentColor',
              strokeOpacity: 0.2,
              strokeDasharray: '3 3',
            }}
            isAnimationActive={false}
            content={({ active, label, payload }) =>
              active && payload?.length ? (
                <MetricTooltip
                  time={
                    new Date(Number(label)).toLocaleString('en-US', {
                      month: 'short',
                      day: 'numeric',
                      hour: '2-digit',
                      minute: '2-digit',
                      hourCycle: 'h23',
                      timeZone: 'UTC',
                    }) + ' UTC'
                  }
                  metrics={payload.map((p) => ({
                    name: String(p.name),
                    value: String(p.value) + '%',
                    color: p.color,
                  }))}
                />
              ) : null
            }
          />
          <Line
            dataKey="CPU"
            stroke="#269c78"
            dot={false}
            unit="%"
            isAnimationActive={false}
          />
          <Line
            dataKey="Memory"
            stroke="#9382ed"
            dot={false}
            unit="%"
            isAnimationActive={false}
          />
        </LineChart>
      </ResponsiveContainer>
      <div className="flex gap-4 text-xs">
        <span>
          <span className="text-emerald-500">━</span> CPU
        </span>
        <span>
          <span className="text-violet-400">━</span> Memory
        </span>
      </div>
    </section>
  );
}

function UsageRing({ label, value }: { label: string; value: number }) {
  return (
    <span className="flex items-center gap-2 tabular-nums">
      <svg
        viewBox="0 0 16 16"
        width="14"
        height="14"
        className="-rotate-90"
        aria-hidden="true"
        fill="none"
        stroke="currentColor"
        strokeWidth="3"
      >
        <circle cx="8" cy="8" r="6" className="text-muted opacity-25" />
        <circle
          cx="8"
          cy="8"
          r="6"
          pathLength="100"
          strokeDasharray={value + ' 100'}
          className={
            value >= 90
              ? 'text-error'
              : value >= 70
              ? 'text-warning'
              : 'text-success'
          }
        />
      </svg>
      {value}% {label}
    </span>
  );
}
function HostedApps({ open }: { open: (app: App) => void }) {
  const [search, setSearch] = useState('');
  const [status, setStatus] = useState('All statuses');
  const rows = apps
    .map((app) => {
      const latest = deployments.find((d) => d.app === app.name);
      const active = deployments.find(
        (d) => d.app === app.name && d.status === 'Deployed',
      );
      return {
        ...app,
        status: latest?.status === 'Deploying' ? 'Deploying' : 'Live',
        active,
      };
    })
    .filter(
      (a) =>
        (status === 'All statuses' || status === a.status) &&
        a.name.includes(search.toLowerCase()),
    );
  return (
    <section className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="mr-auto font-medium">Hosted apps</h2>
        <div className="w-52">
          <Search label="Search apps" onChange={setSearch} />
        </div>
        <Filter
          label="App status"
          options={['All statuses', 'Live', 'Deploying']}
          value={status}
          onChange={setStatus}
        />
      </div>
      <ComputeTable
        rows={rows}
        onOpen={open}
        empty="No matching apps."
        columns={[
          { label: 'Status', render: (a) => <Status status={a.status} /> },
          {
            label: 'App',
            render: (a) => <TextCell>{a.name}</TextCell>,
          },
          {
            label: 'CPU & memory',
            render: (a) => (
              <div className="text-subtle space-y-1 text-xs">
                <UsageRing label="CPU" value={a.cpu} />
                <UsageRing label="RAM" value={a.memory} />
              </div>
            ),
          },
          {
            label: 'Connectivity',
            render: (a) => (
              <span className="text-muted text-xs">
                {a.workers === null
                  ? 'Serve'
                  : a.workers + (a.workers === 1 ? ' worker' : ' workers')}
              </span>
            ),
          },
          {
            label: 'Last deployment',
            render: (a) => (
              <span className="text-muted text-xs">
                {a.active ? elapsed(a.active) : '—'}
              </span>
            ),
          },
          {
            label: '',
            render: () => <RiArrowRightSLine size={16} aria-hidden="true" />,
          },
        ]}
      />
    </section>
  );
}
export function Overview({
  openApp,
  openDeployment,

  viewAll,
}: {
  openApp: (a: App) => void;

  openDeployment: (d: Deployment) => void;
  viewAll: () => void;
}) {
  const [period, setPeriod] = useState('Last 7 days');
  const days = period === 'Last 7 days' ? 7 : 1;
  const recent = deployments.filter((d) => now - d.started <= days * 86400000);
  const failed = recent.filter((d) => d.status === 'Failed').length;
  return (
    <div className="space-y-6">
      <div className="flex">
        <Filter
          label="Overview time range"
          value={period}
          options={['Last 24 hours', 'Last 7 days']}
          onChange={setPeriod}
        />
      </div>
      <div className="grid grid-cols-2 gap-4 [@container(min-width:810px)]:grid-cols-4">
        {[
          ['Total apps', apps.length],
          ['Deployments', recent.length],
          ['Compute time', days === 7 ? '142 h' : '24 h'],
          ['Estimated cost', days === 7 ? '$12.48' : '$2.11'],
        ].map(([label, value]) => (
          <Card
            key={label}
            className="rounded-lg"
            contentClassName="rounded-lg px-5 py-4"
          >
            <div className="text-muted text-sm font-medium">{label}</div>
            <div className="mt-2 flex flex-wrap items-center gap-2 text-[28px] font-medium leading-8">
              {value}
              {label === 'Deployments' && failed > 0 && (
                <Pill
                  icon={<RiErrorWarningFill size={13} />}
                  iconSide="left"
                  kind="error"
                  appearance="outlined"
                >
                  {failed} failed
                </Pill>
              )}
            </div>
          </Card>
        ))}
      </div>
      <div className="grid grid-cols-1 gap-4 [@container(min-width:950px)]:grid-cols-[minmax(0,1fr)_38%]">
        <ResourceUsage days={days} />
        <section className="bg-canvasSubtle flex min-w-0 flex-col rounded-lg p-0.5 [container-type:inline-size]">
          <div className="flex h-10 items-center justify-between px-4">
            <h2 className="text-muted text-sm">Recent deployments</h2>
            <Button
              kind="secondary"
              size="small"
              appearance="outlined"
              label="View all"
              onClick={viewAll}
            />
          </div>
          <div className="border-subtle bg-canvasBase divide-light grid flex-1 auto-rows-fr divide-y overflow-hidden rounded-md border">
            {recent.slice(0, 4).map((d) => (
              <button
                key={d.id}
                className="hover:bg-canvasSubtle grid w-full grid-cols-[minmax(0,1fr)_6rem_5rem] items-center justify-items-start gap-3 px-4 py-2.5 text-left text-sm focus-visible:outline-offset-[-2px] [@container(max-width:420px)]:grid-cols-[minmax(0,1fr)_5.75rem_4rem] [@container(max-width:420px)]:gap-1.5 [@container(max-width:420px)]:px-2 [@container(max-width:340px)]:grid-cols-[minmax(0,1fr)_auto]"
                onClick={() => openDeployment(d)}
              >
                <span className="w-full truncate font-medium" title={d.app}>
                  {d.app}
                  <span className="mt-1 flex">
                    <VersionPill version={d.version} />
                  </span>
                </span>
                <Status status={d.status} />
                <span className="text-muted justify-self-end whitespace-nowrap text-xs tabular-nums [@container(max-width:340px)]:hidden">
                  {elapsed(d)}
                </span>
              </button>
            ))}
          </div>
        </section>
      </div>
      <HostedApps open={openApp} />
    </div>
  );
}
