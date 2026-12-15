import { Runs } from '@/components/Runs/Runs';
import { usePermissions } from '@/queries/usePermissions';
import { createFileRoute } from '@tanstack/react-router';

export const Route = createFileRoute(
  '/_authed/env/$envSlug/functions/$slug/runs/',
)({
  component: FunctionRunsComponent,
});

function FunctionRunsComponent() {
  const { slug } = Route.useParams();
  const can = usePermissions();
  if (
    !can('runs:read:list') ||
    !can('apps:read:get') ||
    !can('apps:read:get_sync')
  ) {
    return (
      <div className="text-subtle p-5 text-sm">
        You need access to runs and apps to see this function’s runs.
      </div>
    );
  }
  return <Runs functionSlug={slug} scope="fn" />;
}
