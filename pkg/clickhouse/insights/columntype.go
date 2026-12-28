package insights

import "strings"

// ClickHouseToColumnType maps a ClickHouse DatabaseTypeName (e.g.
// "Nullable(DateTime64(3))", "LowCardinality(String)", "Array(JSON)",
// "Map(String, String)", "UInt64") to its API-facing ColumnType bucket.
func ClickHouseToColumnType(chType string) ColumnType {
	t := unwrapClickHouseType(strings.TrimSpace(chType))
	if t == "" {
		return ColumnTypeUnknown
	}

	// Extract the base type name before any "(" parameters.
	base := t
	if idx := strings.IndexByte(t, '('); idx >= 0 {
		base = strings.TrimSpace(t[:idx])
	}

	switch base {
	case "String", "FixedString", "UUID", "Enum", "Enum8", "Enum16", "IPv4", "IPv6":
		return ColumnTypeString

	case "Bool", "Boolean":
		return ColumnTypeBoolean

	case "Int8", "Int16", "Int32", "Int64", "Int128", "Int256",
		"UInt8", "UInt16", "UInt32", "UInt64", "UInt128", "UInt256",
		"Float32", "Float64", "BFloat16",
		"Decimal", "Decimal32", "Decimal64", "Decimal128", "Decimal256":
		return ColumnTypeNumber

	case "Date", "Date32", "DateTime", "DateTime64", "Time", "Time64":
		return ColumnTypeDatetime

	case "JSON", "Object", "Dynamic", "Variant", "Array", "Map", "Tuple", "Nested",
		"Point", "Ring", "Polygon", "MultiPolygon":
		return ColumnTypeJSON

	default:
		if strings.HasPrefix(base, "Interval") {
			return ColumnTypeDatetime
		}
		return ColumnTypeUnknown
	}
}

// unwrapClickHouseType strips outer Nullable(...), LowCardinality(...), and
// SimpleAggregateFunction(fn, ...) wrappers repeatedly.
func unwrapClickHouseType(t string) string {
	for {
		t = strings.TrimSpace(t)
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = t[len("Nullable(") : len(t)-1]
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = t[len("LowCardinality(") : len(t)-1]
		case strings.HasPrefix(t, "SimpleAggregateFunction(") && strings.HasSuffix(t, ")"):
			inner := t[len("SimpleAggregateFunction(") : len(t)-1]
			comma := findTopLevelComma(inner)
			if comma < 0 {
				return t
			}
			t = inner[comma+1:]
		default:
			return t
		}
	}
}

func findTopLevelComma(s string) int {
	depth := 0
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
				return i
			}
		}
	}
	return -1
}
