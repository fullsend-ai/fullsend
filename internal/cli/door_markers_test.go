package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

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
