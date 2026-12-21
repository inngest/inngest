import { AgentConfiguration } from '@inngest/components/Agents/AgentConfiguration';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useAgents } from '@/components/Agents/useAgents';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/agents/$functionSlug')({
  component: AgentPage,
});

function AgentPage() {
  const { functionSlug } = Route.useParams();
  const { data, error, isPending, refetch } = useAgents();
  const agent = data?.find((a) => a.slug === functionSlug);

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Agents', href: pathCreator.agents() },
          { text: agent?.name ?? functionSlug },
        ]}
      />
      <ClientOnly>
        <div className="bg-canvasBase flex-1 overflow-y-auto">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : isPending ? null : agent ? (
            <AgentConfiguration
              agent={agent}
              functionHref={pathCreator.function({ functionSlug })}
              threadsHref={pathCreator.threads({ agent: functionSlug })}
            />
          ) : (
            <div className="text-muted p-6 text-sm">Agent not found.</div>
          )}
        </div>
      </ClientOnly>
    </>
  );
}
