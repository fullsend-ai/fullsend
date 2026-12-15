package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
)

// Values of `fullsend poll --config-source` (#10283).
const (
	// pollConfigSourceLocal reads --fullsend-dir from the local filesystem.
	pollConfigSourceLocal = "local"
	// pollConfigSourceGitLabAPI reads --fullsend-dir, as a repository path,
	// from the GitLab Repository Files API at the --config-ref commit.
	pollConfigSourceGitLabAPI = "gitlab-api"
)

// maxPollConfigFileBytes caps each configuration file read through the API.
const maxPollConfigFileBytes = 1 << 20

// pollConfigRefPattern matches a full lowercase SHA-1 commit ID.
var pollConfigRefPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// pollConfigFile is a file materializePollConfig reads from the repository.
type pollConfigFile struct {
	// name is the path relative to the fullsend directory.
	name string
	// optional files may be absent (404); a required one may not.
	optional bool
}

// pollConfigFiles are the files the slash, events and webhook poll modes
// read from the fullsend directory: the config layers (buildRouter,
// gitlabFixBotIterationCap) and the local fix harness whose presence
// disables the pre-dispatch fix iteration cap check. config.yaml is
// required so that an unreadable or missing config never silently falls
// back to the built-in defaults (default agents on, kill switch off).
var pollConfigFiles = []pollConfigFile{
	{name: config.OverlayConfigFile},
	{name: config.BaseConfigFile, optional: true},
	{name: "harness/fix.yaml", optional: true},
	{name: "harness/fix.yml", optional: true},
}

// pollConfigSource is the parsed --config-source and --config-ref pair.
type pollConfigSource struct {
	kind string
	ref  string
}

// api reports whether config is read through the GitLab API.
func (s pollConfigSource) api() bool { return s.kind == pollConfigSourceGitLabAPI }

// validatePollConfigSource checks --config-source and --config-ref against
// the other poll flags before any credential is read. The local source
// (the default) accepts exactly what poll accepted before these flags
// existed, except that --config-ref is refused because it would be ignored.
func validatePollConfigSource(cmd *cobra.Command, src pollConfigSource, fullsendDir, forgeFlag, inputDriver, targetForge string) error {
	switch src.kind {
	case pollConfigSourceLocal:
		if src.ref != "" {
			return fmt.Errorf("--config-ref requires --config-source %s", pollConfigSourceGitLabAPI)
		}
		return nil
	case pollConfigSourceGitLabAPI:
	default:
		return fmt.Errorf("--config-source must be %q or %q (got %q)", pollConfigSourceLocal, pollConfigSourceGitLabAPI, src.kind)
	}

	if inputDriver == "jira-poll" {
		return fmt.Errorf("--config-source %s is not supported with --input-driver jira-poll yet: "+
			"the Jira harness materializer is not implemented (phase 2 of #10283); use --config-source %s",
			pollConfigSourceGitLabAPI, pollConfigSourceLocal)
	}
	switch inputDriver {
	case "":
		if forgeFlag != "gitlab" {
			return fmt.Errorf("--config-source %s requires --forge gitlab (got %q)", pollConfigSourceGitLabAPI, forgeFlag)
		}
	case "gitlab-webhook":
		if forgeFlag != "" && forgeFlag != "gitlab" {
			return fmt.Errorf("--config-source %s requires a GitLab forge (got --forge %q)", pollConfigSourceGitLabAPI, forgeFlag)
		}
	default:
		return fmt.Errorf("--config-source %s is not supported with --input-driver %q", pollConfigSourceGitLabAPI, inputDriver)
	}
	if cmd.Flags().Changed("target-forge") && targetForge != jirapoll.TargetForgeGitLab {
		return fmt.Errorf("--config-source %s requires a GitLab forge (got --target-forge %q)", pollConfigSourceGitLabAPI, targetForge)
	}
	if !pollConfigRefPattern.MatchString(src.ref) {
		return fmt.Errorf("--config-source %s requires --config-ref set to a full 40-character lowercase commit SHA (got %q)", pollConfigSourceGitLabAPI, src.ref)
	}
	return validateRepoFullsendDir(fullsendDir)
}

// validateRepoFullsendDir checks that dir is a clean, relative repository
// path inside the repository root, as --fullsend-dir must be with
// --config-source gitlab-api.
func validateRepoFullsendDir(dir string) error {
	switch {
	case dir == "" || dir == ".":
		return fmt.Errorf("--fullsend-dir %q must name a directory inside the repository with --config-source %s", dir, pollConfigSourceGitLabAPI)
	case strings.Contains(dir, `\`):
		return fmt.Errorf("--fullsend-dir %q must not contain a backslash", dir)
	case path.IsAbs(dir) || filepath.IsAbs(dir):
		return fmt.Errorf("--fullsend-dir %q must be a path relative to the repository root with --config-source %s", dir, pollConfigSourceGitLabAPI)
	case path.Clean(dir) != dir || filepath.Clean(dir) != dir:
		return fmt.Errorf("--fullsend-dir %q must be a clean path", dir)
	}
	for _, elem := range strings.Split(dir, "/") {
		if elem == ".." {
			return fmt.Errorf("--fullsend-dir %q must not contain '..'", dir)
		}
	}
	return nil
}

// resolvePollConfigDir returns the directory the poll's config loaders
// read: fullsendDir itself for the local source, or a private temporary
// copy of the files materializePollConfig reads at the pinned commit for
// the GitLab API source. cleanup is never nil.
func resolvePollConfigDir(ctx context.Context, src pollConfigSource, client forge.Client, projectPath, fullsendDir string) (string, func(), error) {
	if !src.api() {
		return fullsendDir, func() {}, nil
	}
	i := strings.LastIndex(projectPath, "/")
	if i <= 0 || i == len(projectPath)-1 {
		return "", func() {}, fmt.Errorf("--config-source %s: project path %q must be namespace/project", pollConfigSourceGitLabAPI, projectPath)
	}
	return materializePollConfig(ctx, client, projectPath[:i], projectPath[i+1:], fullsendDir, src.ref)
}

// verifiedFileFetcher is the strict Repository Files API read
// materializePollConfig requires; *gitlab.LiveClient implements it.
type verifiedFileFetcher interface {
	GetFileContentAtRefVerified(ctx context.Context, owner, repo, path, ref string, maxBytes int64) (*gitlab.VerifiedFile, error)
}

// materializePollConfig reads the poll configuration files under
// fullsendDir (a clean repository-relative path) at commit sha of
// owner/repo, and writes them to a new private temporary directory laid
// out like the fullsend directory, so the existing loaders run unchanged
// against it. It fails closed: the commit must resolve to exactly sha,
// every file must be read with the verified fetch (base64, content_sha256
// and blob_id checked, size capped), and only an optional file may be
// absent, and only as a 404 after the commit check passed. cleanup removes
// the directory and is never nil.
func materializePollConfig(ctx context.Context, client forge.Client, owner, repo, fullsendDir, sha string) (string, func(), error) {
	noop := func() {}
	if !pollConfigRefPattern.MatchString(sha) {
		return "", noop, fmt.Errorf("config ref %q is not a full 40-character lowercase commit SHA", sha)
	}
	if err := validateRepoFullsendDir(fullsendDir); err != nil {
		return "", noop, err
	}
	fetcher, ok := client.(verifiedFileFetcher)
	if !ok {
		return "", noop, fmt.Errorf("--config-source %s: the forge client does not support verified file reads", pollConfigSourceGitLabAPI)
	}

	got, err := client.GetRef(ctx, owner, repo, sha)
	if err != nil {
		return "", noop, fmt.Errorf("resolve config ref %s in %s/%s: %w", sha, owner, repo, err)
	}
	if got != sha {
		return "", noop, fmt.Errorf("config ref %s in %s/%s resolved to commit %q, not the pinned commit", sha, owner, repo, got)
	}

	// os.MkdirTemp creates the directory with mode 0700.
	dir, err := os.MkdirTemp("", "fullsend-poll-config-*")
	if err != nil {
		return "", noop, fmt.Errorf("create config directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	for _, f := range pollConfigFiles {
		repoPath := fullsendDir + "/" + f.name
		file, err := fetcher.GetFileContentAtRefVerified(ctx, owner, repo, repoPath, sha, maxPollConfigFileBytes)
		if err != nil {
			if f.optional && errors.Is(err, forge.ErrNotFound) {
				continue
			}
			cleanup()
			if errors.Is(err, forge.ErrNotFound) {
				return "", noop, fmt.Errorf("read %s at %s: %w (%s is required with --config-source %s)", repoPath, sha, err, f.name, pollConfigSourceGitLabAPI)
			}
			return "", noop, fmt.Errorf("read %s at %s: %w", repoPath, sha, err)
		}
		if file.CommitID != sha {
			cleanup()
			return "", noop, fmt.Errorf("read %s at %s: the API served commit %q", repoPath, sha, file.CommitID)
		}
		dst := filepath.Join(dir, filepath.FromSlash(f.name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			cleanup()
			return "", noop, fmt.Errorf("write %s: %w", f.name, err)
		}
		if err := os.WriteFile(dst, file.Content, 0o600); err != nil {
			cleanup()
			return "", noop, fmt.Errorf("write %s: %w", f.name, err)
		}
	}
	return dir, cleanup, nil
}
