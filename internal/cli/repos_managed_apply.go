package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// ManagedApply is the input from the trusted push preflight, never from a
// workflow_dispatch payload. Only the test harness supplies a mint for now.
// The workflow remains read-only pending the installer protection checks.
type ManagedApply struct {
	Target        repos.ManagedTarget
	RepositoryID  int64
	DefaultBranch string
	Reviewed      []byte
}

// ManagedApplyResult gives the run both PR links. On failure RecoveryPath
// names the private manifest for manual recovery. GeneratedPath, when set,
// keeps the unmodified installer output for retrying only the write-back.
type ManagedApplyResult struct {
	ScaffoldURL, WritebackURL   string
	RecoveryPath, GeneratedPath string
}

// InstallerClient exchanges the request for a client scoped to one repo.
// Keeping the token inside the adapter keeps it out of logs and manifests.
type InstallerClient func(context.Context, mintclient.MintRequest) (forge.Client, error)

// Run executes one already-serialized apply. Authentication of the caller,
// push and upstream checkout belongs to the reusable workflow (ADR 0184).
func (a ManagedApply) Run(ctx context.Context, mint InstallerClient) (result ManagedApplyResult, err error) {
	t := a.Target
	if mint == nil || a.RepositoryID <= 0 || a.DefaultBranch == "" || !validApplyCommit(t.Revision) ||
		upstreamRefOverride != t.Revision || t.Repo == "" || t.Owner == "" || strings.ContainsAny(t.Owner+t.Repo, "/*?[") {
		return result, errors.New("expected the reviewed repository and verified apply build")
	}
	if err := t.ValidateApplyManifest(a.Reviewed); err != nil {
		return result, err
	}
	fc, err := mint(ctx, mintclient.MintRequest{Role: "installer", Level: "write", Repos: []string{t.Repo}})
	if err != nil || fc == nil {
		return result, errors.New("installer/write was not granted")
	}

	dir, err := os.MkdirTemp("", "fullsend-apply-")
	if err != nil {
		return result, err
	}
	defer func() {
		if result.RecoveryPath == "" {
			_ = os.RemoveAll(dir)
		}
	}()
	path := filepath.Join(dir, "repos.yaml")
	if err := os.WriteFile(path, a.Reviewed, 0o600); err != nil {
		return result, err
	}

	// Authorization may take time. Check the approved bytes after minting
	// and before install can change even a single repository setting.
	_, current, err := a.snapshot(ctx, fc)
	if err != nil {
		return result, err
	}
	if !bytes.Equal(current, a.Reviewed) {
		return result, errors.New("a newer push superseded the reviewed repos.yaml")
	}

	// A partial install can already have persisted a public trace context.
	// Keep its file on every subsequent failure, including a failed PR.
	result.RecoveryPath = path
	report := newInstallJSONReport(false)
	// A grant cannot vouch for protection at install time. Check the live
	// rulesets and managed CODEOWNERS block on every attempt, including reruns.
	opts := &reposInstallConfig{
		manifest:                  path,
		concurrency:               1,
		requireManifestProtection: true,
	}
	if err := runReposInstallWithClient(ctx, opts, report, io.Discard, fc); err != nil {
		return result, errors.New("managed install failed, retain the recovery manifest")
	}
	if len(report.Repos) != 1 || !strings.EqualFold(report.Repos[0].Owner+"/"+report.Repos[0].Name, t.Owner+"/"+t.Repo) {
		return result, errors.New("managed install returned an unexpected repository")
	}
	switch report.Repos[0].Outcome {
	case installOutcomeInstalled, installOutcomeUpdated, installOutcomeAlreadyCurrent:
		result.ScaffoldURL = report.Repos[0].PullRequestURL
	default:
		return result, errors.New("managed install did not complete for the calling repository")
	}
	// The recovery proposal can include another author's edits. Keep the
	// installer's actual delta separate so retries can reconcile it again.
	generated, err := os.ReadFile(path)
	if err != nil {
		return result, errors.New("cannot read the installed manifest")
	}
	if !bytes.Equal(generated, a.Reviewed) {
		source := filepath.Join(dir, "install-output.yaml")
		if err := os.WriteFile(source, generated, 0o600); err != nil {
			return result, errors.New("cannot preserve the install output for retry")
		}
		result.GeneratedPath = source
		result.WritebackURL, err = a.writeBack(ctx, fc, result)
		if err != nil {
			return result, err
		}
	}
	result.RecoveryPath = ""
	result.GeneratedPath = ""
	return result, nil
}

func validApplyCommit(s string) bool {
	return commitSHAPattern.MatchString(s) && strings.Trim(s, "0") != ""
}

func (a ManagedApply) defaultHead(ctx context.Context, fc forge.Client) (string, error) {
	t := a.Target
	repo, err := fc.GetRepo(ctx, t.Owner, t.Repo)
	if err != nil || repo == nil || repo.ID != a.RepositoryID || repo.Fork || repo.Archived ||
		!strings.EqualFold(repo.FullName, t.Owner+"/"+t.Repo) || repo.DefaultBranch != a.DefaultBranch {
		return "", errors.New("cannot verify the calling repository and default branch")
	}
	sha, err := fc.GetBranchRef(ctx, t.Owner, t.Repo, a.DefaultBranch)
	if err != nil || !validApplyCommit(sha) {
		return "", errors.New("cannot verify the default branch commit")
	}
	return sha, nil
}

func (a ManagedApply) snapshot(ctx context.Context, fc forge.Client) (string, []byte, error) {
	t := a.Target
	// A pinned read can succeed after the branch moves. Retry once so an
	// unrelated push (which doesn't trigger apply) won't lose this run.
	for range 2 {
		sha, err := a.defaultHead(ctx, fc)
		if err != nil {
			return "", nil, err
		}
		data, err := fc.GetFileContentAtRef(ctx, t.Owner, t.Repo, "repos.yaml", sha)
		if err != nil {
			return "", nil, errors.New("cannot read repos.yaml at the default branch commit")
		}
		head, err := fc.GetBranchRef(ctx, t.Owner, t.Repo, a.DefaultBranch)
		if err != nil {
			return "", nil, errors.New("cannot recheck the default branch after reading repos.yaml")
		}
		if head == sha {
			return sha, data, nil
		}
	}
	return "", nil, errors.New("default branch kept moving while reading repos.yaml")
}

func (a ManagedApply) writeBack(ctx context.Context, fc forge.Client, result ManagedApplyResult) (string, error) {
	generated, err := os.ReadFile(result.GeneratedPath)
	if err != nil {
		return "", errors.New("cannot read the original install output")
	}
	t := a.Target
	base, latest, err := a.snapshot(ctx, fc)
	if err != nil {
		return "", err
	}
	plan, err := t.Reconcile(a.Reviewed, generated, latest)
	if err != nil || len(plan.Content) == 0 {
		return "", err
	}
	// Recovery must include unrelated edits that landed during install.
	// Save the exact proposed bytes before creating any remote resources.
	if err := plan.SaveRecovery(result.RecoveryPath); err != nil {
		return "", errors.New("could not save the reconciled manifest for recovery")
	}

	// Serialized attempts share a content prefix, but never write to a
	// pre-existing branch. A failed PR can leave its commit behind.
	digest := sha256.Sum256(plan.Content)
	prefix := fmt.Sprintf("fullsend/repos-writeback-%x", digest[:12])
	if url, err := a.findOpenWriteback(ctx, fc, prefix, base, plan.Content); err != nil || url != "" {
		return url, err
	}
	branch := prefix + "-" + rand.Text()
	if branch == a.DefaultBranch {
		return "", errors.New("write-back branch is the default branch")
	}
	if err := fc.CreateBranchFromSHA(ctx, t.Owner, t.Repo, branch, base); err != nil {
		return "", errors.New("cannot create a fresh write-back branch")
	}
	files := []forge.TreeFile{{Path: "repos.yaml", Content: plan.Content}}
	committed, err := fc.CommitFilesToBranch(ctx, t.Owner, t.Repo, branch, "chore(repos): record generated install values", files)
	if err != nil || !committed {
		return "", errors.New("could not commit the generated manifest")
	}

	// A race after reconciliation must not turn into a stale proposal.
	head, err := a.defaultHead(ctx, fc)
	if err != nil || head != base {
		return "", errors.New("default branch moved before the write-back PR")
	}
	body := "## Generated install values\n\n" + plan.Summary
	if result.ScaffoldURL != "" {
		body += "\nRelated scaffold PR: " + result.ScaffoldURL + "\n"
	}
	pr, err := fc.CreateChangeProposal(ctx, t.Owner, t.Repo, "chore(repos): record generated install values", body, branch, a.DefaultBranch)
	if err != nil || pr == nil || pr.URL == "" {
		return "", errors.New("could not open the manifest write-back PR")
	}
	return pr.URL, nil
}

// findOpenWriteback handles a lost response after GitHub created the PR. A
// matching branch name alone cannot prove that it carries our proposal.
func (a ManagedApply) findOpenWriteback(ctx context.Context, fc forge.Client, prefix, base string, content []byte) (string, error) {
	t := a.Target
	origin := t.Owner + "/" + t.Repo
	prs, err := fc.ListRepoPullRequests(ctx, t.Owner, t.Repo)
	if err != nil {
		return "", errors.New("cannot check for an open write-back PR")
	}
	for _, pr := range prs {
		if pr.Head != prefix && !strings.HasPrefix(pr.Head, prefix+"-") {
			continue
		}
		// A fork can choose the same branch name. A deleted fork has no HeadRepo.
		if !strings.EqualFold(pr.HeadRepo, origin) {
			continue
		}
		conflict := errors.New("cannot verify the existing write-back PR")
		info, err := fc.GetPullRequestInfo(ctx, t.Owner, t.Repo, pr.Number)
		if err != nil || info == nil || info.IsFork || !strings.EqualFold(info.HeadRepo, origin) ||
			!strings.EqualFold(info.BaseRepo, origin) || info.HeadRef != pr.Head || !validApplyCommit(info.HeadSHA) ||
			info.BaseRef != a.DefaultBranch || info.BaseSHA != base || info.ChangedFiles != 1 || info.HTMLURL == "" {
			return "", conflict
		}
		files, err := fc.ListPullRequestFiles(ctx, t.Owner, t.Repo, pr.Number)
		if err != nil || len(files) != 1 || files[0] != "repos.yaml" {
			return "", conflict
		}
		data, err := fc.GetFileContentAtRef(ctx, t.Owner, t.Repo, "repos.yaml", info.HeadSHA)
		if err != nil || !bytes.Equal(data, content) {
			return "", conflict
		}
		head, err := fc.GetPullRequestHeadSHA(ctx, t.Owner, t.Repo, pr.Number)
		if err != nil || head != info.HeadSHA {
			return "", conflict
		}
		return info.HTMLURL, nil
	}
	return "", nil
}
