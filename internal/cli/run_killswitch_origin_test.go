package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeOriginConfig(t *testing.T, root, config string) {
	t.Helper()
	dir := filepath.Join(root, ".git")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o600))
}

func TestCheckoutOriginRepo_GitSyntax(t *testing.T) {
	for _, tt := range []struct {
		name, config string
	}{
		{"quoted URL", "[remote \"origin\"]\n url = \"https://github.com/acme/repo.git\"\n"},
		{"case-insensitive section and key", "[Remote \"origin\"]\n URL = https://github.com/acme/repo.git\n"},
		{"comments", "[remote \"origin\"] # fetch\n url = git@github.com:acme/repo.git ; note\n"},
		{"first fetch URL", "[remote \"origin\"]\n url = https://github.com/acme/repo\n url = https://github.com/another/repo\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeOriginConfig(t, root, tt.config)
			host, owner, repo, err := checkoutOriginRepo(t.Context(), root)
			require.NoError(t, err)
			assert.Equal(t, "github.com", host)
			assert.Equal(t, "acme", owner)
			assert.Equal(t, "repo", repo)
		})
	}
}

func TestCheckoutOriginRepo_OnlyLocalOrigin(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	writeOriginConfig(t, other, "[remote \"origin\"]\n url = https://github.com/acme/repo\n")
	external := filepath.Join(other, ".git", "config")
	t.Setenv("GIT_CONFIG_GLOBAL", external)
	t.Setenv("GIT_CONFIG", external)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "remote.origin.url")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/repo")
	writeOriginConfig(t, root, "[include]\n path = "+external+"\n[remote \"Origin\"]\n url = https://github.com/acme/repo\n")
	_, _, _, err := checkoutOriginRepo(t.Context(), root)
	require.ErrorContains(t, err, "no origin remote URL")
}

func TestCheckoutOriginRepo_RejectsSymlink(t *testing.T) {
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = https://github.com/acme/repo\n")
	other := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(other, ".git"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(root, ".git", "config"), filepath.Join(other, ".git", "config")))
	_, _, _, err := checkoutOriginRepo(t.Context(), other)
	require.ErrorContains(t, err, "regular file")
}

func TestCheckoutOriginRepo_MalformedConfig(t *testing.T) {
	const secret = "fake-credential-do-not-log"
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = \"https://user:"+secret+"@github.com/acme/repo\n")
	_, _, _, err := checkoutOriginRepo(t.Context(), root)
	require.ErrorContains(t, err, "git config")
	assert.NotContains(t, err.Error(), secret)
}

func TestCheckoutOriginRepo_Canceled(t *testing.T) {
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = https://github.com/acme/repo\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, _, err := checkoutOriginRepo(ctx, root)
	require.ErrorIs(t, err, context.Canceled)
}

func TestVerifyKillSwitchOrigin_RedactsMismatch(t *testing.T) {
	const secret = "fake-credential-do-not-log"
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = https://github.com/acme/repo.git?access_token="+secret+"\n")
	err := verifyKillSwitchOrigin(t.Context(), root, "acme", "repo", killSwitchActionsEnv(root))
	require.ErrorContains(t, err, "GITHUB_REPOSITORY")
	assert.NotContains(t, err.Error(), secret)
}
