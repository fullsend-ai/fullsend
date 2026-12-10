package harness

import (
	"fmt"
	"sort"
	"strings"
)

// fieldTypePathUnshaped reports whether value cannot be a path: after
// trimming surrounding whitespace, it still contains a single or double
// quote, a backtick, command substitution ($(), interior whitespace (space,
// tab, carriage return, line feed) unless allowSpaces is set, or — for
// anything but a URL — a shell control character (;, &, |, <, >). Any of
// these makes the value overwhelmingly likely to be an inlined command or
// interpreter invocation. It is the dual of preflightPathLike, which states
// the repo's path-shape discipline positively for command fields: one
// small deny-set of impossible-in-a-path characters is stable where
// enumerating valid shapes per field is not.
//
// Two declared field types admit characters the deny-set would otherwise
// reject (#10177):
//
//   - URLs (IsURL): resource references may be pinned URLs, whose query
//     strings legally carry & and ;, so the shell-operator check is skipped
//     for them. Whitespace, quotes, backticks and $( still flag: none
//     belongs in a well-formed URL.
//   - Host and sandbox file paths (host_files[].src and .dest): spaces are
//     legal in file names, so allowSpaces skips the whitespace check for
//     those fields. Shell operators, quotes, backticks and $( still flag.
//
// ${VAR} references and bare provider identifiers contain no flag
// characters. Empty and whitespace-only values return false: unset ≈
// inherit, and they are not violations.
func fieldTypePathUnshaped(value string, allowSpaces bool) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	if strings.ContainsAny(trimmed, "'\"`") || strings.Contains(trimmed, "$(") {
		return true
	}
	if !allowSpaces && strings.ContainsAny(trimmed, " \t\r\n") {
		return true
	}
	if IsURL(trimmed) {
		return false
	}
	return strings.ContainsAny(trimmed, ";&|<>")
}

// lintFieldTypes returns the field-type diagnostics for the harness (ADR
// 0127 Decision 3, #8723): values in path-typed fields that are not
// path-shaped, flagged at SeverityError. Every loader consumes the forge
// and overlay blocks before Lint() runs: matched sections are merged into
// the top-level fields and the rest are dropped. So when the diagnostics
// were captured before that consumption (captureFieldTypeViolations), the
// snapshot is returned; it reports every forge variant and overlay —
// matched or not — once, at its declared position, mirroring
// lintDeprecatedIssueURL (#8742). Otherwise (plain Load, or a harness
// built in memory) the current state is scanned.
func (h *Harness) lintFieldTypes() []Diagnostic {
	if h.fieldTypeDiagsCaptured {
		return append([]Diagnostic(nil), h.fieldTypeDiags...)
	}
	return h.scanFieldTypeViolations()
}

// captureFieldTypeViolations records the harness's field-type diagnostics
// for Lint() before its forge and overlay blocks are consumed (#8723),
// mirroring captureDeprecatedIssueURL (#8742). Call it on the raw harness,
// before ResolveForge, ResolveOverlays, base flattening, or merging a base
// into it. Only the first call records anything: a later call would see
// already-merged top-level fields and report forge or overlay content a
// second time, at the wrong position.
func (h *Harness) captureFieldTypeViolations() {
	if h.fieldTypeDiagsCaptured {
		return
	}
	h.fieldTypeDiags = h.scanFieldTypeViolations()
	h.fieldTypeDiagsCaptured = true
}

// markFieldTypeDiagsUpstream downgrades the captured field-type diagnostics
// to warning severity and says where the fix belongs. Call it right after
// captureFieldTypeViolations on a base harness fetched from a URL (#10191):
// that content is published upstream, so the repo that pins it can neither
// fix nor suppress the finding, and an error would fail its `fullsend lint`
// even when it overrides the value. The finding still appears at its
// declared base. position. Findings from local bases and from the linted
// harness itself stay at error severity.
func (h *Harness) markFieldTypeDiagsUpstream() {
	for i := range h.fieldTypeDiags {
		h.fieldTypeDiags[i].Severity = SeverityWarning
		h.fieldTypeDiags[i].Message += " (declared in a URL base harness: fix it upstream, then update the base: pin)"
	}
}

// scanFieldTypeViolations walks the top-level path-typed fields and whatever
// forge: blocks and overlays[] entries are still present, reporting one
// error-level diagnostic per value that is not path-shaped. The walk is
// deterministic — the fixed field order below, sorted forge keys, slice
// indices, and sorted override keys — so JSON lint output and its tests are
// stable.
func (h *Harness) scanFieldTypeViolations() []Diagnostic {
	var diags []Diagnostic

	// check appends the diagnostic for one path-typed field value.
	// fieldTypePathUnshaped returns false for empty and whitespace-only
	// values (unset ≈ inherit), so those are skipped here. The value is
	// %q-quoted and the field label interpolated into the message so
	// harness-controlled text cannot inject control characters into
	// diagnostic output (the lintDeprecatedIssueURL discipline).
	checkValue := func(field, value string, allowSpaces bool) {
		if !fieldTypePathUnshaped(value, allowSpaces) {
			return
		}
		diags = append(diags, Diagnostic{
			Code:     CodeFieldTypeViolation,
			Severity: SeverityError,
			Field:    field,
			Message:  fmt.Sprintf("value %q is not a path: %s is a path-typed field (ADR 0127) whose value is resolved as a local file or fetched resource, never executed as a command — a path is a single token with no whitespace, quotes, or shell operators; put the commands in a script file and reference it by path", value, field),
		})
	}

	check := func(field, value string) { checkValue(field, value, false) }
	// checkHostPath is check for host_files[].src and .dest: host and
	// sandbox file names may legally contain spaces (#10177).
	checkHostPath := func(field, value string) { checkValue(field, value, true) }

	// checkForgeConfigFieldTypes checks the path-typed subset of a
	// ForgeConfig — the payload every forge: block and overlays[] entry
	// carries — under the given field prefix ("forge[github]",
	// "overlays[0]"), so findings land at the value's declared position.
	// Field order follows the ForgeConfig struct, the same determinism
	// discipline the top-level walk applies to Harness. The env maps
	// (runner_env, env.runner, env.sandbox) are excluded for the top-level
	// walk's reasons: declared scalars, never interpreted as paths. A nil
	// fc is an empty forge: block — nothing to check.
	checkForgeConfigFieldTypes := func(fc *ForgeConfig, prefix string) {
		if fc == nil {
			return
		}
		check(prefix+".pre_script", fc.PreScript)
		check(prefix+".post_script", fc.PostScript)
		check(prefix+".policy", fc.Policy)
		for i, skill := range fc.Skills {
			check(fmt.Sprintf("%s.skills[%d].source", prefix, i), skill.Source)
			keys := make([]string, 0, len(skill.Overrides))
			for k := range skill.Overrides {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				// A nil override value means "remove the file" — nothing
				// to check.
				if v := skill.Overrides[k]; v != nil {
					check(fmt.Sprintf("%s.skills[%d].overrides[%q]", prefix, i, k), *v)
				}
			}
		}
		for i, provider := range fc.Providers {
			check(fmt.Sprintf("%s.providers[%d]", prefix, i), provider)
		}
		if fc.OpenShell != nil {
			for i, profile := range fc.OpenShell.Profiles {
				check(fmt.Sprintf("%s.openshell.profiles[%d]", prefix, i), profile)
			}
		}
		for i, hf := range fc.HostFiles {
			checkHostPath(fmt.Sprintf("%s.host_files[%d].src", prefix, i), hf.Src)
			checkHostPath(fmt.Sprintf("%s.host_files[%d].dest", prefix, i), hf.Dest)
		}
		if fc.ValidationLoop != nil {
			check(prefix+".validation_loop.script", fc.ValidationLoop.Script)
			check(prefix+".validation_loop.schema", fc.ValidationLoop.Schema)
		}
	}

	// Excluded by design (D2), each deliberately: base — never observable
	// by Lint(), because composition clears it and Validate() rejects a
	// set base: on the normal path, and its URL/pin shape is already
	// load-checked; skills[].overrides keys — a key names a file inside an
	// external skill tree the harness author does not control, so a spaced
	// filename there would make a working override unlintable (only the
	// override values are checked); scalar and env-map values (model,
	// effort, image, env.runner, env.sandbox, runner_env,
	// api_servers[].env, plugins[].env, plugins[].pi.args[],
	// allowed_remote_resources, privilege_levels, the security leaves,
	// trigger) — declared scalars are never interpreted as paths, and env
	// values legitimately hold commands (BUILD: "npm ci && npm test"), so
	// flagging them would be a false-positive generator; and
	// validation_loop.preflight_check — an inline-command field where a
	// command value is conforming (the #7600 heuristic owns the opposite
	// mistake).

	check("pre_script", h.PreScript)
	check("post_script", h.PostScript)
	check("agent_input", h.AgentInput)
	check("doc", h.Doc)
	check("agent", h.Agent)
	check("policy", h.Policy)
	for i, skill := range h.Skills {
		check(fmt.Sprintf("skills[%d].source", i), skill.Source)
		keys := make([]string, 0, len(skill.Overrides))
		for k := range skill.Overrides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			// A nil override value means "remove the file" — nothing to
			// check.
			if v := skill.Overrides[k]; v != nil {
				check(fmt.Sprintf("skills[%d].overrides[%q]", i, k), *v)
			}
		}
	}
	for i, plugin := range h.Plugins {
		check(fmt.Sprintf("plugins[%d].path", i), plugin.Path)
	}
	if h.OpenShell != nil {
		for i, profile := range h.OpenShell.Profiles {
			check(fmt.Sprintf("openshell.profiles[%d]", i), profile)
		}
	}
	for i, provider := range h.Providers {
		check(fmt.Sprintf("providers[%d]", i), provider)
	}
	for i, hf := range h.HostFiles {
		checkHostPath(fmt.Sprintf("host_files[%d].src", i), hf.Src)
		checkHostPath(fmt.Sprintf("host_files[%d].dest", i), hf.Dest)
	}
	for i, srv := range h.APIServers {
		check(fmt.Sprintf("api_servers[%d].script", i), srv.Script)
	}
	if h.ValidationLoop != nil {
		check("validation_loop.script", h.ValidationLoop.Script)
		check("validation_loop.schema", h.ValidationLoop.Schema)
	}

	// Forge: blocks and overlays[] entries the loader has not consumed — a
	// harness built in memory, or loaded without resolution — are checked
	// at their declared positions, mirroring scanDeprecatedIssueURL:
	// sorted forge keys, overlay slice order. Once the blocks are consumed
	// the capture snapshot (lintFieldTypes) replaces this walk.
	if len(h.Forge) > 0 {
		var forgeKeys []string
		for k := range h.Forge {
			forgeKeys = append(forgeKeys, k)
		}
		sort.Strings(forgeKeys)
		for _, k := range forgeKeys {
			checkForgeConfigFieldTypes(h.Forge[k], fmt.Sprintf("forge[%s]", k))
		}
	}
	for i := range h.Overlays {
		checkForgeConfigFieldTypes(&h.Overlays[i].ForgeConfig, fmt.Sprintf("overlays[%d]", i))
	}
	return diags
}
