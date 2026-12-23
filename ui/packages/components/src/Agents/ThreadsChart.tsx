import { Fragment, useLayoutEffect, useRef, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import type { Bucket, BucketStep } from './overviewQuery';
import { Panel, focusRing } from './primitives';
import type { ThreadStatus } from './types';

// Bottom of the stack first. Colours are the design's, per theme.
const series: Array<{ status: ThreadStatus; color: string }> = [
  { status: 'Completed', color: 'bg-[#5fb98b] dark:bg-[#3f9a6d]' },
  { status: 'Running', color: 'bg-[rgb(var(--color-foreground-link))]' },
  { status: 'Cancelled', color: 'bg-[#a3a3a3] dark:bg-[#7a7a7a]' },
  { status: 'Failed', color: 'bg-status-failed' },
];

const plotHeight = 150;

const sum = (bucket: Bucket) => series.reduce((n, s) => n + bucket[s.status], 0);

const threadCount = (n: number) => `${n.toLocaleString()} ${n === 1 ? 'thread' : 'threads'}`;

// Three equal steps of a round size.
function axisStep(max: number): number {
  const third = Math.max(1, Math.ceil(max / 3));
  const scale = 10 ** Math.floor(Math.log10(third));
  const rounds = scale > 1 ? [1, 1.5, 2, 3, 4, 5, 6, 8, 10] : [1, 2, 3, 4, 5, 6, 8, 10];
  return rounds.find((n) => n * scale >= third)! * scale;
}

const shortNumber = (n: number) => (n >= 1000 ? `${Number((n / 1000).toFixed(1))}k` : `${n}`);

function clock(at: Date): string {
  const hour = at.getHours() % 12 || 12;
  const minutes = at.getMinutes();
  return `${hour}${minutes ? `:${String(minutes).padStart(2, '0')}` : ''}${
    at.getHours() < 12 ? 'am' : 'pm'
  }`;
}

const date = (at: Date, options: Intl.DateTimeFormatOptions = { day: 'numeric', month: 'short' }) =>
  at.toLocaleDateString(undefined, options);

// A bucket's full name, with the day wherever the time alone could mean two.
function bucketName(start: number, { unit, count }: BucketStep): string {
  const at = new Date(start);
  // A bar of several hours says where it ends.
  const hours =
    unit === 'hour' && count > 1
      ? `${clock(at)}-${clock(new Date(start + count * 3_600_000))}`
      : clock(at);
  if (unit === 'month') return date(at, { month: 'short', year: 'numeric' });
  if (unit === 'week') return `Week of ${date(at)}`;
  if (unit === 'day') return date(at, { weekday: 'short', day: 'numeric', month: 'short' });
  if (at.toDateString() === new Date().toDateString()) return hours;
  return `${date(at, { weekday: 'short', day: 'numeric', month: 'short' })} ${hours}`;
}

function axisLabel(start: number, index: number, count: number, step: BucketStep): string {
  const at = new Date(start);
  if (step.unit === 'minute') {
    // A round gap that divides the hour, or the labels come unevenly spaced.
    const gap = [5, 10, 20, 30, 60].find((m) => m % step.count === 0 && m >= step.count * 4) ?? 60;
    return at.getMinutes() % gap === 0 ? clock(at) : '';
  }
  if (step.unit === 'hour' && step.count === 1) return at.getHours() % 4 === 0 ? clock(at) : '';
  if (step.unit === 'hour') return at.getHours() === 0 ? date(at) : '';
  if (index % Math.ceil(count / 7)) return '';
  // A month says its year: a long range has the same one twice.
  return date(at, step.unit === 'month' ? { month: 'short', year: 'numeric' } : undefined);
}

export function ThreadsChart({
  buckets,
  step,
  empty,
  loading = false,
}: {
  buckets: Bucket[];
  step: BucketStep;
  // Shown over the plot when no thread is in range.
  empty?: React.ReactNode;
  // Nothing is known yet, so the axis has no numbers.
  loading?: boolean;
}) {
  // While the chart is being read its time axis holds still, so a new bucket
  // does not slide the bars from under the pointer.
  const [held, setHeld] = useState<{ step: string; starts: number[]; max: number } | null>(null);
  const [active, setActive] = useState<number | null>(null);
  const stepKey = `${step.count}${step.unit}`;
  const holding = held?.step === stepKey ? held : null;
  const byStart = new Map(buckets.map((b) => [b.start, b]));
  const shown = holding
    ? holding.starts.map(
        (start): Bucket =>
          byStart.get(start) ?? { start, Completed: 0, Running: 0, Failed: 0, Cancelled: 0 }
      )
    : buckets;

  const max = Math.max(holding?.max ?? 0, ...shown.map(sum));
  const tick = axisStep(max);
  const top = tick * 3;
  const unit = plotHeight / top;
  const gutter = Math.max(28, shortNumber(top).length * 7.3 + 10);
  const slots = shown.length || 1;
  // The inset of the axis, so bars and labels share one scale.
  const x = (slot: number) => `calc(${gutter}px + (100% - ${gutter}px) * ${slot / slots})`;

  const plot = useRef<HTMLDivElement>(null);
  const tip = useRef<HTMLDivElement>(null);
  const hovered = active === null ? undefined : shown[active];
  const text = hovered
    ? [
        bucketName(hovered.start, step),
        threadCount(sum(hovered)),
        ...(['Failed', 'Running', 'Cancelled'] as const)
          .filter((status) => hovered[status] > 0)
          .map((status) => `${hovered[status].toLocaleString()} ${status.toLowerCase()}`),
      ]
    : [];

  // Right of its slot, else left of it, else on several lines so it can be.
  useLayoutEffect(() => {
    if (!tip.current || !plot.current || active === null) return;
    const width = plot.current.clientWidth;
    const slot = (width - gutter) / slots;
    const left = gutter + active * slot;
    delete tip.current.dataset.stacked;
    const room = Math.max(width - left - slot, left) - 6;
    if (tip.current.offsetWidth > room) tip.current.dataset.stacked = '';
    const tipWidth = tip.current.offsetWidth;
    let at = left + slot + 6;
    if (at + tipWidth > width) at = left - tipWidth - 6;
    tip.current.style.left = `${Math.max(0, Math.min(at, width - tipWidth))}px`;
    // Follows the bar's height, clear of the time labels.
    const bar = plotHeight - sum(shown[active]!) * unit - 10;
    const lowest = plotHeight - tip.current.offsetHeight;
    tip.current.style.top = `${Math.max(0, Math.min(lowest, bar))}px`;
  });

  const point = (index: number) => {
    if (!holding) setHeld({ step: stepKey, starts: buckets.map((b) => b.start), max });
    setActive(index);
  };
  const release = () => {
    setActive(null);
    setHeld(null);
  };

  const onPointerMove = (event: React.PointerEvent) => {
    const box = plot.current!.getBoundingClientRect();
    const at = event.clientX - box.left - gutter;
    const index = Math.floor((at / (box.width - gutter)) * slots);
    if (at >= 0 && index < shown.length && event.clientY - box.top <= plotHeight) point(index);
    else if (document.activeElement !== plot.current) release();
    else setActive(null);
  };

  const onKeyDown = (event: React.KeyboardEvent) => {
    const last = shown.length - 1;
    const from = active ?? last + 1;
    const to = {
      ArrowLeft: Math.max(0, from - 1),
      ArrowRight: Math.min(last, from + 1),
      Home: 0,
      End: last,
    }[event.key];
    if (to !== undefined) {
      event.preventDefault();
      point(to);
    } else if (event.key === 'Escape') release();
  };

  const legend = series.filter((s) => s.status !== 'Cancelled' || shown.some((b) => b.Cancelled));

  return (
    <Panel
      title="Threads over time"
      action={
        <span className="flex flex-wrap justify-end gap-3">
          {legend.map((s) => (
            <span key={s.status} className="flex items-center gap-1.5">
              <i className={cn('h-2 w-2 rounded-sm', s.color)} />
              {s.status}
            </span>
          ))}
        </span>
      }
    >
      <div className="mx-5 mb-3.5 mt-5">
        <div
          ref={plot}
          tabIndex={0}
          role="group"
          aria-label="Threads over time. Arrow keys read each bar."
          onPointerMove={onPointerMove}
          onPointerLeave={() => document.activeElement !== plot.current && release()}
          onFocus={(event) => {
            // A click focuses too, and the pointer already says which bar.
            if (!event.currentTarget.matches(':focus-visible') || !shown.length) return;
            const last = shown.map(sum).reduce((found, n, i) => (n ? i : found), shown.length - 1);
            point(last);
          }}
          onBlur={release}
          onKeyDown={onKeyDown}
          // The ring stands clear of the labels that hang past the plot.
          className={cn(
            'relative h-[172px] rounded focus-visible:outline-offset-[10px]',
            focusRing.replace('focus-visible:outline-offset-2', '')
          )}
        >
          {[0, 1, 2, 3].map((n) => {
            const y = plotHeight - n * tick * unit;
            return (
              <div key={n}>
                <i
                  className="absolute right-0 h-px bg-[rgb(var(--color-background-canvas-muted))]"
                  style={{ top: y, left: gutter }}
                />
                <span
                  className="text-muted absolute left-0 text-right font-mono text-xs leading-[18px]"
                  style={{ top: y - 9, width: gutter - 10 }}
                >
                  {!loading && shortNumber(n * tick)}
                </span>
              </div>
            );
          })}
          {active !== null && (
            <i
              data-band
              className="bg-canvasSubtle absolute top-0 h-[150px]"
              style={{ left: x(active), width: `calc((100% - ${gutter}px) / ${slots})` }}
            />
          )}
          {shown.map((bucket, i) => {
            const label = axisLabel(bucket.start, i, shown.length, step);
            const stack = series.filter((s) => bucket[s.status] > 0);
            return (
              <div key={bucket.start}>
                {stack.length > 0 && (
                  <div
                    data-bar
                    className="absolute bottom-[22px] flex flex-col-reverse gap-px"
                    style={{
                      left: x(i + 0.19),
                      width: `calc((100% - ${gutter}px) * ${0.62 / slots})`,
                    }}
                  >
                    {stack.map((s) => (
                      <i
                        key={s.status}
                        className={cn('block w-full last:rounded-t-[3px]', s.color)}
                        style={{ height: Math.max(2, bucket[s.status] * unit - 1) }}
                      />
                    ))}
                  </div>
                )}
                {label && (
                  <span
                    className="text-muted absolute top-[156px] -translate-x-1/2 whitespace-nowrap font-mono text-xs leading-[18px]"
                    style={{ left: x(i + 0.5) }}
                  >
                    {label}
                  </span>
                )}
              </div>
            );
          })}
          {empty && max === 0 && (
            <div
              className="text-muted absolute right-0 top-0 flex h-[150px] items-center justify-center text-sm"
              style={{ left: gutter }}
            >
              <span className="bg-canvasBase px-2">{empty}</span>
            </div>
          )}
          {hovered && (
            <div
              ref={tip}
              data-tip
              className="bg-contrast text-onContrast group/tip pointer-events-none absolute z-10 whitespace-pre rounded px-2.5 py-1.5 font-mono text-xs"
            >
              {text.map((part, i) => (
                <Fragment key={i}>
                  {i > 0 && <span className="group-data-[stacked]/tip:hidden">{'  |  '}</span>}
                  <span className="group-data-[stacked]/tip:block">{part}</span>
                </Fragment>
              ))}
            </div>
          )}
          <span className="sr-only" aria-live="polite">
            {text.join(', ')}
          </span>
        </div>
      </div>
    </Panel>
  );
}
