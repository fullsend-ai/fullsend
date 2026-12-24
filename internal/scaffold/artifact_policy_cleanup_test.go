package scaffold

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitLabPolicyAllocation(t *testing.T) string {
	t.Helper()
	raw, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	must.NoError(t, err)
	body := string(raw)
	start := strings.Index(body, `_FS_ARTIFACT_POLICY_ROOT=`)
	must.Greater(t, start, 0)
	end := strings.Index(body[start:], "\n_FS_POLICY_ARGS=")
	must.Greater(t, end, 0)
	return body[start : start+end]
}

func gitLabExitTrap(t *testing.T) string {
	t.Helper()
	raw, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	must.NoError(t, err)
	body := string(raw)
	start := strings.Index(body, "_FS_EXIT_CLEANUP=()")
	end := strings.Index(body, "trap '_fs_exit_cleanup' EXIT")
	must.Greater(t, end, start)
	return body[start:end] + "trap '_fs_exit_cleanup' EXIT\n"
}

func TestArtifactPolicyAllocationCanonicalPaths(t *testing.T) {
	if testing.Short() {
		t.Skip("executes shell fixtures")
	}
	for _, platform := range []string{"github", "gitlab"} {
		for _, suffix := range []string{"", "/", "///"} {
			for _, source := range []string{"RUNNER_TEMP", "TMPDIR"} {
				if platform == "github" && source == "TMPDIR" {
					continue
				}
				t.Run(platform+"/"+source+"/"+fmt.Sprint(len(suffix)), func(t *testing.T) {
					root := t.TempDir()
					output := filepath.Join(t.TempDir(), "outputs")
					script := gitLabPolicyAllocation(t)
					if platform == "github" {
						script = loadRootActionSteps(t)["Allocate run artifact policy"].Run
					}
					script = "_FS_EXIT_CLEANUP=()\n" + script
					if platform == "gitlab" {
						script += "\nprintf 'path=%s\\n' \"${_FS_ARTIFACT_POLICY_FILE}\" > \"${GITHUB_OUTPUT}\"\n"
					}
					cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
					cmd.Env = append(os.Environ(), "RUNNER_TEMP=", "TMPDIR=", source+"="+root+suffix, "GITHUB_OUTPUT="+output)
					logs, err := cmd.CombinedOutput()
					must.NoError(t, err, string(logs))
					data, err := os.ReadFile(output)
					must.NoError(t, err)
					name := strings.TrimSpace(strings.TrimPrefix(string(data), "path="))
					check.Equal(t, filepath.Clean(name), name)
					check.Equal(t, root, filepath.Dir(filepath.Dir(name)))
					info, err := os.Stat(name)
					must.NoError(t, err)
					check.Equal(t, os.FileMode(0o600), info.Mode().Perm())
					info, err = os.Stat(filepath.Dir(name))
					must.NoError(t, err)
					check.Equal(t, os.FileMode(0o700), info.Mode().Perm())
				})
			}
		}
	}
}

func TestArtifactPolicyAllocationRootDirectory(t *testing.T) {
	if testing.Short() {
		t.Skip("executes shell fixtures")
	}
	for _, platform := range []string{"github", "gitlab"} {
		t.Run(platform, func(t *testing.T) {
			script := gitLabPolicyAllocation(t)
			if platform == "github" {
				script = loadRootActionSteps(t)["Allocate run artifact policy"].Run
			}
			// Inspect the template without writing into the filesystem root.
			script = `mktemp() { test "$1" = -d; test "$2" = /fullsend-artifact-policy.XXXXXXXX; printf '%s\n' "$FIXTURE_DIR"; }
_FS_EXIT_CLEANUP=()
` + script
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
			cmd.Env = append(os.Environ(), "RUNNER_TEMP=/", "GITHUB_OUTPUT="+filepath.Join(t.TempDir(), "output"), "FIXTURE_DIR="+t.TempDir())
			out, err := cmd.CombinedOutput()
			must.NoError(t, err, string(out))
		})
	}
}

func TestGitLabPolicyCleanupPreservesStatusAndCredentials(t *testing.T) {
	if testing.Short() {
		t.Skip("executes shell fixtures")
	}
	for _, status := range []int{0, 23} {
		for _, fail := range []string{"none", "policy", "oidc"} {
			t.Run(fmt.Sprintf("%d/%s", status, fail), func(t *testing.T) {
				root := t.TempDir()
				dir := filepath.Join(root, "fullsend-artifact-policy.fixture")
				must.NoError(t, os.Mkdir(dir, 0o700))
				oidc, gcp := filepath.Join(root, "oidc"), filepath.Join(root, "gcp")
				policy, leftover := filepath.Join(dir, "policy.json"), filepath.Join(dir, ".policy-interrupted")
				for _, name := range []string{oidc, gcp, policy, leftover} {
					must.NoError(t, os.WriteFile(name, []byte("fixture"), 0o600))
				}
				if fail == "policy" {
					must.NoError(t, os.Mkdir(filepath.Join(dir, "unexpected"), 0o700))
				}
				script := gitLabExitTrap(t) + `
rm() {
 if [ "$FAIL" = oidc ] && [ "${3:-}" = "$OIDC_TOKEN_FILE" ]; then return 1; fi
 command rm "$@"
}
_FS_EXIT_CLEANUP+=("${_FS_ARTIFACT_POLICY_DIR}/policy.json")
exit ` + fmt.Sprint(status)
				cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
				cmd.Env = append(os.Environ(), "FAIL="+fail, "OIDC_TOKEN_FILE="+oidc, "GCP_CRED_CONFIG_FILE="+gcp,
					"_FS_ARTIFACT_POLICY_ROOT="+root, "_FS_ARTIFACT_POLICY_DIR="+dir)
				out, err := cmd.CombinedOutput()
				if status == 0 {
					must.NoError(t, err, string(out))
				} else {
					var exit *exec.ExitError
					must.ErrorAs(t, err, &exit)
					check.Equal(t, status, exit.ExitCode(), string(out))
				}
				if fail != "oidc" {
					check.NoFileExists(t, oidc)
				}
				check.NoFileExists(t, gcp)
				check.NoFileExists(t, policy)
				check.NoFileExists(t, leftover)
				if fail == "policy" {
					check.Contains(t, string(out), "artifact policy directory cleanup failed")
				} else {
					check.NoDirExists(t, dir)
				}
				if fail == "oidc" {
					check.Contains(t, string(out), "OIDC credential cleanup failed")
				}
			})
		}
	}
}

func TestActionPolicyCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("executes shell fixtures")
	}
	for _, scenario := range []string{"leftover", "unexpected entry", "outside root", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "fullsend-artifact-policy.fixture")
			must.NoError(t, os.Mkdir(dir, 0o700))
			policy := filepath.Join(dir, "policy.json")
			must.NoError(t, os.WriteFile(policy, []byte("fixture"), 0o600))
			leftover := filepath.Join(dir, ".policy-interrupted")
			must.NoError(t, os.WriteFile(leftover, []byte("fixture"), 0o600))
			switch scenario {
			case "unexpected entry":
				must.NoError(t, os.Mkdir(filepath.Join(dir, "unexpected"), 0o700))
			case "outside root":
				root = t.TempDir()
			case "symlink":
				link := filepath.Join(root, "fullsend-artifact-policy.link")
				must.NoError(t, os.Symlink(dir, link))
				policy = filepath.Join(link, "policy.json")
			}
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", loadRootActionSteps(t)["Remove run artifact policy"].Run)
			cmd.Env = append(os.Environ(), "ARTIFACT_POLICY_FILE="+policy, "RUNNER_TEMP="+root+"/")
			out, err := cmd.CombinedOutput()
			must.NoError(t, err, string(out))
			switch scenario {
			case "outside root", "symlink":
				check.FileExists(t, policy)
				check.FileExists(t, leftover)
				check.Contains(t, string(out), "refused an unexpected path")
			default:
				check.NoFileExists(t, policy)
				check.NoFileExists(t, leftover)
				if scenario == "leftover" {
					check.NoDirExists(t, dir)
				} else {
					check.Contains(t, string(out), "directory cleanup failed")
				}
			}
		})
	}
}
