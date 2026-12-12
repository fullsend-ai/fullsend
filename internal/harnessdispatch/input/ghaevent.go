package input

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// GHAEventOptions configures the GitHub Actions event input driver.
type GHAEventOptions struct {
	EventPath   string
	EventName   string
	EventAction string
	Repository  string
	GitHubActor string
	Forge       forge.Client
	// Untruncated keeps an issue_comment's body and instruction whole
	// instead of cutting them to commentTextLimit. It is for matching
	// triggers against what the commenter wrote, in the dispatch command's
	// refusal of an over-long /fs-* command (#10345); never run an agent on
	// such an event.
	Untruncated bool
}

// LoadGHAEvent reads GITHUB_EVENT_PATH and maps to NormalizedEvent.
func LoadGHAEvent(ctx context.Context, opts GHAEventOptions) (*normevent.Event, error) {
	if opts.EventPath == "" {
		opts.EventPath = os.Getenv("GITHUB_EVENT_PATH")
	}
	if opts.Repository == "" {
		opts.Repository = os.Getenv("GITHUB_REPOSITORY")
	}
	if opts.EventName == "" {
		opts.EventName = os.Getenv("GITHUB_EVENT_NAME")
	}
	if opts.GitHubActor == "" {
		opts.GitHubActor = os.Getenv("GITHUB_ACTOR")
	}
	if opts.EventPath == "" {
		return nil, fmt.Errorf("GITHUB_EVENT_PATH is not set")
	}
	if opts.Repository == "" {
		return nil, fmt.Errorf("GITHUB_REPOSITORY is not set")
	}

	data, err := os.ReadFile(opts.EventPath)
	if err != nil {
		return nil, fmt.Errorf("reading event file: %w", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing event JSON: %w", err)
	}

	ev, err := mapGitHubWebhook(ctx, opts, raw)
	if err != nil {
		return nil, err
	}
	if err := ev.Validate(); err != nil {
		return nil, err
	}
	return ev, nil
}

func mapGitHubWebhook(ctx context.Context, opts GHAEventOptions, raw map[string]any) (*normevent.Event, error) {
	action := opts.EventAction
	if action == "" {
		action, _ = raw["action"].(string)
	}

	sender := nestedMap(raw, "sender")
	actorID := stringField(sender, "login")
	if actorID == "" {
		actorID = opts.GitHubActor
	}
	actorKind := normevent.ActorHuman
	if strings.HasSuffix(strings.ToLower(actorID), "[bot]") || stringField(sender, "type") == "Bot" {
		actorKind = normevent.ActorBot
	}

	role := normevent.RoleNone
	if opts.Forge != nil && actorID != "" {
		parts := strings.SplitN(opts.Repository, "/", 2)
		if len(parts) == 2 {
			if gh, ok := opts.Forge.(forge.GitHubExtensions); ok {
				if perm, err := gh.GetCollaboratorPermission(ctx, parts[0], parts[1], actorID); err == nil {
					role = normevent.MapGitHubPermission(perm)
				} else {
					log.Printf("harness dispatch: collaborator permission lookup failed for %s on %s: %v", actorID, opts.Repository, err)
				}
			}
		}
	}

	ev := &normevent.Event{
		Repo: opts.Repository,
		Actor: normevent.Actor{
			ID:             actorID,
			Kind:           actorKind,
			Role:           role,
			IsEntityAuthor: false,
		},
		Source: normevent.Source{
			System:  normevent.SystemGitHub,
			RawType: opts.EventName,
		},
		State: normevent.State{
			Labels: []string{},
		},
	}
	if action != "" {
		ev.Source.RawAction = action
	}

	switch opts.EventName {
	case "issues":
		return mapIssuesEvent(ev, raw, action, actorID)
	case "pull_request_target", "pull_request":
		return mapPREvent(ev, raw, action, actorID)
	case "pull_request_review":
		return mapPRReviewEvent(ev, raw, action, actorID)
	case "issue_comment":
		return mapIssueCommentEvent(ctx, opts, raw, action, actorID)
	default:
		return nil, fmt.Errorf("unsupported github event name %q", opts.EventName)
	}
}

func mapIssuesEvent(ev *normevent.Event, raw map[string]any, action, actorID string) (*normevent.Event, error) {
	issue := nestedMap(raw, "issue")
	if issue == nil {
		return nil, fmt.Errorf("issues event missing issue")
	}
	ev.Entity = entityFromIssue(issue)
	ev.Actor.IsEntityAuthor = strings.EqualFold(stringField(issue, "user", "login"), actorID)
	ev.Actor.IsEntityAssignee = isAssignee(issue, actorID)
	ev.State.Labels = labelNames(issue)

	switch action {
	case "opened", "reopened":
		ev.Transition.Kind = normevent.TransitionOpened
		if action == "reopened" {
			ev.Transition.Kind = normevent.TransitionReopened
		}
	case "edited":
		ev.Transition.Kind = normevent.TransitionEdited
	case "labeled", "unlabeled":
		ev.Transition.Kind = normevent.TransitionLabelChanged
		label := nestedMap(raw, "label")
		if label == nil {
			return nil, fmt.Errorf("labeled event missing label")
		}
		act := "added"
		if action == "unlabeled" {
			act = "removed"
		}
		ev.Transition.Label = &normevent.LabelChange{
			Name:   stringField(label, "name"),
			Action: act,
		}
	case "closed":
		ev.Transition.Kind = normevent.TransitionClosed
	default:
		ev.Transition.Kind = normevent.TransitionUpdated
	}
	return ev, nil
}

func mapPRReviewEvent(ev *normevent.Event, raw map[string]any, action, actorID string) (*normevent.Event, error) {
	pr := nestedMap(raw, "pull_request")
	if pr == nil {
		return nil, fmt.Errorf("pull_request_review event missing pull_request")
	}
	review := nestedMap(raw, "review")
	if review == nil {
		return nil, fmt.Errorf("pull_request_review event missing review")
	}

	ev.Entity = entityFromPR(pr)
	reviewerID := stringField(review, "user", "login")
	if reviewerID == "" {
		reviewerID = actorID
	}
	ev.Actor.IsEntityAuthor = strings.EqualFold(stringField(pr, "user", "login"), reviewerID)
	ev.Actor.IsEntityAssignee = isAssignee(pr, reviewerID)
	ev.State.Labels = labelNames(pr)
	ev.State.ChangeProposal = changeProposalFromPR(pr)

	switch action {
	case "submitted":
		ev.Transition.Kind = normevent.TransitionReviewSubmitted
		ev.Transition.Review = &normevent.Review{
			State:      mapGitHubReviewState(stringField(review, "state")),
			ReviewerID: reviewerID,
		}
	default:
		ev.Transition.Kind = normevent.TransitionUpdated
	}
	return ev, nil
}

func mapGitHubReviewState(state string) string {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes_requested"
	case "COMMENTED":
		return "commented"
	case "DISMISSED":
		return "dismissed"
	default:
		return strings.ToLower(strings.TrimSpace(state))
	}
}

func mapPREvent(ev *normevent.Event, raw map[string]any, action, actorID string) (*normevent.Event, error) {
	pr := nestedMap(raw, "pull_request")
	if pr == nil {
		return nil, fmt.Errorf("pull_request event missing pull_request")
	}
	ev.Entity = entityFromPR(pr)
	ev.Actor.IsEntityAuthor = strings.EqualFold(stringField(pr, "user", "login"), actorID)
	ev.Actor.IsEntityAssignee = isAssignee(pr, actorID)
	ev.State.Labels = labelNames(pr)
	ev.State.ChangeProposal = changeProposalFromPR(pr)

	switch action {
	case "opened", "reopened":
		ev.Transition.Kind = normevent.TransitionOpened
		if action == "reopened" {
			ev.Transition.Kind = normevent.TransitionReopened
		}
	case "synchronize":
		ev.Transition.Kind = normevent.TransitionSynchronized
	case "ready_for_review":
		ev.Transition.Kind = normevent.TransitionMarkedReady
	case "closed":
		if boolField(pr, "merged") {
			ev.Transition.Kind = normevent.TransitionMerged
		} else {
			ev.Transition.Kind = normevent.TransitionClosed
		}
	case "labeled", "unlabeled":
		ev.Transition.Kind = normevent.TransitionLabelChanged
		label := nestedMap(raw, "label")
		if label == nil {
			return nil, fmt.Errorf("labeled event missing label")
		}
		act := "added"
		if action == "unlabeled" {
			act = "removed"
		}
		ev.Transition.Label = &normevent.LabelChange{
			Name:   stringField(label, "name"),
			Action: act,
		}
	case "edited":
		ev.Transition.Kind = normevent.TransitionEdited
	default:
		ev.Transition.Kind = normevent.TransitionUpdated
	}
	return ev, nil
}

func mapIssueCommentEvent(ctx context.Context, opts GHAEventOptions, raw map[string]any, action, actorID string) (*normevent.Event, error) {
	issue := nestedMap(raw, "issue")
	if issue == nil {
		return nil, fmt.Errorf("issue_comment missing issue")
	}
	ev := &normevent.Event{
		Repo: opts.Repository,
		Actor: normevent.Actor{
			ID:             actorID,
			Kind:           normevent.ActorHuman,
			Role:           normevent.RoleNone,
			IsEntityAuthor: false,
		},
		Source: normevent.Source{
			System:  normevent.SystemGitHub,
			RawType: opts.EventName,
		},
		State: normevent.State{
			Labels: []string{},
		},
	}
	if action != "" {
		ev.Source.RawAction = action
	}

	sender := nestedMap(raw, "sender")
	if strings.HasSuffix(strings.ToLower(actorID), "[bot]") || stringField(sender, "type") == "Bot" {
		ev.Actor.Kind = normevent.ActorBot
	}
	if opts.Forge != nil && actorID != "" {
		parts := strings.SplitN(opts.Repository, "/", 2)
		if len(parts) == 2 {
			if gh, ok := opts.Forge.(forge.GitHubExtensions); ok {
				if perm, err := gh.GetCollaboratorPermission(ctx, parts[0], parts[1], actorID); err == nil {
					ev.Actor.Role = normevent.MapGitHubPermission(perm)
				} else {
					log.Printf("harness dispatch: collaborator permission lookup failed for %s on %s: %v", actorID, opts.Repository, err)
				}
			}
		}
	}

	ev.Entity = entityFromIssue(issue)
	ev.Actor.IsEntityAuthor = strings.EqualFold(stringField(issue, "user", "login"), actorID)
	ev.Actor.IsEntityAssignee = isAssignee(issue, actorID)
	ev.State.Labels = labelNames(issue)

	if _, isPR := issue["pull_request"]; isPR {
		num := intField(issue, "number")
		if num > 0 {
			prURL := issuePullRequestURL(stringField(issue, "html_url"), opts.Repository, num)
			ev.Entity.LinkedChangeProposal = &normevent.LinkedChangeProposal{
				ID:  num,
				URL: prURL,
			}
			if opts.Forge != nil {
				parts := strings.SplitN(opts.Repository, "/", 2)
				if len(parts) == 2 {
					if info, err := opts.Forge.GetPullRequestInfo(ctx, parts[0], parts[1], num); err == nil {
						ev.State.ChangeProposal = changeProposalFromPullRequestInfo(info)
					} else {
						log.Printf("harness dispatch: pull request info lookup failed for #%d on %s: %v", num, opts.Repository, err)
					}
				}
			}
		}
	}

	comment := nestedMap(raw, "comment")
	if comment == nil {
		return nil, fmt.Errorf("issue_comment missing comment")
	}
	body := stringField(comment, "body")
	cmd, instr := extractCommentCommand(body)
	switch action {
	case "created":
		ev.Transition.Kind = normevent.TransitionCommentAdded
	case "edited":
		ev.Transition.Kind = normevent.TransitionCommentEdited
	case "deleted":
		ev.Transition.Kind = normevent.TransitionCommentDeleted
	default:
		return nil, fmt.Errorf("unsupported issue_comment action %q", action)
	}
	ev.Transition.Comment = &normevent.Comment{
		Command:     cmd,
		Body:        truncateRunes(body, commentTextLimit),
		Instruction: truncateRunes(instr, commentTextLimit),
	}
	if opts.Untruncated {
		ev.Transition.Comment.Body = body
		ev.Transition.Comment.Instruction = instr
	} else if strings.HasPrefix(cmd, "/fs-") {
		// A command is an instruction to an agent, so a cut one is marked.
		ev.Transition.Comment.Body = truncateRunesMarked(body, commentTextLimit)
		ev.Transition.Comment.Instruction = truncateRunesMarked(instr, commentTextLimit)
	}
	return ev, nil
}

func entityFromIssue(issue map[string]any) normevent.Entity {
	return normevent.Entity{
		Kind: normevent.EntityWorkItem,
		ID:   intField(issue, "number"),
		URL:  stringField(issue, "html_url"),
	}
}

func entityFromPR(pr map[string]any) normevent.Entity {
	return normevent.Entity{
		Kind: normevent.EntityChangeProposal,
		ID:   intField(pr, "number"),
		URL:  stringField(pr, "html_url"),
	}
}

func changeProposalFromPullRequestInfo(info *forge.PullRequestInfo) *normevent.ChangeProposal {
	if info == nil {
		return nil
	}
	return &normevent.ChangeProposal{
		ID:       info.Number,
		HeadRepo: info.HeadRepo,
		BaseRepo: info.BaseRepo,
		HeadRef:  info.HeadRef,
		BaseRef:  info.BaseRef,
		HeadSHA:  info.HeadSHA,
		AuthorID: info.AuthorID,
		IsFork:   info.IsFork,
	}
}

func issuePullRequestURL(issueURL, repo string, number int) string {
	if strings.Contains(issueURL, "/issues/") {
		return strings.Replace(issueURL, "/issues/", "/pull/", 1)
	}
	if issueURL != "" {
		if u, err := url.Parse(issueURL); err == nil && u.Scheme != "" && u.Host != "" {
			if parts := strings.SplitN(repo, "/", 2); len(parts) == 2 {
				return fmt.Sprintf("%s://%s/%s/%s/pull/%d", u.Scheme, u.Host, parts[0], parts[1], number)
			}
		}
	}
	if parts := strings.SplitN(repo, "/", 2); len(parts) == 2 {
		return fmt.Sprintf("https://github.com/%s/%s/pull/%d", parts[0], parts[1], number)
	}
	return issueURL
}

func changeProposalFromPR(pr map[string]any) *normevent.ChangeProposal {
	head := nestedMap(pr, "head")
	base := nestedMap(pr, "base")
	headRepo := nestedMap(head, "repo")
	baseRepo := nestedMap(base, "repo")
	headFull := stringField(headRepo, "full_name")
	baseFull := stringField(baseRepo, "full_name")
	return &normevent.ChangeProposal{
		ID:       intField(pr, "number"),
		HeadRepo: headFull,
		BaseRepo: baseFull,
		HeadRef:  stringField(head, "ref"),
		BaseRef:  stringField(base, "ref"),
		HeadSHA:  stringField(head, "sha"),
		AuthorID: stringField(pr, "user", "login"),
		IsFork:   normevent.ComputeChangeProposalIsFork(headFull, baseFull),
	}
}

func extractCommentCommand(body string) (command, instruction string) {
	line := body
	if idx := strings.IndexByte(body, '\n'); idx >= 0 {
		line = body[:idx]
	}
	line = strings.TrimSpace(strings.TrimRight(line, "\r"))
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", ""
	}
	command = strings.TrimRight(fields[0], ".,;:!?")
	if len(fields) > 1 {
		instruction = strings.TrimSpace(strings.Join(fields[1:], " "))
	}
	return command, instruction
}

func labelNames(obj map[string]any) []string {
	labels, ok := obj["labels"].([]any)
	if !ok {
		return []string{}
	}
	var names []string
	for _, l := range labels {
		if m, ok := l.(map[string]any); ok {
			if n := stringField(m, "name"); n != "" {
				names = append(names, n)
			}
		}
	}
	if names == nil {
		return []string{}
	}
	return names
}

// isAssignee reports whether actorID is one of the current assignees of an
// issue or pull request webhook object, compared case-insensitively like the
// author check. It reads the assignees array the payload already carries
// (no API call). Only when the payload has no assignees array does it fall
// back to the legacy single assignee field, so a stale assignee cannot
// match an empty array. Requested reviewers are not assignees. An empty
// actorID never matches.
func isAssignee(obj map[string]any, actorID string) bool {
	if actorID == "" {
		return false
	}
	if assignees, ok := obj["assignees"].([]any); ok {
		for _, a := range assignees {
			if m, ok := a.(map[string]any); ok && strings.EqualFold(stringField(m, "login"), actorID) {
				return true
			}
		}
		return false
	}
	return strings.EqualFold(stringField(obj, "assignee", "login"), actorID)
}

func nestedMap(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}

func stringField(m map[string]any, keys ...string) string {
	if len(keys) == 0 {
		return ""
	}
	if len(keys) == 1 {
		v, _ := m[keys[0]].(string)
		return v
	}
	sub := nestedMap(m, keys[:len(keys)-1]...)
	if sub == nil {
		return ""
	}
	v, _ := sub[keys[len(keys)-1]].(string)
	return v
}

func intField(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		i, _ := v.Int64()
		return int(i)
	default:
		return 0
	}
}

func boolField(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

// commentTextLimit is the code-point cap on a comment's body and instruction.
//
// It stays at 4096 here even though reusable-dispatch.yml's route job carries
// a /fs-* command body up to 8192 code points (#10345). This driver's event
// reaches the harness-run job as one JSON-encoded environment variable that
// holds the text up to three times (comment.body, and the normalized event's
// body and instruction), and Linux refuses a single variable over 128 KiB.
// In the worst case, where every code point needs a six-byte JSON escape,
// three copies of 8192 code points are about 144 KiB; three copies of 4096
// are about 72 KiB.
const commentTextLimit = 4096

// CommandCommentLimit is the largest /fs-* command comment, in code points,
// an agent dispatched from a gha-event may run on: commentTextLimit. The
// dispatch command refuses a longer one instead of running agents on the cut
// text (#10345).
const CommandCommentLimit = commentTextLimit

// GHACommandCommentLength returns the code-point length of the comment in
// the GitHub event file at eventPath (GITHUB_EVENT_PATH when empty) when the
// comment's command is a /fs-* command, and 0 for any other event or
// comment. It measures the raw comment, before the cut LoadGHAEvent applies.
func GHACommandCommentLength(eventPath string) (int, error) {
	if eventPath == "" {
		eventPath = os.Getenv("GITHUB_EVENT_PATH")
	}
	if eventPath == "" {
		return 0, fmt.Errorf("GITHUB_EVENT_PATH is not set")
	}
	data, err := os.ReadFile(eventPath)
	if err != nil {
		return 0, fmt.Errorf("reading event file: %w", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return 0, fmt.Errorf("parsing event JSON: %w", err)
	}
	body := stringField(nestedMap(raw, "comment"), "body")
	if cmd, _ := extractCommentCommand(body); !strings.HasPrefix(cmd, "/fs-") {
		return 0, nil
	}
	return utf8.RuneCountInString(body), nil
}

// commandTruncationNotice ends a /fs-* command body or instruction that
// truncateRunesMarked had to cut, the same marker the GitLab dispatch door
// and the Jira poller use. The dispatch command refuses such an event (see
// CommandCommentLimit), so the marker is a second line of defence for any
// other consumer of the event.
const commandTruncationNotice = " […truncated]"

// truncateRunesMarked truncates s to at most max code points like
// truncateRunes, but a string that is actually cut ends in
// commandTruncationNotice, counted within max, so an agent reading a cut
// command can tell it is incomplete instead of acting on a fragment.
func truncateRunesMarked(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return truncateRunes(s, max-utf8.RuneCountInString(commandTruncationNotice)) + commandTruncationNotice
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	var n int
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}
