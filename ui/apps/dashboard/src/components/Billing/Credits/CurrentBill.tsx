import { useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { Card } from '@inngest/components/Card/Card';
import { defaultLinkStyles } from '@inngest/components/Link';
import { cn } from '@inngest/components/utils/classNames';
import { RiArrowDownSFill, RiArrowRightSFill } from '@remixicon/react';
import { useRouter } from '@tanstack/react-router';
import { capitalCase } from 'change-case';

import UpdateCardModal from '@/components/Billing/BillingDetails/UpdateCardModal';
import {
  InvoiceCreditKind,
  InvoiceLineKind,
  type GetBillingDetailsQuery,
  type GetUpcomingInvoiceQuery,
} from '@/gql/graphql';

export type UpcomingInvoice = NonNullable<
  GetUpcomingInvoiceQuery['account']['upcomingInvoice']
>;
type Line = UpcomingInvoice['lines'][number];

// summarizeBill groups the upcoming invoice's lines the way the Current bill
// card shows them. The plan's included usage is a Stripe credit grant, which
// only pays for usage, so it's subtracted from usage alone. Discounts, tax,
// and the account credit apply to the whole invoice, so they sit between the
// groups and the total; with them the rows add up to amountDueCents.
export function summarizeBill(invoice: UpcomingInvoice) {
  const of = (kind: InvoiceLineKind) =>
    invoice.lines.filter((l) => l.kind === kind);
  const sum = (lines: Line[]) => lines.reduce((t, l) => t + l.amountCents, 0);

  const usage = of(InvoiceLineKind.Usage);
  const addons = of(InvoiceLineKind.Addon);
  const usageSubtotalCents = sum(usage);
  const includedUsageCents = Math.min(
    usageSubtotalCents,
    invoice.credits
      .filter((c) => c.kind === InvoiceCreditKind.CreditGrant)
      .reduce((t, c) => t + c.amountCents, 0),
  );

  return {
    plan: of(InvoiceLineKind.Plan),
    usage,
    usageSubtotalCents,
    includedUsageCents,
    usageDueCents: usageSubtotalCents - includedUsageCents,
    addons,
    addonsDueCents: sum(addons),
    other: of(InvoiceLineKind.Other),
    discountCents: invoice.credits
      .filter((c) => c.kind === InvoiceCreditKind.Discount)
      .reduce((t, c) => t + c.amountCents, 0),
    taxCents: invoice.taxCents,
    balanceAppliedCents: invoice.balanceAppliedCents,
    totalCents: invoice.amountDueCents,
  };
}

const money = new Intl.NumberFormat('en-US', {
  style: 'currency',
  currency: 'USD',
});
export const formatCents = (cents: number) => money.format(cents / 100);

// formatUnitPrice turns a unit price in cents, such as "0.005", into dollars
// without rounding it away: "$0.00005".
export function formatUnitPrice(unitAmountDecimal: string): string {
  const dollars = Number(unitAmountDecimal) / 100;
  return `$${dollars.toLocaleString('en-US', {
    minimumFractionDigits: 2,
    maximumFractionDigits: 12,
  })}`;
}

function usageDetail(line: Line): string | null {
  if (line.quantity === null || line.unitAmountDecimal === null) return null;
  return `${Number(line.quantity).toLocaleString('en-US')} @ ${formatUnitPrice(
    line.unitAmountDecimal,
  )}`;
}

// The charge date is shown in UTC, like the billing period, and day first
// ("30 Nov") as in the design.
const chargeDate = new Intl.DateTimeFormat('en-GB', {
  month: 'short',
  day: 'numeric',
  timeZone: 'UTC',
});

type PaymentMethod = NonNullable<
  GetBillingDetailsQuery['account']['paymentMethods']
>[number];

type Props = {
  // null when the account has no Stripe subscription; 'failed' when the
  // invoice preview couldn't be loaded.
  invoice: UpcomingInvoice | null | 'failed';
  paymentMethod: PaymentMethod | null;
  canManageBilling: boolean;
};

export function CurrentBill({
  invoice,
  paymentMethod,
  canManageBilling,
}: Props) {
  if (invoice === null || invoice === 'failed') {
    return (
      <Card>
        <Card.Content>
          {invoice === 'failed' ? (
            <Alert severity="error" className="mb-3 text-sm">
              Couldn't load your current bill. Refresh to try again.
            </Alert>
          ) : (
            <p className="text-muted text-sm">No upcoming invoice.</p>
          )}
          <Payment
            chargeAt={null}
            paymentMethod={paymentMethod}
            canManageBilling={canManageBilling}
          />
        </Card.Content>
      </Card>
    );
  }
  const bill = summarizeBill(invoice);

  return (
    <Card>
      {bill.plan.length > 0 && (
        <Group title="Plan">
          {bill.plan.map((l, i) => (
            <Row key={i} label={l.name} amountCents={l.amountCents} />
          ))}
        </Group>
      )}

      <Group
        title="Usage"
        details={
          bill.usage.length > 0
            ? bill.usage.map((l, i) => (
                <Row
                  key={i}
                  label={l.name}
                  detail={usageDetail(l)}
                  amountCents={l.amountCents}
                />
              ))
            : undefined
        }
      >
        <Row label="Usage subtotal" amountCents={bill.usageSubtotalCents} />
        {bill.includedUsageCents > 0 && (
          <Row
            label="Included usage"
            amountCents={-bill.includedUsageCents}
            className="text-primary-intense"
          />
        )}
        <div className="border-subtle my-1 border-t" />
        <Row label="Usage due" amountCents={bill.usageDueCents} strong />
      </Group>

      {bill.addons.length > 0 && (
        <Group
          title="Platform add-ons"
          details={bill.addons.map((l, i) => (
            <Row key={i} label={l.name} amountCents={l.amountCents} />
          ))}
        >
          <Row
            label="Platform add-ons due"
            amountCents={bill.addonsDueCents}
            strong
          />
        </Group>
      )}

      {bill.other.length > 0 && (
        <Group title="Other">
          {bill.other.map((l, i) => (
            <Row key={i} label={l.name} amountCents={l.amountCents} />
          ))}
        </Group>
      )}

      {(bill.discountCents !== 0 ||
        bill.taxCents !== 0 ||
        bill.balanceAppliedCents !== 0) && (
        <div className="border-subtle flex flex-col gap-2 border-t px-4 py-4">
          {bill.discountCents !== 0 && (
            <Row label="Discount" amountCents={-bill.discountCents} />
          )}
          {bill.taxCents !== 0 && (
            <Row label="Tax" amountCents={bill.taxCents} />
          )}
          {bill.balanceAppliedCents !== 0 && (
            <Row
              label={
                bill.balanceAppliedCents < 0 ? 'Account credit' : 'Balance owed'
              }
              amountCents={bill.balanceAppliedCents}
            />
          )}
        </div>
      )}

      <div className="bg-canvasSubtle px-4 py-4">
        <div className="flex items-center justify-between">
          <p className="text-basis text-xs font-medium uppercase">
            Total so far
          </p>
          <p className="text-subtle text-2xl font-medium">
            {formatCents(bill.totalCents)}
          </p>
        </div>
        <div className="border-subtle mt-4 border-t pt-4">
          <Payment
            chargeAt={invoice.chargeAt}
            paymentMethod={paymentMethod}
            canManageBilling={canManageBilling}
          />
        </div>
      </div>
    </Card>
  );
}

// Payment says which card will be charged and when, and changes the card
// with the same modal as the allowance overview. Like that page, it shows the
// first card (EXE-2499).
function Payment({
  chargeAt,
  paymentMethod,
  canManageBilling,
}: Omit<Props, 'invoice'> & { chargeAt: string | null }) {
  const [isEditing, setIsEditing] = useState(false);
  const router = useRouter();

  const card =
    paymentMethod &&
    `${capitalCase(paymentMethod.brand)} ••••${
      canManageBilling ? paymentMethod.last4 : '••••'
    }`;
  const when = chargeAt && `on ${chargeDate.format(new Date(chargeAt))}`;
  const sentence =
    card && when
      ? `${card} will be charged ${when}.`
      : when
      ? `Will be charged ${when}.`
      : card;

  return (
    <div className="text-basis text-sm">
      {sentence && <p>{sentence}</p>}
      {canManageBilling && (
        <button
          type="button"
          className={cn(defaultLinkStyles, 'mt-1')}
          onClick={() => setIsEditing(true)}
        >
          {paymentMethod ? 'Change payment method' : 'Add payment method'}
        </button>
      )}
      {isEditing && (
        <UpdateCardModal
          onCancel={() => setIsEditing(false)}
          onSuccess={() => {
            setIsEditing(false);
            void router.invalidate();
          }}
        />
      )}
    </div>
  );
}

// Group is one section of the bill. Its line items (details) start collapsed
// behind the title; its totals (children) are always shown.
function Group({
  title,
  details,
  children,
}: {
  title: string;
  details?: React.ReactNode;
  children: React.ReactNode;
}) {
  const [open, setOpen] = useState(false);
  return (
    <div className="border-subtle border-b px-4 py-4">
      {details ? (
        <button
          type="button"
          className="text-basis mb-3 flex items-center gap-1 text-xs font-medium uppercase"
          aria-expanded={open}
          onClick={() => setOpen(!open)}
        >
          {title}
          {open ? (
            <RiArrowDownSFill className="h-4 w-4" />
          ) : (
            <RiArrowRightSFill className="h-4 w-4" />
          )}
        </button>
      ) : (
        <p className="text-basis mb-3 text-xs font-medium uppercase">{title}</p>
      )}
      <div className="flex flex-col gap-2">
        {open && details}
        {open && details && <div className="border-subtle my-1 border-t" />}
        {children}
      </div>
    </div>
  );
}

function Row({
  label,
  detail,
  amountCents,
  strong,
  className,
}: {
  label: string;
  detail?: string | null;
  amountCents: number;
  strong?: boolean;
  className?: string;
}) {
  return (
    <div
      className={`flex items-start justify-between text-sm ${
        strong ? 'font-medium' : ''
      } ${className ?? 'text-basis'}`}
    >
      <div>
        <p>{label}</p>
        {detail && <p className="text-muted text-xs">{detail}</p>}
      </div>
      <p>{formatCents(amountCents)}</p>
    </div>
  );
}
