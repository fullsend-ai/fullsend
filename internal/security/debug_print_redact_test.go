package security

import (
	"strings"
	"testing"
)

// Debug switches that print credentials (google-auth-library debug logging,
// Node http debug, Bun verbose fetch) write them in these shapes; the token
// text is arbitrary, so the surrounding form must carry the match.
func TestDebugOutputRedactor_DebugPrintForms(t *testing.T) {
	r := NewDebugOutputRedactor()
	// Opaque values with no known prefix, assembled so the fixture does not
	// look like a credential to the secret scanners.
	opaque := "opq" + strings.Repeat("Z9x", 8) + "_tail"
	google := "ya29." + "c." + strings.Repeat("Ab1", 10)
	for name, line := range map[string]string{
		"auth library json accessToken":    `{"accessToken":"` + opaque + `","expiresIn":3599}`,
		"auth library json access_token":   `{"access_token":"` + opaque + `","token_type":"Bearer"}`,
		"auth library inspect accessToken": `{ accessToken: '` + opaque + `', expiresIn: 3599 }`,
		"auth library inspect access_tok":  `  access_token: '` + opaque + `',`,
		"curl header":                      `curl -X POST -H "Authorization: Bearer ` + opaque + `" https://example.invalid/v1`,
		"curl header lowercase":            `-H "authorization: Bearer ` + opaque + `"`,
		"node http inspect":                `HTTP 12: outgoing { authorization: 'Bearer ` + opaque + `', host: 'example.invalid' }`,
		"node http inspect dq":             `authorization: "Bearer ` + opaque + `"`,
		"json authorization":               `{"authorization":"Bearer ` + opaque + `"}`,
		"json Authorization spaced":        `{"Authorization": "Bearer ` + opaque + `"}`,
		"bun verbose header":               `[fetch] > authorization: Bearer ` + opaque,
		"google token in inspect":          `{ access_token: '` + google + `' }`,
		"inspect value with apostrophe":    `{ password: "ab'` + opaque + `", user: 'x' }`,
		"inspect value with double quote":  `{ password: 'ab"` + opaque + `' }`,
		"inspect dq value then field":      `{ password: 'ab"` + opaque + `', user: 'x' }`,
		"inspect dq value line end":        `  client_secret: 'ab"` + opaque + `'`,
		"inspect dq value crlf":            "  client_secret: 'ab\"" + opaque + "'\r",
		"inspect value then plus":          `  access_token: '` + opaque + `' +`,
		"inspect value then text":          `access_token: '` + opaque + `' (cached)`,
		"google token bare":                `token ` + google,
	} {
		got := r.Scan(line)
		if got.Safe || got.Sanitized == "" {
			t.Errorf("%s: not redacted: %q", name, line)
			continue
		}
		for _, secret := range []string{opaque, google} {
			if strings.Contains(got.Sanitized, secret) {
				t.Errorf("%s: value survives: %q", name, got.Sanitized)
			}
		}
	}
}

// The debug-print forms do not mask ordinary text.
func TestDebugOutputRedactor_DebugPrintFormsLeaveOrdinaryText(t *testing.T) {
	r := NewDebugOutputRedactor()
	for _, line := range []string{
		"Running tests in internal/runtime ...",
		`{ status: 'running', model: 'claude-opus-5-5' }`,
		`authorization: none`,
		`HTTP 12: outgoing { host: 'example.invalid', method: 'POST' }`,
		`max_tokens: 4096`,
		`{ token: 'n/a', note: "don't retry this one" }`,
	} {
		if got := r.Scan(line); !got.Safe {
			t.Errorf("ordinary text masked: %q -> %q", line, got.Sanitized)
		}
	}
}

// The shared redactor has no inspect_field: an unquoted "password: '...'" in
// agent text is prose, so only the debug-output redactor masks that form.
func TestSecretRedactor_NoInspectField(t *testing.T) {
	opaque := "opq" + strings.Repeat("Z9x", 8) + "_tail"
	line := `{ accessToken: '` + opaque + `', expiresIn: 3599 }`
	if got := NewSecretRedactor().Scan(line); !got.Safe {
		t.Errorf("shared redactor masked an inspected object: %q", got.Sanitized)
	}
	if got := NewDebugOutputRedactor().Scan(line); got.Safe || strings.Contains(got.Sanitized, opaque) {
		t.Errorf("debug-output redactor left the value: %q", got.Sanitized)
	}
}

// Agent results keep their JSON fields: an apostrophe in one field and a
// quote in the next do not form a masked "value" on either path.
func TestOutputPipeline_KeepsAgentJSONFields(t *testing.T) {
	for name, text := range map[string]string{
		"one line": `{"body":"Set password: 'x in config","verdict":"don't merge"}`,
		"multi-line": "Review summary\n" +
			"- The secret: 'rotation is handled by the operator\n" +
			"- The token: \"refresh happens in the client\n" +
			`{"body":"see notes","verdict":"don't merge"}` + "\n",
		"quoted key and equals in prose":  `{"body":"don't set 'api_key' = here","verdict":"approve"}`,
		"token count after apostrophe":    `{"summary":"the reviewer's note","token_count":12345678,"verdict":"don't merge"}`,
		"compact fields after apostrophe": `{"body":"it's ok","note":"Set password:'x","verdict":"don't merge"}`,
	} {
		if got := OutputPipeline().Scan(text); !got.Safe || got.Sanitized != "" {
			t.Errorf("%s: OutputPipeline changed agent text: %q", name, got.Sanitized)
		}
		if got := NewDebugOutputRedactor().Scan(text); !got.Safe {
			t.Errorf("%s: a debug-output match spans a quote or line break: %q", name, got.Sanitized)
		}
	}
}

// MatchSpans reports every occurrence of a registered value and every
// pattern's full match, by byte range in the text as given.
func TestSecretRedactor_MatchSpans(t *testing.T) {
	resetRuntimeSecrets()
	t.Cleanup(resetRuntimeSecrets)
	const value = "rt-value-" + "0123"
	if !RegisterRuntimeSecret(value) {
		t.Fatal("value not registered")
	}
	opaque := "opq" + strings.Repeat("Z9x", 8) + "_tail"
	header := "x-api-key: " + opaque
	// A prefix-pattern match: a bare Google access token.
	google := "ya29." + strings.Repeat("Gq4", 10)
	text := value + " mid " + value + " " + header + " " + google + " end"
	spans := NewSecretRedactor().MatchSpans(text)
	has := func(start, end int) bool {
		for _, s := range spans {
			if s == [2]int{start, end} {
				return true
			}
		}
		return false
	}
	second := strings.LastIndex(text, value)
	h := strings.Index(text, header)
	g := strings.Index(text, google)
	for _, want := range [][2]int{{0, len(value)}, {second, second + len(value)}, {h, h + len(header)}, {g, g + len(google)}} {
		if !has(want[0], want[1]) {
			t.Errorf("span %v missing from %v", want, spans)
		}
	}
	if got := NewSecretRedactor().MatchSpans("plain text"); len(got) != 0 {
		t.Errorf("plain text has spans: %v", got)
	}
}
