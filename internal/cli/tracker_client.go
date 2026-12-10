package cli

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/fullsend-ai/fullsend/internal/config"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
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
		// GitLab labels that differ only by case are distinct labels.
		return tracker.NewForgeClient(fc).WithExactLabels(), nil

	default:
		return nil, fmt.Errorf("unsupported tracker %q: use %q, %q, or %q", trackerName, trackerGitHub, trackerGitLab, trackerJira)
	}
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
	}, creds, jiraScopedTestOptions...)
	if err != nil {
		return nil, fmt.Errorf("creating Jira client: %w", err)
	}
	tc, err := tracker.NewJiraClient(jc, conn.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("creating Jira tracker client: %w", err)
	}
	return tc, nil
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

// expectJiraSiteFlag is the flag through which a caller asserts the Jira site
// the issues commands must reach.
const expectJiraSiteFlag = "expect-jira-site"

// expectJiraSiteFlagUsage is the usage text of --expect-jira-site.
const expectJiraSiteFlagUsage = "Jira site URL the resolved Jira connection must use, e.g. https://acme.atlassian.net (Jira only). It is compared with connections.jira.base_url (or tracker.jira.base_url), not api_url, and a different site fails before any request is sent. It never selects the site or the credentials"

// expectJiraSiteHelp is the help paragraph of the commands that take
// --expect-jira-site.
const expectJiraSiteHelp = `

--expect-jira-site asserts the Jira site the caller intends to reach. It
is compared with the resolved Jira connection's base_url, never api_url,
so a custom API gateway keeps working. Scheme and host case, a default
:443 port, and trailing slashes are ignored. A different site fails with
an error naming both sites before any request is sent. The flag never
selects the site, the connection, or the credentials, and is rejected for
GitHub and GitLab. Without it, the configured site is used unchecked.`

// expectJiraSiteValue is the pflag.Value behind --expect-jira-site. It
// rejects an explicitly supplied empty value while the flags are parsed, so
// an omitted flag (target stays "", no assertion) cannot be confused with
// `--expect-jira-site ""`, typically an unset shell variable that would
// otherwise silently disable the check. Parsing fails before any command
// resolves configuration or builds a client, so nothing is sent.
type expectJiraSiteValue struct{ target *string }

func (v expectJiraSiteValue) String() string {
	if v.target == nil {
		return ""
	}
	return *v.target
}

func (v expectJiraSiteValue) Set(s string) error {
	if s == "" {
		return errors.New("must not be empty (is the variable it is read from unset?); omit the flag to skip the check")
	}
	*v.target = s
	return nil
}

func (expectJiraSiteValue) Type() string { return "string" }

var _ pflag.Value = expectJiraSiteValue{}

// addExpectJiraSiteFlag registers --expect-jira-site on cmd.
func addExpectJiraSiteFlag(cmd *cobra.Command, target *string) {
	cmd.Flags().Var(expectJiraSiteValue{target: target}, expectJiraSiteFlag, expectJiraSiteFlagUsage)
}

// checkExpectedJiraSite enforces an --expect-jira-site assertion. It is a
// no-op when expected is empty. Otherwise the tracker must be Jira, and the
// site of the effective Jira connection (its base_url, never the api_url
// gateway) must equal expected once both are normalized with
// normalizeJiraSiteURL. The connection is resolved from fullsendDir (or
// testConfigReader) exactly as the commands resolve it, so the assertion
// only confirms the configured site: it never selects a site, a connection,
// or credentials. It reads only configuration, so callers run it before
// building a client and a mismatch sends no request (no cloud-ID discovery,
// authentication, or provider call).
func checkExpectedJiraSite(trackerFlag, expected, fullsendDir string, testConfigReader config.PerRepoConfigReader) error {
	if expected == "" {
		return nil
	}
	trackerName, err := resolveTracker(trackerFlag, fullsendDir, testConfigReader)
	if err != nil {
		return err
	}
	if trackerName != trackerJira {
		return fmt.Errorf("--%s is only supported with --tracker jira", expectJiraSiteFlag)
	}
	want, ok := normalizeJiraSiteURL(expected)
	if !ok {
		// The raw value is left out of the error: it may embed credentials.
		return fmt.Errorf("--%s must be an https URL without credentials, query, or fragment (e.g. https://acme.atlassian.net)", expectJiraSiteFlag)
	}
	conn, _, err := loadJiraConnection(fullsendDir, testConfigReader)
	if err != nil {
		return err
	}
	setting := jiraBaseURLSetting(conn)
	got, ok := normalizeJiraSiteURL(conn.BaseURL)
	if !ok {
		return fmt.Errorf("%s must be an https URL without credentials, query, or fragment", setting)
	}
	if got != want {
		return fmt.Errorf("Jira site mismatch: --%s is %s but %s resolves to %s; no request was sent (point %s at the expected site, or pass the site this configuration is meant to reach)",
			expectJiraSiteFlag, want, setting, got, setting)
	}
	return nil
}

// jiraBaseURLSetting names the config setting conn's base_url came from.
func jiraBaseURLSetting(conn config.ResolvedConnection) string {
	if conn.Origin == config.EntryTranslated {
		return "tracker.jira.base_url"
	}
	name := conn.Name
	if name == "" {
		name = trackerJira
	}
	return "connections." + name + ".base_url"
}

// normalizeJiraSiteURL returns the canonical form of a Jira site URL, and
// false when raw is not an https URL without credentials, query, or fragment
// (the forms a Jira base_url accepts). The scheme and host are lowercased,
// the default port 443 is dropped, and trailing slashes are removed from the
// path, so equivalent spellings of one site compare equal. The path (a Jira
// Data Center context path) keeps its case. The result never carries
// credentials, so it is safe to print.
func normalizeJiraSiteURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Host), ":443")
	return "https://" + host + strings.TrimRight(u.EscapedPath(), "/"), true
}

// resolveGitLabTrackerToken returns a GitLab token from the explicit
// override or GITLAB_TOKEN environment variable.
func resolveGitLabTrackerToken(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	return resolveGitLabToken()
}
