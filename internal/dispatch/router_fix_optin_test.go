package dispatch

import (
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// Acceptance tests for #7421: the GitLab half of GitHub's fix
// eligibility gate (check-fix-eligibility.sh) — a bot-authored
// changes-requested marker dispatches fix only when the MR author is the
// configured fullsend coder identity, or the MR carries the
// fullsend-fix opt-in label. These tests exercise the router with the
// fields that exist on the base; an author the router cannot classify
// (no resolved author identity in the change-proposal state) classifies
// as unknown and must fail closed, matching IsFork's fail-closed
// default.

// fixOptInMarkerEvent returns a bot-authored changes-requested marker
// comment on a same-project GitLab MR with the given labels. The
// change-proposal state carries an author login but no resolved author
// classification, so the router must treat the author as unknown.
func fixOptInMarkerEvent(labels []string) *NormalizedEvent {
	return &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Changes needed " + forge.ChangesRequestedMarker + " please fix",
		}},
		Actor: Actor{ID: "review-bot", Kind: "bot", Role: "write"},
		State: State{
			Labels: labels,
			ChangeProposal: &ChangeProposalState{
				ID:       10,
				AuthorID: "mr-author",
				IsFork:   false,
			},
		},
		Source: Source{System: "gitlab"},
	}
}

// TestHarnessRouter_ChangesRequestedUnknownAuthorRequiresFixLabel (fail
// closed for unknown authors): a marker on an MR whose author the
// router cannot classify as the configured coder identity selects no
// stage, and the skip reason names the missing fullsend-fix label.
func TestHarnessRouter_ChangesRequestedUnknownAuthorRequiresFixLabel(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	stages, reason, err := r.RouteWithReason(fixOptInMarkerEvent(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for an unclassified MR author without %s, got %v", fixOptInLabel, stages)
	}
	if !strings.Contains(reason, fixOptInLabel) {
		t.Fatalf("skip reason %q must name the missing %s label", reason, fixOptInLabel)
	}
}

// TestHarnessRouter_ChangesRequestedFixLabelOptInAllows: the
// fullsend-fix label is the MR author's opt-in — with it, the marker
// dispatches fix for an author that is not the coder identity.
func TestHarnessRouter_ChangesRequestedFixLabelOptInAllows(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	stages, err := r.Route(fixOptInMarkerEvent([]string{fixOptInLabel}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "fix" {
		t.Fatalf("expected [fix] with the %s label, got %v", fixOptInLabel, stages)
	}
}

// TestHarnessRouter_ChangesRequestedNoFixLabelBeatsFixLabel:
// fullsend-no-fix keeps priority — the stop valve suppresses fix even
// when the opt-in label is present, regardless of author identity.
func TestHarnessRouter_ChangesRequestedNoFixLabelBeatsFixLabel(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	stages, err := r.Route(fixOptInMarkerEvent([]string{fixOptInLabel, NoFixLabel}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages when %s is present alongside %s, got %v", NoFixLabel, fixOptInLabel, stages)
	}
}
