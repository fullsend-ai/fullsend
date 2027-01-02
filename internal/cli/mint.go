package cli

import (
	"bufio"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch/cf"
	"github.com/fullsend-ai/fullsend/internal/dispatch/gcf"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/mintcore"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// mintGCFClientFactory creates GCF clients for mint operations. Overridden in tests.
var mintGCFClientFactory = func(projectID string) gcf.GCFClient {
	return gcf.NewLiveGCFClient(projectID)
}

// mintCFWranglerFactory creates Wrangler runners for CF mint deploy. Overridden in tests.
var mintCFWranglerFactory = func(accountID string) cf.WranglerRunner {
	return cf.NewLiveWranglerRunner(accountID)
}

// mintCFAPIFn creates the Cloudflare API client used by CF mint deploy
// for custom domains and DNS. Override in tests to return a fake client.
var mintCFAPIFn = func() cf.CloudflareAPIClient {
	return cf.NewLiveCloudflareAPIClient()
}

// mintWAFAPIFn creates the Rulesets client for --waf/--no-waf. It
// always runs the cf CLI, whichever credential cf uses. Override in tests
// to return a fake Rulesets client instead of running cf.
var mintWAFAPIFn = func() cf.WAFRulesetsAPI {
	return cf.NewWAFClient()
}

// mintCFWAFAuthCheckFn verifies WAF credentials before a deploy.
// Override in tests to avoid depending on CLOUDFLARE_API_TOKEN.
var mintCFWAFAuthCheckFn = cf.CheckWAFAuth

// defaultMintRoles returns the default roles for mint enrollment.
// The "fix" role is an alias for "coder" (same app, same PEM) and is
// not a separate enrollment target.
func defaultMintRoles() []string {
	return config.DefaultAgentRoles()
}

// roleAlias maps role aliases to their canonical names.
// The code and fix roles both reuse the coder app — same PEM, same app ID.
var roleAlias = map[string]string{
	"code": "coder",
	"fix":  "coder",
}

// resolveRole returns the canonical role name, resolving aliases.
func resolveRole(role string) string {
	if canonical, ok := roleAlias[role]; ok {
		return canonical
	}
	return role
}

// parseRolesFlag parses a comma-separated --roles value into a
// deduplicated, alias-resolved, validated slice of canonical role names.
// Returns an error if the input is empty or contains invalid role names.
func parseRolesFlag(rolesStr string) ([]string, error) {
	if strings.TrimSpace(rolesStr) == "" {
		return nil, fmt.Errorf("--roles value must not be empty")
	}

	seen := make(map[string]bool)
	var roles []string
	for _, raw := range strings.Split(rolesStr, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		canonical := resolveRole(name)
		if err := mintcore.ValidateRoleName(canonical); err != nil {
			return nil, fmt.Errorf("invalid role %q in --roles: %w", name, err)
		}
		if !seen[canonical] {
			seen[canonical] = true
			roles = append(roles, canonical)
		}
	}
	if len(roles) == 0 {
		return nil, fmt.Errorf("--roles value must contain at least one valid role name")
	}
	sort.Strings(roles)
	return roles, nil
}

// parseMintAppIDFlags parses repeatable --app-id role=id values. Role aliases
// are resolved so explicit IDs use the same canonical keys as PEM files.
func parseMintAppIDFlags(values []string) (map[string]int, error) {
	appIDs := make(map[string]int, len(values))
	for _, value := range values {
		role, rawID, ok := strings.Cut(value, "=")
		role = strings.TrimSpace(role)
		rawID = strings.TrimSpace(rawID)
		if !ok || role == "" || rawID == "" {
			return nil, fmt.Errorf("invalid --app-id %q: expected role=id", value)
		}

		role = resolveRole(role)
		if err := mintcore.ValidateRoleName(role); err != nil {
			return nil, fmt.Errorf("invalid role in --app-id %q: %w", value, err)
		}
		if _, exists := appIDs[role]; exists {
			return nil, fmt.Errorf("duplicate --app-id for role %q", role)
		}
		appID, err := strconv.Atoi(rawID)
		if err != nil || appID <= 0 {
			return nil, fmt.Errorf("invalid app ID %q for role %q: expected a positive integer", rawID, role)
		}
		appIDs[role] = appID
	}
	return appIDs, nil
}

// validateMintAppIDsForRoles requires each supplied ID to belong to a role
// being bootstrapped. Roles without supplied IDs use the existing slug lookup.
func validateMintAppIDsForRoles(appIDs map[string]int, roles []string) error {
	if len(appIDs) == 0 {
		return nil
	}
	if len(roles) == 0 {
		roles = defaultMintRoles()
	}

	roleSet := make(map[string]struct{}, len(roles))
	for _, role := range roles {
		roleSet[resolveRole(role)] = struct{}{}
	}
	appIDRoles := make([]string, 0, len(appIDs))
	for role := range appIDs {
		appIDRoles = append(appIDRoles, role)
	}
	sort.Strings(appIDRoles)
	for _, role := range appIDRoles {
		appID := appIDs[role]
		if appID <= 0 {
			return fmt.Errorf("app ID for role %q must be a positive integer", role)
		}
		if _, ok := roleSet[role]; !ok {
			return fmt.Errorf("--app-id role %q is not included in the PEM bootstrap roles", role)
		}
	}
	return nil
}

// rolesFromAppIDs returns unique role names from role-only ROLE_APP_IDS keys.
func rolesFromAppIDs(roleAppIDs map[string]string) []string {
	roleOnly := mintcore.RoleOnlyAppIDs(roleAppIDs)
	roles := make([]string, 0, len(roleOnly))
	for role := range roleOnly {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	return roles
}

// hasEnrolledRepoInOrg reports whether repos contains an owner/repo entry
// whose owner matches org (case-insensitive).
func hasEnrolledRepoInOrg(repos []string, org string) bool {
	prefix := strings.ToLower(org) + "/"
	for _, r := range repos {
		if strings.HasPrefix(strings.ToLower(r), prefix) {
			return true
		}
	}
	return false
}

// isPublicMintRepos reports whether a PER_REPO_WIF_REPOS value indicates
// public mint mode (ADR-0078: PER_REPO_WIF_REPOS=* means any repo can call the mint).
func isPublicMintRepos(perRepoWIFRepos string) bool {
	for _, entry := range mintcore.SplitCSV(perRepoWIFRepos) {
		if entry == "*" {
			return true
		}
	}
	return false
}

// mintValidationMessage returns the success message after validating an existing mint.
func mintValidationMessage(trafficEnv map[string]string, envErr error) string {
	if envErr == nil && isPublicMintRepos(trafficEnv["PER_REPO_WIF_REPOS"]) {
		return "Mint validated (public mode — org registration not required)"
	}
	return "Mint validated and org registered"
}

// pemSecretRoles maps enrolled roles to Secret Manager PEM keys, deduplicating
// aliases (e.g., fix and coder both map to coder).
func pemSecretRoles(roles []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, role := range roles {
		secretRole := resolveRole(role)
		if !seen[secretRole] {
			seen[secretRole] = true
			result = append(result, secretRole)
		}
	}
	sort.Strings(result)
	return result
}

// githubAPIBaseURL is the base URL for the GitHub API.
// Overridden in tests to use httptest servers.
var githubAPIBaseURL = "https://api.github.com"

var githubHTTPClient = &http.Client{Timeout: 30 * time.Second}

// lookupTokenFn resolves a GitHub token for app-ID lookups using the
// standard resolution chain (GH_TOKEN → GITHUB_TOKEN → gh auth token).
// Defaults to resolveToken; overridden in tests.
var lookupTokenFn = resolveToken

// App ID lookups are retried on recognized GitHub rate-limit responses: at
// most appIDLookupMaxAttempts requests, waiting Retry-After, the primary
// quota reset, or a doubling backoff from appIDLookupBackoffBase between
// them. A wait that would push the total time spent waiting past
// appIDLookupWaitBudget, or past the context deadline, is not taken.
const (
	appIDLookupMaxAttempts = 4
	appIDLookupWaitBudget  = 2 * time.Minute
	appIDLookupBackoffBase = 2 * time.Second
)

var (
	// appIDLookupNowFn returns the current time for the retry logic.
	// Overridden in tests.
	appIDLookupNowFn = time.Now
	// appIDLookupSleepFn waits d or until ctx is done between retry
	// attempts. Overridden in tests to record waits without sleeping.
	appIDLookupSleepFn = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// appIDRateLimit carries the rate-limit signals GitHub sent with a 429 or a
// rate-limit 403 from GET /apps/{slug}.
type appIDRateLimit struct {
	// retryAfter is the Retry-After header, or 0 when absent or invalid.
	retryAfter time.Duration
	// exhausted reports X-RateLimit-Remaining: 0.
	exhausted bool
	// resetAt is X-RateLimit-Reset, or the zero time when absent.
	resetAt time.Time
}

// classifyAppIDRateLimit returns the rate-limit signals of resp, whose body
// is body, or nil when resp is not a rate-limit response. A 429 always is; a
// 403 is only when it carries Retry-After, an exhausted
// X-RateLimit-Remaining, or a "rate limit" message — any other 403 is a
// permanent error.
func classifyAppIDRateLimit(resp *http.Response, body []byte) *appIDRateLimit {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	rl := &appIDRateLimit{
		exhausted: strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0",
	}
	if secs, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Retry-After")), 10, 64); err == nil && secs > 0 {
		rl.retryAfter = time.Duration(secs) * time.Second
	}
	if secs, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")), 10, 64); err == nil && secs > 0 {
		rl.resetAt = time.Unix(secs, 0)
	}
	if resp.StatusCode == http.StatusForbidden &&
		resp.Header.Get("Retry-After") == "" && !rl.exhausted &&
		!strings.Contains(strings.ToLower(string(body)), "rate limit") {
		return nil
	}
	return rl
}

// wait is how long to wait before the next attempt. Retry-After wins;
// otherwise an exhausted primary quota waits for its reset; otherwise the
// wait doubles from appIDLookupBackoffBase.
func (rl *appIDRateLimit) wait(now time.Time, attempt int) time.Duration {
	switch {
	case rl.retryAfter > 0:
		return rl.retryAfter
	case rl.exhausted && !rl.resetAt.IsZero():
		// The extra second covers clock skew against GitHub's reset time.
		return max(rl.resetAt.Sub(now), 0) + time.Second
	default:
		return appIDLookupBackoffBase << (attempt - 1)
	}
}

// appIDLookupStatusError is a GET /apps/{slug} failure that is neither a
// 404 nor a recognized rate limit. diagnostics holds only safe context (see
// appIDLookupDiagnostics).
type appIDLookupStatusError struct {
	slug          string
	status        int
	authenticated bool
	diagnostics   string
}

func (e *appIDLookupStatusError) Error() string {
	return fmt.Sprintf("GitHub API returned %d for app %s (%s)", e.status, e.slug, e.diagnostics)
}

// appIDLookupDiagHeaders are the response headers worth reporting when an
// app ID lookup fails: they tell a rate limit from an authorization denial
// and identify the request to GitHub support.
var appIDLookupDiagHeaders = []string{
	"X-RateLimit-Limit",
	"X-RateLimit-Remaining",
	"X-RateLimit-Used",
	"X-RateLimit-Reset",
	"X-RateLimit-Resource",
	"Retry-After",
	"X-GitHub-Request-Id",
}

// appIDLookupDiagnostics describes a failed GET /apps/{slug} response:
// whether the request was authenticated, GitHub's error message, and the
// rate-limit and request-ID headers that are present. The token never
// appears: the message and header values are bounded, stripped of control
// characters, and have the token and any recognizable credential redacted.
func appIDLookupDiagnostics(resp *http.Response, body []byte, token string) string {
	parts := []string{"unauthenticated request"}
	if token != "" {
		parts[0] = "authenticated request"
	}
	var payload struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Message) != "" {
		parts = append(parts, fmt.Sprintf("message %q", appIDLookupSafeText(payload.Message, token, 200)))
	} else {
		parts = append(parts, "no error message")
	}
	for _, h := range appIDLookupDiagHeaders {
		if v := strings.TrimSpace(resp.Header.Get(h)); v != "" {
			parts = append(parts, h+"="+appIDLookupSafeText(v, token, 64))
		}
	}
	return strings.Join(parts, "; ")
}

// appIDLookupSafeText makes untrusted response text safe to log: the token
// and recognizable credentials are redacted, non-printable characters become
// spaces, and the result is cut to maxRunes runes.
func appIDLookupSafeText(s, token string, maxRunes int) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	if res := security.NewSecretRedactor().Scan(s); res.Sanitized != "" {
		s = res.Sanitized
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s)
	if r := []rune(s); len(r) > maxRunes {
		s = string(r[:maxRunes]) + "..."
	}
	return s
}

// lookupAppID fetches the numeric app ID for a public GitHub App by slug.
// When a GitHub token is available (via GH_TOKEN, GITHUB_TOKEN, or
// gh auth token), the request is authenticated (5,000 requests/hour).
// Otherwise it falls back to an unauthenticated request (60 requests/hour,
// shared by source IP). Recognized rate-limit responses are retried within
// a bounded budget (see appIDLookupMaxAttempts). An authenticated request
// refused with a 403 that is not a rate limit is retried once without the
// token, since the endpoint is public. Other errors fail at once.
func lookupAppID(ctx context.Context, slug string) (_ int, err error) {
	// Authenticate if a token is available, lifting the rate limit from
	// 60/hour (unauthenticated, shared by IP) to 5,000/hour.
	// Uses the standard token resolution chain: GH_TOKEN, GITHUB_TOKEN,
	// then gh auth token. The /apps/{slug} endpoint is public, so a
	// resolution error is not fatal — proceed unauthenticated.
	token, _ := lookupTokenFn()

	// authErr is the refused authenticated request when the lookup fell
	// back to an unauthenticated one; a later failure reports both.
	var authErr error
	defer func() {
		if err != nil && authErr != nil {
			err = fmt.Errorf("%w; retried without a token after the authenticated request failed: %w", err, authErr)
		}
	}()

	var waited time.Duration
	for attempt := 1; ; attempt++ {
		appID, rl, err := lookupAppIDOnce(ctx, slug, token)
		if rl == nil {
			var statusErr *appIDLookupStatusError
			if errors.As(err, &statusErr) && statusErr.authenticated &&
				statusErr.status == http.StatusForbidden && attempt < appIDLookupMaxAttempts {
				// A token can be refused on this public endpoint (for
				// example by token or organization policy). Retry once
				// without it; token is then empty, so this happens once.
				fmt.Fprintf(os.Stderr, "%v; retrying once without a token\n", err)
				authErr = err
				token = ""
				continue
			}
			return appID, err
		}
		if attempt >= appIDLookupMaxAttempts {
			return 0, fmt.Errorf("%w (gave up after %d attempts)", err, attempt)
		}
		now := appIDLookupNowFn()
		wait := rl.wait(now, attempt)
		if waited+wait > appIDLookupWaitBudget {
			return 0, fmt.Errorf("%w (GitHub asked to wait %s, which exceeds the %s retry budget)",
				err, wait.Round(time.Second), appIDLookupWaitBudget)
		}
		if deadline, ok := ctx.Deadline(); ok && wait >= deadline.Sub(now) {
			return 0, fmt.Errorf("%w (GitHub asked to wait %s, which exceeds the context deadline)",
				err, wait.Round(time.Second))
		}
		fmt.Fprintf(os.Stderr, "GitHub API rate limit hit looking up app %s (attempt %d/%d); retrying in %s\n",
			slug, attempt, appIDLookupMaxAttempts, wait)
		if sleepErr := appIDLookupSleepFn(ctx, wait); sleepErr != nil {
			return 0, fmt.Errorf("%w (interrupted while waiting to retry: %w)", err, sleepErr)
		}
		waited += wait
	}
}

// lookupAppIDOnce makes a single GET /apps/{slug} request. A non-nil
// appIDRateLimit means the request failed with a recognized rate limit and
// may be retried; err then describes the failure.
func lookupAppIDOnce(ctx context.Context, slug, token string) (int, *appIDRateLimit, error) {
	url := githubAPIBaseURL + "/apps/" + url.PathEscape(slug)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("creating request for app %s: %w", slug, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("looking up app %s: %w", slug, err)
	}
	defer func() {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusNotFound {
		return 0, nil, fmt.Errorf("GitHub App %q not found — ensure the app exists and is publicly visible", slug)
	}
	var body []byte
	if resp.StatusCode != http.StatusOK {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
	}
	if rl := classifyAppIDRateLimit(resp, body); rl != nil {
		if token != "" {
			return 0, rl, fmt.Errorf("GitHub API rate limit exceeded for app %s — try again later", slug)
		}
		return 0, rl, fmt.Errorf("GitHub API rate limit exceeded for app %s — unauthenticated requests are limited to 60/hour; set GH_TOKEN or GITHUB_TOKEN, or run 'gh auth login', and try again", slug)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, nil, &appIDLookupStatusError{
			slug:          slug,
			status:        resp.StatusCode,
			authenticated: token != "",
			diagnostics:   appIDLookupDiagnostics(resp, body, token),
		}
	}

	var app struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&app); err != nil {
		return 0, nil, fmt.Errorf("decoding app %s response: %w", slug, err)
	}
	if app.ID == 0 {
		return 0, nil, fmt.Errorf("GitHub App %s has no numeric ID", slug)
	}
	return app.ID, nil, nil
}

// verifyPEMMatchesApp confirms a PEM private key belongs to the given GitHub
// App by generating a JWT and calling GET /app with it. Returns nil on success.
func verifyPEMMatchesApp(ctx context.Context, pemData []byte, appID int, slug string) error {
	return verifyPEMMatchesAppIdentity(ctx, pemData, appID, slug, false)
}

// verifyPEMMatchesAppWithExpectedSlug verifies the PEM's GitHub App identity.
// Directly supplied IDs also require the response slug to match the role's
// expected slug because they bypass the preceding GET /apps/{slug} lookup.
func verifyPEMMatchesAppWithExpectedSlug(ctx context.Context, pemData []byte, appID int, slug string) error {
	return verifyPEMMatchesAppIdentity(ctx, pemData, appID, slug, true)
}

func verifyPEMMatchesAppIdentity(ctx context.Context, pemData []byte, appID int, slug string, checkSlug bool) error {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return fmt.Errorf("failed to decode PEM block")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		pkcs8Key, pkcs8Err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if pkcs8Err != nil {
			return fmt.Errorf("parsing private key: %w", pkcs8Err)
		}
		var ok bool
		key, ok = pkcs8Key.(*rsa.PrivateKey)
		if !ok {
			return fmt.Errorf("key is not RSA")
		}
	}

	now := time.Now()
	headerJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimsJSON, _ := json.Marshal(map[string]interface{}{
		"iss": strconv.Itoa(appID),
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)
	hashed := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashed[:])
	if err != nil {
		return fmt.Errorf("signing JWT: %w", err)
	}
	jwt := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	url := githubAPIBaseURL + "/app"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("creating verify request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("verifying PEM against GitHub: %w", err)
	}
	defer func() {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("PEM does not match GitHub App %q (app ID %d) — the key may belong to a different app or have been revoked", slug, appID)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d verifying PEM for app %s", resp.StatusCode, slug)
	}

	var respApp struct {
		ID   int    `json:"id"`
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&respApp); err != nil {
		return fmt.Errorf("decoding verify response for app %s: %w", slug, err)
	}
	if respApp.ID != appID {
		return fmt.Errorf("PEM authenticated as app %d but expected app %d (%s)", respApp.ID, appID, slug)
	}
	if checkSlug && respApp.Slug != slug {
		return fmt.Errorf("PEM authenticated as app %q (ID %d) but expected app %q", respApp.Slug, respApp.ID, slug)
	}
	return nil
}

// listPEMFiles returns the basenames of .pem files in dir, for diagnostics.
func listPEMFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".pem") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// validatePEMDir checks that pemDir exists, is a directory, and contains valid
// RSA PEM files for all default mint roles. Returns the validated PEM data keyed
// by role. This is the offline-only portion of PEM validation — no network calls.
func validatePEMDir(pemDir string, roles []string) (map[string][]byte, error) {
	info, err := os.Stat(pemDir)
	if err != nil {
		return nil, fmt.Errorf("--pem-dir %q: %w", pemDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("--pem-dir %q is not a directory", pemDir)
	}

	if len(roles) == 0 {
		roles = defaultMintRoles()
	}

	for _, role := range roles {
		pemPath := filepath.Join(pemDir, role+".pem")
		if _, err := os.Stat(pemPath); err != nil {
			found := listPEMFiles(pemDir)
			expected := make([]string, len(roles))
			for i, r := range roles {
				expected[i] = r + ".pem"
			}
			return nil, fmt.Errorf("missing PEM file for role %q: %s\n  expected files: %s\n  found in dir:   %s",
				role, pemPath, strings.Join(expected, ", "), strings.Join(found, ", "))
		}
	}

	pemsByRole := make(map[string][]byte, len(roles))
	for _, role := range roles {
		pemPath := filepath.Join(pemDir, role+".pem")
		pemData, err := os.ReadFile(pemPath)
		if err != nil {
			return nil, fmt.Errorf("reading PEM for role %q: %w", role, err)
		}
		if err := appsetup.ValidateRSAPEM(pemData); err != nil {
			return nil, fmt.Errorf("invalid PEM for role %q (%s): %w", role, pemPath, err)
		}
		pemsByRole[role] = pemData
	}
	return pemsByRole, nil
}

// mintPEMOptions groups the inputs for PEM bootstrap across platform runners.
type mintPEMOptions struct {
	Dir    string
	AppSet string
	Roles  []string
	AppIDs map[string]int
}

// loadAppSetPEMs reads PEM files and resolves their app IDs, returning maps
// ready for platform configuration. Explicit IDs skip slug discovery but are
// still verified against each PEM using the GitHub App API.
func loadAppSetPEMs(ctx context.Context, options mintPEMOptions) (map[string][]byte, map[string]string, error) {
	if err := appsetup.ValidateAppSet(options.AppSet); err != nil {
		return nil, nil, fmt.Errorf("invalid app set: %w", err)
	}
	if err := validateMintAppIDsForRoles(options.AppIDs, options.Roles); err != nil {
		return nil, nil, err
	}

	pemsByRole, err := validatePEMDir(options.Dir, options.Roles)
	if err != nil {
		return nil, nil, err
	}

	agentPEMs := make(map[string][]byte, len(pemsByRole))
	agentAppIDs := make(map[string]string, len(pemsByRole))

	for role, pemData := range pemsByRole {
		slug := appsetup.AppSlug(options.AppSet, role)
		appID, ok := options.AppIDs[role]
		if !ok {
			appID, err = lookupAppID(ctx, slug)
			if err != nil {
				return nil, nil, fmt.Errorf("looking up app ID for %s: %w", slug, err)
			}
		}

		var verifyErr error
		if ok {
			verifyErr = verifyPEMMatchesAppWithExpectedSlug(ctx, pemData, appID, slug)
		} else {
			verifyErr = verifyPEMMatchesApp(ctx, pemData, appID, slug)
		}
		if verifyErr != nil {
			return nil, nil, fmt.Errorf("verifying PEM for role %q: %w", role, verifyErr)
		}

		agentPEMs[role] = pemData
		agentAppIDs[role] = strconv.Itoa(appID)
	}

	return agentPEMs, agentAppIDs, nil
}

func newMintCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mint",
		Short: "Manage token mint infrastructure and mint tokens",
		Long: `Manage the token mint that produces GitHub App installation tokens,
and mint short-lived tokens via OIDC.

The mint can be deployed on GCP (Cloud Function) or Cloudflare (Worker).
Use 'fullsend mint deploy --platform' to select the target platform.

Infrastructure subcommands (deploy, delete, enroll, unenroll, status, add-role, remove-role) require
platform-specific access. The 'token' subcommand requires only GitHub Actions OIDC.`,
	}
	cmd.AddCommand(newMintDeployCmd())
	cmd.AddCommand(newMintDeleteCmd())
	cmd.AddCommand(newMintEnrollCmd())
	cmd.AddCommand(newMintUnenrollCmd())
	cmd.AddCommand(newMintStatusCmd())
	cmd.AddCommand(newMintAddRoleCmd())
	cmd.AddCommand(newMintRemoveRoleCmd())
	cmd.AddCommand(newMintTokenCmd())
	cmd.AddCommand(newMintWorkflowHostCmd())
	return cmd
}

func newMintDeployCmd() *cobra.Command {
	var platform string
	var project string
	var region string
	var sourceDir string
	var skipDeploy bool
	var dryRun bool
	var pemDir string
	var appSet string
	var rolesFlag string
	var appIDFlags []string
	var public bool

	// Status auth flags (shared between platforms).
	var statusAuth string
	var statusGitHubGroup string

	// Cloudflare-specific flags.
	var workerName string
	var preview string
	var perRepoWIFRepos string
	var workflowHostRepos string
	var allowedWorkflowFiles string
	var customDomain string
	var replaceConflictingDNS bool
	var waf bool
	var noWAF bool

	// Tracing flags.
	var otlpTracesEndpoint string
	var otlpEndpoint string
	var otlpHeadersFile string
	var otlpNoHeaders bool

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy or update the token mint",
		Long: `Deploys the token mint on GCP (Cloud Function) or Cloudflare (Worker).

Use --platform to select the target (default: gcp).

GCP mode (--platform=gcp):
  Deploys the fullsend-mint Cloud Function and supporting GCP infrastructure
  (service account, WIF pool/provider). Does NOT enroll any repository —
  use 'fullsend mint enroll <owner/repo>' after deployment (tight mode only).

  Required flags: --project
  Optional: --region, --source-dir, --skip-deploy, --pem-dir, --app-set,
            --roles, --app-id, --public

  Required GCP APIs (gcloud services enable):
    - iam.googleapis.com
    - cloudresourcemanager.googleapis.com
    - cloudfunctions.googleapis.com
    - run.googleapis.com
    - secretmanager.googleapis.com
    - iamcredentials.googleapis.com            (runtime: used by deployed function, not CLI)

  Required IAM roles on the target project:
    - roles/iam.serviceAccountAdmin
    - roles/iam.workloadIdentityPoolAdmin
    - roles/cloudfunctions.developer
    - roles/run.admin
  When using --pem-dir, additionally requires:
    - roles/secretmanager.admin
    - roles/resourcemanager.projectIamAdmin

Cloudflare mode (--platform=cloudflare):
  Deploys the fullsend-mint Cloudflare Worker. The Worker runs the mintcore
  WASM module with a thin TypeScript adapter for I/O. The WASM binary and
  wasm_exec.js are auto-built at deploy time if not already present
  (requires Go toolchain + wrangler).

  Required flags: none (Worker name defaults to "fullsend-mint")
  Optional: --worker-name, --preview=<alias>, --source-dir, --pem-dir,
            --app-set, --roles, --app-id, --per-repo-wif-repos,
            --workflow-host-repos, --public, --custom-domain,
            --waf, --no-waf

  Authentication (one of):
    - CLOUDFLARE_API_TOKEN env var (+ CLOUDFLARE_ACCOUNT_ID)
    - Wrangler OAuth session ('wrangler login', then 'wrangler whoami')
  When CLOUDFLARE_API_TOKEN is unset, the CLI falls back to the Wrangler
  login session. If CLOUDFLARE_ACCOUNT_ID is also unset, the CLI discovers
  the account from 'wrangler whoami'.

  Mint configuration flags (set Worker env vars during deploy):
    --per-repo-wif-repos=a/b,c/d   Set PER_REPO_WIF_REPOS
    --workflow-host-repos=o/r       Set WORKFLOW_HOST_REPOS
    --allowed-workflow-files=f,g    Set ALLOWED_WORKFLOW_FILES
    --public                        Set PER_REPO_WIF_REPOS=* (mutually
                                    exclusive with --per-repo-wif-repos)

  Omit-vs-empty semantics for config flags (durable deploys with --keep-vars):
    Flag omitted:    existing Worker value is preserved.
    Flag non-empty:  Worker binding set to the given value.
    Flag set to "":  Worker binding cleared (set to empty string).
  Example: --per-repo-wif-repos= clears PER_REPO_WIF_REPOS without
  requiring 'wrangler delete' first.

  Preview deploys do NOT use --keep-vars. Each preview version is
  self-contained: only the --var env vars and --secrets-file PEMs
  passed in the deploy command are applied. This prevents cross-preview
  contamination when deploying multiple preview aliases in sequence.
  ALLOWED_WORKFLOW_FILES defaults to * on preview when omitted, so
  previews are usable out of the box (mintcore deny-alls workflow refs
  when the env var is unset). Pass an explicit value to restrict.
  For preview deploys, all mint configuration must be specified via
  deploy flags since separate commands (enroll, add-role) are not
  supported for preview versions. For durable deploys, configuration
  can also be updated via those separate commands.

  Use --pem-dir to bootstrap role credentials during deploy. The directory
  must contain {role}.pem files (e.g. coder.pem, triage.pem, review.pem).
  Each PEM is verified against the GitHub App API, then stored as a Worker
  secret (e.g. CODER_APP_PEM). ROLE_APP_IDS is set as a Worker variable
  mapping roles to their numeric GitHub App IDs. By default, the CLI looks
  up app IDs by slug. Repeat --app-id role=id for roles with known IDs to
  skip their slug lookup; roles without an explicit ID use automatic lookup.
  The CLI still verifies each supplied ID against its PEM and expected slug.
  Use --app-set to target a non-default app set (default: fullsend-ai).

  By default, --pem-dir bootstraps exactly the default agent roles
  (fullsend, triage, coder, review, retro, prioritize). Use --roles to
  override this list — for example, to include the e2e role:
    --roles=fullsend,triage,coder,review,retro,prioritize,e2e
  Role aliases (e.g. fix→coder) are resolved automatically.

  Use --custom-domain to attach a Workers Custom Domain (e.g.
  mint.fullsend.sh) to the durable Worker. The zone ID is resolved
  automatically from the domain name via the Cloudflare API.
  Custom domains are only supported for durable deploys — preview
  deploys use bare workers.dev hostnames.

  Attachment fails when the hostname already has externally managed
  DNS records. Add --replace-conflicting-dns-records to delete the A,
  AAAA and CNAME records named exactly the custom domain and retry,
  only on Cloudflare's DNS-conflict response (409, code 100117). The
  Cloudflare token then needs the Zone > DNS > Edit permission for
  the zone. Without the flag, DNS records are never deleted.

  Use --waf to create or reconcile the mint's zone WAF custom rules for
  the --custom-domain hostname, or --no-waf to remove them. The rules
  block requests the mint never serves (methods and paths outside its
  routes, POSTs without a JSON Content-Type) and use only Free-plan
  features. Only rules marked as mint-owned for that hostname are
  changed; other zone rules are preserved, and repeat runs converge.
  With neither flag, WAF rules are left unchanged. The flags are
  mutually exclusive, require --custom-domain and are rejected for
  preview deploys. WAF calls need the Zone > Zone WAF > Edit permission,
  which wrangler login tokens do not include, so they never use the
  wrangler session. They always run through the cf CLI: install cf
  ('npm install -g cf'). cf uses CLOUDFLARE_API_TOKEN when set (an explicit
  override, which takes precedence over the saved profile); otherwise run
  'cf auth login', granting Zone WAF Edit. The CLI checks this before
  deploying anything. Operations for different hostnames in the same zone
  must not run at the same time (see the mint administration guide).
  Ordinary Worker deployment still uses the wrangler flow above.

  Use --preview=<alias> for ephemeral preview deploys. This runs
  'wrangler versions upload --preview-alias=<alias>' instead of
  'wrangler deploy', so the durable Worker script is not affected.
  The preview mint URL is deterministic from the alias and worker name:
    https://<alias>-<worker-name>.workers.dev
  Callers (e.g. BT) can compute this URL and pass it to
  'fullsend github setup --mint-url' or 'fullsend mint enroll'.
  Preview teardown abandons the alias without deleting the Worker script.
  Use --worker-name to target a specific Worker script name.

Tracing (GCP and Cloudflare):
  --otlp-traces-endpoint=URL   OTLP/HTTP traces URL, used verbatim
  --otlp-endpoint=URL          OTLP/HTTP base URL; /v1/traces is appended
                               (ignored when --otlp-traces-endpoint is set)
  --otlp-headers-file=PATH     collector auth headers, one key=value per
                               line (OTEL_EXPORTER_OTLP_HEADERS syntax);
                               the file must be chmod 600
  --otlp-no-headers            the collector needs no auth headers

  GCP: the endpoint is stamped into the generated Cloud Function source,
  so changing it redeploys the function. It cannot be combined with
  --skip-deploy. An endpoint requires --otlp-headers-file or
  --otlp-no-headers. Header values are never stamped: they are stored
  in a new per-deploy Secret Manager secret
  (fullsend-mint-otlp-headers-<random>), which the mint service account
  can read. The function reads the headers at cold start; every deploy
  with headers redeploys the function so new instances pick them up.

  Cloudflare: the endpoint is compiled into the Worker WASM binary, so
  changing it rebuilds and redeploys the Worker. Header values are never compiled
  in: they are stored as a Worker secret (MINT_OTLP_HEADERS, scoped to
  the version, for --preview).

  A durable deploy that sets an endpoint must also set
  --otlp-headers-file or --otlp-no-headers. Each durable deploy stamps
  a unique secret name (MINT_OTLP_HEADERS_<random>) into the build next
  to the endpoint, deploys it, then stores the headers under that name.
  A build only reads its own secret, so the endpoint and its headers
  stay paired even if two deploys overlap, and a previous collector's
  credentials are never sent to the new endpoint. Until the headers are
  stored, exports go out without authentication (they fail open).
  Secrets of earlier deploys are not removed; delete stale
  MINT_OTLP_HEADERS_* secrets with 'wrangler secret delete'.

  Without an endpoint the mint makes no export attempts. Export failures
  never affect token minting.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Warn about flags set for the wrong platform so users
			// discover misconfigurations immediately.
			warnIrrelevantFlags(cmd, platform)

			// Parse --roles if provided. When omitted, nil signals
			// downstream functions to use defaultMintRoles().
			var roles []string
			if cmd.Flags().Changed("roles") {
				var err error
				roles, err = parseRolesFlag(rolesFlag)
				if err != nil {
					return err
				}
			}
			appIDs, err := parseMintAppIDFlags(appIDFlags)
			if err != nil {
				return err
			}
			if len(appIDs) > 0 && pemDir == "" {
				return fmt.Errorf("--app-id requires --pem-dir")
			}
			if err := validateMintAppIDsForRoles(appIDs, roles); err != nil {
				return err
			}

			// Parse --status-auth modes and validate co-requisite flags.
			statusGitHubEnabled := false
			for _, mode := range strings.Split(statusAuth, ",") {
				mode = strings.TrimSpace(mode)
				switch mode {
				case "oidc":
					// Always on; no-op.
				case "github":
					statusGitHubEnabled = true
				case "":
					// Trailing comma or whitespace; ignore.
				default:
					return fmt.Errorf("unknown --status-auth mode %q: valid modes are oidc, github", mode)
				}
			}
			if statusGitHubEnabled {
				if statusGitHubGroup == "" {
					return fmt.Errorf("--status-github-group is required when --status-auth includes github")
				}
				// Validate ORG/TEAM format before stamping into ldflags.
				parts := strings.SplitN(statusGitHubGroup, "/", 2)
				if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
					return fmt.Errorf("--status-github-group must be ORG/TEAM format, got %q", statusGitHubGroup)
				}
			} else {
				// Clear GitHub-specific values when github mode is not
				// active so downstream functions can key off non-empty
				// strings to decide whether to activate the build tag.
				statusGitHubGroup = ""
			}

			statusGitHub := gcf.StatusGitHubAuth{
				Group: statusGitHubGroup,
			}

			tracing, err := resolveMintTracing(otlpTracesEndpoint, otlpEndpoint, otlpHeadersFile, otlpNoHeaders)
			if err != nil {
				return err
			}

			switch platform {
			case "gcp":
				return runMintDeployGCP(cmd.Context(), project, region, sourceDir, skipDeploy, dryRun, mintPEMOptions{Dir: pemDir, AppSet: appSet, Roles: roles, AppIDs: appIDs}, public, statusGitHub, tracing)
			case "cloudflare":
				// Reject conflicting flags: --public widens auth to all repos,
				// so combining it with an explicit --per-repo-wif-repos list
				// is ambiguous. Require one or the other.
				if public && cmd.Flags().Changed("per-repo-wif-repos") {
					return fmt.Errorf("--public and --per-repo-wif-repos are mutually exclusive; use one or the other")
				}
				cfStatusGitHub := cf.StatusGitHubAuth{
					Group: statusGitHubGroup,
				}
				if waf && noWAF {
					return fmt.Errorf("--waf and --no-waf are mutually exclusive; use one or the other")
				}
				wafMode := cf.WAFUnchanged
				if waf {
					wafMode = cf.WAFEnable
				} else if noWAF {
					wafMode = cf.WAFDisable
				}
				return runMintDeployCloudflare(cmd.Context(), workerName, sourceDir, preview, dryRun, mintPEMOptions{Dir: pemDir, AppSet: appSet, Roles: roles, AppIDs: appIDs}, perRepoWIFRepos, workflowHostRepos, allowedWorkflowFiles, public, customDomain, replaceConflictingDNS, wafMode, cfStatusGitHub, cmd.Flags().Changed("per-repo-wif-repos"), cmd.Flags().Changed("workflow-host-repos"), cmd.Flags().Changed("allowed-workflow-files"), tracing)
			default:
				return fmt.Errorf("unsupported platform %q: must be \"gcp\" or \"cloudflare\"", platform)
			}
		},
	}

	// Common flags.
	cmd.Flags().StringVar(&platform, "platform", "gcp", "target platform: gcp or cloudflare")
	cmd.Flags().StringVar(&sourceDir, "source-dir", "", "path to local mint source (default: checkout path when present, embedded otherwise)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")
	cmd.Flags().StringVar(&pemDir, "pem-dir", "", "optional: directory containing {role}.pem files for PEM bootstrap")
	cmd.Flags().StringVar(&appSet, "app-set", "", "app set name for PEM bootstrap (default: fullsend-ai)")
	cmd.Flags().StringArrayVar(&appIDFlags, "app-id", nil, "known GitHub App ID as role=id (repeat for roles to skip slug lookup)")
	cmd.Flags().StringVar(&rolesFlag, "roles", "", `comma-separated role names to bootstrap with --pem-dir
Overrides the default set (fullsend,triage,coder,review,retro,prioritize).
Example: --roles=fullsend,triage,coder,review,retro,prioritize,e2e`)
	cmd.Flags().BoolVar(&public, "public", false, `deploy public mint (PER_REPO_WIF_REPOS=*)
Mutually exclusive with --per-repo-wif-repos on Cloudflare`)

	// Status auth flags.
	cmd.Flags().StringVar(&statusAuth, "status-auth", "oidc", `comma-separated status auth modes (default: oidc)
Each non-oidc mode selects a Go build tag. Modes: oidc, github.
oidc is always compiled in; github requires --status-github-group.`)
	cmd.Flags().StringVar(&statusGitHubGroup, "status-github-group", "", `ORG/TEAM slug for GitHub status auth (required when github mode enabled)
Example: --status-github-group=acme/platform-team`)

	// GCP-specific flags.
	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (required for --platform=gcp)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region for the Cloud Function")
	cmd.Flags().BoolVar(&skipDeploy, "skip-deploy", false, "skip code upload, reuse existing function (GCP only)")

	// Cloudflare-specific flags.
	cmd.Flags().StringVar(&workerName, "worker-name", "", "Cloudflare Worker script name (default: fullsend-mint)")
	cmd.Flags().StringVar(&preview, "preview", "", `deploy as preview via wrangler versions upload (Cloudflare only)
Value is the preview alias passed to --preview-alias. The preview
mint URL is deterministic: https://<alias>-<worker-name>.workers.dev
Example: --preview=bt-run-42`)
	cmd.Flags().StringVar(&perRepoWIFRepos, "per-repo-wif-repos", "", `comma-separated per-repo WIF repos (Cloudflare only, sets PER_REPO_WIF_REPOS)
Mutually exclusive with --public on Cloudflare.
Omit to preserve existing value on redeploy; set to "" to clear`)
	cmd.Flags().StringVar(&workflowHostRepos, "workflow-host-repos", "", `comma-separated workflow host repos (Cloudflare only, sets WORKFLOW_HOST_REPOS)
Omit to preserve existing value on redeploy; set to "" to clear`)
	cmd.Flags().StringVar(&allowedWorkflowFiles, "allowed-workflow-files", "", `comma-separated workflow file basenames (Cloudflare only, sets ALLOWED_WORKFLOW_FILES)
Durable: omit to preserve existing binding; set to "" to clear.
Preview: defaults to * when omitted (all basenames allowed).
Use --allowed-workflow-files=dispatch.yml,fullsend.yml to restrict.`)
	cmd.Flags().StringVar(&customDomain, "custom-domain", "", `hostname to attach as a Workers Custom Domain (Cloudflare only).
When set for durable deploys, the CLI attaches the domain.
The zone ID is resolved automatically. Not supported for preview deploys.
Example: --custom-domain=mint.fullsend.sh`)
	cmd.Flags().BoolVar(&replaceConflictingDNS, "replace-conflicting-dns-records", false, `on Cloudflare's DNS-conflict response when attaching --custom-domain,
delete the A, AAAA and CNAME records named exactly that hostname and retry
(Cloudflare only; requires --custom-domain and a token with Zone > DNS > Edit)`)
	cmd.Flags().BoolVar(&waf, "waf", false, `create or reconcile the mint's zone WAF custom rules for --custom-domain
(Cloudflare only; durable deploys only; runs the cf CLI, which uses
CLOUDFLARE_API_TOKEN if set, else its profile from 'cf auth login', with
Zone > Zone WAF > Edit)
Mutually exclusive with --no-waf. Omit both to leave WAF rules unchanged`)
	cmd.Flags().BoolVar(&noWAF, "no-waf", false, `remove the mint's zone WAF custom rules for --custom-domain
(Cloudflare only; durable deploys only; runs the cf CLI, which uses
CLOUDFLARE_API_TOKEN if set, else its profile from 'cf auth login', with
Zone > Zone WAF > Edit)
Mutually exclusive with --waf. Other zone rules are preserved`)

	// Tracing flags.
	cmd.Flags().StringVar(&otlpTracesEndpoint, "otlp-traces-endpoint", "", `OTLP/HTTP traces URL stamped into the mint, used verbatim
Example: --otlp-traces-endpoint=https://collector.example/v1/traces`)
	cmd.Flags().StringVar(&otlpEndpoint, "otlp-endpoint", "", `OTLP/HTTP base URL; /v1/traces is appended
Ignored when --otlp-traces-endpoint is set`)
	cmd.Flags().StringVar(&otlpHeadersFile, "otlp-headers-file", "", `file with collector auth headers in OTEL_EXPORTER_OTLP_HEADERS syntax
Must be chmod 600. GCP: stored in Secret Manager (fullsend-mint-otlp-headers-<random>).
Cloudflare: stored as a Worker secret (MINT_OTLP_HEADERS for previews, MINT_OTLP_HEADERS_<random> for durable deploys)
Required with an endpoint on GCP and Cloudflare durable deploys unless --otlp-no-headers is set`)
	cmd.Flags().BoolVar(&otlpNoHeaders, "otlp-no-headers", false, `the collector needs no auth headers; no collector headers are bound to the new endpoint
Mutually exclusive with --otlp-headers-file`)

	return cmd
}

// warnIrrelevantFlags prints a warning for each flag that was explicitly
// set but belongs to a different platform than the one being used. This
// helps users catch misconfigurations (e.g. --project with --platform=cloudflare)
// immediately rather than silently ignoring them.
func warnIrrelevantFlags(cmd *cobra.Command, platform string) {
	// Map each platform to the flags that are irrelevant for it.
	irrelevant := map[string][]struct{ flag, owner string }{
		"gcp": {
			{"worker-name", "Cloudflare"},
			{"preview", "Cloudflare"},
			{"per-repo-wif-repos", "Cloudflare"},
			{"workflow-host-repos", "Cloudflare"},
			{"allowed-workflow-files", "Cloudflare"},
			{"custom-domain", "Cloudflare"},
			{"replace-conflicting-dns-records", "Cloudflare"},
			{"waf", "Cloudflare"},
			{"no-waf", "Cloudflare"},
		},
		"cloudflare": {
			{"project", "GCP"},
			{"region", "GCP"},
			{"skip-deploy", "GCP"},
		},
	}

	for _, entry := range irrelevant[platform] {
		if cmd.Flags().Changed(entry.flag) {
			fmt.Fprintf(os.Stderr, "WARNING: --%s is a %s flag and has no effect with --platform=%s\n", entry.flag, entry.owner, platform)
		}
	}
}

func runMintDeployGCP(ctx context.Context, project, region, sourceDir string, skipDeploy, dryRun bool, pemOptions mintPEMOptions, public bool, statusGitHub gcf.StatusGitHubAuth, tracing mintTracingConfig) error {
	pemDir, appSet, roles, appIDs := pemOptions.Dir, pemOptions.AppSet, pemOptions.Roles, pemOptions.AppIDs
	if err := validateMintAppIDsForRoles(appIDs, roles); err != nil {
		return err
	}
	if appSet == "" {
		appSet = appsetup.DefaultAppSet
	}
	if err := appsetup.ValidateAppSet(appSet); err != nil {
		return fmt.Errorf("invalid --app-set: %w", err)
	}
	pemOptions.AppSet = appSet
	if tracing.enabled() {
		if skipDeploy {
			return fmt.Errorf("--skip-deploy cannot be combined with an OTLP endpoint: the endpoint is stamped into the function source, which --skip-deploy does not redeploy")
		}
		// As for Cloudflare durable deploys, the collector authentication
		// choice must be explicit, so a new endpoint never silently runs
		// with or without the headers of an earlier deploy.
		if tracing.headers == nil && !tracing.noHeaders {
			return fmt.Errorf("an OTLP endpoint requires --otlp-headers-file or --otlp-no-headers, so the collector authentication is stated explicitly")
		}
	}
	if project == "" {
		return fmt.Errorf("--project is required")
	}
	if !gcf.ValidateProjectID(project) {
		return fmt.Errorf("invalid GCP project ID: %q", project)
	}
	if !gcf.ValidateRegion(region) {
		return fmt.Errorf("invalid GCP region: %q", region)
	}

	printer := ui.New(os.Stdout)

	printer.Banner(Version())
	printer.Blank()
	printer.Header("Deploying token mint (GCP)")
	printer.Blank()

	explicitSourceDir := sourceDir != ""
	if sourceDir == "" {
		sourceDir = gcf.DefaultFunctionSourceDir()
	}

	if dryRun {
		printer.StepInfo("Dry run — no changes will be made")
		printer.Blank()
		printer.StepInfo(fmt.Sprintf("Would deploy mint to project %s, region %s", project, region))
		if explicitSourceDir {
			printer.StepInfo(fmt.Sprintf("Source directory: %s", sourceDir))
		} else if _, err := os.Stat(sourceDir); err == nil {
			printer.StepInfo(fmt.Sprintf("Source directory: %s", sourceDir))
		} else {
			printer.StepInfo("Source: embedded mint function")
		}
		if skipDeploy {
			printer.StepInfo("Would skip code deployment (--skip-deploy)")
		}
		if public {
			printer.StepInfo("Would deploy public mint (PER_REPO_WIF_REPOS=*, permissive WIF)")
		}
		if tracing.enabled() {
			printer.StepInfo(fmt.Sprintf("Would stamp OTLP traces endpoint %s into the function source (deployment %s)", tracing.endpointOrigin(), gcf.TraceDeploymentName(region)))
			if tracing.headers != nil {
				printer.StepInfo(fmt.Sprintf("Would store %d collector header(s) in a new Secret Manager secret %s<random>", tracing.headerCount, gcf.TraceHeadersSecretPrefix))
			}
		}
		if pemDir != "" {
			if _, err := validatePEMDir(pemDir, roles); err != nil {
				return err
			}
			if len(appIDs) > 0 {
				printer.StepInfo(fmt.Sprintf("Would bootstrap app set %q with PEMs from %s and supplied app IDs (PEM verification skipped in dry-run)", appSet, pemDir))
			} else {
				printer.StepInfo(fmt.Sprintf("Would bootstrap app set %q with PEMs from %s (app ID lookup and PEM verification skipped in dry-run)", appSet, pemDir))
			}
		}
		return nil
	}

	gcpClient := mintGCFClientFactory(project)

	deployCommit := resolveAndReportMintDeployCommit(printer, commitSHA, sourceDir)

	deployMode := gcf.DeployAuto
	if skipDeploy {
		deployMode = gcf.DeploySkip
	}

	cfg := gcf.Config{
		ProjectID:         project,
		Region:            region,
		FunctionSourceDir: sourceDir,
		DeployMode:        deployMode,
		Version:           version,
		Commit:            deployCommit,
		PublicMint:        public,
		StatusGitHub:      statusGitHub,
		Tracing:           gcf.TracingConfig{Endpoint: tracing.endpoint, Headers: tracing.headers},
	}

	if pemDir != "" {
		appIDSource := "discovering app IDs"
		if len(appIDs) > 0 {
			appIDSource = "using supplied app IDs"
		}
		printer.StepStart(fmt.Sprintf("Loading PEMs and %s for app set %q", appIDSource, appSet))
		agentPEMs, agentAppIDs, err := loadAppSetPEMs(ctx, pemOptions)
		if err != nil {
			printer.StepFail("Failed to load app set PEMs")
			return fmt.Errorf("loading app set PEMs: %w", err)
		}
		printer.StepDone(fmt.Sprintf("Loaded %d role PEMs for app set %q", len(agentPEMs), appSet))

		cfg.AgentPEMs = agentPEMs
		cfg.AgentAppIDs = agentAppIDs
	}

	if !public {
		// Role app IDs are shared across repos; enrollment only updates PER_REPO_WIF_REPOS.
		cfg.GitHubOrgs = []string{gcf.PlaceholderOrg}
	}

	provisioner := gcf.NewProvisioner(cfg, gcpClient)

	printer.StepStart("Provisioning mint infrastructure")
	result, err := provisioner.Provision(ctx)
	if err != nil {
		printer.StepFail("Mint deployment failed")
		return fmt.Errorf("deploying mint: %w", err)
	}

	mintURL := result["FULLSEND_MINT_URL"]
	printer.StepDone(fmt.Sprintf("Mint deployed at %s", mintURL))
	printer.Blank()

	summaryLines := []string{
		fmt.Sprintf("Project: %s", project),
		fmt.Sprintf("Region: %s", region),
		fmt.Sprintf("URL: %s", mintURL),
		fmt.Sprintf("Version: %s", version),
		fmt.Sprintf("Commit: %s", deployCommit),
	}
	switch {
	case skipDeploy:
		// --skip-deploy reuses the existing function, so its stamped
		// endpoint and headers secret are untouched; tracing may be on.
		summaryLines = append(summaryLines, "Tracing: unchanged (--skip-deploy reuses the existing function)")
	case tracing.enabled():
		summaryLines = append(summaryLines, fmt.Sprintf("Tracing: exporting to %s", tracing.endpointOrigin()))
	default:
		summaryLines = append(summaryLines, "Tracing: disabled")
	}
	if pemDir != "" {
		summaryLines = append(summaryLines, fmt.Sprintf("App set: %s (PEMs bootstrapped)", appSet))
	}
	if public {
		summaryLines = append(summaryLines, "Mode: public (PER_REPO_WIF_REPOS=*)")
		summaryLines = append(summaryLines, "Orgs may call this mint via upstream reusable workflows after installing shared Apps")
	} else {
		summaryLines = append(summaryLines, "Next: fullsend mint enroll <owner/repo> --project="+project)
	}
	printer.Summary("Deployment complete", summaryLines)

	return nil
}

func runMintDeployCloudflare(ctx context.Context, workerName, sourceDir, previewAlias string, dryRun bool, pemOptions mintPEMOptions, perRepoWIFRepos, workflowHostRepos, allowedWorkflowFiles string, public bool, customDomain string, replaceConflictingDNS bool, wafMode cf.WAFMode, statusGitHub cf.StatusGitHubAuth, perRepoWIFReposExplicit, workflowHostReposExplicit, allowedWorkflowFilesExplicit bool, tracing mintTracingConfig) error {
	pemDir, appSet, roles, appIDs := pemOptions.Dir, pemOptions.AppSet, pemOptions.Roles, pemOptions.AppIDs
	if err := validateMintAppIDsForRoles(appIDs, roles); err != nil {
		return err
	}
	if appSet == "" {
		appSet = appsetup.DefaultAppSet
	}
	if err := appsetup.ValidateAppSet(appSet); err != nil {
		return fmt.Errorf("invalid --app-set: %w", err)
	}
	pemOptions.AppSet = appSet

	// A durable deploy must state its collector authentication choice
	// explicitly: headers are stored under a per-deploy secret name, so a
	// deploy that omits both flags would silently export without
	// authentication rather than keep the previous collector's headers.
	if tracing.enabled() && previewAlias == "" && tracing.headers == nil && !tracing.noHeaders {
		return fmt.Errorf("durable deploys with an OTLP endpoint require --otlp-headers-file or --otlp-no-headers, so the collector authentication is stated explicitly")
	}

	// WAF rules are zone-scoped and keyed to the custom domain. Reject
	// invalid combinations before any Cloudflare call.
	if wafMode != cf.WAFUnchanged {
		wafFlag := "--waf"
		if wafMode == cf.WAFDisable {
			wafFlag = "--no-waf"
		}
		if previewAlias != "" {
			return fmt.Errorf("%s is not supported for preview deploys (WAF rules apply only to a durable Worker's custom domain)", wafFlag)
		}
		if customDomain == "" {
			return fmt.Errorf("%s requires --custom-domain", wafFlag)
		}
		if cf.IsWorkersDevHostname(customDomain) {
			return fmt.Errorf("%s is not supported for workers.dev hostnames (%s)", wafFlag, customDomain)
		}
	}

	accountID, err := cf.ResolveCloudflareAuth(ctx)
	if err != nil {
		return err
	}

	// Handle --public as an alias for --per-repo-wif-repos="*".
	if public {
		perRepoWIFRepos = "*"
	}

	// When --allowed-workflow-files is omitted (!Changed), behavior
	// differs by deploy kind:
	//   Preview: default to "*" (all basenames allowed) because there
	//   is no existing value to preserve (no --keep-vars). Without
	//   this default, mintcore sees unset ALLOWED_WORKFLOW_FILES and
	//   deny-alls workflow refs, making the preview unusable.
	//   Durable: do NOT set ALLOWED_WORKFLOW_FILES — this preserves
	//   the existing Worker value on redeploy (via --keep-vars).

	if workerName != "" && !cf.ValidateWorkerName(workerName) {
		return fmt.Errorf("invalid --worker-name %q: must be 2-63 lowercase alphanumeric characters or hyphens", workerName)
	}

	if previewAlias != "" && !cf.ValidatePreviewAlias(previewAlias) {
		return fmt.Errorf("invalid --preview alias %q: must be 2-63 lowercase alphanumeric characters or hyphens", previewAlias)
	}

	// Custom domains are zone-scoped and apply only to durable Workers.
	// Reject the combination early so dry-run output matches runtime
	// validation behavior (the provisioner's validate() also rejects it).
	if customDomain != "" && previewAlias != "" {
		return fmt.Errorf("--custom-domain is not supported for preview deploys (custom domains apply only to durable Workers)")
	}
	if replaceConflictingDNS && customDomain == "" {
		return fmt.Errorf("--replace-conflicting-dns-records requires --custom-domain")
	}

	printer := ui.New(os.Stdout)

	printer.Banner(Version())
	printer.Blank()
	printer.Header("Deploying token mint (Cloudflare)")
	printer.Blank()

	deployMode := cf.DeployDurable
	if previewAlias != "" {
		deployMode = cf.DeployPreview
	}

	explicitSourceDir := sourceDir != ""
	if sourceDir == "" {
		// Use checkout workersrc/ if present, otherwise leave empty
		// so the provisioner uses embedded source extraction.
		defaultDir := cf.DefaultWorkerSourceDir()
		if _, err := os.Stat(defaultDir); err == nil {
			sourceDir = defaultDir
		}
	}

	effectiveName := workerName
	if effectiveName == "" {
		effectiveName = "fullsend-mint"
	}

	// Build Worker env vars from deploy flags. These are passed to
	// wrangler via --var flags during both preview and durable deploys,
	// providing a unified code path for mint configuration.
	//
	// Omit-vs-empty semantics (durable deploys with --keep-vars):
	//   Flag omitted:    var not included → existing Worker value preserved.
	//   Flag non-empty:  var set to that value.
	//   Flag set to "":  var set to empty string → clears existing binding.
	//
	// Preview deploys do NOT use --keep-vars — each preview is
	// self-contained. "Flag omitted" means the var is not set at all
	// (not preserved from a prior version).
	cfEnvVars := make(map[string]string)
	if perRepoWIFRepos != "" || perRepoWIFReposExplicit {
		cfEnvVars["PER_REPO_WIF_REPOS"] = perRepoWIFRepos
	}
	if workflowHostRepos != "" || workflowHostReposExplicit {
		cfEnvVars["WORKFLOW_HOST_REPOS"] = workflowHostRepos
	}
	if allowedWorkflowFiles != "" || allowedWorkflowFilesExplicit {
		cfEnvVars["ALLOWED_WORKFLOW_FILES"] = allowedWorkflowFiles
	}

	// Preview deploys: default ALLOWED_WORKFLOW_FILES=* when omitted.
	// Preview versions don't use --keep-vars, so there is no existing
	// value to preserve. Without this default, mintcore sees unset
	// ALLOWED_WORKFLOW_FILES and deny-alls workflow refs, making the
	// preview unusable.
	if previewAlias != "" && !allowedWorkflowFilesExplicit {
		cfEnvVars["ALLOWED_WORKFLOW_FILES"] = "*"
		allowedWorkflowFiles = "*"
	}

	// Warn when ALLOWED_WORKFLOW_FILES is "*" — any workflow basename
	// will be accepted, which is convenient for development but should
	// be tightened for production.
	if allowedWorkflowFiles == "*" {
		printer.StepWarn("ALLOWED_WORKFLOW_FILES will be set to \"*\" (allow any workflow basename)")
		printer.StepInfo("For production, re-deploy with --allowed-workflow-files=dispatch.yml,fullsend.yml")
	}

	if dryRun {
		printer.StepInfo("Dry run — no changes will be made")
		printer.Blank()
		dryRunName := workerName
		if dryRunName == "" {
			dryRunName = "fullsend-mint (default)"
		}
		printer.StepInfo(fmt.Sprintf("Would deploy Worker %s", dryRunName))
		printer.StepInfo(fmt.Sprintf("Account: %s", accountID))
		if explicitSourceDir {
			printer.StepInfo(fmt.Sprintf("Source directory: %s", sourceDir))
		} else if _, err := os.Stat(sourceDir); err == nil {
			printer.StepInfo(fmt.Sprintf("Source directory: %s", sourceDir))
		} else {
			printer.StepInfo("Source: embedded Worker adapter")
		}
		if previewAlias != "" {
			printer.StepInfo(fmt.Sprintf("Mode: preview (alias=%s)", previewAlias))
			printer.StepInfo(fmt.Sprintf("Preview URL: https://%s-%s.<subdomain>.workers.dev (subdomain resolved at deploy time)", previewAlias, effectiveName))
			printer.StepInfo("Command: wrangler versions upload --preview-alias=" + previewAlias)
			printer.StepInfo(fmt.Sprintf("Note: if Worker %s does not exist, a one-time empty durable deploy will create the script shell (mint config applies to the preview version only)", effectiveName))
		} else {
			printer.StepInfo("Mode: durable (persistent)")
		}
		// Sort keys for deterministic output across runs.
		envKeys := make([]string, 0, len(cfEnvVars))
		for k := range cfEnvVars {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			v := cfEnvVars[k]
			if v == "" {
				printer.StepInfo(fmt.Sprintf("Would clear %s (empty value replaces existing binding)", k))
			} else {
				printer.StepInfo(fmt.Sprintf("Would set %s=%s", k, v))
			}
		}
		if customDomain != "" && previewAlias == "" {
			printer.StepInfo(fmt.Sprintf("Would attach custom domain %s (zone ID resolved at deploy time)", customDomain))
			if replaceConflictingDNS {
				printer.StepInfo(fmt.Sprintf("On a DNS conflict, would delete A, AAAA and CNAME records named %s and retry the attachment", customDomain))
			}
		}
		switch wafMode {
		case cf.WAFEnable:
			printer.StepInfo(fmt.Sprintf("Would create or reconcile these mint-owned WAF custom rules for %s (other zone rules unchanged):", customDomain))
			for _, r := range cf.MintWAFRules(customDomain) {
				printer.StepInfo(fmt.Sprintf("  %s %s: %s", r.Action, r.Description, r.Expression))
			}
		case cf.WAFDisable:
			printer.StepInfo(fmt.Sprintf("Would remove the mint-owned WAF custom rules for %s (other zone rules unchanged)", customDomain))
		}
		if tracing.enabled() {
			printer.StepInfo(fmt.Sprintf("Would stamp OTLP traces endpoint %s into the WASM binary (deployment %s)", tracing.endpointOrigin(), cf.TraceDeploymentName(workerName, previewAlias)))
			if tracing.headers != nil && previewAlias == "" {
				printer.StepInfo(fmt.Sprintf("Would store %d collector header(s) as a Worker secret named %s_<random>, unique to this deploy", tracing.headerCount, cf.TraceHeadersSecretName))
			} else if tracing.headers != nil {
				printer.StepInfo(fmt.Sprintf("Would store %d collector header(s) as Worker secret %s", tracing.headerCount, cf.TraceHeadersSecretName))
			} else if previewAlias != "" {
				printer.StepInfo(fmt.Sprintf("Would bind Worker secret %s to an empty value for the preview", cf.TraceHeadersSecretName))
			}
		}
		if pemDir != "" {
			if _, err := validatePEMDir(pemDir, roles); err != nil {
				return err
			}
			if len(appIDs) > 0 {
				printer.StepInfo(fmt.Sprintf("Would bootstrap app set %q with PEMs from %s and supplied app IDs (PEM verification skipped in dry-run)", appSet, pemDir))
			} else {
				printer.StepInfo(fmt.Sprintf("Would bootstrap app set %q with PEMs from %s (app ID lookup and PEM verification skipped in dry-run)", appSet, pemDir))
			}
		}
		return nil
	}

	// WAF calls always run through the cf CLI, which uses
	// CLOUDFLARE_API_TOKEN or its own profile, never wrangler's OAuth
	// token. Fail before anything is deployed when cf is unusable.
	if wafMode != cf.WAFUnchanged {
		printer.StepStart("Checking Cloudflare WAF credentials")
		if err := mintCFWAFAuthCheckFn(ctx); err != nil {
			printer.StepFail("WAF credentials unavailable")
			return err
		}
		if cf.WAFTokenOverride() {
			printer.StepDone("Using the cf CLI with CLOUDFLARE_API_TOKEN for WAF rules")
		} else {
			printer.StepDone("Using the cf CLI's authenticated profile for WAF rules")
		}
	}

	deployCommit := resolveAndReportMintDeployCommit(printer, commitSHA, sourceDir)

	// Load PEMs and resolve app IDs before building config so ROLE_APP_IDS
	// can be passed as a Worker env var during deploy.
	var agentPEMs map[string][]byte
	if pemDir != "" {
		appIDSource := "discovering app IDs"
		if len(appIDs) > 0 {
			appIDSource = "using supplied app IDs"
		}
		printer.StepStart(fmt.Sprintf("Loading PEMs and %s for app set %q", appIDSource, appSet))
		var agentAppIDs map[string]string
		agentPEMs, agentAppIDs, err = loadAppSetPEMs(ctx, pemOptions)
		if err != nil {
			printer.StepFail("Failed to load app set PEMs")
			return fmt.Errorf("loading app set PEMs: %w", err)
		}
		printer.StepDone(fmt.Sprintf("Loaded %d role PEMs for app set %q", len(agentPEMs), appSet))

		roleAppIDsJSON, err := json.Marshal(agentAppIDs)
		if err != nil {
			return fmt.Errorf("marshaling role app IDs: %w", err)
		}

		// Set ROLE_APP_IDS as an env var so the Worker receives it
		// via --var during deploy (same path as PER_REPO_WIF_REPOS etc.).
		cfEnvVars["ROLE_APP_IDS"] = string(roleAppIDsJSON)
	}

	// For preview deploys, PEM secrets must be passed through the deploy
	// command (via --secrets-file on wrangler versions upload) because
	// wrangler secret put does not support --preview-alias. For durable
	// deploys, PEM secrets are stored separately via StoreAgentPEM after
	// deploy completes.
	var cfSecrets map[string][]byte
	if previewAlias != "" && len(agentPEMs) > 0 {
		cfSecrets = cf.PEMSecretsFromRoles(agentPEMs)
	}
	// Collector headers follow the same split: version-scoped secret for
	// previews, wrangler secret put after deploy for durable Workers.
	// A traced preview always binds the secret explicitly, to the
	// supplied headers or to an empty value, so it never depends on how
	// wrangler treats an omitted binding (the durable Worker's collector
	// credentials must not reach a preview's newly stamped endpoint).
	if previewAlias != "" && tracing.enabled() {
		if cfSecrets == nil {
			cfSecrets = make(map[string][]byte, 1)
		}
		headers := tracing.headers
		if headers == nil {
			headers = []byte{}
		}
		cfSecrets[cf.TraceHeadersSecretName] = headers
	}
	var tracingStamp cf.TracingStamp
	if tracing.enabled() {
		tracingStamp = cf.TracingStamp{
			Endpoint:   tracing.endpoint,
			Deployment: cf.TraceDeploymentName(workerName, previewAlias),
		}
		// A durable build reads its collector headers from a secret
		// name unique to this deploy. The endpoint and the secret name
		// are stamped into the same immutable build, so whichever build
		// ends up live can only read headers its own deploy stored, even
		// when two deploys overlap.
		if previewAlias == "" {
			secretName, err := cf.NewTraceHeadersSecretName()
			if err != nil {
				return err
			}
			tracingStamp.HeadersSecret = secretName
		}
	}

	// Resolve zone ID early when custom domain is set. This validates
	// that the domain's zone exists in the account before starting
	// the deploy, giving the user a clear error message.
	var resolvedZoneID string
	if customDomain != "" && previewAlias == "" {
		printer.StepStart(fmt.Sprintf("Resolving zone ID for %s", customDomain))
		var zoneErr error
		resolvedZoneID, zoneErr = cf.ResolveZoneIDForDomainFn(ctx, customDomain)
		if zoneErr != nil {
			printer.StepFail("Zone lookup failed")
			return fmt.Errorf("resolving zone ID for custom domain %s: %w", customDomain, zoneErr)
		}
		printer.StepDone(fmt.Sprintf("Zone ID: %s", resolvedZoneID))
	}

	cfg := cf.Config{
		AccountID:    accountID,
		WorkerName:   workerName,
		DeployMode:   deployMode,
		PreviewAlias: previewAlias,
		SourceDir:    sourceDir,
		EnvVars:      cfEnvVars,
		Secrets:      cfSecrets,
		Version:      version,
		Commit:       deployCommit,
		ZoneID:       resolvedZoneID,
		CustomDomain: customDomain,
		StatusGitHub: statusGitHub,
		Tracing:      tracingStamp,

		ReplaceConflictingDNS: replaceConflictingDNS,
		WAF:                   wafMode,
	}

	wrangler := mintCFWranglerFactory(accountID)
	provisioner := cf.NewProvisioner(cfg, wrangler)
	provisioner.SetCloudflareAPI(mintCFAPIFn())
	provisioner.SetWAFAPI(mintWAFAPIFn())

	modeLabel := "durable"
	if previewAlias != "" {
		modeLabel = fmt.Sprintf("preview (alias=%s)", previewAlias)
	}
	printer.StepStart(fmt.Sprintf("Deploying %s Worker", modeLabel))
	result, err := provisioner.Provision(ctx)
	// Report deleted DNS records even when the deploy failed later
	// (e.g. the retried attachment), so the operator knows what changed.
	for _, r := range provisioner.ReplacedDNSRecords() {
		printer.StepInfo(fmt.Sprintf("Deleted conflicting DNS record %s %s -> %s", r.Type, r.Name, r.Content))
	}
	// Report WAF rule changes even when the deploy failed part way.
	wafSummary := ""
	if wafMode != cf.WAFUnchanged {
		w := provisioner.WAFResult()
		wafSummary = fmt.Sprintf("%d created, %d updated, %d deleted, %d unchanged", w.Created, w.Updated, w.Deleted, w.Unchanged)
		if w.Indeterminate {
			// The write failed without a confirmed rejection, so the
			// counts are planned changes that may have been applied.
			wafSummary = fmt.Sprintf("outcome unknown, up to %d created, %d updated, %d deleted may have been applied", w.Created, w.Updated, w.Deleted)
		}
		printer.StepInfo(fmt.Sprintf("WAF custom rules for %s: %s", customDomain, wafSummary))
	}
	if err != nil {
		printer.StepFail("Worker deployment failed")
		return fmt.Errorf("deploying worker: %w", err)
	}

	mintURL := result["FULLSEND_MINT_URL"]
	printer.StepDone(fmt.Sprintf("Worker deployed at %s", mintURL))

	// Store PEM secrets on the Worker after deploy. This path is only
	// used for durable deploys — preview secrets were already passed
	// via --secrets-file during wrangler versions upload above.
	if len(agentPEMs) > 0 && previewAlias == "" {
		printer.StepStart("Storing role PEM secrets on Worker")
		pemRoles := make([]string, 0, len(agentPEMs))
		for role := range agentPEMs {
			pemRoles = append(pemRoles, role)
		}
		sort.Strings(pemRoles)
		for i, role := range pemRoles {
			if err := provisioner.StoreAgentPEM(ctx, role, agentPEMs[role]); err != nil {
				printer.StepFail(fmt.Sprintf("Failed to store PEM secret for role %s (%d/%d stored)", role, i, len(pemRoles)))
				return fmt.Errorf("storing PEM for role %s (%d/%d already stored; re-run is safe): %w", role, i, len(pemRoles), err)
			}
		}
		printer.StepDone(fmt.Sprintf("Stored %d role PEM secrets", len(agentPEMs)))
	} else if len(agentPEMs) > 0 {
		printer.StepDone(fmt.Sprintf("PEM secrets for %d roles included in deploy via --secrets-file", len(agentPEMs)))
	}

	// Store collector headers on the durable Worker under the secret name
	// stamped into this build. No previous collector's secret is ever
	// read by this build, so until this put the new endpoint receives no
	// headers (never another collector's). The secret put rolls out a new
	// version, so isolates started before it (which read no headers) are
	// replaced.
	if tracing.headers != nil && previewAlias == "" {
		printer.StepStart("Storing collector headers secret on Worker")
		if err := provisioner.StoreTraceHeaders(ctx, tracing.headers); err != nil {
			printer.StepFail("Failed to store collector headers secret")
			return fmt.Errorf("storing collector headers (re-run is safe): %w", err)
		}
		printer.StepDone(fmt.Sprintf("Stored %d collector header(s) as %s", tracing.headerCount, tracingStamp.HeadersSecret))
	}

	printer.Blank()

	summaryLines := []string{
		fmt.Sprintf("Worker: %s", effectiveName),
		fmt.Sprintf("URL: %s", mintURL),
	}
	if previewAlias != "" {
		summaryLines = append(summaryLines, fmt.Sprintf("Mode: preview (alias=%s)", previewAlias))
		summaryLines = append(summaryLines, fmt.Sprintf("Preview URL pattern: https://<alias>-%s.<subdomain>.workers.dev", effectiveName))
		summaryLines = append(summaryLines, "Teardown: preview alias is abandoned (Worker script is preserved)")
	} else {
		summaryLines = append(summaryLines, "Mode: durable")
	}
	if pemDir != "" {
		summaryLines = append(summaryLines, fmt.Sprintf("App set: %s (PEMs bootstrapped)", appSet))
	}
	// Report env var changes in the summary. Show "cleared" when a flag
	// was explicitly set to empty to clear the existing Worker binding.
	for _, ev := range []struct {
		key      string
		value    string
		explicit bool
	}{
		{"PER_REPO_WIF_REPOS", perRepoWIFRepos, perRepoWIFReposExplicit},
		{"WORKFLOW_HOST_REPOS", workflowHostRepos, workflowHostReposExplicit},
		{"ALLOWED_WORKFLOW_FILES", allowedWorkflowFiles, allowedWorkflowFilesExplicit},
	} {
		if ev.value != "" {
			summaryLines = append(summaryLines, fmt.Sprintf("%s: %s", ev.key, ev.value))
		} else if ev.explicit {
			summaryLines = append(summaryLines, fmt.Sprintf("%s: (cleared)", ev.key))
		}
	}
	switch wafMode {
	case cf.WAFEnable:
		summaryLines = append(summaryLines, fmt.Sprintf("WAF: enabled for %s (%s)", customDomain, wafSummary))
	case cf.WAFDisable:
		summaryLines = append(summaryLines, fmt.Sprintf("WAF: removed for %s (%s)", customDomain, wafSummary))
	}
	if tracing.enabled() {
		summaryLines = append(summaryLines, fmt.Sprintf("Tracing: exporting to %s", tracing.endpointOrigin()))
	} else {
		summaryLines = append(summaryLines, "Tracing: disabled")
	}
	summaryLines = append(summaryLines,
		fmt.Sprintf("Version: %s", version),
		fmt.Sprintf("Commit: %s", deployCommit),
	)
	printer.Summary("Deployment complete", summaryLines)

	return nil
}

func newMintEnrollCmd() *cobra.Command {
	var project string
	var region string
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "enroll <owner/repo>",
		Short: "Enroll a repo in the token mint",
		Long: `Performs full enrollment of a repository into an existing mint.

Repository enrollment (fullsend mint enroll acme/widget):
  - Adds repo to PER_REPO_WIF_REPOS
  - Creates a dedicated WIF provider for the repo
  - The mint authorizes callers via PER_REPO_WIF_REPOS only
  - Does NOT grant any IAM roles; Vertex AI access is provisioned
    separately via 'fullsend inference provision'

Requires the same GCP APIs as 'mint deploy' (see 'fullsend mint deploy --help').

Required IAM roles on the mint project:
  - roles/cloudfunctions.viewer                (read Cloud Function metadata)
  - roles/run.admin                            (update Cloud Run service env vars)
  - roles/iam.workloadIdentityPoolAdmin        (update WIF provider condition; create repo-scoped providers)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcf.ValidateProjectID(project) {
				return fmt.Errorf("invalid GCP project ID: %q", project)
			}
			if !gcf.ValidateRegion(region) {
				return fmt.Errorf("invalid GCP region: %q", region)
			}

			arg := args[0]
			if !strings.Contains(arg, "/") {
				return errMintEnrollOrgRemoved(arg)
			}

			printer := ui.New(os.Stdout)
			ctx := cmd.Context()

			printer.Banner(Version())
			printer.Blank()

			return runMintEnrollRepo(ctx, printer, arg, project, region, dryRun)
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (required)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")

	return cmd
}

// errMintEnrollOrgRemoved is returned when 'mint enroll' receives a bare
// organization name. Organization enrollment registered the org in
// ALLOWED_ORGS, which the mint no longer uses to authorize callers; per-repo
// enrollment (PER_REPO_WIF_REPOS) is the only supported model (ADR 0044).
func errMintEnrollOrgRemoved(target string) error {
	return fmt.Errorf("fullsend mint enroll requires an owner/repo target, got %q: per-org enrollment has been removed; enroll each repository with 'fullsend mint enroll <owner/repo>'", target)
}

func runMintEnrollRepo(ctx context.Context, printer *ui.Printer, repoFullName, project, region string, dryRun bool) error {
	originalCaseRepo := repoFullName
	repoFullName = strings.ToLower(repoFullName)
	parts := strings.SplitN(repoFullName, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("repo must be in owner/repo format, got %q", repoFullName)
	}
	owner, repo := parts[0], parts[1]
	if err := validateOrgName(owner); err != nil {
		return fmt.Errorf("invalid owner: %w", err)
	}
	if owner == gcf.PlaceholderOrg {
		return fmt.Errorf("cannot enroll reserved placeholder org %q", owner)
	}
	if !gcf.ValidateRepoSlug(repo) {
		return fmt.Errorf("invalid repo name: %q", repo)
	}

	printer.Header("Enrolling repo " + repoFullName + " in mint")
	printer.Blank()

	gcpClient := mintGCFClientFactory(project)
	provisioner := gcf.NewProvisioner(gcf.Config{
		ProjectID:  project,
		Region:     region,
		GitHubOrgs: []string{owner},
		Repo:       originalCaseRepo,
	}, gcpClient)

	// Step 1: Discover existing mint.
	printer.StepStart("Discovering mint infrastructure")
	discovery, err := provisioner.DiscoverMint(ctx)
	if err != nil {
		printer.StepFail("Mint discovery failed")
		return fmt.Errorf("mint not found in project %s region %s: %w", project, region, err)
	}
	printer.StepDone(fmt.Sprintf("Found mint at %s", discovery.URL))

	trafficEnv, err := provisioner.GetServiceTrafficEnvVars(ctx)
	if err != nil {
		return fmt.Errorf("reading mint env vars: %w", err)
	}
	if len(mintcore.RoleOnlyAppIDs(discovery.RoleAppIDs)) == 0 {
		return fmt.Errorf("mint has no role app IDs configured — bootstrap with 'mint deploy --pem-dir' or 'admin install' first")
	}
	if isPublicMintRepos(trafficEnv["PER_REPO_WIF_REPOS"]) {
		printer.Blank()
		printer.StepInfo("Mint is in public mode (PER_REPO_WIF_REPOS=*) — per-repo WIF registration is not supported")
		printer.StepInfo("Per-repo installs use the default WIF provider and upstream reusable workflows")
		printer.Blank()
		printer.Summary("Enrollment complete", []string{
			fmt.Sprintf("Repository: %s", repoFullName),
			fmt.Sprintf("Mint URL: %s", discovery.URL),
			"Mode: public (all orgs allowed)",
		})
		return nil
	}

	if dryRun {
		printer.Blank()
		printer.StepInfo("Dry run — no changes will be made")
		printer.Blank()
		printer.StepInfo(fmt.Sprintf("  Would add %s to PER_REPO_WIF_REPOS", repoFullName))
		printer.StepInfo(fmt.Sprintf("  Would create WIF provider: %s", mintcore.BuildRepoProviderID(owner, repo)))
		return nil
	}

	// Register per-repo WIF.
	printer.StepStart("Registering per-repo WIF")
	if err := provisioner.RegisterPerRepoWIF(ctx, repoFullName); err != nil {
		printer.StepFail("Failed to register per-repo WIF")
		return fmt.Errorf("registering per-repo WIF: %w", err)
	}
	printer.StepDone("Per-repo WIF registered")

	// Provision per-repo WIF provider (without granting Vertex AI access;
	// inference access is granted separately via 'fullsend inference provision').
	printer.StepStart("Provisioning WIF provider for " + repoFullName)
	wifProvider, err := provisioner.ProvisionRepoWIFProvider(ctx)
	if err != nil {
		printer.StepFail("WIF provisioning failed")
		return fmt.Errorf("provisioning WIF for %s: %w", repoFullName, err)
	}
	printer.StepDone("WIF provider created")

	printer.Blank()
	printer.Summary("Enrollment complete", []string{
		fmt.Sprintf("Repository: %s", repoFullName),
		fmt.Sprintf("Mint URL: %s", discovery.URL),
		fmt.Sprintf("WIF provider: %s", wifProvider),
	})

	return nil
}

func newMintUnenrollCmd() *cobra.Command {
	var project string
	var region string
	var deleteProvider bool
	var dryRun bool
	var yolo bool

	cmd := &cobra.Command{
		Use:   "unenroll <owner/repo>",
		Short: "Remove a repo from the token mint",
		Long: `Reverses repository enrollment by removing the repo from mint env vars.

Repo unenroll removes the repo from PER_REPO_WIF_REPOS. By default, the
repo's WIF provider is disabled (not deleted). Use --delete-provider for
permanent removal. Role PEM secrets and shared role app IDs are not modified.

Requires typing the owner/repo name to confirm (unless --dry-run or --yolo).

Required IAM roles on the mint project:
  - roles/cloudfunctions.viewer                (read Cloud Function metadata)
  - roles/run.admin                            (update Cloud Run service env vars)
  - roles/iam.workloadIdentityPoolAdmin        (update, disable, or delete WIF providers)`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcf.ValidateProjectID(project) {
				return fmt.Errorf("invalid GCP project ID: %q", project)
			}
			if !gcf.ValidateRegion(region) {
				return fmt.Errorf("invalid GCP region: %q", region)
			}

			arg := args[0]
			if !strings.Contains(arg, "/") {
				return errMintUnenrollOrgRemoved(arg)
			}

			printer := ui.New(os.Stdout)
			ctx := cmd.Context()

			printer.Banner(Version())
			printer.Blank()

			return runMintUnenrollRepo(ctx, printer, arg, project, region, deleteProvider, dryRun, yolo, os.Stdin)
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (required)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region")
	cmd.Flags().BoolVar(&deleteProvider, "delete-provider", false, "permanently delete WIF provider (default: disable only)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")
	cmd.Flags().BoolVar(&yolo, "yolo", false, "skip confirmation prompt")

	return cmd
}

// confirmUnenroll prompts the user to type the target name to confirm.
// abortLabel names the operation in mismatch errors (default: "unenroll").
// reader is the input source (os.Stdin in production, a buffer in tests).
func confirmUnenroll(printer *ui.Printer, target string, reader *bufio.Reader, isTerminal bool, abortLabel ...string) error {
	if !isTerminal {
		return fmt.Errorf("stdin is not a terminal; use --yolo to skip confirmation")
	}

	label := "unenroll"
	if len(abortLabel) > 0 && abortLabel[0] != "" {
		label = abortLabel[0]
	}

	printer.StepWarn(fmt.Sprintf("This will remove %s from the mint.", target))
	printer.StepInfo(fmt.Sprintf("Type '%s' to confirm:", target))

	line, err := reader.ReadString('\n')
	if err != nil {
		return fmt.Errorf("reading confirmation: %w", err)
	}
	if strings.TrimSpace(line) != target {
		return fmt.Errorf("confirmation did not match; aborting %s", label)
	}
	return nil
}

// errMintUnenrollOrgRemoved is returned when 'mint unenroll' receives a bare
// organization name. Organization unenrollment removed the org from
// ALLOWED_ORGS, which the mint no longer reads; per-repo enrollment
// (PER_REPO_WIF_REPOS) is the only supported model (ADR 0044).
func errMintUnenrollOrgRemoved(target string) error {
	return fmt.Errorf("fullsend mint unenroll requires an owner/repo target, got %q: per-org unenrollment has been removed; unenroll each repository with 'fullsend mint unenroll <owner/repo>' (see the mint administration guide for cleaning up legacy org entries)", target)
}

func runMintUnenrollRepo(ctx context.Context, printer *ui.Printer, repoFullName, project, region string, deleteProvider, dryRun, yolo bool, stdin *os.File) error {
	repoFullName = strings.ToLower(repoFullName)
	parts := strings.SplitN(repoFullName, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("repo must be in owner/repo format, got %q", repoFullName)
	}
	owner, repo := parts[0], parts[1]
	if err := validateOrgName(owner); err != nil {
		return fmt.Errorf("invalid owner: %w", err)
	}
	if !gcf.ValidateRepoSlug(repo) {
		return fmt.Errorf("invalid repo name: %q", repo)
	}
	if owner == gcf.PlaceholderOrg {
		return fmt.Errorf("cannot unenroll reserved placeholder org %q", owner)
	}

	printer.Header("Unenrolling repo " + repoFullName + " from mint")
	printer.Blank()

	gcpClient := mintGCFClientFactory(project)
	provisioner := gcf.NewProvisioner(gcf.Config{
		ProjectID:  project,
		Region:     region,
		GitHubOrgs: []string{owner},
	}, gcpClient)

	// Verify mint exists before proceeding.
	printer.StepStart("Verifying mint infrastructure")
	if _, err := provisioner.DiscoverMint(ctx); err != nil {
		if errors.Is(err, gcf.ErrFunctionNotFound) {
			printer.StepFail("Mint not installed")
			return fmt.Errorf("mint not found in project %s region %s — nothing to unenroll", project, region)
		}
		printer.StepFail("Mint discovery failed")
		return fmt.Errorf("discovering mint: %w", err)
	}
	printer.StepDone("Mint verified")

	trafficEnv, err := provisioner.GetServiceTrafficEnvVars(ctx)
	if err != nil {
		return fmt.Errorf("reading mint env vars: %w", err)
	}
	if isPublicMintRepos(trafficEnv["PER_REPO_WIF_REPOS"]) {
		printer.Blank()
		printer.StepInfo("Mint is in public mode (PER_REPO_WIF_REPOS=*) — per-repo unenroll is not supported")
		printer.StepInfo("Per-repo installs use the default WIF provider and upstream reusable workflows")
		return nil
	}

	if dryRun {
		providerID := mintcore.BuildRepoProviderID(owner, repo)
		printer.Blank()
		printer.StepInfo("Dry run — no changes will be made")
		printer.Blank()
		printer.StepInfo(fmt.Sprintf("  Would remove %s from PER_REPO_WIF_REPOS", repoFullName))
		if deleteProvider {
			printer.StepInfo(fmt.Sprintf("  Would delete WIF provider %s", providerID))
		} else {
			printer.StepInfo(fmt.Sprintf("  Would disable WIF provider %s", providerID))
		}
		return nil
	}

	// Confirmation.
	if !yolo {
		reader := bufio.NewReader(stdin)
		isTerminal := term.IsTerminal(int(stdin.Fd()))
		if err := confirmUnenroll(printer, repoFullName, reader, isTerminal); err != nil {
			return err
		}
		printer.Blank()
	}

	// Step 1: Remove repo from PER_REPO_WIF_REPOS.
	printer.StepStart("Removing repo from PER_REPO_WIF_REPOS")
	if err := provisioner.RemoveRepoFromMint(ctx, repoFullName); err != nil {
		printer.StepFail("Failed to remove repo from mint")
		return fmt.Errorf("removing repo from mint: %w", err)
	}
	printer.StepDone("Repo removed from PER_REPO_WIF_REPOS")

	// Step 2: Disable or delete WIF provider.
	providerID := mintcore.BuildRepoProviderID(owner, repo)
	if deleteProvider {
		printer.StepStart("Deleting WIF provider " + providerID)
		if err := provisioner.DeleteWIFProvider(ctx, providerID); err != nil {
			printer.StepFail("Failed to delete WIF provider")
			return fmt.Errorf("deleting WIF provider: %w", err)
		}
		printer.StepDone("WIF provider deleted")
	} else {
		printer.StepStart("Disabling WIF provider " + providerID)
		if err := provisioner.DisableWIFProvider(ctx, providerID); err != nil {
			printer.StepFail("Failed to disable WIF provider")
			return fmt.Errorf("disabling WIF provider: %w", err)
		}
		printer.StepDone("WIF provider disabled (use --delete-provider to permanently delete)")
	}

	printer.Blank()
	printer.Summary("Unenrollment complete", []string{
		fmt.Sprintf("Repository: %s", repoFullName),
		"Repo removed from PER_REPO_WIF_REPOS",
	})

	return nil
}

// mintStatusResolveToken resolves a GitHub token for API-based status
// queries. Overridden in tests.
var mintStatusResolveToken = resolveToken

func newMintStatusCmd() *cobra.Command {
	var project string
	var region string
	var mintURL string

	cmd := &cobra.Command{
		Use:   "status [org]",
		Short: "Show mint state, enrolled repos, and PEM health (honors FULLSEND_MINT_URL)",
		Long: `Read-only health check of the token mint infrastructure.

Two modes of operation:

  --mint-url (or FULLSEND_MINT_URL):
    Queries GET /v1/status on the mint service using auto-discovered
    GitHub-based authentication. Tries GitHub Actions OIDC first, then
    falls back to GH_TOKEN / GITHUB_TOKEN / gh auth token. No cloud
    IAM required. The resolved credential (OIDC token or GitHub user
    token) is sent as a bearer token to the --mint-url endpoint, so
    only point this at a mint service you trust with that credential.
    The GH_TOKEN/GITHUB_TOKEN/gh-auth-token fallback only succeeds
    against a mint deployed with --status-auth=github
    --status-github-group=ORG/TEAM; a default (OIDC-only) mint rejects
    it with HTTP 401.

  --project:
    Reads mint state directly from GCP infrastructure (Cloud Function
    metadata, Secret Manager). Requires GCP viewer IAM roles.

When --mint-url is provided, --project is ignored and the API-based
path is used. When --mint-url is not provided and FULLSEND_MINT_URL
is set, the API-based path is used unless --project is also provided,
in which case the command returns an error to prevent silent mode
ambiguity.

Shows function info, enrolled repos, role-app-id mappings, per-repo WIF
repos, and overall health status. If an org argument is provided in
--project mode, drills into that org's PEM secret status and warns when
no repository under that org is in PER_REPO_WIF_REPOS.

Required IAM roles on the mint project (--project mode only):
  - roles/cloudfunctions.viewer                   (read Cloud Function metadata)
  - roles/secretmanager.viewer                    (list and read secret metadata)`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := ui.New(os.Stdout)

			// Resolve mint URL from flag or env.
			// When --mint-url is explicitly provided (even as ""),
			// skip the env-var fallback so the user can force GCP mode.
			mintURLFromEnv := false
			if !cmd.Flags().Changed("mint-url") {
				mintURL = os.Getenv("FULLSEND_MINT_URL")
				mintURLFromEnv = mintURL != ""
			}

			// Route to API-based or GCP-based path.
			if mintURL != "" {
				if mintURLFromEnv && cmd.Flags().Changed("project") {
					return fmt.Errorf("ambiguous mode: FULLSEND_MINT_URL is set and --project was provided; unset the env var to use GCP-based mode, or omit --project to use the API-based mode")
				}
				if len(args) > 0 {
					return fmt.Errorf("org argument is not supported with --mint-url")
				}
				return runMintStatusAPI(cmd.Context(), printer, mintURL)
			}

			// GCP-based path: --project required.
			if project == "" {
				return fmt.Errorf("--mint-url, FULLSEND_MINT_URL, or --project is required")
			}
			if !gcf.ValidateProjectID(project) {
				return fmt.Errorf("invalid GCP project ID: %q", project)
			}
			if !gcf.ValidateRegion(region) {
				return fmt.Errorf("invalid GCP region: %q", region)
			}

			var org string
			if len(args) == 1 {
				org = strings.ToLower(args[0])
				if err := validateOrgName(org); err != nil {
					return err
				}
			}

			ctx := cmd.Context()

			return runMintStatus(ctx, printer, project, region, org)
		},
	}

	cmd.Flags().StringVar(&mintURL, "mint-url", "", "mint service URL for API-based status (default: $FULLSEND_MINT_URL)")
	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (for direct infrastructure queries)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region")

	return cmd
}

func runMintStatus(ctx context.Context, printer *ui.Printer, project, region, org string) error {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Mint Status")
	printer.Blank()

	gcpClient := mintGCFClientFactory(project)
	provisioner := gcf.NewProvisioner(gcf.Config{
		ProjectID:  project,
		Region:     region,
		GitHubOrgs: []string{},
	}, gcpClient)

	// Step 1: Discover mint.
	printer.StepStart("Discovering mint infrastructure")
	discovery, err := provisioner.DiscoverMint(ctx)
	if err != nil {
		if errors.Is(err, gcf.ErrFunctionNotFound) {
			printer.StepFail("Mint not installed")
			printer.Blank()
			printer.Summary("Status", []string{
				"Health: not-installed",
				fmt.Sprintf("Project: %s", project),
				fmt.Sprintf("Region: %s", region),
			})
			return nil
		}
		printer.StepFail("Mint discovery failed")
		return fmt.Errorf("discovering mint: %w", err)
	}
	printer.StepDone("Mint discovered")

	// Step 2: Print function info.
	printer.Blank()
	printer.KeyValue("URL", discovery.URL)
	printer.KeyValue("Project", project)
	printer.KeyValue("Region", region)

	// Query /health for version metadata.
	if mintVersion, mintCommit, healthErr := queryMintHealth(ctx, discovery.URL); healthErr != nil {
		printer.StepWarn(fmt.Sprintf("Could not query mint version: %v", healthErr))
	} else {
		if mintVersion != "" {
			printer.KeyValue("Version", mintVersion)
		}
		if mintCommit != "" {
			printer.KeyValue("Commit", mintCommit)
		}
	}

	// Step 2a: Cloud Run revision info.
	printer.StepStart("Querying Cloud Run revision state")
	revInfo, revErr := provisioner.GetServiceRevisionInfo(ctx)
	if revErr != nil {
		printer.StepWarn(fmt.Sprintf("Could not query Cloud Run revisions: %v", revErr))
	} else {
		printer.StepDone("Revision info retrieved")
		printer.Blank()
		printer.Header("Cloud Run Revision")
		if revInfo.TrafficRevisionShort != "" {
			if revInfo.TrafficPercent > 0 {
				printer.KeyValue("Traffic", fmt.Sprintf("%s (%d%%)", revInfo.TrafficRevisionShort, revInfo.TrafficPercent))
			} else {
				printer.KeyValue("Traffic", revInfo.TrafficRevisionShort)
			}
		} else {
			printer.KeyValue("Traffic", "unknown")
		}

		allocType := revInfo.TrafficAllocType
		if allocType == "" {
			allocType = "unknown"
		}
		printer.KeyValue("Alloc type", allocType)

		if revInfo.TemplateMatchesTraffic {
			printer.KeyValue("Template", fmt.Sprintf("%s (matches traffic)", revInfo.TrafficRevisionShort))
		} else {
			// Show a divergence warning.
			printer.Blank()
			printer.StepWarn("Service template diverges from traffic-serving revision")
			printer.StepInfo("Template env vars may not match what the mint is actually serving.")
			printer.StepInfo(fmt.Sprintf("Traffic revision: %s", revInfo.TrafficRevisionShort))
			latestShort := revInfo.TemplateRevision
			if latestShort != "" {
				parts := strings.Split(latestShort, "/")
				latestShort = parts[len(parts)-1]
			}
			printer.StepInfo(fmt.Sprintf("Template latest:  %s", latestShort))
		}

		if len(revInfo.RecentRevisions) > 0 {
			printer.Blank()
			printer.StepInfo("Recent revisions:")
			for _, rev := range revInfo.RecentRevisions {
				status := "Inactive"
				suffix := ""
				if rev.Active {
					status = "Active"
				}
				if rev.Name == revInfo.TrafficRevisionShort {
					suffix = " (current)"
				}
				// Format create time to be shorter. Use a safe fallback
				// if parsing fails to prevent raw API data (which could
				// contain control characters) from reaching the terminal.
				createTime := rev.CreateTime
				if t, err := time.Parse(time.RFC3339Nano, createTime); err == nil {
					createTime = t.Format("2006-01-02 15:04")
				} else {
					createTime = "(unknown)"
				}
				printer.StepInfo(fmt.Sprintf("  %s  %s  %-8s%s", rev.Name, createTime, status, suffix))
			}
		}
	}

	// Parse enrolled orgs from traffic-serving env vars when available. Env
	// vars that GetServiceRevisionInfo substituted from the service template
	// are not authoritative, so read the traffic revision directly instead.
	// When no serving revision was resolved at all, the direct read would
	// also fall back to the template, so leave enrollment unverified.
	var trafficEnv map[string]string
	// GetServiceRevisionInfo can return partial info (no resolved traffic
	// revision, no fallback flag), so do not depend on the fallback flag.
	noServingRevision := revErr == nil && revInfo != nil && revInfo.TrafficRevisionShort == ""
	// When the revision query itself failed, the direct read cannot tell
	// whether it resolved a serving revision or fell back to the service
	// template (with a nil error), so leave enrollment unverified.
	if revErr == nil && revInfo != nil && revInfo.TrafficEnvVars != nil && !revInfo.TrafficEnvVarsFromTemplate {
		trafficEnv = revInfo.TrafficEnvVars
	} else if revErr == nil && !noServingRevision {
		var envErr error
		trafficEnv, envErr = provisioner.GetServiceTrafficEnvVars(ctx)
		if envErr != nil {
			trafficEnv = nil
		}
	}

	roleAppIDs := discovery.RoleAppIDs
	if trafficEnv != nil && trafficEnv["ROLE_APP_IDS"] != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(trafficEnv["ROLE_APP_IDS"]), &m); err == nil {
			roleAppIDs = m
		}
	}
	roleOnlyIDs := mintcore.RoleOnlyAppIDs(roleAppIDs)

	publicMint := trafficEnv != nil && isPublicMintRepos(trafficEnv["PER_REPO_WIF_REPOS"])
	if publicMint {
		printer.Blank()
		printer.Header("Mint Mode")
		printer.StepInfo("  Public (PER_REPO_WIF_REPOS=*)")
	}

	printer.Blank()
	printer.Header("Role App IDs")
	roleKeys := make([]string, 0, len(roleOnlyIDs))
	for k := range roleOnlyIDs {
		roleKeys = append(roleKeys, k)
	}
	sort.Strings(roleKeys)
	if len(roleKeys) == 0 {
		printer.StepInfo("  (none)")
	} else {
		for _, k := range roleKeys {
			printer.StepInfo(fmt.Sprintf("  %s = %s", k, roleOnlyIDs[k]))
		}
	}

	// Prefer the traffic-serving revision's PER_REPO_WIF_REPOS: enrollment
	// updates Cloud Run directly, so Cloud Functions metadata can be stale.
	perRepoWIFRepos := discovery.PerRepoWIFRepos
	if trafficEnv != nil {
		perRepoWIFRepos = mintcore.SplitCSV(trafficEnv["PER_REPO_WIF_REPOS"])
		sort.Strings(perRepoWIFRepos)
	}

	printer.Blank()
	printer.Header("Per-Repo WIF Repos")
	if trafficEnv == nil {
		printer.StepWarn("Could not read the traffic-serving revision; enrollment is unverified (Cloud Functions metadata shown)")
	}
	if len(perRepoWIFRepos) == 0 {
		printer.StepInfo("  (none)")
	} else {
		for _, r := range perRepoWIFRepos {
			printer.StepInfo("  " + r)
		}
	}

	// Callers are authorized per repository, so an org drill-down checks
	// whether any repo under that org is enrolled.
	if org != "" && !publicMint && trafficEnv != nil && !hasEnrolledRepoInOrg(perRepoWIFRepos, org) {
		printer.Blank()
		printer.StepWarn(fmt.Sprintf("No %s/* repository is in PER_REPO_WIF_REPOS", org))
	}

	// Workflow host repos.
	printer.Blank()
	printer.Header("Workflow Host Repos")
	var workflowHostRepos []string
	if trafficEnv != nil {
		workflowHostRepos = mintcore.SplitCSV(trafficEnv["WORKFLOW_HOST_REPOS"])
	}
	if len(workflowHostRepos) == 0 {
		printer.StepInfo("  (default: fullsend-ai/fullsend)")
	} else {
		sort.Strings(workflowHostRepos)
		for _, r := range workflowHostRepos {
			printer.StepInfo("  " + r)
		}
	}

	// Step 3: Role PEM secret health (shared across orgs).
	rolesToCheck := rolesFromAppIDs(roleAppIDs)
	printer.Blank()
	printer.Header("Role PEM Secrets")
	if len(rolesToCheck) == 0 {
		printer.StepInfo("  (none)")
	} else {
		pemRoles := pemSecretRoles(rolesToCheck)
		for _, role := range pemRoles {
			exists, existsErr := provisioner.SecretExists(ctx, role)
			if existsErr != nil {
				printer.StepWarn(fmt.Sprintf("  %s: error checking (%v)", role, existsErr))
			} else if exists {
				printer.StepDone(fmt.Sprintf("  %s: present", role))
			} else {
				printer.StepFail(fmt.Sprintf("  %s: missing", role))
			}
		}
	}

	// Step 4: Determine health.
	health := "healthy"
	var healthReasons []string
	// Callers are authorized by PER_REPO_WIF_REPOS (or public mode), not
	// ALLOWED_ORGS, so enrollment health keys off the repository list.
	if trafficEnv == nil {
		health = "degraded"
		healthReasons = append(healthReasons, "enrollment unverified: traffic-serving revision unreadable")
	} else if len(perRepoWIFRepos) == 0 {
		health = "degraded"
		healthReasons = append(healthReasons, "no enrolled repos")
	}
	if revErr == nil && !revInfo.TemplateMatchesTraffic {
		health = "degraded"
		healthReasons = append(healthReasons, "template diverges from traffic-serving revision")
	}

	// The "*" wildcard means unrestricted public mode, not one enrolled repo.
	enrolledSummary := fmt.Sprintf("Enrolled repos: %d", len(perRepoWIFRepos))
	if trafficEnv == nil {
		enrolledSummary = "Enrolled repos: unverified"
	} else if isPublicMintRepos(strings.Join(perRepoWIFRepos, ",")) {
		enrolledSummary = "Enrolled repos: unrestricted (public mode)"
	}

	printer.Blank()
	summaryItems := []string{
		fmt.Sprintf("Health: %s", health),
		enrolledSummary,
	}
	if len(healthReasons) > 0 {
		summaryItems = append(summaryItems, fmt.Sprintf("Issues: %s", strings.Join(healthReasons, "; ")))
	}
	printer.Summary("Status", summaryItems)

	return nil
}

func runMintStatusAPI(ctx context.Context, printer *ui.Printer, mintURL string) error {
	printer.Banner(Version())
	printer.Blank()
	printer.Header("Mint Status (API)")
	printer.Blank()

	printer.StepStart("Authenticating to /v1/status")
	result, authMethod, err := mintclient.QueryStatus(ctx, mintclient.StatusRequest{
		MintURL: mintURL,
	}, mintStatusResolveToken)
	if err != nil {
		if errors.Is(err, mintclient.ErrAuthenticationFailed) {
			printer.StepFail("Authentication failed")
		} else {
			printer.StepFail("Status query failed")
		}
		return fmt.Errorf("querying mint status: %w", err)
	}
	printer.StepDone(fmt.Sprintf("Authenticated via %s", authMethod))

	// Display status facts.
	printer.Blank()
	printer.KeyValue("URL", mintURL)

	if result.Version != "" {
		printer.KeyValue("Version", result.Version)
	}
	if result.Commit != "" {
		printer.KeyValue("Commit", result.Commit)
	}

	// OIDC-authenticated status requests report the caller's org.
	printer.Blank()
	if result.Org != "" {
		printer.Header("Caller Organization")
		printer.StepInfo("  " + result.Org)
	}

	printer.Blank()
	printer.Header("Roles")
	if len(result.Roles) == 0 {
		printer.StepInfo("  (none)")
	} else {
		for _, r := range result.Roles {
			printer.StepInfo("  " + r)
		}
	}

	if len(result.WorkflowHostRepos) > 0 {
		printer.Blank()
		printer.Header("Workflow Host Repos")
		for _, r := range result.WorkflowHostRepos {
			printer.StepInfo("  " + r)
		}
	}

	printer.Blank()
	summaryItems := []string{
		fmt.Sprintf("Auth: %s", authMethod),
	}
	if result.Org != "" {
		summaryItems = append(summaryItems, fmt.Sprintf("Org: %s", result.Org))
	}
	summaryItems = append(summaryItems, fmt.Sprintf("Roles: %d", len(result.Roles)))
	printer.Summary("Status", summaryItems)

	return nil
}

func newMintWorkflowHostCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "workflow-host",
		Short: "Manage the workflow-host allow-list",
		Long: `Manage the WORKFLOW_HOST_REPOS allow-list that controls which repositories
may host workflows calling the mint in per-repo mode.

The default workflow-host allow-list contains only fullsend-ai/fullsend.`,
	}
	cmd.AddCommand(newMintWorkflowHostAddCmd())
	cmd.AddCommand(newMintWorkflowHostRemoveCmd())
	cmd.AddCommand(newMintWorkflowHostListCmd())
	return cmd
}

func newMintWorkflowHostAddCmd() *cobra.Command {
	var project string
	var region string
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "add <owner/repo>",
		Short: "Add a repo to the workflow-host allow-list",
		Long: `Adds a repository to WORKFLOW_HOST_REPOS so its workflows are trusted
to call the mint for per-repo callers. Idempotent.

Required IAM roles on the mint project:
  - roles/cloudfunctions.viewer
  - roles/run.admin`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcf.ValidateProjectID(project) {
				return fmt.Errorf("invalid GCP project ID: %q", project)
			}
			if !gcf.ValidateRegion(region) {
				return fmt.Errorf("invalid GCP region: %q", region)
			}

			repo := strings.ToLower(args[0])
			parts := strings.SplitN(repo, "/", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("repo must be in owner/repo format, got %q", repo)
			}

			printer := ui.New(os.Stdout)
			ctx := cmd.Context()

			printer.Banner(Version())
			printer.Blank()
			printer.Header("Adding workflow host " + repo)
			printer.Blank()

			if dryRun {
				printer.StepInfo("Dry run — no changes will be made")
				printer.Blank()
				printer.StepInfo(fmt.Sprintf("  Would add %s to WORKFLOW_HOST_REPOS", repo))
				return nil
			}

			gcpClient := mintGCFClientFactory(project)
			provisioner := gcf.NewProvisioner(gcf.Config{
				ProjectID: project,
				Region:    region,
			}, gcpClient)

			printer.StepStart("Discovering mint infrastructure")
			if _, err := provisioner.DiscoverMint(ctx); err != nil {
				printer.StepFail("Mint discovery failed")
				return fmt.Errorf("mint not found in project %s region %s: %w", project, region, err)
			}
			printer.StepDone("Mint discovered")

			printer.StepStart("Adding repo to WORKFLOW_HOST_REPOS")
			if err := provisioner.AddWorkflowHostRepo(ctx, repo); err != nil {
				printer.StepFail("Failed to add workflow host repo")
				return fmt.Errorf("adding workflow host repo: %w", err)
			}
			printer.StepDone("Workflow host repo added")

			printer.Blank()
			printer.Summary("Workflow host added", []string{
				fmt.Sprintf("Repository: %s", repo),
				"Workflows from this repo are now trusted for per-repo callers",
			})
			return nil
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (required)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")
	return cmd
}

func newMintWorkflowHostRemoveCmd() *cobra.Command {
	var project string
	var region string
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "remove <owner/repo>",
		Short: "Remove a repo from the workflow-host allow-list",
		Long: `Removes a repository from WORKFLOW_HOST_REPOS so its workflows are no
longer trusted to call the mint for per-repo callers.

Required IAM roles on the mint project:
  - roles/cloudfunctions.viewer
  - roles/run.admin`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcf.ValidateProjectID(project) {
				return fmt.Errorf("invalid GCP project ID: %q", project)
			}
			if !gcf.ValidateRegion(region) {
				return fmt.Errorf("invalid GCP region: %q", region)
			}

			repo := strings.ToLower(args[0])
			parts := strings.SplitN(repo, "/", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("repo must be in owner/repo format, got %q", repo)
			}

			printer := ui.New(os.Stdout)
			ctx := cmd.Context()

			printer.Banner(Version())
			printer.Blank()
			printer.Header("Removing workflow host " + repo)
			printer.Blank()

			if dryRun {
				printer.StepInfo("Dry run — no changes will be made")
				printer.Blank()
				printer.StepInfo(fmt.Sprintf("  Would remove %s from WORKFLOW_HOST_REPOS", repo))
				return nil
			}

			gcpClient := mintGCFClientFactory(project)
			provisioner := gcf.NewProvisioner(gcf.Config{
				ProjectID: project,
				Region:    region,
			}, gcpClient)

			printer.StepStart("Discovering mint infrastructure")
			if _, err := provisioner.DiscoverMint(ctx); err != nil {
				printer.StepFail("Mint discovery failed")
				return fmt.Errorf("mint not found in project %s region %s: %w", project, region, err)
			}
			printer.StepDone("Mint discovered")

			printer.StepStart("Removing repo from WORKFLOW_HOST_REPOS")
			if err := provisioner.RemoveWorkflowHostRepo(ctx, repo); err != nil {
				printer.StepFail("Failed to remove workflow host repo")
				return fmt.Errorf("removing workflow host repo: %w", err)
			}
			printer.StepDone("Workflow host repo removed")

			printer.Blank()
			printer.Summary("Workflow host removed", []string{
				fmt.Sprintf("Repository: %s", repo),
				"Workflows from this repo are no longer trusted for per-repo callers",
			})
			return nil
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (required)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without making them")
	return cmd
}

func newMintWorkflowHostListCmd() *cobra.Command {
	var project string
	var region string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the workflow-host allow-list",
		Long: `Lists the repositories in WORKFLOW_HOST_REPOS that are trusted to host
workflows for per-repo callers. When WORKFLOW_HOST_REPOS is not set, the
default (fullsend-ai/fullsend) is shown.

Required IAM roles on the mint project:
  - roles/cloudfunctions.viewer`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if project == "" {
				return fmt.Errorf("--project is required")
			}
			if !gcf.ValidateProjectID(project) {
				return fmt.Errorf("invalid GCP project ID: %q", project)
			}
			if !gcf.ValidateRegion(region) {
				return fmt.Errorf("invalid GCP region: %q", region)
			}

			printer := ui.New(os.Stdout)
			ctx := cmd.Context()

			printer.Banner(Version())
			printer.Blank()
			printer.Header("Workflow Host Allow-List")
			printer.Blank()

			gcpClient := mintGCFClientFactory(project)
			provisioner := gcf.NewProvisioner(gcf.Config{
				ProjectID: project,
				Region:    region,
			}, gcpClient)

			printer.StepStart("Discovering mint infrastructure")
			if _, err := provisioner.DiscoverMint(ctx); err != nil {
				printer.StepFail("Mint discovery failed")
				return fmt.Errorf("mint not found in project %s region %s: %w", project, region, err)
			}
			printer.StepDone("Mint discovered")

			trafficEnv, err := provisioner.GetServiceTrafficEnvVars(ctx)
			if err != nil {
				return fmt.Errorf("reading mint env vars: %w", err)
			}

			repos := mintcore.SplitCSV(trafficEnv["WORKFLOW_HOST_REPOS"])

			printer.Blank()
			if len(repos) == 0 {
				printer.StepInfo("WORKFLOW_HOST_REPOS is not set")
				printer.StepInfo("Default: fullsend-ai/fullsend")
			} else {
				sort.Strings(repos)
				for _, r := range repos {
					printer.StepInfo("  " + r)
				}
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&project, "project", "", "GCP project ID (required)")
	cmd.Flags().StringVar(&region, "region", "us-central1", "GCP region")
	return cmd
}

// queryMintHealth fetches the mint /health endpoint and extracts version
// metadata. Returns empty strings when the fields are absent. The health
// endpoint is unauthenticated so this works without OIDC credentials.
func queryMintHealth(ctx context.Context, mintURL string) (version, commit string, err error) {
	healthURL := strings.TrimRight(mintURL, "/") + "/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("creating health request: %w", err)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("querying health: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return "", "", fmt.Errorf("health returned HTTP %d", resp.StatusCode)
	}

	var body struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", "", fmt.Errorf("decoding health response: %w", err)
	}
	return body.Version, body.Commit, nil
}
