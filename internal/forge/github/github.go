// Package github implements forge.Client for the GitHub REST API.
package github

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha1" //nolint:gosec // Git's blob hash algorithm, not used for security
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/randutil"
	"golang.org/x/crypto/nacl/box"
	"golang.org/x/sync/singleflight"
)

// LiveClient implements forge.Client for the GitHub REST API.
//
// Rate-limit blocking: when GitHub answers 429 or 403 for an exhausted
// primary quota (X-RateLimit-Remaining 0, no Retry-After), a request waits for
// X-RateLimit-Reset, for at most maxPrimaryResetWait (65 minutes), instead of
// failing after the short backoff retries. A caller whose context has no
// deadline can therefore block for up to about an hour; set a context deadline
// to bound the wait. When the deadline cannot cover the wait, the request
// fails at once with a rate-limit error. When the context ends during a
// rate-limit wait, the error is a rate-limit *APIError whose Unwrap returns
// the context error, so errors.Is matches context.Canceled or
// context.DeadlineExceeded.
type LiveClient struct {
	http      *http.Client
	token     string
	baseURL   string
	afterFunc func(time.Duration) <-chan time.Time

	// rate is the last X-RateLimit-* state seen on any response; see
	// RateLimit. It is the primary-quota view (secondary limits can
	// fire with remaining > 0), kept so callers can log how a shared
	// installation token's budget drains and tell primary exhaustion
	// from secondary throttling (#6702).
	rateMu   sync.Mutex
	rate     forge.RateLimit
	rateSeen bool

	// calls counts responses by forge.APICaller label; see APICalls.
	callsMu sync.Mutex
	calls   map[string]int64
	// quotaCounters holds core counters by reset time; see APIQuotaCounters.
	quotaCounters map[int64]*forge.APIQuotaCounter

	// etagCache holds the last ETag and raw JSON body seen for GET URLs
	// that opt into conditional requests via getCachedJSON (#6702). A 304
	// response reusing a cached ETag does not count against the primary
	// rate-limit budget, which is what makes this worth doing for the
	// behaviour-test harness-wait poll loop: the same workflow-runs URL
	// is requested every few seconds by up to a dozen concurrent
	// scenarios sharing one installation token.
	//
	// Keys are full request URLs (base URL, path and query). A client
	// carries one token for its whole life (set only by New) and sends
	// the same Accept and API-version headers on every request, so the
	// URL alone identifies the representation.
	etagMu    sync.Mutex
	etagCache map[string]*list.Element // key -> element of etagLRU holding *etagEntry
	etagLRU   *list.List               // most recently used at the front
	etagBytes int                      // total len(body) across etagCache

	// etagFlight collapses concurrent conditional GETs of one URL into a
	// single request. Besides saving quota, it serialises the
	// read-request-store sequence per URL, so an older response can never
	// overwrite a newer cache entry.
	etagFlight singleflight.Group
}

// etagEntry is one cached (ETag, body) pair for a GET URL.
type etagEntry struct {
	key  string
	etag string
	body []byte
}

// Bounds on etagCache, so a long-lived client (the behaviour suite runs
// many scenarios against many distinct run/job/artifact URLs) cannot grow
// without bound. Entries are evicted least recently used first until both
// bounds hold, so per-run jobs/artifacts URLs that are no longer polled
// age out before the per-repo lists every scenario keeps polling.
const (
	// etagCacheLimit bounds the number of cached URLs.
	etagCacheLimit = 256
	// etagMaxBodyBytes is the largest body retained. Workflow-runs pages
	// measured 2026-09-30: per_page=30 ≈ 0.41 MB (what the pollers use)
	// and per_page=100 ≈ 1.31 MB (the largest ListRecentWorkflowRuns
	// allows). A larger body is still returned in full, just not cached.
	etagMaxBodyBytes = 2 << 20
	// etagMaxTotalBytes bounds the bytes retained across all entries.
	etagMaxTotalBytes = 16 << 20
	// etagFetchTimeout bounds a shared conditional fetch, which runs
	// detached from any one caller's context (see getCachedJSON). It
	// covers do()'s retries under ordinary secondary-rate-limit backoff
	// (about 9 minutes worst case) but deliberately truncates a chain of
	// maximal Retry-After waits; waiters then get a wrapped error naming
	// this bound rather than a bare deadline.
	etagFetchTimeout = 10 * time.Minute
)

// Compile-time interface checks.
var _ forge.Client = (*LiveClient)(nil)
var _ forge.GitHubExtensions = (*LiveClient)(nil)
var _ forge.IssueCloseReasoner = (*LiveClient)(nil)
var _ forge.RateLimitReporter = (*LiveClient)(nil)
var _ forge.APICallReporter = (*LiveClient)(nil)
var _ forge.APIQuotaReporter = (*LiveClient)(nil)

// RateLimit returns the most recent rate-limit state observed on a
// response from this client, and whether one has been observed yet.
func (c *LiveClient) RateLimit() (forge.RateLimit, bool) {
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	return c.rate, c.rateSeen
}

// APICalls returns how many responses this client has received, by
// forge.APICaller label. Every attempt of a retried request counts. A 304
// does not, because it costs no primary quota, and neither does a request
// that got no response. A response charged to a quota other than core, such
// as graphql, counts under "caller/resource".
func (c *LiveClient) APICalls() map[string]int64 {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	return maps.Clone(c.calls)
}

// APIQuotaCounters returns the groups of core rate-limit readings this client
// has seen and its calls in each. It counts the core responses APICalls counts,
// except those without a usable X-RateLimit-Remaining or X-RateLimit-Reset,
// which belong to no group. As in APICalls, a response with no
// X-RateLimit-Resource counts as core.
func (c *LiveClient) APIQuotaCounters() []forge.APIQuotaCounter {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	counters := make([]forge.APIQuotaCounter, 0, len(c.quotaCounters))
	for _, counter := range c.quotaCounters {
		cp := *counter
		cp.Calls = maps.Clone(counter.Calls)
		counters = append(counters, cp)
	}
	slices.SortFunc(counters, func(a, b forge.APIQuotaCounter) int { return a.Reset.Compare(b.Reset) })
	return counters
}

// countQuotaCall records one core response against its quota counter.
// callsMu must be held.
func (c *LiveClient) countQuotaCall(caller, method string, h http.Header) {
	rl, ok := parseRateLimit(h)
	if !ok || rl.Reset.IsZero() || (rl.Resource != "" && rl.Resource != "core") {
		return
	}
	if c.quotaCounters == nil {
		c.quotaCounters = map[int64]*forge.APIQuotaCounter{}
	}
	counter := c.quotaCounters[rl.Reset.Unix()]
	if counter == nil {
		counter = &forge.APIQuotaCounter{
			Reset:   rl.Reset,
			Limit:   rl.Limit,
			Highest: rl.Remaining,
			Lowest:  rl.Remaining,
			Calls:   map[string]int64{},
		}
		c.quotaCounters[rl.Reset.Unix()] = counter
	}
	counter.Highest = max(counter.Highest, rl.Remaining)
	counter.Lowest = min(counter.Lowest, rl.Remaining)
	counter.Calls[caller+"/"+method]++
}

// countAPICall records one response for APICalls and APIQuotaCounters.
func (c *LiveClient) countAPICall(ctx context.Context, method string, resp *http.Response) {
	if resp.StatusCode == http.StatusNotModified {
		return
	}
	caller := forge.APICaller(ctx)
	key := caller
	if resource := resp.Header.Get("X-RateLimit-Resource"); resource != "" && resource != "core" {
		key += "/" + resource
	}
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	if c.calls == nil {
		c.calls = map[string]int64{}
	}
	c.calls[key]++
	c.countQuotaCall(caller, method, resp.Header)
}

// parseRateLimit reads the X-RateLimit-* headers of one response. ok is
// false when the response carries no X-RateLimit-Remaining (non-GitHub
// responses from intermediaries, for example).
func parseRateLimit(h http.Header) (forge.RateLimit, bool) {
	remaining, err := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	if err != nil {
		return forge.RateLimit{}, false
	}
	limit, _ := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	var reset time.Time
	if secs, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && secs > 0 {
		reset = time.Unix(secs, 0)
	}
	return forge.RateLimit{
		Limit:     limit,
		Remaining: remaining,
		Reset:     reset,
		Resource:  h.Get("X-RateLimit-Resource"),
		Observed:  time.Now(),
	}, true
}

// observeRateLimit records the X-RateLimit-* headers of a response as
// the client-wide last observation. Responses without the headers leave
// the previous observation in place.
func (c *LiveClient) observeRateLimit(h http.Header) {
	rl, ok := parseRateLimit(h)
	if !ok {
		return
	}
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	c.rate = rl
	c.rateSeen = true
}

// New creates a new GitHub client with the given personal access token.
func New(token string) *LiveClient {
	return &LiveClient{
		http:      &http.Client{Timeout: 60 * time.Second},
		token:     token,
		baseURL:   "https://api.github.com",
		afterFunc: time.After,
	}
}

// WithBaseURL sets a custom base URL (for testing with httptest).
func (c *LiveClient) WithBaseURL(url string) *LiveClient {
	c.baseURL = strings.TrimRight(url, "/")
	return c
}

// BaseURL returns the configured GitHub API base URL.
func (c *LiveClient) BaseURL() string {
	return c.baseURL
}

// WithSameOriginRedirects makes the client follow an HTTP redirect only to
// the same scheme, host (compared lowercased) and port as the request that
// was redirected, as GitHub does with same-host 301s for renamed
// repositories, and refuse any other redirect — another host, a
// subdomain, a different port or an https-to-http downgrade — with an
// error. Go's default policy follows those and keeps the Authorization
// header on same-host and subdomain hops, so a client sending its token
// to a host other than github.com uses this. The client's transport and
// timeout are kept.
func (c *LiveClient) WithSameOriginRedirects() *LiveClient {
	hc := *c.http
	hc.CheckRedirect = sameOriginRedirect
	c.http = &hc
	return c
}

// maxSameOriginRedirects matches the hop limit of Go's default redirect
// policy.
const maxSameOriginRedirects = 10

// sameOriginRedirect is the http.Client.CheckRedirect of
// WithSameOriginRedirects.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxSameOriginRedirects {
		return fmt.Errorf("stopped after %d redirects", maxSameOriginRedirects)
	}
	from := via[len(via)-1].URL
	if !sameOrigin(from, req.URL) {
		return fmt.Errorf("refusing redirect from %q to %q: not the same origin", originOf(from), originOf(req.URL))
	}
	return nil
}

// sameOrigin reports whether a and b have the same scheme, lowercased
// host and port, with the scheme's default port filled in.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// originOf returns scheme://host of u, without path, query or userinfo,
// for error messages.
func originOf(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

// WithAfterFunc sets a custom delay function (for testing without real sleeps).
func (c *LiveClient) WithAfterFunc(f func(time.Duration) <-chan time.Time) *LiveClient {
	c.afterFunc = f
	return c
}

// APIError represents an error response from the GitHub API.
type APIError struct {
	StatusCode int
	Message    string
	Errors     []APIErrorDetail
	// RetryAfter is the wait the final response's Retry-After header
	// asked for, uncapped. Under WithoutRateLimitWait, when that header
	// is absent and the primary quota is exhausted, it is instead the
	// wait until the quota resets, capped at maxPrimaryResetWait. Zero
	// otherwise, including on the give-up path after waited retries.
	RetryAfter time.Duration
	// cause is the context error that cut a rate-limit backoff short; it
	// keeps errors.Is(err, context.DeadlineExceeded) working for callers
	// that bound the request with their own deadline.
	cause error
}

// RetryAfterFromError returns the RetryAfter wait carried by an
// APIError in err's chain (see APIError.RetryAfter for where it comes
// from). ok is false when err carries none.
func RetryAfterFromError(err error) (d time.Duration, ok bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RetryAfter <= 0 {
		return 0, false
	}
	return apiErr.RetryAfter, true
}

// APIErrorDetail is one validation error entry returned by GitHub.
type APIErrorDetail struct {
	Resource string `json:"resource"`
	Field    string `json:"field"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// ErrInvitationPending reports that AddCollaborator's PUT answered
// 201: GitHub sent an invitation, and access starts only once the
// invitee accepts it. Match it with errors.Is.
var ErrInvitationPending = errors.New("invitation pending")

func (e *APIError) Error() string {
	s := fmt.Sprintf("github api: %d %s", e.StatusCode, e.Message)
	for _, d := range e.Errors {
		if d.Message != "" {
			s += fmt.Sprintf(" (%s)", d.Message)
		} else if d.Field != "" || d.Code != "" {
			// Include field/code when the detail message is empty.
			// GitHub 422 validation errors sometimes omit the message
			// but still provide the field and error code.
			s += fmt.Sprintf(" (field=%s, code=%s)", d.Field, d.Code)
		}
	}
	return s
}

// IsTransient reports whether the API error represents a transient
// failure that may succeed on retry: server errors (500–504) and
// rate limits (429). An error whose rate-limit backoff was cut short by
// the caller's context (cause set) is not transient: retrying after the
// context was cancelled or its deadline passed would defy caller intent.
// This method satisfies the transientReporter interface used by
// forge.IsTransient.
func (e *APIError) IsTransient() bool {
	if e.cause != nil {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests ||
		(e.StatusCode >= 500 && e.StatusCode <= 504)
}

// Unwrap returns sentinel errors for well-known API responses.
//
// ErrBranchProtected is intentionally NOT mapped here. Branch protection
// 422s are context-dependent: the word "protected" in a validation error
// only signals a branch-protection failure when it comes from a ref update
// (PATCH /git/refs). Other 422s may coincidentally mention "protected" in
// unrelated contexts. The wrapping happens in commitFilesTo where the
// operation context is known.
//
// ErrForbidden is intentionally NOT mapped here either. HTTP 403 can
// indicate secondary rate limits (handled by isRetryable), SAML SSO
// enforcement, or other policy-based denials — not only permission
// failures. The wrapping happens at call sites (e.g., CreateBranch)
// where the operation context disambiguates the cause.
func (e *APIError) Unwrap() error {
	if e.cause != nil {
		return e.cause
	}
	if e.StatusCode == http.StatusNotFound {
		return forge.ErrNotFound
	}
	if e.StatusCode == http.StatusUnprocessableEntity && isAlreadyExistsError(e) {
		return forge.ErrAlreadyExists
	}
	if e.StatusCode == http.StatusUnprocessableEntity && isNoChangesError(e) {
		return forge.ErrNoChanges
	}
	return nil
}

// IsRateLimitError reports whether err is a GitHub rate-limit error
// (primary 429, primary-as-403, or secondary 403). It unwraps the
// error chain, so wrapped errors are detected too.
func IsRateLimitError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if apiErr.StatusCode == http.StatusForbidden {
		return isRateLimitMessage(apiErr.Message)
	}
	return false
}

// graphQLServerErrorPrefix starts the message GitHub sends, with an
// empty type, when a GraphQL query fails on its side ("Something went
// wrong while executing your query on <time>. Please include `<id>`
// when reporting this issue.").
const graphQLServerErrorPrefix = "Something went wrong while executing your query"

// IsServerError reports whether err itself is a GitHub server error: an
// *APIError with status 500–504 and no context cause (the condition
// APIError.IsTransient uses for those statuses), or a GraphQL error
// with an empty type and GitHub's generic server-error message. It does
// not unwrap err, so callers that walk an error tree node by node keep
// each errors.Join branch independent.
func IsServerError(err error) bool {
	switch e := err.(type) {
	case *APIError:
		return e != nil && e.cause == nil && e.StatusCode >= 500 && e.StatusCode <= 504
	case *graphQLError:
		return e != nil && e.Type == "" && strings.HasPrefix(strings.TrimSpace(e.Message), graphQLServerErrorPrefix)
	}
	return false
}

// isRateLimitMessage reports whether a 403 response body or error message
// names a GitHub rate limit. Primary limits say "API rate limit exceeded"
// and secondary limits usually say "secondary rate limit", but the
// content-creation throttle on some endpoints (fork creation, for one)
// says only "was submitted too quickly", with no Retry-After header.
func isRateLimitMessage(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "rate limit") || strings.Contains(lower, "submitted too quickly")
}

// IsPATForbiddenError reports whether err is a GitHub 403 indicating
// that the org forbids classic personal access tokens. This specific
// message means the caller needs a fine-grained PAT, GitHub App, or
// OAuth App token instead.
func IsPATForbiddenError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusForbidden &&
		strings.Contains(strings.ToLower(apiErr.Message), "forbids access via a personal access token")
}

const maxRetries = 5

// do() ends a retryable failure it stops on with a message that starts
// with one of these prefixes: RetryGiveUpPrefix when its retries are
// used up, and ServerErrorNotRetriedPrefix when it does not resend a
// 5xx because the request may already have been applied
// (forge.WithoutAmbiguousRetry). The behaviour harness matches this
// wording in `fullsend github setup` output, where no typed APIError
// survives the subprocess boundary, so reword these only together with
// the tests that pin them.
const (
	RetryGiveUpPrefix           = "retryable error after "
	ServerErrorNotRetriedPrefix = "server error on "
)

// NotRetriedError is the error do() returns when a request that is not
// safe to replay (anything other than GET/HEAD) fails on a transport
// timeout under forge.WithoutAmbiguousRetry, so the client did not
// resend it: the server may already have applied the request. It wraps
// the give-up error unchanged — same message, same cause chain — and
// exists as a type so the behaviour suite's failure classifier can
// recognize the mode as an environment condition: the timeout
// counterpart of the 5xx ServerErrorNotRetriedPrefix path, which
// IsServerError matches. The suite then retries the scenario; the
// request itself is never resent.
type NotRetriedError struct {
	// Err is the wrapped give-up error; Error returns its message and
	// Unwrap returns it, so the cause chain stays reachable.
	Err error
}

func (e *NotRetriedError) Error() string { return e.Err.Error() }

func (e *NotRetriedError) Unwrap() error { return e.Err }

func ambiguousRetryDisabled(ctx context.Context) bool {
	return forge.AmbiguousRetryDisabled(ctx)
}

// replaySafeMethod reports whether a request with this method cannot
// change server state, so the client may replay it after an ambiguous
// failure (a transport timeout or a 5xx) even when the caller disabled
// ambiguous retries for the operation: a replayed GET or HEAD reads
// again, it never writes.
func replaySafeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

// stopRetries reports whether an ambiguous failure of this request must
// not be retried: the caller disabled ambiguous retries for the
// operation and the method is not safe to replay, so a resend could
// land on a name-based target that was replaced in the meantime. Both
// ambiguous-failure branches (transport timeout and 5xx) consult it,
// keeping the two in lockstep.
func stopRetries(ctx context.Context, method string) bool {
	return ambiguousRetryDisabled(ctx) && !replaySafeMethod(method)
}

// checkRetryGuard runs the forge.WithRetryGuard guard on ctx, if any.
func checkRetryGuard(ctx context.Context, method, path string) error {
	guard := forge.RetryGuard(ctx)
	if guard == nil {
		return nil
	}
	if err := guard(ctx); err != nil {
		return fmt.Errorf("%s %s: not retried: %w", method, path, err)
	}
	return nil
}

// checkMutationGuard runs the WithRetryGuard guard on ctx, if any,
// immediately before the first mutating request of an operation whose
// earlier requests were reads, so a target replaced during those reads
// is not written to.
func checkMutationGuard(ctx context.Context, op string) error {
	guard := forge.RetryGuard(ctx)
	if guard == nil {
		return nil
	}
	if err := guard(ctx); err != nil {
		return fmt.Errorf("%s: not sent: %w", op, err)
	}
	return nil
}

// requestHeader is one extra header to set on a do() request. Only
// getConditional uses this today (If-None-Match); it exists as a variadic
// option rather than a new do() overload so the other 28 call sites
// stay untouched.
type requestHeader struct {
	key, value string
}

func withHeader(key, value string) requestHeader {
	return requestHeader{key: key, value: value}
}

// do performs an HTTP request against the GitHub API with retry on rate limits.
func (c *LiveClient) do(ctx context.Context, method, path string, body any, headers ...requestHeader) (*http.Response, error) {
	var open func() (io.ReadCloser, error)
	var length int64
	if body != nil {
		bodyData, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		length = int64(len(bodyData))
		open = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyData)), nil
		}
	}
	return c.doRequest(ctx, method, path, length, open, headers...)
}

func (c *LiveClient) doRequest(ctx context.Context, method, path string, contentLength int64, open func() (io.ReadCloser, error), headers ...requestHeader) (*http.Response, error) {
	url := c.baseURL + path
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		url = path
	}

	for attempt := range maxRetries {
		if attempt > 0 {
			if err := checkRetryGuard(ctx, method, path); err != nil {
				return nil, err
			}
		}
		var reqBody io.Reader
		if open != nil {
			rc, err := open()
			if err != nil {
				return nil, err
			}
			reqBody = rc
		}

		req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
		if err != nil {
			if closer, ok := reqBody.(io.Closer); ok {
				_ = closer.Close()
			}
			return nil, fmt.Errorf("create request: %w", err)
		}
		if open != nil {
			req.ContentLength = contentLength
			req.GetBody = open
		}

		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if open != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, h := range headers {
			req.Header.Set(h.key, h.value)
		}

		resp, err := c.http.Do(req)
		if err == nil {
			c.observeRateLimit(resp.Header)
			c.countAPICall(ctx, method, resp)
		}
		if err != nil {
			if closer, ok := reqBody.(io.Closer); ok {
				_ = closer.Close()
			}
			// If the caller's context is done, propagate immediately
			// — retrying is pointless when the parent has cancelled.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("http %s %s: %w", method, path, err)
			}
			// HTTP client timeout (Client.Timeout exceeded): retry
			// with exponential backoff, same as transient server errors.
			if isTimeoutError(ctx, err) {
				if stopRetries(ctx, method) {
					return nil, &NotRetriedError{Err: fmt.Errorf("http %s %s: %w (not retried: the request may have been applied)", method, path, err)}
				}
				if attempt == maxRetries-1 {
					return nil, fmt.Errorf("http %s %s: %w (after %d attempts)", method, path, err, maxRetries)
				}
				base := time.Duration(math.Pow(2, float64(attempt))) * time.Second
				half := base / 2
				delay := half + time.Duration(randutil.Int64N(int64(half)+1))
				select {
				case <-c.afterFunc(delay):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				continue
			}
			return nil, fmt.Errorf("http %s %s: %w", method, path, err)
		}

		retryable, respBody := isRetryable(resp)
		if !retryable {
			if respBody != nil {
				// We read the body to check for secondary rate limit;
				// replace it so callers can still read it.
				resp.Body.Close()
				resp.Body = io.NopCloser(bytes.NewReader(respBody))
			}
			return resp, nil
		}

		// Body already read or drained by isRetryable.
		resp.Body.Close()

		if resp.StatusCode >= 500 && stopRetries(ctx, method) {
			return nil, &APIError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf(ServerErrorNotRetriedPrefix+"%s %s (not retried: the request may have been applied)", method, path),
			}
		}

		delay := retryDelay(resp, attempt)
		retryAfter := resp.Header.Get("Retry-After")

		// The caller asked not to wait out rate limits: report the
		// rejection now, whatever its Retry-After or reset time. An
		// exhausted primary quota sends no Retry-After, so its reset
		// wait goes in RetryAfter instead: a caller that paces its own
		// retries must not send another request before the reset.
		if forge.RateLimitWaitDisabled(ctx) &&
			(resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden) {
			apiErr := &APIError{
				StatusCode: resp.StatusCode,
				Message: fmt.Sprintf("rate limit: not waiting to retry %s %s (Retry-After: %q)", method, path, retryAfter) +
					c.rateBudgetSuffix(resp),
			}
			if secs, convErr := strconv.Atoi(retryAfter); convErr == nil && secs > 0 {
				apiErr.RetryAfter = time.Duration(secs) * time.Second
			} else if resetWait, exhausted := primaryResetWait(resp, time.Now()); exhausted {
				apiErr.RetryAfter = resetWait
			}
			return nil, apiErr
		}

		// An exhausted primary quota only recovers at X-RateLimit-Reset,
		// so wait for that instead of spending the retries on short
		// backoffs inside the same window. When the caller's deadline
		// cannot cover the wait, fail now with the rate-limit cause
		// rather than sleeping into a deadline error.
		resetWait, primaryExhausted := primaryResetWait(resp, time.Now())
		if primaryExhausted {
			delay = resetWait
			if deadline, ok := ctx.Deadline(); ok && resetWait > time.Until(deadline) {
				return nil, c.rateLimitError(resp, method, path,
					fmt.Sprintf("primary quota exhausted, reset in %s is beyond the context deadline on %s %s", resetWait.Round(time.Second), method, path))
			}
		}

		if attempt == maxRetries-1 {
			msg := fmt.Sprintf(RetryGiveUpPrefix+"%d attempts on %s %s (last delay: %s", maxRetries, method, path, delay)
			if retryAfter != "" {
				msg += fmt.Sprintf(", Retry-After: %s", retryAfter)
			}
			msg += ")"
			// 429 and retryable 403 are rate limits by construction
			// (isRetryable). Name the cause so IsRateLimitError matches
			// and carry the budget the headers reported, so a caller
			// that only has the error can still tell "rate limited"
			// from a generic 403.
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
				msg = "rate limit: " + msg + c.rateBudgetSuffix(resp)
			}
			apiErr := &APIError{StatusCode: resp.StatusCode, Message: msg}
			if secs, convErr := strconv.Atoi(retryAfter); convErr == nil && secs > 0 {
				apiErr.RetryAfter = time.Duration(secs) * time.Second
			}
			return nil, apiErr
		}
		select {
		case <-c.afterFunc(delay):
		case <-ctx.Done():
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
				// Keep the server-provided Retry-After deadline the
				// client was waiting out so the caller can honour it
				// after cutting the wait short. The client's own
				// backoff delay is not a server deadline, so it goes
				// in the message only and RetryAfter stays zero when
				// the header was absent.
				wait := delay
				var serverWait time.Duration
				if secs, convErr := strconv.Atoi(retryAfter); convErr == nil && secs > 0 {
					serverWait = time.Duration(secs) * time.Second
					wait = serverWait
				}
				return nil, &APIError{
					StatusCode: resp.StatusCode,
					Message:    fmt.Sprintf("rate limit: interrupted while waiting %s to retry %s %s: %v", wait, method, path, ctx.Err()),
					RetryAfter: serverWait,
					cause:      ctx.Err(),
				}
			}
			return nil, ctx.Err()
		}
	}

	// Unreachable, but the compiler needs it.
	return nil, fmt.Errorf("exhausted retries for %s %s", method, path)
}

// rateBudgetSuffix renders the budget a rate-limited response reported, so
// a caller that only has the error can tell "rate limited" from a generic
// 403. It reports the budget from the response that failed — the
// client-wide observation may belong to another goroutine's request. A
// response without the headers (secondary limits may omit them) says so,
// and names the last observation with its age.
func (c *LiveClient) rateBudgetSuffix(resp *http.Response) string {
	if rl, ok := parseRateLimit(resp.Header); ok {
		return " [" + rl.String() + "]"
	}
	if last, seen := c.RateLimit(); seen {
		return fmt.Sprintf(" [rate-limit headers absent; last seen %s, %s ago]", last, time.Since(last.Observed).Round(time.Second))
	}
	return " [rate-limit headers absent; no prior observation]"
}

// rateLimitError is the APIError for a rate-limited response that is not
// retried further; IsRateLimitError matches it.
func (c *LiveClient) rateLimitError(resp *http.Response, method, path, detail string) error {
	return &APIError{StatusCode: resp.StatusCode, Message: "rate limit: " + detail + c.rateBudgetSuffix(resp)}
}

// maxPrimaryResetWait bounds a wait for X-RateLimit-Reset. The primary
// window is an hour, so a longer wait means a bad header.
const maxPrimaryResetWait = 65 * time.Minute

// primaryResetWait reports how long to wait for an exhausted primary rate
// limit to reset: 429 or 403 with X-RateLimit-Remaining 0, a usable
// X-RateLimit-Reset and no Retry-After (which, when present, is the
// explicit instruction and wins). The extra second covers clock skew.
func primaryResetWait(resp *http.Response, now time.Time) (time.Duration, bool) {
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusForbidden {
		return 0, false
	}
	if resp.Header.Get("Retry-After") != "" || strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) != "0" {
		return 0, false
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")), 10, 64)
	if err != nil || secs <= 0 {
		return 0, false
	}
	// Compare the delta before adding the skew second: Sub saturates for a
	// far-future reset, and adding to the saturated value would wrap negative.
	delta := max(time.Unix(secs, 0).Sub(now), 0)
	if delta > maxPrimaryResetWait-time.Second {
		return 0, false
	}
	return delta + time.Second, true
}

// isRetryable returns true for responses that should trigger a retry.
// GitHub uses 429 for primary rate limits and 403 for both primary and
// secondary rate limits. Rate-limit 403s may include a Retry-After header,
// or may only be identifiable by the response body (see isRateLimitMessage).
// Server errors (500, 502, 503, 504) are also retried as transient failures.
func isRetryable(resp *http.Response) (bool, []byte) {
	if resp.StatusCode == http.StatusTooManyRequests {
		io.Copy(io.Discard, resp.Body)
		return true, nil
	}
	// Transient server errors.
	if resp.StatusCode >= 500 && resp.StatusCode <= 504 {
		io.Copy(io.Discard, resp.Body)
		return true, nil
	}
	if resp.StatusCode == http.StatusForbidden {
		if resp.Header.Get("Retry-After") != "" {
			io.Copy(io.Discard, resp.Body)
			return true, nil
		}
		// Check body for rate limit indicators without Retry-After header.
		// GitHub returns primary rate limits as 403 with "API rate limit
		// exceeded" and secondary rate limits with "secondary rate limit"
		// or, for content creation such as forks, "was submitted too quickly".
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<16)) // 64KB max
		if readErr != nil {
			return false, nil
		}
		if isRateLimitMessage(string(data)) {
			return true, nil
		}
		// Not a rate limit — return the body so the caller can still use it.
		return false, data
	}
	return false, nil
}

// isTimeoutError reports whether err is an HTTP client timeout (e.g.
// Client.Timeout exceeded) as opposed to a caller-context cancellation
// or deadline. It checks ctx.Err() internally so callers do not need
// to guard against context errors before calling this function.
//
// The context check is necessary because Go's net/http client timeout
// wraps context.DeadlineExceeded internally, making error-only
// introspection unable to distinguish caller deadlines from transport
// timeouts. Checking the caller's context disambiguates: if ctx.Err()
// is non-nil, the caller's context expired; otherwise, any Timeout()
// error is a transport-level timeout worth retrying.
func isTimeoutError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// secondaryRateLimitBackoff is the minimum backoff for secondary rate limits
// when no Retry-After header is present. GitHub's secondary rate limits
// typically require waiting at least 60 seconds.
var secondaryRateLimitBackoff = 60 * time.Second

// mergeRetryPollInterval is the interval for polling head SHA after an
// update-branch call to confirm the branch actually advanced. Overridable in tests.
var mergeRetryPollInterval = 200 * time.Millisecond

// mergeRetryPollTimeout is the maximum time to wait for the head SHA to
// change after an update-branch call. Overridable in tests.
var mergeRetryPollTimeout = 10 * time.Second

// retryDelay calculates how long to wait before retrying.
// It uses the Retry-After header if present, otherwise exponential backoff
// with jitter to prevent thundering-herd effects.
func retryDelay(resp *http.Response, attempt int) time.Duration {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 && secs <= 300 {
			return time.Duration(secs) * time.Second
		}
	}
	var base time.Duration
	if resp.StatusCode == http.StatusForbidden {
		// For secondary rate limits (403), use a longer backoff.
		base = secondaryRateLimitBackoff + time.Duration(math.Pow(2, float64(attempt)))*time.Second
	} else {
		// Exponential backoff: 1s, 2s, 4s, 8s, 16s
		base = time.Duration(math.Pow(2, float64(attempt))) * time.Second
	}
	// Add jitter: randomize between 50-100% of base to desynchronize
	// concurrent callers (e.g. parallel e2e test runners).
	half := base / 2
	return half + time.Duration(randutil.Int64N(int64(half)+1))
}

// checkStatus verifies the response has an acceptable status code and returns
// an APIError if not.
func checkStatus(resp *http.Response, acceptable ...int) error {
	for _, code := range acceptable {
		if resp.StatusCode == code {
			return nil
		}
	}

	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)

	var msg struct {
		Message string           `json:"message"`
		Errors  []APIErrorDetail `json:"errors"`
	}
	if json.Unmarshal(data, &msg) == nil {
		if msg.Message != "" {
			return &APIError{StatusCode: resp.StatusCode, Message: msg.Message, Errors: msg.Errors}
		}
		// Unmarshal succeeded but top-level message is empty. Preserve
		// any error details GitHub included and fall back to the raw
		// response body so callers see the full server response.
		if len(msg.Errors) > 0 {
			return &APIError{StatusCode: resp.StatusCode, Message: http.StatusText(resp.StatusCode), Errors: msg.Errors}
		}
	}
	// Unmarshal failed or yielded no useful fields — use raw body when
	// available so the caller can see exactly what GitHub returned.
	if len(data) > 0 {
		body := string(data)
		const maxLen = 200
		runes := []rune(body)
		if len(runes) > maxLen {
			body = string(runes[:maxLen]) + "..."
		}
		return &APIError{StatusCode: resp.StatusCode, Message: body}
	}
	return &APIError{StatusCode: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
}

// get performs a GET request and checks for success.
func (c *LiveClient) get(ctx context.Context, path string, headers ...requestHeader) (*http.Response, error) {
	resp, err := c.do(ctx, http.MethodGet, path, nil, headers...)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return nil, err
	}
	return resp, nil
}

// getConditional performs a GET request, sending If-None-Match with etag
// when non-empty. notModified is true when the server confirmed the
// cached etag is still current (304); resp is nil in that case and the
// caller must reuse its previously cached body. GitHub does not count a
// 304 against the primary rate-limit budget (verified 2026-08-31: three
// consecutive conditional requests left X-RateLimit-Remaining unchanged).
func (c *LiveClient) getConditional(ctx context.Context, path, etag string) (resp *http.Response, notModified bool, err error) {
	var headers []requestHeader
	if etag != "" {
		headers = append(headers, withHeader("If-None-Match", etag))
	}
	resp, err = c.do(ctx, http.MethodGet, path, nil, headers...)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode == http.StatusNotModified {
		resp.Body.Close()
		return nil, true, nil
	}
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return nil, false, err
	}
	return resp, false, nil
}

// getCachedJSON performs a conditional GET against path and decodes the
// JSON body into v, reusing the cached body on a 304. Only worth it for
// GET paths a caller polls repeatedly with an unchanged result most of
// the time — see etagCache's doc comment.
//
// A body is cached only when it has an ETag, is valid JSON and is within
// etagMaxBodyBytes. If v cannot decode a cached body, the entry is
// dropped so the next request is a plain GET rather than a replay of the
// same failure.
func (c *LiveClient) getCachedJSON(ctx context.Context, path string, v any) error {
	key := c.baseURL + path
	// Don't start a detached fetch for a caller that has already given up.
	if err := ctx.Err(); err != nil {
		return err
	}
	// The shared fetch must not inherit one caller's cancellation: the
	// behaviour suite's scenarios poll the same URLs with independent
	// deadlines, and a waiter must not fail because another scenario's
	// context ended. It runs detached, bounded by etagFetchTimeout, and
	// each caller stops waiting as soon as its own context is done.
	ch := c.etagFlight.DoChan(key, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), etagFetchTimeout)
		defer cancel()
		return c.fetchConditional(fetchCtx, key, path)
	})
	var res singleflight.Result
	select {
	case <-ctx.Done():
		return ctx.Err()
	case res = <-ch:
	}
	if res.Err != nil {
		if ctx.Err() == nil && errors.Is(res.Err, context.DeadlineExceeded) {
			return fmt.Errorf("shared conditional fetch of %s exceeded %s: %w", path, etagFetchTimeout, res.Err)
		}
		return res.Err
	}
	fetched := res.Val.(conditionalBody)
	// json.Unmarshal neither retains nor modifies its input, so decoding
	// straight from the shared body is safe; the cache holds its own copy.
	if err := json.Unmarshal(fetched.body, v); err != nil {
		c.dropCachedETag(key, fetched.etag)
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// conditionalBody is the result of one conditional fetch.
type conditionalBody struct {
	etag string
	body []byte
}

// fetchConditional performs the conditional GET for key and updates the
// cache. It runs inside etagFlight, so at most one runs per key at a time.
func (c *LiveClient) fetchConditional(ctx context.Context, key, path string) (conditionalBody, error) {
	prev, ok := c.lookupCachedETag(key)
	etag := ""
	if ok {
		etag = prev.etag
	}

	resp, notModified, err := c.getConditional(ctx, path, etag)
	if err != nil {
		return conditionalBody{}, err
	}
	if notModified {
		if !ok {
			return conditionalBody{}, fmt.Errorf("GET %s: 304 Not Modified without a cached entry", path)
		}
		// Return a copy: prev.body is the cached backing array.
		return conditionalBody{etag: prev.etag, body: slices.Clone(prev.body)}, nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return conditionalBody{}, fmt.Errorf("read response %s: %w", path, err)
	}
	newETag := resp.Header.Get("ETag")
	if newETag != "" && len(data) <= etagMaxBodyBytes && json.Valid(data) {
		// The store happens before the result reaches any caller, so a
		// caller's decode-failure eviction always comes after it within a
		// flight. Across flights, dropCachedETag only removes an entry
		// still carrying the ETag that failed, so a late drop never
		// removes a newer entry.
		c.storeCachedETag(key, newETag, slices.Clone(data))
	} else if ok {
		// The new representation can't be cached, so the old entry is
		// stale: stop sending its ETag and free its bytes.
		c.dropCachedETag(key, prev.etag)
	}
	return conditionalBody{etag: newETag, body: data}, nil
}

// lookupCachedETag returns a copy of key's entry and marks it most
// recently used.
func (c *LiveClient) lookupCachedETag(key string) (etagEntry, bool) {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	el, ok := c.etagCache[key]
	if !ok {
		return etagEntry{}, false
	}
	c.etagLRU.MoveToFront(el)
	return *el.Value.(*etagEntry), true
}

// storeCachedETag stores (etag, body) under key as the most recently used
// entry, then evicts least recently used entries until both the entry and
// byte bounds hold. Callers must pass a body within etagMaxBodyBytes
// (fetchConditional checks); the new entry itself is never evicted.
func (c *LiveClient) storeCachedETag(key, etag string, body []byte) {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	if c.etagCache == nil {
		c.etagCache = make(map[string]*list.Element)
		c.etagLRU = list.New()
	}
	if el, ok := c.etagCache[key]; ok {
		e := el.Value.(*etagEntry)
		c.etagBytes += len(body) - len(e.body)
		e.etag, e.body = etag, body
		c.etagLRU.MoveToFront(el)
	} else {
		c.etagCache[key] = c.etagLRU.PushFront(&etagEntry{key: key, etag: etag, body: body})
		c.etagBytes += len(body)
	}
	for c.etagLRU.Len() > 1 && (c.etagLRU.Len() > etagCacheLimit || c.etagBytes > etagMaxTotalBytes) {
		c.removeCachedETag(c.etagLRU.Back())
	}
}

// dropCachedETag removes key's entry if it still carries etag.
func (c *LiveClient) dropCachedETag(key, etag string) {
	c.etagMu.Lock()
	defer c.etagMu.Unlock()
	if el, ok := c.etagCache[key]; ok && el.Value.(*etagEntry).etag == etag {
		c.removeCachedETag(el)
	}
}

// removeCachedETag unlinks el. The caller holds etagMu.
func (c *LiveClient) removeCachedETag(el *list.Element) {
	e := el.Value.(*etagEntry)
	c.etagLRU.Remove(el)
	delete(c.etagCache, e.key)
	c.etagBytes -= len(e.body)
}

// post performs a POST request and checks for success.
func (c *LiveClient) post(ctx context.Context, path string, body any) (*http.Response, error) {
	resp, err := c.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated); err != nil {
		return nil, err
	}
	return resp, nil
}

// put performs a PUT request and checks for success.
func (c *LiveClient) put(ctx context.Context, path string, body any) (*http.Response, error) {
	resp, err := c.do(ctx, http.MethodPut, path, body)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated, http.StatusNoContent); err != nil {
		return nil, err
	}
	return resp, nil
}

// patch performs a PATCH request and checks for success.
func (c *LiveClient) patch(ctx context.Context, path string, body any) (*http.Response, error) {
	resp, err := c.do(ctx, http.MethodPatch, path, body)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusNoContent); err != nil {
		return nil, err
	}
	return resp, nil
}

// delete_ performs a DELETE request and checks for success.
func (c *LiveClient) delete_(ctx context.Context, path string) error {
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkStatus(resp, http.StatusNoContent, http.StatusOK)
}

// decodeJSON reads the response body and decodes it into v.
func decodeJSON(resp *http.Response, v any) error {
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

// ListOrgRepos returns non-archived, non-fork repositories for an org.
//
// When includePrivate is false, private repos are also excluded.
//
// When includePrivate is true, private repos are included. This is
// appropriate for per-repo installs where agents run on the target repo
// itself and logs are not publicly exposed.
//
// Forks are excluded because fullsend's trust model assumes org-owned repos
// where CODEOWNERS governance and org-level permissions control agent
// autonomy. Fork repos may have different ownership and CODEOWNERS configs,
// which could bypass human-approval gates. Archived repos are excluded
// because they represent inactive targets where agent work would be wasted.
func (c *LiveClient) ListOrgRepos(ctx context.Context, org string, includePrivate bool) ([]forge.Repository, error) {
	var result []forge.Repository

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/orgs/%s/repos?per_page=100&page=%d&type=all", org, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list org repos page %d: %w", page, err)
		}

		var repos []struct {
			ID            int64  `json:"id"`
			Name          string `json:"name"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
			Private       bool   `json:"private"`
			Archived      bool   `json:"archived"`
			Fork          bool   `json:"fork"`
		}
		if err := decodeJSON(resp, &repos); err != nil {
			return nil, fmt.Errorf("decode org repos page %d: %w", page, err)
		}

		for _, r := range repos {
			if r.Archived || r.Fork {
				continue
			}
			if r.Private && !includePrivate {
				continue
			}
			result = append(result, forge.Repository{
				ID:            r.ID,
				Name:          r.Name,
				FullName:      r.FullName,
				DefaultBranch: r.DefaultBranch,
				Private:       r.Private,
				Archived:      r.Archived,
				Fork:          r.Fork,
			})
		}

		if len(repos) < 100 {
			break
		}
	}

	return result, nil
}

// CreateRepo creates a new repository under an organization.
//
// The repo is created with auto_init: true so that a default branch exists
// immediately. However, GitHub's auto_init is asynchronous — the API returns
// 201 before the initial commit is fully materialized. Callers writing files
// to the new repo via the Contents API should expect transient 404s and
// retry with backoff. See the retry logic in LiveClient.do().
func (c *LiveClient) CreateRepo(ctx context.Context, org, name, description string, private bool) (*forge.Repository, error) {
	payload := map[string]any{
		"name":        name,
		"description": description,
		"private":     private,
		"auto_init":   true,
	}

	resp, err := c.post(ctx, fmt.Sprintf("/orgs/%s/repos", org), payload)
	if err != nil {
		return nil, fmt.Errorf("create repo: %w", err)
	}

	var repo struct {
		ID            int64     `json:"id"`
		Name          string    `json:"name"`
		FullName      string    `json:"full_name"`
		Description   string    `json:"description"`
		DefaultBranch string    `json:"default_branch"`
		Private       bool      `json:"private"`
		CreatedAt     time.Time `json:"created_at"`
	}
	if err := decodeJSON(resp, &repo); err != nil {
		return nil, fmt.Errorf("decode create repo response: %w", err)
	}

	return &forge.Repository{
		ID:            repo.ID,
		Name:          repo.Name,
		FullName:      repo.FullName,
		Description:   repo.Description,
		DefaultBranch: repo.DefaultBranch,
		Private:       repo.Private,
		CreatedAt:     repo.CreatedAt,
	}, nil
}

// GetRepo retrieves a single repository by owner and name.
// Returns forge.ErrNotFound (wrapped) if the repo does not exist.
func (c *LiveClient) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, repo), nil)
	if err != nil {
		return nil, fmt.Errorf("get repo: %w", err)
	}
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return nil, fmt.Errorf("get repo %s/%s: %w", owner, repo, err)
	}

	var r struct {
		ID            int64     `json:"id"`
		Name          string    `json:"name"`
		FullName      string    `json:"full_name"`
		Description   string    `json:"description"`
		DefaultBranch string    `json:"default_branch"`
		Private       bool      `json:"private"`
		Visibility    string    `json:"visibility"`
		Archived      bool      `json:"archived"`
		Fork          bool      `json:"fork"`
		CreatedAt     time.Time `json:"created_at"`

		Parent struct {
			FullName string `json:"full_name"`
		} `json:"parent"`
	}
	if err := decodeJSON(resp, &r); err != nil {
		return nil, fmt.Errorf("decode repo: %w", err)
	}

	return &forge.Repository{
		ID:            r.ID,
		Name:          r.Name,
		FullName:      r.FullName,
		Description:   r.Description,
		DefaultBranch: r.DefaultBranch,
		Private:       r.Private,
		Visibility:    r.Visibility,
		Archived:      r.Archived,
		Fork:          r.Fork,
		CreatedAt:     r.CreatedAt,

		ParentFullName: r.Parent.FullName,
	}, nil
}

// UpdateRepoVisibility sets a repository's visibility to public or private.
func (c *LiveClient) UpdateRepoVisibility(ctx context.Context, owner, repo string, private bool) error {
	body := struct {
		Private bool `json:"private"`
	}{Private: private}
	_, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s", owner, repo), body)
	return err
}

// DeleteRepo deletes a repository.
func (c *LiveClient) DeleteRepo(ctx context.Context, owner, repo string) error {
	return c.delete_(ctx, fmt.Sprintf("/repos/%s/%s", owner, repo))
}

// FindExistingFork checks whether the authenticated user already owns a
// fork of owner/repo by fetching GET /repos/{user}/{repo} and verifying
// the parent relationship. Returns the fork owner login and repo name
// if found, or empty strings when no fork exists. The repo name may
// differ from the upstream name when GitHub renamed it to avoid
// collisions. Only real API errors are returned as err.
func (c *LiveClient) FindExistingFork(ctx context.Context, owner, repo string) (string, string, error) {
	user, err := c.GetAuthenticatedUser(ctx)
	if err != nil {
		return "", "", fmt.Errorf("find existing fork: %w", err)
	}

	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", user, repo), nil)
	if err != nil {
		return "", "", fmt.Errorf("find existing fork: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return "", "", nil
	}
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return "", "", fmt.Errorf("find existing fork of %s/%s: %w", owner, repo, err)
	}

	var r struct {
		Fork   bool   `json:"fork"`
		Name   string `json:"name"`
		Parent struct {
			FullName string `json:"full_name"`
		} `json:"parent"`
	}
	if err := decodeJSON(resp, &r); err != nil {
		return "", "", fmt.Errorf("decode fork check response: %w", err)
	}
	if r.Fork && r.Parent.FullName == owner+"/"+repo {
		return user, r.Name, nil
	}
	return "", "", nil
}

// CreateFork creates a fork of owner/repo under the authenticated user's
// account. If a fork already exists, the GitHub API returns 202 with the
// existing fork metadata, so this call is idempotent. Returns both the
// fork owner login and the actual repo name. The repo name may differ
// from the upstream when the user already has an unrelated repo with the
// same name (GitHub appends a suffix like "-1").
func (c *LiveClient) CreateFork(ctx context.Context, owner, repo string) (string, string, error) {
	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/forks", owner, repo), map[string]any{})
	if err != nil {
		return "", "", fmt.Errorf("create fork of %s/%s: %w", owner, repo, err)
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated, http.StatusAccepted); err != nil {
		return "", "", fmt.Errorf("create fork of %s/%s: %w", owner, repo, err)
	}

	var fork struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if err := decodeJSON(resp, &fork); err != nil {
		return "", "", fmt.Errorf("decode fork response: %w", err)
	}
	return fork.Owner.Login, fork.Name, nil
}

// CreateForkInOrg creates a fork of owner/repo under the specified
// organization with the given name. If a fork of the source already
// exists with the given name, the GitHub API returns 202 with the
// existing fork metadata, so this call is idempotent. Returns the
// actual repo name from the API response.
//
// If a repository with the target name already exists but is not a
// fork of the source, returns forge.ErrNotFork. This pre-check
// prevents a generic GitHub 422 error with a specific sentinel so
// callers can handle the collision gracefully.
func (c *LiveClient) CreateForkInOrg(ctx context.Context, owner, repo, org, forkName string) (string, error) {
	sourceFullName := owner + "/" + repo

	// Pre-check: if a repo with the target name already exists,
	// verify it is a fork of the expected source. GitHub returns a
	// generic 422 when the name is taken by a non-fork repo; this
	// check gives callers a specific ErrNotFork sentinel.
	checkResp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", org, forkName), nil)
	if err == nil {
		if checkResp.StatusCode == http.StatusOK {
			var existing struct {
				Fork   bool   `json:"fork"`
				Name   string `json:"name"`
				Parent struct {
					FullName string `json:"full_name"`
				} `json:"parent"`
			}
			if decErr := decodeJSON(checkResp, &existing); decErr == nil {
				if !existing.Fork {
					return "", fmt.Errorf("repo %s/%s already exists and is not a fork: %w",
						org, forkName, forge.ErrNotFork)
				}
				if existing.Parent.FullName != sourceFullName {
					return "", fmt.Errorf("repo %s/%s is a fork of %s, not %s: %w",
						org, forkName, existing.Parent.FullName, sourceFullName, forge.ErrNotFork)
				}
				// Existing fork of the correct source — idempotent.
				return existing.Name, nil
			}
			// If we can't decode, fall through to fork creation.
		} else {
			checkResp.Body.Close()
		}
	}
	// If the pre-check returned 404 or failed, proceed with fork creation.

	body := map[string]any{
		"organization": org,
		"name":         forkName,
	}
	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/forks", owner, repo), body)
	if err != nil {
		return "", fmt.Errorf("create fork of %s/%s in org %s: %w", owner, repo, org, err)
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated, http.StatusAccepted); err != nil {
		return "", fmt.Errorf("create fork of %s/%s in org %s: %w", owner, repo, org, err)
	}

	var fork struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(resp, &fork); err != nil {
		return "", fmt.Errorf("decode fork response: %w", err)
	}
	return fork.Name, nil
}

// CreateFile creates a new file on the repository's default branch.
func (c *LiveClient) CreateFile(ctx context.Context, owner, repo, path, message string, content []byte) error {
	return c.CreateFileOnBranch(ctx, owner, repo, "", path, message, content)
}

// CreateFileOnBranch creates a file on a specific branch (or default if empty).
//
// Retries on 404 to handle GitHub's async repo initialization: after
// CreateRepo with auto_init, the default branch may not be materialized
// yet and the Contents API returns 404. Also retries on 409 (conflict)
// which can occur when the branch ref is being updated by a concurrent write.
//
// GitHub quirk: writing to .github/workflows/ paths returns 404 (not 403)
// when the token lacks the "workflow" scope. If you hit persistent 404s
// on workflow file creation, the fix is: gh auth refresh -s workflow
func (c *LiveClient) CreateFileOnBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error {
	payload := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
	}
	if branch != "" {
		payload["branch"] = branch
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, path)
	return c.putFileWithRetry(ctx, apiPath, payload, path)
}

// CreateOrUpdateFile creates a file or updates it if it already exists.
// Retries on 404/409 to handle async repo initialization and branch ref races.
func (c *LiveClient) CreateOrUpdateFile(ctx context.Context, owner, repo, path, message string, content []byte) error {
	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, path)

	return c.retryOnRepoRace(ctx, path, func() error {
		// Try to get existing file for its SHA.
		existingResp, err := c.do(ctx, http.MethodGet, apiPath, nil)
		if err != nil {
			return fmt.Errorf("check existing file: %w", err)
		}

		payload := map[string]any{
			"message": message,
			"content": base64.StdEncoding.EncodeToString(content),
		}

		if existingResp.StatusCode == http.StatusOK {
			var existing struct {
				SHA string `json:"sha"`
			}
			if err := decodeJSON(existingResp, &existing); err != nil {
				return fmt.Errorf("decode existing file: %w", err)
			}
			payload["sha"] = existing.SHA
		} else {
			existingResp.Body.Close()
		}

		resp, err := c.put(ctx, apiPath, payload)
		if err != nil {
			if _, sentSHA := payload["sha"]; !sentSHA && isSHANotSupplied(err) {
				err = c.resolveSHANotSupplied(ctx, apiPath, path, content, err)
				if err == nil {
					return nil
				}
			}
			return fmt.Errorf("create or update file %s: %w", path, err)
		}
		resp.Body.Close()
		return nil
	})
}

// CreateOrUpdateFileOnBranch creates or updates a file on a specific branch.
// Like CreateOrUpdateFile, it fetches the existing SHA before updating.
// Retries on 404/409 for async repo init and branch ref races.
func (c *LiveClient) CreateOrUpdateFileOnBranch(ctx context.Context, owner, repo, branch, path, message string, content []byte) error {
	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, path)

	return c.retryOnRepoRace(ctx, path, func() error {
		// Try to get existing file on the branch for its SHA.
		existingResp, err := c.do(ctx, http.MethodGet, apiPath+"?ref="+url.QueryEscape(branch), nil)
		if err != nil {
			return fmt.Errorf("check existing file on branch: %w", err)
		}

		payload := map[string]any{
			"message": message,
			"content": base64.StdEncoding.EncodeToString(content),
			"branch":  branch,
		}

		if existingResp.StatusCode == http.StatusOK {
			var existing struct {
				SHA string `json:"sha"`
			}
			if err := decodeJSON(existingResp, &existing); err != nil {
				return fmt.Errorf("decode existing file: %w", err)
			}
			payload["sha"] = existing.SHA
		} else {
			existingResp.Body.Close()
		}

		resp, err := c.put(ctx, apiPath, payload)
		if err != nil {
			if _, sentSHA := payload["sha"]; !sentSHA && isSHANotSupplied(err) {
				err = c.resolveSHANotSupplied(ctx, apiPath+"?ref="+url.QueryEscape(branch), path, content, err)
				if err == nil {
					return nil
				}
			}
			return fmt.Errorf("create or update file %s on branch %s: %w", path, branch, err)
		}
		resp.Body.Close()
		return nil
	})
}

// isSHANotSupplied reports whether a Contents API PUT sent without a
// "sha" was rejected with GitHub's 422 `"sha" wasn't supplied`, which
// means the file already exists.
func isSHANotSupplied(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	msg := lowerAPIErrorText(apiErr)
	return strings.Contains(msg, `"sha"`) && strings.Contains(msg, "supplied")
}

// resolveSHANotSupplied handles a create-or-update PUT that GitHub
// rejected because the file exists, although the GET just before the PUT
// did not see it. The usual cause is an earlier write by the same call:
// a PUT that was applied but answered 404 or 409 (so retryOnRepoRace ran
// the closure again and its GET read a lagging replica), or a PUT that
// do() resent after an ambiguous 5xx (#10818). The file is re-read at
// readPath, retrying the same replica lag. If its blob already matches
// content the write is done and nil is returned. Otherwise the returned
// error says the file exists with different content; it is not
// overwritten. The returned error wraps putErr, a 422, so retryOnRepoRace
// does not replay the closure.
func (c *LiveClient) resolveSHANotSupplied(ctx context.Context, readPath, path string, content []byte, putErr error) error {
	var existing struct {
		SHA string `json:"sha"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "re-read "+path, "decode "+path, readPath, &existing); err != nil {
		return fmt.Errorf("%w (file exists but re-reading it failed: %v)", putErr, err)
	}
	if existing.SHA == blobSHA(content) {
		log.Printf("create or update %s: file already holds the requested content (an earlier attempt landed); treating as success", path)
		return nil
	}
	return fmt.Errorf("%s already exists with different content (blob %s); not overwriting it: %w", path, existing.SHA, putErr)
}

// putFileWithRetry wraps a single PUT to the Contents API with retry on
// repo race conditions (404 from async repo init, 409 from branch ref races).
func (c *LiveClient) putFileWithRetry(ctx context.Context, apiPath string, payload map[string]any, path string) error {
	return c.retryOnRepoRace(ctx, path, func() error {
		resp, err := c.put(ctx, apiPath, payload)
		if err != nil {
			return fmt.Errorf("create file %s: %w", path, err)
		}
		resp.Body.Close()
		return nil
	})
}

// retryOnRepoRace retries an operation that may fail due to GitHub
// repository initialization races. It handles 404 (async repo/branch
// creation where the ref is not yet materialized) and 409 (branch ref
// update conflicts). Server-side 5xx errors are handled at a lower level
// by do(). It uses linear backoff (2s between attempts) and up to 5
// attempts (~10s total).
func (c *LiveClient) retryOnRepoRace(ctx context.Context, label string, fn func() error) error {
	return c.retryOnRepoRaceIf(ctx, label, func(apiErr *APIError) bool {
		return isTransientStatus(apiErr.StatusCode)
	}, fn)
}

// retryOnRepoRaceIf is retryOnRepoRace with a caller-chosen test for
// which API errors are transient.
func (c *LiveClient) retryOnRepoRaceIf(ctx context.Context, label string, transient func(*APIError) bool, fn func() error) error {
	const attempts = 5
	const delay = 2 * time.Second

	var lastErr error
	for i := range attempts {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}

		// Retry only the API errors the caller's predicate marks as
		// transient; anything else, including non-API errors, fails now.
		var apiErr *APIError
		if !errors.As(lastErr, &apiErr) || !transient(apiErr) {
			return lastErr
		}

		if i < attempts-1 {
			select {
			case <-c.afterFunc(delay):
			case <-ctx.Done():
				return ctx.Err()
			}
			// The target may have changed during the wait.
			if err := checkRetryGuard(ctx, "retry", label); err != nil {
				return err
			}
			log.Printf("retrying %s (attempt %d/%d): %v", label, i+2, attempts, lastErr)
		}
	}
	return fmt.Errorf("%s: %w (after %d attempts)", label, lastErr, attempts)
}

// isTransientStatus returns true for HTTP status codes that indicate a
// repo/branch race condition worth retrying: 404 (async repo init) and
// 409 (branch ref conflict). Server-side 5xx errors are retried at a
// lower level by do().
func isTransientStatus(code int) bool {
	switch code {
	case http.StatusNotFound,
		http.StatusConflict:
		return true
	default:
		return false
	}
}

// getRepoObjectWithRetry GETs a repo, commit or tree for a Git Data
// write or listing and decodes it into v, retrying GitHub's
// read-after-create lag (#7861) as classified by isGitDataReadLag: the
// transient 404/409s plus the "Invalid object requested" 422. Callers here always
// expect the object to exist, so a genuinely missing one costs the full
// retry budget (about 8s) before the error is returned. GetRepo itself is
// not retried: callers use its 404 to test for existence.
func (c *LiveClient) getRepoObjectWithRetry(ctx context.Context, label, decodeLabel, path string, v any) error {
	return c.retryOnRepoRaceIf(ctx, label, isGitDataReadLag, func() error {
		resp, err := c.get(ctx, path)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if err := decodeJSON(resp, v); err != nil {
			return fmt.Errorf("%s: %w", decodeLabel, err)
		}
		return nil
	})
}

// isGitDataReadLag reports whether a Git Data read failed on GitHub's
// read-after-create lag: the usual transient statuses, plus the 422
// "Invalid object requested. SHA must identify a commit or a tree"
// that GitHub returns for a commit or tree SHA that another read just
// returned but this replica has not seen yet. Other 422s are real
// validation errors and are not retried.
func isGitDataReadLag(apiErr *APIError) bool {
	if isTransientStatus(apiErr.StatusCode) {
		return true
	}
	if apiErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	return strings.Contains(lowerAPIErrorText(apiErr), "invalid object requested")
}

// getCommitTreeSHA returns the tree SHA of commitSHA, retrying replica
// lag on a freshly created repo (see getRepoObjectWithRetry).
func (c *LiveClient) getCommitTreeSHA(ctx context.Context, owner, repo, commitSHA string) (string, error) {
	var commitObj struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get commit", "decode commit",
		fmt.Sprintf("/repos/%s/%s/git/commits/%s", owner, repo, commitSHA), &commitObj); err != nil {
		return "", err
	}
	return commitObj.Tree.SHA, nil
}

// CommitFiles atomically commits multiple files to the default branch.
// Returns (false, nil) when all files already match the current tree.
//
// Regular inline files are committed with createCommitOnBranch, which
// GitHub signs (see commit_graphql.go). Anything else uses the Git
// Trees/Blobs/Commits API: text as inline tree content, binaries via the
// Blob API, TreeFile.LocalPath hashed and streamed from disk.
//
// Returns forge.ErrBranchProtected when a rule rejects the commit, also
// wrapping forge.ErrSignedCommitsRequired for a signature rule.
func (c *LiveClient) CommitFiles(ctx context.Context, owner, repo, message string, files []forge.TreeFile) (bool, error) {
	if len(files) == 0 {
		return false, nil
	}

	// Get default branch name.
	var repoInfo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get repo", "decode repo info",
		fmt.Sprintf("/repos/%s/%s", owner, repo), &repoInfo); err != nil {
		return false, err
	}

	return c.commitFilesWithRetry(ctx, owner, repo, repoInfo.DefaultBranch, message, files)
}

func (c *LiveClient) commitFilesWithRetry(ctx context.Context, owner, repo, branch, message string, files []forge.TreeFile) (bool, error) {
	return retryCommitOp(ctx, c, fmt.Sprintf("commit to %s/%s@%s", owner, repo, branch), func() (bool, error) {
		return c.commitFilesTo(ctx, owner, repo, branch, message, files)
	})
}

// retryCommitOp runs op up to three times while it fails with a retriable
// commit error (see isRetriableCommitError), with a jittered delay between
// attempts that doubles on each retry (100-500ms, then 200-1000ms) so
// replication lag has longer to settle before the last attempt.
func retryCommitOp[T any](ctx context.Context, c *LiveClient, label string, op func() (T, error)) (T, error) {
	const maxAttempts = 3
	var result T
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			jitter := time.Duration(100+randutil.IntN(400)) * time.Millisecond << (attempt - 1)
			select {
			case <-ctx.Done():
				var zero T
				return zero, ctx.Err()
			case <-c.afterFunc(jitter):
			}
			// The op rereads the branch head, so a target replaced since
			// the last attempt would be written to instead of rejected.
			if guardErr := checkRetryGuard(ctx, "retry", label); guardErr != nil {
				var zero T
				return zero, guardErr
			}
			log.Printf("retrying %s (attempt %d/%d): %v", label, attempt+1, maxAttempts, err)
		}
		result, err = op()
		if err == nil || !isRetriableCommitError(err) {
			break
		}
	}
	return result, err
}

// CommitFilesToBranch atomically commits multiple files to a specific
// branch. Like CommitFiles, it is idempotent.
func (c *LiveClient) CommitFilesToBranch(ctx context.Context, owner, repo, branch, message string, files []forge.TreeFile) (bool, error) {
	if len(files) == 0 {
		return false, nil
	}
	return c.commitFilesWithRetry(ctx, owner, repo, branch, message, files)
}

// treeEntryInfo is the blob SHA and file mode of one tree entry.
type treeEntryInfo struct {
	sha  string
	mode string
}

// resolveTreePaths looks up each of paths in the tree rootSHA by listing
// one directory level at a time along the path, for use when the
// recursive listing of the whole tree is truncated. Each directory is
// listed at most once. A path absent from the tree is omitted from the
// result. When a directory listing along a path is itself truncated, it
// returns an error rather than treat the path as absent.
func (c *LiveClient) resolveTreePaths(ctx context.Context, owner, repo, rootSHA string, paths []string) (map[string]treeEntryInfo, error) {
	lookup := c.treePathLookup(ctx, owner, repo, rootSHA, false)
	resolved := make(map[string]treeEntryInfo, len(paths))
	for _, p := range paths {
		entry, ok, err := lookup(p)
		if err != nil {
			return nil, err
		}
		if ok {
			resolved[p] = entry
		}
	}
	return resolved, nil
}

// treePathLookup caches directory listings for lookups in one immutable tree.
// Regular-file lookups also reject symbolic links along the requested path.
func (c *LiveClient) treePathLookup(ctx context.Context, owner, repo, rootSHA string, requireRegular bool) func(string) (treeEntryInfo, bool, error) {
	type dirEntry struct {
		typ  string
		sha  string
		mode string
	}
	listings := make(map[string]map[string]dirEntry) // directory path -> entry name -> entry
	list := func(dir, sha string) (map[string]dirEntry, error) {
		if entries, ok := listings[dir]; ok {
			return entries, nil
		}
		var tree struct {
			Tree []struct {
				Path string `json:"path"`
				Mode string `json:"mode"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
			} `json:"tree"`
			Truncated bool `json:"truncated"`
		}
		if err := c.getRepoObjectWithRetry(ctx, "get tree", "decode tree",
			fmt.Sprintf("/repos/%s/%s/git/trees/%s", owner, repo, sha), &tree); err != nil {
			return nil, err
		}
		if tree.Truncated {
			return nil, fmt.Errorf("tree listing for %q too large (truncated); cannot diff", "/"+dir)
		}
		if tree.Tree == nil {
			return nil, fmt.Errorf("missing tree listing for %q", "/"+dir)
		}
		entries := make(map[string]dirEntry, len(tree.Tree))
		for _, e := range tree.Tree {
			entries[e.Path] = dirEntry{typ: e.Type, sha: e.SHA, mode: e.Mode}
		}
		listings[dir] = entries
		return entries, nil
	}

	return func(p string) (treeEntryInfo, bool, error) {
		parts := strings.Split(p, "/")
		dir, sha := "", rootSHA
		for i, name := range parts[:len(parts)-1] {
			entries, err := list(dir, sha)
			if err != nil {
				return treeEntryInfo{}, false, err
			}
			e, ok := entries[name]
			if requireRegular && ok && e.mode == "120000" {
				return treeEntryInfo{}, false, fmt.Errorf("reading %s: %s is a symbolic link", p, strings.Join(parts[:i+1], "/"))
			}
			if !ok || e.typ != "tree" {
				return treeEntryInfo{}, false, nil
			}
			dir, sha = strings.Join(parts[:i+1], "/"), e.sha
		}
		entries, err := list(dir, sha)
		if err != nil {
			return treeEntryInfo{}, false, err
		}
		e, ok := entries[parts[len(parts)-1]]
		if requireRegular && ok && (e.typ != "blob" || (e.mode != "100644" && e.mode != "100755") || e.sha == "") {
			return treeEntryInfo{}, false, fmt.Errorf("reading %s: expected a regular file, got Git type %q, mode %q", p, e.typ, e.mode)
		}
		return treeEntryInfo{sha: e.sha, mode: e.mode}, ok, nil
	}
}

// commitFilesTo is the shared implementation for CommitFiles and
// CommitFilesToBranch. It commits files to the specified branch using
// the Git Trees/Blobs/Commits API.
func (c *LiveClient) commitFilesTo(ctx context.Context, owner, repo, branch, message string, files []forge.TreeFile) (bool, error) {
	// 1. Get current commit SHA from the branch ref.
	// Wrapped in retryOnRepoRace for freshly-created repos/branches where
	// the ref may not be materialized yet (async auto_init).
	var commitSHA string
	if err := c.retryOnRepoRace(ctx, "get branch ref", func() error {
		refResp, refErr := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, repo, escapePathSegments(branch)))
		if refErr != nil {
			return fmt.Errorf("get branch ref: %w", refErr)
		}
		var ref struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if decErr := decodeJSON(refResp, &ref); decErr != nil {
			return fmt.Errorf("decode ref: %w", decErr)
		}
		commitSHA = ref.Object.SHA
		return nil
	}); err != nil {
		return false, err
	}

	// 2. Get the current commit to find its tree SHA. Retried because
	// GitHub's auto_init can make the branch ref readable while the
	// commit object is still propagating (#7861).
	baseTreeSHA, err := c.getCommitTreeSHA(ctx, owner, repo, commitSHA)
	if err != nil {
		return false, err
	}

	// 3. Get the full recursive tree to compare existing blobs.
	var existingTree struct {
		Tree []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			SHA  string `json:"sha"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get tree", "decode tree",
		fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repo, baseTreeSHA), &existingTree); err != nil {
		return false, err
	}
	var existing map[string]treeEntryInfo
	if existingTree.Truncated {
		// The recursive listing is incomplete, so absence from it proves
		// nothing. Resolve only the requested paths instead (#9672).
		paths := make([]string, 0, len(files))
		for _, f := range files {
			paths = append(paths, f.Path)
		}
		existing, err = c.resolveTreePaths(ctx, owner, repo, baseTreeSHA, paths)
		if err != nil {
			return false, err
		}
	} else {
		existing = make(map[string]treeEntryInfo, len(existingTree.Tree))
		for _, entry := range existingTree.Tree {
			existing[entry.Path] = treeEntryInfo{sha: entry.SHA, mode: entry.Mode}
		}
	}

	// 4. Diff the requested files against the tree.
	type pendingChange struct {
		file        forge.TreeFile
		expectedSHA string
		modeOnly    bool // content already matches; only the mode differs
	}
	var changes []pendingChange
	for _, f := range files {
		if f.Delete {
			if _, exists := existing[f.Path]; exists {
				changes = append(changes, pendingChange{file: f})
			}
			continue
		}
		expectedSHA, err := treeFileBlobSHA(f)
		if err != nil {
			return false, fmt.Errorf("hash %s: %w", f.Path, err)
		}
		info, exists := existing[f.Path]
		if exists && info.sha == expectedSHA && info.mode == f.Mode {
			continue
		}
		changes = append(changes, pendingChange{file: f, expectedSHA: expectedSHA, modeOnly: exists && info.sha == expectedSHA})
	}

	// Everything above was a read. Let a caller's guard confirm the target
	// is still the one it meant before the first write, which a retry
	// guard alone would not do until a later attempt.
	if len(changes) > 0 {
		if err := checkMutationGuard(ctx, fmt.Sprintf("commit to %s/%s@%s", owner, repo, branch)); err != nil {
			return false, err
		}
	}

	// 5. Signed GraphQL path unless a changed file needs the Git Data API
	// (see usesGitDataPath).
	changedFiles := make([]forge.TreeFile, 0, len(changes))
	for _, p := range changes {
		changedFiles = append(changedFiles, p.file)
	}
	if !usesGitDataPath(changedFiles) {
		// The mutation cannot change a mode, so a mode-only difference is
		// unchanged here; otherwise every converge would commit an empty diff.
		signed := make([]forge.TreeFile, 0, len(changes))
		for _, p := range changes {
			if !p.modeOnly {
				signed = append(signed, p.file)
			}
		}
		if len(signed) == 0 {
			return false, nil
		}
		if err := c.commitFilesViaGraphQL(ctx, owner, repo, branch, commitSHA, message, signed); err != nil {
			return false, err
		}
		return true, nil
	}

	// 6. Git Data path: build tree entries, uploading blobs for binary and
	// streamed content not already in the tree.
	var changedEntries []map[string]any
	for _, p := range changes {
		f := p.file
		if f.Delete {
			changedEntries = append(changedEntries, map[string]any{
				"path": f.Path,
				"mode": "100644",
				"type": "blob",
				"sha":  nil,
			})
			continue
		}

		entry := map[string]any{
			"path": f.Path,
			"mode": f.Mode,
			"type": "blob",
		}
		inlineText := f.LocalPath == "" && utf8.Valid(f.Content)
		if inlineText {
			entry["content"] = string(f.Content)
		} else {
			blobSHAValue := p.expectedSHA
			if !p.modeOnly {
				createdSHA, err := c.createBlobForFile(ctx, owner, repo, f)
				if err != nil {
					return false, fmt.Errorf("create blob for %s: %w", f.Path, wrapForbidden(err))
				}
				blobSHAValue = createdSHA
			}
			entry["sha"] = blobSHAValue
		}
		changedEntries = append(changedEntries, entry)
	}

	// 7. Create new tree with base_tree + changed entries.
	treePayload := map[string]any{
		"base_tree": baseTreeSHA,
		"tree":      changedEntries,
	}
	newTreeResp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/git/trees", owner, repo), treePayload)
	if err != nil {
		// A transient 422 (see isTransientTreeError) — a base_tree SHA
		// that went stale, a just-created blob not yet visible, or a
		// GitHub-side timeout — is the same class of race as a
		// non-fast-forward on the ref update. Wrap it so
		// commitFilesWithRetry retries the entire operation from scratch.
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity && isTransientTreeError(apiErr) {
			return false, fmt.Errorf("create tree: %w: %w", forge.ErrNonFastForward, err)
		}
		return false, fmt.Errorf("create tree: %w", wrapForbidden(err))
	}
	var newTree struct {
		SHA string `json:"sha"`
	}
	if err := decodeJSON(newTreeResp, &newTree); err != nil {
		return false, fmt.Errorf("decode new tree: %w", err)
	}

	// 8. Create commit with new tree and old commit as parent.
	commitPayload := map[string]any{
		"message": message,
		"tree":    newTree.SHA,
		"parents": []string{commitSHA},
	}
	newCommitResp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/git/commits", owner, repo), commitPayload)
	if err != nil {
		// Same transient 422s as the create-tree step above.
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity && isTransientTreeError(apiErr) {
			return false, fmt.Errorf("create commit: %w: %w", forge.ErrNonFastForward, err)
		}
		return false, fmt.Errorf("create commit: %w", wrapForbidden(err))
	}
	var newCommit struct {
		SHA string `json:"sha"`
	}
	if err := decodeJSON(newCommitResp, &newCommit); err != nil {
		return false, fmt.Errorf("decode new commit: %w", err)
	}

	// 9. Update branch ref to point to new commit.
	// A 422 may indicate branch protection, a non-fast-forward
	// (concurrent modification race), or a just-created commit not yet
	// visible to the refs endpoint (replication lag).
	refPayload := map[string]string{
		"sha": newCommit.SHA,
	}
	refUpdateResp, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", owner, repo, escapePathSegments(branch)), refPayload)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
			// Check order matters: protection messages can contain "fast forward"
			if isBranchProtectionError(apiErr) {
				if isSignedCommitsRequiredMessage(lowerAPIErrorText(apiErr)) {
					return false, fmt.Errorf("update ref: %w: %w: %w", forge.ErrBranchProtected, forge.ErrSignedCommitsRequired, err)
				}
				return false, fmt.Errorf("update ref: %w: %w", forge.ErrBranchProtected, err)
			}
			// A commit not yet visible is the same class of race as the
			// transient create-tree/create-commit 422s above: wrap it so
			// commitFilesWithRetry retries the entire operation from scratch.
			if isNonFastForwardError(apiErr) || isObjectNotYetVisibleError(apiErr) {
				return false, fmt.Errorf("update ref: %w: %w", forge.ErrNonFastForward, err)
			}
		}
		return false, fmt.Errorf("update ref: %w", wrapForbidden(err))
	}
	refUpdateResp.Body.Close()

	return true, nil
}

// DeleteFiles atomically removes paths from the repository default branch
// with a createCommitOnBranch commit, retried like CommitFiles.
func (c *LiveClient) DeleteFiles(ctx context.Context, owner, repo, message string, paths []string) (int, error) {
	if len(paths) == 0 {
		return 0, nil
	}

	var repoInfo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get repo", "decode repo info",
		fmt.Sprintf("/repos/%s/%s", owner, repo), &repoInfo); err != nil {
		return 0, err
	}

	return retryCommitOp(ctx, c, fmt.Sprintf("delete from %s/%s@%s", owner, repo, repoInfo.DefaultBranch), func() (int, error) {
		return c.deleteFilesOnce(ctx, owner, repo, repoInfo.DefaultBranch, message, paths)
	})
}

func (c *LiveClient) deleteFilesOnce(ctx context.Context, owner, repo, branch, message string, paths []string) (int, error) {
	var commitSHA string
	if err := c.retryOnRepoRace(ctx, "get branch ref", func() error {
		refResp, refErr := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, repo, escapePathSegments(branch)))
		if refErr != nil {
			return fmt.Errorf("get branch ref: %w", refErr)
		}
		var ref struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if decErr := decodeJSON(refResp, &ref); decErr != nil {
			return fmt.Errorf("decode ref: %w", decErr)
		}
		commitSHA = ref.Object.SHA
		return nil
	}); err != nil {
		return 0, err
	}

	baseTreeSHA, err := c.getCommitTreeSHA(ctx, owner, repo, commitSHA)
	if err != nil {
		return 0, err
	}

	var existingTree struct {
		Tree []struct {
			Path string `json:"path"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get tree", "decode tree",
		fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repo, baseTreeSHA), &existingTree); err != nil {
		return 0, err
	}
	if existingTree.Truncated {
		return 0, fmt.Errorf("tree too large (truncated); cannot delete")
	}

	existing := make(map[string]struct{}, len(existingTree.Tree))
	for _, entry := range existingTree.Tree {
		existing[entry.Path] = struct{}{}
	}

	var deletions []string
	for _, path := range paths {
		if _, ok := existing[path]; !ok {
			continue
		}
		deletions = append(deletions, path)
	}
	if len(deletions) == 0 {
		return 0, nil
	}

	if _, err := c.createCommitOnBranch(ctx, owner, repo, branch, commitSHA, message, nil, deletions); err != nil {
		return 0, err
	}

	return len(deletions), nil
}

// isBranchProtectionError checks whether a 422 APIError indicates branch
// protection rather than another validation failure (e.g. non-fast-forward).
// It matches both legacy branch protection rules and newer repository rulesets.
// A bare "protected" is safe here because callers only ask on a 422 ref
// update; GraphQL errors use the narrower isBranchProtectionMessage.
func isBranchProtectionError(apiErr *APIError) bool {
	msg := lowerAPIErrorText(apiErr)
	return strings.Contains(msg, "protected") || isBranchProtectionMessage(msg)
}

// lowerAPIErrorText joins the top-level and detail messages, lower-cased,
// for the substring classifiers below.
func lowerAPIErrorText(apiErr *APIError) string {
	msg := apiErr.Message
	for _, d := range apiErr.Errors {
		msg += " " + d.Message
	}
	return strings.ToLower(msg)
}

// isBranchProtectionMessage matches REST ref-update and createCommitOnBranch
// rejections. Rulesets say "Repository rule violations found"; classic
// protection lists the failed checks ("Changes must be made through a pull
// request. Required status check "ci" is expected."), which GraphQL
// prefixes with "protected branch 'x' check failed:". "protected branch"
// rather than "protected": a SAML-enforcement FORBIDDEN says "Resource
// protected by organization SAML enforcement".
func isBranchProtectionMessage(message string) bool {
	msg := strings.ToLower(message)
	return strings.Contains(msg, "protected branch") ||
		strings.Contains(msg, "required status") ||
		strings.Contains(msg, "required review") ||
		strings.Contains(msg, "rule violation") ||
		strings.Contains(msg, "made through a pull request") ||
		strings.Contains(msg, "locked branch") ||
		isSignedCommitsRequiredMessage(msg)
}

// isSignedCommitsRequiredMessage reports whether a protection message is
// GitHub's signed-commits rejection ("Commits must have verified
// signatures."), from a ruleset or classic protection.
func isSignedCommitsRequiredMessage(message string) bool {
	return strings.Contains(strings.ToLower(message), "verified signatures")
}

func isNonFastForwardError(apiErr *APIError) bool {
	msg := lowerAPIErrorText(apiErr)
	return strings.Contains(msg, "not a fast forward") || strings.Contains(msg, "not a fast-forward")
}

// isObjectNotYetVisibleError checks whether a 422 APIError from the
// update-ref step says "Object does not exist": the commit created moments
// earlier is not yet visible to the refs endpoint (replication lag), as
// seen during fresh behaviour-test repository setup.
func isObjectNotYetVisibleError(apiErr *APIError) bool {
	return strings.Contains(lowerAPIErrorText(apiErr), "object does not exist")
}

// isStaleTreeSHAError checks whether a 422 APIError indicates a stale
// tree SHA — the base_tree or tree parameter references an object that no
// longer exists (e.g. due to concurrent branch operations during parallel
// e2e cleanup). This is the same class of race as a non-fast-forward ref
// update and should be retried from scratch.
func isStaleTreeSHAError(apiErr *APIError) bool {
	return strings.Contains(lowerAPIErrorText(apiErr), "tree sha does not exist")
}

// isTransientTreeError checks whether a 422 APIError from the create-tree
// or create-commit step is transient and worth retrying from scratch:
//   - a stale tree SHA (see isStaleTreeSHAError);
//   - "tree.sha <sha> is not a valid blob": a blob created moments earlier
//     is not yet visible to the tree endpoint (replication lag);
//   - "Sorry, your request timed out": a GitHub-side timeout.
//
// Other 422s (validation failures) are not transient.
func isTransientTreeError(apiErr *APIError) bool {
	if isStaleTreeSHAError(apiErr) {
		return true
	}
	msg := lowerAPIErrorText(apiErr)
	return strings.Contains(msg, "is not a valid blob") ||
		strings.Contains(msg, "request timed out")
}

func isAlreadyExistsError(apiErr *APIError) bool {
	return strings.Contains(lowerAPIErrorText(apiErr), "already exists")
}

func isNoChangesError(apiErr *APIError) bool {
	return strings.Contains(lowerAPIErrorText(apiErr), "no commits between")
}

// blobSHA computes the Git blob object SHA-1 required by the forge Git API.
func blobSHA(content []byte) string {
	h := sha1.New() // nosemgrep: go.lang.security.audit.crypto.use-of-sha1
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func blobSHAReader(r io.Reader, size int64) (string, error) {
	h := sha1.New() // nosemgrep: go.lang.security.audit.crypto.use-of-sha1
	fmt.Fprintf(h, "blob %d\x00", size)
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func blobSHAFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	return blobSHAReader(f, info.Size())
}

func treeFileBlobSHA(f forge.TreeFile) (string, error) {
	if f.LocalPath != "" {
		return blobSHAFile(f.LocalPath)
	}
	return blobSHA(f.Content), nil
}

func (c *LiveClient) createBlobForFile(ctx context.Context, owner, repo string, f forge.TreeFile) (string, error) {
	if f.LocalPath != "" {
		return c.createBlobFromFile(ctx, owner, repo, f.LocalPath)
	}
	return c.createBlob(ctx, owner, repo, f.Content)
}

func (c *LiveClient) createBlob(ctx context.Context, owner, repo string, content []byte) (string, error) {
	payload := map[string]string{
		"content":  base64.StdEncoding.EncodeToString(content),
		"encoding": "base64",
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/git/blobs", owner, repo), payload)
	if err != nil {
		return "", fmt.Errorf("create blob: %w", err)
	}
	return decodeBlobSHA(resp)
}

func (c *LiveClient) createBlobFromFile(ctx context.Context, owner, repo, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat blob file: %w", err)
	}
	length := blobJSONLength(info.Size())
	open := func() (io.ReadCloser, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return newBlobJSONReadCloser(f), nil
	}
	resp, err := c.doRequest(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/blobs", owner, repo), length, open)
	if err != nil {
		return "", fmt.Errorf("create blob: %w", err)
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated); err != nil {
		return "", blobTooLargeError(err, info.Size(), length)
	}
	return decodeBlobSHA(resp)
}

// blobTooLargeError makes a 422 "too large" answer to a blob upload
// actionable. GitHub rejects a POST /git/blobs request body above an
// undocumented ceiling with only "Sorry, your input was too large to
// process"; the error names the file size, the encoded request size and
// the observed limit instead. Other errors are returned unchanged.
func blobTooLargeError(err error, fileSize, requestSize int64) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity ||
		!strings.Contains(lowerAPIErrorText(apiErr), "too large") {
		return err
	}
	return fmt.Errorf("file is %d bytes (a %d-byte base64 request body), above the GitHub blob API single-request limit (observed at about 42 MB raw / 56 MB encoded; see https://github.com/fullsend-ai/fullsend/issues/10287): %w",
		fileSize, requestSize, err)
}

func decodeBlobSHA(resp *http.Response) (string, error) {
	var blob struct {
		SHA string `json:"sha"`
	}
	if err := decodeJSON(resp, &blob); err != nil {
		return "", fmt.Errorf("decode blob: %w", err)
	}
	return blob.SHA, nil
}

// GetFileContent retrieves the content of a file from a repository.
func (c *LiveClient) GetFileContent(ctx context.Context, owner, repo, path string) ([]byte, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, escapePathSegments(path)))
	if err != nil {
		return nil, fmt.Errorf("get file content: %w", err)
	}

	var file struct {
		Content string `json:"content"`
	}
	if err := decodeJSON(resp, &file); err != nil {
		return nil, fmt.Errorf("decode file content: %w", err)
	}

	// GitHub's Contents API returns base64 with MIME-style line wrapping.
	cleaned := strings.ReplaceAll(strings.ReplaceAll(file.Content, "\n", ""), "\r", "")
	data, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("decode base64 content: %w", err)
	}
	return data, nil
}

// ReadFirstRegularFile resolves candidate paths in order in one default-branch
// snapshot. The Contents API alone can follow symlinks or omit large bodies.
func (c *LiveClient) ReadFirstRegularFile(ctx context.Context, owner, repo string, paths []string) (string, []byte, error) {
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
		} `json:"commit"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get default branch tip", "decode default branch tip",
		fmt.Sprintf("/repos/%s/%s/commits?per_page=1", url.PathEscape(owner), url.PathEscape(repo)), &commits); err != nil {
		return "", nil, err
	}
	if len(commits) != 1 || commits[0].SHA == "" || commits[0].Commit.Tree.SHA == "" {
		return "", nil, fmt.Errorf("default branch tip is missing its commit or tree SHA")
	}
	tip := commits[0]
	lookup := c.treePathLookup(ctx, owner, repo, tip.Commit.Tree.SHA, true)
	for _, p := range paths {
		entry, ok, err := lookup(p)
		if err != nil {
			return "", nil, err
		}
		if !ok {
			continue
		}
		data, err := c.GetRawFileContentAtRef(ctx, owner, repo, p, tip.SHA)
		if err != nil {
			return "", nil, fmt.Errorf("reading %s: %w", p, err)
		}
		if blobSHA(data) != entry.sha {
			return "", nil, fmt.Errorf("reading %s: content does not match the Git tree entry", p)
		}
		return p, data, nil
	}
	return "", nil, nil
}

// UpdateFileIfMatch writes content through the Contents API with
// expectedSHA as the "sha" precondition (omitted to create only). GitHub
// rejects a stale SHA with 409 and a create over an existing file with a
// 422 naming the missing "sha"; both are returned wrapping
// forge.ErrConflict. The PUT is sent once: it bypasses retryOnRepoRace
// (which would replay a 409) and runs with forge.WithoutAmbiguousRetry so a
// timeout or 5xx is not replayed either.
func (c *LiveClient) UpdateFileIfMatch(ctx context.Context, owner, repo, path, message string, content []byte, expectedSHA string) error {
	payload := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
	}
	if expectedSHA != "" {
		payload["sha"] = expectedSHA
	}
	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, escapePathSegments(path))
	resp, err := c.do(forge.WithoutAmbiguousRetry(ctx), http.MethodPut, apiPath, payload)
	if err != nil {
		return fmt.Errorf("conditional update of %s: %w", path, err)
	}
	if err := checkStatus(resp, http.StatusOK, http.StatusCreated); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && isFileConflict(apiErr) {
			apiErr.cause = forge.ErrConflict
		}
		return fmt.Errorf("conditional update of %s: %w", path, err)
	}
	resp.Body.Close()
	return nil
}

// isFileConflict reports whether a Contents API write was rejected
// because the file's current SHA did not match the request's precondition.
func isFileConflict(e *APIError) bool {
	switch e.StatusCode {
	case http.StatusConflict:
		return true
	case http.StatusUnprocessableEntity:
		return strings.Contains(lowerAPIErrorText(e), "sha")
	default:
		return false
	}
}

// escapePathSegments URL-escapes each segment of a slash-separated path
// individually, preserving the / separators.
func escapePathSegments(p string) string {
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// GetFileContentAtRef retrieves the content of a file at a specific ref
// (commit SHA, branch, or tag). Unlike GetFileContent which reads from
// the default branch, this reads from the specified ref.
func (c *LiveClient) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s",
		url.PathEscape(owner), url.PathEscape(repo), escapePathSegments(path), url.QueryEscape(ref)))
	if err != nil {
		return nil, fmt.Errorf("get file content at ref: %w", err)
	}

	var file struct {
		Content string `json:"content"`
	}
	if err := decodeJSON(resp, &file); err != nil {
		return nil, fmt.Errorf("decode file content: %w", err)
	}

	cleaned := strings.ReplaceAll(strings.ReplaceAll(file.Content, "\n", ""), "\r", "")
	data, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("decode base64 content: %w", err)
	}
	return data, nil
}

// GetRawFileContentAtRef retrieves the content of a file at a specific
// ref like GetFileContentAtRef, but requests the raw media type and
// rejects paths that are not files. It is used where a file must be read
// through a GitHub host's contents API in full, for example the
// agents-repo fallback on a GitHub host other than github.com.
//
// The file is requested with the raw media type, so files the base64
// JSON representation cannot carry (GitHub serves those as content: "",
// encoding: "none" — every file over 1 MiB) are still returned.
//
// On github.com a raw file is never served as application/json, so the
// JSON handling below is defensive, for servers that ignore the raw media
// type and answer with the JSON representation instead. Such a body is
// read as that representation only when it unmistakably is one: a
// directory listing (a non-empty array of entries, each with type, path
// and sha) or a symlink or submodule entry errors, as it did before the
// raw media type; a type "file" object with an encoding of base64 or none
// and a content key is decoded as the contents envelope. Any other JSON
// body — a raw JSON file such as a schema, a manifest or ["bug"] — is
// returned as the file's own bytes, never decoded into empty content.
func (c *LiveClient) GetRawFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s",
		url.PathEscape(owner), url.PathEscape(repo), escapePathSegments(path), url.QueryEscape(ref)),
		withHeader("Accept", "application/vnd.github.raw"))
	if err != nil {
		return nil, fmt.Errorf("get file content at ref: %w", err)
	}
	defer resp.Body.Close()

	body, err := readLimitedBytes(resp.Body, maxFileContentBytes)
	if err != nil {
		return nil, fmt.Errorf("read file content at ref: %w", err)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return body, nil
	}

	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '[' {
		// A directory listing is a non-empty array of entries, each an
		// object with type, path and sha. Any other array is a raw JSON
		// file.
		var entries []contentsJSONEntry
		if err := json.Unmarshal(trimmed, &entries); err == nil && len(entries) > 0 &&
			slices.IndexFunc(entries, func(e contentsJSONEntry) bool { return !e.isEntry() }) < 0 {
			return nil, fmt.Errorf("file %q at %q: the path is a directory, not a file", path, ref)
		}
		return body, nil
	}

	var file contentsJSONEntry
	if err := json.Unmarshal(body, &file); err != nil || file.Type == nil {
		// Not a contents entry: a raw JSON file served with its own type.
		return body, nil
	}
	// A bare "type" key is common in ordinary JSON files (JSON schemas say
	// "type":"object"), so a non-file entry also needs its path and sha.
	if file.isEntry() {
		switch *file.Type {
		case "dir", "symlink", "submodule":
			return nil, fmt.Errorf("file %q at %q: the path is a %s, not a file", path, ref, *file.Type)
		}
	}
	// The envelope is a type "file" object with its encoding ("base64", or
	// "none" over 1 MiB) and a content key. Anything else is the file's
	// own bytes, served as JSON because the raw media type was requested.
	if *file.Type != "file" || file.Encoding == nil || file.Content == nil ||
		(*file.Encoding != "base64" && *file.Encoding != "none") {
		return body, nil
	}
	if *file.Encoding != "base64" || (*file.Content == "" && file.Size > 0) {
		return nil, fmt.Errorf("file %s at %s: the contents response carries no base64 content (encoding %q, size %d); files over 1 MiB need the raw media type", path, ref, *file.Encoding, file.Size)
	}

	cleaned := strings.ReplaceAll(strings.ReplaceAll(*file.Content, "\n", ""), "\r", "")
	data, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil {
		return nil, fmt.Errorf("decode base64 content: %w", err)
	}
	return data, nil
}

// contentsJSONEntry is one entry of the contents API's JSON
// representation: a file, directory, symlink or submodule.
type contentsJSONEntry struct {
	Type     *string `json:"type"`
	SHA      *string `json:"sha"`
	Path     *string `json:"path"`
	Content  *string `json:"content"`
	Encoding *string `json:"encoding"`
	Size     int64   `json:"size"`
}

// isEntry reports whether e carries the type, path and sha keys every
// contents entry has.
func (e contentsJSONEntry) isEntry() bool {
	return e.Type != nil && e.Path != nil && e.SHA != nil
}

// maxFileContentBytes bounds a raw-media file read, matching the 100 MiB
// ceiling GitHub documents for raw contents requests; callers apply their
// own policy bounds on top.
const maxFileContentBytes = 100 << 20

const (
	maxDirDepth    = 10
	maxDirAPIcalls = 100
	maxDirFiles    = 1000
)

// ListDirectoryContents returns all files and subdirectories at the given
// path in a repository at the specified ref. When path points to a directory,
// the GitHub Contents API returns a JSON array of entries.
func (c *LiveClient) ListDirectoryContents(ctx context.Context, owner, repo, path, ref string, recursive bool) ([]forge.DirectoryEntry, error) {
	apiCalls := 0
	fileCount := 0
	return c.listDirContents(ctx, owner, repo, path, ref, recursive, 0, &apiCalls, &fileCount)
}

func (c *LiveClient) listDirContents(ctx context.Context, owner, repo, path, ref string, recursive bool, depth int, apiCalls *int, fileCount *int) ([]forge.DirectoryEntry, error) {
	if depth > maxDirDepth {
		return nil, fmt.Errorf("directory listing exceeded maximum depth of %d at %s", maxDirDepth, path)
	}
	if *apiCalls >= maxDirAPIcalls {
		return nil, fmt.Errorf("directory listing exceeded maximum of %d API calls", maxDirAPIcalls)
	}
	*apiCalls++

	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s",
		url.PathEscape(owner), url.PathEscape(repo), escapePathSegments(path), url.QueryEscape(ref))

	resp, err := c.get(ctx, apiPath)
	if err != nil {
		return nil, fmt.Errorf("list directory: %w", err)
	}

	var entries []struct {
		Name string `json:"name"`
		Path string `json:"path"` // full path from repo root
		Type string `json:"type"` // "file" or "dir"
		Size int    `json:"size"`
	}
	if err := decodeJSON(resp, &entries); err != nil {
		return nil, fmt.Errorf("decode directory listing: %w", err)
	}

	var result []forge.DirectoryEntry
	for _, e := range entries {
		var relPath string
		if path == "" {
			relPath = e.Path
		} else {
			relPath = strings.TrimPrefix(e.Path, path+"/")
		}

		if e.Type == "file" {
			if *fileCount >= maxDirFiles {
				return nil, fmt.Errorf("directory listing exceeded maximum of %d files", maxDirFiles)
			}
			*fileCount++
			result = append(result, forge.DirectoryEntry{
				Path: relPath,
				Type: "file",
				Size: e.Size,
			})
		} else if e.Type == "dir" && recursive {
			subEntries, err := c.listDirContents(ctx, owner, repo, e.Path, ref, true, depth+1, apiCalls, fileCount)
			if err != nil {
				return nil, fmt.Errorf("listing subdirectory %s: %w", e.Path, err)
			}
			for _, sub := range subEntries {
				sub.Path = relPath + "/" + sub.Path
				result = append(result, sub)
			}
		} else if e.Type == "dir" {
			result = append(result, forge.DirectoryEntry{
				Path: relPath,
				Type: "dir",
				Size: 0,
			})
		}
	}

	return result, nil
}

// ListRepositoryFiles returns all file paths in the default branch using
// the Git Trees API (single recursive call).
func (c *LiveClient) ListRepositoryFiles(ctx context.Context, owner, repo string) ([]string, error) {
	// 1. Get default branch.
	var repoInfo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get repo", "decode repo info",
		fmt.Sprintf("/repos/%s/%s", owner, repo), &repoInfo); err != nil {
		return nil, err
	}

	// 2. Get branch ref → commit SHA.
	var commitSHA string
	if err := c.retryOnRepoRace(ctx, "get branch ref", func() error {
		refResp, refErr := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, repo, escapePathSegments(repoInfo.DefaultBranch)))
		if refErr != nil {
			return fmt.Errorf("get branch ref: %w", refErr)
		}
		var ref struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if decErr := decodeJSON(refResp, &ref); decErr != nil {
			return fmt.Errorf("decode ref: %w", decErr)
		}
		commitSHA = ref.Object.SHA
		return nil
	}); err != nil {
		return nil, err
	}

	// 3. Get commit → tree SHA.
	treeSHA, err := c.getCommitTreeSHA(ctx, owner, repo, commitSHA)
	if err != nil {
		return nil, err
	}

	// 4. Get recursive tree → file paths.
	var tree struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"` // "blob" or "tree"
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := c.getRepoObjectWithRetry(ctx, "get tree", "decode tree",
		fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repo, treeSHA), &tree); err != nil {
		return nil, err
	}
	if tree.Truncated {
		return nil, fmt.Errorf("repository tree too large: %w", forge.ErrTreeTruncated)
	}

	paths := make([]string, 0, len(tree.Tree))
	for _, entry := range tree.Tree {
		if entry.Type == "blob" {
			paths = append(paths, entry.Path)
		}
	}
	return paths, nil
}

// DeleteFile deletes a file from the repository's default branch.
// It first fetches the file to obtain its SHA (required by the GitHub Contents
// API), then issues the DELETE. Retries on transient 404/409 errors.
func (c *LiveClient) DeleteFile(ctx context.Context, owner, repo, path, message string) error {
	apiPath := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, repo, path)

	return c.retryOnRepoRace(ctx, path, func() error {
		// GET the file to obtain its SHA.
		existingResp, err := c.do(ctx, http.MethodGet, apiPath, nil)
		if err != nil {
			return fmt.Errorf("get file for delete: %w", err)
		}
		if err := checkStatus(existingResp, http.StatusOK); err != nil {
			return fmt.Errorf("get file %s for delete: %w", path, err)
		}

		var existing struct {
			SHA string `json:"sha"`
		}
		if err := decodeJSON(existingResp, &existing); err != nil {
			return fmt.Errorf("decode file sha: %w", err)
		}

		payload := map[string]string{
			"message": message,
			"sha":     existing.SHA,
		}

		resp, err := c.do(ctx, http.MethodDelete, apiPath, payload)
		if err != nil {
			return fmt.Errorf("delete file %s: %w", path, err)
		}
		defer resp.Body.Close()
		if err := checkStatus(resp, http.StatusOK); err != nil {
			return fmt.Errorf("delete file %s: %w", path, err)
		}
		return nil
	})
}

// GetRef returns the commit SHA for the given ref path (e.g., "heads/main", "tags/v0").
// Each segment of refPath is escaped: git allows "#" and "%" in a ref name,
// and unescaped they would cut or break the request path.
func (c *LiveClient) GetRef(ctx context.Context, owner, repo, refPath string) (string, error) {
	refResp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/ref/%s", owner, repo, escapePathSegments(refPath)))
	if err != nil {
		return "", fmt.Errorf("get ref %s/%s@%s: %w", owner, repo, refPath, err)
	}
	var ref struct {
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	if err := decodeJSON(refResp, &ref); err != nil {
		return "", fmt.Errorf("decode ref: %w", err)
	}
	if ref.Object.Type == "tag" {
		tagResp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/tags/%s", owner, repo, ref.Object.SHA))
		if err != nil {
			return "", fmt.Errorf("dereference tag %s: %w", ref.Object.SHA, err)
		}
		var tag struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if err := decodeJSON(tagResp, &tag); err != nil {
			return "", fmt.Errorf("decode tag object: %w", err)
		}
		return tag.Object.SHA, nil
	}
	return ref.Object.SHA, nil
}

// GetBranchRef returns the HEAD commit SHA for the named branch.
func (c *LiveClient) GetBranchRef(ctx context.Context, owner, repo, branch string) (string, error) {
	return c.GetRef(ctx, owner, repo, "heads/"+branch)
}

// CompareCommits compares two commits and returns their relationship status:
// "ahead" (head is ahead of base), "behind", "identical", or "diverged".
func (c *LiveClient) CompareCommits(ctx context.Context, owner, repo, base, head string) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/compare/%s...%s", owner, repo, escapePathSegments(base), escapePathSegments(head)))
	if err != nil {
		return "", fmt.Errorf("compare commits %s/%s %s...%s: %w", owner, repo, base, head, err)
	}
	var cmp struct {
		Status string `json:"status"`
	}
	if err := decodeJSON(resp, &cmp); err != nil {
		return "", fmt.Errorf("decode compare response: %w", err)
	}
	return cmp.Status, nil
}

// wrapForbidden marks a 403 APIError that is not a rate-limit response as
// forge.ErrForbidden while keeping the underlying APIError in the chain. Other
// errors are returned unchanged. CreateBranch, CreateBranchFromSHA,
// CreateChangeProposal, CreateIssue and the Git Data steps of commitFilesTo
// (blob, tree, commit and ref update) use it so a throttled 403 is not
// reported as a missing permission.
func wrapForbidden(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden && !IsRateLimitError(err) {
		return fmt.Errorf("%w: %w", forge.ErrForbidden, err)
	}
	return err
}

// CreateBranch creates a new branch from the repository's default branch.
func (c *LiveClient) CreateBranch(ctx context.Context, owner, repo, branchName string) error {
	// Step 1: Get the default branch name.
	repoResp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s", owner, repo))
	if err != nil {
		return fmt.Errorf("get repo for default branch: %w", wrapForbidden(err))
	}
	var repoInfo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := decodeJSON(repoResp, &repoInfo); err != nil {
		return fmt.Errorf("decode repo info: %w", err)
	}

	// Step 2: Get the SHA of the default branch.
	refResp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", owner, repo, escapePathSegments(repoInfo.DefaultBranch)))
	if err != nil {
		return fmt.Errorf("get ref for default branch: %w", wrapForbidden(err))
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := decodeJSON(refResp, &ref); err != nil {
		return fmt.Errorf("decode ref: %w", err)
	}

	// Step 3: Create the new branch ref.
	payload := map[string]string{
		"ref": "refs/heads/" + branchName,
		"sha": ref.Object.SHA,
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/git/refs", owner, repo), payload)
	if err != nil {
		return fmt.Errorf("create branch %s: %w", branchName, wrapForbidden(err))
	}
	resp.Body.Close()
	return nil
}

// CreateBranchFromSHA creates a new branch pointing at the given commit SHA.
// Unlike CreateBranch (which resolves the repo's default branch), this allows
// the caller to specify an explicit starting point.
// Returns forge.ErrForbidden on insufficient permissions.
func (c *LiveClient) CreateBranchFromSHA(ctx context.Context, owner, repo, branchName, sha string) error {
	payload := map[string]string{
		"ref": "refs/heads/" + branchName,
		"sha": sha,
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/git/refs", owner, repo), payload)
	if err != nil {
		return fmt.Errorf("create branch %s from SHA: %w", branchName, wrapForbidden(err))
	}
	resp.Body.Close()
	return nil
}

// DeleteBranch deletes a git branch. Returns forge.ErrNotFound (wrapped)
// if the branch does not exist.
func (c *LiveClient) DeleteBranch(ctx context.Context, owner, repo, branchName string) error {
	return c.DeleteRef(ctx, owner, repo, "heads/"+branchName)
}

// DeleteRef deletes a git ref (e.g., "heads/my-branch", "tags/v1.0").
// Returns forge.ErrNotFound (wrapped) if the ref does not exist. GitHub
// reports a missing ref on delete as 422 "Reference does not exist" rather
// than 404, so that response is mapped to forge.ErrNotFound here; the
// generic APIError.Unwrap 422 handling is deliberately left unchanged.
func (c *LiveClient) DeleteRef(ctx context.Context, owner, repo, refPath string) error {
	if err := c.delete_(ctx, fmt.Sprintf("/repos/%s/%s/git/refs/%s", owner, repo, escapePathSegments(refPath))); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity &&
			strings.Contains(lowerAPIErrorText(apiErr), "reference does not exist") {
			return fmt.Errorf("delete ref %s in %s/%s: %w: %w", refPath, owner, repo, forge.ErrNotFound, err)
		}
		return fmt.Errorf("delete ref %s in %s/%s: %w", refPath, owner, repo, err)
	}
	return nil
}

// CreateChangeProposal creates a pull request.
// Returns forge.ErrForbidden (wrapped) on insufficient permissions.
func (c *LiveClient) CreateChangeProposal(ctx context.Context, owner, repo, title, body, head, base string) (*forge.ChangeProposal, error) {
	payload := map[string]string{
		"title": title,
		"body":  body,
		"head":  head,
		"base":  base,
	}

	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/pulls", owner, repo), payload)
	if err != nil {
		return nil, fmt.Errorf("create pull request: %w", wrapForbidden(err))
	}

	var pr struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
		Title   string `json:"title"`
		Number  int    `json:"number"`
	}
	if err := decodeJSON(resp, &pr); err != nil {
		return nil, fmt.Errorf("decode pull request: %w", err)
	}

	return &forge.ChangeProposal{
		ID:     pr.ID,
		URL:    pr.HTMLURL,
		Title:  pr.Title,
		Number: pr.Number,
	}, nil
}

// getRepoNodeID fetches the GraphQL node ID for a repository via the REST
// API. The node ID is needed for GraphQL mutations such as createPullRequest.
func (c *LiveClient) getRepoNodeID(ctx context.Context, owner, repo string) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s", owner, repo))
	if err != nil {
		return "", fmt.Errorf("get repo node ID for %s/%s: %w", owner, repo, err)
	}
	var r struct {
		NodeID string `json:"node_id"`
	}
	if err := decodeJSON(resp, &r); err != nil {
		return "", fmt.Errorf("decode repo node ID for %s/%s: %w", owner, repo, err)
	}
	if r.NodeID == "" {
		return "", fmt.Errorf("empty node ID for %s/%s", owner, repo)
	}
	return r.NodeID, nil
}

// CreateCrossRepoChangeProposal opens a pull request where the head branch
// lives in a different repository than the base. It uses the GraphQL
// createPullRequest mutation with explicit repositoryId and
// headRepositoryId to avoid the ambiguity of the REST API's
// "owner:branch" head format (which fails for same-owner forks).
func (c *LiveClient) CreateCrossRepoChangeProposal(ctx context.Context, baseOwner, baseRepo, headOwner, headRepo, title, body, headBranch, baseBranch string) (*forge.ChangeProposal, error) {
	baseNodeID, err := c.getRepoNodeID(ctx, baseOwner, baseRepo)
	if err != nil {
		return nil, fmt.Errorf("create cross-repo pull request: %w", err)
	}
	headNodeID, err := c.getRepoNodeID(ctx, headOwner, headRepo)
	if err != nil {
		return nil, fmt.Errorf("create cross-repo pull request: %w", err)
	}

	query := `mutation($input: CreatePullRequestInput!) {
		createPullRequest(input: $input) {
			pullRequest {
				fullDatabaseId
				number
				title
				url
			}
		}
	}`
	variables := map[string]any{
		"input": map[string]any{
			"repositoryId":     baseNodeID,
			"headRepositoryId": headNodeID,
			"headRefName":      headBranch,
			"baseRefName":      baseBranch,
			"title":            title,
			"body":             body,
		},
	}
	gqlPayload := map[string]any{
		"query":     query,
		"variables": variables,
	}

	resp, err := c.post(ctx, c.graphqlEndpoint(), gqlPayload)
	if err != nil {
		return nil, fmt.Errorf("create cross-repo pull request via graphql: %w", err)
	}

	var gqlResult struct {
		Data struct {
			CreatePullRequest struct {
				PullRequest struct {
					FullDatabaseID json.RawMessage `json:"fullDatabaseId"`
					Number         int             `json:"number"`
					Title          string          `json:"title"`
					URL            string          `json:"url"`
				} `json:"pullRequest"`
			} `json:"createPullRequest"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := decodeJSON(resp, &gqlResult); err != nil {
		return nil, fmt.Errorf("decode cross-repo pull request response: %w", err)
	}
	if len(gqlResult.Errors) > 0 {
		msg := gqlResult.Errors[0].Message
		// Map the same conditions the REST path surfaces as sentinel
		// errors so callers can treat an existing PR or an empty diff
		// identically regardless of which creation path was used.
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "already exists"):
			return nil, fmt.Errorf("create cross-repo pull request: graphql: %s: %w", msg, forge.ErrAlreadyExists)
		case strings.Contains(lower, "no commits between"):
			return nil, fmt.Errorf("create cross-repo pull request: graphql: %s: %w", msg, forge.ErrNoChanges)
		}
		return nil, fmt.Errorf("create cross-repo pull request: graphql: %s", msg)
	}

	pr := gqlResult.Data.CreatePullRequest.PullRequest
	var id int64
	var number json.Number
	// An unusable optional ID must not discard an already-created PR.
	if json.Unmarshal(pr.FullDatabaseID, &number) == nil {
		id, err = number.Int64()
		if err != nil || id < 1 {
			id = 0
		}
	}
	return &forge.ChangeProposal{
		// BigInt may be a JSON number or string; never round through float64.
		ID:     id,
		URL:    pr.URL,
		Title:  pr.Title,
		Number: pr.Number,
	}, nil
}

// ListRepoPullRequests lists open pull requests for a repository with pagination.
func (c *LiveClient) ListRepoPullRequests(ctx context.Context, owner, repo string) ([]forge.ChangeProposal, error) {
	var result []forge.ChangeProposal

	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100&page=%d", owner, repo, page))
		if err != nil {
			return nil, fmt.Errorf("list pull requests page %d: %w", page, err)
		}

		var prs []struct {
			ID      int64  `json:"id"`
			HTMLURL string `json:"html_url"`
			Title   string `json:"title"`
			Number  int    `json:"number"`
			Head    struct {
				Ref  string `json:"ref"`
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := decodeJSON(resp, &prs); err != nil {
			return nil, fmt.Errorf("decode pull requests page %d: %w", page, err)
		}

		for _, pr := range prs {
			result = append(result, forge.ChangeProposal{
				ID:       pr.ID,
				URL:      pr.HTMLURL,
				Title:    pr.Title,
				Number:   pr.Number,
				Head:     pr.Head.Ref,
				HeadRepo: pr.Head.Repo.FullName,
				Base:     pr.Base.Ref,
				Author:   pr.User.Login,
			})
		}

		if len(prs) < 100 {
			break
		}
	}

	return result, nil
}

// CloseChangeProposal closes an open pull request without merging it.
func (c *LiveClient) CloseChangeProposal(ctx context.Context, owner, repo string, number int) error {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number)
	resp, err := c.patch(ctx, path, map[string]string{"state": "closed"})
	if err != nil {
		return fmt.Errorf("close pull request #%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// GetOrgPlan returns the billing plan name for the org (e.g. "free", "team", "enterprise").
func (c *LiveClient) GetOrgPlan(ctx context.Context, org string) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/orgs/%s", org))
	if err != nil {
		return "", fmt.Errorf("get org plan: %w", err)
	}
	var orgResp struct {
		Plan struct {
			Name string `json:"name"`
		} `json:"plan"`
	}
	if err := decodeJSON(resp, &orgResp); err != nil {
		return "", fmt.Errorf("decode org plan: %w", err)
	}
	return orgResp.Plan.Name, nil
}

// GetAuthenticatedUser returns the login of the authenticated user.
//
// For classic PATs and OAuth tokens the identity comes from GET /user.
// GitHub App JWTs fall back to GET /app and derive "{slug}[bot]".
// Installation access tokens cannot use either REST endpoint; those fall
// back to a GraphQL viewer query, which returns the bot login directly.
func (c *LiveClient) GetAuthenticatedUser(ctx context.Context) (string, error) {
	resp, err := c.get(ctx, "/user")
	if err == nil {
		var user struct {
			Login string `json:"login"`
		}
		if err := decodeJSON(resp, &user); err != nil {
			return "", fmt.Errorf("decode user: %w", err)
		}
		return user.Login, nil
	}

	userErr := err

	// App JWT auth can resolve the bot identity from GET /app.
	appResp, appErr := c.get(ctx, "/app")
	if appErr == nil {
		var app struct {
			Slug string `json:"slug"`
		}
		if decodeErr := decodeJSON(appResp, &app); decodeErr != nil {
			return "", fmt.Errorf("decode app: %w", decodeErr)
		}
		if app.Slug == "" {
			return "", fmt.Errorf("get authenticated user: /app returned empty slug")
		}
		return app.Slug + "[bot]", nil
	}

	// Installation tokens reject /user and /app but support GraphQL viewer.
	login, graphErr := c.graphqlViewerLogin(ctx)
	if graphErr == nil {
		return login, nil
	}

	return "", fmt.Errorf("get authenticated user: %w (app fallback: %v; graphql fallback: %v)", userErr, appErr, graphErr)
}

const graphqlViewerLoginQuery = `query { viewer { login } }`

func (c *LiveClient) graphqlViewerLogin(ctx context.Context) (string, error) {
	resp, err := c.do(ctx, http.MethodPost, c.graphqlEndpoint(), map[string]string{
		"query": graphqlViewerLoginQuery,
	})
	if err != nil {
		return "", fmt.Errorf("graphql viewer query: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", fmt.Errorf("read graphql viewer response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &errResp) == nil && errResp.Message != "" {
			return "", &APIError{StatusCode: resp.StatusCode, Message: errResp.Message}
		}
		return "", &APIError{StatusCode: resp.StatusCode, Message: "graphql viewer query failed"}
	}

	var result struct {
		Data struct {
			Viewer struct {
				Login string `json:"login"`
			} `json:"viewer"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("decode graphql viewer response: %w", err)
	}
	if len(result.Errors) > 0 {
		return "", fmt.Errorf("graphql viewer query: %s", result.Errors[0].Message)
	}
	if result.Data.Viewer.Login == "" {
		return "", fmt.Errorf("graphql viewer query returned empty login")
	}
	return result.Data.Viewer.Login, nil
}

// ListInstallationRepositories returns repository full names when token is a GitHub
// App installation token (HTTP 200). PATs and OAuth tokens that lack installation
// access receive 401/403 and return (nil, 0, false, nil).
func ListInstallationRepositories(ctx context.Context, httpClient *http.Client, baseURL, token string, perPage int) (repos []string, totalCount int, ok bool, err error) {
	if token == "" {
		return nil, 0, false, nil
	}
	if perPage <= 0 {
		perPage = 100
	}

	url := fmt.Sprintf("%s/installation/repositories?per_page=%d", baseURL, perPage)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, false, fmt.Errorf("creating installation repositories request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, false, fmt.Errorf("listing installation repositories: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var result struct {
			TotalCount   int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, 0, false, fmt.Errorf("decoding installation repositories: %w", err)
		}
		repos = make([]string, len(result.Repositories))
		for i, r := range result.Repositories {
			repos[i] = r.FullName
		}
		return repos, result.TotalCount, true, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, 0, false, nil
	default:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, 0, false, &APIError{StatusCode: resp.StatusCode, Message: "installation repositories request failed"}
	}
}

// ProbeInstallationToken reports whether token is a GitHub App installation
// access token by calling GET /installation/repositories. PATs and OAuth
// tokens receive 401/403 on that endpoint.
func ProbeInstallationToken(ctx context.Context, httpClient *http.Client, baseURL, token string) (bool, error) {
	_, _, ok, err := ListInstallationRepositories(ctx, httpClient, baseURL, token, 1)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// IsInstallationToken reports whether the client's token is a GitHub App
// installation access token.
func (c *LiveClient) IsInstallationToken(ctx context.Context) (bool, error) {
	return ProbeInstallationToken(ctx, c.http, c.baseURL, c.token)
}

// GetAuthenticatedUserIdentity returns the display name and email of
// the authenticated user by calling GET /user.
//
// For classic PATs and OAuth tokens the endpoint returns the user's
// profile including name, email, and numeric ID. When name is empty,
// login is used as a fallback. When email is empty, the GitHub noreply
// address is constructed from the user's ID and login.
//
// GitHub App installation tokens cannot call /user, so this method
// returns forge.ErrNotFound for those token types.
func (c *LiveClient) GetAuthenticatedUserIdentity(ctx context.Context) (*forge.UserIdentity, error) {
	resp, err := c.get(ctx, "/user")
	if err != nil {
		// Only wrap with ErrNotFound for HTTP 403/404 responses (e.g., GitHub
		// App installation tokens that cannot call /user). Other errors
		// (network failures, 5xx, rate limits) are returned unwrapped so
		// callers can distinguish permanent from transient failures.
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusNotFound) {
			return nil, fmt.Errorf("get authenticated user identity: %w: %w", forge.ErrNotFound, err)
		}
		return nil, fmt.Errorf("get authenticated user identity: %w", err)
	}

	var user struct {
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
		ID    int64  `json:"id"`
	}
	if err := decodeJSON(resp, &user); err != nil {
		return nil, fmt.Errorf("decode user identity: %w", err)
	}

	name := user.Name
	if name == "" {
		name = user.Login
	}
	email := user.Email
	if email == "" {
		email = fmt.Sprintf("%d+%s@users.noreply.github.com", user.ID, user.Login)
	}

	return &forge.UserIdentity{Name: name, Email: email}, nil
}

// GetTokenScopes returns the OAuth scopes granted to the current token
// by inspecting the X-OAuth-Scopes header from a lightweight API call.
//
// GitHub only populates X-OAuth-Scopes for classic PATs and OAuth tokens.
// Fine-grained PATs and GitHub App installation tokens return an empty
// header, making scope introspection impossible for those token types.
// There is no alternative API to query fine-grained PAT permissions.
// See: https://docs.github.com/en/rest/using-the-rest-api/troubleshooting-the-rest-api#missing-or-incorrect-x-oauth-scopes-header
func (c *LiveClient) GetTokenScopes(ctx context.Context) ([]string, error) {
	resp, err := c.do(ctx, http.MethodHead, "/user", nil)
	if err != nil {
		return nil, fmt.Errorf("checking token scopes: %w", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &APIError{StatusCode: resp.StatusCode, Message: "token validation failed"}
	}

	header := resp.Header.Get("X-OAuth-Scopes")
	if header == "" {
		// Fine-grained tokens and GitHub App tokens don't populate this header.
		// Return nil to indicate scope introspection isn't available.
		return nil, nil
	}

	var scopes []string
	for _, s := range strings.Split(header, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			scopes = append(scopes, s)
		}
	}
	return scopes, nil
}

// CreateRepoSecret creates or updates an encrypted repository secret.
func (c *LiveClient) CreateRepoSecret(ctx context.Context, owner, repo, name, value string) error {
	_, err := c.CreateOrUpdateRepoSecret(ctx, owner, repo, name, value)
	return err
}

// CreateOrUpdateRepoSecret reports whether GitHub created a repository secret.
func (c *LiveClient) CreateOrUpdateRepoSecret(ctx context.Context, owner, repo, name, value string) (bool, error) {
	value = strings.TrimSpace(value)
	// Step 1: Get the repo's public key for secret encryption.
	keyResp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/secrets/public-key", owner, repo))
	if err != nil {
		return false, fmt.Errorf("get public key: %w", err)
	}

	var pubKey struct {
		KeyID string `json:"key_id"`
		Key   string `json:"key"`
	}
	if err := decodeJSON(keyResp, &pubKey); err != nil {
		return false, fmt.Errorf("decode public key: %w", err)
	}

	// Step 2: Decode the public key and encrypt the secret value.
	keyBytes, err := base64.StdEncoding.DecodeString(pubKey.Key)
	if err != nil {
		return false, fmt.Errorf("decode public key base64: %w", err)
	}

	var recipientKey [32]byte
	copy(recipientKey[:], keyBytes)

	encrypted, err := box.SealAnonymous(nil, []byte(value), &recipientKey, nil)
	if err != nil {
		return false, fmt.Errorf("encrypt secret: %w", err)
	}

	// Step 3: Upload the encrypted secret. The key lookup above was a
	// read, so let a caller's guard confirm the target before the write.
	payload := map[string]string{
		"encrypted_value": base64.StdEncoding.EncodeToString(encrypted),
		"key_id":          pubKey.KeyID,
	}
	if err := checkMutationGuard(ctx, fmt.Sprintf("create secret %s on %s/%s", name, owner, repo)); err != nil {
		return false, err
	}

	resp, err := c.put(ctx, fmt.Sprintf("/repos/%s/%s/actions/secrets/%s", owner, repo, name), payload)
	if err != nil {
		return false, fmt.Errorf("create secret %s: %w", name, err)
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusCreated, nil
}

// RepoSecretExists checks if a secret exists in a repository.
func (c *LiveClient) RepoSecretExists(ctx context.Context, owner, repo, name string) (bool, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/secrets/%s", owner, repo, name), nil)
	if err != nil {
		return false, fmt.Errorf("check secret %s: %w", name, err)
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, &APIError{StatusCode: resp.StatusCode, Message: "unexpected status checking secret"}
}

// GetRepoSecretProtection reports whether a repository Actions secret
// exists. GitHub encrypts secrets and masks them in logs, and they have no
// branch-protection scoping, so an existing secret reports both controls.
func (c *LiveClient) GetRepoSecretProtection(ctx context.Context, owner, repo, name string) (forge.SecretProtection, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/secrets/%s", owner, repo, name))
	if isNotFound(err) {
		return forge.SecretProtection{}, nil
	}
	if err != nil {
		return forge.SecretProtection{}, secretReadError(err)
	}
	var metadata struct {
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := decodeJSON(resp, &metadata); err != nil {
		return forge.SecretProtection{}, err
	}
	return forge.SecretProtection{
		Exists: true, Masked: true, Protected: true,
		CreatedAt: metadata.CreatedAt, UpdatedAt: metadata.UpdatedAt,
	}, nil
}

// CreateOrUpdateRepoVariable creates or updates a repository Actions variable.
func (c *LiveClient) CreateOrUpdateRepoVariable(ctx context.Context, owner, repo, name, value string) error {
	payload := map[string]string{
		"value": value,
	}

	// Each distinct write is preceded by the caller's guard, so a target
	// replaced during the PATCH is not written to by the POST fallback.
	if err := checkMutationGuard(ctx, fmt.Sprintf("update variable %s on %s/%s", name, owner, repo)); err != nil {
		return err
	}

	// Try PATCH first (update existing).
	resp, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s/actions/variables/%s", owner, repo, name), payload)
	if err == nil {
		resp.Body.Close()
		return nil
	}

	// If the variable doesn't exist (404), create it.
	if !isNotFound(err) {
		return fmt.Errorf("update variable %s: %w", name, err)
	}

	createPayload := map[string]string{
		"name":  name,
		"value": value,
	}
	if err := checkMutationGuard(ctx, fmt.Sprintf("create variable %s on %s/%s", name, owner, repo)); err != nil {
		return err
	}
	resp2, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/actions/variables", owner, repo), createPayload)
	if err != nil {
		return fmt.Errorf("create variable %s: %w", name, err)
	}
	resp2.Body.Close()
	return nil
}

// RepoVariableExists checks if a variable exists in a repository.
func (c *LiveClient) RepoVariableExists(ctx context.Context, owner, repo, name string) (bool, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/variables/%s", owner, repo, name), nil)
	if err != nil {
		return false, fmt.Errorf("check variable %s: %w", name, err)
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, &APIError{StatusCode: resp.StatusCode, Message: "unexpected status checking variable"}
}

// GetRepoVariable returns the value of a repository Actions variable.
// Returns ("", false, nil) if the variable does not exist.
func (c *LiveClient) GetRepoVariable(ctx context.Context, owner, repo, name string) (string, bool, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/variables/%s", owner, repo, name), nil)
	if err != nil {
		return "", false, fmt.Errorf("get variable %s: %w", name, wrapForbidden(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, wrapForbidden(&APIError{StatusCode: resp.StatusCode, Message: "unexpected status getting variable"})
	}

	var result struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", false, fmt.Errorf("decode variable %s: %w", name, err)
	}
	return result.Value, true, nil
}

// GetRepoVariableInfo returns an Actions variable; GitHub variables are not file-type.
func (c *LiveClient) GetRepoVariableInfo(ctx context.Context, owner, repo, name string) (forge.RepoVariable, bool, error) {
	value, exists, err := c.GetRepoVariable(ctx, owner, repo, name)
	return forge.RepoVariable{Value: value}, exists, err
}

// DeleteRepoVariable deletes a repository Actions variable. It is idempotent:
// a 404 (variable already gone) is not treated as an error.
func (c *LiveClient) DeleteRepoVariable(ctx context.Context, owner, repo, name string) error {
	resp, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/%s/actions/variables/%s", owner, repo, name), nil)
	if err != nil {
		return fmt.Errorf("delete repo variable %s: %w", name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return &APIError{StatusCode: resp.StatusCode, Message: "unexpected status deleting repo variable"}
}

// ListRepoVariables returns all Actions variables for a repository as a
// name-to-value map. Results are paginated; the method follows pagination
// until all variables are fetched or the safety page cap is reached.
func (c *LiveClient) ListRepoVariables(ctx context.Context, owner, repo string) (map[string]string, error) {
	const maxPages = 100
	result := make(map[string]string)
	var totalCount, fetched int

	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/actions/variables?per_page=100&page=%d", owner, repo, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list repo variables page %d: %w", page, err)
		}

		var body struct {
			TotalCount int `json:"total_count"`
			Variables  []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"variables"`
		}
		if err := decodeJSON(resp, &body); err != nil {
			return nil, fmt.Errorf("decode repo variables page %d: %w", page, err)
		}

		totalCount = body.TotalCount
		for _, v := range body.Variables {
			result[v.Name] = v.Value
		}
		fetched += len(body.Variables)

		if fetched >= totalCount || len(body.Variables) == 0 {
			return result, nil
		}
	}

	return nil, fmt.Errorf("list repo variables: pagination exceeded %d pages (fetched %d of %d variables)", maxPages, len(result), totalCount)
}

// DeleteRepoSecret deletes a repository Actions secret. It is idempotent:
// a 404 (secret already gone) is not treated as an error.
func (c *LiveClient) DeleteRepoSecret(ctx context.Context, owner, repo, name string) error {
	resp, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/repos/%s/%s/actions/secrets/%s", owner, repo, name), nil)
	if err != nil {
		return fmt.Errorf("delete repo secret %s: %w", name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return &APIError{StatusCode: resp.StatusCode, Message: "unexpected status deleting repo secret"}
}

// GetWorkflow returns a workflow definition by filename (e.g. repo-maintenance.yml).
func (c *LiveClient) GetWorkflow(ctx context.Context, owner, repo, workflowFile string) (*forge.Workflow, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/workflows/%s", owner, repo, workflowFile))
	if err != nil {
		return nil, fmt.Errorf("get workflow %s: %w", workflowFile, err)
	}

	var wf struct {
		ID    int    `json:"id"`
		Name  string `json:"name"`
		Path  string `json:"path"`
		State string `json:"state"`
	}
	if err := decodeJSON(resp, &wf); err != nil {
		return nil, fmt.Errorf("decode workflow %s: %w", workflowFile, err)
	}

	return &forge.Workflow{
		ID:    wf.ID,
		Name:  wf.Name,
		Path:  wf.Path,
		State: wf.State,
	}, nil
}

// GetLatestWorkflowRun returns the most recent workflow run for a workflow file.
func (c *LiveClient) GetLatestWorkflowRun(ctx context.Context, owner, repo, workflowFile string) (*forge.WorkflowRun, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/workflows/%s/runs?per_page=1", owner, repo, workflowFile))
	if err != nil {
		return nil, fmt.Errorf("get latest workflow run: %w", err)
	}

	var result struct {
		WorkflowRuns []struct {
			ID         int    `json:"id"`
			RunAttempt int    `json:"run_attempt"`
			Name       string `json:"name"`
			Event      string `json:"event"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			CreatedAt  string `json:"created_at"`
		} `json:"workflow_runs"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode workflow runs: %w", err)
	}

	if len(result.WorkflowRuns) == 0 {
		return nil, fmt.Errorf("no workflow runs found for %s", workflowFile)
	}

	run := result.WorkflowRuns[0]
	return &forge.WorkflowRun{
		ID:         run.ID,
		RunAttempt: run.RunAttempt,
		Name:       run.Name,
		Event:      run.Event,
		Status:     run.Status,
		Conclusion: run.Conclusion,
		HTMLURL:    run.HTMLURL,
		CreatedAt:  run.CreatedAt,
	}, nil
}

// GetWorkflowRun returns a specific workflow run by ID.
func (c *LiveClient) GetWorkflowRun(ctx context.Context, owner, repo string, runID int) (*forge.WorkflowRun, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs/%d", owner, repo, runID))
	if err != nil {
		return nil, fmt.Errorf("get workflow run %d: %w", runID, err)
	}

	var run struct {
		ID         int    `json:"id"`
		RunAttempt int    `json:"run_attempt"`
		Name       string `json:"name"`
		Event      string `json:"event"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
		CreatedAt  string `json:"created_at"`
	}
	if err := decodeJSON(resp, &run); err != nil {
		return nil, fmt.Errorf("decode workflow run: %w", err)
	}

	return &forge.WorkflowRun{
		ID:         run.ID,
		RunAttempt: run.RunAttempt,
		Name:       run.Name,
		Event:      run.Event,
		Status:     run.Status,
		Conclusion: run.Conclusion,
		HTMLURL:    run.HTMLURL,
		CreatedAt:  run.CreatedAt,
	}, nil
}

// DispatchWorkflow triggers a workflow_dispatch event on a workflow file.
// GitHub answers 204 No Content, or 200 with the new run's details; both
// mean it accepted the event.
func (c *LiveClient) DispatchWorkflow(ctx context.Context, owner, repo, workflowFile, ref string, inputs map[string]string) error {
	dispatchInputs := make(map[string]string)
	for k, v := range inputs {
		dispatchInputs[k] = v
	}
	payload := map[string]any{
		"ref":    ref,
		"inputs": dispatchInputs,
	}
	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/actions/workflows/%s/dispatches", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(workflowFile)), payload)
	if err != nil {
		return fmt.Errorf("dispatch workflow %s: %w", workflowFile, err)
	}
	if err := checkStatus(resp, http.StatusNoContent, http.StatusOK); err != nil {
		return fmt.Errorf("dispatch workflow %s: %w", workflowFile, err)
	}
	resp.Body.Close()
	return nil
}

// CreateIssue creates a new issue on a repository. Labels are best-effort:
// if GitHub rejects the create because a label is unavailable in the target
// repo, the request is retried without labels so issue creation still succeeds.
func (c *LiveClient) CreateIssue(ctx context.Context, owner, repo, title, body string, labels ...string) (*forge.Issue, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues", url.PathEscape(owner), url.PathEscape(repo))
	payload := map[string]any{"title": title, "body": body}
	if len(labels) > 0 {
		payload["labels"] = labels
	}
	if err := checkMutationGuard(ctx, fmt.Sprintf("create issue on %s/%s", owner, repo)); err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, path, payload)
	if err != nil {
		var apiErr *APIError
		if len(labels) == 0 || !errors.As(err, &apiErr) || !isValidationErrorForField(apiErr, "labels") {
			return nil, fmt.Errorf("create issue: %w", wrapForbidden(err))
		}
		if err := checkMutationGuard(ctx, fmt.Sprintf("create issue without labels on %s/%s", owner, repo)); err != nil {
			return nil, err
		}
		resp, err = c.post(ctx, path, map[string]any{"title": title, "body": body})
		if err != nil {
			return nil, fmt.Errorf("create issue without labels after label rejection: %w", wrapForbidden(err))
		}
	}
	var result struct {
		ID      int64  `json:"id"`
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue: %w", err)
	}
	return &forge.Issue{
		ID:     result.ID,
		Number: result.Number,
		Title:  result.Title,
		Body:   result.Body,
		URL:    result.HTMLURL,
		Labels: labelNames(result.Labels),
	}, nil
}

// AddIssueLabels adds labels to an existing issue.
func (c *LiveClient) AddIssueLabels(ctx context.Context, owner, repo string, number int, labels ...string) error {
	if len(labels) == 0 {
		return nil
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, repo, number), map[string][]string{"labels": labels})
	if err != nil {
		return fmt.Errorf("add issue labels: %w", wrapForbidden(err))
	}
	resp.Body.Close()
	return nil
}

// AddMergeRequestLabels adds labels to a pull request. GitHub addresses
// pull request labels through the issues endpoint, so this delegates to
// AddIssueLabels.
func (c *LiveClient) AddMergeRequestLabels(ctx context.Context, owner, repo string, number int, labels ...string) error {
	return c.AddIssueLabels(ctx, owner, repo, number, labels...)
}

// newLabelColor is the color EnsureLabel gives a label it creates, the
// same default GitHub uses for labels created by applying them to an issue.
const newLabelColor = "ededed"

// EnsureLabel creates a repository label. GitHub answers 422 with an
// already_exists validation error when the label exists; that is success.
func (c *LiveClient) EnsureLabel(ctx context.Context, owner, repo, name string) error {
	path := fmt.Sprintf("/repos/%s/%s/labels", url.PathEscape(owner), url.PathEscape(repo))
	resp, err := c.post(ctx, path, map[string]string{"name": name, "color": newLabelColor})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && isAlreadyExistsValidationError(apiErr) {
			return nil
		}
		return fmt.Errorf("create label %q: %w", name, err)
	}
	resp.Body.Close()
	return nil
}

// LabelExists reports whether the repository has a label named name.
// GitHub looks label names up without regard to case.
func (c *LiveClient) LabelExists(ctx context.Context, owner, repo, name string) (bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/labels/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(name))
	resp, err := c.get(ctx, path)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("get label %q: %w", name, wrapForbidden(err))
	}
	resp.Body.Close()
	return true, nil
}

// CreateLabel creates a repository label with def's metadata. GitHub
// answers 422 with an already_exists validation error when the label
// exists; that is reported as forge.ErrAlreadyExists and changes nothing.
func (c *LiveClient) CreateLabel(ctx context.Context, owner, repo string, def forge.LabelDefinition) error {
	color := def.Color
	if color == "" {
		color = newLabelColor
	}
	body := map[string]string{"name": def.Name, "color": color}
	if def.Description != "" {
		body["description"] = def.Description
	}
	path := fmt.Sprintf("/repos/%s/%s/labels", url.PathEscape(owner), url.PathEscape(repo))
	resp, err := c.post(ctx, path, body)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && isAlreadyExistsValidationError(apiErr) {
			return fmt.Errorf("create label %q: %w: %w", def.Name, forge.ErrAlreadyExists, err)
		}
		return fmt.Errorf("create label %q: %w", def.Name, wrapForbidden(err))
	}
	resp.Body.Close()
	return nil
}

// isAlreadyExistsValidationError reports whether err is a 422 whose
// validation errors include an already_exists entry.
func isAlreadyExistsValidationError(err *APIError) bool {
	if err.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	for _, detail := range err.Errors {
		if detail.Code == "already_exists" {
			return true
		}
	}
	return false
}

// CloseIssue closes an issue by number.
func (c *LiveClient) CloseIssue(ctx context.Context, owner, repo string, number int) error {
	resp, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number), map[string]string{"state": "closed"})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// CloseIssueWithReason closes an issue and sets its state_reason. An
// unsupported reason is rejected before any request.
func (c *LiveClient) CloseIssueWithReason(ctx context.Context, owner, repo string, number int, reason string) error {
	if !forge.ValidIssueCloseReason(reason) {
		return fmt.Errorf("unsupported issue close reason %q", reason)
	}
	resp, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number), map[string]string{"state": "closed", "state_reason": reason})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// UpdateIssueBody replaces the body of an issue.
func (c *LiveClient) UpdateIssueBody(ctx context.Context, owner, repo string, number int, body string) error {
	resp, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number), map[string]string{"body": body})
	if err != nil {
		return fmt.Errorf("update issue #%d body: %w", number, wrapForbidden(err))
	}
	resp.Body.Close()
	return nil
}

// GetIssue returns an issue by number.
func (c *LiveClient) GetIssue(ctx context.Context, owner, repo string, number int) (*forge.Issue, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, number))
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil, forge.ErrNotFound
		}
		return nil, fmt.Errorf("get issue #%d: %w", number, wrapForbidden(err))
	}
	var result struct {
		ID      int64  `json:"id"`
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
		State       string    `json:"state"`
		StateReason string    `json:"state_reason"`
		CreatedAt   string    `json:"created_at"`
		UpdatedAt   string    `json:"updated_at"`
		PullRequest *struct{} `json:"pull_request"`
		User        *struct {
			Login string `json:"login"`
		} `json:"user"`
		Assignees []struct {
			Login string `json:"login"`
		} `json:"assignees"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue #%d: %w", number, err)
	}
	var author string
	if result.User != nil {
		author = result.User.Login
	}
	assignees := make([]string, 0, len(result.Assignees))
	for _, a := range result.Assignees {
		assignees = append(assignees, a.Login)
	}
	return &forge.Issue{
		ID:            result.ID,
		Number:        result.Number,
		Title:         result.Title,
		Body:          result.Body,
		URL:           result.HTMLURL,
		Labels:        labelNames(result.Labels),
		State:         result.State,
		StateReason:   result.StateReason,
		CreatedAt:     result.CreatedAt,
		UpdatedAt:     result.UpdatedAt,
		Author:        author,
		Assignees:     assignees,
		IsPullRequest: result.PullRequest != nil,
	}, nil
}

func labelNames(labels []struct {
	Name string `json:"name"`
}) []string {
	names := make([]string, 0, len(labels))
	for _, label := range labels {
		names = append(names, label.Name)
	}
	return names
}

func isValidationErrorForField(err *APIError, field string) bool {
	if err == nil || err.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	for _, detail := range err.Errors {
		if detail.Field == field {
			return true
		}
	}
	return false
}

// ListOpenIssues returns open issues on a repository, excluding pull requests.
// When labels are provided, GitHub filters to issues carrying those labels.
func (c *LiveClient) ListOpenIssues(ctx context.Context, owner, repo string, labels ...string) ([]forge.Issue, error) {
	var result []forge.Issue

	for page := 1; page <= 100; page++ {
		query := url.Values{}
		query.Set("state", "open")
		query.Set("per_page", "100")
		query.Set("page", strconv.Itoa(page))
		if len(labels) > 0 {
			query.Set("labels", strings.Join(labels, ","))
		}
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/issues?%s", owner, repo, query.Encode()))
		if err != nil {
			return nil, fmt.Errorf("list open issues page %d: %w", page, err)
		}
		var raw []struct {
			ID          int64  `json:"id"`
			Number      int    `json:"number"`
			Title       string `json:"title"`
			Body        string `json:"body"`
			HTMLURL     string `json:"html_url"`
			PullRequest *struct {
				URL string `json:"url"`
			} `json:"pull_request"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode open issues page %d: %w", page, err)
		}
		for _, item := range raw {
			if item.PullRequest != nil {
				continue
			}
			result = append(result, forge.Issue{
				ID:     item.ID,
				Number: item.Number,
				Title:  item.Title,
				Body:   item.Body,
				URL:    item.HTMLURL,
				Labels: labelNames(item.Labels),
			})
		}
		if len(raw) < 100 {
			break
		}
	}
	return result, nil
}

// githubSearchPageSize is the page size SearchIssuesByTitle requests. It
// stays fixed across pages because GitHub derives a page's offset from
// page and per_page together.
const githubSearchPageSize = 100

// githubSearchResultCap is the most results GitHub's search API returns
// for one query, however many match.
const githubSearchResultCap = 1000

// validSearchOwner reports whether owner is a non-empty run of the
// characters GitHub allows in a user or organization name (ASCII letters,
// digits, and hyphens), so it cannot add a search qualifier or operator.
func validSearchOwner(owner string) bool {
	return owner != "" && !strings.ContainsFunc(owner, func(r rune) bool {
		return !isASCIIAlnum(r) && r != '-'
	})
}

// validSearchRepo reports whether repo is a non-empty run of the
// characters GitHub allows in a repository name (ASCII letters, digits,
// hyphens, underscores, and dots), so it cannot add a search qualifier or
// operator.
func validSearchRepo(repo string) bool {
	return repo != "" && !strings.ContainsFunc(repo, func(r rune) bool {
		return !isASCIIAlnum(r) && r != '-' && r != '_' && r != '.'
	})
}

func isASCIIAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// SearchIssuesByTitle implements forge.Client with the issue search API
// (GET /search/issues), qualified to the repository, to issues (not pull
// requests), to title text, and to q.State. Each term is a whole word, so
// it is passed unquoted. The result is complete only when every result
// GitHub counted (total_count) was read, GitHub did not flag the results
// incomplete (incomplete_results, e.g. a search timeout), and neither
// q.MaxResults nor GitHub's 1,000-result cap cut the listing short. The
// search index lags writes, so a just-created issue may be missing.
func (c *LiveClient) SearchIssuesByTitle(ctx context.Context, owner, repo string, q forge.IssueTitleQuery) (*forge.IssueSearchResult, error) {
	if q.MaxResults <= 0 {
		return nil, fmt.Errorf("search issues: MaxResults must be positive, got %d", q.MaxResults)
	}
	if !validSearchOwner(owner) || !validSearchRepo(repo) {
		return nil, fmt.Errorf("search issues: invalid repository %q", owner+"/"+repo)
	}
	parts := []string{"repo:" + owner + "/" + repo, "is:issue", "in:title"}
	switch q.State {
	case forge.IssueStateOpen:
		parts = append(parts, "is:open")
	case forge.IssueStateClosed:
		parts = append(parts, "is:closed")
	case forge.IssueStateAll:
	default:
		return nil, fmt.Errorf("search issues: unsupported state %q", q.State)
	}
	query := strings.Join(append(parts, q.Terms...), " ")

	result := &forge.IssueSearchResult{Issues: []forge.Issue{}}
	providerComplete := true
	seen := 0
	for page := 1; page <= githubSearchResultCap/githubSearchPageSize; page++ {
		params := url.Values{}
		params.Set("q", query)
		params.Set("per_page", strconv.Itoa(githubSearchPageSize))
		params.Set("page", strconv.Itoa(page))
		resp, err := c.get(ctx, "/search/issues?"+params.Encode())
		if err != nil {
			return nil, fmt.Errorf("search issues page %d: %w", page, wrapForbidden(err))
		}
		var raw struct {
			TotalCount        int  `json:"total_count"`
			IncompleteResults bool `json:"incomplete_results"`
			Items             []struct {
				ID          int64     `json:"id"`
				Number      int       `json:"number"`
				Title       string    `json:"title"`
				HTMLURL     string    `json:"html_url"`
				State       string    `json:"state"`
				PullRequest *struct{} `json:"pull_request"`
			} `json:"items"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode issue search page %d: %w", page, err)
		}
		if raw.IncompleteResults {
			providerComplete = false
		}
		seen += len(raw.Items)
		for _, item := range raw.Items {
			if item.PullRequest != nil {
				continue
			}
			if len(result.Issues) >= q.MaxResults {
				return result, nil
			}
			result.Issues = append(result.Issues, forge.Issue{
				ID:     item.ID,
				Number: item.Number,
				Title:  item.Title,
				URL:    item.HTMLURL,
				State:  item.State,
			})
		}
		if seen >= raw.TotalCount {
			result.Complete = providerComplete
			return result, nil
		}
		if len(raw.Items) == 0 {
			// GitHub counted more results than it returned.
			return result, nil
		}
	}
	return result, nil
}

// ListIssueLabelEvents returns labeled events on an issue or pull request.
func (c *LiveClient) ListIssueLabelEvents(ctx context.Context, owner, repo string, number int) ([]forge.IssueLabelEvent, error) {
	var result []forge.IssueLabelEvent

	for page := 1; ; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/events?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list issue label events page %d: %w", page, err)
		}
		var raw []struct {
			Event     string `json:"event"`
			CreatedAt string `json:"created_at"`
			Label     struct {
				Name string `json:"name"`
			} `json:"label"`
			Actor struct {
				Login string `json:"login"`
			} `json:"actor"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode issue label events page %d: %w", page, err)
		}

		for _, r := range raw {
			if r.Event != "labeled" {
				continue
			}
			result = append(result, forge.IssueLabelEvent{
				LabelName:  r.Label.Name,
				ActorLogin: r.Actor.Login,
				CreatedAt:  r.CreatedAt,
			})
		}

		if len(raw) < 100 {
			break
		}
	}
	return result, nil
}

// RemoveIssueLabel removes a label from an issue or pull request.
func (c *LiveClient) RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%s",
		url.PathEscape(owner), url.PathEscape(repo), number, url.PathEscape(label))
	resp, err := c.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return forge.ErrNotFound
	}
	return wrapForbidden(checkStatus(resp, http.StatusNoContent, http.StatusOK))
}

// ListIssueComments returns all comments on an issue, paginating automatically.
func (c *LiveClient) ListIssueComments(ctx context.Context, owner, repo string, number int) ([]forge.IssueComment, error) {
	var result []forge.IssueComment

	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list issue comments page %d: %w", page, err)
		}
		var raw []struct {
			ID      int    `json:"id"`
			NodeID  string `json:"node_id"`
			HTMLURL string `json:"html_url"`
			Body    string `json:"body"`
			User    struct {
				Login string `json:"login"`
			} `json:"user"`
			PerformedViaGitHubApp *struct {
				ClientID string `json:"client_id"`
			} `json:"performed_via_github_app"`
			CreatedAt string `json:"created_at"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decoding issue comments page %d: %w", page, err)
		}

		for _, r := range raw {
			appClientID := ""
			if r.PerformedViaGitHubApp != nil {
				appClientID = r.PerformedViaGitHubApp.ClientID
			}
			result = append(result, forge.IssueComment{
				ID:          r.ID,
				NodeID:      r.NodeID,
				HTMLURL:     r.HTMLURL,
				Body:        r.Body,
				Author:      r.User.Login,
				AppClientID: appClientID,
				CreatedAt:   r.CreatedAt,
			})
		}

		if len(raw) < 100 {
			return result, nil
		}
	}
	return nil, fmt.Errorf("list issue comments: %w", forge.ErrPaginationLimit)
}

// GetIssueComment fetches a single comment by its numeric ID. GitHub
// addresses comments globally (no issue number needed in the path).
// owner and repo are percent-escaped into the request path: callers are
// expected to pass validated identifiers, but escaping keeps a stray
// delimiter in either field from being interpreted as a path or query
// separator instead of literal owner/repo data.
// Returns forge.ErrNotFound (wrapped) if the comment does not exist.
func (c *LiveClient) GetIssueComment(ctx context.Context, owner, repo string, commentID int) (*forge.IssueComment, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/issues/comments/%d", url.PathEscape(owner), url.PathEscape(repo), commentID))
	if err != nil {
		return nil, fmt.Errorf("get issue comment %d: %w", commentID, err)
	}
	var result struct {
		ID       int    `json:"id"`
		NodeID   string `json:"node_id"`
		HTMLURL  string `json:"html_url"`
		IssueURL string `json:"issue_url"`
		Body     string `json:"body"`
		User     struct {
			Login string `json:"login"`
		} `json:"user"`
		CreatedAt string `json:"created_at"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue comment %d: %w", commentID, err)
	}
	return &forge.IssueComment{
		ID:          result.ID,
		NodeID:      result.NodeID,
		HTMLURL:     result.HTMLURL,
		Body:        result.Body,
		Author:      result.User.Login,
		CreatedAt:   result.CreatedAt,
		IssueNumber: parseGitHubIssueNumberFromURL(result.IssueURL),
	}, nil
}

func parseGitHubIssueNumberFromURL(issueURL string) int {
	const marker = "/issues/"
	idx := strings.LastIndex(issueURL, marker)
	if idx < 0 {
		return 0
	}
	rest := strings.TrimSuffix(issueURL[idx+len(marker):], "/")
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// CreateIssueComment creates a new comment on an issue or pull request.
func (c *LiveClient) CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*forge.IssueComment, error) {
	payload := map[string]string{"body": body}
	if err := checkMutationGuard(ctx, fmt.Sprintf("create comment on %s/%s#%d", owner, repo, number)); err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, number), payload)
	if err != nil {
		return nil, fmt.Errorf("create issue comment on #%d: %w", number, err)
	}
	var result struct {
		ID      int    `json:"id"`
		NodeID  string `json:"node_id"`
		HTMLURL string `json:"html_url"`
		Body    string `json:"body"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		CreatedAt string `json:"created_at"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue comment: %w", err)
	}
	return &forge.IssueComment{
		ID:        result.ID,
		NodeID:    result.NodeID,
		HTMLURL:   result.HTMLURL,
		Body:      result.Body,
		Author:    result.User.Login,
		CreatedAt: result.CreatedAt,
	}, nil
}

// UpdateIssueComment updates the body of an existing issue comment. See
// GetIssueComment for why owner and repo are percent-escaped.
func (c *LiveClient) UpdateIssueComment(ctx context.Context, owner, repo string, commentID int, body string) error {
	payload := map[string]string{"body": body}
	resp, err := c.patch(ctx, fmt.Sprintf("/repos/%s/%s/issues/comments/%d", url.PathEscape(owner), url.PathEscape(repo), commentID), payload)
	if err != nil {
		return fmt.Errorf("update issue comment %d: %w", commentID, err)
	}
	resp.Body.Close()
	return nil
}

// DeleteIssueComment deletes an issue comment by its numeric ID.
func (c *LiveClient) DeleteIssueComment(ctx context.Context, owner, repo string, commentID int) error {
	return c.delete_(ctx, fmt.Sprintf("/repos/%s/%s/issues/comments/%d", owner, repo, commentID))
}

// MinimizeComment minimizes (hides) an issue or review comment via the
// GitHub GraphQL API. The caller provides the GraphQL node ID directly
// (available in IssueComment.NodeID and PullRequestReview.NodeID).
// The reason must be one of: ABUSE, OFF_TOPIC, OUTDATED, RESOLVED,
// DUPLICATE, SPAM.
func (c *LiveClient) MinimizeComment(ctx context.Context, nodeID, reason string) error {
	switch reason {
	case "ABUSE", "OFF_TOPIC", "OUTDATED", "RESOLVED", "DUPLICATE", "SPAM":
	default:
		return fmt.Errorf("minimize comment %s: invalid reason %q", nodeID, reason)
	}

	query := `mutation($id: ID!, $reason: ReportedContentClassifiers!) {
		minimizeComment(input: {subjectId: $id, classifier: $reason}) {
			minimizedComment { isMinimized }
		}
	}`
	gqlPayload := map[string]any{
		"query": query,
		"variables": map[string]string{
			"id":     nodeID,
			"reason": reason,
		},
	}
	gqlResp, err := c.post(ctx, c.graphqlEndpoint(), gqlPayload)
	if err != nil {
		return fmt.Errorf("minimize comment %s: %w", nodeID, err)
	}
	var gqlResult struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := decodeJSON(gqlResp, &gqlResult); err != nil {
		return fmt.Errorf("decode minimize response: %w", err)
	}
	if len(gqlResult.Errors) > 0 {
		return fmt.Errorf("minimize comment %s: %s", nodeID, gqlResult.Errors[0].Message)
	}
	return nil
}

// commentMinimizedStatesQuery pages through the conversation comments of
// an issue or pull request with their minimized state. It reads the
// comments from the thread rather than node(id:) so it also works on
// servers whose node lookup does not cover comments.
const commentMinimizedStatesQuery = `query($owner: String!, $name: String!, $number: Int!, $cursor: String) {
	repository(owner: $owner, name: $name) {
		issueOrPullRequest(number: $number) {
			... on Issue {
				comments(first: 100, after: $cursor) {
					nodes { id isMinimized }
					pageInfo { hasNextPage endCursor }
				}
			}
			... on PullRequest {
				comments(first: 100, after: $cursor) {
					nodes { id isMinimized }
					pageInfo { hasNextPage endCursor }
				}
			}
		}
	}
}`

// ListCommentMinimizedStates reads the minimized state of every
// conversation comment on an issue or pull request through the GitHub
// GraphQL API (the REST comment payload does not carry it), keyed by
// comment node ID. A null issueOrPullRequest returns an error wrapping
// forge.ErrNotFound; github.com reports a missing number as a GraphQL
// error instead, returned as a plain error.
func (c *LiveClient) ListCommentMinimizedStates(ctx context.Context, owner, repo string, number int) (map[string]bool, error) {
	type commentPage struct {
		Nodes []struct {
			ID          string `json:"id"`
			IsMinimized bool   `json:"isMinimized"`
		} `json:"nodes"`
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
	}
	type gqlResponse struct {
		Data struct {
			Repository *struct {
				IssueOrPullRequest *struct {
					Comments commentPage `json:"comments"`
				} `json:"issueOrPullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	states := map[string]bool{}
	var cursor *string
	for page := 1; page <= 100; page++ {
		gqlPayload := map[string]any{
			"query": commentMinimizedStatesQuery,
			"variables": map[string]any{
				"owner":  owner,
				"name":   repo,
				"number": number,
				"cursor": cursor,
			},
		}
		gqlResp, err := c.post(ctx, c.graphqlEndpoint(), gqlPayload)
		if err != nil {
			return nil, fmt.Errorf("read minimized comment states on #%d page %d: %w", number, page, err)
		}
		var gqlResult gqlResponse
		if err := decodeJSON(gqlResp, &gqlResult); err != nil {
			return nil, fmt.Errorf("decode minimized comment states on #%d page %d: %w", number, page, err)
		}
		if len(gqlResult.Errors) > 0 {
			return nil, fmt.Errorf("read minimized comment states on #%d: %s", number, gqlResult.Errors[0].Message)
		}
		if gqlResult.Data.Repository == nil || gqlResult.Data.Repository.IssueOrPullRequest == nil {
			return nil, fmt.Errorf("read minimized comment states on #%d: %w", number, forge.ErrNotFound)
		}
		comments := gqlResult.Data.Repository.IssueOrPullRequest.Comments
		for _, n := range comments.Nodes {
			states[n.ID] = n.IsMinimized
		}
		if !comments.PageInfo.HasNextPage {
			return states, nil
		}
		if comments.PageInfo.EndCursor == "" {
			return nil, fmt.Errorf("read minimized comment states on #%d page %d: missing pagination cursor", number, page)
		}
		next := comments.PageInfo.EndCursor
		cursor = &next
	}
	return nil, fmt.Errorf("read minimized comment states on #%d: %w", number, forge.ErrPaginationLimit)
}

// validReactionContent lists the emoji reaction values accepted by the
// GitHub reactions API.
var validReactionContent = []string{"+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"}

// AddIssueReaction adds an emoji reaction to an issue or pull request.
func (c *LiveClient) AddIssueReaction(ctx context.Context, owner, repo string, number int, content string) (int64, error) {
	if !slices.Contains(validReactionContent, content) {
		return 0, fmt.Errorf("add issue reaction: invalid content %q", content)
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/reactions", owner, repo, number), map[string]string{"content": content})
	if err != nil {
		return 0, fmt.Errorf("add issue reaction on #%d: %w", number, err)
	}
	var result struct {
		ID int64 `json:"id"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return 0, fmt.Errorf("decode issue reaction: %w", err)
	}
	return result.ID, nil
}

// DeleteIssueReaction removes a previously added reaction by ID.
func (c *LiveClient) DeleteIssueReaction(ctx context.Context, owner, repo string, number int, reactionID int64) error {
	return c.delete_(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/reactions/%d", owner, repo, number, reactionID))
}

// AddIssueCommentReaction adds an emoji reaction to an issue/PR comment.
func (c *LiveClient) AddIssueCommentReaction(ctx context.Context, owner, repo string, commentID int, content string) (int64, error) {
	if !slices.Contains(validReactionContent, content) {
		return 0, fmt.Errorf("add issue comment reaction: invalid content %q", content)
	}
	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions", owner, repo, commentID), map[string]string{"content": content})
	if err != nil {
		return 0, fmt.Errorf("add issue comment reaction on comment %d: %w", commentID, err)
	}
	var result struct {
		ID int64 `json:"id"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return 0, fmt.Errorf("decode issue comment reaction: %w", err)
	}
	return result.ID, nil
}

// DeleteIssueCommentReaction removes a previously added comment reaction by ID.
func (c *LiveClient) DeleteIssueCommentReaction(ctx context.Context, owner, repo string, commentID int, reactionID int64) error {
	return c.delete_(ctx, fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions/%d", owner, repo, commentID, reactionID))
}

// ListIssueReactions returns the emoji reactions on an issue or pull request.
func (c *LiveClient) ListIssueReactions(ctx context.Context, owner, repo string, number int) ([]forge.Reaction, error) {
	var result []forge.Reaction

	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/reactions?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list issue reactions on #%d page %d: %w", number, page, err)
		}
		var items []struct {
			ID      int64  `json:"id"`
			Content string `json:"content"`
			User    struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := decodeJSON(resp, &items); err != nil {
			return nil, fmt.Errorf("decode issue reactions page %d: %w", page, err)
		}
		for _, item := range items {
			result = append(result, forge.Reaction{
				ID:      item.ID,
				Content: item.Content,
				User:    item.User.Login,
			})
		}
		if len(items) < 100 {
			break
		}
	}
	return result, nil
}

// GetPullRequestInfo returns branch/repo context for a pull request.
func (c *LiveClient) GetPullRequestInfo(ctx context.Context, owner, repo string, number int) (*forge.PullRequestInfo, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number))
	if err != nil {
		return nil, fmt.Errorf("get pull request #%d: %w", number, err)
	}

	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
		ChangedFiles int `json:"changed_files"`
	}
	if err := decodeJSON(resp, &pr); err != nil {
		return nil, fmt.Errorf("decode pull request #%d: %w", number, err)
	}
	headRepo := pr.Head.Repo.FullName
	baseRepo := pr.Base.Repo.FullName
	isFork := headRepo == "" || baseRepo == "" || !strings.EqualFold(headRepo, baseRepo)
	return &forge.PullRequestInfo{
		Number:       pr.Number,
		HTMLURL:      pr.HTMLURL,
		HeadRepo:     headRepo,
		BaseRepo:     baseRepo,
		HeadRef:      pr.Head.Ref,
		BaseRef:      pr.Base.Ref,
		HeadSHA:      pr.Head.SHA,
		BaseSHA:      pr.Base.SHA,
		ChangedFiles: pr.ChangedFiles,
		AuthorID:     pr.User.Login,
		IsFork:       isFork,
	}, nil
}

// GetPullRequestAuthorizationContext returns fields used by the e2e CI gate.
func (c *LiveClient) GetPullRequestAuthorizationContext(ctx context.Context, owner, repo string, number int) (*forge.PullRequestAuthorizationContext, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number))
	if err != nil {
		return nil, fmt.Errorf("get pull request #%d for authorization: %w", number, err)
	}

	var pr struct {
		UpdatedAt string `json:"updated_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := decodeJSON(resp, &pr); err != nil {
		return nil, fmt.Errorf("decode pull request #%d for authorization: %w", number, err)
	}
	return &forge.PullRequestAuthorizationContext{
		AuthorLogin: pr.User.Login,
		UpdatedAt:   pr.UpdatedAt,
		Labels:      labelNames(pr.Labels),
	}, nil
}

// GetPullRequestHeadSHA returns the current HEAD commit SHA of a pull request.
func (c *LiveClient) GetPullRequestHeadSHA(ctx context.Context, owner, repo string, number int) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number))
	if err != nil {
		return "", fmt.Errorf("get pull request #%d: %w", number, err)
	}

	var pr struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := decodeJSON(resp, &pr); err != nil {
		return "", fmt.Errorf("decode pull request #%d: %w", number, err)
	}
	return pr.Head.SHA, nil
}

// ListPullRequestFiles returns the file paths changed by a pull request.
// GitHub caps PR file lists at 3000 files total regardless of pagination.
func (c *LiveClient) ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]string, error) {
	var files []string
	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/files?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list pull request files page %d: %w", page, err)
		}
		var raw []struct {
			Filename string `json:"filename"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decoding pull request files page %d: %w", page, err)
		}
		for _, f := range raw {
			files = append(files, f.Filename)
		}
		if len(raw) < 100 {
			break
		}
	}
	return files, nil
}

// pullRequestFileModesResult holds blob modes keyed by path for the old and
// new trees used in the review-deduplication identity.
type pullRequestFileModesResult struct {
	old map[string]string
	new map[string]string
}

// pullRequestFileModes returns Git tree modes keyed by path. GitHub's PR file
// endpoint omits mode changes, so the base and head trees are the source of
// truth for the review-deduplication identity.
func (c *LiveClient) pullRequestFileModes(ctx context.Context, owner, repo string, number int) (pullRequestFileModesResult, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, number))
	if err != nil {
		return pullRequestFileModesResult{}, err
	}
	var pr struct {
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := decodeJSON(resp, &pr); err != nil {
		return pullRequestFileModesResult{}, err
	}
	if pr.Base.SHA == "" || pr.Head.SHA == "" {
		return pullRequestFileModesResult{}, fmt.Errorf("pull request is missing base or head SHA")
	}
	compareResp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/compare/%s...%s", owner, repo, pr.Base.SHA, pr.Head.SHA))
	if err != nil {
		return pullRequestFileModesResult{}, fmt.Errorf("finding pull request merge base: %w", err)
	}
	var comparison struct {
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
	}
	if err := decodeJSON(compareResp, &comparison); err != nil {
		return pullRequestFileModesResult{}, fmt.Errorf("decoding pull request merge base: %w", err)
	}
	if comparison.MergeBaseCommit.SHA == "" {
		return pullRequestFileModesResult{}, fmt.Errorf("compare response is missing merge base SHA")
	}
	result := pullRequestFileModesResult{old: make(map[string]string), new: make(map[string]string)}
	for i, sha := range []string{comparison.MergeBaseCommit.SHA, pr.Head.SHA} {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/trees/%s?recursive=1", owner, repo, sha))
		if err != nil {
			return pullRequestFileModesResult{}, err
		}
		var tree struct {
			Truncated bool `json:"truncated"`
			Tree      []struct {
				Path string `json:"path"`
				Mode string `json:"mode"`
				Type string `json:"type"`
			} `json:"tree"`
		}
		if err := decodeJSON(resp, &tree); err != nil {
			return pullRequestFileModesResult{}, err
		}
		if tree.Truncated {
			return pullRequestFileModesResult{}, fmt.Errorf("git tree is truncated")
		}
		for _, entry := range tree.Tree {
			if entry.Type == "blob" && entry.Path != "" && entry.Mode != "" {
				if i == 0 {
					result.old[entry.Path] = entry.Mode
				} else {
					result.new[entry.Path] = entry.Mode
				}
			}
		}
	}
	return result, nil
}

// ListPullRequestCommits returns the commit SHAs on a pull request,
// oldest first (the order GitHub's API reports them in). GitHub caps PR
// commit lists at 250 commits regardless of pagination.
func (c *LiveClient) ListPullRequestCommits(ctx context.Context, owner, repo string, number int) ([]string, error) {
	var shas []string
	for page := 1; page <= 3; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list pull request commits page %d: %w", page, err)
		}
		var raw []struct {
			SHA string `json:"sha"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decoding pull request commits page %d: %w", page, err)
		}
		for _, cm := range raw {
			shas = append(shas, cm.SHA)
		}
		if len(raw) < 100 {
			break
		}
	}
	return shas, nil
}

// ListPullRequestFileDiffs returns the files changed by a pull request
// along with their unified diff patches. Same API endpoint as
// ListPullRequestFiles but also extracts the patch field.
func (c *LiveClient) ListPullRequestFileDiffs(ctx context.Context, owner, repo string, number int) ([]forge.PullRequestFileDiff, error) {
	var files []forge.PullRequestFileDiff
	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/files?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list pull request file diffs page %d: %w", page, err)
		}
		var raw []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
			Status           string `json:"status"`
			Patch            string `json:"patch"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decoding pull request file diffs page %d: %w", page, err)
		}
		for _, f := range raw {
			files = append(files, forge.PullRequestFileDiff{
				Path:         f.Filename,
				PreviousPath: f.PreviousFilename,
				Status:       f.Status,
				Patch:        f.Patch,
			})
		}
		// GitHub may cap the files endpoint at 3,000 entries. Return the
		// available entries with a typed error so inline-comment validation
		// can still use their hunks while hash consumers fail open.
		if len(files) >= 3000 {
			return files, fmt.Errorf("%w at 3000 files", forge.ErrDiffListingTruncated)
		}
		if len(raw) < 100 {
			break
		}
	}
	// The pull-files endpoint does not expose Git tree modes. Enrich the
	// listing from the base and head trees when possible; if that metadata is
	// unavailable, hash consumers fail open rather than suppressing a review.
	if modes, err := c.pullRequestFileModes(ctx, owner, repo, number); err == nil {
		for i := range files {
			oldPath := files[i].PreviousPath
			if oldPath == "" && files[i].Status != "added" {
				oldPath = files[i].Path
			}
			newPath := files[i].Path
			if files[i].Status == "removed" {
				newPath = ""
			}
			files[i].OldMode = modes.old[oldPath]
			files[i].NewMode = modes.new[newPath]
			files[i].ModesVerified = true
			if files[i].Status != "added" && files[i].OldMode == "" {
				files[i].ModesVerified = false
			}
			if files[i].Status != "removed" && files[i].NewMode == "" {
				files[i].ModesVerified = false
			}
		}
	} else {
		log.Printf("could not enrich pull request file diffs with verified modes for %s/%s#%d: %v", owner, repo, number, err)
	}
	return files, nil
}

// CreatePullRequestReview submits a formal review on a pull request.
// The event must be one of: APPROVE, REQUEST_CHANGES, COMMENT.
// When commitSHA is non-empty it is sent as commit_id, pinning the
// review to that commit. GitHub rejects the request if the commit is
// not the PR's current HEAD, closing the TOCTOU gap between the
// stale-head check and review submission.
// When comments is non-nil, inline diff comments are attached to the
// review via the GitHub "comments" field.
func (c *LiveClient) CreatePullRequestReview(ctx context.Context, owner, repo string, number int, event, body, commitSHA string, comments []forge.ReviewComment) error {
	switch event {
	case "APPROVE", "REQUEST_CHANGES", "COMMENT":
	default:
		return fmt.Errorf("create review on #%d: invalid event %q", number, event)
	}

	type reviewComment struct {
		Path        string `json:"path"`
		Line        int    `json:"line,omitempty"`
		Body        string `json:"body"`
		SubjectType string `json:"subject_type,omitempty"`
	}

	// GitHub's subject_type: "file" is inferred from Line==0 so forge
	// callers don't need to know about this GitHub-specific field.

	type reviewPayload struct {
		Event    string          `json:"event"`
		Body     string          `json:"body"`
		CommitID string          `json:"commit_id,omitempty"`
		Comments []reviewComment `json:"comments,omitempty"`
	}

	payload := reviewPayload{
		Event:    event,
		Body:     body,
		CommitID: commitSHA,
	}
	for _, rc := range comments {
		c := reviewComment{
			Path: rc.Path,
			Line: rc.Line,
			Body: rc.Body,
		}
		if rc.Line == 0 {
			c.SubjectType = "file"
		}
		payload.Comments = append(payload.Comments, c)
	}

	resp, err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, repo, number), payload)
	if err != nil {
		return fmt.Errorf("create pull request review on #%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// ListPullRequestReviews returns all reviews on a pull request, paginating automatically.
func (c *LiveClient) ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]forge.PullRequestReview, error) {
	var result []forge.PullRequestReview

	for page := 1; page <= 100; page++ {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100&page=%d", owner, repo, number, page))
		if err != nil {
			return nil, fmt.Errorf("list pull request reviews page %d: %w", page, err)
		}
		var raw []struct {
			ID     int    `json:"id"`
			NodeID string `json:"node_id"`
			User   struct {
				Login string `json:"login"`
			} `json:"user"`
			State       string `json:"state"`
			Body        string `json:"body"`
			SubmittedAt string `json:"submitted_at"`
			CommitID    string `json:"commit_id"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decoding pull request reviews page %d: %w", page, err)
		}

		for _, r := range raw {
			result = append(result, forge.PullRequestReview{
				ID:          r.ID,
				NodeID:      r.NodeID,
				User:        r.User.Login,
				State:       r.State,
				Body:        r.Body,
				SubmittedAt: r.SubmittedAt,
				CommitID:    r.CommitID,
			})
		}

		if len(raw) < 100 {
			return result, nil
		}
	}
	return nil, fmt.Errorf("list pull request reviews: %w", forge.ErrPaginationLimit)
}

// ListPullRequestReviewThreads returns the pull request's review threads and
// their comments through GitHub's GraphQL API. GitHub exposes review threads
// only through GraphQL, so keeping this operation here prevents callers from
// bypassing the forge abstraction with a raw `gh api` invocation.
func (c *LiveClient) ListPullRequestReviewThreads(ctx context.Context, owner, repo string, number int) (forge.ReviewThreadPage, error) {
	const query = `query($owner: String!, $name: String!, $number: Int!, $cursor: String) {
		repository(owner: $owner, name: $name) {
			pullRequest(number: $number) {
				reviewThreads(first: 100, after: $cursor) {
					pageInfo { hasNextPage endCursor }
					nodes {
						id
						isResolved
						path
						diffSide
						line
						startDiffSide
						startLine
						originalLine
						originalStartLine
						isOutdated
						resolvedBy { login __typename }
						comments(first: 100) {
							pageInfo { hasNextPage }
							nodes {
								author { login __typename }
								body
								createdAt
							}
						}
					}
				}
			}
		}
	}`

	type gqlThread struct {
		ID                string  `json:"id"`
		IsResolved        bool    `json:"isResolved"`
		Path              string  `json:"path"`
		DiffSide          string  `json:"diffSide"`
		Line              *int    `json:"line"`
		StartDiffSide     *string `json:"startDiffSide"`
		StartLine         *int    `json:"startLine"`
		OriginalLine      *int    `json:"originalLine"`
		OriginalStartLine *int    `json:"originalStartLine"`
		IsOutdated        bool    `json:"isOutdated"`
		ResolvedBy        *struct {
			Login string `json:"login"`
			Type  string `json:"__typename"`
		} `json:"resolvedBy"`
		Comments struct {
			PageInfo struct {
				HasNextPage bool `json:"hasNextPage"`
			} `json:"pageInfo"`
			Nodes []struct {
				Author struct {
					Login string `json:"login"`
					Type  string `json:"__typename"`
				} `json:"author"`
				Body      string `json:"body"`
				CreatedAt string `json:"createdAt"`
			} `json:"nodes"`
		} `json:"comments"`
	}

	type gqlResult struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []gqlThread `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	result := forge.ReviewThreadPage{}
	var cursor *string
	roleCache := make(map[string]struct {
		role     normevent.ActorRole
		verified bool
	})
	resolveRole := func(login, actorType string) (normevent.ActorRole, bool) {
		if login == "" || actorType != "User" {
			return normevent.RoleNone, false
		}
		if cached, ok := roleCache[login]; ok {
			return cached.role, cached.verified
		}
		perm, err := c.fetchCollaboratorPermission(ctx, owner, repo, login)
		if err != nil {
			verified := forge.IsNotFound(err)
			roleCache[login] = struct {
				role     normevent.ActorRole
				verified bool
			}{normevent.RoleNone, verified}
			return normevent.RoleNone, verified
		}
		// A successful response is verified only when it authoritatively
		// establishes the role; unnormalizable data stays RoleNone unverified.
		permission, verified := perm.normalizedRole()
		role := normevent.RoleNone
		if verified {
			role = normevent.MapGitHubPermission(permission)
		}
		roleCache[login] = struct {
			role     normevent.ActorRole
			verified bool
		}{role, verified}
		return role, verified
	}
	for page := 1; page <= 20; page++ {
		variables := map[string]any{
			"owner":  owner,
			"name":   repo,
			"number": number,
			"cursor": cursor,
		}
		resp, err := c.post(ctx, c.graphqlEndpoint(), map[string]any{"query": query, "variables": variables})
		if err != nil {
			return forge.ReviewThreadPage{}, fmt.Errorf("list pull request review threads page %d: %w", page, err)
		}
		var decoded gqlResult
		if err := decodeJSON(resp, &decoded); err != nil {
			return forge.ReviewThreadPage{}, fmt.Errorf("decode pull request review threads page %d: %w", page, err)
		}
		if len(decoded.Errors) > 0 {
			return forge.ReviewThreadPage{}, fmt.Errorf("list pull request review threads: %s", decoded.Errors[0].Message)
		}

		threads := decoded.Data.Repository.PullRequest.ReviewThreads
		for _, thread := range threads.Nodes {
			converted := forge.ReviewThread{
				ID:                thread.ID,
				ResolvedByRole:    normevent.RoleNone,
				IsResolved:        thread.IsResolved,
				Path:              thread.Path,
				Side:              githubDiffSide(thread.DiffSide),
				Line:              thread.Line,
				StartLine:         thread.StartLine,
				OriginalLine:      thread.OriginalLine,
				OriginalStartLine: thread.OriginalStartLine,
				IsOutdated:        &thread.IsOutdated,
				CommentsTruncated: thread.Comments.PageInfo.HasNextPage,
			}
			// Outdated multi-line threads have a null startLine but may still
			// report startDiffSide and originalStartLine, so do not gate on
			// startLine.
			if thread.StartDiffSide != nil {
				converted.StartSide = githubDiffSide(*thread.StartDiffSide)
			}
			// GitHub reports the current line on one side only.
			if converted.Side != nil && thread.Line != nil {
				line := *thread.Line
				if *converted.Side == forge.DiffSideLeft {
					converted.OldLine = &line
				} else {
					converted.NewLine = &line
				}
			}
			if thread.ResolvedBy != nil {
				converted.ResolvedBy = thread.ResolvedBy.Login
				converted.ResolvedByType = thread.ResolvedBy.Type
				converted.ResolvedByRole, converted.ResolvedByRoleVerified = resolveRole(thread.ResolvedBy.Login, thread.ResolvedBy.Type)
			}
			for _, comment := range thread.Comments.Nodes {
				role, roleVerified := resolveRole(comment.Author.Login, comment.Author.Type)
				converted.Comments = append(converted.Comments, forge.ReviewThreadComment{
					Author:             comment.Author.Login,
					AuthorType:         comment.Author.Type,
					AuthorRole:         role,
					AuthorRoleVerified: roleVerified,
					Body:               comment.Body,
					CreatedAt:          comment.CreatedAt,
				})
			}
			result.Threads = append(result.Threads, converted)
		}

		if !threads.PageInfo.HasNextPage {
			break
		}
		if threads.PageInfo.EndCursor == "" {
			return forge.ReviewThreadPage{}, fmt.Errorf("list pull request review threads page %d: missing pagination cursor", page)
		}
		next := threads.PageInfo.EndCursor
		cursor = &next
		if page == 20 {
			result.Truncated = true
		}
	}
	return result, nil
}

// githubDiffSide maps GitHub's DiffSide enum (LEFT, RIGHT) to the normalized
// forge.DiffSide. Unknown or empty values map to nil.
func githubDiffSide(side string) *forge.DiffSide {
	var normalized forge.DiffSide
	switch side {
	case "LEFT":
		normalized = forge.DiffSideLeft
	case "RIGHT":
		normalized = forge.DiffSideRight
	default:
		return nil
	}
	return &normalized
}

// DismissPullRequestReview dismisses a review, changing its state to DISMISSED.
func (c *LiveClient) DismissPullRequestReview(ctx context.Context, owner, repo string, number, reviewID int, message string) error {
	payload := map[string]string{
		"message": message,
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d/dismissals", owner, repo, number, reviewID)
	resp, err := c.put(ctx, path, payload)
	if err != nil {
		return fmt.Errorf("dismiss review %d on #%d: %w", reviewID, number, err)
	}
	resp.Body.Close()
	return nil
}

// MergeChangeProposal squash-merges a pull request by number.
// If the merge fails with a 409 (head branch out of date), it updates the PR
// branch and retries up to 3 times with a short delay between attempts.
func (c *LiveClient) MergeChangeProposal(ctx context.Context, owner, repo string, number int) error {
	const maxAttempts = 3
	mergePath := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", owner, repo, number)

	var lastMergeErr error
	for attempt := range maxAttempts {
		resp, err := c.put(ctx, mergePath, map[string]string{"merge_method": "squash"})
		if err == nil {
			resp.Body.Close()
			return nil
		}

		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
			return fmt.Errorf("merge pull request #%d: %w", number, err)
		}
		lastMergeErr = err

		if attempt < maxAttempts-1 {
			headSHA, shaErr := c.GetPullRequestHeadSHA(ctx, owner, repo, number)
			if shaErr != nil {
				return fmt.Errorf("merge pull request #%d: get head SHA: %w", number, shaErr)
			}

			if err := c.UpdatePullRequestBranch(ctx, owner, repo, number); err != nil {
				return fmt.Errorf("merge pull request #%d: update branch failed: %w", number, err)
			}

			// Poll until the head SHA advances, confirming the async
			// update-branch actually landed before we retry the merge.
			if err := c.awaitBranchUpdate(ctx, owner, repo, number, headSHA); err != nil {
				return fmt.Errorf("merge pull request #%d: %w", number, err)
			}
		}
	}

	return fmt.Errorf("merge pull request #%d: branch remained out of date after %d update-and-retry attempts: %w", number, maxAttempts, lastMergeErr)
}

// UpdatePullRequestBranch updates a PR's head branch by merging the base
// branch into it (GitHub's PUT /repos/{owner}/{repo}/pulls/{number}/update-branch).
// The GitHub API returns 202 Accepted for this endpoint.
func (c *LiveClient) UpdatePullRequestBranch(ctx context.Context, owner, repo string, number int) error {
	resp, err := c.do(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/%s/pulls/%d/update-branch", owner, repo, number), nil)
	if err != nil {
		return fmt.Errorf("update pull request branch #%d: %w", number, err)
	}
	if err := checkStatus(resp, http.StatusAccepted); err != nil {
		return fmt.Errorf("update pull request branch #%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// awaitBranchUpdate polls the PR's head SHA until it differs from oldSHA,
// confirming that an async update-branch call has landed. It polls at
// mergeRetryPollInterval and gives up after mergeRetryPollTimeout, falling
// through so the caller can retry the merge (which will get another 409 if
// the update still hasn't landed).
func (c *LiveClient) awaitBranchUpdate(ctx context.Context, owner, repo string, number int, oldSHA string) error {
	deadline := c.afterFunc(mergeRetryPollTimeout)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return nil // timed out; let the caller retry the merge
		case <-c.afterFunc(mergeRetryPollInterval):
			newSHA, err := c.GetPullRequestHeadSHA(ctx, owner, repo, number)
			if err != nil {
				continue // transient error; keep polling
			}
			if newSHA != oldSHA {
				return nil
			}
		}
	}
}

// ListWorkflowRuns returns recent workflow runs for a workflow file.
func (c *LiveClient) ListWorkflowRuns(ctx context.Context, owner, repo, workflowFile string) ([]forge.WorkflowRun, error) {
	var result struct {
		WorkflowRuns []struct {
			ID         int    `json:"id"`
			RunAttempt int    `json:"run_attempt"`
			Name       string `json:"name"`
			Event      string `json:"event"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			CreatedAt  string `json:"created_at"`
		} `json:"workflow_runs"`
	}
	if err := c.getCachedJSON(ctx, fmt.Sprintf("/repos/%s/%s/actions/workflows/%s/runs?per_page=10", owner, repo, workflowFile), &result); err != nil {
		return nil, fmt.Errorf("list workflow runs: %w", err)
	}
	runs := make([]forge.WorkflowRun, len(result.WorkflowRuns))
	for i, r := range result.WorkflowRuns {
		runs[i] = forge.WorkflowRun{
			ID:         r.ID,
			RunAttempt: r.RunAttempt,
			Name:       r.Name,
			Event:      r.Event,
			Status:     r.Status,
			Conclusion: r.Conclusion,
			HTMLURL:    r.HTMLURL,
			CreatedAt:  r.CreatedAt,
		}
	}
	return runs, nil
}

// ListWorkflowRunsSince returns workflow runs for workflowFile created at or
// after since, paginating through as many 100-per-page requests as needed
// instead of ListWorkflowRuns's single per_page=10 request. GitHub orders
// runs newest-first, so once a page's run was created before since (or a
// short page signals the end of the listing), earlier pages cannot contain
// anything newer and pagination stops. Without this, earliest-round
// selection (harnessRoundPollOnce) could miss an eligible, unconsumed run
// that ten newer harness runs — for this agent or others — pushed past the
// first page (#7996 review).
func (c *LiveClient) ListWorkflowRunsSince(ctx context.Context, owner, repo, workflowFile string, since time.Time) ([]forge.WorkflowRun, error) {
	const maxPages = 100
	const perPage = 100
	var all []forge.WorkflowRun
	for page := 1; page <= maxPages; page++ {
		var result struct {
			WorkflowRuns []struct {
				ID         int    `json:"id"`
				RunAttempt int    `json:"run_attempt"`
				Name       string `json:"name"`
				Event      string `json:"event"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				HTMLURL    string `json:"html_url"`
				CreatedAt  string `json:"created_at"`
			} `json:"workflow_runs"`
		}
		path := fmt.Sprintf("/repos/%s/%s/actions/workflows/%s/runs?per_page=%d&page=%d",
			url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(workflowFile), perPage, page)
		if err := c.getCachedJSON(ctx, path, &result); err != nil {
			return nil, fmt.Errorf("list workflow runs since page %d: %w", page, err)
		}
		if len(result.WorkflowRuns) == 0 {
			return all, nil
		}
		reachedBoundary := false
		for _, r := range result.WorkflowRuns {
			if runTime, parseErr := time.Parse(time.RFC3339, r.CreatedAt); parseErr == nil && runTime.Before(since) {
				reachedBoundary = true
				break
			}
			all = append(all, forge.WorkflowRun{
				ID:         r.ID,
				RunAttempt: r.RunAttempt,
				Name:       r.Name,
				Event:      r.Event,
				Status:     r.Status,
				Conclusion: r.Conclusion,
				HTMLURL:    r.HTMLURL,
				CreatedAt:  r.CreatedAt,
			})
		}
		if reachedBoundary || len(result.WorkflowRuns) < perPage {
			return all, nil
		}
	}
	return nil, fmt.Errorf("list workflow runs since: pagination exceeded %d pages", maxPages)
}

// ListRecentWorkflowRuns returns recent workflow runs across all workflows.
func (c *LiveClient) ListRecentWorkflowRuns(ctx context.Context, owner, repo string, perPage int) ([]forge.WorkflowRun, error) {
	if perPage <= 0 {
		perPage = 30
	}
	if perPage > 100 {
		perPage = 100
	}
	var result struct {
		WorkflowRuns []struct {
			ID         int    `json:"id"`
			RunAttempt int    `json:"run_attempt"`
			Name       string `json:"name"`
			Event      string `json:"event"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			CreatedAt  string `json:"created_at"`
			Path       string `json:"path"`
		} `json:"workflow_runs"`
	}
	if err := c.getCachedJSON(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs?per_page=%d", owner, repo, perPage), &result); err != nil {
		return nil, fmt.Errorf("list recent workflow runs: %w", err)
	}
	runs := make([]forge.WorkflowRun, len(result.WorkflowRuns))
	for i, r := range result.WorkflowRuns {
		runs[i] = forge.WorkflowRun{
			ID:         r.ID,
			RunAttempt: r.RunAttempt,
			Name:       r.Name,
			Event:      r.Event,
			Status:     r.Status,
			Conclusion: r.Conclusion,
			HTMLURL:    r.HTMLURL,
			CreatedAt:  r.CreatedAt,
			Path:       r.Path,
		}
	}
	return runs, nil
}

// ListWorkflowRunJobs returns the jobs within a workflow run, paginating
// through as many 100-per-page requests as needed. A single
// per_page=100 request only ever returns the first page, so a run with
// more than 100 jobs (e.g. a large matrix build) could silently drop
// jobs beyond that page. Earliest-round selection
// (harnessRoundPollOnce) relies on this listing to find an agent's job
// within a run; a truncated listing could make it treat the agent as
// absent from the earliest eligible run and fall through to a later
// run instead (#7996 review).
//
// owner and repo are escaped with url.PathEscape, as ListWorkflowRunsSince
// already does, since an unescaped delimiter (e.g. "#") would otherwise let
// the jobs suffix and pagination query be parsed as part of the path/query
// rather than a fragment (#7996 review).
func (c *LiveClient) ListWorkflowRunJobs(ctx context.Context, owner, repo string, runID int) ([]forge.WorkflowJob, error) {
	const maxPages = 100
	const perPage = 100
	var jobs []forge.WorkflowJob
	for page := 1; page <= maxPages; page++ {
		var result struct {
			Jobs []struct {
				ID         int    `json:"id"`
				RunAttempt int    `json:"run_attempt"`
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"jobs"`
		}
		path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?per_page=%d&page=%d",
			url.PathEscape(owner), url.PathEscape(repo), runID, perPage, page)
		label := fmt.Sprintf("list workflow run jobs for %s/%s run %d page %d", owner, repo, runID, page)
		if err := c.getCachedJSON(ctx, path, &result); err != nil {
			if page == 1 && forge.IsNotFound(err) {
				// GitHub has been observed to 404 the first page for runs
				// that have not started; the cause is unverified (#9124).
				// Report the shape only — absence still depends on the run
				// status. A later-page 404 is a partially readable listing
				// and never carries the sentinel.
				return nil, fmt.Errorf("%s: %w: %w", label, forge.ErrJobsListingNotFoundFirstPage, err)
			}
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		if len(result.Jobs) == 0 {
			return jobs, nil
		}
		for _, j := range result.Jobs {
			jobs = append(jobs, forge.WorkflowJob{
				ID:         j.ID,
				RunAttempt: j.RunAttempt,
				Name:       j.Name,
				Status:     j.Status,
				Conclusion: j.Conclusion,
			})
		}
		if len(result.Jobs) < perPage {
			return jobs, nil
		}
	}
	return nil, fmt.Errorf("list workflow run jobs: pagination exceeded %d pages", maxPages)
}

// ListWorkflowRunArtifacts returns artifacts uploaded by a workflow run.
// It paginates like ListWorkflowRunJobs so runs with more than one page of
// artifacts (e.g. large dispatch matrices) are returned in full.
func (c *LiveClient) ListWorkflowRunArtifacts(ctx context.Context, owner, repo string, runID int) ([]forge.WorkflowArtifact, error) {
	const maxPages = 100
	const perPage = 100
	var artifacts []forge.WorkflowArtifact
	for page := 1; page <= maxPages; page++ {
		var result struct {
			Artifacts []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"artifacts"`
		}
		path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/artifacts?per_page=%d&page=%d", url.PathEscape(owner), url.PathEscape(repo), runID, perPage, page)
		if err := c.getCachedJSON(ctx, path, &result); err != nil {
			return nil, fmt.Errorf("list workflow run artifacts page %d: %w", page, err)
		}
		for _, art := range result.Artifacts {
			artifacts = append(artifacts, forge.WorkflowArtifact{ID: art.ID, Name: art.Name})
		}
		if len(result.Artifacts) < perPage {
			return artifacts, nil
		}
	}
	return nil, fmt.Errorf("list workflow run artifacts: pagination exceeded %d pages", maxPages)
}

// DownloadWorkflowRunArtifact returns the zip archive for a workflow artifact.
func (c *LiveClient) DownloadWorkflowRunArtifact(ctx context.Context, owner, repo string, artifactID int) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/artifacts/%d/zip", owner, repo, artifactID), nil)
	if err != nil {
		return nil, fmt.Errorf("download workflow artifact %d: %w", artifactID, err)
	}
	defer resp.Body.Close()
	if err := checkStatus(resp, http.StatusOK); err != nil {
		return nil, fmt.Errorf("download workflow artifact %d: %w", artifactID, err)
	}
	data, err := readLimitedBytes(resp.Body, 50<<20)
	if err != nil {
		return nil, fmt.Errorf("read workflow artifact %d: %w", artifactID, err)
	}
	return data, nil
}

func readLimitedBytes(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte limit", limit)
	}
	return data, nil
}

// ListRepositoryArtifacts returns recent artifacts stored for a repository.
func (c *LiveClient) ListRepositoryArtifacts(ctx context.Context, owner, repo string, perPage int) ([]forge.RepositoryArtifact, error) {
	if perPage <= 0 {
		perPage = 100
	}
	if perPage > 100 {
		perPage = 100
	}
	var result struct {
		Artifacts []struct {
			ID          int    `json:"id"`
			Name        string `json:"name"`
			CreatedAt   string `json:"created_at"`
			Expired     bool   `json:"expired"`
			WorkflowRun struct {
				ID int `json:"id"`
			} `json:"workflow_run"`
		} `json:"artifacts"`
	}
	if err := c.getCachedJSON(ctx, fmt.Sprintf("/repos/%s/%s/actions/artifacts?per_page=%d", owner, repo, perPage), &result); err != nil {
		return nil, fmt.Errorf("list repository artifacts: %w", err)
	}
	artifacts := make([]forge.RepositoryArtifact, 0, len(result.Artifacts))
	for _, art := range result.Artifacts {
		if art.Expired {
			continue
		}
		artifacts = append(artifacts, forge.RepositoryArtifact{
			ID:            art.ID,
			Name:          art.Name,
			CreatedAt:     art.CreatedAt,
			WorkflowRunID: art.WorkflowRun.ID,
		})
	}
	return artifacts, nil
}

// maxJobLogBytes caps how much of each job's log GetWorkflowRunLogs reads.
const maxJobLogBytes = 1 << 20 // 1 MiB per job

// GetWorkflowRunLogs downloads the logs for a workflow run.
// It fetches the job list for the run and concatenates each job's log output;
// a skipped job is listed with no log.
// When the output is not complete — more jobs than the single page of up to
// 100 fetched, or a job log over maxJobLogBytes — a "[job list truncated:" or
// "[log truncated:" note is embedded in the returned text.
func (c *LiveClient) GetWorkflowRunLogs(ctx context.Context, owner, repo string, runID int) (string, error) {
	// List jobs for this run.
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?per_page=100", owner, repo, runID))
	if err != nil {
		return "", fmt.Errorf("list jobs for run %d: %w", runID, err)
	}
	var jobsResult struct {
		TotalCount int `json:"total_count"`
		Jobs       []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Steps      []struct {
				Name       string `json:"name"`
				Number     int    `json:"number"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := decodeJSON(resp, &jobsResult); err != nil {
		return "", fmt.Errorf("decode jobs: %w", err)
	}

	var buf strings.Builder
	for _, job := range jobsResult.Jobs {
		fmt.Fprintf(&buf, "=== %s (job %d) [%s/%s] ===\n", job.Name, job.ID, job.Status, job.Conclusion)
		// Print step-level summary first.
		for _, step := range job.Steps {
			marker := "✓"
			if step.Conclusion == "failure" {
				marker = "✗"
			} else if step.Conclusion == "skipped" {
				marker = "⊘"
			} else if step.Status != "completed" {
				marker = "…"
			}
			fmt.Fprintf(&buf, "  %s Step %d: %s [%s/%s]\n", marker, step.Number, step.Name, step.Status, step.Conclusion)
		}
		fmt.Fprintln(&buf)
		// A skipped job never ran, so it has no log to fetch: in the runs
		// observed, its log request answered 404 (not a documented API
		// guarantee), which would read as a fetch that failed.
		if job.Conclusion == "skipped" {
			continue
		}

		// Download logs for each job (returns plain text, 302 redirect to download URL).
		jobResp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/jobs/%d/logs", owner, repo, job.ID), nil)
		if err != nil {
			fmt.Fprintf(&buf, "%s %v]\n\n", forge.LogNoteFailedToFetchLogs, err)
			continue
		}
		if jobResp.StatusCode < 200 || jobResp.StatusCode >= 300 {
			jobResp.Body.Close()
			fmt.Fprintf(&buf, "%s HTTP %d]\n\n", forge.LogNoteLogsUnavailable, jobResp.StatusCode)
			continue
		}
		logData, readErr := io.ReadAll(io.LimitReader(jobResp.Body, maxJobLogBytes+1))
		jobResp.Body.Close()
		if readErr != nil {
			fmt.Fprintf(&buf, "%s %v]\n\n", forge.LogNoteFailedToReadLogs, readErr)
			continue
		}
		if len(logData) > maxJobLogBytes {
			fmt.Fprintf(&buf, "%s\n%s job %d exceeds %d bytes]\n", string(logData[:maxJobLogBytes]), forge.LogNoteLogTruncated, job.ID, maxJobLogBytes)
			continue
		}
		fmt.Fprintf(&buf, "%s\n", string(logData))
	}
	// The jobs listing is a single page; say so when jobs were left out so
	// callers do not mistake the snapshot for a complete one.
	if jobsResult.TotalCount > len(jobsResult.Jobs) {
		fmt.Fprintf(&buf, "%s %d of %d jobs included]\n", forge.LogNoteJobListTruncated, len(jobsResult.Jobs), jobsResult.TotalCount)
	}
	return buf.String(), nil
}

// GetWorkflowRunAnnotations returns annotations from all jobs in a workflow run.
// GitHub workflow commands (::notice::, ::warning::) produce check-run
// annotations that are accessible via the check-runs API.
func (c *LiveClient) GetWorkflowRunAnnotations(ctx context.Context, owner, repo string, runID int) ([]forge.Annotation, error) {
	// List jobs for this run.
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs", owner, repo, runID))
	if err != nil {
		return nil, fmt.Errorf("list jobs for run %d: %w", runID, err)
	}
	var jobsResult struct {
		Jobs []struct {
			ID int `json:"id"`
		} `json:"jobs"`
	}
	if err := decodeJSON(resp, &jobsResult); err != nil {
		return nil, fmt.Errorf("decode jobs: %w", err)
	}

	var annotations []forge.Annotation
	for _, job := range jobsResult.Jobs {
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/check-runs/%d/annotations", owner, repo, job.ID))
		if err != nil {
			continue // best-effort
		}
		var anns []struct {
			Level   string `json:"annotation_level"`
			Message string `json:"message"`
		}
		if err := decodeJSON(resp, &anns); err != nil {
			continue
		}
		for _, a := range anns {
			annotations = append(annotations, forge.Annotation{
				Level:   a.Level,
				Message: a.Message,
			})
		}
	}
	return annotations, nil
}

// ListOrgInstallations lists app installations for an organization.
func (c *LiveClient) ListOrgInstallations(ctx context.Context, org string) ([]forge.Installation, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/orgs/%s/installations?per_page=100", org))
	if err != nil {
		return nil, fmt.Errorf("list org installations: %w", err)
	}

	var result struct {
		Installations []struct {
			ID          int               `json:"id"`
			AppID       int               `json:"app_id"`
			AppSlug     string            `json:"app_slug"`
			Permissions map[string]string `json:"permissions"`
			App         struct {
				Owner struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"app"`
		} `json:"installations"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode installations: %w", err)
	}

	installs := make([]forge.Installation, len(result.Installations))
	for i, inst := range result.Installations {
		installs[i] = forge.Installation{
			ID:            inst.ID,
			AppID:         inst.AppID,
			AppSlug:       inst.AppSlug,
			AppOwnerLogin: inst.App.Owner.Login,
			Permissions:   inst.Permissions,
		}
	}
	return installs, nil
}

func (c *LiveClient) GetAppClientID(ctx context.Context, slug string) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/apps/%s", slug))
	if err != nil {
		return "", fmt.Errorf("get app %s: %w", slug, err)
	}
	var app struct {
		ClientID string `json:"client_id"`
	}
	if err := decodeJSON(resp, &app); err != nil {
		return "", fmt.Errorf("decode app %s: %w", slug, err)
	}
	if app.ClientID == "" {
		return "", fmt.Errorf("app %s has no client_id", slug)
	}
	return app.ClientID, nil
}

func (c *LiveClient) GetCollaboratorPermission(ctx context.Context, owner, repo, username string) (string, error) {
	perm, err := c.fetchCollaboratorPermission(ctx, owner, repo, username)
	if err != nil {
		return "", fmt.Errorf("get collaborator permission for %s: %w", username, err)
	}
	if perm.RoleName == "" {
		return "", fmt.Errorf("%w: no permission for %s", forge.ErrNotFound, username)
	}
	return perm.baseRole(), nil
}

func (c *LiveClient) GetCollaboratorPermissionDetail(ctx context.Context, owner, repo, username string) (forge.GitHubCollaboratorPermissionDetail, error) {
	perm, err := c.fetchCollaboratorPermission(ctx, owner, repo, username)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return forge.GitHubCollaboratorPermissionDetail{}, fmt.Errorf("%w: collaborator %s", forge.ErrNotFound, username)
		}
		return forge.GitHubCollaboratorPermissionDetail{}, fmt.Errorf("get collaborator permission for %s: %w", username, err)
	}
	if perm.Permission == "" {
		return forge.GitHubCollaboratorPermissionDetail{}, fmt.Errorf("decode collaborator permission for %s: missing permission field", username)
	}
	return forge.GitHubCollaboratorPermissionDetail{
		RoleName:   perm.RoleName,
		Permission: perm.Permission,
	}, nil
}

// EligibleCodeOwners returns the subset of owners that GitHub recognizes
// as eligible to approve a required code owner review in owner/repo: a
// user with write, maintain or admin access. Team owners are not verified
// yet (#10719): checking a team's access and visibility needs organization
// Members read, which the installer credential does not have, so a team
// never counts here. Email addresses cannot be verified by this check, nor can
// handles GitHub cannot resolve. An owner GitHub reports as missing is
// left out; a lookup failure is returned as an error so callers fail
// closed.
func (c *LiveClient) EligibleCodeOwners(ctx context.Context, owner, repo string, owners []string) ([]string, error) {
	eligible := make([]string, 0, len(owners))
	for _, o := range owners {
		ok, err := c.codeOwnerEligible(ctx, owner, repo, o)
		if err != nil {
			return nil, fmt.Errorf("checking code owner %s in %s/%s: %w", o, owner, repo, err)
		}
		if ok {
			eligible = append(eligible, o)
		}
	}
	return eligible, nil
}

// codeOwnerEligible reports whether GitHub can request a required code
// owner review from o and count its approval: a user with write, maintain
// or admin access to the repository. A team handle is not verified yet
// (#10719) and is never looked up.
func (c *LiveClient) codeOwnerEligible(ctx context.Context, owner, repo, codeOwner string) (bool, error) {
	handle := strings.TrimPrefix(codeOwner, "@")
	if handle == codeOwner {
		// GitHub accepts account email addresses, but this check cannot map one to a repository collaborator.
		return false, nil
	}
	if strings.Contains(handle, "/") {
		// A team handle (@org/team): not verified yet (#10719).
		return false, nil
	}
	return c.userCanApprove(ctx, owner, repo, handle)
}

// userCanApprove reports whether user has write, maintain or admin access
// to owner/repo, the least access GitHub counts toward a required review.
func (c *LiveClient) userCanApprove(ctx context.Context, owner, repo, user string) (bool, error) {
	perm, err := c.fetchCollaboratorPermission(ctx, owner, repo, user)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	switch perm.baseRole() {
	case "admin", "maintain", "write":
		return true, nil
	}
	return false, nil
}

// fetchCollaboratorPermission returns the decoded collaborator permission
// response without interpreting it.
func (c *LiveClient) fetchCollaboratorPermission(ctx context.Context, owner, repo, username string) (collaboratorPermission, error) {
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s/permission",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(username))
	resp, err := c.get(ctx, path)
	if err != nil {
		return collaboratorPermission{}, err
	}
	var perm collaboratorPermission
	if err := decodeJSON(resp, &perm); err != nil {
		return collaboratorPermission{}, fmt.Errorf("decode collaborator permission for %s: %w", username, err)
	}
	return perm, nil
}

// collaboratorPermission is the subset of GitHub's collaborator permission
// response used to resolve a base role.
type collaboratorPermission struct {
	Permission string `json:"permission"`
	RoleName   string `json:"role_name"`
	User       struct {
		Permissions *struct {
			Admin    bool `json:"admin"`
			Maintain bool `json:"maintain"`
			Push     bool `json:"push"`
			Triage   bool `json:"triage"`
			Pull     bool `json:"pull"`
		} `json:"permissions"`
	} `json:"user"`
}

// baseRole returns role_name for built-in roles. Custom role names resolve
// from GitHub's effective permission flags when present, otherwise from the
// legacy permission field, else "none". Keep in sync with has_repo_permission
// in reusable-dispatch.yml.
func (p collaboratorPermission) baseRole() string {
	role, _ := p.normalizedRole()
	return role
}

// normalizedRole returns baseRole plus whether the response authoritatively
// establishes that role. Built-in role names and custom role names that
// normalize to a real role through effective flags or the legacy permission
// are authoritative. "none" is authoritative only when GitHub explicitly
// reports role_name "none" with no conflicting legacy permission; a custom
// role whose data cannot be normalized, or a missing role_name, is not.
func (p collaboratorPermission) normalizedRole() (string, bool) {
	switch p.RoleName {
	case "admin", "maintain", "write", "triage", "read":
		return p.RoleName, true
	}
	role := p.effectiveRole()
	if role != "none" {
		return role, p.RoleName != "" && p.RoleName != "none"
	}
	return role, p.RoleName == "none" && (p.Permission == "" || p.Permission == "none")
}

// effectiveRole resolves a non-built-in role name from GitHub's effective
// permission flags when present, otherwise from the legacy permission field.
func (p collaboratorPermission) effectiveRole() string {
	if f := p.User.Permissions; f != nil {
		switch {
		case f.Admin:
			return "admin"
		case f.Maintain:
			return "maintain"
		case f.Push:
			return "write"
		case f.Triage:
			return "triage"
		case f.Pull:
			return "read"
		}
		return "none"
	}
	switch p.Permission {
	case "admin", "write", "read":
		return p.Permission
	}
	return "none"
}

func (c *LiveClient) AddCollaborator(ctx context.Context, owner, repo, username, permission string) error {
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(username))
	resp, err := c.put(ctx, path, map[string]string{"permission": permission})
	if err != nil {
		return fmt.Errorf("add collaborator %s: %w", username, err)
	}
	resp.Body.Close()
	// 201 means GitHub sent an invitation; access starts only once it is accepted.
	if resp.StatusCode == http.StatusCreated {
		return fmt.Errorf("add collaborator %s: %w, access not granted", username, ErrInvitationPending)
	}
	return nil
}

func (c *LiveClient) GetOrgMembership(ctx context.Context, org, username string) (forge.OrgMembership, error) {
	path := fmt.Sprintf("/orgs/%s/memberships/%s",
		url.PathEscape(org), url.PathEscape(username))
	resp, err := c.get(ctx, path)
	if err != nil {
		return forge.OrgMembership{}, fmt.Errorf("get org membership for %s in %s: %w", username, org, err)
	}
	var body struct {
		State string `json:"state"`
		Role  string `json:"role"`
	}
	if err := decodeJSON(resp, &body); err != nil {
		return forge.OrgMembership{}, fmt.Errorf("decode org membership for %s in %s: %w", username, org, err)
	}
	return forge.OrgMembership{State: body.State, Role: body.Role}, nil
}

// OrgSecretExists checks if an org-level secret exists.
func (c *LiveClient) OrgSecretExists(ctx context.Context, org, name string) (bool, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/orgs/%s/actions/secrets/%s", org, name), nil)
	if err != nil {
		return false, fmt.Errorf("check org secret %s: %w", name, err)
	}
	resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusForbidden:
		// 403 means the token doesn't have permission to check org secrets.
		// Return false with an error so callers can distinguish "not found"
		// from "can't tell due to permissions".
		return false, &APIError{StatusCode: http.StatusForbidden, Message: "insufficient permissions to check org secret (missing admin:org scope?)"}
	default:
		return false, &APIError{StatusCode: resp.StatusCode, Message: "unexpected status checking org secret"}
	}
}

// DeleteOrgSecret deletes an org-level secret. It is idempotent: a 404
// (secret already gone) is not treated as an error.
func (c *LiveClient) DeleteOrgSecret(ctx context.Context, org, name string) error {
	resp, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/orgs/%s/actions/secrets/%s", org, name), nil)
	if err != nil {
		return fmt.Errorf("delete org secret %s: %w", name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return &APIError{StatusCode: resp.StatusCode, Message: "unexpected status deleting org secret"}
}

// CreateOrUpdateOrgVariableAll creates or updates an org-level Actions variable
// visible to all repositories in the org (visibility all).
func (c *LiveClient) CreateOrUpdateOrgVariableAll(ctx context.Context, org, name, value string) error {
	resp, err := c.patch(ctx, fmt.Sprintf("/orgs/%s/actions/variables/%s", org, name), orgVariableBody("", value))
	if err == nil {
		resp.Body.Close()
		return nil
	}

	if !isNotFound(err) {
		return fmt.Errorf("update org variable %s: %w", name, err)
	}

	resp2, err := c.post(ctx, fmt.Sprintf("/orgs/%s/actions/variables", org), orgVariableBody(name, value))
	if err != nil {
		return fmt.Errorf("create org variable %s: %w", name, err)
	}
	resp2.Body.Close()
	return nil
}

// orgVariableBody builds a GitHub org Actions variable request body with
// visibility "all". name is included only for create (POST) requests.
func orgVariableBody(name, value string) map[string]any {
	body := map[string]any{
		"value":      value,
		"visibility": "all",
	}
	if name != "" {
		body["name"] = name
	}
	return body
}

// GetOrgVariable reads an org-level Actions variable value.
func (c *LiveClient) GetOrgVariable(ctx context.Context, org, name string) (string, bool, error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/orgs/%s/actions/variables/%s", org, name), nil)
	if err != nil {
		return "", false, fmt.Errorf("get org variable %s: %w", name, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var varResp struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&varResp); err != nil {
			return "", false, fmt.Errorf("decoding org variable %s: %w", name, err)
		}
		return varResp.Value, true, nil
	case http.StatusNotFound:
		return "", false, nil
	case http.StatusForbidden:
		return "", false, &APIError{StatusCode: http.StatusForbidden, Message: "insufficient permissions to read org variable (missing admin:org scope?)"}
	default:
		return "", false, &APIError{StatusCode: resp.StatusCode, Message: "unexpected status reading org variable"}
	}
}

// ListInstanceVariables is not supported on GitHub.
func (c *LiveClient) ListInstanceVariables(_ context.Context) ([]forge.OrgVariable, error) {
	return nil, forge.ErrNotSupported
}

// ListOrgVariables lists org-level Actions variables (paginated).
func (c *LiveClient) ListOrgVariables(ctx context.Context, org string) ([]forge.OrgVariable, error) {
	var all []forge.OrgVariable
	page := 1
	for {
		path := fmt.Sprintf("/orgs/%s/actions/variables?per_page=100&page=%d", org, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list org variables: %w", err)
		}

		var result struct {
			Variables  []forge.OrgVariable `json:"variables"`
			TotalCount int                 `json:"total_count"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("decoding org variables: %w", err)
		}
		resp.Body.Close()

		all = append(all, result.Variables...)
		if len(all) >= result.TotalCount || len(result.Variables) == 0 {
			break
		}
		page++
	}
	return all, nil
}

// isPersonalRepo confirms the owner before treating an unsupported
// organization endpoint as an empty set of inherited credentials.
func (c *LiveClient) isPersonalRepo(ctx context.Context, owner, repo string) (bool, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s", owner, repo))
	if err != nil {
		return false, err
	}
	var metadata struct {
		Owner struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"owner"`
	}
	if err := decodeJSON(resp, &metadata); err != nil {
		return false, err
	}
	return metadata.Owner.Type == "User" && strings.EqualFold(metadata.Owner.Login, owner), nil
}

// ListInheritedRepoVariables lists the organization variables available to
// a repository, honoring each variable's repository visibility (paginated).
func (c *LiveClient) ListInheritedRepoVariables(ctx context.Context, owner, repo string) ([]forge.OrgVariable, error) {
	const maxPages = 100
	var all []forge.OrgVariable
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/actions/organization-variables?per_page=100&page=%d", owner, repo, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			var apiErr *APIError
			if page == 1 && errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
				// GitHub returns 422 for personal repositories, which cannot
				// inherit organization variables. Verify ownership before
				// treating this as empty: an organization error must not hide
				// inherited credentials from the caller's safety checks.
				personal, ownerErr := c.isPersonalRepo(ctx, owner, repo)
				if ownerErr != nil {
					err = errors.Join(err, fmt.Errorf("verify repository owner: %w", ownerErr))
				} else if personal {
					return nil, nil
				}
			}
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden && !IsRateLimitError(err) {
				return nil, fmt.Errorf("list inherited repo variables page %d: %w: %w", page, forge.ErrForbidden, err)
			}
			return nil, fmt.Errorf("list inherited repo variables page %d: %w", page, err)
		}
		var body struct {
			TotalCount int                 `json:"total_count"`
			Variables  []forge.OrgVariable `json:"variables"`
		}
		if err := decodeJSON(resp, &body); err != nil {
			return nil, fmt.Errorf("decode inherited repo variables page %d: %w", page, err)
		}
		for i := range body.Variables {
			nonblank := strings.TrimSpace(body.Variables[i].Value) != ""
			body.Variables[i].NonBlank = &nonblank
		}
		all = append(all, body.Variables...)
		if len(all) >= body.TotalCount || len(body.Variables) == 0 {
			return all, nil
		}
	}
	return nil, fmt.Errorf("list inherited repo variables: pagination exceeded %d pages", maxPages)
}

// DeleteOrgVariable deletes an org-level variable. It is idempotent: a 404
// (variable already gone) is not treated as an error.
func (c *LiveClient) DeleteOrgVariable(ctx context.Context, org, name string) error {
	resp, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/orgs/%s/actions/variables/%s", org, name), nil)
	if err != nil {
		return fmt.Errorf("delete org variable %s: %w", name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return &APIError{StatusCode: resp.StatusCode, Message: "unexpected status deleting org variable"}
}

// IsProtectedBranch checks whether the given branch has protection rules
// enabled on GitHub by querying the branch protection API endpoint.
// GitHub returns 404 both when a branch exists but is not protected and
// when the branch/repo does not exist. We distinguish the two by
// inspecting the API error message: "Branch not protected" means the
// branch exists but has no protection rules.
func (c *LiveClient) IsProtectedBranch(ctx context.Context, owner, repo, branch string) (bool, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/branches/%s/protection", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(branch)))
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			if strings.EqualFold(apiErr.Message, "Branch not protected") {
				return false, nil
			}
			return false, fmt.Errorf("check branch protection: %w", err)
		}
		return false, fmt.Errorf("check branch protection: %w", err)
	}
	resp.Body.Close()
	return true, nil
}

// ListBranchRulesets returns the rulesets whose rules apply to branch. It
// reads GET /repos/{owner}/{repo}/rules/branches/{branch}, which lists the
// rules of every active ruleset that targets the branch, including
// organization and enterprise rulesets, and then reads each ruleset for
// its name, enforcement and current_user_can_bypass. Neither endpoint
// needs the Administration permission. Classic branch protection is not
// read.
func (c *LiveClient) ListBranchRulesets(ctx context.Context, owner, repo, branch string) ([]forge.BranchRuleset, error) {
	const perPage = 100
	const maxPages = 20
	type branchRule struct {
		Type              string `json:"type"`
		RulesetSourceType string `json:"ruleset_source_type"`
		RulesetSource     string `json:"ruleset_source"`
		RulesetID         int64  `json:"ruleset_id"`
		Parameters        struct {
			RequiredApprovingReviewCount int  `json:"required_approving_review_count"`
			RequireCodeOwnerReview       bool `json:"require_code_owner_review"`
			DismissStaleReviewsOnPush    bool `json:"dismiss_stale_reviews_on_push"`
			RequireLastPushApproval      bool `json:"require_last_push_approval"`
		} `json:"parameters"`
	}

	var order []int64
	byID := map[int64]*forge.BranchRuleset{}
	complete := false
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/rules/branches/%s?per_page=%d&page=%d",
			url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(branch), perPage, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list rules for branch %s: %w", branch, err)
		}
		var rules []branchRule
		if err := decodeJSON(resp, &rules); err != nil {
			return nil, fmt.Errorf("decode rules for branch %s: %w", branch, err)
		}
		for _, r := range rules {
			rs, ok := byID[r.RulesetID]
			if !ok {
				rs = &forge.BranchRuleset{ID: r.RulesetID, SourceType: r.RulesetSourceType, Source: r.RulesetSource}
				byID[r.RulesetID] = rs
				order = append(order, r.RulesetID)
			}
			if r.Type != "pull_request" {
				continue
			}
			if rs.PullRequest == nil {
				rs.PullRequest = &forge.PullRequestRule{}
			}
			pr := rs.PullRequest
			pr.RequiredApprovingReviewCount = max(pr.RequiredApprovingReviewCount, r.Parameters.RequiredApprovingReviewCount)
			pr.RequireCodeOwnerReview = pr.RequireCodeOwnerReview || r.Parameters.RequireCodeOwnerReview
			pr.DismissStaleReviewsOnPush = pr.DismissStaleReviewsOnPush || r.Parameters.DismissStaleReviewsOnPush
			pr.RequireLastPushApproval = pr.RequireLastPushApproval || r.Parameters.RequireLastPushApproval
		}
		if len(rules) < perPage {
			complete = true
			break
		}
	}
	if !complete {
		return nil, fmt.Errorf("list rules for branch %s: pagination exceeded %d pages", branch, maxPages)
	}

	out := make([]forge.BranchRuleset, 0, len(order))
	for _, id := range order {
		rs := byID[id]
		resp, err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/rulesets/%d", url.PathEscape(owner), url.PathEscape(repo), id))
		if err != nil {
			return nil, fmt.Errorf("read ruleset %d: %w", id, err)
		}
		var detail struct {
			Name                 string `json:"name"`
			Enforcement          string `json:"enforcement"`
			CurrentUserCanBypass string `json:"current_user_can_bypass"`
		}
		if err := decodeJSON(resp, &detail); err != nil {
			return nil, fmt.Errorf("decode ruleset %d: %w", id, err)
		}
		rs.Name = detail.Name
		rs.Enforcement = detail.Enforcement
		rs.CurrentUserCanBypass = detail.CurrentUserCanBypass
		out = append(out, *rs)
	}
	return out, nil
}

// GetProtectedBranch is not supported on GitHub. GitHub Actions does not
// gate workflow dispatch on protected-branch merge/push access the way
// GitLab gates CreatePipeline.
func (c *LiveClient) GetProtectedBranch(_ context.Context, _, _, _ string) (*forge.ProtectedBranchRule, error) {
	return nil, forge.ErrNotSupported
}

// GrantProtectedBranchMergeUser is not supported on GitHub.
func (c *LiveClient) GrantProtectedBranchMergeUser(_ context.Context, _, _, _ string, _ int) error {
	return forge.ErrNotSupported
}

// RevokeProtectedBranchMergeUserEntry is not supported on GitHub.
func (c *LiveClient) RevokeProtectedBranchMergeUserEntry(_ context.Context, _, _, _ string, _, _ int) error {
	return forge.ErrNotSupported
}

// CreatePipeline is not supported on GitHub.
func (c *LiveClient) CreatePipeline(_ context.Context, _, _, _ string, _ map[string]string) (*forge.Pipeline, error) {
	return nil, forge.ErrNotSupported
}

// CreatePipelineWithInputs is not supported on GitHub. GitHub Actions has
// no equivalent to GitLab CI/CD Inputs for API-triggered workflow runs.
func (c *LiveClient) CreatePipelineWithInputs(_ context.Context, _, _, _ string, _ map[string]forge.PipelineInputValue) (*forge.Pipeline, error) {
	return nil, forge.ErrNotSupported
}

// GetPipelineSchedule is not supported on GitHub.
func (c *LiveClient) GetPipelineSchedule(_ context.Context, _, _ string, _ int64) (*forge.PipelineSchedule, error) {
	return nil, forge.ErrNotSupported
}

// CreatePipelineSchedule is not supported on GitHub.
func (c *LiveClient) CreatePipelineSchedule(_ context.Context, owner, repo, ref, description, cron string, _ map[string]string) (int64, error) {
	return 0, forge.ErrNotSupported
}

// CreatePipelineScheduleWithActive is not supported on GitHub.
func (c *LiveClient) CreatePipelineScheduleWithActive(_ context.Context, owner, repo, ref, description, cron string, _ map[string]string, _ bool) (int64, error) {
	return 0, forge.ErrNotSupported
}

// DeletePipelineSchedule is not supported on GitHub.
func (c *LiveClient) DeletePipelineSchedule(_ context.Context, owner, repo string, scheduleID int64) error {
	return forge.ErrNotSupported
}

// ListPipelineSchedules is not supported on GitHub.
func (c *LiveClient) ListPipelineSchedules(_ context.Context, owner, repo string) ([]forge.PipelineSchedule, error) {
	return nil, forge.ErrNotSupported
}

// UpdatePipelineSchedule is not supported on GitHub.
func (c *LiveClient) UpdatePipelineSchedule(_ context.Context, _, _ string, _ int64, _ bool) error {
	return forge.ErrNotSupported
}

// UpdateCIVariable is not supported on GitHub.
func (c *LiveClient) UpdateCIVariable(_ context.Context, _, _, _, _ string, _ bool) error {
	return forge.ErrNotSupported
}

// CreateProtectedCIVariable is not supported on GitHub.
func (c *LiveClient) CreateProtectedCIVariable(_ context.Context, _, _, _, _ string) error {
	return forge.ErrNotSupported
}

// CreatePipelineTriggerToken is not supported on GitHub.
func (c *LiveClient) CreatePipelineTriggerToken(_ context.Context, _, _, _ string) (*forge.PipelineTriggerToken, error) {
	return nil, forge.ErrNotSupported
}

// ListPipelineTriggerTokens is not supported on GitHub.
func (c *LiveClient) ListPipelineTriggerTokens(_ context.Context, _, _ string) ([]forge.PipelineTriggerToken, error) {
	return nil, forge.ErrNotSupported
}

// RevokePipelineTriggerToken is not supported on GitHub.
func (c *LiveClient) RevokePipelineTriggerToken(_ context.Context, _, _ string, _ int64) error {
	return forge.ErrNotSupported
}

// GetProjectMemberAccessLevel is not supported on GitHub.
func (c *LiveClient) GetProjectMemberAccessLevel(_ context.Context, _, _ string, _ int64) (int, error) {
	return 0, forge.ErrNotSupported
}

// CreateProjectHook is not supported on GitHub.
func (c *LiveClient) CreateProjectHook(_ context.Context, _, _ string, _ forge.ProjectHook) (*forge.ProjectHook, error) {
	return nil, forge.ErrNotSupported
}

// ListProjectHooks is not supported on GitHub.
func (c *LiveClient) ListProjectHooks(_ context.Context, _, _ string) ([]forge.ProjectHook, error) {
	return nil, forge.ErrNotSupported
}

// UpdateProjectHook is not supported on GitHub.
func (c *LiveClient) UpdateProjectHook(_ context.Context, _, _ string, _ int64, _ forge.ProjectHook) (*forge.ProjectHook, error) {
	return nil, forge.ErrNotSupported
}

// DeleteProjectHook is not supported on GitHub.
func (c *LiveClient) DeleteProjectHook(_ context.Context, _, _ string, _ int64) error {
	return forge.ErrNotSupported
}

// ListProtectedBranches is not supported on GitHub.
func (c *LiveClient) ListProtectedBranches(_ context.Context, _, _ string) ([]forge.ProtectedBranchRule, error) {
	return nil, forge.ErrNotSupported
}

// ListProtectedTags is not supported on GitHub.
func (c *LiveClient) ListProtectedTags(_ context.Context, _, _ string) ([]string, error) {
	return nil, forge.ErrNotSupported
}

// GetPipelineVariablesMinimumOverrideRole is not supported on GitHub.
func (c *LiveClient) GetPipelineVariablesMinimumOverrideRole(_ context.Context, _, _ string) (string, error) {
	return "", forge.ErrNotSupported
}

// SetPipelineVariablesMinimumOverrideRole is not supported on GitHub.
func (c *LiveClient) SetPipelineVariablesMinimumOverrideRole(_ context.Context, _, _, _ string) error {
	return forge.ErrNotSupported
}

// GetJobTokenRepositoryPushAllowed is not supported on GitHub.
func (c *LiveClient) GetJobTokenRepositoryPushAllowed(_ context.Context, _, _ string) (bool, error) {
	return false, forge.ErrNotSupported
}

// GetPushRuleBranchNameRegex is not supported on GitHub.
func (c *LiveClient) GetPushRuleBranchNameRegex(_ context.Context, _, _ string) (string, error) {
	return "", forge.ErrNotSupported
}

// ForceCommitFileToBranch is not supported on GitHub.
func (c *LiveClient) ForceCommitFileToBranch(_ context.Context, _, _, _, _, _ string, _ []byte) error {
	return forge.ErrNotSupported
}

// DeleteProjectServiceAccount is not supported on GitHub.
func (c *LiveClient) DeleteProjectServiceAccount(_ context.Context, _, _ string, _ int) error {
	return forge.ErrNotSupported
}

// isNotFound checks whether an error is a 404 API error.
func isNotFound(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound
	}
	return errors.Is(err, forge.ErrNotFound)
}
