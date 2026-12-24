// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { AccountConcurrency } from './AccountConcurrency';
import { ACCOUNT_CONCURRENCY_SECTION_ID } from './useScrollIntoViewOnHash';

const mocks = vi.hoisted(() => ({
  useQuery: vi.fn(),
  useLoaderData: vi.fn(() => ({ profile: { isMarketplace: false } })),
}));

vi.mock('urql', () => ({
  useQuery: mocks.useQuery,
}));

vi.mock('@/routes/_authed/billing/route', () => ({
  Route: {
    useLoaderData: mocks.useLoaderData,
  },
}));

vi.mock('@inngest/components/Chart/Chart', () => ({
  Chart: ({ loading }: { loading?: boolean }) => (
    <div
      data-testid="concurrency-chart"
      data-loading={String(Boolean(loading))}
    />
  ),
}));

vi.mock('@inngest/components/Button', () => ({
  Button: ({ label, href }: { label?: string; href?: string }) => (
    <a href={href}>{label}</a>
  ),
}));

vi.mock('@inngest/components/Tabs/Tabs', () => {
  const Tabs = ({ children }: React.PropsWithChildren) => <div>{children}</div>;
  Tabs.List = ({ children }: React.PropsWithChildren) => <div>{children}</div>;
  Tabs.Tab = ({ title }: { title: string }) => (
    <button type="button">{title}</button>
  );
  return { default: Tabs };
});

vi.mock('@inngest/components/Select/Select', () => {
  const Select = ({ children }: React.PropsWithChildren) => (
    <div>{children}</div>
  );
  Select.Button = ({ children }: React.PropsWithChildren) => (
    <div>{children}</div>
  );
  Select.Options = ({ children }: React.PropsWithChildren) => (
    <div>{children}</div>
  );
  Select.Option = ({ children }: React.PropsWithChildren) => (
    <div>{children}</div>
  );
  return { Select };
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function mockQueries({
  baseLimit = 25,
  burstLimit,
  error,
}: {
  baseLimit?: number;
  burstLimit: number | null;
  error?: Error;
}) {
  mocks.useQuery
    .mockReturnValueOnce([
      {
        data: error
          ? undefined
          : {
              account: {
                marketplaceBillingURL: null,
                concurrencyTimeSeries: {
                  baseLimit,
                  burstLimit,
                  buckets: [],
                  limitHits: [],
                },
              },
            },
        error,
        fetching: false,
        operation: error
          ? undefined
          : {
              variables: {
                from: '2026-08-01T00:00:00Z',
                to: '2026-09-01T00:00:00Z',
              },
            },
      },
    ])
    .mockReturnValueOnce([
      {
        data: undefined,
        error: undefined,
        fetching: false,
        operation: undefined,
      },
    ]);
}

describe('AccountConcurrency', () => {
  it('renders the #account-concurrency section and base tile when burstLimit is null', () => {
    mockQueries({ baseLimit: 25, burstLimit: null });

    const { container } = render(<AccountConcurrency />);

    expect(
      container.querySelector(`#${ACCOUNT_CONCURRENCY_SECTION_ID}`),
    ).not.toBeNull();
    expect(screen.getByText('25 steps')).toBeTruthy();
    expect(screen.queryByText('Concurrency during burst')).toBeNull();
    expect(
      screen.getByRole('link', { name: 'Increase concurrency' }),
    ).toBeTruthy();
    expect(screen.getByTestId('concurrency-chart')).toBeTruthy();
  });

  it('renders both base and burst tiles when burstLimit is set', () => {
    mockQueries({ baseLimit: 10, burstLimit: 30 });

    render(<AccountConcurrency />);

    expect(screen.getByText('10 steps')).toBeTruthy();
    expect(screen.getByText('Concurrency during burst')).toBeTruthy();
    expect(screen.getByText('30 steps')).toBeTruthy();
    expect(screen.getByText('(10*3)')).toBeTruthy();
  });

  it('returns null when the time-series query fails', () => {
    mockQueries({ burstLimit: null, error: new Error('boom') });

    const { container } = render(<AccountConcurrency />);

    expect(container.firstChild).toBeNull();
  });
});
