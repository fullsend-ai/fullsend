package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestURLBaseDerivedFixWithOverriddenPromptRemainsGated(t *testing.T) {
	t.Setenv(envJiraOriginHMACKey, fixOriginTestKey)
	baseContent := []byte("agent: agents/fix.md\nrole: coder\nproviders: [jira]\n")
	dir := t.TempDir()
	const baseHost = "https://agents.example.test"
	if err := fetch.CachePut(dir, baseHost+"/base.yaml", baseContent); err != nil {
		t.Fatal(err)
	}
	const agentURL = baseHost + "/agents/fix.md"
	agentContent := []byte("# Fix agent prompt\n")
	if err := fetch.CachePut(dir, agentURL, agentContent); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".fullsend-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	urlIndex := fmt.Sprintf("{%q:%q}\n", agentURL, fetch.ComputeSHA256(agentContent))
	if err := os.WriteFile(filepath.Join(dir, ".fullsend-cache", "url-index.json"), []byte(urlIndex), 0o600); err != nil {
		t.Fatal(err)
	}
	baseURL := baseHost + "/base.yaml#sha256=" + fetch.ComputeSHA256(baseContent)
	child := fmt.Sprintf("base: %s\nagent: agents/renamed.md\nrole: coder\n", baseURL)
	childPath := filepath.Join(dir, "renamed.yaml")
	if err := os.WriteFile(childPath, []byte(child), 0o600); err != nil {
		t.Fatal(err)
	}

	h, _, err := harness.LoadWithBase(context.Background(), childPath, harness.ComposeOpts{
		WorkspaceRoot: dir,
		FetchPolicy:   fetch.FetchPolicy{Offline: true},
		OrgAllowlist:  []string{baseHost + "/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !isFixAgent("renamed", h) {
		t.Fatalf("URL-base fix lineage was lost after prompt replacement: %v", h.AgentDefinitions())
	}

	var clientCalls int
	origin, _, err := gateFixJiraProvider(
		context.Background(), "renamed", "github", t.TempDir(), 42, false,
		h, &resolve.ResolveResult{}, jiraTracking(testJiraSite, ""),
		func(key string) string {
			if key == "REPO_FULL_NAME" {
				return "org/repo"
			}
			return ""
		},
		func() (forge.Client, error) {
			clientCalls++
			return fixOriginClient(fixOriginBody), nil
		},
		ui.New(io.Discard),
	)
	if err != nil {
		t.Fatal(err)
	}
	if origin == nil || origin.Status != "available" {
		t.Fatalf("derived fix did not run the Jira gate: origin = %#v", origin)
	}
	if clientCalls != 1 {
		t.Fatalf("Jira origin client calls = %d, want 1", clientCalls)
	}
	if len(h.Providers) != 1 || h.Providers[0] != "jira" {
		t.Fatalf("available Jira provider was not retained: %v", h.Providers)
	}

	fullsendDir, _, _ := prepareFixture(t, "artifacts:\n  by_source:\n    github: all\n    jira: metadata\nprogress:\n  by_source:\n    github: tools\n    jira: quiet\n")
	policyFile := newRunPolicyPath(t)
	if err := writeRunArtifactPolicy(policyFile, fullsendDir, "", origin.Status == "available", nil); err != nil {
		t.Fatal(err)
	}
	artifactPolicy, err := readRunArtifactPolicy(policyFile)
	if err != nil {
		t.Fatal(err)
	}
	if !artifactPolicy.JiraAccess || artifactPolicy.Content != "metadata" {
		t.Fatalf("Jira artifact restrictions not recorded: %#v", artifactPolicy)
	}
	runCfg, err := loadRunConfig(filepath.Join(fullsendDir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	progress, _ := resolveRunProgressVerbosity(runCfg, fullsendDir, "", origin.Status == "available")
	if progress != "quiet" {
		t.Fatalf("Jira progress restriction = %q, want quiet", progress)
	}
}
