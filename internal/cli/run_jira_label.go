package cli

import (
	"context"
	"time"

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
