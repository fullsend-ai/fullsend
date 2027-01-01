package cli

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/poll"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func newPollCmd() *cobra.Command {
	var (
		forgeFlag   string
		inputDriver string
		projectPath string
		gitlabURL   string
		outputPath  string
		fullsendDir string
		jiraURL     string
		jiraProject string
		jqlOverride string
		targetRepo  string
		targetForge string
		modeFlag    string

		dispatchWorkflow string

		printDispatchRoutes bool
	)

	cmd := &cobra.Command{
		Use:   "poll",
		Short: "Poll forge or external tracker APIs for new events and dispatch agent stages",
		RunE: func(cmd *cobra.Command, args []string) error {
			if printDispatchRoutes {
				// Capability probe for the GitLab job scripts (#8438): a CLI
				// that predates the FULLSEND_GITLAB_DISPATCH_ROUTE selector
				// rejects this flag as unknown, so a nonzero exit or a missing
				// route name means the route is unsupported.
				for _, route := range supportedGitLabDispatchRoutes {
					fmt.Fprintln(cmd.OutOrStdout(), route)
				}
				return nil
			}
			if dispatchWorkflow != "" && (inputDriver != "jira-poll" || targetForge != jirapoll.TargetForgeGitHub) {
				return fmt.Errorf("--dispatch-workflow works only with --input-driver jira-poll --target-forge %s", jirapoll.TargetForgeGitHub)
			}
			if inputDriver == "jira-record" {
				return runJiraRecord(outputPath, os.Getenv)
			}
			if inputDriver == "jira-poll" {
				if targetForge == jirapoll.TargetForgeGitLab {
					return runJiraPollGitLab(cmd, jiraPollGitLabFlags{
						jiraURL:     jiraURL,
						jiraProject: jiraProject,
						jqlOverride: jqlOverride,
						targetRepo:  targetRepo,
						projectPath: projectPath,
						gitlabURL:   gitlabURL,
						outputPath:  outputPath,
						fullsendDir: fullsendDir,
					})
				}
				if targetForge != jirapoll.TargetForgeGitHub {
					return fmt.Errorf("--target-forge must be %q or %q (got %q)", jirapoll.TargetForgeGitHub, jirapoll.TargetForgeGitLab, targetForge)
				}
				return runJiraPoll(cmd, jiraURL, jiraProject, jqlOverride, targetRepo, outputPath, fullsendDir, dispatchWorkflow, defaultJiraPollClients())
			}

			if inputDriver == "gitlab-webhook" {
				return runGitLabWebhook(cmd, projectPath, gitlabURL, fullsendDir)
			}

			if forgeFlag != "gitlab" {
				return fmt.Errorf("poll command supports --forge gitlab, --input-driver jira-poll, --input-driver jira-record, or --input-driver gitlab-webhook (got forge=%q, input-driver=%q)", forgeFlag, inputDriver)
			}

			sel, forgeToken, err := resolveGitLabPollerCredential(os.Getenv)
			if err != nil {
				return err
			}
			logGitLabRoleDiagnostics(sel, ui.New(cmd.ErrOrStderr()))

			if projectPath == "" {
				projectPath = os.Getenv("CI_PROJECT_PATH")
			}
			if projectPath == "" {
				return fmt.Errorf("--project or CI_PROJECT_PATH is required")
			}

			// Resolve poll mode from flag or environment variable.
			mode := modeFlag
			if mode == "" {
				mode = os.Getenv(forge.VarPollMode)
			}
			if mode != "" && mode != "slash" && mode != "events" {
				return fmt.Errorf("invalid poll mode %q: must be \"slash\" or \"events\"", mode)
			}

			glClient, err := gitlab.New(forgeToken, gitlab.WithBaseURL(gitlabURL))
			if err != nil {
				return fmt.Errorf("create GitLab client: %w", err)
			}
			pollClient := gitlab.NewPollClient(glClient)

			botUserID, err := pollClient.GetAuthenticatedUserID(cmd.Context())
			if err != nil {
				return wrapGitLabAuthFailure(sel, fmt.Errorf("resolve bot user ID: %w", err))
			}
			analystUserID, err := gitlabAnalystUserID(os.Getenv)
			if err != nil {
				return err
			}
			coderUserID, err := gitlabCoderUserID(os.Getenv)
			if err != nil {
				return err
			}

			// Build the event router from config + agents-repo known agents.
			router, err := buildRouter(fullsendDir)
			if err != nil {
				return fmt.Errorf("build event router: %w", err)
			}

			pipelineRef := os.Getenv("CI_COMMIT_REF_NAME")
			if pipelineRef == "" {
				pipelineRef = os.Getenv("CI_DEFAULT_BRANCH")
			}
			if pipelineRef == "" {
				return fmt.Errorf("CI_COMMIT_REF_NAME or CI_DEFAULT_BRANCH is required for pipeline dispatch")
			}

			childJobToken, err := gitlabChildDispatchJobToken(os.Getenv)
			if err != nil {
				return err
			}

			opts := poll.Options{
				BotUserID:             botUserID,
				AnalystUserID:         analystUserID,
				CoderUserID:           coderUserID,
				GitLabURL:             gitlabURL,
				PipelineRef:           pipelineRef,
				PollJobURL:            os.Getenv("CI_JOB_URL"),
				DispatchSecret:        os.Getenv("FULLSEND_DISPATCH_SECRET"),
				Mode:                  mode,
				ChildDispatchJobToken: childJobToken,
				FixBotIterationCap:    logGitLabFixBotIterationCap(fullsendDir),
			}

			poller := poll.New(pollClient, router, projectPath, opts)
			return wrapGitLabAuthFailure(sel, poller.Run(cmd.Context()))
		},
	}

	cmd.Flags().BoolVar(&printDispatchRoutes, "print-dispatch-routes", false, "Print the GitLab agent dispatch routes this CLI supports (one per line) and exit; used by the job scripts to detect an older CLI before selecting a route")
	cmd.Flags().StringVar(&forgeFlag, "forge", "", "Forge platform (gitlab)")
	cmd.Flags().StringVar(&inputDriver, "input-driver", "", "Poll input driver (jira-poll, jira-record or gitlab-webhook)")
	cmd.Flags().StringVar(&projectPath, "project", "", "GitLab project path (default: $CI_PROJECT_PATH for --forge gitlab and for --input-driver jira-poll --target-forge gitlab; required for --input-driver gitlab-webhook)")
	cmd.Flags().StringVar(&gitlabURL, "gitlab-url", "https://gitlab.com", "GitLab instance URL")
	cmd.Flags().StringVar(&outputPath, "output", "", "Path to write dispatches JSON (jira-poll and jira-record only; required for jira-record and for --target-forge github without --dispatch-workflow, optional for --target-forge gitlab; ignored by --forge gitlab)")
	cmd.Flags().StringVar(&fullsendDir, "fullsend-dir", "", "path to the .fullsend configuration directory")
	_ = cmd.MarkFlagRequired("fullsend-dir")
	// --jira-url, --jira-project, and --jql are no longer supported: the
	// jira-poll driver reads these settings from tracker.jira (#9077). The
	// flags stay registered, hidden, so a stale invocation fails with a
	// migration hint instead of a bare "unknown flag" error.
	cmd.Flags().StringVar(&jiraURL, "jira-url", "", "Removed: set tracker.jira.base_url in config.yaml")
	cmd.Flags().StringVar(&jiraProject, "jira-project", "", "Removed: set tracker.jira.project in config.yaml")
	cmd.Flags().StringVar(&jqlOverride, "jql", "", "Removed: set tracker.jira.poll.query in config.yaml")
	for _, name := range []string{"jira-url", "jira-project", "jql"} {
		_ = cmd.Flags().MarkHidden(name)
	}
	cmd.Flags().StringVar(&targetRepo, "target-repo", "", "GitHub owner/repo slug where agents run, without '..' (default: $GITHUB_REPOSITORY; jira-poll with --target-forge github only)")
	cmd.Flags().StringVar(&targetForge, "target-forge", jirapoll.TargetForgeGitHub, "Forge the jira-poll driver dispatches agents to: 'github' (write --output for reusable-dispatch.yml) or 'gitlab' (start the project's protected agent pipelines; uses --project and --gitlab-url)")
	cmd.Flags().StringVar(&modeFlag, "mode", "", "Poll mode: 'slash' (slash commands only) or 'events' (labels, merges, non-slash notes)")
	// A workflow passes its github.workflow_ref here; each record run it
	// starts reads its record with --input-driver jira-record.
	cmd.Flags().StringVar(&dispatchWorkflow, "dispatch-workflow", "", "Send each dispatch record, signed with FULLSEND_DISPATCH_SECRET, to this workflow (github.workflow_ref) as a workflow_dispatch event instead of writing --output (jira-poll with --target-forge github only)")
	_ = cmd.Flags().MarkHidden("dispatch-workflow")
	cmd.MarkFlagsOneRequired("forge", "input-driver")

	cmd.Hidden = true
	return cmd
}

func runJiraPoll(cmd *cobra.Command, jiraURL, jiraProject, jqlOverride, targetRepo, outputPath, fullsendDir, dispatchWorkflow string, clients jiraPollClients) error {
	settings, err := loadJiraPollSettings(fullsendDir, jiraURL, jiraProject, jqlOverride)
	if err != nil {
		return err
	}
	args, err := validateJiraPollArgs(settings, targetRepo, outputPath, fullsendDir, dispatchWorkflow)
	if err != nil {
		return err
	}
	if !settings.enabled {
		return skipDisabledJiraPoll(cmd, args.outputPath)
	}
	var dispatcher jirapoll.RecordDispatcher
	if args.workflow != (workflowRef{}) {
		if dispatcher, err = newGitHubRecordDispatcher(args.workflow, os.Getenv, clients.dispatch); err != nil {
			return err
		}
	}

	jiraClient, err := clients.jira(args.jira)
	if err != nil {
		return fmt.Errorf("create Jira client: %w", err)
	}

	matcher, err := newCELMatcher(cmd.Context(), args.fullsendDir)
	if err != nil {
		return fmt.Errorf("build CEL matcher: %w", err)
	}

	opts := jiraPollGitHubOptions(args, matcher, dispatcher, os.Getenv)
	if opts.SharedJira {
		// Without a GitHub client every visibility is unknown, which
		// fails safe: names stay withheld and repo-finder is led only
		// where every candidate is known to be public.
		if fc, err := clients.forge(); err != nil {
			log.Printf("WARNING: shared_jira cannot read repository visibility from GitHub (%v); every repository's visibility counts as unknown (ADR 0186)", redactFeedback(err.Error(), nil))
		} else if opts.RepoVisibility, err = jiraPollVisibility(jirapoll.RunTarget{Forge: jirapoll.TargetForgeGitHub, Repo: args.targetRepo}, repos.ForgeGitHub, fc); err != nil {
			return err
		}
	}
	poller := jirapoll.New(jiraClient, matcher, opts)
	return poller.Run(cmd.Context())
}

// runGitLabWebhook is the gitlab-webhook input driver (ADR 0125): it
// reads the native webhook body from GitLab's file-type TRIGGER_PAYLOAD
// variable and dispatches the validated, routed events through the
// poller's dispatch spine with the poller-role credential, deduplicated
// against the poller's per-mode state (see poll.Poller.RunWebhook).
//
// The project path must be passed explicitly with --project: unlike the
// cron poll path there is no CI_PROJECT_PATH fallback, because a trigger
// caller can override that variable and the dispatcher job pins the
// project from its CI_JOB_TOKEN job record instead.
func runGitLabWebhook(cmd *cobra.Command, projectPath, gitlabURL, fullsendDir string) error {
	sel, forgeToken, err := resolveGitLabPollerCredential(os.Getenv)
	if err != nil {
		return err
	}
	logGitLabRoleDiagnostics(sel, ui.New(cmd.ErrOrStderr()))

	if projectPath == "" {
		return fmt.Errorf("--project is required for --input-driver gitlab-webhook")
	}

	pipelineRef := os.Getenv("CI_COMMIT_REF_NAME")
	if pipelineRef == "" {
		pipelineRef = os.Getenv("CI_DEFAULT_BRANCH")
	}
	if pipelineRef == "" {
		return fmt.Errorf("CI_COMMIT_REF_NAME or CI_DEFAULT_BRANCH is required for pipeline dispatch")
	}

	payloadPath := os.Getenv("TRIGGER_PAYLOAD")
	if payloadPath == "" {
		return fmt.Errorf("TRIGGER_PAYLOAD is required for --input-driver gitlab-webhook")
	}
	raw, err := poll.ReadWebhookPayloadFile(payloadPath)
	if err != nil {
		return err
	}

	glClient, err := gitlab.New(forgeToken, gitlab.WithBaseURL(gitlabURL))
	if err != nil {
		return fmt.Errorf("create GitLab client: %w", err)
	}
	pollClient := gitlab.NewPollClient(glClient)

	botUserID, err := pollClient.GetAuthenticatedUserID(cmd.Context())
	if err != nil {
		return wrapGitLabAuthFailure(sel, fmt.Errorf("resolve bot user ID: %w", err))
	}
	analystUserID, err := gitlabAnalystUserID(os.Getenv)
	if err != nil {
		return err
	}
	coderUserID, err := gitlabCoderUserID(os.Getenv)
	if err != nil {
		return err
	}

	router, err := buildRouter(fullsendDir)
	if err != nil {
		return fmt.Errorf("build event router: %w", err)
	}

	childJobToken, err := gitlabChildDispatchJobToken(os.Getenv)
	if err != nil {
		return err
	}

	opts := poll.Options{
		BotUserID:             botUserID,
		AnalystUserID:         analystUserID,
		CoderUserID:           coderUserID,
		GitLabURL:             gitlabURL,
		PipelineRef:           pipelineRef,
		PollJobURL:            os.Getenv("CI_JOB_URL"),
		DispatchSecret:        os.Getenv("FULLSEND_DISPATCH_SECRET"),
		ChildDispatchJobToken: childJobToken,
		FixBotIterationCap:    logGitLabFixBotIterationCap(fullsendDir),
	}

	poller := poll.New(pollClient, router, projectPath, opts)
	return wrapGitLabAuthFailure(sel, poller.RunWebhook(cmd.Context(), raw))
}

// supportedGitLabDispatchRoutes are the VarGitLabDispatchRoute values this CLI
// honors, in the order `fullsend poll --print-dispatch-routes` prints them.
var supportedGitLabDispatchRoutes = []string{
	forge.GitLabDispatchRouteAPI,
	forge.GitLabDispatchRouteChildPipeline,
}

// gitlabRoleUserID is the shared parameterized resolver behind the
// Analyst (#8807) and Coder (#7421) role-ID readers: it reads a
// registered role identity's numeric GitLab user ID from envVar, which
// the poll and dispatcher job scripts export. Unset returns 0, which
// matches no author; when unsetWarning is non-empty it is logged once
// before that (pass "" for a silent unset). A malformed value is an
// error rather than a silent 0, since the scripts only export a
// validated positive integer.
func gitlabRoleUserID(getenv func(string) string, envVar, unsetWarning string) (int, error) {
	raw := getenv(envVar)
	if raw == "" {
		if unsetWarning != "" {
			log.Printf("WARNING: %s", unsetWarning)
		}
		return 0, nil
	}
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%s=%q is not a positive GitLab user ID", envVar, raw)
	}
	return id, nil
}

// gitlabAnalystUserID reads the registered Analyst identity's numeric GitLab
// user ID that the poll and dispatcher job scripts export (#8807). The poller
// retains a changes-requested marker note only when the Analyst authored it,
// because in distinct-role installations the Analyst is not the Poller whose
// credential this command holds. Unset returns 0 silently, which matches no
// author, so an older job script that does not export the ID keeps the
// marker filtered: an installation that never had the role simply sees no
// marker, which needs no rollout guidance.
func gitlabAnalystUserID(getenv func(string) string) (int, error) {
	return gitlabRoleUserID(getenv, forge.VarGitLabAnalystUserID, "")
}

// gitlabCoderUserID reads the registered Coder identity's numeric GitLab
// user ID that the poll and dispatcher job scripts export (#7421). The
// poller classifies an MR author as the coder identity — the one author
// exempt from the fullsend-fix opt-in gate on bot-triggered
// changes-requested markers — only when the author's ID matches it.
// Unset returns 0, which matches no author, so an older job script that
// does not export the ID keeps every MR author subject to the label
// gate (fail closed for the coder rather than fail open for everyone),
// and warns once: without the warning the coder's label-free review→fix
// loop silently pausing would read like policy rather than rollout
// skew.
func gitlabCoderUserID(getenv func(string) string) (int, error) {
	return gitlabRoleUserID(getenv, forge.VarGitLabCoderUserID,
		forge.VarGitLabCoderUserID+" is unset, so no MR author classifies as the coder: every bot-triggered changes-requested marker requires the fullsend-fix label until the poll job scripts export the Coder ID (re-run fullsend repos install)")
}

// gitlabChildDispatchJobToken resolves the agent dispatch route the GitLab
// poll and dispatcher job scripts selected (#8438). It returns the
// CI_JOB_TOKEN to start source=pipeline agent pipelines with when the
// route is forge.GitLabDispatchRouteChildPipeline, or "" for the Poller
// API route (unset or forge.GitLabDispatchRouteAPI). The child route
// without a job token, or an unrecognized route, is an error rather than
// a silent fallback: the scripts select the child route only when the
// pipeline is owned by the trigger-only account, and an API pipeline
// created by the Poller would then fail the agent's creator check.
func gitlabChildDispatchJobToken(getenv func(string) string) (string, error) {
	switch route := getenv(forge.VarGitLabDispatchRoute); route {
	case "", forge.GitLabDispatchRouteAPI:
		return "", nil
	case forge.GitLabDispatchRouteChildPipeline:
		token := getenv("CI_JOB_TOKEN")
		if token == "" {
			return "", fmt.Errorf("%s=%s requires CI_JOB_TOKEN", forge.VarGitLabDispatchRoute, forge.GitLabDispatchRouteChildPipeline)
		}
		return token, nil
	default:
		return "", fmt.Errorf("%s=%q is not a recognized dispatch route (expected unset, %q, or %q)", forge.VarGitLabDispatchRoute, route, forge.GitLabDispatchRouteAPI, forge.GitLabDispatchRouteChildPipeline)
	}
}

// jiraPollSettings are the Jira connection and poll settings the jira-poll
// driver reads from the canonical entity-source configuration
// (config.ResolveEntityConfig): the Jira sources with discovery enabled,
// whether translated from tracker.jira or declared under entity_sources.
// Agent entity bindings do not select them (#9903).
type jiraPollSettings struct {
	baseURL  string   // the Jira connection's base_url: the Jira site URL
	apiURL   string   // the Jira connection's api_url, or its default
	projects []string // the selected sources' projects; the poller scopes the query to exactly this set
	query    string   // the selected sources' query; for tracker.jira, poll.query or the default
	enabled  bool     // a selected source permits discovery (discovery: true, or tracker.jira.poll.enabled: true)
	sources  []string // the selected entity source names, for diagnostics
	// maxDispatches is the Jira connection's poll.max_dispatches_per_cycle,
	// or its default. It is a setting of the poller, not of a source.
	maxDispatches int
	// backfillWindow is the Jira connection's poll.backfill_window_hours, or
	// its default, as a duration. It is a setting of the poller too.
	backfillWindow time.Duration
	// sharedJira and repositoryURLField are the Jira connection's
	// poll.shared_jira and poll.repository_url_field (ADR 0186).
	sharedJira         bool
	repositoryURLField string
}

// loadJiraPollSettings resolves the Jira site, API gateway, project set, and
// query from the effective entity-source configuration (see
// config.EntityConfig.JiraDiscoveryScope). The config is the only source of
// these settings; legacy tracker.jira settings reach the poller through the
// canonical model as a one-project scope, and an explicit Jira source's
// projects list supplies the whole set. The poller always scopes the query
// to the project set, with any ORDER BY last. The removed --jira-url,
// --jira-project, and --jql flags are rejected with a pointer to the config
// fields, and environment variables such as JIRA_BASE_URL are not read.
func loadJiraPollSettings(fullsendDir, jiraURL, jiraProject, jql string) (jiraPollSettings, error) {
	var removed []string
	for _, f := range []struct{ flag, value string }{
		{"--jira-url", jiraURL}, {"--jira-project", jiraProject}, {"--jql", jql},
	} {
		if f.value != "" {
			removed = append(removed, f.flag)
		}
	}
	if len(removed) > 0 {
		return jiraPollSettings{}, fmt.Errorf("%s no longer supported: the jira-poll driver reads the Jira site, project, and query "+
			"from tracker.jira.base_url, tracker.jira.project, and tracker.jira.poll.query (or a Jira entity source) in config.yaml", strings.Join(removed, ", "))
	}
	cfg, err := config.LoadConfig(fullsendDir, config.LoadOpts{MissingOK: true})
	if err != nil {
		return jiraPollSettings{}, fmt.Errorf("load config: %w", err)
	}
	pr, ok := cfg.(config.PerRepoConfigReader)
	if !ok {
		return jiraPollSettings{}, fmt.Errorf("the jira-poll driver requires a per-repo config.yaml")
	}
	// The poller needs only Jira sources, which do not depend on the
	// configuration origin, so none is guessed from the runner.
	ec, err := config.ResolveEntityConfig(pr, nil)
	if err != nil {
		return jiraPollSettings{}, fmt.Errorf("invalid entity-source configuration: %w", err)
	}
	scope, err := ec.JiraDiscoveryScope()
	if err != nil {
		return jiraPollSettings{}, err
	}
	if scope.Enabled {
		if err := checkJiraPollScope(ec, scope); err != nil {
			return jiraPollSettings{}, err
		}
	}
	// The per-cycle limit and the backfill window are the scope connection's.
	// ResolveEntityConfig rejects out-of-range values on an explicit
	// connection, and JiraDiscoveryScope above returns the error of a
	// tracker.jira block with out-of-range values.
	maxDispatches, backfillHours := scope.Connection.JiraPollLimits()
	shared, repositoryURLField := scope.Connection.JiraSharedPoll()
	repositoryURLField = warnSharedJiraPoll(shared, repositoryURLField, scope.Query)
	return jiraPollSettings{
		baseURL:  scope.Connection.BaseURL,
		apiURL:   scope.Connection.EffectiveAPIURL(),
		projects: scope.Projects,
		query:    scope.Query,
		enabled:  scope.Enabled,
		sources:  scope.Sources,

		maxDispatches:  maxDispatches,
		backfillWindow: time.Duration(backfillHours) * time.Hour,

		sharedJira:         shared,
		repositoryURLField: repositoryURLField,
	}, nil
}

// jqlLabelsRe matches a JQL query that reads the labels field.
var jqlLabelsRe = regexp.MustCompile(`(?i)\blabels\b`)

// warnSharedJiraPoll logs the WARNINGs for a shared_jira setup that runs
// but does not work as ADR 0186 requires, and returns the repository field
// the poller reads: none with shared_jira off. A repository field left set
// with shared_jira off is ignored, so a rollback is one edit. With
// shared_jira on, a query that reads labels may require the request label,
// and a repository that polls after a faster one removed it then never
// registers: the query must find the issue without it.
func warnSharedJiraPoll(shared bool, repositoryURLField, query string) string {
	if !shared {
		if repositoryURLField != "" {
			log.Printf("WARNING: poll.repository_url_field is ignored while shared_jira is off (ADR 0186)")
		}
		return ""
	}
	if jqlLabelsRe.MatchString(query) {
		log.Printf("WARNING: with shared_jira, the poll query must find issues without the request label, but it reads labels: a repository that polls after another removed the label never registers for the issue; see \"Shared Jira projects\" in the Jira integration guide (ADR 0186)")
	}
	return repositoryURLField
}

// checkJiraPollScope refuses an enabled discovery scope that the poller
// cannot authenticate. buildJiraClient reads the default Jira credentials
// (the unsuffixed FULLSEND_JIRA_* set), which belong to the default
// connection named jira, declared explicitly as connections.jira or
// translated from tracker.jira (config.JiraCredentialSecretNamesFor). Any
// other Jira connection needs its own credential binding, which the poller
// does not select yet (#9904).
func checkJiraPollScope(ec *config.EntityConfig, scope *config.JiraDiscoveryScope) error {
	for _, name := range scope.Sources {
		if c := ec.Sources[name].Connection; c.Name != config.ConnectionKindJira {
			return fmt.Errorf("entity source %q uses Jira connection %q: the jira-poll driver uses the default Jira credentials (%s) only for the default connection named %s, and does not yet select credentials for other Jira connections; use connections.%s or tracker.jira",
				name, c.Name, jira.TokenEnvVar, config.ConnectionKindJira, config.ConnectionKindJira)
		}
	}
	// Verify the connection's endpoints before any credential is read: the
	// default credentials are sent only to an https site and API gateway
	// without embedded credentials. The scoped client then resolves the
	// site's tenant (cloud ID) from base_url through the public tenant_info
	// endpoint, without credentials, and sends the credentials only to
	// {api_url}/ex/jira/{cloudId}; a failed lookup fails closed before any
	// credentialed request. Config loading already rejects unsafe URLs, so
	// this is a second check at the point of use.
	return scope.Connection.ValidateJiraEndpoints()
}

// skipDisabledJiraPoll ends a jira-poll run without contacting Jira when no
// Jira source permits discovery (tracker.jira.poll.enabled is not true, or
// every Jira entity source sets discovery: false). When an output path is
// set it writes an empty dispatch list, as a cycle with no dispatches does,
// so a downstream dispatch step sees no work rather than a missing file.
func skipDisabledJiraPoll(cmd *cobra.Command, outputPath string) error {
	fmt.Fprintln(cmd.ErrOrStderr(), "Jira polling is disabled (tracker.jira.poll.enabled is not true in config.yaml, and every Jira entity source sets discovery: false); skipping the poll cycle")
	if outputPath == "" {
		return nil
	}
	if err := jirapoll.WriteDispatchFile(outputPath, nil); err != nil {
		return fmt.Errorf("write dispatches: %w", err)
	}
	return nil
}

// jiraPollArgs holds resolved arguments for runJiraPoll after env-var fallbacks.
type jiraPollArgs struct {
	jira        jiraPollSettings
	targetRepo  string
	outputPath  string
	fullsendDir string
	workflow    workflowRef // --dispatch-workflow; zero without it
}

// validTargetRepo matches "owner/repo" slugs (subgroup segments allowed,
// matching splitOwnerRepo). Validated up front because a slash-less value
// would otherwise flow into a silently malformed Jira entity-property
// namespace and into NormalizedEvent.Repo.
var validTargetRepo = regexp.MustCompile(`^[^/\s]+(/[^/\s]+)+$`)

// validateJiraPollArgs resolves the GITHUB_REPOSITORY fallback and
// validates the operational arguments of the jira-poll input driver for a
// GitHub target. It returns the resolved args or a validation error.
func validateJiraPollArgs(settings jiraPollSettings, targetRepo, outputPath, fullsendDir, dispatchWorkflow string) (jiraPollArgs, error) {
	if targetRepo == "" {
		targetRepo = os.Getenv("GITHUB_REPOSITORY")
	}
	if targetRepo == "" {
		return jiraPollArgs{}, fmt.Errorf("--target-repo or GITHUB_REPOSITORY is required")
	}
	if !validTargetRepo.MatchString(targetRepo) {
		return jiraPollArgs{}, fmt.Errorf("--target-repo %q must be an owner/repo slug", targetRepo)
	}
	// The repo becomes every event's normalized repo, which may not contain
	// "..": every event of the cycle would fail validation, so the poll
	// fails each cycle and never advances a checkpoint.
	if strings.Contains(targetRepo, "..") {
		return jiraPollArgs{}, fmt.Errorf("--target-repo %q must not contain '..'", targetRepo)
	}

	var workflow workflowRef
	switch {
	case dispatchWorkflow != "" && outputPath != "":
		// The poll workflow sends the dispatch file itself, so both
		// would start every agent twice.
		return jiraPollArgs{}, fmt.Errorf("--output and --dispatch-workflow cannot be used together: the records go to the dispatch file or to the workflow, not both")
	case dispatchWorkflow != "":
		var err error
		if workflow, err = parseWorkflowRef(dispatchWorkflow); err != nil {
			return jiraPollArgs{}, err
		}
	case outputPath == "":
		return jiraPollArgs{}, fmt.Errorf("--output is required: without it, a full poll cycle runs and checkpoints advance in Jira, but every dispatch is silently discarded")
	}

	return jiraPollArgs{
		jira:        settings,
		targetRepo:  targetRepo,
		outputPath:  outputPath,
		fullsendDir: fullsendDir,
		workflow:    workflow,
	}, nil
}

// buildJiraClient creates the poller's Jira client with the shared scoped
// constructor (jira.NewScoped): requests go through the configured API
// gateway. Either FULLSEND_JIRA_TOKEN is required, with FULLSEND_JIRA_EMAIL
// selecting bot-user Basic auth when set and service-account Bearer auth
// when absent, or FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET
// supply a service account's OAuth 2.0 client credentials. opts are passed
// to jira.NewScoped; production callers pass none.
func buildJiraClient(settings jiraPollSettings, getenv func(string) string, opts ...jira.Option) (*jira.LiveClient, error) {
	creds, err := jira.CredentialsFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	return jira.NewScoped(jira.ScopedConfig{BaseURL: settings.baseURL, APIURL: settings.apiURL}, creds, opts...)
}

// buildRouter constructs a HarnessRouter from config-registered agents
// and the known first-party agents available via agents-repo fallback.
// Used by the GitLab poll path which still uses hardcoded routing.
func buildRouter(fullsendDir string) (*dispatch.HarnessRouter, error) {
	cfg, err := config.LoadConfig(fullsendDir, config.LoadOpts{MissingOK: true})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	names := config.RoutedAgentNames(cfg.AgentEntries())

	return dispatch.NewHarnessRouter(names), nil
}

// gitlabFixBotIterationCap returns the poll.Options.FixBotIterationCap the
// GitLab poller checks before dispatching a bot-triggered fix pipeline. The
// shipped fix harness sets ITERATION_CAP to poll.DefaultFixBotIterationCap,
// so 0 (the default) is returned for an installation that uses it as-is.
// A local harness/fix.yaml or harness/fix.yml, or a config.yaml fix entry
// with a source or harness block, can change the cap the job enforces, so
// the pre-dispatch check is disabled (-1) there and the in-job check alone
// decides; the same applies when the config cannot be read.
func gitlabFixBotIterationCap(fullsendDir string) (int, string) {
	for _, name := range []string{"fix.yaml", "fix.yml"} {
		if _, err := os.Stat(filepath.Join(fullsendDir, "harness", name)); err == nil {
			return -1, "harness/" + name + " customizes the fix harness"
		}
	}
	cfg, err := config.LoadConfig(fullsendDir, config.LoadOpts{MissingOK: true})
	if err != nil {
		return -1, fmt.Sprintf("config could not be loaded: %v", err)
	}
	if entry, ok := config.AgentSettingsFor(cfg.AgentEntries(), "fix"); ok {
		if entry.Source != "" || len(entry.HarnessBlocks()) > 0 {
			return -1, "config.yaml customizes the fix harness"
		}
	}
	return 0, ""
}

// logGitLabFixBotIterationCap resolves gitlabFixBotIterationCap and logs
// why the pre-dispatch check is disabled when it is.
func logGitLabFixBotIterationCap(fullsendDir string) int {
	limit, why := gitlabFixBotIterationCap(fullsendDir)
	if why != "" {
		log.Printf("Fix iteration cap is not checked before dispatch (%s); the fix job enforces it", why)
	}
	return limit
}

// celMatcher evaluates events against harness CEL triggers, replacing
// the hardcoded HarnessRouter for the Jira poll path: the shared
// jiradispatch.Matcher over the config directory's triggered harnesses,
// with the dispatch gate policy the configured jira authorization
// provider implies. Candidates are loaded once at construction and
// reused for every event in the cycle.
type celMatcher struct {
	*jiradispatch.Matcher
	// jiraAuth is the jira authorization provider from config.yaml, or
	// nil when none is listed. It configures the poller's actor role
	// resolution and the gate's Jira label rule.
	jiraAuth *config.AuthorizationProvider
	// killSwitch records that the matcher has no candidates because the
	// kill switch is active, rather than because no agent is dispatchable.
	killSwitch bool
}

// celMatcher reports refused label requests through the embedded matcher.
var _ jirapoll.RefusalReporter = (*celMatcher)(nil)

// Match applies the dispatch gate policy the configured jira
// authorization provider implies and delegates to the shared
// jiradispatch.Matcher. The jira poll cycle calls Match serially, so
// refreshing the policy here keeps a directly-constructed matcher (a
// test, or a caller with its own provider) consistent with its jiraAuth.
func (m *celMatcher) Match(ctx context.Context, event *normevent.Event) ([]jirapoll.DispatchRecord, error) {
	m.Matcher.Auth = jiraAuthOptions(m.jiraAuth)
	return m.Matcher.Match(ctx, event)
}

// newCELMatcher loads harness files with CEL triggers from the config
// directory and returns a matcher that evaluates events against them.
func newCELMatcher(ctx context.Context, fullsendDir string) (*celMatcher, error) {
	cfg, err := config.LoadConfig(fullsendDir, config.LoadOpts{MissingOK: true})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if err := config.ValidateRuntimeAuthorization(cfg); err != nil {
		return nil, fmt.Errorf("invalid authorization config: %w", err)
	}
	var jiraAuth *config.AuthorizationProvider
	if pr, ok := cfg.(config.PerRepoConfigReader); ok {
		jiraAuth = pr.JiraAuthorization()
	}
	if cfg.IsKillSwitchActive() {
		// Kill switch active: return a matcher with no candidates so all
		// events are silently dropped (no dispatches).
		return &celMatcher{Matcher: &jiradispatch.Matcher{Auth: jiraAuthOptions(jiraAuth)}, jiraAuth: jiraAuth, killSwitch: true}, nil
	}
	// The effective agents: those registered with a source, plus the
	// built-in agents the config does not disable or replace, resolved
	// from the agents repository as fullsend run resolves them (#9503).
	candidates, err := harnessdispatch.ListEffectiveTriggeredHarnesses(ctx, fullsendDir, cfg, nil, newJiraBuiltinResolverFn())
	if err != nil {
		return nil, fmt.Errorf("list triggered harnesses: %w", err)
	}
	return &celMatcher{Matcher: &jiradispatch.Matcher{Candidates: candidates, Auth: jiraAuthOptions(jiraAuth)}, jiraAuth: jiraAuth}, nil
}

// DispatchCandidates names the agents the matcher evaluates events
// against, for the poller's no-match warning (jirapoll.CandidateReporter).
// An active kill switch drops every event on purpose, so it suppresses the
// warning.
func (m *celMatcher) DispatchCandidates() ([]string, bool) {
	if m.killSwitch {
		return nil, true
	}
	var names []string
	if m.Matcher != nil {
		for _, c := range m.Candidates {
			names = append(names, c.Name)
		}
	}
	return names, false
}

// newJiraBuiltinResolverFn returns the resolver the Jira matcher loads
// built-in agents with. Override in tests to resolve built-in harnesses
// from local files without the network.
var newJiraBuiltinResolverFn = func() harnessdispatch.BuiltinResolver {
	// Authenticated with the token fullsend run composes with
	// (GH_TOKEN, GITHUB_TOKEN or gh auth), so the ref lookup does not
	// depend on the anonymous API rate limit. Without a token it falls back
	// to anonymous access, as the agents repository is public. The client
	// is on the configured host when GITHUB_SERVER_URL and GITHUB_API_URL
	// agree, as for fullsend run, so the token never follows GITHUB_API_URL
	// alone.
	printer := ui.New(os.Stderr)
	token, err := resolveToken()
	if err != nil {
		printer.StepWarn("Git token not available; resolving built-in agents anonymously, which the API rate limit may refuse")
	}
	return agentsRepoBuiltinResolver(newConfiguredHostGitHubClient(token), printer)
}

// agentsRepoBuiltinResolver resolves built-in agents from the agents
// repository with the version-aware fallback fullsend run uses
// (tryAgentsRepoFallback): a release build reads its own release tag and
// other builds main, pinned to the commit the ref resolves to. The ref is
// resolved once, on first use, and every built-in is read from that commit,
// so a poll cycle makes one ref lookup however many built-ins it loads.
// The resolver is not safe for concurrent use.
func agentsRepoBuiltinResolver(forgeClient forge.Client, printer *ui.Printer) harnessdispatch.BuiltinResolver {
	var (
		pin      agentsRepoPin
		pinned   bool
		resolved bool
	)
	return func(ctx context.Context, name string, opts harness.ComposeOpts) (string, harness.ComposeOpts, bool) {
		normalized := strings.ToLower(name)
		if !defaultAgentsRepoKnownAgents[normalized] || forgeClient == nil {
			return "", opts, false
		}
		if !resolved {
			resolved = true
			pin, pinned = resolveAgentsRepoPin(ctx, forgeClient, printer)
		}
		if !pinned {
			return "", opts, false
		}
		// The configured host serves raw content from itself, so allow it
		// in the fetch policy, as fullsend run does.
		opts.FetchPolicy = withAgentsRepoHostAllowed(opts.FetchPolicy, forgeClient)
		path, dep, ok := fetchAgentsRepoFileAtPin(ctx, "harness/"+normalized+".yaml", pin, forgeClient, opts, printer, "agent "+name)
		if !ok {
			return "", opts, false
		}
		// Relative resources resolve against the harness URL, through the
		// configured host's API when the harness came from there.
		opts.SourceURL = dep.URL
		useAgentsRepoHostFetch(&opts, forgeClient)
		return path, opts, true
	}
}

// jiraAuthOptions returns the dispatch gate policy for the configured
// jira provider: with no jira entry, Jira label-added events take the
// per-harness role threshold as before; with an entry, they are authorized
// by Jira's Edit Issues permission under labels: jira_editors (the default)
// and take the role threshold under allowlist or project_roles, where the
// poller resolves the label author's role from that source.
func jiraAuthOptions(p *config.AuthorizationProvider) harnessdispatch.AuthOptions {
	return harnessdispatch.AuthOptions{
		JiraLabelsByEditPermission: p != nil &&
			p.EffectiveJiraLabels() == config.JiraLabelsEditors,
	}
}

// jiraPollOptions builds the poller options every jira-poll target forge
// shares: the Jira connection, the query, the output path and the jira
// authorization provider the matcher loaded, with any groups_from and
// accounts_from list read through getenv. Forge-specific callers set
// their own TargetForge, GitLabURL and Dispatcher on the result, so the
// authorization lists reach the poller on every target.
func jiraPollOptions(args jiraPollArgs, matcher *celMatcher, getenv func(string) string) jirapoll.Options {
	return jirapoll.Options{
		TargetRepo:  args.targetRepo,
		JiraBaseURL: args.jira.baseURL,
		// The resolved entity source's project set: a one-item set for
		// tracker.jira.project, so the search JQL is
		// config.JiraTrackingConfig.PollJQL's, or the explicit source's
		// whole projects list.
		JiraProjects: args.jira.projects,
		JQL:          args.jira.query,
		OutputPath:   args.outputPath,

		MaxDispatchesPerCycle:   args.jira.maxDispatches,
		FirstPollBackfillWindow: args.jira.backfillWindow,

		SharedJira:         args.jira.sharedJira,
		RepositoryURLField: args.jira.repositoryURLField,

		Authorization: jiraPollAuthorization(matcher.jiraAuth, getenv),
	}
}

// jiraPollAuthorization converts the jira authorization provider to the
// poller's option type, reading each groups_from and accounts_from list
// through getenv on every poll. An unset or empty variable leaves that list
// empty, which denies everyone it would have named, and logs a warning. A
// nil provider is the zero value. The resolved lists can identify people,
// so they are never logged.
func jiraPollAuthorization(p *config.AuthorizationProvider, getenv func(string) string) jirapoll.Authorization {
	if p == nil {
		return jirapoll.Authorization{}
	}
	list := func(role string, l *config.JiraActorList) jirapoll.ActorList {
		groups, accounts := l.Resolved(getenv)
		if l != nil {
			warnEmptyJiraEnvList(role+".groups_from", l.GroupsFrom, groups)
			warnEmptyJiraEnvList(role+".accounts_from", l.AccountsFrom, accounts)
		}
		return jirapoll.ActorList{Groups: groups, Accounts: accounts}
	}
	return jirapoll.Authorization{
		Configured:      true,
		Write:           list("write", p.Write),
		Triage:          list("triage", p.Triage),
		ListsConfigured: p.Write != nil || p.Triage != nil,
		Labels:          p.EffectiveJiraLabels(),
	}
}

// warnEmptyJiraEnvList logs when the variable a groups_from or accounts_from
// key names grants no one, so a missing secret does not stop every agent
// without a sign. It prints the variable's name, which config.yaml already
// shows, never its value.
func warnEmptyJiraEnvList(key, name string, entries []string) {
	if name != "" && len(entries) == 0 {
		log.Printf("WARNING: jira authorization %s: %s is unset or empty, so it grants no one", key, name)
	}
}
