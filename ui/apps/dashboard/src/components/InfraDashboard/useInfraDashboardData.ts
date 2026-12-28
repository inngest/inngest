import { useEffect, useMemo, useState } from 'react';
import { getTimestampDaysAgo } from '@inngest/components/utils/date';
import { useClient, useQuery } from 'urql';

import {
  displayPlanName,
  pickSelfServePlans,
  type SelfServePlan,
} from '@/components/Billing/Plans/utils';
import { useEnvironment } from '@/components/Environments/environment-context';
import { latestMetricDataValue } from '@/components/Metrics/metricAggregation';
import { graphql } from '@/gql';
import {
  GetBillableExecutionsDocument,
  GetCurrentPlanDocument,
  GetPlansDocument,
  GetFunctionsDocument,
  GetFunctionsUsageDocument,
  MetricsLookupsDocument,
  MetricsScope,
  VolumeMetricsDocument,
  type GetCurrentPlanQuery,
} from '@/gql/graphql';
import { usePermissions } from '@/queries/usePermissions';

import { INFRA_DASHBOARD_PLACEHOLDERS } from './placeholderData';
import {
  buildTopFunctionRows,
  getUtcMonthToDateRange,
  latestBucketMetricTotal,
  latestMetricTotal,
  mergeBillingPlanIntoInfraPlans,
  isEnterprisePlanName,
  pickInfraConcurrencyAddon,
  sumDataValues,
  sumMetricValues,
  sumTimeSeriesValues,
} from './utils';

export type TimeRangeOption = {
  id: 'month';
  name: string;
};

export const TIME_RANGE_OPTIONS: TimeRangeOption[] = [
  { id: 'month', name: 'This month' },
];

const cacheTTL = 60 * 60 * 1000;
const cacheVersion = 5;
const functionCountPageSize = 1;
const topFunctionsUsagePageSize = 1000;
const topFunctionsLimit = 50;

type InfraDashboardData = {
  accountConcurrencyLimit: number;
  appsCount: number;
  backlogDepth: number;
  billingActionsReady: boolean;
  billingPlanReady: boolean;
  concurrencyAddon: ReturnType<typeof pickInfraConcurrencyAddon>;
  currentBillingPlan: GetCurrentPlanQuery['account']['plan'] | undefined;
  currentInfraPlan: ReturnType<
    typeof mergeBillingPlanIntoInfraPlans
  >['currentPlan'];
  currentInfraPlanSku: ReturnType<
    typeof mergeBillingPlanIntoInfraPlans
  >['currentPlanSku'];
  currentConcurrency: number;
  eventsReceived: number;
  executionsRan: number;
  functionsCount: number;
  functionsRan: number;
  hobbyPlan: SelfServePlan | null;
  infraPlans: ReturnType<typeof mergeBillingPlanIntoInfraPlans>['plans'];
  hasPaymentMethod: boolean;
  isEnterprisePlan: boolean;
  planName: string;
  placeholders: typeof INFRA_DASHBOARD_PLACEHOLDERS;
  proPlan: SelfServePlan | null;
  sdkRequests: number;
  stepRunning: number;
  topFunctions: ReturnType<typeof buildTopFunctionRows>;
  workerCapacity: number;
  workerPercentUsed: number | null;
  totalAccountConcurrency: number;
};

type InfraDashboardCacheEntry = {
  data: InfraDashboardData;
  savedAt: number;
  version: number;
};

const InfraDashboardEventsCountDocument = graphql(`
  query InfraDashboardEventsCount(
    $envID: ID!
    $startTime: Time!
    $endTime: Time
  ) {
    environment: workspace(id: $envID) {
      eventsV2(
        filter: {
          from: $startTime
          until: $endTime
          includeInternalEvents: false
        }
      ) {
        totalCount
      }
    }
  }
`);

const InfraDashboardConcurrencyLimitDocument = graphql(`
  query InfraDashboardConcurrencyLimit(
    $envID: ID!
    $from: Time!
    $until: Time
  ) {
    workspace(id: $envID) {
      concurrencyLimitReached: scopedMetrics(
        filter: {
          name: "concurrency_limit_reached_total"
          scope: FN
          from: $from
          until: $until
        }
      ) {
        metrics {
          id
          data {
            bucket
            value
          }
        }
      }
    }
  }
`);

function cacheKey({
  envID,
  month,
  year,
}: {
  envID: string;
  month: number;
  year: number;
}) {
  return `inngest:infra-dashboard:v${cacheVersion}:${envID}:${year}-${month}`;
}

function readCache(key: string): InfraDashboardCacheEntry | null {
  if (typeof window === 'undefined') {
    return null;
  }

  try {
    const raw = window.localStorage.getItem(key);
    if (!raw) {
      return null;
    }

    const cached = JSON.parse(raw) as InfraDashboardCacheEntry;
    if (
      cached.version !== cacheVersion ||
      typeof cached.savedAt !== 'number' ||
      Date.now() - cached.savedAt > cacheTTL
    ) {
      window.localStorage.removeItem(key);
      return null;
    }

    return cached;
  } catch {
    window.localStorage.removeItem(key);
    return null;
  }
}

function writeCache(
  key: string,
  data: InfraDashboardData,
): InfraDashboardCacheEntry | null {
  if (typeof window === 'undefined') {
    return null;
  }

  const entry: InfraDashboardCacheEntry = {
    data,
    savedAt: Date.now(),
    version: cacheVersion,
  };

  try {
    window.localStorage.setItem(key, JSON.stringify(entry));
    return entry;
  } catch {
    return null;
  }
}

export function useInfraDashboardData(timeRange: TimeRangeOption) {
  const env = useEnvironment();
  const can = usePermissions();
  const access = {
    billing: can('billing:read:get') && can('accounts:read:get'),
    usage: can('accounts:read:usage'),
    events: can('events:read:list'),
    functions:
      can('functions:read:list') &&
      can('functions:read:get') &&
      can('apps:read:list') &&
      can('apps:read:get'),
  };
  // This cache holds the full dashboard, including plan details, across sign-ins.
  const canUseCache =
    access.billing && access.usage && access.events && access.functions;
  const client = useClient();
  const range = useMemo(() => getUtcMonthToDateRange(), [timeRange.id]);
  const key = useMemo(
    () => cacheKey({ envID: env.id, month: range.month, year: range.year }),
    [env.id, range.month, range.year],
  );
  const [cached, setCached] = useState<InfraDashboardCacheEntry | null>(null);

  useEffect(() => {
    setCached(canUseCache ? readCache(key) : null);
  }, [canUseCache, key]);

  const [lookups] = useQuery({
    query: MetricsLookupsDocument,
    pause: !access.functions,
    variables: {
      envSlug: env.slug,
      page: 1,
      pageSize: 1000,
      withApps: true,
      withFunctions: true,
      withAppDetails: true,
    },
  });

  const [functions] = useQuery({
    query: GetFunctionsDocument,
    pause: !access.functions,
    variables: {
      appIDs: null,
      includeApp: access.functions,
      archived: false,
      environmentID: env.id,
      page: 1,
      pageSize: functionCountPageSize,
      search: null,
    },
  });

  const [functionUsage] = useQuery({
    query: GetFunctionsUsageDocument,
    pause: !access.functions,
    variables: {
      archived: false,
      environmentID: env.id,
      page: 1,
      pageSize: topFunctionsUsagePageSize,
    },
  });

  const [functionConcurrencyLimit] = useQuery({
    query: InfraDashboardConcurrencyLimitDocument,
    pause: !access.functions,
    variables: {
      envID: env.id,
      from: getTimestampDaysAgo({
        currentDate: range.until,
        days: 1,
      }).toISOString(),
      until: range.until.toISOString(),
    },
  });

  const [events] = useQuery({
    query: InfraDashboardEventsCountDocument,
    pause: !access.events,
    variables: {
      endTime: range.until.toISOString(),
      envID: env.id,
      startTime: range.from.toISOString(),
    },
  });

  const [volume] = useQuery({
    query: VolumeMetricsDocument,
    variables: {
      appIDs: [],
      from: range.from.toISOString(),
      functionIDs: [],
      scope: MetricsScope.Fn,
      until: range.until.toISOString(),
      workspaceId: env.id,
    },
  });

  const [billableExecutions] = useQuery({
    query: GetBillableExecutionsDocument,
    pause: !access.usage,
    variables: {
      month: range.month,
      year: range.year,
    },
  });

  const [plans] = useQuery({
    query: GetPlansDocument,
    pause: !access.billing,
  });
  const availablePlans = plans.data?.plans;

  const [currentPlan, refetchCurrentPlan] = useQuery({
    query: GetCurrentPlanDocument,
    pause: !access.billing,
  });

  const liveData = useMemo<InfraDashboardData>(() => {
    const activeApps =
      lookups.data?.envBySlug?.apps?.filter((app) => !app.isArchived) ?? [];
    const workflowPage = functions.data?.workspace.workflows.page;
    const usageRows = functionUsage.data?.workspace.workflows.data;
    const functionsRan =
      usageRows?.reduce((total, fn) => total + fn.dailyStarts.total, 0) ?? 0;
    const runsEnded = sumMetricValues(
      volume.data?.workspace.runsThroughput.metrics,
    );
    const stepsRan = sumMetricValues(
      volume.data?.workspace.stepThroughput.metrics,
    );
    const hasBillableExecutions = Boolean(billableExecutions.data?.usage);
    const billableExecutionsRan = sumTimeSeriesValues(
      billableExecutions.data?.usage,
    );
    const backlogDepth = latestBucketMetricTotal(
      volume.data?.workspace.backlog.metrics,
    );
    const accountConcurrency = volume.data?.accountConcurrency.data ?? [];
    const currentConcurrency = latestMetricDataValue(accountConcurrency);
    const selfServePlans = pickSelfServePlans(availablePlans);
    const billingPlan = mergeBillingPlanIntoInfraPlans({
      accountEntitlements: currentPlan.data?.account.entitlements,
      defaultSku: INFRA_DASHBOARD_PLACEHOLDERS.defaultPlanSku,
      hobbyPlan: selfServePlans.hobby,
      plan: currentPlan.data?.account.plan,
      plans: INFRA_DASHBOARD_PLACEHOLDERS.infraPlans,
      proPlan: selfServePlans.pro,
    });
    const billingPlanReady = Boolean(
      availablePlans &&
        !currentPlan.fetching &&
        currentPlan.data?.account.plan &&
        currentPlan.data?.account.entitlements,
    );

    return {
      accountConcurrencyLimit: billingPlan.currentPlan.execConcurrencyLimit,
      appsCount: activeApps.length,
      backlogDepth,
      billingActionsReady: Boolean(
        availablePlans &&
          !currentPlan.fetching &&
          currentPlan.data?.account.plan,
      ),
      billingPlanReady,
      concurrencyAddon: pickInfraConcurrencyAddon({
        accountAddon: currentPlan.data?.account.addons?.concurrency,
        planAddon: currentPlan.data?.account.plan?.addons.concurrency,
      }),
      currentBillingPlan: currentPlan.data?.account.plan,
      currentInfraPlan: billingPlan.currentPlan,
      currentInfraPlanSku: billingPlan.currentPlanSku,
      currentConcurrency,
      eventsReceived: events.data?.environment.eventsV2.totalCount ?? 0,
      executionsRan: hasBillableExecutions
        ? billableExecutionsRan
        : runsEnded + stepsRan,
      functionsCount:
        workflowPage?.totalItems ??
        lookups.data?.envBySlug?.workflows?.data.length ??
        0,
      functionsRan: functionsRan || runsEnded,
      hobbyPlan: selfServePlans.hobby,
      infraPlans: billingPlan.plans,
      hasPaymentMethod: Boolean(
        currentPlan.data?.account.paymentMethods?.length,
      ),
      isEnterprisePlan: isEnterprisePlanName(
        currentPlan.data?.account.plan?.name,
      ),
      planName: displayPlanName(currentPlan.data?.account.plan?.name ?? 'Plan'),
      placeholders: INFRA_DASHBOARD_PLACEHOLDERS,
      proPlan: selfServePlans.pro,
      sdkRequests:
        sumMetricValues(volume.data?.workspace.sdkThroughputStarted.metrics) ||
        sumMetricValues(volume.data?.workspace.sdkThroughputEnded.metrics),
      stepRunning: currentConcurrency,
      topFunctions: buildTopFunctionRows({
        concurrency:
          functionConcurrencyLimit.data?.workspace.concurrencyLimitReached
            .metrics,
        limit: topFunctionsLimit,
        usage: usageRows,
      }),
      workerCapacity: latestMetricTotal(
        volume.data?.workspace.workerTotalCapacity.metrics,
      ),
      workerPercentUsed:
        volume.data?.workspace.workerPercentageUsed.metrics.at(0)?.data.at(-1)
          ?.value ?? null,
      totalAccountConcurrency: sumDataValues(accountConcurrency),
    };
  }, [
    availablePlans,
    billableExecutions.data?.usage,
    currentPlan.data?.account.addons?.concurrency,
    currentPlan.data?.account.entitlements,
    currentPlan.data?.account.paymentMethods,
    currentPlan.data?.account.plan,
    currentPlan.data?.account.plan?.addons.concurrency,
    currentPlan.data?.account.plan?.name,
    currentPlan.fetching,
    events.data?.environment.eventsV2.totalCount,
    functionConcurrencyLimit.data?.workspace.concurrencyLimitReached.metrics,
    functionUsage.data?.workspace.workflows.data,
    functions.data?.workspace.workflows.page,
    lookups.data?.envBySlug?.apps,
    lookups.data?.envBySlug?.workflows?.data.length,
    volume.data?.workspace.backlog.metrics,
    volume.data?.workspace.runsThroughput.metrics,
    volume.data?.workspace.sdkThroughputEnded.metrics,
    volume.data?.workspace.sdkThroughputStarted.metrics,
    volume.data?.workspace.stepThroughput.metrics,
    volume.data?.accountConcurrency.data,
    volume.data?.workspace.workerPercentageUsed.metrics,
    volume.data?.workspace.workerTotalCapacity.metrics,
  ]);

  const liveDataReady = Boolean(
    availablePlans &&
      lookups.data &&
      functions.data &&
      functionUsage.data &&
      functionConcurrencyLimit.data &&
      events.data &&
      volume.data &&
      billableExecutions.data &&
      currentPlan.data &&
      !plans.fetching &&
      !lookups.fetching &&
      !functions.fetching &&
      !functionUsage.fetching &&
      !events.fetching &&
      !volume.fetching &&
      !billableExecutions.fetching &&
      !currentPlan.fetching,
  );
  const liveError =
    plans.error ||
    lookups.error ||
    functions.error ||
    functionUsage.error ||
    functionConcurrencyLimit.error ||
    events.error ||
    volume.error ||
    billableExecutions.error ||
    currentPlan.error;
  const isUsingCachedData = Boolean(canUseCache && cached && !liveDataReady);
  const data = isUsingCachedData && cached ? cached.data : liveData;
  const fetching =
    !isUsingCachedData &&
    (lookups.fetching ||
      functions.fetching ||
      functionUsage.fetching ||
      functionConcurrencyLimit.fetching ||
      volume.fetching ||
      billableExecutions.fetching ||
      plans.fetching ||
      currentPlan.fetching);
  const loading = isUsingCachedData
    ? {
        backlog: false,
        billing: false,
        eventsReceived: false,
        executionsRan: false,
        executors: false,
        queue: false,
        topFunctions: false,
      }
    : {
        backlog: volume.fetching,
        billing: plans.fetching || currentPlan.fetching,
        eventsReceived: events.fetching,
        executionsRan:
          billableExecutions.fetching ||
          (!billableExecutions.data?.usage && volume.fetching),
        executors: volume.fetching,
        queue: volume.fetching,
        topFunctions:
          functionUsage.fetching || functionConcurrencyLimit.fetching,
      };

  useEffect(() => {
    if (!canUseCache || !liveDataReady || liveError) {
      return;
    }

    const entry = writeCache(key, liveData);
    if (entry) {
      setCached(entry);
    }
  }, [canUseCache, key, liveData, liveDataReady, liveError]);

  return {
    access,
    cacheStatus: {
      cachedAt: cached?.savedAt,
      isUsingCachedData,
      ttlMs: cacheTTL,
    },
    data,
    error: !isUsingCachedData && liveError ? liveError : undefined,
    eventsError: !isUsingCachedData ? events.error : undefined,
    eventsFetching: !isUsingCachedData && events.fetching,
    fetching,
    loading,
    range,
    refetchBillingData: async () => {
      if (!access.billing) return;
      await client
        .query(GetCurrentPlanDocument, {}, { requestPolicy: 'network-only' })
        .toPromise();
      refetchCurrentPlan({ requestPolicy: 'network-only' });
    },
  };
}
