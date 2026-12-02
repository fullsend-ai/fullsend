package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keepHistoryDeprecationNotice is the stderr line the three posting doors
// print while --keep-history is still a deprecated, warned no-op. The
// cleanup (#9517) removes it together with the machinery behind the flag:
// whichever way the PR decides — the flag removed, or kept as a hidden
// no-op so generated post-scripts and pinned callers are not rejected —
// this line must never print again.
const keepHistoryDeprecationNotice = "warning: --keep-history is deprecated"

// withKeepHistory appends an explicit --keep-history to base args without
// touching base.
func withKeepHistory(base []string) []string {
	return append(append([]string{}, base...), "--keep-history=false")
}

// withFullsendDir appends an explicit --fullsend-dir to base args without
// touching base.
func withFullsendDir(base []string) []string {
	return append(append([]string{}, base...), "--fullsend-dir", "/legacy")
}

// runKeepHistoryDoor executes door with args and returns its error and
// stderr. Usage and cobra's error printing are silenced so the assertions
// see the flag decision itself.
func runKeepHistoryDoor(t *testing.T, door *cobra.Command, args ...string) (error, string) {
	t.Helper()
	door.SilenceUsage = true
	door.SilenceErrors = true
	door.SetArgs(args)
	var stderr strings.Builder
	door.SetErr(&stderr)
	return door.Execute(), stderr.String()
}

// requireLegacyNoOpFlag pins #9517's settled choice for a legacy flag: it
// must exist and be hidden. The shims exist because post-scripts generated
// before #9334 pass --keep-history=false unconditionally under
// `set -euo pipefail` (and external callers pass --fullsend-dir), so
// deleting a shim breaks those runs; removing one must fail these tests
// first, not slip through a nil lookup.
func requireLegacyNoOpFlag(t *testing.T, cmd *cobra.Command, name string) {
	t.Helper()
	flag := cmd.Flags().Lookup(name)
	require.NotNil(t, flag, "--%s must stay a hidden no-op: deleting the shim breaks pre-#9334 generated post-scripts and pinned callers (#9517)", name)
	assert.True(t, flag.Hidden, "--%s may stay only as a hidden no-op (#9517)", name)
}

// TestPostCommentCmd_KeepHistoryRemovedOrSilentHiddenNoOp pins #9517's
// second criterion for the post-comment door: --keep-history stays a
// hidden no-op that never prints the deprecation notice, and the post
// itself behaves as if the flag were not passed. The flag must exist:
// pre-#9334 post-scripts pass it unconditionally under
// `set -euo pipefail`, so removing the shim is a deliberate change that
// fails this test, not a silent green.
func TestPostCommentCmd_KeepHistoryRemovedOrSilentHiddenNoOp(t *testing.T) {
	t.Setenv("FULLSEND_DIR", "")

	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("comment body"), 0o644))
	base := []string{
		"--repo", "owner/repo",
		"--number", "1",
		"--marker", "<!-- fullsend:test -->",
		"--result", bodyFile,
		"--token", "test-token",
		"--dry-run",
	}

	cmd := newPostCommentCmd()
	requireLegacyNoOpFlag(t, cmd, "keep-history")
	err, stderr := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
	require.NoError(t, err)
	assert.NotContains(t, stderr, keepHistoryDeprecationNotice,
		"the --keep-history deprecation notice is removed with the machinery")
}

// TestIssuesPostCommentCmd_KeepHistoryRemovedOrSilentHiddenNoOp is the
// same pin for the issues post-comment door. With no GitHub token in the
// environment the run stops before posting; that is the door's own error,
// not a flag decision, so it is accepted while the notice must still
// never print.
func TestIssuesPostCommentCmd_KeepHistoryRemovedOrSilentHiddenNoOp(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", "/nonexistent")

	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("comment body"), 0o644))
	base := []string{
		"--tracker", "github",
		"--project", "owner/repo",
		"--number", "1",
		"--marker", "<!-- fullsend:test -->",
		"--result", bodyFile,
	}

	cmd := newIssuesPostCommentCmd()
	requireLegacyNoOpFlag(t, cmd, "keep-history")
	err, stderr := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
	require.Error(t, err, "no token is available, so the run stops before posting")
	assert.Contains(t, err.Error(), "no GitHub token found")
	assert.NotContains(t, stderr, keepHistoryDeprecationNotice,
		"the --keep-history deprecation notice is removed with the machinery")
}

// TestPostReviewCmd_KeepHistoryRemovedOrSilentHiddenNoOp is the same pin
// for the post-review door.
func TestPostReviewCmd_KeepHistoryRemovedOrSilentHiddenNoOp(t *testing.T) {
	t.Setenv("FULLSEND_DIR", "")

	resultFile := filepath.Join(t.TempDir(), "result.json")
	require.NoError(t, os.WriteFile(resultFile, []byte(`{"action":"comment","body":"ok"}`), 0o644))
	base := []string{
		"--repo", "owner/repo",
		"--pr", "1",
		"--result", resultFile,
		"--token", "test-token",
		"--dry-run",
	}

	cmd := newPostReviewCmd()
	requireLegacyNoOpFlag(t, cmd, "keep-history")
	err, stderr := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
	require.NoError(t, err)
	assert.NotContains(t, stderr, keepHistoryDeprecationNotice,
		"the --keep-history deprecation notice is removed with the machinery")
}

// TestPostCommentCmd_FullsendDirHiddenNoOp pins the same settled choice
// for the orphaned --fullsend-dir on the post-comment door: hidden,
// accepted, no effect. On this door the flag only ever sourced the
// removed keep-history setting, so it stays a hidden no-op until external
// callers have moved off it; deleting the shim must fail this test.
func TestPostCommentCmd_FullsendDirHiddenNoOp(t *testing.T) {
	t.Setenv("FULLSEND_DIR", "")

	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("comment body"), 0o644))
	base := []string{
		"--repo", "owner/repo",
		"--number", "1",
		"--marker", "<!-- fullsend:test -->",
		"--result", bodyFile,
		"--token", "test-token",
		"--dry-run",
	}

	cmd := newPostCommentCmd()
	requireLegacyNoOpFlag(t, cmd, "fullsend-dir")
	err, _ := runKeepHistoryDoor(t, cmd, withFullsendDir(base)...)
	require.NoError(t, err, "--fullsend-dir x must parse on the post-comment door")
}

// TestPostReviewCmd_FullsendDirHiddenNoOp is the same pin for the
// --fullsend-dir no-op on the post-review door.
func TestPostReviewCmd_FullsendDirHiddenNoOp(t *testing.T) {
	t.Setenv("FULLSEND_DIR", "")

	resultFile := filepath.Join(t.TempDir(), "result.json")
	require.NoError(t, os.WriteFile(resultFile, []byte(`{"action":"comment","body":"ok"}`), 0o644))
	base := []string{
		"--repo", "owner/repo",
		"--pr", "1",
		"--result", resultFile,
		"--token", "test-token",
		"--dry-run",
	}

	cmd := newPostReviewCmd()
	requireLegacyNoOpFlag(t, cmd, "fullsend-dir")
	err, _ := runKeepHistoryDoor(t, cmd, withFullsendDir(base)...)
	require.NoError(t, err, "--fullsend-dir x must parse on the post-review door")
}

// TestPostCommentCmd_KeepHistoryDoesNotAffectPosting pins the behaviour
// behind the hidden flag, not only its surface: the post-comment door run
// in dry-run (its plan captured with captureStdout from repos_test.go,
// the doors printing to os.Stdout through ui.New) must print the same
// plan, return the same error and write the same stderr whether
// --keep-history is passed or not, so a regression that makes the shim
// affect the posted body or the run fails here.
func TestPostCommentCmd_KeepHistoryDoesNotAffectPosting(t *testing.T) {
	t.Setenv("FULLSEND_DIR", "")

	bodyFile := filepath.Join(t.TempDir(), "body.md")
	require.NoError(t, os.WriteFile(bodyFile, []byte("comment body"), 0o644))
	base := []string{
		"--repo", "owner/repo",
		"--number", "1",
		"--marker", "<!-- fullsend:test -->",
		"--result", bodyFile,
		"--token", "test-token",
		"--dry-run",
	}

	run := func(args ...string) (string, string, error) {
		cmd := newPostCommentCmd()
		requireLegacyNoOpFlag(t, cmd, "keep-history")
		var runErr error
		var stderr string
		out := captureStdout(t, func() {
			runErr, stderr = runKeepHistoryDoor(t, cmd, args...)
		})
		return out, stderr, runErr
	}

	plainOut, plainStderr, plainErr := run(base...)
	flagOut, flagStderr, flagErr := run(withKeepHistory(base)...)
	require.NoError(t, plainErr)
	require.NoError(t, flagErr)
	assert.Equal(t, plainOut, flagOut, "--keep-history must not change what the post-comment door posts")
	assert.Equal(t, plainStderr, flagStderr, "--keep-history must not change what the post-comment door reports")
}
