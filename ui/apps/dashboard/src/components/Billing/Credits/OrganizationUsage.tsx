import { Alert } from '@inngest/components/Alert';
import { Card } from '@inngest/components/Card/Card';
import ProgressBar from '@inngest/components/ProgressBar/ProgressBar';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';
import { RiInformationLine } from '@remixicon/react';

import {
  formatCents,
  summarizeBill,
  type UpcomingInvoice,
} from './CurrentBill';

type Meter = { name: string; quantity: number | null; amountCents: number };

// usageByMeter merges the invoice's usage lines by name, since Stripe gives a
// meter one line per price, and a price change mid-period gives it two.
export function usageByMeter(
  usage: ReturnType<typeof summarizeBill>['usage'],
): Meter[] {
  const meters = new Map<string, Meter>();
  for (const line of usage) {
    const meter = meters.get(line.name) ?? {
      name: line.name,
      quantity: null,
      amountCents: 0,
    };
    if (line.quantity !== null) {
      meter.quantity = (meter.quantity ?? 0) + Number(line.quantity);
    }
    meter.amountCents += line.amountCents;
    meters.set(line.name, meter);
  }
  return [...meters.values()];
}

// Each meter keeps the design's color wherever it falls on the invoice. A
// meter the design doesn't name takes a color by its position. The classes
// are spelled out so Tailwind generates them.
const palette = [
  { dot: 'bg-primary-subtle', stroke: 'stroke-primary-subtle' },
  { dot: 'bg-accent-xSubtle', stroke: 'stroke-accent-xSubtle' },
  { dot: 'bg-secondary-xSubtle', stroke: 'stroke-secondary-xSubtle' },
  {
    dot: 'bg-quaternary-coolModerate',
    stroke: 'stroke-quaternary-coolModerate',
  },
];
const meterColors: Record<string, (typeof palette)[number]> = {
  Executions: palette[0],
  Compute: palette[1],
  Observability: palette[2],
  Scores: palette[3],
};
const colorsFor = (name: string, index: number) =>
  meterColors[name] ?? palette[index % palette.length];

const descriptions: Record<string, string> = {
  Executions:
    'Each function run and step that executes counts as an execution.',
  Compute: 'vCPU and memory time used by workloads Inngest runs for you.',
};

type Props = {
  // null when the account has no Stripe subscription; 'failed' when the
  // invoice preview couldn't be loaded.
  invoice: UpcomingInvoice | null | 'failed';
};

// OrganizationUsage shows the period's usage cost by meter. Its total is the
// Current bill's usage subtotal, before included usage.
export function OrganizationUsage({ invoice }: Props) {
  if (invoice === null || invoice === 'failed') {
    return (
      <Card>
        <Card.Content>
          {invoice === 'failed' ? (
            <Alert severity="error" className="text-sm">
              Couldn't load your usage. Refresh to try again.
            </Alert>
          ) : (
            <p className="text-muted text-sm">No usage to show.</p>
          )}
        </Card.Content>
      </Card>
    );
  }

  const bill = summarizeBill(invoice);
  const meters = usageByMeter(bill.usage);
  const granted = invoice.grantedUsageCents;

  return (
    <Card>
      {granted ? (
        <Card.Content className="border-subtle flex flex-col gap-2 border-b">
          <p className="text-muted text-xs font-medium uppercase">
            Included usage
          </p>
          <ProgressBar
            size="small"
            limit={granted}
            value={Math.min(bill.usageSubtotalCents, granted)}
            className="bg-canvasMuted h-2 rounded-full"
            indicatorClassName="bg-btnPrimary"
          />
          <p className="text-basis text-right text-xs">
            {Math.round((bill.usageSubtotalCents / granted) * 100)}%
          </p>
        </Card.Content>
      ) : null}
      <Card.Content className="flex items-center gap-6">
        <Donut meters={meters} totalCents={bill.usageSubtotalCents} />
        <div className="flex w-48 flex-col gap-2">
          {meters.map((m, i) => (
            <div key={m.name} className="flex flex-col gap-1 text-xs">
              <div className="flex items-center gap-1">
                <span
                  className={`h-2.5 w-2.5 rounded-full ${
                    colorsFor(m.name, i).dot
                  }`}
                />
                <span className="text-muted">{m.name}</span>
                {descriptions[m.name] && (
                  <Tooltip>
                    <TooltipTrigger aria-label={`About ${m.name}`}>
                      <RiInformationLine className="text-light h-3.5 w-3.5" />
                    </TooltipTrigger>
                    <TooltipContent className="text-center text-xs">
                      {descriptions[m.name]}
                    </TooltipContent>
                  </Tooltip>
                )}
              </div>
              <div className="text-basis flex justify-between pl-3.5">
                <span>{m.quantity?.toLocaleString('en-US')}</span>
                <span className="font-medium">
                  {formatCents(m.amountCents)}
                </span>
              </div>
            </div>
          ))}
        </div>
      </Card.Content>
    </Card>
  );
}

const RADIUS = 80;
const CIRCUMFERENCE = 2 * Math.PI * RADIUS;

// Donut draws each meter's share of the cost as an arc, clockwise from 12
// o'clock. With no cost to show, the ring is gray.
function Donut({
  meters,
  totalCents,
}: {
  meters: Meter[];
  totalCents: number;
}) {
  const positive = meters.reduce((t, m) => t + Math.max(0, m.amountCents), 0);
  const total = formatCents(totalCents);
  let offset = 0;

  return (
    <div className="relative h-48 w-48 shrink-0">
      <svg viewBox="0 0 200 200" className="-rotate-90" aria-hidden>
        <circle
          cx="100"
          cy="100"
          r={RADIUS}
          fill="none"
          strokeWidth="40"
          className="text-light"
          stroke="currentColor"
        />
        {positive > 0 &&
          meters.map((m, i) => {
            const length =
              (Math.max(0, m.amountCents) / positive) * CIRCUMFERENCE;
            const arc = (
              <circle
                key={m.name}
                cx="100"
                cy="100"
                r={RADIUS}
                fill="none"
                strokeWidth="40"
                strokeDasharray={`${length} ${CIRCUMFERENCE}`}
                strokeDashoffset={-offset}
                className={colorsFor(m.name, i).stroke}
              />
            );
            offset += length;
            return arc;
          })}
      </svg>
      <div className="absolute inset-0 flex flex-col items-center justify-center gap-1">
        <p className="text-muted text-xs font-medium uppercase">
          Current usage
        </p>
        {/* The hole is 115px wide, so longer totals get smaller text to stay
            off the ring. */}
        <p
          className={`text-basis font-bold ${
            total.length > 10
              ? 'text-lg'
              : total.length > 7
              ? 'text-xl'
              : 'text-2xl'
          }`}
        >
          {total}
        </p>
      </div>
    </div>
  );
}
