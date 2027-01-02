package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// pipelinePlaylist mirrors the playback scenario in
// e2e/behaviour/features/runtime/playback.feature: triage, code, review
// (requests changes), fix, review (approves).
var pipelinePlaylist = []struct{ name, action string }{
	{"triage/bug", "sufficient"},
	{"code/bug-fix", "code"},
	{"review/request-changes", "request-changes"},
	{"fix/success", "fix"},
	{"review/approve", "approve"},
}

// setupPipelineDir writes a playlist of pipelinePlaylist's entries, each
// with a result.json whose "action" identifies it, plus a tracking-comment
// locator pointing at comment 1.
func setupPipelineDir(t *testing.T) string {
	t.Helper()
	fullsendDir := t.TempDir()
	var playlist strings.Builder
	playlist.WriteString("current: 1\nresults:\n")
	for _, e := range pipelinePlaylist {
		entryDir := filepath.Join(fullsendDir, "results", e.name)
		require.NoError(t, os.MkdirAll(entryDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(entryDir, resultFileName), fmt.Appendf(nil, `{"action":%q}`, e.action), 0o644))
		fmt.Fprintf(&playlist, "  - %s\n", e.name)
	}
	require.NoError(t, os.WriteFile(filepath.Join(fullsendDir, playlistRelPath), []byte(playlist.String()), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(fullsendDir, playbackCommentFile), []byte("gh\n/repos/org/repo/issues/comments/1"), 0o644))
	return fullsendDir
}

// pipelineRuntime returns a runtime whose uploads of agent-result.json are
// decoded and passed to onResult as the served "action".
func pipelineRuntime(t *testing.T, onResult func(action string)) DummyPlaybackRuntime {
	t.Helper()
	return DummyPlaybackRuntime{
		ExecFn: func(_ string, _ string, _ time.Duration) (string, string, int, error) {
			return "", "", 0, nil
		},
		UploadFn: func(_, localPath, remoteDest string) error {
			if filepath.Base(remoteDest) != "agent-result.json" {
				return nil
			}
			data, err := os.ReadFile(localPath)
			if err != nil {
				return err
			}
			var result struct {
				Action string `json:"action"`
			}
			if err := json.Unmarshal(data, &result); err != nil {
				return err
			}
			onResult(result.Action)
			return nil
		},
		GitCommitFn: func(_ string, _ *Playlist) error { return nil },
	}
}

func clearPlaybackEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_REPOSITORY", "")
	t.Setenv("CI_PROJECT_PATH", "")
	t.Setenv("PR_HEAD_SHA", "")
	t.Setenv("STATUS_NUMBER", "")
	t.Setenv("PRIOR_REVIEW_FILE", "")
}

func trackingBody(t *testing.T, fc *forge.FakeClient) string {
	t.Helper()
	c, err := fc.GetIssueComment(context.Background(), "org", "repo", 1)
	require.NoError(t, err)
	return c.Body
}

// TestDummyPlaybackRuntime_ExtraReviewDoesNotConsumeLaterEntry reproduces
// #10787: an extra review run on the pre-fix head, arriving after the fix
// agent took its entry, must not use up the entry meant for the review
// that runs after the fix.
func TestDummyPlaybackRuntime_ExtraReviewDoesNotConsumeLaterEntry(t *testing.T) {
	clearPlaybackEnv(t)
	fullsendDir := setupPipelineDir(t)
	fc := forge.NewFakeClient()
	fc.IssueComments = map[string][]forge.IssueComment{"org/repo/0": {{ID: 1, Body: "playback-current: 1"}}}

	var served string
	rt := pipelineRuntime(t, func(action string) { served = action })

	run := func(agent, headSHA string) string {
		t.Helper()
		served = ""
		t.Setenv("PR_HEAD_SHA", headSHA)
		exit, err := rt.Run(context.Background(), RunParams{
			SandboxName:   "sandbox",
			AgentBaseName: agent,
			FullsendDir:   fullsendDir,
			RepoDir:       t.TempDir(),
			ForgeClient:   fc,
		}, ui.New(io.Discard), time.Now(), nil)
		require.NoError(t, err, "%s run on %q", agent, headSHA)
		require.Equal(t, 0, exit)
		return served
	}

	assert.Equal(t, "sufficient", run("triage", ""))
	assert.Equal(t, "code", run("code", ""))
	assert.Equal(t, "request-changes", run("review", "aaa111"))
	assert.Equal(t, "fix", run("fix", "aaa111"))

	before := trackingBody(t, fc)
	updates := len(fc.UpdatedComments)
	assert.Equal(t, "request-changes", run("review", "aaa111"), "the extra review repeats the first review's result")
	assert.Equal(t, before, trackingBody(t, fc), "the extra review must not move the position")
	assert.Len(t, fc.UpdatedComments, updates, "the extra review must not write the tracking comment")

	assert.Equal(t, "approve", run("review", "bbb222"), "the review after the fix gets the approving result")
	assert.Equal(t,
		"playback-current: 6\n"+
			"playback-served: review@aaa111 3\n"+
			"playback-served: fix@aaa111 4\n"+
			"playback-served: review@bbb222 5",
		trackingBody(t, fc))
}

// TestDummyPlaybackRuntime_RerunAfterCancelReplaysEntry covers a review
// that is cancelled after it took its result and then runs again on the
// same head: it gets the same result and the position stays put.
func TestDummyPlaybackRuntime_RerunAfterCancelReplaysEntry(t *testing.T) {
	clearPlaybackEnv(t)
	t.Setenv("PR_HEAD_SHA", "aaa111")
	fullsendDir := setupPipelineDir(t)
	fc := forge.NewFakeClient()
	fc.IssueComments = map[string][]forge.IssueComment{"org/repo/0": {{ID: 1, Body: "playback-current: 3"}}}

	var actions []string
	rt := pipelineRuntime(t, func(action string) { actions = append(actions, action) })
	params := RunParams{SandboxName: "sandbox", AgentBaseName: "review", FullsendDir: fullsendDir, RepoDir: t.TempDir(), ForgeClient: fc}

	// The first run is cancelled after the result is served, so ctx is
	// still live here; the cancellation is modelled by simply running again.
	_, err := rt.Run(context.Background(), params, ui.New(io.Discard), time.Now(), nil)
	require.NoError(t, err)
	_, err = rt.Run(context.Background(), params, ui.New(io.Discard), time.Now(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"request-changes", "request-changes"}, actions)
	require.Len(t, fc.UpdatedComments, 1)
	assert.Equal(t, "playback-current: 4\nplayback-served: review@aaa111 3", trackingBody(t, fc))
}

// TestDummyPlaybackRuntime_OverlappingRunsKeepPositionInStep covers two
// runs of the same review that both read the tracking comment before
// either writes it: both are served the same entry and the position moves
// forward by one, not two.
func TestDummyPlaybackRuntime_OverlappingRunsKeepPositionInStep(t *testing.T) {
	clearPlaybackEnv(t)
	t.Setenv("PR_HEAD_SHA", "aaa111")
	fullsendDir := setupPipelineDir(t)
	fc := forge.NewFakeClient()
	fc.IssueComments = map[string][]forge.IssueComment{"org/repo/0": {{ID: 1, Body: "playback-current: 3"}}}

	var actions []string
	var rt DummyPlaybackRuntime
	params := RunParams{SandboxName: "sandbox", AgentBaseName: "review", FullsendDir: fullsendDir, RepoDir: t.TempDir(), ForgeClient: fc}
	nested := false
	rt = pipelineRuntime(t, func(action string) {
		actions = append(actions, action)
		if nested {
			return
		}
		nested = true
		// The second run starts after the first has read position 3 but
		// before it has written the tracking comment.
		_, err := rt.Run(context.Background(), params, ui.New(io.Discard), time.Now(), nil)
		require.NoError(t, err)
	})

	_, err := rt.Run(context.Background(), params, ui.New(io.Discard), time.Now(), nil)
	require.NoError(t, err)

	assert.Equal(t, []string{"request-changes", "request-changes"}, actions)
	assert.Equal(t, "playback-current: 4\nplayback-served: review@aaa111 3", trackingBody(t, fc))
}

// TestDummyPlaybackRuntime_ReplayInvalidServedPosition fails a replay
// whose recorded position lies outside the playlist, the same way an
// invalid current position does.
func TestDummyPlaybackRuntime_ReplayInvalidServedPosition(t *testing.T) {
	clearPlaybackEnv(t)
	t.Setenv("PR_HEAD_SHA", "aaa111")
	fullsendDir := setupPipelineDir(t)
	fc := forge.NewFakeClient()
	fc.IssueComments = map[string][]forge.IssueComment{"org/repo/0": {{ID: 1, Body: "playback-current: 3\nplayback-served: review@aaa111 9"}}}
	rt := pipelineRuntime(t, func(string) {})

	exit, err := rt.Run(context.Background(), RunParams{
		SandboxName: "sandbox", AgentBaseName: "review", FullsendDir: fullsendDir, RepoDir: t.TempDir(), ForgeClient: fc,
	}, ui.New(io.Discard), time.Now(), nil)
	assert.Equal(t, 1, exit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracking comment returned invalid position: current=9, results=5")
	assert.Empty(t, fc.UpdatedComments)
}

func TestParsePlaybackState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		body   string
		want   playbackState
		wantOK bool
	}{
		{name: "position only", body: "playback-current: 3", want: playbackState{current: 3}, wantOK: true},
		{name: "surrounding whitespace", body: "\n playback-current: 2 \n", want: playbackState{current: 2}, wantOK: true},
		{
			name:   "served entries with CRLF",
			body:   "playback-current: 5\r\nplayback-served: review@abc123 3\r\nplayback-served: fix@abc123 4\r\n",
			want:   playbackState{current: 5, served: []playbackServed{{"review@abc123", 3}, {"fix@abc123", 4}}},
			wantOK: true,
		},
		{
			name: "malformed and unknown lines are skipped",
			body: "playback-current: 5\n" +
				"some note\n" +
				"playback-served: review@abc123\n" +
				"playback-served: review@abc123 x\n" +
				"playback-served: review@abc123 0\n" +
				"playback-served: bad key@abc 2\n" +
				"playback-served: review@abc123 3\n" +
				"playback-served: review@abc123 4",
			want:   playbackState{current: 5, served: []playbackServed{{"review@abc123", 3}}},
			wantOK: true,
		},
		{name: "missing prefix", body: "playback-served: review@abc 1\nplayback-current: 2"},
		{name: "non-numeric", body: "playback-current: abc"},
		{name: "zero", body: "playback-current: 0"},
		{name: "empty", body: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parsePlaybackState(tt.body)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPlaybackStateBodyRoundTrip(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "playback-current: 4", playbackState{current: 4}.body())

	st := playbackState{current: 6, served: []playbackServed{{"review@aaa", 3}, {"review@bbb", 5}}}
	got, ok := parsePlaybackState(st.body())
	require.True(t, ok)
	assert.Equal(t, st, got)

	pos, ok := got.servedPosition("review@bbb")
	assert.True(t, ok)
	assert.Equal(t, 5, pos)
	_, ok = got.servedPosition("fix@aaa")
	assert.False(t, ok)
	_, ok = got.servedPosition("")
	assert.False(t, ok)
}

func TestPlaybackClaimKey(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "review@abc123", playbackClaimKey("review", "abc123"))
	assert.Equal(t, "review@abc123", playbackClaimKey(" review ", " abc123\n"))
	assert.Empty(t, playbackClaimKey("", "abc123"), "no agent name")
	assert.Empty(t, playbackClaimKey("review", ""), "no head SHA")
	assert.Empty(t, playbackClaimKey("re view", "abc123"), "space in agent name")
	assert.Empty(t, playbackClaimKey("review", "abc\n123"), "newline in head SHA")
	assert.Empty(t, playbackClaimKey("review", "abc 3"), "space in head SHA")
}
