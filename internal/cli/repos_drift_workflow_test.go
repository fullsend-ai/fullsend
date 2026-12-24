package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Feed the CLI's real status JSON and exit convention to the scheduled step.
func TestReposDriftStatus(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/reusable-repos-drift.yml")
	require.NoError(t, err)
	var flow struct {
		Jobs map[string]struct {
			Steps []struct{ ID, Run string }
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &flow))
	var script string
	for _, step := range flow.Jobs["scan"].Steps {
		if step.ID == "status" {
			script = step.Run
		}
	}
	require.NotEmpty(t, script)
	require.NotContains(t, script, "${{")
	if testing.Short() {
		t.Skip("runs the status step in a subprocess")
	}
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("requires %s", tool)
		}
	}

	dir := t.TempDir()
	manifest := filepath.Join(dir, "repos.yaml")
	out := filepath.Join(dir, "output")
	require.NoError(t, os.WriteFile(manifest, []byte("version: 1\n"), 0o600))
	const stub = `#!/usr/bin/env bash
set -eu
[[ "$*" == "repos status --json -f repos.yaml --repo acme/api" ]] || exit 99
echo "private diagnostic" >&2
printf '%s\n' "$FIXTURE"
exit "$STATUS"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte(stub), 0o700))
	run := func(t *testing.T, fixture string, rc int, want string) {
		t.Helper()
		require.NoError(t, os.WriteFile(out, nil, 0o600))
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RUNNER_TEMP=" + dir, "GITHUB_OUTPUT=" + out,
			"GH_TOKEN=dummy", "GITHUB_REPOSITORY=acme/api", "GITHUB_SHA=abc",
			"FIXTURE=" + fixture, "STATUS=" + strconv.Itoa(rc)}
		log, err := cmd.CombinedOutput()
		assert.NotContains(t, string(log), "private")
		got, readErr := os.ReadFile(out)
		require.NoError(t, readErr)
		if want == "" {
			require.Error(t, err)
			assert.Empty(t, got)
			return
		}
		require.NoError(t, err, "%s", log)
		require.True(t, strings.HasPrefix(string(got), "report="))
		assert.JSONEq(t, want, strings.TrimPrefix(string(got), "report="))
	}
	render := func(row repos.RepoStatus, summary repos.StatusSummary) (string, int) {
		var buf strings.Builder
		cmd := newReposStatusCmd()
		cmd.SetOut(&buf)
		err := renderStatusResult(cmd, &repos.StatusResult{
			Repos: []repos.RepoStatus{row}, Summary: summary, Warnings: []string{"private warning"},
		}, true)
		if err != nil {
			return buf.String(), 1
		}
		return buf.String(), 0
	}
	row := repos.RepoStatus{Forge: "github", Owner: "Acme", Repo: "api", Installed: true, MintURL: "private"}
	summary := repos.StatusSummary{Total: 1, Installed: 1}
	clean, rc := render(row, summary)
	run(t, clean, rc, `{"repository":"acme/api","sha":"abc","installed":true,"counts":{"version":0,"workflows":0,"settings":0,"owners":0,"other":0}}`)
	run(t, clean, 1, "")

	t.Run("schema lookup", func(t *testing.T) {
		changed, totals := row, summary
		changed.ConfigCompatibilityReason = "private schema diagnostic"
		changed.Drifts = []repos.Drift{{Field: ".fullsend/config.yaml", Actual: "private"}}
		totals.Drifted = 1
		// A lookup failure can produce a drift row with zero repo errors.
		// Only a completed comparison should reach the issue publisher.
		for _, verdict := range []string{repos.ConfigUnknown, "unexpected"} {
			changed.ConfigCompatibility = verdict
			data, exit := render(changed, totals)
			run(t, data, exit, "")
		}
		for _, verdict := range []string{repos.ConfigCompatible, repos.ConfigIncompatible} {
			changed.ConfigCompatibility = verdict
			data, exit := render(changed, totals)
			run(t, data, exit, `{"repository":"acme/api","sha":"abc","installed":true,"counts":{"version":0,"workflows":0,"settings":1,"owners":0,"other":0}}`)
		}
	})

	// The protection verdict is informational. Only a change to the managed
	// block is drift. Model the optional field on the wire so the check also
	// works with a CLI from before the code owners check.
	t.Run("code owners", func(t *testing.T) {
		var status struct {
			Repos   []map[string]any    `json:"repos"`
			Summary repos.StatusSummary `json:"summary"`
		}
		require.NoError(t, json.Unmarshal([]byte(clean), &status))
		require.Len(t, status.Repos, 1)
		status.Repos[0]["manifest_protection"] = map[string]any{
			"satisfied": false, "summary": "private ruleset", "problems": []string{"private owner"},
		}
		payload, err := json.Marshal(status)
		require.NoError(t, err)
		run(t, string(payload), 0, `{"repository":"acme/api","sha":"abc","installed":true,"counts":{"version":0,"workflows":0,"settings":0,"owners":0,"other":0}}`)
		for _, actual := range []string{"no code owners file", "no managed entries", "managed entries out of date"} {
			changed, totals := row, summary
			changed.Drifts = []repos.Drift{{Field: "code-owners", Expected: "private owner", Actual: actual}}
			totals.Drifted = 1
			data, exit := render(changed, totals)
			run(t, data, exit, `{"repository":"acme/api","sha":"abc","installed":true,"counts":{"version":0,"workflows":0,"settings":0,"owners":1,"other":0}}`)
		}
	})
	row.Drifts = []repos.Drift{
		{Field: "fullsend_ref", Expected: "private", Actual: "private"},
		{Field: ".github/workflows/fullsend.yml"}, {Field: "FULLSEND_MINT_URL"},
		{Field: ".fullsend/config.yaml"}, {Field: "private\n::warning::@someone", Detail: "private"},
	}
	summary.Drifted = 1
	drifted, rc := render(row, summary)
	run(t, drifted, rc, `{"repository":"acme/api","sha":"abc","installed":true,"counts":{"version":1,"workflows":1,"settings":2,"owners":0,"other":1}}`)
	run(t, drifted, 0, "")
	row.Error, summary.Errored = "private probe failure", 1
	partial, rc := render(row, summary)
	run(t, partial, rc, "")
	row = repos.RepoStatus{Forge: "github", Owner: "acme", Repo: "api"}
	missing, rc := render(row, repos.StatusSummary{Total: 1, NotInstalled: 1})
	run(t, missing, rc, `{"repository":"acme/api","sha":"abc","installed":false,"counts":{"version":0,"workflows":0,"settings":0,"owners":0,"other":0}}`)
	for _, bad := range []string{"", "not json", clean + clean,
		strings.Replace(clean, "Acme", "other", 1), strings.Replace(clean, "github", "gitlab", 1),
		strings.Replace(clean, `"drifted": 0`, `"drifted": 1`, 1),
		strings.Replace(clean, `"installed": true`, `"installed": true, "drifts": null`, 1),
	} {
		run(t, bad, 0, "")
	}
	require.NoError(t, os.Remove(manifest))
	run(t, clean, 0, "")
	require.NoError(t, os.Symlink("fullsend", manifest))
	run(t, clean, 0, "")
}
