package scaffold

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPinCIJobIdentity_QuietClearsTrustPassCAValues pins the pin's
// quiet-clear guard (added with #10545): a CA-trust pass that already ran in
// this shell — install-fullsend-cli.sh in before_script, the common
// private-CA runner case — left fullsend's own bundle in SSL_CERT_FILE,
// GIT_SSL_CAINFO and CURL_CA_BUNDLE, so the pin clears those three quietly
// before its notice loop: they are fullsend's values, not runner settings,
// and the notice must not blame the runner for them. The guard matches each
// value against the trust pass's own combined bundle
// (${RUNNER_TEMP:-/tmp}/fullsend-ca-bundle.pem, the path trust-ci-server-ca.sh
// exports) rather than trusting the _fullsend_trust_ci_server_ca_done flag
// alone, because GitLab also exports project, group, instance and trigger
// variables into the job: a supplied flag must not keep runner-set CA values
// the trust pass never replaced out of the notice. A concurrently seeded
// runner-set name (SSLKEYLOGFILE) is always cleared and named, and the
// seeded key-log value and the seed-bundle paths never appear in the pin's
// output. Without the guard the notice names the three and the
// genuine-replacement case fails, which is what keeps the trio of names in
// sync with trust-ci-server-ca.sh's exports.
func TestPinCIJobIdentity_QuietClearsTrustPassCAValues(t *testing.T) {
	seedBundle := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "seed-bundle.pem")
		require.NoError(t, os.WriteFile(p, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644))
		return p
	}
	trustBundle := func(t *testing.T) string {
		t.Helper()
		runnerTemp := t.TempDir()
		p := filepath.Join(runnerTemp, "fullsend-ca-bundle.pem")
		require.NoError(t, os.WriteFile(p, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644))
		return p
	}
	// The pin unsets all four names in its clear loop; the three CA names are
	// then re-exported by the pin's own trust pass (the harness sets
	// CI_SERVER_TLS_CA_FILE), so only the key-log name, which the trust pass
	// never sets, can be probed as unset after the pin.
	probe := `echo POST_PIN_SSLKEYLOGFILE="${SSLKEYLOGFILE+SET}"`
	for _, tc := range []struct {
		name     string
		env      func(t *testing.T) []string
		named    []string
		notNamed []string
	}{
		{
			name: "genuine trust-pass replacement is cleared quietly",
			env: func(t *testing.T) []string {
				bundle := trustBundle(t)
				return []string{
					"RUNNER_TEMP=" + filepath.Dir(bundle),
					"_fullsend_trust_ci_server_ca_done=1",
					"SSLKEYLOGFILE=seeded-key-log-value-do-not-print",
					"SSL_CERT_FILE=" + bundle,
					"GIT_SSL_CAINFO=" + bundle,
					"CURL_CA_BUNDLE=" + bundle,
				}
			},
			named:    []string{"SSLKEYLOGFILE"},
			notNamed: []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE"},
		},
		{
			name: "supplied flag does not silence runner-set CA values",
			env: func(t *testing.T) []string {
				return []string{
					"_fullsend_trust_ci_server_ca_done=1",
					"SSLKEYLOGFILE=seeded-key-log-value-do-not-print",
					"SSL_CERT_FILE=" + seedBundle(t),
					"GIT_SSL_CAINFO=" + seedBundle(t),
					"CURL_CA_BUNDLE=" + seedBundle(t),
				}
			},
			named: []string{"SSL_CERT_FILE", "GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "SSLKEYLOGFILE"},
		},
		{
			name: "each value is matched on its own",
			env: func(t *testing.T) []string {
				bundle := trustBundle(t)
				return []string{
					"RUNNER_TEMP=" + filepath.Dir(bundle),
					"_fullsend_trust_ci_server_ca_done=1",
					"SSLKEYLOGFILE=seeded-key-log-value-do-not-print",
					"SSL_CERT_FILE=" + bundle,
					"GIT_SSL_CAINFO=" + seedBundle(t),
					"CURL_CA_BUNDLE=" + seedBundle(t),
				}
			},
			named:    []string{"GIT_SSL_CAINFO", "CURL_CA_BUNDLE", "SSLKEYLOGFILE"},
			notNamed: []string{"SSL_CERT_FILE"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := sourcePinScriptProbing(t, probe, tc.env(t), nil)
			assert.Contains(t, out, "POST_PIN_SSLKEYLOGFILE=\n",
				"the pin's clear loop must still unset the runner-set key-log variable")
			notice := pinClearedNotice(t, out)
			for _, n := range tc.named {
				assert.True(t, noticeNames(notice, n),
					"the notice must name %s; notice: %s", n, notice)
			}
			for _, n := range tc.notNamed {
				assert.False(t, noticeNames(notice, n),
					"the notice must not name %s; notice: %s", n, notice)
			}
			for _, seeded := range []string{
				"seeded-key-log-value-do-not-print",
				"seed-bundle.pem",
			} {
				assert.NotContains(t, out, seeded,
					"a seeded value or path must never appear in the pin's output")
			}
		})
	}
}
