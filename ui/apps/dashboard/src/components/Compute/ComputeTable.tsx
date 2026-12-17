import { type ReactElement, type ReactNode } from 'react';
import { Table } from '@inngest/components/Table';
import { cn } from '@inngest/components/utils/classNames';
import { ComputeLabel } from './ComputeLabel';

type Column<T> = {
  label: string;
  render: (item: T) => ReactNode;
};

export function ComputeTable<T>({
  rows,
  columns,
  empty,
  onOpen,
  highlighted,
  expansion,
  className,
}: {
  rows: T[];
  columns: Column<T>[];
  empty: string;
  onOpen?: (item: T) => void;
  highlighted?: (item: T) => boolean;
  expansion?: { ids: string[]; render: (item: T) => ReactElement };
  className?: string;
}) {
  return (
    <div
      className={cn(
        'bg-canvasSubtle overflow-x-auto rounded-lg p-0.5 pt-0 text-sm [&_tbody]:bg-canvasBase [&_tr:focus-visible]:outline-offset-[-2px] [&_tr:focus-visible]:outline-2 [&_tr:focus-visible]:outline',
        '[@container(max-width:740px)]:[&_tr>*]:!px-2 [&_tbody]:tabular-nums',
        className,
      )}
      onKeyDown={(event) => {
        if (
          onOpen &&
          event.target instanceof HTMLTableRowElement &&
          (event.key === 'Enter' || event.key === ' ')
        ) {
          event.preventDefault();
          if (!event.repeat) event.target.click();
        }
      }}
    >
      <Table<{ item: T; id: string }>
        data={rows.map((item, index) => ({ item, id: String(index) }))}
        cellClassName="py-3 whitespace-nowrap"
        isRowHighlighted={
          highlighted ? (row) => highlighted(row.original.item) : undefined
        }
        expandedIDs={expansion?.ids}
        renderSubComponent={
          expansion
            ? ({ row }) => expansion.render(row.original.item)
            : undefined
        }
        blankState={empty}
        onRowClick={onOpen ? (row) => onOpen(row.original.item) : undefined}
        columns={columns.map(({ label, render }) => ({
          id: label,
          header: () => <ComputeLabel label={label} />,
          cell: ({ row }) => render(row.original.item),
          enableSorting: false,
        }))}
      />
    </div>
  );
}
