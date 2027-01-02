package runtime

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wrappedOpaque is a credential-shaped value no prefix pattern knows, so only
// the field name around it can get it masked.
const wrappedOpaque = "opaqueValue7Hq2Zx9Lm4Pw"

// A sensitive field whose value a logger wraps onto the next line is masked
// there, whatever the write boundaries.
func TestStderrRedactingWriter_WrappedFieldValue(t *testing.T) {
	cases := map[string]string{
		"inspected single quote":                "{\n  access_token:\n    '" + wrappedOpaque + "',\n  expires_in: 3599\n}\n",
		"inspected double quote":                "  client_secret:\n    \"" + wrappedOpaque + "\"\n",
		"yaml bare value":                       "password:\n  " + wrappedOpaque + "\n",
		"header with scheme":                    "Authorization:\n  Bearer " + wrappedOpaque + "\n",
		"cookie header":                         "set-cookie:\n  " + wrappedOpaque + "; Path=/\n",
		"equals separator":                      "API_KEY =\n" + wrappedOpaque + "\n",
		"quoted key":                            "'x-goog-api-key':\n  '" + wrappedOpaque + "'\n",
		"value ending in a dash":                "password:\n  " + wrappedOpaque + "-\n",
		"nested json keys":                      "\"token\":\n  \"access_token\":\n    \"" + wrappedOpaque + "\"\n",
		"nested yaml keys":                      "credentials:\n  client_secret:\n    " + wrappedOpaque + "\n",
		"crlf line ends":                        "password:\r\n  " + wrappedOpaque + "\r\n",
		"quoted nested key":                     "'credentials':\n  'refresh_token': '" + wrappedOpaque + "'\n",
		"apostrophe in a double-quoted value":   "password:\n  \"ab'" + wrappedOpaque + "\"\n",
		"double quote in a single-quoted value": "password:\n  'ab\"" + wrappedOpaque + "'\n",
		"quoted nested header":                  "\"headers\":\n  \"Authorization\": \"Bearer " + wrappedOpaque + "\"\n",
		"escaped double quote early":            "password:\n  \"p\\\"" + wrappedOpaque + "\"\n",
		"escaped single quote early":            "password:\n  'it\\'s" + wrappedOpaque + "'\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			for split := 0; split <= len(in); split++ {
				var out bytes.Buffer
				w := newStderrRedactingWriter(&out)
				_, err := w.Write([]byte(in[:split]))
				require.NoError(t, err)
				_, err = w.Write([]byte(in[split:]))
				require.NoError(t, err)
				require.NoError(t, w.Flush())
				require.NotContains(t, out.String(), wrappedOpaque, "split at %d", split)
				require.Equal(t, strings.Count(in, "\n"), strings.Count(out.String(), "\n"), "split at %d", split)
			}
		})
	}
}

// Bare values of any shape a password or token takes are masked, symbols
// included, up to the first whitespace or delimiter.
func TestStderrRedactingWriter_WrappedFieldBareShapes(t *testing.T) {
	cases := map[string]struct{ key, value, rest string }{
		"symbols":           {"password:", "Xk9#mP2$vL8&qR4!zz", ""},
		"at sign":           {"db_password:", "hunter2@Example.org99", ""},
		"colon inside":      {"password:", "abc123:def456ghi", ""},
		"url-encoded":       {"cookie:", "sid%3Aabc123def456ghi", "; Path=/"},
		"query string":      {"api_key:", "sv=2021&sig=abc123DEF456ghi%2B", ""},
		"ten characters":    {"password:", "aB3dE5gH7j", ""},
		"scheme then value": {"Authorization:", "Bearer " + wrappedOpaque, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := tc.key + "\n  " + tc.value + tc.rest + "\n"
			for split := 0; split <= len(in); split++ {
				var out bytes.Buffer
				w := newStderrRedactingWriter(&out)
				_, err := w.Write([]byte(in[:split]))
				require.NoError(t, err)
				_, err = w.Write([]byte(in[split:]))
				require.NoError(t, err)
				require.NoError(t, w.Flush())
				secret := strings.TrimPrefix(tc.value, "Bearer ")
				require.NotContains(t, out.String(), secret, "split at %d", split)
				require.Contains(t, out.String(), tc.rest, "split at %d", split)
			}
		})
	}
}

// A private key that follows a sensitive field name is still masked as a
// block: the wrapped-value mask leaves its BEGIN marker for the key-block
// tracking.
func TestStderrRedactingWriter_WrappedFieldThenPrivateKey(t *testing.T) {
	begin := "-----BEGIN " + "PRIVATE" + " KEY-----"
	end := "-----END " + "PRIVATE" + " KEY-----"
	body := strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo0", 2)
	for _, prefix := range []string{"credentials:\n", "client_secret:\n  ", "secret=\n", "\"token\":\n  \""} {
		in := prefix + begin + "\n" + body + "\n" + body + "\n" + end + "\nnext line\n"
		for split := 0; split <= len(in); split++ {
			var out bytes.Buffer
			w := newStderrRedactingWriter(&out)
			_, err := w.Write([]byte(in[:split]))
			require.NoError(t, err)
			_, err = w.Write([]byte(in[split:]))
			require.NoError(t, err)
			require.NoError(t, w.Flush())
			got := out.String()
			require.NotContains(t, got, body[:16], "%q split at %d", prefix, split)
			require.Contains(t, got, stderrKeyPlaceholder, "%q split at %d", prefix, split)
			require.Contains(t, got, "next line", "%q split at %d", prefix, split)
		}
	}
}

// Only the line right after the field is touched, and a field with its value
// on the same line, or no sensitive name, leaves the next line alone.
func TestStderrRedactingWriter_WrappedFieldValueScope(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"value on the next line only": {
			in:   "token:\n  " + wrappedOpaque + "\nretrying the request now\n",
			want: "token:\n  ***\nretrying the request now\n",
		},
		"no sensitive name": {
			in:   "status:\n  connected-to-upstream\n",
			want: "status:\n  connected-to-upstream\n",
		},
		"value already on the key line": {
			in:   "expires_token_after: 3600\n  connected-to-upstream\n",
			want: "expires_token_after: 3600\n  connected-to-upstream\n",
		},
		"short value": {
			in:   "password:\n  short\n",
			want: "password:\n  short\n",
		},
		"url after an endpoint name": {
			in:   "token_endpoint:\n  https://oauth2.example.com/token2\n",
			want: "token_endpoint:\n  https://oauth2.example.com/token2\n",
		},
		"nested setting after a policy name": {
			in:   "password_policy:\n  minLength: 12\n",
			want: "password_policy:\n  minLength: 12\n",
		},
		"prose after a key line": {
			in:   "Refreshing token:\n  connecting to upstream service\n",
			want: "Refreshing token:\n  connecting to upstream service\n",
		},
		"nested key line is not masked": {
			in:   "\"token\":\n  \"access_token\":\n    \"" + wrappedOpaque + "\"\n",
			want: "\"token\":\n  \"access_token\":\n    \"***\"\n",
		},
		"long nested key with a digit": {
			in:   "password_policy:\n  rotationDays90: 30\n",
			want: "password_policy:\n  rotationDays90: 30\n",
		},
		"eight-byte quoted value with a backslash": {
			in:   "password:\n  \"a\\b1c2d3\"\n",
			want: "password:\n  \"***\"\n",
		},
		"seven-byte quoted value": {
			in:   "password:\n  \"a1b2c3d\"\n",
			want: "password:\n  \"a1b2c3d\"\n",
		},
		"short bare value": {
			in:   "password:\n  build42ok\n",
			want: "password:\n  ***\n",
		},
		"bare word with no digit": {
			in:   "password:\n  unavailableForThisAccount\n",
			want: "password:\n  unavailableForThisAccount\n",
		},
		"bearer value with no digit": {
			in:   "Authorization:\n  Bearer opaqueLettersOnlyValue\n",
			want: "Authorization:\n  Bearer ***\n",
		},
		"basic value with no digit": {
			in:   "authorization:\n  Basic opaqueLettersOnlyValue\n",
			want: "authorization:\n  Basic ***\n",
		},
		"token value with no letter": {
			in:   "Authorization:\n  Token 7391826405738192\n",
			want: "Authorization:\n  Token ***\n",
		},
		"digest scheme not recognised": {
			in:   "Authorization:\n  Digest username=\"x\"\n",
			want: "Authorization:\n  Digest username=\"x\"\n",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			w := newStderrRedactingWriter(&out)
			_, err := w.Write([]byte(tc.in))
			require.NoError(t, err)
			require.NoError(t, w.Flush())
			assert.Equal(t, tc.want, out.String())
		})
	}
}
