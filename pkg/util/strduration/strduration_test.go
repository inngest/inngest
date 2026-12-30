package strduration

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStringDurationMarshalJSON(t *testing.T) {
	sd := Duration(24*time.Hour + 30*time.Minute)

	data, err := json.Marshal(sd)
	require.NoError(t, err)
	require.Equal(t, `"1d30m"`, string(data))
}

func TestStringDurationUnmarshalJSONString(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected Duration
	}{
		{
			name:     "days and minutes",
			input:    `"1d30m"`,
			expected: Duration(24*time.Hour + 30*time.Minute),
		},
		{
			name:     "hours only",
			input:    `"2h"`,
			expected: Duration(2 * time.Hour),
		},
		{
			name:     "minutes only",
			input:    `"45m"`,
			expected: Duration(45 * time.Minute),
		},
		{
			name:     "seconds only",
			input:    `"30s"`,
			expected: Duration(30 * time.Second),
		},
		{
			name:     "hours minutes seconds",
			input:    `"1h30m10s"`,
			expected: Duration(time.Hour + 30*time.Minute + 10*time.Second),
		},
		{
			name:     "days only",
			input:    `"7d"`,
			expected: Duration(7 * 24 * time.Hour),
		},
		{
			name:     "weeks",
			input:    `"1w"`,
			expected: Duration(7 * 24 * time.Hour),
		},
		{
			name:     "milliseconds",
			input:    `"500ms"`,
			expected: Duration(500 * time.Millisecond),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sd Duration
			err := json.Unmarshal([]byte(tt.input), &sd)
			require.NoError(t, err)
			require.Equal(t, tt.expected, sd)
		})
	}
}

func TestStringDurationUnmarshalJSONNumber(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected Duration
	}{
		{
			name:     "integer nanoseconds",
			input:    `1000000000`,
			expected: Duration(time.Second),
		},
		{
			name:     "exponent nanoseconds",
			input:    `1e9`,
			expected: Duration(time.Second),
		},
		{
			name:     "float nanoseconds",
			input:    `1.5e9`,
			expected: Duration(1500 * time.Millisecond),
		},
		{
			name:     "negative exponent nanoseconds",
			input:    `-1e6`,
			expected: Duration(-time.Millisecond),
		},
		{
			name:     "fractional nanoseconds truncate toward zero",
			input:    `100.5`,
			expected: Duration(100),
		},
		{
			name:     "negative fractional nanoseconds truncate toward zero",
			input:    `-100.5`,
			expected: Duration(-100),
		},
		{
			name:     "sub-nanosecond positive",
			input:    `0.5`,
			expected: Duration(0),
		},
		{
			name:     "sub-nanosecond negative",
			input:    `-0.5`,
			expected: Duration(0),
		},
		{
			name:     "sub-nanosecond huge negative exponent",
			input:    `1e-1000000000`,
			expected: Duration(0),
		},
		{
			name:     "negative nanoseconds",
			input:    `-5000000000`,
			expected: Duration(-5 * time.Second),
		},
		{
			name:     "zero",
			input:    `0`,
			expected: Duration(0),
		},
		{
			name:     "negative zero",
			input:    `-0`,
			expected: Duration(0),
		},
		{
			name:     "zero with huge exponent",
			input:    `0.0e1000000000`,
			expected: Duration(0),
		},
		{
			name:     "small mantissa with positive exponent",
			input:    `0.00001e7`,
			expected: Duration(100),
		},
		{
			name:     "large mantissa with negative exponent",
			input:    `1000000000000000000000e-12`,
			expected: Duration(time.Second),
		},
		{
			name:     "large integer above float64 exact precision",
			input:    `9007199254740993`,
			expected: Duration(9007199254740993),
		},
		{
			name:     "negative large integer above float64 exact precision",
			input:    `-9007199254740993`,
			expected: Duration(-9007199254740993),
		},
		{
			name:     "large integer decimal form",
			input:    `9007199254740993.0`,
			expected: Duration(9007199254740993),
		},
		{
			name:     "large integer exponent form",
			input:    `9.007199254740993e15`,
			expected: Duration(9007199254740993),
		},
		{
			name:     "max int64",
			input:    `9223372036854775807`,
			expected: Duration(math.MaxInt64),
		},
		{
			name:     "max int64 decimal form",
			input:    `9223372036854775807.0`,
			expected: Duration(math.MaxInt64),
		},
		{
			name:     "max int64 exponent form",
			input:    `9.223372036854775807e18`,
			expected: Duration(math.MaxInt64),
		},
		{
			name:     "min int64",
			input:    `-9223372036854775808`,
			expected: Duration(math.MinInt64),
		},
		{
			name:     "min int64 decimal form",
			input:    `-9223372036854775808.0`,
			expected: Duration(math.MinInt64),
		},
		{
			name:     "min int64 exponent form",
			input:    `-9.223372036854775808e18`,
			expected: Duration(math.MinInt64),
		},
		{
			name:     "just below max int64 with fractional part",
			input:    `9223372036854775806.9`,
			expected: Duration(math.MaxInt64 - 1),
		},
		{
			name:     "just above min int64 with fractional part",
			input:    `-9223372036854775807.9`,
			expected: Duration(math.MinInt64 + 1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sd Duration
			err := json.Unmarshal([]byte(tt.input), &sd)
			require.NoError(t, err)
			require.Equal(t, tt.expected, sd)
		})
	}
}

func TestStringDurationUnmarshalJSONErrors(t *testing.T) {
	var sd Duration

	err := json.Unmarshal([]byte(`"invalid"`), &sd)
	require.Error(t, err)

	sd = 123
	err = json.Unmarshal([]byte(`""`), &sd)
	require.NoError(t, err)
	require.Equal(t, Duration(0), sd)

	sd = 123
	err = json.Unmarshal([]byte(`null`), &sd)
	require.NoError(t, err)
	require.Equal(t, Duration(0), sd)
}

func TestStringDurationUnmarshalJSONNumberErrors(t *testing.T) {
	outOfRange := []struct {
		name  string
		input string
	}{
		{name: "max int64 plus one", input: `9223372036854775808`},
		{name: "min int64 minus one", input: `-9223372036854775809`},
		{name: "max int64 plus one decimal", input: `9223372036854775808.0`},
		{name: "max int64 plus fraction", input: `9223372036854775807.5`},
		{name: "max int64 plus tiny fraction", input: `9223372036854775807.000000000000000001`},
		{name: "min int64 minus fraction", input: `-9223372036854775808.5`},
		{name: "min int64 minus one decimal", input: `-9223372036854775809.0`},
		{name: "max int64 plus one exponent", input: `9.223372036854775808e18`},
		{name: "min int64 minus one exponent", input: `-9.223372036854775809e18`},
		{name: "positive large exponent", input: `1e20`},
		{name: "negative large exponent", input: `-1e20`},
		{name: "exceeds float64 max", input: `1e309`},
		{name: "huge exponent", input: `1e1000000000`},
	}

	for _, tt := range outOfRange {
		t.Run(tt.name, func(t *testing.T) {
			sd := Duration(42)
			err := json.Unmarshal([]byte(tt.input), &sd)
			require.Error(t, err)
			require.ErrorIs(t, err, strconv.ErrRange)
			require.Equal(t, Duration(42), sd)
		})
	}

	invalidDirect := []struct {
		name  string
		input string
	}{
		{name: "empty", input: ``},
		{name: "NaN", input: `NaN`},
		{name: "Infinity", input: `Infinity`},
		{name: "negative Infinity", input: `-Infinity`},
		{name: "bare minus", input: `-`},
		{name: "trailing dot", input: `1.`},
		{name: "missing exponent digits", input: `1e`},
		{name: "missing exponent digits after sign", input: `1e+`},
		{name: "leading zero", input: `01`},
		{name: "trailing junk", input: `123abc`},
	}

	for _, tt := range invalidDirect {
		t.Run("direct_"+tt.name, func(t *testing.T) {
			sd := Duration(42)
			err := sd.UnmarshalJSON([]byte(tt.input))
			require.Error(t, err)
			require.Equal(t, Duration(42), sd)
		})
	}

	for _, raw := range []string{`true`, `{}`, `[]`} {
		t.Run("non_scalar_"+raw, func(t *testing.T) {
			var sd Duration
			require.Error(t, json.Unmarshal([]byte(raw), &sd))
		})
	}
}
