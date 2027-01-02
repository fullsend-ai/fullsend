package security

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Runtime secrets are exact credential values the runner learned during
// this process — an access token it exchanged, for example — that no
// prefix or structural pattern can be trusted to match (the OpenAI WIF
// token is contractually opaque, #6689). Scan masks them before any
// pattern runs. Values shorter than minRuntimeSecretLen are ignored so a
// trivial string can never blank out ordinary output.
const minRuntimeSecretLen = 8

// minJSONFieldLen is the shortest value, in runes, that the structural JSON
// walk masks under a sensitive key. It matches json_field's {8,} quantifier.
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

// resetRuntimeSecrets clears the registry; tests only. The registry is
// process-wide, so tests that touch it must not run in parallel.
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
	runtimeSecrets     func() []string // nil uses the live shared registry
}

type secretPattern struct {
	name  string
	regex *regexp.Regexp
	// resumeAtValue starts the search for the next match where this match's
	// captured value ends instead of where the whole match ends. A pattern
	// that checks the delimiter after a value has to consume it (RE2 has no
	// lookahead), and that delimiter may be the context the next match
	// starts with.
	resumeAtValue bool
}

// findAllSubmatchIndex returns the submatch indexes of every match in text, as
// regexp.FindAllStringSubmatchIndex does, but resumes after the captured value
// when resumeAtValue is set. Captured values never overlap. A resumed search
// sees the rest of text as a new input, where ^ matches; inspect_field's
// values end at a closing quote, which no match can start with.
func (p secretPattern) findAllSubmatchIndex(text string) [][]int {
	if !p.resumeAtValue {
		return p.regex.FindAllStringSubmatchIndex(text, -1)
	}
	var locs [][]int
	for pos := 0; pos <= len(text); {
		loc := p.regex.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		next := loc[1]
		if g := lastCapture(loc); g > 0 {
			next = loc[2*g+1]
		}
		for i := range loc {
			if loc[i] >= 0 {
				loc[i] += pos
			}
		}
		locs = append(locs, loc)
		pos += max(next, 1)
	}
	return locs
}

// lastCapture returns the index of the last capture group that participated
// in the match loc, or 0 when none did.
func lastCapture(loc []int) int {
	for g := len(loc)/2 - 1; g >= 1; g-- {
		if loc[2*g] >= 0 && loc[2*g+1] >= 0 {
			return g
		}
	}
	return 0
}

// NewSecretRedactor creates a redactor with the default pattern set.
func NewSecretRedactor() *SecretRedactor {
	return &SecretRedactor{
		prefixPatterns:     defaultPrefixPatterns(),
		structuralPatterns: defaultStructuralPatterns(),
	}
}

// NewDebugOutputRedactor creates a redactor with the default pattern set plus
// debugOutputPatterns. Use it only on a CLI's stderr and debug log, which are
// plain text a debug switch writes. Agent-written text (results, review
// bodies, output files) uses NewSecretRedactor: an unquoted "password: '...'"
// there is prose, not a credential.
func NewDebugOutputRedactor() *SecretRedactor {
	r := NewSecretRedactor()
	r.structuralPatterns = append(r.structuralPatterns, debugOutputPatterns()...)
	return r
}

func (s *SecretRedactor) Name() string { return "secret_redactor" }

func (s *SecretRedactor) Scan(text string) ScanResult {
	return s.scan(text, false)
}

// scanWholeValueSecrets masks only the secrets whose match is the entire value:
// registered runtime values and private-key blocks. It is for bytes a leaf scan
// has already redacted, where a value-pattern match can be a placeholder plus
// JSON escape characters rather than a new secret (#5705).
func (s *SecretRedactor) scanWholeValueSecrets(text string) ScanResult {
	return s.scan(text, true)
}

func (s *SecretRedactor) scan(text string, wholeValueOnly bool) ScanResult {
	result := ScanResult{Safe: true, Sanitized: text}
	current := text

	// Exact runtime values first: they are the highest-confidence match
	// and must not be partially consumed by a looser pattern.
	runtimeSecrets := s.runtimeSecrets
	if runtimeSecrets == nil {
		runtimeSecrets = runtimeSecretSnapshot
	}
	for _, secret := range runtimeSecrets() {
		if !strings.Contains(current, secret) {
			continue
		}
		// No prefix is informative for an opaque value, so mask it whole.
		const masked = "***"
		result.Findings = append(result.Findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "runtime_secret",
			Severity: "critical",
			Detail:   "Redacted runtime_secret -> " + masked,
		})
		current = strings.ReplaceAll(current, secret, masked)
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

	// A value mask below can eat a private-key marker and leave the block
	// unmatched, so the blocks are recorded first and checked afterwards.
	var keyBlocks [][]string
	if !wholeValueOnly {
		keyBlocks = privateKeyPartsRe.FindAllStringSubmatch(current, -1)
	}

	// Structural patterns (capture group is the secret). In whole-value mode
	// only private_key runs: the others capture a value out of surrounding
	// text, which on redacted bytes can be a placeholder.
	for _, p := range s.structuralPatterns {
		if wholeValueOnly && p.name != "private_key" {
			continue
		}
		// Private key: replace full match (no capture group needed).
		if p.name == "private_key" {
			matches := p.regex.FindAllString(current, -1)
			for _, match := range matches {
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
		locs := p.findAllSubmatchIndex(current)
		for i := len(locs) - 1; i >= 0; i-- {
			loc := locs[i]
			// Use last non-negative capture group as the secret value.
			// FindAllStringSubmatchIndex returns pairs: [full_start, full_end, group1_start, group1_end, ...]
			g := lastCapture(loc)
			if g == 0 {
				continue
			}
			start, end := loc[g*2], loc[g*2+1]

			secret := current[start:end]
			if p.name == "json_field" && (isExemptJSONField(current, loc[0], loc[1], secret) ||
				g == jsonFieldBareGroup && isExemptJSONNumber(current, loc[0], start, secret)) {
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

	if masked := maskSurvivingKeyBodies(current, keyBlocks); masked != current {
		result.Findings = append(result.Findings, Finding{
			Scanner:  "secret_redactor",
			Name:     "private_key",
			Severity: "critical",
			Detail:   "Private key block detected and redacted",
		})
		current = masked
		result.Safe = false
	}

	if current != text {
		result.Sanitized = current
	} else {
		result.Sanitized = ""
	}

	return result
}

// MatchSpans returns the byte range [start, end) of every match in text: each
// registered runtime secret occurrence and each pattern's full match, found on
// text as given (not on a partly redacted copy). Spans may overlap. A caller
// that splits text and scans the parts separately can cut outside every span,
// so each match falls wholly in one part.
func (s *SecretRedactor) MatchSpans(text string) [][2]int {
	var spans [][2]int
	runtimeSecrets := s.runtimeSecrets
	if runtimeSecrets == nil {
		runtimeSecrets = runtimeSecretSnapshot
	}
	for _, secret := range runtimeSecrets() {
		for off := 0; ; {
			i := strings.Index(text[off:], secret)
			if i < 0 {
				break
			}
			spans = append(spans, [2]int{off + i, off + i + len(secret)})
			off += i + 1
		}
	}
	for _, group := range [][]secretPattern{s.prefixPatterns, s.structuralPatterns} {
		for _, p := range group {
			for _, loc := range p.findAllSubmatchIndex(text) {
				spans = append(spans, [2]int{loc[0], loc[1]})
			}
		}
	}
	return spans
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

// jsonFieldBareGroup is the json_field capture group of an unquoted value.
const jsonFieldBareGroup = 3

// jsonNumberValue matches an unquoted value that is a JSON number, such as
// a token count under "input_tokens".
var jsonNumberValue = regexp.MustCompile(`^-?[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// countKeyWords are the words that make a key name a token count or limit:
// "tokens" (input_tokens, max_tokens, cache_read_input_tokens), "token_count"
// and "token_limit". The word must end the key, so a key that merely contains
// it, such as tokenString or tokens_secret_value, does not match. A singular
// "token" key, such as access_token or refresh_token, names a credential and
// does not match either.
var countKeyWords = regexp.MustCompile(`(?i)(?:tokens|token_?count|token_?limit)$`)

// nonCountKeyWords are the words that keep a key from naming a token count.
// A number under a key with one of them can be a credential that is only
// digits, so it is masked.
var nonCountKeyWords = regexp.MustCompile(`(?i)password|passwd|secret|credential|key|auth|cookie`)

// isExemptJSONNumber reports whether a bare json_field value is left unmasked:
// it is a JSON number, the separator is ':' and the key names a token count
// (it matches countKeyWords and has none of the words in nonCountKeyWords). A
// bare credential key such as access_token or token stays masked. Masking such
// a count in text would break the JSON around it. A number after '=' is not
// JSON, and a number under a password, secret, credential, key, auth or cookie
// key may be a credential, so those stay masked. A quoted value of digits is
// masked too. The match starts at matchStart with the key's opening quote and
// runs to valueStart, the start of the value. When that quote follows a
// backslash the matched key is only the tail of a longer escaped key (such as
// {"secret\"input_tokens":...}), so the exemption is refused.
func isExemptJSONNumber(text string, matchStart, valueStart int, secret string) bool {
	if !jsonNumberValue.MatchString(secret) {
		return false
	}
	if matchStart > 0 && text[matchStart-1] == '\\' {
		return false
	}
	keyAndSep := strings.TrimRight(text[matchStart:valueStart], " \t\r\n")
	if len(keyAndSep) < 3 || keyAndSep[len(keyAndSep)-1] != ':' {
		return false
	}
	key := strings.TrimRight(keyAndSep[:len(keyAndSep)-1], " \t\r\n")
	if len(key) < 2 {
		return false
	}
	key = key[1 : len(key)-1]
	return countKeyWords.MatchString(key) && !nonCountKeyWords.MatchString(key)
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

// isAlreadyMasked reports whether value is a placeholder that mask produced.
// Trailing backslashes are ignored: re-encoding can leave escape characters
// after a placeholder. The shape alone cannot tell a placeholder from a real
// short secret, so only callers that know mask produced the value may use it.
func isAlreadyMasked(value string) bool {
	value = strings.TrimRight(value, `\`)
	return value == "***" || len(value) == 7 && strings.HasSuffix(value, "...")
}

func mask(value string) string {
	if len(value) < 10 {
		return "***"
	}
	return value[:4] + "..."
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

// sensitiveKeyAlternation lists the words that mark a key as sensitive. The
// json_field pattern and the structural JSON walk share it, so they agree on
// which keys are sensitive.
const sensitiveKeyAlternation = `key|token|secret|password|passwd|credential|auth|cookie`

// sensitiveKeyRe is sensitiveKeyAlternation as a matcher for one key.
var sensitiveKeyRe = regexp.MustCompile(`(?i)(?:` + sensitiveKeyAlternation + `)`)

// SensitiveKey reports whether a field name marks its value as sensitive under
// the shared rules, so a caller that redacts JSON values without their keys
// can apply the same rule. It matches a word anywhere in the name, as the
// json_field pattern does: "github_token" and "aws_secret_access_key" are
// sensitive. A caller than must keep a field readable exempts it itself.
func SensitiveKey(name string) bool { return sensitiveKeyRe.MatchString(name) }

// pemMarkerPattern is the pattern of a PEM private-key marker whose word is
// BEGIN or END, with space as the pattern of the gap after the word and after
// the key type. The scanner and the stream helpers (pem.go) build their
// markers from it with different gaps.
func pemMarkerPattern(word, space string) string {
	return `-----` + word + space + `(?:RSA` + space + `|EC` + space + `|OPENSSH` + space + `)?PRIVATE KEY-----`
}

// The PEM private-key markers, and the block they bracket. privateKeyPattern
// is shared with the split-PEM check in jsonsanitize.go.
var (
	pemBeginMarker    = pemMarkerPattern("BEGIN", `\s+`)
	pemEndMarker      = pemMarkerPattern("END", `\s+`)
	privateKeyPattern = pemBeginMarker + `[\s\S]*?` + pemEndMarker
)

// privateKeyPartsRe captures a block's BEGIN marker, body and END marker.
var privateKeyPartsRe = regexp.MustCompile(`(` + pemBeginMarker + `)([\s\S]*?)(` + pemEndMarker + `)`)

// minKeyBodyLine is the shortest body line maskSurvivingKeyBodies masks on its
// own; a shorter line is too likely to occur in unrelated text. Only lines of
// base64 or hex characters are masked line by line, so JSON or other
// structure around them is never replaced, and at most MaxKeyBodyLines lines
// per block, which is more than a real key body has.
const (
	minKeyBodyLine  = 8
	MaxKeyBodyLines = 256
)

var keyBodyLineRe = regexp.MustCompile(`\A[A-Za-z0-9+/=]+\z`)

// maskSurvivingKeyBodies masks the body of any block in blocks (matches of
// privateKeyPartsRe on the text before the value patterns ran) that is still
// in text. Every copy of a body that survives whole is masked, with the
// markers beside it; otherwise each surviving body line of minKeyBodyLine or
// more bytes is.
// It only adds masks, so the result never shows more than text.
func maskSurvivingKeyBodies(text string, blocks [][]string) string {
	const masked = "[REDACTED PRIVATE KEY]"
	for _, block := range blocks {
		begin, body, end := block[1], block[2], block[3]
		if strings.TrimSpace(body) == "" {
			continue
		}
		if strings.Contains(text, body) {
			// Mask every copy: the first may be a bare dump, not the block.
			var b strings.Builder
			rest := text
			for {
				i := strings.Index(rest, body)
				if i < 0 {
					b.WriteString(rest)
					break
				}
				start, stop := i, i+len(body)
				if strings.HasSuffix(rest[:start], begin) {
					start -= len(begin)
				}
				if strings.HasPrefix(rest[stop:], end) {
					stop += len(end)
				}
				b.WriteString(rest[:start])
				b.WriteString(masked)
				rest = rest[stop:]
			}
			text = b.String()
			continue
		}
		var pairs []string
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if len(line) >= minKeyBodyLine && keyBodyLineRe.MatchString(line) {
				pairs = append(pairs, line, masked)
			}
			if len(pairs) >= 2*MaxKeyBodyLines {
				break
			}
		}
		if len(pairs) > 0 {
			text = strings.NewReplacer(pairs...).Replace(text)
		}
	}
	return text
}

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
		// A quoted key may be followed by ':' or '=' ('refresh_token' = '...').
		// An unquoted value ("access_token": abc...) stays on the key's line
		// and ends at whitespace, a quote or a delimiter.
		{"json_field", `(?:"[^"]*(?i:` + sensitiveKeyAlternation + `)[^"]*"|'[^']*(?i:` + sensitiveKeyAlternation + `)[^']*')\s*[:=](?:\s*"([^"]{8,})"|\s*'([^']{8,})'|[ \t]*([^\s"'{}\[\](),;]{8,}))`},
		// The value may be quoted: YAML (authorization: "Bearer <token>") and
		// Node's http debug, which prints headers as an inspected object
		// (authorization: 'Bearer ...').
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

// debugOutputPatterns match the shapes debug logging prints and agent text
// rarely does. An inspected JavaScript object has unquoted keys
// ({ access_token: '...' }). A value starts right after the colon, stays on
// one line and may hold the other kind of quote, as Node prints a string that
// has one ({ password: "it's..." }, { password: 'say "x"...' }). A
// single-quoted value that holds a double quote must also end where an
// inspected value does, at a delimiter or the end of the line, so a match
// cannot run from an apostrophe in agent JSON across the quotes of the fields
// after it; one with no double quote matches as it always has. The search
// for the next field resumes at a value's closing quote, so a delimiter
// consumed by that check still starts the next field in compact output
// ({password:'a"...',token:'...'}).
func debugOutputPatterns() []secretPattern {
	return []secretPattern{{
		name:          "inspect_field",
		resumeAtValue: true,
		regex:         regexp.MustCompile(`(?im)(?:^|[\s{,(])[A-Za-z0-9_$]*(?:token|secret|password|passwd|credential|api_?key|cookie)[A-Za-z0-9_$]*\s*:\s*(?:'([^'"\r\n]{8,})'|'([^'\r\n]{8,})'(?:\s*[,}\])+;]|[ \t]*\r?$)|"([^"\r\n]{8,})")`),
	}}
}
