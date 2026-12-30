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
		role, ok := roles[parts[4]]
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

// Team owners are not verified yet (#10719): the installer credential has
// no organization Members read, so a team never counts and is never looked
// up. The check also cannot verify an email address.
func TestEligibleCodeOwners_NeverQualifyWithoutLookup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo",
		[]string{"@owner/maintainers", "dev@example.com", "@org/team/sub"})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestEligibleCodeOwners_LookupFailureFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).EligibleCodeOwners(context.Background(), "owner", "repo", []string{"@alice"})
	require.Error(t, err)
	assert.Nil(t, got)
}
