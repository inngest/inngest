import { useEffect, useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { CodeBlock } from '@inngest/components/CodeBlock';
import { Modal } from '@inngest/components/Modal';

import { parseCode } from './utils';

const LOCAL_STORAGE_KEY = 'lastInvokePayload';

const getInitialCode = () => {
  const storedPayload =
    typeof window !== 'undefined' ? localStorage.getItem(LOCAL_STORAGE_KEY) : undefined;
  return storedPayload || JSON.stringify({ data: {} }, null, 2);
};

type Props = {
  doesFunctionAcceptPayload: boolean;
  isOpen: boolean;
  onCancel: () => void;
  onConfirm: (payload: {
    data: Record<string, unknown>;
    user: Record<string, unknown> | null;
    meta: { sessions: Record<string, string> } | null;
  }) => void | Promise<void>;
};

export function InvokeModal({ doesFunctionAcceptPayload, isOpen, onCancel, onConfirm }: Props) {
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string>();
  const [rawPayload, setRawPayload] = useState(getInitialCode());

  useEffect(() => {
    // Ensure the component uses the latest stored payload when (re)opened
    setError(undefined);
    setRawPayload(getInitialCode());
  }, [isOpen]);

  async function onSubmit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (submitting) return;
    setSubmitting(true);

    try {
      let payload: ReturnType<typeof parseCode>;
      if (doesFunctionAcceptPayload) {
        payload = parseCode(rawPayload);
        localStorage.setItem(LOCAL_STORAGE_KEY, rawPayload);
      } else {
        payload = { data: {}, user: null, meta: null };
      }

      setError(undefined);
      await onConfirm(payload);
    } catch (error) {
      if (!(error instanceof Error)) {
        setError('Unknown error');
        return;
      }

      setError(error.message);
    } finally {
      setSubmitting(false);
    }
  }

  let content;
  if (doesFunctionAcceptPayload) {
    content = (
      <CodeBlock.Wrapper>
        <CodeBlock
          tab={{
            content: rawPayload,
            language: 'json',
            readOnly: false,
            handleChange: setRawPayload,
          }}
          minLines={10}
        />
      </CodeBlock.Wrapper>
    );
  } else {
    content = (
      <p className="text-basis">
        Cron functions without event triggers cannot include payload data.
      </p>
    );
  }

  return (
    <Modal className="w-full max-w-3xl" isOpen={isOpen} onClose={onCancel}>
      <div onClick={(e) => e.stopPropagation()}>
        <Modal.Header description="Invoke this function, triggering a function run">
          Invoke Function
        </Modal.Header>

        <form onSubmit={onSubmit}>
          <Modal.Body>
            {content}

            {error && (
              <Alert className="mt-6" severity="error">
                {error}
              </Alert>
            )}
          </Modal.Body>

          <Modal.Footer className="flex justify-end gap-2">
            <Button kind="secondary" appearance="outlined" onClick={onCancel} label="Cancel" />
            <Button
              appearance="solid"
              kind="primary"
              label="Invoke Function"
              type="submit"
              disabled={submitting}
              loading={submitting}
            />
          </Modal.Footer>
        </form>
      </div>
    </Modal>
  );
}
