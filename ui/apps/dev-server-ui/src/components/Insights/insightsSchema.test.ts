import { describe, expect, it } from 'vitest';

import { getInsightsSchema } from './insightsSchema';

describe('getInsightsSchema', () => {
  it('returns ClickHouse schema with events.ts_dt for clickhouse backend', () => {
    const schema = getInsightsSchema('clickhouse');
    const events = schema.tables.find((t) => t.name === 'events');
    expect(events).toBeDefined();
    const cols = new Set(events?.columns.map((c) => c.name));
    expect(cols.has('ts_dt')).toBe(true);
    expect(schema.functions.length).toBeGreaterThan(0);
  });

  it('returns DuckDB schema with events.meta and without events.ts_dt for duckdb backend', () => {
    const schema = getInsightsSchema('duckdb');
    const events = schema.tables.find((t) => t.name === 'events');
    expect(events).toBeDefined();
    const cols = new Set(events?.columns.map((c) => c.name));
    expect(cols.has('meta')).toBe(true);
    expect(cols.has('ts_dt')).toBe(false);
    expect(schema.functions.length).toBeGreaterThan(0);
  });
});
