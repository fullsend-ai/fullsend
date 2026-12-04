package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// grantTestEnv wires a jiraProjectConfig at an httptest-backed Jira
// client with buffer writers.
type grantTestEnv struct {
	cfg    jiraProjectConfig
	mux    *http.ServeMux
	out    *strings.Builder
	errOut *strings.Builder
}

func newGrantTestEnv(t *testing.T) *grantTestEnv {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	env := &grantTestEnv{
		cfg: jiraProjectConfig{
			project:    "PROJ",
			testClient: client,
		},
		mux:    mux,
		out:    &strings.Builder{},
		errOut: &strings.Builder{},
	}
	env.cfg.testWriter = env.out
	env.cfg.testErrWriter = env.errOut
	return env
}

// validGrant is the grant the add tests write.
var validGrant = jira.Grant{
	Repository:        "acme/widget",
	RepositoryID:      "123456789",
	RepositoryOwnerID: "987654321",
	Level:             jira.GrantLevelRead,
}

// otherGrant is a second, different repository grant.
var otherGrant = jira.Grant{
	Repository:        "acme/gadget",
	RepositoryID:      "555",
	RepositoryOwnerID: "987654321",
	Level:             jira.GrantLevelWrite,
}

func grantJSON(t *testing.T, g jira.Grant) string {
	t.Helper()
	data, err := json.Marshal(g.Entry())
	require.NoError(t, err)
	return string(data)
}

func TestJiraGrantAdd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	propertyPath := "/rest/api/3/project/PROJ/properties/fullsend.grants"

	t.Run("starts the grants on a fresh project", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				w.WriteHeader(http.StatusNotFound)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				require.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			default:
				t.Errorf("unexpected %s", r.Method)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ (1 repositories)")
	})

	t.Run("merges into the existing grants", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeGrantMap(t, w, otherGrant)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				require.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		// The other repository's grant must survive the merge.
		assert.JSONEq(t, `{"acme/gadget":`+grantJSON(t, otherGrant)+`,"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ (2 repositories)")
	})

	t.Run("existing identical grant is a no-op", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		put := false
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeGrantMap(t, w, validGrant)
			case http.MethodPut:
				put = true
				w.WriteHeader(http.StatusOK)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.False(t, put, "an identical grant must not be rewritten")
		assert.Contains(t, env.out.String(), "already grants acme/widget at level read")
	})

	t.Run("changing a granted repository requires force", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		changed := validGrant
		changed.Level = jira.GrantLevelWrite
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			writeGrantMap(t, w, validGrant)
		})
		err := runJiraGrantAdd(ctx, &env.cfg, changed, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already grants acme/widget at level read")
		assert.Contains(t, err.Error(), "--force")
	})

	t.Run("force changes one repository, keeping the others", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		changed := validGrant
		changed.Level = jira.GrantLevelWrite
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeGrantMap(t, w, validGrant, otherGrant)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				require.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, changed, true))
		assert.Contains(t, env.out.String(), "Changing the grant of acme/widget on project PROJ from level read to level write")
		var got map[string]jira.GrantEntry
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.Equal(t, jira.GrantLevelWrite, got["acme/widget"].Level, "the forced repository changes")
		assert.Equal(t, otherGrant.Entry(), got["acme/gadget"], "the other repository's grant is kept")
	})

	t.Run("foreign property value requires force", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			writePropertyResponse(t, w, `{"environment":"prod"}`)
		})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read")
		assert.Contains(t, err.Error(), "--force")
	})

	t.Run("force overwrites a foreign property value", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writePropertyResponse(t, w, `{"environment":"prod"}`)
				return
			}
			var err error
			putBody, err = readAll(r)
			require.NoError(t, err)
			w.WriteHeader(http.StatusOK)
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Contains(t, env.out.String(), "Overwriting the unreadable fullsend.grants property")
		// The foreign data is discarded: the new property holds only
		// the granted repository.
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
	})

	t.Run("invalid project key", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.project = "proj"
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})

	t.Run("invalid grant is rejected before any request", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("no request expected, got %s %s", r.Method, r.URL)
		})
		bad := validGrant
		bad.Repository = "widget"
		err := runJiraGrantAdd(ctx, &env.cfg, bad, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid grant")
	})

	t.Run("dry run writes nothing", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			writeGrantMap(t, w, otherGrant)
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.Contains(t, env.out.String(), "Dry run: would grant acme/widget at level read on project PROJ (which would grant 2 repositories)")
	})
}

func TestJiraGrantShow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	propertyPath := "/rest/api/3/project/PROJ/properties/fullsend.grants"

	t.Run("prints the grants", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			writeGrantMap(t, w, validGrant, otherGrant)
		})
		require.NoError(t, runJiraGrantShow(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), `"acme/widget"`)
		assert.Contains(t, env.out.String(), `"acme/gadget"`)
		assert.Contains(t, env.out.String(), `"level": "read"`)
		assert.Contains(t, env.out.String(), `"level": "write"`)
	})

	t.Run("missing property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		require.NoError(t, runJiraGrantShow(ctx, &env.cfg))
		assert.Contains(t, env.errOut.String(), "has no fullsend.grants property")
		assert.Empty(t, env.out.String())
	})

	t.Run("malformed property warns and exits nonzero", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			writePropertyResponse(t, w, `{"environment":"prod"}`)
		})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "will not harvest")
		assert.Contains(t, env.errOut.String(), "Warning: the fullsend Jira gateway skips this property")
		assert.Contains(t, env.out.String(), `"environment"`, "the raw value is still printed")
	})

	t.Run("legacy single-grant property warns and exits nonzero", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The previous schema was one flat grant object; the dict
		// schema replaces it, so the old shape is now one the gateway
		// skips.
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			writePropertyResponse(t, w, `{"repository":"acme/widget","repository_id":"123456789","repository_owner_id":"987654321","level":"read"}`)
		})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "will not harvest")
	})

	t.Run("invalid project key", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.project = "1PROJ"
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})
}

func TestJiraGrantRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	propertyPath := "/rest/api/3/project/PROJ/properties/fullsend.grants"

	t.Run("removes one repository, keeping the others", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		deleted := false
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeGrantMap(t, w, validGrant, otherGrant)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				require.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			case http.MethodDelete:
				deleted = true
				w.WriteHeader(http.StatusNoContent)
			}
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.False(t, deleted, "removing one of several grants must not delete the property")
		var got map[string]jira.GrantEntry
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.NotContains(t, got, "acme/widget")
		assert.Equal(t, otherGrant.Entry(), got["acme/gadget"])
		assert.Contains(t, env.out.String(), "Removed the grant of acme/widget (level read) from project PROJ (1 repositories remain)")
	})

	t.Run("removing the last grant deletes the property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		deleted := false
		put := false
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writeGrantMap(t, w, validGrant)
			case http.MethodPut:
				put = true
				w.WriteHeader(http.StatusOK)
			case http.MethodDelete:
				deleted = true
				w.WriteHeader(http.StatusNoContent)
			}
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.True(t, deleted, "removing the last grant must delete the property")
		assert.False(t, put)
		assert.Contains(t, env.out.String(), "it was the last one, so the property is deleted")
	})

	t.Run("absent property is not an error", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "no grant to remove")
	})

	t.Run("repository not granted is not an error", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			writeGrantMap(t, w, otherGrant)
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "does not grant acme/widget")
	})

	t.Run("unreadable property is refused, not overwritten", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			writePropertyResponse(t, w, `{"environment":"prod"}`)
		})
		err := runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read")
	})

	t.Run("invalid repository", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		err := runJiraGrantRemove(ctx, &env.cfg, "widget")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not owner/name")
	})

	t.Run("dry run removes nothing", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		env.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("no request expected, got %s %s", r.Method, r.URL)
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "Dry run: would remove acme/widget from the grants of project PROJ")
	})
}

func TestJiraGrantCommands_URLValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// No testClient, so client() builds the connection from --jira-url;
	// every invalid shape fails with the same flag-naming error before
	// credentials are read.
	for name, url := range map[string]string{
		"empty":       "",
		"http site":   "http://acme.atlassian.net",
		"credentials": "https://user:token@acme.atlassian.net",
		"query":       "https://acme.atlassian.net?x=1",
		"fragment":    "https://acme.atlassian.net#top",
		"not a URL":   "acme.atlassian.net",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := &jiraProjectConfig{
				project:       "PROJ",
				jiraURL:       url,
				testWriter:    &strings.Builder{},
				testErrWriter: &strings.Builder{},
			}
			err := runJiraGrantShow(ctx, cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--jira-url must be an https URL without credentials, query, or fragment")
		})
	}
}

// TestJiraGrantClientFromURL checks that a valid --jira-url reaches
// credential resolution, proving client() gets past URL validation.
// No t.Parallel: t.Setenv is incompatible with it.
func TestJiraGrantClientFromURL(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "")
	t.Setenv(jira.EmailEnvVar, "")
	t.Setenv(jira.ClientIDEnvVar, "")
	t.Setenv(jira.ClientSecretEnvVar, "")
	cfg := &jiraProjectConfig{
		project:       "PROJ",
		jiraURL:       "https://acme.atlassian.net",
		testWriter:    &strings.Builder{},
		testErrWriter: &strings.Builder{},
	}
	err := runJiraGrantShow(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), jira.TokenEnvVar)
	assert.NotContains(t, err.Error(), "--jira-url")
}

// TestJiraGrantCommandExecute runs the cobra commands end to end,
// covering the RunE paths the wiring test cannot: flag parsing into the
// config, and errors returned through cobra.
func TestJiraGrantCommandExecute(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, args ...string) error {
		t.Helper()
		root := newRootCmd()
		root.SetOut(&strings.Builder{})
		root.SetErr(&strings.Builder{})
		root.SetArgs(append([]string{"jira", "grant"}, args...))
		return root.Execute()
	}

	t.Run("add with an invalid level is rejected", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "PROJ",
			"--jira-url", "https://acme.atlassian.net",
			"--repository", "acme/widget",
			"--repository-id", "123456789",
			"--repository-owner-id", "987654321",
			"--level", "admin")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "level must be read or write")
	})

	t.Run("add rejects an invalid --jira-url", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "PROJ",
			"--jira-url", "http://acme.atlassian.net",
			"--repository", "acme/widget",
			"--repository-id", "123456789",
			"--repository-owner-id", "987654321",
			"--level", "read")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--jira-url must be an https URL")
	})

	t.Run("add with an invalid project key", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "proj",
			"--jira-url", "https://acme.atlassian.net",
			"--repository", "acme/widget",
			"--repository-id", "123456789",
			"--repository-owner-id", "987654321",
			"--level", "read")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})

	t.Run("show with an invalid project key", func(t *testing.T) {
		t.Parallel()
		err := run(t, "show", "1PROJ", "--jira-url", "https://acme.atlassian.net")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Jira project key")
	})

	t.Run("show rejects an invalid --jira-url", func(t *testing.T) {
		t.Parallel()
		err := run(t, "show", "PROJ", "--jira-url", "https://user:token@acme.atlassian.net")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--jira-url must be an https URL")
	})

	t.Run("remove requires --repository", func(t *testing.T) {
		t.Parallel()
		err := run(t, "remove", "PROJ", "--jira-url", "https://acme.atlassian.net")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `required flag(s) "repository"`)
	})

	t.Run("remove with an invalid repository", func(t *testing.T) {
		t.Parallel()
		err := run(t, "remove", "PROJ", "--jira-url", "https://acme.atlassian.net", "--repository", "widget")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not owner/name")
	})

	t.Run("remove rejects an invalid --jira-url", func(t *testing.T) {
		t.Parallel()
		err := run(t, "remove", "PROJ", "--jira-url", "ftp://acme.atlassian.net", "--repository", "acme/widget")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--jira-url must be an https URL")
	})

	t.Run("missing jira-url fails flag validation", func(t *testing.T) {
		t.Parallel()
		err := run(t, "show", "PROJ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `required flag(s) "jira-url"`)
	})

	t.Run("missing repository flags fail flag validation", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "PROJ", "--level", "read")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `required flag(s) "jira-url", "repository", "repository-id", "repository-owner-id"`)
	})
}

func TestJiraGrantWriterDefaults(t *testing.T) {
	t.Parallel()
	// A config without test writers falls back to the process streams.
	cfg := jiraProjectConfig{}
	assert.NotNil(t, cfg.writer())
	assert.NotNil(t, cfg.errWriter())
}

// TestJiraGrantCommandWiring checks the cobra wiring: the groups exist,
// the subcommands are registered, and the identity flags are required.
// The service-account group's wiring is checked in
// jira_serviceaccount_test.go.
func TestJiraGrantCommandWiring(t *testing.T) {
	t.Parallel()

	root := newRootCmd()
	jiraCmd, _, err := root.Find([]string{"jira", "grant"})
	require.NoError(t, err)
	require.Equal(t, "grant", jiraCmd.Name())

	for _, sub := range []string{"add", "show", "remove"} {
		subCmd, _, err := jiraCmd.Find([]string{sub})
		require.NoError(t, err)
		require.Equal(t, sub, subCmd.Name())
	}

	addCmd, _, err := jiraCmd.Find([]string{"add"})
	require.NoError(t, err)
	for _, flag := range []string{"jira-url", "repository", "repository-id", "repository-owner-id", "level", "dry-run", "force"} {
		assert.NotNil(t, addCmd.Flags().Lookup(flag), "add must have --%s", flag)
	}
	assert.Nil(t, addCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	assert.Nil(t, addCmd.Flags().Lookup("service-account"), "role membership is managed by the service-account commands")

	removeCmd, _, err := jiraCmd.Find([]string{"remove"})
	require.NoError(t, err)
	for _, flag := range []string{"jira-url", "repository", "dry-run"} {
		assert.NotNil(t, removeCmd.Flags().Lookup(flag), "remove must have --%s", flag)
	}
	assert.Nil(t, removeCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	assert.Nil(t, removeCmd.Flags().Lookup("service-account"), "role membership is managed by the service-account commands")

	showCmd, _, err := jiraCmd.Find([]string{"show"})
	require.NoError(t, err)
	assert.NotNil(t, showCmd.Flags().Lookup("jira-url"))
	assert.Nil(t, showCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	assert.Nil(t, showCmd.Flags().Lookup("dry-run"), "show is read-only; it has no --dry-run")
	assert.Nil(t, showCmd.Flags().Lookup("service-account"), "show reads the property only")
}

// readAll drains r.Body.
func readAll(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	return io.ReadAll(r.Body)
}

// writeGrantMap writes an EntityPropertyValue holding the grants.
func writeGrantMap(t *testing.T, w http.ResponseWriter, gs ...jira.Grant) {
	t.Helper()
	m := make(jira.GrantMap, len(gs))
	for _, g := range gs {
		m[g.Repository] = g.Entry()
	}
	data, err := json.Marshal(m)
	require.NoError(t, err)
	writePropertyResponse(t, w, string(data))
}

// writePropertyResponse writes raw as a property value response.
func writePropertyResponse(t *testing.T, w http.ResponseWriter, raw string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte(`{"key":"fullsend.grants","value":` + raw + `}`))
	require.NoError(t, err)
}

// writePlainJSON writes raw as a plain JSON response body.
func writePlainJSON(t *testing.T, w http.ResponseWriter, raw string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte(raw))
	require.NoError(t, err)
}
