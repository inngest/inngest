import FunctionRunRateLimitChart from '@/components/Functions/FunctionRateLimitChart';
import type { UsageMetrics } from '@/components/Functions/FunctionRunsChart';
import FunctionRunsChart from '@/components/Functions/FunctionRunsChart';
import FunctionThroughputChart from '@/components/Functions/FunctionThroughputChart';
import SDKRequestThroughputChart from '@/components/Functions/SDKRequestThroughput';
import StepBacklogChart from '@/components/Functions/StepBacklogChart';
import StepsRunningChart from '@/components/Functions/StepsRunningChart';
import LoadingIcon from '@/components/Icons/LoadingIcon';
import { useFunction, useFunctionUsage } from '@/queries';
import { useCanQuery } from '@/queries/usePermissions';
import { pathCreator } from '@/utils/urls';
import { useAccountFeatures } from '@/utils/useAccountFeatures';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import type { RangeChangeProps } from '@inngest/components/DatePicker/RangePicker';
import { TimeFilter } from '@inngest/components/Filter/TimeFilter';
import { useCalculatedStartTime } from '@inngest/components/hooks/useCalculatedStartTime';
import * as Sentry from '@sentry/tanstackstart-react';

import {
  useBatchedSearchParams,
  useSearchParam,
} from '@inngest/components/hooks/useSearchParams';
import { cn } from '@inngest/components/utils/classNames';
import {
  durationToString,
  parseDuration,
} from '@inngest/components/utils/date';
import { FunctionConfiguration } from '@inngest/components/FunctionConfiguration';

import { createFileRoute } from '@tanstack/react-router';
import { useMemo, useCallback } from 'react';

const DEFAULT_TIME = '1d';

export const Route = createFileRoute('/_authed/env/$envSlug/functions/$slug/')({
  component: RouteComponent,
});

function RouteComponent() {
  const { slug, envSlug } = Route.useParams();
  const [lastDays] = useSearchParam('last');
  const [startTime] = useSearchParam('start');
  const [endTime] = useSearchParam('end');

  const batchUpdate = useBatchedSearchParams();

  /* The start date comes from either the absolute start time or the relative time */
  const calculatedStartTime = useCalculatedStartTime({
    lastDays,
    startTime,
    defaultTime: DEFAULT_TIME,
  });
  const currentTime = useMemo(() => new Date(), [endTime]);

  const handleDaysChange = useCallback(
    (range: RangeChangeProps) => {
      batchUpdate({
        last:
          range.type === 'relative' ? durationToString(range.duration) : null,
        start: range.type === 'absolute' ? range.start.toISOString() : null,
        end: range.type === 'absolute' ? range.end.toISOString() : null,
      });
    },
    [batchUpdate],
  );

  const features = useAccountFeatures();
  const canReadMetrics = useCanQuery('metrics:read:get');
  const functionSlug = decodeURIComponent(slug);
  const [{ data, fetching: isFetchingFunction }] = useFunction({
    functionSlug,
  });
  const function_ = data?.workspace.workflow;

  const [{ data: usage }] = useFunctionUsage({
    functionSlug,
    startTime: calculatedStartTime.toISOString(),
    endTime: endTime ?? currentTime.toISOString(),
  });

  if (isFetchingFunction) {
    return (
      <div className="flex h-full w-full items-center justify-center">
        <LoadingIcon />
      </div>
    );
  }

  if (!function_) {
    return (
      <>
        <div className="mt-4 flex place-content-center">
          <Alert severity="warning">
            Function not yet deployed to this environment
          </Alert>
        </div>
      </>
    );
  }

  const usageMetrics: UsageMetrics | undefined = usage?.reduce(
    (acc, u) => {
      acc.totalRuns += u.values.totalRuns;
      acc.totalFinished += u.values.totalFinished;
      acc.totalFailures += u.values.failures;
      return acc;
    },
    {
      totalRuns: 0,
      totalFinished: 0,
      totalFailures: 0,
    },
  );

  const failureRate = !usageMetrics?.totalFinished
    ? '0.00'
    : (
        ((usageMetrics.totalFailures || 0) /
          (usageMetrics.totalFinished || 0)) *
        100
      ).toFixed(2);

  const app = function_.app;
  let billingUrl = pathCreator.billing({
    tab: 'plans',
    ref: 'concurrency-limit-popover',
  });

  return (
    <>
      <div className="grid-cols-dashboard bg-canvasSubtle grid min-h-0 flex-1">
        {canReadMetrics ? (
          <main className="col-span-3 overflow-y-auto">
            <div className="border-subtle flex items-center justify-between border-b px-5 py-4">
              <div className="flex gap-14">
                <div className="inline-flex gap-3">
                  <h3 className="text-subtle inline-flex items-center gap-2 font-medium">
                    Runs volume
                  </h3>
                  <span className="text-xl font-medium ">
                    {usageMetrics?.totalRuns.toLocaleString(undefined, {
                      notation: 'compact',
                      compactDisplay: 'short',
                    })}
                  </span>
                </div>
                <div className="inline-flex gap-3">
                  <h3 className="text-subtle inline-flex items-center gap-2 font-medium">
                    Failure rate
                  </h3>
                  <span
                    className={cn(
                      'text-xl font-medium',
                      failureRate === '0.00' ? 'text-subtle' : 'text-error',
                    )}
                  >{`${failureRate}%`}</span>
                </div>
              </div>
              <div className="flex items-center gap-4">
                <TimeFilter
                  defaultValue={
                    lastDays
                      ? {
                          type: 'relative',
                          duration: parseDuration(lastDays),
                        }
                      : startTime && endTime
                      ? {
                          type: 'absolute',
                          start: new Date(startTime),
                          end: new Date(endTime),
                        }
                      : {
                          type: 'relative',
                          duration: parseDuration(DEFAULT_TIME),
                        }
                  }
                  daysAgoMax={features.data?.history ?? 7}
                  onDaysChange={handleDaysChange}
                />
              </div>
            </div>
            <FunctionRunsChart
              functionSlug={functionSlug}
              startTime={calculatedStartTime.toISOString()}
              endTime={endTime ?? currentTime.toISOString()}
            />
            <FunctionThroughputChart
              functionSlug={functionSlug}
              startTime={calculatedStartTime.toISOString()}
              endTime={endTime ?? currentTime.toISOString()}
            />
            <StepsRunningChart
              functionSlug={functionSlug}
              startTime={calculatedStartTime.toISOString()}
              endTime={endTime ?? currentTime.toISOString()}
            />
            <StepBacklogChart
              functionSlug={functionSlug}
              startTime={calculatedStartTime.toISOString()}
              endTime={endTime ?? currentTime.toISOString()}
            />
            <SDKRequestThroughputChart
              functionSlug={functionSlug}
              startTime={calculatedStartTime.toISOString()}
              endTime={endTime ?? currentTime.toISOString()}
            />
            <FunctionRunRateLimitChart
              functionSlug={functionSlug}
              startTime={calculatedStartTime.toISOString()}
              endTime={endTime ?? currentTime.toISOString()}
            />
          </main>
        ) : (
          <div className="text-subtle col-span-3 p-5 text-sm">
            You need access to metrics to see these charts.
          </div>
        )}
        <aside className="border-subtle bg-canvasSubtle overflow-y-auto">
          <Sentry.ErrorBoundary
            fallback={({ error, resetError }) => (
              <div className="flex items-center justify-center">
                <div className="rounded-md p-4">
                  <h2>Something went wrong!</h2>
                  <div className="bg-canvasBase my-6 overflow-auto rounded-md p-2">
                    {(error as Error).toString()}
                  </div>
                  <Button
                    onClick={
                      // Attempt to recover by trying to re-render the segment
                      () => resetError()
                    }
                    label="Try again"
                    kind="secondary"
                  />
                </div>
              </div>
            )}
          >
            <div className="bg-canvasBase h-full overflow-y-auto">
              <FunctionConfiguration
                inngestFunction={function_}
                deployCreatedAt={app?.latestSync?.lastSyncedAt}
                getAppLink={
                  app
                    ? () =>
                        pathCreator.app({
                          envSlug,
                          externalAppID: app.externalID,
                        })
                    : undefined
                }
                getBillingUrl={() => billingUrl}
                getEventLink={(eventName) =>
                  pathCreator.eventType({
                    envSlug: envSlug,
                    eventName,
                  })
                }
                getFunctionLink={(functionSlug) =>
                  pathCreator.function({
                    envSlug: envSlug,
                    functionSlug,
                  })
                }
              />
            </div>
          </Sentry.ErrorBoundary>
        </aside>
      </div>
    </>
  );
}
