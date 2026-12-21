import { client } from '@/store/baseApi';

const insightsQuery = `
  query AgentsInsights($sql: String!) {
    insights(sql: $sql) {
      columns {
        name
      }
      rows
      diagnostics {
        severity
        message
      }
    }
  }
`;

type InsightsResult = {
  insights: {
    columns: Array<{ name: string }>;
    rows: unknown[];
    diagnostics: Array<{ severity: string; message: string }> | null;
  };
};

// Runs an Insights SQL query and returns each row as an object keyed by column
// name.
export async function queryInsights<T extends Record<string, unknown>>(
  sql: string,
): Promise<T[]> {
  const { insights } = await client.request<InsightsResult>(insightsQuery, {
    sql,
  });

  const fatal = insights.diagnostics?.find((d) => {
    return d.severity.toLowerCase() !== 'warning';
  });
  if (fatal) {
    throw new Error(fatal.message);
  }

  return insights.rows.map((row) => {
    const values = Array.isArray(row)
      ? row
      : (row as { values?: unknown[] }).values ?? [];
    return Object.fromEntries(
      insights.columns.map((column, i) => [column.name, values[i]]),
    ) as T;
  });
}

export function sqlString(value: string): string {
  return `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
}
