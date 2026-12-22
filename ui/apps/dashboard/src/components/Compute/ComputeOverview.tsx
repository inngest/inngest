import { useRef } from 'react';
import { useAuth } from '@clerk/tanstack-react-start';
import { useQuery } from 'urql';
import { graphql } from '@/gql';
import { pathCreator } from '@/utils/urls';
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
    description: 'Your app runs on a private network with no public URL.',
  },
  {
    icon: RiTerminalBoxLine,
    title: 'Automatic setup',
    description: 'One command sets up signing keys and syncs your app.',
  },
  {
    icon: RiFlashlightLine,
    title: 'Starts in under 1s',
    description: 'New instances launch as your functions need them.',
  },
];

const ComputeAllowanceDocument = graphql(`
  query ComputeAllowance {
    account {
      id
      computeAllowance {
        cutOff
        vcpuHoursUsed
        vcpuHoursLimit
        resetsAt
      }
    }
  }
`);

// The account's usage, not the environment's: an empty environment can belong
// to an account that used compute elsewhere. Renders nothing while loading, on
// error, and when no allowance applies, such as on a paid plan. The bar shows
// vCPU-hours only, but memory has its own limit, so a cut-off account can
// have vCPU-hours left; cutOff decides.
function MonthlyComputeAllowance() {
  const [{ data }] = useQuery({ query: ComputeAllowanceDocument });
  const allowance = data?.account.computeAllowance;
  if (!allowance) return null;
  const { cutOff, vcpuHoursUsed: used, vcpuHoursLimit: limit } = allowance;
  const resets = new Date(allowance.resetsAt).toLocaleString(undefined, {
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
  });
  // Rounded down, so any usage shows as less than the full allowance.
  const left = cutOff
    ? 0
    : used === null
      ? null
      : Math.floor(Math.max(0, limit - used) * 10) / 10;
  return (
    <div className="border-subtle bg-canvasBase flex flex-col gap-3 rounded-[10px] border p-5 shadow-md">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-base">Monthly free compute allowance</h2>
        <span className="text-sm font-medium">
          {cutOff
            ? 'Used up'
            : left === null
              ? `${limit} vCPU-hours`
              : `${left.toLocaleString()} of ${limit} vCPU-hours left`}
        </span>
      </div>
      {left !== null && (
        <div
          aria-hidden="true"
          className="bg-canvasMuted h-2 overflow-hidden rounded-full"
        >
          <div
            className="bg-primary-intense h-full rounded-full"
            style={{ width: `${(left / limit) * 100}%` }}
          />
        </div>
      )}
      <p className="text-muted text-sm leading-[21px]">
        {cutOff ? (
          <>
            Hosted apps, sandboxes and builds can’t run until the allowance
            resets on {resets}.{' '}
            <Link
              className="inline-block"
              href={pathCreator.billing({
                tab: 'plans',
                ref: 'compute-allowance',
              })}
              target="_self"
            >
              Upgrade for more compute
            </Link>
          </>
        ) : left === null ? (
          'Included every month on the Free plan. This month’s usage couldn’t be loaded.'
        ) : (
          `Included every month on the Free plan. Resets ${resets}.`
        )}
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
