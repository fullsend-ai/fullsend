package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestJiraFixPrivacyPolicy(t *testing.T) {
	for _, source := range []string{"github", "gitlab"} {
		for _, levels := range []struct{ forge, jira, want string }{
			{"all", "metadata", "metadata"}, {"metadata", "all", "metadata"},
			{"all", "none", "none"}, {"none", "metadata", "none"},
		} {
			t.Run(source+"/"+levels.forge+"/"+levels.jira, func(t *testing.T) {
				cfg := "artifacts:\n  by_source:\n    " + source + ": " + levels.forge + "\n    jira: " + levels.jira + "\nprogress:\n  by_source:\n    " + source + ": tools\n    jira: quiet\n"
				dir, output, artifact := prepareFixture(t, cfg)
				event := filepath.Join(t.TempDir(), "event.json")
				if err := os.WriteFile(event, []byte(strings.ReplaceAll(prepareGitHubEvent, "github", source)), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				rc, err := loadRunConfig(filepath.Join(dir, "config.yaml"))
				if err != nil {
					t.Fatalf("%v", err)
				}
				level, rule := resolveRunProgressVerbosity(rc, dir, event, true)
				if got, want := level, "quiet"; got != want {
					t.Errorf("level = %v, want %v", got, want)
				}
				if got, part := rule, "Jira access"; !strings.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
				level, _ = resolveRunProgressVerbosity(rc, dir, event, false)
				if got, want := level, "tools"; got != want {
					t.Errorf("level = %v, want %v: ordinary fixes use only their forge policy", got, want)
				}
				policyFile := newRunPolicyPath(t)
				if err := writeRunArtifactPolicy(policyFile, dir, event, true, nil); err != nil {
					t.Fatalf("writeRunArtifactPolicy: %v", err)
				}
				info, err := os.Stat(policyFile)
				if err != nil {
					t.Fatalf("%v", err)
				}
				if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
					t.Errorf("Mode = %v, want %v", got, want)
				}
				// Even if later configuration or the PR description changes, the
				// recorded restriction cannot be lowered during artifact preparation.
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("artifacts:\n  content: all\n"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				got, err := runPrepareArtifacts(output, artifact, dir, event, &bytes.Buffer{}, policyFile)
				if err != nil {
					t.Fatalf("%v", err)
				}
				if got, want := got, levels.want; got != want {
					t.Errorf("got = %v, want %v", got, want)
				}
				files := preparedFiles(t, artifact)
				for _, file := range files {
					if got, part := file, "transcripts"; strings.Contains(got, part) {
						t.Errorf("unexpected %q in %q", part, got)
					}
				}
				if levels.want == "none" {
					if n := len(files); n != 0 {
						t.Errorf("len(files) = %d, want 0", n)
					}
				} else {
					if got, part := files, prepareTestRunDir+"/metrics.json"; !slices.Contains(got, part) {
						t.Errorf("missing %q in %q", part, got)
					}
				}
			})
		}
	}
}

func TestRunArtifactPolicyFailsClosed(t *testing.T) {
	dir, output, artifact := prepareFixture(t, "")
	path := newRunPolicyPath(t)
	for _, data := range []string{"", "{", `{"version":2,"content":"all"}`, `{"version":1,"content":"unsafe"}`} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_, err := runPrepareArtifacts(output, artifact, dir, "", &bytes.Buffer{}, path)
		if err == nil {
			t.Fatalf("expected an error")
		}
		if n := len(preparedFiles(t, artifact)); n != 0 {
			t.Errorf("len(preparedFiles) = %d, want 0", n)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	_, err := runPrepareArtifacts(output, artifact, dir, "", &bytes.Buffer{}, path)
	if err == nil {
		t.Fatalf("expected an error")
	}
	if n := len(preparedFiles(t, artifact)); n != 0 {
		t.Errorf("len(preparedFiles) = %d, want 0", n)
	}
	if err := writeRunArtifactPolicy(filepath.Join(t.TempDir(), "missing", "policy"), dir, "", true, nil); err == nil {
		t.Fatalf("expected an error from writeRunArtifactPolicy")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("artifacts:\n  content: all\n  by_source:\n    github: all\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "event.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := writeRunArtifactPolicy(path, dir, filepath.Join(dir, "event.json"), true, nil); err == nil {
		t.Fatalf("expected an error from writeRunArtifactPolicy: an unreadable event is not an artifact setting")
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("artifacts: ["), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := writeRunArtifactPolicy(path, dir, "", true, nil); err == nil {
		t.Fatalf("expected an error from writeRunArtifactPolicy: an unparsable config is not an artifact setting")
	}
}

func TestWriteRunArtifactPolicyInvalidSettings(t *testing.T) {
	for _, cfg := range []string{
		"artifacts:\n  content: unsafe\n",
		"artifacts:\n  by_source:\n    jira: unsafe\n",
		"artifacts:\n  by_source:\n    Jira: all\n",
	} {
		for _, jira := range []bool{false, true} {
			dir, output, artifact := prepareFixture(t, cfg)
			path := newRunPolicyPath(t)
			var out bytes.Buffer
			if err := writeRunArtifactPolicy(path, dir, "", jira, ui.New(&out)); err != nil {
				t.Fatalf("writeRunArtifactPolicy: %v", err)
			}
			if got, part := out.String(), "recording artifact content"; !strings.Contains(got, part) {
				t.Errorf("missing %q in %q", part, got)
			}
			policy, err := readRunArtifactPolicy(path)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if got, want := policy.Content, "none"; got != want {
				t.Errorf("policy.Content = %v, want %v", got, want)
			}
			if got, want := policy.JiraAccess, jira; got != want {
				t.Errorf("policy.JiraAccess = %v, want %v: the Jira-access decision is preserved", got, want)
			}
			// The config is still invalid, so preparation also fails closed.
			_, err = runPrepareArtifacts(output, artifact, dir, "", &bytes.Buffer{}, path)
			if err == nil {
				t.Fatalf("expected an error")
			}
			if n := len(preparedFiles(t, artifact)); n != 0 {
				t.Errorf("len(preparedFiles) = %d, want 0", n)
			}
		}
	}
	// A policy-file write failure stays fatal even for invalid settings.
	dir, _, _ := prepareFixture(t, "artifacts:\n  content: unsafe\n")
	if err := writeRunArtifactPolicy(filepath.Join(t.TempDir(), "missing", "policy"), dir, "", false, nil); err == nil {
		t.Fatalf("expected an error from writeRunArtifactPolicy")
	}
}

func TestPrepareArtifactsRunnerPolicyFlag(t *testing.T) {
	dir, output, artifact := prepareFixture(t, "artifacts:\n  by_source:\n    jira: metadata\n")
	path := newRunPolicyPath(t)
	if err := writeRunArtifactPolicy(path, dir, "", true, nil); err != nil {
		t.Fatalf("writeRunArtifactPolicy: %v", err)
	}
	level, err := runPrepareCmd(t, "--output-dir", output, "--artifact-dir", artifact, "--fullsend-dir", dir, "--run-policy-file", path)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if got, want := level, "metadata"; got != want {
		t.Errorf("level = %v, want %v", got, want)
	}
	_, err = runPrepareCmd(t, "--output-dir", output, "--artifact-dir", artifact, "--fullsend-dir", dir, "--run-policy-file", "")
	if err == nil {
		t.Fatalf("expected an error: an explicitly supplied empty path must not bypass policy validation")
	}
	if n := len(preparedFiles(t, artifact)); n != 0 {
		t.Errorf("len(preparedFiles) = %d, want 0", n)
	}
	if got, part := publicTranscriptWarning(artifactResolution{source: "github", level: "all", jiraAccess: true}), "Run can read jira"; !strings.Contains(got, part) {
		t.Errorf("missing %q in %q", part, got)
	}
}

// CI allocates an empty policy file before the run. When startup fails before
// the runner records the policy, that file stays empty; it must never be read
// as "no Jira access", whatever artifacts.content allows.
func TestRunArtifactPolicyEarlyStartupFailureWithholds(t *testing.T) {
	dir, output, artifact := prepareFixture(t, "artifacts:\n  content: all\n")
	path := newRunPolicyPath(t)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var stderr bytes.Buffer
	level, err := runPrepareArtifacts(output, artifact, dir, "", &stderr, path)
	if err == nil {
		t.Fatalf("expected an error")
	}
	if n := len(level); n != 0 {
		t.Errorf("len(level) = %d, want 0", n)
	}
	if got, part := err.Error(), "policy is empty"; !strings.Contains(got, part) {
		t.Errorf("missing %q in %q", part, got)
	}
	if got, part := stderr.String(), "run stopped before recording it"; !strings.Contains(got, part) {
		t.Errorf("missing %q in %q", part, got)
	}
	if n := len(preparedFiles(t, artifact)); n != 0 {
		t.Errorf("len(preparedFiles) = %d, want 0: the raw output must not be uploaded in its place", n)
	}
	_, err = readRunArtifactPolicy(path)
	if err, want := err, "policy is empty"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want substring %q", err, want)
	}
	if err := os.WriteFile(path, []byte(" \n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err = readRunArtifactPolicy(path)
	if err, want := err, "policy is empty"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want substring %q", err, want)
	}
}

func newRunPolicyPath(t *testing.T) string {
	t.Helper()
	root := os.Getenv("RUNNER_TEMP")
	if root == "" {
		root = os.TempDir()
	}
	dir, err := os.MkdirTemp(root, "fullsend-artifact-policy.")
	if err != nil {
		t.Fatalf("%v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "policy.json")
}
