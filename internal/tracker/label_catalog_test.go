package tracker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

var (
	_ LabelCatalog = (*ForgeClient)(nil)
	_ LabelCatalog = (*JiraClient)(nil)
)

func TestForgeClient_LabelExists(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.RepoLabels = map[string][]string{"grp/sub/proj": {"bug"}}
	tc := NewForgeClient(fc)
	ctx := context.Background()

	for label, want := range map[string]bool{"bug": true, "triaged": false} {
		got, err := tc.LabelExists(ctx, "grp/sub/proj", label)
		if err != nil || got != want {
			t.Fatalf("LabelExists(%q) = %v, %v; want %v", label, got, err, want)
		}
	}
	if _, err := tc.LabelExists(ctx, "no-slash", "bug"); err == nil {
		t.Fatal("LabelExists must reject a malformed project")
	}
}

func TestForgeClient_EnsureLabel(t *testing.T) {
	ctx := context.Background()
	spec := LabelSpec{Color: "0e8a16", Description: "Triggers dispatch"}

	t.Run("creates a missing label once", func(t *testing.T) {
		fc := forge.NewFakeClient()
		tc := NewForgeClient(fc)
		for range 2 {
			if err := tc.EnsureLabel(ctx, "acme/widgets", "ready", spec); err != nil {
				t.Fatal(err)
			}
		}
		want := []forge.LabelDefinition{{Name: "ready", Color: "0e8a16", Description: "Triggers dispatch"}}
		if got := fc.CreatedLabels["acme/widgets"]; !slices.Equal(got, want) {
			t.Fatalf("CreatedLabels = %v, want %v", got, want)
		}
	})

	t.Run("leaves an existing label unchanged", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.RepoLabels = map[string][]string{"acme/widgets": {"ready"}}
		tc := NewForgeClient(fc)
		if err := tc.EnsureLabel(ctx, "acme/widgets", "ready", spec); err != nil {
			t.Fatal(err)
		}
		if len(fc.CreatedLabels) != 0 {
			t.Fatalf("an existing label must not be recreated: %v", fc.CreatedLabels)
		}
	})

	t.Run("a concurrent create counts as created", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors = map[string]error{"CreateLabel": fmt.Errorf("create label: %w", forge.ErrAlreadyExists)}
		if err := NewForgeClient(fc).EnsureLabel(ctx, "acme/widgets", "ready", spec); err != nil {
			t.Fatalf("EnsureLabel = %v, want nil", err)
		}
	})

	t.Run("errors pass through", func(t *testing.T) {
		for _, method := range []string{"LabelExists", "CreateLabel"} {
			fc := forge.NewFakeClient()
			fc.Errors = map[string]error{method: forge.ErrForbidden}
			err := NewForgeClient(fc).EnsureLabel(ctx, "acme/widgets", "ready", spec)
			if !errors.Is(err, forge.ErrForbidden) {
				t.Fatalf("%s error: EnsureLabel = %v, want ErrForbidden", method, err)
			}
		}
		if err := NewForgeClient(forge.NewFakeClient()).EnsureLabel(ctx, "no-slash", "ready", spec); err == nil {
			t.Fatal("EnsureLabel must reject a malformed project")
		}
	})
}

func TestJiraClient_LabelCatalog(t *testing.T) {
	jc, fj, err := NewFakeJiraClientWithFake("https://acme.atlassian.net")
	if err != nil {
		t.Fatal(err)
	}
	fj.Issues = map[string]*jira.Issue{"PROJ-5": {Key: "PROJ-5", Fields: jira.IssueFields{Labels: []string{"used"}}}}
	fj.CatalogLabels = []string{"suggested"}
	ctx := context.Background()

	for label, want := range map[string]bool{"used": true, "suggested": true, "Used": false, "missing": false} {
		got, err := jc.LabelExists(ctx, "PROJ", label)
		if err != nil || got != want {
			t.Fatalf("LabelExists(%q) = %v, %v; want %v", label, got, err, want)
		}
	}

	if err := jc.EnsureLabel(ctx, "PROJ", "missing", LabelSpec{Color: "0e8a16"}); err != nil {
		t.Fatalf("EnsureLabel = %v; Jira labels need no definition", err)
	}
	if fj.LabelWrites != 0 {
		t.Fatalf("EnsureLabel must not write to Jira, got %d writes", fj.LabelWrites)
	}

	fj.CatalogError = forge.ErrForbidden
	if _, err := jc.LabelExists(ctx, "PROJ", "used"); !errors.Is(err, forge.ErrForbidden) {
		t.Fatalf("LabelExists = %v, want the catalog error", err)
	}
}
