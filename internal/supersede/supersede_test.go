package supersede

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const testMarker = "<!-- fullsend:test-result -->"

func minimizedNodeIDs(client *forge.FakeClient) []string {
	var ids []string
	for _, m := range client.MinimizedComments {
		ids = append(ids, m.NodeID)
	}
	return ids
}

func TestMinimize_FoldsOwnEarlierResultsOnly(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nFirst result.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nPlanted by someone else.", Author: "mallory"},
			{ID: 102, NodeID: "IC_102", Body: "<!-- fullsend:other-result -->\nAnother agent's result.", Author: "bot"},
			{ID: 103, NodeID: "IC_103", Body: "Quoting " + testMarker + " mid-body.", Author: "bot"},
			{ID: 104, NodeID: "", Body: testMarker + "\nNo node ID.", Author: "bot"},
			{ID: 105, NodeID: "IC_105", Body: testMarker + "\nSecond result.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 106, NodeID: "IC_106", Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Equal(t, []string{"IC_100", "IC_105"}, minimizedNodeIDs(client))
	for _, m := range client.MinimizedComments {
		assert.Equal(t, "OUTDATED", m.Reason)
	}
	assert.Contains(t, out.String(), "Superseded comments minimized")
}

func TestMinimize_NothingStaleMinimizesNothing(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: "Unrelated.", Author: "bot"}},
	}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}

	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))
	assert.Empty(t, client.MinimizedComments)
}

// A merged result comment (#9335) carries the run's status marker and
// terminal tag before the agent's own marker, so the plain prefix check
// would never fold it; MarkerStartsLine matches the marker behind the
// run's status preamble instead. A marker quoted mid-body — with or
// without the preamble in front — still must not fold.
func TestMinimize_FoldsMergedResultComments(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: "<!-- fullsend:agent-status:run-1 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Triage · ✅ Success\n\n" + testMarker + "\nMerged result body.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: "<!-- fullsend:agent-status:run-2 -->\n🤖 Finished Triage · ✅ Success", Author: "bot"},
			{ID: 102, NodeID: "IC_102", Body: "<!-- fullsend:agent-status:run-3 -->\n🤖 Finished\n\nQuoting " + testMarker + " mid-body.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 103, NodeID: "IC_103", Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Equal(t, []string{"IC_100"}, minimizedNodeIDs(client))
}

func TestMinimize_SkipsCommentsPostedAfterNewest(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nThis run.", Author: "bot"},
			{ID: 102, NodeID: "IC_102", Body: testMarker + "\nA concurrent run posted later.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}

	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))
	assert.Equal(t, []string{"IC_100"}, minimizedNodeIDs(client))
}

func TestMinimize_NewestMissingFromListing(t *testing.T) {
	// A lagging listing that lacks newest still must not fold a comment a
	// concurrent run posted after it.
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 102, NodeID: "IC_102", Body: testMarker + "\nA concurrent run posted later.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}

	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))
	assert.Equal(t, []string{"IC_100"}, minimizedNodeIDs(client))
}

func TestMinimize_UnknownIDMinimizesNothing(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"}},
	}
	newest := forge.IssueComment{NodeID: "IC_101", Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Empty(t, client.MinimizedComments)
	assert.Contains(t, out.String(), "New comment ID unknown")
}

func TestMinimize_UnknownAuthorMinimizesNothing(t *testing.T) {
	for name, newest := range map[string]*forge.IssueComment{
		"nil comment":  nil,
		"empty author": {ID: 101, NodeID: "IC_101"},
	} {
		t.Run(name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.IssueComments = map[string][]forge.IssueComment{
				"o/r/1": {{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: ""}},
			}
			var out bytes.Buffer
			Minimize(context.Background(), client, "o", "r", 1, testMarker, newest, ui.New(&out))
			assert.Empty(t, client.MinimizedComments)
			assert.Contains(t, out.String(), "Posting identity unknown")
		})
	}
}

func TestMinimize_EmptyMarkerMinimizesNothing(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: "Older.", Author: "bot"}},
	}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}
	Minimize(context.Background(), client, "o", "r", 1, " ", &newest, ui.New(io.Discard))
	assert.Empty(t, client.MinimizedComments)
}

func TestMinimize_ListFailureIsBestEffort(t *testing.T) {
	client := forge.NewFakeClient()
	client.Errors = map[string]error{"ListIssueComments": errors.New("boom")}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Empty(t, client.MinimizedComments)
	assert.Contains(t, out.String(), "Could not list comments")
}

func TestMinimize_NotSupportedStopsAfterFirstAttempt(t *testing.T) {
	client := &countingMinimizeClient{FakeClient: forge.NewFakeClient(), err: forge.ErrNotSupported}
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nOld.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 102, NodeID: "IC_102", Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Equal(t, 1, client.calls, "an unsupported forge is not asked again for each comment")
	assert.Contains(t, out.String(), "Minimize not supported")
}

func TestMinimize_MinimizeFailureContinues(t *testing.T) {
	client := &countingMinimizeClient{FakeClient: forge.NewFakeClient(), err: fmt.Errorf("rate limited")}
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nOld.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 102, NodeID: "IC_102", Author: "bot"}

	var out bytes.Buffer
	Minimize(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Equal(t, 2, client.calls, "one failed minimize does not stop the rest")
	assert.Contains(t, out.String(), "Could not minimize comment 100")
}

// countingMinimizeClient fails every MinimizeComment with err and counts
// the calls.
type countingMinimizeClient struct {
	*forge.FakeClient
	err   error
	calls int
}

func (c *countingMinimizeClient) MinimizeComment(context.Context, string, string) error {
	c.calls++
	return c.err
}
