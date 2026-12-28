package cli

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// errGitHubTokenMissing is returned when no GitHub token can be resolved
// from an explicit override, GH_TOKEN, GITHUB_TOKEN, or `gh auth token`.
var errGitHubTokenMissing = errors.New("no GitHub token found: set GH_TOKEN, GITHUB_TOKEN, or run 'gh auth login'")

// testAfterFunc, when non-nil, overrides the afterFunc on clients
// created by newGitHubLiveClient. Only set from test code.
var testAfterFunc func(time.Duration) <-chan time.Time

// envGHToken returns the GH_TOKEN process environment value without
// falling back to GITHUB_TOKEN or the GitHub CLI. The agent runtime
// injects the mint token as GH_TOKEN; diagnostics that must not inspect
// the Actions workflow token use this.
func envGHToken() string {
	return os.Getenv("GH_TOKEN")
}

// envGitHubToken returns GH_TOKEN or GITHUB_TOKEN without spawning the
// GitHub CLI. Callers that only need to inspect credentials already in
// the process environment use this instead of resolveToken.
func envGitHubToken() string {
	if token := envGHToken(); token != "" {
		return token
	}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		return token
	}
	return ""
}

// githubEnvTokensForRedaction includes the lower-priority value even when
// both variables are set. Do not run gh just to populate a scrubber.
func githubEnvTokensForRedaction() []string {
	return []string{envGHToken(), os.Getenv("GITHUB_TOKEN")}
}

// ghAuthTokenFn runs 'gh auth token'. Override in tests to avoid a
// real GitHub CLI subprocess.
var ghAuthTokenFn = func() ([]byte, error) {
	return exec.Command("gh", "auth", "token").Output()
}

// resolveToken finds a GitHub token by checking, in order:
//  1. GH_TOKEN env var
//  2. GITHUB_TOKEN env var
//  3. gh auth token (subprocess call to the GitHub CLI)
//
// This chain allows users who are already authenticated with gh to use
// fullsend without manually exporting tokens. The CLI runs a preflight
// check before each operation and reports exactly which scopes are
// missing, so callers do not need to request all scopes upfront.
//
// Note that gh auth scopes apply to every organization the account
// belongs to. Users who want to limit the blast radius can create a
// fine-grained PAT scoped to a single org and export it as GH_TOKEN.
//
// Command implementations must not read GH_TOKEN / GITHUB_TOKEN or
// invoke `gh auth token` themselves. Use resolveGitHubToken (token
// only) or newAuthenticatedGitHubClient (token + client).
func resolveToken() (string, error) {
	if token := envGitHubToken(); token != "" {
		return token, nil
	}
	out, err := ghAuthTokenFn()
	if err == nil {
		token := strings.TrimSpace(string(out))
		if token != "" {
			return token, nil
		}
	}
	return "", errGitHubTokenMissing
}

// resolveGitHubToken returns a GitHub token from an explicit override
// (CLI flag) or the standard resolution chain. explicit, when non-empty,
// wins over environment variables and `gh auth token`.
func resolveGitHubToken(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	return resolveToken()
}

// newAuthenticatedGitHubClient is the CLI boundary for obtaining an
// authenticated GitHub API client. It applies explicit-token precedence,
// the GH_TOKEN → GITHUB_TOKEN → gh auth token chain, client construction
// (including GITHUB_API_URL / GHES base URL), and the shared missing-
// credential error.
//
// Command implementations should call this instead of inspecting GitHub
// credential environment variables or constructing gh.LiveClient
// themselves.
func newAuthenticatedGitHubClient(explicitToken, baseURL string) (*gh.LiveClient, error) {
	token, err := resolveGitHubToken(explicitToken)
	if err != nil {
		return nil, err
	}
	return newGitHubLiveClient(token, baseURL), nil
}

// githubTokenMissingFlagError formats a user-facing missing-token message
// that names the command's explicit-token flag, while preserving
// errGitHubTokenMissing in the error chain so errors.Is still matches it.
type githubTokenMissingFlagError struct {
	flag string
}

func (e *githubTokenMissingFlagError) Error() string {
	return fmt.Sprintf("no GitHub token found: set GH_TOKEN, GITHUB_TOKEN, pass %s, or run 'gh auth login'", e.flag)
}

func (e *githubTokenMissingFlagError) Unwrap() error {
	return errGitHubTokenMissing
}

// githubTokenFlagError wraps errGitHubTokenMissing with the command's
// explicit-token flag so user guidance names every supported source.
func githubTokenFlagError(flag string) error {
	return &githubTokenMissingFlagError{flag: flag}
}

// newGitHubLiveClient builds a GitHub API client. The manifestURL
// parameter, when non-empty, is the forge instance URL from the
// manifest's forge.github.url field. For GitHub.com the default
// API endpoint is used; for GitHub Enterprise Server the API URL
// is derived from the instance URL (<url>/api/v3).
//
// The GITHUB_API_URL environment variable is kept as a fallback for
// callers without a manifest and for tests.
func newGitHubLiveClient(token, manifestURL string) *gh.LiveClient {
	client := gh.New(token)
	if apiURL := githubAPIURL(manifestURL); apiURL != "" {
		client = client.WithBaseURL(apiURL)
	} else if base := strings.TrimSpace(os.Getenv("GITHUB_API_URL")); base != "" {
		client = client.WithBaseURL(base)
	}
	if testAfterFunc != nil {
		client = client.WithAfterFunc(testAfterFunc)
	}
	return client
}

// githubAPIBaseURLFromEnv returns the GitHub REST API base URL that
// newGitHubLiveClient targets when no manifest URL is available:
// GITHUB_API_URL when set, otherwise https://api.github.com. Use it for
// raw HTTP calls that take a base URL instead of a LiveClient, so they
// reach the same host as the clients built here.
func githubAPIBaseURLFromEnv() string {
	return newGitHubLiveClient("", "").BaseURL()
}

// githubAPIURL derives the GitHub REST API base URL from a forge
// instance URL. Returns "" for github.com (the client default) and
// for empty input (let env var or built-in default take over).
func githubAPIURL(instanceURL string) string {
	normalized := strings.TrimRight(instanceURL, "/")
	if normalized == "" || normalized == repos.DefaultGitHubURL {
		return ""
	}
	return normalized + "/api/v3"
}

// githubServerBaseURLFn returns the configured GitHub instance URL
// ("https://<host>", lowercased) from GITHUB_SERVER_URL, or "" for
// github.com, an unset value or a malformed one. It is the same value the
// default allowed_remote_resources entries are built from
// (config.GitHubServerBaseURL), so the agents-repo fallback host and those
// entries agree. Override in tests to point at a plain-HTTP test server,
// which config.GitHubServerBaseURL rejects.
var githubServerBaseURLFn = func() string {
	return config.GitHubServerBaseURL(os.Getenv("GITHUB_SERVER_URL"))
}

// githubAPIURLForServer returns apiURL, normalised (lowercase host, no
// trailing slash), when it is the REST API of the GitHub instance at
// serverBase: <server>/api/v3 (GitHub Enterprise Server) or
// <scheme>://api.<host> (GHE.com). It returns "" when serverBase is empty
// or apiURL names any other location, so a GITHUB_API_URL that disagrees
// with GITHUB_SERVER_URL is never followed.
func githubAPIURLForServer(serverBase, apiURL string) string {
	if serverBase == "" {
		return ""
	}
	server, err := url.Parse(serverBase)
	if err != nil || server.Host == "" {
		return ""
	}
	api, err := url.Parse(strings.TrimSpace(apiURL))
	if err != nil || api.Host == "" || api.User != nil || api.Opaque != "" ||
		api.RawQuery != "" || api.Fragment != "" || !strings.EqualFold(api.Scheme, server.Scheme) {
		return ""
	}
	serverHost := strings.ToLower(server.Host)
	host := strings.ToLower(api.Host)
	path := strings.TrimRight(api.Path, "/")
	switch {
	case host == serverHost && path == "/api/v3":
	case host == "api."+serverHost && path == "":
	default:
		return ""
	}
	return strings.ToLower(server.Scheme) + "://" + host + path
}

// configuredGitHubAPIURL returns the API base URL of the configured GitHub
// instance, or "" for the github.com default. GITHUB_API_URL is followed
// only when GITHUB_SERVER_URL names a non-github.com instance and
// GITHUB_API_URL is that same instance's API, so on github.com (or with the
// two disagreeing) GITHUB_API_URL alone can never redirect a token.
func configuredGitHubAPIURL() string {
	return githubAPIURLForServer(githubServerBaseURLFn(), os.Getenv("GITHUB_API_URL"))
}

// checkGitHubServerUsable refuses a GITHUB_SERVER_URL that names a GitHub
// instance whose API this CLI cannot use, such as one over plain HTTP or
// one without its own GITHUB_API_URL: newConfiguredHostGitHubClient would
// send that instance's token to api.github.com instead.
func checkGitHubServerUsable() error {
	server := strings.TrimSpace(os.Getenv("GITHUB_SERVER_URL"))
	if server == "" || configuredGitHubAPIURL() != "" {
		return nil
	}
	if u, err := url.Parse(server); err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
		return fmt.Errorf("GITHUB_SERVER_URL %q names a GitHub instance whose API this CLI cannot use (it needs https and GITHUB_API_URL set to that instance's API)", server)
	}
	return nil
}

// newConfiguredHostGitHubClient builds a GitHub API client for token that
// stays on api.github.com unless configuredGitHubAPIURL names the
// configured instance's API. It is used where the token must not follow
// GITHUB_API_URL on its own: the write-scoped status token, and the
// compose/git token of the agents-repo fallback, whose ref lookup picks
// the commit the harness is then fetched at. On the configured instance
// the client also follows redirects only within that instance's origin
// (gh.LiveClient.WithSameOriginRedirects), so a redirect cannot carry the
// token to another host; on api.github.com it is exactly what gh.New
// builds.
func newConfiguredHostGitHubClient(token string) *gh.LiveClient {
	client := gh.New(token)
	if base := configuredGitHubAPIURL(); base != "" {
		client = client.WithBaseURL(base).WithSameOriginRedirects()
	}
	return client
}
