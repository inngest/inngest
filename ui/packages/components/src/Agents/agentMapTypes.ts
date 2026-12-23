export type MapCounts = {
  calls: number;
  failed: number;
  running: number;
};

export type MapHelper = MapCounts & {
  // The helper's own entry in `agents`.
  id: string;
  name: string;
};

export type MapTool = MapCounts & {
  name: string;
  // The threads that called it.
  href?: string;
  // Keys of the calls on the page showing the map, the failed ones first.
  keys?: string[];
};

export type MapAgent = {
  name: string;
  count: number;
  failed: number;
  running: number;
  unit: 'threads' | 'runs' | 'calls';
  // The agents it really asked, not those it could ask. Drawn in this order.
  helpers: MapHelper[];
  tools: MapTool[];
  // The agent's page, and its threads.
  href?: string;
  threadsHref?: string;
};

export type AgentMapData = {
  // The id of the agent the map opens on.
  root: string;
  agents: Record<string, MapAgent>;
  // The share of failures from which a line is drawn as failing.
  hotRate: number;
};
