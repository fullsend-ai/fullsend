package install_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/install"
	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/failclass"
)

// TestInfraClassQuickTunnelRateLimited pins the classification of a
// Cloudflare quick tunnel that was rate-limited (error code 1015, #10308)
// for both drivers that start one. The error is infrastructure, so the
// suite's infrastructure retry handles it. It lives in the external
// install_test package because failclass imports install; the bridges are
// exported from openbao_test.go and trace_collector_test.go.
func TestInfraClassQuickTunnelRateLimited(t *testing.T) {
	for name, start := range map[string]func(*testing.T) error{
		"openbao":         install.StartRateLimitedOpenBaoForTest,
		"trace collector": install.StartRateLimitedTraceCollectorForTest,
	} {
		t.Run(name, func(t *testing.T) {
			err := start(t)
			require.Error(t, err)

			// Wrapped as StartVaultServer wraps the OpenBao start error.
			wrapped := fmt.Errorf("starting: %w", err)
			assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(wrapped),
				"a rate-limited quick tunnel is an environment condition, not a scenario assertion")

			var infra *behaviourfail.InfraError
			require.ErrorAs(t, wrapped, &infra)
			assert.Equal(t, "setup: cloudflare quick tunnel rate limited", infra.Reason)
			assert.Contains(t, err.Error(), "rate-limited by Cloudflare")
			assert.Contains(t, err.Error(), "error code: 1015")
		})
	}
}

// TestInfraClassVaultServerTunnelDownRequired pins that, with
// BEHAVIOUR_OPENBAO=true, a quick-tunnel service failure that outlasts
// the delayed retry still fails StartVaultServer as infrastructure
// instead of skipping the Vault scenarios (#10375).
func TestInfraClassVaultServerTunnelDownRequired(t *testing.T) {
	server, skip, err := install.StartVaultServerTunnelDownForTest(t, "true")
	require.Error(t, err)
	assert.Nil(t, server)
	assert.Empty(t, skip)
	assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(err))

	server, skip, err = install.StartVaultServerTunnelDownForTest(t, "")
	require.NoError(t, err, "auto mode skips instead")
	assert.Nil(t, server)
	assert.NotEmpty(t, skip)
}

// TestInfraClassServiceFailureThenOtherFailure pins that a start whose
// retried quick-tunnel service failure is followed by a failure of
// another kind (the replacement stalls, or the failed tunnel cannot be
// removed) still classifies as infrastructure, not as a scenario failure.
func TestInfraClassServiceFailureThenOtherFailure(t *testing.T) {
	for _, then := range []string{"stall", "removal"} {
		t.Run(then, func(t *testing.T) {
			err := install.StartOpenBaoAfterServiceFailureForTest(t, then)
			require.Error(t, err)
			// Wrapped as StartVaultServer wraps the OpenBao start error.
			assert.Equal(t, behaviourfail.Infrastructure, failclass.Classify(fmt.Errorf("starting OpenBao: %w", err)))
		})
	}
}
