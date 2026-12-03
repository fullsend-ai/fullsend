package config

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/celtrigger"
	"github.com/fullsend-ai/fullsend/internal/urlutil"
	"gopkg.in/yaml.v3"
)

// validConfigAgentName requires an alphanumeric first character, stricter
// than harness.validAgentName which also allows leading underscores/hyphens.
// Config names may be used as YAML keys or filesystem identifiers downstream.
var validConfigAgentName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// AgentEntry represents a registered agent source in config.
// It supports both string shorthand (just the source URL/path) and
// object form (with an explicit name override).
//
// Enabled controls whether the agent participates in the merged agent
// set. When nil (omitted) the agent defaults to enabled. When
// explicitly set to false the agent is suppressed — this allows
// disabling built-in scaffold agents without removing their role.
// A suppression-only entry (Enabled=false, no Source) is valid.
//
// Ref records the original branch or tag ref that was resolved to a
// commit SHA when the agent was adopted via `agent add`. When present,
// `agent update` re-resolves against this ref instead of the repo's
// default branch, so agents adopted from non-default branches stay on
// their intended branch across updates. Empty for entries that predate
// this field or were adopted with an explicit commit SHA.
//
// Runtime, Model and Effort tune how the agent runs (ADR 0091): they
// override the repo-wide runtime: key and the harness model:/effort:
// for this agent, beneath the per-run --runtime/--model/--effort flags
// and FULLSEND_* variables. An enabled entry may carry them without a
// Source — an override-only entry — when Name is a built-in agent
// (ValidAgentNames) or matches a sourced entry in a parent layer; the
// built-in keeps resolving through the agents-repo fallback.
//
// Trigger is a CEL boolean over the normalized event (ADR 0061). It decides
// routing for the built-in review, retro, triage and prioritize agents only
// (fullsend dispatch --route <agent>); CEL dispatch and the Jira poller keep
// using the harness trigger:. An omitted or empty value inherits the parent
// layer's.
//
// Subagents maps persona names to model references, controlling which
// model each sub-agent persona runs on. The "default" key sets the
// fallback for personas without an explicit entry. A nil *string value
// tombstones an inherited entry (per-key layered merge, like
// ConfigModelAliases). Values are ValidModelRef through the repo alias
// table. Keys must match ValidSubagentKey.
//
// Harness is a partial harness composed on the agent's harness as a child
// layer (ADR 0162); see AgentHarness. The keyed merge keeps a parent
// layer's block as a layer of its own beneath the overlay's.
type AgentEntry struct {
	Name      string             `yaml:"name,omitempty"`
	Source    string             `yaml:"source,omitempty"`
	Ref       string             `yaml:"ref,omitempty"`
	Enabled   *bool              `yaml:"enabled,omitempty"`
	Runtime   string             `yaml:"runtime,omitempty"`
	Model     string             `yaml:"model,omitempty"`
	Effort    string             `yaml:"effort,omitempty"`
	Subagents map[string]*string `yaml:"subagents,omitempty"`
	Trigger   string             `yaml:"trigger,omitempty"`
	Harness   *AgentHarness      `yaml:"harness,omitempty"`
	// Entities binds the agent's harness entity slots to lists of entity
	// source names (entity-source configuration v1). It composes by slot
	// name across layers: an explicit list replaces that slot's list.
	Entities EntityBindings `yaml:"entities,omitempty"`

	// inheritedHarness holds the harness: blocks of parent config layers,
	// outermost first, below Harness. Set only by the keyed merge.
	inheritedHarness []*AgentHarness `yaml:"-"`
}

// HasSettings reports whether the entry tunes runtime, model, effort,
// subagents, trigger, harness or entities fields.
func (a AgentEntry) HasSettings() bool {
	return a.Runtime != "" || a.Model != "" || a.Effort != "" || len(a.Subagents) > 0 || strings.TrimSpace(a.Trigger) != "" || len(a.HarnessBlocks()) > 0 || len(a.Entities) > 0
}

// HarnessBlocks returns the entry's non-empty harness: blocks in
// composition order: the blocks of parent config layers (config.base.yaml
// first), then the entry's own.
func (a AgentEntry) HarnessBlocks() []*AgentHarness {
	var blocks []*AgentHarness
	for _, h := range append(slices.Clone(a.inheritedHarness), a.Harness) {
		if !h.IsEmpty() {
			blocks = append(blocks, h)
		}
	}
	return blocks
}

// HarnessBlocksFor returns the harness: blocks of name's entry in an
// effective (merged) agent list, the entry AgentSettingsFor reads: nil
// when there is none or it is disabled, since a disabled agent does not
// run (ADR 0162).
func HarnessBlocksFor(agents []AgentEntry, name string) []*AgentHarness {
	entry, ok := AgentSettingsFor(agents, name)
	if !ok || !entry.IsEnabled() {
		return nil
	}
	return entry.HarnessBlocks()
}

// harnessSets reports whether any of the entry's harness: blocks sets key.
func (a AgentEntry) harnessSets(key string) bool {
	return slices.ContainsFunc(a.HarnessBlocks(), func(h *AgentHarness) bool { return h.Sets(key) })
}

// IsOverrideOnly reports whether the entry only tunes an agent defined
// elsewhere: enabled, no source, at least one setting.
func (a AgentEntry) IsOverrideOnly() bool {
	return a.Source == "" && a.IsEnabled() && a.HasSettings()
}

// AgentSettingsFor returns the entry for name (case-insensitive) from an
// effective (merged) agent list, and whether one exists. Callers read
// Runtime/Model/Effort from it.
func AgentSettingsFor(agents []AgentEntry, name string) (AgentEntry, bool) {
	lower := strings.ToLower(name)
	for i := len(agents) - 1; i >= 0; i-- {
		if strings.ToLower(agents[i].DerivedName()) == lower {
			return agents[i], true
		}
	}
	return AgentEntry{}, false
}

// UpsertAgentSettings sets runtime/model/effort/subagents for name on
// a layer's local agent list: on the entry with that name when present,
// else as a new override-only entry. An empty value clears that
// setting. Returns the updated list.
func UpsertAgentSettings(agents []AgentEntry, name, runtime, model, effort string, subagents map[string]*string) []AgentEntry {
	lower := strings.ToLower(name)
	for i := range agents {
		if strings.ToLower(agents[i].DerivedName()) == lower {
			agents[i].Runtime, agents[i].Model, agents[i].Effort = runtime, model, effort
			agents[i].Subagents = subagents
			return agents
		}
	}
	return append(agents, AgentEntry{Name: name, Runtime: runtime, Model: model, Effort: effort, Subagents: subagents})
}

// UnmarshalYAML implements yaml.Unmarshaler so that a plain string
// is treated as a source-only entry, while a mapping decodes normally.
// Old-format entries (role/name/slug identity tuples from pre-ADR-0058
// config) are detected and rejected with a clear error message.
func (a *AgentEntry) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		a.Source = value.Value
		return nil
	}
	if value.Kind == yaml.MappingNode {
		// Detect old-format entries (have "role" key but no "source" key).
		hasRole := false
		hasSource := false
		for i := 0; i < len(value.Content)-1; i += 2 {
			if value.Content[i].Value == "role" {
				hasRole = true
			}
			if value.Content[i].Value == "source" {
				hasSource = true
			}
		}
		if hasRole && !hasSource {
			return fmt.Errorf("agents entry uses legacy role/name/slug format (removed by ADR 0045 Phase 4); use source URL or path instead")
		}

		type plain AgentEntry
		return value.Decode((*plain)(a))
	}
	return fmt.Errorf("agents entry must be a string or mapping, got %v", value.Kind)
}

// IsEnabled returns whether the agent entry is enabled.
// A nil Enabled pointer (field omitted) defaults to true.
func (a AgentEntry) IsEnabled() bool {
	return a.Enabled == nil || *a.Enabled
}

// DerivedName returns the explicit Name if set, otherwise derives one
// from the Source filename (e.g. "triage.yaml" → "triage").
func (a AgentEntry) DerivedName() string {
	if a.Name != "" {
		return a.Name
	}
	src := a.Source
	// Strip fragment (e.g. #sha256=...) before extracting filename.
	if idx := strings.LastIndex(src, "#"); idx >= 0 {
		src = src[:idx]
	}
	base := path.Base(src)
	return strings.TrimSuffix(base, path.Ext(base))
}

const (
	// DefaultUpstreamRepo is the canonical fullsend repository for layered workflow calls.
	DefaultUpstreamRepo = "fullsend-ai/fullsend"
	// DefaultAgentsRepo is the canonical repository for upstream agent resources.
	DefaultAgentsRepo = "fullsend-ai/agents"
	// DefaultUpstreamRef is the default ref for layered upstream workflow calls.
	DefaultUpstreamRef = "main"
	// DefaultGHRunner is the default GitHub Actions runner image for scaffold workflows.
	DefaultGHRunner = "ubuntu-24.04"
	// DefaultSandboxImage and DefaultCodeImage are the sandbox images
	// `fullsend agent new` writes into a generated harness. They track the
	// fleet's pins in fullsend-ai/agents (harness/triage.yaml and
	// harness/code.yaml). Nothing updates them automatically: repin them by
	// hand when a release repins the fleet. `agent new --image` overrides
	// them.
	DefaultSandboxImage = "ghcr.io/fullsend-ai/fullsend-sandbox@sha256:bcf8cd84a37623d761d38f2a6f51d20283f8798b7d3eeb9c509a2503c074bd55"
	DefaultCodeImage    = "ghcr.io/fullsend-ai/fullsend-code@sha256:3055d4f52136a7c89fb8aa1976b468a5f9dd929c6be55fd6cd958e222c6e18ca"
)

// PerRepoInferenceConfig groups inference backend settings for
// per-repo configs. The Provider field identifies the inference
// backend (currently only "vertex"); Project, Region, and WIFProvider
// hold provider-specific connection details.
type PerRepoInferenceConfig struct {
	Provider    string `yaml:"provider,omitempty"`
	Project     string `yaml:"project,omitempty"`
	Region      string `yaml:"region,omitempty"`
	WIFProvider string `yaml:"wif_provider,omitempty"`
	// WIFAudience is the audience GitLab puts in the agent job's ID token
	// when the WIF provider is an existing one that accepts a different
	// audience than "fullsend". GitLab vertex-wif only; install time only.
	WIFAudience string `yaml:"wif_audience,omitempty"`
	// ServiceAccount is the email of a Google service account the GitLab
	// agent job impersonates after the federated token exchange, for
	// installs that cannot grant the federated principal project IAM roles.
	// GitLab vertex-wif only; install time only.
	ServiceAccount string `yaml:"service_account,omitempty"`
	// OpenAI holds the OpenAI Workload Identity Federation identifiers
	// (ADR 0092). They are not secrets: the mapping they name only
	// trusts a GitHub OIDC token whose claims match, and the run prints
	// them. The FULLSEND_OPENAI_* runner variables, when set, take
	// precedence over this block.
	OpenAI *OpenAIWIFConfig `yaml:"openai,omitempty"`
	// Gateway is the inference gateway credential route (ADR 0137): a
	// self-hosted gateway that validates the job's forge OIDC token. It
	// layers field by field and has no runner-variable override.
	Gateway *InferenceGatewayConfig `yaml:"gateway,omitempty"`
}

// OpenAIWIFConfig identifies the OpenAI Workload Identity provider and
// service-account mapping a run exchanges its GitHub OIDC token with.
type OpenAIWIFConfig struct {
	Audience           string `yaml:"audience,omitempty"`
	IdentityProviderID string `yaml:"identity_provider_id,omitempty"`
	ServiceAccountID   string `yaml:"service_account_id,omitempty"`
}

// Trimmed returns the identifiers with surrounding whitespace removed, so a
// whitespace-only YAML value counts as unset.
func (c OpenAIWIFConfig) Trimmed() OpenAIWIFConfig {
	return OpenAIWIFConfig{
		Audience:           strings.TrimSpace(c.Audience),
		IdentityProviderID: strings.TrimSpace(c.IdentityProviderID),
		ServiceAccountID:   strings.TrimSpace(c.ServiceAccountID),
	}
}

// IsZero reports whether no identifier is set.
func (c OpenAIWIFConfig) IsZero() bool {
	return c.Audience == "" && c.IdentityProviderID == "" && c.ServiceAccountID == ""
}

// Missing lists the identifiers still unset, in a fixed order, so a
// partially configured block can be reported precisely.
func (c OpenAIWIFConfig) Missing() []string {
	var missing []string
	if c.Audience == "" {
		missing = append(missing, "audience")
	}
	if c.IdentityProviderID == "" {
		missing = append(missing, "identity_provider_id")
	}
	if c.ServiceAccountID == "" {
		missing = append(missing, "service_account_id")
	}
	return missing
}

// StatusNotificationConfig controls status comments and reactions posted
// on issues/PRs when agents start and complete.
type StatusNotificationConfig struct {
	Comment  CommentNotificationConfig  `yaml:"comment,omitempty"`
	Reaction ReactionNotificationConfig `yaml:"reaction,omitempty"`
}

// CommentNotificationConfig controls start/completion comments.
// Valid start values: "enabled" (default), "disabled".
// Valid completion values: "enabled" (default), "on_failure", "disabled".
type CommentNotificationConfig struct {
	Start      string `yaml:"start,omitempty"`
	Completion string `yaml:"completion,omitempty"`
}

// ReactionNotificationConfig controls start/completion emoji reactions,
// an alternative to comments that doesn't generate a GitHub notification.
// Unlike comments, both fields default to "disabled" — reactions are an
// opt-in addition rather than a default-on behavior.
// Valid start values: "enabled", "disabled" (default).
// Valid completion values: "enabled", "on_failure", "disabled" (default).
type ReactionNotificationConfig struct {
	Start      string `yaml:"start,omitempty"`
	Completion string `yaml:"completion,omitempty"`
}

// Authorization provider names accepted under authorization:.
const (
	// AuthProviderOwnersFile consults the repo-root Prow OWNERS file for
	// GitHub events.
	AuthProviderOwnersFile = "owners_file"
	// AuthProviderJira configures actor authorization for Jira-sourced
	// events (jira-poll input driver).
	AuthProviderJira = "jira"
	// AuthProviderForgejo grants Fullsend roles to Forgejo users by plain
	// username for one Forgejo repository. repos install renders it from
	// the repository's own repos.yaml entry; it is never inherited from
	// config.base.yaml.
	AuthProviderForgejo = "forgejo"
)

// Values of the jira authorization provider's labels: field, which picks
// how a Jira label-added event is authorized.
const (
	// JiraLabelsEditors authorizes a Jira label-added event by Jira's own
	// Edit Issues permission: whoever could add the label may trigger.
	// This is the default when labels: is omitted.
	JiraLabelsEditors = "jira_editors"
	// JiraLabelsAllowlist checks the label author against the jira
	// provider's write and triage lists, like a slash command.
	JiraLabelsAllowlist = "allowlist"
	// JiraLabelsProjectRoles resolves the label author's role from the
	// Jira project role roster (needs the Administer Projects permission).
	JiraLabelsProjectRoles = "project_roles"
)

// ValidJiraLabelModes returns the accepted values of the jira
// authorization provider's labels: field, in documentation order.
func ValidJiraLabelModes() []string {
	return []string{JiraLabelsEditors, JiraLabelsAllowlist, JiraLabelsProjectRoles}
}

// AuthorizationProvider identifies an opt-in authorization backend
// that supplements the default collaborator-API permission check.
//
// Write and Triage apply to the jira and forgejo providers. For jira they
// map Jira groups and account IDs to the Fullsend write and triage roles,
// and Labels picks the rule for Jira label-added events. For forgejo,
// Triage, Write and Admin list plain Forgejo usernames (Users) granted the
// Fullsend triage, write and admin roles.
type AuthorizationProvider struct {
	Provider string         `yaml:"provider"`
	Write    *JiraActorList `yaml:"write,omitempty"`
	Triage   *JiraActorList `yaml:"triage,omitempty"`
	Admin    *JiraActorList `yaml:"admin,omitempty"`
	Labels   string         `yaml:"labels,omitempty"`
}

// JiraActorList names the actors granted one Fullsend role by the jira or
// forgejo authorization provider. For jira, groups are Jira group names
// (or group IDs) and accounts are Jira account IDs. For forgejo, users are
// plain Forgejo usernames; the other fields are rejected.
//
// GroupsFrom and AccountsFrom name an environment variable that holds the
// list instead, as comma-separated values, so the list stays out of a
// public repository. The poller reads the variable on every run (see
// Resolved). A list sets either Groups or GroupsFrom, and either Accounts
// or AccountsFrom, not both.
type JiraActorList struct {
	Groups       []string `yaml:"groups,omitempty"`
	GroupsFrom   string   `yaml:"groups_from,omitempty"`
	Accounts     []string `yaml:"accounts,omitempty"`
	AccountsFrom string   `yaml:"accounts_from,omitempty"`
	// Users lists plain Forgejo usernames (forgejo provider only).
	Users []string `yaml:"users,omitempty"`
}

// IsEmpty reports whether l lists no group, account or user, and names no
// environment variable to read them from.
func (l *JiraActorList) IsEmpty() bool {
	return l == nil || (len(l.Groups) == 0 && len(l.Accounts) == 0 && len(l.Users) == 0 && l.GroupsFrom == "" && l.AccountsFrom == "")
}

// Resolved returns the groups and accounts l grants. Inline entries are
// returned as configured. A GroupsFrom or AccountsFrom variable is read
// with getenv and split on commas and newlines; blank entries are dropped, so an unset
// or empty variable grants no one. The values can identify people: callers
// must never log or print them.
func (l *JiraActorList) Resolved(getenv func(string) string) (groups, accounts []string) {
	if l == nil {
		return nil, nil
	}
	groups, accounts = l.Groups, l.Accounts
	if l.GroupsFrom != "" {
		groups = splitJiraActorEnv(getenv(l.GroupsFrom))
	}
	if l.AccountsFrom != "" {
		accounts = splitJiraActorEnv(getenv(l.AccountsFrom))
	}
	return groups, accounts
}

// splitJiraActorEnv splits a *_from variable's value on commas and
// newlines, trimming each entry and dropping blank ones. Newlines separate
// entries so a secret stored one ID per line still matches. Spaces do not,
// because a Jira group name can contain them.
func splitJiraActorEnv(value string) []string {
	var out []string
	for _, entry := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '\n' }) {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

// JiraEnvNames returns the sorted, de-duplicated environment variable
// names that the jira provider's write: and triage: lists read through
// groups_from and accounts_from. It returns nil when p is nil or names none.
func (p *AuthorizationProvider) JiraEnvNames() []string {
	if p == nil {
		return nil
	}
	var names []string
	for _, l := range []*JiraActorList{p.Write, p.Triage} {
		if l == nil {
			continue
		}
		for _, name := range []string{l.GroupsFrom, l.AccountsFrom} {
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return names
}

// validJiraEnvName matches a groups_from or accounts_from value: a portable
// environment variable name, using only the characters that GitHub Actions
// secret names and GitLab CI/CD variable keys allow.
var validJiraEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// HasJiraLists reports whether the jira provider sets a write: or triage:
// list, even an empty one. When it does, the lists are authoritative for
// Jira actors (an actor they do not name is denied) and the Jira project
// role roster is not consulted for them.
func (p *AuthorizationProvider) HasJiraLists() bool {
	return p != nil && (p.Write != nil || p.Triage != nil)
}

// EffectiveJiraLabels returns the jira provider's labels: rule, defaulting
// to JiraLabelsEditors when it is unset or p is nil.
func (p *AuthorizationProvider) EffectiveJiraLabels() string {
	if p == nil || p.Labels == "" {
		return JiraLabelsEditors
	}
	return p.Labels
}

// jiraProviderKeys are the keys allowed in a provider: jira entry.
var jiraProviderKeys = map[string]bool{"provider": true, "write": true, "triage": true, "labels": true}

// jiraActorListKeys are the keys allowed in a jira provider write:/triage:
// mapping.
var jiraActorListKeys = map[string]bool{"groups": true, "groups_from": true, "accounts": true, "accounts_from": true}

// forgejoProviderKeys are the keys allowed in a provider: forgejo entry.
var forgejoProviderKeys = map[string]bool{"provider": true, "triage": true, "write": true, "admin": true}

// forgejoRoleKeys are the forgejo provider's role lists, in role order.
var forgejoRoleKeys = []string{"triage", "write", "admin"}

// forgejoUserListKeys are the keys allowed in a forgejo provider
// triage:/write:/admin: mapping.
var forgejoUserListKeys = map[string]bool{"users": true}

// forgejoUsernamePattern matches a plain Forgejo username: letters,
// digits, '-', '_' and '.', starting with a letter or digit. Forgejo also
// refuses a trailing or repeated '-', '_' or '.', which
// ValidForgejoUsername checks.
var forgejoUsernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// forgejoUsernameSpecialRun matches what Forgejo refuses in a username
// after the leading character: two consecutive '-', '_' or '.', or one at
// the end.
var forgejoUsernameSpecialRun = regexp.MustCompile(`[-._]{2,}|[-._]$`)

// ValidForgejoUsername reports whether name is a plain Forgejo username,
// as the forgejo authorization provider requires: no '@' prefix, e-mail
// address, team or organization reference.
func ValidForgejoUsername(name string) bool {
	return len(name) <= 40 && forgejoUsernamePattern.MatchString(name) && !forgejoUsernameSpecialRun.MatchString(name)
}

// UnmarshalYAML implements yaml.Unmarshaler. Per-repo config is decoded
// without strict field checking, so a jira provider entry's keys (and its
// write:/triage: keys) are checked here: a misspelled key would otherwise
// be dropped silently and change who is authorized. The labels: value and
// list entries are checked here too, because the jira-poll driver loads
// config without running Validate.
func (p *AuthorizationProvider) UnmarshalYAML(value *yaml.Node) error {
	type plain AuthorizationProvider
	value = resolveAlias(value)
	if value.Kind == yaml.MappingNode {
		// An aliased mapping key (? *anchor : value) is invisible to the
		// key-name lookups below, which would let a misspelled field, a hidden
		// provider or a null write:/triage: key slip past the checks.
		if err := checkScalarKeys(value, "authorization"); err != nil {
			return err
		}
	}
	if value.Kind == yaml.MappingNode && mappingNode(value, "<<") != nil {
		// A merge key can supply provider, labels or list keys from another
		// mapping, bypassing the key checks below.
		return managedFieldError(value, "authorization: merge keys (<<) are not supported in a provider entry")
	}
	if value.Kind == yaml.MappingNode && mappingValue(value, "provider") == AuthProviderForgejo {
		if err := checkMappingKeys(value, forgejoProviderKeys, "authorization: forgejo provider"); err != nil {
			return err
		}
		for _, key := range forgejoRoleKeys {
			if v := mappingNode(value, key); v != nil && v.Kind == yaml.MappingNode {
				if mappingNode(v, "<<") != nil {
					return managedFieldError(v, "authorization: merge keys (<<) are not supported in forgejo provider "+key)
				}
				if err := checkMappingKeys(v, forgejoUserListKeys, "authorization: forgejo provider "+key); err != nil {
					return err
				}
			}
		}
	}
	if value.Kind == yaml.MappingNode && mappingValue(value, "provider") == AuthProviderJira {
		if err := checkMappingKeys(value, jiraProviderKeys, "authorization: jira provider"); err != nil {
			return err
		}
		for _, key := range []string{"write", "triage"} {
			if v := mappingNode(value, key); v != nil && v.Kind == yaml.MappingNode {
				if mappingNode(v, "<<") != nil {
					return managedFieldError(v, "authorization: merge keys (<<) are not supported in jira provider "+key)
				}
				if err := checkMappingKeys(v, jiraActorListKeys, "authorization: jira provider "+key); err != nil {
					return err
				}
				// An empty or null *_from decodes to "", which would read
				// as "not set" and silently drop the key.
				for _, from := range []string{"groups_from", "accounts_from"} {
					if f := mappingNode(v, from); f != nil && f.Kind == yaml.ScalarNode && (f.Tag == "!!null" || strings.TrimSpace(f.Value) == "") {
						return managedFieldError(f, fmt.Sprintf("authorization: jira provider %s.%s: empty environment variable name", key, from))
					}
				}
			}
		}
	}
	if err := value.Decode((*plain)(p)); err != nil {
		return err
	}
	if p.Provider == AuthProviderJira {
		// A write:/triage: key that is present but null (bare "write:" or
		// "write: null") decodes to a nil pointer. Keep it as an empty list
		// so the key still counts as configured and denies everyone.
		if p.Write == nil && yamlKeyIsNull(value, "write") {
			p.Write = &JiraActorList{}
		}
		if p.Triage == nil && yamlKeyIsNull(value, "triage") {
			p.Triage = &JiraActorList{}
		}
		if err := validateJiraProvider(*p); err != nil {
			return fmt.Errorf("authorization: %w", err)
		}
	}
	if p.Provider == AuthProviderForgejo {
		// A present but null role key grants no one, like an empty list.
		for _, l := range []struct {
			key  string
			list **JiraActorList
		}{{"triage", &p.Triage}, {"write", &p.Write}, {"admin", &p.Admin}} {
			if *l.list == nil && yamlKeyIsNull(value, l.key) {
				*l.list = &JiraActorList{}
			}
		}
		if err := validateForgejoProvider(*p); err != nil {
			return fmt.Errorf("authorization: %w", err)
		}
	}
	return nil
}

// yamlKeyIsNull reports whether mapping node n has key with an explicit
// null value (empty or null scalar).
func yamlKeyIsNull(n *yaml.Node, key string) bool {
	v := mappingNode(n, key)
	return v != nil && v.Kind == yaml.ScalarNode && v.Tag == "!!null"
}

// resolveAlias follows YAML aliases (*anchor) to the node they refer to.
func resolveAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// mappingNode returns the value node for key in mapping node n, with any
// alias resolved, or nil.
func mappingNode(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return resolveAlias(n.Content[i+1])
		}
	}
	return nil
}

// mappingValue returns the scalar value for key in mapping node n, or "".
func mappingValue(n *yaml.Node, key string) string {
	if v := mappingNode(n, key); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value
	}
	return ""
}

// checkScalarKeys rejects any key of mapping node n that is not a plain
// scalar (an alias or a collection used as a key).
func checkScalarKeys(n *yaml.Node, context string) error {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i]; k.Kind != yaml.ScalarNode {
			return managedFieldError(k, context+": mapping keys must be plain scalars (aliases are not supported)")
		}
	}
	return nil
}

// checkMappingKeys rejects any key of mapping node n not in allowed.
func checkMappingKeys(n *yaml.Node, allowed map[string]bool, context string) error {
	if err := checkScalarKeys(n, context); err != nil {
		return err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if !allowed[k.Value] {
			return managedFieldError(k, fmt.Sprintf("%s: unknown field %q", context, k.Value))
		}
	}
	return nil
}

// validateJiraProvider checks a provider: jira entry's labels: value and
// list entries.
func validateJiraProvider(p AuthorizationProvider) error {
	if p.Labels != "" && !slices.Contains(ValidJiraLabelModes(), p.Labels) {
		return fmt.Errorf("jira provider: invalid labels %q: must be one of %s", p.Labels, strings.Join(ValidJiraLabelModes(), ", "))
	}
	for _, l := range []struct {
		name string
		list *JiraActorList
	}{{"write", p.Write}, {"triage", p.Triage}} {
		if l.list == nil {
			continue
		}
		for _, f := range []struct {
			field, from string
			inline      bool
		}{
			// A present inline key conflicts even when its list is empty.
			{"groups", l.list.GroupsFrom, l.list.Groups != nil},
			{"accounts", l.list.AccountsFrom, l.list.Accounts != nil},
		} {
			if f.from == "" {
				continue
			}
			if f.inline {
				return fmt.Errorf("jira provider %s: set %s or %s_from, not both", l.name, f.field, f.field)
			}
			if !validJiraEnvName.MatchString(f.from) {
				return fmt.Errorf("jira provider %s.%s_from: invalid environment variable name %q: use letters, digits and underscores, not starting with a digit", l.name, f.field, f.from)
			}
		}
		if l.list.Users != nil {
			return fmt.Errorf("jira provider %s: users is only valid for provider %q", l.name, AuthProviderForgejo)
		}
		for _, g := range l.list.Groups {
			if strings.TrimSpace(g) == "" {
				return fmt.Errorf("jira provider %s.groups: empty group name", l.name)
			}
		}
		for _, a := range l.list.Accounts {
			if strings.TrimSpace(a) == "" {
				return fmt.Errorf("jira provider %s.accounts: empty account ID", l.name)
			}
		}
	}
	return nil
}

// validateForgejoProvider checks a provider: forgejo entry: only users
// lists under triage, write and admin, each entry a plain Forgejo username
// listed once per role.
func validateForgejoProvider(p AuthorizationProvider) error {
	if p.Labels != "" {
		return fmt.Errorf("forgejo provider: labels is only valid for provider %q", AuthProviderJira)
	}
	for _, l := range []struct {
		name string
		list *JiraActorList
	}{{"triage", p.Triage}, {"write", p.Write}, {"admin", p.Admin}} {
		if l.list == nil {
			continue
		}
		if l.list.Groups != nil || l.list.Accounts != nil || l.list.GroupsFrom != "" || l.list.AccountsFrom != "" {
			return fmt.Errorf("forgejo provider %s: only users is supported", l.name)
		}
		seen := make(map[string]bool, len(l.list.Users))
		for _, u := range l.list.Users {
			if !ValidForgejoUsername(u) {
				return fmt.Errorf("forgejo provider %s.users: %q is not a plain Forgejo username (letters, digits, '-', '_' or '.', without '@', e-mail addresses or team names)", l.name, u)
			}
			// Forgejo usernames are case-insensitive.
			k := strings.ToLower(u)
			if seen[k] {
				return fmt.Errorf("forgejo provider %s.users: %q is listed more than once", l.name, u)
			}
			seen[k] = true
		}
	}
	return nil
}

// ValidConfigAgentName reports whether name is acceptable as an agents:
// entry name. Exported so a caller that generates an agent can apply the
// same rule before writing anything, rather than discovering the mismatch
// when registration fails after the files are already on disk.
func ValidConfigAgentName(name string) bool {
	return validConfigAgentName.MatchString(name)
}

// ValidRoles returns the set of agent roles accepted in `.fullsend`
// `roles:` config. This is intentionally narrower than
// mintcore's canonical roles: mint-only dogfood roles (e.g. scribe) can be
// registered with `fullsend mint add-role` before scaffold/workflow wiring
// lands, and must not silently pass config validation.
func ValidRoles() []string {
	return []string{"fullsend", "triage", "coder", "review", "fix", "retro", "prioritize", "e2e"}
}

// ValidProviders returns the set of recognized inference providers.
func ValidProviders() []string {
	return []string{"vertex"}
}

// ValidRuntimes returns the set of recognized agent runtimes. "pi" (#6464),
// "codex" (#6920), and "opencode" (#6035, unbound-force#510) are opt-in per
// repo, per agent, or as a repos.yaml default; "dummy" and "dummy-playback"
// are for behaviour tests only.
//
// NOTE: opencode does not yet provide sandbox hooks for write-capable agents
// (code, fix). The exit-97 guard is keyed on security.enabled, not agent role:
// with security enabled it requires the adapter, while disabling security does
// not block write-capable roles. Role-aware enforcement is deferred to
// unbound-force#515 with the hook adapter.
func ValidRuntimes() []string {
	return []string{"claude", "pi", "codex", "opencode", "dummy", "dummy-playback"}
}

// validSubagentKey matches a sub-agent persona key: one or more segments
// of lowercase alphanumeric characters joined by single hyphens, or the
// reserved word "default". Maximum 64 characters.
var validSubagentKey = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidSubagentKey reports whether key is a well-formed sub-agent
// persona name: lowercase alphanumeric segments joined by hyphens,
// or "default". Maximum 64 characters.
func ValidSubagentKey(key string) bool {
	return len(key) <= 64 && (key == "default" || validSubagentKey.MatchString(key))
}

// reservedSubagentKeys are names a discovered persona may not take. Note
// the asymmetry with ValidSubagentKey above: `default` is a legal config
// *key* (it is the blanket entry) but never a legal persona *name*, so a
// caller validating a persona name must apply both -- the shape check
// admits "default" and this list is what refuses it. The rest of the
// forbidden set (the run's own agent name, ValidAgentNames()) is only
// knowable at Bootstrap and is checked there.
var reservedSubagentKeys = []string{"default", "explore"}

// ReservedSubagentKeys returns the persona names reserved by the
// runtime (in addition to the run's own agent name and ValidAgentNames).
func ReservedSubagentKeys() []string { return slices.Clone(reservedSubagentKeys) }

// validModelRef matches a provider-qualified model reference: one or more
// segments of [A-Za-z0-9_.@-]+ joined by single forward slashes. It
// replaced the harness-local single-segment rule (#6570) and is shared
// between config validation and harness validation so both accept the
// same model identifier syntax.
//
// Examples: "opus", "sonnet", "google-vertex/gemini-3.8-flash",
// "xai-vertex/xai/grok-4.6".
//
// Rejected: "/leading", "trailing/", "a//b", empty string.
var validModelRef = regexp.MustCompile(`^[a-zA-Z0-9_.@-]+(/[a-zA-Z0-9_.@-]+)*$`)

// ValidModelRef reports whether ref is a well-formed model reference
// (single segment or provider/id form). Exported for use by harness
// validation and per-run override validation.
func ValidModelRef(ref string) bool {
	return validModelRef.MatchString(ref)
}

// validModelAliasKeys is the alias vocabulary that models.aliases may
// remap. These are the names harnesses and agents: entries use to select
// a model family without pinning a generation. An unknown key is a
// config validation error, not a new alias (#6882).
var validModelAliasKeys = []string{"opus", "sonnet", "haiku", "fable"}

// ValidModelAliasKeys returns the accepted alias keys for models.aliases.
func ValidModelAliasKeys() []string { return slices.Clone(validModelAliasKeys) }

// ModelsConfig groups model-related repo config under a single YAML key.
// Currently only Aliases; future keys (e.g. defaults, catalog metadata)
// can be added without flat-key proliferation.
type ModelsConfig struct {
	// Aliases overrides fullsend's pinned alias table per key.
	// Keys are alias names (opus, sonnet, haiku, fable); values are
	// model ids or provider/id specs validated with ValidModelRef.
	Aliases map[string]string `yaml:"aliases,omitempty"`
}

// ValidAgentNames returns the built-in agents fullsend dispatches by name —
// the names an agents: entry may tune without a source.
// These are the names passed to `fullsend run <agent>` and used by
// workflow stages. They are NOT harness role: values — "code" and
// "fix" both carry role: coder.
func ValidAgentNames() []string {
	return []string{"triage", "code", "review", "fix", "retro", "prioritize"}
}

// builtinAgentRoles maps each built-in agent (ValidAgentNames) to the roles:
// values that enable it. Agent names and roles differ for code (role coder),
// and the fix stage reuses the coder app, so either fix or coder enables it
// (see DefaultAgentRoles).
var builtinAgentRoles = map[string][]string{
	"triage":     {"triage"},
	"code":       {"coder"},
	"review":     {"review"},
	"fix":        {"fix", "coder"},
	"retro":      {"retro"},
	"prioritize": {"prioritize"},
}

// BuiltinAgentSelected reports whether the configured roles (ConfigRoles,
// the roles: key or `--agents` at setup) select the built-in agent name.
// Only nil roles (the key omitted) means roles are not configured, and every
// built-in agent is selected. A non-nil empty list is an explicit
// `roles: []` and selects no built-in agent. A name that is not a built-in
// agent is always selected, since roles do not scope custom agents.
func BuiltinAgentSelected(name string, roles []string) bool {
	if roles == nil {
		return true
	}
	enabling, ok := builtinAgentRoles[strings.ToLower(name)]
	if !ok {
		return true
	}
	return slices.ContainsFunc(roles, func(r string) bool {
		return slices.Contains(enabling, strings.TrimSpace(r))
	})
}

// validEffortLevels are the reasoning effort levels accepted by the claude
// CLI's --effort flag (the version pinned by CLAUDE_CODE_VERSION in
// images/sandbox/Containerfile). The CLI also documents an "ultracode"
// value, deliberately excluded here: it starts the session in ultracode
// (multi-agent workflow) mode rather than selecting a reasoning effort
// level. The list lives in config (not harness) so config validation and
// harness validation share one source of truth without an import cycle
// (harness imports config).
var validEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// ValidEffortLevels returns the accepted effort values, in documentation order.
func ValidEffortLevels() []string { return slices.Clone(validEffortLevels) }

// ValidEffort reports whether level is an accepted effort value.
func ValidEffort(level string) bool { return slices.Contains(validEffortLevels, level) }

// ValidAuthorizationProviders returns the set of recognized authorization provider names.
func ValidAuthorizationProviders() []string {
	return []string{AuthProviderOwnersFile, AuthProviderJira, AuthProviderForgejo}
}

// DefaultAgentRoles returns the standard set of agent roles installed
// when no custom roles are specified. The fix stage reuses the coder
// app (role: coder) so it does not need a separate app or PEM.
func DefaultAgentRoles() []string {
	return []string{"fullsend", "triage", "coder", "review", "retro", "prioritize"}
}

// PerRepoDefaultRoles returns agent roles for per-repo installation.
// The "fullsend" dispatch role is excluded because per-repo mode uses
// the target repo's shim workflow for dispatch instead of a separate app.
func PerRepoDefaultRoles() []string {
	return []string{"triage", "coder", "review", "fix", "retro", "prioritize"}
}

// defaultAllowedRepos are the repositories whose raw content the default
// allowlist admits.
var defaultAllowedRepos = []string{"fullsend-ai/fullsend", "fullsend-ai/agents"}

// DefaultAllowedRemoteResources returns the standard allowlist prefixes
// for base composition and agent registration URLs.
//
// The raw.githubusercontent.com prefixes are always included. When
// GITHUB_SERVER_URL names a GitHub host other than github.com (for
// example GitHub Enterprise Server), the raw-content prefixes for the
// same repositories on that host (https://<host>/<owner>/<repo>/raw/)
// are appended, so their copies on the configured host are admitted too.
func DefaultAllowedRemoteResources() []string {
	prefixes := make([]string, 0, 2*len(defaultAllowedRepos))
	for _, repo := range defaultAllowedRepos {
		prefixes = append(prefixes, "https://raw.githubusercontent.com/"+repo+"/")
	}
	if base := GitHubServerBaseURL(os.Getenv("GITHUB_SERVER_URL")); base != "" {
		for _, repo := range defaultAllowedRepos {
			prefixes = append(prefixes, base+"/"+repo+"/raw/")
		}
	}
	return prefixes
}

// GitHubServerBaseURL returns "https://<host>" for a GitHub server URL
// naming a host other than github.com. It returns "" for empty input,
// github.com, and any value that is not a bare HTTPS origin (userinfo,
// a path, a query or a fragment), so a malformed value never widens
// the default allowlist. The CLI derives the agents-repo fallback host
// from it too, so that host and the allowlist entries always agree.
func GitHubServerBaseURL(serverURL string) string {
	serverURL = strings.TrimSpace(serverURL)
	if serverURL == "" {
		return ""
	}
	u, err := url.Parse(serverURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return ""
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return ""
	}
	if strings.EqualFold(u.Hostname(), "github.com") {
		return ""
	}
	return "https://" + strings.ToLower(u.Host)
}

// EffectiveAllowedResources returns the config-level allowlist the command
// families that run or edit agents resolve — run/lint/lock, harness
// dispatch, dispatch --route, the Jira poll and the agent-editing commands
// (agent set/add/update/remove): the layered chain as-is (an omitted key
// falls through to the parent, an explicit [] denies all remote resources,
// a non-empty list unions with the parent's), then fullsend's default
// prefixes ensured on top of a non-empty result.
func EffectiveAllowedResources(cfg ConfigReader) []string {
	return EnsureDefaultAllowedRemoteResources(cfg.AllowedResources())
}

// EnsureDefaultAllowedRemoteResources returns a new slice with default
// allowed-remote-resources prefixes merged into the provided list.
// Nil input (field omitted from YAML) returns defaults alone.
// An explicit empty slice (allowed_remote_resources: []) is returned
// unchanged to preserve deny-all semantics. Non-empty input gets any
// missing defaults appended (preserving the caller's original ordering).
func EnsureDefaultAllowedRemoteResources(existing []string) []string {
	if existing == nil {
		return DefaultAllowedRemoteResources()
	}
	if len(existing) == 0 {
		return existing
	}
	defaults := DefaultAllowedRemoteResources()
	seen := make(map[string]bool, len(existing))
	for _, e := range existing {
		seen[e] = true
	}
	result := make([]string, len(existing))
	copy(result, existing)
	for _, d := range defaults {
		if !seen[d] {
			result = append(result, d)
		}
	}
	return result
}

// validateAgentSettings checks an entry's runtime, model, effort,
// subagents and trigger values and its harness: blocks.
func validateAgentSettings(i int, entry AgentEntry) error {
	label := entry.Name
	if label == "" {
		label = entry.Source
	}
	if entry.Runtime != "" && !slices.Contains(ValidRuntimes(), entry.Runtime) {
		return fmt.Errorf("agents[%d] (%s): invalid runtime %q: must be one of %s", i, label, entry.Runtime, strings.Join(ValidRuntimes(), ", "))
	}
	if entry.Model != "" && !ValidModelRef(entry.Model) {
		return fmt.Errorf("agents[%d] (%s): invalid model %q: must be a model id or provider/id (segments of a-z, A-Z, 0-9, _, -, ., @ joined by /)", i, label, entry.Model)
	}
	if entry.Effort != "" && !ValidEffort(entry.Effort) {
		return fmt.Errorf("agents[%d] (%s): invalid effort %q: must be one of %s", i, label, entry.Effort, strings.Join(ValidEffortLevels(), ", "))
	}
	if err := celtrigger.Validate(entry.Trigger); err != nil {
		return fmt.Errorf("agents[%d] (%s): invalid trigger: %w", i, label, err)
	}
	for _, h := range entry.HarnessBlocks() {
		if err := h.Validate(); err != nil {
			return fmt.Errorf("agents[%d] (%s): %w", i, label, err)
		}
	}
	// One setting, one control (ADR 0162 Decision 6): setting model, effort
	// or trigger both on the entry and in a harness: block fails rather
	// than letting one silently win.
	for _, field := range []struct{ key, value string }{
		{"model", entry.Model}, {"effort", entry.Effort}, {"trigger", strings.TrimSpace(entry.Trigger)},
	} {
		if field.value != "" && entry.harnessSets(field.key) {
			return fmt.Errorf("agents[%d] (%s): %s is set both on the entry and in its harness: block; set it in one place", i, label, field.key)
		}
	}
	for key, val := range entry.Subagents {
		if !ValidSubagentKey(key) {
			return fmt.Errorf("agents[%d] (%s): invalid subagent key %q: must be lowercase alphanumeric segments joined by hyphens (max 64 chars), or \"default\"", i, label, key)
		}
		if val != nil && !ValidModelRef(*val) {
			return fmt.Errorf("agents[%d] (%s): subagents.%s: invalid model %q: must be a model id or provider/id", i, label, key, *val)
		}
	}
	return nil
}

// ValidateAgentEntries validates a complete, self-contained agent list —
// a per-repo config with its full parent chain resolved — enforcing both
// the allowlist check and the compiled-in-name requirement.
// See validateAgentEntries for the relaxed checks used during repos.yaml
// config overlay validation (ADR 0122).
func ValidateAgentEntries(agents []AgentEntry, allowlist []string) error {
	return validateAgentEntries(agents, allowlist, true, true)
}

// ValidateAgentEntriesAt is ValidateAgentEntries for a subset of a
// config's agents list: positions[i] is agents[i]'s index in the full
// list, and errors report it as agents[N] so they point at the entry in
// config.yaml rather than its index within the subset. positions must
// have one element per entry.
func ValidateAgentEntriesAt(agents []AgentEntry, positions []int, allowlist []string) error {
	if len(positions) != len(agents) {
		return fmt.Errorf("internal error: %d agent positions for %d agent entries", len(positions), len(agents))
	}
	return validateAgentEntriesAt(agents, positions, allowlist, true, true)
}

// validateAgentEntries is ValidateAgentEntries with two checks made
// conditional for repos.yaml config overlay validation (ADR 0122), where
// the resolved allowlist or the parent's registered agents may not be
// known yet:
//
//   - enforceAllowlist: when false, a URL-sourced entry's prefix is not
//     checked against allowlist (used for a single repos.yaml config
//     layer, before the layers that may supply allowed_remote_resources
//     are merged).
//   - requireBuiltinName: when false, an override-only entry (no source)
//     is not required to name a compiled-in agent (it may tune a custom
//     agent registered in config.base.yaml, unresolved until that layer
//     is applied).
//
// Both are true for ValidateAgentEntries, which validates a complete,
// self-contained agent list (a per-repo config with its full parent
// chain resolved).
func validateAgentEntries(agents []AgentEntry, allowlist []string, enforceAllowlist, requireBuiltinName bool) error {
	return validateAgentEntriesAt(agents, nil, allowlist, enforceAllowlist, requireBuiltinName)
}

// validateAgentEntriesAt is validateAgentEntries reporting agents[k] as
// agents[positions[k]] when positions is non-nil (see
// ValidateAgentEntriesAt).
func validateAgentEntriesAt(agents []AgentEntry, positions []int, allowlist []string, enforceAllowlist, requireBuiltinName bool) error {
	// seen tracks agent names for duplicate detection. Each state
	// (enabled/disabled) is tracked independently so that exactly one
	// disable-then-enable or enable-then-disable pair is accepted while
	// three-or-more entries with the same name are rejected.
	type seenState struct {
		seenEnabled  bool
		seenDisabled bool
	}
	seen := make(map[string]seenState, len(agents))
	for k, entry := range agents {
		// i is the index errors report for the entry.
		i := k
		if positions != nil {
			i = positions[k]
		}
		// A suppression-only entry (enabled: false, no source) is valid —
		// it exists solely to disable a scaffold default by name.
		if entry.Source == "" && !entry.IsEnabled() {
			if entry.Name == "" {
				return fmt.Errorf("agents[%d]: disabled agent entry with no source must have an explicit name", i)
			}
			if !validConfigAgentName.MatchString(entry.Name) {
				return fmt.Errorf("agents[%d] (%s): name is invalid, must start with alphanumeric and contain only [a-zA-Z0-9_-]", i, entry.Name)
			}
			lowerName := strings.ToLower(entry.Name)
			if prev, exists := seen[lowerName]; exists {
				if prev.seenDisabled {
					return fmt.Errorf("agents[%d] (%s): duplicate agent name (case-insensitive)", i, entry.Name)
				}
			}
			prev := seen[lowerName]
			prev.seenDisabled = true
			seen[lowerName] = prev
			continue
		}
		// Disabled entries with a source must also have an explicit name so
		// dispatch workflows can match by name via yq without deriving it.
		if !entry.IsEnabled() && entry.Name == "" {
			return fmt.Errorf("agents[%d]: disabled agent entry must have an explicit name", i)
		}
		if err := validateAgentSettings(i, entry); err != nil {
			return err
		}
		if entry.Source == "" {
			// Override-only entry: tunes a built-in agent by name. A custom
			// agent registered in a parent layer is tuned through the keyed
			// merge (the merged entry carries the parent's source), so by the
			// time an entry reaches validation without one it must be built in.
			if !entry.HasSettings() {
				return fmt.Errorf("agents[%d]: enabled agent entry must have a source (or, to tune a built-in agent, a name plus runtime, model, effort, subagents, trigger or harness)", i)
			}
			if entry.Name == "" {
				return fmt.Errorf("agents[%d]: agent entry without a source must name the agent it tunes", i)
			}
			if !validConfigAgentName.MatchString(entry.Name) {
				return fmt.Errorf("agents[%d] (%s): name is invalid, must start with alphanumeric and contain only [a-zA-Z0-9_-]", i, entry.Name)
			}
			lowerName := strings.ToLower(entry.Name)
			if requireBuiltinName && !slices.Contains(ValidAgentNames(), lowerName) {
				hint := ""
				if suggestion, ok := roleAliasHints[lowerName]; ok {
					hint = fmt.Sprintf(" (did you mean %q?)", suggestion)
				}
				return fmt.Errorf("agents[%d] (%s): entry without a source tunes a built-in agent, but %q is not one%s: built-in agents are %s; give a custom agent its source", i, entry.Name, entry.Name, hint, strings.Join(ValidAgentNames(), ", "))
			}
			if prev, exists := seen[lowerName]; exists && prev.seenEnabled {
				return fmt.Errorf("agents[%d] (%s): duplicate agent name (case-insensitive)", i, entry.Name)
			}
			prev := seen[lowerName]
			prev.seenEnabled = true
			seen[lowerName] = prev
			continue
		}

		name := entry.DerivedName()
		if !validConfigAgentName.MatchString(name) {
			return fmt.Errorf("agents[%d] (%s): derived name is invalid, must start with alphanumeric and contain only [a-zA-Z0-9_-] (source: %q)", i, name, entry.Source)
		}
		lowerName := strings.ToLower(name)
		currentDisabled := !entry.IsEnabled()
		if prev, exists := seen[lowerName]; exists {
			if currentDisabled && prev.seenDisabled {
				return fmt.Errorf("agents[%d] (%s): duplicate agent name (case-insensitive)", i, name)
			}
			if !currentDisabled && prev.seenEnabled {
				return fmt.Errorf("agents[%d] (%s): duplicate agent name (case-insensitive)", i, name)
			}
		}
		prev := seen[lowerName]
		if currentDisabled {
			prev.seenDisabled = true
		} else {
			prev.seenEnabled = true
		}
		seen[lowerName] = prev

		if urlutil.IsURL(entry.Source) {
			cleanURL, _, hasHash := urlutil.ParseIntegrityHash(entry.Source)
			if !hasHash {
				return fmt.Errorf("agents[%d] (%s): URL source must include a valid #sha256=<64-hex-char> integrity fragment", i, name)
			}
			if enforceAllowlist && urlutil.MatchingAllowedPrefixInList(cleanURL, allowlist) == "" {
				return fmt.Errorf("agents[%d] (%s): URL %q is not covered by allowed_remote_resources", i, name, cleanURL)
			}
		} else if strings.HasPrefix(strings.ToLower(entry.Source), "http://") {
			return fmt.Errorf("agents[%d] (%s): URL scheme must be https, got http", i, name)
		} else {
			if strings.Contains(entry.Source, "://") {
				return fmt.Errorf("agents[%d] (%s): unsupported URL scheme, only https is allowed", i, name)
			}
			if strings.HasPrefix(entry.Source, "/") {
				return fmt.Errorf("agents[%d] (%s): absolute paths are not allowed", i, name)
			}
			if strings.ContainsRune(entry.Source, '\\') {
				return fmt.Errorf("agents[%d] (%s): local path must not contain backslashes", i, name)
			}
			for _, seg := range strings.Split(entry.Source, "/") {
				if seg == ".." {
					return fmt.Errorf("agents[%d] (%s): local path must not contain path traversal (..)", i, name)
				}
			}
		}
	}
	return nil
}

var (
	validNotificationStartValues      = []string{"", "enabled", "disabled"}
	validNotificationCompletionValues = []string{"", "enabled", "disabled", "on_failure"}
)

func validateStatusNotifications(cfg *StatusNotificationConfig) error {
	if cfg == nil {
		return nil
	}
	if err := validateNotificationValue("status_notifications.comment.start", cfg.Comment.Start, validNotificationStartValues, "\"enabled\" or \"disabled\""); err != nil {
		return err
	}
	if err := validateNotificationValue("status_notifications.comment.completion", cfg.Comment.Completion, validNotificationCompletionValues, "\"enabled\", \"on_failure\", or \"disabled\""); err != nil {
		return err
	}
	if err := validateNotificationValue("status_notifications.reaction.start", cfg.Reaction.Start, validNotificationStartValues, "\"enabled\" or \"disabled\""); err != nil {
		return err
	}
	if err := validateNotificationValue("status_notifications.reaction.completion", cfg.Reaction.Completion, validNotificationCompletionValues, "\"enabled\", \"on_failure\", or \"disabled\""); err != nil {
		return err
	}
	return nil
}

func validateNotificationValue(field, val string, allowed []string, description string) error {
	if !slices.Contains(allowed, val) {
		return fmt.Errorf("invalid %s %q: must be %s", field, val, description)
	}
	return nil
}

// perRepoConfig holds configuration for per-repo installation mode.
// Stored in .fullsend/config.yaml within the target repository.
// Consumer packages should use the PerRepoConfigReader or ConfigWriter
// interfaces rather than referencing this type directly.
//
// The parent field implements a fallback chain per ADR 0069 Decision 2:
// accessors check the local struct first, then fall through to parent
// when the local value is unset. The terminal parent is perRepoDefaults,
// which returns compiled-in code defaults.
type perRepoConfig struct {
	// omitempty so unset version is not marshaled. This allows the
	// fallback chain to inherit version from the parent layer.
	Version string `yaml:"version,omitempty"`
	Forge   string `yaml:"forge,omitempty"`
	// Tracker is the single canonical issue-tracker setting: a
	// provider-discriminated mapping (github, gitlab, or jira, at most
	// one) holding that provider's settings, including the cross-project
	// issue destinations agents may use (allowed_targets). The provider
	// present is the default backend for `fullsend issues` commands'
	// --tracker flag. Distinct from Forge, which is the repo's hosting
	// platform — a repo can be hosted on GitHub but track issues in Jira.
	// nil falls through to parent; a set value replaces the parent's
	// whole mapping. The legacy scalar form (tracker: jira) is rejected.
	Tracker    *TrackingConfig `yaml:"tracker,omitempty"`
	KillSwitch *bool           `yaml:"kill_switch,omitempty"`
	Runtime    string          `yaml:"runtime,omitempty"`

	// KeepHistory is deprecated and has no effect: sticky comments were
	// removed (#9334); every result is a new comment. Kept until a
	// cleanup removes the field. When nil (omitted), falls through to
	// parent (code default true).
	KeepHistory *bool `yaml:"keep_history,omitempty"`

	Roles  []string     `yaml:"roles,omitempty"`
	Agents []AgentEntry `yaml:"agents,omitempty"`
	// AllowedRemoteResources holds the locally-set allowed remote
	// resource prefixes. MarshalYAML preserves the nil-vs-empty
	// distinction: nil (unset) is omitted, empty (deny-all) is
	// marshaled as `allowed_remote_resources: []`.
	AllowedRemoteResources []string                `yaml:"allowed_remote_resources,omitempty"`
	Authorization          []AuthorizationProvider `yaml:"authorization,omitempty"`
	// Notifications backs the StatusNotifications() accessor. Named
	// distinctly from the method (unlike Tracker/IssueTracking)
	// because "StatusNotifications" is the established ConfigReader
	// accessor name, and Go forbids a field and method sharing a name on
	// the same type.
	Notifications *StatusNotificationConfig `yaml:"status_notifications,omitempty"`

	// Mint URL for token minting (ADR 0069 Decision 1).
	MintURL string `yaml:"mint_url,omitempty"`

	// Inference groups the inference backend settings under a single
	// top-level key. The nested struct allows future provider types
	// beyond "vertex" without flat-key proliferation.
	Inference *PerRepoInferenceConfig `yaml:"inference,omitempty"`

	// Models groups model configuration. Currently only aliases — per-key
	// overrides of fullsend's pinned alias table (#6882, #6527 item 2).
	Models *ModelsConfig `yaml:"models,omitempty"`

	// Connections names reusable connections to secret services, and
	// Secrets selects the connection each registered runner secret uses
	// (ADR 0155). Both merge by name through the parent chain; a
	// more-specific layer replaces a whole entry.
	Connections map[string]SecretConnection `yaml:"connections,omitempty"`
	Secrets     map[string]SecretSource     `yaml:"secrets,omitempty"`

	// EntitySources names entity-source scopes on entity connections
	// (entity-source configuration v1). It merges by name through the
	// parent chain; a more-specific layer replaces a whole entry.
	EntitySources map[string]EntitySource `yaml:"entity_sources,omitempty"`

	// Artifacts limits what the run artifact publishes (ADR 0161).
	// content overrides the parent layer; by_source merges per key.
	Artifacts *ArtifactsConfig `yaml:"artifacts,omitempty"`

	// Progress limits what the live progress log shows (ADR 0163).
	// verbosity overrides the parent layer; by_source merges per key.
	Progress *ProgressConfig `yaml:"progress,omitempty"`

	// TraceContextBlock is the trace_context block (ADR 0154). It backs
	// the TraceContext() accessor and is named distinctly from it because
	// Go forbids a field and method sharing a name on the same type.
	TraceContextBlock *TraceContextConfig `yaml:"trace_context,omitempty"`

	// parent is the next layer in the fallback chain. Getters consult
	// parent when the local field is unset. Excluded from YAML
	// serialization so Marshal emits only locally-set values.
	parent PerRepoConfigReader `yaml:"-"`

	// legacyCreateIssues records that the parsed YAML carried the removed
	// top-level create_issues block, so validation can reject it instead
	// of silently ignoring it. It is never serialized.
	legacyCreateIssues bool `yaml:"-"`
}

// unmarshalPerRepo decodes per-repo config YAML into cfg and records a
// leftover create_issues block (see legacyCreateIssues).
func unmarshalPerRepo(data []byte, cfg *perRepoConfig) error {
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return err
	}
	has, err := hasLegacyCreateIssues(data)
	if err != nil {
		return err
	}
	cfg.legacyCreateIssues = has
	return nil
}

// hasLegacyCreateIssues reports whether the YAML carries the removed
// top-level create_issues key.
func hasLegacyCreateIssues(data []byte) (bool, error) {
	var probe struct {
		CreateIssues *yaml.Node `yaml:"create_issues"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return false, err
	}
	return probe.CreateIssues != nil, nil
}

const perRepoConfigHeader = `# fullsend per-repo configuration
# https://github.com/fullsend-ai/fullsend
#
# This file configures fullsend for per-repo installation mode.
# See https://fullsend.sh/docs/guides/infrastructure/layered-config-reference
`

// NewPerRepoConfig creates a new perRepoConfig with the given roles.
// The returned ConfigWriter provides read-write access to shared config
// fields; use PerRepoConfigReader type assertion for per-repo-specific
// methods.
func NewPerRepoConfig(roles []string, targetRepo string) PerRepoConfigWriter {
	if roles == nil {
		roles = DefaultAgentRoles()
	}
	cfg := &perRepoConfig{
		Version:                "1",
		Roles:                  roles,
		AllowedRemoteResources: DefaultAllowedRemoteResources(),
		parent:                 &perRepoDefaults{},
	}
	if targetRepo != "" {
		// The target repository itself is implicitly allowed by the
		// triage and retro post-scripts, so only the upstream
		// cross-repo permissions (retro proposals, triage prerequisites)
		// need explicit entries (#8218, #8504).
		cfg.Tracker = DefaultIssueTracking(TrackingProviderGitHub)
	}
	return cfg
}

// NewEmptyPerRepoOverlay creates an empty per-repo config suitable for
// use as a stub overlay when a preset base layer is provided. No roles,
// agents, or version are populated; the overlay inherits everything from
// the base layer via the parent fallback chain.
func NewEmptyPerRepoOverlay() PerRepoConfigWriter {
	return &perRepoConfig{
		parent: &perRepoDefaults{},
	}
}

// ParsePerRepoConfig parses YAML bytes into a PerRepoConfigReader.
func ParsePerRepoConfig(data []byte) (PerRepoConfigReader, error) {
	var cfg perRepoConfig
	if err := unmarshalPerRepo(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing per-repo config: %w", err)
	}
	cfg.parent = &perRepoDefaults{}
	return &cfg, nil
}

// ParsePerRepoConfigWriter parses YAML bytes into a PerRepoConfigWriter
// for callers that need to modify the config after parsing.
func ParsePerRepoConfigWriter(data []byte) (PerRepoConfigWriter, error) {
	var cfg perRepoConfig
	if err := unmarshalPerRepo(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing per-repo config: %w", err)
	}
	cfg.parent = &perRepoDefaults{}
	return &cfg, nil
}

// Marshal serializes the PerRepoConfig to YAML with a descriptive header.
func (c *perRepoConfig) Marshal() ([]byte, error) {
	body, err := yaml.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("marshaling per-repo config: %w", err)
	}
	return []byte(perRepoConfigHeader + string(body)), nil
}

// perRepoConfigMarshal is a shadow struct used by MarshalYAML to
// preserve the nil-vs-empty distinction for slice fields where nil
// (unset, inherit parent) and empty (explicitly no values) carry
// different semantics.
//
// With the plain []string + omitempty tag, yaml.v3 omits both nil
// and empty slices. Using *[]string means a nil pointer (unset)
// is omitted while a non-nil pointer to an empty slice is marshaled
// as an empty YAML sequence (e.g. `roles: []`,
// `allowed_remote_resources: []`).
type perRepoConfigMarshal struct {
	Version                string                      `yaml:"version,omitempty"`
	Forge                  string                      `yaml:"forge,omitempty"`
	Tracker                *TrackingConfig             `yaml:"tracker,omitempty"`
	KillSwitch             *bool                       `yaml:"kill_switch,omitempty"`
	Runtime                string                      `yaml:"runtime,omitempty"`
	KeepHistory            *bool                       `yaml:"keep_history,omitempty"`
	Roles                  *[]string                   `yaml:"roles,omitempty"`
	Agents                 []AgentEntry                `yaml:"agents,omitempty"`
	AllowedRemoteResources *[]string                   `yaml:"allowed_remote_resources,omitempty"`
	Authorization          *[]AuthorizationProvider    `yaml:"authorization,omitempty"`
	StatusNotifications    *StatusNotificationConfig   `yaml:"status_notifications,omitempty"`
	MintURL                string                      `yaml:"mint_url,omitempty"`
	Inference              *PerRepoInferenceConfig     `yaml:"inference,omitempty"`
	Models                 *ModelsConfig               `yaml:"models,omitempty"`
	Connections            map[string]SecretConnection `yaml:"connections,omitempty"`
	Secrets                map[string]SecretSource     `yaml:"secrets,omitempty"`
	EntitySources          map[string]EntitySource     `yaml:"entity_sources,omitempty"`
	Artifacts              *ArtifactsConfig            `yaml:"artifacts,omitempty"`
	Progress               *ProgressConfig             `yaml:"progress,omitempty"`
	TraceContext           *TraceContextConfig         `yaml:"trace_context,omitempty"`
}

// MarshalYAML implements yaml.Marshaler to preserve the nil-vs-empty
// distinction for Roles, AllowedRemoteResources, and Authorization
// through YAML roundtrips. nil (unset) is omitted so the field
// inherits from parent; an explicit empty slice is marshaled as an
// empty YAML sequence (e.g. `roles: []`, `allowed_remote_resources: []`,
// `authorization: []`).
func (c *perRepoConfig) MarshalYAML() (interface{}, error) {
	h := perRepoConfigMarshal{
		Version:             c.Version,
		Forge:               c.Forge,
		Tracker:             c.Tracker,
		KillSwitch:          c.KillSwitch,
		Runtime:             c.Runtime,
		KeepHistory:         c.KeepHistory,
		Agents:              c.Agents,
		StatusNotifications: c.Notifications,
		MintURL:             c.MintURL,
		TraceContext:        c.TraceContextBlock,
		Connections:         c.Connections,
		Secrets:             c.Secrets,
		EntitySources:       c.EntitySources,
	}
	// Only emit inference block when at least one field is set locally.
	if c.Inference != nil && *c.Inference != (PerRepoInferenceConfig{}) {
		h.Inference = c.Inference
	}
	if c.Models != nil && len(c.Models.Aliases) > 0 {
		h.Models = c.Models
	}
	if !c.Artifacts.IsZero() {
		h.Artifacts = c.Artifacts
	}
	if !c.Progress.IsZero() {
		h.Progress = c.Progress
	}
	if c.Roles != nil {
		h.Roles = &c.Roles
	}
	if c.AllowedRemoteResources != nil {
		h.AllowedRemoteResources = &c.AllowedRemoteResources
	}
	if c.Authorization != nil {
		h.Authorization = &c.Authorization
	}
	return &h, nil
}

// Validate checks the PerRepoConfig for structural correctness.
// Locally-set fields are validated; resolved values (e.g.,
// AllowedResources) are used where validation requires the full
// effective config.
func (c *perRepoConfig) Validate() error {
	if err := c.validateLocalFields(); err != nil {
		return err
	}
	if err := c.ValidateSecretSources(); err != nil {
		return err
	}
	// Entity-source references (connections, binding names) resolve on the
	// merged view; without a trusted configuration origin, native defaults
	// are checked where they are used.
	if _, err := ResolveEntityConfig(c, nil); err != nil {
		return err
	}
	// Agents are validated against the effective allowlist — the
	// resolved chain with fullsend's default prefixes ensured on a
	// non-empty result — the same list every command family that runs
	// or edits agents resolves through EffectiveAllowedResources, so a
	// config one of those commands accepts validates here too. An
	// explicit [] as the resolved value still denies all remote
	// resources.
	// The merged set is validated so an overlay entry that only tunes an
	// agent registered in the base layer sees that agent's source.
	return validateAgentEntries(c.AgentEntries(), EffectiveAllowedResources(c), true, true)
}

// ValidateGlobal runs Validate's checks except the agents[] entry
// validation, so a caller that validates agent entries itself (for
// example per agent, with ValidateAgentEntries) can still reject an
// invalid configuration file.
func (c *perRepoConfig) ValidateGlobal() error {
	return c.validateLocalFields()
}

// ValidateAuthorization checks the authorization: providers: known provider
// names, no duplicates, and the jira-only fields only on the jira provider.
// Validate runs it, and runtime config loaders (the jira-poll driver and
// harness dispatch) run it through ValidateRuntimeAuthorization, because
// they load config without calling Validate and a mistyped provider would
// otherwise be ignored while the permissive Jira defaults apply.
func (c *perRepoConfig) ValidateAuthorization() error {
	validAuthProviders := ValidAuthorizationProviders()
	seenProviders := make(map[string]bool, len(c.Authorization))
	for i, p := range c.Authorization {
		if !slices.Contains(validAuthProviders, p.Provider) {
			return fmt.Errorf("authorization[%d]: invalid provider %q: must be one of %s", i, p.Provider, strings.Join(validAuthProviders, ", "))
		}
		if seenProviders[p.Provider] {
			return fmt.Errorf("authorization[%d]: duplicate provider %q", i, p.Provider)
		}
		seenProviders[p.Provider] = true
		switch p.Provider {
		case AuthProviderJira:
			if p.Admin != nil {
				return fmt.Errorf("authorization[%d]: admin is only valid for provider %q", i, AuthProviderForgejo)
			}
			if err := validateJiraProvider(p); err != nil {
				return fmt.Errorf("authorization[%d]: %w", i, err)
			}
		case AuthProviderForgejo:
			if err := validateForgejoProvider(p); err != nil {
				return fmt.Errorf("authorization[%d]: %w", i, err)
			}
		default:
			if p.Write != nil || p.Triage != nil || p.Admin != nil || p.Labels != "" {
				return fmt.Errorf("authorization[%d]: write and triage are only valid for providers %q and %q, admin only for provider %q, and labels only for provider %q",
					i, AuthProviderJira, AuthProviderForgejo, AuthProviderForgejo, AuthProviderJira)
			}
		}
	}
	return nil
}

// ValidateRuntimeAuthorization runs the authorization provider checks on a
// config loaded with LoadConfig. Readers that do not carry authorization
// providers pass trivially.
func ValidateRuntimeAuthorization(r ConfigReader) error {
	if v, ok := r.(interface{ ValidateAuthorization() error }); ok {
		return v.ValidateAuthorization()
	}
	return nil
}

// validateLocalFields checks the fields that do not need a resolved
// parent chain: version, roles, tracker, runtime, trace_context,
// status_notifications, inference provider, authorization providers,
// and model aliases. It is split out of Validate so a repos.yaml config
// managed-configuration layer (ADR 0122) can be checked without pulling in
// the agent-allowlist / override-only-custom-agent checks below, which need
// information (the other repos.yaml config layers, config.base.yaml) that isn't
// resolved yet at every point a managed block is validated — see
// ValidateManagedLayer and ValidateMergedManaged.
func (c *perRepoConfig) validateLocalFields() error {
	// Version: empty means "inherit from parent"; non-empty must be "1".
	if c.Version != "" && c.Version != "1" {
		return fmt.Errorf("unsupported version %q: must be \"1\"", c.Version)
	}
	// Roles: nil means "inherit from parent"; non-nil (including empty)
	// is locally set and validated.
	if c.Roles != nil {
		valid := ValidRoles()
		seen := make(map[string]bool, len(c.Roles))
		for _, role := range c.Roles {
			if !slices.Contains(valid, role) {
				return fmt.Errorf("invalid role %q: must be one of %s", role, strings.Join(valid, ", "))
			}
			if seen[role] {
				return fmt.Errorf("duplicate role %q in roles", role)
			}
			seen[role] = true
		}
	}
	if c.legacyCreateIssues {
		return errLegacyCreateIssues
	}
	if err := validateTracking(c.Tracker); err != nil {
		return err
	}
	if rt := c.Runtime; rt != "" {
		validRuntimes := ValidRuntimes()
		if !slices.Contains(validRuntimes, rt) {
			return fmt.Errorf("invalid runtime %q: must be one of %s", rt, strings.Join(validRuntimes, ", "))
		}
	}
	if err := validateStatusNotifications(c.Notifications); err != nil {
		return err
	}
	if c.Inference != nil && c.Inference.Provider != "" {
		validProviders := ValidProviders()
		if !slices.Contains(validProviders, c.Inference.Provider) {
			return fmt.Errorf("invalid inference provider %q: must be one of %s", c.Inference.Provider, strings.Join(validProviders, ", "))
		}
	}
	if c.Inference != nil && c.Inference.Gateway != nil {
		if err := c.Inference.Gateway.Validate(); err != nil {
			return err
		}
	}
	if err := c.ValidateAuthorization(); err != nil {
		return err
	}
	// Connection references may resolve in another layer, so this checks
	// only this layer's own entries; Validate checks the merged view.
	if err := validateSecretSources(c.Connections, c.Secrets, false); err != nil {
		return err
	}
	if err := validateEntitySourceEntries(c.EntitySources); err != nil {
		return err
	}
	if err := validateAgentEntityBindings(c.Agents); err != nil {
		return err
	}
	if err := validateArtifacts(c.Artifacts); err != nil {
		return err
	}
	if err := validateProgress(c.Progress); err != nil {
		return err
	}
	if err := ValidateTraceContext(c.TraceContextBlock); err != nil {
		return err
	}
	// Validate the merged view, as ValidateAgentEntries does above: a bad
	// key in config.base.yaml must not slip through because the overlay
	// omits models:. Currently the parent chain never actually carries a
	// resolved config.base.yaml at any Validate call site (the overlay
	// file is validated via ValidateMergedManaged before it is written),
	// so this only ever sees this layer's own aliases — but it is safe to run
	// unconditionally: with no parent contribution there is nothing it
	// could wrongly reject.
	return ValidateModelAliases(c.ConfigModelAliases())
}

// ValidateManagedLayer validates a single repos.yaml managed-configuration
// layer (defaults.config, github.config, gitlab.config, or one
// repository's config block, ADR 0122) in isolation, before the layers are
// merged. It runs the same locally-set field checks as Validate, plus
// structural checks on this layer's own agent entries (name format,
// duplicate names, URL scheme and integrity hash) — but it does not
// check a URL agent against an allowlist (another layer may supply the
// allowed_remote_resources prefix) and does not require an override-only
// entry (no source) to name a compiled-in agent (it may tune a custom
// agent registered in config.base.yaml, which this layer cannot see).
// Those two checks run in ValidateMergedManaged once the layers are
// merged.
func ValidateManagedLayer(w PerRepoConfigWriter) error {
	c := asPerRepo(w)
	if c == nil {
		return nil
	}
	if err := c.validateLocalFields(); err != nil {
		return err
	}
	return validateAgentEntries(c.AgentEntries(), c.AllowedResources(), false, false)
}

// ValidateMergedManaged validates a repos.yaml managed configuration
// (ADR 0122) after defaults.config, the platform config, and the
// repository config have been merged (mergeManagedConfig). A URL-sourced
// agent entry is checked against the effective allowlist — the resolved
// list with fullsend's default prefixes ensured on a non-empty result,
// the same list every command family resolves through
// EffectiveAllowedResources; an explicit [] as the resolved value still
// denies all remote resources. Every writer reaching this function
// carries the perRepoDefaults terminal parent, so the accessor already
// resolves the defaults and the explicit call records the rule. A
// managed block that declares its list validates the same for the
// prefixes the merged managed blocks resolve once it is written and
// read through LayeredConfig; a prefix declared only in
// config.base.yaml or a config_base preset is not visible here, so
// validation is stricter than the read for that shape. A block that
// omits the key validates against the defaults alone and still
// inherits a base [] (deny-all) at LayeredConfig read time, which
// this validation cannot see. An override-only entry is still not required to name a
// compiled-in agent, since config.base.yaml — which may register the
// agent it tunes — is not layered on until the managed file is written
// and later read through LayeredConfig.
func ValidateMergedManaged(w PerRepoConfigWriter) error {
	c := asPerRepo(w)
	if c == nil {
		return nil
	}
	if err := c.validateLocalFields(); err != nil {
		return err
	}
	// The merged layers are written as one config.yaml, which holds one
	// harness: block per entry. Two blocks cannot be folded into one
	// without changing how they compose (a parent block's overlays would
	// apply above the child's top-level values), so only one managed layer
	// may set an agent's block.
	for _, a := range c.Agents {
		if len(a.inheritedHarness) > 0 {
			return fmt.Errorf("agents entry %q: harness: is set in more than one repos.yaml config layer (defaults, forge section, repository); set it in one of them", a.DerivedName())
		}
	}
	return validateAgentEntries(c.AgentEntries(), EffectiveAllowedResources(c), true, false)
}

// ValidateModelAliases checks a models.aliases map: every key is one of
// ValidModelAliasKeys, every value is a ValidModelRef, and no value is
// itself an alias key — the runtimes consult the alias table once, so
// `sonnet: opus` would reach the provider as the literal id "opus".
// Exported because the run path validates the effective (merged) map
// (nothing writes the block through the CLI, so Validate on the write
// paths alone would never see a hand-edited file).
func ValidateModelAliases(aliases map[string]string) error {
	validKeys := ValidModelAliasKeys()
	for key, val := range aliases {
		if !slices.Contains(validKeys, key) {
			return fmt.Errorf("models.aliases: unknown alias key %q: must be one of %s", key, strings.Join(validKeys, ", "))
		}
		if !ValidModelRef(val) {
			return fmt.Errorf("models.aliases.%s: invalid model reference %q: must be a model id or provider/id (segments of a-z, A-Z, 0-9, _, -, ., @ joined by /)", key, val)
		}
		// Case-insensitive, and on the id segment of a provider/id spec too:
		// "Opus" and "anthropic-vertex/opus" both pass ValidModelRef and
		// would otherwise reach the provider as the literal id "opus".
		idSegment := val
		if i := strings.LastIndex(val, "/"); i >= 0 {
			idSegment = val[i+1:]
		}
		if slices.ContainsFunc(validKeys, func(k string) bool { return strings.EqualFold(k, idSegment) }) {
			return fmt.Errorf("models.aliases.%s: value %q is the alias name %q, not a model id; aliases resolve once, so name the model id (or provider/id) directly", key, val, idSegment)
		}
	}
	return nil
}

// roleAliasHints maps common mistakes to the correct agent name,
// used in validation error messages.
var roleAliasHints = map[string]string{
	"coder": "code",
}
