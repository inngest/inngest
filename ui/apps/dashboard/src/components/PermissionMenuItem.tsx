import type { ComponentProps, ReactNode } from 'react';
import { permissionDeniedMessage } from '@inngest/components/Button/PermissionButton';
import { DropdownMenuItem } from '@inngest/components/DropdownMenu/DropdownMenu';
import { OptionalTooltip } from '@inngest/components/Tooltip/OptionalTooltip';

type Props = ComponentProps<typeof DropdownMenuItem> & {
  allowed: boolean;
  tooltip?: ReactNode;
};

export function PermissionMenuItem({
  allowed,
  tooltip,
  disabled,
  ...props
}: Props) {
  return (
    <OptionalTooltip tooltip={allowed ? tooltip : permissionDeniedMessage}>
      <DropdownMenuItem {...props} disabled={!allowed || disabled} />
    </OptionalTooltip>
  );
}
