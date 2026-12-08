import { useEffect, useRef } from 'react';
import { Button } from '@inngest/components/Button';
import { Card } from '@inngest/components/Card';
import { CodeLine } from '@inngest/components/CodeLine';
import { Link } from '@inngest/components/Link';
import { AppsIcon } from '@inngest/components/icons/sections/Apps';
import { RiCloudLine } from '@remixicon/react';
import { useNavigate } from '@tanstack/react-router';
import {
  trackEvent,
  trackingReadyEvent,
  useTrackingUser,
} from '@/utils/tracking';
import { pathCreator } from '@/utils/urls';

type Props = {
  envSlug: string;
  tracking?: { accountID: string; status: 'REQUIRED' | 'VERIFIED' };
};

export function ComputeAppsEmptyState({ envSlug, tracking }: Props) {
  const { accountID, status } = tracking ?? {};
  const navigate = useNavigate();
  const user = useTrackingUser();
  const section = useRef<HTMLElement>(null);
  const seen = useRef(false);
  const syncPath = pathCreator.createApp({ envSlug });

  useEffect(() => {
    const element = section.current;
    if (
      !accountID ||
      !element ||
      !user ||
      user.account_id !== accountID ||
      seen.current
    )
      return;
    let visible = false;
    function recordImpression() {
      if (!visible || seen.current || !window.inngest) return;
      seen.current = true;
      trackEvent({
        name: 'app/compute.discovery.viewed',
        user,
        data: {
          account_id: accountID,
          surface: 'apps_empty',
          environment: envSlug,
          verification_status: status,
        },
        v: '2026-12-08.1',
      });
      observer.disconnect();
    }
    const observer = new IntersectionObserver((entries) => {
      visible = entries.some((entry) => entry.isIntersecting);
      recordImpression();
    });
    observer.observe(element);
    window.addEventListener(trackingReadyEvent, recordImpression);
    return () => {
      observer.disconnect();
      window.removeEventListener(trackingReadyEvent, recordImpression);
    };
  }, [accountID, envSlug, status, user]);

  function track(action: string) {
    if (!accountID || !user || user.account_id !== accountID) return;
    trackEvent({
      name: 'app/compute.discovery.action',
      user,
      data: {
        account_id: accountID,
        surface: 'apps_empty',
        environment: envSlug,
        verification_status: status,
        action,
      },
      v: '2026-12-08.1',
    });
  }

  return (
    <section
      ref={section}
      aria-labelledby="first-app-heading"
      className="text-basis mx-auto w-full max-w-[836px] space-y-8"
    >
      <div>
        <h1 id="first-app-heading" className="text-2xl font-medium">
          Sync your first app
        </h1>
        <p className="text-subtle mt-2 text-base">
          Sync an app you host elsewhere or deploy on Inngest Compute.
        </p>
      </div>
      <Card>
        <Card.Header className="bg-canvasSubtle min-h-[50px] justify-center pl-4">
          <h2 className="text-subtle flex items-center gap-2 text-sm font-normal">
            <span aria-hidden="true">
              <AppsIcon className="text-muted h-4 w-4" />
            </span>
            Deploy on Inngest Compute
          </h2>
        </Card.Header>
        <Card.Content className="space-y-5 pb-5 pt-6">
          <div>
            <h3 className="font-medium">1. Log in</h3>
            <p className="text-subtle mb-3 mt-1 text-sm">
              Choose Production in the browser.
            </p>
            <CodeLine
              className="min-h-14"
              code="npx inngest-cli@latest login"
              onCopyClick={() => track('login_copy_clicked')}
            />
          </div>
          <div>
            <h3 className="font-medium">2. Deploy your app</h3>
            <p className="text-subtle mb-3 mt-1 text-sm">
              Start Docker and open your app folder.{' '}
              <Link
                className="inline-block"
                href="https://github.com/inngest/inngest/blob/main/ui/apps/dashboard/docs/compute-app-setup.md"
                onClick={() => track('setup_guide_clicked')}
              >
                Set up your Dockerfile and inngest.toml
              </Link>
            </p>
            <CodeLine
              className="min-h-14"
              code="npx inngest-cli@latest deploy"
              onCopyClick={() => track('deploy_copy_clicked')}
            />
          </div>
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
              kind="secondary"
              appearance="outlined"
              label="Sync app"
              onClick={() => {
                track('sync_button_clicked');
                void navigate({ to: syncPath });
              }}
            />
          </div>
        </Card.Content>
      </Card>
    </section>
  );
}
