package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestAgentResultMarker pins the agent-to-result-marker mapping the
// status notifier's preferred-marker wiring routes through: every
// built-in agent whose post step posts a marked result maps to that
// marker, and anything else maps to the empty string that keeps the
// first-result rule. A typo in the switch would pass every run-affinity
// test (they set markers directly) while dropping that agent's
// run-affine claim in production.
func TestAgentResultMarker(t *testing.T) {
	assert.Equal(t, "<!-- fullsend:review-agent -->", agentResultMarker("review"))
	assert.Equal(t, "<!-- fullsend:triage-agent -->", agentResultMarker("triage"))
	assert.Equal(t, "<!-- fullsend:prioritize-agent -->", agentResultMarker("prioritize"))
	assert.Equal(t, "", agentResultMarker("my-agent"), "a custom agent name maps to the empty string")
	assert.Equal(t, "", agentResultMarker(""), "an empty agent name maps to the empty string")
}

// TestDoorRunID pins the CI run ID precedence both posting doors share:
// GITHUB_RUN_ID first, then CI_PIPELINE_ID, and nothing outside CI.
func TestDoorRunID(t *testing.T) {
	getenv := func(env map[string]string) func(string) string {
		return func(name string) string { return env[name] }
	}

	assert.Equal(t, "42", doorRunID(getenv(map[string]string{"GITHUB_RUN_ID": "42", "CI_PIPELINE_ID": "7"})),
		"GITHUB_RUN_ID wins when both are set")
	assert.Equal(t, "7", doorRunID(getenv(map[string]string{"CI_PIPELINE_ID": "7"})),
		"CI_PIPELINE_ID is the fallback")
	assert.Equal(t, "", doorRunID(getenv(map[string]string{})),
		"outside CI there is no run ID")
}
