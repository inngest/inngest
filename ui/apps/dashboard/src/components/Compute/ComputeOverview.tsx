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
    icon: RiLockLine,
    title: 'Private by default',
    description: 'Your functions run on a private network with no public URL.',
  },
  {
    icon: RiTerminalBoxLine,
    title: 'Automatic setup',
    description:
      'Deploy with one command. No signing keys or endpoints to configure.',
  },
  {
    icon: RiFlashlightLine,
    title: 'Starts in under 1s',
    description:
      'When a function needs to run, a new instance can launch in under a second.',
  },
];

// An empty environment doesn't tell us how much the account has used.
function MonthlyComputeAllowance() {
  return (
    <div className="border-subtle bg-canvasBase flex flex-col gap-3 rounded-[10px] border p-5 shadow-md">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-base">Monthly free compute allowance</h2>
        <span className="text-sm font-medium">100 vCPU-hours</span>
      </div>
      <div aria-hidden="true" className="bg-primary-intense h-2 rounded-full" />
      <p className="text-muted text-sm leading-[21px]">
        Included every month on the Free plan. Card verification is free.
      </p>
    </div>
  );
}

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
  const environment = useEnvironment();
  const setup = useRef<HTMLDivElement>(null);
  const details = useRef<HTMLDetailsElement>(null);
  const instructions = (
    <div
      ref={setup}
      tabIndex={-1}
      className="flex flex-col gap-6 rounded-md focus-visible:outline-offset-4 [&_h3]:text-sm [&_h3]:font-medium"
    >
      <ComputeSetupInstructions
        track={track}
        tracking={tracking}
        environment={environment}
        beforeManualSetup={
          <ComputeAgentPrompt
            onCopy={() => track('agent_prompt_copy_clicked')}
          />
        }
        title="Start manually"
        guideHref="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-compute-overview#1-create-an-app"
      />
    </div>
  );

  return (
    <>
      <Header
        breadcrumb={[{ text: 'Compute' }]}
        tabs={computeTabs(envSlug)}
        action={
          hosted.length > 0 && (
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
          )
        }
      />
      <div className="bg-canvasBase flex flex-1 flex-col items-center overflow-auto px-6 py-12">
        <section
          ref={section}
          aria-labelledby="compute-heading"
          className={`text-basis mx-auto flex w-full flex-col gap-10 ${
            hosted.length ? 'max-w-[1080px]' : 'max-w-[900px]'
          }`}
        >
          {hosted.length ? (
            <>
              <HostedApps apps={hosted} envSlug={envSlug} track={track} />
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
                  Deploy your apps on Inngest
                </h1>
                <p className="text-subtle text-sm leading-relaxed">
                  Host your functions on Inngest without setting up a server or
                  a separate cloud account.
                </p>
              </div>
              <div className="flex flex-col gap-8">
                <MonthlyComputeAllowance />
                <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
                  {benefits.map((benefit) => (
                    <ValuePropItem key={benefit.title} {...benefit} />
                  ))}
                </div>
              </div>
              <hr className="border-subtle" />
              <div className="flex flex-col gap-6">
                <h2 className="text-lg">Get started</h2>
                {instructions}
                <Link
                  className="self-start"
                  href="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute?ref=cloud-compute-overview"
                  target="_blank"
                  onClick={() => track('deployment_guide_clicked')}
                >
                  Learn more about Inngest Compute
                </Link>
              </div>
            </>
          )}
        </section>
      </div>
    </>
  );
}
