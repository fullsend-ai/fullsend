//go:build fullsend_runner

package cli

import "github.com/spf13/cobra"

// addInstallerCommands registers nothing in a fullsend_runner build: the
// vendored binary runs only the runtime commands workflows and agents
// call (run, dispatch, poll, scan, post-review, issues and so on). Leaving
// out admin, github, mint, repos and self-update lets the linker drop the
// installer code and keeps the binary under GitHub's blob API size limit
// (#10287). Use a release or dev build for those commands.
func addInstallerCommands(*cobra.Command) {}
