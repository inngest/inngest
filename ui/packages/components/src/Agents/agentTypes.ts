export type AgentTool = { name: string; description?: string };
export type AgentSkill = { name: string; description?: string };

export type AgentConfig = {
  slug: string;
  name: string;
  app: string;
  model?: string;
  system?: string;
  description?: string;
  limits?: Record<string, number | string>;
  sandboxes: string[];
  triggers: string[];
  tools: AgentTool[];
  skills: AgentSkill[];
  tags: string[];
  effects?: string;
  share?: string;
  owner?: string;
  speed?: string;
  paused?: boolean;
};

export type AgentStats = {
  threads: number;
  runs: number;
  failedRuns: number;
  toolCalls: number;
  // Average duration of the agent's model steps; null when it has none.
  avgModelMs: number | null;
  lastActivityAt: string | null;
};

export type AgentSummary = AgentConfig & AgentStats;
