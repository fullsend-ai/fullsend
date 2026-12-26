package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// EffectiveYAML renders the effective values of a layered per-repo
// configuration (overlay → base → code defaults) as a YAML mapping, one
// top-level key per setting, resolved through the whole parent chain. It
// is a read-only view for operator guidance (for example the effective
// difference shown when adopting an existing configuration file); it is
// not a loadable configuration file.
//
// The rendered allowed_remote_resources is the accessor-level list;
// command loaders additionally resolve EffectiveAllowedResources, which
// ensures fullsend's default prefixes on top of a non-empty result, so
// the rendered list may omit the default prefixes a command adds.
func EffectiveYAML(r PerRepoConfigReader) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("configuration is required")
	}
	out := map[string]any{
		"kill_switch": r.IsKillSwitchActive(),
		"roles":       r.ConfigRoles(),
	}
	for key, val := range map[string]string{
		"version":  r.ConfigVersion(),
		"forge":    r.ConfigForge(),
		"runtime":  r.ConfigRuntime(),
		"mint_url": r.ConfigMintURL(),
	} {
		if val != "" {
			out[key] = val
		}
	}
	if resources := r.AllowedResources(); resources != nil {
		out["allowed_remote_resources"] = resources
	}
	if t := r.IssueTracking(); t != nil {
		out["tracker"] = t
		// The provider-named entries the tracker block translates to, with
		// the layer that set it. A configuration that does not resolve (for
		// example tracker mixed with entity_sources) shows only the raw
		// settings; validation reports the error.
		if ec, err := ResolveEntityConfig(r, nil); err == nil {
			if v := ec.normalizedTracker(); v != nil {
				out["normalized_tracker"] = v
			}
		}
	}
	if agents := r.AgentEntries(); len(agents) > 0 {
		rendered, err := effectiveAgents(agents)
		if err != nil {
			return nil, err
		}
		out["agents"] = rendered
	}
	if n := r.StatusNotifications(); n != nil {
		out["status_notifications"] = n
	}
	if aliases := r.ConfigModelAliases(); len(aliases) > 0 {
		out["models"] = map[string]any{"aliases": aliases}
	}
	// Rendered only when it differs from the default (content: all, no
	// per-source levels), so an unset block leaves the view unchanged.
	artifactsContent := StricterArtifactContent(r.ConfigArtifactsContent(), "")
	artifactsBySource := r.ConfigArtifactsBySource()
	if artifactsContent != ArtifactContentAll || len(artifactsBySource) > 0 {
		artifacts := map[string]any{"content": artifactsContent}
		if len(artifactsBySource) > 0 {
			artifacts["by_source"] = artifactsBySource
		}
		out["artifacts"] = artifacts
	}
	// Rendered only when it differs from the default (verbosity: full, no
	// per-source levels), so an unset block leaves the view unchanged.
	progressVerbosity := StricterProgressVerbosity(r.ConfigProgressVerbosity(), "")
	progressBySource := r.ConfigProgressBySource()
	if progressVerbosity != ProgressVerbosityFull || len(progressBySource) > 0 {
		progress := map[string]any{"verbosity": progressVerbosity}
		if len(progressBySource) > 0 {
			progress["by_source"] = progressBySource
		}
		out["progress"] = progress
	}
	// Vault addresses, selected connections and ordered secret paths decide
	// where runner secrets come from, so a change must show in the view.
	if conns := r.ConfigConnections(); len(conns) > 0 {
		out["connections"] = conns
	}
	if secrets := r.ConfigSecrets(); len(secrets) > 0 {
		out["secrets"] = secrets
	}
	// Entity sources decide what the Jira poller and entity bindings select;
	// the view shows the explicit entries (sources translated from tracker
	// are shown under normalized_tracker).
	if sources := r.ConfigEntitySources(); len(sources) > 0 {
		out["entity_sources"] = sources
	}
	// The layer that sets each explicit connections and entity_sources
	// entry (0 is the most specific layer), so an inherited entry shows
	// where it comes from, as normalized_tracker does for translated ones.
	if layers := explicitEntryLayers(r); layers != nil {
		out["provenance"] = layers
	}
	if tc := r.TraceContext(); tc != nil {
		out["trace_context"] = tc
	}
	if ra := r.ConfigRoleAttestation(); !ra.IsZero() {
		out["role_attestation"] = ra
	}
	var authProviders []any
	if r.IsOwnersFileAuthEnabled() {
		authProviders = append(authProviders, AuthProviderOwnersFile)
	}
	if jira := r.JiraAuthorization(); jira != nil {
		// Render the lists (a set but empty list stays distinct from an
		// unset one) and the effective labels rule, so a policy change
		// shows up in the effective configuration.
		entry := *jira
		entry.Labels = jira.EffectiveJiraLabels()
		authProviders = append(authProviders, entry)
	}
	if len(authProviders) > 0 {
		out["authorization"] = authProviders
	}
	inference := map[string]any{}
	for key, val := range map[string]string{
		"provider":        r.ConfigInferenceProvider(),
		"project":         r.ConfigInferenceProject(),
		"region":          r.ConfigInferenceRegion(),
		"wif_provider":    r.ConfigInferenceWIFProvider(),
		"wif_audience":    r.ConfigInferenceWIFAudience(),
		"service_account": r.ConfigInferenceServiceAccount(),
	} {
		if val != "" {
			inference[key] = val
		}
	}
	if openai := r.ConfigInferenceOpenAI().Trimmed(); openai != (OpenAIWIFConfig{}) {
		inference["openai"] = openai
	}
	if gateway := r.ConfigInferenceGateway().Trimmed(); !gateway.IsZero() {
		inference["gateway"] = gateway
	}
	if len(inference) > 0 {
		out["inference"] = inference
	}
	return yaml.Marshal(out)
}

// effectiveAgents returns agents as the effective view renders them. An
// entry that inherits a harness: block lists every block under harness,
// outermost layer first: the blocks compose as separate layers (ADR 0162),
// so showing only the entry's own would hide a parent's.
func effectiveAgents(agents []AgentEntry) ([]any, error) {
	out := make([]any, len(agents))
	for i, a := range agents {
		out[i] = a
		if len(a.inheritedHarness) == 0 {
			continue
		}
		var entry yaml.Node
		if err := entry.Encode(a); err != nil {
			return nil, err
		}
		layers := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, h := range a.HarnessBlocks() {
			layers.Content = append(layers.Content, cloneYAMLNode(h.node))
		}
		for j := 0; j+1 < len(entry.Content); j += 2 {
			if entry.Content[j].Value == "harness" {
				entry.Content[j+1] = layers
			}
		}
		out[i] = &entry
	}
	return out, nil
}
