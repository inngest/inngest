import {
  Popover,
  PopoverTrigger,
  PopoverContent,
} from '@inngest/components/Popover';
import { Button } from '@inngest/components/Button';
import {
  RiArrowDownSLine,
  RiCheckLine,
  RiCloseLine,
  RiFilter3Line,
} from '@remixicon/react';
import { useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

export type LogFilter = {
  label: string;
  value: string;
  options: string[];
  onChange: (value: string) => void;
};

export function LogFilters({ filters }: { filters: LogFilter[] }) {
  const [added, setAdded] = useState<string[]>([]);
  const [open, setOpen] = useState('');
  // Instance shortcuts in expanded log rows also activate a filter.
  const visible = filters.filter(
    (f) => added.includes(f.label) || f.value !== f.options[0],
  );
  const available = filters.filter((f) => !visible.includes(f));
  const order = [...new Set([...added, ...visible.map((f) => f.label)])];
  const reset = (filter: LogFilter) => filter.onChange(filter.options[0]);
  return (
    <>
      {order.map((label) => {
        const filter = visible.find((f) => f.label === label);
        if (!filter) return null;
        const { value, options, onChange } = filter;
        return (
          <div
            key={label}
            className="border-muted inline-flex h-7 max-w-full items-stretch rounded-md border text-xs"
          >
            <Popover
              open={open === label}
              onOpenChange={(next) => setOpen(next ? label : '')}
            >
              <PopoverTrigger asChild>
                <button
                  type="button"
                  className="hover:bg-canvasSubtle data-[state=open]:bg-canvasSubtle inline-flex min-w-0 items-center gap-1.5 rounded-l-md px-2"
                >
                  <span className="text-muted">{label}</span>
                  <span className="max-w-40 truncate font-medium">
                    {value === options[0] ? 'All' : value}
                  </span>
                  <RiArrowDownSLine size={14} aria-hidden="true" />
                </button>
              </PopoverTrigger>
              <PopoverContent
                align="start"
                aria-label={`Choose ${label}`}
                collisionPadding={10}
                className="max-h-64 min-w-40 rounded-lg border-subtle p-1 shadow-lg"
              >
                {options.map((option) => (
                  <button
                    type="button"
                    key={option}
                    aria-pressed={option === value}
                    className="hover:bg-canvasSubtle focus-visible:bg-canvasSubtle flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm"
                    onClick={() => {
                      onChange(option);
                      setOpen('');
                    }}
                  >
                    <RiCheckLine
                      size={14}
                      aria-hidden="true"
                      className={cn(
                        'shrink-0',
                        option !== value && 'invisible',
                      )}
                    />
                    <span className="max-w-56 break-all">{option}</span>
                  </button>
                ))}
              </PopoverContent>
            </Popover>
            <button
              type="button"
              aria-label={`Remove ${label} filter`}
              className="border-subtle hover:bg-canvasSubtle text-muted hover:text-basis rounded-r-md border-l px-1.5"
              onClick={() => {
                reset(filter);
                setAdded(order.filter((name) => name !== label));
                setOpen('');
              }}
            >
              <RiCloseLine size={14} />
            </button>
          </div>
        );
      })}
      {available.length > 0 && (
        <Popover
          open={open === 'add'}
          onOpenChange={(next) => setOpen(next ? 'add' : '')}
        >
          <PopoverTrigger asChild>
            <Button
              size="small"
              kind="secondary"
              appearance="outlined"
              className="h-7"
              iconSide="left"
              icon={<RiFilter3Line />}
              label="Add filter"
            />
          </PopoverTrigger>
          <PopoverContent
            aria-label="Add filter"
            align="start"
            collisionPadding={10}
            className="w-40 rounded-lg border-subtle p-1 shadow-lg"
            onCloseAutoFocus={(event) => {
              if (open) event.preventDefault();
            }}
          >
            {available.map(({ label }) => (
              <button
                type="button"
                key={label}
                className="hover:bg-canvasSubtle focus-visible:bg-canvasSubtle block w-full rounded px-2 py-1.5 text-left text-sm"
                onClick={() => {
                  setAdded([...order, label]);
                  setOpen(label);
                }}
              >
                {label}
              </button>
            ))}
          </PopoverContent>
        </Popover>
      )}
      {visible.length > 1 && (
        <button
          type="button"
          className="text-muted hover:text-basis text-xs"
          onClick={() => {
            visible.forEach(reset);
            setAdded([]);
            setOpen('');
          }}
        >
          Clear filters
        </button>
      )}
    </>
  );
}
