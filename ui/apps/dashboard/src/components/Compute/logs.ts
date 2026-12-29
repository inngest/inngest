export type LogLine = {
  timestamp: string;
  kind: 'app' | 'build' | 'deploy' | 'sandbox';
  stream: 'stdout' | 'stderr';
  body: string;
  instanceID: string;
  partial?: boolean;
};

export const windows = {
  'Last 5 minutes': 5,
  'Last hour': 60,
  'Last 24 hours': 1440,
  'Last 7 days': 10080,
  'Last 30 days': 43200,
};
export type WindowName = keyof typeof windows;
export type LogRequest = {
  start: number;
  end: number;
  kind?: LogLine['kind'];
  stream?: LogLine['stream'];
  instanceID?: string;
  instanceIDs?: readonly string[];
  buildID?: string;
  search?: string;
};
export type LogPage = { lines: LogLine[]; nextCursor?: string };

export function describeLine(line: LogLine) {
  if (!line.partial && line.body.trimStart().startsWith('{')) {
    try {
      const data = JSON.parse(line.body);
      return {
        message: typeof data.msg === 'string' ? data.msg : line.body,
        json: true,
        error:
          typeof data.level === 'string' &&
          /^(error|fatal|panic)$/i.test(data.level),
      };
    } catch {
      // Non-JSON and incomplete messages are still valid output.
    }
  }
  // stderr also carries routine output. Only match explicit failure markers.
  const error =
    !line.partial &&
    /(?:^\s*(?:\[error\]|(?:[\w.]*error|fatal|panic):|function registration failed\b)|\berror TS\d+:)/i.test(
      line.body,
    );
  return { message: line.body, json: false, error };
}

export function histogram(lines: LogLine[], start: number, end: number) {
  const buckets = Array.from({ length: 60 }, () => ({ stdout: 0, stderr: 0 }));
  for (const line of lines) {
    const index = Math.floor(
      ((Date.parse(line.timestamp) - start) / (end - start)) * buckets.length,
    );
    if (buckets[index]) buckets[index][line.stream]++;
  }
  return buckets;
}
