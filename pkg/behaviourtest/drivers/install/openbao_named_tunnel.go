// openbao_named_tunnel.go reaches the OpenBao server through a per-run
// named Cloudflare tunnel instead of a quick tunnel (#10376). Quick
// tunnels have no SLA and are rate-limited from GitHub runner egress;
// a named tunnel on our own account is not.
//
// Behaviour runs from different pull requests and merge groups
// overlap, and Cloudflare spreads the requests of one named tunnel
// across all of its connectors, so a shared tunnel would send one run's
// Vault logins to another run's server. Each server therefore creates
// its own tunnel, ingress rule and proxied DNS record, and deletes them
// at Stop. Entries that cancelled runs left behind are deleted at the
// next start once they are older than namedTunnelStaleAge.
//
// The named tunnel is used only when both CLOUDFLARE_TUNNEL_API_TOKEN
// and CLOUDFLARE_TUNNEL_ZONE are set; otherwise the quick tunnel is
// used, so local runs and forks work unchanged. The API token and the
// tunnel's connector token are registered with the process redactor,
// and the connector token reaches the cloudflared container only
// through podman's environment, never a command line.
package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/internal/security"
)

const (
	// envCloudflareTunnelAPIToken is a Cloudflare API token with
	// Account › Cloudflare Tunnel › Edit on the test account and
	// Zone › DNS › Edit and Zone › Zone › Read on the test zone.
	// envCloudflareTunnelZone is the test zone the per-run hostnames are
	// created under. The named tunnel is used only when both are set.
	envCloudflareTunnelAPIToken = "CLOUDFLARE_TUNNEL_API_TOKEN"
	envCloudflareTunnelZone     = "CLOUDFLARE_TUNNEL_ZONE"

	// cloudflareAPIBaseURL is the Cloudflare v4 API.
	cloudflareAPIBaseURL = "https://api.cloudflare.com/client/v4"

	// namedTunnelPrefix starts the name of every tunnel and DNS record
	// this driver creates; the stale cleanup deletes only entries that
	// carry it.
	namedTunnelPrefix = "bt-openbao-"

	// namedTunnelTargetSuffix ends the CNAME target of a tunnel's DNS
	// record (<tunnel id>.cfargotunnel.com).
	namedTunnelTargetSuffix = ".cfargotunnel.com"

	// namedTunnelStaleAge is the age after which the stale cleanup
	// deletes a tunnel or DNS record another run left behind. It exceeds
	// the behaviour job's timeout, so a running job's entries are never
	// deleted.
	namedTunnelStaleAge = 2 * time.Hour

	// namedTunnelCleanupTimeout bounds the stale cleanup at start, so it
	// cannot use up the start budget.
	namedTunnelCleanupTimeout = time.Minute

	// namedTunnelTokenEnv carries the connector token into the
	// cloudflared container; cloudflared tunnel run reads it from there.
	namedTunnelTokenEnv = "TUNNEL_TOKEN"

	// namedTunnelAPIReason is the behaviourfail reason of a Cloudflare
	// API call that failed in transport, was rate-limited or met a
	// server error.
	namedTunnelAPIReason = "setup: cloudflare tunnel api unavailable"

	// namedTunnelNotReadyReason is the behaviourfail reason of a connector
	// that never reported ready, so the run can earn the infra retry.
	namedTunnelNotReadyReason = "setup: cloudflare named tunnel connector not ready"

	// cloudflareListPerPage and cloudflareMaxPages bound the stale
	// cleanup's list calls.
	cloudflareListPerPage = 100
	cloudflareMaxPages    = 20
)

// cloudflareZoneRe matches a lowercase DNS zone name of two or more
// labels.
var cloudflareZoneRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// cloudflareTunnelAPI is the subset of the Cloudflare API the named
// tunnel needs. accountID and zoneID are resolved from the zone by
// lookupZone.
type cloudflareTunnelAPI struct {
	httpClient *http.Client
	baseURL    string
	token      string
	zone       string
	accountID  string
	zoneID     string
}

// newCloudflareTunnelAPI returns an API client when both
// CLOUDFLARE_TUNNEL_API_TOKEN and CLOUDFLARE_TUNNEL_ZONE are set, and
// nil otherwise, which selects the quick tunnel.
func newCloudflareTunnelAPI(getenv func(string) string, httpClient *http.Client) *cloudflareTunnelAPI {
	token := strings.TrimSpace(getenv(envCloudflareTunnelAPIToken))
	zone := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(getenv(envCloudflareTunnelZone))), ".")
	if token == "" || zone == "" {
		return nil
	}
	return &cloudflareTunnelAPI{httpClient: httpClient, baseURL: cloudflareAPIBaseURL, token: token, zone: zone}
}

// cloudflareTunnelHalfConfigured names the variable that is missing when
// only one of the two named-tunnel variables is set, and is "" otherwise.
func cloudflareTunnelHalfConfigured(getenv func(string) string) string {
	token := strings.TrimSpace(getenv(envCloudflareTunnelAPIToken)) != ""
	zone := strings.TrimSpace(getenv(envCloudflareTunnelZone)) != ""
	switch {
	case token && !zone:
		return envCloudflareTunnelZone
	case zone && !token:
		return envCloudflareTunnelAPIToken
	}
	return ""
}

// cloudflareAPIError is a failed Cloudflare API call. It names the
// operation, not the request path, which carries the account ID.
type cloudflareAPIError struct {
	what   string
	status int
	errors []cloudflareMessage
}

func (e *cloudflareAPIError) Error() string {
	var msg strings.Builder
	fmt.Fprintf(&msg, "cloudflare API: %s: HTTP %d", e.what, e.status)
	for _, m := range e.errors {
		fmt.Fprintf(&msg, " (code %d: %s)", m.Code, m.Message)
	}
	return msg.String()
}

// cloudflareNotFound reports whether err is a Cloudflare API 404, which
// a delete treats as already done.
func cloudflareNotFound(err error) bool {
	var apiErr *cloudflareAPIError
	return errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound
}

type cloudflareMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type cloudflareEnvelope struct {
	Success    bool                `json:"success"`
	Errors     []cloudflareMessage `json:"errors"`
	Result     json.RawMessage     `json:"result"`
	ResultInfo struct {
		TotalPages int `json:"total_pages"`
		TotalCount int `json:"total_count"`
		PerPage    int `json:"per_page"`
	} `json:"result_info"`
}

// call sends one API request and decodes the result into out (when
// non-nil). For list calls it returns the response's total page count:
// result_info.total_pages when present, else total_count / per_page
// (what the tunnel list returns), else zero when the response does not
// say.
// A transport failure, a 429 or a 5xx is marked as infrastructure.
func (c *cloudflareTunnelAPI) call(ctx context.Context, what, method, path string, query url.Values, body, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("cloudflare API: %s: %w", what, err)
		}
		reader = bytes.NewReader(buf)
	}
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return 0, fmt.Errorf("cloudflare API: %s: %w", what, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		// The URL in a transport error carries the account ID; the
		// operation names the call instead.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, behaviourfail.Mark(fmt.Errorf("cloudflare API: %s: %w", what, err), namedTunnelAPIReason)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, behaviourfail.Mark(fmt.Errorf("cloudflare API: %s: reading response: %w", what, err), namedTunnelAPIReason)
	}
	var env cloudflareEnvelope
	decodeErr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode > 299 || decodeErr != nil || !env.Success {
		apiErr := &cloudflareAPIError{what: what, status: resp.StatusCode, errors: env.Errors}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return 0, behaviourfail.Mark(apiErr, namedTunnelAPIReason)
		}
		return 0, apiErr
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return 0, fmt.Errorf("cloudflare API: %s: decoding result: %w", what, err)
		}
	}
	info := env.ResultInfo
	if info.TotalPages == 0 && info.TotalCount > 0 && info.PerPage > 0 {
		return (info.TotalCount + info.PerPage - 1) / info.PerPage, nil
	}
	return info.TotalPages, nil
}

// lookupZone resolves the zone's ID and its account's ID.
func (c *cloudflareTunnelAPI) lookupZone(ctx context.Context) error {
	var zones []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	if _, err := c.call(ctx, "looking up zone "+c.zone, http.MethodGet, "/zones", url.Values{"name": {c.zone}}, nil, &zones); err != nil {
		return err
	}
	for _, z := range zones {
		if z.Name == c.zone && z.ID != "" && z.Account.ID != "" {
			c.zoneID, c.accountID = z.ID, z.Account.ID
			// The account ID is a sensitive infrastructure identifier.
			security.RegisterRuntimeSecret(c.accountID)
			return nil
		}
	}
	return fmt.Errorf("cloudflare API: zone %s not found (the token needs Zone › Zone › Read on it)", c.zone)
}

func (c *cloudflareTunnelAPI) tunnelsPath() string {
	return "/accounts/" + url.PathEscape(c.accountID) + "/cfd_tunnel"
}

func (c *cloudflareTunnelAPI) dnsPath() string {
	return "/zones/" + url.PathEscape(c.zoneID) + "/dns_records"
}

// createTunnel creates a remotely managed tunnel and returns its ID.
func (c *cloudflareTunnelAPI) createTunnel(ctx context.Context, name string) (string, error) {
	var t struct {
		ID string `json:"id"`
	}
	if _, err := c.call(ctx, "creating tunnel "+name, http.MethodPost, c.tunnelsPath(), nil,
		map[string]any{"name": name, "config_src": "cloudflare"}, &t); err != nil {
		return "", err
	}
	if t.ID == "" {
		return "", fmt.Errorf("cloudflare API: creating tunnel %s: no tunnel ID in the result", name)
	}
	return t.ID, nil
}

// putIngress routes hostname to service and everything else to 404.
func (c *cloudflareTunnelAPI) putIngress(ctx context.Context, tunnelID, hostname, service string) error {
	_, err := c.call(ctx, "configuring tunnel ingress", http.MethodPut, c.tunnelsPath()+"/"+url.PathEscape(tunnelID)+"/configurations", nil,
		map[string]any{"config": map[string]any{"ingress": []map[string]string{
			{"hostname": hostname, "service": service},
			{"service": "http_status:404"},
		}}}, nil)
	return err
}

// createCNAME adds a proxied CNAME from hostname to the tunnel and
// returns the record's ID.
func (c *cloudflareTunnelAPI) createCNAME(ctx context.Context, hostname, tunnelID string) (string, error) {
	var r struct {
		ID string `json:"id"`
	}
	if _, err := c.call(ctx, "creating DNS record "+hostname, http.MethodPost, c.dnsPath(), nil, map[string]any{
		"type":    "CNAME",
		"name":    hostname,
		"content": tunnelID + namedTunnelTargetSuffix,
		"proxied": true,
		"ttl":     1,
		"comment": "fullsend behaviour test OpenBao tunnel; deleted at Stop or after " + namedTunnelStaleAge.String(),
	}, &r); err != nil {
		return "", err
	}
	if r.ID == "" {
		return "", fmt.Errorf("cloudflare API: creating DNS record %s: no record ID in the result", hostname)
	}
	return r.ID, nil
}

// tunnelToken returns the tunnel's connector token.
func (c *cloudflareTunnelAPI) tunnelToken(ctx context.Context, tunnelID string) (string, error) {
	var token string
	if _, err := c.call(ctx, "reading tunnel token", http.MethodGet, c.tunnelsPath()+"/"+url.PathEscape(tunnelID)+"/token", nil, nil, &token); err != nil {
		return "", err
	}
	if token == "" {
		return "", errors.New("cloudflare API: reading tunnel token: empty token")
	}
	return token, nil
}

// deleteDNSRecord deletes a DNS record; a missing record is not an
// error.
func (c *cloudflareTunnelAPI) deleteDNSRecord(ctx context.Context, recordID string) error {
	_, err := c.call(ctx, "deleting DNS record", http.MethodDelete, c.dnsPath()+"/"+url.PathEscape(recordID), nil, nil, nil)
	if cloudflareNotFound(err) {
		return nil
	}
	return err
}

// deleteTunnel removes the tunnel's remaining connections, which would
// block the deletion, then deletes it; a missing tunnel is not an
// error.
func (c *cloudflareTunnelAPI) deleteTunnel(ctx context.Context, tunnelID string) error {
	path := c.tunnelsPath() + "/" + url.PathEscape(tunnelID)
	if _, err := c.call(ctx, "removing tunnel connections", http.MethodDelete, path+"/connections", nil, nil, nil); err != nil && !cloudflareNotFound(err) {
		return err
	}
	_, err := c.call(ctx, "deleting tunnel", http.MethodDelete, path, nil, nil, nil)
	if cloudflareNotFound(err) {
		return nil
	}
	return err
}

// cloudflareList fetches every page of a list call, up to
// cloudflareMaxPages. It stops after the last page the response
// reports, or at an empty page when the response reports none.
func cloudflareList[T any](ctx context.Context, c *cloudflareTunnelAPI, what, path string, query url.Values) ([]T, error) {
	var all []T
	for page := 1; page <= cloudflareMaxPages; page++ {
		q := maps.Clone(query)
		if q == nil {
			q = url.Values{}
		}
		q.Set("per_page", strconv.Itoa(cloudflareListPerPage))
		q.Set("page", strconv.Itoa(page))
		var items []T
		total, err := c.call(ctx, what, http.MethodGet, path, q, nil, &items)
		if err != nil {
			return all, err
		}
		all = append(all, items...)
		if len(items) == 0 || (total > 0 && page >= total) {
			break
		}
	}
	return all, nil
}

// cleanStale deletes the bt-openbao-* DNS records and tunnels that are
// older than namedTunnelStaleAge, left behind by cancelled runs. DNS
// records are deleted first, so no hostname points at a deleted
// tunnel. Only CNAMEs under the zone that point at a tunnel are
// considered. It returns how many entries it deleted and the errors it
// met; the caller logs them and goes on.
func (c *cloudflareTunnelAPI) cleanStale(ctx context.Context, now time.Time) (deleted int, err error) {
	cutoff := now.Add(-namedTunnelStaleAge)
	var errs []error
	// dnsFailed holds the tunnels whose stale DNS record could not be
	// deleted; they are kept so the record does not point at a deleted
	// tunnel.
	dnsFailed := map[string]bool{}
	dnsListFailed := false
	records, lerr := cloudflareList[struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Content   string    `json:"content"`
		CreatedOn time.Time `json:"created_on"`
	}](ctx, c, "listing DNS records", c.dnsPath(), url.Values{"type": {"CNAME"}})
	if lerr != nil {
		// The listing is incomplete, so records that still point at a
		// stale tunnel may be unseen. Keep every tunnel: deleting one
		// could leave a dangling proxied CNAME.
		errs = append(errs, lerr)
		dnsListFailed = true
	}
	for _, r := range records {
		if !strings.HasPrefix(r.Name, namedTunnelPrefix) || !strings.HasSuffix(r.Name, "."+c.zone) ||
			!strings.HasSuffix(r.Content, namedTunnelTargetSuffix) || r.CreatedOn.IsZero() || !r.CreatedOn.Before(cutoff) {
			continue
		}
		if err := c.deleteDNSRecord(ctx, r.ID); err != nil {
			errs = append(errs, fmt.Errorf("stale DNS record %s: %w", r.Name, err))
			dnsFailed[strings.TrimSuffix(r.Content, namedTunnelTargetSuffix)] = true
			continue
		}
		deleted++
	}
	if dnsListFailed {
		errs = append(errs, errors.New("stale tunnels: kept, the DNS records could not be fully listed"))
		return deleted, errors.Join(errs...)
	}
	tunnels, lerr := cloudflareList[struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Status    string    `json:"status"`
		CreatedAt time.Time `json:"created_at"`
	}](ctx, c, "listing tunnels", c.tunnelsPath(), url.Values{"is_deleted": {"false"}})
	if lerr != nil {
		errs = append(errs, lerr)
	}
	for _, t := range tunnels {
		if !strings.HasPrefix(t.Name, namedTunnelPrefix) || t.CreatedAt.IsZero() || !t.CreatedAt.Before(cutoff) {
			continue
		}
		// A connected tunnel belongs to a run that is still going, whatever its age.
		if t.Status == "healthy" || t.Status == "degraded" {
			continue
		}
		if dnsFailed[t.ID] {
			errs = append(errs, fmt.Errorf("stale tunnel %s: kept, its DNS record was not deleted", t.Name))
			continue
		}
		if err := c.deleteTunnel(ctx, t.ID); err != nil {
			errs = append(errs, fmt.Errorf("stale tunnel %s: %w", t.Name, err))
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

// namedTunnelRunID is the GitHub Actions run ID for tunnel names, or
// "local" outside a run (or for an unexpected value).
func namedTunnelRunID(getenv func(string) string) string {
	id := strings.TrimSpace(getenv("GITHUB_RUN_ID"))
	if id == "" || len(id) > 20 || strings.Trim(id, "0123456789") != "" {
		return "local"
	}
	return id
}

// startNamedTunnel creates the server's own tunnel, routes
// bt-openbao-<suffix>.<zone> to the server through it, starts the
// cloudflared connector and returns the hostname once the connector is
// ready. Every created entry is recorded on b, so Stop deletes it,
// including after a failure here.
func (b *openBao) startNamedTunnel(ctx context.Context, metricsPort int, suffix string) (string, error) {
	cf := b.cloudflare
	security.RegisterRuntimeSecret(cf.token)
	if !cloudflareZoneRe.MatchString(cf.zone) {
		return "", fmt.Errorf("%s: %q is not a DNS zone name", envCloudflareTunnelZone, cf.zone)
	}
	if err := cf.lookupZone(ctx); err != nil {
		return "", err
	}

	cleanCtx, cancel := context.WithTimeout(ctx, namedTunnelCleanupTimeout)
	deleted, err := cf.cleanStale(cleanCtx, b.now())
	cancel()
	if err != nil {
		b.logf("[openbao] WARNING: cleaning up stale %s* tunnels and DNS records: %v", namedTunnelPrefix, err)
	}
	if deleted > 0 {
		b.logf("[openbao] deleted %d stale %s* tunnels and DNS records older than %s", deleted, namedTunnelPrefix, namedTunnelStaleAge)
	}

	host := namedTunnelPrefix + suffix + "." + cf.zone
	name := namedTunnelPrefix + namedTunnelRunID(getenvFunc) + "-" + suffix
	if b.namedTunnelID, err = cf.createTunnel(ctx, name); err != nil {
		return "", err
	}
	if err := cf.putIngress(ctx, b.namedTunnelID, host, b.localURL); err != nil {
		return "", err
	}
	if b.dnsRecordID, err = cf.createCNAME(ctx, host, b.namedTunnelID); err != nil {
		return "", err
	}
	token, err := cf.tunnelToken(ctx, b.namedTunnelID)
	if err != nil {
		return "", err
	}
	security.RegisterRuntimeSecret(token)

	b.tunnelUp = true
	if out, err := b.run(ctx, []string{namedTunnelTokenEnv + "=" + token}, "podman", "run", "-d",
		"--name", b.tunnelName,
		"--network", "host",
		"-e", namedTunnelTokenEnv,
		cloudflaredImage,
		"tunnel", "--no-autoupdate",
		"--metrics", fmt.Sprintf("127.0.0.1:%d", metricsPort),
		"run",
	); err != nil {
		return "", fmt.Errorf("starting tunnel container: %w: %s", err, strings.TrimSpace(string(out)))
	}
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d", metricsPort)
	attempt := 1
	if err := b.poll(ctx, "cloudflared named tunnel", b.tunnelTimeout, func() (bool, error) {
		_, status, err := b.get(ctx, metricsURL+"/ready")
		// cloudflared can exit when its first connection to Cloudflare
		// fails. Start it again once, within the same timeout.
		if err != nil && attempt == 1 && b.tunnelExited(ctx) {
			b.logTunnelOutput(1, 2)
			attempt = 2
			b.logf("[openbao] cloudflared exited before the named tunnel was ready; starting it once more")
			if out, err := b.run(ctx, nil, "podman", "start", b.tunnelName); err != nil {
				b.logf("[openbao] WARNING: starting %s again: %v: %s", b.tunnelName, err, strings.TrimSpace(string(out)))
			}
		}
		return err == nil && status == http.StatusOK, nil
	}); err != nil {
		b.logTunnelOutput(attempt, attempt)
		return "", behaviourfail.Mark(err, namedTunnelNotReadyReason)
	}
	b.logf("[openbao] named tunnel %s routes %s to the server", name, host)
	return host, nil
}

// tunnelExited reports whether podman says the connector has stopped. An
// error counts as still running, so it never causes a restart.
func (b *openBao) tunnelExited(ctx context.Context) bool {
	out, err := b.run(ctx, nil, "podman", "inspect", "--format", "{{.State.Running}}", b.tunnelName)
	return err == nil && strings.TrimSpace(string(out)) == "false"
}

// deleteNamedTunnel deletes the server's DNS record, then its tunnel.
// The tunnel is kept while its DNS record is not deleted, so no
// hostname points at a deleted tunnel. A deleted entry is forgotten, so
// a later Stop retries only what failed.
func (b *openBao) deleteNamedTunnel(ctx context.Context) error {
	if b.cloudflare == nil {
		return nil
	}
	var errs []error
	if b.dnsRecordID != "" {
		if err := b.cloudflare.deleteDNSRecord(ctx, b.dnsRecordID); err != nil {
			errs = append(errs, err)
		} else {
			b.dnsRecordID = ""
		}
	}
	if b.namedTunnelID != "" && b.dnsRecordID != "" {
		return errors.Join(errs...)
	}
	if b.namedTunnelID != "" {
		if err := b.cloudflare.deleteTunnel(ctx, b.namedTunnelID); err != nil {
			errs = append(errs, err)
		} else {
			b.namedTunnelID = ""
		}
	}
	return errors.Join(errs...)
}
