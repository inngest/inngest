import { methodTypes } from '@inngest/components/types/app';
import {
  describeLine,
  type LogLine,
  type LogRequest,
  type LogPage,
} from './logs';

// Frozen review clock keeps the original JSON timestamps and the relative filters aligned.
export const now = Date.parse('2026-12-16T18:02:00Z');
export const apps = [
  {
    name: 'inngest-agent-network',
    instanceIDs: ['vm-7f21', 'vm-ce74'],
    cpu: 25,
    memory: 50,
    method: methodTypes.Connect,
    workers: 12,
  },
  {
    name: 'payment-service',
    instanceIDs: ['vm-102a'],
    cpu: 42,
    memory: 38,
    method: methodTypes.InngestServe,
    workers: null,
  },
  {
    name: 'email-worker',
    instanceIDs: ['vm-cc21'],
    cpu: 10,
    memory: 20,
    method: methodTypes.Connect,
    workers: 6,
  },
  {
    name: 'data-pipeline',
    instanceIDs: ['vm-41af'],
    cpu: 75,
    memory: 70,
    method: methodTypes.InngestServe,
    workers: null,
  },
];

export type Deployment = {
  id: string;
  buildID: string;
  app: string;
  version: string;
  started: number;
  status: 'Deploying' | 'Deployed' | 'Failed';
  buildStatus: 'Succeeded' | 'Failed' | 'Building';
  error?: string;
  duration: number;
};

function deployment(
  app: string,
  version: string,
  id: string,
  buildID: string,
  age: number,
  duration: number,
  status: Deployment['status'] = 'Deployed',
): Deployment {
  return {
    app,
    version,
    id: 'dep_' + id,
    buildID: 'bld_' + buildID,
    started: now - age * 1000,
    duration,
    status,
    buildStatus:
      status === 'Failed'
        ? 'Failed'
        : status === 'Deploying'
        ? 'Building'
        : 'Succeeded',
    error:
      status === 'Failed'
        ? 'TypeScript compilation failed in src/agent.ts at line 42.'
        : undefined,
  };
}
export const deployments = [
  deployment(
    'payment-service',
    'v1.2.5',
    'dc517a',
    '8d37a1',
    18,
    18,
    'Deploying',
  ),
  deployment('inngest-agent-network', 'v1.4.2', 'ca98ab', '18f2', 296, 118),
  deployment('payment-service', 'v1.2.4', 'c143bd', '47e2b9', 720, 42),
  deployment('email-worker', 'v2.0.1', '7f21ad', 'c7096e', 3600, 18, 'Failed'),
  deployment('email-worker', 'v2.0.0', 'ce74f1', 'e1227d', 7200, 36),
  deployment('data-pipeline', 'v3.1.0', '7a3d8e', '61eef9', 86400, 64),
  deployment('payment-service', 'v1.2.3', 'eab612', 'bb7f54', 98000, 44),
  {
    ...deployment(
      'inngest-agent-network',
      'v1.4.1',
      '24ef32',
      '85b279',
      173000,
      27,
      'Failed',
    ),
    buildStatus: 'Succeeded' as const,
    error: 'Function registration failed. Two functions use the same ID.',
  },
  ...Array.from({ length: 20 }, (_, i) =>
    deployment(
      apps[i % 4].name,
      'v1.0.' + (19 - i),
      'a021' + i,
      'de43' + i,
      190000 + i * 20000,
      38 + i,
    ),
  ),
];

const sample: [string, LogLine['stream'], string][] = [
  [
    '18:00:15.967',
    'stderr',
    '{"time":"2026-12-16T18:00:15.967Z","level":"INFO","msg":"starting","version":"2026-12-09"}',
  ],
  [
    '18:00:15.968',
    'stderr',
    '{"time":"2026-12-16T18:00:15.968Z","level":"INFO","msg":"serving app","app_url":"http://127.0.0.1:8080/api/inngest"}',
  ],
  [
    '18:00:16.012',
    'stderr',
    "(node:10) Warning: SECURITY WARNING: The SSL modes 'prefer', 'require', and 'verify-ca' are treated as aliases for 'verify-full'.",
  ],
  ['18:00:16.012', 'stderr', 'To prepare for this change:'],
  [
    '18:00:16.012',
    'stderr',
    "- If you want the current behavior, explicitly use 'sslmode=verify-full'",
  ],
  ['18:00:16.012', 'stderr', ''],
  [
    '18:00:16.012',
    'stderr',
    '(Use `node --trace-warnings ...` to show where the warning was created)',
  ],
  [
    '18:00:18.922',
    'stderr',
    '{"time":"2026-12-16T18:00:18.922Z","level":"INFO","msg":"read app config","app_id":"inngest-agent-network","functions":61}',
  ],
  [
    '18:00:18.925',
    'stdout',
    'inngest-agent-network serving /api/inngest on :8080',
  ],
  [
    '18:00:36.256',
    'stderr',
    '{"time":"2026-12-16T18:00:36.256Z","level":"ERROR","msg":"could not establish connection","mode":"connect","err":"reconnect error: ..."}',
  ],
  [
    '18:01:12.317',
    'stderr',
    '{"time":"2026-12-16T18:01:12.317Z","level":"INFO","msg":"exiting after idle timeout","idle_timeout":"30s"}',
  ],
];

type RecordLine = { line: LogLine; buildID?: string };
const records: RecordLine[] = [];
function emit(
  at: number,
  kind: LogLine['kind'],
  instanceID: string,
  body: string,
  stream: LogLine['stream'] = 'stdout',
  buildID?: string,
  partial?: boolean,
) {
  records.push({
    buildID,
    line: {
      timestamp: new Date(at).toISOString(),
      kind,
      stream,
      instanceID,
      body,
      ...(partial ? { partial } : {}),
    },
  });
}
function emitDeployment(d: Deployment) {
  const vm = d.buildID.replace('bld_', 'build-');
  const end = d.started + d.duration * 1000;
  emit(
    d.started,
    'build',
    vm,
    'Loading build definition from Dockerfile',
    'stdout',
    d.buildID,
  );
  emit(d.started + 5000, 'build', vm, 'RUN npm run build', 'stdout', d.buildID);
  if (d.buildStatus === 'Failed') {
    emit(
      end,
      'build',
      vm,
      "src/agent.ts(42,9): error TS2322: Type 'string' is not assignable to type 'number'.",
      'stderr',
      d.buildID,
    );
  } else if (d.buildStatus === 'Succeeded') {
    emit(
      end - 4000,
      'build',
      vm,
      'Pushed image for ' + d.app,
      'stdout',
      d.buildID,
    );
    emit(
      end,
      'deploy',
      d.id.replace('dep_', 'sync-'),
      d.error ??
        (d.app === 'inngest-agent-network'
          ? 'Synced 61 functions'
          : 'Synced ' + d.app),
      d.error ? 'stderr' : 'stdout',
      d.buildID,
    );
  }
}
// Generate fixtures in API order. The running build starts after the sample app exits.
const [running, ...finished] = deployments;
for (const deployment of finished.reverse()) emitDeployment(deployment);
for (const [time, stream, body] of sample)
  emit(Date.parse('2026-12-16T' + time + 'Z'), 'app', 'vm-7f21', body, stream);
emitDeployment(running);
for (const app of apps)
  emit(
    now - 9000,
    'app',
    app.instanceIDs.at(-1)!,
    app.name + ' listening on :8080',
  );
emit(now - 5000, 'sandbox', 'sb-107a', 'Preparing workspace');
emit(
  now - 3000,
  'sandbox',
  'sb-107a',
  'x'.repeat(16384),
  'stdout',
  undefined,
  true,
);
emit(
  now - 3000,
  'sandbox',
  'sb-107a',
  'end of output',
  'stdout',
  undefined,
  true,
);

export const instances = Array.from(
  new Set(records.map((r) => r.line.instanceID)),
);

// This preview can classify the full fixture set before pagination.
// errorsOnly is a UI option, separate from the backend request.
export function readPage(
  q: LogRequest,
  cursor?: string,
  errorsOnly = false,
): LogPage {
  if (!(q.start < q.end && q.start >= now - 30 * 86400000 && q.end <= now))
    throw new Error('Select a window within the last 30 days.');
  const matches = records.filter(({ line, buildID }) => {
    const t = Date.parse(line.timestamp);
    return (
      t >= q.start &&
      t < q.end &&
      (!q.kind || line.kind === q.kind) &&
      (!q.stream || line.stream === q.stream) &&
      (!q.instanceID || q.instanceID === line.instanceID) &&
      (!q.instanceIDs || q.instanceIDs.includes(line.instanceID)) &&
      (!q.buildID || q.buildID === buildID) &&
      (!q.search || line.body.toLowerCase().includes(q.search.toLowerCase())) &&
      (!errorsOnly || describeLine(line).error)
    );
  });
  const offset = Number(cursor ?? 0);
  const next = offset + 15;
  return {
    lines: matches.slice(offset, next).map((r) => r.line),
    nextCursor: next < matches.length ? String(next) : undefined,
  };
}
