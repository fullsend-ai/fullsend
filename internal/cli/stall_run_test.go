package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// useStallRunStub installs an openshell stub that takes runAgent up to a
// Claude Code launch that never finishes: the sandbox reports Ready, and the
// launch (recognised by `--output-format stream-json`) writes its init line
// and then stays silent. The stub answers the stray-process sweep the stall
// kill runs, and serves one output file, result.json, to the extraction
// that follows.
func useStallRunStub(t *testing.T) {
	t.Helper()
	neutralizeAgentsRepoFallback(t)
	for _, k := range []string{"GITHUB_ACTIONS", "FULLSEND_RUNTIME", "FULLSEND_MINT_URL", "FULLSEND_GCP_OIDC_URL"} {
		t.Setenv(k, "")
	}
	// The run keeps its download directory under os.TempDir().
	t.Setenv("TMPDIR", t.TempDir())

	script := "#!/bin/sh\n" +
		"case \"$1 $2\" in\n" +
		"  'gateway list') echo default-gateway; exit 0 ;;\n" +
		// Ready, with the policy section createOnce verifies when the
		// harness names a policy.
		"  'sandbox get') printf 'Phase: Ready\\nPolicy source: sandbox\\nPolicy:\\n  version: 1\\n'; exit 0 ;;\n" +
		"  'sandbox exec')\n" +
		"    case \"$*\" in\n" +
		"      *'stray processes killed'*) echo 'stray processes killed: 1'; exit 0 ;;\n" +
		"      *'--output-format stream-json'*)\n" +
		"        printf '%s\\n' " + shellQuoteForTest(`{"type":"system","subtype":"init","model":"stub-model"}`) + "\n" +
		"        exec sleep 60 ;;\n" +
		"      *'/output -type f'*) echo " + shellQuoteForTest(sandbox.SandboxWorkspace+"/output/result.json") + "; exit 0 ;;\n" +
		// The GitHub connectivity preflight probes for a token; reporting
		// NOTOKEN makes it skip cleanly.
		"      *NOTOKEN*) echo NOTOKEN; exit 0 ;;\n" +
		// Bootstrap reads the harness hook variables back from .env as
		// separator-joined values; report both as unset.
		"      *fullsend-env-sep*) printf '%s' '|fullsend-env-sep|'; exit 0 ;;\n" +
		// The hook preflight resolves an interpreter and trusted PATH,
		// then checks it is Python 3.
		"      *fullsend-hook-sep*) echo '/usr/bin/python3|fullsend-hook-sep|/usr/bin:/bin'; exit 0 ;;\n" +
		"      *sys.version_info*) echo 3.12; exit 0 ;;\n" +
		"    esac\n" +
		"    exit 0 ;;\n" +
		// `sandbox download <name> <remote> <local>`.
		"  'sandbox download')\n" +
		"    mkdir -p \"$5\"\n" +
		"    case \"$4\" in */output/result.json) echo partial > \"$5/result.json\" ;; esac\n" +
		"    exit 0 ;;\n" +
		"esac\n" +
		"exit 0\n"
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	orig := sandbox.RetrySleepFn
	sandbox.RetrySleepFn = func(time.Duration) {}
	t.Cleanup(func() { sandbox.RetrySleepFn = orig })
}

// TestRunAgent_StalledRunKeepsItsArtifactsAndIsMarked drives a stalled run
// through runAgent. The watchdog, the stalled metric and the extraction have
// unit tests of their own; this is the one that shows runAgent wires them
// together: the run fails with ErrStalled, metrics.json says stalled, and the
// output the agent had written is pulled before the sandbox is deleted, which
// no other runtime failure does.
func TestRunAgent_StalledRunKeepsItsArtifactsAndIsMarked(t *testing.T) {
	if testing.Short() {
		t.Skip("drives the whole runAgent loop through a subprocess stub")
	}
	useStallRunStub(t)
	// minStallTimeout and sandbox.RetrySleepFn (in the stub) are package
	// state that this test changes and its cleanups restore. That is safe
	// only while the test is not parallel: Go finishes the sequential tests,
	// cleanups included, before it resumes the parallel ones, so
	// TestRunStallTimeout reads the restored floor. Do not add t.Parallel():
	// the t.Setenv calls here and in the stub panic if anyone does.
	origFloor := minStallTimeout
	minStallTimeout = 100 * time.Millisecond
	t.Cleanup(func() { minStallTimeout = origFloor })
	t.Setenv(envStallTimeout, "300ms")

	dir := t.TempDir()
	writePolicyFixture(t, dir)
	for path, content := range map[string]string{
		"agents/code.md":    "You are a coding agent.",
		"config.yaml":       "agents:\n  - harness/code.yaml\n",
		"harness/code.yaml": "agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n",
	} {
		file := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}
	outputBase := t.TempDir()

	var out strings.Builder
	err := runAgent(context.Background(), "code", dir, outputBase, t.TempDir(), fakeSandboxBinary(t),
		nil, false, "", "", "", resolveFlags{maxDepth: 10, maxResources: 50},
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})

	require.ErrorIs(t, err, agentruntime.ErrStalled, "run output:\n%s", out.String())
	assert.Contains(t, out.String(), "terminated as stalled (FULLSEND_STALL_TIMEOUT, 0 disables)")

	runDir := filepath.Join(outputBase, mustRunDir(t, outputBase))
	raw, readErr := os.ReadFile(filepath.Join(runDir, metricsFile))
	require.NoError(t, readErr)
	var metrics aggregateMetrics
	require.NoError(t, json.Unmarshal(raw, &metrics))
	assert.True(t, metrics.Stalled, "metrics.json must record the stall: %s", raw)

	extracted, readErr := os.ReadFile(filepath.Join(runDir, "iteration-1", "output", "result.json"))
	require.NoError(t, readErr, "a stalled iteration's output files must be extracted; run output:\n%s", out.String())
	assert.Equal(t, "partial\n", string(extracted))
}
