import { usePermissions } from '@/queries/usePermissions';
import { menuDangerItemClassName } from '@inngest/components/DropdownMenu/menuStyles';
import { Button } from '@inngest/components/Button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu/DropdownMenu';
import { PermissionMenuItem } from '@/components/PermissionMenuItem';
import { IconReplay } from '@inngest/components/icons/Replay';
import {
  RiArrowDownSLine,
  RiCloseCircleLine,
  RiFlashlightFill,
  RiPauseCircleLine,
  RiPlayCircleLine,
} from '@remixicon/react';

export type FunctionActions = {
  showCancel: () => void;
  showInvoke: () => void;
  showPause: () => void;
  showReplay: () => void;
  archived?: boolean;
  paused?: boolean;
};

export const ActionsMenu = ({
  showCancel,
  showInvoke,
  showPause,
  showReplay,
  archived,
  paused,
}: FunctionActions) => {
  const can = usePermissions();
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          kind="primary"
          appearance="solid"
          size="medium"
          icon={
            <RiArrowDownSLine className="transform-90 transition-transform duration-500 group-data-[state=open]:-rotate-180" />
          }
          iconSide="right"
          label="All actions"
          className="group text-sm"
        />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <PermissionMenuItem
          tooltip={
            (archived || paused) &&
            `Invoke not available, function is ${
              archived ? 'archived' : 'paused'
            }.`
          }
          allowed={can('functions:write:invoke')}
          onSelect={showInvoke}
          disabled={archived || paused}
        >
          <RiFlashlightFill className="h-4 w-4" />
          Invoke
        </PermissionMenuItem>
        <PermissionMenuItem
          tooltip={archived && 'Pause not available, function is archived.'}
          allowed={can(
            paused ? 'functions:write:resume' : 'functions:write:pause',
          )}
          onSelect={showPause}
          disabled={archived}
        >
          {paused ? (
            <RiPlayCircleLine className="h-4 w-4" />
          ) : (
            <RiPauseCircleLine className="h-4 w-4" />
          )}
          {paused ? 'Resume' : 'Pause'}
        </PermissionMenuItem>
        <PermissionMenuItem
          tooltip={
            (archived || paused) &&
            `Replay not available, function is ${
              archived ? 'archived' : 'paused'
            }.`
          }
          allowed={can('runs:write:replay')}
          onSelect={showReplay}
          disabled={archived || paused}
        >
          <IconReplay className="h-4 w-4" />
          Replay
        </PermissionMenuItem>
        <PermissionMenuItem
          allowed={can('runs:write:bulk_cancel')}
          onSelect={showCancel}
          className={menuDangerItemClassName}
        >
          <RiCloseCircleLine className="h-4 w-4" />
          Bulk Cancel
        </PermissionMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
