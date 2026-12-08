package codemode

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func schemaOf(t *testing.T, raw string) json.RawMessage {
	t.Helper()
	if !json.Valid([]byte(raw)) {
		t.Fatalf("test schema is not valid JSON: %s", raw)
	}
	return json.RawMessage(raw)
}

func TestRenderToolDeclaration(t *testing.T) {
	spec := ToolSpec{
		Name:        "read",
		Description: "Read a file from the workspace",
		InputSchema: schemaOf(t, `{
			"type": "object",
			"properties": {
				"path": {"type": "string", "description": "File path to read"},
				"limit": {"type": "integer", "minimum": 1, "default": 2000}
			},
			"required": ["path"]
		}`),
		OutputSchema: schemaOf(t, `{"type": "string"}`),
	}

	got := RenderToolDeclaration(spec)
	for _, want := range []string{
		"/** Read a file from the workspace */",
		"read(args: {",
		"/** File path to read */",
		"path: string;",
		"limit?: integer; // @integer @minimum 1 @default 2000",
		"}): Promise<string>;",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("declaration missing %q:\n%s", want, got)
		}
	}
}

func TestRenderDeclarationsTypes(t *testing.T) {
	cases := []struct {
		name   string
		schema string
		want   string
	}{
		{"enum", `{"type":"string","enum":["fast","slow"]}`, `"fast" | "slow"`},
		{"array of strings", `{"type":"array","items":{"type":"string"}}`, "string[]"},
		{"union array", `{"type":"array","items":{"type":["string","number"]}}`, "(string | number)[]"},
		{"map", `{"type":"object","additionalProperties":{"type":"number"}}`, "Record<string, number>"},
		{"nested object", `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"boolean"}}}}}`, "b?: boolean;"},
		{"oneOf", `{"oneOf":[{"type":"string"},{"type":"null"}]}`, "string | null"},
		{"local ref", `{"$defs":{"msg":{"type":"object","properties":{"text":{"type":"string"}}}},"$ref":"#/$defs/msg"}`, "text?: string;"},
		{"quoted key", `{"type":"object","properties":{"retry-after":{"type":"number"}}}`, `"retry-after"?: number;`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := ToolSpec{Name: "t", InputSchema: schemaOf(t, tc.schema)}
			if got := RenderToolDeclaration(spec); !strings.Contains(got, tc.want) {
				t.Fatalf("want %q in declaration:\n%s", tc.want, got)
			}
		})
	}
}

func TestRenderDeclarationsUnknownShapes(t *testing.T) {
	for name, raw := range map[string]string{
		"empty":      ``,
		"not an obj": `"nope"`,
		"self ref":   `{"$ref":"#/$defs/loop","$defs":{"loop":{"$ref":"#/$defs/loop"}}}`,
		"remote ref": `{"$ref":"https://example.com/schema.json"}`,
		"no type":    `{"description":"mystery"}`,
	} {
		t.Run(name, func(t *testing.T) {
			spec := ToolSpec{Name: "t", InputSchema: json.RawMessage(raw)}
			got := RenderToolDeclaration(spec)
			if !strings.Contains(got, "unknown") && !strings.Contains(got, "Record<string, unknown>") {
				t.Fatalf("unrecognised schema should render unknown:\n%s", got)
			}
		})
	}
}

func TestRenderDeclarationsBudgetDropsLargest(t *testing.T) {
	tools := []ToolSpec{
		{Name: "small", Description: "Tiny tool", InputSchema: schemaOf(t, `{"type":"object","properties":{"a":{"type":"string"}}}`)},
		{Name: "huge", Description: "Large tool", InputSchema: schemaOf(t, `{"type":"object","properties":{
			"aaaaaaaaaaaaaaaaaaaa":{"type":"string","description":"a very long description repeated to make this declaration large enough to drop"},
			"bbbbbbbbbbbbbbbbbbbb":{"type":"string","description":"a very long description repeated to make this declaration large enough to drop"},
			"cccccccccccccccccccc":{"type":"string","description":"a very long description repeated to make this declaration large enough to drop"}
		}}`)},
	}

	full, dropped := RenderDeclarations(tools, 0)
	if dropped != 0 {
		t.Fatalf("no budget should drop nothing, dropped %d", dropped)
	}
	if !strings.Contains(full, "huge") || !strings.Contains(full, "small") {
		t.Fatalf("unbounded block is missing tools:\n%s", full)
	}

	bounded, dropped := RenderDeclarations(tools, estimateTokens(full)/2)
	if dropped != 1 {
		t.Fatalf("want the largest declaration dropped, dropped %d", dropped)
	}
	if strings.Contains(bounded, "huge(") {
		t.Fatalf("largest declaration should have been dropped:\n%s", bounded)
	}
	if !strings.Contains(bounded, "small(") {
		t.Fatalf("small declaration should have survived:\n%s", bounded)
	}
}

func TestSearchToolsRanking(t *testing.T) {
	tools := []ToolSpec{
		{Name: "read", Description: "Read a file"},
		{Name: "file_search", Description: "Find files by name"},
		{Name: "shell", Description: "Run a command"},
	}
	got := SearchTools(tools, "file", 2)
	if len(got) != 2 {
		t.Fatalf("want 2 results, got %d", len(got))
	}
	if got[0]["name"] != "file_search" {
		t.Fatalf("want the name match first, got %v", got[0]["name"])
	}
	if len(SearchTools(tools, "nothingmatchesthis", 5)) != 0 {
		t.Fatal("want no results for an unmatched query")
	}
}

func TestSearchToolsRanksByWordsMatched(t *testing.T) {
	tools := []ToolSpec{
		{Name: "mcp__other__app", Description: "app app app app app"}, // one word, many mentions
		{Name: "mcp__peekaboo__app", Description: "peekaboo"},         // two query words
	}
	got := SearchTools(tools, "peekaboo app", 0)
	if len(got) < 2 || got[0]["name"] != "mcp__peekaboo__app" {
		t.Fatalf("two-word match must outrank repeated single-word mentions: %v", got)
	}
}

func TestSearchToolsWholeNameFirst(t *testing.T) {
	tools := []ToolSpec{
		{Name: "search", Description: "searches things"},
		{Name: "mcp__x__search_history", Description: "search"},
	}
	got := SearchTools(tools, "search", 0)
	if got[0]["name"] != "search" {
		t.Fatalf("whole-name match must rank first: %v", got)
	}
}

func TestSearchToolsCJK(t *testing.T) {
	tools := []ToolSpec{
		{Name: "mcp__search__history", Description: "搜索记录 历史记录查询"},
		{Name: "mcp__other__thing", Description: "unrelated"},
	}
	got := SearchTools(tools, "搜索记录", 0)
	if len(got) == 0 || got[0]["name"] != "mcp__search__history" {
		t.Fatalf("CJK query must find the Chinese-described tool: %v", got)
	}
}

func TestSearchToolsCanonicalEquivalence(t *testing.T) {
	tools := []ToolSpec{{Name: "cafe_menu", Description: "café menu"}}
	a := SearchTools(tools, "café", 0)  // precomposed
	b := SearchTools(tools, "café", 0) // decomposed
	if len(a) == 0 || len(b) == 0 {
		t.Fatalf("both forms must match: %v %v", a, b)
	}
	if a[0]["name"] != b[0]["name"] {
		t.Fatalf("canonically equivalent queries must agree: %v vs %v", a, b)
	}
}

func TestSearchToolsEmptyAndLimit(t *testing.T) {
	tools := []ToolSpec{{Name: "a", Description: "x"}, {Name: "b", Description: "x"}}
	if got := SearchTools(tools, "   ", 0); len(got) != 0 {
		t.Fatalf("empty query must return nothing: %v", got)
	}
	if got := SearchTools(tools, "x", 1); len(got) != 1 {
		t.Fatalf("limit must be honoured: %v", got)
	}
}

func TestSearchToolsNamespaceScope(t *testing.T) {
	tools := []ToolSpec{
		{Name: "mcp__a__search", Description: "search"},
		{Name: "mcp__b__search", Description: "search"},
	}
	got := SearchToolsIn(tools, "search", 0, "mcp__b")
	if len(got) != 1 || got[0]["name"] != "mcp__b__search" {
		t.Fatalf("namespace scope must filter: %v", got)
	}
}

func TestRenderDeclarationsPerToolCap(t *testing.T) {
	props := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		props = append(props, fmt.Sprintf(`"f%d":{"type":"string","description":"field %d with a long description"}`, i, i))
	}
	huge := ToolSpec{
		Name:        "monster",
		Description: "one huge tool",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` + strings.Join(props, ",") + `}}`),
		OutputSchema: json.RawMessage(`{"oneOf":[` +
			`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"number"}},"discriminator":{"propertyName":"kind"}},` +
			`{"type":"object","properties":{"c":{"type":"boolean"}}},` +
			`{"type":"object","properties":{"d":{"type":"string"}}}]}`),
	}
	small := func(name string) ToolSpec {
		return ToolSpec{Name: name, Description: "small " + name, InputSchema: json.RawMessage(`{"type":"object"}`)}
	}
	tools := []ToolSpec{huge, small("a"), small("b"), small("c"), small("d")}
	block, report, dropped := RenderDeclarationsReport(tools, 200)
	if dropped != 0 {
		t.Fatalf("small tools must not be dropped for one huge tool, dropped=%d", dropped)
	}
	if report.Summarised != 1 {
		t.Fatalf("want the huge tool summarised, report=%+v", report)
	}
	for _, name := range []string{"a", "b", "c", "d"} {
		if !strings.Contains(block, name+"(") {
			t.Fatalf("small tool %q crowded out by the monster:\n%s", name, block)
		}
	}
	if !strings.Contains(block, "describeTool(") {
		t.Fatalf("summarised declaration must point at describeTool:\n%s", block)
	}
	if strings.Contains(block, `"b": number`) && strings.Contains(block, "oneOf") {
		t.Fatalf("union must render summarised, not as full object bodies:\n%s", block)
	}
}

func TestRenderToolDeclarationRefEscapes(t *testing.T) {
	spec := ToolSpec{
		Name: "t",
		InputSchema: json.RawMessage(`{"type":"object","properties":{
			"slash": {"$ref":"#/$defs/a~1b"},
			"tilde": {"$ref":"#/$defs/a~0b"},
			"bad":   {"$ref":"#/$defs/%E0"},
			"missing": {"$ref":"#/$defs/nope"},
			"self":  {"$ref":"#/properties/self"}
		}}`),
	}
	// $defs live at the root; rebuild with a root that has them.
	spec.InputSchema = json.RawMessage(`{"type":"object","$defs":{
		"a/b": {"type":"string"},
		"a~b": {"type":"number"}
	},"properties":{
		"slash": {"$ref":"#/$defs/a~1b"},
		"tilde": {"$ref":"#/$defs/a~0b"},
		"bad":   {"$ref":"#/$defs/%E0"},
		"missing": {"$ref":"#/$defs/nope"}
	}}`)
	out := RenderToolDeclaration(spec)
	if !strings.Contains(out, "slash?: string") {
		t.Fatalf("~1 must decode to /:\n%s", out)
	}
	if !strings.Contains(out, "tilde?: number") {
		t.Fatalf("~0 must decode to ~:\n%s", out)
	}
	if !strings.Contains(out, "bad?: unknown") || !strings.Contains(out, "missing?: unknown") {
		t.Fatalf("unresolvable refs must render unknown, never fail:\n%s", out)
	}
}

func TestRenderToolDeclarationNeverFails(t *testing.T) {
	// However malformed, a schema must render, not fail the whole block.
	specs := []ToolSpec{
		{Name: "a", InputSchema: json.RawMessage(`{"$ref":"#:not-a-pointer"}`)},
		{Name: "b", InputSchema: json.RawMessage(`{not json`)},
		{Name: "c", InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"#/$defs/%E0"}}}`)},
	}
	block, dropped := RenderDeclarations(specs, 1000)
	if dropped != 0 {
		t.Fatalf("no tool may be dropped for a bad schema: %d", dropped)
	}
	for _, name := range []string{"a", "b", "c"} {
		if !strings.Contains(block, name+"(") {
			t.Fatalf("tool %q missing from block:\n%s", name, block)
		}
	}
}
