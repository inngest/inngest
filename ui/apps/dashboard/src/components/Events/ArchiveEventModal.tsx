import { useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { AlertModal } from '@inngest/components/Modal/AlertModal';
import { useMutation } from 'urql';

import { useEnvironment } from '@/components/Environments/environment-context';
import { graphql } from '@/gql';
import { pathCreator } from '@/utils/urls';
import { useNavigate } from '@tanstack/react-router';

const ArchiveEvent = graphql(`
  mutation ArchiveEvent($environmentId: ID!, $name: String!) {
    archiveEvent(workspaceID: $environmentId, name: $name) {
      name
    }
  }
`);

type ArchiveEventModalProps = {
  eventName: string;
  isOpen: boolean;
  onClose: () => void;
};

export default function ArchiveEventModal({
  eventName,
  isOpen,
  onClose,
}: ArchiveEventModalProps) {
  const environment = useEnvironment();
  const [error, setError] = useState<string>();
  const [{ fetching }, archiveEvent] = useMutation(ArchiveEvent);
  const navigate = useNavigate();

  const handleSubmit = async () => {
    try {
      const result = await archiveEvent({
        name: eventName,
        environmentId: environment.id,
      });
      if (result.error) throw result.error;
      navigate({ to: pathCreator.eventTypes({ envSlug: environment.slug }) });
    } catch (error) {
      setError('Failed to archive event, please try again later.');
      console.error('error archiving event', eventName, error);
    }
  };

  return (
    <AlertModal
      className="w-1/3"
      isLoading={fetching}
      isOpen={isOpen}
      onClose={onClose}
      onSubmit={handleSubmit}
      title="Archive Event Type"
    >
      <p className="px-6 pt-4">
        Archive this event type? It will be hidden from the Active events list.
        Sending another event with this name will unarchive it.
      </p>

      {error && (
        <Alert className="mt-6" severity="error">
          {error}
        </Alert>
      )}
    </AlertModal>
  );
}
