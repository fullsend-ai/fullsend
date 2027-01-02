package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch/input"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch/output"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func newDispatchCmd() *cobra.Command {
	var (
		inputDriver  string
		outputDriver string
		inputFile    string
		configDir    string
		repository   string
		eventName    string
		eventAction  string
		forgeToken   string
		route        string
		printSchema  bool
	)

	cmd := &cobra.Command{
		Use:   "dispatch",
		Short: "Evaluate harness CEL triggers and produce dispatch matrix",
		RunE: func(cmd *cobra.Command, args []string) error {
			if printSchema {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), config.ManagedConfigSchemaVersion)
				return err
			}
			return runDispatch(cmd.Context(), dispatchOpts{
				inputDriver:  inputDriver,
				outputDriver: outputDriver,
				inputFile:    inputFile,
				configDir:    configDir,
				repository:   repository,
				eventName:    eventName,
				eventAction:  eventAction,
				forgeToken:   forgeToken,
				route:        route,
			})
		},
	}

	cmd.Flags().StringVar(&inputDriver, "input-driver", "", "Input driver: gha-event, forgejo-event, json (default: forgejo-event on a Forgejo Actions runner, else gha-event when GITHUB_EVENT_PATH is set)")
	cmd.Flags().BoolVar(&printSchema, "print-config-schema", false, "Print the supported configuration schema number and exit without reading an event")
	cmd.Flags().StringVar(&outputDriver, "output-driver", "gha-matrix", "Output driver: gha-matrix, json")
	cmd.Flags().StringVar(&inputFile, "input-file", "", "JSON input file for json driver (use - for stdin)")
	cmd.Flags().StringVar(&configDir, "config-dir", ".fullsend", "Fullsend config directory")
	cmd.Flags().StringVar(&repository, "repo", "", "Repository owner/repo (default: GITHUB_REPOSITORY)")
	cmd.Flags().StringVar(&eventName, "event-name", "", "GitHub event name (default: GITHUB_EVENT_NAME)")
	cmd.Flags().StringVar(&eventAction, "event-action", "", "GitHub event action")
	cmd.Flags().StringVar(&forgeToken, "forge-token", "", "Forge API token (default: GH_TOKEN, GITHUB_TOKEN, or gh auth token)")
	cmd.Flags().StringVar(&route, "route", "", "Decide routing for one built-in agent (prioritize, retro, review or triage with a CEL route; code or fix apply trigger_modes only) and print one JSON line with decision run, skip or bash (skip when trigger_modes turn the event off, even without agents[].trigger); --output-driver is ignored")

	return cmd
}

type dispatchOpts struct {
	inputDriver  string
	outputDriver string
	inputFile    string
	configDir    string
	repository   string
	eventName    string
	eventAction  string
	forgeToken   string
	// route, when set, names a built-in agent (routableAgents) to decide
	// routing for instead of producing a dispatch matrix.
	route string
}

// newDispatchFetchPolicy returns the fetch policy `fullsend dispatch`
// uses when it resolves and loads harnesses, for both the dispatch matrix
// and --route. It is the default policy extended to admit the configured
// GitHub host exactly as fullsend run does: the GITHUB_SERVER_URL
// instance, when the fallback client's API (GITHUB_API_URL) is that
// instance's API (the token is optional, as fullsend-ai/agents is public
// and the client here only names the host). On github.com the default
// policy is returned unchanged.
func newDispatchFetchPolicy(forgeToken string) fetch.FetchPolicy {
	token, err := resolveGitHubToken(forgeToken)
	if err != nil {
		token = ""
	}
	return withAgentsRepoHostAllowed(fetch.DefaultPolicy, newConfiguredHostGitHubClient(token))
}

// newDispatchRouteOpts returns the options `fullsend dispatch --route`
// routes with. The route gets its own agents-repo client from
// newConfiguredHostGitHubClient rather than the authenticated client
// runDispatch uses for event and bot-role lookups: that one follows
// GITHUB_API_URL on its own, and the route sends the token in the
// fallback's ref lookup, so it stays on api.github.com unless
// GITHUB_SERVER_URL and GITHUB_API_URL name the same instance. The token
// is optional, as fullsend-ai/agents is public.
func newDispatchRouteOpts(opts dispatchOpts, route string, event *normevent.Event, fetchPolicy *fetch.FetchPolicy, printer *ui.Printer) routeOpts {
	token, err := resolveGitHubToken(opts.forgeToken)
	if err != nil {
		token = ""
	}
	client := newConfiguredHostGitHubClient(token)
	if testAfterFunc != nil {
		client = client.WithAfterFunc(testAfterFunc)
	}
	return routeOpts{
		agent:       route,
		configDir:   opts.configDir,
		event:       event,
		forgeClient: client,
		fetchPolicy: fetchPolicy,
		printer:     printer,
	}
}

// isForgejoActionsRunner reports whether the process runs in a Forgejo
// Actions job. Forgejo runners set FORGEJO_ACTIONS (and GITEA_ACTIONS on
// older runners) to "true".
func isForgejoActionsRunner() bool {
	return os.Getenv("FORGEJO_ACTIONS") == "true" || os.Getenv("GITEA_ACTIONS") == "true"
}

func runDispatch(ctx context.Context, opts dispatchOpts) error {
	route := strings.ToLower(strings.TrimSpace(opts.route))
	if opts.route != "" && !routableOrModeGate(route) {
		return fmt.Errorf("unsupported --route agent %q (supported: %s)", opts.route, supportedRouteAgents())
	}

	inDriver := opts.inputDriver
	if inDriver == "" {
		switch {
		case isForgejoActionsRunner():
			// Forgejo runners also set GITHUB_EVENT_PATH; their payloads
			// must not be mapped as GitHub events.
			inDriver = "forgejo-event"
		case os.Getenv("GITHUB_EVENT_PATH") != "":
			inDriver = "gha-event"
		default:
			return fmt.Errorf("input driver required (set --input-driver or GITHUB_EVENT_PATH)")
		}
	}

	// GitHub credentials enrich gha-event actor/PR lookups. The json
	// driver never needs a client, so missing credentials are not fatal.
	var client forge.Client
	if c, err := newAuthenticatedGitHubClient(opts.forgeToken, ""); err == nil {
		client = c
	}

	// The harnesses dispatch enumerates and routes load can pin base:
	// chains and companion files to the configured GitHub host — the same
	// host fullsend run's agents-repo fallback resolves through
	// newConfiguredHostGitHubClient. The default fetch policy names only github.com
	// hosts, so it is extended from the fallback client's base URL exactly
	// as runAgent does; without that, loading such a harness fails with
	// "domain not in allowlist" before any agent job is reached.
	dispatchFetchPolicy := newDispatchFetchPolicy(opts.forgeToken)

	var event *normevent.Event
	var err error
	switch inDriver {
	case "gha-event":
		event, err = input.LoadGHAEvent(ctx, input.GHAEventOptions{
			Repository:  opts.repository,
			EventName:   opts.eventName,
			EventAction: opts.eventAction,
			Forge:       client,
		})
	case "forgejo-event":
		// No verified Forgejo permission lookup is wired yet, so the actor
		// role is none and the authorization gate denies the event.
		event, err = input.LoadForgejoEvent(ctx, input.ForgejoEventOptions{
			Repository: opts.repository,
			EventName:  opts.eventName,
		})
	case "json":
		event, err = input.LoadJSONEvent(opts.inputFile)
	default:
		return fmt.Errorf("unknown input driver %q", inDriver)
	}
	if err != nil {
		return err
	}

	printer := ui.New(os.Stderr)
	// Resolve a GitHub bot actor's registered role before CEL routing and
	// harness dispatch authorization (ADR 0107). A failed lookup denies
	// the bot instead of failing the command.
	if inDriver == "gha-event" {
		applyBotRoleLookup(ctx, event, newDispatchBotRoleResolverFn(opts.configDir), printer)
	}

	if route != "" {
		decision, err := routeBuiltinAgent(ctx, newDispatchRouteOpts(opts, route, event, &dispatchFetchPolicy, printer))
		if err != nil {
			return err
		}
		data, err := json.Marshal(decision)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, string(data))
		return err
	}

	refs, err := harnessdispatch.Dispatch(ctx, harnessdispatch.Options{
		ConfigDir:   opts.configDir,
		Event:       event,
		FetchPolicy: &dispatchFetchPolicy,
	})
	if err != nil {
		return err
	}

	switch strings.ToLower(opts.outputDriver) {
	case "gha-matrix", "":
		data, err := output.WriteGHAMatrix(refs)
		if err != nil {
			return err
		}
		if _, err := os.Stdout.Write(data); err != nil {
			return err
		}
		if len(data) > 0 && data[len(data)-1] != '\n' {
			fmt.Println()
		}
	case "json":
		if err := output.WriteJSON(os.Stdout, refs); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown output driver %q", opts.outputDriver)
	}
	return nil
}
