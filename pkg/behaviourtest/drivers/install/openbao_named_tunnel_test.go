package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/security"
)

const (
	testCFZone        = "bt.example.test"
	testCFZoneID      = "zone-1"
	testCFAccountID   = "acct-0001"
	testCFTunnelID    = "tun-1"
	testCFRecordID    = "rec-1"
	testCFAPIToken    = "test-cf-api-token-value"
	testCFTunnelToken = "test-cf-connector-token-value"
)

// fakeCloudflare is an httptest Cloudflare API. Every request is
// appended to events as "METHOD path", shared with the podman fake so
// tests can check the order of API calls and container commands.
type fakeCloudflare struct {
	srv *httptest.Server

	mu     *sync.Mutex
	events *[]string
	bodies map[string]map[string]any
	auth   []string

	zones   []map[string]any
	records []map[string]any
	tunnels []map[string]any

	// fail maps "METHOD path" to the status the next matching request
	// gets; it is removed once used.
	fail map[string]int
}

func newFakeCloudflare(t *testing.T, mu *sync.Mutex, events *[]string) *fakeCloudflare {
	t.Helper()
	f := &fakeCloudflare{
		mu: mu, events: events,
		bodies: map[string]map[string]any{},
		fail:   map[string]int{},
		zones:  []map[string]any{{"id": testCFZoneID, "name": testCFZone, "account": map[string]any{"id": testCFAccountID}}},
	}
	acct := "/accounts/" + testCFAccountID + "/cfd_tunnel"
	dns := "/zones/" + testCFZoneID + "/dns_records"
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		*f.events = append(*f.events, key)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		if len(raw) > 0 {
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			f.bodies[key] = body
		}
		status, failing := f.fail[key]
		delete(f.fail, key)
		f.mu.Unlock()
		if failing {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":1000,"message":"simulated failure"}],"result":null}`)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		switch {
		case key == "GET /zones":
			cfResult(w, f.filterZones(r.URL.Query().Get("name")), 1)
		case key == "POST "+acct:
			cfResult(w, map[string]any{"id": testCFTunnelID}, 0)
		case key == "PUT "+acct+"/"+testCFTunnelID+"/configurations":
			cfResult(w, map[string]any{}, 0)
		case key == "POST "+dns:
			cfResult(w, map[string]any{"id": testCFRecordID}, 0)
		case key == "GET "+acct+"/"+testCFTunnelID+"/token":
			cfResult(w, testCFTunnelToken, 0)
		case key == "GET "+dns:
			cfPage(w, f.records, page)
		case key == "GET "+acct:
			cfPage(w, f.tunnels, page)
		case r.Method == http.MethodDelete:
			cfResult(w, map[string]any{"id": "deleted"}, 0)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"success":false,"errors":[{"code":7003,"message":"no route"}]}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCloudflare) filterZones(name string) []map[string]any {
	var out []map[string]any
	for _, z := range f.zones {
		if z["name"] == name {
			out = append(out, z)
		}
	}
	return out
}

// cfPage serves items two per page with the pagination fields the
// Cloudflare tunnel and DNS lists return (page, per_page, count and
// total_count, but no total_pages).
func cfPage(w http.ResponseWriter, items []map[string]any, page int) {
	if page < 1 {
		page = 1
	}
	start := min((page-1)*2, len(items))
	end := min(start+2, len(items))
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true, "errors": []any{}, "result": items[start:end],
		"result_info": map[string]any{"page": page, "per_page": 2, "count": end - start, "total_count": len(items)},
	})
}

func cfResult(w http.ResponseWriter, result any, totalPages int) {
	out := map[string]any{"success": true, "errors": []any{}, "result": result}
	if totalPages > 0 {
		out["result_info"] = map[string]any{"total_pages": totalPages}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeCloudflare) api() *cloudflareTunnelAPI {
	return &cloudflareTunnelAPI{httpClient: f.srv.Client(), baseURL: f.srv.URL, token: testCFAPIToken, zone: testCFZone}
}

func (f *fakeCloudflare) setFail(key string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[key] = status
}

func (f *fakeCloudflare) body(key string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[key]
}

// namedTunnelSetup is an OpenBao server wired to fake OpenBao,
// cloudflared metrics, podman and Cloudflare endpoints.
type namedTunnelSetup struct {
	b      *openBao
	cf     *fakeCloudflare
	p      *fakePodman
	logs   *[]string
	mu     *sync.Mutex
	events *[]string
}

func newNamedTunnelSetup(t *testing.T) *namedTunnelSetup {
	t.Helper()
	prev := getenvFunc
	t.Cleanup(func() { getenvFunc = prev })
	getenvFunc = func(k string) string {
		if k == "GITHUB_RUN_ID" {
			return "12345"
		}
		return ""
	}
	s := &namedTunnelSetup{mu: &sync.Mutex{}, events: &[]string{}}
	s.cf = newFakeCloudflare(t, s.mu, s.events)
	f := newFakeBao(t)
	s.p = &fakePodman{}
	s.b, s.logs = newTestOpenBao(t, f, s.p)
	s.b.cloudflare = s.cf.api()
	s.b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		s.mu.Lock()
		*s.events = append(*s.events, strings.Join(append([]string{name}, args...), " "))
		s.mu.Unlock()
		return s.p.run(ctx, env, name, args...)
	}
	return s
}

func (s *namedTunnelSetup) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(*s.events)
}

// cloudflareCalls keeps the Cloudflare API events, dropping the stale
// cleanup's list calls.
func cloudflareCalls(events []string) []string {
	var out []string
	for _, e := range events {
		if strings.HasPrefix(e, "podman ") || e == "GET /zones/"+testCFZoneID+"/dns_records" || e == "GET /accounts/"+testCFAccountID+"/cfd_tunnel" {
			continue
		}
		out = append(out, e)
	}
	return out
}

func indexOf(events []string, prefix string) int {
	return slices.IndexFunc(events, func(e string) bool { return strings.HasPrefix(e, prefix) })
}

func TestNewCloudflareTunnelAPI(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	assert.Nil(t, newCloudflareTunnelAPI(env(nil), http.DefaultClient), "unset: quick tunnel")
	assert.Nil(t, newCloudflareTunnelAPI(env(map[string]string{envCloudflareTunnelAPIToken: testCFAPIToken}), http.DefaultClient), "no zone: quick tunnel")
	assert.Nil(t, newCloudflareTunnelAPI(env(map[string]string{envCloudflareTunnelZone: testCFZone}), http.DefaultClient), "no token: quick tunnel")
	assert.Nil(t, newCloudflareTunnelAPI(env(map[string]string{envCloudflareTunnelAPIToken: " ", envCloudflareTunnelZone: testCFZone}), http.DefaultClient), "blank token: quick tunnel")

	c := newCloudflareTunnelAPI(env(map[string]string{envCloudflareTunnelAPIToken: " " + testCFAPIToken + "\n", envCloudflareTunnelZone: " BT.Example.Test. "}), http.DefaultClient)
	require.NotNil(t, c)
	assert.Equal(t, testCFAPIToken, c.token)
	assert.Equal(t, testCFZone, c.zone)
	assert.Equal(t, cloudflareAPIBaseURL, c.baseURL)
}

func TestCloudflareTunnelHalfConfigured(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	assert.Empty(t, cloudflareTunnelHalfConfigured(env(nil)))
	assert.Empty(t, cloudflareTunnelHalfConfigured(env(map[string]string{envCloudflareTunnelAPIToken: testCFAPIToken, envCloudflareTunnelZone: testCFZone})))
	assert.Equal(t, envCloudflareTunnelZone, cloudflareTunnelHalfConfigured(env(map[string]string{envCloudflareTunnelAPIToken: testCFAPIToken})))
	assert.Equal(t, envCloudflareTunnelAPIToken, cloudflareTunnelHalfConfigured(env(map[string]string{envCloudflareTunnelZone: testCFZone, envCloudflareTunnelAPIToken: " "})))
}

func TestNewOpenBao_SelectsNamedTunnelFromEnv(t *testing.T) {
	prev := getenvFunc
	t.Cleanup(func() { getenvFunc = prev })
	getenvFunc = func(string) string { return "" }
	assert.Nil(t, newOpenBao(t.Logf).cloudflare)

	getenvFunc = func(k string) string {
		return map[string]string{envCloudflareTunnelAPIToken: testCFAPIToken, envCloudflareTunnelZone: testCFZone}[k]
	}
	b := newOpenBao(t.Logf)
	require.NotNil(t, b.cloudflare)
	assert.Same(t, b.httpClient, b.cloudflare.httpClient)
}

func TestNamedTunnelRunID(t *testing.T) {
	for in, want := range map[string]string{"": "local", "12345": "12345", " 678 ": "678", "12a": "local", "../x": "local", strings.Repeat("1", 21): "local"} {
		assert.Equal(t, want, namedTunnelRunID(func(string) string { return in }), "GITHUB_RUN_ID %q", in)
	}
}

func TestOpenBaoStart_NamedTunnel(t *testing.T) {
	s := newNamedTunnelSetup(t)
	b := s.b
	require.NoError(t, b.Start(context.Background()))

	suffix := strings.TrimPrefix(b.containerName, "bt-openbao-")
	host := "bt-openbao-" + suffix + "." + testCFZone
	assert.Equal(t, "https://"+host, b.Address())
	assert.Equal(t, testCFTunnelID, b.namedTunnelID)
	assert.Equal(t, testCFRecordID, b.dnsRecordID)

	acct := "/accounts/" + testCFAccountID + "/cfd_tunnel"
	dns := "/zones/" + testCFZoneID + "/dns_records"
	assert.Equal(t, []string{
		"GET /zones",
		"POST " + acct,
		"PUT " + acct + "/" + testCFTunnelID + "/configurations",
		"POST " + dns,
		"GET " + acct + "/" + testCFTunnelID + "/token",
	}, cloudflareCalls(s.recorded()), "create tunnel, put ingress, create CNAME, get token, in order")
	events := s.recorded()
	assert.Less(t, indexOf(events, "GET "+dns), indexOf(events, "POST "+acct), "stale cleanup runs before the tunnel is created")
	assert.Less(t, indexOf(events, "GET "+acct+"/"+testCFTunnelID+"/token"), indexOf(events, "podman run -d --name "+b.tunnelName), "the connector starts after the token is read")

	s.cf.mu.Lock()
	for _, a := range s.cf.auth {
		assert.Equal(t, "Bearer "+testCFAPIToken, a)
	}
	s.cf.mu.Unlock()

	create := s.cf.body("POST " + acct)
	assert.Equal(t, "cloudflare", create["config_src"])
	assert.Equal(t, "bt-openbao-12345-"+suffix, create["name"])
	ingress := s.cf.body("PUT " + acct + "/" + testCFTunnelID + "/configurations")["config"].(map[string]any)["ingress"].([]any)
	require.Len(t, ingress, 2)
	assert.Equal(t, map[string]any{"hostname": host, "service": b.localURL}, ingress[0])
	assert.Equal(t, map[string]any{"service": "http_status:404"}, ingress[1])
	record := s.cf.body("POST " + dns)
	assert.Equal(t, "CNAME", record["type"])
	assert.Equal(t, host, record["name"])
	assert.Equal(t, testCFTunnelID+".cfargotunnel.com", record["content"])
	assert.Equal(t, true, record["proxied"])

	// The connector token reaches cloudflared through podman's
	// environment only, and both tokens are registered with the
	// redactor.
	i := slices.IndexFunc(s.p.joined(), func(c string) bool { return strings.Contains(c, cloudflaredImage) })
	require.GreaterOrEqual(t, i, 0)
	tunnelCmd := s.p.joined()[i]
	assert.Contains(t, tunnelCmd, "--network host -e "+namedTunnelTokenEnv+" "+cloudflaredImage+" tunnel --no-autoupdate --metrics 127.0.0.1:")
	assert.True(t, strings.HasSuffix(tunnelCmd, " run"), tunnelCmd)
	assert.NotContains(t, tunnelCmd, "--url", "a named tunnel does not request a quick tunnel")
	for _, c := range s.p.joined() {
		assert.NotContains(t, c, testCFTunnelToken, "the connector token must not be on a command line")
		assert.NotContains(t, c, testCFAPIToken)
	}
	assert.Equal(t, []string{namedTunnelTokenEnv + "=" + testCFTunnelToken}, s.p.envs[i])
	assert.Contains(t, security.RuntimeSecrets(), testCFTunnelToken)
	assert.Contains(t, security.RuntimeSecrets(), testCFAPIToken)
	assert.Contains(t, security.RuntimeSecrets(), testCFAccountID)
	logs := strings.Join(*s.logs, "\n")
	assert.NotContains(t, logs, testCFTunnelToken)
	assert.NotContains(t, logs, testCFAPIToken)

	// Stop: tunnel container, then the DNS record, then the tunnel, then
	// the server.
	before := len(s.recorded())
	require.NoError(t, b.Stop(context.Background()))
	stop := s.recorded()[before:]
	rmTunnel := indexOf(stop, "podman rm -f "+b.tunnelName)
	delDNS := indexOf(stop, "DELETE "+dns+"/"+testCFRecordID)
	delConns := indexOf(stop, "DELETE "+acct+"/"+testCFTunnelID+"/connections")
	delTunnel := slices.Index(stop, "DELETE "+acct+"/"+testCFTunnelID)
	stopServer := indexOf(stop, "podman stop --time 10 "+b.containerName)
	for _, idx := range []int{rmTunnel, delDNS, delConns, delTunnel, stopServer} {
		require.GreaterOrEqual(t, idx, 0, "stop events: %v", stop)
	}
	assert.Less(t, rmTunnel, delDNS)
	assert.Less(t, delDNS, delConns)
	assert.Less(t, delConns, delTunnel)
	assert.Less(t, delTunnel, stopServer)
	assert.Empty(t, b.namedTunnelID)
	assert.Empty(t, b.dnsRecordID)
	assert.False(t, b.cleanupPending())

	n := len(s.recorded())
	require.NoError(t, b.Stop(context.Background()))
	assert.Len(t, s.recorded(), n, "a completed Stop calls nothing again")
}

func TestOpenBaoStart_NamedTunnelFailureCleansUp(t *testing.T) {
	acct := "/accounts/" + testCFAccountID + "/cfd_tunnel"
	dns := "/zones/" + testCFZoneID + "/dns_records"
	tests := []struct {
		name       string
		failKey    string
		wantErr    string
		wantDNSDel bool
		wantTunDel bool
	}{
		{name: "zone lookup", failKey: "GET /zones", wantErr: "looking up zone"},
		{name: "tunnel creation", failKey: "POST " + acct, wantErr: "creating tunnel"},
		{name: "ingress", failKey: "PUT " + acct + "/" + testCFTunnelID + "/configurations", wantErr: "configuring tunnel ingress", wantTunDel: true},
		{name: "dns record", failKey: "POST " + dns, wantErr: "creating DNS record", wantTunDel: true},
		{name: "token", failKey: "GET " + acct + "/" + testCFTunnelID + "/token", wantErr: "reading tunnel token", wantDNSDel: true, wantTunDel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newNamedTunnelSetup(t)
			s.cf.setFail(tt.failKey, http.StatusBadRequest)
			err := s.b.Start(context.Background())
			require.ErrorContains(t, err, tt.wantErr)
			assert.False(t, behaviourfail.Is(err), "a 400 is not infrastructure")
			assert.NotContains(t, err.Error(), testCFAccountID, "errors name the operation, not the path")

			events := s.recorded()
			assert.Equal(t, tt.wantDNSDel, slices.Contains(events, "DELETE "+dns+"/"+testCFRecordID))
			assert.Equal(t, tt.wantTunDel, slices.Contains(events, "DELETE "+acct+"/"+testCFTunnelID))
			assert.Contains(t, events, "podman rm -f "+s.b.containerName)
			assert.Empty(t, s.b.namedTunnelID)
			assert.Empty(t, s.b.dnsRecordID)
			assert.False(t, s.b.cleanupPending())
			assert.Empty(t, s.b.Address())
		})
	}
}

func TestOpenBaoStart_NamedTunnelInvalidZone(t *testing.T) {
	s := newNamedTunnelSetup(t)
	s.b.cloudflare.zone = "not a zone"
	require.ErrorContains(t, s.b.Start(context.Background()), "is not a DNS zone name")
	assert.Empty(t, cloudflareCalls(s.recorded()))
}

func TestOpenBaoStart_NamedTunnelZoneNotFound(t *testing.T) {
	s := newNamedTunnelSetup(t)
	s.cf.zones = []map[string]any{{"id": "other", "name": "other.example.test", "account": map[string]any{"id": "acct-other"}}}
	require.ErrorContains(t, s.b.Start(context.Background()), "zone "+testCFZone+" not found")
	assert.Equal(t, []string{"GET /zones"}, cloudflareCalls(s.recorded()))
}

func TestOpenBaoStart_NamedTunnelNeverReady(t *testing.T) {
	s := newNamedTunnelSetup(t)
	notReady := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(notReady.Close)
	freePort := s.b.freePort
	calls := 0
	s.b.freePort = func() (int, error) {
		calls++
		if calls == 2 {
			return serverPort(t, notReady), nil
		}
		return freePort()
	}
	s.b.tunnelTimeout = 50 * time.Millisecond
	run := s.b.run
	s.b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
		out, err := run(ctx, env, name, args...)
		if len(args) > 0 && args[0] == "logs" {
			return []byte("connector token " + testCFTunnelToken), err
		}
		return out, err
	}

	err := s.b.Start(context.Background())
	require.ErrorIs(t, err, errOpenBaoPollTimeout)
	require.ErrorContains(t, err, "cloudflared named tunnel")
	assert.NotContains(t, strings.Join(*s.logs, "\n"), testCFTunnelToken, "the tunnel output dump masks the connector token")
	assert.True(t, behaviourfail.Is(err), "a connector that never gets ready is infrastructure")
	events := s.recorded()
	assert.Equal(t, 1, countContaining(events, cloudflaredImage), "a named tunnel is not replaced")
	assert.Contains(t, events, "podman logs --tail "+openBaoTunnelLogLines+" "+s.b.tunnelName)
	assert.Contains(t, events, "podman rm -f "+s.b.tunnelName)
	assert.Contains(t, events, "DELETE /zones/"+testCFZoneID+"/dns_records/"+testCFRecordID)
	assert.Contains(t, events, "DELETE /accounts/"+testCFAccountID+"/cfd_tunnel/"+testCFTunnelID)
	assert.False(t, s.b.cleanupPending())
}

// A connector that exits before it is ready is started once more, on the
// same tunnel. A second exit fails as before.
func TestOpenBaoStart_NamedTunnelConnectorExit(t *testing.T) {
	for name, recovers := range map[string]bool{"second start is ready": true, "exits again": false} {
		t.Run(name, func(t *testing.T) {
			s := newNamedTunnelSetup(t)
			var up atomic.Bool
			metrics := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				if !up.Load() {
					panic(http.ErrAbortHandler) // no answer while the connector is down
				}
			}))
			t.Cleanup(metrics.Close)
			freePort := s.b.freePort
			calls := 0
			s.b.freePort = func() (int, error) {
				if calls++; calls == 2 {
					return serverPort(t, metrics), nil
				}
				return freePort()
			}
			if !recovers {
				s.b.tunnelTimeout = 100 * time.Millisecond
			}
			run := s.b.run
			s.b.run = func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
				out, err := run(ctx, env, name, args...)
				switch args[0] {
				case "inspect":
					return []byte("false\n"), nil
				case "start":
					up.Store(recovers)
				}
				return out, err
			}

			err := s.b.Start(context.Background())
			events := s.recorded()
			assert.Equal(t, 1, countContaining(events, "podman start "+s.b.tunnelName), "started again once only")
			assert.Equal(t, 1, countContaining(events, "podman run -d --name "+s.b.tunnelName), "the same tunnel is kept")
			assert.Contains(t, strings.Join(*s.logs, "\n"), "cloudflared exited before the named tunnel was ready")
			if recovers {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errOpenBaoPollTimeout)
			assert.True(t, behaviourfail.Is(err))
			assert.False(t, s.b.cleanupPending())
		})
	}
}

func TestOpenBaoStop_NamedTunnelDeleteRetried(t *testing.T) {
	s := newNamedTunnelSetup(t)
	require.NoError(t, s.b.Start(context.Background()))
	acct := "/accounts/" + testCFAccountID + "/cfd_tunnel/" + testCFTunnelID
	dnsDel := "DELETE /zones/" + testCFZoneID + "/dns_records/" + testCFRecordID
	s.cf.setFail("DELETE "+acct, http.StatusServiceUnavailable)

	err := s.b.Stop(context.Background())
	require.ErrorContains(t, err, "deleting tunnel")
	assert.True(t, behaviourfail.Is(err), "a 503 is infrastructure")
	assert.Empty(t, s.b.dnsRecordID, "the DNS record was deleted")
	assert.Equal(t, testCFTunnelID, s.b.namedTunnelID, "the tunnel is kept for a retry")
	assert.False(t, s.b.containerUp, "the server is still stopped")
	assert.True(t, s.b.cleanupPending())

	require.NoError(t, s.b.Stop(context.Background()))
	assert.Empty(t, s.b.namedTunnelID)
	assert.Equal(t, 1, countContaining(s.recorded(), dnsDel), "the DNS record is deleted once")
}

func TestOpenBaoStop_NamedTunnelKeptWhileDNSDeleteFails(t *testing.T) {
	s := newNamedTunnelSetup(t)
	require.NoError(t, s.b.Start(context.Background()))
	acct := "/accounts/" + testCFAccountID + "/cfd_tunnel/" + testCFTunnelID
	dnsDel := "DELETE /zones/" + testCFZoneID + "/dns_records/" + testCFRecordID
	s.cf.setFail(dnsDel, http.StatusServiceUnavailable)

	err := s.b.Stop(context.Background())
	require.ErrorContains(t, err, "deleting DNS record")
	assert.True(t, behaviourfail.Is(err), "a 503 is infrastructure")
	events := s.recorded()
	assert.NotContains(t, events, "DELETE "+acct, "the tunnel is kept while its DNS record exists")
	assert.NotContains(t, events, "DELETE "+acct+"/connections")
	assert.Contains(t, events, "podman rm -f "+s.b.tunnelName, "the local containers are still stopped")
	assert.False(t, s.b.containerUp)
	assert.Equal(t, testCFRecordID, s.b.dnsRecordID)
	assert.Equal(t, testCFTunnelID, s.b.namedTunnelID)
	assert.True(t, s.b.cleanupPending())

	require.NoError(t, s.b.Stop(context.Background()))
	assert.Empty(t, s.b.dnsRecordID)
	assert.Empty(t, s.b.namedTunnelID)
	assert.Contains(t, s.recorded(), "DELETE "+acct)
}

func TestOpenBaoStop_NamedTunnelAlreadyDeleted(t *testing.T) {
	s := newNamedTunnelSetup(t)
	require.NoError(t, s.b.Start(context.Background()))
	s.cf.setFail("DELETE /zones/"+testCFZoneID+"/dns_records/"+testCFRecordID, http.StatusNotFound)
	s.cf.setFail("DELETE /accounts/"+testCFAccountID+"/cfd_tunnel/"+testCFTunnelID+"/connections", http.StatusNotFound)
	s.cf.setFail("DELETE /accounts/"+testCFAccountID+"/cfd_tunnel/"+testCFTunnelID, http.StatusNotFound)
	require.NoError(t, s.b.Stop(context.Background()))
	assert.Empty(t, s.b.namedTunnelID)
	assert.Empty(t, s.b.dnsRecordID)
}

func TestCloudflareCleanStale(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	old := now.Add(-3 * time.Hour).Format(time.RFC3339)
	recent := now.Add(-30 * time.Minute).Format(time.RFC3339)
	mu := &sync.Mutex{}
	var events []string
	cf := newFakeCloudflare(t, mu, &events)
	cf.records = []map[string]any{
		{"id": "r-old", "name": "bt-openbao-aa." + testCFZone, "content": "t1.cfargotunnel.com", "created_on": old},
		{"id": "r-recent", "name": "bt-openbao-bb." + testCFZone, "content": "t2.cfargotunnel.com", "created_on": recent},
		{"id": "r-other-name", "name": "www." + testCFZone, "content": "t3.cfargotunnel.com", "created_on": old},
		{"id": "r-other-target", "name": "bt-openbao-cc." + testCFZone, "content": "example.com", "created_on": old},
		{"id": "r-other-zone", "name": "bt-openbao-dd.other.test", "content": "t4.cfargotunnel.com", "created_on": old},
		{"id": "r-old-2", "name": "bt-openbao-ee." + testCFZone, "content": "t5.cfargotunnel.com", "created_on": old},
	}
	cf.tunnels = []map[string]any{
		{"id": "t-old", "name": "bt-openbao-1-aa", "created_at": old},
		{"id": "t-recent", "name": "bt-openbao-2-bb", "created_at": recent},
		{"id": "t-other", "name": "prod-tunnel", "created_at": old},
		{"id": "t-live", "name": "bt-openbao-3-cc", "created_at": old, "status": "healthy"},
	}
	c := cf.api()
	c.accountID, c.zoneID = testCFAccountID, testCFZoneID

	deleted, err := c.cleanStale(context.Background(), now)
	require.NoError(t, err)
	assert.Equal(t, 3, deleted)

	var deletes []string
	for _, e := range events {
		if strings.HasPrefix(e, "DELETE ") {
			deletes = append(deletes, e)
		}
	}
	dns := "DELETE /zones/" + testCFZoneID + "/dns_records/"
	acct := "DELETE /accounts/" + testCFAccountID + "/cfd_tunnel/"
	assert.Equal(t, []string{dns + "r-old", dns + "r-old-2", acct + "t-old/connections", acct + "t-old"}, deletes,
		"only bt-openbao-* tunnel CNAMEs under the zone and unconnected bt-openbao-* tunnels older than 2h, records first, across pages")
	assert.Equal(t, 3, countContaining(events, "GET /zones/"+testCFZoneID+"/dns_records"), "all three pages are read")
}

func TestCloudflareList_Pagination(t *testing.T) {
	list := func(t *testing.T, info map[string]any, pages [][]int) (got []int, requests int) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			requests++
			var items []int
			if page >= 1 && page <= len(pages) {
				items = pages[page-1]
			}
			out := map[string]any{"success": true, "errors": []any{}, "result": items}
			if info != nil {
				out["result_info"] = info
			}
			_ = json.NewEncoder(w).Encode(out)
		}))
		t.Cleanup(srv.Close)
		c := &cloudflareTunnelAPI{httpClient: srv.Client(), baseURL: srv.URL, token: testCFAPIToken}
		got, err := cloudflareList[int](context.Background(), c, "listing", "/x", nil)
		require.NoError(t, err)
		return got, requests
	}
	pages := [][]int{{1, 2}, {3, 4}, {5}}

	got, requests := list(t, map[string]any{"total_count": 5, "per_page": 2}, pages)
	assert.Equal(t, []int{1, 2, 3, 4, 5}, got, "total_count and per_page give the page count")
	assert.Equal(t, 3, requests)

	got, requests = list(t, map[string]any{"total_pages": 3}, pages)
	assert.Equal(t, []int{1, 2, 3, 4, 5}, got, "total_pages is still honoured")
	assert.Equal(t, 3, requests)

	got, requests = list(t, nil, pages)
	assert.Equal(t, []int{1, 2, 3, 4, 5}, got, "without pagination fields, an empty page ends the list")
	assert.Equal(t, 4, requests)
}

func TestCloudflareCleanStale_KeepsTunnelWhoseDNSDeleteFailed(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	old := now.Add(-3 * time.Hour).Format(time.RFC3339)
	mu := &sync.Mutex{}
	var events []string
	cf := newFakeCloudflare(t, mu, &events)
	cf.records = []map[string]any{
		{"id": "r-1", "name": "bt-openbao-aa." + testCFZone, "content": "t-1.cfargotunnel.com", "created_on": old},
		{"id": "r-2", "name": "bt-openbao-bb." + testCFZone, "content": "t-2.cfargotunnel.com", "created_on": old},
	}
	cf.tunnels = []map[string]any{
		{"id": "t-1", "name": "bt-openbao-1-aa", "created_at": old},
		{"id": "t-2", "name": "bt-openbao-2-bb", "created_at": old},
	}
	dns := "/zones/" + testCFZoneID + "/dns_records/"
	cf.setFail("DELETE "+dns+"r-1", http.StatusServiceUnavailable)
	c := cf.api()
	c.accountID, c.zoneID = testCFAccountID, testCFZoneID

	deleted, err := c.cleanStale(context.Background(), now)
	require.ErrorContains(t, err, "stale DNS record bt-openbao-aa."+testCFZone)
	require.ErrorContains(t, err, "stale tunnel bt-openbao-1-aa: kept")
	assert.Equal(t, 2, deleted, "the other record and its tunnel are deleted")
	acct := "/accounts/" + testCFAccountID + "/cfd_tunnel/"
	assert.NotContains(t, events, "DELETE "+acct+"t-1")
	assert.NotContains(t, events, "DELETE "+acct+"t-1/connections")
	assert.Contains(t, events, "DELETE "+acct+"t-2")
}

func TestCloudflareCleanStale_ErrorsAreReturned(t *testing.T) {
	now := time.Now()
	mu := &sync.Mutex{}
	var events []string
	cf := newFakeCloudflare(t, mu, &events)
	cf.tunnels = []map[string]any{{"id": "t-old", "name": "bt-openbao-1-aa", "created_at": now.Add(-3 * time.Hour).Format(time.RFC3339)}}
	cf.setFail("DELETE /accounts/"+testCFAccountID+"/cfd_tunnel/t-old", http.StatusConflict)
	c := cf.api()
	c.accountID, c.zoneID = testCFAccountID, testCFZoneID

	deleted, err := c.cleanStale(context.Background(), now)
	assert.Zero(t, deleted)
	require.ErrorContains(t, err, "stale tunnel bt-openbao-1-aa")
}

func TestCloudflareCleanStale_KeepsTunnelsWhenDNSListFails(t *testing.T) {
	now := time.Now()
	old := now.Add(-3 * time.Hour).Format(time.RFC3339)
	mu := &sync.Mutex{}
	var events []string
	cf := newFakeCloudflare(t, mu, &events)
	cf.records = []map[string]any{
		{"id": "r-1", "name": "bt-openbao-aa." + testCFZone, "content": "t-old.cfargotunnel.com", "created_on": old},
	}
	cf.tunnels = []map[string]any{{"id": "t-old", "name": "bt-openbao-1-aa", "created_at": old}}
	cf.setFail("GET /zones/"+testCFZoneID+"/dns_records", http.StatusForbidden)
	c := cf.api()
	c.accountID, c.zoneID = testCFAccountID, testCFZoneID

	deleted, err := c.cleanStale(context.Background(), now)
	assert.Zero(t, deleted)
	require.ErrorContains(t, err, "listing DNS records: HTTP 403")
	require.ErrorContains(t, err, "stale tunnels: kept")
	for _, e := range events {
		assert.False(t, strings.HasPrefix(e, "DELETE "), "nothing is deleted: %s", e)
	}
}

func TestOpenBaoStart_NamedTunnelStaleCleanupFailureIsNotFatal(t *testing.T) {
	s := newNamedTunnelSetup(t)
	s.cf.setFail("GET /zones/"+testCFZoneID+"/dns_records", http.StatusForbidden)
	s.cf.tunnels = []map[string]any{{"id": "t-old", "name": "bt-openbao-1-aa", "created_at": time.Now().Add(-3 * time.Hour).Format(time.RFC3339)}}
	require.NoError(t, s.b.Start(context.Background()))
	t.Cleanup(func() { _ = s.b.Stop(context.Background()) })
	logs := strings.Join(*s.logs, "\n")
	assert.Contains(t, logs, "WARNING: cleaning up stale bt-openbao-*")
	assert.NotContains(t, logs, "deleted 1 stale bt-openbao-*", "the stale tunnel is kept while its DNS records are unknown")
}

func TestCloudflareCall_Errors(t *testing.T) {
	t.Run("rate limit and server errors are infrastructure", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
			mu := &sync.Mutex{}
			var events []string
			cf := newFakeCloudflare(t, mu, &events)
			cf.setFail("GET /zones", status)
			err := cf.api().lookupZone(context.Background())
			require.Error(t, err)
			var infra *behaviourfail.InfraError
			require.ErrorAs(t, err, &infra, "status %d", status)
			assert.Equal(t, namedTunnelAPIReason, infra.Reason)
			assert.Contains(t, err.Error(), fmt.Sprintf("HTTP %d (code 1000: simulated failure)", status))
		}
	})
	t.Run("transport failure is infrastructure without the URL", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		c := &cloudflareTunnelAPI{httpClient: http.DefaultClient, baseURL: srv.URL, token: testCFAPIToken, zone: testCFZone, accountID: testCFAccountID}
		_, err := c.createTunnel(context.Background(), "bt-openbao-x")
		require.Error(t, err)
		assert.True(t, behaviourfail.Is(err))
		assert.NotContains(t, err.Error(), testCFAccountID)
		assert.NotContains(t, err.Error(), srv.URL)
	})
	t.Run("unsuccessful envelope", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`)
		}))
		t.Cleanup(srv.Close)
		c := &cloudflareTunnelAPI{httpClient: srv.Client(), baseURL: srv.URL, token: testCFAPIToken}
		_, err := c.tunnelToken(context.Background(), "t")
		require.EqualError(t, err, "cloudflare API: reading tunnel token: HTTP 200 (code 10000: Authentication error)")
		assert.False(t, behaviourfail.Is(err))
	})
	t.Run("missing IDs and token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/token") {
				cfResult(w, "", 0)
				return
			}
			cfResult(w, map[string]any{}, 0)
		}))
		t.Cleanup(srv.Close)
		c := &cloudflareTunnelAPI{httpClient: srv.Client(), baseURL: srv.URL, token: testCFAPIToken, accountID: "a", zoneID: "z"}
		_, err := c.createTunnel(context.Background(), "n")
		require.ErrorContains(t, err, "no tunnel ID")
		_, err = c.createCNAME(context.Background(), "h", "t")
		require.ErrorContains(t, err, "no record ID")
		_, err = c.tunnelToken(context.Background(), "t")
		require.ErrorContains(t, err, "empty token")
	})
	t.Run("undecodable result", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			cfResult(w, 42, 0)
		}))
		t.Cleanup(srv.Close)
		c := &cloudflareTunnelAPI{httpClient: srv.Client(), baseURL: srv.URL, token: testCFAPIToken, accountID: "a"}
		_, err := c.createTunnel(context.Background(), "n")
		require.ErrorContains(t, err, "decoding result")
	})
	t.Run("connections removal failure stops the delete", func(t *testing.T) {
		mu := &sync.Mutex{}
		var events []string
		cf := newFakeCloudflare(t, mu, &events)
		c := cf.api()
		c.accountID = testCFAccountID
		cf.setFail("DELETE /accounts/"+testCFAccountID+"/cfd_tunnel/t/connections", http.StatusForbidden)
		require.ErrorContains(t, c.deleteTunnel(context.Background(), "t"), "removing tunnel connections")
		assert.NotContains(t, events, "DELETE /accounts/"+testCFAccountID+"/cfd_tunnel/t")
	})
}

func TestOpenBaoCleanupPending_NamedTunnelEntries(t *testing.T) {
	b := &openBao{}
	assert.False(t, b.cleanupPending())
	b.namedTunnelID = "t"
	assert.True(t, b.cleanupPending())
	b.namedTunnelID, b.dnsRecordID = "", "r"
	assert.True(t, b.cleanupPending())
}

func TestStartVaultServer_NamedTunnelFailureIsNotSkipped(t *testing.T) {
	s := newNamedTunnelSetup(t)
	prevLook, prevNew := lookPathFunc, newOpenBaoFunc
	t.Cleanup(func() { lookPathFunc, newOpenBaoFunc = prevLook, prevNew })
	getenvFunc = func(k string) string {
		if k == "GITHUB_ACTIONS" {
			return "true"
		}
		return ""
	}
	lookPathFunc = func(string) (string, error) { return "/usr/bin/podman", nil }
	newOpenBaoFunc = func(func(string, ...any)) *openBao { return s.b }
	s.cf.setFail("POST /accounts/"+testCFAccountID+"/cfd_tunnel", http.StatusServiceUnavailable)

	server, skip, err := StartVaultServer(t.Logf)
	require.ErrorContains(t, err, "creating tunnel")
	assert.True(t, behaviourfail.Is(err))
	assert.Empty(t, skip, "the quick-tunnel stopgap skip does not apply to a named tunnel")
	assert.Nil(t, server)
	_, isQuickTunnelFailure := quickTunnelServiceUnavailable(err)
	assert.False(t, isQuickTunnelFailure)
	assert.False(t, errors.Is(err, errOpenBaoPollTimeout))
}
