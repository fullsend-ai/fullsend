package dispatch

import (
	"slices"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestHarnessRouter_ReviewPause(t *testing.T) {
	router := NewHarnessRouter([]string{"review"})
	for _, kind := range []string{"opened", "synchronized"} {
		for _, tc := range []struct {
			name   string
			labels []string
			paused bool
		}{
			{"absent", nil, false},
			{"exact", []string{"fs:review:pause"}, true},
			{"mixed", []string{"bug", "fs:review:pause", "enhancement"}, true},
			{"suffix", []string{"fs:review:pause-extra"}, false},
			{"comma", []string{"topic,fs:review:pause"}, false},
			{"unreserved spelling", []string{"fullsend-no-review"}, false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				event := &NormalizedEvent{
					Entity:     Entity{Kind: "change_proposal"},
					Transition: Transition{Kind: kind},
					State:      State{ChangeProposal: &ChangeProposalState{}, Labels: tc.labels},
				}
				stages, reason, err := router.RouteWithReason(event)
				if err != nil {
					t.Fatal(err)
				}
				if tc.paused {
					if stages != nil || !strings.Contains(reason, "fs:review:pause") {
						t.Fatalf("got %v, %q, want no stage and the pause label", stages, reason)
					}
				} else if !slices.Equal(stages, []string{"review"}) || reason != "" {
					t.Fatalf("got %v, %q, want review", stages, reason)
				}
			})
		}
	}
}

func TestHarnessRouter_SlashCommand(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code", "review", "fix", "retro", "custom-agent"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-triage", Body: "/fs-triage please look"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "triage" {
		t.Fatalf("expected [triage], got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandCustomAgent(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "custom-agent"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-custom-agent", Body: "/fs-custom-agent do the thing"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "custom-agent" {
		t.Fatalf("expected [custom-agent], got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandUnknownAgent(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-unknown", Body: "/fs-unknown"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandInsufficientRole(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-triage", Body: "/fs-triage"}},
		Actor:      Actor{ID: "guest", Role: "read"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for Guest actor, got %v", stages)
	}
}

func TestHarnessRouter_LabelReadyToCode(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "added"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "code" {
		t.Fatalf("expected [code], got %v", stages)
	}
}

func TestHarnessRouter_LabelReadyForReview(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-for-review", Action: "added"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "review" {
		t.Fatalf("expected [review], got %v", stages)
	}
}

func TestHarnessRouter_QueueAliasAuthorizationParity(t *testing.T) {
	for stage, labels := range map[string][]string{
		"code":   {"ready-to-code", "fs:code:ready"},
		"review": {"ready-for-review", "fs:review:ready"},
	} {
		for _, label := range labels {
			for _, tc := range []struct {
				name   string
				kind   string
				role   string
				action string
				state  *ChangeProposalState
				agents []string
				want   bool
			}{
				{"issue writer", "work_item", "write", "added", nil, []string{stage}, true},
				{"issue reader", "work_item", "read", "added", nil, []string{stage}, false},
				{"issue triager", "work_item", "triage", "added", nil, []string{stage}, false},
				{"same project MR", "change_proposal", "write", "added", &ChangeProposalState{}, []string{stage}, true},
				{"fork MR", "change_proposal", "write", "added", &ChangeProposalState{IsFork: true}, []string{stage}, false},
				{"unknown MR origin", "change_proposal", "write", "added", nil, []string{stage}, false},
				{"removed", "work_item", "write", "removed", nil, []string{stage}, false},
				{"uninstalled", "work_item", "write", "added", nil, nil, false},
			} {
				t.Run(label+"/"+tc.name, func(t *testing.T) {
					event := &NormalizedEvent{
						Entity:     Entity{Kind: tc.kind},
						Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: label, Action: tc.action}},
						Actor:      Actor{Role: tc.role},
						State:      State{ChangeProposal: tc.state, Labels: labels},
					}
					got, err := NewHarnessRouter(tc.agents).Route(event)
					if err != nil || (len(got) == 1 && got[0] == stage) != tc.want || len(got) > 1 {
						t.Errorf("Route = %v, %v, want %s dispatched: %t", got, err, stage, tc.want)
					}
				})
			}
		}
	}
	// Compatibility does not introduce a GitLab triage-label route or
	// turn case variants and lookalikes into queue requests.
	for _, label := range []string{"ready-for-triage", "fs:triage:ready", "FS:CODE:READY", "fs:review:ready/extra"} {
		event := &NormalizedEvent{
			Entity:     Entity{Kind: "work_item"},
			Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: label, Action: "added"}},
			Actor:      Actor{Role: "write"},
		}
		if got, err := NewHarnessRouter([]string{"code", "review", "triage"}).Route(event); err != nil || len(got) != 0 {
			t.Errorf("Route(%q) = %v, %v, want no route", label, got, err)
		}
	}
}

// The writer must use the canonical stop even though the router reads both.
func TestNoFixLabel_WriterUsesCanonicalSpelling(t *testing.T) {
	if NoFixLabel != "fs:fix:no-fix" || LegacyNoFixLabel != "fullsend-no-fix" {
		t.Errorf("stop labels: canonical %q, legacy %q", NoFixLabel, LegacyNoFixLabel)
	}
}

func TestHarnessRouter_FixControlAliasParity(t *testing.T) {
	router := NewHarnessRouter([]string{"fix"})
	for _, stop := range []string{"fullsend-no-fix", "fs:fix:no-fix"} {
		for _, optIn := range []string{"fullsend-fix", "fs:fix:opt-in"} {
			t.Run(stop+"/"+optIn, func(t *testing.T) {
				event := &NormalizedEvent{
					Entity:     Entity{Kind: "change_proposal"},
					Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Body: changesRequestedMarker}},
					Actor:      Actor{Kind: "bot", Role: "write"},
					State:      State{ChangeProposal: &ChangeProposalState{}, Labels: []string{optIn, stop}},
				}
				if got, _, err := router.RouteWithReason(event); err != nil || len(got) != 0 {
					t.Errorf("bot fix with stop and opt-in = %v, %v, want blocked", got, err)
				}
				event.Actor.Kind = "human"
				event.Transition.Comment.Command = "/fs-fix"
				if got, err := router.Route(event); err != nil || !slices.Equal(got, []string{"fix"}) {
					t.Errorf("human /fs-fix with stop = %v, %v, want [fix]", got, err)
				}
			})
		}
	}
	// GitLab still lacks author-based opt-in gating: canonical opt-in
	// support must not add that unrelated behavior to the harness router.
	for _, labels := range [][]string{nil, {"fullsend-fix"}, {"fs:fix:opt-in"}, {"FS:FIX:NO-FIX"}} {
		event := &NormalizedEvent{
			Entity:     Entity{Kind: "change_proposal"},
			Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Body: changesRequestedMarker}},
			Actor:      Actor{Kind: "bot"},
			State:      State{ChangeProposal: &ChangeProposalState{}, Labels: labels},
		}
		if got, err := router.Route(event); err != nil || !slices.Equal(got, []string{"fix"}) {
			t.Errorf("bot marker with %v = %v, %v, want [fix]", labels, got, err)
		}
	}
}

func TestHarnessRouter_LabelCodeAgentNotInValidSet(t *testing.T) {
	r := NewHarnessRouter([]string{"review", "triage"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "added"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when code agent disabled, got %v", stages)
	}
}

func TestHarnessRouter_LabelRemovedIgnored(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "removed"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for label removal, got %v", stages)
	}
}

func TestHarnessRouter_LabelForkMRBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "added"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{ChangeProposal: &ChangeProposalState{IsFork: true}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for fork MR label, got %v", stages)
	}
}

func TestHarnessRouter_LabelSameProjectMRAllowed(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "added"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{ChangeProposal: &ChangeProposalState{IsFork: false}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "code" {
		t.Fatalf("expected [code] for same-project MR label, got %v", stages)
	}
}

func TestHarnessRouter_Merged(t *testing.T) {
	r := NewHarnessRouter([]string{"retro", "code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 42},
		Transition: Transition{Kind: "merged"},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "retro" {
		t.Fatalf("expected [retro], got %v", stages)
	}
}

func TestHarnessRouter_Closed(t *testing.T) {
	r := NewHarnessRouter([]string{"retro", "code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 42},
		Transition: Transition{Kind: "closed"},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "retro" {
		t.Fatalf("expected [retro] for closed-unmerged, got %v", stages)
	}
}

func TestHarnessRouter_MergeRequiresWrite(t *testing.T) {
	r := NewHarnessRouter([]string{"retro"})
	for _, transition := range []string{"merged", "closed"} {
		event := &NormalizedEvent{
			Entity:     Entity{Kind: "change_proposal", ID: 42},
			Transition: Transition{Kind: transition},
			Actor:      Actor{ID: "triager", Role: "triage"},
		}

		stages, err := r.Route(event)
		if err != nil {
			t.Fatalf("unexpected error for %s event: %v", transition, err)
		}
		if len(stages) != 0 {
			t.Errorf("expected no stages for %s by a triage actor, got %v", transition, stages)
		}
	}
}

func TestHarnessRouter_ClosedWorkItemNotRouted(t *testing.T) {
	r := NewHarnessRouter([]string{"retro", "code"})

	for _, kind := range []string{"closed", "merged"} {
		event := &NormalizedEvent{
			Entity:     Entity{Kind: "work_item", ID: 42},
			Transition: Transition{Kind: kind},
			Actor:      Actor{ID: "alice", Role: "write"},
		}
		stages, err := r.Route(event)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(stages) != 0 {
			t.Fatalf("expected no stages for %s work_item, got %v", kind, stages)
		}
	}
}

func TestHarnessRouter_Opened(t *testing.T) {
	r := NewHarnessRouter([]string{"review", "retro"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 8},
		Transition: Transition{Kind: "opened"},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "review" {
		t.Fatalf("expected [review], got %v", stages)
	}
}

func TestHarnessRouter_OpenedWorkItemTriaged(t *testing.T) {
	r := NewHarnessRouter([]string{"review", "triage"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "opened"},
		Actor:      Actor{ID: "alice", Role: "write"},
		Source:     Source{System: "gitlab"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "triage" {
		t.Fatalf("expected [triage] for work_item opened, got %v", stages)
	}
}

func TestHarnessRouter_OpenedWorkItemTriageNotInValidSet(t *testing.T) {
	r := NewHarnessRouter([]string{"review"})
	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "opened"},
		Source:     Source{System: "gitlab"},
	}
	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when triage is disabled, got %v", stages)
	}
}

func TestHarnessRouter_OpenedJiraWorkItemIgnored(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})
	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "opened"},
		Source:     Source{System: "jira"},
	}
	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("Jira issue open must not route to triage, got %v", stages)
	}
}

func TestHarnessRouter_OpenedReviewNotInValidSet(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "retro"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 8},
		Transition: Transition{Kind: "opened"},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when review not in valid set, got %v", stages)
	}
}

func TestHarnessRouter_Synchronized(t *testing.T) {
	tests := []struct {
		name   string
		agents []string
		kind   string
		state  State
		want   []string
	}{
		{name: "same-project change proposal routes to review", agents: []string{"review", "fix"}, kind: "change_proposal", state: State{ChangeProposal: &ChangeProposalState{}}, want: []string{"review"}},
		{name: "fork change proposal denied", agents: []string{"review", "fix"}, kind: "change_proposal", state: State{ChangeProposal: &ChangeProposalState{IsFork: true}}, want: nil},
		{name: "unknown change proposal origin denied", agents: []string{"review", "fix"}, kind: "change_proposal", want: nil},
		{name: "review not in valid set", agents: []string{"fix", "retro"}, kind: "change_proposal", state: State{ChangeProposal: &ChangeProposalState{}}, want: nil},
		{name: "work item ignored", agents: []string{"review", "triage"}, kind: "work_item", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewHarnessRouter(tt.agents)
			event := &NormalizedEvent{
				Entity:     Entity{Kind: tt.kind, ID: 8},
				Transition: Transition{Kind: "synchronized"},
				Actor:      Actor{ID: "fullsend-bot", Kind: "bot", Role: "write"},
				Source:     Source{System: "gitlab"},
				State:      tt.state,
			}
			stages, err := r.Route(event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(stages, tt.want) {
				t.Fatalf("stages = %v, want %v", stages, tt.want)
			}
		})
	}
}

func TestChangesRequestedMarkerMatchesSharedConstant(t *testing.T) {
	if changesRequestedMarker != forge.ChangesRequestedMarker {
		t.Fatalf("dispatch marker %q != forge.ChangesRequestedMarker %q", changesRequestedMarker, forge.ChangesRequestedMarker)
	}
}

func TestHarnessRouter_ChangesRequestedMarker(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Changes needed " + forge.ChangesRequestedMarker + " please fix",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{ChangeProposal: &ChangeProposalState{IsFork: false}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "fix" {
		t.Fatalf("expected [fix], got %v", stages)
	}
}

func TestHarnessRouter_ChangesRequestedNoFixLabelBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Changes needed " + forge.ChangesRequestedMarker + " please fix",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{
			Labels:         []string{"fullsend-no-fix"},
			ChangeProposal: &ChangeProposalState{IsFork: false},
		},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when fullsend-no-fix label is present, got %v", stages)
	}
}

func TestHarnessRouter_ChangesRequestedOtherLabelsAllowed(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Changes needed " + forge.ChangesRequestedMarker + " please fix",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{
			Labels:         []string{"fullsend-fix", "some-other-label"},
			ChangeProposal: &ChangeProposalState{IsFork: false},
		},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "fix" {
		t.Fatalf("expected [fix] when fullsend-no-fix is absent, got %v", stages)
	}
}

func TestHarnessRouter_CommentOnlyReviewDoesNotDispatchFix(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Please consider this suggestion <!-- fullsend:review-agent -->",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{ChangeProposal: &ChangeProposalState{IsFork: false}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for comment-only review, got %v", stages)
	}
}

func TestHarnessRouter_ChangesRequestedForkBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"fix"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "<!-- fullsend:changes-requested -->",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{ChangeProposal: &ChangeProposalState{IsFork: true}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for fork MR changes-requested, got %v", stages)
	}
}

func TestHarnessRouter_ChangesRequestedNilChangeProposal(t *testing.T) {
	r := NewHarnessRouter([]string{"fix"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "<!-- fullsend:changes-requested -->",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when ChangeProposal is nil, got %v", stages)
	}
}

func TestHarnessRouter_NeedsInfoCommentNoDispatch(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "work_item", ID: 5},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Here is the info you asked for",
		}},
		Actor: Actor{ID: "reporter", Role: "triage"},
		State: State{Labels: []string{"needs-info", "bug"}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for non-command comment on needs-info issue, got %v", stages)
	}
}

func TestHarnessRouter_NeedsInfoCommentByGuestNoDispatch(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "work_item", ID: 5},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Here is some info",
		}},
		Actor: Actor{ID: "guest", Role: "read"},
		State: State{Labels: []string{"needs-info"}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for non-command comment on needs-info issue, got %v", stages)
	}
}

func TestHarnessRouter_NeedsInfoCommentByEntityAuthorNoDispatch(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "work_item", ID: 5},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "I can clarify",
		}},
		Actor: Actor{ID: "author", Role: "read", IsEntityAuthor: true},
		State: State{Labels: []string{"needs-info"}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for non-command comment on needs-info issue (even from entity author), got %v", stages)
	}
}

func TestHarnessRouter_NeedsInfoWithFsTriageCommand(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "work_item", ID: 5},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Command: "/fs-triage",
			Body:    "/fs-triage please re-evaluate",
		}},
		Actor: Actor{ID: "dev", Role: "write"},
		State: State{Labels: []string{"needs-info"}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "triage" {
		t.Fatalf("expected [triage] for /fs-triage on needs-info issue, got %v", stages)
	}
}

func TestHarnessRouter_NonCommandCommentNoRoute(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "work_item", ID: 5},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Just a comment",
		}},
		Actor: Actor{ID: "dev", Role: "write"},
		State: State{Labels: []string{"bug"}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages without needs-info label, got %v", stages)
	}
}

func TestHarnessRouter_NilEvent(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	stages, err := r.Route(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for nil event, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandMixedCaseNormalized(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-TRIAGE", Body: "/fs-TRIAGE please"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "triage" {
		t.Fatalf("expected [triage] (lowercase), got %v", stages)
	}
}

func TestHarnessRouter_ChangesRequestedHumanIgnored(t *testing.T) {
	r := NewHarnessRouter([]string{"fix"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "<!-- fullsend:changes-requested -->",
		}},
		Actor: Actor{ID: "human", Kind: "human", Role: "write"},
		State: State{ChangeProposal: &ChangeProposalState{IsFork: false}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for human-authored marker, got %v", stages)
	}
}

func TestHarnessRouter_LabelInsufficientRole(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "added"}},
		Actor:      Actor{ID: "reporter", Role: "triage"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for triage-role label event, got %v", stages)
	}
}

func TestHarnessRouter_CaseInsensitiveAgentNames(t *testing.T) {
	r := NewHarnessRouter([]string{"Triage", "CODE"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-triage", Body: "/fs-triage"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "triage" {
		t.Fatalf("expected [triage], got %v", stages)
	}
}

func TestHarnessRouter_MergedRetroNotInValidSet(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 42},
		Transition: Transition{Kind: "merged"},
		Actor:      Actor{ID: "alice", Role: "maintain"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when retro not in valid set, got %v", stages)
	}
}

func TestHarnessRouter_UnknownTransitionKind(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "status_changed"},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for unknown transition, got %v", stages)
	}
}

func TestHarnessRouter_CommentNilComment(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added"},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for nil comment, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandEmptyAfterPrefix(t *testing.T) {
	r := NewHarnessRouter([]string{"triage"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "work_item", ID: 1},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-", Body: "/fs-"}},
		Actor:      Actor{ID: "alice", Role: "write"},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for empty command suffix, got %v", stages)
	}
}

func TestHarnessRouter_ChangesRequestedFixNotInValidSet(t *testing.T) {
	r := NewHarnessRouter([]string{"code", "review"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "<!-- fullsend:changes-requested -->",
		}},
		Actor: Actor{ID: "bot", Kind: "bot", Role: "write"},
		State: State{ChangeProposal: &ChangeProposalState{IsFork: false}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when fix not in valid set, got %v", stages)
	}
}

func TestHarnessRouter_NeedsInfoCommentWriteRoleNoDispatch(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code", "review"})

	event := &NormalizedEvent{
		Entity: Entity{Kind: "work_item", ID: 5},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Here is the info",
		}},
		Actor: Actor{ID: "dev", Role: "write"},
		State: State{Labels: []string{"needs-info"}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for non-command comment on needs-info issue, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandForkMRBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code", "custom-agent"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-code", Body: "/fs-code"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{ChangeProposal: &ChangeProposalState{IsFork: true}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for slash command on fork MR, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandCustomAgentForkMRBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"custom-agent"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-custom-agent", Body: "/fs-custom-agent"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{ChangeProposal: &ChangeProposalState{IsFork: true}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for custom agent slash command on fork MR, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandNilChangeProposalBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-code", Body: "/fs-code"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for slash command with nil ChangeProposal, got %v", stages)
	}
}

func TestHarnessRouter_SlashCommandTriageRoleObservationStage(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code", "review", "fix"})

	tests := []struct {
		name    string
		command string
		entity  Entity
		actor   Actor
		want    []string
	}{
		{
			name:    "triage role dispatches /fs-triage on work_item",
			command: "/fs-triage",
			entity:  Entity{Kind: "work_item", ID: 1},
			actor:   Actor{ID: "triager", Role: "triage"},
			want:    []string{"triage"},
		},
		{
			name:    "triage role dispatches /fs-review on work_item",
			command: "/fs-review",
			entity:  Entity{Kind: "work_item", ID: 1},
			actor:   Actor{ID: "triager", Role: "triage"},
			want:    []string{"review"},
		},
		{
			name:    "triage role rejected for /fs-code on work_item",
			command: "/fs-code",
			entity:  Entity{Kind: "work_item", ID: 1},
			actor:   Actor{ID: "triager", Role: "triage"},
			want:    nil,
		},
		{
			name:    "triage role rejected for /fs-fix on change_proposal",
			command: "/fs-fix",
			entity:  Entity{Kind: "change_proposal", ID: 10},
			actor:   Actor{ID: "triager", Role: "triage"},
			want:    nil,
		},
		{
			name:    "triage role dispatches /fs-review on same-project change_proposal",
			command: "/fs-review",
			entity:  Entity{Kind: "change_proposal", ID: 10},
			actor:   Actor{ID: "triager", Role: "triage"},
			want:    []string{"review"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := &NormalizedEvent{
				Entity:     tt.entity,
				Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: tt.command, Body: tt.command}},
				Actor:      tt.actor,
				State:      State{ChangeProposal: &ChangeProposalState{IsFork: false}},
			}
			stages, err := r.Route(event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.want == nil {
				if len(stages) != 0 {
					t.Fatalf("expected no stages, got %v", stages)
				}
				return
			}
			if len(stages) != len(tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, stages)
			}
			for i, s := range stages {
				if s != tt.want[i] {
					t.Fatalf("expected %v, got %v", tt.want, stages)
				}
			}
		})
	}
}

func TestHarnessRouter_SlashCommandEntityAuthorBypass(t *testing.T) {
	r := NewHarnessRouter([]string{"triage", "code", "review"})

	tests := []struct {
		name    string
		command string
		entity  Entity
		actor   Actor
		want    []string
	}{
		{
			name:    "read-only entity author dispatches /fs-triage on work_item",
			command: "/fs-triage",
			entity:  Entity{Kind: "work_item", ID: 5},
			actor:   Actor{ID: "author", Role: "read", IsEntityAuthor: true},
			want:    []string{"triage"},
		},
		{
			name:    "read-only entity author dispatches /fs-review on work_item",
			command: "/fs-review",
			entity:  Entity{Kind: "work_item", ID: 5},
			actor:   Actor{ID: "author", Role: "read", IsEntityAuthor: true},
			want:    []string{"review"},
		},
		{
			name:    "read-only entity author rejected for /fs-triage on change_proposal",
			command: "/fs-triage",
			entity:  Entity{Kind: "change_proposal", ID: 10},
			actor:   Actor{ID: "author", Role: "read", IsEntityAuthor: true},
			want:    nil,
		},
		{
			name:    "read-only entity author rejected for /fs-code on work_item",
			command: "/fs-code",
			entity:  Entity{Kind: "work_item", ID: 5},
			actor:   Actor{ID: "author", Role: "read", IsEntityAuthor: true},
			want:    nil,
		},
		{
			name:    "read-only non-author rejected for /fs-triage on work_item",
			command: "/fs-triage",
			entity:  Entity{Kind: "work_item", ID: 5},
			actor:   Actor{ID: "other", Role: "read", IsEntityAuthor: false},
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := &NormalizedEvent{
				Entity:     tt.entity,
				Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: tt.command, Body: tt.command}},
				Actor:      tt.actor,
				State:      State{ChangeProposal: &ChangeProposalState{IsFork: false}},
			}
			stages, err := r.Route(event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.want == nil {
				if len(stages) != 0 {
					t.Fatalf("expected no stages, got %v", stages)
				}
				return
			}
			if len(stages) != len(tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, stages)
			}
			for i, s := range stages {
				if s != tt.want[i] {
					t.Fatalf("expected %v, got %v", tt.want, stages)
				}
			}
		})
	}
}

func TestHarnessRouter_SlashCommandSameProjectMRAllowed(t *testing.T) {
	r := NewHarnessRouter([]string{"code"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-code", Body: "/fs-code"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{ChangeProposal: &ChangeProposalState{IsFork: false}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "code" {
		t.Fatalf("expected [code] for same-project MR slash command, got %v", stages)
	}
}

func TestRoleLevel(t *testing.T) {
	tests := []struct {
		role  string
		level int
	}{
		{"", 0},
		{"unknown", 0},
		{"read", 1},
		{"triage", 2},
		{"write", 3},
		{"maintain", 4},
		{"admin", 5},
	}
	for _, tt := range tests {
		if got := RoleLevel(tt.role); got != tt.level {
			t.Errorf("RoleLevel(%q) = %d, want %d", tt.role, got, tt.level)
		}
	}
}

func TestHasRole(t *testing.T) {
	tests := []struct {
		actor    string
		required string
		want     bool
	}{
		{"admin", "write", true},
		{"write", "write", true},
		{"triage", "write", false},
		{"read", "triage", false},
		{"", "read", false},
		{"admin", "admin", true},
		{"maintain", "admin", false},
		{"admin", "typo", false},
		{"write", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		if got := HasRole(tt.actor, tt.required); got != tt.want {
			t.Errorf("HasRole(%q, %q) = %v, want %v", tt.actor, tt.required, got, tt.want)
		}
	}
}

func TestHarnessRouter_SlashCommandReviewOnForkMR(t *testing.T) {
	forkState := State{ChangeProposal: &ChangeProposalState{IsFork: true}}
	tests := []struct {
		name   string
		agents []string
		cmd    string
		actor  Actor
		state  State
		want   []string
	}{
		{name: "review by triage-role actor allowed", agents: []string{"review"}, cmd: "/fs-review", actor: Actor{ID: "alice", Role: "triage"}, state: forkState, want: []string{"review"}},
		{name: "review by write-role actor allowed", agents: []string{"review"}, cmd: "/fs-review", actor: Actor{ID: "alice", Role: "write"}, state: forkState, want: []string{"review"}},
		{name: "mixed-case review allowed", agents: []string{"review"}, cmd: "/fs-Review", actor: Actor{ID: "alice", Role: "triage"}, state: forkState, want: []string{"review"}},
		{name: "review by read-only actor denied", agents: []string{"review"}, cmd: "/fs-review", actor: Actor{ID: "bob", Role: "read"}, state: forkState},
		{name: "review by read-only MR author denied", agents: []string{"review"}, cmd: "/fs-review", actor: Actor{ID: "bob", Role: "read", IsEntityAuthor: true}, state: forkState},
		{name: "review not installed denied", agents: []string{"code"}, cmd: "/fs-review", actor: Actor{ID: "alice", Role: "write"}, state: forkState},
		{name: "review with unknown origin denied", agents: []string{"review"}, cmd: "/fs-review", actor: Actor{ID: "alice", Role: "write"}, state: State{}},
		{name: "fix denied on fork", agents: []string{"review", "fix"}, cmd: "/fs-fix", actor: Actor{ID: "alice", Role: "admin"}, state: forkState},
		{name: "code denied on fork", agents: []string{"review", "code"}, cmd: "/fs-code", actor: Actor{ID: "alice", Role: "admin"}, state: forkState},
		{name: "triage denied on fork", agents: []string{"review", "triage"}, cmd: "/fs-triage", actor: Actor{ID: "alice", Role: "admin"}, state: forkState},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewHarnessRouter(tt.agents)
			event := &NormalizedEvent{
				Entity:     Entity{Kind: "change_proposal", ID: 10},
				Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: tt.cmd, Body: tt.cmd}},
				Actor:      tt.actor,
				State:      tt.state,
			}
			stages, err := r.Route(event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(stages, tt.want) {
				t.Fatalf("Route() = %v, want %v", stages, tt.want)
			}
		})
	}
}

func TestHarnessRouter_LabelReadyForReviewForkMRBlocked(t *testing.T) {
	r := NewHarnessRouter([]string{"review"})

	event := &NormalizedEvent{
		Entity:     Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-for-review", Action: "added"}},
		Actor:      Actor{ID: "alice", Role: "write"},
		State:      State{ChangeProposal: &ChangeProposalState{IsFork: true}},
	}

	stages, err := r.Route(event)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for ready-for-review label on fork MR, got %v", stages)
	}
}

func TestHarnessRouter_RouteWithReason(t *testing.T) {
	forkState := State{ChangeProposal: &ChangeProposalState{IsFork: true}}
	sameState := State{ChangeProposal: &ChangeProposalState{IsFork: false}}
	comment := func(cmd string) Transition {
		return Transition{Kind: "comment_added", Comment: &TransitionComment{Command: cmd, Body: cmd}}
	}
	mr := Entity{Kind: "change_proposal", ID: 10}
	issue := Entity{Kind: "work_item", ID: 3}
	tests := []struct {
		name       string
		agents     []string
		event      *NormalizedEvent
		wantStages []string
		wantReason string // substring; empty means the reason must be empty
	}{
		{name: "nil event", event: nil, wantReason: "nil event"},
		{name: "unknown transition", event: &NormalizedEvent{Transition: Transition{Kind: "reopened"}}, wantReason: `transition kind "reopened" is not routed`},
		{name: "nil comment", event: &NormalizedEvent{Transition: Transition{Kind: "comment_added"}}, wantReason: "has no comment"},
		{name: "plain comment", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Body: "hi"}}, State: sameState}, wantReason: "not a slash command"},
		{name: "non fs command", agents: []string{"review"}, event: &NormalizedEvent{Entity: issue, Transition: comment("/assign")}, wantReason: "not an /fs- command"},
		{name: "empty fs command", agents: []string{"review"}, event: &NormalizedEvent{Entity: issue, Transition: comment("/fs-")}, wantReason: "empty /fs- command"},
		{name: "fork code", agents: []string{"code"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-code"), Actor: Actor{Role: "write"}, State: forkState}, wantReason: "only /fs-review is allowed on forks"},
		{name: "unknown origin", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review"), Actor: Actor{Role: "write"}}, wantReason: "unknown origin"},
		{name: "agent missing", agents: []string{"code"}, event: &NormalizedEvent{Entity: issue, Transition: comment("/fs-review"), Actor: Actor{Role: "write"}}, wantReason: `agent "review" is not installed`},
		{name: "author pauses", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review-stop"), Actor: Actor{Kind: "human", Role: "none", IsEntityAuthor: true}}, wantStages: []string{ReviewStopStage}},
		{name: "writer resumes", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review-resume"), Actor: Actor{Kind: "human", Role: "write"}, State: forkState}, wantStages: []string{ReviewResumeStage}},
		{name: "bot author denied", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review-stop"), Actor: Actor{Kind: "bot", Role: "write", IsEntityAuthor: true}}, wantReason: "human-authored"},
		{name: "control on issue denied", agents: []string{"review"}, event: &NormalizedEvent{Entity: issue, Transition: comment("/fs-review-resume"), Actor: Actor{Kind: "human", Role: "write"}}, wantReason: "human-authored"},
		{name: "resume without review", agents: []string{"code"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review-resume"), Actor: Actor{Kind: "human", Role: "write"}}, wantReason: "not installed"},
		{name: "unrelated reviewer denied", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review-stop"), Actor: Actor{Kind: "human", Role: "triage"}}, wantReason: "authorship"},
		{name: "question is not a command", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-review-stop", Body: "/fs-review-stop?"}}, Actor: Actor{Kind: "human", Role: "write"}}, wantReason: "exact"},
		{name: "fix-stop writes label", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "write"}, State: sameState}, wantStages: []string{FixStopStage}},
		{name: "fix-stop without fix agent installed", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "write"}, State: sameState}, wantStages: []string{FixStopStage}},
		{name: "fix-stop MR author without write", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "none", IsEntityAuthor: true}, State: sameState}, wantStages: []string{FixStopStage}},
		{name: "fix-stop below write", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "read"}, State: sameState}, wantReason: `below the required "write" role`},
		{name: "fix-stop on work item", agents: []string{"fix"}, event: &NormalizedEvent{Entity: issue, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "write"}}, wantReason: "applies only to merge requests"},
		{name: "fix-stop with trailing question", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-fix-stop", Body: "/fs-fix-stop? should we use this"}}, Actor: Actor{Role: "write"}, State: sameState}, wantReason: "must be the only text"},
		{name: "fix-stop with instruction", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-fix-stop", Body: "/fs-fix-stop please stop the bot"}}, Actor: Actor{Role: "write"}, State: sameState}, wantReason: "must be the only text"},
		{name: "fix-stop with trailing punctuation", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Command: "/fs-fix-stop", Body: "/fs-fix-stop."}}, Actor: Actor{Role: "write"}, State: sameState}, wantReason: "must be the only text"},
		{name: "fix-stop on fork", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "write"}, State: forkState}, wantStages: []string{FixStopStage}},
		{name: "fix-stop with unknown origin", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "write"}}, wantStages: []string{FixStopStage}},
		{name: "fix-stop from bot", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "write", Kind: "bot"}, State: sameState}, wantReason: "bot-authored comments cannot stop fix"},
		{name: "fix-stop from bot author", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix-stop"), Actor: Actor{Role: "none", Kind: "bot", IsEntityAuthor: true}, State: sameState}, wantReason: "bot-authored comments cannot stop fix"},
		{name: "fix slash command ignores no-fix label", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-fix"), Actor: Actor{Role: "write"}, State: State{ChangeProposal: &ChangeProposalState{}, Labels: []string{NoFixLabel}}}, wantStages: []string{"fix"}},
		{name: "explicit review while paused", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review"), Actor: Actor{Role: "triage"}, State: State{ChangeProposal: &ChangeProposalState{}, Labels: []string{ReviewPauseLabel}}}, wantStages: []string{"review"}},
		{name: "queue review while paused", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "fs:review:ready", Action: "added"}}, Actor: Actor{Role: "write"}, State: State{ChangeProposal: &ChangeProposalState{}, Labels: []string{ReviewPauseLabel}}}, wantStages: []string{"review"}},
		{name: "role too low", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review"), Actor: Actor{Role: "read"}, State: forkState}, wantReason: `actor role "read" is below the required "triage" role`},
		{name: "fork review dispatched", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: comment("/fs-review"), Actor: Actor{Role: "triage"}, State: forkState}, wantStages: []string{"review"}},
		{name: "changes requested on fork", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Body: changesRequestedMarker}}, Actor: Actor{Kind: "bot"}, State: forkState}, wantReason: "fix is not allowed"},
		{name: "changes requested fix missing", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Body: changesRequestedMarker}}, Actor: Actor{Kind: "bot"}, State: sameState}, wantReason: "fix agent is not installed"},
		{name: "changes requested no-fix label", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{Body: changesRequestedMarker}}, Actor: Actor{Kind: "bot"}, State: State{ChangeProposal: &ChangeProposalState{}, Labels: []string{NoFixLabel}}}, wantReason: NoFixLabel},
		{name: "label removed", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-for-review", Action: "removed"}}}, wantReason: "not a label addition"},
		{name: "label other", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "bug", Action: "added"}}}, wantReason: `label "bug" does not trigger a stage`},
		{name: "label fork", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-for-review", Action: "added"}}, Actor: Actor{Role: "write"}, State: forkState}, wantReason: "labels do not dispatch on forks"},
		{name: "label role", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-for-review", Action: "added"}}, Actor: Actor{Role: "triage"}, State: sameState}, wantReason: `below the required "write" role`},
		{name: "label agent missing", agents: []string{"code"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-for-review", Action: "added"}}, Actor: Actor{Role: "write"}, State: sameState}, wantReason: `agent "review" is not installed`},
		{name: "merged work item", agents: []string{"retro"}, event: &NormalizedEvent{Entity: issue, Transition: Transition{Kind: "closed"}}, wantReason: "work_item closed is not routed"},
		{name: "merged role", agents: []string{"retro"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "merged"}, Actor: Actor{Role: "read"}}, wantReason: `below the required "write" role`},
		{name: "merged retro missing", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "merged"}, Actor: Actor{Role: "write"}}, wantReason: `agent "retro" is not installed`},
		{name: "opened jira", agents: []string{"triage"}, event: &NormalizedEvent{Entity: issue, Source: Source{System: "jira"}, Transition: Transition{Kind: "opened"}}, wantReason: "opened jira work item is not routed"},
		{name: "opened triage missing", agents: []string{"review"}, event: &NormalizedEvent{Entity: issue, Source: Source{System: "gitlab"}, Transition: Transition{Kind: "opened"}}, wantReason: `agent "triage" is not installed`},
		{name: "opened review missing", agents: []string{"triage"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "opened"}}, wantReason: `agent "review" is not installed`},
		{name: "opened other entity", agents: []string{"review"}, event: &NormalizedEvent{Entity: Entity{Kind: "other"}, Transition: Transition{Kind: "opened"}}, wantReason: "opened other is not routed"},
		{name: "synchronized work item", agents: []string{"review"}, event: &NormalizedEvent{Entity: issue, Transition: Transition{Kind: "synchronized"}}, wantReason: "synchronized work_item is not routed"},
		{name: "synchronized fork", agents: []string{"review"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "synchronized"}, State: forkState}, wantReason: "use /fs-review"},
		{name: "synchronized review missing", agents: []string{"fix"}, event: &NormalizedEvent{Entity: mr, Transition: Transition{Kind: "synchronized"}, State: sameState}, wantReason: `agent "review" is not installed`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewHarnessRouter(tt.agents)
			stages, reason, err := r.RouteWithReason(tt.event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(stages, tt.wantStages) {
				t.Fatalf("stages = %v, want %v", stages, tt.wantStages)
			}
			if tt.wantReason == "" {
				if reason != "" {
					t.Fatalf("reason = %q, want empty", reason)
				}
				return
			}
			if !strings.Contains(reason, tt.wantReason) {
				t.Fatalf("reason = %q, want substring %q", reason, tt.wantReason)
			}
		})
	}
}

// TestIssueEventStages pins IssueEventStages to the stages HarnessRouter
// actually routes an issue webhook event to (an opened issue, a closed issue,
// and a label addition on an issue). `repos install` keeps the project webhook
// subscribed to issue events only while one of these stages is enabled.
func TestIssueEventStages(t *testing.T) {
	builtins := []string{"triage", "code", "review", "fix", "retro", "prioritize"}
	events := map[string]*NormalizedEvent{
		"issue opened": {
			Entity:     Entity{Kind: "work_item", ID: 1},
			Transition: Transition{Kind: "opened"},
			Actor:      Actor{ID: "alice", Role: "write"},
			Source:     Source{System: "gitlab"},
		},
		"issue closed": {
			Entity:     Entity{Kind: "work_item", ID: 1},
			Transition: Transition{Kind: "closed"},
			Actor:      Actor{ID: "alice", Role: "write"},
			Source:     Source{System: "gitlab"},
		},
		"ready-to-code added": {
			Entity:     Entity{Kind: "work_item", ID: 1},
			Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "ready-to-code", Action: "added"}},
			Actor:      Actor{ID: "alice", Role: "write"},
			Source:     Source{System: "gitlab"},
		},
		"other label added": {
			Entity:     Entity{Kind: "work_item", ID: 1},
			Transition: Transition{Kind: "label_changed", Label: &TransitionLabel{Name: "bug", Action: "added"}},
			Actor:      Actor{ID: "alice", Role: "write"},
			Source:     Source{System: "gitlab"},
		},
	}
	routed := map[string]bool{}
	for _, name := range builtins {
		r := NewHarnessRouter([]string{name})
		for desc, ev := range events {
			stages, err := r.Route(ev)
			if err != nil {
				t.Fatalf("%s with only %q enabled: %v", desc, name, err)
			}
			if len(stages) > 0 {
				routed[name] = true
			}
		}
	}
	want := IssueEventStages()
	for _, name := range builtins {
		if routed[name] != slices.Contains(want, name) {
			t.Errorf("stage %q: routed by an issue webhook event = %v, but IssueEventStages = %v", name, routed[name], want)
		}
	}
}
