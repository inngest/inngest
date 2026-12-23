import { useState } from 'react';
import { StatusDot } from '@inngest/components/Status/StatusDot';
import { getStatusTextClass } from '@inngest/components/Status/statusClasses';
import { Time } from '@inngest/components/Time';
import { cn } from '@inngest/components/utils/classNames';
import { RiArrowDownSLine, RiArrowRightSLine } from '@remixicon/react';

import { Field, IconBox, PanelCard, duration } from './primitives';
import {
  ErrorText,
  StatusLabel,
  runWorkMs,
  statusLabel,
  summary,
  turnsOf,
  visibleItems,
  visibleTurns,
  type Matching,
  type Selection,
} from './threadShared';
import type { Thread, ThreadMessage, ThreadRun, ThreadToolCall } from './threadTypes';

function ToolRow({
  call,
  thread,
  matching,
  selected,
  onSelect,
}: { call: ThreadToolCall; thread: Thread; matching: Matching } & Selection) {
  const children = thread.runs.filter((run) => call.childRunIds.includes(run.id));
  const expandable = children.length > 0 || call.attempts.length > 1;
  const [open, setOpen] = useState(true);
  const failed = call.status === 'FAILED';
  // For a started agent, the time its runs spent working, as the timeline shows.
  const workMs =
    children.length > 0 ? children.reduce((total, run) => total + runWorkMs(run), 0) : call.workMs;
  const name = call.agentAddress ? call.agentAddress.split('/').pop() ?? call.name : call.name;

  return (
    <div id={call.key} className="border-subtle border-t first:border-t-0">
      <div
        className={cn(
          'hover:bg-canvasSubtle flex items-center gap-3 rounded px-2 py-1.5',
          selected === call.key && 'bg-canvasSubtle'
        )}
      >
        <button
          type="button"
          onClick={() => onSelect(call.key)}
          className="flex min-w-0 flex-1 items-center gap-3 text-left"
        >
          <StatusDot status={call.status} size="small" />
          <IconBox kind={call.agentAddress ? 'agent' : 'tool'} size="small" failed={failed} />
          <span
            className={cn(
              'w-40 shrink-0 truncate font-mono text-sm',
              failed ? 'text-error' : 'text-basis'
            )}
          >
            {name}
          </span>
          <span className="text-subtle min-w-0 flex-1 truncate text-sm">{summary(call)}</span>
          <span className="text-muted shrink-0 font-mono text-xs">{duration(workMs)}</span>
        </button>
        {expandable ? (
          <button
            type="button"
            aria-label={open ? 'Collapse' : 'Expand'}
            onClick={() => setOpen(!open)}
            className="text-muted hover:text-basis"
          >
            {open ? (
              <RiArrowDownSLine className="h-4 w-4" />
            ) : (
              <RiArrowRightSLine className="h-4 w-4" />
            )}
          </button>
        ) : (
          <span className="w-4" />
        )}
      </div>
      {expandable && open && (
        <div className={cn('mb-1 ml-3 border-l-2 pl-4', failed ? 'border-error' : 'border-subtle')}>
          {call.attempts.length > 1 &&
            call.attempts.map((attempt) => (
              <div key={attempt.attempt} className="flex items-center gap-3 px-2 py-1">
                <StatusDot status={attempt.status} size="small" />
                <span className="text-basis w-40 shrink-0 text-sm">
                  Attempt {attempt.attempt + 1}
                </span>
                <span className="text-subtle min-w-0 flex-1 truncate text-sm">
                  {attempt.error ?? statusLabel[attempt.status]}
                </span>
                <span className="text-muted shrink-0 font-mono text-xs">
                  {duration(attempt.endedAt - attempt.startedAt)}
                </span>
                <span className="w-4" />
              </div>
            ))}
          {children.map((run) => (
            <div key={run.key} id={run.key}>
              {visibleTurns(run, matching).map((turn) => (
                <div key={turn.key}>
                  {turn.text && (
                    <p className="text-basis whitespace-pre-wrap px-2 py-1.5 text-sm">
                      {turn.text}
                    </p>
                  )}
                  {turn.error && <ErrorText error={turn.error} className="px-2 py-1.5" />}
                  {turn.toolCalls.map((nested) => (
                    <ToolRow
                      key={nested.key}
                      call={nested}
                      thread={thread}
                      matching={matching}
                      selected={selected}
                      onSelect={onSelect}
                    />
                  ))}
                </div>
              ))}
              {run.status === 'RUNNING' && <Working starting={run.queued} />}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

export function EmptyMatches({ onClear }: { onClear: () => void }) {
  return (
    <div className="bg-canvasBase text-muted flex flex-col items-center gap-2 rounded-md py-10 text-sm">
      Nothing matches these filters.
      <button type="button" onClick={onClear} className="text-link hover:underline">
        Clear filters
      </button>
    </div>
  );
}

function Working({ starting }: { starting: boolean }) {
  return (
    <div className="flex items-center gap-3 px-2 py-1.5">
      <StatusDot status="RUNNING" size="small" />
      <span className={cn('text-sm', getStatusTextClass('RUNNING'))}>
        {starting ? 'Starting...' : 'Running'}
      </span>
    </div>
  );
}

function Rail({
  icon,
  last,
  children,
}: {
  icon: React.ReactNode;
  last: boolean;
  children: React.ReactNode;
}) {
  return (
    <div className="flex gap-3">
      <div className="flex flex-col items-center">
        {icon}
        {!last && <span className="border-subtle mt-1 flex-1 border-l" />}
      </div>
      <div className="min-w-0 flex-1 pb-5">{children}</div>
    </div>
  );
}

export function RunCard({
  run,
  thread,
  matching,
  collapsed,
  onToggle,
  selected,
  onSelect,
}: {
  run: ThreadRun;
  thread: Thread;
  matching: Matching;
  collapsed: boolean;
  onToggle: () => void;
} & Selection) {
  const items = visibleItems(run, matching);
  const first = run.items.find((item): item is ThreadMessage => item.kind === 'message');

  return (
    <PanelCard>
      <div
        id={run.key}
        className={cn(
          'flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-3',
          selected === run.key && 'bg-canvasSubtle'
        )}
      >
        <button
          type="button"
          aria-label={collapsed ? 'Expand run' : 'Collapse run'}
          onClick={onToggle}
          className="text-muted hover:text-basis"
        >
          {collapsed ? (
            <RiArrowRightSLine className="h-4 w-4" />
          ) : (
            <RiArrowDownSLine className="h-4 w-4" />
          )}
        </button>
        <button
          type="button"
          onClick={() => onSelect(run.key)}
          className="flex min-w-[12rem] flex-1 items-center gap-3 text-left"
        >
          <StatusLabel status={run.status} />
          <span className="text-basis truncate font-mono text-sm">{run.id}</span>
        </button>
        <div className="flex shrink-0 items-start gap-8">
          {first && (
            <Field label="Triggered by">
              <span className="font-mono">{first.from}</span>
            </Field>
          )}
          <Field label="Started">
            <Time value={new Date(run.startedAt)} format="relative" copyable={false} />
          </Field>
          <Field label="Turns">{turnsOf(run).length}</Field>
          <Field label="Duration">
            <span className="font-mono">{duration(run.endedAt - run.startedAt)}</span>
          </Field>
        </div>
      </div>
      {!collapsed && (
        <div className="border-subtle border-t px-4 pt-5">
          {items.map((item, index) => {
            const last = index === items.length - 1 && !run.error && run.status !== 'RUNNING';
            return item.kind === 'message' ? (
              <Rail key={item.key} last={last} icon={<IconBox kind="user" />}>
                <div id={item.key} className="text-muted flex h-6 items-center font-mono text-xs">
                  {item.from}
                </div>
                <button
                  type="button"
                  onClick={() => onSelect(item.key)}
                  className={cn(
                    'bg-canvasSubtle hover:bg-canvasMuted text-basis mt-1 max-w-full whitespace-pre-wrap rounded-md px-3 py-2 text-left text-sm',
                    selected === item.key && 'bg-canvasMuted'
                  )}
                >
                  {item.text}
                </button>
              </Rail>
            ) : (
              <Rail key={item.key} last={last} icon={<IconBox kind="agent" filled />}>
                <button
                  type="button"
                  id={item.key}
                  onClick={() => onSelect(item.key)}
                  className={cn(
                    'hover:bg-canvasSubtle -mx-2 block w-[calc(100%+1rem)] rounded px-2 text-left',
                    selected === item.key && 'bg-canvasSubtle'
                  )}
                >
                  <span className="flex h-6 items-center gap-2">
                    <span className="text-basis font-mono text-sm">{run.agent}</span>
                    <span className="text-muted text-xs">Turn {item.n}</span>
                    {item.status === 'RUNNING' && <StatusLabel status={item.status} />}
                  </span>
                  {item.text && (
                    <span className="text-basis block whitespace-pre-wrap pb-1 pt-0.5 text-sm">
                      {item.text}
                    </span>
                  )}
                  {item.error && <ErrorText error={item.error} className="pb-1 pt-0.5" />}
                </button>
                {item.toolCalls.length > 0 && (
                  <div className="-mx-2 mt-1">
                    {item.toolCalls.map((call) => (
                      <ToolRow
                        key={call.key}
                        call={call}
                        thread={thread}
                        matching={matching}
                        selected={selected}
                        onSelect={onSelect}
                      />
                    ))}
                  </div>
                )}
              </Rail>
            );
          })}
          {run.status === 'RUNNING' && (
            <div className="pb-4">
              <Working starting={run.queued} />
            </div>
          )}
          {run.error && !turnsOf(run).some((turn) => turn.error === run.error) && (
            <ErrorText error={run.error} className="pb-5" />
          )}
        </div>
      )}
    </PanelCard>
  );
}
