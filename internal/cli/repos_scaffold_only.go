package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/fullsend-ai/fullsend/internal/layers"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const scaffoldOnlyWarning = "After merge, ask an administrator to run fullsend repos status to check variables, credentials and configuration."

func runScaffoldOnly(ctx context.Context, opts *reposInstallConfig, manifest *repos.Manifest, clients repos.ForgeClientFactory, printer *ui.Printer, report *installJSONReport) error {
	ref, tag := resolveUpstreamRef()
	plans, err := repos.PlanScaffoldUpgrades(ctx, repos.ConvergeConfig{
		Manifest: manifest, RepoFilter: opts.repoFilter, Force: opts.force, UpstreamRef: ref, UpstreamTag: tag,
	}, clients)
	if err != nil {
		return err
	}
	if opts.scaffoldFork != "" && len(plans) != 1 {
		return fmt.Errorf("--scaffold-fork requires exactly one selected repository")
	}
	var fork layers.ScaffoldFork
	if opts.scaffoldFork != "" {
		fc, err := clients.ConfigFor(repos.ForgeGitHub)
		if err != nil {
			return err
		}
		target := plans[0].Result
		fork, err = layers.CheckScaffoldFork(ctx, fc.Client, target.Owner, target.Repo, opts.scaffoldFork)
		if err != nil {
			return err
		}
	}
	trailers, err := resolveRepoSignOffTrailers(ctx, clients, printer, manifest, opts.repoFilter, nil, opts.dryRun)
	if err != nil {
		return err
	}
	trailer := trailers[repos.ForgeGitHub]
	for _, plan := range plans {
		if plan.Signoff && len(plan.Files) > 0 && trailer == "" {
			return fmt.Errorf("signoff requires a GitHub user identity")
		}
	}
	var results []repos.ConvergeResult
	var failures []error
	for _, plan := range plans {
		result := plan.Result
		name := result.Owner + "/" + result.Repo
		if len(plan.Files) == 0 {
			printer.StepDone(name + ": workflows already current")
		} else {
			for _, action := range result.Actions {
				printer.StepInfo(fmt.Sprintf("%s: %s %s", name, action.Action, action.Component))
			}
			printer.StepWarn(scaffoldOnlyWarning)
			if !opts.dryRun {
				url, err := deliverScaffoldUpgrade(ctx, clients, printer, plan, fork, trailer)
				if err != nil {
					result.Error = fmt.Errorf("%s: %w", name, err)
					failures = append(failures, result.Error)
				} else if report != nil {
					report.notePullRequest(result.Owner, result.Repo, url)
				}
			}
		}
		results = append(results, result)
	}
	if report != nil {
		report.addInstallResults(manifest, results, nil, nil)
	}
	return errors.Join(failures...)
}

func deliverScaffoldUpgrade(ctx context.Context, clients repos.ForgeClientFactory, printer *ui.Printer,
	plan repos.ScaffoldUpgrade, fork layers.ScaffoldFork, trailer string) (string, error) {
	owner, repo := plan.Result.Owner, plan.Result.Repo
	fc, err := clients.ConfigFor(repos.ForgeGitHub)
	if err != nil {
		return "", err
	}
	target, err := fc.Client.GetRepo(ctx, owner, repo)
	if err != nil {
		return "", fmt.Errorf("reading default branch: %w", err)
	}
	installed := true
	meta := repos.BuildScaffoldPRMetadata(ctx, fc.Client, owner, repo, "", repos.ScaffoldMetadataOpts{
		GuardInstalled: &installed, DeliveredFiles: plan.Files,
		Changes: &repos.ScaffoldChanges{Files: plan.Files, Actions: plan.Result.Actions},
	})
	meta.PRBody += "\n\n" + scaffoldOnlyWarning
	if plan.Signoff {
		meta.CommitMsg += "\n\n" + trailer
	}
	return layers.CommitScaffoldFromFork(ctx, fc.Client, printer, owner, repo, target.DefaultBranch, fork, meta, plan.Files)
}
