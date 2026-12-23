package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const repositoryMediaType = "application/vnd.github.v3.repository+json"

// teamRepoHandler answers GitHub's team repository check the way GitHub
// does: 204 with no body unless the request asks for the repository media
// type, 404 when the team has no access.
func teamRepoHandler(t *testing.T, perms map[string]string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		// /orgs/{org}/teams/{team}/repos/{owner}/{repo}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) != 7 || parts[0] != "orgs" || parts[2] != "teams" || parts[4] != "repos" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		org, team, owner, repo := parts[1], parts[3], parts[5], parts[6]
		perm, ok := perms[org+"/"+team]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Accept") != repositoryMediaType {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprintf(w, `{"full_name":%q,"permissions":{"admin":%t,"maintain":%t,"push":%t,"triage":%t,"pull":true}}`,
			owner+"/"+repo, perm == "admin", perm == "maintain" || perm == "admin",
			perm == "push" || perm == "maintain" || perm == "admin", perm != "pull")
	}
}

func TestEligibleCodeOwners_Teams(t *testing.T) {
	var accepts []string
	handler := teamRepoHandler(t, map[string]string{
		"owner/maintainers": "maintain",
		"owner/writers":     "push",
		"owner/readers":     "pull",
		"owner/triagers":    "triage",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepts = append(accepts, r.Header.Get("Accept"))
		handler(w, r)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo",
		[]string{"@owner/maintainers", "@owner/writers", "@owner/readers", "@owner/triagers", "@owner/missing"})
	require.NoError(t, err)
	assert.Equal(t, []string{"@owner/maintainers", "@owner/writers"}, got)
	for _, a := range accepts {
		assert.Equal(t, repositoryMediaType, a, "team check must ask for the repository media type")
	}
}

func TestEligibleCodeOwners_Users(t *testing.T) {
	roles := map[string]string{"alice": "write", "bob": "read", "carol": "admin", "dave": "maintain", "erin": "triage"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /repos/owner/repo/collaborators/{user}/permission
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) != 6 || parts[0] != "repos" || parts[3] != "collaborators" || parts[5] != "permission" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		user := parts[4]
		role, ok := roles[user]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Not Found"}`)
			return
		}
		fmt.Fprintf(w, `{"permission":%q,"role_name":%q}`, role, role)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo",
		[]string{"@alice", "@bob", "@carol", "@dave", "@erin", "@ghost"})
	require.NoError(t, err)
	assert.Equal(t, []string{"@alice", "@carol", "@dave"}, got)
}

func TestEligibleCodeOwners_NeverQualifyWithoutLookup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo",
		[]string{"dev@example.com", "@org/team/sub"})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestEligibleCodeOwners_LookupFailureFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo", []string{"@owner/maintainers"})
	require.Error(t, err)
	assert.Nil(t, got)
}
