package mintcore

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	installerTestSHA      = "0123456789abcdef0123456789abcdef01234567"
	installerPlanRef      = "fullsend-ai/fullsend/.github/workflows/reusable-repos-plan.yml@" + installerTestSHA
	installerDriftRef     = "fullsend-ai/fullsend/.github/workflows/reusable-repos-drift.yml@" + installerTestSHA
	installerApplyRef     = "fullsend-ai/fullsend/.github/workflows/reusable-repos-apply.yml@" + installerTestSHA
	installerTestRoleApps = `{"installer":"900","coder":"200"}`
)

func installerClaims(ref, event string) *Claims {
	return &Claims{
		Repository:      "test-org/test-repo",
		RepositoryOwner: "test-org",
		JobWorkflowRef:  ref,
		JobWorkflowSHA:  installerTestSHA,
		EventName:       event,
		Ref:             "refs/heads/main",
	}
}

func TestAuthorizeInstallerRequest(t *testing.T) {
	hosts := map[string]bool{"acme/fullsend-fork": true}
	own := []string{"test-repo"}

	tests := []struct {
		name    string
		claims  *Claims
		level   string
		foreign bool
		repos   []string
		wantErr string
	}{
		{name: "read from preview on a pull request", claims: installerClaims(installerPlanRef, "pull_request"), level: LevelRead, repos: own},
		{name: "read from drift on the schedule", claims: installerClaims(installerDriftRef, "schedule"), level: LevelRead, repos: own},
		{name: "read from a branch revision", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-plan.yml@refs/heads/main", "pull_request"), level: LevelRead, repos: own},
		{name: "read from a trusted workflow host", claims: installerClaims("Acme/Fullsend-Fork/.github/workflows/reusable-repos-drift.yml@"+installerTestSHA, "schedule"), level: LevelRead, repos: own},
		{name: "repo name compares case-insensitively", claims: installerClaims(installerPlanRef, "pull_request"), level: LevelRead, repos: []string{"Test-Repo"}},
		{name: "write from apply on a push", claims: installerClaims(installerApplyRef, "push"), level: LevelWrite, repos: own},

		{name: "pull_request_target event", claims: installerClaims(installerPlanRef, "pull_request_target"), level: LevelRead, repos: own, wantErr: "requires the pull_request event"},
		{name: "preview on the schedule", claims: installerClaims(installerPlanRef, "schedule"), level: LevelRead, repos: own, wantErr: "requires the pull_request event"},
		{name: "drift on a pull request", claims: installerClaims(installerDriftRef, "pull_request"), level: LevelRead, repos: own, wantErr: "requires the schedule event"},
		{name: "drift on workflow_dispatch", claims: installerClaims(installerDriftRef, "workflow_dispatch"), level: LevelRead, repos: own, wantErr: "requires the schedule event"},
		{name: "missing event", claims: installerClaims(installerDriftRef, ""), level: LevelRead, repos: own, wantErr: "requires the schedule event"},
		{name: "read from apply", claims: installerClaims(installerApplyRef, "push"), level: LevelRead, repos: own, wantErr: "may not request installer/read"},
		{name: "read from an agent workflow", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@"+installerTestSHA, "pull_request"), level: LevelRead, repos: own, wantErr: "may not request installer/read"},
		{name: "workflow path is case-sensitive", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/Reusable-Repos-Plan.yml@"+installerTestSHA, "pull_request"), level: LevelRead, repos: own, wantErr: "may not request installer/read"},
		{name: "workflow outside .github/workflows", claims: installerClaims("fullsend-ai/fullsend/reusable-repos-plan.yml@"+installerTestSHA, "pull_request"), level: LevelRead, repos: own, wantErr: "may not request installer/read"},
		{name: "untrusted workflow host", claims: installerClaims("test-org/test-repo/.github/workflows/reusable-repos-plan.yml@"+installerTestSHA, "pull_request"), level: LevelRead, repos: own, wantErr: "trusted workflow host"},
		{name: "malformed workflow ref", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-plan.yml", "pull_request"), level: LevelRead, repos: own, wantErr: "trusted workflow host"},
		{name: "workflow ref without a path", claims: installerClaims("fullsend-ai/fullsend@"+installerTestSHA, "pull_request"), level: LevelRead, repos: own, wantErr: "trusted workflow host"},
		{name: "unknown level", claims: installerClaims(installerPlanRef, "pull_request"), level: "admin", repos: own, wantErr: "no workflow policy"},

		{name: "another repository", claims: installerClaims(installerPlanRef, "pull_request"), level: LevelRead, repos: []string{"other-repo"}, wantErr: "limited to the calling repository"},
		{name: "own and another repository", claims: installerClaims(installerApplyRef, "push"), level: LevelWrite, repos: []string{"test-repo", "other-repo"}, wantErr: "limited to the calling repository"},
		{name: "installation-wide", claims: installerClaims(installerDriftRef, "schedule"), level: LevelRead, repos: nil, wantErr: "limited to the calling repository"},
		{name: "another org", claims: installerClaims(installerApplyRef, "push"), level: LevelWrite, foreign: true, repos: own, wantErr: "target_org must be the caller's org"},

		{name: "write from preview", claims: installerClaims(installerPlanRef, "pull_request"), level: LevelWrite, repos: own, wantErr: "may not request installer/write"},
		{name: "write from drift", claims: installerClaims(installerDriftRef, "schedule"), level: LevelWrite, repos: own, wantErr: "may not request installer/write"},
		{name: "write from apply on a pull request", claims: installerClaims(installerApplyRef, "pull_request"), level: LevelWrite, repos: own, wantErr: "requires the push event"},
		{name: "write from apply on workflow_dispatch", claims: installerClaims(installerApplyRef, "workflow_dispatch"), level: LevelWrite, repos: own, wantErr: "requires the push event"},
		{name: "write from a branch revision", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-apply.yml@refs/heads/main", "push"), level: LevelWrite, repos: own, wantErr: "immutable commit"},
		{name: "write from a tag revision", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-apply.yml@v1.2.3", "push"), level: LevelWrite, repos: own, wantErr: "immutable commit"},
		{name: "write from a short SHA", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-apply.yml@0123456", "push"), level: LevelWrite, repos: own, wantErr: "immutable commit"},
		{name: "write from a non-hex SHA", claims: installerClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-apply.yml@"+strings.Repeat("g", 40), "push"), level: LevelWrite, repos: own, wantErr: "immutable commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := authorizeInstallerRequest(tt.claims, tt.level, tt.foreign, tt.repos, hosts)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestAuthorizeInstallerRequest_WriteRevisionMustMatchJobWorkflowSHA(t *testing.T) {
	c := installerClaims(installerApplyRef, "push")
	c.JobWorkflowSHA = "fedcba9876543210fedcba9876543210fedcba98"
	err := authorizeInstallerRequest(c, LevelWrite, false, []string{"test-repo"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "immutable commit")

	c.JobWorkflowSHA = ""
	err = authorizeInstallerRequest(c, LevelWrite, false, []string{"test-repo"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "immutable commit")

	c.JobWorkflowSHA = strings.ToUpper(installerTestSHA)
	assert.NoError(t, authorizeInstallerRequest(c, LevelWrite, false, []string{"test-repo"}, nil))
}

func TestInstallerRolePermissions(t *testing.T) {
	read, err := RolePermissionsForLevel(RoleInstaller, LevelRead)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"contents": "read", "pull_requests": "read", "actions_variables": "read", "secrets": "read", "metadata": "read",
	}, read)

	write, err := RolePermissionsForLevel(RoleInstaller, LevelWrite)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"contents": "write", "pull_requests": "write", "workflows": "write", "actions_variables": "write", "secrets": "write", "metadata": "read",
	}, write)

	// A custom role cannot replace the installer policy.
	t.Cleanup(func() { _ = RegisterCustomRolePermissions(nil) })
	err = RegisterCustomRolePermissions(map[string]map[string]string{RoleInstaller: {"secrets": "write"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "collides with built-in role")
}

// installerGitHub is a fake GitHub API for installer requests. It records
// every call and every access-token request body.
type installerGitHub struct {
	t *testing.T

	mu            sync.Mutex
	covered       bool
	defaultBranch string
	repoStatus    int
	// prHeadRepo is the head repository the fake pull request reports; ""
	// reports a null head repository (a deleted fork).
	prHeadRepo    string
	prStatus      int
	calls         []string
	tokenRequests []map[string]any
}

func newInstallerGitHub(t *testing.T) (*installerGitHub, *httptest.Server) {
	g := &installerGitHub{
		t: t, covered: true, defaultBranch: "main", repoStatus: http.StatusOK,
		prHeadRepo: "test-org/test-repo", prStatus: http.StatusOK,
	}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, srv
}

func (g *installerGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, r.Method+" "+r.URL.Path)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/test-org/test-repo/installation":
		if !g.covered {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(installationResponse{
			ID: 77, Account: struct {
				Login string `json:"login"`
			}{Login: "test-org"},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/77/access_tokens":
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		g.tokenRequests = append(g.tokenRequests, body)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(installationTokenResponse{
			Token:     "ghs_installer",
			ExpiresAt: "2026-12-28T12:00:00Z",
		})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/test-org/test-repo":
		if r.Header.Get("Authorization") != "Bearer ghs_installer" {
			g.t.Errorf("repository read used %q, want the metadata token", r.Header.Get("Authorization"))
		}
		w.WriteHeader(g.repoStatus)
		json.NewEncoder(w).Encode(map[string]string{"default_branch": g.defaultBranch})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/test-org/test-repo/pulls/7":
		if r.Header.Get("Authorization") != "Bearer ghs_installer" {
			g.t.Errorf("pull request read used %q, want the internal token", r.Header.Get("Authorization"))
		}
		w.WriteHeader(g.prStatus)
		head := map[string]any{"repo": nil}
		if g.prHeadRepo != "" {
			head["repo"] = map[string]string{"full_name": g.prHeadRepo}
		}
		json.NewEncoder(w).Encode(map[string]any{"head": head})
	default:
		g.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *installerGitHub) snapshot() ([]string, []map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...), append([]map[string]any(nil), g.tokenRequests...)
}

func newInstallerHandlerEnv(t *testing.T) (*testOIDCEnv, *installerGitHub) {
	t.Helper()
	t.Setenv("ROLE_APP_IDS", installerTestRoleApps)
	pemData, err := generateTestRSAKey()
	require.NoError(t, err)
	env := newTestOIDCEnv(t, &fakePEMAccessor{pems: map[string][]byte{"installer": pemData, "coder": pemData}})
	g, srv := newInstallerGitHub(t)
	env.handler.githubBaseURL = srv.URL
	return env, g
}

func installerTokenClaims(ref, event string) map[string]any {
	gitRef := "refs/heads/main"
	if event == "pull_request" {
		gitRef = "refs/pull/7/merge"
	}
	return map[string]any{
		"job_workflow_ref": ref,
		"job_workflow_sha": installerTestSHA,
		"event_name":       event,
		"ref":              gitRef,
	}
}

func postInstallerRequest(t *testing.T, env *testOIDCEnv, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/token", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	env.handler.ServeHTTP(rec, req)
	return rec
}

func TestHandler_InstallerRead_AllowedPaths(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ref           string
		event         string
		tokenRequests int
	}{
		{name: "preview on a same-repository pull request", ref: installerPlanRef, event: "pull_request", tokenRequests: 2},
		{name: "drift on the daily schedule", ref: installerDriftRef, event: "schedule", tokenRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, g := newInstallerHandlerEnv(t)
			token := env.signToken(t, installerTokenClaims(tc.ref, tc.event))

			rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"read","repos":["test-repo"]}`)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var resp mintResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
			assert.Equal(t, "ghs_installer", resp.Token)

			_, reqs := g.snapshot()
			// A preview first creates an internal pull_requests:read token
			// to verify the head repository; the issued token is last.
			require.Len(t, reqs, tc.tokenRequests)
			issued := reqs[len(reqs)-1]
			assert.Equal(t, []any{"test-repo"}, issued["repositories"])
			assert.Equal(t, map[string]any{
				"contents": "read", "pull_requests": "read", "actions_variables": "read", "secrets": "read", "metadata": "read",
			}, issued["permissions"])
		})
	}
}

// TestHandler_InstallerRead_PreviewHeadRepository covers a pull_request run
// whose pull request head is outside the calling repository. GitHub can
// issue an OIDC token to such a fork run (repositories may grant write
// permissions to fork workflows), and its event_name and repository claims
// match a same-repository run, so the mint refuses on the head repository.
func TestHandler_InstallerRead_PreviewHeadRepository(t *testing.T) {
	const body = `{"role":"installer","level":"read","repos":["test-repo"]}`
	for _, tc := range []struct {
		name       string
		mutate     func(g *installerGitHub, claims map[string]any)
		wantStatus int
		wantErr    string
	}{
		{
			name:       "fork pull request",
			mutate:     func(g *installerGitHub, _ map[string]any) { g.prHeadRepo = "attacker/test-repo" },
			wantStatus: http.StatusForbidden,
			wantErr:    "requires a pull request from the calling repository",
		},
		{
			name:       "head repository deleted",
			mutate:     func(g *installerGitHub, _ map[string]any) { g.prHeadRepo = "" },
			wantStatus: http.StatusBadGateway,
			wantErr:    "mint failed",
		},
		{
			name:       "pull request unreadable",
			mutate:     func(g *installerGitHub, _ map[string]any) { g.prStatus = http.StatusInternalServerError },
			wantStatus: http.StatusBadGateway,
			wantErr:    "mint failed",
		},
		{
			name:       "ref is not a pull request",
			mutate:     func(_ *installerGitHub, claims map[string]any) { claims["ref"] = "refs/heads/main" },
			wantStatus: http.StatusForbidden,
			wantErr:    "requires a pull request ref",
		},
		{
			name:       "head repository compares case-insensitively",
			mutate:     func(g *installerGitHub, _ map[string]any) { g.prHeadRepo = "Test-Org/Test-Repo" },
			wantStatus: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, g := newInstallerHandlerEnv(t)
			claims := installerTokenClaims(installerPlanRef, "pull_request")
			tc.mutate(g, claims)
			token := env.signToken(t, claims)

			rec := postInstallerRequest(t, env, token, body)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantErr != "" {
				assert.Contains(t, rec.Body.String(), tc.wantErr)
				assert.NotContains(t, rec.Body.String(), "ghs_installer")
				// Only the internal pull_requests:read token may exist.
				_, reqs := g.snapshot()
				for _, r := range reqs {
					assert.Equal(t, map[string]any{"pull_requests": "read", "metadata": "read"}, r["permissions"])
				}
			}
		})
	}
}

func TestHandler_InstallerRead_PreviewInstallationNotFound(t *testing.T) {
	env, g := newInstallerHandlerEnv(t)
	g.covered = false
	token := env.signToken(t, installerTokenClaims(installerPlanRef, "pull_request"))

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"read","repos":["test-repo"]}`)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "not covered by the installer App installation")
}

func TestReadPullRequestHeadRepo_Errors(t *testing.T) {
	ctx := context.Background()

	t.Run("token creation fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		_, err := readPullRequestHeadRepo(ctx, srv.URL, "jwt", 77, "test-org", "test-repo", "7")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "creating pull request token")
	})

	t.Run("malformed body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				json.NewEncoder(w).Encode(installationTokenResponse{Token: "t", ExpiresAt: "2026-12-28T12:00:00Z"})
				return
			}
			io.WriteString(w, "not json")
		}))
		t.Cleanup(srv.Close)
		_, err := readPullRequestHeadRepo(ctx, srv.URL, "jwt", 77, "test-org", "test-repo", "7")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decoding pull request")
	})

	t.Run("transport error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				json.NewEncoder(w).Encode(installationTokenResponse{Token: "t", ExpiresAt: "2026-12-28T12:00:00Z"})
				return
			}
			hj, ok := w.(http.Hijacker)
			require.True(t, ok)
			conn, _, err := hj.Hijack()
			require.NoError(t, err)
			conn.Close()
		}))
		t.Cleanup(srv.Close)
		_, err := readPullRequestHeadRepo(ctx, srv.URL, "jwt", 77, "test-org", "test-repo", "7")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reading pull request")
	})
}

func TestHandler_Installer_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claims  map[string]any
		body    string
		wantErr string
	}{
		{
			name:    "pull_request_target event",
			claims:  installerTokenClaims(installerPlanRef, "pull_request_target"),
			body:    `{"role":"installer","level":"read","repos":["test-repo"]}`,
			wantErr: "requires the pull_request event",
		},
		{
			name:    "write from preview",
			claims:  installerTokenClaims(installerPlanRef, "pull_request"),
			body:    `{"role":"installer","level":"write","repos":["test-repo"]}`,
			wantErr: "may not request installer/write",
		},
		{
			name:    "write from drift",
			claims:  installerTokenClaims(installerDriftRef, "schedule"),
			body:    `{"role":"installer","level":"write","repos":["test-repo"]}`,
			wantErr: "may not request installer/write",
		},
		{
			name:    "omitted level defaults to write and is refused for drift",
			claims:  installerTokenClaims(installerDriftRef, "schedule"),
			body:    `{"role":"installer","repos":["test-repo"]}`,
			wantErr: "may not request installer/write",
		},
		{
			name:    "agent workflow",
			claims:  installerTokenClaims("fullsend-ai/fullsend/.github/workflows/code.yml@refs/heads/main", "issues"),
			body:    `{"role":"installer","level":"read","repos":["test-repo"]}`,
			wantErr: "may not request installer/read",
		},
		{
			name:    "write from a mutable revision",
			claims:  installerTokenClaims("fullsend-ai/fullsend/.github/workflows/reusable-repos-apply.yml@refs/heads/main", "push"),
			body:    `{"role":"installer","level":"write","repos":["test-repo"]}`,
			wantErr: "immutable commit",
		},
		{
			name:    "installation-wide",
			claims:  installerTokenClaims(installerDriftRef, "schedule"),
			body:    `{"role":"installer","level":"read","repos":["*"]}`,
			wantErr: "limited to the calling repository",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, g := newInstallerHandlerEnv(t)
			token := env.signToken(t, tc.claims)

			rec := postInstallerRequest(t, env, token, tc.body)
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tc.wantErr)

			calls, _ := g.snapshot()
			assert.Empty(t, calls, "a refused installer request must not reach GitHub")
		})
	}
}

// TestHandler_Installer_ForeignGrantsIgnored proves a repository or org
// FOREIGN grant cannot extend either installer level beyond the calling
// repository: the request is refused before any grant is read.
func TestHandler_Installer_ForeignGrantsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ref   string
		event string
		body  string
	}{
		{name: "read for another repository", ref: installerDriftRef, event: "schedule", body: `{"role":"installer","level":"read","repos":["other-repo"]}`},
		{name: "write for another repository", ref: installerApplyRef, event: "push", body: `{"role":"installer","level":"write","repos":["other-repo"]}`},
		{name: "write for own and another repository", ref: installerApplyRef, event: "push", body: `{"role":"installer","level":"write","repos":["test-repo","other-repo"]}`},
		{name: "read in another org", ref: installerDriftRef, event: "schedule", body: `{"role":"installer","level":"read","target_org":"other-org","repos":["test-repo"]}`},
		{name: "write in another org", ref: installerApplyRef, event: "push", body: `{"role":"installer","level":"write","target_org":"other-org","repos":["other-repo"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, g := newInstallerHandlerEnv(t)
			// Grants that would authorize the caller for any other role.
			seedRepoForeignGrants(env.handler, "test-org", RoleInstaller, "test-org/test-repo", "other-repo")
			seedRepoForeignGrants(env.handler, "other-org", RoleInstaller, "test-org/test-repo", "test-repo", "other-repo")
			token := env.signToken(t, installerTokenClaims(tc.ref, tc.event))

			rec := postInstallerRequest(t, env, token, tc.body)
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "limited to the calling repository")

			calls, _ := g.snapshot()
			assert.Empty(t, calls)
		})
	}
}

func TestHandler_InstallerWrite_QualifyingPushWithheld(t *testing.T) {
	env, g := newInstallerHandlerEnv(t)
	token := env.signToken(t, installerTokenClaims(installerApplyRef, "push"))

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "installer/write is withheld")
	assert.NotContains(t, rec.Body.String(), "ghs_installer")

	calls, reqs := g.snapshot()
	assert.Equal(t, []string{
		"GET /repos/test-org/test-repo/installation",
		"POST /app/installations/77/access_tokens",
		"GET /repos/test-org/test-repo",
	}, calls)
	// Only the internal metadata token was created; no installer/write token.
	require.Len(t, reqs, 1)
	assert.Equal(t, map[string]any{"metadata": "read"}, reqs[0]["permissions"])
	assert.Equal(t, []any{"test-repo"}, reqs[0]["repositories"])
}

// TestHandler_InstallerWrite_ReRun re-runs the same qualifying push (same
// ref and commit SHA). Before the installer App has access the mint refuses;
// once access is granted it repeats every check on the new attempt and still
// refuses while the required protections cannot be verified.
func TestHandler_InstallerWrite_ReRun(t *testing.T) {
	env, g := newInstallerHandlerEnv(t)
	token := env.signToken(t, installerTokenClaims(installerApplyRef, "push"))
	body := `{"role":"installer","level":"write","repos":["test-repo"]}`

	g.mu.Lock()
	g.covered = false
	g.mu.Unlock()
	rec := postInstallerRequest(t, env, token, body)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "not covered by the installer App installation")
	calls, reqs := g.snapshot()
	assert.Equal(t, []string{"GET /repos/test-org/test-repo/installation"}, calls)
	assert.Empty(t, reqs)

	g.mu.Lock()
	g.covered = true
	g.mu.Unlock()
	for attempt := 1; attempt <= 2; attempt++ {
		rec = postInstallerRequest(t, env, token, body)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "installer/write is withheld")
	}
	calls, reqs = g.snapshot()
	// Each attempt after access re-reads the installation and the default
	// branch; nothing is cached between attempts.
	assert.Len(t, calls, 1+2*3)
	assert.Len(t, reqs, 2)
	for _, r := range reqs {
		assert.Equal(t, map[string]any{"metadata": "read"}, r["permissions"])
	}
}

func TestHandler_InstallerWrite_NotDefaultBranch(t *testing.T) {
	env, g := newInstallerHandlerEnv(t)
	claims := installerTokenClaims(installerApplyRef, "push")
	claims["ref"] = "refs/heads/feature"
	token := env.signToken(t, claims)

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "requires a push to the default branch")

	// The default branch is read, not assumed: a repository whose default
	// branch is "feature" passes this check (and reaches the withheld gate).
	g.mu.Lock()
	g.defaultBranch = "feature"
	g.mu.Unlock()
	rec = postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "installer/write is withheld")
}

func TestHandler_InstallerWrite_UnverifiableDefaultBranch(t *testing.T) {
	env, g := newInstallerHandlerEnv(t)
	g.repoStatus = http.StatusInternalServerError
	token := env.signToken(t, installerTokenClaims(installerApplyRef, "push"))

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "withheld")
}

func TestHandler_InstallerWrite_PEMUnavailable(t *testing.T) {
	t.Setenv("ROLE_APP_IDS", installerTestRoleApps)
	env := newTestOIDCEnv(t, &fakePEMAccessor{pems: map[string][]byte{}})
	token := env.signToken(t, installerTokenClaims(installerApplyRef, "push"))

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "mint failed")
}

func TestHandler_InstallerWrite_InstallationLookupError(t *testing.T) {
	t.Setenv("ROLE_APP_IDS", installerTestRoleApps)
	pemData, err := generateTestRSAKey()
	require.NoError(t, err)
	env := newTestOIDCEnv(t, &fakePEMAccessor{pems: map[string][]byte{"installer": pemData}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	env.handler.githubBaseURL = srv.URL
	token := env.signToken(t, installerTokenClaims(installerApplyRef, "push"))

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
}

func TestHandler_InstallerWrite_InvalidPEM(t *testing.T) {
	t.Setenv("ROLE_APP_IDS", installerTestRoleApps)
	env := newTestOIDCEnv(t, &fakePEMAccessor{pems: map[string][]byte{"installer": []byte("not a pem")}})
	token := env.signToken(t, installerTokenClaims(installerApplyRef, "push"))

	rec := postInstallerRequest(t, env, token, `{"role":"installer","level":"write","repos":["test-repo"]}`)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
}

func TestReadDefaultBranch_Errors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name: "metadata token refused",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
			},
			wantErr: "creating repository metadata token",
		},
		{
			name: "no default branch",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(installationTokenResponse{Token: "ghs_meta"})
					return
				}
				json.NewEncoder(w).Encode(map[string]string{})
			},
			wantErr: "has no default branch",
		},
		{
			name: "undecodable repository",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(installationTokenResponse{Token: "ghs_meta"})
					return
				}
				w.Write([]byte("{"))
			},
			wantErr: "decoding repository",
		},
		{
			name: "repository not readable",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(installationTokenResponse{Token: "ghs_meta"})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			},
			wantErr: "returned status 404",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)
			_, err := readDefaultBranch(context.Background(), srv.URL, "jwt", 1, "test-org", "test-repo")
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestReadDefaultBranch_TransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(installationTokenResponse{Token: "ghs_meta"})
	}))
	baseURL := srv.URL
	calls := 0
	SetMintHTTPForTest(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return http.DefaultClient.Do(r)
		}
		return nil, io.ErrUnexpectedEOF
	})
	t.Cleanup(srv.Close)
	_, err := readDefaultBranch(context.Background(), baseURL, "jwt", 1, "test-org", "test-repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading repository")
}
