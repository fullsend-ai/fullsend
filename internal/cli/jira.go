package cli

import (
	"context"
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
		Long: `Commands for bootstrapping a Jira project for the fullsend Jira
gateway: the gateway proxies Jira API access with its own service
account, so a repository needs no Jira credential. The gateway
authorizes repositories against the project through its
"fullsend.grants" entity property — an object keyed by repository, so
a project can grant many repositories, each at its own level — which
the grant commands manage: add merges a repository's grant in, show
prints the grants, and remove takes one repository's grant out. The
service-account commands manage the gateway service account's
membership in a project role (Developers by default), which is what
lets the gateway see and act on the project. These commands configure
the Jira side only; a repository's fullsend config gains secretless
Jira in a separate, later step.

The Jira site comes from the --jira-url flag, and the credentials
from FULLSEND_JIRA_TOKEN with your own account's email address in
FULLSEND_JIRA_EMAIL. A temporary API token from your own Atlassian
account is all these commands need, so it can expire soon and be
revoked once the project is configured; no service account or bot
user is needed, and using one to configure grants would defeat the
gateway's purpose. Writing or deleting project properties and project
role membership requires the Administer Projects permission on the
target project, which your account already has as the project's
administrator.`,
	}
	// The Jira site URL is declared once, as a persistent flag on the
	// group, and inherited by every subcommand, so its help text and
	// required-ness cannot drift between them. The site comes from the
	// flag, not from a config file, so no subcommand needs a
	// .fullsend directory.
	cmd.PersistentFlags().String("jira-url", "", "Jira site URL, e.g. https://acme.atlassian.net")
	_ = cmd.MarkPersistentFlagRequired("jira-url")
	cmd.AddCommand(newJiraGrantCmd())
	cmd.AddCommand(newJiraServiceAccountCmd())
	return cmd
}

// jiraProjectConfig holds the flags and test overrides shared by the
// jira subcommands that target one Jira project.
type jiraProjectConfig struct {
	project string
	jiraURL string
	// propertyKey is the grants property key; empty means the default.
	// Only the grant commands use it.
	propertyKey string
	dryRun      bool

	// Test overrides — when non-nil, used instead of creating a real
	// Jira client. Not set by CLI flag parsing.
	testClient    *jira.LiveClient
	testWriter    io.Writer
	testErrWriter io.Writer
}

// getJiraURLFlag extracts the jira group's persistent --jira-url flag
// from the command chain: cobra merges it into the subcommand's flag
// set when parsing, with the inherited set as a fallback for a command
// inspected before that.
func getJiraURLFlag(cmd *cobra.Command) string {
	raw, _ := cmd.Flags().GetString("jira-url")
	if raw == "" {
		raw, _ = cmd.InheritedFlags().GetString("jira-url")
	}
	return raw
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
//
// This deliberately bypasses the config-based connection the tracker
// commands use (loadJiraConnection → connections.jira / tracker.jira).
// In a secretless deployment that config points at the Jira gateway,
// not the Jira site, and the gateway cannot configure grants: writing
// project entity properties needs the Administer Projects permission,
// which the gateway's service account is deliberately not given. A
// project manager therefore runs these commands against the real Jira
// site with their own credentials — at bootstrap, and again for every
// later grant change — which is why the site URL comes from a flag and
// never from the config the gateway deployment owns.
func (cfg *jiraProjectConfig) client() (*jira.LiveClient, error) {
	if cfg.testClient != nil {
		return cfg.testClient, nil
	}
	if err := validateJiraURLFlag(cfg.jiraURL); err != nil {
		return nil, err
	}
	// These commands document exactly one credential: the project
	// administrator's own classic API token, which authenticates with
	// the token and the account's email address together (Basic auth).
	// A token exported without the email would leave the shared client
	// sending Bearer auth, which Atlassian does not accept for a
	// classic token — surfacing only as a bare 401 on the first
	// request — so refuse the incomplete pair up front. The reader is
	// the shared one on purpose: the tracker path keeps allowing a
	// lone token (a scoped or OAuth token there travels as Bearer
	// auth); this rule is these commands' own, matching their
	// documented credential.
	creds, err := jira.CredentialsFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if creds.Token != "" && creds.Email == "" {
		return nil, fmt.Errorf("%s is set without %s: an API token authenticates with the email address of its account, so export both together", jira.TokenEnvVar, jira.EmailEnvVar)
	}
	conn := config.ResolvedConnection{
		Name:    config.ConnectionKindJira,
		Kind:    config.ConnectionKindJira,
		BaseURL: cfg.jiraURL,
		Origin:  config.EntryExplicit,
	}
	return newJiraLiveClient(conn)
}

// grantPropertyKey returns the property key the grant commands operate
// on: --property-key when set, the gateway deploy's default
// fullsend.grants otherwise. The key must be one the gateway can be
// configured to read, or the commands would write a property no
// gateway ever harvests.
func (cfg *jiraProjectConfig) grantPropertyKey() (string, error) {
	key := cfg.propertyKey
	if key == "" {
		key = jira.GrantPropertyKey
	}
	if !jira.ValidPropertyKey(key) {
		return "", fmt.Errorf("--property-key %q must be 1-255 characters of ASCII letters, digits, dots, underscores, or hyphens", key)
	}
	return key, nil
}

// checkJiraProjectExists distinguishes a 404 that means the project is
// missing or invisible from one that means the looked-up resource is
// absent: Jira answers 404 for both. It returns an error naming the
// project when the project itself cannot be seen.
func checkJiraProjectExists(ctx context.Context, client *jira.LiveClient, project string) error {
	exists, err := client.ProjectExists(ctx, project)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("project %s was not found on the Jira site; check the project key, or that the account may see the project", project)
	}
	return nil
}
