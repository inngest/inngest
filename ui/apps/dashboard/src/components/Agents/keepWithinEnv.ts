import type { Query } from '@tanstack/react-query';

// Shows the last result while a changed filter loads, but not across an
// environment switch, where it would be another environment's data. Queries
// using this have the environment's ID third in their key.
export const keepWithinEnv =
  (envID: string) =>
  <T>(previous: T | undefined, query: Pick<Query, 'queryKey'> | undefined) =>
    query?.queryKey[2] === envID ? previous : undefined;
