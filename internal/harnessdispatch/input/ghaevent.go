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

func githubActorKind(login, typ string) normevent.ActorKind {
	switch {
	case strings.HasSuffix(strings.ToLower(login), "[bot]") || typ == "Bot":
		return normevent.ActorBot
	case typ == "User":
		return normevent.ActorHuman
	default:
		return ""
	}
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
	actorKind := githubActorKind(actorID, stringField(sender, "type"))
	var triggerActor *normevent.Actor
	if actorKind == "" || stringField(sender, "login") == "" {
		// The legacy GITHUB_ACTOR and human defaults are not evidence of
		// who made the change for an actor-restricted route (ADR 0110).
		triggerActor = &normevent.Actor{}
	}
	if actorKind == "" {
		actorKind = normevent.ActorHuman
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
		Repo:         opts.Repository,
		TriggerActor: triggerActor,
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
		return mapIssueCommentEvent(ctx, opts, ev, raw, action, actorID)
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
	if run := nestedMap(raw, "workflow_run"); run != nil && ev.State.ChangeProposal.IsFork {
		ev.TriggerActor = forkTriggerActor(raw, run, action)
	}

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

// A fork controls which events start the stub. Only use its original run
// actor when GitHub's record of the reconstructed action confirms the login.
// An inferred synchronize has no push record. An empty actor (never nil)
// keeps modes from falling back to the sender used by authorization and CEL.
func forkTriggerActor(raw, run map[string]any, action string) *normevent.Actor {
	var expected string
	switch action {
	case "opened":
		expected = stringField(raw, "pull_request", "user", "login")
	case "ready_for_review":
		expected = stringField(raw, "ready_for_review_by")
	case "closed":
		expected = stringField(raw, "sender", "login") // API-verified closer
	}
	login := stringField(run, "actor", "login")
	if expected == "" || !strings.EqualFold(login, expected) {
		return &normevent.Actor{}
	}
	return &normevent.Actor{ID: login, Kind: githubActorKind(login, stringField(run, "actor", "type"))}
}

func mapIssueCommentEvent(ctx context.Context, opts GHAEventOptions, ev *normevent.Event, raw map[string]any, action, actorID string) (*normevent.Event, error) {
	issue := nestedMap(raw, "issue")
	if issue == nil {
		return nil, fmt.Errorf("issue_comment missing issue")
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
	// GitHub's Bash router removes every CR before reading the command.
	// Match it here so a manual request cannot fall through to human mode.
	// Keep the original body for CEL and the shared Forgejo parser unchanged.
	cmd, instr := extractCommentCommand(strings.ReplaceAll(body, "\r", ""))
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
		Body:        truncateRunes(body, 4096),
		Instruction: truncateRunes(instr, 4096),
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
