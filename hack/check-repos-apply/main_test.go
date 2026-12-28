package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckApplyManifest(t *testing.T) {
	sha := strings.Repeat("a", 40)
	const server = "https://github.com"
	const entry = "  repos:\n    - name: acme/api\n"
	manifest := "version: 1\ngithub:\n  fullsend_ref: " + sha + "\n" + entry
	for _, tc := range []struct {
		name, manifest, wantErr string
	}{
		{"pinned", manifest, ""},
		{"valid auth", manifest + "  inference:\n    auth: vertex-wif\n", ""},
		{"invalid auth in defaults", manifest + "defaults:\n  inference:\n    auth: sensitive\n", "valid GitHub"},
		{"invalid auth on GitHub", manifest + "  inference:\n    auth: sensitive\n", "valid GitHub"},
		{"invalid auth on repository", manifest + "      inference:\n        auth: sensitive\n", "valid GitHub"},
		{"repo override", strings.Replace(manifest, sha, "main", 1) + "      fullsend_ref: " + sha + "\n", ""},
		{"wrong override", manifest + "      fullsend_ref: main\n", "pin fullsend_ref"},
		{"wrong commit", strings.Replace(manifest, sha, strings.Repeat("b", 40), 1), "pin fullsend_ref"},
		{"missing pin", "version: 1\ngithub:\n" + entry, "pin fullsend_ref"},
		{"another upstream", manifest + "      fullsend_repo: other/project\n", "pin fullsend_ref"},
		{"another server", manifest + "  url: https://other.example.com\n", "GitHub server"},
		{"another repository", strings.Replace(manifest, "acme/api", "acme/ui", 1), "calling repository"},
		{"multiple repositories", manifest + "    - name: acme/ui\n", "calling repository"},
		{"glob", strings.Replace(manifest, "acme/api", "acme/*", 1), "calling repository"},
		{"preset", manifest + "      config_base:\n        source: https://example.org/base.yaml\n", "presets"},
		{"malformed", "github: [sensitive", "valid GitHub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "repos.yaml"), []byte(tc.manifest), 0o600))
			err := check(dir, "Acme/API", server+"/", sha)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.NotContains(t, err.Error(), "sensitive")
			}
		})
	}
	for _, invalid := range []string{"", "main", strings.Repeat("0", 40), sha[:39]} {
		require.ErrorContains(t, check(t.TempDir(), "acme/api", server, invalid), "upstream commit")
	}
}
