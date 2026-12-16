import { useState } from 'react';
import { useOrganization } from '@clerk/tanstack-react-start';
import { ComputeSetupInstructions } from '@/components/Apps/ComputeSetupInstructions';
import { useComputeAccess } from '@/components/Apps/useComputeAccess';
import { useComputeDiscovery } from '@/components/Apps/useComputeDiscovery';
import { staticSlugs } from '@/utils/environments';
import { Button } from '@inngest/components/Button';
import { CodeLine } from '@inngest/components/CodeLine';
import { Link } from '@inngest/components/Link';
import TabCards from '@inngest/components/TabCards/TabCards';
import { IconVercel } from '@inngest/components/icons/platforms/Vercel';
import { RiBox3Line, RiCodeLine, RiInputCursorMove } from '@remixicon/react';
import { createFileRoute, useNavigate } from '@tanstack/react-router';

import { ManualSync } from '@/components/Apps/SyncNew/ManualSync';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute('/_authed/env/$envSlug/apps/sync-new/')({
  component: SyncNewPage,
  validateSearch: (
    search: Record<string, unknown>,
  ): { entry?: 'external_host'; preview?: 'compute' } => ({
    entry: search.entry === 'external_host' ? 'external_host' : undefined,
    preview:
      import.meta.env.VITE_VERCEL_ENV === 'preview' &&
      search.preview === 'compute'
        ? 'compute'
        : undefined,
  }),
});

function SyncNewPage() {
  const { envSlug } = Route.useParams();
  const { entry, preview } = Route.useSearch();
  const { organization } = useOrganization();
  return (
    <SyncMethods
      key={JSON.stringify([organization?.id, envSlug, entry, preview])}
      envSlug={envSlug}
      accountID={organization?.publicMetadata.accountID}
      externalHost={entry === 'external_host'}
      preview={preview === 'compute'}
    />
  );
}

function SyncMethods({
  envSlug,
  accountID,
  externalHost,
  preview,
}: {
  envSlug: string;
  accountID: unknown;
  externalHost: boolean;
  preview: boolean;
}) {
  const production = envSlug === staticSlugs.production;
  const access = useComputeAccess(production && !preview, accountID);
  const showCompute = Boolean(access) || (production && preview);
  const [choice, setChoice] = useState('manual');
  const method = choice === 'compute' && !showCompute ? 'manual' : choice;
  const { section, track } = useComputeDiscovery(
    'sync_new',
    envSlug,
    access ?? undefined,
    {
      entry_source: externalHost ? 'external_host' : 'general',
      method,
    },
  );
  const navigate = useNavigate();
  const tabClass = showCompute
    ? 'min-w-36 shrink-0 whitespace-nowrap px-3'
    : 'w-36';
  const labelClass = showCompute
    ? 'flex items-center justify-center gap-1.5'
    : 'flex items-center gap-1.5';
  const appsURL = pathCreator.apps({ envSlug });

  return (
    <div
      className={`bg-canvasBase text-basis h-full overflow-y-auto${
        showCompute ? ' px-4' : ''
      }`}
    >
      <section ref={section} className="mx-auto mt-16 max-w-screen-md text-sm">
        <h2 className="text-basis mb-4 text-xl">Sync your app to Inngest</h2>
        <p className="mb-6 text-sm">
          {showCompute
            ? 'If you host your app on another platform, sync it to tell Inngest where to find your functions.'
            : 'Since your code is hosted on another platform, you need to register where your functions are hosted with Inngest.'}{' '}
          <Link
            className="inline-block"
            size="small"
            href="https://www.inngest.com/docs/apps/cloud?ref=app-onboarding-sync-app"
            target="_blank"
          >
            Learn more about syncs
          </Link>
        </p>

        <h4 className="mb-4 text-sm font-medium">Choose syncing method:</h4>
        <TabCards
          value={method}
          onValueChange={(next) => {
            setChoice(next);
            track('method_selected', { method: next, previous_method: method });
          }}
        >
          <TabCards.ButtonList
            className={showCompute ? 'flex-wrap' : undefined}
            aria-label="Syncing method"
          >
            <TabCards.Button className={tabClass} value="manual">
              <div className={labelClass}>
                <RiInputCursorMove className="h-5 w-5" /> Sync manually
              </div>
            </TabCards.Button>
            {showCompute && (
              <TabCards.Button className={tabClass} value="compute">
                <div className={labelClass}>
                  <RiBox3Line className="h-4 w-4 shrink-0" /> Inngest Compute
                </div>
              </TabCards.Button>
            )}
            <TabCards.Button className={tabClass} value="vercel">
              <div className={labelClass}>
                <IconVercel className="h-4 w-4" /> Sync with Vercel
              </div>
            </TabCards.Button>
            <TabCards.Button className={tabClass} value="curl">
              <div className={labelClass}>
                <RiCodeLine className="h-5 w-5" /> Curl command
              </div>
            </TabCards.Button>
          </TabCards.ButtonList>

          <TabCards.Content value="manual">
            <ManualSync showCompute={showCompute} appsURL={appsURL} />
          </TabCards.Content>
          {showCompute && (
            <TabCards.Content value="compute" className="space-y-5">
              <ComputeSetupInstructions
                track={track}
                guideHref="https://www.inngest.com/docs/durable-execution/deploying-functions/inngest-compute/quick-start?ref=cloud-sync-new-app#1-create-an-app"
                tracking={access ?? undefined}
              />
              <p className="text-subtle">
                After your app syncs, you’ll find it in Apps.
              </p>
            </TabCards.Content>
          )}
          <TabCards.Content value="vercel">
            <p>
              {showCompute
                ? 'Connect your Vercel project to sync your functions automatically when you deploy.'
                : "Inngest enables you to host your apps on Vercel using their serverless functions platform. By using Inngest's official Vercel integration, your apps will be synced automatically."}
            </p>
            <div className="flex items-center justify-between pt-6">
              <Link
                href="https://www.inngest.com/docs/apps/cloud"
                target="_blank"
                size="small"
              >
                View Docs
              </Link>
              <div className="flex items-center gap-3">
                <Button
                  label="Cancel"
                  onClick={() => {
                    navigate({ to: appsURL });
                  }}
                  appearance="outlined"
                  kind="secondary"
                />
                <Button
                  label="Go to Vercel configuration"
                  href="/settings/integrations/vercel"
                  kind="primary"
                />
              </div>
            </div>
          </TabCards.Content>
          <TabCards.Content value="curl">
            <div className="">
              <p>
                You can sync from your machine or automate this within a CI/CD
                pipeline.
                <span className="font-semibold">
                  {' '}
                  Send a PUT request to your own application&apos;s serve
                  endpoint using the following command:
                </span>
              </p>
              <CodeLine
                code="curl -X PUT https://<your-app>.com/api/inngest"
                className="mt-6"
              />
            </div>
            <div className="flex items-center justify-between pt-6">
              <Link
                href="https://www.inngest.com/docs/apps/cloud"
                target="_blank"
                size="small"
              >
                View Docs
              </Link>
              <div className="flex items-center gap-3">
                <Button
                  label="Done"
                  onClick={() => {
                    navigate({ to: appsURL });
                  }}
                  kind="primary"
                />
              </div>
            </div>
          </TabCards.Content>
        </TabCards>
      </section>
    </div>
  );
}
