import { Banner } from '@inngest/components/Banner';

const LEARN_MORE_URL = 'https://www.inngest.com/pricing';

// The move from an allowance plan to a credit plan that the account's Stripe
// subscription schedule makes. The backend stops reporting it when the
// schedule releases the subscription, a billing period after the move.
export type CreditMigration = {
  startsAt: string;
  plan: { amount: number };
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
  migration: CreditMigration,
  executionLimit: number | null,
): string {
  const usage = `${formatPlanAmount(
    migration.plan.amount,
  )} of usage, which you can spend on any mix of executions and compute.`;
  const date = dayMonth.format(new Date(migration.startsAt));
  if (executionLimit === null) {
    return `From ${date} your plan includes ${usage}`;
  }
  return `Currently, your plan includes ${compact.format(
    executionLimit,
  )} executions. From ${date} it includes ${usage}`;
}

const hasStarted = (migration: CreditMigration) =>
  new Date(migration.startsAt).getTime() <= Date.now();

// PreSwitchBanner goes on the allowance Overview and shows until the move.
export function PreSwitchBanner({
  migration,
  executionLimit,
  className,
}: {
  migration: CreditMigration | null | undefined;
  executionLimit: number | null;
  className?: string;
}) {
  if (!migration || hasStarted(migration)) return null;
  return (
    <MigrationBanner
      className={className}
      title={`Plans become usage based on ${dayMonth.format(
        new Date(migration.startsAt),
      )}`}
    >
      {preSwitchDetail(migration, executionLimit)}
    </MigrationBanner>
  );
}

// PostSwitchBanner goes on the credits Overview and shows after the move.
// Accounts that signed up on a credit plan have no migration, so they never
// see it.
export function PostSwitchBanner({
  migration,
  className,
}: {
  migration: CreditMigration | null | undefined;
  className?: string;
}) {
  if (!migration || !hasStarted(migration)) return null;
  return (
    <MigrationBanner
      className={className}
      title="Your plan is now usage based."
    >
      Your {formatPlanAmount(migration.plan.amount)} covers any mix of
      executions and compute instead of each having its own allowance.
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
