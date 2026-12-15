package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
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
			role:  jira.DevelopersRoleName,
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

// stubUserSearch serves a single active match for svc@example.com. The
// returned flag reports that the handler ran; assert it after the
// action (go-code.md § httptest handler-invocation assertions).
func stubUserSearch(t *testing.T, mux *http.ServeMux) *bool {
	t.Helper()
	called := false
	mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
		called = true
		writePlainJSON(t, w, `[{"accountId":"5b10a2a3","active":true,"emailAddress":"svc@example.com"}]`)
	})
	return &called
}

// stubDevelopersRole serves the project's role list with a Developers
// role of id 10001. The returned flag reports that the handler ran;
// assert it after the action.
func stubDevelopersRole(t *testing.T, mux *http.ServeMux) *bool {
	t.Helper()
	called := false
	mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
		called = true
		writePlainJSON(t, w, `{"Developers":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10001"}`)
	})
	return &called
}

// stubRoleDetail serves one project-role endpoint as stateful: GET
// returns the direct members (plus a group actor), POST adds accounts,
// DELETE removes one. It returns the member slice so tests can assert
// the end state, and a flag reporting that the handler ran; assert both
// after the action.
func stubRoleDetail(t *testing.T, mux *http.ServeMux, roleID string, members ...string) (*[]string, *bool) {
	t.Helper()
	state := append([]string(nil), members...)
	called := false
	mux.HandleFunc("/rest/api/3/project/PROJ/role/"+roleID, func(w http.ResponseWriter, r *http.Request) {
		called = true
		switch r.Method {
		case http.MethodGet:
			actors := `{"id":2,"type":"atlassian-group-role-actor","actorGroup":{"groupId":"g1","name":"devs"}}`
			for i, m := range state {
				actors += ","
				actors += fmt.Sprintf(`{"id":%d,"type":"atlassian-user-role-actor","actorUser":{"accountId":%q}}`, i+10, m)
			}
			writePlainJSON(t, w, `{"name":"Developers","actors":[`+actors+`]}`)
		case http.MethodPost:
			var body struct {
				User []string `json:"user"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			state = append(state, body.User...)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			removed := r.URL.Query().Get("user")
			state = slices.DeleteFunc(state, func(s string) bool { return s == removed })
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	})
	return &state, &called
}

func TestJiraServiceAccountAdd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("adds the account to the Developers role", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state)
		assert.Contains(t, env.out.String(), "Added svc@example.com (5b10a2a3) to the Developers role of project PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("--account-id names the account without a user search", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.email = ""
		env.cfg.accountID = "5b10a2a3"
		// The user-search stub is registered but must never run: the
		// account is named by ID, so no resolution happens.
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state)
		assert.Contains(t, env.out.String(), "Added 5b10a2a3 to the Developers role of project PROJ")
		assert.False(t, *userSearchCalled, "an account named by ID is taken as given; no user search may happen")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("--account-id dry run previews the add", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.email = ""
		env.cfg.accountID = "5b10a2a3"
		env.cfg.dryRun = true
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Empty(t, *state, "a dry run adds nothing")
		assert.Contains(t, env.out.String(), "Dry run: would add 5b10a2a3 to the Developers role of project PROJ")
		assert.False(t, *userSearchCalled, "an account named by ID is taken as given; no user search may happen")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("an existing member is reported, not re-added", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001", "5b10a2a3")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state, "no duplicate add: Jira answers 400 for it")
		assert.Contains(t, env.out.String(), "svc@example.com (5b10a2a3) is already a member of the Developers role of project PROJ")
		assert.NotContains(t, env.out.String(), "Added svc@example.com")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("a dry run of an existing member previews no change", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		_, roleDetailCalled := stubRoleDetail(t, env.mux, "10001", "5b10a2a3")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), "is already a member of the Developers role")
		assert.NotContains(t, env.out.String(), "Dry run: would add", "an existing member must not preview a change")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("dry run looks up the role and membership but makes no mutating requests", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		// The email, role, and membership lookups are read-only and
		// happen; the stub is stateful, so a mutation attempt would
		// show in the asserted end state.
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Empty(t, *state, "a dry run adds nothing")
		assert.Contains(t, env.out.String(), "Dry run: would add svc@example.com (5b10a2a3) to the Developers role of project PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("dry run fails when the project has no matching role", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		userSearchCalled := stubUserSearch(t, env.mux)
		called := false
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writePlainJSON(t, w, `{"Administrator":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10003","Viewer":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10005"}`)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err, "a dry run must fail on a project the live command would reject")
		assert.Contains(t, err.Error(), `no "Developers" role`)
		assert.Contains(t, err.Error(), "its roles are: Administrator, Viewer")
		assert.NotContains(t, env.out.String(), "Dry run: would add", "no preview when the role is missing")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("custom --role targets that role", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.role = "Member"
		userSearchCalled := stubUserSearch(t, env.mux)
		called := false
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writePlainJSON(t, w, `{"Administrator":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10003","Member":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10004"}`)
		})
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10004")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state)
		assert.Contains(t, env.out.String(), "Added svc@example.com (5b10a2a3) to the Member role of project PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, called, "handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("the default role matches case-insensitively", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		called := false
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writePlainJSON(t, w, `{"developers":"https://example.atlassian.net/rest/api/3/project/PROJ/role/10001"}`)
		})
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001")
		require.NoError(t, runJiraServiceAccountAdd(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state)
		assert.Contains(t, env.out.String(), "Added svc@example.com (5b10a2a3) to the Developers role of project PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, called, "handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("email lookup failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		called := false
		env.mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writePlainJSON(t, w, `[]`)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolving --email")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("role lookup failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		called := false
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusForbidden)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list project roles for PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("actor add failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		called := false
		// The membership GET succeeds (not a member); the add is
		// refused.
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			called = true
			if r.Method == http.MethodGet {
				writePlainJSON(t, w, `{"name":"Developers","actors":[]}`)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		})
		err := runJiraServiceAccountAdd(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "add actors to project role 10001 on PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, called, "handler was not called — URL path mismatch")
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
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001", "5b10a2a3")
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Empty(t, *state, "the account is removed from the role")
		assert.Contains(t, env.out.String(), "Removed svc@example.com (5b10a2a3) from the Developers role of project PROJ")
		assert.Contains(t, env.out.String(), "membership in other projects is unchanged")
		// The stubbed role is also granted to the group "devs": a
		// removed direct membership must not read as access revoked.
		assert.Contains(t, env.out.String(), "The role is also granted to groups (devs)")
		assert.Contains(t, env.out.String(), "must be removed in Jira")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("dry run names the groups that also grant the role", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		stubUserSearch(t, env.mux)
		stubDevelopersRole(t, env.mux)
		state, _ := stubRoleDetail(t, env.mux, "10001", "5b10a2a3")
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state, "a dry run removes nothing")
		assert.Contains(t, env.out.String(), "Dry run: would remove svc@example.com (5b10a2a3)")
		assert.Contains(t, env.out.String(), "The role is also granted to groups (devs)")
	})

	t.Run("--account-id names the account without a user search", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.email = ""
		env.cfg.accountID = "5b10a2a3"
		// The user-search stub is registered but must never run: the
		// account is named by ID, so no resolution happens.
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001", "5b10a2a3")
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Empty(t, *state, "the account is removed from the role")
		assert.Contains(t, env.out.String(), "Removed 5b10a2a3 from the Developers role of project PROJ")
		assert.Contains(t, env.out.String(), "membership in other projects is unchanged")
		assert.False(t, *userSearchCalled, "an account named by ID is taken as given; no user search may happen")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("a non-direct member is reported with the role's groups, not removed", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		// The role endpoint fails any mutation, so the no-op contract
		// is pinned at the wire: a non-member removal must not even
		// attempt the DELETE, which Jira can answer 400 or 404 for.
		// The account holds no direct actor, but the role has a group,
		// so the report must not read as access revoked: it names the
		// group and says the account may still hold the role through
		// it.
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writePlainJSON(t, w, `{"name":"Developers","actors":[{"id":2,"type":"atlassian-group-role-actor","actorGroup":{"groupId":"g1","name":"devs"}},{"id":10,"type":"atlassian-user-role-actor","actorUser":{"accountId":"someone-else"}}]}`)
			default:
				t.Errorf("no mutation expected for a non-member, got %s %s", r.Method, r.URL)
			}
		})
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), "svc@example.com (5b10a2a3) is not a direct member of the Developers role of project PROJ")
		assert.Contains(t, env.out.String(), "groups (devs)")
		assert.Contains(t, env.out.String(), "may still hold the role through one of them")
		assert.Contains(t, env.out.String(), "Group-granted membership must be removed in Jira.")
		assert.NotContains(t, env.out.String(), "there is nothing to remove", "with group actors present, the plain message would read as access revoked")
		assert.NotContains(t, env.out.String(), "Removed svc@example.com")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
	})

	t.Run("a non-member with no group actors is nothing to remove", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		// No group actors: the direct check is the whole story, so the
		// plain nothing-to-remove message is truthful.
		roleDetailCalled := false
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				roleDetailCalled = true
				writePlainJSON(t, w, `{"name":"Developers","actors":[{"id":10,"type":"atlassian-user-role-actor","actorUser":{"accountId":"someone-else"}}]}`)
			default:
				t.Errorf("no mutation expected for a non-member, got %s %s", r.Method, r.URL)
			}
		})
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), "svc@example.com (5b10a2a3) is not a member of the Developers role of project PROJ; there is nothing to remove.")
		assert.NotContains(t, env.out.String(), "may still hold", "with no group actors, the hedge would be false")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("actor removal failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		// The membership GET succeeds (a member); the removal is
		// refused.
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role/10001", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				writePlainJSON(t, w, `{"name":"Developers","actors":[{"id":10,"type":"atlassian-user-role-actor","actorUser":{"accountId":"5b10a2a3"}}]}`)
			case http.MethodDelete:
				w.WriteHeader(http.StatusForbidden)
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL)
			}
		})
		err := runJiraServiceAccountRemove(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "remove actor 5b10a2a3 from project role 10001 on PROJ")
		assert.NotContains(t, env.out.String(), "Removed svc@example.com")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
	})

	t.Run("a dry run of a non-member previews no change", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		// stubRoleDetail always serves a group actor, so the dry run
		// previews the group-aware report, not a change.
		_, roleDetailCalled := stubRoleDetail(t, env.mux, "10001")
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Contains(t, env.out.String(), "is not a direct member of the Developers role")
		assert.NotContains(t, env.out.String(), "Dry run: would remove", "a non-member must not preview a change")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("dry run looks up the role and membership but makes no mutating requests", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		// The email, role, and membership lookups are read-only and
		// happen; the stub is stateful, so a mutation attempt would
		// show in the asserted end state.
		userSearchCalled := stubUserSearch(t, env.mux)
		developersRoleCalled := stubDevelopersRole(t, env.mux)
		state, roleDetailCalled := stubRoleDetail(t, env.mux, "10001", "5b10a2a3")
		require.NoError(t, runJiraServiceAccountRemove(ctx, &env.cfg))
		assert.Equal(t, []string{"5b10a2a3"}, *state, "a dry run removes nothing")
		assert.Contains(t, env.out.String(), "Dry run: would remove svc@example.com (5b10a2a3) from the Developers role of project PROJ")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, *developersRoleCalled, "role list handler was not called — URL path mismatch")
		assert.True(t, *roleDetailCalled, "role detail handler was not called — URL path mismatch")
	})

	t.Run("dry run fails when the role lookup fails", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		env.cfg.dryRun = true
		userSearchCalled := stubUserSearch(t, env.mux)
		called := false
		env.mux.HandleFunc("/rest/api/3/project/PROJ/role", func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusForbidden)
		})
		err := runJiraServiceAccountRemove(ctx, &env.cfg)
		require.Error(t, err, "a dry run must fail on a project the live command would reject")
		assert.NotContains(t, env.out.String(), "Dry run: would remove", "no preview when the role cannot be read")
		assert.True(t, *userSearchCalled, "user search handler was not called — URL path mismatch")
		assert.True(t, called, "handler was not called — URL path mismatch")
	})

	t.Run("email lookup failure", func(t *testing.T) {
		t.Parallel()
		env := newSvcEnv(t)
		called := false
		env.mux.HandleFunc("/rest/api/3/user/search", func(w http.ResponseWriter, r *http.Request) {
			called = true
			writePlainJSON(t, w, `[]`)
		})
		err := runJiraServiceAccountRemove(ctx, &env.cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "resolving --email")
		assert.True(t, called, "handler was not called — URL path mismatch")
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
		for _, flag := range []string{"email", "account-id", "role", "dry-run"} {
			assert.NotNil(t, subCmd.Flags().Lookup(flag), "%s must have --%s", sub, flag)
		}
		// --jira-url is the group's persistent flag, declared once (its
		// declaration is asserted in TestJiraGrantCommandWiring).
		assert.NotNil(t, subCmd.InheritedFlags().Lookup("jira-url"), "%s must inherit --jira-url", sub)
		assert.Equal(t, jira.DevelopersRoleName, subCmd.Flags().Lookup("role").DefValue, "--role must default to Developers")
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

	t.Run("add requires one of --email or --account-id", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "PROJ", "--jira-url", "https://acme.atlassian.net")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least one of the flags in the group [email account-id] is required")
	})

	t.Run("add rejects --email with --account-id", func(t *testing.T) {
		t.Parallel()
		err := run(t, "add", "PROJ", "--jira-url", "https://acme.atlassian.net", "--email", "svc@example.com", "--account-id", "5b10a2a3")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "if any flags in the group [email account-id] are set none of the others can be")
	})

	t.Run("remove requires one of --email or --account-id", func(t *testing.T) {
		t.Parallel()
		err := run(t, "remove", "PROJ", "--jira-url", "https://acme.atlassian.net")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at least one of the flags in the group [email account-id] is required")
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
