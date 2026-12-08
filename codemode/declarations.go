package codemode

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// declIndent is one level of TypeScript indentation in rendered declarations.
const declIndent = "  "

// RenderToolDeclaration renders one tool as a TypeScript method declaration,
// with no budget applied. describeTool returns this for tools a description
// didn't list.
func RenderToolDeclaration(spec ToolSpec) string {
	var b strings.Builder
	renderMethodWithTags(&b, spec, 0, true)
	return strings.TrimRight(b.String(), "\n")
}

// RenderDeclarations renders every tool into a `declare const tools: {...}`
// block, bounded by budgetTokens (estimated at four characters per token).
// The second return value reports how many tools were left out.
func RenderDeclarations(tools []ToolSpec, budgetTokens int) (string, int) {
	block, _, dropped := RenderDeclarationsReport(tools, budgetTokens)
	return block, dropped
}

// DeclReport counts how each tool's declaration was rendered.
type DeclReport struct {
	Full       int
	Summarised int
	Dropped    int
}

// RenderDeclarationsReport renders the declaration block like
// RenderDeclarations and also reports how many declarations were rendered in
// full, summarised under the per-tool cap, or dropped.
//
// Per-tool cap: one tool whose declaration alone exceeds a quarter of the
// budget is rendered in summary form rather than dropped, so a single monster
// tool cannot crowd out every other declaration. The total budget and the
// drop-largest-first behaviour still apply to the many-small-tools case.
func RenderDeclarationsReport(tools []ToolSpec, budgetTokens int) (string, DeclReport, int) {
	var report DeclReport
	if len(tools) == 0 {
		return "", report, 0
	}
	sorted := make([]ToolSpec, len(tools))
	copy(sorted, tools)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	perToolCap := 0
	if budgetTokens > 0 {
		perToolCap = max(budgetTokens/4, 64)
	}
	capped := make([]ToolSpec, len(sorted))
	copy(capped, sorted)
	for i, spec := range sorted {
		if perToolCap > 0 && estimateTokens(RenderToolDeclaration(spec)) > perToolCap {
			capped[i] = summariseSpec(spec, perToolCap)
			report.Summarised++
		} else {
			report.Full++
		}
	}

	block := renderBlock(capped, true)
	if budgetTokens <= 0 || estimateTokens(block) <= budgetTokens {
		return block, report, 0
	}

	block = renderBlock(capped, false)
	if estimateTokens(block) <= budgetTokens {
		return block, report, 0
	}

	kept := make([]ToolSpec, len(capped))
	copy(kept, capped)
	for len(kept) > 1 {
		largest, size := 0, 0
		for i, spec := range kept {
			if n := len(RenderToolDeclaration(spec)); n > size {
				largest, size = i, n
			}
		}
		kept = append(kept[:largest], kept[largest+1:]...)
		block = renderBlock(kept, false)
		if estimateTokens(block) <= budgetTokens {
			break
		}
	}
	dropped := len(capped) - len(kept)
	report.Dropped = dropped
	report.Full -= min(report.Full, dropped)
	return block, report, dropped
}

// summariseSpec returns a copy of spec whose schemas render in summary form:
// bulky type bodies are reduced to field names and discriminators, and the
// declaration points at describeTool for the full text. The summary is shrunk
// (fewer properties kept) until it fits within capTokens.
func summariseSpec(spec ToolSpec, capTokens int) ToolSpec {
	for _, maxProps := range []int{20, 8, 3, 0} {
		out := spec
		out.InputSchema = summariseSchema(spec.InputSchema, maxProps)
		out.OutputSchema = summariseSchema(spec.OutputSchema, maxProps)
		desc := "Full declaration: describeTool(" + strconv.Quote(spec.Name) + ")"
		if spec.Description != "" {
			out.Description = spec.Description + "\n" + desc
		} else {
			out.Description = desc
		}
		if estimateTokens(RenderToolDeclaration(out)) <= capTokens || maxProps == 0 {
			return out
		}
	}
	return spec
}

// summariseSchema renders a schema as a compact summary: object properties
// keep their names and scalar types (at most maxProps of them), unions keep
// their members' field names, and anything else collapses to a shallow form.
func summariseSchema(raw json.RawMessage, maxProps int) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	s := summariseNode(doc, maxProps)
	out, err := json.Marshal(s)
	if err != nil {
		return raw
	}
	return out
}

func summariseNode(node map[string]any, maxProps int) map[string]any {
	if ref, ok := node["$ref"].(string); ok {
		node = map[string]any{"type": "unknown", "description": "resolves to " + ref}
		return node
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		if variants, ok := node[key].([]any); ok && len(variants) > 0 {
			names := []string{}
			for _, v := range variants {
				obj, ok := v.(map[string]any)
				if !ok {
					names = append(names, "unknown")
					continue
				}
				names = append(names, summariseObjectLabel(obj))
			}
			return map[string]any{"type": "unknown", "description": "union: " + strings.Join(names, " | ")}
		}
	}
	if props, ok := node["properties"].(map[string]any); ok && len(props) > 0 {
		names := make([]string, 0, len(props))
		for name := range props {
			names = append(names, name)
		}
		sort.Strings(names)
		if len(names) > maxProps {
			names = names[:maxProps]
		}
		shallow := map[string]any{}
		for _, name := range names {
			prop, _ := props[name].(map[string]any)
			shallow[name] = summariseProp(prop)
		}
		out := map[string]any{"type": "object", "properties": shallow}
		if req, ok := node["required"].([]any); ok {
			out["required"] = req
		}
		if len(props) > maxProps {
			out["additionalProperties"] = map[string]any{"type": "unknown"}
		}
		return out
	}
	return map[string]any{"type": "unknown"}
}

// summariseProp keeps a property's scalar type and collapses the rest.
func summariseProp(prop map[string]any) map[string]any {
	if prop == nil {
		return map[string]any{"type": "unknown"}
	}
	switch t := prop["type"].(type) {
	case string:
		switch t {
		case "string", "boolean", "number", "integer", "null":
			return map[string]any{"type": t}
		}
	}
	if _, ok := prop["enum"]; ok {
		return map[string]any{"type": "string", "description": "enum"}
	}
	if _, ok := prop["const"]; ok {
		return map[string]any{"type": "string", "description": "const"}
	}
	return map[string]any{"type": "unknown"}
}

// summariseObjectLabel renders one union member as its field names plus a
// discriminator, the shape pi settled on for summarised unions.
func summariseObjectLabel(obj map[string]any) string {
	props, _ := obj["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	label := "{" + strings.Join(names, ", ") + "}"
	if disc, ok := obj["discriminator"].(map[string]any); ok {
		if prop, ok := disc["propertyName"].(string); ok {
			label += " (discriminator: " + prop + ")"
		}
	}
	return label
}

func renderBlock(tools []ToolSpec, includeTags bool) string {
	var b strings.Builder
	b.WriteString("declare const tools: {\n")
	for _, spec := range tools {
		renderMethodWithTags(&b, spec, 1, includeTags)
	}
	b.WriteString("};")
	return b.String()
}

func renderMethodWithTags(b *strings.Builder, spec ToolSpec, depth int, includeTags bool) {
	pad := strings.Repeat(declIndent, depth)
	if spec.Description != "" {
		writeDocComment(b, spec.Description, pad)
	}
	name := ToIdentifier(spec.Name)
	if !isIdentifier(name) {
		name = strconv.Quote(spec.Name)
	}
	args := renderSchemaType(spec.InputSchema, depth, includeTags)
	out := renderSchemaType(spec.OutputSchema, depth, includeTags)
	if out == "" {
		out = "unknown"
	}
	fmt.Fprintf(b, "%s%s(args: %s): Promise<%s>;\n", pad, name, args, out)
}

// isIdentifier reports whether name can be written as a bare TypeScript method
// name rather than a quoted one.
func isIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_' || r == '$' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// writeDocComment writes a JSDoc comment, one line per description line.
func writeDocComment(b *strings.Builder, text, pad string) {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) == 1 {
		fmt.Fprintf(b, "%s/** %s */\n", pad, strings.TrimSpace(lines[0]))
		return
	}
	fmt.Fprintf(b, "%s/**\n", pad)
	for _, line := range lines {
		fmt.Fprintf(b, "%s * %s\n", pad, strings.TrimSpace(line))
	}
	fmt.Fprintf(b, "%s */\n", pad)
}

// renderSchemaType renders a JSON Schema as a TypeScript type. Unknown or
// unsupported shapes render as `unknown`, never as a guess.
func renderSchemaType(raw json.RawMessage, depth int, includeTags bool) string {
	if len(raw) == 0 {
		return "unknown"
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "unknown"
	}
	r := &schemaRenderer{root: doc, includeTags: includeTags}
	return r.render(doc, depth, 0)
}

// schemaRenderer renders one schema document, resolving its local references.
type schemaRenderer struct {
	root        map[string]any
	includeTags bool
}

const maxSchemaDepth = 8

func (r *schemaRenderer) render(schema map[string]any, depth, level int) string {
	if schema == nil || level > maxSchemaDepth {
		return "unknown"
	}
	if resolved, ok := r.resolveRef(schema, level); ok {
		schema = resolved
	}
	if out, ok := r.renderLiteralSchema(schema); ok {
		return out
	}
	if out, ok := r.renderComposite(schema, depth, level); ok {
		return out
	}

	types := schemaTypes(schema)
	if len(types) == 0 {
		// A nested object schema often omits "type" but carries properties.
		if _, ok := schema["properties"]; !ok {
			return "unknown"
		}
		types = []string{"object"}
	}
	if len(types) > 1 {
		return r.renderTypeUnion(types, schema, depth, level)
	}
	return r.renderSingleType(types[0], schema, depth, level)
}

// renderLiteralSchema renders the single-value forms: const and enum.
func (r *schemaRenderer) renderLiteralSchema(schema map[string]any) (string, bool) {
	if constVal, ok := schema["const"]; ok {
		return renderLiteral(constVal), true
	}
	raw, ok := schema["enum"].([]any)
	if !ok || len(raw) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(raw))
	for _, item := range raw {
		parts = append(parts, renderLiteral(item))
	}
	return strings.Join(parts, " | "), true
}

// renderComposite renders the schema-combining forms: oneOf, anyOf and allOf.
func (r *schemaRenderer) renderComposite(schema map[string]any, depth, level int) (string, bool) {
	for _, key := range []string{"oneOf", "anyOf"} {
		variants, ok := schema[key].([]any)
		if !ok || len(variants) == 0 {
			continue
		}
		parts := make([]string, 0, len(variants))
		for _, v := range variants {
			obj, ok := v.(map[string]any)
			if !ok {
				parts = append(parts, "unknown")
				continue
			}
			parts = append(parts, r.render(obj, depth, level+1))
		}
		return strings.Join(parts, " | "), true
	}

	all, ok := schema["allOf"].([]any)
	if !ok || len(all) == 0 {
		return "", false
	}
	var merged map[string]any
	for _, v := range all {
		obj, ok := v.(map[string]any)
		if !ok {
			continue
		}
		merged = mergeSchema(merged, obj)
	}
	if merged == nil {
		return "", false
	}
	return r.render(merged, depth, level+1), true
}

// renderTypeUnion renders a schema that declares several types, such as
// {"type": ["string", "null"]}.
func (r *schemaRenderer) renderTypeUnion(types []string, schema map[string]any, depth, level int) string {
	parts := make([]string, 0, len(types))
	for _, t := range types {
		clone := copySchema(schema)
		clone["type"] = t
		parts = append(parts, r.render(clone, depth, level+1))
	}
	return strings.Join(parts, " | ")
}

// renderSingleType renders one declared type.
func (r *schemaRenderer) renderSingleType(kind string, schema map[string]any, depth, level int) string {
	switch kind {
	case "string", "boolean", "number", "integer":
		return kind
	case "null":
		return "null"
	case "array":
		return r.renderArray(schema, depth, level)
	case "object":
		return r.renderObject(schema, depth, level)
	default:
		return "unknown"
	}
}

// renderArray renders an array schema's element type.
func (r *schemaRenderer) renderArray(schema map[string]any, depth, level int) string {
	items, _ := schema["items"].(map[string]any)
	elem := "unknown"
	if items != nil {
		elem = r.render(items, depth, level+1)
	}
	if strings.Contains(elem, " |") {
		elem = "(" + elem + ")"
	}
	return elem + "[]"
}

func (r *schemaRenderer) renderObject(schema map[string]any, depth, level int) string {
	props, _ := schema["properties"].(map[string]any)
	required := map[string]bool{}
	if list, ok := schema["required"].([]any); ok {
		for _, item := range list {
			if name, ok := item.(string); ok {
				required[name] = true
			}
		}
	}
	pad := strings.Repeat(declIndent, depth+1)
	closing := strings.Repeat(declIndent, depth)

	if len(props) == 0 {
		if extra, ok := schema["additionalProperties"].(map[string]any); ok {
			return "Record<string, " + r.render(extra, depth, level+1) + ">"
		}
		return "Record<string, unknown>"
	}

	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	b.WriteString("{\n")
	for _, name := range names {
		propSchema, _ := props[name].(map[string]any)
		if desc, ok := propSchema["description"].(string); ok && desc != "" {
			writeDocComment(&b, desc, pad)
		}
		typeName := r.render(propSchema, depth+1, level+1)
		optional := ""
		if !required[name] {
			optional = "?"
		}
		key := name
		if !isIdentifier(name) {
			key = strconv.Quote(name)
		}
		fmt.Fprintf(&b, "%s%s%s: %s;", pad, key, optional, typeName)
		if r.includeTags {
			if tags := constraintTags(propSchema); len(tags) > 0 {
				fmt.Fprintf(&b, " // %s", strings.Join(tags, " "))
			}
		}
		b.WriteString("\n")
	}
	b.WriteString(closing + "}")
	return b.String()
}

// constraintTags renders the schema keywords whose meaning a TypeScript type
// can't carry.
func constraintTags(schema map[string]any) []string {
	var tags []string
	// TypeScript has no integer type, so that constraint is worth repeating.
	if v, ok := schema["type"].(string); ok && v == "integer" {
		tags = append(tags, "@integer")
	}
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"} {
		if v, ok := schema[key]; ok {
			tags = append(tags, fmt.Sprintf("@%s %v", key, formatNumber(v)))
		}
	}
	for _, key := range []string{"minLength", "maxLength", "minItems", "maxItems"} {
		if v, ok := schema[key]; ok {
			tags = append(tags, fmt.Sprintf("@%s %v", key, formatNumber(v)))
		}
	}
	if v, ok := schema["pattern"].(string); ok && v != "" {
		tags = append(tags, "@pattern "+v)
	}
	if v, ok := schema["default"]; ok {
		tags = append(tags, "@default "+renderLiteral(v))
	}
	return tags
}

func formatNumber(v any) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

// renderLiteral renders a JSON value as a TypeScript literal.
func renderLiteral(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(val)
	case bool:
		return strconv.FormatBool(val)
	case float64:
		return formatNumber(val)
	default:
		raw, err := json.Marshal(val)
		if err != nil {
			return "unknown"
		}
		return string(raw)
	}
}

// resolveRef expands a local reference against the schema's own document.
// Recursive and remote references stay unresolved, and render as `unknown`.
func (r *schemaRenderer) resolveRef(schema map[string]any, level int) (map[string]any, bool) {
	ref, ok := schema["$ref"].(string)
	if !ok || !strings.HasPrefix(ref, "#/") || level > maxSchemaDepth {
		return nil, false
	}
	node := any(r.root)
	for part := range strings.SplitSeq(strings.TrimPrefix(ref, "#/"), "/") {
		obj, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		// JSON Pointer escapes: ~1 is / and ~0 is ~. Segments are matched
		// literally otherwise; a malformed percent escape is just a key that
		// doesn't exist and renders as unknown, never a render failure.
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		node, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	resolved, ok := node.(map[string]any)
	if !ok {
		return nil, false
	}
	// A reference that points at itself would recurse forever.
	if _, stillRef := resolved["$ref"]; stillRef && resolved["$ref"] == ref {
		return nil, false
	}
	return resolved, true
}

// schemaTypes returns the schema's declared types, defaulting an absent type to
// an empty list rather than assuming one.
func schemaTypes(schema map[string]any) []string {
	switch t := schema["type"].(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if name, ok := item.(string); ok {
				out = append(out, name)
			}
		}
		return out
	default:
		return nil
	}
}

func copySchema(schema map[string]any) map[string]any {
	out := make(map[string]any, len(schema))
	maps.Copy(out, schema)
	return out
}

// mergeSchema merges allOf members shallowly: later properties win, required
// lists concatenate, and every other keyword is taken from the first member
// that sets it.
func mergeSchema(dst, src map[string]any) map[string]any {
	if dst == nil {
		dst = map[string]any{}
	}
	for k, v := range src {
		switch k {
		case "properties":
			existing, _ := dst[k].(map[string]any)
			if existing == nil {
				existing = map[string]any{}
			}
			incoming, _ := v.(map[string]any)
			maps.Copy(existing, incoming)
			dst[k] = existing
		case "required":
			existing, _ := dst[k].([]any)
			incoming, _ := v.([]any)
			dst[k] = append(existing, incoming...)
		default:
			if _, ok := dst[k]; !ok {
				dst[k] = v
			}
		}
	}
	return dst
}

// estimateTokens approximates a token count at four characters per token. It
// only needs to be stable and roughly right; it decides what to drop.
func estimateTokens(s string) int { return (len(s) + 3) / 4 }

// FindTool looks a tool up by name or by identifier.
func FindTool(tools []ToolSpec, name string) (ToolSpec, bool) {
	for _, spec := range tools {
		if spec.Name == name || ToIdentifier(spec.Name) == name {
			return spec, true
		}
	}
	return ToolSpec{}, false
}

// SearchTools ranks tools against a query and returns the best matches as
// {name, description} entries. See SearchToolsIn for the scoring rules.
func SearchTools(tools []ToolSpec, query string, limit int) []map[string]any {
	return SearchToolsIn(tools, query, limit, "")
}

// SearchToolsIn ranks tools against a query, optionally scoped to one
// namespace (the server part of an mcp__server__tool name). Scoring:
//   - matching more of the query's distinct words always beats matching fewer;
//   - a query word in the tool's name outranks any number of description
//     mentions of that word;
//   - the whole query equal to the tool's name gets a large bonus.
//
// Queries are normalised (case-folded, combining marks stripped so café and
// café agree) and segmented, so scripts without spaces between words, such as
// CJK text, still match: Han/Hiragana/Katakana/Thai runs are broken into
// unigrams and bigrams. Ties break on tool name, so results are deterministic.
// An empty query returns nothing.
func SearchToolsIn(tools []ToolSpec, query string, limit int, namespace string) []map[string]any {
	words := queryWords(query)
	if len(words) == 0 {
		return nil
	}
	q := normalizeText(query)
	type scored struct {
		spec    ToolSpec
		score   int
		matched int
	}
	results := make([]scored, 0, len(tools))
	for _, spec := range tools {
		if namespace != "" && !strings.HasPrefix(spec.Name, namespace+"__") && ToIdentifier(spec.Name) != namespace {
			continue
		}
		name := normalizeText(ToIdentifier(spec.Name))
		desc := normalizeText(spec.Description)
		score, matched := 0, 0
		if q != "" && name == q {
			score += 100
		}
		seen := map[string]bool{}
		for _, w := range words {
			if seen[w] {
				continue
			}
			seen[w] = true
			switch {
			case name == w:
				score += 20
				matched++
			case strings.Contains(name, w):
				score += 10
				matched++
			}
			if strings.Contains(desc, w) {
				score += 2
				matched++
			}
		}
		if score > 0 {
			results = append(results, scored{spec: spec, score: score, matched: matched})
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].matched != results[j].matched {
			return results[i].matched > results[j].matched
		}
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].spec.Name < results[j].spec.Name
	})
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	out := make([]map[string]any, 0, len(results))
	for _, r := range results {
		out = append(out, map[string]any{
			"name":        ToIdentifier(r.spec.Name),
			"description": r.spec.Description,
		})
	}
	return out
}

// normalizeText case-folds and strips combining marks, so canonically
// equivalent text (café vs café) compares equal without a normalisation
// dependency.
func normalizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// queryWords splits a query into match words: whitespace-separated runs, with
// Han, Hiragana, Katakana and Thai runs further broken into unigrams and
// bigrams so space-less scripts still match.
func queryWords(query string) []string {
	var words []string
	for _, field := range strings.Fields(normalizeText(query)) {
		runes := []rune(field)
		i := 0
		for i < len(runes) {
			if isSegmentScript(runes[i]) {
				start := i
				for i < len(runes) && isSegmentScript(runes[i]) {
					i++
				}
				run := runes[start:i]
				words = append(words, string(run))
				// Unigrams and bigrams, so space-less CJK queries still match.
				for j := 0; j < len(run); j++ {
					words = append(words, string(run[j]))
					if j+1 < len(run) {
						words = append(words, string(run[j:j+2]))
					}
				}
				continue
			}
			start := i
			for i < len(runes) && !isSegmentScript(runes[i]) {
				i++
			}
			words = append(words, string(runes[start:i]))
		}
	}
	return words
}

// isSegmentScript reports whether r belongs to a script that does not delimit
// words with spaces.
func isSegmentScript(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Thai, r)
}
