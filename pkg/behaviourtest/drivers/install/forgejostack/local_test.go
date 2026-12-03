package forgejostack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// localForgejo is an in-memory Forgejo API stand-in for the local stack:
// it keeps organizations, repositories, users, collaborators, and
// tokens, so a second LocalUp sees what the first one seeded.
type localForgejo struct {
	t *testing.T

	mu            sync.Mutex
	orgs          map[string]bool
	repos         map[string]bool
	users         map[string]string // login -> password
	collaborators map[string]string // owner/repo/login -> permission
	tokens        map[string]string // login -> token name present
	tokenCount    int
	deletedRepos  []string
	tokenDeletes  []string
	// failTokenFor fails the next token creation of that login.
	failTokenFor string
	// adminCreated is set by the fake engine's admin-creation command.
	adminCreated bool
	// agentsCommitted records the agent-definition fixture commit.
	agentsCommitted bool
	// loseAgentsCommitResponse makes the next fixture commit land but
	// answer HTTP 500.
	loseAgentsCommitResponse bool
}

// engine returns a fake engine whose admin-creation command creates the
// admin user in f.
func (f *localForgejo) engine() *fakeEngine {
	e := newFakeEngine()
	base := e.execFn
	e.execFn = func(cmd []string) (ExecResult, error) {
		if slices.Contains(cmd, "create") {
			f.mu.Lock()
			f.adminCreated = true
			f.mu.Unlock()
		}
		return base(cmd)
	}
	return e
}

func newLocalForgejo(t *testing.T) *localForgejo {
	f := &localForgejo{t: t}
	f.reset()
	return f
}

// reset forgets everything, as removing the stack's volumes does.
func (f *localForgejo) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.orgs = map[string]bool{}
	f.repos = map[string]bool{}
	f.users = map[string]string{}
	f.collaborators = map[string]string{}
	f.tokens = map[string]string{}
	f.adminCreated = false
	f.agentsCommitted = false
}

func (f *localForgejo) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"17.0.1"}`))
	})
	// authed checks basic auth: the admin with any password, other
	// users with the password they were created with.
	authed := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		user, pass, ok := r.BasicAuth()
		f.mu.Lock()
		want, known := f.users[user]
		f.mu.Unlock()
		if !ok || pass == "" || (user != adminUser && (!known || want != pass)) {
			w.WriteHeader(http.StatusUnauthorized)
			return "", false
		}
		return user, true
	}
	decode := func(r *http.Request) map[string]any {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		return body
	}
	create := func(w http.ResponseWriter, set map[string]bool, key string, conflict int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if set[key] {
			w.WriteHeader(conflict)
			return
		}
		set[key] = true
		w.WriteHeader(http.StatusCreated)
	}
	mux.HandleFunc("POST /api/v1/orgs", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		create(w, f.orgs, decode(r)["username"].(string), http.StatusUnprocessableEntity)
	})
	mux.HandleFunc("POST /api/v1/orgs/{org}/repos", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		create(w, f.repos, r.PathValue("org")+"/"+decode(r)["name"].(string), http.StatusConflict)
	})
	mux.HandleFunc("POST /api/v1/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		create(w, f.repos, adminUser+"/"+decode(r)["name"].(string), http.StatusConflict)
	})
	mux.HandleFunc("PATCH /api/v1/repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		assert.Equal(f.t, true, decode(r)["has_actions"])
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("DELETE /api/v1/repos/{owner}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		key := r.PathValue("owner") + "/" + r.PathValue("repo")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.deletedRepos = append(f.deletedRepos, key)
		if !f.repos[key] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.repos, key)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/v1/repos/"+AgentsOwner+"/"+AgentsRepo+"/contents", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.agentsCommitted {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.agentsCommitted = true
		if f.loseAgentsCommitResponse {
			f.loseAgentsCommitResponse = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"commit":{"sha":"` + fakeAgentsCommit + `"}}`))
	})
	mux.HandleFunc("GET /api/v1/repos/"+AgentsOwner+"/"+AgentsRepo+"/branches/"+defaultBranch, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		_, _ = w.Write([]byte(`{"commit":{"id":"` + fakeAgentsCommit + `"}}`))
	})
	mux.HandleFunc("GET /api/v1/user", func(w http.ResponseWriter, r *http.Request) {
		user, ok := authed(w, r)
		if !ok {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if user == adminUser && !f.adminCreated {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"login":"` + user + `"}`))
	})
	mux.HandleFunc("POST /api/v1/repos/{owner}/{repo}/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("GET /api/v1/repos/{owner}/{repo}/actions/runs", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		_, _ = w.Write([]byte(`{"workflow_runs":[{"id":1,"status":"success"}]}`))
	})
	mux.HandleFunc("POST /api/v1/admin/users", func(w http.ResponseWriter, r *http.Request) {
		if user, ok := authed(w, r); !ok || user != adminUser {
			return
		}
		body := decode(r)
		assert.Equal(f.t, false, body["must_change_password"])
		login := body["username"].(string)
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, exists := f.users[login]; exists {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.users[login] = body["password"].(string)
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("PUT /api/v1/repos/{owner}/{repo}/collaborators/{login}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authed(w, r); !ok {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.collaborators[r.PathValue("owner")+"/"+r.PathValue("repo")+"/"+r.PathValue("login")] = decode(r)["permission"].(string)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /api/v1/users/{login}/tokens/{name}", func(w http.ResponseWriter, r *http.Request) {
		user, ok := authed(w, r)
		if !ok {
			return
		}
		assert.Equal(f.t, r.PathValue("login"), user, "tokens are managed as their own user")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokenDeletes = append(f.tokenDeletes, user)
		if f.tokens[user] == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.tokens, user)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/v1/users/{login}/tokens", func(w http.ResponseWriter, r *http.Request) {
		user, ok := authed(w, r)
		if !ok {
			return
		}
		assert.Equal(f.t, r.PathValue("login"), user, "tokens are created as their own user")
		body := decode(r)
		assert.Equal(f.t, localTokenName, body["name"])
		assert.NotEmpty(f.t, body["scopes"])
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.tokens[user] != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.tokens[user] = localTokenName
		if f.failTokenFor == user {
			// The token is created, but the response is lost.
			f.failTokenFor = ""
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.tokenCount++
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"sha1":"token-%s-%d"}`, user, f.tokenCount)
	})
	return mux
}

func startLocalForgejo(t *testing.T, f *localForgejo) (int, *http.Client) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	client := srv.Client()
	client.Timeout = 30 * time.Second
	return port, client
}

func localTestConfig(engine Engine, dir string, port int, client *http.Client) LocalConfig {
	return LocalConfig{
		Engine:        engine,
		SocketPath:    "/var/run/docker.sock",
		StateDir:      dir,
		Port:          port,
		HTTPClient:    client,
		PollInterval:  time.Millisecond,
		HealthTimeout: 2 * time.Second,
		JobTimeout:    2 * time.Second,
	}
}

func countExecs(engine *fakeEngine, word string) int {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	n := 0
	for _, cmd := range engine.execs {
		if slices.Contains(cmd, word) {
			n++
		}
	}
	return n
}

func TestLocalUp_SeedsThenResumes(t *testing.T) {
	t.Parallel()
	ff := newLocalForgejo(t)
	port, client := startLocalForgejo(t, ff)
	dir := filepath.Join(t.TempDir(), ".forgejo-local")
	engine := newFakeEngine()
	cfg := localTestConfig(engine, dir, port, client)

	st, err := LocalUp(context.Background(), cfg)
	require.NoError(t, err)
	wantURL := "http://127.0.0.1:" + strconv.Itoa(port) + "/"
	assert.Equal(t, LocalStackName, st.Name)
	assert.Equal(t, wantURL, st.URL)
	assert.True(t, st.Stack.Seeded)
	assert.True(t, st.FixturesSeeded)
	assert.Equal(t, fakeAgentsCommit, st.Stack.AgentsRef)
	assert.NotEmpty(t, st.Stack.SecretKey)
	assert.Equal(t, "token-fullsend-admin-1", st.AdminToken)
	assert.Equal(t, "fullsend-local/workflows", st.WorkflowHostRepo)
	assert.Equal(t, "fullsend-local/consumer", st.ConsumerRepo)
	require.Len(t, st.Actors, 3)
	assert.Equal(t, "fullsend-write", st.Actors["write"].Login)
	assert.NotEmpty(t, st.Actors["outsider"].Token)
	assert.True(t, ff.repos["fullsend-local/workflows"])
	assert.True(t, ff.repos["fullsend-local/consumer"])
	assert.Equal(t, map[string]string{
		"fullsend-local/consumer/fullsend-write": "write",
		"fullsend-local/consumer/fullsend-read":  "read",
	}, ff.collaborators, "the outsider has no access")

	// The stack's state lives in named volumes.
	forgejo := engine.created[LocalStackName+"-forgejo"]
	assert.Equal(t, []string{LocalStackName + "-forgejo-data:/var/lib/gitea", LocalStackName + "-forgejo-config:/etc/gitea"}, forgejo.Binds)
	assert.Contains(t, forgejo.Env, "FORGEJO__security__SECRET_KEY="+st.Stack.SecretKey)
	runner := engine.created[LocalStackName+"-runner"]
	assert.Equal(t, []string{"/var/run/docker.sock:/var/run/docker.sock", LocalStackName + "-runner-data:/data"}, runner.Binds)
	assert.Contains(t, runner.Cmd[0], "if [ ! -s /data/.runner ]", "a persisted registration is reused")

	// Generated credentials stay in the private state directory.
	for _, name := range []string{LocalStateFile, LocalEnvFile} {
		fi, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), name)
	}
	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm())
	envData, err := os.ReadFile(filepath.Join(dir, LocalEnvFile))
	require.NoError(t, err)
	assert.Contains(t, string(envData), "ENVIRONMENT='forgejo-ext'\n")
	assert.Contains(t, string(envData), "BEHAVIOUR_FORGEJO_URL='"+wantURL+"'\n")
	assert.Contains(t, string(envData), "BEHAVIOUR_FORGEJO_TOKEN='token-fullsend-admin-1'\n")
	loaded, err := LoadLocalState(dir)
	require.NoError(t, err)
	assert.Equal(t, st, loaded)
	assert.Equal(t, 1, countExecs(engine, "create"), "the admin user is created once")
	tokensAfterFirst := ff.tokenCount

	// A second up restarts the containers on the kept state.
	engine2 := newFakeEngine()
	st2, err := LocalUp(context.Background(), localTestConfig(engine2, dir, port, client))
	require.NoError(t, err)
	assert.Equal(t, st, st2, "credentials and seeding are kept")
	assert.Equal(t, 0, countExecs(engine2, "create"), "the admin user is not created again")
	assert.Equal(t, tokensAfterFirst, ff.tokenCount, "no token is created again")
	assert.Equal(t, []string{LocalStackName + "-runner", LocalStackName + "-forgejo"}, engine2.stopped[:2],
		"leftover containers are stopped, runner first, before the restart")
	assert.Contains(t, ff.deletedRepos, adminUser+"/"+readinessRepo, "the readiness repository is recreated")
	assert.Empty(t, engine2.removedVolumes, "up never removes state")
}

func TestLocalDown_KeepsState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, SaveLocalState(dir, &LocalState{Name: LocalStackName, Port: LocalPort}))
	engine := newFakeEngine()
	engine.jobLabeled = []string{"id-job"}
	var logs []string
	cfg := LocalConfig{Engine: engine, StateDir: dir, Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}

	require.NoError(t, LocalDown(context.Background(), cfg))
	assert.Equal(t, []string{LocalStackName + "-runner", LocalStackName + "-forgejo"}, engine.stopped)
	assert.Equal(t, []string{"id-job"}, engine.removed)
	assert.Empty(t, engine.removedVolumes)
	_, err := os.Stat(filepath.Join(dir, LocalStateFile))
	require.NoError(t, err, "down keeps the state file")
	assert.Contains(t, logs[len(logs)-1], "state is kept")

	engine.listErr = errors.New("engine down")
	require.ErrorContains(t, LocalDown(context.Background(), cfg), "removing containers: engine down")
}

// volumeHookEngine runs onRemoveVolume as each volume is removed.
type volumeHookEngine struct {
	*fakeEngine
	onRemoveVolume func()
}

func (e *volumeHookEngine) RemoveVolume(ctx context.Context, name string) error {
	e.onRemoveVolume()
	return e.fakeEngine.RemoveVolume(ctx, name)
}

func TestLocalReset_RemovesAndReseeds(t *testing.T) {
	t.Parallel()
	ff := newLocalForgejo(t)
	port, client := startLocalForgejo(t, ff)
	dir := t.TempDir()
	first, err := LocalUp(context.Background(), localTestConfig(newFakeEngine(), dir, port, client))
	require.NoError(t, err)

	engine := &volumeHookEngine{fakeEngine: newFakeEngine(), onRemoveVolume: ff.reset}
	st, err := LocalReset(context.Background(), localTestConfig(engine, dir, port, client))
	require.NoError(t, err)
	assert.Equal(t, VolumeNames(LocalStackName), engine.removedVolumes)
	assert.NotEqual(t, first.Stack.AdminPassword, st.Stack.AdminPassword, "reset generates new credentials")
	assert.NotEqual(t, first.Actors["write"].Password, st.Actors["write"].Password)
	assert.NotEqual(t, first.AdminToken, st.AdminToken)
	assert.Equal(t, 1, countExecs(engine.fakeEngine, "create"), "the admin user is seeded again")
	assert.True(t, st.FixturesSeeded)
	assert.True(t, ff.repos["fullsend-local/consumer"], "fixtures are reseeded")

	engine.removeVolumeErr = errors.New("volume in use")
	_, err = LocalReset(context.Background(), localTestConfig(engine, dir, port, client))
	require.ErrorContains(t, err, "reset: volume in use")
	for _, name := range []string{LocalStateFile, LocalEnvFile} {
		_, statErr := os.Stat(filepath.Join(dir, name))
		assert.NoError(t, statErr, "%s is kept while a volume survives", name)
	}
}

func TestLocalUp_ResumesInterruptedBootstrap(t *testing.T) {
	t.Parallel()
	ff := newLocalForgejo(t)
	ff.loseAgentsCommitResponse = true
	port, client := startLocalForgejo(t, ff)
	dir := t.TempDir()

	// The admin user, the organization, the repository, and the fixture
	// commit exist, but the first start never recorded them as seeded.
	_, err := LocalUp(context.Background(), localTestConfig(ff.engine(), dir, port, client))
	require.ErrorContains(t, err, "seeding the agent-definition repository: committing the fixture: HTTP 500")
	partial, err := LoadLocalState(dir)
	require.NoError(t, err)
	require.NotNil(t, partial)
	assert.False(t, partial.Stack.Seeded)

	engine := ff.engine()
	st, err := LocalUp(context.Background(), localTestConfig(engine, dir, port, client))
	require.NoError(t, err)
	assert.Equal(t, 0, countExecs(engine, "create"), "the existing admin user is not created again")
	assert.True(t, st.Stack.Seeded)
	assert.True(t, st.FixturesSeeded)
	assert.Equal(t, fakeAgentsCommit, st.Stack.AgentsRef, "the committed fixture is pinned")
	assert.Equal(t, partial.Stack.AdminPassword, st.Stack.AdminPassword, "the saved admin password is kept")
}

func TestSaveLocalState_RejectsWritableDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o770))
	err := SaveLocalState(dir, &LocalState{Name: LocalStackName, Port: LocalPort})
	require.ErrorContains(t, err, "writable by other users")
	_, statErr := os.Stat(filepath.Join(dir, LocalStateFile))
	assert.ErrorIs(t, statErr, os.ErrNotExist)

	require.NoError(t, os.Chmod(dir, 0o700))
	require.NoError(t, SaveLocalState(dir, &LocalState{Name: LocalStackName, Port: LocalPort}))
}

func TestLocalUp_ResumesInterruptedSeeding(t *testing.T) {
	t.Parallel()
	ff := newLocalForgejo(t)
	ff.failTokenFor = "fullsend-read"
	port, client := startLocalForgejo(t, ff)
	dir := t.TempDir()

	_, err := LocalUp(context.Background(), localTestConfig(newFakeEngine(), dir, port, client))
	require.ErrorContains(t, err, "seeding fixtures: creating the API token of fullsend-read")
	require.ErrorContains(t, err, "reset the stack")
	partial, err := LoadLocalState(dir)
	require.NoError(t, err)
	require.NotNil(t, partial)
	assert.False(t, partial.FixturesSeeded)
	writeToken := partial.Actors["write"].Token
	require.NotEmpty(t, writeToken, "tokens created before the failure are saved")
	assert.Empty(t, partial.Actors["read"].Token)

	st, err := LocalUp(context.Background(), localTestConfig(newFakeEngine(), dir, port, client))
	require.NoError(t, err)
	assert.True(t, st.FixturesSeeded)
	assert.Equal(t, writeToken, st.Actors["write"].Token, "a saved token is kept")
	assert.NotEmpty(t, st.Actors["read"].Token, "the lost token is replaced")
	assert.Contains(t, ff.tokenDeletes, "fullsend-read", "the token whose value was lost is deleted first")
}

func TestLocalUp_StartFailureKeepsState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	engine := newFakeEngine()
	engine.pullErr = errors.New("registry unreachable")

	_, err := LocalUp(context.Background(), LocalConfig{Engine: engine, SocketPath: "/s", StateDir: dir})
	require.ErrorContains(t, err, "registry unreachable")
	require.ErrorContains(t, err, "state kept in "+dir)
	st, loadErr := LoadLocalState(dir)
	require.NoError(t, loadErr)
	require.NotNil(t, st)
	assert.NotEmpty(t, st.Stack.SecretKey, "generated secrets are saved for the next start")
	assert.False(t, st.Stack.Seeded)
	_, statErr := os.Stat(filepath.Join(dir, LocalEnvFile))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "no env file until the stack is ready")
}

func TestLocalUp_RejectsMismatchedState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, SaveLocalState(dir, &LocalState{Name: LocalStackName, Port: 4000}))
	engine := newFakeEngine()
	_, err := LocalUp(context.Background(), LocalConfig{Engine: engine, SocketPath: "/s", StateDir: dir})
	require.ErrorContains(t, err, "belongs to stack "+LocalStackName+" on port 4000")
	assert.Empty(t, engine.stopped, "nothing is touched")
}

func TestLocalConfig_Validation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, err := LocalUp(ctx, LocalConfig{StateDir: "x"})
	require.ErrorContains(t, err, "no container engine")
	require.ErrorContains(t, LocalDown(ctx, LocalConfig{Engine: newFakeEngine()}), "no state directory")
	_, err = LocalReset(ctx, LocalConfig{})
	require.ErrorContains(t, err, "no container engine")
	_, err = Start(ctx, Config{Engine: newFakeEngine(), SocketPath: "/s", State: &PersistentState{}})
	require.ErrorContains(t, err, "persistent stack needs a fixed name and port")
	_, err = LocalReset(ctx, LocalConfig{Engine: engineOnly{newFakeEngine()}, StateDir: t.TempDir()})
	require.ErrorContains(t, err, "cannot remove volumes")
}

// engineOnly hides every method beyond Engine.
type engineOnly struct{ Engine }

func TestLoadLocalState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := LoadLocalState(dir)
	require.NoError(t, err)
	assert.Nil(t, st, "no state file is no state")
	require.NoError(t, os.WriteFile(filepath.Join(dir, LocalStateFile), []byte("{"), 0o600))
	_, err = LoadLocalState(dir)
	require.ErrorContains(t, err, "parsing")
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `'plain'`, shellQuote("plain"))
	assert.Equal(t, `'it'\''s'`, shellQuote("it's"))
	assert.Equal(t, `''`, shellQuote(""))
}

func TestVolumeNames(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"s-forgejo-data", "s-forgejo-config", "s-runner-data"}, VolumeNames("s"))
}
