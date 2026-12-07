package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

// TestRunAgent_ClaudeSubagentsDefaultWithoutPersonaFailsBeforeSandbox
// covers #10142: on Claude Code, a subagents.default for an agent whose
// skills register no persona fails the run before the sandbox is created,
// with the error Bootstrap would raise, instead of after sandbox creation.
// The same block on an agent with a persona reaches the sandbox.
func TestRunAgent_ClaudeSubagentsDefaultWithoutPersonaFailsBeforeSandbox(t *testing.T) {
	for _, tc := range []struct {
		name      string
		persona   bool
		wantFatal bool
	}{
		{name: "no persona: fails before the sandbox", wantFatal: true},
		{name: "persona registered: reaches the sandbox", persona: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := recordingProvidersStub(t)
			dir := writeOpenAIFullsendDirFor(t, false, "claude", "opus")
			skill := filepath.Join(dir, "skills", "probe")
			require.NoError(t, os.MkdirAll(skill, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: probe\ndescription: probe\n---\nProbe.\n"), 0o644))
			if tc.persona {
				require.NoError(t, os.MkdirAll(filepath.Join(skill, "sub-agents"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(skill, "sub-agents", "checker.md"),
					[]byte("---\nname: checker\ndescription: Checks.\n---\nCheck.\n"), 0o644))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "code.yaml"), []byte(
				"agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\nmodel: opus\nskills:\n  - skills/probe\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(
				"version: \"1\"\nruntime: claude\nagents:\n  - name: code\n    source: harness/code.yaml\n    subagents:\n      default: haiku\n"), 0o644))

			rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
			err := runAgent(context.Background(), "code", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", "", "", rFlags, statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
			require.Error(t, err, "the stub cannot bootstrap either way")
			// No log at all means no openshell command ran.
			data, readErr := os.ReadFile(logPath)
			if !os.IsNotExist(readErr) {
				require.NoError(t, readErr)
			}
			if tc.wantFatal {
				assert.Contains(t, err.Error(), "subagents.default: no persona was registered")
				assert.NotContains(t, string(data), "sandbox create ", "the run stops before a sandbox exists")
				return
			}
			assert.NotContains(t, err.Error(), "no persona was registered")
			assert.Contains(t, string(data), "sandbox create ", "the run reaches the sandbox")
		})
	}
}
