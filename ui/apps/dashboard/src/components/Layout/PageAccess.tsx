import { Button } from '@inngest/components/Button';
import { useMatches, useParams, useRouter } from '@tanstack/react-router';
import type { ReactNode } from 'react';

import type { FileRouteTypes } from '@/routeTree.gen';
import { usePageAccess, usePermissions } from '@/queries/usePermissions';
import { PageLoading } from './PageLoading';

const permissions: Partial<Record<FileRouteTypes['id'], string>> = {
  '/_authed/env/$envSlug/': 'metrics:read:get',
  '/_authed/env/$envSlug/apps/': 'apps:read:list',
  '/_authed/env/$envSlug/unattached-syncs/': 'apps:read:list_syncs',
  '/_authed/env/$envSlug/apps/sync-new': 'apps:write:sync',
  '/_authed/env/$envSlug/apps/$externalID': 'apps:read:get',
  '/_authed/env/$envSlug/apps/$externalID/syncs/': 'apps:read:list_syncs',
  '/_authed/env/$envSlug/functions/': 'functions:read:list',
  '/_authed/env/$envSlug/functions/$slug': 'functions:read:get',
  '/_authed/env/$envSlug/functions/$slug/runs/': 'runs:read:list',
  '/_authed/env/$envSlug/functions/$slug/replays/': 'replays:read:get',
  '/_authed/env/$envSlug/functions/$slug/replays/$replayID/':
    'replays:read:get',
  '/_authed/env/$envSlug/functions/$slug/cancellations/':
    'cancellations:read:list',
  '/_authed/env/$envSlug/functions/$slug/ai/': 'insights:read:query',
  '/_authed/env/$envSlug/runs/': 'runs:read:list',
  '/_authed/env/$envSlug/runs/$runID/': 'runs:read:get',
  '/_authed/env/$envSlug/event-types/': 'events:read:list',
  '/_authed/env/$envSlug/event-types/$eventTypeName': 'events:read:get',
  '/_authed/env/$envSlug/event-types/$eventTypeName/events/':
    'events:read:list',
  '/_authed/env/$envSlug/events/': 'events:read:list',
  '/_authed/env/$envSlug/events/$eventID/': 'events:read:get',
  '/_authed/env/$envSlug/sessions/': 'sessions:read:list',
  '/_authed/env/$envSlug/sessions/$sessionKey/': 'sessions:read:list',
  '/_authed/env/$envSlug/sessions/$sessionKey/$sessionId/':
    'sessions:read:list',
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

const destinations = [
  ['Apps', 'apps', 'apps:read:list'],
  ['Functions', 'functions', 'functions:read:list'],
  ['Runs', 'runs', 'runs:read:list'],
  ['Events', 'events', 'events:read:list'],
  ['Experiments', 'experiments', 'experiments:read:list'],
  ['Insights', 'insights', 'insights:read:query'],
] as const;

function EnvironmentHome() {
  const can = usePermissions();
  const { envSlug: slug } = useParams({ strict: false });
  const links = destinations.filter(([, , permission]) => can(permission));
  return (
    <div className="p-6">
      <h2 className="text-basis font-medium">
        {links.length ? 'Available in this environment' : 'No pages available'}
      </h2>
      <p className="text-muted mt-1 text-sm">
        {links.length
          ? 'Your role doesn’t include overview metrics. Choose a page below.'
          : 'Ask an organization admin to check your role and permissions.'}
      </p>
      <div className="mt-4 flex flex-wrap gap-2">
        {links.map(([label, path]) => (
          <Button
            key={path}
            label={label}
            kind="secondary"
            appearance="outlined"
            to={`/env/${slug}/${path}`}
          />
        ))}
      </div>
    </div>
  );
}

export function PageAccess({ children }: { children: ReactNode }) {
  const router = useRouter();
  const required = useMatches({
    select: (matches) =>
      matches.flatMap(({ routeId }) => {
        const permission =
          routeId.startsWith('/_authed/settings/integrations/') ||
          routeId.startsWith('/_authed/integrations/vercel/')
            ? 'integrations:read:get'
            : permissions[routeId];
        return permission ? [permission] : [];
      }),
  });
  const home = useMatches({
    select: (matches) => matches.at(-1)?.routeId === '/_authed/env/$envSlug/',
  });
  const access = usePageAccess(...required);
  if (access === 'denied' && home) return <EnvironmentHome />;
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
