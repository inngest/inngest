import { usePermissions } from '@/queries/usePermissions';
import { menuDangerItemClassName } from '@inngest/components/DropdownMenu/menuStyles';
import { Button } from '@inngest/components/Button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu/DropdownMenu';
import { PermissionMenuItem } from '@/components/PermissionMenuItem';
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
        {!disableResync && (
          <PermissionMenuItem
            allowed={can('apps:write:sync')}
            onSelect={showResync}
          >
            <RiRefreshLine className="h-4 w-4" />
            Resync app
          </PermissionMenuItem>
        )}
        <PermissionMenuItem
          tooltip={
            disableValidate ? 'App health check not available.' : undefined
          }
          allowed={can('apps:read:check')}
          disabled={disableValidate}
          onSelect={showValidate}
        >
          <RiFirstAidKitLine className="h-4 w-4" />
          Check app health
        </PermissionMenuItem>
        {(!isArchived || showUnarchive) && (
          <>
            <DropdownMenuSeparator />
            <PermissionMenuItem
              tooltip={
                disableArchive
                  ? 'Parent app is archived. Archive action not available.'
                  : undefined
              }
              allowed={can('apps:write:archive')}
              disabled={disableArchive}
              onSelect={showArchive}
              className={menuDangerItemClassName}
            >
              <RiArchive2Line className="h-4 w-4" />
              {isArchived ? 'Unarchive app' : 'Archive app'}
            </PermissionMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
