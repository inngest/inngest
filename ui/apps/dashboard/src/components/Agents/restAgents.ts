import type { AgentConfig } from '@inngest/components/Agents/agentTypes';

import type { InngestAPIFetch } from '@/queries/useInngestAPIFetch';

const PAGE_LIMIT = 100;

type RestAgentFunction = {
  id: string;
  name?: string;
  slug: string;
  app?: { id?: string };
  triggers?: Array<{ type?: string; value?: string }>;
  isPaused?: boolean;
  metadata?: {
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
};

type RestAgentsPage = {
  data?: RestAgentFunction[];
  page?: { cursor?: string; hasMore?: boolean };
};

function parseTriggers(fn: RestAgentFunction): string[] {
  return (fn.triggers ?? []).flatMap((t) => {
    if (!t.value) return [];
    return t.type?.toUpperCase() === 'CRON' ? [`cron: ${t.value}`] : [t.value];
  });
}

export function restFunctionToAgent(fn: RestAgentFunction): AgentConfig | null {
  const meta = fn.metadata;
  if (meta?.type !== 'agent') return null;
  const card = meta.card ?? {};
  const app = fn.app?.id ?? '';
  const address = card.address;
  return {
    // Insights and the routes address a function as `<app id>-<function slug>`.
    slug: app ? `${app}-${fn.slug}` : fn.slug,
    name: address?.includes('/')
      ? address.slice(address.indexOf('/') + 1)
      : fn.slug,
    app,
    model: meta.model,
    system: meta.system,
    description: card.description,
    limits: meta.limits,
    sandboxes: meta.sandboxes ?? [],
    // The agent function is only poked by its thread; see fetchRouteTriggers.
    triggers: [],
    tools: card.tools ?? [],
    skills: card.skills ?? [],
    tags: card.tags ?? [],
    effects: card.effects,
    share: card.share,
    owner: card.owner,
    speed: card.speed,
    paused: fn.isPaused === true,
  };
}

export async function fetchRestAgents(
  apiFetch: InngestAPIFetch,
  signal?: AbortSignal,
): Promise<AgentConfig[]> {
  const agents: AgentConfig[] = [];
  let cursor: string | undefined;
  for (;;) {
    const params = new URLSearchParams({
      metadataType: 'agent',
      limit: String(PAGE_LIMIT),
    });
    if (cursor) params.set('cursor', cursor);
    const response = await apiFetch(`/v2/functions?${params.toString()}`, {
      signal,
    });
    const body:
      | (RestAgentsPage & { errors?: Array<{ message?: string }> })
      | null = await response.json().catch(() => null);
    if (!response.ok) {
      throw new Error(
        body?.errors?.[0]?.message ||
          response.statusText ||
          'Unable to fetch agents',
      );
    }
    if (!body || (body.data !== undefined && !Array.isArray(body.data))) {
      throw new Error('Agents response has an invalid shape');
    }
    for (const fn of body.data ?? []) {
      const agent = restFunctionToAgent(fn);
      if (agent) agents.push(agent);
    }
    if (!body.page?.hasMore || !body.page.cursor) return agents;
    cursor = body.page.cursor;
  }
}

// The triggers of `<agent>-route`, the function that starts the agent, or none
// when the agent has no route.
export async function fetchRouteTriggers(
  apiFetch: InngestAPIFetch,
  agent: Pick<AgentConfig, 'app' | 'slug'>,
  signal?: AbortSignal,
): Promise<string[]> {
  if (!agent.app) return [];
  const routeSlug = `${agent.slug.slice(agent.app.length + 1)}-route`;
  let cursor: string | undefined;
  for (;;) {
    const params = new URLSearchParams({ limit: String(PAGE_LIMIT) });
    if (cursor) params.set('cursor', cursor);
    const response = await apiFetch(
      `/v2/apps/${encodeURIComponent(
        agent.app,
      )}/functions?${params.toString()}`,
      { signal },
    );
    const body: RestAgentsPage | null = await response.json().catch(() => null);
    if (!response.ok || !body) return [];
    const route = (body.data ?? []).find((fn) => fn.slug === routeSlug);
    if (route) return parseTriggers(route);
    if (!body.page?.hasMore || !body.page.cursor) return [];
    cursor = body.page.cursor;
  }
}
