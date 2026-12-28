package tracker

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

var _ SupersededMinimizer = (*ForgeClient)(nil)

const minimizeTestMarker = "<!-- fullsend:triage-agent -->"

func minimizedIDs(fc *forge.FakeClient) []string {
	var ids []string
	for _, m := range fc.MinimizedComments {
		ids = append(ids, m.NodeID)
	}
	return ids
}

func TestForgeClient_MinimizeSuperseded_FoldsOwnEarlierComments(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	fc.IssueComments = map[string][]forge.IssueComment{
		"acme/widgets/1": {
			{ID: 100, NodeID: "IC_100", Body: minimizeTestMarker + "\nFirst.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: minimizeTestMarker + "\nPlanted.", Author: "mallory"},
		},
	}
	tc := NewForgeClient(fc)
	ctx := context.Background()

	created, err := tc.CreateComment(ctx, "acme/widgets", 1, Body(minimizeTestMarker+"\nSecond."))
	if err != nil {
		t.Fatalf("CreateComment: %v", err)
	}
	tc.MinimizeSuperseded(ctx, "acme/widgets", 1, minimizeTestMarker, created, ui.New(io.Discard))

	if got, want := minimizedIDs(fc), []string{"IC_100"}; !slices.Equal(got, want) {
		t.Errorf("minimized = %v, want %v", got, want)
	}
	if fc.MinimizedComments[0].Reason != "OUTDATED" {
		t.Errorf("reason = %q, want OUTDATED", fc.MinimizedComments[0].Reason)
	}
}

func TestForgeClient_MinimizeSuperseded_UnusableNewestMinimizesNothing(t *testing.T) {
	for name, newest := range map[string]*Comment{
		"nil comment":    nil,
		"non-numeric ID": {ID: "abc", Author: "bot"},
	} {
		t.Run(name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.IssueComments = map[string][]forge.IssueComment{
				"acme/widgets/1": {{ID: 100, NodeID: "IC_100", Body: minimizeTestMarker + "\nFirst.", Author: "bot"}},
			}
			NewForgeClient(fc).MinimizeSuperseded(context.Background(), "acme/widgets", 1, minimizeTestMarker, newest, ui.New(io.Discard))
			if len(fc.MinimizedComments) != 0 {
				t.Errorf("minimized = %v, want none", minimizedIDs(fc))
			}
		})
	}
}

func TestForgeClient_MinimizeSuperseded_InvalidProjectIsBestEffort(t *testing.T) {
	fc := forge.NewFakeClient()
	var out bytes.Buffer
	NewForgeClient(fc).MinimizeSuperseded(context.Background(), "no-slash", 1, minimizeTestMarker,
		&Comment{ID: "101", Author: "bot"}, ui.New(&out))
	if len(fc.MinimizedComments) != 0 {
		t.Errorf("minimized = %v, want none", minimizedIDs(fc))
	}
	if !strings.Contains(out.String(), "Could not fold superseded results") {
		t.Errorf("output %q lacks the warning", out.String())
	}
}
