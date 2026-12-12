package cli

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob IDs
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
)

const testConfigSHA = "89abcdef0123456789abcdef0123456789abcdef"

// fakeGitLabConfigAPI serves the commits and Repository Files endpoints
// materializePollConfig reads, for project group/project.
type fakeGitLabConfigAPI struct {
	mu sync.Mutex
	// files maps a repository path to its content at testConfigSHA.
	files map[string]string
	// resolvedSHA is the commit ID the commits endpoint returns; empty
	// means testConfigSHA.
	resolvedSHA string
	// fileStatus, when nonzero, is returned for every file request.
	fileStatus int
	// fileRaw, when set, is the body written for every file request.
	fileRaw string
	// mutate edits each well-formed file response.
	mutate func(map[string]any)
	// requests records each file request's escaped path.
	requests []string
	// commitCalls counts commit lookups.
	commitCalls int
}

func (f *fakeGitLabConfigAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const commitsPrefix = "/api/v4/projects/group%2Fproject/repository/commits/"
	const filesPrefix = "/api/v4/projects/group%2Fproject/repository/files/"
	escaped := r.URL.EscapedPath()
	switch {
	case escaped == "/api/v4/user":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":100,"username":"fullsend-bot"}`))
	case strings.HasPrefix(escaped, commitsPrefix):
		f.commitCalls++
		if strings.TrimPrefix(escaped, commitsPrefix) != testConfigSHA {
			http.NotFound(w, r)
			return
		}
		id := f.resolvedSHA
		if id == "" {
			id = testConfigSHA
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	case strings.HasPrefix(escaped, filesPrefix):
		f.requests = append(f.requests, escaped)
		if f.fileStatus != 0 || f.fileRaw != "" {
			if f.fileStatus != 0 {
				w.WriteHeader(f.fileStatus)
			}
			_, _ = w.Write([]byte(f.fileRaw))
			return
		}
		if r.URL.Query().Get("ref") != testConfigSHA {
			http.NotFound(w, r)
			return
		}
		repoPath := r.URL.Path[len("/api/v4/projects/group/project/repository/files/"):]
		content, ok := f.files[repoPath]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 File Not Found"}`))
			return
		}
		body := gitlabFileResponse(repoPath, []byte(content))
		if f.mutate != nil {
			f.mutate(body)
		}
		_ = json.NewEncoder(w).Encode(body)
	default:
		http.NotFound(w, r)
	}
}

func gitlabFileResponse(path string, content []byte) map[string]any {
	sum := sha256.Sum256(content)
	h := sha1.New() //nolint:gosec // git blob IDs
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return map[string]any{
		"file_path":      path,
		"size":           len(content),
		"encoding":       "base64",
		"content":        base64.StdEncoding.EncodeToString(content),
		"content_sha256": hex.EncodeToString(sum[:]),
		"blob_id":        hex.EncodeToString(h.Sum(nil)),
		"commit_id":      testConfigSHA,
		"ref":            testConfigSHA,
	}
}

func newFakeConfigClient(t *testing.T, api *fakeGitLabConfigAPI) *gitlab.LiveClient {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	client, err := gitlab.New("poller-tok", gitlab.WithBaseURL(srv.URL), gitlab.WithAfterFunc(func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}))
	require.NoError(t, err)
	return client
}

func TestMaterializePollConfig_FetchesConfigLayers(t *testing.T) {
	api := &fakeGitLabConfigAPI{files: map[string]string{
		".fullsend/config.yaml":      "agents:\n  - name: my-agent\n",
		".fullsend/config.base.yaml": "kill_switch: false\n",
	}}
	client := newFakeConfigClient(t, api)

	dir, cleanup, err := materializePollConfig(context.Background(), client, "group", "project", ".fullsend", testConfigSHA)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	for name, want := range map[string]string{"config.yaml": api.files[".fullsend/config.yaml"], "config.base.yaml": api.files[".fullsend/config.base.yaml"]} {
		p := filepath.Join(dir, name)
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
		fi, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
	_, err = os.Stat(filepath.Join(dir, "harness"))
	assert.True(t, os.IsNotExist(err), "absent optional harness files must not be created")

	assert.Equal(t, 1, api.commitCalls)
	require.NotEmpty(t, api.requests)
	assert.Contains(t, api.requests[0], ".fullsend%2Fconfig.yaml", "the file path must be %%2F-escaped")
	assert.Contains(t, strings.Join(api.requests, " "), ".fullsend%2Fharness%2Ffix.yaml")

	cleanup()
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err), "cleanup must remove the temp dir")
}

func TestMaterializePollConfig_NestedDirAndFixHarness(t *testing.T) {
	api := &fakeGitLabConfigAPI{files: map[string]string{
		"ops/fullsend/config.yaml":      "agents: []\n",
		"ops/fullsend/harness/fix.yaml": "agent: fix\n",
	}}
	client := newFakeConfigClient(t, api)
	dir, cleanup, err := materializePollConfig(context.Background(), client, "group", "project", "ops/fullsend", testConfigSHA)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	assert.Contains(t, api.requests[0], "ops%2Ffullsend%2Fconfig.yaml")
	_, err = os.Stat(filepath.Join(dir, "config.base.yaml"))
	assert.True(t, os.IsNotExist(err), "a 404 config.base.yaml is tolerated as absent")
	limit, why := gitlabFixBotIterationCap(dir)
	assert.Equal(t, -1, limit, "a fetched harness/fix.yaml must disable the pre-dispatch cap check as a local one does")
	assert.Contains(t, why, "harness/fix.yaml")
}

func TestMaterializePollConfig_FailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		api     *fakeGitLabConfigAPI
		wantErr string
	}{
		{
			name:    "missing config.yaml",
			api:     &fakeGitLabConfigAPI{files: map[string]string{".fullsend/config.base.yaml": "agents: []\n"}},
			wantErr: "config.yaml is required",
		},
		{
			name:    "unauthorized",
			api:     &fakeGitLabConfigAPI{fileStatus: http.StatusUnauthorized, fileRaw: `{"message":"401 Unauthorized"}`},
			wantErr: "401",
		},
		{
			name:    "forbidden",
			api:     &fakeGitLabConfigAPI{fileStatus: http.StatusForbidden, fileRaw: `{"message":"403 Forbidden"}`},
			wantErr: "403",
		},
		{
			name:    "server error",
			api:     &fakeGitLabConfigAPI{fileStatus: http.StatusInternalServerError, fileRaw: `boom`},
			wantErr: "500",
		},
		{
			name:    "html 200",
			api:     &fakeGitLabConfigAPI{fileRaw: `<!DOCTYPE html><html><body>Sign in</body></html>`},
			wantErr: "not a Repository Files API JSON object",
		},
		{
			name: "non-base64 encoding",
			api: &fakeGitLabConfigAPI{
				files:  map[string]string{".fullsend/config.yaml": "agents: []\n"},
				mutate: func(b map[string]any) { b["encoding"] = "text"; b["content"] = "agents: []\n" },
			},
			wantErr: "unsupported encoding",
		},
		{
			name: "checksum mismatch",
			api: &fakeGitLabConfigAPI{
				files:  map[string]string{".fullsend/config.yaml": "agents: []\n"},
				mutate: func(b map[string]any) { b["content"] = base64.StdEncoding.EncodeToString([]byte("agents: {}\n")) },
			},
			wantErr: "content_sha256",
		},
		{
			name: "file served from another commit",
			api: &fakeGitLabConfigAPI{
				files:  map[string]string{".fullsend/config.yaml": "agents: []\n"},
				mutate: func(b map[string]any) { b["commit_id"] = strings.Repeat("1", 40) },
			},
			wantErr: "the API served commit",
		},
		{
			name:    "ref mismatch",
			api:     &fakeGitLabConfigAPI{resolvedSHA: strings.Repeat("f", 40), files: map[string]string{".fullsend/config.yaml": "agents: []\n"}},
			wantErr: "not the pinned commit",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newFakeConfigClient(t, tt.api)
			before := pollConfigTempDirs(t)
			dir, cleanup, err := materializePollConfig(context.Background(), client, "group", "project", ".fullsend", testConfigSHA)
			require.NotNil(t, cleanup)
			defer cleanup()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, dir)
			assert.Equal(t, before, pollConfigTempDirs(t), "a failed materialization must not leave a temp dir")
			if tt.name == "ref mismatch" {
				assert.Empty(t, tt.api.requests, "no file may be read before the commit check passes")
			}
		})
	}
}

// pollConfigTempDirs lists the materialized config directories in the
// temp dir, to check that failures clean up.
func pollConfigTempDirs(t *testing.T) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(os.TempDir(), "fullsend-poll-config-*"))
	require.NoError(t, err)
	return m
}

func TestMaterializePollConfig_BaseNonNotFoundErrorAborts(t *testing.T) {
	api := &fakeGitLabConfigAPI{
		files: map[string]string{
			".fullsend/config.yaml":      "agents: []\n",
			".fullsend/config.base.yaml": "agents: []\n",
		},
		mutate: func(b map[string]any) {
			if b["file_path"] == ".fullsend/config.base.yaml" {
				b["blob_id"] = strings.Repeat("0", 40)
			}
		},
	}
	client := newFakeConfigClient(t, api)
	_, cleanup, err := materializePollConfig(context.Background(), client, "group", "project", ".fullsend", testConfigSHA)
	defer cleanup()
	require.ErrorContains(t, err, "blob_id")
}

func TestMaterializePollConfig_RejectsBadInputs(t *testing.T) {
	client := newFakeConfigClient(t, &fakeGitLabConfigAPI{})
	for _, tt := range []struct{ dir, sha, wantErr string }{
		{dir: "/abs/.fullsend", sha: testConfigSHA, wantErr: "relative"},
		{dir: "../.fullsend", sha: testConfigSHA, wantErr: "'..'"},
		{dir: ".fullsend/../x", sha: testConfigSHA, wantErr: "clean"},
		{dir: ".fullsend", sha: "main", wantErr: "commit SHA"},
		{dir: ".fullsend", sha: strings.ToUpper(testConfigSHA), wantErr: "commit SHA"},
	} {
		_, cleanup, err := materializePollConfig(context.Background(), client, "group", "project", tt.dir, tt.sha)
		require.NotNil(t, cleanup)
		require.ErrorContains(t, err, tt.wantErr, "dir=%q sha=%q", tt.dir, tt.sha)
	}
}

func TestMaterializePollConfig_RequiresVerifiedFetcher(t *testing.T) {
	_, cleanup, err := materializePollConfig(context.Background(), forge.NewFakeClient(), "group", "project", ".fullsend", testConfigSHA)
	require.NotNil(t, cleanup)
	require.ErrorContains(t, err, "does not support verified file reads")
}

func TestValidateRepoFullsendDir(t *testing.T) {
	for _, ok := range []string{".fullsend", "ops/fullsend", "a/b/c"} {
		assert.NoError(t, validateRepoFullsendDir(ok), ok)
	}
	for _, bad := range []string{"", ".", "/x", "..", "../x", "a/../b", "a/./b", "a//b", "a/", "./a", `a\b`, "a/.."} {
		assert.Error(t, validateRepoFullsendDir(bad), bad)
	}
}

// TestMaterializePollConfig_KillSwitchFromFetchedBytes shows the kill
// switch in the fetched config.yaml reaches the loaders, overriding a
// base that disables it.
func TestMaterializePollConfig_KillSwitchFromFetchedBytes(t *testing.T) {
	api := &fakeGitLabConfigAPI{files: map[string]string{
		".fullsend/config.yaml":      "kill_switch: true\n",
		".fullsend/config.base.yaml": "kill_switch: false\n",
	}}
	client := newFakeConfigClient(t, api)
	dir, cleanup, err := materializePollConfig(context.Background(), client, "group", "project", ".fullsend", testConfigSHA)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	cfg, err := config.LoadConfig(dir, config.LoadOpts{MissingOK: true})
	require.NoError(t, err)
	assert.True(t, cfg.IsKillSwitchActive())

	matcher, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	names, suppressed := matcher.DispatchCandidates()
	assert.Empty(t, names)
	assert.True(t, suppressed, "an active kill switch must drop every event")
}

// TestMaterializePollConfig_ParityWithLocal loads the same fixture from
// disk and through the API and compares the routed agents.
func TestMaterializePollConfig_ParityWithLocal(t *testing.T) {
	overlay := "agents:\n  - name: my-custom-agent\n  - name: code\n    enabled: false\n"
	base := "agents:\n  - name: review\n    enabled: false\n"

	local := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(local, "config.yaml"), []byte(overlay), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(local, "config.base.yaml"), []byte(base), 0o600))

	api := &fakeGitLabConfigAPI{files: map[string]string{
		".fullsend/config.yaml":      overlay,
		".fullsend/config.base.yaml": base,
	}}
	dir, cleanup, err := materializePollConfig(context.Background(), newFakeConfigClient(t, api), "group", "project", ".fullsend", testConfigSHA)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	routed := func(d string) []string {
		cfg, err := config.LoadConfig(d, config.LoadOpts{MissingOK: true})
		require.NoError(t, err)
		return config.RoutedAgentNames(cfg.AgentEntries())
	}
	assert.Equal(t, routed(local), routed(dir))
	assert.Contains(t, routed(dir), "my-custom-agent")
	assert.NotContains(t, routed(dir), "code")

	_, err = buildRouter(dir)
	require.NoError(t, err)
	localCap, _ := gitlabFixBotIterationCap(local)
	apiCap, _ := gitlabFixBotIterationCap(dir)
	assert.Equal(t, localCap, apiCap)
}

func TestResolvePollConfigDir(t *testing.T) {
	dir, cleanup, err := resolvePollConfigDir(context.Background(), pollConfigSource{kind: pollConfigSourceLocal}, nil, "group/project", "some/dir")
	require.NoError(t, err)
	cleanup()
	assert.Equal(t, "some/dir", dir, "the local source must read --fullsend-dir unchanged")

	api := pollConfigSource{kind: pollConfigSourceGitLabAPI, ref: testConfigSHA}
	for _, bad := range []string{"project", "/project", "group/"} {
		_, cleanup, err := resolvePollConfigDir(context.Background(), api, nil, bad, ".fullsend")
		require.NotNil(t, cleanup)
		require.ErrorContains(t, err, "namespace/project", bad)
	}

	srvAPI := &fakeGitLabConfigAPI{files: map[string]string{".fullsend/config.yaml": "agents: []\n"}}
	dir, cleanup, err = resolvePollConfigDir(context.Background(), api, newFakeConfigClient(t, srvAPI), "group/project", ".fullsend")
	require.NoError(t, err)
	defer cleanup()
	_, err = os.Stat(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
}

func TestPollCmd_ConfigSourceFlagValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "config-ref without gitlab-api", args: []string{"--forge", "gitlab", "--config-ref", testConfigSHA}, wantErr: "--config-ref requires --config-source gitlab-api"},
		{name: "unknown source", args: []string{"--forge", "gitlab", "--config-source", "s3"}, wantErr: "--config-source must be"},
		{name: "github forge", args: []string{"--forge", "github", "--config-source", "gitlab-api", "--config-ref", testConfigSHA}, wantErr: "requires --forge gitlab"},
		{name: "github target forge", args: []string{"--forge", "gitlab", "--target-forge", "github", "--config-source", "gitlab-api", "--config-ref", testConfigSHA}, wantErr: "--target-forge"},
		{name: "jira driver", args: []string{"--input-driver", "jira-poll", "--target-forge", "gitlab", "--config-source", "gitlab-api", "--config-ref", testConfigSHA}, wantErr: "Jira harness materializer is not implemented"},
		{name: "unknown driver", args: []string{"--input-driver", "bogus", "--forge", "gitlab", "--config-source", "gitlab-api", "--config-ref", testConfigSHA}, wantErr: `--input-driver "bogus"`},
		{name: "webhook with github forge", args: []string{"--input-driver", "gitlab-webhook", "--forge", "github", "--config-source", "gitlab-api", "--config-ref", testConfigSHA}, wantErr: "requires a GitLab forge"},
		{name: "missing sha", args: []string{"--forge", "gitlab", "--config-source", "gitlab-api"}, wantErr: "40-character lowercase commit SHA"},
		{name: "short sha", args: []string{"--forge", "gitlab", "--config-source", "gitlab-api", "--config-ref", "abc123"}, wantErr: "40-character lowercase commit SHA"},
		{name: "absolute fullsend dir", args: []string{"--forge", "gitlab", "--config-source", "gitlab-api", "--config-ref", testConfigSHA, "--fullsend-dir", "/tmp/.fullsend"}, wantErr: "relative"},
		{name: "dotdot fullsend dir", args: []string{"--forge", "gitlab", "--config-source", "gitlab-api", "--config-ref", testConfigSHA, "--fullsend-dir", "../.fullsend"}, wantErr: "'..'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearPollEnv(t)
			t.Setenv(forge.SecretGitLabPollerToken, "tok")
			args := tt.args
			hasDir := false
			for _, a := range args {
				hasDir = hasDir || a == "--fullsend-dir"
			}
			if !hasDir {
				args = append(args, "--fullsend-dir", ".fullsend")
			}
			cmd := newPollCmd()
			cmd.SetArgs(args)
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestPollCmd_GitLabConfigSourceAPI runs the cron poll path with no local
// fullsend directory: config.yaml comes only from the API, so a missing
// remote file fails closed and malformed remote bytes reach the loader.
func TestPollCmd_GitLabConfigSourceAPI(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{name: "missing remote config fails closed", files: map[string]string{}, wantErr: "config.yaml is required"},
		{name: "remote bytes are loaded", files: map[string]string{".fullsend/config.yaml": "agents: [unterminated\n"}, wantErr: "build event router: load config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeGitLabConfigAPI{files: tt.files}
			srv := httptest.NewServer(api)
			defer srv.Close()
			t.Chdir(t.TempDir())

			clearPollEnv(t)
			t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
			t.Setenv("CI_COMMIT_REF_NAME", "main")
			cmd := newPollCmd()
			cmd.SetArgs([]string{"--forge", "gitlab", "--project", "group/project", "--gitlab-url", srv.URL,
				"--fullsend-dir", ".fullsend", "--config-source", "gitlab-api", "--config-ref", testConfigSHA})
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, 1, api.commitCalls)
		})
	}
}

// TestPollCmd_GitLabWebhookConfigSourceAPI drives the webhook driver with
// config read through the API, with no local fullsend directory, through
// routing into RunWebhook (which fails closed on the unknown resources).
func TestPollCmd_GitLabWebhookConfigSourceAPI(t *testing.T) {
	api := &fakeGitLabConfigAPI{files: map[string]string{".fullsend/config.yaml": "agents: []\n"}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Chdir(t.TempDir())

	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
	t.Setenv("CI_COMMIT_REF_NAME", "main")
	t.Setenv("FULLSEND_DISPATCH_SECRET", "secret")
	webhookPayloadFile(t, `{"object_kind":"note","user":{"id":42},"object_attributes":{"id":12,"action":"create","noteable_type":"Issue"},"issue":{"iid":4}}`)

	cmd := newPollCmd()
	cmd.SetArgs([]string{"--input-driver", "gitlab-webhook", "--project", "group/project", "--gitlab-url", srv.URL,
		"--fullsend-dir", ".fullsend", "--config-source", "gitlab-api", "--config-ref", testConfigSHA})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "build webhook events") {
		t.Fatalf("err = %v, want fail-closed build error after config was materialized", err)
	}
	assert.Equal(t, 1, api.commitCalls)
	assert.Contains(t, strings.Join(api.requests, " "), ".fullsend%2Fconfig.yaml")
	assert.Empty(t, pollConfigTempDirsMatching(t, api), "the temp dir must be removed when poll returns")
}

// pollConfigTempDirsMatching reports materialized config dirs still holding
// the fake API's config.yaml, i.e. dirs this test leaked.
func pollConfigTempDirsMatching(t *testing.T, api *fakeGitLabConfigAPI) []string {
	t.Helper()
	var leaked []string
	for _, d := range pollConfigTempDirs(t) {
		if b, err := os.ReadFile(filepath.Join(d, "config.yaml")); err == nil && string(b) == api.files[".fullsend/config.yaml"] {
			leaked = append(leaked, d)
		}
	}
	return leaked
}

func TestPollCmd_WebhookConfigSourceAPIMissingConfig(t *testing.T) {
	api := &fakeGitLabConfigAPI{files: map[string]string{}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Chdir(t.TempDir())

	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
	t.Setenv("CI_COMMIT_REF_NAME", "main")
	webhookPayloadFile(t, `{}`)

	cmd := newPollCmd()
	cmd.SetArgs([]string{"--input-driver", "gitlab-webhook", "--project", "group/project", "--gitlab-url", srv.URL,
		"--fullsend-dir", ".fullsend", "--config-source", "gitlab-api", "--config-ref", testConfigSHA})
	err := cmd.Execute()
	require.ErrorContains(t, err, "config.yaml is required")
}
