import { useCanSendEvent, usePermissions } from '@/queries/usePermissions';
import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu/DropdownMenu';
import { PermissionMenuItem } from '@/components/PermissionMenuItem';
import { type EventType } from '@inngest/components/types/eventType';
import { RiArchive2Line, RiMoreFill, RiPlayLine } from '@remixicon/react';
import { type Row } from '@tanstack/react-table';

import { useEnvironment } from '@/components/Environments/environment-context';
import ArchiveEventModal from '../Events/ArchiveEventModal';
import { SendEventModal } from '../Events/SendEventModal';

export const ActionsMenu = (row: Row<EventType>) => {
  const can = usePermissions();
  const canSend = useCanSendEvent();
  const { isArchived } = useEnvironment();

  const [isSendEventModalVisible, setIsSendEventModalVisible] = useState(false);
  const [isArchiveEventModalVisible, setIsArchiveEventModalVisible] =
    useState(false);
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            kind="secondary"
            appearance="outlined"
            size="small"
            icon={<RiMoreFill />}
          />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          <PermissionMenuItem
            tooltip={
              isArchived && 'Cannot send events. Environment is archived.'
            }
            onClick={(e) => {
              e.stopPropagation();
            }}
            onSelect={() => setIsSendEventModalVisible(true)}
            disabled={isArchived}
            allowed={canSend}
          >
            <RiPlayLine className="h-4 w-4" />
            Send test event
          </PermissionMenuItem>
          <PermissionMenuItem
            tooltip={row.original.archived && 'Send event to unarchive it.'}
            onClick={(e) => {
              e.stopPropagation();
            }}
            onSelect={() => setIsArchiveEventModalVisible(true)}
            disabled={row.original.archived}
            allowed={can('events:write:archive')}
            className="text-error"
          >
            <RiArchive2Line className="h-4 w-4" />
            {row.original.archived ? 'Unarchive event' : 'Archive event'}
          </PermissionMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>

      <SendEventModal
        isOpen={isSendEventModalVisible}
        eventName={row.original.name}
        onClose={() => setIsSendEventModalVisible(false)}
      />
      <ArchiveEventModal
        isOpen={isArchiveEventModalVisible}
        eventName={row.original.name}
        onClose={() => setIsArchiveEventModalVisible(false)}
      />
    </>
  );
};
