package poll

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

func modeEntries(manual, human, bot bool, agents ...string) []config.AgentEntry {
	out := make([]config.AgentEntry, 0, len(agents))
	for _, name := range agents {
		m, h, b := manual, human, bot
		out = append(out, config.AgentEntry{
			Name:         name,
			TriggerModes: config.TriggerModes{Manual: &m, Human: &h, Bot: &b},
		})
	}
	return out
}

func allAgentsRouter() *dispatch.HarnessRouter {
	return dispatch.NewHarnessRouter([]string{"triage", "code", "review", "fix", "retro"})
}

func sameProjectState() dispatch.State {
	return dispatch.State{ChangeProposal: &dispatch.ChangeProposalState{ID: 3, AuthorKind: dispatch.AuthorKindCoder}}
}

var (
	humanActor = dispatch.Actor{ID: "alice", Kind: "human", Role: "write"}
	botActor   = dispatch.Actor{ID: "fullsend-bot", Kind: "bot", Role: "write"}
)

// triggerModeCases are GitLab routing events, each with the stage the
// HarnessRouter selects and the mode that decides it.
var triggerModeCases = []struct {
	name  string
	event dispatch.NormalizedEvent
	stage string
	// allowed reports whether the event may dispatch under the modes.
	allowed func(manual, human, bot bool) bool
}{
	{
		name: "opened merge request by a human",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
			Transition: dispatch.Transition{Kind: "opened"},
			Actor:      humanActor,
			State:      sameProjectState(),
		},
		stage:   "review",
		allowed: func(_, human, _ bool) bool { return human },
	},
	{
		name: "/fs-review comment",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
			Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-review", Body: "/fs-review"}},
			Actor:      humanActor,
			State:      sameProjectState(),
		},
		stage:   "review",
		allowed: func(manual, _, _ bool) bool { return manual },
	},
	{
		name: "label added by a human",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
			Transition: dispatch.Transition{Kind: "label_changed", Label: &dispatch.TransitionLabel{Name: "fs:code:ready", Action: "added"}},
			Actor:      humanActor,
		},
		stage:   "code",
		allowed: func(_, human, _ bool) bool { return human },
	},
	{
		name: "label added by a bot (triage handoff)",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
			Transition: dispatch.Transition{Kind: "label_changed", Label: &dispatch.TransitionLabel{Name: "fs:code:ready", Action: "added"}},
			Actor:      botActor,
		},
		stage:   "code",
		allowed: func(_, _, bot bool) bool { return bot },
	},
	{
		// The actor is the MR author, not the pusher: unclassified.
		name: "push to merge request",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
			Transition: dispatch.Transition{Kind: "synchronized"},
			Actor:      humanActor,
			State:      sameProjectState(),
		},
		stage:   "review",
		allowed: func(_, human, bot bool) bool { return human && bot },
	},
	{
		name: "bot-triggered fix (review handoff)",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
			Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Body: "Changes requested.\n" + forge.ChangesRequestedMarker}},
			Actor:      botActor,
			State:      sameProjectState(),
		},
		stage:   "fix",
		allowed: func(_, _, bot bool) bool { return bot },
	},
	{
		name: "/fs-fix-stop",
		event: dispatch.NormalizedEvent{
			Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
			Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-fix-stop", Body: "/fs-fix-stop"}},
			Actor:      humanActor,
			State:      sameProjectState(),
		},
		stage:   dispatch.FixStopStage,
		allowed: func(_, _, _ bool) bool { return true },
	},
}

func TestTriggerModeRouter_AllModeCombinations(t *testing.T) {
	for _, manual := range []bool{false, true} {
		for _, human := range []bool{false, true} {
			for _, bot := range []bool{false, true} {
				router := NewTriggerModeRouter(allAgentsRouter(), modeEntries(manual, human, bot, "review", "code", "fix"))
				for _, tc := range triggerModeCases {
					t.Run(fmt.Sprintf("manual=%v/human=%v/bot=%v/%s", manual, human, bot, tc.name), func(t *testing.T) {
						ev := tc.event
						// The inner router must select the stage on its own.
						base, err := allAgentsRouter().Route(&ev)
						if err != nil || !slices.Equal(base, []string{tc.stage}) {
							t.Fatalf("inner router = %v, %v; want [%s]", base, err, tc.stage)
						}
						stages, reason, err := router.(dispatch.ReasonRouter).RouteWithReason(&ev)
						if err != nil {
							t.Fatalf("unexpected error: %v", err)
						}
						if tc.allowed(manual, human, bot) {
							if !slices.Equal(stages, []string{tc.stage}) {
								t.Fatalf("stages = %v (%s), want [%s]", stages, reason, tc.stage)
							}
							return
						}
						if len(stages) != 0 {
							t.Fatalf("stages = %v, want none", stages)
						}
						if !strings.HasPrefix(reason, "trigger modes refused "+tc.stage+": ") {
							t.Errorf("reason = %q", reason)
						}
					})
				}
			}
		}
	}
}

func TestNewTriggerModeRouter_UnsetModesKeepInnerRouter(t *testing.T) {
	inner := allAgentsRouter()
	entries := []config.AgentEntry{{Name: "review", Model: "opus"}, {Name: "custom", Source: "agents/custom.md"}}
	if got := NewTriggerModeRouter(inner, entries); got != dispatch.EventRouter(inner) {
		t.Fatalf("router = %T, want the inner router unchanged", got)
	}
	if got := NewTriggerModeRouter(inner, nil); got != dispatch.EventRouter(inner) {
		t.Fatalf("router = %T, want the inner router unchanged", got)
	}
}

func TestTriggerModeRouter_ModesArePerAgent(t *testing.T) {
	router := NewTriggerModeRouter(allAgentsRouter(), modeEntries(false, false, false, "review"))
	label := dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
		Transition: dispatch.Transition{Kind: "label_changed", Label: &dispatch.TransitionLabel{Name: "fs:code:ready", Action: "added"}},
		Actor:      humanActor,
	}
	stages, err := router.Route(&label)
	if err != nil || !slices.Equal(stages, []string{"code"}) {
		t.Fatalf("code stages = %v, %v; review's modes must not affect code", stages, err)
	}
	opened := dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
		Transition: dispatch.Transition{Kind: "opened"},
		Actor:      humanActor,
		State:      sameProjectState(),
	}
	if stages, err := router.Route(&opened); err != nil || len(stages) != 0 {
		t.Fatalf("review stages = %v, %v; want none", stages, err)
	}
}

func TestTriggerModeRouter_LatestEntryWins(t *testing.T) {
	// Layered config is merged before the router sees it; the last entry
	// for a name is the effective one, like config.AgentSettingsFor.
	entries := append(modeEntries(false, true, true, "review"), modeEntries(true, true, true, "Review")...)
	router := NewTriggerModeRouter(allAgentsRouter(), entries)
	ev := triggerModeCases[1].event
	if stages, err := router.Route(&ev); err != nil || !slices.Equal(stages, []string{"review"}) {
		t.Fatalf("stages = %v, %v; want [review]", stages, err)
	}
}

func TestTriggerModeRouter_CommandIsCaseInsensitive(t *testing.T) {
	// HarnessRouter routes /fs-Review to review, so manual must decide it.
	router := NewTriggerModeRouter(allAgentsRouter(), modeEntries(false, true, true, "review"))
	ev := dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
		Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-Review", Body: "/fs-Review"}},
		Actor:      humanActor,
		State:      sameProjectState(),
	}
	if base, _ := allAgentsRouter().Route(&ev); !slices.Equal(base, []string{"review"}) {
		t.Fatalf("inner router = %v, want [review]", base)
	}
	if stages, err := router.Route(&ev); err != nil || len(stages) != 0 {
		t.Fatalf("stages = %v, %v; manual is off, want none", stages, err)
	}
}

func TestTriggerModeRouter_MarkerNoteWithCommandIsABotHandoff(t *testing.T) {
	// HarnessRouter routes a bot marker note to fix before reading any
	// command token, so the bot mode decides it, not manual.
	ev := dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "change_proposal", ID: 3},
		Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-fix", Body: "/fs-fix\n" + forge.ChangesRequestedMarker}},
		Actor:      botActor,
		State:      sameProjectState(),
	}
	on := NewTriggerModeRouter(allAgentsRouter(), modeEntries(false, false, true, "fix"))
	if stages, err := on.Route(&ev); err != nil || !slices.Equal(stages, []string{"fix"}) {
		t.Fatalf("bot on: stages = %v, %v; want [fix]", stages, err)
	}
	off := NewTriggerModeRouter(allAgentsRouter(), modeEntries(true, true, false, "fix"))
	if stages, err := off.Route(&ev); err != nil || len(stages) != 0 {
		t.Fatalf("bot off: stages = %v, %v; want none", stages, err)
	}
}

func TestTriggerModeRouter_InnerResultsPassThrough(t *testing.T) {
	entries := modeEntries(false, false, false, "triage")
	errBoom := errors.New("boom")
	router := NewTriggerModeRouter(&stubRouter{err: errBoom}, entries)
	if _, err := router.Route(&dispatch.NormalizedEvent{}); !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want the inner error", err)
	}
	router = NewTriggerModeRouter(allAgentsRouter(), entries)
	_, reason, err := router.(dispatch.ReasonRouter).RouteWithReason(&dispatch.NormalizedEvent{Transition: dispatch.Transition{Kind: "nope"}})
	if err != nil || !strings.Contains(reason, `"nope" is not routed`) {
		t.Fatalf("reason = %q, err = %v; want the inner router's reason", reason, err)
	}
}

func TestTriggerModeRouter_KeepsAllowedStagesOfAMultiStageRoute(t *testing.T) {
	router := NewTriggerModeRouter(&stubRouter{stages: []string{"triage", "code"}}, modeEntries(true, false, true, "triage"))
	ev := dispatch.NormalizedEvent{Transition: dispatch.Transition{Kind: "opened"}, Actor: humanActor}
	stages, err := router.Route(&ev)
	if err != nil || !slices.Equal(stages, []string{"code"}) {
		t.Fatalf("stages = %v, %v; want [code]", stages, err)
	}
}

// TestRunTriggerModes routes a /fs-triage note through the poll Run path.
func TestRunTriggerModes(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprintf("manual=%v", manual), func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			mc.setPollState(persistedPollState{LastPollAtFull: now.Add(-20 * time.Minute).Format(time.RFC3339)})
			mc.issues = []Issue{{IID: 1, Labels: []string{"bug"}, UpdatedAt: now, Author: UserRef{ID: 42}}}
			mc.notes[1] = []Note{{ID: 10, Body: "/fs-triage", CreatedAt: now, Author: UserRef{ID: 42, Username: "alice"}}}
			mc.memberLevel[42] = 30
			mc.issue[1] = &Issue{IID: 1, Author: UserRef{ID: 42}}

			router := NewTriggerModeRouter(allAgentsRouter(), modeEntries(manual, true, true, "triage"))
			p := New(mc, router, "group/project", withTestSecret(Options{}))
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			want := 0
			if manual {
				want = 1
			}
			if mc.pipelineCounter != want {
				t.Fatalf("pipelines = %d, want %d", mc.pipelineCounter, want)
			}
			if !manual && len(mc.emojis) != 0 {
				t.Errorf("emojis = %+v, want none for a refused command", mc.emojis)
			}
		})
	}
}

// TestBuildWebhookEvents_TriggerModes routes the issue's reproduction
// through the webhook builder: review with every mode off selects no stage
// for an opened merge request or an authorized /fs-review, while
// /fs-fix-stop stays available.
func TestBuildWebhookEvents_TriggerModes(t *testing.T) {
	newPoller := func(mc *mockClient) *Poller {
		p := newWebhookPoller(mc)
		p.router = NewTriggerModeRouter(p.router, modeEntries(false, false, false, "review", "fix"))
		return p
	}
	t.Run("opened merge request", func(t *testing.T) {
		mc := newMockClient()
		mc.mr[3] = sameProjectMR(3, "opened")
		mc.projectPaths[7] = "group/project"
		got, err := newPoller(mc).BuildWebhookEvents(context.Background(), mrPayload(t, "open", alice.ID, 3, nil))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || len(got[0].Stages) != 0 {
			t.Fatalf("got %+v, want one event with no stages", got)
		}
	})
	for _, tc := range []struct {
		body string
		want []string
	}{
		{body: "/fs-review", want: nil},
		{body: "/fs-fix-stop", want: []string{dispatch.FixStopStage}},
	} {
		t.Run(tc.body, func(t *testing.T) {
			mc := newMockClient()
			mc.memberLevel[alice.ID] = 30
			mc.mr[3] = sameProjectMR(3, "opened")
			mc.projectPaths[7] = "group/project"
			mc.mrNotes[3] = []Note{{ID: 21, Body: tc.body, Author: alice, CreatedAt: recent}}
			got, err := newPoller(mc).BuildWebhookEvents(context.Background(), notePayload(t, "MergeRequest", alice.ID, 21, 3))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 || !slices.Equal(got[0].Stages, tc.want) {
				t.Fatalf("got %+v, want stages %v", got, tc.want)
			}
		})
	}
}

// TestTriggerModeRouter_ModeKindOverridesNormalizedKind covers the resolved
// actor classification: it replaces the normalized Kind (which defaults to
// human), and an unknown classification is skipped when only one automatic
// mode is on.
func TestTriggerModeRouter_ModeKindOverridesNormalizedKind(t *testing.T) {
	for _, tc := range []struct {
		name     string
		modeKind string
		human    bool
		bot      bool
		want     bool
	}{
		{"resolved bot, bot only", "bot", false, true, true},
		{"resolved bot, human only", "bot", true, false, false},
		{"resolved human, human only", "human", true, false, true},
		{"unknown, human only", dispatch.ModeKindUnknown, true, false, false},
		{"unknown, bot only", dispatch.ModeKindUnknown, false, true, false},
		{"unknown, both on", dispatch.ModeKindUnknown, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := dispatch.NormalizedEvent{
				Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
				Transition: dispatch.Transition{Kind: "label_changed", Label: &dispatch.TransitionLabel{Name: "fs:code:ready", Action: "added"}},
				Actor:      dispatch.Actor{ID: "alice", Kind: "human", Role: "write", ModeKind: tc.modeKind},
			}
			router := NewTriggerModeRouter(allAgentsRouter(), modeEntries(true, tc.human, tc.bot, "code"))
			stages, _, err := routeWithReason(router, &ev)
			if err != nil {
				t.Fatalf("route: %v", err)
			}
			if got := len(stages) == 1; got != tc.want {
				t.Fatalf("stages = %v, want routed=%v", stages, tc.want)
			}
		})
	}
}

func TestTriggerModeRouter_NeedsActorKind(t *testing.T) {
	for _, tc := range []struct {
		human, bot, want bool
	}{{true, true, false}, {false, false, false}, {true, false, true}, {false, true, true}} {
		r := NewTriggerModeRouter(allAgentsRouter(), modeEntries(true, tc.human, tc.bot, "review"))
		c, ok := r.(actorKindConsumer)
		if !ok {
			t.Fatalf("router %T does not consume actor kind", r)
		}
		if got := c.NeedsActorKind(); got != tc.want {
			t.Errorf("human=%v bot=%v: NeedsActorKind() = %v, want %v", tc.human, tc.bot, got, tc.want)
		}
	}
}

// TestBuildWebhookEvents_TriggerModesResolveActorKind covers actors whose
// nested user object omits the bot flag: the authoritative user record, or a
// registered identity, decides, and a failed lookup is unclassified.
func TestBuildWebhookEvents_TriggerModesResolveActorKind(t *testing.T) {
	custom := UserRef{ID: 77, Username: "release-automation"} // bot flag omitted
	analyst := UserRef{ID: 55, Username: "analyst"}           // bot flag omitted

	newPoller := func(mc *mockClient, human, bot bool) *Poller {
		p := newWebhookPoller(mc)
		p.analystUserID = analyst.ID
		p.router = NewTriggerModeRouter(p.router, modeEntries(true, human, bot, "review", "code"))
		return p
	}
	mrOpenedBy := func(mc *mockClient, u UserRef) {
		mr := sameProjectMR(3, "opened")
		mr.Author = u
		mc.mr[3] = mr
		mc.projectPaths[7] = "group/project"
		mc.memberLevel[u.ID] = 30
	}

	t.Run("merge request opened by a bot with omitted flag", func(t *testing.T) {
		for _, tc := range []struct {
			human, bot bool
			want       []string
		}{{true, false, nil}, {false, true, []string{"review"}}} {
			mc := newMockClient()
			mrOpenedBy(mc, custom)
			mc.userBot[custom.ID] = true
			got, err := newPoller(mc, tc.human, tc.bot).BuildWebhookEvents(context.Background(), mrPayload(t, "open", custom.ID, 3, nil))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 || !slices.Equal(got[0].Stages, tc.want) {
				t.Fatalf("human=%v bot=%v: got %+v, want stages %v", tc.human, tc.bot, got, tc.want)
			}
		}
	})
	t.Run("merge request opened by a confirmed human", func(t *testing.T) {
		for _, tc := range []struct {
			human, bot bool
			want       []string
		}{{true, false, []string{"review"}}, {false, true, nil}} {
			mc := newMockClient()
			mrOpenedBy(mc, alice)
			got, err := newPoller(mc, tc.human, tc.bot).BuildWebhookEvents(context.Background(), mrPayload(t, "open", alice.ID, 3, nil))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 || !slices.Equal(got[0].Stages, tc.want) {
				t.Fatalf("human=%v bot=%v: got %+v, want stages %v", tc.human, tc.bot, got, tc.want)
			}
		}
	})
	t.Run("failed lookup fails the event for retry", func(t *testing.T) {
		// A transient lookup failure must not be consumed as an unclassified
		// actor: it surfaces as an error. With both modes on no lookup is
		// needed, so only the single-mode combinations are exercised.
		for _, tc := range []struct{ human, bot bool }{{true, false}, {false, true}} {
			mc := newMockClient()
			mrOpenedBy(mc, custom)
			lookupErr := errors.New("temporary user API failure")
			mc.userBotErr[custom.ID] = lookupErr
			got, err := newPoller(mc, tc.human, tc.bot).BuildWebhookEvents(context.Background(), mrPayload(t, "open", custom.ID, 3, nil))
			if !errors.Is(err, lookupErr) {
				t.Fatalf("human=%v bot=%v: err = %v (events %+v), want the lookup error", tc.human, tc.bot, err, got)
			}
		}
	})
	t.Run("registered coder with custom username and failing lookup", func(t *testing.T) {
		coder := UserRef{ID: 88, Username: "release-coder"} // bot flag omitted
		for _, tc := range []struct {
			human, bot bool
			want       []string
		}{{true, false, nil}, {false, true, []string{"review"}}} {
			mc := newMockClient()
			mrOpenedBy(mc, coder)
			// A lookup must not be needed: the registered identity decides.
			mc.userBotErr[coder.ID] = errors.New("lookup must not be needed")
			p := newPoller(mc, tc.human, tc.bot)
			p.opts.CoderUserID = coder.ID
			got, err := p.BuildWebhookEvents(context.Background(), mrPayload(t, "open", coder.ID, 3, nil))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 || !slices.Equal(got[0].Stages, tc.want) {
				t.Fatalf("human=%v bot=%v: got %+v, want stages %v", tc.human, tc.bot, got, tc.want)
			}
		}
	})
	t.Run("project token username heuristic is not authoritative", func(t *testing.T) {
		lookalike := UserRef{ID: 66, Username: "project_7_bot_abcdef"} // bot flag omitted
		for _, tc := range []struct {
			name       string
			lookupErr  error
			human, bot bool
			want       []string
		}{
			{"confirmed human, human only", nil, true, false, []string{"review"}},
			{"confirmed human, bot only", nil, false, true, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mc := newMockClient()
				mrOpenedBy(mc, lookalike)
				mc.userBot[lookalike.ID] = false
				if tc.lookupErr != nil {
					mc.userBotErr[lookalike.ID] = tc.lookupErr
				}
				got, err := newPoller(mc, tc.human, tc.bot).BuildWebhookEvents(context.Background(), mrPayload(t, "open", lookalike.ID, 3, nil))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(got) != 1 || !slices.Equal(got[0].Stages, tc.want) {
					t.Fatalf("got %+v, want stages %v", got, tc.want)
				}
			})
		}
	})
	t.Run("analyst label handoff with omitted flag", func(t *testing.T) {
		for _, tc := range []struct {
			human, bot bool
			want       []string
		}{{true, false, nil}, {false, true, []string{"code"}}} {
			mc := newMockClient()
			mc.memberLevel[analyst.ID] = 30
			mc.issue[5] = &Issue{IID: 5, State: "opened", Labels: []string{"ready-to-code"}, Author: bob, UpdatedAt: recent}
			mc.labelEvents[5] = []ResourceLabelEvent{labelEvent(2, "add", "ready-to-code", analyst, recent)}
			// A lookup must not be needed: the registered identity decides.
			mc.userBotErr[analyst.ID] = errors.New("lookup must not be needed")
			got, err := newPoller(mc, tc.human, tc.bot).BuildWebhookEvents(context.Background(),
				issuePayload(t, "update", analyst.ID, 5, labelChange(nil, []string{"ready-to-code"})))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 || !slices.Equal(got[0].Stages, tc.want) {
				t.Fatalf("human=%v bot=%v: got %+v, want stages %v", tc.human, tc.bot, got, tc.want)
			}
		}
	})
}
