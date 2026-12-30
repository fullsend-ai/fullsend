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
	noAuth := "version: 1\ngithub:\n  fullsend_ref: " + sha + "\n" + entry
	manifest := strings.Replace(noAuth, "github:", "defaults:\n  inference:\n    auth: vertex-wif\ngithub:", 1)
	gateway := noAuth + "      config:\n        inference:\n          gateway:\n            url: https://gateway.example.org\n"
	for _, tc := range []struct {
		name, manifest, wantErr string
	}{
		{"pinned", manifest, ""},
		{"valid auth", noAuth + "  inference:\n    auth: vertex-wif\n", ""},
		{"missing auth and gateway", noAuth, "inference.auth"},
		{"incomplete gateway", gateway, "inference.auth"},
		{"gateway only", gateway + "            audience: fullsend-gateway\n", ""},
		{"invalid auth in defaults", noAuth + "defaults:\n  inference:\n    auth: sensitive\n", "valid GitHub"},
		{"invalid auth on GitHub", manifest + "  inference:\n    auth: sensitive\n", "valid GitHub"},
		{"invalid auth on repository", manifest + "      inference:\n        auth: sensitive\n", "valid GitHub"},
		{"repo override", strings.Replace(manifest, sha, "main", 1) + "      fullsend_ref: " + sha + "\n", ""},
		{"wrong override", manifest + "      fullsend_ref: main\n", "pin fullsend_ref"},
		{"wrong commit", strings.Replace(manifest, sha, strings.Repeat("b", 40), 1), "pin fullsend_ref"},
		{"missing pin", strings.Replace(manifest, "  fullsend_ref: "+sha+"\n", "", 1), "pin fullsend_ref"},
		{"pin case", strings.Replace(manifest, sha, strings.ToUpper(sha), 1), "pin fullsend_ref"},
		{"upstream case", manifest + "      fullsend_repo: Fullsend-AI/Fullsend\n", ""},
		{"hostname case", manifest + "  url: https://GitHub.com\n", ""},
		{"another port", manifest + "  url: https://github.com:8443\n", "GitHub server"},
		{"server path", manifest + "  url: https://github.com/Org\n", "valid GitHub"},
		{"another upstream", manifest + "      fullsend_repo: other/project\n", "pin fullsend_ref"},
		{"another server", manifest + "  url: https://other.example.com\n", "GitHub server"},
		{"another repository", strings.Replace(manifest, "acme/api", "acme/ui", 1), "calling repository"},
		{"multiple repositories", manifest + "    - name: acme/ui\n", "calling repository"},
		{"glob", strings.Replace(manifest, "acme/api", "acme/*", 1), "calling repository"},
		{"preset", noAuth + "      config_base:\n        source: https://example.org/base.yaml\n", "presets"},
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

func TestApplyEnterpriseServer(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const manifest = "version: 1\ngithub:\n  url: https://enterprise.example.org:8443\n  fullsend_ref: " + sha +
		"\n  inference: {auth: vertex-wif}\n  repos:\n    - name: acme/api\n"
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "repos.yaml"), []byte(manifest), 0o600))
	require.NoError(t, check(dir, "acme/api", "https://Enterprise.example.org:8443/", sha))
	require.ErrorContains(t, check(dir, "acme/api", "https://enterprise.example.org", sha), "GitHub server")
}
