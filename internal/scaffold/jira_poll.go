package scaffold

import (
	"fmt"
	"slices"
	"strings"
)

// JiraPollCallerPath is the repository path of the Fullsend-managed GitHub
// Jira poll caller (#9109). `repos install` writes it while the effective
// Jira discovery is enabled (a Jira entity source with discovery enabled,
// including tracker.jira.poll.enabled: true normalized in memory) and
// removes it otherwise.
const JiraPollCallerPath = ".github/workflows/fullsend-poll-jira.yml"

// jiraPollCallerTemplate is the embedded template rendered to
// JiraPollCallerPath for pins without the direct path: the poll returns the
// cycle's records as one dispatch matrix.
const jiraPollCallerTemplate = "templates/jira-poll-per-repo.yaml"

// jiraPollDirectCallerTemplate is the template rendered instead when the
// pin has the direct poll workflow and its record checker: the
// poll sends each record back to the caller as a workflow_dispatch event,
// and the run it starts checks the record and dispatches it (#9746).
const jiraPollDirectCallerTemplate = "templates/jira-poll-direct-per-repo.yaml"

// JiraPollDirectWorkflow is the reusable workflow that polls and sends
// signed records directly to the GitHub caller.
const JiraPollDirectWorkflow = "reusable-poll-jira-direct.yml"

// JiraPollCallerMarker is the line that marks a workflow at
// JiraPollCallerPath as Fullsend-managed. A file there without it is
// user-owned (for example one copied from the Jira integration guide), and
// `repos install` never rewrites or deletes it.
const JiraPollCallerMarker = "# fullsend-component: jira-poll"

// jiraPollEmailSecretLine forwards FULLSEND_JIRA_EMAIL to the poll job. The
// same secret is forwarded separately to reusable-dispatch for Jira status
// writes; only the poll-job copy is omitted when there is no email.
const jiraPollEmailSecretLine = "      FULLSEND_JIRA_EMAIL: ${{ secrets.FULLSEND_JIRA_EMAIL }}\n"

// jiraPollOAuthSecretLines forward the Jira OAuth 2.0 client credentials to
// the poll and dispatch jobs. A reusable workflow pinned to a ref from before
// OAuth support does not declare these secrets, and GitHub rejects a caller
// that passes an undeclared secret, so they are rendered only when the
// repository uses OAuth.
var jiraPollOAuthSecretLines = []string{
	"      FULLSEND_JIRA_CLIENT_ID: ${{ secrets.FULLSEND_JIRA_CLIENT_ID }}\n",
	"      FULLSEND_JIRA_CLIENT_SECRET: ${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}\n",
}

// JiraAuthorizationSecrets are the secrets the managed GitHub Jira poll
// caller can forward to the poll job for the jira authorization provider's
// groups_from and accounts_from lists (#9132). The managed caller cannot pass
// any other variable to the poller.
var JiraAuthorizationSecrets = []string{
	"FULLSEND_JIRA_WRITE_GROUPS",
	"FULLSEND_JIRA_WRITE_ACCOUNTS",
	"FULLSEND_JIRA_TRIAGE_GROUPS",
	"FULLSEND_JIRA_TRIAGE_ACCOUNTS",
}

// jiraPollSecretLine is the caller line that forwards secret name.
func jiraPollSecretLine(name string) string {
	return "      " + name + ": ${{ secrets." + name + " }}\n"
}

// JiraPollCallerMode selects the managed caller template.
type JiraPollCallerMode string

const (
	JiraPollMatrix JiraPollCallerMode = "matrix"
	JiraPollDirect JiraPollCallerMode = "direct"
)

// RenderJiraPollCaller renders the managed GitHub Jira poll caller. Its
// reusable workflows are pinned to the upstream ref in opts; the caller
// always references the upstream repository, so it does not depend on a
// vendored copy of reusable-poll-jira.yml. emailConfigured controls whether
// FULLSEND_JIRA_EMAIL reaches the poll job. The dispatch job forwards Jira
// credentials to Jira-originated Fullsend status updates only. oauthConfigured
// controls whether the OAuth client credentials are forwarded; a token-only
// caller omits them so it stays valid against reusable workflows pinned to a
// ref that predates OAuth support. authorizationSecrets lists the
// JiraAuthorizationSecrets the poll job receives; the others are omitted for
// the same reason, so a caller whose config reads none of them is unchanged.
// Any other name is ignored: the caller cannot forward it.
func RenderJiraPollCaller(opts RenderOptions, emailConfigured, oauthConfigured bool, authorizationSecrets []string, mode JiraPollCallerMode) ([]byte, error) {
	var template string
	switch mode {
	case JiraPollMatrix:
		template = jiraPollCallerTemplate
	case JiraPollDirect:
		template = jiraPollDirectCallerTemplate
	default:
		return nil, fmt.Errorf("unknown Jira poll caller mode %q", mode)
	}
	raw, err := FullsendRepoFile(template)
	if err != nil {
		return nil, fmt.Errorf("loading Jira poll caller template: %w", err)
	}
	out := string(raw)
	if strings.Count(out, jiraPollEmailSecretLine) != 2 {
		return nil, fmt.Errorf("the Jira poll caller template must forward FULLSEND_JIRA_EMAIL to the poll and dispatch jobs")
	}
	if !emailConfigured {
		out = strings.Replace(out, jiraPollEmailSecretLine, "", 1)
	}
	for _, line := range jiraPollOAuthSecretLines {
		if strings.Count(out, line) != 2 {
			return nil, fmt.Errorf("the Jira poll caller template must forward the Jira OAuth client credentials to the poll and dispatch jobs")
		}
		if !oauthConfigured {
			out = strings.ReplaceAll(out, line, "")
		}
	}
	for _, name := range JiraAuthorizationSecrets {
		line := jiraPollSecretLine(name)
		if strings.Count(out, line) != 1 {
			return nil, fmt.Errorf("the Jira poll caller template must forward %s to the poll job", name)
		}
		if !slices.Contains(authorizationSecrets, name) {
			out = strings.Replace(out, line, "", 1)
		}
	}
	upstream := opts
	upstream.Vendored = false
	out = strings.ReplaceAll(out, "__REUSABLE_WORKFLOW__", upstreamReusableWorkflowUses("reusable-poll-jira.yml", upstream))
	out = strings.ReplaceAll(out, "__REUSABLE_DIRECT_POLL__", upstreamReusableWorkflowUses(JiraPollDirectWorkflow, upstream))
	out = strings.ReplaceAll(out, "__REUSABLE_DISPATCH__", reusableDispatchUses(upstream))
	out = strings.ReplaceAll(out, "__GH_RUNNER__", resolvedRunner(upstream))
	return PrependManagedHeader(template, []byte(out)), nil
}

// IsManagedJiraPollCaller reports whether content is a Fullsend-managed Jira
// poll caller: one of its lines is JiraPollCallerMarker.
func IsManagedJiraPollCaller(content []byte) bool {
	for _, line := range strings.Split(string(content), "\n") {
		if strings.TrimSpace(line) == JiraPollCallerMarker {
			return true
		}
	}
	return false
}

// upstreamReusableWorkflowUses returns the uses: value of the named reusable
// workflow in the upstream repository (opts.UpstreamRepo, defaulting to
// config.DefaultUpstreamRepo) at the ref in opts.
func upstreamReusableWorkflowUses(name string, opts RenderOptions) string {
	ref := resolvedRef(opts)
	uses := resolvedUpstreamRepo(opts) + "/.github/workflows/" + name + "@" + ref
	if opts.UpstreamTag != "" && opts.UpstreamTag != ref {
		uses += "  # " + opts.UpstreamTag
	}
	return uses
}
