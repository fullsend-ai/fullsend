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
}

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

	buildCmd := exec.Command(goPath, crossCompileArgs(opts.Version+opts.VersionStamp, opts.DestPath)...)
	buildCmd.Dir = modRoot
	buildCmd.Env = append(os.Environ(), "GOTOOLCHAIN=auto", "GOOS=linux", "GOARCH="+opts.Arch, "CGO_ENABLED=0")
	buildCmd.Stderr = os.Stderr
	if err := buildCmd.Run(); err != nil {
		return fmt.Errorf("cross-compiling for linux/%s: %w", opts.Arch, err)
	}
	return nil
}

// crossCompileArgs returns the go build arguments for a vendored binary.
// -s -w strip the symbol table and DWARF, as .goreleaser.yml does. Stripping
// alone is not enough to keep the vendored binary under GitHub's blob API
// size limit (#7581): the stripped executable regrew to that limit, so it is
// also committed gzip-compressed (see GzipFile, #10287).
//
// The version is stamped into both internal/buildinfo (current home) and
// internal/cli (pre-buildinfo source trees): SourceDir may point at an older
// checkout, and the linker silently ignores -X for a missing symbol.
func crossCompileArgs(versionLD, destPath string) []string {
	return []string{"build",
		"-ldflags", fmt.Sprintf("-s -w -X github.com/fullsend-ai/fullsend/internal/buildinfo.version=%[1]s -X github.com/fullsend-ai/fullsend/internal/cli.version=%[1]s", versionLD),
		"-o", destPath,
		"./cmd/fullsend/",
	}
}
