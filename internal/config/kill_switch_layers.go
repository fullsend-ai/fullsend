package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// KillSwitchFromLayers reports whether kill_switch is on in a
// config.yaml (overlay) over config.base.yaml (base) pair given as raw
// file contents, with IsKillSwitchActive's precedence: a layer that sets
// the key decides, and one that omits it falls through to the next, down
// to the default (off). An empty or nil layer sets nothing. Only
// kill_switch is decoded, so keys elsewhere in a file that this version
// does not know, or would reject, cannot fail the read. A layer that is
// not YAML, or whose kill_switch is not a boolean, is an error naming
// that layer.
func KillSwitchFromLayers(overlay, base []byte) (bool, error) {
	overlaySwitch, err := decodeKillSwitch(OverlayConfigFile, overlay)
	if err != nil {
		return false, err
	}
	baseSwitch, err := decodeKillSwitch(BaseConfigFile, base)
	if err != nil {
		return false, err
	}
	cfg := &perRepoConfig{
		KillSwitch: overlaySwitch,
		parent:     &perRepoConfig{KillSwitch: baseSwitch, parent: &perRepoDefaults{}},
	}
	return cfg.IsKillSwitchActive(), nil
}

// decodeKillSwitch returns the kill_switch value of one config layer: nil
// when the layer omits it or sets it to null.
func decodeKillSwitch(name string, data []byte) (*bool, error) {
	var layer struct {
		KillSwitch *bool `yaml:"kill_switch"`
	}
	if err := yaml.Unmarshal(data, &layer); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return layer.KillSwitch, nil
}
