package insights

import (
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

// Execution resource limits. Declared as vars so tests can shrink them.
var (
	executeTimeout       = 30 * time.Second
	maxResultBytes int64 = 32 << 20
	maxMemoryUsage int64 = 512 << 20
	maxResultRows  int64 = 10_000
	maxRowsToRead  int64 = 10_000_000
	maxBytesToRead int64 = 1 << 30
	cancelTimeout        = 5 * time.Second
)

var (
	errExecuteTimeout = errors.New("insights: execute timeout")
	errResultTooLarge = errors.New("insights: result too large")
)

// queryParamStringEscaper escapes raw Go strings for ClickHouse's
// deserializeTextEscaped (TSV-escaped) query parameter parser. Unlike
// clickhouse.Named, clickhouse.WithParameters passes parameter values through
// untouched to the wire encoder, so backslashes and control characters must be
// escaped here to round-trip faithfully.
var queryParamStringEscaper = strings.NewReplacer(
	`\`, `\\`,
	"\t", `\t`,
	"\n", `\n`,
	"\r", `\r`,
	"\x00", `\0`,
)

func escapeQueryParameters(params clickhouse.Parameters) clickhouse.Parameters {
	if len(params) == 0 {
		return nil
	}
	out := make(clickhouse.Parameters, len(params))
	for k, v := range params {
		out[k] = queryParamStringEscaper.Replace(v)
	}
	return out
}

func hitExecuteTimeout(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errExecuteTimeout)
}

func formatLimitError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, errResultTooLarge):
		return fmt.Errorf("query result exceeds the %d MiB limit; select fewer columns or rows: %w", maxResultBytes>>20, err)
	case hitExecuteTimeout(ctx):
		return fmt.Errorf("query exceeded the %s time limit: %w", executeTimeout, err)
	}
	return err
}

// Execute runs a transpiled Insights query against conn with per-query
// timeout, ClickHouse server-side safety settings, tenant/bounds parameters,
// and result byte caps. If the query times out or the caller cancels ctx,
// cancelFn (when non-nil) is invoked asynchronously with a detached context
// and the query's unique query_id so ClickHouse aborts server-side work.
func Execute(
	ctx context.Context,
	conn chdriver.Conn,
	cancelFn func(context.Context, string) error,
	tr *TranspileResult,
) (*Result, error) {
	if tr == nil {
		return nil, &ExecutionError{Err: errors.New("transpile result is nil")}
	}
	if conn == nil {
		return nil, &ExecutionError{
			Err:   errors.New("clickhouse connection is nil"),
			Start: tr.Start,
			End:   tr.End,
		}
	}

	queryID := "insights-" + uuid.NewString()

	execCtx, cancel := context.WithTimeoutCause(ctx, executeTimeout, errExecuteTimeout)
	defer cancel()

	// Cancel server-side ClickHouse query if execCtx expires or is cancelled
	// while executing/scanning.
	done := make(chan struct{})
	var cancelOnce sync.Once
	triggerCancel := func() {
		if cancelFn == nil {
			return
		}
		cancelOnce.Do(func() {
			cCtx, cCancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
			defer cCancel()
			if err := cancelFn(cCtx, queryID); err != nil {
				slog.WarnContext(cCtx, "insights: failed to cancel clickhouse query", "query_id", queryID, "error", err)
			}
		})
	}

	var wg sync.WaitGroup
	if cancelFn != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-done:
				return
			case <-execCtx.Done():
				triggerCancel()
			}
		}()
	}
	defer func() {
		close(done)
		wg.Wait()
	}()

	execSeconds := max(1, int(executeTimeout.Seconds()))
	settings := clickhouse.Settings{
		"readonly":                             "2",
		"max_execution_time":                   execSeconds,
		"max_memory_usage":                     maxMemoryUsage,
		"max_result_rows":                      maxResultRows,
		"max_result_bytes":                     maxResultBytes,
		"max_rows_to_read":                     maxRowsToRead,
		"max_bytes_to_read":                    maxBytesToRead,
		"result_overflow_mode":                 "throw",
		"allow_suspicious_types_in_order_by":   "1",
		"allow_suspicious_types_in_group_by":   "1",
		"use_skip_indexes_if_final":            "1",
		"use_skip_indexes_if_final_exact_mode": "1",
		"enable_analyzer":                      "1",
	}

	chOpts := []clickhouse.QueryOption{
		clickhouse.WithQueryID(queryID),
		clickhouse.WithSettings(settings),
	}
	if len(tr.Params) > 0 {
		chOpts = append(chOpts, clickhouse.WithParameters(escapeQueryParameters(tr.Params)))
	}
	chCtx := clickhouse.Context(execCtx, chOpts...)

	rows, err := conn.Query(chCtx, tr.SQL)
	if err != nil {
		return nil, &ExecutionError{
			Err:   formatLimitError(execCtx, fmt.Errorf("executing query: %w", err)),
			Start: tr.Start,
			End:   tr.End,
		}
	}
	defer rows.Close()

	colTypes := rows.ColumnTypes()
	columns, colDecoders := buildResultColumns(colTypes, tr)

	var (
		out        [][]any
		totalBytes int64
	)

	for rows.Next() {
		if err := execCtx.Err(); err != nil {
			return nil, &ExecutionError{
				Err:   formatLimitError(execCtx, err),
				Start: tr.Start,
				End:   tr.End,
			}
		}

		destPtrs := createScanDestPtrs(colTypes)
		if err := rows.Scan(destPtrs...); err != nil {
			return nil, &ExecutionError{
				Err:   formatLimitError(execCtx, fmt.Errorf("scanning row: %w", err)),
				Start: tr.Start,
				End:   tr.End,
			}
		}

		row := make([]any, len(colTypes))
		for i, ptr := range destPtrs {
			val := decodeCellValue(normalizeScannedValueWithType(ptr, colTypes[i].DatabaseTypeName()), colDecoders[i])
			totalBytes += estimateValueBytes(val)
			if maxResultBytes > 0 && totalBytes > maxResultBytes {
				triggerCancel()
				return nil, &ExecutionError{
					Err:   formatLimitError(execCtx, errResultTooLarge),
					Start: tr.Start,
					End:   tr.End,
				}
			}
			row[i] = val
		}
		out = append(out, row)
	}

	if err := rows.Err(); err != nil {
		return nil, &ExecutionError{
			Err:   formatLimitError(execCtx, fmt.Errorf("reading rows: %w", err)),
			Start: tr.Start,
			End:   tr.End,
		}
	}

	if out == nil {
		out = [][]any{}
	}

	return &Result{
		Columns: columns,
		Rows:    out,
	}, nil
}

func buildResultColumns(colTypes []chdriver.ColumnType, tr *TranspileResult) ([]Column, []jsonDecodeKind) {
	columns := make([]Column, len(colTypes))
	decoders := make([]jsonDecodeKind, len(colTypes))
	var wildcardTbl logicalTable
	hasWildcardTbl := false
	if tr.wildcardTable != "" {
		wildcardTbl, hasWildcardTbl = logicalTables[tr.wildcardTable]
	}

	for i, ct := range colTypes {
		var (
			pathHints []PathHint
			declared  ColumnType
			decoder   jsonDecodeKind
		)
		if hasWildcardTbl {
			if col, ok := wildcardTbl.column(ct.Name()); ok {
				pathHints = col.pathHints
				declared = col.colType
				decoder = col.jsonDecode
			}
		} else {
			if i < len(tr.ColumnPathHints) {
				pathHints = tr.ColumnPathHints[i]
			}
			if i < len(tr.ColumnTypes) {
				declared = tr.ColumnTypes[i]
			}
			if i < len(tr.columnDecoders) {
				decoder = tr.columnDecoders[i]
			}
		}

		colType := ClickHouseToColumnType(ct.DatabaseTypeName())
		if colType == ColumnTypeString && declared == ColumnTypeJSON {
			colType = ColumnTypeJSON
		}

		columns[i] = Column{
			Name:      ct.Name(),
			Type:      colType,
			PathHints: pathHints,
		}
		decoders[i] = decoder
	}
	return columns, decoders
}

// decodeCellValue parses JSON-encoded ClickHouse text columns (runs.inputs
// Array(String), *.attributes Map(String, String), and scalar JSON string
// columns such as events.data / *.output / *.error) into structured Go values
// so downstream UI rendering and pathHints match structured JSON.
func decodeCellValue(val any, kind jsonDecodeKind) any {
	if val == nil || kind == jsonDecodeNone {
		return val
	}
	switch kind {
	case jsonDecodeValue:
		s, ok := val.(string)
		if !ok {
			return val
		}
		if parsed, ok := decodeJSONString(s); ok {
			return parsed
		}
		return val

	case jsonDecodeObjectOrArray:
		s, ok := val.(string)
		if !ok {
			return val
		}
		if parsed, ok := decodeJSONObjectOrArray(s); ok {
			return parsed
		}
		return val

	case jsonDecodeStringArray:
		arr, ok := val.([]any)
		if !ok {
			return val
		}
		for i, elem := range arr {
			s, ok := elem.(string)
			if !ok {
				continue
			}
			if parsed, ok := decodeJSONString(s); ok {
				arr[i] = parsed
			}
		}
		return arr

	case jsonDecodeAttrMap:
		m, ok := val.(map[string]any)
		if !ok {
			return val
		}
		for k, elem := range m {
			s, ok := elem.(string)
			if !ok {
				continue
			}
			if parsed, ok := decodeJSONObjectOrArray(s); ok {
				m[k] = parsed
			}
		}
		return m
	}
	return val
}

func decodeJSONObjectOrArray(raw string) (any, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 2 {
		return nil, false
	}
	isObj := trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
	isArr := trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']'
	if !isObj && !isArr {
		return nil, false
	}
	return decodeJSONString(trimmed)
}

func decodeJSONString(raw string) (any, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return normalizeJSONDecoded(parsed), true
}

func normalizeJSONDecoded(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if i, err := x.Int64(); err == nil {
			return i
		}
		// Pure integer literals outside int64 range (uint64 > MaxInt64 or
		// wider integers) must not fall through to Float64(), which silently
		// rounds beyond 2^53.
		if !strings.ContainsAny(s, ".eE") {
			if u, err := strconv.ParseUint(s, 10, 64); err == nil {
				return u
			}
			return s
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return s
	case []any:
		for i, elem := range x {
			x[i] = normalizeJSONDecoded(elem)
		}
		return x
	case map[string]any:
		for k, elem := range x {
			x[k] = normalizeJSONDecoded(elem)
		}
		return x
	default:
		return v
	}
}

func createScanDestPtrs(colTypes []chdriver.ColumnType) []any {
	ptrs := make([]any, len(colTypes))
	for i, ct := range colTypes {
		st := ct.ScanType()
		if st == nil {
			var v any
			ptrs[i] = &v
			continue
		}
		ptrs[i] = reflect.New(st).Interface()
	}
	return ptrs
}

// normalizeScannedValue unwraps pointers and ClickHouse driver-specific types
// (chcol.Variant/Dynamic, chcol.JSON, uuid.UUID, slices, maps, tuples,
// decimals) into clean JSON-friendly Go values.
func normalizeScannedValue(v any) any {
	return normalizeScannedValueWithType(v, "")
}

func normalizeScannedValueWithType(v any, dbType string) any {
	if v == nil {
		return nil
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil
	}

	unwrappedType := unwrapCHTypeWrappers(dbType)
	val := rv.Interface()
	switch x := val.(type) {
	case nil, string, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return x
	case time.Time:
		return x.UTC()
	case uuid.UUID:
		return x.String()
	case net.IP:
		if len(x) == 0 {
			return ""
		}
		return x.String()
	case netip.Addr:
		if !x.IsValid() {
			return ""
		}
		return x.String()
	case chcol.Variant:
		if x.Nil() {
			return nil
		}
		return normalizeScannedValue(x.Any())
	case chcol.JSON:
		return normalizeScannedValue(x.NestedMap())
	case big.Int:
		bi := new(big.Int).Set(&x)
		return bi
	case []byte:
		// clickhouse-go scans Array(UInt8) as []uint8 (identical to []byte).
		// Convert numeric byte arrays to []any of uint8 so encoding/json
		// serializes [1,2] instead of a base64 string.
		if _, isArr := unwrapCHArrayElemType(unwrappedType); isArr {
			out := make([]any, len(x))
			for i, b := range x {
				out[i] = b
			}
			return out
		}
		cp := make([]byte, len(x))
		copy(cp, x)
		return cp
	}

	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return []any{}
		}
		elemType, _ := unwrapCHArrayElemType(unwrappedType)
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = normalizeScannedValueWithType(rv.Index(i).Interface(), elemType)
		}
		return out

	case reflect.Map:
		if rv.IsNil() {
			return map[string]any{}
		}
		keyType, valType := unwrapCHMapTypes(unwrappedType)
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			k := normalizeScannedValueWithType(iter.Key().Interface(), keyType)
			out[fmt.Sprint(k)] = normalizeScannedValueWithType(iter.Value().Interface(), valType)
		}
		return out

	case reflect.Struct:
		// Handle decimal / IP / custom types that implement encoding.TextMarshaler.
		if tm, ok := val.(encoding.TextMarshaler); ok {
			if b, err := tm.MarshalText(); err == nil {
				return string(b)
			}
		}
		// Fallback: convert exported struct fields (e.g. typed tuples) to a map.
		tupleTypes := unwrapCHTupleTypes(unwrappedType)
		rt := rv.Type()
		out := make(map[string]any, rt.NumField())
		for i := range rt.NumField() {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			fieldType := ""
			if i < len(tupleTypes) {
				fieldType = tupleTypes[i]
			}
			out[sf.Name] = normalizeScannedValueWithType(rv.Field(i).Interface(), fieldType)
		}
		return out
	}

	return val
}

func unwrapCHTypeWrappers(dbType string) string {
	t := strings.TrimSpace(dbType)
	for {
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = strings.TrimSpace(t[len("Nullable(") : len(t)-1])
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = strings.TrimSpace(t[len("LowCardinality(") : len(t)-1])
		default:
			return t
		}
	}
}

func unwrapCHArrayElemType(dbType string) (string, bool) {
	t := unwrapCHTypeWrappers(dbType)
	if strings.HasPrefix(t, "Array(") && strings.HasSuffix(t, ")") {
		return strings.TrimSpace(t[len("Array(") : len(t)-1]), true
	}
	return "", false
}

func unwrapCHMapTypes(dbType string) (string, string) {
	t := unwrapCHTypeWrappers(dbType)
	if !strings.HasPrefix(t, "Map(") || !strings.HasSuffix(t, ")") {
		return "", ""
	}
	parts := splitCHTypeArgs(t[len("Map(") : len(t)-1])
	if len(parts) != 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

func unwrapCHTupleTypes(dbType string) []string {
	t := unwrapCHTypeWrappers(dbType)
	if !strings.HasPrefix(t, "Tuple(") || !strings.HasSuffix(t, ")") {
		return nil
	}
	parts := splitCHTypeArgs(t[len("Tuple(") : len(t)-1])
	for i, p := range parts {
		// Named tuple elements look like `name Type`; keep the type suffix.
		if idx := indexTopLevelSpace(p); idx >= 0 {
			parts[i] = strings.TrimSpace(p[idx+1:])
		}
	}
	return parts
}

func splitCHTypeArgs(s string) []string {
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if start < len(s) {
		parts = append(parts, strings.TrimSpace(s[start:]))
	}
	return parts
}

func indexTopLevelSpace(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ' ', '\t':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func estimateValueBytes(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 4
	case string:
		return int64(len(x)) + 16
	case []byte:
		return int64(len(x)) + 24
	case bool, int8, uint8:
		return 1
	case int16, uint16:
		return 2
	case int32, uint32, float32:
		return 4
	case int, int64, uint, uint64, float64:
		return 8
	case time.Time:
		return 24
	case *big.Int:
		if x == nil {
			return 8
		}
		return int64(len(x.Bytes())) + 16
	case []any:
		var n int64 = 24
		for _, elem := range x {
			n += estimateValueBytes(elem)
		}
		return n
	case map[string]any:
		var n int64 = 48
		for k, elem := range x {
			n += int64(len(k)) + 16 + estimateValueBytes(elem)
		}
		return n
	default:
		return 32
	}
}
