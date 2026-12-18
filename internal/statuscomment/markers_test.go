package statuscomment

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

func TestNeutralizeMarkers(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain text unchanged",
			in:   "Triage result here.",
			want: "Triage result here.",
		},
		{
			name: "status marker escaped",
			in:   "copied <!-- fullsend:agent-status:123 --> text",
			want: "copied &lt;!-- fullsend:agent-status:123 --> text",
		},
		{
			name: "sticky marker escaped",
			in:   "<!-- fullsend:review-agent -->\nbody",
			want: "&lt;!-- fullsend:review-agent -->\nbody",
		},
		{
			name: "mixed case and extra whitespace escaped",
			in:   "<!--FullSend :x--> and <!--\t\n  FULLSEND\t:y -->",
			want: "&lt;!--FullSend :x--> and &lt;!--\t\n  FULLSEND\t:y -->",
		},
		{
			name: "every occurrence escaped",
			in:   "<!-- fullsend:a --><!-- fullsend:b -->",
			want: "&lt;!-- fullsend:a -->&lt;!-- fullsend:b -->",
		},
		{
			name: "already escaped text unchanged",
			in:   "&lt;!-- fullsend:agent-status:123 -->",
			want: "&lt;!-- fullsend:agent-status:123 -->",
		},
		{
			name: "non-fullsend HTML comment unchanged",
			in:   "<!-- sticky:history-start --> <!-- other:marker -->",
			want: "<!-- sticky:history-start --> <!-- other:marker -->",
		},
		{
			name: "fullsend without colon unchanged",
			in:   "<!-- fullsend is great -->",
			want: "<!-- fullsend is great -->",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NeutralizeMarkers(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, NeutralizeMarkers(got), "must be idempotent")
		})
	}
}

func TestNeutralizeMarkersADF(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain text unchanged",
			in:   "Triage result here.",
			want: "Triage result here.",
		},
		{
			name: "literal opener escaped",
			in:   "<!-- fullsend:review-agent -->\nbody",
			want: `\&lt;!-- fullsend:review-agent -->` + "\nbody",
		},
		{
			name: "NeutralizeMarkers output escaped again",
			in:   "copied &lt;!-- fullsend:agent-status:123 --> text",
			want: `copied \&lt;!-- fullsend:agent-status:123 --> text`,
		},
		{
			name: "numeric references escaped",
			in:   "&#60;!-- fullsend:a --> &#x3C;!-- fullsend:b --> &#0060;!-- fullsend:c -->",
			want: `\&lt;!-- fullsend:a --> \&lt;!-- fullsend:b --> \&lt;!-- fullsend:c -->`,
		},
		{
			name: "backslash-escaped opener escaped",
			in:   `\<\!\-\- fullsend:x -->`,
			want: `\&lt;\!\-\- fullsend:x -->`,
		},
		{
			name: "literal backslash before opener kept",
			in:   `\\<!-- fullsend:x --> \\&lt;!-- fullsend:y -->`,
			want: `\\\&lt;!-- fullsend:x --> \\\&lt;!-- fullsend:y -->`,
		},
		{
			name: "mixed case and extra whitespace escaped",
			in:   "<!--FullSend :x--> and &LT;!--\t\n  FULLSEND\t:y -->",
			want: `\&lt;!--FullSend :x--> and \&lt;!--` + "\t\n  FULLSEND\t:y -->",
		},
		{
			name: "already escaped reference unchanged",
			in:   `\&lt;!-- fullsend:agent-status:123 -->`,
			want: `\&lt;!-- fullsend:agent-status:123 -->`,
		},
		{
			name: "non-fullsend HTML comment unchanged",
			in:   "<!-- sticky:history-start --> &lt;!-- other:marker -->",
			want: "<!-- sticky:history-start --> &lt;!-- other:marker -->",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NeutralizeMarkersADF(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, NeutralizeMarkersADF(got), "must be idempotent")
		})
	}
}

// The ADF form must stay inert through the conversions the Jira tracker
// applies: no live opener in the stored ADF text, none in the Markdown
// read back from it, and none after a second write and read.
func TestNeutralizeMarkersADF_SurvivesADFRoundTrip(t *testing.T) {
	inputs := []string{
		"<!-- fullsend:review-agent -->",
		"intro\n\n<!-- fullsend:agent-status:1 -->\n<!-- fullsend:status:terminal -->\n\noutro",
		"&lt;!-- fullsend:triage-agent -->",
		"text &#60;!-- fullsend:a --> and &#x3c;!-- fullsend:b --> inline",
		`\<!-- fullsend:x --> and \\<!-- fullsend:y -->`,
		"`<!-- fullsend:code-span -->`",
		"```\n<!-- fullsend:fenced -->\n```",
		"<div>\n<!-- fullsend:in-html-block -->\n</div>",
		NeutralizeMarkers("<!-- fullsend:already-neutralized -->"),
	}
	for _, in := range inputs {
		t.Run(in, func(t *testing.T) {
			md := NeutralizeMarkersADF(in)
			for round := 1; round <= 2; round++ {
				adf, err := jira.MarkdownToADF(md)
				require.NoError(t, err)
				assert.NotRegexp(t, markerOpenerRe, jira.ADFToPlainText(adf), "round %d: live opener in stored ADF text", round)
				md = jira.ADFToMarkdown(adf)
				assert.NotRegexp(t, markerOpenerRe, md, "round %d: live opener in read-back Markdown", round)
				assert.Equal(t, md, NeutralizeMarkersADF(md), "round %d: read-back Markdown must be a fixed point", round)
			}
		})
	}
}

func TestStatusMarkerPrefix_SharedWithTracker(t *testing.T) {
	assert.Equal(t, tracker.StatusMarkerPrefix, statusMarkerPrefix)
	assert.Equal(t, tracker.StatusMarkerOpener, statusMarkerOpener)
}

func TestBuildMarker_UsesStatusMarkerPrefix(t *testing.T) {
	m, err := buildMarker("run-1")
	require.NoError(t, err)
	assert.Equal(t, "<!-- "+statusMarkerPrefix+"run-1 -->", m)
	assert.Contains(t, m, statusMarkerOpener)
}

// An agent comment carrying escaped status marker text must still count
// as the agent's result, so the completion merges into that comment rather
// than posting a new terminal comment reporting that the agent did not post.
func TestPostCompletion_EscapedStatusMarkerInAgentOutput_CountsAsAgentPost(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))

	agentBody := "<!-- fullsend:triage-agent -->\n" +
		NeutralizeMarkers("quoted: <!-- fullsend:agent-status:999 -->")
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7, agentBody)
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 2, fc.UpdatedComments[0].CommentID, "the agent's comment is the one merged")
	assert.Contains(t, fc.UpdatedComments[0].Body, "quoted: &lt;!-- fullsend:agent-status:999 -->")
	assert.Len(t, fc.IssueComments["org/repo/7"], 1, "one comment per run: the start comment is deleted")
}

// A live status marker from the same bot is still treated as a status
// comment, and it bounds this run's result: a bot result posted after it
// (the other run's result) must not be selected as this run's result. The
// completion finalizes the start comment in place instead — no
// non-terminal marker of this run survives for reconcile-status — and the
// other run's comments are left alone.
func TestPostCompletion_LiveStatusMarkerAfterStart_IsStatusComment(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))

	// Another run of the same bot: its in-flight start comment, then its
	// agent's result — a bot comment after a status comment, exactly the
	// case the scan bound must not cross.
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:agent-status:run-other -->\n🤖 Other · Started 2:35 PM UTC")
	require.NoError(t, err)
	otherResult, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**Other run's result**")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	// This run's start comment is finalized in place: the cut-short scan
	// routes to the update-start branch, so no non-terminal marker of this
	// run is left for reconcile-status to resurrect as interrupted.
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 1, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Triaging issue")
	assert.Contains(t, fc.UpdatedComments[0].Body, "<!-- fullsend:status:terminal -->")

	// The other run's result is neither rewritten nor deleted.
	assert.Empty(t, fc.DeletedComments)
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 3)
	for _, c := range comments {
		if c.ID == otherResult.ID {
			assert.Equal(t, "<!-- fullsend:triage-agent -->\n**Other run's result**", c.Body,
				"the other run's result must stay exactly as posted")
			assert.NotContains(t, c.Body, n.marker, "this run's marker must not be stamped onto the other run's result")
		}
	}
}

// A live status marker quoted in a bot comment's agent text does not
// bound the timeline scan (#9335): only a comment carrying its run
// marker as the body's complete first line is a status comment (see
// bodyIsStatusComment), so this run's result posted behind a
// raw-posted comment that quotes another run's live marker is still
// found and merged, where the unanchored scan stopped at the quote and
// left the result unwritten.
func TestPostCompletion_QuotedLiveStatusMarkerInBotComment_DoesNotBoundScan(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))

	// Another run's result posted raw (no door): its agent text quotes a
	// live status marker mid-body, the exact text the unanchored scan
	// read as a status comment.
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"**Other run's result**\n\nits status comment was <!-- fullsend:agent-status:run-other --> all along")
	require.NoError(t, err)
	result, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\n**This run's result**")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	// This run's result behind the quote is found and merged, not left
	// unwritten by a scan that stopped at the quoted marker.
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, result.ID, fc.UpdatedComments[0].CommentID,
		"this run's own result is the merge target")
	assert.Contains(t, fc.UpdatedComments[0].Body, "Finished Triaging issue")
	assert.Contains(t, fc.UpdatedComments[0].Body, "<!-- fullsend:status:terminal -->")
	assert.Equal(t, []int{1}, fc.DeletedComments, "the merge removes the start comment")
	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 2)
	assert.Equal(t, "**Other run's result**\n\nits status comment was <!-- fullsend:agent-status:run-other --> all along",
		comments[0].Body, "the quoting comment is neither rewritten nor deleted")
}
