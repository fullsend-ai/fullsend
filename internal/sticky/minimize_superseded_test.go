package sticky

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Issue #9957: every run appends its result (#9334), so a result that
// supersedes earlier ones folds them as outdated, the way post-review
// already minimizes the bot's earlier formal reviews.

const testMarker = "<!-- fullsend:test-result -->"

func minimizedNodeIDs(client *forge.FakeClient) []string {
	var ids []string
	for _, m := range client.MinimizedComments {
		ids = append(ids, m.NodeID)
	}
	return ids
}

func TestPostComment_MinimizeSupersededFoldsOwnEarlierResults(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nFirst result.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nPlanted by someone else.", Author: "mallory"},
			{ID: 102, NodeID: "IC_102", Body: "<!-- fullsend:other-result -->\nAnother agent's result.", Author: "bot"},
			{ID: 103, NodeID: "IC_103", Body: "Quoting " + testMarker + " mid-body.", Author: "bot"},
			{ID: 104, NodeID: "IC_104", Body: testMarker + "\nSecond result.", Author: "bot"},
		},
	}

	cfg := Config{Marker: testMarker, MinimizeSuperseded: true}
	_, id, err := PostComment(context.Background(), client, "o", "r", 1, "Third result.", cfg, ui.New(io.Discard))
	require.NoError(t, err)

	assert.Equal(t, []string{"IC_100", "IC_104"}, minimizedNodeIDs(client),
		"only the poster's own earlier comments that start with the marker are folded")
	for _, m := range client.MinimizedComments {
		assert.Equal(t, "OUTDATED", m.Reason)
	}
	comments := client.IssueComments["o/r/1"]
	newest := comments[len(comments)-1]
	assert.Equal(t, id, newest.ID)
	states, err := client.ListCommentMinimizedStates(context.Background(), "o", "r", 1)
	require.NoError(t, err)
	minimized, ok := states[newest.NodeID]
	require.True(t, ok)
	assert.False(t, minimized, "the newest result stays visible")
}

func TestPostComment_WithoutMinimizeSupersededLeavesEarlierResults(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: testMarker + "\nFirst result.", Author: "bot"}},
	}

	_, _, err := PostComment(context.Background(), client, "o", "r", 1, "Notice.", Config{Marker: testMarker}, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Empty(t, client.MinimizedComments, "minimizing is opt-in")
}

func TestPostComment_DryRunMinimizesNothing(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: testMarker + "\nFirst result.", Author: "bot"}},
	}

	cfg := Config{Marker: testMarker, MinimizeSuperseded: true, DryRun: true}
	_, _, err := PostComment(context.Background(), client, "o", "r", 1, "Second result.", cfg, ui.New(io.Discard))
	require.NoError(t, err)
	assert.Empty(t, client.MinimizedComments)
}

func TestMinimizeSuperseded_SkipsCommentsPostedAfterNewest(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nThis run.", Author: "bot"},
			{ID: 102, NodeID: "IC_102", Body: testMarker + "\nA concurrent run posted later.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}

	MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))
	assert.Equal(t, []string{"IC_100"}, minimizedNodeIDs(client))
}

func TestMinimizeSuperseded_NewestMissingFromListing(t *testing.T) {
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

	MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(io.Discard))
	assert.Equal(t, []string{"IC_100"}, minimizedNodeIDs(client))
}

func TestMinimizeSuperseded_UnknownIDMinimizesNothing(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"}},
	}
	newest := forge.IssueComment{NodeID: "IC_101", Author: "bot"}

	var out bytes.Buffer
	MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Empty(t, client.MinimizedComments)
	assert.Contains(t, out.String(), "New comment ID unknown")
}

func TestMinimizeSuperseded_UnknownAuthorMinimizesNothing(t *testing.T) {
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
			MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, newest, ui.New(&out))
			assert.Empty(t, client.MinimizedComments)
			assert.Contains(t, out.String(), "Posting identity unknown")
		})
	}
}

func TestMinimizeSuperseded_EmptyMarkerMinimizesNothing(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, NodeID: "IC_100", Body: "Older.", Author: "bot"}},
	}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}
	MinimizeSuperseded(context.Background(), client, "o", "r", 1, " ", &newest, ui.New(io.Discard))
	assert.Empty(t, client.MinimizedComments)
}

func TestMinimizeSuperseded_ListFailureIsBestEffort(t *testing.T) {
	client := forge.NewFakeClient()
	client.Errors = map[string]error{"ListIssueComments": errors.New("boom")}
	newest := forge.IssueComment{ID: 101, NodeID: "IC_101", Author: "bot"}

	var out bytes.Buffer
	MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Empty(t, client.MinimizedComments)
	assert.Contains(t, out.String(), "Could not list comments")
}

func TestMinimizeSuperseded_NotSupportedStopsAfterFirstAttempt(t *testing.T) {
	client := &countingMinimizeClient{FakeClient: forge.NewFakeClient(), err: forge.ErrNotSupported}
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nOld.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 102, NodeID: "IC_102", Author: "bot"}

	var out bytes.Buffer
	MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
	assert.Equal(t, 1, client.calls, "an unsupported forge is not asked again for each comment")
	assert.Contains(t, out.String(), "Minimize not supported")
}

func TestMinimizeSuperseded_MinimizeFailureContinues(t *testing.T) {
	client := &countingMinimizeClient{FakeClient: forge.NewFakeClient(), err: fmt.Errorf("rate limited")}
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: testMarker + "\nOlder.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: testMarker + "\nOld.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 102, NodeID: "IC_102", Author: "bot"}

	var out bytes.Buffer
	MinimizeSuperseded(context.Background(), client, "o", "r", 1, testMarker, &newest, ui.New(&out))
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
