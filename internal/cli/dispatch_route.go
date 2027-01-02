package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/celtrigger"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/triggermode"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Route decisions printed by `fullsend dispatch --route <agent>`.
const (
	// routeRun: the agent's agents[].trigger matched an authorized event.
	routeRun = "run"
	// routeSkip: the agent must not run for this event.
	routeSkip = "skip"
	// routeBash: the bash router in reusable-dispatch.yml keeps deciding:
	// the repository set no agents[].trigger for the agent, the event is not
	// one the agent's CEL route covers, or the kill switch or a disabled
	// agent entry is left to the route job's own checks.
	routeBash = "bash"
)

// routableAgent is a built-in agent whose routing a CEL trigger may decide
// through --route. It still runs in its own reusable-dispatch.yml job;
// --route only answers whether that job starts.
//
// Adding an agent takes an entry here, its event gate in the route job's
// "Detect CEL route opt-in" step, and tests.
type routableAgent struct {
	// accepts reports whether the event is one this agent's CEL route
	// covers. Other events keep bash routing (routeBash).
	accepts func(*normevent.Event) bool
}

var routableAgents = map[string]routableAgent{
	"prioritize": {accepts: prioritizeRouteAccepts},
	"retro":      {accepts: retroRouteAccepts},
	"review":     {accepts: reviewRouteAccepts},
	"triage":     {accepts: triageRouteAccepts},
}

// retroRouteAccepts covers the events bash routes to retro: a pull request
// closed (merged or not), and /fs-retro on an issue or a pull request.
func retroRouteAccepts(e *normevent.Event) bool {
	if e.Entity.Kind == normevent.EntityChangeProposal &&
		(e.Transition.Kind == normevent.TransitionClosed || e.Transition.Kind == normevent.TransitionMerged) {
		return true
	}
	return e.Transition.Kind == normevent.TransitionCommentAdded &&
		e.Transition.Comment != nil && e.Transition.Comment.Command == "/fs-retro"
}

// isGitHubClosedPRRetro reports whether retro routing is deciding a GitHub
// pull-request close or merge. These events require a fixed write floor even
// when the selected harness has a lower role or the actor is a registered bot.
func isGitHubClosedPRRetro(agent string, event *normevent.Event) bool {
	if agent != "retro" || event == nil || event.Source.System != normevent.SystemGitHub ||
		event.Entity.Kind != normevent.EntityChangeProposal {
		return false
	}
	return event.Transition.Kind == normevent.TransitionClosed ||
		event.Transition.Kind == normevent.TransitionMerged
}

// isGitHubRetroSlashCommand reports whether retro routing is deciding an
// explicit /fs-retro command. These comments need the same fixed write floor
// as closed pull requests, regardless of the selected harness role.
func isGitHubRetroSlashCommand(agent string, event *normevent.Event) bool {
	return agent == "retro" && event != nil && event.Source.System == normevent.SystemGitHub &&
		event.Transition.Kind == normevent.TransitionCommentAdded &&
		event.Transition.Comment != nil && event.Transition.Comment.Command == "/fs-retro"
}

// reviewRouteAccepts covers pull request events and comments on a pull
// request: bash routes /fs-review only on pull requests, and a review needs
// one. It accepts a closed pull request, but the route job's opt-in step
// sends that event to retro, never to review.
func reviewRouteAccepts(e *normevent.Event) bool {
	if e.Entity.Kind == normevent.EntityChangeProposal {
		return true
	}
	return e.Transition.Kind == normevent.TransitionCommentAdded && e.Entity.LinkedChangeProposal != nil
}

// triageRouteAccepts covers issue events and issue comments: bash routes
// triage from issues opened, edited and labeled, and /fs-triage only when the
// issue has no linked pull request. Pull request events and comments on a
// pull request are not triage's.
func triageRouteAccepts(e *normevent.Event) bool {
	if e.Entity.Kind != normevent.EntityWorkItem {
		return false
	}
	// Other forges keep the historical issue-or-PR comment routing.
	if e.Source.System == normevent.SystemGitHub && e.Transition.Kind == normevent.TransitionCommentAdded {
		return e.Entity.LinkedChangeProposal == nil
	}
	switch e.Transition.Kind {
	case normevent.TransitionCommentAdded:
		return true
	case normevent.TransitionOpened, normevent.TransitionEdited, normevent.TransitionLabelChanged:
		return e.Entity.LinkedChangeProposal == nil
	default:
		return false
	}
}

// isGitHubTriagePRComment reports a GitHub /fs-triage comment on a pull
// request. The workflow skips this event before evaluating a triage trigger.
func isGitHubTriagePRComment(e *normevent.Event) bool {
	return e.Source.System == normevent.SystemGitHub &&
		e.Entity.Kind == normevent.EntityWorkItem &&
		e.Entity.LinkedChangeProposal != nil &&
		e.Transition.Kind == normevent.TransitionCommentAdded &&
		e.Transition.Comment != nil &&
		e.Transition.Comment.Command == "/fs-triage"
}

// prioritizeRouteAccepts covers comments on an issue or a pull request: bash
// routes /fs-prioritize on either. The scheduled scoring path calls
// reusable-prioritize.yml directly and never reaches --route.
func prioritizeRouteAccepts(e *normevent.Event) bool {
	return e.Entity.Kind == normevent.EntityWorkItem && e.Transition.Kind == normevent.TransitionCommentAdded
}

// routableOrModeGate reports whether --route accepts the agent. Code and
// fix have no CEL route; --route only applies their trigger modes and
// otherwise leaves the decision to bash.
func routableOrModeGate(agent string) bool {
	if _, ok := routableAgents[agent]; ok {
		return true
	}
	return agent == "code" || agent == "fix"
}

// supportedRouteAgents lists every agent --route accepts, including code
// and fix, which are mode-gate only.
func supportedRouteAgents() string {
	return "code, fix, " + routableAgentNames()
}

// routableAgentNames lists the routable agents for error messages.
func routableAgentNames() string {
	names := make([]string, 0, len(routableAgents))
	for name := range routableAgents {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// routeDecision is the one-line JSON answer of `fullsend dispatch --route`.
type routeDecision struct {
	Agent    string `json:"agent"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	// A vendored CLI predating trigger modes can return a valid decision
	// while ignoring the block. The workflow checks this before using it.
	ConfigSchema int `json:"config_schema"`
	// Harness names the harness the decision used: "config:<source>" for a
	// config-registered harness, "agents@<sha>" for the agents-repo fallback.
	Harness string `json:"harness,omitempty"`
}

type routeOpts struct {
	agent     string
	configDir string
	event     *normevent.Event
	// forgeClient resolves the agents-repo ref for the fallback. When nil,
	// an unauthenticated GitHub client is used (fullsend-ai/agents is public).
	forgeClient forge.Client
	// fetchPolicy overrides fetch.DefaultPolicy. The dispatch command
	// passes its host-admitting policy (newDispatchFetchPolicy); tests
	// inject their own.
	fetchPolicy *fetch.FetchPolicy
	printer     *ui.Printer
}

// routeBuiltinAgent decides whether a built-in agent runs for an event.
// Routing moves to CEL only when the repository sets agents[].trigger on the
// agent's entry in config.yaml. A harness trigger: never opts in, whether the
// user's own harness writes it or inherits it through base: (the default
// harnesses' triggers keep bash routing until the cutover, #2902).
//
// Trigger modes (ADR 0110) are checked after the kill switch and a disabled
// entry, and before the missing-trigger bash decision. A disabled mode
// returns routeSkip even when a CEL trigger would match. Code and fix have
// no CEL route; --route only applies their modes and otherwise returns
// routeBash. The check follows the actor who made the change. An event whose
// source system is not GitHub keeps the existing router.
//
// A bot denied by the bot-role lookup (no registered role, or a failed
// lookup) returns routeSkip first, ahead of every error and bash decision
// below, except when the agent's entry sets trigger_modes without
// agents[].trigger: that entry keeps bash routing for the bot. Without a config trigger the decision is routeBash, and so it is for
// the kill switch, a disabled entry and an event outside the agent's CEL
// route. A bot's comment returns routeSkip. Otherwise the event must pass the
// dispatch authorization gate, including the threshold for the harness
// role:, and the trigger must match. The harness is resolved the way
// `fullsend run` does (a config entry with source:, else the agents-repo
// fallback at the lockstep ref) to name it in the decision and read its
// role.
//
// An invalid trigger or agent list is an error for every actor except such a
// denied bot, so the route job keeps the bash stage. A valid trigger that fails to evaluate on
// the event returns routeSkip.
func routeBuiltinAgent(ctx context.Context, o routeOpts) (routeDecision, error) {
	d := routeDecision{Agent: o.agent}
	if o.event == nil {
		return d, fmt.Errorf("event is required")
	}
	if o.agent == "code" || o.agent == "fix" {
		return routeModeGateOnly(o)
	}
	agent, ok := routableAgents[o.agent]
	if !ok {
		return d, fmt.Errorf("unsupported --route agent %q (supported: %s)", o.agent, supportedRouteAgents())
	}

	// A bot the lookup denied is skipped before any config or trigger
	// validation can return an error or the bash decision, either of which
	// keeps the route job's bash stage. The permanent label-added exception
	// skips the denial the same way, as in harnessdispatch.authorizeEvent,
	// which allows label-added before it reads the lookup fields. An entry
	// that sets only trigger_modes (no agents[].trigger) is exempt: the
	// denial gates CEL routing, so such an entry keeps bash routing for the
	// bot, and bash applies its own bot-role checks.
	denial := ""
	if reason := botRoleDenialReason(o.event.Actor); reason != "" && !isGitHubLabelAdded(o.event) {
		denial = reason
	}

	cfg, err := config.LoadConfig(o.configDir, config.LoadOpts{MissingOK: true})
	if err != nil {
		if denial != "" {
			return withDecision(d, routeSkip, denial), nil
		}
		return d, err
	}
	entry := findConfigAgentEntry(cfg.AgentEntries(), o.agent)
	modeOnly := entry != nil && strings.TrimSpace(entry.Trigger) == "" && entry.TriggerModes.Set()
	if denial != "" && !modeOnly {
		return withDecision(d, routeSkip, denial), nil
	}
	// The route job's own kill-switch and agent-enabled checks report these
	// cases loudly, so leave the decision to the bash router.
	if cfg.IsKillSwitchActive() {
		return withDecision(d, routeBash, "kill switch active"), nil
	}
	if config.IsAgentExplicitlyDisabled(cfg.AgentEntries(), o.agent) {
		return withDecision(d, routeBash, "agent disabled in config"), nil
	}
	if skip, reason := triggerModeSkip(o.agent, entry, o.event); skip {
		return withDecision(d, routeSkip, reason), nil
	}
	configTrigger := ""
	if entry != nil {
		configTrigger = strings.TrimSpace(entry.Trigger)
	}
	if configTrigger == "" {
		return withDecision(d, routeBash, "no agents[].trigger"), nil
	}
	if err := celtrigger.Validate(configTrigger); err != nil {
		return d, fmt.Errorf("invalid %s agents[].trigger: %w", o.agent, err)
	}
	if !agent.accepts(o.event) {
		if o.agent == "triage" && isGitHubTriagePRComment(o.event) {
			return withDecision(d, routeSkip, "triage comments are issue-only"), nil
		}
		return withDecision(d, routeBash, "event is not routable for "+o.agent), nil
	}
	// Bash never starts a stage from a bot's slash command; keep that for
	// any trigger, including one that leaves out an actor.kind guard.
	if o.event.Transition.Kind == normevent.TransitionCommentAdded && o.event.Actor.Kind == normevent.ActorBot {
		return withDecision(d, routeSkip, "bot comments do not start "+o.agent), nil
	}

	allowlist := config.EffectiveAllowedResources(cfg)

	// Same check as resolveAgentSource, so an invalid entry is an error
	// rather than a failed harness resolution.
	if err := config.ValidateAgentEntries(cfg.AgentEntries(), allowlist); err != nil {
		return d, fmt.Errorf("invalid agent config: %w", err)
	}

	absConfigDir, err := filepath.Abs(o.configDir)
	if err != nil {
		return d, fmt.Errorf("resolving config dir: %w", err)
	}
	policy := fetch.DefaultPolicy
	if o.fetchPolicy != nil {
		policy = *o.fetchPolicy
	}
	composeOpts := harness.ComposeOpts{
		WorkspaceRoot: absConfigDir,
		OrgAllowlist:  allowlist,
		FetchPolicy:   policy,
		Config:        harness.BuildConfigMap(cfg),
		GitHubURL:     forge.ConfiguredGitHubURL(),
	}
	forgeClient := o.forgeClient
	if forgeClient == nil {
		// Unauthenticated, as the agents repository is public, and on the
		// configured host when GITHUB_SERVER_URL and GITHUB_API_URL agree
		// (newConfiguredHostGitHubClient), so the route reads the harness
		// from the same host fullsend run does; otherwise api.github.com.
		forgeClient = newConfiguredHostGitHubClient("")
	}
	printer := o.printer
	if printer == nil {
		printer = ui.New(os.Stderr)
	}
	// The harness is resolved to name it in the decision and to read its
	// role:, which sets the per-harness authorization threshold. When it
	// cannot be fetched or loaded, the threshold fails closed to write; the
	// agent's job reports the failure when it runs.
	harnessRole := ""
	harnessUnavailable := false
	if path, deps, err := resolveAgentSource(ctx, absConfigDir, o.agent, forgeClient, cfg, composeOpts, printer); err == nil {
		d.Harness = routeHarnessLabel(cfg, o.agent, deps)
		if len(deps) > 0 && deps[0].URL != "" {
			composeOpts.SourceURL = deps[0].URL
			// Same as runAgent: a harness resolved from the agents repo on
			// the configured host reads its relative companion files and
			// directory resources through that host's API, or composition
			// fails and the route's threshold wrongly fails closed.
			useAgentsRepoHostFetch(&composeOpts, forgeClient)
		}
		// A harness: block may set role (ADR 0162).
		composeOpts.Blocks = config.HarnessBlocksFor(cfg.AgentEntries(), o.agent)
		composeOpts.Agent = o.agent
		if h, _, err := harness.LoadWithBase(ctx, path, composeOpts); err == nil {
			harnessRole = h.Role
		} else {
			harnessUnavailable = true
			printer.StepWarn(fmt.Sprintf("Could not load the %s harness to read its role, requiring write access: %v", o.agent, err))
		}
	} else {
		harnessUnavailable = true
		printer.StepWarn(fmt.Sprintf("Could not resolve the %s harness, requiring write access: %v", o.agent, err))
	}

	// Apply a fixed write floor to GitHub close-event and /fs-retro routing
	// before the ordinary event and harness gates. This prevents
	// registered-bot exceptions and a lower role: on the retro harness from
	// bypassing the Bash authorization check.
	authCheck := harnessdispatch.AuthCheckEvent(o.configDir, cfg, o.event)
	closedPRRetro := isGitHubClosedPRRetro(o.agent, o.event)
	retroCommand := isGitHubRetroSlashCommand(o.agent, o.event)
	if (closedPRRetro || retroCommand) && !normevent.IsWriteAuthorized(authCheck.Actor.Role) {
		reason := "retro command requires write"
		if closedPRRetro {
			reason = "closed pull request retro requires write"
		}
		return withDecision(d, routeSkip, reason), nil
	}
	// The harness authorization gate still applies on the OWNERS-upgraded
	// role. An unavailable harness leaves the role empty, which requires write.
	if !harnessdispatch.IsHarnessAuthorized(&authCheck, harnessRole) {
		if reason := botRoleDenialReason(authCheck.Actor); reason != "" {
			return withDecision(d, routeSkip, reason), nil
		}
		if harnessUnavailable {
			return withDecision(d, routeSkip, "harness unavailable; actor below write"), nil
		}
		return withDecision(d, routeSkip, "actor not authorized"), nil
	}
	eventMap, err := o.event.ToMap()
	if err != nil {
		return d, fmt.Errorf("converting event for %q route: %w", o.agent, err)
	}
	// The trigger compiled above, so an error here comes from evaluating it
	// on this event (e.g. a missing key without has()). Like
	// harnessdispatch.MatchHarnesses, that is no match.
	matched, err := harness.EvaluateTrigger(configTrigger, eventMap)
	if err != nil {
		return withDecision(d, routeSkip, fmt.Sprintf("trigger evaluation failed: %v", err)), nil
	}
	if !matched {
		return withDecision(d, routeSkip, "trigger did not match"), nil
	}
	return withDecision(d, routeRun, "trigger matched"), nil
}

// routeModeGateOnly applies trigger modes for code and fix, which have no
// CEL route. An allowed event stays on the bash router. The kill switch and
// a disabled entry stay on that router too, so its own checks still report them.
func routeModeGateOnly(o routeOpts) (routeDecision, error) {
	d := routeDecision{Agent: o.agent}
	cfg, err := config.LoadConfig(o.configDir, config.LoadOpts{MissingOK: true})
	if err != nil {
		return d, err
	}
	if cfg.IsKillSwitchActive() {
		return withDecision(d, routeBash, "kill switch active"), nil
	}
	if config.IsAgentExplicitlyDisabled(cfg.AgentEntries(), o.agent) {
		return withDecision(d, routeBash, "agent disabled in config"), nil
	}
	entry := findConfigAgentEntry(cfg.AgentEntries(), o.agent)
	if skip, reason := triggerModeSkip(o.agent, entry, o.event); skip {
		return withDecision(d, routeSkip, reason), nil
	}
	return withDecision(d, routeBash, "trigger modes allow"), nil
}

// triggerModeSkip reports whether ADR 0110 blocks this event. A CEL match
// cannot override it. GitHub is the only forge this route enforces; other
// systems keep their current routers.
func triggerModeSkip(agent string, entry *config.AgentEntry, event *normevent.Event) (bool, string) {
	if event.Source.System != "" && event.Source.System != normevent.SystemGitHub {
		return false, ""
	}
	d := triggermode.Decide(agent, triggermode.FromEntry(entry), event)
	if d.Allow {
		return false, ""
	}
	return true, d.Reason
}

func withDecision(d routeDecision, decision, reason string) routeDecision {
	d.Decision = decision
	d.Reason = reason
	d.ConfigSchema = config.ManagedConfigSchemaVersion
	return d
}

// routeHarnessLabel names the harness source for the decision log.
func routeHarnessLabel(cfg config.ConfigReader, agent string, deps []harness.Dependency) string {
	if entry := findConfigAgentEntry(cfg.AgentEntries(), agent); entry != nil && entry.Source != "" {
		return "config:" + entry.Source
	}
	if len(deps) > 0 && strings.HasPrefix(deps[0].URL, defaultAgentsRepoURLPrefix) {
		sha, _, _ := strings.Cut(strings.TrimPrefix(deps[0].URL, defaultAgentsRepoURLPrefix), "/")
		if len(sha) > 12 {
			sha = sha[:12]
		}
		return "agents@" + sha
	}
	return ""
}
