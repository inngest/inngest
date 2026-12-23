import { useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';
import { toast } from 'sonner';

import { AgentIcon } from './AgentIcon';
import { Button, focusRing, hairline } from './primitives';

export type CodeTab = { id: string; value: unknown };

// Strings holding a JSON object or array are laid out as one.
function asData(value: unknown): unknown {
  if (typeof value !== 'string' || !/^\s*[{[]/.test(value)) return value;
  try {
    return JSON.parse(value);
  } catch {
    return value;
  }
}

const isContainer = (value: unknown): value is object =>
  typeof value === 'object' && value !== null;

// The top level only: nested objects and lists close up. With nothing nested,
// the whole value closes to one line.
function folded(value: object): string {
  const isList = Array.isArray(value);
  const entries = Object.entries(value);
  if (!entries.some(([, v]) => isContainer(v))) {
    const noun = isList ? 'item' : 'key';
    const count = `${entries.length} ${noun}${entries.length === 1 ? '' : 's'}`;
    return isList ? `[ ... ] // ${count}` : `{ ... } // ${count}`;
  }
  const lines = entries.map(([key, v]) => {
    const shown = Array.isArray(v) ? '[ ... ]' : isContainer(v) ? '{ ... }' : JSON.stringify(v);
    return `  ${isList ? '' : `${JSON.stringify(key)}: `}${shown}`;
  });
  return [isList ? '[' : '{', lines.join(',\n'), isList ? ']' : '}'].join('\n');
}

export function codeText(value: unknown): string {
  if (value === undefined || value === null) return '';
  const data = asData(value);
  return typeof data === 'string' ? data : JSON.stringify(data, null, 2) ?? '';
}

const token = /("(?:[^"\\]|\\.)*")(\s*:)?|\b(\d+(?:\.\d+)?)\b/g;

function Line({ line }: { line: string }) {
  // The count a folded value closes on is a note, not part of the data.
  const note = / \/\/ \d+ (?:key|item)s?$/.exec(line);
  if (note) {
    return (
      <>
        <Line line={line.slice(0, note.index)} />
        <span className="text-muted">{note[0]}</span>
      </>
    );
  }
  const parts: React.ReactNode[] = [];
  let at = 0;
  for (const match of line.matchAll(token)) {
    const start = match.index ?? 0;
    if (start > at) parts.push(line.slice(at, start));
    const [all, text, colon, number] = match;
    parts.push(
      <span
        key={start}
        className={
          number !== undefined
            ? 'text-[#b0401a] dark:text-[#ffb38a]'
            : colon
            ? 'text-[#7a4fd0] dark:text-[#c3a6ff]'
            : 'text-[#1a7f4b] dark:text-[#7fd6a8]'
        }
      >
        {text ?? number}
      </span>
    );
    if (colon) parts.push(colon);
    at = start + all.length;
  }
  if (at < line.length) parts.push(line.slice(at));
  return <>{parts}</>;
}

// The tabbed code area at the foot of the panel. Key it by the selected item so
// the tab and fold start over.
export function CodeArea({
  tabs,
  wrap: chosen,
  onWrap,
}: {
  tabs: CodeTab[];
  wrap?: boolean;
  onWrap: (wrap: boolean) => void;
}) {
  const [tab, setTab] = useState(tabs[0]?.id);
  const [fold, setFold] = useState(false);
  const current = tabs.find((t) => t.id === tab) ?? tabs[0];
  if (!current) return null;
  // An error is prose more often than code, and has to be read in 320px.
  const wrap = chosen ?? current.id === 'Error';

  const data = asData(current.value);
  const foldable = isContainer(data) && Object.keys(data).length > 0;
  const full = codeText(current.value);
  const text = fold && foldable ? folded(data) : full;
  const lines = text.split('\n');
  const gutter = `${String(lines.length).length}ch`;

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(full);
      toast.success('Copied');
    } catch {
      toast.error('Failed to copy');
    }
  };

  return (
    <div className={cn('bg-canvasSubtle flex min-h-[160px] flex-1 flex-col border-t', hairline)}>
      <div
        className={cn(
          'bg-canvasBase flex h-11 shrink-0 items-end gap-3.5 border-b pl-4 pr-3',
          hairline
        )}
      >
        {tabs.map((t) => (
          <button
            key={t.id}
            type="button"
            aria-pressed={t.id === current.id}
            onClick={() => setTab(t.id)}
            className={cn(
              'flex h-[38px] items-center border-b-2 px-0.5 text-sm',
              focusRing,
              t.id === current.id
                ? 'text-basis border-[rgb(var(--color-foreground-base))]'
                : 'text-muted border-transparent'
            )}
          >
            {t.id}
          </button>
        ))}
        <div className="ml-auto flex gap-2 self-center">
          <Button disabled={!full} onClick={copy}>
            Copy
          </Button>
          <Button
            iconOnly
            aria-label="Wrap lines"
            title="Wrap lines"
            aria-pressed={wrap}
            onClick={() => onWrap(!wrap)}
            className="aria-pressed:bg-canvasSubtle"
          >
            <AgentIcon name="wrap" />
          </Button>
          <Button
            iconOnly
            aria-label="Fold"
            title="Fold"
            aria-pressed={fold && foldable}
            disabled={!foldable}
            onClick={() => setFold(!fold)}
            className="aria-pressed:bg-canvasSubtle"
          >
            <AgentIcon name="fold" />
          </Button>
        </div>
      </div>
      <div className="min-h-0 flex-1 overflow-auto p-4 font-mono text-[13px] leading-6">
        {full ? (
          <div className={cn(!wrap && 'w-max min-w-full pr-4')}>
            {lines.map((line, index) => (
              <div key={index} className="flex gap-4">
                <span
                  className="text-muted shrink-0 select-none text-right"
                  style={{ width: gutter }}
                >
                  {index + 1}
                </span>
                <code
                  className={cn(
                    'text-basis min-h-[1.5rem]',
                    wrap
                      ? 'min-w-0 whitespace-pre-wrap break-words [overflow-wrap:anywhere]'
                      : 'whitespace-pre'
                  )}
                >
                  <Line line={line} />
                </code>
              </div>
            ))}
          </div>
        ) : (
          <span className="text-muted">No output yet</span>
        )}
      </div>
    </div>
  );
}
