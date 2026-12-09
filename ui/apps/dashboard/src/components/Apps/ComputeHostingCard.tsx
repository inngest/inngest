import { Button } from '@inngest/components/Button';
import { RiCloseLine, RiExternalLinkLine } from '@remixicon/react';
import useLocalStorage from 'react-use/esm/useLocalStorage';

import {
  useComputeDiscovery,
  type ComputeTracking,
} from './useComputeDiscovery';

const guidePath =
  '/docs/durable-execution/deploying-functions/inngest-compute/quick-start';
const docsOrigin =
  import.meta.env.VITE_VERCEL_ENV === 'preview'
    ? 'https://website-git-docs-inngest-deploy-inngest.vercel.app'
    : 'https://www.inngest.com';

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

  return (
    <aside
      ref={section}
      aria-label="Inngest Compute"
      className="bg-canvasSubtle mb-6 flex flex-wrap items-center gap-3 rounded-md border border-subtle py-4 pl-4 pr-3"
    >
      <div
        aria-hidden="true"
        className="bg-contrast text-onContrast flex h-16 w-[92px] shrink-0 items-center justify-center rounded-md"
      >
        <span className="h-14 w-20 bg-current [mask:url('/images/compute-module.svg')_center/contain_no-repeat]" />
      </div>
      <div className="flex min-w-40 flex-1 flex-col gap-1">
        <h2 className="text-basis text-base font-medium">
          Host your next app on Inngest
        </h2>
        <p className="text-muted text-sm">
          Deploy a new app to Inngest Compute from your terminal.
        </p>
      </div>
      <div className="flex items-center gap-3">
        <Button
          kind="secondary"
          appearance="outlined"
          label="View setup guide"
          icon={<RiExternalLinkLine />}
          iconSide="right"
          onClick={() => track('setup_guide_clicked')}
          href={docsOrigin + guidePath}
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
