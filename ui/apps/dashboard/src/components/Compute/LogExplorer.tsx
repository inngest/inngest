import { ComputeLabel } from './ComputeLabel';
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
  RiArrowRightSLine,
  RiFileList2Line,
  RiBox3Line,
  RiRefreshLine,
  RiLoopRightLine,
} from '@remixicon/react';
import { cn } from '@inngest/components/utils/classNames';
import { LogFilters, type LogFilter } from './LogFilters';
import { Filter, Search } from './Controls';

import {
  describeLine,
  histogram,
  windows,
  type LogLine,
  type WindowName,
} from './logs';
import { useComputeLogs } from './useComputeLogs';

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
          <Tooltip key={i} delayDuration={70}>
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
              hasArrow={false}
              className="bg-transparent p-0"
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
const compactColumns =
  'grid grid-cols-[100px_72px_88px_minmax(0,1fr)_24px] gap-2 items-center pl-8 pr-3';
const columns =
  'grid grid-cols-[128px_74px_118px_88px_minmax(0,1fr)_24px] gap-3 items-center pl-8 pr-4';
function Line({
  line,
  long,
  onFocus,
  compact,
}: {
  compact: boolean;
  line: LogLine;
  long: boolean;
  onFocus?: () => void;
}) {
  const { message, json, error } = describeLine(line);
  const [expanded, setExpanded] = useState(false);
  const [copy, setCopy] = useState('');
  useEffect(() => {
    if (!copy) return;
    const timer = setTimeout(() => setCopy(''), 1800);
    return () => clearTimeout(timer);
  }, [copy]);
  const [formatted, setFormatted] = useState(false);
  const content = (
    <>
      {line.partial && (
        <Pill
          icon={<RiFileList2Line size={12} />}
          iconSide="left"
          className="mr-2"
        >
          Partial
        </Pill>
      )}
      <code
        className={cn(
          'whitespace-pre-wrap [overflow-wrap:anywhere]',
          error && 'text-error',
        )}
      >
        {expanded
          ? json && formatted
            ? 'Formatted JSON'
            : 'Raw output'
          : message.length > 240
          ? message.slice(0, 240) + '…'
          : message || <span className="text-muted italic">Empty line</span>}
      </code>
    </>
  );
  return (
    <div
      className={cn(
        'group relative border-light border-t first:border-0',
        expanded &&
          'bg-canvasBase before:absolute before:inset-y-0 before:left-0 before:w-0.5 before:bg-primary-moderate',
        error && !expanded && 'bg-error',
      )}
    >
      <button
        type="button"
        aria-expanded={expanded}
        onClick={() => setExpanded(!expanded)}
        className={cn(
          compact ? compactColumns : columns,
          !expanded && 'hover:bg-canvasSubtle',
          'relative w-full min-h-9 items-start py-1.5 text-left text-xs leading-6',
        )}
      >
        <RiArrowRightSLine
          className={cn(
            'text-muted absolute left-2 top-2.5',
            expanded && 'rotate-90',
          )}
          size={15}
        />
        <time
          className="text-muted font-mono"
          dateTime={line.timestamp}
          title={line.timestamp}
        >
          {long && !compact
            ? line.timestamp.slice(5, 19).replace('T', ' ')
            : line.timestamp.slice(11, 23)}
        </time>
        {compact ? (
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
        ) : (
          <>
            <span className="capitalize">{line.kind}</span>
            <code className="truncate">{line.instanceID}</code>
          </>
        )}
        <code>
          <Dot stream={line.stream} />
          {line.stream}
        </code>

        <span className="min-w-0">{content}</span>
      </button>
      <span
        className={cn(
          'absolute right-3 top-1.5 focus-within:opacity-100 group-hover:opacity-100',
          !copy && !expanded && 'opacity-0 [@media(hover:none)]:opacity-100',
        )}
      >
        <CopyButton
          size="small"
          iconOnly
          ariaLabel="Copy message"
          code={line.body}
          isCopying={copy === 'Copied'}
          handleCopyClick={async (text) => {
            try {
              await navigator.clipboard.writeText(text);
              setCopy('Copied');
            } catch {
              setCopy('Copy failed');
            }
          }}
        />
        {copy && (
          <span
            role="status"
            className="bg-canvasBase absolute right-full top-0 whitespace-nowrap rounded px-2"
          >
            {copy}
          </span>
        )}
      </span>
      {expanded && (
        <div className="mx-8 mb-4 min-w-0 text-xs">
          <pre className="max-h-64 overflow-auto whitespace-pre-wrap leading-5 [overflow-wrap:anywhere]">
            {json && formatted
              ? JSON.stringify(JSON.parse(line.body), null, 2)
              : line.body || (
                  <span className="text-muted italic">Empty line</span>
                )}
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
      )}
    </div>
  );
}

type Scope = {
  kind?: LogLine['kind'];
  instanceIDs?: string[];
  buildID?: string;
  initialWindow?: WindowName;
};
export function LogExplorer({
  kind,
  instanceIDs,
  buildID,
  initialWindow = 'Last 5 minutes',
}: Scope) {
  const compact = buildID !== undefined;
  const [period, setPeriod] = useState<WindowName>(initialWindow);
  const [errorsOnly, setErrorsOnly] = useState(false);
  const [stream, setStream] = useState('All streams');
  const [source, setSource] = useState('All kinds');
  const [stage, setStage] = useState('All stages');
  const [instance, setInstance] = useState('All instances');
  const [build, setBuild] = useState('All builds');
  const [search, setSearch] = useState('');
  const logs = useComputeLogs({
    period,
    errorsOnly,
    instanceIDs,
    instanceID: instance === 'All instances' ? undefined : instance,
    kind: compact
      ? stage === 'Sync'
        ? 'deploy'
        : stage === 'Build'
        ? 'build'
        : undefined
      : kind ??
        (source === 'All kinds'
          ? undefined
          : (source.toLowerCase() as LogLine['kind'])),
    stream:
      stream === 'All streams' ? undefined : (stream as LogLine['stream']),
    buildID: buildID ?? (build === 'All builds' ? undefined : build),
    search,
  });
  const { lines, request } = logs;
  const { start, end } = request;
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
      value: instance,
      options: ['All instances', ...logs.instances],
      onChange: setInstance,
    },
  ];
  if (!kind && !compact) {
    filters.unshift({
      label: 'Kind',
      value: source,
      options: ['All kinds', 'App', 'Build', 'Deploy', 'Sandbox'],
      onChange: setSource,
    });
    filters.push({
      label: 'Build',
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
            options={Object.keys(windows)}
            value={period}
            onChange={(s) => setPeriod(s as WindowName)}
          />
        )}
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
        <Tooltip>
          <TooltipTrigger asChild>
            <button
              type="button"
              aria-pressed={errorsOnly}
              onClick={() => setErrorsOnly(!errorsOnly)}
              className={cn(
                'inline-flex h-7 items-center gap-1.5 rounded-md border px-2 text-xs font-medium',
                errorsOnly
                  ? 'bg-error text-error border-error'
                  : 'border-muted hover:bg-canvasSubtle text-basis',
              )}
            >
              <RiErrorWarningLine size={14} aria-hidden="true" />
              Errors only
            </button>
          </TooltipTrigger>
          <TooltipContent>
            Matches error levels in JSON and common error messages. Some errors
            may be missed.
          </TooltipContent>
        </Tooltip>
        <Button
          kind="secondary"
          appearance="outlined"
          size="small"
          className="ml-auto h-7 w-7"
          aria-label="Refresh logs"
          tooltip="Refresh logs"
          icon={<RiRefreshLine />}
          loading={logs.isRefetching}
          disabled={logs.isFetchingNextPage}
          onClick={() => void logs.refetch()}
        />
      </div>
      {!compact && <Volume lines={lines} start={start} end={end} />}
      <div className="bg-canvasSubtle overflow-x-auto rounded-lg p-0.5 pt-0">
        <div className={compact ? 'min-w-[530px]' : 'min-w-[760px]'}>
          <div
            className={cn(
              compact ? compactColumns : columns,
              'text-muted h-9 text-xs font-medium',
            )}
          >
            {(compact
              ? ['Time (UTC)', 'Stage', 'Stream', 'Message']
              : ['Time (UTC)', 'Kind', 'Instance', 'Stream', 'Message']
            ).map((title) => (
              <span key={title}>
                <ComputeLabel label={title} />
              </span>
            ))}
          </div>
          <div
            key={JSON.stringify([request, errorsOnly])}
            className="border-subtle bg-canvasBase overflow-hidden rounded-md border"
          >
            {lines.map((line, i) => (
              <Line
                key={i}
                line={line}
                compact={compact}
                long={end - start >= 86400000}
                onFocus={
                  canFocus ? () => setInstance(line.instanceID) : undefined
                }
              />
            ))}
            {!lines.length && (
              <p className="text-muted p-8 text-center text-sm">
                {logs.isPending
                  ? 'Loading logs…'
                  : logs.isError
                  ? 'Unable to load logs. Try refreshing.'
                  : 'No lines match these filters and time range.'}
              </p>
            )}
          </div>
        </div>
      </div>
      {logs.isError && !!lines.length && (
        <div role="alert">Could not update logs. Try again.</div>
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
