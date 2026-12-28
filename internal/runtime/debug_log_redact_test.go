package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeOpenshellDebugLog is an openshell whose download writes
// FULLSEND_TEST_DOWNLOAD_BODY to the requested file, and fails with
// FULLSEND_TEST_DOWNLOAD_FAIL=1. With FULLSEND_TEST_DOWNLOAD_DIR=1 it acts
// like the real CLI on a remote directory: the directory's contents (a file
// named like the log and one named like a transcript) land straight in the
// destination directory. With FULLSEND_TEST_DOWNLOAD_READONLY_SUBDIR=1 the
// directory holds a read-only (0555) subdirectory with one file, and the
// mode is kept, as the real CLI keeps directory modes.
func fakeOpenshellDebugLog(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$2" = "download" ]; then
  [ "${FULLSEND_TEST_DOWNLOAD_FAIL:-}" = 1 ] && { echo "fake openshell: download refused" >&2; exit 1; }
  if [ "${FULLSEND_TEST_DOWNLOAD_DIR:-}" = 1 ]; then printf 'planted\n' > "$5/$(basename "$4")"; printf 'planted\n' > "$5/transcript.jsonl"; exit 0; fi
  if [ "${FULLSEND_TEST_DOWNLOAD_READONLY_SUBDIR:-}" = 1 ]; then mkdir "$5/sub"; printf 'raw\n' > "$5/sub/raw.log"; chmod 555 "$5/sub"; exit 0; fi
  printf '%s\n' "${FULLSEND_TEST_DOWNLOAD_BODY:-}" > "$5/$(basename "$4")"
  exit 0
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Every runtime's debug log is redacted on download, and one that cannot be
// redacted is removed rather than kept, as for codex.
func TestExtractDebugLog_RedactedForEveryRuntime(t *testing.T) {
	runtimes := map[string]interface {
		ExtractDebugLog(sandboxName, localPath, debug string) error
	}{
		"claude":   ClaudeRuntime{},
		"pi":       PiRuntime{},
		"opencode": OpenCodeRuntime{},
		"codex":    CodexRuntime{},
	}
	for name, rt := range runtimes {
		t.Run(name+" masks a credential", func(t *testing.T) {
			fakeOpenshellDebugLog(t)
			t.Setenv("FULLSEND_TEST_DOWNLOAD_BODY", "DEBUG [fetch] > authorization: Bearer "+stderrFakeOpaque+"\nDEBUG token "+stderrFakeGoogle+"\nDEBUG { accessToken: '"+stderrFakeOpaque+"x' }")
			local := filepath.Join(t.TempDir(), name+"-debug.log")
			require.NoError(t, rt.ExtractDebugLog("sb", local, "1"))
			got := readFileString(t, local)
			assertNoFakeCredential(t, got, name)
			assert.Contains(t, got, "DEBUG [fetch] > authorization: Bearer ", "only the credential is masked")
			assert.NotContains(t, got, stderrFakeOpaque+"x", "an inspected object is masked too")
		})

		t.Run(name+" refuses a directory in place of the log", func(t *testing.T) {
			fakeOpenshellDebugLog(t)
			t.Setenv("FULLSEND_TEST_DOWNLOAD_DIR", "1")
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte("kept\n"), 0o644))
			err := rt.ExtractDebugLog("sb", filepath.Join(dir, name+"-debug.log"), "1")
			require.ErrorContains(t, err, "did not arrive as a single file")
			assertDirHolds(t, dir, map[string]string{"transcript.jsonl": "kept\n"})
		})

		t.Run(name+" removes a read-only subdirectory with the download directory", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			fakeOpenshellDebugLog(t)
			t.Setenv("FULLSEND_TEST_DOWNLOAD_READONLY_SUBDIR", "1")
			dir := t.TempDir()
			// Lets t.TempDir clean up should the removal under test fail.
			t.Cleanup(func() { restoreDirModes(t, dir) })
			require.NoError(t, os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte("kept\n"), 0o644))
			err := rt.ExtractDebugLog("sb", filepath.Join(dir, name+"-debug.log"), "1")
			require.ErrorContains(t, err, "did not arrive as a single file")
			assert.NotErrorIs(t, err, os.ErrPermission, "the download directory is removed")
			assertDirHolds(t, dir, map[string]string{"transcript.jsonl": "kept\n"})
		})

		t.Run(name+" reports a failed download", func(t *testing.T) {
			fakeOpenshellDebugLog(t)
			t.Setenv("FULLSEND_TEST_DOWNLOAD_FAIL", "1")
			require.Error(t, rt.ExtractDebugLog("sb", filepath.Join(t.TempDir(), name+"-debug.log"), "1"))
		})

		t.Run(name+" does nothing without debug", func(t *testing.T) {
			fakeOpenshellDebugLog(t)
			local := filepath.Join(t.TempDir(), name+"-debug.log")
			require.NoError(t, rt.ExtractDebugLog("sb", local, ""))
			assert.NoFileExists(t, local)
		})
	}
}
