package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Exercise the checked-in workflow scripts and mint action without giving
// either a network credential. The real workflow stops before that action.
func TestApplyWorkflow(t *testing.T) {
	var flow struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Concurrency struct {
				Group  string `yaml:"group"`
				Cancel *bool  `yaml:"cancel-in-progress"`
			} `yaml:"concurrency"`
			Steps []struct {
				ID   string            `yaml:"id"`
				If   string            `yaml:"if"`
				Uses string            `yaml:"uses"`
				Env  map[string]string `yaml:"env"`
				With map[string]string `yaml:"with"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	read := func(name string, dst any) {
		b, err := os.ReadFile(filepath.Join("..", "..", ".github", name))
		require.NoError(t, err)
		require.NoError(t, yaml.Unmarshal(b, dst))
	}
	read("workflows/reusable-repos-apply.yml", &flow)
	require.Equal(t, map[string]any{"workflow_call": nil}, flow.On)
	require.Equal(t, map[string]string{}, flow.Permissions)
	require.Len(t, flow.Jobs, 1)
	job := flow.Jobs["preflight"]
	require.Equal(t, map[string]string{"contents": "read"}, job.Permissions)
	require.Equal(t, "fullsend-repos-apply-${{ github.repository }}", job.Concurrency.Group)
	require.NotNil(t, job.Concurrency.Cancel)
	require.False(t, *job.Concurrency.Cancel)
	require.Contains(t, job.If, "github.event_name == 'push'")
	require.Contains(t, job.If, "github.event.repository.default_branch")
	var upstream string
	var scripts []string
	var order []string
	for _, step := range job.Steps {
		require.NotContains(t, step.Uses, "mint-token")
		if step.Env["WORKFLOW_REPO"] != "" {
			require.Equal(t, "${{ job.workflow_repository }}", step.Env["WORKFLOW_REPO"])
			require.Equal(t, "${{ job.workflow_sha }}", step.Env["WORKFLOW_SHA"])
			upstream = step.Run
			order = append(order, "source")
		}
		if strings.HasPrefix(step.Uses, "actions/checkout@") {
			require.Equal(t, "fullsend-ai/fullsend", step.With["repository"])
			require.Equal(t, "${{ job.workflow_sha }}", step.With["ref"])
			require.Equal(t, "false", step.With["persist-credentials"])
			order = append(order, "checkout")
		}
		if strings.Contains(step.Run, "git rev-parse HEAD") {
			require.Equal(t, "${{ job.workflow_sha }}", step.Env["WORKFLOW_SHA"])
			order = append(order, "verify")
		}
		if step.ID == "snapshot" {
			require.Equal(t, "${{ github.workflow_ref }}", step.Env["CALLER_REF"])
			require.Equal(t, "${{ github.workflow_sha }}", step.Env["CALLER_SHA"])
			require.Equal(t, "string", step.With["result-encoding"])
			order = append(order, "snapshot")
		}
		if step.ID == "build" {
			require.Equal(t, "steps.snapshot.outputs.result != ''", step.If)
			require.Contains(t, step.Run, "go run -mod=readonly ./hack/check-repos-apply")
			require.Contains(t, step.Run, "upstreamRefOverride=$WORKFLOW_SHA")
			order = append(order, "build")
		}
		if step.Env["MANIFEST_BLOB"] != "" {
			require.Equal(t, "${{ steps.snapshot.outputs.result }}", step.Env["MANIFEST_BLOB"])
			require.Equal(t, "steps.build.outcome == 'success'", step.If)
			order = append(order, "freshness")
		}
		if strings.HasPrefix(step.Uses, "actions/github-script@") {
			scripts = append(scripts, step.With["script"])
		}
	}
	require.Equal(t, []string{"source", "checkout", "verify", "snapshot", "build", "freshness"}, order)
	require.Len(t, scripts, 2)
	if testing.Short() {
		t.Skip("runs workflow scripts with a mock GitHub API, OIDC and mint")
	}
	for _, tool := range []string{"node", "bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is required for the workflow harness", tool)
		}
	}
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct{ repo, ref string }{
		{"fullsend-ai/fullsend", sha}, {"someone/else", sha}, {"fullsend-ai/fullsend", "main"},
		{"fullsend-ai/fullsend", ""}, {"fullsend-ai/fullsend", strings.Repeat("0", 40)},
	} {
		cmd := exec.Command("bash", "-c", upstream)
		cmd.Env = []string{"WORKFLOW_REPO=" + tc.repo, "WORKFLOW_SHA=" + tc.ref}
		require.Equal(t, tc.repo == "fullsend-ai/fullsend" && tc.ref == sha, cmd.Run() == nil)
	}
	var mint struct {
		Runs struct {
			Steps []struct{ Run string } `yaml:"steps"`
		} `yaml:"runs"`
	}
	read("actions/mint-token/action.yml", &mint)
	require.Len(t, mint.Runs.Steps, 1)
	scripts = append(scripts, mint.Runs.Steps[0].Run)
	data, err := json.Marshal(scripts)
	require.NoError(t, err)
	dir := t.TempDir()
	// The test binary must also build from an exported tree without a Git checkout.
	build := exec.Command("go", "build", "-buildvcs=false", "-mod=readonly", "-o", filepath.Join(dir, "check"), ".")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	cmd := exec.Command("node", "push.test.cjs", dir)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader(string(data))
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Logf("%s", out)
}
