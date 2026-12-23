import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { useState } from 'react';

import { shortError } from './useThreads';

// The card to show where a query's content goes, when there is nothing for what
// was asked. A retry clears the query's error, so it is held here until a read
// succeeds; otherwise every poll would flash what was there before.
export function useLoadError({
  data,
  error,
  isPlaceholderData,
  refetch,
}: {
  data: unknown;
  error: Error | null;
  isPlaceholderData: boolean;
  refetch: () => unknown;
}) {
  const [held, setHeld] = useState<Error | null>(null);
  const missing = data === undefined || isPlaceholderData;
  const next = missing ? error ?? held : null;
  if (next !== held) setHeld(next);
  return next ? (
    <ErrorCard error={shortError(next)} reset={() => refetch()} />
  ) : undefined;
}
