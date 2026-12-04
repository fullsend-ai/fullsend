package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// svcEnv extends grantTestEnv with the service-account email set.
type svcEnv struct {
	cfg jiraServiceAccountConfig
	mux *http.ServeMux
	out *strings.Builder
}

func newSvcEnv(t *testing.T) *svcEnv {
	t.Helper()
	base := newGrantTestEnv(t)
	env := &svcEnv{
		cfg: jiraServiceAccountConfig{
			email: "svc@example.com",
		},
		mux: base.mux,
		out: base.out,
	}
	env.cfg.project = "PROJ"
	env.cfg.testClient = base.cfg.testClient
	env.cfg.testWriter = base.out
	env.cfg.testErrWriter = base.errOut
	return env
}

// stubUserSearch serves a single active match for svc@example.com.
func stubUserSearch(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
		writePlainJSON(t, w, `[{"accountId":"5b10a2a3","active":true,"emailAddress":"svc@example.com"}]`)
	})
}

// stubDevelopersRole serves the project's role list with a Developers
// role of id 10001.
func stubDevelopersRole(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
		writePlainJSON(t, w, `{"Developers":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10001"}`)
	})
}

func TestJiraServiceAccountAdd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("adds the account to the Developers role", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		stubUserSearch(t, env.mux)
		stubDevelopersRole(t, env.mux)
		var addedAccountIDs []string
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			var body struct {
				User []string `json:"user"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			addedAccountIDs = body.User
			w.WriteHeader(http.StatusOK)
		})
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, addedAccountIDs)
		assert.Contains(t, env.out.String(), "Added svc@example.com (5b10a2a3) to the Developers role of project PROJ")
	})

	t.Run("dry run makes no mutating requests", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		// The email lookup is read-only and happens; the role endpoints
		// are intentionally left unregistered, so any mutation attempt
		// 404s and fails the command.
		stubUserSearch(t, env.mux)
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), "Dry run: would add svc@example.com (5b10a2a3) to the Developers role of project PROJ")
	})

	t.Run("email lookup failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			writePlainJSON(t, w, `[]`)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolving --email")
	})

	t.Run("role lookup failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		stubUserSearch(t, env.mux)
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list project roles for PROJ")
	})

	t.Run("actor add failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		stubUserSearch(t, env.mux)
		stubDevelopersRole(t, env.mux)
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "add actors to project role 10001 on PROJ")
	})

	t.Run("invalid project key", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.project = "proj"
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})
}

func TestJiraServiceAccountRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("removes the account from the Developers role", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		stubUserSearch(t, env.mux)
		stubDevelopersRole(t, env.mux)
		var removedAccountID string
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodDelete, r.Method)
			removedAccountID = r.URL.Query().Get("user")
			w.WriteHeader(http.StatusNoContent)
		})
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Equal(t, "5b10a2a3", removedAccountID)
		assert.Contains(t, env.out.String(), "Removed svc@example.com (5b10a2a3) from the Developers role of project PROJ")
		assert.Contains(t, env.out.String(), "membership in other projects is unchanged")
	})

	t.Run("dry run makes no mutating requests", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		stubUserSearch(t, env.mux)
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), "Dry run: would remove svc@example.com (5b10a2a3) from the Developers role of project PROJ")
	})

	t.Run("email lookup failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			writePlainJSON(t, w, `[]`)
		})
		err := runJiraServiceAccountRemove(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolving --email")
	})

	t.Run("invalid project key", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.project = "1PROJ"
		err := runJiraServiceAccountRemove(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})
}

// TestJiraServiceAccountCommandWiring checks the cobra wiring of the
// service-account group.
func TestJiraServiceAccountCommandWiring(t *testing.T) {
	t.Parallel()

	root := newRootCmd()
	saCmd, _, err := root.Find([]string{"jira", "service-account"})
	require.NoError(t, err)
	require.Equal(t, "service-account", saCmd.Name())

	for _, sub := range []string{"add", "remove"} {
		subCmd, _, err := saCmd.Find([]string{sub})
		require.NoError(t, err)
		require.Equal(t, sub, subCmd.Name())
		for _, flag := range []string{"jira-url", "email", "dry-run"} {
			assert.NotNil(t, subCmd.Flags().Lookup(flag), "%s must have --%s", sub, flag)
		}
		assert.Nil(t, subCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	}
}

// TestJiraServiceAccountCommandExecute runs the cobra commands end to
// end for the RunE paths: flag parsing and errors through cobra.
func TestJiraServiceAccountCommandExecute(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, args ...string) error {
		t.Helper()
		root := newRootCmd()
		root.SetOut(&strings.Builder{})
		root.SetErr(&strings.Builder{})
		root.SetArgs(append([]string{"jira", "service-account"}, args...))
		return root.Execute()
	}

	t.Run("add requires --email", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "PROJ", "--jira-url", "https://acme.atlassian.net")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `required flag(s) "email"`)
	})

	t.Run("add rejects an invalid project key", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "proj", "--jira-url", "https://acme.atlassian.net", "--email", "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})

	t.Run("remove rejects an invalid --jira-url", func(t *testing.T) {
		t.Parallel()
		err := run(t, "remove", "PROJ", "--jira-url", "http://acme.atlassian.net", "--email", "svc@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--jira-url must be an https URL")
	})
}
