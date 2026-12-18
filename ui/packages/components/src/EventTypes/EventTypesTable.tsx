import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Button } from '@inngest/components/Button';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import TableBlankState from '@inngest/components/EventTypes/TableBlankState';
import { Search } from '@inngest/components/Forms/Search';
import { InfiniteScrollTrigger } from '@inngest/components/InfiniteScrollTrigger/InfiniteScrollTrigger';
import { Table } from '@inngest/components/Table';
import useDebounce from '@inngest/components/hooks/useDebounce';
import {
  EventTypesOrderByDirection,
  EventTypesOrderByField,
  type EventType,
  type EventTypesOrderBy,
  type PageInfo,
} from '@inngest/components/types/eventType';
import { useInfiniteQuery } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { type Row, type SortingState } from '@tanstack/react-table';

import { useSearchParam } from '../hooks/useSearchParams';
import EventTypesStatusFilter from './EventTypesStatusFilter';
import { useColumns } from './columns';

export function EventTypesTable({
  includeFunctions = true,
  getEventTypes,
  getEventTypeVolume,
  pathCreator,
  emptyActions,
  eventTypeActions,
}: {
  includeFunctions?: boolean;
  emptyActions: React.ReactNode;
  eventTypeActions: (props: Row<EventType>) => React.ReactElement;
  pathCreator: {
    function: (params: { functionSlug: string }) => string;
    eventType: (params: { eventName: string }) => string;
  };
  getEventTypes: ({
    cursor,
    archived,
  }: {
    cursor: string | null;
    nameSearch: string | null;
    archived: boolean;
    orderBy: EventTypesOrderBy[];
  }) => Promise<{ events: Omit<EventType, 'volume'>[]; pageInfo: PageInfo }>;
  getEventTypeVolume: ({
    eventName,
  }: {
    eventName: string;
  }) => Promise<Pick<EventType, 'volume' | 'name'>>;
}) {
  const navigate = useNavigate();
  const columns = useColumns({ pathCreator, eventTypeActions, getEventTypeVolume }).filter(
    (column) => includeFunctions || column.id !== 'functions'
  );
  const [sorting] = useState<SortingState>([
    {
      id: 'name',
      desc: true,
    },
  ]);

  const [filteredStatus, setFilteredStatus, removeFilteredStatus] = useSearchParam('archived');
  const archived = filteredStatus === 'true';
  const [isScrollable, setIsScrollable] = useState(false);
  const [nameSearch = null, setNameSearch, removeNameSearch] = useSearchParam('nameSearch');
  const [searchInput, setSearchInput] = useState<string>(nameSearch || '');
  const [orderBy, setOrderBy] = useState<EventTypesOrderBy[]>([
    {
      field: EventTypesOrderByField.Name,
      direction: EventTypesOrderByDirection.Asc,
    },
  ]);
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

  const {
    isPending, // first load, no data
    error,
    fetchNextPage,
    hasNextPage,
    data: eventTypesData,
    isFetching,
    refetch,
    isFetchingNextPage,
  } = useInfiniteQuery({
    queryKey: ['event-types', { orderBy, archived, nameSearch, includeFunctions }],
    queryFn: ({ pageParam }: { pageParam: string | null }) =>
      getEventTypes({ orderBy, cursor: pageParam, archived, nameSearch }),
    refetchOnWindowFocus: false,
    getNextPageParam: (lastPage) => {
      if (!lastPage || !lastPage.pageInfo.hasNextPage) {
        return undefined;
      }
      return lastPage.pageInfo.endCursor;
    },
    initialPageParam: null,
  });

  const mergedData = useMemo(() => {
    return (
      eventTypesData?.pages.flatMap((page) =>
        page.events.map((e) => ({
          ...e,
          volume: undefined,
        }))
      ) ?? []
    );
  }, [eventTypesData]);

  const hasEventTypesData = mergedData && mergedData.length > 0;

  useEffect(() => {
    const el = containerRef.current;
    if (el) {
      setIsScrollable(el.scrollHeight > el.clientHeight);
    }
  }, [mergedData]);

  useEffect(() => {
    const sortEntry = sorting[0];
    if (!sortEntry) return;

    const sortColumn = sortEntry.id;
    if (sortColumn) {
      const orderBy: EventTypesOrderBy[] = [
        {
          field: EventTypesOrderByField.Name,
          direction: sortEntry.desc
            ? EventTypesOrderByDirection.Desc
            : EventTypesOrderByDirection.Asc,
        },
      ];
      setOrderBy(orderBy);
    }
  }, [sorting, setOrderBy]);

  if (error) {
    return <ErrorCard error={error} reset={() => refetch()} />;
  }

  return (
    <div className="bg-canvasBase text-basis no-scrollbar flex flex-1 flex-col overflow-hidden focus-visible:outline-none">
      <div className="bg-canvasBase sticky top-0 z-10 mx-3 flex h-11 items-center gap-1.5">
        <Search
          name="search"
          placeholder="Search by event name"
          value={searchInput}
          className="w-[182px]"
          onUpdate={(value) => {
            setSearchInput(value);
            debouncedSearch();
          }}
        />
        <EventTypesStatusFilter archived={archived} onStatusChange={onStatusFilterChange} />
      </div>
      <div className="flex-1 overflow-y-auto" ref={containerRef}>
        <Table
          columns={columns}
          data={mergedData || []}
          isLoading={isPending || (isFetching && !isFetchingNextPage)}
          // TODO: Re-enable this when API supports sorting by event name
          // sorting={sorting}
          // setSorting={setSorting}
          blankState={
            <TableBlankState
              actions={emptyActions}
              title={
                nameSearch
                  ? `No results found for "${nameSearch}"`
                  : archived
                  ? 'No archived events found'
                  : undefined
              }
            />
          }
          onRowClick={(row) =>
            navigate({ to: pathCreator.eventType({ eventName: row.original.name }) })
          }
          getRowHref={(row) => pathCreator.eventType({ eventName: row.original.name })}
        />
        <InfiniteScrollTrigger
          onIntersect={fetchNextPage}
          hasMore={hasNextPage ?? false}
          isLoading={isFetching || isFetchingNextPage}
          root={containerRef.current}
        />
        {!hasNextPage &&
          hasEventTypesData &&
          isScrollable &&
          !isFetchingNextPage &&
          !isFetching && (
            <div className="flex flex-col items-center pb-4 pt-8">
              <p className="text-muted text-sm">No additional event types found.</p>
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
