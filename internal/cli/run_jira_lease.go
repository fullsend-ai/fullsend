package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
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

// sharedJiraEnv is set to 1 for the run's scripts in a shared Jira project,
// where the agents' label guard reserves the coordination label prefixes.
const sharedJiraEnv = "FULLSEND_SHARED_JIRA"

// jiraLeadAgents are the agents a shared Jira step runs only in its lead.
var jiraLeadAgents = map[string]bool{"triage": true, "repo-finder": true}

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

// dispatchRunTurn returns the lead turn the run of agentName was dispatched
// for (ADR 0186 item 2). On GitHub the poller names it in the signed
// record's event payload. A GitLab pipeline carries only the normalized
// event, so the run gives the time GitLab created its pipeline, which a
// retried job keeps. With neither, it returns the zero turn, which no lease
// matches.
func dispatchRunTurn(fullsendDir, agentName, forgePlatform string) jirapoll.RunTurn {
	for _, payload := range dispatchEventPayloads(fullsendDir) {
		if turn, ok := jirapoll.ParseRunTurn(payload, agentName); ok {
			return turn
		}
	}
	if forgePlatform == repos.ForgeGitLab {
		if t, err := time.Parse(time.RFC3339, os.Getenv("CI_PIPELINE_CREATED_AT")); err == nil {
			return jirapoll.RunTurn{DispatchedAt: t}
		}
	}
	return jirapoll.RunTurn{}
}

// confirmJiraLease decides whether the post-script of agentName may write,
// in a shared Jira project where only the lead of a step writes (ADR 0186
// items 2 and 3). Outside such a project, or for an agent that does not
// lead, it allows the post-script and returns no lease. Inside one, it
// allows the post-script only when the run still holds the lead lease of
// the turn it was dispatched for (see dispatchRunTurn), and returns that
// lease to release afterwards; anything it cannot confirm refuses the
// post-script with the reason, so a later lead turn runs the step again
// instead of two repositories writing.
func confirmJiraLease(ctx context.Context, jc jiraConn, agentName string, opts statusOpts, forgePlatform string, turn jirapoll.RunTurn, now time.Time) (lease *jiraRunLease, refusal string) {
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
	target, refusal := jiraRunTarget(opts, forgePlatform)
	if refusal != "" {
		return nil, refusal
	}
	client, err := newJiraLeaseClient(conn)
	if err != nil {
		return nil, redactFeedback(err.Error(), nil)
	}
	leaseCtx, cancel := context.WithTimeout(ctx, jiraLeaseTimeout)
	defer cancel()
	issueKey := fmt.Sprintf("%s-%d", opts.trackerProject, opts.statusNum)
	got, err := jirapoll.CheckLease(leaseCtx, client, target, issueKey, agentName, turn, now)
	if err != nil {
		return nil, "cannot read the lead lease: " + redactFeedback(err.Error(), nil)
	}
	if !got.Held {
		return nil, got.Reason
	}
	return &jiraRunLease{lease: got, client: client}, ""
}

// jiraRunTarget names the repository a shared Jira run works for as the
// poller does, or says why it cannot.
func jiraRunTarget(opts statusOpts, forgePlatform string) (jirapoll.RunTarget, string) {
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
			return jirapoll.RunTarget{}, err.Error()
		}
		target.GitLabURL = u
	default:
		return jirapoll.RunTarget{}, fmt.Sprintf("shared Jira projects do not support forge %q", forgePlatform)
	}
	return target, ""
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

// fatalStepError marks a run failure that another lead turn would meet
// again, such as a harness that cannot be resolved (ADR 0186 item 3).
type fatalStepError struct {
	class string // why, in words safe to post on the issue
	err   error
}

func (e *fatalStepError) Error() string { return e.err.Error() }
func (e *fatalStepError) Unwrap() error { return e.err }

// fatalStep marks err as fatal for a shared Jira step, unless it is a
// timeout or a network failure, which a later turn may not meet.
func fatalStep(class string, err error) error {
	var netErr net.Error
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) {
		return err
	}
	return &fatalStepError{class: class, err: err}
}

// fatalStepClass returns why runErr stops a shared Jira step at once, or ""
// when another lead turn may succeed: a failure marked by fatalStep, or
// Jira or the forge refusing the run's credentials.
func fatalStepClass(runErr error) string {
	var f *fatalStepError
	if errors.As(runErr, &f) {
		return f.class
	}
	if errors.Is(runErr, forge.ErrForbidden) {
		return "Jira or the forge refused the run's credentials"
	}
	return ""
}

// stopJiraStepOnFatal stops the shared Jira step of agentName for a person
// when runErr is fatal (see fatalStepClass) and the run still holds the
// lead lease of the turn it was dispatched for (ADR 0186 item 3). Other
// failures are failed turns: the lease runs out and another lead retries.
// The comment names only the class of failure, never the error, which can
// carry private details.
func stopJiraStepOnFatal(ctx context.Context, runErr error, jc jiraConn, agentName string, opts statusOpts, forgePlatform, fullsendDir string, printer *ui.Printer) {
	class := fatalStepClass(runErr)
	if class == "" {
		return
	}
	lease, refusal := confirmJiraLease(ctx, jc, agentName, opts, forgePlatform, dispatchRunTurn(fullsendDir, agentName, forgePlatform), time.Now())
	if lease == nil {
		if refusal != "" {
			printer.StepWarn("The shared Jira step is not stopped for a person: the lead lease is not held: " + refusal)
		}
		return
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jiraLeaseTimeout)
	defer cancel()
	if err := lease.lease.Stop(stopCtx, lease.client, "the run failed in a way another lead turn would repeat: "+class); err != nil {
		printer.StepWarn("Failed to stop the shared Jira step for a person; its lease runs out as a failed turn: " + redactFeedback(err.Error(), nil))
		return
	}
	printer.StepDone("Stopped the shared Jira step for a person: " + class)
}
