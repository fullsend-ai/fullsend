package cli

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

// githubDispatchWindow is how long after the CLI starts a jira-poll cycle
// with --dispatch-workflow may still send records. The poll job's default
// timeout is 15 minutes (reusable-poll-jira.yml) and reading takes at most
// 5 (the cycle time limit), so sending stops with time left to commit the
// checkpoints. A record not sent by then keeps its issue's lastCheck.
const githubDispatchWindow = 10 * time.Minute

// The variables the jira-record input driver reads: the inputs of the
// workflow_dispatch event a --dispatch-workflow poll sent. A workflow
// passes them through env, so no shell parses their text.
const (
	jiraRecordEnv          = "FULLSEND_JIRA_RECORD"
	jiraRecordSignatureEnv = "FULLSEND_JIRA_RECORD_SIGNATURE"
)

// workflowRef is a parsed github.workflow_ref: the workflow file
// .github/workflows/<file> of owner/repo, on branch.
type workflowRef struct {
	owner, repo, file, branch string
}

// parseWorkflowRef parses github.workflow_ref, which names the workflow
// file that started the run, and inside a reusable workflow its caller:
// owner/repo/.github/workflows/<file>@refs/heads/<branch>.
func parseWorkflowRef(raw string) (workflowRef, error) {
	path, branch, isBranch := strings.Cut(raw, "@refs/heads/")
	owner, rest, _ := strings.Cut(path, "/")
	repo, rest, _ := strings.Cut(rest, "/")
	file, isWorkflow := strings.CutPrefix(rest, ".github/workflows/")
	if !isBranch || branch == "" || owner == "" || repo == "" || !isWorkflow || file == "" || strings.Contains(file, "/") {
		return workflowRef{}, fmt.Errorf("--dispatch-workflow %q must be the github.workflow_ref of a branch run: owner/repo/.github/workflows/<file>@refs/heads/<branch>", raw)
	}
	return workflowRef{owner: owner, repo: repo, file: file, branch: branch}, nil
}

// jiraPollClients makes the clients a jira-poll cycle talks to. runJiraPoll
// takes them as a parameter, so a test runs the command's own composition
// with fakes; the command passes defaultJiraPollClients.
type jiraPollClients struct {
	jira     func(jiraPollSettings) (jirapoll.JiraClient, error)
	dispatch func() (jiradispatch.WorkflowDispatcher, error) // the GitHub client --dispatch-workflow sends with
}

func defaultJiraPollClients() jiraPollClients {
	return jiraPollClients{
		jira:     func(s jiraPollSettings) (jirapoll.JiraClient, error) { return buildJiraClient(s, os.Getenv) },
		dispatch: newDispatchClient,
	}
}

// newDispatchClient is the GitHub client --dispatch-workflow sends with:
// the token the CLI resolves (GH_TOKEN in the poll job), on the API of the
// GitHub instance the runner names. A runner that names an instance whose
// API the CLI cannot use, such as an emulator over plain HTTP, is refused:
// the client would otherwise send the records and the token to
// api.github.com in its place.
func newDispatchClient() (jiradispatch.WorkflowDispatcher, error) {
	if server := strings.TrimSpace(os.Getenv("GITHUB_SERVER_URL")); server != "" && configuredGitHubAPIURL() == "" {
		if u, err := url.Parse(server); err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
			return nil, fmt.Errorf("GITHUB_SERVER_URL %q names a GitHub instance whose API this CLI cannot use (it needs https and GITHUB_API_URL set to that instance's API), so the records are not sent to api.github.com instead", server)
		}
	}
	token, err := resolveToken()
	if err != nil {
		return nil, err
	}
	return newConfiguredHostGitHubClient(token), nil
}

// newGitHubRecordDispatcher builds the output driver --dispatch-workflow
// selects: each record goes, signed with FULLSEND_DISPATCH_SECRET, to the
// workflow in ref as a workflow_dispatch event, sent with the client
// newClient makes.
func newGitHubRecordDispatcher(ref workflowRef, getenv func(string) string, newClient func() (jiradispatch.WorkflowDispatcher, error)) (jiradispatch.GitHubDispatcher, error) {
	secret := getenv(forge.SecretDispatch)
	if secret == "" {
		return jiradispatch.GitHubDispatcher{}, fmt.Errorf("%s is required with --dispatch-workflow: the record's run rejects an unsigned record", forge.SecretDispatch)
	}
	client, err := newClient()
	if err != nil {
		return jiradispatch.GitHubDispatcher{}, fmt.Errorf("--dispatch-workflow sends records to GitHub: %w", err)
	}
	return jiradispatch.GitHubDispatcher{
		Client:   client,
		Owner:    ref.owner,
		Repo:     ref.repo,
		Workflow: ref.file,
		Ref:      ref.branch,
		Secret:   secret,
		Deadline: time.Now().Add(githubDispatchWindow),
	}, nil
}

// jiraPollGitHubOptions is jiraPollOptions for a GitHub target. With a
// dispatcher (--dispatch-workflow), the poll sends the records itself and
// first screens them for the values of the Jira credentials, so no
// credential leaves the poll job inside a record.
func jiraPollGitHubOptions(args jiraPollArgs, matcher *celMatcher, dispatcher jirapoll.RecordDispatcher, getenv func(string) string) jirapoll.Options {
	opts := jiraPollOptions(args, matcher, getenv)
	if dispatcher == nil {
		return opts
	}
	opts.Dispatcher = dispatcher
	n := jira.DefaultCredentialEnvNames
	opts.Credentials = map[string]string{}
	for _, name := range []string{n.Token, n.Email, n.ClientID, n.ClientSecret} {
		opts.Credentials[name] = getenv(name)
	}
	return opts
}

// runJiraRecord is the jira-record input driver, the record's run's side
// of --dispatch-workflow: it checks the record's signature, which must not
// have expired, with FULLSEND_DISPATCH_SECRET for GITHUB_REPOSITORY and
// writes the record to outputPath as a one-record dispatch file, the format
// jira-poll writes.
func runJiraRecord(outputPath string, getenv func(string) string) error {
	if outputPath == "" {
		return fmt.Errorf("--output is required for --input-driver jira-record")
	}
	secret, repo := getenv(forge.SecretDispatch), getenv("GITHUB_REPOSITORY")
	if secret == "" || repo == "" {
		return fmt.Errorf("--input-driver jira-record needs %s and GITHUB_REPOSITORY", forge.SecretDispatch)
	}
	record, err := jiradispatch.VerifyRecord(secret, repo, getenv(jiraRecordEnv), getenv(jiraRecordSignatureEnv), time.Now())
	if err != nil {
		return fmt.Errorf("%s: %w", jiraRecordEnv, err)
	}
	return jirapoll.WriteDispatchFile(outputPath, []jirapoll.DispatchRecord{record})
}
