// Package triggermode decides whether an existing route may start an agent
// (ADR 0110). It does not add routes. A nil event is outside these controls
// (a direct CLI run, or a scheduled evaluation with no event).
package triggermode

import (
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// Modes is the resolved on/off state. Omitted config resolves to all true.
type Modes struct {
	Manual bool
	Human  bool
	Bot    bool
}

// FromEntry resolves modes. A nil entry, or a block that sets nothing,
// keeps every mode on.
func FromEntry(entry *config.AgentEntry) Modes {
	m := Modes{Manual: true, Human: true, Bot: true}
	if entry == nil {
		return m
	}
	if entry.TriggerModes.Manual != nil {
		m.Manual = *entry.TriggerModes.Manual
	}
	if entry.TriggerModes.Human != nil {
		m.Human = *entry.TriggerModes.Human
	}
	if entry.TriggerModes.Bot != nil {
		m.Bot = *entry.TriggerModes.Bot
	}
	return m
}

// Decision is allow or skip, with a reason safe to log.
type Decision struct {
	Allow  bool
	Reason string
}

// Decide reports whether agent may start for event.
//
// A comment whose command asks this agent to run counts only as manual.
// With manual off, that command stays blocked even when human is on.
// /fs-fix-stop stays available when manual runs are off.
//
// Other events are automatic. With both human and bot on, the actor is
// not re-checked. With both off, every automatic event is skipped. With
// only one on, an actor that cannot be classified as human or bot is skipped.
func Decide(agent string, modes Modes, event *normevent.Event) Decision {
	if event == nil {
		return Decision{Allow: true, Reason: "no event; trigger modes do not apply"}
	}
	// Only a newly added comment carries a command. An edited or deleted
	// comment that still contains /fs-<agent> is not a manual trigger.
	command := ""
	if event.Transition.Kind == normevent.TransitionCommentAdded && event.Transition.Comment != nil {
		command = event.Transition.Comment.Command
	}
	if isStopCommand(agent, command) {
		return Decision{Allow: true, Reason: "stop command is outside trigger modes"}
	}
	if isRunCommand(agent, command) {
		if modes.Manual {
			return Decision{Allow: true, Reason: "manual trigger mode allows the command"}
		}
		return Decision{Allow: false, Reason: "manual trigger mode is off"}
	}
	if modes.Human && modes.Bot {
		return Decision{Allow: true, Reason: "human and bot trigger modes are on"}
	}
	if !modes.Human && !modes.Bot {
		return Decision{Allow: false, Reason: "human and bot trigger modes are off"}
	}
	kind, ok := classify(event)
	if !ok {
		return Decision{Allow: false, Reason: "actor could not be classified; only one of human and bot is on"}
	}
	if kind == normevent.ActorHuman && !modes.Human {
		return Decision{Allow: false, Reason: "human trigger mode is off"}
	}
	if kind == normevent.ActorBot && !modes.Bot {
		return Decision{Allow: false, Reason: "bot trigger mode is off"}
	}
	if kind == normevent.ActorHuman {
		return Decision{Allow: true, Reason: "human trigger mode allows the event"}
	}
	return Decision{Allow: true, Reason: "bot trigger mode allows the event"}
}

// Built-in commands match the Bash router exactly. Custom agent names match
// case-insensitively, like config.AgentSettingsFor, without changing CEL input.
func isRunCommand(agent, command string) bool {
	target, ok := strings.CutPrefix(command, "/fs-")
	name := strings.TrimSpace(agent)
	if !ok || name == "" {
		return false
	}
	if config.IsBuiltinAgentName(name) {
		return target == strings.ToLower(name)
	}
	return strings.EqualFold(target, name)
}

func isStopCommand(agent, command string) bool {
	return strings.EqualFold(agent, "fix") && command == "/fs-fix-stop"
}

// classify reports the actor kind when the account that made the change
// is present and is human or bot. An empty id is not classified, even
// when kind defaults to human.
func classify(event *normevent.Event) (normevent.ActorKind, bool) {
	actor := &event.Actor
	if event.TriggerActor != nil {
		actor = event.TriggerActor
	}
	if strings.TrimSpace(actor.ID) == "" {
		return "", false
	}
	switch actor.Kind {
	case normevent.ActorHuman, normevent.ActorBot:
		return actor.Kind, true
	default:
		return "", false
	}
}
