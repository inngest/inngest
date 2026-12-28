package query

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/oklog/ulid/v2"
)

// stringSliceAttrKeys lists the meta.Attrs keys whose serializer is
// StringSliceAttr. ClickHouse stores run_trace_spans.attributes as
// Map(String, String) with non-string values compacted as JSON strings,
// whereas StringSliceAttr.DeserializeValue expects []string / []any (while
// JsonAttr expects the raw JSON string). Decoding only these keys keeps both
// StringSliceAttr and JsonAttr working under meta.ExtractTypedValues.
var stringSliceAttrKeys = map[string]struct{}{
	meta.Attrs.EventIDs.Key():          {},
	meta.Attrs.DeferParentRunIDs.Key(): {},
	meta.Attrs.TickSources.Key():       {},
}

// attributesMapToAny converts a ClickHouse Map(String, String) span attributes
// map into map[string]any suitable for cqrs.ApplyExtractedSpanAttributes.
func attributesMapToAny(raw map[string]string) map[string]any {
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		if _, isSlice := stringSliceAttrKeys[k]; isSlice {
			var slice []string
			if err := json.Unmarshal([]byte(v), &slice); err == nil {
				out[k] = slice
				continue
			}
		}
		out[k] = v
	}
	return out
}

func nullableTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func nullableString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nullableJSONBytes(s *string) []byte {
	if s == nil {
		return nil
	}
	return []byte(*s)
}

func parseULID(s, col string) (ulid.ULID, error) {
	id, err := ulid.Parse(s)
	if err != nil {
		return ulid.ULID{}, fmt.Errorf("chquery: parsing column %q as ULID: %w", col, err)
	}
	return id, nil
}

// nullableUUIDFromString parses an optional UUID string column (such as
// events.ingest_source_id) where "" means nil.
func nullableUUIDFromString(s, col string) (*uuid.UUID, error) {
	if s == "" {
		return nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("chquery: parsing column %q as UUID: %w", col, err)
	}
	return &id, nil
}

// parseJSONObject decodes a JSON string column that must hold an object or
// empty/null. Empty string and JSON null map to an empty map; any other
// non-object JSON shape (e.g. an array) is returned as an error.
func parseJSONObject(raw, col string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, fmt.Errorf("chquery: decoding column %q: %w", col, err)
	}
	if decoded == nil {
		return map[string]any{}, nil
	}
	m, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("chquery: expected object for column %q, got %T (%v)", col, decoded, decoded)
	}
	return m, nil
}

// parseRawJSONObject decodes a JSON object string while preserving each value's
// raw JSON bytes (keeping numbers and nulls intact).
func parseRawJSONObject(raw, col string) (map[string]json.RawMessage, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return map[string]json.RawMessage{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil, fmt.Errorf("chquery: expected object for column %q: %w", col, err)
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// scanCount scans a single UInt64 count() result row into int64.
func scanCount(ctx context.Context, conn chdriver.Conn, query string, args ...any) (int64, error) {
	var n uint64
	if err := conn.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("chquery: scanning count: %w", err)
	}
	if n > math.MaxInt64 {
		return 0, fmt.Errorf("chquery: count %d overflows int64", n)
	}
	return int64(n), nil
}

// ulidTimeBounds computes the inclusive min and max Unix millisecond timestamps
// across a non-empty slice of ULIDs. ok is false if any ULID has a zero time.
func ulidTimeBounds(ids []ulid.ULID) (minMs, maxMs int64, ok bool) {
	if len(ids) == 0 {
		return 0, 0, false
	}
	for i, id := range ids {
		t := id.Time()
		if t == 0 {
			return 0, 0, false
		}
		ms := int64(t)
		if i == 0 {
			minMs, maxMs = ms, ms
			continue
		}
		if ms < minMs {
			minMs = ms
		}
		if ms > maxMs {
			maxMs = ms
		}
	}
	return minMs, maxMs, true
}

// makePlaceholders returns a comma-separated list of n "?" placeholders.
func makePlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(n*3 - 2)
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('?')
	}
	return b.String()
}
