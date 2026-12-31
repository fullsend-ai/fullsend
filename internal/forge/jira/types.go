// Package jira implements an HTTP client for the Jira Cloud REST API v3.
package jira

import (
	"encoding/json"
	"sort"
	"strings"
)

// Issue represents a Jira issue.
type Issue struct {
	ID     string      `json:"id"`
	Key    string      `json:"key"`
	Self   string      `json:"self"`
	Fields IssueFields `json:"fields"`
	// Properties holds the issue entity properties SearchIssues was asked
	// to return, keyed by property key. A property the issue does not have
	// is absent.
	Properties map[string]json.RawMessage `json:"properties,omitempty"`
}

// CreatedIssue is the response from POST /rest/api/3/issue.
type CreatedIssue struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Self string `json:"self"`
}

// IssueFields contains the standard fields of a Jira issue.
type IssueFields struct {
	Summary     string       `json:"summary"`
	Description any          `json:"description"` // ADF object or string
	Status      Status       `json:"status"`
	Labels      []string     `json:"labels"`
	Components  []Component  `json:"components,omitempty"`
	Reporter    User         `json:"reporter"`
	Creator     User         `json:"creator"`  // the account that created the issue; unlike Reporter, nobody can change it
	Assignee    User         `json:"assignee"` // zero value when unassigned (Jira returns null)
	Created     string       `json:"created"`
	Updated     string       `json:"updated"`
	Comment     *CommentPage `json:"comment,omitempty"`
	IssueType   *IssueType   `json:"issuetype,omitempty"`
	// Project is the issue's project. Its ID is the immutable Jira
	// container identity for trace binding; the key is display-only.
	Project *ProjectRef `json:"project,omitempty"`
	// Security is the issue's security level. Nil when the issue is
	// unrestricted (Jira omits or nulls the field).
	Security *SecurityLevel `json:"security,omitempty"`
	// Parent is the issue's parent (an epic, or the parent of a
	// sub-task); nil when it has none. GetIssue returns it; SearchIssues
	// does not request it.
	Parent *LinkedIssue `json:"parent,omitempty"`
	// IssueLinks are the issue's typed links to other issues. GetIssue
	// returns them; SearchIssues does not request them.
	IssueLinks []IssueLink `json:"issuelinks,omitempty"`

	// CustomFields holds the raw JSON value of every "customfield_*" key
	// in the fields object, keyed by field ID (e.g. "customfield_10875").
	// Custom field IDs and value shapes vary per Jira instance, so values
	// are kept verbatim rather than decoded into a fixed type. Populated
	// only by unmarshalling; it is not serialized back out.
	CustomFields map[string]json.RawMessage `json:"-"`
}

// customFieldPrefix is the prefix Jira uses for custom field IDs.
const customFieldPrefix = "customfield_"

// ProjectRef identifies a Jira project. ID is the immutable project
// database ID (the trace container identity); Key is the display key.
type ProjectRef struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

// SecurityLevel is a Jira issue security level. ID is stable; Name is
// the label shown in the UI.
type SecurityLevel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UnmarshalJSON decodes the standard fields and additionally collects
// every "customfield_*" key into CustomFields.
func (f *IssueFields) UnmarshalJSON(data []byte) error {
	type plain IssueFields // drops the method set to avoid recursion
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for k, v := range raw {
		if !strings.HasPrefix(k, customFieldPrefix) {
			continue
		}
		if p.CustomFields == nil {
			p.CustomFields = make(map[string]json.RawMessage)
		}
		p.CustomFields[k] = v
	}
	*f = IssueFields(p)
	return nil
}

// LinkedIssue is the abbreviated issue Jira embeds in an issue's parent
// and issuelinks fields.
type LinkedIssue struct {
	ID     string            `json:"id"`
	Key    string            `json:"key"`
	Fields LinkedIssueFields `json:"fields"`
}

// LinkedIssueFields holds the fields Jira embeds for a linked issue.
type LinkedIssueFields struct {
	Summary string `json:"summary"`
}

// IssueLink is one typed link on an issue. Exactly one of InwardIssue
// and OutwardIssue is set: OutwardIssue when this issue relates to it
// with Type.Outward (e.g. "blocks"), InwardIssue when it relates to this
// issue that way, so this issue is described by Type.Inward (e.g. "is
// blocked by").
type IssueLink struct {
	ID           string        `json:"id"`
	Type         IssueLinkType `json:"type"`
	InwardIssue  *LinkedIssue  `json:"inwardIssue,omitempty"`
	OutwardIssue *LinkedIssue  `json:"outwardIssue,omitempty"`
}

// IssueLinkType is the type of an issue link, e.g. Name "Blocks" with
// Outward "blocks" and Inward "is blocked by".
type IssueLinkType struct {
	Name    string `json:"name"`
	Inward  string `json:"inward"`
	Outward string `json:"outward"`
}

// Component is a component defined in a Jira project. An issue's
// components field holds references to the components of its project.
type Component struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// IssueType represents the type of a Jira issue (e.g. Bug, Story, Task).
type IssueType struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Subtask bool   `json:"subtask"`
	// HierarchyLevel is the type's level in the issue hierarchy: -1 for a
	// sub-task, 0 for standard work, 1 for an epic, and higher for levels
	// above epics. Nil when Jira did not report it.
	HierarchyLevel *int `json:"hierarchyLevel,omitempty"`
}

// Status represents the status of a Jira issue.
type Status struct {
	// ID is the status ID. Unlike the name, it does not change when an
	// administrator renames the status.
	ID             string         `json:"id,omitempty"`
	Name           string         `json:"name"`
	StatusCategory StatusCategory `json:"statusCategory"`
}

// StatusCategory groups statuses into broad categories.
// Key is one of "new", "indeterminate", or "done".
type StatusCategory struct {
	Key string `json:"key"`
}

// Comment represents a single comment on a Jira issue.
type Comment struct {
	ID   string `json:"id"`
	Body any    `json:"body"` // ADF object or string
	// Author is the account that originally created the comment;
	// UpdateAuthor is the account that last modified it (set by Jira on
	// edit). They differ when someone with Edit-All-Comments edits another
	// user's comment — the poller must attribute an edit-detected event to
	// the editor, not the author, to avoid running attacker-authored text
	// under the original author's role.
	Author       User   `json:"author"`
	UpdateAuthor User   `json:"updateAuthor"`
	Created      string `json:"created"`
	Updated      string `json:"updated"`
	// Properties holds entity properties when the comment was fetched
	// with ?expand=properties. Each property has a key and an arbitrary
	// JSON value. Properties are invisible to users in the Jira UI, so
	// they are used for sticky-comment marker storage instead of
	// embedding markers in visible ADF body text.
	Properties []CommentProperty `json:"properties,omitempty"`
}

// CommentProperty represents an entity property on a Jira comment.
// Properties are opaque key/value pairs stored alongside a comment
// that do not appear in the Jira UI.
type CommentProperty struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// CommentPage is a paginated list of comments.
type CommentPage struct {
	Comments   []Comment `json:"comments"`
	Total      int       `json:"total"`
	MaxResults int       `json:"maxResults"`
	StartAt    int       `json:"startAt"`
}

// ChangelogEntry represents a single changelog entry on a Jira issue.
type ChangelogEntry struct {
	ID      string       `json:"id"`
	Author  User         `json:"author"`
	Created string       `json:"created"`
	Items   []ChangeItem `json:"items"`
}

// ChangeItem describes a single field change within a changelog entry.
type ChangeItem struct {
	Field      string `json:"field"`
	From       string `json:"from"` // Stable ID of the previous value (e.g. status ID); survives renames
	To         string `json:"to"`   // Stable ID of the new value
	FromString string `json:"fromString"`
	ToString   string `json:"toString"`
}

// User represents a Jira user account.
type User struct {
	AccountID   string `json:"accountId"`
	Name        string `json:"name"` // Data Center/Server username; unset on Cloud. Unused today since this client only targets Cloud (see apiURL); kept for future Data Center support.
	DisplayName string `json:"displayName"`
	AccountType string `json:"accountType"` // "atlassian", "app", "customer"
	Active      bool   `json:"active"`
}

// SearchResult is the response from the POST /rest/api/3/search/jql endpoint.
// Uses cursor-based pagination (nextPageToken + isLast).
type SearchResult struct {
	Issues        []Issue `json:"issues"`
	NextPageToken string  `json:"nextPageToken,omitempty"`
	IsLast        bool    `json:"isLast"`
}

// EntityPropertyValue wraps a JSON value stored as a Jira entity property.
type EntityPropertyValue struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// ProjectRoleList is the response from GET /rest/api/3/project/{key}/role.
// It maps role names to their URLs.
// Example: {"Administrators": "https://.../role/10002", "Developers": "https://.../role/10001"}
type ProjectRoleList map[string]string

// ProjectRoleDetail is the response from GET /rest/api/3/project/{key}/role/{id}.
type ProjectRoleDetail struct {
	Name   string      `json:"name"`
	Actors []RoleActor `json:"actors"`
}

// RoleActor represents a member of a project role.
type RoleActor struct {
	ID          int             `json:"id"`
	DisplayName string          `json:"displayName"`
	Type        string          `json:"type"` // "atlassian-user-role-actor", "atlassian-group-role-actor"
	ActorUser   *RoleActorUser  `json:"actorUser,omitempty"`
	ActorGroup  *RoleActorGroup `json:"actorGroup,omitempty"`
}

// RoleActorUser contains the account ID of a role actor.
type RoleActorUser struct {
	AccountID string `json:"accountId"`
}

// RoleActorGroup identifies a group granted a project role directly
// (as opposed to an individual user).
type RoleActorGroup struct {
	GroupID string `json:"groupId"`
	Name    string `json:"name"`
}

// UserGroupInfo represents a group returned by GET /rest/api/3/user/groups.
// Used for per-actor role resolution that checks the actor's group
// memberships instead of enumerating all members of a role-assigned group.
type UserGroupInfo struct {
	Name    string `json:"name"`
	GroupID string `json:"groupId"`
	Self    string `json:"self"`
}

// ProjectRoleActors describes the direct users and group assignments for
// a project role without enumerating group members, so it is not subject
// to the group/member pagination cap.
type ProjectRoleActors struct {
	DirectUsers map[string]bool // accountIDs directly assigned to this role
	GroupIDs    []string        // group IDs assigned to this role
}

// ProjectRoleMembership is what one role-detail lookup found for an
// account: whether it is a direct user actor of the role, and the
// role's group actors, which may grant the account the role
// indirectly. Whether the account belongs to any of the groups is not
// resolved — that needs a separate per-user lookup these commands'
// callers cannot rely on — so a caller reporting on a non-direct
// member with groups present must say the account may still hold the
// role, not that it does not.
type ProjectRoleMembership struct {
	// Direct reports whether the account is an actor listed as a user.
	Direct bool
	// Groups are the role's group actors, in response order.
	Groups []RoleActorGroup
}

// GroupNames names the membership's group actors — each group's name,
// or its ID where the name is absent — sorted, for reporting.
func (m ProjectRoleMembership) GroupNames() []string {
	names := make([]string, 0, len(m.Groups))
	for _, g := range m.Groups {
		if g.Name != "" {
			names = append(names, g.Name)
		} else {
			names = append(names, g.GroupID)
		}
	}
	sort.Strings(names)
	return names
}

// changelogPage is the paginated response from the changelog API.
type changelogPage struct {
	Values     []ChangelogEntry `json:"values"`
	Total      int              `json:"total"`
	MaxResults int              `json:"maxResults"`
	StartAt    int              `json:"startAt"`
	IsLast     bool             `json:"isLast"`
}
