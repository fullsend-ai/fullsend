package security

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSecretRedactor_SchemePrefixedCredentials covers a credential behind a
// Basic/Bearer/Token scheme word in env assignments, headers and keys
// (#9487). The value is base64 of a fake user:password pair.
func TestSecretRedactor_SchemePrefixedCredentials(t *testing.T) {
	fake := base64.StdEncoding.EncodeToString([]byte("fakefakefakefake:fakefakefakefakefake"))
	masked := fake[:4] + "..."
	r := NewSecretRedactor()

	cases := []struct {
		name    string
		input   string
		pattern string
		kept    string // must survive in the sanitized output, mask included
	}{
		{"env basic lowercase", `export SVC_TOKEN="basic ` + fake + `"`, "env_assignment", `export SVC_TOKEN="basic ` + masked + `"`},
		{"env bearer", `export SVC_TOKEN="Bearer ` + fake + `"`, "env_assignment", `export SVC_TOKEN="Bearer ` + masked + `"`},
		{"env auth basic", `SVC_AUTH="Basic ` + fake + `"`, "env_assignment", `SVC_AUTH="Basic ` + masked + `"`},
		{"header basic", "Authorization: Basic " + fake, "auth_header", "Authorization: Basic " + masked},
		{"header token", "Authorization: Token " + fake, "auth_header", "Authorization: Token " + masked},
		{"json authorization key", `{"Authorization": "Bearer ` + fake + `"}`, "json_field", `{"Authorization": "`},
		{"nested json authorization key", `{"headers": {"authorization": "token ` + fake + `"}}`, "json_field", `{"headers": {"authorization": "`},
		{"python dict authorization key", `{'Authorization': 'Basic ` + fake + `'}`, "json_field", `{'Authorization': '`},
		{"yaml authorization", `authorization: "Bearer ` + fake + `"`, "auth_header", `authorization: "Bearer ` + masked + `"`},
		{"env unprefixed", `export SVC_TOKEN="` + fake + `"`, "env_assignment", `export SVC_TOKEN="` + masked + `"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := r.Scan(tc.input)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, tc.pattern), "want finding %s, got %+v", tc.pattern, res.Findings)
			assert.NotContains(t, res.Sanitized, fake)
			assert.Contains(t, res.Sanitized, tc.kept)
		})
	}
}

func TestSecretRedactor_SchemeWithoutCredentialUntouched(t *testing.T) {
	r := NewSecretRedactor()
	for _, input := range []string{
		`token = "Bearer " + tok`,
		`AUTH_SCHEME="Bearer"`,
		`headers["Authorization"] = "Bearer " + token`,
		// A bare value still ends at the first space.
		"SVC_TOKEN=Bearer short",
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.True(t, res.Safe, "unexpected findings: %+v", res.Findings)
			assert.Empty(t, res.Sanitized)
		})
	}
}

// TestSecretRedactor_AuthorKeyKept covers a key that contains a json_field
// trigger word only inside a longer word: "author" names a sender, such
// as a codex child agent path, not a credential (#9944). Only agent-path-like
// values of 10 or more bytes are kept; see authorPathValue.
func TestSecretRedactor_AuthorKeyKept(t *testing.T) {
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"type":"response_item","payload":{"type":"agent_message","author":"/root/correctness","recipient":"/root","content":[{"type":"input_text","text":"Sender: /root/correctness"}]}}`,
		`{"author": "/root/review/style_check"}`,
		`{"author": "/root/token_checker"}`,
		`{"author": "/root/abcd"}`,
		`{'author': '/root/correctness'}`,
		`{"Author":"/root/correctness"}`,
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.True(t, res.Safe, "unexpected findings: %+v", res.Findings)
			assert.Empty(t, res.Sanitized)
		})
	}
}

// TestSecretRedactor_AuthKeysStillMasked guards the author exemption from
// widening: keys the json_field rule targets stay masked, including when
// they share a line with an author key.
func TestSecretRedactor_AuthKeysStillMasked(t *testing.T) {
	const value = "fakefakefakefake"
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"Authorization":"` + value + `"}`,
		`{"authorization":"` + value + `"}`,
		`{"auth_token":"` + value + `"}`,
		`{"x-auth":"` + value + `"}`,
		`{"author_token":"` + value + `"}`,
		`{"authors":"` + value + `"}`,
		`{"author":"/root/correctness","auth_token":"` + value + `"}`,
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, "json_field"), "want json_field finding, got %+v", res.Findings)
			assert.NotContains(t, res.Sanitized, value)
		})
	}

	// In the mixed case only the credential is masked; the author value
	// survives.
	mixed := r.Scan(`{"author":"/root/correctness","auth_token":"` + value + `"}`)
	assert.Contains(t, mixed.Sanitized, "/root/correctness")
}

// TestSecretRedactor_AuthorValueNestedCredential guards against an exempt
// author match consuming a credential pair nested inside its value.
func TestSecretRedactor_AuthorValueNestedCredential(t *testing.T) {
	const value = "fakefakefakefake"
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"author":"'password': '` + value + `'"}`,
		`{'author': '"password": "` + value + `"'}`,
		`{"author":"'author': '/root/x', 'password': '` + value + `'"}`,
		`{"author":"/root/correctness","note":"'token': '` + value + `'"}`,
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, "json_field"), "want json_field finding, got %+v", res.Findings)
			assert.NotContains(t, res.Sanitized, value)
		})
	}
}

// TestSecretRedactor_AuthorValueMasked covers author values that are not
// agent paths: they are masked like any json_field value, and the sanitized
// text stays valid JSON.
func TestSecretRedactor_AuthorValueMasked(t *testing.T) {
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"author":"John Smith"}`,
		`{"author":"some-long-name"}`,
		`{"author":"/root/qa"}`,
		`{"author":"/root/abc"}`,
		`{"author":"root/child_x"}`,
		`{"author":"/root/a b c d"}`,
		`{"author":"/root/a@b:c_d"}`,
		`{"author":"/root/abc\nxxxxxx"}`,
		`{"author":" PASSWD=aaa\\aaaaa"}`,
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, "json_field"), "want json_field finding, got %+v", res.Findings)
			assert.True(t, json.Valid([]byte(res.Sanitized)), "invalid JSON: %q", res.Sanitized)
		})
	}
}

// TestSecretRedactor_AuthorExemptionKeepsCredentialsMasked covers inputs where
// a credential sits next to, or inside, an author key. The exemption is
// decided per match on main's json_field pattern, so none of them can hide a
// following key.
func TestSecretRedactor_AuthorExemptionKeepsCredentialsMasked(t *testing.T) {
	const value = "fake-fake-fake-fake"
	r := NewSecretRedactor()
	for name, input := range map[string]string{
		"author value with token key": `[{"author":"x 'token':"},12345678,{"password":"` + value + `"}]`,
		"author value with quote":     `{"author":"x 'token': 'abc", "user's_token": "` + value + `"}`,
		"pretty printed":              "[\n  {\n    \"author\": \"x 'token':\"\n  },\n  12345678,\n  {\n    \"password\": \"" + value + "\"\n  }\n]",
		"trailing backslash value":    "\"key_dir\": \"C:\\keys\\\"\n\"password\": \"" + value + "\"",
		"escaped key quote":           `{"x\"author": "/root/` + value + `"}`,
		"path then password":          `{"author":"/root/correctness 'password': '` + value + `'"}`,
		"password then path":          `{"author":"'password': '` + value + `' /root/correctness"}`,
	} {
		t.Run(name, func(t *testing.T) {
			res := r.Scan(input)
			assert.False(t, res.Safe)
			assert.NotContains(t, res.Sanitized, value)
		})
	}
}

// TestLastCapture pins the capture-group selection scan masks: the last
// group that participated, and no group at all when none did. The chain in
// chainJSONFieldMatches relies on the same selection when it decides which
// original matches an appended match supersedes.
func TestLastCapture(t *testing.T) {
	start, end, ok := lastCapture([]int{0, 30, -1, -1, 10, 20})
	assert.True(t, ok)
	assert.Equal(t, 10, start)
	assert.Equal(t, 20, end)

	// A participating earlier group wins when the last one did not match.
	start, end, ok = lastCapture([]int{0, 30, 4, 9, -1, -1})
	assert.True(t, ok)
	assert.Equal(t, 4, start)
	assert.Equal(t, 9, end)

	_, _, ok = lastCapture([]int{0, 30})
	assert.False(t, ok, "a match with no capture groups has no secret value")
	_, _, ok = lastCapture([]int{0, 30, -1, -1})
	assert.False(t, ok, "a match whose groups did not participate has no secret value")
}

// TestChainJSONFieldMatchesSplicesInOrder pins the normalization the chain owes
// scan: every span in the returned entries starts at or after the previous
// span's end, so the back-to-front replacement never splices at an offset an
// earlier splice has already shifted. An entry kept behind an appended match,
// or a span emitted from a capture crossing an appended capture, used to
// arrive out of order or overlapping — a panic with slice bounds out of range
// on one shape and a wrong-range mask on another, both on untrusted output
// (review findings on #10082).
func TestChainJSONFieldMatchesSplicesInOrder(t *testing.T) {
	re := regexp.MustCompile("(?m)(?i)" + jsonFieldPattern)
	inputs := []string{
		`'password': 'AAAAAAAA'token "x_secret": "innerstuff"': 'bodysecret1'`,
		`'password': 'AAAAAAAA'token "x_secret": "innerstuff': 'innercred" tail'`,
		`'password': 'AAAAAAAA'token "x_secret": "innerstuff': 'innercret1234' restoutside" tail'`,
		`'password': 'aaaaaaaa 'token': 'ab "x_secret": "innerstuff" cd'`,
		`'password': 'aaaaaaaa 'token': 'ab "x_secret": "innerstuff' restoutside"`,
		`'password': 'aaaaaaaa 'token': 'ab "x_secret": "innerstuff' xyz12"`,
		`'password': 'aaaaaaaa 'token': 'ab "x_secret": "ab' xy"`,
		`"password": "aaaaaaaa "token": "my secret tag": "xyzwabcd"`,
		`'password': 'aaaaaaaa "token" ": "my secret tag"y': 'bodysecret1q'`,
	}
	for _, in := range inputs {
		t.Run(in, func(t *testing.T) {
			locs := re.FindAllStringSubmatchIndex(in, -1)
			expanded, _ := chainJSONFieldMatches(in, re, locs)
			prev := 0
			for idx, loc := range expanded {
				s, e, ok := lastCapture(loc)
				if !ok {
					// Nothing is spliced for an entry with no capture.
					continue
				}
				assert.GreaterOrEqual(t, e, s, "span %d is empty", idx)
				assert.GreaterOrEqual(t, s, prev,
					"span %d [%d,%d) starts before span %d ends (%d)", idx, s, prev, idx-1, prev)
				prev = e
			}
		})
	}
}

// TestIsExemptJSONKey_MalformedMatch covers the empty and unterminated match
// shapes isExemptJSONKey must reject rather than read a key from.
func TestIsExemptJSONKey_MalformedMatch(t *testing.T) {

	assert.False(t, isExemptJSONKey(""))
	assert.False(t, isExemptJSONKey(`"author`))
}

// TestChainSpanHelpers covers the span helpers' fallback branches: the chain
// sorts and bounds-checks entries by the span scan masks, and a loc with no
// participating capture falls back to the match's own bounds; a span that is
// empty or backwards is dropped rather than spliced. Both contracts are
// defensive — the json_field branches always capture — but the normalization
// scan relies on must hold for every entry shape (review finding on #10082).
func TestChainSpanHelpers(t *testing.T) {
	assert.Equal(t, 30, maskSpanStart([]int{30, 45}))
	assert.Equal(t, 44, maskSpanEnd([]int{30, 45}))
	assert.Equal(t, 12, maskSpanStart([]int{12, 40, -1, -1}),
		"a loc whose groups did not participate masks its match's bounds")
	assert.Equal(t, 39, maskSpanEnd([]int{12, 40, -1, -1}))

	var spans []chainEntry
	appendChainSpan(&spans, 10, 10, true)
	assert.Empty(t, spans, "an empty span must not become an entry")
	appendChainSpan(&spans, 12, 10, true)
	assert.Empty(t, spans, "a backwards span must not become an entry")
	appendChainSpan(&spans, 10, 20, true)
	if !assert.Len(t, spans, 1) {
		return
	}
	start, end, ok := lastCapture(spans[0].loc)
	assert.True(t, ok)
	assert.Equal(t, 10, start)
	assert.Equal(t, 20, end)
	assert.True(t, spans[0].skipGate, "the gate decision travels with the span")
}
