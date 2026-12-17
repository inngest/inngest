import { MetricTooltip } from './MetricTooltip';
import { useState } from 'react';
import { Header } from '@inngest/components/Header/Header';
import { Button } from '@inngest/components/Button';
import Tabs from '@inngest/components/Tabs/Tabs';
import { RiArrowLeftLine, RiArrowRightSLine } from '@remixicon/react';
import {
  BarChart,
  Bar,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  CartesianGrid,
  YAxis,
} from 'recharts';
import { apps, deployments, now, type Deployment } from './fixtures';
import { DeploymentDetail, Deployments, elapsed, Status } from './Deployments';
import { ResourceUsage } from './Overview';
import { LogExplorer } from './LogExplorer';

import { appData } from './appData';
import { AppSyncs, SyncBadge, utc } from './AppSyncs';
function activity(
  name: string,
  registered: ReturnType<typeof appData>['functions'],
) {
  const functions = registered.map((fn, i) => ({
    ...fn,
    runs: (name.length + 5) * (4 - (i % 4)) * 117,
    failed: (name.length + i * 7) % 23,
  }));
  const totals = functions.reduce(
    (a, f) => ({ runs: a.runs + f.runs, failed: a.failed + f.failed }),
    { runs: 0, failed: 0 },
  );
  const hours = Array.from({ length: 24 }, (_, i) => {
    const time = new Date(now - (24 - i) * 3600000);
    return {
      hour: time.toISOString().slice(11, 13) + ':00',
      weight: Math.round(
        20 + 10 * Math.sin(i / 3 + name.length) + 6 * Math.cos(i * 2),
      ),
    };
  });
  const sum = hours.reduce((n, h) => n + h.weight, 0);
  let cumulative = 0;
  const data = hours.map(({ hour, weight }) => {
    const share = (n: number) =>
      Math.round((n * (cumulative + weight)) / sum) -
      Math.round((n * cumulative) / sum);
    const failed = share(totals.failed);
    const succeeded = share(totals.runs) - failed;
    cumulative += weight;
    return { hour, succeeded, failed };
  });
  return { functions, totals, data };
}

export function AppDashboard({
  app,
  back,
}: {
  app: (typeof apps)[number];
  back: () => void;
}) {
  const [tab, setTab] = useState('Overview');
  const [detail, setDetail] = useState<Deployment>();
  const history = deployments.filter((d) => d.app === app.name);
  const live = history.find((d) => d.status === 'Deployed')!;
  const {
    syncs,
    latestSync,
    workers,
    method,
    functions: registered,
  } = appData(app);
  const latest = history[0];
  const { functions, totals, data } = activity(app.name, registered);
  return (
    <>
      <Header
        breadcrumb={[{ text: 'Apps' }, { text: app.name }]}
        infoIcon={<span className="text-muted text-xs">Sample data</span>}
        action={
          <Button
            label="Back to Compute"
            icon={<RiArrowLeftLine />}
            iconSide="left"
            kind="secondary"
            appearance="outlined"
            size="small"
            onClick={back}
          />
        }
      />
      <div
        className={
          detail
            ? 'hidden'
            : 'flex min-h-0 min-w-0 flex-1 flex-col [container-type:inline-size]'
        }
      >
        <div className="bg-canvasBase text-basis min-h-0 flex-1 overflow-auto">
          <div className="mx-auto max-w-[1320px] px-5 py-7">
            <div className="mb-5 flex flex-wrap items-center gap-3">
              <h1 className="text-2xl font-medium">{app.name}</h1>
              <Status status="Live" />
            </div>
            <Tabs value={tab} onValueChange={setTab}>
              <Tabs.List className="gap-3 overflow-x-auto">
                {[
                  'Overview',
                  'Functions',
                  'Deployments',
                  'Logs',
                  'Syncs',
                  ...(workers.length ? ['Workers'] : []),
                ].map((t) => (
                  <Tabs.Tab
                    key={t}
                    title={t}
                    value={t}
                    className="h-9 min-w-fit flex-none border-0 px-1"
                  />
                ))}
              </Tabs.List>
              <div className="pt-6">
                <Tabs.Content value="Overview">
                  <div className="space-y-5">
                    <div className="grid gap-4 sm:grid-cols-3">
                      <button
                        onClick={() => setDetail(live)}
                        className="border-subtle hover:bg-canvasSubtle rounded-lg border p-4 text-left"
                      >
                        <span className="text-muted text-sm">Live version</span>
                        <span className="mt-2 flex items-center justify-between text-2xl font-medium">
                          {live.version}
                          <RiArrowRightSLine size={18} />
                        </span>
                        <span className="text-muted text-xs">
                          Deployed {elapsed(live)}
                        </span>
                      </button>
                      <button
                        onClick={() => {
                          setDetail(undefined);
                          setTab('Functions');
                        }}
                        className="border-subtle hover:bg-canvasSubtle rounded-lg border p-4 text-left"
                      >
                        <span className="text-muted text-sm">
                          Function runs · 24h
                        </span>
                        <span className="mt-2 flex items-center justify-between text-2xl font-medium">
                          {totals.runs.toLocaleString()}
                          <RiArrowRightSLine size={18} />
                        </span>
                        <span className="text-error text-xs">
                          {totals.failed} failed
                        </span>
                      </button>
                      <button
                        className="border-subtle hover:bg-canvasSubtle rounded-lg border p-4 text-left"
                        onClick={() =>
                          setTab(workers.length ? 'Workers' : 'Functions')
                        }
                      >
                        <span className="text-muted text-sm">
                          {workers.length
                            ? 'Connected workers'
                            : 'Registered functions'}
                        </span>
                        <span className="mt-2 flex items-center justify-between text-2xl font-medium">
                          {workers.length || functions.length}
                          <RiArrowRightSLine size={18} />
                        </span>
                        <span className="text-muted text-xs">
                          Inngest Compute · {method}
                        </span>
                      </button>
                    </div>
                    {latest !== live && (
                      <button
                        className="border-subtle hover:bg-canvasSubtle flex w-full flex-wrap items-center gap-3 rounded-lg border px-4 py-3 text-left text-sm"
                        onClick={() => setDetail(latest)}
                      >
                        <Status status={latest.status} />
                        <span>
                          {latest.version}{' '}
                          {latest.status === 'Failed'
                            ? 'failed to build'
                            : 'is building'}
                          . {live.version} is still live.
                        </span>
                        <span className="text-link ml-auto">
                          View deployment
                        </span>
                      </button>
                    )}
                    <div className="grid gap-4 grid-cols-[repeat(auto-fit,minmax(min(100%,400px),1fr))]">
                      <section className="border-subtle min-w-0 space-y-4 rounded-lg border p-4">
                        <div className="flex items-center justify-between">
                          <h2 className="font-medium">Function runs</h2>
                          <span className="text-muted text-xs">
                            Last 24 hours · UTC
                          </span>
                        </div>
                        <ResponsiveContainer width="100%" height={200}>
                          <BarChart data={data}>
                            <CartesianGrid
                              vertical={false}
                              stroke="currentColor"
                              opacity={0.1}
                            />
                            <XAxis
                              dataKey="hour"
                              fontSize={12}
                              interval={5}
                              axisLine={false}
                              tickLine={false}
                            />
                            <YAxis
                              width={42}
                              fontSize={12}
                              axisLine={false}
                              tickLine={false}
                            />
                            <Tooltip
                              wrapperStyle={{ outline: 'none' }}
                              cursor={{
                                fill: 'currentColor',
                                fillOpacity: 0.05,
                              }}
                              isAnimationActive={false}
                              content={({ active, label, payload }) =>
                                active && payload?.length ? (
                                  <MetricTooltip
                                    time={String(label) + ' UTC'}
                                    metrics={payload.map((p) => ({
                                      name: String(p.name),
                                      value: Number(p.value).toLocaleString(),
                                      color: p.color,
                                    }))}
                                  />
                                ) : null
                              }
                            />
                            <Bar
                              dataKey="succeeded"
                              stackId="runs"
                              fill="#269c78"
                              isAnimationActive={false}
                            />
                            <Bar
                              dataKey="failed"
                              stackId="runs"
                              fill="#e05244"
                              isAnimationActive={false}
                            />
                          </BarChart>
                        </ResponsiveContainer>
                        <div className="flex gap-4 text-xs">
                          <span>
                            <span className="text-emerald-500">■</span>{' '}
                            Succeeded
                          </span>
                          <span>
                            <span className="text-error">■</span> Failed
                          </span>
                        </div>
                      </section>
                      <ResourceUsage days={1} appName={app.name} />
                    </div>
                    <div className="grid gap-4 grid-cols-[repeat(auto-fit,minmax(min(100%,390px),1fr))]">
                      <section className="bg-canvasSubtle rounded-lg p-0.5">
                        <div className="flex h-10 items-center justify-between px-4">
                          <h2 className="text-muted text-sm">
                            Recent deployments
                          </h2>
                          <Button
                            size="small"
                            appearance="outlined"
                            kind="secondary"
                            label="View all"
                            onClick={() => setTab('Deployments')}
                          />
                        </div>
                        <div className="bg-canvasBase border-subtle divide-light divide-y rounded-md border">
                          {history.slice(0, 3).map((d) => (
                            <button
                              key={d.id}
                              onClick={() => setDetail(d)}
                              className="hover:bg-canvasSubtle flex w-full items-center gap-3 px-4 py-3 text-left text-sm"
                            >
                              <span className="flex-1 font-medium">
                                {d.version}
                              </span>
                              <Status status={d.status} />
                              <span className="text-muted w-24 text-right text-xs">
                                {elapsed(d)}
                              </span>
                              <RiArrowRightSLine size={16} />
                            </button>
                          ))}
                        </div>
                      </section>
                      <section className="bg-canvasSubtle rounded-lg p-0.5">
                        <div className="flex h-10 items-center justify-between px-4">
                          <h2 className="text-muted text-sm">App details</h2>
                          <Button
                            kind="secondary"
                            size="small"
                            appearance="outlined"
                            label="See all syncs"
                            onClick={() => setTab('Syncs')}
                          />
                        </div>
                        <div className="border-subtle bg-canvasBase rounded-md border">
                          <button
                            className="hover:bg-canvasSubtle border-light flex w-full flex-wrap items-center gap-2 border-b px-4 py-3 text-sm"
                            onClick={() => setTab('Syncs')}
                          >
                            <span>Last sync</span>
                            <SyncBadge status={latestSync.status} />
                            <span className="text-muted ml-auto text-xs">
                              {utc(latestSync.lastSyncedAt)}
                            </span>
                            <RiArrowRightSLine size={16} />
                          </button>
                          <dl className="grid grid-cols-2 gap-3 p-4 text-sm">
                            {[
                              ['App ID', app.name],
                              ['Method', method],
                              ['Language', latestSync.sdkLanguage],
                              ['SDK version', latestSync.sdkVersion],
                            ].map(([key, value]) => (
                              <div key={key}>
                                <dt className="text-muted text-xs">{key}</dt>
                                <dd className="mt-1 truncate">{value}</dd>
                              </div>
                            ))}
                          </dl>
                        </div>
                      </section>
                    </div>
                  </div>
                </Tabs.Content>
                <Tabs.Content value="Functions">
                  <div className="bg-canvasSubtle overflow-auto rounded-lg p-0.5">
                    <table className="w-full whitespace-nowrap text-left text-sm">
                      <thead className="text-muted text-xs">
                        <tr>
                          {[
                            'Function',
                            'Trigger',
                            'Runs · 24h',
                            'Failed · 24h',
                            'Success rate',
                          ].map((s) => (
                            <th className="px-4 py-3 font-medium" key={s}>
                              {s}
                            </th>
                          ))}
                        </tr>
                      </thead>
                      <tbody className="bg-canvasBase divide-light divide-y">
                        {functions.map((f) => (
                          <tr key={f.name} className="[&>td]:p-4">
                            <td className="font-medium">{f.name}</td>
                            <td>
                              {f.triggers.map((t) => (
                                <code key={t.value} className="block text-xs">
                                  {t.type === 'CRON' ? 'Cron · ' : ''}
                                  {t.value}
                                </code>
                              ))}
                            </td>
                            <td>{f.runs.toLocaleString()}</td>
                            <td>{f.failed}</td>
                            <td>
                              {(100 - (100 * f.failed) / f.runs).toFixed(2)}%
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </Tabs.Content>
                <Tabs.Content value="Deployments">
                  <Deployments appName={app.name} open={setDetail} />
                </Tabs.Content>
                <Tabs.Content value="Logs">
                  <LogExplorer kind="app" instanceIDs={app.instanceIDs} />
                </Tabs.Content>
                <Tabs.Content value="Syncs">
                  <AppSyncs syncs={syncs} />
                </Tabs.Content>
                <Tabs.Content value="Workers">
                  <div className="bg-canvasSubtle overflow-auto rounded-lg p-0.5">
                    <table className="w-full whitespace-nowrap text-left text-sm">
                      <thead className="text-muted text-xs">
                        <tr>
                          {[
                            'Instance',
                            'Status',
                            'App version',
                            'Concurrency limit',
                            'Connected',
                            'Last heartbeat',
                          ].map((s) => (
                            <th key={s} className="px-4 py-3 font-medium">
                              {s}
                            </th>
                          ))}
                        </tr>
                      </thead>
                      <tbody className="bg-canvasBase divide-light divide-y">
                        {workers.map((w) => (
                          <tr key={w.id} className="[&>td]:p-4">
                            <td>
                              <code>{w.instanceID}</code>
                            </td>
                            <td>
                              <Status
                                status={
                                  w.status === 'READY' ? 'Ready' : w.status
                                }
                              />
                            </td>
                            <td>{w.appVersion}</td>
                            <td>{w.maxWorkerConcurrency}</td>
                            <td>{utc(w.connectedAt)}</td>
                            <td>{utc(w.lastHeartbeatAt)}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                </Tabs.Content>
              </div>
            </Tabs>
          </div>
        </div>
      </div>
      {detail && (
        <DeploymentDetail
          origin={tab}
          deployment={detail}
          onClose={() => setDetail(undefined)}
          openApp={() => {
            setDetail(undefined);
            setTab('Overview');
          }}
        />
      )}
    </>
  );
}
