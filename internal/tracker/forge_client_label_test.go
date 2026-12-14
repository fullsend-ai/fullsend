package tracker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

var _ Labeler = (*ForgeClient)(nil)

func newLabelForge(project string, labels ...string) *forge.FakeClient {
	fc := forge.NewFakeClient()
	fc.OpenIssues = map[string][]forge.Issue{project: {{Number: 5, Labels: labels}}}
	return fc
}

func issueLabels(t *testing.T, tc *ForgeClient, project string) []string {
	t.Helper()
	issue, err := tc.GetIssue(context.Background(), project, 5)
	if err != nil {
		t.Fatal(err)
	}
	return issue.Labels
}

func TestForgeClient_AddIssueLabel(t *testing.T) {
	for _, project := range []string{"acme/widgets", "grp/sub/proj"} {
		t.Run(project, func(t *testing.T) {
			fc := newLabelForge(project, "bug")
			tc := NewForgeClient(fc)
			ctx := context.Background()

			if err := tc.AddIssueLabel(ctx, project, 5, "triaged"); err != nil {
				t.Fatal(err)
			}
			if got := issueLabels(t, tc, project); !slices.Equal(got, []string{"bug", "triaged"}) {
				t.Fatalf("labels = %v", got)
			}

			// A repeated add sends no update: an injected write error
			// is never reached.
			fc.Errors = map[string]error{"AddIssueLabels": errors.New("unexpected write")}
			if err := tc.AddIssueLabel(ctx, project, 5, "triaged"); err != nil {
				t.Fatalf("repeated add: %v", err)
			}
			if got := issueLabels(t, tc, project); !slices.Equal(got, []string{"bug", "triaged"}) {
				t.Fatalf("labels after repeat = %v", got)
			}
		})
	}
}

func TestForgeClient_AddIssueLabel_MatchesCase(t *testing.T) {
	fc := newLabelForge("acme/widgets", "Bug")
	tc := NewForgeClient(fc)

	// GitHub label names are case-insensitive: the label is already
	// applied, so no write is attempted (an injected write error would
	// surface).
	fc.Errors = map[string]error{"AddIssueLabels": errors.New("unexpected write")}
	if err := tc.AddIssueLabel(context.Background(), "acme/widgets", 5, "bug"); err != nil {
		t.Fatalf("add with different case: %v", err)
	}
	if got := issueLabels(t, tc, "acme/widgets"); !slices.Equal(got, []string{"Bug"}) {
		t.Fatalf("labels = %v", got)
	}
}

func TestForgeClient_AddIssueLabel_ExactLabels(t *testing.T) {
	fc := newLabelForge("grp/proj", "Bug")
	tc := NewForgeClient(fc).WithExactLabels()

	// GitLab labels that differ only by case are distinct: adding "bug"
	// to an issue that has "Bug" applies it.
	if err := tc.AddIssueLabel(context.Background(), "grp/proj", 5, "bug"); err != nil {
		t.Fatal(err)
	}
	if got := issueLabels(t, tc, "grp/proj"); !slices.Equal(got, []string{"Bug", "bug"}) {
		t.Fatalf("labels = %v", got)
	}

	// An exact repeat still sends nothing.
	fc.Errors = map[string]error{"AddIssueLabels": errors.New("unexpected write")}
	if err := tc.AddIssueLabel(context.Background(), "grp/proj", 5, "bug"); err != nil {
		t.Fatalf("repeated add: %v", err)
	}
}

func TestForgeClient_AddIssueLabel_Errors(t *testing.T) {
	ctx := context.Background()

	tc := NewForgeClient(newLabelForge("acme/widgets"))
	if err := tc.AddIssueLabel(ctx, "acme/widgets", 99, "x"); !IsNotFound(err) {
		t.Fatalf("missing issue: err = %v, want not found", err)
	}
	if err := tc.AddIssueLabel(ctx, "widgets", 5, "x"); err == nil {
		t.Fatal("malformed project: want error")
	}

	fc := newLabelForge("acme/widgets")
	fc.Errors = map[string]error{"AddIssueLabels": fmt.Errorf("add: %w", forge.ErrForbidden)}
	if err := NewForgeClient(fc).AddIssueLabel(ctx, "acme/widgets", 5, "x"); !forge.IsForbidden(err) {
		t.Fatalf("refused write: err = %v, want forbidden", err)
	}
}

func TestForgeClient_RemoveIssueLabel(t *testing.T) {
	for _, project := range []string{"acme/widgets", "grp/sub/proj"} {
		t.Run(project, func(t *testing.T) {
			fc := newLabelForge(project, "bug", "triaged")
			tc := NewForgeClient(fc)
			ctx := context.Background()

			for range 2 {
				if err := tc.RemoveIssueLabel(ctx, project, 5, "triaged"); err != nil {
					t.Fatal(err)
				}
			}
			if got := issueLabels(t, tc, project); !slices.Equal(got, []string{"bug"}) {
				t.Fatalf("labels = %v", got)
			}
			if want := []string{project + "/5/triaged"}; !slices.Equal(fc.RemovedIssueLabels, want) {
				t.Fatalf("removals = %v, want %v (a repeated remove sends nothing)", fc.RemovedIssueLabels, want)
			}
		})
	}
}

func TestForgeClient_RemoveIssueLabel_MatchesCase(t *testing.T) {
	fc := newLabelForge("acme/widgets", "Bug", "bug")
	tc := NewForgeClient(fc)
	if err := tc.RemoveIssueLabel(context.Background(), "acme/widgets", 5, "bug"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"acme/widgets/5/bug"}; !slices.Equal(fc.RemovedIssueLabels, want) {
		t.Fatalf("removals = %v, want %v (exact match preferred)", fc.RemovedIssueLabels, want)
	}

	fc = newLabelForge("acme/widgets", "Needs-Triage")
	tc = NewForgeClient(fc)
	if err := tc.RemoveIssueLabel(context.Background(), "acme/widgets", 5, "needs-triage"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"acme/widgets/5/Needs-Triage"}; !slices.Equal(fc.RemovedIssueLabels, want) {
		t.Fatalf("removals = %v, want %v (removed under the applied name)", fc.RemovedIssueLabels, want)
	}
}

func TestForgeClient_RemoveIssueLabel_ExactLabels(t *testing.T) {
	ctx := context.Background()

	// Removing an absent case variant is a no-op.
	fc := newLabelForge("grp/proj", "Bug")
	tc := NewForgeClient(fc).WithExactLabels()
	if err := tc.RemoveIssueLabel(ctx, "grp/proj", 5, "bug"); err != nil {
		t.Fatal(err)
	}
	if len(fc.RemovedIssueLabels) != 0 {
		t.Fatalf("removals = %v, want none", fc.RemovedIssueLabels)
	}
	if got := issueLabels(t, tc, "grp/proj"); !slices.Equal(got, []string{"Bug"}) {
		t.Fatalf("labels = %v", got)
	}

	// With both variants present, a repeated removal removes only the
	// exact match once and keeps the other variant.
	fc = newLabelForge("grp/proj", "Bug", "bug")
	tc = NewForgeClient(fc).WithExactLabels()
	for range 2 {
		if err := tc.RemoveIssueLabel(ctx, "grp/proj", 5, "bug"); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"grp/proj/5/bug"}; !slices.Equal(fc.RemovedIssueLabels, want) {
		t.Fatalf("removals = %v, want %v", fc.RemovedIssueLabels, want)
	}
	if got := issueLabels(t, tc, "grp/proj"); !slices.Equal(got, []string{"Bug"}) {
		t.Fatalf("labels = %v", got)
	}
}

func TestForgeClient_RemoveIssueLabel_Errors(t *testing.T) {
	ctx := context.Background()

	tc := NewForgeClient(newLabelForge("acme/widgets", "x"))
	if err := tc.RemoveIssueLabel(ctx, "acme/widgets", 99, "x"); !IsNotFound(err) {
		t.Fatalf("missing issue: err = %v, want not found", err)
	}
	if err := tc.RemoveIssueLabel(ctx, "widgets", 5, "x"); err == nil {
		t.Fatal("malformed project: want error")
	}

	// A label removed between the read and the write counts as removed.
	fc := newLabelForge("acme/widgets", "x")
	fc.Errors = map[string]error{"RemoveIssueLabel": forge.ErrNotFound}
	if err := NewForgeClient(fc).RemoveIssueLabel(ctx, "acme/widgets", 5, "x"); err != nil {
		t.Fatalf("concurrent removal: %v", err)
	}

	fc = newLabelForge("acme/widgets", "x")
	fc.Errors = map[string]error{"RemoveIssueLabel": fmt.Errorf("remove: %w", forge.ErrForbidden)}
	if err := NewForgeClient(fc).RemoveIssueLabel(ctx, "acme/widgets", 5, "x"); !forge.IsForbidden(err) {
		t.Fatalf("refused write: err = %v, want forbidden", err)
	}
}
