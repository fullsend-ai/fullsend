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
	failClosedInvalidJSON      = `{"error":"output removed because redaction would invalidate JSON"}`
	failClosedCrossRecordJSON  = `{"error":"output removed because output contained a cross-record secret"}`
	failClosedSpansMembersJSON = `{"error":"output removed because a private key block spans JSON framing"}`
	FailClosedUnwritableJSON   = `{"error":"output removed because it could not be redacted"}`
)

// privateKeyMask replaces each JSON string value that carries key material from a
// private-key block spanning JSON framing, and any key name that carries block
// text itself.
const privateKeyMask = "[REDACTED PRIVATE KEY]"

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
	{failClosedSpansMembersJSON, "a private key block spans JSON framing"},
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
	// A block that spans members is invisible to both the leaf scan and the
	// written-bytes scan once a member is masked, and its markers may be
	// \u-escaped in the raw bytes. The decoded view is the only place it is
	// visible, so it is consulted before anything is rewritten.
	spans := collectJSONLeaves(trimmed).spanningPrivateKeys()
	if spans.unmappable > 0 {
		// The view is built from the leaves themselves, so localization should
		// never fail. If the walks ever disagree, fail closed rather than write
		// bytes that may still carry the block.
		return restoreBOM(doc, preserveTrailingNewline([]byte(failClosedSpansMembersJSON), doc)),
			[]Finding{privateKeySpanFinding(spans.unmappable, false)}, nil
	}
	rebuilt, findings, err := rewriteJSONTokens(trimmed, p, spans)
	if err != nil {
		// json.Valid accepted the text and the walk uses the same scanner, so
		// this is a decoder limit rather than a syntax error. Return the error
		// so the caller fails closed instead of writing unscanned bytes.
		return nil, nil, fmt.Errorf("could not sanitize JSON document: %w", err)
	}
	out := body
	if len(findings) > 0 || spans.localized > 0 {
		out = rebuilt
	}
	if spans.localized > 0 {
		findings = append(findings, privateKeySpanFinding(spans.localized, true))
	}
	// Scan the bytes that will actually be written, for the whole-value secrets
	// a leaf scan cannot see: a runtime value or a private-key block that spans
	// JSON framing (for example a PEM block split across members) and so cannot
	// be mapped back to a single leaf.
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

// privateKeySpanFinding reports the private-key blocks that span JSON framing.
// localized says whether they were masked in the members that carried them or
// the whole document had to be dropped.
func privateKeySpanFinding(blocks int, localized bool) Finding {
	detail := fmt.Sprintf("%d private key block(s) span JSON framing; masked the string values carrying them", blocks)
	if !localized {
		detail = "Private key block spans JSON framing and cannot be localized; output removed"
	}
	return Finding{
		Scanner:  "secret_redactor",
		Name:     "private_key",
		Severity: "critical",
		Detail:   detail,
	}
}

// privateKeyRe is the structural private-key pattern. A block that spans JSON
// framing has to be detected on the raw document: running the whole pipeline
// first lets a sensitive-named member mask the BEGIN marker and hide it.
var privateKeyRe = func() *regexp.Regexp {
	for _, pattern := range defaultStructuralPatterns() {
		if pattern.name == "private_key" {
			return pattern.regex
		}
	}
	panic("private_key structural pattern is missing")
}()

// privateKeyMarkerRe matches a private-key marker line, including the fragments a
// marker is reduced to when it is split across members. It marks the text a
// multi-member block carries into a key name or string value, so nothing that is
// block content is written back as structure. The quoted markers are the ones
// privateKeyRe delimits a block with.
var privateKeyMarkerRe = regexp.MustCompile(`-----BEGIN|-----END|PRIVATE KEY-----`)

// privateKeyMaterialRe matches a run of candidate PEM body material: the base64
// alphabet (which covers hex) at a length no short identifier or enum value
// reaches. A string value covered by a framing-spanning block is masked only
// when it holds a marker or a run pemBodyRun accepts, because a lazy pattern that
// runs from one member's BEGIN to another member's END also covers the members
// between them. Masking those unconditionally replaced structural values — a
// finding's severity, category, action or repo, all of which the review schema
// constrains to enums and patterns — so the review failed validation and was not
// posted, which is the #5705 outcome.
//
// The length floor alone does not separate body material from free text: a long
// word ("misconfiguration") and a file path ("internal/security/jsonsanitize")
// both reach 16 characters using only base64 characters, and a path adds a slash
// that reads as base64 padding or division. pemBodyRun therefore also requires
// the case and digit mix a base64 body carries and a word or a path does not.
// A single member can hold only one line of the body, so a body split into short
// or digit-free chunks is decided by the joined text of consecutive members
// instead (maskSpanBody).
var privateKeyMaterialRe = regexp.MustCompile(`[A-Za-z0-9+/]{16,}=*`)

// pemBodyRunRe matches a maximal run of base64 characters inside a leaf. A body
// fragment can be embedded in surrounding text or line framing — "part: MIIEowIB",
// or a chunk stored together with the newline that ended the line — so the runs,
// not the whole value, are what join a body. A run of two or more characters
// joins the candidate body directly. A run of exactly one character is
// ambiguous — it is as likely to be free text as a body fragment — so it joins
// only while the candidate run is still empty or entirely single-character:
// a body stored one character per member is reconstructed and decided on its
// joined text (pemBodyJoined), while an isolated single-character free-text
// value between a quoted marker pair keeps its content. A body split so that
// one-character and longer chunks alternate is not reconstructed (a known
// residual); uniform chunks and whole body lines are.
var pemBodyRunRe = regexp.MustCompile(`[A-Za-z0-9+/]+=*`)

// pemBodyRuns returns the base64 runs of a leaf's text concatenated, or nil when
// the leaf carries no run at all. Surrounding prose, punctuation and whitespace
// stay out of the joined text, while an embedded body fragment (a "part:" prefix,
// a trailing newline) is still collected instead of breaking the run (#5705).
func pemBodyRuns(text []byte) []byte {
	runs := pemBodyRunRe.FindAll(text, -1)
	if len(runs) == 0 {
		return nil
	}
	var material []byte
	for _, run := range runs {
		material = append(material, run...)
	}
	return material
}

// schemaConstrainedFields is the set of review schema keys whose values are
// structural (enums, file paths, repository identifiers) rather than key material.
// When a quoted marker pair covers a review result, these fields are protected
// from joining candidate PEM body runs so schema validation is not broken (#5705).
var schemaConstrainedFields = map[string]bool{
	"action":     true,
	"category":   true,
	"severity":   true,
	"file":       true,
	"repo":       true,
	"head_sha":   true,
	"id":         true,
	"dimension":  true,
	"reason":     true,
	"pr_number":  true,
	"line":       true,
	"actionable": true,
}

// isSchemaConstrainedField reports whether a value under memberKey is a
// schema-constrained review field rather than candidate key material.
func isSchemaConstrainedField(memberKey, value string) bool {
	if !schemaConstrainedFields[memberKey] {
		return false
	}
	if textCarriesKeyMaterial([]byte(value)) {
		return false
	}
	return true
}

// jsonProvenance accumulates an order-preserving view of the decoded strings
// in a document so a private-key block that spans members can be detected after
// JSON decoding. The raw bytes are not usable for this: a member may encode a
// marker with \u escapes, and masking a sensitive member removes the BEGIN
// marker before the rewritten document is scanned.
type jsonProvenance struct {
	decoded bytes.Buffer
	ranges  []recordSpan
	// keys marks the entries in ranges that are object keys rather than string
	// values. Key names are the document's structure, so a block that spans
	// them is neutralized differently from a block that spans values.
	keys       []bool
	memberKeys []string
}

// decodedViewNormalizer normalizes decoded JSON text before it is matched for
// framing-spanning secrets, so a marker obfuscated with zero-width or bidi
// characters is normalized exactly as the per-leaf scan normalizes it.
var decodedViewNormalizer = NewUnicodeNormalizer()

// addString appends one decoded key or string value to the view and records its
// byte range so a match can be mapped back to the leaves that carry it.
func (v *jsonProvenance) addString(s string, isKey bool, memberKey string) {
	s = decodedViewNormalizer.Scan(s).Sanitized
	start := v.decoded.Len()
	v.decoded.WriteString(s)
	v.decoded.WriteByte('\n')
	v.ranges = append(v.ranges, recordSpan{start: start, end: v.decoded.Len() - 1})
	v.keys = append(v.keys, isKey)
	v.memberKeys = append(v.memberKeys, memberKey)
}

// privateKeySpans is the result of looking for private-key blocks that span the
// keys and values of one document.
type privateKeySpans struct {
	// covered holds the indexes of the string values that carry part of a block
	// spanning more than one leaf. Every covered value is replaced whole.
	covered map[int]bool
	// maskedKeys holds the indexes of the object keys whose own name carries
	// block content — a marker, or a run of base64 body material — so the name
	// is key material rather than structure.
	maskedKeys map[int]bool
	// localized counts the blocks that were mapped onto leaves.
	localized int
	// unmappable counts the blocks that no leaf range covers.
	unmappable int
}

// spanningPrivateKeys finds the private-key blocks in the decoded view that are
// not contained in a single key or value, and maps each one onto the leaves it
// covers. Containment is checked per match: a lazy pattern can start at one
// leaf's BEGIN and end at another leaf's END, and counting differences would let
// that match cancel out a complete leaf block.
//
// A block whose markers sit in different members is not proof that key material
// spans them — a review that quotes the header in one finding and the footer in
// another matches too — so only the members the match carries block content into
// are touched. The strings the match starts and ends in carry marker text and are
// masked unconditionally; a string value in between is masked when it holds a
// block marker or base64 body material (valueCarriesKeyMaterial) or when the
// joined text of its neighbours looks like a PEM body line (maskSpanBody). Those
// are the two shapes key material takes in a member, while the free text and enum
// values between a quoted marker pair stay readable, so a review result keeps its
// shape instead of failing schema validation and being dropped (#5705). An object
// key keeps its name unless the match starts or ends in it, or the name itself
// carries block content — a marker or a run of base64 body material: key names are
// the document's structure, and masking them would drop a required field such as a
// finding's severity, category or file and make the document fail schema
// validation. A key name that is itself a body line is not structure, though; it is
// key material, and leaving it writes the body back after the markers are masked,
// where the written-bytes rescan can no longer see the block (#5705).
func (v *jsonProvenance) spanningPrivateKeys() privateKeySpans {
	spans := privateKeySpans{covered: map[int]bool{}, maskedKeys: map[int]bool{}}
	for _, match := range privateKeyRe.FindAllIndex(v.decoded.Bytes(), -1) {
		if v.leafContaining(match[0], match[1]) >= 0 {
			// A block inside one leaf is that leaf's own scan.
			continue
		}
		var hit []int
		for i, r := range v.ranges {
			if r.start < match[1] && match[0] < r.end {
				hit = append(hit, i)
			}
		}
		if len(hit) == 0 {
			spans.unmappable++
			continue
		}
		spans.localized++
		// The middle members are decided together: a body split into chunks
		// that are each shorter than the material floor is only recognizable
		// once they are joined.
		v.maskSpanBody(hit, &spans)
		for pos, i := range hit {
			// The match begins with a BEGIN marker and ends with an END marker, so
			// the leaves it starts and ends in always carry marker text. They are
			// masked even when the marker itself is split across two members and
			// neither fragment matches privateKeyMarkerRe on its own.
			atBoundary := pos == 0 || pos == len(hit)-1
			if v.keys[i] {
				if atBoundary || v.valueCarriesKeyMaterial(i) {
					spans.maskedKeys[i] = true
				}
				continue
			}
			if atBoundary || v.valueCarriesKeyMaterial(i) {
				spans.covered[i] = true
			}
		}
	}
	return spans
}

// maskSpanBody covers the string values between a framing-spanning block's
// boundary members when their joined text looks like PEM body material. A member
// holds one line of the body, and an agent can split the body so that every line
// is short or digit-free; a per-member test then accepts none of them and writes
// the body back after the markers are masked, where the written-bytes rescan can
// no longer see the block (#5705). Consecutive candidate segments are therefore
// decided together, whatever their individual length: the base64 runs embedded in
// a member are collected (pemBodyRuns), so surrounding prose, a "part:" prefix or
// the newline an agent kept with a body line does not break the run, and the
// joined text is what has to look like a body line. An object key never joins the
// run — a key is structure,
// and letting one into the joined text renames required schema keys (severity,
// category, file) — but it does not break the run either: the values on either
// side of a key are still consecutive body chunks once the key names are ignored,
// so a body stored in separate object members is reconstructed and masked. A
// member that carries a single base64 character joins only while the run is
// empty or entirely single-character, so a body stored one character per member
// is reconstructed while an isolated single-character value keeps its content; a
// body whose one-character and longer chunks interleave is a known residual and
// is not reconstructed. A key
// whose own name is a body line is masked on its own instead
// (spanningPrivateKeys).
func (v *jsonProvenance) maskSpanBody(hit []int, spans *privateKeySpans) {
	var group []int
	var joined []byte
	// bodySeeded says the current run was restarted at a recognized body line.
	bodySeeded := false
	// allSingle says every member of the current run carried a one-character
	// base64 run. A one-character value cannot be told from free text, so it
	// only joins a run that is still empty or all-single: a run of many
	// single-character values is a body stored one character per member and is
	// decided on its joined text (pemBodyJoined), while an isolated
	// single-character value following a body line stays free text (#5705).
	allSingle := true
	flush := func() {
		if len(group) == 0 {
			bodySeeded = false
			return
		}
		if bodySeeded || pemBodyJoined(joined) {
			for _, i := range group {
				spans.covered[i] = true
			}
		}
		group = group[:0]
		joined = joined[:0]
		bodySeeded = false
		allSingle = true
	}
	for pos, i := range hit {
		if pos == 0 || pos == len(hit)-1 {
			flush()
			continue
		}
		if v.keys[i] {
			// The key is structure, not a body chunk: skip it without breaking
			// the run (see the doc comment).
			continue
		}
		valBytes := v.decoded.Bytes()[v.ranges[i].start:v.ranges[i].end]
		if isSchemaConstrainedField(v.memberKeys[i], string(valBytes)) {
			// A schema-constrained field (severity, category, file, etc.) is
			// review structure, not key material: it never joins a candidate
			// run and breaks any pending run (#5705).
			flush()
			continue
		}
		if v.valueCarriesKeyMaterial(i) {
			// A value that is a complete body line on its own is covered by the
			// main loop. It ends the preceding run — the structural values before
			// it ("severity", "category", "file") must not be joined into a mask
			// with it — but the run restarts at this leaf, so a short fragment
			// that follows it ("AQAB", or "part: MIIEowIB") is still
			// reconstructed and masked instead of surviving once the markers are
			// gone (#5705).
			spans.covered[i] = true
			flush()
			bodySeeded = true
		}
		material := pemBodyRuns(valBytes)
		if len(material) == 0 {
			flush()
			continue
		}
		if len(material) == 1 && !allSingle {
			// A one-character value must not extend a run that already holds a
			// longer member, or a lone free-text character after a body line
			// would be masked. Flush and restart so a body stored one character
			// per member is still decided on its own joined text.
			flush()
		}
		allSingle = allSingle && len(material) == 1
		group = append(group, i)
		joined = append(joined, material...)
	}
	flush()
}

// valueCarriesKeyMaterial reports whether the decoded key or string value at
// index i has to be replaced whole: it carries a block marker, or one of its runs
// holds base64 body material.
func (v *jsonProvenance) valueCarriesKeyMaterial(i int) bool {
	return textCarriesKeyMaterial(v.decoded.Bytes()[v.ranges[i].start:v.ranges[i].end])
}

// textCarriesKeyMaterial reports whether a decoded key or value's text carries a
// block marker or a run of base64 body material. A leaf outside those two shapes
// is free text or a schema-constrained token that a framing-spanning match only
// covers because a lazy pattern ran from one member's marker to another's, so it
// keeps its content.
func textCarriesKeyMaterial(text []byte) bool {
	if privateKeyMarkerRe.Match(text) {
		return true
	}
	// Every run is checked, not only the first. A value can prefix the body with
	// a hash or an id (a "sha <hex> <body>" note), and stopping at that first
	// hex-only run wrote the body back after the markers had been masked, where
	// the written-bytes rescan can no longer see the block (#5705).
	for _, run := range privateKeyMaterialRe.FindAll(text, -1) {
		if pemBodyRun(run) {
			return true
		}
	}
	return false
}

// pemBodyRun reports whether run looks like a line of PEM body material rather
// than a hash, an id, a file path or a long word. A base64 body mixes upper case,
// lower case and digits and carries a character outside the hex range, while a
// hex run has no base64-only character, a word such as "misconfiguration" has
// neither an upper-case letter nor a digit, and a path such as
// "internal/security/jsonsanitize" adds a slash but no upper case or digit.
// Requiring the full mix keeps a hex-only run from masking a required field
// (head_sha, id, file) and loses no realistic body: a 64-character line, or a
// partial final line, almost always has all four.
func pemBodyRun(run []byte) bool {
	var upper, lower, digit, base64Only bool
	for _, b := range run {
		switch {
		case b >= 'a' && b <= 'z':
			lower = true
			base64Only = base64Only || b > 'f'
		case b >= 'A' && b <= 'Z':
			upper = true
			base64Only = base64Only || b > 'F'
		case b >= '0' && b <= '9':
			digit = true
		case b == '+' || b == '/' || b == '=':
			base64Only = true
		}
	}
	return upper && lower && digit && base64Only
}

// pemBodyJoined reports whether the concatenated text of consecutive member
// segments looks like PEM body material. It is the check maskSpanBody applies to
// a body split across members: a chunk on its own may be shorter than the
// material floor or carry no digit, but the joined body reconstructs both. It
// still requires upper case, lower case and a base64-only character, which a hex
// SHA, a lowercase word, a path and free text do not have.
//
// A joined run is not automatically a body, though: consecutive schema values
// read as concatenated words — a finding's "critical", "ssrf" and "Makefile" join
// to "criticalssrfMakefile", which carries the case and base64 mix on its own. A
// body line is base64 of binary key material, so it scatters separate runs of
// upper-case letters through the text, while an enum or a filename the schema
// constrains is a word with a single upper-case run at most ("Makefile",
// "README", "Makefile2"). A digit alone does not separate the two: the trailing
// "2" of "Makefile2" is also a digit, and treating it as proof of key material
// masked a finding's severity, category and file. A joined run therefore needs a
// multi-letter upper-case run that is followed by lower case (hasMixedUpperRun)
// to be body material. A body split so that every such run fell into one segment
// that broke the run is not recognized
// here; such a body is still caught member by member when a member is a whole
// body line (pemBodyRun), and the alternative — treating every value between
// quoted markers as body — masked required schema fields and lost the review
// (#5705).
func pemBodyJoined(joined []byte) bool {
	if len(joined) < 16 {
		return false
	}
	var upper, lower, base64Only bool
	for _, b := range joined {
		switch {
		case b >= 'a' && b <= 'z':
			lower = true
			base64Only = base64Only || b > 'f'
		case b >= 'A' && b <= 'Z':
			upper = true
			base64Only = base64Only || b > 'F'
		case b == '+' || b == '/' || b == '=':
			base64Only = true
		}
	}
	if !upper || !lower || !base64Only {
		return false
	}
	return hasMixedUpperRun(joined)
}

// hasMixedUpperRun reports whether text carries a run of at least two upper-case
// letters that is immediately followed by a lower-case letter. That is the shape
// base64 of binary material scatters through a line ("MIIEow", "QWERTYuiop"):
// capitals recur inside a word and are followed by lower case. A schema word or
// filename produces a single leading capital ("Makefile"), a trailing digit that
// resets the run ("Makefile2"), or an all-capitals token at the end of the word
// ("README"), and none of those is followed by lower case after a multi-letter
// run. A digit alone therefore no longer settles the question, which is what let
// "Makefile2" mask required schema fields (#5705).
func hasMixedUpperRun(text []byte) bool {
	run := 0
	for _, b := range text {
		switch {
		case b >= 'A' && b <= 'Z':
			run++
		case b >= 'a' && b <= 'z':
			if run >= 2 {
				return true
			}
			run = 0
		default:
			run = 0
		}
	}
	return false
}

// leafContaining returns the index of the leaf that fully contains [start, end),
// or -1 when no single leaf does.
func (v *jsonProvenance) leafContaining(start, end int) int {
	for i, r := range v.ranges {
		if r.start <= start && end <= r.end {
			return i
		}
	}
	return -1
}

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
		// A private-key block spanning values cannot be masked in place
		// without breaking the surrounding JSON.
		if finding.Name == "private_key" {
			return []byte(failClosedSpansMembersJSON), res.Findings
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
	// A private-key block that spans records has to be detected on the original
	// framing: per-record masking of a sensitive member removes the BEGIN
	// marker, after which neither the record scan nor the whole-stream scan can
	// recognize the block.
	content, crossRecordFindings := failClosedCrossRecordPrivateKeys(content)
	var (
		out      bytes.Buffer
		findings []Finding
		spans    []recordSpan
	)
	findings = append(findings, crossRecordFindings...)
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
	// within-record whole-value secret is caught by SanitizeJSONDocument, and a
	// private-key block crossing records by failClosedCrossRecordPrivateKeys. What
	// remains spans a record boundary.
	findings = append(findings, stream.Findings...)
	return failClosedRecordSpans(rebuilt, spans, stream), findings, nil
}

// recordSpan is the byte range of one non-empty JSONL record in the rebuilt
// stream, excluding its trailing newline.
type recordSpan struct {
	start, end int
}

// failClosedCrossRecordPrivateKeys replaces the records that carry part of a
// private-key block crossing record boundaries with a valid marker. Match
// offsets come from a decoded view of the whole stream, so a marker written with
// \u escapes is still recognized, and every match maps back to the records that
// carry it.
func failClosedCrossRecordPrivateKeys(content []byte) ([]byte, []Finding) {
	spans := jsonLineSpans(content)
	if len(spans) == 0 {
		return content, nil
	}
	covered, findings := newJSONLineView(content, spans).spanningRecordPrivateKeys()
	if len(findings) == 0 {
		return content, nil
	}
	var out bytes.Buffer
	cursor := 0
	for i, span := range spans {
		if !covered[i] {
			continue
		}
		out.Write(content[cursor:span.start])
		out.WriteString(failClosedCrossRecordJSON)
		cursor = span.end
	}
	out.Write(content[cursor:])
	return out.Bytes(), findings
}

// jsonLineView is an order-preserving, decoded view of a JSONL stream: every
// object key and string value of every record, in document order, with a newline
// between records so nothing a record does not contain can join its neighbours.
// The raw bytes are not usable for cross-record matching: a record may encode a
// marker with \u escapes, and a BOM-prefixed record is not valid JSON until the
// mark is stripped.
type jsonLineView struct {
	decoded bytes.Buffer
	// records holds each record's range in the view, excluding the separator.
	records []recordSpan
	// leaves holds every decoded key and string value with the record it came
	// from, so a match can be mapped back to whole records.
	leaves []jsonLineLeaf
}

// jsonLineLeaf is one decoded object key or string value in a jsonLineView.
type jsonLineLeaf struct {
	record    int
	span      recordSpan
	key       bool
	memberKey string
}

// newJSONLineView builds the decoded view of a stream whose non-empty records
// start at spans. A record that is one JSON document contributes its decoded
// leaves; anything else contributes its raw text as a single leaf, so a stream of
// PEM text lines is still matched line by line.
func newJSONLineView(content []byte, spans []recordSpan) *jsonLineView {
	view := &jsonLineView{}
	for i, span := range spans {
		start := view.decoded.Len()
		line := content[span.start:span.end]
		if body := jsonRecordBody(line); json.Valid(body) {
			prov := collectJSONLeaves(body)
			view.decoded.Write(prov.decoded.Bytes())
			for j, r := range prov.ranges {
				view.leaves = append(view.leaves, jsonLineLeaf{
					record:    i,
					span:      recordSpan{start: start + r.start, end: start + r.end},
					key:       prov.keys[j],
					memberKey: prov.memberKeys[j],
				})
			}
		} else {
			view.decoded.Write(line)
			if end := view.decoded.Len(); end > start {
				view.leaves = append(view.leaves, jsonLineLeaf{record: i, span: recordSpan{start: start, end: end}})
			}
		}
		view.records = append(view.records, recordSpan{start: start, end: view.decoded.Len()})
		view.decoded.WriteByte('\n')
	}
	return view
}

// spanningRecordPrivateKeys finds the private-key blocks in the decoded view that
// cross a record boundary and reports which records must be replaced.
//
// A block whose markers sit in different records is not proof that key material
// spans them — a transcript that quotes the header in one record and the footer
// in another matches too — so only the records the block carries content into are
// replaced. The records the match starts and ends in always carry marker text and
// are replaced; a record in between is replaced only when its leaves hold a block
// marker or PEM body material (textCarriesKeyMaterial), or when the joined text
// of consecutive leaves looks like a PEM body line (maskMiddleRecordBody). Those
// are the two shapes key material takes, while free text and structural values
// between a quoted marker pair stay readable, so a transcript of work on this very
// code is not gutted. The single-document path localizes the same way (#5705).
func (v *jsonLineView) spanningRecordPrivateKeys() ([]bool, []Finding) {
	covered := make([]bool, len(v.records))
	var findings []Finding
	for _, match := range privateKeyRe.FindAllIndex(v.decoded.Bytes(), -1) {
		var hit []int
		for i, record := range v.records {
			if record.start < match[1] && match[0] < record.end {
				hit = append(hit, i)
			}
		}
		// A block confined to one record is handled by that record's own
		// sanitization.
		if len(hit) < 2 {
			continue
		}
		findings = append(findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "private_key",
			Severity: "critical",
			Detail:   "Private key block spans records; removed the records carrying block content",
		})
		covered[hit[0]] = true
		covered[hit[len(hit)-1]] = true
		v.maskMiddleRecordBody(hit, covered)
	}
	return covered, findings
}

// maskMiddleRecordBody covers the records between a cross-record block's boundary
// records when their leaves carry key material. It is the record-level counterpart
// of maskSpanBody: consecutive candidate leaves are decided together, because a
// body split so that every line is short or digit-free is only recognizable once
// the lines are joined. A leaf joins a run at any length, since the joined text is
// what has to look like a body line, except that a single-character leaf joins
// only while the run is empty or entirely single-character (see maskSpanBody), so
// an isolated single-character value keeps its content and a body stored one
// character per record is still reconstructed. An object key never joins the run, since a key
// is structure rather than body, but it does not break the run either: a body
// stored in separate object members of one record is still reconstructed. Only the
// base64 runs embedded in a leaf join the run (pemBodyRuns), so line framing, a
// "part:" prefix and the punctuation around a fragment do not break it, while a
// leaf with no base64 run at all breaks it. A key whose own name is a body line
// carries key material, so its record is covered on its own.
func (v *jsonLineView) maskMiddleRecordBody(hit []int, covered []bool) {
	first, last := hit[0], hit[len(hit)-1]
	var group []int
	var joined []byte
	// bodySeeded says the current run was restarted at a recognized body line.
	bodySeeded := false
	// allSingle is the JSONL counterpart of the single-document tracker: a
	// one-character value only joins a run that is empty or all-single, so a
	// body stored one character per record is reconstructed while an isolated
	// one-character value after a body line stays free text (#5705).
	allSingle := true
	flush := func() {
		if len(group) == 0 {
			bodySeeded = false
			return
		}
		if bodySeeded || pemBodyJoined(joined) {
			for _, i := range group {
				covered[v.leaves[i].record] = true
			}
		}
		group = group[:0]
		joined = joined[:0]
		bodySeeded = false
		allSingle = true
	}
	for i, leaf := range v.leaves {
		// The boundary records are already covered, and their leaves neither
		// extend nor join a middle run.
		if leaf.record <= first || leaf.record >= last {
			flush()
			continue
		}
		text := v.decoded.Bytes()[leaf.span.start:leaf.span.end]
		if leaf.key {
			// A key name is structure: it never joins the run, but it must not
			// break one either, so a body split across object members of the
			// same record is still reconstructed. A key name that is itself
			// body material covers the record on its own.
			if textCarriesKeyMaterial(text) {
				covered[leaf.record] = true
				flush()
			}
			continue
		}
		if isSchemaConstrainedField(leaf.memberKey, string(text)) {
			// Schema-constrained review fields never join candidate runs and
			// break any pending run (#5705).
			flush()
			continue
		}
		if textCarriesKeyMaterial(text) {
			// A recognized body line covers its own record and ends the preceding
			// run, so structural values before it are not joined into a mask with
			// it. The run restarts at this leaf, so a short fragment that follows
			// is reconstructed and its record masked with it (#5705).
			covered[leaf.record] = true
			flush()
			bodySeeded = true
		}
		material := pemBodyRuns(text)
		if len(material) == 0 {
			flush()
			continue
		}
		if len(material) == 1 && !allSingle {
			// See maskSpanBody: a lone one-character value must not extend a run
			// that already holds a longer member, or free text after a body line
			// would be masked.
			flush()
		}
		allSingle = allSingle && len(material) == 1
		group = append(group, i)
		joined = append(joined, material...)
	}
	flush()
}

// jsonRecordBody returns a JSONL record's JSON body: surrounding whitespace and a
// leading UTF-8 BOM removed. encoding/json rejects a BOM, so a record carrying one
// would otherwise be read as plain text and its \u-escaped markers never decoded,
// which hid a cross-record block and left the key body behind (#5705).
func jsonRecordBody(line []byte) []byte {
	return bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(line), utf8BOM))
}

// collectJSONLeaves walks doc and records every decoded object key and string
// value, in document order, in a view where a value split across members reads as
// one contiguous run of text. Each leaf's range in that view is kept so a match
// can be mapped back to the members that carry it.
func collectJSONLeaves(doc []byte) *jsonProvenance {
	prov := &jsonProvenance{}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var walkValue func(memberKey string)
	walkValue = func(memberKey string) {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				for dec.More() {
					keyTok, err := dec.Token()
					if err != nil {
						return
					}
					key, ok := keyTok.(string)
					if !ok {
						return
					}
					prov.addString(key, true, "")
					walkValue(key)
				}
				_, _ = dec.Token() // consume the closing delimiter
			case '[':
				for dec.More() {
					walkValue("")
				}
				_, _ = dec.Token() // consume the closing delimiter
			}
		case string:
			prov.addString(t, false, memberKey)
		}
	}
	walkValue("")
	return prov
}

// jsonLineSpans returns the byte range of every non-empty line in content,
// excluding its trailing CR/LF framing.
func jsonLineSpans(content []byte) []recordSpan {
	var spans []recordSpan
	for start := 0; start < len(content); {
		end := bytes.IndexByte(content[start:], '\n')
		if end < 0 {
			end = len(content)
		} else {
			end += start
		}
		lineEnd := end
		if lineEnd > start && content[lineEnd-1] == '\r' {
			lineEnd--
		}
		if len(bytes.TrimSpace(content[start:lineEnd])) > 0 {
			spans = append(spans, recordSpan{start: start, end: lineEnd})
		}
		start = end + 1
	}
	return spans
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
// value is still found, and a secret spanning JSON framing stays visible in the
// rewritten bytes. String values that a framing-spanning private key carries key
// material into, and key names whose own text carries a block marker, are
// replaced whole, which is how such a block is neutralized member by member.
func rewriteJSONTokens(doc []byte, p *Pipeline, spans privateKeySpans) ([]byte, []Finding, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var (
		buf bytes.Buffer
		w   = &jsonRewrite{pipeline: p, spans: spans}
	)
	if err := w.writeValue(dec, &buf, ""); err != nil {
		return nil, nil, fmt.Errorf("could not tokenize JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("unexpected trailing JSON content")
	}
	return buf.Bytes(), w.findings, nil
}

// jsonRewrite is the state one token walk carries: the pipeline, the findings it
// has collected, and the keys and string values a framing-spanning private key
// covers.
type jsonRewrite struct {
	pipeline *Pipeline
	findings []Finding
	spans    privateKeySpans
	// index counts the keys and string values already walked, in document
	// order, so it lines up with the ranges in jsonProvenance.
	index int
}

// nextIndex advances the leaf cursor past the next key or string value and
// returns that leaf's index in the provenance view.
func (w *jsonRewrite) nextIndex() int {
	i := w.index
	w.index++
	return i
}

// valueMasked reports whether the string value at index i carries part of a
// framing-spanning private key and must be replaced whole.
func (w *jsonRewrite) valueMasked(i int) bool { return w.spans.covered[i] }

// keyMasked reports whether the object key at index i carries a block marker and
// must be replaced whole.
func (w *jsonRewrite) keyMasked(i int) bool { return w.spans.maskedKeys[i] }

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
		if w.valueMasked(w.nextIndex()) {
			return writeJSONString(buf, privateKeyMask)
		}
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
			masked := w.keyMasked(w.nextIndex())
			sanitizedKey, keyFindings := sanitizeJSONKey(key, w.pipeline)
			if masked {
				// The key name carried a private-key block marker, so it is
				// block content rather than structure and cannot be kept.
				sanitizedKey, keyFindings = privateKeyMask, nil
			}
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
