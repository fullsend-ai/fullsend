package cli

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

// openshellRefusal is a line OpenShell 0.1.4 writes when its policy DNS
// refuses a lookup.
func openshellRefusal(host, reason string) string {
	return "[1797872276.896] [sandbox] [OCSF ] [ocsf] NET:REFUSE [MED] DENIED " + host + " [reason:" + reason + "]\n"
}

func TestReportPreflightDNSEvidence(t *testing.T) {
	dnsErr := diagnosePreflightGitHubFailure(1, nil, preflightGhDNSError)
	rejected := openshellRefusal("api.github.com", "policy_dns_no_valid_address")

	for _, tc := range []struct {
		name      string
		err       error
		logs      string
		logsErr   error
		addrs     []string
		lookupErr error
		want      string // "" for no output and no lookups
	}{
		{name: "rejected answer on a runner with the egress proxy", err: dnsErr,
			logs: rejected + rejected, addrs: []string{"127.0.0.2"},
			want: "sandbox=2 reasons=policy_dns_no_valid_address:2 runner_answer=loopback"},
		{name: "several codes are sorted", err: dnsErr,
			logs: openshellRefusal("api.github.com", "policy_dns_upstream_timeout") + rejected, addrs: []string{"140.82.112.5"},
			want: "sandbox=2 reasons=policy_dns_no_valid_address:1,policy_dns_upstream_timeout:1 runner_answer=other"},
		{name: "refusals of other hosts do not count", err: dnsErr,
			logs: openshellRefusal("example.com", "policy_dns_ineligible") +
				openshellRefusal("api.github.com.example.com", "policy_dns_ineligible"), addrs: []string{"140.82.112.5"},
			want: "sandbox=2 reasons=none runner_answer=other"},
		{name: "no logs and no answer", err: dnsErr,
			logsErr: errors.New("gateway down at 10.0.0.1"), lookupErr: errors.New("no such host"),
			want: "sandbox=2 reasons=unavailable runner_answer=none"},
		{name: "other failure", err: diagnosePreflightGitHubFailure(1, nil, "HTTP 401: Bad credentials")},
		{name: "passed check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			origLogs, origLookup := preflightCollectLogsFn, preflightRunnerLookupFn
			t.Cleanup(func() { preflightCollectLogsFn, preflightRunnerLookupFn = origLogs, origLookup })
			preflightCollectLogsFn = func(ctx context.Context, name, source string) (string, error) {
				calls++
				limit, ok := ctx.Deadline()
				assert.True(t, ok && time.Until(limit) <= preflightEvidenceTimeout, "reading the logs needs a short limit")
				assert.Equal(t, []string{"sb", "sandbox"}, []string{name, source})
				return tc.logs, tc.logsErr
			}
			preflightRunnerLookupFn = func(_ context.Context, host string) ([]net.IPAddr, error) {
				calls++
				assert.Equal(t, "api.github.com", host)
				var addrs []net.IPAddr
				for _, a := range tc.addrs {
					addrs = append(addrs, net.IPAddr{IP: net.ParseIP(a)})
				}
				return addrs, tc.lookupErr
			}

			var buf bytes.Buffer
			reportPreflightDNSEvidence(context.Background(), "sb", 2, tc.err, ui.New(&buf))

			if tc.want == "" {
				assert.Empty(t, buf.String())
				assert.Zero(t, calls, "a run without a DNS failure must not pay for the evidence")
				return
			}
			assert.Equal(t, "sandbox DNS evidence: "+tc.want, strings.TrimSpace(buf.String()))
			assert.NotContains(t, buf.String(), errPreflightGitHubDNS.Error(),
				"the behaviour suite reads this text as the terminal DNS failure")
		})
	}
}
