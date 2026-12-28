package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Fake credential values, assembled so the fixtures do not look like
// credentials to the secret scanners.
var (
	stderrFakeOpaque = "opq" + strings.Repeat("Q7w", 8) + "_end"
	stderrFakeGoogle = "ya29." + "c." + strings.Repeat("Kk2", 10)
)

// stderrDebugLines are the shapes debug switches print credentials in.
func stderrDebugLines() map[string]string {
	tok := stderrFakeOpaque
	return map[string]string{
		"auth library accessToken":   `{"accessToken":"` + tok + `","expiresIn":3599}`,
		"auth library access_token":  `{"access_token":"` + tok + `","token_type":"Bearer"}`,
		"auth library inspect":       `{ access_token: '` + tok + `', expires_in: 3599 }`,
		"auth library inspect camel": `{ accessToken: '` + tok + `', expiresIn: 3599 }`,
		"curl header":                `curl -X POST -H "Authorization: Bearer ` + tok + `" https://example.invalid/v1/messages`,
		"node http inspect":          `HTTP 12: outgoing { authorization: 'Bearer ` + tok + `', host: 'example.invalid' }`,
		"json authorization":         `{"authorization":"Bearer ` + tok + `"}`,
		"google token":               `refreshed ` + stderrFakeGoogle,
	}
}

func assertNoFakeCredential(t *testing.T, out, msg string) {
	t.Helper()
	assert.NotContains(t, out, stderrFakeOpaque, msg)
	assert.NotContains(t, out, stderrFakeGoogle, msg)
}

func TestStderrRedactingWriter_MasksEachForm(t *testing.T) {
	for name, line := range stderrDebugLines() {
		var out bytes.Buffer
		w := newStderrRedactingWriter(&out)
		n, err := w.Write([]byte(line + "\n"))
		require.NoError(t, err)
		assert.Equal(t, len(line)+1, n, name)
		assertNoFakeCredential(t, out.String(), name)
		assert.True(t, strings.HasSuffix(out.String(), "\n"), name)
	}
}

func TestStderrRedactingWriter_OrdinaryTextUntouched(t *testing.T) {
	text := "Running tests in internal/runtime\n" +
		"warning: model claude-opus-5-5 is slow\n" +
		"{ status: 'running', max_tokens: 4096 }\n" +
		"\n"
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	_, err := w.Write([]byte(text))
	require.NoError(t, err)
	require.NoError(t, w.Flush())
	assert.Equal(t, text, out.String())
}

// A token split across writes is masked: nothing is written until its
// line ends.
func TestStderrRedactingWriter_BuffersPartialLines(t *testing.T) {
	line := "Authorization: Bearer " + stderrFakeOpaque + "\nnext"
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	for i := 0; i < len(line); i += 5 {
		_, err := w.Write([]byte(line[i:min(i+5, len(line))]))
		require.NoError(t, err)
	}
	assert.Equal(t, "Authorization: Bearer opqQ...\n", out.String(), "the partial last line is held")
	require.NoError(t, w.Flush())
	assert.Equal(t, "Authorization: Bearer opqQ...\nnext", out.String())
	require.NoError(t, w.Flush(), "a second Flush writes nothing")
	assert.Equal(t, "Authorization: Bearer opqQ...\nnext", out.String())
}

func TestStderrRedactingWriter_FlushMasksUnterminatedLine(t *testing.T) {
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	_, err := w.Write([]byte(`{"access_token":"` + stderrFakeOpaque + `"`))
	require.NoError(t, err)
	assert.Empty(t, out.String())
	require.NoError(t, w.Flush())
	assert.NotEmpty(t, out.String())
	assertNoFakeCredential(t, out.String(), "flushed tail")
}

// A line past the limit with no newline is written in chunks cut at
// whitespace outside any match, so a token inside it stays whole and is
// masked.
func TestStderrRedactingWriter_LongLineChunked(t *testing.T) {
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	w.max, w.overlap = 64, 16
	words := strings.Repeat("word ", 20) + stderrFakeGoogle + " " + strings.Repeat("tail ", 20)
	_, err := w.Write([]byte(words))
	require.NoError(t, err)
	assert.NotEmpty(t, out.String(), "past the limit a chunk is written without a newline")
	assert.LessOrEqual(t, len(words)-out.Len(), 64+16+len(stderrFakeGoogle), "at most about one limit stays buffered")
	require.NoError(t, w.Flush())
	assertNoFakeCredential(t, out.String(), "chunked line")
	assert.Equal(t, 20, strings.Count(out.String(), "word "))
	assert.Equal(t, 20, strings.Count(out.String(), "tail"))
}

// With no whitespace to cut at, the chunk is cut at the limit.
func TestStderrRedactingWriter_LongLineNoWhitespace(t *testing.T) {
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	w.max, w.overlap = 32, 0
	_, err := w.Write([]byte(strings.Repeat("x", 100)))
	require.NoError(t, err)
	assert.Equal(t, 96, out.Len(), "three chunks of the limit are written")
	require.NoError(t, w.Flush())
	assert.Equal(t, strings.Repeat("x", 100), out.String())
}

// A newline past the limit is handled like an unterminated long line.
func TestStderrRedactingWriter_NewlinePastLimit(t *testing.T) {
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	w.max, w.overlap = 16, 0
	_, err := w.Write([]byte(strings.Repeat("y", 40) + "\nok\n"))
	require.NoError(t, err)
	require.NoError(t, w.Flush())
	assert.Equal(t, strings.Repeat("y", 40)+"\nok\n", out.String())
}

type stderrFailingWriter struct{}

func (stderrFailingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// A write error is reported, but the input is still consumed in full.
func TestStderrRedactingWriter_WriteError(t *testing.T) {
	w := newStderrRedactingWriter(stderrFailingWriter{})
	n, err := w.Write([]byte("a line\n"))
	assert.Equal(t, 7, n)
	require.Error(t, err)

	w = newStderrRedactingWriter(stderrFailingWriter{})
	w.max, w.overlap = 4, 0
	n, err = w.Write([]byte("abcdefgh"))
	assert.Equal(t, 8, n)
	require.Error(t, err)

	w = newStderrRedactingWriter(stderrFailingWriter{})
	_, err = w.Write([]byte("tail"))
	require.NoError(t, err)
	require.Error(t, w.Flush())
}

// stderrWiringPayload is what each wiring test's fake CLI writes to stderr:
// complete lines and an unterminated tail, so Flush after Wait is exercised.
func stderrWiringPayload() string {
	return `HTTP 12: outgoing { authorization: 'Bearer ` + stderrFakeOpaque + `' }` + "\n" +
		`{"accessToken":"` + stderrFakeGoogle + `"`
}

// stderrWiringEcho is the fake openshell's shell line that writes
// FULLSEND_TEST_AGENT_STDERR (set to the payload by setStderrWiringPayload) to
// stderr.
func stderrWiringEcho() string {
	return `printf '%s' "${FULLSEND_TEST_AGENT_STDERR:-}" >&2`
}

func setStderrWiringPayload(t *testing.T) {
	t.Setenv("FULLSEND_TEST_AGENT_STDERR", stderrWiringPayload())
}

func assertStderrWired(t *testing.T, got string) {
	t.Helper()
	assertNoFakeCredential(t, got, "the CLI's stderr reaches os.Stderr masked")
	assert.Contains(t, got, "HTTP 12: outgoing { authorization: ", "ordinary text still reaches os.Stderr")
	assert.Contains(t, got, `{"accessToken":`, "the unterminated tail is flushed")
}

func TestClaudeRun_StderrRedacted(t *testing.T) {
	const name = "claude-stderr-redact"
	t.Cleanup(func() { forgetClaudeHookDigests(name) })
	recordClaudeHookDigests(name, claudeHookDigests{HooksJSON: "x", HookScripts: map[string]string{}})
	setStderrWiringPayload(t)
	stubDir := t.TempDir()
	script := "#!/bin/sh\n" + stderrWiringEcho() + "\nexit 97\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", stubDir)

	var exitCode int
	got := captureStderr(t, func() {
		exitCode, _ = ClaudeRuntime{}.Run(context.Background(), RunParams{
			SandboxName:       name,
			AgentBaseName:     "agent",
			RepoDir:           "/sandbox/workspace/repo",
			HooksSettingsPath: security.SandboxHooksSettings,
			Timeout:           10 * time.Second,
		}, ui.New(io.Discard), time.Now(), &RunMetrics{})
	})
	assert.Equal(t, claudeHooksMissingExit, exitCode)
	assertStderrWired(t, got)
}

func TestPiRun_StderrRedacted(t *testing.T) {
	t.Setenv("FULLSEND_PI_MODEL", "")
	setStderrWiringPayload(t)
	work := t.TempDir()
	store := filepath.Join(work, "store")
	fakeOpenshellPi(t, filepath.Join(work, "openshell.log"), store, "/dev/null")
	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{}}}
	require.NoError(t, PiRuntime{}.Bootstrap(piHooksBootstrapInput{
		bootstrapInput: bootstrapInput{sandboxName: "sb", agentPath: writeAgentFile(t, testAgentDef), agentName: "triage"},
		hooks:          security.SandboxHookConfigFromHarness(h),
	}))
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    cat\ *) f=$(printf '%s' "${last#cat }" | tr -d "'" | tr '/' '_'); cat '` + store + `'/"$f"; exit $? ;;
    *"exit 97"*) ` + stderrWiringEcho() + `; exit 97 ;;
  esac
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var exit int
	got := captureStderr(t, func() {
		exit, _ = PiRuntime{}.Run(context.Background(), RunParams{
			SandboxName: "sb", RepoDir: "/r", Timeout: 30 * time.Second, HooksSettingsPath: "/sandbox/claude-config/hooks.json",
			OnEvent: func(AgentEvent) {},
		}, ui.New(io.Discard), time.Now(), &RunMetrics{})
	})
	assert.Equal(t, piHooksMissingExit, exit)
	assertStderrWired(t, got)
}

// codexStderrDrops still sees the raw text: the drop marker on the same
// stream is counted.
func TestCodexRun_StderrRedacted(t *testing.T) {
	t.Setenv("FULLSEND_TEST_CODEX_DROP", "1")
	setStderrWiringPayload(t)
	var out string
	var exit int
	got := captureStderr(t, func() {
		_, exit, out, _ = runCodexWithChildren(t, "collab_spawn.ndjson", false, 4)
	})
	assert.Equal(t, 0, exit)
	assertStderrWired(t, got)
	assert.Contains(t, out, "! codex dropped 1 stream notification(s) under backpressure")
}

func TestOpenCodeRun_StderrRedacted(t *testing.T) {
	t.Setenv(openCodeProviderEnv, "")
	setStderrWiringPayload(t)
	fixture := filepath.Join(t.TempDir(), "stream.jsonl")
	require.NoError(t, os.WriteFile(fixture, []byte(`{"type":"text","timestamp":2,"sessionID":"s1","part":{"text":"all done"}}`+"\n"), 0o644))
	sb := fakeOpenshellOpenCodeStream(t, fixture)

	var exit int
	var err error
	got := captureStderr(t, func() {
		exit, err = OpenCodeRuntime{}.Run(context.Background(), RunParams{
			SandboxName:   sb,
			AgentBaseName: "triage",
			Model:         "opus",
			RepoDir:       "/sandbox/workspace/repo",
			Timeout:       30 * time.Second,
			OnEvent:       func(AgentEvent) {},
		}, ui.New(io.Discard), time.Now(), &RunMetrics{})
	})
	require.NoError(t, err)
	assert.Equal(t, 1, exit, "a stream with no step_finish fails the run; stderr is flushed anyway")
	assertStderrWired(t, got)
}

// The fallback watcher stays outside the redactor and sees the raw text.
func TestOpenCodeFallbackWatcher_OutsideRedactor(t *testing.T) {
	var out bytes.Buffer
	red := newStderrRedactingWriter(&out)
	f := &openCodeFallbackWatcher{w: red}
	_, err := f.Write([]byte("x " + openCodeAgentFallbackMarker + " Authorization: Bearer " + stderrFakeOpaque + "\n"))
	require.NoError(t, err)
	assert.True(t, f.fellBack)
	assertNoFakeCredential(t, out.String(), "fallback line")
}

// stderrRandomToken returns n characters of [A-Za-z0-9._-] from a fixed seed,
// so the fixture is an opaque value with no known prefix.
func stderrRandomToken(n int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"
	r := rand.New(rand.NewSource(8))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

// writeInPieces writes text to w in pieces of varying size.
func writeInPieces(t *testing.T, w *stderrRedactingWriter, text string, piece int) {
	t.Helper()
	for i, k := 0, 0; i < len(text); k++ {
		n := min(piece+k%7, len(text)-i)
		_, err := w.Write([]byte(text[i : i+n]))
		require.NoError(t, err)
		i += n
	}
	require.NoError(t, w.Flush())
}

// assertTokenMasked checks that no part of tok past the four characters
// the mask keeps reaches out.
func assertTokenMasked(t *testing.T, out, tok, msg string) {
	t.Helper()
	assert.NotContains(t, out, tok, msg)
	for i := 4; i+12 <= len(tok); i += 6 {
		require.NotContains(t, out, tok[i:i+12], "%s: a piece of the token at %d survives", msg, i)
	}
}

// A credential the chunk cut would split, with no whitespace near the cut
// (or only the whitespace inside the header), is still masked whole: the cut
// moves out of the match. Every cut position across the match is tried, with
// the writer's own look-ahead (stderrRedactOverlap) past a small chunk.
func TestStderrRedactingWriter_CutNeverSplitsAMatch(t *testing.T) {
	tok := stderrRandomToken(64)
	// A bare Google access token, which only a prefix pattern matches.
	googleTok := strings.ReplaceAll(stderrRandomToken(64), ".", "g")
	const size = 256
	overlap := stderrRedactOverlap
	toks := map[string]string{"google token": googleTok}
	for name, cred := range map[string]string{
		"google token":  "ya29." + googleTok,
		"bearer header": "Authorization: " + "Bearer " + tok,
		"x-api-key":     "x-api-key:" + tok,
		"inspect":       "{accessToken:'" + tok + "'}",
	} {
		tok := tok
		if v, ok := toks[name]; ok {
			tok = v
		}
		for off := 0; off <= len(cred); off++ {
			text := strings.Repeat("w", size-off) + cred + "," + strings.Repeat("z", size+overlap)
			var out bytes.Buffer
			w := newStderrRedactingWriter(&out)
			w.max, w.overlap = size, overlap
			writeInPieces(t, w, text, 50)
			assertTokenMasked(t, out.String(), tok, name)
			assert.True(t, strings.HasPrefix(out.String(), strings.Repeat("w", size-off)+cred[:4]), "%s at %d: the text before the match is kept", name, off)
			assert.True(t, strings.HasSuffix(out.String(), strings.Repeat("z", size+overlap)), "%s at %d: the text after the match is kept", name, off)
		}
	}
}

// The same at the writer's real chunk size: the token sits exactly across
// the stderrRedactMaxLine cut.
func TestStderrRedactingWriter_CutNeverSplitsAMatchAtDefaultSize(t *testing.T) {
	tok := stderrRandomToken(64)
	cred := "Authorization: " + "Bearer " + tok
	text := strings.Repeat("x", stderrRedactMaxLine-len(cred)/2) + cred + strings.Repeat("z", stderrRedactOverlap*3)
	var out bytes.Buffer
	w := newStderrRedactingWriter(&out)
	writeInPieces(t, w, text, 64<<10)
	assertTokenMasked(t, out.String(), tok, "default size")
}

// Clean text is written byte for byte, whatever the chunking.
func TestStderrRedactingWriter_CleanTextByteIdentical(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	const alphabet = "abcdefghij ABCDEFGHIJ0123456789.,:;{}()[]'\"\t\r/=_-"
	b := make([]byte, 20000)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	noNewline := string(b)
	withNewlines := strings.ReplaceAll(noNewline, ";", "\n")
	for name, tc := range map[string]struct {
		text          string
		size, overlap int
	}{
		"long line, small chunks": {noNewline, 256, 128},
		"long line, no overlap":   {noNewline, 300, 0},
		"lines, small chunks":     {withNewlines, 64, 32},
		"long line, default size": {strings.Repeat(noNewline, 60), stderrRedactMaxLine, stderrRedactOverlap},
	} {
		var out bytes.Buffer
		w := newStderrRedactingWriter(&out)
		w.max, w.overlap = tc.size, tc.overlap
		writeInPieces(t, w, tc.text, 97)
		require.Equal(t, len(tc.text), out.Len(), name)
		assert.True(t, out.String() == tc.text, "%s: output differs from input", name)
	}
}

// stderrRedactCut moves the cut out of overlapping matches as one span, and
// past a match that starts the region and is longer than the chunk.
func TestStderrRedactCut(t *testing.T) {
	tok := stderrRandomToken(64)

	// A Google token inside a header: the header and the token match as two
	// overlapping spans; the cut goes before both.
	cred := "Authorization: " + "Bearer " + stderrFakeGoogle
	region := []byte(strings.Repeat("w", 40) + cred + "," + strings.Repeat("z", 100))
	assert.Equal(t, 40, stderrRedactCut(region, 60), "cut at the start of the merged span")

	// A match from the region's first byte, longer than the chunk: the cut
	// goes after it, so the chunk carries the whole match.
	cred = "x-api-key:" + tok
	region = []byte(cred + "," + strings.Repeat("z", 100))
	assert.Equal(t, len(cred), stderrRedactCut(region, 32), "cut at the end of a leading match")

	// Clean text keeps the plain cut: the last whitespace in the second half.
	assert.Equal(t, 21, stderrRedactCut([]byte(strings.Repeat("a", 20)+" "+strings.Repeat("b", 40)), 32))
	assert.Equal(t, 32, stderrRedactCut([]byte(strings.Repeat("c", 60)), 32))
}

// A size of 0 or less still yields progress, so the writer cannot loop.
func TestStderrRedactCut_ClampsTheSize(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 0, stderrRedactCut(nil, 32))
	assert.Equal(t, 1, stderrRedactCut([]byte("abc"), 0))
	assert.Equal(t, 1, stderrRedactCut([]byte("abc"), -5))
	assert.Equal(t, 3, stderrRedactCut([]byte("abc"), 10))
}
