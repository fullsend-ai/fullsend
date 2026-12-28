package cli

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// IssueTargetDeniedExitCode is the process exit code used when an issue
// destination is not allowed: either the selected connection's
// allowed_targets does not list it, or the tracker itself refused the
// create (HTTP 403). "issues get" and "issues list-components" also use
// it when Jira refuses a read with HTTP 403. It differs from 1 (any
// other error), StaleHeadExitCode, and TransitionAmbiguousExitCode so a
// script can tell a denied destination apart from validation,
// credential, API, and transport failures without parsing the message.
const IssueTargetDeniedExitCode = 12

// errIssueTargetDenied is the stable sentinel for a denied issue
// destination. Every *issueTargetDeniedError matches it with errors.Is,
// whether the denial came from local policy or from the tracker; only the
// message text differs.
var errIssueTargetDenied = errors.New("issue target denied")

// issueTargetDeniedError reports a denied issue destination. It matches
// errIssueTargetDenied, carries IssueTargetDeniedExitCode through the
// ExitCode() hook in main.go, and, for a tracker refusal, keeps the
// tracker's error in its chain.
type issueTargetDeniedError struct {
	msg string
	err error
}

func (e *issueTargetDeniedError) Error() string { return e.msg }

// Unwrap returns errIssueTargetDenied and, for a tracker refusal, the
// tracker's error.
func (e *issueTargetDeniedError) Unwrap() []error {
	if e.err == nil {
		return []error{errIssueTargetDenied}
	}
	return []error{errIssueTargetDenied, e.err}
}

// ExitCode returns IssueTargetDeniedExitCode.
func (e *issueTargetDeniedError) ExitCode() int { return IssueTargetDeniedExitCode }

// issueTargetDenied returns a local policy denial with the given message.
func issueTargetDenied(format string, args ...any) error {
	return &issueTargetDeniedError{msg: fmt.Sprintf(format, args...)}
}

// trackerDisplayName returns the human name of a --tracker value.
func trackerDisplayName(trackerName string) string {
	switch trackerName {
	case trackerGitHub:
		return "GitHub"
	case trackerGitLab:
		return "GitLab"
	case trackerJira:
		return "Jira"
	}
	return trackerName
}

// issueCreateRefused wraps a tracker's refusal of a create (forge.ErrForbidden,
// which the GitHub, GitLab, and Jira clients return for a non-rate-limit
// HTTP 403) in an *issueTargetDeniedError that keeps err in its chain.
// Callers pass only errors satisfying forge.IsForbidden; not found and
// every other failure stay ordinary errors.
func issueCreateRefused(trackerName, project string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("%s refused to create an issue in %q: %v", trackerDisplayName(trackerName), project, err),
		err: err,
	}
}

// jiraReadRefused wraps Jira's refusal of a read (forge.ErrForbidden, which
// the Jira client returns for HTTP 403) in an *issueTargetDeniedError that
// keeps err in its chain, so the read commands exit with
// IssueTargetDeniedExitCode. action describes the refused read, such as
// "read issue PROJ-5". Callers pass only errors satisfying
// forge.IsForbidden; not found and every other failure stay ordinary
// errors.
func jiraReadRefused(action string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("Jira refused to %s: %v", action, err),
		err: err,
	}
}

// selectIssueConnection returns the connection that issues create uses for
// trackerName from the effective entity-source model ec: the connection
// named name when set, otherwise the connection named after the tracker
// (declared explicitly or translated from the legacy tracker.<provider>
// block). The zero value means no connection is configured, which grants
// no destination beyond the source repository. An unknown name, or a
// connection whose kind does not match trackerName, is an ordinary error,
// never a denial. Only connections.jira carries the FULLSEND_JIRA_*
// credentials, so a Jira connection under another name is refused.
func selectIssueConnection(ec *config.EntityConfig, trackerName, name string) (config.ResolvedConnection, error) {
	if name == "" {
		if ec != nil {
			if conn, ok := ec.Connections[trackerName]; ok && conn.Kind == trackerName {
				return conn, nil
			}
		}
		return config.ResolvedConnection{}, nil
	}
	if ec == nil {
		return config.ResolvedConnection{}, fmt.Errorf("--connection %q requires --fullsend-dir pointing at the directory containing the config.yaml that declares it", name)
	}
	conn, ok := ec.Connections[name]
	if !ok {
		return config.ResolvedConnection{}, fmt.Errorf("--connection %q: no connection with that name in the effective config", name)
	}
	if conn.Kind != trackerName {
		return config.ResolvedConnection{}, fmt.Errorf("--connection %q has kind %q, which does not match --tracker %s", name, conn.Kind, trackerName)
	}
	if trackerName == trackerJira && name != config.ConnectionKindJira {
		return config.ResolvedConnection{}, fmt.Errorf("--connection %q: only connections.jira uses the FULLSEND_JIRA_* credentials; rename the connection to jira", name)
	}
	return conn, nil
}

// allowedTargetsSetting names the config setting that holds conn's
// allowed_targets, for error messages: the legacy tracker block for a
// translated connection, otherwise the connections entry.
func allowedTargetsSetting(trackerName string, conn config.ResolvedConnection) string {
	if conn.Origin == config.EntryTranslated {
		return "tracker." + trackerName + ".allowed_targets"
	}
	name := conn.Name
	if name == "" {
		name = trackerName
	}
	return "connections." + name + ".allowed_targets"
}

// validForgeProject reports whether project is a GitHub owner/repo or a
// GitLab full project path (namespace segments then the project), with no
// empty, "." or ".." segment.
func validForgeProject(trackerName, project string) bool {
	segments := strings.Split(project, "/")
	if len(segments) < 2 || (trackerName == trackerGitHub && len(segments) != 2) {
		return false
	}
	for _, s := range segments {
		if s == "" || s == "." || s == ".." || strings.TrimSpace(s) != s {
			return false
		}
	}
	return true
}

// checkForgeIssueTarget refuses a GitHub or GitLab destination that conn's
// allowed_targets does not admit. The source repository (see
// issueSourceRepository) is always allowed. GitHub admits a listed repo or
// any repo of a listed org; GitLab admits a listed project path or any
// project in a listed group or its subgroups, matched on path-segment
// boundaries. GitHub and GitLab paths are case-insensitive, so the
// comparison is too. A malformed project is an ordinary error, never a
// denial.
func checkForgeIssueTarget(trackerName string, conn config.ResolvedConnection, project string) error {
	if !validForgeProject(trackerName, project) {
		if trackerName == trackerGitHub {
			return fmt.Errorf("--project %q must be owner/repo for --tracker github", project)
		}
		return fmt.Errorf("--project %q must be a full project path (group/project) for --tracker gitlab", project)
	}
	if source := issueSourceRepository(trackerName, conn); source != "" && strings.EqualFold(project, source) {
		return nil
	}
	targets := conn.AllowedTargets
	for _, repo := range targets.Repos {
		if strings.EqualFold(project, repo) {
			return nil
		}
	}
	lower := strings.ToLower(project)
	switch trackerName {
	case trackerGitHub:
		owner := project[:strings.Index(project, "/")]
		for _, org := range targets.Orgs {
			if strings.EqualFold(owner, org) {
				return nil
			}
		}
		return issueTargetDenied("GitHub repository %q is not allowed: add it to %s.repos, or its owner to %s.orgs",
			project, allowedTargetsSetting(trackerName, conn), allowedTargetsSetting(trackerName, conn))
	case trackerGitLab:
		for _, group := range targets.Groups {
			if strings.HasPrefix(lower, strings.ToLower(group)+"/") {
				return nil
			}
		}
		return issueTargetDenied("GitLab project %q is not allowed: add it to %s.repos, or a group containing it to %s.groups",
			project, allowedTargetsSetting(trackerName, conn), allowedTargetsSetting(trackerName, conn))
	}
	return fmt.Errorf("unsupported tracker %q", trackerName)
}

// issueSourceRepository returns the repository the command runs for, which
// is implicitly allowed as an issue destination: GITHUB_REPOSITORY for
// GitHub and CI_PROJECT_PATH for GitLab, both set by the CI runner. It
// returns "" when unset, or when the instance the client will talk to is not
// the runner's (GITHUB_SERVER_URL, default https://github.com, or
// CI_SERVER_URL), because a repository of the same name on another host is
// not the source repository. The client's instance is conn.BaseURL when set
// and otherwise the client's environment fallbacks (see
// githubClientTargetsServer and gitlabClientTargetsServer). When the
// instance identity cannot be established the exemption is denied.
func issueSourceRepository(trackerName string, conn config.ResolvedConnection) string {
	var repo string
	var sameInstance bool
	switch trackerName {
	case trackerGitHub:
		server := os.Getenv("GITHUB_SERVER_URL")
		if strings.TrimSpace(server) == "" {
			server = repos.DefaultGitHubURL
		}
		repo = os.Getenv("GITHUB_REPOSITORY")
		sameInstance = githubClientTargetsServer(conn.BaseURL, server)
	case trackerGitLab:
		repo = os.Getenv("CI_PROJECT_PATH")
		sameInstance = gitlabClientTargetsServer(conn.BaseURL, os.Getenv("CI_SERVER_URL"))
	default:
		return ""
	}
	repo = strings.TrimSpace(repo)
	if repo == "" || !sameInstance {
		return ""
	}
	return repo
}

// githubClientTargetsServer reports whether the GitHub client built for a
// connection with baseURL talks to the GitHub instance at server. A
// non-empty baseURL selects the instance explicitly. An empty one keeps the
// client's GITHUB_API_URL fallback (default https://api.github.com), which
// must be the REST API of server.
func githubClientTargetsServer(baseURL, server string) bool {
	server = normalizeInstanceURL(server)
	if baseURL != "" {
		return normalizeInstanceURL(baseURL) == server
	}
	api := strings.TrimSpace(os.Getenv("GITHUB_API_URL"))
	if api == "" {
		api = "https://api.github.com"
	}
	return githubAPIURLForServer(server, normalizeInstanceURL(api)) != ""
}

// gitlabClientTargetsServer reports whether the GitLab client built for a
// connection with baseURL talks to the GitLab instance at server (the
// runner's CI_SERVER_URL). The client's URL is resolved with
// gl.ResolveBaseURL, the same precedence newForgeClient uses. An unset
// server means the runner's instance is unknown, so it is never matched.
func gitlabClientTargetsServer(baseURL, server string) bool {
	server = normalizeInstanceURL(server)
	if server == "" {
		return false
	}
	raw, _ := gl.ResolveBaseURL(baseURL)
	return normalizeInstanceURL(raw) == server
}

// normalizeInstanceURL lowercases an instance URL, drops trailing slashes,
// and drops an explicit default port (:443 for https, :80 for http), so
// equivalent spellings compare equal.
func normalizeInstanceURL(u string) string {
	u = strings.TrimRight(strings.ToLower(strings.TrimSpace(u)), "/")
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return u
	}
	if (parsed.Scheme == "https" && parsed.Port() == "443") || (parsed.Scheme == "http" && parsed.Port() == "80") {
		parsed.Host = parsed.Hostname()
		if strings.Contains(parsed.Host, ":") {
			parsed.Host = "[" + parsed.Host + "]"
		}
		return strings.TrimRight(parsed.String(), "/")
	}
	return u
}
