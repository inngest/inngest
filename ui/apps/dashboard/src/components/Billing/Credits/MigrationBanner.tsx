import { Banner } from '@inngest/components/Banner';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';

// The M1 cohort moves from allowance plans to credit plans on this date. The
// migration only records the switch once it happens, so the cohort is the
// LaunchDarkly flag's targeted accounts and the date lives here. See "Usage-Based
// Billing M1 Migration" in Notion.
const SWITCH_DATE = new Date('2027-02-01T00:00:00Z');

const LEARN_MORE_URL = 'https://www.inngest.com/pricing';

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
  amountCents: number,
  executionLimit: number | null,
): string {
  const usage = `${formatPlanAmount(
    amountCents,
  )} of usage, which you can spend on any mix of executions and compute.`;
  const date = dayMonth.format(SWITCH_DATE);
  if (executionLimit === null) {
    return `From ${date} your plan includes ${usage}`;
  }
  return `Currently, your plan includes ${compact.format(
    executionLimit,
  )} executions. From ${date} it includes ${usage}`;
}

// Shows only to accounts in the M1 migration cohort, which the flag targets.
// Accounts on credit plans from the start never had an allowance, so neither
// banner applies to them. Both stop when the flag is turned off after the
// cohort's first credit-based invoice.
function useInCohort(): boolean {
  return useBooleanFlag('usage-based-migration-banner').value;
}

// PreSwitchBanner goes on the allowance Overview. A migrated account sees the
// credits Overview instead, so it stops showing once the account switches.
export function PreSwitchBanner({
  amountCents,
  executionLimit,
  className,
}: {
  amountCents: number;
  executionLimit: number | null;
  className?: string;
}) {
  if (!useInCohort()) return null;
  return (
    <MigrationBanner
      className={className}
      title={`Plans become usage based on ${dayMonth.format(SWITCH_DATE)}`}
    >
      {preSwitchDetail(amountCents, executionLimit)}
    </MigrationBanner>
  );
}

// PostSwitchBanner goes on the credits Overview.
export function PostSwitchBanner({
  amountCents,
  className,
}: {
  amountCents: number;
  className?: string;
}) {
  if (!useInCohort()) return null;
  return (
    <MigrationBanner
      className={className}
      title="Your plan is now usage based."
    >
      Your {formatPlanAmount(amountCents)} covers any mix of executions and
      compute instead of each having its own allowance.
    </MigrationBanner>
  );
}

function MigrationBanner({
  title,
  children,
  className,
}: {
  title: string;
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <Banner severity="info" showIcon={false} className={className}>
      <p className="font-medium">{title}</p>
      <p>{children}</p>
      <Banner.Link severity="info" href={LEARN_MORE_URL} className="w-fit">
        Learn more
      </Banner.Link>
    </Banner>
  );
}
