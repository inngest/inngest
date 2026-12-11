import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Button } from '@inngest/components/Button';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import EntityFilter from '@inngest/components/Filter/EntityFilter';
import { Search } from '@inngest/components/Forms/Search';
import TableBlankState from '@inngest/components/Functions/TableBlankState';
import { InfiniteScrollTrigger } from '@inngest/components/InfiniteScrollTrigger/InfiniteScrollTrigger';
import { type Option } from '@inngest/components/Select/Select';
import { Table } from '@inngest/components/Table';
import useDebounce from '@inngest/components/hooks/useDebounce';
import { type Function, type PageInfo } from '@inngest/components/types/function';
import { cn } from '@inngest/components/utils/classNames';
import { useInfiniteQuery } from '@tanstack/react-query';
import { useNavigate, type LinkComponentProps } from '@tanstack/react-router';

import { useSearchParam, useStringArraySearchParam } from '../hooks/useSearchParams';
import FunctionsStatusFilter from './StatusMenu';
import { useColumns } from './columns';

type RouterTo = NonNullable<LinkComponentProps['to']> | string;

export function FunctionsTable({
  getFunctions,
  getFunctionVolume,
  pathCreator,
  emptyActions,
  apps,
}: {
  emptyActions: React.ReactNode;
  pathCreator: {
    function: (params: { functionSlug: string }) => RouterTo;
    eventType: (params: { eventName: string }) => RouterTo;
    app: (params: { externalAppID: string }) => RouterTo;
  };
  getFunctions: ({
    cursor,
    archived,
    nameSearch,
    appIDs,
  }: {
    cursor: number | null;
    nameSearch: string | null;
    appIDs: string[] | null;
    archived: boolean;
  }) => Promise<{ functions: Omit<Function, 'usage'>[]; pageInfo: PageInfo }>;
  getFunctionVolume: ({
    functionID,
  }: {
    functionID: string;
  }) => Promise<Pick<Function, 'usage' | 'failureRate'>>;
  apps?: Option[];
}) {
  const navigate = useNavigate();
  const columns = useColumns({ pathCreator, getFunctionVolume, fitToWidth: true });

  const [filteredStatus, setFilteredStatus, removeFilteredStatus] = useSearchParam('archived');
  const archived = filteredStatus === 'true';
  const [isScrollable, setIsScrollable] = useState(false);
  const [nameSearch = null, setNameSearch, removeNameSearch] = useSearchParam('nameSearch');
  const [searchInput, setSearchInput] = useState<string>(nameSearch || '');
  const [filteredApp = [], setFilteredApp, removeFilteredApp] =
    useStringArraySearchParam('filterApp');
  const containerRef = useRef<HTMLDivElement>(null);

  const scrollToTop = useCallback(
    (smooth = false) => {
      if (containerRef.current) {
        containerRef.current.scrollTo({
          top: 0,
          behavior: smooth ? 'smooth' : 'auto',
        });
      }
    },
    [containerRef.current]
  );

  const debouncedSearch = useDebounce(() => {
    if (searchInput === '') {
      removeNameSearch();
    } else {
      setNameSearch(searchInput);
    }
    scrollToTop();
  }, 300);

  const onStatusFilterChange = useCallback(
    (value: boolean) => {
      if (value) {
        setFilteredStatus('true');
      } else {
        removeFilteredStatus();
      }
      scrollToTop();
    },
    [setFilteredStatus, removeFilteredStatus]
  );

  const onAppFilterChange = useCallback(
    (value: string[]) => {
      if (value.length > 0) {
        setFilteredApp(value);
      } else {
        removeFilteredApp();
      }
      scrollToTop();
    },
    [setFilteredApp, removeFilteredApp]
  );

  const {
    isPending, // first load, no data
    error,
    fetchNextPage,
    hasNextPage,
    data: functionsData,
    isFetching,
    refetch,
    isFetchingNextPage,
  } = useInfiniteQuery({
    queryKey: ['functions', { archived, nameSearch, appIDs: filteredApp }],
    queryFn: ({ pageParam = 1 }: { pageParam: number }) =>
      getFunctions({
        cursor: pageParam,
        archived,
        nameSearch,
        appIDs: filteredApp.length > 0 ? filteredApp : null,
      }),
    refetchOnWindowFocus: false,
    getNextPageParam: (lastPage) => {
      const { currentPage, totalPages } = lastPage.pageInfo;
      if (typeof totalPages === 'number' && currentPage < totalPages) {
        return currentPage + 1;
      }
    },
    initialPageParam: 1,
  });

  const mergedData = useMemo(() => {
    return (
      functionsData?.pages.flatMap((page) =>
        page.functions.map((e) => ({
          ...e,
          usage: undefined,
        }))
      ) ?? []
    );
  }, [functionsData]);

  const hasFunctionsData = mergedData && mergedData.length > 0;

  useEffect(() => {
    const el = containerRef.current;
    if (el) {
      setIsScrollable(el.scrollHeight > el.clientHeight);
    }
  }, [mergedData]);

  if (error) {
    return <ErrorCard error={error} reset={() => refetch()} />;
  }

  return (
    <div className="bg-canvasBase text-basis no-scrollbar flex min-w-0 flex-1 flex-col overflow-hidden px-4 focus-visible:outline-none lg:px-6">
      <div className="bg-canvasBase sticky top-0 z-10 flex flex-wrap items-center gap-2 py-4">
        <Search
          name="search"
          placeholder="Search by function name"
          value={searchInput}
          className="w-56"
          onUpdate={(value) => {
            setSearchInput(value);
            debouncedSearch();
          }}
        />
        <FunctionsStatusFilter archived={archived} onStatusChange={onStatusFilterChange} />
        {apps && (
          <EntityFilter
            type="app"
            onFilterChange={onAppFilterChange}
            selectedEntities={filteredApp}
            entities={apps}
          />
        )}
      </div>
      <div
        ref={containerRef}
        className={cn(
          'min-h-0 flex-1 overflow-auto rounded-t-lg',
          '[&_table]:bg-canvasSubtle [&_table]:min-w-[540px] [&_table]:table-fixed [&_table]:border-separate [&_table]:border-spacing-0 [&_table]:rounded-t-lg [&_table]:px-0.5',
          '[&_thead]:bg-canvasSubtle [&_th]:whitespace-normal [&_th]:text-sm [&_th]:font-normal [&_th]:leading-4 [&_thead_tr]:h-10',
          '[&_td]:px-2 lg:[&_td]:px-3 [&_th]:px-2 lg:[&_th]:px-3',
          // Keep each trigger accessible when several pills share a narrow cell.
          '[&_td:nth-child(2)>div>div]:grow [&_td:nth-child(2)>div>div]:basis-16 [&_td:nth-child(2)>div]:flex-wrap [&_td:nth-child(2)]:py-1.5 [&_td:nth-child(2)_a]:w-fit [&_td:nth-child(2)_a]:max-w-full',
          // Reserve space for the metrics so long names and newly loaded rows cannot widen the table.
          '[&_td>span]:max-w-full [&_td_a]:min-w-0',
          '[&_th:first-child]:w-[25%] [&_th:nth-child(2)]:w-[26%] [&_th:nth-child(3)]:w-[17%] [&_th:nth-child(4)]:w-[14%]',
          '[&_td]:bg-canvasBase [&_tr[role=link]:hover_td]:bg-canvasSubtle',
          '[&_td]:border-light [&_td:first-child]:border-l-[0.5px] [&_td:last-child]:border-r-[0.5px] [&_td]:border-b',
          '[&_td:first-child]:border-l-subtle [&_td:last-child]:border-r-subtle',
          '[&_tbody_tr:first-child_td]:border-t-subtle [&_tbody_tr:first-child_td]:border-t-[0.5px]',
          '[&_tbody_tr:first-child_td:first-child]:rounded-tl-md [&_tbody_tr:first-child_td:last-child]:rounded-tr-md',
          // Only close the panel once the last page has loaded.
          !hasNextPage &&
            !isPending &&
            cn(
              '[&_table]:rounded-b-lg [&_table]:pb-0.5',
              '[&_tbody_tr:last-child_td]:border-b-subtle [&_tbody_tr:last-child_td]:border-b-[0.5px]',
              '[&_tbody_tr:last-child_td:first-child]:rounded-bl-md [&_tbody_tr:last-child_td:last-child]:rounded-br-md'
            ),
          '[&_td[colspan]]:pb-12'
        )}
      >
        <Table
          columns={columns}
          data={mergedData || []}
          isLoading={isPending || (isFetching && !isFetchingNextPage)}
          blankState={
            <TableBlankState
              actions={emptyActions}
              title={
                nameSearch
                  ? `No results found for "${nameSearch}"`
                  : archived
                  ? 'No archived functions found'
                  : undefined
              }
            />
          }
          onRowClick={(row) =>
            navigate({
              to: pathCreator.function({
                functionSlug: row.original.slug,
              }) as LinkComponentProps['to'],
            })
          }
          getRowHref={(row) => pathCreator.function({ functionSlug: row.original.slug })}
        />
        <InfiniteScrollTrigger
          onIntersect={fetchNextPage}
          hasMore={hasNextPage ?? false}
          isLoading={isFetching || isFetchingNextPage}
          root={containerRef.current}
        />
        {!hasNextPage && hasFunctionsData && isScrollable && !isFetchingNextPage && !isFetching && (
          <div className="flex flex-col items-center pb-4 pt-8">
            <p className="text-muted text-sm">No additional functions found.</p>
            <Button
              label="Back to top"
              kind="primary"
              appearance="ghost"
              onClick={() => scrollToTop(true)}
            />
          </div>
        )}
        {isFetchingNextPage && (
          <div className="flex flex-col items-center">
            <Button appearance="outlined" label="loading" loading={true} />
          </div>
        )}
      </div>
    </div>
  );
}
