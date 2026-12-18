package scaffold

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGitLabTemplateGuard_FlagsGitSSLNoVerifyForms pins the matcher the
// template guard scans the poll and agent scaffolds for GIT_SSL_NO_VERIFY
// with, extended by this story (#10545) to also catch the YAML list form.
// At this base no package-level matcher exists: #10544's is the local regexp
// unsafeAssign inside TestGitLabTemplatesSourceTrustCIServerCABeforeNetwork
// (trust_ci_server_ca_test.go), which matches the assignment, export and
// YAML mapping forms. The implementation must hoist it to a package-level
// unsafeGitSSLNoVerifySet — a compiled *regexp.Regexp that keeps exactly
// this name and package, because these tests call its MatchString method —
// in trust_ci_server_ca_test.go, a file this test commit does not touch, so
// the implementation stage can still edit it; extend it with the YAML list
// form, and point that test's scan of the two scaffolds at it, so the scan
// also covers the list form while plain mentions stay exempt. Until the symbol exists this file does not compile,
// and that package-wide compile failure is the recorded red run. The
// assignment, export and YAML mapping forms (GIT_SSL_NO_VERIFY: true, an
// unquoted key; quoted keys are out of scope for this matcher) and the unset
// exemption are characterization: they pass once the matcher exists with
// #10544's semantics, before the list-form extension; the YAML list form
// (- name: GIT_SSL_NO_VERIFY with the value on a following line) is the
// red-first case this story adds. Neither checked template contains any of
// the forms, so the matcher is shown synthetic snippets directly.
func TestGitLabTemplateGuard_FlagsGitSSLNoVerifyForms(t *testing.T) {
	flagged := []struct{ name, snippet string }{
		{"shell assignment", "GIT_SSL_NO_VERIFY=true\n"},
		{"shell export", "export GIT_SSL_NO_VERIFY=1\n"},
		{"yaml mapping", "GIT_SSL_NO_VERIFY: true\n"},
		{
			"yaml list form",
			"variables:\n  - name: GIT_SSL_NO_VERIFY\n    value: \"true\"\n",
		},
		{
			"yaml list form with a quoted value",
			"variables:\n  - name: GIT_SSL_NO_VERIFY\n    value: '1'\n",
		},
	}
	for _, c := range flagged {
		t.Run(c.name, func(t *testing.T) {
			require.True(t, unsafeGitSSLNoVerifySet.MatchString(c.snippet),
				"the template guard's matcher must flag a template that sets GIT_SSL_NO_VERIFY:\n%s", c.snippet)
		})
	}
	t.Run("unset line is not flagged", func(t *testing.T) {
		assert.False(t, unsafeGitSSLNoVerifySet.MatchString("unset GIT_SSL_NO_VERIFY\n"),
			"a job script that unsets GIT_SSL_NO_VERIFY is the opposite of disabling verification")
		assert.False(t, unsafeGitSSLNoVerifySet.MatchString("unset SSL_CERT_FILE GIT_SSL_NO_VERIFY\n"),
			"a job script that unsets GIT_SSL_NO_VERIFY is the opposite of disabling verification")
	})
	t.Run("plain mention is not flagged", func(t *testing.T) {
		assert.False(t, unsafeGitSSLNoVerifySet.MatchString("# git reads GIT_SSL_NO_VERIFY by presence\n"),
			"a comment mentioning GIT_SSL_NO_VERIFY sets nothing")
	})
}
