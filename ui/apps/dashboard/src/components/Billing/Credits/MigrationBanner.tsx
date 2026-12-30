import { Banner } from '@inngest/components/Banner';

import { BillingModel } from '@/gql/graphql';

const LEARN_MORE_URL = 'https://www.inngest.com/pricing';

// The next plan change the account's Stripe subscription schedule will make.
// The backend returns only changes that haven't happened yet.
export type UpcomingPlanChange = {
  effectiveAt: string;
  plan: { amount: number; billingModel: BillingModel };
};

// Phases start at midnight UTC, so the date is shown in UTC; in a timezone
// behind UTC, 1 February would read as 31 January.
const dayMonth = new Intl.DateTimeFormat('en-GB', {
  day: 'numeric',
  month: 'long',
  timeZone: 'UTC',
});

const compact = new Intl.NumberFormat('en-US', {
  notation: 'compact',
  compactDisplay: 'short',
});

export function formatPlanAmount(cents: number): string {
  return `$${(cents / 100).toLocaleString('en-US', {
    maximumFractionDigits: 2,
  })}`;
}

export function preSwitchDetail(
  change: UpcomingPlanChange,
  executionLimit: number | null,
): string {
  const usage = `${formatPlanAmount(
    change.plan.amount,
  )} of usage, which you can spend on any mix of executions and compute.`;
  const date = dayMonth.format(new Date(change.effectiveAt));
  if (executionLimit === null) {
    return `From ${date} your plan includes ${usage}`;
  }
  return `Currently, your plan includes ${compact.format(
    executionLimit,
  )} executions. From ${date} it includes ${usage}`;
}

// PreSwitchBanner goes on the allowance Overview, so the current plan is an
// allowance plan. It shows only when the account is scheduled to move to a
// credit plan.
export function PreSwitchBanner({
  change,
  executionLimit,
  className,
}: {
  change: UpcomingPlanChange | null | undefined;
  executionLimit: number | null;
  className?: string;
}) {
  if (change?.plan.billingModel !== BillingModel.Credits) return null;
  return (
    <Banner severity="info" showIcon={false} className={className}>
      <p className="font-medium">
        Plans become usage based on{' '}
        {dayMonth.format(new Date(change.effectiveAt))}
      </p>
      <p>{preSwitchDetail(change, executionLimit)}</p>
      <Banner.Link severity="info" href={LEARN_MORE_URL} className="w-fit">
        Learn more
      </Banner.Link>
    </Banner>
  );
}
