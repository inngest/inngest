import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { Card } from '@inngest/components/Card/Card';
import { formatDayString } from '@inngest/components/utils/date';
import { createFileRoute } from '@tanstack/react-router';
import { useOrganization } from '@clerk/tanstack-react-start';

import EntitlementListItem from '@/components/Billing/Addons/EntitlementListItem';
import BillingInformation from '@/components/Billing/BillingDetails/BillingInformation';
import PaymentMethod from '@/components/Billing/BillingDetails/PaymentMethod';
import { LimitBar, type Data } from '@/components/Billing/LimitBar';
import {
  displayPlanName,
  executionUsageDescription,
  isHobbyFreePlan,
  isHobbyPlan,
} from '@/components/Billing/Plans/utils';
import { usageKind } from '@/components/ExecutionLimit/executionLimit';
import { useExecutionLimit } from '@/components/ExecutionLimit/useExecutionLimit';
import { ClientFeatureFlag } from '@/components/FeatureFlags/ClientFeatureFlag';
import { BillingPaymentStatusBanner } from '@/components/PaymentStatusBanner/BillingPaymentStatusBanner';
import { CreditsOverview } from '@/components/Billing/Credits/CreditsOverview';
import { PreSwitchBanner } from '@/components/Billing/Credits/MigrationBanner';
import { BillingModel } from '@/gql/graphql';
import {
  billingDetails as getBillingDetails,
  currentPlan as getCurrentPlan,
  entitlementUsage as getEntitlementUsage,
  platformAddons as getPlatformAddons,
  upcomingInvoice as getUpcomingInvoice,
} from '@/queries/server/billing';
import { pathCreator } from '@/utils/urls';

const hasUsageMetrics = (usage: {
  userCount: number;
}): usage is typeof usage & {
  executions: number;
  runCount: number;
  stepCount: number;
} => {
  return 'executions' in usage && 'runCount' in usage && 'stepCount' in usage;
};

export const Route = createFileRoute('/_authed/billing/')({
  component: BillingComponent,
  ssr: true,
  loader: async () => {
    const { plan: currentPlan, subscription: currentSubscription } =
      await getCurrentPlan();

    if (!currentPlan) {
      throw new Error('Failed to fetch current plan');
    }

    // Credit plans get their own overview, which doesn't use the
    // allowance-based entitlement usage below.
    if (currentPlan.billingModel === BillingModel.Credits) {
      const [upcomingInvoice, billing, platformAddons] = await Promise.all([
        // The invoice preview calls Stripe, so it's slower and less reliable
        // than the rest of the page. When it fails, only the Current bill
        // card says so.
        getUpcomingInvoice().catch((error: unknown) => {
          console.error('Failed to fetch upcoming invoice', error);
          return 'failed' as const;
        }),
        getBillingDetails(),
        getPlatformAddons().catch((error: unknown) => {
          console.error('Failed to fetch platform add-ons', error);
          return 'failed' as const;
        }),
      ]);
      return {
        billingModel: BillingModel.Credits as const,
        currentPlan,
        currentSubscription,
        upcomingInvoice,
        paymentMethod: billing.paymentMethods?.[0] ?? null,
        platformAddons,
      };
    }

    const { addons, entitlements } = await getEntitlementUsage();
    const billing = await getBillingDetails();

    let runs: Data | null = null;
    let steps: Data | null = null;
    let executions: Data | null = null;
    let isCurrentHobbyPlan = false;
    let legacyNoRunsPlan = false;

    //
    // usageMetricsCacheEnabled is checked inside getEntitlementUsage()
    // we can infer it's enabled if usage data is present
    const usage = entitlements.usage;
    const usageMetricsCacheEnabled = hasUsageMetrics(usage);

    if (usageMetricsCacheEnabled) {
      isCurrentHobbyPlan = isHobbyPlan(currentPlan);
      legacyNoRunsPlan = entitlements.runCount.limit === null;

      const stepUsage = usage.stepCount ?? 0;
      const stepLimit = entitlements.stepCount.limit;
      const runUsage = usage.runCount ?? 0;
      const runLimit = entitlements.runCount.limit;

      const executionsData = (entitlements as Record<string, unknown>)
        .executions;
      const executionUsage = usage.executions ?? 0;
      const executionLimit =
        typeof executionsData === 'object' &&
        executionsData !== null &&
        'limit' in executionsData
          ? (executionsData.limit as number | null)
          : null;
      const executionOverageAllowed =
        (entitlements as any).executions?.overageAllowed || false;

      runs = {
        isVisible: !!runLimit,
        title: 'Runs',
        description: `${
          entitlements.runCount.overageAllowed
            ? 'Additional usage incurred at additional charge.'
            : ''
        }`,
        current: runUsage,
        limit: runLimit,
        overageAllowed: entitlements.runCount.overageAllowed,
        tooltipContent: 'A single durable function execution.',
      };

      steps = {
        isVisible: !!stepLimit,
        title: 'Steps',
        description: `${
          entitlements.stepCount.overageAllowed && !legacyNoRunsPlan
            ? 'Additional usage incurred at additional charge. Additional runs include 5 steps per run.'
            : 'Additional usage incurred at additional charge.'
        }`,
        current: stepUsage,
        limit: stepLimit,
        overageAllowed: entitlements.stepCount.overageAllowed,
        tooltipContent: 'An individual step in durable functions.',
      };

      executions = {
        isVisible: !!executionLimit,
        title: 'Executions',
        description: executionUsageDescription(currentPlan, {
          limit: executionLimit,
          overageAllowed: executionOverageAllowed,
        }),
        current: executionUsage,
        limit: executionLimit,
        overageAllowed: executionOverageAllowed,
        tooltipContent: 'Combined total of runs and steps executed.',
      };
    }

    return {
      billingModel: BillingModel.Allowance as const,
      addons,
      entitlements,
      currentPlan,
      currentSubscription,
      billing,
      usageMetricsCacheEnabled,
      runs,
      steps,
      executions,
      isCurrentHobbyPlan,
      legacyNoRunsPlan,
    };
  },
});

const kbyteDisplayValue = (kibibytes: number): string => {
  if (kibibytes >= 1024) {
    return `${(kibibytes / 1024).toFixed(2)} MiB`;
  }
  return `${kibibytes} KiB`;
};

type LoaderData = ReturnType<typeof Route.useLoaderData>;

function BillingComponent() {
  const data = Route.useLoaderData();
  if (data.billingModel === BillingModel.Credits) {
    return (
      <CreditsOverview
        plan={data.currentPlan}
        subscription={data.currentSubscription}
        invoice={data.upcomingInvoice}
        paymentMethod={data.paymentMethod}
        platformAddons={data.platformAddons}
      />
    );
  }
  return <AllowanceOverview data={data} />;
}

function AllowanceOverview({
  data,
}: {
  data: Extract<LoaderData, { billingModel: BillingModel.Allowance }>;
}) {
  const {
    addons,
    entitlements,
    currentPlan,
    currentSubscription,
    billing,
    usageMetricsCacheEnabled,
    runs,
    steps,
    executions,
    isCurrentHobbyPlan,
    legacyNoRunsPlan,
  } = data;
  const executionLimit = useExecutionLimit();

  const refetch = async () => {
    await getCurrentPlan();
    await getEntitlementUsage();
    await getBillingDetails();
  };
  const { isLoaded: orgLoaded, membership } = useOrganization();
  const canManageBilling = orgLoaded && membership?.role === 'org:admin';

  const nextInvoiceDate = currentSubscription?.nextInvoiceDate
    ? formatDayString(new Date(currentSubscription.nextInvoiceDate))
    : undefined;

  const nextInvoiceAmount = currentPlan.amount
    ? `$${(currentPlan.amount / 100).toFixed(2)}`
    : 'Free';
  const overageAllowed =
    (entitlements.runCount.overageAllowed ||
      entitlements.stepCount.overageAllowed) &&
    !isHobbyFreePlan(currentPlan);

  const paymentMethod = billing.paymentMethods?.[0] || null;

  const advancedObservabilityAddon = {
    available: addons.advancedObservability.available,
    name: addons.advancedObservability.name,
    baseValue: addons.advancedObservability.purchased ? 1 : 0,
    maxValue: 1,
    quantityPer: 1,
    price: addons.advancedObservability.price,
    purchased: addons.advancedObservability.purchased,
  };

  return (
    <>
      <BillingPaymentStatusBanner canManageBilling={canManageBilling} />
      <PreSwitchBanner
        className="mb-4"
        change={currentSubscription?.upcomingPlanChange}
        executionLimit={executions?.limit ?? null}
      />
      <div className="grid grid-cols-3 gap-4">
        <Card className="col-span-2">
          {!overageAllowed && !isHobbyFreePlan(currentPlan) && (
            <Alert
              severity="info"
              className="flex items-center justify-between text-sm"
              link={
                <Button
                  appearance="outlined"
                  kind="secondary"
                  label="Upgrade plan"
                  href={pathCreator.billing({
                    tab: 'plans',
                    ref: 'app-billing-page-overview',
                  })}
                />
              }
            >
              For usage beyond the limits of this plan, upgrade to a new plan.
            </Alert>
          )}
          {isHobbyFreePlan(currentPlan) && (
            <Alert
              severity="info"
              className="flex items-center justify-between text-sm"
              link={
                <Button
                  appearance="outlined"
                  kind="secondary"
                  label="Upgrade plan"
                  href={pathCreator.billing({
                    tab: 'plans',
                    ref: 'app-billing-page-overview',
                  })}
                />
              }
            >
              For usage beyond the limits of this plan, upgrade to a new plan.
            </Alert>
          )}

          <Card.Content>
            <p className="text-muted mb-1">Your plan</p>
            <div className="flex items-center justify-between">
              <p className="text-basis text-xl">
                {displayPlanName(currentPlan.name)}
              </p>
              <Button
                appearance="ghost"
                label="Change plan"
                href={pathCreator.billing({
                  tab: 'plans',
                  ref: 'app-billing-page-overview',
                })}
              />
            </div>
            <div className="border-subtle my-4 border" />
            {usageMetricsCacheEnabled && (
              <>
                {executions?.isVisible && (
                  <LimitBar
                    data={executions}
                    className="mb-6"
                    kind={
                      executionLimit?.enhanced
                        ? usageKind(executionLimit.band)
                        : undefined
                    }
                    usageURL={pathCreator.billingUsage({
                      dimension: 'execution',
                    })}
                  />
                )}
                {runs?.isVisible &&
                  !legacyNoRunsPlan &&
                  !isCurrentHobbyPlan && (
                    <LimitBar
                      data={runs}
                      className="my-4"
                      usageURL={pathCreator.billingUsage({ dimension: 'run' })}
                    />
                  )}
                {steps?.isVisible && !isCurrentHobbyPlan && (
                  <LimitBar
                    data={steps}
                    className="mb-6"
                    usageURL={pathCreator.billingUsage({ dimension: 'step' })}
                  />
                )}
              </>
            )}
            <EntitlementListItem
              planName={currentPlan.name}
              title="Concurrency"
              description="Maximum number of concurrently executing steps"
              tooltipContent="Functions actively sleeping and waiting for events are not counted"
              entitlement={{
                currentValue: entitlements.concurrency.limit,
                displayValue: `${entitlements.concurrency.limit} concurrent steps`,
              }}
              addon={addons.concurrency}
              onChange={refetch}
              canEdit={canManageBilling}
            />
            <EntitlementListItem
              planName={currentPlan.name}
              title="Users"
              description="Maximum number of users on the account"
              entitlement={{
                currentValue: entitlements.userCount.limit,
                displayValue: `${entitlements.usage.userCount} of ${entitlements.userCount.limit} maximum users`,
              }}
              addon={addons.userCount}
              onChange={refetch}
              canEdit={canManageBilling}
            />
            <ClientFeatureFlag
              flag="advanced-observability"
              defaultValue={false}
            >
              <EntitlementListItem
                increaseInHigherPlan={true}
                planName={currentPlan.name}
                title="Log retention"
                description="View and search function run traces and metrics"
                entitlement={{
                  currentValue: addons.advancedObservability.purchased,
                  displayValue: `${entitlements.history.limit} day${
                    entitlements.history.limit === 1 ? '' : 's'
                  }`,
                }}
                addon={advancedObservabilityAddon}
                onChange={refetch}
                canEdit={canManageBilling}
              />
            </ClientFeatureFlag>
            <EntitlementListItem
              increaseInHigherPlan={true}
              planName={currentPlan.name}
              title="Metrics granularity"
              description="Granularity of exported metrics data points"
              entitlement={{
                currentValue: addons.advancedObservability.purchased,
                displayValue: `${
                  entitlements.metricsExportGranularity.limit / 60
                } minute${
                  entitlements.metricsExportGranularity.limit / 60 === 1
                    ? ''
                    : 's'
                }`,
              }}
              addon={advancedObservabilityAddon}
              onChange={refetch}
              canEdit={canManageBilling}
            />
            <EntitlementListItem
              increaseInHigherPlan={true}
              planName={currentPlan.name}
              title="Metrics freshness"
              description="How recent exported metrics data is"
              entitlement={{
                currentValue: addons.advancedObservability.purchased,
                displayValue: `${
                  entitlements.metricsExportFreshness.limit / 60
                } minute${
                  entitlements.metricsExportFreshness.limit / 60 === 1
                    ? ''
                    : 's'
                }`,
              }}
              addon={advancedObservabilityAddon}
              onChange={refetch}
              canEdit={canManageBilling}
            />
            <ClientFeatureFlag
              flag="dedicated-slack-channel"
              defaultValue={false}
            >
              <EntitlementListItem
                increaseInHigherPlan={false}
                planName={currentPlan.name}
                title="Dedicated Slack Channel"
                description="Dedicated Slack channel for support"
                entitlement={{
                  currentValue: entitlements.slackChannel.enabled,
                  displayValue: entitlements.slackChannel.enabled
                    ? 'Enabled'
                    : 'Not enabled',
                }}
                addon={{
                  ...addons.slackChannel,
                  baseValue: 0,
                  purchased: addons.slackChannel.purchaseCount > 0,
                }}
                onChange={refetch}
                canEdit={canManageBilling}
              />
            </ClientFeatureFlag>
            <EntitlementListItem
              planName={currentPlan.name}
              title="Connect Workers"
              description="Maximum number of connect workers"
              entitlement={{
                currentValue: entitlements.connectWorkerConnections.limit,
                displayValue: `${entitlements.connectWorkerConnections.limit} connections`,
              }}
              addon={addons.connectWorkers}
              onChange={refetch}
              canEdit={canManageBilling}
            />
            <EntitlementListItem
              increaseInHigherPlan={false}
              planName={currentPlan.name}
              title="HIPAA"
              description="Sign BAAs for healthcare services"
              entitlement={{
                currentValue: entitlements.hipaa.enabled,
                displayValue: entitlements.hipaa.enabled
                  ? 'Enabled'
                  : 'Not enabled',
              }}
              canEdit={canManageBilling}
            />
            <EntitlementListItem
              planName={currentPlan.name}
              title="Event size"
              description="The maximum size for a single event"
              entitlement={{
                currentValue: entitlements.eventSize.limit,
                displayValue: kbyteDisplayValue(entitlements.eventSize.limit),
              }}
              canEdit={canManageBilling}
            />
            <div className="flex flex-col items-center gap-2 pt-6">
              <p className="text-muted text-xs">Custom needs?</p>
              <Button
                appearance="outlined"
                label="Chat with a product expert"
                href={pathCreator.support({ ref: 'app-billing-overview' })}
              />
            </div>
          </Card.Content>
        </Card>
        <div className="col-span-1">
          <Card className="mb-4">
            <Card.Content>
              <p className="text-muted mb-1">Next subscription payment</p>
              <p className="text-basis text-lg">
                {nextInvoiceAmount}
                {overageAllowed && (
                  <span className="text-tertiary-moderate">*</span>
                )}
              </p>
              {nextInvoiceDate && (
                <>
                  <p className="text-subtle mb-1 mt-4 text-xs font-medium">
                    Payment due date
                  </p>
                  <p className="text-basis text-sm">{nextInvoiceDate}</p>
                </>
              )}
              {overageAllowed && (
                <p className="text-subtle mt-4 text-xs italic">
                  <span className="text-tertiary-moderate">*</span>Base plan
                  cost. Additional usage calculated at the start of the next
                  billing cycle.
                </p>
              )}
            </Card.Content>
          </Card>
          <BillingInformation
            billingEmail={billing.billingEmail}
            accountName={billing.name}
            canManageBilling={canManageBilling}
          />
          <PaymentMethod
            paymentMethod={paymentMethod}
            canManageBilling={canManageBilling}
          />
        </div>
      </div>
    </>
  );
}
