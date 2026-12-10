import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const mocks = vi.hoisted(() => {
  process.env.PLAIN_API_KEY = 'test-key';
  return {
    auth: vi.fn(),
    getUser: vi.fn(),
    getCustomerByEmail: vi.fn(),
    upsertCustomer: vi.fn(),
    getThreads: vi.fn(),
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

vi.mock('@team-plain/typescript-sdk', async (importOriginal) => ({
  ...(await importOriginal<object>()),
  PlainClient: class {
    getCustomerByEmail = mocks.getCustomerByEmail;
    upsertCustomer = mocks.upsertCustomer;
    getThreads = mocks.getThreads;
    createThread = mocks.createThread;
  },
}));

const { Route, MAX_OPEN_TICKETS } = await import('./support-tickets');

type PostHandler = (args: { request: Request }) => Promise<Response>;

const post = (
  Route.options as unknown as {
    server: { handlers: { POST: PostHandler } };
  }
).server.handlers.POST;

const request = (body: unknown) =>
  new Request('http://localhost/api/support-tickets', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });

const ticket = { type: 'question', body: 'help' };

beforeEach(() => {
  mocks.auth.mockResolvedValue({ userId: 'user_a' });
  mocks.getUser.mockResolvedValue({
    externalId: 'ext-a',
    fullName: 'Account A',
    primaryEmailAddress: { emailAddress: 'a@example.com' },
  });
  mocks.getCustomerByEmail.mockResolvedValue({ data: { id: 'c_a' } });
  mocks.getThreads.mockResolvedValue({ data: { threads: [] } });
  mocks.createThread.mockResolvedValue({ data: { id: 'th_1' } });
});

afterEach(() => {
  vi.clearAllMocks();
});

describe('POST /api/support-tickets', () => {
  it('rejects unauthenticated requests', async () => {
    mocks.auth.mockResolvedValue({ userId: null });

    const response = await post({ request: request({ ticket }) });

    expect(response.status).toBe(401);
    expect(mocks.createThread).not.toHaveBeenCalled();
  });

  it('files the ticket as the session user, ignoring identity in the body', async () => {
    const response = await post({
      request: request({
        user: { id: 'ext-b', email: 'b@example.com', name: 'B' },
        ticket,
      }),
    });

    expect(response.status).toBe(200);
    expect(mocks.getCustomerByEmail).toHaveBeenCalledWith({
      email: 'a@example.com',
    });
    expect(mocks.upsertCustomer).not.toHaveBeenCalled();
    expect(mocks.createThread).toHaveBeenCalledWith(
      expect.objectContaining({ customerIdentifier: { customerId: 'c_a' } }),
    );
  });

  it('creates a missing customer without updating existing ones', async () => {
    mocks.getCustomerByEmail.mockResolvedValue({ data: null });
    mocks.upsertCustomer.mockResolvedValue({
      data: { customer: { id: 'c_new' } },
    });

    const response = await post({ request: request({ ticket }) });

    expect(response.status).toBe(200);
    expect(mocks.upsertCustomer).toHaveBeenCalledWith(
      expect.objectContaining({
        identifier: { emailAddress: 'a@example.com' },
        onCreate: expect.objectContaining({ externalId: 'ext-a' }),
        onUpdate: {},
      }),
    );
  });

  it('falls back to an email-only customer when the externalId is taken', async () => {
    mocks.getCustomerByEmail.mockResolvedValue({ data: null });
    mocks.upsertCustomer
      .mockResolvedValueOnce({ error: { message: 'duplicate externalId' } })
      .mockResolvedValueOnce({ data: { customer: { id: 'c_new' } } });

    const response = await post({ request: request({ ticket }) });

    expect(response.status).toBe(200);
    expect(mocks.upsertCustomer).toHaveBeenCalledTimes(2);
    expect(mocks.upsertCustomer).toHaveBeenLastCalledWith(
      expect.objectContaining({
        onCreate: expect.objectContaining({ externalId: undefined }),
        onUpdate: {},
      }),
    );
    expect(mocks.createThread).toHaveBeenCalledWith(
      expect.objectContaining({ customerIdentifier: { customerId: 'c_new' } }),
    );
  });

  it.each([
    { open: 0, status: 200 },
    { open: MAX_OPEN_TICKETS - 1, status: 200 },
    { open: MAX_OPEN_TICKETS, status: 429 },
  ])('returns $status with $open open tickets', async ({ open, status }) => {
    mocks.getThreads.mockResolvedValue({
      data: { threads: Array.from({ length: open }, (_, i) => ({ id: i })) },
    });

    const response = await post({ request: request({ ticket }) });

    expect(response.status).toBe(status);
    expect(mocks.getThreads).toHaveBeenCalledWith({
      filters: { customerIds: ['c_a'], statuses: ['TODO', 'SNOOZED'] },
      first: MAX_OPEN_TICKETS,
    });
    expect(mocks.createThread).toHaveBeenCalledTimes(status === 200 ? 1 : 0);
  });
});
