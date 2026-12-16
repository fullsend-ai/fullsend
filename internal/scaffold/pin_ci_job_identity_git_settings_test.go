package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sourcePinScriptProbing sources pin-ci-job-identity.sh against the mock API
// with the job's default state, then runs probe in the same job shell, so a
// test can assert the shell's own environment after a successful pin.
// prepare, when non-nil, runs with the job's project directory (the same
// CI_PROJECT_DIR the pin runs under) before the script is sourced, so a test
// can lay files down inside the job's own tree; the environment it returns is
// added to the job environment ahead of the TLS variables. The probe's own
// echoes are the test harness's environment probe (the criteria's no-leak
// assertions exclude them), so a probe echoes variable state, never a seeded
// value it wants to assert is absent.
func sourcePinScriptProbing(t *testing.T, probe string, extraEnv []string, prepare func(root string) []string) string {
	t.Helper()
	root, script := writePinCIJobIdentityScripts(t)
	var prepared []string
	if prepare != nil {
		prepared = prepare(root)
	}
	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"api","user":{"id":7}}`,
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	env := append(append(append([]string{}, extraEnv...), prepared...), pinTLSEnv(t, srv)...)
	out, err := sourcePinScriptWithCommand(t, root, script, `set -euo pipefail; . "$SCRIPT"; `+probe, env)
	require.NoError(t, err, "the pin must succeed; stdout/stderr: %s", out)
	return out
}

// pinClearedNotice returns the pin's job-log notice that names the runner git
// settings it cleared, without the marker prefix.
func pinClearedNotice(t *testing.T, out string) string {
	t.Helper()
	const marker = "NOTICE: cleared runner git settings this job does not honour: "
	idx := strings.Index(out, marker)
	require.GreaterOrEqual(t, idx, 0, "the pin must print its cleared-runner-git-settings notice: %s", out)
	notice, _, _ := strings.Cut(out[idx+len(marker):], "\n")
	return strings.TrimSpace(notice)
}

// noticeNames reports whether the pin's cleared-settings notice carries name
// as a whole word — the name only, never the value.
func noticeNames(notice, name string) bool {
	return strings.Contains(" "+notice+" ", " "+name+" ")
}

// TestPinCIJobIdentity_ClearsPacketTraceSettingsInParentShell covers #10545:
// the job-wide clear list must also unset the packet and setup traces
// GIT_TRACE_PACKET and GIT_TRACE_SETUP (neither prints the token, the headers
// or the pack) in the job shell, and the job-log notice must name each name
// that was set — name only, never the value. Each name is probed alone and
// both together; a name the runner did not set is not named.
func TestPinCIJobIdentity_ClearsPacketTraceSettingsInParentShell(t *testing.T) {
	const packetSeed = "seeded-packet-trace-value-do-not-print"
	const setupSeed = "seeded-setup-trace-value-do-not-print"
	probe := `echo POST_PIN_GIT_TRACE_PACKET="${GIT_TRACE_PACKET+SET}"` +
		`; echo POST_PIN_GIT_TRACE_SETUP="${GIT_TRACE_SETUP+SET}"`
	for _, tc := range []struct {
		name     string
		env      []string
		named    []string
		notNamed []string
	}{
		{
			name:     "packet trace only",
			env:      []string{"GIT_TRACE_PACKET=" + packetSeed},
			named:    []string{"GIT_TRACE_PACKET"},
			notNamed: []string{"GIT_TRACE_SETUP"},
		},
		{
			name:     "setup trace only",
			env:      []string{"GIT_TRACE_SETUP=" + setupSeed},
			named:    []string{"GIT_TRACE_SETUP"},
			notNamed: []string{"GIT_TRACE_PACKET"},
		},
		{
			name:  "both together",
			env:   []string{"GIT_TRACE_PACKET=" + packetSeed, "GIT_TRACE_SETUP=" + setupSeed},
			named: []string{"GIT_TRACE_PACKET", "GIT_TRACE_SETUP"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := sourcePinScriptProbing(t, probe, tc.env, nil)
			assert.Contains(t, out, "POST_PIN_GIT_TRACE_PACKET=\n",
				"GIT_TRACE_PACKET must be unset in the job shell after the pin")
			assert.Contains(t, out, "POST_PIN_GIT_TRACE_SETUP=\n",
				"GIT_TRACE_SETUP must be unset in the job shell after the pin")
			notice := pinClearedNotice(t, out)
			for _, n := range tc.named {
				assert.True(t, noticeNames(notice, n), "the notice must name %s when the runner set it; notice: %s", n, notice)
			}
			for _, n := range tc.notNamed {
				assert.False(t, noticeNames(notice, n), "the notice must not name %s when the runner did not set it; notice: %s", n, notice)
			}
			for _, e := range tc.env {
				_, seed, _ := strings.Cut(e, "=")
				assert.NotContains(t, out, seed, "the seeded value must never appear in the pin's output")
			}
		})
	}
}

// TestPinCIJobIdentity_PostPinGitConfigGlobalEnvironment pins the post-pin
// state of the two file-config switches (#10545, a characterization guard on
// a base containing #10544): the pin clears a runner-set GIT_CONFIG_GLOBAL
// and forces neither GIT_CONFIG_GLOBAL nor GIT_CONFIG_NOSYSTEM job-wide, so
// GIT_CONFIG_NOSYSTEM keeps whatever the runner's environment had — unset
// stays unset, a runner-set value keeps its value. The Runner's
// FF_GIT_URLS_WITHOUT_TOKENS seed path is exercised by
// TestPinCIJobIdentity_ClearsRunnerSetGitConfigGlobal.
func TestPinCIJobIdentity_PostPinGitConfigGlobalEnvironment(t *testing.T) {
	t.Run("runner-set GIT_CONFIG_GLOBAL is cleared", func(t *testing.T) {
		out := sourcePinScriptProbing(t,
			`echo POST_PIN_GIT_CONFIG_GLOBAL="${GIT_CONFIG_GLOBAL+SET}"`,
			[]string{"GIT_CONFIG_GLOBAL=/tmp/runner-global-gitconfig"}, nil)
		assert.Contains(t, out, "POST_PIN_GIT_CONFIG_GLOBAL=\n",
			"the pin must clear a runner-set GIT_CONFIG_GLOBAL from the job shell")
	})
	t.Run("unset GIT_CONFIG_NOSYSTEM stays unset", func(t *testing.T) {
		out := sourcePinScriptProbing(t,
			`echo POST_PIN_GIT_CONFIG_NOSYSTEM="${GIT_CONFIG_NOSYSTEM+SET}"`, nil, nil)
		assert.Contains(t, out, "POST_PIN_GIT_CONFIG_NOSYSTEM=\n",
			"the pin must not set GIT_CONFIG_NOSYSTEM job-wide")
	})
	t.Run("runner-set GIT_CONFIG_NOSYSTEM keeps its value", func(t *testing.T) {
		out := sourcePinScriptProbing(t,
			`echo POST_PIN_GIT_CONFIG_NOSYSTEM="${GIT_CONFIG_NOSYSTEM:-UNSET}"`,
			[]string{"GIT_CONFIG_NOSYSTEM=1"}, nil)
		assert.Contains(t, out, "POST_PIN_GIT_CONFIG_NOSYSTEM=1\n",
			"the pin must leave a runner-set GIT_CONFIG_NOSYSTEM value in place")
	})
}

// TestPinCIJobIdentity_NoticeNamesCAAndKeyLogVariables covers #10545: the
// job-log notice must name the CA and key-log variables the pin clears —
// GIT_SSL_CAINFO, SSL_CERT_FILE, SSL_CERT_DIR, CURL_CA_BUNDLE and
// SSLKEYLOGFILE — naming each name only, never its value. A single-variable
// probe for each name asserts the notice names exactly the one that was set;
// an all-variable probe asserts it names all five.
func TestPinCIJobIdentity_NoticeNamesCAAndKeyLogVariables(t *testing.T) {
	names := []string{"GIT_SSL_CAINFO", "SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "SSLKEYLOGFILE"}
	seedValue := func(name string) string {
		return "seeded-" + strings.ToLower(strings.ReplaceAll(name, "_", "-")) + "-value-do-not-print"
	}
	for _, seeded := range names {
		t.Run("only "+seeded, func(t *testing.T) {
			out := sourcePinScriptProbing(t, `echo POST_PIN_PROBE=1`,
				[]string{seeded + "=" + seedValue(seeded)}, nil)
			notice := pinClearedNotice(t, out)
			assert.True(t, noticeNames(notice, seeded), "the notice must name %s when the runner set it; notice: %s", seeded, notice)
			for _, other := range names {
				if other != seeded {
					assert.False(t, noticeNames(notice, other), "the notice must not name %s when only %s was set; notice: %s", other, seeded, notice)
				}
			}
			assert.NotContains(t, out, seedValue(seeded), "the seeded value must never appear in the pin's output")
		})
	}
	t.Run("all five set together", func(t *testing.T) {
		var env []string
		for _, name := range names {
			env = append(env, name+"="+seedValue(name))
		}
		out := sourcePinScriptProbing(t, `echo POST_PIN_PROBE=1`, env, nil)
		notice := pinClearedNotice(t, out)
		assert.ElementsMatch(t, strings.Fields(notice), names,
			"the notice must name exactly the five variables that were set, nothing else; notice: %s", notice)
		for _, name := range names {
			assert.NotContains(t, out, seedValue(name), "the seeded value must never appear in the pin's output")
		}
	})
}

// TestPinCIJobIdentity_ClearsRunnerSetGitConfigGlobal drives the follow-up
// item #10545's author added on 2026-12-15: GitLab Runner 19.2+ with
// FF_GIT_URLS_WITHOUT_TOKENS=true exports GIT_CONFIG_GLOBAL pointing at a
// per-job seed file under the job's .tmp directory (gitlab-runner MR !6729).
// For a seed-shaped path under the job's own project directory — the tree
// the pin runs in, so an implementation that leaves the variable set only
// for paths anchored there, the issue's first option, cannot pass — and a
// second arbitrary path outside every job tree, the pin clears the variable
// for any value it holds and its notice names the variable (the name only,
// never the value or the path), while the file itself stays untouched on
// disk, so post-pin git calls do not read that config. A characterization
// guard on a base containing #10544: the clear, the notice naming and the
// file-untouched behaviour already hold there; this pins the decision to keep
// clearing rather than special-case the Runner's seed file.
func TestPinCIJobIdentity_ClearsRunnerSetGitConfigGlobal(t *testing.T) {
	// assertCleared asserts, for a pin run with GIT_CONFIG_GLOBAL=path, that
	// the variable is unset in the parent shell, that the notice names it,
	// that the file at path keeps its contents across the pin, and that the
	// path appears nowhere in the pin's output.
	assertCleared := func(t *testing.T, out, path string, content []byte) {
		t.Helper()
		assert.Contains(t, out, "POST_PIN_GIT_CONFIG_GLOBAL=\n",
			"the pin must clear GIT_CONFIG_GLOBAL from the job shell for any value it holds")
		notice := pinClearedNotice(t, out)
		assert.True(t, noticeNames(notice, "GIT_CONFIG_GLOBAL"), "the notice must name GIT_CONFIG_GLOBAL; notice: %s", notice)
		after, err := os.ReadFile(path)
		require.NoError(t, err, "the file GIT_CONFIG_GLOBAL pointed at must still exist after the pin")
		assert.Equal(t, string(content), string(after), "the file GIT_CONFIG_GLOBAL pointed at must keep its contents across the pin")
		assert.NotContains(t, out, path, "neither the notice nor anything else the pin writes may carry the path")
	}

	t.Run("Runner seed file under the job's .tmp directory", func(t *testing.T) {
		content := []byte("[credential]\n\thelper = !/usr/lib/gitlab-runner/git-credential-seed\n[user]\n\temail = runner@seed.local\n")
		var seedPath string
		prepare := func(root string) []string {
			seedDir := filepath.Join(root, ".tmp", "gitlab-runner-1937-seed")
			require.NoError(t, os.MkdirAll(seedDir, 0o755))
			seedPath = filepath.Join(seedDir, "git-config")
			require.NoError(t, os.WriteFile(seedPath, content, 0o644))
			return []string{"GIT_CONFIG_GLOBAL=" + seedPath}
		}
		out := sourcePinScriptProbing(t,
			`echo POST_PIN_GIT_CONFIG_GLOBAL="${GIT_CONFIG_GLOBAL+SET}"`, nil, prepare)
		assertCleared(t, out, seedPath, content)
	})
	t.Run("second arbitrary path outside the job tree", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "runner-global-gitconfig")
		content := []byte("[user]\n\tname = runner\n")
		require.NoError(t, os.WriteFile(path, content, 0o644))
		out := sourcePinScriptProbing(t,
			`echo POST_PIN_GIT_CONFIG_GLOBAL="${GIT_CONFIG_GLOBAL+SET}"`,
			[]string{"GIT_CONFIG_GLOBAL=" + path}, nil)
		assertCleared(t, out, path, content)
	})
}
