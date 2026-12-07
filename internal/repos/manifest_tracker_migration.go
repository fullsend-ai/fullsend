package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// This file implements `fullsend repos migrate-tracker` (#9885): it moves
// the legacy tracker settings of the managed config layers in repos.yaml
// (defaults.config, github.config, gitlab.config, and every repository or
// glob entry's config) to entity-source configuration v1, the
// provider-named connections entry and, for a complete Jira block,
// entity_sources.jira. Each layer's tracker block is replaced in place by
// its explicit equivalent from config.TrackerLayerReplacementFor, the same
// translation runtime loading applies.
//
// The migration is all or nothing. It writes only when every affected
// repository resolves to the same effective behavior afterwards; otherwise
// it reports why and leaves the manifest unchanged. It never reads or writes
// secret values, creates agent entity bindings, or touches workflow files.

// trackerConfigReference is the harness CEL variable path that only legacy
// tracker settings populate (internal/harness BuildConfigMap).
const trackerConfigReference = "config.tracker"

// trackerWordRE and configWordRE detect, in a harness scalar, the two
// identifiers a CEL expression needs to depend on config.tracker. Matching
// them independently (rather than the literal config.tracker) also catches
// config['tracker'], 'tracker' in config, and optional-field forms, and
// errs toward refusing when independence cannot be established.
var (
	trackerWordRE = regexp.MustCompile(`\btracker\b`)
	configWordRE  = regexp.MustCompile(`\bconfig\b`)
)

// TrackerMigrationLayer is one config layer whose tracker block the
// migration replaces.
type TrackerMigrationLayer struct {
	// Path is the manifest location of the layer, for example
	// github.repos["acme/api"].config.
	Path string
	// Tracker is the tracker block the migration removes.
	Tracker *config.TrackingConfig
	// Replacement is the explicit configuration that takes its place, or
	// nil when the block cannot be translated (see Blockers).
	Replacement *config.TrackerLayerReplacement
}

// TrackerMigration is the result of planning, and optionally applying, a
// tracker migration.
type TrackerMigration struct {
	// Layers lists the config layers that declare a tracker block, in
	// manifest order.
	Layers []TrackerMigrationLayer
	// Blockers lists why the migration cannot be applied, each with the
	// edit or prerequisite that unblocks it. A migration with blockers
	// never writes.
	Blockers []string
	// Written reports that the migrated manifest was written.
	Written bool
}

// TrackerMigrationOptions configures MigrateManifestTracker.
type TrackerMigrationOptions struct {
	// Write replaces the manifest with the migrated one when the migration
	// has no blockers. Without it the migration is only planned.
	Write bool
	// LoadPreset loads a config_base preset; nil fetches and validates it
	// as repos install does.
	LoadPreset func(ctx context.Context, source, hash string) ([]byte, error)
}

// manifestLayerRef is one managed config layer of a parsed manifest.
type manifestLayerRef struct {
	path string
	cfg  config.ManagedConfig
}

// MigrateManifestTracker plans the migration of the local manifest at
// manifestPath and, with opts.Write, applies it atomically. A manifest
// without legacy tracker settings is left unchanged, so repeating a
// successful migration is a no-op. The returned error reports a manifest
// that cannot be read or is invalid; migration refusals are reported in
// TrackerMigration.Blockers.
func MigrateManifestTracker(ctx context.Context, manifestPath string, opts TrackerMigrationOptions) (*TrackerMigration, error) {
	lower := strings.ToLower(manifestPath)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		return nil, fmt.Errorf("manifest %s is a URL: run the migration on a local copy of the manifest source", manifestPath)
	}
	requested := manifestPath
	target := manifestPath
	if opts.Write {
		if ManifestReadOnly(&Manifest{}, requested) {
			return nil, readOnlyManifestError(requested)
		}
		var err error
		if target, err = resolveManifestTarget(requested); err != nil {
			return nil, err
		}
		if ManifestReadOnly(&Manifest{}, target) {
			return nil, readOnlyManifestError(requested)
		}
	}
	orig, exists, err := readManifestForEdit(target)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("manifest %s does not exist", requested)
	}
	sourceDir := ""
	if abs, absErr := filepath.Abs(requested); absErr == nil {
		sourceDir = filepath.Dir(abs)
	}
	before, err := parseValidManifest(orig, sourceDir)
	if err != nil {
		return nil, fmt.Errorf("manifest %s is invalid: %w; fix it, then re-run the migration", requested, err)
	}

	res := &TrackerMigration{}
	if legacy := before.LegacyTrackingMigrations(); len(legacy) > 0 {
		for _, l := range legacy {
			res.Blockers = append(res.Blockers, fmt.Sprintf("%s: uses the removed scalar tracker or create_issues form; replace it with the tracker mapping (%s), then re-run the migration", l.Path, l.Result))
		}
		return res, nil
	}

	candidates := map[string]bool{}
	for _, layer := range manifestLayers(before) {
		if !layer.cfg.IsSet() {
			continue
		}
		t := layer.cfg.Writer().IssueTracking()
		if t == nil {
			continue
		}
		candidates[layer.path] = true
		planned, layerBlockers := planTrackerLayer(layer, t)
		res.Layers = append(res.Layers, planned)
		res.Blockers = append(res.Blockers, layerBlockers...)
	}
	if len(res.Layers) == 0 {
		return res, nil
	}

	migrated, editErr := applyTrackerLayerEdits(orig, res.Layers)
	if editErr != nil {
		res.Blockers = append(res.Blockers, editErr.Error())
	}
	var after *Manifest
	if len(res.Blockers) == 0 {
		if int64(len(migrated)) > maxManifestBytes {
			res.Blockers = append(res.Blockers, fmt.Sprintf("the migrated manifest would exceed the maximum size of %d bytes", maxManifestBytes))
		} else if after, err = parseValidManifest(migrated, sourceDir); err != nil {
			res.Blockers = append(res.Blockers, fmt.Sprintf("the migrated manifest would be invalid: %v", err))
			after = nil
		}
	}

	loadPreset := opts.LoadPreset
	if loadPreset == nil {
		loadPreset = newPresetCache().Load
	}
	res.Blockers = append(res.Blockers, checkAffectedRepos(ctx, before, after, candidates, loadPreset)...)

	if len(res.Blockers) > 0 || !opts.Write || bytes.Equal(migrated, orig) {
		return res, nil
	}
	if err := writeManifestAtomic(target, migrated); err != nil {
		return nil, fmt.Errorf("writing manifest: %w", err)
	}
	res.Written = true
	return res, nil
}

// parseValidManifest parses and validates manifest bytes the way
// LoadManifest does for a local file in sourceDir.
func parseValidManifest(data []byte, sourceDir string) (*Manifest, error) {
	m := &Manifest{}
	if err := parseManifestBytes(data, m); err != nil {
		return nil, err
	}
	m.sourceDir = sourceDir
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

// manifestLayers returns every managed config layer of m in manifest
// order: defaults.config, then each forge section's config followed by its
// repository entries' config.
func manifestLayers(m *Manifest) []manifestLayerRef {
	layers := []manifestLayerRef{{path: "defaults.config", cfg: m.Defaults.Config}}
	for _, forgeName := range []string{ForgeGitHub, ForgeGitLab} {
		p := m.PlatformFor(forgeName)
		if p == nil {
			continue
		}
		layers = append(layers, manifestLayerRef{path: forgeName + ".config", cfg: p.Config})
		for _, e := range p.Repos {
			layers = append(layers, manifestLayerRef{path: entryConfigPath(forgeName, e.Name), cfg: e.Config})
		}
	}
	return layers
}

// entryConfigPath is the repos set path of a repository entry's config.
func entryConfigPath(forgeName, name string) string {
	return forgeName + ".repos[" + strconv.Quote(name) + "].config"
}

// planTrackerLayer translates one layer's tracker block and returns it with
// the reasons it cannot be migrated.
func planTrackerLayer(layer manifestLayerRef, t *config.TrackingConfig) (TrackerMigrationLayer, []string) {
	var blockers []string
	out := TrackerMigrationLayer{Path: layer.path, Tracker: t}
	rep, err := config.TrackerLayerReplacementFor(t)
	if err != nil {
		blockers = append(blockers, fmt.Sprintf("%s.tracker: %v", layer.path, err))
		return out, blockers
	}
	out.Replacement = rep
	provider := rep.Provider
	if _, ok := layer.cfg.Writer().ConfigConnections()[provider]; ok {
		blockers = append(blockers, fmt.Sprintf("%s: connections.%s is already set next to tracker.%s; remove one of them so the layer declares the %s connection once, then re-run the migration", layer.path, provider, provider, provider))
	}
	if rep.Source != nil {
		if _, ok := layer.cfg.Writer().ConfigEntitySources()[provider]; ok {
			blockers = append(blockers, fmt.Sprintf("%s: entity_sources.%s is already set next to tracker.%s; remove one of them, then re-run the migration", layer.path, provider, provider))
		}
	}
	// The checks below cover behavior that current consumers derive only
	// from legacy tracker settings. Relax each one when its consumer reads
	// the canonical configuration.
	if rep.HasAllowedTargets() {
		grant := "tracker." + provider + ".allowed_targets"
		if provider == config.TrackingProviderJira {
			grant += " (including the implicit grant for tracker.jira.project)"
		}
		blockers = append(blockers, fmt.Sprintf("%s: %s would move to connections.%s.allowed_targets, but the triage and retro agents read creation targets only from tracker settings (fullsend-ai/agents#2240), so cross-repository issue creation would stop; keep tracker.%s until those agents read connection allowed_targets", layer.path, grant, provider, provider))
	}
	if rep.Source != nil && rep.Source.DiscoveryEnabled() {
		blockers = append(blockers, fmt.Sprintf("%s: tracker.jira.poll.enabled is true, but the Jira poller polls an explicit entity_sources.jira only when an enabled agent binds it in entities.source, and this migration does not create agent bindings, so Jira polling would stop; keep tracker.jira until the poller supports migrated sources", layer.path))
	}
	return out, blockers
}

// applyTrackerLayerEdits returns orig with each translated layer's tracker
// block replaced by its connection and source, edited in place so
// unrelated values, comments, and ordering are kept.
func applyTrackerLayerEdits(orig []byte, layers []TrackerMigrationLayer) ([]byte, error) {
	out := orig
	for _, l := range layers {
		if l.Replacement == nil {
			continue
		}
		connNode, err := encodeMigrationValue(l.Replacement.Connection)
		if err != nil {
			return nil, err
		}
		edits := []struct {
			path string
			val  *yaml.Node
		}{
			{l.Path + ".connections[" + strconv.Quote(l.Replacement.Provider) + "]", connNode},
		}
		if l.Replacement.Source != nil {
			srcNode, err := encodeMigrationValue(*l.Replacement.Source)
			if err != nil {
				return nil, err
			}
			edits = append(edits, struct {
				path string
				val  *yaml.Node
			}{l.Path + ".entity_sources[" + strconv.Quote(l.Replacement.Provider) + "]", srcNode})
		}
		edits = append(edits, struct {
			path string
			val  *yaml.Node
		}{l.Path + ".tracker", nil})
		for _, e := range edits {
			if out, err = editManifestBytes(out, e.path, e.val); err != nil {
				return nil, fmt.Errorf("%s: %w; edit the layer by hand or remove the YAML construct, then re-run the migration", l.Path, err)
			}
		}
	}
	return out, nil
}

// encodeMigrationValue encodes v as a block-style YAML node.
func encodeMigrationValue(v any) (*yaml.Node, error) {
	n := &yaml.Node{}
	if err := n.Encode(v); err != nil {
		return nil, fmt.Errorf("encoding migrated value: %w", err)
	}
	normalizeValueStyle(n)
	return n, nil
}

// editManifestBytes sets (or, with a nil val, removes) the value at path in
// the manifest bytes data, as repos set does.
func editManifestBytes(data []byte, path string, val *yaml.Node) ([]byte, error) {
	segs, err := parseManifestPath(path)
	if err != nil {
		return nil, err
	}
	rp, err := resolveManifestPath(path, segs, val == nil)
	if err != nil {
		return nil, err
	}
	ed, err := newManifestEditor(data)
	if err != nil {
		return nil, fmt.Errorf("parsing manifest: %w", err)
	}
	plan, err := ed.plan(path, rp.steps, val)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return data, nil
	}
	return ed.apply(plan)
}

// checkAffectedRepos checks every repository entry that inherits a migrated
// layer: its config_base preset must not declare tracker settings, its
// agents must not reference config.tracker, and, when after is set, its
// effective entity-source configuration, standalone command defaults, and
// Jira polling must be unchanged.
func checkAffectedRepos(ctx context.Context, before, after *Manifest, candidates map[string]bool, loadPreset func(context.Context, string, string) ([]byte, error)) []string {
	var blockers []string
	reported := map[string]bool{}
	report := func(key, msg string) {
		if !reported[key] {
			reported[key] = true
			blockers = append(blockers, msg)
		}
	}
	for _, forgeName := range []string{ForgeGitHub, ForgeGitLab} {
		p := before.PlatformFor(forgeName)
		if p == nil {
			continue
		}
		for i, entry := range p.Repos {
			entryPath := entryConfigPath(forgeName, entry.Name)
			layers := []manifestLayerRef{
				{path: "defaults.config", cfg: before.Defaults.Config},
				{path: forgeName + ".config", cfg: p.Config},
				{path: entryPath, cfg: entry.Config},
			}
			if !slices.ContainsFunc(layers, func(l manifestLayerRef) bool { return candidates[l.path] }) {
				continue
			}
			label := forgeName + ".repos[" + strconv.Quote(entry.Name) + "]"
			owner, repo, _ := strings.Cut(entry.Name, "/")
			resolved := before.ResolveConfigForEntry(owner, repo, forgeName, entry)

			var preset []byte
			if resolved.Config != "" {
				source := firstNonEmpty(entry.ConfigBase.Source, before.Defaults.ConfigBase.Source)
				display := displayPresetSource(source)
				data, err := loadPreset(ctx, resolved.Config, resolved.ConfigHash)
				if err != nil {
					report("preset-load\x00"+source, fmt.Sprintf("%s: config_base %q cannot be read (%s), so it cannot be checked for inherited tracker settings; make it readable, then re-run the migration", label, display, presetLoadDiagnostic(err)))
					continue
				}
				preset = data
				presetCfg, err := config.ParsePerRepoConfigWriter(preset)
				if err != nil {
					report("preset-parse\x00"+source, fmt.Sprintf("%s: config_base %q cannot be parsed (%s); fix it, then re-run the migration", label, display, presetParseDiagnostic(err)))
					continue
				}
				if presetCfg.IssueTracking() != nil {
					report("preset-tracker\x00"+source, fmt.Sprintf("%s: config_base %q declares tracker settings, which the repository would inherit next to the migrated connections once repos.yaml no longer overrides them; "+
						"this command cannot rewrite the preset: move its tracker settings to connections and entity_sources in the preset source, then re-run the migration", label, display))
				}
				if names := agentsReferencingTracker(presetCfg); len(names) > 0 {
					report("preset-overlay\x00"+source, trackerReferenceBlocker("config_base "+strconv.Quote(display), names))
				}
			}
			for _, l := range layers {
				if !l.cfg.IsSet() {
					continue
				}
				if names := agentsReferencingTracker(l.cfg.Writer()); len(names) > 0 {
					report("overlay\x00"+l.path, trackerReferenceBlocker(l.path, names))
				}
			}

			if after == nil {
				continue
			}
			// The migration edits only config keys, so after has the same
			// entries in the same order.
			afterEntry := after.PlatformFor(forgeName).Repos[i]
			want, err := trackerBehaviorOf(resolved, preset)
			if err != nil && !mixesTrackerWithEntityConfig(resolved, preset) {
				report("before\x00"+label, fmt.Sprintf("%s: the current configuration does not resolve (%v); fix it, then re-run the migration", label, err))
				continue
			}
			// A repository that combines tracker with entity-source
			// configuration fails to load today, so it has no behavior to
			// preserve: moving every tracker layer to connections is the
			// remediation that failure names. The migrated configuration
			// must still resolve.
			got, err := trackerBehaviorOf(after.ResolveConfigForEntry(owner, repo, forgeName, afterEntry), preset)
			if err != nil {
				report("after\x00"+label, fmt.Sprintf("%s: the migrated configuration would not resolve (%v)", label, err))
				continue
			}
			if want == nil {
				continue
			}
			if diff := want.diff(got); len(diff) > 0 {
				report("diff\x00"+label, fmt.Sprintf("%s: the migration would change %s. A tracker block replaces the whole inherited block, but connections and entity_sources merge by name across layers, so layers that set different tracker providers cannot be migrated one by one; "+
					"declare the tracker in the layers so that each repository inherits a single provider, then re-run the migration", label, strings.Join(diff, ", ")))
			}
		}
	}
	// Forgejo repositories render only defaults.config, so a migrated
	// defaults.config is checked here even when no GitHub or GitLab
	// repository inherits it.
	if before.Forgejo != nil && candidates["defaults.config"] && before.Defaults.Config.IsSet() {
		if names := agentsReferencingTracker(before.Defaults.Config.Writer()); len(names) > 0 {
			report("overlay\x00defaults.config", trackerReferenceBlocker("defaults.config", names))
		}
	}
	return blockers
}

// displayPresetSource returns source in a form safe to print: a URL source
// loses its userinfo (a token may be the username), query, and fragment.
func displayPresetSource(source string) string {
	u, err := url.Parse(source)
	if err != nil || u.Scheme == "" {
		return source
	}
	u.User = nil
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return u.String()
}

var (
	presetHTTPStatusRE = regexp.MustCompile(`HTTP ([1-5][0-9]{2})\b`)
	yamlLineRE         = regexp.MustCompile(`\bline ([0-9]+):`)
)

// presetLoadDiagnostic classifies a preset loader error into a fixed,
// credential-free phrase. Loader errors echo the source URL (quoted with %q,
// so escapes defeat any substring filtering) and preset content, so the error
// text itself is never printed; only fixed phrases and digits extracted from
// the text are.
func presetLoadDiagnostic(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "the request was canceled or timed out"
	case strings.Contains(msg, "must not contain userinfo"):
		return "the source URL must not contain userinfo"
	case strings.Contains(msg, "unsupported URL scheme"):
		return "unsupported source scheme: only local paths and https:// URLs are supported"
	case strings.Contains(msg, "hash mismatch"):
		return "the preset content does not match config_base.hash"
	case strings.Contains(msg, "exceeds maximum size"):
		return "the preset exceeds the maximum size"
	case strings.Contains(msg, "is empty"):
		return "the preset is empty"
	}
	if m := presetHTTPStatusRE.FindStringSubmatch(msg); m != nil {
		return "HTTP status " + m[1]
	}
	return "the loader's error text is withheld because it can echo credentials"
}

// presetParseDiagnostic reports a preset parse failure by line number only.
// Parser errors can echo scalar values from the preset document, which may
// contain secrets, so the error text is never printed.
func presetParseDiagnostic(err error) string {
	if m := yamlLineRE.FindStringSubmatch(err.Error()); m != nil {
		return "invalid preset content near line " + m[1]
	}
	return "invalid preset content"
}

// trackerReferenceBlocker reports agents of layer whose harness block
// references config.tracker.
func trackerReferenceBlocker(layer string, agents []string) string {
	return fmt.Sprintf("%s: agents %s reference %s in a harness block, but harness CEL sees %s only for legacy tracker settings and does not expose connections, so those expressions would change; "+
		"remove the references, then re-run the migration", layer, strings.Join(agents, ", "), trackerConfigReference, trackerConfigReference)
}

// agentsReferencingTracker returns the agents entries of r whose harness
// block can depend on config.tracker. (Agent entry triggers cannot reference the
// config variable.)
func agentsReferencingTracker(r config.PerRepoConfigReader) []string {
	var names []string
	for _, a := range r.AgentEntries() {
		found := false
		if a.Harness != nil {
			if v, err := a.Harness.MarshalYAML(); err == nil {
				if n, ok := v.(*yaml.Node); ok {
					found = yamlReferencesTracker(n, map[*yaml.Node]bool{})
				}
			}
		}
		if found {
			names = append(names, strconv.Quote(a.DerivedName()))
		}
	}
	return names
}

// yamlReferencesTracker reports whether any scalar under n can depend on the
// legacy config.tracker variable: it names both config and tracker.
func yamlReferencesTracker(n *yaml.Node, seen map[*yaml.Node]bool) bool {
	if n == nil || seen[n] {
		return false
	}
	seen[n] = true
	if configWordRE.MatchString(n.Value) && trackerWordRE.MatchString(n.Value) {
		return true
	}
	if n.Alias != nil && yamlReferencesTracker(n.Alias, seen) {
		return true
	}
	for _, c := range n.Content {
		if yamlReferencesTracker(c, seen) {
			return true
		}
	}
	return false
}

// trackerBehavior is the tracker-dependent behavior of one repository's
// effective configuration that the migration must preserve.
type trackerBehavior struct {
	connections        map[string]config.ResolvedConnection
	sources            map[string]config.ResolvedEntitySource
	commandTracker     string
	commandTrackerErr  bool
	commandProject     string
	commandProjectErr  bool
	jiraPollingEnabled bool
	jiraPollingScope   string
}

// trackerBehaviorOf resolves the managed configuration of resolved, layered
// over preset, into its tracker-dependent behavior.
func trackerBehaviorOf(resolved ResolvedConfig, preset []byte) (*trackerBehavior, error) {
	layered, err := config.LayerOnBase(resolved.Managed, preset)
	if err != nil {
		return nil, err
	}
	ec, err := config.ResolveEntityConfig(layered, nil)
	if err != nil {
		return nil, err
	}
	poll, err := effectiveJiraPollState(resolved, preset)
	if err != nil {
		return nil, err
	}
	b := &trackerBehavior{
		connections: map[string]config.ResolvedConnection{},
		sources:     map[string]config.ResolvedEntitySource{},
	}
	for name, c := range ec.Connections {
		b.connections[name] = normalizeConnection(c)
	}
	for name, s := range ec.Sources {
		s.Connection = normalizeConnection(s.Connection)
		s.Origin = ""
		s.Projects = nilIfEmpty(s.Projects)
		s.Repositories = nilIfEmpty(s.Repositories)
		b.sources[name] = s
	}
	b.commandTracker, err = ec.CommandDefaultTracker()
	b.commandTrackerErr = err != nil
	b.commandProject, err = ec.JiraCommandProject()
	b.commandProjectErr = err != nil
	b.jiraPollingEnabled = poll.enabled
	if poll.enabled && poll.scope != nil {
		s := poll.scope
		b.jiraPollingScope = fmt.Sprintf("connection=%s base_url=%s api_url=%s projects=%v query=%q",
			s.Connection.Name, s.Connection.BaseURL, s.Connection.EffectiveAPIURL(), s.Projects, s.Query)
	}
	return b, nil
}

// mixesTrackerWithEntityConfig reports whether the effective configuration
// of resolved, layered over preset, combines a legacy tracker block with
// entity-source configuration, which runtime loading rejects.
func mixesTrackerWithEntityConfig(resolved ResolvedConfig, preset []byte) bool {
	layered, err := config.LayerOnBase(resolved.Managed, preset)
	if err != nil {
		return false
	}
	return layered.IssueTracking().Provider() != "" && config.DeclaresEntityConfig(layered)
}

// normalizeConnection drops the fields that differ between a translated
// and an equivalent explicit connection without changing behavior: the
// origin label and empty versus omitted target lists.
func normalizeConnection(c config.ResolvedConnection) config.ResolvedConnection {
	c.Origin = ""
	c.AllowedTargets = config.ConnectionAllowedTargets{
		Orgs:     nilIfEmpty(c.AllowedTargets.Orgs),
		Groups:   nilIfEmpty(c.AllowedTargets.Groups),
		Repos:    nilIfEmpty(c.AllowedTargets.Repos),
		Projects: nilIfEmpty(c.AllowedTargets.Projects),
	}
	return c
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// diff names the behavior that differs between b and other.
func (b *trackerBehavior) diff(other *trackerBehavior) []string {
	var out []string
	for _, name := range unionKeys(b.connections, other.connections) {
		if !reflect.DeepEqual(b.connections[name], other.connections[name]) {
			out = append(out, "connections."+name)
		}
	}
	for _, name := range unionKeys(b.sources, other.sources) {
		if !reflect.DeepEqual(b.sources[name], other.sources[name]) {
			out = append(out, "entity_sources."+name)
		}
	}
	if b.commandTracker != other.commandTracker || b.commandTrackerErr != other.commandTrackerErr {
		out = append(out, "the default tracker of fullsend issues commands")
	}
	if b.commandProject != other.commandProject || b.commandProjectErr != other.commandProjectErr {
		out = append(out, "the default Jira project of fullsend issues commands")
	}
	if b.jiraPollingEnabled != other.jiraPollingEnabled || b.jiraPollingScope != other.jiraPollingScope {
		out = append(out, "Jira polling")
	}
	return out
}

// unionKeys returns the sorted union of the keys of a and b.
func unionKeys[V any](a, b map[string]V) []string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}
