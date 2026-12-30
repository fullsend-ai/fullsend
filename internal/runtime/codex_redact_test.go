package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// A credential-shaped value the shared pattern list masks. Split so this test
// file does not itself read as a leaked key to a scanner.
const codexTestSecret = "ghp_" + "0123456789abcdefghijklmnopqrstuvwxyzAB"

func TestCodexRedactJSONLine_MasksToolOutput(t *testing.T) {
	t.Parallel()

	line := []byte(`{"type":"item.completed","item":{"id":"item_4","type":"command_execution",` +
		`"command":"cat .env","aggregated_output":"GITHUB_TOKEN=` + codexTestSecret + `\n",` +
		`"exit_code":0,"status":"completed"}}`)

	got := codexRedactJSONLine(line)
	assert.NotContains(t, string(got), codexTestSecret,
		"the artifact must not carry a credential the hook chain masked for the model")

	var out map[string]any
	require.NoError(t, json.Unmarshal(got, &out))
	item := out["item"].(map[string]any)
	// Structure and the non-secret fields survive: the artifact is still a
	// parseable stream capture, which ParseTranscriptFile depends on.
	assert.Equal(t, "command_execution", item["type"])
	assert.Equal(t, "cat .env", item["command"])
	assert.Equal(t, "completed", item["status"])
	assert.Contains(t, item["aggregated_output"], "GITHUB_TOKEN=")
	// Numbers keep their literal form: without UseNumber a round trip through
	// float64 could re-emit exit_code or a token count in exponent form.
	assert.Contains(t, string(got), `"exit_code":0`)
}

func TestCodexRedactJSONLine_PassesCleanLinesThrough(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		`{"type":"thread.started","thread_id":"01a06320-1e52-7900-8fd9-dfe2f2a0cd4c"}`,
		`{"type":"turn.completed","usage":{"input_tokens":1200,"output_tokens":48}}`,
	} {
		var before, after any
		require.NoError(t, json.Unmarshal([]byte(line), &before))
		require.NoError(t, json.Unmarshal(codexRedactJSONLine([]byte(line)), &after))
		assert.Equal(t, before, after, "a line with nothing to redact must survive intact")
	}
	assert.Equal(t, "", string(codexRedactJSONLine([]byte(""))))
}

// A line that is not JSON is where a truncated or hostile payload would sit,
// so it is redacted as text rather than passed through untouched.
func TestCodexRedactJSONLine_RedactsNonJSON(t *testing.T) {
	t.Parallel()

	got := string(codexRedactJSONLine([]byte(`{"type":"item.completed","truncated ` + codexTestSecret)))
	assert.NotContains(t, got, codexTestSecret)
}

// A line with more than one JSON value, or text after its value, is
// redacted as text whole: re-encoding only the first value would drop the
// rest of the line, a secret in the rest included.
func TestCodexRedactJSONLine_KeepsTrailingContent(t *testing.T) {
	t.Parallel()

	for name, line := range map[string]string{
		"trailing text":       `{"type":"message"} token ` + codexTestSecret + ` kept`,
		"two values":          `{"type":"message"}{"text":"token ` + codexTestSecret + ` kept"}`,
		"secret in the first": `{"text":"token ` + codexTestSecret + `"} kept`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := string(codexRedactJSONLine([]byte(line)))
			assert.NotContains(t, got, codexTestSecret)
			assert.Contains(t, got, "kept", "nothing after the first value is dropped")
		})
	}
	// Trailing whitespace (a CRLF line ending) is not content: the line is
	// still re-encoded as JSON.
	assert.Equal(t, `{"type":"message"}`, string(codexRedactJSONLine([]byte(`{"type":"message"}`+" \r"))))
}

// registerTestSecret registers an opaque runtime secret whose text is unique
// to t. The registry is process-wide and has no unregister, so two tests
// sharing a value make results depend on run order: a generic "12345678"
// here once masked a token another test asserted on. prefix keeps a shape a
// test needs, such as a digit or literal prefix. A reset hook is deliberately
// not exported from internal/security: a function that empties the registry
// would be callable from production code, where it would switch redaction off.
func registerTestSecret(t *testing.T, prefix string) string {
	t.Helper()
	name := strings.NewReplacer("/", "-", " ", "-", "_", "-").Replace(t.Name())
	secret := prefix + "opaque-" + name
	require.True(t, security.RegisterRuntimeSecret(secret))
	return secret
}

// A registered secret written with JSON escapes is matched in every JSON
// value on a line, not only when the line holds one value: each value is
// decoded before it is redacted.
func TestCodexRedactJSONLine_RedactsEscapedSecretsInEveryValue(t *testing.T) {
	secret := registerTestSecret(t, "")
	escaped := `\u006f` + secret[1:]
	for name, line := range map[string]string{
		"first value, trailing text": `{"text":"` + escaped + `"} kept`,
		"second value":               `{"type":"message"} {"text":"` + escaped + `"}`,
		"only value":                 `{"text":"` + escaped + `"}`,
		"string after an object":     `{} "` + escaped + `"`,
		"string, then text":          `"` + escaped + `" kept`,
		"string between objects":     `{"a":1} "` + escaped + `" {"b":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := string(codexRedactJSONLine([]byte(line)))
			assert.NotContains(t, got, secret[1:])
		})
	}
}

// A registered secret that starts like a JSON number or literal is not split
// by the decoder: the text scan sees it whole, alone or after an object.
func TestCodexRedactJSONLine_DoesNotSplitSecretsAtPrimitives(t *testing.T) {
	var secrets []string
	for _, prefix := range []string{"123", "true", "null"} {
		secrets = append(secrets, registerTestSecret(t, prefix))
	}
	// The shared tail is deliberately NOT registered: if it were, the text
	// scan would mask it on its own and the test would pass even when the
	// decoder split the prefix off.
	tail := strings.TrimPrefix(secrets[0], "123")
	for _, secret := range secrets {
		for name, line := range map[string]string{
			"alone":                 secret,
			"after an object":       `{"type":"message"}` + secret,
			"after an object space": `{"type":"message"} ` + secret,
			"between objects":       `{"type":"message"}` + secret + `{"b":"y"}`,
		} {
			t.Run(secret[:4]+"/"+name, func(t *testing.T) {
				got := string(codexRedactJSONLine([]byte(line)))
				assert.NotContains(t, got, secret)
				assert.NotContains(t, got, tail, "the decoder did not take the prefix off and leave the tail")
			})
		}
	}
}

// A registered secret in an object key, written plainly or with JSON
// escapes, is masked too: codexRedactValue redacts values only.
func TestCodexRedactJSONLine_MasksSecretsInKeys(t *testing.T) {
	secret := registerTestSecret(t, "")
	for name, line := range map[string]string{
		"plain key":   `{"` + secret + `":1}`,
		"escaped key": `{"\u006f` + secret[1:] + `":1}`,
		"nested key":  `{"a":{"` + secret + `":"x"}} trailing`,
	} {
		t.Run(name, func(t *testing.T) {
			got := string(codexRedactJSONLine([]byte(line)))
			assert.NotContains(t, got, secret[1:])
			assert.Contains(t, got, "***")
		})
	}
}

// A key that is credential-shaped is masked on a line that is one JSON value
// too: keys are scanned, not only values.
func TestCodexRedactJSONLine_MasksTokenShapedKeys(t *testing.T) {
	t.Parallel()
	line := `{"toolUseResult":{"` + codexTestSecret + `":1}}`
	got := string(codexRedactJSONLine([]byte(line)))
	assert.NotContains(t, got, codexTestSecret)
	assert.Contains(t, got, `"toolUseResult"`, "ordinary keys survive")
}

// A value under a key that names a credential is masked even when it matches
// no pattern, and an ordinary key containing "auth" such as "author" is left
// alone: masking it would lose the sender a transcript parser reads.
func TestCodexRedactJSONLine_MasksValuesUnderSensitiveKeys(t *testing.T) {
	t.Parallel()
	for name, line := range map[string]string{
		"password":             `{"input":{"password":"hunter2hunter2"}}`,
		"authorization header": `{"headers":{"Authorization":"Bearer abcdefgh12345"}}`,
		"api key":              `{"x":{"api_key":"opaque-value-here"}}`,
		"nested refresh token": `{"a":{"b":{"refresh_token":"placeholder-refresh-value"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := string(codexRedactJSONLine([]byte(line)))
			assert.NotContains(t, got, "hunter2")
			assert.NotContains(t, got, "Bearer abcdefgh12345")
			assert.NotContains(t, got, "opaque-value-here")
			assert.NotContains(t, got, "placeholder-refresh-value")
			assert.Contains(t, got, "***")
		})
	}
	// The shared rule matches a word anywhere in the name, so a prefixed
	// credential field counts too.
	for name, line := range map[string]string{
		"github_token":           `{"github_token":"opaque-github-value"}`,
		"aws_secret_access_key":  `{"aws_secret_access_key":"opaque-aws-value"}`,
		"database_password":      `{"database_password":"opaque-db-value"}`,
		"x-authorization header": `{"x-authorization":"opaque-auth-value"}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := string(codexRedactJSONLine([]byte(line)))
			assert.NotContains(t, got, "opaque-")
			assert.Contains(t, got, "***")
		})
	}
	for name, line := range map[string]string{
		"author is not sensitive": `{"author":"somebody-long"}`,
		"authors is not either":   `{"authors":"several-people"}`,
		"short value":             `{"password":"short"}`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, line, string(codexRedactJSONLine([]byte(line))))
		})
	}
}

// The author exemption is narrow: it applies only when "author" is the whole
// reason a key looks sensitive. A key that names a credential on its own
// keeps its value masked, and a sender field keeps its value readable.
func TestSensitiveTranscriptKey_AuthorExemptionIsNarrow(t *testing.T) {
	t.Parallel()
	for _, k := range []string{
		"authorizer_token", "author_secret", "author_api_key", "authorization",
		"proxy-authorization", "password", "github_token", "database_password",
	} {
		assert.True(t, sensitiveTranscriptKey(k), "%s names a credential", k)
	}
	for _, k := range []string{"author", "authors", "author_id", "authored_by", "message", "role"} {
		assert.False(t, sensitiveTranscriptKey(k), "%s is not a credential", k)
	}
}

// End to end on a line: a credential-naming author key is masked while the
// sender field beside it survives. The values are opaque and unregistered,
// so only the key can drive the masking.
func TestCodexRedactJSONLine_MasksAuthorNamedCredentialKeys(t *testing.T) {
	t.Parallel()
	line := `{"author":"somebody-long-name","authorizer_token":"opaque-authorizer-value","author_secret":"opaque-authsec-value"}`
	got := string(codexRedactJSONLine([]byte(line)))
	assert.NotContains(t, got, "opaque-authorizer-value")
	assert.NotContains(t, got, "opaque-authsec-value")
	assert.Contains(t, got, "somebody-long-name", "the sender field is still readable")
}

// A registered secret that happens to be part of a JSON number is not
// replaced there: rewriting a number would leave invalid JSON, and the number
// is not a credential a reader can use.
func TestCodexRedactJSONLine_KeepsNumbersIntact(t *testing.T) {
	// Distinctive digits: the registry is process-wide, and a common value
	// such as "12345678" would also mask unrelated text in other tests.
	const secret = "864209753197531"
	require.True(t, security.RegisterRuntimeSecret(secret))
	line := `{"exit_code":` + secret + `}`
	assert.Equal(t, line, string(codexRedactJSONLine([]byte(line))))
}

// Two credential-shaped keys that mask to the same text both survive: a map
// keyed by the mask would keep only the last.
func TestCodexRedactJSONLine_KeepsCollidingKeysApart(t *testing.T) {
	t.Parallel()
	line := `{"` + codexTestSecret + `":1,"` + codexTestSecret + `x":2}`
	got := string(codexRedactJSONLine([]byte(line)))
	assert.NotContains(t, got, codexTestSecret)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &out))
	assert.Len(t, out, 2, "both entries survive, under distinct masked keys")
}

// A line past the parsers' line limit is redacted as text, not decoded: a
// single huge array would otherwise be expanded into memory.
func TestCodexRedactJSONLine_RedactsAnOversizeLineWithoutDecoding(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	// The object's keys are out of order: the text path keeps it as written,
	// while a decode would re-encode it in sorted order.
	b.WriteString(`["` + codexTestSecret + `",{"b":1,"a":2},`)
	for b.Len() <= maxTranscriptLineSize {
		b.WriteString("0,")
	}
	b.WriteString("0]")
	got := string(codexRedactJSONLine([]byte(b.String())))
	assert.NotContains(t, got, codexTestSecret)
	assert.Contains(t, got, `{"b":1,"a":2}`, "the line is not decoded or re-encoded")
	assert.True(t, strings.HasSuffix(got, "0,0]"), "the line is kept")
}

// An oversized line whose secret only a decode can see is held back whole:
// the raw text pass matches exact values, so a secret spelled as a JSON
// escape would otherwise reach the live output tee. The control case proves
// the registry drove it: an identically shaped value that is not registered,
// and matches no pattern, keeps its line.
func TestCodexRedactJSONLine_WithholdsAnOversizeLineHidingASecret(t *testing.T) {
	oversize := func(value string) []byte {
		var b strings.Builder
		b.WriteString(`{"text":"` + value + `","pad":"`)
		for b.Len() <= maxTranscriptLineSize {
			b.WriteString("x")
		}
		b.WriteString(`"}`)
		return []byte(b.String())
	}
	escaped := func(secret string) string { return `\u006f` + secret[1:] }

	t.Run("registered secret behind an escape is held back", func(t *testing.T) {
		secret := registerTestSecret(t, "")
		got := string(codexRedactJSONLine(oversize(escaped(secret))))
		assert.NotContains(t, got, secret[1:], "the escaped secret does not reach the stream")
		assert.Equal(t, codexWithheldLine, got)
	})

	// Not registered and matching no pattern: nothing to mask, so the line
	// is kept. Without this the test above could pass because a pattern
	// masked the value rather than the registry.
	t.Run("unregistered lookalike keeps its line", func(t *testing.T) {
		const lookalike = "opaque-zz-unregistered-control-value"
		got := string(codexRedactJSONLine(oversize(escaped(lookalike))))
		assert.Contains(t, got, lookalike[1:], "nothing matched, so the line is untouched")
		assert.NotEqual(t, codexWithheldLine, got)
	})

	// One copy spelled literally must not vouch for another copy spelled
	// with an escape: the text pass masks only the literal one, so the line
	// is held back on account of the escaped copy.
	t.Run("literal copy does not vouch for an escaped copy", func(t *testing.T) {
		secret := registerTestSecret(t, "")
		var b strings.Builder
		b.WriteString(`{"a":"` + secret + `","b":"` + escaped(secret) + `","pad":"`)
		for b.Len() <= maxTranscriptLineSize {
			b.WriteString("x")
		}
		b.WriteString(`"}`)
		got := string(codexRedactJSONLine([]byte(b.String())))
		assert.NotContains(t, got, escaped(secret), "the escaped copy does not reach the stream")
		assert.Equal(t, codexWithheldLine, got)
	})

	// Spelled literally, the text pass masks it in place, so the rest of
	// the line survives rather than being held back.
	t.Run("literal secret is masked in place", func(t *testing.T) {
		got := string(codexRedactJSONLine(oversize(codexTestSecret)))
		assert.NotContains(t, got, codexTestSecret)
		assert.NotEqual(t, codexWithheldLine, got)
		assert.Contains(t, got, `"pad"`, "the rest of the line is kept")
	})

	// Each secret is judged by its own spelling, not by the whole string:
	// an unrelated escape beside a literal secret does not hold the line
	// back.
	t.Run("literal secret beside an unrelated escape is masked in place", func(t *testing.T) {
		secret := registerTestSecret(t, "")
		got := string(codexRedactJSONLine(oversize(secret + ` then a \"quoted\" word`)))
		assert.NotContains(t, got, secret)
		assert.NotEqual(t, codexWithheldLine, got)
		assert.Contains(t, got, `\"quoted\" word`, "the rest of the string is kept")
		assert.Contains(t, got, `"pad"`, "the rest of the line is kept")
	})

	// Within one string, too, a literal copy does not vouch for an escaped
	// copy of the same secret.
	t.Run("literal copy does not vouch for an escaped copy in the same string", func(t *testing.T) {
		secret := registerTestSecret(t, "")
		got := string(codexRedactJSONLine(oversize(secret + " " + escaped(secret))))
		assert.NotContains(t, got, escaped(secret))
		assert.Equal(t, codexWithheldLine, got)
	})

	// A pattern whose context only an escape supplies is not matched by the
	// text pass: here the escaped newline is what lets the assignment match
	// at the start of a line.
	t.Run("pattern context spelled with an escape is held back", func(t *testing.T) {
		got := string(codexRedactJSONLine(oversize(`x\nAPI_TOKEN=zz-unregistered-assigned-value`)))
		assert.NotContains(t, got, "zz-unregistered-assigned-value")
		assert.Equal(t, codexWithheldLine, got)
	})
}

// A span the check cannot use counts as a miss, so the line is held back:
// one with no string in it, and one the text pass leaves undecodable.
func TestCodexTextPassMissesSecret_FailsClosed(t *testing.T) {
	secret := registerTestSecret(t, "")
	assert.True(t, codexTextPassMissesSecret([]byte(`, 12`)))
	assert.True(t, codexTextPassMissesSecret([]byte(`,"\`+secret+`"`)))
	assert.False(t, codexTextPassMissesSecret([]byte(`,"`+secret+`"`)))
}

// A string value under a key that names a credential is masked on an
// oversized line as the decode path masks it, whether or not the text pass
// could see the pair. The value is opaque and unregistered, so only the key
// can drive the masking. The escaped forms leaked before (fullsend#10705),
// and so did the literal pair once an escaped quote earlier on the line
// shifted where the text pass's json_field pattern matched.
func TestCodexRedactJSONLine_MasksSensitiveKeysOnAnOversizeLine(t *testing.T) {
	t.Parallel()
	const opaque = "zz-opaque-unregistered-field-value"
	oversize := func(prefix string) []byte {
		var b strings.Builder
		b.WriteString(prefix)
		b.WriteString(`,"pad":"`)
		for b.Len() <= maxTranscriptLineSize {
			b.WriteString("x")
		}
		b.WriteString(`"}`)
		return []byte(b.String())
	}
	for name, prefix := range map[string]string{
		"literal pair":                  `{"password":"` + opaque + `"`,
		"escaped quote in the value":    `{"password":"zz\"` + opaque + `"`,
		"escaped key":                   `{"pass` + "\\u0077" + `ord":"` + opaque + `"`,
		"nested authorization":          `{"headers":{"Authorization":"` + opaque + `"}`,
		"api key after a closed object": `{"a":{"b":1},"api_key":"` + opaque + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			got := codexRedactJSONLine(oversize(prefix))
			assert.NotContains(t, string(got), opaque)
			assert.NotContains(t, string(got), "fullsend_withheld", "the line is masked, not held back")
			assert.Contains(t, string(got), `"***"`)
			assert.True(t, json.Valid(got), "masking keeps the line valid JSON")
		})
	}
	// The escaped quotes in the first string make the text pass's json_field
	// pattern match from inside it, ending at the password key's opening
	// quote, so the pattern never sees the pair itself. (That stray match
	// also rewrites the brackets, so the line is not checked for validity.)
	t.Run("literal pair after a shifting quote", func(t *testing.T) {
		got := string(codexRedactJSONLine(oversize(
			`{"a":["\"token\": ",[[[[[[[[{"password":"` + opaque + `"}]]]]]]]]]`)))
		assert.NotContains(t, got, opaque)
		assert.NotContains(t, got, "fullsend_withheld", "the line is masked, not held back")
		assert.Contains(t, got, `"password":"***"`)
	})
	// Only a string in a key's value position is masked: the same text as an
	// array element, under an ordinary key, or after the sensitive key's
	// value has closed is left alone, as is a value too short to mask.
	for name, prefix := range map[string]string{
		"ordinary key":              `{"note":"` + opaque + `"`,
		"sensitive word as a value": `{"x":["password","` + opaque + `"]`,
		"key after a sensitive one": `{"password":{"a":1},"note":"` + opaque + `"`,
		"short value":               `{"password":"short","note":"` + opaque + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			got := string(codexRedactJSONLine(oversize(prefix)))
			assert.Contains(t, got, prefix, "the line is kept untouched")
		})
	}
}

// The live output tee is the path that reaches the oversize branch: Run
// writes the agent stream through codexRedactingWriter, and codexRedactFile
// refuses an oversized line before it gets there. An escaped secret on a
// line past the limit must not reach output.jsonl.
func TestCodexRedactingWriter_HoldsBackAnOversizeLineHidingASecret(t *testing.T) {
	secret := registerTestSecret(t, "")
	var b strings.Builder
	b.WriteString(`{"text":"\u006f` + secret[1:] + `","pad":"`)
	for b.Len() <= maxTranscriptLineSize {
		b.WriteString("x")
	}
	b.WriteString(`"}` + "\n")

	var sink bytes.Buffer
	w := newCodexRedactingWriter(&sink)
	_, err := w.Write([]byte(b.String()))
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	assert.NotContains(t, sink.String(), secret[1:], "the escaped secret does not reach output.jsonl")
	assert.Contains(t, sink.String(), "fullsend_withheld")
}

// A line that is one value of any type is still redacted as JSON: a secret
// written with JSON escapes in a top-level string is matched.
func TestCodexRedactJSONLine_RedactsASingleTopLevelString(t *testing.T) {
	secret := registerTestSecret(t, "")
	got := string(codexRedactJSONLine([]byte(`"\u006f` + secret[1:] + `"`)))
	assert.NotContains(t, got, secret[1:])
}

// The whitespace between values and the text after them are kept, and
// HTML characters are not escaped, so a re-encoded line does not grow.
func TestCodexRedactJSONLine_KeepsLayoutAndHTML(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		`{"a":"x"} {"b":"y"}`,
		`{"a":"x"}` + "\t" + `tail text`,
		`{"text":"<b>a & b</b>"}`,
	} {
		assert.Equal(t, line, string(codexRedactJSONLine([]byte(line))))
	}
}

func TestCodexRedactingWriter_HandlesSplitWrites(t *testing.T) {
	t.Parallel()

	var sink bytes.Buffer
	w := newCodexRedactingWriter(&sink)

	full := `{"type":"item.completed","item":{"type":"agent_message","text":"key ` +
		codexTestSecret + `"}}` + "\n" + `{"type":"turn.completed"}` + "\n"
	// Write it in awkward chunks: the tee gives whatever the reader produced,
	// which does not align with lines.
	for i := 0; i < len(full); i += 7 {
		end := min(i+7, len(full))
		n, err := w.Write([]byte(full[i:end]))
		require.NoError(t, err)
		assert.Equal(t, end-i, n, "the tee side must always report a full write")
	}
	require.NoError(t, w.Flush())

	out := sink.String()
	assert.NotContains(t, out, codexTestSecret)
	assert.Equal(t, 2, strings.Count(out, "\n"), "line framing must be preserved")
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var v any
		assert.NoError(t, json.Unmarshal([]byte(line), &v), "each line stays valid JSON: %s", line)
	}
}

func TestCodexRedactingWriter_FlushesAPartialLine(t *testing.T) {
	t.Parallel()

	var sink bytes.Buffer
	w := newCodexRedactingWriter(&sink)
	// A stream cut mid-line still has to leave a redacted tail behind.
	_, err := w.Write([]byte(`{"type":"item.completed","item":{"text":"` + codexTestSecret))
	require.NoError(t, err)
	assert.Empty(t, sink.String(), "nothing is written until the line is complete")

	require.NoError(t, w.Flush())
	assert.NotEmpty(t, sink.String())
	assert.NotContains(t, sink.String(), codexTestSecret)
	assert.NoError(t, w.Flush(), "flushing an empty buffer is a no-op")
}

func TestCodexRedactFile_RewritesRolloutInPlace(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "rollout-2026-09-02T10-00-00-abc.jsonl")
	body := `{"type":"session_meta","payload":{"id":"abc"}}` + "\n" +
		`{"type":"response_item","payload":{"output":"token ` + codexTestSecret + `"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))

	require.NoError(t, codexRedactFile(path))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(got), codexTestSecret)
	assert.Contains(t, string(got), "session_meta", "the rollout stays readable")
	assert.Equal(t, 2, strings.Count(string(got), "\n"))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the rewritten file is owner-only, whatever the download's mode")
}

// Compressed rollouts are no longer a redaction concern: ExtractTranscripts
// does not collect `.jsonl.zst` at all, because a plaintext file simply named
// that shipped as an artifact codexRedactFile then declined to rewrite.
// TestCodexExtractTranscripts_DownloadsRollouts asserts the exclusion.

// TestCodexRun_TeedOutputIsRedacted is the end-to-end half: the parser sees the
// original stream and the artifact on disk does not carry the secret.
func TestCodexRun_TeedOutputIsRedacted(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	storeDir := t.TempDir()
	r := CodexRuntime{}
	seedCodexManifest(t, storeDir, r, nil)

	fixture := filepath.Join(t.TempDir(), "leaky.jsonl")
	require.NoError(t, os.WriteFile(fixture, []byte(
		`{"type":"thread.started","thread_id":"t1"}`+"\n"+
			`{"type":"turn.started"}`+"\n"+
			`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"cat .env",`+
			`"aggregated_output":"GITHUB_TOKEN=`+codexTestSecret+`","exit_code":0,"status":"completed"}}`+"\n"+
			`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`+"\n"), 0o644))
	fakeOpenshellCodex(t, logPath, storeDir, "codex-cli 0.152.1", fixture)

	outPath := filepath.Join(t.TempDir(), "output.jsonl")
	metrics := &RunMetrics{}
	exit, err := r.Run(t.Context(), RunParams{
		SandboxName: "sb",
		RepoDir:     "/sandbox/workspace/repo",
		Model:       "gpt-5-mini",
		OutputPath:  outPath,
		Timeout:     time.Minute,
	}, ui.New(&bytes.Buffer{}), time.Now(), metrics)
	require.NoError(t, err)
	assert.Equal(t, 0, exit)
	// The parser still counted the tool call, so redaction happens on the tee
	// branch only and does not change what the run reports.
	assert.EqualValues(t, 1, metrics.ToolCalls.Load())

	got, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.NotContains(t, string(got), codexTestSecret)
	assert.Contains(t, string(got), "command_execution")

	// And the artifact is still a stream capture the verdict helper accepts.
	te, ok := CodexRuntime{}.ParseTranscriptFile(outPath)
	require.True(t, ok, "the redacted artifact must still parse as a codex stream")
	assert.False(t, te.IsError)
}

// failingWriter fails after n successful writes, standing in for a disk that
// fills up or a file closed under the tee.
type failingWriter struct {
	ok  int
	err error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.ok > 0 {
		f.ok--
		return len(p), nil
	}
	return 0, f.err
}

// The tee side of an io.TeeReader must report the full input as consumed even
// when the sink fails, or the read of an otherwise fine stream is aborted —
// but the error still has to reach the caller.
func TestCodexRedactingWriter_SurfacesSinkErrors(t *testing.T) {
	t.Parallel()

	sink := &failingWriter{err: errors.New("disk full")}
	w := newCodexRedactingWriter(sink)
	n, err := w.Write([]byte(`{"type":"turn.completed"}` + "\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk full")
	assert.Equal(t, len(`{"type":"turn.completed"}`)+1, n, "the tee side always reports a full write")

	// The same on the Flush path, where a partial line is written out.
	flushSink := &failingWriter{err: errors.New("closed")}
	fw := newCodexRedactingWriter(flushSink)
	_, err = fw.Write([]byte(`{"partial":`))
	require.NoError(t, err, "nothing is written until the line completes")
	require.Error(t, fw.Flush())
}

// A line that never ends is flushed at the cap rather than buffered forever:
// the writer is fed by a stream the agent's tool output reaches.
func TestCodexRedactingWriter_FlushesAtTheLineCap(t *testing.T) {
	t.Parallel()

	var sink bytes.Buffer
	w := newCodexRedactingWriter(&sink)
	// A small cap keeps the input small; the production cap is covered by
	// TestProgressLimitsDefaultToProductionSizes.
	w.maxLine = 8 << 10
	chunk := bytes.Repeat([]byte("a"), 1<<10)
	for range 8 {
		_, err := w.Write(chunk)
		require.NoError(t, err)
	}
	assert.Empty(t, sink.String(), "a partial line under the cap stays buffered")
	_, err := w.Write(chunk)
	require.NoError(t, err)
	assert.NotEmpty(t, sink.String(), "a newline-less stream must not buffer without bound")
	assert.Greater(t, sink.Len(), w.maxLine)
}

func TestCodexRedactValue_WalksArrays(t *testing.T) {
	t.Parallel()

	line := []byte(`{"type":"item.completed","item":{"type":"file_change","changes":` +
		`[{"path":"a.txt","kind":"add"},{"path":"tok ` + codexTestSecret + `","kind":"add"}]}}`)
	got := string(codexRedactJSONLine(line))
	assert.NotContains(t, got, codexTestSecret, "strings nested in arrays are redacted too")
	assert.Contains(t, got, "a.txt")
}

func TestCodexRedactFile_ReportsIOFailures(t *testing.T) {
	t.Parallel()

	assert.Error(t, codexRedactFile(filepath.Join(t.TempDir(), "absent.jsonl")))
	assert.Error(t, codexRedactTextFile(filepath.Join(t.TempDir(), "absent.log")))

	// A file with no trailing newline still round-trips.
	path := filepath.Join(t.TempDir(), "tail.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"k":"`+
		codexTestSecret+`"}}`), 0o644))
	require.NoError(t, codexRedactFile(path))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(got), codexTestSecret)
}

func TestCodexIsRolloutFile_ReportsAMissingFile(t *testing.T) {
	t.Parallel()

	assert.Error(t, codexIsRolloutFile(filepath.Join(t.TempDir(), "absent.jsonl")))
}

// A rollout is validated line by line, not just at its first: a planted file
// could otherwise open with one genuine envelope and carry anything after it
// into the run's artifacts.
func TestCodexIsRolloutFile_ValidatesEveryLine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
		return p
	}

	require.NoError(t, codexIsRolloutFile(write("all-good.jsonl",
		`{"type":"session_meta","payload":{}}`+"\n"+
			`{"type":"response_item","payload":{}}`+"\n"+
			`{"type":"event_msg","payload":{}}`+"\n")))

	err := codexIsRolloutFile(write("smuggled.jsonl",
		`{"type":"session_meta","payload":{}}`+"\n"+
			`{"type":"thread.started","thread_id":"t1"}`+"\n"))
	require.Error(t, err, "a genuine first line must not vouch for the rest")
	assert.Contains(t, err.Error(), "line 2")

	err = codexIsRolloutFile(write("junk-tail.jsonl",
		`{"type":"session_meta","payload":{}}`+"\n"+"not json\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "line 2")
}

func TestCodexReadRegular_RefusesAnOversizedArtifact(t *testing.T) {
	t.Parallel()

	// Sparse: the size is what matters, not the bytes.
	path := filepath.Join(t.TempDir(), "huge.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(codexMaxArtifactBytes+1))
	require.NoError(t, f.Close())

	_, err = codexReadRegular(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "artifact limit")

	require.Error(t, codexRedactFile(path))
	require.Error(t, codexIsRolloutFile(path))
}

// debugLogBody is a debug log carrying a credential the redaction masks.
const debugLogBody = "fetch GET /user\nAuthorization: token " + codexTestSecret + "\n"

// fakeDirectoryDownload stands in for the sandbox CLI downloading a remote
// path that is a directory: like `openshell sandbox download`, it unpacks the
// directory's contents straight into the destination directory (the directory
// of the localPath it is given), not into a subdirectory named after it.
func fakeDirectoryDownload(t *testing.T, contents map[string]string) downloadFunc {
	t.Helper()
	return func(_, _, dst string) error {
		for name, body := range contents {
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(dst), name), []byte(body), 0o644))
		}
		return nil
	}
}

// assertDirHolds checks dir holds exactly the given files with the given
// bodies: no temporary directory, nothing extra.
func assertDirHolds(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	got := map[string]string{}
	for _, e := range entries {
		require.True(t, e.Type().IsRegular(), "%s is not a regular file", e.Name())
		got[e.Name()] = readFileString(t, filepath.Join(dir, e.Name()))
	}
	assert.Equal(t, want, got)
}

func TestDownloadRedactedDebugLog_RedactsAndMovesIntoPlace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	localPath := filepath.Join(dir, "agent-debug.log")
	err := downloadRedactedDebugLogWith(func(_, remote, dst string) error {
		// The sandbox CLI is sent a fresh directory, not localPath's own.
		assert.NotEqual(t, dir, filepath.Dir(dst))
		assert.Equal(t, dir, filepath.Dir(filepath.Dir(dst)))
		assert.Equal(t, filepath.Base(remote), filepath.Base(dst))
		return os.WriteFile(dst, []byte(debugLogBody), 0o640)
	}, "sb", "/sandbox/workspace/debug.log", localPath)
	require.NoError(t, err)

	got := readFileString(t, localPath)
	assert.NotContains(t, got, codexTestSecret)
	assert.Contains(t, got, "fetch GET /user")
	info, err := os.Stat(localPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the redacted log is owner-only, whatever the download's mode")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temporary file or directory is left next to the log")
}

// The temporary download directory has a hidden name the sweep and the
// artifact copy both match.
func TestDownloadSingleRegularFile_TempDirNameIsAWorkingName(t *testing.T) {
	t.Parallel()

	var base string
	err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
		base = filepath.Base(filepath.Dir(dst))
		return os.WriteFile(dst, []byte(debugLogBody), 0o644)
	}, "sb", "/sandbox/workspace/debug.log", filepath.Join(t.TempDir(), "agent-debug.log"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(base, "."), "%q is hidden", base)
	assert.True(t, isDownloadLeftover(base), "%q matches downloadLeftoverPatterns", base)
}

// A transfer that fails after writing part of the log leaves nothing behind.
func TestDownloadRedactedDebugLog_FailedDownloadLeavesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
		require.NoError(t, os.WriteFile(dst, []byte(debugLogBody), 0o644))
		return errors.New("transfer cut")
	}, "sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
	require.ErrorContains(t, err, `downloading "/sandbox/workspace/debug.log": transfer cut`)
	assertDirHolds(t, dir, map[string]string{})
}

// A download that reports success but writes nothing (an empty directory at
// the remote path) is refused, and leaves nothing behind.
func TestDownloadRedactedDebugLog_RefusesAnEmptyDownload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	err := downloadRedactedDebugLogWith(fakeDirectoryDownload(t, nil),
		"sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
	require.ErrorContains(t, err, "did not arrive as a single file (0 entries)")
	assertDirHolds(t, dir, map[string]string{})
}

// A remote path that is a directory unpacks its contents into the
// destination. Whatever it holds — a file named like the log, a file named
// like another artifact, anything else — is refused and discarded, and the
// artifacts already in the directory stay as they were.
func TestDownloadRedactedDebugLog_RefusesADirectorySource(t *testing.T) {
	t.Parallel()

	const transcript = "agent-rollout.jsonl"
	tests := map[string]map[string]string{
		"an extra file only":         {"other.log": debugLogBody},
		"the same name plus extras":  {"debug.log": debugLogBody, transcript: debugLogBody, "other.log": debugLogBody},
		"an artifact name overwrite": {transcript: debugLogBody},
	}
	for name, contents := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, transcript), []byte("kept\n"), 0o644))
			err := downloadRedactedDebugLogWith(fakeDirectoryDownload(t, contents),
				"sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
			require.ErrorContains(t, err, "did not arrive as a single file")
			assertDirHolds(t, dir, map[string]string{transcript: "kept\n"})
		})
	}
}

// A directory whose only entry is a subdirectory named like the log is
// refused as not a regular file.
func TestDownloadRedactedDebugLog_RefusesANestedDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
		require.NoError(t, os.Mkdir(dst, 0o755))
		return os.WriteFile(filepath.Join(dst, "inner.log"), []byte(debugLogBody), 0o644)
	}, "sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
	require.ErrorContains(t, err, "not a regular file")
	assertDirHolds(t, dir, map[string]string{})
}

// A download that is a symlink is neither read nor written through: the file
// it points at stays as it was, and nothing is left behind.
func TestDownloadRedactedDebugLog_RefusesASymlink(t *testing.T) {
	t.Parallel()

	outside := filepath.Join(t.TempDir(), "host-file")
	require.NoError(t, os.WriteFile(outside, []byte(debugLogBody), 0o600))
	dir := t.TempDir()
	err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
		return os.Symlink(outside, dst)
	}, "sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
	require.ErrorContains(t, err, "not a regular file")

	assert.Equal(t, debugLogBody, readFileString(t, outside), "the symlink target is untouched")
	info, statErr := os.Stat(outside)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assertDirHolds(t, dir, map[string]string{})
}

// A log the redaction refuses is not kept.
func TestDownloadRedactedDebugLog_UnredactableLogIsNotKept(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
		f, err := os.Create(dst)
		require.NoError(t, err)
		require.NoError(t, f.Truncate(codexMaxArtifactBytes+1))
		return f.Close()
	}, "sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
	require.ErrorContains(t, err, "redacting debug.log")
	assert.ErrorContains(t, err, "artifact limit")
	assertDirHolds(t, dir, map[string]string{})
}

// The steps around the download report their own failures: a remote path
// with no file name (the download is not run), a destination directory that
// does not exist, and a final move onto a non-empty directory.
func TestDownloadRedactedDebugLog_ReportsSetupAndMoveFailures(t *testing.T) {
	t.Parallel()

	noDownload := func(_, _, _ string) error {
		t.Error("the download must not run")
		return nil
	}
	dir := t.TempDir()
	for _, remote := range []string{"/", "/sandbox/..", "."} {
		err := downloadRedactedDebugLogWith(noDownload, "sb", remote, filepath.Join(dir, "agent-debug.log"))
		require.ErrorContains(t, err, "does not name a file", remote)
	}
	assertDirHolds(t, dir, map[string]string{})

	err := downloadRedactedDebugLogWith(noDownload, "sb", "/sandbox/workspace/debug.log",
		filepath.Join(dir, "absent", "agent-debug.log"))
	require.ErrorContains(t, err, "creating a download directory")

	blocker := filepath.Join(dir, "agent-debug.log")
	require.NoError(t, os.MkdirAll(filepath.Join(blocker, "child"), 0o755))
	err = downloadRedactedDebugLogWith(func(_, _, dst string) error {
		return os.WriteFile(dst, []byte(debugLogBody), 0o644)
	}, "sb", "/sandbox/workspace/debug.log", blocker)
	require.Error(t, err)
	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	require.Len(t, entries, 1, "only the directory in the way is left")
	assert.Equal(t, "agent-debug.log", entries[0].Name())
}

// A temporary directory that cannot be removed is reported together with the
// failure that caused the cleanup.
func TestDownloadRedactedDebugLog_ReportsRemovalFailure(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	// The directory's own mode is restored before removal, so the parent is
	// what blocks it.
	dir := t.TempDir()
	err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
		tmp := filepath.Dir(dst)
		require.NoError(t, os.WriteFile(dst, []byte(debugLogBody), 0o644))
		// Registered before the chmod, so a failing assertion below still
		// leaves a directory t.TempDir can remove.
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755); _ = os.Chmod(tmp, 0o755) })
		require.NoError(t, os.Chmod(tmp, 0o555))
		require.NoError(t, os.Chmod(dir, 0o555))
		return errors.New("transfer cut")
	}, "sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
	require.ErrorContains(t, err, "transfer cut")
	assert.ErrorIs(t, err, os.ErrPermission, "the failed removal is reported too")
}

// A redaction that cannot write its result reports that and leaves the file
// as it was.
func TestCodexRedactTextFile_ReportsAWriteFailure(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "agent-debug.log")
	require.NoError(t, os.WriteFile(path, []byte(debugLogBody), 0o644))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	require.NoError(t, os.Chmod(dir, 0o555))

	require.ErrorIs(t, codexRedactTextFile(path), os.ErrPermission)
	assert.Equal(t, debugLogBody, readFileString(t, path))
}

func TestCodexReadRegular_ReportsAnUnreadableFile(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}

	path := filepath.Join(t.TempDir(), "locked.log")
	require.NoError(t, os.WriteFile(path, []byte(debugLogBody), 0o000))
	_, err := codexReadRegular(path)
	assert.ErrorIs(t, err, os.ErrPermission)
}
