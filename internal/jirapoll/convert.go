package jirapoll

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// toNormalizedEvent converts a JiraEvent to a normevent.Event for CEL trigger
// evaluation, per the jira-poll-adapter.md spec.
func (p *Poller) toNormalizedEvent(event JiraEvent) normevent.Event {
	// An issue Jira serves without a labels array (null or missing) is in
	// effect unlabeled: map nil to an empty list so its events stay valid
	// instead of being skipped permanently. Jira does not guarantee one
	// response shape across deployments and field configurations, so the
	// adapter tolerates both.
	labels := event.Labels
	if labels == nil {
		labels = []string{}
	}
	ne := normevent.Event{
		Repo: p.opts.TargetRepo,
		Source: normevent.Source{
			System:    normevent.SystemJira,
			RawType:   mapRawType(event),
			RawAction: mapRawAction(event),
		},
		Entity: normevent.Entity{
			Kind: normevent.EntityWorkItem,
			ID:   parseIssueID(event.IssueID),
			Key:  event.IssueKey,
			URL:  event.IssueURL,
		},
		Transition: normevent.Transition{
			Kind: normevent.TransitionKind(event.Type),
		},
		Actor: normevent.Actor{
			ID:               actorID(event),
			Kind:             normevent.ActorKind(p.actorKind(event)),
			Role:             normevent.ActorRole(p.resolveRole(event)),
			IsEntityAuthor:   isEntityAuthor(event),
			IsEntityAssignee: isEntityAssignee(event),
		},
		State: normevent.State{
			Labels: labels,
		},
	}

	if event.IssueType != nil {
		// Optional metadata must satisfy the schema without preventing an
		// otherwise valid event from dispatching when Jira omits or corrupts it.
		idLen := utf8.RuneCountInString(event.IssueType.ID)
		nameLen := utf8.RuneCountInString(event.IssueType.Name)
		if idLen >= 1 && idLen <= 255 && nameLen >= 1 && nameLen <= 255 {
			ne.State.IssueType = &normevent.IssueType{
				ID:        event.IssueType.ID,
				Name:      event.IssueType.Name,
				IsSubtask: event.IssueType.Subtask,
			}
		}
	}

	switch event.Type {
	case "comment_added":
		cmd, instruction := extractCommand(event.CommentBody)
		// A /fs-* command body is carried untruncated only on the
		// GitLab target, whose dispatch door measures the complete
		// body and fails closed when it exceeds the transport budget
		// (the GitLab door measures the raw note body the same way,
		// dispatch.go). The GitHub target has no fail-closed budget
		// door: its records travel whole through dispatches.json into
		// the reusable-poll-jira matrix output, so every body —
		// command or not — keeps the schema's 4096-code-point adapter
		// cap there, keeping the transported event inside the schema's
		// machine-readable comment.body maxLength and the matrix
		// output bounded as before this bound existed. A command over
		// that cap on the GitHub target is refused, not cut
		// (commandOverGitHubLimit, #10345): its event keeps the whole
		// text so triggers are matched on what the commenter wrote,
		// and processIssue never dispatches it.
		body := event.CommentBody
		instruction = truncateMarked(instruction, githubCommandLimit)
		switch {
		case cmd == "":
			body = truncate(event.CommentBody, githubCommandLimit)
		case p.commandOverGitHubLimit(event):
			_, instruction = extractCommand(event.CommentBody)
		}
		ne.Transition.Comment = &normevent.Comment{
			Body:        body,
			Command:     cmd,
			Instruction: instruction,
		}
	case "label_changed":
		ne.Transition.Label = &normevent.LabelChange{
			Name:   event.ChangedLabel,
			Action: event.LabelAction,
		}
	}

	return ne
}

// mapRawType maps event type to the Jira source.raw_type.
func mapRawType(event JiraEvent) string {
	switch event.Type {
	case "comment_added":
		return "comment"
	case "label_changed", "edited", "reopened", "closed":
		return "changelog"
	case "opened":
		return "issue"
	default:
		return "issue"
	}
}

// mapRawAction maps event type to the Jira source.raw_action.
func mapRawAction(event JiraEvent) string {
	switch event.Type {
	case "comment_added":
		// A comment that surfaced because its updated timestamp crossed
		// the checkpoint was updated, not newly created.
		if event.CommentEdited {
			return "updated"
		}
		return "created"
	case "opened":
		return "created"
	case "label_changed", "edited", "reopened", "closed":
		return "updated"
	default:
		return ""
	}
}

// parseIssueID converts a Jira issue ID string to int. Jira issue ids are
// numeric by design; a non-numeric id still maps to 0 and is skipped (see
// the Jira guide's troubleshooting row). Any parse error yields 0, including
// a numeric id out of int range (for which strconv.Atoi returns the max
// int), and 0 fails validation, so the poller skips the event with a warning.
func parseIssueID(id string) int {
	n, err := strconv.Atoi(id)
	if err != nil {
		return 0
	}
	return n
}

// actorID returns the actor identifier for the event: Jira accountId
// (preferred, Cloud) or name (fallback, Data Center/Server instances that
// don't populate accountId).
func actorID(event JiraEvent) string {
	switch event.Type {
	case "comment_added":
		return userID(event.CommentAuthor)
	case "label_changed", "edited", "reopened", "closed":
		return userID(event.ChangeAuthor)
	case "opened":
		return userID(event.Reporter)
	default:
		return ""
	}
}

// userID returns a Jira user's accountId, falling back to name when
// accountId is unavailable (Data Center/Server instances).
func userID(u jira.User) string {
	if u.AccountID != "" {
		return u.AccountID
	}
	return u.Name
}

// automationDisplayNamePattern matches display names ending in "bot" or
// "automation" as a delimited suffix (preceded by whitespace, a hyphen,
// underscore, or opening bracket, and optionally followed by a closing
// bracket), or starting with "Automation for" — Atlassian's own built-in
// rule-engine actor is named "Automation for Jira", which the suffix-only
// pattern misses since "automation" isn't the last word. Delimiting the
// suffix avoids false positives on names that merely contain "bot" or
// "automation" as a substring (e.g. "Marbot", "Dependabot").
var automationDisplayNamePattern = regexp.MustCompile(`(?i)(^automation for |[\s\-_\[](bot|automation)\]?$)`)

// actorKind returns "bot" or "human" based on the actor's account type,
// a display name matching an automation naming pattern (per the
// jira-poll-adapter spec), or identity match with the authenticated
// poller account. Self-account matching is required because a regular
// Atlassian service account reports accountType "atlassian" and an
// ordinary display name, so the other two signals miss it.
func (p *Poller) actorKind(event JiraEvent) string {
	if p.selfAccountID != "" && actorID(event) == p.selfAccountID {
		return "bot"
	}
	var accountType, displayName string
	switch event.Type {
	case "comment_added":
		accountType = event.CommentAuthor.AccountType
		displayName = event.CommentAuthor.DisplayName
	case "label_changed", "edited", "reopened", "closed":
		accountType = event.ChangeAuthor.AccountType
		displayName = event.ChangeAuthor.DisplayName
	case "opened":
		accountType = event.Reporter.AccountType
		displayName = event.Reporter.DisplayName
	}
	if accountType == "app" || automationDisplayNamePattern.MatchString(displayName) {
		return "bot"
	}
	return "human"
}

// isEntityAuthor checks if the actor is the issue reporter.
func isEntityAuthor(event JiraEvent) bool {
	aid := actorID(event)
	if aid == "" {
		return false
	}
	return aid == userID(event.Reporter)
}

// isEntityAssignee checks if the actor is the issue's current assignee. It
// compares the same identifier as actor.id and isEntityAuthor: accountId,
// or name where accountId is unavailable (Data Center/Server). An
// unassigned issue (zero-value Assignee) never matches.
func isEntityAssignee(event JiraEvent) bool {
	aid := actorID(event)
	if aid == "" {
		return false
	}
	return aid == userID(event.Assignee)
}

// extractCommand parses a comment body for a /fs- slash command. It returns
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

	// Instruction is the remainder of the first line after the raw token,
	// per the jira-poll adapter spec (same rules as the gha-event
	// adapter). Later lines of the comment are not part of the instruction.
	instruction = strings.TrimSpace(firstLine[len(raw):])
	return command, instruction
}

// resolveRole maps the event actor to an ADR 0054 role from the source
// roleSourceFor picks: the jira authorization lists (write, triage, or
// "none"), no resolution ("none", for label-added events the dispatch gate
// authorizes by Jira's Edit Issues permission), or the Jira project role.
//
// A project role comes only from the roster of the event's own issue
// project (the project part of its key), loaded once per cycle for each
// project of p.opts.JiraProjects that needs it. The search is scoped to
// that set, but as defensive validation (for example an issue moved
// between projects) an issue whose project has no roster this cycle,
// including any project outside the set (ensureRoleStructure never loads
// one), fails closed to "external" rather than leaking a role granted in
// one project onto an issue in another (see PR #5778 review).
func (p *Poller) resolveRole(event JiraEvent) string {
	aid := actorID(event)
	if aid == "" {
		return "external"
	}
	switch p.roleSourceFor(event) {
	case roleNotResolved:
		return unresolvedRole
	case roleFromLists:
		return p.listRole(aid)
	}
	roster, ok := p.rosters[issueProjectKey(event.IssueKey)]
	if !ok || roster == nil {
		return "external"
	}
	roleName, ok := roster.membership[aid]
	if !ok {
		return "external"
	}
	return mapJiraRole(roleName)
}

// issueProjectKey extracts the project key from a Jira issue key
// (e.g. "PROJ-123" -> "PROJ").
func issueProjectKey(issueKey string) string {
	i := strings.LastIndex(issueKey, "-")
	if i < 0 {
		return ""
	}
	return issueKey[:i]
}

// mapJiraRole maps a Jira project role name to an ADR 0054 role.
//
// KNOWN LIMITATION (intentional for the MVP): this matches on the role's
// *name*, not on the project's permission scheme. An org with a custom role
// literally named "Developers" without edit permissions is over-privileged;
// an org using differently-named roles for editors is downgraded to "read".
// See docs/guides/user/jira-integration.md#actor-role-resolution.
func mapJiraRole(roleName string) string {
	switch strings.ToLower(roleName) {
	case "administrators":
		return "admin"
	case "developers":
		return "write"
	default:
		return "read"
	}
}

// truncate truncates a string to maxLen runes.
func truncate(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

// commandTruncationNotice ends a /fs-* command body or instruction that
// truncateMarked had to cut, the same marker the GitLab dispatch door
// appends to a cut note body.
const commandTruncationNotice = " […truncated]"

// truncateMarked truncates s to at most maxLen runes like truncate, but
// when s is actually cut it ends the result with commandTruncationNotice,
// counted against maxLen, so a consumer reading a cut command can tell it
// is incomplete instead of acting on a fragment.
func truncateMarked(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	notice := []rune(commandTruncationNotice)
	keep := max(maxLen-len(notice), 0)
	return string(r[:keep]) + string(notice[:min(len(notice), maxLen-keep)])
}
