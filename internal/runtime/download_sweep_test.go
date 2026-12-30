package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSweepDownloadLeftovers covers the working files a failed extraction
// can leave: they are removed from each directory given, a symlink among them
// is removed without following it, and everything else stays.
func TestSweepDownloadLeftovers(t *testing.T) {
	t.Parallel()

	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "host-file"), []byte("host\n"), 0o644))

	iterDir := t.TempDir()
	transcripts := filepath.Join(iterDir, "transcripts")
	require.NoError(t, os.Mkdir(transcripts, 0o755))
	for _, dir := range []string{iterDir, transcripts} {
		tmp := filepath.Join(dir, ".fullsend-download-123")
		require.NoError(t, os.Mkdir(tmp, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(tmp, "debug.log"), []byte("raw\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".triage-x.jsonl.fullsend-staging"), []byte("raw\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".agent-debug.log.redact-456"), []byte("raw\n"), 0o644))
	}
	require.NoError(t, os.Symlink(outside, filepath.Join(transcripts, ".fullsend-download-789")))
	// Names the patterns do not match.
	kept := map[string]string{
		"agent-debug.log":                 "log\n",
		"triage-x.jsonl":                  "transcript\n",
		".hidden":                         "other\n",
		"triage-x.jsonl.fullsend-staging": "not dot-prefixed\n",
	}
	for name, body := range kept {
		require.NoError(t, os.WriteFile(filepath.Join(transcripts, name), []byte(body), 0o644))
	}
	nested := filepath.Join(iterDir, "output")
	require.NoError(t, os.Mkdir(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, ".x.redact-1"), []byte("agent output\n"), 0o644))

	require.NoError(t, SweepDownloadLeftovers(iterDir, transcripts, filepath.Join(iterDir, "absent")))

	assertDirHolds(t, transcripts, kept)
	entries, err := os.ReadDir(iterDir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, []string{"transcripts", "output"}, names)
	assert.Equal(t, "agent output\n", readFileString(t, filepath.Join(nested, ".x.redact-1")),
		"a subdirectory is not descended into")
	assert.Equal(t, "host\n", readFileString(t, filepath.Join(outside, "host-file")),
		"a symlinked leftover is not followed")
}

func TestSweepDownloadLeftovers_ReportsFailures(t *testing.T) {
	t.Parallel()

	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o644))
	assert.Error(t, SweepDownloadLeftovers(notADir), "a path that cannot be listed is reported")

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".a.fullsend-staging"), nil, 0o644))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	require.NoError(t, os.Chmod(dir, 0o555))
	assert.ErrorIs(t, SweepDownloadLeftovers(dir), os.ErrPermission, "a leftover that cannot be removed is reported")
}

// restoreDirModes gives the owner full access to every directory under root,
// so t.TempDir can remove a tree a failing test left read-only.
func restoreDirModes(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

// A leftover holding a read-only subdirectory (download keeps directory
// modes) is removed whole.
func TestSweepDownloadLeftovers_RemovesReadOnlySubdirectories(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()
	t.Cleanup(func() { restoreDirModes(t, dir) })
	sub := filepath.Join(dir, ".fullsend-download-1", "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "raw.log"), []byte("raw\n"), 0o644))
	require.NoError(t, os.Chmod(sub, 0o555))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kept.log"), []byte("kept\n"), 0o644))

	before, err := os.Stat(dir)
	require.NoError(t, err)

	require.NoError(t, SweepDownloadLeftovers(dir))
	assertDirHolds(t, dir, map[string]string{"kept.log": "kept\n"})
	after, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, before.Mode(), after.Mode(), "the swept directory's own mode is unchanged")
}

// logLineNames are file names carrying text a CI runner reads as a workflow
// command: one after a newline, one anywhere in a line.
var logLineNames = []string{"x\n::stop-commands::k", "##[stop-commands]k"}

// assertOneSafeLogLine checks text is one line with no workflow-command
// prefix in it.
func assertOneSafeLogLine(t *testing.T, text string) {
	t.Helper()
	assert.NotContains(t, text, "\n", "the text stays on one line")
	assert.NotContains(t, text, "##[")
	assert.NotContains(t, text, "\n::")
}

// A leftover that cannot be removed is reported with its name escaped for a
// log line.
func TestSweepDownloadLeftovers_EscapesNamesInFailures(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	for _, name := range logLineNames {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "."+name+".fullsend-staging"), nil, 0o644))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		require.NoError(t, os.Chmod(dir, 0o555))
		err := SweepDownloadLeftovers(dir)
		require.ErrorIs(t, err, os.ErrPermission)
		assertOneSafeLogLine(t, err.Error())
		assert.Contains(t, err.Error(), "stop-commands", "the name is still shown")
	}
}

// A download directory that cannot be removed is reported with its path
// escaped for a log line, so the error a transcript or debug-log line prints
// stays one line.
func TestDownloadSingleRegularFile_EscapesPathsInRemovalFailures(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	for _, name := range logLineNames {
		dir := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.Mkdir(dir, 0o755))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		err := downloadRedactedDebugLogWith(func(_, _, dst string) error {
			require.NoError(t, os.Chmod(dir, 0o555))
			return errors.New("transfer cut")
		}, "sb", "/sandbox/workspace/debug.log", filepath.Join(dir, "agent-debug.log"))
		require.ErrorIs(t, err, os.ErrPermission)
		for _, part := range strings.Split(err.Error(), "\n") {
			if strings.HasPrefix(part, "transfer cut") || strings.HasPrefix(part, "downloading ") {
				continue
			}
			assertOneSafeLogLine(t, part)
		}
		assert.Equal(t, 1, strings.Count(err.Error(), "\n"), "only errors.Join's own separator: %q", err.Error())
	}
}

func TestIsDownloadLeftover(t *testing.T) {
	t.Parallel()
	for _, name := range []string{".fullsend-download-1", ".a.jsonl.fullsend-staging", ".a.log.redact-2"} {
		assert.True(t, IsDownloadLeftover(name), name)
	}
	for _, name := range []string{"fullsend-download-1", "a.jsonl.fullsend-staging", ".hidden", "agent-debug.log"} {
		assert.False(t, IsDownloadLeftover(name), name)
	}
}

func TestQuoteForLog(t *testing.T) {
	t.Parallel()
	for _, name := range logLineNames {
		got := QuoteForLog(name)
		assertOneSafeLogLine(t, got)
	}
	assert.Equal(t, `"plain/path"`, QuoteForLog("plain/path"))
	wrapped := logSafeError{&os.PathError{Op: "unlinkat", Path: "a\nb", Err: os.ErrPermission}}
	assert.ErrorIs(t, wrapped, os.ErrPermission)
	assert.Equal(t, `"unlinkat a b: permission denied"`, wrapped.Error())
}

// QuoteForLog breaks up "##[" but leaves "::" whole, and sanitizeOutput does
// the reverse. pathForLog, and logSafeError through it, break up both.
func TestPathForLog_BreaksBothWorkflowCommandForms(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"::warning file=x::evil", "##[warning]evil", "a::b##[c\nd"} {
		got := pathForLog(s)
		assert.NotContains(t, got, "::", s)
		assert.NotContains(t, got, "##[", s)
		assertOneSafeLogLine(t, got)

		wrapped := logSafeError{errors.New("open " + s + ": permission denied")}
		assert.NotContains(t, wrapped.Error(), "::", s)
		assert.NotContains(t, wrapped.Error(), "##[", s)
	}
	assert.Equal(t, `": :warning file=x: :evil"`, pathForLog("::warning file=x::evil"))
}
