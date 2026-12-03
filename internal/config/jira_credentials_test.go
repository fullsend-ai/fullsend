package config

import (
	"fmt"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultJiraCredentialSecretNames_MatchProvisionedSecrets keeps the
// default connection's names in sync with the secrets fullsend repos writes
// and the variables the Jira client reads.
func TestDefaultJiraCredentialSecretNames_MatchProvisionedSecrets(t *testing.T) {
	t.Parallel()
	d := DefaultJiraCredentialSecretNames
	assert.Equal(t, []string{forge.SecretJiraToken, forge.SecretJiraEmail, forge.SecretJiraClientID, forge.SecretJiraClientSecret}, d.All())
	assert.Equal(t, jira.DefaultCredentialEnvNames, jira.CredentialEnvNames{Token: d.Token, Email: d.Email, ClientID: d.ClientID, ClientSecret: d.ClientSecret})
}

func TestJiraCredentialSecretNamesFor(t *testing.T) {
	t.Parallel()
	assert.Equal(t, JiraCredentialSecretNames{
		Token:        "FULLSEND_JIRA_TOKEN",
		Email:        "FULLSEND_JIRA_EMAIL",
		ClientID:     "FULLSEND_JIRA_CLIENT_ID",
		ClientSecret: "FULLSEND_JIRA_CLIENT_SECRET",
	}, JiraCredentialSecretNamesFor(ConnectionKindJira), "the default connection keeps the unsuffixed secrets")
	assert.Equal(t, DefaultJiraCredentialSecretNames, JiraCredentialSecretNamesFor("jira"))

	got := JiraCredentialSecretNamesFor("site-b.prod")
	assert.Equal(t, JiraCredentialSecretNames{
		Token:        "FULLSEND_JIRA_SITE_B_PROD_TOKEN",
		Email:        "FULLSEND_JIRA_SITE_B_PROD_EMAIL",
		ClientID:     "FULLSEND_JIRA_SITE_B_PROD_CLIENT_ID",
		ClientSecret: "FULLSEND_JIRA_SITE_B_PROD_CLIENT_SECRET",
	}, got)
	assert.Equal(t, []string{got.Token, got.Email, got.ClientID, got.ClientSecret}, got.All())

	// Only the exact default name selects the default set.
	assert.Equal(t, "FULLSEND_JIRA_JIRA_TOKEN", JiraCredentialSecretNamesFor("JIRA").Token)
}

func TestJiraConnectionSecretSegment(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"jira2":       "JIRA2",
		"Site_A":      "SITE_A",
		"site-a":      "SITE_A",
		"site.a":      "SITE_A",
		"0acme-cloud": "0ACME_CLOUD",
	} {
		assert.Equal(t, want, JiraConnectionSecretSegment(name), name)
	}
}

func TestResolveEntityConfig_JiraCredentialNamespaces(t *testing.T) {
	t.Parallel()
	const jiraConn = `
  %s:
    kind: jira
    base_url: https://%s.atlassian.net
`
	t.Run("distinct connections", func(t *testing.T) {
		t.Parallel()
		r := parseEntityConfig(t, "connections:"+
			fmtConn(jiraConn, "jira", "a")+fmtConn(jiraConn, "site-b", "b")+fmtConn(jiraConn, "site-c", "c"))
		ec, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
		assert.Len(t, ec.Connections, 3)
	})

	for _, tc := range []struct{ a, b string }{
		{"site-b", "site_b"},
		{"site.b", "Site-B"},
	} {
		t.Run(tc.a+" and "+tc.b, func(t *testing.T) {
			t.Parallel()
			r := parseEntityConfig(t, "connections:"+fmtConn(jiraConn, tc.a, "a")+fmtConn(jiraConn, tc.b, "b"))
			_, err := ResolveEntityConfig(r, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "FULLSEND_JIRA_SITE_B_*")
			assert.Contains(t, err.Error(), "connections."+tc.a)
			assert.Contains(t, err.Error(), "connections."+tc.b)
		})
	}

	t.Run("non-Jira connections are not checked", func(t *testing.T) {
		t.Parallel()
		r := parseEntityConfig(t, `
connections:
  site-b:
    kind: jira
    base_url: https://b.atlassian.net
  site_b:
    kind: vault
    vault_address: https://vault.example.com
`)
		_, err := ResolveEntityConfig(r, nil)
		require.NoError(t, err)
	})

	t.Run("rejected by Validate", func(t *testing.T) {
		t.Parallel()
		r := parseEntityConfig(t, "connections:"+fmtConn(jiraConn, "site-b", "a")+fmtConn(jiraConn, "site_b", "b"))
		require.ErrorContains(t, r.(interface{ Validate() error }).Validate(), "FULLSEND_JIRA_SITE_B_*")
	})
}

// fmtConn renders one connections entry from format.
func fmtConn(format, name, host string) string {
	return fmt.Sprintf(format, name, host)
}
