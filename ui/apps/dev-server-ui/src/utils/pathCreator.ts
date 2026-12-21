export const pathCreator = {
  app({ externalAppID }: { externalAppID: string }): string {
    // TODO: Make this goes to a specific app page when we add that feature
    return '/apps';
  },
  eventPopout({ eventID }: { eventID: string }): string {
    return `/event?eventID=${encodeURIComponent(eventID)}`;
  },
  function({ functionSlug }: { functionSlug: string }): string {
    const params = new URLSearchParams({ slug: functionSlug });
    return `/functions/config?${params.toString()}`;
  },
  runPopout({ runID }: { runID: string }): string {
    return `/run?runID=${runID}`;
  },
  agents(): string {
    return '/agents';
  },
  agent({ functionSlug }: { functionSlug: string }): string {
    return `/agents/${encodeURIComponent(functionSlug)}`;
  },
  threads({ agent }: { agent?: string } = {}): string {
    // An agent's threads, whenever they ran.
    return agent
      ? `/threads?agent=${encodeURIComponent(agent)}&time=all`
      : '/threads';
  },
  thread({ thread }: { thread: string }): string {
    return `/threads/${encodeURIComponent(thread)}`;
  },
  sessions({ sessionKey }: { sessionKey?: string }): string {
    if (!sessionKey) {
      return '/sessions';
    }
    return `/sessions/${encodeURIComponent(sessionKey)}`;
  },
  session({
    sessionKey,
    sessionId,
  }: {
    sessionKey: string;
    sessionId: string;
  }): string {
    return `${this.sessions({ sessionKey })}/${encodeURIComponent(sessionId)}`;
  },
};
