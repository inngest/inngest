import { AgentsTable } from '@inngest/components/Agents/AgentsTable';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useAgents } from '@/components/Agents/useAgents';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute('/_authed/env/$envSlug/agents/')({
  component: AgentsPage,
});

function AgentsPage() {
  const { envSlug } = Route.useParams();
  const navigate = Route.useNavigate();
  const { data, error, isPending, refetch } = useAgents();

  return (
    <>
      <Header breadcrumb={[{ text: 'Agents' }]} />
      <ClientOnly>
        <div className="bg-canvasBase flex-1 overflow-y-auto">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : (
            <AgentsTable
              agents={data ?? []}
              isLoading={isPending}
              getAgentHref={({ slug }) =>
                pathCreator.agent({ envSlug, functionSlug: slug })
              }
              onOpen={({ slug }) =>
                navigate({
                  to: pathCreator.agent({ envSlug, functionSlug: slug }),
                })
              }
            />
          )}
        </div>
      </ClientOnly>
    </>
  );
}
