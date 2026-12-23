export type ThreadStatus = 'Running' | 'Failed' | 'Cancelled' | 'Completed';

export type ThreadSummary = {
  // The thread's key, as returned by the agent's `thread` function.
  thread: string;
  status: ThreadStatus;
  app: string;
  // Function slug of the agent that took the thread's first run.
  leadAgent: string;
  // Set on a thread another agent started: that agent's address, and the
  // conversation it is part of.
  askedBy?: string;
  parentThread?: string;
  runs: number;
  failedRuns: number;
  toolCalls: number;
  runMs: number;
  startedAt: string;
  lastActivityAt: string;
};
