//go:build !fullsend_runner

package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRootCommand_FullBuildRegistersInstallerCommands(t *testing.T) {
	names := rootSubcommandNames()
	for _, name := range append(append([]string{}, installerCommandNames...), runtimeCommandNames...) {
		assert.True(t, names[name], "expected %s subcommand", name)
	}
}
