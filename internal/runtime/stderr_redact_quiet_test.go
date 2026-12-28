package runtime

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// At quiet the CLI's stderr goes to the stderr file (openAgentStderr), which
// the run artifact can include. It is masked on the way in, the same as the
// job log at full, and the unterminated tail is flushed before the file is
// closed.
func TestAgentStderrFile_RedactedAtQuiet(t *testing.T) {
	runs := map[string]func(t *testing.T, stderrPath string) string{
		"claude": func(t *testing.T, stderrPath string) string {
			// Both model attempts write to the one file; each flushes its
			// own tail.
			fakeOpenshellClaude(t, filepath.Join(t.TempDir(), "openshell.log"), map[string]string{
				"claude-opus-5-5": claudeNotServedStream,
				"claude-opus-4-6": claudeServedStream,
			})
			_, err := ClaudeRuntime{}.Run(context.Background(), RunParams{
				SandboxName: "fs-claude-stderr-quiet", AgentBaseName: "code", RepoDir: "/r", Model: "opus",
				Timeout: 30 * time.Second, OnEvent: func(AgentEvent) {},
				ProgressVerbosity: config.ProgressVerbosityQuiet, StderrPath: stderrPath,
			}, ui.New(io.Discard), time.Now(), &RunMetrics{})
			require.NoError(t, err)
			return stderrPath
		},
		"pi": func(t *testing.T, _ string) string {
			path, _ := runPiFixture(t, "basic_run.ndjson", config.ProgressVerbosityQuiet)
			return path
		},
		"codex": func(t *testing.T, _ string) string {
			_, path, _ := runCodexFixture(t, "basic_run.ndjson", config.ProgressVerbosityQuiet)
			return path
		},
		"opencode": func(t *testing.T, stderrPath string) string {
			t.Setenv(openCodeProviderEnv, "")
			fixture := filepath.Join(t.TempDir(), "stream.jsonl")
			require.NoError(t, os.WriteFile(fixture, []byte(`{"type":"text","timestamp":2,"sessionID":"s1","part":{"text":"all done"}}`+"\n"), 0o644))
			sb := fakeOpenshellOpenCodeStream(t, fixture)
			_, err := OpenCodeRuntime{}.Run(context.Background(), RunParams{
				SandboxName: sb, AgentBaseName: "triage", Model: "opus", RepoDir: "/sandbox/workspace/repo",
				Timeout: 30 * time.Second, OnEvent: func(AgentEvent) {},
				ProgressVerbosity: config.ProgressVerbosityQuiet, StderrPath: stderrPath,
			}, ui.New(io.Discard), time.Now(), &RunMetrics{})
			require.NoError(t, err)
			return stderrPath
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			setStderrWiringPayload(t)
			jobLog := captureAgentStderrLog(t)
			stderrPath := filepath.Join(t.TempDir(), AgentStderrFile)
			got := readFileOrEmpty(t, run(t, stderrPath))
			assertStderrWired(t, got)
			assert.Empty(t, jobLog.String(), "quiet stderr stays out of the job log")
		})
	}
}
