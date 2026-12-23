import { useEffect, useState } from 'react';
import { Time } from '@inngest/components/Time';
import { Tooltip, TooltipContent, TooltipTrigger } from '@inngest/components/Tooltip';
import { cn } from '@inngest/components/utils/classNames';
import { RiCloseLine } from '@remixicon/react';

import { Field, duration } from './primitives';
import { JsonLine, StatusLabel, splitError, turnsOf } from './threadShared';
import type { Thread, ThreadItem } from './threadTypes';

function Code({ value, wrap }: { value: unknown; wrap: boolean }) {
  const json = typeof value !== 'string';
  const text = typeof value === 'string' ? value : JSON.stringify(value, null, 2) ?? '';
  const lines = text.split('\n');
  return (
    <div className="bg-codeEditor flex-1 overflow-auto py-3 font-mono text-xs leading-5">
      {lines.map((line, index) => (
        <div key={index} className="flex">
          <span className="text-disabled w-10 shrink-0 select-none pr-3 text-right">
            {index + 1}
          </span>
          <span
            className={cn(
              'text-basis pr-4',
              wrap ? 'whitespace-pre-wrap break-all' : 'whitespace-pre'
            )}
          >
            {json ? <JsonLine line={line} /> : line}
          </span>
        </div>
      ))}
    </div>
  );
}

const kindLabel = { run: 'Run', turn: 'Turn', tool: 'Tool', message: 'Message' };

export function Details({
  item,
  thread,
  getRunHref,
  onClose,
}: {
  item: ThreadItem;
  thread: Thread;
  getRunHref: (runId: string) => string;
  onClose: () => void;
}) {
  const run = item.kind === 'run' ? item : thread.runs.find((r) => r.id === item.runId);
  const tabs: Array<{ id: string; value: unknown }> = [];
  if (item.kind === 'tool') {
    if (item.output !== undefined && item.output !== null)
      tabs.push({ id: 'Output', value: item.output });
    if (item.error) tabs.push({ id: 'Error', value: item.error });
    tabs.push({ id: 'Input', value: item.input });
  } else if (item.kind === 'turn') {
    if (item.error) {
      // The error's own JSON body, laid out; the stored record is under Raw.
      tabs.push({ id: 'Error', value: splitError(item.error).json ?? item.error });
      tabs.push({ id: 'Raw', value: item.raw });
    } else {
      tabs.push({ id: 'Output', value: item.raw });
    }
  } else if (item.kind === 'message') {
    tabs.push({ id: 'Event', value: item.raw });
  } else if (item.error) {
    tabs.push({ id: 'Error', value: item.error });
  }
  const [tab, setTab] = useState(tabs[0]?.id);
  const [wrap, setWrap] = useState(true);
  useEffect(() => setTab(tabs[0]?.id), [item.key]);
  const current = tabs.find((t) => t.id === tab) ?? tabs[0];

  const title =
    item.kind === 'run'
      ? item.agent
      : item.kind === 'turn'
      ? `Turn ${item.n}`
      : item.kind === 'tool'
      ? item.agentAddress ?? item.name
      : item.from;

  return (
    <aside className="border-subtle flex w-[380px] shrink-0 flex-col border-l">
      <div className="flex flex-col gap-4 p-5">
        <div className="flex items-center justify-between">
          <h2 className="text-basis text-base">Details</h2>
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                aria-label="Close details"
                onClick={onClose}
                className="text-muted hover:text-basis hover:bg-canvasSubtle -mr-1.5 rounded p-1.5"
              >
                <RiCloseLine className="h-4 w-4" />
              </button>
            </TooltipTrigger>
            <TooltipContent className="text-xs">Close · Esc</TooltipContent>
          </Tooltip>
        </div>
        <Field label={item.kind === 'tool' && item.agentAddress ? 'Agent' : kindLabel[item.kind]}>
          <span className="font-mono">{title}</span>
        </Field>
        <div className="grid grid-cols-2 gap-x-4 gap-y-4">
          {item.kind !== 'message' && (
            <>
              <Field label="Status">
                <StatusLabel status={item.status} />
              </Field>
              <Field label="Duration">
                <span className="font-mono">
                  {duration(item.kind === 'tool' ? item.workMs : item.endedAt - item.startedAt)}
                </span>
              </Field>
            </>
          )}
          {item.kind === 'tool' && (
            <>
              <Field label="Called by">
                <span className="font-mono">{run?.agent}</span>
              </Field>
              <Field label="Turn">{item.turn}</Field>
              <Field label="Attempts">{Math.max(item.attempts.length, 1)}</Field>
            </>
          )}
          {item.kind === 'turn' && (
            <>
              <Field label="Agent">
                <span className="font-mono">{run?.agent}</span>
              </Field>
              {item.model && <Field label="Model">{item.model}</Field>}
              {item.usage && (
                <Field label="Tokens">
                  {item.usage.input ?? 0} in · {item.usage.output ?? 0} out
                </Field>
              )}
            </>
          )}
          {item.kind === 'run' && <Field label="Turns">{turnsOf(item).length}</Field>}
          {item.kind === 'message' && (
            <Field label="Received">
              <Time value={new Date(item.at)} />
            </Field>
          )}
          {run && (
            <Field label="Run">
              <a
                href={getRunHref(run.id)}
                target="_blank"
                rel="noreferrer"
                className="text-link block truncate font-mono hover:underline"
              >
                {run.id}
              </a>
            </Field>
          )}
        </div>
      </div>
      {current && (
        <>
          <div className="border-subtle flex items-center gap-4 border-b px-5">
            {tabs.map((t) => (
              <button
                key={t.id}
                type="button"
                onClick={() => setTab(t.id)}
                className={cn(
                  '-mb-px border-b-2 py-2 text-sm',
                  t.id === current.id
                    ? 'border-contrast text-basis'
                    : 'text-muted hover:text-basis border-transparent'
                )}
              >
                {t.id}
              </button>
            ))}
            <button
              type="button"
              onClick={() =>
                navigator.clipboard.writeText(
                  typeof current.value === 'string'
                    ? current.value
                    : JSON.stringify(current.value, null, 2)
                )
              }
              className="border-muted text-basis hover:bg-canvasSubtle ml-auto rounded border px-2.5 py-1 text-xs"
            >
              Copy
            </button>
            <button
              type="button"
              aria-pressed={wrap}
              onClick={() => setWrap(!wrap)}
              className={cn(
                'border-muted hover:bg-canvasSubtle rounded border px-2.5 py-1 text-xs',
                wrap ? 'text-basis bg-canvasSubtle' : 'text-muted'
              )}
            >
              Wrap
            </button>
          </div>
          <Code value={current.value} wrap={wrap} />
        </>
      )}
    </aside>
  );
}

export function findItem(thread: Thread, key: string | undefined): ThreadItem | undefined {
  if (!key) return undefined;
  for (const run of thread.runs) {
    if (run.key === key) return run;
    for (const item of run.items) {
      if (item.key === key) return item;
      if (item.kind === 'turn') {
        const call = item.toolCalls.find((c) => c.key === key);
        if (call) return call;
      }
    }
  }
  return undefined;
}
