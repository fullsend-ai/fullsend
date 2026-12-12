package scaffold

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testGitLabCommitSHA = "0123456789abcdef0123456789abcdef01234567"

func TestGitLabControlScriptNames_ExactSet(t *testing.T) {
	want := []string{
		"install-fullsend-cli.sh",
		"pin-ci-job-identity.sh",
		"run-dispatcher-job.sh",
		"run-poll-job.sh",
		"select-gitlab-role-token.sh",
		"trust-ci-server-ca.sh",
	}
	got := GitLabControlScriptNames()
	assert.Equal(t, want, got)
	got[0] = "mutated"
	assert.Equal(t, want, GitLabControlScriptNames(), "callers must not be able to mutate the set")
}

// TestGitLabControlScripts_SourcedClosure checks that the control set is
// closed under sourcing: every scaffold script a control job or control
// script sources is in the set, and agent-only scripts are not.
func TestGitLabControlScripts_SourcedClosure(t *testing.T) {
	sourced := regexp.MustCompile(`([a-z0-9-]+\.sh)`)
	set := GitLabControlScriptNames()
	var all []string
	entries, err := gitlabContent.ReadDir("fullsend-repo-gitlab/" + strings.TrimSuffix(gitLabControlScriptsDir, "/"))
	require.NoError(t, err)
	for _, e := range entries {
		all = append(all, e.Name())
	}
	inputs := []string{".gitlab/ci/fullsend-poll.yml", ".gitlab/ci/fullsend-dispatcher.yml"}
	for _, name := range set {
		inputs = append(inputs, gitLabControlScriptsDir+name)
	}
	for _, path := range inputs {
		content, err := GitLabPerRepoFile(path)
		require.NoError(t, err, path)
		for _, line := range strings.Split(string(content), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			for _, m := range sourced.FindAllString(trimmed, -1) {
				if !slices.Contains(all, m) {
					continue
				}
				assert.Contains(t, set, m, "%s references %s, which is not a control script", path, m)
			}
		}
	}
	assert.NotContains(t, set, "run-agent-job.sh")
	assert.NotContains(t, set, "checkout-mr-source.sh")
}

func TestRenderGitLabControlScripts_FillsVersion(t *testing.T) {
	scripts, err := RenderGitLabControlScripts("v1.2.3")
	require.NoError(t, err)
	require.Len(t, scripts, len(GitLabControlScriptNames()))
	for _, name := range GitLabControlScriptNames() {
		embedded, err := GitLabPerRepoFile(gitLabControlScriptsDir + name)
		require.NoError(t, err)
		want := strings.ReplaceAll(string(embedded), GitLabFullsendVersionPlaceholder, "v1.2.3")
		assert.Equal(t, want, string(scripts[name]), name)
		assert.NotContains(t, string(scripts[name]), GitLabFullsendVersionPlaceholder, name)
	}
	assert.Contains(t, string(scripts["install-fullsend-cli.sh"]), `FULLSEND_VERSION="v1.2.3"`)
}

func TestGitLabControlScripts_OnlyVersionPlaceholder(t *testing.T) {
	for _, name := range GitLabControlScriptNames() {
		embedded, err := GitLabPerRepoFile(gitLabControlScriptsDir + name)
		require.NoError(t, err)
		for _, m := range gitLabUnrenderedPlaceholder.FindAllString(string(embedded), -1) {
			assert.Equal(t, GitLabFullsendVersionPlaceholder, m, "%s: an unrendered placeholder would be refused", name)
		}
	}
}

func TestValidGitLabPinnedVersion(t *testing.T) {
	for _, v := range []string{"v1.2.3", "latest", testGitLabCommitSHA, "v0.60.0-rc.1", "1.0+build", "v1_2", strings.Repeat("a", 128)} {
		assert.True(t, ValidGitLabPinnedVersion(v), v)
	}
	for _, v := range []string{
		"",
		GitLabFullsendVersionPlaceholder,
		"v1.0.0;rm -rf",
		"$(x)",
		"`x`",
		"v1 2",
		"v1\n2",
		"v1\"",
		strings.Repeat("a", 129),
		".v1",
		"-v1",
		"+v1",
		"v1/2",
		"_v1",
	} {
		assert.False(t, ValidGitLabPinnedVersion(v), "%q", v)
	}
}

func TestRenderGitLabControlScripts_PlaceholderLikeVersion(t *testing.T) {
	// A valid version may itself look like a placeholder; only placeholders
	// in the embedded scripts are refused.
	scripts, err := RenderGitLabControlScripts("v1__FOO__")
	require.NoError(t, err)
	assert.Contains(t, string(scripts["install-fullsend-cli.sh"]), `FULLSEND_VERSION="v1__FOO__"`)
}

func TestCheckGitLabScriptPlaceholders(t *testing.T) {
	require.NoError(t, checkGitLabScriptPlaceholders("x.sh", "a="+GitLabFullsendVersionPlaceholder))
	err := checkGitLabScriptPlaceholders("x.sh", "a=__CONTROL_RUNNER_TAGS__")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "x.sh has unrendered placeholder __CONTROL_RUNNER_TAGS__")
}

func TestRenderGitLabControlScripts_RejectsBadVersion(t *testing.T) {
	_, err := RenderGitLabControlScripts("$(x)")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid fullsend version")
}

func TestWriteGitLabControlScripts_TempDir(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	dir, err := WriteGitLabControlScripts("", testGitLabCommitSHA)
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700); _ = os.RemoveAll(dir) })
	assert.True(t, filepath.IsAbs(dir))
	assert.True(t, strings.HasPrefix(filepath.Base(dir), "fullsend-gitlab-ci-scripts-"))
	assertGitLabControlScriptsDir(t, dir, testGitLabCommitSHA)
}

func TestWriteGitLabControlScripts_OutDir(t *testing.T) {
	out := filepath.Join(t.TempDir(), "scripts")
	dir, err := WriteGitLabControlScripts(out, "latest")
	require.NoError(t, err)
	assert.Equal(t, out, dir)
	assertGitLabControlScriptsDir(t, dir, "latest")
}

func TestWriteGitLabControlScripts_RelativeOutIsAbsolute(t *testing.T) {
	t.Chdir(t.TempDir())
	dir, err := WriteGitLabControlScripts("rel", "v1.2.3")
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(dir))
	assert.Equal(t, "rel", filepath.Base(dir))
	assertGitLabControlScriptsDir(t, dir, "v1.2.3")
}

func TestWriteGitLabControlScripts_RefusesExistingPath(t *testing.T) {
	parent := t.TempDir()

	existingDir := filepath.Join(parent, "dir")
	require.NoError(t, os.Mkdir(existingDir, 0o700))
	existingFile := filepath.Join(parent, "file")
	require.NoError(t, os.WriteFile(existingFile, []byte("keep"), 0o600))

	for _, out := range []string{existingDir, existingFile} {
		_, err := WriteGitLabControlScripts(out, "v1.2.3")
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "must not already exist")
	}
	entries, err := os.ReadDir(existingDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "an existing directory must be left untouched")
	content, err := os.ReadFile(existingFile)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(content))
}

func TestWriteGitLabControlScripts_RefusesMissingParent(t *testing.T) {
	out := filepath.Join(t.TempDir(), "missing", "scripts")
	_, err := WriteGitLabControlScripts(out, "v1.2.3")
	require.Error(t, err)
	_, statErr := os.Stat(filepath.Dir(out))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestWriteGitLabControlScripts_BadVersionCreatesNothing(t *testing.T) {
	parent := t.TempDir()
	out := filepath.Join(parent, "scripts")
	for _, v := range []string{"", GitLabFullsendVersionPlaceholder, "v1.0.0;rm -rf", "$(x)", strings.Repeat("a", 129), ".v1"} {
		_, err := WriteGitLabControlScripts(out, v)
		require.Error(t, err, "%q", v)
	}
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestWriteGitLabControlScripts_TempDirFailure(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	_, err := WriteGitLabControlScripts("", "v1.2.3")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create scripts directory")
}

func TestWriteGitLabControlScripts_FileFailureIsCleanedUp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scripts")
	require.NoError(t, os.Mkdir(dir, 0o700))
	// A pre-existing control script makes the exclusive create fail
	// part-way through, after earlier scripts were written.
	blocker := filepath.Join(dir, "run-poll-job.sh")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	scripts, err := RenderGitLabControlScripts("v1.2.3")
	require.NoError(t, err)

	err = writeGitLabControlScriptFiles(dir, scripts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run-poll-job.sh")
	_, err = os.Stat(filepath.Join(dir, "install-fullsend-cli.sh"))
	require.NoError(t, err, "scripts before the failure were written")

	// The blocker is a control-script name, so cleanup removes it too.
	require.NoError(t, RemoveGitLabControlScripts(dir))
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestRemoveGitLabControlScripts_KeepsForeignFiles(t *testing.T) {
	out := filepath.Join(t.TempDir(), "scripts")
	dir, err := WriteGitLabControlScripts(out, "v1.2.3")
	require.NoError(t, err)
	foreign := filepath.Join(dir, "foreign")
	require.NoError(t, os.WriteFile(foreign, []byte("x"), 0o600))

	err = RemoveGitLabControlScripts(dir)
	require.Error(t, err, "a directory holding a file it did not write is not removed")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "foreign", entries[0].Name())

	require.NoError(t, os.Remove(foreign))
	require.NoError(t, RemoveGitLabControlScripts(dir))
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, RemoveGitLabControlScripts(dir), "removing an absent directory is not an error")
}

func assertGitLabControlScriptsDir(t *testing.T, dir, version string) {
	t.Helper()
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "directory mode")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, GitLabControlScriptNames(), names, "exactly the control scripts are written")

	for _, name := range GitLabControlScriptNames() {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular(), name)
		assert.Equal(t, os.FileMode(0o500), info.Mode().Perm(), "%s mode", name)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		embedded, err := GitLabPerRepoFile(gitLabControlScriptsDir + name)
		require.NoError(t, err)
		assert.Equal(t, strings.ReplaceAll(string(embedded), GitLabFullsendVersionPlaceholder, version), string(got), name)
	}
}
