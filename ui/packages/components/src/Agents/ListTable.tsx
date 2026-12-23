import { Component, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AgentIcon } from './AgentIcon';
import { focusRing, hairline } from './primitives';

export type ListColumn<T> = {
  id: string;
  header: string;
  align?: 'left' | 'right';
  // Pixels at a 16px root, padding included. Columns without one share what is left.
  width?: number;
  cell: (row: T) => React.ReactNode;
  // Present when the column can be sorted by clicking its header.
  sortValue?: (row: T) => number | string;
  // Sortable by the caller, which passes `sort` and `onSortChange`.
  sortable?: boolean;
  // Present when the column may be left out of a narrow table, lowest first.
  dropOrder?: number;
};

export type ListSort = { id: string; desc: boolean };

// Room for a 20 character id in mono.
const flexibleMinWidth = 195;
// The tray's side padding, which the columns do not get.
const trayPadding = 8;

// Widths follow the reader's text size.
const rem = (px: number) => `${px / 16}rem`;
const inDesignPixels = (px: number) =>
  (px * 16) / (parseFloat(getComputedStyle(document.documentElement).fontSize) || 16);

// A grey tray holding a header row and an inner card of clickable rows.
const widthOf = <T,>(columns: ListColumn<T>[]) =>
  columns.reduce((sum, c) => sum + (c.width ?? flexibleMinWidth), 0);

// Leaves out optional columns until the rest fit, keeping the sorted one.
function fitColumns<T>(columns: ListColumn<T>[], width: number, sortId?: string) {
  let shown = columns;
  const optional = columns
    .filter((c) => c.dropOrder !== undefined && c.id !== sortId)
    .sort((a, b) => a.dropOrder! - b.dropOrder!);
  for (const column of optional) {
    if (widthOf(shown) <= width) break;
    shown = shown.filter((c) => c !== column);
  }
  return shown;
}

type Held = { scroller: Element; rows: Array<[string, number]> };

const rowsOf = (element: Element) => [...element.querySelectorAll<HTMLElement>('[data-row]')];

function scrollerOf(element: Element): Element | undefined {
  for (let parent = element.parentElement; parent; parent = parent.parentElement) {
    if (/auto|scroll/.test(getComputedStyle(parent).overflowY)) return parent;
  }
  return undefined;
}

// Rows arrive on their own. A reader down in the list keeps the ones on screen
// where they are. A class, since only one can look before the rows are redrawn.
class HoldPlace extends Component<{
  order: string;
  tray: React.RefObject<HTMLElement>;
  children: React.ReactNode;
}> {
  getSnapshotBeforeUpdate(previous: { order: string }): Held | null {
    const tray = this.props.tray.current;
    if (previous.order === this.props.order || !tray) return null;
    const scroller = scrollerOf(tray);
    if (!scroller) return null;
    const view = scroller.getBoundingClientRect();
    // With the header still in view, what is new should show.
    if (tray.getBoundingClientRect().top >= view.top) return null;
    const rows = rowsOf(tray).flatMap((row): Array<[string, number]> => {
      const { top } = row.getBoundingClientRect();
      return top >= view.top && top < view.bottom ? [[row.dataset.row!, top]] : [];
    });
    return { scroller, rows };
  }

  componentDidUpdate(_: unknown, __: unknown, held: Held | null) {
    const tray = this.props.tray.current;
    if (!held || !tray) return;
    const now = new Map(rowsOf(tray).map((row) => [row.dataset.row, row]));
    // The middle shift, so a row that jumped to the top does not take the reader with it.
    const shifts = held.rows
      .flatMap(([key, top]) => {
        const row = now.get(key);
        return row ? [row.getBoundingClientRect().top - top] : [];
      })
      .sort((a, b) => a - b);
    const shift = shifts[Math.floor(shifts.length / 2)];
    if (shift) held.scroller.scrollTop += shift;
  }

  render() {
    return this.props.children;
  }
}

const holdMs = 2000;

// Rows trade places as runs arrive. While the mouse moves over them they stay put,
// so a click lands on the row it was aimed at.
function useStillRows<T>(rows: T[], rowKey: (row: T) => string) {
  const [holding, setHolding] = useState(false);
  const snapshot = useRef<T[]>([]);
  const timer = useRef<ReturnType<typeof setTimeout>>();
  useLayoutEffect(() => {
    if (!holding) snapshot.current = rows;
  });
  useEffect(() => () => clearTimeout(timer.current), []);

  const release = () => {
    clearTimeout(timer.current);
    setHolding(false);
  };
  const hold = (event: React.PointerEvent) => {
    if (event.pointerType !== 'mouse') return;
    clearTimeout(timer.current);
    timer.current = setTimeout(release, holdMs);
    setHolding(true);
  };
  // A key may sort or filter the list, which has to show at once.
  useEffect(() => {
    if (!holding) return;
    const onKey = (event: KeyboardEvent) => {
      // Held to open a row in a new tab.
      if (!['Meta', 'Control', 'Shift', 'Alt'].includes(event.key)) release();
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, [holding]);

  let still = rows;
  if (holding && snapshot.current.length > 0) {
    // A row that has since left stays, or the ones below would move up.
    const now = new Map(rows.map((row) => [rowKey(row), row]));
    still = snapshot.current.map((row) => now.get(rowKey(row)) ?? row);
  }
  return { still, hold, release };
}

export function ListTable<T>({
  columns: allColumns,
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
  const tray = useRef<HTMLElement>(null);
  const [width, setWidth] = useState(Infinity);
  useLayoutEffect(() => {
    const element = tray.current;
    if (!element) return;
    const measure = () => setWidth(inDesignPixels(element.clientWidth - trayPadding));
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  const columns = fitColumns(allColumns, width, sort?.id);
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

  const { still, hold, release } = useStillRows(sorted, rowKey);

  const toggle = (column: ListColumn<T>) => {
    const next =
      sort?.id === column.id ? { id: column.id, desc: !sort.desc } : { id: column.id, desc: true };
    if (onSortChange) onSortChange(next);
    else setSort(next);
  };

  const padding = (c: number) => cn('px-2', c === 0 && 'pl-4', c === columns.length - 1 && 'pr-4');
  const align = (column: ListColumn<T>) => (column.align === 'right' ? 'text-right' : 'text-left');
  const minWidth = widthOf(columns);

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
    <section
      ref={tray}
      className="bg-canvasSubtle overflow-x-auto rounded-xl px-1 pb-1 [overflow-anchor:none]"
    >
      <table
        className="w-full table-fixed border-separate border-spacing-0 whitespace-nowrap text-sm"
        style={{ minWidth: rem(minWidth) }}
      >
        <colgroup>
          {columns.map((column) => (
            <col key={column.id} style={{ width: column.width && rem(column.width) }} />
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
                          // Hangs in the padding, so no header moves when it shows.
                          column.align === 'right' ? '-ml-3.5' : '-mr-3.5'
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
        <HoldPlace order={still.map(rowKey).join()} tray={tray}>
          <tbody onPointerMove={hold} onPointerLeave={release}>
            {still.map((row, r) => (
              <tr
                key={rowKey(row)}
                data-row={rowKey(row)}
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
                      edge(r, c, still.length - 1)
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
            {still.length === 0 && (
              <tr>
                <td
                  colSpan={columns.length}
                  className={cn(
                    'bg-canvasBase text-muted whitespace-normal rounded-[10px] border px-4 py-3',
                    hairline
                  )}
                >
                  {isLoading ? <Loading /> : empty}
                </td>
              </tr>
            )}
          </tbody>
        </HoldPlace>
      </table>
      {footer && sorted.length > 0 && <div className="text-muted px-3 pt-2 text-xs">{footer}</div>}
    </section>
  );
}

// Held back so a quick answer does not flash it.
function Loading() {
  const [shown, setShown] = useState(false);
  useEffect(() => {
    const timer = setTimeout(() => setShown(true), 300);
    return () => clearTimeout(timer);
  }, []);
  return <span className={cn(!shown && 'invisible')}>Loading...</span>;
}

function defaultSortId(sort: ListSort | undefined): string {
  return sort?.id ?? 'lastActivity';
}
