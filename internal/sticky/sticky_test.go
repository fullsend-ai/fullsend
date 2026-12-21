package sticky

import (
	"context"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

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

func TestTruncateBody_UnderLimit(t *testing.T) {
	body := "short body"
	assert.Equal(t, body, TruncateBody(body, DefaultMaxSize))
}

func TestTruncateBody_OverLimit(t *testing.T) {
	body := strings.Repeat("a", DefaultMaxSize+1000)
	result := TruncateBody(body, DefaultMaxSize)
	assert.LessOrEqual(t, len(result), DefaultMaxSize+100)
	assert.Contains(t, result, "truncated")
}

func TestTruncateBody_RuneSafe(t *testing.T) {
	// Build a string with multi-byte UTF-8 characters that would be split
	// at a naive byte boundary.
	prefix := strings.Repeat("a", 100)
	multibyte := strings.Repeat("é", 50) // é is 2 bytes in UTF-8
	body := prefix + multibyte + strings.Repeat("b", DefaultMaxSize)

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

func TestPost_TruncatesOversizedBodyBeforeCreate(t *testing.T) {
	// Every run creates a new comment now (#9334), and the create path
	// has no history trimming, so a single result over the size limit
	// must be truncated before it is created instead of failing the post
	// at the forge's own limit.
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	printer := ui.New(io.Discard)

	cfg := Config{Marker: "<!-- test -->", MaxSize: 500}
	commentURL, err := Post(context.Background(), client, "o", "r", 1, strings.Repeat("a", 800), cfg, printer)
	require.NoError(t, err)
	assert.Contains(t, commentURL, "issuecomment-")

	comments := client.IssueComments["o/r/1"]
	require.Len(t, comments, 1)
	assert.LessOrEqual(t, len(comments[0].Body), 500, "the created body must fit the configured size")
	assert.Contains(t, comments[0].Body, "<!-- test -->")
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
