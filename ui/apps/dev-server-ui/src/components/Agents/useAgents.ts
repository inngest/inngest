import type {
  AgentConfig,
  AgentStats,
  AgentSummary,
} from '@inngest/components/Agents/agentTypes';
import { useQuery } from '@tanstack/react-query';

import { client } from '@/store/baseApi';
import { queryInsights } from './insights';

const functionsQuery = `
  query AgentFunctions {
    functions {
      id
      slug
      name
      config
      app {
        name
        externalID
      }
    }
  }
`;

type FunctionsResult = {
  functions: Array<{
    id: string;
    slug: string;
    name: string;
    config: string;
    app: { name: string; externalID: string } | null;
  }>;
};

// Aliases must not shadow a column another aggregate reads.
const statsSql = `
SELECT
  function_slug,
  uniqExact(sessions.id[indexOf(sessions.key, 'agent_session')]) AS threads,
  count() AS runs,
  countIf(status = 'Failed') AS failed_runs,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at
FROM runs
WHERE has(sessions.key, 'agent_session')
GROUP BY function_slug
`;

const threadCountSql = `
SELECT uniqExact(sessions.id[indexOf(sessions.key, 'agent_session')]) AS threads
FROM runs
WHERE has(sessions.key, 'agent_session')
`;

const stepsSql = `
SELECT
  r.function_slug AS fn,
  avgIf(dateDiff('millisecond', s.started_at, s.ended_at), s.id LIKE 'agent:model:%') AS model_ms,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE s.id LIKE 'agent:%'
GROUP BY fn
`;

type StepsRow = { fn: string; model_ms: number | null; tool_calls: number };

type StatsRow = {
  function_slug: string;
  threads: number;
  runs: number;
  failed_runs: number;
  last_activity_at: string | null;
};

type Metadata = {
  type?: string;
  system?: string;
  model?: string;
  limits?: Record<string, number | string>;
  sandboxes?: string[];
  card?: {
    address?: string;
    description?: string;
    skills?: Array<{ name: string; description?: string }>;
    tags?: string[];
    tools?: Array<{ name: string; description?: string }>;
    owner?: string;
    share?: string;
    effects?: string;
    speed?: string;
  };
};

type FnConfig = {
  metadata?: Metadata;
  triggers?: Array<{ event?: string; cron?: string }>;
};

function parseConfig(config: string): FnConfig | undefined {
  try {
    return JSON.parse(config) as FnConfig;
  } catch {
    return undefined;
  }
}

function triggerNames(config: FnConfig | undefined): string[] {
  return (config?.triggers ?? []).flatMap((t) =>
    t.event ? [t.event] : t.cron ? [`cron: ${t.cron}`] : [],
  );
}

function parseAgents(fns: FunctionsResult['functions']): AgentConfig[] {
  const bySlug = new Map(fns.map((fn) => [fn.slug, fn]));
  const agents: AgentConfig[] = [];
  for (const fn of fns) {
    const config = parseConfig(fn.config);
    if (!config) continue;
    // The agent function itself is only poked by its thread. What starts the
    // agent is on its route function, when it has one.
    const route = bySlug.get(`${fn.slug}-route`);
    const meta = config.metadata;
    if (meta?.type !== 'agent') continue;
    const card = meta.card ?? {};
    const address = card.address;
    agents.push({
      slug: fn.slug,
      name: address?.includes('/')
        ? address.slice(address.indexOf('/') + 1)
        : fn.slug,
      app: fn.app?.name ?? '',
      model: meta.model,
      system: meta.system,
      description: card.description,
      limits: meta.limits,
      sandboxes: meta.sandboxes ?? [],
      triggers: route ? triggerNames(parseConfig(route.config)) : [],
      tools: card.tools ?? [],
      skills: card.skills ?? [],
      tags: card.tags ?? [],
      effects: card.effects,
      share: card.share,
      owner: card.owner,
      speed: card.speed,
    });
  }
  return agents;
}

const emptyStats: AgentStats = {
  threads: 0,
  runs: 0,
  failedRuns: 0,
  toolCalls: 0,
  avgModelMs: null,
  lastActivityAt: null,
};

export function useThreadCount() {
  return useQuery({
    queryKey: ['agents', 'thread-count'],
    queryFn: async (): Promise<number> => {
      const rows = await queryInsights<{ threads: number }>(threadCountSql);
      return Number(rows[0]?.threads ?? 0);
    },
    refetchInterval: 5000,
    retry: false,
  });
}

export function useAgents() {
  return useQuery({
    queryKey: ['agents', 'list'],
    queryFn: async (): Promise<AgentSummary[]> => {
      const [{ functions }, stats, steps] = await Promise.all([
        client.request<FunctionsResult>(functionsQuery),
        queryInsights<StatsRow>(statsSql),
        queryInsights<StepsRow>(stepsSql),
      ]);
      const stepsBySlug = new Map(steps.map((row) => [row.fn, row]));
      const bySlug = new Map<string, AgentStats>(
        stats.map((row) => [
          row.function_slug,
          {
            threads: Number(row.threads),
            runs: Number(row.runs),
            failedRuns: Number(row.failed_runs),
            toolCalls: Number(
              stepsBySlug.get(row.function_slug)?.tool_calls ?? 0,
            ),
            avgModelMs:
              stepsBySlug.get(row.function_slug)?.model_ms == null
                ? null
                : Number(stepsBySlug.get(row.function_slug)?.model_ms),
            lastActivityAt: row.last_activity_at ?? null,
          },
        ]),
      );
      return parseAgents(functions).map((agent) => ({
        ...agent,
        ...(bySlug.get(agent.slug) ?? emptyStats),
      }));
    },
    refetchInterval: 5000,
    retry: false,
  });
}
