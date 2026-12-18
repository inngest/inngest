import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Skeleton } from '@inngest/components/Skeleton/Skeleton';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu';
import { useNavigate } from '@tanstack/react-router';
import { gql, type TypedDocumentNode } from 'urql';
import {
  RiArrowLeftRightLine,
  RiBillLine,
  RiBookReadLine,
  RiEqualizerLine,
  RiGroupLine,
  RiKey2Line,
  RiPlugLine,
} from '@remixicon/react';

import { displayPlanName } from '@/components/Billing/Plans/utils';
import { sanitizeRedirectUrl } from '@/lib/deepLinkUtils';
import type { FileRouteTypes } from '@/routeTree.gen';
import type { ProfileDisplayType } from '@/queries/server/profile';
import { useCanQuery } from '@/queries/usePermissions';
import { useSkippableGraphQLQuery } from '@/utils/useGraphQLQuery';
import { pathCreator } from '@/utils/urls';
import useOnboardingStep from '../Onboarding/useOnboardingStep';
import OrgAvatar from './OrgAvatar';

type Props = React.PropsWithChildren<{
  profile: ProfileDisplayType;
  showOnboardingWidget: () => void;
  organizationRedirectUrl?: string;
}>;

const iconClassName = 'text-muted h-4 w-4';

type OrgMenuPlanQuery = {
  account: {
    // Null on accounts without a resolved plan; the header then shows nothing.
    plan: { name: string } | null;
  };
};

// Only `plan.name` is selected, not the whole plan: the wider GetCurrentPlan
// document also pulls entitlements, which reads the usage table.
const OrgMenuPlanDocument: TypedDocumentNode<
  OrgMenuPlanQuery,
  Record<string, never>
> = gql`
  query OrgMenuPlan {
    account {
      plan {
        name
      }
    }
  }
`;

export const OrgMenu = ({
  children,
  profile,
  showOnboardingWidget,
  organizationRedirectUrl,
}: Props) => {
  const navigate = useNavigate();
  const redirectUrl = sanitizeRedirectUrl(organizationRedirectUrl);
  const { nextStep, lastCompletedStep } = useOnboardingStep();
  const orgName = profile.orgName ?? '';

  // The top bar renders on every page, so hold the plan query until the menu is
  // actually opened.
  const [open, setOpen] = useState(false);
  const canReadPlan = useCanQuery('billing:read:get');
  const { data, isLoading } = useSkippableGraphQLQuery({
    query: OrgMenuPlanDocument,
    variables: {},
    skip: !open || !canReadPlan,
  });
  const rawPlanName = data?.account.plan?.name;
  const planName = rawPlanName && displayPlanName(rawPlanName);

  const onboardingTo = pathCreator.onboardingSteps({
    step: nextStep ? nextStep.name : lastCompletedStep?.name,
    ref: 'app-org-menu-onboarding',
  });

  return (
    <DropdownMenu open={open} onOpenChange={setOpen}>
      <DropdownMenuTrigger className="text-basis hover:bg-canvasMuted flex h-8 cursor-pointer items-center gap-2 rounded px-2 text-sm leading-none ring-0">
        {children}
      </DropdownMenuTrigger>

      <DropdownMenuContent className="w-[212px]">
        <DropdownMenuLabel className="flex items-center gap-2.5 p-2">
          <OrgAvatar profile={profile} size="lg" />
          <div className="flex min-w-0 flex-col gap-0.5">
            <span
              className="text-basis truncate text-sm font-medium"
              title={orgName}
            >
              {orgName}
            </span>
            {isLoading ? (
              <Skeleton className="h-3 w-16" />
            ) : (
              planName && (
                <span className="text-muted truncate text-xs" title={planName}>
                  {planName}
                </span>
              )
            )}
          </div>
        </DropdownMenuLabel>

        {/* Marketplace accounts are redirected off the plans tab, so the
            button would be a dead end for them. */}
        {!profile.isMarketplace && (
          <div className="px-1.5 pb-1">
            {/* Rendered through DropdownMenuItem so it joins Radix's
                roving-focus group - a bare button is skipped by arrow keys.
                Radix's Slot appends the item's classes after the child's, and
                Button merges them last, so p-0 and text-basis are needed here
                to stop the menu-row padding and muted text from overriding the
                button's own. */}
            <DropdownMenuItem
              asChild
              className="p-0"
              onSelect={() =>
                navigate({
                  to: '/billing/plans' as FileRouteTypes['to'],
                  search: { ref: 'app-org-menu-upgrade' },
                })
              }
            >
              <Button
                raw
                kind="secondary"
                appearance="outlined"
                label="Upgrade"
                className="w-full"
              />
            </DropdownMenuItem>
          </div>
        )}

        <DropdownMenuItem
          onSelect={() =>
            navigate({ to: '/settings/organization' as FileRouteTypes['to'] })
          }
        >
          <RiEqualizerLine className={iconClassName} />
          Settings
        </DropdownMenuItem>

        <DropdownMenuItem
          onSelect={() =>
            navigate({
              to: '/settings/organization/organization-members' as FileRouteTypes['to'],
            })
          }
        >
          <RiGroupLine className={iconClassName} />
          Members
        </DropdownMenuItem>

        <DropdownMenuItem
          onSelect={() => navigate({ to: pathCreator.billing() })}
        >
          <RiBillLine className={iconClassName} />
          Billing
        </DropdownMenuItem>

        <DropdownMenuItem
          onSelect={() =>
            navigate({ to: '/settings/integrations' as FileRouteTypes['to'] })
          }
        >
          <RiPlugLine className={iconClassName} />
          Integrations
        </DropdownMenuItem>

        <DropdownMenuItem
          onSelect={() =>
            navigate({ to: '/settings/api-keys' as FileRouteTypes['to'] })
          }
        >
          <RiKey2Line className={iconClassName} />
          API keys
        </DropdownMenuItem>

        <DropdownMenuItem
          onSelect={() => {
            showOnboardingWidget();
            navigate({ to: onboardingTo });
          }}
        >
          <RiBookReadLine className={iconClassName} />
          Onboarding guide
        </DropdownMenuItem>

        <DropdownMenuSeparator />

        <DropdownMenuItem
          onSelect={() =>
            navigate({
              to: '/organization-list' as FileRouteTypes['to'],
              ...(redirectUrl && { search: { redirect_url: redirectUrl } }),
            })
          }
        >
          <RiArrowLeftRightLine className={iconClassName} />
          Switch organisations
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
