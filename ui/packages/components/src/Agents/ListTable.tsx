import { useMemo, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AgentIcon } from './AgentIcon';
import { focusRing, hairline } from './primitives';

export type ListColumn<T> = {
  id: string;
  header: string;
  align?: 'left' | 'right';
  // Pixels, padding included. Columns without one share what is left.
  width?: number;
  cell: (row: T) => React.ReactNode;
  // Present when the column can be sorted by clicking its header.
  sortValue?: (row: T) => number | string;
  // Sortable by the caller, which passes `sort` and `onSortChange`.
  sortable?: boolean;
};

export type ListSort = { id: string; desc: boolean };

const flexibleMinWidth = 200;

// A grey tray holding a header row and an inner card of clickable rows.
export function ListTable<T>({
  columns,
  rows,
  rowKey,
  rowHref,
  onOpen,
  isLoading,
  empty,
  defaultSort,
  sort: controlledSort,
  onSortChange,
  footer,
}: {
  columns: ListColumn<T>[];
  rows: T[];
  rowKey: (row: T) => string;
  rowHref: (row: T) => string;
  onOpen: (row: T) => void;
  isLoading?: boolean;
  empty: React.ReactNode;
  defaultSort?: ListSort;
  // When set, the caller orders the rows and the table only shows the state.
  sort?: ListSort;
  onSortChange?: (sort: ListSort) => void;
  footer?: React.ReactNode;
}) {
  const [localSort, setSort] = useState<ListSort | undefined>(defaultSort);
  const sort = controlledSort ?? localSort;
  const canSort = (column: ListColumn<T>) =>
    onSortChange ? Boolean(column.sortable) : Boolean(column.sortValue);

  const sorted = useMemo(() => {
    const column = columns.find((c) => c.id === sort?.id);
    if (onSortChange || !sort || !column?.sortValue) return rows;
    const value = column.sortValue;
    return [...rows].sort((a, b) => {
      const av = value(a);
      const bv = value(b);
      const result = av < bv ? -1 : av > bv ? 1 : 0;
      return sort.desc ? -result : result;
    });
  }, [rows, columns, sort, onSortChange]);

  const toggle = (column: ListColumn<T>) => {
    const next =
      sort?.id === column.id ? { id: column.id, desc: !sort.desc } : { id: column.id, desc: true };
    if (onSortChange) onSortChange(next);
    else setSort(next);
  };

  const padding = (c: number) => cn('px-2', c === 0 && 'pl-4', c === columns.length - 1 && 'pr-4');
  const align = (column: ListColumn<T>) => (column.align === 'right' ? 'text-right' : 'text-left');
  const minWidth = columns.reduce((sum, c) => sum + (c.width ?? flexibleMinWidth), 0);

  // The card's border and corners are drawn by its edge cells.
  const edge = (r: number, c: number, last: number) =>
    cn(
      'border-t',
      hairline,
      c === 0 && 'border-l',
      c === columns.length - 1 && 'border-r',
      r === 0 && c === 0 && 'rounded-tl-[10px]',
      r === 0 && c === columns.length - 1 && 'rounded-tr-[10px]',
      r === last && 'border-b',
      r === last && c === 0 && 'rounded-bl-[10px]',
      r === last && c === columns.length - 1 && 'rounded-br-[10px]'
    );

  return (
    <section className="bg-canvasSubtle overflow-x-auto rounded-xl px-1 pb-1">
      <table
        className="w-full table-fixed border-separate border-spacing-0 whitespace-nowrap text-sm"
        style={{ minWidth }}
      >
        <colgroup>
          {columns.map((column) => (
            <col key={column.id} style={{ width: column.width }} />
          ))}
        </colgroup>
        <thead>
          <tr>
            {columns.map((column, c) => {
              const active = sort?.id === column.id;
              // The order the list opens in needs no mark until it is changed.
              const marked =
                active && !(sort?.id === defaultSortId(defaultSort) && sort?.desc === true);
              return (
                <th
                  key={column.id}
                  scope="col"
                  className={cn('text-muted py-2.5 font-normal', padding(c), align(column))}
                  aria-sort={active ? (sort?.desc ? 'descending' : 'ascending') : undefined}
                >
                  {canSort(column) ? (
                    <button
                      type="button"
                      onClick={() => toggle(column)}
                      className={cn(
                        'hover:text-basis group/sort inline-flex items-center gap-1 rounded',
                        column.align === 'right' && 'flex-row-reverse',
                        marked && 'text-basis',
                        focusRing
                      )}
                    >
                      {column.header}
                      <AgentIcon
                        name="down"
                        className={cn(
                          'h-2.5 w-2.5',
                          active && !sort?.desc && 'rotate-180',
                          !marked && 'hidden group-hover/sort:block group-focus-visible/sort:block',
                          !marked && column.align !== 'right' && '-mr-3.5',
                          !marked && column.align === 'right' && '-ml-3.5'
                        )}
                      />
                    </button>
                  ) : (
                    column.header
                  )}
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody>
          {sorted.map((row, r) => (
            <tr
              key={rowKey(row)}
              tabIndex={0}
              role="link"
              onClick={(event) => {
                if (event.metaKey || event.ctrlKey || event.shiftKey) {
                  window.open(rowHref(row), '_blank');
                } else onOpen(row);
              }}
              onAuxClick={(event) => {
                // The first cell's link opens itself on a middle click.
                if (event.button === 1 && !(event.target as Element).closest('a')) {
                  window.open(rowHref(row), '_blank');
                }
              }}
              onKeyDown={(event) => {
                if (event.key === 'Enter') onOpen(row);
              }}
              className="group cursor-pointer outline-none"
            >
              {columns.map((column, c) => (
                <td
                  key={column.id}
                  className={cn(
                    'bg-canvasBase text-basis group-hover:bg-canvasSubtle group-focus-visible:bg-canvasSubtle overflow-hidden py-3',
                    'group-focus-visible:shadow-[inset_0_2px_0_rgb(var(--color-foreground-link)),inset_0_-2px_0_rgb(var(--color-foreground-link))]',
                    padding(c),
                    align(column),
                    edge(r, c, sorted.length - 1)
                  )}
                >
                  {c === 0 ? (
                    <a
                      href={rowHref(row)}
                      onClick={(event) => {
                        // Let modified clicks open a new tab; plain clicks navigate in-app.
                        if (event.metaKey || event.ctrlKey || event.shiftKey) {
                          event.stopPropagation();
                        } else {
                          event.preventDefault();
                        }
                      }}
                      className="block"
                      tabIndex={-1}
                    >
                      {column.cell(row)}
                    </a>
                  ) : (
                    column.cell(row)
                  )}
                </td>
              ))}
            </tr>
          ))}
          {sorted.length === 0 && (
            <tr>
              <td
                colSpan={columns.length}
                className={cn(
                  'bg-canvasBase text-muted whitespace-normal rounded-[10px] border px-4 py-3',
                  hairline
                )}
              >
                {isLoading ? 'Loading...' : empty}
              </td>
            </tr>
          )}
        </tbody>
      </table>
      {footer && sorted.length > 0 && <div className="text-muted px-3 pt-2 text-xs">{footer}</div>}
    </section>
  );
}

function defaultSortId(sort: ListSort | undefined): string {
  return sort?.id ?? 'lastActivity';
}
