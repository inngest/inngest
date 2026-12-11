import { usePermissions } from '@/queries/usePermissions';
import { menuDangerItemClassName } from '@inngest/components/DropdownMenu/menuStyles';
import { Button } from '@inngest/components/Button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu/DropdownMenu';
import { OptionalTooltip } from '@inngest/components/Tooltip/OptionalTooltip';
import {
  RiArchive2Line,
  RiFirstAidKitLine,
  RiMore2Line,
  RiRefreshLine,
} from '@remixicon/react';

export type AppActions = {
  isArchived: boolean;
  showUnarchive?: boolean;
  showArchive: () => void;
  showValidate: () => void;
  showResync?: () => void;
  disableArchive?: boolean;
  disableValidate?: boolean;
  disableResync?: boolean;
};

export const ActionsMenu = ({
  showUnarchive = true,
  isArchived,
  showArchive,
  showValidate,
  showResync,
  disableArchive = false,
  disableValidate = false,
  disableResync = false,
}: AppActions) => {
  const can = usePermissions();
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          kind="primary"
          appearance="outlined"
          size="medium"
          icon={<RiMore2Line />}
          raw
        />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        {can('apps:write:sync') && !disableResync && (
          <DropdownMenuItem disabled={disableResync} onSelect={showResync}>
            <RiRefreshLine className="h-4 w-4" />
            Resync app
          </DropdownMenuItem>
        )}
        <OptionalTooltip
          tooltip={
            disableValidate ? 'App health check not available.' : undefined
          }
        >
          <DropdownMenuItem
            disabled={disableValidate || !can('apps:read:check')}
            onSelect={showValidate}
          >
            <RiFirstAidKitLine className="h-4 w-4" />
            Check app health
          </DropdownMenuItem>
        </OptionalTooltip>
        {can('apps:write:archive') && (!isArchived || showUnarchive) && (
          <>
            <DropdownMenuSeparator />
            <OptionalTooltip
              tooltip={
                disableArchive
                  ? 'Parent app is archived. Archive action not available.'
                  : undefined
              }
            >
              <DropdownMenuItem
                disabled={disableArchive}
                onSelect={showArchive}
                className={menuDangerItemClassName}
              >
                <RiArchive2Line className="h-4 w-4" />
                {isArchived ? 'Unarchive app' : 'Archive app'}
              </DropdownMenuItem>
            </OptionalTooltip>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
