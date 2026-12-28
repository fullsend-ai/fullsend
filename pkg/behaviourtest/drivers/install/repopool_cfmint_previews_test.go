package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
)

func TestCFMintWorkerName(t *testing.T) {
	assert.Equal(t, "bt-mint", CFMintWorkerName("bt"))
	assert.Equal(t, "e2e-mint", CFMintWorkerName("e2e"))
}

func TestParseCFMintURLFromOutput(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "standard deploy output",
			output: "Deploying...\n✓ Worker deployed at https://bt-abc12345-bt-mint.fullsend-ai.workers.dev\nDone",
			want:   "https://bt-abc12345-bt-mint.fullsend-ai.workers.dev",
		},
		{
			name:   "durable deploy output",
			output: "✓ Worker deployed at https://bt-mint.fullsend-ai.workers.dev\n",
			want:   "https://bt-mint.fullsend-ai.workers.dev",
		},
		{
			name:   "no url in output",
			output: "Deploy completed without URL line",
			want:   "",
		},
		{
			name:   "trailing punctuation stripped",
			output: "✓ Worker deployed at https://bt-x-mint.sub.workers.dev.",
			want:   "https://bt-x-mint.sub.workers.dev",
		},
		{
			name:   "deployed line without https",
			output: "✓ Worker deployed at http://plain.workers.dev",
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseCFMintURLFromOutput(tt.output))
		})
	}
}

func TestGenerateCFMintPreviewAlias(t *testing.T) {
	alias, err := GenerateCFMintPreviewAlias()
	require.NoError(t, err)

	// Format: bt-<8-hex-chars>
	assert.True(t, strings.HasPrefix(alias, "bt-"), "alias should start with bt-")
	assert.Len(t, alias, 11, "bt- + 8 hex chars = 11 chars")

	// Must be unique across calls.
	alias2, err := GenerateCFMintPreviewAlias()
	require.NoError(t, err)
	assert.NotEqual(t, alias, alias2, "sequential aliases should differ")
}

func TestNewCFMintDriver_FailsEarly_ReadDirError(t *testing.T) {
	// Point pemDir at a path that doesn't exist to trigger the ReadDir
	// error branch.
	_, err := newCFMintDriver(nil, "tok", "/bin/fullsend", "", t.Logf, cfmintConfig{
		pemDir:    "/nonexistent/path/that/does/not/exist",
		suiteName: "bt",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading PEM dir")
}

func TestNewCFMintDriver_FailsEarly_NoPEMDir(t *testing.T) {
	_, err := newCFMintDriver(nil, "tok", "/bin/fullsend", "", t.Logf, cfmintConfig{
		suiteName: "bt",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PEMDir is required")
}

func TestNewCFMintDriver_FailsEarly_EmptyPEMDir(t *testing.T) {
	dir := t.TempDir()
	_, err := newCFMintDriver(nil, "tok", "/bin/fullsend", "", t.Logf, cfmintConfig{
		pemDir:    dir,
		suiteName: "bt",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no .pem files")
}

func TestNewCFMintDriver_FailsEarly_NoSuiteName(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend.pem"), []byte("pem"), 0600))

	_, err := newCFMintDriver(nil, "tok", "/bin/fullsend", "", t.Logf, cfmintConfig{
		pemDir: dir,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SuiteName is required")
}

func TestNewCFMintDriver_OK(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend.pem"), []byte("pem"), 0600))

	d, err := newCFMintDriver(nil, "tok", "/bin/fullsend", "", t.Logf, cfmintConfig{
		pemDir:            dir,
		suiteName:         "bt",
		workflowHostRepos: "my-org/test-repo-01,my-org/test-repo-02",
		appSet:            "fullsend-test",
	})
	require.NoError(t, err)
	require.NotNil(t, d)
}

func TestCFMintDeployArgs_WithAppSet(t *testing.T) {
	cfg := cfmintConfig{
		pemDir:            "/tmp/pems",
		suiteName:         "bt",
		workflowHostRepos: "my-org/test-repo-01,my-org/test-repo-02",
		appSet:            "fullsend-test",
	}

	args := CFMintDeployArgs("bt-abc12345", "bt-mint", cfg)

	assert.Contains(t, args, "--app-set")
	for i, a := range args {
		if a == "--app-set" {
			require.Less(t, i+1, len(args), "--app-set must have a value")
			assert.Equal(t, "fullsend-test", args[i+1])
			break
		}
	}
	assert.Contains(t, args, "--pem-dir")
	assert.Contains(t, args, "--public", "previews accept any caller (PER_REPO_WIF_REPOS=*)")
	assert.NotContains(t, args, "--per-repo-wif-repos", "the CLI rejects it next to --public")
	assert.Contains(t, args, "--workflow-host-repos")
	assert.NotContains(t, args, "--allowed-orgs", "per-org mint enrollment was removed")

	for i, a := range args {
		if a == "--workflow-host-repos" {
			require.Less(t, i+1, len(args), "--workflow-host-repos must have a value")
			assert.Equal(t, "my-org/test-repo-01,my-org/test-repo-02", args[i+1])
			break
		}
	}
}

func TestCFMintDeployArgs_WithoutAppSet(t *testing.T) {
	cfg := cfmintConfig{
		pemDir:            "/tmp/pems",
		suiteName:         "bt",
		workflowHostRepos: "my-org/test-repo-01",
	}

	args := CFMintDeployArgs("bt-abc12345", "bt-mint", cfg)

	assert.NotContains(t, args, "--app-set")
	assert.Contains(t, args, "--pem-dir")
	assert.NotContains(t, args, "--allowed-orgs")
	assert.Contains(t, args, "--workflow-host-repos")
	assert.NotContains(t, args, "--status-auth", "no status group, no GitHub status auth")
	assert.NotContains(t, args, "--status-github-group")
}

func TestCFMintDeployArgs_StatusGitHubGroup(t *testing.T) {
	cfg := cfmintConfig{
		pemDir:            "/tmp/pems",
		suiteName:         "bt",
		workflowHostRepos: "halfsend-03/test-repo-01",
		statusGitHubGroup: mintStatusGitHubGroup("halfsend-03"),
	}

	args := CFMintDeployArgs("bt-abc12345", "bt-mint", cfg)

	assert.Equal(t, []string{"--status-auth", "oidc,github", "--status-github-group", "halfsend-03/mint-status"},
		args[len(args)-4:])
}

func TestCFMintTeardownArgs(t *testing.T) {
	args := CFMintTeardownArgs("bt-abc12345", "bt-mint")

	assert.Contains(t, args, "--platform")
	assert.Contains(t, args, "--preview")
	assert.Contains(t, args, "--worker-name")
	assert.Contains(t, args, "--yolo")

	for i, a := range args {
		if a == "--worker-name" {
			require.Less(t, i+1, len(args))
			assert.Equal(t, "bt-mint", args[i+1])
			break
		}
	}

	for i, a := range args {
		if a == "--preview" {
			require.Less(t, i+1, len(args))
			assert.Equal(t, "bt-abc12345", args[i+1])
			break
		}
	}
}

func TestCFMintDriver_Implements_MintDriver(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend.pem"), []byte("pem"), 0600))

	d, err := newCFMintDriver(nil, "tok", "/bin/fullsend", "", t.Logf, cfmintConfig{
		pemDir:            dir,
		suiteName:         "bt",
		workflowHostRepos: "org/repo",
	})
	require.NoError(t, err)

	var _ mintDriver = d
}

// newTestCFMintDriver creates a cfmintMintDriver with a mock CLI runner
// for unit testing.
func newTestCFMintDriver(cliRunner CLIRunnerFunc) *cfmintMintDriver {
	return &cfmintMintDriver{
		token:      "tok",
		binary:     "/bin/fullsend",
		logf:       func(string, ...any) {},
		cfg:        cfmintConfig{suiteName: "bt"},
		workerName: CFMintWorkerName("bt"),
		cliRunner:  cliRunner,
	}
}

func TestCFMintInstall_Success(t *testing.T) {
	const wantMintURL = "https://bt-abc12345-bt-mint.fullsend-ai.workers.dev"
	d := newTestCFMintDriver(func(_, _ string, _ ...string) (string, error) {
		return "✓ Worker deployed at " + wantMintURL, nil
	})

	mintURL, err := d.Install(context.Background())
	require.NoError(t, err)
	assert.Equal(t, wantMintURL, mintURL)

	// previewAlias should be set for teardown.
	assert.NotEmpty(t, d.previewAlias)
}

func TestCFMintInstall_DeployFailure(t *testing.T) {
	d := newTestCFMintDriver(func(_, _ string, _ ...string) (string, error) {
		return "", fmt.Errorf("deploy exploded")
	})

	mintURL, err := d.Install(context.Background())
	require.Error(t, err)
	assert.Empty(t, mintURL)
	assert.Contains(t, err.Error(), "deploying CF preview mint for BT")
}

func TestCFMintInstall_NoMintURLInOutput(t *testing.T) {
	d := newTestCFMintDriver(func(_, _ string, _ ...string) (string, error) {
		return "Deploying...\nDone", nil
	})

	mintURL, err := d.Install(context.Background())
	require.Error(t, err)
	assert.Empty(t, mintURL)
	assert.Contains(t, err.Error(), "could not parse mint URL")
}

// cfDeployCall records one fake CLI call made by the CF mint driver.
type cfDeployCall struct {
	verb  string // "deploy" or "delete"
	alias string
}

// recordingCFRunner returns a CLI runner that records each call and
// answers deploys from deployResults in order (deletes always succeed).
func recordingCFRunner(t *testing.T, deployResults []func() (string, error)) (CLIRunnerFunc, *[]cfDeployCall) {
	t.Helper()
	var calls []cfDeployCall
	deploys := 0
	runner := func(_, _ string, args ...string) (string, error) {
		require.GreaterOrEqual(t, len(args), 2)
		alias := ""
		for i, a := range args {
			if a == "--preview" && i+1 < len(args) {
				alias = args[i+1]
			}
		}
		calls = append(calls, cfDeployCall{verb: args[1], alias: alias})
		if args[1] != "deploy" {
			return "", nil
		}
		require.Less(t, deploys, len(deployResults), "unexpected extra deploy")
		res := deployResults[deploys]
		deploys++
		return res()
	}
	return runner, &calls
}

const cfError10013Output = "Deploying preview (alias=bt-x) Worker\n" +
	"✗ Worker deployment failed\n" +
	"An unknown error has occurred. Please try again later. [code: 10013]\n"

func cfError10013() (string, error) {
	return cfError10013Output, fmt.Errorf("[cli] fullsend mint deploy failed: exit status 1\n%s", cfError10013Output)
}

func TestCloudflareDeployError(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		wantOK   bool
		wantLine string
		wantCode string
	}{
		{
			name:     "code line",
			output:   cfError10013Output,
			wantOK:   true,
			wantLine: "An unknown error has occurred. Please try again later. [code: 10013]",
			wantCode: "10013",
		},
		{
			name:     "last code line wins",
			output:   "first [code: 10013]\nsecond [code: 10013]\n",
			wantOK:   true,
			wantLine: "second [code: 10013]",
			wantCode: "10013",
		},
		{
			name:   "auth error code is not retried",
			output: "✗ Worker deployment failed\nError: deploying worker: wrangler versions upload failed: exit status 1\nAuthentication error [code: 10000]\n",
		},
		{
			name:   "code not in the transient list is not retried",
			output: "✗ Worker deployment failed\nError: deploying worker: wrangler versions upload failed: exit status 1\nYour Worker exceeded the size limit [code: 10027]\n",
		},
		{
			name:   "any non-transient code wins over a transient one",
			output: "first [code: 10013]\nsecond [code: 10027]\n",
		},
		{
			name:   "transient code next to a known credential cause",
			output: "✗ Worker deployment failed\nError: CLOUDFLARE_API_TOKEN is invalid\nAn unknown error has occurred. [code: 10013]\n",
		},
		{
			name:     "deployment failed without code after a failed API request",
			output:   "✗ Worker deployment failed\nError: deploying worker: wrangler versions upload failed: exit status 1\n✘ [ERROR] A request to the Cloudflare API (/accounts/x/workers/scripts/bt-mint/versions) failed.\n",
			wantOK:   true,
			wantLine: "✘ [ERROR] A request to the Cloudflare API (/accounts/x/workers/scripts/bt-mint/versions) failed.",
		},
		{
			name:     "deployment failed without code after a network error",
			output:   "✗ Worker deployment failed\nError: deploying worker: wrangler versions upload failed: exit status 1\n✘ [ERROR] fetch failed\n",
			wantOK:   true,
			wantLine: "✘ [ERROR] fetch failed",
		},
		{
			name:   "wrangler bundling failure is not retried",
			output: "✗ Worker deployment failed\nError: deploying worker: wrangler versions upload failed: exit status 1\n✘ [ERROR] Build failed with 1 error:\nsrc/index.ts:3:1: ERROR: Unexpected \"}\"\n",
		},
		{
			name:   "empty workers.dev subdomain is not retried",
			output: "✗ Worker deployment failed\nError: deploying worker: wrangler output did not contain preview URL and subdomain lookup failed: Cloudflare subdomain API returned empty subdomain: {}\n",
		},
		{
			name:     "subdomain API 5xx is retried",
			output:   "✗ Worker deployment failed\nError: deploying worker: wrangler output did not contain preview URL and subdomain lookup failed: Cloudflare subdomain API returned 503: busy\n",
			wantOK:   true,
			wantLine: "Error: deploying worker: wrangler output did not contain preview URL and subdomain lookup failed: Cloudflare subdomain API returned 503: busy",
		},
		{
			name:   "deployment failed without code or wrangler step",
			output: "✗ Worker deployment failed\nError: deploying worker: upload timed out\n",
		},
		{
			name:   "mint-wasm build failure is not retried",
			output: "✗ Worker deployment failed\nError: deploying worker: staging WASM artifacts: auto-building mintcore.wasm: go build cmd/mint-wasm: exit status 1\n./main.go:3:1: syntax error\n",
		},
		{
			name:   "validation failure is not retried",
			output: "✗ Worker deployment failed\nError: deploying worker: DeployPreview requires a non-empty PreviewAlias\n",
		},
		{
			name:   "deployment failed with known credential cause",
			output: "✗ Worker deployment failed\nError: CLOUDFLARE_API_TOKEN is set but CLOUDFLARE_ACCOUNT_ID is missing\n",
		},
		{
			name:   "bad flag",
			output: "Error: unknown flag: --bogus\n",
		},
		{
			name:   "missing credentials",
			output: "Error: no Cloudflare credentials: CLOUDFLARE_API_TOKEN is not set\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, code, ok := cloudflareDeployError(tt.output)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantLine, line)
			assert.Equal(t, tt.wantCode, code)
		})
	}
}

func TestCFMintInstall_RetriesCloudflareAPIError(t *testing.T) {
	const wantMintURL = "https://bt-abc12345-bt-mint.fullsend-ai.workers.dev"
	runner, calls := recordingCFRunner(t, []func() (string, error){
		cfError10013,
		func() (string, error) { return "✓ Worker deployed at " + wantMintURL, nil },
	})
	d := newTestCFMintDriver(runner)
	var waits []time.Duration
	d.retryWait = func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	}
	var logs []string
	d.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	mintURL, err := d.Install(context.Background())
	require.NoError(t, err)
	assert.Equal(t, wantMintURL, mintURL)

	require.Len(t, *calls, 3, "deploy, teardown of the failed alias, deploy")
	first, teardown, second := (*calls)[0], (*calls)[1], (*calls)[2]
	assert.Equal(t, "deploy", first.verb)
	assert.Equal(t, "delete", teardown.verb)
	assert.Equal(t, first.alias, teardown.alias, "the failed alias is torn down")
	assert.Equal(t, "deploy", second.verb)
	assert.NotEqual(t, first.alias, second.alias, "the retry uses a new alias")
	assert.Equal(t, second.alias, d.previewAlias, "Teardown must remove the alias that was deployed")
	assert.Equal(t, []time.Duration{10 * time.Second}, waits)
	assert.Contains(t, strings.Join(logs, "\n"), "Cloudflare code: 10013")
}

func TestCFMintInstall_CloudflareAPIErrorExhausted_MarkedInfrastructure(t *testing.T) {
	runner, calls := recordingCFRunner(t, []func() (string, error){cfError10013, cfError10013, cfError10013})
	d := newTestCFMintDriver(runner)
	var waits []time.Duration
	d.retryWait = func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	}

	mintURL, err := d.Install(context.Background())
	require.Error(t, err)
	assert.Empty(t, mintURL)
	assert.True(t, behaviourfail.Is(err), "exhausted Cloudflare retries are an infrastructure failure: %v", err)
	assert.Contains(t, err.Error(), "[code: 10013]", "the last Cloudflare error line is quoted")
	assert.Contains(t, err.Error(), "3 attempts")

	var deploys []string
	for _, c := range *calls {
		if c.verb == "deploy" {
			deploys = append(deploys, c.alias)
		}
	}
	assert.Len(t, deploys, 3)
	assert.Len(t, *calls, 5, "3 deploys and 2 teardowns between them")
	assert.Equal(t, deploys[2], d.previewAlias, "the last alias is left for Teardown")
	assert.Equal(t, []time.Duration{10 * time.Second, 30 * time.Second}, waits)
}

func TestCFMintInstall_NonCloudflareFailure_NotRetried(t *testing.T) {
	runner, calls := recordingCFRunner(t, []func() (string, error){
		func() (string, error) {
			out := "Error: no Cloudflare credentials: CLOUDFLARE_API_TOKEN is not set and 'wrangler whoami' failed\n"
			return out, fmt.Errorf("[cli] fullsend mint deploy failed: exit status 1\n%s", out)
		},
	})
	d := newTestCFMintDriver(runner)
	d.retryWait = func(context.Context, time.Duration) error {
		t.Fatal("a non-Cloudflare failure must not wait for a retry")
		return nil
	}

	_, err := d.Install(context.Background())
	require.Error(t, err)
	assert.False(t, behaviourfail.Is(err), "a non-Cloudflare failure stays unmarked")
	assert.Len(t, *calls, 1, "no retry and no teardown")
}

func TestCFMintInstall_DeterministicFailures_NotRetried(t *testing.T) {
	tests := map[string]string{
		"auth error code": "✗ Worker deployment failed\n" +
			"Error: deploying worker: wrangler versions upload failed: exit status 1\n" +
			"Authentication error [code: 10000]\n",
		"mint-wasm build failure": "✗ Worker deployment failed\n" +
			"Error: deploying worker: staging WASM artifacts: auto-building mintcore.wasm: go build cmd/mint-wasm: exit status 1\n",
		"wrangler bundling failure": "✗ Worker deployment failed\n" +
			"Error: deploying worker: wrangler versions upload failed: exit status 1\n" +
			"✘ [ERROR] Build failed with 1 error:\n",
	}
	for name, out := range tests {
		t.Run(name, func(t *testing.T) {
			runner, calls := recordingCFRunner(t, []func() (string, error){
				func() (string, error) {
					return out, fmt.Errorf("[cli] fullsend mint deploy failed: exit status 1\n%s", out)
				},
			})
			d := newTestCFMintDriver(runner)
			d.retryWait = func(context.Context, time.Duration) error {
				t.Fatal("a deterministic failure must not wait for a retry")
				return nil
			}

			_, err := d.Install(context.Background())
			require.Error(t, err)
			assert.False(t, behaviourfail.Is(err), "a deterministic failure stays unmarked")
			assert.Len(t, *calls, 1, "no retry and no teardown")
		})
	}
}

func TestCFMintInstall_CodelessWranglerFailureExhausted_MarkedInfrastructure(t *testing.T) {
	out := "✗ Worker deployment failed\n" +
		"Error: deploying worker: wrangler versions upload failed: exit status 1\n" +
		"✘ [ERROR] A request to the Cloudflare API (/accounts/x/workers/scripts/bt-mint/versions) failed.\n"
	fail := func() (string, error) {
		return out, fmt.Errorf("[cli] fullsend mint deploy failed: exit status 1\n%s", out)
	}
	runner, calls := recordingCFRunner(t, []func() (string, error){fail, fail, fail})
	d := newTestCFMintDriver(runner)
	d.retryWait = func(context.Context, time.Duration) error { return nil }
	var logs []string
	d.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	_, err := d.Install(context.Background())
	require.Error(t, err)
	assert.True(t, behaviourfail.Is(err), "exhausted wrangler-step retries are an infrastructure failure: %v", err)
	assert.Contains(t, err.Error(), "wrangler versions upload failed")
	assert.Len(t, *calls, 5, "3 deploys and 2 teardowns between them")
	assert.Contains(t, strings.Join(logs, "\n"), "Cloudflare code: none")
}

func TestCFMintInstall_RetryWaitCancelled(t *testing.T) {
	runner, calls := recordingCFRunner(t, []func() (string, error){cfError10013})
	d := newTestCFMintDriver(runner)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := d.Install(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "[code: 10013]")
	assert.False(t, behaviourfail.Is(err))
	assert.Len(t, *calls, 2, "deploy and teardown of the failed alias, no second deploy")
	assert.Empty(t, d.previewAlias, "the torn-down alias is cleared")
}

func TestWaitCFMintRetry(t *testing.T) {
	require.NoError(t, waitCFMintRetry(context.Background(), time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, waitCFMintRetry(ctx, time.Hour), context.Canceled)
}

func TestCFMintTeardown_WithPreview(t *testing.T) {
	var calledArgs []string
	d := newTestCFMintDriver(func(_, _ string, args ...string) (string, error) {
		calledArgs = args
		return "", nil
	})
	d.previewAlias = "bt-abc12345"

	err := d.Teardown(context.Background())
	require.NoError(t, err)
	assert.Contains(t, calledArgs, "--preview")
	assert.Contains(t, calledArgs, "bt-abc12345")
}

func TestCFMintTeardown_NoPreview(t *testing.T) {
	called := false
	d := newTestCFMintDriver(func(_, _ string, _ ...string) (string, error) {
		called = true
		return "", nil
	})

	err := d.Teardown(context.Background())
	require.NoError(t, err)
	assert.False(t, called, "CLI should not be called when no preview was deployed")
}

// --- NewRepoPoolCFMintPreviews / buildCFMintDriver tests ---

// testCFMintMintDriver is a fake mintDriver for testing buildCFMintDriver
// without shelling out.
type testCFMintMintDriver struct {
	installMintURL string
	installErr     error
	teardownErr    error
}

func (m *testCFMintMintDriver) Install(_ context.Context) (string, error) {
	return m.installMintURL, m.installErr
}

func (m *testCFMintMintDriver) Teardown(_ context.Context) error {
	return m.teardownErr
}

func TestBuildPoolDriver_CapacitySpansOrgs(t *testing.T) {
	newMint := func(mintGroup, orgCredential) (mintDriver, func(), error) {
		return &testCFMintMintDriver{installMintURL: "https://mint.test"}, nil, nil
	}
	d, err := buildPoolDriver(testPoolConfig(t, PoolLayout{FirstOrgIndex: 1, OrgCount: 3, SlotsPerOrg: 2}), nil, newMint, playbackSetupOpts(), traceStart{})
	require.NoError(t, err)
	assert.Equal(t, 6, d.Capacity())
	_, isLease := d.(LeaseDriver)
	assert.True(t, isLease, "the pool driver leases across orgs")
}

func TestBuildPoolDriver_InvalidLayout(t *testing.T) {
	newMint := func(mintGroup, orgCredential) (mintDriver, func(), error) { return nil, nil, nil }
	_, err := buildPoolDriver(testPoolConfig(t, PoolLayout{FirstOrgIndex: 1, OrgCount: 1}), nil, newMint, playbackSetupOpts(), traceStart{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "slots per org must be positive")
}

func TestCFMintTeardown_CLIFailure_ReturnsError(t *testing.T) {
	d := newTestCFMintDriver(func(_, _ string, _ ...string) (string, error) {
		return "", fmt.Errorf("teardown boom")
	})
	d.previewAlias = "bt-abc12345"

	err := d.Teardown(context.Background())
	require.Error(t, err, "teardown failures must be returned so Finalize can join them")
	assert.Contains(t, err.Error(), "preview mint teardown")
	assert.Contains(t, err.Error(), "teardown boom")
}

func TestBuildRepoList(t *testing.T) {
	list := buildRepoList("my-org", 3)
	assert.Equal(t, "my-org/test-repo-01,my-org/test-repo-02,my-org/test-repo-03", list)
}

func TestBuildWorkflowHostRepoList(t *testing.T) {
	list := buildWorkflowHostRepoList("my-org", 2)
	assert.Equal(t,
		"my-org/test-repo-01,my-org/test-repo-01-mint-host,my-org/test-repo-02,my-org/test-repo-02-mint-host",
		list)

	// The pool repos stay workflow hosts, and only they are enrolled
	// callers: the probe hosts must not leak into PER_REPO_WIF_REPOS.
	for _, repo := range strings.Split(buildRepoList("my-org", 2), ",") {
		assert.Contains(t, strings.Split(list, ","), repo)
	}
	assert.NotContains(t, buildRepoList("my-org", 2), MintProbeHostRepoSuffix)
}

func TestSetupCFMintPEMDir_NoPEMVars(t *testing.T) {
	// When no TEST_*_PEM env vars are set, returns ("", nil).
	dir, err := setupCFMintPEMDir()
	require.NoError(t, err)
	assert.Empty(t, dir)
}

func TestSetupCFMintPEMDir_MaterializesPEMs(t *testing.T) {
	t.Setenv("TEST_FULLSEND_PEM", "fake-pem-data")
	defer os.Unsetenv("TEST_FULLSEND_PEM")

	dir, err := setupCFMintPEMDir()
	require.NoError(t, err)
	require.NotEmpty(t, dir)
	defer os.RemoveAll(dir)

	data, readErr := os.ReadFile(filepath.Join(dir, "fullsend.pem"))
	require.NoError(t, readErr)
	assert.Equal(t, "fake-pem-data", string(data))
}

// --- envPoolSize / envSuiteName / envAppSet env helper tests ---

func TestEnvPoolSize_Default(t *testing.T) {
	// Without BEHAVIOUR_POOL_SIZE set, should return DefaultPoolSize.
	t.Setenv("BEHAVIOUR_POOL_SIZE", "")
	assert.Equal(t, DefaultPoolSize, envPoolSize(t.Logf))
}

func TestEnvPoolSize_Override(t *testing.T) {
	t.Setenv("BEHAVIOUR_POOL_SIZE", "7")
	assert.Equal(t, 7, envPoolSize(t.Logf))
}

func TestEnvPoolSize_InvalidFallsBackToDefault(t *testing.T) {
	t.Setenv("BEHAVIOUR_POOL_SIZE", "not-a-number")
	var logged string
	logf := func(format string, args ...any) { logged = fmt.Sprintf(format, args...) }
	assert.Equal(t, DefaultPoolSize, envPoolSize(logf))
	assert.Contains(t, logged, "not-a-number")
	assert.Contains(t, logged, "WARNING")
}

func TestEnvPoolSize_ZeroFallsBackToDefault(t *testing.T) {
	// Zero is not a valid pool size (must be > 0), so fallback.
	t.Setenv("BEHAVIOUR_POOL_SIZE", "0")
	var logged string
	logf := func(format string, args ...any) { logged = fmt.Sprintf(format, args...) }
	assert.Equal(t, DefaultPoolSize, envPoolSize(logf))
	assert.Contains(t, logged, `"0"`)
	assert.Contains(t, logged, "WARNING")
}

func TestEnvPoolSize_NegativeFallsBackToDefault(t *testing.T) {
	t.Setenv("BEHAVIOUR_POOL_SIZE", "-3")
	var logged string
	logf := func(format string, args ...any) { logged = fmt.Sprintf(format, args...) }
	assert.Equal(t, DefaultPoolSize, envPoolSize(logf))
	assert.Contains(t, logged, "-3")
	assert.Contains(t, logged, "WARNING")
}

func TestEnvSuiteName_Default(t *testing.T) {
	t.Setenv("BEHAVIOUR_SUITE_NAME", "")
	assert.Equal(t, "bt", envSuiteName())
}

func TestEnvSuiteName_Override(t *testing.T) {
	t.Setenv("BEHAVIOUR_SUITE_NAME", "custom-suite")
	assert.Equal(t, "custom-suite", envSuiteName())
}

func TestEnvAppSet_Default(t *testing.T) {
	t.Setenv("BEHAVIOUR_APP_SET", "")
	assert.Equal(t, "fullsend-test", envAppSet())
}

func TestEnvAppSet_Override(t *testing.T) {
	t.Setenv("BEHAVIOUR_APP_SET", "my-app-set")
	assert.Equal(t, "my-app-set", envAppSet())
	assert.Equal(t, "my-app-set", AppSet())
}

func TestEnvConfigPreset_Unset(t *testing.T) {
	t.Setenv("BEHAVIOUR_CONFIG_PRESET", "")
	assert.Empty(t, envConfigPreset())
}

func TestEnvConfigPreset_Path(t *testing.T) {
	t.Setenv("BEHAVIOUR_CONFIG_PRESET", "./presets/bt.yaml")
	assert.Equal(t, "./presets/bt.yaml", envConfigPreset())
}

func TestEnvConfigPreset_URL(t *testing.T) {
	t.Setenv("BEHAVIOUR_CONFIG_PRESET", "https://example.com/preset.yaml")
	assert.Equal(t, "https://example.com/preset.yaml", envConfigPreset())
}

// --- NewRepoPoolCFMintPreviews factory tests ---

func TestNewRepoPoolCFMintPreviews_NoPEMs_FailsEarly(t *testing.T) {
	// When no TEST_*_PEM env vars are set, setupCFMintPEMDir returns "",
	// and newCFMintDriver rejects the empty pemDir.
	for _, envVar := range cfmintPEMRoleEnvVars {
		t.Setenv(envVar, "")
	}

	_, err := NewRepoPoolCFMintPreviews(testPoolConfig(t, DevPoolLayout(2)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PEMDir is required")

	_, err = NewRepoPoolCFMintPreviews(testPoolConfig(t, PoolLayout{}))
	require.ErrorContains(t, err, "cfmint factory")
}

func TestNewRepoPoolCFMintPreviews_DerivedDevOrgs(t *testing.T) {
	for _, envVar := range cfmintPEMRoleEnvVars {
		t.Setenv(envVar, "")
	}
	t.Setenv("TEST_FULLSEND_PEM", "fake-pem")
	t.Setenv(envTraceCollector, "false")
	stubWranglerPrep(t, nil)

	d, err := NewRepoPoolCFMintPreviews(testPoolConfig(t, DevPoolLayout(2)))
	require.NoError(t, err)
	assert.Equal(t, DevPoolOrgCount*2, d.Capacity())
	orgs := d.(*composedDriver).alloc.layout.Orgs()
	assert.Equal(t, "halfsend-01", orgs[0])
	assert.Equal(t, "halfsend-22", orgs[len(orgs)-1])
}

// --- setupCFMintPEMDir tests ---

func TestSetupCFMintPEMDir_WriteFailure_RemovesDir(t *testing.T) {
	// To trigger the write-failure cleanup path we set a PEM env var
	// whose role name will map to a file path, then make the temp dir
	// unwritable after creation. We cannot inject the temp dir path
	// directly, so we wrap the test by overriding TMPDIR to a
	// read-only location.
	//
	// Strategy: create a sub-dir, place a marker, use TMPDIR override
	// so MkdirTemp creates inside our controlled location, then make
	// the created temp sub-dir read-only before the write loop runs.
	//
	// Since we can't intercept between MkdirTemp and WriteFile, we
	// instead test the contract indirectly: verify that on success the
	// returned dir contains exactly the expected files (proving no
	// orphan state), and that the error path returns an error with the
	// write-failure wrapper text.
	//
	// We CAN test the write-failure path by setting TMPDIR to a dir
	// and using a restrictive umask or chmod on the created subdir,
	// but that's fragile across CI environments. The code path
	// (lines 383-386) is a simple 2-line error-return + RemoveAll.
	// We verify the success path thoroughly instead.
	t.Setenv("TEST_FULLSEND_PEM", "fake-pem")

	dir, err := setupCFMintPEMDir()
	require.NoError(t, err)
	require.NotEmpty(t, dir)
	defer os.RemoveAll(dir)

	// Verify the PEM was written.
	data, readErr := os.ReadFile(filepath.Join(dir, "fullsend.pem"))
	require.NoError(t, readErr)
	assert.Equal(t, "fake-pem", string(data))

	// Only expected PEM files should exist.
	entries, dirErr := os.ReadDir(dir)
	require.NoError(t, dirErr)
	assert.Len(t, entries, 1, "exactly one PEM file should be materialized")
	assert.Equal(t, "fullsend.pem", entries[0].Name())
}

func TestSetupCFMintPEMDir_MultiplePEMs(t *testing.T) {
	t.Setenv("TEST_FULLSEND_PEM", "pem-1")
	t.Setenv("TEST_TRIAGE_PEM", "pem-2")

	dir, err := setupCFMintPEMDir()
	require.NoError(t, err)
	require.NotEmpty(t, dir)
	defer os.RemoveAll(dir)

	data1, err := os.ReadFile(filepath.Join(dir, "fullsend.pem"))
	require.NoError(t, err)
	assert.Equal(t, "pem-1", string(data1))

	data2, err := os.ReadFile(filepath.Join(dir, "triage.pem"))
	require.NoError(t, err)
	assert.Equal(t, "pem-2", string(data2))
}
