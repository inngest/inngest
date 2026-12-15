import type { RangeChangeProps } from '@inngest/components/DatePicker/RangePicker';
import { Error } from '@inngest/components/Error/Error';
import EntityFilter from '@inngest/components/Filter/EntityFilter';
import { TimeFilter } from '@inngest/components/Filter/TimeFilter';
import { Skeleton } from '@inngest/components/Skeleton/Skeleton';
import {
  useBatchedSearchParams,
  useBooleanSearchParam,
  useSearchParam,
  useStringArraySearchParam,
} from '@inngest/components/hooks/useSearchParams';
import {
  durationToString,
  parseDuration,
  subtractDuration,
  toDate,
  type DurationType,
} from '@inngest/components/utils/date';
import { useQuery } from 'urql';
import { useCanQuery } from '@/queries/usePermissions';

import { graphql } from '@/gql';
import { GetHistoryLimitDocument, MetricsScope } from '@/gql/graphql';
import { MetricsOverview } from './Overview';
import { MetricsVolume } from './Volume';
import { convertLookup } from './utils';

export type EntityType = {
  id: string;
  name: string;
  slug?: string;
  app?: {
    id: string;
    name: string;
  } | null;
  appID?: string;
};

export type EntityLookup = { [id: string]: EntityType };

export type MetricsFilters = {
  from: Date;
  until?: Date;
  selectedApps?: string[];
  selectedFns?: string[];
  autoRefresh?: boolean;
  entities: EntityLookup;
  functions: EntityLookup;
  scope: MetricsScope;
};

export const DEFAULT_DURATION = { hours: 24 };

const getFrom = (start?: Date, duration?: DurationType | '') =>
  start || subtractDuration(new Date(), duration ? duration : DEFAULT_DURATION);

const getDefaultRange = (
  start?: Date,
  end?: Date,
  duration?: DurationType | '',
) =>
  start && end
    ? {
        type: 'absolute' as const,
        start: start,
        end: end,
      }
    : {
        type: 'relative' as const,
        duration: duration ? duration : DEFAULT_DURATION,
      };

const MetricsLookupDocument = graphql(`
  query MetricsLookups($envSlug: String!, $page: Int, $pageSize: Int, $withApps:Boolean!, $withFunctions:Boolean!, $withAppDetails:Boolean!) {
    envBySlug(slug: $envSlug) {
      apps @include(if: $withApps) {
        externalID
        id
        name
        isArchived
        functions @include(if: $withFunctions) {
          id
        }
      }
      workflows @include(if: $withFunctions) @paginated(perPage: $pageSize, page: $page) {
        data {
          name
          id
          slug
          app @include(if: $withAppDetails) {
            id
            name
          }
        }
        page {
          page
          totalPages
          perPage
        }
      }
    }
  }
`);

const AccountConcurrencyLookupDocument = graphql(`
  query AccountConcurrencyLookup {
    account {
      marketplace
      entitlements: ents {
        concurrency {
          limit
        }
      }
    }
  }
`);

export const Dashboard = ({ envSlug }: { envSlug: string }) => {
  const [selectedApps, setApps, removeApps] = useStringArraySearchParam('apps');
  const [selectedFns, setFns, removeFns] = useStringArraySearchParam('fns');
  const [start] = useSearchParam('start');
  const [end] = useSearchParam('end');
  const [duration] = useSearchParam('duration');
  const [autoRefresh] = useBooleanSearchParam('autoRefresh');
  const batchUpdate = useBatchedSearchParams();

  const parsedDuration = duration && parseDuration(duration);
  const parsedStart = toDate(start);
  const parsedEnd = toDate(end);

  const withApps = useCanQuery('apps:read:list');
  const withFunctions = useCanQuery('functions:read:list');
  const withAppDetails = useCanQuery('apps:read:get');
  const withAccount = useCanQuery('accounts:read:get');
  const page = 1;
  //
  // TODO: handle more
  const pageSize = 1000;
  const [{ data, fetching, error }] = useQuery({
    query: MetricsLookupDocument,
    pause: !withApps && !withFunctions,
    variables: {
      envSlug,
      page,
      pageSize,
      withApps,
      withFunctions,
      withAppDetails,
    },
  });

  const [{ data: accountData }] = useQuery({
    query: GetHistoryLimitDocument,
  });

  const [{ data: accountConcurrencyLimitRes }] = useQuery({
    query: AccountConcurrencyLookupDocument,
    pause: !withAccount,
  });

  const apps = data?.envBySlug?.apps
    ?.filter(({ isArchived }) => isArchived === false)
    .map((app: { id: string; externalID: string; name: string }) => ({
      id: app.id,
      name: app.name,
    }));

  const functions = data?.envBySlug?.workflows?.data;
  const functionsFromApps = data?.envBySlug?.apps?.flatMap((app) =>
    (app.functions ?? []).map((fn) => ({
      id: fn.id,
      name: fn.id,
      appID: app.id,
    })),
  );

  const logRetention = accountData?.account.historyLimit || 7;
  const concurrencyLimit =
    accountConcurrencyLimitRes?.account.entitlements.concurrency.limit;
  const isMarketplace = Boolean(
    accountConcurrencyLimitRes?.account.marketplace,
  );

  const envLookup =
    apps?.length !== 1 && !selectedApps?.length && !selectedFns?.length;
  const mappedFunctions = {
    ...convertLookup(functionsFromApps),
    ...convertLookup(functions),
  };
  const mappedApps = convertLookup(apps);
  const mappedEntities = envLookup ? mappedApps : mappedFunctions;

  error && console.error('Error fetcthing metrics lookup data', error);

  return (
    <div className="flex h-full w-full flex-col">
      <div className="bg-canvasBase flex flex-row items-center gap-1.5 px-3 py-[9px]">
        <TimeFilter
          defaultValue={getDefaultRange(parsedStart, parsedEnd, parsedDuration)}
          daysAgoMax={logRetention}
          onDaysChange={(range: RangeChangeProps) => {
            batchUpdate({
              duration:
                range.type === 'relative'
                  ? durationToString(range.duration)
                  : null,
              start:
                range.type === 'absolute' ? range.start.toISOString() : null,
              end: range.type === 'absolute' ? range.end.toISOString() : null,
            });
          }}
        />
        {fetching ? (
          <Skeleton className="block h-6 w-60" />
        ) : (
          <>
            {withApps && (
              <EntityFilter
                type="app"
                onFilterChange={(apps) =>
                  apps.length ? setApps(apps) : removeApps()
                }
                selectedEntities={selectedApps || []}
                entities={apps || []}
              />
            )}
            {withFunctions && (
              <EntityFilter
                type="function"
                onFilterChange={(fns) =>
                  fns.length ? setFns(fns) : removeFns()
                }
                selectedEntities={selectedFns || []}
                entities={functions || []}
              />
            )}
          </>
        )}
      </div>
      {error && (
        <Error message="There was an error fetching metrics filter data." />
      )}
      <div className="bg-canvasBase px-4">
        <MetricsOverview
          from={getFrom(parsedStart, parsedDuration)}
          until={parsedEnd}
          selectedApps={selectedApps}
          selectedFns={selectedFns}
          autoRefresh={autoRefresh}
          entities={mappedEntities}
          functions={mappedFunctions}
          scope={envLookup ? MetricsScope.App : MetricsScope.Fn}
        />
      </div>
      <div className="bg-canvasBase px-4 pb-6">
        <MetricsVolume
          from={getFrom(parsedStart, parsedDuration)}
          until={parsedEnd}
          selectedApps={selectedApps}
          selectedFns={selectedFns}
          autoRefresh={autoRefresh}
          entities={mappedEntities}
          functions={mappedFunctions}
          scope={envLookup ? MetricsScope.App : MetricsScope.Fn}
          concurrencyLimit={concurrencyLimit}
          isMarketplace={isMarketplace}
        />
      </div>
    </div>
  );
};
