package scaffold

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPinCIJobIdentity_QuietClearsTrustPassCAValues pins the pin's
// _fullsend_trust_ci_server_ca_done guard (added with #10545): when a CA-trust
// pass already ran in this shell — install-fullsend-cli.sh in before_script,
// the common private-CA runner case — it left fullsend's own bundle in
// SSL_CERT_FILE, GIT_SSL_CAINFO and CURL_CA_BUNDLE, so the pin clears those
// three quietly before its notice loop: they are fullsend's values, not
// runner settings, and the notice must not blame the runner for them. A
// concurrently seeded runner-set name (SSLKEYLOGFILE) is still cleared and
// named, and none of the seeded values or paths ever appear in the pin's
// output. This guard is the only new branch the #10545 change adds to the pin
// script: without it the notice names the three and this test fails, which is
// what keeps the trio of names in sync with trust-ci-server-ca.sh's exports.
func TestPinCIJobIdentity_QuietClearsTrustPassCAValues(t *testing.T) {
	dir := t.TempDir()
	bundle := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644))
		return p
	}
	env := []string{
		"_fullsend_trust_ci_server_ca_done=1",
		"SSLKEYLOGFILE=seeded-key-log-value-do-not-print",
		"SSL_CERT_FILE=" + bundle("seed-ssl-cert-file.pem"),
		"GIT_SSL_CAINFO=" + bundle("seed-git-ssl-cainfo.pem"),
		"CURL_CA_BUNDLE=" + bundle("seed-curl-ca-bundle.pem"),
	}
	probe := `echo POST_PIN_SSLKEYLOGFILE="${SSLKEYLOGFILE+SET}"`
	out := sourcePinScriptProbing(t, probe, env, nil)
	assert.Contains(t, out, "POST_PIN_SSLKEYLOGFILE=\n",
		"the pin's clear loop must still unset the runner-set key-log variable")
	notice := pinClearedNotice(t, out)
	assert.True(t, noticeNames(notice, "SSLKEYLOGFILE"),
		"the notice must still name the runner-set SSLKEYLOGFILE; notice: %s", notice)
	for _, n := range []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE"} {
		assert.False(t, noticeNames(notice, n),
			"the notice must not name %s when a trust pass had already replaced it with fullsend's own bundle; notice: %s", n, notice)
	}
	for _, seeded := range []string{
		"seeded-key-log-value-do-not-print",
		filepath.Join(dir, "seed-ssl-cert-file.pem"),
		filepath.Join(dir, "seed-git-ssl-cainfo.pem"),
		filepath.Join(dir, "seed-curl-ca-bundle.pem"),
	} {
		assert.NotContains(t, out, seeded, "a seeded value or path must never appear in the pin's output")
	}
}
