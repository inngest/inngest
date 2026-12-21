import { useCallback } from 'react';
import { useClient } from 'urql';

import { useEnvironment } from '@/components/Environments/environment-context';

const insightsQuery = `
  query AgentsInsights($query: String!, $workspaceID: ID!) {
    insights(query: $query, workspaceID: $workspaceID) {
      columns {
        name
      }
      rows {
        values
      }
      diagnostics {
        severity
        message
      }
    }
  }
`;

// Cloud renders SQL NULL as this literal string.
const nullValue = 'ᴺᵁᴸᴸ';

type InsightsResult = {
  insights: {
    columns: Array<{ name: string }>;
    rows: Array<{ values: string[] }>;
    diagnostics: Array<{ severity: string; message: string }> | null;
  };
};

// Returns a function that runs an Insights SQL query against the current
// environment and resolves each row as an object keyed by column name. Cloud
// returns every value as a string, so callers convert numbers themselves.
export function useQueryInsights() {
  const client = useClient();
  const envID = useEnvironment().id;

  return useCallback(
    async <T extends Record<string, unknown>>(sql: string): Promise<T[]> => {
      const res = await client
        .query<InsightsResult>(
          insightsQuery,
          { query: sql, workspaceID: envID },
          { requestPolicy: 'network-only' },
        )
        .toPromise();
      if (res.error) throw res.error;
      if (!res.data) throw new Error('No data');

      const { columns, rows, diagnostics } = res.data.insights;
      const fatal = diagnostics?.find(
        (d) => d.severity.toLowerCase() !== 'warning',
      );
      if (fatal) throw new Error(fatal.message);

      return rows.map(
        (row) =>
          Object.fromEntries(
            columns.map((column, i) => [
              column.name,
              row.values[i] === nullValue ? null : row.values[i],
            ]),
          ) as T,
      );
    },
    [client, envID],
  );
}
