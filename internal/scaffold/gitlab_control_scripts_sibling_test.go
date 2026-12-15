package scaffold

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gitlabSourceLineIndex returns the byte offset of the line in s that sources
// the sibling script name (`. "<dir>/<name>"`), or -1. Control scripts source
// their siblings from their own directory (#10283) and the agent script still
// uses the CI_PROJECT_DIR checkout path; both forms match.
func gitlabSourceLineIndex(s, name string) int {
	re := regexp.MustCompile(`(?m)^\. "[^"\n]*/` + regexp.QuoteMeta(name) + `"$`)
	loc := re.FindStringIndex(s)
	if loc == nil {
		return -1
	}
	return loc[0]
}

func TestGitLabSourceLineIndex(t *testing.T) {
	s := "# . \"x/pin.sh\"\necho pin.sh\n. \"${_fs_dir}/pin.sh\"\n"
	assert.Equal(t, strings.Index(s, `. "${_fs_dir}`), gitlabSourceLineIndex(s, "pin.sh"))
	assert.Equal(t, -1, gitlabSourceLineIndex(s, "other.sh"))
	assert.Equal(t, -1, gitlabSourceLineIndex("x. \"a/pin.sh\"\n", "pin.sh"))
}

// gitlabSiblingSourcingScripts are the control-job scripts (and the helpers
// they source) that must find sibling scripts relative to their own location
// rather than through a CI_PROJECT_DIR checkout (#10283).
var gitlabSiblingSourcingScripts = []string{
	gitlabInstallCLIScriptPath,
	gitlabPinCIJobIdentityScriptPath,
	gitlabRunPollJobScriptPath,
	gitlabRunDispatcherJobScriptPath,
}

// TestGitLabControlScripts_NoCheckoutScriptLookup guards that the control
// scripts never locate a script through the .gitlab/ci/scripts checkout path.
// Comments and diagnostic echo text may still name the path; every source line
// must use the script's own directory.
func TestGitLabControlScripts_NoCheckoutScriptLookup(t *testing.T) {
	sourceLine := regexp.MustCompile(`^\. "\$\{_fs_[a-z_]+_dir\}/[a-z-]+\.sh"$`)
	for _, path := range gitlabSiblingSourcingScripts {
		t.Run(path, func(t *testing.T) {
			s := gitlabPerRepoText(t, path)
			sourced := 0
			for i, line := range strings.Split(s, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "#") {
					continue
				}
				if strings.Contains(trimmed, ".gitlab/ci/scripts") {
					assert.True(t, strings.HasPrefix(trimmed, "echo "),
						"%s:%d references .gitlab/ci/scripts outside a comment or diagnostic: %s", path, i+1, line)
				}
				assert.NotContains(t, trimmed, "CI_PROJECT_DIR", "%s:%d", path, i+1)
				if strings.HasPrefix(trimmed, ". ") || strings.HasPrefix(trimmed, "source ") {
					sourced++
					if path == gitlabPinCIJobIdentityScriptPath {
						assert.Equal(t, `. "${_fs_trust}"`, trimmed, "%s:%d", path, i+1)
						continue
					}
					assert.Regexp(t, sourceLine, trimmed, "%s:%d must source a sibling of the script", path, i+1)
				}
			}
			assert.NotZero(t, sourced, "%s sources no sibling script", path)
		})
	}
}

// siblingControlLayout copies the real script at relPath into its own
// directory outside any project checkout, next to marker stubs for each
// sibling it sources. It also builds a project checkout whose
// .gitlab/ci/scripts holds failing stubs with the same names, so a script
// that still looked there would print WRONG and exit 97.
func siblingControlLayout(t *testing.T, relPath string, siblingStubs map[string]string) (scriptDir, projectDir string) {
	t.Helper()
	scriptDir = filepath.Join(t.TempDir(), "control")
	require.NoError(t, os.MkdirAll(scriptDir, 0o755))
	content, err := GitLabPerRepoFile(relPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(scriptDir, filepath.Base(relPath)), content, 0o644))

	projectDir = t.TempDir()
	checkoutScripts := filepath.Join(projectDir, ".gitlab", "ci", "scripts")
	require.NoError(t, os.MkdirAll(checkoutScripts, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(checkoutScripts, filepath.Base(relPath)),
		[]byte("echo WRONG:"+filepath.Base(relPath)+"\nexit 97\n"), 0o644))
	for name, body := range siblingStubs {
		require.NoError(t, os.WriteFile(filepath.Join(scriptDir, name), []byte(body), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(checkoutScripts, name),
			[]byte("echo WRONG:"+name+"\nexit 97\n"), 0o644))
	}
	return scriptDir, projectDir
}

type siblingInvocation struct {
	name string
	// noSlash sources the script by bare name from its own directory, so
	// BASH_SOURCE[0] has no "/".
	noSlash bool
	// projectDir sets CI_PROJECT_DIR to the decoy checkout.
	projectDir bool
	// bashSourceEnv puts BASH_SOURCE, naming the decoy checkout copy, in the
	// environment bash starts with. Bash then replaces its own BASH_SOURCE
	// array with that string, so the scripts must refuse to run.
	bashSourceEnv bool
}

var siblingInvocations = []siblingInvocation{
	{name: "absolute path, decoy CI_PROJECT_DIR", projectDir: true},
	{name: "absolute path, no CI_PROJECT_DIR"},
	{name: "bare name, decoy CI_PROJECT_DIR", noSlash: true, projectDir: true},
}

// inheritedBashSource puts BASH_SOURCE in the starting environment.
var inheritedBashSource = siblingInvocation{name: "inherited BASH_SOURCE", projectDir: true, bashSourceEnv: true}

const inheritedBashSourceError = "ERROR: BASH_SOURCE is set in the job environment"

func runSiblingControlScript(t *testing.T, inv siblingInvocation, scriptDir, projectDir, base string, env ...string) (string, error) {
	t.Helper()
	target := filepath.Join(scriptDir, base)
	workDir := t.TempDir()
	if inv.noSlash {
		target = base
		workDir = scriptDir
	}
	// The noSlash case relies on bash's fallback from a PATH search to the
	// current directory; PATH must not contain scriptDir.
	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"; echo FELL_THROUGH`)
	cmd.Dir = workDir
	cmd.Env = append([]string{
		"SCRIPT=" + target,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
	}, env...)
	if inv.projectDir {
		cmd.Env = append(cmd.Env, "CI_PROJECT_DIR="+projectDir)
	}
	if inv.bashSourceEnv {
		cmd.Env = append(cmd.Env, "BASH_SOURCE="+filepath.Join(projectDir, ".gitlab", "ci", "scripts", base))
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestGitLabControlScripts_SourceSiblingsFromOwnDirectory(t *testing.T) {
	cases := []struct {
		script string
		stubs  map[string]string
		env    []string
		want   []string
	}{
		{
			script: gitlabInstallCLIScriptPath,
			// Exit after the CA-trust step: the CLI install itself is
			// covered by runInstallFullsendCLIScript.
			stubs: map[string]string{
				"trust-ci-server-ca.sh": "echo SIBLING:trust-ci-server-ca.sh\nexit 0\n",
			},
			want: []string{"SIBLING:trust-ci-server-ca.sh"},
		},
		{
			script: gitlabRunPollJobScriptPath,
			stubs: map[string]string{
				"pin-ci-job-identity.sh":      "echo SIBLING:pin-ci-job-identity.sh\nFULLSEND_PINNED_GITLAB_URL=https://gitlab.example\n",
				"select-gitlab-role-token.sh": "echo SIBLING:select-gitlab-role-token.sh\nexit 0\n",
			},
			want: []string{"SIBLING:pin-ci-job-identity.sh", "SIBLING:select-gitlab-role-token.sh"},
		},
		{
			script: gitlabRunDispatcherJobScriptPath,
			stubs: map[string]string{
				"install-fullsend-cli.sh":     "echo SIBLING:install-fullsend-cli.sh\n",
				"pin-ci-job-identity.sh":      "echo SIBLING:pin-ci-job-identity.sh\nFULLSEND_PINNED_GITLAB_URL=https://gitlab.example\nFULLSEND_PINNED_PROJECT_PATH=group/project\n",
				"select-gitlab-role-token.sh": "echo SIBLING:select-gitlab-role-token.sh\nexit 0\n",
			},
			want: []string{"SIBLING:install-fullsend-cli.sh", "SIBLING:pin-ci-job-identity.sh", "SIBLING:select-gitlab-role-token.sh"},
		},
	}
	for _, tc := range cases {
		for _, inv := range siblingInvocations {
			t.Run(filepath.Base(tc.script)+"/"+inv.name, func(t *testing.T) {
				scriptDir, projectDir := siblingControlLayout(t, tc.script, tc.stubs)
				env := tc.env
				if tc.script == gitlabRunDispatcherJobScriptPath {
					// A payload the never-routed filter does not drop, so
					// the dispatcher reaches the CLI install.
					payload := filepath.Join(t.TempDir(), "payload.json")
					require.NoError(t, os.WriteFile(payload, []byte("{}"), 0o644))
					env = append(env, "TRIGGER_PAYLOAD="+payload)
				}
				out, err := runSiblingControlScript(t, inv, scriptDir, projectDir, filepath.Base(tc.script), env...)
				require.NoError(t, err, "output: %s", out)
				assert.NotContains(t, out, "WRONG:")
				assert.NotContains(t, out, "FELL_THROUGH", "the last sibling stub exits the job")
				last := -1
				for _, marker := range tc.want {
					idx := strings.Index(out, marker)
					require.NotEqual(t, -1, idx, "missing %s in output: %s", marker, out)
					assert.Greater(t, idx, last, "siblings sourced out of order: %s", out)
					last = idx
				}
			})
		}
		t.Run(filepath.Base(tc.script)+"/"+inheritedBashSource.name, func(t *testing.T) {
			scriptDir, projectDir := siblingControlLayout(t, tc.script, tc.stubs)
			env := tc.env
			if tc.script == gitlabRunDispatcherJobScriptPath {
				payload := filepath.Join(t.TempDir(), "payload.json")
				require.NoError(t, os.WriteFile(payload, []byte("{}"), 0o644))
				env = append(env, "TRIGGER_PAYLOAD="+payload)
			}
			out, err := runSiblingControlScript(t, inheritedBashSource, scriptDir, projectDir, filepath.Base(tc.script), env...)
			require.Error(t, err, "an inherited BASH_SOURCE must fail closed; output: %s", out)
			assert.Contains(t, out, inheritedBashSourceError)
			assert.NotContains(t, out, "WRONG:", "the inherited path must never be sourced")
			assert.NotContains(t, out, "SIBLING:", "nothing is sourced once BASH_SOURCE is untrusted")
			assert.NotContains(t, out, "FELL_THROUGH")
		})
	}
}

// TestGitLabControlScripts_InheritedBashSourceReplacesArray documents the
// bash behavior the BASH_SOURCE guard exists for: a BASH_SOURCE value in the
// starting environment replaces bash's own array, so a sourced script would
// otherwise resolve its siblings next to an attacker-chosen path.
func TestGitLabControlScripts_InheritedBashSourceReplacesArray(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "probe.sh"),
		[]byte(`echo "SRC=${BASH_SOURCE[0]}"; declare -p BASH_SOURCE`+"\n"), 0o644))
	cmd := exec.Command("bash", "-c", `. "$1"`, "bash", filepath.Join(dir, "probe.sh"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "BASH_SOURCE=/decoy/probe.sh"}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "output: %s", out)
	assert.Contains(t, string(out), "SRC=/decoy/probe.sh")
	assert.NotContains(t, string(out), "declare -a")
}

// TestPinCIJobIdentity_TrustScriptFromOwnDirectory runs the real identity pin
// and CA-trust scripts from a directory outside any checkout. CI_PROJECT_DIR
// names a checkout whose trust-ci-server-ca.sh fails, or no checkout at all,
// so the pin succeeds only if it sources the sibling copy.
func TestPinCIJobIdentity_TrustScriptFromOwnDirectory(t *testing.T) {
	trust, err := GitLabPerRepoFile(".gitlab/ci/scripts/trust-ci-server-ca.sh")
	require.NoError(t, err)
	for _, inv := range siblingInvocations {
		t.Run(inv.name, func(t *testing.T) {
			scriptDir, projectDir := siblingControlLayout(t, gitlabPinCIJobIdentityScriptPath,
				map[string]string{"trust-ci-server-ca.sh": string(trust)})
			st := &pinAPIState{
				jobJSON:      pinJobJSONWithSHA("42", "100", "main", testPinnedSHA),
				projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
				branchJSON:   `{"name":"main","protected":true}`,
				pipelineJSON: `{"id":100,"source":"api"}`,
			}
			srv := startPinAPI(t, st)
			t.Cleanup(srv.Close)

			env := append([]string{
				"PATH=" + noRetryCurlDir(t) + string(os.PathListSeparator) + os.Getenv("PATH"),
				"RUNNER_TEMP=" + t.TempDir(),
				"FULLSEND_ADMIT_SOURCE=api",
				"CI_JOB_TOKEN=job-token",
			}, pinTLSEnv(t, srv)...)
			out, err := runSiblingControlScript(t, inv, scriptDir, projectDir, "pin-ci-job-identity.sh", env...)
			require.NoError(t, err, "output: %s", out)
			assert.NotContains(t, out, "WRONG:")
			assert.Contains(t, out, "FELL_THROUGH")
			assert.True(t, st.jobAuth.Load(), "the pin must reach the job lookup")
		})
	}
	t.Run(inheritedBashSource.name, func(t *testing.T) {
		scriptDir, projectDir := siblingControlLayout(t, gitlabPinCIJobIdentityScriptPath,
			map[string]string{"trust-ci-server-ca.sh": "echo SIBLING:trust-ci-server-ca.sh\n"})
		st := admittedPinState(pinJobJSONWithSHA("42", "100", "main", testPinnedSHA))
		srv := startPinAPI(t, st)
		t.Cleanup(srv.Close)
		env := append([]string{
			"PATH=" + noRetryCurlDir(t) + string(os.PathListSeparator) + os.Getenv("PATH"),
			"RUNNER_TEMP=" + t.TempDir(),
			"FULLSEND_ADMIT_SOURCE=api",
			"CI_JOB_TOKEN=job-token",
		}, pinTLSEnv(t, srv)...)
		out, err := runSiblingControlScript(t, inheritedBashSource, scriptDir, projectDir, "pin-ci-job-identity.sh", env...)
		require.Error(t, err, "an inherited BASH_SOURCE must fail closed; output: %s", out)
		assert.Contains(t, out, inheritedBashSourceError)
		assert.NotContains(t, out, "WRONG:")
		assert.NotContains(t, out, "SIBLING:")
		assert.NotContains(t, out, "FELL_THROUGH")
		assert.False(t, st.jobAuth.Load(), "the pin must stop before any API call")
	})
}

const testPinnedSHA = "0123456789abcdef0123456789abcdef01234567"

func pinJobJSONWithSHA(projectID, pipelineID, ref string, sha any) string {
	shaJSON, err := json.Marshal(sha)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf(`{"id":9,"ref":%q,"pipeline":{"id":%s,"project_id":%s,"ref":%q,"sha":%s}}`,
		ref, pipelineID, projectID, ref, shaJSON)
}

// sourcePinScriptSHA sources the identity pin and reports FULLSEND_PINNED_SHA
// both in the sourcing shell and in a child process (to prove the export).
// strict selects set -euo pipefail; without it the shell keeps running after a
// failed pin so the failure path's unsets can be observed.
func sourcePinScriptSHA(t *testing.T, st *pinAPIState, strict bool, extraEnv ...string) (string, error) {
	t.Helper()
	root, script := writePinCIJobIdentityScripts(t)
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)
	prefix := "set -euo pipefail; "
	if !strict {
		prefix = ""
	}
	cmd := exec.Command("bash", "-c", prefix+`. "$SCRIPT"; echo "PIN_STATUS=$?"; echo "PINNED_PROJECT=${FULLSEND_PINNED_PROJECT_ID-unset}"; echo "SHA=${FULLSEND_PINNED_SHA-unset}"; echo "CHILD_SHA=$(bash -c 'echo "${FULLSEND_PINNED_SHA-unset}"')"`)
	cmd.Env = append(append([]string{
		"SCRIPT=" + script,
		"PATH=" + noRetryCurlDir(t) + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"FULLSEND_ADMIT_SOURCE=api",
		"CI_JOB_TOKEN=job-token",
	}, pinTLSEnv(t, srv)...), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

const (
	overriddenCommitSHA = "ffffffffffffffffffffffffffffffffffffffff"
	inheritedPinnedSHA  = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

func admittedPinState(jobJSON string) *pinAPIState {
	return &pinAPIState{
		jobJSON:      jobJSON,
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"api"}`,
	}
}

func TestPinCIJobIdentity_ExportsPinnedSHAFromJobRecord(t *testing.T) {
	out, err := sourcePinScriptSHA(t, admittedPinState(pinJobJSONWithSHA("42", "100", "main", testPinnedSHA)), true,
		"CI_COMMIT_SHA="+overriddenCommitSHA,
		"FULLSEND_PINNED_SHA="+inheritedPinnedSHA,
		"CI_COMMIT_REF_NAME=main",
	)
	require.NoError(t, err, "output: %s", out)
	assert.Contains(t, out, "PINNED_PROJECT=42")
	assert.Contains(t, out, "SHA="+testPinnedSHA+"\n")
	assert.Contains(t, out, "CHILD_SHA="+testPinnedSHA+"\n", "FULLSEND_PINNED_SHA must be exported")
	assert.NotContains(t, out, overriddenCommitSHA)
	assert.NotContains(t, out, inheritedPinnedSHA)
	assert.NotContains(t, out, "WARNING")
}

func TestPinCIJobIdentity_PinnedSHAUnsetWhenMissingOrMalformed(t *testing.T) {
	cases := map[string]string{
		"missing":          pinJobJSON("42", "100", "main"),
		"null":             pinJobJSONWithSHA("42", "100", "main", nil),
		"empty":            pinJobJSONWithSHA("42", "100", "main", ""),
		"number":           pinJobJSONWithSHA("42", "100", "main", 1234567890),
		"uppercase":        pinJobJSONWithSHA("42", "100", "main", strings.ToUpper(testPinnedSHA)),
		"short":            pinJobJSONWithSHA("42", "100", "main", testPinnedSHA[:39]),
		"long":             pinJobJSONWithSHA("42", "100", "main", testPinnedSHA+"0"),
		"non-hex":          pinJobJSONWithSHA("42", "100", "main", "g"+testPinnedSHA[1:]),
		"trailing newline": pinJobJSONWithSHA("42", "100", "main", testPinnedSHA[:39]+"\n"),
		"newline appended": pinJobJSONWithSHA("42", "100", "main", testPinnedSHA+"\n"),
		"embedded line":    pinJobJSONWithSHA("42", "100", "main", "x\n"+testPinnedSHA),
		"object":           pinJobJSONWithSHA("42", "100", "main", map[string]string{"sha": testPinnedSHA}),
	}
	for name, jobJSON := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := sourcePinScriptSHA(t, admittedPinState(jobJSON), true,
				"CI_COMMIT_SHA="+testPinnedSHA,
				"FULLSEND_PINNED_SHA="+inheritedPinnedSHA,
			)
			require.NoError(t, err, "a missing or malformed sha must not abort the job; output: %s", out)
			assert.Contains(t, out, "PINNED_PROJECT=42", "the pin must still succeed")
			assert.Contains(t, out, "WARNING: CI_JOB_TOKEN job record has no valid pipeline.sha")
			assert.Contains(t, out, "SHA=unset\n")
			assert.Contains(t, out, "CHILD_SHA=unset\n")
			assert.NotContains(t, out, inheritedPinnedSHA)
		})
	}
}

func TestPinCIJobIdentity_PinnedSHAUnsetOnPinFailure(t *testing.T) {
	// A valid sha is read before the ref check, so a failed pin must clear it.
	st := admittedPinState(pinJobJSONWithSHA("42", "100", "release-1.0", testPinnedSHA))
	st.branchJSON = `{"name":"release-1.0","protected":true}`
	out, err := sourcePinScriptSHA(t, st, false, "FULLSEND_PINNED_SHA="+inheritedPinnedSHA)
	require.NoError(t, err, "output: %s", out)
	assert.Contains(t, out, "is not the enrolled default branch")
	assert.Contains(t, out, "PIN_STATUS=1")
	assert.Contains(t, out, "SHA=unset\n")
	assert.Contains(t, out, "CHILD_SHA=unset\n")
	assert.NotContains(t, out, inheritedPinnedSHA)
}

func TestPinCIJobIdentity_InheritedPinnedSHAClearedOnEarlyFailure(t *testing.T) {
	// The inherited value is cleared before the first check that can fail.
	out, err := sourcePinScriptSHA(t, admittedPinState(pinJobJSON("42", "100", "main")), false,
		"FULLSEND_PINNED_SHA="+inheritedPinnedSHA, "CI_JOB_TOKEN=")
	require.NoError(t, err, "output: %s", out)
	assert.Contains(t, out, "CI_JOB_TOKEN is empty")
	assert.Contains(t, out, "SHA=unset\n")
	assert.NotContains(t, out, inheritedPinnedSHA)
}
