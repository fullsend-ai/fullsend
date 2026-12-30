package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// transcriptFakeExec is one `sandbox exec` arm of fakeOpenshellTranscriptDownloads:
// a command matching the shell case pattern prints output.
type transcriptFakeExec struct {
	pattern string
	output  string
}

// fakeOpenshellTranscriptDownloads installs a fake "openshell" on PATH for the
// transcript extractions. Every argv is logged to logPath. An exec whose last
// argument matches an arm prints that arm's output; any other exec prints
// nothing. A download of planted behaves like the real CLI on a directory
// source: plantedContents are unpacked straight into the destination
// directory (a value starting with symlinkEntryPrefix is a symlink to the
// rest of the value, copied as a symlink). Any other
// download writes body at the remote basename there.
func fakeOpenshellTranscriptDownloads(t *testing.T, logPath string, execs []transcriptFakeExec,
	planted string, plantedContents map[string]string, body string,
) {
	t.Helper()
	work := t.TempDir()
	plantedDir := filepath.Join(work, "planted")
	require.NoError(t, os.Mkdir(plantedDir, 0o755))
	for name, content := range plantedContents {
		if target, ok := strings.CutPrefix(content, symlinkEntryPrefix); ok {
			require.NoError(t, os.Symlink(target, filepath.Join(plantedDir, name)))
			continue
		}
		require.NoError(t, os.WriteFile(filepath.Join(plantedDir, name), []byte(content), 0o644))
	}
	bodyFile := filepath.Join(work, "body")
	require.NoError(t, os.WriteFile(bodyFile, []byte(body), 0o644))

	var arms strings.Builder
	for i, e := range execs {
		out := filepath.Join(work, "exec-"+string(rune('a'+i)))
		require.NoError(t, os.WriteFile(out, []byte(e.output), 0o644))
		arms.WriteString("    " + e.pattern + ") cat '" + out + "'; exit 0 ;;\n")
	}
	script := `#!/bin/sh
echo "$@" >> '` + logPath + `'
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
` + arms.String() + `  esac
  exit 0
fi
if [ "$2" = "download" ]; then
  if [ "$4" = '` + planted + `' ]; then
    cp -RP '` + plantedDir + `'/* "$5/"
  else
    cp '` + bodyFile + `' "$5/$(basename "$4")"
  fi
  exit 0
fi
exit 0
`
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// symlinkEntryPrefix marks a directory entry the fake creates as a symlink.
const symlinkEntryPrefix = "symlink:"

// plantedTranscriptContents is what a directory planted at a transcript path
// holds: a file under the listed name, one named like an existing transcript
// and one extra.
func plantedTranscriptContents(remoteBase string) map[string]string {
	return map[string]string{
		remoteBase:             "planted\n",
		"triage-earlier.jsonl": "planted\n",
		"extra.jsonl":          "planted\n",
	}
}

// outputWithEarlierTranscript is an output directory already holding a
// transcript the planted directory names.
func outputWithEarlierTranscript(t *testing.T) string {
	t.Helper()
	outDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "triage-earlier.jsonl"), []byte("kept\n"), 0o644))
	return outDir
}

// fakeTranscriptBody is a one-line transcript with a credential field whose
// value has no credential shape, so only its key gets it masked. Its keys are
// not in sorted order: redaction writes them back sorted, and
// assertFakeTranscript checks what it means, not the bytes.
const fakeTranscriptBody = `{"type":"message","api_token":"opaque-fake-transcript-value","message":{"stopReason":"stop","role":"assistant"}}` + "\n"

// assertFakeTranscript checks a saved copy of fakeTranscriptBody: one JSON
// line with the credential field masked and every other field intact.
func assertFakeTranscript(t *testing.T, path string) {
	t.Helper()
	data := readFileString(t, path)
	assert.Equal(t, 1, strings.Count(data, "\n"), "the line structure is kept")
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(data), &got), "the saved transcript is JSON")
	assert.Equal(t, map[string]any{
		"type":      "message",
		"api_token": "***",
		"message":   map[string]any{"role": "assistant", "stopReason": "stop"},
	}, got)
}

// assertOutputHolds checks an output directory from outputWithEarlierTranscript:
// the earlier transcript untouched and, beside it, exactly the named saved
// transcripts, each a redacted copy of fakeTranscriptBody.
func assertOutputHolds(t *testing.T, outDir string, saved ...string) {
	t.Helper()
	want := append([]string{"triage-earlier.jsonl"}, saved...)
	entries, err := os.ReadDir(outDir)
	require.NoError(t, err)
	var got []string
	for _, e := range entries {
		require.True(t, e.Type().IsRegular(), "%s is not a regular file", e.Name())
		got = append(got, e.Name())
	}
	assert.ElementsMatch(t, want, got)
	assert.Equal(t, "kept\n", readFileString(t, filepath.Join(outDir, "triage-earlier.jsonl")))
	for _, name := range saved {
		assertFakeTranscript(t, filepath.Join(outDir, name))
	}
}

// TestClaudeExtractTranscripts_RefusesADirectorySource covers a transcript
// path replaced with a directory: nothing it holds reaches outputDir, the
// earlier transcript is untouched, and the next transcript is still saved.
func TestClaudeExtractTranscripts_RefusesADirectorySource(t *testing.T) {
	dir := ClaudeRuntime{}.ConfigDir() + "/projects/-sandbox-workspace/"
	planted := dir + "aaaa.jsonl"
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	fakeOpenshellTranscriptDownloads(t, logPath, []transcriptFakeExec{
		{"find\\ *", planted + "\x00" + dir + "bbbb.jsonl\x00"},
	}, planted, plantedTranscriptContents("aaaa.jsonl"), fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, ClaudeRuntime{}.ExtractTranscripts("sb", "triage", outDir, ""))

	assertOutputHolds(t, outDir, "triage-bbbb.jsonl")
	// The config dir is shell-quoted, as pi's sessions dir is.
	assert.Contains(t, readFileString(t, logPath),
		"find "+shellQuote(ClaudeRuntime{}.ConfigDir())+" -type f -name '*.jsonl' -print0",
		"only regular files are listed")
}

// TestPiExtractTranscripts_RefusesADirectorySource covers the same for pi,
// for a session file and for the sub-agent usage file.
func TestPiExtractTranscripts_RefusesADirectorySource(t *testing.T) {
	r := PiRuntime{}
	sessions := r.piSessionsDir() + "/"
	planted := sessions + "aaaa.jsonl"
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	fakeOpenshellTranscriptDownloads(t, logPath, []transcriptFakeExec{
		{"find\\ *", planted + "\x00" + sessions + "bbbb.jsonl\x00"},
	}, planted, plantedTranscriptContents("aaaa.jsonl"), fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, r.ExtractTranscripts("sb", "triage", outDir, ""))

	assertOutputHolds(t, outDir, "triage-bbbb.jsonl")
	log := readFileString(t, logPath)
	assert.Contains(t, log, "find '"+r.piSessionsDir()+"' -type f -name '*.jsonl' -print0")
	// The usage-file probe asks for a regular, non-symlink, non-empty file.
	assert.Contains(t, log, "if [ -f '"+r.piAgentUsagePath()+piSubagentUsageReadSuffix+"' ] && [ ! -L ")
}

func TestPiExtractTranscripts_RefusesADirectoryUsageFile(t *testing.T) {
	r := PiRuntime{}
	usage := r.piAgentUsagePath() + piSubagentUsageReadSuffix
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	fakeOpenshellTranscriptDownloads(t, logPath, []transcriptFakeExec{
		{"if\\ *", usage + "\n"},
		{"find\\ *", r.piSessionsDir() + "/bbbb.jsonl\x00"},
	}, usage, plantedTranscriptContents(filepath.Base(usage)), fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, r.ExtractTranscripts("sb", "triage", outDir, ""))

	assertOutputHolds(t, outDir, "triage-bbbb.jsonl")
}

// TestOpenCodeExtractTranscripts_RefusesADirectorySource covers the tee'd
// stream path replaced with a directory after the existence check.
func TestOpenCodeExtractTranscripts_RefusesADirectorySource(t *testing.T) {
	remote := openCodeSandboxTranscriptPath()
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	fakeOpenshellTranscriptDownloads(t, logPath, []transcriptFakeExec{
		{`*"echo found"*`, "found\n"},
	}, remote, plantedTranscriptContents(filepath.Base(remote)), fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, OpenCodeRuntime{}.ExtractTranscripts("sb", "triage", outDir, ""))

	assertOutputHolds(t, outDir)
	q := shellQuote(remote)
	assert.Contains(t, readFileString(t, logPath), "test -f "+q+" && test ! -L "+q+" && echo found",
		"a symlink is not reported as the transcript")
}

// symlinkTranscriptSource returns a directory's contents that are exactly one
// symlink named remoteBase, to a runner file outside the output directory.
// It passes the entry count and name checks, so only the file-type check
// refuses it. It also returns the target, with its body.
func symlinkTranscriptSource(t *testing.T, remoteBase string) (map[string]string, string) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "runner-file")
	require.NoError(t, os.WriteFile(target, []byte("runner\n"), 0o600))
	return map[string]string{remoteBase: symlinkEntryPrefix + target}, target
}

// The transcript extractions keep only a regular file: a symlink arriving
// under the expected name is refused, and its target is left as it was.
func TestClaudeExtractTranscripts_RefusesASymlinkArrival(t *testing.T) {
	dir := ClaudeRuntime{}.ConfigDir() + "/projects/-sandbox-workspace/"
	listed := dir + "aaaa.jsonl"
	contents, target := symlinkTranscriptSource(t, "aaaa.jsonl")
	fakeOpenshellTranscriptDownloads(t, filepath.Join(t.TempDir(), "openshell.log"), []transcriptFakeExec{
		{"find\\ *", listed + "\x00" + dir + "bbbb.jsonl\x00"},
	}, listed, contents, fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, ClaudeRuntime{}.ExtractTranscripts("sb", "triage", outDir, ""))
	assertOutputHolds(t, outDir, "triage-bbbb.jsonl")
	assert.Equal(t, "runner\n", readFileString(t, target))
}

func TestPiExtractTranscripts_RefusesASymlinkArrival(t *testing.T) {
	r := PiRuntime{}
	sessions := r.piSessionsDir() + "/"
	listed := sessions + "aaaa.jsonl"
	contents, target := symlinkTranscriptSource(t, "aaaa.jsonl")
	fakeOpenshellTranscriptDownloads(t, filepath.Join(t.TempDir(), "openshell.log"), []transcriptFakeExec{
		{"find\\ *", listed + "\x00" + sessions + "bbbb.jsonl\x00"},
	}, listed, contents, fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, r.ExtractTranscripts("sb", "triage", outDir, ""))
	assertOutputHolds(t, outDir, "triage-bbbb.jsonl")
	assert.Equal(t, "runner\n", readFileString(t, target))
}

func TestOpenCodeExtractTranscripts_RefusesASymlinkArrival(t *testing.T) {
	remote := openCodeSandboxTranscriptPath()
	contents, target := symlinkTranscriptSource(t, filepath.Base(remote))
	fakeOpenshellTranscriptDownloads(t, filepath.Join(t.TempDir(), "openshell.log"), []transcriptFakeExec{
		{`*"echo found"*`, "found\n"},
	}, remote, contents, fakeTranscriptBody)

	outDir := outputWithEarlierTranscript(t)
	require.NoError(t, OpenCodeRuntime{}.ExtractTranscripts("sb", "triage", outDir, ""))
	assertOutputHolds(t, outDir)
	assert.Equal(t, "runner\n", readFileString(t, target))
}
