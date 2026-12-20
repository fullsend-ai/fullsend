package repos

import (
	"context"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
)

// gitlabIssueEventsNeeded reports whether the managed GitLab project webhook
// must subscribe to issue events (#10174). Note and merge request events are
// always on: slash commands, review, fix and retro need them. Issue events
// route only through the stages in dispatch.IssueEventStages (triage on an
// opened issue, code on the ready-to-code label), so they stay on while any
// of those agents is routable for the repository, by the router's own rule
// (config.RoutedAgentNames, shared with the poller's buildRouter): an enabled
// agents: entry, or a built-in agent no entry explicitly disables. The
// router never reads the roles: key, so roles do not turn issue events off.
// Jira flows are unaffected: the Jira poller does not read GitLab webhooks.
//
// The configuration is the committed .fullsend/config.yaml and
// config.base.yaml on the default branch, the files the dispatcher job loads.
// It fails open: a file that cannot be read or parsed, or no configuration at
// all (a fresh install whose initialization merge request is still open),
// leaves issue events on. Turning an event off is the only step that can lose
// anything, and the poller's schedule is the backstop for what a webhook
// misses, so a wrong "needed" only costs a few extra no-op dispatcher jobs.
// Install and the drift probe both call this, so enabling an agent later turns
// the events back on at the next install without the probe reporting the new
// flags as drift.
func gitlabIssueEventsNeeded(ctx context.Context, client forge.Client, owner, repo string) bool {
	overlay, err := readOptionalFile(ctx, client, owner, repo, preset.OverlayPath)
	if err != nil {
		return true
	}
	base, err := readOptionalFile(ctx, client, owner, repo, preset.BasePath)
	if err != nil {
		return true
	}
	if overlay == nil && base == nil {
		return true
	}
	cfg, err := config.ParsePerRepoConfigWriterLayered(overlay, base)
	if err != nil {
		return true
	}
	routed := config.RoutedAgentNames(cfg.AgentEntries())
	for _, stage := range dispatch.IssueEventStages() {
		if slices.ContainsFunc(routed, func(n string) bool { return strings.EqualFold(n, stage) }) {
			return true
		}
	}
	return false
}
