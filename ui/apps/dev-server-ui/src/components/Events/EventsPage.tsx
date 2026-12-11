import { useEffect, useState } from 'react';
import { Button } from '@inngest/components/Button';
import { EventsActionMenu } from '@inngest/components/Events/EventsActionMenu';
import { EventsTable } from '@inngest/components/Events/EventsTable';
import { useReplayModal } from '@inngest/components/Events/useReplayModal';
import { Header } from '@inngest/components/Header/Header';
import { useBooleanFlag } from '@inngest/components/SharedContext/useBooleanFlag';
import { RiExternalLinkLine, RiRefreshLine } from '@remixicon/react';

import SendEventButton from '@/components/Event/SendEventButton';
import SendEventModal from '@/components/Event/SendEventModal';
import { EventInfo } from '@/components/Events/EventInfo';
import { ExpandedRowActions } from '@/components/Events/ExpandedRowActions';
import {
  useEventDetails,
  useEventPayload,
  useEventRuns,
  useEvents,
} from '@/components/Events/useEvents';
import { useNavigate } from '@tanstack/react-router';

const pollInterval = 400;

export default function EventsPage({
  eventTypeNames,
  showHeader = true,
}: {
  eventTypeNames?: string[];
  showHeader?: boolean;
}) {
  const { booleanFlag } = useBooleanFlag();
  const { value: pollingDisabled, isReady: pollingFlagReady } = booleanFlag(
    'polling-disabled',
    false,
  );
  // CEL event search is only wired up against the DuckDB/ClickHouse-backed
  // events query, which only serves events w/ --duckdb-reads or
  // --clickhouse-reads (dual-write alone still reads SQLite/Postgres, which
  // rejects a CEL query outright), so only enable the search button then.
  const { value: duckdbReadsEnabled } = booleanFlag('duckdb-reads', false);
  const { value: clickhouseReadsEnabled } = booleanFlag(
    'clickhouse-reads',
    false,
  );
  const analyticsReadsEnabled = duckdbReadsEnabled || clickhouseReadsEnabled;
  const navigate = useNavigate();
  const [autoRefresh, setAutoRefresh] = useState(true);
  const { isModalVisible, selectedEvent, openModal, closeModal } =
    useReplayModal();

  useEffect(() => {
    if (pollingFlagReady && pollingDisabled) {
      setAutoRefresh(false);
    }
  }, [pollingDisabled, pollingFlagReady]);

  const getEvents = useEvents();
  const getEventDetails = useEventDetails();
  const getEventPayload = useEventPayload();
  const getEventRuns = useEventRuns();

  return (
    <>
      {showHeader && (
        <Header
          breadcrumb={[{ text: 'Events' }]}
          infoIcon={<EventInfo />}
          action={
            <div className="flex items-center gap-1.5">
              <SendEventButton
                label="Send event"
                data={JSON.stringify({
                  name: '',
                  data: {},
                  user: {},
                })}
              />
              <EventsActionMenu
                setAutoRefresh={() => setAutoRefresh((v) => !v)}
                autoRefresh={autoRefresh}
                intervalSeconds={pollInterval / 1000}
              />
            </div>
          }
        />
      )}
      <EventsTable
        getEvents={getEvents}
        getEventDetails={getEventDetails}
        getEventPayload={getEventPayload}
        getEventRuns={getEventRuns}
        eventNames={eventTypeNames}
        singleEventTypePage={false}
        features={{
          history: Number.MAX_SAFE_INTEGER,
        }}
        pollInterval={pollInterval}
        autoRefresh={autoRefresh}
        celSearchEnabled={analyticsReadsEnabled}
        emptyActions={
          <>
            <Button
              appearance="outlined"
              label="Refresh"
              onClick={() => navigate({ to: '/events' })}
              icon={<RiRefreshLine />}
              iconSide="left"
            />
            <Button
              label="Go to docs"
              href="https://www.inngest.com/docs/events"
              target="_blank"
              icon={<RiExternalLinkLine />}
              iconSide="left"
            />
          </>
        }
        expandedRowActions={({ eventName, payload }) => {
          return (
            <ExpandedRowActions
              eventName={eventName}
              payload={payload}
              onReplay={() => {
                if (!eventName || !payload) {
                  return;
                }
                openModal(eventName, payload);
              }}
            />
          );
        }}
      />
      {selectedEvent && (
        <SendEventModal
          isOpen={isModalVisible}
          onClose={closeModal}
          data={selectedEvent.data}
        />
      )}
    </>
  );
}
