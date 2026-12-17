// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';

import { BillingModel } from '@/gql/graphql';
import { PreSwitchBanner, preSwitchDetail } from './MigrationBanner';

afterEach(cleanup);

describe('PreSwitchBanner', () => {
  const change = (billingModel: BillingModel) => ({
    effectiveAt: '2027-02-01T00:00:00Z',
    plan: { amount: 9900, billingModel },
  });

  it.each([
    ['no scheduled change', null],
    // A scheduled move between allowance plans isn't a usage-based switch.
    ['a change to an allowance plan', change(BillingModel.Allowance)],
  ])('stays hidden for %s', (_, upcoming) => {
    const { container } = render(
      <PreSwitchBanner change={upcoming} executionLimit={1_000_000} />,
    );
    expect(container.innerHTML).toBe('');
  });

  it('shows for a change to a credit plan', () => {
    render(
      <PreSwitchBanner
        change={change(BillingModel.Credits)}
        executionLimit={1_000_000}
      />,
    );
    expect(
      screen.getByText('Plans become usage based on 1 February'),
    ).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Learn more' })).toBeTruthy();
  });
});

describe('preSwitchDetail', () => {
  it.each([
    [
      9900,
      1_000_000,
      'Currently, your plan includes 1M executions. From 1 February it includes $99 of usage, which you can spend on any mix of executions and compute.',
    ],
    // Business and accounts with add-ons don't get Pro's numbers.
    [
      49900,
      2_500_000,
      'Currently, your plan includes 2.5M executions. From 1 February it includes $499 of usage, which you can spend on any mix of executions and compute.',
    ],
    // Without usage metrics the loader has no execution limit.
    [
      9900,
      null,
      'From 1 February your plan includes $99 of usage, which you can spend on any mix of executions and compute.',
    ],
  ])('%i cents, %s executions', (amount, executionLimit, want) => {
    // Midnight UTC: 31 January in America/Los_Angeles.
    const change = {
      effectiveAt: '2027-02-01T00:00:00Z',
      plan: { amount, billingModel: BillingModel.Credits },
    };
    expect(preSwitchDetail(change, executionLimit)).toBe(want);
  });
});
