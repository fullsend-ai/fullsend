package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/agentnew"
)

// TestGeneratedPostScriptPassesNoKeepHistoryToCurrentCLI pins #9517's
// fourth criterion end to end: a post-script generated from the current
// internal/agentnew/templates/post.sh.tmpl, run against the current CLI's
// own flag surface, passes no --keep-history and so prints no deprecation
// warning. The stub on PATH answers the script's --help probe with the
// help text the real `fullsend issues post-comment` command renders
// in-process, and behaves the way the current CLI behaves while the
// deprecated flag is still listed in that help: once the cleanup removes
// or hides the flag, the probe no longer sees it and the all-clear posts
// cleanly.
func TestGeneratedPostScriptPassesNoKeepHistoryToCurrentCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("renders post.sh.tmpl and runs it under bash; skipped in -short mode")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed; the generated post-script runs under it")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed; the generated post-script needs it")
	}

	// The current CLI's own help for issues post-comment: the exact text
	// the generated script probes on whatever runner it lands in.
	var help bytes.Buffer
	helpCmd := newIssuesPostCommentCmd()
	helpCmd.SetOut(&help)
	helpCmd.SetArgs([]string{"--help"})
	require.NoError(t, helpCmd.Execute())
	require.NotEmpty(t, help.String(), "the issues post-command must render its help")

	binDir := t.TempDir()
	helpFile := filepath.Join(binDir, "help.txt")
	require.NoError(t, os.WriteFile(helpFile, help.Bytes(), 0o644))
	argsFile := filepath.Join(binDir, "args")
	stub := "#!/usr/bin/env bash\n" +
		"if [[ \"$*\" == *--help* ]]; then cat \"" + helpFile + "\"; exit 0; fi\n" +
		"if [[ \"$*\" == *--keep-history* ]]; then\n" +
		"  echo 'warning: --keep-history is deprecated and has no effect; every result is posted as a new comment' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"printf '%s\\n' \"$@\" > \"" + argsFile + "\"\n" +
		"cat >/dev/null\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "fullsend"), []byte(stub), 0o755))

	script := renderCurrentPostScript(t)
	runDir := t.TempDir()
	iterationDir := filepath.Join(runDir, "iteration-1", "output")
	require.NoError(t, os.MkdirAll(iterationDir, 0o755))
	result, err := json.Marshal(map[string]any{
		"status":  "ok",
		"summary": "All clear",
		"comment": "All added documentation links resolve.",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(iterationDir, "agent-result.json"), result, 0o644))

	cmd := exec.Command("bash", script)
	cmd.Dir = runDir
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ISSUE_URL=https://github.com/fullsend-ai/demo/pull/99",
		"GH_TOKEN=test-token",
	)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	require.NoError(t, cmd.Run(),
		"the ok path must post cleanly against the current CLI; stderr:\n%s", stderr.String())
	assert.NotContains(t, stderr.String(), "warning: --keep-history",
		"the generated script must not trigger the deprecation warning on a current CLI")

	got, err := os.ReadFile(argsFile)
	require.NoError(t, err,
		"the script never invoked fullsend on the ok path; stderr:\n%s", stderr.String())
	args := string(got)
	assert.Contains(t, args, "--only-if-exists",
		"the all-clear still goes through --only-if-exists")
	assert.NotContains(t, args, "--keep-history",
		"the generated script must pass no --keep-history to the current CLI")
}

// renderCurrentPostScript renders the current post.sh.tmpl with the same
// options internal/cli's agent scaffolding uses, and returns the
// generated script's path.
func renderCurrentPostScript(t *testing.T) string {
	t.Helper()
	trigger, err := agentnew.ExpandTrigger(agentnew.DefaultOn, "lint-docs")
	require.NoError(t, err)
	role, err := agentnew.LookupRole("triage")
	require.NoError(t, err)
	files, err := agentnew.Render(agentnew.Options{
		Name:           "lint-docs",
		Role:           "triage",
		Description:    "Check docs changes for broken links",
		Trigger:        trigger,
		Model:          agentnew.DefaultModel,
		Effort:         agentnew.DefaultEffort,
		Slug:           "my-org-lint-docs",
		Image:          role.Image,
		TimeoutMinutes: agentnew.DefaultTimeoutMinutes,
	})
	require.NoError(t, err)
	for _, f := range files {
		if f.Path == "scripts/post-lint-docs.sh" {
			path := filepath.Join(t.TempDir(), "post-lint-docs.sh")
			require.NoError(t, os.WriteFile(path, f.Data, 0o755))
			return path
		}
	}
	t.Fatal("no generated post-script found")
	return ""
}
