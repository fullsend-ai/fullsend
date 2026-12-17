package security

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// Helpers for callers that see a PEM private key a line or a chunk at a time,
// such as a stream redactor, and so cannot rely on the private_key pattern,
// which needs the whole block in one string.

// pemLineMaxSpace bounds each gap inside a marker PEMLineBeginRe and
// PEMLineEndRe match: 1 to pemLineMaxSpace spaces or tabs. The scanner's
// markers accept any whitespace (\s+), newlines included; a stream redactor
// needs a bound so it can tell how far a marker can reach (PEMMarkerMaxLen).
const pemLineMaxSpace = 8

// PEMLineBeginRe and PEMLineEndRe match one private-key marker within a line:
// the scanner's markers with each gap limited to 1 to 8 spaces or tabs.
var (
	PEMLineBeginRe = regexp.MustCompile(pemMarkerPattern("BEGIN", `[ \t]{1,8}`))
	PEMLineEndRe   = regexp.MustCompile(pemMarkerPattern("END", `[ \t]{1,8}`))
)

// PEMMarkerMaxLen is the longest text PEMLineBeginRe or PEMLineEndRe can
// match: the longest marker with every gap at its bound.
const PEMMarkerMaxLen = len("-----BEGIN") + len("OPENSSH") + len("PRIVATE KEY-----") + 2*pemLineMaxSpace

// pemHeaderLineRe matches the RFC 1421 headers an encrypted key carries
// between its BEGIN marker and its body.
var pemHeaderLineRe = regexp.MustCompile(`\A(?:Proc-Type|DEK-Info):`)

// IsPEMBodyLine reports whether line, a whole line that follows a BEGIN
// marker, is nothing but key block: blank, a PEM header (Proc-Type:,
// DEK-Info:), or base64 characters only, of any length. Use it only once a
// BEGIN marker has been seen.
func IsPEMBodyLine(line string) bool {
	line = strings.TrimSpace(line)
	return line == "" || pemHeaderLineRe.MatchString(line) || keyBodyLineRe.MatchString(line)
}

// PEMBodyRunMin is the shortest run of key-body characters MaskPEMBodyRuns
// masks on its own. A PEM body line is 64 characters (76 for some tools), so
// every body line but the last holds a run this long whatever a logger puts
// around it, while English words and most identifiers are shorter.
// maskSurvivingKeyBodies masks whole base64 lines from 8 characters, but a
// run inside other text needs a longer floor to leave that text alone.
const PEMBodyRunMin = 16

// pemBodyRunRe matches a run of key-body characters: base64 and backslash, so
// a body whose line breaks were written as \n escapes is one run.
var pemBodyRunRe = regexp.MustCompile(`[A-Za-z0-9+/=\\]+`)

// MaskPEMBodyRuns replaces with mask every run of base64 characters and
// backslashes in text that is at least PEMBodyRunMin bytes long, or that
// touches the start of text when openStart is set or its end when openEnd is
// set (text was cut there, so the run may be part of a longer one). runs is
// the number replaced; rest reports whether a letter or digit is left outside
// them. Use it only inside a private-key block.
func MaskPEMBodyRuns(text, mask string, openStart, openEnd bool) (masked string, runs int, rest bool) {
	var b strings.Builder
	last := 0
	for _, loc := range pemBodyRunRe.FindAllStringIndex(text, -1) {
		long := loc[1]-loc[0] >= PEMBodyRunMin ||
			openStart && loc[0] == 0 || openEnd && loc[1] == len(text)
		if !long {
			rest = true
			continue
		}
		b.WriteString(text[last:loc[0]])
		b.WriteString(mask)
		last = loc[1]
		runs++
	}
	b.WriteString(text[last:])
	return b.String(), runs, rest
}

// PEMMarkerSpans returns the byte range [start, end) of every PEMLineBeginRe
// and PEMLineEndRe match in text, sorted by start. A caller that splits a
// stream into chunks can cut outside every span, and before
// PEMPartialMarkerStart, so no marker is ever split between two chunks.
func PEMMarkerSpans(text string) [][2]int {
	var spans [][2]int
	for _, re := range []*regexp.Regexp{PEMLineBeginRe, PEMLineEndRe} {
		for _, loc := range re.FindAllStringIndex(text, -1) {
			spans = append(spans, [2]int{loc[0], loc[1]})
		}
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	return spans
}

// PEMPartialMarkerStart returns where a marker that text ends partway through
// ("-----BEGIN RSA PRI") starts, or -1 when text does not end in one. Such a
// marker starts within the last PEMMarkerMaxLen bytes. The closing dashes of a
// whole marker are not taken for the start of another.
func PEMPartialMarkerStart(text string) int {
	from := max(0, len(text)-PEMMarkerMaxLen)
	for _, span := range PEMMarkerSpans(text) {
		from = max(from, span[1])
	}
	for i := from; i < len(text); i++ {
		if text[i] == '-' && isPEMMarkerPrefix(text[i:]) {
			return i
		}
	}
	return -1
}

// pemMarkerParts lists each marker PEMLineBeginRe and PEMLineEndRe match as
// its fixed parts, with "" standing for a gap of 1 to pemLineMaxSpace spaces
// or tabs.
var pemMarkerParts = func() [][]string {
	var forms [][]string
	for _, word := range []string{"-----BEGIN", "-----END"} {
		forms = append(forms, []string{word, "", "PRIVATE KEY-----"})
		for _, kind := range []string{"RSA", "EC", "OPENSSH"} {
			forms = append(forms, []string{word, "", kind, "", "PRIVATE KEY-----"})
		}
	}
	return forms
}()

// isPEMMarkerPrefix reports whether s is a proper prefix of a text
// PEMLineBeginRe or PEMLineEndRe matches.
func isPEMMarkerPrefix(s string) bool {
	for _, parts := range pemMarkerParts {
		if isPrefixOfParts(s, parts) {
			return true
		}
	}
	return false
}

func isPrefixOfParts(s string, parts []string) bool {
	for i, part := range parts {
		if s == "" {
			return true
		}
		if part == "" {
			n := 0
			for n < len(s) && (s[n] == ' ' || s[n] == '\t') {
				n++
			}
			if n == 0 || n > pemLineMaxSpace {
				return false
			}
			s = s[n:]
			continue
		}
		if len(s) < len(part) || len(s) == len(part) && i < len(parts)-1 {
			return strings.HasPrefix(part, s)
		}
		if !strings.HasPrefix(s, part) {
			return false
		}
		s = s[len(part):]
	}
	return false
}
