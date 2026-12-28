package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestCommitStatus(t *testing.T) {
	want := forge.CommitStatus{Creator: "review[bot]", ID: 123, CreatedAt: "2026-01-01T12:00:00Z", Context: "fullsend/review", State: "pending", TargetURL: "https://example.com/run", Description: "Reviewing"}
	var posted map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		switch r.Method + " " + r.URL.Path {
		case "POST /repos/o/r/statuses/head":
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&posted))
			w.WriteHeader(201)
		case "GET /repos/o/r/commits/head/statuses":
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			if r.URL.Query().Get("page") == "1" {
				json.NewEncoder(w).Encode(make([]forge.CommitStatus, 100))
			} else {
				entry := struct {
					forge.CommitStatus
					Author map[string]string `json:"creator"`
				}{want, map[string]string{"login": want.Creator}}
				json.NewEncoder(w).Encode([]any{entry, forge.CommitStatus{Context: want.Context, State: "success"}})
			}
		case "GET /repos/o/r/commits/bad/statuses":
			w.Write([]byte("invalid"))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	ctx := t.Context()
	require.NoError(t, c.SetCommitStatus(ctx, "o", "r", "head", want))
	assert.Equal(t, map[string]string{"context": want.Context, "state": want.State, "description": want.Description, "target_url": want.TargetURL}, posted)
	got, err := c.GetCommitStatus(ctx, "o", "r", "head", "FULLSEND/REVIEW")
	require.NoError(t, err)
	assert.Equal(t, &want, got)
	got, err = c.GetCommitStatus(ctx, "o", "r", "head", "absent")
	require.NoError(t, err)
	assert.Nil(t, got)
	for _, sha := range []string{"bad", "forbidden"} {
		_, err = c.GetCommitStatus(ctx, "o", "r", sha, want.Context)
		require.Error(t, err)
	}
	require.Error(t, c.SetCommitStatus(ctx, "o", "r", "forbidden", want))
}

func TestCommitStatusRespectsRetryGuard(t *testing.T) {
	var posts, checks int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	ctx := forge.WithRetryGuard(t.Context(), func(context.Context) error {
		checks++
		if checks > 1 {
			return assert.AnError
		}
		return nil
	})
	err := newTestClient(t, srv).SetCommitStatus(ctx, "o", "r", "sha", forge.CommitStatus{State: "success", Context: "review"})
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, 1, posts)
}
