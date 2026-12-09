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

describe('summarizeBill', () => {
  it('caps included usage (credit grants) at the usage subtotal', () => {
    const invoice: UpcomingInvoice = {
      chargeAt: null,
      taxCents: 0,
      balanceAppliedCents: 0,
      amountDueCents: 17400,
      credits: [
        { kind: InvoiceCreditKind.CreditGrant, amountCents: 9930 },
        // Discounts apply to the whole invoice, not to usage due.
        { kind: InvoiceCreditKind.Discount, amountCents: 500 },
      ],
      lines: [
        line(InvoiceLineKind.Plan, 9900),
        line(InvoiceLineKind.Usage, 3200),
        line(InvoiceLineKind.Usage, 3030),
        line(InvoiceLineKind.Addon, 7500),
        line(InvoiceLineKind.Other, 900),
      ],
    };
    const bill = summarizeBill(invoice);
    expect(bill.plan).toHaveLength(1);
    expect(bill.usageSubtotalCents).toBe(6230);
    expect(bill.includedUsageCents).toBe(6230);
    expect(bill.usageDueCents).toBe(0);
    expect(bill.addonsDueCents).toBe(7500);
    expect(bill.other).toHaveLength(1);
    expect(bill.totalCents).toBe(17400);
  });

  it('shows rows that add up to the amount due', () => {
    // Stripe's preview for a $99 plan, $62.30 of usage with $50 included,
    // a $75 add-on, a $5 discount, $8.25 tax, and $20 of a $30 account credit.
    const invoice: UpcomingInvoice = {
      chargeAt: null,
      taxCents: 825,
      balanceAppliedCents: -2000,
      amountDueCents: 9900 + 1230 + 7500 - 500 + 825 - 2000,
      credits: [
        { kind: InvoiceCreditKind.CreditGrant, amountCents: 5000 },
        { kind: InvoiceCreditKind.Discount, amountCents: 500 },
      ],
      lines: [
        line(InvoiceLineKind.Plan, 9900),
        line(InvoiceLineKind.Usage, 6230),
        line(InvoiceLineKind.Addon, 7500),
      ],
    };
    const bill = summarizeBill(invoice);
    expect(bill.discountCents).toBe(500);
    const shown =
      9900 +
      bill.usageDueCents +
      bill.addonsDueCents -
      bill.discountCents +
      bill.taxCents +
      bill.balanceAppliedCents;
    expect(shown).toBe(bill.totalCents);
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
