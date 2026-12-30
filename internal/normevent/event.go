// Package normevent defines forge-neutral NormalizedEvent types for harness
// CEL dispatch (ADR 0061). Schema: docs/normative/normalized-event/v1/.
package normevent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Event is a forge-neutral routing input for fullsend dispatch.
type Event struct {
	Repo       string     `json:"repo"`
	Entity     Entity     `json:"entity"`
	Transition Transition `json:"transition"`
	Actor      Actor      `json:"actor"`
	State      State      `json:"state"`
	Source     Source     `json:"source"`

	// TriggerActor is local evidence for trigger modes when the adapter
	// cannot use Actor (e.g. a reconstructed fork event). Nil uses Actor.
	// An unclassified actor must stay distinct from a legacy human default.
	// Never project this override into CEL, authorization or a child job.
	TriggerActor *Actor `json:"-"`
}

// EntityKind identifies work items, change proposals, or conversations.
// Threads are not a separate entity kind; reply association uses
// transition.comment.parent_id (ADR 0086).
type EntityKind string

const (
	EntityWorkItem       EntityKind = "work_item"
	EntityChangeProposal EntityKind = "change_proposal"
	EntityConversation   EntityKind = "conversation"
)

// Entity is the target work item, change proposal, or conversation.
type Entity struct {
	Kind                 EntityKind            `json:"kind"`
	ID                   int                   `json:"id"`
	Key                  string                `json:"key,omitempty"`
	URL                  string                `json:"url"`
	LinkedChangeProposal *LinkedChangeProposal `json:"linked_change_proposal,omitempty"`
}

// LinkedChangeProposal links a work item to an associated change proposal.
type LinkedChangeProposal struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

// TransitionKind is the semantic lifecycle transition.
type TransitionKind string

const (
	TransitionOpened          TransitionKind = "opened"
	TransitionReopened        TransitionKind = "reopened"
	TransitionEdited          TransitionKind = "edited"
	TransitionSynchronized    TransitionKind = "synchronized"
	TransitionUpdated         TransitionKind = "updated"
	TransitionClosed          TransitionKind = "closed"
	TransitionMerged          TransitionKind = "merged"
	TransitionMarkedReady     TransitionKind = "marked_ready"
	TransitionLabelChanged    TransitionKind = "label_changed"
	TransitionCommentAdded    TransitionKind = "comment_added"
	TransitionCommentEdited   TransitionKind = "comment_edited"
	TransitionCommentDeleted  TransitionKind = "comment_deleted"
	TransitionReviewSubmitted TransitionKind = "review_submitted"
)

// Transition describes what changed on the entity.
type Transition struct {
	Kind    TransitionKind `json:"kind"`
	Label   *LabelChange   `json:"label,omitempty"`
	Comment *Comment       `json:"comment,omitempty"`
	Review  *Review        `json:"review,omitempty"`
}

// LabelChange describes a label add/remove transition.
type LabelChange struct {
	Name   string `json:"name"`
	Action string `json:"action"` // added | removed
}

// Comment describes a comment_* transition.
// ID and ParentID are backend-native message ids (ADR 0086): GitHub comment
// id/node_id and normalized parent_id; Slack ts and thread_ts.
// For conversation comment events both are required; ParentID is always the
// thread-root id (equal to ID when this message is the root).
type Comment struct {
	ID          string `json:"id,omitempty"`
	ParentID    string `json:"parent_id,omitempty"`
	Command     string `json:"command,omitempty"`
	Body        string `json:"body"`
	Instruction string `json:"instruction,omitempty"`
}

// Review describes a review_submitted transition.
type Review struct {
	State      string `json:"state"`
	ReviewerID string `json:"reviewer_id"`
}

// ActorKind distinguishes humans from bots.
type ActorKind string

const (
	ActorHuman ActorKind = "human"
	ActorBot   ActorKind = "bot"
)

// ActorRole is the effective repository permission level (ADR 0054).
type ActorRole string

const (
	RoleAdmin    ActorRole = "admin"
	RoleMaintain ActorRole = "maintain"
	RoleWrite    ActorRole = "write"
	RoleTriage   ActorRole = "triage"
	RoleRead     ActorRole = "read"
	RoleNone     ActorRole = "none"
	RoleExternal ActorRole = "external"
)

// Actor is the user or service account that caused the transition.
//
// BotRole and RoleVerified are the additive ADR 0107 fields. BotRole is the
// provider-resolved canonical Fullsend role of a recognized bot; it is empty
// for humans and unrecognized bots. RoleVerified is nil when the adapter has
// not performed a lookup (legacy input, or the label exception where bot-role
// lookup is not applicable); for bots, true means the bot-role lookup
// completed (including a successful no-match) and false means it failed.
//
// IsEntityAuthor and IsEntityAssignee are best-effort routing facts, never
// authorization: anyone who can open an issue is its author, and anyone who
// can assign issues can assign themselves. IsEntityAssignee is optional in
// the v1 schema so producers that predate it stay valid, but it is always
// serialized here (false when unknown) so a CEL trigger such as
// `is_entity_author || is_entity_assignee` never reads a missing key.
type Actor struct {
	ID               string    `json:"id"`
	Kind             ActorKind `json:"kind"`
	Role             ActorRole `json:"role"`
	BotRole          string    `json:"bot_role,omitempty"`
	RoleVerified     *bool     `json:"role_verified,omitempty"`
	IsEntityAuthor   bool      `json:"is_entity_author"`
	IsEntityAssignee bool      `json:"is_entity_assignee"`
}

// State is a snapshot of entity metadata at event time.
type State struct {
	IssueType      *IssueType         `json:"issue_type,omitempty"`
	Labels         []string           `json:"labels"`
	ChangeProposal *ChangeProposal    `json:"change_proposal,omitempty"`
	Conversation   *ConversationState `json:"conversation,omitempty"`
}

// IssueType is the current work-item type supplied by the tracker.
// IDs are stable within an instance; names may be customized or renamed.
// The field names match issue_type in the normalized-entity v1 contract
// (normentity.IssueType), not the Jira wire format.
type IssueType struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsSubtask bool   `json:"is_subtask"`
}

// ConversationState is conversation-level metadata (ADR 0086).
type ConversationState struct {
	Category ConversationCategory `json:"category"`
}

// ConversationCategory is the exclusive category of a conversation.
type ConversationCategory struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name"`
	Slug   string `json:"slug,omitempty"`
	Format string `json:"format,omitempty"`
}

// ChangeProposal carries branch/repo context for PR/MR workloads.
type ChangeProposal struct {
	ID       int    `json:"id"`
	HeadRepo string `json:"head_repo"`
	BaseRepo string `json:"base_repo"`
	HeadRef  string `json:"head_ref"`
	BaseRef  string `json:"base_ref"`
	HeadSHA  string `json:"head_sha,omitempty"`
	AuthorID string `json:"author_id"`
	// AuthorKind classifies the change proposal's author as the poller
	// resolved it (#7421): "coder" — the configured fullsend coder
	// identity, "bot" — any other identity the poller's bot detection
	// classifies as a bot (the MR author's flag, the registered Poller
	// or Analyst identity, or the project access token username
	// pattern), "human" — everything else. The GitLab cron-poll and webhook
	// adapters set it; empty means the author's identity could not be
	// resolved (or a producer that never resolved it), and consumers
	// MUST treat that as unknown and fail closed for author-sensitive
	// gates, the same way nil change_proposal fails fork-sensitive gates.
	AuthorKind string `json:"author_kind,omitempty"`
	// AuthorRole is the change proposal author's project membership role
	// as the adapter resolved it (#7421), in Actor.Role's normalized
	// vocabulary (GitLab access levels map through it: Developer →
	// write). The GitLab cron-poll and webhook adapters are the only
	// adapters that populate it today, for every author they could
	// classify except the configured coder identity (exempt from the fix
	// gate's role check, matching GitHub's bot path); a confirmed
	// non-member resolves to none, and a lookup failure fails the
	// change-proposal state instead of emitting an unresolved value.
	// Empty/absent means a producer that did not resolve it, and
	// consumers treat the fullsend-fix label as that author's explicit
	// consent, the fail-closed default for unclassifiable authors. It is
	// a resolved routing fact, not authorization.
	AuthorRole string `json:"author_role,omitempty"`
	IsFork     bool   `json:"is_fork"`
}

// SourceSystem identifies event provenance.
type SourceSystem string

const (
	SystemGitHub   SourceSystem = "github"
	SystemGitLab   SourceSystem = "gitlab"
	SystemForgejo  SourceSystem = "forgejo"
	SystemJira     SourceSystem = "jira"
	SystemManual   SourceSystem = "manual"
	SystemSchedule SourceSystem = "schedule"
)

// Source describes the native forge event.
type Source struct {
	System    SourceSystem `json:"system"`
	RawType   string       `json:"raw_type"`
	RawAction string       `json:"raw_action,omitempty"`
	// EventID is the provider-native event identity, scoped to its entity.
	// Several events can share it: one Jira changelog entry can change
	// several labels.
	EventID string `json:"event_id,omitempty"`
	// OccurredAt is the provider event time in RFC3339Nano, when available.
	OccurredAt string `json:"occurred_at,omitempty"`
}

// ParseJSON unmarshals and validates a NormalizedEvent from JSON.
func ParseJSON(data []byte) (*Event, error) {
	var e Event
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, fmt.Errorf("parsing normalized event: %w", err)
	}
	if err := e.Validate(); err != nil {
		return nil, err
	}
	return &e, nil
}

// Validate checks required fields and cross-field consistency.
func (e *Event) Validate() error {
	if strings.TrimSpace(e.Repo) == "" {
		return fmt.Errorf("normalized event: repo is required")
	}
	if strings.Contains(e.Repo, "..") {
		return fmt.Errorf("normalized event: repo path must not contain '..'")
	}
	if e.Entity.Kind == "" {
		return fmt.Errorf("normalized event: entity.kind is required")
	}
	if e.Entity.ID < 1 {
		return fmt.Errorf("normalized event: entity.id must be >= 1")
	}
	if strings.TrimSpace(e.Entity.URL) == "" {
		return fmt.Errorf("normalized event: entity.url is required")
	}
	if e.Source.System == "" {
		return fmt.Errorf("normalized event: source.system is required")
	}
	if strings.TrimSpace(e.Source.RawType) == "" {
		return fmt.Errorf("normalized event: source.raw_type is required")
	}
	if utf8.RuneCountInString(e.Source.EventID) > 255 {
		return fmt.Errorf("normalized event: source.event_id exceeds 255 characters")
	}
	if e.Source.OccurredAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, e.Source.OccurredAt); err != nil || len(e.Source.OccurredAt) > 64 {
			return fmt.Errorf("normalized event: source.occurred_at must be RFC3339")
		}
	}
	if e.Transition.Kind == "" {
		return fmt.Errorf("normalized event: transition.kind is required")
	}
	if e.Actor.ID == "" {
		return fmt.Errorf("normalized event: actor.id is required")
	}
	if e.Actor.Role == "" {
		return fmt.Errorf("normalized event: actor.role is required")
	}
	if e.Actor.BotRole != "" {
		if e.Actor.Kind != ActorBot {
			return fmt.Errorf("normalized event: actor.bot_role is only valid when actor.kind is bot")
		}
		if e.Actor.RoleVerified == nil || !*e.Actor.RoleVerified {
			return fmt.Errorf("normalized event: actor.bot_role requires actor.role_verified to be true")
		}
	}
	if e.State.Labels == nil {
		return fmt.Errorf("normalized event: state.labels is required")
	}

	switch e.Transition.Kind {
	case TransitionLabelChanged:
		if e.Transition.Label == nil {
			return fmt.Errorf("normalized event: transition.label required for label_changed")
		}
		switch e.Transition.Label.Action {
		case "added", "removed":
		default:
			return fmt.Errorf("normalized event: transition.label.action must be added or removed")
		}
	case TransitionCommentAdded, TransitionCommentEdited, TransitionCommentDeleted:
		if e.Transition.Comment == nil {
			return fmt.Errorf("normalized event: transition.comment required for %s", e.Transition.Kind)
		}
	case TransitionReviewSubmitted:
		if e.Transition.Review == nil {
			return fmt.Errorf("normalized event: transition.review required for review_submitted")
		}
	}

	if e.Entity.Kind == EntityChangeProposal && e.Entity.LinkedChangeProposal != nil {
		return fmt.Errorf("normalized event: linked_change_proposal forbidden when entity.kind is change_proposal")
	}

	if e.Entity.Kind == EntityConversation {
		if e.State.Conversation == nil {
			return fmt.Errorf("normalized event: state.conversation required when entity.kind is conversation")
		}
		if strings.TrimSpace(e.State.Conversation.Category.Name) == "" {
			return fmt.Errorf("normalized event: state.conversation.category.name is required")
		}
		switch e.Transition.Kind {
		case TransitionCommentAdded, TransitionCommentEdited, TransitionCommentDeleted:
			if e.Transition.Comment == nil || strings.TrimSpace(e.Transition.Comment.ID) == "" {
				return fmt.Errorf("normalized event: transition.comment.id required for comment transitions on conversations")
			}
			if strings.TrimSpace(e.Transition.Comment.ParentID) == "" {
				return fmt.Errorf("normalized event: transition.comment.parent_id required for comment transitions on conversations")
			}
		}
	} else if e.State.Conversation != nil {
		return fmt.Errorf("normalized event: state.conversation forbidden when entity.kind is %s", e.Entity.Kind)
	}

	if e.State.ChangeProposal != nil && e.Entity.Kind == EntityWorkItem && e.Entity.LinkedChangeProposal == nil {
		return fmt.Errorf("normalized event: entity.linked_change_proposal required when state.change_proposal is set on work_item")
	}

	if e.Source.System == SystemJira {
		if e.Entity.Key == "" {
			return fmt.Errorf("normalized event: entity.key required when source.system is jira")
		}
		if !jiraWorkItemKeyPattern.MatchString(e.Entity.Key) {
			return fmt.Errorf("normalized event: entity.key %q is not a Jira work item key like PROJ-123 when source.system is jira", e.Entity.Key)
		}
	}

	return nil
}

// jiraWorkItemKeyPattern is the Jira work item key shape every dispatch
// consumer requires: fullsend run's identity resolution and the GitLab jira
// dispatch driver both refuse a key that does not match it, after the event
// was already dispatched. Validating the shape here means an adapter's
// Validate gate refuses a malformed key once, before dispatch (a Jira poll
// event with such a key is skipped like any invalid event instead of
// dispatching and failing downstream with the checkpoint held). The
// per-consumer copies of the pattern stay as defence in depth; they are
// byte-identical and must change together with this one:
// jiraWorkItemKeyPattern in internal/cli/run_workitem.go and
// jiraIssueKeyPattern in internal/poll/jira_dispatch.go.
var jiraWorkItemKeyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]+-[1-9][0-9]*$`)

// ToMap converts the event to a map for CEL evaluation.
func (e *Event) ToMap() (map[string]any, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// IsWriteAuthorized reports whether actor.role satisfies ADR 0054 dispatch gate.
func IsWriteAuthorized(role ActorRole) bool {
	switch role {
	case RoleAdmin, RoleMaintain, RoleWrite:
		return true
	default:
		return false
	}
}

// IsTriageAuthorized reports whether actor.role is at or above triage, the
// default threshold for observation agents (triage, review).
func IsTriageAuthorized(role ActorRole) bool {
	return role == RoleTriage || IsWriteAuthorized(role)
}

// MapGitHubPermission maps a GitHub base role to ActorRole. The GitHub client
// resolves custom repository roles to a base role before this mapping;
// unrecognized values map to RoleNone.
func MapGitHubPermission(roleName string) ActorRole {
	switch strings.ToLower(strings.TrimSpace(roleName)) {
	case "admin":
		return RoleAdmin
	case "maintain":
		return RoleMaintain
	case "write":
		return RoleWrite
	case "triage":
		return RoleTriage
	case "read":
		return RoleRead
	default:
		return RoleNone
	}
}

// MapGitLabAccessLevel maps a GitLab project membership access level to the
// normalized repository permission role used by the authorization contract.
func MapGitLabAccessLevel(accessLevel int) ActorRole {
	switch accessLevel {
	case 10: // Guest
		return RoleRead
	case 20: // Reporter
		return RoleTriage
	case 30: // Developer
		return RoleWrite
	case 40: // Maintainer
		return RoleMaintain
	case 50: // Owner
		return RoleAdmin
	default:
		return RoleNone
	}
}

// ComputeChangeProposalIsFork reports whether a change proposal is fork-based.
// Missing head or base repo metadata is treated as fork (fail-closed) so CEL
// guards like !event.state.change_proposal.is_fork stay trustworthy.
func ComputeChangeProposalIsFork(headRepo, baseRepo string) bool {
	if headRepo == "" || baseRepo == "" {
		return true
	}
	return !strings.EqualFold(headRepo, baseRepo)
}
