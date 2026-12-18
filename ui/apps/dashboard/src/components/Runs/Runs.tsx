import { forwardRef, useCallback, useImperativeHandle, useMemo } from 'react';
import { InfiniteScrollTrigger } from '@inngest/components/InfiniteScrollTrigger/InfiniteScrollTrigger';
import { RunsPage } from '@inngest/components/RunsPage/RunsPage';
import { useCalculatedStartTime } from '@inngest/components/hooks/useCalculatedStartTime';
import {
  useBooleanSearchParam,
  useSearchParam,
  useStringArraySearchParam,
} from '@inngest/components/hooks/useSearchParams';
import { CombinedError, useQuery } from 'urql';

import { useEnvironment } from '@/components/Environments/environment-context';
import { renderRunAIDebug } from '@/components/RunDetails/RunAIDebug';
import { useGetTrigger } from '@/components/RunDetails/useGetTrigger';
import { RunsOrderByField } from '@/gql/graphql';
import { usePermissions } from '@/queries/usePermissions';
import { useFunction } from '@/queries/functions';
import { useAccountFeatures } from '@/utils/useAccountFeatures';
import { RunAIAssist } from './AIAssist/RunAIAssist';
import {
  AppFilterDocument,
  CountRunsDocument,
  FunctionRunFilterDocument,
} from './queries';
import { decodeRunsFrontier, getRestAppIDs, RunsAPIError } from './restRuns';
import { runsInsightsHref } from './runsInsights';
import { useRunsPagination } from './useRunsPagination';
import { toRunStatuses, toTimeField } from './utils';

export const DEFAULT_POLL_INTERVAL = 1000;

export type RefreshRunsRef = {
  refresh: () => void;
};

type FnProps = {
  functionSlug: string;
  scope: 'fn';
};

type EnvProps = {
  functionSlug?: undefined;
  scope: 'env';
};

type Props = FnProps | EnvProps;

const parseCelSearchError = (error: CombinedError | Error | undefined) => {
  // REST returns Error subclasses while URQL returns CombinedError. Check each
  // shape before reading transport-specific fields.
  if (
    error instanceof RunsAPIError &&
    (error.code === 'expression_invalid' || error.code === 'query_too_long')
  ) {
    return error;
  }
  if (!(error instanceof CombinedError)) return;
  return error.graphQLErrors.find(
    (item) => item.extensions.code === 'expression_invalid',
  );
};

export const Runs = forwardRef<RefreshRunsRef, Props>(function Runs(
  { functionSlug, scope }: Props,
  ref,
) {
  const env = useEnvironment();

  const can = usePermissions();
  const needsFilter =
    scope === 'fn' && !(can('apps:read:get') && can('apps:read:get_sync'));
  const fullFunction = useFunction({
    functionSlug: functionSlug ?? '',
    pause: scope !== 'fn' || needsFilter,
  });

  const canListApps = can('apps:read:list');
  const [appsRes, appsRefetch] = useQuery({
    pause: scope === 'fn' || !canListApps,
    query: AppFilterDocument,
    variables: { envSlug: env.slug },
  });

  const filter = useQuery({
    pause: !needsFilter,
    query: FunctionRunFilterDocument,
    variables: { environmentID: env.id, slug: functionSlug ?? '' },
  });
  const [
    { data: functionData, error: functionError, fetching: isFunctionLoading },
    functionRefetch,
  ] = needsFilter ? filter : fullFunction;
  const functionAppID = needsFilter
    ? filter[0].data?.workspace.workflow?.appExternalID ?? undefined
    : fullFunction[0].data?.workspace.workflow?.app?.externalID;

  const [filterApp] = useStringArraySearchParam('filterApp');
  const appIDs = canListApps ? filterApp : undefined;
  const [rawFilteredStatus] = useStringArraySearchParam('filterStatus');
  const [rawTimeField = RunsOrderByField.QueuedAt] =
    useSearchParam('timeField');
  const [lastDays] = useSearchParam('last');
  const [startTime] = useSearchParam('start');
  const [endTime] = useSearchParam('end');
  const [search] = useSearchParam('search');
  const [excludeDeferred = false] = useBooleanSearchParam('excludeDeferred');

  const timeField = toTimeField(rawTimeField) ?? RunsOrderByField.QueuedAt;

  /* The start date comes from either the absolute start time or the relative time */
  const calculatedStartTime = useCalculatedStartTime({ lastDays, startTime });

  const getTrigger = useGetTrigger();
  const features = useAccountFeatures();

  const filteredStatus = useMemo(() => {
    return toRunStatuses(rawFilteredStatus ?? []);
  }, [rawFilteredStatus]);

  // TODO: Once REST is fully rolled out, store external app IDs in filterApp
  // and remove this translation, even though that will break old bookmarks.
  const restAppIDs = useMemo(
    () => getRestAppIDs(appIDs, appsRes.data?.env?.apps),
    [appIDs, appsRes.data?.env?.apps],
  );

  const environment = useEnvironment();

  const commonQueryVars = useMemo(
    () => ({
      appIDs: appIDs ?? null,
      restAppIDs,
      environmentID: environment.id,
      functionSlug: functionSlug ?? null,
      startTime: calculatedStartTime.toISOString(),
      endTime: endTime ?? null,
      status: filteredStatus.length > 0 ? filteredStatus : null,
      timeField,
      celQuery: search,
      isDeferred: excludeDeferred ? false : null,
      environmentSlug: environment.slug,
      functionAppID: functionAppID ?? null,
    }),
    [
      appIDs,
      restAppIDs,
      environment.id,
      functionSlug,
      calculatedStartTime,
      endTime,
      filteredStatus,
      timeField,
      search,
      excludeDeferred,
      environment.slug,
      functionAppID,
    ],
  );

  const isRestRunsMetadataLoading =
    (scope === 'env' && restAppIDs === undefined && appsRes.fetching) ||
    (scope === 'fn' &&
      commonQueryVars.functionAppID === null &&
      isFunctionLoading);
  let metadataError: Error | undefined;
  if (!isRestRunsMetadataLoading) {
    if (scope === 'env' && restAppIDs === undefined) {
      metadataError = appsRes.error ?? new Error('Unable to load app metadata');
    } else if (scope === 'fn' && commonQueryVars.functionAppID === null) {
      metadataError =
        functionError ?? new Error('Unable to load function metadata');
    }
  }
  const pauseRuns = isRestRunsMetadataLoading || metadataError !== undefined;

  // Use the new hook to manage pagination
  const {
    runs,
    isLoadingInitial,
    isLoadingMore,
    hasNextPage,
    loadMore,
    reset,
    error: paginationError,
    progressiveSearch,
  } = useRunsPagination({
    commonQueryVars,
    pause: pauseRuns,
  });

  const [countRes, countRefetch] = useQuery({
    pause: pauseRuns || Boolean(search),
    query: CountRunsDocument,
    requestPolicy: 'network-only',
    variables: commonQueryVars,
  });

  const searchError = parseCelSearchError(paginationError || countRes.error);

  let totalCount = undefined;
  if (!countRes.fetching) {
    // Only set the total count if the count query has finished loading since we
    // don't want to render stale data
    totalCount = countRes.data?.environment.runs.totalCount;
  }

  const onScrollToTop = useCallback(() => {
    // Not needed with new hook, but keeping for compatibility
  }, []);

  const onRefresh = useCallback(() => {
    if (metadataError) {
      const refetch = scope === 'fn' ? functionRefetch : appsRefetch;
      refetch({ requestPolicy: 'network-only' });
    }
    reset();
    if (!search) countRefetch();
  }, [
    appsRefetch,
    countRefetch,
    functionRefetch,
    metadataError,
    reset,
    scope,
    search,
  ]);

  useImperativeHandle(ref, () => ({
    refresh: () => {
      onRefresh();
    },
  }));

  const functionInsightsSlug = functionData?.workspace.workflow?.slug;
  const insightsHref =
    scope === 'fn' && !functionInsightsSlug
      ? undefined
      : runsInsightsHref({
          envSlug: environment.slug,
          celQuery: search ?? '',
          functionSlug: scope === 'fn' ? functionInsightsSlug ?? null : null,
        });

  return (
    <RunsPage
      renderRunAction={renderRunAIDebug}
      toolbarActions={
        <RunAIAssist
          key={`${environment.id}:${functionSlug ?? 'env'}`}
          scope={scope}
          environmentSlug={environment.slug}
          environmentID={environment.id}
          apps={appsRes.data?.env?.apps}
          functionAppID={functionAppID}
          functionSlug={
            scope === 'fn' ? functionData?.workspace.workflow?.slug : undefined
          }
          metadataLoading={isRestRunsMetadataLoading}
          metadataError={Boolean(metadataError)}
          onRetry={onRefresh}
        />
      }
      apps={appsRes.data?.env?.apps.map((app) => ({
        id: app.id,
        name: app.externalID,
      }))}
      data={runs}
      features={{
        history: features.data?.history ?? 7,
        isDeferred: true,
      }}
      hasMore={hasNextPage}
      isLoadingInitial={metadataError ? false : isLoadingInitial}
      isLoadingMore={metadataError ? false : isLoadingMore}
      onRefresh={onRefresh}
      onScrollToTop={onScrollToTop}
      getTrigger={getTrigger}
      functionIsPaused={functionData?.workspace.workflow?.isPaused ?? false}
      scope={scope}
      totalCount={totalCount}
      searchError={searchError}
      error={metadataError ?? paginationError}
      progressiveSearch={
        progressiveSearch
          ? {
              ...progressiveSearch,
              searchedThrough: decodeRunsFrontier(
                progressiveSearch.cursor,
                timeField,
              ),
              insightsHref,
            }
          : undefined
      }
      pollInterval={DEFAULT_POLL_INTERVAL}
      infiniteScrollTrigger={(containerRef) => (
        <InfiniteScrollTrigger
          onIntersect={loadMore}
          hasMore={hasNextPage}
          isLoading={isLoadingInitial || isLoadingMore}
          root={containerRef}
        />
      )}
    />
  );
});
