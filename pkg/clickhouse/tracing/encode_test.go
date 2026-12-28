package tracing

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAttributesToMap(t *testing.T) {
	t.Run("empty and null inputs", func(t *testing.T) {
		for _, raw := range []json.RawMessage{nil, {}, []byte("   "), []byte("null")} {
			got, err := AttributesToMap(raw, "", "")
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Empty(t, got)
		}
	})

	t.Run("injects app name and function slug when absent", func(t *testing.T) {
		got, err := AttributesToMap(nil, "my-app", "my-app-fn")
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"_inngest.app.name":      "my-app",
			"_inngest.function.slug": "my-app-fn",
		}, got)
	})

	t.Run("preserves existing non-empty app name and function slug", func(t *testing.T) {
		raw := json.RawMessage(`{"_inngest.app.name":"from-attr","_inngest.function.slug":"slug-from-attr"}`)
		got, err := AttributesToMap(raw, "fallback-app", "fallback-slug")
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"_inngest.app.name":      "from-attr",
			"_inngest.function.slug": "slug-from-attr",
		}, got)
	})

	t.Run("fills empty string or null app name and function slug", func(t *testing.T) {
		raw := json.RawMessage(`{"_inngest.app.name":"","_inngest.function.slug":null}`)
		got, err := AttributesToMap(raw, "my-app", "my-slug")
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"_inngest.app.name":      "my-app",
			"_inngest.function.slug": "my-slug",
		}, got)
	})

	t.Run("unquotes strings skips nulls compacts non-strings", func(t *testing.T) {
		raw := json.RawMessage(`{
			"str": "hello \"world\"",
			"empty": "",
			"null_key": null,
			"num": 42,
			"float": 3.14,
			"bool": true,
			"arr": [ "a", "b" ],
			"obj": { "k": 1, "nested": [ true, false ] }
		}`)
		got, err := AttributesToMap(raw, "app", "fn")
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			"str":                    `hello "world"`,
			"empty":                  "",
			"num":                    "42",
			"float":                  "3.14",
			"bool":                   "true",
			"arr":                    `["a","b"]`,
			"obj":                    `{"k":1,"nested":[true,false]}`,
			"_inngest.app.name":      "app",
			"_inngest.function.slug": "fn",
		}, got)
		_, hasNull := got["null_key"]
		require.False(t, hasNull)
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		_, err := AttributesToMap(json.RawMessage(`[1,2,3]`), "", "")
		require.Error(t, err)

		_, err = AttributesToMap(json.RawMessage(`{"broken"`), "", "")
		require.Error(t, err)
	})
}

func TestNullableJSONString(t *testing.T) {
	t.Run("nil empty and whitespace", func(t *testing.T) {
		for _, raw := range []json.RawMessage{nil, {}, []byte("  \t\n ")} {
			require.Nil(t, NullableJSONString(raw))
		}
	})

	t.Run("preserves explicit JSON null and other payloads verbatim with dots intact", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{`null`, `null`},
			{`  null  `, `null`},
			{`  {"a.b":1,"nested":{"c.d":"v"}}  `, `{"a.b":1,"nested":{"c.d":"v"}}`},
			{`[{"name":"order/created","data":{"id":1}}]`, `[{"name":"order/created","data":{"id":1}}]`},
			{`"hello"`, `"hello"`},
			{`true`, `true`},
			{`{bad-json`, `{bad-json`},
		}
		for _, tc := range cases {
			got := NullableJSONString(json.RawMessage(tc.raw))
			require.NotNil(t, got)
			require.Equal(t, tc.want, *got)
		}
	})
}
