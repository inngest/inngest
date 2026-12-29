package logs

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"
)

func TestLogAttrValueTypedSlices(t *testing.T) {
	cases := map[string]struct {
		value attribute.Value
		want  []attribute.Value
	}{
		"bool": {
			attribute.BoolSliceValue([]bool{true, false}),
			[]attribute.Value{attribute.BoolValue(true), attribute.BoolValue(false)},
		},
		"int64": {
			attribute.Int64SliceValue([]int64{1, -2}),
			[]attribute.Value{attribute.Int64Value(1), attribute.Int64Value(-2)},
		},
		"float64": {
			attribute.Float64SliceValue([]float64{1.5}),
			[]attribute.Value{attribute.Float64Value(1.5)},
		},
		"string": {
			attribute.StringSliceValue([]string{"a", "b"}),
			[]attribute.Value{attribute.StringValue("a"), attribute.StringValue("b")},
		},
		"empty": {attribute.StringSliceValue(nil), nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			proto := LogAttrValue(tc.value)
			if proto.GetArrayValue() == nil {
				t.Fatalf("expected an OTLP array for %s, got %v", tc.value.Type(), proto)
			}
			// OTLP carries no Go slice type: typed slices decode as generic slices.
			got := LogValueFromProto(proto)
			if got.Type() != attribute.SLICE {
				t.Fatalf("expected SLICE, got %s", got.Type())
			}
			elems := got.AsSlice()
			if len(elems) != len(tc.want) {
				t.Fatalf("expected %d elements, got %d", len(tc.want), len(elems))
			}
			for i, want := range tc.want {
				if elems[i].Type() != want.Type() || elems[i].AsInterface() != want.AsInterface() {
					t.Errorf("element %d: expected %s %v, got %s %v",
						i, want.Type(), want.AsInterface(), elems[i].Type(), elems[i].AsInterface())
				}
			}
		})
	}
}
