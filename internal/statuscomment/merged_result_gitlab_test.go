package statuscomment

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// The GitLab leg of the #9335 merge, mirrored from
// TestPostCompletion_JiraMergesStatusAndResultIntoOneComment: the merge
// runs against the production gitlab.LiveClient over a stateful note fake
// (an httptest mux holding the issue's notes in a map), so the test also
// exercises the #10276 direct note endpoints — the run's result-note
// rewrite and start-note delete must address the Notes API directly, with
// no project listing.

// gitlabFakeNoWait makes the GitLab client's retry delays return
// immediately, so an unexpected retry never slows the test down.
func gitlabFakeNoWait(time.Duration) <-chan time.Time {
	ch := make(chan (time.Time), 1)
	ch <- time.Time{}
	return ch
}

// gitlabFakeNote is one note held by the fake GitLab server.
type gitlabFakeNote struct {
	ID        int    `json:"id"`
	Body      string `json:"body"`
	System    bool   `json:"system"`
	CreatedAt string `json:"created_at"`
}

// gitlabNoteFake is a stateful fake of the GitLab Notes API for one
// project and one issue. It serves the note endpoints the merge uses —
// POST (create), GET (list), PUT (update) and DELETE — with the notes
// held in a map, and counts every call so the test can assert which
// endpoints the client actually used. The project-listing endpoint the
// pre-#10276 fallback scan depends on is instrumented to fail the test
// when hit: the direct note endpoints must keep completion off it.
//
// The server attributes every note to the token's user (GitLab decides
// the author from the request, never the payload), so the agent's result
// note — posted through the same fake as the status notes — is authored
// by the bot, exactly as on a real instance.
type gitlabNoteFake struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	notes   map[int]gitlabFakeNote
	nextID  int
	created []string // bodies, in creation order
	updated map[int]string
	deleted map[int]bool

	projectListCalls int
}

// newGitlabNoteFake starts the fake GitLab server for myorg/myrepo issue 7.
func newGitlabNoteFake(t *testing.T) *gitlabNoteFake {
	t.Helper()
	const (
		projPath  = "/api/v4/projects/myorg%2Fmyrepo"
		notesPath = projPath + "/issues/7/notes"
	)
	f := &gitlabNoteFake{
		t:       t,
		notes:   make(map[int]gitlabFakeNote),
		nextID:  100,
		updated: make(map[int]string),
		deleted: make(map[int]bool),
	}

	// The noteable-listing endpoint the ID-only update/delete used to
	// scan before #10276. The direct note endpoints must keep the whole
	// merge off it.
	mux := http.NewServeMux()
	mux.HandleFunc(projPath+"/issues", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.projectListCalls++
		f.mu.Unlock()
		f.t.Errorf("the project listing must not be hit: the #10276 direct note endpoints address the result and start notes without scanning the project (got %s %s)", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "404 the merge must not list the project's issues"})
	})

	// The authenticated user, so reconciliation can resolve the login the
	// client posts as (authenticatedMatches).
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeGitlabJSON(f.t, w, http.StatusOK, map[string]any{"id": 1, "username": "fullsend-bot"})
	})

	// The collection endpoint: GET lists, POST creates.
	mux.HandleFunc(notesPath, func(w http.ResponseWriter, r *http.Request) {
		// Handler-side assertions record failures through the fake's t
		// instead of require: a FailNow inside the handler goroutine ends
		// only the handler, writes no response and leaves the live client
		// retrying a dead endpoint until the package timeout, so the
		// failure surfaces as a hang instead of an assertion.
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "test-token" {
			f.t.Errorf("PRIVATE-TOKEN header = %q, want %q", got, "test-token")
		}
		switch r.Method {
		case http.MethodGet:
			f.mu.Lock()
			notes := make([]gitlabFakeNote, 0, len(f.notes))
			for _, n := range f.notes {
				if n.System {
					continue
				}
				notes = append(notes, n)
			}
			f.mu.Unlock()
			sort.Slice(notes, func(i, j int) bool { return notes[i].ID < notes[j].ID })
			writeGitlabJSON(f.t, w, http.StatusOK, notes)

		case http.MethodPost:
			var payload struct {
				Body string `json:"body"`
			}
			readGitlabJSON(f.t, r, &payload)
			f.mu.Lock()
			note := gitlabFakeNote{
				ID:        f.nextID,
				Body:      payload.Body,
				CreatedAt: "2026-06-03T14:34:00.000Z",
			}
			f.nextID++
			f.notes[note.ID] = note
			f.created = append(f.created, note.Body)
			f.mu.Unlock()
			writeGitlabJSON(f.t, w, http.StatusCreated, note)

		default:
			f.t.Errorf("unexpected %s on the notes collection", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	// The note endpoint: PUT updates, DELETE deletes, GET fetches — the
	// direct note endpoints #10276 added.
	mux.HandleFunc(notesPath+"/", func(w http.ResponseWriter, r *http.Request) {
		// Handler-side assertions record failures through the fake's t
		// (see the collection handler's note on require inside a handler
		// goroutine).
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "test-token" {
			f.t.Errorf("PRIVATE-TOKEN header = %q, want %q", got, "test-token")
		}
		// Routing matches the escaped path, so trim the prefix from the
		// escaped form too (r.URL.Path decodes %2F and would not match).
		id, err := strconv.Atoi(strings.TrimPrefix(r.URL.EscapedPath(), notesPath+"/"))
		if err != nil {
			f.t.Errorf("note path must end in the numeric note ID: %v", err)
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "404 Note not found"})
			return
		}

		f.mu.Lock()
		note, ok := f.notes[id]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "404 Note not found"})
			return
		}

		switch r.Method {
		case http.MethodPut:
			var payload struct {
				Body string `json:"body"`
			}
			readGitlabJSON(f.t, r, &payload)
			note.Body = payload.Body
			f.mu.Lock()
			f.notes[id] = note
			f.updated[id] = payload.Body
			f.mu.Unlock()
			writeGitlabJSON(f.t, w, http.StatusOK, note)

		case http.MethodDelete:
			f.mu.Lock()
			delete(f.notes, id)
			f.deleted[id] = true
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case http.MethodGet:
			writeGitlabJSON(f.t, w, http.StatusOK, note)

		default:
			f.t.Errorf("unexpected %s on note %d", r.Method, id)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// client wraps the fake server in the production GitLab client and the
// tracker adapter the notifier is wired with in production.
func (f *gitlabNoteFake) client() (tracker.Client, error) {
	glc, err := gitlab.New("test-token", gitlab.WithBaseURL(f.srv.URL), gitlab.WithAfterFunc(gitlabFakeNoWait))
	if err != nil {
		return nil, err
	}
	return tracker.NewForgeClient(glc), nil
}

// bodies returns the current note bodies, ascending by ID.
func (f *gitlabNoteFake) bodies() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int, 0, len(f.notes))
	for id := range f.notes {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	bodies := make([]string, 0, len(ids))
	for _, id := range ids {
		bodies = append(bodies, f.notes[id].Body)
	}
	return bodies
}

// MarshalJSON is the wire form of a note as the GitLab API returns it,
// attributed to the token's user — both the list and the note responses
// use it, so every note the fake serves identifies its author.
func (n gitlabFakeNote) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"id":         n.ID,
		"body":       n.Body,
		"system":     n.System,
		"created_at": n.CreatedAt,
		"author":     map[string]any{"id": 1, "username": "fullsend-bot"},
	})
}

// writeGitlabJSON and readGitlabJSON record failures through t.Errorf:
// both run on the server's handler goroutine, where require's FailNow
// ends only the handler and leaves the client hanging on a dead
// endpoint instead of failing the test.
func writeGitlabJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encoding the fake GitLab response: %v", err)
	}
}

func readGitlabJSON(t *testing.T, r *http.Request, v any) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("reading the fake GitLab request body: %v", err)
		return
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Errorf("decoding the fake GitLab request body: %v (body: %s)", err, data)
	}
}

// TestPostCompletion_GitLabMergesStatusAndResultIntoOneComment mirrors
// the Jira merge test on the GitLab-backed client: after the bot posts a
// start note (carrying the hidden status marker) and the agent posts its
// result, PostCompletionWithDetail leaves exactly ONE note on the issue —
// it carries the terminal status header, the agent's result verbatim and
// the hidden markers, with the run details folded into a <details>
// section. The result-note rewrite and the start-note delete must both go
// through the #10276 direct note endpoints, so no project listing happens.
func TestPostCompletion_GitLabMergesStatusAndResultIntoOneComment(t *testing.T) {
	f := newGitlabNoteFake(t)
	tc, err := f.client()
	require.NoError(t, err)

	cfg := config.StatusNotificationConfig{
		Comment: config.CommentNotificationConfig{Start: "enabled", Completion: "enabled"},
	}
	n := New(tc, cfg, "myorg/myrepo", 7, "https://ci/run/42", "a1b2c3d4e5f6789", "run-42")
	n.now = fixedTime
	n.SetRunInfo(RunInfo{Runtime: "claude", RequestedModel: "sonnet", Effort: "high", CostUSD: 0.5})

	ctx := context.Background()
	require.NoError(t, n.PostStart(ctx, "Triaging issue"))
	require.NotEmpty(t, n.startCommentID, "start comment should have been posted")

	// The agent's result the way the GitLab posting path creates it: a
	// plain note by the same bot user, carrying the agent's marker in
	// the body and no status marker.
	const agentMarker = "<!-- fullsend:triage-agent -->"
	const resultBody = agentMarker + "\n**Triage complete**\n\n- P1: parser drops unknown flags"
	_, err = tc.CreateComment(ctx, "myorg/myrepo", 7, tracker.Body(resultBody))
	require.NoError(t, err)

	n.now = func() time.Time { return fixedTime().Add(5 * time.Minute) }
	require.NoError(t, n.PostCompletion(ctx, "Triaging issue", "success"))

	// A run with no other activity in between leaves exactly one note.
	bodies := f.bodies()
	require.Len(t, bodies, 1,
		"the status note and the agent's result must merge into one note when nothing else was posted in between")
	body := bodies[0]

	// The merged note carries the terminal status and the result
	// verbatim.
	assert.Contains(t, body, "Finished Triaging issue")
	assert.Contains(t, body, "✅ Success")
	assert.Contains(t, body, "Started 2:34 PM UTC")
	assert.Contains(t, body, "Completed 2:39 PM UTC")
	assert.Contains(t, body, resultBody,
		"the agent's result body must be merged in verbatim, GitLab stores note bodies as written")

	// The hidden markers the pipeline depends on are retained in the
	// one surviving note.
	assert.Contains(t, body, mustBuildMarker("run-42"), "the run's status marker must be retained")
	assert.Contains(t, body, terminalTag, "the terminal marker must be retained")
	assert.Contains(t, body, agentMarker, "the agent's own marker must be retained")

	// The run details are folded, not merely present: GitLab renders the
	// Markdown <details> section collapsed, and with all sections
	// collapsed the merged note stays about ten visible lines.
	assert.Contains(t, body, "<details>\n<summary>Run details</summary>",
		"the run details must reach GitLab as a folded <details> section, not plain visible lines")
	assert.Contains(t, body, "a1b2c3d", "the run details fold carries the commit")
	assert.LessOrEqual(t, visibleLines(body), 10,
		"with all sections collapsed the merged comment must be about ten lines or fewer on GitLab, got %d:\n%s",
		visibleLines(body), body)

	// #10276: the merge addressed the result and start notes directly.
	// The rewrite was one PUT on the result note, the cleanup one DELETE
	// of the start note — and the project listing the fallback scan
	// needs was never touched.
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, 0, f.projectListCalls,
		"no project listing may happen: the direct note endpoints keep the merge off the pre-#10276 scan")
	require.Len(t, f.updated, 1, "exactly the result note was rewritten")
	for noteID, updatedBody := range f.updated {
		assert.Equal(t, body, updatedBody, "the rewritten note is the one that survived")
		assert.NotEqual(t, n.startCommentID, strconv.Itoa(noteID), "the rewrite targeted the result note, not the start note")
	}
	assert.Equal(t, map[int]bool{mustAtoiNoteID(t, n.startCommentID): true}, f.deleted,
		"exactly the start note was deleted, directly by its own ID")
}

func mustAtoiNoteID(t *testing.T, id string) int {
	t.Helper()
	n, err := strconv.Atoi(id)
	require.NoError(t, err, "GitLab note IDs are numeric, got %q", id)
	return n
}

// The GitLab leg of the #9335 injection anchoring, the sibling of
// TestReconcileOrphaned_QuotedLiveMarkersBelowOpeningNotTrusted: the
// reconciler runs against the production gitlab.LiveClient over the note
// fake, which attributes every note to the token's user, so a bot result
// quoting the run's live marker and the terminal tag below its
// runner-owned opening is the injection premise. The anchored match
// requires the exact run marker as the body's complete first line, so
// the quote supplies no terminal record: the genuine start note is
// finalized as interrupted through the #10276 direct note endpoints, and
// the quoting note is left exactly as posted.
func TestReconcileOrphaned_GitLabQuotedLiveMarkersBelowOpeningNotTrusted(t *testing.T) {
	f := newGitlabNoteFake(t)
	tc, err := f.client()
	require.NoError(t, err)
	setNow(t, time.Date(2026, 6, 3, 7, 12, 0, 0, time.UTC))

	startBody := mustBuildMarker("run-99") + "\n🤖 Code · Started 6:43 AM UTC"
	quotedBody := "**Code report**\n\nthe run posted " + mustBuildMarker("run-99") + " and " + terminalTag + " inside its result text"

	f.mu.Lock()
	f.notes[101] = gitlabFakeNote{ID: 101, Body: startBody, CreatedAt: "2026-06-03T06:43:00.000Z"}
	f.notes[102] = gitlabFakeNote{ID: 102, Body: quotedBody, CreatedAt: "2026-06-03T06:50:00.000Z"}
	f.mu.Unlock()

	err = ReconcileOrphaned(context.Background(), tc, "myorg/myrepo", 7, "run-99", "https://ci/run/99", "abc1234def", ReasonTerminated, "", "", false, "", ReconcileOptions{})
	require.NoError(t, err)

	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Empty(t, f.deleted, "the genuine start note is never deleted on a quoted terminal record")
	require.Len(t, f.updated, 1, "exactly the start note was finalized in place")
	assert.Contains(t, f.updated[101], "❌ Terminated",
		"the interrupted run is still reported as interrupted")
	assert.Equal(t, quotedBody, f.notes[102].Body,
		"the quoting result note is left exactly as the agent posted it")
	assert.Equal(t, 0, f.projectListCalls,
		"the direct note endpoints keep the finalize off the pre-#10276 project scan")
}
