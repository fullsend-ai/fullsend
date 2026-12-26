package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	defaultBranchKillSwitchInput = "check-default-branch-kill-switch"
	defaultBranchKillSwitchEnv   = "FULLSEND_CHECK_DEFAULT_BRANCH_KILL_SWITCH_INPUT"
	defaultBranchKillSwitchFlag  = "--check-default-branch-kill-switch"
)

// TestShippedAgentJobsCheckDefaultBranchKillSwitch checks that every agent
// job in fullsend's reusable workflows asks the action to read the kill
// switch from the default branch (#10393). That read uses .fullsend/ at the
// root of the workflow's repository, so each of these steps must also run
// with fullsend-dir: .fullsend, the directory the run's own check reads.
func TestShippedAgentJobsCheckDefaultBranchKillSwitch(t *testing.T) {
	for _, tt := range []struct {
		file     string
		wantJobs []string
	}{
		{file: "reusable-dispatch.yml", wantJobs: []string{"code", "fix", "harness-run", "prioritize", "retro", "review", "triage"}},
		{file: "reusable-prioritize.yml", wantJobs: []string{"prioritize"}},
	} {
		t.Run(tt.file, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", tt.file))
			require.NoError(t, err)
			var wf struct {
				Jobs map[string]struct {
					Steps []struct {
						Name string            `yaml:"name"`
						Uses string            `yaml:"uses"`
						With map[string]string `yaml:"with"`
					} `yaml:"steps"`
				} `yaml:"jobs"`
			}
			require.NoError(t, yaml.Unmarshal(content, &wf))

			var jobs []string
			for jobName, job := range wf.Jobs {
				for _, step := range job.Steps {
					if strings.TrimSuffix(step.Uses, "/") != "./.defaults" {
						continue
					}
					if step.With["agent"] == "__install_only__" {
						continue
					}
					jobs = append(jobs, jobName)
					assert.Equal(t, "true", step.With[defaultBranchKillSwitchInput],
						"%s job %q step %q must pass %s: 'true'", tt.file, jobName, step.Name, defaultBranchKillSwitchInput)
					assert.Equal(t, ".fullsend", step.With["fullsend-dir"],
						"%s job %q step %q must run with fullsend-dir: .fullsend", tt.file, jobName, step.Name)
				}
			}
			sort.Strings(jobs)
			assert.Equal(t, tt.wantJobs, jobs, "agent jobs that call ./.defaults/ in %s", tt.file)
		})
	}
}

// TestActionRunFullsendDefaultBranchKillSwitch runs action.yml's "Run
// fullsend" step against a fake fullsend CLI. The action declares the
// check-default-branch-kill-switch input (default 'false'), passes
// --check-default-branch-kill-switch only when it is 'true', and keeps the
// variable that carries the input out of the CLI's environment.
func TestActionRunFullsendDefaultBranchKillSwitch(t *testing.T) {
	var action struct {
		Inputs map[string]struct {
			Default  string `yaml:"default"`
			Required bool   `yaml:"required"`
		} `yaml:"inputs"`
	}
	require.NoError(t, yaml.Unmarshal(loadRepoFile("action.yml")(t), &action))
	input, ok := action.Inputs[defaultBranchKillSwitchInput]
	require.True(t, ok, "action.yml must declare the %s input", defaultBranchKillSwitchInput)
	assert.Equal(t, "false", input.Default)
	assert.False(t, input.Required)

	step := compositeActionStepNamed(t, "action.yml", "Run fullsend")
	require.Equal(t, "${{ inputs."+defaultBranchKillSwitchInput+" }}", step.Env[defaultBranchKillSwitchEnv],
		"Run fullsend must receive the input through %s", defaultBranchKillSwitchEnv)

	for _, tt := range []struct {
		input    string
		wantFlag bool
	}{
		{input: "true", wantFlag: true},
		{input: "false"},
		{input: ""},
	} {
		t.Run("input '"+tt.input+"'", func(t *testing.T) {
			workspace := t.TempDir()
			bin := t.TempDir()
			record := filepath.Join(t.TempDir(), "record")
			fake := "#!/usr/bin/env bash\n" +
				"{ printf '%s\\n' \"$@\"; printf 'env:%s\\n' \"${" + defaultBranchKillSwitchEnv + "-unset}\"; } > \"$RECORD_FILE\"\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(fake), 0o755))

			env := map[string]string{}
			for key := range step.Env {
				env[key] = ""
			}
			env["AGENT"] = "code"
			env["FULLSEND_DIR"] = ".fullsend"
			env[defaultBranchKillSwitchEnv] = tt.input
			env["GITHUB_WORKSPACE"] = workspace
			env["PATH"] = bin + string(os.PathListSeparator) + os.Getenv("PATH")
			env["RECORD_FILE"] = record
			cmd := exec.Command("bash", "-c", step.Run)
			cmd.Dir = workspace
			for key, value := range env {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "output: %s", out)

			recorded, err := os.ReadFile(record)
			require.NoError(t, err, "fullsend was not called; output: %s", out)
			lines := strings.Split(strings.TrimSpace(string(recorded)), "\n")
			require.GreaterOrEqual(t, len(lines), 3)
			argv, envLine := lines[:len(lines)-1], lines[len(lines)-1]
			assert.Equal(t, []string{"run", "code"}, argv[:2])
			assert.Equal(t, tt.wantFlag, slices.Contains(argv, defaultBranchKillSwitchFlag), "argv: %q", argv)
			assert.Equal(t, "env:unset", envLine, "the CLI must not see %s", defaultBranchKillSwitchEnv)
		})
	}
}
