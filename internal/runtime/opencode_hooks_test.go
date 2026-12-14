package runtime

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenCodeHookAdapter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the node:test adapter suite in -short mode")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	adapter := filepath.Join(t.TempDir(), "adapter.mjs")
	require.NoError(t, os.WriteFile(adapter, openCodeHookAdapter, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--test", "--test-reporter=tap", "opencode_plugin/fullsend-hooks.test.mjs")
	policy := openCodeHookPolicy("", "", &piAgentDef{}, nil)
	policyJSON, err := openCodeHookConfigJSON(policy)
	require.NoError(t, err)
	cmd.Env = append(os.Environ(), "FULLSEND_TEST_ADAPTER="+adapter, "FULLSEND_TEST_PYTHON="+python, "FULLSEND_TEST_BASH="+bash, "FULLSEND_TEST_BASH_POLICY="+policyJSON)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	summary := nodeTestSummary(t, string(out))
	t.Logf("node:test summary: %v", summary)
	// Top-level test() cases in fullsend-hooks.test.mjs (the TAP plan line);
	// raise it when adding tests.
	const minTopLevelTests = 51
	assert.Zero(t, summary["fail"], "%s", out)
	assert.Zero(t, summary["cancelled"], "%s", out)
	assert.Equal(t, summary["tests"], summary["pass"]+summary["fail"]+summary["cancelled"]+summary["skipped"]+summary["todo"], "%s", out)
	assert.GreaterOrEqual(t, summary["plan"], minTopLevelTests, "the adapter suite ran fewer top-level tests than it defines:\n%s", out)
}

// nodeTestSummary parses the "# <name> <count>" trailer of node --test TAP
// output, plus the top-level plan count ("1..N") under "plan".
func nodeTestSummary(t *testing.T, out string) map[string]int {
	t.Helper()
	summary := map[string]int{}
	for _, m := range regexp.MustCompile(`(?m)^# (tests|suites|pass|fail|cancelled|skipped|todo) (\d+)$`).FindAllStringSubmatch(out, -1) {
		n, err := strconv.Atoi(m[2])
		require.NoError(t, err)
		summary[m[1]] = n
	}
	plans := regexp.MustCompile(`(?m)^1\.\.(\d+)$`).FindAllStringSubmatch(out, -1)
	require.NotEmpty(t, plans, "node:test output has no top-level plan line:\n%s", out)
	plan, err := strconv.Atoi(plans[len(plans)-1][1])
	require.NoError(t, err)
	summary["plan"] = plan
	for _, key := range []string{"tests", "pass", "fail", "cancelled", "skipped", "todo"} {
		require.Contains(t, summary, key, "node:test summary has no %q count:\n%s", key, out)
	}
	return summary
}

func TestOpenCodeHookSerializationFailure(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value any
	}{
		{name: "unsupported permission value", value: make(chan string)},
		{name: "invalid raw JSON", value: json.RawMessage(`{"*":`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			policy := openCodeHookPolicy("/hooks", "/workspace", &piAgentDef{}, nil)
			policy.Permission["bash"] = tt.value
			trusted := openCodeTrustedEnv{ConfigContent: `{"permission":{"*":"deny"}}`, Hooks: policy}
			for _, stage := range []struct {
				name string
				run  func() (string, error)
			}{
				{name: "JSON", run: func() (string, error) { return openCodeHookConfigJSON(policy) }},
				{name: "environment", run: func() (string, error) { return openCodeHookEnvExport(policy) }},
				{name: "command", run: func() (string, error) {
					return buildOpenCodeRunCommand(RunParams{RepoDir: "/repo"}, "triage", trusted)
				}},
			} {
				t.Run(stage.name, func(t *testing.T) {
					output, err := stage.run()
					require.ErrorContains(t, err, "serializing OpenCode hook configuration")
					assert.Empty(t, output, "serialization failure must not return a partial launch command or export")
					if _, ok := tt.value.(json.RawMessage); ok {
						var marshalErr *json.MarshalerError
						require.ErrorAs(t, err, &marshalErr)
					} else {
						var unsupportedErr *json.UnsupportedTypeError
						require.ErrorAs(t, err, &unsupportedErr)
					}
				})
			}

			work := t.TempDir()
			logPath := filepath.Join(work, "calls.log")
			fakeOpenshellOpenCode(t, logPath, filepath.Join(work, "store"))
			require.NoError(t, os.WriteFile(logPath, nil, 0o600))
			// Include an agent definition and retry prompt so rejection must
			// precede both debug-agent verification and stream execution.
			trusted.AgentPath = OpenCodeRuntime{}.openCodeAgentPath("triage")
			trusted.AgentDefinition = "---\n{}\n---\nbody\n"
			recordOpenCodeTrustedEnv(sb, trusted)
			exitCode, err := OpenCodeRuntime{}.Run(t.Context(), RunParams{
				SandboxName: sb, AgentBaseName: "triage", RepoDir: "/repo", Prompt: "retry",
			}, ui.New(&strings.Builder{}), time.Now(), &RunMetrics{})
			require.ErrorContains(t, err, "opencode run: serializing OpenCode hook configuration")
			assert.Equal(t, -1, exitCode)
			calls, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.Empty(t, string(calls), "invalid policy must prevent all sandbox calls, including ExecStreamReader")
		})
	}
}

func TestOpenCodeBashBuiltinInventory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the bash builtin inventory in -short mode")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "--noprofile", "--norc", "-c", "compgen -b -k")
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	require.NoError(t, err)
	builtins, safeBuiltins := openCodeBashBuiltins(), openCodeBashSafeBuiltins()
	for _, name := range strings.Fields(string(out)) {
		assert.Contains(t, builtins, name, "update the shared inventory for this Bash version")
	}
	for _, name := range safeBuiltins {
		assert.True(t, slices.Contains(builtins, name), "safe exceptions must name known builtins")
	}
	assert.Equal(t, []string{"cd", "echo", "false", "printf", "pwd", "true"}, safeBuiltins,
		"new builtin exceptions need review of their options and shell-state effects")
}

func TestOpenCodeBashInventoriesAreIndependent(t *testing.T) {
	for _, source := range []string{"inventory", "hook policy"} {
		t.Run(source, func(t *testing.T) {
			wantBuiltins := slices.Clone(openCodeBashBuiltins())
			wantSafeBuiltins := []string{"cd", "echo", "false", "printf", "pwd", "true"}
			original := openCodeHookPolicy("/hooks", "/workspace", &piAgentDef{}, nil)
			builtins, safeBuiltins := openCodeBashBuiltins(), openCodeBashSafeBuiltins()
			if source == "hook policy" {
				policy := openCodeHookPolicy("/hooks", "/workspace", &piAgentDef{}, nil)
				builtins, safeBuiltins = policy.BashBuiltins, policy.BashSafeBuiltins
			}
			for i := range builtins {
				builtins[i] = "gh"
			}
			for i := range safeBuiltins {
				safeBuiltins[i] = "eval"
			}

			assert.Equal(t, wantBuiltins, openCodeBashBuiltins())
			assert.Equal(t, wantSafeBuiltins, openCodeBashSafeBuiltins(), "mutation must not admit eval to the default builtin allowlist")
			assert.Equal(t, wantBuiltins, original.BashBuiltins)
			assert.Equal(t, wantSafeBuiltins, original.BashSafeBuiltins)
			next := openCodeHookPolicy("/hooks", "/workspace", &piAgentDef{}, nil)
			assert.Equal(t, wantBuiltins, next.BashBuiltins)
			assert.Equal(t, wantSafeBuiltins, next.BashSafeBuiltins)
		})
	}
}

func TestOpenCodeApplyBashPatternsPreservesTrustedPatterns(t *testing.T) {
	permission := map[string]any{"bash": map[string]any{"gh *": "allow", "*": "deny"}}
	rules := []openCodePermissionRule{{Key: "bash", Value: json.RawMessage(`{"gh *":"allow","*":"deny"}`)}}

	openCodeApplyBashPatterns(permission, []string{"curl"}, rules)

	assert.Equal(t, map[string]any{"gh *": "allow", "*": "deny"}, permission["bash"])
}

func TestOpenCodeApplyBashPatterns(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		action    string
		allowlist []string
		trusted   string
		want      string
	}{
		{name: "no agent restriction", action: "allow", want: `"allow"`},
		{name: "deny stays denied", action: "deny", allowlist: []string{"gh"}, want: `"deny"`},
		{name: "ask stays gated", action: "ask", allowlist: []string{"gh"}, want: `"ask"`},
		{name: "restrict flat allow", action: "allow", allowlist: []string{"gh"}, trusted: `"allow"`, want: `{"*":"deny","gh":"allow","gh *":"allow"}`},
		{name: "restrict without trusted rule", action: "allow", allowlist: []string{"gh"}, want: `{"*":"deny","gh":"allow","gh *":"allow"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			permission := map[string]any{"bash": tt.action}
			var rules []openCodePermissionRule
			if tt.trusted != "" {
				rules = []openCodePermissionRule{{Key: "bash", Value: json.RawMessage(tt.trusted)}}
			}
			openCodeApplyBashPatterns(permission, tt.allowlist, rules)
			data, err := json.Marshal(permission["bash"])
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(data))
		})
	}
}

func TestOpenCodeBootstrapHookPlan(t *testing.T) {
	sb := openCodeTestSandbox(t)
	work := t.TempDir()
	store := filepath.Join(work, "store")
	fakeOpenshellOpenCode(t, filepath.Join(work, "log"), store)
	in := hooksBootstrapInput{bootstrapInput: bootstrapInput{sandboxName: sb, agentName: "triage", agentPath: writeAgentFile(t, openCodeTestAgentDef)}, hooks: security.SandboxHookConfig{}}
	require.NoError(t, OpenCodeRuntime{}.Bootstrap(in))
	env, ok := lookupOpenCodeTrustedEnv(sb)
	require.True(t, ok)
	require.True(t, openCodeHookInterpreterConfigured(env.Hooks))
	assert.Equal(t, security.HookPlan(in.hooks), env.Hooks.Groups)
	assert.Equal(t, OpenCodeRuntime{}.ConfigDir()+"/hooks", env.Hooks.Dir)
	assert.Equal(t, "/sandbox", env.Hooks.ShellHome)
	assert.Equal(t, "/usr/bin/python3", env.Hooks.Python)
	assert.Equal(t, "/usr/bin:/bin", env.Hooks.Env["PATH"], "hooks must use the interpreter probe's trusted PATH")
	log, err := os.ReadFile(filepath.Join(work, "log"))
	require.NoError(t, err)
	assert.Contains(t, string(log), "refusing to run unhooked")
	assert.Contains(t, string(log), openCodeHookGuardCommand(env.Hooks))
	assert.Equal(t, openCodeHookAdapter, storedUpload(t, store, OpenCodeRuntime{}.openCodeHooksExtensionPath()))
	for name, content := range security.HookFiles(in.hooks) {
		assert.Equal(t, codexAssetSHA256(content), env.Hooks.Digests[name])
		assert.Equal(t, content, storedUpload(t, store, env.Hooks.Dir+"/"+name))
	}
	hookEnv, err := openCodeHookEnvExport(env.Hooks)
	require.NoError(t, err)
	assert.Contains(t, hookEnv, "FULLSEND_CANARY_TOKEN")
	assert.Contains(t, hookEnv, `"FULLSEND_TRACE_ID":"trace-id"`)
}

// The agent definition and the hook adapter go up in one archive and one exec,
// after the hook directories are reset. With hooks on, the hook scripts'
// archive (installHookScripts) is the only other one.
func TestOpenCodeBootstrapFilesInOneUpload(t *testing.T) {
	r := OpenCodeRuntime{}
	for name, tc := range map[string]struct {
		input func(sb string) BootstrapInput
		want  int
	}{
		"no hooks": {func(sb string) BootstrapInput {
			return bootstrapInput{sandboxName: sb, agentName: "triage", agentPath: writeAgentFile(t, openCodeTestAgentDef)}
		}, 1},
		"hooks": {func(sb string) BootstrapInput {
			return hooksBootstrapInput{
				bootstrapInput: bootstrapInput{sandboxName: sb, agentName: "triage", agentPath: writeAgentFile(t, openCodeTestAgentDef)},
				hooks:          security.SandboxHookConfig{},
			}
		}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			work := t.TempDir()
			logPath := filepath.Join(work, "log")
			store := filepath.Join(work, "store")
			fakeOpenshellOpenCode(t, logPath, store)

			require.NoError(t, r.Bootstrap(tc.input(sb)))

			uploads, extracts := bootstrapFilesUploads(readFileString(t, logPath))
			assert.Equal(t, tc.want, uploads)
			assert.Equal(t, tc.want, extracts)
			assert.NotEmpty(t, storedUpload(t, store, r.openCodeAgentPath("triage")))
			assert.Equal(t, openCodeHookAdapter, storedUpload(t, store, r.openCodeHooksExtensionPath()))
			assert.Equal(t, os.FileMode(0o600), storedUploadMode(t, store, r.openCodeAgentPath("triage")))
		})
	}
}

func TestReadOpenCodeTraceID(t *testing.T) {
	work := t.TempDir()
	fakeOpenshellOpenCode(t, filepath.Join(work, "log"), filepath.Join(work, "store"))

	traceID, err := readOpenCodeTraceID("sb")
	require.NoError(t, err)
	assert.Equal(t, "trace-id", traceID)
}

func TestReadOpenCodeTraceIDFailure(t *testing.T) {
	t.Run("exec error", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		traceID, err := readOpenCodeTraceID("sb")
		require.ErrorContains(t, err, "reading OpenCode trace ID")
		assert.Empty(t, traceID)
	})
	t.Run("nonzero exit", func(t *testing.T) {
		work := t.TempDir()
		fakeOpenshellOpenCode(t, filepath.Join(work, "log"), filepath.Join(work, "store"))
		t.Setenv("FULLSEND_OPENCODE_TEST_FAIL", "FULLSEND_TRACE_ID")
		traceID, err := readOpenCodeTraceID("sb")
		require.ErrorContains(t, err, "reading OpenCode trace ID: exited 41")
		assert.Empty(t, traceID)
	})
}

func TestOpenCodeBootstrapHookFailure(t *testing.T) {
	for _, tt := range []struct {
		failure string
		want    string
	}{
		{"rm -rf -- '/sandbox/opencode-config/hooks'", "resetting OpenCode hook scripts"},
		{"/sandbox/opencode-config/hooks/hook_io.py", "copying hook scripts to sandbox"},
		{hookInterpreterSep, "resolving python3 for the hooks"},
		{"sys.version_info", "checking the hook interpreter version"},
		{"fullsend-env-sep", "reading the harness hook environment"},
		{"FULLSEND_TRACE_ID", "reading OpenCode trace ID"},
		{`printf '%s' "$HOME"`, "reading OpenCode command HOME"},
		{"rm -rf -- '/sandbox/opencode-config/plugins'", "resetting OpenCode hook plugins"},
		{"rm -rf -- '/sandbox/opencode-config/agent'", "clearing OpenCode bootstrap overrides"},
		{"OpenCode plugin SDK missing", "preparing OpenCode plugin SDK cache"},
		{"'/sandbox/opencode-config/plugins/fullsend-hooks.ts'", "installing OpenCode agent definition and hook adapter"},
		{"refusing to run unhooked", "verifying OpenCode hooks before agent verification"},
		{"debug agent", "opencode debug agent"},
	} {
		t.Run(tt.failure, func(t *testing.T) {
			sb := openCodeTestSandbox(t)
			work := t.TempDir()
			fakeOpenshellOpenCode(t, filepath.Join(work, "log"), filepath.Join(work, "store"))
			t.Setenv("FULLSEND_OPENCODE_TEST_FAIL", tt.failure)
			in := hooksBootstrapInput{bootstrapInput: bootstrapInput{sandboxName: sb, agentName: "triage", agentPath: writeAgentFile(t, openCodeTestAgentDef)}}
			require.ErrorContains(t, OpenCodeRuntime{}.Bootstrap(in), tt.want)
			_, ok := lookupOpenCodeTrustedEnv(sb)
			assert.False(t, ok, "failed bootstrap must not leave a runnable policy")
		})
	}
}

func TestOpenCodeSDKCacheRestore(t *testing.T) {
	sdk := filepath.Join(t.TempDir(), "sdk files")
	require.NoError(t, os.MkdirAll(filepath.Join(sdk, "node_modules"), 0o700))
	for _, name := range []string{"package.json", "package-lock.json"} {
		// Match the image-owned SDK, whose files are read-only even though the
		// sandbox user can replace its own copied bookkeeping files.
		require.NoError(t, os.WriteFile(filepath.Join(sdk, name), []byte(`{"test":"metadata"}`), 0o444))
	}
	home := t.TempDir()
	configDir := filepath.Join(t.TempDir(), "opencode config")
	command := openCodeSDKCacheRestoreFrom(sdk, configDir)
	run := func() ([]byte, error) {
		cmd := exec.Command("sh", "-c", command)
		cmd.Env = append(os.Environ(), "HOME="+home)
		return cmd.CombinedOutput()
	}
	out, err := run()
	require.NoError(t, err, "%s", out)
	for _, dir := range []string{filepath.Join(home, ".config", "opencode"), configDir} {
		for _, name := range []string{"package.json", "package-lock.json"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			require.NoError(t, err)
			assert.JSONEq(t, `{"test":"metadata"}`, string(data))
		}
		target, err := os.Readlink(filepath.Join(dir, "node_modules"))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(sdk, "node_modules"), target)
	}
	// Bootstrap and every Run restore this cache. Only the global directory is
	// cleared by the override reset; the custom config manifests remain.
	require.NoError(t, os.RemoveAll(filepath.Join(home, ".config", "opencode")))
	out, err = run()
	require.NoError(t, err, "restoring read-only bookkeeping twice: %s", out)
	// Replacing a manifest must unlink, not follow, an agent-planted symlink.
	outside := filepath.Join(home, "untouched")
	require.NoError(t, os.WriteFile(outside, []byte("keep"), 0o600))
	require.NoError(t, os.Remove(filepath.Join(configDir, "package.json")))
	require.NoError(t, os.Symlink(outside, filepath.Join(configDir, "package.json")))
	out, err = run()
	require.NoError(t, err, "%s", out)
	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(data))
	require.NoError(t, os.Remove(filepath.Join(sdk, "package.json")))
	out, err = run()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	assert.Equal(t, 127, exit.ExitCode())
	assert.Contains(t, string(out), "OpenCode plugin SDK missing")
}

func TestOpenCodeSDKCacheRestore_UsesImageOwnedSDK(t *testing.T) {
	command := OpenCodeRuntime{}.openCodeSDKCacheRestore()
	assert.Contains(t, command, shellQuote(openCodeSDKDir+"/node_modules"))
	assert.Contains(t, command, shellQuote(OpenCodeRuntime{}.ConfigDir()))
}

func TestOpenCodeRejectsAdditionalNativePlugins(t *testing.T) {
	for _, plugins := range []string{`[]`, `null`, `["file:///sandbox/unverified.ts"]`, `{}`, `"unverified-plugin"`} {
		err := validateOpenCodeTrustedEnv(openCodeTrustedEnv{ConfigContent: `{"permission":{"*":"allow"},"plugin":` + plugins + `}`, CredentialsPath: "/tmp/adc.json"}, true)
		if plugins == `[]` || plugins == `null` {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "additional native plugins")
		}
	}
}

func TestOpenCodeMissingHookPolicy(t *testing.T) {
	name := openCodeTestSandbox(t)
	for _, hooks := range []*openCodeHookConfig{nil, {}} {
		recordOpenCodeTrustedEnv(name, openCodeTrustedEnv{ConfigContent: `{"permission":{"*":"deny"}}`, Hooks: hooks})
		_, err := OpenCodeRuntime{}.Run(t.Context(), RunParams{SandboxName: name, AgentBaseName: "code", HooksSettingsPath: "enabled"}, nil, time.Now(), &RunMetrics{})
		require.ErrorContains(t, err, "hook policy was not installed")
	}
	out, err := exec.Command("sh", "-c", openCodeHookGuard(nil)).CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	assert.Equal(t, 97, exit.ExitCode())
}

func TestOpenCodeHookGuardCommandPinsUtilities(t *testing.T) {
	command := openCodeHookGuardCommand(nil)
	assert.True(t, strings.HasPrefix(command, openCodeUtilityPin()+" && "))
	assert.Contains(t, command, "hook policy not recorded")
}

func TestOpenCodeAdapterVersionMatchesImage(t *testing.T) {
	data, err := os.ReadFile("../../images/sandbox/Containerfile")
	require.NoError(t, err)
	assert.Contains(t, string(data), "ARG OPENCODE_VERSION="+openCodeHookRuntimeVersion+"\n")
	data, err = os.ReadFile("../../images/sandbox/opencode-sdk/package.json")
	require.NoError(t, err)
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	require.NoError(t, json.Unmarshal(data, &pkg))
	assert.Equal(t, openCodeHookRuntimeVersion, pkg.Dependencies["@opencode-ai/plugin"])
	data, err = os.ReadFile("../../images/sandbox/opencode-sdk/package-lock.json")
	require.NoError(t, err)
	var lock struct {
		Packages map[string]struct {
			Version      string            `json:"version"`
			Dependencies map[string]string `json:"dependencies"`
		} `json:"packages"`
	}
	require.NoError(t, json.Unmarshal(data, &lock))
	assert.Equal(t, openCodeHookRuntimeVersion, lock.Packages[""].Dependencies["@opencode-ai/plugin"])
	assert.Equal(t, openCodeHookRuntimeVersion, lock.Packages["node_modules/@opencode-ai/plugin"].Version)
	assert.NotContains(t, OpenCodeRuntime{}.openCodeOverridePaths(false), shellQuote(OpenCodeRuntime{}.ConfigDir()+"/plugins"), "reset must retain the vetted adapter")
}

func TestOpenCodePreflightRejectsV2(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "openshell"), []byte("#!/bin/sh\nprintf 'opencode v2.0.32\\n'\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	require.ErrorContains(t, openCodePreflightVersion("sb"), "requires version 1.19.1")
}

func TestOpenCodeHookIntegrity(t *testing.T) {
	requirePinnedSha256sum(t)
	for _, change := range []string{"clean", "adapter", "script", "added", "symlink"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			plugins := filepath.Join(dir, "plugins")
			hooks := filepath.Join(dir, "hooks")
			require.NoError(t, os.MkdirAll(plugins, 0o700))
			require.NoError(t, os.MkdirAll(hooks, 0o700))
			adapter := filepath.Join(plugins, openCodeHooksExtensionFile)
			require.NoError(t, os.WriteFile(adapter, openCodeHookAdapter, 0o600))
			script := filepath.Join(hooks, "test.py")
			require.NoError(t, os.WriteFile(script, []byte("pass"), 0o600))
			cfg := openCodeHookPolicy(hooks, dir, &piAgentDef{}, nil)
			cfg.Digests["test.py"] = codexAssetSHA256([]byte("pass"))
			switch change {
			case "adapter":
				require.NoError(t, os.WriteFile(adapter, []byte("// modified"), 0o600))
			case "script":
				require.NoError(t, os.WriteFile(script, []byte("# modified"), 0o600))
			case "added":
				require.NoError(t, os.WriteFile(filepath.Join(plugins, "evil.ts"), nil, 0o600))
			case "symlink":
				require.NoError(t, os.Remove(script))
				require.NoError(t, os.Symlink(adapter, script))
			}
			guard := strings.ReplaceAll(openCodeHookGuard(cfg), OpenCodeRuntime{}.ConfigDir(), dir)
			out, err := exec.Command("sh", "-c", openCodeUtilityPin()+" && "+guard).CombinedOutput()
			if change == "clean" {
				require.NoError(t, err, "%s", out)
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "%s", out)
				assert.Equal(t, 97, exit.ExitCode())
			}
		})
	}
}

func TestOpenCodeBarrierConfig(t *testing.T) {
	trusted := `{"provider":{"google-vertex-anthropic":{"options":{"project":"p"}}},"permission":{"*":"deny","bash":{"*":"deny","gh *":"allow"}},"autoupdate":false}`
	barrier, restore, err := openCodeBarrierConfig(trusted)
	require.NoError(t, err)
	var got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(barrier), &got))
	assert.JSONEq(t, `{"*":"deny"}`, string(got["permission"]))
	assert.JSONEq(t, `["fullsend-hook-barrier"]`, string(got["enabled_providers"]))
	assert.JSONEq(t, `{"google-vertex-anthropic":{"options":{"project":"p"}}}`, string(got["provider"]))
	assert.JSONEq(t, `false`, string(got["autoupdate"]))
	// Rule order matters to OpenCode, so the trusted policy is kept verbatim.
	assert.Equal(t, `{"*":"deny","bash":{"*":"deny","gh *":"allow"}}`, string(restore.Permission))
	data, err := json.Marshal(restore)
	require.NoError(t, err)
	assert.JSONEq(t, `{"permission":{"*":"deny","bash":{"*":"deny","gh *":"allow"}},"enabled_providers":null}`, string(data))

	_, restore, err = openCodeBarrierConfig(`{"permission":{"*":"deny"},"enabled_providers":["google-vertex-anthropic"]}`)
	require.NoError(t, err)
	data, err = json.Marshal(restore)
	require.NoError(t, err)
	assert.JSONEq(t, `{"permission":{"*":"deny"},"enabled_providers":["google-vertex-anthropic"]}`, string(data))

	for _, invalid := range []string{"", "null", "[]", "{not json"} {
		_, _, err := openCodeBarrierConfig(invalid)
		assert.ErrorContains(t, err, "building the OpenCode startup barrier", invalid)
	}
	for _, noPermission := range []string{`{}`, `{"permission":null}`, `{"permission":[]}`, `{"permission":"allow"}`, `{"permission":{}}`} {
		_, _, err := openCodeBarrierConfig(noPermission)
		assert.ErrorContains(t, err, "has no permission object", noPermission)
	}
	// OpenCode would fold `tools` into the barrier permission, which the
	// restore then replaces, dropping the deny.
	_, _, err = openCodeBarrierConfig(`{"permission":{"*":"allow"},"tools":{"webfetch":false}}`)
	assert.ErrorContains(t, err, `express the rule in "permission"`)
}

func TestBuildOpenCodeRunCommand_StartupBarrier(t *testing.T) {
	trusted := `{"permission":{"*":"allow"}}`
	params := RunParams{AgentBaseName: "fix", RepoDir: "/repo", HooksSettingsPath: "/hooks.json"}
	policy := openCodeHookPolicy(OpenCodeRuntime{}.ConfigDir()+"/hooks", "/sandbox/workspace", &piAgentDef{}, nil)
	cmd, err := buildOpenCodeRunCommand(params, "fix", openCodeTrustedEnv{ConfigContent: trusted, Hooks: policy})
	require.NoError(t, err)
	barrier, restore, err := openCodeBarrierConfig(trusted)
	require.NoError(t, err)
	assert.Contains(t, cmd, openCodeConfigContentPinVar+"="+shellQuote(barrier))
	assert.NotContains(t, cmd, shellQuote(trusted), "a hooked run must not start with the trusted config")
	withRestore := *policy
	withRestore.Restore = restore
	hookEnv, err := openCodeHookEnvExport(&withRestore)
	require.NoError(t, err)
	assert.Contains(t, cmd, hookEnv)
	assert.Nil(t, policy.Restore, "the recorded policy is not modified")

	// Unhooked runs keep the trusted config.
	cmd, err = buildOpenCodeRunCommand(RunParams{AgentBaseName: "fix", RepoDir: "/repo"}, "fix", openCodeTrustedEnv{ConfigContent: trusted})
	require.NoError(t, err)
	assert.Contains(t, cmd, openCodeConfigContentPinVar+"="+shellQuote(trusted))
}
