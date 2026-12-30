import type { PermissionGroup, PermissionLevel } from './PermissionPicker';
import { requestedPermissionLevels } from './permissionSelection';

// What "Approve access" on the Inngest Compute card grants.
// - 'compute': only what `inngest deploy` needs, which is what the card says.
// - 'requested': every permission the CLI asked for, including ones the card
//   does not show, so later CLI commands work without logging in again.
export const COMPUTE_CARD_GRANTS: 'compute' | 'requested' = 'requested';

// `inngest deploy` creates builds and deploys and reads their status
const computeLevels: Record<string, PermissionLevel> = { images: 'write' };

// computeCardLevels returns the permission levels the card approves, or null
// when this user cannot grant what a deploy needs, so the page shows the full
// form instead.
export function computeCardLevels(
  groups: PermissionGroup[],
  requestedScopes: string[],
): Record<string, PermissionLevel> | null {
  const images = groups.find((group) => group.resource === 'images');
  if (!images || images.write.length === 0) return null;
  return COMPUTE_CARD_GRANTS === 'requested'
    ? requestedPermissionLevels({ groups, scopes: requestedScopes })
    : computeLevels;
}

export function ComputeAccessCard({
  approved,
  includeRequestedPermissions = false,
}: {
  approved?: boolean;
  includeRequestedPermissions?: boolean;
}) {
  return (
    <div className="flex flex-col gap-1 p-4">
      <h3 className="text-base">Inngest Compute</h3>
      <p className="text-subtle text-sm">
        {approved
          ? 'The CLI can manage builds and deployments on Inngest Compute.'
          : includeRequestedPermissions
          ? 'The CLI can manage builds and deployments, along with other resources such as runs and events. Customize permissions to review or change what the CLI can access.'
          : 'Allow the CLI to manage builds and deployments on Inngest Compute.'}
      </p>
    </div>
  );
}

export function AccessDetails({
  account,
  environment,
  expires,
}: {
  account: string;
  environment: string;
  expires: string;
}) {
  return (
    <dl className="bg-canvasBase border-subtle rounded-md border text-sm">
      {Object.entries({
        Account: account,
        Environment: environment,
        'Access expires': 'In ' + expires,
      }).map(([label, value]) => (
        <div
          key={label}
          className="border-light flex justify-between gap-3 border-t px-4 py-3 first:border-t-0"
        >
          <dt className="text-subtle">{label}</dt>
          <dd>{value}</dd>
        </div>
      ))}
    </dl>
  );
}
