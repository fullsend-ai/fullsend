package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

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

	// Include credentials resolved lazily by the forge clients. Build the
	// scrubber once, after installation has finished and before encoding.
	knownSecrets []string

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

	// pullRequestURLs and manifestEdits are keyed "owner/repo". Convergence
	// commits repositories concurrently, so mu guards pullRequestURLs.
	mu              sync.Mutex
	pullRequestURLs map[string]string
	manifestEdits   map[string][]installJSONManifestEdit
	// manifestEditRepos holds the owner and name of each manifestEdits key,
	// so a name that contains "/" (a GitLab subgroup) is never re-split.
	manifestEditRepos map[string][2]string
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
	// PullRequestURL is the pull or merge request carrying the run's
	// scaffold commit. GitHub and GitLab only.
	PullRequestURL string `json:"pull_request_url,omitempty"`
	// ManifestEdits are the repos.yaml edits of the repository's entry.
	ManifestEdits []installJSONManifestEdit `json:"manifest_edits,omitempty"`
}

type installJSONManifestEdit struct {
	Path  string `json:"path"`
	Value any    `json:"value"`
}

type installJSONAction struct {
	Component string  `json:"component"`
	Action    string  `json:"action"`
	Detail    string  `json:"detail,omitempty"`
	Current   *string `json:"current,omitempty"`
	New       *string `json:"new,omitempty"`
}

// newInstallJSONReport returns an empty report whose strings are scrubbed
// of known flag and environment credentials. The shared pattern
// redactor would also mask non-secret values such as key IDs.
func newInstallJSONReport(dryRun bool, secrets ...string) *installJSONReport {
	known := append(githubEnvTokensForRedaction(),
		os.Getenv("GITLAB_TOKEN"), os.Getenv("FORGEJO_TOKEN"), os.Getenv("OPENAI_API_KEY"),
		os.Getenv("JIRA_TOKEN"), os.Getenv("FULLSEND_JIRA_TOKEN"),
		os.Getenv("JIRA_CLIENT_SECRET"), os.Getenv("FULLSEND_JIRA_CLIENT_SECRET"),
	)
	return &installJSONReport{
		SchemaVersion: reposInstallJSONSchemaVersion,
		DryRun:        dryRun,
		Repos:         []installJSONRepo{},
		knownSecrets:  append(known, secrets...),
	}
}

// noteCredential runs only when a selected forge creates a client. Text
// mode passes a nil report and has no credentials to collect.
func (rep *installJSONReport) noteCredential(token string) {
	if rep != nil {
		rep.knownSecrets = append(rep.knownSecrets, token)
	}
}

// runReposInstallJSON runs repos install and writes one JSON document to
// stdout, also when the run fails. Preserve both errors if writing fails too.
func runReposInstallJSON(ctx context.Context, opts *reposInstallConfig, stdout, progress io.Writer, secrets ...string) error {
	report := newInstallJSONReport(opts.dryRun, secrets...)
	runErr := runReposInstallWithReport(ctx, opts, report, progress)
	if err := report.write(stdout, runErr); err != nil {
		return errors.Join(runErr, err)
	}
	return runErr
}

// notePullRequest records the pull or merge request carrying the scaffold
// commit of owner/repo. Text mode passes a nil report.
func (rep *installJSONReport) notePullRequest(owner, repo, url string) {
	if rep == nil || url == "" {
		return
	}
	rep.mu.Lock()
	defer rep.mu.Unlock()
	if rep.pullRequestURLs == nil {
		rep.pullRequestURLs = make(map[string]string)
	}
	rep.pullRequestURLs[owner+"/"+repo] = url
}

// setManifestEdits records the repos.yaml edits of the run. Call it only
// once the manifest holds them, or with --dry-run would hold them, so a run
// that stops before the manifest write reports none.
func (rep *installJSONReport) setManifestEdits(edits []repos.ManifestEdit) {
	if rep == nil {
		return
	}
	rep.manifestEdits = make(map[string][]installJSONManifestEdit)
	rep.manifestEditRepos = make(map[string][2]string)
	for _, e := range edits {
		key := e.Owner + "/" + e.Repo
		rep.manifestEditRepos[key] = [2]string{e.Owner, e.Repo}
		rep.manifestEdits[key] = append(rep.manifestEdits[key], installJSONManifestEdit{Path: e.Path, Value: e.Value})
	}
}

// addDeliveryData sets the pull request URL and manifest edits of entry.
func (rep *installJSONReport) addDeliveryData(entry *installJSONRepo) {
	key := entry.Owner + "/" + entry.Name
	rep.mu.Lock()
	entry.PullRequestURL = rep.pullRequestURLs[key]
	rep.mu.Unlock()
	entry.ManifestEdits = rep.manifestEdits[key]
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
// before convergence results were added. A repository with recorded
// repos.yaml edits that no outcome covers is reported as failed with
// runErr, so a command-level error after the manifest write does not lose
// the edits the run made. It is a no-op before the manifest is loaded and
// after addInstallResults ran.
func (rep *installJSONReport) flushPending(runErr error) {
	if rep.installAdded || rep.manifest == nil {
		return
	}
	rep.addInstallResults(rep.manifest, nil, nil, nil)
	reported := make(map[string]bool, len(rep.Repos))
	for _, r := range rep.Repos {
		// Repos.yaml edits belong to GitHub and GitLab repositories. A
		// Forgejo entry with the same owner and name is a distinct
		// repository and must not hide them.
		if r.Forge == repos.ForgeForgejo {
			continue
		}
		reported[r.Owner+"/"+r.Name] = true
	}
	keys := make([]string, 0, len(rep.manifestEdits))
	for key := range rep.manifestEdits {
		if !reported[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		owner, name := rep.manifestEditRepos[key][0], rep.manifestEditRepos[key][1]
		forgeName := ""
		if rc, ok := rep.manifest.ResolveConfigWithGlobs(owner, name); ok {
			forgeName = rc.Forge
		}
		errText := installErrorText(runErr)
		if errText == "" {
			errText = "install stopped before convergence"
		}
		entry := installJSONRepo{Forge: forgeName, Owner: owner, Name: name, Outcome: installOutcomeFailed, Error: errText}
		rep.addDeliveryData(&entry)
		rep.Repos = append(rep.Repos, entry)
	}
}

var installJSONActions = []string{
	"none", "add", "update", "upgrade", "delete", "remove", "orphan", "pending", "error", "adoption-required", "safety-rejected",
}

// validInstallAction also guards values copied from other result types
// at runtime, which a source scan of ComponentAction literals cannot see.
func validInstallAction(action string) bool {
	return slices.Contains(installJSONActions, action)
}

// write finishes the report with the run's error and writes it to w.
func (rep *installJSONReport) write(w io.Writer, runErr error) error {
	rep.flushPending(runErr)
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
		rep.Error = runErr.Error()
	}
	rep.scrubStrings()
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

// scrubStrings masks all free-form fields at the encoding boundary, regardless
// of which producer populated them. Forge, outcome and action are constants.
func (rep *installJSONReport) scrubStrings() {
	scrub := newKnownValueScrubber(rep.knownSecrets)
	scrubPtr := func(v *string) *string {
		if v == nil {
			return nil
		}
		s := scrub(*v)
		return &s
	}
	rep.Error = scrub(rep.Error)
	for i := range rep.Repos {
		r := &rep.Repos[i]
		r.Instance = scrub(r.Instance)
		r.Owner = scrub(r.Owner)
		r.Name = scrub(r.Name)
		r.Error = scrub(r.Error)
		r.PullRequestURL = scrub(r.PullRequestURL)
		for j := range r.ManifestEdits {
			e := &r.ManifestEdits[j]
			e.Path = scrub(e.Path)
			e.Value = scrubValue(scrub, e.Value)
		}
		for j := range r.Actions {
			a := &r.Actions[j]
			a.Component = scrub(a.Component)
			a.Detail = scrub(a.Detail)
			a.Current = scrubPtr(a.Current)
			a.New = scrubPtr(a.New)
		}
	}
}

// scrubValue returns v with scrub applied to every string in it, including
// map keys. v holds what YAML decodes to: maps, lists and scalars.
func scrubValue(scrub func(string) string, v any) any {
	switch t := v.(type) {
	case string:
		return scrub(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = scrubValue(scrub, e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[scrub(k)] = scrubValue(scrub, e)
		}
		return out
	default:
		return v
	}
}

// installErrorText returns the text of err, or "" for nil.
func installErrorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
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
			entry.Error = installErrorText(r.Err)
			if entry.Error == "" {
				entry.Error = r.Detail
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

// noteSkippedForgejo records a Forgejo repository skipped out of scope for
// manifest protection, before its installer runs, so --json reports it with
// the refusal reason instead of omitting it.
func (rep *installJSONReport) noteSkippedForgejo(target repos.ForgejoTarget, reason error) {
	rep.Repos = append(rep.Repos, installJSONRepo{
		Forge:    repos.ForgeForgejo,
		Instance: target.Alias,
		Owner:    target.Owner,
		Name:     target.Repo,
		Outcome:  installOutcomeSkipped,
		Error:    installErrorText(reason),
	})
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
		rep.addDeliveryData(&entry)
		switch err, isFailed := failed[key]; {
		case isFailed:
			entry.Outcome = installOutcomeFailed
			entry.Error = installErrorText(err)
		case r.Error != nil:
			entry.Outcome = installOutcomeFailed
			entry.Error = installErrorText(r.Error)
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
		entry := installJSONRepo{
			Forge:   forgeOf(r.Owner, r.Repo),
			Owner:   r.Owner,
			Name:    r.Repo,
			Outcome: installOutcomeSkipped,
			Error:   installErrorText(r.Error),
		}
		rep.addDeliveryData(&entry)
		rep.Repos = append(rep.Repos, entry)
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
			Detail:    a.Detail,
			Current:   a.Current,
			New:       a.New,
		})
	}
	return out
}
