package security

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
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
//
// These spellings and the RemovalReason* constants below are a stable surface:
// downstream tooling parses the marker documents out of output artifacts, so a
// change to either is a versioned API change, not a wording tweak.
const (
	failClosedInvalidJSON     = `{"error":"output removed because redaction would invalidate JSON"}`
	failClosedCrossRecordJSON = `{"error":"output removed because a secret spanned multiple records"}`
	failClosedUnwritableJSON  = `{"error":"output removed because it could not be redacted"}`
	failClosedSplitPEMJSON    = `{"error":"output removed because a private key spanned JSON fields"}`
)

// RemovalReasonInvalidJSON, RemovalReasonCrossRecord, RemovalReasonUnwritable
// and RemovalReasonSplitPrivateKey name the reasons OutputRemoval reports. A
// caller that has no sanitized bytes to write writes a marker through
// OutputRemovalDocument, so the reason it states and the reason OutputRemoval
// reads back share these spellings rather than repeating the prose in two
// places.
const (
	// RemovalReasonInvalidJSON is the reason for a document whose redaction
	// would break its syntax.
	RemovalReasonInvalidJSON = "redaction would invalidate JSON"
	// RemovalReasonCrossRecord is the reason for a JSONL stream that carried a
	// secret spanning more than one record.
	RemovalReasonCrossRecord = "a secret spanned multiple records"
	// RemovalReasonUnwritable is the reason for content that could not be
	// redacted without losing its structure.
	RemovalReasonUnwritable = "it could not be redacted"
	// RemovalReasonSplitPrivateKey is the reason for a JSON document whose
	// private-key block spans members, so no single value could be masked in
	// place.
	RemovalReasonSplitPrivateKey = "a private key spanned JSON fields"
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
// states. The table is compiled in, like the patterns around it: nothing in the
// package writes it at run time, and Go cannot make a slice literal immutable,
// so that contract is pinned here — the spellings are a stable surface
// downstream tooling parses, and any change is a deliberate edit to this
// declaration, not a runtime mutation.
var outputRemovalMarkers = []struct {
	document, reason string
}{
	{failClosedInvalidJSON, RemovalReasonInvalidJSON},
	{failClosedCrossRecordJSON, RemovalReasonCrossRecord},
	{failClosedUnwritableJSON, RemovalReasonUnwritable},
	{failClosedSplitPEMJSON, RemovalReasonSplitPrivateKey},
}

// OutputRemovalDocument returns the whole-file removal marker that states
// reason, so a caller with no sanitized bytes can still write a marker that
// OutputRemoval recognizes. ok is false when reason names no marker.
func OutputRemovalDocument(reason string) ([]byte, bool) {
	for _, marker := range outputRemovalMarkers {
		if marker.reason == reason {
			return []byte(marker.document), true
		}
	}
	return nil, false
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
// value matches no secret pattern. It shares its word list with json_field.
var sensitiveJSONKeyRe = regexp.MustCompile(`(?i)(?:` + sensitiveKeyAlternation + `)`)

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
//
// The error is always nil: a document that cannot be rewritten fails closed
// with a removal marker. It stays in the signature so callers can treat both
// sanitizers as one function type.
//
// This and SanitizeJSONLines are library primitives: neither is wired into the
// CLI output scan yet, so landing the changes here does not by itself close the
// artifact-corruption path. The wiring that routes run output through them ships
// separately (#10085).
func SanitizeJSONDocument(doc []byte, p *Pipeline) ([]byte, []Finding, error) {
	if !IsJSONDocument(doc) {
		return doc, nil, nil
	}
	return sanitizeJSONDocument(doc, p, nil)
}

// sanitizeJSONDocument processes validated JSON. The JSONL caller can collect
// the original decoded view and its leaf bounds without decoding and
// normalizing each record twice.
func sanitizeJSONDocument(doc []byte, p *Pipeline, collectDecoded func(string, [][2]int)) ([]byte, []Finding, error) {
	// A BOM is framing rather than content: the token walk cannot parse it, and
	// every return below puts it back, so it is stripped once here.
	body := bytes.TrimPrefix(doc, utf8BOM)
	// A private-key block whose markers sit in different leaves fails the
	// document closed before the walk rewrites anything: the walk would mask a
	// marker under a sensitive key and leave the body for the backstop to miss.
	view, bounds := decodedLeafView(body)
	if collectDecoded != nil {
		collectDecoded(view, bounds)
	}
	if precheckSplitPEM(view, bounds) {
		return restoreBOM(doc, []byte(failClosedSplitPEMJSON)), []Finding{{
			Scanner:  "secret_redactor",
			Name:     "private_key",
			Severity: "critical",
			Detail:   "Private key block spans JSON leaves; output removed",
		}}, nil
	}
	trimmed := bytes.TrimSpace(body)
	rebuilt, findings, err := rewriteJSONTokens(trimmed, p)
	if err != nil {
		// json.Valid accepted the text, so the walk cannot fail on syntax. Fail
		// closed rather than write unscanned bytes if it ever does.
		return restoreBOM(doc, []byte(failClosedUnwritableJSON)), []Finding{{
			Scanner:  "secret_redactor",
			Name:     "json_rewrite",
			Severity: "critical",
			Detail:   "JSON document could not be rewritten; output removed",
		}}, nil
	}

	// Scan the rebuilt form for whole-value secrets no leaf shows: a runtime
	// value or a private-key block across JSON framing. It is decoded, so an
	// escaped marker reads as the marker. A clean document is still returned
	// as the original bytes (#5705).
	sanitizedOut, outputFindings := redactJSONOutput(rebuilt, p)
	if len(findings) == 0 && len(outputFindings) == 0 {
		// The rebuilt form drops whitespace, so a runtime value that spans
		// framing plus whitespace exists only in the original bytes.
		sanitizedOut, outputFindings = redactJSONOutput(body, p)
	}
	findings = append(findings, outputFindings...)
	if len(findings) == 0 {
		// Nothing changed: hand the document back exactly as received. Running
		// the trailing-newline adjustment on unchanged bytes would collapse a
		// document that ends in more than one newline, rewriting a clean file
		// and contradicting the byte-for-byte guarantee (#5705).
		return restoreBOM(doc, body), nil, nil
	}
	return restoreBOM(doc, preserveTrailingNewline(sanitizedOut, body)), findings, nil
}

// decodedViewNormalizer normalizes decoded JSON text the same way the per-leaf
// scan does, so a key or value is matched and written back in one spelling:
// invisible characters stripped and compatibility forms folded.
var decodedViewNormalizer = NewUnicodeNormalizer()

// splitPEMBlockRe finds a private-key block in decoded JSON text.
var splitPEMBlockRe = regexp.MustCompile(privateKeyPattern)

// decodedLeafView flattens every string in doc, keys and values in document
// order, into one view joined by newlines, and returns each leaf's bounds.
// Leaves are decoded, so a marker written as a JSON escape reads as the
// marker, and normalized like the leaf scan, so a marker hidden with an
// invisible or fullwidth character does too. The newline separator is one a
// PEM block tolerates, and keeps unrelated leaves from gluing into a match.
// This view does not reconstruct a marker split inside a fixed token. Once a
// marker pair is recognized, body chunk size does not affect removal.
func decodedLeafView(doc []byte) (string, [][2]int) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var (
		view   strings.Builder
		bounds [][2]int
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		s, ok := tok.(string)
		if !ok {
			// Delimiters, numbers, booleans and null carry no PEM material.
			continue
		}
		// Normalize exactly as the leaf walk will, so an obfuscated marker is
		// matched as the marker it decodes to.
		s = decodedViewNormalizer.Scan(s).Sanitized
		start := view.Len()
		view.WriteString(s)
		bounds = append(bounds, [2]int{start, view.Len()})
		view.WriteByte('\n')
	}
	return view.String(), bounds
}

// precheckSplitPEM reports whether the document carries a private-key block
// that crosses a leaf boundary. A JSON string literal cannot contain a raw
// quote, so such a match runs from a marker in one leaf to a marker in another,
// and the leaf walk cannot mask it in place. The check runs on the decoded and
// normalized view: the walk masks a marker stored under a sensitive key, after
// which the rebuilt-document backstop sees only the body, and a marker written
// with a JSON escape or an invisible character only reads as a marker once
// decoded and normalized. A block inside one leaf is left to the walk.
//
// Unlike the cross-record check, this pairs a stray BEGIN in one leaf with the
// END of a complete block in another leaf, so such a document fails closed as
// on main. Masking contained blocks here would let a decoy BEGIN and END in one
// leaf hide the END that closes a real block started in another leaf, and main
// fails that case closed.
func precheckSplitPEM(view string, bounds [][2]int) bool {
	for _, match := range splitPEMBlockRe.FindAllStringIndex(view, -1) {
		if first, last := matchLeafRange(match, bounds); first < 0 || first != last {
			return true
		}
	}
	return false
}

// maskContainedPEMBlocks returns view with every private-key block that lies
// inside one segment overwritten with spaces of the same length, so the
// bounds stay valid. SanitizeJSONLines passes the leaves of JSON records and
// whole text records as segments: the record's own scan already redacts a
// block one leaf or text line contains. Masking it stops a stray marker
// elsewhere, such as a truncated key or a BEGIN line quoted in prose, from
// pairing with it and failing every clean record in between closed. Markers
// outside a contained block stay visible, so a block that really crosses
// records still matches, including when another complete block sits between
// its markers. Segments are leaves, not whole JSON records, so a BEGIN in one
// leaf is never absorbed into a "contained" match with a later leaf's block.
//
// A leaf or text record holding a decoy BEGIN followed by the END of a block
// that started in an earlier record reads as one contained block, so the
// earlier record's BEGIN is left unpaired. unterminatedKeyRecords covers that
// case when key body lines follow the unpaired BEGIN.
//
// The result is a single copy of view, which the caller matches in place.
func maskContainedPEMBlocks(view string, bounds [][2]int) []byte {
	masked := []byte(view)
	for _, b := range bounds {
		for _, m := range splitPEMBlockRe.FindAllIndex(masked[b[0]:b[1]], -1) {
			for i := b[0] + m[0]; i < b[0]+m[1]; i++ {
				masked[i] = ' '
			}
		}
	}
	return masked
}

// pemBeginRe and pemEndRe match one private-key marker on its own.
var (
	pemBeginRe = regexp.MustCompile(pemBeginMarker)
	pemEndRe   = regexp.MustCompile(pemEndMarker)
)

// hexOnlyLineRe matches a line of hex digits only, such as a git or SHA-256
// hash. PEM base64 of 40 or more characters almost always holds a letter
// outside a-f, so such a line is not counted as key body.
var hexOnlyLineRe = regexp.MustCompile(`\A[0-9A-Fa-f]+\z`)

// minUnterminatedKeyBodyLine and maxUnterminatedKeyBodyLine bound a line that
// counts as private-key body after an unpaired BEGIN. PEM wraps the body at 64
// characters (some tools at 76), so a real key has at least one line in this
// range. A word in prose is shorter, and a signature, encrypted blob or image
// in a tool record is longer, so neither counts.
const (
	minUnterminatedKeyBodyLine = 40
	maxUnterminatedKeyBodyLine = 76
)

// opensshKeyMagic is the base64 opening of an OpenSSH private key body
// ("openssh-key-v1").
var opensshKeyMagic = []byte("b3BlbnNzaC1rZXktdjE")

// maxDERKeyLength bounds the DER length looksLikeDERKey accepts; real private
// keys are well under it.
const maxDERKeyLength = 16 << 10

// looksLikeDERKey reports whether a long base64 line opens like a private-key
// body: the OpenSSH magic, or a DER SEQUENCE header whose declared length
// covers the whole line. That covers every DER key form (RSA, EC of any curve,
// PKCS#8, Ed25519) without a list of prefixes. A signature, encrypted blob or
// image rarely decodes to such a header with a matching length, so it is not
// counted.
func looksLikeDERKey(line []byte) bool {
	if bytes.HasPrefix(line, opensshKeyMagic) {
		return true
	}
	var hdr [6]byte
	if _, err := base64.StdEncoding.Decode(hdr[:], line[:8]); err != nil || hdr[0] != 0x30 {
		return false
	}
	var total int
	switch l := hdr[1]; {
	case l < 0x80:
		total = 2 + int(l)
	case l == 0x81 && hdr[2] >= 0x80:
		total = 3 + int(hdr[2])
	case l == 0x82 && hdr[2] != 0:
		total = 4 + (int(hdr[2])<<8 | int(hdr[3]))
	default:
		return false
	}
	// An unwrapped body decodes to the whole SEQUENCE; a first chunk of a body
	// split across records decodes to less. Either way the declared length is
	// at least what the line holds.
	return total >= len(line)*3/4-2 && total <= maxDERKeyLength
}

// isKeyBodyLine reports whether line, already trimmed, reads as PEM body:
// base64 only, not hex only, and at least minUnterminatedKeyBodyLine long.
// A longer line than maxUnterminatedKeyBodyLine counts only when long is set
// (a body right after BEGIN whose line breaks were removed, or a chunk that
// continues a body already found) or when it opens like a key body
// (looksLikeDERKey).
func isKeyBodyLine(line []byte, long bool) bool {
	if len(line) < minUnterminatedKeyBodyLine || !keyBodyLineRe.Match(line) || hexOnlyLineRe.Match(line) {
		return false
	}
	return len(line) <= maxUnterminatedKeyBodyLine || long || looksLikeDERKey(line)
}

// hasKeyBodyLine reports whether segment holds a PEM-shaped body line. With
// afterBegin set, segment starts right after a BEGIN marker, and its first
// non-blank line may also be a joined body of any length. With continuing set,
// a body was already found in an earlier record of the run, so any line of
// body characters at least minUnterminatedKeyBodyLine long counts.
func hasKeyBodyLine(segment []byte, afterBegin, continuing bool) bool {
	first := true
	for len(segment) > 0 {
		end := bytes.IndexByte(segment, '\n')
		if end < 0 {
			end = len(segment)
		}
		line := bytes.TrimSpace(segment[:end])
		if end < len(segment) {
			segment = segment[end+1:]
		} else {
			segment = nil
		}
		if len(line) == 0 {
			continue
		}
		if isKeyBodyLine(line, continuing || (afterBegin && first)) {
			return true
		}
		first = false
	}
	return false
}

// unterminatedKeyRecords returns, for each record holding a BEGIN marker left
// unpaired in the masked view (no END after it pairs, and no contained block
// absorbed it), the range of records from that record through the run of
// consecutive records that carry key body. Such a block is not redacted by any
// record's own scan, which needs both markers, so its body would otherwise
// ship. The text after the BEGIN in its own record counts too. The scan goes
// record by record, so object keys and other short fields around a body value
// do not stop it, and it stops at the first record with no body line, which
// bounds the records it can remove. A BEGIN with no body after it, such as a
// quoted marker line, returns nothing, so clean records stay.
//
// A BEGIN inside a crossing match (crossing holds their spans, in order) is
// skipped, since its END paired and those records are handled. The check is by
// position, not by record, so a second key that starts after a crossing key's
// END in the same record is still scanned. So is a BEGIN whose next
// visible END is in the same record: with leaf-scope masking that END is in
// another leaf, so the record's own check has already failed it closed with
// the split-key reason. The run also stops before the record holding the next
// visible END. Each record is scanned at most once.
//
// Out of scope: output shaped on purpose to slip past a pattern match, such as
// a key cut into chunks shorter than minUnterminatedKeyBodyLine, records of
// noise between body records, or a re-encoded key. main does not catch these
// either, and widening the scan to do so would remove clean records again.
func unterminatedKeyRecords(view []byte, records [][2]int, crossing [][2]int) [][2]int {
	recordAt := func(pos int) int {
		return sort.Search(len(records), func(i int) bool { return records[i][1] > pos })
	}
	// Collect END positions once, so the per-BEGIN lookup stays logarithmic
	// on input with many markers.
	ends := pemEndRe.FindAllIndex(view, -1)
	var ranges [][2]int
	scanned := -1
	for _, m := range pemBeginRe.FindAllIndex(view, -1) {
		first := recordAt(m[0])
		if first >= len(records) || first <= scanned {
			continue
		}
		if c := sort.Search(len(crossing), func(i int) bool { return crossing[i][1] > m[0] }); c < len(crossing) && crossing[c][0] <= m[0] {
			continue
		}
		stop := len(records)
		if next := sort.Search(len(ends), func(i int) bool { return ends[i][0] >= m[1] }); next < len(ends) {
			if ends[next][0] < records[first][1] {
				continue
			}
			stop = recordAt(ends[next][0])
		}
		last := -1
		if hasKeyBodyLine(view[m[1]:records[first][1]], true, false) {
			last = first
		}
		scanned = first
		for r := first + 1; r < stop && r-first <= maxKeyBodyLines; r++ {
			if !hasKeyBodyLine(view[records[r][0]:records[r][1]], false, last >= 0) {
				break
			}
			scanned, last = r, r
		}
		if last >= 0 {
			ranges = append(ranges, [2]int{first, last})
		}
	}
	return ranges
}

// matchLeafRange returns the first and last leaf whose bounds overlap the
// match, or (-1, -1) when the match touches no leaf.
func matchLeafRange(match []int, bounds [][2]int) (int, int) {
	first, last := -1, -1
	for i, b := range bounds {
		if match[0] < b[1] && match[1] > b[0] {
			if first == -1 {
				first = i
			}
			last = i
		}
	}
	return first, last
}

// preserveTrailingNewline drops the newline json.Encoder appends and restores
// every trailing CR and LF byte of the original document.
func preserveTrailingNewline(encoded, doc []byte) []byte {
	encoded = bytes.TrimRight(encoded, "\r\n")
	tail := doc[len(bytes.TrimRight(doc, "\r\n")):]
	return append(encoded, tail...)
}

// redactJSONOutput scans a serialized document for the whole-value secrets a
// leaf scan cannot see: a registered runtime value or a private-key block that
// spans JSON framing. Only whole-value patterns run, because a value pattern
// over re-encoded bytes matches a placeholder plus escape characters (#5705).
// A private-key match spans framing the walk could not mask in place, so the
// document fails closed naming the split key; any other rewrite is kept only
// if the result is still valid JSON. clean is returned unchanged when the scan
// finds nothing.
func redactJSONOutput(clean []byte, p *Pipeline) ([]byte, []Finding) {
	res := p.scanWholeValueSecrets(string(clean))
	if len(res.Findings) == 0 {
		return clean, nil
	}
	for _, finding := range res.Findings {
		if finding.Name == "private_key" {
			return []byte(failClosedSplitPEMJSON), res.Findings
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
// markers and every other record is left as sanitized. A private-key block
// that one record fully contains is left to that record's scan and never pairs
// with a marker in another record (see maskContainedPEMBlocks). A BEGIN and an
// END that sit in different records with no contained block absorbing either
// still pair, however far apart, and every record between them fails closed.
// The error is always nil, as for SanitizeJSONDocument.
func SanitizeJSONLines(content []byte, p *Pipeline) ([]byte, []Finding, error) {
	var (
		out           bytes.Buffer
		findings      []Finding
		spans         []recordSpan
		decoded       strings.Builder
		decodedBounds [][2]int // one per nonblank record
		maskBounds    [][2]int // leaves of JSON records, whole text records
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
		decodedStart := decoded.Len()
		switch {
		case len(trimmed) == 0:
			out.Write(line)
		case IsJSONDocument(trimmed):
			record, recordFindings, _ := sanitizeJSONDocument(trimmed, p, func(view string, leaves [][2]int) {
				for _, leaf := range leaves {
					maskBounds = append(maskBounds, [2]int{decodedStart + leaf[0], decodedStart + leaf[1]})
				}
				decoded.WriteString(view)
			})
			findings = append(findings, recordFindings...)
			if len(recordFindings) > 0 {
				out.Write(record)
			} else {
				out.Write(line)
			}
		default:
			// Use the original text, before the per-record scan rewrites it.
			decoded.WriteString(decodedViewNormalizer.Scan(string(line)).Sanitized)
			maskBounds = append(maskBounds, [2]int{decodedStart, decoded.Len()})
			res := p.Scan(string(line))
			if len(res.Findings) > 0 {
				findings = append(findings, res.Findings...)
				out.WriteString(res.Sanitized)
			} else {
				out.Write(line)
			}
		}
		if len(trimmed) > 0 {
			spans = append(spans, recordSpan{start: start, end: out.Len()})
			decodedBounds = append(decodedBounds, [2]int{decodedStart, decoded.Len()})
			decoded.WriteByte('\n')
		}
		if carriageReturn {
			out.WriteByte('\r')
		}
		if hasNewline {
			out.WriteByte('\n')
		}
	}

	rebuilt := out.Bytes()
	// Rescan the rebuilt stream only for whole-value secrets, the only kind
	// that can cross a record boundary. Value patterns already ran per record;
	// over encoded bytes they would match a placeholder plus escapes (#5705).
	stream := p.scanWholeValueSecrets(string(rebuilt))
	affected := make([]bool, len(spans))
	encodedChanged := len(stream.Findings) > 0 && !bytes.Equal(rebuilt, []byte(stream.Sanitized))
	if encodedChanged {
		original := make([]string, len(spans))
		for i, span := range spans {
			original[i] = string(rebuilt[span.start:span.end])
		}
		affected = affectedRecords(original, jsonlRecords([]byte(stream.Sanitized)))
	}
	findings = append(findings, stream.Findings...)

	// Check the original decoded records too: an escaped marker is invisible
	// to the encoded scan, and a sensitive field may have masked a marker.
	// found drives the finding and added the output: an encoded match may
	// already cover the same records, and the private key must still be
	// reported then.
	found, unterminated, added := false, false, false
	var crossing [][2]int
	view := maskContainedPEMBlocks(decoded.String(), maskBounds)
	for _, match := range splitPEMBlockRe.FindAllIndex(view, -1) {
		first := sort.Search(len(decodedBounds), func(i int) bool { return decodedBounds[i][1] > match[0] })
		last := sort.Search(len(decodedBounds), func(i int) bool { return decodedBounds[i][0] >= match[1] }) - 1
		if first < last {
			crossing = append(crossing, [2]int{match[0], match[1]})
			found = true
			for i := first; i <= last; i++ {
				added = added || !affected[i]
				affected[i] = true
			}
		}
	}
	// A BEGIN left unpaired, for example because a later record's decoy
	// block absorbed its END, still fails its body's records closed.
	for _, r := range unterminatedKeyRecords(view, decodedBounds, crossing) {
		for i := r[0]; i <= r[1]; i++ {
			if !affected[i] {
				unterminated, added = true, true
				affected[i] = true
			}
		}
	}
	if unterminated {
		findings = append(findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "private_key",
			Severity: "critical",
			Detail:   "Unterminated private key block; output removed",
		})
	}
	encodedPrivateKey := false
	for _, f := range stream.Findings {
		encodedPrivateKey = encodedPrivateKey || f.Name == "private_key"
	}
	if found && !encodedPrivateKey {
		findings = append(findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "private_key",
			Severity: "critical",
			Detail:   "Private key block spans JSON records; output removed",
		})
	}
	if !encodedChanged && !added {
		return rebuilt, findings, nil
	}
	return failClosedRecordSpans(rebuilt, spans, affected), findings, nil
}

// recordSpan is the byte range of one non-empty JSONL record in the rebuilt
// stream, excluding its trailing newline.
type recordSpan struct {
	start, end int
}

// failClosedRecordSpans replaces the affected records and copies the rest
// through unchanged, including blank lines and newline framing.
func failClosedRecordSpans(stream []byte, spans []recordSpan, affected []bool) []byte {
	var out bytes.Buffer
	cursor := 0
	for i, span := range spans {
		out.Write(stream[cursor:span.start])
		record := stream[span.start:span.end]
		if affected[i] {
			out.Write(restoreBOM(bytes.TrimSpace(record), []byte(failClosedCrossRecordJSON)))
		} else {
			out.Write(record)
		}
		cursor = span.end
	}
	out.Write(stream[cursor:])
	return out.Bytes()
}

// affectedRecords reports, per original record, whether the redacted stream no
// longer carries it verbatim. Records the redaction left alone keep their bytes,
// so they can be paired with their copy in redacted; the records between two
// anchors are the ones a replacement rewrote.
func affectedRecords(original, redacted []string) []bool {
	budget := anchorSearchBudgetFactor * (len(original) + len(redacted))
	return affectedRecordsWithBudget(original, redacted, budget)
}

// affectedRecordsWithBudget is affectedRecords with an explicit comparison
// budget. Production always passes anchorSearchBudget; tests pass a small budget
// to reach the exhaustion path without building a stream large enough to spend
// the real one.
func affectedRecordsWithBudget(original, redacted []string, budget int) []bool {
	affected := make([]bool, len(original))
	positions := make(map[string][]int, len(redacted))
	for i, record := range redacted {
		positions[record] = append(positions[record], i)
	}

	alignRecords(original, redacted, positions, 0, len(original), 0, len(redacted), affected, &budget)
	return affected
}

// alignRecords marks the original records in [i0, i1) that no record in
// redacted[j0, j1) carries verbatim.
//
// A record that appears at the front of both ranges is paired first. Once the
// streams diverge, the longest run of records that survives in both is taken as
// the next anchor and the ranges before it are aligned recursively rather than
// written off as affected: a cross-record replacement changes the bytes it
// covers, not every record that happens to sit before a later untouched run, so
// a clean record between two disjoint matches must survive. The recursion
// shares the alignment's comparison budget; when the budget runs out with an
// anchor already measured, that anchor is used and the scan continues, and a
// resynchronization that has measured none marks the remainder affected, which
// is why the budget scales with the stream.
func alignRecords(original, redacted []string, positions map[string][]int, i0, i1, j0, j1 int, affected []bool, budget *int) {
	for i0 < i1 {
		if j0 < j1 && original[i0] == redacted[j0] {
			i0++
			j0++
			continue
		}
		k, l, run, ok := nextAnchor(original, redacted, positions, i0, i1, j0, j1, budget)
		if !ok {
			// No anchor left in either range, so every remaining record was
			// rewritten (or cannot be told apart from one that was).
			for ; i0 < i1; i0++ {
				affected[i0] = true
			}
			return
		}
		if k > i0 || l > j0 {
			alignRecords(original, redacted, positions, i0, k, j0, l, affected, budget)
		}
		i0, j0 = k+run, l+run
	}
}

// anchorSearchBudgetFactor scales the alignment's comparison budget with the
// stream size, leaving room for a few resynchronizations. When the budget runs
// out the alignment errs toward replacing records: a replaced record only
// loses content, while a kept one can leak what a match covered.
const anchorSearchBudgetFactor = 4

// nextAnchor returns the longest run of consecutive records that survives
// verbatim in both streams inside the given ranges.
//
// A replacement only merges records and keeps order, so a candidate is
// skipped when its prefix holds more redacted records than originals, or when
// originals remain after it with no redacted record left for them.
//
// Ties are broken, in order, by:
//   - the smallest surplus of redacted records in the suffix, so an anchor
//     cannot steal a copy a clean record before a break needs;
//   - the fewest originals merged into the prefix;
//   - the later original, because the copy a match left behind sits after
//     the break.
//
// When the budget runs out, the best anchor measured so far is returned.
func nextAnchor(original, redacted []string, positions map[string][]int, i0, i1, j0, j1 int, budget *int) (int, int, int, bool) {
	bestK, bestL, bestRun, bestSurplus, bestMerged := 0, 0, 0, 0, 0
	for k := i0; k < i1; k++ {
		for _, l := range positions[original[k]] {
			if l < j0 || l >= j1 {
				continue
			}
			// A replacement only merges and both sides keep their order, so a
			// prefix holding more redacted records than originals cannot be
			// explained at all: anchoring on it would write off originals the
			// redacted window cannot account for.
			if l-j0 > k-i0 {
				continue
			}
			*budget--
			if *budget < 0 {
				return bestK, bestL, bestRun, bestRun > 0
			}
			run := 0
			for k+run < i1 && l+run < j1 && original[k+run] == redacted[l+run] {
				*budget--
				if *budget < 0 {
					return bestK, bestL, bestRun, bestRun > 0
				}
				run++
			}
			// Originals remaining after the anchor need a copy or a merge
			// product in the redacted suffix: their product sorts after the
			// anchored run, and no record there means the anchor consumed a
			// redacted copy they needed.
			if i1-(k+run) > 0 && j1-(l+run) == 0 {
				continue
			}
			// Redacted records the suffix [l+run, j1) would carry beyond the
			// originals [k+run, i1) that could consume them. A replacement
			// only ever merges records, so a correct alignment leaves no
			// surplus on either side of the anchor; a surplus means the anchor
			// paired an original with a copy that belongs to a record before
			// the break, pushing markers it cannot explain into the suffix.
			surplus := j1 - l - i1 + k
			if surplus < 0 {
				surplus = 0
			}
			// merged is the number of originals the prefix window absorbed
			// beyond its own redacted records — (k-i0)-(l-j0), whose k-l is
			// this window's equivalent. Preferring the smallest merged count
			// keeps an anchor from absorbing a duplicate whose copy the
			// suffix still needs.
			merged := k - l
			if run > bestRun ||
				(run == bestRun && run > 0 && (surplus < bestSurplus ||
					(surplus == bestSurplus && (merged < bestMerged ||
						(merged == bestMerged && k > bestK))))) {
				bestK, bestL, bestRun, bestSurplus, bestMerged = k, l, run, surplus, merged
			}
		}
	}
	if bestRun == 0 {
		return 0, 0, 0, false
	}
	return bestK, bestL, bestRun, true
}

// jsonlRecords returns the non-blank newline-delimited records of data with
// their CRLF framing removed, matching the byte ranges recordSpan describes.
func jsonlRecords(data []byte) []string {
	var records []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		records = append(records, string(line))
	}
	return records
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
// leaves as it goes. memberKey is the member name that governs the value, so
// sensitive-key masking still applies; it is empty for the top-level value.
func (w *jsonRewrite) writeValue(dec *json.Decoder, buf *bytes.Buffer, memberKey string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		return w.writeContainer(dec, buf, t, memberKey)
	case string:
		sanitized, stringFindings := sanitizeJSONString(t, memberKey, w.pipeline)
		w.findings = append(w.findings, stringFindings...)
		return writeJSONString(buf, sanitized)
	case json.Number:
		literal := t.String()
		res := w.pipeline.Scan(literal)
		// A number under a sensitive key is a credential too, and no value
		// pattern matches a bare number, so the string leaf's key rule and
		// minimum length apply here as well.
		key := normalizedJSONKey(memberKey)
		if len(res.Findings) == 0 &&
			key != "" && sensitiveJSONKeyRe.MatchString(key) &&
			utf8.RuneCountInString(literal) >= minJSONFieldLen {
			masked := mask(literal)
			w.findings = append(w.findings, Finding{
				Scanner:  "secret_redactor",
				Name:     "json_field",
				Severity: "high",
				Detail: fmt.Sprintf("Redacted json_field (%d chars) -> %s",
					utf8.RuneCountInString(literal), masked),
			})
			// A redacted number is no longer a number literal, so the
			// replacement is a JSON string.
			return writeJSONString(buf, masked)
		}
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
// order and duplicate keys. memberKey is the name that governs this container as
// a whole.
//
// An array keeps that name for its elements: they are the member's value, so
// "tokens": ["..."] is a list of tokens and each element is masked on the
// member's name. An object does not: its members carry their own names, and
// masking every string inside, say, a "credentials" object would mangle values
// such as an expiry timestamp that the member's name does not govern.
func (w *jsonRewrite) writeContainer(dec *json.Decoder, buf *bytes.Buffer, delim json.Delim, memberKey string) error {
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
			if err := w.writeValue(dec, buf, memberKey); err != nil {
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
		masked := mask(out)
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
