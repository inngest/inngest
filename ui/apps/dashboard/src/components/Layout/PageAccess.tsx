import { Button } from '@inngest/components/Button';
import { useMatches, useRouter } from '@tanstack/react-router';
import type { ReactNode } from 'react';

import type { FileRouteTypes } from '@/routeTree.gen';
import { usePageAccess } from '@/queries/usePermissions';
import { PageLoading } from './PageLoading';

const permissions: Partial<Record<FileRouteTypes['id'], string>> = {
  '/_authed/env/$envSlug/': 'metrics:read:get',
  '/_authed/env/$envSlug/apps/': 'apps:read:list',
  '/_authed/env/$envSlug/apps/$externalID': 'apps:read:get',
  '/_authed/env/$envSlug/functions/': 'functions:read:list',
  '/_authed/env/$envSlug/functions/$slug': 'functions:read:get',
  '/_authed/env/$envSlug/runs/': 'runs:read:list',
  '/_authed/env/$envSlug/runs/$runID/': 'runs:read:get',
  '/_authed/env/$envSlug/event-types/': 'events:read:list',
  '/_authed/env/$envSlug/event-types/$eventTypeName': 'events:read:get',
  '/_authed/env/$envSlug/events/': 'events:read:list',
  '/_authed/env/$envSlug/events/$eventID/': 'events:read:get',
  '/_authed/env/$envSlug/sessions/': 'sessions:read:list',
  '/_authed/env/$envSlug/sessions/$sessionKey/': 'sessions:read:list',
  '/_authed/env/$envSlug/metrics/': 'metrics:read:get',
  '/_authed/env/$envSlug/insights/': 'insights:read:query',
  '/_authed/env/$envSlug/ai-overview/': 'insights:read:query',
  '/_authed/env/$envSlug/scores/': 'insights:read:query',
  '/_authed/env/$envSlug/experiments/': 'experiments:read:list',
  '/_authed/env/$envSlug/experiments/$functionSlug/$experimentName/':
    'experiments:read:get',
  '/_authed/env/$envSlug/sandboxes/': 'sandboxes:read:list',
  '/_authed/env/$envSlug/sandboxes/$sandboxID/': 'sandboxes:read:get',
  '/_authed/env/$envSlug/manage/$ingestKeys': 'event_keys:read:list',
  '/_authed/env/$envSlug/manage/signing-key/': 'signing_keys:read:list',
  '/_authed/settings/api-keys/': 'api_keys:read:list',
  '/_authed/settings/integrations/': 'integrations:read:get',
  '/_authed/billing': 'billing:read:get',
};

export function PageAccess({ children }: { children: ReactNode }) {
  const router = useRouter();
  const required = useMatches({
    select: (matches) =>
      matches.map((match) => permissions[match.routeId]).find(Boolean),
  });
  const access = usePageAccess(required);
  if (access === 'allowed') return children;
  if (access === 'loading') return <PageLoading />;

  const canGoBack = router.history.canGoBack();
  return (
    <div className="p-6" role="alert">
      <h2 className="text-basis font-medium">
        {access === 'error'
          ? 'Couldn’t check your access'
          : 'You don’t have access to this page'}
      </h2>
      <p className="text-muted mt-1 text-sm">
        {access === 'error'
          ? 'Refresh the page to try again.'
          : 'Ask an organization admin to update your role.'}
      </p>
      <div className="mt-4 flex gap-2">
        {access === 'error' && (
          <Button
            label="Reload page"
            onClick={() => window.location.reload()}
          />
        )}
        <Button
          kind="secondary"
          appearance="outlined"
          label={canGoBack ? 'Go back' : 'View environments'}
          onClick={canGoBack ? () => router.history.back() : undefined}
          to={canGoBack ? undefined : '/env'}
        />
      </div>
    </div>
  );
}
