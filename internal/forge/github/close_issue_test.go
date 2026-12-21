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

func TestCloseIssueWithReason(t *testing.T) {
	for _, reason := range []string{forge.IssueCloseReasonCompleted, forge.IssueCloseReasonNotPlanned, forge.IssueCloseReasonDuplicate} {
		t.Run(reason, func(t *testing.T) {
			var body map[string]string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Equal(t, "/repos/owner/repo/issues/42", r.URL.Path)
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			require.NoError(t, newTestClient(t, srv).CloseIssueWithReason(context.Background(), "owner", "repo", 42, reason))
			assert.Equal(t, map[string]string{"state": "closed", "state_reason": reason}, body)
		})
	}
}

func TestCloseIssueWithReasonRejectsUnsupportedReasonWithoutRequest(t *testing.T) {
	for _, reason := range []string{"", "not-planned", "not planned", "reopened", "wontfix"} {
		t.Run(reason, func(t *testing.T) {
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
			}))
			defer srv.Close()
			err := newTestClient(t, srv).CloseIssueWithReason(context.Background(), "owner", "repo", 42, reason)
			require.ErrorContains(t, err, "unsupported issue close reason")
			assert.Zero(t, requests)
		})
	}
}

func TestCloseIssueWithReasonReportsAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Validation Failed"}`))
	}))
	defer srv.Close()
	err := newTestClient(t, srv).CloseIssueWithReason(context.Background(), "owner", "repo", 42, forge.IssueCloseReasonDuplicate)
	require.Error(t, err)
}
