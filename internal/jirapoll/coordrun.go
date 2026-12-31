package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Lease is CheckLease's reading of a run's lead lease.
type Lease struct {
	Held     bool
	Reason   string // why the lease is not held, when Held is false
	issueKey string
	label    string // the run's lead: label
}

// CheckLease reports whether target still holds the lead lease of agent's
// step on issueKey that its run was dispatched for (ADR 0186 items 2 and 3).
// The poller records, in the issue's request holds, the step's request and
// the lead turn it dispatched the run for; the lease is held when that turn
// is still the step's live lease at now, with at least postScriptMargin of it
// left. Anything it cannot confirm, such as an incomplete changelog or no
// recorded run, reads as not held, so the run's writes are skipped and a
// later lead turn runs the step again. An error means the lease could not be
// read at all.
func CheckLease(ctx context.Context, c LeaseClient, target RunTarget, issueKey, agent string, now time.Time) (Lease, error) {
	opts := target.options()
	repoID, err := repoIdentity(opts)
	if err != nil {
		return Lease{}, err
	}
	label, err := formatCoordLabel(coordLead, repoID)
	if err != nil {
		return Lease{}, err
	}
	lease := Lease{issueKey: issueKey, label: label}
	notHeld := func(format string, args ...any) (Lease, error) {
		lease.Reason = fmt.Sprintf(format, args...)
		return lease, nil
	}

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
	request, run := holds[agent], holds[runKey(agent)]
	if request.IsZero() {
		return notHeld("the poller holds no %s step on %s", agent, issueKey)
	}
	if run.IsZero() {
		return notHeld("the poller recorded no %s run for %s", agent, issueKey)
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
	if v.state != stepLeading || !v.leader.addedAt.Equal(run) {
		return notHeld("%s no longer holds the lead of the %s step on %s that its run was dispatched for; if the run's Jira account is not the poller's, the poller's lead: label does not count", repoID, agent, issueKey)
	}
	if left := leaseEnd(v.leader).Sub(now); left < postScriptMargin {
		return notHeld("the lead lease of %s on %s ends in %s, too soon for the run's writes", repoID, issueKey, left.Round(time.Second))
	}
	lease.Held = true
	return lease, nil
}

// Release removes the run's lead: label. Removed by the shared account
// before the lease ends, it releases the lease: the step is done (ADR 0186
// item 3). Call it only once the run's writes succeeded.
func (l Lease) Release(ctx context.Context, c LeaseClient) error {
	if !l.Held {
		return errors.New("the lead lease is not held")
	}
	return c.RemoveIssueLabel(ctx, l.issueKey, l.label)
}
