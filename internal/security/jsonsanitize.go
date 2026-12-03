package security

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// JSON output that cannot be redacted without corrupting its structure is
// replaced with one of these valid JSON markers so downstream parsers (jq, the
// retro and eval tooling) keep working while no secret reaches the artifact.
// Each marker names the reason its content was dropped: the CLI turns that
// reason into an operator alert, because a replaced file loses whatever the
// agent wrote into it (#5705).
const (
	failClosedInvalidJSON     = `{"error":"output removed because redaction would invalidate JSON"}`
	failClosedCrossRecordJSON = `{"error":"output removed because output contained a cross-record secret"}`
	FailClosedUnwritableJSON  = `{"error":"output removed because it could not be redacted"}`
)

// utf8BOM is the encoding mark some tooling writes at the start of a UTF-8
// file. encoding/json does not accept it as leading content, so a document that
// carries one has to lose the prefix before it can be parsed and get it back on
// write. Without that, the file falls through to the plain-text scan, where a
// redaction can still break the JSON syntax the BOM was hiding (#5705).
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// IsJSONDocument reports whether doc is one JSON document, tolerating a leading
// UTF-8 BOM. SanitizeJSONDocument uses the same test, so callers route exactly
// the documents here that it will treat structurally.
func IsJSONDocument(doc []byte) bool {
	return json.Valid(bytes.TrimSpace(bytes.TrimPrefix(doc, utf8BOM)))
}

// IsJSONLines reports whether content consists of two or more non-empty lines
// where every non-empty line is a valid JSON document. Callers use it to detect
// a multi-document JSON stream regardless of file extension (#5705).
func IsJSONLines(content []byte) bool {
	lines := bytes.Split(content, []byte("\n"))
	nonEmpty := 0
	for _, line := range lines {
		trimmed := bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), utf8BOM))
		if len(trimmed) == 0 {
			continue
		}
		if !json.Valid(trimmed) {
			return false
		}
		nonEmpty++
	}
	return nonEmpty >= 2
}

// restoreBOM puts back the UTF-8 BOM the structural path strips, so a
// BOM-prefixed file keeps its encoding mark.
func restoreBOM(original, sanitized []byte) []byte {
	if !bytes.HasPrefix(original, utf8BOM) {
		return sanitized
	}
	out := make([]byte, 0, len(utf8BOM)+len(sanitized))
	out = append(out, utf8BOM...)
	return append(out, sanitized...)
}

// outputRemovalMarkers lists every whole-file removal marker with the reason it
// states.
var outputRemovalMarkers = []struct {
	document, reason string
}{
	{failClosedInvalidJSON, "redaction would invalidate JSON"},
	{failClosedCrossRecordJSON, "a secret spanned multiple records"},
	{FailClosedUnwritableJSON, "it could not be redacted"},
}

// OutputRemoval reports whether sanitized is a whole-file removal marker and
// returns the reason it states. A replaced file loses the content the agent
// wrote into it, so callers alert operators rather than let that loss pass
// silently (#5705).
//
// A leading UTF-8 BOM is framing, not content. SanitizeJSONDocument restores the
// mark on its fail-closed returns and a replaced JSONL record keeps the mark its
// line carried, so the comparison strips it: otherwise a BOM-prefixed file or
// record that lost everything would read as ordinary content and raise no alert.
func OutputRemoval(sanitized []byte) (string, bool) {
	trimmed := string(bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(sanitized), utf8BOM)))
	for _, marker := range outputRemovalMarkers {
		if trimmed == marker.document {
			return marker.reason, true
		}
	}
	return "", false
}

// OutputRecordRemovals returns the reason stated by each fail-closed marker
// record in a sanitized JSONL stream, in order and without repeats. A JSONL file
// keeps its framing when records are replaced, so it is never a whole-file
// marker, yet the records it lost still have to reach an operator (#5705).
func OutputRecordRemovals(sanitized []byte) []string {
	var (
		reasons []string
		seen    = map[string]bool{}
	)
	for _, line := range bytes.Split(sanitized, []byte("\n")) {
		reason, removed := OutputRemoval(line)
		if !removed || seen[reason] {
			continue
		}
		seen[reason] = true
		reasons = append(reasons, reason)
	}
	return reasons
}

// sensitiveJSONKeyRe matches object keys whose values are masked even when the
// value itself does not match a secret pattern.
var sensitiveJSONKeyRe = regexp.MustCompile(`(?i)(?:key|token|secret|password|credential|auth)`)

// redactedJSONKey replaces an object key that sanitization removed entirely
// (a key made only of bidi overrides or other invisible characters, for
// example). Such a key must never be restored as-is.
const redactedJSONKey = "redacted"

// SanitizeJSONDocument structurally sanitizes a single JSON document so that
// redaction never changes its syntax. It returns the bytes to write and the
// findings that justified a rewrite; no findings means the document is clean
// and the caller must leave it untouched. A document that is not valid JSON is
// returned unchanged with no findings so the caller can fall back to a text
// scan.
//
// The document is rewritten by a token-preserving walk rather than decoded into
// a map and re-encoded: that keeps member order and duplicate keys, so a
// secret that spans JSON framing is still visible in the rewritten bytes.
func SanitizeJSONDocument(doc []byte, p *Pipeline) ([]byte, []Finding, error) {
	if !IsJSONDocument(doc) {
		return doc, nil, nil
	}
	// A BOM is framing rather than content: the token walk cannot parse it, and
	// every return below puts it back, so it is stripped once here.
	body := bytes.TrimPrefix(doc, utf8BOM)
	trimmed := bytes.TrimSpace(body)
	rebuilt, findings, err := rewriteJSONTokens(trimmed, p)
	if err != nil {
		// json.Valid accepted the text and the walk uses the same scanner, so
		// this is a decoder limit rather than a syntax error. Return the error
		// so the caller fails closed instead of writing unscanned bytes.
		return nil, nil, fmt.Errorf("could not sanitize JSON document: %w", err)
	}
	out := body
	if len(findings) > 0 {
		out = rebuilt
	}
	// Scan the bytes that will actually be written, for the whole-value secrets
	// a leaf scan cannot see: a registered runtime value, or a private-key block
	// that spans JSON framing and so cannot be mapped back to a single leaf.
	sanitizedOut, outputFindings := redactJSONOutput(out, p)
	if bytes.Equal(sanitizedOut, body) {
		// Nothing changed: hand the document back exactly as received. Running
		// the trailing-newline adjustment on unchanged bytes would collapse a
		// document that ends in more than one newline, rewriting a clean file
		// and contradicting the byte-for-byte guarantee (#5705).
		return restoreBOM(doc, body), append(findings, outputFindings...), nil
	}
	return restoreBOM(doc, preserveTrailingNewline(sanitizedOut, body)), append(findings, outputFindings...), nil
}

// decodedViewNormalizer normalizes decoded JSON text the same way the per-leaf
// scan does, so a key or value is matched and written back in one spelling:
// invisible characters stripped and compatibility forms folded.
var decodedViewNormalizer = NewUnicodeNormalizer()

// preserveTrailingNewline drops the newline json.Encoder always appends and
// restores the document's own trailing newline, so a rewrite never changes the
// file's line framing.
func preserveTrailingNewline(encoded, doc []byte) []byte {
	encoded = bytes.TrimRight(encoded, "\r\n")
	switch {
	case bytes.HasSuffix(doc, []byte("\r\n")):
		return append(encoded, '\r', '\n')
	case bytes.HasSuffix(doc, []byte("\n")):
		return append(encoded, '\n')
	default:
		return encoded
	}
}

// redactJSONOutput scans the bytes about to be written for secrets that only
// appear in the serialized form. Such a match does not map to a single leaf, so
// it is applied only when the redacted text is still valid JSON; otherwise the
// document fails closed with a valid marker. clean is returned unchanged when
// the scan finds nothing.
//
// Only whole-value patterns run here. The leaf walk has already applied the
// value patterns to the decoded document, so a value match on the re-encoded
// bytes is a redaction placeholder followed by JSON escape characters rather
// than a secret, and masking it again would drop both the placeholder's prefix
// and a non-secret backslash (#5705).
func redactJSONOutput(clean []byte, p *Pipeline) ([]byte, []Finding) {
	res := p.ScanWholeValueSecrets(string(clean))
	if len(res.Findings) == 0 {
		return clean, nil
	}
	for _, finding := range res.Findings {
		// A private-key block that survives the leaf walk spans JSON framing,
		// so it cannot be masked in place without breaking the document.
		if finding.Name == "private_key" {
			return []byte(failClosedInvalidJSON), res.Findings
		}
	}
	if res.Sanitized == "" || !json.Valid([]byte(res.Sanitized)) {
		return []byte(failClosedInvalidJSON), res.Findings
	}
	return []byte(res.Sanitized), res.Findings
}

// SanitizeJSONLines sanitizes newline-delimited JSON one record at a time,
// preserving the record framing so every line stays independently parseable.
// A secret that spans a record boundary cannot be redacted without rewriting
// that framing, so the records it covers are replaced with valid fail-closed
// markers and every other record is left as sanitized.
func SanitizeJSONLines(content []byte, p *Pipeline) ([]byte, []Finding, error) {
	var (
		out      bytes.Buffer
		findings []Finding
		spans    []recordSpan
	)
	for len(content) > 0 {
		line := content
		newline := bytes.IndexByte(content, '\n')
		hasNewline := newline >= 0
		if hasNewline {
			line = content[:newline]
			content = content[newline+1:]
		} else {
			content = nil
		}
		// Keep CRLF framing byte-for-byte for records that are not rewritten.
		carriageReturn := len(line) > 0 && line[len(line)-1] == '\r'
		if carriageReturn {
			line = line[:len(line)-1]
		}
		trimmed := bytes.TrimSpace(line)
		start := out.Len()
		switch {
		case len(trimmed) == 0:
			out.Write(line)
		case IsJSONDocument(trimmed):
			record, recordFindings, err := SanitizeJSONDocument(trimmed, p)
			if err != nil {
				return nil, findings, fmt.Errorf("could not sanitize JSONL record: %w", err)
			}
			findings = append(findings, recordFindings...)
			if len(recordFindings) > 0 {
				out.Write(record)
			} else {
				out.Write(line)
			}
			spans = append(spans, recordSpan{start: start, end: out.Len()})
		default:
			res := p.Scan(string(line))
			if len(res.Findings) > 0 {
				findings = append(findings, res.Findings...)
				out.WriteString(res.Sanitized)
			} else {
				out.Write(line)
			}
			spans = append(spans, recordSpan{start: start, end: out.Len()})
		}
		if carriageReturn {
			out.WriteByte('\r')
		}
		if hasNewline {
			out.WriteByte('\n')
		}
	}

	rebuilt := out.Bytes()
	// Rescan the rebuilt stream only for the secrets no single record can show.
	// The per-record pass has already applied every value pattern to the decoded
	// record, so running them again on the encoded stream re-matches a redaction
	// placeholder followed by JSON escape characters: in encoded JSON a \n escape
	// is two non-space bytes, which lets env_assignment run past the end of the
	// decoded value and swallow the next word. Each such match replaced an
	// already-correct record — and a record whose only secret was an escaped
	// newline — with a cross-record marker, which is exactly the failure
	// redactJSONOutput rules out for single documents (#5705). Only whole-value
	// secrets (registered runtime values and private-key blocks) can still cross
	// a record boundary, so only those are scanned here.
	stream := p.ScanWholeValueSecrets(string(rebuilt))
	if len(stream.Findings) == 0 {
		return rebuilt, findings, nil
	}
	// Every finding a single record could account for was handled above: a
	// within-record whole-value secret is caught by SanitizeJSONDocument. What
	// remains spans a record boundary.
	findings = append(findings, stream.Findings...)
	return failClosedRecordSpans(rebuilt, spans, stream), findings, nil
}

// recordSpan is the byte range of one non-empty JSONL record in the rebuilt
// stream, excluding its trailing newline.
type recordSpan struct {
	start, end int
}

// failClosedRecordSpans replaces the records a whole-stream redaction changed
// with a valid fail-closed marker. Records the redaction did not touch are
// copied through unchanged, so two disjoint cross-record matches never discard
// the clean records between them.
//
// The per-record pass has already handled every match a single record could
// account for, so a remaining match spans a record boundary. Localization is
// conservative but per record, not all-or-nothing: inside the changed region a
// record is kept only when its bytes are unique in the stream and reappear as a
// whole newline-delimited record in the redacted stream. Locating a covered
// record means finding its bytes again in the redacted stream, which is only
// trustworthy when the record is distinct: with a repeated record, a later
// untouched copy can stand in for the copy a match covered, and the original
// bytes — carrying part of the secret — would be written back. Such a record is
// replaced. Records outside the changed region are copied through, duplicates
// included.
func failClosedRecordSpans(stream []byte, spans []recordSpan, scan ScanResult) []byte {
	sanitized := []byte(scan.Sanitized)

	// Changes are confined to the region that differs between the stream and
	// the redacted stream, so records outside it were not touched.
	start, end := changedRegion(stream, sanitized)
	counts := make(map[string]int, len(spans))
	for _, span := range spans {
		counts[string(stream[span.start:span.end])]++
	}

	var out bytes.Buffer
	cursor := 0
	searchFrom := 0
	for _, span := range spans {
		record := stream[span.start:span.end]
		if span.end <= start || span.start >= end {
			// Outside the changed region: the bytes are untouched.
			out.Write(stream[cursor:span.end])
			cursor = span.end
			continue
		}
		idx := bytes.Index(sanitized[searchFrom:], record)
		// A surviving copy must be a whole record, and it must be the only copy:
		// otherwise a later untouched duplicate can stand in for a covered one.
		if counts[string(record)] == 1 && idx >= 0 && lineBounded(sanitized, searchFrom+idx, searchFrom+idx+len(record)) {
			searchFrom += idx + len(record)
			out.Write(stream[cursor:span.end])
			cursor = span.end
			continue
		}
		// The record is not present verbatim, so a match covered part of it (or
		// the scan reported a finding without changing bytes, which cannot be
		// localized at all). Either way it must not be written as-is.
		out.Write(stream[cursor:span.start])
		out.WriteString(failClosedCrossRecordJSON)
		cursor = span.end
	}
	out.Write(stream[cursor:])
	return out.Bytes()
}

// changedRegion returns the half-open byte range that differs between a and b.
// It is approximate for length-changing edits, which is enough: it is used as an
// upper bound on the bytes a redaction touched.
func changedRegion(a, b []byte) (int, int) {
	limit := min(len(a), len(b))
	start := 0
	for start < limit && a[start] == b[start] {
		start++
	}
	end := 0
	for end < limit-start && a[len(a)-1-end] == b[len(b)-1-end] {
		end++
	}
	return start, len(a) - end
}

// lineBounded reports whether data[start:end] is a whole newline-delimited
// line.
func lineBounded(data []byte, start, end int) bool {
	if start > 0 && data[start-1] != '\n' {
		return false
	}
	switch {
	case end == len(data), data[end] == '\n':
		return true
	case data[end] == '\r':
		return end+1 < len(data) && data[end+1] == '\n'
	default:
		return false
	}
}

// rewriteJSONTokens walks every token in doc, sanitizes each object key and
// scalar value, and renders a valid JSON document. Unlike map decoding it
// keeps member order and duplicate keys, so a secret in an earlier, overwritten
// value is still found.
func rewriteJSONTokens(doc []byte, p *Pipeline) ([]byte, []Finding, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var (
		buf bytes.Buffer
		w   = &jsonRewrite{pipeline: p}
	)
	if err := w.writeValue(dec, &buf, ""); err != nil {
		return nil, nil, fmt.Errorf("could not tokenize JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("unexpected trailing JSON content")
	}
	return buf.Bytes(), w.findings, nil
}

// jsonRewrite is the state one token walk carries: the pipeline and the findings
// it has collected.
type jsonRewrite struct {
	pipeline *Pipeline
	findings []Finding
}

// writeValue writes one JSON value to buf, sanitizing object keys and scalar
// leaves as it goes. memberKey is the enclosing object key when the value is an
// object member, so sensitive-key masking still applies; it is empty for array
// elements and the top-level value.
func (w *jsonRewrite) writeValue(dec *json.Decoder, buf *bytes.Buffer, memberKey string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		return w.writeContainer(dec, buf, t)
	case string:
		sanitized, stringFindings := sanitizeJSONString(t, memberKey, w.pipeline)
		w.findings = append(w.findings, stringFindings...)
		return writeJSONString(buf, sanitized)
	case json.Number:
		literal := t.String()
		res := w.pipeline.Scan(literal)
		if len(res.Findings) == 0 {
			buf.WriteString(literal)
			return nil
		}
		w.findings = append(w.findings, res.Findings...)
		// A redacted number is no longer a number literal, so write the
		// replacement as a JSON string to keep the document valid.
		return writeJSONString(buf, res.Sanitized)
	case bool:
		buf.WriteString(strconv.FormatBool(t))
		return nil
	case nil:
		buf.WriteString("null")
		return nil
	default:
		return fmt.Errorf("unexpected JSON token %T", tok)
	}
}

// jsonMember is one object member whose value has been rendered but whose name
// is not final yet. Names are resolved once the whole object has been read so a
// sanitized name can never collide with a clean key that appears later.
type jsonMember struct {
	originalKey  string
	sanitizedKey string
	rendered     []byte
}

// writeContainer writes the members of an object or array, preserving member
// order and duplicate keys.
func (w *jsonRewrite) writeContainer(dec *json.Decoder, buf *bytes.Buffer, delim json.Delim) error {
	switch delim {
	case '{':
		var members []jsonMember
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("JSON object key is %T, want string", keyTok)
			}
			sanitizedKey, keyFindings := sanitizeJSONKey(key, w.pipeline)
			w.findings = append(w.findings, keyFindings...)
			var rendered bytes.Buffer
			// The original key decides whether the value is sensitive: the mask
			// that replaced a key must not drag its value into json_field
			// masking.
			if err := w.writeValue(dec, &rendered, key); err != nil {
				return err
			}
			members = append(members, jsonMember{
				originalKey:  key,
				sanitizedKey: sanitizedKey,
				rendered:     rendered.Bytes(),
			})
		}
		if _, err := dec.Token(); err != nil { // consume '}'
			return err
		}
		assignJSONMemberNames(members)
		buf.WriteByte('{')
		for i, m := range members {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeJSONString(buf, m.sanitizedKey); err != nil {
				return err
			}
			buf.WriteByte(':')
			buf.Write(m.rendered)
		}
		buf.WriteByte('}')
		return nil
	case '[':
		buf.WriteByte('[')
		first := true
		for dec.More() {
			if !first {
				buf.WriteByte(',')
			}
			if err := w.writeValue(dec, buf, ""); err != nil {
				return err
			}
			first = false
		}
		if _, err := dec.Token(); err != nil { // consume ']'
			return err
		}
		buf.WriteByte(']')
		return nil
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim.String())
	}
}

// assignJSONMemberNames resolves the member names of one object. Clean keys keep
// their names, and a sanitized name that would collide with a different key is
// disambiguated. Repeats of the same original duplicate key keep sharing one
// name, so intentional duplicate keys survive sanitization.
func assignJSONMemberNames(members []jsonMember) {
	claimed := make(map[string]string, len(members))
	for _, m := range members {
		if m.sanitizedKey == m.originalKey {
			claimed[m.sanitizedKey] = m.originalKey
		}
	}
	renamed := make(map[string]string, len(members))
	for i := range members {
		m := &members[i]
		if m.sanitizedKey == m.originalKey {
			continue
		}
		if target, ok := renamed[m.originalKey]; ok {
			m.sanitizedKey = target
			continue
		}
		target := m.sanitizedKey
		if owner, taken := claimed[target]; taken && owner != m.originalKey {
			for n := 1; ; n++ {
				cand := fmt.Sprintf("%s_%d", m.sanitizedKey, n)
				if _, exists := claimed[cand]; !exists {
					target = cand
					break
				}
			}
		}
		renamed[m.originalKey] = target
		claimed[target] = m.originalKey
		m.sanitizedKey = target
	}
}

// writeJSONString appends s to buf as a JSON string literal without escaping
// HTML characters, so legitimate markup survives sanitization.
func writeJSONString(buf *bytes.Buffer, s string) error {
	var encoded bytes.Buffer
	enc := json.NewEncoder(&encoded)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return err
	}
	buf.Write(bytes.TrimSuffix(encoded.Bytes(), []byte("\n")))
	return nil
}

// sanitizeJSONKey sanitizes one object key. A key whose sanitized value is
// empty was removed entirely, so it is replaced with a placeholder rather than
// kept as-is.
func sanitizeJSONKey(key string, p *Pipeline) (string, []Finding) {
	res := p.Scan(key)
	if len(res.Findings) == 0 {
		return key, nil
	}
	sanitized := res.Sanitized
	if sanitized == "" {
		sanitized = redactedJSONKey
	}
	return sanitized, res.Findings
}

// sanitizeJSONString sanitizes one string leaf. memberKey is the enclosing
// object key, used to mask values whose key name marks them as sensitive even
// when the value itself matches no secret pattern.
func sanitizeJSONString(value, memberKey string, p *Pipeline) (string, []Finding) {
	res := p.Scan(value)
	out := value
	var findings []Finding
	rewritten := len(res.Findings) > 0
	if rewritten {
		findings = append(findings, res.Findings...)
		out = res.Sanitized
	}
	// Sensitivity is decided on the key as the leaf scan sees it: invisible
	// characters stripped and compatibility forms folded, the same normalization
	// sanitizeJSONKey applies when it writes the name back. Testing the original
	// spelling let a key such as "pass\u200bword" be written as "password" with an
	// untouched value (#5705).
	key := normalizedJSONKey(memberKey)
	// #9944: an "author" member holding a codex agent path is not a credential,
	// although "author" contains the "auth" trigger word. The text pipeline
	// honours this exemption; the structural path must too, because a codex
	// transcript is a JSON document and takes that path.
	exempt := strings.EqualFold(key, "author") && authorPathValue.MatchString(out)
	// isAlreadyMasked is only trusted for a value this scan actually rewrote:
	// the placeholder shape is also a real short-secret shape, so an original
	// value must still be masked even when it looks like one (#5705).
	if key != "" && !exempt && sensitiveJSONKeyRe.MatchString(key) &&
		!(rewritten && isAlreadyMasked(out)) &&
		utf8.RuneCountInString(out) >= minJSONFieldLen {
		masked := Mask(out)
		findings = append(findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "json_field",
			Severity: "high",
			Detail:   fmt.Sprintf("Redacted json_field (%d chars) -> %s", utf8.RuneCountInString(out), masked),
		})
		out = masked
	}
	return out, findings
}

// normalizedJSONKey returns key as the leaf scan sees it: invisible characters
// stripped and compatibility forms folded, exactly as sanitizeJSONKey normalizes
// the name it writes back. Sensitivity has to be checked on this spelling, or a
// zero-width or fullwidth obfuscated sensitive key becomes an explicitly
// sensitive field with an untouched value (#5705).
func normalizedJSONKey(key string) string {
	if key == "" {
		return ""
	}
	return decodedViewNormalizer.Scan(key).Sanitized
}
