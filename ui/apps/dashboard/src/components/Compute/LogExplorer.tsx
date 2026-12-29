import { useCopyToClipboard } from '@inngest/components/hooks/useCopyToClipboard';
import { ComputeTable } from './ComputeTable';
import { CopyButton } from '@inngest/components/CopyButton';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';
import { MetricTooltip } from './MetricTooltip';
import { useEffect, useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Pill } from '@inngest/components/Pill';
import {
  RiErrorWarningLine,
  RiFileList2Line,
  RiBox3Line,
  RiRefreshLine,
  RiLoopRightLine,
} from '@remixicon/react';
import { cn } from '@inngest/components/utils/classNames';
import { LogFilters, type LogFilter } from './LogFilters';
import { Filter, Search } from './Controls';

import { describeLine, histogram, type LogLine } from './logs';
import {
  useComputeLogs,
  logWindows,
  type LogWindow,
  type LogSource,
} from './useComputeLogs';

function Volume({
  lines,
  start,
  end,
}: {
  lines: LogLine[];
  start: number;
  end: number;
}) {
  const buckets = histogram(lines, start, end);
  const peak = Math.max(1, ...buckets.map((b) => b.stdout + b.stderr));
  const tick = (fraction: number) =>
    new Date(start + fraction * (end - start))
      .toISOString()
      .slice(5, 16)
      .replace('T', ' ');
  const long = end - start >= 86400000;
  return (
    <figure
      aria-label="Loaded log lines by stream"
      className="text-muted space-y-2 text-xs py-3"
    >
      <div className="flex h-16 items-end gap-0.5">
        {buckets.map(({ stdout, stderr }, i) => (
          <Tooltip key={i} delayDuration={70} disableHoverableContent>
            <TooltipTrigger asChild>
              <div className="border-subtle hover:bg-canvasSubtle flex h-full flex-1 flex-col justify-end border-b">
                <span
                  className="bg-violet-400"
                  style={{ height: (stderr / peak) * 100 + '%' }}
                />
                <span
                  className="bg-emerald-500"
                  style={{ height: (stdout / peak) * 100 + '%' }}
                />
              </div>
            </TooltipTrigger>
            <TooltipContent
              side="right"
              align="start"
              sideOffset={8}
              hasArrow={false}
              className="pointer-events-none bg-transparent p-0"
              collisionPadding={12}
            >
              <MetricTooltip
                time={
                  new Date(start + (i * (end - start)) / 60)
                    .toISOString()
                    .slice(long ? 5 : 11, 19)
                    .replace('T', ' ') +
                  ' – ' +
                  new Date(start + ((i + 1) * (end - start)) / 60)
                    .toISOString()
                    .slice(long ? 5 : 11, 19)
                    .replace('T', ' ') +
                  ' UTC'
                }
                metrics={[
                  { name: 'stdout', value: String(stdout), color: '#10b981' },
                  { name: 'stderr', value: String(stderr), color: '#a78bfa' },
                ]}
              />
            </TooltipContent>
          </Tooltip>
        ))}
      </div>
      <div className="flex justify-between">
        {[0, 0.2, 0.4, 0.6, 0.8, 1].map((t) => (
          <span key={t}>{long ? tick(t) : tick(t).slice(6)}</span>
        ))}
      </div>
      <figcaption className="flex gap-5 pt-1">
        {(['stdout', 'stderr'] as const).map((s) => (
          <span key={s}>
            <Dot stream={s} />
            {s}
          </span>
        ))}
      </figcaption>
    </figure>
  );
}
function Dot({ stream }: { stream: LogLine['stream'] }) {
  return (
    <span
      className={cn(
        'mr-1.5 inline-block h-1.5 w-1.5 rounded-full',
        stream === 'stdout' ? 'bg-emerald-500' : 'bg-violet-400',
      )}
    />
  );
}
function LogDetails({
  line,
  onFocus,
}: {
  line: LogLine;
  onFocus?: () => void;
}) {
  const { json } = describeLine(line);
  const [formatted, setFormatted] = useState(false);
  return (
    <div className="mx-8 mb-4 min-w-0 text-xs">
      <pre className="max-h-64 overflow-auto whitespace-pre-wrap leading-5 [overflow-wrap:anywhere]">
        {json && formatted
          ? JSON.stringify(JSON.parse(line.body), null, 2)
          : line.body || <span className="text-muted italic">Empty line</span>}
      </pre>{' '}
      <div className="text-muted flex flex-wrap items-center gap-x-4 gap-y-1 pt-2">
        <time dateTime={line.timestamp}>
          {line.timestamp.replace('T', ' ').replace('Z', ' UTC')}
        </time>
        {onFocus ? (
          <button className="text-link" onClick={onFocus}>
            Show only {line.instanceID}
          </button>
        ) : (
          <code>{line.instanceID}</code>
        )}
        {json && (
          <button
            className="text-link ml-auto"
            onClick={() => setFormatted(!formatted)}
          >
            {formatted ? 'Show raw' : 'Format JSON'}
          </button>
        )}
      </div>
    </div>
  );
}

function LogMessage({ line, expanded }: { line: LogLine; expanded: boolean }) {
  const { message, error } = describeLine(line);
  const { isCopying, handleCopyClick } = useCopyToClipboard();
  return (
    <div className="flex items-start gap-2">
      <code
        className={cn(
          'min-w-0 flex-1 whitespace-pre-wrap leading-5 [overflow-wrap:anywhere]',
          error && 'text-error',
        )}
      >
        {line.partial && (
          <Pill
            icon={<RiFileList2Line size={12} />}
            iconSide="left"
            className="mr-2"
          >
            Partial
          </Pill>
        )}
        {expanded
          ? 'Raw output'
          : message.length > 240
          ? message.slice(0, 240) + '…'
          : message || <span className="text-muted italic">Empty line</span>}
      </code>
      <span
        onClick={(e) => e.stopPropagation()}
        className={cn(
          'focus-within:opacity-100',
          !expanded &&
            !isCopying &&
            'opacity-0 [tr:hover_&]:opacity-100 [@media(hover:none)]:opacity-100',
        )}
      >
        <CopyButton
          size="small"
          iconOnly
          ariaLabel="Copy message"
          code={line.body}
          isCopying={isCopying}
          handleCopyClick={handleCopyClick}
        />
      </span>
    </div>
  );
}

function LogTable({
  lines,
  compact,
  long,
  onFocus,
  empty,
  onInspect,
}: {
  lines: LogLine[];
  compact: boolean;
  long: boolean;
  onFocus?: (id: string) => void;
  empty: string;
  onInspect: (inspecting: boolean) => void;
}) {
  // Equal timestamps are valid. Use position within this query's ordered pages.
  const [expanded, setExpanded] = useState<string[]>([]);
  useEffect(() => () => onInspect(false), [onInspect]);
  const rows = lines.map((line, i) => ({ line, id: String(i) }));
  type Entry = (typeof rows)[number];
  return (
    <ComputeTable
      rows={rows}
      empty={empty}
      className="[&_table]:min-w-[700px] [&_td]:text-xs [&_th:last-child]:w-full [&_tr:has(.text-error)]:bg-error"
      onOpen={({ id }) => {
        const next = expanded.includes(id)
          ? expanded.filter((i) => i !== id)
          : [...expanded, id];
        setExpanded(next);
        onInspect(next.length > 0);
      }}
      expansion={{
        ids: expanded,
        render: ({ line }) => (
          <LogDetails
            line={line}
            onFocus={onFocus ? () => onFocus(line.instanceID) : undefined}
          />
        ),
      }}
      columns={[
        {
          label: 'Time (UTC)',
          render: ({ line, id }) => (
            <button
              type="button"
              tabIndex={-1}
              aria-expanded={expanded.includes(id)}
              className="text-muted font-mono"
            >
              <time dateTime={line.timestamp} title={line.timestamp}>
                {long && !compact
                  ? line.timestamp.slice(5, 19).replace('T', ' ')
                  : line.timestamp.slice(11, 23).replace('Z', '')}
              </time>
            </button>
          ),
        },
        ...(compact
          ? [
              {
                label: 'Stage',
                render: ({ line }: Entry) => (
                  <Pill
                    appearance="outlined"
                    className="text-subtle mt-0.5 justify-self-start gap-1 px-1.5"
                    iconSide="left"
                    icon={
                      line.kind === 'deploy' ? (
                        <RiLoopRightLine size={13} aria-hidden="true" />
                      ) : (
                        <RiBox3Line size={13} aria-hidden="true" />
                      )
                    }
                  >
                    {line.kind === 'deploy' ? 'Sync' : 'Build'}
                  </Pill>
                ),
              },
            ]
          : [
              {
                label: 'Kind',
                render: ({ line }: Entry) => (
                  <span className="capitalize">{line.kind}</span>
                ),
              },
              {
                label: 'Instance',
                render: ({ line }: Entry) => (
                  <code
                    className="block max-w-32 truncate"
                    title={line.instanceID}
                  >
                    {line.instanceID}
                  </code>
                ),
              },
            ]),
        {
          label: 'Stream',
          render: ({ line }) => (
            <code>
              <Dot stream={line.stream} />
              {line.stream}
            </code>
          ),
        },
        {
          label: 'Message',
          render: ({ line, id }) => (
            <LogMessage line={line} expanded={expanded.includes(id)} />
          ),
        },
      ]}
    />
  );
}

type Scope = {
  deploymentStart?: number;
  buildID?: string;
  initialWindow?: LogWindow;
  logSource: LogSource;
};
export function LogExplorer({
  deploymentStart,
  logSource,
  buildID,
  initialWindow = 'Last 5 minutes',
}: Scope) {
  const compact = buildID !== undefined;
  const [period, setPeriod] = useState<LogWindow>(initialWindow);
  const [errorsOnly, setErrorsOnly] = useState(false);
  const [stream, setStream] = useState('All streams');
  const [source, setSource] = useState('All kinds');
  const [stage, setStage] = useState('All stages');
  const [instance, setInstance] = useState('All instances');
  const [build, setBuild] = useState('All builds');
  const [search, setSearch] = useState('');
  const remote = logSource !== 'sample';
  const [paused, setPaused] = useState(false);
  const [inspecting, setInspecting] = useState(false);
  const logs = useComputeLogs({
    source: logSource,
    deploymentStart,
    paused: paused || inspecting,
    period,
    errorsOnly,
    instanceID: instance === 'All instances' ? undefined : instance,
    kind: compact
      ? stage === 'Sync'
        ? 'deploy'
        : stage === 'Build'
        ? 'build'
        : undefined
      : source === 'All kinds'
      ? undefined
      : (source.toLowerCase() as LogLine['kind']),
    stream:
      stream === 'All streams' ? undefined : (stream as LogLine['stream']),
    buildID: buildID ?? (build === 'All builds' ? undefined : build),
    search,
  });
  const { lines, request, pollingAvailable } = logs;
  const canFocus = !compact && instance === 'All instances';
  const streamFilter: LogFilter = {
    label: 'Stream',
    value: stream,
    options: ['All streams', 'stdout', 'stderr'],
    onChange: setStream,
  };
  const filters: LogFilter[] = [
    streamFilter,
    {
      label: 'Instance',
      uuid: remote,
      value: instance,
      options: ['All instances', ...logs.instances],
      onChange: setInstance,
    },
  ];
  if (!compact) {
    filters.unshift({
      label: 'Kind',
      value: source,
      options: ['All kinds', 'App', 'Build', 'Deploy', 'Sandbox'],
      onChange: setSource,
    });
    filters.push({
      label: 'Build',
      uuid: remote,
      value: build,
      options: ['All builds', ...logs.builds],
      onChange: setBuild,
    });
  }
  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="min-w-0 flex-auto basis-full md:basis-52 md:max-w-md">
          <Search label="Search log messages" onChange={setSearch} />
        </div>
        {!compact && (
          <Filter
            label="Time range"
            options={Object.keys(logWindows)}
            value={period}
            onChange={(s) => setPeriod(s as LogWindow)}
          />
        )}
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              raw
              kind="danger"
              appearance={errorsOnly ? 'solid' : 'outlined'}
              size="small"
              aria-pressed={errorsOnly}
              onClick={() => setErrorsOnly(!errorsOnly)}
              className="h-7"
              icon={<RiErrorWarningLine aria-hidden="true" />}
              iconSide="left"
              label="Errors only"
            />
          </TooltipTrigger>
          <TooltipContent>
            Matches JSON error levels and common error messages in loaded lines.
            Some errors may be missed.
          </TooltipContent>
        </Tooltip>
        {compact ? (
          <>
            <Filter
              label="Stage"
              value={stage}
              options={['All stages', 'Build', 'Sync']}
              onChange={setStage}
            />
            <Filter {...streamFilter} />
          </>
        ) : (
          <LogFilters filters={filters} />
        )}
        <div className="ml-auto flex items-center gap-2">
          {pollingAvailable && !inspecting && (
            <Button
              kind="secondary"
              appearance="outlined"
              size="small"
              className="h-7"
              label={paused ? 'Resume refresh' : 'Pause refresh'}
              tooltip={
                paused
                  ? 'Refresh every 10 seconds'
                  : 'Pause automatic refresh every 10 seconds'
              }
              onClick={() => setPaused(!paused)}
            />
          )}
          <Button
            kind="secondary"
            appearance="outlined"
            size="small"
            className="h-7 w-7"
            aria-label="Refresh logs"
            tooltip="Refresh logs"
            icon={<RiRefreshLine />}
            loading={logs.isRefetching}
            disabled={logs.isFetchingNextPage}
            onClick={() => void logs.refetch()}
          />
        </div>
      </div>
      {!compact && request && (
        <Volume lines={lines} start={request.start} end={request.end} />
      )}
      <LogTable
        key={JSON.stringify([request, errorsOnly])}
        lines={lines}
        compact={compact}
        long={!!request && request.end - request.start >= 86400000}
        onInspect={setInspecting}
        onFocus={canFocus ? setInstance : undefined}
        empty={
          logs.isPending
            ? 'Loading logs…'
            : logs.isError
            ? logs.errorMessage
            : errorsOnly && logs.hasNextPage
            ? 'No errors detected in loaded lines. Load more to check the next page.'
            : 'No lines match these filters and time range.'
        }
      />
      {logs.isError && !!lines.length && (
        <div role="alert">{logs.errorMessage}</div>
      )}
      {logs.hasNextPage && (
        <div className="flex justify-center">
          <Button
            label="Load more"
            size="small"
            kind="secondary"
            appearance="outlined"
            loading={logs.isFetchingNextPage}
            disabled={logs.isRefetching}
            onClick={() => void logs.fetchNextPage()}
          />
        </div>
      )}
    </section>
  );
}
