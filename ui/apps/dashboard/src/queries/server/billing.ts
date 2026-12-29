import { getBooleanFlag } from '@/components/FeatureFlags/ServerFeatureFlag';
import { graphql } from '@/gql';
import {
  BillingModel,
  type GetBillingModelQuery,
  type EntitlementUsageQuery,
  type EntitlementUsageWithMetricsQuery,
  EntitlementUsageWithMetricsDocument,
  type GetBillingDetailsQuery,
  type GetCurrentPlanQuery,
  type GetPlansQuery,
  type GetPlatformAddonsQuery,
  type GetUpcomingInvoiceQuery,
} from '@/gql/graphql';
import graphqlAPI from '@/queries/graphqlAPI';
import { createServerFn } from '@tanstack/react-start';

//
// Transform billingPeriod from unknown to string to satisfy createServerFn serialization
// billingPeriod is actually a string (e.g., "month", "year") but GraphQL types it as unknown
type TransformBillingPeriod<T> = T extends { plan: infer P | null }
  ? Omit<T, 'plan'> & {
      plan: P extends { billingPeriod: unknown }
        ? Omit<P, 'billingPeriod'> & { billingPeriod: string }
        : P;
    }
  : T;

type TransformPlanBillingPeriod<T> = T extends { billingPeriod: unknown }
  ? Omit<T, 'billingPeriod'> & { billingPeriod: string }
  : T;

export const entitlementUsageDocument = graphql(`
  query EntitlementUsage {
    account {
      id
      addons {
        concurrency {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
        userCount {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
        advancedObservability {
          available
          name
          price
          purchased
          entitlements {
            history {
              limit
            }
            metricsExportFreshness {
              limit
            }
            metricsExportGranularity {
              limit
            }
          }
        }
        slackChannel {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
        connectWorkers {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
      }
      entitlements: ents {
        # Disable entitlements here as it queries the usage table as well - see monorepo for now
        #executions {
        # DISABLE USAGE FOR NOW - SEE EXE-1011
        #usage
        #  limit
        #  overageAllowed
        #}
        runCount {
          #usage
          limit
          overageAllowed
        }
        stepCount {
          #usage
          limit
          overageAllowed
        }
        concurrency {
          #usage
          limit
        }
        eventSize {
          limit
        }
        history {
          limit
        }
        userCount {
          limit
        }
        usage {
          userCount
        }
        hipaa {
          enabled
        }
        metricsExport {
          enabled
        }
        metricsExportFreshness {
          limit
        }
        metricsExportGranularity {
          limit
        }
        slackChannel {
          enabled
        }
        connectWorkerConnections {
          limit
        }
      }
      plan {
        name
      }
    }
  }
`);

export const entitlementUsageWithMetricsDocument = graphql(`
  query EntitlementUsageWithMetrics {
    account {
      id
      addons {
        concurrency {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
        userCount {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
        advancedObservability {
          available
          name
          price
          purchased
          entitlements {
            history {
              limit
            }
            metricsExportFreshness {
              limit
            }
            metricsExportGranularity {
              limit
            }
          }
        }
        slackChannel {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
        connectWorkers {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
      }
      entitlements: ents {
        executions {
          limit
          overageAllowed
        }
        runCount {
          limit
          overageAllowed
        }
        stepCount {
          limit
          overageAllowed
        }
        concurrency {
          limit
        }
        eventSize {
          limit
        }
        history {
          limit
        }
        userCount {
          limit
        }
        usage {
          concurrency
          executions
          runCount
          stepCount
          userCount
        }
        hipaa {
          enabled
        }
        metricsExport {
          enabled
        }
        metricsExportFreshness {
          limit
        }
        metricsExportGranularity {
          limit
        }
        slackChannel {
          enabled
        }
        connectWorkerConnections {
          limit
        }
      }
      plan {
        name
      }
    }
  }
`);

export const entitlementUsage = createServerFn({
  method: 'GET',
}).handler(async () => {
  try {
    // Check feature flag to determine which query to use
    const usageMetricsCacheEnabled = await getBooleanFlag(
      'usage-metrics-db-cache',
      {
        defaultValue: false,
      },
    );

    let res;
    if (usageMetricsCacheEnabled) {
      // Use the query with cached usage metrics
      res = await graphqlAPI.request<EntitlementUsageWithMetricsQuery>(
        EntitlementUsageWithMetricsDocument,
      );
    } else {
      // Use the existing query without usage fields
      res = await graphqlAPI.request<EntitlementUsageQuery>(
        entitlementUsageDocument,
      );
    }

    // TODO: Replace this with a proper programmatic check. Relying on the plan
    // name is fragile.
    const isCustomPlan = (res.account.plan?.name ?? '')
      .toLowerCase()
      .includes('enterprise');

    return {
      ...res.account,
      isCustomPlan,
    };
  } catch (error) {
    console.error('Error fetching entitlement usage:', error);
    throw new Error('Failed to fetch entitlement usage');
  }
});

export const currentPlanDocument = graphql(`
  query GetCurrentPlan {
    account {
      plan {
        id
        slug
        isLegacy
        isFree
        name
        amount
        billingPeriod
        billingModel
        entitlements: ents {
          concurrency {
            limit
          }
          events {
            limit
          }
          eventSize {
            limit
          }
          functionBacklogSize {
            limit
          }
          history {
            limit
          }
          runCount {
            limit
          }
          stepCount {
            limit
          }
          userCount {
            limit
          }
        }
        addons {
          concurrency {
            available
            baseValue
            maxValue
            name
            price
            purchaseCount
            quantityPer
          }
          userCount {
            available
            price
            purchaseCount
            quantityPer
          }
          slackChannel {
            available
            price
            purchaseCount
            quantityPer
          }
          connectWorkers {
            available
            price
            purchaseCount
            quantityPer
          }
        }
      }
      entitlements: ents {
        concurrency {
          limit
        }
        events {
          limit
        }
        functionBacklogSize {
          limit
        }
      }
      addons {
        concurrency {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
      }
      paymentMethods {
        default
      }
      subscription {
        nextInvoiceDate
        currentPeriodStart
        currentPeriodEnd
        upcomingPlanChange {
          effectiveAt
          plan {
            amount
            billingModel
          }
        }
      }
    }
  }
`);

export const currentPlan = createServerFn({
  method: 'GET',
}).handler(
  async (): Promise<TransformBillingPeriod<GetCurrentPlanQuery['account']>> => {
    const res = await graphqlAPI.request<GetCurrentPlanQuery>(
      currentPlanDocument,
    );
    return {
      ...res.account,
      plan: res.account.plan
        ? {
            ...res.account.plan,
            billingPeriod: res.account.plan.billingPeriod as string,
          }
        : null,
    } as TransformBillingPeriod<GetCurrentPlanQuery['account']>;
  },
);

const billingModelDocument = graphql(`
  query GetBillingModel {
    account {
      plan {
        billingModel
      }
    }
  }
`);

// billingModel picks the billing pages to show: CREDITS gets the credits
// billing pages; everything else, including accounts without a plan, gets the
// existing ones.
export const billingModel = createServerFn({
  method: 'GET',
}).handler(async (): Promise<BillingModel> => {
  const res = await graphqlAPI.request<GetBillingModelQuery>(
    billingModelDocument,
  );
  return res.account.plan?.billingModel ?? BillingModel.Allowance;
});

const upcomingInvoiceDocument = graphql(`
  query GetUpcomingInvoice {
    account {
      upcomingInvoice {
        chargeAt
        taxCents
        balanceAppliedCents
        amountDueCents
        credits {
          kind
          amountCents
        }
        lines {
          kind
          name
          quantity
          unitAmountDecimal
          amountCents
        }
      }
    }
  }
`);

// upcomingInvoice is Stripe's preview of the next subscription invoice, or
// null for accounts without a Stripe subscription.
export const upcomingInvoice = createServerFn({
  method: 'GET',
}).handler(async () => {
  const res = await graphqlAPI.request<GetUpcomingInvoiceQuery>(
    upcomingInvoiceDocument,
  );
  return res.account.upcomingInvoice ?? null;
});

const platformAddonsDocument = graphql(`
  query GetPlatformAddons {
    account {
      platformAddons {
        kind
        included
        additional
        limit
        usage
        purchase {
          quantity
          increment
          maxQuantity
          unitAmountCents
          monthlyAmountCents
        }
      }
    }
  }
`);

export const platformAddons = createServerFn({
  method: 'GET',
}).handler(async () => {
  const res = await graphqlAPI.request<GetPlatformAddonsQuery>(
    platformAddonsDocument,
  );
  return res.account.platformAddons;
});

export const billingDetailsDocument = graphql(`
  query GetBillingDetails {
    account {
      billingEmail
      name
      paymentMethods {
        brand
        last4
        expMonth
        expYear
        createdAt
        default
      }
    }
  }
`);

export const billingDetails = createServerFn({
  method: 'GET',
}).handler(async () => {
  const res = await graphqlAPI.request<GetBillingDetailsQuery>(
    billingDetailsDocument,
  );
  return res.account;
});

export const plansDocument = graphql(`
  query GetPlans {
    plans {
      id
      slug
      isLegacy
      isFree
      name
      amount
      billingPeriod
      addons {
        concurrency {
          available
          baseValue
          maxValue
          name
          price
          purchaseCount
          quantityPer
        }
      }
      entitlements: ents {
        concurrency {
          limit
        }
        eventSize {
          limit
        }
        history {
          limit
        }
        executions {
          limit
        }
        runCount {
          limit
        }
        stepCount {
          limit
        }
      }
    }
  }
`);

export const plans = createServerFn({
  method: 'GET',
}).handler(
  async (): Promise<
    Array<TransformPlanBillingPeriod<GetPlansQuery['plans'][number]>>
  > => {
    try {
      const res = await graphqlAPI.request<GetPlansQuery>(plansDocument);
      return res.plans.map((plan) => ({
        ...plan,
        billingPeriod: plan.billingPeriod as string,
      }));
    } catch (error) {
      console.error('Error fetching plans:', error);
      throw new Error('Failed to fetch plans');
    }
  },
);
