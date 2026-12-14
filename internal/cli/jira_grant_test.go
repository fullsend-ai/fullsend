package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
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

// stubProjectProperties serves the project's property-key list, so a
// 404 on a property read resolves to "property absent" rather than
// "project missing". The returned flag reports that the handler ran;
// assert it after the action (go-code.md § httptest
// handler-invocation assertions).
func stubProjectProperties(t *testing.T, mux *http.ServeMux) *bool {
	t.Helper()
	called := false
	mux.HandleFunc("/rest/api/3/project/PROJ/properties", func(w http.ResponseWriter, r *http.Request) {
		called = true
		assert.Equal(t, http.MethodGet, r.Method)
		writePlainJSON(t, w, `{"keys":[{"key":"other.property"}]}`)
	})
	return &called
}

// stubMissingProject 404s the project's property-key list, so a 404 on
// a property read resolves to "project missing". The returned flag
// reports that the handler ran; assert it after the action.
func stubMissingProject(t *testing.T, mux *http.ServeMux) *bool {
	t.Helper()
	called := false
	mux.HandleFunc("/rest/api/3/project/PROJ/properties", func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNotFound)
	})
	return &called
}

// propertyEndpointPath is the entity-property endpoint path the client
// requests for cfg's project and effective grants property key (the
// --property-key value, or the gateway default when unset), so a stub
// registers exactly the path the command calls.
func (cfg *jiraProjectConfig) propertyEndpointPath() string {
	key := cfg.propertyKey
	if key == "" {
		key = jira.GrantPropertyKey
	}
	return "/rest/api/3/project/" + cfg.project + "/properties/" + key
}

// propertyAnswer answers one call on the grants-property endpoint. It
// runs on the httptest server's goroutine, so it must assert with
// assert, never require (go-code.md § assertions inside goroutines).
type propertyAnswer func(w http.ResponseWriter, r *http.Request)

// answersStatus answers a property call with a bare status code.
func answersStatus(code int) propertyAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
	}
}

// answersAbsent answers a property read with 404: the property does
// not exist on the project.
var answersAbsent = answersStatus(http.StatusNotFound)

// answersGrants answers the property read with a grant map holding gs.
func answersGrants(t *testing.T, gs ...jira.Grant) propertyAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		writeGrantMap(t, w, gs...)
	}
}

// answersGrantsWithSkipped answers the property read with a grant map
// holding gs plus raw skipped entries, as the gateway's lenient reader
// would find them.
func answersGrantsWithSkipped(t *testing.T, skipped map[string]string, gs ...jira.Grant) propertyAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		writeGrantMapWithSkipped(t, w, skipped, gs...)
	}
}

// answersRawValue answers the property read with raw as the property's
// JSON value, served verbatim.
func answersRawValue(t *testing.T, raw string) propertyAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		writePropertyResponse(t, w, raw)
	}
}

// answersCapturingBody answers a property write with 200 and stores
// the request body.
func answersCapturingBody(t *testing.T, body *[]byte) propertyAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		var err error
		*body, err = readAll(r)
		assert.NoError(t, err)
		w.WriteHeader(http.StatusOK)
	}
}

// answersDeletingProperty answers a property DELETE with 204 and
// records that it ran.
func answersDeletingProperty(deleted *bool) propertyAnswer {
	return func(w http.ResponseWriter, r *http.Request) {
		*deleted = true
		w.WriteHeader(http.StatusNoContent)
	}
}

// propertyStub is a declarative stub for the grants-property endpoint:
// get answers the property read, put the property write, del the
// property DELETE. A nil answer makes that call unexpected — reaching
// it fails the test, rather than returning an empty 200 the client
// would read as success — which is how the stubs assert that a dry run
// writes nothing or that a no-op grant is not rewritten. nil for get is
// likewise unexpected: every grant command reads the property first.
type propertyStub struct {
	get propertyAnswer
	put propertyAnswer
	del propertyAnswer
}

// serveProperty registers the grants-property endpoint for one command
// run, applying the go-code.md httptest patterns: assertions inside the
// handler use assert, never require, and the test asserts afterwards
// that the handler was actually invoked. The invocation check runs from
// t.Cleanup, so no subtest can forget it.
func (env *grantTestEnv) serveProperty(t *testing.T, stub propertyStub) {
	t.Helper()
	called := false
	env.mux.HandleFunc(env.cfg.propertyEndpointPath(), func(w http.ResponseWriter, r *http.Request) {
		called = true
		var answer propertyAnswer
		switch r.Method {
		case http.MethodGet:
			answer = stub.get
		case http.MethodPut:
			answer = stub.put
		case http.MethodDelete:
			answer = stub.del
		}
		if answer == nil {
			t.Errorf("unexpected %s %s on the grants property", r.Method, r.URL)
			return
		}
		answer(w, r)
	})
	t.Cleanup(func() {
		assert.True(t, called, "grants property handler was not called — URL path mismatch")
	})
}

func TestJiraGrantAdd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("starts the grants on a fresh project", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		propertiesCalled := stubProjectProperties(t, env.mux)
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersAbsent, put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ (1 repositories)")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("merges into the existing grants", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersGrants(t, otherGrant), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		// The other repository's grant must survive the merge.
		assert.JSONEq(t, `{"acme/gadget":`+grantJSON(t, otherGrant)+`,"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ (2 repositories)")
	})

	t.Run("existing identical grant is a no-op, including on a dry run", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		// put is nil: rewriting an identical grant must not PUT at all.
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.Contains(t, env.out.String(), "already grants acme/widget at level read; the grant is unchanged")
		assert.NotContains(t, env.out.String(), "Dry run: would grant", "an unchanged grant must not preview a change")
	})

	t.Run("dry run of a new repository counts the merged map", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		env.serveProperty(t, propertyStub{get: answersGrants(t, otherGrant)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.Contains(t, env.out.String(), "which would grant 2 repositories")
	})

	t.Run("changing a granted repository requires force", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		changed := validGrant
		changed.Level = jira.GrantLevelWrite
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant)})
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
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, changed, true))
		assert.Contains(t, env.out.String(), "Changing the grant of acme/widget on project PROJ from level read (repository 123456789, owner 987654321) to level write (repository 123456789, owner 987654321)")
		var got map[string]jira.GrantEntry
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.Equal(t, jira.GrantLevelWrite, got["acme/widget"].Level, "the forced repository changes")
		assert.Equal(t, otherGrant.Entry(), got["acme/gadget"], "the other repository's grant is kept")
	})

	t.Run("null property requires force", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `null`)})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read")
		assert.Contains(t, err.Error(), "--force")
	})

	t.Run("force overwrites a null property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `null`), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Contains(t, env.out.String(), "Overwriting the unreadable fullsend.grants property")
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
	})

	t.Run("a malformed entry is merged around, not forced", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"environment": `"prod"`}, otherGrant),
			put: answersCapturingBody(t, &putBody),
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false), "a malformed entry must not require --force")
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.Contains(t, got, "acme/widget", "the new grant is written")
		assert.JSONEq(t, `"prod"`, string(got["environment"]), "the malformed entry is preserved verbatim")
		assert.Contains(t, got, "acme/gadget", "the valid grant is kept")
		assert.Contains(t, env.errOut.String(), "Warning: the gateway skips these grant entries on project PROJ, which this command preserves untouched: environment")
	})

	t.Run("a malformed entry under the target key is replaced without force", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"acme/widget": `{"level":"admin","repository_id":"1","repository_owner_id":"2"}`}, otherGrant),
			put: answersCapturingBody(t, &putBody),
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.JSONEq(t, grantJSON(t, validGrant), string(got["acme/widget"]), "the valid grant replaces the malformed entry")
		assert.Contains(t, got, "acme/gadget")
	})

	t.Run("force overwrites an unreadable property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `"legacy"`), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Contains(t, env.out.String(), "Overwriting the unreadable fullsend.grants property")
		// The unreadable data is discarded: the new property holds only
		// the granted repository.
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
	})

	t.Run("a non-UTF-8 property requires force, and force overwrites it", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The served value carries a raw 0xff byte inside a string;
		// the gateway skips such a property whole, so the command must
		// refuse to merge into it and require --force to overwrite.
		var putBody []byte
		env.serveProperty(t, propertyStub{
			get: answersRawValue(t, "{\"acme/junk\":\"\xff\"}"),
			put: answersCapturingBody(t, &putBody),
		})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not valid UTF-8")
		assert.Contains(t, err.Error(), "--force")
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Contains(t, env.out.String(), "Overwriting the unreadable fullsend.grants property")
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
	})

	t.Run("a force dry run previews the overwrite, it does not do it", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		// put is nil: a dry run must not PUT.
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `"legacy"`)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Contains(t, env.out.String(), "Would overwrite the unreadable fullsend.grants property on project PROJ, discarding the grants it holds")
		assert.NotContains(t, env.out.String(), "Overwriting the unreadable", "a dry run must not state the overwrite in the present tense")
		assert.Contains(t, env.out.String(), "Dry run: would grant acme/widget at level read on project PROJ")
	})

	t.Run("a force dry run of a level change previews it", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		changed := validGrant
		changed.Level = jira.GrantLevelWrite
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, changed, true))
		assert.Contains(t, env.out.String(), "Would change the grant of acme/widget on project PROJ from level read (repository 123456789, owner 987654321) to level write (repository 123456789, owner 987654321)")
		assert.NotContains(t, env.out.String(), "Changing the grant of", "a dry run must not state the change in the present tense")
	})

	t.Run("a failed write leaves no force notice", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `"legacy"`), put: answersStatus(http.StatusForbidden)})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, true)
		require.Error(t, err)
		assert.NotContains(t, env.out.String(), "Overwriting the unreadable", "the notice must not outlive a failed write")
	})

	t.Run("a forced change that alters only the repository ID names it", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The property holds the same repository at the same level under
		// an older numeric identity: the forced change is in the ID
		// only, and the notice must name it rather than read "from
		// level read to level read".
		stale := validGrant
		stale.RepositoryID = "111"
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersGrants(t, stale), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Contains(t, env.out.String(), "Changing the grant of acme/widget on project PROJ from level read (repository 111, owner 987654321) to level read (repository 123456789, owner 987654321)")
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
	})

	t.Run("a case-variant of a granted repository is the same repository", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The property grants acme/widget; the add asks for Acme/Widget.
		// The lookup must find the existing entry (GitHub names are
		// case-insensitive), not write both spellings — a value the
		// gateway's strict reader refuses wholesale.
		variac := validGrant
		variac.Repository = "Acme/Widget"
		// put is nil: an identical grant under a case-variant key must
		// not be rewritten.
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, variac, false))
		assert.Contains(t, env.out.String(), "already grants acme/widget at level read; the grant is unchanged")
	})

	t.Run("changing a grant through a case-variant requires force", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		variac := validGrant
		variac.Repository = "Acme/Widget"
		variac.Level = jira.GrantLevelWrite
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant)})
		err := runJiraGrantAdd(ctx, &env.cfg, variac, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already grants acme/widget at level read")
		assert.Contains(t, err.Error(), "--force")
	})

	t.Run("force through a case-variant rewrites under a single key", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		variac := validGrant
		variac.Repository = "Acme/Widget"
		variac.Level = jira.GrantLevelWrite
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, variac, true))
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.NotContains(t, got, "acme/widget", "the old spelling is replaced, not kept beside the new one")
		assert.JSONEq(t, grantJSON(t, variac), string(got["Acme/Widget"]), "the requested spelling holds the new grant")
		assert.Contains(t, got, "acme/gadget", "the other repository's grant is kept")
		assert.Contains(t, env.out.String(), "Changing the grant of acme/widget on project PROJ from level read (repository 123456789, owner 987654321) to level write (repository 123456789, owner 987654321)")
	})

	t.Run("force rekeys an identical grant to the requested spelling", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		variac := validGrant
		variac.Repository = "Acme/Widget"
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, variac, true))
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.NotContains(t, got, "acme/widget")
		assert.Contains(t, got, "Acme/Widget")
		assert.Contains(t, env.out.String(), "Rekeying acme/widget as Acme/Widget on project PROJ")
	})

	t.Run("a case-variant of a skipped entry is replaced under a single key", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"ACME/WIDGET": `"junk"`}, otherGrant),
			put: answersCapturingBody(t, &putBody),
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false), "a malformed entry under a case-variant of the key is replaced, not forced")
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.JSONEq(t, grantJSON(t, validGrant), string(got["acme/widget"]))
		assert.NotContains(t, got, "ACME/WIDGET", "the case-variant skipped entry is not kept beside the new grant")
		assert.Contains(t, got, "acme/gadget")
	})

	t.Run("custom --property-key targets that property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.propertyKey = "fullsend.gateway.grant"
		propertiesCalled := stubProjectProperties(t, env.mux)
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersAbsent, put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ (1 repositories)")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("invalid --property-key is rejected before any request", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.propertyKey = "not a key"
		env.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("no request expected, got %s %s", r.Method, r.URL)
		})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--property-key")
		assert.Contains(t, err.Error(), "letters, digits, dots, underscores, or hyphens")
	})

	t.Run("an empty --property-key means the default", func(t *testing.T) {
		t.Parallel()
		// Direct construction leaves the field empty; the default
		// gateway key applies.
		env := newGrantTestEnv(t)
		env.cfg.propertyKey = ""
		propertiesCalled := stubProjectProperties(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent, put: answersStatus(http.StatusOK)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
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
		// put is nil: a dry run must not PUT.
		env.serveProperty(t, propertyStub{get: answersGrants(t, otherGrant)})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.Contains(t, env.out.String(), "Dry run: would grant acme/widget at level read on project PROJ (which would grant 2 repositories)")
	})

	t.Run("missing project is an error, even on a dry run", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		propertiesCalled := stubMissingProject(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err, "a dry run must not report success for a project that does not exist")
		assert.Contains(t, err.Error(), "project PROJ was not found on the Jira site")
		assert.NotContains(t, env.out.String(), "Dry run: would grant", "a missing project must not look like a fresh one")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("a failing write fails the command", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersGrants(t, otherGrant), put: answersStatus(http.StatusInternalServerError)})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "set project property fullsend.grants on PROJ")
		assert.Contains(t, err.Error(), "jira api: 500")
		assert.NotContains(t, env.out.String(), "Granted acme/widget", "no success message when the write fails")
	})
}

// TestJiraGrantUpdateConcurrency covers the read-verify-write loop:
// another writer changing the property between the read and the write
// restarts the update on the fresh value instead of overwriting it.
func TestJiraGrantUpdateConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	propertyPath := "/rest/api/3/project/PROJ/properties/fullsend.grants"

	t.Run("add merges onto the value a concurrent writer left", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// GET 1 (snapshot) sees only otherGrant; the verification GET
		// sees a concurrently-added third grant; the retry's snapshot
		// and verification see the same fresh value.
		third := jira.Grant{Repository: "acme/extra", RepositoryID: "777", RepositoryOwnerID: "987654321", Level: jira.GrantLevelRead}
		gets := 0
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				gets++
				if gets == 1 {
					writeGrantMap(t, w, otherGrant)
					return
				}
				writeGrantMap(t, w, otherGrant, third)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				assert.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		assert.GreaterOrEqual(t, gets, 3, "the changed verification must trigger a re-read")
		var got map[string]jira.GrantEntry
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.Equal(t, validGrant.Entry(), got["acme/widget"], "the added grant is written")
		assert.Equal(t, third.Entry(), got["acme/extra"], "the concurrently-added grant survives")
		assert.Equal(t, otherGrant.Entry(), got["acme/gadget"], "the pre-existing grant survives")
		assert.Contains(t, env.errOut.String(), "changed while this command ran; retrying")
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ (3 repositories)")
	})

	t.Run("a retried force prints its notice once", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The snapshot (GET 1) sees an unreadable property; the
		// verification GET sees a concurrent writer's value, so the
		// first attempt is discarded; the retry's snapshot (GET 3) and
		// verification (GET 4) see the same unreadable value, and the
		// write goes through. The overwrite notice rides the action's
		// message, so it prints once with it — not once per attempt.
		gets := 0
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				gets++
				if gets == 2 {
					writeGrantMap(t, w, otherGrant)
					return
				}
				writePropertyResponse(t, w, `"legacy"`)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				assert.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, true))
		assert.Equal(t, 4, gets, "two attempts: a snapshot and a verification read each")
		assert.Equal(t, 1, strings.Count(env.out.String(), "Overwriting the unreadable"), "the notice prints once, not once per attempt")
		assert.Contains(t, env.errOut.String(), "changed while this command ran; retrying")
		assert.Contains(t, env.out.String(), "Granted acme/widget at level read on project PROJ")
		assert.JSONEq(t, `{"acme/widget":`+grantJSON(t, validGrant)+`}`, string(putBody))
	})

	t.Run("remove keeps a grant a concurrent writer added", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The snapshot holds only validGrant, so removing it would
		// delete the property; the verification sees otherGrant added
		// concurrently, so the retry removes only validGrant and keeps
		// the property.
		gets := 0
		deleted := false
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				gets++
				if gets == 1 {
					writeGrantMap(t, w, validGrant)
					return
				}
				writeGrantMap(t, w, validGrant, otherGrant)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				assert.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			case http.MethodDelete:
				deleted = true
				w.WriteHeader(http.StatusNoContent)
			}
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.False(t, deleted, "the property must not be deleted once it holds another grant")
		var got map[string]jira.GrantEntry
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.NotContains(t, got, "acme/widget")
		assert.Equal(t, otherGrant.Entry(), got["acme/gadget"], "the concurrently-added grant survives")
		assert.Contains(t, env.out.String(), "Removed the grant of acme/widget (level read) from project PROJ (1 repositories remain)")
	})

	t.Run("persisting contention fails with no change made", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// Every read returns a different value, so every verification
		// fails.
		gets := 0
		put := false
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				gets++
				writeGrantMap(t, w, jira.Grant{
					Repository:        fmt.Sprintf("acme/repo%d", gets),
					RepositoryID:      "1",
					RepositoryOwnerID: "2",
					Level:             jira.GrantLevelRead,
				})
			case http.MethodPut:
				put = true
				w.WriteHeader(http.StatusOK)
			}
		})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kept changing while this command ran")
		assert.Contains(t, err.Error(), "no change was made, run the command again")
		assert.False(t, put, "nothing is written when contention persists")
		assert.Greater(t, gets, 0, "handler was not called — URL path mismatch")
	})

	t.Run("a property created after an empty snapshot restarts the add", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		propertiesCalled := stubProjectProperties(t, env.mux)
		// GET 1 (snapshot) 404s; the verification GET sees a property
		// another writer created, so the add restarts and merges onto
		// it instead of overwriting it.
		gets := 0
		var putBody []byte
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				gets++
				if gets == 1 {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeGrantMap(t, w, otherGrant)
			case http.MethodPut:
				var err error
				putBody, err = readAll(r)
				assert.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}
		})
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, validGrant, false))
		var got map[string]jira.GrantEntry
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.Equal(t, validGrant.Entry(), got["acme/widget"])
		assert.Equal(t, otherGrant.Entry(), got["acme/gadget"], "the concurrently-created property's grant survives")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("a failing verification read fails the command", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		gets := 0
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				gets++
				if gets == 1 {
					writeGrantMap(t, w, otherGrant)
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			t.Errorf("no write expected, got %s", r.Method)
		})
		err := runJiraGrantAdd(ctx, &env.cfg, validGrant, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get project property")
		assert.Greater(t, gets, 0, "handler was not called — URL path mismatch")
	})

	t.Run("normalized encoding is not contention", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The verification read returns the same grants with different
		// whitespace: Jira may normalize the stored encoding, which is
		// not a concurrent change. The two reads differ in bytes, so
		// only the parsed comparison can accept them — and exactly two
		// GETs, snapshot plus verification, pins that it did, because a
		// restart would read again.
		gets := 0
		put := false
		env.mux.HandleFunc(propertyPath, func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				gets++
				if gets == 1 {
					writePropertyResponse(t, w, `{"acme/widget":{"level":"read","repository_id":"123456789","repository_owner_id":"987654321"}}`)
					return
				}
				writePropertyResponse(t, w, `{"acme/widget": {"level": "read", "repository_id": "123456789", "repository_owner_id": "987654321"} }`)
			case http.MethodPut:
				put = true
				w.WriteHeader(http.StatusOK)
			}
		})
		other := validGrant
		other.Repository = "acme/gadget"
		other.RepositoryID = "555"
		other.Level = jira.GrantLevelWrite
		require.NoError(t, runJiraGrantAdd(ctx, &env.cfg, other, false))
		assert.True(t, put, "a whitespace-only difference must not restart the update")
		assert.Equal(t, 2, gets, "a snapshot and one verification read; a restart would read again")
		assert.NotContains(t, env.errOut.String(), "retrying", "a whitespace-only difference is not contention")
	})
}

func TestJiraGrantShow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("prints the grants", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant)})
		require.NoError(t, runJiraGrantShow(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), `"acme/widget"`)
		assert.Contains(t, env.out.String(), `"acme/gadget"`)
		assert.Contains(t, env.out.String(), `"level": "read"`)
		assert.Contains(t, env.out.String(), `"level": "write"`)
	})

	t.Run("missing property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		propertiesCalled := stubProjectProperties(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		require.NoError(t, runJiraGrantShow(ctx, &env.cfg))
		assert.Contains(t, env.errOut.String(), "has no fullsend.grants property")
		assert.Empty(t, env.out.String())
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("missing project is an error, not a no-grants notice", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		propertiesCalled := stubMissingProject(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project PROJ was not found on the Jira site")
		assert.NotContains(t, env.errOut.String(), "grants no repository", "a missing project must not look like an empty one")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("skipped entries are named, and the rest still load", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersGrantsWithSkipped(t, map[string]string{"environment": `"prod"`}, validGrant)})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1 grant entries the gateway will not load")
		assert.Contains(t, env.errOut.String(), "Warning: the fullsend Jira gateway skips these grant entries: environment; the other 1 still load")
		assert.Contains(t, env.out.String(), `"acme/widget"`, "the raw value is still printed")
	})

	t.Run("malformed property warns and exits nonzero", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `{"environment":"prod"}`)})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "will not load")
		assert.Contains(t, env.errOut.String(), "Warning: the fullsend Jira gateway skips these grant entries: environment")
		assert.Contains(t, env.out.String(), `"environment"`, "the raw value is still printed")
	})

	t.Run("null property warns and exits nonzero", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// A stored JSON null is not an object of grants; the gateway's
		// strict decoder skips it, so show must warn rather than
		// report a valid empty value.
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `null`)})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "will not harvest")
		assert.Contains(t, env.errOut.String(), "Warning: the fullsend Jira gateway skips this property")
		assert.Contains(t, env.errOut.String(), "it is null")
	})

	t.Run("duplicate keys warn as a whole-property skip", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// Keys that differ only in ASCII case: the gateway's strict
		// decoder refuses the whole property.
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `{"acme/widget":{"level":"read","repository_id":"1","repository_owner_id":"2"},"ACME/WIDGET":{"level":"write","repository_id":"1","repository_owner_id":"2"}}`)})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "will not harvest")
		assert.Contains(t, env.errOut.String(), "Warning: the fullsend Jira gateway skips this property")
		assert.Contains(t, env.errOut.String(), "duplicate object key")
	})

	t.Run("legacy single-grant property warns per entry", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The previous schema was one flat grant object; the dict
		// schema's reader treats each of its four fields as a malformed
		// entry, and nothing loads.
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `{"repository":"acme/widget","repository_id":"123456789","repository_owner_id":"987654321","level":"read"}`)})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "4 grant entries the gateway will not load")
		assert.Contains(t, env.errOut.String(), "skips these grant entries: level, repository, repository_id, repository_owner_id; the other 0 still load")
	})

	t.Run("custom --property-key reads that property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.propertyKey = "fullsend.gateway.grant"
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant)})
		require.NoError(t, runJiraGrantShow(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), `"acme/widget"`)
	})

	t.Run("custom --property-key with no such property reports absence", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.propertyKey = "fullsend.gateway.grant"
		propertiesCalled := stubProjectProperties(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		require.NoError(t, runJiraGrantShow(ctx, &env.cfg))
		assert.Contains(t, env.errOut.String(), "has no fullsend.gateway.grant property")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("a failing read fails the command", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// A 500 is transient, so the client retries the GET and
		// surfaces the wrapped API error once the retries are
		// exhausted. It is not a 404, so no project check follows.
		env.serveProperty(t, propertyStub{get: answersStatus(http.StatusInternalServerError)})
		err := runJiraGrantShow(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "get project property fullsend.grants on PROJ")
		assert.Contains(t, err.Error(), "jira api: 500")
		assert.Empty(t, env.out.String(), "no grants are printed when the property cannot be read")
	})
}

func TestJiraGrantRemove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("removes one repository, keeping the others", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		deleted := false
		env.serveProperty(t, propertyStub{
			get: answersGrants(t, validGrant, otherGrant),
			put: answersCapturingBody(t, &putBody),
			del: answersDeletingProperty(&deleted),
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
		// put is nil: emptying the property deletes it, no PUT happens.
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant), del: answersDeletingProperty(&deleted)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.True(t, deleted, "removing the last grant must delete the property")
		assert.Contains(t, env.out.String(), "it was the last one, so the property is deleted")
	})

	t.Run("absent property is not an error", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		propertiesCalled := stubProjectProperties(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "no grant to remove")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("missing project is an error, not a nothing-to-remove notice", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		propertiesCalled := stubMissingProject(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		err := runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "project PROJ was not found on the Jira site")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("repository not granted is not an error", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersGrants(t, otherGrant)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "does not grant acme/widget")
	})

	t.Run("a case-variant removes the stored entry", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant), put: answersCapturingBody(t, &putBody)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, "Acme/Widget"))
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.NotContains(t, got, "acme/widget", "the stored spelling is removed")
		assert.NotContains(t, got, "Acme/Widget")
		assert.Contains(t, got, "acme/gadget")
		assert.Contains(t, env.out.String(), "Removed the grant of acme/widget (level read) from project PROJ (1 repositories remain)")
	})

	t.Run("a case-variant removes a skipped entry", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"ACME/WIDGET": `"junk"`}, otherGrant),
			put: answersCapturingBody(t, &putBody),
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, "acme/widget"))
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(putBody, &got))
		assert.NotContains(t, got, "ACME/WIDGET")
		assert.Contains(t, got, "acme/gadget")
		assert.Contains(t, env.out.String(), "Removed the malformed grant entry ACME/WIDGET")
	})

	t.Run("removes a malformed entry, keeping the valid grants", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"acme/widget": `{"level":"admin","repository_id":"1","repository_owner_id":"2"}`}, otherGrant),
			put: answersCapturingBody(t, &putBody),
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.JSONEq(t, `{"acme/gadget":`+grantJSON(t, otherGrant)+`}`, string(putBody), "the malformed entry is gone and the valid grant remains")
		assert.Contains(t, env.out.String(), "Removed the malformed grant entry acme/widget from project PROJ (1 repositories remain)")
	})

	t.Run("removing the only entry, a malformed one, deletes the property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		deleted := false
		// put is nil: no PUT is expected when the property is emptied.
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"acme/widget": `"junk"`}),
			del: answersDeletingProperty(&deleted),
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.True(t, deleted)
		assert.Contains(t, env.out.String(), "Removed the malformed grant entry acme/widget from project PROJ; it was the last one, so the property is deleted")
	})

	t.Run("removing the last grant keeps the property when skipped entries remain", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		var putBody []byte
		deleted := false
		env.serveProperty(t, propertyStub{
			get: answersGrantsWithSkipped(t, map[string]string{"environment": `"prod"`}, validGrant),
			put: answersCapturingBody(t, &putBody),
			del: answersDeletingProperty(&deleted),
		})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.False(t, deleted, "the property is not deleted while a skipped entry remains")
		assert.JSONEq(t, `{"environment":"prod"}`, string(putBody), "the skipped entry is preserved, not discarded with the last grant")
		assert.Contains(t, env.out.String(), "Removed the grant of acme/widget (level read) from project PROJ (0 repositories remain)")
	})

	t.Run("unreadable property is refused, not overwritten", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.serveProperty(t, propertyStub{get: answersRawValue(t, `"legacy"`)})
		err := runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot read")
	})

	t.Run("custom --property-key deletes that property", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.propertyKey = "fullsend.gateway.grant"
		deleted := false
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant), del: answersDeletingProperty(&deleted)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.True(t, deleted)
		assert.Contains(t, env.out.String(), "Removed the grant of acme/widget (level read) from project PROJ")
	})

	t.Run("dry run previews the removal without writing", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		// put and del are nil: reaching either fails the test, so a
		// dry-run mutation cannot pass unnoticed.
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant, otherGrant)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "Dry run: would remove the grant of acme/widget (level read) from project PROJ (1 repositories would remain)")
	})

	t.Run("dry run of the last grant previews the property deletion", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "it is the last one, so the property would be deleted")
	})

	t.Run("dry run on an absent repository reports nothing to remove", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		env.serveProperty(t, propertyStub{get: answersGrants(t, otherGrant)})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "does not grant acme/widget")
		assert.NotContains(t, env.out.String(), "Dry run: would remove", "an absent grant must not preview a change")
	})

	t.Run("dry run on an absent property reports nothing to remove", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		env.cfg.dryRun = true
		propertiesCalled := stubProjectProperties(t, env.mux)
		env.serveProperty(t, propertyStub{get: answersAbsent})
		require.NoError(t, runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository))
		assert.Contains(t, env.out.String(), "no grant to remove")
		assert.NotContains(t, env.out.String(), "Dry run: would remove", "an absent property must not preview a change")
		assert.True(t, *propertiesCalled, "project-properties handler was not called — URL path mismatch")
	})

	t.Run("a failing delete fails the command", func(t *testing.T) {
		t.Parallel()
		env := newGrantTestEnv(t)
		// The only grant is removed, so the property itself is deleted;
		// the DELETE is refused.
		env.serveProperty(t, propertyStub{get: answersGrants(t, validGrant), del: answersStatus(http.StatusInternalServerError)})
		err := runJiraGrantRemove(ctx, &env.cfg, validGrant.Repository)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "delete project property fullsend.grants on PROJ")
		assert.Contains(t, err.Error(), "jira api: 500")
		assert.NotContains(t, env.out.String(), "Removed", "no success message when the property is not deleted")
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

// TestJiraTokenWithoutEmail checks that a token exported without its
// account's email address is refused before any request: the shared
// client would send it as Bearer auth, which Atlassian does not accept
// for a classic token, so the failure would otherwise surface as a
// bare 401 on the first call. Both command families share client(), so
// one subtest runs through each. No t.Parallel: t.Setenv is
// incompatible with it.
func TestJiraTokenWithoutEmail(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "a-classic-token")
	t.Setenv(jira.EmailEnvVar, "")
	t.Setenv(jira.ClientIDEnvVar, "")
	t.Setenv(jira.ClientSecretEnvVar, "")

	t.Run("grant show refuses the incomplete pair", func(t *testing.T) {
		cfg := &jiraProjectConfig{
			project:       "PROJ",
			jiraURL:       "https://acme.atlassian.net",
			testWriter:    &strings.Builder{},
			testErrWriter: &strings.Builder{},
		}
		err := runJiraGrantShow(context.Background(), cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), jira.TokenEnvVar)
		assert.Contains(t, err.Error(), jira.EmailEnvVar)
		assert.Contains(t, err.Error(), "export both together")
	})

	t.Run("service-account add refuses the incomplete pair", func(t *testing.T) {
		cfg := &jiraServiceAccountConfig{
			jiraProjectConfig: jiraProjectConfig{
				project:       "PROJ",
				jiraURL:       "https://acme.atlassian.net",
				testWriter:    &strings.Builder{},
				testErrWriter: &strings.Builder{},
			},
			email: "gateway-svc@example.com",
		}
		err := runJiraServiceAccountAdd(context.Background(), cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), jira.TokenEnvVar)
		assert.Contains(t, err.Error(), jira.EmailEnvVar)
	})
}

// TestJiraGrantCommandExecute runs the cobra commands end to end,
// covering the RunE paths the wiring test cannot: flag parsing into the
// config, and errors returned through cobra. Every case is a rejected
// invocation, so the table pairs the argument list with the error
// fragment it must produce.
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

	for name, tc := range map[string]struct {
		args     []string
		contains string
	}{
		"add with an invalid level is rejected": {
			args: []string{"add", "PROJ",
				"--jira-url", "https://acme.atlassian.net",
				"--repository", "acme/widget",
				"--repository-id", "123456789",
				"--repository-owner-id", "987654321",
				"--level", "admin"},
			contains: "level must be read or write",
		},
		"add with an invalid project key": {
			args: []string{"add", "proj",
				"--jira-url", "https://acme.atlassian.net",
				"--repository", "acme/widget",
				"--repository-id", "123456789",
				"--repository-owner-id", "987654321",
				"--level", "read"},
			contains: "not a Jira project key",
		},
		// One invalid --jira-url per command, proving every leaf
		// inherits the group flag's validation.
		"add rejects an invalid --jira-url": {
			args:     []string{"add", "PROJ", "--jira-url", "http://acme.atlassian.net", "--repository", "acme/widget", "--repository-id", "123456789", "--repository-owner-id", "987654321", "--level", "read"},
			contains: "--jira-url must be an https URL",
		},
		"show rejects an invalid --jira-url": {
			args:     []string{"show", "PROJ", "--jira-url", "https://user:token@acme.atlassian.net"},
			contains: "--jira-url must be an https URL",
		},
		"remove rejects an invalid --jira-url": {
			args:     []string{"remove", "PROJ", "--jira-url", "ftp://acme.atlassian.net", "--repository", "acme/widget"},
			contains: "--jira-url must be an https URL",
		},
		"show with an invalid project key": {
			args:     []string{"show", "1PROJ", "--jira-url", "https://acme.atlassian.net"},
			contains: "not a Jira project key",
		},
		"remove requires --repository": {
			args:     []string{"remove", "PROJ", "--jira-url", "https://acme.atlassian.net"},
			contains: `required flag(s) "repository"`,
		},
		"remove with an invalid repository": {
			args:     []string{"remove", "PROJ", "--jira-url", "https://acme.atlassian.net", "--repository", "widget"},
			contains: "not owner/name",
		},
		"missing jira-url fails flag validation": {
			args:     []string{"show", "PROJ"},
			contains: `required flag(s) "jira-url"`,
		},
		"missing repository flags fail flag validation": {
			args:     []string{"add", "PROJ", "--level", "read"},
			contains: `required flag(s) "jira-url", "repository", "repository-id", "repository-owner-id"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := run(t, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.contains)
		})
	}
}

func TestJiraGrantWriterDefaults(t *testing.T) {
	t.Parallel()
	// A config without test writers falls back to the process streams.
	cfg := jiraProjectConfig{}
	assert.Equal(t, os.Stdout, cfg.writer())
	assert.Equal(t, os.Stderr, cfg.errWriter())
}

// TestJiraGrantCommandWiring checks the cobra wiring: the groups exist,
// the subcommands are registered, and the identity flags are required.
// The service-account group's wiring is checked in
// jira_serviceaccount_test.go.
func TestJiraGrantCommandWiring(t *testing.T) {
	t.Parallel()

	root := newRootCmd()
	jiraGroup, _, err := root.Find([]string{"jira"})
	require.NoError(t, err)
	require.Equal(t, "jira", jiraGroup.Name())

	// --jira-url is declared once on the group — persistent and
	// required — and inherited by every subcommand, so the connection
	// flag's help text and required-ness cannot drift between the five
	// leaf commands. Required-ness is also exercised end to end in
	// TestJiraGrantCommandExecute.
	urlFlag := jiraGroup.PersistentFlags().Lookup("jira-url")
	require.NotNil(t, urlFlag, "the jira group must declare --jira-url")
	assert.Equal(t, []string{"true"}, urlFlag.Annotations[cobra.BashCompOneRequiredFlag], "--jira-url must be required")

	jiraCmd, _, err := root.Find([]string{"jira", "grant"})
	require.NoError(t, err)
	require.Equal(t, "grant", jiraCmd.Name())

	for _, sub := range []string{"add", "show", "remove"} {
		subCmd, _, err := jiraCmd.Find([]string{sub})
		require.NoError(t, err)
		require.Equal(t, sub, subCmd.Name())
		assert.NotNil(t, subCmd.InheritedFlags().Lookup("jira-url"), "%s must inherit --jira-url", sub)
	}

	addCmd, _, err := jiraCmd.Find([]string{"add"})
	require.NoError(t, err)
	for _, flag := range []string{"property-key", "repository", "repository-id", "repository-owner-id", "level", "dry-run", "force"} {
		assert.NotNil(t, addCmd.Flags().Lookup(flag), "add must have --%s", flag)
	}
	assert.Equal(t, jira.GrantPropertyKey, addCmd.Flags().Lookup("property-key").DefValue, "--property-key must default to the gateway's key")
	assert.Nil(t, addCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	assert.Nil(t, addCmd.Flags().Lookup("service-account"), "role membership is managed by the service-account commands")

	removeCmd, _, err := jiraCmd.Find([]string{"remove"})
	require.NoError(t, err)
	for _, flag := range []string{"property-key", "repository", "dry-run"} {
		assert.NotNil(t, removeCmd.Flags().Lookup(flag), "remove must have --%s", flag)
	}
	assert.Equal(t, jira.GrantPropertyKey, removeCmd.Flags().Lookup("property-key").DefValue, "--property-key must default to the gateway's key")
	assert.Nil(t, removeCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	assert.Nil(t, removeCmd.Flags().Lookup("service-account"), "role membership is managed by the service-account commands")

	showCmd, _, err := jiraCmd.Find([]string{"show"})
	require.NoError(t, err)
	assert.NotNil(t, showCmd.Flags().Lookup("property-key"))
	assert.Equal(t, jira.GrantPropertyKey, showCmd.Flags().Lookup("property-key").DefValue, "--property-key must default to the gateway's key")
	assert.Nil(t, showCmd.Flags().Lookup("fullsend-dir"), "the jira commands read no config file")
	assert.Nil(t, showCmd.Flags().Lookup("dry-run"), "show is read-only; it has no --dry-run")
	assert.Nil(t, showCmd.Flags().Lookup("service-account"), "show reads the property only")
}

// TestGetJiraURLFlag checks the lookup the five jira leaf commands use
// to read the group's persistent --jira-url flag: cobra merges it into
// the executing subcommand's flag set, with the inherited set as the
// fallback for a command inspected before that.
func TestGetJiraURLFlag(t *testing.T) {
	t.Parallel()

	t.Run("from the merged flag set", func(t *testing.T) {
		t.Parallel()
		cmd := &cobra.Command{}
		cmd.Flags().String("jira-url", "", "")
		require.NoError(t, cmd.Flags().Set("jira-url", "https://acme.atlassian.net"))
		assert.Equal(t, "https://acme.atlassian.net", getJiraURLFlag(cmd))
	})

	t.Run("from the group's inherited flag set", func(t *testing.T) {
		t.Parallel()
		group := &cobra.Command{Use: "jira"}
		group.PersistentFlags().String("jira-url", "", "")
		require.NoError(t, group.PersistentFlags().Set("jira-url", "https://acme.atlassian.net"))

		leaf := &cobra.Command{Use: "add"}
		group.AddCommand(leaf)

		assert.Equal(t, "https://acme.atlassian.net", getJiraURLFlag(leaf))
	})

	t.Run("unset flag is empty, and validation names the flag", func(t *testing.T) {
		t.Parallel()
		leaf := &cobra.Command{Use: "add"}
		assert.Equal(t, "", getJiraURLFlag(leaf))
		assert.ErrorContains(t, validateJiraURLFlag(""), "--jira-url must be an https URL")
	})
}

// readAll drains r.Body.
func readAll(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	return io.ReadAll(r.Body)
}

// writeGrantMap writes an EntityPropertyValue holding the grants.
func writeGrantMap(t *testing.T, w http.ResponseWriter, gs ...jira.Grant) {
	t.Helper()
	m := jira.GrantMap{Entries: make(map[string]jira.GrantEntry, len(gs))}
	for _, g := range gs {
		m.Entries[g.Repository] = g.Entry()
	}
	data, err := json.Marshal(m)
	assert.NoError(t, err)
	writePropertyResponse(t, w, string(data))
}

// writeGrantMapWithSkipped writes an EntityPropertyValue holding the
// grants plus raw skipped entries, as the gateway's lenient reader
// would find them.
func writeGrantMapWithSkipped(t *testing.T, w http.ResponseWriter, skipped map[string]string, gs ...jira.Grant) {
	t.Helper()
	m := jira.GrantMap{Entries: make(map[string]jira.GrantEntry, len(gs))}
	for _, g := range gs {
		m.Entries[g.Repository] = g.Entry()
	}
	if len(skipped) > 0 {
		m.Skipped = make(map[string]json.RawMessage, len(skipped))
		for k, v := range skipped {
			m.Skipped[k] = json.RawMessage(v)
		}
	}
	data, err := json.Marshal(m)
	assert.NoError(t, err)
	writePropertyResponse(t, w, string(data))
}

// writePropertyResponse writes raw as a property value response.
func writePropertyResponse(t *testing.T, w http.ResponseWriter, raw string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte(`{"key":"fullsend.grants","value":` + raw + `}`))
	assert.NoError(t, err)
}

// writePlainJSON writes raw as a plain JSON response body.
func writePlainJSON(t *testing.T, w http.ResponseWriter, raw string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte(raw))
	assert.NoError(t, err)
}
