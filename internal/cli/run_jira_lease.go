package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// sharedJiraEnabled reports whether the run's Jira project is shared by
// several repositories that coordinate through labels (ADR 0186). It stays
// false until the shared_jira setting is wired, so no run checks a lease
// before then. Once wired, it must report true when it cannot tell, such as
// for a connection that failed to resolve, so confirmJiraLease fails closed.
var sharedJiraEnabled = func(jiraConn) bool { return false }

// jiraLeadAgents are the agents a shared Jira step runs only in its lead.
var jiraLeadAgents = map[string]bool{"triage": true}

// newJiraLeaseClient builds the client that reads and releases a run's
// lead lease; tests replace it.
var newJiraLeaseClient = func(conn config.ResolvedConnection) (jirapoll.LeaseClient, error) {
	return newJiraLiveClient(conn)
}

// jiraLeaseTimeout bounds the reads that confirm a lease and the write
// that releases it.
const jiraLeaseTimeout = 30 * time.Second

// jiraRunLease is the lead lease a run of a shared Jira project confirmed
// before its post-script, to release once the post-script succeeded.
type jiraRunLease struct {
	lease  jirapoll.Lease
	client jirapoll.LeaseClient
}

// confirmJiraLease decides whether the post-script of agentName may write,
// in a shared Jira project where only the lead of a step writes (ADR 0186
// items 2 and 3). Outside such a project, or for an agent that does not
// lead, it allows the post-script and returns no lease. Inside one, it
// allows the post-script only when the run still holds the lead lease it
// was dispatched under, and returns that lease to release afterwards;
// anything it cannot confirm refuses the post-script with the reason, so a
// later lead turn runs the step again instead of two repositories writing.
func confirmJiraLease(ctx context.Context, jc jiraConn, agentName string, opts statusOpts, forgePlatform string, now time.Time) (lease *jiraRunLease, refusal string) {
	if opts.trackerSource != "jira" || !jiraLeadAgents[agentName] || !sharedJiraEnabled(jc) {
		return nil, ""
	}
	conn, err := jc.get()
	if err != nil {
		return nil, redactFeedback(err.Error(), nil)
	}
	if opts.trackerProject == "" || opts.statusNum <= 0 {
		return nil, "missing work-item identity"
	}
	if opts.statusRepo == "" {
		return nil, "missing repository identity"
	}
	target := jirapoll.RunTarget{Repo: opts.statusRepo}
	switch forgePlatform {
	case repos.ForgeGitHub:
		target.Forge = jirapoll.TargetForgeGitHub
	case repos.ForgeGitLab:
		target.Forge = jirapoll.TargetForgeGitLab
		// The poller's --gitlab-url defaults to gitlab.com, and so does the
		// run's GitLab client when no URL is set.
		raw, _ := gl.ResolveBaseURL("")
		if raw == "" {
			raw = gitLabDefaultURL
		}
		u, err := normalizeJiraGitLabURL(raw)
		if err != nil {
			return nil, err.Error()
		}
		target.GitLabURL = u
	default:
		return nil, fmt.Sprintf("shared Jira projects do not support forge %q", forgePlatform)
	}
	client, err := newJiraLeaseClient(conn)
	if err != nil {
		return nil, redactFeedback(err.Error(), nil)
	}
	leaseCtx, cancel := context.WithTimeout(ctx, jiraLeaseTimeout)
	defer cancel()
	issueKey := fmt.Sprintf("%s-%d", opts.trackerProject, opts.statusNum)
	got, err := jirapoll.CheckLease(leaseCtx, client, target, issueKey, agentName, now)
	if err != nil {
		return nil, "cannot read the lead lease: " + redactFeedback(err.Error(), nil)
	}
	if !got.Held {
		return nil, got.Reason
	}
	return &jiraRunLease{lease: got, client: client}, ""
}

// finish ends the run's lease once its post-script succeeded. Only a run
// whose agent succeeded finishes the step; after a failed agent (#8305) the
// lease runs out as a failed turn, so another lead retries.
func (l *jiraRunLease) finish(ctx context.Context, succeeded bool, printer *ui.Printer) {
	if l == nil {
		return
	}
	if !succeeded {
		printer.StepWarn("Jira lead lease kept: the agent failed, so the lease runs out as a failed turn and another lead may retry")
		return
	}
	l.release(ctx, printer)
}

// release ends the lease as a release: the step is done. A failure only
// warns; the lease then runs out and counts as a failed turn, so another
// lead may run the step again.
func (l *jiraRunLease) release(ctx context.Context, printer *ui.Printer) {
	if l == nil {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jiraLeaseTimeout)
	defer cancel()
	if err := l.lease.Release(releaseCtx, l.client); err != nil {
		printer.StepWarn("Failed to release the Jira lead lease; it runs out on its own and counts as a failed turn: " + redactFeedback(err.Error(), nil))
		return
	}
	printer.StepDone("Jira lead lease released")
}
