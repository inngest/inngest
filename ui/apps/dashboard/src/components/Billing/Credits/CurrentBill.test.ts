import { describe, expect, it } from 'vitest';

import { InvoiceCreditKind, InvoiceLineKind } from '@/gql/graphql';
import {
  formatUnitPrice,
  summarizeBill,
  type UpcomingInvoice,
} from './CurrentBill';

const line = (kind: InvoiceLineKind, amountCents: number) => ({
  kind,
  name: kind,
  quantity: '1',
  unitAmountDecimal: String(amountCents),
  amountCents,
});

const grant = (amountCents: number) => ({
  kind: InvoiceCreditKind.CreditGrant,
  amountCents,
});
const discount = (amountCents: number) => ({
  kind: InvoiceCreditKind.Discount,
  amountCents,
});

// shownCents adds up every amount the Current bill card shows above the total.
function shownCents(bill: ReturnType<typeof summarizeBill>): number {
  const sum = (lines: { amountCents: number }[]) =>
    lines.reduce((t, l) => t + l.amountCents, 0);
  return (
    sum(bill.plan) +
    bill.usageDueCents +
    bill.addonsDueCents +
    sum(bill.other) -
    bill.discountCents +
    bill.taxCents +
    bill.balanceAppliedCents
  );
}

describe('summarizeBill', () => {
  // Each amountDueCents is written the way Stripe computes it: lines, minus
  // the credit grant (which pays for usage only), minus discounts, plus tax,
  // plus the applied customer balance.
  it.each<{
    name: string;
    invoice: UpcomingInvoice;
    includedUsageCents: number;
    usageDueCents: number;
  }>([
    {
      name: 'credit grant larger than usage',
      invoice: {
        chargeAt: null,
        taxCents: 0,
        balanceAppliedCents: 0,
        amountDueCents: 9900 + 6230 + 7500 + 900 - Math.min(9930, 6230) - 500,
        grantedUsageCents: null,
        credits: [grant(9930), discount(500)],
        lines: [
          line(InvoiceLineKind.Plan, 9900),
          line(InvoiceLineKind.Usage, 3200),
          line(InvoiceLineKind.Usage, 3030),
          line(InvoiceLineKind.Addon, 7500),
          line(InvoiceLineKind.Other, 900),
        ],
      },
      includedUsageCents: 6230,
      // The discount applies to the whole invoice, not to usage due.
      usageDueCents: 0,
    },
    {
      name: 'credit grant smaller than usage, with tax and account credit',
      invoice: {
        chargeAt: null,
        taxCents: 825,
        balanceAppliedCents: -2000,
        amountDueCents: 9900 + 6230 + 7500 - 5000 - 500 + 825 - 2000,
        grantedUsageCents: null,
        credits: [grant(5000), discount(500)],
        lines: [
          line(InvoiceLineKind.Plan, 9900),
          line(InvoiceLineKind.Usage, 6230),
          line(InvoiceLineKind.Addon, 7500),
        ],
      },
      includedUsageCents: 5000,
      usageDueCents: 1230,
    },
    {
      name: 'non-catalog plan with a balance owed',
      invoice: {
        chargeAt: null,
        taxCents: 0,
        balanceAppliedCents: 1500,
        amountDueCents: 2900 + 1500,
        grantedUsageCents: null,
        credits: [],
        lines: [line(InvoiceLineKind.Other, 2900)],
      },
      includedUsageCents: 0,
      usageDueCents: 0,
    },
  ])('$name', ({ invoice, includedUsageCents, usageDueCents }) => {
    const bill = summarizeBill(invoice);
    expect(bill.includedUsageCents).toBe(includedUsageCents);
    expect(bill.usageDueCents).toBe(usageDueCents);
    expect(shownCents(bill)).toBe(invoice.amountDueCents);
  });
});

describe('formatUnitPrice', () => {
  it.each([
    ['0.005', '$0.00005'],
    ['0.0035', '$0.000035'],
    ['9900', '$99.00'],
    ['150', '$1.50'],
  ])('%s cents', (cents, want) => {
    expect(formatUnitPrice(cents)).toBe(want);
  });
});
