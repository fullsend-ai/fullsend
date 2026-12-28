package config

import (
	"fmt"
	"strings"
)

// Jira credential secret names (#9904). The default Jira connection, named
// jira (explicit connections.jira or the connection translated from
// tracker.jira), keeps the unsuffixed FULLSEND_JIRA_* repository secrets.
// Every other Jira connection has its own connection-scoped set,
// FULLSEND_JIRA_<CONNECTION>_*, so a credential provisioned for one Jira
// site is never selected for another connection by name or kind alone.
// Secret values are repository secrets and never part of config files.

// jiraCredentialSecretPrefix is the common prefix of every Jira credential
// secret name.
const jiraCredentialSecretPrefix = "FULLSEND_JIRA_"

// JiraCredentialSecretNames are the repository secret names of one Jira
// connection's credential set: a scoped API token with an optional bot-user
// email, or a service account's OAuth 2.0 client credentials. The two modes
// are mutually exclusive for each connection.
type JiraCredentialSecretNames struct {
	Token        string
	Email        string
	ClientID     string
	ClientSecret string
}

// All returns the names in a fixed order: token, email, client ID, client
// secret.
func (n JiraCredentialSecretNames) All() []string {
	return []string{n.Token, n.Email, n.ClientID, n.ClientSecret}
}

// jiraCredentialSecretNamesWithSegment returns the set whose names are
// FULLSEND_JIRA_<segment>_<suffix>, or the unsuffixed default set for an
// empty segment.
func jiraCredentialSecretNamesWithSegment(segment string) JiraCredentialSecretNames {
	prefix := jiraCredentialSecretPrefix
	if segment != "" {
		prefix += segment + "_"
	}
	return JiraCredentialSecretNames{
		Token:        prefix + "TOKEN",
		Email:        prefix + "EMAIL",
		ClientID:     prefix + "CLIENT_ID",
		ClientSecret: prefix + "CLIENT_SECRET",
	}
}

// DefaultJiraCredentialSecretNames are the secrets of the default Jira
// connection: FULLSEND_JIRA_TOKEN, FULLSEND_JIRA_EMAIL,
// FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET.
var DefaultJiraCredentialSecretNames = jiraCredentialSecretNamesWithSegment("")

// JiraConnectionSecretSegment returns the secret-name segment of a Jira
// connection name: the name uppercased, with each character other than
// A-Z and 0-9 (the '-', '.' and '_' that connection names allow) replaced
// by '_'. Distinct names can share a segment, for example site-a, site_a and
// Site.A; ResolveEntityConfig rejects Jira connections that do.
func JiraConnectionSecretSegment(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		default:
			return '_'
		}
	}, name)
}

// JiraCredentialSecretNamesFor returns the credential secret names of the
// Jira connection named connection: DefaultJiraCredentialSecretNames for
// the default connection (jira), else FULLSEND_JIRA_<SEGMENT>_TOKEN,
// FULLSEND_JIRA_<SEGMENT>_EMAIL, FULLSEND_JIRA_<SEGMENT>_CLIENT_ID and
// FULLSEND_JIRA_<SEGMENT>_CLIENT_SECRET, where SEGMENT is
// JiraConnectionSecretSegment(connection). The names identify where a
// connection's credentials are stored; they do not authorize sending them
// to an endpoint other than the one they were provisioned for.
func JiraCredentialSecretNamesFor(connection string) JiraCredentialSecretNames {
	if connection == ConnectionKindJira {
		return DefaultJiraCredentialSecretNames
	}
	return jiraCredentialSecretNamesWithSegment(JiraConnectionSecretSegment(connection))
}

// validateJiraCredentialNamespaces rejects Jira connections whose names
// normalize to the same credential secret names, so one connection can
// never read or overwrite another connection's credentials.
func validateJiraCredentialNamespaces(conns map[string]ResolvedConnection) error {
	owner := map[string]string{}
	for _, name := range sortedKeys(conns) {
		if conns[name].Kind != ConnectionKindJira {
			continue
		}
		token := JiraCredentialSecretNamesFor(name).Token
		if other, ok := owner[token]; ok {
			return fmt.Errorf("connections.%s and connections.%s both store their Jira credentials as %s*: rename one of them so their names differ after uppercasing and replacing '-' and '.' with '_'",
				other, name, strings.TrimSuffix(token, "TOKEN"))
		}
		owner[token] = name
	}
	return nil
}
