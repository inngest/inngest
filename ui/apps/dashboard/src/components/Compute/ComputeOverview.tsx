import { useRef } from 'react';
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

export function ComputeOverview({
  envSlug,
  tracking,
}: {
  envSlug: string;
  tracking: ComputeTracking;
}) {
  const { section, track } = useComputeDiscovery(
    'compute_overview',
    envSlug,
    tracking,
  );
  const setup = useRef<HTMLDivElement>(null);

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
          <div className="flex flex-col gap-2">
            <h1 id="compute-heading" className="text-2xl">
              Inngest Compute
            </h1>
            <p className="text-subtle text-sm leading-relaxed">
              Host your functions on Inngest without setting up a server or a
              separate cloud account.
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
          <div
            ref={setup}
            tabIndex={-1}
            className="flex flex-col gap-6 rounded-md focus-visible:outline-offset-4"
          >
            <h2 className="text-lg">Get started</h2>
            <ComputeSetupInstructions
              track={track}
              tracking={tracking}
              title="Deploy from your terminal"
              guideHref="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-compute-overview#1-create-an-app"
            />
            <p className="text-subtle text-sm">
              After you deploy, you’ll find your app in Apps.
            </p>
          </div>
        </section>
      </div>
    </>
  );
}
