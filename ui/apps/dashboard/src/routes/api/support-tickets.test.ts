import { beforeEach, expect, it, vi } from 'vitest';
import { Route } from './support-tickets';

const mocks = vi.hoisted(() => {
  vi.stubEnv('PLAIN_API_KEY', 'test');
  return {
    auth: vi.fn(),
    getUser: vi.fn(),
    upsertCustomer: vi.fn(),
    getCustomerByEmail: vi.fn(),
    createThread: vi.fn(),
  };
});
vi.mock('@clerk/tanstack-react-start/server', () => ({
  auth: mocks.auth,
  clerkClient: () => ({ users: { getUser: mocks.getUser } }),
}));
vi.mock('@tanstack/react-router', () => ({
  createFileRoute: () => (options: unknown) => ({ options }),
}));
vi.mock('@team-plain/typescript-sdk', () => ({
  PlainClient: class {
    upsertCustomer = mocks.upsertCustomer;
    getCustomerByEmail = mocks.getCustomerByEmail;
    createThread = mocks.createThread;
  },
}));

const { GET, POST } = (
  Route.options as unknown as {
    server: {
      handlers: {
        GET: () => Promise<Response>;
        POST: (args: { request: Request }) => Promise<Response>;
      };
    };
  }
).server.handlers;
const post = () =>
  POST({
    request: new Request('http://localhost/api/support-tickets', {
      method: 'POST',
      body: JSON.stringify({
        user: { id: 'someone-else', email: 'other@example.com', name: 'Other' },
        ticket: { type: 'question', body: 'hello' },
      }),
    }),
  });
const user = {
  externalId: 'customer-id',
  fullName: 'Test User',
  primaryEmailAddressId: 'primary',
  emailAddresses: [
    {
      id: 'other',
      emailAddress: 'other@example.com',
      verification: { status: 'unverified' },
    },
    {
      id: 'primary',
      emailAddress: 'me@example.com',
      verification: { status: 'verified' },
    },
  ],
};
beforeEach(() => {
  vi.clearAllMocks();
  mocks.auth.mockResolvedValue({ userId: 'clerk-id' });
  mocks.getUser.mockResolvedValue(user);
  mocks.upsertCustomer.mockResolvedValue({
    data: { customer: { id: 'customer' } },
  });
  mocks.createThread.mockResolvedValue({ data: { id: 'thread' } });
  mocks.getCustomerByEmail.mockResolvedValue({ data: null });
});
it('uses the signed-in user even when the body claims another identity', async () => {
  expect((await post()).status).toBe(200);
  expect(mocks.getUser).toHaveBeenCalledWith('clerk-id');
  expect(mocks.upsertCustomer).toHaveBeenCalledWith({
    identifier: { emailAddress: 'me@example.com' },
    onCreate: {
      externalId: 'customer-id',
      fullName: 'Test User',
      email: { email: 'me@example.com', isVerified: true },
    },
    onUpdate: {
      email: { email: 'me@example.com', isVerified: true },
      externalId: { value: 'customer-id' },
      fullName: { value: 'Test User' },
    },
  });
  expect(mocks.createThread).toHaveBeenCalledWith(
    expect.objectContaining({ customerIdentifier: { customerId: 'customer' } }),
  );
});
it('rejects an unverified primary address before contacting Plain', async () => {
  mocks.getUser.mockResolvedValue({ ...user, primaryEmailAddressId: 'other' });
  expect((await post()).status).toBe(403);
  expect(mocks.upsertCustomer).not.toHaveBeenCalled();
  expect(mocks.createThread).not.toHaveBeenCalled();
});
it('only looks up threads for verified addresses', async () => {
  expect((await GET()).status).toBe(200);
  expect(mocks.getCustomerByEmail).toHaveBeenCalledTimes(1);
  expect(mocks.getCustomerByEmail).toHaveBeenCalledWith({
    email: 'me@example.com',
  });
});
it('requires sign-in to create or read tickets', async () => {
  mocks.auth.mockResolvedValue({ userId: null });
  expect((await post()).status).toBe(401);
  expect((await GET()).status).toBe(401);
  expect(mocks.getUser).not.toHaveBeenCalled();
});

it.each([
  { existing: true, customerId: 'existing' },
  { existing: false, customerId: 'created-by-email' },
])(
  'recovers from a Plain identity conflict ($customerId)',
  async ({ existing, customerId }) => {
    mocks.upsertCustomer.mockResolvedValueOnce({
      error: { message: 'External ID already in use' },
    });
    if (existing) {
      mocks.getCustomerByEmail.mockResolvedValueOnce({
        data: { id: customerId },
      });
    } else {
      mocks.upsertCustomer.mockResolvedValueOnce({
        data: { customer: { id: customerId } },
      });
    }
    expect((await post()).status).toBe(200);
    expect(mocks.getCustomerByEmail).toHaveBeenCalledWith({
      email: 'me@example.com',
    });
    expect(mocks.upsertCustomer).toHaveBeenCalledTimes(existing ? 1 : 2);
    if (!existing) {
      const fallback = mocks.upsertCustomer.mock.calls[1]?.[0];
      expect(fallback.identifier).toEqual({ emailAddress: 'me@example.com' });
      expect(fallback.onCreate).not.toHaveProperty('externalId');
      expect(fallback.onUpdate).not.toHaveProperty('externalId');
    }
    expect(mocks.createThread).toHaveBeenCalledTimes(1);
    expect(mocks.createThread).toHaveBeenCalledWith(
      expect.objectContaining({ customerIdentifier: { customerId } }),
    );
  },
);
