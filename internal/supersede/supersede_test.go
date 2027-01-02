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
// would never fold it; markerStartsLine matches the marker behind the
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

// A run-scoped result marker (#10277) folds its whole family, not just
// its exact string: the comments it supersedes were posted by earlier
// runs of the same bot under their own run IDs, or by older CLIs under
// the plain marker. A marker whose colon-less name merely shares the
// stem — the risk assessment, or a longer review name — is a different
// family and stays visible.
func TestMinimize_RunScopedMarkerFoldsWholeFamily(t *testing.T) {
	client := forge.NewFakeClient()
	scoped := "<!-- fullsend:review-agent:run-42 -->"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, NodeID: "IC_100", Body: "<!-- fullsend:review-agent -->\nLegacy plain result.", Author: "bot"},
			{ID: 101, NodeID: "IC_101", Body: "<!-- fullsend:review-agent:run-4056 -->\nAn earlier concurrent run's result.", Author: "bot"},
			{ID: 102, NodeID: "IC_102", Body: scoped + "\nSame scoped form.", Author: "bot"},
			{ID: 103, NodeID: "IC_103", Body: "<!-- fullsend:review-agent-extras -->\nA different, longer review name.", Author: "bot"},
			{ID: 104, NodeID: "IC_104", Body: "<!-- fullsend:risk-assessment -->\nOther agent result.", Author: "bot"},
			{ID: 105, NodeID: "IC_105", Body: "<!-- fullsend:agent-status:run-9 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Review · ✅ Success\n\n<!-- fullsend:review-agent:run-77 -->\nMerged result of another finished run.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 106, NodeID: "IC_106", Author: "bot"}

	Minimize(context.Background(), client, "o", "r", 1, scoped, &newest, ui.New(io.Discard))
	assert.Equal(t, []string{"IC_100", "IC_101", "IC_102", "IC_105"}, minimizedNodeIDs(client))
}

// The plain-marker leg of the family fold (#9335): the review door now
// passes the plain review marker, whose fold matches the whole marker
// family — so an earlier comment an older CLI posted scoped is minimized
// beside the plain ones.
func TestMinimize_PlainMarkerFoldsScopedFamily(t *testing.T) {
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 200, NodeID: "IC_200", Body: "<!-- fullsend:review-agent:run-4056 -->\nAn earlier concurrent run's scoped result.", Author: "bot"},
			{ID: 201, NodeID: "IC_201", Body: "<!-- fullsend:review-agent -->\nA legacy plain result.", Author: "bot"},
		},
	}
	newest := forge.IssueComment{ID: 202, NodeID: "IC_202", Author: "bot"}

	Minimize(context.Background(), client, "o", "r", 1, "<!-- fullsend:review-agent -->", &newest, ui.New(io.Discard))
	assert.Equal(t, []string{"IC_200", "IC_201"}, minimizedNodeIDs(client),
		"a plain marker folds the scoped family exactly as a scoped one does")
}

// unscopedMarker never splits a colon-less name like the risk assessment
// or the opener's own colon, and the plain marker itself stays whole
// (#10277).
func TestUnscopedMarker(t *testing.T) {
	cases := []struct {
		marker     string
		wantBase   string
		wantScoped bool
	}{
		{"<!-- fullsend:review-agent:run-42 -->", "<!-- fullsend:review-agent -->", true},
		{"<!-- fullsend:review-agent -->", "<!-- fullsend:review-agent -->", false},
		{"<!-- fullsend:risk-assessment -->", "<!-- fullsend:risk-assessment -->", false},
		{"<!-- fullsend:review-agent:weird scope -->", "<!-- fullsend:review-agent:weird scope -->", false},
		{"<!-- fullsend:review-agent: -->", "<!-- fullsend:review-agent: -->", false},
		{"some other marker", "some other marker", false},
	}
	for _, tc := range cases {
		base, scoped := unscopedMarker(tc.marker)
		assert.Equal(t, tc.wantBase, base, "marker %q", tc.marker)
		assert.Equal(t, tc.wantScoped, scoped, "marker %q", tc.marker)
	}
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

// TestMarkerStartsLine pins the line-start heuristic directly (its fold
// behaviour was covered only indirectly through TestMinimize_*): the
// marker matches as the body's first line, on a later line behind a
// leading newline or behind the run's status preamble, and never when
// quoted mid-line, indented, or when the body is empty.
func TestMarkerStartsLine(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"first line", testMarker + "\nResult body.", true},
		{"whole body is the marker", testMarker, true},
		{"line after a leading newline", "\n" + testMarker + "\nResult", true},
		{
			"behind the run status preamble",
			"<!-- fullsend:agent-status:run-1 -->\n<!-- fullsend:status:terminal -->\n🤖 Finished Triage · ✅ Success\n\n" + testMarker + "\nMerged result body.",
			true,
		},
		{"quoted mid-line on the first line", "Intro " + testMarker + " rest of line", false},
		{"quoted mid-line on a later line", "Intro\nmore text " + testMarker + " rest", false},
		{"indented is not a line start", "Intro\n  " + testMarker, false},
		{"a different comment wrapper does not contain it", "<!-- fullsend:test --> other " + testMarker, false},
		{"empty body", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, markerStartsLine(tc.body, testMarker))
		})
	}
}
