package runtime

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Real frontmatter must reach real pi; no hand-written tool manifests.
func TestPiBootstrap_DirectMCPRealPi(t *testing.T) {
	for _, tc := range []struct{ name, parent, persona string }{
		{"pattern", "mcp__docs__*", "mcp__docs__search"},
		{"bare-parent", "mcp__docs", "mcp__docs__search"},
		{"bare-persona", "mcp__docs", "mcp__docs"},
	} {
		t.Run(tc.name, func(t *testing.T) { testPiDirectMCP(t, tc.parent, tc.persona) })
	}
}

func testPiDirectMCP(t *testing.T, selector, persona string) {
	t.Helper()
	bin := os.Getenv("FULLSEND_TEST_PI_BIN")
	if bin == "" {
		t.Skip("FULLSEND_TEST_PI_BIN not set")
	}
	work := t.TempDir()
	store := filepath.Join(work, "store")
	forgetPiManifestHash(t, "sb")
	fakeOpenshellPi(t, filepath.Join(work, "openshell.log"), store, "/dev/null")
	extension := filepath.Join(work, "docs-plugin")
	require.NoError(t, os.MkdirAll(extension, 0700))
	source, err := os.ReadFile("testdata/pi-direct-mcp-extension.js")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(extension, "index.js"), source, 0600))
	skill := t.TempDir()
	writePersonaFile(t, skill, "docs", "---\nname: docs\ntools: ["+persona+"]\n---\nSearch docs.\n")
	require.NoError(t, (PiRuntime{}).Bootstrap(bootstrapInput{
		sandboxName: "sb", agentName: "code", skillDirs: []string{skill}, plugins: piPlugins(extension),
		agentPath: writeAgentFile(t, "---\nname: code\ntools: [Agent, '"+selector+"']\n---\nSearch docs."),
	}))
	manifest := storedUpload(t, store, PiRuntime{}.piManifestPath())
	var m piManifest
	require.NoError(t, json.Unmarshal(manifest, &m))
	require.NotNil(t, m.Agent)
	// Render the real parent's selection as well as the generated child manifest.
	digest := piManifestHash("sb")
	require.NotEmpty(t, digest)
	command := buildPiRunCommand(piTestParams(), &m, m.Extensions, digest)
	require.Contains(t, command, "-e "+shellQuote(m.Extensions[0].Path))
	encoded, err := json.Marshal(m.Agent)
	require.NoError(t, err)
	manifestPath := filepath.Join(work, "manifest.json")
	require.NoError(t, os.WriteFile(manifestPath, manifest, 0600))
	selectorPath := filepath.Join(work, piToolSelectionExtensionFile)
	require.NoError(t, os.WriteFile(selectorPath, storedUpload(t, store, m.Agent.ToolSelector), 0600))
	node := exec.Command("node", "testdata/pi-direct-mcp.mjs", string(encoded), command, extension, selectorPath, manifestPath, digest)
	require.Equal(t, piMCPResourceTools, m.Agent.MCPResourceTools)
	node.Env = append(os.Environ(), "FULLSEND_TEST_PI_BIN="+bin)
	out, err := node.CombinedOutput()
	require.NoError(t, err, string(out))
}
