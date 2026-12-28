package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

// Code owners for the files that control privileged apply (ADR 0101).
//
// repos install names the declared code owners for repos.yaml, the managed
// workflow files and the code owners file itself, in a block that it owns
// inside the repository's code owners file. The entries alone do not stop
// a merge or a push: only an active ruleset that requires code owner review
// does (experiment 0033). CheckManifestProtection reports whether such a
// ruleset protects the default branch.

const (
	codeOwnersBlockBegin = "# BEGIN fullsend managed code owners (ADR 0101). repos install rewrites this block."
	codeOwnersBlockEnd   = "# END fullsend managed code owners"
	// codeOwnersGitLabSection puts the managed entries in a section of
	// their own on GitLab. GitLab requires an approval from each section
	// that matches a file, so an entry in another section cannot replace
	// them.
	codeOwnersGitLabSection = "[fullsend]"
	// manifestCodeOwnersPattern matches repos.yaml in any directory.
	manifestCodeOwnersPattern = "repos.yaml"
)

// codeOwnerHandlePattern accepts @user, @org/team (GitHub) or
// @group/subgroup (GitLab), and codeOwnerEmailPattern accepts an email
// address.
var (
	codeOwnerHandlePattern = regexp.MustCompile(`^@[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9_])?(?:/[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9_])?)*$`)
	codeOwnerEmailPattern  = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)
)

// ValidateCodeOwners checks the code_owners list at key. Each owner is a
// @user, @org/team or @group/subgroup handle or an email address, once.
func ValidateCodeOwners(key string, owners []string) error {
	seen := make(map[string]bool, len(owners))
	for i, owner := range owners {
		if !codeOwnerHandlePattern.MatchString(owner) && !codeOwnerEmailPattern.MatchString(owner) {
			return fmt.Errorf("%s[%d]: %q is not a code owner; use @user, @org/team, @group/subgroup or an email address", key, i, owner)
		}
		lower := strings.ToLower(owner)
		if seen[lower] {
			return fmt.Errorf("%s[%d]: %q is listed more than once", key, i, owner)
		}
		seen[lower] = true
	}
	return nil
}

// firstNonEmptyList returns the first non-empty list.
func firstNonEmptyList(lists ...[]string) []string {
	for _, l := range lists {
		if len(l) > 0 {
			return l
		}
	}
	return nil
}

// codeOwnersLocations returns where forgeName reads a code owners file.
// The first location is where install creates the file when the
// repository has none. On GitHub that is also the first place the forge
// looks; codeOwnersLookupOrder gives the forge's own order.
func codeOwnersLocations(forgeName string) []string {
	switch forgeName {
	case ForgeGitHub:
		return []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}
	case ForgeGitLab:
		// GitLab reads CODEOWNERS, then docs/, then .gitlab/; a new file
		// goes beside the other managed GitLab files.
		return []string{".gitlab/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}
	}
	return nil
}

// codeOwnersLookupOrder returns codeOwnersLocations in the order the forge
// reads them.
func codeOwnersLookupOrder(forgeName string) []string {
	if forgeName == ForgeGitLab {
		return []string{"CODEOWNERS", "docs/CODEOWNERS", ".gitlab/CODEOWNERS"}
	}
	return codeOwnersLocations(forgeName)
}

// managedCodeOwnersPatterns returns the code owners patterns for
// repos.yaml, the code owners file in every location the forge reads and
// the managed workflow files among scaffold: the files under .github/ on
// GitHub, and the root .gitlab-ci.yml and the files under .gitlab/ on
// GitLab. Each forge reads one file, so a pattern for a location that does
// not exist yet would stay inert until a pull request creates the file,
// which is exactly when it must force a code owner review; naming every
// location keeps a higher-precedence file from taking the managed entries
// out of review.
func managedCodeOwnersPatterns(forgeName string, files []forge.TreeFile, vendored bool) []string {
	set := map[string]bool{}
	for _, loc := range codeOwnersLocations(forgeName) {
		set["/"+loc] = true
	}
	switch forgeName {
	case ForgeGitHub:
		// The caller is rendered separately from the dispatch shim. Name it
		// even before bootstrap so a later PR adding it requires review.
		set["/"+scaffold.ReposCallerPath] = true
	case ForgeGitLab:
		set["/.gitlab-ci.yml"] = true
	}
	// The managed workflow entries cover every shim path the forge
	// supports, not only the one the freshly rendered scaffold carries:
	// a repository may run another supported extension, and the
	// protected file is the one it actually runs (#10701).
	for _, p := range ForgeConfigFor(forgeName).WorkflowPaths {
		set["/"+p] = true
	}
	if forgeName == ForgeGitHub && vendored {
		// Vendored workflows run local code from either supported defaults layout.
		set["/.github/workflows/reusable-*.yml"] = true
		set["/.defaults/"] = true
		set["/.fullsend/.defaults/"] = true
		set["/"+scaffold.PerRepoVendoredBinaryPath] = true
		set["/"+scaffold.VendorManifestPath(scaffold.PerRepoVendorPrefix)] = true
	}
	for _, f := range files {
		if f.Delete {
			continue
		}
		switch {
		case forgeName == ForgeGitHub && strings.HasPrefix(f.Path, ".github/"),
			forgeName == ForgeGitLab && (strings.HasPrefix(f.Path, ".gitlab/") || f.Path == ".gitlab-ci.yml"):
			set["/"+f.Path] = true
		}
	}
	patterns := make([]string, 0, len(set)+1)
	patterns = append(patterns, manifestCodeOwnersPattern)
	rest := make([]string, 0, len(set))
	for p := range set {
		rest = append(rest, p)
	}
	slices.Sort(rest)
	return append(patterns, rest...)
}

// renderCodeOwnersBlock renders the managed block that names owners for
// each pattern.
func renderCodeOwnersBlock(forgeName string, patterns, owners []string) string {
	var b strings.Builder
	b.WriteString(codeOwnersBlockBegin + "\n")
	if forgeName == ForgeGitLab {
		b.WriteString(codeOwnersGitLabSection + "\n")
	}
	ownerList := strings.Join(owners, " ")
	for _, p := range patterns {
		b.WriteString(p + " " + ownerList + "\n")
	}
	b.WriteString(codeOwnersBlockEnd + "\n")
	return b.String()
}

// mergeCodeOwnersBlock places the managed rules last. GitLab combines sections
// with the same name, so the previous section heading can keep user rules in
// their original section when the managed block moves.
func mergeCodeOwnersBlock(existing []byte, block, forgeName string) ([]byte, error) {
	text := string(existing)
	begin := strings.Index(text, codeOwnersBlockBegin)
	end := strings.Index(text, codeOwnersBlockEnd)
	switch {
	case begin < 0 && end < 0:
	case begin < 0 || end < begin:
		return nil, errors.New("the code owners file has an incomplete fullsend managed block; remove the fullsend BEGIN and END lines and run repos install again")
	default:
		if strings.Contains(text[begin+len(codeOwnersBlockBegin):], codeOwnersBlockBegin) {
			return nil, errors.New("the code owners file has more than one fullsend managed block; remove all but one and run repos install again")
		}
		after := text[end+len(codeOwnersBlockEnd):]
		if strings.Contains(after, codeOwnersBlockEnd) {
			return nil, errors.New("the code owners file has an extra fullsend END marker; keep one END line and run repos install again")
		}
		after = strings.TrimPrefix(after, "\n")
		prefix := text[:begin]
		if forgeName == ForgeGitLab {
			if strings.TrimSpace(after) == "" {
				return []byte(prefix + block + after), nil
			}
			// The END comment does not close the section. Keep its heading
			// for the entries that follow, even if later sections reopen it.
			for line := range strings.SplitSeq(text[begin:end], "\n") {
				header := strings.TrimSpace(line)
				if strings.HasPrefix(header, "[") || strings.HasPrefix(header, "^[") {
					prefix += line + "\n"
				}
			}
		}
		text = prefix + after
	}
	text = strings.TrimRight(text, "\n")
	if text != "" {
		text += "\n\n"
	}
	return []byte(text + block), nil
}

// codeOwnersFile is a planned change to the code owners file.
type codeOwnersFile struct {
	Path    string
	Content []byte
	// Changed reports whether Content differs from the file on the
	// default branch.
	Changed bool
	// Created reports that the repository has no code owners file yet.
	Created bool
	// HadBlock reports that the existing file has a managed block.
	HadBlock bool
}

// managedScaffoldFiles returns the scaffold files of the running release
// for forgeName. Their paths, not their content, select the managed
// workflow files the code owners block names, so a pinned fullsend_ref
// does not change the block.
func managedScaffoldFiles(owner, repo, forgeName string) ([]forge.TreeFile, error) {
	return BuildScaffoldFiles(InstallConfig{Owner: owner, Repo: repo, Forge: forgeName})
}

// planCodeOwnersFile reads the repository's code owners file and returns
// it with the managed block for owners. It returns nil when no owners are
// declared or the forge has no code owners file.
func planCodeOwnersFile(ctx context.Context, client forge.Client, owner, repo, forgeName string, owners []string, vendored bool) (*codeOwnersFile, error) {
	if len(owners) == 0 || len(codeOwnersLocations(forgeName)) == 0 {
		return nil, nil
	}
	scaffold, err := managedScaffoldFiles(owner, repo, forgeName)
	if err != nil {
		return nil, fmt.Errorf("listing managed files: %w", err)
	}
	path, existing, err := readCodeOwnersFile(ctx, client, owner, repo, forgeName)
	if err != nil {
		return nil, err
	}
	created := path == ""
	if created {
		path = codeOwnersLocations(forgeName)[0]
	}
	block := renderCodeOwnersBlock(forgeName, managedCodeOwnersPatterns(forgeName, scaffold, vendored), owners)
	merged, err := mergeCodeOwnersBlock(existing, block, forgeName)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// GitHub only loads CODEOWNERS files under 3 MB. Check the final bytes
	// so adding the managed block cannot leave the repository unprotected.
	if forgeName == ForgeGitHub && len(merged) >= 3_000_000 {
		return nil, fmt.Errorf("%s with the managed entries is %d bytes; GitHub requires CODEOWNERS under 3 MB", path, len(merged))
	}
	return &codeOwnersFile{
		Path:     path,
		Content:  merged,
		Changed:  !bytes.Equal(existing, merged),
		Created:  created,
		HadBlock: bytes.Contains(existing, []byte(codeOwnersBlockBegin)),
	}, nil
}

// readCodeOwnersFile returns the code owners file the forge uses and its
// content, or an empty path when the repository has none.
func readCodeOwnersFile(ctx context.Context, client forge.Client, owner, repo, forgeName string) (string, []byte, error) {
	paths := codeOwnersLookupOrder(forgeName)
	if forgeName == ForgeGitHub {
		return client.ReadFirstRegularFile(ctx, owner, repo, paths)
	}
	for _, p := range paths {
		content, err := client.GetFileContent(ctx, owner, repo, p)
		if err == nil {
			return p, content, nil
		}
		if !forge.IsNotFound(err) {
			return "", nil, fmt.Errorf("reading %s: %w", p, err)
		}
	}
	return "", nil, nil
}

// withCodeOwnersFile appends the planned code owners file to files when
// it changes.
func withCodeOwnersFile(ctx context.Context, client forge.Client, cfg InstallConfig, files []forge.TreeFile) ([]forge.TreeFile, *codeOwnersFile, error) {
	plan, err := planCodeOwnersFile(ctx, client, cfg.Owner, cfg.Repo, cfg.Forge, cfg.CodeOwners, cfg.VendorBinary)
	if err != nil || plan == nil || !plan.Changed {
		return files, plan, err
	}
	return append(files, forge.TreeFile{Path: plan.Path, Content: plan.Content, Mode: "100644"}), plan, nil
}

// codeOwnersComponent names the code owners file in convergence actions.
const codeOwnersComponent = "code-owners"

// preflightCodeOwners plans the code owners file and discards the plan, so
// install can stop on a file it cannot update before its first write.
func preflightCodeOwners(ctx context.Context, resolved ResolvedConfig) error {
	_, err := planCodeOwnersFile(ctx, resolved.ForgeConfig.Client, resolved.Owner, resolved.Repo, resolved.Forge, resolved.CodeOwners, resolved.Vendor)
	return err
}

// codeOwnersErrorAction describes a code owners planning failure.
func codeOwnersErrorAction(err error) ComponentAction {
	return ComponentAction{Component: codeOwnersComponent, Action: "error", Detail: "planning code owners: " + err.Error()}
}

// convergeCodeOwnersFile plans the managed code owners block for an
// already-installed or (in a dry run) a new repository. It returns the
// file to commit, if any, and the action that describes it.
func convergeCodeOwnersFile(ctx context.Context, resolved ResolvedConfig, dryRun bool, progress ProgressFunc) ([]forge.TreeFile, []ComponentAction, error) {
	repoFullName := resolved.Owner + "/" + resolved.Repo
	plan, err := planCodeOwnersFile(ctx, resolved.ForgeConfig.Client, resolved.Owner, resolved.Repo, resolved.Forge, resolved.CodeOwners, resolved.Vendor)
	if err != nil {
		detail := "planning code owners: " + err.Error()
		return nil, []ComponentAction{{Component: codeOwnersComponent, Action: "error", Detail: detail}}, fmt.Errorf("convergence errors: %s", detail)
	}
	if plan == nil {
		return nil, nil, nil
	}
	if !plan.Changed {
		return nil, []ComponentAction{{Component: codeOwnersComponent, Action: "none", Detail: "code owners entries in " + plan.Path + " are current"}}, nil
	}
	action, verb, done, doing := "update", "update", "updated", "Updating"
	if plan.Created {
		action, verb, done, doing = "add", "add", "added", "Adding"
	}
	detail := fmt.Sprintf("code owners entries for repos.yaml and the managed workflow files in %s (%s)", plan.Path, strings.Join(resolved.CodeOwners, " "))
	if dryRun {
		progress(repoFullName, "dry-run", "Would "+verb+" "+detail)
		return nil, []ComponentAction{{Component: codeOwnersComponent, Action: action, Detail: "would " + verb + " " + detail}}, nil
	}
	progress(repoFullName, "code-owners", doing+" "+detail)
	return []forge.TreeFile{{Path: plan.Path, Content: plan.Content, Mode: "100644"}},
		[]ComponentAction{{Component: codeOwnersComponent, Action: action, Detail: done + " " + detail}}, nil
}

// convergeManifestProtection runs CheckManifestProtection for a GitHub
// repository that declares code_owners, or for any repository when
// cfg.RequireManifestProtection is set, and reports the result. It
// returns nil when the check does not apply.
func convergeManifestProtection(ctx context.Context, resolved ResolvedConfig, cfg ConvergeConfig, progress ProgressFunc) *ManifestProtection {
	if !cfg.RequireManifestProtection && (resolved.Forge != ForgeGitHub || len(resolved.CodeOwners) == 0) {
		return nil
	}
	p := checkResolvedManifestProtection(ctx, resolved)
	progress(resolved.Owner+"/"+resolved.Repo, "manifest-protection", ManifestProtectionVerdict(p.Satisfied())+": "+p.Summary())
	return &p
}

// checkResolvedManifestProtection reads the default branch and runs
// CheckManifestProtection for resolved.
func checkResolvedManifestProtection(ctx context.Context, resolved ResolvedConfig) ManifestProtection {
	client := resolved.ForgeConfig.Client
	defaultBranch := ""
	if resolved.Forge == ForgeGitHub {
		info, err := client.GetRepo(ctx, resolved.Owner, resolved.Repo)
		if err != nil {
			return ManifestProtection{
				Supported:          true,
				CodeOwnersDeclared: len(resolved.CodeOwners) > 0,
				Problems:           []string{safeAPIError("reading the default branch", err).Error()},
			}
		}
		defaultBranch = info.DefaultBranch
	}
	return CheckManifestProtection(ctx, resolved, defaultBranch)
}

// PreflightManifestProtection checks every selected repository's manifest
// protection (ADR 0101) before install plans a manifest edit or writes to
// the forge. It runs the same check convergence runs per repository, so a
// refusal names the same prerequisites. A repository the check does not
// cover — a forge without rulesets, or an entry that declares no
// code_owners — is returned in skipped: install skips and reports it
// without failing the run. Every other refusal is returned in refused; a
// client configuration error fails the run.
func PreflightManifestProtection(ctx context.Context, m *Manifest, clients ForgeClientFactory, filter []string) ([]ConvergeResult, []ConvergeResult, error) {
	selected, err := selectManifestRepos(ctx, m, clients, filter)
	if err != nil {
		return nil, nil, err
	}
	var refused []ConvergeResult
	var skipped []ConvergeResult
	var errs []error
	for _, rr := range selected {
		resolved := m.ResolveConfigForEntry(rr.Owner, rr.Repo, rr.Forge, rr.Entry)
		name := rr.Owner + "/" + rr.Repo
		fc, err := clients.ConfigFor(rr.Forge)
		if err != nil {
			errs = append(errs, fmt.Errorf("creating %q client for %s: %w", rr.Forge, name, err))
			continue
		}
		resolved.ForgeConfig = fc.ForUpstreamRepo(rr.Forge, resolved.FullsendRepo)
		p := checkResolvedManifestProtection(ctx, resolved)
		if !p.Satisfied() {
			r := ConvergeResult{Owner: rr.Owner, Repo: rr.Repo, Error: RequireManifestProtection(name, p)}
			if p.OutOfScope() {
				skipped = append(skipped, r)
			} else {
				refused = append(refused, r)
			}
		}
	}
	return refused, skipped, errors.Join(errs...)
}

// ManifestProtection is the result of CheckManifestProtection.
type ManifestProtection struct {
	// Supported is false when the forge has no ruleset check; Reason
	// then says why.
	Supported bool
	Reason    string
	// CodeOwnersDeclared reports whether repos.yaml declares code_owners.
	CodeOwnersDeclared bool
	// Rulesets are the active rulesets the caller cannot bypass that
	// together satisfy the pull request prerequisites; empty when they
	// do not.
	Rulesets []*forge.BranchRuleset
	// Problems lists each missing prerequisite, in words a reviewer can
	// act on. Empty when Supported and every prerequisite holds.
	Problems []string
}

// Satisfied reports whether the manifest protection requirements hold for the current caller.
func (p ManifestProtection) Satisfied() bool {
	return p.Supported && len(p.Problems) == 0
}

// ManifestProtectionVerdict describes the caller's result for install and status output.
func ManifestProtectionVerdict(satisfied bool) string {
	if satisfied {
		return "manifest protection requirements met for the current caller (installer/write requires a separate mint check)"
	}
	return "manifest protection requirements not met for the current caller"
}

// OutOfScope reports whether the manifest protection check does not cover
// the repository: the forge has no ruleset check (ADR 0101 decides
// privileged apply for GitHub only) or repos.yaml declares no code_owners,
// so no code owner review can cover the manifest files. Install skips and
// reports an out-of-scope repository instead of failing the run.
func (p ManifestProtection) OutOfScope() bool {
	return !p.Supported || !p.CodeOwnersDeclared
}

// Summary returns a one-line description of the result.
func (p ManifestProtection) Summary() string {
	switch {
	case !p.Supported:
		return "not checked: " + p.Reason
	case len(p.Problems) == 0:
		labels := make([]string, len(p.Rulesets))
		for i, rs := range p.Rulesets {
			labels[i] = fmt.Sprintf("%q (id %d)", rs.Name, rs.ID)
		}
		if len(labels) == 1 {
			return fmt.Sprintf("ruleset %s requires code owner review on the default branch", labels[0])
		}
		return fmt.Sprintf("rulesets %s together require code owner review on the default branch", strings.Join(labels, " and "))
	default:
		return strings.Join(p.Problems, "; ")
	}
}

// ErrManifestUnprotected is returned when privileged apply is requested
// and the manifest protection prerequisites do not hold.
var ErrManifestUnprotected = errors.New("repos.yaml is not protected for privileged apply")

// RequireManifestProtection returns an error that names each missing
// prerequisite when p is not satisfied.
func RequireManifestProtection(repoFullName string, p ManifestProtection) error {
	if p.Satisfied() {
		return nil
	}
	return fmt.Errorf("%w in %s: %s", ErrManifestUnprotected, repoFullName, p.Summary())
}

// CheckManifestProtection reports whether the active rulesets on the
// default branch that the calling identity cannot bypass together require
// a pull request with a code owner review, at least one approving review,
// dismissal of stale approvals and approval of the most recent push, and
// whether the default branch's effective code owners file already carries
// the managed entries for codeOwners (ADR 0101). GitHub composes every
// active ruleset that targets the branch, most restrictive winning, so the
// prerequisites are evaluated once on the union of those rulesets; a
// ruleset the caller can bypass contributes nothing, because the caller
// could push around its rules. Classic branch protection needs the
// Administration permission, which the installer levels do not have, so
// a repository with only classic protection is reported as unprotected.
//
// A ruleset can only require a code owner's approval for paths that have
// owners, so the prerequisites are not met while the live code owners
// file is missing, holds no fullsend managed entries, or names other
// owners than codeOwners: a planned or unmerged update does not count.
//
// The bypass test uses current_user_can_bypass, which describes the
// identity that runs the check. Under the installer token that is the
// installer App. When an admin runs install, it describes the admin, and
// the mint verifies the installer App's bypass at token issuance.
func CheckManifestProtection(ctx context.Context, cfg ResolvedConfig, defaultBranch string) ManifestProtection {
	p := ManifestProtection{CodeOwnersDeclared: len(cfg.CodeOwners) > 0}
	if cfg.Forge != ForgeGitHub {
		p.Reason = fmt.Sprintf("%s has no rulesets; privileged apply is decided for GitHub only (ADR 0101)", cfg.Forge)
		return p
	}
	p.Supported = true
	if configSourceSet(cfg.Config) && !preset.IsRemote(cfg.Config) {
		p.Problems = append(p.Problems, "privileged apply cannot verify ownership and freshness of a local config_base preset (#10388)")
	}
	if !p.CodeOwnersDeclared {
		p.Problems = append(p.Problems, "repos.yaml declares no code_owners, so install writes no code owners entries")
	}
	if defaultBranch == "" {
		p.Problems = append(p.Problems, "the default branch is unknown, so its rulesets were not read")
		return p
	}
	rulesets, err := cfg.ForgeConfig.Client.ListBranchRulesets(ctx, cfg.Owner, cfg.Repo, defaultBranch)
	if err != nil {
		p.Problems = append(p.Problems, safeAPIError("reading the rulesets of "+defaultBranch, err).Error())
		return p
	}

	var bypassable []string
	var contributing []*forge.BranchRuleset
	var agg forge.PullRequestRule
	for i := range rulesets {
		rs := &rulesets[i]
		if rs.Enforcement != "active" || rs.PullRequest == nil {
			continue
		}
		label := fmt.Sprintf("ruleset %q (id %d)", rs.Name, rs.ID)
		if rs.CurrentUserCanBypass != "never" {
			// A ruleset the caller can bypass contributes nothing: the
			// caller could push around its rules.
			if rs.CurrentUserCanBypass == "" {
				bypassable = append(bypassable, label+" does not say whether the caller can bypass it")
			} else {
				bypassable = append(bypassable, fmt.Sprintf("the caller can bypass %s (current_user_can_bypass: %s)", label, rs.CurrentUserCanBypass))
			}
			continue
		}
		contributing = append(contributing, rs)
		agg.RequiredApprovingReviewCount = max(agg.RequiredApprovingReviewCount, rs.PullRequest.RequiredApprovingReviewCount)
		agg.RequireCodeOwnerReview = agg.RequireCodeOwnerReview || rs.PullRequest.RequireCodeOwnerReview
		agg.DismissStaleReviewsOnPush = agg.DismissStaleReviewsOnPush || rs.PullRequest.DismissStaleReviewsOnPush
		agg.RequireLastPushApproval = agg.RequireLastPushApproval || rs.PullRequest.RequireLastPushApproval
	}
	if len(contributing) > 0 {
		var missing []string
		if !agg.RequireCodeOwnerReview {
			missing = append(missing, "code owner review")
		}
		if !agg.DismissStaleReviewsOnPush {
			missing = append(missing, "dismissal of stale approvals")
		}
		if agg.RequiredApprovingReviewCount < 1 {
			missing = append(missing, "at least one approving review")
		}
		if !agg.RequireLastPushApproval {
			missing = append(missing, "approval of the most recent push")
		}
		if len(missing) == 0 {
			p.Rulesets = contributing
			checkLiveCodeOwnersFile(ctx, cfg, &p)
			return p
		}
		p.Problems = append(p.Problems, fmt.Sprintf("the active rulesets on %s the caller cannot bypass do not together require %s", defaultBranch, strings.Join(missing, " or ")))
		p.Problems = append(p.Problems, bypassable...)
		return p
	}
	switch {
	case len(bypassable) > 0:
		p.Problems = append(p.Problems, bypassable...)
	default:
		p.Problems = append(p.Problems, fmt.Sprintf("no active ruleset on %s requires a pull request with code owner review; an admin must add one (classic branch protection is not checked)", defaultBranch))
	}
	return p
}

// checkLiveCodeOwnersFile appends a problem to p when the default
// branch's effective code owners file does not already carry the managed
// entries for codeOwners. A ruleset that requires code owner review can
// only enforce an approval for paths that have owners, so a missing,
// stale or unmanaged file leaves the privileged apply prerequisites not
// met even when a ruleset qualifies. A planned or unmerged update never
// satisfies the gate; only the file on the default branch does. When the
// managed block is current, the forge must also recognize at least one
// declared owner as eligible to approve a required code owner review:
// a byte-for-byte current block whose owners GitHub cannot act on still
// leaves the approval requirement unenforceable (#10704).
func checkLiveCodeOwnersFile(ctx context.Context, cfg ResolvedConfig, p *ManifestProtection) {
	if len(cfg.CodeOwners) == 0 {
		return
	}
	plan, err := planCodeOwnersFile(ctx, cfg.ForgeConfig.Client, cfg.Owner, cfg.Repo, cfg.Forge, cfg.CodeOwners, cfg.Vendor)
	if err != nil {
		p.Problems = append(p.Problems, safeAPIError("checking the code owners file on the default branch", err).Error())
		return
	}
	switch {
	case plan == nil:
		p.Problems = append(p.Problems, "no code owners file is in use, so no path requires a code owner review; run repos install and merge its code owners change before enabling privileged apply")
		return
	case plan.Created:
		p.Problems = append(p.Problems, "the default branch has no code owners file, so repos.yaml and the managed workflow files have no owners; run repos install and merge its code owners change before enabling privileged apply")
		return
	case plan.Changed && !plan.HadBlock:
		p.Problems = append(p.Problems, "the code owners file on the default branch has no fullsend managed entries, so repos.yaml and the managed workflow files have no owners; run repos install and merge its code owners change before enabling privileged apply")
		return
	case plan.Changed:
		p.Problems = append(p.Problems, "the fullsend managed code owners entries on the default branch are not current with the declared owners; run repos install and merge its code owners change before enabling privileged apply")
		return
	}
	eligible, err := cfg.ForgeConfig.Client.EligibleCodeOwners(ctx, cfg.Owner, cfg.Repo, cfg.CodeOwners)
	if err != nil {
		p.Problems = append(p.Problems, safeAPIError("verifying the declared code owners on the default branch", err).Error())
		return
	}
	if len(eligible) == 0 {
		p.Problems = append(p.Problems, fmt.Sprintf("none of the declared code owners (%s) could be verified for required review. Declare at least one @user with write, maintain or admin access. The check cannot verify email addresses or team owners (#10719)", strings.Join(cfg.CodeOwners, ", ")))
	}
}

// ManifestProtectionStatus is the repos status form of ManifestProtection.
type ManifestProtectionStatus struct {
	Satisfied bool     `json:"satisfied"`
	Summary   string   `json:"summary"`
	Problems  []string `json:"problems,omitempty"`
}

// checkCodeOwners reports, for a repository that declares code_owners,
// drift in the managed code owners block and, on GitHub, the privileged
// apply prerequisites.
func checkCodeOwners(ctx context.Context, cfg ResolvedConfig, status *RepoStatus) {
	if len(cfg.CodeOwners) == 0 {
		return
	}
	plan, err := planCodeOwnersFile(ctx, cfg.ForgeConfig.Client, cfg.Owner, cfg.Repo, cfg.Forge, cfg.CodeOwners, cfg.Vendor)
	if err != nil {
		status.Error = fmt.Sprintf("checking code owners for %s/%s: %v", cfg.Owner, cfg.Repo, err)
		return
	}
	if plan != nil && plan.Changed {
		actual := "managed entries out of date"
		if plan.Created {
			actual = "no code owners file"
		} else if !plan.HadBlock {
			actual = "no managed entries"
		}
		status.Drifts = append(status.Drifts, Drift{
			Field:    codeOwnersComponent,
			Expected: "managed entries in " + plan.Path,
			Actual:   actual,
		})
	}
	if cfg.Forge != ForgeGitHub {
		return
	}
	p := checkResolvedManifestProtection(ctx, cfg)
	status.ManifestProtection = &ManifestProtectionStatus{
		Satisfied: p.Satisfied(),
		Summary:   p.Summary(),
		Problems:  p.Problems,
	}
}
