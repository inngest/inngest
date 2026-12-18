import { usePermissions } from '@/queries/usePermissions';
import { FunctionAI } from '@/components/Functions/FunctionAI';
import { createFileRoute } from '@tanstack/react-router';

export const Route = createFileRoute(
  '/_authed/env/$envSlug/functions/$slug/ai/',
)({
  component: RouteComponent,
});

function RouteComponent() {
  const { slug } = Route.useParams();
  const can = usePermissions();
  if (!can('insights:read:query')) {
    return (
      <div className="text-subtle p-5 text-sm">
        You need access to Insights to see this function’s AI overview.
      </div>
    );
  }
  return <FunctionAI functionSlug={slug} />;
}
