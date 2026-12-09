import { usePermissions } from '@/queries/usePermissions';
import { menuDangerItemClassName } from '@inngest/components/DropdownMenu/menuStyles';
import { Button } from '@inngest/components/Button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu/DropdownMenu';
import { OptionalTooltip } from '@inngest/components/Tooltip/OptionalTooltip';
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
  const invoke = can('functions:write:invoke');
  const pause = can(
    paused ? 'functions:write:resume' : 'functions:write:pause',
  );
  const replay = can('runs:write:replay');
  const cancel = can('runs:write:bulk_cancel');
  if (!invoke && !pause && !replay && !cancel) return null;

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
        <OptionalTooltip
          tooltip={
            (archived || paused) &&
            `Invoke not available, function is ${
              archived ? 'archived' : 'paused'
            }.`
          }
        >
          <DropdownMenuItem
            onSelect={showInvoke}
            disabled={!invoke || archived || paused}
          >
            <RiFlashlightFill className="h-4 w-4" />
            Invoke
          </DropdownMenuItem>
        </OptionalTooltip>
        <OptionalTooltip
          tooltip={archived && 'Pause not available, function is archived.'}
        >
          <DropdownMenuItem onSelect={showPause} disabled={!pause || archived}>
            {paused ? (
              <RiPlayCircleLine className="h-4 w-4" />
            ) : (
              <RiPauseCircleLine className="h-4 w-4" />
            )}
            {paused ? 'Resume' : 'Pause'}
          </DropdownMenuItem>
        </OptionalTooltip>
        <OptionalTooltip
          tooltip={
            (archived || paused) &&
            `Replay not available, function is ${
              archived ? 'archived' : 'paused'
            }.`
          }
        >
          <DropdownMenuItem
            onSelect={showReplay}
            disabled={!replay || archived || paused}
          >
            <IconReplay className="h-4 w-4" />
            Replay
          </DropdownMenuItem>
        </OptionalTooltip>
        <DropdownMenuItem
          onSelect={showCancel}
          disabled={!cancel}
          className={menuDangerItemClassName}
        >
          <RiCloseCircleLine className="h-4 w-4" />
          Bulk Cancel
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
