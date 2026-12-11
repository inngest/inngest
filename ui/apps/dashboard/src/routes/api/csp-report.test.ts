import { afterEach, expect, it, vi } from 'vitest';

import { Route } from './csp-report';

const client = vi.hoisted(() => ({
  mode: 'cloud',
  eventKey: undefined as string | undefined,
  send: vi.fn(),
}));

vi.mock('@/lib/inngest/client', () => ({ inngest: client }));

const { POST } = (
  Route.options as unknown as {
    server: {
      handlers: { POST: (ctx: { request: Request }) => Promise<Response> };
    };
  }
).server.handlers;

const report = () =>
  POST({
    request: new Request('http://localhost/api/csp-report', {
      method: 'POST',
      body: JSON.stringify({
        'csp-report': { 'effective-directive': 'style-src' },
      }),
    }),
  });

afterEach(() => {
  vi.unstubAllEnvs();
  client.send.mockReset();
});

it.each([
  ['development', 'cloud', undefined, 204, 0],
  ['development', 'cloud', 'test-key', 200, 1],
  ['development', 'dev', undefined, 200, 1],
  ['production', 'cloud', 'test-key', 200, 1],
] as const)(
  'in %s with %s mode and key %s, returns %i',
  async (env, mode, key, status, sends) => {
    vi.stubEnv('NODE_ENV', env);
    client.mode = mode;
    client.eventKey = key;
    expect((await report()).status).toBe(status);
    expect(client.send).toHaveBeenCalledTimes(sends);
  },
);

it('surfaces delivery failures in production', async () => {
  vi.stubEnv('NODE_ENV', 'production');
  client.mode = 'cloud';
  client.eventKey = undefined;
  client.send.mockRejectedValueOnce(new Error('no event key'));
  await expect(report()).rejects.toThrow('no event key');
});
