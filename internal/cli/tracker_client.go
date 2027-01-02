package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

const (
	// trackerGitHub is the --tracker value for GitHub.
	trackerGitHub = "github"
	// trackerGitLab is the --tracker value for GitLab.
	trackerGitLab = "gitlab"
	// trackerJira is the --tracker value for Jira.
	trackerJira = "jira"
)

// jiraScopedTestOptions are extra jira.Options applied by
// newJiraTrackerClient. Tests set them (for example WithHTTPClient for a
// TLS test server); production code leaves them nil.
var jiraScopedTestOptions []jira.Option

// newForgeTrackerClient creates a tracker.Client for GitHub or GitLab by
// wrapping the corresponding forge.Client via tracker.NewForgeClient. The
// token parameter overrides environment-variable resolution when
// non-empty (for the --token CLI flag). baseURL, when non-empty, is the
// instance URL of the selected connection (connections.<name>.base_url);
// empty keeps the GITHUB_API_URL / GitLab URL environment fallbacks.
func newForgeTrackerClient(trackerName, token, baseURL string) (tracker.Client, error) {
	switch trackerName {
	case trackerGitHub:
		fc, err := newGitHubTrackerForgeClient(token, baseURL)
		if err != nil {
			return nil, err
		}
		return tracker.NewForgeClient(fc), nil

	case trackerGitLab:
		glToken, err := resolveGitLabTrackerToken(token)
		if err != nil {
			return nil, err
		}
		fc, err := newForgeClient("gitlab", glToken, baseURL)
		if err != nil {
			return nil, err
		}
		// GitLab labels that differ only by case are distinct labels. The
		// instance URL is resolved as forgeIssueURLProject resolves it, so
		// MoveIssue strips the same relative URL root the CLI check does.
		instanceURL, _ := gl.ResolveBaseURL(baseURL)
		return tracker.NewForgeClient(fc).WithExactLabels().WithInstanceURL(instanceURL), nil

	default:
		return nil, fmt.Errorf("unsupported tracker %q: use %q, %q, or %q", trackerName, trackerGitHub, trackerGitLab, trackerJira)
	}
}

// newGitLabMergeRequestTrackerClient creates a tracker.Client whose comment
// methods address GitLab merge request notes instead of issue notes, and
// whose GetIssue reads the merge request. It is built like the GitLab
// client of newForgeTrackerClient: the token is the explicit one or
// GITLAB_TOKEN, and the instance is baseURL (the selected connection's
// base_url) when set, otherwise the first set gl.URLEnvVars entry or
// gitlab.com, the instance a --from-url is checked against.
func newGitLabMergeRequestTrackerClient(token, baseURL string) (tracker.Client, error) {
	glToken, err := resolveGitLabTrackerToken(token)
	if err != nil {
		return nil, err
	}
	fc, err := newForgeClient("gitlab", glToken, baseURL, gl.WithNoteTarget("merge_requests"))
	if err != nil {
		return nil, err
	}
	return tracker.NewForgeClient(fc).WithExactLabels(), nil
}

// newGitHubTrackerForgeClient builds the GitHub API client for a connection
// whose instance URL is baseURL. An explicit URL is normalized the way the
// allowed_targets check does, so both name the same instance. An explicit
// public-GitHub URL selects https://api.github.com without consulting
// GITHUB_API_URL, because newGitHubLiveClient maps github.com to "no URL"
// and would otherwise fall back to that variable. An empty baseURL keeps the
// GITHUB_API_URL fallback.
func newGitHubTrackerForgeClient(token, baseURL string) (*gh.LiveClient, error) {
	baseURL = normalizeInstanceURL(baseURL)
	fc, err := newAuthenticatedGitHubClient(token, baseURL)
	if err != nil {
		return nil, err
	}
	if baseURL == repos.DefaultGitHubURL {
		fc = fc.WithBaseURL("https://api.github.com")
	}
	return fc, nil
}

// newConfiguredTrackerClient creates the tracker.Client for the fullsend
// issues commands. GitHub and GitLab clients come from
// newForgeTrackerClient. A Jira client is built only from connections.jira
// (declared explicitly or translated from tracker.jira) in the effective
// config under fullsendDir (or testConfigReader) and the FULLSEND_JIRA_TOKEN
// / FULLSEND_JIRA_EMAIL or FULLSEND_JIRA_CLIENT_ID /
// FULLSEND_JIRA_CLIENT_SECRET environment variables; --token is rejected
// for Jira so the credential never travels on the command line.
func newConfiguredTrackerClient(trackerName, token, fullsendDir string, testConfigReader config.PerRepoConfigReader) (tracker.Client, error) {
	if trackerName != trackerJira {
		return newForgeTrackerClient(trackerName, token, "")
	}
	if token != "" {
		return nil, fmt.Errorf("--token is not supported with --tracker jira: set the %s environment variable instead", jira.TokenEnvVar)
	}
	conn, _, err := loadJiraConnection(fullsendDir, testConfigReader)
	if err != nil {
		return nil, err
	}
	return newJiraTrackerClient(conn)
}

// jiraConn is the Jira connection resolved once from the canonical
// entity-source model (see config.EntityConfig.JiraConnection), or the
// error explaining why none is usable. The zero value has no connection.
type jiraConn struct {
	conn config.ResolvedConnection
	err  error
}

// lookupJiraConn resolves the Jira connection of the effective config r. A
// nil r has none.
func lookupJiraConn(r config.ConfigReader) jiraConn {
	ec, err := resolveEntityConfig(r)
	if err != nil {
		return jiraConn{err: err}
	}
	return lookupJiraConnFromModel(ec)
}

// get returns the connection after checking its endpoints.
func (j jiraConn) get() (config.ResolvedConnection, error) {
	if j.err != nil {
		return config.ResolvedConnection{}, j.err
	}
	if err := j.conn.ValidateJiraEndpoints(); err != nil {
		return config.ResolvedConnection{}, err
	}
	return j.conn, nil
}

// newJiraTrackerClientFromConn creates the tracker used for
// Jira-originated status notifications and reconciliation from the
// resolved Jira connection and the FULLSEND_JIRA_* credentials.
func newJiraTrackerClientFromConn(j jiraConn) (tracker.Client, error) {
	conn, err := j.get()
	if err != nil {
		return nil, err
	}
	return newJiraTrackerClient(conn)
}

// newJiraTrackerClient is the single constructor for Jira tracker clients
// outside the poller. Connection settings come from the validated Jira
// connection; the credentials come from FULLSEND_JIRA_TOKEN and
// the optional FULLSEND_JIRA_EMAIL, or from FULLSEND_JIRA_CLIENT_ID and
// FULLSEND_JIRA_CLIENT_SECRET, via jira.CredentialsFromEnv. The client is
// built with jira.NewScoped, so requests go through the configured API
// gateway with Basic auth when an email is set, and Bearer auth with the
// token or an OAuth 2.0 access token otherwise.
func newJiraTrackerClient(conn config.ResolvedConnection) (*tracker.JiraClient, error) {
	// Only this path reuses the cloud ID a parent fullsend run exported:
	// conn comes from the same config that run resolved. The jira grant
	// commands take their site from --jira-url and always look the cloud
	// ID up, so a JIRA_API_URL left in a shell cannot send a grant to
	// another site.
	var opts []jira.Option
	if cloudID := exportedJiraCloudID(conn); cloudID != "" {
		opts = append(opts, jira.WithCloudID(cloudID))
	}
	jc, err := newJiraLiveClient(conn, opts...)
	if err != nil {
		return nil, err
	}
	tc, err := tracker.NewJiraClient(jc, conn.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("creating Jira tracker client: %w", err)
	}
	return tc, nil
}

// newJiraLiveClient builds the raw Jira client the tracker client and
// the jira grant commands share: connection settings from the validated
// Jira connection, credentials from FULLSEND_JIRA_TOKEN and the optional
// FULLSEND_JIRA_EMAIL, or from FULLSEND_JIRA_CLIENT_ID and
// FULLSEND_JIRA_CLIENT_SECRET, via jira.CredentialsFromEnv. Built with
// jira.NewScoped, so requests go through the configured API gateway
// with Basic auth when an email is set, and Bearer auth with the token
// or an OAuth 2.0 access token otherwise.
//
// The two callers build different connections on purpose: the tracker
// path resolves connections.jira from config, while the jira grant
// commands pass a connection built from --jira-url (see
// jiraProjectConfig.client for why they never read the config).
//
// opts are applied before jiraScopedTestOptions. The client discovers
// the site's cloud ID itself unless a caller passes jira.WithCloudID.
func newJiraLiveClient(conn config.ResolvedConnection, opts ...jira.Option) (*jira.LiveClient, error) {
	creds, err := jira.CredentialsFromEnv(nil)
	if err != nil {
		if os.Getenv("JIRA_TOKEN") != "" && os.Getenv(jira.TokenEnvVar) == "" &&
			os.Getenv(jira.ClientIDEnvVar) == "" && os.Getenv(jira.ClientSecretEnvVar) == "" {
			return nil, fmt.Errorf("%w (JIRA_TOKEN is no longer read; store the same token as %s (and the email as %s), or use %s and %s; set the Jira site URL in connections.jira.base_url (or tracker.jira.base_url) instead of JIRA_BASE_URL)",
				err, jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar)
		}
		return nil, err
	}
	maskActionsValue(creds.Token)
	maskActionsValue(creds.ClientID)
	maskActionsValue(creds.ClientSecret)
	jc, err := jira.NewScoped(jira.ScopedConfig{
		BaseURL: conn.BaseURL,
		APIURL:  conn.EffectiveAPIURL(),
	}, creds, append(slices.Clone(opts), jiraScopedTestOptions...)...)
	if err != nil {
		return nil, fmt.Errorf("creating Jira client: %w", err)
	}
	return jc, nil
}

// exportedJiraCloudID returns the cloud ID in the JIRA_API_URL a parent
// fullsend run exported for conn's site (see resolveJiraRunEnv), so a
// post-script's Jira client reuses it instead of looking it up again. Each
// lookup is another request that can fail. It returns "" when JIRA_API_URL
// is unset, when JIRA_BASE_URL does not name conn's site, or when
// JIRA_API_URL is not {api_url}/ex/jira/{cloudId} under conn's api_url
// with a valid cloud ID; the client then discovers the cloud ID itself.
// The match keeps requests on the configured gateway and site.
func exportedJiraCloudID(conn config.ResolvedConnection) string {
	apiURL := os.Getenv(envJiraAPIURL)
	if apiURL == "" {
		return ""
	}
	if strings.TrimRight(os.Getenv(envJiraBaseURL), "/") != strings.TrimRight(conn.BaseURL, "/") {
		return ""
	}
	cloudID, ok := strings.CutPrefix(apiURL, strings.TrimRight(conn.EffectiveAPIURL(), "/")+"/ex/jira/")
	if !ok || validateJiraCloudID(cloudID) != nil {
		return ""
	}
	return cloudID
}

// resolveEntityConfig resolves the canonical entity-source model of the
// effective config r. A nil r yields nil. These consumers read only the
// Jira connection and the provider-named connections, which do not depend
// on the configuration origin, so none is guessed from the runner.
func resolveEntityConfig(r config.ConfigReader) (*config.EntityConfig, error) {
	if r == nil {
		return nil, nil
	}
	pr, ok := r.(config.PerRepoConfigReader)
	if !ok {
		return nil, fmt.Errorf("tracker and Jira connection settings require a per-repo config.yaml")
	}
	ec, err := config.ResolveEntityConfig(pr, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid entity-source configuration: %w", err)
	}
	return ec, nil
}

// loadEntityConfig returns the canonical entity-source model of
// testConfigReader when non-nil, otherwise of the config.yaml under
// fullsendDir. It returns nil when neither is available.
func loadEntityConfig(fullsendDir string, testConfigReader config.PerRepoConfigReader) (*config.EntityConfig, error) {
	switch {
	case testConfigReader != nil:
		return resolveEntityConfig(testConfigReader)
	case fullsendDir != "":
		reader, err := config.LoadConfig(fullsendDir, config.LoadOpts{MissingOK: true})
		if err != nil {
			return nil, fmt.Errorf("loading config for tracker settings: %w", err)
		}
		return resolveEntityConfig(reader)
	}
	return nil, nil
}

// loadJiraConnection loads the effective entity-source model (see
// loadEntityConfig) and returns its validated Jira connection. There are no
// command-line or environment fallbacks for these settings.
func loadJiraConnection(fullsendDir string, testConfigReader config.PerRepoConfigReader) (config.ResolvedConnection, *config.EntityConfig, error) {
	ec, err := loadEntityConfig(fullsendDir, testConfigReader)
	if err != nil {
		return config.ResolvedConnection{}, nil, err
	}
	conn, err := lookupJiraConnFromModel(ec).get()
	if err != nil {
		if errors.Is(err, config.ErrJiraConnectionNotConfigured) {
			err = fmt.Errorf("%w (pass --fullsend-dir pointing at the directory containing it)", err)
		}
		return config.ResolvedConnection{}, nil, err
	}
	return conn, ec, nil
}

// lookupJiraConnFromModel returns the Jira connection of an already
// resolved model.
func lookupJiraConnFromModel(ec *config.EntityConfig) jiraConn {
	conn, err := ec.JiraConnection()
	return jiraConn{conn: conn, err: err}
}

// resolveIssueProject returns the --project value for the issues
// commands. For Jira an omitted --project defaults to the configured
// project (see config.EntityConfig.JiraCommandProject); every other
// tracker requires it.
func resolveIssueProject(trackerName, project, fullsendDir string, testConfigReader config.PerRepoConfigReader) (string, error) {
	if strings.TrimSpace(project) != "" {
		return project, nil
	}
	if trackerName != trackerJira {
		return "", fmt.Errorf("--project must not be empty for --tracker %s", trackerName)
	}
	_, ec, err := loadJiraConnection(fullsendDir, testConfigReader)
	if err == nil {
		project, err = ec.JiraCommandProject()
	}
	if err != nil {
		return "", fmt.Errorf("--project was omitted and no default Jira project is configured: %w", err)
	}
	return project, nil
}

// checkJiraIssueTarget refuses a Jira project that is not listed in the Jira
// connection's allowed_targets.projects. It guards cross-project issue
// creation and transitions. The default project (see resolveIssueProject)
// only supplies an omitted --project; it grants no destination by itself. A
// legacy tracker.jira block's primary project is listed because the
// translation adds it to allowed_targets.projects.
func checkJiraIssueTarget(project, fullsendDir string, testConfigReader config.PerRepoConfigReader) error {
	conn, _, err := loadJiraConnection(fullsendDir, testConfigReader)
	if err != nil {
		return err
	}
	return checkJiraTargetProject(conn, project)
}

// checkJiraTargetProject refuses a Jira project that is not listed in conn's
// allowed_targets.projects with an *issueTargetDeniedError. Jira project keys
// are case-insensitive, so the comparison is too.
func checkJiraTargetProject(conn config.ResolvedConnection, project string) error {
	for _, allowed := range conn.AllowedTargets.Projects {
		if strings.EqualFold(project, allowed) {
			return nil
		}
	}
	return issueTargetDenied("Jira project %q is not allowed: add the project to %s",
		project, allowedTargetsSetting(trackerJira, conn)+".projects")
}

// resolveGitLabTrackerToken returns a GitLab token from the explicit
// override or GITLAB_TOKEN environment variable.
func resolveGitLabTrackerToken(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	return resolveGitLabToken()
}
