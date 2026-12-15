package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

func runGitLabCIRoot(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newRootCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errBuf.String(), err
}

func TestGitLabCIWriteScripts_OutPrintsOnlyDir(t *testing.T) {
	out := filepath.Join(t.TempDir(), "scripts")
	stdout, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts", "--fullsend-version", "v1.2.3", "--out", out)
	require.NoError(t, err)
	assert.Equal(t, out+"\n", stdout)

	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, scaffold.GitLabControlScriptNames(), names)

	for _, name := range names {
		info, err := os.Stat(filepath.Join(out, name))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o500), info.Mode().Perm(), name)
	}
	install, err := os.ReadFile(filepath.Join(out, "install-fullsend-cli.sh"))
	require.NoError(t, err)
	embedded, err := scaffold.GitLabPerRepoFile(".gitlab/ci/scripts/install-fullsend-cli.sh")
	require.NoError(t, err)
	assert.Equal(t, strings.ReplaceAll(string(embedded), scaffold.GitLabFullsendVersionPlaceholder, "v1.2.3"), string(install))
}

func TestGitLabCIWriteScripts_TempDir(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	stdout, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts", "--fullsend-version", "latest")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(stdout, "\n"))
	dir := strings.TrimSuffix(stdout, "\n")
	assert.NotContains(t, dir, "\n", "stdout is exactly one line")
	assert.True(t, filepath.IsAbs(dir))
	assert.Equal(t, os.Getenv("TMPDIR"), filepath.Dir(dir))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, len(scaffold.GitLabControlScriptNames()))
}

func TestGitLabCIWriteScripts_RequiresVersion(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	stdout, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fullsend-version")
	assert.Empty(t, stdout)
	entries, err := os.ReadDir(os.Getenv("TMPDIR"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestGitLabCIWriteScripts_RejectsBadVersion(t *testing.T) {
	parent := t.TempDir()
	out := filepath.Join(parent, "scripts")
	for _, v := range []string{"", "__FULLSEND_VERSION__", "v1.0.0;rm -rf", "$(x)", strings.Repeat("a", 129), ".v1"} {
		stdout, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts", "--fullsend-version", v, "--out", out)
		require.Error(t, err, "%q", v)
		assert.Empty(t, stdout, "%q", v)
	}
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestGitLabCIWriteScripts_AcceptsVersions(t *testing.T) {
	for _, v := range []string{"v1.2.3", "latest", "0123456789abcdef0123456789abcdef01234567"} {
		out := filepath.Join(t.TempDir(), "scripts")
		stdout, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts", "--fullsend-version", v, "--out", out)
		require.NoError(t, err, v)
		assert.Equal(t, out+"\n", stdout)
		install, err := os.ReadFile(filepath.Join(out, "install-fullsend-cli.sh"))
		require.NoError(t, err)
		assert.Contains(t, string(install), `FULLSEND_VERSION="`+v+`"`)
	}
}

func TestGitLabCIWriteScripts_RefusesExistingOut(t *testing.T) {
	out := t.TempDir()
	stdout, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts", "--fullsend-version", "v1.2.3", "--out", out)
	require.Error(t, err)
	assert.Empty(t, stdout)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestGitLabCIWriteScripts_RejectsArgs(t *testing.T) {
	_, _, err := runGitLabCIRoot(t, "gitlab-ci", "write-scripts", "--fullsend-version", "v1.2.3", "extra")
	require.Error(t, err)
}

func TestRunGitLabCIWriteScripts_PrintFailureRemovesDir(t *testing.T) {
	// failingWriter is declared in botrole_stdout_test.go.
	out := filepath.Join(t.TempDir(), "scripts")
	err := runGitLabCIWriteScripts(failingWriter{}, out, "v1.2.3")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "print scripts directory")
	_, statErr := os.Stat(out)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestGitLabCICmd_Hidden(t *testing.T) {
	cmd := newGitLabCICmd()
	assert.True(t, cmd.Hidden)
	sub, _, err := cmd.Find([]string{"write-scripts"})
	require.NoError(t, err)
	assert.Equal(t, "write-scripts", sub.Name())
}
