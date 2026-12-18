import { useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { Card } from '@inngest/components/Card/Card';
import CounterInput from '@inngest/components/Forms/CounterInput';
import { AlertModal } from '@inngest/components/Modal/AlertModal';
import { useRouter } from '@tanstack/react-router';
import { toast } from 'sonner';
import { useMutation } from 'urql';

import { graphql } from '@/gql';
import { PlatformAddonKind, type GetPlatformAddonsQuery } from '@/gql/graphql';
import { formatCents } from './CurrentBill';

const ChangePlatformAddonDocument = graphql(`
  mutation ChangePlatformAddon($input: ChangePlatformAddonInput!) {
    changePlatformAddon(input: $input) {
      kind
    }
  }
`);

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
  planName,
  canManageBilling,
}: {
  addons: PlatformAddon[] | 'failed';
  planName: string;
  canManageBilling: boolean;
}) {
  const [changing, setChanging] = useState<PlatformAddon | null>(null);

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
            <div className="flex justify-between text-xs">
              <p className="text-light">{planLine(addon)}</p>
              {addon.purchase && (
                <button
                  type="button"
                  className="text-link disabled:opacity-50"
                  disabled={!canManageBilling}
                  onClick={() => setChanging(addon)}
                >
                  Change
                </button>
              )}
            </div>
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
      {changing?.purchase && (
        <ChangeAddonModal
          addon={changing}
          purchase={changing.purchase}
          planName={planName}
          onClose={() => setChanging(null)}
        />
      )}
    </div>
  );
}

function ChangeAddonModal({
  addon,
  purchase,
  planName,
  onClose,
}: {
  addon: PlatformAddon;
  purchase: NonNullable<PlatformAddon['purchase']>;
  planName: string;
  onClose: () => void;
}) {
  const router = useRouter();
  const [{ fetching }, changePlatformAddon] = useMutation(
    ChangePlatformAddonDocument,
  );
  const [value, setValue] = useState(
    addon.included + purchase.quantity * purchase.increment,
  );
  const [inputValid, setInputValid] = useState(true);
  const [err, setErr] = useState<string | null>(null);
  const title = titles[addon.kind];
  const toQuantity = Math.ceil((value - addon.included) / purchase.increment);
  const valid =
    inputValid && toQuantity >= 0 && toQuantity <= purchase.maxQuantity;

  const submit = async () => {
    if (!valid) return;
    if (toQuantity === purchase.quantity) return onClose();
    const res = await changePlatformAddon({
      input: { kind: addon.kind, fromQuantity: purchase.quantity, toQuantity },
    });
    if (res.error) {
      setErr(res.error.graphQLErrors[0]?.message ?? res.error.message);
      return;
    }
    router.invalidate();
    toast.success(`${title} updated`);
    onClose();
  };

  return (
    <AlertModal
      isOpen
      onClose={onClose}
      onSubmit={submit}
      isLoading={fetching}
      autoClose={false}
      className="w-[36rem]"
      title={`Change ${title.toLowerCase()}`}
      confirmButtonKind="primary"
      confirmButtonLabel="Update limit"
      cancelButtonLabel="Cancel"
    >
      <div className="p-6">
        <p className="text-basis mb-3 text-sm font-medium">{title} limit</p>
        <div className="flex items-center justify-between gap-4">
          <div className="flex items-center gap-3">
            <CounterInput
              value={value}
              onChange={setValue}
              onValid={setInputValid}
              min={addon.included}
              max={addon.included + purchase.maxQuantity * purchase.increment}
              step={purchase.increment}
            />
            <p className="text-muted text-xs">
              Currently {amount(addon.kind, addon.limit)}.{' '}
              {amount(addon.kind, addon.included)} included in {planName}, sold
              in blocks of {amount(addon.kind, purchase.increment)}.
            </p>
          </div>
          {valid && (
            <p className="flex items-baseline gap-2 whitespace-nowrap">
              {toQuantity !== purchase.quantity && (
                <span className="text-muted text-sm line-through">
                  {formatCents(purchase.monthlyAmountCents)}
                </span>
              )}
              <span className="text-basis text-2xl">
                {formatCents(toQuantity * purchase.unitAmountCents)}
              </span>
              <span className="text-muted text-xs">/mo</span>
            </p>
          )}
        </div>
        {err && <p className="text-error mt-3 text-xs">{err}</p>}
      </div>
    </AlertModal>
  );
}
