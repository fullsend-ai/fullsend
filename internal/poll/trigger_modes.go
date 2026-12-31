package poll

import (
	"fmt"
	"log"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/triggermode"
)

// TriggerModeRouter applies per-agent trigger modes (ADR 0110) to the stages
// an inner router selects. It only removes stages: routing, authorization and
// the agent-specific gates stay with the inner router. The GitLab cron poller
// and the webhook builder share one router, so a disabled mode blocks both
// paths. A refused stage is reported like any other unrouted event, so the
// poller consumes it rather than retrying it.
type TriggerModeRouter struct {
	inner   dispatch.EventRouter
	entries []config.AgentEntry
}

var _ dispatch.ReasonRouter = (*TriggerModeRouter)(nil)

// NewTriggerModeRouter wraps inner with the trigger modes the agent entries
// configure. When no entry sets trigger_modes, inner is returned unchanged,
// so an installation that never configured them routes exactly as before.
func NewTriggerModeRouter(inner dispatch.EventRouter, entries []config.AgentEntry) dispatch.EventRouter {
	for i := range entries {
		if entries[i].TriggerModes.Set() {
			return &TriggerModeRouter{inner: inner, entries: entries}
		}
	}
	return inner
}

// NeedsActorKind reports whether any agent enables only one of the human and
// bot modes, so that an automatic event's actor classification decides the
// outcome. The poller resolves the authoritative classification only then.
func (r *TriggerModeRouter) NeedsActorKind() bool {
	for i := range r.entries {
		m := triggermode.FromEntry(&r.entries[i])
		if m.Human != m.Bot {
			return true
		}
	}
	return false
}

// Route implements dispatch.EventRouter.
func (r *TriggerModeRouter) Route(event *dispatch.NormalizedEvent) ([]string, error) {
	stages, _, err := r.RouteWithReason(event)
	return stages, err
}

// RouteWithReason implements dispatch.ReasonRouter. Each stage the inner
// router selected is kept only when triggermode.Decide allows it for that
// stage's agent entry.
func (r *TriggerModeRouter) RouteWithReason(event *dispatch.NormalizedEvent) ([]string, string, error) {
	stages, reason, err := routeWithReason(r.inner, event)
	if err != nil || len(stages) == 0 {
		return stages, reason, err
	}
	modeEvent := triggerModeEvent(event)
	var kept, refused []string
	for _, stage := range stages {
		// /fs-fix-stop is a control stage, not an agent run: it stays
		// available whatever the modes say.
		if stage == dispatch.FixStopStage {
			kept = append(kept, stage)
			continue
		}
		d := triggermode.Decide(stage, r.modesFor(stage), modeEvent)
		if d.Allow {
			kept = append(kept, stage)
			continue
		}
		refused = append(refused, fmt.Sprintf("%s: %s", stage, d.Reason))
	}
	if len(kept) == 0 {
		return nil, "trigger modes refused " + strings.Join(refused, "; "), nil
	}
	if len(refused) > 0 {
		log.Printf("  trigger modes refused %s", strings.Join(refused, "; "))
	}
	return kept, "", nil
}

// modesFor resolves the modes of the latest agent entry named stage.
// Layered config is already merged into entries, so each boolean has been
// inherited independently. A stage with no entry keeps every mode on.
func (r *TriggerModeRouter) modesFor(stage string) triggermode.Modes {
	entry, ok := config.AgentSettingsFor(r.entries, stage)
	if !ok {
		return triggermode.FromEntry(nil)
	}
	return triggermode.FromEntry(&entry)
}

// triggerModeEvent projects the fields triggermode.Decide reads from a GitLab
// routing event.
//
// The command is lowercased because HarnessRouter matches /fs-<agent>
// case-insensitively; without it, /fs-Review would route to review while
// Decide treated it as an automatic event instead of a manual one.
//
// The review agent's changes-requested marker note starts fix as a bot
// handoff, not a command: HarnessRouter checks the marker before any command
// token in the body, so the command is dropped here too and the note is
// judged by the bot mode.
//
// A push to a merge request (synchronized) carries the MR author as its
// actor because the poller cannot tell who pushed. The author's identity
// alone is not evidence of who made the change (ADR 0110), so the actor is
// left unclassified: the event is skipped when only one of human and bot is
// on.
func triggerModeEvent(ne *dispatch.NormalizedEvent) *normevent.Event {
	kind := ne.Actor.Kind
	switch ne.Actor.ModeKind {
	case "":
	case dispatch.ModeKindUnknown:
		kind = ""
	default:
		kind = ne.Actor.ModeKind
	}
	ev := &normevent.Event{
		Source:     normevent.Source{System: normevent.SystemGitLab},
		Transition: normevent.Transition{Kind: normevent.TransitionKind(ne.Transition.Kind)},
		Actor: normevent.Actor{
			ID:   ne.Actor.ID,
			Kind: normevent.ActorKind(kind),
		},
	}
	if c := ne.Transition.Comment; c != nil {
		command := strings.ToLower(c.Command)
		if isChangesRequestedMarkerNote(ne) {
			command = ""
		}
		ev.Transition.Comment = &normevent.Comment{Command: command}
	}
	if ne.Transition.Kind == "synchronized" {
		ev.TriggerActor = &normevent.Actor{}
	}
	return ev
}

// isChangesRequestedMarkerNote mirrors the condition HarnessRouter uses to
// route a bot-authored changes-requested note on a merge request to fix.
func isChangesRequestedMarkerNote(ne *dispatch.NormalizedEvent) bool {
	return ne.Entity.Kind == "change_proposal" &&
		ne.Actor.Kind == "bot" &&
		ne.Transition.Comment != nil &&
		strings.Contains(ne.Transition.Comment.Body, forge.ChangesRequestedMarker)
}
