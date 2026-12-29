import { Alert } from '@inngest/components/Alert';
import { Card } from '@inngest/components/Card/Card';

import { PlatformAddonKind, type GetPlatformAddonsQuery } from '@/gql/graphql';

export type PlatformAddon =
  GetPlatformAddonsQuery['account']['platformAddons'][number];

const titles: Record<PlatformAddonKind, string> = {
  [PlatformAddonKind.Concurrency]: 'Concurrency',
  [PlatformAddonKind.Users]: 'Users',
  [PlatformAddonKind.ConnectWorkers]: 'Connect workers',
  [PlatformAddonKind.TraceRetention]: 'Trace retention',
  [PlatformAddonKind.MaxEventSize]: 'Max event size',
};

const units: Partial<Record<PlatformAddonKind, string>> = {
  [PlatformAddonKind.TraceRetention]: 'days',
  [PlatformAddonKind.MaxEventSize]: 'MB',
};

const MB = 1024 * 1024;

function amount(kind: PlatformAddonKind, n: number): string {
  return (
    kind === PlatformAddonKind.MaxEventSize ? Math.round(n / MB) : n
  ).toLocaleString('en-US');
}

function planLine({ kind, included, additional }: PlatformAddon): string {
  if (additional > 0) {
    return `${amount(kind, included)} in plan, ${amount(
      kind,
      additional,
    )} additional`;
  }
  const unit = units[kind];
  return unit
    ? `${amount(kind, included)} ${unit} included`
    : `${amount(kind, included)} in plan`;
}

export function PlatformAddons({
  addons,
}: {
  addons: PlatformAddon[] | 'failed';
}) {
  if (addons === 'failed') {
    return (
      <Card>
        <Card.Content>
          <Alert severity="error" className="text-sm">
            Couldn't load your add-ons. Refresh to try again.
          </Alert>
        </Card.Content>
      </Card>
    );
  }

  return (
    <div className="grid grid-cols-2 gap-4">
      {addons.map((addon) => (
        <Card key={addon.kind}>
          <Card.Content className="p-4">
            <p className="text-muted text-xs font-medium uppercase">
              {titles[addon.kind]}
            </p>
            <p className="text-light text-xs">{planLine(addon)}</p>
            <p className="text-basis flex items-end gap-1 text-2xl">
              {addon.usage !== null
                ? addon.usage
                : amount(addon.kind, addon.limit)}
              <span className="text-muted pb-1 text-xs">
                {addon.usage !== null ? `of ${addon.limit}` : units[addon.kind]}
              </span>
            </p>
          </Card.Content>
        </Card>
      ))}
    </div>
  );
}
