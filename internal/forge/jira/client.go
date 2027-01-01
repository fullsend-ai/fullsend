package jira

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/randutil"
)

// LiveClient is an HTTP client for the Jira Cloud REST API v3.
type LiveClient struct {
	httpClient *http.Client
	baseURL    string
	email      string // for Basic auth (Cloud)
	token      string

	// oauth, when set, supplies Bearer access tokens from a service
	// account's OAuth 2.0 client credentials instead of token (see
	// NewScoped). oauthTokenURL overrides its token endpoint.
	oauth         *oauthTokenSource
	oauthTokenURL string

	// gatewayURL, when set, routes REST requests through the Atlassian
	// API gateway (see WithAPIGateway) instead of the site URL.
	gatewayURL string
	// cloudSem serializes cloud ID discovery; cloudID caches the result.
	// Only a successful discovery is cached, so a failed one is retried
	// on the next request.
	cloudSem chan struct{}
	cloudID  string

	// backoff, when set, replaces retryDelay between retry attempts.
	// Tests set it to avoid real waits.
	backoff func(resp *http.Response, attempt int) time.Duration

	// writeCheckDelays, when non-nil, replaces defaultWriteCheckDelays.
	// Tests set it to avoid real waits.
	writeCheckDelays []time.Duration
}

// retryWait returns how long to wait before retrying after attempt.
func (c *LiveClient) retryWait(resp *http.Response, attempt int) time.Duration {
	if c.backoff != nil {
		return c.backoff(resp, attempt)
	}
	return retryDelay(resp, attempt)
}

// Option configures the Jira client.
type Option func(*LiveClient)

// WithBaseURL sets a custom base URL for the Jira instance.
func WithBaseURL(rawURL string) Option {
	return func(c *LiveClient) {
		c.baseURL = strings.TrimRight(rawURL, "/")
	}
}

// WithEmail sets the email address for Basic auth (Jira Cloud).
// When set, the client uses Authorization: Basic base64(email:token).
// When empty, the client uses Authorization: Bearer token (Cloud PAT).
// Note: despite the Bearer-auth option, this client's REST endpoints are
// Cloud-only (see apiURL) — Data Center is not currently supported.
func WithEmail(email string) Option {
	return func(c *LiveClient) {
		c.email = email
	}
}

// WithAPIGateway routes REST requests through the Atlassian API gateway
// at apiURL (for example https://api.atlassian.com) instead of the site
// URL: requests go to {apiURL}/ex/jira/{cloudId}/rest/api/3/... Scoped
// API tokens, including service-account tokens, are only accepted
// through the gateway. The cloud ID is discovered from the site URL set
// by WithBaseURL (GET {baseURL}/_edge/tenant_info) on the first request
// and cached for the client's lifetime. The site URL stays the source of
// issue browse links. An apiURL override must serve the same
// /ex/jira/{cloudId}/rest/api/3 path layout.
func WithAPIGateway(apiURL string) Option {
	return func(c *LiveClient) {
		c.gatewayURL = strings.TrimRight(apiURL, "/")
	}
}

// WithCloudID supplies the site's cloud ID for WithAPIGateway, so the
// client uses it instead of discovering it from tenant_info. Use it only
// with a cloud ID already discovered for the same site URL, for example
// the one in the JIRA_API_URL a parent fullsend run resolved. New rejects
// a value that is not a valid cloud ID, or one given without
// WithAPIGateway.
func WithCloudID(cloudID string) Option {
	return func(c *LiveClient) {
		c.cloudID = cloudID
	}
}

// WithHTTPClient sets a custom HTTP client for API calls.
func WithHTTPClient(client *http.Client) Option {
	return func(c *LiveClient) {
		c.httpClient = client
	}
}

// ValidateBaseURL checks that the base URL uses https, unless it points to a
// loopback address (for httptest servers), and rejects embedded credentials.
// Exported so other Jira-backed clients (e.g. tracker.JiraClient) can apply
// the same policy to base URLs they accept.
func ValidateBaseURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid base URL: %w", err)
	}
	// Credentials in the URL (https://user:token@host) would be stored
	// verbatim, propagated into the issue browse URL that lands in every
	// dispatched NormalizedEvent (and the Actions UI via the guide's
	// script), and echoed into the error below. Require them via the
	// FULLSEND_JIRA_* credential variables instead. u.Redacted() masks any
	// password in error text.
	if u.User != nil {
		return fmt.Errorf("base URL %q must not embed credentials; use %s and %s, or %s and %s", u.Redacted(),
			TokenEnvVar, EmailEnvVar, ClientIDEnvVar, ClientSecretEnvVar)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return nil
	}
	return fmt.Errorf("base URL %q uses insecure scheme %q; only https is allowed for non-loopback hosts", u.Redacted(), u.Scheme)
}

// checkRedirect refuses any redirect that leaves the original request's
// origin (scheme+host). This client only talks to a single Jira Cloud
// instance, which never legitimately redirects its REST API off-origin, so
// refusing outright is safe — and it is strictly stronger than stripping
// the Authorization header per hop. Go's client re-copies the *initial*
// request's headers onto every redirect hop and only strips them when the
// hop leaves the initial domain-or-subdomain (host only, ignoring scheme),
// so a per-hop Del relative to the previous hop leaves a gap: a same-host
// https→http downgrade chain, or a subdomain chain, re-attaches the
// Authorization header (Basic email:token) on a later hop. Comparing
// against via[0] and refusing also removes the SSRF surface of following
// redirects to arbitrary internal hosts.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	orig := via[0].URL
	if req.URL.Scheme != orig.Scheme || req.URL.Host != orig.Host {
		return fmt.Errorf("refusing redirect off the Jira origin %q to %q://%q", orig.Host, req.URL.Scheme, req.URL.Host)
	}
	return nil
}

// New creates a new Jira client with the given API token. NewScoped also
// uses it for OAuth 2.0 client credentials, which take the place of the
// token.
func New(token string, opts ...Option) (*LiveClient, error) {
	c := newLiveClient(token, opts)
	if c.oauth == nil && token == "" {
		return nil, fmt.Errorf("jira: token must not be empty")
	}
	if c.oauth != nil {
		c.oauth.tokenURL = DefaultOAuthTokenURL
		if c.oauthTokenURL != "" {
			c.oauth.tokenURL = c.oauthTokenURL
		}
		if err := ValidateBaseURL(c.oauth.tokenURL); err != nil {
			return nil, fmt.Errorf("jira: OAuth token URL: %w", err)
		}
	}
	if err := c.validateEndpoints(); err != nil {
		return nil, err
	}
	if c.cloudID != "" {
		if c.gatewayURL == "" {
			return nil, fmt.Errorf("jira: a cloud ID applies only with an API gateway URL")
		}
		if !cloudIDRe.MatchString(c.cloudID) {
			return nil, fmt.Errorf("jira: invalid cloud ID")
		}
	}
	return c, nil
}

// Timeouts of the default HTTP client. requestTimeout bounds a whole
// request. connectTimeout and tlsHandshakeTimeout bound opening a
// connection, so a connection that will never complete (a dropped SYN)
// fails within seconds rather than holding the request for
// requestTimeout, and the retry gets a fresh connection.
const (
	requestTimeout      = 30 * time.Second
	connectTimeout      = 5 * time.Second
	tlsHandshakeTimeout = 10 * time.Second
)

// newTransport returns a copy of http.DefaultTransport, which keeps its
// proxy settings, with connectTimeout and tlsHandshakeTimeout.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = tlsHandshakeTimeout
	return t
}

// newLiveClient returns a client with the default HTTP client and opts
// applied, without validating it.
func newLiveClient(token string, opts []Option) *LiveClient {
	c := &LiveClient{
		httpClient: &http.Client{
			Transport:     newTransport(),
			Timeout:       requestTimeout,
			CheckRedirect: checkRedirect,
		},
		token:    token,
		cloudSem: make(chan struct{}, 1),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// validateEndpoints checks that the site URL is set and that the site and
// API gateway URLs pass ValidateBaseURL.
func (c *LiveClient) validateEndpoints() error {
	if c.baseURL == "" {
		return fmt.Errorf("jira: base URL must be set via WithBaseURL")
	}
	if err := ValidateBaseURL(c.baseURL); err != nil {
		return err
	}
	if c.gatewayURL != "" {
		if err := ValidateBaseURL(c.gatewayURL); err != nil {
			return fmt.Errorf("jira: API gateway URL: %w", err)
		}
	}
	return nil
}

// APIError represents an error response from the Jira API.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("jira api: %d %s", e.StatusCode, e.Message)
}

// IsTransient reports whether the API error represents a transient
// failure that may succeed on retry: server errors (500–504) and
// rate limits (429). This method satisfies the transientReporter
// interface used by forge.IsTransient.
func (e *APIError) IsTransient() bool {
	return e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= 500 && e.StatusCode <= 504)
}

func (e *APIError) Unwrap() error {
	if e.StatusCode == http.StatusNotFound {
		return forge.ErrNotFound
	}
	if e.StatusCode == http.StatusForbidden {
		return forge.ErrForbidden
	}
	return nil
}

const maxRetries = 5

// apiURL builds a Jira Cloud REST API v3 URL: under the site URL by
// default, or under the API gateway and the site's cloud ID when
// WithAPIGateway is set. This client targets Cloud only: v3/ADF and the
// cursor-based search/group endpoints below don't exist on Data Center
// (which speaks /rest/api/2 with startAt/total pagination and takes a
// groupname, not a groupId). Data Center support is tracked as future
// work, not implemented here.
func (c *LiveClient) apiURL(ctx context.Context, path string) (string, error) {
	if c.gatewayURL == "" {
		return c.baseURL + "/rest/api/3" + path, nil
	}
	base, err := c.gatewaySiteURL(ctx)
	if err != nil {
		return "", err
	}
	return base + "/rest/api/3" + path, nil
}

// gatewaySiteURL returns the per-site gateway base
// {gatewayURL}/ex/jira/{cloudId}, discovering the cloud ID on first use.
func (c *LiveClient) gatewaySiteURL(ctx context.Context) (string, error) {
	cloudID, err := c.resolveCloudID(ctx)
	if err != nil {
		return "", err
	}
	return c.gatewayURL + "/ex/jira/" + cloudID, nil
}

// maxTenantInfoBytes bounds the tenant_info response body.
const maxTenantInfoBytes = 64 << 10

// cloudIDRe matches a Jira Cloud ID (a UUID). Anything else is rejected so
// a malformed tenant_info response cannot inject path segments into the
// gateway URL.
var cloudIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// resolveCloudID returns the site's cloud ID, discovering it on first use.
// Concurrent callers wait for a single discovery; waiting honours ctx.
func (c *LiveClient) resolveCloudID(ctx context.Context) (string, error) {
	select {
	case c.cloudSem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-c.cloudSem }()
	if c.cloudID != "" {
		return c.cloudID, nil
	}
	cloudID, err := c.fetchCloudID(ctx)
	if err != nil {
		return "", err
	}
	c.cloudID = cloudID
	return cloudID, nil
}

// cloudIDAttemptTimeout bounds one tenant_info request. The response is
// small and unauthenticated, so an attempt that takes longer is retried on
// a fresh connection rather than waiting out requestTimeout.
const cloudIDAttemptTimeout = 10 * time.Second

// CloudIDDiscoveryTimeout is the time cloud-ID discovery needs to make
// every attempt: maxRetries attempts of at most cloudIDAttemptTimeout
// each, plus the longest backoff between them. fetchCloudID caps each wait
// at that backoff, even when the server sends a longer Retry-After, so the
// budget holds in that case too. A caller that bounds discovery with a
// deadline should allow at least this long, or the retries cannot run.
const CloudIDDiscoveryTimeout = maxRetries*cloudIDAttemptTimeout + maxBackoffTotal

// fetchCloudID reads the cloud ID from GET {baseURL}/_edge/tenant_info.
// The endpoint is public, so no credentials are sent to it. The request
// is an idempotent GET, so transport errors, rate limits and server errors
// are retried up to maxRetries attempts, each on a new connection and
// bounded by cloudIDAttemptTimeout, within ctx. A Retry-After longer than
// the exponential backoff for the attempt is not honoured in full (see
// cloudIDWait), so the retries fit within CloudIDDiscoveryTimeout.
func (c *LiveClient) fetchCloudID(ctx context.Context) (string, error) {
	tenantURL := c.baseURL + "/_edge/tenant_info"
	for attempt := 0; ; attempt++ {
		cloudID, resp, err := c.fetchCloudIDOnce(ctx, tenantURL)
		if err == nil {
			return cloudID, nil
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("%w (stopped retrying: %w)", err, ctx.Err())
		}
		retryable := isTransientError(err)
		if resp != nil {
			retryable = resp.StatusCode == http.StatusTooManyRequests ||
				(resp.StatusCode >= 500 && resp.StatusCode <= 504)
		}
		if !retryable || attempt == maxRetries-1 {
			return "", err
		}
		delay := cloudIDWait(c.retryWait(resp, attempt), attempt)
		// err describes the same status resp does, so pass it only for a
		// transport error, as do() does.
		logErr := err
		if resp != nil {
			logErr = nil
		}
		logRetry("GET "+tenantURL, attempt, resp, logErr, delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return "", fmt.Errorf("%w (stopped retrying: %w)", err, ctx.Err())
		}
	}
}

// cloudIDWait caps delay at the longest exponential backoff after attempt
// (2^attempt seconds), which keeps total waiting within maxBackoffTotal.
// A larger server-sent Retry-After would otherwise run past the discovery
// deadline before a second attempt.
func cloudIDWait(delay time.Duration, attempt int) time.Duration {
	return min(delay, time.Duration(1<<attempt)*time.Second)
}

// fetchCloudIDOnce makes one tenant_info request. resp is non-nil only
// when the response had an unexpected status; its body is closed.
func (c *LiveClient) fetchCloudIDOnce(ctx context.Context, tenantURL string) (string, *http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, cloudIDAttemptTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tenantURL, nil)
	if err != nil {
		return "", nil, fmt.Errorf("jira: discover cloud ID: create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("jira: discover cloud ID: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", resp, fmt.Errorf("jira: discover cloud ID from %q: unexpected status %d", tenantURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTenantInfoBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("jira: discover cloud ID from %q: read response: %w", tenantURL, err)
	}
	if len(data) > maxTenantInfoBytes {
		return "", nil, fmt.Errorf("jira: discover cloud ID from %q: response exceeds %d bytes", tenantURL, maxTenantInfoBytes)
	}
	var info struct {
		CloudID string `json:"cloudId"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return "", nil, fmt.Errorf("jira: discover cloud ID from %q: malformed response: %w", tenantURL, err)
	}
	if !cloudIDRe.MatchString(info.CloudID) {
		return "", nil, fmt.Errorf("jira: discover cloud ID from %q: response has no valid cloudId", tenantURL)
	}
	return info.CloudID, nil, nil
}

// authorize sets the request's Authorization header and returns the OAuth
// access token it used ("" with a token). stale is an access token the API
// just rejected: it is replaced rather than reused.
func (c *LiveClient) authorize(ctx context.Context, req *http.Request, stale string) (string, error) {
	if c.oauth == nil {
		c.setAuth(req)
		return "", nil
	}
	tok, err := c.oauth.token(ctx, c.httpClient, stale)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return tok, nil
}

func (c *LiveClient) setAuth(req *http.Request) {
	if c.email != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(c.email + ":" + c.token))
		req.Header.Set("Authorization", "Basic "+cred)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

// do executes an HTTP request with auth, error handling, and retry with backoff.
func (c *LiveClient) do(ctx context.Context, method, path string, body io.Reader, result any) error {
	reqURL, err := c.apiURL(ctx, path)
	if err != nil {
		return err
	}

	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = io.ReadAll(body)
		if err != nil {
			return fmt.Errorf("read request body: %w", err)
		}
	}

	// stale is an OAuth access token the API rejected with 401 on this
	// call. The request is retried once with a freshly requested token:
	// a 401 means the request was not processed, so the retry is safe
	// for any method.
	var stale string
	for attempt := range maxRetries {
		var reqBody io.Reader
		if bodyBytes != nil {
			reqBody = bytes.NewReader(bodyBytes)
		}

		req, err := http.NewRequestWithContext(ctx, method, reqURL, reqBody)
		if err != nil {
			return fmt.Errorf("create request: %w", err)
		}

		usedToken, err := c.authorize(ctx, req, stale)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			// A connect error means the request was never sent, so it is
			// safe to retry for any method, including a comment POST.
			if isTransientError(err) && (isIdempotent(method, path) || isConnectError(err)) && attempt < maxRetries-1 {
				delay := c.retryWait(nil, attempt)
				logRetry(method+" "+path, attempt, nil, err, delay)
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return ctx.Err()
				}
				continue
			}
			// Any other transport error on a non-idempotent request may
			// have come after Jira received it. Mark it, so the write
			// methods can check whether it took effect (confirmWrite). A
			// caller's cancelled context is reported as is.
			if isTransientError(err) && !isIdempotent(method, path) && !isConnectError(err) && ctx.Err() == nil {
				return fmt.Errorf("http %s %s: %w: %w", method, path, err, errOutcomeUnknown)
			}
			return fmt.Errorf("http %s %s: %w", method, path, err)
		}

		if resp.StatusCode == http.StatusUnauthorized && usedToken != "" && stale == "" && attempt < maxRetries-1 {
			_ = resp.Body.Close()
			stale = usedToken
			continue
		}

		if isRetryable(resp, method, path) {
			_ = resp.Body.Close()
			if attempt == maxRetries-1 {
				return &APIError{
					StatusCode: resp.StatusCode,
					Message:    fmt.Sprintf("retryable error after %d attempts on %s %s", maxRetries, method, path),
				}
			}
			delay := c.retryWait(resp, attempt)
			logRetry(method+" "+path, attempt, resp, nil, delay)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}

		// For responses with no expected body (204, 200/201 with no result target).
		if result == nil {
			defer resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			return parseErrorResponse(resp)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			defer resp.Body.Close()
			if err := json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(result); err != nil {
				// Jira answered 2xx, so it applied the write, but the
				// response was cut short. Mark it errWriteApplied as well
				// as errOutcomeUnknown, so the write methods look for what
				// Jira applied and never send the write again.
				if isTransientError(err) && !isIdempotent(method, path) && ctx.Err() == nil {
					return fmt.Errorf("decode %s %s response: %w: %w: %w", method, path, err, errWriteApplied, errOutcomeUnknown)
				}
				return err
			}
			return nil
		}

		return parseErrorResponse(resp)
	}

	return fmt.Errorf("exhausted retries for %s %s", method, path)
}

// parseErrorResponse reads a Jira error response and returns an APIError.
func parseErrorResponse(resp *http.Response) error {
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	var errResp struct {
		ErrorMessages []string          `json:"errorMessages"`
		Errors        map[string]string `json:"errors"`
	}
	if json.Unmarshal(data, &errResp) == nil {
		var parts []string
		parts = append(parts, errResp.ErrorMessages...)
		for k, v := range errResp.Errors {
			parts = append(parts, fmt.Sprintf("%s: %s", k, v))
		}
		if len(parts) > 0 {
			return &APIError{StatusCode: resp.StatusCode, Message: strings.Join(parts, "; ")}
		}
	}
	return &APIError{StatusCode: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
}

func isRetryable(resp *http.Response, method, path string) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode >= 500 && resp.StatusCode <= 504 && isIdempotent(method, path) {
		return true
	}
	return false
}

func isTransientError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return false
}

// isConnectError reports whether err happened while opening the
// connection (DNS lookup or TCP connect, including connectTimeout), before
// any of the request was written.
func isConnectError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// retryErrorClass names the kind of failure a retry follows, so job logs
// tell a connection that never opened from a response that never came.
func retryErrorClass(resp *http.Response, err error) string {
	if resp != nil {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	var netErr net.Error
	timeout := errors.As(err, &netErr) && netErr.Timeout()
	switch {
	case isConnectError(err) && timeout:
		return "connect timeout"
	case isConnectError(err):
		return "connect error"
	case strings.Contains(err.Error(), "TLS handshake timeout"):
		return "TLS handshake timeout"
	case timeout:
		return "response timeout"
	default:
		return "connection error"
	}
}

// logRetry logs a failed attempt that is about to be retried. what names
// the request (method and path or URL); err is the transport error, or nil
// when resp carries a retryable status.
func logRetry(what string, attempt int, resp *http.Response, err error, delay time.Duration) {
	detail := ""
	if err != nil {
		detail = ": " + err.Error()
	}
	log.Printf("jira: %s: attempt %d/%d failed (%s)%s; retrying in %s",
		what, attempt+1, maxRetries, retryErrorClass(resp, err), detail, delay.Round(time.Millisecond))
}

func isIdempotent(method, path string) bool {
	if method == http.MethodGet || method == http.MethodHead ||
		method == http.MethodPut || method == http.MethodDelete {
		return true
	}
	// /search/jql is a read-only JQL search issued as a POST because the
	// query is passed in the request body; it's safe to retry like a GET.
	return method == http.MethodPost && path == "/search/jql"
}

// maxBackoffTotal is the longest total backoff retryDelay waits between
// maxRetries attempts without a Retry-After header: 2^attempt seconds at
// most after each attempt but the last.
const maxBackoffTotal = (1<<(maxRetries-1) - 1) * time.Second

func retryDelay(resp *http.Response, attempt int) time.Duration {
	const maxRetryAfterSecs = 300
	if resp != nil {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				if secs > maxRetryAfterSecs {
					secs = maxRetryAfterSecs
				}
				return time.Duration(secs) * time.Second
			}
		}
	}
	base := time.Duration(math.Pow(2, float64(attempt))) * time.Second
	half := base / 2
	return half + time.Duration(randutil.Int64N(int64(half)+1))
}

// ---------------------------------------------------------------------------
// API methods
// ---------------------------------------------------------------------------

// searchRequest is the POST body for /rest/api/3/search/jql.
type searchRequest struct {
	JQL           string   `json:"jql"`
	MaxResults    int      `json:"maxResults"`
	Fields        []string `json:"fields"`
	NextPageToken string   `json:"nextPageToken,omitempty"`
	Properties    []string `json:"properties,omitempty"`
}

// searchFields lists the issue fields SearchIssues requests. The poller
// reads "created", "labels", "reporter", "assignee", and "issuetype"
// (for normalized state.issue_type metadata). "project"
// carries the immutable project database ID, the Jira container identity
// for trace binding (ADR 0154), so search results hold the same identity
// as issue reads; GetIssue fetches it through its own request.
// Requesting fields explicitly (rather than "*all") bounds search payloads:
// with "*all", 50 issues per page each carrying full ADF descriptions,
// embedded first comment pages, attachments, and every custom field can
// plausibly exceed the client's 10MB decode cap — and since a failed
// search aborts the whole cycle with the same data returning every time,
// that failure mode would wedge the poller for the entire project.
var searchFields = []string{"summary", "status", "labels", "reporter", "creator", "assignee", "created", "updated", "project", "issuetype"}

// maxSearchPages limits pagination to prevent unbounded memory growth
// from overly broad JQL queries.
const maxSearchPages = 200

// ErrSearchTruncated is returned by SearchIssues, together with the issues
// it read, when the search still had results after maxSearchPages pages.
var ErrSearchTruncated = errors.New("search stopped at the page limit with results remaining")

// SearchIssues executes a JQL search and returns up to limit matching
// issues, using the POST /rest/api/3/search/jql endpoint with cursor-based
// pagination (nextPageToken + isLast). Pagination stops as soon as limit
// issues have been collected, so a limit smaller than the full match set
// bounds API cost rather than fetching everything and truncating
// afterward. A limit <= 0 fetches all matching issues, capped at
// maxSearchPages pages (10,000 issues at 50 per page) to prevent unbounded
// memory growth. A search cut short by that cap returns the issues read so
// far with ErrSearchTruncated, so the caller can tell a cut from a complete
// result.
//
// properties names issue entity properties to return with each issue in
// Issue.Properties (Jira returns at most five), so a caller that needs one
// property per issue does not read it with a call per issue.
//
// This endpoint is eventually consistent: Atlassian documents that recent
// updates might not be immediately visible in results. For the poller that
// means an issue can appear, re-sort under ORDER BY updated, or show a
// stale updated value a cycle late. The poller skips an issue whose row's
// updated is not after its checkpoint (ADR 0160), so a stale row only
// delays the issue to a later cycle. A look raises the checkpoint to the
// row's updated value only after the direct comment/changelog GETs, and
// relies on them being at least as fresh as the row; if they lag it, an
// entry can be skipped. Do not "fix" ordering assumptions by trusting
// search freshness.
func (c *LiveClient) SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]Issue, error) {
	var all []Issue
	var nextPageToken string
	for page := 0; page < maxSearchPages; page++ {
		// Changelog is deliberately not expanded here: the response types
		// have nowhere to decode it, and the poller fetches changelog
		// per-selected-issue via ListChangelog, so expanding it for every
		// candidate would only inflate search payloads.
		body := searchRequest{
			JQL:           jql,
			MaxResults:    50,
			Fields:        searchFields,
			NextPageToken: nextPageToken,
			Properties:    properties,
		}
		bodyJSON, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal search request: %w", err)
		}
		var result SearchResult
		if err := c.do(ctx, http.MethodPost, "/search/jql", bytes.NewReader(bodyJSON), &result); err != nil {
			return nil, fmt.Errorf("search issues: %w", err)
		}
		all = append(all, result.Issues...)
		if limit > 0 && len(all) >= limit {
			return all[:limit], nil
		}
		if result.IsLast || len(result.Issues) == 0 || result.NextPageToken == "" {
			return all, nil
		}
		nextPageToken = result.NextPageToken
	}
	return all, ErrSearchTruncated
}

// boundedSearchPageSize is the page size SearchIssuesBounded requests.
const boundedSearchPageSize = 100

// SearchIssuesBounded runs a JQL search requesting only fields and reads at
// most maxResults issues, following the nextPageToken cursor. complete is
// true only when Jira reported the last page (isLast) within that bound,
// so a caller can tell an exhausted search from one cut short: reaching
// maxResults with results possibly remaining, or the maxSearchPages
// safety cap, returns the issues read with complete false. A response
// that reports more results without a nextPageToken cannot be continued
// and is an error, never an empty or complete result. maxResults must be
// positive.
//
// Like SearchIssues, this endpoint is eventually consistent: an issue
// created moments ago may be missing from the results.
func (c *LiveClient) SearchIssuesBounded(ctx context.Context, jql string, fields []string, maxResults int) (issues []Issue, complete bool, err error) {
	if maxResults <= 0 {
		return nil, false, fmt.Errorf("search issues: maxResults must be positive, got %d", maxResults)
	}
	var all []Issue
	var nextPageToken string
	for page := range maxSearchPages {
		bodyJSON, err := json.Marshal(searchRequest{
			JQL:           jql,
			MaxResults:    min(boundedSearchPageSize, maxResults-len(all)),
			Fields:        fields,
			NextPageToken: nextPageToken,
		})
		if err != nil {
			return nil, false, fmt.Errorf("marshal search request: %w", err)
		}
		var result SearchResult
		if err := c.do(ctx, http.MethodPost, "/search/jql", bytes.NewReader(bodyJSON), &result); err != nil {
			return nil, false, fmt.Errorf("search issues (page %d): %w", page+1, err)
		}
		all = append(all, result.Issues...)
		if result.IsLast {
			if len(all) > maxResults {
				return all[:maxResults], false, nil
			}
			return all, true, nil
		}
		if result.NextPageToken == "" {
			return nil, false, fmt.Errorf("search issues (page %d): response reports more results but has no nextPageToken", page+1)
		}
		if len(all) >= maxResults {
			return all[:maxResults], false, nil
		}
		nextPageToken = result.NextPageToken
	}
	return all, false, nil
}

// GetIssue fetches a single issue by ID or key.
func (c *LiveClient) GetIssue(ctx context.Context, issueIDOrKey string) (*Issue, error) {
	var issue Issue
	path := "/issue/" + url.PathEscape(issueIDOrKey)
	if err := c.do(ctx, http.MethodGet, path, nil, &issue); err != nil {
		return nil, fmt.Errorf("get issue %s: %w", issueIDOrKey, err)
	}
	return &issue, nil
}

// AddIssueLabel adds a label without replacing any existing labels. If the
// issue already has it, no update is sent (and no changelog entry is created).
func (c *LiveClient) AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error {
	issue, err := c.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if slices.Contains(issue.Fields.Labels, label) {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"update": map[string]any{"labels": []map[string]string{{"add": label}}},
	})
	if err != nil {
		return fmt.Errorf("marshal label update: %w", err)
	}
	if err := c.do(ctx, http.MethodPut, "/issue/"+url.PathEscape(issueIDOrKey), bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("add label to issue %s: %w", issueIDOrKey, err)
	}
	return nil
}

// RemoveIssueLabel removes a label without replacing the other labels. If
// the issue does not have it, no update is sent (and no changelog entry is
// created).
func (c *LiveClient) RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error {
	issue, err := c.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if !slices.Contains(issue.Fields.Labels, label) {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"update": map[string]any{"labels": []map[string]string{{"remove": label}}},
	})
	if err != nil {
		return fmt.Errorf("marshal label update: %w", err)
	}
	if err := c.do(ctx, http.MethodPut, "/issue/"+url.PathEscape(issueIDOrKey), bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("remove label from issue %s: %w", issueIDOrKey, err)
	}
	return nil
}

// labelSuggestions is the response of GET
// /rest/api/3/jql/autocompletedata/suggestions.
type labelSuggestions struct {
	Results []struct {
		Value string `json:"value"`
	} `json:"results"`
}

// labelSearchLimit bounds the issues LabelExists reads from its JQL
// fallback. JQL may match labels without regard to case, so the issues it
// returns are checked for an exact match.
const labelSearchLimit = 50

// LabelExists reports whether Jira knows label (labels already used on the
// site), matched exactly. Jira labels need no definition, so the labels in
// use are the only record of which labels Jira knows.
//
// The site's full label list (GET /rest/api/3/label) cannot be filtered
// and can hold more labels than a client may page through, so it is not
// read. Instead Jira's JQL value suggestions for the labels field, which
// are filtered by prefix on the server, are checked for an exact match.
// Suggestions are capped, so a label with many longer labels sharing its
// prefix can be missing from them; when it is, a JQL search for at most
// labelSearchLimit issues carrying the label decides. That search only
// sees issues the caller can browse and may lag a label applied moments
// ago. When the search is cut short without an exact match, the answer
// is unknown, so an error wrapping forge.ErrPaginationLimit is returned
// rather than reporting the label absent.
func (c *LiveClient) LabelExists(ctx context.Context, label string) (bool, error) {
	query := url.Values{"fieldName": {"labels"}, "fieldValue": {label}}
	var suggestions labelSuggestions
	if err := c.do(ctx, http.MethodGet, "/jql/autocompletedata/suggestions?"+query.Encode(), nil, &suggestions); err != nil {
		return false, fmt.Errorf("suggest labels: %w", err)
	}
	for _, s := range suggestions.Results {
		if s.Value == label {
			return true, nil
		}
	}
	issues, complete, err := c.SearchIssuesBounded(ctx, "labels = "+jqlQuote(label), []string{"labels"}, labelSearchLimit)
	if err != nil {
		return false, fmt.Errorf("search issues labelled %q: %w", label, err)
	}
	for _, issue := range issues {
		if slices.Contains(issue.Fields.Labels, label) {
			return true, nil
		}
	}
	if !complete {
		return false, fmt.Errorf("search issues labelled %q: no exact match in the first %d issues: %w", label, labelSearchLimit, forge.ErrPaginationLimit)
	}
	return false, nil
}

// CreateIssueInput describes a new Jira issue for CreateIssue.
type CreateIssueInput struct {
	// ProjectKey is the key of the project the issue is created in (e.g. "PROJ").
	ProjectKey string
	// IssueType selects the issue type: an all-digit value is sent as the
	// issue type ID (e.g. "10003"), anything else as the issue type name
	// (e.g. "Sub-task"). Jira requires an issue type on every create.
	IssueType string
	// ParentKey, when non-empty, is the key of the parent issue (e.g.
	// "PROJ-42"), as required for sub-task issue types.
	ParentKey string
	// Summary is the issue title.
	Summary string
	// Description is markdown; it is converted to ADF before being sent.
	// An empty description is omitted from the request.
	Description string
}

// issueTypeRef returns the issuetype field for a create-issue request:
// {"id": ...} for an all-digit value, {"name": ...} otherwise.
func issueTypeRef(issueType string) map[string]string {
	isID := issueType != ""
	for _, r := range issueType {
		if r < '0' || r > '9' {
			isID = false
			break
		}
	}
	if isID {
		return map[string]string{"id": issueType}
	}
	return map[string]string{"name": issueType}
}

// CreateIssue creates a new issue (POST /rest/api/3/issue) and returns
// its ID and key. Rate limits are retried because Jira rejected the request.
// Server errors are not retried because a create is not idempotent and a
// retry could create a duplicate issue. The issue carries a unique write ID
// as an issue property (writeIDPropertyKey). When the request fails after
// it may have been sent, CreateIssue searches the project for an issue
// with that write ID (see confirmWrite and findCreatedIssue). If the failure
// came before any response, it creates the issue again once when the search
// finds none. If Jira answered 2xx and only reading the response failed, the
// issue exists, so it is never created again: when the search does not find
// it, CreateIssue returns an error saying it was created but its result
// could not be read. The search can lag, so that case is possible.
func (c *LiveClient) CreateIssue(ctx context.Context, in CreateIssueInput) (*CreatedIssue, error) {
	fields := map[string]any{
		"project":   map[string]string{"key": in.ProjectKey},
		"issuetype": issueTypeRef(in.IssueType),
		"summary":   in.Summary,
	}
	if in.ParentKey != "" {
		fields["parent"] = map[string]string{"key": in.ParentKey}
	}
	if strings.TrimSpace(in.Description) != "" {
		adf, err := MarkdownToADF(in.Description)
		if err != nil {
			return nil, fmt.Errorf("convert issue description to ADF: %w", err)
		}
		fields["description"] = adf
	}
	writeID := newWriteID()
	reqBody, err := json.Marshal(map[string]any{
		"fields":     fields,
		"properties": []EntityPropertyValue{{Key: writeIDPropertyKey, Value: writeIDValue(writeID)}},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal create issue request: %w", err)
	}
	write := func() (*CreatedIssue, error) {
		var created CreatedIssue
		if err := c.do(ctx, http.MethodPost, "/issue", bytes.NewReader(reqBody), &created); err != nil {
			return nil, err
		}
		return &created, nil
	}
	find := func(ctx context.Context) (*CreatedIssue, bool, error) {
		return c.findCreatedIssue(ctx, in.ProjectKey, writeID)
	}
	created, err := confirmWrite(ctx, c, "POST /issue", writeID, write, find)
	if err != nil {
		return nil, fmt.Errorf("create issue in project %q: %w", in.ProjectKey, err)
	}
	return created, nil
}

// createdIssueCheckLimit bounds how many of the caller's newest issues
// findCreatedIssue reads.
const createdIssueCheckLimit = 50

// findCreatedIssue looks for an issue in project, created by the caller in
// the last few minutes, whose writeIDPropertyKey property is writeID. Jira
// cannot search by an entity property that no app indexes, so it reads
// the caller's newest issues with the property and matches it here. Search
// is eventually consistent, so a just-created issue can be missing for a
// moment; confirmWrite checks more than once.
func (c *LiveClient) findCreatedIssue(ctx context.Context, project, writeID string) (*CreatedIssue, bool, error) {
	jql := "project = " + jqlQuote(project) + " AND creator = currentUser() AND created >= -15m ORDER BY created DESC"
	issues, err := c.SearchIssues(ctx, jql, createdIssueCheckLimit, writeIDPropertyKey)
	if err != nil {
		return nil, false, err
	}
	for _, issue := range issues {
		if hasWriteID(issue.Properties[writeIDPropertyKey], writeID) {
			return &CreatedIssue{ID: issue.ID, Key: issue.Key, Self: issue.Self}, true, nil
		}
	}
	return nil, false, nil
}

// jqlQuote quotes s as a JQL string literal, escaping backslashes and
// double quotes.
func jqlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// GetStatus fetches a single status by ID or name, including its
// statusCategory. Used to classify changelog status transitions by category
// rather than by matching locale/workflow-specific status name substrings.
func (c *LiveClient) GetStatus(ctx context.Context, idOrName string) (*Status, error) {
	var status Status
	path := "/status/" + url.PathEscape(idOrName)
	if err := c.do(ctx, http.MethodGet, path, nil, &status); err != nil {
		return nil, fmt.Errorf("get status %s: %w", idOrName, err)
	}
	return &status, nil
}

// maxListPages limits per-issue and per-group pagination (comments,
// changelog, group members) to prevent unbounded memory growth from
// issues or groups with very large histories, mirroring maxSearchPages.
// Comments and changelog fetch 100 items per page (10,000-entry cap);
// group members fetch 50 per page — that endpoint's documented maximum —
// for a 5,000-member cap.
//
// These endpoints paginate oldest-first, so hitting the cap hides the
// NEWEST items — the ones the poller cares about — which is why the cap
// is logged loudly when reached rather than silently truncating.
const maxListPages = 100

// ListComments fetches all comments on an issue, exhausting pagination up
// to maxListPages pages. Comments include entity properties via
// ?expand=properties so callers can match sticky markers stored as
// comment properties instead of scanning body text.
func (c *LiveClient) ListComments(ctx context.Context, issueIDOrKey string) ([]Comment, error) {
	all, complete, err := c.ListCommentsWithCompleteness(ctx, issueIDOrKey)
	if err != nil {
		return nil, err
	}
	if !complete {
		log.Printf("WARNING: comment listing for %s truncated at %d pages; newer comments beyond the cap are invisible to the poller", issueIDOrKey, maxListPages)
	}
	return all, nil
}

// ListCommentsWithCompleteness fetches an issue's comments, oldest first,
// like ListComments, and reports whether the listing is complete. complete
// is false when the maxListPages cap stopped the listing with comments
// remaining; the comments read so far are still returned, so a caller can
// use them while telling the reader the list is cut short.
func (c *LiveClient) ListCommentsWithCompleteness(ctx context.Context, issueIDOrKey string) (comments []Comment, complete bool, err error) {
	var all []Comment
	startAt := 0
	for range maxListPages {
		path := fmt.Sprintf("/issue/%s/comment?orderBy=created&maxResults=100&startAt=%d&expand=properties",
			url.PathEscape(issueIDOrKey), startAt)
		var result CommentPage
		if err := c.do(ctx, http.MethodGet, path, nil, &result); err != nil {
			return nil, false, fmt.Errorf("list comments for %s (startAt=%d): %w", issueIDOrKey, startAt, err)
		}
		all = append(all, result.Comments...)
		if startAt+len(result.Comments) >= result.Total || len(result.Comments) == 0 {
			return all, true, nil
		}
		startAt += len(result.Comments)
	}
	return all, false, nil
}

// ListNewestComments fetches the newest n comments of an issue, oldest
// first, and the issue's total comment count as Jira reports it. It reads
// newest-first (orderBy=-created), so unlike ListCommentsWithCompleteness
// it reaches the latest comments however many the issue has.
func (c *LiveClient) ListNewestComments(ctx context.Context, issueIDOrKey string, n int) ([]Comment, int, error) {
	if n <= 0 {
		return nil, 0, fmt.Errorf("list newest comments for %s: n must be positive, got %d", issueIDOrKey, n)
	}
	var newest []Comment
	total := 0
	for startAt := 0; len(newest) < n; {
		pageSize := min(n-len(newest), 100)
		path := fmt.Sprintf("/issue/%s/comment?orderBy=-created&maxResults=%d&startAt=%d&expand=properties",
			url.PathEscape(issueIDOrKey), pageSize, startAt)
		var result CommentPage
		if err := c.do(ctx, http.MethodGet, path, nil, &result); err != nil {
			return nil, 0, fmt.Errorf("list newest comments for %s (startAt=%d): %w", issueIDOrKey, startAt, err)
		}
		total = result.Total
		newest = append(newest, result.Comments...)
		if len(result.Comments) == 0 || startAt+len(result.Comments) >= result.Total {
			break
		}
		startAt += len(result.Comments)
	}
	if len(newest) > n {
		newest = newest[:n]
	}
	slices.Reverse(newest)
	return newest, total, nil
}

// commentRequest is the request body shape for creating or updating a
// comment: Jira Cloud only accepts a comment body in ADF, not markdown.
type commentRequest struct {
	Body       map[string]any    `json:"body"`
	Properties []CommentProperty `json:"properties,omitempty"`
}

// CreateComment adds a new comment to an issue. body is markdown; it's
// converted to ADF before being sent, since Jira Cloud doesn't accept
// markdown directly.
func (c *LiveClient) CreateComment(ctx context.Context, issueIDOrKey, body string) (*Comment, error) {
	return c.CreateCommentWithProperties(ctx, issueIDOrKey, body, nil)
}

// CreateCommentWithProperties adds a new comment to an issue with
// optional entity properties. body is markdown; it's converted to ADF
// before being sent, since Jira Cloud doesn't accept markdown directly.
// Properties are stored alongside the comment and are invisible in the
// Jira UI; they are used for sticky-comment marker storage.
//
// Every comment also carries a unique write ID as a comment property
// (writeIDPropertyKey). When the request fails after it may have been
// sent, the issue's newest comments are checked for that write ID: a
// comment found is returned. If none is found and the failure came before
// any response, the comment is posted once more with the same write ID. If
// Jira answered 2xx and only reading the response failed, the comment
// exists, so it is never posted again: CreateCommentWithProperties returns
// an error saying it was applied but its result could not be read (see
// confirmWrite).
func (c *LiveClient) CreateCommentWithProperties(ctx context.Context, issueIDOrKey, body string, properties []CommentProperty) (*Comment, error) {
	adf, err := MarkdownToADF(body)
	if err != nil {
		return nil, fmt.Errorf("convert comment body to ADF: %w", err)
	}
	writeID := newWriteID()
	props := append(slices.Clone(properties), CommentProperty{Key: writeIDPropertyKey, Value: writeIDValue(writeID)})
	req := commentRequest{Body: adf, Properties: props}
	reqBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal create comment request: %w", err)
	}
	path := "/issue/" + url.PathEscape(issueIDOrKey) + "/comment"
	write := func() (*Comment, error) {
		var comment Comment
		if err := c.do(ctx, http.MethodPost, path, bytes.NewReader(reqBody), &comment); err != nil {
			return nil, err
		}
		return &comment, nil
	}
	find := func(ctx context.Context) (*Comment, bool, error) {
		return c.findComment(ctx, issueIDOrKey, writeID)
	}
	comment, err := confirmWrite(ctx, c, "POST "+path, writeID, write, find)
	if err != nil {
		return nil, fmt.Errorf("create comment on %s: %w", issueIDOrKey, err)
	}
	return comment, nil
}

// commentCheckLimit is how many of an issue's newest comments findComment
// reads. Comments posted by others between the write and the check push
// it back, so this leaves room for a busy issue.
const commentCheckLimit = 50

// findComment looks among the issue's newest comments for one whose
// writeIDPropertyKey property is writeID.
func (c *LiveClient) findComment(ctx context.Context, issueIDOrKey, writeID string) (*Comment, bool, error) {
	comments, _, err := c.ListNewestComments(ctx, issueIDOrKey, commentCheckLimit)
	if err != nil {
		return nil, false, err
	}
	for i := range comments {
		for _, p := range comments[i].Properties {
			if p.Key == writeIDPropertyKey && hasWriteID(p.Value, writeID) {
				return &comments[i], true, nil
			}
		}
	}
	return nil, false, nil
}

// UpdateComment replaces the body of an existing comment. body is
// markdown; it's converted to ADF before being sent, for the same reason
// as CreateComment.
func (c *LiveClient) UpdateComment(ctx context.Context, issueIDOrKey, commentID, body string) error {
	adf, err := MarkdownToADF(body)
	if err != nil {
		return fmt.Errorf("convert comment body to ADF: %w", err)
	}
	reqBody, err := json.Marshal(commentRequest{Body: adf})
	if err != nil {
		return fmt.Errorf("marshal update comment request: %w", err)
	}
	path := "/issue/" + url.PathEscape(issueIDOrKey) + "/comment/" + url.PathEscape(commentID)
	if err := c.do(ctx, http.MethodPut, path, bytes.NewReader(reqBody), nil); err != nil {
		return fmt.Errorf("update comment %s on %s: %w", commentID, issueIDOrKey, err)
	}
	return nil
}

// GetCommentProperty retrieves the value of an entity property on a
// comment. Returns forge.ErrNotFound (wrapped) if the property does not
// exist.
func (c *LiveClient) GetCommentProperty(ctx context.Context, issueIDOrKey, commentID, propertyKey string) (json.RawMessage, error) {
	path := fmt.Sprintf("/comment/%s/properties/%s",
		url.PathEscape(commentID), url.PathEscape(propertyKey))
	var prop EntityPropertyValue
	if err := c.do(ctx, http.MethodGet, path, nil, &prop); err != nil {
		return nil, fmt.Errorf("get comment property %s on comment %s of %s: %w", propertyKey, commentID, issueIDOrKey, err)
	}
	return prop.Value, nil
}

// SetCommentProperty sets (creates or updates) an entity property on a
// comment. Used to store sticky-comment markers in a location invisible
// to Jira users.
func (c *LiveClient) SetCommentProperty(ctx context.Context, issueIDOrKey, commentID, propertyKey string, value any) error {
	path := fmt.Sprintf("/comment/%s/properties/%s",
		url.PathEscape(commentID), url.PathEscape(propertyKey))
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal comment property value: %w", err)
	}
	if err := c.do(ctx, http.MethodPut, path, bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("set comment property %s on comment %s of %s: %w", propertyKey, commentID, issueIDOrKey, err)
	}
	return nil
}

// DeleteComment removes a comment by ID from the given issue.
func (c *LiveClient) DeleteComment(ctx context.Context, issueIDOrKey, commentID string) error {
	path := "/issue/" + url.PathEscape(issueIDOrKey) + "/comment/" + url.PathEscape(commentID)
	if err := c.do(ctx, http.MethodDelete, path, nil, nil); err != nil {
		return fmt.Errorf("delete comment %s on %s: %w", commentID, issueIDOrKey, err)
	}
	return nil
}

// issueLinkRequest is the POST body for /rest/api/3/issueLink.
type issueLinkRequest struct {
	Type         issueLinkTypeRef `json:"type"`
	InwardIssue  issueRef         `json:"inwardIssue"`
	OutwardIssue issueRef         `json:"outwardIssue"`
}

type issueLinkTypeRef struct {
	Name string `json:"name"`
}

type issueRef struct {
	Key string `json:"key"`
}

// LinkIssues creates a typed link between two issues via
// POST /rest/api/3/issueLink. linkTypeName is the instance-specific link
// type name (e.g. "Blocks", "Relates", "Cloners") and is passed through
// verbatim. Jira records the link in the link type's outward direction
// from inwardIssueKey to outwardIssueKey: for "Blocks", inwardIssueKey
// blocks outwardIssueKey.
func (c *LiveClient) LinkIssues(ctx context.Context, inwardIssueKey, outwardIssueKey, linkTypeName string) error {
	reqBody, err := json.Marshal(issueLinkRequest{
		Type:         issueLinkTypeRef{Name: linkTypeName},
		InwardIssue:  issueRef{Key: inwardIssueKey},
		OutwardIssue: issueRef{Key: outwardIssueKey},
	})
	if err != nil {
		return fmt.Errorf("marshal issue link request: %w", err)
	}
	if err := c.do(ctx, http.MethodPost, "/issueLink", bytes.NewReader(reqBody), nil); err != nil {
		return fmt.Errorf("link %s to %s (%s): %w", inwardIssueKey, outwardIssueKey, linkTypeName, err)
	}
	return nil
}

// ListChangelog fetches all changelog entries for an issue, exhausting
// pagination up to maxListPages pages.
func (c *LiveClient) ListChangelog(ctx context.Context, issueIDOrKey string) ([]ChangelogEntry, error) {
	all, complete, err := c.ListChangelogWithCompleteness(ctx, issueIDOrKey)
	if err != nil {
		return nil, err
	}
	if !complete {
		log.Printf("WARNING: changelog listing for %s truncated at %d pages; newer entries beyond the cap are invisible to the poller", issueIDOrKey, maxListPages)
	}
	return all, nil
}

// ListChangelogWithCompleteness fetches an issue's changelog entries,
// oldest first, like ListChangelog, and reports whether the listing is
// complete. complete is false when the maxListPages cap stopped the
// listing with newer entries left unread.
func (c *LiveClient) ListChangelogWithCompleteness(ctx context.Context, issueIDOrKey string) (entries []ChangelogEntry, complete bool, err error) {
	startAt := 0
	for range maxListPages {
		path := fmt.Sprintf("/issue/%s/changelog?maxResults=100&startAt=%d",
			url.PathEscape(issueIDOrKey), startAt)
		var result changelogPage
		if err := c.do(ctx, http.MethodGet, path, nil, &result); err != nil {
			return nil, false, fmt.Errorf("list changelog for %s (startAt=%d): %w", issueIDOrKey, startAt, err)
		}
		entries = append(entries, result.Values...)
		if result.IsLast || len(result.Values) == 0 {
			return entries, true, nil
		}
		startAt += len(result.Values)
	}
	return entries, false, nil
}

// GetEntityProperty retrieves the value of an entity property on an issue.
// Returns forge.ErrNotFound (wrapped) if the property does not exist.
func (c *LiveClient) GetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string) (json.RawMessage, error) {
	path := fmt.Sprintf("/issue/%s/properties/%s",
		url.PathEscape(issueIDOrKey), url.PathEscape(propertyKey))
	var prop EntityPropertyValue
	if err := c.do(ctx, http.MethodGet, path, nil, &prop); err != nil {
		return nil, fmt.Errorf("get entity property %s on %s: %w", propertyKey, issueIDOrKey, err)
	}
	return prop.Value, nil
}

// SetEntityProperty sets (creates or updates) an entity property on an issue.
func (c *LiveClient) SetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string, value any) error {
	path := fmt.Sprintf("/issue/%s/properties/%s",
		url.PathEscape(issueIDOrKey), url.PathEscape(propertyKey))
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal entity property value: %w", err)
	}
	if err := c.do(ctx, http.MethodPut, path, bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("set entity property %s on %s: %w", propertyKey, issueIDOrKey, err)
	}
	return nil
}

// DeleteEntityProperty removes an entity property from an issue.
func (c *LiveClient) DeleteEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string) error {
	path := fmt.Sprintf("/issue/%s/properties/%s",
		url.PathEscape(issueIDOrKey), url.PathEscape(propertyKey))
	if err := c.do(ctx, http.MethodDelete, path, nil, nil); err != nil {
		return fmt.Errorf("delete entity property %s on %s: %w", propertyKey, issueIDOrKey, err)
	}
	return nil
}

// RolePriority returns the priority of a Jira project role name. Higher
// values take precedence when a user appears in multiple roles.
//
// KNOWN LIMITATION (intentional for the MVP): matches by role name, not by
// the project's permission scheme. See mapJiraRole in internal/jirapoll and
// docs/guides/user/jira-integration.md#actor-role-resolution.
func RolePriority(roleName string) int {
	switch strings.ToLower(roleName) {
	case "administrators":
		return 2
	case "developers":
		return 1
	default:
		return 0
	}
}

// GetProjectRoleActors returns the direct users and group assignments
// for each project role without enumerating group members. This avoids
// the 100-page pagination cap on the group/member endpoint that used to
// truncate large groups. Callers combine the returned structure with
// GetUserGroups for per-actor resolution.
func (c *LiveClient) GetProjectRoleActors(ctx context.Context, projectKey string) (map[string]ProjectRoleActors, error) {
	path := fmt.Sprintf("/project/%s/role", url.PathEscape(projectKey))
	var roleList ProjectRoleList
	if err := c.do(ctx, http.MethodGet, path, nil, &roleList); err != nil {
		return nil, fmt.Errorf("list project roles for %s: %w", projectKey, err)
	}

	result := make(map[string]ProjectRoleActors)
	for roleName, roleURL := range roleList {
		idx := strings.LastIndex(roleURL, "/")
		if idx < 0 || idx == len(roleURL)-1 {
			log.Printf("WARNING: role %s for project %s has an unparseable URL %q; skipping (its actors will resolve to external)", roleName, projectKey, roleURL)
			continue
		}
		roleID := roleURL[idx+1:]

		detailPath := fmt.Sprintf("/project/%s/role/%s",
			url.PathEscape(projectKey), url.PathEscape(roleID))
		var detail ProjectRoleDetail
		if err := c.do(ctx, http.MethodGet, detailPath, nil, &detail); err != nil {
			return nil, fmt.Errorf("get project role %s (id %s): %w", roleName, roleID, err)
		}

		actors := ProjectRoleActors{DirectUsers: make(map[string]bool)}
		for _, actor := range detail.Actors {
			if actor.ActorUser != nil && actor.ActorUser.AccountID != "" {
				actors.DirectUsers[actor.ActorUser.AccountID] = true
			}
			if actor.Type == "atlassian-group-role-actor" && actor.ActorGroup != nil && actor.ActorGroup.GroupID != "" {
				actors.GroupIDs = append(actors.GroupIDs, actor.ActorGroup.GroupID)
			}
		}
		result[roleName] = actors
	}

	return result, nil
}

// maxExpectedUserGroups is a sanity bound on GetUserGroups's response, not
// a real Jira limit: per Atlassian's REST v3 reference
// (https://developer.atlassian.com/cloud/jira/platform/rest/v3/api-group-users/#api-rest-api-3-user-groups-get),
// GET /user/groups returns the user's full group list unpaginated. If
// that assumption is ever wrong for some account, silently truncating
// here would resolve that actor's role incorrectly with no signal, so a
// suspiciously large response logs a WARNING instead of failing quietly.
const maxExpectedUserGroups = 200

// GetUserGroups returns the groups that the specified user belongs to,
// for per-actor role resolution that is not subject to the group/member
// pagination cap (see GetProjectRoleActors).
func (c *LiveClient) GetUserGroups(ctx context.Context, accountID string) ([]UserGroupInfo, error) {
	path := fmt.Sprintf("/user/groups?accountId=%s", url.QueryEscape(accountID))
	var groups []UserGroupInfo
	if err := c.do(ctx, http.MethodGet, path, nil, &groups); err != nil {
		return nil, fmt.Errorf("get user groups for %s: %w", accountID, err)
	}
	if len(groups) > maxExpectedUserGroups {
		log.Printf("WARNING: user %s belongs to %d groups (>%d expected); if this endpoint paginates after all, some groups may be missing from role resolution", accountID, len(groups), maxExpectedUserGroups)
	}
	return groups, nil
}

// GetMyself returns the currently authenticated user.
func (c *LiveClient) GetMyself(ctx context.Context) (*User, error) {
	var user User
	if err := c.do(ctx, http.MethodGet, "/myself", nil, &user); err != nil {
		return nil, fmt.Errorf("get myself: %w", c.hintMissingUserScope(err))
	}
	return &user, nil
}

// hintMissingUserScope names read:jira-user when a client-credentials
// preflight is refused. A token's 401 stays unchanged: it is a bad secret,
// and the same status from the token endpoint is a different error.
func (c *LiveClient) hintMissingUserScope(err error) error {
	if c == nil || c.oauth == nil || err == nil {
		return err
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		// A client-credentials 401 is a missing read:jira-user scope or a bad secret.
		return fmt.Errorf("%w: the OAuth app needs the read:jira-user scope, or the client secret is wrong", err)
	case http.StatusForbidden:
		return fmt.Errorf("%w: the OAuth app needs the read:jira-user scope", err)
	default:
		return err
	}
}
