package codemode

import (
	"strings"
	"unicode"
)

// ToIdentifier maps a tool name onto a JavaScript identifier, replacing every
// character that is not valid in one with '_'. A script can address a tool as
// tools["my-tool"] or tools.my_tool and get the same tool.
func ToIdentifier(name string) string {
	if name == "" {
		return "_"
	}
	var b strings.Builder
	b.Grow(len(name))
	for i, r := range name {
		valid := r == '_' || r == '$' || unicode.IsLetter(r) || (i > 0 && unicode.IsDigit(r))
		if valid {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	return b.String()
}
