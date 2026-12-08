package harness

import (
	"fmt"
	"sort"
	"strings"
)

// fieldTypePathUnshaped reports whether value cannot be a path: after
// trimming surrounding whitespace, it still contains interior whitespace
// (space, tab, carriage return, line feed), a single or double quote, a
// backtick, a shell control character (;, &, |, <, >), or command
// substitution ($() — any of which makes it impossible for the value to be
// a usable single-token path and overwhelmingly likely to be an inlined
// command or interpreter invocation. It is the dual of preflightPathLike,
// which states the repo's path-shape discipline positively (path
// characters only — no spaces, quotes, or shell operators) for command
// fields: inverting that discipline avoids enumerating valid shapes per
// field, where path fields take arbitrary extensions, directories, URLs,
// and ${VAR} forms and one small deny-set of impossible-in-a-path
// characters is stable. Conforming values pass by construction: ${VAR}
// references, #sha256=-pinned URLs, and bare provider identifiers contain
// none of the flag characters, so the predicate needs no IsURL branch and
// no field-specific carve-outs. Empty and whitespace-only values return
// false: unset ≈ inherit, and they are not violations.
func fieldTypePathUnshaped(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}
	return strings.ContainsAny(trimmed, " \t\r\n'\"`") ||
		strings.ContainsAny(trimmed, ";&|<>") ||
		strings.Contains(trimmed, "$(")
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
	check := func(field, value string) {
		if !fieldTypePathUnshaped(value) {
			return
		}
		diags = append(diags, Diagnostic{
			Code:     CodeFieldTypeViolation,
			Severity: SeverityError,
			Field:    field,
			Message:  fmt.Sprintf("value %q is not a path: %s is a path-typed field (ADR 0127) whose value is resolved as a local file or fetched resource, never executed as a command — a path is a single token with no whitespace, quotes, or shell operators; put the commands in a script file and reference it by path", value, field),
		})
	}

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
			check(fmt.Sprintf("%s.host_files[%d].src", prefix, i), hf.Src)
			check(fmt.Sprintf("%s.host_files[%d].dest", prefix, i), hf.Dest)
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
		check(fmt.Sprintf("host_files[%d].src", i), hf.Src)
		check(fmt.Sprintf("host_files[%d].dest", i), hf.Dest)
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
