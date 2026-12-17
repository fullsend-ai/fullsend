package repos

import (
	"context"
	"fmt"
	"regexp"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// ScaffoldPRMetadata holds commit/PR metadata for scaffold file delivery.
// Values differ based on whether this is a fresh install, a version
// upgrade, or another update to an existing installation.
type ScaffoldPRMetadata struct {
	CommitMsg string
	PRTitle   string
	PRBody    string
	Branch    string
}

const (
	// DefaultScaffoldBranch is the branch name for fresh installations. It
	// is also reused for uninstall PR delivery (see UninstallPRMetadata)
	// since already-deployed per-repo shims only exclude this branch name
	// from triggering the fullsend dispatch job.
	DefaultScaffoldBranch = "fullsend/scaffold-install"

	// ScaffoldBumpBranchPrefix is the branch prefix for version upgrades.
	ScaffoldBumpBranchPrefix = "fullsend/bump-"
)

// versionCommentPattern matches "# vX.Y.Z" traceability comments in
// scaffold workflow files. The version tag is captured in group 1.
var versionCommentPattern = regexp.MustCompile(`# (v\d+\.\d+\.\d+(?:-[a-zA-Z0-9.-]+)?)`)

// gitlabVersionMarkerPattern matches the GitLab pipeline wrapper's version
// marker written by scaffold.FormatVersionMarker, either
// "# fullsend-ref: <sha> (vX.Y.Z)" or "# fullsend-ref: vX.Y.Z". The version
// tag is captured in group 1.
var gitlabVersionMarkerPattern = regexp.MustCompile(
	`#\s*fullsend-ref:\s+(?:\S+\s+\()?(v\d+\.\d+\.\d+(?:-[a-zA-Z0-9.-]+)?)`)

// versionSources lists, in order, the scaffold files that carry the
// installed fullsend version and the pattern that extracts it: the GitHub
// shim workflow and the GitLab pipeline wrapper.
var versionSources = []struct {
	path    string
	pattern *regexp.Regexp
}{
	{".github/workflows/fullsend.yaml", versionCommentPattern},
	{fullsendPipelineInclude, gitlabVersionMarkerPattern},
}

// ScaffoldMetadataOpts holds pre-fetched values for BuildScaffoldPRMetadata.
type ScaffoldMetadataOpts struct {
	// GuardInstalled indicates whether the repo already has fullsend
	// installed (true = upgrade path, false = fresh install). When nil,
	// the function defaults to fresh-install metadata.
	GuardInstalled *bool

	// OldVersion, when non-empty, overrides the existing-version detection
	// from the workflow file. Only meaningful on the upgrade path.
	OldVersion string

	// DeliveredFiles, when non-nil, are the scaffold files about to be
	// committed. The new version is then read from the version marker in
	// those files, because the delivered scaffold can be rendered at a
	// repository's fullsend_ref pin that differs from the running CLI's
	// release. A nil value means the upstreamTag argument is used as the
	// new version; a non-nil value whose files carry no version marker
	// leaves the new version unknown, so the change is not described as a
	// version bump.
	DeliveredFiles []forge.TreeFile

	// Forge names the target forge (ForgeGitHub, ForgeGitLab or
	// ForgeForgejo) and selects the change-request wording: merge request
	// and CI pipeline on GitLab, pull request and workflows elsewhere.
	// Empty means GitHub.
	Forge string

	// ConfigFiles, when non-nil, are the files the fresh-install
	// "Getting started" section reads the delivered .fullsend/config.yaml
	// (and .fullsend/config.base.yaml) from, so it lists only the built-in
	// agents that configuration enables. When nil, DeliveredFiles are read
	// instead. When neither carries a configuration, every built-in agent
	// is listed.
	ConfigFiles []forge.TreeFile
}

// BuildScaffoldPRMetadata returns PR metadata appropriate for the operation
// type: fresh install vs. version upgrade. Callers must indicate whether
// the repo is already installed via opts.GuardInstalled; when nil the
// function defaults to fresh-install metadata.
func BuildScaffoldPRMetadata(ctx context.Context, client forge.Client,
	owner, repo, upstreamTag string, opts ...ScaffoldMetadataOpts) ScaffoldPRMetadata {

	var o ScaffoldMetadataOpts
	if len(opts) > 0 {
		o = opts[0]
	}

	installed := o.GuardInstalled != nil && *o.GuardInstalled

	if !installed {
		configFiles := o.ConfigFiles
		if configFiles == nil {
			configFiles = o.DeliveredFiles
		}
		return freshInstallMetadata(o.Forge, deliveredConfig(configFiles))
	}

	// Upgrade path — repo was already installed.
	oldVersion := o.OldVersion
	if oldVersion == "" {
		oldVersion = detectExistingVersion(ctx, client, owner, repo)
	}
	newVersion := upstreamTag
	if o.DeliveredFiles != nil {
		newVersion = detectDeliveredVersion(o.DeliveredFiles)
	}
	return upgradeMetadata(o.Forge, oldVersion, newVersion)
}

// UninstallPRMetadata returns commit/PR metadata for scaffold file removal
// on forgeName (see ScaffoldMetadataOpts.Forge for the wording it selects).
//
// Branch intentionally reuses DefaultScaffoldBranch rather than a distinct
// uninstall branch name: already-deployed per-repo shims (see
// internal/scaffold/fullsend-repo/templates/shim-per-repo.yaml) only skip
// dispatch for head.ref == "fullsend/scaffold-install". A separate uninstall branch name
// would fail open and let the teardown PR trigger the fullsend dispatch job
// (with live WIF/mint credentials) against itself.
//
// Known limitation: because install and uninstall share a branch, an
// in-flight PR from one operation is not closed or relabeled when the other
// operation runs against the same repo (closeStaleScaffoldPRs in
// internal/layers/commit.go skips the current branch, and
// commitBranchAndPR treats an "already exists" PR as success without
// updating its title or body). If `repos install`/`converge` and
// `repos uninstall` race on the same repo, the surviving PR's title and body
// can describe the opposite of what its diff now does (e.g., an
// "initialize fullsend" PR whose diff deletes the workflow files, or vice
// versa). This is accepted for now — see docs/cli/repos.md's `repos
// uninstall` section — rather than adding branch-content detection or a
// forge "update PR title/body" call.
func UninstallPRMetadata(forgeName string) ScaffoldPRMetadata {
	return ScaffoldPRMetadata{
		CommitMsg: "chore: remove fullsend workflow",
		PRTitle:   "chore: remove fullsend workflow",
		PRBody:    uninstallBody(forgeName),
		Branch:    DefaultScaffoldBranch,
	}
}

// freshInstallMetadata returns metadata for a fresh per-repo installation
// on forgeName. cfg is the configuration the installation delivers, or nil
// when it is unknown.
func freshInstallMetadata(forgeName string, cfg config.PerRepoConfigReader) ScaffoldPRMetadata {
	return ScaffoldPRMetadata{
		CommitMsg: "chore: initialize fullsend per-repo installation",
		PRTitle:   "chore: initialize fullsend per-repo installation",
		PRBody:    freshInstallBody(forgeName, cfg),
		Branch:    DefaultScaffoldBranch,
	}
}

// upgradeMetadata returns metadata for a change to an existing
// installation. The change is described as a version bump only when both
// the installed and the new version tags are known and differ; otherwise
// (same version, or installed version unknown) it may be a configuration
// change alone, so a generic update message is used rather than claiming
// a bump that did not happen. The body uses forgeName's wording.
func upgradeMetadata(forgeName, oldVersion, newVersion string) ScaffoldPRMetadata {
	t := termsFor(forgeName)
	switch {
	case oldVersion != "" && newVersion != "" && oldVersion != newVersion:
		return ScaffoldPRMetadata{
			CommitMsg: fmt.Sprintf("chore: bump fullsend from %s to %s", oldVersion, newVersion),
			PRTitle:   fmt.Sprintf("chore: bump fullsend from %s to %s", oldVersion, newVersion),
			PRBody: fmt.Sprintf("This %s updates the %s from %s to %s.",
				t.short, t.pin, oldVersion, newVersion),
			Branch: ScaffoldBumpBranchPrefix + newVersion,
		}
	default:
		return ScaffoldPRMetadata{
			CommitMsg: "chore: update fullsend per-repo installation",
			PRTitle:   "chore: update fullsend per-repo installation",
			PRBody:    fmt.Sprintf("This %s updates the fullsend scaffold files.", t.short),
			Branch:    DefaultScaffoldBranch,
		}
	}
}

// detectExistingVersion reads the installed scaffold from the target
// repository and extracts the version tag from its traceability comment:
// "# v0.25.2" in the GitHub shim workflow, or the "# fullsend-ref:" marker
// in the GitLab pipeline wrapper. Returns an empty string if neither file
// exists or no version is found.
func detectExistingVersion(ctx context.Context, client forge.Client,
	owner, repo string) string {

	for _, src := range versionSources {
		content, err := client.GetFileContent(ctx, owner, repo, src.path)
		if err != nil {
			continue
		}
		matches := src.pattern.FindSubmatch(content)
		if len(matches) > 1 {
			return string(matches[1])
		}
	}
	return ""
}

// RuntimeSection renders the "Runtime" section appended to the scaffold PR
// body so the reviewer of a setup PR sees which agent runtime the repo will
// use and how to change it. An empty runtime means the default.
func RuntimeSection(runtime string) string {
	if runtime == "" {
		runtime = "claude"
	}
	return "\n\n## Runtime\n\n" +
		fmt.Sprintf("Agents in this repository run on **%s**", runtime) +
		" (`runtime:` in `.fullsend/config.yaml`). To change it later, edit that key, " +
		"re-run `fullsend github setup <owner/repo> --runtime <claude|pi|codex>`, or override a " +
		"single run with `fullsend run --runtime`. To put one agent on another runtime or model, " +
		"set runtime/model/effort on its `agents:` entry in the same file (`fullsend agent set <name> --runtime pi`). " +
		"See https://github.com/fullsend-ai/fullsend/blob/main/docs/runtimes.md."
}

// detectDeliveredVersion extracts the version tag from the scaffold files
// about to be committed, using the same markers as detectExistingVersion.
// Returns an empty string if none of the files carries a version.
func detectDeliveredVersion(files []forge.TreeFile) string {
	for _, src := range versionSources {
		for _, f := range files {
			if f.Path != src.path || f.Delete {
				continue
			}
			content, err := f.Bytes()
			if err != nil {
				continue
			}
			if matches := src.pattern.FindSubmatch(content); len(matches) > 1 {
				return string(matches[1])
			}
		}
	}
	return ""
}
