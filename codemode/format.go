package codemode

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// DefaultMaxOutputTokens is used by Format when the caller passes no budget.
const DefaultMaxOutputTokens = 10000

// Format renders a result for the model: a status line, the output items in
// order, one console block, and the failure if there was one. It returns the
// text and whether it had to be shortened to fit the token budget.
//
// The shape follows pi's codemode result, so a model that has seen one
// recognises the other.
func (r Result) Format(maxOutputTokens int) (string, bool) {
	if maxOutputTokens <= 0 {
		maxOutputTokens = DefaultMaxOutputTokens
	}
	return truncateToTokens(r.Render(), maxOutputTokens)
}

// Render builds the model-facing text with no token budget applied. Format is
// Render plus truncation; the caller spills Render to a file when it truncates
// the result, so the model can go and read what it lost.
func (r Result) Render() string {
	var b strings.Builder
	status := "Script completed"
	if !r.OK {
		status = "Script failed"
	}
	fmt.Fprintf(&b, "%s in %.2fs\n", status, r.Duration.Seconds())

	items := make([]string, 0, len(r.Output)+1)
	for _, item := range r.Output {
		if item.Console {
			continue
		}
		items = append(items, item.Text)
	}
	if value := r.Values(); value != "" {
		items = append(items, value)
	}

	for i, item := range items {
		if len(items) > 1 {
			fmt.Fprintf(&b, "==> text %d/%d <==\n", i+1, len(items))
		}
		b.WriteString(item)
		if !strings.HasSuffix(item, "\n") {
			b.WriteString("\n")
		}
	}

	var console []string
	for _, item := range r.Output {
		if item.Console {
			console = append(console, item.Text)
		}
	}
	if len(console) > 0 {
		b.WriteString("<console_output>\n")
		b.WriteString(strings.Join(console, "\n"))
		b.WriteString("\n</console_output>\n")
	}

	if !r.OK && r.Error != nil {
		fmt.Fprintf(&b, "Script error: %s\n", r.Error.Message)
		if stack := firstStackLines(r.Error.Stack, 3); stack != "" {
			b.WriteString(stack)
			b.WriteString("\n")
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

// firstStackLines keeps the first n frames of a stack trace: enough to locate
// the failure, short enough not to swamp the output.
func firstStackLines(stack string, n int) string {
	if stack == "" {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(stack), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[:n], "\n")
}

// truncateToTokens shortens text to an estimated token budget, keeping the
// start and the end around a marker. The head is kept longer than the tail
// because a script's summary usually comes last but its structure comes first.
func truncateToTokens(text string, maxTokens int) (string, bool) {
	budget := maxTokens * 4
	if len(text) <= budget {
		return text, false
	}
	head := budget * 3 / 4
	tail := budget - head
	if head <= 0 || tail <= 0 {
		return text[:runeBoundaryBack(text, min(len(text), budget))], true
	}
	// Cut on rune boundaries: slicing at a byte offset can split a multi-byte
	// rune or a surrogate pair and leave invalid UTF-8 in the model-facing text.
	head = runeBoundaryBack(text, head)
	tailStart := runeBoundaryFwd(text, len(text)-tail)
	if head >= tailStart {
		return text[:runeBoundaryBack(text, min(len(text), budget))], true
	}
	dropped := utf8.RuneCountInString(text[head:tailStart])
	marker := fmt.Sprintf("\n\n[... %d characters omitted, output over the %d token budget ...]\n\n", dropped, maxTokens)
	return text[:head] + marker + text[tailStart:], true
}

// runeBoundaryBack walks i back to the nearest rune start, so a cut never
// splits a multi-byte rune.
func runeBoundaryBack(s string, i int) int {
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// runeBoundaryFwd walks i forward to the nearest rune start, so a retained
// region never begins in the middle of a rune.
func runeBoundaryFwd(s string, i int) int {
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}
