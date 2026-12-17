package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/repos"
)

// reposInstallJSONSchemaVersion is the schema_version of the document
// `repos install --json` writes. It must match the const in
// docs/cli/repos-install.schema.json; bump both together for any
// incompatible change.
const reposInstallJSONSchemaVersion = 1

// Repository outcomes in the install JSON report.
const (
	installOutcomeInstalled      = "installed"
	installOutcomeUpdated        = "updated"
	installOutcomeAlreadyCurrent = "already-current"
	installOutcomeSkipped        = "skipped"
	installOutcomeFailed         = "failed"
)

// installJSONReport is the stdout document of `repos install --json`. It is
// a dedicated output type so that internal result fields never become part
// of the published contract (docs/cli/repos-install.schema.json).
type installJSONReport struct {
	SchemaVersion int                `json:"schema_version"`
	DryRun        bool               `json:"dry_run"`
	Success       bool               `json:"success"`
	Error         string             `json:"error,omitempty"`
	Summary       installJSONSummary `json:"summary"`
	Repos         []installJSONRepo  `json:"repos"`

	// scrub removes known credential values from free-form strings.
	// Forge, outcome and action are constrained to published constants.
	scrub func(string) string

	// manifest, pendingFailed and pendingSkipped hold what the run knows
	// before convergence ends: the manifest once loaded, repositories whose
	// trigger-account containment failed, and repositories left out by a
	// preflight. A run that returns before convergence still reports them
	// (see flushPending). Call setManifest before recording any outcome,
	// since flushPending needs it to resolve the forge on early returns.
	manifest       *repos.Manifest
	pendingFailed  []repos.ConvergeResult
	pendingSkipped []repos.ConvergeResult
	installAdded   bool
}

type installJSONSummary struct {
	Installed      int `json:"installed"`
	Updated        int `json:"updated"`
	AlreadyCurrent int `json:"already_current"`
	Skipped        int `json:"skipped"`
	Failed         int `json:"failed"`
}

type installJSONRepo struct {
	Forge string `json:"forge,omitempty"`
	// Instance is the Forgejo instance alias. It tells apart repositories
	// with the same owner and name on different instances. Empty for
	// GitHub and GitLab.
	Instance string              `json:"instance,omitempty"`
	Owner    string              `json:"owner"`
	Name     string              `json:"name"`
	Outcome  string              `json:"outcome"`
	Error    string              `json:"error,omitempty"`
	Actions  []installJSONAction `json:"actions,omitempty"`
}

type installJSONAction struct {
	Component string  `json:"component"`
	Action    string  `json:"action"`
	Detail    string  `json:"detail,omitempty"`
	Current   *string `json:"current,omitempty"`
	New       *string `json:"new,omitempty"`
}

// newInstallJSONReport returns an empty report whose strings are scrubbed
// of GITLAB_TOKEN and the given credential values (the command-line
// secrets). Other text is kept as the run reported it: the shared pattern
// redactor would also mask non-secret values such as key IDs.
func newInstallJSONReport(dryRun bool, secrets ...string) *installJSONReport {
	known := append([]string{os.Getenv("GITLAB_TOKEN")}, secrets...)
	return &installJSONReport{
		SchemaVersion: reposInstallJSONSchemaVersion,
		DryRun:        dryRun,
		Repos:         []installJSONRepo{},
		scrub:         newKnownValueScrubber(known),
	}
}

// progressWriter is where repos install writes progress lines: stdout for
// text output, stderr with --json so stdout holds only the JSON document.
func (rep *installJSONReport) progressWriter() io.Writer {
	if rep != nil {
		return os.Stderr
	}
	return os.Stdout
}

// runReposInstallJSON runs repos install and writes one JSON document to
// stdout, also when the run fails. Preserve both errors if writing fails too.
func runReposInstallJSON(ctx context.Context, opts *reposInstallConfig, stdout io.Writer, secrets ...string) error {
	report := newInstallJSONReport(opts.dryRun, secrets...)
	runErr := runReposInstallWithReport(ctx, opts, report)
	if err := report.write(stdout, runErr); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

// setManifest records the loaded manifest, which resolves each repository's
// forge when pending outcomes are flushed.
func (rep *installJSONReport) setManifest(m *repos.Manifest) { rep.manifest = m }

// noteFailed records a repository that failed before convergence, such as
// trigger-account containment, so it is reported on every return path.
func (rep *installJSONReport) noteFailed(r repos.ConvergeResult) {
	rep.pendingFailed = append(rep.pendingFailed, r)
}

// noteSkipped records a repository install left out before convergence
// (adoption required, refused trace keys), so it is reported on every
// return path.
func (rep *installJSONReport) noteSkipped(r repos.ConvergeResult) {
	rep.pendingSkipped = append(rep.pendingSkipped, r)
}

// flushPending adds the pending failures and skips when the run returned
// before convergence results were added. It is a no-op before the manifest
// is loaded and after addInstallResults ran.
func (rep *installJSONReport) flushPending() {
	if rep.installAdded || rep.manifest == nil {
		return
	}
	rep.addInstallResults(rep.manifest, nil, nil, nil)
}

// validInstallAction also guards values copied from other result types
// at runtime, which a source scan of ComponentAction literals cannot see.
func validInstallAction(action string) bool {
	switch action {
	case "none", "add", "update", "upgrade", "delete", "remove", "orphan", "pending", "error", "adoption-required", "safety-rejected":
		return true
	}
	return false
}

// write finishes the report with the run's error and writes it to w.
func (rep *installJSONReport) write(w io.Writer, runErr error) error {
	rep.flushPending()
	rep.scrubStrings()
	// Fail closed without emitting an unknown (possibly sensitive) value
	// or losing the rest of the report.
	var contractErr error
	for i := range rep.Repos {
		r := &rep.Repos[i]
		for j, a := range r.Actions {
			if validInstallAction(a.Action) {
				continue
			}
			contractErr = errors.New("install action outside the published JSON schema")
			r.Actions[j] = installJSONAction{Component: a.Component, Action: "error", Detail: contractErr.Error()}
			r.Outcome = installOutcomeFailed
			if r.Error == "" {
				r.Error = contractErr.Error()
			}
		}
	}
	runErr = errors.Join(runErr, contractErr)
	rep.Success = runErr == nil
	if runErr != nil {
		rep.Error = rep.scrub(runErr.Error())
	}
	sort.SliceStable(rep.Repos, func(i, j int) bool {
		a, b := rep.Repos[i], rep.Repos[j]
		if a.Owner != b.Owner {
			return a.Owner < b.Owner
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Forge != b.Forge {
			return a.Forge < b.Forge
		}
		return a.Instance < b.Instance
	})
	rep.Summary = installJSONSummary{}
	for _, r := range rep.Repos {
		switch r.Outcome {
		case installOutcomeInstalled:
			rep.Summary.Installed++
		case installOutcomeUpdated:
			rep.Summary.Updated++
		case installOutcomeAlreadyCurrent:
			rep.Summary.AlreadyCurrent++
		case installOutcomeSkipped:
			rep.Summary.Skipped++
		default:
			rep.Summary.Failed++
		}
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding install report: %w", err)
	}
	_, err = fmt.Fprintln(w, string(b))
	return errors.Join(contractErr, err)
}

// scrubStrings scrubs the identifier strings of every entry (repository
// owner, name, instance and component). Action values must be schema
// constants. An unknown value is rejected before encoding.
func (rep *installJSONReport) scrubStrings() {
	for i := range rep.Repos {
		r := &rep.Repos[i]
		r.Instance = rep.scrub(r.Instance)
		r.Owner = rep.scrub(r.Owner)
		r.Name = rep.scrub(r.Name)
		for j := range r.Actions {
			a := &r.Actions[j]
			a.Component = rep.scrub(a.Component)
		}
	}
}

// errorText returns the scrubbed text of err, or "" for nil.
func (rep *installJSONReport) errorText(err error) string {
	if err == nil {
		return ""
	}
	return rep.scrub(err.Error())
}

// addForgejo records the outcome of each Forgejo repository. The Forgejo
// lifecycle reports no per-component actions, so its entries have none.
func (rep *installJSONReport) addForgejo(results []repos.ForgejoRepoResult) {
	for _, r := range results {
		owner, name, _ := strings.Cut(r.Repo, "/")
		entry := installJSONRepo{Forge: repos.ForgeForgejo, Instance: r.Alias, Owner: owner, Name: name}
		switch {
		case r.Err != nil || r.State == repos.ForgejoStateError:
			entry.Outcome = installOutcomeFailed
			entry.Error = rep.errorText(r.Err)
			if entry.Error == "" {
				entry.Error = rep.scrub(r.Detail)
			}
		case r.State == repos.ForgejoStateInstalled:
			entry.Outcome = installOutcomeInstalled
		case r.State == repos.ForgejoStateUpToDate:
			entry.Outcome = installOutcomeAlreadyCurrent
		default:
			entry.Outcome = installOutcomeUpdated
		}
		rep.Repos = append(rep.Repos, entry)
	}
}

// addInstallResults records the GitHub and GitLab repositories of a run.
// results are the convergence results; failures are the result groups of
// every stage that failed a repository (convergence, post-install,
// poll-state, role stages, trigger-account containment), whose errors win
// over the convergence outcome; skipped are repositories install left out
// before convergence (adoption required, refused trace keys).
func (rep *installJSONReport) addInstallResults(manifest *repos.Manifest, results []repos.ConvergeResult, failures [][]repos.ConvergeResult, skipped []repos.ConvergeResult) {
	rep.installAdded = true
	failures = append(failures[:len(failures):len(failures)], rep.pendingFailed)
	skipped = append(skipped[:len(skipped):len(skipped)], rep.pendingSkipped...)
	forgeOf := func(owner, name string) string {
		if rc, ok := manifest.ResolveConfigWithGlobs(owner, name); ok {
			return rc.Forge
		}
		return ""
	}
	failed := make(map[string]error)
	var order []repos.ConvergeResult
	seen := make(map[string]bool)
	for _, r := range results {
		key := r.Owner + "/" + r.Repo
		seen[key] = true
		order = append(order, r)
	}
	for _, group := range failures {
		for _, r := range group {
			key := r.Owner + "/" + r.Repo
			if _, ok := failed[key]; !ok && r.Error != nil {
				failed[key] = r.Error
			}
			if !seen[key] {
				// Excluded from convergence (trigger-account containment).
				seen[key] = true
				order = append(order, r)
			}
		}
	}
	for _, r := range order {
		key := r.Owner + "/" + r.Repo
		entry := installJSONRepo{Forge: forgeOf(r.Owner, r.Repo), Owner: r.Owner, Name: r.Repo, Actions: rep.actions(r.Actions)}
		switch err, isFailed := failed[key]; {
		case isFailed:
			entry.Outcome = installOutcomeFailed
			entry.Error = rep.errorText(err)
		case r.Error != nil:
			entry.Outcome = installOutcomeFailed
			entry.Error = rep.errorText(r.Error)
		case r.Installed:
			entry.Outcome = installOutcomeInstalled
		case r.Converged:
			entry.Outcome = installOutcomeUpdated
		default:
			entry.Outcome = installOutcomeAlreadyCurrent
		}
		rep.Repos = append(rep.Repos, entry)
	}
	// A skipped entry never adds a second object for a repository already
	// reported above: failed wins over skipped. Today the two sets do not
	// overlap: trigger-account containment (the failures) is GitLab only,
	// and trace-key refusal (a skip) never applies to GitLab repositories.
	// The guard keeps one entry per repository if that changes. Skips
	// repeated within the list collapse by the same check.
	for _, r := range skipped {
		key := r.Owner + "/" + r.Repo
		if seen[key] {
			continue
		}
		seen[key] = true
		rep.Repos = append(rep.Repos, installJSONRepo{
			Forge:   forgeOf(r.Owner, r.Repo),
			Owner:   r.Owner,
			Name:    r.Repo,
			Outcome: installOutcomeSkipped,
			Error:   rep.errorText(r.Error),
		})
	}
}

func (rep *installJSONReport) actions(in []repos.ComponentAction) []installJSONAction {
	if len(in) == 0 {
		return nil
	}
	out := make([]installJSONAction, 0, len(in))
	for _, a := range in {
		out = append(out, installJSONAction{
			Component: a.Component,
			Action:    a.Action,
			Detail:    rep.scrub(a.Detail),
			Current:   rep.scrubPtr(a.Current),
			New:       rep.scrubPtr(a.New),
		})
	}
	return out
}

func (rep *installJSONReport) scrubPtr(v *string) *string {
	if v == nil {
		return nil
	}
	s := rep.scrub(*v)
	return &s
}
