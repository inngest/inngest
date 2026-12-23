export type ItemStatus = 'COMPLETED' | 'FAILED' | 'CANCELLED' | 'RUNNING';

// Rows as read from the Insights `runs` and `step_attempts` tables.
export type ThreadRunRow = {
  id: string;
  function_slug: string;
  app_name: string;
  status: string;
  queued_at: string;
  started_at: string | null;
  ended_at: string | null;
  thread_key: string;
  error: unknown;
};

export type ThreadStepRow = {
  run_id: string;
  id: string;
  name: string;
  type: string;
  attempt: number;
  status: string;
  started_at: string | null;
  ended_at: string | null;
  output: unknown;
  error: unknown;
};

export type ThreadAttempt = {
  attempt: number;
  status: ItemStatus;
  startedAt: number;
  endedAt: number;
  error?: string;
};

export type ThreadToolCall = {
  kind: 'tool';
  key: string;
  runId: string;
  // Number of the turn that made the call.
  turn: number;
  name: string;
  status: ItemStatus;
  startedAt: number;
  endedAt: number;
  // Time spent in attempts, without the waits between retries.
  workMs: number;
  input: unknown;
  output: unknown;
  error?: string;
  attempts: ThreadAttempt[];
  // Set when the tool call started another agent.
  agentAddress?: string;
  // `<run>.<n>`: names the thread this call started, as that thread's key does.
  startId?: string;
  childRunIds: string[];
};

export type ThreadTurn = {
  kind: 'turn';
  key: string;
  runId: string;
  n: number;
  status: ItemStatus;
  startedAt: number;
  endedAt: number;
  text: string;
  model?: string;
  usage?: Record<string, number>;
  error?: string;
  raw: unknown;
  toolCalls: ThreadToolCall[];
};

export type ThreadMessage = {
  kind: 'message';
  key: string;
  runId: string;
  at: number;
  from: string;
  text: string;
  raw: unknown;
};

export type ThreadRun = {
  kind: 'run';
  key: string;
  id: string;
  agent: string;
  functionSlug: string;
  threadKey: string;
  // True for runs of a thread started by another agent in this thread.
  nested: boolean;
  parentRunId?: string;
  status: ItemStatus;
  // Waiting to start: it has done nothing yet, so it has no duration either.
  queued: boolean;
  queuedAt: number;
  startedAt: number;
  endedAt: number;
  error?: string;
  items: Array<ThreadMessage | ThreadTurn>;
};

export type ThreadItem = ThreadRun | ThreadTurn | ThreadToolCall | ThreadMessage;

export type Thread = {
  key: string;
  status: ItemStatus;
  runs: ThreadRun[];
  turns: number;
  toolCalls: number;
  runMs: number;
  startedAt: number;
  lastActivityAt: number;
  // Set when the thread has more runs or steps than were loaded.
  truncated?: boolean;
  // The thread that started this one. Unset when that is not known.
  parent?: string;
  // When the read that found this was made: what is still going was so then.
  readAt?: number;
};
