//go:build fullsend_runner

package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Run with: go test -tags fullsend_runner -run TestRootCommand_RunnerBuild ./internal/cli/
// Other tests in this package exercise installer commands and expect a
// full build.
func TestRootCommand_RunnerBuildOmitsInstallerCommands(t *testing.T) {
	names := rootSubcommandNames()
	for _, name := range installerCommandNames {
		assert.False(t, names[name], "runner build must not register %s", name)
	}
	for _, name := range runtimeCommandNames {
		assert.True(t, names[name], "runner build must register %s", name)
	}
}
