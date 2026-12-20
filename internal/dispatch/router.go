package dispatch

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// changesRequestedMarker is the HTML comment that the review bot
// embeds in MR notes to signal the fix stage. Aliased from forge so
// GitLab note posting, poller retention, and routing stay in lockstep.
const changesRequestedMarker = forge.ChangesRequestedMarker

// NoFixLabel suppresses bot-triggered fix dispatch, matching GitHub's
// check-fix-eligibility.sh. Applied by /fs-fix-stop; see docs/agents/fix.md.
const NoFixLabel = "fs:fix:no-fix"

// LegacyNoFixLabel still suppresses automatic fixes on existing items.
const LegacyNoFixLabel = "fullsend-no-fix"

// FixStopStage is the control stage /fs-fix-stop routes to. It is not an
// agent: the GitLab poller applies NoFixLabel instead of launching a
// pipeline for it, matching the GitHub shim's stop-fix job.
const FixStopStage = "fix-stop"

// fixOptInLabel enables bot-triggered fix dispatch on human-authored PRs
// and PRs from bots other than the fullsend code agent; see
// docs/agents/fix.md's Control labels section (kept through the transport
// bound so user CEL triggers keyed on it see it, and enforced by the
// changes-requested gate for the coder identity's peers).
const fixOptInLabel = "fs:fix:opt-in"
const legacyFixOptInLabel = "fullsend-fix"

const skipTriageLabel = "fs:triage:skip"
const legacySkipTriageLabel = "skip-triage"

// ControlLabels is the finite set of exact control labels reserved by the
// transport bound, in no significant order. Both spellings remain readable
// during the ADR 0103 migration. Budget labels are handled separately by
// BoundTransportLabels; arbitrary fs: labels receive no exemption.
//
// BoundTransportLabels' worst-case reservation is derived from these exact
// strings, so adding or lengthening one changes that bound;
// TestControlReservationFitsTransportLimit pins that it stays inside
// TransportLabelsLimit rather than silently failing open.
func ControlLabels() []string {
	return []string{
		LegacyNoFixLabel, NoFixLabel,
		legacyFixOptInLabel, fixOptInLabel,
		legacySkipTriageLabel, skipTriageLabel,
	}
}

// AuthorKindCoder is ChangeProposalState.AuthorKind's value for the
// configured fullsend coder identity, the only author class exempt from
// the fixOptInLabel gate on bot-triggered markers. The GitLab poller's
// classifier (mrAuthorKind) produces it; the router consumes it, so both
// sides share this one definition the way note posting, poller retention
// and routing share the changes-requested marker through internal/forge.
const AuthorKindCoder = "coder"

// IsControlLabel reports membership in ControlLabels: fullsend's own
// control labels, the labels the router's gates and the shipped agent
// triggers evaluate as control flow rather than data (the fix gate's
// stop and opt-in labels; docs/agents/fix.md's Control labels section).
// Keeping a control label can only suppress or enable what the gates
// already decided, never widen it: anyone who can label the work item
// can also add or remove the label itself.
func IsControlLabel(label string) bool {
	return slices.Contains(ControlLabels(), label)
}

// IssueEventStages lists the built-in stages that a GitLab issue webhook event
// (issue opened, or a label added to an issue) can route to through
// HarnessRouter: triage for a newly opened issue and code for the
// fs:code:ready (or leftover ready-to-code) label. `repos install` subscribes
// the project webhook to issue events only while one of these stages is
// enabled (#10174). An issue close and
// an issue label other than these map to no stage, and the review and fix
// stages act on merge requests. The fs:review:ready label would also route to
// review on an issue, but that stage only acts on merge requests, so it does
// not keep issue events subscribed; the poller's schedule is the backstop for
// every issue event either way. Keep this in sync with routeOpened and
// routeLabel; TestIssueEventStages pins it.
func IssueEventStages() []string { return []string{"triage", "code"} }

// HarnessRouter implements EventRouter by applying the default routing
// rules from ADR 0067's event routing table. Slash commands (/fs-X)
// dispatch to any agent in the valid set; label, merge, MR-open, and
// MR-push (synchronized) events use hardcoded stage mappings.
//
// This is an interim implementation using Go routing rules. ADR 0067
// prescribes CEL trigger expressions (ADR 0061) for routing; this
// hard-coded router will be replaced once the CEL evaluation engine
// is available in the dispatch core.
type HarnessRouter struct {
	validAgents map[string]bool
}

// NewHarnessRouter creates a router that accepts the given agent names
// as valid dispatch targets. Names are stored lowercase for
// case-insensitive matching.
func NewHarnessRouter(agentNames []string) *HarnessRouter {
	m := make(map[string]bool, len(agentNames))
	for _, name := range agentNames {
		m[strings.ToLower(name)] = true
	}
	return &HarnessRouter{validAgents: m}
}

// Route determines which stages (if any) should handle the event.
func (r *HarnessRouter) Route(event *NormalizedEvent) ([]string, error) {
	stages, _, err := r.RouteWithReason(event)
	return stages, err
}

// RouteWithReason implements ReasonRouter: it routes like Route and, when
// no stage is selected, also returns a short human-readable reason so
// callers (the GitLab poller) can log why an event was skipped.
func (r *HarnessRouter) RouteWithReason(event *NormalizedEvent) ([]string, string, error) {
	if event == nil {
		return nil, "nil event", nil
	}

	var stages []string
	var reason string
	switch event.Transition.Kind {
	case "comment_added":
		stages, reason = r.routeComment(event)
	case "label_changed":
		stages, reason = r.routeLabel(event)
	case "merged", "closed":
		stages, reason = r.routeMerge(event)
	case "opened":
		stages, reason = r.routeOpened(event)
	case "synchronized":
		stages, reason = r.routeSynchronized(event)
	default:
		reason = fmt.Sprintf("transition kind %q is not routed", event.Transition.Kind)
	}
	if len(stages) > 0 {
		return stages, "", nil
	}
	return nil, reason, nil
}

func (r *HarnessRouter) routeComment(event *NormalizedEvent) ([]string, string) {
	if event.Transition.Comment == nil {
		return nil, "comment event has no comment"
	}

	// Changes-requested marker on MR notes → fix stage.
	// Only trusted (bot-authored) markers trigger fix; human comments
	// containing the marker string are ignored to prevent spoofing.
	// Checked before the slash-command branch: the one bot note class
	// filterBotEvents retains is the Analyst's marker note, and one whose
	// body leads with a command token (e.g. a prompt-injected /fs-fix
	// echo) must meet these gates, not dispatch as a command.
	if event.Entity.Kind == "change_proposal" &&
		event.Actor.Kind == "bot" &&
		strings.Contains(event.Transition.Comment.Body, changesRequestedMarker) {
		if isForkOrUnknown(event.State) {
			return nil, "changes-requested marker on a fork or unknown-origin merge request: fix is not allowed"
		}
		if !r.validAgents["fix"] {
			return nil, "changes-requested marker: fix agent is not installed"
		}
		// Either no-fix spelling suppresses bot-triggered fix runs, matching
		// GitHub's check-fix-eligibility.sh gate. The fullsend-fix opt-in
		// half of that gate is enforced below (#7421).
		for _, label := range event.State.Labels {
			if label == NoFixLabel || label == LegacyNoFixLabel {
				return nil, "changes-requested marker: " + label + " label is set"
			}
		}
		// The GitLab half of that gate (#7421): only the configured
		// fullsend coder identity re-enters fix label-free. A human, a
		// non-coder bot, or an author the poller could not classify
		// (ChangeProposalState.AuthorKind empty) must opt in with the
		// fix label — matching GitHub's changes-requested
		// dispatch gate, where human-authored PRs need the label
		// (check-fix-eligibility.sh) plus write access
		// (reusable-dispatch.yml checks the PR author's permission on
		// top of it) and [bot]-suffixed PR authors dispatch label-free
		// with no permission check; GitLab applies the write check to
		// every non-coder author. The GitLab gate mirrors that second check whenever
		// the poller resolved the MR author's project membership role
		// (ChangeProposalState.AuthorRole, Developer maps to write): an
		// author removed from the project or dropped below Developer
		// must not start a write-capable run on their branch just
		// because any Reporter can add the label, and HasRole fails
		// closed on every role below write. An unresolved role keeps
		// the label as the author's explicit consent, the same fail-
		// closed default an unclassifiable author gets (the poller fails
		// the change-proposal state when the lookup errors, so the
		// GitLab adapters never emit one). Either spelling satisfies
		// the gate (ADR 0103), like the no-fix spellings above. Human
		// slash commands (/fs-fix) are not gated here.
		if event.State.ChangeProposal.AuthorKind != AuthorKindCoder {
			if !slices.Contains(event.State.Labels, fixOptInLabel) &&
				!slices.Contains(event.State.Labels, legacyFixOptInLabel) {
				return nil, "changes-requested marker: MR author is not the fullsend coder identity and carries no " + fixOptInLabel + " label (opt in with the label)"
			}
			if role := event.State.ChangeProposal.AuthorRole; role != "" && !HasRole(role, "write") {
				return nil, "changes-requested marker: MR author has " + role + " access, below the Developer (write) access the gate requires; the " + fixOptInLabel + " label alone does not opt in (run /fs-fix as the author instead)"
			}
		}
		return []string{"fix"}, ""
	}

	// Slash command: /fs-{agent}
	if cmd := event.Transition.Comment.Command; cmd != "" {
		return r.routeSlashCommand(event, cmd)
	}

	return nil, "comment is not a slash command"
}

func (r *HarnessRouter) routeSlashCommand(event *NormalizedEvent, cmd string) ([]string, string) {
	if !strings.HasPrefix(cmd, "/fs-") {
		return nil, fmt.Sprintf("command %q is not an /fs- command", cmd)
	}

	stage := strings.ToLower(strings.TrimPrefix(cmd, "/fs-"))
	if stage == "" {
		return nil, "empty /fs- command"
	}

	// /fs-fix-stop is a control command, not an agent: the poller applies
	// NoFixLabel instead of dispatching. It is MR-only (the GitHub stop-fix
	// job is pull_request-only), and the MR author may always stop fix on
	// their own MR, matching that job's author escape hatch (ADR 0054).
	// Handle it before the fork/origin gate: stopping fix needs no
	// change-proposal origin metadata, and a kill switch must not depend on
	// that lookup succeeding or on the MR not being a fork.
	if stage == FixStopStage {
		if event.Entity.Kind != "change_proposal" {
			return nil, fmt.Sprintf("%q applies only to merge requests", cmd)
		}
		// Match GitHub's stop-fix job, which requires the comment body to
		// be exactly the command. The shared parser trims trailing
		// punctuation and ignores text after the first token, so without
		// this a question such as "/fs-fix-stop? should we?" would engage
		// the kill switch.
		if body := strings.TrimSpace(event.Transition.Comment.Body); body != cmd {
			return nil, fmt.Sprintf("%q: fix-stop must be the only text in the comment", cmd)
		}
		// GitHub's stop-fix job requires comment.user.type != 'Bot'; mirror
		// that so bot-authored notes (including prompt-injected MR content
		// that a review bot echoes) cannot engage the kill switch.
		if event.Actor.Kind == "bot" {
			return nil, fmt.Sprintf("%q: bot-authored comments cannot stop fix", cmd)
		}
		if HasRole(event.Actor.Role, "write") || event.Actor.IsEntityAuthor {
			return []string{FixStopStage}, ""
		}
		return nil, fmt.Sprintf("%q: actor role %q is below the required %q role", cmd, event.Actor.Role, "write")
	}

	// Fork and unknown-origin MRs: an unknown origin (nil state) fails
	// closed for every command. On a known fork MR only fork-safe stages
	// (review) may run; write-capable stages stay denied because their
	// post-scripts would push to the target project. Review still goes
	// through the role check below, which is the safeguard the
	// synchronized path lacks (it cannot tell who pushed).
	if event.Entity.Kind == "change_proposal" {
		if event.State.ChangeProposal == nil {
			return nil, fmt.Sprintf("%q on merge request with unknown origin (no change_proposal state): denied", cmd)
		}
		if event.State.ChangeProposal.IsFork && !isForkSafeStage(stage) {
			return nil, fmt.Sprintf("%q on fork merge request: only /fs-review is allowed on forks", cmd)
		}
	}

	if !r.validAgents[stage] {
		return nil, fmt.Sprintf("%q: agent %q is not installed", cmd, stage)
	}

	// Observation stages (triage, review) accept the triage role;
	// mutation stages (code, fix, etc.) require write per ADR 0054.
	minRole := "write"
	if isObservationStage(stage) {
		minRole = "triage"
	}

	if !HasRole(event.Actor.Role, minRole) {
		// Entity-author bypass: issue reporters can trigger observation
		// stages on their own work_item entities even with read-only
		// access. Does not apply to change_proposal entities.
		if !(isObservationStage(stage) && event.Entity.Kind == "work_item" && event.Actor.IsEntityAuthor) {
			return nil, fmt.Sprintf("%q: actor role %q is below the required %q role", cmd, event.Actor.Role, minRole)
		}
	}

	return []string{stage}, ""
}

// isObservationStage reports whether stage is a read-only observation
// stage that accepts the triage role per ADR 0054.
func isObservationStage(stage string) bool {
	return stage == "triage" || stage == "review"
}

// isForkSafeStage reports whether stage may be dispatched by slash
// command on a fork MR. Only review qualifies: it reads the MR and posts
// notes on the target project, and never pushes to the MR source.
func isForkSafeStage(stage string) bool {
	return stage == "review"
}

func (r *HarnessRouter) routeLabel(event *NormalizedEvent) ([]string, string) {
	if event.Transition.Label == nil || event.Transition.Label.Action != "added" {
		return nil, "label event is not a label addition"
	}

	var stage string
	switch event.Transition.Label.Name {
	case "ready-to-code", "fs:code:ready":
		stage = "code"
	case "ready-for-review", "fs:review:ready":
		stage = "review"
	default:
		return nil, fmt.Sprintf("label %q does not trigger a stage", event.Transition.Label.Name)
	}

	// Labels never dispatch on fork MRs, matching GitHub, where labeling
	// a fork PR does not start a review; /fs-review is the fork path.
	if event.Entity.Kind == "change_proposal" && isForkOrUnknown(event.State) {
		return nil, fmt.Sprintf("label %q on fork or unknown-origin merge request: labels do not dispatch on forks (use /fs-review)", event.Transition.Label.Name)
	}

	if !HasRole(event.Actor.Role, "write") {
		return nil, fmt.Sprintf("label %q: actor role %q is below the required \"write\" role", event.Transition.Label.Name, event.Actor.Role)
	}

	if !r.validAgents[stage] {
		return nil, fmt.Sprintf("label %q: agent %q is not installed", event.Transition.Label.Name, stage)
	}

	return []string{stage}, ""
}

// routeMerge dispatches retro for merged and closed-unmerged change
// proposals only when the actor has write-level access. The GitLab poller
// resolves the actor's project role before routing, and the agent job
// independently checks Developer access before running retro. Only change
// proposals reach retro: a closed work item (issue close, which the GitLab
// webhook builder can emit) is not a retro trigger.
func (r *HarnessRouter) routeMerge(event *NormalizedEvent) ([]string, string) {
	if event.Entity.Kind != "change_proposal" {
		return nil, fmt.Sprintf("%s %s is not routed", event.Entity.Kind, event.Transition.Kind)
	}
	if !HasRole(event.Actor.Role, "write") {
		return nil, fmt.Sprintf("%s: actor role %q is below the required \"write\" role", event.Transition.Kind, event.Actor.Role)
	}
	if !r.validAgents["retro"] {
		return nil, fmt.Sprintf("%s: agent \"retro\" is not installed", event.Transition.Kind)
	}
	return []string{"retro"}, ""
}

// routeOpened dispatches triage for a new GitLab work item and review for a
// new change proposal. Jira issue opening retains its existing routing.
// Authorization is enforced in the GitLab agent template (Developer+),
// matching the previous native merge_request_event path. Review is
// read-only, so fork MRs are allowed; the agent template skips write
// stages on forks.
func (r *HarnessRouter) routeOpened(event *NormalizedEvent) ([]string, string) {
	switch event.Entity.Kind {
	case "work_item":
		if event.Source.System != "gitlab" {
			return nil, fmt.Sprintf("opened %s work item is not routed", event.Source.System)
		}
		if r.validAgents["triage"] {
			return []string{"triage"}, ""
		}
		return nil, "opened: agent \"triage\" is not installed"
	case "change_proposal":
		if r.validAgents["review"] {
			return []string{"review"}, ""
		}
		return nil, "opened: agent \"review\" is not installed"
	}
	return nil, fmt.Sprintf("opened %s is not routed", event.Entity.Kind)
}

// routeSynchronized dispatches review for a same-project change proposal
// whose head received new commits. The poller cannot tell who pushed (the
// event actor is the MR author), so the pusher is never authorized here.
// Fork and unknown-origin MRs are denied: a non-member with push access to
// the fork could otherwise trigger repeated reviews under the author's
// identity. Fork MR re-review runs through /fs-review instead
// (routeSlashCommand), which authorizes the commenting actor. For a
// same-project MR any pusher already holds project push access.
func (r *HarnessRouter) routeSynchronized(event *NormalizedEvent) ([]string, string) {
	if event.Entity.Kind != "change_proposal" {
		return nil, fmt.Sprintf("synchronized %s is not routed", event.Entity.Kind)
	}
	if isForkOrUnknown(event.State) {
		return nil, "push to fork or unknown-origin merge request is not reviewed automatically (use /fs-review)"
	}
	if r.validAgents["review"] {
		return []string{"review"}, ""
	}
	return nil, "synchronized: agent \"review\" is not installed"
}

// isForkOrUnknown reports whether the event's change proposal state
// indicates a fork MR or is absent (nil == unknown, deny by default
// per the State doc comment in event.go).
func isForkOrUnknown(s State) bool {
	return s.ChangeProposal == nil || s.ChangeProposal.IsFork
}
