package codemode

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestParseSourceWithoutOptions(t *testing.T) {
	src, err := ParseSource("return 1;")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src.Code != "return 1;" {
		t.Fatalf("code changed: %q", src.Code)
	}
	if src.Options != (SourceOptions{}) {
		t.Fatalf("want no options, got %+v", src.Options)
	}
}

func TestParseSourceWithOptions(t *testing.T) {
	src, err := ParseSource("// @options: {\"max_output_tokens\": 2000, \"timeout_ms\": 60000}\nreturn 1;")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if src.Options.MaxOutputTokens != 2000 || src.Options.TimeoutMS != 60000 {
		t.Fatalf("options not parsed: %+v", src.Options)
	}
	// The options line becomes an empty line so line numbers still match.
	if len(src.Code) == 0 || src.Code[0] != '\n' {
		t.Fatalf("options line not replaced with an empty line: %q", src.Code)
	}
}

func TestParseSourceOptionsErrors(t *testing.T) {
	cases := map[string]string{
		"no json":         "// @options:\nreturn 1;",
		"bad json":        "// @options: {oops}\nreturn 1;",
		"unknown field":   "// @options: {\"nope\": 1}\nreturn 1;",
		"options only":    "// @options: {\"timeout_ms\": 1000}",
		"zero timeout":    "// @options: {\"timeout_ms\": 0}\nreturn 1;",
		"negative tokens": "// @options: {\"max_output_tokens\": -5}\nreturn 1;",
		"empty script":    "  \n\t",
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSource(script); err == nil {
				t.Fatalf("want an error for %q", script)
			}
		})
	}
}

func TestParseSourceOptionsNotOnFirstLine(t *testing.T) {
	// An options line anywhere but the first must fail loudly, naming the line:
	// silently running on the default budget is worse than refusing.
	cases := map[string]struct {
		script   string
		wantLine int
	}{
		"second line":    {"const a = 1;\n// @options: {\"timeout_ms\": 100}\nreturn a;", 2},
		"after blank":    {"\n// @options: {\"timeout_ms\": 100}\nreturn 1;", 2},
		"after comment":  {"// hello\n// @options: {}\nreturn 1;", 2},
		"indented third": {"const a = 1;\nconst b = 2;\n  // @options: {\"timeout_ms\": 100}\nreturn a;", 3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSource(tc.script)
			if err == nil {
				t.Fatalf("want an error for %q", tc.script)
			}
			if _, ok := errors.AsType[*SourceError](err); !ok {
				t.Fatalf("want a SourceError, got %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("line %d:", tc.wantLine)) {
				t.Fatalf("want line %d, got %v", tc.wantLine, err)
			}
			if !strings.Contains(err.Error(), "first line") {
				t.Fatalf("error should say options must be first: %v", err)
			}
		})
	}
}

func TestToIdentifier(t *testing.T) {
	cases := map[string]string{
		"read":                    "read",
		"mcp__dev-radius__search": "mcp__dev_radius__search",
		"9lives":                  "_lives",
		"":                        "_",
		"a.b.c":                   "a_b_c",
		"keep_$dollar":            "keep_$dollar",
	}
	for in, want := range cases {
		if got := ToIdentifier(in); got != want {
			t.Fatalf("ToIdentifier(%q) = %q, want %q", in, got, want)
		}
	}
}
