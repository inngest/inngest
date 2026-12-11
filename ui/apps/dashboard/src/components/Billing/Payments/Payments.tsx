import { useMemo, useRef } from 'react';
import { Link } from '@inngest/components/Link';
import { Skeleton } from '@inngest/components/Skeleton/Skeleton';
import { Table, TextCell } from '@inngest/components/Table';
import { cn } from '@inngest/components/utils/classNames';
import { formatDayString } from '@inngest/components/utils/date';
import { createColumnHelper } from '@tanstack/react-table';
import { useQuery } from 'urql';

import PaymentStatusPill from '@/components/Billing/Payments/PaymentStatusPill';
import { graphql } from '@/gql';

const GetInvoicesDocument = graphql(`
  query GetInvoices {
    account {
      invoices {
        number
        status
        createdAt
        amountLabel
        invoiceURL
      }
    }
  }
`);

type TableRow = {
  status: string;
  number: string;
  createdAt: string;
  amount: React.ReactNode;
  url: React.ReactNode;
};

const columnHelper = createColumnHelper<TableRow>();

const columns = [
  columnHelper.accessor('status', {
    header: () => <span>Status</span>,
    cell: (props) => <PaymentStatusPill status={props.getValue()} />,
    enableSorting: false,
  }),
  columnHelper.accessor('number', {
    header: () => <span>Invoice</span>,
    cell: (props) => <TextCell>{props.getValue()}</TextCell>,
  }),
  columnHelper.accessor('amount', {
    header: () => <span>Amount</span>,
    cell: (props) => {
      const isVoid = props.row.original.status === 'void';
      return (
        <TextCell>
          <span className={isVoid ? 'text-muted' : ''}>{props.getValue()}</span>
        </TextCell>
      );
    },
    enableSorting: false,
  }),
  columnHelper.accessor('createdAt', {
    header: () => <span>Created at</span>,
    cell: (props) => <TextCell>{props.getValue()}</TextCell>,
    enableSorting: false,
  }),
  columnHelper.accessor('url', {
    header: () => <span />,
    cell: (props) => {
      const url = props.getValue();
      const isOpen = props.row.original.status === 'open';
      if (url) {
        return (
          <Link href={url as string} size="small" target="_blank">
            {isOpen ? 'Pay invoice' : 'View invoice'}
          </Link>
        );
      }
      return null;
    },
    enableSorting: false,
  }),
];

export default function Payments() {
  const tableContainerRef = useRef<HTMLDivElement>(null);
  const [{ data, fetching }] = useQuery({
    query: GetInvoicesDocument,
  });

  const invoices = useMemo(() => data?.account.invoices || [], [data]);

  const tableColumns = useMemo(
    () =>
      fetching
        ? columns.map((column) => ({
            ...column,
            cell: () => <Skeleton className="my-1 block h-4" />,
          }))
        : columns,
    [fetching],
  );

  const paymentTableData = useMemo(() => {
    if (fetching) {
      return Array(columns.length)
        .fill(null)
        .map((_, index) => {
          return {
            // Need an ID to avoid "missing key" errors when rendering rows
            id: index,
          };
        }) as unknown as TableRow[]; // Casting is bad but we need to do this for the loading skeleton
    }

    return invoices.map(
      (invoice): TableRow => ({
        status: invoice.status,
        number: invoice.number,
        createdAt: formatDayString(new Date(invoice.createdAt)),
        amount: invoice.amountLabel,
        url: invoice.invoiceURL,
      }),
    );
  }, [fetching, invoices]);

  return (
    <main
      className={cn(
        'bg-canvasSubtle min-h-0 overflow-auto rounded-lg p-0.5',
        '[&_table]:table-fixed [&_table]:border-separate [&_table]:border-spacing-0',
        '[&_thead]:bg-canvasSubtle [&_thead_tr]:h-10 [&_th]:text-sm [&_th]:font-normal [&_th]:whitespace-normal [&_th]:leading-5',
        '[&_th:first-child]:w-[20%] [&_th:nth-child(2)]:w-[26%] [&_th:nth-child(3)]:w-[14%] [&_th:nth-child(4)]:w-[22%]',
        '[&_td]:px-3 [&_th]:px-3 lg:[&_td]:px-4 lg:[&_th]:px-4',
        '[&_td_p]:whitespace-normal [&_td_p]:break-words [&_td:nth-child(2)_p]:break-all',
        '[&_tbody_tr]:h-16 [&_td]:bg-canvasBase [&_td]:border-light [&_td]:border-b',
        '[&_td:first-child]:border-l-subtle [&_td:first-child]:border-l-[0.5px]',
        '[&_td:last-child]:border-r-subtle [&_td:last-child]:border-r-[0.5px]',
        '[&_tbody_tr:first-child_td]:border-t-subtle [&_tbody_tr:first-child_td]:border-t-[0.5px]',
        '[&_tbody_tr:last-child_td]:border-b-subtle [&_tbody_tr:last-child_td]:border-b-[0.5px]',
        '[&_tbody_tr:first-child_td:first-child]:rounded-tl-md [&_tbody_tr:first-child_td:last-child]:rounded-tr-md',
        '[&_tbody_tr:last-child_td:first-child]:rounded-bl-md [&_tbody_tr:last-child_td:last-child]:rounded-br-md',
        '[&_td[colspan]]:h-40',
      )}
      ref={tableContainerRef}
    >
      <Table
        isLoading={fetching}
        columns={tableColumns}
        data={paymentTableData}
        blankState={!fetching && <p>You have no invoices</p>}
      />
    </main>
  );
}
