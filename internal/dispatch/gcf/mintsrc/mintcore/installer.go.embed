package mintcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
)

// RoleInstaller is the mint role of the managed repos.yaml workflows: read
// for the pull-request preview and the scheduled drift check, write for the
// apply on merge (ADR 0101). It is an infrastructure role, not an agent role.
const RoleInstaller = "installer"

// installerWorkflowEvents names, for each installer level, the trusted
// reusable workflow files that may receive the level and the one event each
// must run on (ADR 0101, #10320). Every other workflow, and every other
// event, is refused.
//
// Fork pull requests get no installer/read token. The pull_request_target
// event, which runs with a token for a fork pull request, is not on this
// list. A fork pull_request run can still carry an OIDC token when the
// repository grants write permissions to fork workflows, so the preview
// also verifies against the GitHub API that the pull request's head belongs
// to the calling repository (checkInstallerPreviewPrerequisites).
var installerWorkflowEvents = map[string]map[string]string{
	LevelRead: {
		"reusable-repos-plan.yml":  "pull_request",
		"reusable-repos-drift.yml": "schedule",
	},
	LevelWrite: {
		"reusable-repos-apply.yml": "push",
	},
}

// installerMetadataPermissions is the permission set of the internal token
// that reads the calling repository's default branch before an
// installer/write issuance. The token stays inside the mint.
var installerMetadataPermissions = map[string]string{"metadata": "read"}

// installerPullRequestPermissions is the permission set of the internal
// token that reads the pull request behind an installer/read preview. The
// token stays inside the mint.
var installerPullRequestPermissions = map[string]string{"pull_requests": "read", "metadata": "read"}

// installerPullRequestRefRE matches the ref claim of a pull_request run.
var installerPullRequestRefRE = regexp.MustCompile(`^refs/pull/([0-9]+)/merge$`)

// errInstallerWriteWithheld is returned for every installer/write request
// that passes all the other checks. ADR 0113 gates issuance on the installer
// App's own ruleset bypass status, and that check stays unimplemented until
// the sandbox validation in #10343 confirms GitHub reports it. Until then
// the mint cannot establish the required protections, so it fails closed.
var errInstallerWriteWithheld = errors.New("installer/write is withheld: the mint cannot yet verify the repository's required protections (ADR 0113)")

// authorizeInstallerRequest applies the installer role's request policy
// after OIDC authentication and before any repository-scope or foreign-grant
// check. Both levels are limited to the calling repository, so a foreign
// grant can never extend the role to another repository or org. Each level
// is bound to its trusted reusable workflows and their events. installer/write
// also requires the reusable workflow to be pinned to a full commit SHA that
// matches the job_workflow_sha claim, so a branch or tag name cannot select a
// later, unreviewed commit.
//
// The checks that need the GitHub API (the default branch and the
// protections) run later in checkInstallerWritePrerequisites.
func authorizeInstallerRequest(claims *Claims, level string, isTargetForeign bool, repos []string, workflowHostRepos map[string]bool) error {
	if isTargetForeign {
		return errors.New("installer tokens are limited to the calling repository; target_org must be the caller's org")
	}
	if len(repos) != 1 || !strings.EqualFold(repos[0], repositoryBareName(claims.Repository)) {
		return errors.New("installer tokens are limited to the calling repository; repos must be exactly the requesting repository")
	}

	workflows, ok := installerWorkflowEvents[level]
	if !ok {
		return fmt.Errorf("installer level %q has no workflow policy", level)
	}
	host, path, revision, ok := splitJobWorkflowRef(claims.JobWorkflowRef)
	if !ok || !isTrustedWorkflowHost(host, workflowHostRepos) {
		return fmt.Errorf("installer/%s requires a reusable workflow from a trusted workflow host", level)
	}
	file, ok := strings.CutPrefix(path, ".github/workflows/")
	event, allowed := workflows[file]
	if !ok || !allowed {
		return fmt.Errorf("workflow %q may not request installer/%s", path, level)
	}
	if claims.EventName != event {
		return fmt.Errorf("installer/%s from %s requires the %s event, got %q", level, file, event, claims.EventName)
	}

	if level == LevelWrite {
		if !isFullCommitSHA(revision) || !strings.EqualFold(revision, claims.JobWorkflowSHA) {
			return errors.New("installer/write requires the reusable workflow to be pinned to an immutable commit")
		}
	}
	return nil
}

// splitJobWorkflowRef splits a job_workflow_ref claim
// ("owner/repo/path@revision") into the host repository, the
// repository-relative workflow path and the revision.
func splitJobWorkflowRef(ref string) (host, path, revision string, ok bool) {
	pathAndRepo, revision, found := strings.Cut(ref, "@")
	if !found || revision == "" {
		return "", "", "", false
	}
	parts := strings.SplitN(pathAndRepo, "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}
	return parts[0] + "/" + parts[1], parts[2], revision, true
}

// isTrustedWorkflowHost reports whether host is the upstream repository,
// which is always trusted, or one of WORKFLOW_HOST_REPOS. Owner and name
// compare case-insensitively, as GitHub treats them.
func isTrustedWorkflowHost(host string, workflowHostRepos map[string]bool) bool {
	lower := strings.ToLower(host)
	return lower+"/" == upstreamRepoPrefix || workflowHostRepos[lower]
}

// isFullCommitSHA reports whether s is a full 40-character hex commit SHA.
func isFullCommitSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// checkInstallerPrerequisites runs the installer checks that need the GitHub
// API. installer/write (every request, re-runs included, no cached result)
// goes through checkInstallerWritePrerequisites, and an installer/read
// preview on a pull_request through checkInstallerPreviewPrerequisites.
// Other requests have none. Errors are *mintError.
func (h *Handler) checkInstallerPrerequisites(ctx context.Context, claims *Claims, level, org, repo string) error {
	switch {
	case level == LevelWrite:
		return h.checkInstallerWritePrerequisites(ctx, claims, org, repo)
	case level == LevelRead && claims.EventName == "pull_request":
		return h.checkInstallerPreviewPrerequisites(ctx, claims, org, repo)
	}
	return nil
}

// checkInstallerPreviewPrerequisites verifies that the pull request behind an
// installer/read preview has its head in the calling repository. A
// pull_request run from a fork has the same event name and base repository
// claims as a same-repository one, so only the GitHub API tells them apart.
// Issuance is refused when the head repository cannot be established.
// Errors are *mintError.
func (h *Handler) checkInstallerPreviewPrerequisites(ctx context.Context, claims *Claims, org, repo string) error {
	ctx, span := startSpan(ctx, "mint.installer_preview_check", stageAuthorization)
	err := h.checkInstallerPreviewPrerequisitesInner(ctx, claims, org, repo)
	span.recordError(err)
	span.end()
	return err
}

func (h *Handler) checkInstallerPreviewPrerequisitesInner(ctx context.Context, claims *Claims, org, repo string) error {
	m := installerPullRequestRefRE.FindStringSubmatch(claims.Ref)
	if m == nil {
		umsg := "installer/read for a preview requires a pull request ref"
		return &mintError{status: http.StatusForbidden, msg: fmt.Sprintf("%s: ref=%q", umsg, claims.Ref), userMsg: umsg}
	}

	jwt, installationID, err := h.installerInstallation(ctx, org, repo)
	if err != nil {
		return err
	}
	headRepo, err := readPullRequestHeadRepo(ctx, h.githubBaseURL, jwt, installationID, org, repo, m[1])
	if err != nil {
		return &mintError{status: http.StatusBadGateway, msg: err.Error()}
	}
	if !strings.EqualFold(headRepo, claims.Repository) {
		umsg := "installer/read for a preview requires a pull request from the calling repository"
		return &mintError{status: http.StatusForbidden, msg: fmt.Sprintf("%s: head_repo=%q repository=%q", umsg, headRepo, claims.Repository), userMsg: umsg}
	}
	return nil
}

// installerInstallation authenticates as the installer App and finds its
// installation covering org/repo. Errors are *mintError.
func (h *Handler) installerInstallation(ctx context.Context, org, repo string) (jwt string, installationID int64, err error) {
	appID, err := h.lookupRoleAppID(RoleInstaller)
	if err != nil {
		return "", 0, &mintError{status: http.StatusForbidden, msg: fmt.Sprintf("looking up app ID for role %s: %v", RoleInstaller, err)}
	}
	pemData, err := h.pemAccessor.AccessPEM(ctx, RoleInstaller)
	if err != nil {
		return "", 0, &mintError{status: http.StatusForbidden, msg: fmt.Sprintf("reading PEM secret for role %s: %v", RoleInstaller, err)}
	}
	defer zeroSlice(pemData)
	jwt, err = GenerateAppJWT(appID, pemData)
	if err != nil {
		return "", 0, &mintError{status: http.StatusInternalServerError, msg: fmt.Sprintf("generating app JWT: %v", err)}
	}

	inst, err := findInstallationDetails(ctx, h.githubBaseURL, jwt, org, repo)
	if err != nil {
		if errors.Is(err, ErrInstallationNotFound) {
			umsg := fmt.Sprintf("repository %s/%s is not covered by the installer App installation", org, repo)
			return "", 0, &mintError{status: http.StatusUnprocessableEntity, msg: umsg, userMsg: umsg}
		}
		return "", 0, &mintError{status: http.StatusBadGateway, msg: err.Error()}
	}
	return jwt, inst.ID, nil
}

// checkInstallerWritePrerequisites runs the installer/write checks that need
// the GitHub API, on every request (re-runs included) with no cached result.
// With the installer App it finds the calling repository's installation and
// reads the default branch, which the OIDC token does not carry; the ref
// claim must name it. It then applies the protection gate, which withholds
// issuance until #10343 is resolved (see errInstallerWriteWithheld).
// Errors are *mintError.
func (h *Handler) checkInstallerWritePrerequisites(ctx context.Context, claims *Claims, org, repo string) error {
	ctx, span := startSpan(ctx, "mint.installer_write_check", stageAuthorization)
	err := h.checkInstallerWritePrerequisitesInner(ctx, claims, org, repo)
	span.recordError(err)
	span.end()
	return err
}

func (h *Handler) checkInstallerWritePrerequisitesInner(ctx context.Context, claims *Claims, org, repo string) error {
	jwt, installationID, err := h.installerInstallation(ctx, org, repo)
	if err != nil {
		return err
	}

	defaultBranch, err := readDefaultBranch(ctx, h.githubBaseURL, jwt, installationID, org, repo)
	if err != nil {
		return &mintError{status: http.StatusBadGateway, msg: err.Error()}
	}
	if claims.Ref != "refs/heads/"+defaultBranch {
		umsg := "installer/write requires a push to the default branch of the calling repository"
		return &mintError{status: http.StatusForbidden, msg: fmt.Sprintf("%s: ref=%q default_branch=%q", umsg, claims.Ref, defaultBranch), userMsg: umsg}
	}

	log.Printf("installer/write prerequisites met but issuance withheld: source_repo=%s workflow_ref=%s ref=%s",
		claims.Repository, claims.JobWorkflowRef, claims.Ref)
	return &mintError{status: http.StatusForbidden, msg: errInstallerWriteWithheld.Error(), userMsg: errInstallerWriteWithheld.Error()}
}

// pullRequestResponse is the subset of GET /repos/{owner}/{repo}/pulls/{n}
// the mint reads. Head.Repo is null when the head repository was deleted.
type pullRequestResponse struct {
	Head struct {
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

// readPullRequestHeadRepo reads the full name of a pull request's head
// repository with a short-lived pull_requests:read installation token scoped
// to the calling repository.
func readPullRequestHeadRepo(ctx context.Context, githubBaseURL, jwt string, installationID int64, owner, repo, number string) (string, error) {
	token, err := createInstallationTokenWithPermissions(ctx, githubBaseURL, jwt, installationID,
		installerPullRequestPermissions, []string{repo})
	if err != nil {
		return "", fmt.Errorf("creating pull request token: %w", err)
	}

	reqURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%s", githubBaseURL, owner, repo, number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", fmt.Errorf("creating pull request request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", githubUserAgent())

	resp, err := mintHTTP(req)
	if err != nil {
		return "", &githubStatusError{msg: fmt.Sprintf("reading pull request: %v", err), err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", newGitHubStatusError(resp,
			fmt.Sprintf("reading pull request %s/%s#%s returned status %d", owner, repo, number, resp.StatusCode))
	}

	var pr pullRequestResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&pr); err != nil {
		return "", fmt.Errorf("decoding pull request: %w", err)
	}
	if pr.Head.Repo == nil || pr.Head.Repo.FullName == "" {
		return "", fmt.Errorf("pull request %s/%s#%s has no head repository", owner, repo, number)
	}
	return pr.Head.Repo.FullName, nil
}

// repositoryResponse is the subset of GET /repos/{owner}/{repo} the mint reads.
type repositoryResponse struct {
	DefaultBranch string `json:"default_branch"`
}

// readDefaultBranch reads a repository's default branch with a short-lived
// metadata:read installation token scoped to that repository.
func readDefaultBranch(ctx context.Context, githubBaseURL, jwt string, installationID int64, owner, repo string) (string, error) {
	token, err := createInstallationTokenWithPermissions(ctx, githubBaseURL, jwt, installationID,
		installerMetadataPermissions, []string{repo})
	if err != nil {
		return "", fmt.Errorf("creating repository metadata token: %w", err)
	}

	reqURL := fmt.Sprintf("%s/repos/%s/%s", githubBaseURL, owner, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", fmt.Errorf("creating repository request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", githubUserAgent())

	resp, err := mintHTTP(req)
	if err != nil {
		return "", &githubStatusError{msg: fmt.Sprintf("reading repository: %v", err), err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", newGitHubStatusError(resp,
			fmt.Sprintf("reading repository %s/%s returned status %d", owner, repo, resp.StatusCode))
	}

	var repoResp repositoryResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&repoResp); err != nil {
		return "", fmt.Errorf("decoding repository: %w", err)
	}
	if repoResp.DefaultBranch == "" {
		return "", fmt.Errorf("repository %s/%s has no default branch", owner, repo)
	}
	return repoResp.DefaultBranch, nil
}
