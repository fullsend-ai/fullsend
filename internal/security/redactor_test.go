package security

import (
	"encoding/base64"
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
// as a codex child agent path, not a credential (#9944).
func TestSecretRedactor_AuthorKeyKept(t *testing.T) {
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"type":"response_item","payload":{"type":"agent_message","author":"/root/correctness","recipient":"/root","content":[{"type":"input_text","text":"Sender: /root/correctness"}]}}`,
		`{"author": "some-long-name"}`,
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

// TestSecretRedactor_AuthorValueNestedCredentialCrossesBoundary covers a
// nested credential pair whose value contains an escaped quote of the
// outer value's style. The outer json_field match stops at that quote, so
// the nested pair crosses the exempt match's captured span.
func TestSecretRedactor_AuthorValueNestedCredentialCrossesBoundary(t *testing.T) {
	const tail = "tailtailtail"
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"author":"'password': 'headhead\"` + tail + `'"}`,
		`{'author': '"password": "headhead\'` + tail + `"'}`,
		`{"author":"'author': '/root/x', 'password': 'headhead\"` + tail + `'"}`,
		// Escaped quote of the nested value's own style.
		`{"author":"'password': 'headhead\'` + tail + `'"}`,
		`{'author': '"password": "headhead\"` + tail + `"'}`,
		// Fewer than 8 characters before the escaped quote.
		`{"author":"'password': 'head\'` + tail + `'"}`,
		`{'author': '"password": "head\"` + tail + `"'}`,
		`{"author":"'password': 'head\"` + tail + `'"}`,
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, "json_field"), "want json_field finding, got %+v", res.Findings)
			assert.NotContains(t, res.Sanitized, tail)
		})
	}
}

// TestSecretRedactor_JSONFieldEscapedQuote covers top-level credential values
// that contain a backslash-escaped quote, in both quote styles: the escaped
// quote does not end the value, so the text after it is masked too.
func TestSecretRedactor_JSONFieldEscapedQuote(t *testing.T) {
	const tail = "tailtailtail"
	r := NewSecretRedactor()
	for _, input := range []string{
		`{"password":"headhead\"` + tail + `"}`,
		`{'password': 'headhead\'` + tail + `'}`,
		`{"password":"head\"` + tail + `"}`,
		`{'password': 'head\'` + tail + `'}`,
		`{"password":"headhead\'` + tail + `"}`,
		`{'password': 'headhead\"` + tail + `'}`,
	} {
		t.Run(input, func(t *testing.T) {
			res := r.Scan(input)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, "json_field"), "want json_field finding, got %+v", res.Findings)
			assert.NotContains(t, res.Sanitized, tail)
		})
	}
}

func TestIsExemptJSONKey_MalformedMatch(t *testing.T) {
	assert.False(t, isExemptJSONKey(""))
	assert.False(t, isExemptJSONKey(`"author`))
}
