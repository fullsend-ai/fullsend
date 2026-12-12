package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// reportConfigLoadFailure posts a failure status comment carrying loadErr
// when `fullsend run` cannot load its config.yaml (#9098). The run still
// fails closed: an unparseable config is never replaced by defaults, since
// that could bypass an explicit allowed_remote_resources (including a
// deny-all). Without this comment the run would exit before the regular
// status notifier is set up, so the PR or issue only ever saw a generic
// "Interrupted" comment and the config error stayed in the job log.
//
// Jira-sourced runs are skipped: their status routing comes from the
// normalized event, which is resolved after config loading. All failures
// here are warnings only.
func reportConfigLoadFailure(ctx context.Context, agentName, fullsendDir, forgeFlag, eventFile string, sOpts statusOpts, runnerSecrets map[string]string, loadErr error, printer *ui.Printer) {
	if loadErr == nil || sOpts.statusRepo == "" || sOpts.statusNum <= 0 {
		return
	}
	if configErrEventClaimsJira(eventFile, fullsendDir) {
		printer.StepWarn("Config load failure not posted: Jira status routing is resolved after config loading")
		return
	}
	forgePlatform, err := detectForgePlatform(forgeFlag, nil)
	if err != nil {
		printer.StepWarn("Config load failure not posted: " + err.Error())
		return
	}
	// The detail lands on the issue or PR, where Actions log masking does
	// not apply, so it gets the same redaction as the regular completion.
	detail := redactFeedback("fullsend config could not be loaded, agent did not run: "+loadErr.Error(), runnerSecrets)
	reportRunStoppedEarly(ctx, agentName, fullsendDir, forgePlatform, sOpts, detail, "Config load failure", printer)
}

// reportRunStoppedEarly posts a start and a failure status comment carrying
// detail for a run that stops before the regular status notifier is set
// up. what names the stop in the printed messages.
//
// The harness (and so its role) is not loaded yet, so the agent name is
// used as the minting role, as reconcile-status does when neither the
// harness role nor a role input reached it. All failures here are
// warnings only.
func reportRunStoppedEarly(ctx context.Context, agentName, fullsendDir, forgePlatform string, sOpts statusOpts, detail, what string, printer *ui.Printer) {
	if sOpts.statusRepo == "" || sOpts.statusNum <= 0 {
		return
	}
	notifier, err := setupStatusNotifier(fullsendDir, agentName, forgePlatform, sOpts, printer)
	if err != nil {
		printer.StepWarn(what + " not posted: " + err.Error())
		return
	}

	description := titleCase(strings.ReplaceAll(agentName, "-", " "))
	pCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := notifier.PostStart(pCtx, description); err != nil {
		printer.StepWarn("Failed to post start status: " + err.Error())
	}
	// A nil error also means status_notifications suppressed the comment,
	// so only a failure is logged, as for the regular completion.
	if err := notifier.PostCompletionWithDetail(pCtx, description, "failure", detail); err != nil {
		printer.StepWarn("Failed to post " + strings.ToLower(what) + " status: " + err.Error())
	}
}

// configErrEventClaimsJira reports whether the run's event (from
// --event-file or the dispatch payload) names Jira as its source, or
// whether that cannot be determined from an unreadable --event-file.
func configErrEventClaimsJira(eventFile, fullsendDir string) bool {
	if eventFile != "" {
		data, err := os.ReadFile(eventFile)
		if err != nil {
			return true
		}
		var raw map[string]any
		if err := json.Unmarshal(data, &raw); err != nil {
			return true
		}
		return extractMapString(raw, "source", "system") == string(normevent.SystemJira)
	}
	return dispatchPayloadClaimsJira(fullsendDir)
}
