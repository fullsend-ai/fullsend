package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeOriginConfig(t *testing.T, root, config string) {
	t.Helper()
	dir := filepath.Join(root, ".git")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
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
			if err != nil || host != "github.com" || owner != "acme" || repo != "repo" {
				t.Fatalf("got (%q, %q, %q, %v), want github.com/acme/repo", host, owner, repo, err)
			}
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
	if _, _, _, err := checkoutOriginRepo(t.Context(), root); err == nil || !strings.Contains(err.Error(), "no origin remote URL") {
		t.Fatalf("expected missing origin, got %v", err)
	}
}

func TestCheckoutOriginRepo_RejectsSymlink(t *testing.T) {
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = https://github.com/acme/repo\n")
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".git", "config"), filepath.Join(other, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := checkoutOriginRepo(t.Context(), other); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected rejection of symlinked git config, got %v", err)
	}
}

func TestCheckoutOriginRepo_MalformedConfig(t *testing.T) {
	const secret = "fake-credential-do-not-log"
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = \"https://user:"+secret+"@github.com/acme/repo\n")
	_, _, _, err := checkoutOriginRepo(t.Context(), root)
	if err == nil || !strings.Contains(err.Error(), "git config") || strings.Contains(err.Error(), secret) {
		t.Fatalf("expected a git config error without credentials, got %v", err)
	}
}

func TestCheckoutOriginRepo_Canceled(t *testing.T) {
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = https://github.com/acme/repo\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, err := checkoutOriginRepo(ctx, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled origin lookup, got %v", err)
	}
}

func TestVerifyKillSwitchOrigin_RedactsMismatch(t *testing.T) {
	const secret = "fake-credential-do-not-log"
	root := t.TempDir()
	writeOriginConfig(t, root, "[remote \"origin\"]\n url = https://github.com/acme/repo.git?access_token="+secret+"\n")
	err := verifyKillSwitchOrigin(t.Context(), root, "acme", "repo", killSwitchActionsEnv(root))
	if err == nil || !strings.Contains(err.Error(), "GITHUB_REPOSITORY") || strings.Contains(err.Error(), secret) {
		t.Fatalf("expected an origin mismatch without credentials, got %v", err)
	}
}
