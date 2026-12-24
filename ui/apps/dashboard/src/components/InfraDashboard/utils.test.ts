import { describe, expect, it } from 'vitest';

import { isMenuItemActive } from '@inngest/components/Menu/isMenuItemActive';

import {
  billingCycleDaysRemaining,
  boundCurrentConcurrency,
  buildTopFunctionRows,
  calculateUsageShare,
  daysUntil,
  formatBytes,
  formatCentsMonthly,
  formatCompactNumber,
  getCurrentInfraTierId,
  getInfraPlanBillingAction as getInfraPlanBillingActionImpl,
  getUtcMonthToDateRange,
  inferInfraPlanSku,
  isEnterprisePlanName,
  latestBucketMetricTotal,
  latestMetricTotal,
  mergeBillingPlanIntoInfraPlans,
  pickInfraConcurrencyAddon,
  sumMetricValues,
  sumTimeSeriesValues,
} from './utils';
import { INFRA_DASHBOARD_PLACEHOLDERS } from './placeholderData';

const concurrencyAddon = {
  available: true,
  baseValue: 100,
  maxValue: 1_000,
  name: 'concurrency',
  price: 2_500,
  purchaseCount: 0,
  quantityPer: 25,
};
const freePlan = {
  addons: {
    concurrency: {
      ...concurrencyAddon,
      available: false,
      baseValue: 5,
    },
  },
  amount: 0,
  billingPeriod: 'month',
  entitlements: {
    concurrency: { limit: 5 },
    eventSize: { limit: 256 },
    executions: { limit: 50_000 },
    history: { limit: 1 },
    runCount: { limit: null },
    stepCount: { limit: null },
  },
  id: 'hobby-plan',
  isFree: true,
  isLegacy: false,
  name: 'Hobby',
  slug: 'hobby-free-2025-08-08',
};
const proPlan = {
  addons: { concurrency: concurrencyAddon },
  amount: 9_900,
  billingPeriod: 'month',
  entitlements: {
    concurrency: { limit: 100 },
    eventSize: { limit: 3_072 },
    executions: { limit: 1_000_000 },
    history: { limit: 7 },
    runCount: { limit: null },
    stepCount: { limit: null },
  },
  id: 'pro-plan',
  isFree: false,
  isLegacy: false,
  name: 'Pro',
  slug: 'pro-2026-06-29',
};

describe('infra dashboard formatters', () => {
  it('formats compact numbers and bytes', () => {
    expect(formatCompactNumber(42_800_000)).toBe('42.8M');
    expect(formatCompactNumber(312)).toBe('312');
    expect(formatBytes(412 * 1024 ** 3)).toBe('412GiB');
    expect(formatBytes(1.4 * 1024 ** 4)).toBe('1.4TiB');
    expect(formatCentsMonthly(7_500)).toBe('$75');
  });

  it('calculates billing days remaining', () => {
    expect(
      daysUntil(
        '2026-06-15T00:00:00.000Z',
        new Date('2026-06-08T00:00:00.000Z'),
      ),
    ).toBe(7);
    expect(
      daysUntil('invalid', new Date('2026-06-08T00:00:00.000Z')),
    ).toBeNull();
  });

  it('uses UTC end of month for billing cycle days', () => {
    const now = new Date('2026-06-08T00:00:00.000Z');

    expect(billingCycleDaysRemaining(now)).toBe(23);
  });

  it('builds UTC month-to-date ranges for billing-backed totals', () => {
    const range = getUtcMonthToDateRange(new Date('2026-06-01T00:30:00.000Z'));

    expect(range.from.toISOString()).toBe('2026-06-01T00:00:00.000Z');
    expect(range.until.toISOString()).toBe('2026-06-01T00:30:00.000Z');
    expect(range.month).toBe(6);
    expect(range.year).toBe(2026);
  });

  it('detects enterprise plan names case-insensitively', () => {
    expect(isEnterprisePlanName('Enterprise')).toBe(true);
    expect(isEnterprisePlanName('Legacy ENTERPRISE Plus')).toBe(true);
    expect(isEnterprisePlanName('Pro')).toBe(false);
    expect(isEnterprisePlanName(null)).toBe(false);
  });
});

describe('boundCurrentConcurrency', () => {
  it.each([
    {
      name: 'preserves usage below the account limit',
      current: 80,
      accountLimit: 100,
      globalLimit: 100_000,
      expected: 80,
    },
    {
      name: 'allows burst usage up to three times the account limit',
      current: 250,
      accountLimit: 100,
      globalLimit: 100_000,
      expected: 250,
    },
    {
      name: 'bounds usage at three times the account limit',
      current: 350,
      accountLimit: 100,
      globalLimit: 100_000,
      expected: 300,
    },
    {
      name: 'bounds usage at the global limit when it is lower',
      current: 120_000,
      accountLimit: 50_000,
      globalLimit: 100_000,
      expected: 100_000,
    },
    {
      name: 'bounds negative metric values at zero',
      current: -1,
      accountLimit: 100,
      globalLimit: 100_000,
      expected: 0,
    },
  ])('$name', ({ current, accountLimit, globalLimit, expected }) => {
    expect(boundCurrentConcurrency(current, accountLimit, globalLimit)).toBe(
      expected,
    );
  });
});

describe('infra dashboard billing plan merge', () => {
  it('infers current infra SKU from plan metadata and concurrency', () => {
    const plans = INFRA_DASHBOARD_PLACEHOLDERS.infraPlans;

    expect(
      inferInfraPlanSku({
        concurrencyLimit: 250,
        defaultSku: 'IN-S',
        plan: null,
        plans,
      }),
    ).toBe('IN-M');
    expect(
      inferInfraPlanSku({
        concurrencyLimit: 300,
        defaultSku: 'IN-S',
        plan: null,
        plans,
      }),
    ).toBe('IN-M');
    expect(
      inferInfraPlanSku({
        concurrencyLimit: 56,
        defaultSku: 'IN-S',
        plan: { isFree: false, name: 'Pro', slug: 'pro-2026-06-29' },
        plans,
      }),
    ).toBe('IN-XS');
  });

  it('merges live concurrency while keeping soft event and queue limits static', () => {
    const result = mergeBillingPlanIntoInfraPlans({
      accountEntitlements: {
        concurrency: { limit: 256 },
        events: { limit: null },
        functionBacklogSize: { limit: 2_500_000 },
      },
      defaultSku: 'IN-S',
      plan: {
        amount: 9_900,
        entitlements: {
          concurrency: { limit: 100 },
          events: { limit: 1_000_000 },
          functionBacklogSize: { limit: 1_000_000 },
        },
        isFree: false,
        name: 'Pro',
        slug: 'pro-2026-06-29',
      },
      plans: INFRA_DASHBOARD_PLACEHOLDERS.infraPlans,
    });

    expect(result.currentPlanSku).toBe('IN-M');
    expect(result.currentPlan).toMatchObject({
      eventStream: '15M events/mo',
      eventStreamLimit: 15_000_000,
      eventStreamUnit: 'events',
      execConcurrency: '256',
      execConcurrencyLimit: 256,
      isCurrent: true,
      priceMonthly: '$99',
      queueDepth: '5M',
      queueDepthLimit: 5_000_000,
      sku: 'IN-M',
    });
    expect(result.plans.find((plan) => plan.sku === 'IN-M')).toEqual(
      result.currentPlan,
    );
    expect(result.plans.find((plan) => plan.sku === 'IN-XS')?.isCurrent).toBe(
      false,
    );
  });

  it('infers a displayed SKU for legacy plans without marking it current', () => {
    const result = mergeBillingPlanIntoInfraPlans({
      accountEntitlements: {
        concurrency: { limit: 500 },
      },
      defaultSku: 'IN-S',
      plan: {
        amount: 49_900,
        isFree: false,
        name: 'Legacy Pro',
        slug: 'legacy-pro-2024',
      },
      plans: INFRA_DASHBOARD_PLACEHOLDERS.infraPlans,
    });

    expect(result.currentPlanSku).toBe('IN-L');
    expect(result.currentPlan).toMatchObject({
      execConcurrencyLimit: 500,
      isCurrent: false,
      sku: 'IN-L',
    });
    expect(result.plans.every((plan) => !plan.isCurrent)).toBe(true);
  });

  it('displays enterprise plans with effective custom entitlement limits', () => {
    const result = mergeBillingPlanIntoInfraPlans({
      accountEntitlements: {
        concurrency: { limit: 100_000 },
        events: { limit: 250_000_000 },
        functionBacklogSize: { limit: 75_000_000 },
      },
      defaultSku: 'IN-S',
      plan: {
        amount: 0,
        entitlements: {
          concurrency: { limit: 1_000 },
          events: { limit: 100_000_000 },
          functionBacklogSize: { limit: 25_000_000 },
        },
        isFree: false,
        name: 'Enterprise',
        slug: 'enterprise-2026',
      },
      plans: INFRA_DASHBOARD_PLACEHOLDERS.infraPlans,
    });

    expect(result.currentPlanSku).toBe('IN-XL');
    expect(result.currentPlan).toMatchObject({
      displaySku: 'ENTERPRISE',
      eventStream: '250M events/mo',
      eventStreamLimit: 250_000_000,
      execConcurrency: '100K',
      execConcurrencyLimit: 100_000,
      isCurrent: true,
      priceMonthly: 'Current plan',
      queueDepth: '75M',
      queueDepthLimit: 75_000_000,
      sku: 'IN-XL',
    });
    expect(result.plans.every((plan) => !plan.isCurrent)).toBe(true);
  });

  it('keeps enterprise plans on the IN-XL base row without loaded concurrency', () => {
    const result = mergeBillingPlanIntoInfraPlans({
      accountEntitlements: null,
      defaultSku: 'IN-S',
      plan: {
        isFree: false,
        name: 'Enterprise',
        slug: 'enterprise-2026',
      },
      plans: INFRA_DASHBOARD_PLACEHOLDERS.infraPlans,
    });

    expect(result.currentPlan).toMatchObject({
      displaySku: 'ENTERPRISE',
      sku: 'IN-XL',
    });
    expect(result.currentPlanSku).toBe('IN-XL');
  });

  it('uses live plan and add-on prices for infra row prices', () => {
    const result = mergeBillingPlanIntoInfraPlans({
      accountEntitlements: null,
      defaultSku: 'IN-S',
      hobbyPlan: freePlan,
      plan: {
        amount: 0,
        isFree: true,
        name: 'Hobby',
        slug: 'hobby-free-2025-08-08',
      },
      plans: INFRA_DASHBOARD_PLACEHOLDERS.infraPlans,
      proPlan,
    });

    expect(result.plans.find((plan) => plan.sku === 'IN-XS')).toMatchObject({
      priceMonthly: '$0',
    });
    expect(result.plans.find((plan) => plan.sku === 'IN-S')).toMatchObject({
      priceMonthly: '$99',
    });
    expect(result.plans.find((plan) => plan.sku === 'IN-M')).toMatchObject({
      priceMonthly: '$249',
    });
    expect(result.plans.find((plan) => plan.sku === 'IN-L')).toMatchObject({
      priceMonthly: '$499',
    });
    expect(result.plans.find((plan) => plan.sku === 'IN-XL')).toMatchObject({
      priceMonthly: '$999',
    });
  });

  it('maps current infra SKU to the included infrastructure tier', () => {
    expect(getCurrentInfraTierId('IN-XS')).toBe('free');
    expect(getCurrentInfraTierId('IN-S')).toBe('shared');
    expect(getCurrentInfraTierId('IN-XL')).toBe('shared');
  });
});

describe('infra dashboard billing actions', () => {
  const getInfraPlanBillingAction = (
    args: Omit<
      Parameters<typeof getInfraPlanBillingActionImpl>[0],
      'hobbyPlan' | 'proPlan'
    >,
  ) => getInfraPlanBillingActionImpl({ ...args, hobbyPlan: freePlan, proPlan });

  it('opens Pro checkout when a free account selects IN-S', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 5,
        currentPlan: freePlan,
        currentPlanSku: 'IN-XS',
        targetSku: 'IN-S',
      }),
    ).toEqual({
      addonUpdate: null,
      item: {
        amount: 9_900,
        name: 'Pro',
        planSlug: 'pro-2026-06-29',
        quantity: 1,
      },
      type: 'upgrade-base-plan',
    });
  });

  it('uses the backend Pro plan when selecting IN-S', () => {
    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 5,
        currentPlan: freePlan,
        currentPlanSku: 'IN-XS',
        hobbyPlan: freePlan,
        proPlan: { ...proPlan, amount: 6_500, slug: 'pro-from-api' },
        targetSku: 'IN-S',
      }),
    ).toMatchObject({
      item: {
        amount: 6_500,
        planSlug: 'pro-from-api',
      },
      type: 'upgrade-base-plan',
    });
  });

  it('does not require addon metadata when selecting base Pro', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: null,
        currentConcurrencyLimit: 5,
        currentPlan: freePlan,
        currentPlanSku: 'IN-XS',
        targetSku: 'IN-S',
      }),
    ).toMatchObject({
      addonUpdate: null,
      type: 'upgrade-base-plan',
    });
  });

  it('allows checkout for an available plan when the other plan is missing', () => {
    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 5,
        currentPlan: freePlan,
        currentPlanSku: 'IN-XS',
        hobbyPlan: null,
        proPlan,
        targetSku: 'IN-S',
      }),
    ).toMatchObject({
      item: { planSlug: proPlan.slug },
      type: 'upgrade-base-plan',
    });

    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 100,
        currentPlan: proPlan,
        currentPlanSku: 'IN-S',
        hobbyPlan: freePlan,
        proPlan: null,
        targetSku: 'IN-XS',
      }),
    ).toMatchObject({
      item: { planSlug: freePlan.slug },
      type: 'cancel-to-free',
    });
  });

  it('disables only checkout actions backed by a missing plan', () => {
    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 100,
        currentPlan: proPlan,
        currentPlanSku: 'IN-S',
        hobbyPlan: null,
        proPlan,
        targetSku: 'IN-XS',
      }),
    ).toEqual({ reason: 'Hobby plan is unavailable.', type: 'unavailable' });

    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 5,
        currentPlan: freePlan,
        currentPlanSku: 'IN-XS',
        hobbyPlan: freePlan,
        proPlan: null,
        targetSku: 'IN-S',
      }),
    ).toEqual({ reason: 'Pro plan is unavailable.', type: 'unavailable' });
  });

  it('opens Pro checkout with a follow-up addon quantity for IN-L', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 5,
        currentPlan: freePlan,
        currentPlanSku: 'IN-XS',
        targetSku: 'IN-L',
      }),
    ).toMatchObject({
      addonUpdate: {
        addonName: 'concurrency',
        addonQuantity: 16,
        targetMonthlyAmountCents: 49_900,
        targetConcurrency: 500,
        targetSku: 'IN-L',
      },
      type: 'upgrade-base-plan',
    });
  });

  it('updates concurrency add-on quantity when Pro selects a larger SKU', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 100,
        currentPlan: proPlan,
        currentPlanSku: 'IN-S',
        targetSku: 'IN-M',
      }),
    ).toEqual({
      addonName: 'concurrency',
      addonQuantity: 6,
      estimatedMonthlyAddonCost: 15_000,
      isIncrease: true,
      targetConcurrency: 250,
      targetMonthlyAmountCents: 24_900,
      targetSku: 'IN-M',
      type: 'update-concurrency-addon',
    });
  });

  it('uses Pro plan add-on metadata instead of current account metadata', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: { ...concurrencyAddon, baseValue: 0 },
        currentConcurrencyLimit: 100,
        currentPlan: proPlan,
        currentPlanSku: 'IN-S',
        targetSku: 'IN-M',
      }),
    ).toMatchObject({
      addonQuantity: 6,
      targetConcurrency: 250,
      targetMonthlyAmountCents: 24_900,
      type: 'update-concurrency-addon',
    });
  });

  it('decreases concurrency add-on quantity back to base Pro when selecting IN-S', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 500,
        currentPlan: proPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-S',
      }),
    ).toEqual({
      addonName: 'concurrency',
      addonQuantity: 0,
      estimatedMonthlyAddonCost: 0,
      isIncrease: false,
      targetConcurrency: 100,
      targetMonthlyAmountCents: 9_900,
      targetSku: 'IN-S',
      type: 'update-concurrency-addon',
    });
  });

  it('can remove concurrency addons without loaded addon pricing metadata', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: null,
        currentConcurrencyLimit: 500,
        currentPlan: proPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-S',
      }),
    ).toEqual({
      addonName: 'concurrency',
      addonQuantity: 0,
      estimatedMonthlyAddonCost: 0,
      isIncrease: false,
      targetConcurrency: 100,
      targetMonthlyAmountCents: 9_900,
      targetSku: 'IN-S',
      type: 'update-concurrency-addon',
    });
  });

  it('removes concurrency addons before canceling to free', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 500,
        currentPlan: proPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-XS',
      }),
    ).toEqual({
      addonUpdate: {
        addonName: 'concurrency',
        addonQuantity: 0,
        estimatedMonthlyAddonCost: 0,
        isIncrease: false,
        targetConcurrency: 5,
        targetMonthlyAmountCents: 0,
        targetSku: 'IN-XS',
      },
      item: {
        amount: 0,
        name: 'Hobby',
        planSlug: 'hobby-free-2025-08-08',
        quantity: 1,
      },
      type: 'cancel-to-free',
    });
  });

  it('uses add-on metadata even when the account availability flag is false', () => {
    expect(
      pickInfraConcurrencyAddon({
        accountAddon: { ...concurrencyAddon, available: false },
        planAddon: concurrencyAddon,
      }),
    ).toEqual({ ...concurrencyAddon, available: false });
  });

  it('falls back to plan addon metadata when account addon sizing is incomplete', () => {
    expect(
      pickInfraConcurrencyAddon({
        accountAddon: { ...concurrencyAddon, price: null },
        planAddon: concurrencyAddon,
      }),
    ).toBe(concurrencyAddon);
  });

  it('treats the floored SKU as current', () => {
    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 300,
        currentPlan: proPlan,
        currentPlanSku: 'IN-M',
        targetSku: 'IN-M',
      }),
    ).toEqual({ type: 'current' });
  });

  it('allows selecting every SKU when the account is on a legacy plan', () => {
    const legacyPlan = {
      amount: 49_900,
      isFree: false,
      name: 'Legacy Pro',
      slug: 'legacy-pro-2024',
    };

    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 500,
        currentPlan: legacyPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-L',
      }),
    ).toMatchObject({
      addonUpdate: {
        addonQuantity: 16,
        targetConcurrency: 500,
        targetSku: 'IN-L',
      },
      item: {
        planSlug: 'pro-2026-06-29',
      },
      type: 'upgrade-base-plan',
    });

    expect(
      getInfraPlanBillingAction({
        concurrencyAddon,
        currentConcurrencyLimit: 500,
        currentPlan: legacyPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-XS',
      }),
    ).toMatchObject({
      item: {
        planSlug: 'hobby-free-2025-08-08',
      },
      type: 'cancel-to-free',
    });
  });

  it('uses Pro plan add-on metadata when account metadata is unavailable', () => {
    const legacyPlan = {
      amount: 49_900,
      isFree: false,
      name: 'Legacy Pro',
      slug: 'legacy-pro-2024',
    };

    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: null,
        currentConcurrencyLimit: 500,
        currentPlan: legacyPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-S',
      }),
    ).toMatchObject({
      addonUpdate: null,
      item: {
        planSlug: 'pro-2026-06-29',
      },
      type: 'upgrade-base-plan',
    });

    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: null,
        currentConcurrencyLimit: 500,
        currentPlan: legacyPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-M',
      }),
    ).toMatchObject({
      addonUpdate: {
        addonName: 'concurrency',
        addonQuantity: 6,
        targetConcurrency: 250,
        targetMonthlyAmountCents: 24_900,
        targetSku: 'IN-M',
      },
      item: {
        planSlug: 'pro-2026-06-29',
      },
      type: 'upgrade-base-plan',
    });

    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: null,
        currentConcurrencyLimit: 500,
        currentPlan: legacyPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-L',
      }),
    ).toMatchObject({
      addonUpdate: {
        addonName: 'concurrency',
        addonQuantity: 16,
        targetConcurrency: 500,
        targetMonthlyAmountCents: 49_900,
        targetSku: 'IN-L',
      },
      item: {
        planSlug: 'pro-2026-06-29',
      },
      type: 'upgrade-base-plan',
    });

    expect(
      getInfraPlanBillingAction({
        concurrencyAddon: null,
        currentConcurrencyLimit: 500,
        currentPlan: legacyPlan,
        currentPlanSku: 'IN-L',
        targetSku: 'IN-XL',
      }),
    ).toMatchObject({
      addonUpdate: {
        addonName: 'concurrency',
        addonQuantity: 36,
        targetConcurrency: 1_000,
        targetMonthlyAmountCents: 99_900,
        targetSku: 'IN-XL',
      },
      item: {
        planSlug: 'pro-2026-06-29',
      },
      type: 'upgrade-base-plan',
    });
  });

  it('returns unavailable for missing addon data or targets above addon max', () => {
    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 100,
        currentPlan: proPlan,
        currentPlanSku: 'IN-S',
        hobbyPlan: freePlan,
        proPlan: {
          ...proPlan,
          addons: {
            concurrency: { ...concurrencyAddon, price: null },
          },
        },
        targetSku: 'IN-M',
      }),
    ).toMatchObject({ type: 'unavailable' });
    expect(
      getInfraPlanBillingActionImpl({
        concurrencyAddon,
        currentConcurrencyLimit: 500,
        currentPlan: proPlan,
        currentPlanSku: 'IN-L',
        hobbyPlan: freePlan,
        proPlan: {
          ...proPlan,
          addons: {
            concurrency: { ...concurrencyAddon, maxValue: 500 },
          },
        },
        targetSku: 'IN-XL',
      }),
    ).toMatchObject({ type: 'unavailable' });
  });
});

describe('infra dashboard metric aggregation', () => {
  it('sums all metric points and latest points', () => {
    const metrics = [
      { data: [{ value: 1 }, { value: 2 }] },
      { data: [{ value: 3 }, { value: 4 }] },
    ];

    expect(sumMetricValues(metrics)).toBe(10);
    expect(latestMetricTotal(metrics)).toBe(6);
  });

  it('sums current backlog from the newest metric bucket', () => {
    const metrics = [
      {
        data: [
          { bucket: '2026-06-09T10:00:00.000Z', value: 100 },
          { bucket: '2026-06-09T10:01:00.000Z', value: 75 },
        ],
      },
      {
        data: [
          { bucket: '2026-06-09T10:00:00.000Z', value: 25 },
          { bucket: '2026-06-09T10:01:00.000Z', value: 10 },
        ],
      },
      {
        data: [{ bucket: '2026-06-09T09:59:00.000Z', value: 500 }],
      },
    ];

    expect(latestBucketMetricTotal(metrics)).toBe(85);
  });

  it('calculates usage share safely', () => {
    expect(calculateUsageShare(30, 100)).toBe(30);
    expect(calculateUsageShare(1, 3)).toBe(33.3);
    expect(calculateUsageShare(1, 0)).toBe(0);
  });

  it('sums nullable billing time series points', () => {
    const series = [
      { data: [{ value: 12 }, { value: null }] },
      { data: [{ value: 8 }, { value: 5 }] },
    ];

    expect(sumTimeSeriesValues(series)).toBe(25);
    expect(sumTimeSeriesValues(undefined)).toBe(0);
  });
});

describe('infra dashboard top functions', () => {
  it('joins function usage to app/function names and sorts by runs', () => {
    const functions = [
      {
        app: { externalID: 'app-1', name: 'App 1' },
        id: 'fn-1',
        isArchived: false,
        isPaused: false,
        name: 'Function 1',
        slug: 'function-1',
        triggers: [],
      },
      {
        app: { externalID: 'app-2', name: 'App 2' },
        id: 'fn-2',
        isArchived: false,
        isPaused: false,
        name: 'Function 2',
        slug: 'function-2',
        triggers: [],
      },
    ] as unknown as NonNullable<
      Parameters<typeof buildTopFunctionRows>[0]['functions']
    >;
    const usage = [
      {
        id: 'fn-1',
        slug: 'function-1',
        dailyStarts: { total: 10, data: [] },
        dailyCompleted: { total: 8, data: [] },
        dailyCancelled: { total: 1, data: [] },
        dailyFailures: { total: 1, data: [] },
      },
      {
        id: 'fn-2',
        slug: 'function-2',
        dailyStarts: { total: 30, data: [] },
        dailyCompleted: { total: 25, data: [] },
        dailyCancelled: { total: 2, data: [] },
        dailyFailures: { total: 3, data: [] },
      },
    ] as unknown as NonNullable<
      Parameters<typeof buildTopFunctionRows>[0]['usage']
    >;

    expect(buildTopFunctionRows({ functions, usage })).toEqual([
      {
        app: {
          externalID: 'app-2',
          name: 'App 2',
        },
        failureRate: 10,
        id: 'fn-2',
        isArchived: false,
        isPaused: false,
        name: 'Function 2',
        slug: 'function-2',
        triggers: [],
        usage: {
          dailyVolumeSlots: [],
          totalVolume: 30,
        },
      },
      {
        app: {
          externalID: 'app-1',
          name: 'App 1',
        },
        failureRate: 10,
        id: 'fn-1',
        isArchived: false,
        isPaused: false,
        name: 'Function 1',
        slug: 'function-1',
        triggers: [],
        usage: {
          dailyVolumeSlots: [],
          totalVolume: 10,
        },
      },
    ]);
  });

  it('builds sorted top rows from enriched usage and does not hard-cap at five', () => {
    const usage = [10, 60, 20, 50, 30, 40].map((total, index) => ({
      app: { externalID: `app-${index + 1}`, name: `App ${index + 1}` },
      id: `fn-${index + 1}`,
      isArchived: false,
      isPaused: false,
      name: `Function ${index + 1}`,
      slug: `function-${index + 1}`,
      triggers: [],
      dailyStarts: { total, data: [] },
      dailyCompleted: { total, data: [] },
      dailyCancelled: { total: 0, data: [] },
      dailyFailures: { total: 0, data: [] },
    })) as unknown as NonNullable<
      Parameters<typeof buildTopFunctionRows>[0]['usage']
    >;

    const rows = buildTopFunctionRows({ functions: undefined, usage });

    expect(rows).toHaveLength(6);
    expect(rows.map((row) => row.name)).toEqual([
      'Function 2',
      'Function 4',
      'Function 6',
      'Function 5',
      'Function 3',
      'Function 1',
    ]);
  });

  it('applies the display limit after sorting by run volume', () => {
    const usage = [10, 60, 20, 50, 30, 40].map((total, index) => ({
      app: { externalID: `app-${index + 1}`, name: `App ${index + 1}` },
      id: `fn-${index + 1}`,
      isArchived: false,
      isPaused: false,
      name: `Function ${index + 1}`,
      slug: `function-${index + 1}`,
      triggers: [],
      dailyStarts: { total, data: [] },
      dailyCompleted: { total, data: [] },
      dailyCancelled: { total: 0, data: [] },
      dailyFailures: { total: 0, data: [] },
    })) as unknown as NonNullable<
      Parameters<typeof buildTopFunctionRows>[0]['usage']
    >;

    const rows = buildTopFunctionRows({
      functions: undefined,
      limit: 3,
      usage,
    });

    expect(rows.map((row) => row.name)).toEqual([
      'Function 2',
      'Function 4',
      'Function 6',
    ]);
  });

  it('filters functions with no runs from top rows', () => {
    const usage = [0, 12, 0, 4].map((total, index) => ({
      app: { externalID: `app-${index + 1}`, name: `App ${index + 1}` },
      id: `fn-${index + 1}`,
      isArchived: false,
      isPaused: false,
      name: `Function ${index + 1}`,
      slug: `function-${index + 1}`,
      triggers: [],
      dailyStarts: { total, data: [] },
      dailyCompleted: { total, data: [] },
      dailyCancelled: { total: 0, data: [] },
      dailyFailures: { total: 0, data: [] },
    })) as unknown as NonNullable<
      Parameters<typeof buildTopFunctionRows>[0]['usage']
    >;

    const rows = buildTopFunctionRows({ functions: undefined, usage });

    expect(rows.map((row) => row.name)).toEqual(['Function 2', 'Function 4']);
  });

  it('marks functions that reached their concurrency limit', () => {
    const slots = [
      { count: 1, slot: '2026-08-14T10:00:00Z' },
      { count: 1, slot: '2026-08-14T10:30:00Z' },
    ];
    const usage = [1, 2].map((total, index) => ({
      id: `fn-${index + 1}`,
      slug: `function-${index + 1}`,
      triggers: [],
      dailyStarts: { total, data: slots },
      dailyCompleted: { total, data: [] },
      dailyCancelled: { total: 0, data: [] },
      dailyFailures: { total: 0, data: [{ count: 0 }, { count: 0 }] },
    })) as unknown as NonNullable<
      Parameters<typeof buildTopFunctionRows>[0]['usage']
    >;

    const rows = buildTopFunctionRows({
      concurrency: [
        {
          id: 'fn-1',
          data: [{ bucket: '2026-08-14T10:00:00Z', value: 0 }],
        },
        {
          id: 'fn-2',
          data: [
            { bucket: '2026-08-14T10:30:00Z', value: 3 },
            { bucket: '2026-08-14T11:00:00Z', value: 2 },
          ],
        },
      ],
      usage,
    });

    const rowsByID = new Map(rows.map((row) => [row.id, row]));

    expect(
      rowsByID
        .get('fn-1')
        ?.usage?.dailyVolumeSlots.map((slot) => slot.concurrencyLimitReached),
    ).toEqual([false, false]);
    expect(
      rowsByID
        .get('fn-2')
        ?.usage?.dailyVolumeSlots.map((slot) => slot.concurrencyLimitReached),
    ).toEqual([false, true]);
  });
});

describe('MenuItem exact matching', () => {
  it('matches dashboard routes exactly while ignoring query and trailing slash', () => {
    expect(
      isMenuItemActive('/env/production/?nav=v2', '/env/production', true),
    ).toBe(true);
    expect(
      isMenuItemActive('/env/production/apps', '/env/production', true),
    ).toBe(false);
    expect(
      isMenuItemActive('/env/production/apps', '/env/production', false),
    ).toBe(true);
  });
});
