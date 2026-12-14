import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import type { Option } from '@inngest/components/Select/Select';
import { CredentialForm } from './CredentialForm';
import { PermissionPicker, type PermissionLevel } from './PermissionPicker';
import { permissionResourceCopy } from './permissionResourceCopy';
import { bulkPermissionLevels } from './permissionSelection';

// Illustrative resources only. Never submit preview choices to OAuth.
const groups = [
  'inngest_compute',
  'accounts',
  'apps',
  'environments',
  'events',
  'experiments',
  'functions',
  'insights',
  'runs',
  'sandboxes',
  'sessions',
  'webhooks',
].map((resource) => ({
  resource,
  read: [resource + '-read'],
  write: [resource + '-write'],
}));
const preset = {
  ...bulkPermissionLevels(groups, 'none'),
  inngest_compute: 'write' as const,
};
const production = { id: 'prod', name: 'Production' };
const durations = [7, 30, 90, 365].map((days) => ({
  id: String(days),
  name: days + ' days',
}));

export function ComputeConsentPreview() {
  const [account, setAccount] = useState('Acme');
  return (
    <>
      <p className="text-muted text-xs">
        Preview only · No CLI connection or permissions will be created.
      </p>
      <Consent
        key={account}
        account={account}
        switchAccount={() => setAccount(account === 'Acme' ? 'Nook' : 'Acme')}
      />
    </>
  );
}

function Consent({
  account,
  switchAccount,
}: {
  account: string;
  switchAccount: () => void;
}) {
  const [step, setStep] = useState<
    'preset' | 'custom' | 'approved' | 'cancelled'
  >('preset');
  const [name, setName] = useState('Inngest CLI');
  const [duration, setDuration] = useState(durations[1]);
  const [environment, setEnvironment] = useState<Option>(production);
  const [all, setAll] = useState(false);
  const [levels, setLevels] = useState<Record<string, PermissionLevel>>(preset);
  const selected = Object.entries(levels).filter(
    ([, level]) => level !== 'none',
  );
  const custom = step === 'custom';
  const approved = step === 'approved';
  const canDeploy =
    !all &&
    environment.id === production.id &&
    levels.inngest_compute === 'write';
  function reset() {
    setName('Inngest CLI');
    setDuration(durations[1]);
    setEnvironment(production);
    setAll(false);
    setLevels(preset);
    setStep('preset');
  }
  const restart = (
    <Button
      kind="secondary"
      appearance="outlined"
      label="Restart preview"
      onClick={reset}
    />
  );
  if (step === 'cancelled')
    return (
      <>
        <h1 className="text-2xl">Connection cancelled</h1>
        <div>{restart}</div>
      </>
    );
  const actions = (
    <>
      <Button
        kind="primary"
        size="large"
        label="Approve access"
        disabled={!selected.length || !name.trim() || name.trim().length > 128}
        onClick={() => setStep('approved')}
      />
      <Button
        kind="primary"
        size="large"
        appearance="outlined"
        label="Cancel"
        onClick={() => setStep('cancelled')}
      />
    </>
  );
  return (
    <>
      <div className="flex flex-col gap-1.5">
        <h1 className="text-basis text-2xl">
          {approved ? 'Inngest CLI connected' : 'Connect Inngest CLI'}
        </h1>
        <p className="text-subtle text-sm">
          {approved ? (
            canDeploy ? (
              'Return to your terminal to deploy your app to Inngest Compute.'
            ) : (
              'Return to your terminal to continue.'
            )
          ) : (
            <>
              {custom
                ? 'Choose what the CLI can access in ' + account + '.'
                : 'Allow the CLI to deploy apps to Inngest Compute for ' +
                  account +
                  '.'}{' '}
              <button
                className="text-link hover:underline"
                onClick={switchAccount}
              >
                Switch account
              </button>
            </>
          )}
        </p>
      </div>
      {!approved && (
        <div className="border-subtle bg-canvasSubtle flex flex-col gap-2 rounded-md border p-4">
          <p className="text-subtle text-sm">
            Check the code in your terminal. If it doesn’t match, cancel.
          </p>
          <code className="text-basis text-2xl tracking-widest">TX84-K7PN</code>
        </div>
      )}
      <div className="flex flex-col gap-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-basis text-base">
            {approved
              ? 'Approved access'
              : custom
              ? 'Custom permissions'
              : 'Requested access'}
          </h2>
          {!approved && (
            <Button
              kind="primary"
              appearance="outlined"
              size="small"
              label={
                custom ? 'Reset to Compute preset' : 'Customize permissions'
              }
              onClick={custom ? reset : () => setStep('custom')}
            />
          )}
        </div>
        {custom ? (
          <CredentialForm
            nameFirst
            name={name}
            nameLabel="Session name"
            onNameChange={setName}
            expiration={{
              value: duration,
              options: durations,
              onChange: setDuration,
            }}
            allEnvironments={all}
            onAllEnvironmentsChange={setAll}
            environment={environment}
            environmentGroups={[
              { label: 'Production', opts: [production] },
              { label: 'Test', opts: [{ id: 'test', name: 'Test' }] },
            ]}
            onEnvironmentChange={setEnvironment}
            selectedResourceCount={selected.length}
            disabled={false}
            permissions={
              <>
                <p className="text-subtle text-sm">
                  Write includes read access. To deploy, choose only Production
                  and allow Inngest Compute to write.
                </p>
                <PermissionPicker
                  groups={groups}
                  levels={levels}
                  onChange={setLevels}
                />
              </>
            }
            actions={actions}
          />
        ) : (
          <div className="border-subtle bg-canvasSubtle rounded-lg border p-0.5">
            {selected.length === 1 && levels.inngest_compute === 'write' ? (
              <div className="flex flex-col gap-1 p-4">
                <h3 className="text-base">Inngest Compute</h3>
                <p className="text-subtle text-sm">
                  {approved ? 'The CLI can manage' : 'Allow the CLI to manage'}{' '}
                  builds and deployments on Inngest Compute.
                </p>
              </div>
            ) : (
              <ul className="space-y-2 p-4 text-sm">
                {selected.map(([resource, level]) => (
                  <li key={resource} className="flex justify-between">
                    <span>{permissionResourceCopy(resource).label}</span>
                    <span>{level === 'write' ? 'Read and write' : 'Read'}</span>
                  </li>
                ))}
              </ul>
            )}
            <dl className="bg-canvasBase border-subtle rounded-md border text-sm">
              {Object.entries({
                Account: account,
                Environment: all ? 'All environments' : environment.name,
                'Access expires': 'In ' + duration.name,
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
          </div>
        )}
      </div>
      {!custom && (
        <div className="flex gap-2">{approved ? restart : actions}</div>
      )}
    </>
  );
}
