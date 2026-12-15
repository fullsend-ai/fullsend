package runtime

import (
	"bytes"
	"cmp"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/fullsend-ai/fullsend/internal/security"
)

// Live stderr redaction for every runtime.
//
// The runner streams the CLI's stderr to its own os.Stderr, which is the job
// log. A debug switch set in the sandbox, or a CLI's own error output, can put
// credentials there (an access token, an authorization header), and nothing
// else masks that stream. stderrRedactingWriter applies the shared patterns
// and the debug-output ones (redactDebugOutput) to each line before it is
// written.
//
// Limits: output is held until its newline arrives, so a partial line (a
// progress spinner) shows up only once the line ends or Flush runs. A line
// longer than stderrRedactMaxLine+stderrRedactOverlap with no newline is
// written in chunks of up to stderrRedactMaxLine bytes (up to
// stderrRedactMaxLine+stderrRedactOverlap when a match starts the chunk), each
// redacted on its own. The cut never falls inside a match: the writer finds every pattern's
// match in the first stderrRedactMaxLine+stderrRedactOverlap bytes and moves
// the cut to the start (or, for a match at the very start, the end) of any
// match it would split (stderrRedactCut), treating overlapping matches as one.
// So a credential written in one of the shared forms is masked whole, wherever
// it sits, as long as the run of overlapping matches around it fits in
// stderrRedactOverlap bytes; a longer run (one long match, or a chain of
// overlapping ones) can still be cut.
// The buffer holds at most stderrRedactMaxLine+stderrRedactOverlap bytes plus
// the latest write.
//
// A sensitive field whose value a logger wraps onto the next line
// ("access_token:" alone on a line, the value indented below it) is masked
// there too: a full line that ends with such a field name and its separator
// makes the writer mask a value at the start of the next line, and only that
// line (maskWrappedFieldValue). Limits: a value wrapped over more than one
// line is masked on its first line only; a value behind a per-line log
// prefix, in a YAML list item, or a bare one with no digit or no letter and
// no Basic, Bearer or Token scheme word before it is not matched there (the
// shared patterns still apply to every line); a
// version or model name after a field name is masked like a value.
//
// A PEM private key spans many lines, so no single line matches the shared
// private_key pattern; the writer tracks the block across lines and chunks
// instead (maskKeyBlock). What it guarantees, for a marker whose gaps are 1
// to 8 spaces or tabs (security.PEMLineBeginRe):
//   - From a BEGIN marker to its END marker, every run of 16 or more base64
//     characters is masked, as is every blank, PEM header or base64-only
//     line, whatever text a logger adds around the runs.
//   - The chunk cut never splits such a marker: a whole one counts as a match,
//     one cut off at the end of the look-ahead is kept for the next chunk, and
//     a look-ahead that opens with one too long for it is extended by up to
//     security.PEMMarkerMaxLen bytes.
//
// Limits:
//   - A block closes early at a line with no such run and more than key
//     body on it, such as a short last body line with a log prefix, or after
//     security.MaxKeyBodyLines lines.
//   - A marker with a longer gap, or one broken across lines (the scanner's
//     private_key pattern allows any whitespace, newlines included), is not
//     tracked; a line-by-line writer cannot see it.
//   - Flush writes the partial line as it is, so a Flush in the middle of a
//     marker splits it; call Flush only at the end of the stream.

// stderrRedactMaxLine bounds a chunk. Each chunk is scanned twice (for the
// cut, then to redact), so a larger one only adds latency to a line that long.
const stderrRedactMaxLine = 1 << 20

// stderrRedactOverlap is the look-ahead past a chunk the cut is chosen with:
// larger than any credential match the patterns produce on one line.
const stderrRedactOverlap = 4 << 10

// stderrRedactingWriter redacts a plain-text stream line by line as it is
// written. Partial lines are buffered until their newline arrives; Flush
// writes a stream that ends without one.
type stderrRedactingWriter struct {
	mu      sync.Mutex
	w       io.Writer
	max     int
	overlap int
	buf     bytes.Buffer
	// inKey is set inside a PEM private-key block whose END marker has not
	// arrived, and keyLines counts its lines. midLine is set when the last
	// emit ended without a newline, and afterBegin when that unfinished line
	// holds the block's BEGIN marker (maskKeyBlock).
	inKey      bool
	keyLines   int
	midLine    bool
	afterBegin bool
	// fieldPending is set when the last full line ended with a sensitive
	// field name and its separator and no value, so the value starts on the
	// next line (maskWrappedFieldValue).
	fieldPending bool
}

// stderrWrappedFieldKeyRe matches a line that ends with a sensitive field
// name and its separator, with the value left for the next line, as a
// logger that wraps long values prints it ("access_token:" then the value
// indented on the next line).
var stderrWrappedFieldKeyRe = regexp.MustCompile(`(?i)(?:^|[\s{,("'])[A-Za-z0-9_$.-]*(?:token|secret|password|passwd|credential|api[_-]?key|authorization|cookie)[A-Za-z0-9_$.-]*['"]?\s*[:=]\s*$`)

// stderrWrappedFieldQuotedRe matches a quoted value at the start of the line
// after such a field. stderrWrappedFieldBareRe matches a bare one, after an
// optional auth scheme word: a run of 8 or more characters up to whitespace,
// a quote or a delimiter. stderrURLSchemeRe tells a URL from a value.
var (
	stderrWrappedFieldQuotedRe = regexp.MustCompile(`^\s*(?:"((?:[^"\\\r\n]|\\.)+)|'((?:[^'\\\r\n]|\\.)+))`)
	stderrWrappedFieldBareRe   = regexp.MustCompile(`(?i)^\s*((?:basic|bearer|token)\s+)?([^\s'",;}\]]{8,})`)
	stderrURLSchemeRe          = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
)

// maskWrappedFieldValue masks the value at the start of line, for a line
// that follows one stderrWrappedFieldKeyRe matched. A bare value must hold
// both a letter and a digit, as generated credentials and most passwords do,
// unless an auth scheme word (Basic, Bearer, Token) comes before it; other
// scheme words such as Digest are not recognised. A bare value is left
// alone when it is a URL or ends in a colon (a nested key such as
// "minLength:"), so ordinary text after a field name stays readable.
func maskWrappedFieldValue(line string) string {
	if loc := stderrWrappedFieldQuotedRe.FindStringSubmatchIndex(line); loc != nil {
		// The value runs to the quote that opened it, so a double-quoted
		// value may hold an apostrophe and a single-quoted one a double quote;
		// a backslash-escaped quote does not end it.
		start, end := loc[2], loc[3]
		if start < 0 {
			start, end = loc[4], loc[5]
		}
		// The 8-byte minimum counts bytes, so an escape pair counts as two.
		if end-start < 8 {
			return line
		}
		// A quoted name followed by a separator is a key with its value on
		// the same line ('refresh_token': '...'); leave it for the shared
		// patterns, which need the name to find the value.
		rest := line[end:]
		if rest != "" && rest[0] == line[start-1] {
			rest = rest[1:]
		}
		if r := strings.TrimLeft(rest, " \t"); strings.HasPrefix(r, ":") || strings.HasPrefix(r, "=") {
			return line
		}
		return line[:start] + stderrKeyRunMask + line[end:]
	}
	loc := stderrWrappedFieldBareRe.FindStringSubmatchIndex(line)
	if loc == nil {
		return line
	}
	value := line[loc[4]:loc[5]]
	hasScheme := loc[2] >= 0
	if !hasScheme && (!strings.ContainsAny(value, "0123456789") || !strings.ContainsFunc(value, unicode.IsLetter)) ||
		strings.HasSuffix(value, ":") || stderrURLSchemeRe.MatchString(value) {
		return line
	}
	return line[:loc[4]] + stderrKeyRunMask + line[loc[5]:]
}

func newStderrRedactingWriter(w io.Writer) *stderrRedactingWriter {
	return &stderrRedactingWriter{w: w, max: stderrRedactMaxLine, overlap: stderrRedactOverlap}
}

// Write always reports the full input as consumed, so a wrapper that counts
// the bytes it passed on sees no short write.
func (s *stderrRedactingWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(p)
	for {
		data := s.buf.Bytes()
		limit := s.max + s.overlap
		i := bytes.IndexByte(data, '\n')
		if len(data) >= limit && security.PEMPartialMarkerStart(string(data[:limit])) == 0 {
			// The look-ahead opens with a private-key marker it is too short
			// to hold. Look at most PEMMarkerMaxLen bytes further, so the
			// marker is seen whole and stays in one chunk.
			limit += security.PEMMarkerMaxLen
		}
		if i >= 0 && i < limit {
			line := s.buf.Next(i + 1)
			if err := s.emit(line[:i], true); err != nil {
				return len(p), err
			}
			continue
		}
		if len(data) < limit {
			return len(p), nil
		}
		// No newline within the limit: write a redacted chunk rather than
		// grow without bound.
		if err := s.emit(s.buf.Next(stderrRedactCut(data[:limit], s.max)), false); err != nil {
			return len(p), err
		}
	}
}

// stderrRedactCut returns where to end the next chunk of region, a line
// prefix with no newline that is longer than size. It prefers the last
// whitespace in the second half of [0:size], else size, and then moves the cut
// out of any match of the debug-output patterns in region: to the match's
// start, or to its end when the match starts the region. Overlapping matches
// are merged first, so the result is inside none of them, and every match
// lies wholly in the chunk or in what stays buffered. Private-key markers
// count as matches, and so does a marker region ends partway through; the cut
// never falls inside that one, even when a match from the start runs into it.
// size is clamped to [1, len(region)], so a non-empty region always yields a
// cut past 0.
func stderrRedactCut(region []byte, size int) int {
	if len(region) == 0 {
		return 0
	}
	size = min(max(size, 1), len(region))
	cut := size
	if j := bytes.LastIndexAny(region[size/2:size], " \t\r"); j >= 0 {
		cut = size/2 + j + 1
	}
	spans := debugOutputRedactor.MatchSpans(string(region))
	// A private-key marker is kept in one chunk so emit can tell where a
	// block starts and ends: a whole one is a span like any match, and one
	// cut off at the end of region is a span up to the end.
	spans = append(spans, security.PEMMarkerSpans(string(region))...)
	partial := security.PEMPartialMarkerStart(string(region))
	if partial >= 0 {
		spans = append(spans, [2]int{partial, len(region)})
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	for k := 0; k < len(spans); {
		start, end := spans[k][0], spans[k][1]
		for k++; k < len(spans) && spans[k][0] < end; k++ {
			end = max(end, spans[k][1])
		}
		if start < cut && cut < end {
			cut = end
			if start > 0 {
				cut = start
			}
			break
		}
	}
	// A run of matches from the start that reaches into the cut-off marker
	// would put the cut inside it; cut before the marker instead, even though
	// that splits the match (its value is the marker's opening).
	if partial > 0 && cut > partial {
		cut = partial
	}
	return cut
}

// Flush writes any buffered partial line, redacted. Call it once the command
// has exited (after Wait), on every path.
func (s *stderrRedactingWriter) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buf.Len() == 0 {
		return nil
	}
	return s.emit(s.buf.Next(s.buf.Len()), false)
}

func (s *stderrRedactingWriter) emit(text []byte, newline bool) error {
	raw := string(text)
	// Only a full line can leave a value for the next one; a chunk of a
	// longer line cannot, since its text continues on the same line. A key
	// line is never masked as a value, so a key nested under another one
	// passes the wait on to its own value.
	keyLine := newline && !s.inKey && stderrWrappedFieldKeyRe.MatchString(raw)
	// A private-key marker is left for maskKeyBlock, which masks the whole
	// block; masking it here would hide the marker and leave the block
	// untracked. A chunk that ends partway through a marker counts too; a
	// full line cannot carry a marker into the next one.
	if s.fieldPending && !s.midLine && !s.inKey && !keyLine &&
		!security.PEMLineBeginRe.MatchString(raw) &&
		(newline || security.PEMPartialMarkerStart(raw) < 0) {
		raw = maskWrappedFieldValue(raw)
	}
	s.fieldPending = keyLine
	out, dropped := s.maskKeyBlock(raw, newline)
	s.midLine = !newline
	if dropped {
		return nil
	}
	if newline {
		out += "\n"
	}
	_, err := io.WriteString(s.w, out)
	return err
}

// stderrKeyPlaceholder replaces a private-key block, written once at its BEGIN
// marker; stderrKeyRunMask replaces a run of key body inside a line that has
// other text on it.
const (
	stderrKeyPlaceholder = "[REDACTED PRIVATE KEY]"
	stderrKeyRunMask     = "***"
)

// maskKeyBlock redacts text, one line or chunk (newline reports that it ends
// a line), and masks any part of a PEM private-key block in it. The shared
// private_key pattern needs the whole block in one string, which a
// line-by-line writer never has, so the writer tracks the block itself:
//
//   - At a BEGIN marker (security.PEMLineBeginRe), the text before it is
//     redacted and written, then the placeholder, and a block is open.
//   - In an open block, everything up to and including an END marker is
//     dropped and the block is closed; the rest is handled as new text.
//   - A line that is nothing but key block (security.IsPEMBodyLine: blank, a
//     PEM header, or base64 only) is dropped.
//   - In any other text, every run of key body (security.MaskPEMBodyRuns: 16
//     or more base64 characters, or a shorter one at a chunk cut) is replaced
//     by stderrKeyRunMask, and the rest of the line, a log prefix say, is
//     redacted and written; text with no letter or digit left beside the
//     runs (quotes, a table border) is dropped with them.
//   - Text with no such run closes the block and is redacted and written as
//     usual, except the rest of the line that holds the BEGIN marker (a
//     closing quote, a colour reset), which is written and leaves the block
//     open. The line after security.MaxKeyBodyLines lines of one block also
//     closes it. With no block open, bare base64 lines are written as they
//     are.
//
// dropped reports that nothing, not even the newline, should be written.
func (s *stderrRedactingWriter) maskKeyBlock(text string, newline bool) (out string, dropped bool) {
	var b strings.Builder
	// cont is set when text continues a line already under way: a chunk after
	// a chunk, or the rest of the line after a BEGIN marker. Such text may
	// start partway through a run of key body.
	cont := s.midLine
	touched := false
	// afterBegin is set for the rest of the line that holds a BEGIN marker,
	// which never closes the block: the next line decides. It carries over
	// to later chunks of that line through s.afterBegin.
	afterBegin := cont && s.afterBegin
	defer func() { s.afterBegin = afterBegin && !newline }()
	for {
		if !s.inKey {
			loc := security.PEMLineBeginRe.FindStringIndex(text)
			if loc == nil {
				b.WriteString(redactDebugOutput(text))
				break
			}
			b.WriteString(redactDebugOutput(text[:loc[0]]))
			b.WriteString(stderrKeyPlaceholder)
			s.inKey, s.keyLines, touched, cont, afterBegin = true, 0, true, true, true
			text = text[loc[1]:]
			continue
		}
		touched = true
		if loc := security.PEMLineEndRe.FindStringIndex(text); loc != nil {
			s.inKey, afterBegin = false, false
			text = text[loc[1]:]
			cont = true
			continue
		}
		if strings.TrimSpace(text) == "" {
			break
		}
		if !cont {
			// A new line of the block: count it against the cap.
			if s.keyLines >= security.MaxKeyBodyLines {
				s.inKey = false
				continue
			}
			if security.IsPEMBodyLine(text) {
				s.keyLines++
				break
			}
		}
		masked, runs, rest := security.MaskPEMBodyRuns(text, stderrKeyRunMask, cont, !newline)
		if runs == 0 {
			if afterBegin {
				b.WriteString(redactDebugOutput(text))
				break
			}
			s.inKey = false
			continue
		}
		if !cont {
			s.keyLines++
		}
		if rest {
			b.WriteString(redactDebugOutput(masked))
		}
		break
	}
	out = b.String()
	return out, touched && strings.TrimSpace(out) == ""
}
