package dashboards

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
)

// asString extracts a string from a scanned ClickHouse column value.
func asString(v any, col string) (string, error) {
	switch s := v.(type) {
	case string:
		return s, nil
	case *string:
		if s != nil {
			return *s, nil
		}
	}
	return "", fmt.Errorf("expected string for column %q, got %T (%v)", col, v, v)
}

// asNullableString returns "" (not an error) for a SQL NULL column.
func asNullableString(v any) (string, error) {
	if v == nil {
		return "", nil
	}
	switch s := v.(type) {
	case string:
		return s, nil
	case *string:
		if s == nil {
			return "", nil
		}
		return *s, nil
	default:
		return "", fmt.Errorf("expected string, got %T (%v)", v, v)
	}
}

// asUUID extracts a uuid.UUID from a scanned ClickHouse column value.
// Top-level UUID columns decode natively as uuid.UUID in clickhouse-go/v2,
// while stringified UUIDs (e.g. toString(app_id) inside a tuple) decode as
// string.
func asUUID(v any, col string) (uuid.UUID, error) {
	switch id := v.(type) {
	case uuid.UUID:
		return id, nil
	case *uuid.UUID:
		if id != nil {
			return *id, nil
		}
	case string:
		parsed, err := uuid.Parse(id)
		if err != nil {
			return uuid.UUID{}, fmt.Errorf("parsing column %q as UUID: %w", col, err)
		}
		return parsed, nil
	case *string:
		if id != nil {
			parsed, err := uuid.Parse(*id)
			if err != nil {
				return uuid.UUID{}, fmt.Errorf("parsing column %q as UUID: %w", col, err)
			}
			return parsed, nil
		}
	case []byte:
		if len(id) == 16 {
			parsed, err := uuid.FromBytes(id)
			if err != nil {
				return uuid.UUID{}, fmt.Errorf("parsing column %q as UUID: %w", col, err)
			}
			return parsed, nil
		}
		parsed, err := uuid.ParseBytes(id)
		if err != nil {
			return uuid.UUID{}, fmt.Errorf("parsing column %q as UUID: %w", col, err)
		}
		return parsed, nil
	}
	return uuid.UUID{}, fmt.Errorf("expected UUID for column %q, got %T (%v)", col, v, v)
}

// asTime extracts a time.Time from a scanned ClickHouse DateTime/DateTime64
// column value.
func asTime(v any, col string) (time.Time, error) {
	switch ts := v.(type) {
	case time.Time:
		return ts, nil
	case *time.Time:
		if ts != nil {
			return *ts, nil
		}
	}
	return time.Time{}, fmt.Errorf("expected time.Time for column %q, got %T (%v)", col, v, v)
}

// asNullableTime returns the zero time.Time (not an error) for a SQL NULL
// column — matching cqrs.TraceRun's convention that a zero StartedAt/EndedAt
// means "not yet set".
func asNullableTime(v any) (time.Time, error) {
	if v == nil {
		return time.Time{}, nil
	}
	switch ts := v.(type) {
	case time.Time:
		return ts, nil
	case *time.Time:
		if ts == nil {
			return time.Time{}, nil
		}
		return *ts, nil
	default:
		return time.Time{}, fmt.Errorf("expected time.Time, got %T (%v)", v, v)
	}
}

// asInt64 converts a scanned ClickHouse count()/countIf() integer column
// (typically UInt64) to int64.
func asInt64(v any, col string) (int64, error) {
	switch n := v.(type) {
	case uint64:
		if n > math.MaxInt64 {
			return 0, fmt.Errorf("column %q value %d overflows int64", col, n)
		}
		return int64(n), nil
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case uint:
		if uint64(n) > math.MaxInt64 {
			return 0, fmt.Errorf("column %q value %d overflows int64", col, n)
		}
		return int64(n), nil
	case int32:
		return int64(n), nil
	case uint32:
		return int64(n), nil
	case int16:
		return int64(n), nil
	case uint16:
		return int64(n), nil
	case int8:
		return int64(n), nil
	case uint8:
		return int64(n), nil
	default:
		return 0, fmt.Errorf("expected integer for column %q, got %T (%v)", col, v, v)
	}
}

// asFunctionRefs decodes ClickHouse's
// `groupUniqArray((function_slug, toString(app_id), app_name))` column.
// clickhouse-go/v2 scans an unnamed Array(Tuple(String, String, String)) as
// [][]any (each inner slice having [function_slug, app_id, app_name]). Named
// tuples ([]map[string]any), [][]string, and []any wrappers are also accepted
// for resilience.
func asFunctionRefs(v any) ([]FunctionRef, error) {
	if v == nil {
		return nil, nil
	}

	switch items := v.(type) {
	case [][]any:
		out := make([]FunctionRef, len(items))
		for i, tup := range items {
			ref, err := parseFunctionTuple(tup, i)
			if err != nil {
				return nil, err
			}
			out[i] = ref
		}
		return out, nil
	case [][]string:
		out := make([]FunctionRef, len(items))
		for i, tup := range items {
			if len(tup) != 3 {
				return nil, fmt.Errorf("expected 3-element tuple for functions[%d], got %d", i, len(tup))
			}
			appID, err := asUUID(tup[1], "functions[].app_id")
			if err != nil {
				return nil, err
			}
			out[i] = FunctionRef{Slug: tup[0], AppID: appID, AppName: tup[2]}
		}
		return out, nil
	case []map[string]any:
		out := make([]FunctionRef, len(items))
		for i, m := range items {
			ref, err := parseFunctionMap(m)
			if err != nil {
				return nil, err
			}
			out[i] = ref
		}
		return out, nil
	case []any:
		out := make([]FunctionRef, len(items))
		for i, item := range items {
			switch entry := item.(type) {
			case []any:
				ref, err := parseFunctionTuple(entry, i)
				if err != nil {
					return nil, err
				}
				out[i] = ref
			case []string:
				if len(entry) != 3 {
					return nil, fmt.Errorf("expected 3-element tuple for functions[%d], got %d", i, len(entry))
				}
				appID, err := asUUID(entry[1], "functions[].app_id")
				if err != nil {
					return nil, err
				}
				out[i] = FunctionRef{Slug: entry[0], AppID: appID, AppName: entry[2]}
			case map[string]any:
				ref, err := parseFunctionMap(entry)
				if err != nil {
					return nil, err
				}
				out[i] = ref
			default:
				return nil, fmt.Errorf("expected tuple or map for functions[%d], got %T (%v)", i, item, item)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected list for column %q, got %T (%v)", "functions", v, v)
	}
}

func parseFunctionTuple(tup []any, idx int) (FunctionRef, error) {
	if len(tup) != 3 {
		return FunctionRef{}, fmt.Errorf("expected 3-element tuple for functions[%d], got %d", idx, len(tup))
	}
	slug, err := asString(tup[0], "functions[].function_slug")
	if err != nil {
		return FunctionRef{}, err
	}
	appID, err := asUUID(tup[1], "functions[].app_id")
	if err != nil {
		return FunctionRef{}, err
	}
	appName, err := asString(tup[2], "functions[].app_name")
	if err != nil {
		return FunctionRef{}, err
	}
	return FunctionRef{Slug: slug, AppID: appID, AppName: appName}, nil
}

func parseFunctionMap(m map[string]any) (FunctionRef, error) {
	slug, err := asString(m["function_slug"], "functions[].function_slug")
	if err != nil {
		return FunctionRef{}, err
	}
	appID, err := asUUID(m["app_id"], "functions[].app_id")
	if err != nil {
		return FunctionRef{}, err
	}
	appName, err := asString(m["app_name"], "functions[].app_name")
	if err != nil {
		return FunctionRef{}, err
	}
	return FunctionRef{Slug: slug, AppID: appID, AppName: appName}, nil
}

// asStrings decodes a ClickHouse Array(String) column ([]string or []any),
// returning nil for SQL NULL or an empty slice.
func asStrings(v any, col string) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	switch items := v.(type) {
	case []string:
		if len(items) == 0 {
			return nil, nil
		}
		return items, nil
	case []any:
		if len(items) == 0 {
			return nil, nil
		}
		out := make([]string, len(items))
		for i, item := range items {
			s, err := asString(item, fmt.Sprintf("%s[%d]", col, i))
			if err != nil {
				return nil, err
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string array for column %q, got %T (%v)", col, v, v)
	}
}

func asFloat64(v any, col string) (float64, error) {
	switch n := v.(type) {
	case float64:
		return n, nil
	case *float64:
		if n != nil {
			return *n, nil
		}
	case float32:
		return float64(n), nil
	case *float32:
		if n != nil {
			return float64(*n), nil
		}
	default:
		i, err := asInt64(v, col)
		if err != nil {
			return 0, fmt.Errorf("expected float for column %q, got %T (%v)", col, v, v)
		}
		return float64(i), nil
	}
	return 0, fmt.Errorf("expected float for column %q, got %T (%v)", col, v, v)
}

// asUint64 converts a non-negative integer column value to uint64.
func asUint64(v any, col string) (uint64, error) {
	if u, ok := v.(uint64); ok {
		return u, nil
	}
	n, err := asInt64(v, col)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("expected non-negative integer for column %q, got %d", col, n)
	}
	return uint64(n), nil
}

// asNullableFloat64 converts a scanned Float64/numeric column value to
// *float64, returning nil for SQL NULL.
func asNullableFloat64(v any, col string) (*float64, error) {
	if v == nil {
		return nil, nil
	}
	if p, ok := v.(*float64); ok && p == nil {
		return nil, nil
	}
	if p, ok := v.(*float32); ok && p == nil {
		return nil, nil
	}
	f, err := asFloat64(v, col)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// asWeights decodes variant weights selected as raw JSON object text (variant
// -> weight), ignoring non-numeric/non-finite entries and sorting by variant so
// the order is stable.
func asWeights(v any) ([]ExperimentWeight, error) {
	s, err := asNullableString(v)
	if err != nil || s == "" || s == "null" {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("parsing variant weights: %w", err)
	}
	out := make([]ExperimentWeight, 0, len(raw))
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		if w, ok := raw[k].(float64); ok && !math.IsNaN(w) && !math.IsInf(w, 0) {
			out = append(out, ExperimentWeight{Variant: k, Weight: w})
		}
	}
	return out, nil
}

// asMetrics decodes ClickHouse's Array(Tuple(String, Float64, Float64, Float64))
// variant metrics column (key, avg, min, max), returning an empty non-nil slice
// when a variant has no scores.
func asMetrics(v any) ([]ExperimentMetric, error) {
	out := []ExperimentMetric{}
	if v == nil {
		return out, nil
	}
	switch items := v.(type) {
	case [][]any:
		out = make([]ExperimentMetric, 0, len(items))
		for i, tup := range items {
			m, err := parseMetricTuple(tup, i)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, nil
	case []any:
		out = make([]ExperimentMetric, 0, len(items))
		for i, item := range items {
			tup, ok := item.([]any)
			if !ok {
				return nil, fmt.Errorf("expected tuple for metrics[%d], got %T (%v)", i, item, item)
			}
			m, err := parseMetricTuple(tup, i)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected tuple array for column %q, got %T (%v)", "metrics", v, v)
	}
}

func parseMetricTuple(tup []any, idx int) (ExperimentMetric, error) {
	if len(tup) != 4 {
		return ExperimentMetric{}, fmt.Errorf("expected 4-element tuple for metrics[%d], got %d", idx, len(tup))
	}
	key, err := asString(tup[0], "metrics[].key")
	if err != nil {
		return ExperimentMetric{}, err
	}
	avg, err := asFloat64(tup[1], "metrics[].avg")
	if err != nil {
		return ExperimentMetric{}, err
	}
	minV, err := asFloat64(tup[2], "metrics[].min")
	if err != nil {
		return ExperimentMetric{}, err
	}
	maxV, err := asFloat64(tup[3], "metrics[].max")
	if err != nil {
		return ExperimentMetric{}, err
	}
	return ExperimentMetric{Key: key, Avg: avg, Min: minV, Max: maxV}, nil
}
