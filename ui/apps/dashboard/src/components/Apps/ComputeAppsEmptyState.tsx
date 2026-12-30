import { Button } from '@inngest/components/Button';
import { ComputeSetupInstructions } from './ComputeSetupInstructions';
import { Link } from '@inngest/components/Link';
import { RiCloudLine } from '@remixicon/react';
import { useNavigate } from '@tanstack/react-router';
import {
  type ComputeTracking,
  useComputeDiscovery,
} from './useComputeDiscovery';
import { pathCreator } from '@/utils/urls';

type Props = {
  envSlug: string;
  tracking?: ComputeTracking;
  preview?: 'compute';
};

export function ComputeAppsEmptyState({ envSlug, tracking, preview }: Props) {
  const navigate = useNavigate();
  const syncPath = pathCreator.createApp({ envSlug });
  const { section, track } = useComputeDiscovery(
    'apps_empty',
    envSlug,
    tracking,
  );

  return (
    <section
      ref={section}
      aria-labelledby="first-app-heading"
      className="text-basis mx-auto w-full max-w-[800px] space-y-8"
    >
      <div>
        <h1 id="first-app-heading" className="text-2xl">
          Sync your first app
        </h1>
        <p className="text-subtle mt-1.5 text-sm leading-[21px]">
          An app is a group of functions you deploy together. Inngest Compute
          hosts your app and automatically syncs it on deploy.{' '}
          <Link
            className="inline-block"
            href="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute"
            onClick={() => track('deployment_guide_clicked')}
          >
            View deployment guide
          </Link>
        </p>
      </div>
      <div className="space-y-6">
        <ComputeSetupInstructions track={track} tracking={tracking} />
        <p className="text-subtle text-sm">
          Your app will appear here after it syncs.
        </p>
      </div>
      <div className="border-subtle flex flex-wrap items-center justify-between gap-3 border-t pt-5">
        <p className="text-subtle flex items-center gap-2 text-sm">
          <RiCloudLine className="h-4 w-4" aria-hidden="true" />
          Already hosting your app elsewhere?
        </p>
        <div className="flex items-center gap-3">
          <Link
            href="https://www.inngest.com/docs/platform-and-operations/apps-and-syncs#sync-an-app"
            onClick={() => track('sync_docs_clicked')}
          >
            View docs
          </Link>
          <Button
            kind="primary"
            appearance="outlined"
            label="Sync app"
            onClick={() => {
              track('sync_button_clicked');
              void navigate({
                to: syncPath,
                search: { entry: 'external_host', preview },
              });
            }}
          />
        </div>
      </div>
    </section>
  );
}
