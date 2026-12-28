package tracing

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const (
	attrAppName      = "_inngest.app.name"
	attrFunctionSlug = "_inngest.function.slug"
)

// AttributesToMap converts a span's JSON object attributes into a ClickHouse
// Map(String, String): plain JSON strings are unquoted, null entries are
// skipped, and non-string values (arrays, numbers, booleans, objects) are
// compacted JSON strings so ClickHouse materialized views can JSONExtract them.
//
// When appName or functionSlug are non-empty, _inngest.app.name and
// _inngest.function.slug are ensured in the returned map so run_trace_spans
// materializes app_name and function_slug reliably.
func AttributesToMap(raw json.RawMessage, appName, functionSlug string) (map[string]string, error) {
	trimmed := bytes.TrimSpace(raw)

	var out map[string]string
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		out = make(map[string]string, 2)
	} else {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return nil, err
		}
		out = make(map[string]string, len(m)+2)
		var buf bytes.Buffer
		for k, v := range m {
			val := bytes.TrimSpace(v)
			if len(val) == 0 || bytes.Equal(val, []byte("null")) {
				continue
			}
			if val[0] == '"' {
				var s string
				if err := json.Unmarshal(val, &s); err != nil {
					return nil, fmt.Errorf("attribute %q: %w", k, err)
				}
				out[k] = s
				continue
			}
			buf.Reset()
			if err := json.Compact(&buf, val); err != nil {
				return nil, fmt.Errorf("attribute %q: %w", k, err)
			}
			out[k] = buf.String()
		}
	}

	if appName != "" && out[attrAppName] == "" {
		out[attrAppName] = appName
	}
	if functionSlug != "" && out[attrFunctionSlug] == "" {
		out[attrFunctionSlug] = functionSlug
	}
	return out, nil
}

// NullableJSONString converts a raw JSON payload (input, output, or error) into
// a *string suitable for ClickHouse Nullable(String) columns. Nil, empty, or
// whitespace-only payloads return nil; any other payload (including explicit
// JSON "null", such as a step returning undefined via {"data":null}) is stored
// verbatim (trimmed) without re-encoding so writes stay fast and dotted keys or
// arbitrary payloads pass through untouched.
func NullableJSONString(raw json.RawMessage) *string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	s := string(trimmed)
	return &s
}
