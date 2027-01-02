package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/marker"
	"github.com/fullsend-ai/fullsend/internal/statuscomment"
	"github.com/fullsend-ai/fullsend/internal/sticky"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// knownTrackers is the set of recognized --tracker values. Used for
// early validation so a typo or case mismatch produces a clear error
// before reaching newConfiguredTrackerClient.
var knownTrackers = []string{trackerGitHub, trackerGitLab, trackerJira}

// Usage strings shared by the issues subcommands.
const (
	projectFlagUsage     = "project identifier: owner/repo (GitHub/GitLab, required) or project key (Jira, default: tracker.jira.project, or the one project of the Jira sources on connections.jira)"
	tokenFlagUsage       = "API token for GitHub/GitLab (default: env var per tracker; not accepted for Jira, which reads $FULLSEND_JIRA_TOKEN or $FULLSEND_JIRA_CLIENT_ID/$FULLSEND_JIRA_CLIENT_SECRET)"
	fullsendDirFlagUsage = "path to .fullsend config directory (sources a default --tracker and, for Jira, the connections.jira or tracker.jira connection settings from its config.yaml)"
)

func newIssuesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "issues",
		Short: "Read and write issue content across trackers",
		Long: `Commands for reading and writing issue content (title, body,
comments, labels) across GitHub, GitLab, and Jira.

Use --tracker to select the tracker backend. For GitHub and GitLab,
--project is "owner/repo". For Jira, --project is the project key
(e.g. "PROJ") and the issue is addressed as PROJ-<number>.

--tracker is required unless a default is supplied via config: set
"tracker: {jira: {...}}" (or github/gitlab), or declare exactly one of
connections.github, connections.gitlab, or connections.jira, in config.yaml
and pass --fullsend-dir pointing at the directory containing it.

Jira connection settings come only from connections.jira (or the legacy
tracker.jira) in that config.yaml: base_url and optional api_url. The
default --project is tracker.jira.project, or the one project of the Jira
entity sources on connections.jira. Credentials come from the FULLSEND_JIRA_TOKEN environment
variable and, for a bot user, FULLSEND_JIRA_EMAIL, or from a service
account's OAuth 2.0 client credentials in FULLSEND_JIRA_CLIENT_ID and
FULLSEND_JIRA_CLIENT_SECRET.`,
	}
	cmd.AddCommand(newIssuesGetCmd())
	cmd.AddCommand(newIssuesFindDuplicatesCmd())
	cmd.AddCommand(newIssuesCreateCmd())
	cmd.AddCommand(newIssuesMoveCmd())
	cmd.AddCommand(newIssuesPostCommentCmd())
	cmd.AddCommand(newIssuesLinkCmd())
	cmd.AddCommand(newIssuesTransitionCmd())
	cmd.AddCommand(newIssuesAddLabelCmd())
	cmd.AddCommand(newIssuesRemoveLabelCmd())
	cmd.AddCommand(newIssuesListComponentsCmd())
	cmd.AddCommand(newIssuesAddComponentCmd())
	cmd.AddCommand(newIssuesRemoveComponentCmd())
	cmd.AddCommand(newIssuesGetFieldsCmd())
	cmd.AddCommand(newIssuesSetFieldsCmd())
	return cmd
}

// issueGetResult is the JSON output of "fullsend issues get".
type issueGetResult struct {
	Number    int      `json:"number"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	URL       string   `json:"url"`
	Labels    []string `json:"labels"`
	IssueType string   `json:"issue_type,omitempty"`
	// Components holds the names of the issue's project components (Jira
	// only). It is a pointer so a Jira issue without components still
	// emits [], while GitHub and GitLab output omits the field.
	Components *[]string `json:"components,omitempty"`
	// CustomFields holds the --fields requested by the caller (Jira only).
	// Every requested ID is present; a field the issue doesn't have, or
	// whose value is unset, is emitted as null.
	CustomFields map[string]json.RawMessage `json:"custom_fields,omitempty"`
	Comments     []issueCommentGetResult    `json:"comments"`

	// The fields below extend the output additively; every key above
	// keeps its meaning. A field the tracker does not report is null (or
	// omitted, for issue_type and components) and named in
	// UnavailableFields, so null there never means "none".

	// Key is the Jira issue key as Jira reports it (Jira only).
	Key string `json:"key,omitempty"`
	// Project is the project the issue belongs to: the Jira project key
	// Jira reports (which can differ from --project after a move), or the
	// GitHub/GitLab owner/repo the issue was read from.
	Project string `json:"project"`
	// State is "open" or "closed" (Jira: closed when the status category
	// is done).
	State *string `json:"state"`
	// Status is the Jira workflow status name; GitHub and GitLab have none.
	Status    *string            `json:"status"`
	CreatedAt *string            `json:"created_at"`
	UpdatedAt *string            `json:"updated_at"`
	Reporter  *issuePersonResult `json:"reporter"`
	// Assignees is [] when the issue is unassigned.
	Assignees []issuePersonResult `json:"assignees"`
	// Parent is null when the issue has no parent (Jira) or the tracker
	// does not report parents (GitHub, GitLab: see UnavailableFields).
	Parent *issueRefResult `json:"parent"`
	// Links is [] when a Jira issue has no links, and null when the
	// tracker does not report typed links (GitHub, GitLab).
	Links []issueLinkResult `json:"links"`
	// UnavailableFields names the fields this tracker does not report.
	UnavailableFields []string `json:"unavailable_fields"`
	// BodyTruncated reports that --max-body-chars clipped Body.
	BodyTruncated bool `json:"body_truncated"`
	// CommentsTotal is the number of comments read from the tracker, or
	// the issue's comment count when --max-comments read the newest ones
	// of an over-long listing directly.
	CommentsTotal int `json:"comments_total"`
	// CommentsOmitted is the number of oldest comments --max-comments
	// left out of Comments.
	CommentsOmitted int `json:"comments_omitted"`
	// CommentsComplete reports that the tracker listing was read to the
	// end; false when the tracker's pagination cap stopped it (Jira) and
	// the newest-comments fallback did not retrieve every comment.
	CommentsComplete bool `json:"comments_complete"`
	// CommentsTruncated is true when Comments lacks any comment on the
	// issue: CommentsOmitted > 0 or !CommentsComplete.
	CommentsTruncated bool `json:"comments_truncated"`
}

type issueCommentGetResult struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	HTMLURL   string `json:"html_url,omitempty"`
	// Truncated reports that --max-comment-chars clipped Body.
	Truncated bool `json:"truncated"`
}

// issuePersonResult is an account in "fullsend issues get" output.
type issuePersonResult struct {
	// Name is the login (GitHub), username (GitLab), or display name (Jira).
	Name string `json:"name"`
	// AccountID is the stable Jira account ID (Jira only).
	AccountID string `json:"account_id,omitempty"`
}

// issueRefResult is another issue (a parent or link target) in
// "fullsend issues get" output.
type issueRefResult struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// issueLinkResult is a typed issue link in "fullsend issues get" output.
type issueLinkResult struct {
	// Type is the link type name (e.g. "Blocks").
	Type string `json:"type"`
	// Direction is "outward" (this issue blocks Key) or "inward" (Key
	// blocks this issue).
	Direction string `json:"direction"`
	// Relation describes the link from this issue's side (e.g. "blocks"
	// or "is blocked by").
	Relation string `json:"relation"`
	issueRefResult
}

// forgeUnavailableIssueFields are the "fullsend issues get" fields GitHub
// and GitLab do not report.
var forgeUnavailableIssueFields = []string{"issue_type", "components", "status", "parent", "links"}

// issuesGetConfig holds the flags and test overrides for "fullsend issues get".
type issuesGetConfig struct {
	trackerName string
	project     string
	number      int
	fromURL     string
	token       string
	fullsendDir string
	fields      []string

	// maxComments keeps only the newest maxComments comments (0: all).
	// maxBodyChars and maxCommentChars clip the issue body and each
	// comment body to that many characters (0: no limit).
	maxComments     int
	maxBodyChars    int
	maxCommentChars int

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client. Not set by CLI flag parsing.
	testClient       tracker.Client
	testWriter       io.Writer
	testErrWriter    io.Writer
	testConfigReader config.PerRepoConfigReader
}

func newIssuesGetCmd() *cobra.Command {
	var cfg issuesGetConfig

	cmd := &cobra.Command{
		Use:   "get",
		Short: "Read issue content from a tracker",
		Long: `Reads an issue's title, body, labels, and comments from the
specified tracker (GitHub, GitLab, or Jira) and prints them as JSON.

For GitHub/GitLab, --project is "owner/repo". For Jira, --project is
the Jira project key (e.g. "PROJ") and the issue number maps to
PROJ-<number>; it defaults to tracker.jira.project.

For Jira, the output always includes "issue_type" (e.g. "Bug",
"Story") and "components", the names of the issue's project components
([] when it has none). Pass --fields with comma-separated Jira custom field IDs
(e.g. "customfield_10875") to include those fields' raw values under
"custom_fields"; a requested field the issue does not have is emitted
as null. --fields is ignored, with a warning, for GitHub and GitLab.

The output also carries the issue's context: "project", "state" (open or
closed; for Jira, closed when the status category is done), "status"
(the Jira workflow status), "created_at" and "updated_at" (as the
tracker reports them), "reporter", "assignees", "parent", and "links"
(Jira typed links), plus "key" for Jira. A field the tracker does not
report is null and listed in "unavailable_fields": GitHub and GitLab
report no status, parent, or links.

Comments are listed oldest first. --max-comments keeps only the newest N
comments, still oldest first; --max-body-chars and --max-comment-chars
clip the issue body and each comment body to N characters. The output
reports what was left out: "body_truncated", each comment's
"truncated", "comments_total" (comments read), "comments_omitted"
(oldest comments dropped by --max-comments), "comments_complete" (false
when the tracker's pagination cap stopped the listing), and
"comments_truncated" (true when any comment on the issue is missing from
"comments"). Without these flags every comment is printed in full.

When Jira refuses a read of the issue or its comments with HTTP 403, the
command exits with status 12. Other failures, including a GitHub or
GitLab 403, exit with status 1.` + fromURLHelp(true),
		Example: `  # Read an issue's full context
  fullsend issues get --tracker github --project acme/widgets --number 42

  # Bounded context for an agent: newest 50 comments, clipped text
  fullsend issues get --tracker jira --fullsend-dir .fullsend --number 7 \
    --max-comments 50 --max-body-chars 20000 --max-comment-chars 4000`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesGet(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", projectFlagUsage)
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number (required unless --from-url is given)")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	cmd.Flags().StringSliceVar(&cfg.fields, "fields", nil, "comma-separated Jira custom field IDs to include under custom_fields (e.g. customfield_10875; Jira only)")
	cmd.Flags().IntVar(&cfg.maxComments, "max-comments", 0, "keep only the newest N comments, oldest first (0: all comments)")
	cmd.Flags().IntVar(&cfg.maxBodyChars, "max-body-chars", 0, "clip the issue body to N characters (0: no limit)")
	cmd.Flags().IntVar(&cfg.maxCommentChars, "max-comment-chars", 0, "clip each comment body to N characters (0: no limit)")
	addFromURLFlag(cmd, &cfg.fromURL)

	return cmd
}

func runIssuesGet(ctx context.Context, cfg *issuesGetConfig) error {
	if err := applyIssueFromURLFlags(issueURLOptions{
		command:           "get",
		fullsendDir:       cfg.fullsendDir,
		reader:            cfg.testConfigReader,
		allowPullRequests: true,
	}, cfg.fromURL, &cfg.trackerName, &cfg.project, &cfg.number); err != nil {
		return err
	}
	if cfg.number <= 0 {
		return fmt.Errorf("--number must be a positive integer, got %d", cfg.number)
	}
	fields, err := parseCustomFieldIDs(cfg.fields)
	if err != nil {
		return err
	}
	for _, f := range []struct {
		name  string
		value int
	}{{"--max-comments", cfg.maxComments}, {"--max-body-chars", cfg.maxBodyChars}, {"--max-comment-chars", cfg.maxCommentChars}} {
		if f.value < 0 {
			return fmt.Errorf("%s must not be negative, got %d", f.name, f.value)
		}
	}

	tc := cfg.testClient
	project := cfg.project
	if tc == nil || strings.TrimSpace(project) == "" {
		trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
		project, err = resolveIssueProject(trackerName, project, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
		if tc == nil {
			tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
			if err != nil {
				return err
			}
		}
	}

	// A Jira HTTP 403 on any read is a permission denial (exit code 12);
	// every other failure stays an ordinary error.
	_, isJira := tc.(*tracker.JiraClient)
	ref := issueRef(trackerJira, project, cfg.number)
	readErr := func(err error, action, prefix string) error {
		if isJira && forge.IsForbidden(err) {
			return jiraReadRefused(action, err)
		}
		return fmt.Errorf("%s: %w", prefix, err)
	}

	issue, err := tc.GetIssue(ctx, project, cfg.number)
	if err != nil {
		return readErr(err, "read issue "+ref, "getting issue")
	}

	// A tracker whose listing can stop at a page cap reports whether it
	// did; every other tracker either lists all comments or fails.
	var comments []tracker.Comment
	commentsComplete := true
	if cl, ok := tc.(tracker.CompletenessCommentLister); ok {
		comments, commentsComplete, err = cl.ListCommentsWithCompleteness(ctx, project, cfg.number)
	} else {
		comments, err = tc.ListComments(ctx, project, cfg.number)
	}
	if err != nil {
		return readErr(err, "list comments of "+ref, "listing comments")
	}
	total := len(comments)
	// An incomplete listing holds the oldest comments, so slicing it would
	// not keep the issue's newest ones. Read those directly when bounded.
	if !commentsComplete && cfg.maxComments > 0 {
		if nl, ok := tc.(tracker.NewestCommentLister); ok {
			comments, total, err = nl.ListNewestComments(ctx, project, cfg.number, cfg.maxComments)
			if err != nil {
				return readErr(err, "list comments of "+ref, "listing newest comments")
			}
			// The fallback knows the issue's real total, so completeness
			// now means every comment was retrieved.
			commentsComplete = len(comments) >= total
		}
	}

	labels := issue.Labels
	if labels == nil {
		labels = []string{}
	}
	omitted := 0
	if cfg.maxComments > 0 && len(comments) > cfg.maxComments {
		comments = comments[len(comments)-cfg.maxComments:]
	}
	if cfg.maxComments > 0 {
		omitted = max(total-len(comments), 0)
	}
	body, bodyTruncated := clipChars(string(issue.Body), cfg.maxBodyChars)
	result := issueGetResult{
		Number:            issue.Number,
		Title:             issue.Title,
		Body:              body,
		URL:               issue.URL,
		Labels:            labels,
		IssueType:         issue.IssueType,
		Comments:          make([]issueCommentGetResult, len(comments)),
		Key:               issue.Key,
		Project:           project,
		State:             optionalString(issue.State),
		Status:            optionalString(issue.Status),
		CreatedAt:         optionalString(issue.CreatedAt),
		UpdatedAt:         optionalString(issue.UpdatedAt),
		Assignees:         []issuePersonResult{},
		UnavailableFields: []string{},
		BodyTruncated:     bodyTruncated,
		CommentsTotal:     total,
		CommentsOmitted:   omitted,
		CommentsComplete:  commentsComplete,
		CommentsTruncated: omitted > 0 || !commentsComplete,
	}
	if issue.ProjectKey != "" {
		result.Project = issue.ProjectKey
	}
	if issue.Reporter != nil {
		result.Reporter = &issuePersonResult{Name: issue.Reporter.Name, AccountID: issue.Reporter.AccountID}
	}
	for _, a := range issue.Assignees {
		result.Assignees = append(result.Assignees, issuePersonResult{Name: a.Name, AccountID: a.AccountID})
	}
	if issue.Parent != nil {
		result.Parent = &issueRefResult{Key: issue.Parent.Key, Title: issue.Parent.Title, URL: issue.Parent.URL}
	}
	if isJira {
		result.Links = make([]issueLinkResult, len(issue.Links))
		for i, l := range issue.Links {
			result.Links[i] = issueLinkResult{
				Type:           l.Type,
				Direction:      l.Direction,
				Relation:       l.Relation,
				issueRefResult: issueRefResult{Key: l.Issue.Key, Title: l.Issue.Title, URL: l.Issue.URL},
			}
		}
	} else {
		result.UnavailableFields = slices.Clone(forgeUnavailableIssueFields)
	}
	if issue.Components != nil {
		components := issue.Components
		result.Components = &components
	}
	if len(fields) > 0 {
		if isJira {
			result.CustomFields = make(map[string]json.RawMessage, len(fields))
			for _, id := range fields {
				// A missing key yields a nil RawMessage, which encodes as null.
				result.CustomFields[id] = issue.CustomFields[id]
			}
		} else {
			ew := cfg.testErrWriter
			if ew == nil {
				ew = os.Stderr
			}
			fmt.Fprintln(ew, "Warning: --fields is only supported for --tracker jira; ignoring")
		}
	}
	for i, c := range comments {
		commentBody, clipped := clipChars(string(c.Body), cfg.maxCommentChars)
		result.Comments[i] = issueCommentGetResult{
			ID:        c.ID,
			Author:    c.Author,
			Body:      commentBody,
			CreatedAt: c.CreatedAt,
			HTMLURL:   c.HTMLURL,
			Truncated: clipped,
		}
	}

	w := cfg.testWriter
	if w == nil {
		w = os.Stdout
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// clipChars returns s cut to at most limit characters (runes), and
// whether it was cut. A limit of 0 means no limit.
func clipChars(s string, limit int) (string, bool) {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s, false
	}
	runes := []rune(s)
	return string(runes[:limit]), true
}

// optionalString returns nil for an empty s, so the JSON output carries
// null rather than "" for a value the tracker did not report.
func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// issueCreateResult is the JSON output of "fullsend issues create".
type issueCreateResult struct {
	Number int    `json:"number"`
	Key    string `json:"key,omitempty"` // Jira only: PROJ-<number>
	Title  string `json:"title"`
	URL    string `json:"url"`
}

// issuesCreateConfig holds the flags and test overrides for
// "fullsend issues create".
type issuesCreateConfig struct {
	trackerName string
	project     string
	issueType   string
	parent      string
	title       string
	body        string
	token       string
	fullsendDir string
	connection  string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client, reading os.Stdin, or writing os.Stdout. Not set by
	// CLI flag parsing.
	testClient       tracker.Client
	testStdin        io.Reader
	testWriter       io.Writer
	testConfigReader config.PerRepoConfigReader
	// testForgeClient, when non-nil, replaces newForgeTrackerClient for
	// GitHub and GitLab, so tests can observe the connection's base URL.
	testForgeClient func(trackerName, token, baseURL string) (tracker.Client, error)
}

func newIssuesCreateCmd() *cobra.Command {
	var cfg issuesCreateConfig

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create an issue in a tracker",
		Long: `Creates a new issue in the specified tracker (GitHub, GitLab, or
Jira) and prints its number, URL, and (for Jira) key as JSON.

For GitHub/GitLab, --project is "owner/repo" (GitLab: the full project
path, including subgroups). For Jira, --project is the Jira project key
(e.g. "PROJ") and defaults to tracker.jira.project.

The destination must be allowed by the selected connection's
allowed_targets, read from the config.yaml under --fullsend-dir (and the
config.base.yaml it layers over). --connection selects a named
connection of the --tracker kind; without it, the connection named after
the tracker is used (connections.<tracker>, or the legacy
tracker.<tracker> block). GitHub allows listed repos and every repo of a
listed org; GitLab allows listed projects and every project in a listed
group or its subgroups; Jira allows listed projects. For GitHub and
GitLab the source repository ($GITHUB_REPOSITORY or $CI_PROJECT_PATH) is
always allowed. The connection's base_url selects the GitHub or GitLab
instance.

A denied destination, whether refused by allowed_targets before any
request is sent or refused by the tracker with HTTP 403, exits with
status 12. Other failures exit with status 1.

--type and --parent are Jira only. --type is required for Jira: an
all-digit value is an issue type ID (e.g. "10003"), anything else an
issue type name (e.g. "Sub-task"). --parent is the parent issue key
(e.g. "PROJ-42"), used to create sub-tasks. Passing either flag with
--tracker github or gitlab is an error.

--body is the issue description as Markdown, or "-" to read it from
stdin. For Jira it is converted to Atlassian Document Format.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesCreate(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", projectFlagUsage)
	cmd.Flags().StringVar(&cfg.issueType, "type", "", "Jira issue type ID or name (required for Jira; Jira only)")
	cmd.Flags().StringVar(&cfg.parent, "parent", "", "Jira parent issue key for sub-task creation (Jira only)")
	cmd.Flags().StringVar(&cfg.title, "title", "", "issue title (required)")
	cmd.Flags().StringVar(&cfg.body, "body", "", "issue description as Markdown, or '-' to read from stdin")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	cmd.Flags().StringVar(&cfg.connection, "connection", "", "named connection in config.yaml whose allowed_targets and base_url apply; its kind must match --tracker (default: the connection named after --tracker)")
	_ = cmd.MarkFlagRequired("title")

	return cmd
}

func runIssuesCreate(ctx context.Context, cfg *issuesCreateConfig) error {
	if strings.TrimSpace(cfg.title) == "" {
		return fmt.Errorf("--title must not be empty")
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if trackerName != trackerJira && strings.TrimSpace(cfg.project) == "" {
		return fmt.Errorf("--project must not be empty for --tracker %s", trackerName)
	}
	if trackerName != trackerJira {
		if cfg.issueType != "" {
			return fmt.Errorf("--type is only supported with --tracker jira")
		}
		if cfg.parent != "" {
			return fmt.Errorf("--parent is only supported with --tracker jira")
		}
	} else if strings.TrimSpace(cfg.issueType) == "" {
		return fmt.Errorf("--type is required with --tracker jira")
	}

	body := cfg.body
	if body == "-" {
		stdin := cfg.testStdin
		if stdin == nil {
			stdin = os.Stdin
		}
		body, err = readBodyFrom("-", stdin)
		if err != nil {
			return fmt.Errorf("reading issue body: %w", err)
		}
	}
	if trackerName == trackerJira && len(body) > jira.MaxMarkdownBytes {
		return fmt.Errorf("Jira issue body exceeds maximum size of %d bytes", jira.MaxMarkdownBytes)
	}

	// The connection comes from the layered effective config: --connection
	// when set, otherwise the connection named after the tracker (declared
	// in connections or translated from the legacy tracker block).
	ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	conn, err := selectIssueConnection(ec, trackerName, cfg.connection)
	if err != nil {
		return err
	}

	// The destination is checked against the connection's allowed_targets
	// before any client is built, so a denied create has no remote side
	// effect.
	project := cfg.project
	if trackerName == trackerJira {
		// An omitted --project defaults to tracker.jira.project (or the one
		// project of the Jira sources on connections.jira). Jira issues are
		// created only in a project listed in the Jira connection's
		// allowed_targets.projects.
		project, err = resolveIssueProject(trackerName, project, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
		if err := checkJiraIssueTarget(project, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			return err
		}
	} else if err := checkForgeIssueTarget(trackerName, conn, project); err != nil {
		return err
	}

	tc := cfg.testClient
	if tc == nil {
		if trackerName == trackerJira {
			tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		} else {
			newClient := newForgeTrackerClient
			if cfg.testForgeClient != nil {
				newClient = cfg.testForgeClient
			}
			tc, err = newClient(trackerName, cfg.token, conn.BaseURL)
		}
		if err != nil {
			return err
		}
	}

	issue, err := tc.CreateIssue(ctx, project, cfg.title, tracker.Body(body), tracker.CreateIssueOptions{
		IssueType: cfg.issueType,
		Parent:    cfg.parent,
	})
	if err != nil {
		if forge.IsForbidden(err) {
			return issueCreateRefused(trackerName, project, err)
		}
		return fmt.Errorf("creating issue: %w", err)
	}

	result := issueCreateResult{
		Number: issue.Number,
		Title:  issue.Title,
		URL:    issue.URL,
	}
	if trackerName == trackerJira {
		// Prefer the key Jira returned so key and url cannot disagree
		// when --project is spelled differently from the canonical key.
		result.Key = issue.Key
		if result.Key == "" {
			result.Key = fmt.Sprintf("%s-%d", project, issue.Number)
		}
	}

	w := cfg.testWriter
	if w == nil {
		w = os.Stdout
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

// issuesPostCommentConfig holds the flags and test overrides for
// "fullsend issues post-comment".
type issuesPostCommentConfig struct {
	trackerName  string
	project      string
	number       int
	fromURL      string
	mergeRequest bool
	marker       string
	result       string
	token        string
	dryRun       bool
	onlyIfExists bool
	fullsendDir  string
	connection   string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client. Not set by CLI flag parsing.
	testClient       tracker.Client
	testPrinter      *ui.Printer
	testBody         string // when non-empty, used instead of reading from result/stdin
	testConfigReader config.PerRepoConfigReader
}

func newIssuesPostCommentCmd() *cobra.Command {
	var cfg issuesPostCommentConfig

	cmd := &cobra.Command{
		Use:   "post-comment",
		Short: "Post a marked comment on an issue or GitLab merge request",
		Long: `Posts a comment carrying a hidden marker on an issue, or on a GitLab
merge request. Every run adds a new comment at the end of the thread.
The command itself never edits a comment in place; when the run that
posted it completes, its status merges into that comment (one comment
per run) when the run's start comment was posted and this comment is an
eligible result; otherwise (suppressed start comment, later activity
pushing past the start with no result posted, or a review run whose
review comment never posted) completion appears as its own comment. There are no
collapsed "Previous run" sections — the thread itself is the history.

Works across GitHub, GitLab, and Jira via --tracker.

--merge-request posts a note on the GitLab merge request whose IID is
--number instead of on an issue. It requires --tracker gitlab. Without
it, --number always names an issue: a merge request with the same IID is
never addressed, and an issue is never addressed in its place. A GitLab
merge request --from-url implies it; --merge-request with any other URL
is an error. GitHub pull requests need no flag, because GitHub's issue
endpoints share their number. The marker, --only-if-exists and --dry-run
behave on a merge request exactly as on an issue.

The --marker flag identifies this agent's comments. Each agent
should use a unique marker (e.g. "<!-- fullsend:triage-agent -->").
The body keeps the plain marker byte-for-byte, and in CI a second
hidden line beside it carries the run's CI run ID
("<!-- fullsend:triage-run:<GITHUB_RUN_ID> -->" for the triage
marker), so a later run of the same bot can tell its own result
from this one's; outside CI only the plain marker is posted.
Lookups that match the marker (--only-if-exists, the GitHub
minimize of superseded results) accept the whole marker family:
the plain form and every run-scoped form of it. The status merge's
claim is narrower for a run whose result marker the runner names
(review, triage, prioritize): it merges into its own run marker's
scope or the plain legacy form, never another run's scoped form.
For --tracker jira, the marker is stored as an invisible comment
entity property rather than embedded in the visible comment body,
so marker character restrictions do not apply; in CI the property
carries the marker scoped with the run's CI run ID
("<!-- fullsend:triage-agent:<GITHUB_RUN_ID> -->").

On GitHub, once the new comment is posted, this identity's earlier
comments with the same marker are minimized as outdated (collapsed,
still expandable) for these agent result markers:
  "<!-- fullsend:review-agent -->"
  "<!-- fullsend:review-skip -->"
  "<!-- fullsend:triage-agent -->"
  "<!-- fullsend:prioritize-agent -->"
  "<!-- fullsend:risk-assessment -->"
GitLab and Jira cannot minimize comments; other markers never do.

With --only-if-exists, the comment is posted only when an earlier
comment with this marker exists (written by the identity this
command posts as — the login on GitHub and GitLab, the account ID on
Jira), so an all-clear follows earlier findings instead of arriving
unannounced. A comment anyone else wrote with the same marker is
ignored. If that identity cannot be resolved after a short retry,
the command fails without posting anything; rerun it.

--tracker is required unless a default is supplied via config: set
"tracker: {jira: {...}}" (or github/gitlab) in config.yaml and pass --fullsend-dir
pointing at the directory containing it. For Jira, --project defaults
to tracker.jira.project.

The project must be allowed by the selected connection's
allowed_targets, checked before any request is sent, exactly as for
"fullsend issues create" (including --connection and the implicitly
allowed source repository). The issue, pull request or merge request is
then read once, before anything is posted or minimized, so its current
location, which can differ from --project when it or its repository was
moved, renamed or transferred, is checked too. For GitHub and GitLab an
allowed new location is posted to under its new name. A --dry-run
without --only-if-exists sends no request, so it skips that read; the
allowed_targets check still applies. A denied project,
whether refused by allowed_targets or by the tracker with HTTP 403,
exits with status 12. Other failures exit with status 1.

The --result flag accepts a file path or "-" for stdin.` + fromURLHelpFor(true, true),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesPostComment(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", projectFlagUsage)
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number, or merge request IID with --merge-request (required unless --from-url is given)")
	cmd.Flags().BoolVar(&cfg.mergeRequest, "merge-request", false, "post on the GitLab merge request whose IID is --number, not on an issue (requires --tracker gitlab; implied by a merge request --from-url)")
	cmd.Flags().StringVar(&cfg.marker, "marker", "", "marker identifying this agent's comments (required)")
	cmd.Flags().StringVar(&cfg.result, "result", "-", "path to comment body file, or '-' for stdin")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would be posted without posting anything")
	cmd.Flags().BoolVar(&cfg.onlyIfExists, "only-if-exists", false, "post only when an earlier comment with this marker exists (for an all-clear that follows earlier findings)")
	addLegacyHistoryFlag(cmd)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", "path to .fullsend config directory (sources defaults, including the tracker.jira connection settings and allowed_targets, from its config.yaml when flags are omitted)")
	cmd.Flags().StringVar(&cfg.connection, "connection", "", "named connection in config.yaml whose allowed_targets and base_url apply; its kind must match --tracker (default: the connection named after --tracker)")
	addFromURLFlag(cmd, &cfg.fromURL)
	_ = cmd.MarkFlagRequired("marker")

	return cmd
}

func runIssuesPostComment(ctx context.Context, cfg *issuesPostCommentConfig) error {
	printer := cfg.testPrinter
	if printer == nil {
		printer = ui.New(os.Stdout)
	}

	target, err := applyIssueFromURL(issueURLOptions{
		command:            "post-comment",
		fullsendDir:        cfg.fullsendDir,
		reader:             cfg.testConfigReader,
		useConnection:      true,
		connection:         cfg.connection,
		allowPullRequests:  true,
		allowMergeRequests: true,
	}, cfg.fromURL, issueTargetFlags{
		tracker:      cfg.trackerName,
		project:      cfg.project,
		number:       cfg.number,
		mergeRequest: cfg.mergeRequest,
	})
	if err != nil {
		return err
	}
	cfg.trackerName, cfg.project, cfg.number = target.tracker, target.project, target.number
	mergeRequest := target.mergeRequest
	if cfg.number <= 0 {
		return fmt.Errorf("--number must be a positive integer, got %d", cfg.number)
	}
	if strings.TrimSpace(cfg.marker) == "" {
		return fmt.Errorf("--marker must not be empty")
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if mergeRequest && trackerName != trackerGitLab {
		return &issueOperationUnsupportedError{
			msg: fmt.Sprintf("--merge-request requires --tracker gitlab, got %s: GitHub pull requests are addressed by --number without it, and Jira has no merge requests", trackerName),
		}
	}
	project, err := resolveIssueProject(trackerName, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if mergeRequest && !validForgeProject(trackerGitLab, project) {
		return fmt.Errorf("--project %q must be a full project path (group/project) for a GitLab merge request", project)
	}

	// The connection comes from the layered effective config: --connection
	// when set, otherwise the connection named after the tracker (declared
	// in connections or translated from the legacy tracker block). The
	// project is checked against its allowed_targets before any client is
	// built, so a denied comment has no remote side effect.
	ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	conn, err := selectIssueConnection(ec, trackerName, cfg.connection)
	if err != nil {
		return err
	}
	if trackerName == trackerJira {
		if err := checkJiraIssueTarget(project, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			return err
		}
	} else if err := checkForgeIssueTarget(trackerName, conn, project); err != nil {
		return err
	}

	body := cfg.testBody
	if body == "" {
		body, err = readBody(cfg.result)
		if err != nil {
			return fmt.Errorf("reading comment body: %w", err)
		}
	}

	tc := cfg.testClient
	if tc == nil {
		switch {
		case trackerName == trackerJira:
			tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		case mergeRequest:
			// Merge request notes have their own endpoints; the issue
			// client would address the issue with the same IID.
			tc, err = newGitLabMergeRequestTrackerClient(cfg.token, conn.BaseURL)
		default:
			tc, err = newForgeTrackerClient(trackerName, cfg.token, conn.BaseURL)
		}
		if err != nil {
			return err
		}
	}

	printer.Header("Post Comment")

	// The target is read once, before anything is posted or minimized, so
	// the project it currently lives in is authorized too: Jira keeps an
	// issue's earlier keys after a move, and a renamed or transferred
	// GitHub or GitLab repository redirects from its old name. A GitHub or
	// GitLab target is then addressed under its current name and number.
	// A plain dry run posts and minimizes nothing and sends no request, so
	// it skips the read; with --only-if-exists it reads comments, so the
	// location is checked first.
	number := cfg.number
	ref := issueRef(trackerName, project, number)
	switch {
	case cfg.dryRun && !cfg.onlyIfExists:
		// Nothing is read or written; the check above is the only one.
	case trackerName == trackerJira:
		if _, err := checkJiraIssueCurrentProject(ctx, tc, ref, project, number, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			if forge.IsForbidden(err) {
				return issueCommentRefused(trackerName, ref, err)
			}
			return err
		}
	default:
		markers := []string{forgeIssueURLMarker(trackerName)}
		switch {
		case mergeRequest:
			markers = []string{"/-/merge_requests/"}
		case trackerName == trackerGitHub:
			// GitHub's issue endpoints also serve pull requests, whose
			// web URL is .../pull/N.
			markers = append(markers, "/pull/")
		}
		project, number, _, err = resolveForgeTargetProject(ctx, tc, trackerName, conn, ref, project, number, markers...)
		if err != nil {
			if forge.IsForbidden(err) {
				return issueCommentRefused(trackerName, ref, err)
			}
			return err
		}
		ref = issueRef(trackerName, project, number)
	}

	stickyCfg := sticky.Config{
		// The door keeps the plain marker byte-for-byte in the body and
		// carries the run ID in a separate hidden marker beside it — the
		// review body's shape (#9335, #10277): every exact-match reader
		// outside this repo keeps working, and the run marker keeps the
		// claim run-affine. Outside CI there is no run marker: the plain
		// marker alone keeps the legacy positional rules.
		// MinimizeSuperseded keys on the marker the caller passed: the
		// fold matches the whole marker family either way.
		Marker:             cfg.marker,
		RunIDMarker:        doorRunMarker(cfg.marker, os.Getenv),
		DryRun:             cfg.dryRun,
		MinimizeSuperseded: marker.Supersedes(cfg.marker),
	}

	// Jira stores markers as comment entity properties instead
	// of embedding them in the visible ADF body (Jira has no HTML
	// comments — the marker would be visible to users). When the
	// tracker.Client is a *tracker.JiraClient, use the property-based
	// path; otherwise fall back to the body-embedded path used by
	// GitHub/GitLab.
	if jc, ok := tc.(*tracker.JiraClient); ok {
		// One property carries one value, and the visible Jira body
		// cannot hold a hidden run marker line, so the Jira property
		// keeps the run-scoped form of the marker: the property lookups
		// accept the plain base and every scoped form of it, and
		// timeline analysis reads the scope as the claim's run affinity
		// (#9335).
		stickyCfg.Marker = scopedDoorMarker(cfg.marker, os.Getenv)
		stickyCfg.RunIDMarker = ""
		// The Jira write path routes every body through
		// jira.MarkdownToADF, which hard-rejects input over
		// jira.MaxMarkdownBytes — fullsend's own 32 KiB parse cap,
		// not a verified Jira Cloud limit. Sticky's default max size
		// (65000, derived from GitHub's comment cap) is well over
		// that, so a body capped at the default would only fail once
		// it reaches the conversion. Capping here keeps the
		// pre-create truncation under the locally enforced limit; a
		// body over Jira's own server-side limit (unverified) fails
		// at post time with Jira's API error.
		stickyCfg.MaxSize = jira.MaxMarkdownBytes
		_, err = postJiraStickyComment(ctx, jc, project, number, body, stickyCfg, cfg.onlyIfExists, printer)
	} else {
		_, err = postTrackerStickyComment(ctx, tc, project, number, body, stickyCfg, cfg.onlyIfExists, printer)
	}
	if err != nil && forge.IsForbidden(err) {
		return issueCommentRefused(trackerName, ref, err)
	}
	return err
}

// issueCommentRefused reports a tracker HTTP 403 on "fullsend issues
// post-comment" as an authorization denial (exit code 12), keeping the
// tracker's error in the chain.
func issueCommentRefused(trackerName, ref string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("%s refused to comment on %s: %v", trackerDisplayName(trackerName), ref, err),
		err: err,
	}
}

// postJiraStickyComment posts an agent result as a new Jira comment,
// storing the marker as a comment entity property so it stays out of the
// visible ADF body (Jira has no HTML comment equivalent, so an embedded
// marker would be visible to users). Nothing is edited in place: sticky
// comments were removed (#9334), every run appends a comment, and the
// thread itself is the history.
//
// onlyIfExists gates the post on an earlier comment with this marker: an
// all-clear then follows earlier findings at the end of the thread
// instead of replacing them. The gate considers only the poster's own
// comments, matched by exact account ID, so a marker another account
// planted never controls it.
func postJiraStickyComment(ctx context.Context, jc *tracker.JiraClient, project string, number int, body string, cfg sticky.Config, onlyIfExists bool, printer *ui.Printer) (string, error) {
	if strings.TrimSpace(body) == "" {
		return "", fmt.Errorf("comment body is empty")
	}
	if strings.TrimSpace(cfg.Marker) == "" {
		return "", fmt.Errorf("marker is empty")
	}

	// Escape marker syntax in the agent-written body, as the
	// GitHub/GitLab path does, in the form that stays escaped through
	// the Markdown -> ADF -> Markdown round trip.
	body = statuscomment.NeutralizeMarkersADF(body)
	// The create path has no history trimming, so cap the body at the
	// configured size before creating: an oversized single result would
	// otherwise fail the post.
	body = truncateForPost(body, cfg)

	if onlyIfExists {
		self, err := resolveTrackerSelf(ctx, jc)
		if err != nil {
			return "", unverifiedSelfError(err)
		}
		jiraComments, err := jc.ListJiraComments(ctx, project, number)
		if err != nil {
			return "", fmt.Errorf("listing comments: %w", err)
		}
		if jc.FindCommentByMarkerProperty(ownJiraComments(jiraComments, self), cfg.Marker) == nil {
			printer.StepInfo("No existing comment with this marker; nothing to post (--only-if-exists)")
			return "", nil
		}
	}

	printer.StepStart("Posting comment")

	if cfg.DryRun {
		printer.StepInfo("Dry run — would create new comment")
		printer.StepInfo(fmt.Sprintf("Body length: %d", len(body)))
		return "", nil
	}

	created, err := jc.CreateCommentWithMarker(ctx, project, number, tracker.Body(body), cfg.Marker)
	if err != nil {
		return "", fmt.Errorf("creating comment: %w", err)
	}
	printer.StepDone("Comment created")
	return created.HTMLURL, nil
}

// postTrackerStickyComment posts an agent result as a new comment using
// tracker.Client instead of forge.Client. It mirrors sticky.Post: nothing
// is edited in place — sticky comments were removed (#9334), every run
// appends a comment, and the thread itself is the history.
//
// onlyIfExists gates the post on an earlier comment with this marker, so
// an all-clear follows earlier findings at the end of the thread instead
// of replacing them. The gate matches only the poster's own comments (the
// author must be exactly the login this client posts as, so a comment
// anyone could plant with the same marker is ignored). When that login
// cannot be resolved (after a short retry) it returns an error and posts
// nothing.
//
// With cfg.MinimizeSuperseded, a tracker implementing
// tracker.SupersededMinimizer folds the poster's earlier comments with
// this marker once the new one is created. Nothing posted, nothing folded.
func postTrackerStickyComment(ctx context.Context, tc tracker.Client, project string, number int, body string, cfg sticky.Config, onlyIfExists bool, printer *ui.Printer) (string, error) {
	if strings.TrimSpace(body) == "" {
		return "", fmt.Errorf("comment body is empty")
	}
	if strings.TrimSpace(cfg.Marker) == "" {
		return "", fmt.Errorf("marker is empty")
	}

	// Escape marker syntax in the agent-written body before the runner's
	// own markers are prepended, so the runner's markers are the only live
	// ones: the plain marker byte-for-byte on line 1, the separate run
	// marker beside it when the door wrote one (see doorRunMarker). The
	// head is sticky.Config.HeadPrefix, the one construction every
	// assembly site shares.
	markedBody := cfg.HeadPrefix() + statuscomment.NeutralizeMarkers(body)
	// The create path has no history trimming, so cap the body at the
	// configured size before creating: an oversized single result would
	// otherwise fail the post.
	markedBody = truncateForPost(markedBody, cfg)

	if onlyIfExists {
		self, err := resolveTrackerSelf(ctx, tc)
		if err != nil {
			return "", unverifiedSelfError(err)
		}
		comments, err := tc.ListComments(ctx, project, number)
		if err != nil {
			return "", fmt.Errorf("listing comments: %w", err)
		}
		if findMarkedTrackerComment(comments, cfg.Marker, self) == nil {
			printer.StepInfo("No existing comment with this marker; nothing to post (--only-if-exists)")
			return "", nil
		}
	}

	printer.StepStart("Posting comment")

	if cfg.DryRun {
		printer.StepInfo("Dry run — would create new comment")
		printer.StepInfo(fmt.Sprintf("Body length: %d", len(markedBody)))
		return "", nil
	}

	created, err := tc.CreateComment(ctx, project, number, tracker.Body(markedBody))
	if err != nil {
		return "", fmt.Errorf("creating comment: %w", err)
	}
	printer.StepDone("Comment created")
	// Only trackers that can fold comments do; the rest leave them visible.
	if m, ok := tc.(tracker.SupersededMinimizer); ok && cfg.MinimizeSuperseded {
		m.MinimizeSuperseded(ctx, project, number, cfg.Marker, created, printer)
	}
	return created.HTMLURL, nil
}

// parseCustomFieldIDs trims, de-duplicates, and validates the --fields
// values. Only Jira custom field IDs ("customfield_<digits>") are
// accepted: standard fields already have dedicated output keys, and a
// typo would otherwise silently come back as null.
func parseCustomFieldIDs(raw []string) ([]string, error) {
	var ids []string
	for _, f := range raw {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		digits, ok := strings.CutPrefix(f, "customfield_")
		if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
			return nil, fmt.Errorf("invalid --fields value %q: expected a Jira custom field ID like customfield_10875", f)
		}
		if !slices.Contains(ids, f) {
			ids = append(ids, f)
		}
	}
	return ids, nil
}

// issuesLinkConfig holds the flags and test overrides for
// "fullsend issues link".
type issuesLinkConfig struct {
	trackerName string
	from        string
	to          string
	linkType    string
	token       string
	fullsendDir string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client. Not set by CLI flag parsing.
	testClient       tracker.Client
	testPrinter      *ui.Printer
	testConfigReader config.PerRepoConfigReader
}

func newIssuesLinkCmd() *cobra.Command {
	var cfg issuesLinkConfig

	cmd := &cobra.Command{
		Use:   "link",
		Short: "Create a typed link between two issues",
		Long: `Creates a typed link from the --from issue to the --to issue
(e.g. a bug that Blocks a task).

Only Jira supports typed issue links. GitHub and GitLab have no
first-class typed links, so --tracker github or gitlab fails with a
"not supported" error.

For Jira, --from and --to are issue keys (e.g. PROJ-123); the two
issues may be in different projects. --type is the Jira link type name
(e.g. "Blocks", "Relates", "Cloners"). Link type names are
instance-specific, so --type is passed through to Jira without
validation. The link is created in the type's outward direction:
--from PROJ-123 --to PROJ-456 --type Blocks records that PROJ-123
blocks PROJ-456.

The projects of --from and --to must both be listed in the Jira
connection's allowed_targets.projects, checked before any request is
sent. Jira keeps an issue's old keys after a move to another project,
so each issue is then read once and the project it lives in now must be
listed too, before the link is created. A denied project, or a read
Jira refuses with HTTP 403, exits with status 12. Other failures exit
with status 1.

--tracker is required unless a default is supplied via config: set
"tracker: {jira: {}}" (or github/gitlab) in config.yaml and pass --fullsend-dir
pointing at the directory containing it.`,
		Example: `  fullsend issues link --tracker jira --from PROJ-123 --to PROJ-456 --type Blocks`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesLink(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config; only jira supports links)")
	cmd.Flags().StringVar(&cfg.from, "from", "", "source issue key, e.g. PROJ-123 (required)")
	cmd.Flags().StringVar(&cfg.to, "to", "", "target issue key, e.g. PROJ-456 (required)")
	cmd.Flags().StringVar(&cfg.linkType, "type", "", "link type name, e.g. Blocks, Relates, Cloners (required; passed through verbatim)")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	_ = cmd.MarkFlagRequired("from")
	_ = cmd.MarkFlagRequired("to")
	_ = cmd.MarkFlagRequired("type")

	return cmd
}

func runIssuesLink(ctx context.Context, cfg *issuesLinkConfig) error {
	printer := cfg.testPrinter
	if printer == nil {
		printer = ui.New(os.Stdout)
	}

	from := strings.TrimSpace(cfg.from)
	to := strings.TrimSpace(cfg.to)
	if from == "" {
		return fmt.Errorf("--from must not be empty")
	}
	if to == "" {
		return fmt.Errorf("--to must not be empty")
	}
	// Trim only to reject blank input; the link type is passed through
	// to Jira exactly as given.
	if strings.TrimSpace(cfg.linkType) == "" {
		return fmt.Errorf("--type must not be empty")
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}

	// Reject trackers without link support before building a client, so
	// the error does not depend on credentials being configured.
	if trackerName != trackerJira {
		return fmt.Errorf("--tracker %s cannot create typed issue links (only jira can): %w", trackerName, tracker.ErrNotSupported)
	}

	fromProject, fromNumber, err := parseIssueKey(from)
	if err != nil {
		return fmt.Errorf("invalid --from: %w", err)
	}
	toProject, toNumber, err := parseIssueKey(to)
	if err != nil {
		return fmt.Errorf("invalid --to: %w", err)
	}

	// Both projects are checked against allowed_targets before any client
	// is built, so a denied link has no remote side effect.
	if err := checkJiraIssueTarget(fromProject, cfg.fullsendDir, cfg.testConfigReader); err != nil {
		return err
	}
	if err := checkJiraIssueTarget(toProject, cfg.fullsendDir, cfg.testConfigReader); err != nil {
		return err
	}

	tc := cfg.testClient
	if tc == nil {
		tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
	}

	linker, ok := tc.(tracker.Linker)
	if !ok {
		return fmt.Errorf("tracker %s client does not support typed issue links: %w", trackerName, tracker.ErrNotSupported)
	}

	printer.Header("Link Issues")
	// Jira keeps an issue's old keys after a move to another project, so
	// the project each issue lives in now is authorized too, before the
	// link is created.
	for _, end := range []struct {
		project string
		number  int
	}{{fromProject, fromNumber}, {toProject, toNumber}} {
		ref := issueRef(trackerJira, end.project, end.number)
		if _, err := checkJiraIssueCurrentProject(ctx, tc, ref, end.project, end.number, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			if forge.IsForbidden(err) {
				return jiraReadRefused("read issue "+ref, err)
			}
			return err
		}
	}
	if err := linker.LinkIssues(ctx, fromProject, fromNumber, toProject, toNumber, cfg.linkType); err != nil {
		if forge.IsForbidden(err) {
			return &issueTargetDeniedError{
				msg: fmt.Sprintf("Jira refused to link %s to %s: %v", from, to, err),
				err: err,
			}
		}
		return fmt.Errorf("linking issues: %w", err)
	}
	printer.StepDone(fmt.Sprintf("Linked %s to %s (%s)", from, to, cfg.linkType))
	return nil
}

// parseIssueKey splits a Jira-style issue key ("PROJ-123") into its
// project key and positive issue number. Jira project keys cannot contain
// "-", so the key must contain exactly one, followed only by digits.
func parseIssueKey(key string) (string, int, error) {
	project, digits, ok := strings.Cut(key, "-")
	if !ok || project == "" || digits == "" || strings.ContainsFunc(digits, func(r rune) bool { return r < '0' || r > '9' }) {
		return "", 0, fmt.Errorf("issue key %q must have the form PROJECT-NUMBER (e.g. PROJ-123)", key)
	}
	number, err := strconv.Atoi(digits)
	if err != nil || number <= 0 {
		return "", 0, fmt.Errorf("issue key %q must end in a positive issue number (e.g. PROJ-123)", key)
	}
	return project, number, nil
}

// resolveTracker returns trackerFlag if it is non-empty (the --tracker
// flag was set explicitly). Otherwise it looks for a default tracker
// in the config.yaml under fullsendDir (the provider block under the
// "tracker:" mapping, or the one connection named github, gitlab, or jira;
// see config.EntityConfig.CommandDefaultTracker), per
// fullsend-ai/fullsend#5991: --tracker is required unless a default is
// supplied via config. testConfigReader, when non-nil, is used instead
// of loading config from disk (for tests).
func resolveTracker(trackerFlag, fullsendDir string, testConfigReader config.PerRepoConfigReader) (string, error) {
	if trackerFlag != "" {
		return validateTrackerName(trackerFlag)
	}

	ec, err := loadEntityConfig(fullsendDir, testConfigReader)
	if err != nil {
		return "", fmt.Errorf("resolving the default --tracker: %w", err)
	}
	t, err := ec.CommandDefaultTracker()
	if err != nil {
		return "", fmt.Errorf("--tracker is required: %w", err)
	}
	if t != "" {
		return validateTrackerName(t)
	}

	return "", fmt.Errorf("--tracker is required (no default tracker configured; set \"tracker: {jira: {}}\" (or github/gitlab) in config.yaml and pass --fullsend-dir, or pass --tracker explicitly)")
}

// validateTrackerName normalizes a tracker name to lowercase and
// validates it against the known set. This catches case-mismatched
// inputs (e.g. "--tracker JIRA") that would otherwise skip tracker-
// specific protections gated on exact string comparisons and then
// fail later in newConfiguredTrackerClient with a confusing error.
func validateTrackerName(name string) (string, error) {
	normalized := strings.ToLower(name)
	if !slices.Contains(knownTrackers, normalized) {
		return "", fmt.Errorf("unsupported --tracker value %q: must be one of %s", name, strings.Join(knownTrackers, ", "))
	}
	return normalized, nil
}

// addLegacyHistoryFlag registers the removed --keep-history flag as a
// hidden no-op on a posting command. Sticky comments were removed (#9334)
// and the history folding with them (#9517); the flag stays accepted for a
// release because post-scripts generated before #9334 pass
// --keep-history=false unconditionally and are rendered once into each
// repository, never regenerated — cobra would reject the unknown flag and
// fail those runs under `set -euo pipefail`. Hidden, so --help (and the
// generated scripts' probe) no longer lists it; delete it once those
// scripts have aged out.
func addLegacyHistoryFlag(cmd *cobra.Command) {
	var legacy bool
	cmd.Flags().BoolVar(&legacy, "keep-history", false, "deprecated: no effect (accepted so pre-cleanup post-scripts keep working)")
	_ = cmd.Flags().MarkHidden("keep-history")
}

// addLegacyFullsendDirFlag registers --fullsend-dir as a hidden no-op on
// a posting command. The only default it ever sourced there was the
// keep-history setting, which #9517 removed. It stays accepted (and
// hidden) so external callers passing it are not rejected; delete it
// once those callers have moved off it.
func addLegacyFullsendDirFlag(cmd *cobra.Command) {
	var fullsendDir string
	cmd.Flags().StringVar(&fullsendDir, "fullsend-dir", os.Getenv("FULLSEND_DIR"), "deprecated: no effect on this command (accepted for compatibility)")
	_ = cmd.Flags().MarkHidden("fullsend-dir")
}

// truncateForPost caps a comment body at cfg's size limit before it is
// created. The create path has no history trimming (the update path that
// used to cap the assembled body is gone with sticky comments, #9334), so
// an oversized single result would otherwise fail the post. The cap and
// its default live in sticky.Config.EffectiveMaxSize, so this door and
// sticky's own paths agree by construction.
func truncateForPost(body string, cfg sticky.Config) string {
	return sticky.TruncateBody(body, cfg.EffectiveMaxSize())
}

// ownJiraComments returns the comments whose author account ID is exactly
// self. An empty self returns none.
func ownJiraComments(comments []jira.Comment, self string) []jira.Comment {
	if self == "" {
		return nil
	}
	var own []jira.Comment
	for _, c := range comments {
		if c.Author.AccountID == self {
			own = append(own, c)
		}
	}
	return own
}

// authenticatedUserResolver is implemented by tracker clients that can
// report who they are authenticated as (tracker.ForgeClient by login,
// tracker.JiraClient by account ID).
type authenticatedUserResolver interface {
	AuthenticatedUser(ctx context.Context) (string, error)
}

// unverifiedSelfError reports that the posting identity could not be
// resolved, so nothing was posted or edited.
func unverifiedSelfError(err error) error {
	return fmt.Errorf("cannot verify which identity this command posts as, so no comment was posted or edited; "+
		"rerun if the failure was transient, otherwise check that the token can read its own identity "+
		"(GitHub/GitLab: the authenticated user; Jira: GET /myself): %w", err)
}

// selfLookupBackoff is the wait before each retry of the identity lookup;
// its length is the number of retries. Tests shorten it.
var selfLookupBackoff = []time.Duration{500 * time.Millisecond, time.Second}

// resolveTrackerSelf returns the exact login tc posts as, retrying a failed
// lookup per selfLookupBackoff so a transient error does not fail the run.
// For GitHub this goes through forge.Client.GetAuthenticatedUser, which
// also resolves an App installation token (GraphQL viewer) where GET /user
// is refused.
func resolveTrackerSelf(ctx context.Context, tc tracker.Client) (string, error) {
	ar, ok := tc.(authenticatedUserResolver)
	if !ok {
		return "", fmt.Errorf("this tracker cannot report the authenticated user")
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		self, err := ar.AuthenticatedUser(ctx)
		if err == nil && self == "" {
			err = fmt.Errorf("the authenticated user is empty")
		}
		if err == nil {
			return self, nil
		}
		lastErr = err
		if attempt >= len(selfLookupBackoff) {
			return "", fmt.Errorf("after %d attempts: %w", attempt+1, lastErr)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%w (last lookup error: %v)", ctx.Err(), lastErr)
		case <-time.After(selfLookupBackoff[attempt]):
		}
	}
}

// findMarkedTrackerComment returns the first of the poster's own comments
// whose body carries the marker family the door posts: the exact marker
// (run-scoped in CI), the plain base form older CLIs posted, or any other
// run's scoped form of it (#10277, #9335) — so the --only-if-exists gate
// keeps finding earlier findings across CLIs and runs. An empty self
// matches nothing: a comment whose author cannot be verified is never
// returned for editing.
func findMarkedTrackerComment(comments []tracker.Comment, marker, self string) *tracker.Comment {
	if self == "" {
		return nil
	}
	base, scoped := tracker.UnscopeMarker(marker)
	if !scoped {
		base = marker
	}
	for i := range comments {
		if comments[i].Author != self {
			continue
		}
		body := string(comments[i].Body)
		if strings.Contains(body, marker) || strings.Contains(body, base) {
			return &comments[i]
		}
		if _, ok := tracker.RunScopeIn(body, base); ok {
			return &comments[i]
		}
	}
	return nil
}
