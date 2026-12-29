import { useDeployments } from './useDeployments';
import { HostedServeApps } from './HostedServeApps';
import type { LogSource } from './useComputeLogs';
import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Header } from '@inngest/components/Header/Header';
import Tabs from '@inngest/components/Tabs/Tabs';
import { Modal } from '@inngest/components/Modal';
import { RiAddLine } from '@remixicon/react';
import { ComputeSetupInstructions } from '../Apps/ComputeSetupInstructions';
import { Overview } from './Overview';
import { computeTabs } from './computeTabs';
import type { Environment } from '@/utils/environments';
import { Deployments, DeploymentDetail } from './Deployments';
import { LogExplorer } from './LogExplorer';
import type { Deployment } from './fixtures';

export function ComputeDashboard({
  logSource,
  environment,
}: {
  logSource: LogSource;
  // environment adds the Compute page tabs and the setup note for a
  // non-production environment; the sample demo has none.
  environment?: Pick<Environment, 'name' | 'slug'>;
}) {
  const [deploymentApp, setDeploymentApp] = useState('All apps');
  const [tab, setTab] = useState('Overview');
  const [detail, setDetail] = useState<Deployment>();
  const [setup, setSetup] = useState(false);

  const { query, rows, now } = useDeployments(
    logSource,
    tab !== 'Logs' && !detail,
  );
  const remote = logSource !== 'sample';
  const notice =
    remote && query.isError ? (
      <p role="alert" className="text-error text-sm mb-4">
        {query.error instanceof Error &&
        query.error.message.startsWith('Compute deployments')
          ? query.error.message
          : 'Could not load deployments.'}{' '}
        <button className="text-link" onClick={() => void query.refetch()}>
          Retry
        </button>
      </p>
    ) : remote && query.isPending ? (
      <p className="text-muted text-sm">Loading deployments…</p>
    ) : remote && rows.length === 100 ? (
      <p className="text-muted text-xs mb-3">
        Showing the latest 100 deployment attempts. Counts and filters apply to
        these records.
      </p>
    ) : null;
  const ready = !remote || !!query.data;
  function showDeployments(app = 'All apps') {
    setDeploymentApp(app);
    setTab('Deployments');
  }

  return (
    <>
      <Header
        showDivider={!!detail}
        breadcrumb={[{ text: 'Compute' }]}
        tabs={environment && computeTabs(environment.slug)}
        infoIcon={
          logSource === 'sample' ? (
            <span className="text-muted text-xs">Sample data</span>
          ) : undefined
        }
        action={
          <Button
            label="Deploy app"
            icon={<RiAddLine />}
            iconSide="left"
            size="small"
            onClick={() => setSetup(true)}
          />
        }
      />
      <Modal isOpen={setup} onClose={setSetup}>
        <Modal.Header>Inngest Compute</Modal.Header>
        <Modal.Body>
          <ComputeSetupInstructions
            track={() => undefined}
            environment={environment}
          />
        </Modal.Body>
        <Modal.Footer className="flex justify-end">
          <Button
            kind="secondary"
            appearance="outlined"
            label="Close"
            onClick={() => setSetup(false)}
          />
        </Modal.Footer>
      </Modal>
      <div
        className={
          detail
            ? 'hidden'
            : 'flex min-h-0 min-w-0 flex-1 flex-col [container-type:inline-size]'
        }
      >
        <Tabs
          value={tab}
          onValueChange={(next) => {
            if (next === 'Deployments') showDeployments();
            else setTab(next);
          }}
          className="bg-canvasBase text-basis min-h-0 flex-1"
        >
          <Tabs.List className="shrink-0 gap-2 px-4">
            {['Overview', 'Deployments', 'Logs'].map((t) => (
              <Tabs.Tab
                key={t}
                title={t}
                value={t}
                className="h-[30px] min-w-0 flex-none border-0 px-1"
              />
            ))}
          </Tabs.List>
          <div className="min-h-0 flex-1 overflow-auto p-5">
            <Tabs.Content value="Overview">
              {notice}
              {ready && (
                <Overview
                  deployments={rows}
                  now={now}
                  remote={remote}
                  showDeployments={showDeployments}
                  openDeployment={setDetail}
                />
              )}
              {logSource !== 'sample' && (
                <div className="mt-6">
                  <HostedServeApps envID={logSource.environmentID} />
                </div>
              )}
            </Tabs.Content>
            <Tabs.Content value="Deployments">
              {notice}
              {ready && (
                <Deployments
                  deployments={rows}
                  now={now}
                  remote={remote}
                  open={setDetail}
                  initialApp={deploymentApp}
                />
              )}
            </Tabs.Content>
            <Tabs.Content value="Logs">
              <LogExplorer logSource={logSource} />
            </Tabs.Content>
          </div>
        </Tabs>
      </div>
      {detail && (
        <DeploymentDetail
          source={logSource}
          origin={tab}
          deployment={detail}
          onClose={() => setDetail(undefined)}
        />
      )}
    </>
  );
}
