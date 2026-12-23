import type { AgentMapData, MapAgent, MapCounts, MapTool } from './agentMapTypes';
import { runChain } from './buildThread';
import { turnsOf, type Matching } from './threadShared';
import type { Thread, ThreadRun, ThreadToolCall } from './threadTypes';

// Asking another agent is how a helper gets onto the map, not a tool on it.
const asking = new Set(['start_agent', 'message_agent']);

// A tool that returns `agent.toolError()` completes, with the error as its output.
function failed(call: ThreadToolCall): boolean {
  const { output } = call;
  return (
    call.status === 'FAILED' ||
    (typeof output === 'object' && output !== null && '~error' in output)
  );
}

function tally(into: MapCounts, isFailed: boolean, running: boolean) {
  into.calls++;
  if (isFailed) into.failed++;
  if (running) into.running++;
}

function toolsOf(runs: ThreadRun[], matching: Matching): MapTool[] {
  const tools = new Map<string, MapCounts & { name: string; bad: string[]; good: string[] }>();
  const calls = runs
    .flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls))
    .filter((call) => !asking.has(call.name) && (!matching || matching.has(call.key)))
    // Order of first use, so that nothing changes place while the thread runs.
    .sort((a, b) => a.startedAt - b.startedAt || a.key.localeCompare(b.key));
  for (const call of calls) {
    let tool = tools.get(call.name);
    if (!tool) {
      tool = { name: call.name, calls: 0, failed: 0, running: 0, bad: [], good: [] };
      tools.set(call.name, tool);
    }
    tally(tool, failed(call), call.status === 'RUNNING');
    (failed(call) ? tool.bad : tool.good).push(call.key);
  }
  return [...tools.values()].map(({ bad, good, ...tool }) => ({
    ...tool,
    keys: [...bad, ...good],
  }));
}

// Who helped whom and with what, among the runs in view: `matching` is what the
// page is narrowed to and `lead` its agent filter.
export function threadAgentMap(
  thread: Thread,
  matching?: Matching,
  lead?: string,
  getAgentHref?: (functionSlug: string) => string
): AgentMapData | undefined {
  const byId = new Map(thread.runs.map((run) => [run.id, run]));
  const runs = thread.runs.filter(
    (run) =>
      (!matching || matching.has(run.key)) &&
      (!lead || runChain(thread.runs, run.id)[0]?.agent === lead)
  );
  const root = runs.find((run) => !run.parentRunId);
  if (!root) return undefined;

  // An agent is mapped once for each agent that asks it: what it did for one is
  // not what it did for another.
  const members = new Map<string, ThreadRun[]>();
  const asked = new Map<string, Set<string>>();
  for (const run of runs) {
    const parent = run.parentRunId ? byId.get(run.parentRunId) : undefined;
    if (run.parentRunId && !parent) continue;
    const id = parent ? `${parent.functionSlug}>${run.functionSlug}` : run.functionSlug;
    members.set(id, [...(members.get(id) ?? []), run]);
    if (!parent) continue;
    const helpers = asked.get(parent.functionSlug) ?? new Set();
    asked.set(parent.functionSlug, helpers.add(id));
  }

  const agents: Record<string, MapAgent> = {};
  for (const [id, own] of members) {
    const first = own[0] as ThreadRun;
    agents[id] = {
      name: first.agent,
      count: own.length,
      failed: own.filter((run) => run.status === 'FAILED').length,
      running: own.filter((run) => run.status === 'RUNNING').length,
      unit: first.parentRunId ? 'calls' : 'runs',
      helpers: [...(asked.get(first.functionSlug) ?? [])].map((helper) => {
        const calls = members.get(helper) as ThreadRun[];
        const counts = { calls: 0, failed: 0, running: 0 };
        calls.forEach((run) => tally(counts, run.status === 'FAILED', run.status === 'RUNNING'));
        return { id: helper, name: (calls[0] as ThreadRun).agent, ...counts };
      }),
      tools: toolsOf(own, matching),
      href: getAgentHref?.(first.functionSlug),
    };
  }
  // Any failure is worth seeing in one thread.
  return { root: root.functionSlug, agents, hotRate: Number.MIN_VALUE };
}

// Whether there is anything to draw around the agent.
export function hasAgentMap(data: AgentMapData | undefined): data is AgentMapData {
  const root = data?.agents[data.root];
  return Boolean(root && (root.helpers.length > 0 || root.tools.length > 0));
}
