package cli

import (
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// newJiraCmd returns the "fullsend jira" command group: Jira-side
// configuration for the fullsend Jira gateway, done by a Jira project
// manager on their own projects.
func newJiraCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "jira",
		Short: "Manage Jira project configuration for the fullsend Jira gateway",
		Long: `Commands for configuring fullsend's Jira integration on Jira
projects, for the Jira gateway (secretless Jira access from the
sandbox).

The gateway authorizes repositories against a Jira project through the
project's "fullsend.grants" entity property — an object keyed by
repository, so a project can grant many repositories, each at its own
level — so the grant commands operate on that property: add merges a
repository's grant in, show prints the grants, and remove takes one
repository's grant out. The service-account commands manage the
gateway service account's membership in a project's Developers role,
which is what lets the gateway see and act on the project.

The Jira site comes from the --jira-url flag, and the credentials from
the FULLSEND_JIRA_TOKEN environment variable and, for a bot user,
FULLSEND_JIRA_EMAIL, or from a service account's OAuth 2.0 client
credentials in FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET.
Writing or deleting project properties and project role membership
requires the Administer Projects permission on the target project.`,
	}
	cmd.AddCommand(newJiraGrantCmd())
	cmd.AddCommand(newJiraServiceAccountCmd())
	return cmd
}

// jiraProjectConfig holds the flags and test overrides shared by the
// jira subcommands that target one Jira project.
type jiraProjectConfig struct {
	project string
	jiraURL string
	dryRun  bool

	// Test overrides — when non-nil, used instead of creating a real
	// Jira client. Not set by CLI flag parsing.
	testClient    *jira.LiveClient
	testWriter    io.Writer
	testErrWriter io.Writer
}

// addConnectionFlag registers the --jira-url flag shared by the jira
// subcommands and marks it required: the Jira site comes from the flag,
// not from a config file, so the command needs no .fullsend directory.
func (cfg *jiraProjectConfig) addConnectionFlag(cmd *cobra.Command) {
	cmd.Flags().StringVar(&cfg.jiraURL, "jira-url", "", "Jira site URL, e.g. https://acme.atlassian.net")
	_ = cmd.MarkFlagRequired("jira-url")
}

// writer returns the stdout override for tests (os.Stdout otherwise).
func (cfg *jiraProjectConfig) writer() io.Writer {
	if cfg.testWriter != nil {
		return cfg.testWriter
	}
	return os.Stdout
}

// errWriter returns the stderr override for tests (os.Stderr otherwise).
func (cfg *jiraProjectConfig) errWriter() io.Writer {
	if cfg.testErrWriter != nil {
		return cfg.testErrWriter
	}
	return os.Stderr
}

// validateJiraURLFlag applies the same policy as connections.jira's
// base_url — an https URL without credentials, query, or fragment — to
// the --jira-url flag, naming the flag in the error. The client's own
// endpoint validation (jira.New) runs the same checks again as a
// backstop.
func validateJiraURLFlag(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return fmt.Errorf("--jira-url must be an https URL without credentials, query, or fragment, e.g. https://acme.atlassian.net")
	}
	return nil
}

// client returns the Jira client for the command. The connection is
// built from the --jira-url flag, and the credentials from the
// FULLSEND_JIRA_* environment variables, so the command needs no
// config file.
func (cfg *jiraProjectConfig) client() (*jira.LiveClient, error) {
	if cfg.testClient != nil {
		return cfg.testClient, nil
	}
	if err := validateJiraURLFlag(cfg.jiraURL); err != nil {
		return nil, err
	}
	conn := config.ResolvedConnection{
		Name:    config.ConnectionKindJira,
		Kind:    config.ConnectionKindJira,
		BaseURL: cfg.jiraURL,
		Origin:  config.EntryExplicit,
	}
	return newJiraLiveClient(conn)
}
