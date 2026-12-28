import { useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { Header } from '@inngest/components/Header/Header';
import { AlertModal } from '@inngest/components/Modal';
import { useBlocker } from '@tanstack/react-router';

import { useEnvironment } from '@/components/Environments/environment-context';
import LoadingIcon from '@/components/Icons/LoadingIcon';
import {
  SandboxSecretsPanel,
  type SecretsView,
} from '@/components/Sandboxes/Secrets/SandboxSecretsPanel';
import { useSecretPermissions } from '@/components/Sandboxes/Secrets/useSecretPermissions';
import { computeTabs } from './computeTabs';

// ComputeSecrets manages the environment's secrets for hosted apps and
// sandboxes alike, so an account with compute but no sandbox access can
// manage them too.
export function ComputeSecrets({ envSlug }: { envSlug: string }) {
  const environment = useEnvironment();
  const { isLoaded, canList, canManage } = useSecretPermissions();

  return (
    <>
      <Header breadcrumb={[{ text: 'Compute' }]} tabs={computeTabs(envSlug)} />
      <div className="bg-canvasBase flex h-full w-full justify-center overflow-y-auto">
        <div className="w-full max-w-[640px]">
          {!isLoaded ? (
            <div className="flex justify-center p-8">
              <LoadingIcon />
            </div>
          ) : !canList ? (
            <div className="p-4">
              <Alert severity="info">
                Your role doesn’t allow you to view secrets.
              </Alert>
            </div>
          ) : (
            // The environment switcher keeps this route and changes only the
            // slug, so the key resets the editor's state for the new
            // environment.
            <SecretsEditor
              key={environment.id}
              canManage={canManage}
              environmentID={environment.id}
              environmentName={environment.name}
            />
          )}
        </div>
      </div>
    </>
  );
}

function SecretsEditor({
  canManage,
  environmentID,
  environmentName,
}: {
  canManage: boolean;
  environmentID: string;
  environmentName: string;
}) {
  const [view, setView] = useState<SecretsView>({ kind: 'list' });
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [discarding, setDiscarding] = useState(false);
  // leaving asks first while a draft is unsaved, whether the user switches
  // tabs, environments, or pages.
  const leaving = useBlocker({
    shouldBlockFn: () => true,
    disabled: !dirty,
    withResolver: true,
  });

  function showList() {
    setDiscarding(false);
    setDirty(false);
    setSaving(false);
    setView({ kind: 'list' });
  }

  return (
    <>
      <SandboxSecretsPanel
        canManage={canManage}
        environmentID={environmentID}
        description={
          <p className="text-subtle text-sm">
            Store credentials such as database URLs and API keys for the apps
            and sandboxes in {environmentName}. Each one is set as an
            environment variable with the same name when an app or sandbox that
            selects it starts, so it never has to be in your image.
          </p>
        }
        view={view}
        onViewChange={setView}
        onBack={() => {
          if (saving) return;
          if (dirty) setDiscarding(true);
          else showList();
        }}
        onSaved={showList}
        onDirtyChange={setDirty}
        onSavingChange={setSaving}
      />
      <AlertModal
        isOpen={discarding || leaving.status === 'blocked'}
        title="Discard Unsaved Changes?"
        description="Your unsaved secret names and values will be cleared."
        confirmButtonLabel="Discard Changes"
        cancelButtonLabel="Keep Editing"
        confirmButtonKind="danger"
        onClose={() => {
          setDiscarding(false);
          leaving.reset?.();
        }}
        onSubmit={() => {
          if (leaving.status === 'blocked') leaving.proceed();
          else showList();
        }}
        className="w-full max-w-md"
      />
    </>
  );
}
