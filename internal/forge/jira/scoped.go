package jira

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// Environment variables carrying the credentials for Fullsend-managed Jira
// API calls. They are repository secrets and never part of config files.
// A deployment sets either FULLSEND_JIRA_TOKEN (scoped API token, with
// FULLSEND_JIRA_EMAIL for a bot user) or FULLSEND_JIRA_CLIENT_ID and
// FULLSEND_JIRA_CLIENT_SECRET (a service account's OAuth 2.0 credential),
// never both.
const (
	// TokenEnvVar holds the scoped Jira API token. Required unless the
	// OAuth 2.0 client credentials are set.
	TokenEnvVar = "FULLSEND_JIRA_TOKEN"
	// EmailEnvVar holds the Atlassian account email of a bot user. Optional:
	// when set, the token is a scoped user token sent with Basic auth; when
	// unset, the token is a scoped service-account token sent as a Bearer
	// token. The token string itself does not reveal its type. It applies
	// only to FULLSEND_JIRA_TOKEN.
	EmailEnvVar = "FULLSEND_JIRA_EMAIL"
	// ClientIDEnvVar holds the client ID of a service account's OAuth 2.0
	// credential. Set together with ClientSecretEnvVar instead of
	// TokenEnvVar.
	ClientIDEnvVar = "FULLSEND_JIRA_CLIENT_ID"
	// ClientSecretEnvVar holds the client secret of a service account's
	// OAuth 2.0 credential. Set together with ClientIDEnvVar instead of
	// TokenEnvVar.
	ClientSecretEnvVar = "FULLSEND_JIRA_CLIENT_SECRET"
)

// DefaultAPIURL is the Atlassian API gateway used when no API URL is
// configured. It matches config.DefaultJiraAPIURL, the default of
// tracker.jira.api_url.
const DefaultAPIURL = "https://api.atlassian.com"

// Credentials are the secrets used by NewScoped: either a scoped API token
// (Token, optionally with Email) or OAuth 2.0 client credentials (ClientID
// and ClientSecret).
type Credentials struct {
	// Token is a scoped API token (user or service account).
	Token string
	// Email selects bot-user Basic auth when non-empty; otherwise the
	// token is sent as a Bearer token (service account).
	Email string
	// ClientID and ClientSecret are a service account's OAuth 2.0
	// credential, exchanged with the client_credentials grant for
	// short-lived Bearer access tokens.
	ClientID     string
	ClientSecret string
}

// OAuth reports whether the credentials are OAuth 2.0 client credentials
// rather than a scoped API token.
func (c Credentials) OAuth() bool {
	return c.ClientID != "" || c.ClientSecret != ""
}

// CredentialEnvNames are the environment variables one Jira connection's
// credentials are read from (see CredentialsFromEnvNames).
type CredentialEnvNames struct {
	Token        string
	Email        string
	ClientID     string
	ClientSecret string
}

// DefaultCredentialEnvNames are the variables of the default Jira
// connection: TokenEnvVar, EmailEnvVar, ClientIDEnvVar and
// ClientSecretEnvVar.
var DefaultCredentialEnvNames = CredentialEnvNames{
	Token:        TokenEnvVar,
	Email:        EmailEnvVar,
	ClientID:     ClientIDEnvVar,
	ClientSecret: ClientSecretEnvVar,
}

// validate checks that exactly one credential type is fully set, naming the
// default variables in errors.
func (c Credentials) validate() error {
	return c.validateNamed(DefaultCredentialEnvNames)
}

// validateNamed checks that exactly one credential type is fully set.
// Errors name the variables in names but never their values.
func (c Credentials) validateNamed(names CredentialEnvNames) error {
	if !c.OAuth() {
		if c.Token == "" {
			return fmt.Errorf("jira: %s is required (or set %s and %s for a service account's OAuth 2.0 credential)",
				names.Token, names.ClientID, names.ClientSecret)
		}
		return nil
	}
	if c.Token != "" {
		return fmt.Errorf("jira: set either %s or %s and %s, not both", names.Token, names.ClientID, names.ClientSecret)
	}
	if c.Email != "" {
		return fmt.Errorf("jira: %s applies only to %s; unset it when using %s and %s",
			names.Email, names.Token, names.ClientID, names.ClientSecret)
	}
	if c.ClientID == "" || c.ClientSecret == "" {
		return fmt.Errorf("jira: %s and %s must both be set", names.ClientID, names.ClientSecret)
	}
	return nil
}

// CredentialsFromEnv reads the default Jira connection's credentials
// through getenv, or os.Getenv when getenv is nil: FULLSEND_JIRA_TOKEN with
// optional FULLSEND_JIRA_EMAIL, or FULLSEND_JIRA_CLIENT_ID with
// FULLSEND_JIRA_CLIENT_SECRET. It is CredentialsFromEnvNames with
// DefaultCredentialEnvNames.
func CredentialsFromEnv(getenv func(string) string) (Credentials, error) {
	return CredentialsFromEnvNames(DefaultCredentialEnvNames, getenv)
}

// CredentialsFromEnvNames reads one Jira connection's credentials from the
// variables in names through getenv, or os.Getenv when getenv is nil: the
// token with the optional email, or the OAuth 2.0 client ID with the client
// secret. Exactly one credential type must be set; the modes are checked
// independently for each set of names. Surrounding whitespace, such as a
// trailing newline in a stored secret, is trimmed. Errors name the
// variables but never their values.
func CredentialsFromEnvNames(names CredentialEnvNames, getenv func(string) string) (Credentials, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	creds := Credentials{
		Token:        strings.TrimSpace(getenv(names.Token)),
		Email:        strings.TrimSpace(getenv(names.Email)),
		ClientID:     strings.TrimSpace(getenv(names.ClientID)),
		ClientSecret: strings.TrimSpace(getenv(names.ClientSecret)),
	}
	if err := creds.validateNamed(names); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// ScopedConfig holds the non-secret connection settings for NewScoped,
// taken from the effective tracker.jira config.
type ScopedConfig struct {
	// BaseURL is the Jira site URL (tracker.jira.base_url). It is used to
	// discover the cloud ID and for issue browse links.
	BaseURL string
	// APIURL is the API gateway URL (tracker.jira.api_url); empty means
	// DefaultAPIURL.
	APIURL string
}

// NewScoped is the shared constructor for Fullsend-managed Jira API calls
// with scoped API tokens or OAuth 2.0 client credentials. Requests go
// through the API gateway at {APIURL}/ex/jira/{cloudId}/rest/api/3/...,
// with the cloud ID discovered from BaseURL (see WithAPIGateway). With a
// token, auth is Basic email:token when creds.Email is set (bot user) and
// Bearer token otherwise (service account). With client credentials, auth
// is a Bearer access token obtained from the Atlassian token endpoint
// (DefaultOAuthTokenURL, or WithOAuthTokenURL) and refreshed before it
// expires or when the gateway rejects it. opts are applied after the
// connection settings, for example WithHTTPClient.
func NewScoped(cfg ScopedConfig, creds Credentials, opts ...Option) (*LiveClient, error) {
	if err := creds.validate(); err != nil {
		return nil, err
	}
	apiURL := cfg.APIURL
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	all := []Option{
		WithBaseURL(cfg.BaseURL),
		WithAPIGateway(apiURL),
	}
	if creds.OAuth() {
		all = append(all, withOAuthClientCredentials(creds.ClientID, creds.ClientSecret))
		return New("", append(all, opts...)...)
	}
	all = append(all, WithEmail(creds.Email))
	return New(creds.Token, append(all, opts...)...)
}

// GatewayBaseURL returns the per-site API gateway base URL
// {APIURL}/ex/jira/{cloudId}, with no trailing slash: the base NewScoped
// clients append /rest/api/3/... to. An empty cfg.APIURL means
// DefaultAPIURL. The cloud ID is discovered from cfg.BaseURL with the same
// lookup the shared client uses (GET {BaseURL}/_edge/tenant_info). That
// endpoint is public, so no credentials are needed or sent. opts are
// applied after the connection settings, for example WithHTTPClient.
func GatewayBaseURL(ctx context.Context, cfg ScopedConfig, opts ...Option) (string, error) {
	apiURL := cfg.APIURL
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	all := append([]Option{WithBaseURL(cfg.BaseURL), WithAPIGateway(apiURL)}, opts...)
	c := newLiveClient("", all)
	if err := c.validateEndpoints(); err != nil {
		return "", err
	}
	return c.gatewaySiteURL(ctx)
}
