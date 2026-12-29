package triggermode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

func TestFromEntryDefaultsOn(t *testing.T) {
	assert.Equal(t, Modes{Manual: true, Human: true, Bot: true}, FromEntry(nil))
	assert.Equal(t, Modes{Manual: true, Human: true, Bot: true}, FromEntry(&config.AgentEntry{}))
	off := false
	on := true
	got := FromEntry(&config.AgentEntry{TriggerModes: config.TriggerModes{Manual: &off, Human: &on, Bot: &off}})
	assert.Equal(t, Modes{Manual: false, Human: true, Bot: false}, got)
}

func TestDecideNilEventIsOutsideControls(t *testing.T) {
	d := Decide("review", Modes{}, nil)
	assert.True(t, d.Allow)
}

func TestDecideManualCommandIgnoresHumanAndBot(t *testing.T) {
	ev := commentEvent("review", "/fs-review", "alice", normevent.ActorHuman)
	d := Decide("review", Modes{Manual: false, Human: true, Bot: true}, ev)
	assert.False(t, d.Allow)
	assert.Contains(t, d.Reason, "manual")

	d = Decide("review", Modes{Manual: true, Human: false, Bot: false}, ev)
	assert.True(t, d.Allow)
}

func TestDecideAllModeCombinations(t *testing.T) {
	for mask := 0; mask < 8; mask++ {
		m := Modes{Manual: mask&1 != 0, Human: mask&2 != 0, Bot: mask&4 != 0}
		for _, tc := range []struct {
			event *normevent.Event
			want  bool
		}{
			{commentEvent("review", "/fs-review", "alice", normevent.ActorHuman), m.Manual},
			{openedEvent("alice", normevent.ActorHuman), m.Human},
			{openedEvent("helper[bot]", normevent.ActorBot), m.Bot},
			{openedEvent("unknown", ""), m.Human && m.Bot},
		} {
			assert.Equal(t, tc.want, Decide("review", m, tc.event).Allow,
				"modes %+v, actor %q, transition %q", m, tc.event.Actor.ID, tc.event.Transition.Kind)
		}
	}
}

func TestDecideStopCommandStaysAvailable(t *testing.T) {
	ev := commentEvent("fix", "/fs-fix-stop", "alice", normevent.ActorHuman)
	d := Decide("fix", Modes{}, ev)
	assert.True(t, d.Allow)
}

func TestDecideAutomaticModes(t *testing.T) {
	human := openedEvent("alice", normevent.ActorHuman)
	bot := openedEvent("triage[bot]", normevent.ActorBot)
	unknown := openedEvent("", normevent.ActorHuman)
	allOn := Modes{Manual: true, Human: true, Bot: true}

	cases := []struct {
		name  string
		modes Modes
		event *normevent.Event
		allow bool
	}{
		{"all on human", allOn, human, true},
		{"all on bot", allOn, bot, true},
		{"all on unknown", allOn, unknown, true},
		{"both auto off", Modes{Manual: true, Human: false, Bot: false}, human, false},
		{"human only", Modes{Manual: true, Human: true, Bot: false}, human, true},
		{"human only rejects bot", Modes{Manual: true, Human: true, Bot: false}, bot, false},
		{"human only rejects unknown", Modes{Manual: true, Human: true, Bot: false}, unknown, false},
		{"bot only", Modes{Manual: true, Human: false, Bot: true}, bot, true},
		{"bot only rejects human", Modes{Manual: true, Human: false, Bot: true}, human, false},
		{"bot only rejects unknown", Modes{Manual: true, Human: false, Bot: true}, unknown, false},
		{"manual off does not block a human open", Modes{Manual: false, Human: true, Bot: true}, human, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Decide("code", tc.modes, tc.event)
			assert.Equal(t, tc.allow, d.Allow)
			require.NotEmpty(t, d.Reason)
		})
	}
}

func TestDecideCustomAgentCommand(t *testing.T) {
	for _, tc := range []struct {
		agent, command string
		manual         bool
	}{
		{"Lint", "/fs-Lint", true},
		{"Lint", "/fs-lint", true},
		{"lint", "/fs-LINT", true},
		{"Lint", "/fs-review", false},
		{"Lint", "/FS-Lint", false},
		{"Review", "/fs-review", true},
		{"Review", "/fs-Review", false},
	} {
		t.Run(tc.agent+tc.command, func(t *testing.T) {
			ev := commentEvent(tc.agent, tc.command, "alice", normevent.ActorHuman)
			assert.Equal(t, tc.manual, Decide(tc.agent, Modes{Manual: true}, ev).Allow)
			assert.Equal(t, !tc.manual, Decide(tc.agent, Modes{Human: true}, ev).Allow)
			assert.Equal(t, tc.command, ev.Transition.Comment.Command)
		})
	}
}

func TestRunCommandEmptyName(t *testing.T) {
	ev := commentEvent("", "/fs-", "", normevent.ActorHuman)
	d := Decide("  ", Modes{Manual: false, Human: true, Bot: true}, ev)
	assert.True(t, d.Allow, "a blank agent name has no manual command")
}

func TestDecideUnclassifiedKind(t *testing.T) {
	ev := openedEvent("alice", "")
	d := Decide("review", Modes{Manual: true, Human: true, Bot: false}, ev)
	assert.False(t, d.Allow)
}

func commentEvent(_, command, id string, kind normevent.ActorKind) *normevent.Event {
	return &normevent.Event{
		Actor: normevent.Actor{ID: id, Kind: kind},
		Transition: normevent.Transition{
			Kind:    normevent.TransitionCommentAdded,
			Comment: &normevent.Comment{Command: command, Body: command},
		},
	}
}

func openedEvent(id string, kind normevent.ActorKind) *normevent.Event {
	return &normevent.Event{
		Actor:      normevent.Actor{ID: id, Kind: kind},
		Transition: normevent.Transition{Kind: normevent.TransitionOpened},
	}
}

// An edited or deleted comment that still carries /fs-<agent> is not a manual
// trigger: manual-off does not block it, and the stop command is not special.
func TestDecideCommentEditedOrDeletedIsNotManual(t *testing.T) {
	for _, kind := range []normevent.TransitionKind{normevent.TransitionCommentEdited, normevent.TransitionCommentDeleted} {
		t.Run(string(kind), func(t *testing.T) {
			ev := commentEvent("review", "/fs-review", "alice", normevent.ActorHuman)
			ev.Transition.Kind = kind

			d := Decide("review", Modes{Manual: false, Human: true, Bot: true}, ev)
			assert.True(t, d.Allow, "manual off does not apply to a non-added comment")
			assert.NotContains(t, d.Reason, "manual")

			d = Decide("review", Modes{Manual: true, Human: false, Bot: false}, ev)
			assert.False(t, d.Allow, "a non-added comment is automatic, so human and bot off skip it")

			stop := commentEvent("fix", "/fs-fix-stop", "alice", normevent.ActorHuman)
			stop.Transition.Kind = kind
			d = Decide("fix", Modes{Manual: true, Human: false, Bot: false}, stop)
			assert.False(t, d.Allow, "an edited stop command is not exempt")
		})
	}
}
