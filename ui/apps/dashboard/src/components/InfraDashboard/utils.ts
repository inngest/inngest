import type {
  GetFunctionsQuery,
  GetFunctionsUsageQuery,
  MetricsData,
  TimeSeriesPoint,
} from '@/gql/graphql';
import type { SelfServePlan } from '@/components/Billing/Plans/utils';
import { concurrencyLimitReachedBySlot } from '@/components/Functions/concurrency';
import type { Function as FunctionRow } from '@inngest/components/types/function';
import type { InfraPlan, InfraPlanSku, InfraTierId } from './placeholderData';

export type DashboardKpi = {
  label: string;
  value: string;
  delta?: string;
  progress?: number;
};

export type TopFunctionRow = FunctionRow;

type WorkflowUsage =
  GetFunctionsUsageQuery['workspace']['workflows']['data'][number];

type WorkflowSummary =
  GetFunctionsQuery['workspace']['workflows']['data'][number];

// Keep this aligned with the Cloud executor's burst concurrency allowance.
const BURST_CONCURRENCY_MULTIPLIER = 3;

export function formatCompactNumber(value: number): string {
  if (!Number.isFinite(value)) {
    return '0';
  }

  return new Intl.NumberFormat(undefined, {
    maximumFractionDigits: value >= 1_000_000 ? 1 : 0,
    notation: value >= 10_000 ? 'compact' : 'standard',
  }).format(value);
}

export function boundCurrentConcurrency(
  currentConcurrency: number,
  accountConcurrencyLimit: number,
  globalConcurrencyLimit: number,
): number {
  return Math.min(
    Math.max(currentConcurrency, 0),
    accountConcurrencyLimit * BURST_CONCURRENCY_MULTIPLIER,
    globalConcurrencyLimit,
  );
}

export function formatPercent(value: number): string {
  return `${Math.round(value)}%`;
}

export function formatDeltaPercent(value: number): string {
  return `${value > 0 ? '+' : ''}${value.toFixed(1)}%`;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return '0B';
  }

  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let value = bytes;
  let unitIndex = 0;

  while (value >= 1024 && unitIndex < units.length - 1) {
    value /= 1024;
    unitIndex += 1;
  }

  const formatted =
    value >= 100 || Number.isInteger(value)
      ? value.toFixed(0)
      : value.toFixed(1);
  return `${formatted}${units[unitIndex]}`;
}

export function formatCentsMonthly(
  amountCents: number | null | undefined,
): string {
  if (amountCents === null || amountCents === undefined) {
    return '';
  }

  return new Intl.NumberFormat('en-US', {
    currency: 'USD',
    maximumFractionDigits: 0,
    style: 'currency',
  }).format(amountCents / 100);
}

export type BillingPlanSource = {
  amount?: number | null;
  entitlements?: {
    concurrency?: { limit?: number | null } | null;
    events?: { limit?: number | null } | null;
    functionBacklogSize?: { limit?: number | null } | null;
  } | null;
  isFree?: boolean | null;
  isLegacy?: boolean | null;
  name?: string | null;
  slug?: string | null;
};

type AccountEntitlementsSource = {
  concurrency?: { limit?: number | null } | null;
  events?: { limit?: number | null } | null;
  functionBacklogSize?: { limit?: number | null } | null;
};

export type InfraConcurrencyAddonSource = {
  available?: boolean | null;
  baseValue?: number | null;
  maxValue?: number | null;
  name?: string | null;
  price?: number | null;
  purchaseCount?: number | null;
  quantityPer?: number | null;
};

export type InfraPlanCheckoutItem = {
  amount: number;
  name: string;
  planSlug: string;
  quantity: number;
};

export type InfraPlanAddonUpdate = {
  addonName: string;
  addonQuantity: number;
  estimatedMonthlyAddonCost: number;
  isIncrease: boolean;
  targetConcurrency: number;
  targetMonthlyAmountCents: number;
  targetSku: InfraPlanSku;
};

export type InfraPlanBillingAction =
  | { type: 'current' }
  | {
      addonUpdate: InfraPlanAddonUpdate | null;
      item: InfraPlanCheckoutItem;
      type: 'cancel-to-free';
    }
  | {
      addonUpdate: InfraPlanAddonUpdate | null;
      item: InfraPlanCheckoutItem;
      type: 'upgrade-base-plan';
    }
  | (InfraPlanAddonUpdate & { type: 'update-concurrency-addon' })
  | { reason: string; type: 'unavailable' };

const INFRA_PLAN_BILLING_TARGETS: Record<
  InfraPlanSku,
  {
    basePlan: 'hobby' | 'pro';
    targetConcurrency: number;
  }
> = {
  'IN-XS': {
    basePlan: 'hobby',
    targetConcurrency: 5,
  },
  'IN-S': {
    basePlan: 'pro',
    targetConcurrency: 100,
  },
  'IN-M': {
    basePlan: 'pro',
    targetConcurrency: 250,
  },
  'IN-L': {
    basePlan: 'pro',
    targetConcurrency: 500,
  },
  'IN-XL': {
    basePlan: 'pro',
    targetConcurrency: 1_000,
  },
};

const CONCURRENCY_ADDON_NAME = 'concurrency';
const PRO_BASE_CONCURRENCY =
  INFRA_PLAN_BILLING_TARGETS['IN-S'].targetConcurrency;

function isUsableConcurrencyAddon(
  addon?: InfraConcurrencyAddonSource | null,
): boolean {
  return Boolean(
    addon?.name &&
      typeof addon.maxValue === 'number' &&
      typeof addon.price === 'number' &&
      typeof addon.quantityPer === 'number' &&
      addon.quantityPer > 0,
  );
}

export function pickInfraConcurrencyAddon({
  accountAddon,
  planAddon,
}: {
  accountAddon?: InfraConcurrencyAddonSource | null;
  planAddon?: InfraConcurrencyAddonSource | null;
}): InfraConcurrencyAddonSource | null | undefined {
  if (isUsableConcurrencyAddon(accountAddon)) {
    return accountAddon;
  }

  if (isUsableConcurrencyAddon(planAddon)) {
    return planAddon;
  }

  return accountAddon ?? planAddon;
}

function isFreeBillingPlan(plan?: BillingPlanSource | null): boolean {
  return Boolean(plan?.isFree);
}

function isMappedInfraBillingPlan(plan?: BillingPlanSource | null): boolean {
  return Boolean(
    plan?.isFree || (!plan?.isLegacy && plan?.name?.toLowerCase() === 'pro'),
  );
}

function buildCheckoutItem(plan: SelfServePlan): InfraPlanCheckoutItem {
  return {
    amount: plan.amount,
    name: plan.name,
    planSlug: plan.slug,
    quantity: 1,
  };
}

function getTargetMonthlyAmountCents({
  basePlan,
  targetSku,
}: {
  basePlan: SelfServePlan;
  targetSku: InfraPlanSku;
}): number | null {
  const target = INFRA_PLAN_BILLING_TARGETS[targetSku];

  // Return amounts for IN-XS and IN-S.
  if (
    target.basePlan === 'hobby' ||
    target.targetConcurrency <= PRO_BASE_CONCURRENCY
  ) {
    return basePlan.amount;
  }

  const concurrencyAddon = basePlan.addons?.concurrency;
  if (
    !concurrencyAddon?.available ||
    concurrencyAddon.baseValue == null ||
    concurrencyAddon.price == null ||
    concurrencyAddon.quantityPer <= 0 ||
    target.targetConcurrency > concurrencyAddon.maxValue
  ) {
    return null;
  }

  // Compute the amount for IN-M, IN-L, and IN-XL.
  const concurrencyDiff = target.targetConcurrency - concurrencyAddon.baseValue;
  const concurrencyAddonQuantity = Math.max(
    0,
    Math.ceil(concurrencyDiff / concurrencyAddon.quantityPer),
  );

  return basePlan.amount + concurrencyAddonQuantity * concurrencyAddon.price;
}

function buildAddonUpdate({
  addon,
  currentConcurrencyLimit,
  targetConcurrency,
  targetMonthlyAmountCents,
  targetSku,
}: {
  addon?: InfraConcurrencyAddonSource | null;
  currentConcurrencyLimit?: number | null;
  targetConcurrency: number;
  targetMonthlyAmountCents: number;
  targetSku: InfraPlanSku;
}): InfraPlanAddonUpdate | { reason: string; type: 'unavailable' } {
  if (!addon) {
    return {
      reason: 'Concurrency add-on metadata is unavailable.',
      type: 'unavailable',
    };
  }

  if (!addon.name) {
    return {
      reason: 'Concurrency add-on name is missing.',
      type: 'unavailable',
    };
  }

  if (typeof addon.price !== 'number') {
    return {
      reason: 'Concurrency add-on price is missing.',
      type: 'unavailable',
    };
  }

  if (typeof addon.baseValue !== 'number') {
    return {
      reason: 'Concurrency add-on base value is missing.',
      type: 'unavailable',
    };
  }

  if (typeof addon.quantityPer !== 'number' || addon.quantityPer <= 0) {
    return {
      reason: 'Concurrency add-on sizing is unavailable.',
      type: 'unavailable',
    };
  }

  if (
    typeof addon.maxValue === 'number' &&
    targetConcurrency > addon.maxValue
  ) {
    return {
      reason: 'Selected concurrency is above the add-on maximum.',
      type: 'unavailable',
    };
  }

  const addonQuantity = Math.max(
    0,
    Math.ceil((targetConcurrency - addon.baseValue) / addon.quantityPer),
  );

  return {
    addonName: addon.name,
    addonQuantity,
    estimatedMonthlyAddonCost: addonQuantity * addon.price,
    isIncrease:
      typeof currentConcurrencyLimit !== 'number' ||
      targetConcurrency > currentConcurrencyLimit,
    targetConcurrency,
    targetMonthlyAmountCents,
    targetSku,
  };
}

function buildAddonRemoval({
  addon,
  currentConcurrencyLimit,
  targetConcurrency,
  targetMonthlyAmountCents,
  targetSku,
}: {
  addon?: InfraConcurrencyAddonSource | null;
  currentConcurrencyLimit?: number | null;
  targetConcurrency: number;
  targetMonthlyAmountCents: number;
  targetSku: InfraPlanSku;
}): InfraPlanAddonUpdate | null {
  if (
    typeof currentConcurrencyLimit !== 'number' ||
    (currentConcurrencyLimit <= PRO_BASE_CONCURRENCY &&
      (addon?.purchaseCount ?? 0) <= 0)
  ) {
    return null;
  }

  return {
    addonName: addon?.name ?? CONCURRENCY_ADDON_NAME,
    addonQuantity: 0,
    estimatedMonthlyAddonCost: 0,
    isIncrease: false,
    targetConcurrency,
    targetMonthlyAmountCents,
    targetSku,
  };
}

export function getInfraPlanBillingAction({
  concurrencyAddon,
  currentConcurrencyLimit,
  currentPlan,
  currentPlanSku,
  hobbyPlan,
  proPlan,
  targetSku,
}: {
  concurrencyAddon?: InfraConcurrencyAddonSource | null;
  currentConcurrencyLimit?: number | null;
  currentPlan?: BillingPlanSource | null;
  currentPlanSku: InfraPlanSku;
  hobbyPlan?: SelfServePlan | null;
  proPlan?: SelfServePlan | null;
  targetSku: InfraPlanSku;
}): InfraPlanBillingAction {
  if (!currentPlan) {
    return { reason: 'Billing plan is still loading.', type: 'unavailable' };
  }

  const target = INFRA_PLAN_BILLING_TARGETS[targetSku];
  const basePlan = target.basePlan === 'hobby' ? hobbyPlan : proPlan;
  if (!basePlan) {
    return {
      reason: `${
        target.basePlan === 'hobby' ? 'Hobby' : 'Pro'
      } plan is unavailable.`,
      type: 'unavailable',
    };
  }

  const currentIsMappedInfraPlan =
    currentPlan.slug === hobbyPlan?.slug || currentPlan.slug === proPlan?.slug;
  if (currentIsMappedInfraPlan && targetSku === currentPlanSku) {
    return { type: 'current' };
  }

  const targetMonthlyAmountCents = getTargetMonthlyAmountCents({
    basePlan,
    targetSku,
  });
  if (targetMonthlyAmountCents === null) {
    return {
      reason: 'Concurrency add-on pricing is unavailable.',
      type: 'unavailable',
    };
  }
  const currentIsFree = isFreeBillingPlan(currentPlan);

  if (target.basePlan === 'hobby') {
    return currentPlan.slug === basePlan.slug
      ? { type: 'current' }
      : {
          addonUpdate: buildAddonRemoval({
            addon: concurrencyAddon,
            currentConcurrencyLimit,
            targetConcurrency: target.targetConcurrency,
            targetMonthlyAmountCents,
            targetSku,
          }),
          item: buildCheckoutItem(basePlan),
          type: 'cancel-to-free',
        };
  }

  if (target.targetConcurrency <= PRO_BASE_CONCURRENCY) {
    if (currentIsFree || currentPlan?.slug !== basePlan.slug) {
      return {
        addonUpdate: null,
        item: buildCheckoutItem(basePlan),
        type: 'upgrade-base-plan',
      };
    }

    return {
      addonName: concurrencyAddon?.name ?? CONCURRENCY_ADDON_NAME,
      addonQuantity: 0,
      estimatedMonthlyAddonCost: 0,
      isIncrease:
        typeof currentConcurrencyLimit !== 'number' ||
        target.targetConcurrency > currentConcurrencyLimit,
      targetConcurrency: target.targetConcurrency,
      targetMonthlyAmountCents,
      targetSku,
      type: 'update-concurrency-addon',
    };
  }

  const addonUpdate = buildAddonUpdate({
    addon: basePlan.addons?.concurrency,
    currentConcurrencyLimit,
    targetConcurrency: target.targetConcurrency,
    targetMonthlyAmountCents,
    targetSku,
  });

  if ('type' in addonUpdate) {
    return addonUpdate;
  }

  if (currentIsFree || currentPlan?.slug !== basePlan.slug) {
    return {
      addonUpdate: addonUpdate.addonQuantity > 0 ? addonUpdate : null,
      item: buildCheckoutItem(basePlan),
      type: 'upgrade-base-plan',
    };
  }

  return {
    ...addonUpdate,
    type: 'update-concurrency-addon',
  };
}

export function inferInfraPlanSku({
  concurrencyLimit,
  defaultSku,
  plan,
  plans,
}: {
  concurrencyLimit?: number | null;
  defaultSku: InfraPlanSku;
  plan?: BillingPlanSource | null;
  plans: InfraPlan[];
}): InfraPlanSku {
  if (typeof concurrencyLimit === 'number') {
    const sortedPlans = [...plans].sort(
      (a, b) => a.execConcurrencyLimit - b.execConcurrencyLimit,
    );
    const flooredPlan = sortedPlans.reduce<InfraPlan | undefined>(
      (best, candidate) =>
        candidate.execConcurrencyLimit <= concurrencyLimit ? candidate : best,
      undefined,
    );

    return flooredPlan?.sku ?? sortedPlans[0]?.sku ?? defaultSku;
  }

  const planKey = `${plan?.slug ?? ''} ${plan?.name ?? ''}`.toLowerCase();

  if (plan?.isFree || planKey.match(/\b(hobby|free|in-xs|xs)\b/)) {
    return 'IN-XS';
  }

  if (planKey.match(/\b(pro|basic|in-s)\b/)) {
    return 'IN-S';
  }

  if (planKey.match(/\b(enterprise|in-xl|xl)\b/)) {
    return 'IN-XL';
  }

  return defaultSku;
}

export function getCurrentInfraTierId(planSku: InfraPlanSku): InfraTierId {
  return planSku === 'IN-XS' ? 'free' : 'shared';
}

export function isEnterprisePlanName(planName?: string | null): boolean {
  return planName?.toLowerCase().includes('enterprise') ?? false;
}

function applySelfServePlanPricesToInfraPlans({
  hobbyPlan,
  plans,
  proPlan,
}: {
  hobbyPlan?: SelfServePlan | null;
  plans: InfraPlan[];
  proPlan?: SelfServePlan | null;
}): InfraPlan[] {
  return plans.map((plan) => {
    const target = INFRA_PLAN_BILLING_TARGETS[plan.sku];
    const basePlan = target.basePlan === 'hobby' ? hobbyPlan : proPlan;
    if (!basePlan) {
      return plan;
    }

    const amount = getTargetMonthlyAmountCents({
      basePlan,
      targetSku: plan.sku,
    });

    return amount === null
      ? plan
      : { ...plan, priceMonthly: formatCentsMonthly(amount) };
  });
}

function hasEntitlementLimit(
  entitlement?: { limit?: number | null } | null,
): boolean {
  return typeof entitlement?.limit === 'number' || entitlement?.limit === null;
}

function pickEffectiveEntitlementLimit({
  accountEntitlement,
  planEntitlement,
}: {
  accountEntitlement?: { limit?: number | null } | null;
  planEntitlement?: { limit?: number | null } | null;
}): number | null | undefined {
  if (hasEntitlementLimit(accountEntitlement)) {
    return accountEntitlement?.limit ?? null;
  }

  if (hasEntitlementLimit(planEntitlement)) {
    return planEntitlement?.limit ?? null;
  }

  return undefined;
}

function formatEventLimit(
  limit: number | null | undefined,
  fallback: InfraPlan,
) {
  if (limit === undefined) {
    return {
      label: fallback.eventStream,
      limit: fallback.eventStreamLimit,
    };
  }

  if (limit === null) {
    return {
      label: 'Unlimited events/mo',
      limit,
    };
  }

  return {
    label: `${formatCompactNumber(limit)} events/mo`,
    limit,
  };
}

function formatQueueDepthLimit(
  limit: number | null | undefined,
  fallback: InfraPlan,
) {
  if (limit === undefined) {
    return {
      label: fallback.queueDepth,
      limit: fallback.queueDepthLimit,
    };
  }

  if (limit === null) {
    return {
      label: 'Unlimited',
      limit,
    };
  }

  return {
    label: formatCompactNumber(limit),
    limit,
  };
}

export function mergeBillingPlanIntoInfraPlans({
  accountEntitlements,
  defaultSku,
  hobbyPlan,
  plan,
  plans,
  proPlan,
}: {
  accountEntitlements?: AccountEntitlementsSource | null;
  defaultSku: InfraPlanSku;
  hobbyPlan?: SelfServePlan | null;
  plan?: BillingPlanSource | null;
  plans: InfraPlan[];
  proPlan?: SelfServePlan | null;
}): {
  currentPlan: InfraPlan;
  currentPlanSku: InfraPlanSku;
  plans: InfraPlan[];
} {
  const pricedPlans = applySelfServePlanPricesToInfraPlans({
    hobbyPlan,
    plans,
    proPlan,
  });
  const concurrencyLimit =
    accountEntitlements?.concurrency?.limit ??
    plan?.entitlements?.concurrency?.limit ??
    null;
  const isEnterprisePlan = isEnterprisePlanName(plan?.name);
  const currentPlanSku = isEnterprisePlan
    ? 'IN-XL'
    : inferInfraPlanSku({
        concurrencyLimit,
        defaultSku,
        plan,
        plans: pricedPlans,
      });
  const fallbackPlan =
    pricedPlans.find((candidate) => candidate.sku === currentPlanSku) ??
    pricedPlans[0];
  const hasLiveEntitlements = typeof concurrencyLimit === 'number';
  const hasMappedBillingPlan = isMappedInfraBillingPlan(plan);

  if (!plan && !hasLiveEntitlements) {
    const currentFallbackPlan = { ...fallbackPlan, isCurrent: true };

    return {
      currentPlan: currentFallbackPlan,
      currentPlanSku: fallbackPlan.sku,
      plans: pricedPlans.map((candidate) =>
        candidate.sku === currentFallbackPlan.sku
          ? currentFallbackPlan
          : { ...candidate, isCurrent: false },
      ),
    };
  }

  if (isEnterprisePlan) {
    const eventLimit = formatEventLimit(
      pickEffectiveEntitlementLimit({
        accountEntitlement: accountEntitlements?.events,
        planEntitlement: plan?.entitlements?.events,
      }),
      fallbackPlan,
    );
    const queueDepthLimit = formatQueueDepthLimit(
      pickEffectiveEntitlementLimit({
        accountEntitlement: accountEntitlements?.functionBacklogSize,
        planEntitlement: plan?.entitlements?.functionBacklogSize,
      }),
      fallbackPlan,
    );
    const currentPlan: InfraPlan = {
      ...fallbackPlan,
      displaySku: 'ENTERPRISE',
      eventStream: eventLimit.label,
      eventStreamLimit: eventLimit.limit,
      eventStreamUnit: 'events',
      execConcurrency:
        typeof concurrencyLimit === 'number'
          ? formatCompactNumber(concurrencyLimit)
          : fallbackPlan.execConcurrency,
      execConcurrencyLimit:
        typeof concurrencyLimit === 'number'
          ? concurrencyLimit
          : fallbackPlan.execConcurrencyLimit,
      isCurrent: true,
      priceMonthly: 'Current plan',
      queueDepth: queueDepthLimit.label,
      queueDepthLimit: queueDepthLimit.limit,
    };

    return {
      currentPlan,
      currentPlanSku,
      plans: pricedPlans.map((candidate) => ({
        ...candidate,
        isCurrent: false,
      })),
    };
  }

  const currentPlan: InfraPlan = {
    ...fallbackPlan,
    execConcurrency:
      typeof concurrencyLimit === 'number'
        ? formatCompactNumber(concurrencyLimit)
        : fallbackPlan.execConcurrency,
    execConcurrencyLimit:
      typeof concurrencyLimit === 'number'
        ? concurrencyLimit
        : fallbackPlan.execConcurrencyLimit,
    isCurrent: hasMappedBillingPlan,
    priceMonthly: formatCentsMonthly(plan?.amount) || fallbackPlan.priceMonthly,
  };

  return {
    currentPlan,
    currentPlanSku,
    plans: pricedPlans.map((candidate) =>
      hasMappedBillingPlan && candidate.sku === currentPlanSku
        ? currentPlan
        : { ...candidate, isCurrent: false },
    ),
  };
}

export function daysUntil(
  dateString?: string | null,
  now = new Date(),
): number | null {
  if (!dateString) {
    return null;
  }

  const date = new Date(dateString);
  if (Number.isNaN(date.valueOf())) {
    return null;
  }

  const diffMs = date.valueOf() - now.valueOf();
  return Math.max(0, Math.ceil(diffMs / 86_400_000));
}

export function utcEndOfMonth(now = new Date()): Date {
  return new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth() + 1, 0, 23, 59, 59, 999),
  );
}

export function billingCycleDaysRemaining(now = new Date()): number {
  return daysUntil(utcEndOfMonth(now).toISOString(), now) ?? 0;
}

export function getUtcMonthToDateRange(now = new Date()) {
  return {
    from: new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1)),
    month: now.getUTCMonth() + 1,
    until: now,
    year: now.getUTCFullYear(),
  };
}

export function sumMetricValues(
  metrics: Array<{ data: Array<Pick<MetricsData, 'value'>> }> | undefined,
): number {
  return (
    metrics?.reduce((total, metric) => {
      return total + sumDataValues(metric.data);
    }, 0) ?? 0
  );
}

export function latestMetricTotal(
  metrics: Array<{ data: Array<Pick<MetricsData, 'value'>> }> | undefined,
): number {
  return (
    metrics?.reduce((total, metric) => {
      return total + (metric.data.at(-1)?.value ?? 0);
    }, 0) ?? 0
  );
}

export function latestBucketMetricTotal(
  metrics:
    | Array<{ data: Array<Pick<MetricsData, 'bucket' | 'value'>> }>
    | undefined,
): number {
  const latestBucket = metrics?.reduce<string | undefined>((latest, metric) => {
    return metric.data.reduce<string | undefined>((innerLatest, point) => {
      if (!innerLatest || Date.parse(point.bucket) > Date.parse(innerLatest)) {
        return point.bucket;
      }

      return innerLatest;
    }, latest);
  }, undefined);

  if (!metrics || !latestBucket) {
    return 0;
  }

  return metrics.reduce((total, metric) => {
    return (
      total +
      metric.data.reduce((metricTotal, point) => {
        return point.bucket === latestBucket
          ? metricTotal + (point.value ?? 0)
          : metricTotal;
      }, 0)
    );
  }, 0);
}

export function sumTimeSeriesValues(
  series: Array<{ data: Array<Pick<TimeSeriesPoint, 'value'>> }> | undefined,
): number {
  return (
    series?.reduce((total, item) => {
      return (
        total +
        item.data.reduce((itemTotal, point) => {
          return itemTotal + (point.value ?? 0);
        }, 0)
      );
    }, 0) ?? 0
  );
}

export function sumDataValues(
  data: Array<Pick<MetricsData, 'value'>> | undefined,
): number {
  return data?.reduce((total, point) => total + (point.value ?? 0), 0) ?? 0;
}

export function calculateUsageShare(value: number, total: number): number {
  if (!total) {
    return 0;
  }

  return Math.round((value / total) * 1000) / 10;
}

export function buildTopFunctionRows({
  concurrency,
  functions,
  limit = 50,
  usage,
}: {
  concurrency?: Array<{
    id: string;
    data: Array<Pick<MetricsData, 'bucket' | 'value'>>;
  }>;
  functions?: WorkflowSummary[] | undefined;
  limit?: number;
  usage: WorkflowUsage[] | undefined;
}): TopFunctionRow[] {
  const summariesBySlug = new Map(
    functions?.map((fn) => [fn.slug, fn] as const) ?? [],
  );
  const concurrencyByFunction = new Map(
    concurrency?.map((metric) => [metric.id, metric.data] as const) ?? [],
  );

  return (
    usage
      ?.filter((fn) => fn.dailyStarts.total > 0)
      ?.map((fn) => {
        const summary = summariesBySlug.get(fn.slug) ?? fn;
        const dailyFailureCount = fn.dailyFailures.total;
        const dailyFinishedCount =
          fn.dailyCompleted.total + fn.dailyCancelled.total + dailyFailureCount;
        const failureRate = dailyFinishedCount
          ? Math.round((dailyFailureCount / dailyFinishedCount) * 10000) / 100
          : 0;
        const concurrencyLimitReached = concurrencyLimitReachedBySlot(
          fn.dailyStarts.data,
          concurrencyByFunction.get(summary.id),
        );

        return {
          app: summary?.app
            ? {
                externalID: summary.app.externalID,
                name: summary.app.name,
              }
            : undefined,
          failureRate,
          id: summary?.id ?? fn.id,
          isArchived: summary?.isArchived,
          isPaused: summary?.isPaused,
          isDraining: summary?.isDraining,
          name: summary?.name ?? fn.slug,
          slug: fn.slug,
          triggers:
            summary?.triggers.map((trigger) => ({
              type: trigger.type as TopFunctionRow['triggers'][number]['type'],
              value: trigger.value,
            })) ?? [],
          usage: {
            dailyVolumeSlots: fn.dailyStarts.data.map((usageSlot, index) => ({
              concurrencyLimitReached: concurrencyLimitReached[index] ?? false,
              failureCount: fn.dailyFailures.data[index]?.count ?? 0,
              startCount: usageSlot.count,
            })),
            totalVolume: fn.dailyStarts.total,
          },
        };
      })
      .sort((a, b) => (b.usage?.totalVolume ?? 0) - (a.usage?.totalVolume ?? 0))
      .slice(0, limit) ?? []
  );
}
