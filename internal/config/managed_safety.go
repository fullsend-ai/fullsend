package config

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/urlutil"
)

// SafetyRelaxation is one candidate value that is less restrictive than
// the current effective configuration without an explicit local
// declaration in the managed configuration (ADR 0122).
type SafetyRelaxation struct {
	Key       string
	Current   string
	Candidate string
}

func (r SafetyRelaxation) String() string {
	return fmt.Sprintf("%s (current %s, candidate %s; not explicitly declared)", r.Key, r.Current, r.Candidate)
}

// FormatSafetyRelaxations joins relaxations for error and status output.
func FormatSafetyRelaxations(rs []SafetyRelaxation) string {
	if len(rs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		parts = append(parts, r.String())
	}
	return strings.Join(parts, "; ")
}

// SafetyRelaxationKeys returns the affected configuration keys in order.
func SafetyRelaxationKeys(rs []SafetyRelaxation) []string {
	keys := make([]string, len(rs))
	for i, r := range rs {
		keys[i] = r.Key
	}
	return keys
}

// CheckManagedSafetyGateFromLayers layers currentYAML (the installed
// .fullsend/config.yaml, or empty when the file is missing) and candidate
// onto the same parent chain (baseYAML → code defaults) and reports
// implicit relaxations. Omitted candidate keys fall through the parent
// chain rather than being ignored because the sparse file lacks them.
func CheckManagedSafetyGateFromLayers(currentYAML []byte, candidate PerRepoConfigWriter, baseYAML []byte) ([]SafetyRelaxation, error) {
	return CheckManagedSafetyGateFromLayerPairs(currentYAML, baseYAML, candidate, baseYAML)
}

// CheckManagedSafetyGateFromLayerPairs compares the current effective
// configuration (currentYAML over currentBaseYAML → code defaults) with
// the proposed one (candidate over candidateBaseYAML → code defaults).
// Use it when the base layer itself would change (a declared preset
// replacing an existing .fullsend/config.base.yaml), so a replacement
// base cannot bypass restrictions through overlay fallthrough. Only
// fields the candidate overlay declares locally count as explicit
// relaxations; a base change alone never does.
func CheckManagedSafetyGateFromLayerPairs(currentYAML, currentBaseYAML []byte, candidate PerRepoConfigWriter, candidateBaseYAML []byte) ([]SafetyRelaxation, error) {
	var currentLayer PerRepoConfigWriter
	if len(bytes.TrimSpace(currentYAML)) == 0 {
		currentLayer = NewEmptyPerRepoOverlay()
	} else {
		parsed, err := ParsePerRepoConfigWriter(currentYAML)
		if err != nil {
			return nil, fmt.Errorf("parsing current config: %w", err)
		}
		currentLayer = parsed
	}
	currentEff, err := LayerOnBase(currentLayer, currentBaseYAML)
	if err != nil {
		return nil, fmt.Errorf("layering config: %w", err)
	}
	candidateEff, err := LayerOnBase(candidate, candidateBaseYAML)
	if err != nil {
		return nil, fmt.Errorf("layering config: %w", err)
	}
	return CheckManagedSafetyGate(currentEff, candidateEff), nil
}

// CheckManagedSafetyGate compares current and candidate effective
// configurations (both already layered managed → base → code defaults).
// A less-restrictive candidate is reported unless candidate declares
// that relaxation locally. candidate must be the layered *perRepoConfig
// so omitted vs explicit local fields can be distinguished.
func CheckManagedSafetyGate(current PerRepoConfigReader, candidate PerRepoConfigWriter) []SafetyRelaxation {
	if current == nil || candidate == nil {
		// A missing comparison operand must never read as "no
		// relaxations" — callers treat an empty result as "gate passed"
		// and allow the write. Fail closed with a synthetic relaxation
		// naming the gate itself instead of silently permitting it.
		return []SafetyRelaxation{{
			Key:       "managed_safety_gate",
			Current:   "unavailable",
			Candidate: "unavailable",
		}}
	}
	local := asPerRepo(candidate)
	var out []SafetyRelaxation

	if current.IsKillSwitchActive() && !candidate.IsKillSwitchActive() {
		if local == nil || local.KillSwitch == nil {
			out = append(out, SafetyRelaxation{
				Key:       "kill_switch",
				Current:   "true",
				Candidate: "false",
			})
		}
	}

	currentRoles := current.ConfigRoles()
	candidateRoles := candidate.ConfigRoles()
	if setWidened(currentRoles, candidateRoles) {
		if local == nil || local.Roles == nil {
			out = append(out, SafetyRelaxation{
				Key:       "roles",
				Current:   formatStringList(currentRoles),
				Candidate: formatStringList(candidateRoles),
			})
		}
	}

	currentARR := current.AllowedResources()
	candidateARR := candidate.AllowedResources()
	if newly := newlyAdmitted(currentARR, candidateARR); setWidened(currentARR, candidateARR) && len(newly) > 0 {
		// A candidate prefix already covered by a current prefix (for
		// example a narrower path under an existing entry) admits
		// nothing new and is not reported.
		//
		// A non-empty local list is unioned with the parent chain, so a
		// base replacement can admit prefixes the overlay never named.
		// Each newly admitted prefix must be declared locally. Code
		// defaults are unioned beneath a non-empty overlay, but they
		// count as declared only when the overlay's own list is being
		// changed (the author re-declared the allowlist). When the
		// overlay list is unchanged, defaults newly reachable through a
		// base replacement (e.g. an explicit empty base list replaced by
		// one omitting the key) were never declared. A default already
		// reachable in the current chain is not newly admitted.
		var declared []string
		declaresLocally := local != nil && local.AllowedRemoteResources != nil
		if declaresLocally {
			declared = slices.Clone(local.AllowedRemoteResources)
			var currentLocal []string
			if cur, ok := current.(*perRepoConfig); ok && cur != nil {
				currentLocal = cur.AllowedRemoteResources
			}
			if !slices.Equal(currentLocal, local.AllowedRemoteResources) {
				declared = append(declared, DefaultAllowedRemoteResources()...)
			}
		}
		if !declaresLocally || !allPrefixesDeclared(newly, declared) {
			out = append(out, SafetyRelaxation{
				Key:       "allowed_remote_resources",
				Current:   formatAllowlist(currentARR),
				Candidate: formatAllowlist(candidateARR),
			})
		}
	}

	currentAgents := current.AgentEntries()
	candidateAgents := candidate.AgentEntries()
	var localAgents []AgentEntry
	if local != nil {
		localAgents = local.LocalAgentEntries()
	}
	seenAgentNames := make(map[string]struct{}, len(currentAgents))
	for _, a := range currentAgents {
		name := a.DerivedName()
		key := strings.ToLower(name)
		if _, done := seenAgentNames[key]; done {
			// Duplicate same-name entries only occur when the raw local
			// list is returned unmerged (no parent agents to merge
			// against); evaluate each distinct name once, using
			// last-writer-wins, rather than once per raw entry.
			continue
		}
		seenAgentNames[key] = struct{}{}

		if !IsAgentExplicitlyDisabled(currentAgents, name) {
			continue
		}
		if agentEntryPresent(candidateAgents, name) {
			if IsAgentExplicitlyDisabled(candidateAgents, name) {
				continue
			}
		} else if !IsBuiltinAgentName(name) {
			// A custom (source-declared, non-built-in) agent that is
			// entirely absent from the candidate was removed, not
			// re-enabled. Built-in agents keep resolving through the
			// agents-repo fallback even without an entry, so their
			// absence still relaxes the suppression.
			continue
		}
		if localAgentExplicitlyEnabled(localAgents, name) {
			continue
		}
		out = append(out, SafetyRelaxation{
			Key:       "agents." + name + ".enabled",
			Current:   "false",
			Candidate: "true",
		})
	}

	out = append(out, connectionTargetRelaxations(current, candidate, local)...)

	currentGW := current.ConfigInferenceGateway().Trimmed()
	candidateGW := candidate.ConfigInferenceGateway().Trimmed()
	var localGW InferenceGatewayConfig
	if local != nil && local.Inference != nil && local.Inference.Gateway != nil {
		localGW = local.Inference.Gateway.Trimmed()
	}
	// The gateway URL is the inference destination and the audience is
	// the OIDC assertion binding, so changing an established value (or
	// dropping it through the parent chain) must be declared locally, and
	// so must introducing one where none is configured: a changed preset
	// could otherwise add an inference endpoint no manifest declared. A
	// pristine first install has no current configuration to protect and
	// is exempted by the callers (pristineFirstInstall), not here.
	if candidateGW.URL != currentGW.URL && localGW.URL == "" {
		out = append(out, SafetyRelaxation{
			Key:       "inference.gateway.url",
			Current:   formatUnset(currentGW.URL),
			Candidate: formatUnset(candidateGW.URL),
		})
	}
	if candidateGW.Audience != currentGW.Audience && localGW.Audience == "" {
		out = append(out, SafetyRelaxation{
			Key:       "inference.gateway.audience",
			Current:   formatUnset(currentGW.Audience),
			Candidate: formatUnset(candidateGW.Audience),
		})
	}
	out = append(out, roleAttestationRelaxations(current, candidate, local)...)
	out = append(out, artifactsRelaxations(current, candidate, local)...)
	out = append(out, progressRelaxations(current, candidate, local)...)
	return out
}

// connectionTargetRelaxations reports each effective connection whose
// work-item creation policy (allowed_targets) the candidate widens without
// declaring it locally. Both configurations are resolved into the canonical
// entity-source model, so legacy tracker settings (translated in memory to
// the provider-named connection) and explicit connections are compared the
// same way. A grant is compared only with the current grants of the
// connection of the same name, kind, and endpoint: a policy is never carried
// over to a connection on a different host because the provider kind
// matches. A configuration that does not resolve fails closed: an
// unresolvable current configuration grants nothing, and an unresolvable
// candidate is reported.
func connectionTargetRelaxations(current PerRepoConfigReader, candidate PerRepoConfigWriter, local *perRepoConfig) []SafetyRelaxation {
	curConns := map[string]ResolvedConnection{}
	curState := "unresolvable entity-source configuration"
	if curEC, err := ResolveEntityConfig(current, nil); err == nil {
		curConns = curEC.Connections
		curState = "resolved"
	}
	candEC, err := ResolveEntityConfig(candidate, nil)
	if err != nil {
		// The resolution error may echo a rejected endpoint, so it is not
		// copied into the report.
		return []SafetyRelaxation{{Key: "connections", Current: curState, Candidate: "unresolvable entity-source configuration"}}
	}
	var out []SafetyRelaxation
	for _, name := range sortedKeys(candEC.Connections) {
		cand := candEC.Connections[name]
		if cand.grants().empty() {
			continue
		}
		cur, ok := curConns[name]
		sameIdentity := ok && cur.Kind == cand.Kind && sameConnectionEndpoint(cur, cand)
		if sameIdentity && !grantsWidened(cur.grants(), cand.grants()) {
			continue
		}
		key := "connections." + name + ".allowed_targets"
		declared := false
		if cand.Origin == EntryTranslated {
			key = "tracker." + name + ".allowed_targets"
			declared = local != nil && local.Tracker != nil
		} else if local != nil {
			// A more specific layer replaces a whole connections entry,
			// so a local entry declares its endpoint and policy.
			_, declared = local.Connections[name]
		}
		if declared {
			continue
		}
		curText := "unset"
		if ok {
			curText = formatConnectionTargets(cur)
		}
		out = append(out, SafetyRelaxation{Key: key, Current: curText, Candidate: formatConnectionTargets(cand)})
	}
	return out
}

// grants returns the provider-neutral view of c's allowed_targets.
func (c ResolvedConnection) grants() targetGrants {
	t := c.AllowedTargets
	return targetGrants{
		provider: c.Kind,
		scopes:   slices.Concat(t.Orgs, t.Groups),
		targets:  slices.Concat(t.Repos, t.Projects),
	}
}

// sameConnectionEndpoint reports whether a and b address the same provider
// instance: the same base_url and, for Jira, the same API gateway. Only a
// trailing slash is ignored; any other difference fails closed.
func sameConnectionEndpoint(a, b ResolvedConnection) bool {
	norm := func(u string) string { return strings.TrimRight(u, "/") }
	if norm(a.BaseURL) != norm(b.BaseURL) {
		return false
	}
	if a.Kind == ConnectionKindJira {
		return norm(a.EffectiveAPIURL()) == norm(b.EffectiveAPIURL())
	}
	return true
}

// formatConnectionTargets renders c's endpoint and the allowed_targets
// fields its kind uses, for safety reports.
func formatConnectionTargets(c ResolvedConnection) string {
	label := c.Kind
	if c.BaseURL != "" {
		label += " (" + c.BaseURL + ")"
	}
	t := c.AllowedTargets
	switch c.Kind {
	case ConnectionKindGitHub:
		return label + ": orgs=" + formatStringList(t.Orgs) + " repos=" + formatStringList(t.Repos)
	case ConnectionKindGitLab:
		return label + ": groups=" + formatStringList(t.Groups) + " repos=" + formatStringList(t.Repos)
	case ConnectionKindJira:
		return label + ": projects=" + formatStringList(t.Projects)
	}
	return label + ": orgs=" + formatStringList(t.Orgs) + " groups=" + formatStringList(t.Groups) +
		" repos=" + formatStringList(t.Repos) + " projects=" + formatStringList(t.Projects)
}

func formatUnset(v string) string {
	if v == "" {
		return "unset"
	}
	return v
}

// newlyAdmitted returns the candidate entries not covered by any current
// entry. Coverage uses the runtime's allowlist matching (case-insensitive,
// percent-decoded, dot-segment-normalized prefix match), so a candidate
// that only narrows a current prefix admits nothing new. A candidate the
// runtime normalization cannot evaluate is never covered (fails closed).
func newlyAdmitted(current, candidate []string) []string {
	var out []string
	for _, s := range candidate {
		if slices.Contains(current, s) || urlutil.MatchingAllowedPrefixInList(s, current) != "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// allPrefixesDeclared reports whether every entry in prefixes is covered
// by declared. Coverage uses the same runtime allowlist matching as
// newlyAdmitted, so a declared broader prefix authorizes a narrower
// prefix under it. A prefix the runtime normalization cannot evaluate is
// covered only by an exact string match (fails closed).
func allPrefixesDeclared(prefixes, declared []string) bool {
	for _, p := range prefixes {
		if slices.Contains(declared, p) || urlutil.MatchingAllowedPrefixInList(p, declared) != "" {
			continue
		}
		return false
	}
	return true
}

func setWidened(current, candidate []string) bool {
	if len(candidate) == 0 {
		return false
	}
	if len(current) == 0 {
		return true
	}
	have := make(map[string]struct{}, len(current))
	for _, s := range current {
		have[s] = struct{}{}
	}
	for _, s := range candidate {
		if _, ok := have[s]; !ok {
			return true
		}
	}
	return false
}

// agentEntryPresent reports whether any entry in agents matches name,
// regardless of its enabled state. Used to distinguish "absent" (removal)
// from "present but enabled" when the agent was disabled in current.
func agentEntryPresent(agents []AgentEntry, name string) bool {
	lower := strings.ToLower(name)
	for _, a := range agents {
		if strings.ToLower(a.DerivedName()) == lower {
			return true
		}
	}
	return false
}

// IsBuiltinAgentName reports whether name is one of the built-in agents
// fullsend dispatches by name (ValidAgentNames), whether or not its entry
// has a source. Built-in agents keep resolving through the agents-repo
// fallback even without a config entry, so their absence from a
// candidate's agent list is not a removal.
func IsBuiltinAgentName(name string) bool {
	return slices.Contains(ValidAgentNames(), strings.ToLower(name))
}

// localAgentExplicitlyEnabled reports whether the last entry matching name
// in local has Enabled explicitly set to true. Iterates in reverse to
// respect last-writer-wins ordering, like IsAgentExplicitlyDisabled.
func localAgentExplicitlyEnabled(local []AgentEntry, name string) bool {
	lower := strings.ToLower(name)
	for i := len(local) - 1; i >= 0; i-- {
		if strings.ToLower(local[i].DerivedName()) == lower {
			return local[i].Enabled != nil && *local[i].Enabled
		}
	}
	return false
}

func formatStringList(values []string) string {
	if values == nil {
		return "unset"
	}
	if len(values) == 0 {
		return "[]"
	}
	return "[" + strings.Join(values, ", ") + "]"
}

func formatAllowlist(values []string) string {
	if len(values) == 0 {
		return "deny-all"
	}
	return formatStringList(values)
}
