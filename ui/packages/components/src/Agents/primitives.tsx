import { Select } from '@inngest/components/Select/Select';
import { cn } from '@inngest/components/utils/classNames';
import { formatMilliseconds } from '@inngest/components/utils/date';
import { RiSearchLine, RiSettings3Line, RiTeamLine, RiUserLine } from '@remixicon/react';

export function duration(ms: number): string {
  if (ms < 1000) return `${Math.max(Math.round(ms), 0)}ms`;
  if (ms < 10_000) return `${(ms / 1000).toFixed(1)}s`;
  return formatMilliseconds(ms);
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
  return (
    <section className={cn('bg-canvasSubtle rounded-lg p-1', className)}>
      {(title || action) && (
        <div className="flex items-center justify-between gap-4 px-4 py-2.5">
          <h2 className="text-basis text-base">{title}</h2>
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
    <div className={cn('bg-canvasBase border-subtle overflow-hidden rounded-md border', className)}>
      {children}
    </div>
  );
}

export function StatCards({ children }: { children: React.ReactNode }) {
  return <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">{children}</div>;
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
    <div className="bg-canvasBase border-subtle relative flex flex-col gap-1 rounded-md border px-5 py-4">
      <span className="text-basis text-sm">{label}</span>
      {action && (
        <button
          type="button"
          onClick={action.onClick}
          className="text-link absolute right-5 top-1/2 -translate-y-1/2 text-sm hover:underline"
        >
          {action.label}
        </button>
      )}
      <span className="flex items-baseline gap-2">
        <span className={cn('text-2xl', tone === 'error' ? 'text-error' : 'text-basis')}>
          {value}
        </span>
        {detail && <span className="text-muted text-xs">{detail}</span>}
      </span>
    </div>
  );
}

export function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <span className="text-muted text-xs">{label}</span>
      <span className="text-basis text-sm">{children}</span>
    </div>
  );
}

export type FilterOption = { value: string; label: string };

// "Label | value v" filter, as in the lists' filter bars.
export function FilterSelect({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: string;
  options: FilterOption[];
  onChange: (value: string) => void;
}) {
  const selected = options.find((option) => option.value === value) ?? options[0];
  const asOption = (option: FilterOption) => ({ id: option.value, name: option.label });
  return (
    <Select
      size="small"
      label={label}
      value={selected ? asOption(selected) : null}
      onChange={(option) => onChange(option.id)}
      className="bg-canvasBase"
    >
      <Select.Button size="small" className="min-w-[5rem] max-w-[12rem]">
        <span className={cn('truncate', value === '' ? 'text-muted' : 'text-basis')}>
          {selected?.label}
        </span>
      </Select.Button>
      <Select.Options className="max-h-72 overflow-auto">
        {options.map((option) => (
          <Select.Option key={option.value} option={asOption(option)}>
            {option.label}
          </Select.Option>
        ))}
      </Select.Options>
    </Select>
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
    <label className="border-muted bg-canvasBase flex h-7 w-64 items-center gap-1.5 rounded border px-2">
      <RiSearchLine className="text-muted h-3.5 w-3.5 shrink-0" />
      <input
        value={value}
        onChange={(event) => onChange(event.target.value)}
        placeholder={placeholder}
        className="text-basis placeholder:text-disabled h-full w-full border-0 bg-transparent p-0 text-xs focus:ring-0"
      />
    </label>
  );
}

export function FilterBar({
  children,
  onClear,
}: {
  children: React.ReactNode;
  // Shown only when a filter is set.
  onClear?: () => void;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      {children}
      {onClear && (
        <button
          type="button"
          onClick={onClear}
          className="text-basis ml-auto text-xs hover:underline"
        >
          Clear filters
        </button>
      )}
    </div>
  );
}

const icons = { agent: RiTeamLine, tool: RiSettings3Line, user: RiUserLine };

// The small rounded square that marks who or what a row is.
export function IconBox({
  kind,
  filled = false,
  failed = false,
  size = 'base',
}: {
  kind: keyof typeof icons;
  filled?: boolean;
  failed?: boolean;
  size?: 'small' | 'base';
}) {
  const Icon = icons[kind];
  return (
    <span
      className={cn(
        'flex shrink-0 items-center justify-center rounded-md border',
        size === 'base' ? 'h-6 w-6' : 'h-5 w-5',
        filled
          ? 'bg-contrast text-onContrast border-transparent'
          : 'bg-canvasBase border-muted text-subtle',
        failed && 'border-error text-error'
      )}
    >
      <Icon className={size === 'base' ? 'h-3.5 w-3.5' : 'h-3 w-3'} />
    </span>
  );
}
