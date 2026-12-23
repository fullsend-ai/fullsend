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

// teamHandler answers both team lookups: GET /orgs/{org}/teams/{team} with
// the team's privacy, and the team repository check via teamRepoHandler.
// A team missing from privacy is reported as not found.
func teamHandler(t *testing.T, perms, privacy map[string]string) http.HandlerFunc {
	t.Helper()
	repoHandler := teamRepoHandler(t, perms)
	return func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) == 4 && parts[0] == "orgs" && parts[2] == "teams" {
			p, ok := privacy[parts[1]+"/"+parts[3]]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"slug":%q,"privacy":%q}`, parts[3], p)
			return
		}
		repoHandler(w, r)
	}
}

func TestEligibleCodeOwners_Teams(t *testing.T) {
	var accepts []string
	handler := teamHandler(t, map[string]string{
		"owner/maintainers": "maintain",
		"owner/writers":     "push",
		"owner/readers":     "pull",
		"owner/triagers":    "triage",
	}, map[string]string{
		"owner/maintainers": "closed",
		"owner/writers":     "closed",
		"owner/readers":     "closed",
		"owner/triagers":    "closed",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/repos/") {
			accepts = append(accepts, r.Header.Get("Accept"))
		}
		handler(w, r)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo",
		[]string{"@owner/maintainers", "@owner/writers", "@owner/readers", "@owner/triagers", "@owner/missing"})
	require.NoError(t, err)
	assert.Equal(t, []string{"@owner/maintainers", "@owner/writers"}, got)
	require.NotEmpty(t, accepts)
	for _, a := range accepts {
		assert.Equal(t, repositoryMediaType, a, "team check must ask for the repository media type")
	}
}

// GitHub ignores a secret team in a code owners file, even one with write
// access, so only a visible team with push access qualifies.
func TestEligibleCodeOwners_TeamVisibility(t *testing.T) {
	srv := httptest.NewServer(teamHandler(t, map[string]string{
		"owner/visible": "push",
		"owner/secret":  "push",
		"owner/hidden":  "push",
	}, map[string]string{
		"owner/visible": "closed",
		"owner/secret":  "secret",
		// owner/hidden: the team lookup returns 404.
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo",
		[]string{"@owner/visible", "@owner/secret", "@owner/hidden"})
	require.NoError(t, err)
	assert.Equal(t, []string{"@owner/visible"}, got)
}

func TestEligibleCodeOwners_TeamPrivacyFailureFailsClosed(t *testing.T) {
	repoHandler := teamRepoHandler(t, map[string]string{"owner/writers": "push"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 3 {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
			return
		}
		repoHandler(w, r)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo", []string{"@owner/writers"})
	require.Error(t, err)
	assert.Nil(t, got)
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

// A team response without a privacy field cannot show the team is
// visible, so the check fails closed instead of counting it.
func TestEligibleCodeOwners_TeamPrivacyMissingFailsClosed(t *testing.T) {
	repoHandler := teamRepoHandler(t, map[string]string{"owner/writers": "push"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 3 {
			fmt.Fprint(w, `{"slug":"writers"}`)
			return
		}
		repoHandler(w, r)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo", []string{"@owner/writers"})
	require.ErrorContains(t, err, "missing privacy")
	assert.Nil(t, got)
}
