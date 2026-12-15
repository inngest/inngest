import { describe, expect, it } from 'vitest';

import { BillingModel } from '@/gql/graphql';
import { preSwitchDetail } from './MigrationBanner';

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
