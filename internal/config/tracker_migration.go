package config

import (
	"fmt"
)

// TrackerLayerReplacement is the explicit entity-source configuration that
// replaces one configuration layer's legacy tracker block: the
// provider-named connection and, for a complete Jira block, the jira entity
// source. Neither holds credentials.
type TrackerLayerReplacement struct {
	// Provider is the tracker provider (github, gitlab, or jira), which is
	// also the name of the connection.
	Provider string
	// Connection is the connections.<Provider> entry.
	Connection SecretConnection
	// Source is the entity_sources.jira entry, or nil when the block
	// creates no entity source (GitHub and GitLab policy-only blocks).
	Source *EntitySource
}

// HasAllowedTargets reports whether the replacement connection carries a
// work-item creation grant, including Jira's implicit primary-project grant.
func (r *TrackerLayerReplacement) HasAllowedTargets() bool {
	t := r.Connection.AllowedTargets
	return t != nil && len(t.Orgs)+len(t.Groups)+len(t.Repos)+len(t.Projects) > 0
}

// TrackerLayerReplacementFor returns the explicit connections and
// entity_sources entries equivalent to the tracker block t declared in one
// configuration layer. It uses the same translation as runtime loading
// (ResolveEntityConfig): the provider-named connection with the block's
// endpoint, start label, and allowed_targets (plus Jira's primary project),
// and, for a complete Jira block, the jira source with the block's project,
// effective query, and poll setting. An incomplete Jira block has no
// explicit equivalent, because an explicit Jira source needs a project and
// a Jira connection needs a base_url, so it returns an error naming the
// edit to make.
func TrackerLayerReplacementFor(t *TrackingConfig) (*TrackerLayerReplacement, error) {
	provider := t.Provider()
	if provider == "" {
		return nil, fmt.Errorf("tracker selects no provider: set tracker.github, tracker.gitlab, or tracker.jira, or remove tracker")
	}
	ec := &EntityConfig{Connections: map[string]ResolvedConnection{}, Sources: map[string]ResolvedEntitySource{}}
	if err := ec.translateLegacyTracker(t); err != nil {
		return nil, err
	}
	if provider == TrackingProviderJira {
		if !t.Jira.HasConnectionSettings() {
			return nil, fmt.Errorf("tracker.jira sets no base_url or project, so it has no connections.jira equivalent: " +
				"set tracker.jira.base_url and tracker.jira.project, or remove tracker.jira")
		}
		if ec.legacySourceErr != nil {
			return nil, fmt.Errorf("tracker.jira is incomplete, so it has no entity_sources.jira equivalent: %w", ec.legacySourceErr)
		}
	}
	conn := ec.Connections[provider]
	out := &TrackerLayerReplacement{
		Provider: provider,
		Connection: SecretConnection{
			BaseURL:             conn.BaseURL,
			APIURL:              conn.APIURL,
			JiraAgentStartLabel: conn.JiraAgentStartLabel,
		},
	}
	if !isReservedProvider(provider) {
		// Only the reserved provider-default names imply their kind.
		out.Connection.Kind = conn.Kind
	}
	if targets := conn.AllowedTargets; len(targets.Orgs)+len(targets.Groups)+len(targets.Repos)+len(targets.Projects) > 0 {
		out.Connection.AllowedTargets = targets.clone()
	}
	if src, ok := ec.Sources[provider]; ok {
		query, discovery := src.Query, src.Discovery
		out.Source = &EntitySource{
			Projects:  cloneStringSlice(src.Projects),
			Query:     &query,
			Discovery: &discovery,
		}
	}
	return out, nil
}
