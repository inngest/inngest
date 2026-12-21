import { useMemo, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';
import { RiArrowDownSLine, RiArrowUpSLine } from '@remixicon/react';

export type ListColumn<T> = {
  id: string;
  header: string;
  align?: 'left' | 'right';
  cell: (row: T) => React.ReactNode;
  // Present when the column can be sorted by clicking its header.
  sortValue?: (row: T) => number | string;
  // Sortable by the caller, which passes `sort` and `onSortChange`.
  sortable?: boolean;
};

export type ListSort = { id: string; desc: boolean };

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
    if (!canSort(column)) return;
    const next =
      sort?.id === column.id ? { id: column.id, desc: !sort.desc } : { id: column.id, desc: true };
    if (onSortChange) onSortChange(next);
    else setSort(next);
  };

  const cellClass = (column: ListColumn<T>) =>
    cn('px-4 py-3 text-sm', column.align === 'right' ? 'text-right' : 'text-left');

  return (
    <section className="bg-canvasSubtle overflow-x-auto rounded-lg p-1">
      <table className="w-full border-separate border-spacing-0 whitespace-nowrap">
        <thead>
          <tr>
            {columns.map((column) => {
              const active = sort?.id === column.id;
              return (
                <th
                  key={column.id}
                  scope="col"
                  className={cn(
                    'text-muted px-4 py-2.5 text-sm font-normal',
                    column.align === 'right' ? 'text-right' : 'text-left'
                  )}
                  aria-sort={active ? (sort?.desc ? 'descending' : 'ascending') : undefined}
                >
                  {canSort(column) ? (
                    <button
                      type="button"
                      onClick={() => toggle(column)}
                      className={cn(
                        'hover:text-basis inline-flex items-center gap-0.5',
                        active && 'text-basis'
                      )}
                    >
                      {column.header}
                      {active &&
                        (sort?.desc ? (
                          <RiArrowDownSLine className="h-4 w-4" />
                        ) : (
                          <RiArrowUpSLine className="h-4 w-4" />
                        ))}
                    </button>
                  ) : (
                    column.header
                  )}
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody className="bg-canvasBase">
          {sorted.map((row, index) => (
            <tr
              key={rowKey(row)}
              tabIndex={0}
              role="link"
              onClick={() => onOpen(row)}
              onKeyDown={(event) => {
                if (event.key === 'Enter') onOpen(row);
              }}
              className="hover:bg-canvasMuted focus-visible:bg-canvasMuted group cursor-pointer outline-none"
            >
              {columns.map((column, c) => (
                <td
                  key={column.id}
                  className={cn(
                    cellClass(column),
                    'border-subtle text-basis border-x-0 border-b',
                    index === 0 && 'border-t',
                    index === 0 && c === 0 && 'rounded-tl-md',
                    index === 0 && c === columns.length - 1 && 'rounded-tr-md',
                    index === sorted.length - 1 && 'border-b',
                    index === sorted.length - 1 && c === 0 && 'rounded-bl-md',
                    index === sorted.length - 1 && c === columns.length - 1 && 'rounded-br-md',
                    c === 0 && 'border-l',
                    c === columns.length - 1 && 'border-r'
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
        </tbody>
      </table>
      {sorted.length === 0 && (
        <div className="bg-canvasBase border-subtle text-muted rounded-md border px-4 py-8 text-center text-sm">
          {isLoading ? 'Loading...' : empty}
        </div>
      )}
      {footer && sorted.length > 0 && (
        <div className="text-muted px-4 py-2.5 text-xs">{footer}</div>
      )}
    </section>
  );
}
