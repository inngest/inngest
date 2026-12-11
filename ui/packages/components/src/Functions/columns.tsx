import MiniStackedBarChart from '@inngest/components/Chart/MiniStackedBarChart';
import { HorizontalPillList, Pill, PillContent } from '@inngest/components/Pill';
import { Skeleton } from '@inngest/components/Skeleton/Skeleton';
import { NumberCell, TextCell } from '@inngest/components/Table';
import { Tooltip, TooltipContent, TooltipTrigger } from '@inngest/components/Tooltip';
import { getHumanReadableCron } from '@inngest/components/hooks/useCron';
import { type Function } from '@inngest/components/types/function';
import { TriggerTypes } from '@inngest/components/types/trigger';
import { cn } from '@inngest/components/utils/classNames';
import { RiHourglassLine, RiInformationLine, RiPauseCircleLine } from '@remixicon/react';
import { createColumnHelper, type Row } from '@tanstack/react-table';

import { FunctionsTable } from './FunctionsTable';
import { useFunctionVolume } from './useFunctionVolume';

const columnHelper = createColumnHelper<Function>();

const volumeLegend = [
  ['Completed runs', 'bg-primary-xSubtle'],
  ['Concurrency limit hit', 'bg-accent-xSubtle dark:bg-accent-xIntense'],
  ['Failed runs', 'bg-tertiary-subtle'],
] as const;

const columnsIDs = ['name', 'functions', 'usage'] as const;
export type ColumnID = (typeof columnsIDs)[number];
export function isColumnID(value: unknown): value is ColumnID {
  return columnsIDs.includes(value as ColumnID);
}

// Ensure that the column ID is valid at compile time
function ensureColumnID(id: ColumnID): ColumnID {
  return id;
}

function FailureRateCell({
  functionID,
  getFunctionVolume,
}: {
  functionID: string;
  getFunctionVolume: React.ComponentProps<typeof FunctionsTable>['getFunctionVolume'];
}) {
  const { data, isLoading } = useFunctionVolume(functionID, getFunctionVolume);

  if (isLoading) {
    return <Skeleton className="my-2 block h-3 w-32" />;
  }

  if (data?.failureRate === 0 || !data?.failureRate) {
    return (
      <TextCell>
        <span className="text-light">—</span>
      </TextCell>
    );
  }

  return (
    <TextCell>
      <span className="text-tertiary-intense">{data.failureRate}%</span>
    </TextCell>
  );
}

function UsageCell({
  fitToWidth,
  functionID,
  getFunctionVolume,
}: {
  fitToWidth: boolean;
  functionID: string;
  getFunctionVolume: React.ComponentProps<typeof FunctionsTable>['getFunctionVolume'];
}) {
  const { data, isLoading } = useFunctionVolume(functionID, getFunctionVolume);

  if (isLoading) return <Skeleton className="my-2 block h-3 w-48" />;
  if (!data || !data.usage) return <TextCell>—</TextCell>;

  return (
    <div className="flex items-center">
      <div className={fitToWidth ? 'w-14 shrink-0' : 'w-16'}>
        <NumberCell
          value={data.usage.totalVolume}
          term={data.usage.totalVolume === 1 ? 'run' : 'runs'}
        />
      </div>
      <Tooltip delayDuration={1000}>
        <TooltipTrigger asChild>
          <div className={cn('[&_*]:cursor-pointer', fitToWidth && 'min-w-0 max-w-40 flex-1')}>
            <MiniStackedBarChart
              className={fitToWidth ? 'w-full' : undefined}
              data={data.usage.dailyVolumeSlots}
            />
          </div>
        </TooltipTrigger>
        <TooltipContent className="space-y-2 p-3 text-xs" side="bottom">
          <div className="font-medium">Runs volume over 24h</div>
          {volumeLegend.map(([label, color]) => (
            <div className="flex items-center gap-2" key={label}>
              <span className={cn('h-2 w-2 rounded-full', color)} />
              <span>{label}</span>
            </div>
          ))}
        </TooltipContent>
      </Tooltip>
    </div>
  );
}

function StatusIcon({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span aria-label={label} className="flex shrink-0">
          {children}
        </span>
      </TooltipTrigger>
      <TooltipContent>{label}</TooltipContent>
    </Tooltip>
  );
}

export function useColumns({
  pathCreator,
  getFunctionVolume,
  fitToWidth = false,
}: {
  fitToWidth?: boolean;
  pathCreator: React.ComponentProps<typeof FunctionsTable>['pathCreator'];
  getFunctionVolume: React.ComponentProps<typeof FunctionsTable>['getFunctionVolume'];
}) {
  const columns = [
    columnHelper.accessor('name', {
      cell: ({ row }: { row: Row<Function> }) => {
        const name = row.original.name;
        const { isPaused, isArchived, isDraining } = row.original;

        return (
          <div className="flex items-center gap-2" title={fitToWidth ? name : undefined}>
            <div
              className={cn(
                'mx-1 h-2.5 w-2.5 shrink-0 rounded-full',
                isArchived
                  ? 'bg-surfaceMuted'
                  : isPaused
                  ? 'bg-accent-subtle'
                  : 'bg-primary-moderate'
              )}
            />
            <TextCell>{name}</TextCell>
            {isPaused && !isArchived && (
              <StatusIcon label="Paused">
                <RiPauseCircleLine className="text-warning h-4 w-4" />
              </StatusIcon>
            )}
            {isDraining && !isArchived && (
              <StatusIcon label="Draining">
                <RiHourglassLine className="text-warning h-4 w-4" />
              </StatusIcon>
            )}
          </div>
        );
      },
      header: 'Function name',
      enableSorting: false,
      id: ensureColumnID('name'),
    }),
    columnHelper.accessor('triggers', {
      cell: (props) => {
        const triggers = props.getValue();
        return (
          <HorizontalPillList
            alwaysVisibleCount={2}
            pills={triggers.map((trigger) => {
              return (
                <Pill
                  appearance="outlined"
                  href={
                    trigger.type === TriggerTypes.Event
                      ? pathCreator.eventType({
                          eventName: trigger.value,
                        })
                      : undefined
                  }
                  key={trigger.type + trigger.value}
                >
                  {trigger.type === TriggerTypes.Cron ? (
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <span>
                          <PillContent type={trigger.type}>{trigger.value}</PillContent>
                        </span>
                      </TooltipTrigger>
                      <TooltipContent>{getHumanReadableCron(trigger.value)}</TooltipContent>
                    </Tooltip>
                  ) : (
                    <PillContent type={trigger.type}>{trigger.value}</PillContent>
                  )}
                </Pill>
              );
            })}
          />
        );
      },
      header: 'Triggers',
    }),
    columnHelper.accessor('app', {
      cell: (info) => {
        const appExternalID = info.getValue()?.externalID;
        const appName = info.getValue()?.name;
        if (!appExternalID) {
          return null;
        }

        return (
          <div className="flex items-center">
            <Pill
              appearance="outlined"
              href={pathCreator.app({
                externalAppID: appExternalID,
              })}
            >
              <PillContent type="APP">{appName || appExternalID}</PillContent>
            </Pill>
          </div>
        );
      },
      header: 'App',
    }),
    columnHelper.accessor('failureRate', {
      cell: (info) => {
        const functionID = info.row.original.id;
        return <FailureRateCell functionID={functionID} getFunctionVolume={getFunctionVolume} />;
      },
      header: 'Failure rate (24hr)',
    }),

    columnHelper.accessor('usage', {
      cell: (info) => {
        const functionID = info.row.original.id;
        return (
          <UsageCell
            fitToWidth={fitToWidth}
            functionID={functionID}
            getFunctionVolume={getFunctionVolume}
          />
        );
      },
      header: () => (
        <div className="flex items-center gap-1">
          <span>Volume (24h)</span>
          <Tooltip>
            <TooltipTrigger>
              <RiInformationLine className="text-subtle h-3.5 w-3.5" />
            </TooltipTrigger>
            <TooltipContent>
              Highlighted bars show when this function reached its concurrency limit.
            </TooltipContent>
          </Tooltip>
        </div>
      ),
      enableSorting: false,
      id: ensureColumnID('usage'),
    }),
  ];

  return columns;
}
