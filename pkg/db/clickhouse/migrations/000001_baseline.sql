-- +goose Up
-- Pure-ClickHouse trace v3 schema: raw flat span ingest, immutable closed runs
-- + open runs (with conditional TTL auto-cleanup), step attempts / latest steps,
-- extended trace spans, standalone metadata stream folded into per-span
-- AggregatingMergeTree rows (metadata lives on insights_metadata rather than
-- embedded on runs/steps/extended_trace_spans), and parameterized insights_*
-- views. Mirrors Cloud's trace v3 schema without _v3 suffixes or retention TTLs.
--
-- Grants are applied inline after each table/view across local, remote, and
-- cloud deployments. Remote/cloud deployments must provision `inngest`,
-- `inngest_readonly`, and `inngest_insights` beforehand (see
-- pkg/db/clickhouse/migrations.go). `inngest_insights` only receives SELECT on
-- the SQL SECURITY DEFINER insights_* views so Insights queries cannot read
-- raw underlying tables.

CREATE TABLE IF NOT EXISTS run_trace_spans (
  account_id UUID,
  env_id UUID,
  run_id String,
  run_queued_at DateTime64(3),
  app_id UUID,
  function_id UUID,
  trace_id String,
  span_id String,
  parent_span_id Nullable(String),
  name LowCardinality(String),
  start_time DateTime64(3),
  end_time DateTime64(3),
  attributes Map(String, String),
  input Nullable(String),
  output Nullable(String),
  error Nullable(String),
  app_name String MATERIALIZED attributes['_inngest.app.name'],
  function_slug String MATERIALIZED attributes['_inngest.function.slug'],
  ingested_at DateTime64(3) DEFAULT now64(3)
)
ENGINE = MergeTree
PARTITION BY toYearWeek(run_queued_at)
ORDER BY (toYearWeek(run_queued_at), account_id, env_id, run_id, span_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON run_trace_spans TO inngest;
GRANT SELECT ON run_trace_spans TO inngest_readonly;

-- Closed/finished runs (immutable). Plain MergeTree so reads never need FINAL
-- and ClickHouse projections work natively w/o merge rebuild overhead.
CREATE TABLE IF NOT EXISTS runs (
  account_id UUID,
  env_id UUID,
  app_id UUID,
  function_id UUID,
  run_id String,
  queued_at DateTime64(3),
  scheduled_at DateTime64(3),
  started_at Nullable(DateTime64(3)),
  ended_at Nullable(DateTime64(3)),
  status LowCardinality(String),
  triggering_event_name String,
  app_name String,
  function_slug String,
  event_ids Array(String),
  sessions Nested(key String, id String),
  is_deferred Bool,
  defer_parent_fn_slug Nullable(String),
  defer_parent_run_ids Array(String),
  trace_id Nullable(String),
  inputs Array(String),
  output Nullable(String),
  error Nullable(String),
  attributes Map(String, String),
  ingested_at DateTime64(3),
  INDEX idx_queued_at_minmax queued_at TYPE minmax GRANULARITY 1,
  INDEX idx_started_at_minmax started_at TYPE minmax GRANULARITY 1,
  INDEX idx_ended_at_minmax ended_at TYPE minmax GRANULARITY 1,
  INDEX idx_function_id function_id TYPE bloom_filter(0.01) GRANULARITY 2,
  INDEX idx_app_id app_id TYPE bloom_filter(0.01) GRANULARITY 2,
  INDEX idx_sessions_id sessions.id TYPE bloom_filter(0.01) GRANULARITY 2
)
ENGINE = MergeTree
PARTITION BY toYearWeek(queued_at)
ORDER BY (toYearWeek(queued_at), account_id, env_id, run_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON runs TO inngest;
GRANT SELECT ON runs TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS runs_mv TO runs AS
WITH
  JSONExtract(attributes['_inngest.event.sessions'], 'Nested(key String, id String)') AS s
SELECT
  account_id,
  env_id,
  app_id,
  function_id,
  run_id,
  run_queued_at AS queued_at,
  coalesce(fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.scheduled_at'])), run_queued_at) AS scheduled_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.started_at'])) AS started_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.ended_at'])) AS ended_at,
  attributes['_inngest.dynamic.status'] AS status,
  attributes['_inngest.event.trigger.name'] AS triggering_event_name,
  app_name,
  function_slug,
  JSONExtract(attributes['_inngest.event.ids'], 'Array(String)') AS event_ids,
  s.key AS `sessions.key`,
  s.id AS `sessions.id`,
  attributes['_inngest.defer.parent_fn_slug'] != '' AS is_deferred,
  nullIf(attributes['_inngest.defer.parent_fn_slug'], '') AS defer_parent_fn_slug,
  JSONExtract(attributes['_inngest.defer.parent_run_ids'], 'Array(String)') AS defer_parent_run_ids,
  trace_id,
  JSONExtractArrayRaw(coalesce(input, '')) AS inputs,
  output,
  error,
  attributes,
  ingested_at
FROM run_trace_spans
WHERE run_trace_spans.name = 'executor.run';

-- Open/in-flight runs. Finished runs also land here with is_ended = 1
-- (MATERIALIZED from ended_at IS NOT NULL) so ReplacingMergeTree(version,
-- is_ended) automatically hides finished runs under FINAL without duplicating
-- runs. Conditional TTL drops collapsed finished tombstones automatically
-- after a 30-day replay grace period; min_age_to_force_merge_seconds = 3600
-- (with min_age_to_force_merge_on_partition_only = 0 so ongoing writes to the
-- active weekly partition don't starve merges) forces older queued/started
-- parts and finished tombstone parts to collapse long before the TTL can drop
-- a lone tombstone part and resurrect an earlier queued row.
CREATE TABLE IF NOT EXISTS open_runs (
  account_id UUID,
  env_id UUID,
  app_id UUID,
  function_id UUID,
  run_id String,
  queued_at DateTime64(3),
  scheduled_at DateTime64(3),
  started_at Nullable(DateTime64(3)),
  ended_at Nullable(DateTime64(3)),
  status LowCardinality(String),
  triggering_event_name String,
  app_name String,
  function_slug String,
  event_ids Array(String),
  sessions Nested(key String, id String),
  is_deferred Bool,
  defer_parent_fn_slug Nullable(String),
  defer_parent_run_ids Array(String),
  trace_id Nullable(String),
  inputs Array(String),
  attributes Map(String, String),
  ingested_at DateTime64(3),
  version UInt64 MATERIALIZED
    multiIf(ended_at IS NOT NULL, 2, started_at IS NOT NULL, 1, 0) * pow(2, 48)
    + toUnixTimestamp64Milli(coalesce(ended_at, started_at, queued_at)),
  is_ended UInt8 MATERIALIZED ended_at IS NOT NULL
)
ENGINE = ReplacingMergeTree(version, is_ended)
PARTITION BY toYearWeek(queued_at)
ORDER BY (toYearWeek(queued_at), account_id, env_id, queued_at, run_id)
TTL coalesce(ended_at, toDateTime64('2099-01-01 00:00:00', 3)) + INTERVAL 30 DAY DELETE WHERE ended_at IS NOT NULL
SETTINGS
  non_replicated_deduplication_window = 1000,
  min_age_to_force_merge_seconds = 3600,
  min_age_to_force_merge_on_partition_only = 0;

GRANT SELECT, INSERT, ALTER DELETE, OPTIMIZE ON open_runs TO inngest;
GRANT SELECT ON open_runs TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS open_runs_mv TO open_runs AS
WITH
  JSONExtract(attributes['_inngest.event.sessions'], 'Nested(key String, id String)') AS s
SELECT
  account_id,
  env_id,
  app_id,
  function_id,
  run_id,
  run_queued_at AS queued_at,
  coalesce(fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.scheduled_at'])), run_queued_at) AS scheduled_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.started_at'])) AS started_at,
  CAST(NULL, 'Nullable(DateTime64(3))') AS ended_at,
  attributes['_inngest.dynamic.status'] AS status,
  attributes['_inngest.event.trigger.name'] AS triggering_event_name,
  app_name,
  function_slug,
  JSONExtract(attributes['_inngest.event.ids'], 'Array(String)') AS event_ids,
  s.key AS `sessions.key`,
  s.id AS `sessions.id`,
  attributes['_inngest.defer.parent_fn_slug'] != '' AS is_deferred,
  nullIf(attributes['_inngest.defer.parent_fn_slug'], '') AS defer_parent_fn_slug,
  JSONExtract(attributes['_inngest.defer.parent_run_ids'], 'Array(String)') AS defer_parent_run_ids,
  trace_id,
  JSONExtractArrayRaw(coalesce(input, '')) AS inputs,
  attributes,
  ingested_at
FROM run_trace_spans
WHERE run_trace_spans.name IN ('executor.run.queued', 'executor.run.started');

-- Slim finished-run marker in open_runs: exists only to win under FINAL
-- with ended_at IS NOT NULL (hiding the run from insights_runs's open arm
-- immediately without copying inputs, output, attributes, or sessions).
CREATE MATERIALIZED VIEW IF NOT EXISTS open_runs_final_mv TO open_runs AS
SELECT
  account_id,
  env_id,
  app_id,
  function_id,
  run_id,
  run_queued_at AS queued_at,
  coalesce(fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.scheduled_at'])), run_queued_at) AS scheduled_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.started_at'])) AS started_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.ended_at'])) AS ended_at,
  attributes['_inngest.dynamic.status'] AS status,
  app_name,
  function_slug,
  trace_id,
  ingested_at
FROM run_trace_spans
WHERE run_trace_spans.name = 'executor.run';

-- Per-attempt finalized step rows (executor.step only). Plain MergeTree so
-- reads never need FINAL.
CREATE TABLE IF NOT EXISTS run_step_attempts (
  account_id UUID,
  env_id UUID,
  run_id String,
  run_queued_at DateTime64(3),
  app_id UUID,
  function_id UUID,
  queued_at DateTime64(3),
  started_at Nullable(DateTime64(3)),
  ended_at Nullable(DateTime64(3)),
  name String,
  type LowCardinality(String),
  hash String,
  id String,
  `index` UInt16,
  attempt UInt8,
  status LowCardinality(String),
  output Nullable(String),
  error Nullable(String),
  attributes Map(String, String),
  ingested_at DateTime64(3),
  INDEX idx_run_queued_at_minmax run_queued_at TYPE minmax GRANULARITY 1,
  INDEX idx_queued_at_minmax queued_at TYPE minmax GRANULARITY 1,
  INDEX idx_started_at_minmax started_at TYPE minmax GRANULARITY 1,
  INDEX idx_ended_at_minmax ended_at TYPE minmax GRANULARITY 1,
  INDEX idx_function_id function_id TYPE bloom_filter(0.01) GRANULARITY 2,
  INDEX idx_app_id app_id TYPE bloom_filter(0.01) GRANULARITY 2
)
ENGINE = MergeTree
PARTITION BY toYearWeek(run_queued_at)
ORDER BY (toYearWeek(run_queued_at), account_id, env_id, run_id, id, `index`, attempt)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON run_step_attempts TO inngest;
GRANT SELECT ON run_step_attempts TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS run_step_attempts_mv TO run_step_attempts AS
WITH
  coalesce(
    nullIf(attributes['_inngest.step.type'], ''),
    attributes['_inngest.step.op']
  ) AS step_type,
  attributes['_inngest.step.userland.id'] AS step_userland_id
SELECT
  account_id,
  env_id,
  run_id,
  run_queued_at,
  app_id,
  function_id,
  coalesce(fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.queued_at'])), start_time) AS queued_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.started_at'])) AS started_at,
  fromUnixTimestamp64Milli(toInt64OrNull(attributes['_inngest.ended_at'])) AS ended_at,
  attributes['_inngest.step.name'] AS name,
  step_type AS type,
  attributes['_inngest.step.id'] AS hash,
  step_userland_id AS id,
  toUInt16OrZero(attributes['_inngest.step.userland.index']) AS `index`,
  toUInt8OrZero(attributes['_inngest.step.attempt']) AS attempt,
  attributes['_inngest.dynamic.status'] AS status,
  output,
  error,
  attributes,
  ingested_at
FROM run_trace_spans
WHERE run_trace_spans.name = 'executor.step'
  AND step_type NOT IN ('', 'StepPlanned')
  AND step_userland_id != '';

-- Extended trace (userland OTel) spans.
CREATE TABLE IF NOT EXISTS run_extended_trace_spans (
  account_id UUID,
  env_id UUID,
  run_id String,
  run_queued_at DateTime64(3),
  app_id UUID,
  function_id UUID,
  step_hash String,
  step_id String,
  step_index UInt16,
  step_attempt UInt8,
  trace_id String,
  span_id String,
  parent_span_id String,
  start_time DateTime64(3),
  end_time DateTime64(3),
  name String,
  kind String,
  scope_name String,
  scope_version String,
  service_name String,
  attributes Map(String, String),
  ingested_at DateTime64(3),
  INDEX idx_run_queued_at_minmax run_queued_at TYPE minmax GRANULARITY 1,
  INDEX idx_start_time_minmax start_time TYPE minmax GRANULARITY 1,
  INDEX idx_end_time_minmax end_time TYPE minmax GRANULARITY 1,
  INDEX idx_function_id function_id TYPE bloom_filter(0.01) GRANULARITY 2,
  INDEX idx_app_id app_id TYPE bloom_filter(0.01) GRANULARITY 2
)
ENGINE = MergeTree
PARTITION BY toYearWeek(run_queued_at)
ORDER BY (toYearWeek(run_queued_at), account_id, env_id, run_id, step_id, step_index, step_attempt, trace_id, span_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON run_extended_trace_spans TO inngest;
GRANT SELECT ON run_extended_trace_spans TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS run_extended_trace_spans_mv TO run_extended_trace_spans AS
SELECT
  account_id,
  env_id,
  run_id,
  run_queued_at,
  app_id,
  function_id,
  attributes['_inngest.step.id'] AS step_hash,
  attributes['_inngest.step.userland.id'] AS step_id,
  toUInt16OrZero(attributes['_inngest.step.userland.index']) AS step_index,
  toUInt8OrZero(attributes['_inngest.step.attempt']) AS step_attempt,
  trace_id,
  span_id,
  coalesce(parent_span_id, '') AS parent_span_id,
  start_time,
  end_time,
  attributes['_inngest.userland.name'] AS name,
  attributes['_inngest.userland.kind'] AS kind,
  attributes['_inngest.userland.scope.name'] AS scope_name,
  attributes['_inngest.userland.scope.version'] AS scope_version,
  attributes['_inngest.userland.service.name'] AS service_name,
  attributes,
  ingested_at
FROM run_trace_spans
WHERE run_trace_spans.name = 'sdk.extended_trace';

-- Event -> run lookup table. Materializes event_ts from the event ULID at
-- insert time so PARTITION BY toYearWeek(event_ts) stays monotonic for query
-- partition pruning. Triggered on executor.run.queued (immediate lookup for
-- in-progress runs) or skipped executor.run (never queued); strictly disjoint,
-- so plain MergeTree avoids FINAL overhead.
CREATE TABLE IF NOT EXISTS event_runs_lookup (
  internal_id String,
  event_ts DateTime64(3) MATERIALIZED ULIDStringToDateTime(internal_id),
  account_id UUID,
  env_id UUID,
  app_id UUID,
  function_id UUID,
  trace_id String,
  run_id String,
  ingested_at DateTime64(3)
)
ENGINE = MergeTree
PARTITION BY toYearWeek(event_ts)
ORDER BY (toYearWeek(event_ts), account_id, env_id, internal_id, run_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON event_runs_lookup TO inngest;
GRANT SELECT ON event_runs_lookup TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS event_runs_lookup_mv TO event_runs_lookup AS
SELECT
  arrayJoin(
    arrayFilter(
      id -> match(id, '^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$'),
      JSONExtract(attributes['_inngest.event.ids'], 'Array(String)')
    )
  ) AS internal_id,
  account_id,
  env_id,
  app_id,
  function_id,
  trace_id,
  run_id,
  ingested_at
FROM run_trace_spans
WHERE (
  run_trace_spans.name = 'executor.run.queued'
  OR (run_trace_spans.name = 'executor.run' AND attributes['_inngest.dynamic.status'] = 'Skipped')
)
  AND mapContains(attributes, '_inngest.event.ids') = 1;

-- Standalone append-only metadata stream. values is String (not JSON) because
-- CH JSON drops null values, and null is meaningful in a metadata payload.
CREATE TABLE IF NOT EXISTS run_metadata (
  account_id UUID,
  env_id UUID,
  app_id UUID,
  function_id UUID,
  app_name String,
  function_slug String,
  run_id String,
  run_queued_at DateTime64(3),
  span_id String,
  scope LowCardinality(String),
  kind LowCardinality(String),
  is_user Bool,
  values String,
  created_at DateTime64(6),
  step_id Nullable(String),
  step_index Nullable(Int32),
  step_attempt Nullable(Int32),
  step_type LowCardinality(Nullable(String)),
  ingested_at DateTime64(3) DEFAULT now64(3)
)
ENGINE = MergeTree
PARTITION BY toYearWeek(run_queued_at)
ORDER BY (toYearWeek(run_queued_at), account_id, env_id, run_id, span_id, created_at)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON run_metadata TO inngest;
GRANT SELECT ON run_metadata TO inngest_readonly;

-- Folded per-span metadata for insights_metadata and AI/Scores dashboards.
-- SimpleAggregateFunction(maxMap, ...) picks the latest emission per kind by
-- Tuple(updated_at, values) order.
CREATE TABLE IF NOT EXISTS metadata (
  account_id UUID,
  env_id UUID,
  run_id String,
  run_queued_at DateTime64(3),
  app_id SimpleAggregateFunction(max, UUID),
  function_id SimpleAggregateFunction(max, UUID),
  app_name SimpleAggregateFunction(max, String),
  function_slug SimpleAggregateFunction(max, String),
  step_id String,
  step_index UInt16,
  step_attempt UInt8,
  span_id String,
  updated_at SimpleAggregateFunction(max, DateTime64(6)),
  level SimpleAggregateFunction(max, LowCardinality(String)),
  step_type SimpleAggregateFunction(max, LowCardinality(String)),
  internal_metadata SimpleAggregateFunction(maxMap, Map(String, Tuple(updated_at DateTime64(6), values String))),
  user_metadata SimpleAggregateFunction(maxMap, Map(String, Tuple(updated_at DateTime64(6), values String))),
  INDEX idx_run_queued_at_minmax run_queued_at TYPE minmax GRANULARITY 1,
  INDEX idx_updated_at_minmax updated_at TYPE minmax GRANULARITY 1,
  INDEX idx_function_id function_id TYPE bloom_filter(0.01) GRANULARITY 2,
  INDEX idx_app_id app_id TYPE bloom_filter(0.01) GRANULARITY 2,
  INDEX idx_internal_metadata_keys mapKeys(internal_metadata) TYPE set(32) GRANULARITY 1
)
ENGINE = AggregatingMergeTree
PARTITION BY toYearWeek(run_queued_at)
ORDER BY (toYearWeek(run_queued_at), account_id, env_id, run_id, step_id, step_index, step_attempt, span_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON metadata TO inngest;
GRANT SELECT ON metadata TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS metadata_mv TO metadata AS
SELECT
  account_id,
  env_id,
  run_id,
  run_queued_at,
  app_id,
  function_id,
  app_name,
  function_slug,
  coalesce(step_id, '') AS step_id,
  toUInt16(greatest(coalesce(step_index, 0), 0)) AS step_index,
  toUInt8(greatest(coalesce(step_attempt, 0), 0)) AS step_attempt,
  if(scope = 'extended_trace', span_id, '') AS span_id,
  created_at AS updated_at,
  multiIf(
    scope = 'run', 'run',
    scope IN ('step', 'step_attempt'), 'step',
    scope = 'extended_trace', 'extended_trace',
    ''
  ) AS level,
  coalesce(step_type, '') AS step_type,
  if(
    is_user = false,
    map(kind, (created_at, values)),
    map()
  )::Map(String, Tuple(updated_at DateTime64(6), values String)) AS internal_metadata,
  if(
    is_user = true,
    map(kind, (created_at, values)),
    map()
  )::Map(String, Tuple(updated_at DateTime64(6), values String)) AS user_metadata
FROM run_metadata
WHERE scope IN ('run', 'step', 'step_attempt', 'extended_trace');

-- Parameterized Insights views (metadata lives on insights_metadata).
-- Defined with SQL SECURITY DEFINER so inngest_insights only needs SELECT on
-- the parameterized views and cannot read raw underlying tables directly.

CREATE OR REPLACE VIEW insights_runs DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT * FROM (
  SELECT
    run_id AS id,
    app_id,
    function_id,
    queued_at,
    scheduled_at,
    started_at,
    ended_at,
    triggering_event_name,
    app_name,
    function_slug,
    status,
    inputs,
    output,
    error,
    attributes,
    event_ids,
    is_deferred,
    defer_parent_fn_slug,
    defer_parent_run_ids,
    trace_id,
    sessions.key AS `sessions.key`,
    sessions.id AS `sessions.id`
  FROM runs
  WHERE account_id = {account_id:String}
    AND env_id = {env_id:String}
    AND toYearWeek(queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
    AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String}
  ORDER BY isNull(ended_at) ASC, ingested_at DESC
  LIMIT 1 BY run_id
)
UNION ALL
SELECT
  run_id AS id,
  app_id,
  function_id,
  queued_at,
  scheduled_at,
  started_at,
  ended_at,
  triggering_event_name,
  app_name,
  function_slug,
  status,
  inputs,
  CAST(NULL, 'Nullable(String)') AS output,
  CAST(NULL, 'Nullable(String)') AS error,
  attributes,
  event_ids,
  is_deferred,
  defer_parent_fn_slug,
  defer_parent_run_ids,
  trace_id,
  sessions.key AS `sessions.key`,
  sessions.id AS `sessions.id`
FROM open_runs FINAL
WHERE account_id = {account_id:String}
  AND env_id = {env_id:String}
  AND toYearWeek(queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
  AND queued_at BETWEEN fromUnixTimestamp64Milli({history_lower_bound:Int64}) AND fromUnixTimestamp64Milli({history_upper_bound:Int64})
  AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String}
  AND ended_at IS NULL
  AND run_id NOT IN (
    SELECT run_id
    FROM runs
    WHERE account_id = {account_id:String}
      AND env_id = {env_id:String}
      AND toYearWeek(queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
      AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String}
  );

GRANT SELECT ON insights_runs TO inngest;
GRANT SELECT ON insights_runs TO inngest_readonly;
GRANT SELECT ON insights_runs TO inngest_insights;

CREATE OR REPLACE VIEW insights_step_attempts DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
  run_id,
  run_queued_at,
  app_id,
  function_id,
  queued_at,
  started_at,
  ended_at,
  name,
  type,
  id,
  `index` AS loop_index,
  attempt,
  status,
  output,
  error,
  attributes
FROM run_step_attempts
WHERE account_id = {account_id:String}
  AND env_id = {env_id:String}
  AND toYearWeek(run_queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
  AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String};

GRANT SELECT ON insights_step_attempts TO inngest;
GRANT SELECT ON insights_step_attempts TO inngest_readonly;
GRANT SELECT ON insights_step_attempts TO inngest_insights;

CREATE OR REPLACE VIEW insights_steps DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
  run_id,
  run_queued_at,
  app_id,
  function_id,
  queued_at,
  started_at,
  ended_at,
  name,
  type,
  id,
  `index` AS loop_index,
  attempt,
  status,
  output,
  error,
  attributes
FROM run_step_attempts
WHERE account_id = {account_id:String}
  AND env_id = {env_id:String}
  AND toYearWeek(run_queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
  AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String}
ORDER BY attempt DESC, ingested_at DESC
LIMIT 1 BY run_id, id, loop_index;

GRANT SELECT ON insights_steps TO inngest;
GRANT SELECT ON insights_steps TO inngest_readonly;
GRANT SELECT ON insights_steps TO inngest_insights;

CREATE OR REPLACE VIEW insights_extended_trace_spans DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
  run_id,
  run_queued_at,
  app_id,
  function_id,
  step_id,
  step_index,
  step_attempt,
  trace_id,
  span_id,
  parent_span_id,
  start_time,
  end_time,
  name,
  kind,
  scope_name,
  scope_version,
  service_name,
  attributes
FROM run_extended_trace_spans
WHERE account_id = {account_id:String}
  AND env_id = {env_id:String}
  AND toYearWeek(run_queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
  AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String};

GRANT SELECT ON insights_extended_trace_spans TO inngest;
GRANT SELECT ON insights_extended_trace_spans TO inngest_readonly;
GRANT SELECT ON insights_extended_trace_spans TO inngest_insights;

CREATE OR REPLACE VIEW insights_metadata DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
  run_id,
  run_queued_at,
  updated_at,
  app_id,
  function_id,
  app_name,
  function_slug,
  step_id,
  step_index,
  step_attempt,
  span_id,
  level,
  step_type,
  mapKeys(internal_metadata) AS inngest_keys,
  CAST(
    mapApply(
      (k, v) -> (k, tuple(v.updated_at, JSONExtract(v.values, 'Map(String, Dynamic)'))),
      internal_metadata
    ),
    'Map(String, Tuple(updated_at DateTime64(6), values Map(String, Dynamic)))'
  ) AS inngest,
  CAST(
    mapApply(
      (k, v) -> (k, tuple(v.updated_at, JSONExtract(v.values, 'Map(String, Dynamic)'))),
      user_metadata
    ),
    'Map(String, Tuple(updated_at DateTime64(6), values Map(String, Dynamic)))'
  ) AS metadata
FROM metadata FINAL
WHERE account_id = {account_id:String}
  AND env_id = {env_id:String}
  AND toYearWeek(run_queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli({history_lower_bound:Int64})) AND toYearWeek(fromUnixTimestamp64Milli({history_upper_bound:Int64}))
  AND run_id BETWEEN {history_lower_bound_run_id:String} AND {history_upper_bound_run_id:String};

GRANT SELECT ON insights_metadata TO inngest;
GRANT SELECT ON insights_metadata TO inngest_readonly;
GRANT SELECT ON insights_metadata TO inngest_insights;

-- Events schema (reuses Cloud's events table, lookup table/MV, and insights_events view).
CREATE TABLE IF NOT EXISTS events (
       internal_id String COMMENT 'ULID used internally',
       account_id UUID COMMENT 'The account ID associated with this event',
       workspace_id UUID COMMENT 'The workspace ID associated with this event',
       ingest_source String,
       ingest_source_id String,
       received_at Int64 COMMENT 'The timestamp when the event was received',
       event_id String COMMENT 'The "id" field of the event',
       event_name String COMMENT 'The "name" field of the event',
       event_data String COMMENT 'The "data" field of the event, JSON data serialized as string',
       event_user_encrypted String COMMENT 'The encrypted "user" field of the event',
       event_v String COMMENT 'The "v" field of the event',
       event_ts Int64 COMMENT 'The "ts" field of the event',
       metadata String COMMENT 'JSON metadata serialized as string',

       -- Materialized columns
       timestamp DateTime64(3) MATERIALIZED fromUnixTimestamp64Milli(received_at) COMMENT 'The timestamp when the event was received',
       scheduled_at DateTime64(3) MATERIALIZED fromUnixTimestamp64Milli(event_ts) COMMENT 'The timestamp for the event to trigger a run',

       -- skip indices for out of primary key filtering
       INDEX idx_received_at received_at TYPE minmax GRANULARITY 1,
       INDEX idx_event_ts event_ts TYPE minmax GRANULARITY 1
)
ENGINE = ReplacingMergeTree
PARTITION BY toYearWeek(fromUnixTimestamp64Milli(received_at))
ORDER BY (account_id, workspace_id, event_name, internal_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON events TO inngest;
GRANT SELECT ON events TO inngest_readonly;

CREATE TABLE IF NOT EXISTS events_lookup (
       internal_id String COMMENT 'ULID used internally',
       account_id UUID COMMENT 'The account ID associated with this event',
       workspace_id UUID COMMENT 'The workspace ID associated with this event'
)
ENGINE = ReplacingMergeTree
PARTITION BY toYearWeek(ULIDStringToDateTime(internal_id))
ORDER BY (internal_id)
SETTINGS non_replicated_deduplication_window = 1000;

GRANT SELECT, INSERT ON events_lookup TO inngest;
GRANT SELECT ON events_lookup TO inngest_readonly;

CREATE MATERIALIZED VIEW IF NOT EXISTS events_lookup_mv TO events_lookup AS
SELECT
  internal_id,
  account_id,
  workspace_id
FROM events
WHERE match(internal_id, '^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$');

CREATE OR REPLACE VIEW insights_events DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    event_id AS id,
    event_name AS name,
    event_data AS data,
    event_v AS v,
    event_ts AS ts,
    scheduled_at AS ts_dt,
    received_at,
    timestamp AS received_at_dt
FROM events
WHERE account_id = {account_id:String}
  AND workspace_id = {env_id:String}
  AND received_at BETWEEN {history_lower_bound:Int64} AND {history_upper_bound:Int64};

GRANT SELECT ON insights_events TO inngest;
GRANT SELECT ON insights_events TO inngest_readonly;
GRANT SELECT ON insights_events TO inngest_insights;

-- +goose Down
DROP VIEW IF EXISTS insights_events;
DROP TABLE IF EXISTS events_lookup_mv;
DROP TABLE IF EXISTS events_lookup;
DROP TABLE IF EXISTS events;
DROP VIEW IF EXISTS insights_metadata;
DROP VIEW IF EXISTS insights_extended_trace_spans;
DROP VIEW IF EXISTS insights_steps;
DROP VIEW IF EXISTS insights_step_attempts;
DROP VIEW IF EXISTS insights_runs;
DROP TABLE IF EXISTS metadata_mv;
DROP TABLE IF EXISTS metadata;
DROP TABLE IF EXISTS run_metadata;
DROP TABLE IF EXISTS event_runs_lookup_mv;
DROP TABLE IF EXISTS event_runs_lookup;
DROP TABLE IF EXISTS run_extended_trace_spans_mv;
DROP TABLE IF EXISTS run_extended_trace_spans;
DROP TABLE IF EXISTS run_step_attempts_mv;
DROP TABLE IF EXISTS run_step_attempts;
DROP TABLE IF EXISTS open_runs_final_mv;
DROP TABLE IF EXISTS open_runs_mv;
DROP TABLE IF EXISTS open_runs;
DROP TABLE IF EXISTS runs_mv;
DROP TABLE IF EXISTS runs;
DROP TABLE IF EXISTS run_trace_spans;
