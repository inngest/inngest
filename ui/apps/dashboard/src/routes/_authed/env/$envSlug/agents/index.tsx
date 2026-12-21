import { AgentsTable } from '@inngest/components/Agents/AgentsTable';
import {
  timeFromSearch,
  timeToSearch,
} from '@inngest/components/Agents/threadsQuery';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useAgents, useThreadTotals } from '@/components/Agents/useAgents';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute('/_authed/env/$envSlug/agents/')({
  component: AgentsPage,
  validateSearch: (search: Record<string, unknown>): { time?: string } => ({
    time: typeof search.time === 'string' ? search.time : undefined,
  }),
});

function AgentsPage() {
  const { envSlug } = Route.useParams();
  const navigate = Route.useNavigate();
  const time = timeFromSearch(Route.useSearch().time);
  const { data, error, isPending, refetch } = useAgents(time);
  const { data: threadTotals } = useThreadTotals(time);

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
              threadTotals={threadTotals}
              onViewFailed={() =>
                navigate({
                  to: '/env/$envSlug/threads',
                  params: { envSlug },
                  search: { time: timeToSearch(time), status: 'Failed' },
                })
              }
              time={time}
              onTimeChange={(next) =>
                navigate({
                  search: { time: timeToSearch(next) },
                  replace: true,
                })
              }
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
