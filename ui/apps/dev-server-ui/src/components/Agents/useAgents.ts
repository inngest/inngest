import type {
  AgentConfig,
  AgentStats,
  AgentSummary,
} from '@inngest/components/Agents/agentTypes';
import {
  agentThreadsSql,
  defaultThreadFilters,
  devServerThreadsScope,
  sinceSql,
  stepCostSql,
  threadTotalsSql,
  toThreadTotals,
  type ThreadTotals,
  type ThreadTotalsRow,
} from '@inngest/components/Agents/threadsQuery';
import {
  keepPreviousData,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query';

import { client } from '@/store/baseApi';
import { ifChanged } from './ifChanged';
import { queryInsights } from './insights';

const functionsQuery = `
  query AgentFunctions {
    functions {
      id
      slug
      name
      config
      app {
        id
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
    app: { id: string; name: string; externalID: string } | null;
  }>;
};

function since(column: string, time: string, now: number): string {
  const start = sinceSql(time, now);
  return start ? ` AND ${column} >= ${start}` : '';
}

// Aliases must not shadow a column another aggregate reads. The window bounds
// the counts; last activity is the agent's latest ever.
const statsSql = (time: string, now: number) => {
  const inWindow = `queued_at >= ${
    sinceSql(time, now) ?? 'toDateTime64(0, 3)'
  }`;
  return `
SELECT
  function_slug,
  countIf(${inWindow}) AS runs,
  countIf(status = 'Failed' AND ${inWindow}) AS failed_runs,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at
FROM runs
WHERE has(sessions.key, 'agent_session')
GROUP BY function_slug
`;
};

const stepsSql = (time: string, now: number) => `
SELECT
  r.function_slug AS fn,
  avgIf(dateDiff('millisecond', s.started_at, s.ended_at), s.id LIKE 'agent:model:%') AS model_ms,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE s.id LIKE 'agent:%'${since('s.started_at', time, now)}
GROUP BY fn
`;

const costSql = (time: string, now: number) => `
SELECT r.function_slug AS fn, ${stepCostSql} AS cost_usd
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE s.id LIKE 'agent:model:%'${since('s.started_at', time, now)}
GROUP BY fn
`;

type StepsRow = { fn: string; model_ms: number | null; tool_calls: number };

type StatsRow = {
  function_slug: string;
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

// The app page is addressed by the app's UUID.
// `address` is how other agents name it: `<app>/<agent id>`.
type DevAgentConfig = AgentConfig & { appID?: string; address?: string };

function parseAgents(fns: FunctionsResult['functions']): DevAgentConfig[] {
  const bySlug = new Map(fns.map((fn) => [fn.slug, fn]));
  const agents: DevAgentConfig[] = [];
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
      appID: fn.app?.id,
      address,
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

// Counts over the top-level threads active in the window, as the threads
// list counts them.
export function useThreadTotals(time: string) {
  return useQuery({
    queryKey: ['agents', 'thread-totals', time],
    queryFn: (context) =>
      ifChanged(context, async (): Promise<ThreadTotals> => {
        const rows = await queryInsights<ThreadTotalsRow>(
          threadTotalsSql(devServerThreadsScope, {
            ...defaultThreadFilters,
            time,
          }),
        );
        return toThreadTotals(rows[0]);
      }),
    placeholderData: keepPreviousData,
    refetchInterval: 5000,
    retry: false,
  });
}

type ListedAgent = AgentSummary & DevAgentConfig & { costUsd?: number };

// The agents as defined, without counts, so an agent's page does not wait on
// or fail with those.
export function useAgentDefinitions() {
  const queryClient = useQueryClient();
  return useQuery({
    queryKey: ['agents', 'definitions'],
    queryFn: async () => {
      const { functions } = await client.request<FunctionsResult>(
        functionsQuery,
      );
      return parseAgents(functions);
    },
    // A page opened from a list already knows its agents: no blank frame.
    placeholderData: (): DevAgentConfig[] | undefined =>
      queryClient
        .getQueriesData<ListedAgent[]>({ queryKey: ['agents', 'list'] })
        .find(([, data]) => data)?.[1],
    refetchInterval: 5000,
    retry: false,
  });
}

// `time` bounds the counts only: every agent is listed, with its latest
// activity, whatever it is.
export function useAgents(time = '') {
  const queryClient = useQueryClient();
  return useQuery({
    queryKey: ['agents', 'list', time],
    queryFn: async (context) => {
      // Syncing an app records no run.
      const { functions } = await client.request<FunctionsResult>(
        functionsQuery,
      );
      return ifChanged(
        context,
        async (): Promise<ListedAgent[]> => {
          const now = Date.now();
          const [stats, threads, steps, costs] = await Promise.all([
            queryInsights<StatsRow>(statsSql(time, now)),
            queryInsights<{ lead_agent: string; threads: number }>(
              agentThreadsSql(devServerThreadsScope, time, now),
            ),
            queryInsights<StepsRow>(stepsSql(time, now)),
            // Cost reads step output as JSON; the list stands without it.
            queryInsights<{ fn: string; cost_usd: number }>(
              costSql(time, now),
            ).catch(() => []),
          ]);
          const costBySlug = new Map(
            costs.map((row) => [row.fn, Number(row.cost_usd) || undefined]),
          );
          const threadsBySlug = new Map(
            threads.map((row) => [row.lead_agent, Number(row.threads)]),
          );
          const stepsBySlug = new Map(steps.map((row) => [row.fn, row]));
          const bySlug = new Map<string, AgentStats>(
            stats.map((row) => [
              row.function_slug,
              {
                threads: threadsBySlug.get(row.function_slug) ?? 0,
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
            costUsd: costBySlug.get(agent.slug),
          }));
        },
        JSON.stringify(functions),
      );
    },
    // A page opened from another list already knows its agents: no blank frame.
    placeholderData: (previous) =>
      previous ??
      (time === ''
        ? queryClient
            .getQueriesData<ListedAgent[]>({ queryKey: ['agents', 'list'] })
            .find(([, data]) => data)?.[1]
        : undefined),
    refetchInterval: 5000,
    retry: false,
  });
}
