import { useContext, useRef, useState } from 'react';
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
  const currentMetadata = state ? state.metadata : metadata;

  const savedResponse =
    typeof currentMetadata?.response === 'string' &&
    currentMetadata.response.trim() !== ''
      ? currentMetadata.response
      : undefined;

  const [isEditing, setIsEditing] = useState(Boolean(savedResponse));
  const [responseDraft, setResponseDraft] = useState(
    savedResponse ?? defaultResponse,
  );
  const responseDraftRef = useRef(responseDraft);
  responseDraftRef.current = responseDraft;

  const location = useLocation();
  const page = getManageKey(location.pathname);

  if (page === 'keys') {
    return null;
  }

  const trimmedDraft = responseDraft.trim();
  const isDirty = trimmedDraft !== (savedResponse ?? '').trim();

  function handleCodeChange(code: string) {
    setResponseDraft(code);
  }

  function handleAdd() {
    setResponseDraft(defaultResponse);
    setIsEditing(true);
  }

  function handleCancel() {
    setResponseDraft(savedResponse ?? defaultResponse);
    setIsEditing(Boolean(savedResponse));
  }

  function handleRemove() {
    if (fetching) return;
    const submittedDraft = responseDraftRef.current;
    save((current) => ({
      id: keyID,
      metadata: mergeIngestKeyMetadata(current.metadata, 'response', undefined),
    })).then((result) => {
      if (result.error) {
        toast.error(
          `Custom response could not be removed: ${result.error.message}`,
        );
      } else {
        if (responseDraftRef.current === submittedDraft) {
          setResponseDraft(defaultResponse);
          setIsEditing(false);
        }
        toast.success('Custom response removed');
      }
    });
  }

  function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!isDirty || fetching) return;
    const nextValue = trimmedDraft;
    save((current) => ({
      id: keyID,
      metadata: mergeIngestKeyMetadata(
        current.metadata,
        'response',
        nextValue || undefined,
      ),
    })).then((result) => {
      if (result.error) {
        toast.error(
          `Custom response could not be updated: ${result.error.message}`,
        );
      } else {
        if (!nextValue && responseDraftRef.current.trim() === '') {
          setResponseDraft(defaultResponse);
          setIsEditing(false);
        }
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
            An optional JavaScript function (up to 2 KB) to customize HTTP
            responses for <code>GET</code> and <code>POST</code> requests (for
            example, provider webhook verification challenges).
          </p>
        </div>
        <Button
          href="https://www.inngest.com/docs/durable-execution/guides-and-advanced/events-and-triggers/receive-webhook-events#custom-responses"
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
            disabled={fetching}
            label="Add custom response"
            onClick={handleAdd}
          />
        </div>
      ) : (
        <>
          <div className="mb-6">
            <ClientOnly fallback={<div>Loading...</div>}>
              <CodeBlock
                header={{
                  title: 'Response Function',
                }}
                tab={{
                  content: responseDraft,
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
