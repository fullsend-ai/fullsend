package scaffold

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// GitLabFullsendVersionPlaceholder is the marker in install-fullsend-cli.sh
// that is replaced with the pinned fullsend CLI version.
const GitLabFullsendVersionPlaceholder = "__FULLSEND_VERSION__"

// gitLabControlScriptsDir is the scaffold directory that holds the GitLab
// CI helper scripts, relative to the fullsend-repo-gitlab root.
const gitLabControlScriptsDir = ".gitlab/ci/scripts/"

// gitLabControlScriptNames is every script the GitLab control jobs (poll
// and webhook dispatcher) source, directly or through another script:
// fullsend-poll.yml sources install-fullsend-cli.sh and run-poll-job.sh;
// fullsend-dispatcher.yml sources run-dispatcher-job.sh, which sources
// install-fullsend-cli.sh. The job scripts source pin-ci-job-identity.sh
// and select-gitlab-role-token.sh, and install-fullsend-cli.sh and
// pin-ci-job-identity.sh source trust-ci-server-ca.sh. Agent-job scripts
// (run-agent-job.sh, checkout-mr-source.sh) are not control scripts.
var gitLabControlScriptNames = []string{
	"install-fullsend-cli.sh",
	"pin-ci-job-identity.sh",
	"run-dispatcher-job.sh",
	"run-poll-job.sh",
	"select-gitlab-role-token.sh",
	"trust-ci-server-ca.sh",
}

// GitLabSafePinnedVersion matches a fullsend version that is safe to render
// into install-fullsend-cli.sh: it cannot add shell syntax to the script.
// It rejects GitLabFullsendVersionPlaceholder, which starts with '_'.
// internal/repos applies the same rule to a committed install script.
var GitLabSafePinnedVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// gitLabUnrenderedPlaceholder matches any scaffold placeholder token, such
// as __FULLSEND_VERSION__ or __CONTROL_RUNNER_TAGS__.
var gitLabUnrenderedPlaceholder = regexp.MustCompile(`__[A-Z][A-Z0-9_]*__`)

// ValidGitLabPinnedVersion reports whether version may be rendered into the
// GitLab control scripts. See GitLabSafePinnedVersion.
func ValidGitLabPinnedVersion(version string) bool {
	return GitLabSafePinnedVersion.MatchString(version)
}

// GitLabControlScriptNames returns the file names of the scripts the GitLab
// control jobs source, in lexical order.
func GitLabControlScriptNames() []string {
	return slices.Clone(gitLabControlScriptNames)
}

// RenderGitLabControlScripts returns the embedded GitLab control scripts,
// keyed by file name, with GitLabFullsendVersionPlaceholder replaced by
// version. It fails when version is not a ValidGitLabPinnedVersion, or when
// an embedded script contains any other placeholder token.
func RenderGitLabControlScripts(version string) (map[string][]byte, error) {
	if !ValidGitLabPinnedVersion(version) {
		return nil, fmt.Errorf("invalid fullsend version %q: must match %s", version, GitLabSafePinnedVersion)
	}
	scripts := make(map[string][]byte, len(gitLabControlScriptNames))
	for _, name := range gitLabControlScriptNames {
		content, err := GitLabPerRepoFile(gitLabControlScriptsDir + name)
		if err != nil {
			return nil, fmt.Errorf("read embedded %s: %w", name, err)
		}
		if err := checkGitLabScriptPlaceholders(name, string(content)); err != nil {
			return nil, err
		}
		scripts[name] = []byte(strings.ReplaceAll(string(content), GitLabFullsendVersionPlaceholder, version))
	}
	return scripts, nil
}

// checkGitLabScriptPlaceholders fails when content holds a placeholder other
// than GitLabFullsendVersionPlaceholder, which would be written unrendered.
// It checks the embedded content, not the rendered output, because a valid
// version may itself look like a placeholder.
func checkGitLabScriptPlaceholders(name, content string) error {
	for _, m := range gitLabUnrenderedPlaceholder.FindAllString(content, -1) {
		if m != GitLabFullsendVersionPlaceholder {
			return fmt.Errorf("embedded %s has unrendered placeholder %s", name, m)
		}
	}
	return nil
}

// WriteGitLabControlScripts renders the GitLab control scripts for version
// and writes them into a new directory with mode 0700, each file with mode
// 0500. When out is empty the directory is created with os.MkdirTemp;
// otherwise out is created and must not already exist (its parent must).
// It returns the absolute directory path. On failure it removes whatever it
// created.
func WriteGitLabControlScripts(out, version string) (string, error) {
	scripts, err := RenderGitLabControlScripts(version)
	if err != nil {
		return "", err
	}

	dir, err := createGitLabControlScriptsDir(out)
	if err != nil {
		return "", err
	}
	if err := writeGitLabControlScriptFiles(dir, scripts); err != nil {
		return "", errors.Join(err, RemoveGitLabControlScripts(dir))
	}
	return dir, nil
}

// createGitLabControlScriptsDir creates the output directory with mode
// exactly 0700 and returns its absolute path.
func createGitLabControlScriptsDir(out string) (string, error) {
	var dir string
	if out == "" {
		d, err := os.MkdirTemp("", "fullsend-gitlab-ci-scripts-")
		if err != nil {
			return "", fmt.Errorf("create scripts directory: %w", err)
		}
		// os.TempDir may be relative when TMPDIR is.
		abs, err := filepath.Abs(d)
		if err != nil {
			return "", errors.Join(fmt.Errorf("resolve scripts directory: %w", err), os.Remove(d))
		}
		dir = abs
	} else {
		abs, err := filepath.Abs(out)
		if err != nil {
			return "", fmt.Errorf("resolve --out %q: %w", out, err)
		}
		// os.Mkdir fails when anything, including a symlink, exists at abs.
		if err := os.Mkdir(abs, 0o700); err != nil {
			return "", fmt.Errorf("create scripts directory (it must not already exist): %w", err)
		}
		dir = abs
	}
	// Mkdir is subject to the umask; set the mode exactly.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", errors.Join(fmt.Errorf("set scripts directory mode: %w", err), os.Remove(dir))
	}
	return dir, nil
}

// writeGitLabControlScriptFiles creates each script exclusively in dir with
// mode exactly 0500.
func writeGitLabControlScriptFiles(dir string, scripts map[string][]byte) error {
	for _, name := range gitLabControlScriptNames {
		if err := writeExclusiveFile(filepath.Join(dir, name), scripts[name], 0o500); err != nil {
			return err
		}
	}
	return nil
}

func writeExclusiveFile(path string, content []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	_, werr := f.Write(content)
	// OpenFile's mode is subject to the umask; set it exactly.
	cerr := f.Chmod(mode)
	if err := errors.Join(werr, cerr, f.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// RemoveGitLabControlScripts removes the control scripts from dir and then
// dir itself. It removes nothing else: os.Remove fails on a non-empty
// directory, so a file it did not write is left in place.
func RemoveGitLabControlScripts(dir string) error {
	var errs []error
	for _, name := range gitLabControlScriptNames {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
