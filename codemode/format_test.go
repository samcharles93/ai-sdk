package codemode

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateToTokensRuneSafe(t *testing.T) {
	// 4-byte emoji and CJK text, so cut points land inside multi-byte runes.
	emoji := strings.Repeat("🚀", 100)
	cjk := strings.Repeat("搜索记录", 100)
	mixed := strings.Repeat("aé🚀記", 100)
	cases := map[string]string{
		"emoji": emoji,
		"cjk":   cjk,
		"mixed": mixed,
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			// Sweep budgets so the cut lands at offset-1, offset and offset+1
			// relative to rune boundaries.
			for _, tokens := range []int{10, 25, 50, 99, 137} {
				out, truncated := truncateToTokens(text, tokens)
				if !truncated {
					continue
				}
				if !utf8.ValidString(out) {
					t.Fatalf("tokens=%d: output is not valid UTF-8", tokens)
				}
			}
		})
	}
}

func TestTruncateToTokensDroppedCount(t *testing.T) {
	text := strings.Repeat("🚀", 100) // 400 bytes, one rune per 4 bytes
	out, truncated := truncateToTokens(text, 10)
	if !truncated {
		t.Fatal("want truncation")
	}
	// The marker must count dropped runes, not bytes: budget is 40 bytes, so a
	// byte count would report ~360 while the rune count is ~90.
	i := strings.Index(out, "[... ")
	if i < 0 {
		t.Fatalf("no marker in %q", out)
	}
	var dropped int
	if _, err := fmt.Sscanf(out[i:], "[... %d characters omitted", &dropped); err != nil {
		t.Fatalf("cannot parse marker: %v", err)
	}
	end := strings.Index(out, "...]\n\n")
	if end < 0 {
		t.Fatalf("no marker end in %q", out)
	}
	kept := utf8.RuneCountInString(out[:i-2]) + utf8.RuneCountInString(out[end+6:])
	if total := utf8.RuneCountInString(text); dropped != total-kept {
		t.Fatalf("marker reports %d dropped, but %d runes were actually removed (total %d, kept %d)", dropped, total-kept, total, kept)
	}
	if !utf8.ValidString(out) {
		t.Fatal("output is not valid UTF-8")
	}
}

func TestTruncateToTokensShort(t *testing.T) {
	out, truncated := truncateToTokens("hello", 100)
	if truncated || out != "hello" {
		t.Fatalf("short text must pass through: %q %v", out, truncated)
	}
}

func TestResultFormatRuneSafe(t *testing.T) {
	r := Result{
		OK:       true,
		Duration: 1,
		Output:   []OutputItem{{Text: fmt.Sprintf("%s", strings.Repeat("🎉", 5000))}},
	}
	out, truncated := r.Format(10)
	if !truncated {
		t.Fatal("want truncation")
	}
	if !utf8.ValidString(out) {
		t.Fatal("Format output is not valid UTF-8")
	}
}
