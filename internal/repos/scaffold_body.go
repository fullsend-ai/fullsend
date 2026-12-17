package repos

import (
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
)

// changeRequestTerms holds the forge-specific words used in the body of a
// scaffold change request: GitLab calls it a merge request and runs
// fullsend from a CI pipeline; GitHub and Forgejo call it a pull request
// and run fullsend from workflows.
type changeRequestTerms struct {
	short    string // "PR" or "MR"
	aShort   string // short with its indefinite article: "a PR" or "an MR"
	long     string // "pull request" or "merge request"
	runner   string // what the scaffold activates, e.g. "fullsend workflows"
	pin      string // what an upgrade re-pins, e.g. "fullsend reusable workflow pin"
	teardown string // what an uninstall tears down, e.g. "workflow teardown"
	settings string // what uninstall removes separately, e.g. "Repository variables and secrets"
}

// termsFor returns the change-request wording for forgeName. Any forge
// other than GitLab (including "" and Forgejo) uses GitHub's pull request
// wording.
func termsFor(forgeName string) changeRequestTerms {
	if forgeName == ForgeGitLab {
		return changeRequestTerms{
			short:    "MR",
			aShort:   "an MR",
			long:     "merge request",
			runner:   "the fullsend CI pipeline",
			pin:      "fullsend CI pipeline pin",
			teardown: "CI pipeline teardown",
			settings: "CI/CD variables",
		}
	}
	return changeRequestTerms{
		short:    "PR",
		aShort:   "a PR",
		long:     "pull request",
		runner:   "fullsend workflows",
		pin:      "fullsend reusable workflow pin",
		teardown: "workflow teardown",
		settings: "Repository variables and secrets",
	}
}

// freshInstallBody returns the change request body for a fresh per-repo
// installation on forgeName. cfg is the configuration the installation
// delivers; see gettingStartedSection.
func freshInstallBody(forgeName string, cfg config.PerRepoConfigReader) string {
	t := termsFor(forgeName)
	return fmt.Sprintf("This %s adds the fullsend scaffold files for per-repo installation.\n\n"+
		"Merge this %s to activate %s.", t.short, t.short, t.runner) +
		gettingStartedSection(forgeName, cfg)
}

// uninstallBody returns the change request body for scaffold file removal
// on forgeName.
func uninstallBody(forgeName string) string {
	t := termsFor(forgeName)
	return fmt.Sprintf("This %s removes the fullsend scaffold files from this repository.\n\n"+
		"Merge this %s to complete the %s. %s "+
		"are removed separately by `repos uninstall` and do not "+
		"require this %s to merge first.", t.short, t.short, t.teardown, t.settings, t.short)
}

// catalogEntry describes one built-in agent's slash command in the
// fresh-install "Getting started" section. target and description are
// rendered with the forge's terms.
type catalogEntry struct {
	agent       string
	target      func(t changeRequestTerms) string
	description func(t changeRequestTerms) string
	// gitlabAuto, when non-empty, states how GitLab's default routing
	// (internal/dispatch/router.go) runs the agent without a command.
	gitlabAuto string
}

// gettingStartedCatalog lists the built-in agents' /fs-* slash commands in
// config.ValidAgentNames order. TestPerRepoOnboardingCatalog pins the
// GitHub rendering to reusable-dispatch.yml's routing so it cannot drift.
// See #2165.
var gettingStartedCatalog = []catalogEntry{
	{
		agent:  "triage",
		target: func(t changeRequestTerms) string { return "issue or " + t.short },
		description: func(changeRequestTerms) string {
			return "to categorize, label, and assess an issue."
		},
		// routeOpened: an opened GitLab work item routes to triage.
		gitlabAuto: "Triage also runs automatically when an issue is opened.",
	},
	{
		agent:  "code",
		target: func(changeRequestTerms) string { return "issue only" },
		description: func(t changeRequestTerms) string {
			return "to implement a fix for an issue and open " + t.aShort + "."
		},
	},
	{
		agent:  "review",
		target: func(t changeRequestTerms) string { return t.short + " only" },
		description: func(t changeRequestTerms) string {
			return "to review a " + t.long + "."
		},
		// routeOpened / routeSynchronized: an opened merge request, and
		// new commits on a same-project merge request, route to review.
		gitlabAuto: "Review also runs automatically when a merge request is opened " +
			"and when a merge request from the same project receives new commits.",
	},
	{
		agent:  "fix",
		target: func(t changeRequestTerms) string { return t.short + " only" },
		description: func(t changeRequestTerms) string {
			return "to address review feedback on a " + t.long + "."
		},
	},
	{
		agent:  "retro",
		target: func(t changeRequestTerms) string { return "issue or " + t.short },
		description: func(changeRequestTerms) string {
			return "to analyze completed work and propose improvements."
		},
	},
	{
		agent:  "prioritize",
		target: func(t changeRequestTerms) string { return "issue or " + t.short },
		description: func(changeRequestTerms) string {
			return "to score an issue for project board ranking."
		},
	},
}

// gettingStartedSection renders the "Getting started" section of the
// fresh-install body so users discover the /fs-* slash commands at their
// first touchpoint. It lists only the built-in agents cfg enables (see
// builtinAgentEnabled); a nil cfg lists every built-in agent. When no
// built-in agent is enabled the section is omitted.
func gettingStartedSection(forgeName string, cfg config.PerRepoConfigReader) string {
	t := termsFor(forgeName)
	var b strings.Builder
	for _, e := range gettingStartedCatalog {
		if !builtinAgentEnabled(cfg, e.agent) {
			continue
		}
		fmt.Fprintf(&b, "\n- `/fs-%s` (%s) — Invoke the [%s](https://fullsend.sh/docs/agents/%s) agent %s",
			e.agent, e.target(t), e.agent, e.agent, e.description(t))
		if forgeName == ForgeGitLab && e.gitlabAuto != "" {
			b.WriteString(" ")
			b.WriteString(e.gitlabAuto)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\n## Getting started\n\n" +
		fmt.Sprintf("Once this %s is merged, interact with fullsend by commenting one of these "+
			"slash commands. The supported target (issue and/or %s) is shown for each:\n", t.short, t.long) +
		b.String()
}

// builtinAgentEnabled reports whether cfg enables the built-in agent name:
// the configured roles select it (config.BuiltinAgentSelected) and no
// agents: entry sets enabled: false for it, the rule the GitLab poller's
// router applies (buildRouter in internal/cli/poll.go). A nil cfg enables
// every built-in agent.
func builtinAgentEnabled(cfg config.PerRepoConfigReader, name string) bool {
	if cfg == nil {
		return true
	}
	return config.BuiltinAgentSelected(name, cfg.ConfigRoles()) &&
		!config.IsAgentExplicitlyDisabled(cfg.AgentEntries(), name)
}

// deliveredConfig parses the per-repo configuration carried by files: the
// .fullsend/config.yaml overlay layered over .fullsend/config.base.yaml.
// It returns nil when files carry neither layer or the configuration does
// not parse, so the caller cannot tell which agents are enabled.
func deliveredConfig(files []forge.TreeFile) config.PerRepoConfigReader {
	var overlay, base []byte
	found := false
	for _, f := range files {
		if f.Delete {
			continue
		}
		var dst *[]byte
		switch f.Path {
		case ".fullsend/" + config.OverlayConfigFile:
			dst = &overlay
		case preset.BasePath:
			dst = &base
		default:
			continue
		}
		content, err := f.Bytes()
		if err != nil {
			return nil
		}
		*dst = content
		found = true
	}
	if !found {
		return nil
	}
	cfg, err := config.ParsePerRepoConfigWriterLayered(overlay, base)
	if err != nil {
		return nil
	}
	return cfg
}
