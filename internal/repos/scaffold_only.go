package repos

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// ScaffoldUpgrade contains only the workflow changes for one existing installation.
type ScaffoldUpgrade struct {
	Result  ConvergeResult
	Files   []forge.TreeFile
	Signoff bool
}

// PlanScaffoldUpgrades checks the entire selection before the caller creates
// a fork or branch. A contributor can read contents and Actions variables
// without having the administrator's access to secret metadata.
func PlanScaffoldUpgrades(ctx context.Context, cfg ConvergeConfig, clients ForgeClientFactory) ([]ScaffoldUpgrade, error) {
	selected, err := cfg.Manifest.ExpandGlobsFor(ctx, clients, cfg.RepoFilter)
	if err != nil {
		return nil, err
	}
	if len(cfg.RepoFilter) != 0 {
		selected, err = selectDeclaredRepos(cfg.Manifest, selected, cfg.RepoFilter)
		if err != nil {
			return nil, err
		}
	}
	var plans []ScaffoldUpgrade
	for _, rr := range selected {
		rc := cfg.Manifest.ResolveConfigForEntry(rr.Owner, rr.Repo, rr.Forge, rr.Entry)
		if rc.Forge != ForgeGitHub || rc.Vendor {
			return nil, fmt.Errorf("%s/%s: --scaffold-only requires a non-vendored GitHub installation", rr.Owner, rr.Repo)
		}
		fc, err := clients.ConfigFor(rr.Forge)
		if err != nil {
			return nil, err
		}
		rc.ForgeConfig = fc.ForUpstreamRepo(rr.Forge, rc.FullsendRepo)
		plan, err := planScaffoldUpgrade(ctx, rc, cfg)
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %w", rr.Owner, rr.Repo, err)
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func planScaffoldUpgrade(ctx context.Context, rc ResolvedConfig, cfg ConvergeConfig) (ScaffoldUpgrade, error) {
	plan := ScaffoldUpgrade{Signoff: rc.Signoff, Result: ConvergeResult{Owner: rc.Owner, Repo: rc.Repo}}
	fc := rc.ForgeConfig
	client := fc.Client
	shim, path, err := readWorkflowContent(ctx, client, rc.Owner, rc.Repo, fc)
	if err != nil {
		return plan, fmt.Errorf("checking installed workflow: %w", err)
	}
	current := extractWorkflowRef(shim, fc)
	if current == "" {
		return plan, fmt.Errorf("--scaffold-only requires an existing fullsend workflow on the default branch")
	}
	if rc.FullsendRef == "" {
		rc.FullsendRef = firstNonEmpty(cfg.UpstreamTag, cfg.UpstreamRef)
	}
	target := rc.FullsendRef
	if !isSemver(target) && !isSHARef(target) {
		return plan, fmt.Errorf("set fullsend_ref to a release tag or commit SHA for --scaffold-only")
	}
	resolver := NewRefResolver(client).ForRepo(rc.FullsendRepo)
	if !cfg.Force {
		if err := checkUpgradeDirection(ctx, resolver, current, target); err != nil {
			return plan, err
		}
	}
	// Use the same renderer and pinned templates as status. A tag-only
	// replacement would leave the previous release's event triggers in place.
	expected, err := ExpectedScaffoldContent(ctx, rc, DriftConfig{UpstreamRef: cfg.UpstreamRef, UpstreamTag: cfg.UpstreamTag}, resolver)
	if err != nil {
		return plan, err
	}
	if err := checkScaffoldVariables(ctx, rc); err != nil {
		return plan, err
	}
	for _, file := range expected {
		if !strings.HasPrefix(file.Path, ".github/workflows/") {
			continue
		}
		installed := shim
		if slices.Contains(fc.WorkflowPaths, file.Path) {
			file.Path = path // keep an existing .yml extension
		} else {
			installed, err = client.GetFileContent(ctx, rc.Owner, rc.Repo, file.Path)
			if err != nil && !forge.IsNotFound(err) {
				return plan, fmt.Errorf("reading %s: %w", file.Path, err)
			}
		}
		if bytes.Equal(installed, file.Content) {
			continue
		}
		action := "update"
		if installed == nil {
			action = "add"
		}
		plan.Files = append(plan.Files, file)
		plan.Result.Actions = append(plan.Result.Actions, ComponentAction{Component: file.Path, Action: action, Detail: "scaffold at " + target})
	}
	plan.Result.Converged = len(plan.Files) != 0
	plan.Result.AlreadyCurrent = !plan.Result.Converged
	return plan, nil
}

func checkUpgradeDirection(ctx context.Context, resolver *RefResolver, current, target string) error {
	downgrade := isSemver(current) && isSemver(target) && compareSemver(current, target) > 0
	if isSHARef(current) || isSHARef(target) {
		from, to := resolver.Resolve(ctx, current), resolver.Resolve(ctx, target)
		if !isSHARef(from) || !isSHARef(to) {
			return fmt.Errorf("cannot resolve %q and %q to check upgrade direction", current, target)
		}
		if from != to {
			var err error
			downgrade, err = resolver.IsAncestor(ctx, to, from)
			if err != nil {
				return err
			}
		}
	}
	if downgrade {
		return fmt.Errorf("%s to %s is a downgrade (use --force to allow)", current, target)
	}
	return nil
}

func checkScaffoldVariables(ctx context.Context, rc ResolvedConfig) error {
	for _, name := range requiredVarsForForge(rc.Forge) {
		value, exists, err := rc.ForgeConfig.Client.GetRepoVariable(ctx, rc.Owner, rc.Repo, name)
		if forge.IsForbidden(err) {
			return fmt.Errorf("cannot read %s: check the token's Variables read permission on %s/%s: %w", name, rc.Owner, rc.Repo, err)
		}
		if err != nil {
			return fmt.Errorf("checking required variable %s: %w", name, err)
		}
		if exists && strings.TrimSpace(value) != "" {
			continue
		}
		// Older installs predate FULLSEND_APP_SET. Dispatch falls back to
		// the built-in app set, which cannot satisfy a custom one.
		if name == forge.VarAppSet && rc.AppSet == appsetup.DefaultAppSet {
			continue
		}
		if !exists {
			// GitHub may hide a variable from a token that cannot read it.
			return fmt.Errorf("required variable %s is missing or inaccessible; check Variables read permission or ask an administrator to run fullsend repos install", name)
		}
		return fmt.Errorf("required variable %s is empty; ask an administrator to run fullsend repos install", name)
	}
	return nil
}
