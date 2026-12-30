package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/dispatch/cf"
)

// fakeMintCFAPI is a CloudflareAPIClient for CLI deploy tests. It holds
// one in-memory WAF custom rules entry point and counts Rulesets calls.
type fakeMintCFAPI struct {
	ruleset       *cf.Ruleset
	rulesetCalls  int
	writeCalls    int
	attachCalls   int
	getRulesetErr error
	writeErr      error // fails the one ruleset write without changing the ruleset
	commitErr     error // commits the one ruleset write, then fails it (a lost response)
}

func (f *fakeMintCFAPI) AttachCustomDomain(context.Context, string, string, string, string) error {
	f.attachCalls++
	return nil
}

func (f *fakeMintCFAPI) RemoveCustomDomain(context.Context, string, string) error { return nil }

func (f *fakeMintCFAPI) LookupZoneID(context.Context, string) (string, error) {
	return "zone-abc123", nil
}

func (f *fakeMintCFAPI) ListDNSRecords(context.Context, string, string) ([]cf.DNSRecord, error) {
	return nil, nil
}

func (f *fakeMintCFAPI) DeleteDNSRecord(context.Context, string, string) error { return nil }

func (f *fakeMintCFAPI) GetCustomRulesEntrypoint(context.Context, string) (*cf.Ruleset, error) {
	f.rulesetCalls++
	if f.getRulesetErr != nil {
		return nil, f.getRulesetErr
	}
	if f.ruleset == nil {
		return nil, nil
	}
	cp := *f.ruleset
	cp.Rules = append([]json.RawMessage(nil), f.ruleset.Rules...)
	return &cp, nil
}

func (f *fakeMintCFAPI) CreateCustomRulesEntrypoint(_ context.Context, _ string, rules []json.RawMessage) error {
	f.rulesetCalls++
	f.writeCalls++
	if f.writeErr != nil {
		return f.writeErr
	}
	f.ruleset = &cf.Ruleset{ID: "rs-1", Rules: rules}
	return f.commitErr
}

func (f *fakeMintCFAPI) ReplaceCustomRulesEntrypoint(_ context.Context, _ string, rs *cf.Ruleset, rules []json.RawMessage) error {
	f.rulesetCalls++
	f.writeCalls++
	if f.writeErr != nil {
		return f.writeErr
	}
	f.ruleset = &cf.Ruleset{ID: rs.ID, Rules: rules}
	return f.commitErr
}

// withMintWAFFakes installs a fake wrangler, zone resolver and
// Cloudflare API client for the test's lifetime. zoneCalls counts zone
// resolutions so tests can assert no Cloudflare call was made.
func withMintWAFFakes(t *testing.T, api *fakeMintCFAPI) (sourceDir string, zoneCalls *int) {
	t.Helper()
	withCFEnvVars(t)
	sourceDir = createMinimalWorkerSourceDir(t)
	withMintCFWrangler(t, &fakeCFWranglerRunner{deployURL: "https://fullsend-mint.workers.dev"})

	calls := 0
	origResolve := cf.ResolveZoneIDForDomainFn
	cf.ResolveZoneIDForDomainFn = func(context.Context, string) (string, error) {
		calls++
		return "zone-abc123", nil
	}
	t.Cleanup(func() { cf.ResolveZoneIDForDomainFn = origResolve })

	origAPI := mintCFAPIFn
	mintCFAPIFn = func() cf.CloudflareAPIClient { return api }
	t.Cleanup(func() { mintCFAPIFn = origAPI })

	origWAF := mintWAFAPIFn
	mintWAFAPIFn = func() cf.WAFRulesetsAPI { return api }
	t.Cleanup(func() { mintWAFAPIFn = origWAF })

	origCheck := mintCFWAFAuthCheckFn
	mintCFWAFAuthCheckFn = func(context.Context) error { return nil }
	t.Cleanup(func() { mintCFWAFAuthCheckFn = origCheck })
	return sourceDir, &calls
}

// runMintDeployCapture runs `fullsend mint deploy` with args and returns
// its stdout.
func runMintDeployCapture(t *testing.T, args ...string) (string, error) {
	t.Helper()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	cmd := newRootCmd()
	cmd.SetArgs(append([]string{"mint", "deploy", "--platform=cloudflare"}, args...))
	runErr := cmd.Execute()

	w.Close()
	os.Stdout = oldStdout
	out, _ := io.ReadAll(r)
	return string(out), runErr
}

func TestMintDeployCmd_WAFInvalidCombinationsFailBeforeAPICalls(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"both flags", []string{"--custom-domain=mint.fullsend.sh", "--waf", "--no-waf"}, "--waf and --no-waf are mutually exclusive"},
		{"waf with preview", []string{"--waf", "--preview=bt-test-42"}, "--waf is not supported for preview deploys"},
		{"no-waf with preview", []string{"--no-waf", "--preview=bt-test-42"}, "--no-waf is not supported for preview deploys"},
		{"waf without custom domain", []string{"--waf"}, "--waf requires --custom-domain"},
		{"no-waf without custom domain", []string{"--no-waf"}, "--no-waf requires --custom-domain"},
		{"workers.dev hostname", []string{"--waf", "--custom-domain=fullsend-mint.acme.workers.dev"}, "not supported for workers.dev hostnames"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeMintCFAPI{}
			sourceDir, zoneCalls := withMintWAFFakes(t, api)
			_, err := runMintDeployCapture(t, append(tc.args, "--source-dir="+sourceDir)...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Zero(t, *zoneCalls, "no zone lookup before flag validation")
			assert.Zero(t, api.rulesetCalls, "no Rulesets call before flag validation")
		})
	}
}

func TestMintDeployCmd_WAFDryRun(t *testing.T) {
	api := &fakeMintCFAPI{}
	sourceDir, zoneCalls := withMintWAFFakes(t, api)

	out, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--waf", "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "Would create or reconcile these mint-owned WAF custom rules for mint.fullsend.sh")
	assert.Contains(t, out, "fullsend-mint-waf:mint.fullsend.sh:method-path")
	assert.Contains(t, out, "fullsend-mint-waf:mint.fullsend.sh:content-type")

	out, err = runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--no-waf", "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, out, "Would remove the mint-owned WAF custom rules for mint.fullsend.sh")

	out, err = runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--dry-run")
	require.NoError(t, err)
	assert.NotContains(t, out, "WAF custom rules")

	assert.Zero(t, *zoneCalls)
	assert.Zero(t, api.rulesetCalls)
}

func TestMintDeployCmd_WAFEnableAndDisable(t *testing.T) {
	api := &fakeMintCFAPI{}
	sourceDir, _ := withMintWAFFakes(t, api)

	out, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--waf")
	require.NoError(t, err)
	assert.Contains(t, out, "WAF custom rules for mint.fullsend.sh: 2 created, 0 updated, 0 deleted, 0 unchanged")
	assert.Contains(t, out, "WAF: enabled for mint.fullsend.sh")
	require.NotNil(t, api.ruleset)
	assert.Len(t, api.ruleset.Rules, 2)
	assert.Equal(t, 1, api.attachCalls)
	assert.Equal(t, 1, api.writeCalls, "enabling makes one ruleset write")

	out, err = runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--waf")
	require.NoError(t, err)
	assert.Contains(t, out, "0 created, 0 updated, 0 deleted, 2 unchanged")
	assert.Equal(t, 1, api.writeCalls, "a converged repeat makes no write")

	out, err = runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--no-waf")
	require.NoError(t, err)
	assert.Contains(t, out, "0 created, 0 updated, 2 deleted, 0 unchanged")
	assert.Contains(t, out, "WAF: removed for mint.fullsend.sh")
	assert.Empty(t, api.ruleset.Rules)
	assert.Equal(t, 2, api.writeCalls, "removing makes one more ruleset write")
}

func TestMintDeployCmd_NoWAFFlagLeavesRulesUntouched(t *testing.T) {
	api := &fakeMintCFAPI{}
	sourceDir, _ := withMintWAFFakes(t, api)

	out, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh")
	require.NoError(t, err)
	assert.Zero(t, api.rulesetCalls)
	assert.NotContains(t, out, "WAF custom rules")
	assert.NotContains(t, out, "WAF:")
	assert.Equal(t, 1, api.attachCalls)
}

func TestMintDeployCmd_WAFPermissionError(t *testing.T) {
	api := &fakeMintCFAPI{getRulesetErr: &cf.APIError{StatusCode: http.StatusForbidden, Body: "forbidden"}}
	sourceDir, _ := withMintWAFFakes(t, api)

	out, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--waf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Zone > Zone WAF > Edit")
	assert.Contains(t, out, "WAF custom rules for mint.fullsend.sh: 0 created")
	assert.Zero(t, api.attachCalls, "the domain is not attached when the WAF reconcile fails")
}

// A failed ruleset write (here a missing Zone WAF Edit permission, which
// only a write reveals) is one attempt, leaves the zone's rules as they
// were, and stops the deploy before the domain is attached.
func TestMintDeployCmd_WAFWriteFailureStopsBeforeDeploy(t *testing.T) {
	api := &fakeMintCFAPI{writeErr: &cf.APIError{StatusCode: http.StatusForbidden, Body: "forbidden"}}
	sourceDir, _ := withMintWAFFakes(t, api)
	wrangler := &fakeCFWranglerRunner{deployURL: "https://fullsend-mint.workers.dev"}
	withMintCFWrangler(t, wrangler)

	out, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--waf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Zone > Zone WAF > Edit")
	assert.Contains(t, out, "WAF custom rules for mint.fullsend.sh: 0 created, 0 updated, 0 deleted, 0 unchanged")
	assert.Equal(t, 1, api.writeCalls)
	assert.Nil(t, api.ruleset)
	assert.Zero(t, api.attachCalls)
	assert.Empty(t, wrangler.deployCalls, "the Worker is not deployed")
	assert.Empty(t, wrangler.secretCalls)
}

// A write whose response is lost can still commit. The deploy fails
// without printing definitive zero-change counts, because the rules may
// have changed.
func TestMintDeployCmd_WAFIndeterminateWriteReportsUnknownOutcome(t *testing.T) {
	api := &fakeMintCFAPI{commitErr: errors.New("cf CLI command failed: connection reset")}
	sourceDir, _ := withMintWAFFakes(t, api)

	out, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", "--waf")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "may have been applied")
	assert.Contains(t, out, "outcome unknown, up to 2 created, 0 updated, 0 deleted may have been applied")
	assert.NotContains(t, out, "0 created, 0 updated, 0 deleted, 0 unchanged")
	assert.NotNil(t, api.ruleset, "the fake committed the write before failing")
	assert.Zero(t, api.attachCalls)
}

// A failed WAF credential check stops the deploy before any zone lookup,
// Worker deploy, PEM upload or domain attachment, and prints guidance.
func TestMintDeployCmd_WAFAuthCheckFailureStopsBeforeDeploy(t *testing.T) {
	for _, flag := range []string{"--waf", "--no-waf"} {
		t.Run(flag, func(t *testing.T) {
			api := &fakeMintCFAPI{}
			sourceDir, zoneCalls := withMintWAFFakes(t, api)
			wrangler := &fakeCFWranglerRunner{deployURL: "https://fullsend-mint.workers.dev"}
			withMintCFWrangler(t, wrangler)
			mintCFWAFAuthCheckFn = func(context.Context) error {
				return errors.New("the cf CLI is not logged in: run 'cf auth login' to sign in")
			}

			_, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh", flag)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cf auth login")
			assert.Zero(t, *zoneCalls)
			assert.Zero(t, api.rulesetCalls)
			assert.Zero(t, api.attachCalls)
			assert.Empty(t, wrangler.deployCalls)
			assert.Empty(t, wrangler.secretCalls)
		})
	}
}

// Without --waf/--no-waf the credential check never runs, so deploys
// work without the cf CLI.
func TestMintDeployCmd_NoWAFFlagSkipsAuthCheck(t *testing.T) {
	api := &fakeMintCFAPI{}
	sourceDir, _ := withMintWAFFakes(t, api)
	mintCFWAFAuthCheckFn = func(context.Context) error {
		t.Error("WAF auth check must not run without --waf/--no-waf")
		return nil
	}
	_, err := runMintDeployCapture(t, "--source-dir="+sourceDir, "--custom-domain=mint.fullsend.sh")
	require.NoError(t, err)
}

func TestMintDeployCmd_WAFFlagsWarnOnGCP(t *testing.T) {
	oldStderr := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w

	cmd := newRootCmd()
	cmd.SetArgs([]string{"mint", "deploy", "--platform=gcp", "--project=my-project-id", "--dry-run", "--waf", "--no-waf"})
	_ = cmd.Execute()

	w.Close()
	os.Stderr = oldStderr
	out, _ := io.ReadAll(r)
	assert.Contains(t, string(out), "--waf is a Cloudflare flag")
	assert.Contains(t, string(out), "--no-waf is a Cloudflare flag")
}
