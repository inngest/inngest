import { useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { AlertModal } from '@inngest/components/Modal';
import { useOrganization } from '@clerk/tanstack-react-start';
import { createFileRoute } from '@tanstack/react-router';

import { useEnvironment } from '@/components/Environments/environment-context';
import LoadingIcon from '@/components/Icons/LoadingIcon';
import {
  SandboxSecretsPanel,
  type SecretsView,
} from '@/components/Sandboxes/Secrets/SandboxSecretsPanel';

export const Route = createFileRoute('/_authed/env/$envSlug/manage/secrets/')({
  component: SecretsPage,
});

// SecretsPage manages the environment's secrets for hosted apps and
// sandboxes alike, so an account with compute but no sandbox access can
// manage them too.
function SecretsPage() {
  const environment = useEnvironment();
  const { membership, isLoaded } = useOrganization();
  const [view, setView] = useState<SecretsView>({ kind: 'list' });
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [discarding, setDiscarding] = useState(false);

  function showList() {
    setDiscarding(false);
    setDirty(false);
    setSaving(false);
    setView({ kind: 'list' });
  }

  return (
    <div className="bg-canvasBase flex min-h-0 flex-1 justify-center overflow-y-auto">
      <div className="w-full max-w-[640px]">
        {!isLoaded ? (
          <div className="flex justify-center p-8">
            <LoadingIcon />
          </div>
        ) : membership?.role !== 'org:admin' ? (
          <div className="p-4">
            <Alert severity="info">
              Only organization admins can view and manage secrets.
            </Alert>
          </div>
        ) : (
          <SandboxSecretsPanel
            key={environment.id}
            environmentID={environment.id}
            description={
              <p className="text-subtle text-sm">
                Store credentials such as database URLs and API keys for the
                apps and sandboxes in {environment.name}. Each one is set as an
                environment variable with the same name when an app or sandbox
                that selects it starts, so it never has to be in your image.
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
        )}
      </div>
      <AlertModal
        isOpen={discarding}
        title="Discard Unsaved Changes?"
        description="Your unsaved secret names and values will be cleared."
        confirmButtonLabel="Discard Changes"
        cancelButtonLabel="Keep Editing"
        confirmButtonKind="danger"
        onClose={() => setDiscarding(false)}
        onSubmit={showList}
        className="w-full max-w-md"
      />
    </div>
  );
}
