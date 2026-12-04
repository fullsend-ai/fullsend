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
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			writeJSON(t, w, http.StatusOK, EntityPropertyValue{
				Key:   "fullsend.grants",
				Value: json.RawMessage(`{"repository":"acme/widget"}`),
			})
		})
		value, err := client.GetProjectProperty(ctx, "PROJ", "fullsend.grants")
		require.NoError(t, err)
		assert.JSONEq(t, `{"repository":"acme/widget"}`, string(value))
	})

	t.Run("missing property", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		_, err := client.GetProjectProperty(ctx, "PROJ", "fullsend.grants")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFound)
		assert.Contains(t, err.Error(), "get project property fullsend.grants on PROJ")
	})

	t.Run("project key is escaped", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/a%2Fb/properties/k", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, EntityPropertyValue{Key: "k", Value: json.RawMessage(`1`)})
		})
		_, err := client.GetProjectProperty(ctx, "a/b", "k")
		require.NoError(t, err)
	})
}

func TestSetProjectProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("puts the value", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPut, r.Method)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]any{"level": "read"}, body)
			w.WriteHeader(http.StatusOK)
		})
		require.NoError(t, client.SetProjectProperty(ctx, "PROJ", "fullsend.grants", map[string]string{"level": "read"}))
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
			require.Equal(t, http.MethodDelete, r.Method)
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		})
		require.NoError(t, client.DeleteProjectProperty(ctx, "PROJ", "fullsend.grants"))
		assert.True(t, deleted)
	})

	t.Run("missing property maps to ErrNotFound", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/properties/fullsend.grants", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		err := client.DeleteProjectProperty(ctx, "PROJ", "fullsend.grants")
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrNotFound)
	})
}

func TestAddProjectRoleActors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("posts the account IDs", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			var body roleActorsBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, []string{"5b10a2a3"}, body.User)
			writeJSON(t, w, http.StatusOK, ProjectRoleDetail{Name: "Developers"})
		})
		require.NoError(t, client.AddProjectRoleActors(ctx, "PROJ", "10001", []string{"5b10a2a3"}))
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
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusForbidden, map[string]any{"errorMessages": []string{"no permission"}})
		})
		err := client.AddProjectRoleActors(ctx, "PROJ", "10001", []string{"5b10a2a3"})
		require.Error(t, err)
		assert.ErrorIs(t, err, forge.ErrForbidden)
		assert.Contains(t, err.Error(), "add actors to project role 10001 on PROJ")
	})
}

func TestRemoveProjectRoleActor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("deletes by account ID", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodDelete, r.Method)
			assert.Equal(t, "5b10a2a3", r.URL.Query().Get("user"))
			w.WriteHeader(http.StatusNoContent)
		})
		require.NoError(t, client.RemoveProjectRoleActor(ctx, "PROJ", "10001", "5b10a2a3"))
	})

	t.Run("empty account ID", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		err := client.RemoveProjectRoleActor(ctx, "PROJ", "10001", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty account ID")
	})
}

func TestFindUserByEmail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("single active match", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "svc@example.com", r.URL.Query().Get("query"))
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "inactive", Active: false}, EmailAddress: "svc@example.com"},
				{User: User{AccountID: "5b10a2a3", DisplayName: "svc", Active: true}, EmailAddress: "svc@example.com"},
			})
		})
		user, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.NoError(t, err)
		assert.Equal(t, "5b10a2a3", user.AccountID)
	})

	t.Run("no match", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, []userSearchRow{})
		})
		_, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no active Jira user with email address "svc@example.com"`)
	})

	t.Run("several matches", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "a", Active: true}, EmailAddress: "svc@example.com"},
				{User: User{AccountID: "b", Active: true}, EmailAddress: "svc@example.com"},
			})
		})
		_, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "2 active Jira users match")
	})

	t.Run("email not visible to the caller", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		// Jira omits emailAddress when the caller may not see it; the
		// rows then never equal the wanted address.
		mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, []userSearchRow{
				{User: User{AccountID: "a", Active: true}},
			})
		})
		_, err := client.FindUserByEmail(ctx, "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no active Jira user")
	})

	t.Run("empty email", func(t *testing.T) {
		t.Parallel()
		client, _ := setupTest(t)
		_, err := client.FindUserByEmail(ctx, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty email address")
	})
}

func TestFindDevelopersRoleID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("found", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, ProjectRoleList{
				"Administrators": "https://example.atlassian.net/rest/api/3/project/PROJ/role/10002",
				"Developers":     "https://example.atlassian.net/rest/api/3/project/PROJ/role/10001",
			})
		})
		roleID, err := client.FindDevelopersRoleID(ctx, "PROJ")
		require.NoError(t, err)
		assert.Equal(t, "10001", roleID)
	})

	t.Run("no developers role", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, ProjectRoleList{
				"Administrators": "https://example.atlassian.net/rest/api/3/project/PROJ/role/10002",
			})
		})
		_, err := client.FindDevelopersRoleID(ctx, "PROJ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no "Developers" role`)
	})

	t.Run("unparseable role URL", func(t *testing.T) {
		t.Parallel()
		client, mux := setupTest(t)
		mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusOK, ProjectRoleList{"Developers": "not-a-url"})
		})
		_, err := client.FindDevelopersRoleID(ctx, "PROJ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unparseable URL")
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
		m := GrantMap{valid.Repository: valid.Entry(), other.Repository: other.Entry()}
		data, err := json.Marshal(m)
		require.NoError(t, err)
		assert.JSONEq(t, `{"acme/widget":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"},"acme/gadget":{"level":"write","repository_id":"555","repository_owner_id":"987654321"}}`, string(data))
	})

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		m := GrantMap{valid.Repository: valid.Entry()}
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
		assert.Empty(t, parsed)
	})

	t.Run("invalid fields", func(t *testing.T) {
		t.Parallel()
		for name, mutate := range map[string]func(*Grant){
			"repository not owner/name":       func(g *Grant) { g.Repository = "widget" },
			"repository id with leading zero": func(g *Grant) { g.RepositoryID = "0123" },
			"repository id not digits":        func(g *Grant) { g.RepositoryID = "abc" },
			"owner id empty":                  func(g *Grant) { g.RepositoryOwnerID = "" },
			"unknown level":                   func(g *Grant) { g.Level = "admin" },
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				g := valid
				mutate(&g)
				assert.Error(t, g.Validate())
				assert.Error(t, GrantMap{g.Repository: g.Entry()}.Validate())
			})
		}
	})

	t.Run("parse rejects shapes the gateway skips", func(t *testing.T) {
		t.Parallel()
		for name, raw := range map[string]string{
			"not an object":            `"acme/widget"`,
			"legacy flat grant":        `{"repository":"acme/widget","repository_id":"1","repository_owner_id":"2","level":"read"}`,
			"invalid repository key":   `{"widget":{"level":"read","repository_id":"1","repository_owner_id":"2"}}`,
			"entry missing key":        `{"acme/widget":{"level":"read","repository_id":"1"}}`,
			"entry extra key":          `{"acme/widget":{"level":"read","repository_id":"1","repository_owner_id":"2","repository":"acme/widget"}}`,
			"entry non-string value":   `{"acme/widget":{"level":1,"repository_id":"1","repository_owner_id":"2"}}`,
			"entry invalid repository": `{"acme/widget":{"level":"read","repository_id":"abc","repository_owner_id":"2"}}`,
			"entry invalid level":      `{"acme/widget":{"level":"admin","repository_id":"1","repository_owner_id":"2"}}`,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				_, err := ParseGrantMap(json.RawMessage(raw))
				require.Error(t, err)
			})
		}
	})

	t.Run("parse accepts a multi-repository value", func(t *testing.T) {
		t.Parallel()
		m, err := ParseGrantMap(json.RawMessage(`{"org1/repo1":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"},"org2/repo2":{"level":"write","repository_id":"987654321","repository_owner_id":"123456789"}}`))
		require.NoError(t, err)
		assert.Equal(t, GrantMap{
			"org1/repo1": {Level: GrantLevelRead, RepositoryID: "123456789", RepositoryOwnerID: "987654321"},
			"org2/repo2": {Level: GrantLevelWrite, RepositoryID: "987654321", RepositoryOwnerID: "123456789"},
		}, m)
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
