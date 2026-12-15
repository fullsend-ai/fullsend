package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch/input"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestRunDispatch_JSONDriver(t *testing.T) {
	dir := t.TempDir()
	writeDispatchFixture(t, dir)

	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	errCh := make(chan error, 1)
	go func() {
		defer w.Close()
		errCh <- runDispatch(context.Background(), dispatchOpts{
			inputDriver:  "json",
			outputDriver: "gha-matrix",
			inputFile:    eventPath,
			configDir:    dir,
		})
	}()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	os.Stdout = old

	require.NoError(t, <-errCh)
	assert.Contains(t, buf.String(), "issue-ping")
}

func TestRunDispatch_UnknownInputDriver(t *testing.T) {
	err := runDispatch(context.Background(), dispatchOpts{inputDriver: "nope"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown input driver")
}

func TestRunDispatch_RequiresInputDriver(t *testing.T) {
	t.Setenv("GITHUB_EVENT_PATH", "")
	err := runDispatch(context.Background(), dispatchOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "input driver required")
}

func TestRunDispatch_JSONOutputDriver(t *testing.T) {
	dir := t.TempDir()
	writeDispatchFixture(t, dir)
	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	errCh := make(chan error, 1)
	go func() {
		defer w.Close()
		errCh <- runDispatch(context.Background(), dispatchOpts{
			inputDriver:  "json",
			outputDriver: "json",
			inputFile:    eventPath,
			configDir:    dir,
		})
	}()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	os.Stdout = old

	require.NoError(t, <-errCh)
	assert.Contains(t, buf.String(), `"agent": "issue-ping"`)
}

func TestNewDispatchCmd_Flags(t *testing.T) {
	cmd := newDispatchCmd()
	assert.Equal(t, "dispatch", cmd.Use)
	flag := cmd.Flags().Lookup("output-driver")
	require.NotNil(t, flag)
	assert.Equal(t, "gha-matrix", flag.DefValue)

	forgeToken := cmd.Flags().Lookup("forge-token")
	require.NotNil(t, forgeToken)
	assert.Contains(t, forgeToken.Usage, "GH_TOKEN")
	assert.Contains(t, forgeToken.Usage, "GITHUB_TOKEN")
	assert.Contains(t, forgeToken.Usage, "gh auth token")
}

func TestRunDispatch_JSONDriverWithoutGitHubToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", "/nonexistent")

	dir := t.TempDir()
	writeDispatchFixture(t, dir)

	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	errCh := make(chan error, 1)
	go func() {
		defer w.Close()
		errCh <- runDispatch(context.Background(), dispatchOpts{
			inputDriver:  "json",
			outputDriver: "gha-matrix",
			inputFile:    eventPath,
			configDir:    dir,
		})
	}()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	os.Stdout = old

	require.NoError(t, <-errCh, "json driver must not require GitHub credentials")
	assert.Contains(t, buf.String(), "issue-ping")
}

func TestRunDispatch_JSONDriverWithForgeToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("PATH", "/nonexistent")

	dir := t.TempDir()
	writeDispatchFixture(t, dir)

	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	errCh := make(chan error, 1)
	go func() {
		defer w.Close()
		errCh <- runDispatch(context.Background(), dispatchOpts{
			inputDriver:  "json",
			outputDriver: "gha-matrix",
			inputFile:    eventPath,
			configDir:    dir,
			forgeToken:   "ghp-explicit",
		})
	}()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	os.Stdout = old

	require.NoError(t, <-errCh)
	assert.Contains(t, buf.String(), "issue-ping")
}

func TestRunDispatch_UnknownOutputDriver(t *testing.T) {
	dir := t.TempDir()
	writeDispatchFixture(t, dir)
	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	err := runDispatch(context.Background(), dispatchOpts{
		inputDriver:  "json",
		outputDriver: "nope",
		inputFile:    eventPath,
		configDir:    dir,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown output driver")
}

func TestRunDispatch_GHAEventMissingEventPath(t *testing.T) {
	t.Setenv("GITHUB_EVENT_PATH", "")
	err := runDispatch(context.Background(), dispatchOpts{
		inputDriver: "gha-event",
	})
	require.Error(t, err)
}

func TestRunDispatch_UnresolvableHarnessReturnsError(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewPerRepoConfig(nil, "fullsend-ai/demo")
	cfg.SetAgents([]config.AgentEntry{{Name: "code", Source: "code.yaml"}})
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	err = runDispatch(context.Background(), dispatchOpts{
		inputDriver:  "json",
		outputDriver: "gha-matrix",
		inputFile:    eventPath,
		configDir:    dir,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no agents could be loaded")
	assert.Contains(t, err.Error(), "code")
}

func TestRunDispatch_DisabledAgentExcluded(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(dir, "harness")
	require.NoError(t, os.MkdirAll(harnessDir, 0o755))
	harnessYAML := `agent: agents/triage.md
role: triage
slug: fullsend-ai-issue-ping
model: opus
image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
trigger: |
  event.entity.kind == "work_item"
  && event.transition.kind == "label_changed"
  && event.transition.label.name == "ready-for-ping"
`
	require.NoError(t, os.WriteFile(filepath.Join(harnessDir, "issue-ping.yaml"), []byte(harnessYAML), 0o644))
	f := false
	cfg := config.NewPerRepoConfig(nil, "fullsend-ai/demo")
	cfg.SetAgents([]config.AgentEntry{
		{Name: "issue-ping", Source: "harness/issue-ping.yaml", Enabled: &f},
	})
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	eventPath := filepath.Join(t.TempDir(), "event.json")
	eventJSON := []byte(`{
  "repo": "fullsend-ai/demo",
  "entity": {"kind": "work_item", "id": 42, "url": "https://github.com/fullsend-ai/demo/issues/42"},
  "transition": {"kind": "label_changed", "label": {"name": "ready-for-ping", "action": "added"}},
  "actor": {"id": "alice", "kind": "human", "role": "write", "is_entity_author": false},
  "state": {"labels": ["ready-for-ping"]},
  "source": {"system": "github", "raw_type": "issues", "raw_action": "labeled"}
}`)
	require.NoError(t, os.WriteFile(eventPath, eventJSON, 0o644))

	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w

	errCh := make(chan error, 1)
	go func() {
		defer w.Close()
		errCh <- runDispatch(context.Background(), dispatchOpts{
			inputDriver:  "json",
			outputDriver: "json",
			inputFile:    eventPath,
			configDir:    dir,
		})
	}()

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	os.Stdout = old

	require.NoError(t, <-errCh)
	output := strings.TrimSpace(buf.String())
	if output == "" {
		return
	}
	var refs []map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(output), &refs), "output should be valid JSON: %s", output)
	for _, ref := range refs {
		assert.NotEqual(t, "issue-ping", ref["agent"], "disabled agent should not appear in dispatch output")
	}
}

func TestFindConfigAgentEntry_ReturnsLastEnabled(t *testing.T) {
	tr := true
	f := false
	agents := []config.AgentEntry{
		{Name: "retro", Source: "harness/retro-v1.yaml", Enabled: &tr},
		{Name: "retro", Enabled: &f},
		{Name: "retro", Source: "harness/retro-v2.yaml", Enabled: &tr},
	}
	entry := findConfigAgentEntry(agents, "retro")
	require.NotNil(t, entry)
	assert.Equal(t, "harness/retro-v2.yaml", entry.Source)
}

func TestFindConfigAgentEntry_SkipsDisabled(t *testing.T) {
	f := false
	agents := []config.AgentEntry{
		{Name: "retro", Source: "harness/retro.yaml", Enabled: &f},
	}
	entry := findConfigAgentEntry(agents, "retro")
	assert.Nil(t, entry)
}

func writeDispatchFixture(t *testing.T, dir string) {
	t.Helper()
	harnessDir := filepath.Join(dir, "harness")
	require.NoError(t, os.MkdirAll(harnessDir, 0o755))
	harnessYAML := `agent: agents/triage.md
role: triage
slug: fullsend-ai-issue-ping
model: opus
image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
trigger: |
  event.entity.kind == "work_item"
  && event.transition.kind == "label_changed"
  && event.transition.label.name == "ready-for-ping"
`
	require.NoError(t, os.WriteFile(filepath.Join(harnessDir, "issue-ping.yaml"), []byte(harnessYAML), 0o644))
	cfg := config.NewPerRepoConfig(nil, "fullsend-ai/demo")
	cfg.SetAgents([]config.AgentEntry{{Name: "issue-ping", Source: "harness/issue-ping.yaml"}})
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))
}

func TestRefuseOverLongCommand(t *testing.T) {
	writeEvent := func(t *testing.T, body string) string {
		t.Helper()
		data, err := json.Marshal(map[string]any{"action": "created", "comment": map[string]any{"body": body}})
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "event.json")
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	refs := []harnessdispatch.ExecutionRef{{Agent: "alpha"}, {Agent: "beta"}}
	printer := ui.New(io.Discard)
	atLimit := "/fs-alpha " + strings.Repeat("y", input.CommandCommentLimit-len("/fs-alpha "))

	t.Run("command at the limit is dispatched", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "output")
		got, err := refuseOverLongCommand(refs, writeEvent(t, atLimit), out, printer)
		require.NoError(t, err)
		assert.Equal(t, refs, got)
		assert.NoFileExists(t, out)
	})

	t.Run("command over the limit is refused and reported", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "output")
		got, err := refuseOverLongCommand(refs, writeEvent(t, atLimit+"y"), out, printer)
		require.NoError(t, err)
		assert.Empty(t, got)
		data, err := os.ReadFile(out)
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("command_too_long=true\ncommand_chars=%d\ncommand_limit=%d\ncommand_agents=alpha,beta\n",
			input.CommandCommentLimit+1, input.CommandCommentLimit), string(data))
	})

	t.Run("refused without an output file", func(t *testing.T) {
		got, err := refuseOverLongCommand(refs, writeEvent(t, atLimit+"y"), "", printer)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("long comment that is not a command is dispatched", func(t *testing.T) {
		got, err := refuseOverLongCommand(refs, writeEvent(t, "note "+strings.Repeat("y", 9000)), "", printer)
		require.NoError(t, err)
		assert.Equal(t, refs, got)
	})

	t.Run("no matched agent means nothing to refuse or read", func(t *testing.T) {
		got, err := refuseOverLongCommand(nil, filepath.Join(t.TempDir(), "missing.json"), "", printer)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("unreadable event fails closed", func(t *testing.T) {
		_, err := refuseOverLongCommand(refs, filepath.Join(t.TempDir(), "missing.json"), "", printer)
		require.Error(t, err)
	})

	t.Run("unwritable output fails closed", func(t *testing.T) {
		_, err := refuseOverLongCommand(refs, writeEvent(t, atLimit+"y"), t.TempDir(), printer)
		require.ErrorContains(t, err, "reporting the refused command")
	})
}
