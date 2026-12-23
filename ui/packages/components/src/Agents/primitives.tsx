import { useEffect, useState } from 'react';
import { Listbox } from '@headlessui/react';
import { cn } from '@inngest/components/utils/classNames';
import { formatMilliseconds } from '@inngest/components/utils/date';

import { AgentIcon, type AgentIconName } from './AgentIcon';

export function duration(ms: number): string {
  if (ms < 1000) return `${Math.max(Math.round(ms), 0)}ms`;
  if (ms < 10_000) return `${(ms / 1000).toFixed(1)}s`;
  // "2m 02s", so a column of them lines up.
  return formatMilliseconds(ms).replace(/m (\d)s$/, 'm 0$1s');
}

function ago(value: string): string {
  const minutes = Math.floor((Date.now() - new Date(value).getTime()) / 60_000);
  if (minutes < 1) return 'Now';
  if (minutes < 60) return `${minutes}m ago`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)}h ago`;
  return `${Math.floor(minutes / 1440)}d ago`;
}

// One decimal, none when it is a whole number: 4.9%, 7%.
export function percent(part: number, whole: number): string {
  return `${Number(((part / whole) * 100).toFixed(1))}%`;
}

const dollars = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' });

export function cost(usd: number): string {
  return usd < 0.01 ? '<$0.01' : dollars.format(usd);
}

// "4m ago", with the exact time on hover.
const ticking = new Set<() => void>();
let clock: ReturnType<typeof setInterval> | undefined;

// An unchanged list does not render again by itself. One timer, so ages and an
// order taken from them change together.
export function useTick() {
  const [, setTicks] = useState(0);
  useEffect(() => {
    const tick = () => setTicks((n) => n + 1);
    ticking.add(tick);
    clock ??= setInterval(() => ticking.forEach((each) => each()), 15_000);
    return () => {
      ticking.delete(tick);
      if (ticking.size > 0) return;
      clearInterval(clock);
      clock = undefined;
    };
  }, []);
}

export function Ago({ value }: { value: string }) {
  useTick();
  return (
    <time dateTime={value} title={new Date(value).toLocaleString()}>
      {ago(value)}
    </time>
  );
}

// The design's one-pixel hairline: the same grey as canvasMuted in both themes.
export const hairline = 'border-[rgb(var(--color-background-canvas-muted))]';

export const focusRing =
  'focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[rgb(var(--color-foreground-link))]';

export const linkClass = cn('text-link cursor-pointer font-medium hover:underline', focusRing);

export function buttonClass({
  kind = 'secondary',
  size = 'base',
  iconOnly = false,
}: {
  kind?: 'secondary' | 'primary';
  size?: 'base' | 'small';
  iconOnly?: boolean;
} = {}) {
  return cn(
    'inline-flex items-center justify-center gap-1.5 whitespace-nowrap rounded-md border font-medium disabled:cursor-default disabled:opacity-40',
    size === 'small' ? 'h-6 px-2 text-xs' : 'h-8 px-3 text-sm',
    iconOnly && (size === 'small' ? 'w-6 px-0' : 'w-8 px-0'),
    kind === 'primary'
      ? 'border-[#1a7f4b] bg-[#1a7f4b] text-white hover:brightness-[1.08] dark:border-[#7fd6a8] dark:bg-[#7fd6a8]'
      : 'border-muted bg-canvasBase text-basis hover:bg-canvasSubtle disabled:hover:bg-canvasBase',
    focusRing
  );
}

export function Button({
  kind,
  size,
  iconOnly,
  className,
  type = 'button',
  ...props
}: React.ButtonHTMLAttributes<HTMLButtonElement> & Parameters<typeof buttonClass>[0]) {
  return (
    <button
      type={type}
      className={cn(buttonClass({ kind, size, iconOnly }), className)}
      {...props}
    />
  );
}

export function Pill({
  tone = 'default',
  square = false,
  className,
  children,
}: {
  tone?: 'default' | 'error';
  square?: boolean;
  className?: string;
  children: React.ReactNode;
}) {
  return (
    <span
      className={cn(
        'inline-flex h-5 items-center px-2 text-xs font-medium',
        square ? 'rounded' : 'rounded-full',
        tone === 'error' ? 'bg-status-failed text-white' : 'bg-[rgb(var(--color-border-subtle))]',
        className
      )}
    >
      {children}
    </span>
  );
}

const statuses: Record<string, { dot: string; text: string }> = {
  completed: {
    dot: 'bg-[#5fb98b] dark:bg-[#3f9a6d]',
    text: 'text-[#1a7f4b] dark:text-[#7fd6a8]',
  },
  failed: { dot: 'bg-status-failed', text: 'text-error' },
  running: { dot: 'border-2 border-[rgb(var(--color-foreground-link))]', text: 'text-link' },
  queued: { dot: 'border-2 border-[#9173c4] dark:border-[#b79be6]', text: '' },
  cancelled: { dot: 'bg-[#a3a3a3] dark:bg-[#7a7a7a]', text: '' },
};

function statusStyle(status: string) {
  const key = status.toLowerCase();
  return statuses[key === 'stopped' ? 'cancelled' : key] ?? statuses.cancelled!;
}

// Running and queued are rings, every other status a solid dot.
export function StatusDot({ status, className }: { status: string; className?: string }) {
  return (
    <span
      role="img"
      aria-label={status}
      className={cn('block h-2.5 w-2.5 shrink-0 rounded-full', statusStyle(status).dot, className)}
    />
  );
}

export function StatusLabel({
  status,
  label,
  className,
}: {
  status: string;
  // Defaults to the status itself.
  label?: React.ReactNode;
  className?: string;
}) {
  const style = statusStyle(status);
  return (
    <span
      className={cn('inline-flex items-center gap-1.5 whitespace-nowrap', style.text, className)}
    >
      <span aria-hidden="true" className={cn('h-2.5 w-2.5 shrink-0 rounded-full', style.dot)} />
      {label ?? status}
    </span>
  );
}

// A titled grey tray holding a bordered card: the container every section of
// the agents pages sits in.
export function Panel({
  title,
  action,
  children,
  className,
  flush = false,
}: {
  title?: React.ReactNode;
  action?: React.ReactNode;
  children: React.ReactNode;
  className?: string;
  // Lets children supply their own cards (e.g. one per run).
  flush?: boolean;
}) {
  const header = Boolean(title || action);
  return (
    <section className={cn('bg-canvasSubtle rounded-xl px-1 pb-1', !header && 'pt-1', className)}>
      {header && (
        <div className="flex min-h-[48px] items-center justify-between gap-3 pl-4 pr-3">
          <h2 className="text-basis text-base font-medium">{title}</h2>
          {action && <div className="text-muted text-xs">{action}</div>}
        </div>
      )}
      {flush ? (
        <div className="flex flex-col gap-1">{children}</div>
      ) : (
        <PanelCard>{children}</PanelCard>
      )}
    </section>
  );
}

export function PanelCard({
  children,
  className,
}: {
  children: React.ReactNode;
  className?: string;
}) {
  return (
    <div className={cn('bg-canvasBase overflow-hidden rounded-[10px] border', hairline, className)}>
      {children}
    </div>
  );
}

export function StatCards({ children }: { children: React.ReactNode }) {
  // Four cards that do not fit in a row go in pairs, not three and one.
  return (
    <div className="[container-type:inline-size]">
      <div className="flex flex-wrap gap-4 [@container(max-width:559px)]:[&:has(>:nth-child(4))>*]:basis-[40%]">
        {children}
      </div>
    </div>
  );
}

export function StatCard({
  label,
  value,
  detail,
  action,
  tone = 'default',
}: {
  label: string;
  value: React.ReactNode;
  detail?: React.ReactNode;
  action?: { label: string; onClick: () => void };
  tone?: 'default' | 'error';
}) {
  return (
    <div
      className={cn(
        'bg-canvasBase flex min-w-[8rem] flex-1 items-center gap-2 rounded-md border px-[18px] py-3.5 shadow-[0_1px_2px_#0000000d]',
        hairline
      )}
    >
      <div className="text-basis min-w-0 flex-1 text-sm">
        {label}
        <div className="mt-0.5 flex flex-wrap items-baseline gap-x-2">
          <b
            className={cn(
              'text-2xl font-normal leading-8',
              tone === 'error' ? 'text-error' : 'text-basis'
            )}
          >
            {value}
          </b>
          {detail && <span className="text-muted whitespace-nowrap text-xs">{detail}</span>}
        </div>
      </div>
      {action && (
        <button type="button" onClick={action.onClick} className={cn('text-sm', linkClass)}>
          {action.label}
        </button>
      )}
    </div>
  );
}

export function Field({
  label,
  children,
  mono = false,
}: {
  label: string;
  children: React.ReactNode;
  mono?: boolean;
}) {
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <span className="text-muted text-xs">{label}</span>
      <span className={cn('text-basis text-sm', mono && 'font-mono')}>{children}</span>
    </div>
  );
}

export type FilterOption = { value: string; label: string };

// A filter from a link can name what is not on offer; it must not read as "All".
export function withChosen(options: FilterOption[], value: string): FilterOption[] {
  if (!value || options.some((option) => option.value === value)) return options;
  return [...options, { value, label: value }];
}

// "Label | value v" filter, as in the lists' filter bars.
export function FilterSelect({
  label,
  value,
  options,
  onChange,
  defaultValue = '',
}: {
  label: string;
  value: string;
  options: FilterOption[];
  onChange: (value: string) => void;
  // The value is drawn muted until it differs from this.
  defaultValue?: string;
}) {
  const selected = options.find((option) => option.value === value) ?? options[0];
  return (
    <Listbox value={value} onChange={onChange}>
      <div className="border-muted bg-canvasBase relative inline-flex h-6 items-center rounded border text-xs">
        <Listbox.Label className="border-muted text-basis whitespace-nowrap border-r px-1.5 leading-[22px]">
          {label}
        </Listbox.Label>
        <Listbox.Button
          className={cn(
            'flex h-[22px] cursor-pointer items-center gap-1.5 rounded-r-[3px] px-1.5',
            value === defaultValue ? 'text-muted' : 'text-basis',
            focusRing
          )}
        >
          <span className="max-w-[12rem] truncate">{selected?.label}</span>
          <AgentIcon name="down" className="h-2.5 w-2.5" />
        </Listbox.Button>
        <Listbox.Options
          className={cn(
            'bg-canvasBase absolute left-0 top-7 z-20 max-h-72 min-w-[140px] overflow-auto whitespace-nowrap rounded-md border p-1 shadow-[0_4px_12px_#0000001f] focus:outline-none',
            hairline
          )}
        >
          {options.map((option) => (
            <Listbox.Option
              key={option.value}
              value={option.value}
              title={option.label}
              className={({ active, selected }) =>
                cn(
                  // A name too long for the window would scroll the page sideways.
                  'text-basis max-w-xs cursor-pointer truncate rounded px-2 py-1 leading-[18px]',
                  (active || selected) && 'bg-canvasSubtle'
                )
              }
            >
              {option.label}
            </Listbox.Option>
          ))}
        </Listbox.Options>
      </div>
    </Listbox>
  );
}

export function FilterSearch({
  value,
  onChange,
  placeholder,
}: {
  value: string;
  onChange: (value: string) => void;
  placeholder: string;
}) {
  return (
    <input
      value={value}
      onChange={(event) => onChange(event.target.value)}
      aria-label={placeholder}
      placeholder={placeholder}
      className={cn(
        'border-muted bg-canvasBase text-basis placeholder:text-muted h-6 w-60 min-w-0 max-w-60 grow basis-24 rounded border px-1.5 py-0 text-xs focus:border-[rgb(var(--color-border-muted))] focus:ring-0',
        focusRing
      )}
    />
  );
}

export function FilterBar({
  children,
  onClear,
}: {
  children: React.ReactNode;
  // Shown only when given.
  onClear?: () => void;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      {children}
      {onClear && (
        <button
          type="button"
          onClick={onClear}
          className={cn('text-basis ml-auto rounded text-xs font-medium', focusRing)}
        >
          Clear filters
        </button>
      )}
    </div>
  );
}

const tileSizes = {
  small: { box: 'h-6 w-6 rounded-md', icon: 'h-3 w-3' },
  base: { box: 'h-6 w-6 rounded-md', icon: 'h-3 w-3' },
  medium: { box: 'h-7 w-7 rounded-lg', icon: 'h-3.5 w-3.5' },
  large: { box: 'h-9 w-9 rounded-[10px]', icon: 'h-4 w-4' },
};

// The small rounded square that marks who or what a row is.
export function IconBox({
  kind,
  filled = false,
  failed = false,
  size = 'base',
  className,
}: {
  kind: AgentIconName;
  // The lead agent's inverted tile.
  filled?: boolean;
  failed?: boolean;
  size?: keyof typeof tileSizes;
  className?: string;
}) {
  return (
    <span
      className={cn(
        'flex shrink-0 items-center justify-center border shadow-[0_1px_2px_#0000000f]',
        tileSizes[size].box,
        filled
          ? 'bg-contrast text-onContrast border-transparent'
          : cn('bg-canvasBase text-basis', hairline),
        failed && 'text-error border-[1.5px] border-[#e5574d] dark:border-[#cb2a1d]',
        className
      )}
    >
      <AgentIcon name={kind} className={tileSizes[size].icon} />
    </span>
  );
}
