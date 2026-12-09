import { Button } from '@inngest/components/Button';
import { Card } from '@inngest/components/Card';
import { ComputeSetupInstructions } from './ComputeSetupInstructions';
import { Link } from '@inngest/components/Link';
import { AppsIcon } from '@inngest/components/icons/sections/Apps';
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
      className="text-basis mx-auto w-full max-w-[836px] space-y-8 font-medium"
    >
      <div>
        <h1 id="first-app-heading" className="text-2xl font-medium">
          Sync your first app
        </h1>
        <p className="text-subtle mt-2 text-base font-normal">
          Sync an app you host elsewhere or deploy on Inngest Compute.
        </p>
      </div>
      <Card
        className="bg-canvasSubtle rounded-lg"
        contentClassName="border-0 p-0.5"
      >
        <Card.Header className="bg-canvasSubtle min-h-12 justify-center border-b-0 pl-4">
          <h2 className="text-subtle flex items-center gap-3 text-sm">
            <span aria-hidden="true">
              <AppsIcon className="text-muted h-4 w-4" />
            </span>
            Deploy on Inngest Compute
          </h2>
        </Card.Header>
        <Card.Content className="border-subtle space-y-5 rounded-md border pb-5 pt-6">
          <ComputeSetupInstructions track={track} />
          <p className="text-subtle text-sm">
            Your app will appear here after it syncs.
          </p>
        </Card.Content>
      </Card>
      <Card>
        <Card.Content className="bg-canvasSubtle flex flex-wrap items-center justify-between gap-3 px-4 py-2">
          <p className="text-subtle flex items-center gap-2 text-sm">
            <RiCloudLine className="h-4 w-4" aria-hidden="true" />
            Hosting on another platform?
          </p>
          <div className="flex items-center gap-3">
            <Link
              href="https://www.inngest.com/docs/platform-and-operations/apps-and-syncs#sync-an-app"
              onClick={() => track('sync_docs_clicked')}
            >
              Learn more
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
        </Card.Content>
      </Card>
    </section>
  );
}
