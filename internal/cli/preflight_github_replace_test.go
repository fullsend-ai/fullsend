package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// persistentPreflightError runs the connectivity check against a sandbox
// that returns the same failure on every attempt.
func persistentPreflightError(t *testing.T, r fakeExecResult) error {
	t.Helper()
	useNoSleepPreflightGitHub(t)
	checks := make([]fakeExecResult, len(preflightGitHubRetryDelays)+1)
	for i := range checks {
		checks[i] = r
	}
	usePreflightGitHubExec(t, connectivityExec(t, checks))
	_, err := checkSandboxGitHubConnectivity("sb", true, nil)
	require.Error(t, err)
	return err
}

func TestDiagnosePreflightGitHubFailure_MarksOnlyDNS(t *testing.T) {
	for _, output := range []string{preflightGhDNSError, "Could not resolve host", "Name or service not known"} {
		err := diagnosePreflightGitHubFailure(1, nil, output)
		assert.ErrorIs(t, err, errPreflightGitHubDNS, output)
		// The behaviour suite matches this text (#10334).
		assert.Contains(t, err.Error(), "GitHub API unreachable from sandbox (DNS resolution failed):\n")
	}
	for _, output := range []string{"HTTP 403 Forbidden", "HTTP 401 Unauthorized", "HTTP 404", preflightConnectDenied, "Connection refused", "mystery"} {
		assert.NotErrorIs(t, diagnosePreflightGitHubFailure(1, nil, output), errPreflightGitHubDNS, output)
	}
}

// An auth or config failure beside a DNS error is not one a fresh sandbox
// clears: it takes precedence, as in isRetryablePreflightGitHubFailure.
func TestDiagnosePreflightGitHubFailure_AuthBeatsDNS(t *testing.T) {
	for _, output := range []string{
		"HTTP 401: Bad credentials\n" + preflightGhDNSError,
		preflightGhDNSError + "\nHTTP 404: Not Found",
		"Unauthorized\nCould not resolve host",
	} {
		err := diagnosePreflightGitHubFailure(1, nil, output)
		assert.NotErrorIs(t, err, errPreflightGitHubDNS, output)
		assert.NotContains(t, err.Error(), "DNS resolution failed", output)
		assert.False(t, isRetryablePreflightGitHubFailure(1, nil, output), output)
		assert.False(t, shouldReplaceSandboxAfterPreflight(err, 0, false), output)
	}
}

func TestShouldReplaceSandboxAfterPreflight_PersistentDNS(t *testing.T) {
	err := persistentPreflightError(t, fakeExecResult{stdout: preflightGhDNSError, exitCode: 1})
	assert.True(t, shouldReplaceSandboxAfterPreflight(err, 0, false))
	assert.True(t, shouldReplaceSandboxAfterPreflight(err, preflightGitHubMaxSandboxReplacements-1, false))
	assert.False(t, shouldReplaceSandboxAfterPreflight(err, preflightGitHubMaxSandboxReplacements, false),
		"replacements are bounded")
	assert.False(t, shouldReplaceSandboxAfterPreflight(err, 0, true),
		"--keep-sandbox keeps the failed sandbox")
}

func TestShouldReplaceSandboxAfterPreflight_OtherFailuresStayFatal(t *testing.T) {
	assert.False(t, shouldReplaceSandboxAfterPreflight(nil, 0, false))
	for name, r := range map[string]fakeExecResult{
		"401":           {stdout: "HTTP 401: Bad credentials", exitCode: 1},
		"404":           {stdout: "HTTP 404: Not Found", exitCode: 1},
		"403 allowlist": {stdout: "HTTP 403 Forbidden", exitCode: 1},
		"connect denied": {
			stdout: preflightConnectDenied, exitCode: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := persistentPreflightError(t, r)
			assert.False(t, shouldReplaceSandboxAfterPreflight(err, 0, false))
		})
	}
}

func TestPreflightGitHubFailure(t *testing.T) {
	cause := diagnosePreflightGitHubFailure(1, nil, preflightGhDNSError)

	err := preflightGitHubFailure(cause, 0)
	assert.ErrorIs(t, err, errPreflightGitHubDNS)
	assert.Contains(t, err.Error(), "pre-flight connectivity check: GitHub API unreachable from sandbox (DNS resolution failed)")

	err = preflightGitHubFailure(cause, 2)
	assert.ErrorIs(t, err, errPreflightGitHubDNS)
	assert.Contains(t, err.Error(), "pre-flight connectivity check (after 2 sandbox replacement(s)): ")
	assert.Contains(t, err.Error(), "DNS resolution failed")
}

// useFakeSandboxLifecycle records log collection and deletion instead of
// calling the gateway.
func useFakeSandboxLifecycle(t *testing.T, calls *[]string, deleteErr error) {
	t.Helper()
	origDelete, origLogs := deleteSandboxFn, collectOpenshellLogsFn
	deleteSandboxFn = func(name string) error {
		*calls = append(*calls, "delete "+name)
		return deleteErr
	}
	collectOpenshellLogsFn = func(name, runDir string, _ *ui.Printer) {
		*calls = append(*calls, "logs "+name+" "+runDir)
	}
	t.Cleanup(func() { deleteSandboxFn, collectOpenshellLogsFn = origDelete, origLogs })
}

func TestReplaceRunSandbox_RecreatesAndReseeds(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	up, jira := &atomic.Bool{}, &atomic.Bool{}
	up.Store(true)
	jira.Store(true)
	runDir := t.TempDir()

	var buf bytes.Buffer
	err := replaceRunSandbox("sb", runDir, 1, sandboxReplacement{
		create: func() error {
			assert.False(t, up.Load(), "refreshers must not re-seed while the sandbox is gone")
			assert.False(t, jira.Load())
			calls = append(calls, "create")
			return nil
		},
		reseed: func() error {
			assert.True(t, up.Load())
			calls = append(calls, "reseed")
			jira.Store(true)
			return nil
		},
		upFlags:     []*atomic.Bool{up},
		reseedFlags: []*atomic.Bool{jira},
	}, ui.New(&buf))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"logs sb " + filepath.Join(runDir, "replaced-sandbox-1"),
		"delete sb",
		"create",
		"reseed",
	}, calls)
	assert.True(t, up.Load())
	assert.True(t, jira.Load())
	assert.Contains(t, buf.String(), "replacing the sandbox (1/2)")
	assert.NotContains(t, buf.String(), errPreflightGitHubDNS.Error(),
		"the recovery warning must not carry the terminal failure text the behaviour suite matches")
	assert.Contains(t, buf.String(), "Sandbox recreated")
}

func TestReplaceRunSandbox_NoRunDirAndNoReseed(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	err := replaceRunSandbox("sb", "", 2, sandboxReplacement{
		create: func() error { calls = append(calls, "create"); return nil },
	}, ui.New(&bytes.Buffer{}))
	require.NoError(t, err)
	assert.Equal(t, []string{"logs sb ", "delete sb", "create"}, calls)
}

func TestReplaceRunSandbox_DeleteFailureSkipsCreate(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, errors.New("gateway down"))
	err := replaceRunSandbox("sb", "", 1, sandboxReplacement{
		create: func() error { calls = append(calls, "create"); return nil },
	}, ui.New(&bytes.Buffer{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deleting the sandbox: gateway down")
	assert.NotContains(t, calls, "create")
}

func TestReplaceRunSandbox_CreateFailure(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	up := &atomic.Bool{}
	up.Store(true)
	err := replaceRunSandbox("sb", "", 1, sandboxReplacement{
		create:  func() error { return errors.New("image pull failed") },
		reseed:  func() error { t.Fatal("reseed after a failed create"); return nil },
		upFlags: []*atomic.Bool{up},
	}, ui.New(&bytes.Buffer{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "recreating the sandbox: image pull failed")
	assert.False(t, up.Load(), "a sandbox that was not recreated is not up")
}

func TestReplaceRunSandbox_ReseedFailure(t *testing.T) {
	var calls []string
	useFakeSandboxLifecycle(t, &calls, nil)
	reseedErr := errors.New("jira seed failed")
	err := replaceRunSandbox("sb", "", 1, sandboxReplacement{
		create: func() error { return nil },
		reseed: func() error { return reseedErr },
	}, ui.New(&bytes.Buffer{}))
	assert.ErrorIs(t, err, reseedErr)
}

func TestSandboxCredentialFlags(t *testing.T) {
	o, g, j := &atomic.Bool{}, &atomic.Bool{}, &atomic.Bool{}
	up, reseed := sandboxCredentialFlags(
		[]openAIProviderHandle{{sandboxUp: o}, {}},
		[]gatewayProviderHandle{{sandboxUp: g}},
		[]jiraProviderHandle{{sandboxUp: j}, {}},
	)
	assert.Equal(t, []*atomic.Bool{o, g}, up)
	assert.Equal(t, []*atomic.Bool{j}, reseed)

	up, reseed = sandboxCredentialFlags(nil, nil, nil)
	assert.Empty(t, up)
	assert.Empty(t, reseed)
}

// The run's replacement loop (runAgent step 9b-2): a sandbox whose DNS
// stays broken is replaced, and the check passes on the new sandbox.
// When every sandbox fails, the run stops after the bounded replacements
// with the DNS diagnosis.
func TestPreflightGitHubSandboxReplacementLoop(t *testing.T) {
	run := func(t *testing.T, healthyFrom int) (int, []string, error) {
		var calls []string
		useFakeSandboxLifecycle(t, &calls, nil)
		useNoSleepPreflightGitHub(t)
		sandboxes := 1
		usePreflightGitHubExec(t, func(_, cmd string, _ time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "echo NOTOKEN") {
				return "OK", "", 0, nil
			}
			if healthyFrom > 0 && sandboxes >= healthyFrom {
				return "", "", 0, nil
			}
			return preflightGhDNSError, "", 1, nil
		})
		replacements := 0
		for {
			_, err := checkSandboxGitHubConnectivity("sb", true, nil)
			if shouldReplaceSandboxAfterPreflight(err, replacements, false) {
				replacements++
				require.NoError(t, replaceRunSandbox("sb", "", replacements, sandboxReplacement{
					create: func() error { sandboxes++; return nil },
				}, ui.New(&bytes.Buffer{})))
				continue
			}
			if err != nil {
				return replacements, calls, preflightGitHubFailure(err, replacements)
			}
			return replacements, calls, nil
		}
	}

	t.Run("second sandbox healthy", func(t *testing.T) {
		replacements, calls, err := run(t, 2)
		require.NoError(t, err)
		assert.Equal(t, 1, replacements)
		assert.Equal(t, []string{"logs sb ", "delete sb"}, calls)
	})
	t.Run("every sandbox broken", func(t *testing.T) {
		replacements, _, err := run(t, 0)
		require.Error(t, err)
		assert.Equal(t, preflightGitHubMaxSandboxReplacements, replacements)
		assert.ErrorIs(t, err, errPreflightGitHubDNS)
		assert.Contains(t, err.Error(), "after 2 sandbox replacement(s)")
	})
}

func TestPreflightReplacementFailure(t *testing.T) {
	cause := diagnosePreflightGitHubFailure(1, nil, preflightGhDNSError)

	err := preflightReplacementFailure(cause, 1, errors.New("deleting the sandbox: gateway down"))
	assert.Contains(t, err.Error(), "pre-flight connectivity check: GitHub API unreachable from sandbox (cannot resolve the API host)")
	assert.Contains(t, err.Error(), "(replacing the sandbox failed: deleting the sandbox: gateway down)")
	// The behaviour suite reads the DNS marker as the terminal DNS
	// failure; this failure is joined with another error, so it must not
	// carry it (behaviour-testing.md).
	assert.NotContains(t, err.Error(), errPreflightGitHubDNS.Error())

	err = preflightReplacementFailure(cause, 2, errors.New("boom"))
	assert.Contains(t, err.Error(), "(after 1 sandbox replacement(s))")
	assert.NotContains(t, err.Error(), errPreflightGitHubDNS.Error())
}

// The replacement glue in runAgent cannot run without a gateway, so pin
// its shape from the source: the call sequence, and that no defer sits
// between bootstrapSandbox and the goto back to it, which would register
// it once per replacement.
func TestRunAgentSandboxReplacementGlue(t *testing.T) {
	b, err := os.ReadFile("run.go")
	require.NoError(t, err)
	src := string(b)

	for _, call := range []string{
		"reportPreflightDNSEvidence(ctx, sandboxName, sandboxReplacements+1, connectErr, printer)",
		"shouldReplaceSandboxAfterPreflight(connectErr, sandboxReplacements, keepSandbox)",
		"newRunSandboxReplacement(ctx, sandboxName, allProviderNames, h.Image, h.Policy, readyTimeout,",
		"replaceRunSandbox(sandboxName, runDir, sandboxReplacements, r, printer)",
		"preflightReplacementFailure(connectErr, sandboxReplacements, err)",
		"preflightGitHubFailure(connectErr, sandboxReplacements)",
	} {
		assert.Contains(t, src, call)
	}
	assert.Less(t, strings.Index(src, "sandboxReplacements := 0"), strings.Index(src, "\nbootstrapSandbox:\n"),
		"the counter must be declared before the label, or each jump resets it")

	assert.Less(t, strings.Index(src, "reportPreflightDNSEvidence("), strings.Index(src, "replaceRunSandbox("),
		"the evidence is read from the failed sandbox, so it must come before the replacement")

	start := strings.Index(src, "\nbootstrapSandbox:\n")
	end := strings.Index(src, "goto bootstrapSandbox")
	require.True(t, start >= 0 && end > start, "label and goto must both exist, label first")
	for i, line := range strings.Split(src[start:end], "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "//") {
			continue
		}
		assert.False(t, strings.HasPrefix(code, "defer ") || strings.Contains(code, " defer "),
			"line %d after bootstrapSandbox registers a defer that every replacement would register again: %s", i, code)
	}
	assert.Equal(t, 1, strings.Count(src, "goto bootstrapSandbox"))
}

// useFakeReplaceSandboxCreate records the replacement's create call
// instead of calling the gateway.
func useFakeReplaceSandboxCreate(t *testing.T, got *[]any) {
	t.Helper()
	orig := replaceSandboxCreateFn
	replaceSandboxCreateFn = func(name string, providers []string, image, policy string, maxAttempts int, readyTimeout time.Duration, keep bool) error {
		*got = []any{name, providers, image, policy, maxAttempts, readyTimeout, keep}
		return nil
	}
	t.Cleanup(func() { replaceSandboxCreateFn = orig })
}

func TestNewRunSandboxReplacement_CreatesWithRunSettings(t *testing.T) {
	var got []any
	useFakeReplaceSandboxCreate(t, &got)
	oUp, gUp := &atomic.Bool{}, &atomic.Bool{}
	r := newRunSandboxReplacement(context.Background(), "sb", []string{"github", "vertex"}, "img", "policy.yaml", 90*time.Second,
		[]openAIProviderHandle{{sandboxUp: oUp}}, []gatewayProviderHandle{{sandboxUp: gUp}}, nil, ui.New(&bytes.Buffer{}))

	require.NoError(t, r.create())
	assert.Equal(t, []any{"sb", []string{"github", "vertex"}, "img", "policy.yaml", sandbox.DefaultMaxCreateAttempts, 90 * time.Second, false}, got)
	assert.Nil(t, r.reseed, "no Jira handle, nothing to seed")
	assert.Equal(t, []*atomic.Bool{oUp, gUp}, r.upFlags)
	assert.Empty(t, r.reseedFlags)
}

func TestNewRunSandboxReplacement_ReseedsJira(t *testing.T) {
	prevSeed := seedJiraTokenFileFn
	t.Cleanup(func() { seedJiraTokenFileFn = prevSeed })
	var seeded []string
	seedJiraTokenFileFn = func(_ context.Context, h jiraProviderHandle, _ *ui.Printer) error {
		seeded = append(seeded, h.name)
		return nil
	}
	up := &atomic.Bool{}
	jh := jiraProviderHandle{name: "jira-abc", sandbox: "sb", sandboxUp: up, state: &jiraSeedState{}, unrecorded: &seedGenerations{}}
	r := newRunSandboxReplacement(context.Background(), "sb", nil, "img", "", 0, nil, nil, []jiraProviderHandle{jh}, ui.New(&bytes.Buffer{}))

	assert.Equal(t, []*atomic.Bool{up}, r.reseedFlags)
	require.NotNil(t, r.reseed)
	require.NoError(t, r.reseed())
	assert.Equal(t, []string{"jira-abc"}, seeded)
	assert.True(t, up.Load(), "a seeded token file marks the handle up")

	seedJiraTokenFileFn = func(context.Context, jiraProviderHandle, *ui.Printer) error {
		return errors.New("upload failed")
	}
	up.Store(false)
	err := r.reseed()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "seeding the sandbox's Jira token file: upload failed")
	assert.False(t, up.Load())
}
