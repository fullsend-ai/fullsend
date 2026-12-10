package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// DuplicateSearchIncompleteExitCode is the process exit code used when
// "fullsend issues find-duplicates" found no issue with the title but
// could not read every candidate (a candidate limit, a provider result
// cap, or a provider that reported incomplete results). The JSON result
// is still printed. It differs from 0 (a match was found, or the search
// was complete and found none) and 1 (the search failed) so a script can
// never mistake an incomplete search for proof that no duplicate exists.
// It is distinct from the other issues exit codes (10 to 14).
const DuplicateSearchIncompleteExitCode = 15

// defaultDuplicateSearchCandidates and maxDuplicateSearchCandidates bound
// --max-candidates.
const (
	defaultDuplicateSearchCandidates = 1000
	maxDuplicateSearchCandidates     = 10000
)

// duplicateSearchIncompleteError reports an incomplete search with no
// match. It carries DuplicateSearchIncompleteExitCode through the
// ExitCode() hook in main.go.
type duplicateSearchIncompleteError struct {
	project string
	read    int
}

func (e *duplicateSearchIncompleteError) Error() string {
	return fmt.Sprintf("duplicate search in %s was incomplete after %d candidates: no issue with this title was found, but one may exist", e.project, e.read)
}

// ExitCode returns DuplicateSearchIncompleteExitCode.
func (e *duplicateSearchIncompleteError) ExitCode() int { return DuplicateSearchIncompleteExitCode }

// issueFindDuplicatesResult is the JSON output of
// "fullsend issues find-duplicates".
type issueFindDuplicatesResult struct {
	Tracker string `json:"tracker"`
	Project string `json:"project"`
	// Title is the normalized title that was compared.
	Title string `json:"title"`
	State string `json:"state"`
	// Found is true when Matches is non-empty.
	Found bool `json:"found"`
	// Complete is true when every candidate was read, so Found false
	// means no such issue exists (as of the search index's last update).
	Complete bool `json:"complete"`
	// CandidatesExamined is the number of candidate issues the tracker
	// returned and that were compared.
	CandidatesExamined int                         `json:"candidates_examined"`
	Matches            []issueDuplicateMatchResult `json:"matches"`
}

// issueDuplicateMatchResult is one matching issue.
type issueDuplicateMatchResult struct {
	Number int    `json:"number"`
	Key    string `json:"key,omitempty"` // Jira only: PROJ-<number>
	Title  string `json:"title"`
	URL    string `json:"url"`
	State  string `json:"state,omitempty"`
}

// issuesFindDuplicatesConfig holds the flags and test overrides for
// "fullsend issues find-duplicates".
type issuesFindDuplicatesConfig struct {
	trackerName   string
	project       string
	title         string
	state         string
	maxCandidates int
	token         string
	fullsendDir   string
	connection    string
	// expectJiraSite, when set, is the Jira site the resolved connection
	// must use (see checkExpectedJiraSite).
	expectJiraSite string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client or writing os.Stdout. Not set by CLI flag parsing.
	testClient       tracker.Client
	testWriter       io.Writer
	testConfigReader config.PerRepoConfigReader
	// testForgeClient, when non-nil, replaces newForgeTrackerClient for
	// GitHub and GitLab, so tests can observe the connection's base URL.
	testForgeClient func(trackerName, token, baseURL string) (tracker.Client, error)
}

func newIssuesFindDuplicatesCmd() *cobra.Command {
	var cfg issuesFindDuplicatesConfig

	cmd := &cobra.Command{
		Use:   "find-duplicates",
		Short: "Find issues whose title exactly matches a title",
		Long: `Searches one project of the selected tracker (GitHub, GitLab, or Jira)
for issues whose title is exactly --title, and prints the matches and
whether the search was complete as JSON. Use it before filing an issue
to avoid a duplicate. It searches the one project given by --project,
never several trackers at once.

Matching: both titles are compared after collapsing every run of white
space to one space and trimming the ends. The comparison is otherwise
exact, including case and punctuation. Pull and merge requests are never
matched. --state selects open, closed, or all issues (default all, so a
closed duplicate counts). On Jira an issue is closed when its status
category is Done.

The tracker's own search finds candidates and Fullsend compares the
titles. Callers never write JQL or provider search syntax: Fullsend picks
up to three of the title's longer plain words (letters and digits, not
stop words) as search terms, which every exact match contains, and
handles quoting, escaping, and pagination itself. A title with no such
word lists every issue in --state.

Completeness: at most --max-candidates candidates are read (GitHub's
search returns at most 1,000 per query). "complete" is true only when the
tracker reported that no further candidate exists. Exit status:
  0   a match was found ("found": true), or the search was complete and
      found none ("found": false, "complete": true)
  15  no match was found but the search was incomplete; the JSON is still
      printed, and its absence of matches proves nothing
  1   the search failed (credentials, network, provider error); nothing
      is printed on stdout
Tracker search indexes lag recent writes, so an issue created moments
ago can be missing even from a complete search. A caller that creates
issues must also remember the titles it created earlier in the same run.

For GitHub/GitLab, --project is "owner/repo" (GitLab: the full project
path). For Jira, --project is the project key and defaults to
tracker.jira.project. --connection selects a named connection of the
--tracker kind whose base_url selects the GitHub or GitLab instance, as
for "issues create"; Jira uses connections.jira (or tracker.jira) and
the FULLSEND_JIRA_* credentials.` + expectJiraSiteHelp,
		Example: `  # Before filing, check for an issue with the same title in any state
  fullsend issues find-duplicates --tracker github --project acme/widgets \
    --title "Retro: flaky e2e timeout in checkout"

  # Jira, open issues only, using the project from config.yaml
  fullsend issues find-duplicates --tracker jira --fullsend-dir .fullsend \
    --title "Retro: flaky e2e timeout in checkout" --state open

  # In a script: 0 = answer known, 15 = incomplete, anything else = failure
  if out=$(fullsend issues find-duplicates --tracker gitlab --project grp/app --title "$t"); then
    jq -r '.matches[0].url // empty' <<<"$out"
  fi`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesFindDuplicates(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", projectFlagUsage)
	cmd.Flags().StringVar(&cfg.title, "title", "", "issue title to look for (required)")
	cmd.Flags().StringVar(&cfg.state, "state", tracker.IssueStateAll, "issue state to search: open, closed, or all")
	cmd.Flags().IntVar(&cfg.maxCandidates, "max-candidates", defaultDuplicateSearchCandidates, fmt.Sprintf("most candidate issues to read (1-%d); a search cut short is reported incomplete", maxDuplicateSearchCandidates))
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	cmd.Flags().StringVar(&cfg.connection, "connection", "", "named connection in config.yaml whose base_url applies; its kind must match --tracker (default: the connection named after --tracker)")
	addExpectJiraSiteFlag(cmd, &cfg.expectJiraSite)
	_ = cmd.MarkFlagRequired("title")

	return cmd
}

func runIssuesFindDuplicates(ctx context.Context, cfg *issuesFindDuplicatesConfig) error {
	if tracker.NormalizeTitle(cfg.title) == "" {
		return fmt.Errorf("--title must not be empty")
	}
	state := strings.ToLower(strings.TrimSpace(cfg.state))
	if !slices.Contains([]string{tracker.IssueStateOpen, tracker.IssueStateClosed, tracker.IssueStateAll}, state) {
		return fmt.Errorf("--state must be open, closed, or all, got %q", cfg.state)
	}
	if cfg.maxCandidates < 1 || cfg.maxCandidates > maxDuplicateSearchCandidates {
		return fmt.Errorf("--max-candidates must be between 1 and %d, got %d", maxDuplicateSearchCandidates, cfg.maxCandidates)
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if err := checkExpectedJiraSite(trackerName, cfg.expectJiraSite, cfg.fullsendDir, cfg.testConfigReader); err != nil {
		return err
	}
	project, err := resolveIssueProject(trackerName, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if trackerName != trackerJira && !validForgeProject(trackerName, project) {
		if trackerName == trackerGitHub {
			return fmt.Errorf("--project %q must be owner/repo for --tracker github", project)
		}
		return fmt.Errorf("--project %q must be a full project path (group/project) for --tracker gitlab", project)
	}

	tc := cfg.testClient
	if tc == nil {
		// The same connection selection as "issues create", so a lookup
		// before a create reads the instance the create writes to.
		ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
		conn, err := selectIssueConnection(ec, trackerName, cfg.connection)
		if err != nil {
			return err
		}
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

	searcher, ok := tc.(tracker.TitleSearcher)
	if !ok {
		return &issueOperationUnsupportedError{
			msg: fmt.Sprintf("--tracker %s client cannot search issues by title: %v", trackerName, tracker.ErrNotSupported),
		}
	}
	found, err := tracker.FindIssuesByTitle(ctx, searcher, project, cfg.title, tracker.TitleMatchOptions{
		State:      state,
		MaxResults: cfg.maxCandidates,
	})
	if err != nil {
		return fmt.Errorf("searching issues in %s: %w", project, err)
	}

	result := issueFindDuplicatesResult{
		Tracker:            trackerName,
		Project:            project,
		Title:              found.Title,
		State:              state,
		Found:              len(found.Matches) > 0,
		Complete:           found.Complete,
		CandidatesExamined: found.Examined,
		Matches:            make([]issueDuplicateMatchResult, len(found.Matches)),
	}
	for i, m := range found.Matches {
		result.Matches[i] = issueDuplicateMatchResult{
			Number: m.Number,
			Key:    m.Key,
			Title:  m.Title,
			URL:    m.URL,
			State:  m.State,
		}
	}

	w := cfg.testWriter
	if w == nil {
		w = os.Stdout
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		return err
	}
	if !result.Found && !result.Complete {
		return &duplicateSearchIncompleteError{project: project, read: found.Examined}
	}
	return nil
}
