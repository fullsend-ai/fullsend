package normentity

import (
	"strings"
	"unicode/utf8"
)

// Command token length bounds, in Unicode code points.
const (
	minCommandRunes = 2
	maxCommandRunes = 64
)

// isCommandSpace reports whether r is in the command-token whitespace set of
// normalized-entity v1: Unicode White_Space plus U+FEFF.
func isCommandSpace(r rune) bool {
	switch {
	case r >= 0x09 && r <= 0x0D, r == 0x20, r == 0x85, r == 0xA0, r == 0x1680,
		r >= 0x2000 && r <= 0x200A, r == 0x2028, r == 0x2029, r == 0x202F,
		r == 0x205F, r == 0x3000, r == 0xFEFF:
		return true
	}
	return false
}

// CommandToken derives the `command` member of a body, comment, or review
// record from its complete filtered text: the first whitespace-delimited
// token of the first line when it starts with `/` and has 2 to 64 code
// points. Otherwise there is no command token and the result is null; a
// token is never truncated to fit. The caller must pass text that has
// already passed the content-safety filter, so the command is derived from
// the same filtered revision as the text.
func CommandToken(filtered string) Field[string] {
	line, _, _ := strings.Cut(filtered, "\n")
	fields := strings.FieldsFunc(line, isCommandSpace)
	if len(fields) == 0 {
		return Null[string]()
	}
	tok := fields[0]
	if n := utf8.RuneCountInString(tok); !strings.HasPrefix(tok, "/") || n < minCommandRunes || n > maxCommandRunes {
		return Null[string]()
	}
	return Known(tok)
}
