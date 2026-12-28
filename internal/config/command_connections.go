package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Runtime and CLI consumers of the canonical entity-source model: Jira-sourced
// run setup, the Jira agent start label, Jira status notifications and
// status reconciliation, and the standalone fullsend issues commands. They
// read the resolved connections and sources instead of the raw tracker
// setting, so a legacy tracker block and its provider-named replacement
// behave the same. Nothing here creates agent entity bindings or changes
// event poll behavior.

// ErrJiraConnectionNotConfigured reports a configuration with no usable
// Jira connection.
var ErrJiraConnectionNotConfigured = errors.New("Jira requires connections.jira with a base_url (or the legacy tracker.jira.base_url and tracker.jira.project) in config.yaml")

// JiraConnection returns connections.jira, whether declared explicitly or
// translated from tracker.jira: the one Jira connection that Jira-sourced
// runs, Jira status notifications and reconciliation, and fullsend issues use
// with the FULLSEND_JIRA_* credentials. A Jira connection under another name
// has no credential binding of its own, so it is reported instead of used.
// An incomplete tracker.jira block keeps its existing use-time error.
func (ec *EntityConfig) JiraConnection() (ResolvedConnection, error) {
	if ec == nil {
		return ResolvedConnection{}, ErrJiraConnectionNotConfigured
	}
	if ec.legacySourceErr != nil {
		return ResolvedConnection{}, ec.legacySourceErr
	}
	if conn, ok := ec.Connections[ConnectionKindJira]; ok && conn.Kind == ConnectionKindJira && conn.BaseURL != "" {
		return conn, nil
	}
	var others []string
	for _, name := range sortedKeys(ec.Connections) {
		if name != ConnectionKindJira && ec.Connections[name].Kind == ConnectionKindJira {
			others = append(others, "connections."+name)
		}
	}
	if len(others) > 0 {
		return ResolvedConnection{}, fmt.Errorf("%w: Jira connection %s has no credential binding, because only connections.jira uses the FULLSEND_JIRA_* credentials; rename it to jira",
			ErrJiraConnectionNotConfigured, strings.Join(others, ", "))
	}
	return ResolvedConnection{}, ErrJiraConnectionNotConfigured
}

// JiraCommandProject returns the Jira project that standalone issue
// commands use when no project is given: the primary project of a legacy
// tracker.jira block, or else the one project scoped by the Jira entity
// sources on connections.jira. Sources scoping several distinct projects
// are ambiguous and need an explicit project instead of an arbitrary one.
func (ec *EntityConfig) JiraCommandProject() (string, error) {
	if ec == nil {
		return "", ErrJiraConnectionNotConfigured
	}
	if d := ec.LegacyCommandDefault; d != nil && d.Connection == ConnectionKindJira && d.Project != "" {
		return d.Project, nil
	}
	var projects []string
	for _, name := range sortedKeys(ec.Sources) {
		src := ec.Sources[name]
		if src.Inert || src.Connection.Name != ConnectionKindJira || src.Connection.Kind != ConnectionKindJira {
			continue
		}
		for _, p := range src.Projects {
			if !slices.ContainsFunc(projects, func(q string) bool { return strings.EqualFold(p, q) }) {
				projects = append(projects, p)
			}
		}
	}
	switch len(projects) {
	case 0:
		return "", errors.New("no Jira project is configured: set tracker.jira.project, or declare an entity_sources entry with projects on connections.jira")
	case 1:
		return projects[0], nil
	}
	return "", fmt.Errorf("the Jira entity sources on connections.jira scope several projects (%s): select one explicitly", strings.Join(projects, ", "))
}

// CommandDefaultTracker returns the tracker that standalone issue commands
// use when none is selected: the provider of the legacy tracker setting, or
// else the one explicit connection named github, gitlab, or jira. Several
// such connections are ambiguous and need an explicit selection. It
// returns "" when none is configured.
func (ec *EntityConfig) CommandDefaultTracker() (string, error) {
	if ec == nil {
		return "", nil
	}
	if d := ec.LegacyCommandDefault; d != nil {
		return d.Connection, nil
	}
	var names []string
	for _, name := range []string{ConnectionKindGitHub, ConnectionKindGitLab, ConnectionKindJira} {
		if c, ok := ec.Connections[name]; ok && c.Origin == EntryExplicit && c.Kind == name {
			names = append(names, name)
		}
	}
	switch len(names) {
	case 0:
		return "", nil
	case 1:
		return names[0], nil
	}
	return "", fmt.Errorf("several tracker connections are configured (connections.%s): select one explicitly", strings.Join(names, ", connections."))
}

// ValidateJiraEndpoints checks that a Jira connection's base_url and
// api_url are https URLs without credentials, query, or fragment. The
// errors name the setting the connection came from and never include the
// raw URL. Runtime loading does not validate, so consumers call it before
// contacting Jira.
func (c ResolvedConnection) ValidateJiraEndpoints() error {
	check := func(field, raw string) error { return validateConnectionURL(c.Name, field, raw) }
	if c.Origin == EntryTranslated {
		check = validateJiraURL
	}
	if c.BaseURL == "" {
		return ErrJiraConnectionNotConfigured
	}
	if err := check("base_url", c.BaseURL); err != nil {
		return err
	}
	if c.APIURL != "" {
		return check("api_url", c.APIURL)
	}
	return nil
}

// ValidateJiraAgentStartLabel checks the optional Jira agent start label on
// its own, so a malformed label skips only the label and never stops runs
// or polling. The error names the setting the label came from.
func (c ResolvedConnection) ValidateJiraAgentStartLabel() error {
	if !strings.ContainsFunc(c.JiraAgentStartLabel, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil
	}
	if c.Origin == EntryTranslated {
		return errors.New("tracker.jira.run_label must not contain whitespace or control characters")
	}
	return fmt.Errorf("connections.%s: jira_agent_start_label must not contain whitespace or control characters", c.Name)
}
