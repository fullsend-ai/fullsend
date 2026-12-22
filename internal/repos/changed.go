package repos

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
)

// ChangedRepoSelectors returns the repositories `repos install
// --changed-from` selects (#10532): each repository declared in after,
// optionally narrowed by filter, whose effective install inputs differ from
// those before resolves for it, or that before does not declare. A
// repository only before declares is not selected (that is repos
// uninstall). Both manifests must already be validated.
//
// The result holds concrete selectors install accepts: owner/repo for a
// github or gitlab repository and forgejo:<alias>/<owner>/<repo> for a
// Forgejo repository, sorted. It is empty when nothing changed.
//
// Each repository is resolved in both manifests the way install resolves it
// (an explicit entry first, then the first matching glob entry, layered
// over the forge section and defaults), so a change to defaults,
// fullsend_ref, config_base or a glob entry selects only the repositories
// whose resolved value changes.
//
// Explicit entries and globs whose resolution is unchanged are compared
// without any forge call. Only when an organization's glob-covered
// repositories may resolve differently (a glob of that organization added,
// edited or reordered, or an explicit entry a glob now covers) is that
// organization listed, with the same listing install uses, and only when
// filter can select a repository in that forge section. A listing error is
// returned: membership is never guessed. It is a *ChangedListingError and
// the selectors returned with it are the repositories that did resolve, so
// the caller can still run work that must not wait on the failed listing;
// every other error returns no selectors.
func ChangedRepoSelectors(ctx context.Context, before, after *Manifest, clients ForgeClientFactory, filter []string) ([]string, error) {
	sel, err := after.SplitForgejoSelectors(filter)
	if err != nil {
		return nil, err
	}
	selected := make(map[string]string)
	var listErr *ChangedListingError

	for _, t := range sel.Targets {
		if !forgejoInputsEqual(before, after, t) {
			selected[strings.ToLower(t.Selector())] = t.Selector()
		}
	}

	if len(filter) == 0 || len(sel.Rest) > 0 {
		names, err := changedForgeRepos(ctx, before, after, clients, sel.Rest)
		if err != nil && !errors.As(err, &listErr) {
			return nil, err
		}
		for _, n := range names {
			selected[strings.ToLower(n)] = n
		}
	}

	out := make([]string, 0, len(selected))
	for _, s := range selected {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	if listErr != nil {
		return out, listErr
	}
	return out, nil
}

// ChangedListingError reports that the repositories covered by a glob entry
// could not be listed while selecting the changed repositories. The
// selectors returned beside it exclude the repositories that listing would
// have found.
type ChangedListingError struct{ Err error }

func (e *ChangedListingError) Error() string { return e.Err.Error() }
func (e *ChangedListingError) Unwrap() error { return e.Err }

// changedForgeRepos returns the owner/repo names of the github and gitlab
// repositories in after, selected by filter (empty selects all), whose
// install inputs differ from before. When a glob listing fails it still
// returns the repositories it resolved, with a *ChangedListingError.
func changedForgeRepos(ctx context.Context, before, after *Manifest, clients ForgeClientFactory, filter []string) ([]string, error) {
	candidates := make(map[string]ResolvedRepo)
	add := func(rr ResolvedRepo) {
		candidates[strings.ToLower(rr.Owner+"/"+rr.Repo)] = rr
	}
	selects := func(name string) (bool, error) {
		if len(filter) == 0 {
			return true, nil
		}
		for _, pattern := range filter {
			ok, err := matchesPattern(pattern, name)
			if err != nil {
				return false, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}

	// Explicit entries and unambiguous concrete selectors need no listing.
	// For competing globs, use the same canonical names and first-match
	// order as install, and only list organizations whose inputs changed.
	var listErrs []error
	explicitAfter := explicitEntryNames(after)
	hasGlobSelector := len(filter) == 0
	concreteByOrg := make(map[string][]string)
	for _, name := range filter {
		if isGlob(name) {
			hasGlobSelector = true
			continue
		}
		owner, repo, _ := strings.Cut(name, "/")
		rr, ok := lookupManifestEntry(after, owner, repo)
		if ok && !explicitAfter[strings.ToLower(name)] && competingSelectorGlobs(before, after, name) {
			key := rr.Forge + "/" + strings.ToLower(owner)
			concreteByOrg[key] = append(concreteByOrg[key], name)
			continue
		}
		if !ok {
			// Install accepts a selector's spelling case-insensitively and
			// takes the canonical name from the forge listing, while glob
			// entries match that name case-sensitively. When only the
			// selector's casing keeps a covering glob from matching, resolve
			// the canonical repository through the same listing.
			var err error
			rr, ok, err = canonicalSelectorRepo(ctx, clients, after, owner, repo)
			if err != nil {
				listErrs = append(listErrs, err)
				continue
			}
			if !ok {
				return nil, fmt.Errorf("%s is not declared in the manifest", name)
			}
		}
		add(rr)
	}

	if hasGlobSelector || len(concreteByOrg) > 0 {
		for _, p := range []struct {
			name string
			cfg  *PlatformConfig
		}{{ForgeGitHub, after.GitHub}, {ForgeGitLab, after.GitLab}} {
			if p.cfg == nil || len(p.cfg.Repos) == 0 {
				continue
			}
			if len(filter) > 0 {
				matched, err := platformEntriesMatchFilter(p.cfg, filter)
				if err != nil {
					return nil, err
				}
				if !matched {
					continue
				}
			}
			for _, e := range p.cfg.Repos {
				if isGlob(e.Name) {
					continue
				}
				ok, err := selects(e.Name)
				if err != nil {
					return nil, err
				}
				if ok {
					owner, repo, _ := strings.Cut(e.Name, "/")
					add(ResolvedRepo{Owner: owner, Repo: repo, Forge: p.name, Entry: e})
				}
			}

			orgs, err := globOrgsToList(before, after, p.name, explicitAfter)
			if err != nil {
				return nil, err
			}
			if len(orgs) == 0 {
				continue
			}
			// A failed organization must not discard another organization's
			// resolved GitLab targets from the containment pass.
			for _, org := range slices.Sorted(maps.Keys(orgs)) {
				concrete := concreteByOrg[p.name+"/"+org]
				if !hasGlobSelector && len(concrete) == 0 {
					continue
				}
				listed, err := listGlobRepos(ctx, clients, p.name, p.cfg, org)
				if err != nil {
					listErrs = append(listErrs, err)
					continue
				}
				// As in install, prefer the listed spelling, then restore concrete
				// selections omitted by the forge (forks and archived repos).
				if len(concrete) > 0 {
					listed = withGlobCoveredSelections(after, listed, concrete)
				}
				for _, rr := range listed {
					ok, err := selects(rr.Owner + "/" + rr.Repo)
					if err != nil {
						return nil, err
					}
					if ok {
						add(rr)
					}
				}
			}
		}
	}

	var changed []string
	for _, rr := range candidates {
		differs, err := repoInputsDiffer(before, after, rr)
		if err != nil {
			return nil, err
		}
		if differs {
			changed = append(changed, rr.Owner+"/"+rr.Repo)
		}
	}
	if len(listErrs) > 0 {
		return changed, &ChangedListingError{Err: errors.Join(listErrs...)}
	}
	return changed, nil
}

// competingSelectorGlobs reports whether more than one pattern can
// cover the selector across the two manifests. A caller's spelling can
// pick a different winner in either one (tools/API under a* then *).
func competingSelectorGlobs(before, after *Manifest, selector string) bool {
	var first string
	for _, m := range []*Manifest{after, before} {
		for _, e := range m.AllRepos() {
			if !isGlob(e.Name) {
				continue
			}
			if matches, _ := matchesPattern(e.Name, selector); matches {
				if first != "" && first != e.Name {
					return true
				}
				first = e.Name
			}
		}
	}
	return false
}

// canonicalSelectorRepo resolves a concrete selector that no entry matches
// with its own spelling. It lists the organization of each glob entry that
// covers owner/repo when case is ignored, and returns the listed repository
// whose name equals the selector ignoring case, resolved with the same glob
// precedence install uses. It makes no forge call when no glob can cover the
// selector.
func canonicalSelectorRepo(ctx context.Context, clients ForgeClientFactory, m *Manifest, owner, repo string) (ResolvedRepo, bool, error) {
	fullName := owner + "/" + repo
	var errs []error
	for _, p := range []struct {
		name string
		cfg  *PlatformConfig
	}{{ForgeGitHub, m.GitHub}, {ForgeGitLab, m.GitLab}} {
		if p.cfg == nil {
			continue
		}
		covered := false
		for _, e := range p.cfg.Repos {
			if !isGlob(e.Name) {
				continue
			}
			if ok, _ := matchesPattern(e.Name, fullName); ok {
				covered = true
				break
			}
		}
		if !covered {
			continue
		}
		listed, err := listGlobRepos(ctx, clients, p.name, p.cfg, owner)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, rr := range listed {
			if strings.EqualFold(rr.Owner+"/"+rr.Repo, fullName) {
				return rr, true, nil
			}
		}
	}
	return ResolvedRepo{}, false, errors.Join(errs...)
}

// repoInputsDiffer reports whether rr, resolved in after, has install
// inputs that differ from its resolution in before, or before does not
// declare it.
func repoInputsDiffer(before, after *Manifest, rr ResolvedRepo) (bool, error) {
	old, ok := lookupManifestEntry(before, rr.Owner, rr.Repo)
	if !ok || old.Forge != rr.Forge {
		return true, nil
	}
	newInputs, err := after.installInputsFor(rr)
	if err != nil {
		return false, err
	}
	oldInputs, err := before.installInputsFor(old)
	if err != nil {
		return false, fmt.Errorf("--changed-from manifest: %w", err)
	}
	return !reflect.DeepEqual(newInputs, oldInputs), nil
}

// globOrgsToList returns the lowercased organizations whose glob-covered
// repositories may resolve differently in after's forgeName section than in
// before, so they must be listed to find them. A glob only matches
// repositories of its own organization, so first-match precedence only
// orders the globs of one organization: when after declares the same globs
// for an organization as before (same patterns, same order, same resolved
// inputs), each repository they cover resolves to the same glob and inputs
// in both, and the organization is not listed. The owner of a repository
// before declares explicitly that after covers only by a glob is listed too.
func globOrgsToList(before, after *Manifest, forgeName string, explicitAfter map[string]bool) (map[string]bool, error) {
	newGlobs := globEntriesByOrg(after.PlatformFor(forgeName))
	oldGlobs := globEntriesByOrg(before.PlatformFor(forgeName))
	orgs := make(map[string]bool)
	for org, globs := range newGlobs {
		same, err := globSequencesEqual(before, after, forgeName, oldGlobs[org], globs)
		if err != nil {
			return nil, err
		}
		if !same {
			orgs[org] = true
		}
	}
	for _, e := range before.AllRepos() {
		name := e.Name
		if isGlob(name) || explicitAfter[strings.ToLower(name)] {
			continue
		}
		owner, repo, _ := strings.Cut(name, "/")
		if rr, ok := lookupManifestEntry(after, owner, repo); ok && rr.Forge == forgeName {
			orgs[strings.ToLower(owner)] = true
		}
	}
	return orgs, nil
}

// globSequencesEqual reports whether two ordered lists of glob entries have
// the same patterns and each resolves to the same install inputs in its
// manifest.
func globSequencesEqual(before, after *Manifest, forgeName string, oldGlobs, newGlobs []RepoEntry) (bool, error) {
	if len(oldGlobs) != len(newGlobs) {
		return false, nil
	}
	for i, newGlob := range newGlobs {
		oldGlob := oldGlobs[i]
		// ExpandGlobsFor matches the repository pattern case-sensitively.
		if oldGlob.Name != newGlob.Name {
			return false, nil
		}
		owner, repo, _ := strings.Cut(newGlob.Name, "/")
		newInputs, err := after.installInputsFor(ResolvedRepo{Owner: owner, Repo: repo, Forge: forgeName, Entry: newGlob})
		if err != nil {
			return false, err
		}
		oldInputs, err := before.installInputsFor(ResolvedRepo{Owner: owner, Repo: repo, Forge: forgeName, Entry: oldGlob})
		if err != nil {
			return false, fmt.Errorf("--changed-from manifest: %w", err)
		}
		if !reflect.DeepEqual(newInputs, oldInputs) {
			return false, nil
		}
	}
	return true, nil
}

// listGlobRepos expands one organization in manifest order. Keep explicit
// entries in that organization so they still take precedence over globs.
func listGlobRepos(ctx context.Context, clients ForgeClientFactory, forgeName string, platform *PlatformConfig, org string) ([]ResolvedRepo, error) {
	scopedPlatform := *platform
	scopedPlatform.Repos = nil
	for _, e := range platform.Repos {
		owner, _, _ := strings.Cut(e.Name, "/")
		if strings.EqualFold(owner, org) {
			scopedPlatform.Repos = append(scopedPlatform.Repos, e)
		}
	}
	scoped := &Manifest{}
	switch forgeName {
	case ForgeGitHub:
		scoped.GitHub = &scopedPlatform
	case ForgeGitLab:
		scoped.GitLab = &scopedPlatform
	}
	expanded, err := scoped.ExpandGlobsFor(ctx, clients, nil)
	if err != nil {
		return nil, err
	}
	var out []ResolvedRepo
	for _, rr := range expanded {
		if rr.glob != "" {
			out = append(out, rr)
		}
	}
	return out, nil
}

// globEntriesByOrg returns the glob entries of platform grouped by
// lowercased organization, each group in manifest order.
func globEntriesByOrg(platform *PlatformConfig) map[string][]RepoEntry {
	out := make(map[string][]RepoEntry)
	if platform == nil {
		return out
	}
	for _, e := range platform.Repos {
		if isGlob(e.Name) {
			owner, _, _ := strings.Cut(e.Name, "/")
			org := strings.ToLower(owner)
			out[org] = append(out[org], e)
		}
	}
	return out
}

// explicitEntryNames returns the lowercased names of every explicit (non-glob)
// github and gitlab entry in m.
func explicitEntryNames(m *Manifest) map[string]bool {
	names := make(map[string]bool)
	for _, e := range m.AllRepos() {
		if !isGlob(e.Name) {
			names[strings.ToLower(e.Name)] = true
		}
	}
	return names
}

// installInputs is what repos.yaml contributes to the install of one github
// or gitlab repository, compared by --changed-from. It holds the resolved
// configuration (with the repository name and load-location details
// removed), the rendered managed configuration, the declared config_base
// source, and the forge-section settings install reads outside
// ResolvedConfig.
type installInputs struct {
	Resolved ResolvedConfig
	// Managed is the rendered managed .fullsend/config.yaml body.
	Managed string
	// ConfigSource is the declared config_base source. A local path is kept
	// as written rather than resolved against the manifest's directory, so
	// an older copy of repos.yaml saved elsewhere compares equal. The
	// content of the preset file is not part of repos.yaml and is not
	// compared; a pinned config_base.sha256 change is.
	ConfigSource                   string
	ForgeURL                       string
	AgentRunnerTags                []string
	ControlRunnerTags              []string
	ControlRunnerVariables         map[string]string
	AllowInsecurePipelineVariables bool
}

// installInputsFor resolves rr's install inputs in m.
func (m *Manifest) installInputsFor(rr ResolvedRepo) (installInputs, error) {
	platform := m.PlatformFor(rr.Forge)
	if platform == nil {
		platform = &PlatformConfig{}
	}
	rc := m.resolveWithEntry(rr.Owner, rr.Repo, rr.Forge, platform, rr.Entry)
	managed, err := marshalManagedConfig(rc.Managed)
	if err != nil {
		return installInputs{}, fmt.Errorf("rendering the managed configuration of %s/%s: %w", rr.Owner, rr.Repo, err)
	}
	in := installInputs{
		Managed:                        string(managed),
		ConfigSource:                   resolveField(rr.Entry.ConfigBase.Source, m.Defaults.ConfigBase.Source, ""),
		AllowInsecurePipelineVariables: rr.Entry.AllowInsecurePipelineVariables,
	}
	switch rr.Forge {
	case ForgeGitHub:
		in.ForgeURL = firstNonEmpty(platform.URL, DefaultGitHubURL)
	case ForgeGitLab:
		in.ForgeURL = platform.URL
		if len(platform.AgentRunnerTags) > 0 {
			in.AgentRunnerTags = platform.AgentRunnerTags
		}
		if len(platform.ControlRunnerTags) > 0 {
			in.ControlRunnerTags = platform.ControlRunnerTags
		}
		if len(platform.ControlRunnerVariables) > 0 {
			in.ControlRunnerVariables = platform.ControlRunnerVariables
		}
	}
	rc.Owner, rc.Repo = "", ""
	rc.Managed = nil
	rc.Config = ""
	rc.ManifestSource = ""
	in.Resolved = rc
	return in, nil
}

// forgejoInputs is what repos.yaml contributes to the install of one
// Forgejo repository: its instance, its role, and, for a repository that
// calls the instance's workflow host, that host.
type forgejoInputs struct {
	BaseURL  string
	ClientID string
	Role     forgejoRole
	Host     string
}

// forgejoInputsEqual reports whether Forgejo target t of after is declared
// in before with the same install inputs.
func forgejoInputsEqual(before, after *Manifest, t ForgejoTarget) bool {
	for _, old := range before.forgejoTargets() {
		if strings.EqualFold(old.Alias, t.Alias) && strings.EqualFold(old.Path(), t.Path()) {
			return forgejoInputsOf(before, old) == forgejoInputsOf(after, t)
		}
	}
	return false
}

func forgejoInputsOf(m *Manifest, t ForgejoTarget) forgejoInputs {
	in := forgejoInputs{BaseURL: t.BaseURL, ClientID: t.ClientID, Role: m.forgejoRoleOf(t)}
	if in.Role == forgejoRoleConsumer {
		if host, ok := m.forgejoHost(t.Alias); ok {
			in.Host = strings.ToLower(host.Path())
		}
	}
	return in
}
