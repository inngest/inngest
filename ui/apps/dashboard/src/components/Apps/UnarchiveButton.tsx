import { usePermissions } from '@/queries/usePermissions';
import { PermissionButton } from '@inngest/components/Button/PermissionButton';

type Props = {
  showArchive: () => void;
};

export function UnarchiveButton({ showArchive }: Props) {
  const can = usePermissions();
  return (
    <PermissionButton
      allowed={can('apps:write:archive')}
      onClick={showArchive}
      kind="danger"
      label="Unarchive app"
    />
  );
}
