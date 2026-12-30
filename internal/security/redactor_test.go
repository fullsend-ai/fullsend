package security

import (
	"encoding/base64"
	"encoding/json"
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

func TestIsExemptJSONKey_MalformedMatch(t *testing.T) {
	assert.False(t, isExemptJSONKey(""))
	assert.False(t, isExemptJSONKey(`"author`))
}

// TestSecretRedactor_JSONFieldCRLFAndKeywordValues checks the text-path
// json_field rule masks CRLF values and a short value that spells the next key.
func TestSecretRedactor_JSONFieldCRLFAndKeywordValues(t *testing.T) {
	cases := map[string]struct{ in, secret string }{
		"crlf value followed by quoted prose": {"\"password\": \"firstpart\r\nsecondpart\" said \"hi\"", "firstpart"},
		"crlf unterminated value":             {"\"password\": \"hunter2hunter2\r\n\"name\": \"bob\"", "hunter2hunter2"},
		"short value spelling the next key":   {`"credential_type": "token": "abcdefghijklmnop"`, "abcdefghijklmnop"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			res := NewSecretRedactor().Scan(c.in)
			assert.False(t, res.Safe)
			assert.NotContains(t, res.Sanitized, c.secret)
		})
	}
}

// TestSecretRedactor_KeyBodySurvivesBrokenMarker checks the key body is masked
// when a value mask eats a marker before the private_key pattern runs.
func TestSecretRedactor_KeyBodySurvivesBrokenMarker(t *testing.T) {
	begin := "-----BEGIN" + " PRIVATE KEY-----"
	end := "-----END" + " PRIVATE KEY-----"
	body := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7"

	t.Run("every copy of a whole body", func(t *testing.T) {
		in := "dump:\n" + body + "\nPRIVATE_KEY=" + begin + "\n" + body + "\n" + end
		out := NewSecretRedactor().Scan(in).Sanitized
		assert.NotContains(t, out, body[:16])
		assert.NotContains(t, out, end, "the END marker beside the body is masked with it")
	})

	t.Run("each body line once a value mask changed the body", func(t *testing.T) {
		line1 := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
		line3 := "BKcwggSjAgEAAoIBAQC7x9QkLmT8vRw2"
		in := "PRIVATE_KEY=" + begin + "\n" + line1 + "\nTOKEN=abcdefghijklmnop\n" + line3 + "\n" + end
		out := NewSecretRedactor().Scan(in).Sanitized
		assert.NotContains(t, out, line1)
		assert.NotContains(t, out, line3)
		assert.NotContains(t, out, "abcdefghijklmnop")
	})

	t.Run("a line carrying structure is left to the other patterns", func(t *testing.T) {
		line1 := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
		structural := `notes","keep":"value-one`
		in := "PRIVATE_KEY=" + begin + "\n" + line1 + "\nTOKEN=abcdefghijklmnop\n" + structural + "\n" + end
		out := NewSecretRedactor().Scan(in).Sanitized
		assert.NotContains(t, out, line1)
		assert.Contains(t, out, structural)
	})
}

// TestSensitiveKey pins the shared key rule the runtimes apply to JSON keys.
// It matches a word anywhere in the name, case-insensitively. "author" and
// "authors" match too, through "auth": the rule has no exemption, and a
// caller that must keep an author field readable exempts it itself (the
// transcript redactor's sensitiveTranscriptKey does).
func TestSensitiveKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		key  string
		want bool
	}{
		{"github_token", true},
		{"database_password", true},
		{"aws_secret_access_key", true},
		{"Authorization", true},
		{"API_KEY", true},
		{"credentials", true},
		{"author", true},
		{"authors", true},
		{"message", false},
		{"role", false},
		{"type", false},
		{"stopReason", false},
		{"", false},
	} {
		assert.Equal(t, tc.want, SensitiveKey(tc.key), "SensitiveKey(%q)", tc.key)
	}
}
