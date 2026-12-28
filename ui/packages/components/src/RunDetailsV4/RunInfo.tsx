import { useState } from 'react';
import { RiArrowRightSLine } from '@remixicon/react';

import {
  ElementWrapper,
  IDElement,
  LinkElement,
  OptimisticElementWrapper,
  SkeletonElement,
  TextElement,
  TimeElement,
} from '../DetailsCard/Element';
import { Link } from '../Link';
import type { Run as InitialRunData } from '../RunsPage/types';
import { usePathCreator } from '../SharedContext/usePathCreator';
import { toMaybeDate } from '../utils/date';
import { isLazyDone, type Lazy } from '../utils/lazyLoad';
import { Actions } from './Actions';
import { Nav } from './Nav';
import { formatDuration, getScheduledFor } from './runDetailsUtils';

type Props = {
  standalone: boolean;
  className?: string;
  initialRunData?: InitialRunData;
  run: Lazy<Run>;
  runID: string;
  isDurableEndpoint?: boolean;
  readOnly?: boolean;
  additionalAction?: React.ReactNode;
};

type Run = {
  app?: {
    externalID: string;
    name: string;
  };
  fn?: {
    id: string;
    name: string;
    slug: string;
  };
  id: string;
  trace: {
    childrenSpans?: unknown[];
    endedAt: string | null;
    queuedAt: string;
    scheduledAt?: string | null;
    startedAt: string | null;
    status: string;
    stepID?: string | null;
    debugSessionID?: string | null;
  };
};

export const RunInfo = ({
  initialRunData,
  run,
  runID,
  standalone,
  isDurableEndpoint,
  readOnly,
  additionalAction,
}: Props) => {
  const [expanded, setExpanded] = useState(true);
  const allowCancel = isLazyDone(run) && !Boolean(run.trace.endedAt);
  const scheduledFor = isLazyDone(run)
    ? getScheduledFor(run.trace.queuedAt, run.trace.scheduledAt)
    : null;
  const { pathCreator } = usePathCreator();

  return (
    <div className="flex flex-col gap-2">
      <div className="flex h-11 w-full flex-row items-center justify-between border-none">
        <div className="text-basis flex items-center justify-start gap-2">
          <div
            className="flex cursor-pointer items-center gap-2"
            onClick={() => setExpanded(!expanded)}
          >
            <RiArrowRightSLine
              className={`shrink-0 transition-transform duration-[250ms] ${
                expanded ? 'rotate-90' : ''
              }`}
            />
            {isLazyDone(run) ? (
              <span className="text-basis text-sm font-normal">
                {run.fn?.name ?? 'Run details'}
              </span>
            ) : (
              <SkeletonElement />
            )}
          </div>

          {isLazyDone(run) && (
            <Nav standalone={standalone} functionSlug={run.fn?.slug} runID={runID} />
          )}
        </div>

        {!readOnly && (
          <div className="flex items-center gap-2">
            {additionalAction}
            <Actions
              runID={runID}
              fnID={isLazyDone(run) ? run.fn?.id : undefined}
              allowCancel={allowCancel}
              isDurableEndpoint={isDurableEndpoint}
            />
          </div>
        )}
      </div>

      {expanded && (
        <div className="flex flex-row flex-wrap items-center justify-start gap-x-10 gap-y-4">
          <ElementWrapper label="Run ID">
            {standalone ? (
              <IDElement>{runID}</IDElement>
            ) : (
              <Link href={pathCreator.runPopout({ runID })} className="font-mono">
                {runID}
              </Link>
            )}
          </ElementWrapper>

          <OptimisticElementWrapper
            label="App"
            lazy={run}
            initial={initialRunData}
            optimisticChildren={(initialRun: InitialRunData) => <>{initialRun.app.name}</>}
          >
            {(run: Run) => {
              if (!run.app) return <TextElement>Unavailable</TextElement>;
              return (
                <LinkElement href={pathCreator.app({ externalAppID: run.app.externalID })}>
                  {run.app.name}
                </LinkElement>
              );
            }}
          </OptimisticElementWrapper>

          <OptimisticElementWrapper
            label="Function"
            lazy={run}
            initial={initialRunData}
            optimisticChildren={(initialRun: InitialRunData) => <>{initialRun.function.name}</>}
          >
            {(run: Run) => {
              if (!run.fn) return <TextElement>Unavailable</TextElement>;
              return (
                <LinkElement href={pathCreator.function({ functionSlug: run.fn.slug })}>
                  {run.fn.name}
                </LinkElement>
              );
            }}
          </OptimisticElementWrapper>

          <OptimisticElementWrapper
            label="Duration"
            lazy={run}
            initial={initialRunData}
            optimisticChildren={() => <TextElement>-</TextElement>}
          >
            {(run: Run) => {
              let durationText = '-';

              const queuedAt = toMaybeDate(run.trace.queuedAt);
              if (queuedAt) {
                durationText = formatDuration(
                  (toMaybeDate(run.trace.endedAt) ?? new Date()).getTime() - queuedAt.getTime()
                );
              }

              return <TextElement>{durationText}</TextElement>;
            }}
          </OptimisticElementWrapper>

          <OptimisticElementWrapper
            label="Queued at"
            lazy={run}
            initial={initialRunData}
            optimisticChildren={(initialRun: InitialRunData) =>
              initialRun.queuedAt ? (
                <TimeElement date={new Date(initialRun.queuedAt)} />
              ) : (
                <TextElement>-</TextElement>
              )
            }
          >
            {(run: Run) => {
              return <TimeElement date={new Date(run.trace.queuedAt)} />;
            }}
          </OptimisticElementWrapper>

          {scheduledFor && (
            <ElementWrapper
              label="Scheduled at"
              tooltip="When this run is scheduled to start, taken from the triggering event's ts timestamp."
            >
              <TimeElement date={scheduledFor} />
            </ElementWrapper>
          )}

          <OptimisticElementWrapper
            label="Started at"
            lazy={run}
            initial={initialRunData}
            optimisticChildren={(initialRun: InitialRunData) =>
              initialRun?.status === 'QUEUED' ? <TextElement>-</TextElement> : null
            }
          >
            {(run: Run) => {
              const startedAt = toMaybeDate(run.trace.startedAt);
              if (!startedAt) {
                return <TextElement>-</TextElement>;
              }
              return <TimeElement date={startedAt} />;
            }}
          </OptimisticElementWrapper>

          <OptimisticElementWrapper
            label="Ended at"
            lazy={run}
            initial={initialRunData}
            optimisticChildren={(initialRun: InitialRunData) =>
              initialRun?.status === 'QUEUED' ? <TextElement>-</TextElement> : null
            }
          >
            {(run: Run) => {
              const endedAt = toMaybeDate(run.trace.endedAt);
              if (!endedAt) {
                return <TextElement>-</TextElement>;
              }
              return <TimeElement date={endedAt} />;
            }}
          </OptimisticElementWrapper>
        </div>
      )}
    </div>
  );
};
