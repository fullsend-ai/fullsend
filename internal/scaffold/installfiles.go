package scaffold

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// InstallFile is a file to commit during install.
type InstallFile struct {
	Path    string
	Content []byte
	Mode    string
}

// InstallFiles is the slice type returned by install collectors.
type InstallFiles []InstallFile

// perRepoThinCallers lists thin stage caller workflows installed directly
// into per-repo repos (in addition to the per-repo shim). These are
// workflows that receive workflow_dispatch events from external schedulers
// rather than being routed through the dispatch shim.
var perRepoThinCallers = []string{
	".github/workflows/prioritize.yml",
}

// PerRepoThinCallerPaths returns the workflow paths installed as thin
// callers during per-repo installation. Used by uninstall and remote
// scaffold to keep lifecycle operations in sync with install.
func PerRepoThinCallerPaths() []string {
	out := make([]string, len(perRepoThinCallers))
	copy(out, perRepoThinCallers)
	return out
}

// ReposCallerPath is shared by bootstrap, upgrades, CODEOWNERS and the
// reusable workflows that verify the caller. It is separate from the agent dispatch shim.
const ReposCallerPath = ".github/workflows/fullsend-repos.yml"

// ForkPRStubPath is where a GitHub per-repo install puts the fork pull
// request stub workflow. The stub runs on fork pull request events with no
// permissions and no secrets; the shim's workflow_run trigger then resolves
// the pull request from the default branch.
const ForkPRStubPath = ".github/workflows/fullsend-fork-pr.yaml"

// ForkPRStubTemplate is the stub's template in the fullsend-repo scaffold.
const ForkPRStubTemplate = "templates/fork-pr-per-repo.yaml"

// ForkPRStubWorkflowName is the stub's workflow name, which the shim's
// workflow_run trigger lists.
const ForkPRStubWorkflowName = "fullsend-fork-pr"

// RenderForkPRStub renders the fork pull request stub template content for
// installation at ForkPRStubPath, with the managed header.
func RenderForkPRStub(raw []byte, opts RenderOptions) (InstallFile, error) {
	rendered, err := RenderTemplate(ForkPRStubTemplate, raw, opts)
	if err != nil {
		return InstallFile{}, fmt.Errorf("rendering fork pull request stub: %w", err)
	}
	return InstallFile{
		Path:    ForkPRStubPath,
		Content: PrependManagedHeader(ForkPRStubPath, rendered),
		Mode:    "100644",
	}, nil
}

// ShimReferencesForkPRStub reports whether a shim workflow triggers on
// workflow_run for the fork pull request stub. A shim from a release before
// the stub existed does not, and such an install does not need the stub.
// Content that does not parse does not reference it.
func ShimReferencesForkPRStub(shim []byte) bool {
	var doc struct {
		On map[string]yaml.Node `yaml:"on"`
	}
	if err := yaml.Unmarshal(shim, &doc); err != nil {
		return false
	}
	node, ok := doc.On["workflow_run"]
	if !ok {
		return false
	}
	var trigger struct {
		Workflows []string `yaml:"workflows"`
	}
	if err := node.Decode(&trigger); err != nil {
		return false
	}
	return slices.Contains(trigger.Workflows, ForkPRStubWorkflowName)
}

// CollectPerRepoInstallFiles gathers files for per-repo installation whose
// non-vendored callers reference config.DefaultUpstreamRepo.
func CollectPerRepoInstallFiles(vendored bool, upstreamRef, upstreamTag string) (InstallFiles, error) {
	return CollectPerRepoInstallFilesWith(RenderOptionsForInstall(vendored, upstreamRef, upstreamTag))
}

// CollectPerRepoInstallFilesWith gathers files for per-repo installation
// rendered with opts, including the reusable workflow repository
// (opts.UpstreamRepo) non-vendored callers reference.
func CollectPerRepoInstallFilesWith(opts RenderOptions) (InstallFiles, error) {
	shimRaw, err := PerRepoShimTemplate()
	if err != nil {
		return nil, fmt.Errorf("loading per-repo shim template: %w", err)
	}
	shimRendered, err := RenderTemplate("templates/shim-per-repo.yaml", shimRaw, opts)
	if err != nil {
		return nil, fmt.Errorf("rendering per-repo shim: %w", err)
	}

	files := InstallFiles{{
		Path:    ".github/workflows/fullsend.yaml",
		Content: PrependManagedHeader(".github/workflows/fullsend.yaml", shimRendered),
		Mode:    "100644",
	}}

	stubRaw, err := FullsendRepoFile(ForkPRStubTemplate)
	if err != nil {
		return nil, fmt.Errorf("loading fork pull request stub template: %w", err)
	}
	stub, err := RenderForkPRStub(stubRaw, opts)
	if err != nil {
		return nil, err
	}
	files = append(files, stub)

	// Install thin caller workflows that are dispatched externally
	// (e.g. prioritize.yml receives dispatches from the org-level
	// scheduler rather than through the dispatch shim).
	for _, path := range perRepoThinCallers {
		raw, readErr := FullsendRepoFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("loading per-repo thin caller %s: %w", path, readErr)
		}
		rendered, renderErr := RenderTemplate(path, raw, opts)
		if renderErr != nil {
			return nil, fmt.Errorf("rendering per-repo thin caller %s: %w", path, renderErr)
		}
		files = append(files, InstallFile{
			Path:    path,
			Content: PrependManagedHeader(path, rendered),
			Mode:    "100644",
		})
	}

	return files, nil
}

// CollectGitLabPerRepoInstallFiles gathers CI template files for GitLab
// per-repo installation.
//
// The embedded .fullsend/config.yaml is excluded — callers generate a
// config with roles and forge field instead.
//
// The embedded root .gitignore is also excluded: installing it would
// overwrite a consumer's existing ignore file with a one-line fragment.
// The embed still ships for docs/tests; adopters (and the guide) add
// output/ themselves. When --output-dir sits inside --target-repo
// (GitLab layout), fullsend run omits that top-level directory from the
// sandbox tarball and .git/info/exclude via outputDirExcludeRel.
//
// The root .gitlab-ci.yml is also excluded: the install flow merges
// fullsend's include directive and workflow rules into the consumer's
// existing file (or creates a minimal one) instead of overwriting it.
// See MergeGitLabCI in internal/repos/gitlabci.go.
//
// agentRunnerTags and controlRunnerTags specify GitLab runner tags to
// inject into agent (data-plane) and control-plane CI job definitions.
// controlRunnerVariables are merged into the control jobs' variables:
// blocks (see RenderControlRunnerVariables).
// upstreamRef and upstreamTag control the version marker embedded in the
// pipeline wrapper for upgrade/status drift detection.
func CollectGitLabPerRepoInstallFiles(agentRunnerTags, controlRunnerTags []string, controlRunnerVariables map[string]string, upstreamRef, upstreamTag string) (InstallFiles, error) {
	agentTagYAML := FormatRunnerTags(agentRunnerTags)
	controlTagYAML := FormatRunnerTags(controlRunnerTags)
	versionMarker := FormatVersionMarker(upstreamRef, upstreamTag)
	fullsendVersion := ResolveFullsendVersion(upstreamRef, upstreamTag)
	runnerImageTag := ResolveRunnerImageTag(upstreamRef, upstreamTag)
	controlOnAgentRunners := ControlJobsOnAgentRunners(agentRunnerTags, controlRunnerTags)
	var files InstallFiles
	err := WalkGitLabPerRepo(func(path string, content []byte) error {
		if path == ".fullsend/config.yaml" || path == ".gitignore" || path == ".gitlab-ci.yml" {
			return nil
		}
		rendered := strings.ReplaceAll(string(content), "__AGENT_RUNNER_TAGS__", agentTagYAML)
		rendered = strings.ReplaceAll(rendered, "__CONTROL_RUNNER_TAGS__", controlTagYAML)
		rendered = strings.ReplaceAll(rendered, "__FULLSEND_VERSION__", fullsendVersion)
		rendered = RenderRunnerImageTag(rendered, runnerImageTag, controlOnAgentRunners)
		rendered, err := RenderControlRunnerVariables(path, rendered, controlRunnerVariables)
		if err != nil {
			return err
		}
		// Embed a version marker in the pipeline wrapper so that
		// extractWorkflowRef (via glWorkflowRefPattern) can detect
		// the installed version for status and upgrade operations.
		if path == ".gitlab/ci/fullsend-pipeline.yml" && versionMarker != "" {
			rendered = InsertAfterDocStart(rendered, versionMarker)
		}
		files = append(files, InstallFile{
			Path:    path,
			Content: []byte(rendered),
			Mode:    FileMode(path),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking GitLab per-repo scaffold: %w", err)
	}
	return files, nil
}

// formatVersionMarker returns a YAML comment line containing the version
// for drift detection. The comment uses "fullsend-ref:" which is matched
// by glWorkflowRefPattern (\bref:) because the hyphen before "ref"
// creates a word boundary. Returns "" when no version is available.
//
// When both upstreamRef (a commit SHA) and upstreamTag (a human-readable
// version) are set and differ, the marker includes a parenthesized
// annotation: "# fullsend-ref: <sha> (<tag>)".
func FormatVersionMarker(upstreamRef, upstreamTag string) string {
	if upstreamRef == "" && upstreamTag == "" {
		return ""
	}
	if upstreamRef != "" && upstreamTag != "" && upstreamTag != upstreamRef {
		return "# fullsend-ref: " + upstreamRef + " (" + upstreamTag + ")"
	}
	version := upstreamTag
	if version == "" {
		version = upstreamRef
	}
	return "# fullsend-ref: " + version
}

// insertAfterDocStart inserts a line after the YAML document start
// marker (---\n). If no document start marker is present, the line
// is prepended.
func InsertAfterDocStart(content, line string) string {
	const docStart = "---\n"
	if strings.HasPrefix(content, docStart) {
		return docStart + line + "\n" + content[len(docStart):]
	}
	return line + "\n" + content
}

// formatRunnerTags formats runner tags as a YAML inline list.
func FormatRunnerTags(tags []string) string {
	if len(tags) == 0 {
		return "[]"
	}
	quoted := make([]string, len(tags))
	for i, t := range tags {
		quoted[i] = fmt.Sprintf("%q", t)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// ResolveFullsendVersion returns the version string for the
// __FULLSEND_VERSION__ placeholder in GitLab CI templates. The shared
// install-fullsend-cli.sh script uses this to install the CLI at runtime: version
// tags (v0.42.0) trigger a pre-built binary download from GitHub Releases;
// commit SHAs trigger a clone-and-build from source. Dev builds (both
// inputs empty) return "latest" so the before_script resolves the newest
// release. The before_script installs the pinned version unless the runner
// image's CLI already reports that release, in which case it keeps the
// image's binary (#9251).
func ResolveFullsendVersion(upstreamRef, upstreamTag string) string {
	if upstreamTag != "" {
		return upstreamTag
	}
	if upstreamRef != "" {
		return upstreamRef
	}
	return "latest"
}

// RunnerImageRepository is the image the GitLab CI templates run their
// agent jobs in, and their control jobs when ControlImageRef selects it.
// Only Fullsend's runner-image workflow publishes to it.
const RunnerImageRepository = "ghcr.io/fullsend-ai/fullsend-runner"

// ControlImageRepository is the slim image the GitLab CI templates run
// their control jobs (the poll and webhook dispatcher jobs) in (#9527). It
// carries the runner image's fullsend binary plus the few tools the control
// job scripts call, so control jobs on runners that pull images cold do not
// pull the full runner image. It is published under the same tags as
// RunnerImageRepository, by the same workflow.
const ControlImageRepository = "ghcr.io/fullsend-ai/fullsend-control"

// Runner image tags that are not release versions. RunnerImageLatestTag
// is published only for non-prerelease release tags, so it tracks
// releases. RunnerImageDevTag moves on every main push that changes the
// runner image and is not supported for production.
const (
	RunnerImageLatestTag = "latest"
	RunnerImageDevTag    = "dev"
)

// runnerImageTagPlaceholder is replaced with the resolved runner image
// tag in the GitLab CI templates (see RenderRunnerImageTag).
const runnerImageTagPlaceholder = "__FULLSEND_RUNNER_IMAGE_TAG__"

// legacyRunnerImageRef is the image reference GitLab templates hardcoded
// before the tag was rendered from fullsend_ref (#8865). Templates fetched
// from a ref that predates the placeholder still carry it.
const legacyRunnerImageRef = RunnerImageRepository + ":" + RunnerImageDevTag

// runnerReleaseRefPattern matches a Fullsend release ref (vX.Y.Z with an
// optional prerelease suffix) and captures the runner image tag, which is
// the version without the leading v. It mirrors job_image_release_version
// in hack/gitlab-runner-vm/executor/gateway.sh.
var runnerReleaseRefPattern = regexp.MustCompile(`^v([0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?)$`)

// ResolveRunnerImageTag returns the fullsend-runner image tag the GitLab CI
// templates run, derived from the same inputs as ResolveFullsendVersion so
// the image follows the pinned CLI:
//
//   - a release ref or tag (vX.Y.Z) selects the release image X.Y.Z;
//   - no ref at all (a dev build with no fullsend_ref, which installs the
//     latest release CLI) selects "latest", which tracks releases;
//   - any other ref (a branch such as main, or an untagged commit SHA)
//     selects "dev". The runner image is built only for main commits that
//     touch its inputs, so such a ref cannot map to an image of its own;
//     pinning one is the explicit opt-in to main's image.
func ResolveRunnerImageTag(upstreamRef, upstreamTag string) string {
	for _, ref := range []string{upstreamTag, upstreamRef} {
		if m := runnerReleaseRefPattern.FindStringSubmatch(ref); m != nil {
			return m[1]
		}
	}
	if upstreamRef == "" && upstreamTag == "" {
		return RunnerImageLatestTag
	}
	return RunnerImageDevTag
}

// IsRunnerImageTag reports whether tag is one ResolveRunnerImageTag can
// return: a release version (X.Y.Z, optionally a prerelease), "latest",
// or "dev".
func IsRunnerImageTag(tag string) bool {
	if tag == RunnerImageLatestTag || tag == RunnerImageDevTag {
		return true
	}
	return runnerReleaseRefPattern.MatchString("v" + tag)
}

// ControlJobsOnAgentRunners reports whether the GitLab control jobs can run
// on the agent (sandbox) runners: every control runner tag is also an agent
// runner tag. GitLab runs a job only on a runner that has all of the job's
// tags, so when the control tags are a subset of the agent tags, control jobs
// can land on the sandbox runner fleet. Like the repos install overlap
// warning built on it, this sees only the configured tags and assumes the
// sandbox runners carry no tags beyond the agent tags. Either set being empty
// is false: an unset control_runner_tags renders tags: [] and never inherits
// the agent tags.
func ControlJobsOnAgentRunners(agentRunnerTags, controlRunnerTags []string) bool {
	if len(agentRunnerTags) == 0 || len(controlRunnerTags) == 0 {
		return false
	}
	agent := make(map[string]bool, len(agentRunnerTags))
	for _, tag := range agentRunnerTags {
		agent[tag] = true
	}
	for _, tag := range controlRunnerTags {
		if !agent[tag] {
			return false
		}
	}
	return true
}

// ControlImageFirstRelease is the first release version (without the leading
// v) that publishes ControlImageRepository. Release tags before it have no
// control image, so a pin or upgrade to one keeps the runner image in the
// control jobs. Prereleases of this version publish the image too.
const ControlImageFirstRelease = "0.60.0"

// controlImageLatestPublished reports whether ControlImageRepository has a
// RunnerImageLatestTag image. That tag moves only when a non-prerelease
// release is published, so it does not exist until the
// ControlImageFirstRelease final ships (#10503). Set it to true once that
// release has published ghcr.io/fullsend-ai/fullsend-control:latest. It is a
// variable only so tests can cover both states.
var controlImageLatestPublished = false

// controlImagePublishedFor reports whether ControlImageRepository has an
// image at tag: "dev" is decided by the caller, "latest" only once
// controlImageLatestPublished, and a release tag has one only from
// ControlImageFirstRelease on. A tag that is not a release version is
// treated as published.
func controlImagePublishedFor(tag string) bool {
	if tag == RunnerImageLatestTag {
		return controlImageLatestPublished
	}
	m := runnerReleaseRefPattern.FindStringSubmatch("v" + tag)
	if m == nil {
		return true
	}
	return compareCoreVersions(tag, ControlImageFirstRelease) >= 0
}

// compareCoreVersions compares the X.Y.Z cores of two release versions,
// ignoring any prerelease suffix. It returns -1, 0 or 1.
func compareCoreVersions(a, b string) int {
	pa, pb := coreVersionParts(a), coreVersionParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func coreVersionParts(v string) [3]int {
	core, _, _ := strings.Cut(v, "-")
	var parts [3]int
	for i, field := range strings.SplitN(core, ".", 3) {
		n, err := strconv.Atoi(field)
		if err == nil {
			parts[i] = n
		}
	}
	return parts
}

// ControlImageRef returns the image reference the GitLab control jobs run
// for a runner image tag: the control image at the same tag, or the runner
// image when the control image cannot run them:
//
//   - for a release before ControlImageFirstRelease: the control image was
//     not published for it;
//   - for RunnerImageLatestTag, until controlImageLatestPublished: no
//     release has published a control image under that tag yet;
//   - for RunnerImageDevTag: a branch or commit SHA pin makes
//     install-fullsend-cli.sh build the CLI from source, which needs the Go
//     toolchain that only the runner image carries;
//   - when onAgentRunners (see ControlJobsOnAgentRunners): the sandbox
//     runners' executor (hack/gitlab-runner-vm) reads the OpenShell version
//     from every job's image and accepts only runner images.
func ControlImageRef(tag string, onAgentRunners bool) string {
	if tag == RunnerImageDevTag || onAgentRunners || !controlImagePublishedFor(tag) {
		return RunnerImageRepository + ":" + tag
	}
	return ControlImageRepository + ":" + tag
}

// RenderRunnerImageTag renders tag into the runner and control image
// references of a GitLab CI template; control image references take
// ControlImageRef(tag, controlOnAgentRunners). Besides the placeholders, it
// rewrites the legacy hardcoded ":dev" runner reference so templates fetched
// from an older pinned ref also run the image matching that ref instead of
// tracking main.
func RenderRunnerImageTag(content, tag string, controlOnAgentRunners bool) string {
	return strings.NewReplacer(
		RunnerImageRepository+":"+runnerImageTagPlaceholder, RunnerImageRepository+":"+tag,
		ControlImageRepository+":"+runnerImageTagPlaceholder, ControlImageRef(tag, controlOnAgentRunners),
		legacyRunnerImageRef, RunnerImageRepository+":"+tag,
	).Replace(content)
}
