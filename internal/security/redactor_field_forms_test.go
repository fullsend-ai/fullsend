package security

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fieldFormOpaque is a credential-shaped value no prefix pattern knows, so only
// the key around it can get it masked. It is assembled so the fixture does not
// look like a credential to the secret scanners.
var fieldFormOpaque = "opq" + strings.Repeat("Z9x", 8) + "_tail"

// TestSecretRedactor_JSONFieldForms covers the json_field forms beyond a quoted
// key, a colon and a quoted value (#10508): an '=' separator, an unquoted
// value, and the passwd and cookie keys.
func TestSecretRedactor_JSONFieldForms(t *testing.T) {
	v := fieldFormOpaque
	cases := map[string]struct{ in, kept string }{
		"single-quoted key equals":         {`'refresh_token' = '` + v + `'`, `'refresh_token' = '`},
		"double-quoted key equals":         {`"client_secret"="` + v + `"`, `"client_secret"="`},
		"double-quoted key equals bare":    {`"api_key"=` + v, `"api_key"=`},
		"unquoted value":                   {`"access_token": ` + v, `"access_token": `},
		"unquoted value then field":        {`{"access_token": ` + v + `, "expires_in": 3599}`, `, "expires_in": 3599}`},
		"unquoted value single-quoted key": {`{'access_token': ` + v + `}`, `{'access_token': `},
		"passwd key":                       {`{"passwd": "` + v + `"}`, `{"passwd": "`},
		"cookie key":                       {`{"cookie": "` + v + `"}`, `{"cookie": "`},
		"set-cookie key":                   {`{"Set-Cookie": "` + v + `"}`, `{"Set-Cookie": "`},
		"quoted digits still masked":       {`{"password": "7391826405"}`, `{"password": "`},
		"digits after equals":              {`"password"=7391826405738192`, `"password"=`},
		"digits after equals token key":    {`"access_token"=7391826405738192`, `"access_token"=`},
		"digits under password key":        {`{"password": 7391826405738192}`, `{"password": `},
		"digits under passwd key":          {`{"passwd": 7391826405738192}`, `{"passwd": `},
		"digits under secret key":          {`{"client_secret": 7391826405738192}`, `{"client_secret": `},
		"digits under credential key":      {`{"credential": 7391826405738192}`, `{"credential": `},
		"digits under api key":             {`{"api_key": 7391826405738192}`, `{"api_key": `},
		"digits under token secret key":    {`{"token_secret": 7391826405738192}`, `{"token_secret": `},
		"digits under access token":        {`{"access_token":7391826405738192}`, `{"access_token":`},
		"digits under refresh token":       {`{"refresh_token": 7391826405738192}`, `{"refresh_token": `},
		"digits under bare token":          {`{"token": 7391826405738192}`, `{"token": `},
		"digits under tokenString":         {`{"tokenString":7391826405738192}`, `{"tokenString":`},
		"digits under token_string":        {`{"token_string": 7391826405738192}`, `{"token_string": `},
		"digits under tokens_value":        {`{"tokens_value": 7391826405738192}`, `{"tokens_value": `},
		"escaped quote before count key":   {`{"secret\"input_tokens":7391826405738192}`, `{"secret\"input_tokens":`},
	}
	r := NewSecretRedactor()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res := r.Scan(tc.in)
			assert.False(t, res.Safe)
			assert.True(t, hasFinding(res, "json_field"), "want json_field finding, got %+v", res.Findings)
			assert.NotContains(t, res.Sanitized, v)
			assert.NotContains(t, res.Sanitized, "7391826405")
			assert.Contains(t, res.Sanitized, tc.kept)
		})
	}
}

// TestSecretRedactor_JSONFieldFormsLeaveOrdinaryText guards the wider json_field
// rule: valid JSON values that are not strings, non-sensitive keys, a value on
// the next line and code that assigns through an index stay untouched.
func TestSecretRedactor_JSONFieldFormsLeaveOrdinaryText(t *testing.T) {
	r := NewSecretRedactor()
	for name, in := range map[string]string{
		"token counts":            `{"input_tokens":123456789,"cache_read_input_tokens":12345678,"output_tokens":4096}`,
		"number with exponent":    `{"max_tokens": -1.5e+10}`,
		"token count and limit":   `{"token_count": 12345678, "tokenLimit": 87654321}`,
		"short literals":          `{"api_key": null, "auth": false, "token": true}`,
		"object value":            `{"credentials": {"type": "service_account"}}`,
		"array value":             `{"tokens": [12345678, 87654321]}`,
		"non-sensitive key":       `"status"="connected-upstream"`,
		"bare value on next line": "\"password\":\nretrying the request now",
		"index assignment":        `headers["Authorization"] = "Bearer " + token`,
	} {
		t.Run(name, func(t *testing.T) {
			res := r.Scan(in)
			assert.True(t, res.Safe, "unexpected findings: %+v", res.Findings)
			assert.Empty(t, res.Sanitized)
		})
	}
}

// TestSanitizeJSONDocument_PasswdAndCookieKeys checks the structural JSON walk,
// which shares json_field's key list, masks values under passwd and cookie.
func TestSanitizeJSONDocument_PasswdAndCookieKeys(t *testing.T) {
	doc := []byte(`{"passwd":"` + fieldFormOpaque + `","cookie":"` + fieldFormOpaque + `","note":"kept"}`)
	out, findings, err := SanitizeJSONDocument(doc, OutputPipeline())
	require.NoError(t, err)
	require.Len(t, findings, 2)
	assert.True(t, json.Valid(out), "invalid JSON: %s", out)
	assert.NotContains(t, string(out), fieldFormOpaque)
	assert.Contains(t, string(out), `"note":"kept"`)
}

// TestDebugOutputRedactor_CompactInspectFields covers inspected objects printed
// with no space after a comma: a single-quoted value holding a double quote
// must not hide the field after it (#10508).
func TestDebugOutputRedactor_CompactInspectFields(t *testing.T) {
	v := fieldFormOpaque
	r := NewDebugOutputRedactor()
	for name, line := range map[string]string{
		"dq value then token":       `{password:'ab"` + v + `',token:'` + v + `'}`,
		"dq value then dq value":    `{password:'ab"` + v + `',client_secret:'cd"` + v + `'}`,
		"dq value then brace":       `{password:'ab"` + v + `'}`,
		"three compact fields":      `{password:'ab"` + v + `',user:'x',api_key:'` + v + `'}`,
		"dq value then paren field": `fn(password:'ab"` + v + `',token:'` + v + `')`,
		"cookie field":              `{ cookie: '` + v + `', host: 'example.invalid' }`,
	} {
		t.Run(name, func(t *testing.T) {
			res := r.Scan(line)
			assert.False(t, res.Safe)
			assert.NotContains(t, res.Sanitized, v)
		})
	}
}

func TestLastCapture(t *testing.T) {
	assert.Equal(t, 0, lastCapture([]int{0, 5}))
	assert.Equal(t, 0, lastCapture([]int{0, 5, -1, -1}))
	assert.Equal(t, 1, lastCapture([]int{0, 5, 1, 3, -1, -1}))
	assert.Equal(t, 2, lastCapture([]int{0, 5, 1, 3, 3, 4}))
}

// TestDebugOutputRedactor_MatchSpansResumeAtValue checks MatchSpans finds the
// compact field after a single-quoted value holding a double quote, so a
// caller that cuts outside every span keeps that field whole.
func TestDebugOutputRedactor_MatchSpansResumeAtValue(t *testing.T) {
	first := `{password:'ab"` + fieldFormOpaque + `'`
	second := `,token:'` + fieldFormOpaque + `'`
	text := first + second + `}`
	spans := NewDebugOutputRedactor().MatchSpans(text)
	tokenAt := strings.Index(text, "token:")
	covered := false
	for _, s := range spans {
		if s[0] <= tokenAt && s[1] >= len(first)+len(second) {
			covered = true
		}
	}
	assert.True(t, covered, "no span covers the second field: %v", spans)
}
