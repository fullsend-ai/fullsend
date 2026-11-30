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

// TestPostCommentCmd_KeepHistoryRemovedOrSilentHiddenNoOp pins #9517's
// second criterion for the post-comment door: --keep-history is either
// removed (cobra rejects it as an unknown flag) or kept as a hidden no-op
// that never prints the deprecation notice. Either way the notice is gone
// and the post itself behaves as if the flag were not passed.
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
	flag := cmd.Flags().Lookup("keep-history")
	if flag == nil {
		// Removed: cobra must reject the flag, not accept it silently.
		err, _ := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
		require.Error(t, err, "a removed --keep-history must be rejected")
		assert.Contains(t, err.Error(), "unknown flag: --keep-history")
		return
	}

	// Kept: a hidden no-op — invisible in --help, accepted without the
	// deprecation notice.
	assert.True(t, flag.Hidden, "--keep-history may stay only as a hidden no-op (#9517)")
	err, stderr := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
	require.NoError(t, err)
	assert.NotContains(t, stderr, keepHistoryDeprecationNotice,
		"the --keep-history deprecation notice is removed with the machinery")
}

// TestIssuesPostCommentCmd_KeepHistoryRemovedOrSilentHiddenNoOp is the
// same pin for the issues post-comment door. With no GitHub token in the
// environment the run stops before posting; that is the door's own error,
// not a flag decision, so it is accepted on the kept (hidden no-op) path
// while the notice must still never print.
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
	flag := cmd.Flags().Lookup("keep-history")
	if flag == nil {
		err, _ := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
		require.Error(t, err, "a removed --keep-history must be rejected")
		assert.Contains(t, err.Error(), "unknown flag: --keep-history")
		return
	}

	assert.True(t, flag.Hidden, "--keep-history may stay only as a hidden no-op (#9517)")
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
	flag := cmd.Flags().Lookup("keep-history")
	if flag == nil {
		err, _ := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
		require.Error(t, err, "a removed --keep-history must be rejected")
		assert.Contains(t, err.Error(), "unknown flag: --keep-history")
		return
	}

	assert.True(t, flag.Hidden, "--keep-history may stay only as a hidden no-op (#9517)")
	err, stderr := runKeepHistoryDoor(t, cmd, withKeepHistory(base)...)
	require.NoError(t, err)
	assert.NotContains(t, stderr, keepHistoryDeprecationNotice,
		"the --keep-history deprecation notice is removed with the machinery")
}
