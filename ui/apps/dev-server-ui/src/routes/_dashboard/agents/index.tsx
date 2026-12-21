import { AgentsTable } from '@inngest/components/Agents/AgentsTable';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';

import { useAgents, useThreadCount } from '@/components/Agents/useAgents';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/agents/')({
  component: AgentsPage,
});

function AgentsPage() {
  const { data, error, isPending, refetch } = useAgents();
  const { data: threadCount } = useThreadCount();
  const navigate = useNavigate();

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
              threadCount={threadCount}
              getAgentHref={({ slug }) =>
                pathCreator.agent({ functionSlug: slug })
              }
              onOpen={({ slug }) =>
                navigate({
                  to: '/agents/$functionSlug',
                  params: { functionSlug: slug },
                })
              }
            />
          )}
        </div>
      </ClientOnly>
    </>
  );
}
