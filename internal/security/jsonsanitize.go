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
	// private-key block was split across members, so no single value could be
	// masked in place. It is its own reason so an operator alert names the real
	// cause instead of a generic syntax failure (review finding on #10082).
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
// reason. It is the writing half of OutputRemoval: both sanitizers return nil
// bytes with their error, so a caller that must still write a valid fail-closed
// document (rather than leave the file empty or unscanned) writes what this
// returns and OutputRemoval will report the same reason without hardcoding the
// JSON literal. Sharing the RemovalReason* constants keeps the bytes a caller
// emits inside the set the recognizer knows, so the operator alert cannot
// silently stop firing on a one-byte drift (#10082).
//
// ok is false when reason names no marker.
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
// value itself does not match a secret pattern. The word list is
// sensitiveKeyAlternation in redactor.go, shared with the json_field pattern, so
// the structural walk and the text scan cannot disagree about which keys count
// as sensitive (review finding on #10082).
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
// This and SanitizeJSONLines are library primitives: neither is wired into the
// CLI output scan yet, so landing the changes here does not by itself close the
// artifact-corruption path. The wiring that routes run output through them ships
// separately (#10085).
func SanitizeJSONDocument(doc []byte, p *Pipeline) ([]byte, []Finding, error) {
	if !IsJSONDocument(doc) {
		return doc, nil, nil
	}
	// A BOM is framing rather than content: the token walk cannot parse it, and
	// every return below puts it back, so it is stripped once here.
	body := bytes.TrimPrefix(doc, utf8BOM)
	// A private-key block whose markers sit in different leaves must be caught
	// before the walk rewrites any of them: a marker stored under a
	// sensitive-named key is masked by the leaf walk, and the rebuilt-document
	// backstop that runs after the walk then sees only the body and the other
	// marker, so the key material would be returned in clear text (review
	// finding on #10082). The decoded, normalized leaves are the form that still
	// carries both markers once a sensitive value would be masked and once an
	// escape or invisible character is undone, so the check runs on them and
	// fails the document closed. The prose mentions it exempts are recorded by
	// leaf range and carried to the backstop through pre: the walk can mask the
	// prose that earned an exemption, and the backstop must not read the
	// reshaped mention as a key (review finding on #10082).
	pre := precheckSplitPEM(body)
	if pre.split {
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
		// json.Valid accepted the text and the walk uses the same scanner, so
		// this is a decoder limit rather than a syntax error. Return the error
		// so the caller fails closed instead of writing unscanned bytes.
		return nil, nil, fmt.Errorf("could not sanitize JSON document: %w", err)
	}
	// Scan the rebuilt form, not the bytes that happened to come in, for the
	// whole-value secrets a leaf scan cannot see: a registered runtime value, or
	// a private-key block that spans JSON framing and so cannot be mapped back to
	// a single leaf. The rebuilt form is the document as the decoder sees it, so
	// a marker written as an escape (\u002d for the leading dash of a PEM header)
	// reads as the marker here even though the encoded bytes never match. That
	// matters most when no leaf produced a finding — a block split across leaves
	// has no complete marker in any one of them — so the scan cannot be skipped
	// just because the walk found nothing. The original bytes are still what gets
	// written when the scan is clean, because re-encoding alone must not rewrite
	// a clean file (#5705).
	sanitizedOut, outputFindings := redactJSONOutput(rebuilt, pre, p)
	if len(findings) == 0 && len(outputFindings) == 0 {
		// The rebuilt form compacts whitespace, so it differs from the original
		// bytes even when nothing was redacted — and the original is what a clean
		// document returns. A registered runtime value that spans JSON framing plus
		// whitespace exists only in the original, so the bytes that will actually be
		// written need their own scan before the document can be called clean
		// (#10082).
		sanitizedOut, outputFindings = redactJSONOutput(body, pre, p)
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

// splitPEMBlockRe finds a private-key block in decoded JSON text. It is the same
// pattern the value scan uses, compiled once here so the pre-walk check and the
// rebuilder cannot drift.
var splitPEMBlockRe = regexp.MustCompile(privateKeyPattern)

// pemBeginLiteral is the literal every private-key block starts with. The
// prose-mention guard replaces it with a sentinel to hold a mentioned block out
// of a whole-value scan, so the literal is named once here rather than repeated
// at each use.
const pemBeginLiteral = "-----BEGIN"

// splitPEMProseRe matches three or more alphabetic words separated by spaces or
// tabs on one line: a phrase a person wrote, not a PEM body or a two-word field
// name. A PEM body holds base64 runs with no interior whitespace, and a body
// split across JSON leaves is separated by newlines, so three words is the shape
// that tells a review quoting the two markers from a key split across members
// (review findings on #10082). Two words are not enough: an object key such as
// "part one" must not make a span of real body chunks read as prose.
var splitPEMProseRe = regexp.MustCompile(`[A-Za-z]{2,}[ \t]+[A-Za-z]{2,}[ \t]+[A-Za-z]{2,}`)

// splitPEMBodyRunRe matches a maximal run of characters a private-key body is
// made of. '/' is deliberately not in the class, whatever the base64 alphabet
// says: a PEM body line is a contiguous run with no interior '/', while a file
// path is segments joined by '/', so excluding it shatters a path into its
// segments however long the path is, while a real body line stays one long run
// (review finding on #10082 — the class used to include '/', so a long path
// between two prose marker mentions read as a body line). '.' and '_' are not
// base64 either, so a dotted path or an underscored identifier breaks the same
// way. The 8-run minimum is where a run stops being word-sized; the shape test
// in pemBodyRunIsKeyMaterial then decides whether it is key material, because
// length alone cannot tell a commit SHA, a hex ID or a long identifier from key
// material.
//
// A run is only one of the shapes a chunk of body can take, which is why
// pemBodyHasKeyMaterial also reads the span line by line: a slash-bearing body
// line whose '/'-separated segments are each shorter than eight characters
// yields no qualifying run, and a body diced across leaves into chunks shorter
// than eight characters yields no run at all, yet both are key material once
// their material is judged as one piece (review findings on #10082).
var splitPEMBodyRunRe = regexp.MustCompile(`[A-Za-z0-9+=]{8,}`)

// isHexToken reports whether s is entirely hexadecimal. Base64 draws from 64
// characters and hex from 22 of them, so sixteen or more characters of real key
// material spelling nothing outside [0-9A-Fa-f] has odds around one in a
// billion, while a commit SHA, a Git object ID or any other hash a review
// quotes is hexadecimal by construction. A hex run is therefore read as a hash
// or an ID by the line tests, never as a body chunk — with one exception: hex
// characters are valid base64, so a whole-hex span at a body's scale is
// re-weighed as an encoded body by pooledShape in pemBodyHasKeyMaterial
// (review findings on #10082).
func isHexToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case '0' <= c && c <= '9', 'a' <= c && c <= 'f', 'A' <= c && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// pemBodyRunIsKeyMaterial reports whether a base64 run reads as private-key body
// rather than as the paths, identifiers and hex tokens review output carries
// between findings. A run that matched splitPEMBodyRunRe is already at least
// eight base64 characters with no '/', '.', '_' or space; that is not enough on
// its own, so one of two shapes must also hold (review findings on #10082):
//
//   - majority non-lowercase. Base64 of random bytes — which key bodies are,
//     DER-encoded or not — draws about 59% of its characters from the
//     non-lowercase part of the alphabet, so real body material sits well
//     above half whatever the key type: RSA-sized DER additionally begins
//     with the base64 of 0x30 0x82, which spells the all-capitals "MII…",
//     but EC SEC1 keys start "MHcC", Ed25519 PKCS#8 keys "MC4C", and OpenSSH
//     bodies start "b3Bl", which is not DER at all — the majority is the
//     property the test depends on, not the RSA prefix. An English word, a
//     lowercase path segment or a camelCase identifier (mostly lowercase
//     letters) does not sit above half;
//   - or at least sixteen characters holding both a letter and a digit, '+'
//     or '=': the shape of a whole base64 chunk. Below that bound a run is no
//     more telling than an eight-character abbreviated commit SHA, and an
//     all-digit run is a timestamp or an ID rather than body material.
//
// A run that is entirely hexadecimal is never key material, whatever its length
// or case: isHexToken explains why — with the whole-hex exception weighed
// separately by pooledShape, at a body's scale. A full commit SHA between two
// prose marker mentions is therefore ordinary review content, not a split key,
// and the document that quotes it stays intact (review finding on #10082).
//
// A run that holds neither shape is treated as prose even when the span around
// it matches the word rule, because the alternative drops a legitimate review
// that quotes an identifier between two marker mentions. The cost runs the other
// way too: key material diced into runs shorter than eight characters, or into
// lowercase digit-free runs of eight to fifteen, can still be read as prose.
// That residue is why #10084 masks a split body member by member from a decoded
// view instead of trusting this classification to catch every dicing.
func pemBodyRunIsKeyMaterial(run string) bool {
	if isHexToken(run) {
		return false
	}
	var upper, letters, digits int
	for i := 0; i < len(run); i++ {
		switch c := run[i]; {
		case 'A' <= c && c <= 'Z':
			upper++
			letters++
		case 'a' <= c && c <= 'z':
			letters++
		default: // '0'-'9', '+' and '='
			digits++
		}
	}
	if 2*upper > len(run) {
		return true
	}
	return len(run) >= 16 && letters > 0 && digits > 0
}

// pemBodyMaterial extracts the base64 material of one line of a marker span:
// the characters a private-key body is made of, with everything that carries
// none of it dropped. '/' is the one that matters: it is a valid base64
// character, so a real body line can hold it, but it is also what joins the
// segments of a file path, which is why splitPEMBodyRunRe excludes it. Dropping
// it here instead lets a slash-bearing body line be judged as one piece while a
// path is still judged by its letters and digits — lowercase words either way —
// so the path false positive the '/' exclusion fixed does not come back (review
// finding on #10082).
func pemBodyMaterial(line string) string {
	out := make([]byte, 0, len(line))
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '+', c == '=':
			out = append(out, c)
		}
	}
	return string(out)
}

// majorityNonLowercase reports whether more than half of material is not a
// lowercase letter. Base64 of random bytes — which key bodies are, DER-encoded
// or not — is about 59% non-lowercase, so real body material sits above half
// whatever the key type: RSA-sized DER bodies open with the all-capitals "MII…"
// prefix, but EC SEC1 bodies start "MHcC" and Ed25519 PKCS#8 bodies "MC4C",
// and it is the majority that is the property, not the RSA prefix. A path, a
// camelCase identifier or a lowercase word list sits far below it. Callers
// pass the material pemBodyMaterial extracted, so separators are already gone.
func majorityNonLowercase(material string) bool {
	nonLower := 0
	for i := 0; i < len(material); i++ {
		if !('a' <= material[i] && material[i] <= 'z') {
			nonLower++
		}
	}
	return 2*nonLower > len(material)
}

// pemBodyHasKeyMaterial reports whether the span between the markers carries
// material that reads as private-key body rather than as the prose, paths,
// identifiers and hex tokens review output carries between findings. It reads
// the span line by line, the way the span is laid out: a chunk of body split
// across JSON leaves sits on a line of its own with no interior whitespace,
// while the sentence a review writes between two marker mentions carries
// spaces. Interior whitespace alone does not make a line prose, though: a
// dicing can lay its groups out space-separated on one line, or pad each chunk
// with a prose word, so such a line is first judged by the material its
// whitespace hides — whole, and as short per-word fragments that pool — and
// only then treated as the prose that ends a run of short chunks (review
// findings on #10082).
//
// A solid line — no interior whitespace — is judged by the base64 material
// pemBodyMaterial extracts from it, and a whitespace line by the same material
// with its spaces and tabs removed:
//
//   - a line whose material is entirely hexadecimal is a hash, an ID or a
//     commit SHA, not body material, and is skipped by the line tests
//     (isHexToken explains why). Its mass still counts toward the whole-hex
//     rule in pooledShape, because hex characters are valid base64 and a body
//     hex-encoded between the markers is only "hashes" line by line;
//   - a line whose material is at least eight characters is shape-tested on its
//     own: it is key material when more than half of the material is not a
//     lowercase letter. Base64 of random bytes is about 59% non-lowercase, so
//     real body material sits above half whatever the key type — RSA-sized
//     DER bodies open all-capitals ("MII…"), EC SEC1 bodies and Ed25519
//     PKCS#8 bodies open "MHcC"/"MC4C", and OpenSSH bodies are not DER at all
//     — while a path, a camelCase identifier or a lowercase word list sits
//     far below it. There is deliberately no letters-and-digits branch
//     here: a versioned path such as go/pkg/mod/golang.org/x/tool@v0.28.0 has
//     letters and digits in its material and is not key material, and its runs
//     are too short for the single-run test to catch it either;
//   - a line whose material is shorter than eight characters — below the
//     single-run minimum — is held with its neighbours: consecutive short
//     materials are joined, and once the join reaches sixteen characters it is
//     shape-tested like a run (majority non-lowercase, or letters and digits
//     and not hex). A body diced across leaves into short chunks reassembles
//     through the join — four four-character chunks spell "MIIEowIBAAKCAQEA" —
//     while a list of object keys does not, because lowercase words fail the
//     shape test however many of them join. A prose line ends the join, so
//     chunks on either side of a sentence are not pooled;
//   - because a prose member can be interleaved between chunk groups — an
//     output that dices a body and pads every group with a three-word note
//     keeps each join under the bound — the short materials are also pooled
//     across the whole span, and the pool is tested with the conservative
//     shape alone: majority non-lowercase and not hex, with no
//     letters-and-digits branch, so a short digit-bearing field name cannot
//     tip a pooled word list over the line. Only chunk-shaped material enters
//     the pool — at least two non-lowercase characters and not a hexadecimal
//     token, the same gate a padded line's fragments pass — so padding a body
//     with a list of short lowercase words cannot dilute the pool's majority
//     (review finding on #10082). An unmodified key body cannot be
//     partitioned entirely into pieces that read majority lowercase — base64
//     draws 26 of its 64 characters from lowercase, so a real body holds well
//     over half non-lowercase characters and some piece or some pool of them
//     carries that majority — so dicing and interleaving do not evade the
//     check. The price is that a span holding sixteen or more characters of
//     short non-lowercase leaves, a run of ALL-CAPS field names for example,
//     fails closed, which errs the way the rest of the sanitizer does.
//
// The residue is narrower than the single-run test's but real: short hex
// quoted as words or diced below the whole-hex rule's bounds — a review's
// hashes and ids, and dicings whose pooled material never reaches sixteen
// characters — plus shapes small enough to stay under them. A whole body
// hex-encoded between the markers no longer rides the exemption once its hex
// mass reaches a body's scale (minHexBodyChars) and dominates the span's
// material, so what remains outside is the prose and sub-body-scale side the
// exemption exists for. #10084 masks a split body member by member from a
// decoded view instead of trusting this classification to catch every dicing.
// minHexBodyChars is the smallest whole-hex mass a marker span's material must
// carry before the hex can be read as an encoded body rather than as hashes a
// review quotes: a DER-encoded RSA body runs to hundreds of hex characters,
// while a quoted SHA-1 is forty and a SHA-256 sixty-four. See pooledShape in
// pemBodyHasKeyMaterial (review finding on #10082).
const minHexBodyChars = 128

func pemBodyHasKeyMaterial(body string) bool {
	var (
		joined       strings.Builder
		nonLower     int
		letters      int
		digits       int
		joinedChars  int
		pooled       strings.Builder
		poolNonLower int
		poolChars    int
		// hexChars counts the chunk-shaped material that a padded line's
		// fragments carry but the hex gate keeps out of the pool: hex
		// characters are valid base64, so that material is body-shaped when
		// anything else pools beside it (see pooledShape).
		hexChars int
		// hexBody and bodyTotal track the span's hex mass against its whole
		// material mass: hex characters are valid base64, so a body that was
		// hex-encoded between the markers reads as nothing but "hashes" to
		// the line tests while holding a whole recoverable key (see
		// pooledShape).
		hexBody   int
		bodyTotal int
	)
	// shape judges one run of consecutive short chunks: both shapes are
	// available to it, because everything in it sits on adjacent lines the way
	// a dicing lays out its chunks.
	shape := func() bool {
		s := joined.String()
		if joinedChars < 16 || isHexToken(s) {
			return false
		}
		if 2*nonLower > joinedChars {
			return true
		}
		return letters > 0 && digits > 0
	}
	// pooledShape judges the whole span's short material at once. Only the
	// conservative shape is available to it: pooling crosses prose lines, so a
	// letters-and-digits branch would let one short digit-bearing field name
	// turn a pooled list of ordinary keys into key material.
	//
	// Hexadecimal material joins the balance through hexChars rather than the
	// majority count, because hex alone is the declared hash residue — a
	// review quoting a SHA between the markers must stay intact. But hex
	// beside chunk-shaped material is a dicing whose bulk stops reading as
	// base64 only where it spells hex, and it kept the recoverable material
	// clear while non-hex prefix chunks pooled under the bound (review finding
	// on #10082). The mixed rule fails that span closed; a sentence quoting
	// short hex words has no chunk-shaped material pooling beside them.
	//
	// hexBody is the same reasoning at the scale of a whole body. An encoded
	// key spells its entire body as hex — hundreds of characters on long
	// solid lines — and the hash exemption read every such line as an ID, so
	// a hex-encoded key between two markers came back with a single prose
	// sentence as its only other content and was exempted whole, where the
	// base redacted every PEM block unconditionally (review finding on
	// #10082). Two bounds hold the quoted-hash side of the exemption: the hex
	// mass must reach a body's smallest real scale — an RSA body is hundreds
	// of hex characters, a quoted SHA forty to sixty-four (minHexBodyChars) —
	// and it must dominate the span's material, so prose quoting one or two
	// hashes among its words keeps a minority-hex span and stays intact.
	pooledShape := func() bool {
		s := pooled.String()
		if poolChars >= 16 && !isHexToken(s) && 2*poolNonLower > poolChars {
			return true
		}
		if poolChars > 0 && poolChars+hexChars >= 16 {
			return true
		}
		return minHexBodyChars <= hexBody &&
			3*hexBody >= 2*bodyTotal
	}
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.ContainsAny(trimmed, " \t") {
			// A line with interior whitespace is usually the sentence a review
			// writes between two marker mentions, but a dicing can also lay
			// its groups out space-separated on one line: the groups never
			// form a qualifying run and the line used to be skipped whole, so
			// a body diced that way read as prose and its recoverable
			// material came back in clear text (review finding on #10082).
			// The line is therefore judged by the material its whitespace
			// hides, with the same majority test a solid line gets. A
			// sentence stays exempt because its stripped material is majority
			// lowercase, and a hash quoted inside one stays exempt because
			// isHexToken still sees the material whole.
			if material := pemBodyMaterial(trimmed); len(material) >= 8 && !isHexToken(material) &&
				majorityNonLowercase(material) {
				return true
			}
			// A dicing can also pad each chunk with a prose word on the same
			// line — "part: MIIE" — so the stripped material is half prose,
			// fails the majority test, and no group reaches the run minimum
			// (review finding on #10082). The line's fragments below the run
			// minimum are pooled like the short material of a solid line — a
			// fragment of eight or more characters is an unbroken run in the
			// raw text and belongs to the single-run test, which is also what
			// keeps serialized framing from gluing chunks into one giant
			// fragment — gated on the shape that tells a chunk from a prose
			// word: at least two of its characters not lowercase, whatever
			// the fragment's length — a capitalized word carries one and an
			// all-lowercase word none, while base64 draws more than half its
			// alphabet from non-lowercase. The length minimum the gate once
			// carried excluded a body diced into two- and three-character
			// chunks from the pool entirely, however much of it there was,
			// which went beyond the sub-bound residue the exemption declares
			// (review finding on #10082). Fragments are also skipped when
			// hexadecimal, so a hash quoted in the sentence stays out. The
			// pool keeps its conservative majority shape, so prose words that
			// do pool cannot turn a span into key material on their own.
			for _, field := range strings.Fields(trimmed) {
				fragment := pemBodyMaterial(field)
				if len(fragment) >= 8 {
					// An unbroken eight-character run belongs to the
					// single-run test; when it is hex it is also an encoded
					// body's natural line width, so its mass counts toward
					// the whole-hex rule in pooledShape.
					if isHexToken(fragment) {
						hexBody += len(fragment)
					}
					continue
				}
				fragmentNonLower := 0
				for i := 0; i < len(fragment); i++ {
					if !('a' <= fragment[i] && fragment[i] <= 'z') {
						fragmentNonLower++
					}
				}
				if isHexToken(fragment) {
					// Hexadecimal characters are valid base64, so a hex-shaped
					// fragment is a hash only while nothing chunk-shaped pools
					// beside it. A dicing whose bulk spells hex — short non-hex
					// prefix chunks followed by hex-looking chunks — passed
					// neither shape test on its own and the block was exempted
					// as prose (review finding on #10082), so a chunk-shaped
					// hex fragment is counted here and pooledShape joins it to
					// the pool's bound as soon as any real chunk pools.
					// Lowercase hex is a prose word shape — cafe, beef — and
					// is not counted at all.
					if fragmentNonLower >= 2 {
						hexChars += len(fragment)
					}
					continue
				}
				if fragmentNonLower < 2 {
					continue
				}
				pooled.WriteString(fragment)
				poolChars += len(fragment)
				poolNonLower += fragmentNonLower
			}
			// The line's whole material counts toward the span's mass whether
			// or not it is chunk-shaped: the whole-hex rule in pooledShape
			// compares hex against everything the markers bracket.
			bodyTotal += len(pemBodyMaterial(trimmed))
			// A prose line ends the run of short chunks around it.
			if shape() {
				return true
			}
			joined.Reset()
			joinedChars, nonLower, letters, digits = 0, 0, 0, 0
			continue
		}
		material := pemBodyMaterial(trimmed)
		bodyTotal += len(material)
		switch {
		case material == "":
			continue
		case len(material) >= 8 && isHexToken(material):
			// A hash, an ID or a commit SHA: not body material — but hex
			// characters are valid base64, so the mass still counts toward
			// the whole-hex rule in pooledShape, where only a body's scale
			// of hex weighs against the exemption.
			hexBody += len(material)
			continue
		case len(material) >= 8:
			// Majority non-lowercase is the shape of base64, not of a path
			// or an identifier: pemBodyMaterial has already dropped the
			// separators, so the counts are over the material itself.
			if majorityNonLowercase(material) {
				return true
			}
		default:
			// Short materials feed both the run they sit in and the pool,
			// but the pool only from material chunk-shaped enough to be a
			// diced body's piece: a padding line written as a list of short
			// lowercase words — one word per line, so every line is short
			// and solid — pooled them too, and enough of them diluted the
			// pool's majority until a diced body read as prose and was
			// exempted with its recoverable material (review finding on
			// #10082). The gate is the same one a padded line's fragments
			// pass: at least two non-lowercase characters, and not a
			// hexadecimal token.
			joined.WriteString(material)
			joinedChars += len(material)
			materialNonLower := 0
			for i := 0; i < len(material); i++ {
				switch c := material[i]; {
				case 'A' <= c && c <= 'Z':
					nonLower++
					letters++
					materialNonLower++
				case 'a' <= c && c <= 'z':
					letters++
				default:
					nonLower++
					digits++
					materialNonLower++
				}
			}
			if isHexToken(material) || materialNonLower < 2 {
				// Chunk-shaped hex stays out of the majority pool — hex alone
				// is the declared hash residue — but solid hex lines count
				// toward the pool's bound exactly like a padded line's hex
				// fragments, so a dicing that mixes them with short non-hex
				// chunks cannot slice its material below both shape tests
				// (review finding on #10082). Lowercase material — a hex word
				// such as cafe — carries no chunk shape and counts nowhere.
				if isHexToken(material) && materialNonLower >= 2 {
					hexChars += len(material)
				}
				continue
			}
			pooled.WriteString(material)
			poolChars += len(material)
			poolNonLower += materialNonLower
		}
	}
	if shape() {
		return true
	}
	return pooledShape()
}

// pemBlockIsProse reports whether a matched private-key block is prose that only
// names the markers. A PEM body holds base64 runs with no interior whitespace,
// and a body split across JSON leaves is separated by newlines, so three words
// between the markers mean a mention rather than a key — unless the span also
// carries key material: a qualifying run anywhere in it (review findings on
// #10082), or material that reads as a body line or as diced chunks when the
// span is read line by line, which pemBodyHasKeyMaterial decides.
func pemBlockIsProse(block string) bool {
	body, ok := splitPEMBody(block)
	if !ok || !splitPEMProseRe.MatchString(body) {
		return false
	}
	for _, run := range splitPEMBodyRunRe.FindAllString(body, -1) {
		if pemBodyRunIsKeyMaterial(run) {
			return false
		}
	}
	return !pemBodyHasKeyMaterial(body)
}

// splitPEMBody returns the text between a matched block's BEGIN and END markers:
// everything after the BEGIN line's closing ----- and before the END marker.
func splitPEMBody(block string) (string, bool) {
	begin := strings.Index(block, "-----BEGIN")
	if begin < 0 {
		return "", false
	}
	rest := block[begin+len("-----BEGIN"):]
	lineEnd := strings.Index(rest, "-----")
	if lineEnd < 0 {
		return "", false
	}
	rest = rest[lineEnd+len("-----"):]
	end := strings.Index(rest, "-----END")
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

// decodedLeafView flattens every string in doc — object keys and scalar values,
// in document order — into the decoded text a reader would see, joined by
// newlines, and returns the byte bounds of each leaf in that view.
//
// Decoding matters: a PEM marker stored as the JSON escape \u002d----BEGIN RSA
// PRIVATE KEY----- is a literal marker once unescaped but never appears as one
// in the encoded bytes. Scanning the raw document, as the first version of
// hasSplitPEMBlock did, therefore missed a split block whose marker was written
// with a JSON escape (#10082).
//
// Normalizing matters too, and for the same reason: the leaf walk runs every
// value through Pipeline.Scan, which strips invisible characters and folds
// compatibility forms before matching. A BEGIN marker spelled with a zero-width
// space or a fullwidth dash is a literal marker by the time the walk sees it, so
// a check on the merely-decoded text missed the block: the walk then masked the
// sensitive value that carried the marker, destroying it, and the body survived
// the rebuilt-document backstop (review finding on #10082). Each leaf is
// normalized here with the same normalizer, and its bounds track the normalized
// text, so the pre-walk check and the walk agree on what a marker is.
//
// Leaves are separated by a newline (which a PEM block tolerates between its
// markers) rather than glued together, so unrelated leaves cannot form a
// spurious cross-leaf match.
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

// encodedLeafSpans returns the byte range of each string token in doc's
// encoded form, in document order — the same token sequence decodedLeafView
// flattens, so index i here is index i of that view's bounds. A range starts
// where the previous token ended, which for the compact rebuilt document is
// the token's own first byte; leading whitespace in a pretty-printed original
// only widens a range leftward, and a match still maps to the leaf whose
// bytes carry it.
func encodedLeafSpans(doc []byte) [][2]int {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var spans [][2]int
	for {
		start := dec.InputOffset()
		tok, err := dec.Token()
		if err != nil {
			break
		}
		if _, ok := tok.(string); ok {
			spans = append(spans, [2]int{int(start), int(dec.InputOffset())})
		}
	}
	return spans
}

// splitPEMPrecheck is what the decoded-leaf-view pass over a document decides
// before the token walk rewrites anything: whether the document must fail
// closed for a private-key block the walk cannot mask in place, and which leaf
// ranges that pass classified as prose mentions.
type splitPEMPrecheck struct {
	// split reports that the document carries a block the leaf walk cannot
	// mask in place, so the document fails closed before the walk runs.
	split bool
	// proseSpans holds the first and last leaf index of every view match that
	// reads as prose, keyed as a range for lookup against a rebuilt match's
	// own leaf range (guardPEMProseMentions).
	proseSpans map[[2]int]bool
	// leaves is the number of string tokens the view flattened. The rebuilt
	// document's string tokens correspond to them one for one — the walk
	// rewrites values but never adds, removes or reorders a member — unless a
	// redacted number was rewritten as a string, so a leaf-count mismatch
	// disables the prose exemption instead of letting a shifted range exempt
	// the wrong span.
	leaves int
}

// precheckSplitPEM reports whether the document carries a private-key block that
// crosses a leaf boundary. A JSON string literal cannot contain a raw quote, so a
// match that spans one necessarily runs from a marker in one leaf to a marker in
// another, and the walk cannot mask it leaf by leaf. The check runs on the decoded
// and normalized view: the leaf walk masks a marker stored under a sensitive-named
// key, so after the walk the rebuilt-document backstop sees only the body and the
// surviving marker and would return the key material in clear text; and a marker
// written with a JSON escape or an invisible character only reads as a marker
// after decoding and normalization (review findings on #10082). A block that
// lives inside a single leaf is left to the walk, which masks it in place.
//
// A cross-leaf match is only treated as a split key when the text between its
// markers reads like key material. Two findings that each quote one marker are
// ordinary review prose, not a key: failing the whole document closed for them
// would drop a legitimate review once the sanitizer is wired in (review finding
// on #10082). Prose between the markers means a mention, unless it also carries
// a base64 run long enough to be a body line. Each prose match's leaf range is
// recorded for the rebuilt-document backstop: the walk can mask the prose that
// earned the exemption, and the backstop compares the reshaped mention's own
// leaf range against the range the view judged (review finding on #10082).
func precheckSplitPEM(doc []byte) splitPEMPrecheck {
	view, bounds := decodedLeafView(doc)
	if view == "" {
		return splitPEMPrecheck{}
	}
	pre := splitPEMPrecheck{leaves: len(bounds)}
	for _, match := range splitPEMBlockRe.FindAllStringIndex(view, -1) {
		first, last := matchLeafRange(match, bounds)
		if pemBlockIsProse(view[match[0]:match[1]]) {
			if pre.proseSpans == nil {
				pre.proseSpans = map[[2]int]bool{}
			}
			pre.proseSpans[[2]int{first, last}] = true
			continue
		}
		if first < 0 || first != last {
			// A match that touches no leaf, or more than one, is not a block
			// the walk can mask in place.
			pre.split = true
			return pre
		}
	}
	return pre
}

// matchLeafRange returns the first and last leaf whose bounds overlap the
// match, or (-1, -1) when the match touches no leaf. A match runs from a
// marker in its first leaf to a marker in its last and covers every leaf
// between them, so the pair identifies the span the match was judged on.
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

// preserveTrailingNewline drops the newline json.Encoder always appends and
// restores the document's own trailing newlines, so a rewrite never changes the
// file's line framing. Every trailing CR and LF byte is kept, not just one
// ending: a rewritten document that ends in several newlines must come back
// ending in the same number, or a rewrite would silently reformat a file the
// clean path returns byte-for-byte (#10082).
func preserveTrailingNewline(encoded, doc []byte) []byte {
	encoded = bytes.TrimRight(encoded, "\r\n")
	tail := doc[len(bytes.TrimRight(doc, "\r\n")):]
	return append(encoded, tail...)
}

// redactJSONOutput scans the rebuilt form of a document for secrets that only
// appear in the serialized form. Callers pass the walk's rebuilt document rather
// than the bytes received, so a marker or value written with a JSON escape is
// still seen as the text it decodes to; they write the original bytes instead
// when the scan finds nothing. Such a match does not map to a single leaf, so it
// is applied only when the redacted text is still valid JSON; otherwise the
// document fails closed with a valid marker. clean is returned unchanged when
// the scan finds nothing.
//
// Registered runtime values are masked before anything else, against the bytes
// as received, because the prose-mention guard that follows edits those bytes:
// it holds a mentioned block out of the private-key scan by replacing its
// leading marker with a sentinel, and a registered value that spans JSON
// framing and overlaps that marker can then no longer be found — the guarded
// scans would report nothing and the document would be called clean with the
// secret in it (review finding on #10082). Masking first leaves the guard's
// exemption working exactly as before for content that is not a secret.
//
// Only whole-value patterns run here. The leaf walk has already applied the
// value patterns to the decoded document, so a value match on the re-encoded
// bytes is a redaction placeholder followed by JSON escape characters rather
// than a secret, and masking it again would drop both the placeholder's prefix
// and a non-secret backslash (#5705).
//
// A private-key run that only brackets prose mentions of the markers never
// reaches this scan as a finding while the prose is still readable: the
// redactor skips a prose-only block, so it cannot be masked, and a document
// that merely talks about PEM headers is returned unchanged instead of failing
// closed (review finding on #10082). The walk can destroy that prose before
// this scan sees it — a mention under a sensitive-named key is masked to a
// placeholder — so the prose decision the pre-walk view made is carried in
// through pre and a rebuilt match covering the same leaves as a
// prose-classified view match is held out of the scan
// (guardPEMProseMentions). A private-key finding that survives that guard is
// a block spanning JSON framing the walk could not mask in place, and the
// document fails closed naming the split key rather than a generic syntax
// failure, so an operator alert states the real cause (review finding on
// #10082).
func redactJSONOutput(clean []byte, pre splitPEMPrecheck, p *Pipeline) ([]byte, []Finding) {
	masked, runtimeFindings := p.maskRuntimeSecrets(string(clean))
	text, restore := guardPEMProseMentions([]byte(masked), pre)
	res := p.scanWholeValueSecrets(text)
	if len(runtimeFindings) == 0 && len(res.Findings) == 0 {
		return clean, nil
	}
	if res.Sanitized == "" {
		// The whole-value scan rewrote nothing; the bytes to write back are
		// the guarded text the runtime pass already masked.
		res.Sanitized = text
	}
	if restore != nil {
		// The guarded markers are written back before the sanitized text is
		// validated or returned, so no sentinel reaches the output.
		res.Sanitized = restore(res.Sanitized)
	}
	findings := append(runtimeFindings, res.Findings...)
	for _, finding := range findings {
		// A private-key block that survives the leaf walk spans JSON framing,
		// so it cannot be masked in place without breaking the document.
		if finding.Name == "private_key" {
			return []byte(failClosedSplitPEMJSON), findings
		}
	}
	if res.Sanitized == "" || !json.Valid([]byte(res.Sanitized)) {
		return []byte(failClosedInvalidJSON), findings
	}
	return []byte(res.Sanitized), findings
}

// guardPEMProseMentions holds the markers of a prose-mentioned private-key
// block out of the whole-value scan run over clean — the rebuilt form of the
// document pre was computed from, or that document's original bytes — and
// returns the function that writes the markers back into the scan's output.
// The walk can mask the prose that earned a mention its exemption (a mention
// under a sensitive-named key becomes a placeholder), so the scan over the
// rebuilt bytes would otherwise match the mention's markers and fail the
// document closed for content that holds no key (review finding on #10082).
//
// A mention is identified by the leaf range its match covers. The walk
// rewrites leaf values but never adds, removes or reorders a member, so the
// rebuilt document's string tokens correspond to the pre-walk view's leaves
// one for one, and a match covering the same leaves as a prose-classified
// view match is that mention reshaped by masking. A match covering any other
// range — the walk masked an END marker, so the rebuilt match pairs a
// mention's BEGIN with a later END and spans leaves no view match was judged
// on — is left in for the scan to fail closed, which is what keeps key
// material sitting between two mentions from riding an exemption. The leaf
// count guards the correspondence itself (splitPEMPrecheck.leaves).
//
// Guarding replaces only the match's leading -----BEGIN with a sentinel the
// private-key pattern cannot match, so every other byte of the mention stays
// available to the scan: a registered runtime value that spans framing inside
// the mention is still masked, and the marker is written back afterwards.
// clean is returned unchanged with a nil restore when there is nothing to
// guard.
func guardPEMProseMentions(clean []byte, pre splitPEMPrecheck) (string, func(string) string) {
	text := string(clean)
	if len(pre.proseSpans) == 0 || !strings.Contains(text, pemBeginLiteral) {
		return text, nil
	}
	spans := encodedLeafSpans(clean)
	if len(spans) != pre.leaves {
		return text, nil
	}
	var (
		guarded  strings.Builder
		restores []string
		cursor   int
	)
	for _, match := range splitPEMBlockRe.FindAllStringIndex(text, -1) {
		first, last := matchLeafRange(match, spans)
		if !pre.proseSpans[[2]int{first, last}] {
			continue
		}
		sentinel := fmt.Sprintf("\x00pem mention %d\x00", len(restores)/2)
		guarded.WriteString(text[cursor:match[0]])
		guarded.WriteString(sentinel)
		restores = append(restores, sentinel, text[match[0]:match[0]+len(pemBeginLiteral)])
		cursor = match[0] + len(pemBeginLiteral)
	}
	if len(restores) == 0 {
		return text, nil
	}
	guarded.WriteString(text[cursor:])
	return guarded.String(), func(s string) string {
		for i := 0; i < len(restores); i += 2 {
			s = strings.ReplaceAll(s, restores[i], restores[i+1])
		}
		return s
	}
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
	//
	// The scan runs on the rebuilt stream as encoded, which is deliberate: a
	// value pattern over decoded records already ran in the per-record pass. Two
	// gaps follow from that, and both belong to #10084's decoded, pre-rewrite
	// view of the whole stream, which also builds the cross-member case:
	//
	//   - a private-key marker written as a JSON escape (\u002d----BEGIN) in one
	//     record and its END marker in another is not a literal -----BEGIN here,
	//     so the block is not joined;
	//   - a marker under a sensitive-named key is masked by its own record's
	//     pass before this scan runs, so the stream never sees a BEGIN marker to
	//     join to a later record's body.
	//
	// Closing either needs a decoded, normalized view of the original stream,
	// built before any record is rewritten.
	stream := p.scanWholeValueSecrets(string(rebuilt))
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
// copied through unchanged, duplicates included.
//
// The per-record pass has already handled every match a single record could
// account for, so a remaining match spans a record boundary. Localization aligns
// the original records with the redacted stream and treats the records it cannot
// pair up as affected, so two disjoint cross-record matches lose only the records
// they actually cover — the clean records between them survive, duplicates
// included.
//
// Alignment is anchored on the longest run of records that the redacted stream
// still carries verbatim, not on the first one: a later untouched copy of a
// record must not stand in for the copy a match covered, and the run that follows
// the true break is the longer one. Among runs of the same length the anchor
// must explain every redacted record on the side it carves away — a replacement
// only merges records, so a surplus of redacted records on one side means the
// pairing stole a copy a clean record needed — and the later original record
// wins what remains, so a covered record is not paired with a clean duplicate
// further down the stream (see nextAnchor). Records aligned by such a run are
// proven untouched, because their bytes survive in order in the redacted
// stream.
func failClosedRecordSpans(stream []byte, spans []recordSpan, scan ScanResult) []byte {
	sanitized := []byte(scan.Sanitized)
	if bytes.Equal(stream, sanitized) {
		// The scan reported a finding without changing a byte, so no record can
		// be shown to be affected and none can be replaced without discarding
		// content the scan itself kept.
		return stream
	}

	original := make([]string, len(spans))
	for i, span := range spans {
		original[i] = string(stream[span.start:span.end])
	}
	affected := affectedRecords(original, jsonlRecords(sanitized))

	var out bytes.Buffer
	cursor := 0
	for i, span := range spans {
		out.Write(stream[cursor:span.start])
		if affected[i] {
			out.WriteString(failClosedCrossRecordJSON)
		} else {
			out.WriteString(original[i])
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
// size of the streams: the budget covers the whole alignment, not one
// resynchronization, so a fixed budget was spent by roughly the four-hundredth
// distinct record and every clean record after it was replaced — the front
// pairing and the first candidate of a resynchronization legitimately cost
// about one comparison per record, and a factor of four leaves room for a few
// resynchronizations each with an early best anchor. Running out is still
// answered conservatively — the best anchor already measured is used, and a
// resynchronization that has measured none treats the remaining records as
// affected — because a replaced record only loses content while a kept one can
// leak the bytes a match covered (review finding on #10082).
const anchorSearchBudgetFactor = 4

// nextAnchor returns the longest run of consecutive records that survives
// verbatim in both streams inside the given ranges. On a tie it prefers the
// anchor that leaves no redacted record unexplained in the suffix, then the
// one whose prefix absorbs the fewest originals, and only then the later
// original record.
//
// The surplus check comes first because a tied anchor can steal a copy that a
// clean record between two breaks needs. When two disjoint cross-record
// matches each collapse a pair of records and the clean record between them
// has a duplicate after the second break — [a0,a1,A,b0,b1,A] redacted to
// [X,A,Y,A] — the later duplicate also matches the early copy, and anchoring
// it there carves a prefix whose redacted window holds only the first marker:
// the clean record and both records of the second match are written off, and
// the markers the suffix cannot explain are the tell. Anchoring on the
// original whose suffix explains every redacted record keeps the clean record
// and loses only the records the matches cover (review finding on #10082).
//
// Two window checks qualify the candidates themselves, because either failure
// means the alignment could not have happened: a replacement only merges
// records, and both sides keep their order. A prefix holding more redacted
// records than originals has records no merge can account for; a suffix still
// holding originals with no redacted record left has originals with neither a
// copy nor a merge product to descend from — their product would land in the
// suffix, not in the anchor the candidate consumed. The latter is what pairs a
// clean duplicate with a later copy that a still later original needs, as in
// [A,B,A,A,B] redacted to [X,A,X] (review finding on #10082).
//
// Among the candidates that pass, the merged-count tie-break prefers the
// prefix that absorbed the fewest originals: when a clean duplicate and a
// covered duplicate tie on run and surplus — the earlier pairs the clean
// record with its copy and shrinks the second match's pair, the later merges
// the clean record into the first match while the covered record's copy is
// kept — the prefix that absorbed less is the alignment that wrote off nothing
// it should not. Only after run, surplus and merged-count all tie does the
// later original win, because when a cross-record match covers one of several
// identical records, the copy the redacted stream still carries is the one
// after the break: pairing it with an earlier copy would keep the record the
// match covered and replace the clean later one (#10082).
//
// When the budget runs out mid-search, the best anchor already measured is
// returned rather than discarded: a fully walked run is a valid anchor
// whichever candidates were left unexamined, and dropping it made a
// single-match stream of a few hundred distinct records lose every clean
// record, because the remaining candidates could not have been examined
// either (review finding on #10082).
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
		// A numeric member value under a sensitive key is a credential too,
		// and no value pattern can match a bare number, so the key rule the
		// string leaf follows applies here as well: `{"password": 123456789012}`
		// otherwise passed through unchanged, where the quoted form is masked
		// (review finding on #10082). The author exemption cannot apply — a
		// number never matches an agent path — and the minimum-length gate is
		// the same one the string leaf honors: a four-digit PIN is too short
		// for a key name to say anything about, the same way a 7-byte string
		// is.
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
	res := p.scanJSONLeaf(key)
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
	res := p.scanJSONLeaf(value)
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
