package harness

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLint(t *testing.T) {
	t.Run("valid harness returns nil", func(t *testing.T) {
		h := &Harness{Role: "triage"}
		assert.Nil(t, h.Lint())
	})

	t.Run("role and slug set", func(t *testing.T) {
		h := &Harness{Role: "triage", Slug: "my-slug"}
		assert.Nil(t, h.Lint())
	})
}

func TestLint_RunnerEnvDeprecated(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "test",
		RunnerEnv: map[string]string{"FOO": "bar"},
	}

	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityWarning, diags[0].Severity)
	assert.Equal(t, CodeRunnerEnvDeprecated, diags[0].Code)
	assert.Equal(t, "runner_env", diags[0].Field)
	assert.Contains(t, diags[0].Message, "deprecated")
	assert.Contains(t, diags[0].Message, "env.runner")
}

func TestLint_RunnerEnvAndEnvBothPresent(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "test",
		RunnerEnv: map[string]string{"FOO": "bar"},
		Env:       &EnvConfig{Runner: map[string]string{"BAZ": "qux"}},
	}

	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityWarning, diags[0].Severity)
	assert.Equal(t, CodeRunnerEnvDeprecated, diags[0].Code)
	assert.Contains(t, diags[0].Message, "env.runner takes precedence")
}

func TestLint_NoWarningWithoutRunnerEnv(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Env:   &EnvConfig{Runner: map[string]string{"FOO": "bar"}},
	}

	diags := h.Lint()
	assert.Empty(t, diags)
}

// A cap is checked only before a retry, so it warns when the harness can
// run just one iteration.
func TestLint_MaxCostUSDWithoutRetries(t *testing.T) {
	ptr := func(v float64) *float64 { return &v }
	cases := []struct {
		name  string
		cap   *float64
		loop  *ValidationLoop
		warns bool
	}{
		{name: "cap, no validation_loop", cap: ptr(5), warns: true},
		{name: "cap, max_iterations unset", cap: ptr(5), loop: &ValidationLoop{Script: "v.sh"}, warns: true},
		{name: "cap, max_iterations 1", cap: ptr(5), loop: &ValidationLoop{Script: "v.sh", MaxIterations: 1}, warns: true},
		{name: "cap, max_iterations 2", cap: ptr(5), loop: &ValidationLoop{Script: "v.sh", MaxIterations: 2}},
		{name: "explicit 0 is unlimited", cap: ptr(0)},
		{name: "no cap", loop: &ValidationLoop{Script: "v.sh", MaxIterations: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Harness{Agent: "agents/test.md", Role: "test", MaxCostUSD: tc.cap, ValidationLoop: tc.loop}
			diags := h.Lint()
			if !tc.warns {
				assert.Empty(t, diags)
				return
			}
			require.Len(t, diags, 1)
			assert.Equal(t, CodeMaxCostUSDWithoutRetries, diags[0].Code)
			assert.Equal(t, SeverityWarning, diags[0].Severity)
			assert.Equal(t, "max_cost_usd", diags[0].Field)
		})
	}
}

func TestLint_EnvSandboxWithHostFilesEnvOverlap(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Env:   &EnvConfig{Sandbox: map[string]string{"GH_TOKEN": "${GH_TOKEN}"}},
		HostFiles: []HostFile{
			{Src: "${FULLSEND_DIR}/env/review.env", Dest: "/sandbox/workspace/.env.d/review.env", Expand: true},
		},
	}

	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityWarning, diags[0].Severity)
	assert.Equal(t, CodeSandboxHostFilesCollision, diags[0].Code)
	assert.Equal(t, "env.sandbox", diags[0].Field)
	assert.Contains(t, diags[0].Message, "env.sandbox values take precedence")
}

func TestLint_EnvSandboxWithHostFilesNoOverlap(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		Env:   &EnvConfig{Sandbox: map[string]string{"GH_TOKEN": "${GH_TOKEN}"}},
		HostFiles: []HostFile{
			{Src: "/path/to/ca.crt", Dest: "/sandbox/workspace/certs/ca.crt"},
		},
	}

	diags := h.Lint()
	assert.Empty(t, diags)
}

func TestLint_ForgeDeprecationWarning(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
		Forge: map[string]*ForgeConfig{
			"github": {PreScript: "scripts/gh.sh"},
		},
		hadForgeBeforeResolve: true, // simulate LoadWithOpts capturing this
	}
	diags := h.Lint()
	var found bool
	for _, d := range diags {
		if d.Field == "forge" {
			found = true
			assert.Equal(t, SeverityWarning, d.Severity)
			assert.Equal(t, CodeForgeDeprecated, d.Code)
			assert.Contains(t, d.Message, "deprecated")
			assert.Contains(t, d.Message, "overlays")
		}
	}
	assert.True(t, found, "expected forge deprecation warning")
}

func TestLint_NoForgeNoDeprecationWarning(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "fix",
	}
	diags := h.Lint()
	for _, d := range diags {
		assert.NotEqual(t, "forge", d.Field, "should not have forge warning")
	}
}

func TestLint_AllowedRemoteResourcesWithoutAllowRuntimeFetch(t *testing.T) {
	h := &Harness{
		Agent:                  "agents/test.md",
		Role:                   "test",
		AllowedRemoteResources: []string{"https://github.com/org/"},
	}

	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityWarning, diags[0].Severity)
	assert.Equal(t, CodeAllowedRemoteImplicitFetch, diags[0].Code)
	assert.Equal(t, "allowed_remote_resources", diags[0].Field)
	assert.Contains(t, diags[0].Message, "allow_runtime_fetch: true")
	assert.Contains(t, diags[0].Message, "deprecated")
}

func TestLint_AllowRuntimeFetchExplicit(t *testing.T) {
	h := &Harness{
		Agent:                  "agents/test.md",
		Role:                   "test",
		AllowedRemoteResources: []string{"https://github.com/org/"},
		AllowRuntimeFetch:      true,
	}

	assert.Empty(t, h.Lint())
}

func TestLint_URLSkillsSuppressFetchDeprecation(t *testing.T) {
	// URL-dir resources start the fetch service for a non-deprecated
	// reason, mirroring shouldStartFetchService.
	h := &Harness{
		Agent:                  "agents/test.md",
		Role:                   "test",
		AllowedRemoteResources: []string{"https://github.com/org/"},
		Skills:                 []SkillEntry{{Source: "https://github.com/org/skills/tree/abc/rust#sha256=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},
	}

	assert.Empty(t, h.Lint())
}

func TestLint_PreflightCheckLooksLikeScriptPath(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		ValidationLoop: &ValidationLoop{
			Script:         "scripts/validate.sh",
			PreflightCheck: "scripts/common-preflight.sh",
		},
	}

	diags := h.Lint()
	// A set nested value also carries the deprecation warning
	// (TestLint_PreflightCheck_NestedFieldDeprecation), so this test
	// scopes to the path-like diagnostic, found by message rather than
	// by total count.
	var pathLike *Diagnostic
	for i := range diags {
		if strings.Contains(diags[i].Message, "looks like a script path") {
			pathLike = &diags[i]
		}
	}
	require.NotNil(t, pathLike, "expected a path-like diagnostic, got %v", diags)
	assert.Equal(t, SeverityError, pathLike.Severity)
	assert.Equal(t, CodePreflightCheckPath, pathLike.Code)
	assert.Equal(t, "validation_loop.preflight_check", pathLike.Field)
	assert.Contains(t, pathLike.Message, "sh -c")
	assert.Contains(t, pathLike.Message, "pre_script")
	assert.Contains(t, pathLike.Message, "scripts/common-preflight.sh")
}

func TestLint_PreflightCheckLiteralCommand(t *testing.T) {
	h := &Harness{
		Agent: "agents/test.md",
		Role:  "test",
		ValidationLoop: &ValidationLoop{
			Script:         "scripts/validate.sh",
			PreflightCheck: "python3 -c 'import jsonschema'",
		},
	}

	// A literal command never triggers the path-like heuristic, so the
	// set nested field's deprecation warning — and nothing else —
	// is the expected diagnostic (pinned in full by
	// TestLint_PreflightCheck_NestedFieldDeprecation).
	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityWarning, diags[0].Severity)
	assert.Equal(t, "validation_loop.preflight_check", diags[0].Field)
	assert.Contains(t, diags[0].Message, "deprecated")
}

func TestPreflightCheckDiagnostic(t *testing.T) {
	d := PreflightCheckDiagnostic("validation_loop.preflight_check", "scripts/validate.sh")
	require.NotNil(t, d)
	assert.Equal(t, SeverityError, d.Severity)
	assert.Equal(t, "validation_loop.preflight_check", d.Field)
	assert.Contains(t, d.Message, "scripts/validate.sh")

	assert.Nil(t, PreflightCheckDiagnostic("validation_loop.preflight_check", "sh scripts/validate.sh"))
	// A ${VAR} reference never matches the heuristic, which is why run
	// also checks the expanded value (#8747).
	assert.Nil(t, PreflightCheckDiagnostic("validation_loop.preflight_check", "${PREFLIGHT_CMD}"))
}

func TestLint_PreflightCheckPathLikeMatching(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{name: "relative script", cmd: "scripts/common-preflight.sh", want: true},
		{name: "dot-relative script", cmd: "./scripts/check.py", want: true},
		{name: "absolute script", cmd: "/usr/local/bin/preflight.rb", want: true},
		{name: "bare basename", cmd: "tool.js", want: true},
		{name: "command with args", cmd: "bash scripts/foo.sh", want: false},
		{name: "interpreter invocation", cmd: "sh scripts/a.sh", want: false},
		{name: "python inline", cmd: `python3 -c "import jsonschema"`, want: false},
		{name: "shell pipeline", cmd: "command -v jq >/dev/null", want: false},
		{name: "quoted path", cmd: "'scripts/foo.sh'", want: false},
		{name: "empty", cmd: "", want: false},
		{name: "whitespace only", cmd: "   ", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Harness{
				Agent: "agents/test.md",
				Role:  "test",
				ValidationLoop: &ValidationLoop{
					Script:         "scripts/validate.sh",
					PreflightCheck: tc.cmd,
				},
			}
			diags := h.Lint()
			// A set nested value always carries the deprecation
			// warning too (TestLint_PreflightCheck_NestedFieldDeprecation),
			// so this table scopes to the path-like diagnostic — found by
			// message, not by total count.
			var pathLike []Diagnostic
			for _, d := range diags {
				if strings.Contains(d.Message, "looks like a script path") {
					pathLike = append(pathLike, d)
				}
			}
			if tc.want {
				require.Len(t, pathLike, 1)
				assert.Equal(t, "validation_loop.preflight_check", pathLike[0].Field)
				// Error even for paths that could execute on the host
				// (e.g. /usr/local/bin/preflight.rb): a host-specific
				// absolute path is undeclared host state (ADR 0128 Decision 2).
				assert.Equal(t, SeverityError, pathLike[0].Severity)
			} else {
				assert.Empty(t, pathLike)
			}
			// Unset values (empty, whitespace-only) stay lint-clean: by
			// the lint TrimSpace emptiness convention neither the
			// path-like guard nor the deprecation fires.
			if strings.TrimSpace(tc.cmd) == "" {
				assert.Empty(t, diags)
			}
		})
	}
}

// TestFieldTypePathUnshaped is the predicate table for the field-type rule
// (ADR 0127 Decision 3, #8723): a value in a path-typed field is a
// violation when it contains whitespace, quotes, a shell control
// character, a backtick, or command substitution — any of which makes it
// impossible to be a usable single-token path. It is the dual of
// preflightPathLike: conforming values (single-token paths, ${VAR}
// references, #sha256-pinned URLs, provider identifiers, ~-relative
// paths) contain none of the flag characters, so they need no special
// cases. Empty and whitespace-only values are skipped (unset ≈ inherit).
func TestFieldTypePathUnshaped(t *testing.T) {
	cases := []struct {
		name        string
		value       string
		allowSpaces bool
		want        bool
	}{
		{name: "command with shell operator", value: "npm ci && npm test", want: true},
		{name: "interpreter invocation", value: "sh scripts/push.sh", want: true},
		{name: "python inline", value: "python3 -c 'import x'", want: true},
		{name: "semicolon", value: "a;b", want: true},
		{name: "pipe", value: "a|b", want: true},
		{name: "redirect out", value: "a>b", want: true},
		{name: "redirect in", value: "a<b", want: true},
		{name: "background", value: "a&b", want: true},
		{name: "backtick-wrapped command", value: "`cmd`", want: true},
		{name: "command substitution", value: "$(cmd)", want: true},
		{name: "interior space", value: "a b", want: true},
		{name: "interior tab", value: "a\tb", want: true},
		{name: "interior newline", value: "a\nb", want: true},
		{name: "double quote", value: `say "hi"`, want: true},
		{name: "relative script", value: "scripts/a.sh", want: false},
		{name: "dot-relative script", value: "./scripts/a.sh", want: false},
		{name: "absolute path", value: "/usr/local/bin/tool", want: false},
		{name: "var expansion in path", value: "${FULLSEND_DIR}/scripts/x.sh", want: false},
		{name: "bare var reference", value: "${RUNNER_SECRET_FILE}", want: false},
		{name: "pinned URL", value: "https://github.com/o/r/tree/main/s#sha256=abc", want: false},
		{name: "provider identifier", value: "provider-name", want: false},
		{name: "home-relative path", value: "~/.config/gcloud/creds.json", want: false},
		{name: "empty", value: "", want: false},
		{name: "whitespace only", value: "   ", want: false},
		{name: "padded command", value: "  npm ci && npm test  ", want: true},
		{name: "padded single token", value: " script.sh ", want: false},
		// #10177: pinned URLs may carry query strings with & and ;.
		{name: "pinned URL with query string", value: "https://example.com/p.yaml?ref=main&raw=1#sha256=abc", want: false},
		{name: "URL with semicolon param", value: "https://example.com/p.yaml;v=1", want: false},
		{name: "URL followed by a command", value: "https://example.com/p.sh && rm -rf /", want: true},
		{name: "URL with command substitution", value: "https://example.com/$(id)", want: true},
		{name: "non-https URL keeps operator check", value: "http://example.com/p?a=1&b=2", want: true},
		// #10177: host_files paths may contain spaces.
		{name: "spaced host path", value: "host files/notes.txt", allowSpaces: true, want: false},
		{name: "spaced host path, strict field", value: "host files/notes.txt", want: true},
		{name: "host path with shell operator", value: "a.txt && cat b", allowSpaces: true, want: true},
		{name: "host path with quote", value: "it's.txt", allowSpaces: true, want: true},
		{name: "host path with substitution", value: "$(id)/x", allowSpaces: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fieldTypePathUnshaped(tc.value, tc.allowSpaces), "value %q", tc.value)
		})
	}
}

// TestLint_FieldTypeViolation covers the forward direction of the declared
// field-type contract: a command inlined where a path belongs is one
// error-level lint diagnostic, not a run-time stat failure whose message
// suggests the wrong remedy.
func TestLint_FieldTypeViolation(t *testing.T) {
	h := &Harness{
		Agent:     "agents/test.md",
		Role:      "test",
		PreScript: "npm ci && npm test",
	}

	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityError, diags[0].Severity)
	// The literal is pinned here because the code is the stable JSON
	// output contract, identified by the rule rather than the message.
	assert.Equal(t, "field-type-violation", diags[0].Code)
	assert.Equal(t, "pre_script", diags[0].Field)
	// Pinned substrings: additive message rewording lands without test
	// churn, replacements update every pinned assertion in the same change.
	assert.Contains(t, diags[0].Message, "not a path")
	assert.Contains(t, diags[0].Message, "never executed as a command")
	assert.Contains(t, diags[0].Message, "script file")
	// The value is %q-quoted so harness-controlled text cannot inject
	// control characters into diagnostic output.
	assert.Contains(t, diags[0].Message, `"npm ci && npm test"`)
}

// TestLint_FieldTypeViolation_EveryTopLevelField sets a command-shaped
// value in every covered top-level path-typed field on one harness and
// asserts one finding per field with the exact field label, in the
// walker's deterministic order (struct-field order, slice indices,
// sorted override keys).
func TestLint_FieldTypeViolation_EveryTopLevelField(t *testing.T) {
	h := &Harness{
		PreScript:  "npm ci && npm test",
		PostScript: "sh scripts/push.sh",
		AgentInput: "python3 -c 'import x'",
		Doc:        "cat docs/README.md",
		Agent:      "cat agents/test.md",
		Policy:     "cat policy.yaml",
		Skills: []SkillEntry{{
			Source: "git clone skills.git",
			Overrides: map[string]*string{
				"sub-agents/security.md": strPtr("cat overrides/security.md"),
			},
		}},
		Plugins:   []PluginSpec{{Path: "cp -r plugins/pi"}},
		OpenShell: &OpenShellConfig{Profiles: []string{"echo profile"}},
		Providers: []string{"echo provider"},
		HostFiles: []HostFile{
			{Src: "cat secrets.env | tee out.env", Dest: "/sandbox/x; rm -rf /"},
		},
		APIServers: []APIServer{
			{Name: "api", Script: "node server.js &"},
		},
		ValidationLoop: &ValidationLoop{
			Script: "npm run validate",
			Schema: "cat schema.json",
		},
	}

	want := []string{
		"pre_script",
		"post_script",
		"agent_input",
		"doc",
		"agent",
		"policy",
		"skills[0].source",
		`skills[0].overrides["sub-agents/security.md"]`,
		"plugins[0].path",
		"openshell.profiles[0]",
		"providers[0]",
		"host_files[0].src",
		"host_files[0].dest",
		"api_servers[0].script",
		"validation_loop.script",
		"validation_loop.schema",
	}

	diags := h.Lint()
	require.Len(t, diags, len(want), "one finding per covered field, nothing else")
	var fields []string
	for _, d := range diags {
		assert.Equal(t, SeverityError, d.Severity, "field %q", d.Field)
		assert.Equal(t, CodeFieldTypeViolation, d.Code, "field %q", d.Field)
		fields = append(fields, d.Field)
	}
	assert.Equal(t, want, fields)
}

// TestLint_FieldTypeConformingHarnessNoFindings is the dual of
// TestLint_FieldTypeViolation_EveryTopLevelField: every covered top-level
// path-typed field carries a conforming value — single-token paths, a
// ${VAR} host_files src, a spaced host_files path, a #sha256-pinned URL
// skill source, a pinned policy URL with a query string, and a bare
// provider identifier — and the harness produces no findings at all
// (#8723's conforming-harness criterion; #10177 for the spaced path and
// query-string URL). This test is the rule's false-positive budget:
// anything it reports is a predicate bug, not an authoring mistake.
func TestLint_FieldTypeConformingHarnessNoFindings(t *testing.T) {
	h := &Harness{
		Agent:      "agents/test.md",
		Role:       "test",
		PreScript:  "scripts/setup.sh",
		PostScript: "scripts/teardown.sh",
		AgentInput: "inputs/context.md",
		Doc:        "docs/runbook.md",
		Policy:     "https://example.com/policy.yaml?ref=main&raw=1#sha256=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Skills: []SkillEntry{{
			Source: "https://github.com/org/skills/tree/abc/rust#sha256=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Overrides: map[string]*string{
				"sub-agents/security.md": strPtr(".fullsend/overrides/security.md"),
			},
		}},
		Plugins:   []PluginSpec{{Path: "plugins/pi"}},
		OpenShell: &OpenShellConfig{Profiles: []string{"profiles/default.sh"}},
		Providers: []string{"gcp-vertex"},
		HostFiles: []HostFile{
			{Src: "${FULLSEND_DIR}/env/review.env", Dest: "/sandbox/workspace/.env.d/review.env"},
			{Src: "host files/notes.txt", Dest: "/sandbox/workspace/my notes.txt"},
		},
		APIServers:     []APIServer{{Name: "api", Script: "scripts/server.js"}},
		ValidationLoop: &ValidationLoop{Script: "scripts/validate.sh", Schema: "schemas/result.json"},
	}

	assert.Empty(t, h.Lint())
}

// fieldTypeViolationFields returns the Field of every field-type violation
// diagnostic, in order.
func fieldTypeViolationFields(diags []Diagnostic) []string {
	var fields []string
	for _, d := range diags {
		if d.Code == CodeFieldTypeViolation {
			fields = append(fields, d.Field)
		}
	}
	return fields
}

// TestLint_FieldTypeViolation_ExcludedFields pins design D2's deliberate
// exclusions. Scalar and env-map values (env.runner, api_servers[].env,
// plugins[].env, plugins[].pi.args) are declared scalars, never
// interpreted as paths — env values legitimately hold commands (BUILD:
// "npm ci && npm test"), so flagging them would be a false-positive
// generator — and validation_loop.preflight_check is an inline-command
// field where a command value is conforming (the #7600 preflight heuristic
// owns the opposite mistake, a path where a command belongs). Every value
// below would be flagged in a path-typed field; here each must yield no
// diagnostic with Code == CodeFieldTypeViolation.
func TestLint_FieldTypeViolation_ExcludedFields(t *testing.T) {
	cases := []struct {
		name    string
		harness *Harness
	}{
		{
			name: "env.runner",
			harness: &Harness{
				Agent: "agents/test.md",
				Role:  "test",
				Env:   &EnvConfig{Runner: map[string]string{"BUILD": "npm ci && npm test"}},
			},
		},
		{
			name: "api_servers[].env",
			harness: &Harness{
				Agent: "agents/test.md",
				Role:  "test",
				APIServers: []APIServer{{
					Name:   "api",
					Script: "scripts/server.js",
					Env:    map[string]string{"BOOT": "node server.js &"},
				}},
			},
		},
		{
			name: "plugins[].env",
			harness: &Harness{
				Agent: "agents/test.md",
				Role:  "test",
				Plugins: []PluginSpec{{
					Path: "plugins/pi",
					Env:  map[string]string{"HOOK": "gofmt -w . && git add -u"},
				}},
			},
		},
		{
			name: "plugins[].pi.args",
			harness: &Harness{
				Agent: "agents/test.md",
				Role:  "test",
				Plugins: []PluginSpec{{
					Path: "plugins/pi",
					Pi:   &PiPluginOptions{Args: []string{"--fff-mode", "value with spaces"}},
				}},
			},
		},
		{
			name: "validation_loop.preflight_check",
			harness: &Harness{
				Agent: "agents/test.md",
				Role:  "test",
				ValidationLoop: &ValidationLoop{
					Script:         "scripts/validate.sh",
					PreflightCheck: "python3 -c 'import jsonschema'",
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Empty(t, fieldTypeViolationFields(tc.harness.Lint()),
				"excluded value must not be flagged as a field-type violation")
		})
	}
}

// TestLint_FieldTypeViolationsConsumedSections covers the forge blocks and
// overlays that ResolveForge/ResolveOverlays consume before Lint() runs
// (#8723, design D5): the capture snapshot reports each violation once, at
// its declared position, mirroring TestLint_GithubIssueURLConsumedSections
// (#8742). Without the capture, a merged forge value would be reported at
// the merged top-level field — or missed entirely for non-matching entries,
// since fullsend lint resolves overlays against an empty event map.
func TestLint_FieldTypeViolationsConsumedSections(t *testing.T) {
	t.Run("matching forge block reported once at its declared position", func(t *testing.T) {
		path := writeTestHarness(t, t.TempDir(), "h.yaml", `
agent: agents/test.md
role: test
forge:
  github:
    pre_script: "npm ci && npm test"
`)
		h, err := LoadWithOpts(path, LoadOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		require.Nil(t, h.Forge, "forge consumed by the loader")
		// The merged top-level field now carries the command-shaped value.
		// The finding must still land at the declared forge position — the
		// capture snapshot replaces the post-merge scan — never duplicated
		// on the merged pre_script.
		assert.Equal(t, "npm ci && npm test", h.PreScript, "forge pre_script merged into the top-level field")
		assert.Equal(t, []string{"forge[github].pre_script"}, fieldTypeViolationFields(h.Lint()))
	})

	t.Run("non-matching overlay still reported", func(t *testing.T) {
		path := writeTestHarness(t, t.TempDir(), "h.yaml", `
agent: agents/test.md
role: test
overlays:
  - when: runtime.forge == "gitlab"
    pre_script: "npm ci && npm test"
`)
		h, err := LoadWithOpts(path, LoadOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		require.Nil(t, h.Overlays, "overlays consumed by the loader")
		assert.Empty(t, h.PreScript, "overlay must not have matched")
		assert.Equal(t, []string{"overlays[0].pre_script"}, fieldTypeViolationFields(h.Lint()))
	})

	t.Run("unresolved forge blocks are scanned", func(t *testing.T) {
		// A harness built in memory never resolves its forge blocks, so
		// nothing was captured and lintFieldTypes falls back to the
		// current-state scan: Lint() reports exactly its findings, at the
		// blocks' declared positions (sorted forge keys).
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			Forge: map[string]*ForgeConfig{
				"github": {PreScript: "npm ci && npm test"},
				"gitlab": {PostScript: "sh scripts/push.sh"},
			},
		}
		scanned := fieldTypeViolationFields(h.scanFieldTypeViolations())
		require.Equal(t, []string{
			"forge[github].pre_script",
			"forge[gitlab].post_script",
		}, scanned)
		assert.Equal(t, scanned, fieldTypeViolationFields(h.Lint()))
	})
}

// A bare path-like top-level preflight_check value fails at lint time
// (ADR 0128 Decision 2): the author probably expected pre_script-style
// fetch/resolution, but the check runs verbatim as `sh -c` on the host
// and is never fetched, so the value would only work by
// accident of the runner's working directory. The diagnostic mirrors the
// nested field's guard (lintPreflightCheckCommand) — SeverityError,
// Field "preflight_check", the shared message shape — while
// `fullsend lock`/`run` stay non-fatal (print and continue).
func TestLint_PreflightCheck_TopLevelLooksLikeScriptPath(t *testing.T) {
	h := &Harness{
		Agent:          "agents/test.md",
		Role:           "test",
		PreflightCheck: "scripts/common-preflight.sh",
	}

	diags := h.Lint()
	require.Len(t, diags, 1)
	assert.Equal(t, SeverityError, diags[0].Severity)
	assert.Equal(t, "preflight_check", diags[0].Field)
	// The guard's message shape: the value looks like
	// a script path; the check runs verbatim as `sh -c` and is never
	// fetched — use pre_script for a fetched script or inline the command.
	assert.Contains(t, diags[0].Message, "looks like a script path")
	assert.Contains(t, diags[0].Message, "sh -c")
	assert.Contains(t, diags[0].Message, "never fetched")
	assert.Contains(t, diags[0].Message, "pre_script")
	assert.Contains(t, diags[0].Message, "inline the command")
	assert.Contains(t, diags[0].Message, "scripts/common-preflight.sh")
}

// A literal inline command is the intended authoring pattern (ADR 0128,
// agents#1418) and must stay lint-clean: the path-like heuristic may not
// fire on a command with arguments or quoting.
func TestLint_PreflightCheck_TopLevelLiteralCommand(t *testing.T) {
	h := &Harness{
		Agent:          "agents/test.md",
		Role:           "test",
		PreflightCheck: `python3 -c "import jsonschema"`,
	}

	assert.Empty(t, h.Lint())
}

// A whitespace-only value is unset by the lint emptiness convention —
// strings.TrimSpace, matching the nested guard — and must stay lint-clean
// (docs/contributing/harness-fields.md: absent, empty, or whitespace-only
// is treated as unset).
func TestLint_PreflightCheck_TopLevelWhitespaceOnly(t *testing.T) {
	h := &Harness{
		Agent:          "agents/test.md",
		Role:           "test",
		PreflightCheck: "   ",
	}

	assert.Empty(t, h.Lint())
}

// A harness that sets the nested validation_loop.preflight_check gets a
// non-fatal migration signal naming its replacement (ADR 0129
// Decision 3): the top-level preflight_check is usable once this feature
// ships, so every nested use is deprecated (removal
// stays behind a separately decided version gate, ADR 0127). The
// diagnostic mirrors this file's deprecation house style (runner_env,
// forge) — SeverityWarning, Field "validation_loop.preflight_check", and
// exactly this message:
//
//	validation_loop.preflight_check is deprecated; use the top-level
//	preflight_check instead and keep the nested check in place until
//	every pinned consumer runs a CLI that executes the top-level field
//	(see ADR 0129)
//
// The negative subtests pin the concern's scope: a migrated harness
// (top-level only — a literal command, so the path-like guard stays
// quiet), a harness with neither field, and a whitespace-only nested
// value, which is unset by the lint TrimSpace emptiness convention the
// path-like guards use.
func TestLint_PreflightCheck_NestedFieldDeprecation(t *testing.T) {
	// noDeprecation asserts the concern-scoped negative: no diagnostic on
	// the nested field for this harness.
	noDeprecation := func(t *testing.T, h *Harness) {
		t.Helper()
		for _, d := range h.Lint() {
			assert.NotEqual(t, "validation_loop.preflight_check", d.Field,
				"should not have nested-field deprecation warning")
		}
	}

	t.Run("set nested field emits deprecation warning", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			ValidationLoop: &ValidationLoop{
				Script:         "scripts/validate.sh",
				PreflightCheck: `python3 -c "import jsonschema"`,
			},
		}

		diags := h.Lint()
		require.Len(t, diags, 1)
		assert.Equal(t, SeverityWarning, diags[0].Severity)
		assert.Equal(t, "validation_loop.preflight_check", diags[0].Field)
		assert.Equal(t, CodePreflightCheckNestedDeprecated, diags[0].Code)
		// The message names the replacement:
		// "deprecated" plus the top-level preflight_check field.
		assert.Contains(t, diags[0].Message, "deprecated")
		assert.Contains(t, diags[0].Message, "top-level preflight_check")
		// The retention clause keeps the migration window explicit
		// (ADR 0129 Decision 5).
		assert.Contains(t, diags[0].Message, "keep the nested check in place")
	})

	t.Run("top-level only emits no deprecation", func(t *testing.T) {
		h := &Harness{
			Agent:          "agents/test.md",
			Role:           "test",
			PreflightCheck: `python3 -c "import jsonschema"`,
		}
		noDeprecation(t, h)
	})

	t.Run("neither field emits nothing for this concern", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
		}
		noDeprecation(t, h)
	})

	t.Run("whitespace-only nested value is unset", func(t *testing.T) {
		h := &Harness{
			Agent: "agents/test.md",
			Role:  "test",
			ValidationLoop: &ValidationLoop{
				Script:         "scripts/validate.sh",
				PreflightCheck: "   ",
			},
		}
		noDeprecation(t, h)
	})
}

func TestDiagnostic_String(t *testing.T) {
	t.Run("warning", func(t *testing.T) {
		d := Diagnostic{Severity: SeverityWarning, Field: "role", Message: "msg"}
		assert.Equal(t, "warning: role: msg", d.String())
	})

	t.Run("error", func(t *testing.T) {
		d := Diagnostic{Severity: SeverityError, Field: "role", Message: "msg"}
		assert.Equal(t, "error: role: msg", d.String())
	})

	t.Run("unknown severity", func(t *testing.T) {
		d := Diagnostic{Severity: DiagnosticSeverity(99), Field: "x", Message: "msg"}
		assert.Equal(t, "DiagnosticSeverity(99): x: msg", d.String())
	})

	t.Run("omits code", func(t *testing.T) {
		d := Diagnostic{
			Code:     CodeForgeDeprecated,
			Severity: SeverityWarning,
			Field:    "forge",
			Message:  "forge is deprecated; use overlays",
		}
		got := d.String()
		assert.Equal(t, "warning: forge: forge is deprecated; use overlays", got)
		assert.NotContains(t, got, CodeForgeDeprecated)
	})
}

func TestLint_GithubIssueURLDeprecated(t *testing.T) {
	t.Run("runner_env", func(t *testing.T) {
		h := &Harness{
			RunnerEnv: map[string]string{
				"GITHUB_ISSUE_URL": "https://example.com/issue/1",
			},
		}
		diags := h.Lint()
		var found bool
		for _, d := range diags {
			if d.Field == "runner_env" && strings.Contains(d.Message, "GITHUB_ISSUE_URL is deprecated") {
				found = true
				assert.Equal(t, SeverityWarning, d.Severity)
				assert.Equal(t, CodeGithubIssueURLDeprecated, d.Code)
				assert.Contains(t, d.Message, "FULLSEND_WORK_ITEM_URL")
			}
		}
		assert.True(t, found, "expected GITHUB_ISSUE_URL deprecation diagnostic in runner_env")
	})

	t.Run("env.runner and env.sandbox", func(t *testing.T) {
		h := &Harness{
			Env: &EnvConfig{
				Runner: map[string]string{
					"GITHUB_ISSUE_URL": "${GITHUB_ISSUE_URL}",
				},
				Sandbox: map[string]string{
					"GITHUB_ISSUE_URL": "${GITHUB_ISSUE_URL}",
				},
			},
		}
		diags := h.Lint()
		var foundRunner, foundSandbox bool
		for _, d := range diags {
			if d.Field == "env.runner" && strings.Contains(d.Message, "GITHUB_ISSUE_URL is deprecated") {
				foundRunner = true
				assert.Equal(t, SeverityWarning, d.Severity)
			}
			if d.Field == "env.sandbox" && strings.Contains(d.Message, "GITHUB_ISSUE_URL is deprecated") {
				foundSandbox = true
				assert.Equal(t, SeverityWarning, d.Severity)
			}
		}
		assert.True(t, foundRunner, "expected GITHUB_ISSUE_URL deprecation diagnostic in env.runner")
		assert.True(t, foundSandbox, "expected GITHUB_ISSUE_URL deprecation diagnostic in env.sandbox")
	})

	t.Run("value expansion forms", func(t *testing.T) {
		h := &Harness{
			Env: &EnvConfig{
				Runner: map[string]string{
					"ISSUE":        "$GITHUB_ISSUE_URL",
					"ISSUE_BRACED": "${GITHUB_ISSUE_URL}",
				},
			},
		}
		diags := h.Lint()
		var foundBare, foundBraced bool
		for _, d := range diags {
			if d.Field != "env.runner" || !strings.Contains(d.Message, "GITHUB_ISSUE_URL is deprecated") {
				continue
			}
			if strings.Contains(d.Message, `(entry "ISSUE")`) {
				foundBare = true
			}
			if strings.Contains(d.Message, `(entry "ISSUE_BRACED")`) {
				foundBraced = true
			}
		}
		assert.True(t, foundBare, "expected diagnostic for $GITHUB_ISSUE_URL value")
		assert.True(t, foundBraced, "expected diagnostic for ${GITHUB_ISSUE_URL} value")
	})

	t.Run("literal substring is not a reference", func(t *testing.T) {
		h := &Harness{
			Env: &EnvConfig{
				Runner: map[string]string{
					"DOCS":  "see GITHUB_ISSUE_URL in the migration guide",
					"OTHER": "$GITHUB_ISSUE_URLS", // longer name: a different variable
				},
			},
			HostFiles: []HostFile{{Src: "docs/GITHUB_ISSUE_URL.txt", Dest: "/sandbox/x.txt"}},
		}
		assert.Empty(t, h.Lint())
	})

	t.Run("host_files src", func(t *testing.T) {
		h := &Harness{
			HostFiles: []HostFile{{Src: "${GITHUB_ISSUE_URL}/report.txt", Dest: "/sandbox/report.txt"}},
		}
		diags := h.Lint()
		require.Len(t, diags, 1)
		assert.Equal(t, "host_files[0].src", diags[0].Field)
		assert.Contains(t, diags[0].Message, "GITHUB_ISSUE_URL is deprecated")
	})

	t.Run("forge", func(t *testing.T) {
		h := &Harness{
			Forge: map[string]*ForgeConfig{
				"github": {
					Env: &EnvConfig{
						Runner: map[string]string{"GITHUB_ISSUE_URL": "x"},
					},
				},
			},
		}
		diags := h.Lint()
		var foundForge bool
		for _, d := range diags {
			if d.Field == "forge[github].env.runner" && strings.Contains(d.Message, "GITHUB_ISSUE_URL is deprecated") {
				foundForge = true
			}
		}
		assert.True(t, foundForge, "expected GITHUB_ISSUE_URL deprecation diagnostic in forge")
	})
}

// issueURLFields returns the Field of every GITHUB_ISSUE_URL deprecation
// diagnostic, in order.
func issueURLFields(diags []Diagnostic) []string {
	var fields []string
	for _, d := range diags {
		if strings.Contains(d.Message, "GITHUB_ISSUE_URL is deprecated") {
			fields = append(fields, d.Field)
		}
	}
	return fields
}

// TestLint_GithubIssueURLConsumedSections covers forge variants and overlays
// that ResolveForge/ResolveOverlays consume before Lint() runs (#8742).
func TestLint_GithubIssueURLConsumedSections(t *testing.T) {
	t.Run("unresolved overlays are scanned", func(t *testing.T) {
		h := &Harness{
			Overlays: []OverlayEntry{
				{When: "true", ForgeConfig: ForgeConfig{
					Env: &EnvConfig{Runner: map[string]string{"GITHUB_ISSUE_URL": "x"}},
				}},
				{When: "false", ForgeConfig: ForgeConfig{
					RunnerEnv: map[string]string{"ISSUE": "$GITHUB_ISSUE_URL"},
					HostFiles: []HostFile{{Src: "${GITHUB_ISSUE_URL}/r.txt", Dest: "/sandbox/r.txt"}},
				}},
			},
		}
		assert.Equal(t, []string{
			"overlays[0].env.runner",
			"overlays[1].runner_env",
			"overlays[1].host_files[0].src",
		}, issueURLFields(h.Lint()))
	})

	t.Run("non-matching overlay", func(t *testing.T) {
		path := writeTestHarness(t, t.TempDir(), "h.yaml", `
agent: agents/test.md
role: test
overlays:
  - when: runtime.forge == "gitlab"
    env:
      runner:
        ISSUE: ${GITHUB_ISSUE_URL}
`)
		h, err := LoadWithOpts(path, LoadOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		require.Nil(t, h.Overlays, "overlays consumed by the loader")
		assert.Nil(t, h.Env, "overlay must not have matched")
		assert.Equal(t, []string{"overlays[0].env.runner"}, issueURLFields(h.Lint()))
	})

	t.Run("matching overlay reported once at its position", func(t *testing.T) {
		path := writeTestHarness(t, t.TempDir(), "h.yaml", `
agent: agents/test.md
role: test
overlays:
  - when: runtime.forge == "github"
    host_files:
      - src: ${GITHUB_ISSUE_URL}/report.txt
        dest: /sandbox/report.txt
`)
		h, err := LoadWithOpts(path, LoadOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		require.Len(t, h.HostFiles, 1, "overlay must have matched")
		assert.Equal(t, []string{"overlays[0].host_files[0].src"}, issueURLFields(h.Lint()))
	})

	t.Run("active platform reports every forge variant", func(t *testing.T) {
		path := writeTestHarness(t, t.TempDir(), "h.yaml", `
agent: agents/test.md
role: test
env:
  runner:
    TOP: ${GITHUB_ISSUE_URL}
forge:
  github:
    env:
      runner:
        GH: ${GITHUB_ISSUE_URL}
  gitlab:
    host_files:
      - src: ${GITHUB_ISSUE_URL}/x.txt
        dest: /sandbox/x.txt
`)
		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		require.Nil(t, h.Forge, "forge consumed by the loader")
		assert.Equal(t, []string{
			"env.runner",
			"forge[github].env.runner",
			"forge[gitlab].host_files[0].src",
		}, issueURLFields(h.Lint()))
	})

	t.Run("base and child overlays keep their own indices", func(t *testing.T) {
		dir := t.TempDir()
		writeTestHarness(t, dir, "grand.yaml", `
agent: agents/test.md
role: test
overlays:
  - when: runtime.forge == "gitlab"
    env:
      sandbox:
        GITHUB_ISSUE_URL: x
`)
		writeTestHarness(t, dir, "base.yaml", `
base: grand.yaml
env:
  runner:
    BASE: ${GITHUB_ISSUE_URL}
overlays:
  - when: runtime.forge == "github"
    env:
      runner:
        OTHER: ok
  - when: runtime.forge == "github"
    env:
      runner:
        BASE_OVERLAY: ${GITHUB_ISSUE_URL}
`)
		path := writeTestHarness(t, dir, "child.yaml", `
base: base.yaml
overlays:
  - when: runtime.forge == "gitlab"
    runner_env:
      CHILD: $GITHUB_ISSUE_URL
`)
		h, _, err := LoadWithBase(context.Background(), path, ComposeOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		require.Equal(t, "${GITHUB_ISSUE_URL}", h.Env.Runner["BASE_OVERLAY"], "base overlay must have matched")
		assert.Equal(t, []string{
			"overlays[0].runner_env",
			"base.env.runner",
			"base.overlays[1].env.runner",
			"base.base.overlays[0].env.sandbox",
		}, issueURLFields(h.Lint()))
	})

	t.Run("no references", func(t *testing.T) {
		path := writeTestHarness(t, t.TempDir(), "h.yaml", `
agent: agents/test.md
role: test
overlays:
  - when: runtime.forge == "github"
    env:
      runner:
        ISSUE: ${FULLSEND_WORK_ITEM_URL}
`)
		h, err := LoadWithOpts(path, LoadOpts{ForgePlatform: "github"})
		require.NoError(t, err)
		assert.Empty(t, issueURLFields(h.Lint()))
	})

	t.Run("captured diagnostics are not aliased", func(t *testing.T) {
		h := &Harness{Env: &EnvConfig{Runner: map[string]string{"GITHUB_ISSUE_URL": "x"}}}
		require.NoError(t, h.ResolveOverlays(nil, "", nil))
		h.Env.Runner = nil // later mutation must not change the snapshot
		first := h.Lint()
		require.Len(t, first, 1)
		first[0].Field = "mutated"
		assert.Equal(t, []string{"env.runner"}, issueURLFields(h.Lint()))
	})
}

func TestLint_TriggerInvalidHasCode(t *testing.T) {
	h := &Harness{
		Agent:   "agents/test.md",
		Role:    "test",
		Trigger: "this is not cel",
	}
	diags := h.Lint()
	require.NotEmpty(t, diags)
	assert.Equal(t, CodeTriggerInvalid, diags[0].Code)
	assert.Equal(t, "trigger", diags[0].Field)
	assert.Equal(t, SeverityError, diags[0].Severity)
}

func TestLint_MessageChangeDoesNotChangeCode(t *testing.T) {
	only := (&Harness{
		Agent:     "agents/test.md",
		Role:      "test",
		RunnerEnv: map[string]string{"FOO": "bar"},
	}).Lint()
	both := (&Harness{
		Agent:     "agents/test.md",
		Role:      "test",
		RunnerEnv: map[string]string{"FOO": "bar"},
		Env:       &EnvConfig{Runner: map[string]string{"BAZ": "qux"}},
	}).Lint()
	require.Len(t, only, 1)
	require.Len(t, both, 1)
	assert.Equal(t, CodeRunnerEnvDeprecated, only[0].Code)
	assert.Equal(t, only[0].Code, both[0].Code)
	assert.NotEqual(t, only[0].Message, both[0].Message)
}

func TestDiagnosticCodeConstantsMatchPattern(t *testing.T) {
	re := regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	codes := []string{
		CodeRunnerEnvDeprecated,
		CodeSandboxHostFilesCollision,
		CodeAllowedRemoteImplicitFetch,
		CodeForgeDeprecated,
		CodeTriggerInvalid,
		CodePreflightCheckPath,
		CodePreflightCheckNestedDeprecated,
		CodeGithubIssueURLDeprecated,
		CodeBlockDropsRuntimeFetch,
		CodeBlockDropsCIVariableCred,
		CodeBlockTriggerIgnored,
		CodeFieldTypeViolation,
		CodeMaxCostUSDWithoutRetries,
	}
	seen := map[string]struct{}{}
	for _, c := range codes {
		assert.True(t, re.MatchString(c), c)
		_, dup := seen[c]
		assert.False(t, dup, "duplicate code %q", c)
		seen[c] = struct{}{}
	}
}

func TestLint_AllRuleDiagnosticsHaveNonEmptyCodes(t *testing.T) {
	h := &Harness{
		Agent:                  "agents/test.md",
		Role:                   "test",
		PreScript:              "npm ci && npm test",
		RunnerEnv:              map[string]string{"FOO": "bar", "GITHUB_ISSUE_URL": "x"},
		AllowedRemoteResources: []string{"https://github.com/org/"},
		Trigger:                "this is not cel",
		PreflightCheck:         "scripts/top-preflight.sh",
		ValidationLoop: &ValidationLoop{
			Script:         "scripts/validate.sh",
			PreflightCheck: "scripts/common-preflight.sh",
		},
		hadForgeBeforeResolve: true,
		Env:                   &EnvConfig{Sandbox: map[string]string{"GH_TOKEN": "t"}},
		HostFiles: []HostFile{
			{Src: "env/review.env", Dest: "/sandbox/workspace/.env.d/review.env", Expand: true},
		},
	}
	diags := h.Lint()
	require.NotEmpty(t, diags)
	re := regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	var foundFieldType bool
	for _, d := range diags {
		assert.NotEmpty(t, d.Code, "field %q", d.Field)
		assert.True(t, re.MatchString(d.Code), "field %q code %q", d.Field, d.Code)
		if d.Code == CodeFieldTypeViolation {
			foundFieldType = true
		}
	}
	// The field-type rule must actually fire in this harness; without this
	// check the loop above would pass vacuously if the pre_script trigger
	// stopped producing a diagnostic.
	assert.True(t, foundFieldType, "expected a %s diagnostic among the lint findings", CodeFieldTypeViolation)
}
