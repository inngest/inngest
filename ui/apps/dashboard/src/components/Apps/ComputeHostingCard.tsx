import { Button } from '@inngest/components/Button';
import { RiCloseLine, RiExternalLinkLine } from '@remixicon/react';
import useLocalStorage from 'react-use/esm/useLocalStorage';

import { computeVerifyHref } from './useComputeAccess';
import {
  useComputeDiscovery,
  type ComputeTracking,
} from './useComputeDiscovery';

const guideHref =
  'https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-apps-compute-card';

export function ComputeHostingCard({
  dismissalKey,
  envSlug,
  tracking,
}: {
  dismissalKey: string;
  envSlug: string;
  tracking?: ComputeTracking;
}) {
  const [dismissed, setDismissed] = useLocalStorage(dismissalKey, false);
  const { section, track } = useComputeDiscovery(
    'apps_list',
    envSlug,
    tracking,
  );
  if (dismissed) return null;
  const verify = tracking?.status === 'REQUIRED';

  return (
    <aside
      ref={section}
      aria-label="Inngest Compute"
      className="bg-canvasSubtle mb-6 flex flex-wrap items-center gap-3 rounded-md border border-subtle py-4 pl-4 pr-3"
    >
      <img
        src="/images/compute-module.svg"
        alt=""
        width="92"
        height="64"
        className="object-contain dark:invert"
      />
      <div className="flex min-w-40 flex-1 flex-col gap-1">
        <h2 className="text-basis text-base font-medium">
          Host your next app on Inngest
        </h2>
        <p className="text-muted text-sm">
          {verify
            ? 'Verify your account once, then deploy a new app to Inngest Compute from your terminal.'
            : 'Deploy a new app to Inngest Compute from your terminal.'}
        </p>
      </div>
      <div className="flex items-center gap-3">
        {verify && (
          <Button
            kind="primary"
            label="Verify account"
            onClick={() => track('verify_clicked')}
            href={computeVerifyHref(tracking.accountID)}
          />
        )}
        <Button
          kind="secondary"
          appearance="outlined"
          label="View setup guide"
          icon={<RiExternalLinkLine />}
          iconSide="right"
          onClick={() => track('setup_guide_clicked')}
          href={guideHref}
          target="_blank"
          rel="noopener noreferrer"
        />
        <Button
          kind="secondary"
          appearance="ghost"
          size="small"
          icon={<RiCloseLine />}
          aria-label="Dismiss hosting suggestion"
          onClick={() => {
            track('dismissed');
            setDismissed(true);
          }}
        />
      </div>
    </aside>
  );
}
