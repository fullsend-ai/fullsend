package harness

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// DiagnosticSeverity indicates whether a diagnostic is a warning or an error.
type DiagnosticSeverity int

const (
	SeverityWarning DiagnosticSeverity = iota
	SeverityError
)

// String returns a human-readable description of the diagnostic severity.
func (s DiagnosticSeverity) String() string {
	switch s {
	case SeverityWarning:
		return "warning"
	case SeverityError:
		return "error"
	default:
		return fmt.Sprintf("DiagnosticSeverity(%d)", int(s))
	}
}

// preflightPathLike matches a bare script path — an optional leading
// "."/"/" then path characters, ending in a script extension — with no
// spaces, quotes, or shell operators. preflight_check is passed verbatim
// to `sh -c` on the host and, unlike pre_script/post_script, is never
// resolved through the fetch/cache pipeline (#7600). Referenced files are
// not delivered (Harness Resource Distribution Contract), so a bare
// path-shaped value cannot resolve in a fresh consumer checkout: the
// mistake is relying on undeclared host state, not a style preference.
// The interpreter form (`sh path.sh`) does not match and
// remains the intentional escape hatch.
var preflightPathLike = regexp.MustCompile(`^[./]?[\w./-]+\.(sh|py|rb|js)$`)

// issueURLRef matches an actual GITHUB_ISSUE_URL reference in a value:
// either expansion form os.Expand recognizes. A bare $name extends to
// the longest identifier, so $GITHUB_ISSUE_URLS is a different variable,
// and a literal substring ("see GITHUB_ISSUE_URL") is not a reference.
var issueURLRef = regexp.MustCompile(`\$\{GITHUB_ISSUE_URL\}|\$GITHUB_ISSUE_URL([^A-Za-z0-9_]|$)`)

// DeprecatedIssueURLWarning is emitted for env entries and host_files
// sources that reference GITHUB_ISSUE_URL (#6610). The caveat covers the
// reusable prioritize workflow, which does not yet export
// FULLSEND_WORK_ITEM_URL.
const DeprecatedIssueURLWarning = "GITHUB_ISSUE_URL is deprecated; use FULLSEND_WORK_ITEM_URL instead (see #6610); " +
	"keep GITHUB_ISSUE_URL for harnesses run by the reusable prioritize workflow, which does not export FULLSEND_WORK_ITEM_URL yet"

// Stable diagnostic codes for JSON lint output. They identify the rule,
// not the current message wording. Keep them lowercase kebab-case.
const (
	CodeRunnerEnvDeprecated            = "runner-env-deprecated"
	CodeSandboxHostFilesCollision      = "sandbox-host-files-collision"
	CodeAllowedRemoteImplicitFetch     = "allowed-remote-implicit-fetch"
	CodeForgeDeprecated                = "forge-deprecated"
	CodeTriggerInvalid                 = "trigger-invalid"
	CodePreflightCheckPath             = "preflight-check-path"
	CodePreflightCheckNestedDeprecated = "preflight-check-nested-deprecated"
	CodeGithubIssueURLDeprecated       = "github-issue-url-deprecated"
	CodeBlockDropsRuntimeFetch         = "block-drops-runtime-fetch"
	CodeBlockDropsCIVariableCred       = "block-drops-ci-variable-credential"
	CodeBlockTriggerIgnored            = "block-trigger-ignored"
	CodeFieldTypeViolation             = "field-type-violation"
	CodeMaxCostUSDWithoutRetries       = "max-cost-usd-without-retries"
)

// Diagnostic represents a non-fatal issue found by Lint.
type Diagnostic struct {
	// Code identifies the lint rule independently of Message. Empty on
	// diagnostics constructed only for text-format unit tests.
	Code     string
	Severity DiagnosticSeverity
	Field    string
	Message  string
}

func (d Diagnostic) String() string {
	return fmt.Sprintf("%s: %s: %s", d.Severity, d.Field, d.Message)
}

// Lint returns non-fatal diagnostics for the harness. Call only after a
// successful Validate — Lint does not re-check structural validity, and its
// results are meaningless on an invalid harness.
// Returns nil when no diagnostics are found.
func (h *Harness) Lint() []Diagnostic {
	var diags []Diagnostic

	if len(h.blockDroppedFetch) > 0 {
		diags = append(diags, Diagnostic{
			Code:     CodeBlockDropsRuntimeFetch,
			Severity: SeverityWarning,
			Field:    "harness",
			Message:  fmt.Sprintf("the agents entry's harness: block leaves out %s, set by a layer below it: like a base: child, a block does not inherit the runtime fetch fields (ADR 0158); set them in the block to keep them (in the config.yaml block when config.base.yaml has one too), or set allow_runtime_fetch: false to drop them on purpose", strings.Join(h.blockDroppedFetch, ", ")),
		})
	}

	if h.blockDroppedCIVariableCredential {
		diags = append(diags, Diagnostic{
			Code:     CodeBlockDropsCIVariableCred,
			Severity: SeverityWarning,
			Field:    "harness",
			Message:  "the agents entry's harness: block leaves out allow_ci_variable_credential, set by a layer below it: like a base: child, a block does not inherit it; set it in the block to keep it (in the config.yaml block when config.base.yaml has one too), or set it to false there to drop it on purpose",
		})
	}

	if h.blockTriggerIgnored != "" {
		diags = append(diags, Diagnostic{
			Code:     CodeBlockTriggerIgnored,
			Severity: SeverityWarning,
			Field:    "harness.trigger",
			Message:  fmt.Sprintf("agents entry %q: harness.trigger is not evaluated for a built-in agent until built-in agents are routed by CEL alone (ADR 0162, #2902)", h.blockTriggerIgnored),
		})
	}

	if len(h.RunnerEnv) > 0 {
		msg := "runner_env is deprecated; use env.runner instead (see ADR 0055)"
		if h.Env != nil && len(h.Env.Runner) > 0 {
			msg = "runner_env is deprecated and env.runner takes precedence; migrate to env.runner (see ADR 0055)"
		}
		diags = append(diags, Diagnostic{
			Code:     CodeRunnerEnvDeprecated,
			Severity: SeverityWarning,
			Field:    "runner_env",
			Message:  msg,
		})
	}

	// Warn when env.sandbox is present alongside host_files entries that
	// deliver .env files to .env.d/ with expand: true, since env.sandbox
	// takes precedence on key collision (may shadow host_files values).
	if h.Env != nil && len(h.Env.Sandbox) > 0 {
		for _, hf := range h.HostFiles {
			if hf.Expand && strings.Contains(hf.Dest, ".env.d/") {
				diags = append(diags, Diagnostic{
					Code:     CodeSandboxHostFilesCollision,
					Severity: SeverityWarning,
					Field:    "env.sandbox",
					Message:  fmt.Sprintf("env.sandbox coexists with host_files entry %s (dest: %s); env.sandbox values take precedence on key collision", hf.Src, hf.Dest),
				})
				break // one warning is enough
			}
		}
	}

	// allowed_remote_resources used to start the runtime fetch service
	// implicitly; that implicit opt-in is deprecated (#7155). Mirror
	// shouldStartFetchService: URL-dir resources (skills/plugins) or an
	// explicit allow_runtime_fetch start the service for non-deprecated
	// reasons, so only a bare declaration warns.
	if len(h.AllowedRemoteResources) > 0 && !h.AllowRuntimeFetch && !h.HasURLDirResources() {
		diags = append(diags, Diagnostic{
			Code:     CodeAllowedRemoteImplicitFetch,
			Severity: SeverityWarning,
			Field:    "allowed_remote_resources",
			Message:  "allowed_remote_resources is declared without allow_runtime_fetch: true; the runtime fetch service will start for backward compatibility, but this behavior is deprecated — add allow_runtime_fetch: true to the harness to silence this warning",
		})
	}

	// fullsend run checks max_cost_usd only before starting a retry, and
	// runs one iteration unless validation_loop.max_iterations is above 1,
	// so a cap on such a harness can never stop anything.
	if h.MaxCostUSD != nil && *h.MaxCostUSD > 0 && (h.ValidationLoop == nil || h.ValidationLoop.MaxIterations <= 1) {
		diags = append(diags, Diagnostic{
			Code:     CodeMaxCostUSDWithoutRetries,
			Severity: SeverityWarning,
			Field:    "max_cost_usd",
			Message:  "max_cost_usd has no effect: it only stops a validation_loop from starting another iteration, and this harness runs one (set validation_loop.max_iterations above 1, or remove max_cost_usd)",
		})
	}

	if h.hadForgeBeforeResolve {
		diags = append(diags, Diagnostic{
			Code:     CodeForgeDeprecated,
			Severity: SeverityWarning,
			Field:    "forge",
			Message:  "forge is deprecated; use overlays with CEL when expressions instead (see ADR 0088)",
		})
	}

	if strings.TrimSpace(h.Trigger) != "" {
		if err := ValidateTriggerExpression(h.Trigger); err != nil {
			diags = append(diags, Diagnostic{
				Code:     CodeTriggerInvalid,
				Severity: SeverityError,
				Field:    "trigger",
				Message:  err.Error(),
			})
		}
	}

	if d := lintPreflightCheckCommand("preflight_check", h.PreflightCheck); d != nil {
		diags = append(diags, *d)
	}

	// The nested validation_loop.preflight_check is deprecated in favor of
	// the top-level preflight_check (ADR 0129 Decision 3): the top-level
	// field runs before pre_script, sandbox creation, and the validation
	// loop, so it gates everything the nested check gates. The warning
	// ships with this change because the replacement field ships with it;
	// removing the nested field entirely stays behind a separately decided
	// schema-version gate (ADR 0127), so like the runner_env/forge
	// deprecations above this is a non-fatal warning.
	if h.ValidationLoop != nil {
		if strings.TrimSpace(h.ValidationLoop.PreflightCheck) != "" {
			diags = append(diags, Diagnostic{
				Code:     CodePreflightCheckNestedDeprecated,
				Severity: SeverityWarning,
				Field:    "validation_loop.preflight_check",
				Message:  "validation_loop.preflight_check is deprecated; use the top-level preflight_check instead and keep the nested check in place until every pinned consumer runs a CLI that executes the top-level field (see ADR 0129)",
			})
		}
		if d := lintPreflightCheckCommand("validation_loop.preflight_check", h.ValidationLoop.PreflightCheck); d != nil {
			diags = append(diags, *d)
		}
	}

	diags = append(diags, h.lintDeprecatedIssueURL()...)
	diags = append(diags, h.lintFieldTypes()...)

	return diags
}

// PreflightCheckDiagnostic returns the preflight_check path-shape
// diagnostic for value under the given field label, or nil when value is
// not path-shaped. Lint() applies it to the declared value; fullsend run
// also applies it to the ${VAR}-expanded command, which Lint() never sees
// (#8747). Both share this helper so the heuristic and message stay in sync.
func PreflightCheckDiagnostic(field, value string) *Diagnostic {
	return lintPreflightCheckCommand(field, value)
}

// lintPreflightCheckCommand returns an error-level diagnostic when value, a
// preflight_check command, looks like a bare script path — usually meaning
// the author expected pre_script-style fetch/resolution (#7600). Referenced
// files are not delivered (Harness Resource Distribution Contract), so the
// value cannot resolve in a fresh consumer checkout: the mistake is relying
// on undeclared host state, not a style preference (ADR 0128 Decision 2).
// The interpreter form (`sh path.sh`) does not match and
// remains the intentional escape hatch. The field label is interpolated
// into the message so sibling preflight_check fields can reuse the guard
// (#8722). Returns nil for clean values.
func lintPreflightCheckCommand(field, value string) *Diagnostic {
	pc := strings.TrimSpace(value)
	if pc == "" || !preflightPathLike.MatchString(pc) {
		return nil
	}
	return &Diagnostic{
		Code:     CodePreflightCheckPath,
		Severity: SeverityError,
		Field:    field,
		Message:  fmt.Sprintf("value %q looks like a script path; %s runs verbatim as `sh -c` on the host and is never fetched or resolved like pre_script/post_script — if a fetched harness script was intended, use pre_script; otherwise inline the command (e.g. python3 -c 'import jsonschema')", pc, field),
	}
}

// lintDeprecatedIssueURL returns the GITHUB_ISSUE_URL deprecation
// diagnostics for the harness (#6610). Every loader consumes the forge and
// overlay blocks before Lint() runs: matched sections are merged into the
// top-level fields and the rest are dropped. So when the diagnostics were
// captured before that consumption (captureDeprecatedIssueURL), the
// snapshot is returned; it reports every forge variant and overlay —
// matched or not — once, at its declared position (#8742). Otherwise
// (plain Load, or a harness built in memory) the current state is scanned.
func (h *Harness) lintDeprecatedIssueURL() []Diagnostic {
	if h.issueURLDiagsCaptured {
		return append([]Diagnostic(nil), h.issueURLDiags...)
	}
	return h.scanDeprecatedIssueURL()
}

// captureDeprecatedIssueURL records the harness's GITHUB_ISSUE_URL
// diagnostics for Lint() before its forge and overlay blocks are consumed
// (#8742). Call it on the raw harness, before ResolveForge, ResolveOverlays,
// base flattening, or merging a base into it. Only the first call records
// anything: a later call would see already-merged top-level fields and
// report forge or overlay content a second time, at the wrong position.
func (h *Harness) captureDeprecatedIssueURL() {
	if h.issueURLDiagsCaptured {
		return
	}
	h.issueURLDiags = h.scanDeprecatedIssueURL()
	h.issueURLDiagsCaptured = true
}

// scanDeprecatedIssueURL reports env entries and host_files sources that
// reference the deprecated GITHUB_ISSUE_URL variable, either as the entry
// key itself or as a $GITHUB_ISSUE_URL / ${GITHUB_ISSUE_URL} expansion
// in the value (#6610). Checked across the top-level harness and whatever
// forge sections and overlays are still present.
// The offending entry key is quoted in the message so harness-controlled key text cannot inject
// control characters into diagnostic output.
func (h *Harness) scanDeprecatedIssueURL() []Diagnostic {
	var diags []Diagnostic

	checkEnv := func(m map[string]string, field string) {
		for _, k := range deprecatedIssueURLKeys(m) {
			diags = append(diags, Diagnostic{
				Code:     CodeGithubIssueURLDeprecated,
				Severity: SeverityWarning,
				Field:    field,
				Message:  fmt.Sprintf("%s (entry %q)", DeprecatedIssueURLWarning, k),
			})
		}
	}
	checkHostFiles := func(hfs []HostFile, prefix string) {
		for i, hf := range hfs {
			if !issueURLRef.MatchString(hf.Src) {
				continue
			}
			field := fmt.Sprintf("host_files[%d].src", i)
			if prefix != "" {
				field = fmt.Sprintf("%s.host_files[%d].src", prefix, i)
			}
			diags = append(diags, Diagnostic{
				Code:     CodeGithubIssueURLDeprecated,
				Severity: SeverityWarning,
				Field:    field,
				Message:  DeprecatedIssueURLWarning,
			})
		}
	}
	checkForgeConfig := func(fc *ForgeConfig, prefix string) {
		if fc == nil {
			return
		}
		checkEnv(fc.RunnerEnv, prefix+".runner_env")
		if fc.Env != nil {
			checkEnv(fc.Env.Runner, prefix+".env.runner")
			checkEnv(fc.Env.Sandbox, prefix+".env.sandbox")
		}
		checkHostFiles(fc.HostFiles, prefix)
	}

	checkEnv(h.RunnerEnv, "runner_env")
	if h.Env != nil {
		checkEnv(h.Env.Runner, "env.runner")
		checkEnv(h.Env.Sandbox, "env.sandbox")
	}
	checkHostFiles(h.HostFiles, "")
	if len(h.Forge) > 0 {
		var forgeKeys []string
		for k := range h.Forge {
			forgeKeys = append(forgeKeys, k)
		}
		sort.Strings(forgeKeys)
		for _, k := range forgeKeys {
			checkForgeConfig(h.Forge[k], fmt.Sprintf("forge[%s]", k))
		}
	}
	for i := range h.Overlays {
		checkForgeConfig(&h.Overlays[i].ForgeConfig, fmt.Sprintf("overlays[%d]", i))
	}
	return diags
}

// deprecatedIssueURLKeys returns the sorted keys of m that reference the
// deprecated GITHUB_ISSUE_URL variable: either the entry is named after
// it, or its value references it via a $ / ${} expansion.
func deprecatedIssueURLKeys(m map[string]string) []string {
	var keys []string
	for k, v := range m {
		if k == "GITHUB_ISSUE_URL" || issueURLRef.MatchString(v) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}
