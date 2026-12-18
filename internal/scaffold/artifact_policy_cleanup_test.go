package scaffold

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitLabPolicyAllocation(t *testing.T) string {
	t.Helper()
	raw, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	require.NoError(t, err)
	body := string(raw)
	start := strings.Index(body, `_FS_ARTIFACT_POLICY_ROOT=`)
	require.Greater(t, start, 0)
	end := strings.Index(body[start:], "\n_FS_POLICY_ARGS=")
	require.Greater(t, end, 0)
	return body[start : start+end]
}

func gitLabExitTrap(t *testing.T) string {
	t.Helper()
	raw, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	require.NoError(t, err)
	body := string(raw)
	start := strings.Index(body, "_FS_EXIT_CLEANUP=()")
	end := strings.Index(body, "trap '_fs_exit_cleanup' EXIT")
	require.Greater(t, end, start)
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
					require.NoError(t, err, string(logs))
					data, err := os.ReadFile(output)
					require.NoError(t, err)
					name := strings.TrimSpace(strings.TrimPrefix(string(data), "path="))
					assert.Equal(t, filepath.Clean(name), name)
					assert.Equal(t, root, filepath.Dir(filepath.Dir(name)))
					info, err := os.Stat(name)
					require.NoError(t, err)
					assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
					info, err = os.Stat(filepath.Dir(name))
					require.NoError(t, err)
					assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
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
			require.NoError(t, err, string(out))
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
				require.NoError(t, os.Mkdir(dir, 0o700))
				oidc, gcp := filepath.Join(root, "oidc"), filepath.Join(root, "gcp")
				policy, leftover := filepath.Join(dir, "policy.json"), filepath.Join(dir, ".policy-interrupted")
				for _, name := range []string{oidc, gcp, policy, leftover} {
					require.NoError(t, os.WriteFile(name, []byte("fixture"), 0o600))
				}
				if fail == "policy" {
					require.NoError(t, os.Mkdir(filepath.Join(dir, "unexpected"), 0o700))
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
					require.NoError(t, err, string(out))
				} else {
					var exit *exec.ExitError
					require.ErrorAs(t, err, &exit)
					assert.Equal(t, status, exit.ExitCode(), string(out))
				}
				if fail != "oidc" {
					assert.NoFileExists(t, oidc)
				}
				assert.NoFileExists(t, gcp)
				assert.NoFileExists(t, policy)
				assert.NoFileExists(t, leftover)
				if fail == "policy" {
					assert.Contains(t, string(out), "artifact policy directory cleanup failed")
				} else {
					assert.NoDirExists(t, dir)
				}
				if fail == "oidc" {
					assert.Contains(t, string(out), "OIDC credential cleanup failed")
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
			require.NoError(t, os.Mkdir(dir, 0o700))
			policy := filepath.Join(dir, "policy.json")
			require.NoError(t, os.WriteFile(policy, []byte("fixture"), 0o600))
			leftover := filepath.Join(dir, ".policy-interrupted")
			require.NoError(t, os.WriteFile(leftover, []byte("fixture"), 0o600))
			switch scenario {
			case "unexpected entry":
				require.NoError(t, os.Mkdir(filepath.Join(dir, "unexpected"), 0o700))
			case "outside root":
				root = t.TempDir()
			case "symlink":
				link := filepath.Join(root, "fullsend-artifact-policy.link")
				require.NoError(t, os.Symlink(dir, link))
				policy = filepath.Join(link, "policy.json")
			}
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", loadRootActionSteps(t)["Remove run artifact policy"].Run)
			cmd.Env = append(os.Environ(), "ARTIFACT_POLICY_FILE="+policy, "RUNNER_TEMP="+root+"/")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			switch scenario {
			case "outside root", "symlink":
				assert.FileExists(t, policy)
				assert.FileExists(t, leftover)
				assert.Contains(t, string(out), "refused an unexpected path")
			default:
				assert.NoFileExists(t, policy)
				assert.NoFileExists(t, leftover)
				if scenario == "leftover" {
					assert.NoDirExists(t, dir)
				} else {
					assert.Contains(t, string(out), "directory cleanup failed")
				}
			}
		})
	}
}
