import { useRef, type ReactNode } from 'react';
import { useAuth, useOrganization } from '@clerk/tanstack-react-start';
import { useQuery } from '@tanstack/react-query';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';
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

type ComputeAllowance = {
  applies: boolean;
  cutOff: boolean;
  vcpuHoursUsed?: number;
  // int64 fields arrive as strings.
  vcpuHoursLimit?: string;
  resetsAt: string;
};

// The account's allowance, not the environment's: an empty environment can
// belong to an account that used compute elsewhere. null until it loads, when
// the read fails, and while the API doesn't have the endpoint yet (404).
function useComputeAllowance(): ComputeAllowance | null {
  const apiFetch = useInngestAPIFetch();
  const { organization } = useOrganization();
  const { data } = useQuery({
    // The account is in the key so switching organizations doesn't show the
    // last one's allowance.
    queryKey: ['compute-allowance', organization?.publicMetadata.accountID],
    queryFn: async () => {
      const response = await apiFetch('/v2/account/compute-allowance');
      if (response.status === 404) return null;
      if (!response.ok) {
        throw new Error(`Compute allowance request failed: ${response.status}`);
      }
      return ((await response.json()) as { data: ComputeAllowance }).data;
    },
    // Usage is checked every 5 minutes, and each read scans the month's
    // usage events.
    staleTime: 5 * 60 * 1000,
  });
  return data ?? null;
}

// For accounts without the allowance, such as paid plans.
const noAllowanceLine = 'No monthly limit during early access.';

// The bar shows vCPU-hours only, but memory has its own limit, so a cut-off
// account can have vCPU-hours left; cutOff decides.
function MonthlyComputeAllowance() {
  const allowance = useComputeAllowance();
  // Until the allowance loads, and when it can't, the card shows the Free
  // plan's allowance.
  let label: string | null = '100 vCPU-hours';
  let left: number | null = 1;
  let line: ReactNode =
    'Included every month on the Free plan. Card verification is free.';
  // An account that just upgraded can still be cut off for a few minutes,
  // until the cutoff job restores it; it isn't told to upgrade.
  if (allowance && !allowance.applies) {
    label = null;
    line = noAllowanceLine;
  } else if (allowance?.cutOff) {
    label = 'Used up';
    left = 0;
    line = (
      <>
        Hosted apps, sandboxes and builds can’t run until the allowance resets
        on {formatReset(allowance.resetsAt)}.{' '}
        <Link
          className="inline-block"
          href={pathCreator.billing({ tab: 'plans', ref: 'compute-allowance' })}
          target="_self"
        >
          Upgrade for more compute
        </Link>
      </>
    );
  } else if (allowance) {
    const limit = Number(allowance.vcpuHoursLimit);
    const used = allowance.vcpuHoursUsed;
    if (used === undefined) {
      label = `${limit} vCPU-hours`;
      left = null;
      line =
        'Included every month on the Free plan. This month’s usage couldn’t be loaded.';
    } else {
      // Rounded down, so any usage shows as less than the full allowance.
      const hours = Math.floor(Math.max(0, limit - used) * 10) / 10;
      label = `${hours.toLocaleString()} of ${limit} vCPU-hours left`;
      left = hours / limit;
      line = `Included every month on the Free plan. Resets ${formatReset(
        allowance.resetsAt,
      )}.`;
    }
  }
  return (
    <div className="border-subtle bg-canvasBase flex flex-col gap-3 rounded-[10px] border p-5 shadow-md">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-base">Monthly free compute allowance</h2>
        {label && <span className="text-sm font-medium">{label}</span>}
      </div>
      {left === 1 ? (
        <div
          aria-hidden="true"
          className="bg-primary-intense h-2 rounded-full"
        />
      ) : (
        left !== null && (
          <div
            aria-hidden="true"
            className="bg-canvasMuted h-2 overflow-hidden rounded-full"
          >
            <div
              className="bg-primary-intense h-full rounded-full"
              style={{ width: `${left * 100}%` }}
            />
          </div>
        )
      )}
      <p className="text-muted text-sm leading-[21px]">{line}</p>
    </div>
  );
}

function formatReset(resetsAt: string) {
  return new Date(resetsAt).toLocaleString(undefined, {
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
    timeZoneName: 'short',
  });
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
