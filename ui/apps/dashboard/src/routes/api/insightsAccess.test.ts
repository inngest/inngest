import { GraphQLError } from 'graphql';
import { ClientError } from 'graphql-request';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { Route as chat } from './chat';
import { Route as validate } from './chat-validate';
import { Route as token } from './realtime/token';

const mocks = vi.hoisted(() => ({
  auth: vi.fn(),
  variation: vi.fn(async () => true),
  request: vi.fn(),
  send: vi.fn(),
  mint: vi.fn(),
}));
vi.mock('@clerk/tanstack-react-start/server', () => ({ auth: mocks.auth }));
vi.mock('@/components/FeatureFlags/ServerLaunchDarkly', () => ({
  getLaunchDarklyClient: async () => ({ variation: mocks.variation }),
}));
vi.mock('graphql-request', async (original) => ({
  ...(await original<typeof import('graphql-request')>()),
  request: mocks.request,
}));
vi.mock('@tanstack/react-router', () => ({
  createFileRoute: () => (options: unknown) => ({ options }),
}));
vi.mock('@/lib/inngest/client', () => ({ inngest: { send: mocks.send } }));
vi.mock('inngest/react', () => ({ getClientSubscriptionToken: mocks.mint }));

afterEach(() => vi.resetAllMocks());

describe.each([
  ['chat', chat],
  ['chat-validate', validate],
  ['realtime/token', token],
] as const)('POST /api/%s', (path, route) => {
  const post = (
    route.options as unknown as {
      server: {
        handlers: { POST: (args: { request: Request }) => Promise<Response> };
      };
    }
  ).server.handlers.POST;
  const run = () =>
    post({
      request: new Request(`http://localhost/api/${path}`, {
        method: 'POST',
        body: JSON.stringify({ validationId: 'id', ok: true }),
      }),
    });

  it.each([
    ['missing organization', null, 'token'],
    ['missing Clerk token', 'org', null],
    ['no prompt permission', 'org', 'token'],
  ] as const)('rejects %s before any side effects', async (_, orgId, token) => {
    mocks.auth.mockResolvedValue({
      userId: 'user',
      sessionClaims: { accountID: 'account' },
      orgId,
      getToken: async () => token,
    });
    mocks.request.mockResolvedValue({
      session: { permissions: ['insights:read:query'] },
    });
    expect((await run()).status).toBe(403);
    expect(mocks.request).toHaveBeenCalledTimes(orgId && token ? 1 : 0);
    expect(mocks.send).not.toHaveBeenCalled();
    expect(mocks.mint).not.toHaveBeenCalled();
  });
  it('keeps the legacy path independent of the permissions query', async () => {
    mocks.auth.mockResolvedValue({
      userId: 'user',
      orgId: 'org',
      sessionClaims: { accountID: 'account' },
    });
    mocks.variation.mockResolvedValueOnce(false);
    await run();
    expect(mocks.variation).toHaveBeenCalledWith(
      'dashboard-rbac-enforcement',
      { kind: 'account', key: 'account' },
      false,
    );
    expect(mocks.request).not.toHaveBeenCalled();
  });
  it('reports denied GraphQL reads as forbidden', async () => {
    mocks.auth.mockResolvedValue({
      userId: 'user',
      sessionClaims: { accountID: 'account' },
      orgId: 'org',
      getToken: async () => 'token',
    });
    mocks.request.mockRejectedValue(
      new ClientError(
        {
          status: 200,
          headers: new Headers(),
          errors: [
            new GraphQLError('denied', { extensions: { code: 'FORBIDDEN' } }),
          ],
        },
        { query: 'query InsightsAccess' },
      ),
    );
    expect((await run()).status).toBe(403);
    expect(mocks.send).not.toHaveBeenCalled();
    expect(mocks.mint).not.toHaveBeenCalled();
  });
  it('fails closed when the API is unavailable', async () => {
    mocks.auth.mockResolvedValue({
      userId: 'user',
      sessionClaims: { accountID: 'account' },
      orgId: 'org',
      getToken: async () => 'token',
    });
    mocks.request.mockRejectedValue(new Error('private'));
    const response = await run();
    expect(response.status).toBe(503);
    expect(await response.text()).not.toContain('private');
    expect(mocks.send).not.toHaveBeenCalled();
    expect(mocks.mint).not.toHaveBeenCalled();
  });
  if (path === 'chat-validate')
    it('forwards validation for the signed-in member', async () => {
      mocks.auth.mockResolvedValue({
        userId: 'user',
        sessionClaims: { accountID: 'account' },
        orgId: 'org',
        getToken: async () => 'token',
      });
      mocks.request.mockResolvedValue({
        session: { permissions: ['insights:read:prompt'] },
      });
      expect((await run()).status).toBe(200);
      expect(mocks.send).toHaveBeenCalledWith(
        expect.objectContaining({
          data: expect.objectContaining({ userId: 'user' }),
        }),
      );
    });
});
