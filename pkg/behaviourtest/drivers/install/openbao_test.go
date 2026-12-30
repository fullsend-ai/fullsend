package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/vaultsecrets"
)

func TestOpenBaoEnabled(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/podman", nil }
	missing := func(string) (string, error) { return "", errors.New("not found") }
	tests := []struct {
		name     string
		env      map[string]string
		lookPath func(string) (string, error)
		want     bool
		wantSkip string
		wantErr  string
	}{
		{name: "auto on in actions with podman", env: map[string]string{"GITHUB_ACTIONS": "true"}, lookPath: found, want: true},
		{name: "auto skips outside actions", lookPath: found, wantSkip: "only GitHub Actions"},
		{name: "auto skips without podman", env: map[string]string{"GITHUB_ACTIONS": "true"}, lookPath: missing, wantSkip: "podman not found"},
		{name: "disabled", env: map[string]string{envOpenBao: "off", "GITHUB_ACTIONS": "true"}, lookPath: found, wantSkip: "disables"},
		{name: "required and available", env: map[string]string{envOpenBao: "TRUE", "GITHUB_ACTIONS": "true"}, lookPath: found, want: true},
		{name: "required fails without podman", env: map[string]string{envOpenBao: "1", "GITHUB_ACTIONS": "true"}, lookPath: missing, wantErr: "podman not found"},
		{name: "required fails outside actions", env: map[string]string{envOpenBao: "on"}, lookPath: found, wantErr: "job-issued OIDC token"},
		{name: "invalid", env: map[string]string{envOpenBao: "maybe"}, lookPath: found, wantErr: "unsupported value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, skip, err := openBaoEnabled(func(k string) string { return tt.env[k] }, tt.lookPath)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.False(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if tt.wantSkip == "" {
				assert.Empty(t, skip)
			} else {
				assert.Contains(t, skip, tt.wantSkip)
			}
		})
	}
}

func TestStartVaultServer_SkipsWhenDisabled(t *testing.T) {
	prev := getenvFunc
	t.Cleanup(func() { getenvFunc = prev })
	getenvFunc = func(k string) string {
		if k == envOpenBao {
			return "false"
		}
		return ""
	}
	server, skip, err := StartVaultServer(t.Logf)
	require.NoError(t, err)
	assert.Nil(t, server)
	assert.NotEmpty(t, skip)

	getenvFunc = func(k string) string {
		if k == envOpenBao {
			return "bogus"
		}
		return ""
	}
	server, _, err = StartVaultServer(t.Logf)
	require.ErrorContains(t, err, "unsupported value")
	assert.Nil(t, server)
}

func TestStartVaultServer_FailedStartKeepsHandleWhenCleanupFails(t *testing.T) {
	prevEnv, prevLook, prevNew := getenvFunc, lookPathFunc, newOpenBaoFunc
	t.Cleanup(func() { getenvFunc, lookPathFunc, newOpenBaoFunc = prevEnv, prevLook, prevNew })
	getenvFunc = func(k string) string {
		if k == "GITHUB_ACTIONS" {
			return "true"
		}
		return ""
	}
	lookPathFunc = func(string) (string, error) { return "/usr/bin/podman", nil }

	setup := func(t *testing.T, failOn string) (*fakePodman, *openBao) {
		f := newFakeBao(t)
		f.failPath = "/v1/auth/jwt/config"
		p := &fakePodman{}
		b, _ := newTestOpenBao(t, f, p)
		newOpenBaoFunc = func(func(string, ...any)) *openBao {
			b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
				if failOn != "" && strings.Contains(strings.Join(args, " "), failOn) {
					failOn = ""
					return []byte("storage busy"), errors.New("exit status 1")
				}
				return p.run(ctx, env, name, args...)
			}
			return b
		}
		return p, b
	}

	t.Run("cleanup fails", func(t *testing.T) {
		p, b := setup(t, "rm -f bt-openbao-")
		server, _, err := StartVaultServer(t.Logf)
		require.ErrorContains(t, err, "configuring JWT auth")
		require.NotNil(t, server, "the handle is kept so a later Stop can retry")
		assert.True(t, b.containerUp)

		require.NoError(t, server.Stop(context.Background()))
		assert.False(t, b.containerUp)
		cmds := p.joined()
		assert.Equal(t, "podman rm -f "+b.containerName, cmds[len(cmds)-1])
	})
	t.Run("cleanup succeeds", func(t *testing.T) {
		_, _ = setup(t, "")
		server, _, err := StartVaultServer(t.Logf)
		require.ErrorContains(t, err, "configuring JWT auth")
		assert.Nil(t, server)
	})
}

func TestNewOpenBao_Defaults(t *testing.T) {
	b := newOpenBao(t.Logf)
	assert.NotNil(t, b.run)
	assert.NotNil(t, b.httpClient)
	assert.NotNil(t, b.freePort)
	assert.NotNil(t, b.now)
	assert.Positive(t, b.readyTimeout)
	assert.Positive(t, b.pollInterval)
	assert.Equal(t, openBaoTunnelAttempts, b.tunnelAttempts)
	assert.Equal(t, openBaoTunnelTimeout, b.tunnelTimeout)
	assert.NotNil(t, b.sleep)
	// The per-attempt tunnel log reads (openBaoTunnelLogWait each) are
	// not counted: they normally return at once and are not bounded by
	// the start context. If a slow read pushes the start past its
	// budget after a service failure, the error stays a service failure
	// (TestOpenBaoStart_ServiceFailureIdentitySurvivesLaterFailures).
	assert.LessOrEqual(t, b.readyTimeout+time.Duration(b.tunnelAttempts)*b.tunnelTimeout+openBaoTunnelServiceRetryDelay, openBaoStartTimeout,
		"the API wait, every tunnel attempt and the service-failure delay fit in the start budget (log reads excluded)")
	assert.Empty(t, b.Address())
}

func TestOpenBaoRunnerPolicy_ReadOnlyPrefix(t *testing.T) {
	assert.Equal(t, "path \"secret/data/fullsend-bt/*\" {\n  capabilities = [\"read\"]\n}\n", openBaoRunnerPolicy)
}

// openBaoStartCalls is the number of admin requests Start sends: JWT
// auth, its config, the runner policy, the audit device and the two
// audited headers.
const openBaoStartCalls = 6

// fakeBaoCall is one request the fake OpenBao API received.
type fakeBaoCall struct {
	Method string
	Path   string
	Token  string
	Body   map[string]any
}

// fakeBao is an httptest OpenBao API and a cloudflared metrics endpoint.
type fakeBao struct {
	api     *httptest.Server
	metrics *httptest.Server

	mu         sync.Mutex
	calls      []fakeBaoCall
	failPath   string
	tunnelHost string
}

func newFakeBao(t *testing.T) *fakeBao {
	t.Helper()
	f := &fakeBao{tunnelHost: "bao-test.trycloudflare.com"}
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sys/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.calls = append(f.calls, fakeBaoCall{Method: r.Method, Path: r.URL.Path, Token: r.Header.Get("X-Vault-Token"), Body: body})
		fail := f.failPath == r.URL.Path
		f.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied: echoed-secret"]}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(f.api.Close)
	f.metrics = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/quicktunnel":
			f.mu.Lock()
			host := f.tunnelHost
			f.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"hostname":%q}`, host)
		case "/ready":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.metrics.Close)
	return f
}

func (f *fakeBao) recorded() []fakeBaoCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeBaoCall(nil), f.calls...)
}

// fakePodman records podman invocations. failOn makes the first command
// whose arguments contain the substring fail with output.
type fakePodman struct {
	mu       sync.Mutex
	commands [][]string
	envs     [][]string
	failOn   string
	failOut  string
}

func (p *fakePodman) run(_ context.Context, extraEnv []string, name string, args ...string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cmd := append([]string{name}, args...)
	p.commands = append(p.commands, cmd)
	p.envs = append(p.envs, extraEnv)
	joined := strings.Join(cmd, " ")
	if p.failOn != "" && strings.Contains(joined, p.failOn) {
		p.failOn = ""
		return []byte(p.failOut), errors.New("exit status 125")
	}
	if len(args) > 0 && args[0] == "stats" {
		return []byte("12.5MB / 7.7GB\n"), nil
	}
	return nil, nil
}

func (p *fakePodman) joined() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.commands))
	for i, c := range p.commands {
		out[i] = strings.Join(c, " ")
	}
	return out
}

func newTestOpenBao(t *testing.T, f *fakeBao, p *fakePodman) (*openBao, *[]string) {
	t.Helper()
	ports := []int{serverPort(t, f.api), serverPort(t, f.metrics)}
	var logs []string
	var logMu sync.Mutex
	b := &openBao{
		logf: func(format string, args ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			logs = append(logs, fmt.Sprintf(format, args...))
		},
		run:        p.run,
		httpClient: &http.Client{Timeout: 5 * time.Second},
		freePort: func() (int, error) {
			if len(ports) == 0 {
				return 0, errors.New("no more ports")
			}
			port := ports[0]
			ports = ports[1:]
			return port, nil
		},
		readyTimeout:   5 * time.Second,
		pollInterval:   10 * time.Millisecond,
		now:            time.Now,
		tunnelAttempts: openBaoTunnelAttempts,
		tunnelTimeout:  5 * time.Second,
		sleep:          func(context.Context, time.Duration) error { return nil },
		lookupHost: func(context.Context, string) ([]string, error) {
			return []string{"192.0.2.1"}, nil
		},
	}
	return b, &logs
}

// recordSleeps replaces b's sleep with one that returns at once and
// records each requested delay.
func recordSleeps(b *openBao) *[]time.Duration {
	var mu sync.Mutex
	var sleeps []time.Duration
	b.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		sleeps = append(sleeps, d)
		return nil
	}
	return &sleeps
}

func TestSleepContext(t *testing.T) {
	require.NoError(t, sleepContext(context.Background(), time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, sleepContext(ctx, time.Minute), context.Canceled)
}

func TestOpenBaoStart_ConfiguresServerAndTunnel(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)

	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	assert.Equal(t, "https://bao-test.trycloudflare.com", b.Address())

	cmds := p.joined()
	require.GreaterOrEqual(t, len(cmds), 3)
	assert.Contains(t, cmds[0], "podman run -d --name "+b.containerName+" -e "+openBaoRootTokenEnv+" ")
	assert.Contains(t, cmds[0], fmt.Sprintf("127.0.0.1:%d:8200", serverPort(t, f.api)))
	assert.Contains(t, cmds[0], openBaoImage+" server -dev -dev-listen-address=0.0.0.0:8200")
	assert.NotContains(t, cmds[0], b.rootToken, "the root token must not be on a command line")
	assert.Equal(t, []string{openBaoRootTokenEnv + "=" + b.rootToken}, p.envs[0])
	assert.Contains(t, cmds[1], "--url http://127.0.0.1:")
	assert.Contains(t, cmds[1], cloudflaredImage)
	assert.Contains(t, cmds[2], "podman stats --no-stream")

	calls := f.recorded()
	require.Len(t, calls, openBaoStartCalls)
	for _, c := range calls {
		assert.Equal(t, b.rootToken, c.Token)
	}
	assert.Equal(t, "/v1/sys/auth/jwt", calls[0].Path)
	assert.Equal(t, "jwt", calls[0].Body["type"])
	assert.Equal(t, "/v1/auth/jwt/config", calls[1].Path)
	assert.Equal(t, githubActionsOIDCIssuer, calls[1].Body["oidc_discovery_url"])
	assert.Equal(t, githubActionsOIDCIssuer, calls[1].Body["bound_issuer"])
	assert.Equal(t, http.MethodPut, calls[2].Method)
	assert.Equal(t, "/v1/sys/policies/acl/"+openBaoPolicy, calls[2].Path)
	assert.Equal(t, openBaoRunnerPolicy, calls[2].Body["policy"])
	assert.Equal(t, "/v1/sys/audit/stdout", calls[3].Path)
	assert.Equal(t, "file", calls[3].Body["type"])
	assert.Equal(t, map[string]any{"file_path": "stdout"}, calls[3].Body["options"])
	assert.Equal(t, "/v1/sys/config/auditing/request-headers/traceparent", calls[4].Path)
	assert.Equal(t, false, calls[4].Body["hmac"])
	assert.Equal(t, "/v1/sys/config/auditing/request-headers/tracestate", calls[5].Path)
	assert.Equal(t, false, calls[5].Body["hmac"])

	require.NotEmpty(t, *logs)
	last := (*logs)[len(*logs)-1]
	assert.Contains(t, last, "startup ")
	assert.Contains(t, last, "memory 12.5MB / 7.7GB")
	assert.NotContains(t, strings.Join(*logs, "\n"), b.rootToken)
}

func TestOpenBaoAllowRepoAndPutSecret(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, _ := newTestOpenBao(t, f, p)
	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	ctx := context.Background()

	require.NoError(t, b.AllowRepo(ctx, "bt-org", "repo-b"))
	require.NoError(t, b.AllowRepo(ctx, "bt-org", "repo-a"))
	require.NoError(t, b.AllowRepo(ctx, "bt-org", "repo-b"))
	for _, bad := range [][2]string{{"", "r"}, {"o", ""}, {"o/x", "r"}, {"o", "r*"}} {
		require.Error(t, b.AllowRepo(ctx, bad[0], bad[1]), "%q/%q", bad[0], bad[1])
	}

	path, err := b.PutSecret(ctx, "scenario-1/traces", map[string]string{"value": "Authorization=Bearer%20synthetic"})
	require.NoError(t, err)
	assert.Equal(t, "secret/data/fullsend-bt/scenario-1/traces", path)
	for _, bad := range []string{"", "/x", "x/", "a/../b", ".", "a b", "a?b"} {
		_, err := b.PutSecret(ctx, bad, map[string]string{"value": "v"})
		require.Error(t, err, "name %q", bad)
	}
	_, err = b.PutSecret(ctx, "empty", nil)
	require.ErrorContains(t, err, "no fields")

	calls := f.recorded()[openBaoStartCalls:]
	require.Len(t, calls, 4)
	rolePath := "/v1/auth/jwt/role/" + vaultsecrets.DefaultRole
	last := calls[2]
	assert.Equal(t, rolePath, last.Path)
	assert.Equal(t, "jwt", last.Body["role_type"])
	assert.Equal(t, "repository", last.Body["user_claim"])
	assert.Equal(t, []any{vaultsecrets.DefaultAudience}, last.Body["bound_audiences"])
	assert.Equal(t, map[string]any{"repository": []any{"bt-org/repo-a", "bt-org/repo-b"}}, last.Body["bound_claims"])
	assert.Equal(t, []any{openBaoPolicy}, last.Body["token_policies"])
	assert.Equal(t, map[string]any{"repository": []any{"bt-org/repo-b"}}, calls[0].Body["bound_claims"])

	secret := calls[3]
	assert.Equal(t, "/v1/secret/data/fullsend-bt/scenario-1/traces", secret.Path)
	assert.Equal(t, map[string]any{"data": map[string]any{"value": "Authorization=Bearer%20synthetic"}}, secret.Body)
	assert.Equal(t, b.rootToken, secret.Token)
}

func TestOpenBaoAllowRepo_FailureKeepsBoundRepos(t *testing.T) {
	f := newFakeBao(t)
	b, _ := newTestOpenBao(t, f, &fakePodman{})
	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })

	require.NoError(t, b.AllowRepo(context.Background(), "o", "a"))
	f.mu.Lock()
	f.failPath = "/v1/auth/jwt/role/" + vaultsecrets.DefaultRole
	f.mu.Unlock()
	err := b.AllowRepo(context.Background(), "o", "b")
	require.ErrorContains(t, err, "HTTP 403")
	assert.NotContains(t, err.Error(), "echoed-secret", "response bodies must stay out of errors")
	assert.Equal(t, []string{"o/a"}, b.repos)
}

func TestOpenBaoStart_FailureCleansUp(t *testing.T) {
	t.Run("container start", func(t *testing.T) {
		f := newFakeBao(t)
		p := &fakePodman{failOn: "server -dev", failOut: "image pull failed"}
		b, _ := newTestOpenBao(t, f, p)
		err := b.Start(context.Background())
		require.ErrorContains(t, err, "starting OpenBao container")
		require.ErrorContains(t, err, "image pull failed")
		cmds := p.joined()
		assert.Contains(t, cmds, "podman rm -f "+b.containerName)
		assert.False(t, b.containerUp)
		assert.Empty(t, b.rootToken)
	})
	t.Run("configuration", func(t *testing.T) {
		f := newFakeBao(t)
		f.failPath = "/v1/auth/jwt/config"
		p := &fakePodman{}
		b, _ := newTestOpenBao(t, f, p)
		err := b.Start(context.Background())
		require.ErrorContains(t, err, "configuring JWT auth")
		cmds := p.joined()
		assert.Contains(t, cmds, "podman rm -f "+b.containerName)
		for _, c := range cmds {
			assert.NotContains(t, c, cloudflaredImage, "no tunnel before the server is configured")
		}
	})
	t.Run("unexpected tunnel host", func(t *testing.T) {
		f := newFakeBao(t)
		f.tunnelHost = "evil.example.com"
		p := &fakePodman{}
		b, _ := newTestOpenBao(t, f, p)
		err := b.Start(context.Background())
		require.ErrorContains(t, err, "unexpected tunnel hostname")
		cmds := p.joined()
		assert.Equal(t, 1, countContaining(cmds, cloudflaredImage), "an unexpected hostname is not retried")
		assert.Contains(t, cmds, "podman rm -f "+b.tunnelName)
		assert.Contains(t, cmds, "podman rm -f "+b.containerName)
		assert.Empty(t, b.Address())
	})
	t.Run("port allocation", func(t *testing.T) {
		f := newFakeBao(t)
		p := &fakePodman{}
		b, _ := newTestOpenBao(t, f, p)
		same := serverPort(t, f.api)
		b.freePort = func() (int, error) { return same, nil }
		require.ErrorContains(t, b.Start(context.Background()), "got the API port")
		assert.Empty(t, p.joined())
	})
}

func TestOpenBaoStop_RetriesAndIsIdempotent(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, _ := newTestOpenBao(t, f, p)
	require.NoError(t, b.Start(context.Background()))

	p.mu.Lock()
	p.failOn = "rm -f " + b.containerName
	p.failOut = "storage busy"
	p.mu.Unlock()
	err := b.Stop(context.Background())
	require.ErrorContains(t, err, "storage busy")
	assert.False(t, b.tunnelUp)
	assert.True(t, b.containerUp)
	assert.NotEmpty(t, b.rootToken)

	require.NoError(t, b.Stop(context.Background()))
	assert.False(t, b.containerUp)
	assert.Empty(t, b.rootToken)
	n := len(p.joined())
	require.NoError(t, b.Stop(context.Background()))
	assert.Len(t, p.joined(), n, "a completed Stop runs nothing again")
}

func TestOpenBaoStop_MissingContainerIsNotAnError(t *testing.T) {
	p := &fakePodman{}
	b := &openBao{run: func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		_, _ = p.run(ctx, env, name, args...)
		return []byte("Error: no such container bt-openbao-x"), errors.New("exit status 1")
	}, containerName: "bt-openbao-x", containerUp: true}
	require.NoError(t, b.Stop(context.Background()))
	assert.Equal(t, []string{"podman stop --time 10 bt-openbao-x", "podman rm -f bt-openbao-x"}, p.joined())
}

func TestOpenBaoPoll_Timeout(t *testing.T) {
	b := &openBao{pollInterval: 5 * time.Millisecond}
	err := b.poll(context.Background(), "thing", 30*time.Millisecond, func() (bool, error) { return false, nil })
	require.ErrorIs(t, err, errOpenBaoPollTimeout)
	require.EqualError(t, err, "timed out after 30ms waiting for thing")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = b.poll(ctx, "thing", time.Minute, func() (bool, error) { return false, nil })
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, errOpenBaoPollTimeout)
}

// countContaining counts the commands that contain sub.
func countContaining(cmds []string, sub string) int {
	n := 0
	for _, c := range cmds {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

// newStalledTunnelBao returns a server whose quick tunnels report no
// hostname until the readyOn-th tunnel container starts (never when
// readyOn is 0). Reading a tunnel's output returns a line naming the
// tunnel container that last started.
func newStalledTunnelBao(t *testing.T, readyOn int) (*openBao, *fakePodman, *[]string) {
	t.Helper()
	f := newFakeBao(t)
	f.tunnelHost = ""
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	b.tunnelTimeout = 100 * time.Millisecond
	tunnels := 0
	b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		out, err := p.run(ctx, env, name, args...)
		joined := strings.Join(args, " ")
		switch {
		case err == nil && strings.Contains(joined, cloudflaredImage):
			tunnels++
			if tunnels == readyOn {
				f.mu.Lock()
				f.tunnelHost = fmt.Sprintf("bao-try%d.trycloudflare.com", tunnels)
				f.mu.Unlock()
			}
		case err == nil && strings.HasPrefix(joined, "logs --tail"):
			return fmt.Appendf(nil, "ERR failed to request quick tunnel (tunnel %d)\n", tunnels), nil
		}
		return out, err
	}
	return b, p, logs
}

func TestOpenBaoStart_RetriesStalledTunnel(t *testing.T) {
	b, p, logs := newStalledTunnelBao(t, 2)
	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	assert.Equal(t, "https://bao-try2.trycloudflare.com", b.Address(), "the address uses the second tunnel")
	assert.True(t, b.tunnelUp)

	cmds := p.joined()
	assert.Equal(t, 2, countContaining(cmds, cloudflaredImage))
	assert.Positive(t, countContaining(cmds, "podman logs --tail "+cloudflaredScanLines+" "+b.tunnelName),
		"the stalled tunnel's output is checked for a rate limit while waiting")
	logIdx := slices.Index(cmds, "podman logs --tail 50 "+b.tunnelName)
	rmIdx := slices.Index(cmds, "podman rm -f "+b.tunnelName)
	secondIdx := slices.IndexFunc(cmds[rmIdx+1:], func(c string) bool { return strings.Contains(c, cloudflaredImage) })
	require.NotEqual(t, -1, logIdx)
	require.NotEqual(t, -1, rmIdx)
	assert.Less(t, logIdx, rmIdx, "the stalled tunnel's output is read before it is removed")
	assert.NotEqual(t, -1, secondIdx, "the new tunnel starts after the stalled one is removed")

	joined := strings.Join(*logs, "\n")
	assert.Contains(t, joined, b.tunnelName+" output after attempt 1 of 3:\nERR failed to request quick tunnel (tunnel 1)")
	assert.Contains(t, joined, "attempt 1 of 3 failed: timed out after 100ms waiting for cloudflared quick tunnel; retrying with a new tunnel")
	assert.NotContains(t, joined, b.rootToken)
}

func TestOpenBaoStart_WaitsForTunnelHostToResolve(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, _ := newTestOpenBao(t, f, p)
	r := &flakyResolver{failures: 3}
	b.lookupHost = r.lookup

	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	assert.Len(t, r.calls(), 4, "the address is used only once the tunnel host resolves")
	assert.Equal(t, 1, countContaining(p.joined(), cloudflaredImage))
}

func TestOpenBaoStart_ReplacesTunnelWhoseHostNeverResolves(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	b.tunnelTimeout = 100 * time.Millisecond
	r := &flakyResolver{failures: 1 << 30}
	b.lookupHost = r.lookup

	err := b.Start(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, errOpenBaoPollTimeout)
	var infra *behaviourfail.InfraError
	require.ErrorAs(t, err, &infra, "an unresolved tunnel host is an infrastructure failure")
	assert.Equal(t, quickTunnelUnresolvedReason, infra.Reason)
	assert.Contains(t, err.Error(), "last lookup:")
	assert.Equal(t, openBaoTunnelAttempts, countContaining(p.joined(), cloudflaredImage),
		"the tunnel is replaced until the attempts run out")
	assert.Contains(t, strings.Join(*logs, "\n"), "retrying with a new tunnel")
	assert.Empty(t, b.Address())
}

func TestOpenBaoStart_UsesSystemResolverWhenNameserversUnreachable(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	b.lookupHost = func(context.Context, string) ([]string, error) {
		return nil, fmt.Errorf("nameserver: %w", errNameserversUnreachable)
	}
	var fallbackHosts []string
	b.systemLookupHost = func(_ context.Context, host string) ([]string, error) {
		fallbackHosts = append(fallbackHosts, host)
		return []string{"192.0.2.1"}, nil
	}

	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	assert.Len(t, fallbackHosts, 1)
	assert.Contains(t, strings.Join(*logs, "\n"), "[openbao] cannot reach the trycloudflare.com nameservers")
}

func TestOpenBaoStart_TunnelAttemptsExhausted(t *testing.T) {
	b, p, logs := newStalledTunnelBao(t, 0)
	b.tunnelAttempts = 2
	p.failOn = "logs --tail " + openBaoTunnelLogLines
	p.failOut = "storage busy"
	err := b.Start(context.Background())
	require.ErrorIs(t, err, errOpenBaoPollTimeout)
	require.EqualError(t, err, "timed out after 100ms waiting for cloudflared quick tunnel (2 attempts)")

	cmds := p.joined()
	assert.Equal(t, 2, countContaining(cmds, cloudflaredImage))
	assert.Equal(t, 2, countContaining(cmds, "podman logs --tail 50 "+b.tunnelName))
	assert.Equal(t, 2, countContaining(cmds, "podman rm -f "+b.tunnelName), "removed between attempts and at cleanup")
	assert.Contains(t, cmds, "podman rm -f "+b.containerName)
	assert.False(t, b.tunnelUp)
	assert.False(t, b.containerUp)
	assert.Empty(t, b.Address())

	joined := strings.Join(*logs, "\n")
	assert.Contains(t, joined, "reading "+b.tunnelName+" output after attempt 1 of 2: exit status 125")
	assert.Contains(t, joined, b.tunnelName+" output after attempt 2 of 2:\nERR failed to request quick tunnel (tunnel 2)")
}

func TestOpenBaoStart_StalledTunnelKeepsAllAttempts(t *testing.T) {
	b, p, _ := newStalledTunnelBao(t, 0)
	sleeps := recordSleeps(b)
	err := b.Start(context.Background())
	require.ErrorIs(t, err, errOpenBaoPollTimeout)
	require.EqualError(t, err, fmt.Sprintf("timed out after 100ms waiting for cloudflared quick tunnel (%d attempts)", openBaoTunnelAttempts))
	assert.False(t, behaviourfail.Is(err), "a stall is not a quick-tunnel service failure")
	assert.Equal(t, openBaoTunnelAttempts, countContaining(p.joined(), cloudflaredImage),
		"a stall without a service-failure line makes every attempt")
	assert.Empty(t, *sleeps, "stalls are retried without the service-failure delay")
}

// quickTunnelRateLimitLine is the line cloudflared logs when Cloudflare
// rate-limits quick tunnels.
const quickTunnelRateLimitLine = "2026-12-09T10:00:01Z ERR Error unmarshaling QuickTunnel response: error code: 1015"

// quickTunnelNoIDLine is the line cloudflared logs when the quick-tunnel
// service returns no tunnel ID.
const quickTunnelNoIDLine = "failed to parse quick Tunnel ID: invalid UUID length: 0"

// newRateLimitedTunnelBao returns a server whose quick tunnels never
// report a hostname and whose output shows Cloudflare's 1015 rate limit.
// The poll interval and tunnel timeout are long, so a Start that waits
// for either is easy to tell from one that stops at once.
func newRateLimitedTunnelBao(t *testing.T) (*openBao, *fakePodman, *[]string) {
	t.Helper()
	return newFailedTunnelBao(t, quickTunnelRateLimitLine)
}

// newFailedTunnelBao is newRateLimitedTunnelBao with failureLine in
// place of the 1015 line.
func newFailedTunnelBao(t *testing.T, failureLine string) (*openBao, *fakePodman, *[]string) {
	t.Helper()
	f := newFakeBao(t)
	f.tunnelHost = ""
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	b.pollInterval = time.Minute
	b.tunnelTimeout = 10 * time.Minute
	b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		out, err := p.run(ctx, env, name, args...)
		if err == nil && strings.HasPrefix(strings.Join(args, " "), "logs --tail") {
			return []byte("INF Requesting new quick Tunnel on trycloudflare.com...\n" + failureLine + "\n"), nil
		}
		return out, err
	}
	return b, p, logs
}

// StartRateLimitedOpenBaoForTest runs the real Start against a quick
// tunnel that Cloudflare rate-limited and returns its error, for the
// classification test in the external test package.
func StartRateLimitedOpenBaoForTest(t *testing.T) error {
	t.Helper()
	b, _, _ := newRateLimitedTunnelBao(t)
	return b.Start(context.Background())
}

func TestOpenBaoStart_RateLimitedTunnelRetriesOnce(t *testing.T) {
	b, p, logs := newRateLimitedTunnelBao(t)
	sleeps := recordSleeps(b)
	started := time.Now()
	err := b.Start(context.Background())
	assert.Less(t, time.Since(started), b.pollInterval, "Start waits for neither a poll interval nor the tunnel timeout")

	require.Error(t, err)
	assert.True(t, behaviourfail.Is(err), "a rate-limited tunnel is an infrastructure failure")
	var infra *behaviourfail.InfraError
	require.ErrorAs(t, err, &infra)
	assert.Equal(t, quickTunnelRateLimitReason, infra.Reason)
	assert.NotErrorIs(t, err, errOpenBaoPollTimeout)
	assert.Contains(t, err.Error(), "rate-limited by Cloudflare")
	assert.Contains(t, err.Error(), "cloudflared logged: "+quickTunnelRateLimitLine)

	cmds := p.joined()
	assert.Equal(t, 2, countContaining(cmds, cloudflaredImage), "a rate-limited tunnel is replaced once, not more")
	assert.Equal(t, []time.Duration{openBaoTunnelServiceRetryDelay}, *sleeps, "one delay before the replacement tunnel")
	assert.Equal(t, 2, countContaining(cmds, "podman logs --tail "+openBaoTunnelLogLines+" "+b.tunnelName),
		"each tunnel's output is logged once")
	assert.Equal(t, 2, countContaining(cmds, "podman rm -f "+b.tunnelName), "removed before the retry and at cleanup")
	assert.Contains(t, cmds, "podman rm -f "+b.containerName)
	assert.False(t, b.tunnelUp)
	assert.False(t, b.containerUp)
	assert.Empty(t, b.Address())

	joined := strings.Join(*logs, "\n")
	assert.Equal(t, 3, strings.Count(joined, quickTunnelRateLimitLine),
		"each tunnel's output is logged once, and the retry message quotes the first failure")
	assert.Contains(t, joined, b.tunnelName+" output after attempt 1 of 3:\n")
	assert.Contains(t, joined, b.tunnelName+" output after attempt 2 of 3:\n")
	assert.Equal(t, 1, strings.Count(joined, "replacing the tunnel once after 15s"))
	assert.NotContains(t, joined, "retrying with a new tunnel", "the stall message is not used for a service failure")
}

func TestOpenBaoStart_NoTunnelIDRetriesOnce(t *testing.T) {
	b, p, logs := newFailedTunnelBao(t, quickTunnelNoIDLine)
	sleeps := recordSleeps(b)
	err := b.Start(context.Background())

	require.Error(t, err)
	assert.True(t, behaviourfail.Is(err), "a quick tunnel without an ID is an infrastructure failure")
	var infra *behaviourfail.InfraError
	require.ErrorAs(t, err, &infra)
	assert.Equal(t, quickTunnelNoIDReason, infra.Reason)
	assert.NotErrorIs(t, err, errOpenBaoPollTimeout)
	assert.Contains(t, err.Error(), "got no tunnel ID from the quick-tunnel service")
	assert.Contains(t, err.Error(), "cloudflared logged: "+quickTunnelNoIDLine)

	cmds := p.joined()
	assert.Equal(t, 2, countContaining(cmds, cloudflaredImage), "a quick tunnel without an ID is replaced once, not more")
	assert.Len(t, *sleeps, 1)
	assert.False(t, b.tunnelUp)

	joined := strings.Join(*logs, "\n")
	assert.Equal(t, 3, strings.Count(joined, quickTunnelNoIDLine),
		"each tunnel's output is logged once, and the retry message quotes the first failure")
}

func TestOpenBaoStart_ServiceFailureOnLastAttemptIsNotRetried(t *testing.T) {
	b, p, _ := newRateLimitedTunnelBao(t)
	b.tunnelAttempts = 1
	sleeps := recordSleeps(b)
	err := b.Start(context.Background())
	require.Error(t, err)
	assert.True(t, behaviourfail.Is(err))
	assert.Equal(t, 1, countContaining(p.joined(), cloudflaredImage), "the replacement tunnel needs an attempt left")
	assert.Empty(t, *sleeps)
}

func TestOpenBaoStart_ServiceFailureThenReadyTunnel(t *testing.T) {
	f := newFakeBao(t)
	f.tunnelHost = ""
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	sleeps := recordSleeps(b)
	tunnels := 0
	b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		out, err := p.run(ctx, env, name, args...)
		joined := strings.Join(args, " ")
		switch {
		case err == nil && strings.Contains(joined, cloudflaredImage):
			tunnels++
			if tunnels == 2 {
				f.mu.Lock()
				f.tunnelHost = "bao-retry.trycloudflare.com"
				f.mu.Unlock()
			}
		case err == nil && strings.HasPrefix(joined, "logs --tail") && tunnels == 1:
			return []byte(quickTunnelRateLimitLine + "\n"), nil
		}
		return out, err
	}

	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	assert.Equal(t, "https://bao-retry.trycloudflare.com", b.Address(), "the address uses the replacement tunnel")
	assert.True(t, b.tunnelUp)
	assert.Equal(t, []time.Duration{openBaoTunnelServiceRetryDelay}, *sleeps, "exactly one delay")

	cmds := p.joined()
	assert.Equal(t, 2, countContaining(cmds, cloudflaredImage))
	rmIdx := slices.Index(cmds, "podman rm -f "+b.tunnelName)
	require.NotEqual(t, -1, rmIdx)
	assert.NotEqual(t, -1, slices.IndexFunc(cmds[rmIdx+1:], func(c string) bool { return strings.Contains(c, cloudflaredImage) }),
		"the replacement tunnel starts after the failed one is removed")
	assert.Equal(t, 2, strings.Count(strings.Join(*logs, "\n"), quickTunnelRateLimitLine),
		"the failed tunnel's output and the retry message")
}

func TestOpenBaoStart_ServiceRetryDelayCanceled(t *testing.T) {
	b, p, _ := newRateLimitedTunnelBao(t)
	b.sleep = func(context.Context, time.Duration) error { return context.Canceled }
	err := b.Start(context.Background())
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "waiting to retry the quick tunnel")
	assert.Equal(t, 1, countContaining(p.joined(), cloudflaredImage))
	assert.False(t, b.containerUp)
}

func TestQuickTunnelServiceUnavailable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
		ok   bool
	}{
		{behaviourfail.Mark(errors.New("x"), quickTunnelRateLimitReason), "rate limited", true},
		{fmt.Errorf("starting: %w", behaviourfail.Mark(errors.New("x"), quickTunnelNoIDReason)), "no tunnel ID", true},
		{behaviourfail.Mark(errors.New("x"), "setup: repo never visible"), "", false},
		{errors.New("plain"), "", false},
		{nil, "", false},
	} {
		got, ok := quickTunnelServiceUnavailable(tc.err)
		assert.Equal(t, tc.want, got, "%v", tc.err)
		assert.Equal(t, tc.ok, ok, "%v", tc.err)
	}
}

// startVaultServerTunnelDown runs StartVaultServer in GitHub Actions
// with podman, BEHAVIOUR_OPENBAO set to mode, against quick tunnels that
// Cloudflare always rate-limits. serverRemovalFailures is how many times
// removing the OpenBao container fails: 0 never, -1 every time. It
// returns the server's handle and the annotation output alongside
// StartVaultServer's results.
func startVaultServerTunnelDown(t *testing.T, mode string, serverRemovalFailures int) (*openBao, *fakePodman, string, VaultServer, string, error) {
	t.Helper()
	prevEnv, prevLook, prevNew, prevOut := getenvFunc, lookPathFunc, newOpenBaoFunc, annotationOut
	t.Cleanup(func() { getenvFunc, lookPathFunc, newOpenBaoFunc, annotationOut = prevEnv, prevLook, prevNew, prevOut })
	getenvFunc = func(k string) string {
		switch k {
		case "GITHUB_ACTIONS":
			return "true"
		case envOpenBao:
			return mode
		}
		return ""
	}
	lookPathFunc = func(string) (string, error) { return "/usr/bin/podman", nil }
	var out strings.Builder
	annotationOut = &out
	b, p, _ := newRateLimitedTunnelBao(t)
	if serverRemovalFailures != 0 {
		run := b.run
		b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
			if strings.Join(args, " ") == "rm -f "+b.containerName && serverRemovalFailures != 0 {
				if serverRemovalFailures > 0 {
					serverRemovalFailures--
				}
				_, _ = p.run(ctx, env, name, args...)
				return []byte("storage busy"), errors.New("exit status 1")
			}
			return run(ctx, env, name, args...)
		}
	}
	newOpenBaoFunc = func(func(string, ...any)) *openBao { return b }
	server, skip, err := StartVaultServer(t.Logf)
	return b, p, out.String(), server, skip, err
}

// StartVaultServerTunnelDownForTest runs StartVaultServer with
// BEHAVIOUR_OPENBAO set to mode against quick tunnels Cloudflare always
// rate-limits, for the classification test in the external test
// package.
func StartVaultServerTunnelDownForTest(t *testing.T, mode string) (VaultServer, string, error) {
	t.Helper()
	_, _, _, server, skip, err := startVaultServerTunnelDown(t, mode, 0)
	return server, skip, err
}

func TestStartVaultServer_TunnelServiceDown(t *testing.T) {
	t.Run("auto mode skips", func(t *testing.T) {
		b, p, annotations, server, skip, err := startVaultServerTunnelDown(t, "", 0)
		require.NoError(t, err)
		assert.Nil(t, server)
		assert.Equal(t, "the Cloudflare quick-tunnel service is unavailable from this runner (rate limited); Vault scenarios skipped", skip)
		assert.False(t, b.containerUp, "the OpenBao container is removed")
		assert.False(t, b.tunnelUp, "the tunnel container is removed")
		cmds := p.joined()
		assert.Contains(t, cmds, "podman rm -f "+b.containerName)
		assert.Equal(t, 2, countContaining(cmds, cloudflaredImage))

		assert.Equal(t, 1, strings.Count(annotations, "::warning"), "the annotation is printed once")
		assert.Contains(t, annotations, "\n::warning title=Vault scenarios skipped::"+skip+"\n",
			"the annotation is on a line of its own")
	})
	t.Run("auto mode skips when the cleanup retry succeeds", func(t *testing.T) {
		b, p, annotations, server, skip, err := startVaultServerTunnelDown(t, "", 1)
		require.NoError(t, err)
		assert.Nil(t, server)
		assert.NotEmpty(t, skip)
		assert.False(t, b.cleanupPending(), "the retried Stop removed every container")
		assert.Equal(t, 2, countContaining(p.joined(), "podman rm -f "+b.containerName),
			"Start's cleanup failed once, the skip's Stop removed it")
		assert.Equal(t, 1, strings.Count(annotations, "::warning"))
	})
	t.Run("auto mode keeps the handle when cleanup fails", func(t *testing.T) {
		b, _, annotations, server, skip, err := startVaultServerTunnelDown(t, "", -1)
		require.Error(t, err)
		assert.True(t, behaviourfail.Is(err))
		assert.Empty(t, skip)
		require.NotNil(t, server, "containers remain, so the handle is kept for a later Stop")
		assert.True(t, b.cleanupPending())
		assert.Empty(t, annotations, "no skip, no annotation")
	})
	t.Run("required mode fails", func(t *testing.T) {
		b, _, annotations, server, skip, err := startVaultServerTunnelDown(t, "true", 0)
		require.Error(t, err)
		assert.Nil(t, server)
		assert.Empty(t, skip)
		var infra *behaviourfail.InfraError
		require.ErrorAs(t, err, &infra)
		assert.Equal(t, quickTunnelRateLimitReason, infra.Reason)
		assert.Contains(t, err.Error(), "starting OpenBao: ")
		assert.False(t, b.containerUp)
		assert.Empty(t, annotations)
	})
}

func TestQuickTunnelServiceFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		line, failure, reason string
	}{
		"rate limit":   {quickTunnelRateLimitLine, "rate-limited by Cloudflare", quickTunnelRateLimitReason},
		"no tunnel ID": {quickTunnelNoIDLine, "got no tunnel ID from the quick-tunnel service", quickTunnelNoIDReason},
	} {
		t.Run(name, func(t *testing.T) {
			logged := "INF Requesting new quick Tunnel on trycloudflare.com...\n" + tc.line + "\n"
			run := func(context.Context, []string, string, ...string) ([]byte, error) {
				return []byte(logged), nil
			}
			out, err := quickTunnelServiceFailed(context.Background(), run, "bt-tunnel")
			require.Error(t, err)
			assert.Equal(t, logged, string(out))
			var infra *behaviourfail.InfraError
			require.ErrorAs(t, err, &infra)
			assert.Equal(t, tc.reason, infra.Reason)
			assert.Contains(t, err.Error(), "cloudflared quick tunnel "+tc.failure+", not retrying; cloudflared logged: "+tc.line)
		})
	}
	t.Run("output without a service failure", func(t *testing.T) {
		run := func(context.Context, []string, string, ...string) ([]byte, error) {
			return []byte("ERR failed to request quick tunnel: error code: 1033\nERR failed to parse response\n"), nil
		}
		out, err := quickTunnelServiceFailed(context.Background(), run, "bt-tunnel")
		require.NoError(t, err)
		assert.Contains(t, string(out), "1033")
	})
	t.Run("unreadable output", func(t *testing.T) {
		var got []string
		run := func(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
			got = append([]string{name}, args...)
			return []byte(quickTunnelRateLimitLine), errors.New("exit status 125")
		}
		out, err := quickTunnelServiceFailed(context.Background(), run, "bt-tunnel")
		require.NoError(t, err, "a failed read leaves the wait to its timeout")
		assert.Nil(t, out)
		assert.Equal(t, []string{"podman", "logs", "--tail", cloudflaredScanLines, "bt-tunnel"}, got)
	})
}

// newServiceFailureThenStallBao returns a server whose first tunnel is
// rate-limited and whose replacement tunnels stall, and the delays its
// Start requests.
func newServiceFailureThenStallBao(t *testing.T) (*openBao, *fakePodman, *[]time.Duration) {
	t.Helper()
	b, p, _ := newStalledTunnelBao(t, 0)
	sleeps := recordSleeps(b)
	run := b.run
	tunnels := 0
	b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, cloudflaredImage) {
			tunnels++
		}
		if tunnels == 1 && strings.HasPrefix(joined, "logs --tail") {
			_, _ = p.run(ctx, env, name, args...)
			return []byte(quickTunnelRateLimitLine + "\n"), nil
		}
		return run(ctx, env, name, args...)
	}
	return b, p, sleeps
}

// newServiceFailureThenRemovalFailureBao returns a server whose first
// tunnel is rate-limited and cannot be removed before the retry.
func newServiceFailureThenRemovalFailureBao(t *testing.T) (*openBao, *fakePodman) {
	t.Helper()
	b, p, _ := newRateLimitedTunnelBao(t)
	recordSleeps(b)
	p.failOn = "rm -f bt-openbao-tunnel-"
	p.failOut = "storage busy"
	return b, p
}

// StartOpenBaoAfterServiceFailureForTest runs the real Start where the
// first quick tunnel is rate-limited and the retry then fails another
// way ("stall" or "removal"), for the classification test in the
// external test package.
func StartOpenBaoAfterServiceFailureForTest(t *testing.T, then string) error {
	t.Helper()
	switch then {
	case "stall":
		b, _, _ := newServiceFailureThenStallBao(t)
		return b.Start(context.Background())
	case "removal":
		b, _ := newServiceFailureThenRemovalFailureBao(t)
		return b.Start(context.Background())
	}
	t.Fatalf("unknown follow-up failure %q", then)
	return nil
}

// TestOpenBaoStart_ServiceFailureIdentitySurvivesLaterFailures pins that
// once a service failure was retried, a later failure of another kind
// is returned joined with it, so the start stays an infrastructure
// service failure (and a skip in auto mode).
func TestOpenBaoStart_ServiceFailureIdentitySurvivesLaterFailures(t *testing.T) {
	assertServiceFailure := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var infra *behaviourfail.InfraError
		require.ErrorAs(t, err, &infra)
		assert.Equal(t, quickTunnelRateLimitReason, infra.Reason)
		failure, ok := quickTunnelServiceUnavailable(fmt.Errorf("starting OpenBao: %w", err))
		assert.True(t, ok, "StartVaultServer still sees a quick-tunnel service failure")
		assert.Equal(t, "rate limited", failure)
		assert.Contains(t, err.Error(), "after an earlier quick-tunnel service failure")
	}

	t.Run("replacement tunnels stall", func(t *testing.T) {
		b, p, sleeps := newServiceFailureThenStallBao(t)
		err := b.Start(context.Background())
		assertServiceFailure(t, err)
		assert.ErrorIs(t, err, errOpenBaoPollTimeout, "the last attempt's stall is kept too")
		assert.Equal(t, 3, countContaining(p.joined(), cloudflaredImage), "the stalls still use every attempt")
		assert.Len(t, *sleeps, 1, "only the service failure is delayed")
	})

	t.Run("removing the failed tunnel fails", func(t *testing.T) {
		b, p := newServiceFailureThenRemovalFailureBao(t)
		err := b.Start(context.Background())
		assertServiceFailure(t, err)
		require.ErrorContains(t, err, "removing stalled tunnel container "+b.tunnelName)
		assert.Equal(t, 1, countContaining(p.joined(), cloudflaredImage))
	})
}

func TestOpenBaoStart_StalledTunnelRemovalFailure(t *testing.T) {
	b, p, _ := newStalledTunnelBao(t, 2)
	p.failOn = "rm -f bt-openbao-tunnel-"
	p.failOut = "storage busy"
	err := b.Start(context.Background())
	require.ErrorContains(t, err, "removing stalled tunnel container "+b.tunnelName)
	require.ErrorContains(t, err, "storage busy")

	cmds := p.joined()
	assert.Equal(t, 1, countContaining(cmds, cloudflaredImage), "no new tunnel while the stalled one remains")
	assert.False(t, b.tunnelUp, "Start's cleanup removes the stalled tunnel")
	assert.False(t, b.containerUp)
}

func TestOpenBaoMemoryUsage_Unknown(t *testing.T) {
	b := &openBao{run: func(context.Context, []string, string, ...string) ([]byte, error) {
		return nil, errors.New("no stats")
	}}
	assert.Equal(t, "unknown", b.memoryUsage(context.Background()))
}

func TestOpenBaoStart_AuditFailureIsNotFatal(t *testing.T) {
	f := newFakeBao(t)
	f.failPath = "/v1/sys/audit/stdout"
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	require.NoError(t, b.Start(context.Background()))
	t.Cleanup(func() { _ = b.Stop(context.Background()) })
	joined := strings.Join(*logs, "\n")
	assert.Contains(t, joined, "WARNING: no audit log")
	assert.NotContains(t, joined, "echoed-secret", "response bodies are not logged")
	for _, c := range f.recorded() {
		assert.NotContains(t, c.Path, "/request-headers/", "headers are not audited without the device")
	}

	f2 := newFakeBao(t)
	f2.failPath = "/v1/sys/config/auditing/request-headers/tracestate"
	b2, logs2 := newTestOpenBao(t, f2, &fakePodman{})
	require.NoError(t, b2.Start(context.Background()))
	t.Cleanup(func() { _ = b2.Stop(context.Background()) })
	assert.Contains(t, strings.Join(*logs2, "\n"), "will not record the tracestate header")
}

func TestOpenBaoStop_SavesLogAndMeasurements(t *testing.T) {
	f := newFakeBao(t)
	p := &fakePodman{}
	b, logs := newTestOpenBao(t, f, p)
	b.artifactDir = t.TempDir()
	require.NoError(t, b.Start(context.Background()))
	token := b.rootToken
	b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "logs" {
			_, _ = p.run(ctx, env, name, args...)
			return []byte(`{"type":"request","request":{"headers":{"traceparent":["00-abc-def-01"]}},"token":"` + token + `"}` + "\n"), nil
		}
		return p.run(ctx, env, name, args...)
	}
	require.NoError(t, b.Stop(context.Background()))

	dir := filepath.Join(b.artifactDir, openBaoArtifactSubdir, b.containerName)
	logData, err := os.ReadFile(filepath.Join(dir, "openbao.log"))
	require.NoError(t, err)
	assert.Contains(t, string(logData), "00-abc-def-01")
	assert.NotContains(t, string(logData), token, "the root token is masked")

	var m openBaoMeasurements
	raw, err := os.ReadFile(filepath.Join(dir, "measurements.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, b.containerName, m.Container)
	assert.Equal(t, openBaoImage, m.Image)
	assert.Equal(t, "12.5MB / 7.7GB", m.MemoryAtStart)
	assert.Equal(t, "12.5MB / 7.7GB", m.MemoryAtStop)
	assert.GreaterOrEqual(t, m.StartupSeconds, 0.0)

	cmds := p.joined()
	logsIdx, rmIdx := -1, -1
	for i, c := range cmds {
		switch c {
		case "podman logs " + b.containerName:
			logsIdx = i
		case "podman rm -f " + b.containerName:
			rmIdx = i
		}
	}
	require.NotEqual(t, -1, logsIdx)
	assert.Less(t, logsIdx, rmIdx, "the log is read before the container is removed")
	assert.Contains(t, strings.Join(*logs, "\n"), "saved the "+b.containerName+" log and measurements")
}

func TestOpenBaoStop_LogReadFailureKeepsContainer(t *testing.T) {
	p := &fakePodman{failOn: "logs bt-openbao-x", failOut: "storage busy"}
	b := &openBao{run: p.run, containerName: "bt-openbao-x", containerUp: true, artifactDir: t.TempDir(), logf: t.Logf}
	require.ErrorContains(t, b.Stop(context.Background()), "reading bt-openbao-x log")
	assert.True(t, b.containerUp, "the container is kept so its log can be read on retry")
	require.NoError(t, b.Stop(context.Background()))
	assert.False(t, b.containerUp)

	leaky := &fakePodman{failOn: "logs bt-openbao-z", failOut: "startup: root token tok-secret-123"}
	lb := &openBao{run: leaky.run, containerName: "bt-openbao-z", containerUp: true, rootToken: "tok-secret-123", artifactDir: t.TempDir(), logf: t.Logf}
	err := lb.Stop(context.Background())
	require.ErrorContains(t, err, "reading bt-openbao-z log")
	assert.NotContains(t, err.Error(), "tok-secret-123", "the log output, which can hold the root token, is not in the error")

	gone := &openBao{run: func(context.Context, []string, string, ...string) ([]byte, error) {
		return []byte("Error: no such container bt-openbao-y"), errors.New("exit status 1")
	}, containerName: "bt-openbao-y", containerUp: true, artifactDir: t.TempDir(), logf: t.Logf}
	require.NoError(t, gone.Stop(context.Background()))
}
