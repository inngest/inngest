import { type ReactNode } from 'react';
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
  className,
}: {
  rows: T[];
  columns: Column<T>[];
  empty: string;
  onOpen?: (item: T) => void;
  className?: string;
}) {
  return (
    <div
      className={cn(
        'bg-canvasSubtle overflow-x-auto rounded-lg p-0.5 pt-0 text-sm [&_tbody]:bg-canvasBase [&_tr:focus-visible]:outline-offset-[-2px] [&_tr:focus-visible]:outline-2 [&_tr:focus-visible]:outline',
        '[@container(max-width:740px)]:[&_tr>*]:!px-2 [&_tbody]:tabular-nums',
        columns.at(-1)?.label === '' &&
          '[&_th:last-child]:w-12 [&_td:last-child]:text-muted',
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
      <Table<{ item: T }>
        data={rows.map((item) => ({ item }))}
        cellClassName="py-3 whitespace-nowrap"
        blankState={empty}
        onRowClick={onOpen ? (row) => onOpen(row.original.item) : undefined}
        columns={columns.map(({ label, render }) => ({
          id: label || 'details',
          header: () => <ComputeLabel label={label} />,
          cell: ({ row }) => render(row.original.item),
          enableSorting: false,
        }))}
      />
    </div>
  );
}
