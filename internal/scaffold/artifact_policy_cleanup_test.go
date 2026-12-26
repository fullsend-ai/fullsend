package scaffold

import (
	"errors"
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
	if err != nil {
		t.Fatalf("%v", err)
	}
	body := string(raw)
	start := strings.Index(body, `_FS_ARTIFACT_POLICY_ROOT=`)
	if start <= 0 {
		t.Fatalf("start = %d, want greater than %d", start, 0)
	}
	end := strings.Index(body[start:], "\n_FS_POLICY_ARGS=")
	if end <= 0 {
		t.Fatalf("end = %d, want greater than %d", end, 0)
	}
	return body[start : start+end]
}

func gitLabExitTrap(t *testing.T) string {
	t.Helper()
	raw, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	if err != nil {
		t.Fatalf("%v", err)
	}
	body := string(raw)
	start := strings.Index(body, "_FS_EXIT_CLEANUP=()")
	end := strings.Index(body, "trap '_fs_exit_cleanup' EXIT")
	if end <= start {
		t.Fatalf("end = %d, want greater than %d", end, start)
	}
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
					if err != nil {
						t.Fatalf("%v: %s", err, string(logs))
					}
					data, err := os.ReadFile(output)
					if err != nil {
						t.Fatalf("%v", err)
					}
					name := strings.TrimSpace(strings.TrimPrefix(string(data), "path="))
					if got, want := name, filepath.Clean(name); got != want {
						t.Errorf("name = %v, want %v", got, want)
					}
					if got, want := filepath.Dir(filepath.Dir(name)), root; got != want {
						t.Errorf("Dir = %v, want %v", got, want)
					}
					info, err := os.Stat(name)
					if err != nil {
						t.Fatalf("%v", err)
					}
					if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
						t.Errorf("Mode = %v, want %v", got, want)
					}
					info, err = os.Stat(filepath.Dir(name))
					if err != nil {
						t.Fatalf("%v", err)
					}
					if got, want := info.Mode().Perm(), os.FileMode(0o700); got != want {
						t.Errorf("Mode = %v, want %v", got, want)
					}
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
			if err != nil {
				t.Fatalf("%v: %s", err, string(out))
			}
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
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
				oidc, gcp := filepath.Join(root, "oidc"), filepath.Join(root, "gcp")
				policy, leftover := filepath.Join(dir, "policy.json"), filepath.Join(dir, ".policy-interrupted")
				for _, name := range []string{oidc, gcp, policy, leftover} {
					if err := os.WriteFile(name, []byte("fixture"), 0o600); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
				}
				if fail == "policy" {
					if err := os.Mkdir(filepath.Join(dir, "unexpected"), 0o700); err != nil {
						t.Fatalf("Mkdir: %v", err)
					}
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
					if err != nil {
						t.Fatalf("%v: %s", err, string(out))
					}
				} else {
					var exit *exec.ExitError
					if !errors.As(err, &exit) {
						t.Fatalf("expected an exit error, got %v", err)
					}
					if got, want := exit.ExitCode(), status; got != want {
						t.Errorf("ExitCode = %v, want %v: %s", got, want, string(out))
					}
				}
				if fail != "oidc" {
					if _, err := os.Lstat(oidc); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("expected %q to be absent, stat error = %v", oidc, err)
					}
				}
				if _, err := os.Lstat(gcp); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %q to be absent, stat error = %v", gcp, err)
				}
				if _, err := os.Lstat(policy); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %q to be absent, stat error = %v", policy, err)
				}
				if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %q to be absent, stat error = %v", leftover, err)
				}
				if fail == "policy" {
					if got, part := string(out), "artifact policy directory cleanup failed"; !strings.Contains(got, part) {
						t.Errorf("missing %q in %q", part, got)
					}
				} else {
					if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("expected %q to be absent, stat error = %v", dir, err)
					}
				}
				if fail == "oidc" {
					if got, part := string(out), "OIDC credential cleanup failed"; !strings.Contains(got, part) {
						t.Errorf("missing %q in %q", part, got)
					}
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
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			policy := filepath.Join(dir, "policy.json")
			if err := os.WriteFile(policy, []byte("fixture"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			leftover := filepath.Join(dir, ".policy-interrupted")
			if err := os.WriteFile(leftover, []byte("fixture"), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			switch scenario {
			case "unexpected entry":
				if err := os.Mkdir(filepath.Join(dir, "unexpected"), 0o700); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			case "outside root":
				root = t.TempDir()
			case "symlink":
				link := filepath.Join(root, "fullsend-artifact-policy.link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
				policy = filepath.Join(link, "policy.json")
			}
			cmd := exec.Command("bash", "-euo", "pipefail", "-c", loadRootActionSteps(t)["Remove run artifact policy"].Run)
			cmd.Env = append(os.Environ(), "ARTIFACT_POLICY_FILE="+policy, "RUNNER_TEMP="+root+"/")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, string(out))
			}
			switch scenario {
			case "outside root", "symlink":
				if info, err := os.Stat(policy); err != nil || !info.Mode().IsRegular() {
					t.Errorf("expected a regular file at %q, stat error = %v", policy, err)
				}
				if info, err := os.Stat(leftover); err != nil || !info.Mode().IsRegular() {
					t.Errorf("expected a regular file at %q, stat error = %v", leftover, err)
				}
				if got, part := string(out), "refused an unexpected path"; !strings.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
			default:
				if _, err := os.Lstat(policy); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %q to be absent, stat error = %v", policy, err)
				}
				if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected %q to be absent, stat error = %v", leftover, err)
				}
				if scenario == "leftover" {
					if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("expected %q to be absent, stat error = %v", dir, err)
					}
				} else {
					if got, part := string(out), "directory cleanup failed"; !strings.Contains(got, part) {
						t.Errorf("missing %q in %q", part, got)
					}
				}
			}
		})
	}
}
