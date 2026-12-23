package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestKillSwitchFromLayers checks the kill_switch read #10393 uses on the
// default branch: config.yaml over config.base.yaml over the default (off),
// with an empty or absent layer falling through as IsKillSwitchActive's nil
// does. Only kill_switch is read, so keys this CLI cannot parse do not stop
// it, but a layer that is not a YAML mapping, or a kill_switch that is not a
// boolean, is an error naming the layer.
func TestKillSwitchFromLayers(t *testing.T) {
	for _, tt := range []struct {
		name          string
		overlay, base string
		want          bool
		wantErrIn     string // the error names this layer; empty means no error
	}{
		{name: "no layers"},
		{name: "on in config.yaml", overlay: "kill_switch: true\n", want: true},
		{name: "off in config.yaml", overlay: "kill_switch: false\n"},
		{name: "unset in config.yaml", overlay: "agents: []\n"},
		{name: "on in config.base.yaml alone", base: "kill_switch: true\n", want: true},
		{name: "off in config.base.yaml alone", base: "kill_switch: false\n"},
		{name: "unset in config.yaml over on in config.base.yaml", overlay: "agents: []\n", base: "kill_switch: true\n", want: true},
		{name: "null in config.yaml over on in config.base.yaml", overlay: "kill_switch: null\n", base: "kill_switch: true\n", want: true},
		{name: "off in config.yaml over on in config.base.yaml", overlay: "kill_switch: false\n", base: "kill_switch: true\n"},
		{name: "on in config.yaml over off in config.base.yaml", overlay: "kill_switch: true\n", base: "kill_switch: false\n", want: true},
		{name: "a key this CLI rejects next to the switch", overlay: "tracker: jira\nkill_switch: true\n", want: true},
		{name: "comments only", overlay: "# nothing here\n", base: "kill_switch: true\n", want: true},
		{name: "malformed config.yaml", overlay: "kill_switch: [\n", wantErrIn: OverlayConfigFile},
		{name: "malformed config.base.yaml under a config.yaml that decides", overlay: "kill_switch: false\n", base: "kill_switch: [\n", wantErrIn: BaseConfigFile},
		{name: "config.yaml is not a mapping", overlay: "../cfg/config.yaml", wantErrIn: OverlayConfigFile},
		{name: "kill_switch is not a boolean", overlay: "kill_switch: maybe\n", wantErrIn: OverlayConfigFile},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := KillSwitchFromLayers([]byte(tt.overlay), []byte(tt.base))
			if tt.wantErrIn != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrIn)
				if tt.wantErrIn == OverlayConfigFile {
					assert.NotContains(t, err.Error(), BaseConfigFile)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
