import { AgentConfiguration } from '@inngest/components/Agents/AgentConfiguration';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import {
  useAgentConfigs,
  useAgentTriggers,
} from '@/components/Agents/useAgents';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute(
  '/_authed/env/$envSlug/agents/$functionSlug',
)({ component: AgentPage });

function AgentPage() {
  const { envSlug, functionSlug } = Route.useParams();
  const { data, error, isPending, refetch } = useAgentConfigs();
  const agent = data?.find((a) => a.slug === functionSlug);
  const { data: triggers } = useAgentTriggers(agent);

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Agents', href: pathCreator.agents({ envSlug }) },
          { text: agent?.name ?? functionSlug },
        ]}
      />
      <ClientOnly>
        <div className="bg-canvasBase flex-1 overflow-y-auto">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : isPending ? null : agent ? (
            <AgentConfiguration
              agent={{ ...agent, triggers: triggers ?? [] }}
              functionHref={pathCreator.function({ envSlug, functionSlug })}
              threadsHref={pathCreator.threads({
                envSlug,
                agent: functionSlug,
              })}
            />
          ) : (
            <div className="text-muted p-6 text-sm">Agent not found.</div>
          )}
        </div>
      </ClientOnly>
    </>
  );
}
