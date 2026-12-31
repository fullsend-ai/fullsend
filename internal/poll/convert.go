package poll

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

var errMissingMRCloserIdentity = errors.New("closed merge request has no closer identity")
var errMissingMRMergerIdentity = errors.New("merged merge request has no merger identity")

// toNormalizedEvent converts a RoutableEvent into a dispatch.NormalizedEvent
// suitable for stage matching and dispatch. The returned int is the resolved
// numeric actor ID (e.g. from the label-events API for issue_label events).
func (p *Poller) toNormalizedEvent(ctx context.Context, event RoutableEvent) (dispatch.NormalizedEvent, int, error) {
	ne := dispatch.NormalizedEvent{
		Repo: p.projectPath,
		Source: dispatch.Source{
			System:    "gitlab",
			RawType:   mapRawType(event.Type),
			RawAction: mapRawAction(event),
		},
		Entity: dispatch.Entity{
			Kind: entityKind(event.Type),
			ID:   event.IID,
			URL:  entityURL(p.gitlabURL, p.projectPath, event.Type, event.IID),
		},
		Transition: dispatch.Transition{
			Kind: translateEventType(event),
		},
		State: dispatch.State{
			Labels: event.Labels,
		},
	}

	// Populate transition details based on event type.
	switch event.Type {
	case "issue_label":
		if event.ChangedLabel != "" {
			ne.Transition.Label = &dispatch.TransitionLabel{
				Name:   event.ChangedLabel,
				Action: "added",
			}
		}
	case "issue_note", "mr_note":
		cmd, instruction := extractCommand(event.NoteBody)
		ne.Transition.Comment = &dispatch.TransitionComment{
			Body:        truncate(event.NoteBody, 4096),
			Command:     cmd,
			Instruction: truncate(instruction, 4096),
		}
	}

	// Resolve actor identity.
	var authorID int
	var actorLogin string
	var isBot bool
	// flagBot is the authoritative bot flag alone. Unlike isBot it excludes
	// the project-access-token username heuristic, which a human with a
	// matching username would satisfy, so trigger modes do not trust it.
	flagBot := event.IsBot

	switch event.Type {
	case "issue_note", "mr_note":
		authorID = event.NoteAuthorID
		actorLogin = event.NoteAuthorLogin
		isBot = event.IsBot || (p.botUserID != 0 && event.NoteAuthorID == p.botUserID) || p.isAnalystAuthor(event.NoteAuthorID) || isProjectAccessTokenBot(event.NoteAuthorLogin)
	case "issue_label":
		if event.ChangedLabel != "" {
			if event.NoteAuthorID != 0 && event.NoteAuthorLogin != "" {
				// The webhook builder already bound this actor to the
				// validated label transition. Do not re-resolve it from a
				// second label-event snapshot, which could name a different
				// actor. Poll discovery presets them from the same label-event
				// snapshot that supplied LabelEventID, and a pending-label
				// handoff (PendingLabel) restores the actor bound to that
				// exact occurrence.
				authorID = event.NoteAuthorID
				actorLogin = event.NoteAuthorLogin
				isBot = event.IsBot || (p.botUserID != 0 && authorID == p.botUserID) || isProjectAccessTokenBot(actorLogin)
			} else {
				la, err := p.resolveLabelAuthor(ctx, event.IID, event.ChangedLabel, event.LabelEventID)
				if err != nil {
					return dispatch.NormalizedEvent{}, 0, fmt.Errorf("resolve label author: %w", err)
				}
				authorID = la.ID
				actorLogin = la.Username
				flagBot = la.IsBot
				isBot = la.IsBot || (p.botUserID != 0 && la.ID == p.botUserID) || isProjectAccessTokenBot(la.Username)
			}
		}
	case "issue_event":
		authorID = event.NoteAuthorID
		actorLogin = event.NoteAuthorLogin
		isBot = event.IsBot || (p.botUserID != 0 && authorID == p.botUserID) || isProjectAccessTokenBot(actorLogin)
	case "mr_event":
		authorID = event.NoteAuthorID
		switch event.Action {
		case "opened", "synchronized":
			actorLogin = event.NoteAuthorLogin
			if actorLogin == "" {
				actorLogin = event.MRAuthorLogin
			}
			if authorID == 0 {
				authorID = event.MRAuthorID
			}
			isBot = event.IsBot || (p.botUserID != 0 && authorID == p.botUserID) || isProjectAccessTokenBot(actorLogin)
		case "closed":
			actorLogin = event.NoteAuthorLogin
			if authorID == 0 || actorLogin == "" {
				return dispatch.NormalizedEvent{}, 0, errMissingMRCloserIdentity
			}
			isBot = event.IsBot || (p.botUserID != 0 && authorID == p.botUserID) || isProjectAccessTokenBot(actorLogin)
		default:
			actorLogin = event.MergedByLogin
			if authorID == 0 || actorLogin == "" {
				return dispatch.NormalizedEvent{}, 0, errMissingMRMergerIdentity
			}
			isBot = event.IsBot || (p.botUserID != 0 && event.NoteAuthorID == p.botUserID) || isProjectAccessTokenBot(event.MergedByLogin)
		}
	}

	if authorID == 0 || actorLogin == "" {
		return dispatch.NormalizedEvent{}, 0, fmt.Errorf("unresolvable actor")
	}

	// Bot-applied labels are the designed stage-handoff mechanism
	// (triage → code, review → fix). ADR 0067 filters bot-authored
	// comments to prevent re-trigger loops; it does not apply to
	// labels. Loop prevention for labels is handled by persisted
	// label-state diffing and dispatch-key dedup in poll.go.
	actorKind := "human"
	if isBot {
		actorKind = "bot"
	}

	role, err := p.resolveActorRole(ctx, authorID)
	if err != nil {
		return dispatch.NormalizedEvent{}, 0, err
	}
	ne.Actor = dispatch.Actor{
		ID:   actorLogin,
		Kind: actorKind,
		Role: role,
	}
	modeKind, err := p.resolveModeActorKind(ctx, authorID, flagBot)
	if err != nil {
		return dispatch.NormalizedEvent{}, 0, err
	}
	ne.Actor.ModeKind = modeKind

	// Best-effort: determine if the actor authored, or is assigned to, the
	// entity.
	ne.Actor.IsEntityAuthor, ne.Actor.IsEntityAssignee = p.entityRelation(ctx, event, authorID)

	// For MR events, populate ChangeProposalState.
	if event.Type == "mr_note" || event.Type == "mr_event" {
		cpState, err := p.buildChangeProposalState(ctx, event)
		if err != nil {
			// A synchronized event routes only with a known same-project
			// origin, and a marker note is the fix gate's input, so a
			// lookup failure must fail the event (recording the failure
			// and holding the watermark for retry) rather than be
			// silently routed to no stages and consumed — the same
			// fail-the-event rule resolveActorRole's caller applies. An
			// unreadable fork source does not reach here: it yields a
			// fork state. An mr_note whose command is /fs-fix-stop is the one
			// exception: the router authorizes and applies the kill
			// switch before the fork/origin gate, so it must not depend
			// on this lookup — the note routes with no change-proposal
			// state, as it did before the #7421 gate, and every other
			// note (markers included) still fails the event here.
			if (event.Type == "mr_note" && !isFixStopCommand(event.NoteBody)) ||
				(event.Type == "mr_event" && event.Action == "synchronized") {
				return dispatch.NormalizedEvent{}, 0, fmt.Errorf("build change proposal state: %w", err)
			}
			log.Printf("WARNING: buildChangeProposalState for %s IID %d: %v", event.Type, event.IID, err)
		} else {
			ne.State.ChangeProposal = cpState
		}
	}

	return ne, authorID, nil
}

// actorKindConsumer is implemented by a router that reads the resolved actor
// classification (ne.Actor.ModeKind).
type actorKindConsumer interface {
	NeedsActorKind() bool
}

// resolveModeActorKind classifies the actor for trigger modes. The normalized
// Kind defaults to human whenever GitLab omits a nested bot flag, so a human
// result is only trusted after the authoritative user record confirms it. A
// registered identity (the poller itself, the Coder, or the Analyst) or an
// authoritative bot flag (flagBot) is a bot; the username heuristic is not
// authoritative and is never passed in. A failed user lookup (rate limit, 5xx,
// network error) is returned, not downgraded to unknown: the caller fails the
// event so it is retried next cycle, mirroring resolveActorRole and
// enrichIssueOpenBot. Otherwise a transient failure would make the router skip
// the event (when only one of the human and bot modes is on) and the poller
// would consume it with no retry. It returns "" (no override) when no router
// consults the classification.
func (p *Poller) resolveModeActorKind(ctx context.Context, authorID int, flagBot bool) (string, error) {
	c, ok := p.router.(actorKindConsumer)
	if !ok || !c.NeedsActorKind() {
		return "", nil
	}
	if flagBot || (p.botUserID != 0 && authorID == p.botUserID) || p.isAnalystAuthor(authorID) ||
		(p.opts.CoderUserID != 0 && authorID == p.opts.CoderUserID) {
		return "bot", nil
	}
	isBot, err := p.client.GetUserBot(ctx, authorID)
	if err != nil {
		return "", fmt.Errorf("classify actor %d for trigger modes: %w", authorID, err)
	}
	if isBot {
		return "bot", nil
	}
	return "human", nil
}

// translateEventType maps a RoutableEvent to a NormalizedEvent
// transition kind.
func translateEventType(event RoutableEvent) string {
	switch event.Type {
	case "issue_label":
		return "label_changed"
	case "issue_note":
		return "comment_added"
	case "mr_note":
		return "comment_added"
	case "mr_event":
		switch event.Action {
		case "opened":
			return "opened"
		case "closed":
			return "closed"
		case "synchronized":
			return "synchronized"
		default:
			return "merged"
		}
	case "issue_event":
		// Issue lifecycle events come from the webhook builder
		// (webhook.go), which admits just these two actions, and from
		// poll discovery, which recovers missed opens.
		return event.Action
	default:
		return event.Type
	}
}

// resolveLabelAuthor determines who applied a label by inspecting the
// resource label events API for the issue. When eventID is non-zero the
// actor is taken from exactly that add event, never from a later
// remove/re-add of the same label.
func (p *Poller) resolveLabelAuthor(ctx context.Context, issueIID int, labelName string, eventID int) (LabelAuthor, error) {
	events, err := p.client.ListResourceLabelEvents(ctx, p.owner, p.repo, issueIID)
	if err != nil {
		return LabelAuthor{}, fmt.Errorf("list resource label events: %w", err)
	}

	if eventID != 0 {
		for _, e := range events {
			if e.ID == eventID && e.Action == "add" && e.Label.Name == labelName {
				return LabelAuthor{
					ID:       e.User.ID,
					Username: e.User.Username,
					IsBot:    e.User.Bot,
				}, nil
			}
		}
		return LabelAuthor{}, fmt.Errorf("no add event %d found for label %q on issue %d", eventID, labelName, issueIID)
	}

	// Iterate in reverse to find the most recent "add" event for the label.
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Action == "add" && e.Label.Name == labelName {
			return LabelAuthor{
				ID:       e.User.ID,
				Username: e.User.Username,
				IsBot:    e.User.Bot,
			}, nil
		}
	}

	return LabelAuthor{}, fmt.Errorf("no add event found for label %q on issue %d", labelName, issueIID)
}

// resolveActorRole maps a GitLab project member's access level to a
// normalized role string.
//
// Only a confirmed non-member (forge.ErrNotFound) maps to "none". Any other
// lookup failure (network error, rate limit, 5xx) is returned so the caller
// treats the event as unresolved and retries it, instead of routing it as an
// unprivileged actor and then resolving (and clearing) a pending handoff.
func (p *Poller) resolveActorRole(ctx context.Context, userID int) (string, error) {
	level, err := p.client.GetMemberAccessLevel(ctx, p.owner, p.repo, userID)
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			log.Printf("WARNING: resolveActorRole for user %d: not a project member (role none)", userID)
			return "none", nil
		}
		return "", fmt.Errorf("resolve role for user %d: %w", userID, err)
	}

	return string(normevent.MapGitLabAccessLevel(level)), nil
}

// extractCommand parses a note body for a /fs- slash command. It returns
// the command token and the remaining instruction text. If no slash command
// is found, both return values are empty strings.
func extractCommand(body string) (command, instruction string) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", ""
	}

	firstLine := strings.SplitN(trimmed, "\n", 2)[0]
	tokens := strings.Fields(firstLine)
	if len(tokens) == 0 {
		return "", ""
	}

	if !strings.HasPrefix(tokens[0], "/fs-") {
		return "", ""
	}

	raw := tokens[0]
	command = strings.TrimRight(raw, ".,;:!?")

	// Instruction is everything after the raw token in the full body.
	after := strings.TrimSpace(trimmed[len(raw):])
	return command, after
}

// isFixStopCommand reports whether an MR note's parsed command is
// /fs-fix-stop. The router applies that one command before the
// fork/origin gate, authorized by the commenting actor's own role, so
// toNormalizedEvent lets the note through with no change-proposal
// state when the state's lookups fail: the kill switch must not depend
// on metadata it does not use. The router still requires the note body
// to be exactly the command.
func isFixStopCommand(body string) bool {
	cmd, _ := extractCommand(body)
	return cmd == "/fs-"+dispatch.FixStopStage
}

func mapRawType(eventType string) string {
	switch eventType {
	case "issue_label", "issue_note", "issue_event":
		return "issues"
	case "mr_note", "mr_event":
		return "merge_request"
	default:
		return eventType
	}
}

func mapRawAction(event RoutableEvent) string {
	switch event.Type {
	case "issue_label":
		return "labeled"
	case "issue_note", "mr_note":
		return "commented"
	case "mr_event":
		switch event.Action {
		case "opened":
			return "opened"
		case "closed":
			return "closed"
		case "synchronized":
			return "synchronized"
		default:
			return "merged"
		}
	case "issue_event":
		return event.Action
	default:
		return ""
	}
}

// entityKind returns the Entity.Kind based on the event type.
func entityKind(eventType string) string {
	switch eventType {
	case "issue_label", "issue_note", "issue_event":
		return "work_item"
	case "mr_note", "mr_event":
		return "change_proposal"
	default:
		return "work_item"
	}
}

// entityURL constructs the full URL for the entity on the GitLab instance.
func entityURL(gitlabURL, projectPath, eventType string, iid int) string {
	base := strings.TrimRight(gitlabURL, "/") + "/" + projectPath
	switch eventType {
	case "issue_label", "issue_note", "issue_event":
		return base + "/-/issues/" + strconv.Itoa(iid)
	case "mr_note", "mr_event":
		return base + "/-/merge_requests/" + strconv.Itoa(iid)
	default:
		return base + "/-/issues/" + strconv.Itoa(iid)
	}
}

// entityRelation determines whether the actor is the author of the entity
// and whether the actor is one of its current assignees. Issues share one
// GetIssue call; MRs read the author and assignees carried on the event from
// the MR object. It is best-effort: either result is false when it cannot be
// determined.
func (p *Poller) entityRelation(ctx context.Context, event RoutableEvent, actorID int) (isAuthor, isAssignee bool) {
	switch event.Type {
	case "issue_label", "issue_note", "issue_event":
		issue, err := p.client.GetIssue(ctx, p.owner, p.repo, event.IID)
		if err != nil {
			return false, false
		}
		return issue.Author.ID == actorID, containsID(userIDs(issue.Assignees), actorID)
	case "mr_note", "mr_event":
		return event.MRAuthorID != 0 && event.MRAuthorID == actorID, containsID(event.MRAssigneeIDs, actorID)
	default:
		return false, false
	}
}

// userIDs returns the non-zero IDs of refs, or nil when there are none.
func userIDs(refs []UserRef) []int {
	var ids []int
	for _, r := range refs {
		if r.ID != 0 {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// containsID reports whether id is a non-zero member of ids.
func containsID(ids []int, id int) bool {
	return id != 0 && slices.Contains(ids, id)
}

// buildChangeProposalState populates the ChangeProposalState for MR events
// by resolving project paths from project IDs.
//
// A fork the poller cannot read (typically a contributor's private fork)
// answers the source-project lookup with 404 or 403. Whether the MR is a
// fork is already known from the MR's own source and target project IDs,
// so when both are set and differ, that answer yields a fork state with an
// empty HeadRepo instead of an error: the router then treats the MR like
// any other fork (review allowed, write stages denied). Nothing on the
// review path reads the head repo path. Every other failure, and a zero
// source or target ID, still fails closed.
func (p *Poller) buildChangeProposalState(ctx context.Context, event RoutableEvent) (*dispatch.ChangeProposalState, error) {
	headRepo, err := p.client.GetProjectPath(ctx, event.MRSource)
	if err != nil {
		knownFork := event.MRSource != 0 && event.MRTarget != 0 && event.MRSource != event.MRTarget
		if !knownFork || !(errors.Is(err, forge.ErrNotFound) || errors.Is(err, forge.ErrForbidden)) {
			return nil, fmt.Errorf("resolve head repo: %w", err)
		}
		log.Printf("WARNING: source project %d of MR !%d is not readable (%v); treating it as a fork with an unknown head repo", event.MRSource, event.IID, err)
		headRepo = ""
	}

	baseRepo, err := p.client.GetProjectPath(ctx, event.MRTarget)
	if err != nil {
		return nil, fmt.Errorf("resolve base repo: %w", err)
	}

	authorRole, err := p.mrAuthorRole(ctx, event)
	if err != nil {
		return nil, err
	}

	return &dispatch.ChangeProposalState{
		ID:         event.IID,
		HeadRepo:   headRepo,
		BaseRepo:   baseRepo,
		HeadRef:    event.SourceBranch,
		BaseRef:    event.TargetBranch,
		HeadSHA:    p.changeProposalHeadSHA(ctx, event),
		AuthorID:   event.MRAuthorLogin,
		AuthorKind: p.mrAuthorKind(event),
		AuthorRole: authorRole,
		IsFork:     event.MRSource == 0 || event.MRTarget == 0 || event.MRSource != event.MRTarget,
	}, nil
}

// mrAuthorKind classifies the MR author for the router's fullsend-fix
// opt-in gate (#7421), plumbed like IsFork: the poller resolves (the MR
// author identity against the registered role identities and the
// author's bot flag from the MR object), the normalized state carries
// (ChangeProposalState.AuthorKind), the router decides. The registered
// Coder identity is dispatch.AuthorKindCoder — the one author class
// exempt from the label gate, matching GitHub's
// check-fix-eligibility.sh, matched by ID before any bot signal so a
// flagged Coder stays "coder". Any other author the poller's bot
// detection classifies as a bot is "bot": the MR author's bot flag, the
// registered Poller or Analyst identity by ID, or the project access
// token username pattern — isBotEvent's signals, because the nested
// author object can omit the bot flag on any bot, per instance (the gap
// client.go's GetUserBot and enrichIssueOpenBot document). Everything
// else is "human": the residual case is a third-party bot on such an
// instance whose username defeats the access-token pattern, which errs
// on the side the gate already restricts. A missing author ID is ""
// (unknown), which the router fails closed.
func (p *Poller) mrAuthorKind(event RoutableEvent) string {
	if event.MRAuthorID == 0 {
		return ""
	}
	if p.opts.CoderUserID != 0 && event.MRAuthorID == p.opts.CoderUserID {
		return dispatch.AuthorKindCoder
	}
	if event.MRAuthorBot ||
		(p.botUserID != 0 && event.MRAuthorID == p.botUserID) ||
		p.isAnalystAuthor(event.MRAuthorID) ||
		isProjectAccessTokenBot(event.MRAuthorLogin) {
		return "bot"
	}
	return "human"
}

// mrAuthorRole resolves the MR author's project membership role for the
// router's fullsend-fix opt-in gate (#7421) by delegating to
// resolveActorRole after the gate's two guards, so both lookups share one
// resolution chain: the poller resolves (the author's project access
// level), the normalized state carries it
// (ChangeProposalState.AuthorRole), the router decides. The configured
// coder identity skips the lookup — the router exempts it from the label
// and role gates, matching GitHub's bot path, and the lookup must not be
// able to fail the coder's own review→fix loop. A missing author ID also
// returns "" (unknown): the router keeps the fullsend-fix label as that
// author's explicit consent, the same fail-closed default an empty
// AuthorKind gets. A confirmed non-member (forge.ErrNotFound) resolves to
// "none" — an author removed from the project, the case the gate exists
// for. Any other lookup failure propagates out of buildChangeProposalState
// and fails the event, mirroring resolveActorRole: the marker never
// dispatches on an unresolved role (fail closed), instead of routing as a
// role the author may not hold.
func (p *Poller) mrAuthorRole(ctx context.Context, event RoutableEvent) (string, error) {
	if event.MRAuthorID == 0 {
		return "", nil
	}
	if p.opts.CoderUserID != 0 && event.MRAuthorID == p.opts.CoderUserID {
		return "", nil
	}
	return p.resolveActorRole(ctx, event.MRAuthorID)
}

// changeProposalHeadSHA returns the head commit for an MR event's
// change_proposal state. Discovery normally sets it: a synchronized event
// from its diff version, every other MR event from the MR's sha. When an
// event reaches here without one, the MR is read once more for its sha.
// A synchronized event is never filled this way: its head keys the event
// and must stay the diff-version head. A failed lookup is logged and leaves
// the SHA empty (omitted from the event) rather than failing the event.
func (p *Poller) changeProposalHeadSHA(ctx context.Context, event RoutableEvent) string {
	if event.HeadSHA != "" || event.Action == "synchronized" {
		return event.HeadSHA
	}
	mr, err := p.client.GetMergeRequest(ctx, p.owner, p.repo, event.IID)
	if err != nil {
		log.Printf("WARNING: get MR !%d for head SHA of %s: %v (head_sha left empty)", event.IID, event.Type, err)
		return ""
	}
	return mr.SHA
}

func truncate(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}
