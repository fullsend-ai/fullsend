package cli

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
)

// fromURLFlagUsage is the --from-url usage string shared by the issues
// subcommands that address one existing issue.
const fromURLFlagUsage = "web URL of the issue to act on (GitHub, GitLab or Jira browse URL on the configured instance); replaces --tracker, --project and --number, which may still be passed if they agree with it"

// gitLabDefaultURL is the instance the GitLab client talks to when no
// connection base_url or GitLab URL environment variable is set.
const gitLabDefaultURL = "https://gitlab.com"

// Entity kinds a --from-url can name.
const (
	urlKindIssue        = "issue"
	urlKindPullRequest  = "pull request"
	urlKindMergeRequest = "merge request"
)

// fromURLHelp returns the --from-url paragraph of a subcommand's long help.
// allowPullRequests matches issueURLOptions.allowPullRequests.
func fromURLHelp(allowPullRequests bool) string {
	return fromURLHelpFor(allowPullRequests, false)
}

// fromURLHelpFor is fromURLHelp for a subcommand that may also accept GitLab
// merge requests; allowMergeRequests matches
// issueURLOptions.allowMergeRequests.
func fromURLHelpFor(allowPullRequests, allowMergeRequests bool) string {
	kinds := "A GitHub pull request or GitLab merge request URL sends no request and\nexits with status 14."
	switch {
	case allowPullRequests && allowMergeRequests:
		kinds = "A GitHub pull request URL (https://host/owner/repo/pull/N) is accepted,\nbecause GitHub's issue endpoints share its number. A GitLab merge request\nURL (https://host/group[/subgroup...]/project/-/merge_requests/N) is\naccepted and addresses the merge request, never an issue with the same\nnumber."
	case allowPullRequests:
		kinds = "A GitHub pull request URL (https://host/owner/repo/pull/N) is accepted,\nbecause GitHub's issue endpoints share its number; a GitLab merge request\nURL sends no request and exits with status 14."
	}
	return `

--from-url addresses the issue by its web URL instead of --tracker,
--project and --number: a GitHub issue (https://host/owner/repo/issues/N),
a GitLab issue (https://host/group[/subgroup...]/project/-/issues/N or
-/work_items/N) or a Jira browse URL ({base_url}/browse/PROJ-N). The URL
must be on the configured instance: for Jira the site in
connections.jira.base_url (or tracker.jira.base_url), while requests still
go through the configured api_url; for GitHub and GitLab the instance the
command's client talks to. A URL on any other instance sends no request and
exits with status 12. --tracker, --project and --number may still be
passed, but must agree with the URL. ` + kinds
}

// issueURLOptions describes how one issues subcommand resolves --from-url.
type issueURLOptions struct {
	// command is the subcommand name, for messages.
	command string
	// fullsendDir and reader locate the effective config, as for the
	// command's own --fullsend-dir and test config reader.
	fullsendDir string
	reader      config.PerRepoConfigReader
	// useConnection reports that the command's GitHub or GitLab client is
	// built from a connection's base_url (connection names it; "" selects
	// the connection named after the tracker). Otherwise the client uses
	// only the environment fallbacks, so the URL is checked against those.
	useConnection bool
	connection    string
	// allowPullRequests reports that the command works on a GitHub pull
	// request through the issue endpoints, which share its number.
	allowPullRequests bool
	// allowMergeRequests reports that the command can act on a GitLab
	// merge request. GitLab addresses merge requests apart from issues, so
	// the resolved target reports mergeRequest and the command must use
	// the merge request endpoints.
	allowMergeRequests bool
}

// issueTargetFlags are the explicit target flags of an issues subcommand.
type issueTargetFlags struct {
	tracker string
	project string
	number  int
	// mergeRequest reports that number is a GitLab merge request IID, not
	// an issue number. As an explicit flag it asks for a merge request;
	// after resolution it is set when the URL names one.
	mergeRequest bool
}

// addFromURLFlag registers --from-url on cmd and makes either it or
// --number required.
func addFromURLFlag(cmd *cobra.Command, target *string) {
	cmd.Flags().StringVar(target, "from-url", "", fromURLFlagUsage)
	cmd.MarkFlagsOneRequired("number", "from-url")
	// An explicit --number 0 (or negative) is indistinguishable from an
	// omitted --number once parsed, so the URL's number would silently
	// replace it. Reject it here, where Changed is known, with the same
	// error the commands give without --from-url.
	//
	// MarkFlagsOneRequired would report an omitted --number as "at least
	// one of the flags in the group [number from-url] is required"; keep the
	// wording that MarkFlagRequired("number") produced before --from-url
	// existed, for callers that match the message.
	prev := cmd.PreRunE
	cmd.PreRunE = func(c *cobra.Command, args []string) error {
		if !c.Flags().Changed("number") && !c.Flags().Changed("from-url") {
			return fmt.Errorf(`required flag(s) "number" not set`)
		}
		if c.Flags().Changed("number") && c.Flags().Changed("from-url") {
			if n, err := c.Flags().GetInt("number"); err == nil && n <= 0 {
				return fmt.Errorf("--number must be a positive integer, got %d", n)
			}
		}
		if prev != nil {
			return prev(c, args)
		}
		return nil
	}
}

// applyIssueFromURL resolves fromURL (when set) and returns the target it
// names merged with the explicit flags. An empty fromURL returns flags
// unchanged, so the command behaves exactly as without the flag.
//
// The URL's shape selects the tracker: /browse/KEY-N is Jira,
// .../-/issues/N (or -/work_items/N or -/merge_requests/N) is GitLab and
// /owner/repo/issues/N (or /pull/N) is GitHub; --tracker, when set, must
// agree. The URL must then belong to the instance the command's client
// talks to: the Jira connection's base_url (requests still go through its
// configured API gateway), or the GitHub or GitLab instance named by the
// connection's base_url or the client's environment fallbacks. A URL on
// another instance is refused as a denied target (exit status 12) before
// any request is sent, so the same key or number is never addressed on
// the wrong instance. A pull or merge request the command cannot act on is
// refused with exit status 14 rather than being treated as an issue
// number. An explicit --project or --number that disagrees with the URL is
// an error. A GitLab merge request URL is accepted only when
// opts.allowMergeRequests is set, and then the result reports mergeRequest;
// an explicit mergeRequest flag requires the URL to name a merge request.
func applyIssueFromURL(opts issueURLOptions, fromURL string, flags issueTargetFlags) (issueTargetFlags, error) {
	if fromURL == "" {
		return flags, nil
	}
	resolved, kind, err := resolveIssueURL(opts, fromURL, flags.tracker)
	if err != nil {
		return flags, err
	}
	if (kind == urlKindMergeRequest && !opts.allowMergeRequests) || (kind == urlKindPullRequest && !opts.allowPullRequests) {
		return flags, &issueOperationUnsupportedError{
			msg: fmt.Sprintf("--from-url names a %s %s, which \"fullsend issues %s\" cannot act on; pass the URL of an issue",
				trackerDisplayName(resolved.tracker), kind, opts.command),
		}
	}
	if flags.mergeRequest && kind != urlKindMergeRequest {
		return flags, fmt.Errorf("--merge-request contradicts --from-url, which names a %s %s", trackerDisplayName(resolved.tracker), kind)
	}
	resolved.mergeRequest = kind == urlKindMergeRequest
	if p := strings.TrimSpace(flags.project); p != "" && !strings.EqualFold(p, resolved.project) {
		return flags, fmt.Errorf("--project %q contradicts --from-url, which names project %q", flags.project, resolved.project)
	}
	if flags.number != 0 && flags.number != resolved.number {
		return flags, fmt.Errorf("--number %d contradicts --from-url, which names number %d", flags.number, resolved.number)
	}
	return resolved, nil
}

// applyIssueFromURLFlags is applyIssueFromURL for a command's flag fields:
// it overwrites them with the resolved target.
func applyIssueFromURLFlags(opts issueURLOptions, fromURL string, trackerName, project *string, number *int) error {
	t, err := applyIssueFromURL(opts, fromURL, issueTargetFlags{tracker: *trackerName, project: *project, number: *number})
	if err != nil {
		return err
	}
	*trackerName, *project, *number = t.tracker, t.project, t.number
	return nil
}

// resolveIssueURL parses fromURL, checks it against the configured
// instance of its tracker, and returns the target and entity kind it
// names.
func resolveIssueURL(opts issueURLOptions, fromURL, trackerFlag string) (issueTargetFlags, string, error) {
	u, segments, err := parseIssueWebURL(fromURL)
	if err != nil {
		return issueTargetFlags{}, "", err
	}
	// Messages show the URL without its query and fragment, which can
	// carry anything.
	fromURL = displayIssueURL(u)
	trackerName := detectIssueURLTracker(segments)
	if trackerFlag != "" {
		flagTracker, err := validateTrackerName(trackerFlag)
		if err != nil {
			return issueTargetFlags{}, "", err
		}
		if trackerName != "" && trackerName != flagTracker {
			return issueTargetFlags{}, "", fmt.Errorf("--tracker %s contradicts --from-url, which is a %s URL", flagTracker, trackerDisplayName(trackerName))
		}
		trackerName = flagTracker
	}
	if trackerName == "" {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url %q is not a GitHub issue or pull request, GitLab issue or merge request, or Jira browse URL", fromURL)
	}

	switch trackerName {
	case trackerJira:
		return resolveJiraIssueURL(opts, u, fromURL)
	case trackerGitHub:
		return resolveGitHubIssueURL(opts, u, segments, fromURL)
	default:
		return resolveGitLabIssueURL(opts, u, fromURL)
	}
}

// parseIssueWebURL parses an absolute http(s) URL without credentials and
// returns its path segments. Query and fragment are ignored (a comment
// anchor still names the issue). A trailing slash is allowed; empty, "."
// and ".." segments and percent-encoded paths are not.
func parseIssueWebURL(raw string) (*url.URL, []string, error) {
	// The input is not echoed until it has parsed without credentials.
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("--from-url is not a valid URL")
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Opaque != "" {
		return nil, nil, fmt.Errorf("--from-url must be an absolute https URL")
	}
	if u.User != nil {
		return nil, nil, fmt.Errorf("--from-url must not contain credentials")
	}
	if strings.Contains(u.EscapedPath(), "%") {
		return nil, nil, fmt.Errorf("--from-url %q must not contain percent-encoded path characters", displayIssueURL(u))
	}
	segments, ok := splitURLPath(u.Path)
	if !ok || len(segments) == 0 {
		return nil, nil, fmt.Errorf("--from-url %q has a malformed path", displayIssueURL(u))
	}
	return u, segments, nil
}

// displayIssueURL returns u without credentials, query, or fragment, for
// messages.
func displayIssueURL(u *url.URL) string {
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// splitURLPath splits a URL path into segments, allowing one trailing
// slash. It reports false for an empty, "." or ".." segment.
func splitURLPath(p string) ([]string, bool) {
	p = strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
	if p == "" {
		return nil, true
	}
	segments := strings.Split(p, "/")
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return nil, false
		}
	}
	return segments, true
}

// detectIssueURLTracker returns the tracker whose issue URL shape segments
// has, or "" when none does.
func detectIssueURLTracker(segments []string) string {
	n := len(segments)
	switch {
	case n >= 2 && segments[n-2] == "browse":
		return trackerJira
	case gitLabSeparatorIndex(segments) >= 0:
		return trackerGitLab
	case n == 4 && (segments[2] == "issues" || segments[2] == "pull"):
		return trackerGitHub
	}
	return ""
}

// gitLabSeparatorIndex returns the index of GitLab's "-" path separator,
// or -1.
func gitLabSeparatorIndex(segments []string) int {
	for i, s := range segments {
		if s == "-" {
			return i
		}
	}
	return -1
}

// parseURLNumber parses a positive decimal issue number.
func parseURLNumber(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// instanceMismatch is the denial for a URL outside the configured
// instance.
func instanceMismatch(trackerName, rawURL, instance, setting string) error {
	if instance == "" {
		return issueTargetDenied("--from-url %q is not on the configured %s instance (%s)", rawURL, trackerDisplayName(trackerName), setting)
	}
	return issueTargetDenied("--from-url %q is not on the configured %s instance %s (%s)", rawURL, trackerDisplayName(trackerName), instance, setting)
}

// stripInstancePath reports whether u is on the instance at instanceURL
// (same scheme, host and effective port, and under its path) and returns
// u's path segments below the instance path. The path is compared exactly
// (case-sensitively); only the scheme and host ignore case.
func stripInstancePath(u *url.URL, instanceURL string) ([]string, bool) {
	inst, err := url.Parse(strings.TrimSpace(instanceURL))
	if err != nil || inst.Host == "" || !sameOrigin(u, inst) {
		return nil, false
	}
	root, ok := splitURLPath(inst.Path)
	if !ok {
		return nil, false
	}
	segments, _ := splitURLPath(u.Path)
	if len(segments) < len(root) {
		return nil, false
	}
	for i, s := range root {
		// URL paths are case-sensitive, unlike the scheme and host.
		if segments[i] != s {
			return nil, false
		}
	}
	return segments[len(root):], true
}

// sameOrigin reports whether a and b have the same scheme, host and
// effective port.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

// effectivePort returns u's port, defaulting from its scheme.
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return "443"
}

// webServerURL returns scheme://host of u, lowercased, without a default
// port.
func webServerURL(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Host), ":"+effectivePort(&url.URL{Scheme: u.Scheme}))
	return strings.ToLower(u.Scheme) + "://" + host
}

// resolveJiraIssueURL resolves a Jira browse URL, {base_url}/browse/KEY-N,
// against the Jira connection's site.
func resolveJiraIssueURL(opts issueURLOptions, u *url.URL, raw string) (issueTargetFlags, string, error) {
	conn, _, err := loadJiraConnection(opts.fullsendDir, opts.reader)
	if err != nil {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url names a Jira issue: %w", err)
	}
	rest, ok := stripInstancePath(u, conn.BaseURL)
	if !ok {
		return issueTargetFlags{}, "", instanceMismatch(trackerJira, raw, conn.BaseURL, connectionURLSetting(trackerJira, conn))
	}
	if len(rest) != 2 || rest[0] != "browse" {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url %q is not a Jira browse URL ({base_url}/browse/PROJ-123)", raw)
	}
	project, number, err := parseIssueKey(rest[1])
	if err != nil {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url: %w", err)
	}
	return issueTargetFlags{tracker: trackerJira, project: project, number: number}, urlKindIssue, nil
}

// resolveGitHubIssueURL resolves https://host/owner/repo/issues/N or
// /pull/N against the GitHub instance the command's client talks to.
func resolveGitHubIssueURL(opts issueURLOptions, u *url.URL, segments []string, raw string) (issueTargetFlags, string, error) {
	baseURL, setting, err := issueURLConnectionBaseURL(opts, trackerGitHub)
	if err != nil {
		return issueTargetFlags{}, "", err
	}
	if !githubClientTargetsServer(baseURL, webServerURL(u)) {
		return issueTargetFlags{}, "", instanceMismatch(trackerGitHub, raw, baseURL, setting)
	}
	if len(segments) != 4 || (segments[2] != "issues" && segments[2] != "pull") {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url %q is not a GitHub issue or pull request URL (https://host/owner/repo/issues/123)", raw)
	}
	number, ok := parseURLNumber(segments[3])
	if !ok {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url %q does not end in a positive issue number", raw)
	}
	kind := urlKindIssue
	if segments[2] == "pull" {
		kind = urlKindPullRequest
	}
	project := segments[0] + "/" + segments[1]
	return issueTargetFlags{tracker: trackerGitHub, project: project, number: number}, kind, nil
}

// resolveGitLabIssueURL resolves {instance}/group[/subgroup...]/project/-/issues/N,
// -/work_items/N or -/merge_requests/N against the GitLab instance the
// command's client talks to. GitLab now shows issues, and returns their API
// web_url, as -/work_items/N, which names the same issue as -/issues/N.
func resolveGitLabIssueURL(opts issueURLOptions, u *url.URL, raw string) (issueTargetFlags, string, error) {
	baseURL, setting, err := issueURLConnectionBaseURL(opts, trackerGitLab)
	if err != nil {
		return issueTargetFlags{}, "", err
	}
	// The instance is resolved exactly as newForgeClient resolves it.
	instance, source := gl.ResolveBaseURL(baseURL)
	switch {
	case instance == "":
		instance, setting = gitLabDefaultURL, "the default GitLab instance"
	case source != gl.ConfiguredURLSource:
		setting = source
	}
	rest, ok := stripInstancePath(u, instance)
	if !ok {
		return issueTargetFlags{}, "", instanceMismatch(trackerGitLab, raw, instance, setting)
	}
	sep := gitLabSeparatorIndex(rest)
	if sep < 2 || len(rest) != sep+3 || (rest[sep+1] != "issues" && rest[sep+1] != "work_items" && rest[sep+1] != "merge_requests") {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url %q is not a GitLab issue or merge request URL (https://host/group/project/-/issues/123 or -/work_items/123)", raw)
	}
	number, ok := parseURLNumber(rest[sep+2])
	if !ok {
		return issueTargetFlags{}, "", fmt.Errorf("--from-url %q does not end in a positive issue number", raw)
	}
	kind := urlKindIssue
	if rest[sep+1] == "merge_requests" {
		kind = urlKindMergeRequest
	}
	project := strings.Join(rest[:sep], "/")
	return issueTargetFlags{tracker: trackerGitLab, project: project, number: number}, kind, nil
}

// issueURLConnectionBaseURL returns the base URL the command builds its
// GitHub or GitLab client with ("" for the environment fallbacks), and the
// setting that supplies it, for messages.
func issueURLConnectionBaseURL(opts issueURLOptions, trackerName string) (string, string, error) {
	envSetting := "GITHUB_SERVER_URL/GITHUB_API_URL"
	if trackerName == trackerGitLab {
		envSetting = strings.Join(gl.URLEnvVars, "/")
	}
	if !opts.useConnection {
		return "", envSetting, nil
	}
	ec, err := loadEntityConfig(opts.fullsendDir, opts.reader)
	if err != nil {
		return "", "", err
	}
	conn, err := selectIssueConnection(ec, trackerName, opts.connection)
	if err != nil {
		return "", "", err
	}
	if conn.BaseURL == "" {
		return "", envSetting, nil
	}
	return conn.BaseURL, connectionURLSetting(trackerName, conn), nil
}

// connectionURLSetting names the config setting holding conn's base_url.
func connectionURLSetting(trackerName string, conn config.ResolvedConnection) string {
	if conn.Origin == config.EntryTranslated {
		return "tracker." + trackerName + ".base_url"
	}
	name := conn.Name
	if name == "" {
		name = trackerName
	}
	return "connections." + name + ".base_url"
}
