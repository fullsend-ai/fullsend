package repos

import (
	"bytes"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/preset"
)

// remoteManifestTrackerMigrationStep is the migration step for a tracker
// block in a manifest loaded from a URL, which `fullsend repos
// migrate-tracker` refuses to edit.
const remoteManifestTrackerMigrationStep = `"fullsend repos migrate-tracker" edits only a local file, so run it on a local copy of the manifest source and publish the result`

// warnManifestLegacyTracker warns, through config.WarnLegacyTracker, about
// each managed config layer of m (defaults.config, a forge section's
// config, or a repository or glob entry's config) that declares a legacy
// tracker provider block. source is the path or URL m was loaded from; a
// URL is shown without credentials, query, or fragment.
func warnManifestLegacyTracker(m *Manifest, source string) {
	display, step := source, config.ManifestTrackerMigrationStep(source)
	if manifestURLSchemeRE.MatchString(source) {
		display, step = displayPresetSource(source), remoteManifestTrackerMigrationStep
	}
	for _, layer := range manifestLayers(m) {
		if !layer.cfg.IsSet() {
			continue
		}
		// A layer without a provider block (the removed create_issues
		// form) is reported by the legacy tracking conversion instead.
		if t := layer.cfg.Writer().IssueTracking(); t.Provider() != "" {
			config.WarnLegacyTracker(display+" ("+layer.path+")", t, step)
		}
	}
}

// warnPresetLegacyTracker warns, through config.WarnLegacyTracker, when the
// config_base preset loaded from source declares a legacy tracker block.
// The source is shown without credentials, query, or fragment.
func warnPresetLegacyTracker(source string, data []byte) {
	r, err := config.ParsePerRepoConfig(data)
	if err != nil {
		return
	}
	config.WarnLegacyTrackerLayers(r, config.LegacyTrackerLayer{
		Location: "config_base preset " + displayPresetSource(source),
		NextStep: config.PresetTrackerMigrationStep,
	})
}

// validateInstalledOverlay is validateExistingOverlay for the installed
// .fullsend/config.yaml of owner/repo. When the file is valid it also warns,
// through config.WarnLegacyTracker, if the file declares a legacy tracker
// block.
func validateInstalledOverlay(owner, repo string, data []byte, forgeName string) error {
	if err := validateExistingOverlay(data, forgeName); err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if evaluated, err := overlayForEvaluation(data, forgeName); err == nil {
		warnInstalledLegacyTracker(owner+"/"+repo+":"+preset.OverlayPath, evaluated, config.PerRepoTrackerMigrationStep)
	}
	return nil
}

// validateInstalledBase is validateExistingBase for the installed
// .fullsend/config.base.yaml of owner/repo. When the file is valid it also
// warns, through config.WarnLegacyTracker, if the file declares a legacy
// tracker block.
func validateInstalledBase(owner, repo string, data []byte) error {
	if err := validateExistingBase(data); err != nil {
		return err
	}
	warnInstalledLegacyTracker(owner+"/"+repo+":"+preset.BasePath, data, config.PresetTrackerMigrationStep)
	return nil
}

// warnInstalledLegacyTracker warns when the installed configuration layer
// data, shown as location, declares a legacy tracker block.
func warnInstalledLegacyTracker(location string, data []byte, nextStep string) {
	r, err := config.ParsePerRepoConfig(data)
	if err != nil {
		return
	}
	config.WarnLegacyTrackerLayers(r, config.LegacyTrackerLayer{Location: location, NextStep: nextStep})
}
