package runtime

import (
	"fmt"
	"regexp"
	"strings"
)

// ansiEscRe matches ANSI CSI sequences, OSC sequences, and charset designators.
var ansiEscRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]|\x1b\][^\x07]*\x07|\x1b[()][A-Z0-9]`)

// sanitizeOutput strips ANSI escape sequences, control characters, and GHA
// workflow command markers from untrusted sandbox output. External sinks
// consume it through TranscriptError.DisplayMessage.
func sanitizeOutput(s string) string {
	return sanitize(s, false)
}

// SanitizeOutput is sanitizeOutput for callers outside this package that
// print untrusted strings (such as event fields) to a CI log.
func SanitizeOutput(s string) string {
	return sanitizeOutput(s)
}

// sanitizeStreamText is like sanitizeOutput but preserves newlines for
// streaming text/thinking deltas. Within a single input, "::" is broken
// into ": :"; a caller concatenating separately sanitized chunks owns the
// chunk boundaries, where a trailing and a leading colon can still meet.
func sanitizeStreamText(s string) string {
	return sanitize(s, true)
}

func sanitize(s string, preserveNewlines bool) string {
	s = ansiEscRe.ReplaceAllString(s, "")
	// A single non-overlapping ReplaceAll pass reconstitutes "::" at the
	// seam of two replacements (":::" -> ": ::"), so break colon pairs to
	// a fixed point: no output contains "::" and re-sanitizing is a no-op.
	// At most two passes run: the first leaves no colon run longer than
	// two (every seam pair sits between inserted spaces), and the second
	// breaks those isolated pairs without creating new ones.
	for strings.Contains(s, "::") {
		s = strings.ReplaceAll(s, "::", ": :")
	}
	for _, enc := range []string{"%0A", "%0a", "%0D", "%0d"} {
		s = strings.ReplaceAll(s, enc, " ")
	}
	var buf strings.Builder
	buf.Grow(len(s))
	for _, r := range s {
		if (r >= 0x20 && r < 0x7F) || r > 0x9F {
			buf.WriteRune(r)
		} else if preserveNewlines && r == '\n' {
			buf.WriteByte('\n')
		} else {
			buf.WriteByte(' ')
		}
	}
	return buf.String()
}

// QuoteForLog quotes s for one log line: %q escapes newlines and control
// characters, and a legacy "##[" workflow command, which the runner matches
// anywhere in a line, is broken up.
func QuoteForLog(s string) string {
	return strings.ReplaceAll(fmt.Sprintf("%q", s), "##[", `#\#[`)
}

// pathForLog renders a path or file name that came from the sandbox, or is
// built from one, for a log line: sanitizeOutput strips control characters
// and breaks up the workflow-command "::" form, and QuoteForLog breaks up the
// legacy "##[" form the runner matches anywhere in a line. Neither does both.
func pathForLog(s string) string { return QuoteForLog(sanitizeOutput(s)) }

// logSafeError is an error whose text is printed as pathForLog prints a
// path, for an error that names a path from the sandbox's file tree.
// errors.Is and errors.As still see the wrapped error.
type logSafeError struct{ err error }

func (e logSafeError) Error() string { return pathForLog(e.err.Error()) }

func (e logSafeError) Unwrap() error { return e.err }
