import { Button } from '@inngest/components/Button';
import { Card } from '@inngest/components/Card/Card';
import { useOrganization } from '@clerk/tanstack-react-start';

import { displayPlanName } from '@/components/Billing/Plans/utils';
import { BillingPaymentStatusBanner } from '@/components/PaymentStatusBanner/BillingPaymentStatusBanner';
import { pathCreator } from '@/utils/urls';
import { CurrentBill } from './CurrentBill';
import { OrganizationUsage } from './OrganizationUsage';
import { PlatformAddons, type PlatformAddon } from './PlatformAddons';

const DAY_MS = 24 * 60 * 60 * 1000;

type Props = {
  plan: { name: string };
  subscription: {
    currentPeriodStart: string | null;
    currentPeriodEnd: string | null;
  } | null;
  platformAddons: PlatformAddon[] | 'failed';
} & Pick<React.ComponentProps<typeof CurrentBill>, 'invoice' | 'paymentMethod'>;

// CreditsOverview is the billing overview for credit-based plans.
export function CreditsOverview({
  plan,
  subscription,
  invoice,
  paymentMethod,
  platformAddons,
}: Props) {
  const { isLoaded: orgLoaded, membership } = useOrganization();
  const canManageBilling = orgLoaded && membership?.role === 'org:admin';
  const start = subscription?.currentPeriodStart;
  const end = subscription?.currentPeriodEnd;

  return (
    <div className="mx-auto max-w-[1128px] pt-9">
      {/* Banners stack above the plan header, most urgent first. */}
      <BillingPaymentStatusBanner canManageBilling={canManageBilling} />
      <div className="mb-10 flex items-start justify-between">
        <div>
          <h2 className="text-basis text-2xl">
            {displayPlanName(plan.name)} plan
          </h2>
          {start && end && (
            <p className="text-muted mt-1 text-sm">
              {formatPeriod(new Date(start), new Date(end))}
              <span className="border-subtle mx-3 border-l" />
              {daysRemainingLabel(new Date(end), new Date())}
            </p>
          )}
        </div>
        <Button
          appearance="outlined"
          label="Change plan"
          href={pathCreator.billing({
            tab: 'plans',
            ref: 'app-billing-page-overview',
          })}
        />
      </div>

      {/* Two columns, so the bill's height doesn't push add-ons down. */}
      <div className="grid grid-cols-3 items-start gap-6">
        <div className="col-span-2 flex flex-col gap-6">
          <Section title="Organization usage">
            <OrganizationUsage invoice={invoice} />
          </Section>
          <Section title="Platform add-ons">
            <PlatformAddons
              addons={platformAddons}
              planName={displayPlanName(plan.name)}
              canManageBilling={canManageBilling}
            />
          </Section>
        </div>
        <Section title="Current bill">
          <CurrentBill
            invoice={invoice}
            paymentMethod={paymentMethod}
            canManageBilling={canManageBilling}
          />
        </Section>
      </div>
    </div>
  );
}

function Section({
  title,
  className,
  children,
}: {
  title: string;
  className?: string;
  children?: React.ReactNode;
}) {
  return (
    <section className={className}>
      <div className="mb-4 flex items-center gap-3">
        <h3 className="text-basis text-sm font-medium uppercase">{title}</h3>
        <div className="border-subtle flex-1 border-t" />
      </div>
      {children ?? (
        <Card>
          <Card.Content>
            <p className="text-muted text-sm">Coming soon.</p>
          </Card.Content>
        </Card>
      )}
    </section>
  );
}

// Billing periods start and end at Stripe's billing anchor, which is midnight
// UTC, so dates are shown in UTC; in a local timezone behind UTC, November 1
// would read as October 31. The period end is exclusive: a period ending
// December 1 00:00 covers November 1–30.
const utc = (options: Intl.DateTimeFormatOptions) =>
  new Intl.DateTimeFormat('en-US', { ...options, timeZone: 'UTC' });

export function formatPeriod(start: Date, end: Date): string {
  const last = new Date(end.getTime() - DAY_MS);
  if (
    start.getUTCFullYear() === last.getUTCFullYear() &&
    start.getUTCMonth() === last.getUTCMonth()
  ) {
    return `${utc({ month: 'long', day: 'numeric' }).format(
      start,
    )}–${last.getUTCDate()}`;
  }
  const short = utc({ month: 'short', day: 'numeric' });
  return `${short.format(start)} – ${short.format(last)}`;
}

export function daysRemainingLabel(end: Date, now: Date): string {
  const days = Math.max(0, Math.ceil((end.getTime() - now.getTime()) / DAY_MS));
  return `${days} ${days === 1 ? 'day' : 'days'} remaining`;
}
