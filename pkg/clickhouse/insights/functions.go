package insights

import (
	"slices"
	"strings"
)

// FunctionSchema is one allowed SQL function's exported metadata for
// cmd/gen-insights-schema and SQL editor autocomplete.
type FunctionSchema struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	DocsURL     string `json:"docsUrl"`
	Signature   string `json:"signature"`
}

// allowedAggregateCombinators are the ClickHouse aggregate function combinator
// suffixes permitted on allowed aggregate base functions (e.g. countIf,
// sumOrZero -> wait: sumIf, avgOrNull, groupArrayIf, uniqExactIf).
var allowedAggregateCombinators = []string{
	"OrDefault",
	"OrNull",
	"ForEach",
	"Distinct",
	"ArgMin",
	"ArgMax",
	"Array",
	"Map",
	"If",
}

var (
	allowedCaseInsensitiveSimple = func() map[string]bool {
		m := make(map[string]bool)
		for k, ci := range allowedSimpleFunctions {
			if ci {
				m[strings.ToLower(k)] = true
			}
		}
		return m
	}()
	allowedCaseInsensitiveAggregate = func() map[string]bool {
		m := make(map[string]bool)
		for k, ci := range allowedAggregateFunctions {
			if ci {
				m[strings.ToLower(k)] = true
			}
		}
		return m
	}()
)

// IsAllowedFunction reports whether name is permitted in an Insights SQL
// function call. It enforces ClickHouse's case-sensitivity rules and allows
// standard aggregate function combinators on allowed aggregate base functions,
// while rejecting all table functions (file, url, s3, remote, cluster, odbc,
// jdbc, executable, mysql, postgresql, format, input, numbers, zeros,
// generateRandom, dictionary, ...) and server introspection functions.
func IsAllowedFunction(name string) bool {
	if name == "" {
		return false
	}

	if _, ok := allowedSimpleFunctions[name]; ok {
		return true
	}
	if allowedCaseInsensitiveSimple[strings.ToLower(name)] {
		return true
	}

	return isAllowedAggregateFunction(name)
}

// isAllowedAggregateFunction reports whether name is an allowed aggregate
// function (with optional allowed combinator suffixes).
func isAllowedAggregateFunction(name string) bool {
	if name == "" {
		return false
	}
	if _, ok := allowedAggregateFunctions[name]; ok {
		return true
	}
	if allowedCaseInsensitiveAggregate[strings.ToLower(name)] {
		return true
	}
	return isAllowedAggregateWithCombinators(name)
}

// isAllowedAggregateWithCombinators strips non-repeating ClickHouse aggregate
// combinator suffixes from right to left and verifies the remaining prefix is
// an allowed aggregate function.
func isAllowedAggregateWithCombinators(name string) bool {
	used := make(map[string]bool, 4)
	cur := name
	strippedAny := false

	for {
		matched := false
		for _, comb := range allowedAggregateCombinators {
			if used[comb] {
				continue
			}
			if len(cur) > len(comb) && strings.HasSuffix(cur, comb) {
				used[comb] = true
				cur = cur[:len(cur)-len(comb)]
				strippedAny = true
				matched = true

				// Check if the remaining base is already an allowed aggregate.
				if _, ok := allowedAggregateFunctions[cur]; ok {
					return true
				}
				if allowedCaseInsensitiveAggregate[strings.ToLower(cur)] {
					return true
				}
				break
			}
		}
		if !matched {
			break
		}
	}

	if !strippedAny {
		return false
	}
	if _, ok := allowedAggregateFunctions[cur]; ok {
		return true
	}
	if ci, ok := allowedAggregateFunctions[strings.ToLower(cur)]; ok && ci {
		return true
	}
	return false
}

// AllFunctionSchemas returns curated ClickHouse function metadata sorted by
// name for cmd/gen-insights-schema and the SQL editor autocomplete.
func AllFunctionSchemas() []FunctionSchema {
	out := make([]FunctionSchema, len(documentedFunctions))
	copy(out, documentedFunctions)
	slices.SortFunc(out, func(a, b FunctionSchema) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

const (
	chDocsAgg  = "https://clickhouse.com/docs/sql-reference/aggregate-functions/reference"
	chDocsDate = "https://clickhouse.com/docs/sql-reference/functions/date-time-functions"
	chDocsStr  = "https://clickhouse.com/docs/sql-reference/functions/string-functions"
	chDocsJSON = "https://clickhouse.com/docs/sql-reference/functions/json-functions"
	chDocsArr  = "https://clickhouse.com/docs/sql-reference/functions/array-functions"
	chDocsMap  = "https://clickhouse.com/docs/sql-reference/functions/tuple-map-functions"
	chDocsCond = "https://clickhouse.com/docs/sql-reference/functions/conditional-functions"
	chDocsType = "https://clickhouse.com/docs/sql-reference/functions/type-conversion-functions"
	chDocsMath = "https://clickhouse.com/docs/sql-reference/functions/math-functions"
	chDocsWin  = "https://clickhouse.com/docs/sql-reference/window-functions"
	chDocsNull = "https://clickhouse.com/docs/sql-reference/functions/functions-for-nulls"
)

var documentedFunctions = []FunctionSchema{
	// Aggregates
	{Name: "count", Description: "Counts the number of rows or non-NULL values.", DocsURL: chDocsAgg + "/count", Signature: "count([expr])"},
	{Name: "countIf", Description: "Counts rows matching a boolean condition.", DocsURL: chDocsAgg + "/count", Signature: "countIf(cond)"},
	{Name: "sum", Description: "Calculates the sum of numeric values.", DocsURL: chDocsAgg + "/sum", Signature: "sum(x)"},
	{Name: "sumIf", Description: "Calculates the sum of values matching a condition.", DocsURL: chDocsAgg + "/sum", Signature: "sumIf(x, cond)"},
	{Name: "avg", Description: "Calculates the arithmetic mean of numeric values.", DocsURL: chDocsAgg + "/avg", Signature: "avg(x)"},
	{Name: "min", Description: "Returns the minimum value.", DocsURL: chDocsAgg + "/min", Signature: "min(x)"},
	{Name: "max", Description: "Returns the maximum value.", DocsURL: chDocsAgg + "/max", Signature: "max(x)"},
	{Name: "argMin", Description: "Returns arg for the row with the minimal val.", DocsURL: chDocsAgg + "/argmin", Signature: "argMin(arg, val)"},
	{Name: "argMax", Description: "Returns arg for the row with the maximal val.", DocsURL: chDocsAgg + "/argmax", Signature: "argMax(arg, val)"},
	{Name: "any", Description: "Selects the first encountered value in a group.", DocsURL: chDocsAgg + "/any", Signature: "any(x)"},
	{Name: "anyLast", Description: "Selects the last encountered value in a group.", DocsURL: chDocsAgg + "/anylast", Signature: "anyLast(x)"},
	{Name: "uniq", Description: "Calculates the approximate number of distinct values.", DocsURL: chDocsAgg + "/uniq", Signature: "uniq(x, ...)"},
	{Name: "uniqExact", Description: "Calculates the exact number of distinct values.", DocsURL: chDocsAgg + "/uniqexact", Signature: "uniqExact(x, ...)"},
	{Name: "quantile", Description: "Computes an approximate quantile (e.g. quantile(0.95)(x)).", DocsURL: chDocsAgg + "/quantile", Signature: "quantile(level)(x)"},
	{Name: "quantiles", Description: "Computes multiple approximate quantiles at once.", DocsURL: chDocsAgg + "/quantiles", Signature: "quantiles(level1, level2, ...)(x)"},
	{Name: "quantileExact", Description: "Computes an exact quantile.", DocsURL: chDocsAgg + "/quantileexact", Signature: "quantileExact(level)(x)"},
	{Name: "median", Description: "Computes the approximate median (50th percentile).", DocsURL: chDocsAgg + "/quantile", Signature: "median(x)"},
	{Name: "groupArray", Description: "Collects values from a group into an array.", DocsURL: chDocsAgg + "/grouparray", Signature: "groupArray(x)"},
	{Name: "groupUniqArray", Description: "Collects distinct values from a group into an array.", DocsURL: chDocsAgg + "/groupuniqarray", Signature: "groupUniqArray(x)"},
	{Name: "topK", Description: "Returns an array of the approximately most frequent values.", DocsURL: chDocsAgg + "/topk", Signature: "topK(N)(x)"},
	{Name: "stddevPop", Description: "Calculates the population standard deviation.", DocsURL: chDocsAgg + "/stddevpop", Signature: "stddevPop(x)"},

	// Date & Time
	{Name: "now", Description: "Returns the current date and time.", DocsURL: chDocsDate + "#now", Signature: "now([timezone])"},
	{Name: "today", Description: "Returns the current date.", DocsURL: chDocsDate + "#today", Signature: "today()"},
	{Name: "yesterday", Description: "Returns yesterday's date.", DocsURL: chDocsDate + "#yesterday", Signature: "yesterday()"},
	{Name: "toStartOfMinute", Description: "Rounds a timestamp down to the start of the minute.", DocsURL: chDocsDate + "#tostartofminute", Signature: "toStartOfMinute(datetime)"},
	{Name: "toStartOfFiveMinutes", Description: "Rounds a timestamp down to the start of a 5-minute interval.", DocsURL: chDocsDate + "#tostartoffiveminutes", Signature: "toStartOfFiveMinutes(datetime)"},
	{Name: "toStartOfFifteenMinutes", Description: "Rounds a timestamp down to the start of a 15-minute interval.", DocsURL: chDocsDate + "#tostartoffifteenminutes", Signature: "toStartOfFifteenMinutes(datetime)"},
	{Name: "toStartOfHour", Description: "Rounds a timestamp down to the start of the hour.", DocsURL: chDocsDate + "#tostartofhour", Signature: "toStartOfHour(datetime)"},
	{Name: "toStartOfDay", Description: "Rounds a timestamp down to the start of the day.", DocsURL: chDocsDate + "#tostartofday", Signature: "toStartOfDay(datetime)"},
	{Name: "toStartOfWeek", Description: "Rounds a timestamp down to the start of the week.", DocsURL: chDocsDate + "#tostartofweek", Signature: "toStartOfWeek(datetime[, mode])"},
	{Name: "toStartOfMonth", Description: "Rounds a timestamp down to the start of the month.", DocsURL: chDocsDate + "#tostartofmonth", Signature: "toStartOfMonth(datetime)"},
	{Name: "toStartOfInterval", Description: "Rounds a timestamp down to an arbitrary INTERVAL bucket.", DocsURL: chDocsDate + "#tostartofinterval", Signature: "toStartOfInterval(datetime, INTERVAL n unit)"},
	{Name: "dateDiff", Description: "Returns the difference between two timestamps in the specified unit.", DocsURL: chDocsDate + "#datediff", Signature: "dateDiff(unit, startdate, enddate[, timezone])"},
	{Name: "dateAdd", Description: "Adds a time interval to a date or timestamp.", DocsURL: chDocsDate + "#dateadd", Signature: "dateAdd(unit, value, datetime)"},
	{Name: "dateSub", Description: "Subtracts a time interval from a date or timestamp.", DocsURL: chDocsDate + "#datesub", Signature: "dateSub(unit, value, datetime)"},
	{Name: "formatDateTime", Description: "Formats a date or timestamp according to a format string.", DocsURL: chDocsDate + "#formatdatetime", Signature: "formatDateTime(datetime, format[, timezone])"},
	{Name: "parseDateTime64BestEffort", Description: "Parses a timestamp string into DateTime64.", DocsURL: chDocsType + "#parsedatetime64besteffort", Signature: "parseDateTime64BestEffort(str[, precision[, timezone]])"},
	{Name: "fromUnixTimestamp64Milli", Description: "Converts Unix epoch milliseconds to DateTime64(3).", DocsURL: chDocsDate + "#fromunixtimestamp64milli", Signature: "fromUnixTimestamp64Milli(ms[, timezone])"},
	{Name: "toUnixTimestamp64Milli", Description: "Converts DateTime64 to Unix epoch milliseconds.", DocsURL: chDocsDate + "#tounixtimestamp64milli", Signature: "toUnixTimestamp64Milli(datetime)"},
	{Name: "extract", Description: "Extracts a date/time component (YEAR, MONTH, DAY, HOUR, ...).", DocsURL: chDocsDate + "#extract", Signature: "extract(part FROM datetime)"},

	// JSON
	{Name: "JSONExtractString", Description: "Extracts a string value from a JSON string at the given path.", DocsURL: chDocsJSON + "#jsonextractstring", Signature: "JSONExtractString(json[, key_or_index, ...])"},
	{Name: "JSONExtractInt", Description: "Extracts a signed integer from a JSON string.", DocsURL: chDocsJSON + "#jsonextractint", Signature: "JSONExtractInt(json[, key_or_index, ...])"},
	{Name: "JSONExtractFloat", Description: "Extracts a floating-point number from a JSON string.", DocsURL: chDocsJSON + "#jsonextractfloat", Signature: "JSONExtractFloat(json[, key_or_index, ...])"},
	{Name: "JSONExtractBool", Description: "Extracts a boolean value from a JSON string.", DocsURL: chDocsJSON + "#jsonextractbool", Signature: "JSONExtractBool(json[, key_or_index, ...])"},
	{Name: "JSONExtractRaw", Description: "Extracts the raw JSON representation at the given path.", DocsURL: chDocsJSON + "#jsonextractraw", Signature: "JSONExtractRaw(json[, key_or_index, ...])"},
	{Name: "JSONExtract", Description: "Extracts a value from JSON into a specified ClickHouse type.", DocsURL: chDocsJSON + "#jsonextract", Signature: "JSONExtract(json[, key_or_index, ...], return_type)"},
	{Name: "JSONHas", Description: "Returns 1 if the given key or index exists in the JSON string.", DocsURL: chDocsJSON + "#jsonhas", Signature: "JSONHas(json[, key_or_index, ...])"},
	{Name: "JSONType", Description: "Returns the JSON type name at the given path.", DocsURL: chDocsJSON + "#jsontype", Signature: "JSONType(json[, key_or_index, ...])"},
	{Name: "JSONLength", Description: "Returns the length of a JSON array or object.", DocsURL: chDocsJSON + "#jsonlength", Signature: "JSONLength(json[, key_or_index, ...])"},
	{Name: "JSONExtractArrayRaw", Description: "Splits a JSON array into an array of raw JSON strings.", DocsURL: chDocsJSON + "#jsonextractarrayraw", Signature: "JSONExtractArrayRaw(json[, key_or_index, ...])"},
	{Name: "toJSONString", Description: "Serializes any ClickHouse value as a JSON string.", DocsURL: chDocsJSON + "#tojsonstring", Signature: "toJSONString(value)"},

	// Strings
	{Name: "lower", Description: "Converts ASCII characters in a string to lowercase.", DocsURL: chDocsStr + "#lower", Signature: "lower(s)"},
	{Name: "upper", Description: "Converts ASCII characters in a string to uppercase.", DocsURL: chDocsStr + "#upper", Signature: "upper(s)"},
	{Name: "length", Description: "Returns the length of a string (bytes) or array (elements).", DocsURL: chDocsStr + "#length", Signature: "length(x)"},
	{Name: "concat", Description: "Concatenates strings.", DocsURL: chDocsStr + "#concat", Signature: "concat(s1, s2, ...)"},
	{Name: "substring", Description: "Extracts a substring starting at 1-based offset.", DocsURL: chDocsStr + "#substring", Signature: "substring(s, offset[, length])"},
	{Name: "splitByChar", Description: "Splits a string into an array by a single-character delimiter.", DocsURL: chDocsStr + "#splitbychar", Signature: "splitByChar(separator, s)"},
	{Name: "position", Description: "Finds the 1-based position of a substring.", DocsURL: chDocsStr + "#position", Signature: "position(haystack, needle)"},
	{Name: "match", Description: "Checks whether a string matches an RE2 regular expression.", DocsURL: chDocsStr + "#match", Signature: "match(haystack, pattern)"},
	{Name: "extractAll", Description: "Extracts all matches of a regular expression as an array.", DocsURL: chDocsStr + "#extractall", Signature: "extractAll(haystack, pattern)"},
	{Name: "replaceAll", Description: "Replaces all occurrences of a substring.", DocsURL: chDocsStr + "#replaceall", Signature: "replaceAll(haystack, pattern, replacement)"},
	{Name: "startsWith", Description: "Returns 1 if a string starts with the specified prefix.", DocsURL: chDocsStr + "#startswith", Signature: "startsWith(s, prefix)"},
	{Name: "endsWith", Description: "Returns 1 if a string ends with the specified suffix.", DocsURL: chDocsStr + "#endswith", Signature: "endsWith(s, suffix)"},
	{Name: "trim", Description: "Removes leading and trailing whitespace from a string.", DocsURL: chDocsStr + "#trim", Signature: "trim(s)"},

	// Arrays & Maps
	{Name: "arrayJoin", Description: "Expands an array column into multiple rows.", DocsURL: "https://clickhouse.com/docs/sql-reference/functions/array-join", Signature: "arrayJoin(arr)"},
	{Name: "arrayMap", Description: "Applies a lambda expression to each element of an array.", DocsURL: chDocsArr + "#arraymap", Signature: "arrayMap(x -> expr, arr)"},
	{Name: "arrayFilter", Description: "Filters array elements matching a lambda predicate.", DocsURL: chDocsArr + "#arrayfilter", Signature: "arrayFilter(x -> cond, arr)"},
	{Name: "arrayExists", Description: "Returns 1 if any array element satisfies a lambda predicate.", DocsURL: chDocsArr + "#arrayexists", Signature: "arrayExists([x -> cond,] arr)"},
	{Name: "arrayAll", Description: "Returns 1 if all array elements satisfy a lambda predicate.", DocsURL: chDocsArr + "#arrayall", Signature: "arrayAll([x -> cond,] arr)"},
	{Name: "has", Description: "Returns 1 if an array contains the specified element.", DocsURL: chDocsArr + "#has", Signature: "has(arr, elem)"},
	{Name: "hasAny", Description: "Returns 1 if two arrays share at least one element.", DocsURL: chDocsArr + "#hasany", Signature: "hasAny(arr1, arr2)"},
	{Name: "arrayStringConcat", Description: "Joins an array of strings with an optional separator.", DocsURL: chDocsArr + "#arraystringconcat", Signature: "arrayStringConcat(arr[, separator])"},
	{Name: "mapKeys", Description: "Returns an array of keys from a Map.", DocsURL: chDocsMap + "#mapkeys", Signature: "mapKeys(map)"},
	{Name: "mapValues", Description: "Returns an array of values from a Map.", DocsURL: chDocsMap + "#mapvalues", Signature: "mapValues(map)"},
	{Name: "mapContains", Description: "Returns 1 if a Map contains the specified key.", DocsURL: chDocsMap + "#mapcontains", Signature: "mapContains(map, key)"},

	// Conditionals, Nulls, Conversions, Math, Window
	{Name: "if", Description: "Returns then_expr if cond is true, otherwise else_expr.", DocsURL: chDocsCond + "#if", Signature: "if(cond, then_expr, else_expr)"},
	{Name: "multiIf", Description: "Evaluates multiple condition/result pairs in order.", DocsURL: chDocsCond + "#multiif", Signature: "multiIf(cond1, res1, [cond2, res2, ...], else_res)"},
	{Name: "coalesce", Description: "Returns the first non-NULL argument.", DocsURL: chDocsNull + "#coalesce", Signature: "coalesce(x, y, ...)"},
	{Name: "ifNull", Description: "Returns the second argument if the first is NULL.", DocsURL: chDocsNull + "#ifnull", Signature: "ifNull(x, alt)"},
	{Name: "nullIf", Description: "Returns NULL if both arguments are equal.", DocsURL: chDocsNull + "#nullif", Signature: "nullIf(x, y)"},
	{Name: "isNull", Description: "Returns 1 if the argument is NULL.", DocsURL: chDocsNull + "#isnull", Signature: "isNull(x)"},
	{Name: "isNotNull", Description: "Returns 1 if the argument is not NULL.", DocsURL: chDocsNull + "#isnotnull", Signature: "isNotNull(x)"},
	{Name: "CAST", Description: "Converts a value to the specified ClickHouse data type.", DocsURL: chDocsType + "#cast", Signature: "CAST(x AS Type)"},
	{Name: "toString", Description: "Converts a value to String.", DocsURL: chDocsType + "#tostring", Signature: "toString(x)"},
	{Name: "toInt64", Description: "Converts a value to Int64.", DocsURL: chDocsType + "#toint64", Signature: "toInt64(x)"},
	{Name: "toInt64OrZero", Description: "Converts a value to Int64, returning 0 on failure.", DocsURL: chDocsType + "#toint64orzero", Signature: "toInt64OrZero(x)"},
	{Name: "toFloat64", Description: "Converts a value to Float64.", DocsURL: chDocsType + "#tofloat64", Signature: "toFloat64(x)"},
	{Name: "toFloat64OrZero", Description: "Converts a value to Float64, returning 0 on failure.", DocsURL: chDocsType + "#tofloat64orzero", Signature: "toFloat64OrZero(x)"},
	{Name: "round", Description: "Rounds a number to the specified decimal places.", DocsURL: chDocsMath + "#round", Signature: "round(x[, N])"},
	{Name: "abs", Description: "Returns the absolute value of a number.", DocsURL: chDocsMath + "#abs", Signature: "abs(x)"},
	{Name: "row_number", Description: "Assigns a sequential integer to each row in a window partition.", DocsURL: chDocsWin, Signature: "row_number() OVER (...)"},
	{Name: "rank", Description: "Assigns a rank with gaps to rows in a window partition.", DocsURL: chDocsWin, Signature: "rank() OVER (...)"},
	{Name: "dense_rank", Description: "Assigns a rank without gaps to rows in a window partition.", DocsURL: chDocsWin, Signature: "dense_rank() OVER (...)"},
	{Name: "lag", Description: "Accesses a value from a previous row in the window.", DocsURL: chDocsWin, Signature: "lag(expr[, offset[, default]]) OVER (...)"},
	{Name: "lead", Description: "Accesses a value from a following row in the window.", DocsURL: chDocsWin, Signature: "lead(expr[, offset[, default]]) OVER (...)"},
}
