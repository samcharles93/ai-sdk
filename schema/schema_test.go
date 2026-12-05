package schema

import "testing"

// Build feeds tool definitions and prompt-prefix caches, so repeated builds of
// one schema must emit identical bytes.
func TestJSONSchemaBuildCanonical(t *testing.T) {
	tests := []struct {
		name   string
		schema *JSONSchema
	}{
		{"object", Object().
			StringProp("alpha", "first").
			NumberProp("beta", "second").
			BoolProp("gamma", "third").
			Required("alpha", "beta")},
		{"array of objects", Array().
			Description("a list").
			Items(Object().StringProp("inner_a", "a").NumberProp("inner_b", "b").Required("inner_a"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := string(tt.schema.Build())
			for i := range 100 {
				if got := string(tt.schema.Build()); got != first {
					t.Fatalf("build %d = %s, want %s", i, got, first)
				}
			}
		})
	}
}
