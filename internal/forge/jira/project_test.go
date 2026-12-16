package jira

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestGetProjectProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodGet, r.Method)
			writeJSON(t, w, http.StatusOK, EntityPropertyValue{
				Key:   "fullsend.grants",
				Value: json.RawMessage(`{"repository":"acme/widget"}`),
			})
		})
		value, err := client.GetProjectProperty(ctx, "PROJ", "fullsend.grants")
		require.NoError(t, err)
		assert.JSONEq(t, `{"repository":"acme/widget"}`, string(value))
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("missing property", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusNotFound)
		})
		_, err := client.GetProjectProperty(ctx, "PROJ", "fullsend.grants")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFound)
		assert.Contains(t, err.Error(), "get project property fullsend.grants on PROJ")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("project key is escaped", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/a%2Fb/properties/k", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, EntityPropertyValue{Key: "k", Value: json.RawMessage(`1`)})
		})
		_, err := client.GetProjectProperty(ctx, "a/b", "k")
		require.NoError(t, err)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestSetProjectProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("puts the value", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{"level": "read"}, body)
			w.WriteHeader(http.StatusOK)
		})
		require.NoError(t, client.SetProjectProperty(ctx, "PROJ", "fullsend.grants", map[string]string{"level": "read"}))
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("oversized value is rejected before the request", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		big := strings.Repeat("x", maxPropertyBytes+1)
		err := client.SetProjectProperty(ctx, "PROJ", "fullsend.grants", big)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Jira's limit")
	})

	t.Run("unmarshalable value is rejected before the request", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		err := client.SetProjectProperty(ctx, "PROJ", "fullsend.grants", make(chan int))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "marshal project property value")
	})
}

func TestDeleteProjectProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		deleted := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		})
		require.NoError(t, client.DeleteProjectProperty(ctx, "PROJ", "fullsend.grants"))
		assert.True(t, deleted)
	})

	t.Run("missing property maps to ErrNotFound", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusNotFound)
		})
		err := client.DeleteProjectProperty(ctx, "PROJ", "fullsend.grants")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFound)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestAddProjectRoleActors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("posts the account IDs", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodPost, r.Method)
			var body roleActorsBody
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, []string{"5b10a2a3"}, body.User)
			writeJSON(t, w, http.StatusOK, ProjectRoleDetail{Name: "Developers"})
		})
		require.NoError(t, client.AddProjectRoleActors(ctx, "PROJ", "10001", []string{"5b10a2a3"}))
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("empty account list", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		err := client.AddProjectRoleActors(ctx, "PROJ", "10001", nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no account IDs")
	})

	t.Run("api error", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusForbidden, map[string]any{"errorMessages": []string{"no permission"}})
		})
		err := client.AddProjectRoleActors(ctx, "PROJ", "10001", []string{"5b10a2a3"})
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrForbidden)
		assert.Contains(t, err.Error(), "add actors to project role 10001 on PROJ")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestRemoveProjectRoleActor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("deletes by account ID", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Equal(t, "5b10a2a3", r.URL.Query().Get("user"))
			w.WriteHeader(http.StatusNoContent)
		})
		require.NoError(t, client.RemoveProjectRoleActor(ctx, "PROJ", "10001", "5b10a2a3"))
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("empty account ID", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		err := client.RemoveProjectRoleActor(ctx, "PROJ", "10001", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty account ID")
	})

	t.Run("api error", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusForbidden, map[string]any{"errorMessages": []string{"no permission"}})
		})
		err := client.RemoveProjectRoleActor(ctx, "PROJ", "10001", "5b10a2a3")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrForbidden)
		assert.Contains(t, err.Error(), "remove actor 5b10a2a3 from project role 10001 on PROJ")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	// A 404 on the DELETE is the check-then-delete race: the membership
	// read found the account, and it (or the role) was gone by the time
	// the removal landed. The non-member case never reaches this call —
	// callers gate it on ProjectRoleMembership — so the 404 surfaces as
	// a wrapped ErrNotFound rather than the caller's non-member no-op.
	t.Run("a missing actor maps to ErrNotFound", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusNotFound)
		})
		err := client.RemoveProjectRoleActor(ctx, "PROJ", "10001", "5b10a2a3")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFound)
		assert.Contains(t, err.Error(), "remove actor 5b10a2a3 from project role 10001 on PROJ")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestFindUserByEmail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("single active match", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, "svc@example.com", r.URL.Query().Get("query"))
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "inactive", Active: false}, EmailAddress: "svc@example.com"},
				{User: User{AccountID: "5b10a2a3", DisplayName: "svc", Active: true}, EmailAddress: "svc@example.com"},
			})
		})
		user, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.NoError(t, err)
		assert.Equal(t, "5b10a2a3", user.AccountID)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("email address differing only in case matches", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		// Jira answers the search with the address in its stored
		// casing, which need not match the requested one; email
		// addresses are case-insensitive, so the match must not care.
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "5b10a2a3", DisplayName: "svc", Active: true}, EmailAddress: "SVC@Example.com"},
			})
		})
		user, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.NoError(t, err)
		assert.Equal(t, "5b10a2a3", user.AccountID)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("no match", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, []userSearchRow{})
		})
		_, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no active Jira user with email address "svc@example.com"`)
		assert.Contains(t, err.Error(), "name the account by its account ID instead")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("several matches", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "a", Active: true}, EmailAddress: "svc@example.com"},
				{User: User{AccountID: "b", Active: true}, EmailAddress: "svc@example.com"},
			})
		})
		_, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "2 active Jira users match")
		assert.Contains(t, err.Error(), "name the account by its account ID instead")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("email not visible to the caller", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		// Jira omits emailAddress when the caller may not see it; the
		// rows then never equal the wanted address.
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "a", Active: true}},
			})
		})
		_, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no active Jira user")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("empty email", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		_, err := client.FindUserByEmail(ctx, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty email address")
	})
}

func TestFindProjectRoleID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, ProjectRoleList{
				"Administrators": "https://example.atlassian.net/rest/api/3/project/PROJ/role/10002",
				"Developers":     "https://example.atlassian.net/rest/api/3/project/PROJ/role/10001",
			})
		})
		roleID, err := client.FindProjectRoleID(ctx, "PROJ", "Developers")
		require.NoError(t, err)
		assert.Equal(t, "10001", roleID)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("matched case-insensitively", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, ProjectRoleList{
				"developers": "https://example.atlassian.net/rest/api/3/project/PROJ/role/10001",
			})
		})
		roleID, err := client.FindProjectRoleID(ctx, "PROJ", "Developers")
		require.NoError(t, err)
		assert.Equal(t, "10001", roleID)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("team-managed roles", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, ProjectRoleList{
				"Administrator": "https://example.atlassian.net/rest/api/3/project/PROJ/role/10003",
				"Member":        "https://example.atlassian.net/rest/api/3/project/PROJ/role/10004",
				"Viewer":        "https://example.atlassian.net/rest/api/3/project/PROJ/role/10005",
			})
		})
		roleID, err := client.FindProjectRoleID(ctx, "PROJ", "Member")
		require.NoError(t, err)
		assert.Equal(t, "10004", roleID)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("missing role lists the roles that exist", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, ProjectRoleList{
				"Administrator": "https://example.atlassian.net/rest/api/3/project/PROJ/role/10003",
				"Viewer":        "https://example.atlassian.net/rest/api/3/project/PROJ/role/10005",
			})
		})
		_, err := client.FindProjectRoleID(ctx, "PROJ", "Developers")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no "Developers" role`)
		assert.Contains(t, err.Error(), "its roles are: Administrator, Viewer")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("no roles at all", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, ProjectRoleList{})
		})
		_, err := client.FindProjectRoleID(ctx, "PROJ", "Developers")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no roles at all")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("unparseable role URL", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writeJSON(t, w, http.StatusOK, ProjectRoleList{"Developers": "not-a-url"})
		})
		_, err := client.FindProjectRoleID(ctx, "PROJ", "Developers")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unparseable URL")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestProjectExists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("existing project", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodGet, r.Method)
			writeJSON(t, w, http.StatusOK, projectPropertyKeys{})
		})
		exists, err := client.ProjectExists(ctx, "PROJ")
		require.NoError(t, err)
		assert.True(t, exists)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("missing project", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusNotFound)
		})
		exists, err := client.ProjectExists(ctx, "PROJ")
		require.NoError(t, err, "a missing project is a false, not an error")
		assert.False(t, exists)
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("other failure", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/properties", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusInternalServerError)
		})
		_, err := client.ProjectExists(ctx, "PROJ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "check project PROJ")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestProjectRoleMembership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	roleDetail := func(w http.ResponseWriter, actors string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"Developers","actors":[` + actors + `]}`))
	}

	t.Run("direct member", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			assert.Equal(t, http.MethodGet, r.Method)
			roleDetail(w, `{"id":1,"type":"atlassian-user-role-actor","actorUser":{"accountId":"5b10a2a3"}},{"id":2,"type":"atlassian-group-role-actor","actorGroup":{"groupId":"g1","name":"devs"}}`)
		})
		m, err := client.ProjectRoleMembership(ctx, "PROJ", "10001", "5b10a2a3")
		require.NoError(t, err)
		assert.True(t, m.Direct)
		assert.Equal(t, []RoleActorGroup{{GroupID: "g1", Name: "devs"}}, m.Groups, "the role's group actors are returned alongside the direct match")
		assert.Equal(t, []string{"devs"}, m.GroupNames())
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("group membership is not direct membership", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			roleDetail(w, `{"id":2,"type":"atlassian-group-role-actor","actorGroup":{"groupId":"g1","name":"devs"}}`)
		})
		m, err := client.ProjectRoleMembership(ctx, "PROJ", "10001", "5b10a2a3")
		require.NoError(t, err)
		assert.False(t, m.Direct, "an account in the role only through a group is not a direct member")
		assert.Equal(t, []RoleActorGroup{{GroupID: "g1", Name: "devs"}}, m.Groups, "the groups are what let a caller say the account may still hold the role")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("not a member", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			roleDetail(w, ``)
		})
		m, err := client.ProjectRoleMembership(ctx, "PROJ", "10001", "5b10a2a3")
		require.NoError(t, err)
		assert.False(t, m.Direct)
		assert.Empty(t, m.Groups, "with no group actors, a non-direct member is a true non-member")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("group names fall back to IDs and sort", func(t *testing.T) {
		t.Parallel()
		m := ProjectRoleMembership{Groups: []RoleActorGroup{
			{GroupID: "g3", Name: "zeta"},
			{GroupID: "g2"},
			{GroupID: "g1", Name: "alpha"},
		}}
		assert.Equal(t, []string{"alpha", "g2", "zeta"}, m.GroupNames())
	})

	t.Run("api error", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		called := false
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusForbidden)
		})
		_, err := client.ProjectRoleMembership(ctx, "PROJ", "10001", "5b10a2a3")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get project role 10001 on PROJ")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})
}

func TestParseGrantMapAndValidate(t *testing.T) {
	t.Parallel()

	valid := Grant{
		Repository:        "acme/widget",
		RepositoryID:      "123456789",
		RepositoryOwnerID: "987654321",
		Level:             GrantLevelRead,
	}
	require.NoError(t, valid.Validate())

	mapOf := func(gs ...Grant) GrantMap {
		m := GrantMap{Entries: make(map[string]GrantEntry, len(gs))}
		for _, g := range gs {
			m.Entries[g.Repository] = g.Entry()
		}
		return m
	}

	t.Run("entry marshals to exactly the three gateway keys", func(t *testing.T) {
		t.Parallel()
		data, err := json.Marshal(valid.Entry())
		require.NoError(t, err)
		assert.JSONEq(t, `{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"}`, string(data))
	})

	t.Run("a grant map marshals keyed by repository", func(t *testing.T) {
		t.Parallel()
		other := valid
		other.Repository = "acme/gadget"
		other.RepositoryID = "555"
		other.Level = GrantLevelWrite
		data, err := json.Marshal(mapOf(valid, other))
		require.NoError(t, err)
		assert.JSONEq(t, `{"acme/widget":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"},"acme/gadget":{"level":"write","repository_id":"555","repository_owner_id":"987654321"}}`, string(data))
	})

	t.Run("marshaling preserves skipped entries verbatim", func(t *testing.T) {
		t.Parallel()
		m := mapOf(valid)
		m.Skipped = map[string]json.RawMessage{"bad/key": json.RawMessage(`"not an entry"`)}
		data, err := json.Marshal(m)
		require.NoError(t, err)
		assert.JSONEq(t, `{"acme/widget":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"},"bad/key":"not an entry"}`, string(data))
	})

	t.Run("marshaling refuses a key in both buckets", func(t *testing.T) {
		t.Parallel()
		m := mapOf(valid)
		m.Skipped = map[string]json.RawMessage{valid.Repository: json.RawMessage(`"junk"`)}
		_, err := json.Marshal(m)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "both an entry and a skipped value")
	})

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		m := mapOf(valid)
		data, err := json.Marshal(m)
		require.NoError(t, err)
		parsed, err := ParseGrantMap(data)
		require.NoError(t, err)
		assert.Equal(t, m, parsed)
	})

	t.Run("empty map parses", func(t *testing.T) {
		t.Parallel()
		parsed, err := ParseGrantMap(json.RawMessage(`{}`))
		require.NoError(t, err)
		assert.Empty(t, parsed.Entries)
		assert.Empty(t, parsed.Skipped)
	})

	t.Run("invalid fields skip only their entry", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			raw        string
			skippedKey string
		}{
			"repository not owner/name":       {raw: `{"widget":{"level":"read","repository_id":"1","repository_owner_id":"2"},"acme/widget":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"}}`, skippedKey: "widget"},
			"repository id with leading zero": {raw: `{"acme/widget":{"level":"read","repository_id":"0123","repository_owner_id":"987654321"}}`, skippedKey: "acme/widget"},
			"repository id not digits":        {raw: `{"acme/widget":{"level":"read","repository_id":"abc","repository_owner_id":"2"}}`, skippedKey: "acme/widget"},
			"owner id empty":                  {raw: `{"acme/widget":{"level":"read","repository_id":"1","repository_owner_id":""}}`, skippedKey: "acme/widget"},
			"unknown level":                   {raw: `{"acme/widget":{"level":"admin","repository_id":"1","repository_owner_id":"2"}}`, skippedKey: "acme/widget"},
			"entry missing key":               {raw: `{"acme/widget":{"level":"read","repository_id":"1"}}`, skippedKey: "acme/widget"},
			"entry extra key":                 {raw: `{"acme/widget":{"level":"read","repository_id":"1","repository_owner_id":"2","repository":"acme/widget"}}`, skippedKey: "acme/widget"},
			"entry non-string value":          {raw: `{"acme/widget":{"level":1,"repository_id":"1","repository_owner_id":"2"}}`, skippedKey: "acme/widget"},
			"entry null":                      {raw: `{"acme/widget":null}`, skippedKey: "acme/widget"},
			"entry not an object":             {raw: `{"acme/widget":"read"}`, skippedKey: "acme/widget"},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				m, err := ParseGrantMap(json.RawMessage(tc.raw))
				require.NoError(t, err, "a malformed entry skips only itself")
				assert.Equal(t, []string{tc.skippedKey}, m.SkippedKeys(), "the malformed entry is reported by key")
				if name == "repository not owner/name" {
					assert.Contains(t, m.Entries, "acme/widget", "the valid entry still loads")
				} else {
					assert.Empty(t, m.Entries)
				}
			})
		}
	})

	t.Run("a legacy flat grant parses as all entries skipped", func(t *testing.T) {
		t.Parallel()
		// The gateway's new reader reads each of the old schema's four
		// fields as a malformed entry; nothing loads, but the property
		// is a valid map.
		m, err := ParseGrantMap(json.RawMessage(`{"repository":"acme/widget","repository_id":"1","repository_owner_id":"2","level":"read"}`))
		require.NoError(t, err)
		assert.Empty(t, m.Entries)
		assert.Len(t, m.Skipped, 4)
		assert.Equal(t, []string{"level", "repository", "repository_id", "repository_owner_id"}, m.SkippedKeys())
	})

	t.Run("parse rejects shapes the gateway skips wholesale", func(t *testing.T) {
		t.Parallel()
		for name, raw := range map[string]string{
			"not an object":               `"acme/widget"`,
			"null":                        `null`,
			"trailing data":               `{} extra`,
			"duplicate key":               `{"acme/widget":{"level":"read","repository_id":"1","repository_owner_id":"2"},"acme/widget":{"level":"write","repository_id":"1","repository_owner_id":"2"}}`,
			"case-colliding keys":         `{"acme/widget":{"level":"read","repository_id":"1","repository_owner_id":"2"},"ACME/WIDGET":{"level":"write","repository_id":"1","repository_owner_id":"2"}}`,
			"case-colliding entry fields": `{"acme/widget":{"level":"read","Level":"write","repository_id":"1","repository_owner_id":"2"}}`,
			"oversized":                   `{"k":"` + strings.Repeat("x", maxPropertyBytes) + `"}`,
			// Invalid UTF-8 anywhere in the value makes the gateway
			// skip the whole property; encoding/json would only
			// replace the bytes with U+FFFD (in a key, re-keying the
			// entry on the next write).
			"invalid UTF-8 in an entry": "{\"acme/gadget\":{\"level\":\"read\",\"repository_id\":\"1\",\"repository_owner_id\":\"2\"},\"acme/junk\":\"\xff\"}",
			"invalid UTF-8 in a key":    "{\"acme/wid\xffget\":{\"level\":\"read\",\"repository_id\":\"1\",\"repository_owner_id\":\"2\"}}",
			// An entry nested past the gateway's strictjson.MaxDepth:
			// the property object plus 64 levels is one too many.
			"nesting past 64 levels": "{\"acme/gadget\":{\"level\":\"read\",\"repository_id\":\"1\",\"repository_owner_id\":\"2\"},\"acme/junk\":" + strings.Repeat(`{"a":`, 64) + `1` + strings.Repeat(`}`, 64) + "}",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				_, err := ParseGrantMap(json.RawMessage(raw))
				require.Error(t, err)
			})
		}
	})

	t.Run("parse names the UTF-8 and depth whole-property failures", func(t *testing.T) {
		t.Parallel()
		_, err := ParseGrantMap(json.RawMessage("{\"acme/junk\":\"\xff\"}"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the property value is not valid UTF-8")
		nested := strings.Repeat(`{"a":`, 64) + `1` + strings.Repeat(`}`, 64)
		_, err = ParseGrantMap(json.RawMessage(`{"acme/junk":` + nested + `}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nests deeper than 64 levels")
	})

	t.Run("parse accepts nesting to the gateway's limit", func(t *testing.T) {
		t.Parallel()
		// Total depth 64 — the property object plus 63 nested levels
		// in the malformed entry — is the deepest the gateway loads;
		// the deep entry still skips only itself, per entry.
		nested := strings.Repeat(`{"a":`, 63) + `1` + strings.Repeat(`}`, 63)
		raw := json.RawMessage(`{"acme/gadget":{"level":"read","repository_id":"555","repository_owner_id":"987654321"},"acme/junk":` + nested + `}`)
		m, err := ParseGrantMap(raw)
		require.NoError(t, err)
		assert.Equal(t, map[string]GrantEntry{
			"acme/gadget": {Level: GrantLevelRead, RepositoryID: "555", RepositoryOwnerID: "987654321"},
		}, m.Entries)
		assert.Equal(t, []string{"acme/junk"}, m.SkippedKeys())
	})

	t.Run("parse accepts a multi-repository value", func(t *testing.T) {
		t.Parallel()
		m, err := ParseGrantMap(json.RawMessage(`{"org1/repo1":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"},"org2/repo2":{"level":"write","repository_id":"987654321","repository_owner_id":"123456789"}}`))
		require.NoError(t, err)
		assert.Equal(t, GrantMap{
			Entries: map[string]GrantEntry{
				"org1/repo1": {Level: GrantLevelRead, RepositoryID: "123456789", RepositoryOwnerID: "987654321"},
				"org2/repo2": {Level: GrantLevelWrite, RepositoryID: "987654321", RepositoryOwnerID: "123456789"},
			},
		}, m)
	})

	t.Run("clone is independent", func(t *testing.T) {
		t.Parallel()
		m := mapOf(valid)
		m.Skipped = map[string]json.RawMessage{"bad/key": json.RawMessage(`"junk"`)}
		clone := m.Clone()
		clone.Entries[valid.Repository] = GrantEntry{Level: GrantLevelWrite}
		delete(clone.Skipped, "bad/key")
		assert.Equal(t, GrantEntry{Level: GrantLevelRead, RepositoryID: "123456789", RepositoryOwnerID: "987654321"}, m.Entries[valid.Repository])
		assert.Contains(t, m.Skipped, "bad/key")
	})

	t.Run("equal compares entries and skipped compacted", func(t *testing.T) {
		t.Parallel()
		base := mapOf(valid)
		base.Skipped = map[string]json.RawMessage{"bad/key": json.RawMessage(`{"a":1, "b":2}`)}
		same := mapOf(valid)
		same.Skipped = map[string]json.RawMessage{"bad/key": json.RawMessage(`{"a":1,"b":2}`)}
		assert.True(t, base.Equal(same), "whitespace in a skipped value is not a change")
		different := mapOf(valid)
		different.Skipped = map[string]json.RawMessage{"bad/key": json.RawMessage(`{"a":2,"b":2}`)}
		assert.False(t, base.Equal(different))
		otherEntry := mapOf(valid)
		otherEntry.Entries[valid.Repository] = GrantEntry{Level: GrantLevelWrite, RepositoryID: "123456789", RepositoryOwnerID: "987654321"}
		otherEntry.Skipped = base.Skipped
		assert.False(t, base.Equal(otherEntry))
	})

	t.Run("find matches case-insensitively", func(t *testing.T) {
		t.Parallel()
		m := mapOf(valid)
		m.Skipped = map[string]json.RawMessage{"ACME/JUNK": json.RawMessage(`"junk"`)}
		key, entry, ok := m.FindEntry("ACME/WIDGET")
		require.True(t, ok)
		assert.Equal(t, "acme/widget", key, "the stored key is returned, not the requested spelling")
		assert.Equal(t, valid.Entry(), entry)
		_, _, ok = m.FindEntry("acme/other")
		assert.False(t, ok)
		skippedKey, ok := m.FindSkipped("acme/junk")
		require.True(t, ok)
		assert.Equal(t, "ACME/JUNK", skippedKey)
		_, ok = m.FindSkipped("acme/widget")
		assert.False(t, ok, "a loaded entry is not a skipped one")
	})

	t.Run("ascii-only case folding matches the gateway", func(t *testing.T) {
		t.Parallel()
		// strings.ToLower folds non-ASCII letters too; the gateway's
		// asciiOnlyLower does not, and the duplicate check must agree
		// with the gateway, not over-reject. The Kelvin sign (U+212A)
		// lowercases to "k" under Unicode rules but is untouched by
		// ASCII-only lowering.
		kelvin := string(rune(0x212A))
		assert.Equal(t, kelvin, asciiLower(kelvin))
		assert.Equal(t, "abc", asciiLower("ABC"))
		// A property whose junk keys differ only by the Kelvin sign is
		// not a duplicate collision for the gateway, so it parses (as
		// skipped entries, not as a whole-property failure).
		m, err := ParseGrantMap(json.RawMessage(`{"` + kelvin + `":"x","k":"y"}`))
		require.NoError(t, err)
		assert.Len(t, m.Skipped, 2)
	})

	t.Run("rawJSONEqual falls back on invalid JSON", func(t *testing.T) {
		t.Parallel()
		// Skipped values come from a parsed property, so they are valid
		// JSON; the fallback is defensive for raw values that are not.
		assert.True(t, rawJSONEqual(json.RawMessage("{bad"), json.RawMessage("{bad")))
		assert.False(t, rawJSONEqual(json.RawMessage("{bad"), json.RawMessage("{worse")))
		assert.True(t, rawJSONEqual(json.RawMessage(`{"a":1, "b":2}`), json.RawMessage(`{"a":1,"b":2}`)))
		assert.False(t, rawJSONEqual(json.RawMessage(`{"a":1}`), json.RawMessage(`{"a":2}`)))
	})

	t.Run("property key constant", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "fullsend.grants", GrantPropertyKey)
	})
}

func TestValidProjectKey(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]bool{
		"PROJ":   true,
		"AB":     true,
		"PR_OJ1": true,
		"A":      false, // one character: the shape requires a key body
		"proj":   false, // lowercase
		"1PROJ":  false, // starts with a digit
		"_PROJ":  false, // starts with an underscore
		"PR OJ":  false, // space
		"":       false,
	} {
		assert.Equal(t, want, ValidProjectKey(key), "ValidProjectKey(%q)", key)
	}
}

func TestValidPropertyKey(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]bool{
		"fullsend.grants":        true,
		"fullsend.gateway.grant": true,
		"a":                      true,
		"A1._-x":                 true,
		strings.Repeat("k", 255): true,
		strings.Repeat("k", 256): false, // over the gateway's cap
		"":                       false,
		"has space":              false,
		"has/slash":              false,
		"has#hash":               false,
	} {
		assert.Equal(t, want, ValidPropertyKey(key), "ValidPropertyKey(%q)", key)
	}
}

func TestValidRepository(t *testing.T) {
	t.Parallel()
	for repo, want := range map[string]bool{
		"acme/widget":   true,
		"a-b/d_e.f-g":   true,
		"a.b/widget":    false, // dots are allowed in names, not owners
		"widget":        false, // no owner
		"acme/":         false, // empty name
		"/widget":       false, // empty owner
		"acme/widget/x": false, // too many segments
		"":              false,
	} {
		assert.Equal(t, want, ValidRepository(repo), "ValidRepository(%q)", repo)
	}
}
