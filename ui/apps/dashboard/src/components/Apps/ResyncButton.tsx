import { usePermissions } from '@/queries/usePermissions';
import { useState } from 'react';
import { PermissionButton } from '@inngest/components/Button/PermissionButton';
import { methodTypes } from '@inngest/components/types/app';
import { RiRefreshLine } from '@remixicon/react';

import ResyncModal from './ResyncModal';

type Props = {
  appExternalID: string;
  disabled?: boolean;
  latestSyncUrl: string;
  platform: string | null;
  appMethod: string;
};

export function ResyncButton({
  appExternalID,
  disabled = false,
  latestSyncUrl,
  platform,
  appMethod,
}: Props) {
  const [isModalVisible, setIsModalVisible] = useState(false);

  const can = usePermissions();
  const canSync = can('apps:write:sync');

  return (
    <>
      <PermissionButton
        allowed={canSync}
        onClick={() => setIsModalVisible(true)}
        disabled={disabled}
        appearance={appMethod === methodTypes.Connect ? 'outlined' : 'solid'}
        kind="primary"
        label={appMethod === methodTypes.Connect ? 'Migrate' : 'Resync'}
        icon={<RiRefreshLine />}
        iconSide="left"
      />

      <ResyncModal
        appExternalID={appExternalID}
        appMethod={appMethod}
        isOpen={canSync && isModalVisible}
        onClose={() => setIsModalVisible(false)}
        url={latestSyncUrl}
        platform={platform}
      />
    </>
  );
}
