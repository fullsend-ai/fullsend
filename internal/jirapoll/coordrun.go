package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// LeaseClient is the Jira access a fullsend run needs to confirm and release
// the lead lease its run was dispatched under (ADR 0186 items 2 and 3). The
// run must use the same Jira account as the poller: the lead: labels count
// only when that account added them, and only its removal is a release.
type LeaseClient interface {
	GetMyself(ctx context.Context) (*jira.User, error)
	GetIssue(ctx context.Context, issueIDOrKey string) (*jira.Issue, error)
	ListChangelogWithCompleteness(ctx context.Context, issueIDOrKey string) ([]jira.ChangelogEntry, bool, error)
	GetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string) (json.RawMessage, error)
	RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	CreateCommentWithProperties(ctx context.Context, issueIDOrKey, body string, properties []jira.CommentProperty) (*jira.Comment, error)
}

// Compile-time interface check.
var _ LeaseClient = (*jira.LiveClient)(nil)

// RunTarget names the repository a run works for, as its poller names it.
type RunTarget struct {
	Forge     string // TargetForgeGitHub or TargetForgeGitLab
	Repo      string // owner/repo, or the GitLab project path
	GitLabURL string // for GitLab, the instance URL the poller was given
}

// options returns the poller options that derive target's coordination
// identity and property keys.
func (t RunTarget) options() Options {
	return Options{TargetForge: t.Forge, TargetRepo: t.Repo, GitLabURL: t.GitLabURL}
}

// postScriptMargin is how much of the lease must be left when a lead's run
// confirms it, so that the run's writes end before another repository can
// take the lead.
const postScriptMargin = 5 * time.Minute

// dispatchClockSkew is how far a transport's dispatch time may run ahead of
// Jira's clock when CheckLease places it in a lead turn.
const dispatchClockSkew = 2 * time.Minute

// RunTurn identifies the lead turn a run was dispatched for (ADR 0186 item
// 2). The poller names the turn in the dispatched event payload (see
// ParseRunTurn); a transport that carries only the normalized event, such as
// a GitLab pipeline, gives the time its dispatch was created instead.
type RunTurn struct {
	Request      time.Time `json:"request,omitzero"`       // when the step's request was made
	LeadAt       time.Time `json:"lead_at,omitzero"`       // when the turn's lead: label was added
	DispatchedAt time.Time `json:"dispatched_at,omitzero"` // when the run's dispatch was created, if LeadAt is unknown
}

// coordinationMember is the event payload member in which the poller names
// the lead turn of a dispatched run.
const coordinationMember = "_coordination"

// runTurnJSON is the coordinationMember of an event payload.
type runTurnJSON struct {
	Agent   string `json:"agent"`
	Request string `json:"request"`
	LeadAt  string `json:"lead_at"`
}

// withRunTurn returns payload with its coordinationMember naming the lead
// turn of agent's step opened by request that took the lead at leadAt.
func withRunTurn(payload json.RawMessage, agent string, request, leadAt time.Time) (json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(payload, &members); err != nil {
		return nil, fmt.Errorf("parse event payload: %w", err)
	}
	if members == nil {
		return nil, errors.New("event payload is not a JSON object")
	}
	turn, err := json.Marshal(runTurnJSON{
		Agent:   agent,
		Request: request.UTC().Format(time.RFC3339Nano),
		LeadAt:  leadAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, err
	}
	members[coordinationMember] = turn
	return json.Marshal(members)
}

// ParseRunTurn returns the lead turn of agent's step that a dispatched event
// payload names, and whether it names one.
func ParseRunTurn(payload []byte, agent string) (RunTurn, bool) {
	var members struct {
		Turn *runTurnJSON `json:"_coordination"`
	}
	if json.Unmarshal(payload, &members) != nil || members.Turn == nil || members.Turn.Agent != agent {
		return RunTurn{}, false
	}
	request, err := time.Parse(time.RFC3339Nano, members.Turn.Request)
	if err != nil {
		return RunTurn{}, false
	}
	leadAt, err := time.Parse(time.RFC3339Nano, members.Turn.LeadAt)
	if err != nil {
		return RunTurn{}, false
	}
	return RunTurn{Request: request, LeadAt: leadAt}, true
}

// Lease is CheckLease's reading of a run's lead lease.
type Lease struct {
	Held     bool
	Reason   string // why the lease is not held, when Held is false
	issueKey string
	label    string // the run's lead: label
	target   RunTarget
	agent    string
	turn     RunTurn // the confirmed turn: its request and lead time
}

// Turn returns the lead turn a held lease confirmed, with its request and
// lead time filled in.
func (l Lease) Turn() RunTurn { return l.turn }

// CheckLease reports whether target still holds the lead lease of agent's
// step on issueKey that its run was dispatched for (ADR 0186 items 2 and 3):
// the lead turn that turn names is still the step's live lease at now, with
// at least postScriptMargin of it left. A turn known only by its dispatch
// time is the turn the poller recorded in the issue's request holds, which
// must have started before that dispatch, so a rerun of an older run never
// passes for a newer turn of the same repository. Anything it cannot
// confirm, such as an incomplete changelog or a run that names no turn,
// reads as not held, so the run's writes are skipped and a later lead turn
// runs the step again. An error means the lease could not be read at all.
func CheckLease(ctx context.Context, c LeaseClient, target RunTarget, issueKey, agent string, turn RunTurn, now time.Time) (Lease, error) {
	return checkLease(ctx, c, target, issueKey, agent, turn, now, postScriptMargin)
}

// ConfirmTurn reports whether target still holds the lead lease of turn,
// as CheckLease does but with no margin: for a write the run makes right
// after a CheckLease that left it the margin, such as repo-finder's apply.
func ConfirmTurn(ctx context.Context, c LeaseClient, target RunTarget, issueKey, agent string, turn RunTurn, now time.Time) (Lease, error) {
	return checkLease(ctx, c, target, issueKey, agent, turn, now, 0)
}

func checkLease(ctx context.Context, c LeaseClient, target RunTarget, issueKey, agent string, turn RunTurn, now time.Time, margin time.Duration) (Lease, error) {
	opts := target.options()
	repoID, err := repoIdentity(opts)
	if err != nil {
		return Lease{}, err
	}
	label, err := formatCoordLabel(coordLead, repoID)
	if err != nil {
		return Lease{}, err
	}
	lease := Lease{issueKey: issueKey, label: label, target: target, agent: agent}
	notHeld := func(format string, args ...any) (Lease, error) {
		lease.Reason = fmt.Sprintf(format, args...)
		return lease, nil
	}
	if turn.LeadAt.IsZero() && turn.DispatchedAt.IsZero() {
		return notHeld("the run's dispatch names no lead turn of the %s step on %s", agent, issueKey)
	}

	request, leadAt := turn.Request, turn.LeadAt
	if request.IsZero() || leadAt.IsZero() {
		p := &Poller{opts: opts}
		raw, err := c.GetEntityProperty(ctx, issueKey, p.holdsKey())
		if errors.Is(err, forge.ErrNotFound) {
			return notHeld("the poller holds no step on %s", issueKey)
		}
		if err != nil {
			return Lease{}, fmt.Errorf("get holds property: %w", err)
		}
		// The run does not know the poller's backfill window; an expired
		// hold still names the step, and the poller stops it on its own.
		holds, expired := p.parseHolds(raw)
		for key, t := range expired {
			holds[key] = t
		}
		if request.IsZero() {
			request = stepStart(holds, agent)
		}
		if request.IsZero() {
			return notHeld("the poller holds no %s step on %s", agent, issueKey)
		}
		if leadAt.IsZero() {
			leadAt = holds[runKey(agent)]
			if leadAt.IsZero() {
				return notHeld("the poller recorded no %s run for %s", agent, issueKey)
			}
			if turn.DispatchedAt.Add(dispatchClockSkew).Before(leadAt) {
				return notHeld("the run was dispatched at %s, before the %s lead turn of %s on %s began", turn.DispatchedAt.UTC().Format(time.RFC3339), agent, repoID, issueKey)
			}
		}
	}

	me, err := c.GetMyself(ctx)
	if err != nil {
		return Lease{}, fmt.Errorf("get the Jira account: %w", err)
	}
	selfID := ""
	if me != nil {
		selfID = userID(*me)
	}
	if selfID == "" {
		return Lease{}, errors.New("the Jira account has no account ID")
	}
	issue, err := c.GetIssue(ctx, issueKey)
	if err != nil {
		return Lease{}, fmt.Errorf("get issue %s: %w", issueKey, err)
	}
	if issue == nil {
		return Lease{}, fmt.Errorf("get issue %s: no issue returned", issueKey)
	}
	changelog, complete, err := c.ListChangelogWithCompleteness(ctx, issueKey)
	if err != nil {
		return Lease{}, fmt.Errorf("list changelog of %s: %w", issueKey, err)
	}
	if !complete {
		return notHeld("the changelog of %s could not be read to its end", issueKey)
	}
	created, _ := parseJiraTimestamp(issue.Fields.Created)
	st := deriveCoordState(coordInput{
		changelog: changelog,
		created:   created,
		creator:   issue.Fields.Creator,
		current:   issue.Fields.Labels,
		selfID:    selfID,
		// The lease reads no force-target:, the one label a person writes.
		isPerson: func(jira.User) bool { return false },
	})
	v := evalStep(&st, agent, request, now, repoID)
	if v.state != stepLeading || !v.leader.addedAt.Equal(leadAt) {
		return notHeld("%s no longer holds the lead of the %s step on %s that its run was dispatched for; if the run's Jira account is not the poller's, the poller's lead: label does not count", repoID, agent, issueKey)
	}
	if left := leaseEnd(v.leader).Sub(now); left < margin {
		return notHeld("the lead lease of %s on %s ends in %s, too soon for the run's writes", repoID, issueKey, left.Round(time.Second))
	}
	lease.Held = true
	lease.turn = RunTurn{Request: request, LeadAt: leadAt}
	return lease, nil
}

// Release removes the run's lead: label. Removed by the shared account
// before the lease ends, it releases the lease: the step is done (ADR 0186
// item 3). Call it only once the run's writes succeeded. It confirms the
// turn again first, so a run whose lease ran out never removes the label of
// a newer turn of the same repository.
func (l Lease) Release(ctx context.Context, c LeaseClient) error {
	if !l.Held {
		return errors.New("the lead lease is not held")
	}
	again, err := checkLease(ctx, c, l.target, l.issueKey, l.agent, l.turn, time.Now(), 0)
	if err != nil {
		return fmt.Errorf("confirm the lead lease again: %w", err)
	}
	if !again.Held {
		return fmt.Errorf("the lead lease ended before its release: %s", again.Reason)
	}
	return c.RemoveIssueLabel(ctx, l.issueKey, l.label)
}

// Stop stops the run's step for a person after a failure that another lead
// turn would meet again (ADR 0186 item 3). It confirms the turn again, posts
// a comment that says why and carries the step in stopProperty, adds
// fs:<agent>:needs-human (removing first one left from an earlier step, so
// the stop is recorded for this step), and removes the run's lead: label.
// The comment goes first, so a stop is never recorded unexplained.
func (l Lease) Stop(ctx context.Context, c LeaseClient, reason string) error {
	if !l.Held {
		return errors.New("the lead lease is not held")
	}
	again, err := checkLease(ctx, c, l.target, l.issueKey, l.agent, l.turn, time.Now(), 0)
	if err != nil {
		return fmt.Errorf("confirm the lead lease again: %w", err)
	}
	if !again.Held {
		return fmt.Errorf("the lead lease ended before the stop: %s", again.Reason)
	}
	value, err := json.Marshal(stopMark{Agent: l.agent, Step: l.turn.Request.UTC().Format(time.RFC3339Nano), Reason: reason})
	if err != nil {
		return err
	}
	if _, err := c.CreateCommentWithProperties(ctx, l.issueKey, stopCommentBody(l.agent, reason), []jira.CommentProperty{{Key: stopProperty, Value: value}}); err != nil {
		return fmt.Errorf("explain the stop: %w", err)
	}
	label := needsHumanLabel(l.agent)
	if err := c.RemoveIssueLabel(ctx, l.issueKey, label); err != nil {
		return fmt.Errorf("remove an earlier %s: %w", label, err)
	}
	if err := c.AddIssueLabel(ctx, l.issueKey, label); err != nil {
		return fmt.Errorf("add %s: %w", label, err)
	}
	if err := c.RemoveIssueLabel(ctx, l.issueKey, l.label); err != nil {
		return fmt.Errorf("remove %s: %w", l.label, err)
	}
	return nil
}

// RepositoryIdentity returns target's identity in coordination labels: a
// lowercase <host>/<path>, as the poller names it.
func RepositoryIdentity(target RunTarget) (string, error) {
	return repoIdentity(target.options())
}

// ValidRepositoryIdentity reports whether id is a lowercase <host>/<path>
// that a coordination label may carry.
func ValidRepositoryIdentity(id string) bool { return validRepoID(id) }

// TargetLabel returns the target: label that names repoID as a code target
// (ADR 0186 item 4). Only fullsend host code with the shared Jira account
// may add it.
func TargetLabel(repoID string) (string, error) { return formatCoordLabel(coordTarget, repoID) }

// IsReservedLabel reports whether label is a coordination label that only
// fullsend's host code writes (candidate:, lead:, retry:, target:) or a
// person writes (force-target:), matched case-insensitively, malformed
// values included (ADR 0186 items 1 and 8).
func IsReservedLabel(label string) bool { return isReservedLabel(label) }

// NeedsHumanLabel returns fs:<agent>:needs-human, the label that stops a
// step of agent for a person (ADR 0186 item 3).
func NeedsHumanLabel(agent string) string { return needsHumanLabel(agent) }

// StepCandidates returns the repositories that registered for agent's step
// on issueKey in time to take part, sorted: those whose candidate: label,
// added by the shared account, is on the issue and was added before the
// step's registration closed (ADR 0186 items 2 and 7). The step is the one
// request opened, the request of the run's lead turn; a zero request reads
// it from target's request holds, as CheckLease does. An incomplete
// changelog is an error, so no candidate is missed.
func StepCandidates(ctx context.Context, c LeaseClient, target RunTarget, issueKey, agent string, request time.Time) ([]string, error) {
	if request.IsZero() {
		p := &Poller{opts: target.options()}
		raw, err := c.GetEntityProperty(ctx, issueKey, p.holdsKey())
		if errors.Is(err, forge.ErrNotFound) {
			return nil, fmt.Errorf("the poller holds no step on %s", issueKey)
		}
		if err != nil {
			return nil, fmt.Errorf("get holds property: %w", err)
		}
		holds, expired := p.parseHolds(raw)
		for key, t := range expired {
			holds[key] = t
		}
		request = stepStart(holds, agent)
	}
	if request.IsZero() {
		return nil, fmt.Errorf("the poller holds no %s step on %s", agent, issueKey)
	}
	me, err := c.GetMyself(ctx)
	if err != nil {
		return nil, fmt.Errorf("get the Jira account: %w", err)
	}
	if me == nil || userID(*me) == "" {
		return nil, errors.New("the Jira account has no account ID")
	}
	issue, err := c.GetIssue(ctx, issueKey)
	if err != nil {
		return nil, fmt.Errorf("get issue %s: %w", issueKey, err)
	}
	if issue == nil {
		return nil, fmt.Errorf("get issue %s: no issue returned", issueKey)
	}
	changelog, complete, err := c.ListChangelogWithCompleteness(ctx, issueKey)
	if err != nil {
		return nil, fmt.Errorf("list changelog of %s: %w", issueKey, err)
	}
	if !complete {
		return nil, fmt.Errorf("the changelog of %s could not be read to its end", issueKey)
	}
	created, _ := parseJiraTimestamp(issue.Fields.Created)
	st := deriveCoordState(coordInput{
		changelog: changelog,
		created:   created,
		creator:   issue.Fields.Creator,
		current:   issue.Fields.Labels,
		selfID:    userID(*me),
		isPerson:  func(jira.User) bool { return false },
	})
	regClose := request.Add(registrationWindow)
	var out []string
	for repo, at := range st.candidates {
		if !at.After(regClose) {
			out = append(out, repo)
		}
	}
	slices.Sort(out)
	return out, nil
}
