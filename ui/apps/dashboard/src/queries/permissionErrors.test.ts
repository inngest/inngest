import { GraphQLError } from 'graphql';
import { toast } from 'sonner';
import { CombinedError, createRequest, makeOperation } from 'urql';
import { afterEach, expect, it, vi } from 'vitest';

import { handleForbiddenGraphQL } from './permissionErrors';

vi.mock('sonner', () => ({ toast: { error: vi.fn() } }));

afterEach(() => {
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

const context = { url: '/gql', requestPolicy: 'network-only' } as const;

it('logs the denied read and field without a toast or request data', () => {
  const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
  const operation = makeOperation(
    'query',
    createRequest(
      'query PaymentStatus { account { paymentStatus { severity } } }',
      {},
    ),
    context,
  );
  const error = new CombinedError({
    graphQLErrors: [
      new GraphQLError('forbidden', { path: ['account', 'paymentStatus'] }),
    ],
  });

  expect(handleForbiddenGraphQL(error, operation)).toBe(true);
  expect(warn).toHaveBeenCalledWith('Dashboard read forbidden', {
    operation: 'PaymentStatus',
    fields: ['account.paymentStatus'],
  });
  expect(toast.error).not.toHaveBeenCalled();
});

it('keeps feedback for denied writes and leaves authentication errors alone', () => {
  const operation = makeOperation(
    'mutation',
    createRequest('mutation Invoke { invokeFunction }', {}),
    context,
  );
  const denied = new CombinedError({ response: { status: 403 } });
  const expired = new CombinedError({ response: { status: 401 } });
  expect(handleForbiddenGraphQL(expired, operation)).toBe(false);
  expect(handleForbiddenGraphQL(denied, operation)).toBe(true);
  expect(toast.error).toHaveBeenCalledOnce();
});
