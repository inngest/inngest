import { useCallback, useEffect, useRef } from 'react';
import { createFileRoute, useLocation } from '@tanstack/react-router';
import { EventDetails } from '@inngest/components/Events/EventDetails';
import { useReplayModal } from '@inngest/components/Events/useReplayModal';
import { useSearchParam } from '@inngest/components/hooks/useSearchParams';

import SendEventModal from '@/components/Event/SendEventModal';
import { ExpandedRowActions } from '@/components/Events/ExpandedRowActions';
import { readEventIDSearchParam } from '@/components/Events/resolveEventID';
import {
  useEventDetails,
  useEventPayload,
  useEventRuns,
} from '@/components/Events/useEvents';

export const Route = createFileRoute('/_dashboard/event/')({
  component: EventComponent,
});

export function EventComponent() {
  const [parsedEventID] = useSearchParam('eventID');
  const searchStr = useLocation({ select: (l) => l.searchStr });
  const eventID = readEventIDSearchParam(parsedEventID, searchStr);
  const navigate = Route.useNavigate();
  const { isModalVisible, selectedEvent, openModal, closeModal } =
    useReplayModal();

  const isMountedRef = useRef(true);
  const latestEventIDRef = useRef<string | undefined>(eventID);
  latestEventIDRef.current = eventID;

  useEffect(() => {
    isMountedRef.current = true;
    latestEventIDRef.current = eventID;
    return () => {
      isMountedRef.current = false;
      latestEventIDRef.current = undefined;
    };
  }, [eventID]);

  const handleResolvedEventID = useCallback(
    (internalID: string, requestedEventID: string) => {
      if (
        isMountedRef.current &&
        requestedEventID === latestEventIDRef.current &&
        internalID !== latestEventIDRef.current
      ) {
        void navigate({
          search: (prev) => ({ ...prev, eventID: internalID }),
          replace: true,
        });
      }
    },
    [navigate],
  );

  const getEventDetails = useEventDetails(handleResolvedEventID);
  const getEventPayload = useEventPayload(handleResolvedEventID);
  const getEventRuns = useEventRuns(handleResolvedEventID);

  if (!eventID) {
    throw new Error('missing eventID in search params');
  }

  return (
    <>
      <EventDetails
        eventID={eventID}
        standalone
        getEventDetails={getEventDetails}
        getEventPayload={getEventPayload}
        getEventRuns={getEventRuns}
        expandedRowActions={({ eventName, payload }) => (
          <ExpandedRowActions
            eventName={eventName}
            payload={payload}
            onReplay={openModal}
          />
        )}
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
