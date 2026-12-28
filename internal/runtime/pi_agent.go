package runtime

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// piAgentDef is the subset of a Claude-style agent definition (markdown with
// YAML frontmatter) that PiRuntime consumes. Claude Code reads the same file
// natively via --agent; pi has no agent concept, so Bootstrap translates it:
// the body becomes APPEND_SYSTEM.md, `tools:` becomes pi's --tools allowlist
// plus the Bash first-token allowlist, and `model:` is the fallback when the
// harness sets none.
type piAgentDef struct {
	Name        string
	Description string
	Model       string
	// Tools are Claude tool names from the frontmatter `tools:` entry, with
	// any `(...)` argument restriction stripped. nil means the entry was
	// absent, i.e. the runtime's default tool set applies.
	Tools []string
	// BashAllowlist holds the prefixes from `Bash(a,b,c)`; nil when Bash is
	// unrestricted or absent.
	BashAllowlist []string
	// ToolArgSpecs are the `tools:` entries other than Bash that carry a
	// `(...)` argument list, as written: "Agent(Explore)", "Read(src/**)".
	// Tools holds only their names. The pi runtime applies none of these
	// arguments: its Bootstrap refuses one on an exact extension tool name
	// and warns about the rest (piToolArgSpecs).
	ToolArgSpecs []string
	Body         string
	// Frontmatter is the raw YAML between the fences, for a caller that
	// reports keys piAgentFrontmatter does not parse.
	Frontmatter []byte
}

type piAgentFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Model       string `yaml:"model"`
	Tools       any    `yaml:"tools"`
}

// parsePiAgent splits a `---` YAML frontmatter block from the markdown body
// and extracts the fields above. A file without frontmatter is all body.
func parsePiAgent(data []byte) (*piAgentDef, error) {
	def := &piAgentDef{}
	content := bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	if !bytes.HasPrefix(content, []byte("---")) {
		def.Body = strings.TrimSpace(string(content))
		return def, nil
	}
	// The opener must be a line that is exactly "---" (trailing whitespace
	// and CRLF tolerated); the frontmatter ends at the next such line. Lines
	// that merely start with "---", or an indented "---" inside a YAML block
	// scalar, belong to the YAML or the body. A file whose first line starts
	// with "---" but is not a fence is rejected rather than treated as
	// all-body: that would silently drop the tools: restriction.
	lines := bytes.SplitAfter(content, []byte("\n"))
	if !isFrontmatterFence(lines[0]) {
		return nil, fmt.Errorf("agent definition: first line starts with --- but is not a frontmatter fence: %q", strings.TrimRight(string(lines[0]), "\r\n"))
	}
	var front, body []byte
	closed := false
	for i := 1; i < len(lines); i++ {
		if isFrontmatterFence(lines[i]) {
			front = bytes.Join(lines[1:i], nil)
			body = bytes.Join(lines[i+1:], nil)
			closed = true
			break
		}
	}
	if !closed {
		return nil, fmt.Errorf("agent definition: unterminated frontmatter")
	}

	var fm piAgentFrontmatter
	if err := yaml.Unmarshal(front, &fm); err != nil {
		return nil, fmt.Errorf("agent definition: parsing frontmatter: %w", err)
	}
	def.Name = strings.TrimSpace(fm.Name)
	def.Description = strings.TrimSpace(fm.Description)
	def.Model = strings.TrimSpace(fm.Model)
	def.Body = strings.TrimSpace(string(body))
	def.Frontmatter = front

	specs, err := piToolSpecs(fm.Tools)
	if err != nil {
		return nil, err
	}
	if specs != nil {
		def.Tools, def.BashAllowlist, def.ToolArgSpecs = parseClaudeToolSpecs(specs)
	}
	return def, nil
}

// piToolSpecs normalizes the frontmatter `tools:` value — Claude accepts a
// comma-separated string ("Bash(gh,jq),Skill") or a YAML list — into one
// list of specs. nil means the key was absent.
func piToolSpecs(v any) ([]string, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case string:
		return splitTopLevelCommas(t), nil
	case []any:
		var out []string
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("agent definition: tools entries must be strings, got %T", item)
			}
			out = append(out, splitTopLevelCommas(s)...)
		}
		if out == nil {
			out = []string{}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("agent definition: tools must be a string or list, got %T", v)
	}
}

// splitTopLevelCommas splits on commas that are not inside parentheses, so
// "Bash(gh,jq),Skill" yields ["Bash(gh,jq)", "Skill"].
func splitTopLevelCommas(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					out = append(out, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		out = append(out, part)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// parseClaudeToolSpecs turns specs like "Bash(gh,curl,jq)" and "Skill" into
// the tool-name list and the Bash prefix allowlist. An unparenthesized
// "Bash" leaves Bash unrestricted. argSpecs lists every other spec written
// with a `(...)` argument list, as written and once each. An empty list
// such as "Agent()" counts: the Claude runtime reads it as allowing no
// sub-agent type (claudeAgentDispatchAllowlist).
func parseClaudeToolSpecs(specs []string) (tools, bashAllowlist, argSpecs []string) {
	tools = []string{}
	seen := map[string]bool{}
	for _, spec := range specs {
		name := spec
		var args string
		parens := false
		if i := strings.IndexByte(spec, '('); i >= 0 && strings.HasSuffix(spec, ")") {
			name = strings.TrimSpace(spec[:i])
			args = spec[i+1 : len(spec)-1]
			parens = true
		}
		if name == "" {
			continue
		}
		// Recorded before the duplicate check, so "Read, Read(src/**)" still
		// reports the entry that carries arguments.
		if parens && name != "Bash" && !hasTool(argSpecs, spec) {
			argSpecs = append(argSpecs, spec)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		tools = append(tools, name)
		if name == "Bash" && args != "" {
			for _, a := range strings.Split(args, ",") {
				if a = strings.TrimSpace(a); a != "" {
					bashAllowlist = append(bashAllowlist, a)
				}
			}
		}
	}
	return tools, bashAllowlist, argSpecs
}

// piToolForClaude maps the Claude Code tool names an agent definition may
// list to pi's built-in tools (packages/coding-agent/src/core/tools/index.ts:
// read, bash, edit, write, grep, find, ls — every non-Windows built-in; pi
// also has powershell — all activated via settings.json defaultTools, since
// pi alone starts with only the first four). Claude tools without a pi
// counterpart resolve as exact vetted extension tool names. Skill maps to
// no tool (pi's skills are prompt-driven), and Bootstrap adds read for it:
// pi emits the skills section of the system prompt only when read is active.
var piToolForClaude = map[string]string{
	"Bash":      "bash",
	"Read":      "read",
	"Write":     "write",
	"Edit":      "edit",
	"MultiEdit": "edit",
	"Grep":      "grep",
	"Glob":      "find",
	"LS":        "ls",
}

// claudeToolForPi maps pi names (including resource expansions) back to Claude
// names. The hook adapter uses it so scripts keep seeing Claude-vocabulary
// tool names (security.HookGroup.Tools,
// FULLSEND_TOOL_ALLOWLIST) regardless of the runtime (#608).
var claudeToolForPi = map[string]string{
	"bash":                        "Bash",
	"read":                        "Read",
	"write":                       "Write",
	"edit":                        "Edit",
	"grep":                        "Grep",
	"find":                        "Glob",
	"ls":                          "LS",
	"list_mcp_resources":          "ListMcpResourcesTool",
	"list_mcp_resource_templates": "ListMcpResourcesTool",
	"read_mcp_resource":           "ReadMcpResourceTool",
}

// Sub-agent tool. Claude Code's Agent tool (legacy name Task) has no pi
// counterpart in core; the embedded fullsend-agent.js extension registers
// both names with the same contract (prompt, description, model,
// subagent_type) so the fleet's skills dispatch unchanged (#6527).
const (
	piAgentToolName  = "Agent"
	piAgentToolAlias = "Task"
)

// piExploreTools is the read-only tool set a child gets when dispatched
// with subagent_type "Explore" (Claude Code's built-in read-only agent).
// Bootstrap writes it into the manifest so the extension and the runner
// agree on it.
var piExploreTools = []string{"read", "grep", "find", "ls"}

// piAgentToolEnabled reports whether the runtime registers the Agent tool
// for this agent definition: an absent tools: entry means the default set,
// which includes it (as under Claude Code); a declared list must name
// Agent or Task.
func piAgentToolEnabled(def *piAgentDef) bool {
	return def.Tools == nil || hasTool(def.Tools, piAgentToolName) || hasTool(def.Tools, piAgentToolAlias)
}

func hasTool(tools []string, name string) bool {
	for _, t := range tools {
		if t == name {
			return true
		}
	}
	return false
}

// --tools is comma-delimited inside pi, even after shell quoting. Accept
// only one MCP name or wildcard selector, preserving extension-owned hyphens.
var piMCPSelectorPattern = regexp.MustCompile(`^mcp__[A-Za-z0-9_*-]+$`)

// piToolsFor translates Claude tool names to pi's. The returned tools list
// is nil when claudeTools is nil (no restriction) and non-nil otherwise,
// preserving order and dropping duplicates.
func piToolsFor(claudeTools []string) (tools, unsupported []string) {
	if claudeTools == nil {
		return nil, nil
	}
	tools = []string{}
	seen := map[string]bool{}
	for _, ct := range claudeTools {
		if ct == "Skill" {
			continue
		}
		if ct == piAgentToolName || ct == piAgentToolAlias {
			// Both names are registered by the extension; --tools is a
			// strict allowlist across built-in and extension tools, so
			// activating one requires naming both.
			for _, pt := range []string{piAgentToolName, piAgentToolAlias} {
				if !seen[pt] {
					seen[pt] = true
					tools = append(tools, pt)
				}
			}
			continue
		}
		// Claude's list operation covers both resources and templates in pi.
		var resources []string
		switch ct {
		case "ListMcpResourcesTool":
			resources = []string{"list_mcp_resources", "list_mcp_resource_templates"}
		case "ReadMcpResourceTool":
			resources = []string{"read_mcp_resource"}
		}
		if resources != nil {
			for _, pt := range resources {
				if !seen[pt] {
					seen[pt] = true
					tools = append(tools, pt)
				}
			}
			continue
		}
		if piMCPSelectorPattern.MatchString(ct) || piMCPResourcePattern(ct) {
			// Claude accepts a bare server selector; pi requires a wildcard
			// for its tools. Preserve exact tool names and existing patterns.
			if strings.HasPrefix(ct, "mcp__") {
				server := strings.TrimPrefix(ct, "mcp__")
				if server != "" && !strings.Contains(server, "__") && !strings.Contains(server, "*") {
					ct += "__*"
				}
			}
			if !seen[ct] {
				seen[ct] = true
				tools = append(tools, ct)
			}
			continue
		}
		pt, ok := piToolForClaude[ct]
		if !ok {
			if !piNativeToolName(ct) {
				unsupported = append(unsupported, ct)
				continue
			}
			pt = ct
		}
		if !seen[pt] {
			seen[pt] = true
			tools = append(tools, pt)
		}
	}
	return tools, unsupported
}

// Exact native names cannot contain wildcards or CLI list separators.
var piExactNativeTool = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func piNativeToolsFor(specs []string) []string {
	var out []string
	for _, name := range specs {
		if _, builtin := piToolForClaude[name]; builtin || name == "Skill" || name == piAgentToolName || name == piAgentToolAlias || name == "ListMcpResourcesTool" || name == "ReadMcpResourceTool" || piMCPSelectorPattern.MatchString(name) || piMCPResourcePattern(name) {
			continue
		}
		if piNativeToolName(name) && !hasTool(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// piToolArgSpecs splits the entries written with arguments (ToolArgSpecs) by
// what the pi runtime does with them. native are the ones whose name is an
// exact extension tool selection: Bootstrap refuses them, because the entry
// would grant the whole tool. other are the rest, which run without their
// arguments.
func piToolArgSpecs(specs []string) (native, other []string) {
	for _, spec := range specs {
		name, _, _ := strings.Cut(spec, "(")
		if len(piNativeToolsFor([]string{strings.TrimSpace(name)})) > 0 {
			native = append(native, spec)
		} else {
			other = append(other, spec)
		}
	}
	return native, other
}

func piReservedUnmappedToolName(name string) bool {
	switch name {
	case "powershell", "codemode", "tool_search":
		return true
	default:
		return false
	}
}

func piNativeToolName(name string) bool {
	if _, builtin := claudeToolForPi[name]; builtin || piReservedUnmappedToolName(name) {
		return false
	}
	return piExactNativeTool.MatchString(name) && !strings.HasPrefix(name, "mcp__") && !strings.HasPrefix(name, "list_mcp_") && !strings.HasPrefix(name, "read_mcp_")
}
