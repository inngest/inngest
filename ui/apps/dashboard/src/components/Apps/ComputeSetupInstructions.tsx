import type { ReactNode } from 'react';
import { CodeLine } from '@inngest/components/CodeLine';
import { Link } from '@inngest/components/Link';

import { staticSlugs, type Environment } from '@/utils/environments';
import { computeVerifyHref } from './useComputeAccess';
import type { ComputeTracking } from './useComputeDiscovery';

export function ComputeSetupInstructions({
  track,
  beforeManualSetup,
  title = 'Deploy your app',
  guideHref = 'https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-apps-empty-state#1-create-an-app',
  tracking,
  environment,
}: {
  track: (action: string) => void;
  beforeManualSetup?: ReactNode;
  title?: string;
  guideHref?: string;
  tracking?: ComputeTracking;
  // environment is the one the page is for. A login approved with the
  // default settings deploys to Production, so any other environment shows
  // how to deploy to it.
  environment?: Pick<Environment, 'name' | 'slug'>;
}) {
  const other =
    environment && environment.slug !== staticSlugs.production
      ? environment
      : undefined;
  return (
    <div>
      {tracking?.status === 'REQUIRED' && (
        <div className="mb-5">
          <h3 className="text-base leading-6">Verify your account</h3>
          <p className="text-subtle mt-0.5 text-sm leading-[21px]">
            Before your first deploy, we verify a US mobile number and a US
            credit or debit card to prevent abuse. It takes about a minute, and
            you won’t be charged for verification.{' '}
            <Link
              className="inline-block"
              href={computeVerifyHref(tracking.accountID)}
              target="_self"
              onClick={() => track('verify_clicked')}
            >
              Verify account
            </Link>
          </p>
        </div>
      )}
      {beforeManualSetup}
      <h3 className="text-base leading-6">{title}</h3>
      <p className="text-subtle mb-3 mt-0.5 text-sm leading-[21px]">
        Start Docker and open your app folder.{' '}
        <Link
          className="inline-block"
          href={guideHref}
          onClick={() => track('setup_guide_clicked')}
        >
          Set up your Dockerfile and inngest.toml
        </Link>
      </p>
      {other && (
        <p className="text-subtle mb-3 text-sm leading-[21px]">
          Deploys go to the environment your CLI login is approved for, which is
          Production by default. To deploy to {other.name}, run{' '}
          <code>npx inngest-cli@latest login --force</code>, select Customize
          permissions, and choose {other.name} or all environments. Then run:
        </p>
      )}
      <CodeLine
        variant="outlined"
        code={
          other
            ? `INNGEST_ENV=${other.slug} npx inngest-cli@latest deploy`
            : 'npx inngest-cli@latest deploy'
        }
        onCopyClick={() => track('deploy_copy_clicked')}
      />
    </div>
  );
}
