package insights

import (
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
)

// Position identifies a point in a SQL query string.
// Offset is a 0-based byte offset; Line and Column are 1-based.
type Position struct {
	Offset int
	Line   int
	Column int
}

// ColumnType is the API-facing type bucket for one result or schema column.
type ColumnType int

const (
	ColumnTypeString ColumnType = iota
	ColumnTypeNumber
	ColumnTypeBoolean
	ColumnTypeDatetime
	ColumnTypeJSON
	ColumnTypeUnknown
)

// String returns the canonical uppercase type label shared by GQL, REST,
// DESCRIBE, and static schema dumps.
func (t ColumnType) String() string {
	switch t {
	case ColumnTypeString:
		return "STRING"
	case ColumnTypeNumber:
		return "NUMBER"
	case ColumnTypeBoolean:
		return "BOOLEAN"
	case ColumnTypeDatetime:
		return "DATETIME"
	case ColumnTypeJSON:
		return "JSON"
	default:
		return "UNKNOWN"
	}
}

// ColumnHint identifies a result column or JSON sub-path as a specific kind of
// Inngest identifier so the UI can linkify or enrich cells.
type ColumnHint int

// HintKind is an alias for ColumnHint for callers referencing it by either name.
type HintKind = ColumnHint

const (
	HintNone ColumnHint = iota
	HintAppID
	HintFunctionID
	HintRunID
	HintEventID
	HintSession
)

// String returns the canonical uppercase hint label, or "" for HintNone.
func (h ColumnHint) String() string {
	switch h {
	case HintAppID:
		return "APP_ID"
	case HintFunctionID:
		return "FUNCTION_ID"
	case HintRunID:
		return "RUN_ID"
	case HintEventID:
		return "EVENT_ID"
	case HintSession:
		return "SESSION"
	default:
		return ""
	}
}

// PathSegment is one step of a path into a JSON/composite value: either a
// literal object key (Wildcard == false) or an array element wildcard
// (Wildcard == true).
type PathSegment struct {
	Key      string
	Wildcard bool
}

func seg(key string) PathSegment { return PathSegment{Key: key} }

var wc = PathSegment{Wildcard: true}

// PathHint pairs one path (root-to-leaf; nil/empty for the column's own whole
// value) with the ColumnHint the value found there carries.
type PathHint struct {
	Path []PathSegment
	Hint ColumnHint
}

func hint(h ColumnHint, path ...PathSegment) PathHint {
	return PathHint{Path: path, Hint: h}
}

func rootHint(h ColumnHint) []PathHint {
	if h == HintNone {
		return nil
	}
	return []PathHint{{Hint: h}}
}

func rootHintOf(pathHints []PathHint) ColumnHint {
	for _, ph := range pathHints {
		if len(ph.Path) == 0 {
			return ph.Hint
		}
	}
	return HintNone
}

// Column is one column of an executed insights query's result set.
type Column struct {
	Name      string
	Type      ColumnType
	PathHints []PathHint
}

// Hint returns c's whole-column hint (its empty-Path PathHints entry), or
// HintNone if it has none.
func (c Column) Hint() ColumnHint {
	return rootHintOf(c.PathHints)
}

// Result is Execute's output: the executed query's columns and every row, with
// each cell normalized to a JSON-friendly Go value.
type Result struct {
	Columns []Column
	Rows    [][]any
}

// DiagnosticSeverity indicates the severity of a query diagnostic.
type DiagnosticSeverity int

const (
	DiagnosticInfo DiagnosticSeverity = iota
	DiagnosticWarning
	DiagnosticError
)

// Diagnostic is a position-aware note or error attached to a query.
type Diagnostic struct {
	Start    Position
	End      Position
	Severity DiagnosticSeverity
	Code     string
	Message  string
}

// maxSafeInteger is Number.MAX_SAFE_INTEGER (2^53 - 1): the largest integer
// that IEEE-754 double-precision JSON consumers round-trip exactly.
const maxSafeInteger = 1<<53 - 1

// JSONSafeValue converts one result cell into a value every JSON encoder
// accepts and every JS/protobuf JSON consumer reads back accurately:
//
//   - NaN / +Inf / -Inf become "NaN", "Infinity", "-Infinity".
//   - Integers outside ±(2^53 - 1) become decimal strings.
//   - uuid.UUID becomes its canonical string form.
//   - chcol.Variant / chcol.Dynamic and chcol.JSON are unwrapped recursively.
//   - Slices, arrays, and maps are converted recursively with stringified keys.
func JSONSafeValue(v any) any {
	switch x := v.(type) {
	case nil, string, bool, time.Time:
		return v
	case uuid.UUID:
		return x.String()
	case *uuid.UUID:
		if x == nil {
			return nil
		}
		return x.String()
	case chcol.Variant:
		if x.Nil() {
			return nil
		}
		return JSONSafeValue(x.Any())
	case *chcol.Variant:
		if x == nil || x.Nil() {
			return nil
		}
		return JSONSafeValue(x.Any())
	case chcol.JSON:
		return JSONSafeValue(x.NestedMap())
	case *chcol.JSON:
		if x == nil {
			return nil
		}
		return JSONSafeValue(x.NestedMap())
	case float64:
		return safeFloat(x)
	case float32:
		return safeFloat(float64(x))
	case int:
		return safeInt(int64(x))
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return safeInt(x)
	case uint:
		return safeUint(uint64(x))
	case uint8:
		return uint64(x)
	case uint16:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint64:
		return safeUint(x)
	case *big.Int:
		if x == nil {
			return nil
		}
		if x.IsInt64() {
			return safeInt(x.Int64())
		}
		return x.String()
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = JSONSafeValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = JSONSafeValue(e)
		}
		return out
	}

	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		return JSONSafeValue(rv.Elem().Interface())
	}

	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return v
		}
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = JSONSafeValue(rv.Index(i).Interface())
		}
		return out
	case reflect.Map:
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			out[fmt.Sprint(iter.Key().Interface())] = JSONSafeValue(iter.Value().Interface())
		}
		return out
	}
	return v
}

// JSONSafeRows applies JSONSafeValue to every cell of rows, returning a new
// slice without mutating the input.
func JSONSafeRows(rows [][]any) [][]any {
	out := make([][]any, len(rows))
	for i, row := range rows {
		r := make([]any, len(row))
		for j, v := range row {
			r[j] = JSONSafeValue(v)
		}
		out[i] = r
	}
	return out
}

func safeFloat(f float64) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return f
}

func safeInt(n int64) any {
	if n > maxSafeInteger || n < -maxSafeInteger {
		return strconv.FormatInt(n, 10)
	}
	return n
}

func safeUint(n uint64) any {
	if n > maxSafeInteger {
		return strconv.FormatUint(n, 10)
	}
	return n
}
