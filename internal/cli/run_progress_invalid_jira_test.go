package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveRunProgressVerbosity_InvalidJiraSettingFailsClosed(t *testing.T) {
	dir := t.TempDir()
	config := "version: \"1\"\nprogress:\n  by_source:\n    jira: loud\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := loadRunConfig(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	eventFile := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(eventFile, []byte(prepareGitHubEvent), 0o600); err != nil {
		t.Fatal(err)
	}

	level, rule := resolveRunProgressVerbosity(rc, dir, eventFile, true)
	if level != "quiet" {
		t.Fatalf("invalid Jira progress setting resolved to %q, want quiet", level)
	}
	if !strings.Contains(rule, "invalid progress.by_source.jira") || !strings.Contains(rule, "loud") {
		t.Fatalf("rule %q does not explain the invalid Jira setting", rule)
	}
}
