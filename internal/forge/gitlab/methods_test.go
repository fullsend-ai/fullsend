package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// handleTracked registers handler on mux and fails the test when the route
// was never invoked, so an unmatched path cannot pass by coincidence (an
// unmatched route answers 404, which several tests expect).
func handleTracked(t *testing.T, mux *http.ServeMux, pattern string, handler http.HandlerFunc) {
	t.Helper()
	var called atomic.Bool
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		handler(w, r)
	})
	t.Cleanup(func() {
		assert.True(t, called.Load(), "route %s was never invoked", pattern)
	})
}

// readJSONBody unmarshals the JSON body from a request into v.
func readJSONBody(t *testing.T, r *http.Request, v any) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, v))
}

// writeJSON writes v as JSON to the response with the given status code.
func writeJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	require.NoError(t, json.NewEncoder(w).Encode(v))
}

// ---------------------------------------------------------------------------
// issue.go tests
// ---------------------------------------------------------------------------

func TestCreateIssue(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "test-token", r.Header.Get("PRIVATE-TOKEN"))

		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "Bug report", body["title"])
		assert.Equal(t, "Something broke", body["description"])
		assert.Equal(t, "bug,urgent", body["labels"])

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"iid":         42,
			"title":       "Bug report",
			"description": "Something broke",
			"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/42",
			"labels":      []string{"bug", "urgent"},
		})
	})

	issue, err := client.CreateIssue(ctx, "myorg", "myrepo", "Bug report", "Something broke", "bug", "urgent")
	require.NoError(t, err)
	assert.Equal(t, 42, issue.Number)
	assert.Equal(t, "Bug report", issue.Title)
	assert.Equal(t, "Something broke", issue.Body)
	assert.Equal(t, "https://gitlab.com/myorg/myrepo/-/issues/42", issue.URL)
	assert.Equal(t, []string{"bug", "urgent"}, issue.Labels)
}

func TestListPullRequestReviewThreads(t *testing.T) {
	client, mux := setupTest(t)
	mockReviewThreadDiffRefs(t, mux, currentReviewThreadRefs)
	actorRequests := map[string]int{}
	roleRequests := map[string]int{}
	mux.HandleFunc("/api/v4/users/", func(w http.ResponseWriter, r *http.Request) {
		actorID := strings.TrimPrefix(r.URL.Path, "/api/v4/users/")
		actorRequests[actorID]++
		switch actorID {
		case "10":
			writeJSON(t, w, http.StatusOK, map[string]any{"id": 10, "username": "botuser", "bot": true})
		case "20":
			writeJSON(t, w, http.StatusOK, map[string]any{"id": 20, "username": "reviewer", "bot": false})
		case "40":
			writeJSON(t, w, http.StatusOK, map[string]any{"id": 40, "username": "unknown", "bot": nil})
		case "50", "60":
			writeJSON(t, w, http.StatusOK, map[string]any{"id": actorID, "username": "external-" + actorID, "bot": false})
		default:
			writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 User Not Found"})
		}
	})
	for _, actorID := range []string{"20", "50", "60"} {
		actorID := actorID
		mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/members/all/"+actorID, func(w http.ResponseWriter, _ *http.Request) {
			roleRequests[actorID]++
			switch actorID {
			case "20":
				writeJSON(t, w, http.StatusOK, map[string]any{"access_level": 30})
			case "50":
				writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 Member Not Found"})
			case "60":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{"))
			}
		})
	}
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))
		assert.Equal(t, "1", r.URL.Query().Get("page"))
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"id": "discussion-1",
				"notes": []map[string]any{
					{
						"id": 7, "body": "Please update this", "created_at": "2026-10-06T10:00:00Z",
						"resolvable": true, "resolved": true,
						"author":      map[string]any{"id": 10, "username": "botuser"},
						"resolved_by": map[string]any{"id": 20, "username": "reviewer"},
						"position":    withRefs(currentReviewThreadRefs, map[string]any{"new_path": "main.go", "old_path": "main.go", "new_line": 17, "old_line": 16}),
					},
				},
			},
			{
				"id": "discussion-2",
				"notes": []map[string]any{
					{"id": 8, "body": "unresolved", "resolvable": true, "resolved": false, "author": map[string]any{"id": 20, "username": "reviewer"}, "position": withRefs(currentReviewThreadRefs, map[string]any{"new_path": "unresolved.go", "new_line": 3})},
				},
			},
			{
				"id": "discussion-3",
				"notes": []map[string]any{
					{
						"id": 9, "body": "resolved without actor type", "resolvable": true, "resolved": true,
						"author":      map[string]any{"id": 20, "username": "reviewer"},
						"resolved_by": map[string]any{"id": 30, "username": "unknown-resolver"},
					},
				},
			},
			{
				"id": "discussion-4",
				"notes": []map[string]any{
					{"id": 10, "body": "system note", "system": true, "author": map[string]any{"id": 10, "username": "botuser"}},
					{
						"id": 11, "body": "resolved with unknown actors", "resolvable": true, "resolved": true,
						"resolved_by": map[string]any{"id": 40, "username": "unknown-resolver"},
						"position":    map[string]any{"new_path": "new.go", "old_path": "renamed.go", "old_line": 7},
					},
				},
			},
			{
				"id": "discussion-5",
				"notes": []map[string]any{
					{
						"id": 12, "body": "resolved note", "resolvable": true, "resolved": true,
						"resolved_by": map[string]any{"id": 20, "username": "reviewer"},
					},
					{"id": 13, "body": "still open", "resolvable": true, "resolved": false},
				},
			},
			{
				"id": "discussion-6",
				"notes": []map[string]any{
					{"id": 14, "body": "external author", "resolvable": false, "author": map[string]any{"id": 50, "username": "external-50"}},
					{"id": 15, "body": "unknown permission", "resolvable": false, "author": map[string]any{"id": 60, "username": "external-60"}},
				},
			},
			{
				"id": "discussion-7",
				"notes": []map[string]any{
					{"id": 16, "body": "older resolution", "resolvable": true, "resolved": true, "resolved_at": "2026-10-06T10:00:00Z", "resolved_by": map[string]any{"id": 20, "username": "older-resolver"}},
					{"id": 17, "body": "latest resolution", "resolvable": true, "resolved": true, "resolved_at": "2026-10-06T11:00:00Z", "resolved_by": map[string]any{"id": 40, "username": "latest-resolver"}},
				},
			},
			{
				"id": "discussion-8",
				"notes": []map[string]any{
					{"id": 18, "body": "older resolution", "resolvable": true, "resolved": true, "resolved_at": "2026-10-06T10:00:00Z", "resolved_by": map[string]any{"id": 20, "username": "older-resolver"}},
					{"id": 19, "body": "resolver unavailable", "resolvable": true, "resolved": true, "resolved_at": "2026-10-06T11:00:00Z", "resolved_by": nil},
				},
			},
		})
	})

	got, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.NoError(t, err)
	require.Len(t, got.Threads, 8)
	assert.Equal(t, "discussion-1", got.Threads[0].ID)
	assert.True(t, got.Threads[0].IsResolved)
	assert.Equal(t, "reviewer", got.Threads[0].ResolvedBy)
	assert.Equal(t, "User", got.Threads[0].ResolvedByType)
	assert.Equal(t, normevent.RoleWrite, got.Threads[0].ResolvedByRole)
	assert.True(t, got.Threads[0].ResolvedByRoleVerified)
	assert.Equal(t, "main.go", got.Threads[0].Path)
	assert.Equal(t, 17, *got.Threads[0].Line)
	assert.Equal(t, "Bot", got.Threads[0].Comments[0].AuthorType)
	assert.Equal(t, normevent.RoleNone, got.Threads[0].Comments[0].AuthorRole)
	assert.False(t, got.Threads[0].Comments[0].AuthorRoleVerified)
	assert.False(t, got.Threads[1].IsResolved)
	assert.Equal(t, "unresolved.go", got.Threads[1].Path, "position data is retained before unresolved notes are skipped")
	require.NotNil(t, got.Threads[1].Line)
	assert.Equal(t, 3, *got.Threads[1].Line)
	assert.True(t, got.Threads[2].IsResolved)
	assert.Equal(t, "Unknown", got.Threads[2].ResolvedByType)
	assert.True(t, got.Threads[3].IsResolved)
	assert.Equal(t, "renamed.go", got.Threads[3].Path)
	require.Len(t, got.Threads[3].Comments, 1, "system notes must not be returned")
	assert.Equal(t, "Unknown", got.Threads[3].Comments[0].AuthorType)
	assert.Equal(t, "Unknown", got.Threads[3].ResolvedByType)
	assert.Equal(t, normevent.RoleNone, got.Threads[3].ResolvedByRole)
	assert.False(t, got.Threads[3].ResolvedByRoleVerified)
	assert.False(t, got.Threads[4].IsResolved, "a discussion with an unresolved resolvable note is not resolved")
	assert.Empty(t, got.Threads[4].ResolvedBy)
	assert.Empty(t, got.Threads[4].ResolvedByType)
	assert.Equal(t, 1, actorRequests["10"])
	assert.Equal(t, 1, actorRequests["20"], "the actor lookup should be cached per request")
	assert.Equal(t, 1, actorRequests["30"])
	assert.Equal(t, 1, actorRequests["40"])
	assert.Equal(t, normevent.RoleWrite, got.Threads[1].Comments[0].AuthorRole)
	assert.True(t, got.Threads[1].Comments[0].AuthorRoleVerified)
	assert.Equal(t, normevent.RoleNone, got.Threads[5].Comments[0].AuthorRole)
	assert.True(t, got.Threads[5].Comments[0].AuthorRoleVerified)
	assert.Equal(t, normevent.RoleNone, got.Threads[5].Comments[1].AuthorRole)
	assert.False(t, got.Threads[5].Comments[1].AuthorRoleVerified)
	assert.Equal(t, 1, roleRequests["20"], "member lookups should be cached per request")
	assert.Equal(t, 1, roleRequests["50"])
	assert.Equal(t, 1, roleRequests["60"])
	assert.Zero(t, roleRequests["10"], "bot actors must not be treated as human permission actors")
	assert.Equal(t, "latest-resolver", got.Threads[6].ResolvedBy, "the latest resolved note is the discussion resolver")
	assert.Empty(t, got.Threads[7].ResolvedBy, "a missing latest resolver must not retain an older resolver")
	assert.Equal(t, normevent.RoleNone, got.Threads[7].ResolvedByRole)
}

func TestListPullRequestReviewThreads_PositionContract(t *testing.T) {
	client, mux := setupTest(t)
	mockReviewThreadDiffRefs(t, mux, currentReviewThreadRefs)
	note := func(position map[string]any) map[string]any {
		n := map[string]any{"id": 1, "body": "comment", "resolvable": true, "resolved": false}
		if position != nil {
			n["position"] = withRefs(currentReviewThreadRefs, position)
		}
		return n
	}
	handleTracked(t, mux, "/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"id": "context-line", "notes": []map[string]any{note(map[string]any{
				"new_path": "main.go", "old_path": "main.go", "new_line": 17, "old_line": 16,
			})}},
			{"id": "removed-line", "notes": []map[string]any{note(map[string]any{
				"new_path": "new.go", "old_path": "old.go", "new_line": nil, "old_line": 7,
			})}},
			{"id": "multi-line-new", "notes": []map[string]any{note(map[string]any{
				"new_path": "main.go", "old_path": "main.go", "new_line": 12,
				"line_range": map[string]any{
					"start": map[string]any{"type": "new", "new_line": 10},
					"end":   map[string]any{"type": "new", "new_line": 12},
				},
			})}},
			{"id": "multi-line-mixed", "notes": []map[string]any{note(map[string]any{
				"new_path": "main.go", "old_path": "main.go", "new_line": 6,
				"line_range": map[string]any{
					"start": map[string]any{"type": "old", "old_line": 5},
					"end":   map[string]any{"type": "new", "new_line": 6},
				},
			})}},
			{"id": "single-line-range", "notes": []map[string]any{note(map[string]any{
				"new_path": "main.go", "old_path": "main.go", "new_line": 4, "old_line": 4,
				"line_range": map[string]any{
					"start": map[string]any{"type": nil, "old_line": 4, "new_line": 4},
					"end":   map[string]any{"type": nil, "old_line": 4, "new_line": 4},
				},
			})}},
			{"id": "general", "notes": []map[string]any{note(nil)}},
		})
	})

	got, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.NoError(t, err)
	require.Len(t, got.Threads, 6)
	for _, thread := range got.Threads[:5] {
		require.NotNil(t, thread.IsOutdated, "%s: a position on the current diff has known outdated state", thread.ID)
		assert.False(t, *thread.IsOutdated, "%s", thread.ID)
	}
	assert.Nil(t, got.Threads[5].IsOutdated, "a general discussion has no position to compare")
	for _, thread := range got.Threads {
		assert.Nil(t, thread.OriginalLine, "%s: GitLab does not expose the original position", thread.ID)
		assert.Nil(t, thread.OriginalStartLine, "%s", thread.ID)
	}

	contextLine := got.Threads[0]
	require.NotNil(t, contextLine.Side)
	assert.Equal(t, forge.DiffSideRight, *contextLine.Side)
	assert.Equal(t, 17, *contextLine.Line)
	assert.Equal(t, 16, *contextLine.OldLine, "old_line keeps GitLab's old-file meaning")
	assert.Equal(t, 17, *contextLine.NewLine, "new_line keeps GitLab's new-file meaning")
	assert.Nil(t, contextLine.StartSide)
	assert.Nil(t, contextLine.StartLine)

	removed := got.Threads[1]
	assert.Equal(t, "old.go", removed.Path)
	require.NotNil(t, removed.Side)
	assert.Equal(t, forge.DiffSideLeft, *removed.Side, "a removed-line discussion is on the old side")
	assert.Equal(t, 7, *removed.Line)
	assert.Equal(t, 7, *removed.OldLine)
	assert.Nil(t, removed.NewLine)

	multiNew := got.Threads[2]
	assert.Equal(t, forge.DiffSideRight, *multiNew.Side)
	assert.Equal(t, 12, *multiNew.Line)
	require.NotNil(t, multiNew.StartSide)
	assert.Equal(t, forge.DiffSideRight, *multiNew.StartSide)
	assert.Equal(t, 10, *multiNew.StartLine)

	multiMixed := got.Threads[3]
	assert.Equal(t, forge.DiffSideRight, *multiMixed.Side)
	assert.Equal(t, 6, *multiMixed.Line)
	require.NotNil(t, multiMixed.StartSide)
	assert.Equal(t, forge.DiffSideLeft, *multiMixed.StartSide)
	assert.Equal(t, 5, *multiMixed.StartLine)

	singleRange := got.Threads[4]
	assert.Equal(t, 4, *singleRange.Line)
	assert.Nil(t, singleRange.StartSide, "a range covering one line is not multi-line")
	assert.Nil(t, singleRange.StartLine)

	general := got.Threads[5]
	assert.Nil(t, general.Side)
	assert.Nil(t, general.Line)
	assert.Nil(t, general.OldLine)
	assert.Nil(t, general.NewLine)
	assert.Nil(t, general.StartLine)
}

// currentReviewThreadRefs are the diff_refs served for MR !42 by
// mockReviewThreadDiffRefs.
var currentReviewThreadRefs = map[string]any{
	"base_sha": "base-current", "start_sha": "start-current", "head_sha": "head-current",
}

// staleReviewThreadRefs identify an older diff version of MR !42.
var staleReviewThreadRefs = map[string]any{
	"base_sha": "base-current", "start_sha": "start-current", "head_sha": "head-old",
}

// withRefs returns a copy of position carrying the given diff refs.
func withRefs(refs, position map[string]any) map[string]any {
	out := make(map[string]any, len(position)+len(refs))
	maps.Copy(out, position)
	maps.Copy(out, refs)
	return out
}

// mockReviewThreadDiffRefs serves MR !42 with refs as its current
// diff_refs and returns a counter of the requests it received.
func mockReviewThreadDiffRefs(t *testing.T, mux *http.ServeMux, refs map[string]any) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 42, "diff_refs": refs})
	})
	return &requests
}

func TestListPullRequestReviewThreads_OutdatedState(t *testing.T) {
	multiLine := func(start, end int) map[string]any {
		return map[string]any{
			"new_path": "main.go", "old_path": "main.go", "new_line": end,
			"line_range": map[string]any{
				"start": map[string]any{"type": "new", "new_line": start},
				"end":   map[string]any{"type": "new", "new_line": end},
			},
		}
	}
	tests := []struct {
		name string
		// mrRefs is the MR's current diff_refs; nil means the MR request fails
		// with mrStatus.
		mrRefs   map[string]any
		mrStatus int
		position map[string]any

		wantOutdated  *bool
		wantPath      string
		wantSide      forge.DiffSide
		wantLine      *int
		wantStartSide *forge.DiffSide
		wantStartLine *int
		wantOldLine   *int
		wantNewLine   *int
	}{
		{
			name:     "line shifted by an earlier insertion is current",
			mrRefs:   currentReviewThreadRefs,
			position: withRefs(currentReviewThreadRefs, map[string]any{"new_path": "main.go", "old_path": "main.go", "new_line": 25}),
			// GitLab traced the note from line 20 to line 25 after an
			// insertion above it and stamped the current refs.
			wantOutdated: ptrBool(false), wantPath: "main.go", wantSide: forge.DiffSideRight,
			wantLine: ptrInt(25), wantNewLine: ptrInt(25),
		},
		{
			name:         "position on an older diff is outdated",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(staleReviewThreadRefs, map[string]any{"new_path": "main.go", "old_path": "main.go", "new_line": 20, "old_line": 19}),
			wantOutdated: ptrBool(true), wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:         "different base sha is outdated",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(map[string]any{"base_sha": "base-old", "start_sha": "start-current", "head_sha": "head-current"}, map[string]any{"new_path": "main.go", "new_line": 20}),
			wantOutdated: ptrBool(true), wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:         "sha comparison ignores case",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(map[string]any{"base_sha": "BASE-CURRENT", "start_sha": "START-CURRENT", "head_sha": "HEAD-CURRENT"}, map[string]any{"new_path": "main.go", "new_line": 20}),
			wantOutdated: ptrBool(false), wantPath: "main.go", wantSide: forge.DiffSideRight,
			wantLine: ptrInt(20), wantNewLine: ptrInt(20),
		},
		{
			name:     "incomplete position refs are unknown",
			mrRefs:   currentReviewThreadRefs,
			position: map[string]any{"base_sha": "base-current", "head_sha": "head-current", "new_path": "main.go", "new_line": 20},
			wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:     "position without refs is unknown",
			mrRefs:   currentReviewThreadRefs,
			position: map[string]any{"new_path": "main.go", "old_path": "main.go", "new_line": 20, "old_line": 19},
			wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:     "incomplete MR refs are unknown",
			mrRefs:   map[string]any{"base_sha": "base-current", "start_sha": "", "head_sha": "head-current"},
			position: withRefs(currentReviewThreadRefs, map[string]any{"new_path": "main.go", "new_line": 20}),
			wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:     "MR refs not found are unknown",
			mrStatus: http.StatusNotFound,
			position: withRefs(currentReviewThreadRefs, map[string]any{"new_path": "main.go", "new_line": 20}),
			wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:     "MR refs server error is unknown",
			mrStatus: http.StatusInternalServerError,
			position: withRefs(currentReviewThreadRefs, map[string]any{"new_path": "main.go", "new_line": 20}),
			wantPath: "main.go", wantSide: forge.DiffSideRight,
		},
		{
			name:         "renamed file on the current diff",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(currentReviewThreadRefs, map[string]any{"new_path": "renamed.go", "old_path": "original.go", "new_line": 8, "old_line": 8}),
			wantOutdated: ptrBool(false), wantPath: "renamed.go", wantSide: forge.DiffSideRight,
			wantLine: ptrInt(8), wantOldLine: ptrInt(8), wantNewLine: ptrInt(8),
		},
		{
			name:         "removed line in a renamed file on the current diff",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(currentReviewThreadRefs, map[string]any{"new_path": "renamed.go", "old_path": "original.go", "old_line": 4}),
			wantOutdated: ptrBool(false), wantPath: "original.go", wantSide: forge.DiffSideLeft,
			wantLine: ptrInt(4), wantOldLine: ptrInt(4),
		},
		{
			name:         "renamed file on an older diff",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(staleReviewThreadRefs, map[string]any{"new_path": "renamed.go", "old_path": "original.go", "new_line": 8}),
			wantOutdated: ptrBool(true), wantPath: "renamed.go", wantSide: forge.DiffSideRight,
		},
		{
			name:         "multiline discussion on the current diff",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(currentReviewThreadRefs, multiLine(10, 12)),
			wantOutdated: ptrBool(false), wantPath: "main.go", wantSide: forge.DiffSideRight,
			wantLine: ptrInt(12), wantNewLine: ptrInt(12),
			wantStartSide: ptrSide(forge.DiffSideRight), wantStartLine: ptrInt(10),
		},
		{
			name:         "multiline discussion on an older diff",
			mrRefs:       currentReviewThreadRefs,
			position:     withRefs(staleReviewThreadRefs, multiLine(10, 12)),
			wantOutdated: ptrBool(true), wantPath: "main.go", wantSide: forge.DiffSideRight,
			wantStartSide: ptrSide(forge.DiffSideRight),
		},
		{
			name:     "multiline discussion with unknown state",
			mrStatus: http.StatusNotFound,
			position: withRefs(currentReviewThreadRefs, multiLine(10, 12)),
			wantPath: "main.go", wantSide: forge.DiffSideRight,
			wantStartSide: ptrSide(forge.DiffSideRight),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mux := setupTest(t)
			if tt.mrRefs != nil {
				mockReviewThreadDiffRefs(t, mux, tt.mrRefs)
			} else {
				mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(t, w, tt.mrStatus, map[string]string{"message": http.StatusText(tt.mrStatus)})
				})
			}
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, http.StatusOK, []map[string]any{{
					"id": "discussion-1",
					"notes": []map[string]any{{
						"id": 1, "body": "finding", "resolvable": true, "resolved": false,
						"author":   map[string]any{"id": 0, "username": "reviewer"},
						"position": tt.position,
					}},
				}})
			})

			got, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
			require.NoError(t, err, "a diff_refs failure must not fail the listing")
			require.Len(t, got.Threads, 1)
			thread := got.Threads[0]
			assert.Equal(t, "discussion-1", thread.ID)
			require.Len(t, thread.Comments, 1)
			assert.Equal(t, tt.wantOutdated, thread.IsOutdated)
			assert.Equal(t, tt.wantPath, thread.Path)
			require.NotNil(t, thread.Side)
			assert.Equal(t, tt.wantSide, *thread.Side)
			assert.Equal(t, tt.wantLine, thread.Line)
			assert.Equal(t, tt.wantStartSide, thread.StartSide)
			assert.Equal(t, tt.wantStartLine, thread.StartLine)
			assert.Equal(t, tt.wantOldLine, thread.OldLine)
			assert.Equal(t, tt.wantNewLine, thread.NewLine)
			assert.Nil(t, thread.OriginalLine)
			assert.Nil(t, thread.OriginalStartLine)
		})
	}
}

func TestListPullRequestReviewThreads_FetchesDiffRefsOnce(t *testing.T) {
	client, mux := setupTest(t)
	refRequests := mockReviewThreadDiffRefs(t, mux, currentReviewThreadRefs)
	var pages int
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, _ *http.Request) {
		pages++
		count := 100
		if pages == 2 {
			count = 1
		}
		discussions := make([]map[string]any, count)
		for i := range discussions {
			discussions[i] = map[string]any{
				"id": fmt.Sprintf("discussion-%d-%d", pages, i),
				"notes": []map[string]any{{
					"id": i, "body": "finding", "resolvable": true,
					"position": withRefs(currentReviewThreadRefs, map[string]any{"new_path": "main.go", "new_line": i + 1}),
				}},
			}
		}
		writeJSON(t, w, http.StatusOK, discussions)
	})

	got, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.NoError(t, err)
	assert.Equal(t, 2, pages)
	require.Len(t, got.Threads, 101)
	assert.Equal(t, int32(1), refRequests.Load(), "current diff_refs are fetched once per listing")
	for _, thread := range got.Threads {
		require.NotNil(t, thread.IsOutdated, thread.ID)
		assert.False(t, *thread.IsOutdated, thread.ID)
	}
}

func TestListPullRequestReviewThreads_NoPositionsSkipsDiffRefs(t *testing.T) {
	client, mux := setupTest(t)
	refRequests := mockReviewThreadDiffRefs(t, mux, currentReviewThreadRefs)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"id": "general", "notes": []map[string]any{{"id": 1, "body": "general comment"}}},
		})
	})

	got, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.NoError(t, err)
	require.Len(t, got.Threads, 1)
	assert.Nil(t, got.Threads[0].IsOutdated)
	assert.Zero(t, refRequests.Load(), "discussions without positions need no diff_refs")
}

func TestGitLabPositionOutdated(t *testing.T) {
	current := &mrDiffRefs{BaseSHA: "b", StartSHA: "s", HeadSHA: "h"}
	tests := []struct {
		name     string
		position *mrDiffRefs
		current  *mrDiffRefs
		want     *bool
	}{
		{name: "matching refs", position: &mrDiffRefs{BaseSHA: "b", StartSHA: "s", HeadSHA: "h"}, current: current, want: ptrBool(false)},
		{name: "different head", position: &mrDiffRefs{BaseSHA: "b", StartSHA: "s", HeadSHA: "old"}, current: current, want: ptrBool(true)},
		{name: "different start", position: &mrDiffRefs{BaseSHA: "b", StartSHA: "old", HeadSHA: "h"}, current: current, want: ptrBool(true)},
		{name: "incomplete position", position: &mrDiffRefs{BaseSHA: "b", HeadSHA: "h"}, current: current},
		{name: "incomplete current", position: current, current: &mrDiffRefs{BaseSHA: "b", StartSHA: "s"}},
		{name: "nil current", position: current},
		{name: "nil position", current: current},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, gitlabPositionOutdated(tt.position, tt.current))
		})
	}
}

func ptrBool(v bool) *bool { return &v }

func ptrInt(v int) *int { return &v }

func TestGitLabSideLine(t *testing.T) {
	one, two := 1, 2
	tests := []struct {
		name     string
		lineType string
		oldLine  *int
		newLine  *int
		wantSide *forge.DiffSide
		wantLine *int
	}{
		{name: "context prefers new", oldLine: &one, newLine: &two, wantSide: ptrSide(forge.DiffSideRight), wantLine: &two},
		{name: "old type", lineType: "old", oldLine: &one, newLine: &two, wantSide: ptrSide(forge.DiffSideLeft), wantLine: &one},
		{name: "new type", lineType: "new", newLine: &two, wantSide: ptrSide(forge.DiffSideRight), wantLine: &two},
		{name: "old type without old line falls back", lineType: "old", newLine: &two, wantSide: ptrSide(forge.DiffSideRight), wantLine: &two},
		{name: "removed line", oldLine: &one, wantSide: ptrSide(forge.DiffSideLeft), wantLine: &one},
		{name: "no lines"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			side, line := gitlabSideLine(tt.lineType, tt.oldLine, tt.newLine)
			assert.Equal(t, tt.wantSide, side)
			assert.Equal(t, tt.wantLine, line)
		})
	}
}

func ptrSide(side forge.DiffSide) *forge.DiffSide { return &side }

func TestListPullRequestReviewThreads_DecodeError(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{"))
	})

	_, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode discussions")
}

func TestListPullRequestReviewThreads_PaginatesAndCaps(t *testing.T) {
	client, mux := setupTest(t)
	var pages int
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/42/discussions", func(w http.ResponseWriter, r *http.Request) {
		pages++
		assert.Equal(t, strconv.Itoa(pages), r.URL.Query().Get("page"))
		discussions := make([]map[string]any, 100)
		for i := range discussions {
			discussions[i] = map[string]any{"id": fmt.Sprintf("discussion-%d-%d", pages, i), "notes": []any{}}
		}
		writeJSON(t, w, http.StatusOK, discussions)
	})

	got, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.NoError(t, err)
	assert.Equal(t, 20, pages)
	assert.True(t, got.Truncated)
	assert.Len(t, got.Threads, 2000)
}

func TestCreateIssue_NoLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		readJSONBody(t, r, &body)
		_, hasLabels := body["labels"]
		assert.False(t, hasLabels, "labels should not be sent when none provided")

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"iid":         1,
			"title":       "No labels",
			"description": "",
			"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/1",
			"labels":      []string{},
		})
	})

	issue, err := client.CreateIssue(ctx, "myorg", "myrepo", "No labels", "")
	require.NoError(t, err)
	assert.Equal(t, 1, issue.Number)
}

func TestGetIssue_StringLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/5", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":         5,
			"title":       "Test issue",
			"description": "Issue body",
			"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/5",
			"labels":      []string{"feature", "docs"},
			"state":       "opened",
		})
	})

	issue, err := client.GetIssue(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	assert.Equal(t, 5, issue.Number)
	assert.Equal(t, "Test issue", issue.Title)
	assert.Equal(t, "Issue body", issue.Body)
	assert.Equal(t, []string{"feature", "docs"}, issue.Labels)
	assert.Equal(t, "open", issue.State, "GitLab's \"opened\" is normalized to \"open\"")
	assert.Empty(t, issue.StateReason)
	assert.False(t, issue.Confidential)
}

func TestGetIssue_Confidential(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/9", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":          9,
			"title":        "Secret",
			"description":  "internal only",
			"web_url":      "https://gitlab.com/myorg/myrepo/-/issues/9",
			"labels":       []string{},
			"state":        "opened",
			"confidential": true,
		})
	})

	issue, err := client.GetIssue(ctx, "myorg", "myrepo", 9)
	require.NoError(t, err)
	assert.True(t, issue.Confidential)
}

func TestGetIssue_ObjectLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/7", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":         7,
			"title":       "Object labels",
			"description": "",
			"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/7",
			"labels": []map[string]any{
				{"title": "alpha"},
				{"title": "beta"},
			},
			"state": "closed",
		})
	})

	issue, err := client.GetIssue(ctx, "myorg", "myrepo", 7)
	require.NoError(t, err)
	assert.Equal(t, []string{"alpha", "beta"}, issue.Labels)
	assert.Equal(t, "closed", issue.State)
}

func TestGetIssue_NotFound(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/999", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 Not Found"})
	})

	_, err := client.GetIssue(ctx, "myorg", "myrepo", 999)
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
}

func TestListOpenIssues(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "opened", r.URL.Query().Get("state"))
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))

		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"iid":         1,
				"title":       "First",
				"description": "First body",
				"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/1",
				"labels":      []string{"bug"},
			},
			{
				"iid":         2,
				"title":       "Second",
				"description": "Second body",
				"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/2",
				"labels":      []string{},
			},
		})
	})

	issues, err := client.ListOpenIssues(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	require.Len(t, issues, 2)
	assert.Equal(t, "First", issues[0].Title)
	assert.Equal(t, "Second", issues[1].Title)
}

func TestListOpenIssues_WithLabelFilter(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "bug,critical", r.URL.Query().Get("labels"))
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"iid":         3,
				"title":       "Critical bug",
				"description": "",
				"web_url":     "https://gitlab.com/myorg/myrepo/-/issues/3",
				"labels":      []string{"bug", "critical"},
			},
		})
	})

	issues, err := client.ListOpenIssues(ctx, "myorg", "myrepo", "bug", "critical")
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, "Critical bug", issues[0].Title)
}

func TestCloseIssue(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/10", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "close", body["state_event"])
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 10, "state": "closed"})
	})

	err := client.CloseIssue(ctx, "myorg", "myrepo", 10)
	require.NoError(t, err)
}

func TestAddIssueLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/5", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "new-label", body["add_labels"])
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5})
	})

	err := client.AddIssueLabels(ctx, "myorg", "myrepo", 5, "new-label")
	require.NoError(t, err)
}

func TestAddIssueLabels_EmptyNewLabels(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	// Should return immediately without making any API calls
	err := client.AddIssueLabels(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
}

func TestAddIssueLabels_MultipleLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/5", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "bug,new", body["add_labels"])
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5})
	})

	err := client.AddIssueLabels(ctx, "myorg", "myrepo", 5, "bug", "new")
	require.NoError(t, err)
}

func TestEnsureLabel(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/labels", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, map[string]string{"name": "do-it", "color": "#ededed"}, body)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1, "name": "do-it"})
	})

	require.NoError(t, client.EnsureLabel(ctx, "myorg", "myrepo", "do-it"))
}

func TestEnsureLabel_AlreadyExists(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/labels", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]string{"message": "Label already exists"})
	})

	require.NoError(t, client.EnsureLabel(ctx, "myorg", "myrepo", "do-it"))
}

func TestEnsureLabel_Error(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/labels", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{"message": "403 Forbidden"})
	})

	err := client.EnsureLabel(ctx, "myorg", "myrepo", "do-it")
	require.ErrorContains(t, err, `create label "do-it"`)
	require.ErrorIs(t, err, forge.ErrForbidden)
}

func TestListIssueComments(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/3/notes", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "asc", r.URL.Query().Get("sort"))

		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"id":         100,
				"body":       "First comment",
				"created_at": "2024-01-01T00:00:00Z",
				"author":     map[string]string{"username": "alice"},
			},
			{
				"id":         101,
				"body":       "Second comment",
				"created_at": "2024-01-02T00:00:00Z",
				"author":     map[string]string{"username": "bob"},
			},
		})
	})

	comments, err := client.ListIssueComments(ctx, "myorg", "myrepo", 3)
	require.NoError(t, err)
	require.Len(t, comments, 2)

	assert.Equal(t, 100, comments[0].ID)
	assert.Equal(t, "First comment", comments[0].Body)
	assert.Equal(t, "alice", comments[0].Author)
	assert.Equal(t, "2024-01-01T00:00:00Z", comments[0].CreatedAt)
	// Verify HTMLURL construction
	assert.Contains(t, comments[0].HTMLURL, "/-/issues/3#note_100")

	assert.Equal(t, 101, comments[1].ID)
	assert.Equal(t, "bob", comments[1].Author)
}

func TestListIssueComments_PaginationLimit(t *testing.T) {
	client, mux := setupTest(t)
	pages := 0

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/3/notes", func(w http.ResponseWriter, r *http.Request) {
		pages++
		notes := make([]map[string]any, 100)
		for i := range notes {
			notes[i] = map[string]any{
				"id":         pages*100 + i,
				"body":       "note",
				"created_at": "2024-01-01T00:00:00Z",
				"author":     map[string]string{"username": "alice"},
			}
		}
		writeJSON(t, w, http.StatusOK, notes)
	})

	comments, err := client.ListIssueComments(context.Background(), "myorg", "myrepo", 3)
	require.ErrorIs(t, err, forge.ErrPaginationLimit)
	assert.Nil(t, comments)
	assert.Equal(t, 100, pages)
}

func TestCreateIssueComment(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/3/notes", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "Hello world", body["body"])

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"id":         200,
			"body":       "Hello world",
			"created_at": "2024-03-01T12:00:00Z",
			"author":     map[string]string{"username": "botuser"},
		})
	})

	comment, err := client.CreateIssueComment(ctx, "myorg", "myrepo", 3, "Hello world")
	require.NoError(t, err)
	assert.Equal(t, 200, comment.ID)
	assert.Equal(t, "Hello world", comment.Body)
	assert.Equal(t, "botuser", comment.Author)
	assert.Contains(t, comment.HTMLURL, "/-/issues/3#note_200")
}

func TestUpdateIssueComment(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// Register handler for listing open issues (the note-scan approach)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"iid": 1},
			{"iid": 2},
		})
	})

	// Note 500 is on issue 2 -- issue 1 returns 404, issue 2 returns 200
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/1/notes/500", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 Not Found"})
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/2/notes/500", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "Updated body", body["body"])
		writeJSON(t, w, http.StatusOK, map[string]any{"id": 500, "body": "Updated body"})
	})

	err := client.UpdateIssueComment(ctx, "myorg", "myrepo", 500, "Updated body")
	require.NoError(t, err)
}

// TestGetNoteOnParent_UsesExplicitParentDirectly guards against the
// api-contract regression where a note's actual parent type differs from
// the invocation context: the client defaults to the "issues" noteTarget,
// but the requested note lives on a merge request. GetNoteOnParent must
// address the merge_requests path directly from the explicit parentType
// and parentIID, without scanning (an issues-list scan would both miss
// the note and risk the 30s playback timeout on large projects).
func TestGetNoteOnParent_UsesExplicitParentDirectly(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/7/notes/321", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"id":         321,
			"body":       "playback-current: 2",
			"created_at": "2024-03-01T12:00:00Z",
			"author":     map[string]string{"username": "botuser"},
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("GetNoteOnParent must not scan issues when the parent is already known")
	})

	comment, err := client.GetNoteOnParent(ctx, "myorg", "myrepo", "merge_requests", 7, 321)
	require.NoError(t, err)
	assert.Equal(t, 321, comment.ID)
	assert.Equal(t, "playback-current: 2", comment.Body)
	assert.Equal(t, "botuser", comment.Author)
	assert.Contains(t, comment.HTMLURL, "/-/merge_requests/7#note_321")
}

func TestGetNoteOnParent_RejectsInvalidParentType(t *testing.T) {
	client, _ := setupTest(t)
	_, err := client.GetNoteOnParent(context.Background(), "myorg", "myrepo", "snippets", 1, 1)
	require.Error(t, err)
}

// TestGetNoteOnParent_DecodeError guards the fetchNoteDirect decode-error
// branch: a malformed note body must surface as an error rather than a
// zero-value comment.
func TestGetNoteOnParent_DecodeError(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/7/notes/321", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{not valid json")
	})

	_, err := client.GetNoteOnParent(context.Background(), "myorg", "myrepo", "merge_requests", 7, 321)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode note")
}

// TestUpdateNoteOnParent_UsesExplicitParentDirectly is UpdateNoteOnParent's
// counterpart to TestGetNoteOnParent_UsesExplicitParentDirectly.
func TestUpdateNoteOnParent_UsesExplicitParentDirectly(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/7/notes/321", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "playback-current: 3", body["body"])
		writeJSON(t, w, http.StatusOK, map[string]any{"id": 321, "body": "playback-current: 3"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("UpdateNoteOnParent must not scan issues when the parent is already known")
	})

	err := client.UpdateNoteOnParent(ctx, "myorg", "myrepo", "merge_requests", 7, 321, "playback-current: 3")
	require.NoError(t, err)
}

func TestUpdateNoteOnParent_RejectsInvalidParentType(t *testing.T) {
	client, _ := setupTest(t)
	err := client.UpdateNoteOnParent(context.Background(), "myorg", "myrepo", "snippets", 1, 1, "x")
	require.Error(t, err)
}

func TestDeleteIssueComment(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// Listing open issues returns one issue
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"iid": 10},
		})
	})

	// The note exists on issue 10
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/10/notes/600", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeleteIssueComment(ctx, "myorg", "myrepo", 600)
	require.NoError(t, err)
}

func TestMinimizeComment(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	err := client.MinimizeComment(ctx, "myorg", "myrepo")
	require.ErrorIs(t, err, forge.ErrNotSupported)
}

func TestListCommentMinimizedStates(t *testing.T) {
	client, _ := setupTest(t)

	states, err := client.ListCommentMinimizedStates(context.Background(), "myorg", "myrepo", 1)
	require.ErrorIs(t, err, forge.ErrNotSupported)
	require.Nil(t, states)
}

func TestListPullRequestReviewThreads_APIError(t *testing.T) {
	client, _ := setupTest(t)

	_, err := client.ListPullRequestReviewThreads(context.Background(), "myorg", "myrepo", 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list discussions for !42 page 1")
}

// ---------------------------------------------------------------------------
// mr.go tests
// ---------------------------------------------------------------------------

func TestCreateChangeProposal(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "feature-branch", body["source_branch"])
		assert.Equal(t, "main", body["target_branch"])
		assert.Equal(t, "New feature", body["title"])
		assert.Equal(t, "Feature description", body["description"])

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"iid":           99,
			"title":         "New feature",
			"web_url":       "https://gitlab.com/myorg/myrepo/-/merge_requests/99",
			"source_branch": "feature-branch",
			"target_branch": "main",
		})
	})

	cp, err := client.CreateChangeProposal(ctx, "myorg", "myrepo", "New feature", "Feature description", "feature-branch", "main")
	require.NoError(t, err)
	assert.Equal(t, 99, cp.Number)
	assert.Equal(t, "New feature", cp.Title)
	assert.Equal(t, "https://gitlab.com/myorg/myrepo/-/merge_requests/99", cp.URL)
	assert.Equal(t, "feature-branch", cp.Head)
	assert.Equal(t, "main", cp.Base)
}

func TestListRepoPullRequests(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "opened", r.URL.Query().Get("state"))
		assert.Equal(t, "100", r.URL.Query().Get("per_page"))

		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"iid":               1,
				"title":             "MR One",
				"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/1",
				"source_branch":     "branch-1",
				"target_branch":     "main",
				"source_project_id": 5,
				"target_project_id": 5,
			},
			{
				"iid":               2,
				"title":             "MR Two",
				"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/2",
				"source_branch":     "branch-2",
				"target_branch":     "main",
				"source_project_id": 9,
				"target_project_id": 5,
			},
		})
	})

	mux.HandleFunc("/api/v4/projects/9", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"path_with_namespace": "contributor/myrepo",
		})
	})

	mrs, err := client.ListRepoPullRequests(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	require.Len(t, mrs, 2)
	assert.Equal(t, "MR One", mrs[0].Title)
	assert.Equal(t, "branch-1", mrs[0].Head)
	assert.Equal(t, "myorg/myrepo", mrs[0].HeadRepo, "same source/target project id means the head lives in this repo")
	assert.Equal(t, "MR Two", mrs[1].Title)
	assert.Equal(t, "contributor/myrepo", mrs[1].HeadRepo, "differing source project id means the head lives in a fork, resolved to its owner/repo path")
}

func TestListRepoPullRequests_ForkProjectLookupEmptyPath(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"iid":               2,
				"title":             "MR Two",
				"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/2",
				"source_branch":     "branch-2",
				"target_branch":     "main",
				"source_project_id": 9,
				"target_project_id": 5,
			},
		})
	})

	mux.HandleFunc("/api/v4/projects/9", func(w http.ResponseWriter, r *http.Request) {
		// A 200 response that decodes successfully but omits
		// path_with_namespace must not be treated as a resolved (empty)
		// HeadRepo — it must fail closed like a decode/get error would.
		writeJSON(t, w, http.StatusOK, map[string]any{})
	})

	mrs, err := client.ListRepoPullRequests(ctx, "myorg", "myrepo")
	require.Error(t, err)
	assert.Nil(t, mrs)
}

func TestListRepoPullRequests_UnreadableForkSource(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{name: "not found", status: http.StatusNotFound, message: "404 Project Not Found"},
		{name: "forbidden", status: http.StatusForbidden, message: "403 Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mux := setupTest(t)
			ctx := context.Background()

			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, http.StatusOK, []map[string]any{
					{
						"iid":               1,
						"title":             "Readable fork",
						"source_branch":     "branch-1",
						"target_branch":     "main",
						"source_project_id": 9,
						"target_project_id": 5,
					},
					{
						"iid":               2,
						"title":             "Private fork",
						"source_branch":     "branch-2",
						"target_branch":     "main",
						"source_project_id": 7,
						"target_project_id": 5,
					},
					{
						"iid":               3,
						"title":             "Private fork again",
						"source_branch":     "branch-3",
						"target_branch":     "main",
						"source_project_id": 7,
						"target_project_id": 5,
					},
				})
			})
			mux.HandleFunc("/api/v4/projects/9", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, http.StatusOK, map[string]any{"path_with_namespace": "contributor/myrepo"})
			})
			unreadableLookups := 0
			mux.HandleFunc("/api/v4/projects/7", func(w http.ResponseWriter, r *http.Request) {
				unreadableLookups++
				writeJSON(t, w, tc.status, map[string]string{"message": tc.message})
			})

			mrs, err := client.ListRepoPullRequests(ctx, "myorg", "myrepo")
			require.NoError(t, err, "one unreadable fork must not fail the whole listing")
			require.Len(t, mrs, 3)
			assert.Equal(t, "contributor/myrepo", mrs[0].HeadRepo)
			assert.Equal(t, 2, mrs[1].Number)
			assert.Equal(t, "branch-2", mrs[1].Head)
			assert.Empty(t, mrs[1].HeadRepo, "an unreadable fork's head repo is unknown, so it can't match any project")
			assert.Empty(t, mrs[2].HeadRepo)
			assert.Equal(t, 1, unreadableLookups, "the failed lookup is cached per source project")
		})
	}
}

func TestListRepoPullRequests_ForkSourceLookupServerError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"iid":               2,
				"source_branch":     "branch-2",
				"target_branch":     "main",
				"source_project_id": 7,
				"target_project_id": 5,
			},
		})
	})
	mux.HandleFunc("/api/v4/projects/7", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "boom"})
	})

	mrs, err := client.ListRepoPullRequests(ctx, "myorg", "myrepo")
	require.Error(t, err, "only not-found and forbidden are treated as an unreadable fork")
	assert.Nil(t, mrs)
	assert.Contains(t, err.Error(), "resolve source project 7 for merge request !2")
}

func TestListRepoPullRequests_Author(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"iid":           1,
				"title":         "MR One",
				"web_url":       "https://gitlab.com/myorg/myrepo/-/merge_requests/1",
				"source_branch": "branch-1",
				"target_branch": "main",
				"author":        map[string]any{"username": "alice"},
			},
		})
	})

	mrs, err := client.ListRepoPullRequests(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	require.Len(t, mrs, 1)
	assert.Equal(t, "alice", mrs[0].Author)
}

func TestCloseChangeProposal(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5, "state": "closed"})
	})

	err := client.CloseChangeProposal(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
}

func TestAddMergeRequestLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "fullsend-no-fix", body["add_labels"])
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5, "labels": []string{"fullsend-no-fix"}})
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.NoError(t, err)
}

func TestAddMergeRequestLabels_EmptyLabels(t *testing.T) {
	client, _ := setupTest(t)

	// No labels means no API call, even with no handler registered.
	require.NoError(t, client.AddMergeRequestLabels(context.Background(), "myorg", "myrepo", 5))
}

func TestAddMergeRequestLabels_MultipleLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "bug,new", body["add_labels"])
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5, "labels": []string{"bug", "new"}})
	})

	require.NoError(t, client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "bug", "new"))
}

func TestAddMergeRequestLabels_DroppedLabel(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// GitLab answers 200 but omits a label the credential may not create.
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5, "labels": []string{}})
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `label "fullsend-no-fix" was not applied`)
}

func TestAddMergeRequestLabels_NoContent(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// A 204 leaves no body to verify against, so the apply cannot be
	// confirmed and must not report success.
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot verify label application")
}

func TestAddMergeRequestLabels_MissingLabelsField(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// A 200 whose body omits labels cannot confirm the apply.
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5})
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot verify label application")
}

func TestAddMergeRequestLabels_NullLabels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5, "labels": nil})
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot verify label application")
}

func TestAddMergeRequestLabels_EmptyBody(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot verify label application")
}

func TestAddMergeRequestLabels_MalformedResponse(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not json"))
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode labels for merge request !5")
}

func TestAddIssueLabels_IgnoresUnreadableResponse(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// Issue-label adds do not inspect the body, so a non-JSON 2xx cannot
	// turn an applied label into an error.
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/issues/5", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not json"))
	})

	require.NoError(t, client.AddIssueLabels(ctx, "myorg", "myrepo", 5, "ready-for-triage"))
}

func TestAddMergeRequestLabels_ObjectLabelFormat(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// Older GitLab responses carry labels as objects with a title field.
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":    5,
			"labels": []map[string]string{{"title": "fullsend-no-fix"}},
		})
	})

	require.NoError(t, client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix"))
}

func TestAddMergeRequestLabels_APIError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]any{"message": "403 Forbidden"})
	})

	err := client.AddMergeRequestLabels(ctx, "myorg", "myrepo", 5, "fullsend-no-fix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "add labels to merge request !5")
}

func TestGetPullRequestHeadSHA(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"sha": "abc123def456",
		})
	})

	sha, err := client.GetPullRequestHeadSHA(ctx, "myorg", "myrepo", 10)
	require.NoError(t, err)
	assert.Equal(t, "abc123def456", sha)
}

func TestListPullRequestFiles(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/diffs", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"old_path": "old.go", "new_path": "new.go"},
			{"old_path": "same.go", "new_path": "same.go"},
		})
	})

	files, err := client.ListPullRequestFiles(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	require.Len(t, files, 2)
	assert.Equal(t, "new.go", files[0])
	assert.Equal(t, "same.go", files[1])
}

func TestListPullRequestCommits(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/commits", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		// GitLab reports newest first.
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"id": "second"},
			{"id": "first"},
		})
	})

	shas, err := client.ListPullRequestCommits(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "second"}, shas, "must be reversed to oldest first")
}

func TestListPullRequestCommits_Errors(t *testing.T) {
	t.Run("request error", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/commits", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "boom"})
		})

		_, err := client.ListPullRequestCommits(context.Background(), "myorg", "myrepo", 5)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list merge request commits page 1")
	})

	t.Run("decode error", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/commits", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("not json"))
		})

		_, err := client.ListPullRequestCommits(context.Background(), "myorg", "myrepo", 5)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode merge request commits page 1")
	})
}

func TestListPullRequestFileDiffs(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/diffs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"new_path": "file.go",
				"diff":     "@@ -1,3 +1,4 @@\n+new line\n",
			},
			{
				"new_path": "other.go",
				"diff":     "@@ -10,2 +10,3 @@\n+another\n",
			},
		})
	})

	diffs, err := client.ListPullRequestFileDiffs(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	require.Len(t, diffs, 2)
	assert.Equal(t, "file.go", diffs[0].Path)
	assert.Contains(t, diffs[0].Patch, "+new line")
	assert.Equal(t, "other.go", diffs[1].Path)
}

func TestListPullRequestFileDiffs_NormalizesStatusAndRenamePath(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/diffs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"new_path": "added.go", "new_file": true, "diff": "@@ -0,0 +1 @@\n+new"},
			{"old_path": "removed.go", "new_path": "removed.go", "deleted_file": true, "diff": "@@ -1 +0,0 @@\n-old"},
			{"old_path": "old.go", "new_path": "new.go", "renamed_file": true, "diff": "@@ -1 +1 @@\n-old\n+new"},
			{"new_path": "modified.go", "diff": "@@ -1 +1 @@\n-old\n+new"},
		})
	})

	diffs, err := client.ListPullRequestFileDiffs(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	require.Len(t, diffs, 4)
	assert.Equal(t, "added", diffs[0].Status)
	assert.Equal(t, "removed", diffs[1].Status)
	assert.Equal(t, "renamed", diffs[2].Status)
	assert.Equal(t, "old.go", diffs[2].PreviousPath)
	assert.Equal(t, "modified", diffs[3].Status)
	assert.Empty(t, diffs[3].PreviousPath)
}

func TestListPullRequestFileDiffs_ReturnsAvailableFilesWithPaginationError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5/diffs", func(w http.ResponseWriter, r *http.Request) {
		files := make([]map[string]any, 100)
		for i := range files {
			files[i] = map[string]any{"new_path": "file-" + strconv.Itoa(i), "diff": "@@ -1 +1 @@\n-old\n+new"}
		}
		writeJSON(t, w, http.StatusOK, files)
	})

	diffs, err := client.ListPullRequestFileDiffs(ctx, "myorg", "myrepo", 5)
	require.ErrorIs(t, err, forge.ErrDiffListingTruncated)
	assert.Len(t, diffs, 10000)
}

func TestMergeChangeProposal(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/15/merge", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 15, "state": "merged"})
	})

	err := client.MergeChangeProposal(ctx, "myorg", "myrepo", 15)
	require.NoError(t, err)
}

func TestUpdatePullRequestBranch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/20/rebase", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		writeJSON(t, w, http.StatusAccepted, map[string]any{"rebase_in_progress": true})
	})

	err := client.UpdatePullRequestBranch(ctx, "myorg", "myrepo", 20)
	require.NoError(t, err)
}

func TestCreatePullRequestReview_Approve(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	approved := false
	var approveBody map[string]string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		readJSONBody(t, r, &approveBody)
		approved = true
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 30})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.NoError(t, err)
	assert.True(t, approved, "approve endpoint should have been called")
	assert.Equal(t, "sha123", approveBody["sha"], "commitSHA should be passed as sha parameter")
}

func TestCreatePullRequestReview_ApproveWithBody(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var approvedCalled, noteCalled bool
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approvedCalled = true
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 30})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		noteCalled = true
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Equal(t, "LGTM!", body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1, "body": "LGTM!"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", nil)
	require.NoError(t, err)
	assert.True(t, approvedCalled)
	assert.True(t, noteCalled)
}

func TestCreatePullRequestReview_Comment(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes), "body": body["body"]})
	})

	// No MR endpoint is registered, so fetching diff_refs fails and the
	// line-level finding falls back to a general note.
	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "Review body", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 2)
	assert.Equal(t, "Review body", notes[0])
	assert.Contains(t, notes[1], "`main.go:10`")
	assert.Contains(t, notes[1], "Fix this")
	for _, note := range notes {
		assert.NotContains(t, note, requestChangesMarker)
	}
}

func TestCreatePullRequestReview_CommentWithFileLevel(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes), "body": body["body"]})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "readme.md", Line: 0, Body: "File-level comment"},
	})
	require.NoError(t, err)
	// No main body, so only the inline comment
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`readme.md`")
	assert.Contains(t, notes[0], "File-level comment")
	// Should NOT contain a line number
	assert.NotContains(t, notes[0], "readme.md:0")
}

func mockMRDiffRefs(t *testing.T, mux *http.ServeMux, headSHA string) {
	t.Helper()
	mockMRDiffRefsFull(t, mux, "base-sha", "start-sha", headSHA)
}

func mockMRDiffRefsFull(t *testing.T, mux *http.ServeMux, baseSHA, startSHA, headSHA string) {
	t.Helper()
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid": 30,
			"sha": headSHA,
			"diff_refs": map[string]string{
				"base_sha":  baseSHA,
				"start_sha": startSHA,
				"head_sha":  headSHA,
			},
		})
	})
}

type capturedDiscussion struct {
	Body     string `json:"body"`
	Position struct {
		BaseSHA      string `json:"base_sha"`
		StartSHA     string `json:"start_sha"`
		HeadSHA      string `json:"head_sha"`
		PositionType string `json:"position_type"`
		NewPath      string `json:"new_path"`
		OldPath      string `json:"old_path"`
		NewLine      int    `json:"new_line"`
	} `json:"position"`
}

func TestCreatePullRequestReview_Comment_PositionedDiscussion(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	var discussions []capturedDiscussion
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var d capturedDiscussion
		readJSONBody(t, r, &d)
		discussions = append(discussions, d)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": "abc"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "Review body", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1, "review body stays a general note; the finding must not fall back to notes")
	assert.Equal(t, "Review body", notes[0])
	require.Len(t, discussions, 1)
	assert.Equal(t, "Fix this", discussions[0].Body)
	assert.Equal(t, "text", discussions[0].Position.PositionType)
	assert.Equal(t, "main.go", discussions[0].Position.NewPath)
	assert.Equal(t, "main.go", discussions[0].Position.OldPath)
	assert.Equal(t, 10, discussions[0].Position.NewLine)
	assert.Equal(t, "base-sha", discussions[0].Position.BaseSHA)
	assert.Equal(t, "start-sha", discussions[0].Position.StartSHA)
	assert.Equal(t, "sha123", discussions[0].Position.HeadSHA)
}

func TestCreatePullRequestReview_Comment_EmptyCommitSHAStillPositions(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "current-head")

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("line-level comment must not fall back to notes when diff_refs are complete and commitSHA is empty")
	})

	var discussions []capturedDiscussion
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		var d capturedDiscussion
		readJSONBody(t, r, &d)
		discussions = append(discussions, d)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": "abc"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, discussions, 1)
	assert.Equal(t, "current-head", discussions[0].Position.HeadSHA)
}

func TestCreatePullRequestReview_Comment_SHACaseInsensitive(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "ABC123def")

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("matching SHAs that differ only by case must still position")
	})

	var discussions int
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		discussions++
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": "abc"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "abc123DEF", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, discussions)
}

func TestCreatePullRequestReview_Comment_StaleHeadFallsBackToNote(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "newer-head")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("stale head_sha must not create a positioned discussion")
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "reviewed-sha", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`main.go:10`")
	assert.Contains(t, notes[0], "Fix this")
}

func TestCreatePullRequestReview_Comment_DiffRefsDecodeErrorFallsBackToNote(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{not-json"))
	})

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	logBuf := captureLog(t)

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`main.go:10`")
	assert.Contains(t, logBuf.String(), "diff refs failed, falling back to notes")
}

func TestCreatePullRequestReview_Comment_IncompleteDiffRefsFallsBackToNote(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefsFull(t, mux, "base-sha", "", "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("incomplete diff_refs must not create a positioned discussion")
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`main.go:10`")
}

func TestCreatePullRequestReview_Comment_DiscussionErrorFallsBackToNote(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusBadRequest, map[string]string{
			"message": "line is not a valid diff position",
		})
	})

	logBuf := captureLog(t)

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`main.go:10`")
	assert.Contains(t, notes[0], "Fix this")
	assert.Empty(t, logBuf.String(), "a 400 position rejection is the expected fallback and must stay silent")
}

// TestCreatePullRequestReview_Comment_UnexpectedErrorFallsBackToNoteAndLogs
// verifies that any Discussions API failure other than the expected 400
// position rejection still falls back to the note path but is logged,
// including non-transient 4xx such as 401/403/429.
func TestCreatePullRequestReview_Comment_UnexpectedErrorFallsBackToNoteAndLogs(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			testUnexpectedDiscussionErrorLogs(t, status)
		})
	}
}

func testUnexpectedDiscussionErrorLogs(t *testing.T, status int) {
	t.Helper()
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, status, map[string]string{
			"message": "unexpected error",
		})
	})

	logBuf := captureLog(t)

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`main.go:10`")
	assert.Contains(t, logBuf.String(), "falling back to note")
	assert.Contains(t, logBuf.String(), `"main.go":10`)
}

// TestCreatePullRequestReview_Comment_TransportErrorFallsBackToNoteAndLogs
// covers the non-APIError side of the silence check: a dropped connection
// is not the expected 400 and must be logged.
func TestCreatePullRequestReview_Comment_TransportErrorFallsBackToNoteAndLogs(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler) // drops the connection without a response
	})

	logBuf := captureLog(t)

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, logBuf.String(), "post diff discussion")
	assert.Contains(t, logBuf.String(), "falling back to note")
}

// TestCreatePullRequestReview_Comment_DiffRefsServerErrorFallsBackToNoteAndLogs
// verifies an HTTP failure (not only a decode error) fetching diff refs
// is logged before every inline comment falls back to a note.
func TestCreatePullRequestReview_Comment_DiffRefsServerErrorFallsBackToNoteAndLogs(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "internal error"})
	})

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	logBuf := captureLog(t)

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, logBuf.String(), "diff refs failed, falling back to notes")
}

// TestCreatePullRequestReview_Comment_LogEscapesServerText verifies a
// GitLab error message with an embedded newline stays on one log line.
func TestCreatePullRequestReview_Comment_LogEscapesServerText(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{"message": "denied\n2026/01/01 00:00:00 forged entry"})
	})

	logBuf := captureLog(t)

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.NoError(t, err)
	out := strings.TrimSuffix(logBuf.String(), "\n")
	assert.NotContains(t, out, "\n", "server-controlled text must not split the log line")
	assert.Contains(t, out, `denied\n2026`)
}

// captureLog redirects the process-global logger for the rest of the test
// and restores it on cleanup. Tests using it must not call t.Parallel.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func TestCreatePullRequestReview_Comment_MixedPositionedAndFileLevel(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	var discussions []capturedDiscussion
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		var d capturedDiscussion
		readJSONBody(t, r, &d)
		discussions = append(discussions, d)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": "abc"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "line-level"},
		{Path: "readme.md", Line: 0, Body: "file-level"},
	})
	require.NoError(t, err)
	require.Len(t, discussions, 1)
	assert.Equal(t, "line-level", discussions[0].Body)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "`readme.md`")
	assert.Contains(t, notes[0], "file-level")
	assert.NotContains(t, notes[0], "readme.md:0")
}

func TestCreatePullRequestReview_Comment_FileLevelDoesNotFetchDiffRefs(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("file-level comments must not fetch diff_refs")
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("file-level comments must not create discussions")
	})

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "readme.md", Line: 0, Body: "File-level comment"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
}

func TestCreatePullRequestReview_Comment_NoteFallbackFailure(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusBadRequest, map[string]string{"message": "invalid position"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "boom"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "COMMENT", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "Fix this"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "post inline comment")
}

func TestCreatePullRequestReview_RequestChanges_PositionedDiscussion(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mockMRDiffRefs(t, mux, "sha123")

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	var discussions []capturedDiscussion
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		var d capturedDiscussion
		readJSONBody(t, r, &d)
		discussions = append(discussions, d)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": "abc"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "REQUEST_CHANGES", "Please fix", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 4, Body: "off-by-one"},
	})
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], requestChangesMarker)
	assert.Contains(t, notes[0], "Please fix")
	require.Len(t, discussions, 1)
	assert.Equal(t, "off-by-one", discussions[0].Body)
	assert.Equal(t, 4, discussions[0].Position.NewLine)
}

func TestMRDiffRefsUsable(t *testing.T) {
	complete := &mrDiffRefs{BaseSHA: "b", StartSHA: "s", HeadSHA: "h"}
	assert.True(t, complete.usable(""))
	assert.True(t, complete.usable("h"))
	assert.True(t, complete.usable("H"))
	assert.False(t, complete.usable("other"))
	assert.False(t, (*mrDiffRefs)(nil).usable("h"))
	assert.False(t, (&mrDiffRefs{BaseSHA: "b", HeadSHA: "h"}).usable("h"))
	assert.False(t, (&mrDiffRefs{StartSHA: "s", HeadSHA: "h"}).usable("h"))
	assert.False(t, (&mrDiffRefs{BaseSHA: "b", StartSHA: "s"}).usable(""))
}

func TestCreatePullRequestReview_Approve_PositionedDiscussion(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]string{"username": "review-bot"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":               30,
			"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/30",
			"sha":               "sha123",
			"source_branch":     "feature",
			"target_branch":     "main",
			"author":            map[string]any{"id": 1, "username": "human-author"},
			"source_project_id": 100,
			"target_project_id": 100,
			"diff_refs": map[string]string{
				"base_sha":  "base-sha",
				"start_sha": "start-sha",
				"head_sha":  "sha123",
			},
		})
	})

	approved := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approved = true
		writeJSON(t, w, http.StatusOK, map[string]any{"iid": 30})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("line-level finding on APPROVE must be a discussion, not a note")
	})

	var discussions []capturedDiscussion
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/discussions", func(w http.ResponseWriter, r *http.Request) {
		var d capturedDiscussion
		readJSONBody(t, r, &d)
		discussions = append(discussions, d)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": "abc"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "nit"},
	})
	require.NoError(t, err)
	assert.True(t, approved)
	require.Len(t, discussions, 1)
	assert.Equal(t, "nit", discussions[0].Body)
}

func TestCreatePullRequestReview_InvalidEvent(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "INVALID", "", "", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid event")
}

func TestListPullRequestReviews(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"approved_by": []map[string]any{
				{"user": map[string]any{"id": 42, "username": "approver1"}},
				{"user": map[string]any{"id": 99, "username": "approver2"}},
			},
		})
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/notes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"id":         300,
				"body":       "Looks good",
				"system":     false,
				"created_at": "2024-02-01T00:00:00Z",
				"author":     map[string]any{"id": 50, "username": "commenter"},
			},
			{
				"id":         301,
				"body":       "assigned to @someone",
				"system":     true,
				"created_at": "2024-02-02T00:00:00Z",
				"author":     map[string]any{"id": 0, "username": "system"},
			},
		})
	})

	reviews, err := client.ListPullRequestReviews(ctx, "myorg", "myrepo", 10)
	require.NoError(t, err)

	// 2 approvers + 1 non-system note = 3 reviews
	require.Len(t, reviews, 3)

	// Approvals come first (IDs are negated user IDs to avoid collision with note IDs)
	assert.Equal(t, "APPROVED", reviews[0].State)
	assert.Equal(t, "approver1", reviews[0].User)
	assert.Equal(t, -42, reviews[0].ID)
	assert.Equal(t, "APPROVED", reviews[1].State)
	assert.Equal(t, "approver2", reviews[1].User)
	assert.Equal(t, -99, reviews[1].ID)

	// Then comments (system notes are skipped)
	assert.Equal(t, "COMMENTED", reviews[2].State)
	assert.Equal(t, "commenter", reviews[2].User)
	assert.Equal(t, "Looks good", reviews[2].Body)
}

func TestListPullRequestReviews_ChangesRequested(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"approved_by": []map[string]any{}})
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/notes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"id":         400,
				"body":       requestChangesMarker + "\n\nPlease fix the error handling",
				"system":     false,
				"created_at": "2024-03-01T00:00:00Z",
				"author":     map[string]any{"id": 50, "username": "reviewer"},
			},
			{
				"id":         401,
				"body":       "Regular comment",
				"system":     false,
				"created_at": "2024-03-02T00:00:00Z",
				"author":     map[string]any{"id": 51, "username": "commenter"},
			},
		})
	})

	reviews, err := client.ListPullRequestReviews(ctx, "myorg", "myrepo", 10)
	require.NoError(t, err)
	require.Len(t, reviews, 2)
	assert.Equal(t, "CHANGES_REQUESTED", reviews[0].State)
	assert.Equal(t, "COMMENTED", reviews[1].State)
}

func TestDismissPullRequestReview(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"approved_by": []map[string]any{
				{"user": map[string]any{"id": 42, "username": "botuser"}},
			},
		})
	})

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"username": "botuser"})
	})

	unapproved := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/unapprove", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		unapproved = true
		writeJSON(t, w, http.StatusCreated, map[string]any{})
	})

	notePosted := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/notes", func(w http.ResponseWriter, r *http.Request) {
		notePosted = true
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.Contains(t, body["body"], "Review dismissed:")
		assert.Contains(t, body["body"], "outdated")
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})

	err := client.DismissPullRequestReview(ctx, "myorg", "myrepo", 10, -42, "outdated")
	require.NoError(t, err)
	assert.True(t, unapproved)
	assert.True(t, notePosted)
}

func TestDismissPullRequestReview_NonApproval_NoMarker(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"approved_by": []map[string]any{
				{"user": map[string]any{"id": 99, "username": "someone"}},
			},
		})
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/notes/42", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(t, w, http.StatusOK, map[string]string{"body": "just a comment"})
			return
		}
		t.Fatal("should not update a note without the marker")
	})

	err := client.DismissPullRequestReview(ctx, "myorg", "myrepo", 10, 42, "")
	require.NoError(t, err)
}

func TestDismissPullRequestReview_RequestChangesNote(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"approved_by": []map[string]any{}})
	})

	var updatedBody string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/notes/42", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(t, w, http.StatusOK, map[string]string{
				"body": requestChangesMarker + "\n\nPlease fix this",
			})
			return
		}
		var body map[string]string
		readJSONBody(t, r, &body)
		updatedBody = body["body"]
		writeJSON(t, w, http.StatusOK, map[string]any{"id": 42})
	})

	err := client.DismissPullRequestReview(ctx, "myorg", "myrepo", 10, 42, "superseded")
	require.NoError(t, err)
	assert.Contains(t, updatedBody, dismissedMarker)
	assert.NotContains(t, updatedBody, requestChangesMarker)
	assert.Contains(t, updatedBody, "superseded")
}

// ---------------------------------------------------------------------------
// ci.go tests
// ---------------------------------------------------------------------------

func TestGetAuthenticatedUser(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "test-token", r.Header.Get("PRIVATE-TOKEN"))
		writeJSON(t, w, http.StatusOK, map[string]string{"username": "testbot"})
	})

	username, err := client.GetAuthenticatedUser(ctx)
	require.NoError(t, err)
	assert.Equal(t, "testbot", username)
}

func TestGetAuthenticatedUserIdentity(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]string{
			"name":  "Test Bot",
			"email": "bot@example.com",
		})
	})

	identity, err := client.GetAuthenticatedUserIdentity(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Test Bot", identity.Name)
	assert.Equal(t, "bot@example.com", identity.Email)
}

func TestGetTokenScopes(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	scopes, err := client.GetTokenScopes(ctx)
	require.NoError(t, err)
	assert.Nil(t, scopes)
}

func TestIsInstallationToken(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	isInstall, err := client.IsInstallationToken(ctx)
	require.NoError(t, err)
	assert.False(t, isInstall)
}

func TestCreateRepoSecret(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "MY_SECRET", body["key"])
		assert.Equal(t, "s3cr3t", body["value"])
		assert.Equal(t, true, body["protected"])
		assert.Equal(t, true, body["masked"])
		assert.Equal(t, "env_var", body["variable_type"])

		writeJSON(t, w, http.StatusCreated, map[string]any{"key": "MY_SECRET"})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", "MY_SECRET", "s3cr3t")
	require.NoError(t, err)
}

func TestRepoSecretExists_True(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_SECRET", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]string{"key": "MY_SECRET"})
	})

	exists, err := client.RepoSecretExists(ctx, "myorg", "myrepo", "MY_SECRET")
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestRepoSecretExists_False(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MISSING", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	exists, err := client.RepoSecretExists(ctx, "myorg", "myrepo", "MISSING")
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestRepoSecretExists_UnexpectedStatus(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/BAD", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})

	_, err := client.RepoSecretExists(ctx, "myorg", "myrepo", "BAD")
	require.Error(t, err)
}

func TestDeleteRepoSecret(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_SECRET", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeleteRepoSecret(ctx, "myorg", "myrepo", "MY_SECRET")
	require.NoError(t, err)
}

// TestRepoSecretCleanup_DuplicateKeysAcrossScopes covers switching away
// from a credential whose key exists both with the wildcard scope and for a
// specific environment. GitLab answers an unscoped request with a conflict
// because the key is ambiguous, so the existence check and the deletion must
// both name the wildcard scope and leave the environment-specific variable.
func TestRepoSecretCleanup_DuplicateKeysAcrossScopes(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	wildcardPresent := true
	var deleted bool
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/DUP", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("filter[environment_scope]") != "*" {
			writeJSON(t, w, http.StatusConflict, map[string]string{"message": "409 Conflict: There are multiple variables with provided parameters. Please use 'filter[environment_scope]'"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			if !wildcardPresent {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(t, w, http.StatusOK, map[string]string{"key": "DUP", "environment_scope": "*"})
		case http.MethodDelete:
			deleted = true
			wildcardPresent = false
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})

	exists, err := client.RepoSecretExists(ctx, "myorg", "myrepo", "DUP")
	require.NoError(t, err)
	assert.True(t, exists)

	require.NoError(t, client.DeleteRepoSecret(ctx, "myorg", "myrepo", "DUP"))
	assert.True(t, deleted, "the scoped deletion must reach the handler")

	// Only the environment-specific variable remains, which is ignored.
	exists, err = client.RepoSecretExists(ctx, "myorg", "myrepo", "DUP")
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestDeleteRepoSecret_AlreadyGone(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/GONE", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	// Should be idempotent: 404 is not an error
	err := client.DeleteRepoSecret(ctx, "myorg", "myrepo", "GONE")
	require.NoError(t, err)
}

func TestCreateOrUpdateRepoVariable_Create(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "MY_VAR", body["key"])
		assert.Equal(t, "my-value", body["value"])
		assert.Equal(t, "env_var", body["variable_type"])

		writeJSON(t, w, http.StatusCreated, map[string]any{"key": "MY_VAR"})
	})

	err := client.CreateOrUpdateRepoVariable(ctx, "myorg", "myrepo", "MY_VAR", "my-value")
	require.NoError(t, err)
}

func TestCreateOrUpdateRepoVariable_UpdateOnConflict(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// POST returns 409 Conflict (variable already exists)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeJSON(t, w, http.StatusConflict, map[string]string{"message": "MY_VAR has already been taken"})
			return
		}
	})

	// Then it falls back to PUT
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_VAR", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "new-value", body["value"])
		writeJSON(t, w, http.StatusOK, map[string]any{"key": "MY_VAR", "value": "new-value"})
	})

	err := client.CreateOrUpdateRepoVariable(ctx, "myorg", "myrepo", "MY_VAR", "new-value")
	require.NoError(t, err)
}

func TestGetRepoVariable_Found(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_VAR", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]string{"key": "MY_VAR", "value": "hello"})
	})

	value, found, err := client.GetRepoVariable(ctx, "myorg", "myrepo", "MY_VAR")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "hello", value)
}

// A project variable is looked up by its wildcard scope, the one jobs without
// an environment see. GitLab answers 404 when the key exists only for a named
// environment scope, and returns the wildcard definition when several exist.
func TestGetRepoVariable_RestrictsToWildcardEnvironmentScope(t *testing.T) {
	scopes := map[string]string{"FULLSEND_OPENAI_AUDIENCE": "production"}
	handler := func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/myorg/myrepo/variables/")
		if r.URL.Query().Get("filter[environment_scope]") != "*" {
			// Without the filter GitLab does not say which scope it returns.
			writeJSON(t, w, http.StatusOK, map[string]string{"key": name, "value": "unfiltered", "environment_scope": scopes[name]})
			return
		}
		if scopes[name] != "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, map[string]string{"key": name, "value": "wildcard", "environment_scope": "*"})
	}

	t.Run("environment-only variable does not exist", func(t *testing.T) {
		client, mux := setupTest(t)
		handleTracked(t, mux, "/api/v4/projects/myorg%2Fmyrepo/variables/FULLSEND_OPENAI_AUDIENCE", handler)
		value, found, err := client.GetRepoVariable(context.Background(), "myorg", "myrepo", "FULLSEND_OPENAI_AUDIENCE")
		require.NoError(t, err)
		assert.False(t, found)
		assert.Empty(t, value)
	})
	t.Run("wildcard variable is returned", func(t *testing.T) {
		client, mux := setupTest(t)
		handleTracked(t, mux, "/api/v4/projects/myorg%2Fmyrepo/variables/PLAIN", handler)
		value, found, err := client.GetRepoVariable(context.Background(), "myorg", "myrepo", "PLAIN")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "wildcard", value)
	})
}

func TestGetRepoVariable_NotFound(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MISSING", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	value, found, err := client.GetRepoVariable(ctx, "myorg", "myrepo", "MISSING")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, "", value)
}

func TestListRepoVariables(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, []map[string]string{
			{"key": "VAR1", "value": "val1"},
			{"key": "VAR2", "value": "val2"},
		})
	})

	vars, err := client.ListRepoVariables(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"VAR1": "val1", "VAR2": "val2"}, vars)
}

func TestListGroupVariablesForTriggerSafety(t *testing.T) {
	client, mux := setupTest(t)
	calls := 0
	mux.HandleFunc("/api/v4/groups/myorg%2Fsubgroup/variables", func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "CI_PIPELINE_SOURCE", "value": "push"}})
	})
	vars, err := client.ListOrgVariables(context.Background(), "myorg/subgroup")
	require.NoError(t, err)
	require.Len(t, vars, 1)
	require.Equal(t, "CI_PIPELINE_SOURCE", vars[0].Name)
	require.Empty(t, vars[0].Value)
	require.NotNil(t, vars[0].NonBlank)
	require.True(t, *vars[0].NonBlank)
	require.Equal(t, 1, calls)
}

func TestListInheritedRepoVariablesUsesGroupVariables(t *testing.T) {
	client, mux := setupTest(t)
	handleTracked(t, mux, "/api/v4/groups/myorg/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_AUDIENCE", "value": "x"}})
	})
	handleTracked(t, mux, "/api/v4/admin/ci/variables", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	vars, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
	// The instance scope needs administrator access: the group variables
	// are still returned, and the instance stays unverified.
	require.Equal(t, []string{"instance"}, forge.UnverifiedScopes(err))
	require.Len(t, vars, 1)
	require.Equal(t, "FULLSEND_OPENAI_AUDIENCE", vars[0].Name)
	require.Empty(t, vars[0].Value)
	require.NotNil(t, vars[0].NonBlank)
	require.True(t, *vars[0].NonBlank)
}

func TestListInheritedRepoVariablesSkipsEnvironmentScopedGroupVariables(t *testing.T) {
	client, mux := setupTest(t)
	handleTracked(t, mux, "/api/v4/groups/myorg/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{
			{"key": "FULLSEND_OPENAI_AUDIENCE", "environment_scope": "production"},
			{"key": "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID", "environment_scope": "*"},
			{"key": "PLAIN"},
		})
	})
	handleTracked(t, mux, "/api/v4/admin/ci/variables", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	vars, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
	require.Equal(t, []string{"instance"}, forge.UnverifiedScopes(err))
	require.Equal(t, []forge.OrgVariable{
		{Name: "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID"},
		{Name: "PLAIN"},
	}, vars)
}

func TestListInheritedRepoVariablesNestedNamespaceAndInstance(t *testing.T) {
	client, mux := setupTest(t)
	handleTracked(t, mux, "/api/v4/groups/top/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_AUDIENCE"}, {"key": "SHARED"}})
	})
	handleTracked(t, mux, "/api/v4/groups/top%2Fsub/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID"}, {"key": "SHARED"}})
	})
	handleTracked(t, mux, "/api/v4/admin/ci/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_IDENTITY_PROVIDER_ID"}})
	})
	// owner holds the first path component; repo carries the rest.
	vars, err := client.ListInheritedRepoVariables(context.Background(), "top", "sub/proj")
	require.NoError(t, err)
	require.Equal(t, []forge.OrgVariable{
		{Name: "FULLSEND_OPENAI_AUDIENCE"},
		{Name: "SHARED"},
		{Name: "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID"},
		{Name: "FULLSEND_OPENAI_IDENTITY_PROVIDER_ID"},
	}, vars)
}

func TestListInheritedRepoVariablesAccessErrors(t *testing.T) {
	instanceAllowed := func(t *testing.T, mux *http.ServeMux) {
		handleTracked(t, mux, "/api/v4/admin/ci/variables", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, http.StatusOK, []map[string]string{})
		})
	}
	t.Run("verified personal namespace has no group variables", func(t *testing.T) {
		client, mux := setupTest(t)
		handleTracked(t, mux, "/api/v4/groups/alice/variables", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		handleTracked(t, mux, "/api/v4/namespaces/alice", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, http.StatusOK, map[string]string{"kind": "user"})
		})
		instanceAllowed(t, mux)
		vars, err := client.ListInheritedRepoVariables(context.Background(), "alice", "proj")
		require.NoError(t, err)
		require.Empty(t, vars)
	})
	t.Run("unverifiable not-found namespace is not assumed personal", func(t *testing.T) {
		for name, handler := range map[string]http.HandlerFunc{
			"group kind": func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, http.StatusOK, map[string]string{"kind": "group"})
			},
			"lookup fails": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		} {
			t.Run(name, func(t *testing.T) {
				client, mux := setupTest(t)
				handleTracked(t, mux, "/api/v4/groups/hidden/variables", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				})
				handleTracked(t, mux, "/api/v4/namespaces/hidden", handler)
				instanceAllowed(t, mux)
				_, err := client.ListInheritedRepoVariables(context.Background(), "hidden", "proj")
				require.Equal(t, []string{"group hidden"}, forge.UnverifiedScopes(err))
			})
		}
	})
	t.Run("forbidden group is reported as unverified", func(t *testing.T) {
		client, mux := setupTest(t)
		handleTracked(t, mux, "/api/v4/groups/myorg/variables", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		instanceAllowed(t, mux)
		vars, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "proj")
		require.Equal(t, []string{"group myorg"}, forge.UnverifiedScopes(err))
		require.Empty(t, vars)
	})
	t.Run("inaccessible parent does not hide a readable subgroup", func(t *testing.T) {
		client, mux := setupTest(t)
		handleTracked(t, mux, "/api/v4/groups/top/variables", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		handleTracked(t, mux, "/api/v4/groups/top%2Fsub/variables", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_AUDIENCE"}})
		})
		instanceAllowed(t, mux)
		vars, err := client.ListInheritedRepoVariables(context.Background(), "top", "sub/proj")
		require.Equal(t, []string{"group top"}, forge.UnverifiedScopes(err))
		require.Equal(t, []forge.OrgVariable{{Name: "FULLSEND_OPENAI_AUDIENCE"}}, vars)
	})
	t.Run("other group errors are fatal", func(t *testing.T) {
		client, mux := setupTest(t)
		handleTracked(t, mux, "/api/v4/groups/myorg/variables", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		_, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "proj")
		require.Error(t, err)
		require.Empty(t, forge.UnverifiedScopes(err))
	})
}

func TestListGroupVariablesErrors(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusOK} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client, mux := setupTest(t)
			calls := 0
			mux.HandleFunc("/api/v4/groups/myorg/variables", func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(status)
				_, _ = w.Write([]byte("invalid JSON"))
			})
			_, err := client.ListOrgVariables(context.Background(), "myorg")
			require.Error(t, err)
			require.Equal(t, 1, calls)
		})
	}
}

func TestListInstanceVariables(t *testing.T) {
	t.Run("lists names from the admin endpoint", func(t *testing.T) {
		client, mux := setupTest(t)
		calls := 0
		mux.HandleFunc("/api/v4/admin/ci/variables", func(w http.ResponseWriter, r *http.Request) {
			calls++
			assert.Equal(t, http.MethodGet, r.Method)
			writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "CI_PIPELINE_SOURCE", "value": "push"}})
		})
		vars, err := client.ListInstanceVariables(context.Background())
		require.NoError(t, err)
		require.Len(t, vars, 1)
		require.Equal(t, "CI_PIPELINE_SOURCE", vars[0].Name)
		require.Empty(t, vars[0].Value)
		require.NotNil(t, vars[0].NonBlank)
		require.True(t, *vars[0].NonBlank)
		require.Equal(t, 1, calls)
	})

	t.Run("forbidden without administrator access", func(t *testing.T) {
		client, mux := setupTest(t)
		calls := 0
		mux.HandleFunc("/api/v4/admin/ci/variables", func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusForbidden)
		})
		_, err := client.ListInstanceVariables(context.Background())
		require.ErrorIs(t, err, forge.ErrForbidden)
		require.Equal(t, 1, calls)
	})

	t.Run("gitlab.com has no instance variables to inspect", func(t *testing.T) {
		client, err := New("tok")
		require.NoError(t, err)
		vars, err := client.ListInstanceVariables(context.Background())
		require.NoError(t, err)
		require.Empty(t, vars)
	})
}

func TestListRepoVariables_WildcardScopeWinsOverEnvironmentScope(t *testing.T) {
	for name, order := range map[string][]string{
		"wildcard first": {"*", "production"},
		"scoped first":   {"production", "*"},
	} {
		t.Run(name, func(t *testing.T) {
			client, mux := setupTest(t)
			ctx := context.Background()

			handlerCalls := 0
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
				handlerCalls++
				vars := make([]map[string]string, 0, len(order))
				for _, scope := range order {
					vars = append(vars, map[string]string{
						"key":               forge.SecretTriggerToken,
						"value":             "value-for-" + scope,
						"environment_scope": scope,
					})
				}
				writeJSON(t, w, http.StatusOK, vars)
			})

			got, err := client.ListRepoVariables(ctx, "myorg", "myrepo")
			require.NoError(t, err)
			assert.Equal(t, 1, handlerCalls)
			assert.Equal(t, map[string]string{forge.SecretTriggerToken: "value-for-*"}, got)
		})
	}
}

func TestCreateRepoSecret_WebhookCredentialsRequireMasking(t *testing.T) {
	for _, name := range []string{forge.SecretTriggerToken, forge.SecretWebhookSecret, forge.SecretGitLabTriggerAccountToken, forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken, forge.SecretGitLabCoderToken, "FULLSEND_GITLAB_ROLE_REVIEWER_TOKEN", forge.SecretTraceSigningKey} {
		t.Run(name, func(t *testing.T) {
			client, mux := setupTest(t)
			ctx := context.Background()

			handlerCalls := 0
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
				handlerCalls++
				var body map[string]any
				readJSONBody(t, r, &body)
				assert.Equal(t, true, body["masked"], "must never send masked:false")
				writeJSON(t, w, http.StatusBadRequest, map[string]string{"message": "This variable can not be masked"})
			})

			err := client.CreateRepoSecret(ctx, "myorg", "myrepo", name, "abcdef0123456789")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "must not be stored unmasked")
			assert.Equal(t, 1, handlerCalls, "must not retry with masked:false")
		})
	}
}

func TestUpdateRepoSecret_WebhookCredentialsRequireMasking(t *testing.T) {
	for _, name := range []string{forge.SecretTriggerToken, forge.SecretWebhookSecret, forge.SecretGitLabTriggerAccountToken, forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken, forge.SecretGitLabCoderToken, "FULLSEND_GITLAB_ROLE_REVIEWER_TOKEN", forge.SecretTraceSigningKey} {
		t.Run(name, func(t *testing.T) {
			client, mux := setupTest(t)
			ctx := context.Background()

			postCalls := 0
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
				postCalls++
				writeJSON(t, w, http.StatusConflict, map[string]string{"message": name + " has already been taken"})
			})
			putCalls := 0
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/"+name, func(w http.ResponseWriter, r *http.Request) {
				putCalls++
				var body map[string]any
				readJSONBody(t, r, &body)
				assert.Equal(t, true, body["masked"], "must never send masked:false")
				writeJSON(t, w, http.StatusBadRequest, map[string]string{"message": "This variable can not be masked"})
			})

			err := client.CreateRepoSecret(ctx, "myorg", "myrepo", name, "abcdef0123456789")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "must not be stored unmasked")
			assert.Equal(t, 1, postCalls, "the initial create conflicts exactly once")
			assert.Equal(t, 1, putCalls, "must not retry with masked:false")
		})
	}
}

func TestListRepoVariables_Pagination(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	pageCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		pageCount++
		page := r.URL.Query().Get("page")

		if page == "1" {
			// Return exactly 100 items to trigger next page
			vars := make([]map[string]string, 100)
			for i := range vars {
				vars[i] = map[string]string{
					"key":   "VAR_" + page + "_" + string(rune('A'+i%26)),
					"value": "val",
				}
			}
			writeJSON(t, w, http.StatusOK, vars)
			return
		}
		// Page 2 returns fewer than 100, ending pagination
		writeJSON(t, w, http.StatusOK, []map[string]string{
			{"key": "LAST_VAR", "value": "last"},
		})
	})

	vars, err := client.ListRepoVariables(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	assert.Equal(t, 2, pageCount)
	assert.Contains(t, vars, "LAST_VAR")
}

func TestCreatePipeline(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "main", body["ref"])
		vars, ok := body["variables"].([]any)
		require.True(t, ok, "variables should be an array")
		assert.NotEmpty(t, vars)

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"id":      99,
			"web_url": "https://gitlab.com/myorg/myrepo/-/pipelines/99",
		})
	})

	p, err := client.CreatePipeline(ctx, "myorg", "myrepo", "main", map[string]string{
		"STAGE":      "triage",
		"EVENT_TYPE": "issue_comment",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(99), p.ID)
	assert.Equal(t, "https://gitlab.com/myorg/myrepo/-/pipelines/99", p.WebURL)
}

func TestCreatePipeline_NoVariables(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusCreated, map[string]any{
			"id":      100,
			"web_url": "https://gitlab.com/myorg/myrepo/-/pipelines/100",
		})
	})

	p, err := client.CreatePipeline(ctx, "myorg", "myrepo", "main", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(100), p.ID)
}

// TestCreatePipelineWithInputs_SerializesInputsSeparatelyFromVariables
// verifies that inputs are sent under a dedicated "inputs" key, each
// rendered as its underlying JSON primitive, and that no "variables" key
// is present on the request at all — this is the dispatch path for a
// project with ci_pipeline_variables_minimum_override_role=no_one_allowed,
// where even an empty "variables" value must not appear.
func TestCreatePipelineWithInputs_SerializesInputsSeparatelyFromVariables(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "main", body["ref"])
		_, hasVariables := body["variables"]
		assert.False(t, hasVariables, "request must not include a variables field")

		inputs, ok := body["inputs"].(map[string]any)
		require.True(t, ok, "inputs should be an object")
		assert.Equal(t, "triage", inputs["STAGE"])
		assert.Equal(t, true, inputs["IS_FORK"])
		assert.InEpsilon(t, float64(3), inputs["RETRY_COUNT"], 0)
		assert.Equal(t, []any{"a", "b"}, inputs["TAGS"])

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"id":      101,
			"web_url": "https://gitlab.com/myorg/myrepo/-/pipelines/101",
		})
	})

	p, err := client.CreatePipelineWithInputs(ctx, "myorg", "myrepo", "main", map[string]forge.PipelineInputValue{
		"STAGE":       forge.StringInput("triage"),
		"IS_FORK":     forge.BoolInput(true),
		"RETRY_COUNT": forge.NumberInput(3),
		"TAGS":        forge.ArrayInput([]string{"a", "b"}),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(101), p.ID)
	assert.Equal(t, "https://gitlab.com/myorg/myrepo/-/pipelines/101", p.WebURL)
}

// TestCreatePipelineWithInputs_NoUserDefinedVariables exercises the
// no_one_allowed dispatch path: a pipeline can be created with zero
// user-defined variables, carrying only inputs.
func TestCreatePipelineWithInputs_NoUserDefinedVariables(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		readJSONBody(t, r, &body)
		_, hasVariables := body["variables"]
		assert.False(t, hasVariables)
		assert.Equal(t, map[string]any{}, body["inputs"])

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"id":      102,
			"web_url": "https://gitlab.com/myorg/myrepo/-/pipelines/102",
		})
	})

	p, err := client.CreatePipelineWithInputs(ctx, "myorg", "myrepo", "main", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(102), p.ID)
}

// TestCreatePipelineWithInputs_ErrorMapsToForgeError confirms GitLab API
// error responses map to the shared typed forge errors, the same way
// every other LiveClient method does via APIError.Unwrap.
func TestCreatePipelineWithInputs_ErrorMapsToForgeError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{"message": "403 Forbidden"})
	})

	_, err := client.CreatePipelineWithInputs(ctx, "myorg", "myrepo", "main", map[string]forge.PipelineInputValue{
		"STAGE": forge.StringInput("triage"),
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden)
}

func TestCreatePipelineSchedule(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body map[string]string
			readJSONBody(t, r, &body)
			assert.Equal(t, "main", body["ref"])
			assert.Equal(t, "Nightly build", body["description"])
			assert.Equal(t, "0 2 * * *", body["cron"])
			assert.Equal(t, "UTC", body["cron_timezone"])

			writeJSON(t, w, http.StatusCreated, map[string]any{"id": 123})
			return
		}
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/123/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		readJSONBody(t, r, &body)
		assert.NotEmpty(t, body["key"])
		assert.NotEmpty(t, body["value"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"key": body["key"]})
	})

	id, err := client.CreatePipelineSchedule(ctx, "myorg", "myrepo", "main", "Nightly build", "0 2 * * *", map[string]string{
		"ENV": "production",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(123), id)
}

func TestCreatePipelineSchedule_NoVariables(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 456})
	})

	id, err := client.CreatePipelineSchedule(ctx, "myorg", "myrepo", "main", "Weekly", "0 0 * * 0", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(456), id)
}

func TestCreatePipelineScheduleWithActive_SendsActiveStateInCreateRequest(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var bodies []map[string]any
	var otherRequests int
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		bodies = append(bodies, body)
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 789})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/789", func(http.ResponseWriter, *http.Request) {
		otherRequests++
	})

	id, err := client.CreatePipelineScheduleWithActive(ctx, "myorg", "myrepo", "main", "Disabled", "0 0 * * 0", nil, false)
	require.NoError(t, err)
	assert.Equal(t, int64(789), id)
	_, err = client.CreatePipelineScheduleWithActive(ctx, "myorg", "myrepo", "main", "Enabled", "0 0 * * 0", nil, true)
	require.NoError(t, err)
	_, err = client.CreatePipelineSchedule(ctx, "myorg", "myrepo", "main", "Default", "0 0 * * 0", nil)
	require.NoError(t, err)

	require.Len(t, bodies, 3)
	assert.Equal(t, false, bodies[0]["active"], "a disabled schedule is created disabled")
	assert.NotContains(t, bodies[1], "active", "an active schedule keeps GitLab's default")
	assert.NotContains(t, bodies[2], "active", "CreatePipelineSchedule is unchanged")
	assert.Zero(t, otherRequests, "no separate request edits the schedule")
}

func TestDeletePipelineSchedule(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/123", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeletePipelineSchedule(ctx, "myorg", "myrepo", 123)
	require.NoError(t, err)
}

func TestUpdatePipelineSchedule(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/123", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, true, body["active"])
		writeJSON(t, w, http.StatusOK, map[string]any{"id": 123, "active": true})
	})

	err := client.UpdatePipelineSchedule(ctx, "myorg", "myrepo", 123, true)
	require.NoError(t, err)
}

func TestUpdatePipelineSchedule_Error(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/123", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "boom"})
	})

	err := client.UpdatePipelineSchedule(ctx, "myorg", "myrepo", 123, true)
	require.Error(t, err)
}

func TestListPipelineSchedules(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"id":            int64(1),
				"owner":         map[string]any{"id": int64(42)},
				"description":   "Nightly",
				"ref":           "main",
				"cron":          "0 0 * * *",
				"cron_timezone": "UTC",
				"active":        true,
			},
			{
				"id":            int64(2),
				"description":   "Weekly",
				"ref":           "develop",
				"cron":          "0 0 * * 0",
				"cron_timezone": "US/Pacific",
				"active":        false,
			},
		})
	})

	schedules, err := client.ListPipelineSchedules(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	require.Len(t, schedules, 2)

	assert.Equal(t, int64(1), schedules[0].ID)
	assert.Equal(t, int64(42), schedules[0].OwnerID)
	assert.Equal(t, "Nightly", schedules[0].Description)
	assert.Equal(t, "main", schedules[0].Ref)
	assert.Equal(t, "0 0 * * *", schedules[0].Cron)
	assert.Equal(t, "UTC", schedules[0].CronTimezone)
	assert.True(t, schedules[0].Active)

	assert.Equal(t, int64(2), schedules[1].ID)
	assert.Zero(t, schedules[1].OwnerID)
	assert.False(t, schedules[1].Active)
}

func TestIsProtectedBranch_True(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]string{"name": "main"})
	})

	protected, err := client.IsProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.NoError(t, err)
	assert.True(t, protected)
}

func TestIsProtectedBranch_False(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/feature", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})

	protected, err := client.IsProtectedBranch(ctx, "myorg", "myrepo", "feature")
	require.NoError(t, err)
	assert.False(t, protected)
}

func TestIsProtectedBranch_UnexpectedStatus(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})

	_, err := client.IsProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.Error(t, err)
}

func TestGetProtectedBranch_AccessLevels(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	userID := 42
	groupID := 7

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/release%2Fv1", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"name": "release/v1",
			"push_access_levels": []map[string]any{
				{"access_level": 0, "user_id": nil, "group_id": nil},
			},
			"merge_access_levels": []map[string]any{
				{"access_level": 40, "user_id": nil, "group_id": nil},
				{"access_level": 30, "user_id": userID, "group_id": nil},
				{"access_level": 30, "user_id": nil, "group_id": groupID},
			},
		})
	})

	rule, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "release/v1")
	require.NoError(t, err)
	require.NotNil(t, rule)
	assert.Equal(t, "release/v1", rule.Name)
	require.Len(t, rule.PushAccessLevels, 1)
	assert.Equal(t, 0, rule.PushAccessLevels[0].AccessLevel)
	require.Len(t, rule.MergeAccessLevels, 3)
	assert.Equal(t, 40, rule.MergeAccessLevels[0].AccessLevel)
	assert.Equal(t, 0, rule.MergeAccessLevels[0].UserID)
	assert.Equal(t, userID, rule.MergeAccessLevels[1].UserID)
	assert.Equal(t, groupID, rule.MergeAccessLevels[2].GroupID)
}

func TestGetProtectedBranch_NotProtected(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	exactHandlerCalled := false
	listHandlerCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/dev", func(w http.ResponseWriter, r *http.Request) {
		exactHandlerCalled = true
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		listHandlerCalled = true
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})

	rule, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "dev")
	require.NoError(t, err)
	assert.Nil(t, rule)
	assert.True(t, exactHandlerCalled, "handler was not called — URL path mismatch")
	assert.True(t, listHandlerCalled, "handler was not called — URL path mismatch")
}

func TestGetProtectedBranch_WildcardMatch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	exactHandlerCalled := false
	listHandlerCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		exactHandlerCalled = true
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		listHandlerCalled = true
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"name": "main*",
				"merge_access_levels": []map[string]any{
					{"access_level": 40},
				},
				"push_access_levels": []map[string]any{
					{"access_level": 40},
				},
			},
		})
	})

	rule, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.NoError(t, err)
	require.NotNil(t, rule, "a Maintainer-only wildcard rule matching the default branch must be reported as protected")
	assert.Equal(t, "main*", rule.Name)
	require.Len(t, rule.MergeAccessLevels, 1)
	assert.Equal(t, 40, rule.MergeAccessLevels[0].AccessLevel)
	assert.True(t, exactHandlerCalled, "handler was not called — URL path mismatch")
	assert.True(t, listHandlerCalled, "handler was not called — URL path mismatch")
}

func TestGetProtectedBranch_WildcardStarMatch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"name": "*",
				"merge_access_levels": []map[string]any{
					{"access_level": 40},
				},
			},
		})
	})

	rule, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.NoError(t, err)
	require.NotNil(t, rule, "a bare '*' wildcard rule must be reported as protecting the default branch")
	assert.Equal(t, "*", rule.Name)
}

// TestGetProtectedBranch_UnionAcrossExactAndWildcard covers a project with
// both a Maintainer-only exact-name rule for "main" and a Developer-allowed
// "*" wildcard rule. GitLab's actual CreatePipeline access is the union of
// every matching rule, so a Developer-level poller can create pipelines
// here even though the exact-name rule alone would forbid it. Only
// checking the exact-name rule (or only the first matching rule) would
// wrongly report this as unprotectable by a Developer, causing a false
// "repos status" drift or an unnecessary/incorrect grant attempt.
func TestGetProtectedBranch_UnionAcrossExactAndWildcard(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"name":                    "main",
			"unprotect_access_levels": []map[string]any{{"user_id": 42}},
			"merge_access_levels": []map[string]any{
				{"access_level": 40},
			},
			"push_access_levels": []map[string]any{
				{"access_level": 40},
			},
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"name":                    "*",
				"unprotect_access_levels": []map[string]any{{"member_role_id": 17}},
				"merge_access_levels": []map[string]any{
					{"access_level": 30},
				},
				"push_access_levels": []map[string]any{
					{"access_level": 30},
				},
			},
		})
	})

	rule, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.NoError(t, err)
	require.NotNil(t, rule)
	assert.Equal(t, "main", rule.Name, "the exact-name rule is present, so the PATCH target must remain the branch itself")
	require.Len(t, rule.MergeAccessLevels, 2, "must include both the exact rule's and the wildcard rule's access levels")
	require.Len(t, rule.PushAccessLevels, 2, "must include both the exact rule's and the wildcard rule's access levels")
	require.Equal(t, []forge.ProtectedBranchAccess{{UserID: 42}, {MemberRoleID: 17}}, rule.UnprotectAccessLevels)
	hasDeveloperMerge := false
	for _, l := range rule.MergeAccessLevels {
		if l.AccessLevel == 30 {
			hasDeveloperMerge = true
		}
	}
	assert.True(t, hasDeveloperMerge, "the Developer-allowed wildcard rule's access must survive the union despite the stricter exact rule")
}

// TestGetProtectedBranch_UnionAcrossMultipleWildcards covers a project with
// no exact-name rule for "main" but two overlapping wildcard rules: a
// Maintainer-only "*" and a Developer-allowed "main*". Only returning the
// first matching wildcard from the list response (rather than every match)
// can pick "*" and miss "main*"'s more permissive grant, depending on list
// ordering.
func TestGetProtectedBranch_UnionAcrossMultipleWildcards(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"name": "*",
				"merge_access_levels": []map[string]any{
					{"access_level": 40},
				},
				"push_access_levels": []map[string]any{
					{"access_level": 40},
				},
			},
			{
				"name": "main*",
				"merge_access_levels": []map[string]any{
					{"access_level": 30},
				},
				"push_access_levels": []map[string]any{
					{"access_level": 30},
				},
			},
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/%2A", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("must not PATCH the wildcard rule \"*\"; it covers branches beyond the default branch")
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main%2A", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("must not PATCH the wildcard rule \"main*\"; it covers branches beyond the default branch")
	})

	rule, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.NoError(t, err)
	require.NotNil(t, rule)
	require.Len(t, rule.MergeAccessLevels, 2, "both overlapping wildcard rules must contribute to the union, not just the first one returned")
	hasDeveloperMerge := false
	for _, l := range rule.MergeAccessLevels {
		if l.AccessLevel == 30 {
			hasDeveloperMerge = true
		}
	}
	assert.True(t, hasDeveloperMerge, "the Developer-allowed \"main*\" rule must be found even when a stricter \"*\" rule is listed first")

	// A Developer-level poller can already create pipelines via the
	// union, so granting merge access is unnecessary — confirm
	// GrantProtectedBranchMergeUser still fails closed rather than
	// PATCHing either wildcard if a grant were attempted anyway.
	err = client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only protected via wildcard rule")
}

func TestGetProtectedBranch_UnexpectedStatus(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})

	_, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get protected branch")
}

func TestGetProtectedBranch_DecodeError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-json"))
	})

	_, err := client.GetProtectedBranch(ctx, "myorg", "myrepo", "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode protected branch")
}

func TestGrantProtectedBranchMergeUser(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	patched := false

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(t, w, http.StatusOK, map[string]any{
				"name": "main",
				"merge_access_levels": []map[string]any{
					{"access_level": 40},
				},
				"push_access_levels": []map[string]any{
					{"access_level": 40},
				},
			})
		case http.MethodPatch:
			patched = true
			var body map[string]any
			readJSONBody(t, r, &body)
			allowed, ok := body["allowed_to_merge"].([]any)
			require.True(t, ok)
			require.Len(t, allowed, 1)
			entry := allowed[0].(map[string]any)
			assert.Equal(t, float64(99), entry["user_id"])
			writeJSON(t, w, http.StatusOK, map[string]any{"name": "main"})
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})

	err := client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.NoError(t, err)
	assert.True(t, patched)
}

// revokeServer serves the exact-name protected-branch record and records any
// PATCH body, so revoke tests can assert exactly what was destroyed.
func revokeServer(t *testing.T, mux *http.ServeMux, exact map[string]any) (patches *[]map[string]any) {
	t.Helper()
	patches = &[]map[string]any{}
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if exact == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(t, w, http.StatusOK, exact)
		case http.MethodPatch:
			var body map[string]any
			readJSONBody(t, r, &body)
			*patches = append(*patches, body)
			writeJSON(t, w, http.StatusOK, map[string]any{"name": "main"})
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})
	return patches
}

func TestRevokeProtectedBranchMergeUserEntry(t *testing.T) {
	ctx := context.Background()
	rule := map[string]any{
		"name": "main",
		"merge_access_levels": []map[string]any{
			{"id": 1, "access_level": 40},
			{"id": 11, "access_level": 30, "user_id": 98},
			{"id": 12, "access_level": 30, "user_id": 99},
		},
		"push_access_levels": []map[string]any{{"id": 2, "access_level": 40}},
	}

	t.Run("destroys exactly the identified entry", func(t *testing.T) {
		client, mux := setupTest(t)
		patches := revokeServer(t, mux, rule)
		require.NoError(t, client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 12, 99))
		require.Len(t, *patches, 1)
		allowed, ok := (*patches)[0]["allowed_to_merge"].([]any)
		require.True(t, ok)
		require.Len(t, allowed, 1, "no other entry is part of the request")
		assert.Equal(t, map[string]any{"id": float64(12), "_destroy": true}, allowed[0])
		assert.NotContains(t, (*patches)[0], "allowed_to_push")
	})

	t.Run("refuses an entry that is not the user's", func(t *testing.T) {
		client, mux := setupTest(t)
		patches := revokeServer(t, mux, rule)
		err := client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 11, 99)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a grant for user")
		assert.Empty(t, *patches)
	})

	t.Run("never removes a role entry", func(t *testing.T) {
		client, mux := setupTest(t)
		patches := revokeServer(t, mux, rule)
		require.Error(t, client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 1, 99))
		assert.Empty(t, *patches)
	})

	t.Run("an entry that is already gone is a no-op", func(t *testing.T) {
		client, mux := setupTest(t)
		patches := revokeServer(t, mux, rule)
		require.NoError(t, client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 404, 99))
		assert.Empty(t, *patches)
	})

	t.Run("a missing rule is a no-op", func(t *testing.T) {
		client, mux := setupTest(t)
		patches := revokeServer(t, mux, nil)
		require.NoError(t, client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 12, 99))
		assert.Empty(t, *patches)
	})

	t.Run("rejects invalid identifiers", func(t *testing.T) {
		client, _ := setupTest(t)
		require.Error(t, client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 0, 99))
		require.Error(t, client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 12, 0))
	})

	t.Run("reports a failed lookup and a failed patch", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeJSON(t, w, http.StatusOK, rule)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		})
		err := client.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 12, 99)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "revoke protected branch merge")

		client2, mux2 := setupTest(t)
		mux2.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		require.Error(t, client2.RevokeProtectedBranchMergeUserEntry(ctx, "myorg", "myrepo", "main", 12, 99))
	})
}

func TestGetProtectedBranchReportsEntryIDs(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"name": "main",
			"merge_access_levels": []map[string]any{
				{"id": 3, "access_level": 30, "user_id": 99},
			},
		})
	})
	rule, err := client.GetProtectedBranch(context.Background(), "myorg", "myrepo", "main")
	require.NoError(t, err)
	require.Len(t, rule.MergeAccessLevels, 1)
	assert.Equal(t, forge.ProtectedBranchAccess{ID: 3, AccessLevel: 30, UserID: 99}, rule.MergeAccessLevels[0])
}

func TestGrantProtectedBranchMergeUser_Idempotent(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"name": "main",
			"merge_access_levels": []map[string]any{
				{"user_id": 99},
			},
		})
	})

	err := client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.NoError(t, err)
}

func TestGrantProtectedBranchMergeUser_IdempotentPushUser(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"name": "main",
			"push_access_levels": []map[string]any{
				{"user_id": 99},
			},
		})
	})

	err := client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.NoError(t, err)
}

func TestGrantProtectedBranchMergeUser_NotProtected(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	exactHandlerCalled := false
	listHandlerCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		exactHandlerCalled = true
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		listHandlerCalled = true
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})

	err := client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not protected")
	assert.True(t, exactHandlerCalled, "handler was not called — URL path mismatch")
	assert.True(t, listHandlerCalled, "handler was not called — URL path mismatch")
}

// TestGrantProtectedBranchMergeUser_WildcardMatch covers a project whose
// default branch is protected only through a wildcard rule (e.g. a
// "main*" or "*" Maintainer-only rule) rather than an exact-name record.
// PATCHing that wildcard rule would grant the poller merge access on every
// branch the wildcard covers, not just the default branch, so this must
// fail closed instead of PATCHing anything.
func TestGrantProtectedBranchMergeUser_WildcardMatch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"name": "main*",
				"merge_access_levels": []map[string]any{
					{"access_level": 40},
				},
				"push_access_levels": []map[string]any{
					{"access_level": 40},
				},
			},
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main%2A", func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("must not PATCH the wildcard rule %q; it covers branches beyond the default branch", "main*")
	})

	err := client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only protected via wildcard rule")
	assert.Contains(t, err.Error(), "main*")
}

func TestGrantProtectedBranchMergeUser_InvalidUser(t *testing.T) {
	client, _ := setupTest(t)
	err := client.GrantProtectedBranchMergeUser(context.Background(), "myorg", "myrepo", "main", 0)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid user ID")
}

func TestGrantProtectedBranchMergeUser_GetError(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	err := client.GrantProtectedBranchMergeUser(context.Background(), "myorg", "myrepo", "main", 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "grant protected branch merge")
}

func TestGrantProtectedBranchMergeUser_PatchError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches/main", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(t, w, http.StatusOK, map[string]any{
				"name": "main",
				"merge_access_levels": []map[string]any{
					{"access_level": 40},
				},
			})
			return
		}
		w.WriteHeader(http.StatusForbidden)
	})

	err := client.GrantProtectedBranchMergeUser(ctx, "myorg", "myrepo", "main", 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "grant protected branch merge")
}

func TestGetOrgPlan_WithPlan(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/namespaces/myorg", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]string{"plan": "premium"})
	})

	plan, err := client.GetOrgPlan(ctx, "myorg")
	require.NoError(t, err)
	assert.Equal(t, "premium", plan)
}

func TestGetOrgPlan_NoPlanField(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/namespaces/myorg", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]string{"plan": ""})
	})

	plan, err := client.GetOrgPlan(ctx, "myorg")
	require.NoError(t, err)
	assert.Equal(t, "free", plan)
}

func TestIsEnterprise_True(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/metadata", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]interface{}{"version": "17.1.0", "enterprise": true})
	})

	assert.True(t, client.IsEnterprise(ctx))
}

func TestIsEnterprise_False(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/metadata", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]interface{}{"version": "17.1.0", "enterprise": false})
	})

	assert.False(t, client.IsEnterprise(ctx))
}

func TestIsEnterprise_ErrorReturnsFalse(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/metadata", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})

	assert.False(t, client.IsEnterprise(ctx))
}

func TestIsEnterprise_InvalidJSON(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/metadata", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not-json"))
	})

	assert.False(t, client.IsEnterprise(ctx))
}

func TestGetOrgPlan_Error(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/namespaces/myorg", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	_, err := client.GetOrgPlan(ctx, "myorg")
	require.Error(t, err)
}

func TestUpdateCIVariable(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/CI_VAR", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "new-val", body["value"])
		assert.Equal(t, true, body["protected"])
		writeJSON(t, w, http.StatusOK, map[string]any{"key": "CI_VAR", "value": "new-val"})
	})

	err := client.UpdateCIVariable(ctx, "myorg", "myrepo", "CI_VAR", "new-val", true)
	require.NoError(t, err)
}

func TestUpdateCIVariable_MissingFallsBackToCreate(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/NEW_VAR", func(w http.ResponseWriter, r *http.Request) {
		// PUT returns 404 — variable doesn't exist yet.
		assert.Equal(t, http.MethodPut, r.Method)
		writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 Variable Not Found"})
	})

	var created bool
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "NEW_VAR", body["key"])
		assert.Equal(t, "first-val", body["value"])
		assert.Equal(t, true, body["protected"])
		assert.Equal(t, false, body["masked"])
		assert.Equal(t, "env_var", body["variable_type"])
		created = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"key": "NEW_VAR"})
	})

	err := client.UpdateCIVariable(ctx, "myorg", "myrepo", "NEW_VAR", "first-val", true)
	require.NoError(t, err)
	assert.True(t, created, "should have created the variable via POST")
}

// A variable defined only for a named environment must not be updated in
// place: the update targets the wildcard scope, misses, and creates the
// wildcard definition that GetRepoVariable reads.
func TestUpdateCIVariable_TargetsWildcardScope(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var created bool
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/SCOPED_VAR", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "*", r.URL.Query().Get("filter[environment_scope]"))
		writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 Variable Not Found"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "*", body["environment_scope"])
		created = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"key": "SCOPED_VAR"})
	})

	err := client.UpdateCIVariable(ctx, "myorg", "myrepo", "SCOPED_VAR", "val", true)
	require.NoError(t, err)
	assert.True(t, created, "should create the wildcard definition independently")
}

func TestUpdateCIVariable_NonNotFoundErrorPropagates(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/BAD_VAR", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{"message": "403 Forbidden"})
	})

	err := client.UpdateCIVariable(ctx, "myorg", "myrepo", "BAD_VAR", "val", false)
	require.Error(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden)
}

func TestCreateProtectedCIVariable(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "MY_CI_VAR", body["key"])
		assert.Equal(t, "ci-value", body["value"])
		assert.Equal(t, true, body["protected"])
		assert.Equal(t, false, body["masked"])
		assert.Equal(t, "env_var", body["variable_type"])

		writeJSON(t, w, http.StatusCreated, map[string]any{"key": "MY_CI_VAR"})
	})

	err := client.CreateProtectedCIVariable(ctx, "myorg", "myrepo", "MY_CI_VAR", "ci-value")
	require.NoError(t, err)
}

func TestErrNotSupported_OrgMethods(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	t.Run("InheritedRepoSecretExists", func(t *testing.T) {
		_, err := client.InheritedRepoSecretExists(ctx, "org", "repo", "secret")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("OrgSecretExists", func(t *testing.T) {
		_, err := client.OrgSecretExists(ctx, "org", "secret")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("DeleteOrgSecret", func(t *testing.T) {
		err := client.DeleteOrgSecret(ctx, "org", "secret")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("CreateOrUpdateOrgVariableAll", func(t *testing.T) {
		err := client.CreateOrUpdateOrgVariableAll(ctx, "org", "var", "val")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("GetOrgVariable", func(t *testing.T) {
		_, _, err := client.GetOrgVariable(ctx, "org", "var")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("DeleteOrgVariable", func(t *testing.T) {
		err := client.DeleteOrgVariable(ctx, "org", "var")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})
}

func TestErrNotSupported_FileMethods(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	t.Run("ReadFirstRegularFile", func(t *testing.T) {
		_, _, err := client.ReadFirstRegularFile(ctx, "org", "repo", []string{"CODEOWNERS"})
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("UpdateFileIfMatch", func(t *testing.T) {
		err := client.UpdateFileIfMatch(ctx, "org", "repo", "f", "m", []byte("x"), "")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})
}

func TestErrNotSupported_WorkflowMethods(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	// Methods that remain unsupported on GitLab.
	t.Run("GetWorkflow", func(t *testing.T) {
		_, err := client.GetWorkflow(ctx, "o", "r", "w")
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("DispatchWorkflow", func(t *testing.T) {
		err := client.DispatchWorkflow(ctx, "o", "r", "w", "main", nil)
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})
}

func TestErrNotSupported_E2EGateMethods(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	t.Run("GetPullRequestAuthorizationContext", func(t *testing.T) {
		_, err := client.GetPullRequestAuthorizationContext(ctx, "o", "r", 1)
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})

	t.Run("ListIssueLabelEvents", func(t *testing.T) {
		_, err := client.ListIssueLabelEvents(ctx, "o", "r", 1)
		require.ErrorIs(t, err, forge.ErrNotSupported)
	})
}

func TestRemoveIssueLabel(t *testing.T) {
	tests := []struct {
		name      string
		labels    []string
		getStatus int
		putStatus int
		wantPut   bool
		check     func(t *testing.T, err error)
	}{
		{"present", []string{"bug", "ok-to-test"}, http.StatusOK, http.StatusOK, true, func(t *testing.T, err error) {
			require.NoError(t, err)
		}},
		{"absent", []string{"bug"}, http.StatusOK, http.StatusOK, false, func(t *testing.T, err error) {
			require.ErrorIs(t, err, forge.ErrNotFound)
		}},
		{"issue not found", nil, http.StatusNotFound, http.StatusOK, false, func(t *testing.T, err error) {
			require.ErrorIs(t, err, forge.ErrNotFound)
		}},
		{"write denied", []string{"ok-to-test"}, http.StatusOK, http.StatusForbidden, true, func(t *testing.T, err error) {
			require.ErrorIs(t, err, forge.ErrForbidden)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, mux := setupTest(t)
			puts, gets := 0, 0
			mux.HandleFunc("/api/v4/projects/grp%2Fsub%2Fproj/issues/5", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					gets++
					if tc.getStatus != http.StatusOK {
						writeJSON(t, w, tc.getStatus, map[string]any{"message": "404 Not found"})
						return
					}
					writeJSON(t, w, http.StatusOK, map[string]any{"iid": 5, "labels": tc.labels})
					return
				}
				assert.Equal(t, http.MethodPut, r.Method)
				puts++
				var body map[string]string
				readJSONBody(t, r, &body)
				assert.Equal(t, map[string]string{"remove_labels": "ok-to-test"}, body)
				writeJSON(t, w, tc.putStatus, map[string]any{"iid": 5})
			})

			err := client.RemoveIssueLabel(context.Background(), "grp/sub", "proj", 5, "ok-to-test")
			tc.check(t, err)
			assert.Equal(t, 1, gets, "the issue is read exactly once")
			want := 0
			if tc.wantPut {
				want = 1
			}
			assert.Equal(t, want, puts)
		})
	}
}

func TestGetLatestWorkflowRun(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":42,"status":"success","ref":"main","source":"api","web_url":"https://gl/p/42","created_at":"2026-01-02T00:00:00Z"}]`)
	})
	run, err := client.GetLatestWorkflowRun(context.Background(), "o", "r", "")
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 42, run.ID)
	assert.Equal(t, "completed", run.Status)
	assert.Equal(t, "success", run.Conclusion)
}

func TestGetLatestWorkflowRun_Empty(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[]`)
	})
	run, err := client.GetLatestWorkflowRun(context.Background(), "o", "r", "")
	require.NoError(t, err)
	assert.Nil(t, run)
}

func TestGetWorkflowRun_Running(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/99", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":99,"status":"running","ref":"main","source":"push","web_url":"https://gl/p/99","created_at":"2026-01-02T00:00:00Z"}`)
	})
	run, err := client.GetWorkflowRun(context.Background(), "o", "r", 99)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 99, run.ID)
	assert.Equal(t, "in_progress", run.Status)
	assert.Equal(t, "", run.Conclusion)
}

func TestListWorkflowRuns(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"status":"success","ref":"main","created_at":"2026-01-01T00:00:00Z"},{"id":2,"status":"failed","ref":"main","created_at":"2026-01-02T00:00:00Z"}]`)
	})
	runs, err := client.ListWorkflowRuns(context.Background(), "o", "r", "")
	require.NoError(t, err)
	require.Len(t, runs, 2)
	assert.Equal(t, 1, runs[0].ID)
	assert.Equal(t, "success", runs[0].Conclusion)
	assert.Equal(t, 2, runs[1].ID)
	assert.Equal(t, "failure", runs[1].Conclusion)
}

// TestListWorkflowRunsSince_PaginatesBeyondFirstPage is a regression test
// (#7996 review): unlike ListWorkflowRuns's single page, ListWorkflowRunsSince
// must paginate until it reaches a pipeline older than the since boundary,
// so a pipeline far older than a single page is still returned.
func TestListWorkflowRunsSince_PaginatesBeyondFirstPage(t *testing.T) {
	client, mux := setupTest(t)
	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	var pages []string
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
		pages = append(pages, r.URL.Query().Get("page"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "1":
			w.Header().Set("X-Next-Page", "2")
			pipelines := make([]string, 100)
			for i := range pipelines {
				pipelines[i] = fmt.Sprintf(`{"id":%d,"status":"success","ref":"main","created_at":"2026-01-03T00:00:00Z"}`, 300-i)
			}
			fmt.Fprint(w, "["+strings.Join(pipelines, ",")+"]")
		case "2":
			fmt.Fprint(w, `[{"id":100,"status":"success","ref":"main","created_at":"2026-01-02T00:00:00Z"},`+
				`{"id":99,"status":"success","ref":"main","created_at":"2026-01-01T00:00:00Z"}]`)
		default:
			t.Errorf("unexpected page request %q", r.URL.RawQuery)
		}
	})

	runs, err := client.ListWorkflowRunsSince(context.Background(), "o", "r", "", since)
	require.NoError(t, err)
	require.Len(t, runs, 101, "should include the 100 newer pipelines plus the earliest eligible pipeline at the boundary")
	assert.Equal(t, 100, runs[len(runs)-1].ID, "the earliest eligible pipeline beyond the first page must be included")
	for _, r := range runs {
		assert.NotEqual(t, 99, r.ID, "a pipeline older than the since boundary must not be included")
	}
	assert.Equal(t, []string{"1", "2"}, pages, "pagination must stop once a pipeline older than since is seen")
}

// TestListWorkflowRunsSince_WithRefFilter covers the branch where a
// non-empty workflowFile (treated as a ref) is appended to the pipelines
// query, mirroring ListWorkflowRuns's ref filter.
func TestListWorkflowRunsSince_WithRefFilter(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "develop", r.URL.Query().Get("ref"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":10,"status":"success","ref":"develop","created_at":"2026-01-01T00:00:00Z"}]`)
	})
	runs, err := client.ListWorkflowRunsSince(context.Background(), "o", "r", "develop", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, 10, runs[0].ID)
}

func TestListWorkflowRunsSince_Error(t *testing.T) {
	client, mux := setupTest(t)
	called := false
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListWorkflowRunsSince(context.Background(), "o", "r", "", time.Now())
	require.Error(t, err)
	assert.True(t, called, "the registered 500-response handler must have been invoked, not an unmatched route")
	assert.Contains(t, err.Error(), "list pipelines since")
}

func TestListWorkflowRunsSince_DecodeError(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "{not valid json")
	})
	_, err := client.ListWorkflowRunsSince(context.Background(), "o", "r", "", time.Now())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode pipelines since")
}

func TestListWorkflowRunsSince_EmptyFirstPage(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "[]")
	})
	runs, err := client.ListWorkflowRunsSince(context.Background(), "o", "r", "", time.Now())
	require.NoError(t, err)
	assert.Empty(t, runs)
}

// TestListWorkflowRunsSince_PaginationExceeded guards the maxPages safety
// valve: if every page is full and since is never reached, pagination must
// stop with an error instead of looping indefinitely.
func TestListWorkflowRunsSince_PaginationExceeded(t *testing.T) {
	client, mux := setupTest(t)
	page := 0
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
		page++
		pipelines := make([]string, 100)
		for i := range pipelines {
			pipelines[i] = fmt.Sprintf(`{"id":%d,"status":"success","ref":"main","created_at":"2026-01-03T00:00:00Z"}`, page*1000+i)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
		fmt.Fprint(w, "["+strings.Join(pipelines, ",")+"]")
	})
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err := client.ListWorkflowRunsSince(context.Background(), "o", "r", "", since)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pagination exceeded")
	assert.Equal(t, 100, page)
}

func TestListRecentWorkflowRuns(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":5,"status":"canceled","ref":"dev","created_at":"2026-01-01T00:00:00Z"}]`)
	})
	runs, err := client.ListRecentWorkflowRuns(context.Background(), "o", "r", 10)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "cancelled", runs[0].Conclusion)
}

func TestListWorkflowRunJobs(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/10/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success"},{"id":2,"name":"test","status":"failed"}]`)
	})
	jobs, err := client.ListWorkflowRunJobs(context.Background(), "o", "r", 10)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, "build", jobs[0].Name)
	assert.Equal(t, "success", jobs[0].Conclusion)
	assert.Equal(t, "test", jobs[1].Name)
	assert.Equal(t, "failure", jobs[1].Conclusion)
}

func TestListWorkflowRunJobs_PaginatesBeyondFirstPage(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/10/jobs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "1":
			jobs := make([]string, 100)
			for i := range jobs {
				jobs[i] = fmt.Sprintf(`{"id":%d,"name":"job-%d","status":"success"}`, i+1, i+1)
			}
			w.Header().Set("X-Next-Page", "2")
			fmt.Fprint(w, "["+strings.Join(jobs, ",")+"]")
		case "2":
			fmt.Fprint(w, `[{"id":101,"name":"fullsend review agent","status":"success"}]`)
		default:
			t.Errorf("unexpected page %q", r.URL.Query().Get("page"))
		}
	})

	jobs, err := client.ListWorkflowRunJobs(context.Background(), "o", "r", 10)
	require.NoError(t, err)
	require.Len(t, jobs, 101)
	assert.Equal(t, "fullsend review agent", jobs[100].Name)
}

func TestListWorkflowRunArtifacts(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/20/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success","artifacts":[]},{"id":2,"name":"deploy","status":"success","artifacts":[{"filename":"artifacts.zip"}]}]`)
	})
	arts, err := client.ListWorkflowRunArtifacts(context.Background(), "o", "r", 20)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, 2, arts[0].ID)
	assert.Equal(t, "deploy", arts[0].Name)
}

func TestListRepositoryArtifacts(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":10,"name":"fullsend-triage","created_at":"2026-01-02T00:00:00Z","pipeline":{"id":100},"artifacts":[{"filename":"artifacts.zip"}]},{"id":11,"name":"lint","created_at":"2026-01-02T00:00:00Z","pipeline":{"id":100},"artifacts":[]}]`)
	})
	arts, err := client.ListRepositoryArtifacts(context.Background(), "o", "r", 50)
	require.NoError(t, err)
	require.Len(t, arts, 1)
	assert.Equal(t, 10, arts[0].ID)
	assert.Equal(t, "fullsend-triage", arts[0].Name)
	assert.Equal(t, 100, arts[0].WorkflowRunID)
}

func TestDownloadWorkflowRunArtifact(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/5/artifacts", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fake-zip-data"))
	})
	data, err := client.DownloadWorkflowRunArtifact(context.Background(), "o", "r", 5)
	require.NoError(t, err)
	assert.Equal(t, "fake-zip-data", string(data))
}

func TestGetWorkflowRunLogs(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success"}]`)
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/1/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("build output here"))
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	assert.Contains(t, logs, "build output here")
	assert.Contains(t, logs, "Job 1 (build)")
}

func TestGetWorkflowRunAnnotations_ReturnsNil(t *testing.T) {
	client, _ := setupTest(t)
	anns, err := client.GetWorkflowRunAnnotations(context.Background(), "o", "r", 1)
	require.NoError(t, err)
	assert.Nil(t, anns)
}

// ---------------------------------------------------------------------------
// Additional CI method edge-case tests (coverage improvements)
// ---------------------------------------------------------------------------

func TestGetLatestWorkflowRun_WithRefFilter(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "feature", r.URL.Query().Get("ref"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":55,"status":"running","ref":"feature","source":"push","web_url":"https://gl/p/55","created_at":"2026-01-02T00:00:00Z"}]`)
	})
	run, err := client.GetLatestWorkflowRun(context.Background(), "o", "r", "feature")
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, 55, run.ID)
	assert.Equal(t, "feature", run.Name) // Ref maps to Name
}

func TestGetLatestWorkflowRun_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.GetLatestWorkflowRun(context.Background(), "o", "r", "")
	require.Error(t, err)
}

func TestGetWorkflowRun_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/999", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := client.GetWorkflowRun(context.Background(), "o", "r", 999)
	require.Error(t, err)
}

func TestListWorkflowRuns_WithRefFilter(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "develop", r.URL.Query().Get("ref"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":10,"status":"success","ref":"develop","created_at":"2026-01-01T00:00:00Z"}]`)
	})
	runs, err := client.ListWorkflowRuns(context.Background(), "o", "r", "develop")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, 10, runs[0].ID)
}

func TestListWorkflowRuns_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListWorkflowRuns(context.Background(), "o", "r", "")
	require.Error(t, err)
}

func TestListRecentWorkflowRuns_BoundaryPerPage(t *testing.T) {
	t.Run("zero defaults to 20", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "20", r.URL.Query().Get("per_page"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		})
		runs, err := client.ListRecentWorkflowRuns(context.Background(), "o", "r", 0)
		require.NoError(t, err)
		assert.Empty(t, runs)
	})

	t.Run("negative defaults to 20", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "20", r.URL.Query().Get("per_page"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		})
		runs, err := client.ListRecentWorkflowRuns(context.Background(), "o", "r", -5)
		require.NoError(t, err)
		assert.Empty(t, runs)
	})

	t.Run("over 100 capped to 100", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		})
		runs, err := client.ListRecentWorkflowRuns(context.Background(), "o", "r", 200)
		require.NoError(t, err)
		assert.Empty(t, runs)
	})
}

func TestListRecentWorkflowRuns_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListRecentWorkflowRuns(context.Background(), "o", "r", 10)
	require.Error(t, err)
}

func TestListWorkflowRunJobs_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/10/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListWorkflowRunJobs(context.Background(), "o", "r", 10)
	require.Error(t, err)
	assert.NotErrorIs(t, err, forge.ErrJobsListingNotFoundFirstPage)
}

// TestListWorkflowRunJobs_FirstPageNotFoundCarriesSentinel covers the
// not-found classification adapters attach to a first-page 404, and the
// later-page 404 that must not carry it: page 1 was already readable and
// may hold a completed job.
func TestListWorkflowRunJobs_FirstPageNotFoundCarriesSentinel(t *testing.T) {
	t.Run("first page 404 carries the sentinel", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/10/jobs", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		_, err := client.ListWorkflowRunJobs(context.Background(), "o", "r", 10)
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFound)
		assert.ErrorIs(t, err, forge.ErrJobsListingNotFoundFirstPage)
	})
	t.Run("later page 404 does not carry it", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/10/jobs", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("page") {
			case "1":
				jobs := make([]string, 100)
				for i := range jobs {
					jobs[i] = fmt.Sprintf(`{"id":%d,"name":"job-%d","status":"success"}`, i+1, i+1)
				}
				w.Header().Set("X-Next-Page", "2")
				fmt.Fprint(w, "["+strings.Join(jobs, ",")+"]")
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		jobs, err := client.ListWorkflowRunJobs(context.Background(), "o", "r", 10)
		require.Error(t, err)
		assert.Nil(t, jobs)
		assert.ErrorIs(t, err, forge.ErrNotFound, "the 404 stays classified as not found")
		assert.NotErrorIs(t, err, forge.ErrJobsListingNotFoundFirstPage, "a partially readable listing never carries the sentinel")
		assert.Contains(t, err.Error(), "page 2")
	})
}

func TestListWorkflowRunArtifacts_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/20/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListWorkflowRunArtifacts(context.Background(), "o", "r", 20)
	require.Error(t, err)
}

func TestListWorkflowRunArtifacts_NoArtifacts(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/20/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success","artifacts":[]}]`)
	})
	arts, err := client.ListWorkflowRunArtifacts(context.Background(), "o", "r", 20)
	require.NoError(t, err)
	assert.Empty(t, arts)
}

func TestDownloadWorkflowRunArtifact_NonOKStatus(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/5/artifacts", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := client.DownloadWorkflowRunArtifact(context.Background(), "o", "r", 5)
	require.Error(t, err)
}

func TestDownloadWorkflowRunArtifact_OversizedArtifact(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/5/artifacts", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		// Write 100 MiB + 2 bytes to exceed the limit.
		// Use a small approximation: the handler writes enough to trigger
		// the size check. LimitReader caps at 100<<20 + 1 bytes.
		data := make([]byte, (100<<20)+2)
		_, _ = w.Write(data)
	})
	_, err := client.DownloadWorkflowRunArtifact(context.Background(), "o", "r", 5)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds")
}

func TestListRepositoryArtifacts_BoundaryPerPage(t *testing.T) {
	t.Run("zero defaults to 20", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/jobs", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "20", r.URL.Query().Get("per_page"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		})
		arts, err := client.ListRepositoryArtifacts(context.Background(), "o", "r", 0)
		require.NoError(t, err)
		assert.Empty(t, arts)
	})

	t.Run("over 100 capped to 100", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/jobs", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[]`)
		})
		arts, err := client.ListRepositoryArtifacts(context.Background(), "o", "r", 200)
		require.NoError(t, err)
		assert.Empty(t, arts)
	})
}

func TestListRepositoryArtifacts_Error(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.ListRepositoryArtifacts(context.Background(), "o", "r", 50)
	require.Error(t, err)
}

func TestGetWorkflowRunLogs_MultipleJobs(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success"},{"id":2,"name":"test","status":"failed"}]`)
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/1/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("build output"))
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/2/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("test failure output"))
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	assert.Contains(t, logs, "build output")
	assert.Contains(t, logs, "test failure output")
	assert.Contains(t, logs, "Job 1 (build)")
	assert.Contains(t, logs, "Job 2 (test)")
}

// TestGetWorkflowRunLogs_SkippedJobHasNoFetchNote verifies that a skipped
// job, which has no trace, is left out without a trace request, so its 404
// does not read as a fetch that failed — the mirror of the GitHub client's
// test of the same name.
func TestGetWorkflowRunLogs_SkippedJobHasNoFetchNote(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"failed"},{"id":2,"name":"deploy","status":"skipped"}]`)
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/1/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("build failure output"))
	})
	skippedTraceRequests := 0
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/2/trace", func(w http.ResponseWriter, r *http.Request) {
		skippedTraceRequests++
		http.NotFound(w, r)
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	assert.Contains(t, logs, "Job 1 (build)")
	assert.Contains(t, logs, "build failure output")
	// The literal is the shared forge log-note constant's text
	// (forge.LogNoteErrorFetchingTrace); the note spelling itself is pinned
	// by TestLogNoteMarkersAreSharedWithForge in pkg/behaviourtest/steps.
	assert.NotContains(t, logs, "error fetching trace:")
	assert.Zero(t, skippedTraceRequests, "a skipped job's trace is never requested")
}

// TestGetWorkflowRunLogs_AllJobsRan_EveryTraceFetched verifies the other
// side of the skipped-job skip: a pipeline whose jobs all ran still has
// every job's trace requested and included, as before.
func TestGetWorkflowRunLogs_AllJobsRan_EveryTraceFetched(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success"},{"id":2,"name":"test","status":"success"}]`)
	})
	traceRequests := map[int]int{}
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/1/trace", func(w http.ResponseWriter, _ *http.Request) {
		traceRequests[1]++
		_, _ = w.Write([]byte("build output"))
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/2/trace", func(w http.ResponseWriter, _ *http.Request) {
		traceRequests[2]++
		_, _ = w.Write([]byte("test output"))
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	assert.Contains(t, logs, "Job 1 (build)")
	assert.Contains(t, logs, "build output")
	assert.Contains(t, logs, "Job 2 (test)")
	assert.Contains(t, logs, "test output")
	assert.Equal(t, map[int]int{1: 1, 2: 1}, traceRequests, "every job that ran has its trace fetched exactly once")
}

func TestGetWorkflowRunLogs_TraceError(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success"},{"id":2,"name":"test","status":"success"}]`)
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/1/trace", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/2/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("test output"))
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	// Job 1 should show an error, job 2 should show output
	assert.Contains(t, logs, "error fetching trace")
	assert.Contains(t, logs, "test output")
}

// TestGetWorkflowRunLogs_TruncatedTraceIsMarked verifies that a trace over
// the per-job limit is cut and says so, so callers can tell the snapshot is
// incomplete.
func TestGetWorkflowRunLogs_TruncatedTraceIsMarked(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":1,"name":"build","status":"success"},{"id":2,"name":"test","status":"success"}]`)
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/1/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 10<<20+5)))
	})
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs/2/trace", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("small trace"))
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs, "trace truncated at"), "only the oversized trace is marked")
	assert.Contains(t, logs, "Job 1 (build): trace truncated at 10485760 bytes")
	assert.Contains(t, logs, "small trace")
}

func TestGetWorkflowRunLogs_ListJobsError(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list jobs for logs")
}

func TestGetWorkflowRunLogs_EmptyJobs(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/30/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[]`)
	})
	logs, err := client.GetWorkflowRunLogs(context.Background(), "o", "r", 30)
	require.NoError(t, err)
	assert.Equal(t, "", logs)
}

func TestListWorkflowRunArtifacts_MultipleJobsSomeWithArtifacts(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/pipelines/20/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[
			{"id":1,"name":"build","status":"success","artifacts":[]},
			{"id":2,"name":"deploy","status":"success","artifacts":[{"filename":"artifacts.zip"}]},
			{"id":3,"name":"test","status":"success","artifacts":[{"filename":"report.zip"}]}
		]`)
	})
	arts, err := client.ListWorkflowRunArtifacts(context.Background(), "o", "r", 20)
	require.NoError(t, err)
	require.Len(t, arts, 2)
	assert.Equal(t, 2, arts[0].ID)
	assert.Equal(t, "deploy", arts[0].Name)
	assert.Equal(t, 3, arts[1].ID)
	assert.Equal(t, "test", arts[1].Name)
}

func TestListRepositoryArtifacts_NoArtifacts(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/jobs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"id":10,"name":"lint","created_at":"2026-01-02T00:00:00Z","pipeline":{"id":100},"artifacts":[]}]`)
	})
	arts, err := client.ListRepositoryArtifacts(context.Background(), "o", "r", 50)
	require.NoError(t, err)
	assert.Empty(t, arts)
}

func TestUpdateRepoSecret_MaskedFallback(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// Initial create returns conflict (already exists)
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]string{
			"message": "MY_SECRET has already been taken",
		})
	})

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_SECRET", func(w http.ResponseWriter, r *http.Request) {
		callCount++
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		if body["masked"] == true {
			// First PUT attempt with masked:true fails
			writeJSON(t, w, http.StatusBadRequest, map[string]string{
				"message": "This variable can not be masked",
			})
			return
		}
		// Second PUT with masked:false succeeds
		assert.Equal(t, false, body["masked"])
		writeJSON(t, w, http.StatusOK, map[string]any{"key": "MY_SECRET"})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", "MY_SECRET", "ab")
	require.NoError(t, err)
	assert.Equal(t, 2, callCount, "should retry with masked:false after 400")
}

func TestCreateOrUpdateRepoVariable_UpdateOnBadRequest(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// POST returns 400 with "has already been taken"
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeJSON(t, w, http.StatusBadRequest, map[string]string{
				"message": "MY_VAR has already been taken",
			})
			return
		}
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_VAR", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{"key": "MY_VAR"})
	})

	err := client.CreateOrUpdateRepoVariable(ctx, "myorg", "myrepo", "MY_VAR", "new-value")
	require.NoError(t, err)
}

func TestMapPipelineStatus(t *testing.T) {
	tests := []struct {
		glStatus   string
		wantStatus string
		wantConc   string
	}{
		{"success", "completed", "success"},
		{"failed", "completed", "failure"},
		{"canceled", "completed", "cancelled"},
		{"skipped", "completed", "skipped"},
		{"running", "in_progress", ""},
		{"pending", "in_progress", ""},
		{"created", "in_progress", ""},
		{"manual", "in_progress", ""},
	}
	for _, tt := range tests {
		status, conclusion := mapPipelineStatus(tt.glStatus)
		assert.Equal(t, tt.wantStatus, status, "status for %q", tt.glStatus)
		assert.Equal(t, tt.wantConc, conclusion, "conclusion for %q", tt.glStatus)
	}
}

// ---------------------------------------------------------------------------
// Additional edge-case and error-path tests
// ---------------------------------------------------------------------------

func TestGitlabLabels_UnmarshalJSON(t *testing.T) {
	t.Run("string array", func(t *testing.T) {
		var l gitlabLabels
		err := json.Unmarshal([]byte(`["bug","feature"]`), &l)
		require.NoError(t, err)
		assert.Equal(t, gitlabLabels{"bug", "feature"}, l)
	})

	t.Run("object array", func(t *testing.T) {
		var l gitlabLabels
		err := json.Unmarshal([]byte(`[{"title":"alpha"},{"title":"beta"}]`), &l)
		require.NoError(t, err)
		assert.Equal(t, gitlabLabels{"alpha", "beta"}, l)
	})

	t.Run("invalid format", func(t *testing.T) {
		var l gitlabLabels
		err := json.Unmarshal([]byte(`"not-an-array"`), &l)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected JSON format")
	})

	t.Run("empty array", func(t *testing.T) {
		var l gitlabLabels
		err := json.Unmarshal([]byte(`[]`), &l)
		require.NoError(t, err)
		assert.Equal(t, gitlabLabels{}, l)
	})
}

func TestGitlabLabels_Strings(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		var l gitlabLabels
		assert.Nil(t, l.strings())
	})

	t.Run("non-nil", func(t *testing.T) {
		l := gitlabLabels{"a", "b"}
		assert.Equal(t, []string{"a", "b"}, l.strings())
	})
}

func TestDeleteRepoVariable(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_VAR", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeleteRepoVariable(ctx, "myorg", "myrepo", "MY_VAR")
	require.NoError(t, err)
}

func TestDeleteRepoVariable_Idempotent(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/GONE", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	err := client.DeleteRepoVariable(ctx, "myorg", "myrepo", "GONE")
	require.NoError(t, err)
}

func TestRepoVariableExists_True(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/EXISTS", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]string{"key": "EXISTS"})
	})

	exists, err := client.RepoVariableExists(ctx, "myorg", "myrepo", "EXISTS")
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestRepoVariableExists_False(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MISSING", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	exists, err := client.RepoVariableExists(ctx, "myorg", "myrepo", "MISSING")
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestDismissPullRequestReview_WithoutMessage(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"approved_by": []map[string]any{
				{"user": map[string]any{"id": 42, "username": "botuser"}},
			},
		})
	})

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"username": "botuser"})
	})

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/unapprove", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusCreated, map[string]any{})
	})

	// No notes endpoint registered -- if message is empty, no note should be posted
	err := client.DismissPullRequestReview(ctx, "myorg", "myrepo", 10, -42, "")
	require.NoError(t, err)
}

func TestRequestChangesMarkerMatchesSharedConstant(t *testing.T) {
	assert.Equal(t, forge.ChangesRequestedMarker, requestChangesMarker)
	assert.Equal(t, "<!-- fullsend:changes-requested -->", requestChangesMarker)
}

func TestCreatePullRequestReview_RequestChanges(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "REQUEST_CHANGES", "Please fix", "sha", nil)
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Contains(t, notes[0], "Please fix")
	// The marker must lead the note body — marker, blank line, then the
	// review body — which the empty-body test below pins as the marker
	// alone. The router reads only the leading 4096-rune truncated comment
	// body (internal/poll/convert.go) and recognizes the changes-requested
	// marker there, so a construction that moved the marker into the
	// truncated tail of a long body would let a note whose body leads with
	// a /fs- command token route as a command instead of a marker. A
	// Contains check stays green through that regression; the prefix check
	// does not.
	assert.True(t, strings.HasPrefix(notes[0], requestChangesMarker+"\n\n"),
		"note must start with the marker: %q", notes[0])
	assert.Equal(t, forge.ChangesRequestedMarker, requestChangesMarker)
}

func TestCreatePullRequestReview_RequestChangesEmptyBody(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/31/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 31, "REQUEST_CHANGES", "", "sha", nil)
	require.NoError(t, err)
	require.Len(t, notes, 1)
	assert.Equal(t, requestChangesMarker, notes[0])
}

func TestGetPullRequestInfo(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":               5,
			"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/5",
			"sha":               "abc123",
			"source_branch":     "feature",
			"target_branch":     "main",
			"author":            map[string]any{"id": 42, "username": "contributor"},
			"source_project_id": 100,
			"target_project_id": 100,
		})
	})

	info, err := client.GetPullRequestInfo(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	assert.Equal(t, "myorg/myrepo", info.HeadRepo)
	assert.Equal(t, "myorg/myrepo", info.BaseRepo)
	assert.Equal(t, "contributor", info.AuthorID)
	assert.False(t, info.IsFork)
}

func TestGetPullRequestInfo_Fork(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/5", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":               5,
			"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/5",
			"sha":               "abc123",
			"source_branch":     "feature",
			"target_branch":     "main",
			"author":            map[string]any{"id": 42, "username": "contributor"},
			"source_project_id": 200,
			"target_project_id": 100,
		})
	})

	mux.HandleFunc("/api/v4/projects/200", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"path_with_namespace": "contributor/myrepo",
		})
	})

	info, err := client.GetPullRequestInfo(ctx, "myorg", "myrepo", 5)
	require.NoError(t, err)
	assert.Equal(t, "contributor/myrepo", info.HeadRepo)
	assert.Equal(t, "myorg/myrepo", info.BaseRepo)
	assert.True(t, info.IsFork)
}

func TestDismissPullRequestReview_OtherApprover(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/10/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"approved_by": []map[string]any{
				{"user": map[string]any{"id": 42, "username": "otherapprover"}},
			},
		})
	})

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"username": "botuser"})
	})

	err := client.DismissPullRequestReview(ctx, "myorg", "myrepo", 10, -42, "outdated")
	require.Error(t, err)
	assert.ErrorIs(t, err, forge.ErrNotSupported)
}

func TestCreatePullRequestReview_Approve_409SHAMismatch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"message":"The SHA does not match"}`)
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "stale-sha", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "409 Conflict")
}

func TestCreatePullRequestReview_Approve_409AlreadyApproved(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"message":"You have already approved this merge request"}`)
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.NoError(t, err)
}

func TestCreatePullRequestReview_Approve_409AlreadyMerged(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"message":"MR has already been merged"}`)
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "409 Conflict")
}

// mockApproverIdentity mocks the /user and MR-info endpoints that
// isAuthenticatedUserMRAuthor uses to check the authenticated bot
// identity against the MR author, both as CreatePullRequestReview's
// pre-call check (skip the approve call outright on a match) and as its
// post-401 safety net.
func mockApproverIdentity(t *testing.T, mux *http.ServeMux, botUsername, mrAuthorUsername string) {
	t.Helper()
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]string{"username": botUsername})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":               30,
			"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/30",
			"sha":               "sha123",
			"source_branch":     "feature",
			"target_branch":     "main",
			"author":            map[string]any{"id": 1, "username": mrAuthorUsername},
			"source_project_id": 100,
			"target_project_id": 100,
		})
	})
}

func TestCreatePullRequestReview_Approve_SkipsCallWhenAuthorMatches(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	approveCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approveCalled = true
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mockApproverIdentity(t, mux, "review-bot", "review-bot")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.NoError(t, err)
	assert.False(t, approveCalled, "the approve call must be skipped outright when the bot is the MR author, not attempted and recovered from")
	require.Len(t, notes, 1)
	assert.Equal(t, approvalFallbackNote, notes[0])
}

func TestCreatePullRequestReview_Approve_SkipsCallWhenAuthorMatchesWithBody(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	approveCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approveCalled = true
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mockApproverIdentity(t, mux, "review-bot", "review-bot")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", nil)
	require.NoError(t, err)
	assert.False(t, approveCalled, "the approve call must be skipped outright when the bot is the MR author, not attempted and recovered from")
	require.Len(t, notes, 1, "fallback should combine body into a single note")
	assert.Contains(t, notes[0], "LGTM!")
	assert.Contains(t, notes[0], approvalFallbackNote)
}

func TestCreatePullRequestReview_Approve_SkipsCallWhenAuthorMatchesWithInline(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	approveCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approveCalled = true
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mockApproverIdentity(t, mux, "review-bot", "review-bot")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", []forge.ReviewComment{
		{Path: "main.go", Line: 10, Body: "nit: rename"},
	})
	require.NoError(t, err)
	assert.False(t, approveCalled, "the approve call must be skipped outright when the bot is the MR author, not attempted and recovered from")
	require.Len(t, notes, 2)
	assert.Contains(t, notes[0], "LGTM!")
	assert.Contains(t, notes[0], approvalFallbackNote)
	assert.Contains(t, notes[1], "`main.go:10`")
	assert.Contains(t, notes[1], "nit: rename")
}

// TestCreatePullRequestReview_Approve_401SafetyNetAfterPreCheckError covers
// the safety net: if the pre-call identity check itself fails (here, a
// transient error on the first /user call), CreatePullRequestReview falls
// through to the normal approve call instead of guessing, and the
// existing 401 handling still recovers via a second identity check.
func TestCreatePullRequestReview_Approve_401SafetyNetAfterPreCheckError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	approveCalled := false
	userCalls := 0
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		userCalls++
		if userCalls == 1 {
			// A non-retryable status (unlike 5xx/429, the client does not
			// retry this internally) so the first identity check surfaces
			// a real error to CreatePullRequestReview's pre-call check.
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(t, w, http.StatusOK, map[string]string{"username": "review-bot"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"iid":               30,
			"web_url":           "https://gitlab.com/myorg/myrepo/-/merge_requests/30",
			"sha":               "sha123",
			"source_branch":     "feature",
			"target_branch":     "main",
			"author":            map[string]any{"id": 1, "username": "review-bot"},
			"source_project_id": 100,
			"target_project_id": 100,
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approveCalled = true
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.NoError(t, err)
	assert.True(t, approveCalled, "a pre-check error must fall through to the normal approve call rather than guess")
	require.Len(t, notes, 1)
	assert.Equal(t, approvalFallbackNote, notes[0])
}

func TestCreatePullRequestReview_Approve_401CredentialFailure(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	noteCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized: invalid token",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		noteCalled = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid token")
	assert.False(t, noteCalled, "credential 401 must not fall back to a note")
}

func TestCreatePullRequestReview_Approve_SkipsCallWhenAuthorMatchesEmptyBody(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	var notes []string
	approveCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approveCalled = true
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		readJSONBody(t, r, &body)
		notes = append(notes, body["body"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": len(notes)})
	})
	mockApproverIdentity(t, mux, "review-bot", "review-bot")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.NoError(t, err)
	assert.False(t, approveCalled, "the approve call must be skipped outright when the bot is the MR author, not attempted and recovered from")
	require.Len(t, notes, 1)
	assert.Equal(t, approvalFallbackNote, notes[0])
}

func TestCreatePullRequestReview_Approve_401NonAuthorMR(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	noteCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		noteCalled = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})
	mockApproverIdentity(t, mux, "review-bot", "someone-else")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", nil)
	require.Error(t, err, "a 401 on an MR the bot doesn't author is a real ineligibility, not self-approval")
	assert.Contains(t, err.Error(), "401")
	assert.False(t, noteCalled, "a 401 on an MR the bot doesn't author must not fall back to a note")
}

func TestCreatePullRequestReview_Approve_401EmptyBodyNonAuthorMR(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	noteCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		noteCalled = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})
	mockApproverIdentity(t, mux, "review-bot", "someone-else")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.Error(t, err, "GitLab's real generic (empty-body) 401 must still fail closed when the bot isn't the author")
	assert.False(t, noteCalled, "an empty-body 401 on an MR the bot doesn't author must not fall back to a note")
}

func TestCreatePullRequestReview_Approve_401IdentityCheckFailsClosed(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	noteCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		noteCalled = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "boom"})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "verify self-approval")
	assert.False(t, noteCalled, "an identity-check failure must fail closed, not fall back to a note")
}

func TestIsAuthenticatedUserMRAuthor(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	mockApproverIdentity(t, mux, "review-bot", "review-bot")

	isAuthor, err := client.isAuthenticatedUserMRAuthor(ctx, "myorg", "myrepo", 30)
	require.NoError(t, err)
	assert.True(t, isAuthor)
}

func TestIsAuthenticatedUserMRAuthor_Mismatch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	mockApproverIdentity(t, mux, "review-bot", "someone-else")

	isAuthor, err := client.isAuthenticatedUserMRAuthor(ctx, "myorg", "myrepo", 30)
	require.NoError(t, err)
	assert.False(t, isAuthor)
}

func TestIsAuthenticatedUserMRAuthor_PullRequestInfoError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]string{"username": "review-bot"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{"message": "boom"})
	})

	_, err := client.isAuthenticatedUserMRAuthor(ctx, "myorg", "myrepo", 30)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get merge request !30 author")
}

func TestIsAuthenticatedUserMRAuthor_EmptyAuthUser(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	// An empty authenticated username (never expected from a real 200
	// response) must fail closed rather than compare equal to an equally
	// empty MR author username.
	mockApproverIdentity(t, mux, "", "")

	isAuthor, err := client.isAuthenticatedUserMRAuthor(ctx, "myorg", "myrepo", 30)
	require.Error(t, err)
	assert.False(t, isAuthor)
	assert.Contains(t, err.Error(), "empty username")
}

func TestIsAuthenticatedUserMRAuthor_EmptyMRAuthor(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()
	mockApproverIdentity(t, mux, "review-bot", "")

	isAuthor, err := client.isAuthenticatedUserMRAuthor(ctx, "myorg", "myrepo", 30)
	require.Error(t, err)
	assert.False(t, isAuthor)
	assert.Contains(t, err.Error(), "empty author username")
}

func TestCreatePullRequestReview_Approve_403NoFallback(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	noteCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{
			"message": "403 Forbidden",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		noteCalled = true
		writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1})
	})

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "LGTM!", "sha123", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
	assert.False(t, noteCalled, "non-401 approve failures must not fall back to a note")
}

// TestCreatePullRequestReview_Approve_SkipsCallWhenAuthorMatchesNoteFailure
// covers the pre-call skip path (matching bot/author identity, so the
// approve call is never attempted) when the fallback note itself fails to
// post. The /approve handler below is registered only to assert it is
// never reached; the 401 it would return is irrelevant here because the
// pre-call identity check short-circuits before any approve call is made.
func TestCreatePullRequestReview_Approve_SkipsCallWhenAuthorMatchesNoteFailure(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	approveCalled := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/approve", func(w http.ResponseWriter, r *http.Request) {
		approveCalled = true
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests/30/notes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusInternalServerError, map[string]string{
			"message": "boom",
		})
	})
	mockApproverIdentity(t, mux, "review-bot", "review-bot")

	err := client.CreatePullRequestReview(ctx, "myorg", "myrepo", 30, "APPROVE", "", "sha123", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "post approval fallback comment")
	assert.False(t, approveCalled, "matching identity must skip the approve call outright, not reach it and recover from a 401")
}

func TestIsCredentialFailure(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{name: "empty", msg: "", want: false},
		{name: "generic 401", msg: "401 Unauthorized", want: false},
		{name: "unauthorized only", msg: "Unauthorized", want: false},
		{name: "padded case", msg: "  401 UNAUTHORIZED  ", want: false},
		{name: "cannot approve own", msg: "You cannot approve your own merge request", want: false},
		{name: "author cannot approve", msg: "Author cannot approve this merge request", want: false},
		{name: "invalid token", msg: "401 Unauthorized: invalid token", want: true},
		{name: "bad credentials", msg: "Bad credentials", want: true},
		{name: "access token expired", msg: "access token expired", want: true},
		{name: "token revoked", msg: "Token is invalid or revoked", want: true},
		{name: "insufficient scope", msg: "insufficient_scope", want: true},
		{name: "not authenticated", msg: "not authenticated", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isCredentialFailure(tt.msg))
		})
	}
}

func TestCreateRepoSecret_MaskedFallback(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body map[string]any
		readJSONBody(t, r, &body)
		if body["masked"] == true {
			writeJSON(t, w, http.StatusBadRequest, map[string]string{
				"message": "This variable can not be masked",
			})
			return
		}
		assert.Equal(t, false, body["masked"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"key": "SHORT"})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", "SHORT", "ab")
	require.NoError(t, err)
	assert.Equal(t, 2, callCount, "should retry with masked:false after 400")
}

func TestCreateRepoSecret_Upsert(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		callCount++
		writeJSON(t, w, http.StatusConflict, map[string]string{
			"message": "MY_SECRET has already been taken",
		})
	})

	updated := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/MY_SECRET", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, "newvalue", body["value"])
		assert.Equal(t, true, body["protected"])
		// Replacing a file-type variable must convert it to an env var.
		assert.Equal(t, "env_var", body["variable_type"])
		updated = true
		writeJSON(t, w, http.StatusOK, map[string]any{"key": "MY_SECRET"})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", "MY_SECRET", "newvalue")
	require.NoError(t, err)
	assert.Equal(t, 1, callCount)
	assert.True(t, updated)
}

func TestCreateRepoSecret_MaskedFallbackNotOnNonMaskError(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusBadRequest, map[string]string{
			"message": "key is invalid",
		})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", "BAD_KEY!", "value")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "key is invalid")
}

func TestCreateRepoSecret_MaskingRequiredNoUnmaskedFallback(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, true, body["masked"], "must never send masked:false")
		writeJSON(t, w, http.StatusBadRequest, map[string]string{
			"message": "This variable can not be masked",
		})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", forge.SecretOpenAIAPIKey, "sk-valid-looking-key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be stored unmasked")
	assert.Equal(t, 1, callCount, "must not retry with masked:false")
}

func TestUpdateRepoSecret_MaskingRequiredNoUnmaskedFallback(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]string{
			"message": forge.SecretOpenAIAPIKey + " has already been taken",
		})
	})

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/"+forge.SecretOpenAIAPIKey, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, true, body["masked"], "must never send masked:false")
		writeJSON(t, w, http.StatusBadRequest, map[string]string{
			"message": "This variable can not be masked",
		})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", forge.SecretOpenAIAPIKey, "sk-valid-looking-key")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be stored unmasked")
	assert.Equal(t, 1, callCount, "must not retry with masked:false")
}

// genericValueInvalid is the 400 body some GitLab instances return when a
// value cannot be masked (e.g. it is shorter than 8 characters), without
// mentioning masking.
var genericValueInvalid = map[string]any{"message": map[string]any{"value": []string{"is invalid"}}}

func TestCreateRepoSecret_MaskedFallbackOnGenericValueInvalid(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body map[string]any
		readJSONBody(t, r, &body)
		if body["masked"] == true {
			writeJSON(t, w, http.StatusBadRequest, genericValueInvalid)
			return
		}
		assert.Equal(t, "seqe-ai", body["value"])
		assert.Equal(t, true, body["protected"])
		writeJSON(t, w, http.StatusCreated, map[string]any{"key": forge.SecretGCPProjectID})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", forge.SecretGCPProjectID, "seqe-ai")
	require.NoError(t, err)
	assert.Equal(t, 2, callCount, "should retry with masked:false after generic value error")
}

func TestUpdateRepoSecret_MaskedFallbackOnGenericValueInvalid(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]string{
			"message": forge.SecretGCPProjectID + " has already been taken",
		})
	})

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables/"+forge.SecretGCPProjectID, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		assert.Equal(t, http.MethodPut, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		if body["masked"] == true {
			writeJSON(t, w, http.StatusBadRequest, genericValueInvalid)
			return
		}
		writeJSON(t, w, http.StatusOK, map[string]any{"key": forge.SecretGCPProjectID})
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", forge.SecretGCPProjectID, "seqe-ai")
	require.NoError(t, err)
	assert.Equal(t, 2, callCount, "should retry PUT with masked:false after generic value error")
}

func TestCreateRepoSecret_MaskingRequiredGenericValueInvalid(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	callCount := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		callCount++
		var body map[string]any
		readJSONBody(t, r, &body)
		assert.Equal(t, true, body["masked"], "must never send masked:false")
		writeJSON(t, w, http.StatusBadRequest, genericValueInvalid)
	})

	err := client.CreateRepoSecret(ctx, "myorg", "myrepo", forge.SecretOpenAIAPIKey, "short")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be stored unmasked")
	assert.Equal(t, 1, callCount, "must not retry with masked:false")
}

func TestMaskingRequired_JiraSecrets(t *testing.T) {
	assert.True(t, maskingRequired(forge.SecretJiraToken), "the Jira token is a bearer credential")
	assert.False(t, maskingRequired(forge.SecretJiraEmail), "the Jira account email is not a bearer credential")
	assert.True(t, maskingRequired(forge.SecretJiraClientSecret), "the Jira OAuth client secret mints bearer credentials")
	assert.False(t, maskingRequired(forge.SecretJiraClientID), "the Jira OAuth client ID is not a bearer credential")
}

func TestIsMaskingError(t *testing.T) {
	tests := []struct {
		name   string
		status int
		msg    string
		want   bool
	}{
		{name: "explicit mask message", status: http.StatusBadRequest, msg: "This variable can not be masked", want: true},
		{name: "generic value invalid", status: http.StatusBadRequest, msg: "value: [is invalid]", want: true},
		{name: "value invalid among other fields", status: http.StatusBadRequest, msg: "key: [is too long]; value: [is invalid]", want: true},
		{name: "key invalid", status: http.StatusBadRequest, msg: "key: [is invalid]", want: false},
		{name: "plain key is invalid", status: http.StatusBadRequest, msg: "key is invalid", want: false},
		{name: "value too long", status: http.StatusBadRequest, msg: "value: [is too long]", want: false},
		{name: "value invalid wrong status", status: http.StatusUnprocessableEntity, msg: "value: [is invalid]", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isMaskingError(&APIError{StatusCode: tt.status, Message: tt.msg}))
		})
	}
}

func TestCreatePipelineSchedule_CleansUpOnVariableFailure(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	scheduleDeleted := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeJSON(t, w, http.StatusCreated, map[string]any{"id": 77})
			return
		}
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/77/variables", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusBadRequest, map[string]string{"message": "invalid"})
	})
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/pipeline_schedules/77", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			scheduleDeleted = true
			w.WriteHeader(http.StatusNoContent)
		}
	})

	id, err := client.CreatePipelineSchedule(ctx, "myorg", "myrepo", "main", "test", "0 * * * *", map[string]string{"VAR": "val"})
	require.Error(t, err)
	assert.Equal(t, int64(0), id)
	assert.True(t, scheduleDeleted, "orphaned schedule should be cleaned up")
}

func TestListOrgRepos_ExcludesInternal(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/groups/myorg/projects", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"id": 1, "name": "public-proj", "path_with_namespace": "myorg/public-proj",
				"default_branch": "main", "visibility": "public", "archived": false},
			{"id": 2, "name": "internal-proj", "path_with_namespace": "myorg/internal-proj",
				"default_branch": "main", "visibility": "internal", "archived": false},
			{"id": 3, "name": "private-proj", "path_with_namespace": "myorg/private-proj",
				"default_branch": "main", "visibility": "private", "archived": false},
		})
	})

	repos, err := client.ListOrgRepos(ctx, "myorg", false)
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "myorg/public-proj", repos[0].FullName)
}

func TestListOrgRepos_IncludesSubgroups(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/groups/myorg/projects", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.URL.Query().Get("include_subgroups"))
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{
				"id": 1, "name": "sub-project", "path_with_namespace": "myorg/sub/sub-project",
				"default_branch": "main", "visibility": "public", "archived": false,
			},
		})
	})

	repos, err := client.ListOrgRepos(ctx, "myorg", false)
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "myorg/sub/sub-project", repos[0].FullName)
}

func TestCreateChangeProposal_Error(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnprocessableEntity, map[string]string{
			"message": "Validation failed",
		})
	})

	_, err := client.CreateChangeProposal(ctx, "myorg", "myrepo", "Title", "Body", "head", "base")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Validation failed")
}

func TestGetAuthenticatedUser_Error(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusUnauthorized, map[string]string{
			"message": "401 Unauthorized",
		})
	})

	_, err := client.GetAuthenticatedUser(ctx)
	require.Error(t, err)
}

func TestGetAuthenticatedUserIdentity_Fallbacks(t *testing.T) {
	t.Run("name and email present", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id": 42, "username": "jdoe", "name": "Jane Doe", "email": "jane@example.com",
			})
		})
		id, err := client.GetAuthenticatedUserIdentity(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "Jane Doe", id.Name)
		assert.Equal(t, "jane@example.com", id.Email)
	})

	t.Run("empty name falls back to username", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id": 42, "username": "jdoe", "name": "", "email": "jane@example.com",
			})
		})
		id, err := client.GetAuthenticatedUserIdentity(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "jdoe", id.Name)
	})

	t.Run("empty email falls back to noreply using baseURL host", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, map[string]any{
				"id": 42, "username": "jdoe", "name": "Jane Doe", "email": "",
			})
		})
		id, err := client.GetAuthenticatedUserIdentity(context.Background())
		require.NoError(t, err)
		assert.Contains(t, id.Email, "42+jdoe@users.noreply.")
	})

	t.Run("empty email uses gitlab.com domain for default baseURL", func(t *testing.T) {
		client, err := New("test-token")
		require.NoError(t, err)
		// Can't call the API on real gitlab.com, but verify the baseURL hostname logic
		u, _ := url.Parse(client.baseURL)
		assert.Equal(t, "gitlab.com", u.Hostname())
	})
}

func TestCreateChangeProposal_NoChanges(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]string{
			"message": "No commits between base and head",
		})
	})

	_, err := client.CreateChangeProposal(ctx, "owner", "repo", "Title", "Body", "head", "base")
	require.Error(t, err)
	assert.True(t, forge.IsNoChanges(err), "expected ErrNoChanges, got: %v", err)
}

func TestCreateBranch_AlreadyExists400(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/owner%2Frepo", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{
			"id": 1, "name": "repo", "path_with_namespace": "owner/repo",
			"default_branch": "main", "visibility": "public",
		})
	})

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/repository/branches", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusBadRequest, map[string]string{
			"message": "Branch already exists",
		})
	})

	err := client.CreateBranch(ctx, "owner", "repo", "feature")
	require.Error(t, err)
	assert.True(t, forge.IsAlreadyExists(err), "expected ErrAlreadyExists, got: %v", err)
}

func TestCommitFilesImpl_BranchProtected(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/repository/tree", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{})
	})

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/repository/commits", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusForbidden, map[string]string{
			"message": "You are not allowed to push into this branch. Branch is protected.",
		})
	})

	_, err := client.CommitFilesToBranch(ctx, "owner", "repo", "main", "test", []forge.TreeFile{
		{Path: "new.txt", Content: []byte("hello"), Mode: "100644"},
	})
	require.Error(t, err)
	assert.True(t, forge.IsBranchProtected(err), "expected ErrBranchProtected, got: %v", err)
}

func TestCommitFilesImpl_NonFastForward(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/repository/tree", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]any{})
	})

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/repository/commits", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]string{
			"message": "Could not update refs/heads/main. Please refresh and try again.",
		})
	})

	_, err := client.CommitFilesToBranch(ctx, "owner", "repo", "main", "test", []forge.TreeFile{
		{Path: "new.txt", Content: []byte("hello"), Mode: "100644"},
	})
	require.Error(t, err)
	assert.True(t, forge.IsNonFastForward(err), "expected ErrNonFastForward, got: %v", err)
}

func TestListOpenIssues_LabelEncoding(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/owner%2Frepo/issues", func(w http.ResponseWriter, r *http.Request) {
		labels := r.URL.Query().Get("labels")
		assert.Equal(t, "bug fix,feature&request", labels)
		writeJSON(t, w, http.StatusOK, []map[string]any{})
	})

	_, err := client.ListOpenIssues(ctx, "owner", "repo", "bug fix", "feature&request")
	require.NoError(t, err)
}

// ---------------------------------------------------------------------------
// DeleteRef tests
// ---------------------------------------------------------------------------

func TestDeleteRef_Branch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	called := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/repository/branches/feature-branch", func(w http.ResponseWriter, r *http.Request) {
		called = true
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeleteRef(ctx, "myorg", "myrepo", "heads/feature-branch")
	require.NoError(t, err)
	assert.True(t, called)
}

func TestDeleteRef_Tag(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	called := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/repository/tags/v1.0", func(w http.ResponseWriter, r *http.Request) {
		called = true
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeleteRef(ctx, "myorg", "myrepo", "tags/v1.0")
	require.NoError(t, err)
	assert.True(t, called)
}

func TestDeleteRef_NotFound(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/repository/branches/gone", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	err := client.DeleteRef(ctx, "myorg", "myrepo", "heads/gone")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
}

func TestDeleteRef_UnsupportedPrefix(t *testing.T) {
	client, _ := setupTest(t)
	ctx := context.Background()

	err := client.DeleteRef(ctx, "myorg", "myrepo", "pull/123/head")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported ref path format")
}

func TestDeleteBranch(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	called := false
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/repository/branches/fullsend%2Fscaffold-install", func(w http.ResponseWriter, r *http.Request) {
		called = true
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusNoContent)
	})

	err := client.DeleteBranch(ctx, "myorg", "myrepo", "fullsend/scaffold-install")
	require.NoError(t, err)
	assert.True(t, called)
}

func TestDeleteBranch_NotFound(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/repository/branches/gone", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	err := client.DeleteBranch(ctx, "myorg", "myrepo", "gone")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
}

// ---------------------------------------------------------------------------
// CreateCrossRepoChangeProposal tests
// ---------------------------------------------------------------------------

func TestCreateCrossRepoChangeProposal(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	// Upstream lives in a nested group; the fork has a different name to
	// confirm the fork's own repo name (not upstream's) is used.
	mux.HandleFunc("/api/v4/projects/kernel-qe%2Fsustaining-engineering%2Fseqe", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, map[string]any{
			"id": 4242, "name": "seqe", "path_with_namespace": "kernel-qe/sustaining-engineering/seqe",
		})
	})
	mux.HandleFunc("/api/v4/projects/iwienand%2Fseqe-fork/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]any
		readJSONBody(t, r, &body)
		// Bare branch name — never GitHub's "owner:branch" syntax.
		assert.Equal(t, "fullsend/scaffold-install", body["source_branch"])
		assert.Equal(t, "master", body["target_branch"])
		assert.InDelta(t, 4242, body["target_project_id"], 0)
		assert.Equal(t, "Scaffold", body["title"])
		assert.Equal(t, "Scaffold body", body["description"])
		assert.NotContains(t, body, "source_project_id")

		writeJSON(t, w, http.StatusCreated, map[string]any{
			"iid":           7,
			"title":         "Scaffold",
			"web_url":       "https://gitlab.example.com/kernel-qe/sustaining-engineering/seqe/-/merge_requests/7",
			"source_branch": "fullsend/scaffold-install",
			"target_branch": "master",
		})
	})

	cp, err := client.CreateCrossRepoChangeProposal(ctx,
		"kernel-qe/sustaining-engineering", "seqe", "iwienand", "seqe-fork",
		"Scaffold", "Scaffold body", "fullsend/scaffold-install", "master")
	require.NoError(t, err)
	assert.Equal(t, 7, cp.Number)
	assert.Equal(t, "Scaffold", cp.Title)
	assert.Equal(t, "https://gitlab.example.com/kernel-qe/sustaining-engineering/seqe/-/merge_requests/7", cp.URL)
	assert.Equal(t, "fullsend/scaffold-install", cp.Head)
	assert.Equal(t, "iwienand/seqe-fork", cp.HeadRepo)
	assert.Equal(t, "master", cp.Base)
}

func TestCreateCrossRepoChangeProposal_TargetNotFound(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/upstream%2Frepo", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "404 Project Not Found"})
	})
	mux.HandleFunc("/api/v4/projects/fork%2Frepo/merge_requests", func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("merge request must not be created when the target project lookup fails")
	})

	cp, err := client.CreateCrossRepoChangeProposal(ctx, "upstream", "repo", "fork", "repo", "t", "b", "feature", "main")
	require.Error(t, err)
	assert.Nil(t, cp)
	assert.True(t, forge.IsNotFound(err), "expected ErrNotFound, got: %v", err)
	assert.Contains(t, err.Error(), "resolve target project")
}

func TestCreateCrossRepoChangeProposal_MissingTargetID(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/upstream%2Frepo", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"name": "repo"})
	})

	_, err := client.CreateCrossRepoChangeProposal(ctx, "upstream", "repo", "fork", "repo", "t", "b", "feature", "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no ID")
}

func TestCreateCrossRepoChangeProposal_AlreadyExists(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	mux.HandleFunc("/api/v4/projects/upstream%2Frepo", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"id": 1, "name": "repo"})
	})
	mux.HandleFunc("/api/v4/projects/fork%2Frepo/merge_requests", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusConflict, map[string]any{
			"message": []string{"Another open merge request already exists for this source branch: !3"},
		})
	})

	_, err := client.CreateCrossRepoChangeProposal(ctx, "upstream", "repo", "fork", "repo", "t", "b", "feature", "main")
	require.Error(t, err)
	assert.True(t, forge.IsAlreadyExists(err), "expected ErrAlreadyExists, got: %v", err)
}

func TestGetRepoSecretProtection(t *testing.T) {
	ctx := context.Background()
	const path = "/api/v4/projects/myorg%2Fmyrepo/variables/K"
	for _, tc := range []struct {
		name string
		body map[string]any
		want forge.SecretProtection
	}{
		{"masked and protected", map[string]any{"key": "K", "value": "v", "masked": true, "protected": true}, forge.SecretProtection{Exists: true, Masked: true, Protected: true}},
		{"unmasked", map[string]any{"key": "K", "masked": false, "protected": true}, forge.SecretProtection{Exists: true, Protected: true}},
		{"unprotected", map[string]any{"key": "K", "masked": true, "protected": false}, forge.SecretProtection{Exists: true, Masked: true}},
		{"env var", map[string]any{"key": "K", "masked": true, "protected": true, "variable_type": "env_var"}, forge.SecretProtection{Exists: true, Masked: true, Protected: true}},
		{"file type", map[string]any{"key": "K", "masked": true, "protected": true, "variable_type": "file"}, forge.SecretProtection{Exists: true, Masked: true, Protected: true, FileType: true}},
		{"wildcard scope", map[string]any{"key": "K", "masked": true, "protected": true, "environment_scope": "*"}, forge.SecretProtection{Exists: true, Masked: true, Protected: true}},
		{"environment scope", map[string]any{"key": "K", "masked": true, "protected": true, "environment_scope": "production"}, forge.SecretProtection{Exists: true, Masked: true, Protected: true, EnvironmentScoped: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, mux := setupTest(t)
			called := false
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				called = true
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "*", r.URL.Query().Get("filter[environment_scope]"), "the lookup must be limited to the wildcard scope")
				writeJSON(t, w, http.StatusOK, tc.body)
			})
			got, err := client.GetRepoSecretProtection(ctx, "myorg", "myrepo", "K")
			require.NoError(t, err)
			assert.True(t, called, "the registered handler must serve the request")
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("missing", func(t *testing.T) {
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusNotFound)
		})
		got, err := client.GetRepoSecretProtection(ctx, "myorg", "myrepo", "K")
		require.NoError(t, err)
		assert.True(t, called, "the handler must report the 404, not ServeMux's default")
		assert.False(t, got.Exists)
	})

	t.Run("unexpected status", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		_, err := client.GetRepoSecretProtection(ctx, "myorg", "myrepo", "K")
		require.Error(t, err)
	})
}

func TestListProtectedBranches_IncludesWildcardRules(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	handlerCalls := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		handlerCalls++
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"name": "main", "push_access_levels": []map[string]any{{"access_level": 40, "access_level_description": "Maintainers"}}, "merge_access_levels": []map[string]any{{"access_level": 30, "access_level_description": "Developers + Maintainers"}}},
			{"name": "release/*", "unprotect_access_levels": []map[string]any{{"access_level": 40, "access_level_description": "Maintainers"}}, "push_access_levels": []map[string]any{{"access_level": 0, "access_level_description": "No one"}}, "merge_access_levels": []map[string]any{{"access_level": 40, "access_level_description": "Maintainers"}}},
		})
	})

	rules, err := client.ListProtectedBranches(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	assert.Equal(t, 1, handlerCalls)
	require.Len(t, rules, 2)
	assert.Equal(t, "main", rules[0].Name)
	assert.Equal(t, "release/*", rules[1].Name)
	assert.Equal(t, 40, rules[1].MergeAccessLevels[0].AccessLevel)
	assert.Equal(t, []forge.ProtectedBranchAccess{{AccessLevel: 40}}, rules[1].UnprotectAccessLevels)
}

func TestListProtectedBranches_ErrorStatus(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	handlerCalls := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_branches", func(w http.ResponseWriter, r *http.Request) {
		handlerCalls++
		w.WriteHeader(http.StatusForbidden)
	})

	_, err := client.ListProtectedBranches(ctx, "myorg", "myrepo")
	require.Error(t, err)
	assert.Equal(t, 1, handlerCalls)
}

func TestListProtectedTags(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	handlerCalls := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_tags", func(w http.ResponseWriter, r *http.Request) {
		handlerCalls++
		assert.Equal(t, http.MethodGet, r.Method)
		writeJSON(t, w, http.StatusOK, []map[string]any{
			{"name": "v1.0.0"},
			{"name": "release-*"},
		})
	})

	tags, err := client.ListProtectedTags(ctx, "myorg", "myrepo")
	require.NoError(t, err)
	assert.Equal(t, 1, handlerCalls)
	assert.Equal(t, []string{"v1.0.0", "release-*"}, tags)
}

func TestListProtectedTags_ErrorStatus(t *testing.T) {
	client, mux := setupTest(t)
	ctx := context.Background()

	handlerCalls := 0
	mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/protected_tags", func(w http.ResponseWriter, r *http.Request) {
		handlerCalls++
		w.WriteHeader(http.StatusForbidden)
	})

	_, err := client.ListProtectedTags(ctx, "myorg", "myrepo")
	require.Error(t, err)
	assert.Equal(t, 1, handlerCalls)
}

func TestRepoVariableWildcardLifecyclePreservesNamedScope(t *testing.T) {
	client, mux := setupTest(t)
	values := map[string]string{"*": "old", "production": "keep"}
	handleTracked(t, mux, "/api/v4/projects/myorg%2Fmyrepo/variables", func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, "*", body["environment_scope"])
		writeJSON(t, w, http.StatusConflict, map[string]string{"message": "duplicate"})
	})
	handleTracked(t, mux, "/api/v4/projects/myorg%2Fmyrepo/variables/MY_VAR", func(w http.ResponseWriter, r *http.Request) {
		scope := r.URL.Query().Get("filter[environment_scope]")
		require.Equal(t, "*", scope, "ambiguous multi-scope keys must be filtered")
		switch r.Method {
		case http.MethodGet:
			writeJSON(t, w, http.StatusOK, map[string]string{"key": "MY_VAR", "value": values[scope], "environment_scope": scope})
		case http.MethodPut:
			var body map[string]string
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			values[scope] = body["value"]
			writeJSON(t, w, http.StatusOK, map[string]string{"key": "MY_VAR"})
		case http.MethodDelete:
			delete(values, scope)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})
	ctx := context.Background()
	value, present, err := client.GetRepoVariable(ctx, "myorg", "myrepo", "MY_VAR")
	require.NoError(t, err)
	require.True(t, present)
	require.Equal(t, "old", value)
	require.NoError(t, client.CreateOrUpdateRepoVariable(ctx, "myorg", "myrepo", "MY_VAR", "new"))
	require.Equal(t, "new", values["*"])
	require.Equal(t, "keep", values["production"])
	require.NoError(t, client.DeleteRepoVariable(ctx, "myorg", "myrepo", "MY_VAR"))
	require.Equal(t, map[string]string{"production": "keep"}, values)
}

func TestInheritedVariableNonBlankMetadataAndPrecedence(t *testing.T) {
	client, mux := setupTest(t)
	handleTracked(t, mux, "/api/v4/groups/top/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_AUDIENCE", "value": "ancestor"}})
	})
	handleTracked(t, mux, "/api/v4/groups/top%2Fsub/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_AUDIENCE", "value": " \n"}, {"key": "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID", "value": "sensitive-placeholder"}})
	})
	handleTracked(t, mux, "/api/v4/admin/ci/variables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusOK, []map[string]string{{"key": "FULLSEND_OPENAI_AUDIENCE", "value": "instance"}})
	})
	vars, err := client.ListInheritedRepoVariables(context.Background(), "top", "sub/proj")
	require.NoError(t, err)
	require.Len(t, vars, 2)
	for _, v := range vars {
		require.Empty(t, v.Value, "sensitive values must not escape the adapter")
		require.NotNil(t, v.NonBlank)
		require.Equal(t, v.Name == "FULLSEND_OPENAI_SERVICE_ACCOUNT_ID", *v.NonBlank)
	}
}

func TestOpenAIWIFFileVariablePresence(t *testing.T) {
	for _, value := range []string{"", " \n"} {
		t.Run(fmt.Sprintf("value=%q", value), func(t *testing.T) {
			client, mux := setupTest(t)
			handleTracked(t, mux, "/api/v4/projects/myorg%2Fmyrepo/variables/FULLSEND_OPENAI_AUDIENCE", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "*", r.URL.Query().Get("filter[environment_scope]"))
				writeJSON(t, w, http.StatusOK, map[string]any{"value": value, "variable_type": "file", "masked": true})
			})
			variable, exists, err := client.GetRepoVariableInfo(context.Background(), "myorg", "myrepo", forge.VarOpenAIAudience)
			require.NoError(t, err)
			assert.True(t, exists)
			assert.True(t, variable.FileType)
			assert.True(t, variable.Masked)
			assert.Equal(t, value, variable.Value)
			for _, scope := range []string{"group", "instance"} {
				path := "/api/v4/groups/myorg/variables"
				if scope == "instance" {
					path = "/api/v4/admin/ci/variables"
				}
				handleTracked(t, mux, path, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(t, w, http.StatusOK, []map[string]string{{"key": forge.VarOpenAIAudience, "value": value, "variable_type": "file", "environment_scope": "*"}})
				})
			}
			vars, err := client.ListInheritedRepoVariables(context.Background(), "myorg", "myrepo")
			require.NoError(t, err)
			require.Len(t, vars, 1)
			require.NotNil(t, vars[0].NonBlank)
			assert.True(t, *vars[0].NonBlank)
			assert.Empty(t, vars[0].Value)
			instance, err := client.ListInstanceVariables(context.Background())
			require.NoError(t, err)
			require.Len(t, instance, 1)
			require.NotNil(t, instance[0].NonBlank)
			assert.True(t, *instance[0].NonBlank)
		})
	}
}

func TestProjectLease(t *testing.T) {
	ctx := context.Background()
	const collection = "/api/v4/projects/myorg%2Fmyrepo/variables"
	const item = collection + "/LEASE"

	t.Run("acquire creates the variable", func(t *testing.T) {
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc(collection, func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodPost, r.Method)
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "LEASE", body["key"])
			assert.Equal(t, "holder-a", body["value"])
			writeJSON(t, w, http.StatusCreated, map[string]any{"key": "LEASE"})
		})
		ok, err := client.AcquireProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a")
		require.NoError(t, err)
		assert.True(t, called, "the registered handler must serve the request")
		assert.True(t, ok)
	})

	for name, status := range map[string]int{"conflict": http.StatusConflict, "already taken": http.StatusBadRequest} {
		t.Run("acquire reports a held lease ("+name+")", func(t *testing.T) {
			client, mux := setupTest(t)
			called := false
			mux.HandleFunc(collection, func(w http.ResponseWriter, r *http.Request) {
				called = true
				writeJSON(t, w, status, map[string]any{"message": map[string]any{"key": []string{"has already been taken"}}})
			})
			ok, err := client.AcquireProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-b")
			require.NoError(t, err)
			assert.True(t, called, "the registered handler must serve the request")
			assert.False(t, ok)
		})
	}

	t.Run("acquire reports other failures", func(t *testing.T) {
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc(collection, func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusForbidden)
		})
		ok, err := client.AcquireProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a")
		require.Error(t, err)
		assert.True(t, called, "the registered handler must serve the request")
		assert.False(t, ok)
	})

	t.Run("release deletes only the holder's own lease", func(t *testing.T) {
		client, mux := setupTest(t)
		var current = "holder-a"
		deleted := false
		mux.HandleFunc(item, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "*", r.URL.Query().Get("filter[environment_scope]"))
			switch r.Method {
			case http.MethodGet:
				writeJSON(t, w, http.StatusOK, map[string]any{"key": "LEASE", "value": current})
			case http.MethodDelete:
				deleted = true
				w.WriteHeader(http.StatusNoContent)
			}
		})
		require.NoError(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-b"))
		assert.False(t, deleted, "another holder's lease is left alone")
		require.NoError(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a"))
		assert.True(t, deleted)
	})

	t.Run("release of a missing lease is a no-op", func(t *testing.T) {
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc(item, func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodGet, r.Method)
			w.WriteHeader(http.StatusNotFound)
		})
		require.NoError(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a"))
		assert.True(t, called, "the registered handler must serve the request")
	})

	t.Run("release reports lookup and delete failures", func(t *testing.T) {
		client, mux := setupTest(t)
		fail := http.MethodGet
		mux.HandleFunc(item, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && fail == http.MethodGet {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.Method == http.MethodGet {
				writeJSON(t, w, http.StatusOK, map[string]any{"value": "holder-a"})
				return
			}
			w.WriteHeader(http.StatusForbidden)
		})
		require.Error(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a"))
		fail = http.MethodDelete
		require.Error(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a"))
	})

	t.Run("release never retries an ambiguously completed delete", func(t *testing.T) {
		client, mux := setupTest(t)
		// A's first DELETE removes its lease server-side but the response is
		// an error. B then acquires the variable. A must not retry the DELETE
		// and thereby remove B's lease.
		current := "holder-a"
		deletes := 0
		mux.HandleFunc(item, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeJSON(t, w, http.StatusOK, map[string]any{"key": "LEASE", "value": current})
			case http.MethodDelete:
				deletes++
				current = "holder-b"
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
		err := client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a")
		require.Error(t, err)
		assert.Equal(t, 1, deletes, "the lease DELETE is sent exactly once")
		assert.Equal(t, "holder-b", current, "the new holder's lease is left alone")
	})

	// Documents the known limitation of a CI-variable backend: GitLab has no
	// conditional delete, so a lease replaced between the holder check and the
	// DELETE is removed. See the ReleaseProjectLease doc comment.
	t.Run("release removes a lease replaced between the check and the delete", func(t *testing.T) {
		client, mux := setupTest(t)
		current := "holder-a"
		deleted := false
		mux.HandleFunc(item, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeJSON(t, w, http.StatusOK, map[string]any{"key": "LEASE", "value": current})
				// Between the GET and the DELETE, holder-a's lease is replaced
				// by holder-b's.
				current = "holder-b"
			case http.MethodDelete:
				deleted = true
				w.WriteHeader(http.StatusNoContent)
			}
		})
		require.NoError(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a"))
		assert.True(t, deleted, "the unconditional DELETE removes whichever lease is present")
		assert.Equal(t, "holder-b", current)
	})

	t.Run("release tolerates a lease deleted concurrently", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc(item, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeJSON(t, w, http.StatusOK, map[string]any{"value": "holder-a"})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		require.NoError(t, client.ReleaseProjectLease(ctx, "myorg", "myrepo", "LEASE", "holder-a"))
	})
}

func TestListBranchRulesets_NotSupported(t *testing.T) {
	client, _ := setupTest(t)

	rulesets, err := client.ListBranchRulesets(context.Background(), "myorg", "myrepo", "main")
	require.ErrorIs(t, err, forge.ErrNotSupported)
	require.Nil(t, rulesets)
}

func TestEligibleCodeOwners_NotSupported(t *testing.T) {
	client, _ := setupTest(t)

	eligible, err := client.EligibleCodeOwners(context.Background(), "myorg", "myrepo", []string{"@myorg/team"})
	require.ErrorIs(t, err, forge.ErrNotSupported)
	require.Nil(t, eligible)
}
