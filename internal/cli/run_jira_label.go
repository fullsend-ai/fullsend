package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/repofinder"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// addJiraRunLabel is best-effort run-start bookkeeping, independent of status
// comments. It runs before sandbox setup so failed and cancelled runs count too.
// The label is the Jira connection's jira_agent_start_label (translated from
// tracker.jira.run_label for a legacy block).
func addJiraRunLabel(ctx context.Context, jc jiraConn, opts statusOpts, printer *ui.Printer) {
	if opts.trackerSource != "jira" {
		return
	}
	if jc.err == nil && jc.conn.JiraAgentStartLabel == "" {
		printer.StepDone("Jira run label skipped: connections.jira.jira_agent_start_label (or tracker.jira.run_label) is not configured")
		return
	}
	if jc.err == nil {
		if err := jc.conn.ValidateJiraAgentStartLabel(); err != nil {
			printer.StepWarn("Jira run label skipped: " + err.Error())
			return
		}
	}
	conn, err := jc.get()
	if err != nil {
		printer.StepWarn("Jira run label skipped: " + redactFeedback(err.Error(), nil))
		return
	}
	if opts.trackerProject == "" || opts.statusNum <= 0 {
		printer.StepWarn("Jira run label skipped: missing work-item identity")
		return
	}
	client, err := newJiraTrackerClient(conn)
	if err != nil {
		printer.StepWarn("Jira run label skipped: " + redactFeedback(err.Error(), nil))
		return
	}
	labelCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.AddIssueLabel(labelCtx, opts.trackerProject, opts.statusNum, conn.JiraAgentStartLabel); err != nil {
		printer.StepWarn("Failed to add Jira run label: " + redactFeedback(err.Error(), nil))
		return
	}
	printer.StepDone("Jira run label applied")
}

// removeJiraRequestLabel answers a Jira label request as its run starts
// (ADR 0096): when adding a label started this run, whether a person or a bot
// that ADR 0172 admits added it, that label comes off the issue, so adding it
// again asks again. Other labels and the run label stay. Like addJiraRunLabel
// it is best effort: a failure is a warning and the run goes on. A label left
// on starts no second run, because the poller reacts to a label being added,
// not to a label being present. A repo-finder run (ADR 0186) starts from
// a code request it does not answer: the label stays for the code run that
// starts once targets are set.
func removeJiraRequestLabel(ctx context.Context, jc jiraConn, agentName string, opts statusOpts, event map[string]any, printer *ui.Printer) {
	if extractMapString(event, "source", "system") != string(normevent.SystemJira) ||
		extractMapString(event, "transition", "kind") != string(normevent.TransitionLabelChanged) ||
		extractMapString(event, "transition", "label", "action") != "added" {
		return
	}
	label := extractMapString(event, "transition", "label", "name")
	if label == "" {
		return
	}
	if agentName == repofinder.Agent {
		printer.StepInfo(fmt.Sprintf("Jira request label %q stays on the issue: repo-finder chooses where code runs, and code answers the request", label))
		return
	}
	left := fmt.Sprintf("Jira request label %q left on the issue: ", label)
	conn, err := jc.get()
	if err != nil {
		printer.StepWarn(left + redactFeedback(err.Error(), nil))
		return
	}
	if label == conn.JiraAgentStartLabel {
		printer.StepWarn(left + "it is also the run label")
		return
	}
	if opts.trackerProject == "" || opts.statusNum <= 0 {
		printer.StepWarn(left + "missing work-item identity")
		return
	}
	client, err := newJiraTrackerClient(conn)
	if err != nil {
		printer.StepWarn(left + redactFeedback(err.Error(), nil))
		return
	}
	labelCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.RemoveIssueLabel(labelCtx, opts.trackerProject, opts.statusNum, label); err != nil {
		printer.StepWarn(fmt.Sprintf("Failed to remove Jira request label %q: %s", label, redactFeedback(err.Error(), nil)))
		return
	}
	printer.StepDone(fmt.Sprintf("Jira request label %q removed", label))
}
