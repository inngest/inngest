import { useCanSendEvent } from '@/queries/usePermissions';
import { useState, lazy, Suspense } from 'react';
import { PermissionButton } from '@inngest/components/Button/PermissionButton';
import { OptionalTooltip } from '@inngest/components/Tooltip/OptionalTooltip';

import { useEnvironment } from '@/components/Environments/environment-context';

const SendEventModal = lazy(() =>
  import('./SendEventModal').then((m) => ({ default: m.SendEventModal })),
);

type SendEventButtonProps = {
  eventName?: string;
};

export default function SendEventButton({ eventName }: SendEventButtonProps) {
  const { isArchived } = useEnvironment();

  const [isModalVisible, setIsModalVisible] = useState(false);

  const canSend = useCanSendEvent();

  return (
    <>
      <OptionalTooltip
        tooltip={
          canSend && isArchived && 'Cannot send events. Environment is archived'
        }
      >
        <PermissionButton
          allowed={canSend}
          disabled={isArchived}
          onClick={() => setIsModalVisible(true)}
          kind="primary"
          label="Send event"
        />
      </OptionalTooltip>

      {canSend && isModalVisible && (
        <Suspense fallback={null}>
          <SendEventModal
            isOpen={isModalVisible}
            eventName={eventName}
            onClose={() => setIsModalVisible(false)}
          />
        </Suspense>
      )}
    </>
  );
}
