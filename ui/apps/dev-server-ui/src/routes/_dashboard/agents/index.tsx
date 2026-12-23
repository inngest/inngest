import { AgentsTable } from '@inngest/components/Agents/AgentsTable';
import {
  timeFromSearch,
  timeToSearch,
} from '@inngest/components/Agents/threadsQuery';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';

import { useAgents, useThreadTotals } from '@/components/Agents/useAgents';
import { shortError, useScrollMemory } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/agents/')({
  component: AgentsPage,
  validateSearch: (search: Record<string, unknown>): { time?: string } => ({
    time: typeof search.time === 'string' ? search.time : undefined,
  }),
});

function AgentsPage() {
  const scroller = useScrollMemory();
  const time = timeFromSearch(Route.useSearch().time);
  const { data, error, isPending, refetch } = useAgents(time);
  const { data: threadTotals } = useThreadTotals(time);
  const navigate = useNavigate();

  return (
    <>
      <Header breadcrumb={[{ text: 'Agents' }]} />
      <ClientOnly>
        <div ref={scroller} className="bg-canvasBase flex-1 overflow-y-auto">
          {error && !data ? (
            <ErrorCard error={shortError(error)} reset={() => refetch()} />
          ) : (
            <AgentsTable
              agents={data ?? []}
              isLoading={isPending}
              threadTotals={threadTotals}
              onViewFailed={() =>
                navigate({
                  to: '/threads',
                  search: { time: timeToSearch(time), status: 'Failed' },
                })
              }
              time={time}
              onTimeChange={(next) =>
                navigate({
                  to: '/agents',
                  search: { time: timeToSearch(next) },
                  replace: true,
                })
              }
              // The agent's page opens on the window its counts were read in.
              getAgentHref={({ slug }) => {
                const href = pathCreator.agent({ functionSlug: slug });
                const window = timeToSearch(time);
                return window ? `${href}?time=${window}` : href;
              }}
              onOpen={({ slug }) =>
                navigate({
                  to: '/agents/$functionSlug',
                  params: { functionSlug: slug },
                  search: { time: timeToSearch(time) },
                })
              }
            />
          )}
        </div>
      </ClientOnly>
    </>
  );
}
