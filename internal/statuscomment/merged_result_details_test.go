package statuscomment

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/renderer/html"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// A merged result comment with nothing to report in the run details — no
// commit, no workflow run link, no runtime/model/cost — leaves the
// <details> section out entirely (#9335: "Leave out empty sections").
func TestPostCompletion_MergedResultOmitsEmptyRunDetails(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	fc.AuthenticatedUser = "fullsend-bot[bot]"
	n := New(tracker.NewForgeClient(fc), cfg, "org/repo", 7, "", "", "run-42")
	n.now = fixedTime

	require.NoError(t, n.PostStart(context.Background(), "Triaging issue"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:triage-agent -->\nResult body")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Triaging issue", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body
	assert.Contains(t, body, "Finished Triaging issue")
	assert.Contains(t, body, "Result body")
	assert.NotContains(t, body, "<details", "no run-details section when there is nothing to report")
	assert.NotContains(t, body, "Run details")
}

// Cancellation guidance stays visible in a merged result comment — it is
// reader-facing retry instruction, not run detail, so it sits outside the
// fold.
func TestPostCompletion_MergedResultKeepsCancellationGuidanceVisible(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetCancellationGuidance("If no review is queued or running, comment `/fs-review` to retry.")

	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:review-agent -->\nReview findings")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing this PR", "cancelled"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body
	assert.Contains(t, body, "⚠️ Cancelled")
	assert.Contains(t, body, "Review findings")

	// The guidance must render with the details collapsed: it stands after
	// the closing </details> tag, not inside the fold.
	closeIdx := strings.LastIndex(body, "</details>")
	require.NotEqual(t, -1, closeIdx, "the run-details section must be closed")
	assert.Contains(t, body[closeIdx:], "If no review is queued", "guidance sits outside the fold")
}

// A result body that ends inside an unclosed code fence — e.g. a fenced
// block the posting command truncated on a byte boundary — must not
// swallow the run details and cancellation guidance the merge appends
// after it: the fence is closed first, so the runner-owned sections
// render outside the code block (#9335).
func TestPostCompletion_MergedResultClosesOpenCodeFenceBeforeRunDetails(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetRunInfo(RunInfo{Runtime: "claude", RequestedModel: "sonnet", Effort: "high", CostUSD: 0.5})
	n.SetCancellationGuidance("If no review is queued or running, comment `/fs-review` to retry.")

	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:review-agent -->\n```go\nfunc main() {")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing this PR", "cancelled"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body

	// The result's opening fence is closed before the run-details section.
	// The closer must be the fence delimiter on its own line, immediately
	// followed by a blank line and <details>: assert the exact sequence the
	// fix produces (an unclosed ```go would leave this pattern absent), and
	// that the body carries an even number of fence delimiters — every
	// opening fence the merge emits is closed.
	assert.Contains(t, body, "```\n\n<details>",
		"the open fence must be closed on its own line before the run-details section, got:\n%s", body)
	assert.Equal(t, 0, strings.Count(body, "```")%2,
		"every code fence in the merged body must be closed, got:\n%s", body)
	detailsOpen := strings.Index(body, "<details")
	require.NotEqual(t, -1, detailsOpen, "the run-details section must be present")
	fenceClose := strings.LastIndex(body[:detailsOpen], "```")
	require.NotEqual(t, -1, fenceClose,
		"the code fence must close before the run-details section, got:\n%s", body)
	guidanceIdx := strings.Index(body, "If no review is queued")
	require.NotEqual(t, -1, guidanceIdx)
	assert.Greater(t, guidanceIdx, fenceClose, "cancellation guidance renders outside the code fence")
}

// A result body whose last open fence sits inside a list item — e.g. a
// truncated fenced block in a '- finding:' entry — must not swallow the
// run details (#9335). Per CommonMark the dedented 'func h() {' line
// already ended the list item and its fence (fenced code has no lazy
// continuation), so no closer is appended — an indent-matched closer
// here would open a new top-level fence that swallows these sections
// instead. The outcome is asserted on the rendered structure (goldmark,
// the CommonMark parser the Jira merge path uses), not substring
// shapes: in the merged body's HTML the <details> fold appears as raw
// HTML, never escaped inside a <pre><code> block.
func TestPostCompletion_MergedResultClosesListIndentedFenceWithIndent(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetRunInfo(RunInfo{Runtime: "claude", RequestedModel: "sonnet", Effort: "high", CostUSD: 0.5})

	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:review-agent -->\n- finding: stale handler\n  ```go\nfunc h() {")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing this PR", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body

	html := renderMarkdownHTML(t, body)
	assert.Contains(t, html, "<details>",
		"the run-details fold must render as raw HTML, got:\n%s", html)
	assert.Contains(t, html, "<summary>Run details</summary>",
		"the run-details fold must render outside any code block, got:\n%s", html)
	assert.NotContains(t, html, "&lt;details&gt;",
		"the run-details fold must not render inside a code block, got:\n%s", html)
	assert.NotContains(t, html, "&lt;summary&gt;Run details",
		"the run-details summary must not render inside a code block, got:\n%s", html)
}

// A result body whose list-item fence was already ended by a dedented
// line, with a column-0 delimiter further down — where the renderer
// opens a new top-level fence — must be closed for that fence: a flat
// scan takes the column-0 delimiter for the list fence's closer and
// leaves the renderer's fence open, swallowing everything after it
// including the run details (#9335).
func TestPostCompletion_MergedResultClosesTopLevelFenceAfterDedent(t *testing.T) {
	fc := forge.NewFakeClient()
	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n, fc := newTestNotifier(fc, cfg)
	n.SetRunInfo(RunInfo{Runtime: "claude", RequestedModel: "sonnet", Effort: "high", CostUSD: 0.5})

	require.NoError(t, n.PostStart(context.Background(), "Reviewing this PR"))
	_, err := fc.CreateIssueComment(context.Background(), "org", "repo", 7,
		"<!-- fullsend:review-agent -->\n- finding: stale handler\n  ```go\nfunc h() {\ncode\n```\nafter")
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(context.Background(), "Reviewing this PR", "success"))

	comments := fc.IssueComments["org/repo/7"]
	require.Len(t, comments, 1, "one comment per run")
	body := comments[0].Body

	// The fence the renderer still has open is the column-0 one, so the
	// appended closer sits at column 0, right before the run-details
	// section.
	assert.Contains(t, body, "```\n\n<details>",
		"the top-level fence opened after the dedent must be closed at column 0 before the run-details section, got:\n%s", body)

	html := renderMarkdownHTML(t, body)
	assert.Contains(t, html, "<details>",
		"the run-details fold must render as raw HTML, got:\n%s", html)
	assert.NotContains(t, html, "&lt;details&gt;",
		"the run-details fold must not render inside a code block, got:\n%s", html)
}

// renderMarkdownHTML renders body to HTML with goldmark — the CommonMark
// parser the Jira merge path uses (pinned in go.mod) — so a test can
// assert where a section actually renders: text inside a fenced code
// block comes back HTML-escaped inside <pre><code>, raw HTML blocks
// like the <details> fold come back verbatim (unsafe rendering keeps
// raw HTML instead of the renderer's "<!-- raw HTML omitted -->"
// placeholder).
func renderMarkdownHTML(t *testing.T, body string) string {
	t.Helper()
	var buf bytes.Buffer
	md := goldmark.New(goldmark.WithRendererOptions(html.WithUnsafe()))
	require.NoError(t, md.Convert([]byte(body), &buf))
	return buf.String()
}

// openCodeFence follows CommonMark: up to three spaces of indentation
// beyond the container the fence sits in, three or more backticks or
// tildes, a backtick fence's info string without a backtick, and a
// closing fence of the same character and at least the opening length.
// The table covers the delimiter scan, the list-item indentation the
// merged-result closer needs, and the container rule: a fence inside a
// list item ends at the first non-blank line dedented below the item's
// content column, while the scan continues so a later delimiter that
// opens a top-level fence is still found (#9335). The documented
// shortcuts — blockquote lines and a tab after a list marker — are
// pinned as rejection cases so the non-goals stay asserted as the
// renderer evolves.
func TestOpenCodeFence(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		open   bool
		char   byte
		length int
		indent int
	}{
		{
			name: "closed top-level fence",
			body: "```go\nfunc a() {}\n```\nafter",
			open: false,
		},
		{
			name:   "unclosed top-level go fence",
			body:   "```go\nfunc main() {",
			open:   true,
			char:   '`',
			length: 3,
			indent: 0,
		},
		{
			name:   "top-level fence with leading spaces stays open across dedented content",
			body:   "  ```go\nfunc main() {",
			open:   true,
			char:   '`',
			length: 3,
			indent: 2,
		},
		{
			name:   "longer fence not closed by shorter",
			body:   "````\ncode with ``` inside\n```\nstill open",
			open:   true,
			char:   '`',
			length: 4,
			indent: 0,
		},
		{
			name:   "tilde fence",
			body:   "~~~\ncode",
			open:   true,
			char:   '~',
			length: 3,
			indent: 0,
		},
		{
			name:   "indented fence opener records indentation",
			body:   "- item\n  ```go\n  func b() {",
			open:   true,
			char:   '`',
			length: 3,
			indent: 2,
		},
		{
			name: "dedented line ends the list item's fence",
			body: "- item\n  ```go\nfunc b() {",
			open: false,
		},
		{
			name: "lazy continuation keeps the item alive for a later indented fence",
			body: "- item\nplain text\n  ```go\nfunc b() {",
			open: false,
		},
		{
			name:   "dedented delimiter after a dedented line opens a top-level fence",
			body:   "- finding: x\n  ```go\nfunc h() {\ncode\n```\nafter",
			open:   true,
			char:   '`',
			length: 3,
			indent: 0,
		},
		{
			name: "closer indented beyond the list item closes the fence",
			body: "- item\n  ```go\n  code\n  ```",
			open: false,
		},
		{
			name: "fence opened on the list marker line is closed by the item's closer",
			body: "- ```go\n  x\n  ```",
			open: false,
		},
		{
			name:   "fence opened on the list marker line stays open without a closer",
			body:   "- ```go\n  x",
			open:   true,
			char:   '`',
			length: 3,
			indent: 2,
		},
		{
			name: "four-space indent is not an opener",
			body: "    ```go\nfunc c() {",
			open: false,
		},
		{
			name: "blockquote lines are not tracked as containers",
			body: "> ```go\n> func main() {",
			open: false,
		},
		{
			name: "list marker followed by a tab is not recognized",
			body: "-\t```go\n\tx",
			open: false,
		},
		{
			name: "backtick in info string is not an opener",
			body: "``` `bad\nstill text",
			open: false,
		},
		{
			name: "no fences",
			body: "plain text\nwith lines",
			open: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, open := openCodeFence(tc.body)
			assert.Equal(t, tc.open, open, "open for %q", tc.body)
			if tc.open {
				assert.Equal(t, tc.char, f.char, "char for %q", tc.body)
				assert.Equal(t, tc.length, f.length, "length for %q", tc.body)
				assert.Equal(t, tc.indent, f.indent, "indent for %q", tc.body)
			}
		})
	}
}
