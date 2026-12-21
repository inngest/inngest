import type { ReactNode } from 'react';
import { CodeLine } from '@inngest/components/CodeLine';
import { Link } from '@inngest/components/Link';

import { computeVerifyHref } from './useComputeAccess';
import type { ComputeTracking } from './useComputeDiscovery';

export function ComputeSetupInstructions({
  track,
  beforeManualSetup,
  title = 'Deploy your app',
  guideHref = 'https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-apps-empty-state#1-create-an-app',
  tracking,
}: {
  track: (action: string) => void;
  beforeManualSetup?: ReactNode;
  title?: string;
  guideHref?: string;
  tracking?: ComputeTracking;
}) {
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
      <CodeLine
        variant="outlined"
        code="npx inngest-cli@latest deploy"
        onCopyClick={() => track('deploy_copy_clicked')}
      />
    </div>
  );
}
