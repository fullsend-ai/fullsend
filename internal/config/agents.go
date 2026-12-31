package config

import "strings"

// IsAgentExplicitlyDisabled returns true if the last config entry matching
// name has Enabled explicitly set to false. Iterates in reverse to respect
// last-writer-wins ordering.
func IsAgentExplicitlyDisabled(agents []AgentEntry, name string) bool {
	lower := strings.ToLower(name)
	for i := len(agents) - 1; i >= 0; i-- {
		if strings.ToLower(agents[i].DerivedName()) == lower {
			return !agents[i].IsEnabled()
		}
	}
	return false
}

// RoutedAgentNames returns the agent names the GitLab poller's router accepts
// for a repository (internal/cli buildRouter): every agents: entry whose last
// occurrence is enabled, plus every built-in agent (ValidAgentNames) that no
// entry explicitly disables. A poller-only built-in (IsPollerOnlyAgent) is
// never routed, entry or not: only the Jira poller starts it. The roles: key does not take part, because the
// router never reads it. Entries come first, latest declaration first, then
// the remaining built-ins in ValidAgentNames order.
func RoutedAgentNames(entries []AgentEntry) []string {
	seen := make(map[string]bool)
	var names []string
	for i := len(entries) - 1; i >= 0; i-- {
		name := entries[i].DerivedName()
		lower := strings.ToLower(name)
		if IsPollerOnlyAgent(lower) {
			continue
		}
		if !seen[lower] {
			seen[lower] = true
			if entries[i].IsEnabled() {
				names = append(names, name)
			}
		}
	}
	for _, name := range ValidAgentNames() {
		if !seen[name] && !IsPollerOnlyAgent(name) && !IsAgentExplicitlyDisabled(entries, name) {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}
