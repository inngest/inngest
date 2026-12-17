import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Header } from '@inngest/components/Header/Header';
import Tabs from '@inngest/components/Tabs/Tabs';
import { Modal } from '@inngest/components/Modal';
import { RiAddLine } from '@remixicon/react';
import { ComputeSetupInstructions } from '../Apps/ComputeSetupInstructions';
import { Overview } from './Overview';
import { Deployments, DeploymentDetail } from './Deployments';
import { LogExplorer } from './LogExplorer';
import type { Deployment } from './fixtures';

export function ComputeDashboard({
  openApp,
}: {
  openApp: (name: string) => void;
}) {
  const [tab, setTab] = useState('Overview');
  const [detail, setDetail] = useState<Deployment>();
  const [setup, setSetup] = useState(false);
  return (
    <>
      <Header
        showDivider={!!detail}
        breadcrumb={[{ text: 'Compute' }]}
        infoIcon={<span className="text-muted text-xs">Sample data</span>}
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
          <ComputeSetupInstructions track={() => undefined} />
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
          onValueChange={setTab}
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
          <div className="min-h-0 flex-1 overflow-auto px-5 py-8">
            <Tabs.Content value="Overview">
              <Overview
                openApp={(app) => openApp(app.name)}
                openDeployment={setDetail}
                viewAll={() => setTab('Deployments')}
              />
            </Tabs.Content>
            <Tabs.Content value="Deployments">
              <Deployments open={setDetail} />
            </Tabs.Content>
            <Tabs.Content value="Logs">
              <LogExplorer />
            </Tabs.Content>
          </div>
        </Tabs>
      </div>
      {detail && (
        <DeploymentDetail
          origin={tab}
          deployment={detail}
          onClose={() => setDetail(undefined)}
          openApp={(name) => {
            setDetail(undefined);
            openApp(name);
          }}
        />
      )}
    </>
  );
}
