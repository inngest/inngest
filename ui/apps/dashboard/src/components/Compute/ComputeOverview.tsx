import { useRef } from 'react';
import { Button } from '@inngest/components/Button';
import { Header } from '@inngest/components/Header/Header';
import {
  RiAddLine,
  RiCpuLine,
  RiFlashlightLine,
  RiLockLine,
  RiTerminalBoxLine,
} from '@remixicon/react';
import { ComputeSetupInstructions } from '@/components/Apps/ComputeSetupInstructions';
import {
  type ComputeTracking,
  useComputeDiscovery,
} from '@/components/Apps/useComputeDiscovery';

const benefits = [
  {
    Icon: RiCpuLine,
    title: 'Free to start',
    description:
      'The Free plan includes 100 vCPU-hours per month. There’s no charge to verify your card.',
  },
  {
    Icon: RiLockLine,
    title: 'Secure',
    description:
      'Your app has no public URL. Requests from the internet can’t reach it directly.',
  },
  {
    Icon: RiFlashlightLine,
    title: 'Fast',
    description:
      'When a function needs to run, a new instance can launch in under a second.',
  },
  {
    Icon: RiTerminalBoxLine,
    title: 'Simple',
    description:
      'Deploy with one command. There are no signing keys or endpoints to configure.',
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
        tabs={[{ href: `/env/${envSlug}/compute`, children: 'Overview' }]}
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
      <div className="bg-canvasBase h-full w-full overflow-y-auto">
        <section
          ref={section}
          aria-labelledby="compute-heading"
          className="text-basis mx-auto w-full max-w-[816px] px-6 py-16"
        >
          <h1 id="compute-heading" className="text-2xl">
            Deploy your first app to Inngest Compute
          </h1>
          <p className="text-subtle mt-2 text-sm leading-relaxed">
            Host your functions on Inngest without setting up a server or a
            separate cloud account.
          </p>
          <div className="mt-6 grid grid-cols-1 gap-4 sm:grid-cols-2">
            {benefits.map(({ Icon, title, description }) => (
              <div
                key={title}
                className="border-subtle bg-canvasBase rounded-md border p-3"
              >
                <div className="text-muted flex h-9 w-9 items-center justify-center">
                  <Icon className="h-6 w-6" aria-hidden="true" />
                </div>
                <h2 className="mt-3 text-base">{title}</h2>
                <p className="text-muted mt-1 text-xs leading-relaxed">
                  {description}
                </p>
              </div>
            ))}
          </div>
          <div
            ref={setup}
            tabIndex={-1}
            className="mt-10 rounded-md focus-visible:outline-offset-4"
          >
            <ComputeSetupInstructions
              track={track}
              tracking={tracking}
              title="Deploy from your terminal"
              guideHref="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-compute-overview#1-create-an-app"
            />
            <p className="text-subtle mt-5 text-sm">
              After you deploy, you’ll find your app in Apps.
            </p>
          </div>
        </section>
      </div>
    </>
  );
}
