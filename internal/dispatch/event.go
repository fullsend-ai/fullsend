package dispatch

// NormalizedEvent is the forge-neutral routing input for dispatch and
// harness CEL trigger evaluation. See docs/normative/normalized-event/v1/.
// This type intentionally uses plain strings (not typed enums) to keep
// the dispatch package free of normevent dependencies; the poll layer
// is the only producer, and child pipelines consume JSON.
type NormalizedEvent struct {
	Repo       string     `json:"repo"`
	Entity     Entity     `json:"entity"`
	Transition Transition `json:"transition"`
	Actor      Actor      `json:"actor"`
	State      State      `json:"state"`
	Source     Source     `json:"source"`
}

// Entity identifies the work item or change proposal the event acts on.
type Entity struct {
	Kind                 string                `json:"kind"`
	ID                   int                   `json:"id"`
	URL                  string                `json:"url"`
	Key                  string                `json:"key,omitempty"`
	LinkedChangeProposal *LinkedChangeProposal `json:"linked_change_proposal,omitempty"`
}

// LinkedChangeProposal links a work_item entity to its associated change proposal.
type LinkedChangeProposal struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

// Transition describes the lifecycle event that occurred.
type Transition struct {
	Kind    string             `json:"kind"`
	Label   *TransitionLabel   `json:"label,omitempty"`
	Comment *TransitionComment `json:"comment,omitempty"`
	Review  *TransitionReview  `json:"review,omitempty"`
}

// TransitionLabel carries label change details (kind == "label_changed").
type TransitionLabel struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

// TransitionComment carries comment details (kind == "comment_added").
type TransitionComment struct {
	Command     string `json:"command,omitempty"`
	Body        string `json:"body"`
	Instruction string `json:"instruction,omitempty"`
}

// TransitionReview carries review details (kind == "review_submitted").
type TransitionReview struct {
	State      string `json:"state"`
	ReviewerID string `json:"reviewer_id"`
}

// Actor identifies who triggered the event.
type Actor struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	Role             string `json:"role"`
	IsEntityAuthor   bool   `json:"is_entity_author"`
	IsEntityAssignee bool   `json:"is_entity_assignee"`

	// ModeKind is the actor classification trigger modes consult. It is local
	// to routing and never serialized. Empty means "use Kind"; ModeKindUnknown
	// means the poller could not establish whether the actor is human or bot.
	ModeKind string `json:"-"`
}

// ModeKindUnknown marks an Actor whose human/bot classification could not be
// established from registered identities or authoritative user metadata.
const ModeKindUnknown = "unknown"

// RoleLevel returns the numeric level for a normalized role string.
// The hierarchy is: none(0) < read(1) < triage(2) < write(3) < maintain(4) < admin(5).
// Unknown roles return 0.
func RoleLevel(role string) int {
	switch role {
	case "read":
		return 1
	case "triage":
		return 2
	case "write":
		return 3
	case "maintain":
		return 4
	case "admin":
		return 5
	default:
		return 0
	}
}

// HasRole reports whether actorRole meets or exceeds the required role level.
// Returns false if required is not a recognized role string, so a typo
// in the required parameter fails closed rather than silently passing.
func HasRole(actorRole, required string) bool {
	reqLevel := RoleLevel(required)
	if reqLevel == 0 {
		return false
	}
	return RoleLevel(actorRole) >= reqLevel
}

// State captures the entity's state at event time.
// ChangeProposal is nil when MR metadata is unavailable (e.g.,
// fast-poll mode or failed project-path resolution). Routers MUST
// treat nil as "unknown" and deny fork-sensitive stages by default.
type State struct {
	Labels         []string             `json:"labels"`
	ChangeProposal *ChangeProposalState `json:"change_proposal,omitempty"`
}

// ChangeProposalState carries MR/PR metadata needed by stages.
type ChangeProposalState struct {
	ID       int    `json:"id"`
	HeadRepo string `json:"head_repo"`
	BaseRepo string `json:"base_repo"`
	HeadRef  string `json:"head_ref"`
	BaseRef  string `json:"base_ref"`
	HeadSHA  string `json:"head_sha,omitempty"`
	AuthorID string `json:"author_id"`
	IsFork   bool   `json:"is_fork"`
	// AuthorKind classifies the change proposal's author as the poller
	// resolved it (#7421): "coder" — the configured fullsend coder
	// identity, "bot" — any other identity the poller's bot detection
	// classifies as a bot (the MR author's flag, the registered Poller
	// or Analyst identity, or the project access token username
	// pattern), "human" — everything else. The GitLab cron-poll and webhook
	// adapters set it; empty means the author's identity could not be
	// resolved (or a producer that never resolved it), and routers MUST
	// treat that as unknown and fail closed for author-sensitive gates,
	// the same way nil ChangeProposal fails fork-sensitive gates.
	AuthorKind string `json:"author_kind,omitempty"`
	// AuthorRole is the MR author's project membership role as the poller
	// resolved it (#7421), in Actor.Role's normalized vocabulary (GitLab
	// access levels map through it: Developer → write). The GitLab
	// cron-poll and webhook adapters resolve it for every author they
	// could classify except the configured coder identity (exempt from
	// the fix gate's role check, matching GitHub's bot path) and map a
	// confirmed non-member to none — an author removed from the project,
	// the case the gate exists for; a lookup failure fails the whole
	// change-proposal state instead of emitting an unresolved value, so
	// empty means a producer that did not resolve it, and the router
	// treats the fullsend-fix label as that author's explicit consent
	// exactly as it does for an unclassifiable author. It is a resolved
	// routing fact, not authorization.
	AuthorRole string `json:"author_role,omitempty"`
}

// Source records event provenance.
type Source struct {
	System    string `json:"system"`
	RawType   string `json:"raw_type"`
	RawAction string `json:"raw_action,omitempty"`
}

// EventRouter routes a NormalizedEvent to zero or more stage names.
type EventRouter interface {
	Route(event *NormalizedEvent) ([]string, error)
}

// ReasonRouter is optionally implemented by an EventRouter that can say
// why an event routed to no stages. RouteWithReason returns the same
// stages and error as Route, plus a short human-readable reason that is
// non-empty only when no stage was selected. Callers use it for logging
// only; it must not change the routing decision.
type ReasonRouter interface {
	RouteWithReason(event *NormalizedEvent) (stages []string, reason string, err error)
}
