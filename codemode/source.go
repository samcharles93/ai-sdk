package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrEmptyScript is returned when the source has no code to run.
var ErrEmptyScript = errors.New("codemode: script is empty")

// SourceError reports a malformed script before it reaches the VM.
type SourceError struct {
	Message string
}

func (e *SourceError) Error() string { return "codemode: " + e.Message }

// SourceOptions are the per-script knobs a script may set on its first line.
type SourceOptions struct {
	// MaxOutputTokens caps the model-facing output of this call. Zero means
	// the caller's default applies.
	MaxOutputTokens int
	// TimeoutMS overrides the sandbox deadline for this call. Zero means the
	// sandbox default applies.
	TimeoutMS int
}

// Source is a parsed script: the code to run and the options it declared.
type Source struct {
	Code    string
	Options SourceOptions
}

// optionsPrefix introduces an options line. It must be the first line.
const optionsPrefix = "// @options:"

// ParseSource parses a script whose first line may be an options line, such as
//
//	// @options: {"max_output_tokens": 2000, "timeout_ms": 60000}
//
// The options line is replaced with an empty line, so line numbers in a stack
// trace still point at the line the model wrote.
func ParseSource(script string) (Source, error) {
	if strings.TrimSpace(script) == "" {
		return Source{}, ErrEmptyScript
	}

	first, rest, hasNewline := strings.Cut(script, "\n")
	trimmed := strings.TrimSpace(first)
	if !strings.HasPrefix(trimmed, optionsPrefix) {
		// An options line anywhere but the first is not an options line, and
		// silently ignoring it runs the script on the default budget while the
		// model believes it asked for its own. Refuse instead.
		if line, found := findOptionsLine(rest); found {
			return Source{}, &SourceError{Message: fmt.Sprintf("options line on line %d: %s must be the first line", line+1, optionsPrefix)}
		}
		return Source{Code: script}, nil
	}

	raw := strings.TrimSpace(strings.TrimPrefix(trimmed, optionsPrefix))
	if raw == "" {
		return Source{}, &SourceError{Message: "options line has no JSON"}
	}

	var decoded struct {
		MaxOutputTokens *int `json:"max_output_tokens"`
		TimeoutMS       *int `json:"timeout_ms"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decoded); err != nil {
		return Source{}, &SourceError{Message: "options line: " + err.Error()}
	}
	if decoded.MaxOutputTokens != nil && *decoded.MaxOutputTokens <= 0 {
		return Source{}, &SourceError{Message: "max_output_tokens must be positive"}
	}
	if decoded.TimeoutMS != nil && *decoded.TimeoutMS <= 0 {
		return Source{}, &SourceError{Message: "timeout_ms must be positive"}
	}
	if !hasNewline || strings.TrimSpace(rest) == "" {
		return Source{}, &SourceError{Message: "options line needs a script after it"}
	}

	var opts SourceOptions
	if decoded.MaxOutputTokens != nil {
		opts.MaxOutputTokens = *decoded.MaxOutputTokens
	}
	if decoded.TimeoutMS != nil {
		opts.TimeoutMS = *decoded.TimeoutMS
	}

	return Source{Code: "\n" + rest, Options: opts}, nil
}

// findOptionsLine reports the line number (zero-based, relative to rest) of the
// first line that starts with the options prefix.
func findOptionsLine(rest string) (int, bool) {
	for i, line := range strings.Split(rest, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), optionsPrefix) {
			return i, true
		}
	}
	return 0, false
}
