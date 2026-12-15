package runtime

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/security"
)

// transcriptTestOpaque is a registered runtime secret with no credential
// shape: only the registry can mask it.
const transcriptTestOpaque = "opaque-transcript-value-for-download-test"

// transcriptTestBody is a two-line JSONL transcript holding a
// credential-shaped token and the registered opaque value.
const transcriptTestBody = `{"type":"assistant","message":{"text":"token ` + codexTestSecret + `"}}` + "\n" +
	`{"type":"user","message":{"text":"value ` + transcriptTestOpaque + `"}}` + "\n"

// transcriptOversize is one byte past the artifact limit, so codexRedactFile
// refuses the file. The fake writes it sparse, so no data is written.
var transcriptOversize = strconv.Itoa(codexMaxArtifactBytes + 1)

func registerTranscriptTestOpaque(t *testing.T) {
	t.Helper()
	require.True(t, security.RegisterRuntimeSecret(transcriptTestOpaque))
}

// fakeOpenshellTranscriptBodies installs a fake "openshell" whose exec
// answers each command with the first matching arm's output, and whose
// download writes each remote basename's own body (or, for a body of
// transcriptOversize, a sparse file past the artifact limit), which
// fakeOpenshellTranscriptDownloads's single body cannot. Outputs and bodies
// are copied from files so no byte goes through shell quoting.
func fakeOpenshellTranscriptBodies(t *testing.T, execs []transcriptFakeExec, bodies map[string]string) {
	t.Helper()
	dataDir := t.TempDir()
	var execCases, dlCases strings.Builder
	for i, e := range execs {
		p := filepath.Join(dataDir, "exec-"+string(rune('a'+i)))
		require.NoError(t, os.WriteFile(p, []byte(e.output), 0o644))
		execCases.WriteString("    " + e.pattern + ") cat '" + p + "'; exit 0 ;;\n")
	}
	i := 0
	for base, body := range bodies {
		if body == transcriptOversize {
			dlCases.WriteString("    '" + base + `') dd if=/dev/null of="$5/$(basename "$4")" bs=1 seek=` + transcriptOversize + " 2>/dev/null ;;\n")
			continue
		}
		p := filepath.Join(dataDir, "body-"+string(rune('a'+i)))
		i++
		require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
		dlCases.WriteString("    '" + base + "') cp '" + p + `' "$5/$(basename "$4")" ;;` + "\n")
	}
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
` + execCases.String() + `  esac
  exit 0
fi
if [ "$2" = "download" ]; then
  mkdir -p "$5"
  case "$(basename "$4")" in
` + dlCases.String() + `  esac
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// assertRedactedTranscript checks a saved transcript: both values masked,
// the two lines kept, and the file owner-only.
func assertRedactedTranscript(t *testing.T, path string) {
	t.Helper()
	got := readFileString(t, path)
	assert.NotContains(t, got, codexTestSecret)
	assert.NotContains(t, got, transcriptTestOpaque)
	assert.Contains(t, got, `"value ***"`, "the registered value is replaced by the mask, not dropped")
	assert.Contains(t, got, `"type":"assistant"`, "the transcript stays readable")
	assert.Equal(t, 2, strings.Count(got, "\n"), "the line structure is kept")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestDownloadRedactedTranscript_RedactsAndMovesIntoPlace(t *testing.T) {
	registerTranscriptTestOpaque(t)
	dir := t.TempDir()
	localPath := filepath.Join(dir, "triage-session.jsonl")
	err := downloadRedactedTranscriptWith(func(_, _, dst string) error {
		return os.WriteFile(dst, []byte(transcriptTestBody), 0o644)
	}, "sb", "/sandbox/.claude/session.jsonl", localPath)
	require.NoError(t, err)
	assertRedactedTranscript(t, localPath)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temporary file or directory is left next to the transcript")
}

func TestDownloadRedactedTranscript_UnredactableTranscriptIsNotKept(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := downloadRedactedTranscriptWith(func(_, _, dst string) error {
		f, err := os.Create(dst)
		require.NoError(t, err)
		require.NoError(t, f.Truncate(codexMaxArtifactBytes+1))
		return f.Close()
	}, "sb", "/sandbox/.claude/session.jsonl", filepath.Join(dir, "triage-session.jsonl"))
	require.ErrorContains(t, err, "redacting session.jsonl")
	assert.ErrorContains(t, err, "artifact limit")
	assertDirHolds(t, dir, map[string]string{})
}

// The redaction error names the agent-chosen basename, and the caller
// prints it to the job log, so it carries no control character and no
// legacy "##[" workflow command, which the runner matches anywhere in a line.
func TestDownloadRedactedTranscript_ErrorIsSanitized(t *testing.T) {
	t.Parallel()
	const remote = "/sandbox/.claude/x\x1b[31m##[warning]x.jsonl"
	err := downloadRedactedTranscriptWith(func(_, _, dst string) error {
		f, err := os.Create(dst)
		require.NoError(t, err)
		require.NoError(t, f.Truncate(codexMaxArtifactBytes+1))
		return f.Close()
	}, "sb", remote, filepath.Join(t.TempDir(), "triage-x.jsonl"))
	require.ErrorContains(t, err, "artifact limit")
	assert.NotContains(t, err.Error(), "\x1b")
	assert.NotContains(t, err.Error(), "##[")
}

func TestClaudeExtractTranscripts_RedactsAtDownload(t *testing.T) {
	registerTranscriptTestOpaque(t)
	r := ClaudeRuntime{}
	fakeOpenshellTranscriptBodies(t,
		[]transcriptFakeExec{{pattern: `"find "*`, output: r.ConfigDir() + "/projects/w/good.jsonl\n" + r.ConfigDir() + "/projects/w/huge.jsonl\n"}},
		map[string]string{"good.jsonl": transcriptTestBody, "huge.jsonl": transcriptOversize},
	)
	out := filepath.Join(t.TempDir(), "transcripts")
	require.NoError(t, r.ExtractTranscripts("sb", "triage", out, ""))

	assertRedactedTranscript(t, filepath.Join(out, "triage-good.jsonl"))
	_, err := os.Lstat(filepath.Join(out, "triage-huge.jsonl"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a transcript that cannot be redacted is not kept")
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestOpenCodeExtractTranscripts_RedactsAtDownload(t *testing.T) {
	registerTranscriptTestOpaque(t)
	fakeOpenshellTranscriptBodies(t,
		[]transcriptFakeExec{{pattern: `*"echo found"*`, output: "found\n"}},
		map[string]string{filepath.Base(openCodeSandboxTranscriptPath()): transcriptTestBody},
	)
	out := filepath.Join(t.TempDir(), "transcripts")
	require.NoError(t, OpenCodeRuntime{}.ExtractTranscripts("sb", "triage", out, ""))
	assertRedactedTranscript(t, filepath.Join(out, "triage-"+openCodeOutputFile))
}

func TestOpenCodeExtractTranscripts_UnredactableTranscriptIsNotKept(t *testing.T) {
	fakeOpenshellTranscriptBodies(t,
		[]transcriptFakeExec{{pattern: `*"echo found"*`, output: "found\n"}},
		map[string]string{filepath.Base(openCodeSandboxTranscriptPath()): transcriptOversize},
	)
	out := filepath.Join(t.TempDir(), "transcripts")
	require.NoError(t, OpenCodeRuntime{}.ExtractTranscripts("sb", "triage", out, ""))
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	assert.Empty(t, entries, "a transcript that cannot be redacted is not kept")
}

func TestPiExtractTranscripts_RedactsAtDownload(t *testing.T) {
	registerTranscriptTestOpaque(t)
	r := PiRuntime{}
	usage := r.piAgentUsagePath() + piSubagentUsageReadSuffix
	sessions := r.piSessionsDir()
	fakeOpenshellTranscriptBodies(t,
		[]transcriptFakeExec{
			{pattern: `"if "*`, output: usage + "\n"},
			// Only the NUL-separated find is answered.
			{pattern: `"find "*"-print0"*`, output: sessions + "/w/root.jsonl\x00" + sessions + "/w/huge.jsonl\x00"},
		},
		map[string]string{
			filepath.Base(usage): transcriptTestBody,
			"root.jsonl":         transcriptTestBody,
			"huge.jsonl":         transcriptOversize,
		},
	)
	out := filepath.Join(t.TempDir(), "transcripts")
	require.NoError(t, r.ExtractTranscripts("sb", "triage", out, ""))

	assertRedactedTranscript(t, filepath.Join(out, piSubagentUsageLocalName("triage")))
	assertRedactedTranscript(t, filepath.Join(out, "triage-root.jsonl"))
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "a transcript that cannot be redacted is not kept")
}

// Each listed session path is checked before it is downloaded: a name with
// a line break is one path, not two, and is skipped like any path with a
// control character, outside the sessions dir, or with "..". Only the
// valid session is saved, and every rejected path counts as one skip.
func TestPiExtractTranscripts_RejectsUnsafeSessionPaths(t *testing.T) {
	r := PiRuntime{}
	sessions := r.piSessionsDir()
	tests := map[string]string{
		"newline":           sessions + "/x\n/etc/outside.jsonl",
		"carriage return":   sessions + "/x\r.jsonl",
		"escape":            sessions + "/x\x1b[31m.jsonl",
		"outside the dir":   "/etc/outside.jsonl",
		"parent-dir escape": sessions + "/../outside.jsonl",
	}
	for name, bad := range tests {
		t.Run(name, func(t *testing.T) {
			fakeOpenshellTranscriptBodies(t,
				[]transcriptFakeExec{{pattern: `"find "*"-print0"*`, output: bad + "\x00" + sessions + "/w/root.jsonl\x00"}},
				map[string]string{
					filepath.Base(bad): transcriptTestBody,
					"root.jsonl":       transcriptTestBody,
				},
			)
			logBuf := captureTranscriptLog(t)
			out := filepath.Join(t.TempDir(), "transcripts")
			require.NoError(t, r.ExtractTranscripts("sb", "triage", out, "quiet"))

			entries, err := os.ReadDir(out)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, "triage-root.jsonl", entries[0].Name())
			assert.Contains(t, logBuf.String(), "1 file(s) saved, 1 skipped")
		})
	}
}

// At the default level the skip line names the rejected path, sanitized:
// the agent chose it, and it reaches the job log.
func TestPiExtractTranscripts_RejectedPathIsSanitizedInTheLog(t *testing.T) {
	sessions := PiRuntime{}.piSessionsDir()
	bad := sessions + "/x\x1b[31m\n##[warning]y.jsonl"
	fakeOpenshellTranscriptBodies(t,
		[]transcriptFakeExec{{pattern: `"find "*"-print0"*`, output: bad + "\x00"}}, nil)
	logBuf := captureTranscriptLog(t)
	require.NoError(t, PiRuntime{}.ExtractTranscripts("sb", "triage", filepath.Join(t.TempDir(), "out"), ""))

	log := logBuf.String()
	assert.Contains(t, log, "path rejected")
	assert.NotContains(t, log, "\x1b")
	assert.Equal(t, 1, strings.Count(log, "\n"), "the rejected path does not break the skip line")
}

// No session listed, or only whitespace after the NULs, is "none found",
// not a skipped transcript.
func TestPiExtractTranscripts_NoSessionsListed(t *testing.T) {
	for name, output := range map[string]string{"empty": "", "NUL only": "\x00", "trailing newline": "\n"} {
		t.Run(name, func(t *testing.T) {
			fakeOpenshellTranscriptBodies(t, []transcriptFakeExec{{pattern: `"find "*"-print0"*`, output: output}}, nil)
			logBuf := captureTranscriptLog(t)
			require.NoError(t, PiRuntime{}.ExtractTranscripts("sb", "triage", filepath.Join(t.TempDir(), "out"), ""))
			assert.Contains(t, logBuf.String(), "No transcripts found")
			assert.NotContains(t, logBuf.String(), "Skipping")
		})
	}
}

// A trailing newline after the last NUL is not counted as a skip.
func TestPiExtractTranscripts_TrailingNewlineIsNotASkip(t *testing.T) {
	sessions := PiRuntime{}.piSessionsDir()
	fakeOpenshellTranscriptBodies(t,
		[]transcriptFakeExec{{pattern: `"find "*"-print0"*`, output: sessions + "/w/root.jsonl\x00\n"}},
		map[string]string{"root.jsonl": transcriptTestBody},
	)
	logBuf := captureTranscriptLog(t)
	require.NoError(t, PiRuntime{}.ExtractTranscripts("sb", "triage", filepath.Join(t.TempDir(), "out"), "quiet"))
	assert.Contains(t, logBuf.String(), "1 file(s) saved, 0 skipped")
}
