import { PermissionButton } from '@inngest/components/Button/PermissionButton';
import { usePermissions } from '@/queries/usePermissions';
import { useNavigate } from '@tanstack/react-router';
import { Button } from '@inngest/components/Button';
import { SplitButton } from '@inngest/components/Button/SplitButton';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu/DropdownMenu';
import { RiArrowDownSLine } from '@remixicon/react';

import type { Environment } from '@/utils/environments';
import { pathCreator } from '@/utils/urls';

type BranchEnvironmentActionsProps = {
  branchParent: Environment;
};

export function BranchEnvironmentActions({
  branchParent,
}: BranchEnvironmentActionsProps) {
  const navigate = useNavigate();
  const can = usePermissions();

  return (
    <SplitButton
      left={
        <PermissionButton
          allowed={can('apps:write:sync')}
          appearance="solid"
          className="rounded-r-none border-r-0 text-sm"
          kind="primary"
          label="Sync new app"
          to={pathCreator.apps({ envSlug: branchParent.slug })}
          size="medium"
        />
      }
      right={
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button
              appearance="solid"
              className="ml-[1px] rounded-l-none"
              kind="primary"
              size="medium"
              icon={<RiArrowDownSLine />}
            />
          </DropdownMenuTrigger>
          <DropdownMenuContent>
            <DropdownMenuItem
              onSelect={() =>
                navigate({
                  to: pathCreator.keys({ envSlug: branchParent.slug }),
                })
              }
            >
              Manage event keys
            </DropdownMenuItem>
            <DropdownMenuItem
              onSelect={() =>
                navigate({
                  to: pathCreator.signingKeys({ envSlug: branchParent.slug }),
                })
              }
            >
              Manage signing key
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      }
    />
  );
}
