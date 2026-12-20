package config

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"
)

// Legacy tracker deprecation warnings (entity-source configuration v1,
// "Layering and legacy translation"): a load of a configuration layer that
// declares the legacy tracker block reports the layer's location and the
// migration step once per process on the diagnostic stream. A warning never
// changes the configuration, and the tracker block keeps working.

// Migration steps named by legacy tracker warnings.
const (
	// PerRepoTrackerMigrationStep is the migration step for a tracker block
	// in a repository's .fullsend/config.yaml.
	PerRepoTrackerMigrationStep = `if repos.yaml manages this repository, run "fullsend repos migrate-tracker" to preview the repos.yaml change, ` +
		`apply it with --write, and run "fullsend repos install"; otherwise edit the file (see "Legacy tracker translation" in the Config Reference)`
	// PresetTrackerMigrationStep is the migration step for a tracker block
	// in a configuration preset (a config_base preset, a github setup
	// --config preset, or the .fullsend/config.base.yaml installed from
	// one), which "fullsend repos migrate-tracker" does not rewrite.
	PresetTrackerMigrationStep = `"fullsend repos migrate-tracker" does not rewrite presets, so edit the preset source ` +
		`(see "Legacy tracker translation" in the Config Reference) and update the hash that pins it`
)

// ManifestTrackerMigrationStep is the migration step for a tracker block
// in a managed config layer of the local repos.yaml manifest at path.
func ManifestTrackerMigrationStep(path string) string {
	return fmt.Sprintf(`run "fullsend repos migrate-tracker -f %s" to preview the migration, then add --write to apply it`, path)
}

var legacyTrackerWarnings struct {
	mu   sync.Mutex
	out  io.Writer
	seen map[string]bool
}

// SetLegacyTrackerWarningOutput sets the diagnostic stream legacy tracker
// warnings are written to and forgets the warnings already written. A nil
// writer, the default, disables the warnings, so only a caller that owns a
// diagnostic stream (the fullsend CLI) reports them.
func SetLegacyTrackerWarningOutput(w io.Writer) {
	legacyTrackerWarnings.mu.Lock()
	defer legacyTrackerWarnings.mu.Unlock()
	legacyTrackerWarnings.out = w
	legacyTrackerWarnings.seen = nil
}

// LegacyTrackerWarning returns the deprecation warning for the tracker
// block t declared at location, followed by nextStep, the migration step.
func LegacyTrackerWarning(location string, t *TrackingConfig, nextStep string) string {
	block, target := "tracker", "connections and entity_sources"
	if provider := t.Provider(); provider != "" {
		block = "tracker." + provider
		target = "connections." + provider
		if provider == TrackingProviderJira {
			target += " (and entity_sources.jira for its project)"
		}
	}
	return fmt.Sprintf("warning: %s sets %s, the deprecated legacy tracker configuration. It still works, but move it to %s: %s.\n",
		singleLine(location), block, target, singleLine(nextStep))
}

// singleLine returns s with each control character (a newline, carriage
// return, or terminal escape, for example) replaced by a visible \xNN or
// \uNNNN escape, so a path or source name cannot start a new diagnostic line
// or drive the terminal.
func singleLine(s string) string {
	if !strings.ContainsFunc(s, unicode.IsControl) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case !unicode.IsControl(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// WarnLegacyTracker writes LegacyTrackerWarning for the tracker block t
// declared at location to the stream set by
// SetLegacyTrackerWarningOutput, once per process for the same warning. It
// does nothing when t is nil or no stream is set.
func WarnLegacyTracker(location string, t *TrackingConfig, nextStep string) {
	if t == nil {
		return
	}
	msg := LegacyTrackerWarning(location, t, nextStep)
	legacyTrackerWarnings.mu.Lock()
	defer legacyTrackerWarnings.mu.Unlock()
	if legacyTrackerWarnings.out == nil || legacyTrackerWarnings.seen[msg] {
		return
	}
	if legacyTrackerWarnings.seen == nil {
		legacyTrackerWarnings.seen = map[string]bool{}
	}
	legacyTrackerWarnings.seen[msg] = true
	_, _ = io.WriteString(legacyTrackerWarnings.out, msg)
}

// LegacyTrackerLayer names one configuration layer for
// WarnLegacyTrackerLayers.
type LegacyTrackerLayer struct {
	// Location identifies the layer in the warning, for example a file
	// path.
	Location string
	// NextStep is the migration step for a tracker block in the layer.
	NextStep string
}

// PerRepoTrackerLayers names the two layers of a per-repo configuration
// (overlay config.yaml, then base config.base.yaml) for
// WarnLegacyTrackerLayers.
func PerRepoTrackerLayers(overlayLocation, baseLocation string) []LegacyTrackerLayer {
	return []LegacyTrackerLayer{
		{Location: overlayLocation, NextStep: PerRepoTrackerMigrationStep},
		{Location: baseLocation, NextStep: PresetTrackerMigrationStep},
	}
}

// WarnLegacyTrackerLayers warns about each layer of r's parent chain that
// declares its own tracker block, including a block a more specific layer
// replaces. layers names the chain from the most specific layer (index 0);
// layers past the end of layers are not reported.
func WarnLegacyTrackerLayers(r PerRepoConfigReader, layers ...LegacyTrackerLayer) {
	for _, l := range layers {
		c, ok := r.(*perRepoConfig)
		if !ok || c == nil {
			return
		}
		WarnLegacyTracker(l.Location, c.Tracker, l.NextStep)
		r = c.parent
	}
}
