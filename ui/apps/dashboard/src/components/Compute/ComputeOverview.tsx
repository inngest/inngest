import { useRef } from 'react';
import { useAuth } from '@clerk/tanstack-react-start';
import { useEnvironment } from '@/components/Environments/environment-context';
import { useApps, type FlattenedApp } from '@/components/Apps/useApps';
import { ComputeAgentPrompt } from './ComputeAgentPrompt';
import { HostedApps } from './HostedApps';
import { Button } from '@inngest/components/Button';
import { ValuePropItem } from '@inngest/components/FeatureEmptyState/ValuePropItem';
import { Link } from '@inngest/components/Link';
import { Header } from '@inngest/components/Header/Header';
import {
  RiAddLine,
  RiCpuLine,
  RiFlashlightLine,
  RiLockLine,
  RiTerminalBoxLine,
} from '@remixicon/react';
import { ComputeSetupInstructions } from '@/components/Apps/ComputeSetupInstructions';
import { computeTabs } from './computeTabs';
import {
  type ComputeTracking,
  useComputeDiscovery,
} from '@/components/Apps/useComputeDiscovery';

const hostedContext = { view: 'hosted_apps' };
const emptyContext = { view: 'empty' };

const benefits = [
  {
    icon: RiCpuLine,
    title: 'Free to start',
    description:
      'Get 100 vCPU-hours per month on the Free plan. Card verification is free.',
  },
  {
    icon: RiLockLine,
    title: 'Secure',
    description:
      'Your app has no public URL, so internet traffic can’t reach it directly.',
  },
  {
    icon: RiFlashlightLine,
    title: 'Fast',
    description:
      'New instances can launch in under a second when your functions need them.',
  },
  {
    icon: RiTerminalBoxLine,
    title: 'Simple',
    description:
      'Deploy with one command. No signing keys or endpoints to configure.',
  },
];

type OverviewProps = { envSlug: string; tracking: ComputeTracking };

export function ComputeOverview(props: OverviewProps) {
  const { id: envID } = useEnvironment();
  const { userId } = useAuth();
  const { data, error, refetch } = useApps({
    envID,
    userId,
    isArchived: false,
  });
  if (!data) {
    return (
      <>
        <Header
          breadcrumb={[{ text: 'Compute' }]}
          tabs={computeTabs(props.envSlug)}
        />
        <div className="text-subtle p-12 text-center text-sm">
          {error ? (
            <p role="alert">
              Couldn’t load hosted apps.{' '}
              <button className="text-link" onClick={() => void refetch()}>
                Retry
              </button>
            </p>
          ) : (
            <p role="status">Loading hosted apps…</p>
          )}
        </div>
      </>
    );
  }
  // CONNECT also represents external workers. Only show confirmed Compute apps.
  const hosted = data.filter((app) => app.isDeployedOnInngest);
  return <OverviewContent key={envID} {...props} hosted={hosted} />;
}

function OverviewContent({
  envSlug,
  tracking,
  hosted,
}: OverviewProps & { hosted: FlattenedApp[] }) {
  const { section, track } = useComputeDiscovery(
    'compute_overview',
    envSlug,
    tracking,
    hosted.length ? hostedContext : emptyContext,
  );
  const setup = useRef<HTMLDivElement>(null);
  const details = useRef<HTMLDetailsElement>(null);
  const instructions = (
    <div
      ref={setup}
      tabIndex={-1}
      className="flex flex-col gap-6 rounded-md focus-visible:outline-offset-4"
    >
      <ComputeSetupInstructions
        track={track}
        tracking={tracking}
        beforeManualSetup={
          <ComputeAgentPrompt
            onCopy={() => track('agent_prompt_copy_clicked')}
          />
        }
        title="Start manually"
        guideHref="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-compute-overview#1-create-an-app"
      />
      {!hosted.length && (
        <p className="text-subtle text-sm">
          After you deploy, you’ll find your app in Apps.
        </p>
      )}
    </div>
  );

  return (
    <>
      <Header
        breadcrumb={[{ text: 'Compute' }]}
        tabs={computeTabs(envSlug)}
        action={
          <Button
            kind="primary"
            size="small"
            icon={<RiAddLine />}
            label="Deploy app"
            onClick={() => {
              track('deploy_clicked');
              if (details.current) details.current.open = true;
              setup.current?.focus();
              setup.current?.scrollIntoView({ block: 'center' });
            }}
          />
        }
      />
      <div className="bg-canvasBase flex flex-1 flex-col items-center overflow-auto px-6 py-12">
        <section
          ref={section}
          aria-labelledby="compute-heading"
          className="text-basis mx-auto flex w-full max-w-[800px] flex-col gap-10"
        >
          {hosted.length ? (
            <>
              <HostedApps
                apps={hosted}
                envSlug={envSlug}
                onAppClick={() => track('hosted_app_clicked')}
              />
              <details ref={details}>
                <summary
                  onClick={() => {
                    if (!details.current?.open) track('deploy_clicked');
                  }}
                  className="text-subtle mb-4 cursor-pointer text-sm"
                >
                  Deploy another app
                </summary>
                {instructions}
              </details>
            </>
          ) : (
            <>
              <div className="flex flex-col gap-2">
                <h1 id="compute-heading" className="text-2xl">
                  Inngest Compute
                </h1>
                <p className="text-subtle text-sm leading-relaxed">
                  Host your functions on Inngest without setting up a server or
                  a separate cloud account.
                </p>
                <Link
                  href="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute?ref=cloud-compute-overview"
                  target="_blank"
                  onClick={() => track('deployment_guide_clicked')}
                >
                  Learn more about Inngest Compute
                </Link>
              </div>
              <div className="grid grid-cols-1 gap-x-8 gap-y-6 sm:grid-cols-2">
                {benefits.map((benefit) => (
                  <ValuePropItem key={benefit.title} {...benefit} />
                ))}
              </div>
              <hr className="border-subtle" />
              <div className="flex flex-col gap-6">
                <h2 className="text-lg">Get started</h2>
                {instructions}
              </div>
            </>
          )}
        </section>
      </div>
    </>
  );
}
