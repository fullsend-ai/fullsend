package security

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// Runtime secrets are exact credential values the runner learned during
// this process — an access token it exchanged, for example — that no
// prefix or structural pattern can be trusted to match (the OpenAI WIF
// token is contractually opaque, #6689). Scan masks them before any
// pattern runs. Values shorter than minRuntimeSecretLen are ignored so a
// trivial string can never blank out ordinary output.
const minRuntimeSecretLen = 8

// minJSONFieldLen is the shortest value masked as a json_field. It is counted in
// runes, matching the {8,} quantifier the json_field value used before the
// pattern was widened to span escaped quotes inside a JSON string. The other
// structural patterns enforce their own minimum in the pattern itself.
const minJSONFieldLen = 8

var (
	runtimeSecretsMu sync.RWMutex
	runtimeSecrets   []string
)

// RegisterRuntimeSecret adds an exact value to the process-wide redaction
// set and reports whether it is now registered. Registering the same value
// twice is a no-op; a value below the minimum length is refused (false) so
// the caller can decide not to use a credential it cannot redact.
func RegisterRuntimeSecret(value string) bool {
	if len(value) < minRuntimeSecretLen {
		return false
	}
	runtimeSecretsMu.Lock()
	defer runtimeSecretsMu.Unlock()
	for _, v := range runtimeSecrets {
		if v == value {
			return true
		}
	}
	runtimeSecrets = append(runtimeSecrets, value)
	return true
}

// runtimeSecretSnapshot returns the registered values, longest first, so
// a value that is a substring of another never breaks the longer match.
func runtimeSecretSnapshot() []string {
	runtimeSecretsMu.RLock()
	snapshot := append([]string(nil), runtimeSecrets...)
	runtimeSecretsMu.RUnlock()
	slices.SortStableFunc(snapshot, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return snapshot
}

// RuntimeSecrets returns the registered runtime secrets, longest first,
// for callers that combine them with their own literals in one
// longest-first pass.
func RuntimeSecrets() []string { return runtimeSecretSnapshot() }

// resetRuntimeSecrets clears the registry; tests only.
//
// The registry is process-wide. Tests register values through
// registerTestRuntimeSecrets, which starts from an empty registry and restores
// it with t.Cleanup, so no registration leaks across tests; that helper is also
// why the package must not call t.Parallel in a test that touches this state.
func resetRuntimeSecrets() {
	runtimeSecretsMu.Lock()
	defer runtimeSecretsMu.Unlock()
	runtimeSecrets = nil
}

// SecretRedactor scans text for API keys, tokens, credentials, and
// sensitive patterns, replacing them with masked versions. Adapted from
// Hermes Agent's agent/redact.py.
type SecretRedactor struct {
	prefixPatterns     []secretPattern
	structuralPatterns []secretPattern
}

type secretPattern struct {
	name  string
	regex *regexp.Regexp
}

// NewSecretRedactor creates a redactor with the default pattern set.
func NewSecretRedactor() *SecretRedactor {
	return &SecretRedactor{
		prefixPatterns:     defaultPrefixPatterns(),
		structuralPatterns: defaultStructuralPatterns(),
	}
}

func (s *SecretRedactor) Name() string { return "secret_redactor" }

func (s *SecretRedactor) Scan(text string) ScanResult {
	return s.scan(text, textScan)
}

func (s *SecretRedactor) scanJSONLeaf(text string) ScanResult {
	return s.scan(text, jsonLeafScan)
}

// maskRuntimeSecrets replaces every registered runtime value in text with the
// whole-value mask and reports the findings. It is the runtime pass scan runs
// before any pattern, split out so a caller that must not run the patterns —
// the JSON backstop, over bytes a leaf scan has already redacted — can apply
// exactly the masking the redactor would, against the bytes the caller
// chooses: a caller that edits the bytes first, such as the prose-mention
// guard replacing a mentioned marker, would otherwise blind its own runtime
// pass to any registered value crossing the edited bytes (review finding on
// #10082).
func (s *SecretRedactor) maskRuntimeSecrets(text string) (string, []Finding) {
	var (
		current  = text
		findings []Finding
	)
	// Exact runtime values first: they are the highest-confidence match
	// and must not be partially consumed by a looser pattern. No prefix is
	// informative for an opaque value, so mask it whole.
	const masked = "***"
	for _, secret := range runtimeSecretSnapshot() {
		if !strings.Contains(current, secret) {
			continue
		}
		findings = append(findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "runtime_secret",
			Severity: "critical",
			Detail:   "Redacted runtime_secret -> " + masked,
		})
		current = strings.ReplaceAll(current, secret, masked)
	}
	return current, findings
}

// scanWholeValueSecrets masks only the secrets whose match is the entire value:
// registered runtime values and private-key blocks. It is meant for bytes a leaf
// scan has already redacted, where a pattern match can be a redaction
// placeholder plus JSON escape characters rather than a new secret (#5705).
func (s *SecretRedactor) scanWholeValueSecrets(text string) ScanResult {
	return s.scan(text, jsonWholeValueScan)
}

type redactorScanMode uint8

const (
	textScan redactorScanMode = iota
	jsonLeafScan
	jsonWholeValueScan
)

// scan runs the pattern set. Only structured sanitization applies the PEM
// prose exemption; ordinary text scans mask any matched private-key block.
func (s *SecretRedactor) scan(text string, mode redactorScanMode) ScanResult {
	wholeValueOnly := mode == jsonWholeValueScan
	// Choose on the incoming bytes, not on bytes rewritten by earlier masks.
	boundSingleQuotes := !wholeValueOnly && strings.ContainsRune(text, '\'') && json.Valid([]byte(text))
	result := ScanResult{Safe: true, Sanitized: text}
	// Exact runtime values first: they are the highest-confidence match and
	// must not be partially consumed by a looser pattern. The pass is
	// maskRuntimeSecrets, shared with the callers that mask the bytes
	// themselves before running any pattern.
	current, runtimeFindings := s.maskRuntimeSecrets(text)
	if len(runtimeFindings) > 0 {
		result.Findings = append(result.Findings, runtimeFindings...)
		result.Safe = false
	}

	// Prefix-based patterns (full match is the secret).
	// Use ReplaceAll to catch duplicate occurrences of the same secret.
	if !wholeValueOnly {
		for _, p := range s.prefixPatterns {
			// Deduplicate matches so we report each unique secret once.
			seen := map[string]bool{}
			matches := p.regex.FindAllString(current, -1)
			for _, match := range matches {
				if seen[match] {
					continue
				}
				seen[match] = true
				masked := mask(match)
				result.Findings = append(result.Findings, Finding{
					Scanner:  "secret_redactor",
					Name:     p.name,
					Severity: "critical",
					Detail:   fmt.Sprintf("Redacted %s (%d chars) -> %s", p.name, len(match), masked),
				})
				current = strings.ReplaceAll(current, match, masked)
				result.Safe = false
			}
		}
	}

	// Structural patterns (capture group is the secret). Only the private-key
	// block is safe to match in whole-value mode: every other pattern captures a
	// value out of surrounding text, so a match on bytes that already carry a
	// redaction placeholder can be that placeholder rather than a secret.
	for _, p := range s.structuralPatterns {
		if wholeValueOnly && p.name != "private_key" {
			continue
		}
		// Private key: replace full match (no capture group needed).
		if p.name == "private_key" {
			matches := p.regex.FindAllString(current, -1)
			for _, match := range matches {
				// A lazy block can bracket two ordinary mentions of the markers
				// rather than a key: review prose, or two findings that each
				// quote one marker. Masking that replaces legitimate text with
				// "[REDACTED PRIVATE KEY]", and in the JSON walk it fails a
				// document closed for content that holds no secret, so a prose
				// mention is left alone (review finding on #10082).
				if mode != textScan && pemBlockIsProse(match) {
					continue
				}
				result.Findings = append(result.Findings, Finding{
					Scanner:  "secret_redactor",
					Name:     p.name,
					Severity: "critical",
					Detail:   "Private key block detected and redacted",
				})
				current = strings.ReplaceAll(current, match, "[REDACTED PRIVATE KEY]")
				result.Safe = false
			}
			continue
		}

		// Other structural patterns: process matches in reverse order so
		// byte offsets remain valid as we replace substrings.
		pattern := p.regex
		if p.name == "json_field" && boundSingleQuotes {
			pattern = jsonFieldInJSONRe
		}
		locs := pattern.FindAllStringSubmatchIndex(current, -1)
		var trimmedEligible map[int]bool
		if p.name == "json_field" {
			// A json_field value branch can close on the next field's opening
			// quote, and FindAll cannot then report that field; the chain
			// re-finds it (review finding on #10082).
			locs, trimmedEligible = chainJSONFieldMatches(current, pattern, locs)
		}
		for i := len(locs) - 1; i >= 0; i-- {
			loc := locs[i]
			// Use last non-negative capture group as the secret value.
			start, end, ok := lastCapture(loc)
			if !ok {
				continue
			}
			// A double-quoted value that ends in a backslash is ambiguous: the
			// bounded branch the pattern returns first reads the \" as a literal
			// backslash before the closing quote, while the escape-reading branch
			// reads it as an escaped quote inside the value. Prefer the reading
			// that ends the string at a JSON value boundary, so a credential that
			// carries an escaped quote stays masked whole (#10082).
			if p.name == "json_field" {
				if escapeStart, escapeEnd, ok := resolveJSONFieldDoubleQuote(current, loc[0], start, end); ok {
					start, end = escapeStart, escapeEnd
				}
			}

			secret := current[start:end]
			if p.name == "json_field" && isExemptJSONField(current, loc[0], loc[1], secret) {
				continue
			}
			// If the matched secret ends with a backslash and is immediately
			// followed by a quote delimiter, the trailing backslash was escaping
			// that delimiter (e.g. \" in JSON or code strings). Preserve the
			// escape by excluding the backslash from the redacted secret span.
			// json_field spans escaped quotes in its own value pattern, so its
			// capture already ends at the delimiter it belongs to.
			if p.name != "json_field" && end < len(current) && (current[end] == '"' || current[end] == '\'') {
				numBackslashes := 0
				for k := len(secret) - 1; k >= 0 && secret[k] == '\\'; k-- {
					numBackslashes++
				}
				if numBackslashes%2 == 1 {
					secret = secret[:len(secret)-1]
					end--
				}
			}
			if len(secret) == 0 {
				continue
			}
			// A captured value is always masked, even when it already looks
			// like a mask. The shape of a placeholder (4 characters and "...",
			// or "***") is also the shape of a real short secret:
			// db_connection_password accepts a value of 4 characters or more,
			// so skipping every 7-byte capture that ends in "..." left a real
			// password such as postgres://u:abcd...@host in the output. Callers
			// that rescan bytes an earlier pass already redacted use
			// scanWholeValueSecrets, which runs no value pattern, so they never
			// reach this loop; a full Scan over redacted text can therefore
			// only be re-masking a placeholder into "***", never a secret into
			// itself.
			//
			// Only json_field needs the length gate here: its value pattern
			// matches any length, while env_assignment, auth_header and
			// db_connection_password enforce their own minimum in the pattern.
			// The gate counts runes, and for a capture trimmed to the uncovered
			// suffix of a chained capture it is skipped when the capture was
			// eligible whole: the trim shortens the span, and re-running the
			// gate on the suffix left the tail of an eligible secret in clear
			// text (review finding on #10082).
			if p.name == "json_field" && !trimmedEligible[i] && utf8.RuneCountInString(secret) < minJSONFieldLen {
				continue
			}
			masked := mask(secret)
			result.Findings = append(result.Findings, Finding{
				Scanner:  "secret_redactor",
				Name:     p.name,
				Severity: "high",
				Detail:   fmt.Sprintf("Redacted %s (%d chars) -> %s", p.name, len(secret), masked),
			})
			current = current[:start] + masked + current[end:]
			result.Safe = false
		}
	}

	if current != text {
		result.Sanitized = current
	} else {
		result.Sanitized = ""
	}

	return result
}

// authorPathValue matches the author values the json_field rule leaves
// unmasked: an absolute path of at least 10 bytes made only of letters,
// digits, '_', '.', '/' and '-'. Such a value has no quote, colon,
// whitespace, backslash or '@', and mask would keep its first four bytes,
// so the patterns that run after json_field match the same text whether
// the value is kept or masked. Codex agent paths (/root, /morpheus, or
// /root/ plus /-separated names of [a-z0-9_]) of 10 or more bytes qualify;
// 8- and 9-byte paths such as /root/qa stay masked, as before #9944.
var authorPathValue = regexp.MustCompile(`^/[A-Za-z0-9_./-]{9,}$`)

// sensitiveKeyAlternation lists the words that mark an object key as sensitive.
// It is the single source of truth for both passes that key off member names:
// the json_field pattern here and sensitiveJSONKeyRe in the structural JSON
// walk. Keeping one list matters because the two passes must agree about which
// keys count as sensitive — the walk masks a value under a sensitive name even
// when no secret pattern matches it, so a word added to one list and not the
// other would leave the text scan and the structural scan masking different
// members (review finding on #10082).
const sensitiveKeyAlternation = `key|token|secret|password|credential|auth`

// jsonFieldKeyPrefix matches the quoted key of a JSON or YAML field whose name
// marks its value as sensitive, through the separating colon. json_field and
// jsonFieldEscapeReadingRe share it so they cannot drift: the escape reading can
// only be compared with the full pattern if both start at the same byte. The
// alternation is interpolated non-capturing: the pattern's capture groups index
// the secret value, so a capturing group here would shift them.
const jsonFieldDoubleQuotedKey = `"[^"]*(?:` + sensitiveKeyAlternation + `)[^"]*"`
const jsonFieldKeyPrefix = `(?:` + jsonFieldDoubleQuotedKey + `|'[^']*(?:` + sensitiveKeyAlternation + `)[^']*')\s*:\s*`

// jsonFieldEscapeReadingValue is the double-quoted value branch that reads
// backslash escapes, capturing the value between the quotes. The full pattern
// uses it as its second branch and jsonFieldEscapeReadingRe is built from it, so
// resolveJSONFieldDoubleQuote compares like with like.
const jsonFieldEscapeReadingValue = `"((?:\\[\s\S]|[^"\\\r\n])*)"`

// The json_field value branches are listed in match-priority order. The comment
// in defaultStructuralPatterns explains why the bounded branches come first.
//
// The bounded branches below end in `\r?$` and depend on the (?m) flag that
// defaultStructuralPatterns prepends when it compiles every structural pattern:
// with it, $ matches at each line end, so `\r?$` accepts an LF or a CRLF line
// end; without it, $ matches only at end of text and those branches would match
// nothing mid-document. If this pattern is ever compiled somewhere without the
// (?m) prefix, re-check every `$` here. The boundary-free last-resort branches
// (the trailing-backslash branch and the final single-line branch) are what mask
// a value followed by prose rather than a field or line end, so they are not
// redundant with the bounded branches.
//
// The single-line fallback — the last branch — ends at the value's own closing
// quote and never consumes the text after it. Consuming that text would make the
// match non-overlapping over the later sensitive field it swallowed, so a line
// such as `"password": "abcdefghij" said "token": "secret0"` would mask the first
// value and return the second in clear text, on the text path every existing
// Pipeline.Scan caller uses (#10082). The closing quote itself can still be the
// next field's opening quote on an unbalanced line, which the pattern cannot
// express without a lookahead; scan closes that gap by chaining a re-run of the
// pattern from the closing quote (chainJSONFieldMatches).
const jsonFieldFirstBranches = `"([^"\r\n]*\\)"[ \t]*(?:,|\}|\]|\r?$)|` +
	jsonFieldEscapeReadingValue + `[ \t]*(?:,|\}|\]|\r?$)|`

const jsonFieldSingleQuotedBranches = `'((?:''|[^'\r\n])*\\)'[ \t]*(?:,|\}|\]|\r?$)|` +
	`'((?:''|\\\r?\n|\\.|[^'\r\n\\])*[^'\r\n\\])'[ \t]*(?:,|\}|\]|\r?$)|` +
	`'([^']{8,})'|`

// jsonFieldNewline accepts one line end in the two multiline branches, as an
// LF, a CR or a CRLF pair: their value classes exclude both line-end bytes, so
// a single [\r\n] cannot take a CRLF pair and CRLF text — Windows-style files
// and logs — fell through every multiline branch on values the base masked
// (review finding on #10082, regression vs the merge base). The two branches'
// line-end tails take the same optional CR the bounded branches do, so a CRLF
// line end ends a fold too.
const jsonFieldNewline = `(?:\r\n|[\r\n])`

const jsonFieldLastBranches = `"((?:\\[\s\S]|[^"\\])*)"[ \t]*(?:,|\}|\]|\r?$)|` +
	`"((?:\\[\s\S]|[^"\\])*` + jsonFieldNewline + `(?:\\[\s\S]|[^"\\])*)"[^\r\n"]*\r?$|` +
	`"([^"\r\n]*\\)"|` +
	`"((?:\\[\s\S]|[^"\\\r\n])*` + jsonFieldNewline + `(?:\\[\s\S]|[^\\\r\n])*)"[^\r\n]*\r?$|` +
	`"((?:\\[\s\S]|[^"\\\r\n])*)"`

const jsonFieldPattern = `(?i)` + jsonFieldKeyPrefix + `(?:` + jsonFieldFirstBranches +
	jsonFieldSingleQuotedBranches + jsonFieldLastBranches + `)`

// In serialized JSON, both apostrophe-delimited keys and values must stay
// within one JSON string. Read escaped quotes as units; an unescaped double
// quote ends the string, even when the embedded value has no closing apostrophe.
const jsonFieldInJSONStringChar = `(?:\\.|[^'"\\\r\n])`
const jsonFieldInJSONKeyPrefix = `(?:` + jsonFieldDoubleQuotedKey + `|'` + jsonFieldInJSONStringChar +
	`*(?:` + sensitiveKeyAlternation + `)` + jsonFieldInJSONStringChar + `*')\s*:\s*`
const jsonFieldInJSONSingleQuotedBranch = `'((?:''|` + jsonFieldInJSONStringChar + `)*)(?:'|")|`

var jsonFieldInJSONRe = regexp.MustCompile(`(?im)` + jsonFieldInJSONKeyPrefix + `(?:` + jsonFieldFirstBranches +
	jsonFieldInJSONSingleQuotedBranch + jsonFieldLastBranches + `)`)

// jsonFieldEscapeReadingRe is the json_field pattern restricted to the
// escape-reading double-quoted value branch. scan runs it against the same
// match start to compare the escape reading with the bounded reading the full
// pattern returns first; see resolveJSONFieldDoubleQuote.
//
// It is anchored with \A because the resolver only accepts a match at offset 0:
// an unanchored pattern would keep scanning the whole remainder of the input
// whenever the match start begins a value the escape reading does not apply to,
// which is quadratic over the number of json_field matches (#10082).
var jsonFieldEscapeReadingRe = regexp.MustCompile(`(?i)\A` + jsonFieldKeyPrefix + jsonFieldEscapeReadingValue)

// jsonValueBoundaryRe matches the text that may follow a complete JSON string
// value: a member or element separator, a closing bracket, or the end of the
// physical line.
//
// It runs against the remainder of the text after the escape reading's closing
// quote, so it is anchored with \A: a (?m)^ would also accept a boundary on any
// later line, letting the escape reading win whenever unrelated text further
// down the input starts with }, ] or a blank line, and swallow the separator
// that follows the value (#10082).
var jsonValueBoundaryRe = regexp.MustCompile(`\A[ \t]*(?:,|\}|\]|\r?\n|\z)`)

// resolveJSONFieldDoubleQuote picks between the two readings of a
// double-quoted json_field value that ends in a backslash. The pattern returns
// the bounded reading first, because in raw text — a log line or a YAML flow
// mapping — "api_key": "secret\", "password": "..." means the backslash is
// literal and the value ends at that quote; taking the \" as an escape there
// would run on to the next field's opening quote and swallow the separator.
// The same bytes inside valid JSON mean the opposite: a \" can only be an
// escaped quote, so a value such as {"password":"ab\",cd"} keeps going to the
// later quote, and stopping at the first one would mask a fragment and leave
// the rest of the credential in an invalid document (#10082).
//
// The two readings are told apart by where they end. An escape reading that
// closes the string at a JSON value boundary (a separator, a bracket or the
// line end) is a well-formed string, so it wins when it covers more than the
// bounded reading. When it ends anywhere else — before the next field's key,
// for example — it ran past the real end of the value and the bounded reading
// stands. The returned span is the value to mask.
func resolveJSONFieldDoubleQuote(text string, matchStart, valueStart, valueEnd int) (int, int, bool) {
	if matchStart < 0 || matchStart >= len(text) {
		return 0, 0, false
	}
	loc := jsonFieldEscapeReadingRe.FindStringSubmatchIndex(text[matchStart:])
	if loc == nil || loc[0] != 0 || loc[2] < 0 {
		return 0, 0, false
	}
	start, end := matchStart+loc[2], matchStart+loc[3]
	if start != valueStart || end <= valueEnd {
		return 0, 0, false
	}
	if !jsonValueBoundaryRe.MatchString(text[matchStart+loc[1]:]) {
		return 0, 0, false
	}
	return start, end, true
}

// lastCaptureIndex returns the index of the last participating capture group
// in loc, or -1 when loc has no capture group or none of them participated.
func lastCaptureIndex(loc []int) int {
	nGroups := len(loc)/2 - 1
	for g := nGroups; g >= 1; g-- {
		if loc[g*2] >= 0 && loc[g*2+1] >= 0 {
			return g
		}
	}
	return -1
}

// lastCapture returns the bounds of the last participating capture group in
// loc, which is the group scan masks as the secret value.
// FindAllStringSubmatchIndex returns pairs: [full_start, full_end,
// group1_start, group1_end, ...]. ok is false when loc has no capture group
// or none of them participated.
func lastCapture(loc []int) (int, int, bool) {
	if g := lastCaptureIndex(loc); g >= 0 {
		return loc[g*2], loc[g*2+1], true
	}
	return 0, 0, false
}

// chainEntry is one json_field match in the masked set chainJSONFieldMatches
// builds: the loc scan splices, and whether the minimum-length gate is already
// decided for that span (a span trimmed or emitted from an eligible capture is
// masked whatever its remaining length).
type chainEntry struct {
	loc      []int
	skipGate bool
}

// chainOutcome says what dropSupersededLocs did with the locs entries that
// overlap the appended match, and what the chain loop does next: whether it
// keeps stepping from the appended match's closing quote, stops on a match the
// caller must still append, or stops having resolved everything that
// overlapped.
type chainOutcome int

const (
	// chainContinue reports that every overlapping original was superseded or
	// absorbed and none of the absorbed captures reached past the chained
	// capture's end, so the chain may keep stepping from the chained match's
	// closing quote.
	chainContinue chainOutcome = iota
	// chainKeep reports that the loop stopped on an original the caller must
	// append, its capture held disjoint from the chained capture — possibly
	// trimmed to the uncovered suffix of one.
	chainKeep
	// chainSettled reports that every overlapping original was resolved, but
	// an absorbed capture reached past the chained capture's end, so the chain
	// must not step from the chained value's closing quote again: a match
	// found there could overlap a span the absorbed capture emitted.
	chainSettled
)

// chainJSONFieldMatches returns locs plus the json_field matches that
// FindAllStringSubmatchIndex cannot report on an unbalanced line. The
// last-resort value branches close on the next quote whatever that quote
// opens, so for `"password": "abcdefghij "token": "…"` the password match
// consumes the token field's opening quote as its own closing quote. FindAll
// does not overlap, so the token key began inside an earlier match, its field
// could never match again, and its value went out in clear text — the same
// leak the bounded branches close for trailing-backslash values, on the shapes
// they cannot cover (review finding on #10082).
//
// RE2 has no lookahead, so the swallowed field cannot be kept out of the
// pattern without also keeping out the values whose closing quote is followed
// by prose, which is the reason the last-resort branches carry no boundary.
// Instead the chain re-runs the pattern from each match's last byte when that
// byte is a quote: a match starting exactly there is the field the quote
// opened, and it is appended to the result. A match found any later is one
// FindAll already reported, so nothing is added twice. Chaining repeats from
// each appended match's own closing quote, and every appended match ends past
// the one before it, so the chain always terminates.
//
// The chain also stops — or declines to start — at an entry whose closing
// quote sits before the end of a span already appended: a match found from
// there could overlap that span, and scan replaces spans back to front at
// offsets an earlier splice has already shifted. The maxEnd check keeps that
// rule: for an entry appended in order the check cannot fire, but an original
// kept behind an appended match — a nested capture lying wholly before the
// appended capture (review finding on #10082) — is appended after it and
// chains nowhere, which loses nothing: any field the kept match's closing
// quote opened lies inside the appended match's key span, and its value is
// covered by the appended capture's own mask.
//
// An original match can begin inside an appended match's span: a nested
// quoted field a value carries, or a later field whose key the value's text
// spells out. dropSupersededLocs drops the ones the appended match supersedes,
// absorbs the ones whose capture crosses the appended capture from the left by
// emitting their uncovered spans, and stops at one that is kept.
//
// The result is normalized before it is returned: scan splices back to front,
// so the entries are sorted by the span each one will mask, and no two spans
// may overlap — an original kept after the match that superseded part of it,
// or a span emitted from a capture crossing the appended capture's start,
// arrives out of order otherwise, and the back-to-front replacement then
// splices at stale offsets: a panic on one shape, a wrong-range mask on
// another (review finding on #10082). Keying the gate flags by index happens
// after the sort, so the flags cannot drift from their entries.
//
// The second return value records, by index in the returned slice, the entries
// whose span was trimmed or emitted from the uncovered portion of a capture
// that was eligible for scan's minimum-length gate whole, so scan does not
// re-run the gate on the fragment: a short tail of an eligible capture is
// still part of a secret the pattern captured, and gating the tail left it in
// clear text (review finding on #10082). It is nil when nothing was trimmed.
func chainJSONFieldMatches(text string, re *regexp.Regexp, locs [][]int) ([][]int, map[int]bool) {
	var (
		expanded        []chainEntry
		spans           []chainEntry
		i               int
		changed         bool
		maxEnd          int
		pendingEligible bool
	)
	// appendEntry tracks maxEnd, the end of the furthest span appended so far.
	appendEntry := func(e chainEntry) {
		if end := maskSpanEnd(e.loc); end > maxEnd {
			maxEnd = end
		}
		expanded = append(expanded, e)
	}
	trimmedEligible := make(map[int]bool)
	for i < len(locs) {
		loc := locs[i]
		i++
		appendEntry(chainEntry{loc: loc, skipGate: pendingEligible})
		pendingEligible = false
		chainFrom := loc
		for {
			quote := chainFrom[1] - 1
			if quote < 0 || quote >= len(text) || quote < maxEnd || (text[quote] != '"' && text[quote] != '\'') {
				break
			}
			// The pattern carries no ^, and its $ anchors match at the end of
			// a tail just as at the end of the whole text, so slicing cannot
			// change which matches exist.
			follow := re.FindStringSubmatchIndex(text[quote:])
			if follow == nil || follow[0] != 0 {
				break
			}
			chained := shiftSubmatch(follow, quote)
			appendEntry(chainEntry{loc: chained})
			changed = true
			outcome, eligibleForKept, coveredEligible := dropSupersededLocs(text, locs, &i, chained, &spans)
			if coveredEligible {
				// The just-appended chained entry shares bytes with an
				// eligible capture this round covered or absorbed.
				expanded[len(expanded)-1].skipGate = true
			}
			if outcome != chainContinue {
				// Stepping past an absorbed capture could re-overlap one of
				// the spans it emitted, and stepping past a kept one could
				// append a match overlapping it, so the chain stops either
				// way. The entry the outer loop appends next inherits the
				// gate decision a trim made on the original capture.
				if outcome == chainKeep {
					pendingEligible = eligibleForKept
				}
				break
			}
			chainFrom = chained
		}
		// A below-minimum json_field match is skipped unmasked by scan's gate,
		// but its closing quote still consumed the next field's opening quote
		// from FindAll's view. The chain above restarts from the closing quote
		// and finds no key there for the shape a short value that is itself a
		// key word produces — `"auth": "token": "…"`: the field the short
		// value spells out begins at the value's own opening quote, and with
		// the {8,} minimum still carried in the pattern the engine used to
		// reserve that match. Re-run the pattern from that quote too, so the
		// swallowed field is found whatever the first value's length (review
		// finding on #10082, regression vs the merge base). The re-found
		// capture always begins past the original match's end — it is the
		// next field's value — and appends only when it clears every span
		// already taken, so the splices stay disjoint.
		if start, end, ok := lastCapture(loc); ok &&
			utf8.RuneCountInString(text[start:end]) < minJSONFieldLen &&
			start > 0 && (text[start-1] == '"' || text[start-1] == '\'') {
			// The pattern carries no ^ (see above), so the slice matches
			// exactly what the full text would from this quote.
			if follow := re.FindStringSubmatchIndex(text[start-1:]); follow != nil && follow[0] == 0 {
				chained := shiftSubmatch(follow, start-1)
				if ccs, _, cok := lastCapture(chained); cok && ccs >= maxEnd {
					appendEntry(chainEntry{loc: chained})
					changed = true
					_, _, coveredEligible := dropSupersededLocs(text, locs, &i, chained, &spans)
					if coveredEligible {
						expanded[len(expanded)-1].skipGate = true
					}
					chainFrom = chained
					for {
						quote := chainFrom[1] - 1
						if quote < 0 || quote >= len(text) || quote < maxEnd ||
							(text[quote] != '"' && text[quote] != '\'') {
							break
						}
						follow2 := re.FindStringSubmatchIndex(text[quote:])
						if follow2 == nil || follow2[0] != 0 {
							break
						}
						chained2 := shiftSubmatch(follow2, quote)
						appendEntry(chainEntry{loc: chained2})
						changed = true
						outcome, eligibleForKept, coveredEligible := dropSupersededLocs(text, locs, &i, chained2, &spans)
						if coveredEligible {
							expanded[len(expanded)-1].skipGate = true
						}
						if outcome != chainContinue {
							if outcome == chainKeep {
								pendingEligible = eligibleForKept
							}
							break
						}
						chainFrom = chained2
					}
				}
			}
		}
	}
	if !changed {
		return locs, nil
	}
	// The spans absorbed captures contributed are merged now that the chain
	// has stopped re-examining them; the sort below puts every entry in the
	// order scan splices.
	expanded = append(expanded, spans...)
	// scan splices back to front at the span's offsets, so the entries must
	// ascend by that span. Stable keeps relative order between entries whose
	// spans start together.
	slices.SortStableFunc(expanded, func(a, b chainEntry) int {
		return cmp.Compare(maskSpanStart(a.loc), maskSpanStart(b.loc))
	})
	ordered := make([][]int, len(expanded))
	for idx, e := range expanded {
		ordered[idx] = e.loc
		if e.skipGate {
			trimmedEligible[idx] = true
		}
	}
	return ordered, trimmedEligible
}

// maskSpanStart returns the offset scan splices at first for loc: the start of
// its capture group when one participated, else the start of the match. It is
// the sort key chainJSONFieldMatches orders the replacement sequence by.
func maskSpanStart(loc []int) int {
	if g := lastCaptureIndex(loc); g >= 0 {
		return loc[g*2]
	}
	return loc[0]
}

// maskSpanEnd returns the end of the span scan masks for loc: the end of its
// capture group when one participated, else the match's last byte. For every
// json_field branch that ends on a quote the two are the same byte, so
// chainJSONFieldMatches compares a closing quote against the furthest span end
// with either reading.
func maskSpanEnd(loc []int) int {
	if g := lastCaptureIndex(loc); g >= 0 {
		return loc[g*2+1]
	}
	return loc[1] - 1
}

// appendChainSpan adds a bare mask span [start, end) to the chain's result.
// The span is the uncovered portion of a capture dropSupersededLocs absorbed,
// so it is emitted as its own entry rather than as part of the original match:
// keeping the original would splice overlapping ranges, and dropping it would
// leave the portion it covers in clear text.
//
// A bare span is safe to mask as-is. resolveJSONFieldDoubleQuote runs the
// key-anchored pattern at the span's first byte, and every value the json_field
// branches capture starts with a non-quote, so the anchored pattern cannot
// match there and the span cannot be re-extended past its keep. The author
// exemption cannot apply to a span either: isExemptJSONField reads the key from
// the match text, and a bare span holds only the value, so masking errs toward
// the fail-closed direction.
func appendChainSpan(expanded *[]chainEntry, start, end int, eligible bool) {
	if end <= start {
		return
	}
	loc := []int{start, end, start, end}
	*expanded = append(*expanded, chainEntry{loc: loc, skipGate: eligible})
}

// dropSupersededLocs advances *index past the locs entries that chained
// supersedes or absorbs, records the uncovered spans the absorbed captures
// still need to have masked (with their gate decision), reports whether an
// eligible original covered or crossed the chained capture — the bytes the
// chained entry carries belong to a credential that qualified for the gate, so
// that entry inherits the eligibility — and reports what the caller should do:
// chainKeep stops it on a match the caller must append as-is — with the gate
// flag when that match's capture was trimmed to the uncovered suffix of the
// chained capture — chainSettled stops it after an absorption, and
// chainContinue lets it step to the field the chained value's closing quote
// opened.
//
// A match is superseded when it starts at chained's last byte — the chain's
// next search begins there, so it re-finds that match and processing both
// would mask the same value twice at stale offsets — or when its captured
// value lies wholly inside chained's capture, which chained's mask already
// covers: dropping it is the fail-closed direction. A match whose capture lies
// wholly before the chained capture, or starts at or past its end, is kept
// as-is — `"token": "my secret tag": "…"` holds both a token value and a field
// whose key is that value — and a match that starts inside but reaches past is
// trimmed to the uncovered suffix before it is kept: a single-quoted value can
// carry a double-quoted field whose value runs past the outer closing quote,
// and dropping the inner match whole left that suffix in clear text (review
// finding on #10082). The trims and the sort in chainJSONFieldMatches keep the
// kept captures disjoint and ordered — scan replaces them back to front, and
// overlapping or out-of-order captures would splice at stale offsets.
//
// A match whose capture also crosses chained's capture's start cannot be kept:
// its capture either encloses chained's or ends inside it, so keeping it whole
// appends an overlapping span out of order — a panic at stale offsets on one
// shape and an unmasked prefix on the enclosing one, both review findings on
// #10082 — while dropping it would leave both uncovered ends in clear text.
// It is absorbed instead: the portions the chained mask will not cover are
// recorded as bare spans, and the match is consumed. The examination keeps
// running after an absorption, because later originals can still overlap the
// chained capture, and only an absorption that reached past the chained
// capture's end settles the chain: a match found from the chained value's
// closing quote could sit inside such a capture and overlap an emitted span,
// while everything an ends-inside capture emitted lies left of that quote.
//
// The eligibility report exists because a trim or an emitted span shortens the
// capture: scan's gate counts runes on the span it masks, and a span below the
// minimum would be skipped unmasked even though the capture it came from was
// eligible whole. The gate is therefore decided here, on the original capture,
// and handed to scan with the shortened entry (review finding on #10082).
func dropSupersededLocs(text string, locs [][]int, index *int, chained []int, spans *[]chainEntry) (chainOutcome, bool, bool) {
	ccs, cce, cok := lastCapture(chained)
	crossedEnd := false
	// coveredEligible reports that an original the chained capture covered or
	// absorbed was eligible for scan's gate, so the chained entry — the bytes
	// between the emitted spans — carries part of a credential that qualified
	// and inherits the eligibility (review finding on #10082).
	coveredEligible := false
	for *index < len(locs) && locs[*index][0] < chained[1] {
		o := locs[*index]
		if o[0] == chained[1]-1 {
			*index++
			continue
		}
		os, oe, ok := lastCapture(o)
		if !ok || !cok {
			// A match with no capture to mask splices nothing, so it cannot
			// conflict; keep it and stop.
			return chainKeep, false, coveredEligible
		}
		if os >= ccs && oe <= cce {
			// Wholly inside the chained capture: its mask already covers it.
			// When the covered capture was eligible for the gate, the
			// chained entry carrying these bytes inherits that eligibility:
			// the shared segment is part of a credential that qualified, and
			// a short chained capture left it visible below the gate (review
			// finding on #10082).
			coveredEligible = coveredEligible || utf8.RuneCountInString(text[os:oe]) >= minJSONFieldLen
			*index++
			continue
		}
		if os < ccs && oe > ccs {
			// The capture crosses the chained capture's start: absorb the
			// match and emit the portions the chained mask will not cover as
			// bare spans. Keep scanning the remaining originals against the
			// same chained capture, because they can still overlap it. An
			// absorbed capture that was eligible also covers the chained
			// entry's middle segment, which the emitted spans skip, so that
			// entry inherits the eligibility for the same reason (review
			// finding on #10082).
			eligible := utf8.RuneCountInString(text[os:oe]) >= minJSONFieldLen
			coveredEligible = coveredEligible || eligible
			if oe > cce {
				appendChainSpan(spans, cce, oe, eligible)
				crossedEnd = true
			}
			appendChainSpan(spans, os, ccs, eligible)
			*index++
			continue
		}
		if oe <= ccs || os >= cce {
			// The capture is disjoint from the chained capture although the
			// match began inside the chained match: keep it as-is. The sort
			// in chainJSONFieldMatches restores its splice order, and its
			// own key, value and exemptions stay exactly as the pattern
			// reported them.
			return chainKeep, false, coveredEligible
		}
		// The capture starts inside the chained capture and reaches past its
		// end: keep the match, trimmed to the uncovered suffix. Whether the
		// minimum-length gate applies is decided on the capture before the
		// trim, so a short suffix of an eligible capture is still masked.
		eligible := utf8.RuneCountInString(text[os:oe]) >= minJSONFieldLen
		if g := lastCaptureIndex(o); g >= 0 {
			o[g*2] = cce
			return chainKeep, eligible, coveredEligible
		}
		return chainKeep, false, coveredEligible
	}
	if crossedEnd {
		// Everything overlapping was resolved, but an absorbed capture
		// reached past the chained capture's end: the match the chain would
		// find from the chained value's closing quote can sit inside it and
		// overlap an emitted span, so the chain stops.
		return chainSettled, false, coveredEligible
	}
	return chainContinue, false, coveredEligible
}

// shiftSubmatch moves a FindStringSubmatchIndex result computed on a tail of
// the text to absolute offsets. Groups that did not participate are -1 and
// stay -1.
func shiftSubmatch(loc []int, offset int) []int {
	shifted := make([]int, len(loc))
	for i, v := range loc {
		if v >= 0 {
			v += offset
		}
		shifted[i] = v
	}
	return shifted
}

// isExemptJSONKey reports whether a json_field match has the key "author",
// in any case. "author" contains the trigger word "auth" but names a
// sender, such as a codex child agent path (#9944). Only that one name is
// exempt: "authors" and other keys that merely contain "auth" stay masked.
// RE2 has no lookahead, so the exemption is checked here rather than in
// the pattern. match starts with the key's opening quote, and the pattern
// keeps that quote character out of the key.
func isExemptJSONKey(match string) bool {
	if match == "" {
		return false
	}
	end := strings.IndexByte(match[1:], match[0])
	if end < 0 {
		return false
	}
	return strings.EqualFold(match[1:1+end], "author")
}

// isExemptJSONField reports whether the json_field match text[matchStart:
// matchEnd], with captured value secret, is left unmasked: its key is exactly
// "author" (see isExemptJSONKey), the key's opening quote does not follow a
// backslash (so {"x\"author": ...} is a different key), and the value is an
// agent-path-like string (see authorPathValue).
func isExemptJSONField(text string, matchStart, matchEnd int, secret string) bool {
	if matchStart > 0 && text[matchStart-1] == '\\' {
		return false
	}
	return authorPathValue.MatchString(secret) && isExemptJSONKey(text[matchStart:matchEnd])
}

// mask returns a redacted representation of a secret value.
//
// The returned text is safe to splice into a JSON or YAML string value, but not
// into arbitrary byte ranges: it keeps the first four bytes unless they are not
// a valid UTF-8 boundary or contain an escape or a quote delimiter, in which
// case it returns "***". Callers that write it back must place it inside a
// string literal (writeJSONString does this for the structural path); a caller
// that rebuilds raw framing must re-escape the surrounding text itself.
func mask(value string) string {
	if len(value) < 10 {
		return "***"
	}
	prefix := value[:4]
	// A prefix that carries an escape or a quote delimiter cannot be written
	// back: in a JSON or YAML string it would escape or close the surrounding
	// quoting and break the document (#5705). The quote case covers a YAML
	// single-quoted value whose doubled quote ('') falls inside the prefix:
	// keeping half of the pair leaves a lone quote that ends the string early.
	//
	// A four-byte prefix that lands inside a multi-byte rune cannot be written
	// back either: it is invalid UTF-8, and a JSON parser rejects the document
	// just as it rejects a broken escape (#10082). The text-path callers write
	// the mask into the surrounding bytes without re-encoding them, so the
	// check has to happen here.
	if !utf8.ValidString(prefix) || strings.ContainsAny(prefix, "\\'\"") {
		return "***"
	}
	return prefix + "..."
}

// isAlreadyMasked reports whether value is already a redaction placeholder
// produced by mask. Trailing backslashes are ignored: a placeholder that sits in
// a JSON string can be followed by escape characters once the string is
// re-encoded, and that tail must not turn the placeholder into a new secret
// (#5705).
//
// Only callers that know the value came from mask may use this. The shape alone
// cannot tell a placeholder from a real short secret, so Scan does not apply it.
func isAlreadyMasked(value string) bool {
	value = strings.TrimRight(value, `\`)
	return value == "***" || len(value) == 7 && strings.HasSuffix(value, "...")
}

func defaultPrefixPatterns() []secretPattern {
	patterns := []struct {
		name    string
		pattern string
	}{
		// Longer prefixes first to match before shorter ones
		{"openai_proj", `sk-proj-[a-zA-Z0-9_-]{20,}`},
		{"anthropic_key", `sk-ant-[a-zA-Z0-9_-]{20,}`},
		{"openai_key", `sk-[a-zA-Z0-9_-]{20,}`},
		{"github_fine_pat", `github_pat_[a-zA-Z0-9_]{22,}`},
		{"github_pat", `ghp_[a-zA-Z0-9_]{36,}`},
		{"github_oauth", `gho_[a-zA-Z0-9_]{36,}`},
		{"github_user_token", `ghu_[a-zA-Z0-9_]{36,}`},
		{"github_server_token", `ghs_[a-zA-Z0-9_.\-]{36,}`},
		{"github_refresh_token", `ghr_[a-zA-Z0-9_]{36,}`},
		{"slack_token", `xox[baprs]-[a-zA-Z0-9-]{10,}`},
		{"google_api_key", `AIza[a-zA-Z0-9_-]{35}`},
		// Google OAuth access tokens: an optional one- or two-letter type
		// segment (c. service account; dr. for the workforce STS response
		// Google documents) would otherwise defeat the {20,} quantifier.
		{"google_oauth_token", `ya29\.(?:[a-z]{1,2}\.)?[a-zA-Z0-9_\-]{20,}`},
		{"aws_access_key", `AKIA[A-Z0-9]{16}`},
		{"stripe_live", `sk_live_[a-zA-Z0-9]{24,}`},
		{"stripe_test", `sk_test_[a-zA-Z0-9]{24,}`},
		{"sendgrid_key", `SG\.[a-zA-Z0-9_-]{22,}\.[a-zA-Z0-9_-]{20,}`},
		{"hf_token", `hf_[a-zA-Z0-9]{34,}`},
		{"npm_token", `npm_[a-zA-Z0-9]{36,}`},
		{"pypi_token", `pypi-[a-zA-Z0-9_-]{50,}`},
		{"gitlab_pat", `glpat-[a-zA-Z0-9_-]{20,}`},
		{"vault_token", `hvs\.[a-zA-Z0-9_-]{24,}`},
		{"age_secret_key", `AGE-SECRET-KEY-[A-Z0-9]{59}`},
		// Bare three-segment JWTs (and OIDC/WIF STS tokens) carry no
		// surrounding context for the structural patterns to anchor on.
		{"jwt", `eyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}`},
	}

	result := make([]secretPattern, len(patterns))
	for i, p := range patterns {
		result[i] = secretPattern{name: p.name, regex: regexp.MustCompile(p.pattern)}
	}
	return result
}

// privateKeyPattern matches a complete PEM private-key block, header through
// footer. It is shared with the raw-JSON split check in jsonsanitize.go so the
// two cannot drift.
const privateKeyPattern = `-----BEGIN\s+(?:RSA\s+|EC\s+|OPENSSH\s+)?PRIVATE KEY-----[\s\S]*?-----END\s+(?:RSA\s+|EC\s+|OPENSSH\s+)?PRIVATE KEY-----`

func defaultStructuralPatterns() []secretPattern {
	patterns := []struct {
		name    string
		pattern string
	}{
		// An auth scheme word (basic/bearer/token) may follow an opening
		// quote — TOKEN="basic <base64>" — and stays outside the capture so
		// the mask keeps it visible. A bare value still ends at the first
		// space, as in the PostToolUse hook.
		{"env_assignment", `(?i)(?:^|\s)(?:export\s+)?((?:[A-Za-z0-9]+_)*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|PASSWD|AUTH|API_KEY)(?:_[A-Za-z0-9]+)*)\s*=\s*(?:['"](?:(?:basic|bearer|token)[ \t]+)?)?([^\s"'}\]),;]{8,})['"]?`},
		// json_field captures a value out of a quoted field. The escape-reading
		// branches consume escaped delimiters, so a JSON or YAML string with an
		// embedded quote is matched whole. A value that ends in a literal backslash
		// right before its closing quote is ambiguous: reading that \" as an escape
		// runs on to the next quote on the line, which is usually the next field's
		// opening quote, and swallows the separator between the two fields — and
		// with it the chance to mask the second field. Each quote style therefore
		// has a bounded branch that keeps the backslash out of the captured value
		// and matches only when the closing quote is followed by a field or line
		// boundary. The boundary accepts an optional CR before the line end, so a
		// CRLF line is treated like an LF one. Those bounded branches come before
		// the escape-reading ones because Go's regexp alternation is leftmost-first:
		// for 'api_key': 'secret\', 'password': '...' and
		// "api_key": "secret\", "password": "..." the escape-reading branch would
		// otherwise match first and eat the comma. The escape-reading branches
		// require the same boundary for the same reason: without it, a value whose
		// closing quote was followed by prose ran on to the next field's opening
		// quote, and since FindAll does not overlap, that field could never match
		// again and its value went out in clear text (review finding on #10082).
		// scan corrects that order for a double-quoted value whose closing \" continues a valid JSON string rather
		// than ending the field (resolveJSONFieldDoubleQuote). The strict
		// double-quoted branch stops at a raw newline, so a JSON value ending in \"
		// cannot run on to the next line's quote and swallow the field there
		// (#9944). A value that ends in a literal backslash and is followed by
		// neither a field nor a line end — a log line such as
		// "password": "Abc123xyzQ\" (rotated) — is matched by the
		// trailing-backslash branch, which takes any such value so it can never
		// fall through unmasked. A folded value whose closing quote is followed by
		// prose that carries a quote of its own matched no branch above; the ninth
		// branch masks the rest of that physical line, which can hide trailing
		// prose but is the fail-closed direction. The tenth branch is the
		// single-line equivalent, and it deliberately ends at the value's own
		// closing quote instead of consuming the line suffix: consuming it would
		// make the match non-overlapping over any later sensitive field on the
		// line, so `"password": "abcdefghij" said "token": "secret0"` would mask
		// the first value and return the second in clear text (review finding on
		// #10082). Because its capture excludes raw newlines it cannot run on to a
		// later line's quote either. It comes after every bounded and
		// escape-reading branch, so it only wins when nothing else matches. The
		// plain single-quoted branch keeps a raw newline inside the value
		// matchable, as it was before the escape handling was added, and it
		// carries the minimum length in the pattern itself ({8,}): a shorter
		// last-resort match would still consume the value's closing quote, which
		// on a malformed or unbalanced line is the next field's opening quote, so
		// `'password': 'abc 'token': 'secret...'` skipped the token value and
		// returned it in clear text (review finding on #10082). A value at or
		// above the minimum has the same swallowed-quote shape; the chain in
		// scan recovers the field it hid, for both quote styles and both
		// lengths. The other
		// branches still rely on the length gate in scan. The pattern itself lives
		// in jsonFieldPattern so the key prefix and the escape-reading branch are
		// shared with jsonFieldEscapeReadingRe.
		{"json_field", jsonFieldPattern},
		// The optional quote covers YAML: authorization: "Bearer <token>".
		{"auth_header", `(?i)(?:Authorization|X-Api-Key|X-Auth-Token)\s*:\s*['"]?(?:(?:Basic|Bearer|Token)\s+)?([^\s"'}\]),;]{12,})`},
		{"private_key", privateKeyPattern},
		{"db_connection_password", `(?:postgres(?:ql)?|mysql|mongodb|redis)://[^:]+:([^\s"'}\]),;]{4,})@[^@\s/]+`},
	}

	result := make([]secretPattern, len(patterns))
	for i, p := range patterns {
		result[i] = secretPattern{name: p.name, regex: regexp.MustCompile("(?m)" + p.pattern)}
	}
	return result
}
