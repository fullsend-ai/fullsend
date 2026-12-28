package dispatch

import (
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// Acceptance tests for the author-access half of #7421's GitLab fix
// opt-in gate: GitHub's changes-requested dispatch path requires the PR
// author to have write permission on top of the fullsend-fix label
// (reusable-dispatch.yml), and the router mirrors that check whenever
// the poller resolved the MR author's project membership role
// (ChangeProposalState.AuthorRole; a GitLab Developer maps to write).
// The frozen tests in router_fix_optin_test.go pin the label half and
// the label-as-explicit-consent default for an author the poller could
// not classify; these pin the role half.

// fixAccessMarkerEvent returns a bot-authored changes-requested marker
// comment on a same-project GitLab MR whose author carries the given
// classification and membership role.
func fixAccessMarkerEvent(kind, role string, labels []string) *NormalizedEvent {
	return &NormalizedEvent{
		Entity: Entity{Kind: "change_proposal", ID: 10},
		Transition: Transition{Kind: "comment_added", Comment: &TransitionComment{
			Body: "Changes needed " + forge.ChangesRequestedMarker + " please fix",
		}},
		Actor: Actor{ID: "review-bot", Kind: "bot", Role: "write"},
		State: State{
			Labels: labels,
			ChangeProposal: &ChangeProposalState{
				ID:         10,
				AuthorID:   "mr-author",
				AuthorKind: kind,
				AuthorRole: role,
				IsFork:     false,
			},
		},
		Source: Source{System: "gitlab"},
	}
}

// TestHarnessRouter_ChangesRequestedLabelNeedsAuthorWriteAccess: the
// fullsend-fix label opts a non-coder author in only while that author
// still holds at least Developer (write) access. Every resolved role
// below write refuses the marker — a Reporter who added the label to a
// demoted author's MR must not start a write-capable run GitHub's gate
// would refuse — while write and above dispatch, matching the
// permission check GitHub's changes-requested dispatch path adds on top
// of the label check.
func TestHarnessRouter_ChangesRequestedLabelNeedsAuthorWriteAccess(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})
	cases := []struct {
		name  string
		kind  string
		role  string
		label bool
		want  int
	}{
		{name: "label + Developer author dispatches", kind: "human", role: "write", label: true, want: 1},
		{name: "label + Maintainer author dispatches", kind: "bot", role: "maintain", label: true, want: 1},
		{name: "label + Owner author dispatches", kind: "human", role: "admin", label: true, want: 1},
		{name: "label + Reporter author skips", kind: "human", role: "triage", label: true, want: 0},
		{name: "label + Guest author skips", kind: "human", role: "read", label: true, want: 0},
		{name: "label + removed author skips", kind: "human", role: "none", label: true, want: 0},
		{name: "no label + Developer author skips", kind: "human", role: "write", label: false, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			labels := []string(nil)
			if tc.label {
				labels = []string{fixOptInLabel}
			}
			stages, _, err := r.RouteWithReason(fixAccessMarkerEvent(tc.kind, tc.role, labels))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(stages) != tc.want {
				t.Fatalf("stages = %v, want %d", stages, tc.want)
			}
		})
	}
}

// TestHarnessRouter_ChangesRequestedBelowWriteReasonNamesAccess: the
// skip reason for a labeled marker whose author is below Developer names
// the missing author access and the manual /fs-fix path, so an operator
// reading the poll log can act on it.
func TestHarnessRouter_ChangesRequestedBelowWriteReasonNamesAccess(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	stages, reason, err := r.RouteWithReason(fixAccessMarkerEvent("human", "triage", []string{fixOptInLabel}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("stages = %v, want none below Developer access", stages)
	}
	for _, want := range []string{"Developer", fixOptInLabel, "/fs-fix"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("skip reason %q must name %q", reason, want)
		}
	}
}

// TestHarnessRouter_ChangesRequestedUnresolvedRoleKeepsLabelConsent: an
// author whose membership role the producer did not resolve (empty
// AuthorRole — the GitLab poller fails the change-proposal state when
// the lookup errors, and the configured coder skips the lookup) keeps
// the fullsend-fix label as explicit consent, the fail-closed default
// the frozen label tests pin for an unclassifiable author. The coder is
// exempt from both the label and the role gate, matching GitHub's bot
// path, which carries neither check.
func TestHarnessRouter_ChangesRequestedUnresolvedRoleKeepsLabelConsent(t *testing.T) {
	r := NewHarnessRouter([]string{"fix", "review"})

	stages, err := r.Route(fixAccessMarkerEvent("human", "", []string{fixOptInLabel}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "fix" {
		t.Fatalf("stages = %v, want [fix]: an unresolved role keeps the %s label as consent", stages, fixOptInLabel)
	}

	stages, err = r.Route(fixAccessMarkerEvent(AuthorKindCoder, "", nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "fix" {
		t.Fatalf("stages = %v, want [fix]: the coder is exempt from the label and role gates", stages)
	}
}
