package runtime

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePiAgent_FleetTriageShape(t *testing.T) {
	t.Parallel()
	src := `---
name: triage
description: Inspect an issue, assess information sufficiency, and produce a structured triage decision.
skills:
  - issue-labels
# comment lines are allowed in the frontmatter
tools: Bash(gh,curl,jq),Skill
model: opus
---

You are the triage agent.

## Steps
1. Read the issue.
`
	def, err := parsePiAgent([]byte(src))
	require.NoError(t, err)
	assert.Equal(t, "triage", def.Name)
	assert.Equal(t, "opus", def.Model)
	assert.Contains(t, def.Description, "structured triage decision")
	assert.Equal(t, []string{"Bash", "Skill"}, def.Tools)
	assert.Equal(t, []string{"gh", "curl", "jq"}, def.BashAllowlist)
	assert.True(t, len(def.Body) > 0 && def.Body[0] == 'Y', "body starts after the frontmatter: %q", def.Body[:20])
	assert.Contains(t, def.Body, "## Steps")
	assert.NotContains(t, def.Body, "---")
}

func TestParsePiAgent_NoToolsMeansDefault(t *testing.T) {
	t.Parallel()
	src := "---\nname: code\ndescription: >-\n  Implementation specialist.\n  Second line.\nmodel: opus\nskills:\n  - code-implementation\n---\nBody here\n"
	def, err := parsePiAgent([]byte(src))
	require.NoError(t, err)
	assert.Nil(t, def.Tools, "absent tools entry keeps the runtime default")
	assert.Nil(t, def.BashAllowlist)
	assert.Equal(t, "Implementation specialist. Second line.", def.Description)
	assert.Equal(t, "Body here", def.Body)
}

func TestParsePiAgent_ToolsListForm(t *testing.T) {
	t.Parallel()
	src := "---\nname: x\ntools:\n  - Read\n  - Bash(go, make)\n  - Grep,Glob\n---\n"
	def, err := parsePiAgent([]byte(src))
	require.NoError(t, err)
	assert.Equal(t, []string{"Read", "Bash", "Grep", "Glob"}, def.Tools)
	assert.Equal(t, []string{"go", "make"}, def.BashAllowlist)
}

func TestParsePiAgent_UnrestrictedBashAndEmptyTools(t *testing.T) {
	t.Parallel()
	def, err := parsePiAgent([]byte("---\nname: x\ntools: Bash,Read\n---\nb"))
	require.NoError(t, err)
	assert.Equal(t, []string{"Bash", "Read"}, def.Tools)
	assert.Nil(t, def.BashAllowlist)

	def, err = parsePiAgent([]byte("---\nname: x\ntools: \"\"\n---\nb"))
	require.NoError(t, err)
	assert.Equal(t, []string{}, def.Tools, "explicitly empty tools is a restriction, not the default")
}

// Entries other than Bash that carry arguments are kept as written. The pi
// runtime applies none of them: its Bootstrap refuses one on an exact
// extension tool name and warns about the rest.
func TestParsePiAgent_ToolArgSpecs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tools               string
		wantTools, wantBash, want []string
	}{
		{name: "Bash arguments are the allowlist", tools: `"Bash(gh,jq), Skill"`,
			wantTools: []string{"Bash", "Skill"}, wantBash: []string{"gh", "jq"}},
		{name: "exact extension tool", tools: `"inspect_record(read_only)"`,
			wantTools: []string{"inspect_record"}, want: []string{"inspect_record(read_only)"}},
		{name: "Claude permission syntax beside Bash", tools: `"WebFetch(domain:example.com), Read(src/**), Bash(gh)"`,
			wantTools: []string{"WebFetch", "Read", "Bash"}, wantBash: []string{"gh"},
			want: []string{"WebFetch(domain:example.com)", "Read(src/**)"}},
		{name: "empty argument list", tools: `"Agent(), Task( ), Read"`,
			wantTools: []string{"Agent", "Task", "Read"}, want: []string{"Agent()", "Task( )"}},
		{name: "after a bare entry, listed once", tools: `"Read, Read(src/**), Read(src/**)"`,
			wantTools: []string{"Read"}, want: []string{"Read(src/**)"}},
		{name: "an entry with no name is dropped", tools: `"(x), Read"`,
			wantTools: []string{"Read"}},
		{name: "list form", tools: "\n  - mcp__docs__search(query)\n  - Bash(go, make)\n  - Agent(Explore, worker)",
			wantTools: []string{"mcp__docs__search", "Bash", "Agent"}, wantBash: []string{"go", "make"},
			want: []string{"mcp__docs__search(query)", "Agent(Explore, worker)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, err := parsePiAgent([]byte("---\nname: x\ntools: " + tc.tools + "\n---\nb"))
			require.NoError(t, err)
			assert.Equal(t, tc.wantTools, def.Tools)
			assert.Equal(t, tc.wantBash, def.BashAllowlist)
			assert.Equal(t, tc.want, def.ToolArgSpecs)
		})
	}
}

func TestParsePiAgent_FenceIsExactLine(t *testing.T) {
	t.Parallel()
	// CRLF, a "---" that only starts a line inside the YAML, and a "---"
	// horizontal rule in the body.
	src := "---\r\nname: x\r\ndescription: >-\r\n  --- not a fence\r\n  still yaml\r\n---\r\nBody line\r\n\r\n---\r\n\r\nAfter rule\r\n"
	def, err := parsePiAgent([]byte(src))
	require.NoError(t, err)
	assert.Equal(t, "x", def.Name)
	assert.Equal(t, "--- not a fence still yaml", def.Description)
	assert.Contains(t, def.Body, "Body line")
	assert.Contains(t, def.Body, "After rule")

	// An indented "---" inside a block scalar (a markdown rule in the
	// description) is YAML content, not the closing fence; tools: after it
	// must survive.
	def, err = parsePiAgent([]byte("---\nname: z\ndescription: |\n  Intro\n  ---\n  More\ntools: Bash(gh)\n---\nbody"))
	require.NoError(t, err)
	assert.Equal(t, "Intro\n---\nMore", def.Description)
	assert.Equal(t, []string{"Bash"}, def.Tools)
	assert.Equal(t, "body", def.Body)

	// Trailing whitespace on a fence is tolerated; the restriction must not
	// be dropped silently.
	def, err = parsePiAgent([]byte("--- \nname: y\ntools: Bash(gh)\n---\t\nbody"))
	require.NoError(t, err)
	assert.Equal(t, "y", def.Name)
	assert.Equal(t, []string{"Bash"}, def.Tools)

	// A first line that starts with --- but is not a fence is an error, not
	// an all-body file with the tools: restriction lost.
	_, err = parsePiAgent([]byte("----\nname: y\n---\nbody"))
	require.ErrorContains(t, err, "not a frontmatter fence")
	_, err = parsePiAgent([]byte("---x: y\n---\nbody"))
	require.ErrorContains(t, err, "not a frontmatter fence")
}

func TestParsePiAgent_NoFrontmatter(t *testing.T) {
	t.Parallel()
	def, err := parsePiAgent([]byte("# Just a prompt\n\nDo things.\n"))
	require.NoError(t, err)
	assert.Empty(t, def.Name)
	assert.Nil(t, def.Tools)
	assert.Equal(t, "# Just a prompt\n\nDo things.", def.Body)
}

func TestParsePiAgent_Errors(t *testing.T) {
	t.Parallel()
	_, err := parsePiAgent([]byte("---\nname: x\nno end"))
	require.ErrorContains(t, err, "unterminated frontmatter")

	_, err = parsePiAgent([]byte("---\ntools:\n  - 42\n---\n"))
	require.ErrorContains(t, err, "must be strings")

	_, err = parsePiAgent([]byte("---\ntools:\n  a: b\n---\n"))
	require.ErrorContains(t, err, "string or list")

	_, err = parsePiAgent([]byte("---\nname: [\n---\n"))
	require.ErrorContains(t, err, "parsing frontmatter")
}

func TestSplitTopLevelCommas(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"Bash(gh,curl,jq)", "Skill"}, splitTopLevelCommas("Bash(gh,curl,jq),Skill"))
	assert.Equal(t, []string{"Read", "Write"}, splitTopLevelCommas(" Read , Write ,"))
	assert.Equal(t, []string{}, splitTopLevelCommas(""))
}

func TestPiToolsFor(t *testing.T) {
	t.Parallel()
	tools, unsupported := piToolsFor(nil)
	assert.Nil(t, tools)
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"Bash", "Skill"})
	assert.Equal(t, []string{"bash"}, tools, "Skill is native in pi, not a tool")
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"Read", "Edit", "MultiEdit", "Glob", "WebFetch", "Task", "LS"})
	assert.Equal(t, []string{"read", "edit", "find", "WebFetch", "Agent", "Task", "ls"}, tools, "Task is the legacy alias of Agent; both pi tool names are activated, in place")
	assert.Empty(t, unsupported)

	tools, unsupported = piToolsFor([]string{"Agent", "Task", "Bash"})
	assert.Equal(t, []string{"Agent", "Task", "bash"}, tools, "Agent and Task activate the same pair once")
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"Skill"})
	assert.Equal(t, []string{}, tools, "restriction with no pi tools stays non-nil")
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"Bash", "mcp__docs__search", "mcp__docs__*"})
	assert.Equal(t, []string{"bash", "mcp__docs__search", "mcp__docs__*"}, tools, "MCP tool names pass through verbatim")
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"mcp__docs", "mcp__docs__*", "mcp__docs__search", "mcp__other*", "mcp__", "mcp__docs_api"})
	assert.Equal(t, []string{"mcp__docs__*", "mcp__docs__search", "mcp__other*", "mcp__docs_api__*"}, tools, "bare servers expand and deduplicate without rewriting exact names or patterns")
	assert.Equal(t, []string{"mcp__"}, unsupported)
}

func TestPiToolsFor_MCPSelectorValidation(t *testing.T) {
	t.Parallel()
	valid := []string{"mcp__docs-api__resolve-library-id", "mcp__Docs_2__*", "mcp__*"}
	invalid := []string{"mcp__docs__search,bash,write", "mcp__x,*", "mcp__docs__search write", "mcp__docs__x\t", "mcp__docs__x\n", "mcp__docs__+write", "+mcp__docs__*", "-mcp__docs__*", "mcp__docs__é", "mcp__docs__x?", "mcp__"}
	tools, unsupported := piToolsFor(append(append([]string{}, valid...), invalid...))
	assert.Equal(t, valid, tools)
	assert.Equal(t, invalid, unsupported)
}

func TestPiMCPResourceTools(t *testing.T) {
	tools, unsupported := piToolsFor([]string{"ListMcpResourcesTool", "ReadMcpResourceTool"})
	assert.Equal(t, []string{"list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource"}, tools)
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"read_mcp_resource", "ReadMcpResourceTool", "ListMcpResourcesTool", "list_mcp_resources", "ListMcpResourcesTool"})
	assert.Equal(t, []string{"read_mcp_resource", "list_mcp_resources", "list_mcp_resource_templates"}, tools)
	assert.Nil(t, unsupported)

	tools, unsupported = piToolsFor([]string{"read_mcp_resource", "list_mcp_resources", "list_mcp_resource_templates", "list_mcp_*", "read_mcp_*", "read_mcp_resource", "*", "list_mcp_unknown"})
	assert.Equal(t, []string{"read_mcp_resource", "list_mcp_resources", "list_mcp_resource_templates", "list_mcp_*", "read_mcp_*"}, tools)
	assert.Equal(t, []string{"*", "list_mcp_unknown"}, unsupported)
}

func TestPiAgentToolEnabled(t *testing.T) {
	t.Parallel()
	assert.True(t, piAgentToolEnabled(&piAgentDef{}), "no tools: frontmatter means the default set, which includes the Agent tool")
	assert.True(t, piAgentToolEnabled(&piAgentDef{Tools: []string{"Bash", "Agent"}}))
	assert.True(t, piAgentToolEnabled(&piAgentDef{Tools: []string{"Task"}}))
	assert.False(t, piAgentToolEnabled(&piAgentDef{Tools: []string{"Bash", "Skill"}}))
	assert.False(t, piAgentToolEnabled(&piAgentDef{Tools: []string{}}))
}

// The Explore tool set the extension hands read-only children must stay
// inside pi's built-in set the sandbox activates.
func TestPiExploreTools_SubsetOfDefaults(t *testing.T) {
	t.Parallel()
	for _, name := range piExploreTools {
		assert.Contains(t, piDefaultTools, name)
	}
	assert.NotContains(t, piExploreTools, "bash")
	assert.NotContains(t, piExploreTools, "write")
	assert.NotContains(t, piExploreTools, "edit")
}

func TestPiToolNameMapsAreInverse(t *testing.T) {
	t.Parallel()
	for claude, pi := range piToolForClaude {
		if claude == "MultiEdit" {
			// MultiEdit and Edit both map onto pi's single edit tool, so the
			// adapter reports every pi edit as "Edit". An agent allowlisted
			// only for MultiEdit is therefore blocked under pi as a plain
			// tool_blocked — a renaming gap the hook's case-variant diagnostic
			// (#608) cannot see. Documented in docs/runtimes.md; not a bug in
			// the maps.
			continue
		}
		assert.Equal(t, claude, claudeToolForPi[pi], "pi tool %q must map back to %q", pi, claude)
	}
	for pi, claude := range claudeToolForPi {
		mapped, unsupported := piToolsFor([]string{claude})
		assert.Empty(t, unsupported)
		assert.Contains(t, mapped, pi, "Claude tool %q must expand to pi tool %q", claude, pi)
	}
}

func TestPiMCPResourceHookEnforcement(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	names, err := json.Marshal(claudeToolForPi)
	require.NoError(t, err)
	const marker = "FULLSEND_MCP_RESOURCE_HOOK_ENFORCEMENT_OK"
	for _, tc := range []struct {
		name, pattern, toolNames string
		wantError, wantMarker    bool
	}{
		{"production map", "MCP resources:", string(names), false, true},
		{"unmatched test name", "NO_MATCHING_MCP_HOOK_TEST", string(names), false, false},
		{"incorrect production map", "MCP resources:", "{}", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("node", "--test", "--test-name-pattern", tc.pattern, "pi_extension/fullsend-hooks.test.mjs")
			cmd.Env = append(os.Environ(), "FULLSEND_TEST_HOOK_TOOL_NAMES="+tc.toolNames)
			out, err := cmd.CombinedOutput()
			if tc.wantError {
				require.Error(t, err, string(out))
			} else {
				require.NoError(t, err, string(out))
			}
			if tc.wantMarker {
				require.Contains(t, string(out), marker, "JS hook assertions must complete using the production map")
			} else {
				require.NotContains(t, string(out), marker, "an unexecuted or failed integration test must not acknowledge success")
			}
		})
	}
}

// The hook scripts only recognise canonical (or legacy) Claude names, so the
// adapter's translation table must stay inside that vocabulary (#608).
func TestPiToolNameMapsUseClaudeVocabulary(t *testing.T) {
	t.Parallel()
	for pi, claude := range claudeToolForPi {
		assert.True(t, security.KnownClaudeTool(claude),
			"claudeToolForPi[%q] = %q is not a canonical or legacy Claude tool name", pi, claude)
	}
	for claude := range piToolForClaude {
		assert.True(t, security.KnownClaudeTool(claude),
			"piToolForClaude key %q is not a canonical or legacy Claude tool name", claude)
	}
}
