package journalhost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/gitlabroles"
	"github.com/fullsend-ai/fullsend/internal/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func trustedEnv(t *testing.T) map[string]string {
	t.Helper()
	p := Profile{Forge: "gitlab", BaseURL: "https://gitlab.example.com", Owner: "group/control", Repo: "fullsend", Branch: "fullsend-journal", Path: "state/journal.json", Role: "journal", ExperimentalGitLab: true}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	return map[string]string{ProfileEnv: string(raw), forge.VarGitLabRoleRegistry: `{"roles":[{"name":"journal","credential":"own","capabilities":["write_repository"],"agents":["journal"]}]}`, gitlabroles.CustomSecretName("journal"): "journal-private-token"}
}
func getenv(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

// privateControlRepo registers the profile's repository with the fake as a
// private GitLab project, which the authorizer requires.
func privateControlRepo(fc *forge.FakeClient, p Profile) {
	fc.Repos = append(fc.Repos, forge.Repository{FullName: p.Owner + "/" + p.Repo, Private: true, Visibility: "private"})
}
func TestLoadStrictTrustedProfile(t *testing.T) {
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	require.Equal(t, journal.Location{Owner: "group/control", Repo: "fullsend", Branch: "fullsend-journal", Path: "state/journal.json"}, p.Location())
	for _, raw := range []string{"", strings.Repeat("x", 16385), "null", "[]", "{", `{"forge":`, env[ProfileEnv] + ` {}`, strings.Replace(env[ProfileEnv], `"forge":"gitlab"`, `"forge":"gitlab","forge":"github"`, 1), strings.Replace(env[ProfileEnv], `"forge":"gitlab"`, `"forge":"gitlab","token":"must-not-appear"`, 1), strings.Replace(env[ProfileEnv], `"forge":"gitlab"`, `"forge":1`, 1)} {
		env[ProfileEnv] = raw
		_, err = Load(getenv(env))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "must-not-appear")
	}
}
func TestLoadRejectsUnsafeScope(t *testing.T) {
	env := trustedEnv(t)
	base, err := Load(getenv(env))
	require.NoError(t, err)
	mutations := []func(*Profile){func(p *Profile) { p.Forge = "github" }, func(p *Profile) { p.BaseURL = "http://gitlab.example.com" }, func(p *Profile) { p.BaseURL = "https://user:secret@gitlab.example.com" }, func(p *Profile) { p.BaseURL = "https://gitlab.example.com?token=secret" }, func(p *Profile) { p.BaseURL = "https://gitlab.example.com/path" }, func(p *Profile) { p.Owner = "group/../other" }, func(p *Profile) { p.Repo = "another/repo" }, func(p *Profile) { p.Branch = "../main" }, func(p *Profile) { p.Path = "../journal.json" }, func(p *Profile) { p.Path = "/journal.json" }, func(p *Profile) { p.Path = "journal.txt" }, func(p *Profile) { p.Role = "" }, func(p *Profile) { p.Owner = "" }}
	for _, mutate := range mutations {
		p := base
		mutate(&p)
		data, err := json.Marshal(p)
		require.NoError(t, err)
		env[ProfileEnv] = string(data)
		_, err = Load(getenv(env))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "coder-secret")
		require.NotContains(t, err.Error(), "analyst-secret")
		require.NotContains(t, err.Error(), "ambient-secret")
	}
	t.Setenv(ProfileEnv, trustedEnv(t)[ProfileEnv])
	_, err = Load(nil)
	require.NoError(t, err)
}
func TestCredentialRequiresRegisteredCustomWriter(t *testing.T) {
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	token, err := p.Credential(getenv(env))
	require.NoError(t, err)
	require.Equal(t, "journal-private-token", token)
	env[forge.SecretGitLabCoderToken] = "coder-secret"
	env[forge.SecretGitLabAnalystToken] = "analyst-secret"
	env[forge.SecretForgeToken] = "ambient-secret"
	env["GITLAB_TOKEN"] = "ambient-secret"
	for _, role := range []string{"coder", "analyst", "poller", "unregistered"} {
		bad := p
		bad.Role = role
		_, err = bad.Credential(getenv(env))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "coder-secret")
		require.NotContains(t, err.Error(), "analyst-secret")
		require.NotContains(t, err.Error(), "ambient-secret")
	}
	env[forge.VarGitLabRoleRegistry] = `{"roles":[{"name":"journal","capabilities":["read_issues"]}]}`
	_, err = p.Credential(getenv(env))
	require.Error(t, err)
	env = trustedEnv(t)
	delete(env, gitlabroles.CustomSecretName("journal"))
	env["GITLAB_TOKEN"] = "ambient-secret"
	env[forge.SecretForgeToken] = "ambient-secret"
	_, err = p.Credential(getenv(env))
	require.Error(t, err)
}
func TestAuthorizerBindsCredentialScopeAndProtectedBranch(t *testing.T) {
	ctx := context.Background()
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	fc := forge.NewFakeClient()
	privateControlRepo(fc, p)
	fc.ProtectedBranches[p.Owner+"/"+p.Repo+"/"+p.Branch] = true
	fc.ProtectedBranchRules[p.Owner+"/"+p.Repo+"/"+p.Branch] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 0}}}
	authorize := p.Authorizer(writerClient{FakeClient: fc, id: 42}, getenv(env), "journal-private-token")
	for _, action := range []string{"initialize", "read", "write"} {
		require.NoError(t, authorize(ctx, p.Location(), action))
	}
	wrong := p.Location()
	wrong.Repo = "unapproved"
	require.Error(t, authorize(ctx, wrong, "write"))
	require.Error(t, authorize(ctx, p.Location(), "delete"))
	env[gitlabroles.CustomSecretName("journal")] = "rotated-token"
	require.ErrorIs(t, authorize(ctx, p.Location(), "write"), gitlabroles.ErrIdentityMismatch)
	env[gitlabroles.CustomSecretName("journal")] = "journal-private-token"
	fc.ProtectedBranches[p.Owner+"/"+p.Repo+"/"+p.Branch] = false
	delete(fc.ProtectedBranchRules, p.Owner+"/"+p.Repo+"/"+p.Branch)
	require.Error(t, authorize(ctx, p.Location(), "write"))
	fc.Errors["IsProtectedBranch"] = errors.New("server says journal-private-token")
	err = authorize(ctx, p.Location(), "write")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "journal-private-token")
	delete(env, gitlabroles.CustomSecretName("journal"))
	require.Error(t, authorize(ctx, p.Location(), "write"))
}
func TestOpenHasNoAmbientBackendFallback(t *testing.T) {
	env := trustedEnv(t)
	engine, backend, err := Open(getenv(env))
	require.NoError(t, err)
	require.NotNil(t, engine)
	require.NotNil(t, backend)
	delete(env, ProfileEnv)
	_, _, err = Open(getenv(env))
	require.Error(t, err)
	env = trustedEnv(t)
	delete(env, gitlabroles.CustomSecretName("journal"))
	env["GITLAB_TOKEN"] = "ambient"
	_, _, err = Open(getenv(env))
	require.Error(t, err)
}

func TestAuthorizerStopsWhenProtectedProfileChanges(t *testing.T) {
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	fc := forge.NewFakeClient()
	privateControlRepo(fc, p)
	fc.ProtectedBranches[p.Owner+"/"+p.Repo+"/"+p.Branch] = true
	fc.ProtectedBranchRules[p.Owner+"/"+p.Repo+"/"+p.Branch] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{AccessLevel: 0}}}
	authorize := p.Authorizer(writerClient{FakeClient: fc, id: 42}, getenv(env), "journal-private-token")
	require.NoError(t, authorize(context.Background(), p.Location(), "write"))
	delete(env, ProfileEnv)
	require.Error(t, authorize(context.Background(), p.Location(), "write"))
}

func TestJournalCredentialCannotReuseAssessmentRole(t *testing.T) {
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	delete(env, gitlabroles.CustomSecretName("journal"))
	env[forge.SecretGitLabAnalystToken] = "assessment-only-secret"
	env[forge.VarGitLabRoleRegistry] = `{"roles":[{"name":"journal","credential":"reuse","reuse":"analyst","capabilities":["write_repository"],"agents":["journal"]}]}`
	token, err := p.Credential(getenv(env))
	require.Error(t, err)
	require.Empty(t, token)
	require.NotContains(t, err.Error(), "assessment-only-secret")
}

func TestAuthorizerRequiresPrivateControlRepository(t *testing.T) {
	for _, tc := range []struct {
		name       string
		visibility string
		private    bool
		want       error
	}{
		{"private", "private", true, nil},
		{"internal", "internal", true, errPrivateRepository},
		{"public", "public", false, errPrivateRepository},
		{"visibility not reported", "", true, errVisibilityUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := trustedEnv(t)
			p, err := Load(getenv(env))
			require.NoError(t, err)
			fc := forge.NewFakeClient()
			fc.Repos = []forge.Repository{{FullName: p.Owner + "/" + p.Repo, Private: tc.private, Visibility: tc.visibility}}
			key := p.Owner + "/" + p.Repo + "/" + p.Branch
			fc.ProtectedBranches[key] = true
			fc.ProtectedBranchRules[key] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{}}, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}}
			authorize := p.Authorizer(writerClient{FakeClient: fc, id: 42}, getenv(env), "journal-private-token")
			for _, action := range []string{"initialize", "read", "write"} {
				err = authorize(context.Background(), p.Location(), action)
				if tc.want == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tc.want)
				}
			}
		})
	}
}

type nilRepoClient struct{ writerClient }

func (nilRepoClient) GetRepo(context.Context, string, string) (*forge.Repository, error) {
	return nil, nil
}

func TestAuthorizerRechecksRepositoryVisibility(t *testing.T) {
	ctx := context.Background()
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	fc := forge.NewFakeClient()
	privateControlRepo(fc, p)
	key := p.Owner + "/" + p.Repo + "/" + p.Branch
	fc.ProtectedBranches[key] = true
	fc.ProtectedBranchRules[key] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{}}, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}}
	client := writerClient{FakeClient: fc, id: 42}
	authorize := p.Authorizer(client, getenv(env), "journal-private-token")
	require.NoError(t, authorize(ctx, p.Location(), "write"))
	// A project opened up after the first access is refused on the next one.
	require.NoError(t, fc.UpdateRepoVisibility(ctx, p.Owner, p.Repo, false))
	require.ErrorIs(t, authorize(ctx, p.Location(), "write"), errPrivateRepository)
	fc.Repos[0].Visibility = "internal"
	require.ErrorIs(t, authorize(ctx, p.Location(), "write"), errPrivateRepository)
	// An unreadable or failing lookup never counts as private.
	fc.Repos = nil
	require.ErrorIs(t, authorize(ctx, p.Location(), "read"), errVisibilityUnverified)
	fc.Errors["GetRepo"] = errors.New("server says journal-private-token")
	err = authorize(ctx, p.Location(), "read")
	require.ErrorIs(t, err, errVisibilityUnverified)
	require.NotContains(t, err.Error(), "journal-private-token")
	require.ErrorIs(t, p.verifyPrivateRepository(ctx, nilRepoClient{client}), errVisibilityUnverified)
}

type writerClient struct {
	*forge.FakeClient
	id          int
	identityErr error
}

func (c writerClient) GetAuthenticatedUserID(context.Context) (int, error) {
	return c.id, c.identityErr
}

func TestAuthorizerRequiresWriterOnlyEffectiveGrants(t *testing.T) {
	for _, tc := range []struct {
		name        string
		push, merge []forge.ProtectedBranchAccess
		pattern     string
		denied      bool
	}{
		{"writer", []forge.ProtectedBranchAccess{{UserID: 42}}, []forge.ProtectedBranchAccess{{UserID: 42}}, "fullsend-*", false},
		{"developer push", []forge.ProtectedBranchAccess{{AccessLevel: 30}}, []forge.ProtectedBranchAccess{{}}, "*", true},
		{"maintainer merge", []forge.ProtectedBranchAccess{{UserID: 42}}, []forge.ProtectedBranchAccess{{AccessLevel: 40}}, "*", true},
		{"other user", []forge.ProtectedBranchAccess{{UserID: 43}}, []forge.ProtectedBranchAccess{{}}, "*", true},
		{"group", []forge.ProtectedBranchAccess{{GroupID: 3}}, []forge.ProtectedBranchAccess{{}}, "*", true},
		{"key", []forge.ProtectedBranchAccess{{DeployKeyID: 3, AccessLevel: 40}}, []forge.ProtectedBranchAccess{{}}, "*", true},
		{"missing push", nil, []forge.ProtectedBranchAccess{{}}, "*", true},
		{"missing merge", []forge.ProtectedBranchAccess{{UserID: 42}}, nil, "*", true},
		{"literal question mark", []forge.ProtectedBranchAccess{{UserID: 42}}, []forge.ProtectedBranchAccess{{}}, "fullsend-?", false},
		{"unrelated brackets", nil, nil, "release/[1.0]", false},
		{"unrelated space", nil, nil, "release candidate", false},
		{"unrelated broad rule", []forge.ProtectedBranchAccess{{AccessLevel: 30}}, []forge.ProtectedBranchAccess{{AccessLevel: 30}}, "other*", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := trustedEnv(t)
			p, err := Load(getenv(env))
			require.NoError(t, err)
			fc := forge.NewFakeClient()
			privateControlRepo(fc, p)
			key := p.Owner + "/" + p.Repo + "/"
			fc.ProtectedBranches[key+p.Branch] = true
			fc.ProtectedBranchRules[key+p.Branch] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{}}}
			fc.ProtectedBranchRules[key+tc.pattern] = &forge.ProtectedBranchRule{Name: tc.pattern, PushAccessLevels: tc.push, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: tc.merge}
			err = p.Authorizer(writerClient{FakeClient: fc, id: 42}, getenv(env), "journal-private-token")(context.Background(), p.Location(), "write")
			if tc.denied {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWriterIsolationFailsClosed(t *testing.T) {
	env := trustedEnv(t)
	p, err := Load(getenv(env))
	require.NoError(t, err)
	fc := forge.NewFakeClient()
	require.Error(t, p.verifyWriterIsolation(context.Background(), fc))
	require.Error(t, p.verifyWriterIsolation(context.Background(), writerClient{FakeClient: fc, id: 0}))
	require.Error(t, p.verifyWriterIsolation(context.Background(), writerClient{FakeClient: fc, id: 42, identityErr: errors.New("denied")}))
	client := writerClient{FakeClient: fc, id: 42}
	require.Error(t, p.verifyWriterIsolation(context.Background(), client))
	fc.Errors["ListProtectedBranches"] = errors.New("denied")
	require.Error(t, p.verifyWriterIsolation(context.Background(), client))
	delete(fc.Errors, "ListProtectedBranches")
	key := p.Owner + "/" + p.Repo + "/"
	for _, grants := range [][]forge.ProtectedBranchAccess{{{}}, {{UserID: -1}}, {{AccessLevel: -1}}} {
		fc.ProtectedBranchRules[key+p.Branch] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: grants, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{}}}
		require.Error(t, p.verifyWriterIsolation(context.Background(), client))
	}
	fc.ProtectedBranchRules[key+p.Branch] = &forge.ProtectedBranchRule{Name: "", PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}}
	require.Error(t, p.verifyWriterIsolation(context.Background(), client))
}

func TestOpenRequiresExperimentalOptIn(t *testing.T) {
	for _, suffix := range []string{"", `,"experimental_gitlab":false`} {
		env := trustedEnv(t)
		raw := strings.Replace(env[ProfileEnv], `,"experimental_gitlab":true`, "", 1)
		env[ProfileEnv] = strings.TrimSuffix(raw, "}") + suffix + "}"
		engine, backend, err := Open(getenv(env))
		require.ErrorContains(t, err, "experimental_gitlab")
		require.Nil(t, engine)
		require.Nil(t, backend)
	}
}

func TestWriterIsolationRequiresExplicitUnprotectGrants(t *testing.T) {
	for _, tc := range []struct {
		name   string
		grants []forge.ProtectedBranchAccess
	}{
		{"missing", nil},
		{"empty", []forge.ProtectedBranchAccess{}},
		{"maintainer", []forge.ProtectedBranchAccess{{AccessLevel: 40}}},
		{"other user", []forge.ProtectedBranchAccess{{UserID: 43}}},
		{"group", []forge.ProtectedBranchAccess{{GroupID: 3}}},
		{"custom role", []forge.ProtectedBranchAccess{{MemberRoleID: 3}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Load(getenv(trustedEnv(t)))
			require.NoError(t, err)
			fc := forge.NewFakeClient()
			key := p.Owner + "/" + p.Repo + "/"
			writer := []forge.ProtectedBranchAccess{{UserID: 42}}
			fc.ProtectedBranchRules[key+p.Branch] = &forge.ProtectedBranchRule{
				PushAccessLevels: writer, MergeAccessLevels: writer, UnprotectAccessLevels: writer,
			}
			fc.ProtectedBranchRules[key+"fullsend-*"] = &forge.ProtectedBranchRule{
				PushAccessLevels: writer, MergeAccessLevels: writer, UnprotectAccessLevels: tc.grants,
			}
			require.Error(t, p.verifyWriterIsolation(context.Background(), writerClient{FakeClient: fc, id: 42}))
		})
	}
}

func TestCredentialRejectsOtherRoleTokenValues(t *testing.T) {
	for _, key := range []string{forge.SecretGitLabAnalystToken, forge.SecretGitLabCoderToken, forge.SecretGitLabPollerToken, gitlabroles.CustomSecretName("scanner")} {
		t.Run(key, func(t *testing.T) {
			env := trustedEnv(t)
			env[forge.VarGitLabRoleRegistry] = `{"roles":[{"name":"journal","credential":"own","capabilities":["write_repository"],"agents":["journal"]},{"name":"scanner","credential":"own","capabilities":["read_issues"]}]}`
			env[key] = " journal-private-token "
			p, err := Load(getenv(env))
			require.NoError(t, err)
			token, err := p.Credential(getenv(env))
			require.Error(t, err)
			require.Empty(t, token)
			require.NotContains(t, err.Error(), "journal-private-token")
		})
	}
}

func TestAuthorizerRejectsOtherRoleUserIdentities(t *testing.T) {
	for _, tc := range []struct {
		name      string
		user      int
		lookupErr error
		denied    bool
	}{
		{"different user", 43, nil, false},
		{"same user different PAT", 42, nil, true},
		{"unverifiable user", 0, errors.New("other-token-secret"), true},
		{"invalid user", 0, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := trustedEnv(t)
			env[forge.SecretGitLabAnalystToken] = "other-token-secret"
			p, err := Load(getenv(env))
			require.NoError(t, err)
			fc := forge.NewFakeClient()
			privateControlRepo(fc, p)
			key := p.Owner + "/" + p.Repo + "/" + p.Branch
			fc.ProtectedBranches[key] = true
			fc.ProtectedBranchRules[key] = &forge.ProtectedBranchRule{Name: p.Branch, PushAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}, MergeAccessLevels: []forge.ProtectedBranchAccess{{}}, UnprotectAccessLevels: []forge.ProtectedBranchAccess{{UserID: 42}}}
			calls := 0
			authorize := p.authorizer(writerClient{FakeClient: fc, id: 42}, getenv(env), "journal-private-token", func(_ context.Context, token string) (int, error) {
				calls++
				require.Equal(t, "other-token-secret", token)
				return tc.user, tc.lookupErr
			})
			err = authorize(context.Background(), p.Location(), "write")
			require.Equal(t, 1, calls)
			if tc.denied {
				require.ErrorIs(t, err, errWriterIdentity)
				require.NotContains(t, OperatorError(err).Error(), "other-token-secret")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRoleUserIDUsesRoleCredentialAndHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v4/user", r.URL.Path)
		assert.Equal(t, "other-role-token", r.Header.Get("PRIVATE-TOKEN"))
		_, err := w.Write([]byte(`{"id":43}`))
		assert.NoError(t, err)
	}))
	defer server.Close()
	p := Profile{BaseURL: server.URL}
	user, err := p.roleUserID(context.Background(), "other-role-token")
	require.NoError(t, err)
	require.Equal(t, 43, user)
	_, err = p.roleUserID(context.Background(), "")
	require.Error(t, err)
}

func TestOtherRoleIdentityVerificationFailsClosed(t *testing.T) {
	p, err := Load(getenv(trustedEnv(t)))
	require.NoError(t, err)
	fc := forge.NewFakeClient()
	for _, client := range []forge.Client{fc, writerClient{FakeClient: fc, id: 0}, writerClient{FakeClient: fc, id: 42, identityErr: errors.New("identity unavailable")}} {
		require.ErrorIs(t, p.verifyOtherRoleIdentities(context.Background(), client, getenv(trustedEnv(t)), nil), errWriterIdentity)
	}
	env := trustedEnv(t)
	env[forge.VarGitLabRoleRegistry] = "invalid"
	require.ErrorIs(t, p.verifyOtherRoleIdentities(context.Background(), writerClient{FakeClient: fc, id: 42}, getenv(env), nil), errWriterIdentity)
}
