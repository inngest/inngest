import {
  DropdownMenu,
  DropdownMenuTrigger,
  DropdownMenuContent,
  DropdownMenuItem,
} from '@inngest/components/DropdownMenu';
import { Button } from '@inngest/components/Button';
import {
  RiArrowDownSLine,
  RiCheckLine,
  RiCloseLine,
  RiFilter3Line,
} from '@remixicon/react';
import { useRef, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

export type LogFilter = {
  label: string;
  value: string;
  options: string[];
  onChange: (value: string) => void;
};

export function LogFilters({ filters }: { filters: LogFilter[] }) {
  const addButton = useRef<HTMLButtonElement>(null);
  const triggers = useRef(new Map<string, HTMLButtonElement>());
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
            <DropdownMenu
              modal={false}
              open={open === label}
              onOpenChange={(next) => setOpen(next ? label : '')}
            >
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  ref={(node) => {
                    if (node) triggers.current.set(label, node);
                    else triggers.current.delete(label);
                  }}
                  className="hover:bg-canvasSubtle data-[state=open]:bg-canvasSubtle inline-flex min-w-0 items-center gap-1.5 rounded-l-md px-2"
                >
                  <span className="text-muted">{label}</span>
                  <span className="max-w-40 truncate font-medium">
                    {value === options[0] ? 'All' : value}
                  </span>
                  <RiArrowDownSLine size={14} aria-hidden="true" />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent
                onEscapeKeyDown={() => triggers.current.get(label)?.focus()}
                align="start"
                aria-label={`Choose ${label}`}
                collisionPadding={10}
                className="max-h-64 overflow-y-auto"
              >
                {options.map((option) => (
                  <DropdownMenuItem
                    key={option}
                    role="menuitemradio"
                    aria-checked={option === value}
                    onSelect={() => {
                      onChange(option);
                      triggers.current.get(label)?.focus();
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
                  </DropdownMenuItem>
                ))}
              </DropdownMenuContent>
            </DropdownMenu>
            <button
              type="button"
              aria-label={`Remove ${label} filter`}
              className="border-subtle hover:bg-canvasSubtle text-muted hover:text-basis rounded-r-md border-l px-1.5"
              onClick={() => {
                reset(filter);
                requestAnimationFrame(() => addButton.current?.focus());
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
        <DropdownMenu
          modal={false}
          open={open === 'add'}
          onOpenChange={(next) =>
            setOpen((current) =>
              next ? 'add' : current === 'add' ? '' : current,
            )
          }
        >
          <DropdownMenuTrigger asChild>
            <Button
              ref={addButton}
              size="small"
              kind="secondary"
              appearance="outlined"
              className="h-7"
              iconSide="left"
              icon={<RiFilter3Line />}
              label="Add filter"
            />
          </DropdownMenuTrigger>
          <DropdownMenuContent
            onEscapeKeyDown={() => addButton.current?.focus()}
            aria-label="Add filter"
            align="start"
            collisionPadding={10}
            className="w-40"
          >
            {available.map(({ label }) => (
              <DropdownMenuItem
                key={label}
                onSelect={() => {
                  setAdded([...order, label]);
                  setOpen(label);
                }}
              >
                {label}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
      {visible.length > 1 && (
        <button
          type="button"
          className="text-muted hover:text-basis text-xs"
          onClick={() => {
            visible.forEach(reset);
            requestAnimationFrame(() => addButton.current?.focus());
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
