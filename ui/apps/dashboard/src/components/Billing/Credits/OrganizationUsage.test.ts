import { describe, expect, it } from 'vitest';

import { InvoiceLineKind } from '@/gql/graphql';
import { usageByMeter } from './OrganizationUsage';

const usage = (name: string, quantity: string | null, amountCents: number) => ({
  kind: InvoiceLineKind.Usage,
  name,
  quantity,
  unitAmountDecimal: null,
  amountCents,
});

describe('usageByMeter', () => {
  it('merges lines for the same meter and keeps first-seen order', () => {
    expect(
      usageByMeter([
        usage('Executions', '1000', 990),
        usage('Compute', null, 615),
        // A price change mid-period gives Executions a second line.
        usage('Executions', '2500.5', 1250),
      ]),
    ).toEqual([
      { name: 'Executions', quantity: 3500.5, amountCents: 2240 },
      { name: 'Compute', quantity: null, amountCents: 615 },
    ]);
  });
});
