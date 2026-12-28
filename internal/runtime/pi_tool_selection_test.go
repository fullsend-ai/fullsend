package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/ui"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPiExactNativeTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		input, tools, invalid []string
	}{
		{name: "native, builtin alias and MCP", input: []string{"inspect_record", "Read", "inspect_record", "mcp__docs__*"}, tools: []string{"inspect_record", "read", "mcp__docs__*"}},
		{name: "reserved Pi names", input: []string{"read", "bash", "powershell", "codemode", "tool_search"}, tools: []string{}, invalid: []string{"read", "bash", "powershell", "codemode", "tool_search"}},
		{name: "malformed names", input: []string{"native*", "bad,name", "bad/name", "0bad", "-bad", "", "mcp__", "list_mcp_unknown"}, tools: []string{}, invalid: []string{"native*", "bad,name", "bad/name", "0bad", "-bad", "", "mcp__", "list_mcp_unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools, invalid := piToolsFor(tc.input)
			assert.Equal(t, tc.tools, tools)
			assert.Equal(t, tc.invalid, invalid)
		})
	}
	assert.Equal(t, []string{"inspect_record"}, piNativeToolsFor([]string{"Bash", "Skill", "Agent", "inspect_record", "inspect_record", "native*"}))
	child, unsupported := piPersonaTools([]string{"Read", "inspect_record"})
	assert.Equal(t, []string{"read"}, child)
	assert.Equal(t, []string{"inspect_record"}, unsupported)
}

func TestPiToolSelectorBootstrap(t *testing.T) {
	work := t.TempDir()
	store := filepath.Join(work, "store")
	fakeOpenshellPi(t, filepath.Join(work, "openshell.log"), store, "/dev/null")
	input := bootstrapInput{sandboxName: "native-tools-test", agentName: "assess", agentPath: writeAgentFile(t, "---\nname: assess\ntools: [inspect_record]\n---\nAssess the admitted target.")}
	require.NoError(t, PiRuntime{}.Bootstrap(input))
	var manifest piManifest
	require.NoError(t, json.Unmarshal(storedUpload(t, store, PiRuntime{}.piManifestPath()), &manifest))
	assert.True(t, manifest.StrictTools)
	selector := PiRuntime{}.ConfigDir() + "/" + piToolSelectionExtensionFile
	assert.Equal(t, []string{"inspect_record"}, manifest.NativeTools)
	assert.Equal(t, []string{"inspect_record"}, manifest.Tools)
	assert.Equal(t, piToolSelectionExtensionJS, storedUpload(t, store, selector))
	input.agentPath = writeAgentFile(t, "---\nname: assess\ntools: ['native*']\n---\nAssess.")
	require.ErrorContains(t, PiRuntime{}.Bootstrap(input), "exact names")
	input.agentPath = writeAgentFile(t, "---\nname: assess\ntools: [powershell]\n---\nAssess.")
	require.ErrorContains(t, PiRuntime{}.Bootstrap(input), `reserved Pi tool name "powershell" has no supported Claude spelling`)
	input.agentPath = writeAgentFile(t, "---\nname: assess\ntools: [read]\n---\nAssess.")
	require.ErrorContains(t, PiRuntime{}.Bootstrap(input), `reserved Pi tool name "read": use Claude spelling "Read"`)
}

// An entry written with arguments is sorted by its name: an exact extension
// tool is refused, anything else only runs without its arguments.
func TestPiToolArgSpecs(t *testing.T) {
	t.Parallel()
	native, other := piToolArgSpecs([]string{
		"inspect_record(read_only)", "WebFetch(domain:example.com)", "inspect_record()", "my-tool (x)",
		"Read(src/**)", "Agent(Explore, worker)", "Task()", "Skill(pr-review)",
		"mcp__docs__search(query)", "mcp__docs(query)", "ListMcpResourcesTool(docs)", "bash(gh)", "native*(x)",
	})
	assert.Equal(t, []string{"inspect_record(read_only)", "WebFetch(domain:example.com)", "inspect_record()", "my-tool (x)"}, native)
	assert.Equal(t, []string{"Read(src/**)", "Agent(Explore, worker)", "Task()", "Skill(pr-review)",
		"mcp__docs__search(query)", "mcp__docs(query)", "ListMcpResourcesTool(docs)", "bash(gh)", "native*(x)"}, other)
	native, other = piToolArgSpecs(nil)
	assert.Empty(t, native)
	assert.Empty(t, other)

	// A child gets neither Agent nor Task, so a persona's warning leaves them out.
	assert.Equal(t, []string{"Read(src/**)", "Skill(pr-review)"},
		piPersonaArgSpecs([]string{"Agent(Explore)", "Read(src/**)", "Task ()", "Skill(pr-review)"}))
	assert.Empty(t, piPersonaArgSpecs([]string{"Agent(Explore)", "Task()"}))
}

// This runtime reads an argument list only on Bash. On an exact extension
// tool name the entry would be granted as the whole tool, so Bootstrap
// refuses it before the manifest is written. Any other entry runs without
// its arguments, as it always has on pi, and Bootstrap now says so.
func TestPiToolSelectorBootstrap_ToolArguments(t *testing.T) {
	const notApplied = "are not applied on the pi runtime"
	// Each call gets its own sandbox store, so a manifest one case writes
	// is never taken for another's. manifest is nil when none was written.
	bootstrap := func(t *testing.T, tools string) (manifest *piManifest, stderr string, err error) {
		t.Helper()
		work := t.TempDir()
		store := filepath.Join(work, "store")
		fakeOpenshellPi(t, filepath.Join(work, "openshell.log"), store, "/dev/null")
		stderr = captureStderr(t, func() {
			err = PiRuntime{}.Bootstrap(bootstrapInput{sandboxName: "tool-arguments-test", agentName: "assess",
				agentPath: writeAgentFile(t, "---\nname: assess\ntools: \""+tools+"\"\n---\nAssess the admitted target.")})
		})
		data, readErr := os.ReadFile(filepath.Join(store, strings.ReplaceAll(PiRuntime{}.piManifestPath(), "/", "_")))
		if readErr != nil {
			require.ErrorIs(t, readErr, os.ErrNotExist)
			return nil, stderr, err
		}
		manifest = &piManifest{}
		require.NoError(t, json.Unmarshal(data, manifest))
		return manifest, stderr, err
	}

	for _, tc := range []struct {
		name, tools string
		refused     []string // the entries the error names
		warned      string   // the list the warning names, "" for no warning
	}{
		{name: "exact extension tool", tools: "inspect_record(read_only)", refused: []string{`"inspect_record(read_only)"`}},
		{name: "Claude-only tool", tools: "WebFetch(domain:example.com)", refused: []string{`"WebFetch(domain:example.com)"`}},
		{name: "empty argument list", tools: "inspect_record()", refused: []string{`"inspect_record()"`}},
		{name: "after the bare name", tools: "inspect_record, inspect_record(read_only)", refused: []string{`"inspect_record(read_only)"`}},
		{name: "beside entries that only warn", tools: "Bash(gh), Read(src/**), inspect_record(read_only), lookup(cve)",
			refused: []string{`"inspect_record(read_only)"`, `"lookup(cve)"`}, warned: `["Read(src/**)"]`},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			manifest, stderr, err := bootstrap(t, tc.tools)
			require.ErrorContains(t, err, "pi extension tool selections take no arguments")
			for _, spec := range tc.refused {
				assert.ErrorContains(t, err, spec)
			}
			assert.NotContains(t, err.Error(), `"Bash(gh)"`, "Bash arguments are the allowlist, not a refused entry")
			assert.NotContains(t, err.Error(), `"Read(src/**)"`, "a mapped tool is warned about, not refused")
			if tc.warned == "" {
				assert.NotContains(t, stderr, notApplied)
			} else {
				assert.Contains(t, stderr, "Warning: tools: arguments on "+tc.warned+" "+notApplied)
			}
			assert.Nil(t, manifest, "a refused definition leaves no manifest for Run")
		})
	}

	for _, tc := range []struct {
		name, tools, bare, warned string
	}{
		{name: "mapped built-in", tools: "Read(src/**), Grep", bare: "Read, Grep", warned: `["Read(src/**)"]`},
		{name: "sub-agent types", tools: "Agent(Explore, worker), Read", bare: "Agent, Read", warned: `["Agent(Explore, worker)"]`},
		{name: "empty sub-agent list", tools: "Task(), Read", bare: "Task, Read", warned: `["Task()"]`},
		{name: "MCP selector", tools: "mcp__docs__search(query), Read", bare: "mcp__docs__search, Read", warned: `["mcp__docs__search(query)"]`},
		{name: "skill", tools: "Skill(pr-review), Grep", bare: "Skill, Grep", warned: `["Skill(pr-review)"]`},
		{name: "several entries", tools: "Bash(gh), Read(src/**), Agent(Explore)", bare: "Bash(gh), Read, Agent", warned: `["Read(src/**)" "Agent(Explore)"]`},
	} {
		t.Run("warned/"+tc.name, func(t *testing.T) {
			manifest, stderr, err := bootstrap(t, tc.tools)
			require.NoError(t, err)
			require.NotNil(t, manifest)
			assert.Contains(t, stderr, "Warning: tools: arguments on "+tc.warned+" "+notApplied)

			// The definition runs exactly as the same entries without arguments do.
			want, bareStderr, err := bootstrap(t, tc.bare)
			require.NoError(t, err)
			require.NotNil(t, want)
			assert.NotContains(t, bareStderr, notApplied)
			assert.NotEmpty(t, want.Tools)
			assert.Equal(t, want.Tools, manifest.Tools)
			assert.Equal(t, want.NativeTools, manifest.NativeTools)
			assert.Equal(t, want.BashAllowlist, manifest.BashAllowlist)
			assert.Equal(t, want.StrictTools, manifest.StrictTools)
		})
	}

	// A reserved pi spelling is still reported as that, not as an argument.
	_, _, err := bootstrap(t, "bash(gh)")
	require.ErrorContains(t, err, `reserved Pi tool name "bash": use Claude spelling "Bash"`)

	// Bash keeps its arguments beside an exact extension tool, with no warning.
	manifest, stderr, err := bootstrap(t, "Bash(gh,jq), inspect_record")
	require.NoError(t, err)
	require.NotNil(t, manifest)
	assert.NotContains(t, stderr, notApplied)
	assert.Equal(t, []string{"bash", "inspect_record"}, manifest.Tools)
	assert.Equal(t, []string{"inspect_record"}, manifest.NativeTools)
	assert.Equal(t, []string{"gh", "jq"}, manifest.BashAllowlist)
}

func TestPiToolSelectorGuard(t *testing.T) {
	t.Parallel()
	if err := exec.Command("sh", "-c", "command -p sha256sum /dev/null && command -p cut -d' ' -f1 /dev/null").Run(); err != nil {
		t.Skip("shell guard requires sha256sum and cut on the standard utility path")
	}
	file := filepath.Join(t.TempDir(), "selector.js")
	guard := piToolSelectionGuard(file)
	for _, bytes := range [][]byte{[]byte("modified"), piToolSelectionExtensionJS} {
		require.NoError(t, os.WriteFile(file, bytes, 0o600))
		err := exec.Command("sh", "-c", guard).Run()
		if string(bytes) == string(piToolSelectionExtensionJS) {
			require.NoError(t, err)
		} else {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			assert.Equal(t, piToolSelectionExit, exit.ExitCode())
		}
	}
	require.NoError(t, os.Remove(file))
	require.Error(t, exec.Command("sh", "-c", guard).Run())
}

func TestBuildPiRunCommand_StrictNativeSelection(t *testing.T) {
	// Activation derives from the explicit list, not an editable boolean.
	m := &piManifest{NativeTools: []string{"inspect_record"}, Tools: []string{"inspect_record"}}
	ext := piManifestExtension{Name: "native", Path: "/sandbox/pi-config/extensions/native"}
	cmd := buildPiRunCommand(piTestParams(), m, []piManifestExtension{ext}, "manifest-digest")
	assert.Contains(t, cmd, "--tools 'inspect_record'")
	assert.Contains(t, cmd, piToolSelectionGuard(PiRuntime{}.ConfigDir()+"/"+piToolSelectionExtensionFile))
	assert.Greater(t, strings.Index(cmd, "-e '/sandbox/pi-config/fullsend-tools.js'"), strings.Index(cmd, "-e '/sandbox/pi-config/extensions/native'"))
	assert.NotContains(t, cmd, "--no-builtin-tools")
}

func TestPiRuntimeRun_TamperedToolSelectorFailsClosed(t *testing.T) {
	t.Setenv("FULLSEND_PI_MODEL", "")
	forgetPiManifestHash(t, "sb")
	work := t.TempDir()
	store := filepath.Join(work, "store")
	fakeOpenshellPi(t, filepath.Join(work, "openshell.log"), store, "/dev/null")
	// A selector failure must end the run rather than trigger model fallback.
	require.NoError(t, PiRuntime{}.Bootstrap(bootstrapInput{
		sandboxName: "sb", agentPath: writeAgentFile(t, "---\nname: review\nmodel: opus\ntools: [inspect_record]\n---\nReview the PR."), agentName: "review",
	}))
	binDir := t.TempDir()
	script := `#!/bin/sh
if [ "$2" = "exec" ]; then
  for last; do :; done
  case "$last" in
    cat\ *) f=$(printf '%s' "${last#cat }" | tr -d "'" | tr '/' '_'); cat '` + store + `'/"$f"; exit $? ;;
    *"exit 99"*) echo 'fullsend: pi tool selector missing or modified' >&2; exit 99 ;;
  esac
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	exit, err := PiRuntime{}.Run(context.Background(), RunParams{
		SandboxName: "sb", RepoDir: "/r", Timeout: 30 * time.Second,
		OnEvent: func(AgentEvent) {},
	}, ui.New(os.Stderr), time.Now(), &RunMetrics{})
	assert.Equal(t, piToolSelectionExit, exit)
	require.ErrorContains(t, err, "strict tool selection failed")
	assert.NotContains(t, err.Error(), "Agent extension")

	forgetPiManifestHash(t, "sb")
	exit, err = PiRuntime{}.Run(context.Background(), RunParams{
		SandboxName: "sb", RepoDir: "/r", Timeout: 30 * time.Second,
	}, ui.New(os.Stderr), time.Now(), &RunMetrics{})
	assert.Equal(t, -1, exit)
	require.ErrorContains(t, err, "run Bootstrap in the same process")
}

func TestPiGatewayGuardWithExplicitTools(t *testing.T) {
	params := piTestParams()
	SetPiGatewayRun(params.SandboxName, &PiGatewayRun{})
	t.Cleanup(func() { SetPiGatewayRun(params.SandboxName, nil) })
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte("#!/bin/sh\nexit 92\n"), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	result := (PiRuntime{}).piExecModel(context.Background(), params, &piManifest{Tools: []string{"read"}}, nil,
		"manifest-digest", "gateway/test", time.Second, false, io.Discard, func(AgentEvent) {}, ui.New(io.Discard))
	assert.Equal(t, piGatewayConfigTamperedExit, result.exitCode)
	require.ErrorContains(t, result.guardErr, PiInferenceGatewayLocalConfigFile)
}

func TestPiExecModel_SelectorExitWithoutExplicitTools(t *testing.T) {
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte("#!/bin/sh\nexit 99\n"), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	result := (PiRuntime{}).piExecModel(context.Background(), piTestParams(), &piManifest{}, nil,
		"", "openai/gpt-5", time.Second, false, io.Discard, func(AgentEvent) {}, ui.New(io.Discard))
	assert.Equal(t, piToolSelectionExit, result.exitCode)
	assert.NoError(t, result.guardErr)
}

func TestPiRuntimeRun_DefaultAgentRequiresManifestDigest(t *testing.T) {
	t.Setenv("FULLSEND_PI_MODEL", "")
	params := piTestParams()
	forgetPiManifestHash(t, params.SandboxName)
	work := t.TempDir()
	store := filepath.Join(work, "store")
	fakeOpenshellPi(t, filepath.Join(work, "openshell.log"), store, "/dev/null")
	runtime := PiRuntime{}
	require.NoError(t, runtime.Bootstrap(bootstrapInput{
		sandboxName: params.SandboxName,
		agentPath:   writeAgentFile(t, "---\nname: review\nmodel: opus\n---\nReview."),
		agentName:   "review",
	}))
	var manifest piManifest
	require.NoError(t, json.Unmarshal(storedUpload(t, store, runtime.piManifestPath()), &manifest))
	require.Nil(t, manifest.Tools)
	require.NotNil(t, manifest.Agent)
	require.NotEmpty(t, manifest.Agent.ToolSelector)

	forgetPiManifestHash(t, params.SandboxName)
	exit, err := runtime.Run(context.Background(), params, ui.New(io.Discard), time.Now(), &RunMetrics{})
	assert.Equal(t, -1, exit)
	require.ErrorContains(t, err, "run Bootstrap in the same process")
}

// Both consumers use the same cases so widening either MCP boundary is visible.
func TestPiMCPSelectorClassification(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("pi_extension/tool-selector-cases.json")
	require.NoError(t, err)
	var cases []struct {
		Name string `json:"name"`
		MCP  bool   `json:"mcp"`
	}
	require.NoError(t, json.Unmarshal(data, &cases))
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			assert.Equal(t, tc.MCP, piMCPSelectorPattern.MatchString(tc.Name) || piMCPResourcePattern(tc.Name))
		})
	}
}
