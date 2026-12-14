package mintclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/oidcfetch"
	"github.com/fullsend-ai/fullsend/internal/retry"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var httpClient HTTPDoer = &http.Client{Timeout: 30 * time.Second}

// MaxMintDuration is a practical upper bound on how long a single
// MintToken call can take, informed by its retry schedule: fetchOIDCJWT
// retries within oidcRetry (exponential backoff capped at 8s, and no new
// attempt started more than 60s after the first — see oidcRetry), and callMint retries up to 5 times (1s+2s+4s+8s
// backoff). Each HTTP round trip is individually bounded by httpClient's
// 30s timeout (see retry.Do, fetchOIDCJWT, callMint).
//
// The OIDC phase therefore ends within about 60s plus one attempt (at most
// 90s even if that final attempt hangs for the full client timeout), and
// callMint adds 15s of backoff on top. The literal worst case — every
// callMint attempt also hanging for the full 30s client timeout — is far
// longer, unrealistically long for a caller to wait out during teardown.
// In practice an outage produces fast failing responses dominated by the
// backoff schedule, not attempts that each hang the full client timeout,
// so MaxMintDuration is a documented practical ceiling rather than that
// literal worst case: comfortably above the ~75s backoff-dominated
// estimate (a minute-long OIDC endpoint outage followed by a few mint
// retries), while remaining well inside a CI job's own timeout.
//
// Callers that bound MintToken with a context deadline (e.g. the
// post-script remint in internal/cli, #7231) should use at least this
// value: a shorter bound routinely cuts off retries the client itself
// would have completed.
const MaxMintDuration = 120 * time.Second

// HTTPDoer abstracts http.Client for testability.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// defaultAudience is the canonical OIDC audience for the fullsend
// token mint. Duplicated from mintconsts.OIDCAudience so this package
// does not import the nested mintcore module (mintconsts lives inside
// that module even though it has no mintcore imports of its own).
const defaultAudience = "fullsend-mint"

// MintRequest holds the parameters for minting a token via the fullsend mint service.
type MintRequest struct {
	MintURL   string
	Role      string
	Level     string   // optional: privilege level ("read" or "write"); server defaults to "write" when empty
	Repos     []string // required: specific repo names, or ["*"] for installation-wide token
	TargetOrg string   // optional: cross-org mint when set and differs from caller org
	Audience  string
}

// MintResult holds the minted token and its expiry.
type MintResult struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// envLookup is overridden in tests.
var envLookup = os.Getenv

// MintToken obtains a fresh GitHub App installation token by exchanging a
// GitHub Actions OIDC JWT with the fullsend token mint service.
//
// It reads ACTIONS_ID_TOKEN_REQUEST_URL and ACTIONS_ID_TOKEN_REQUEST_TOKEN
// from the environment. These are set automatically by GitHub Actions when
// the job declares id-token: write permission.
func MintToken(ctx context.Context, req MintRequest) (*MintResult, error) {
	if req.MintURL == "" {
		return nil, fmt.Errorf("mint URL is required")
	}
	parsed, err := url.Parse(req.MintURL)
	if err != nil {
		return nil, fmt.Errorf("invalid mint URL: %w", err)
	}
	isLocalhost := parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1"
	if parsed.Scheme != "https" && !isLocalhost {
		return nil, fmt.Errorf("mint URL must use HTTPS")
	}
	if req.Role == "" {
		return nil, fmt.Errorf("role is required")
	}
	if len(req.Repos) == 0 {
		return nil, fmt.Errorf("repos is required")
	}
	audience := req.Audience
	if audience == "" {
		audience = defaultAudience
	}

	ctx, span := startClientSpan(ctx, "fullsend.mint.token",
		attribute.String("http.request.method", http.MethodPost),
		attribute.String("server.address", parsed.Hostname()),
		attribute.String("fullsend.mint.role", req.Role),
		attribute.Int("fullsend.mint.repo_count", len(req.Repos)),
	)
	defer span.End()

	oidcJWT, err := fetchOIDCJWT(ctx, audience)
	if err != nil {
		recordSpanError(span, "oidc_token_request", err)
		return nil, fmt.Errorf("fetching OIDC JWT: %w", err)
	}

	result, err := callMint(ctx, req.MintURL, oidcJWT, req)
	if err != nil {
		recordSpanError(span, "mint_request", err)
		return nil, fmt.Errorf("calling mint service: %w", err)
	}

	return result, nil
}

// tracerName is the instrumentation scope for mint client spans.
const tracerName = "github.com/fullsend-ai/fullsend/internal/mintclient"

// startClientSpan starts a client span using the tracer provider of the
// span already active in ctx. Without an active span the provider is a
// no-op, so callers that do not trace pay nothing and send no trace
// headers.
func startClientSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return trace.SpanFromContext(ctx).TracerProvider().Tracer(tracerName).Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
}

// recordSpanError marks span failed. Only the failure stage and an
// allowlisted error class are recorded: client errors can embed an excerpt
// of the upstream response, which must not be exported to the collector.
// The HTTP status of mint calls is recorded separately by callMint.
func recordSpanError(span trace.Span, stage string, err error) {
	class := spanErrorClass(err)
	span.SetAttributes(attribute.String("fullsend.mint.failure_stage", stage))
	span.SetStatus(codes.Error, class)
	span.AddEvent("exception", trace.WithAttributes(
		attribute.String("exception.type", class),
	))
}

// spanErrorClass maps err to a fixed, non-sensitive class name.
func spanErrorClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	if retry.IsRetryable(err) {
		return "request_failed"
	}
	return "error"
}

// injectTraceContext writes W3C traceparent and tracestate headers for
// the span context in ctx, so mint server spans join the caller's trace
// and inherit its sampling decision. It writes nothing when ctx carries
// no valid span context.
func injectTraceContext(ctx context.Context, h http.Header) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return
	}
	h.Set("traceparent", "00-"+sc.TraceID().String()+"-"+sc.SpanID().String()+"-"+sc.TraceFlags().String())
	if ts := sc.TraceState().String(); ts != "" {
		h.Set("tracestate", ts)
	}
}

type oidcTokenResponse struct {
	Value string `json:"value"`
}

func fetchOIDCJWT(ctx context.Context, audience string) (string, error) {
	requestURL := envLookup("ACTIONS_ID_TOKEN_REQUEST_URL")
	if requestURL == "" {
		return "", fmt.Errorf("ACTIONS_ID_TOKEN_REQUEST_URL not set (is this running in GitHub Actions with id-token: write?)")
	}

	requestToken := envLookup("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if requestToken == "" {
		return "", fmt.Errorf("ACTIONS_ID_TOKEN_REQUEST_TOKEN not set")
	}

	parsedOIDC, err := url.Parse(requestURL)
	if err != nil {
		return "", fmt.Errorf("parsing OIDC URL: %w", err)
	}
	q := parsedOIDC.Query()
	q.Set("audience", audience)
	parsedOIDC.RawQuery = q.Encode()
	oidcURL := parsedOIDC.String()

	var body []byte
	_, err = retry.Do(ctx, withBaseDelay(oidcRetry), func() error {
		var gerr error
		body, gerr = oidcfetch.Get(ctx, httpClient, oidcURL, "bearer "+requestToken, 200)
		return gerr
	})
	if err != nil {
		return "", err
	}

	var tokenResp oidcTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", fmt.Errorf("parsing response: %w", err)
	}

	if tokenResp.Value == "" {
		return "", fmt.Errorf("OIDC endpoint returned empty token")
	}

	return tokenResp.Value, nil
}

type mintRequestBody struct {
	Role      string   `json:"role"`
	Level     string   `json:"level,omitempty"`
	TargetOrg string   `json:"target_org,omitempty"`
	Repos     []string `json:"repos"`
}

func callMint(ctx context.Context, mintURL, oidcJWT string, req MintRequest) (*MintResult, error) {
	reqBody := mintRequestBody{
		Role:      req.Role,
		Level:     req.Level,
		TargetOrg: req.TargetOrg,
		Repos:     req.Repos,
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshaling request: %w", err)
	}

	mintEndpoint, err := url.JoinPath(mintURL, "/v1/token")
	if err != nil {
		return nil, fmt.Errorf("constructing mint URL: %w", err)
	}

	var body []byte
	var statusCode int
	attempts := 0
	span := trace.SpanFromContext(ctx)
	defer func() {
		span.SetAttributes(attribute.Int("fullsend.mint.attempts", attempts))
		if statusCode != 0 {
			span.SetAttributes(attribute.Int("http.response.status_code", statusCode))
		}
	}()
	_, err = retry.Do(ctx, withBaseDelay(retry.Policy{MaxAttempts: callMintMaxAttempts}), func() error {
		attempts++
		httpReq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, mintEndpoint, bytes.NewReader(bodyBytes))
		if rerr != nil {
			return fmt.Errorf("creating request: %w", rerr)
		}
		httpReq.Header.Set("Authorization", "Bearer "+oidcJWT)
		httpReq.Header.Set("Content-Type", "application/json")
		injectTraceContext(ctx, httpReq.Header)

		resp, rerr := httpClient.Do(httpReq)
		if rerr != nil {
			return retry.Retryable(fmt.Errorf("requesting token: %w", rerr))
		}
		defer resp.Body.Close()

		body, rerr = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if rerr != nil {
			return fmt.Errorf("reading response: %w", rerr)
		}
		statusCode = resp.StatusCode

		if statusCode >= 500 {
			return retry.Retryable(fmt.Errorf("mint returned HTTP %d: %s", statusCode, truncateBody(body, 200)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if statusCode != http.StatusOK {
		excerpt := truncateBody(body, 200)
		return nil, fmt.Errorf("mint returned HTTP %d: %s", statusCode, excerpt)
	}

	var result MintResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}

	if result.Token == "" {
		return nil, fmt.Errorf("mint returned empty token")
	}

	return &result, nil
}

var retryBaseDelay = time.Second

// callMintMaxAttempts is how many times callMint tries the mint service
// before giving up on retryable (5xx or transport) failures.
const callMintMaxAttempts = 5

// oidcRetry is the retry policy for fetching the GitHub Actions OIDC JWT.
// The token endpoint has been seen returning 503s for about a minute at a
// time (#8276), so retries span roughly that long instead of the few
// seconds callMint's schedule gives. The window is what ends retries:
// with fast failures, attempts start at 0, 1, 3, 7, 15, 23, ..., 55 and a
// final one at 60s (11 attempts); with attempts that each take ~10s it is
// about 5 attempts over ~65s. MaxAttempts sits above the 11 the window
// allows, and above the ~19 that minimum jitter on every delay would fit in
// the window, as a backstop for when retryBaseDelay is zero (tests). A
// variable so tests can shorten the window. BaseDelay is left zero here;
// withBaseDelay fills it in from retryBaseDelay when the policy is used.
// The delays are jittered into [d/2, d] (retry.HalfJitter, shared with the
// CLI's OIDC refresh, which GETs the same endpoint) so concurrent runs do
// not retry the same outage in lockstep (#10189). Jitter only shortens a
// delay, so attempts start earlier, never later, and the window still
// bounds the total; the schedule above is the unjittered one, and MaxAttempts
// leaves room for every delay to draw the minimum, so the window still ends
// the retries. Tests that need a deterministic schedule clear Jitter on a
// copy of the policy.
var oidcRetry = retry.Policy{
	MaxAttempts: 20,
	MaxDelay:    8 * time.Second,
	Window:      60 * time.Second,
	Jitter:      retry.HalfJitter,
}

// withBaseDelay returns p with its backoff starting at retryBaseDelay, a
// variable so tests can shorten the backoff.
func withBaseDelay(p retry.Policy) retry.Policy {
	p.BaseDelay = retryBaseDelay
	return p
}

func truncateBody(b []byte, max int) string {
	s := strings.TrimSpace(string(b))
	if len([]rune(s)) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "..."
}

// htmlErrorPagePrefix starts describeErrorBody's summary of an HTML
// response. Callers outside this package (the behaviour suite's mint
// status steps) match on it, so keep it stable.
const htmlErrorPagePrefix = "HTML error page"

var (
	// cfErrorCodeSpan is the error code element of Cloudflare's error
	// page template, e.g. <span class="cf-error-code">1101</span>.
	cfErrorCodeSpan = regexp.MustCompile(`cf-error-code[^>]*>\s*(\d{3,4})\s*<`)
	// cfErrorCodeText is the code written as text inside the page, e.g.
	// "Error code 522", "error code: 1015", or the header form
	// "Error 1101 Ray ID: ...". These shapes come from public copies of
	// Cloudflare's error pages, not from a page captured in our CI; a page
	// that matches none is summarized without a code.
	cfErrorCodeText = regexp.MustCompile(`(?i)\berror(?: code:?\s*(\d{3,4})\b|\s+(\d{3,4})\s+ray id\b)`)
	// cfRayIDText is the Ray ID in the page footer, possibly wrapped in
	// markup, e.g. Ray ID: <strong>8f1c2a3b4d5e6f70</strong>.
	cfRayIDText = regexp.MustCompile(`(?i)Ray ID:?\s*(?:<[^>]*>\s*)*([0-9a-f]{16})\b`)
	// cfRayHeader is the shape of a cf-ray header value, e.g.
	// 8f1c2a3b4d5e6f70-IAD.
	cfRayHeader = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)
)

// describeErrorBody returns a diagnostic excerpt of an error response
// body. An HTML page, such as the error page Cloudflare serves in front
// of a Worker, is summarized by its Cloudflare error code and Ray ID: the
// first bytes of the markup carry neither (#10471). The Ray ID comes from
// the cf-ray header, else from the page. When the page has no
// recognizable error code, a truncated excerpt follows the summary. Any
// other body is returned as a truncated excerpt.
func describeErrorBody(header http.Header, body []byte) string {
	if !isHTMLBody(header, body) {
		return truncateBody(body, 200)
	}
	var details []string
	code := ""
	if m := cfErrorCodeSpan.FindSubmatch(body); m != nil {
		code = string(m[1])
	} else if m := cfErrorCodeText.FindSubmatch(body); m != nil {
		code = string(m[1]) + string(m[2])
	}
	if code != "" {
		details = append(details, "Cloudflare Error "+code)
	}
	ray := strings.TrimSpace(header.Get("Cf-Ray"))
	if !cfRayHeader.MatchString(ray) {
		ray = ""
		if m := cfRayIDText.FindSubmatch(body); m != nil {
			ray = string(m[1])
		}
	}
	if ray != "" {
		details = append(details, "Ray ID "+ray)
	}
	if code != "" {
		return htmlErrorPagePrefix + " (" + strings.Join(details, ", ") + ")"
	}
	if ray == "" {
		details = append(details, "no Cloudflare error code or Ray ID")
	} else {
		details = append([]string{"no Cloudflare error code"}, details...)
	}
	return htmlErrorPagePrefix + " (" + strings.Join(details, ", ") + "): " + truncateBody(body, 200)
}

// isHTMLBody reports whether a response is an HTML page: by its
// Content-Type, or by a body that opens with an HTML document.
func isHTMLBody(header http.Header, body []byte) bool {
	if mt, _, err := mime.ParseMediaType(header.Get("Content-Type")); err == nil && mt == "text/html" {
		return true
	}
	start := bytes.TrimLeft(body, " \t\r\n")
	start = bytes.ToLower(start[:min(len(start), len("<!doctype html"))])
	return bytes.HasPrefix(start, []byte("<!doctype html")) || bytes.HasPrefix(start, []byte("<html"))
}

// StatusResult holds the response from GET /v1/status.
type StatusResult struct {
	Org               string   `json:"org,omitempty"`
	Roles             []string `json:"roles,omitempty"`
	WorkflowHostRepos []string `json:"workflow_host_repos,omitempty"`
	Version           string   `json:"version,omitempty"`
	Commit            string   `json:"commit,omitempty"`
}

// StatusRequest holds the parameters for querying GET /v1/status.
type StatusRequest struct {
	MintURL  string
	Audience string // OIDC audience; defaults to the standard mint audience when empty.
}

// StatusAuthMethod describes which mechanism authenticated a
// successful /v1/status call.
type StatusAuthMethod string

const (
	// StatusAuthOIDC indicates authentication via GitHub Actions OIDC.
	StatusAuthOIDC StatusAuthMethod = "OIDC"
	// StatusAuthGitHub indicates authentication via a GitHub user token
	// (GH_TOKEN, GITHUB_TOKEN, or gh auth token).
	StatusAuthGitHub StatusAuthMethod = "GitHub"
)

// hasOIDCEnv reports whether the GitHub Actions OIDC environment
// variables are present. QueryStatus uses this to decide whether to
// attempt the OIDC auth path.
func hasOIDCEnv() bool {
	return envLookup("ACTIONS_ID_TOKEN_REQUEST_URL") != "" &&
		envLookup("ACTIONS_ID_TOKEN_REQUEST_TOKEN") != ""
}

// QueryStatus calls GET /v1/status with auto-discovered authentication.
//
// Discovery order (per #5879):
//  1. GitHub Actions OIDC — attempted when ACTIONS_ID_TOKEN_REQUEST_URL
//     and ACTIONS_ID_TOKEN_REQUEST_TOKEN are set.
//  2. GitHub user token — GH_TOKEN, GITHUB_TOKEN, or the output of
//     `gh auth token`.
//
// The first mechanism that yields a 200 response wins. A 401 from the
// first mechanism triggers fallback to the next. If all mechanisms
// fail, the error lists what was attempted.
//
// resolveGitHubToken is a callback that resolves a GitHub user token.
// The CLI passes its resolveToken function; tests supply a stub.
func QueryStatus(ctx context.Context, req StatusRequest, resolveGitHubToken func() (string, error)) (*StatusResult, StatusAuthMethod, error) {
	if req.MintURL == "" {
		return nil, "", fmt.Errorf("mint URL is required")
	}
	parsed, err := url.Parse(req.MintURL)
	if err != nil {
		return nil, "", fmt.Errorf("invalid mint URL: %w", err)
	}
	isLocalhost := parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1"
	if parsed.Scheme != "https" && !isLocalhost {
		return nil, "", fmt.Errorf("mint URL must use HTTPS")
	}

	statusEndpoint, err := url.JoinPath(req.MintURL, "/v1/status")
	if err != nil {
		return nil, "", fmt.Errorf("constructing status URL: %w", err)
	}

	audience := req.Audience
	if audience == "" {
		audience = defaultAudience
	}

	var attempted []string

	// Attempt 1: OIDC
	if hasOIDCEnv() {
		oidcJWT, oidcErr := fetchOIDCJWT(ctx, audience)
		if oidcErr == nil {
			result, callErr := callStatus(ctx, statusEndpoint, oidcJWT)
			if callErr == nil {
				return result, StatusAuthOIDC, nil
			}
			// Only fall through on 401; other errors are terminal.
			if !isUnauthorizedErr(callErr) {
				return nil, "", fmt.Errorf("calling /v1/status with OIDC: %w", callErr)
			}
			attempted = append(attempted, "OIDC (rejected)")
		} else {
			if errors.Is(oidcErr, context.Canceled) || errors.Is(oidcErr, context.DeadlineExceeded) {
				return nil, "", fmt.Errorf("fetching OIDC JWT: %w", oidcErr)
			}
			attempted = append(attempted, fmt.Sprintf("OIDC (%s)", oidcErr))
		}
	} else {
		attempted = append(attempted, "OIDC (env vars not set)")
	}

	// Attempt 2: GitHub user token
	if resolveGitHubToken != nil {
		ghToken, ghErr := resolveGitHubToken()
		if ghErr == nil && ghToken != "" {
			result, callErr := callStatus(ctx, statusEndpoint, ghToken)
			if callErr == nil {
				return result, StatusAuthGitHub, nil
			}
			if !isUnauthorizedErr(callErr) {
				return nil, "", fmt.Errorf("calling /v1/status with GitHub token: %w", callErr)
			}
			attempted = append(attempted, "GitHub token (rejected)")
		} else {
			if ghErr != nil {
				attempted = append(attempted, fmt.Sprintf("GitHub token (%s)", ghErr))
			} else {
				attempted = append(attempted, "GitHub token (empty)")
			}
		}
	}

	return nil, "", fmt.Errorf("%w for /v1/status; attempted: %s", ErrAuthenticationFailed, strings.Join(attempted, ", "))
}

// ErrAuthenticationFailed indicates that every available authentication
// mechanism was attempted and rejected (401) by the mint's /v1/status
// endpoint. Callers can use errors.Is to distinguish this from other
// terminal QueryStatus errors (e.g. network failures, non-2xx/non-401
// responses, malformed URLs) that are not auth-related.
var ErrAuthenticationFailed = errors.New("authentication failed")

// errUnauthorized is returned by callStatus when the server responds
// with 401. QueryStatus uses this to decide whether to fall through
// to the next auth mechanism.
var errUnauthorized = errors.New("unauthorized")

// isUnauthorizedErr reports whether err wraps errUnauthorized.
func isUnauthorizedErr(err error) bool {
	return errors.Is(err, errUnauthorized)
}

// callStatus performs GET /v1/status with the given bearer token and
// decodes the response into a StatusResult.
func callStatus(ctx context.Context, statusURL, bearerToken string) (*StatusResult, error) {
	var body []byte
	var statusCode int
	var header http.Header
	_, err := retry.Do(ctx, withBaseDelay(retry.Policy{MaxAttempts: 3}), func() error {
		httpReq, rerr := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
		if rerr != nil {
			return fmt.Errorf("creating request: %w", rerr)
		}
		httpReq.Header.Set("Authorization", "Bearer "+bearerToken)
		injectTraceContext(ctx, httpReq.Header)

		resp, rerr := httpClient.Do(httpReq)
		if rerr != nil {
			return retry.Retryable(fmt.Errorf("requesting status: %w", rerr))
		}
		defer resp.Body.Close()

		body, rerr = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if rerr != nil {
			return fmt.Errorf("reading response: %w", rerr)
		}
		statusCode = resp.StatusCode
		header = resp.Header

		if statusCode >= 500 {
			return retry.Retryable(fmt.Errorf("status endpoint returned HTTP %d: %s", statusCode, describeErrorBody(header, body)))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if statusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("status endpoint returned HTTP 401: %w", errUnauthorized)
	}

	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("status endpoint returned HTTP %d: %s", statusCode, describeErrorBody(header, body))
	}

	var result StatusResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parsing status response: %w", err)
	}

	return &result, nil
}
