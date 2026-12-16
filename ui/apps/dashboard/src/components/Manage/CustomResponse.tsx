import { useContext, useState } from 'react';
import { useLocation, ClientOnly } from '@tanstack/react-router';
import { Button } from '@inngest/components/Button';
import { CodeBlock } from '@inngest/components/CodeBlock';
import { toast } from 'sonner';

import { getManageKey } from '@/utils/urls';
import { Context } from './Context';
import { defaultResponse, mergeIngestKeyMetadata } from './transformHelpers';

type CustomResponseProps = {
  keyID: string;
  metadata: Record<string, unknown> | null | undefined;
};

export default function CustomResponse({
  keyID,
  metadata,
}: CustomResponseProps) {
  const { save, state, fetching } = useContext(Context);
  const currentMetadata = state?.metadata ?? metadata;

  const savedResponse =
    typeof currentMetadata?.response === 'string' &&
    currentMetadata.response.trim() !== ''
      ? currentMetadata.response
      : undefined;

  const [isEditing, setIsEditing] = useState(Boolean(savedResponse));
  const [responseCode, setResponseCode] = useState(
    savedResponse ?? defaultResponse,
  );
  const [editorKey, setEditorKey] = useState(0);
  const [isDirty, setIsDirty] = useState(false);

  const location = useLocation();
  const page = getManageKey(location.pathname);

  if (page === 'keys') {
    return null;
  }

  function handleCodeChange(code: string) {
    const trimmed = code.trim();
    setResponseCode(trimmed);
    setIsDirty(trimmed !== (savedResponse ?? ''));
  }

  function handleAdd() {
    setResponseCode(defaultResponse);
    setEditorKey((k) => k + 1);
    setIsEditing(true);
    setIsDirty(true);
  }

  function handleCancel() {
    setResponseCode(savedResponse ?? defaultResponse);
    setEditorKey((k) => k + 1);
    setIsEditing(Boolean(savedResponse));
    setIsDirty(false);
  }

  function handleRemove() {
    save({
      id: keyID,
      metadata: mergeIngestKeyMetadata(currentMetadata, 'response', undefined),
    }).then((result) => {
      if (result.error) {
        toast.error(
          `Custom response could not be removed: ${result.error.message}`,
        );
      } else {
        setResponseCode(defaultResponse);
        setEditorKey((k) => k + 1);
        setIsEditing(false);
        setIsDirty(false);
        toast.success('Custom response removed');
      }
    });
  }

  function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!isDirty) return;
    const nextValue = responseCode.trim();
    save({
      id: keyID,
      metadata: mergeIngestKeyMetadata(
        currentMetadata,
        'response',
        nextValue || undefined,
      ),
    }).then((result) => {
      if (result.error) {
        toast.error(
          `Custom response could not be updated: ${result.error.message}`,
        );
      } else {
        if (!nextValue) {
          setIsEditing(false);
        }
        setIsDirty(false);
        toast.success(
          nextValue ? 'Custom response updated' : 'Custom response removed',
        );
      }
    });
  }

  return (
    <form className="pt-3" onSubmit={handleSubmit} id="save-custom-response">
      <div className="flex justify-between">
        <div>
          <h2 className="pb-1 text-lg font-semibold">Custom Response</h2>
          <p className="text-subtle mb-6 text-sm">
            An optional JavaScript function to customize HTTP responses for{' '}
            <code>GET</code> and <code>POST</code> requests (for example,
            provider webhook verification challenges).
          </p>
        </div>
        <Button
          href="https://www.inngest.com/docs/platform/webhooks#custom-responses"
          target="_blank"
          appearance="outlined"
          kind="secondary"
          className="ml-auto"
          label="Read documentation"
        />
      </div>

      {!isEditing ? (
        <div className="mb-8">
          <Button
            type="button"
            kind="secondary"
            appearance="outlined"
            label="Add custom response"
            onClick={handleAdd}
          />
        </div>
      ) : (
        <>
          <div className="mb-6">
            <ClientOnly fallback={<div>Loading...</div>}>
              <CodeBlock
                key={editorKey}
                header={{
                  title: 'Response Function',
                }}
                tab={{
                  content: savedResponse ?? defaultResponse,
                  readOnly: false,
                  language: 'javascript',
                  handleChange: handleCodeChange,
                }}
              />
            </ClientOnly>
          </div>
          <div className="mb-8 flex justify-end gap-2">
            {savedResponse ? (
              <Button
                type="button"
                kind="danger"
                appearance="outlined"
                disabled={fetching}
                label="Remove custom response"
                onClick={handleRemove}
              />
            ) : (
              <Button
                type="button"
                kind="secondary"
                appearance="outlined"
                disabled={fetching}
                label="Cancel"
                onClick={handleCancel}
              />
            )}
            <Button
              kind="primary"
              disabled={!isDirty || fetching}
              type="submit"
              label="Save response changes"
              form="save-custom-response"
            />
          </div>
        </>
      )}
    </form>
  );
}
