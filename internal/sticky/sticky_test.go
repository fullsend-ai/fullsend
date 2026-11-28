package sticky

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

var testCfg = Config{
	Marker:       "<!-- fullsend:test -->",
	FooterMarker: "<!-- fullsend:test-footer -->",
	KeepHistory:  true,
}

func TestFindMarkedComment(t *testing.T) {
	comments := []forge.IssueComment{
		{ID: 1, Body: "regular comment", Author: "human"},
		{ID: 2, Body: "<!-- fullsend:test -->\nmarked", Author: "bot"},
		{ID: 3, Body: "another comment", Author: "human"},
	}

	found := FindMarkedComment(comments, "<!-- fullsend:test -->", "bot")
	require.NotNil(t, found)
	assert.Equal(t, 2, found.ID)

	notFound := FindMarkedComment(comments, "<!-- fullsend:other -->", "bot")
	assert.Nil(t, notFound)
}

func TestFindMarkedComment_IgnoresSpoofedMarker(t *testing.T) {
	comments := []forge.IssueComment{
		{ID: 1, Body: "<!-- fullsend:test -->\nspoofed by attacker", Author: "attacker"},
		{ID: 2, Body: "<!-- fullsend:test -->\nreal bot comment", Author: "bot"},
	}

	found := FindMarkedComment(comments, "<!-- fullsend:test -->", "bot")
	require.NotNil(t, found)
	assert.Equal(t, 2, found.ID, "should skip spoofed comment from attacker")
}

func TestFindMarkedComment_EmptyBotUser(t *testing.T) {
	comments := []forge.IssueComment{
		{ID: 1, Body: "<!-- fullsend:test -->\nmarked", Author: "anyone"},
	}

	found := FindMarkedComment(comments, "<!-- fullsend:test -->", "")
	assert.Nil(t, found, "an unresolved (empty) botUser must match nothing, not any author")
}

func TestFindMarkedComment_Empty(t *testing.T) {
	found := FindMarkedComment(nil, "<!-- test -->", "bot")
	assert.Nil(t, found)
}

func TestBuildUpdatedBody_CollapsesOldContent(t *testing.T) {
	oldBody := "<!-- fullsend:test -->\nOld findings."
	newBody := "<!-- fullsend:test -->\nNew findings."

	result := BuildUpdatedBody(oldBody, newBody, testCfg)

	assert.Contains(t, result, "New findings.")
	assert.Contains(t, result, "<details>")
	assert.Contains(t, result, "<summary>Previous run</summary>")
	assert.Contains(t, result, "Old findings.")
}

func TestBuildUpdatedBody_FlatHistory(t *testing.T) {
	cfg := Config{Marker: "<!-- m -->", KeepHistory: true}

	// Run 1 → Run 2
	body1 := "<!-- m -->\nRun 1 content."
	body2 := "<!-- m -->\nRun 2 content."
	result2 := BuildUpdatedBody(body1, body2, cfg)

	// Run 2 → Run 3
	body3 := "<!-- m -->\nRun 3 content."
	result3 := BuildUpdatedBody(result2, body3, cfg)

	// Run 3 → Run 4
	body4 := "<!-- m -->\nRun 4 content."
	result4 := BuildUpdatedBody(result3, body4, cfg)

	// Run 4 → Run 5
	body5 := "<!-- m -->\nRun 5 content."
	result5 := BuildUpdatedBody(result4, body5, cfg)

	// 4 re-runs should produce 4 <details> blocks, all flat (not nested).
	assert.Equal(t, 4, strings.Count(result5, "<details>"))
	assert.Equal(t, 4, strings.Count(result5, "</details>"))

	// All run contents should be present.
	assert.Contains(t, result5, "Run 5 content.")
	assert.Contains(t, result5, "Run 4 content.")
	assert.Contains(t, result5, "Run 3 content.")
	assert.Contains(t, result5, "Run 2 content.")
	assert.Contains(t, result5, "Run 1 content.")

	// No nested details — each </details> should not be inside another <details>.
	// A simple proxy: no line should contain both </details> and <details>.
	for _, line := range strings.Split(result5, "\n") {
		if strings.Contains(line, "</details>") {
			assert.NotContains(t, line, "<details>")
		}
	}
}

func TestBuildUpdatedBody_NestedDetailsInContent(t *testing.T) {
	cfg := Config{Marker: "<!-- m -->", KeepHistory: true}

	// Run 1 content contains a <details> block (common in GitHub review output).
	body1 := "<!-- m -->\nReview findings:\n<details>\n<summary>Expanded diff</summary>\nsome diff content\n</details>\nEnd of review."
	body2 := "<!-- m -->\nRun 2 content."
	result2 := BuildUpdatedBody(body1, body2, cfg)

	// Run 2 → Run 3 to verify content survives multiple collapses.
	body3 := "<!-- m -->\nRun 3 content."
	result3 := BuildUpdatedBody(result2, body3, cfg)

	// All content should be preserved.
	assert.Contains(t, result3, "Run 3 content.")
	assert.Contains(t, result3, "Run 2 content.")
	assert.Contains(t, result3, "some diff content")
	assert.Contains(t, result3, "End of review.")
}

func TestBuildUpdatedBody_FooterStripping(t *testing.T) {
	oldBody := "<!-- fullsend:test -->\nOld review.\n\n<!-- fullsend:test-footer -->\n_some footer info_"
	newBody := "<!-- fullsend:test -->\nNew review."

	result := BuildUpdatedBody(oldBody, newBody, testCfg)

	assert.Contains(t, result, "New review.")
	assert.Contains(t, result, "Old review.")
	assert.Contains(t, result, "<!-- fullsend:test-footer -->")
	assert.Contains(t, result, "_some footer info_")

	// Footer should not be inside a <details> block.
	footerIdx := strings.Index(result, "<!-- fullsend:test-footer -->")
	lastDetailsClose := strings.LastIndex(result, "</details>")
	if lastDetailsClose >= 0 {
		assert.Greater(t, footerIdx, lastDetailsClose, "footer should come after all <details> blocks")
	}
}

func TestBuildUpdatedBody_NoFooterMarker(t *testing.T) {
	cfg := Config{Marker: "<!-- m -->", KeepHistory: true}
	oldBody := "<!-- m -->\nOld content."
	newBody := "<!-- m -->\nNew content."

	result := BuildUpdatedBody(oldBody, newBody, cfg)

	assert.Contains(t, result, "New content.")
	assert.Contains(t, result, "Old content.")
}

func TestBuildUpdatedBody_NoHistory(t *testing.T) {
	cfg := Config{
		Marker:      "<!-- test -->",
		KeepHistory: false,
	}
	oldBody := "<!-- test -->\nold content"
	newBody := "<!-- test -->\nnew content"

	got := BuildUpdatedBody(oldBody, newBody, cfg)

	if strings.Contains(got, "<details>") {
		t.Error("expected no history block when KeepHistory is false")
	}
	if !strings.Contains(got, "new content") {
		t.Error("expected new content in result")
	}
	if strings.Contains(got, "old content") {
		t.Error("expected old content to be discarded when KeepHistory is false")
	}
}

func TestBuildUpdatedBody_NoHistory_PreservesFooter(t *testing.T) {
	cfg := Config{
		Marker:       "<!-- fullsend:test -->",
		FooterMarker: "<!-- fullsend:test-footer -->",
		KeepHistory:  false,
	}
	oldBody := "<!-- fullsend:test -->\nOld review.\n\n<!-- fullsend:test-footer -->\n_some footer info_"
	newBody := "<!-- fullsend:test -->\nNew review."

	got := BuildUpdatedBody(oldBody, newBody, cfg)

	assert.Contains(t, got, "New review.")
	assert.NotContains(t, got, "Old review.")
	assert.NotContains(t, got, "<details>")
	assert.Contains(t, got, "<!-- fullsend:test-footer -->")
	assert.Contains(t, got, "_some footer info_")
}

func TestBuildUpdatedBody_NoHistory_MultipleRuns(t *testing.T) {
	cfg := Config{Marker: "<!-- m -->", KeepHistory: false}

	body1 := "<!-- m -->\nRun 1 content."
	body2 := "<!-- m -->\nRun 2 content."
	result2 := BuildUpdatedBody(body1, body2, cfg)

	// After update, only run 2 should be present.
	assert.Contains(t, result2, "Run 2 content.")
	assert.NotContains(t, result2, "Run 1 content.")
	assert.NotContains(t, result2, "<details>")

	// Run 2 → Run 3
	body3 := "<!-- m -->\nRun 3 content."
	result3 := BuildUpdatedBody(result2, body3, cfg)

	assert.Contains(t, result3, "Run 3 content.")
	assert.NotContains(t, result3, "Run 2 content.")
	assert.NotContains(t, result3, "<details>")
}

func TestTruncateBody_UnderLimit(t *testing.T) {
	body := "short body"
	assert.Equal(t, body, TruncateBody(body, defaultMaxSize))
}

func TestTruncateBody_OverLimit(t *testing.T) {
	body := strings.Repeat("a", defaultMaxSize+1000)
	result := TruncateBody(body, defaultMaxSize)
	assert.LessOrEqual(t, len(result), defaultMaxSize+100)
	assert.Contains(t, result, "truncated")
}

func TestBuildUpdatedBody_DropsOldestHistoryOnOverflow(t *testing.T) {
	cfg := Config{Marker: "<!-- m -->", MaxSize: 500, KeepHistory: true}

	body1 := "<!-- m -->\n" + strings.Repeat("A", 100)
	body2 := "<!-- m -->\n" + strings.Repeat("B", 100)
	result2 := BuildUpdatedBody(body1, body2, cfg)

	body3 := "<!-- m -->\n" + strings.Repeat("C", 100)
	result3 := BuildUpdatedBody(result2, body3, cfg)

	body4 := "<!-- m -->\n" + strings.Repeat("D", 100)
	result4 := BuildUpdatedBody(result3, body4, cfg)

	assert.LessOrEqual(t, len(result4), 500, "combined body should not exceed maxSize")
	assert.Contains(t, result4, strings.Repeat("D", 100), "current content must be preserved")
	assert.NotContains(t, result4, "truncated", "should drop history blocks, not blind-truncate")
}

func TestTruncateBody_RuneSafe(t *testing.T) {
	// Build a string with multi-byte UTF-8 characters that would be split
	// at a naive byte boundary.
	prefix := strings.Repeat("a", 100)
	multibyte := strings.Repeat("é", 50) // é is 2 bytes in UTF-8
	body := prefix + multibyte + strings.Repeat("b", defaultMaxSize)

	result := TruncateBody(body, 200)

	// The result must be valid UTF-8.
	assert.True(t, utf8.ValidString(result), "truncated body should be valid UTF-8")
	assert.Contains(t, result, "truncated")
}

func TestPost_CreateNew(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->"}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "Body.", cfg, printer)
	require.NoError(t, err)
	assert.Contains(t, commentURL, "issuecomment-")

	comments := client.IssueComments["o/r/1"]
	require.Len(t, comments, 1)
	assert.Contains(t, comments[0].Body, "<!-- test -->")
	assert.Contains(t, comments[0].Body, "Body.")
}

func TestPost_CreateNew_TruncatesOversizedBody(t *testing.T) {
	tests := []struct {
		name    string
		maxSize int
		want    int
	}{
		{name: "default limit", want: defaultMaxSize},
		{name: "custom limit", maxSize: 500, want: 500},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.AuthenticatedUser = "bot"
			printer := ui.New(io.Discard)

			cfg := Config{Marker: "<!-- test -->", MaxSize: tt.maxSize}
			body := strings.Repeat("a", tt.want+1000)
			_, err := Post(context.Background(), client, "o", "r", 1, body, cfg, printer)
			require.NoError(t, err)

			comments := client.IssueComments["o/r/1"]
			require.Len(t, comments, 1)
			assert.Equal(t, tt.want, len(comments[0].Body))
			assert.Contains(t, comments[0].Body, strings.Repeat("a", 400))
			assert.True(t, strings.HasPrefix(comments[0].Body, "<!-- test -->\n"))
			assert.Contains(t, comments[0].Body, "truncated")
		})
	}
}

func TestPost_UpdateExisting(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, HTMLURL: "https://github.com/o/r/issues/1#issuecomment-100", Body: "<!-- test -->\nOld.", Author: "bot"}},
	}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", KeepHistory: true}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/o/r/issues/1#issuecomment-100", commentURL)

	require.Len(t, client.UpdatedComments, 1)
	assert.Equal(t, 100, client.UpdatedComments[0].CommentID)
	assert.Contains(t, client.UpdatedComments[0].Body, "New.")
	assert.Contains(t, client.UpdatedComments[0].Body, "<details>")
	assert.Contains(t, client.UpdatedComments[0].Body, "Old.")
}

func TestPost_DryRun(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", DryRun: true}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "Body.", cfg, printer)
	require.NoError(t, err)
	assert.Empty(t, commentURL)

	assert.Empty(t, client.IssueComments)
	assert.Empty(t, client.UpdatedComments)
}

func TestPost_DryRun_TruncatesOversizedBody(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	var buf bytes.Buffer
	printer := ui.New(&buf)

	cfg := Config{Marker: "<!-- test -->", DryRun: true}
	body := strings.Repeat("a", defaultMaxSize+1000)
	commentURL, err := Post(context.Background(), client, "o", "r", 1, body, cfg, printer)
	require.NoError(t, err)
	assert.Empty(t, commentURL)

	assert.Contains(t, buf.String(), "Body length: "+strconv.Itoa(defaultMaxSize))
	assert.Empty(t, client.IssueComments)
	assert.Empty(t, client.UpdatedComments)
}

func TestPost_EmptyBody(t *testing.T) {
	client := forge.NewFakeClient()
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->"}
	_, err := Post(context.Background(), client, "o", "r", 1, "", cfg, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty")
}

func TestPost_WhitespaceBody(t *testing.T) {
	client := forge.NewFakeClient()
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->"}
	_, err := Post(context.Background(), client, "o", "r", 1, "  \n\t  ", cfg, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty")
}

func TestPost_EmptyMarker(t *testing.T) {
	client := forge.NewFakeClient()
	printer := ui.New(io.Discard)

	cfg := Config{Marker: ""}
	_, err := Post(context.Background(), client, "o", "r", 1, "Body.", cfg, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "marker")
}

func TestPost_UpdateExisting_EmptyHTMLURL(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, Body: "<!-- test -->\nOld.", Author: "bot"}},
	}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", KeepHistory: true}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.NoError(t, err)
	assert.Empty(t, commentURL, "should return empty URL when existing comment has no HTMLURL")

	require.Len(t, client.UpdatedComments, 1)
	assert.Contains(t, client.UpdatedComments[0].Body, "New.")
}

func TestPost_DryRunExisting(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, Body: "<!-- test -->\nOld.", Author: "bot"}},
	}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", DryRun: true}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.NoError(t, err)
	assert.Empty(t, commentURL)

	assert.Empty(t, client.UpdatedComments)
}

// fastBotUserLookup shortens the identity-lookup retry backoff for a test.
func fastBotUserLookup(t *testing.T) {
	t.Helper()
	saved := botUserLookupBackoff
	botUserLookupBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { botUserLookupBackoff = saved })
}

// flakyAuthClient fails GetAuthenticatedUser failures times, then defers to
// the wrapped forge.Client.
type flakyAuthClient struct {
	forge.Client
	failures int
	calls    int
}

func (c *flakyAuthClient) GetAuthenticatedUser(ctx context.Context) (string, error) {
	c.calls++
	if c.calls <= c.failures {
		return "", errors.New("502 Bad Gateway")
	}
	return c.Client.GetAuthenticatedUser(ctx)
}

func TestPost_PersistentIdentityFailure_ErrorsAndPostsNothing(t *testing.T) {
	fastBotUserLookup(t)
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	fc.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, Body: "<!-- test -->\nOld.", Author: "bot"}},
	}
	client := &flakyAuthClient{Client: fc, failures: 1000}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", KeepHistory: true}
	_, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot verify which identity")
	assert.Contains(t, err.Error(), "502 Bad Gateway", "the error must name the cause")
	assert.Equal(t, len(botUserLookupBackoff)+1, client.calls)

	assert.Empty(t, fc.UpdatedComments, "no comment may be edited")
	require.Len(t, fc.IssueComments["o/r/1"], 1, "no comment may be created")
}

func TestPost_TransientIdentityFailure_RetriesThenEdits(t *testing.T) {
	fastBotUserLookup(t)
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	fc.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, Body: "<!-- test -->\nOld.", Author: "bot"}},
	}
	client := &flakyAuthClient{Client: fc, failures: len(botUserLookupBackoff)}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", KeepHistory: true}
	_, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.NoError(t, err)
	assert.Equal(t, len(botUserLookupBackoff)+1, client.calls, "every retry is used before success")

	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, 100, fc.UpdatedComments[0].CommentID)
	assert.Contains(t, fc.UpdatedComments[0].Body, "New.")
}

func TestPost_IgnoresPlantedMarker_EditsOnlyOwnComment(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {
			{ID: 100, Body: "<!-- test -->\nplanted by attacker", Author: "attacker"},
			{ID: 101, Body: "<!-- test -->\nOld.", Author: "bot"},
		},
	}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", KeepHistory: true}
	_, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.NoError(t, err)

	require.Len(t, client.UpdatedComments, 1)
	assert.Equal(t, 101, client.UpdatedComments[0].CommentID, "only the bot's own comment may be edited")

	comments := client.IssueComments["o/r/1"]
	assert.NotContains(t, comments[0].Body, "New.", "the planted comment must be left untouched")
}

func TestPost_OnlyPlantedMarker_CreatesNewCommentWithoutTouchingPlanted(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, Body: "<!-- test -->\nplanted by attacker", Author: "attacker"}},
	}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->"}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.NoError(t, err)
	assert.Contains(t, commentURL, "issuecomment-")

	comments := client.IssueComments["o/r/1"]
	require.Len(t, comments, 2, "a new comment is created; the planted one is left in place")
	assert.NotContains(t, comments[0].Body, "New.", "the planted comment must be untouched")
	assert.Contains(t, comments[1].Body, "New.")
	assert.Empty(t, client.UpdatedComments)
}

func TestPost_DryRun_UnresolvedIdentity_Errors(t *testing.T) {
	fastBotUserLookup(t)
	client := forge.NewFakeClient()
	client.IssueComments = map[string][]forge.IssueComment{
		"o/r/1": {{ID: 100, Body: "<!-- test -->\nOld.", Author: "bot"}},
	}
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", DryRun: true}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, "New.", cfg, printer)
	require.Error(t, err, "dry run must not imply an edit would occur when identity is unresolved")
	assert.Contains(t, err.Error(), "cannot verify which identity")
	assert.Empty(t, commentURL)
	assert.Empty(t, client.UpdatedComments)
}
