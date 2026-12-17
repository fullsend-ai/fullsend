package sandbox

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestSandboxImageRelevancePathParity(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/sandbox-images.yml")
	require.NoError(t, err)
	var workflow struct {
		On map[string]struct {
			Paths []string `yaml:"paths"`
		} `yaml:"on"`
		Jobs map[string]struct {
			Steps []struct {
				ID  string `yaml:"id"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	var script string
	for _, step := range workflow.Jobs["changes"].Steps {
		if step.ID == "paths" {
			script = step.Run
		}
	}
	require.NotEmpty(t, script)
	// Match the relevance command, not paths mentioned elsewhere in the script.
	diffs := regexp.MustCompile(`(?m)^\s*if git diff [^\n]* -- ([^;\n]+); then\s*$`).FindAllStringSubmatch(script, -1)
	require.Len(t, diffs, 1, "expected one inline git diff relevance path list")
	inlinePaths := strings.Fields(diffs[0][1])
	require.NotEmpty(t, inlinePaths)
	for _, event := range []string{"push", "pull_request"} {
		t.Run(event, func(t *testing.T) {
			paths := workflow.On[event].Paths
			require.NotEmpty(t, paths, "on.%s.paths must be declared", event)
			normalized := make([]string, 0, len(paths))
			for _, path := range paths {
				// Git directory pathspecs recurse without GitHub's /** suffix.
				normalized = append(normalized, strings.TrimSuffix(path, "/**"))
			}
			assert.ElementsMatch(t, normalized, inlinePaths,
				"on.%s.paths and the inline git diff relevance paths must stay in sync", event)
		})
	}
}

func TestSandboxImageRelevanceGuard(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	data, err := os.ReadFile("../../.github/workflows/sandbox-images.yml")
	require.NoError(t, err)
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				ID  string `yaml:"id"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(data, &workflow))
	var script string
	for _, step := range workflow.Jobs["changes"].Steps {
		if step.ID == "paths" {
			script = step.Run
		}
	}
	require.NotEmpty(t, script)
	repo, err := filepath.Abs("../..")
	require.NoError(t, err)
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	gitRun := func(dir string, input string, args ...string) string {
		t.Helper()
		cmd := exec.Command(git, args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	gitRun(root, "", "clone", "--quiet", "--shared", "--no-checkout", repo, checkout)
	head := gitRun(checkout, "", "rev-parse", "HEAD")
	gitRun(checkout, "", "update-ref", "--no-deref", "HEAD", head)
	// No fixture commits, signing setup, or hooks are needed. An empty tree
	// provides a distinct base with relevant changes against this checkout.
	base := gitRun(checkout, "", "mktree")
	// Keep every entry except README.md unchanged, so this is a nonempty
	// irrelevant diff without creating a commit or invoking commit hooks.
	readmeBlob := gitRun(checkout, "image relevance fixture\n", "hash-object", "-w", "--stdin")
	entries := strings.Split(gitRun(checkout, "", "ls-tree", head), "\n")
	for i, entry := range entries {
		if strings.HasSuffix(entry, "\tREADME.md") {
			entries[i] = "100644 blob " + readmeBlob + "\tREADME.md"
		}
	}
	readmeTree := gitRun(checkout, strings.Join(entries, "\n")+"\n", "mktree")
	require.Equal(t, "README.md", gitRun(checkout, "", "diff", "--name-only", head, readmeTree))
	for _, tt := range []struct {
		name       string
		nonRepo    bool
		missingRef bool
		missingGit bool
		external   bool
		unchanged  bool
		readmeOnly bool
		want       string
		warning    bool
	}{
		{name: "detached relevant checkout", want: "true"},
		{name: "unchanged checkout", unchanged: true, want: "false"},
		{name: "README-only change", readmeOnly: true, want: "false"},
		{name: "missing CI refs", missingRef: true, want: "true", warning: true},
		{name: "non-repository", nonRepo: true, want: "true", warning: true},
		{name: "git unavailable", missingGit: true, want: "true", warning: true},
		{name: "ambient external diff cannot suppress validation", external: true, want: "true"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			old, next := base, head
			if tt.unchanged {
				old = head
			}
			if tt.readmeOnly {
				old, next = head, readmeTree
			}
			if tt.missingRef {
				old, next = "", ""
			}
			cmd := exec.Command(bash, "-e", "-o", "pipefail", "-c", script)
			cmd.Dir = checkout
			if tt.nonRepo {
				cmd.Dir = root
			}
			cmd.Env = append(os.Environ(), "EVENT=merge_group", "BASE_SHA="+old, "HEAD_SHA="+next, "GITHUB_OUTPUT="+output)
			if tt.missingGit {
				cmd.Env = append(cmd.Env, "PATH="+filepath.Join(root, "unavailable"))
			}
			if tt.external {
				helper := filepath.Join(t.TempDir(), "diff-helper")
				require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexit 0\n"), 0o700))
				cmd.Env = append(cmd.Env, "GIT_EXTERNAL_DIFF="+helper, "GIT_EXTERNAL_DIFF_TRUST_EXIT_CODE=1")
			}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			result, err := os.ReadFile(output)
			require.NoError(t, err)
			assert.Equal(t, "relevant="+tt.want+"\n", string(result))
			assert.Equal(t, tt.warning, strings.Contains(string(out), "::warning::"), "%s", out)
		})
	}
}

// TestOpenCodeSDKInstallStaysLocked guards the baked OpenCode plugin SDK
// against supply-chain drift: the image installs it with npm ci, both npm
// commands that touch it skip lifecycle scripts, and every locked package is
// pinned to an npm registry tarball with an integrity hash that npm ci verifies.
func TestOpenCodeSDKInstallStaysLocked(t *testing.T) {
	npmInstall := regexp.MustCompile(`(?:^|\s)npm\s+(ci|install|i)(?:\s|$)`)
	commandSep := regexp.MustCompile(`&&|\|\||;|\n`)
	// check joins shell line continuations, then requires every npm
	// ci/install/i command naming target to be subcommand with --ignore-scripts.
	check := func(t *testing.T, path, target, subcommand string) {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		found := 0
		joined := strings.ReplaceAll(string(data), "\\\n", " ")
		for _, cmd := range commandSep.Split(joined, -1) {
			m := npmInstall.FindStringSubmatch(cmd)
			if m == nil || !strings.Contains(cmd, target) {
				continue
			}
			found++
			cmd = strings.TrimSpace(cmd)
			assert.Equal(t, subcommand, m[1], "%s: SDK install must use npm %s: %s", path, subcommand, cmd)
			assert.Contains(t, strings.Fields(cmd), "--ignore-scripts", "%s: %s", path, cmd)
		}
		require.NotZero(t, found, "no npm install for %s in %s", target, path)
	}
	check(t, "../../images/sandbox/Containerfile", "/usr/local/share/opencode-sdk", "ci")
	check(t, "../../scripts/renovate/update-opencode-checksums.sh", "images/sandbox/opencode-sdk", "install")

	data, err := os.ReadFile("../../images/sandbox/opencode-sdk/package-lock.json")
	require.NoError(t, err)
	var lock struct {
		Packages map[string]struct {
			Resolved  string `json:"resolved"`
			Integrity string `json:"integrity"`
			Link      bool   `json:"link"`
		} `json:"packages"`
	}
	require.NoError(t, json.Unmarshal(data, &lock))
	require.Greater(t, len(lock.Packages), 1, "lockfile lists no dependencies")
	for name, pkg := range lock.Packages {
		if name == "" {
			continue
		}
		assert.False(t, pkg.Link, "%s: linked packages bypass the registry", name)
		assert.True(t, strings.HasPrefix(pkg.Integrity, "sha512-") && len(pkg.Integrity) > len("sha512-"), "%s: integrity %q", name, pkg.Integrity)
		assert.True(t, strings.HasPrefix(pkg.Resolved, "https://registry.npmjs.org/"), "%s: resolved %q", name, pkg.Resolved)
	}
}
