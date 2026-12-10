package binary

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CrossCompileOpts configures a cross-compilation build.
type CrossCompileOpts struct {
	Version      string // CLI version to embed (before stamp suffix)
	Arch         string
	DestPath     string
	VersionStamp string // e.g. "-vendored", "-crosscompiled", or ""
	SourceDir    string // optional module root; defaults to ModuleRoot()
	// Runner builds with RunnerBuildTag, leaving out the installer and
	// admin commands. Set it for vendored binaries, which workflows and
	// agents use only for runtime commands.
	Runner bool
}

// RunnerBuildTag is the build tag that leaves the installer and admin
// commands (admin, github, mint, repos, self-update) out of the binary.
// Source trees that predate the tag ignore it and build the full CLI.
const RunnerBuildTag = "fullsend_runner"

// ModuleRoot returns the fullsend module root directory, or an error if not
// inside a Go module checkout.
func ModuleRoot() (string, error) {
	goPath, lookErr := exec.LookPath("go")
	if lookErr != nil {
		return "", fmt.Errorf("Go toolchain not found: %w", lookErr)
	}
	modRootCmd := exec.Command(goPath, "env", "GOMOD")
	modOutput, err := modRootCmd.Output()
	if err != nil {
		return "", fmt.Errorf("finding module root: %w", err)
	}
	modPath := strings.TrimSpace(string(modOutput))
	if modPath == "" || modPath == os.DevNull {
		return "", fmt.Errorf("not in a Go module")
	}
	return filepath.Dir(modPath), nil
}

func resolveBuildRoot(sourceDir string) (string, error) {
	if sourceDir != "" {
		if err := ValidateSourceRoot(sourceDir); err != nil {
			return "", err
		}
		return filepath.Abs(sourceDir)
	}
	return ModuleRoot()
}

// CrossCompile builds a Linux fullsend binary and writes it to DestPath.
// Requires the Go toolchain and a fullsend module checkout (go env GOMOD).
func CrossCompile(opts CrossCompileOpts) error {
	goPath, lookErr := exec.LookPath("go")
	if lookErr != nil {
		return fmt.Errorf("Go toolchain not found — install Go or use a released version of fullsend: %w", lookErr)
	}

	modRoot, err := resolveBuildRoot(opts.SourceDir)
	if err != nil {
		return fmt.Errorf("not in a Go module — run from the fullsend source tree or use a released version: %w", err)
	}

	buildCmd := exec.Command(goPath, crossCompileArgs(opts.Version+opts.VersionStamp, opts.DestPath, opts.Runner)...)
	buildCmd.Dir = modRoot
	buildCmd.Env = append(os.Environ(), "GOTOOLCHAIN=auto", "GOOS=linux", "GOARCH="+opts.Arch, "CGO_ENABLED=0")
	buildCmd.Stderr = os.Stderr
	if err := buildCmd.Run(); err != nil {
		return fmt.Errorf("cross-compiling for linux/%s: %w", opts.Arch, err)
	}
	return nil
}

// crossCompileArgs returns the go build arguments for a Linux binary.
// -s -w strip the symbol table and DWARF, as .goreleaser.yml does, and
// -trimpath drops local file system paths. Stripping alone is not enough
// to keep a vendored binary under GitHub's blob API single-request size
// limit (#7581): the stripped full CLI regrew to that limit (#10287). A
// runner build therefore also sets RunnerBuildTag, which leaves out the
// installer and admin commands the vendored binary never runs.
//
// The version is stamped into both internal/buildinfo (current home) and
// internal/cli (pre-buildinfo source trees): SourceDir may point at an older
// checkout, and the linker silently ignores -X for a missing symbol.
func crossCompileArgs(versionLD, destPath string, runner bool) []string {
	args := []string{"build", "-trimpath"}
	if runner {
		args = append(args, "-tags", RunnerBuildTag)
	}
	return append(args,
		"-ldflags", fmt.Sprintf("-s -w -X github.com/fullsend-ai/fullsend/internal/buildinfo.version=%[1]s -X github.com/fullsend-ai/fullsend/internal/cli.version=%[1]s", versionLD),
		"-o", destPath,
		"./cmd/fullsend/",
	)
}
