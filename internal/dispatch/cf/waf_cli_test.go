package cf

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCFCLI replaces the cf CLI for a test. It records every invocation
// and answers from respond. It also fails the test if wrangler's token is
// requested: WAF calls must never use it.
type fakeCFCLI struct {
	installed bool
	calls     [][]string
	respond   func(args []string) (stdout, stderr string, err error)
}

func withFakeCFCLI(t *testing.T, f *fakeCFCLI) {
	t.Helper()
	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	origLook, origRun, origWrangler := cfCLILookPathFn, cfCLIRunFn, WranglerAuthTokenFn
	cfCLILookPathFn = func(string) (string, error) {
		if !f.installed {
			return "", exec.ErrNotFound
		}
		return "/fake/bin/cf", nil
	}
	cfCLIRunFn = func(_ context.Context, args ...string) ([]byte, []byte, error) {
		f.calls = append(f.calls, args)
		out, errOut, err := f.respond(args)
		return []byte(out), []byte(errOut), err
	}
	WranglerAuthTokenFn = func(context.Context) (string, error) {
		t.Error("the wrangler OAuth token must not be used for WAF operations")
		return "", errors.New("must not be called")
	}
	t.Cleanup(func() { cfCLILookPathFn, cfCLIRunFn, WranglerAuthTokenFn = origLook, origRun, origWrangler })
}

var errExit1 = errors.New("exit status 1")

// fakeCredential returns a credential-shaped value built at run time, so
// no secret-looking literal sits in the source.
func fakeCredential() string {
	return strings.Repeat("ab", 16)
}

// --- credential selection ---

func TestNewWAFClient_EnvTokenOverrideStillUsesCFCLI(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "explicit-override-token")
	assert.True(t, WAFTokenOverride())
	assert.IsType(t, &CFCLIRulesetsClient{}, NewWAFClient())
}

func TestNewWAFClient_WithoutTokenUsesCFCLI(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	assert.False(t, WAFTokenOverride())
	assert.IsType(t, &CFCLIRulesetsClient{}, NewWAFClient())
}

// --- CheckWAFAuth ---

// With CLOUDFLARE_API_TOKEN set, cf is still required, but its saved
// login is not: the first WAF read or write validates the token.
func TestCheckWAFAuth_EnvTokenNeedsCFButNotALogin(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "not logged in", errExit1
	}}
	withFakeCFCLI(t, f)
	t.Setenv("CLOUDFLARE_API_TOKEN", "explicit-override-token")
	require.NoError(t, CheckWAFAuth(context.Background()))
	assert.Empty(t, f.calls)
}

func TestCheckWAFAuth_EnvTokenWithoutCFGivesInstallGuidance(t *testing.T) {
	f := &fakeCFCLI{installed: false}
	withFakeCFCLI(t, f)
	t.Setenv("CLOUDFLARE_API_TOKEN", "explicit-override-token")
	err := CheckWAFAuth(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCFCLIMissing)
	assert.Contains(t, err.Error(), "npm install -g cf")
	assert.NotContains(t, err.Error(), "explicit-override-token")
	assert.Empty(t, f.calls)
}

func TestCheckWAFAuth_CFAuthenticated(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) { return "user@example.com", "", nil }}
	withFakeCFCLI(t, f)
	require.NoError(t, CheckWAFAuth(context.Background()))
	assert.Equal(t, [][]string{{"auth", "whoami"}}, f.calls)
}

func TestCheckWAFAuth_CFMissingGivesInstallGuidance(t *testing.T) {
	f := &fakeCFCLI{installed: false}
	withFakeCFCLI(t, f)
	err := CheckWAFAuth(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCFCLIMissing)
	assert.Contains(t, err.Error(), "npm install -g cf")
	assert.Contains(t, err.Error(), "cf auth login")
	assert.Empty(t, f.calls)
}

func TestCheckWAFAuth_NotLoggedInGivesLoginGuidance(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "not logged in", errExit1
	}}
	withFakeCFCLI(t, f)
	err := CheckWAFAuth(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not logged in")
	assert.Contains(t, err.Error(), "cf auth login")
	assert.Contains(t, err.Error(), "Zone WAF > Edit")
}

func TestCheckWAFAuth_ErrorDoesNotLeakCredentials(t *testing.T) {
	secret := fakeCredential()
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "failed: Authorization: Bearer " + secret + " rejected", errExit1
	}}
	withFakeCFCLI(t, f)
	err := CheckWAFAuth(context.Background())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
	assert.Contains(t, err.Error(), "[REDACTED]")
}

// --- cf CLI contract ---
//
// The cf command lines the client builds are checked against
// testdata/cf-1.4.0-commands.json. That fixture was recorded from the
// published cf@1.4.0 npm package (its generated and hand-written command
// metadata), not from this package's code, so a command, positional
// argument or flag that cf does not have fails these tests even though
// the fake cf below accepts anything.

type cfCommandSpec struct {
	Command   string `json:"command"`
	Arguments []struct {
		Name     string `json:"name"`
		Position int    `json:"position"`
		Required bool   `json:"required"`
	} `json:"arguments"`
	Options    []string `json:"options"`
	HTTPMethod string   `json:"httpMethod"`
	APIPath    string   `json:"apiPath"`
}

type cfContract struct {
	Package       string                  `json:"package"`
	Version       string                  `json:"version"`
	GlobalOptions []struct{ Name string } `json:"globalOptions"`
	Commands      []cfCommandSpec         `json:"commands"`
}

func loadCFContract(t *testing.T) cfContract {
	t.Helper()
	data, err := os.ReadFile("testdata/cf-1.4.0-commands.json")
	require.NoError(t, err)
	var c cfContract
	require.NoError(t, json.Unmarshal(data, &c))
	require.Equal(t, "cf", c.Package)
	require.Equal(t, "1.4.0", c.Version)
	return c
}

// matchCFCommand returns the contract entry whose command path is a
// prefix of args, preferring the longest match, and the rest of args.
func (c cfContract) match(args []string) (*cfCommandSpec, []string) {
	var best *cfCommandSpec
	var rest []string
	bestLen := 0
	for i := range c.Commands {
		path := strings.Fields(c.Commands[i].Command)[1:] // drop "cf"
		if len(path) <= len(args) && len(path) > bestLen && strings.Join(args[:len(path)], " ") == strings.Join(path, " ") {
			best, rest, bestLen = &c.Commands[i], args[len(path):], len(path)
		}
	}
	return best, rest
}

// requireValidCFInvocation fails unless args name a command in the
// contract, supply exactly its positional arguments, and use only flags
// the command (or cf's global --zone) defines, in --flag=value form.
func requireValidCFInvocation(t *testing.T, c cfContract, args []string) *cfCommandSpec {
	t.Helper()
	spec, rest := c.match(args)
	require.NotNil(t, spec, "cf %v is not a command in the cf %s contract", args, c.Version)
	known := map[string]bool{}
	for _, o := range spec.Options {
		known[o] = true
	}
	for _, g := range c.GlobalOptions {
		known[g.Name] = true
	}
	var positional []string
	for _, a := range rest {
		if !strings.HasPrefix(a, "--") {
			positional = append(positional, a)
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		assert.True(t, known[name], "cf %s has no --%s option", spec.Command, name)
		assert.True(t, hasValue || name == "json", "--%s must be passed as --%s=value", name, name)
	}
	assert.Len(t, positional, len(spec.Arguments), "positional arguments for %s: %v", spec.Command, positional)
	return spec
}

// cfFlag returns the value of --name=value in args.
func cfFlag(args []string, name string) (string, bool) {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--"+name+"="); ok {
			return v, true
		}
	}
	return "", false
}

// --- CFCLIRulesetsClient ---

// cfEntrypointJSON is the entry point as cf prints it: the JSON result
// of `cf rulesets entrypoint get` (cf pretty-prints the API result; the
// parser also accepts the full API envelope).
const cfEntrypointJSON = `{"result":{"id":"rs-1","name":"default","rules":[` +
	`{"id":"r-1","action":"block","expression":"e","description":"d","enabled":true,"ref":"keep"}]}}`

func TestCFCLIRulesetsClient_ReadsAndWritesThroughCF(t *testing.T) {
	contract := loadCFContract(t)
	f := &fakeCFCLI{installed: true, respond: func(args []string) (string, string, error) {
		if args[1] == "entrypoint" && args[2] == "get" {
			return cfEntrypointJSON, "", nil
		}
		return "{}", "", nil
	}}
	withFakeCFCLI(t, f)
	c := NewCFCLIRulesetsClient()
	ctx := context.Background()

	rs, err := c.GetCustomRulesEntrypoint(ctx, "zone-1")
	require.NoError(t, err)
	require.Equal(t, "rs-1", rs.ID)
	require.Len(t, rs.Rules, 1)
	assert.JSONEq(t, `{"id":"r-1","action":"block","expression":"e","description":"d","enabled":true,"ref":"keep"}`, string(rs.Rules[0]))

	rules := []json.RawMessage{json.RawMessage(`{"action":"block","expression":"x","description":"d","enabled":true,"ref":"keep"}`)}
	require.NoError(t, c.CreateCustomRulesEntrypoint(ctx, "zone-1", rules))
	require.NoError(t, c.ReplaceCustomRulesEntrypoint(ctx, "zone-1", rs, rules))

	require.Len(t, f.calls, 3)
	for _, call := range f.calls {
		requireValidCFInvocation(t, contract, call)
		assert.NotContains(t, strings.Join(call, " "), "token")
	}

	// get: the zone entry point for the WAF custom rules phase
	assert.Equal(t, []string{"rulesets", "entrypoint", "get", "http_request_firewall_custom", "--zone=zone-1"}, f.calls[0])

	// create: one `rulesets create` carrying the whole ruleset
	assert.Equal(t, []string{"rulesets", "create"}, f.calls[1][:2])
	var createBody map[string]any
	createJSON, _ := cfFlag(f.calls[1], "body")
	require.NoError(t, json.Unmarshal([]byte(createJSON), &createBody))
	assert.Equal(t, "zone", createBody["kind"])
	assert.Equal(t, "http_request_firewall_custom", createBody["phase"])
	assert.Len(t, createBody["rules"], 1)

	// replace: one `entrypoint replace` (a PUT) with every rule as raw JSON
	assert.Equal(t, []string{"rulesets", "entrypoint", "replace", "http_request_firewall_custom"}, f.calls[2][:4])
	assert.Equal(t, "zone-1", mustFlag(t, f.calls[2], "zone"))
	assert.JSONEq(t, `{"name":"default","rules":[{"action":"block","expression":"x","description":"d","enabled":true,"ref":"keep"}]}`,
		mustFlag(t, f.calls[2], "body"))
}

func mustFlag(t *testing.T, args []string, name string) string {
	t.Helper()
	v, ok := cfFlag(args, name)
	require.True(t, ok, "missing --%s in %v", name, args)
	return v
}

// The cf commands used map to the single-write Rulesets operations the
// reconcile needs: a GET of the entry point and one PUT (or one POST).
func TestCFCLIRulesetsClient_CommandsMapToSingleWriteOperations(t *testing.T) {
	contract := loadCFContract(t)
	get := requireValidCFInvocation(t, contract, cfRulesetsGetArgs("z"))
	assert.Equal(t, "GET", get.HTTPMethod)
	assert.Contains(t, get.APIPath, "/rulesets/phases/{ruleset_phase}/entrypoint")

	replaceArgs, err := cfRulesetsReplaceArgs("z", map[string]any{"rules": []any{}})
	require.NoError(t, err)
	replace := requireValidCFInvocation(t, contract, replaceArgs)
	assert.Equal(t, "PUT", replace.HTTPMethod, "a replace is one PUT of the whole entry point")
	assert.Contains(t, replace.APIPath, "/rulesets/phases/{ruleset_phase}/entrypoint")

	createArgs, err := cfRulesetsCreateArgs("z", map[string]any{"rules": []any{}})
	require.NoError(t, err)
	create := requireValidCFInvocation(t, contract, createArgs)
	assert.Equal(t, "POST", create.HTTPMethod)
}

// The contract check itself must reject commands and flags cf does not
// have, or it would pass whatever the client builds.
func TestCFContract_RejectsUnknownCommandsAndFlags(t *testing.T) {
	contract := loadCFContract(t)
	spec, _ := contract.match([]string{"rulesets", "get-zone-entrypoint", "--zone-id=z"})
	assert.Nil(t, spec, "the old cf command names are not in cf 1.4.0")
	spec, _ = contract.match([]string{"rulesets", "delete-zone-rule"})
	assert.Nil(t, spec)

	spec, rest := contract.match([]string{"rulesets", "entrypoint", "replace", "http_request_firewall_custom", "--zone=z", "--data={}"})
	require.NotNil(t, spec)
	assert.NotContains(t, spec.Options, "data", "--data is not an option of cf rulesets entrypoint replace")
	assert.Contains(t, rest, "--data={}")
	assert.NotContains(t, spec.Options, "zone-id")
}

func TestCheckWAFAuth_WhoamiIsACFCommand(t *testing.T) {
	contract := loadCFContract(t)
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) { return "{}", "", nil }}
	withFakeCFCLI(t, f)
	require.NoError(t, CheckWAFAuth(context.Background()))
	require.Len(t, f.calls, 1)
	requireValidCFInvocation(t, contract, f.calls[0])
}

func TestCFCLIRulesetsClient_AcceptsBareRulesetOutput(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return `{"id":"rs-2","rules":[]}`, "", nil
	}}
	withFakeCFCLI(t, f)
	rs, err := NewCFCLIRulesetsClient().GetCustomRulesEntrypoint(context.Background(), "z")
	require.NoError(t, err)
	assert.Equal(t, "rs-2", rs.ID)
}

func TestCFCLIRulesetsClient_NotFoundMeansNoEntrypoint(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "Error: 404 Not Found", errExit1
	}}
	withFakeCFCLI(t, f)
	rs, err := NewCFCLIRulesetsClient().GetCustomRulesEntrypoint(context.Background(), "z")
	require.NoError(t, err)
	assert.Nil(t, rs)
}

// A "not found" or "404" that is not a Cloudflare API 404 response (an
// unknown subcommand, a missing local file, a number in diagnostic text)
// must stay an error, so it never reads as "no entry point exists".
func TestCFCLIRulesetsClient_NonAPINotFoundIsAnError(t *testing.T) {
	for _, stderr := range []string{
		"Error: unknown command 'rulesets' not found",
		"error: zone example.com not found",
		"spawn cf ENOENT: no such file, not found",
		"request 4040 failed with exit status 1",
		"Error: cf failed after 404 ms",
	} {
		t.Run(stderr, func(t *testing.T) {
			f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
				return "", stderr, errExit1
			}}
			withFakeCFCLI(t, f)
			rs, err := NewCFCLIRulesetsClient().GetCustomRulesEntrypoint(context.Background(), "z")
			require.Error(t, err)
			assert.Nil(t, rs)
			var apiErr *APIError
			assert.False(t, errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound)
		})
	}
}

// A failed read that is not an API 404 must fail a --no-waf reconcile
// rather than report success without removing the existing rules.
func TestReconcileMintWAF_NoWAFFailsOnNonAPINotFound(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "Error: zone example.com not found", errExit1
	}}
	withFakeCFCLI(t, f)
	_, err := reconcileMintWAF(context.Background(), NewCFCLIRulesetsClient(), "zone-1", testMintHost, WAFDisable)
	require.Error(t, err)
	require.Len(t, f.calls, 1)
}

func TestCFCLIRulesetsClient_JSONStatus404MeansNoEntrypoint(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
	}{
		{name: "top-level status", stderr: `{"status":404,"message":"ruleset not found"}`},
		{name: "top-level status with string error", stderr: `{"status":404,"error":"ruleset not found"}`},
		{name: "top-level status with array error", stderr: `{"status":404,"error":["ruleset not found"]}`},
		{name: "nested error status", stderr: `{"error":{"kind":"api","message":"could not find entrypoint ruleset in the http_request_firewall_custom phase","status":404,"errors":[{"code":10003,"message":"could not find entrypoint ruleset in the http_request_firewall_custom phase"}],"messages":[]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
				return "", tc.stderr, errExit1
			}}
			withFakeCFCLI(t, f)
			rs, err := NewCFCLIRulesetsClient().GetCustomRulesEntrypoint(context.Background(), "z")
			require.NoError(t, err)
			assert.Nil(t, rs)
		})
	}
}

func TestCFCLIRulesetsClient_Errors(t *testing.T) {
	cases := []struct {
		name   string
		stderr string
		check  func(t *testing.T, err error)
	}{
		{
			name:   "insufficient scope",
			stderr: "Error: 403 Forbidden: Authentication error (10000)",
			check: func(t *testing.T, err error) {
				var apiErr *APIError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
				wrapped := wrapWAFError(err)
				assert.Contains(t, wrapped.Error(), "Zone > Zone WAF > Edit")
				assert.Contains(t, wrapped.Error(), "cf auth login")
			},
		},
		{
			name:   "unauthenticated",
			stderr: "Error: not logged in",
			check: func(t *testing.T, err error) {
				assert.Contains(t, err.Error(), "cf auth login")
			},
		},
		{
			name:   "other failure",
			stderr: "boom",
			check: func(t *testing.T, err error) {
				assert.Contains(t, err.Error(), "cf CLI command failed")
				assert.Contains(t, err.Error(), "boom")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
				return "", tc.stderr, errExit1
			}}
			withFakeCFCLI(t, f)
			err := NewCFCLIRulesetsClient().ReplaceCustomRulesEntrypoint(context.Background(), "z", &Ruleset{ID: "rs"}, nil)
			require.Error(t, err)
			tc.check(t, err)
		})
	}
}

func TestCFCLIRulesetsClient_MissingCF(t *testing.T) {
	f := &fakeCFCLI{installed: false}
	withFakeCFCLI(t, f)
	// Use the real runner so the missing binary is detected.
	cfCLIRunFn = runCFCLI
	_, err := NewCFCLIRulesetsClient().GetCustomRulesEntrypoint(context.Background(), "z")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrCFCLIMissing)
	assert.Contains(t, err.Error(), "npm install -g cf")
}

func TestCFCLIRulesetsClient_ErrorsNeverLeakCredentials(t *testing.T) {
	secret := fakeCredential()
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "request failed with api_token=" + secret + " and Bearer " + secret, errExit1
	}}
	withFakeCFCLI(t, f)
	err := NewCFCLIRulesetsClient().CreateCustomRulesEntrypoint(context.Background(), "z", nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
}

func TestRedactCredentials_RedactsEnvToken(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "my-explicit-token-123")
	got := redactCredentials("403 for token my-explicit-token-123 here")
	assert.NotContains(t, got, "my-explicit-token-123")
}

// The reconcile works unchanged through the cf CLI client: an empty zone
// gets only the mint rules, via one create call.
func TestReconcileMintWAF_ThroughCFCLIClient(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func(args []string) (string, string, error) {
		if args[2] == "get" {
			return "", `{"error":{"kind":"api","message":"could not find entrypoint ruleset in the http_request_firewall_custom phase","status":404,"errors":[{"code":10003,"message":"could not find entrypoint ruleset in the http_request_firewall_custom phase"}],"messages":[]}}`, errExit1
		}
		return "{}", "", nil
	}}
	withFakeCFCLI(t, f)
	res, err := reconcileMintWAF(context.Background(), NewCFCLIRulesetsClient(), "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Created: 2}, res)
	require.Len(t, f.calls, 2)
	assert.Equal(t, []string{"rulesets", "create"}, f.calls[1][:2])
}

// Reconciling an existing entry point through cf is one read and one
// `entrypoint replace`, and the write carries the zone's unrelated rule
// with the fields the mint does not model (ref) intact.
func TestReconcileMintWAF_ThroughCFCLIClientIsOneReplace(t *testing.T) {
	const operatorRule = `{"id":"r-1","action":"block","expression":"e","description":"d","enabled":true,"ref":"keep"}`
	f := &fakeCFCLI{installed: true, respond: func(args []string) (string, string, error) {
		if args[2] == "get" {
			return cfEntrypointJSON, "", nil
		}
		return "{}", "", nil
	}}
	withFakeCFCLI(t, f)
	res, err := reconcileMintWAF(context.Background(), NewCFCLIRulesetsClient(), "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Created: 2}, res)
	require.Len(t, f.calls, 2, "one read and one write")
	assert.Equal(t, []string{"rulesets", "entrypoint", "replace"}, f.calls[1][:3])

	var body struct {
		Name  string            `json:"name"`
		Rules []json.RawMessage `json:"rules"`
	}
	require.NoError(t, json.Unmarshal([]byte(mustFlag(t, f.calls[1], "body")), &body))
	assert.Equal(t, "default", body.Name)
	require.Len(t, body.Rules, 3)
	assert.JSONEq(t, operatorRule, string(body.Rules[0]))
}

// A failed cf write is reported once with the permission hint, leaves
// the result at zero, and is not retried through other commands.
func TestReconcileMintWAF_CFCLIWriteFailure(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func(args []string) (string, string, error) {
		if args[2] == "get" {
			return cfEntrypointJSON, "", nil
		}
		return "", "Error: 403 Forbidden", errExit1
	}}
	withFakeCFCLI(t, f)
	res, err := reconcileMintWAF(context.Background(), NewCFCLIRulesetsClient(), "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Zone > Zone WAF > Edit")
	assert.Equal(t, WAFResult{}, res)
	require.Len(t, f.calls, 2)
}

// A 403 from cf surfaces the permission hint and stops after the read.
func TestReconcileMintWAF_CFCLIForbiddenNamesPermission(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "403 Forbidden", errExit1
	}}
	withFakeCFCLI(t, f)
	_, err := reconcileMintWAF(context.Background(), NewCFCLIRulesetsClient(), "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Zone > Zone WAF > Edit")
	assert.Len(t, f.calls, 1)
}

// The OAuth-profile and CLOUDFLARE_API_TOKEN cases run the exact same cf
// commands: the token only changes which credential cf uses, it never
// appears in argv, in an error, or in a command of its own.
func TestReconcileMintWAF_EnvTokenAndProfileRunSameCFCommands(t *testing.T) {
	const token = "explicit-override-token"
	run := func(t *testing.T, withToken bool) [][]string {
		f := &fakeCFCLI{installed: true, respond: func(args []string) (string, string, error) {
			if len(args) > 2 && args[2] == "get" {
				return cfEntrypointJSON, "", nil
			}
			return "{}", "", nil
		}}
		withFakeCFCLI(t, f)
		if withToken {
			t.Setenv("CLOUDFLARE_API_TOKEN", token)
		}
		require.NoError(t, CheckWAFAuth(context.Background()))
		_, err := reconcileMintWAF(context.Background(), NewWAFClient(), "zone-1", testMintHost, WAFEnable)
		require.NoError(t, err)
		return f.calls
	}
	profile := run(t, false)
	env := run(t, true)

	// The profile run also checks `cf auth whoami`; the token run skips it.
	require.Equal(t, []string{"auth", "whoami"}, profile[0])
	assert.Equal(t, profile[1:], env, "both credentials must run the same cf commands")
	for _, call := range env {
		assert.NotContains(t, strings.Join(call, " "), token)
	}
}

// A failing cf command never echoes the env token, even if cf prints it.
func TestReconcileMintWAF_EnvTokenNotInErrors(t *testing.T) {
	const token = "explicit-override-token"
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) {
		return "", "403 Forbidden for token " + token, errExit1
	}}
	withFakeCFCLI(t, f)
	t.Setenv("CLOUDFLARE_API_TOKEN", token)
	_, err := reconcileMintWAF(context.Background(), NewWAFClient(), "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), token)
	for _, call := range f.calls {
		assert.NotContains(t, strings.Join(call, " "), token)
	}
}

// A rule's numbers must reach cf byte for byte: the body is built from
// raw JSON, so a large integer is not rounded by a float round trip.
func TestCFCLIRulesetsClient_ReplaceKeepsRawRuleNumbers(t *testing.T) {
	f := &fakeCFCLI{installed: true, respond: func([]string) (string, string, error) { return "{}", "", nil }}
	withFakeCFCLI(t, f)
	rules := []json.RawMessage{json.RawMessage(`{"id":"r1","action":"skip","ref":"x","action_parameters":{"n":12345678901234567890}}`)}
	require.NoError(t, NewCFCLIRulesetsClient().ReplaceCustomRulesEntrypoint(context.Background(), "zone-1", &Ruleset{ID: "rs-1", Name: "default"}, rules))
	require.Len(t, f.calls, 1)
	assert.Contains(t, mustFlag(t, f.calls[0], "body"), "12345678901234567890")
}
