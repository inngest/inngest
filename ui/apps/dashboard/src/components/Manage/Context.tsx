import { createContext, useRef, useState } from 'react';
import { useMutation, type CombinedError } from 'urql';

import { graphql } from '@/gql';
import type { GetIngestKeyQuery } from '@/gql/graphql';

export type IngestKey = Omit<
  GetIngestKeyQuery['environment']['ingestKey'],
  '__typename'
>;
type PartialIngestKey = Partial<IngestKey>;
type IngestKeyUpdate =
  | PartialIngestKey
  | ((current: IngestKey) => PartialIngestKey);

type IngestKeyContext = {
  fetching?: boolean;
  state?: IngestKey;
  save: (
    s: IngestKeyUpdate,
  ) => Promise<{ error: CombinedError | Error | undefined }>;
};

export const Context = createContext<IngestKeyContext>({
  save: async () => {
    console.log('warning: must use provider');
    return { error: undefined };
  },
});

const UpdateIngestKeyDocument = graphql(`
  mutation UpdateIngestKey($id: ID!, $input: UpdateIngestKey!) {
    updateIngestKey(id: $id, input: $input) {
      id
      name
      createdAt
      presharedKey
      url
      filter {
        type
        ips
        events
      }
      metadata
    }
  }
`);

function normalizeMetadata(
  metadata: Record<string, unknown> | null | undefined,
): Record<string, unknown> {
  return metadata ? { ...metadata } : {};
}

export function Provider({
  initialState,
  children,
}: {
  initialState: IngestKey;
  children: React.ReactNode;
}) {
  const normalizedInitial: IngestKey = {
    ...initialState,
    metadata: normalizeMetadata(initialState.metadata),
  };
  const [state, setState] = useState<IngestKey>(normalizedInitial);
  const [inFlightCount, setInFlightCount] = useState(0);
  const stateRef = useRef<IngestKey>(normalizedInitial);
  const queueRef = useRef<Promise<unknown>>(Promise.resolve());
  const [{ fetching: mutationFetching }, updateIngestKey] = useMutation(
    UpdateIngestKeyDocument,
  );

  function save(
    updateOrFn: IngestKeyUpdate,
  ): Promise<{ error: CombinedError | Error | undefined }> {
    const run = async (): Promise<{
      error: CombinedError | Error | undefined;
    }> => {
      const current = stateRef.current;
      const updates =
        typeof updateOrFn === 'function' ? updateOrFn(current) : updateOrFn;
      if (updates.id !== current.id) {
        return { error: new Error('ID did not match when saving state') };
      }
      const newState: IngestKey = {
        ...current,
        ...updates,
        metadata: normalizeMetadata(
          'metadata' in updates ? updates.metadata : current.metadata,
        ),
      };
      const result = await updateIngestKey({
        id: current.id,
        input: {
          // Use new state to pass all inputs as null fields will unset
          name: newState.name,
          filterList: newState.filter,
          metadata: newState.metadata,
        },
      });
      if (!result.error) {
        const returned = result.data?.updateIngestKey;
        const committed: IngestKey = returned
          ? {
              ...newState,
              ...returned,
              metadata: normalizeMetadata(returned.metadata),
            }
          : newState;
        stateRef.current = committed;
        setState(committed);
      }
      return { error: result.error };
    };

    setInFlightCount((count) => count + 1);
    const next = queueRef.current.then(run, run);
    queueRef.current = next.then(
      () => undefined,
      () => undefined,
    );
    return next.finally(() => {
      setInFlightCount((count) => Math.max(0, count - 1));
    });
  }

  return (
    <Context.Provider
      value={{
        state,
        save,
        fetching: mutationFetching || inFlightCount > 0,
      }}
    >
      {children}
    </Context.Provider>
  );
}
